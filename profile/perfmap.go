package profile

import (
	"bufio"
	"cmp"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/ironpark/qngg"
)

// PerfMap is a perf map (/tmp/perf-<pid>.map) written by a process running a
// runtime created with qngg.WithPerfMap: the address, size and name of every
// function Wasmtime compiled, module after module.
//
// Wasmtime names a function "wasm[0]::function[N]" (N counting imported
// functions) unless its module has a name section, which QuickJS and AOT
// modules lack, and gives every module index 0. ParsePerfMap splits the file
// into modules; Bind tells which module each one is.
type PerfMap struct {
	// Segments lists the modules of the file in order.
	Segments []PerfSegment

	syms []perfSym // sorted by start, without stale modules
}

// PerfSegment is a module of a perf map.
type PerfSegment struct {
	// Module and Kind are the name and kind of the qngg.ProfileModule the
	// segment was bound to, or empty.
	Module string
	Kind   string
	// Funcs is the number of functions of the segment; FirstIndex the N of
	// its first function's "wasm[0]::function[N]" (which is the number of
	// functions the module imports), or -1 if its functions are named.
	Funcs      int
	FirstIndex int
	// Start and End delimit the segment's code.
	Start, End uint64
	// Stale tells that a later module took over the segment's addresses: the
	// module was freed.
	Stale bool
}

type perfSym struct {
	start, end uint64
	name       string
	seg        int
	idx        int // defined function index, -1 for trampolines and builtins
}

// isPerfFunc tells whether a perf map entry is a wasm function rather than a
// trampoline, builtin or module_start stub Wasmtime adds to every module.
func isPerfFunc(name string) bool {
	return !strings.Contains(name, "trampoline") &&
		!strings.HasPrefix(name, "wasmtime_") &&
		!strings.HasPrefix(name, "module_start[") &&
		!strings.HasPrefix(name, "signatures[")
}

// perfFuncIndex parses N out of "wasm[M]::function[N]".
func perfFuncIndex(name string) (int, bool) {
	_, rest, ok := strings.Cut(name, "]::function[")
	if !ok || !strings.HasPrefix(name, "wasm[") {
		return 0, false
	}

	n, err := strconv.Atoi(strings.TrimSuffix(rest, "]"))

	return n, err == nil && strings.HasSuffix(rest, "]")
}

// ParsePerfMap reads a perf map. A module's entries are its functions in
// index order, then trampolines and builtins; a module starts at a function
// that follows those, that does not follow its predecessor in address or
// index, or that lies far from it.
func ParsePerfMap(r io.Reader) (*PerfMap, error) {
	b := &perfMapBuilder{prevFunc: -1}

	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)

	for line := 1; sc.Scan(); line++ {
		text := strings.TrimSpace(sc.Text())
		if text == "" {
			continue
		}

		s, err := parsePerfLine(text)
		if err != nil {
			return nil, fmt.Errorf("profile: perf map line %d: %w", line, err)
		}

		b.add(s)
	}

	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("profile: read perf map: %w", err)
	}

	return b.finish(), nil
}

var errPerfLine = errors.New("want hexadecimal address and size, then a name")

// parsePerfLine parses "address size name".
func parsePerfLine(text string) (perfSym, error) {
	fields := strings.SplitN(text, " ", 3)
	if len(fields) < 3 {
		return perfSym{}, errPerfLine
	}

	start, err1 := strconv.ParseUint(strings.TrimPrefix(fields[0], "0x"), 16, 64)
	size, err2 := strconv.ParseUint(strings.TrimPrefix(fields[1], "0x"), 16, 64)

	if err1 != nil || err2 != nil {
		return perfSym{}, errPerfLine
	}

	return perfSym{start: start, end: start + size, name: fields[2], idx: -1}, nil
}

// perfMapBuilder splits the entries of a perf map into segments.
type perfMapBuilder struct {
	segs     []PerfSegment
	all      []perfSym
	prevFunc int // index in all of the segment's last function, or -1
	prevEnd  uint64
	inFuncs  bool // the previous entry is a function
	pos      int  // position of the next function in the segment
}

func (b *perfMapBuilder) newSegment(start uint64) {
	b.segs = append(b.segs, PerfSegment{FirstIndex: -1, Start: start})
	b.pos = 0
	b.prevFunc = -1
}

// startsSegment tells whether function entry s starts a new segment.
func (b *perfMapBuilder) startsSegment(s perfSym, far bool) bool {
	if len(b.segs) == 0 || !b.inFuncs || far {
		return true
	}

	n, numbered := perfFuncIndex(s.name)
	if !numbered || b.prevFunc < 0 {
		return false
	}

	pn, ok := perfFuncIndex(b.all[b.prevFunc].name)

	return ok && n <= pn
}

func (b *perfMapBuilder) add(s perfSym) {
	far := s.start < b.prevEnd || s.start-b.prevEnd >= 1<<16

	if isPerfFunc(s.name) {
		if b.startsSegment(s, far) {
			b.newSegment(s.start)
		}

		seg := &b.segs[len(b.segs)-1]
		if n, numbered := perfFuncIndex(s.name); numbered && seg.FirstIndex < 0 {
			seg.FirstIndex = n - b.pos
		}

		s.idx = b.pos
		b.pos++
		seg.Funcs++
		b.inFuncs = true
		b.prevFunc = len(b.all)
	} else {
		if len(b.segs) == 0 || (far && !b.inFuncs) {
			// Entries outside any module's functions.
			b.newSegment(s.start)
		}

		b.inFuncs = false
	}

	s.seg = len(b.segs) - 1
	b.segs[s.seg].End = max(b.segs[s.seg].End, s.end)
	b.prevEnd = s.end
	b.all = append(b.all, s)
}

// finish returns the perf map, leaving out the entries of stale segments.
func (b *perfMapBuilder) finish() *PerfMap {
	markStale(b.segs)

	pm := &PerfMap{Segments: b.segs}

	for _, s := range b.all {
		if !b.segs[s.seg].Stale {
			pm.syms = append(pm.syms, s)
		}
	}

	slices.SortFunc(pm.syms, func(a, b perfSym) int { return cmp.Compare(a.start, b.start) })

	return pm
}

// markStale marks the segments whose addresses a later segment reuses.
func markStale(segs []PerfSegment) {
	for i := range segs {
		a := &segs[i]

		for j := i + 1; j < len(segs); j++ {
			b := &segs[j]
			if b.Start < a.End && a.Start < b.End {
				a.Stale = true

				break
			}
		}
	}
}

// Bind names the segments after mods, the modules of the runtime that wrote
// the perf map (qngg.Runtime.ProfileModules), and returns how many segments
// with functions it could not bind. Modules are compiled, hence appear in the
// file, in about the order they are instantiated: each segment is bound to
// the first module not yet bound with as many functions and, when the
// segment's functions are numbered, as many imported functions.
func (pm *PerfMap) Bind(mods []qngg.ProfileModule) int {
	used := make([]bool, len(mods))
	unbound := 0

	for i := range pm.Segments {
		seg := &pm.Segments[i]
		if seg.Funcs == 0 {
			continue
		}

		found := false

		for j := range mods {
			m := &mods[j]
			if used[j] || (m.NumFuncs != 0 && int(m.NumFuncs) != seg.Funcs) ||
				(seg.FirstIndex >= 0 && int(m.FuncImports) != seg.FirstIndex) ||
				(m.NumFuncs == 0 && seg.FirstIndex < 0) {
				continue
			}

			used[j] = true
			seg.Module, seg.Kind = m.Name, m.Kind
			found = true

			break
		}

		if !found {
			unbound++
		}
	}

	return unbound
}

// PerfSymbol is what a perf map says about an address.
type PerfSymbol struct {
	// Module and Kind name the bound module of the address's segment; they
	// are empty if the segment is not bound.
	Module string
	Kind   string
	// Name is the entry's name in the perf map.
	Name string
	// Func is the defined index of the function, or -1 for trampolines and
	// builtins.
	Func int
}

// Lookup returns the entry of the perf map holding addr, if any. Entries of
// modules freed before the file ended (see PerfSegment.Stale) are left out.
func (pm *PerfMap) Lookup(addr uint64) (PerfSymbol, bool) {
	i, _ := slices.BinarySearchFunc(pm.syms, addr, func(s perfSym, a uint64) int {
		switch {
		case s.end <= a:
			return -1
		case s.start > a:
			return 1
		default:
			return 0
		}
	})
	if i >= len(pm.syms) || pm.syms[i].start > addr || pm.syms[i].end <= addr {
		return PerfSymbol{}, false
	}

	s := pm.syms[i]
	seg := pm.Segments[s.seg]

	return PerfSymbol{Module: seg.Module, Kind: seg.Kind, Name: s.name, Func: s.idx}, true
}
