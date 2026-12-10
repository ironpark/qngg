package profile

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/ironpark/qngg"
)

// NativeFrame is a frame of a stack sampled by a native profiler.
type NativeFrame struct {
	// Addr is the frame's instruction address, 0 if unknown.
	Addr uint64
	// Name is the symbol the profiler gave the frame: "???" or "[unknown]"
	// when it has none, as for compiled wasm.
	Name string
}

// NativeStack is a call stack a native profiler sampled Count times.
type NativeStack struct {
	Thread string
	Frames []NativeFrame // outermost first
	Count  int
}

// macSampleLine matches a line of the call graph of macOS sample: tree
// drawing, a sample count, then the frame.
var macSampleLine = regexp.MustCompile(`^([ +!:|]*)(\d+) (.*)$`)

// ParseMacSample reads the call graph written by macOS's sample command
// (sample <pid> <seconds> -f <file>) into one stack per tree node with
// samples of its own.
func ParseMacSample(r io.Reader) ([]NativeStack, error) {
	type node struct {
		depth  int
		count  int
		child  int // samples of the node's children
		frame  NativeFrame
		thread string
	}

	var (
		out    []NativeStack
		path   []*node
		in     bool
		sawAny bool
	)

	emit := func(n *node) {
		self := n.count - n.child
		if self <= 0 || n.frame.Name == "" { // thread nodes have no frame
			return
		}

		frames := make([]NativeFrame, 0, len(path))
		for _, p := range path {
			if p.frame.Name != "" {
				frames = append(frames, p.frame)
			}
		}

		out = append(out, NativeStack{Thread: path[0].thread, Frames: frames, Count: self})
	}

	pop := func(depth int) {
		for len(path) > 0 && path[len(path)-1].depth >= depth {
			emit(path[len(path)-1])
			path = path[:len(path)-1]
		}
	}

	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 16<<20)

	for sc.Scan() {
		line := sc.Text()

		if !in {
			in = strings.HasPrefix(line, "Call graph:")

			continue
		}

		if strings.HasPrefix(line, "Total number in stack") || strings.HasPrefix(line, "Sort by top of stack") {
			break
		}

		m := macSampleLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}

		count, err := strconv.Atoi(m[2])
		if err != nil {
			return nil, fmt.Errorf("profile: sample count %q: %w", m[2], err)
		}

		n := &node{depth: len(m[1]), count: count}
		pop(n.depth)

		if len(path) == 0 {
			// A thread: "Thread_123   DispatchQueue_1: ...".
			n.thread, _, _ = strings.Cut(m[3], " ")
		} else {
			n.frame = parseMacFrame(m[3])
			n.thread = path[0].thread
			path[len(path)-1].child += count
		}

		path = append(path, n)
		sawAny = true
	}

	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("profile: read sample output: %w", err)
	}

	pop(0)

	if !sawAny {
		return nil, errors.New("profile: no call graph in sample output")
	}

	return out, nil
}

// parseMacFrame parses "name  (in image) + offset  [0xaddr,...]".
func parseMacFrame(s string) NativeFrame {
	f := NativeFrame{Name: s}
	if name, _, ok := strings.Cut(s, "  (in "); ok {
		f.Name = name
	}

	if i := strings.LastIndex(s, "["); i >= 0 && strings.HasSuffix(s, "]") {
		addrs := strings.Split(s[i+1:len(s)-1], ",")
		// A list holds the addresses of a function folded into one node;
		// any of them names it.
		if a, err := strconv.ParseUint(strings.TrimPrefix(addrs[len(addrs)-1], "0x"), 16, 64); err == nil {
			f.Addr = a
		}
	}

	return f
}

// ParsePerfScript reads the output of Linux perf script for samples recorded
// with call graphs (perf record -g), in its default format: a header line per
// sample ("comm pid/tid [cpu] time: period event:") followed by one indented
// line per frame, innermost first ("addr symbol+offset (dso)").
func ParsePerfScript(r io.Reader) ([]NativeStack, error) {
	var (
		out []NativeStack
		cur *NativeStack
	)

	flush := func() {
		if cur != nil && len(cur.Frames) > 0 {
			slices.Reverse(cur.Frames)
			out = append(out, *cur)
		}

		cur = nil
	}

	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 16<<20)

	for sc.Scan() {
		line := sc.Text()

		switch {
		case strings.TrimSpace(line) == "":
			flush()
		case line[0] != ' ' && line[0] != '\t':
			flush()

			fields := strings.Fields(line)
			thread := fields[0]

			if len(fields) > 1 {
				thread += " " + fields[1]
			}

			cur = &NativeStack{Thread: thread, Count: 1}
		case cur != nil:
			cur.Frames = append(cur.Frames, parsePerfFrame(strings.TrimSpace(line)))
		}
	}

	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("profile: read perf script output: %w", err)
	}

	flush()

	if len(out) == 0 {
		return nil, errors.New("profile: no samples with call graphs in perf script output")
	}

	return out, nil
}

// parsePerfFrame parses "7f0012345678 symbol+0x40 (dso)".
func parsePerfFrame(s string) NativeFrame {
	addr, rest, _ := strings.Cut(s, " ")

	var f NativeFrame
	if a, err := strconv.ParseUint(addr, 16, 64); err == nil {
		f.Addr = a
	}

	rest = strings.TrimSpace(rest)
	if i := strings.LastIndex(rest, " ("); i >= 0 && strings.HasSuffix(rest, ")") {
		rest = rest[:i]
	}

	if i := strings.LastIndex(rest, "+0x"); i > 0 {
		rest = rest[:i]
	}

	f.Name = rest

	return f
}

// NativeReport summarizes native samples.
type NativeReport struct {
	// Report covers the samples with wasm on the stack: those of the thread
	// running JavaScript, when it is not waiting. The stack of each is its
	// wasm frames plus, when it is in native code, its innermost frame, in
	// module "host" (category CatHost): Wasmtime builtins and trampolines,
	// Go host functions, memmove and the like.
	*Report

	// Total counts every sample; Idle the samples of waiting threads.
	Total int
	Idle  int
	// Background counts the other samples, of threads busy without wasm on
	// the stack, by activity: compiling wasm, Go garbage collection and
	// "other"; BackgroundFuncs by innermost frame.
	Background      []CategoryStat
	BackgroundFuncs []FuncStat
}

// Background activities of NativeReport.
const (
	BackgroundCompile = "wasm compilation"
	BackgroundGoGC    = "Go GC"
	BackgroundOther   = "other"
)

// HostModule is the module name of native frames in a NativeReport.
const HostModule = "host"

// idleLeaves are the functions threads wait in. macOS's sample records every
// thread whether it runs or not; these leaves are blocking system calls.
// read counts as waiting: in a Go program it is the thread waiting for
// signals (os/signal reads a pipe on macOS) or for input.
var idleLeaves = []string{
	"__psynch_cvwait", "__psynch_mutexwait", "__semwait_signal", "__workq_kernreturn",
	"kevent", "kevent64", "kevent_id", "mach_msg2_trap", "mach_msg_trap", "__select",
	"__ulock_wait", "__ulock_wait2", "poll", "read",
}

// AnalyzeNative summarizes native samples of a process that ran a runtime
// created with qngg.WithPerfMap. pm is the process's perf map, bound to the
// runtime's modules (PerfMap.Bind), which mods describes as well.
func AnalyzeNative(stacks []NativeStack, pm *PerfMap, mods []qngg.ProfileModule, opts Options) *NativeReport {
	a := &nativeAnalyzer{
		res:     newResolver(append(slices.Clone(mods), qngg.ProfileModule{Name: HostModule, Kind: "host"}), opts),
		pm:      pm,
		nr:      &NativeReport{Report: &Report{}},
		bg:      map[string]int{},
		bgFuncs: map[string]*FuncStat{},
		cache:   map[string]*funcInfo{},
	}
	a.c = newCounter(a.nr.Report)

	for _, st := range stacks {
		a.add(st)
	}

	return a.finish()
}

type nativeAnalyzer struct {
	res     *resolver
	pm      *PerfMap
	nr      *NativeReport
	c       *counter
	bg      map[string]int
	bgFuncs map[string]*FuncStat
	cache   map[string]*funcInfo
}

func (a *nativeAnalyzer) resolve(module, raw string) *funcInfo {
	key := module + "\x00" + raw

	fi := a.cache[key]
	if fi == nil {
		r := a.res.resolve(module, raw)
		fi = &r
		a.cache[key] = fi
	}

	return fi
}

func (a *nativeAnalyzer) add(st NativeStack) {
	a.nr.Total += st.Count

	if len(st.Frames) == 0 {
		return
	}

	leaf := st.Frames[len(st.Frames)-1]
	if isIdle(leaf.Name) {
		a.nr.Idle += st.Count

		return
	}

	frames := a.wasmFrames(st.Frames)
	if len(frames) == 0 {
		a.addBackground(st, leaf)

		return
	}

	if sym, ok := a.pm.Lookup(leaf.Addr); !ok || sym.Func < 0 {
		frames = slices.Insert(frames, 0, a.resolve(HostModule, nativeName(leaf, a.pm)))
	}

	a.nr.Samples += st.Count

	clear(a.c.seenFn)
	clear(a.c.seenCt)

	var innerJS *funcInfo

	for i, fi := range frames {
		a.c.add(fi, i == 0, st.Count)

		if innerJS == nil && fi.jsFunc {
			innerJS = fi
		}
	}

	a.c.addJS(innerJS, st.Count)
}

// wasmFrames resolves the wasm functions of frames, innermost first.
func (a *nativeAnalyzer) wasmFrames(frames []NativeFrame) []*funcInfo {
	var out []*funcInfo

	for _, f := range slices.Backward(frames) {
		sym, ok := a.pm.Lookup(f.Addr)
		if !ok || sym.Func < 0 {
			continue
		}

		module := sym.Module
		if module == "" {
			module = "unbound"
		}

		out = append(out, a.resolve(module, "<wasm function "+strconv.Itoa(sym.Func)+">"))
	}

	return out
}

// addBackground counts a busy stack without wasm.
func (a *nativeAnalyzer) addBackground(st NativeStack, leaf NativeFrame) {
	act := backgroundActivity(st.Frames)
	a.bg[act] += st.Count

	name := nativeName(leaf, a.pm)
	key := act + "\x00" + name

	fs := a.bgFuncs[key]
	if fs == nil {
		fs = &FuncStat{Name: name, Module: HostModule, Category: act}
		a.bgFuncs[key] = fs
	}

	fs.Self += st.Count
	fs.Total += st.Count
}

func (a *nativeAnalyzer) finish() *NativeReport {
	nr := a.nr
	a.c.flush(nr.Report)

	for act, n := range a.bg {
		nr.Background = append(nr.Background, CategoryStat{Category: act, Self: n, Total: n})
	}

	slices.SortFunc(nr.Background, func(a, b CategoryStat) int {
		if a.Self != b.Self {
			return b.Self - a.Self
		}

		return strings.Compare(a.Category, b.Category)
	})

	for _, fs := range a.bgFuncs {
		nr.BackgroundFuncs = append(nr.BackgroundFuncs, *fs)
	}

	slices.SortFunc(nr.BackgroundFuncs, func(a, b FuncStat) int {
		if a.Self != b.Self {
			return b.Self - a.Self
		}

		return strings.Compare(a.Name, b.Name)
	})

	return nr
}

func isIdle(name string) bool {
	return slices.Contains(idleLeaves, name)
}

// nativeName names a native frame: by its perf map entry for Wasmtime
// trampolines and builtins (without module and function indices), otherwise
// by the profiler's symbol.
func nativeName(f NativeFrame, pm *PerfMap) string {
	if sym, ok := pm.Lookup(f.Addr); ok {
		name := sym.Name
		if _, after, ok := strings.Cut(name, "]::"); ok {
			name = after
		}

		if i := strings.IndexByte(name, '['); i > 0 {
			name = name[:i]
		}

		return name
	}

	if f.Name == "" || f.Name == "???" || f.Name == "[unknown]" {
		return "(unknown)"
	}

	return RustPath(f.Name)
}

// RustPath makes a Rust symbol mangled in the v0 scheme ("_RNv..."), as
// Wasmtime's are in macOS sample output, readable by joining the identifiers
// it holds with "::":
// "_RNvMs8_NtCs2zXiwTEqucU_10rayon_core8registryNtB5_12WorkerThread15wait_until_cold"
// becomes "rayon_core::registry::WorkerThread::wait_until_cold". Generic
// arguments add their identifiers too. Other names are returned unchanged.
func RustPath(name string) string {
	if !strings.HasPrefix(name, "_R") {
		return name
	}

	var idents []string

	for i := 2; i < len(name); {
		c := name[i]

		switch {
		case c >= '0' && c <= '9':
			j := i
			for j < len(name) && name[j] >= '0' && name[j] <= '9' {
				j++
			}

			n, err := strconv.Atoi(name[i:j])
			if j < len(name) && name[j] == '_' {
				j++
			}

			if err != nil || n == 0 || j+n > len(name) {
				return name
			}

			idents = append(idents, name[j:j+n])
			i = j + n
		case c == 'B' || c == 's':
			// A back reference or a disambiguator: base-62 digits, then '_'.
			j := strings.IndexByte(name[i:], '_')
			if j < 0 {
				return name
			}

			i += j + 1
		default:
			i++
		}
	}

	if len(idents) == 0 {
		return name
	}

	return strings.Join(idents, "::")
}

// backgroundActivity tells what a thread without wasm on the stack is doing.
func backgroundActivity(frames []NativeFrame) string {
	for _, f := range frames {
		switch {
		case strings.Contains(f.Name, "cranelift"), strings.Contains(f.Name, "wasmtime_module_new"),
			strings.Contains(f.Name, "wasmtime_environ"), strings.Contains(f.Name, "wasmtime_cranelift"):
			return BackgroundCompile
		case strings.HasPrefix(f.Name, "runtime.gcBgMarkWorker"), strings.HasPrefix(f.Name, "runtime.bgsweep"),
			strings.HasPrefix(f.Name, "runtime.bgscavenge"), strings.HasPrefix(f.Name, "runtime.gcDrain"):
			return BackgroundGoGC
		}
	}

	return BackgroundOther
}
