package main

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/qngg/benchmarks/internal/workload"
	"github.com/ironpark/qngg/profile"
)

// suiteResult holds the phases of a workload.
type suiteResult struct {
	Name     string
	Guest    *guestSummary
	Native   *nativeResult
	Overhead *workload.OverheadResult
	Errors   []string
}

// report is the whole report.
type report struct {
	cfg               *config
	args              []string
	machine           machine
	sampler           string
	started, finished time.Time
	loadStart         string
	loadEnd           string
	suites            []*suiteResult
}

// summaryGroups are the columns of the cross-suite summary, by category.
var summaryGroups = []struct {
	title string
	cats  []string
}{
	{"compiled JS", []string{profile.CatAOTTier1, profile.CatAOTSpec, profile.CatTier2, profile.CatAOTShared}},
	{"regexp (JIT + lre)", []string{profile.CatRegExpJIT, profile.CatRegExp}},
	{"AOT helpers", []string{profile.CatAOTRuntime}},
	{"property", []string{profile.CatProperty}},
	{"GC", []string{profile.CatGC}},
	{"alloc", []string{profile.CatAllocator}},
	{"strings", []string{profile.CatStrings}},
	{"builtins, JS_*", []string{profile.CatBuiltins, profile.CatQuickJSAPI}},
	{"interp.", []string{profile.CatInterpreter}},
	{"host", []string{profile.CatHost}},
}

func pct(n, total int) string {
	if total == 0 {
		return "-"
	}

	return fmt.Sprintf("%.1f", 100*float64(n)/float64(total))
}

// cell escapes text for a Markdown table cell.
func cell(s string) string {
	return strings.NewReplacer("|", `\|`, "\n", " ", "<", "&lt;", ">", "&gt;").Replace(s)
}

func catSelf(rep *profile.Report) map[string]int {
	m := map[string]int{}

	if rep != nil {
		for _, c := range rep.Categories {
			m[c.Category] = c.Self
		}
	}

	return m
}

func (r *report) markdown() string {
	var b strings.Builder

	r.writeHeader(&b)
	r.writeSummary(&b)
	r.writeOverhead(&b)

	for _, s := range r.suites {
		r.writeSuite(&b, s)
	}

	return b.String()
}

func (r *report) writeHeader(b *strings.Builder) {
	cfg := r.cfg
	m := r.machine

	fmt.Fprintf(b, "# qngg profile report: %s\n\n", cfg.set)
	fmt.Fprintf(b, "Generated %s by `%s` in %v.\n\n",
		r.started.Format("2006-01-02 15:04:05 MST"),
		strings.Join(append([]string{"profile-report"}, r.args...), " "),
		r.finished.Sub(r.started).Round(time.Second))
	fmt.Fprintf(b, "## Machine\n\n| | |\n|---|---|\n")
	fmt.Fprintf(b, "| OS / arch | %s / %s |\n| CPU | %s (%d logical CPUs) |\n| memory | %s |\n",
		m.OS, m.Arch, cell(m.CPU), m.CPUs, m.Memory)
	fmt.Fprintf(b, "| Go | %s |\n| Wasmtime | %s |\n| qngg commit | %s |\n", m.Go, m.Wasmtime, m.Commit)
	fmt.Fprintf(b, "| load average (1, 5, 15 min) at start | %s |\n| load average at end | %s |\n",
		r.loadStart, r.loadEnd)

	const skipped = "skipped"

	native := skipped
	if r.sampler != "" {
		native = fmt.Sprintf("%s for %v per workload, every ~1 ms", r.sampler, cfg.nativeDur)
	}

	guest := skipped
	if !cfg.noGuest {
		guest = fmt.Sprintf("%v per workload, every %v", cfg.guestDur, cfg.interval)
	}

	overhead := skipped
	if !cfg.noOverhead {
		overhead = fmt.Sprintf("%v per configuration", cfg.overDur)
	}

	fmt.Fprintf(b, "| native sampling | %s |\n| guest profiles | %s |\n| overhead | %s |\n", native, guest, overhead)
	fmt.Fprintf(b, "| warm-up | %v to %v, until the store's module count is stable for 3 iterations |\n\n",
		cfg.warmup, cfg.warmupMax)

	b.WriteString(`## How to read this report

- **Native (primary).** The workload runs in a loop in its own process on a runtime with
  ` + "`qngg.WithPerfMap`" + ` while the native sampler records the whole process. JIT frames are
  resolved through Wasmtime's perf map, the runtime's module list and qjs.symbols. This is
  unbiased, and it sees host time: Go callbacks, Wasmtime builtins and trampolines, memmove.
  Percentages are of the samples with wasm on the stack (the JavaScript thread while busy).
  Samples of threads without wasm (background compilation, Go GC) are counted separately
  under "background".
- **Guest (secondary).** Wasmtime's guest profiler samples only at epoch checks, which are
  at function entries and loop headers. A loop-free function's own time is credited to
  the next check, so callers' loops and callee entries are overweighted and leaf functions
  underweighted. Host time is invisible. Use guest profiles for the JavaScript-level
  inclusive view and for flame graphs: open ` + "`<workload>.guest.json`" + ` at
  https://profiler.firefox.com.
- **self%** counts samples whose innermost frame is in the row; **total%** counts samples
  with the row anywhere on the stack. **JS functions** attribute each sample to the innermost
  compiled JavaScript function on the stack, including the runtime helpers, builtins and
  allocator it calls.
- Category rules: ` + "`profile.DefaultRules`" + `. See docs/profiling.md.

`)
}

func (r *report) writeSummary(b *strings.Builder) {
	b.WriteString("## Summary (native self %, busy JavaScript thread)\n\n| workload | ms/iter |")

	for _, g := range summaryGroups {
		fmt.Fprintf(b, " %s |", g.title)
	}

	b.WriteString(" other | top function (self %) | background busy % |\n|---|---:|")

	for range summaryGroups {
		b.WriteString("---:|")
	}

	b.WriteString("---:|---|---:|\n")

	for _, s := range r.suites {
		fmt.Fprintf(b, "| [%s](#%s) | %s |", s.Name, strings.ToLower(s.Name), msPerIter(s))

		if s.Native == nil {
			for range len(summaryGroups) + 1 {
				b.WriteString(" - |")
			}

			b.WriteString(" - | - |\n")

			continue
		}

		rep := s.Native.Report
		cats := catSelf(rep.Report)
		rest := rep.Samples

		for _, g := range summaryGroups {
			n := 0
			for _, c := range g.cats {
				n += cats[c]
			}

			rest -= n
			fmt.Fprintf(b, " %s |", pct(n, rep.Samples))
		}

		top := "-"
		if len(rep.Funcs) > 0 {
			top = fmt.Sprintf("%s (%s)", cell(rep.Funcs[0].Name), pct(rep.Funcs[0].Self, rep.Samples))
		}

		bg := 0
		for _, c := range rep.Background {
			bg += c.Self
		}

		fmt.Fprintf(b, " %s | %s | %s |\n", pct(rest, rep.Samples), top, pct(bg, rep.Total-rep.Idle))
	}

	b.WriteString("\n\"ms/iter\" is from the plain overhead run (or the native run without one). " +
		"\"background busy %\" is the share of non-idle samples on threads without wasm.\n\n")
}

func msPerIter(s *suiteResult) string {
	switch {
	case s.Overhead != nil:
		return fmt.Sprintf("%.2f", s.Overhead.MsPerIter[workload.OverheadPlain])
	case s.Native != nil:
		return fmt.Sprintf("%.2f", s.Native.Run.MsPerIter)
	default:
		return "-"
	}
}

func (r *report) writeOverhead(b *strings.Builder) {
	if r.cfg.noOverhead {
		return
	}

	b.WriteString("## Overhead (ms per iteration)\n\n")
	b.WriteString("| workload | plain | WithPerfMap | WithProfiling | sampling every " +
		r.cfg.interval.String() + " |\n")
	b.WriteString("|---|---:|---:|---:|---:|\n")

	for _, s := range r.suites {
		o := s.Overhead
		if o == nil {
			fmt.Fprintf(b, "| %s | - | - | - | - |\n", s.Name)

			continue
		}

		base := o.MsPerIter[workload.OverheadPlain]
		fmt.Fprintf(b, "| %s | %.2f |", s.Name, base)

		for _, c := range []string{workload.OverheadPerfMap, workload.OverheadProfiling, workload.OverheadSampling} {
			ms := o.MsPerIter[c]
			fmt.Fprintf(b, " %.2f (%+.1f%%) |", ms, 100*(ms/base-1))
		}

		b.WriteString("\n")
	}

	b.WriteString("\nEach configuration runs in a fresh runtime after its own warm-up, one after another " +
		"in one process; differences of a few percent are within noise on a loaded machine.\n\n")
}

func (r *report) writeSuite(b *strings.Builder, s *suiteResult) {
	fmt.Fprintf(b, "## %s\n\n", s.Name)

	for _, e := range s.Errors {
		fmt.Fprintf(b, "> **Failed:** %s\n\n", cell(e))
	}

	n, g := s.Native, s.Guest

	if n != nil {
		rep := n.Report
		fmt.Fprintf(b, "Native (%s): %d samples, %d idle, %d with wasm on the stack; %d iterations at %.2f ms/iter "+
			"while sampled; perf map: %d modules, %d not in the store.\n\n",
			n.Sampler, rep.Total, rep.Idle, rep.Samples, n.Run.Iters, n.Run.MsPerIter, n.Segments, n.Unbound)
	}

	if g != nil {
		fmt.Fprintf(b, "Guest: %d samples over %d iterations (%.2f ms/iter while profiled), after %d warm-up iterations; "+
			"%d modules covered, %d not covered.\n\n",
			g.Samples, g.Iters, g.MsPerIter, g.Warm, len(g.Modules), g.Uncovered)
	}

	if stats := suiteStats(s); stats != "" {
		fmt.Fprintf(b, "<details><summary>AOT stats</summary>\n\n```\n%s\n```\n\n</details>\n\n", stats)
	}

	writeCategories(b, n, g)
	r.writeTopFuncs(b, n)
	r.writeJSFuncs(b, n, g)
	r.writeBackground(b, n)
	r.writeArtifacts(b, s)
}

func suiteStats(s *suiteResult) string {
	switch {
	case s.Native != nil && s.Native.Run.Stats != "":
		return s.Native.Run.Stats
	case s.Guest != nil:
		return s.Guest.Stats
	default:
		return ""
	}
}

func writeCategories(b *strings.Builder, n *nativeResult, g *guestSummary) {
	if n == nil && g == nil {
		return
	}

	type row struct {
		cat                          string
		nSelf, nTotal, gSelf, gTotal int
	}

	rows := map[string]*row{}
	get := func(c string) *row {
		if rows[c] == nil {
			rows[c] = &row{cat: c}
		}

		return rows[c]
	}

	var nSamples, gSamples int

	if n != nil {
		nSamples = n.Report.Samples

		for _, c := range n.Report.Categories {
			get(c.Category).nSelf, get(c.Category).nTotal = c.Self, c.Total
		}
	}

	if g != nil {
		gSamples = g.Report.Samples

		for _, c := range g.Report.Categories {
			get(c.Category).gSelf, get(c.Category).gTotal = c.Self, c.Total
		}
	}

	list := make([]*row, 0, len(rows))
	for _, r := range rows {
		list = append(list, r)
	}

	slices.SortFunc(list, func(a, b *row) int {
		if a.nSelf != b.nSelf {
			return b.nSelf - a.nSelf
		}

		if a.gSelf != b.gSelf {
			return b.gSelf - a.gSelf
		}

		return strings.Compare(a.cat, b.cat)
	})

	b.WriteString("### Categories\n\n| category | native self % | native total % | guest self % | guest total % |\n")
	b.WriteString("|---|---:|---:|---:|---:|\n")

	for _, r := range list {
		fmt.Fprintf(b, "| %s | %s | %s | %s | %s |\n", cell(r.cat),
			pct(r.nSelf, nSamples), pct(r.nTotal, nSamples), pct(r.gSelf, gSamples), pct(r.gTotal, gSamples))
	}

	b.WriteString("\n")

	if g != nil && g.Report.Empty > 0 {
		fmt.Fprintf(b, "Guest samples without a covered frame: %s %%.\n\n", pct(g.Report.Empty, gSamples))
	}
}

func (r *report) writeTopFuncs(b *strings.Builder, n *nativeResult) {
	if n == nil {
		return
	}

	rep := n.Report

	fmt.Fprintf(b, "### Top %d native self functions\n\n", r.cfg.top)
	b.WriteString("| self % | total % | function | module | category |\n")
	b.WriteString("|---:|---:|---|---|---|\n")

	for i, f := range rep.Funcs {
		if i == r.cfg.top {
			break
		}

		fmt.Fprintf(b, "| %s | %s | %s | %s | %s |\n", pct(f.Self, rep.Samples), pct(f.Total, rep.Samples),
			cell(f.Name), cell(f.Module), cell(f.Category))
	}

	b.WriteString("\n")
}

func (r *report) writeJSFuncs(b *strings.Builder, n *nativeResult, g *guestSummary) {
	if n == nil && g == nil {
		return
	}

	type row struct {
		name, module string
		native, gst  int
	}

	rows := map[string]*row{}
	get := func(f profile.FuncStat) *row {
		key := f.Module + "\x00" + f.Name
		if rows[key] == nil {
			rows[key] = &row{name: f.Name, module: f.Module}
		}

		return rows[key]
	}

	var nSamples, gSamples int

	if n != nil {
		nSamples = n.Report.Samples

		for _, f := range n.Report.JSFuncs {
			get(f).native = f.Self
		}
	}

	if g != nil {
		gSamples = g.Report.Samples

		for _, f := range g.Report.JSFuncs {
			get(f).gst = f.Self
		}
	}

	list := make([]*row, 0, len(rows))
	for _, r := range rows {
		list = append(list, r)
	}

	slices.SortFunc(list, func(a, b *row) int {
		if a.gst != b.gst {
			return b.gst - a.gst
		}

		if a.native != b.native {
			return b.native - a.native
		}

		return strings.Compare(a.module+a.name, b.module+b.name)
	})

	fmt.Fprintf(b, "### Top %d JS functions (inclusive of the helpers they call)\n\n", r.cfg.top)
	b.WriteString("| guest % | native % | JS function | module |\n|---:|---:|---|---|\n")

	for i, row := range list {
		if i == r.cfg.top {
			break
		}

		fmt.Fprintf(b, "| %s | %s | %s | %s |\n",
			pct(row.gst, gSamples), pct(row.native, nSamples), cell(row.name), cell(row.module))
	}

	b.WriteString("\nSorted by the guest view; module names (kind#N) are per process and differ between " +
		"the guest and native runs when tier-up happened in a different order.\n\n")
}

func (r *report) writeBackground(b *strings.Builder, n *nativeResult) {
	if n == nil || len(n.Report.Background) == 0 {
		return
	}

	rep := n.Report
	busy := rep.Total - rep.Idle

	b.WriteString("### Background (threads without wasm, % of non-idle samples)\n\n| activity | % |\n|---|---:|\n")

	for _, c := range rep.Background {
		fmt.Fprintf(b, "| %s | %s |\n", c.Category, pct(c.Self, busy))
	}

	b.WriteString("\n| % | top background function | activity |\n|---:|---|---|\n")

	for i, f := range rep.BackgroundFuncs {
		if i == 5 {
			break
		}

		fmt.Fprintf(b, "| %s | %s | %s |\n", pct(f.Self, busy), cell(f.Name), f.Category)
	}

	b.WriteString("\n")
}

func (r *report) writeArtifacts(b *strings.Builder, s *suiteResult) {
	var files []string

	for _, ext := range []string{
		extNativeText, extNativeSummary, extNativeRun, extPerfMap, ".sample.txt", ".perf.txt",
		extGuestText, extGuestProfile, extGuestSummary, extOverhead,
	} {
		if fileExists(artifact(r.cfg.outDir, s.Name, ext)) {
			name := s.Name + ext
			files = append(files, fmt.Sprintf("[%s](%s)", name, filepath.ToSlash(name)))
		}
	}

	if len(files) > 0 {
		fmt.Fprintf(b, "Artifacts: %s\n\n", strings.Join(files, ", "))
	}
}
