package aot

import (
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/qngg/aot/internal/baseline"
)

// declinedFunc is what an O2-everywhere load saw of a function its
// admission declined (measurements).
type declinedFunc struct {
	line, insts                           int
	name                                  string
	gets, puts, unboxed, gconsts, removed int
	pruned, loops, calls, times           int
	// The Tier 1.5 compile of the function (t15decl): whether it kept
	// it and its sites.
	t15                            bool
	t15Inl, t15Intr, t15Unb, t15CS int
	t15Reuse, t15GC, t15Direct     int
}

// TestMIRO2AdmitBisect measures, per function O2 everywhere's admission
// declines (default policy), what taking it gains: O2 everywhere plus
// that function forced in (QNGG_MIR_O2_POLICY's force lines), against
// Tier 1.5, interleaved; with the default, all declined forced in, and
// the declined left to Tier 1.5 (t15decl) as references. It prints what
// O2 and Tier 1.5 saw of each declined function. QNGG_MIR_O2_ADMIT_BISECT
// =1 runs it (with QNGG_MIR_O2_ALL=1); QNGG_MIR_MEASURE_ONLY,
// QNGG_MIR_MEASURE_ROUNDS as for TestMIRO2Measure; QNGG_MIR_BISECT_MAX
// bounds the functions measured one by one (default 40, the most
// instructions first is not a ranking: by line); QNGG_MIR_BISECT_LINES
// names them instead.
func TestMIRO2AdmitBisect(t *testing.T) {
	if os.Getenv("QNGG_MIR_O2_ADMIT_BISECT") == "" {
		t.Skip("set QNGG_MIR_O2_ADMIT_BISECT=1")
	}

	rounds := 5
	if n, err := strconv.Atoi(os.Getenv("QNGG_MIR_MEASURE_ROUNDS")); err == nil {
		rounds = n
	}

	maxFns := 40
	if n, err := strconv.Atoi(os.Getenv("QNGG_MIR_BISECT_MAX")); err == nil {
		maxFns = n
	}

	var pick []int

	for s := range strings.SplitSeq(os.Getenv("QNGG_MIR_BISECT_LINES"), ",") {
		if n, err := strconv.Atoi(s); err == nil {
			pick = append(pick, n)
		}
	}

	only := map[string]bool{}

	for w := range strings.SplitSeq(os.Getenv("QNGG_MIR_MEASURE_ONLY"), ",") {
		if w != "" {
			only[w] = true
		}
	}

	defer mirOverride.Store(0)
	defer func(p o2Policy) { o2PolicyKnob = p }(o2PolicyKnob)
	defer func() { o2AdmitHook, o2GiveUpHook, specBatchObserver = nil, nil, nil }()

	for _, w := range mirMeasureWorkloads(t) {
		if len(only) > 0 && !only[w.name] {
			continue
		}

		var (
			mu       sync.Mutex
			declined = map[int]*declinedFunc{}
		)

		o2AdmitHook = func(p *o2Prepared, why string) {
			if why != "" {
				return
			}

			mu.Lock()
			defer mu.Unlock()

			d := declined[p.fn.Line]
			if d == nil {
				d = &declinedFunc{line: p.fn.Line, insts: len(p.fn.Insts), name: p.f.Name}
				declined[p.fn.Line] = d
			}

			st := &p.spec
			d.gets, d.puts, d.unboxed, d.gconsts = st.Gets, st.Puts, st.Unboxed, st.GConsts
			d.removed, d.pruned, d.loops = max(p.shapeReuse, p.gvn.Values), st.Pruned, p.loops.Loops
			d.calls = directCallCount(p.bfb)
			d.times++
		}

		gaveUp := map[int]string{}
		o2GiveUpHook = func(e *specEntry) {
			fn := e.fn()
			if fn == nil {
				return
			}

			// The instructions that deopted, by opcode.
			var ops []string

			for _, in := range fn.Insts {
				if e.o2.slow[int32(in.PC)] {
					ops = append(ops, fmt.Sprintf("%d:%v", in.PC, in.Op))
				}
			}

			mu.Lock()
			gaveUp[fn.Line] = fmt.Sprintf("rec %d slow %v", e.o2.recompiles, ops)
			mu.Unlock()
		}

		o2PolicyKnob = parseO2Policy("")
		def := o2MeasureLoad(t, w, mirO2, true)
		o2AdmitHook, o2GiveUpHook = nil, nil

		t.Logf("%s: given up (line: recompiles): %v", w.name, gaveUp)

		mu.Lock()
		lines := slices.Sorted(maps.Keys(declined))
		mu.Unlock()

		// Tier 1.5's view of the declined functions.
		specBatchObserver = func(
			m *specManager, group []specJob, items []baseline.SpecBatchItem, out *baseline.SpecBatchOutput, _ time.Duration,
		) {
			mu.Lock()
			defer mu.Unlock()

			for _, it := range out.Items {
				job := group[it.ItemIndex]
				if it.Alt || job.fn == nil || declined[job.fn.Line] == nil {
					continue
				}

				d := declined[job.fn.Line]
				d.t15 = true
				d.t15Inl, d.t15Intr, d.t15Unb, d.t15CS = it.InlinedSites, it.IntrinsicSites, it.SpecUnboxedFields,
					it.ConstShapeSites
				d.t15Reuse, d.t15GC, d.t15Direct = it.ShapeChecksReused, it.GlobalConstSites, it.DirectBatchCalls
			}
		}

		o2PolicyKnob = parseO2PolicyLines("t15decl")
		t15d := o2MeasureLoad(t, w, mirO2, true)
		specBatchObserver = nil

		t.Logf("%s: %d declined functions", w.name, len(lines))

		for _, l := range lines {
			d := declined[l]
			t.Logf("  L%-6d %-28s insts %4d gets %2d puts %2d unb %d gc %d rem %d pruned %d loops %d calls %d x%d"+
				" | T1.5 %t inl %d intr %d unb %d cs %d reuse %d gc %d direct %d",
				l, d.name, d.insts, d.gets, d.puts, d.unboxed, d.gconsts, d.removed, d.pruned, d.loops, d.calls,
				d.times, d.t15, d.t15Inl, d.t15Intr, d.t15Unb, d.t15CS, d.t15Reuse, d.t15GC, d.t15Direct)
		}

		type variant struct {
			name string
			load *o2Load
		}

		o2PolicyKnob = parseO2Policy("")
		vs := []variant{{"T1.5", o2MeasureLoad(t, w, -1, true)}, {"default", def}, {"t15decl", t15d}}

		all := parseO2Policy("")
		all.force = map[int]bool{}

		for _, l := range lines {
			all.force[l] = true
		}

		o2PolicyKnob = all
		vs = append(vs, variant{"forced", o2MeasureLoad(t, w, mirO2, true)})

		all.t15GiveUp = true
		o2PolicyKnob = all
		vs = append(vs, variant{"forced+gu", o2MeasureLoad(t, w, mirO2, true)})

		o2PolicyKnob = parseO2PolicyLines("t15giveup")
		vs = append(vs, variant{"t15giveup", o2MeasureLoad(t, w, mirO2, true)})

		o2PolicyKnob = parseO2Policy("nogeneric")
		vs = append(vs, variant{"nogeneric", o2MeasureLoad(t, w, mirO2, true)})

		o2PolicyKnob = parseO2Policy("noadmit")
		vs = append(vs, variant{"noadmit", o2MeasureLoad(t, w, mirO2, true)})

		o2PolicyKnob = parseO2Policy("old")
		vs = append(vs, variant{"old", o2MeasureLoad(t, w, mirO2, true)})

		one := lines
		if len(pick) > 0 {
			one = pick
		}

		if len(one) > maxFns {
			one = one[:maxFns]
		}

		for _, l := range one {
			p := parseO2Policy("")
			p.force = map[int]bool{l: true}
			o2PolicyKnob = p
			vs = append(vs, variant{fmt.Sprintf("+L%d", l), o2MeasureLoad(t, w, mirO2, true)})
		}

		o2PolicyKnob = parseO2Policy("")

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
			t.Logf("%s %-10s %.3f (%d/%d O2, %d B, Cranelift %v, inval %d)", w.name, v.name, r[len(r)/2],
				v.load.spec.AltFuncs, v.load.spec.Funcs, v.load.spec.WasmBytes,
				v.load.spec.Cranelift.Round(time.Millisecond), v.load.o2.Invalidations)
		}
	}
}
