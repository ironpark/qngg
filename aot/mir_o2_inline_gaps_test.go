package aot

import (
	"cmp"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/qngg/aot/internal/mir"
)

// TestMIRO2InlineGaps loads workloads with O2 taking every function, the
// inline deferral off (QNGG_MIR_O2_ALL_INLINES), and logs the Tier 1.5
// inline targets O2 does not inline: a histogram of the reasons and the
// misses per caller (source lines; depth 0 is the compiled function's own
// call). It only runs with QNGG_MIR_O2_INLINE_GAPS=1 (QNGG_MIR_MEASURE_ONLY
// as for TestMIRO2Measure, default richards and deltablue).
func TestMIRO2InlineGaps(t *testing.T) {
	if os.Getenv("QNGG_MIR_O2_INLINE_GAPS") == "" {
		t.Skip("set QNGG_MIR_O2_INLINE_GAPS=1")
	}

	only := map[string]bool{}

	for w := range strings.SplitSeq(os.Getenv("QNGG_MIR_MEASURE_ONLY"), ",") {
		if w != "" {
			only[w] = true
		}
	}

	if len(only) == 0 {
		only = map[string]bool{"richards": true, "deltablue": true}
	}

	oldAll, oldInl := o2DeferToTier15, o2AllOverInlines
	o2DeferToTier15, o2AllOverInlines = false, true

	defer func() {
		o2DeferToTier15, o2AllOverInlines = oldAll, oldInl
		o2InlineMisses = nil
		mirOverride.Store(0)
	}()

	type miss struct {
		caller, callee, depth int
		why                   string
	}

	for _, w := range mirMeasureWorkloads(t) {
		if !only[w.name] {
			continue
		}

		var (
			mu     sync.Mutex
			misses = map[miss]int{}
		)

		o2InlineMisses = func(caller, callee, depth int, why string) {
			mu.Lock()
			misses[miss{caller, callee, depth, why}]++
			mu.Unlock()
		}

		l := o2MeasureLoad(t, w, mirO2, true)
		o2InlineMisses = nil

		mu.Lock()

		hist := map[string]int{}
		deferred := 0

		for m, n := range misses {
			if m.depth < 0 {
				deferred += n

				continue
			}

			hist[fmt.Sprintf("d%d %s", min(m.depth, 1), m.why)] += n
		}

		t.Logf("%s: O2 %d/%d functions, inlined %d; functions where Tier 1.5 inlines more: %d",
			w.name, l.spec.AltFuncs, l.spec.Funcs, l.o2.Inlined, deferred)

		for _, k := range slices.SortedFunc(maps.Keys(hist), func(a, b string) int {
			return cmp.Or(hist[b]-hist[a], strings.Compare(a, b))
		}) {
			t.Logf("  %5d  %s", hist[k], k)
		}

		keys := slices.SortedFunc(maps.Keys(misses), func(a, b miss) int {
			return cmp.Or(a.caller-b.caller, a.depth-b.depth, a.callee-b.callee, strings.Compare(a.why, b.why))
		})

		for _, m := range keys {
			t.Logf("  caller L%-5d callee L%-5d depth %2d  %-40s x%d", m.caller, m.callee, m.depth, m.why, misses[m])
		}

		mu.Unlock()
	}
}

// TestMIRO2InlineBisect measures, per function that O2 everywhere leaves
// to Tier 1.5 because Tier 1.5 inlines more of its calls, what O2 taking
// it costs: O2 everywhere (the deferral on) plus that one function,
// against Tier 1.5, interleaved (QNGG_MIR_O2_INLINE_BISECT=1;
// QNGG_MIR_MEASURE_ONLY, QNGG_MIR_MEASURE_ROUNDS as for TestMIRO2Measure).
func TestMIRO2InlineBisect(t *testing.T) {
	if os.Getenv("QNGG_MIR_O2_INLINE_BISECT") == "" {
		t.Skip("set QNGG_MIR_O2_INLINE_BISECT=1")
	}

	rounds := 5
	if n, err := strconv.Atoi(os.Getenv("QNGG_MIR_MEASURE_ROUNDS")); err == nil {
		rounds = n
	}

	only := map[string]bool{}

	for w := range strings.SplitSeq(os.Getenv("QNGG_MIR_MEASURE_ONLY"), ",") {
		if w != "" {
			only[w] = true
		}
	}

	oldAll, oldInl, oldLines := o2DeferToTier15, o2AllOverInlines, o2OnlyLines

	defer func() {
		o2DeferToTier15, o2AllOverInlines, o2OnlyLines = oldAll, oldInl, oldLines
		o2InlineMisses, o2CompiledHook = nil, nil
		mirOverride.Store(0)
	}()

	for _, w := range mirMeasureWorkloads(t) {
		if len(only) > 0 && !only[w.name] {
			continue
		}

		var (
			mu       sync.Mutex
			compiled = map[int]bool{}
			deferred = map[int]bool{}
		)

		o2CompiledHook = func(line int, _ *mir.Func) {
			mu.Lock()
			compiled[line] = true
			mu.Unlock()
		}
		o2InlineMisses = func(caller, _, depth int, _ string) {
			if depth < 0 {
				mu.Lock()
				deferred[caller] = true
				mu.Unlock()
			}
		}

		o2DeferToTier15, o2AllOverInlines = false, true
		_ = o2MeasureLoad(t, w, mirO2, true)

		mu.Lock()
		base := map[int]bool{}

		for l := range compiled {
			if !deferred[l] {
				base[l] = true
			}
		}

		extra := slices.Sorted(maps.Keys(deferred))
		mu.Unlock()

		o2CompiledHook, o2InlineMisses = nil, nil

		type variant struct {
			name string
			load *o2Load
		}

		o2DeferToTier15, o2AllOverInlines = true, false
		vs := []variant{{"T1.5", o2MeasureLoad(t, w, -1, true)}}

		o2DeferToTier15, o2AllOverInlines, o2OnlyLines = false, true, base
		vs = append(vs, variant{"base", o2MeasureLoad(t, w, mirO2, true)})

		for _, e := range extra {
			lines := maps.Clone(base)
			lines[e] = true
			o2OnlyLines = lines
			vs = append(vs, variant{fmt.Sprintf("+L%d", e), o2MeasureLoad(t, w, mirO2, true)})
		}

		// QNGG_MIR_BISECT_DROP: every function compiled but one of these
		// lines (which Tier 1.5 compiles).
		for d := range strings.SplitSeq(os.Getenv("QNGG_MIR_BISECT_DROP"), ",") {
			n, err := strconv.Atoi(d)
			if err != nil {
				continue
			}

			mu.Lock()
			lines := maps.Clone(compiled)
			mu.Unlock()
			delete(lines, n)
			o2OnlyLines = lines
			vs = append(vs, variant{fmt.Sprintf("-L%d", n), o2MeasureLoad(t, w, mirO2, true)})
		}

		o2OnlyLines = nil
		vs = append(vs, variant{"all", o2MeasureLoad(t, w, mirO2, true)})
		o2DeferToTier15, o2AllOverInlines = true, false

		reps := max(1, int(150*time.Millisecond/max(vs[0].load.once, time.Microsecond)))
		ratios := make([][]float64, len(vs))

		for r := range rounds {
			d := make([]time.Duration, len(vs))

			for k := range vs {
				i := (k + r) % len(vs)
				t0 := time.Now()

				for range reps {
					vs[i].load.run()
				}

				d[i] = time.Since(t0)
			}

			for i := range vs {
				ratios[i] = append(ratios[i], float64(d[i])/float64(d[0]))
			}
		}

		for i, v := range vs[1:] {
			r := ratios[i+1]
			slices.Sort(r)
			t.Logf("%s %-8s %.3f (%d/%d O2, inlined %d)", w.name, v.name, r[len(r)/2],
				v.load.spec.AltFuncs, v.load.spec.Funcs, v.load.o2.Inlined)
		}
	}
}

// TestMIRO2DumpLine loads the workload QNGG_MIR_MEASURE_ONLY names with O2
// everywhere and the inline deferral off, and prints the MIR O2 compiled
// for the functions at the source lines QNGG_MIR_DUMP_LINES lists (a
// debugging aid).
func TestMIRO2DumpLine(t *testing.T) {
	sel := os.Getenv("QNGG_MIR_DUMP_LINES")
	if sel == "" {
		t.Skip("set QNGG_MIR_DUMP_LINES=line,...")
	}

	lines := map[int]bool{}

	for s := range strings.SplitSeq(sel, ",") {
		if n, err := strconv.Atoi(s); err == nil {
			lines[n] = true
		}
	}

	oldAll, oldInl := o2DeferToTier15, o2AllOverInlines
	o2DeferToTier15, o2AllOverInlines = false, true

	defer func() {
		o2DeferToTier15, o2AllOverInlines = oldAll, oldInl
		o2CompiledHook = nil
		mirOverride.Store(0)
	}()

	o2CompiledHook = func(line int, f *mir.Func) {
		if lines[line] {
			fmt.Fprintf(os.Stderr, "=== L%d %s\n%s\n", line, f.Name, mir.Format(f))
		}
	}

	for _, w := range mirMeasureWorkloads(t) {
		if w.name == os.Getenv("QNGG_MIR_MEASURE_ONLY") {
			_ = o2MeasureLoad(t, w, mirO2, true)
		}
	}
}
