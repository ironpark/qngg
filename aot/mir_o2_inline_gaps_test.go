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

	oldInl := o2AllOverInlines
	o2AllOverInlines = true

	defer func() {
		o2AllOverInlines = oldInl
		o2InlineMisses = nil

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

		l := o2MeasureLoad(t, w, true)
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

	oldInl := o2AllOverInlines
	o2AllOverInlines = true

	defer func() {
		o2AllOverInlines = oldInl
		o2CompiledHook = nil

	}()

	o2CompiledHook = func(line int, f *mir.Func) {
		if lines[line] {
			fmt.Fprintf(os.Stderr, "=== L%d %s\n%s\n", line, f.Name, mir.Format(f))
		}
	}

	for _, w := range mirMeasureWorkloads(t) {
		if w.name == os.Getenv("QNGG_MIR_MEASURE_ONLY") {
			_ = o2MeasureLoad(t, w, true)
		}
	}
}
