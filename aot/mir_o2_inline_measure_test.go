package aot

import (
	"fmt"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/qngg/aot/internal/mir/opt"
	"github.com/ironpark/qngg/internal/aotbridge"
)

// o2Variant is one configuration TestMIRO2CallMeasure runs a workload in.
type o2Variant struct {
	name  string
	mode  int32 // mirOverride: -1 off, mirO0, mirO2
	spec  bool
	setup func() (undo func())
}

// o2CallVariants are the configurations of plan M4b step 0: Tier 1.5,
// Tier 1.5 without (some of) its call site speculation, O2 taking every
// function (with deopting and with slow-path guards), O2 with the
// deferral policy, Tier 1 and MIR O0 (speculation off). A specManager
// captures the knobs when the variant's runtime is made (specKnobs).
func o2CallVariants() []o2Variant {
	knob := func(k *bool) func() func() {
		return func() func() {
			old := *k
			*k = true

			return func() { *k = old }
		}
	}
	knobOff := func(k *bool) func() func() {
		return func() func() {
			old := *k
			*k = false

			return func() { *k = old }
		}
	}
	both := func(a, b func() func()) func() func() {
		return func() func() {
			ua, ub := a(), b()

			return func() { ub(); ua() }
		}
	}
	o2 := func(all bool, mode opt.GuardMode) func() func() {
		return func() func() {
			oldAll, oldMode := o2DeferToTier15, o2Mode
			o2DeferToTier15, o2Mode = !all, mode

			return func() { o2DeferToTier15, o2Mode = oldAll, oldMode }
		}
	}

	return []o2Variant{
		{name: "T1.5", mode: -1, spec: true},
		{name: "T1.5-nocall", mode: -1, spec: true, setup: knob(&specNoCallSpec)},
		{name: "T1.5-noinline", mode: -1, spec: true, setup: knob(&specNoInline)},
		{name: "T1.5-nodirect", mode: -1, spec: true, setup: knob(&specNoDirect)},
		{name: "T1.5-nofast", mode: -1, spec: true, setup: knob(&specNoFastABI)},
		{name: "T1.5-nointrinsic", mode: -1, spec: true, setup: knob(&specNoIntrinsic)},
		{name: "O2-all", mode: mirO2, spec: true, setup: o2(true, opt.GuardDeopt)},
		{name: "O2-all-slow", mode: mirO2, spec: true, setup: o2(true, opt.GuardSlow)},
		{name: "O2-policy", mode: mirO2, spec: true, setup: o2(false, opt.GuardDeopt)},
		{name: "O2-all-nofast", mode: mirO2, spec: true, setup: both(o2(true, opt.GuardDeopt), knobOff(&o2FastEntries))},
		{name: "O2-all-nocell", mode: mirO2, spec: true, setup: both(o2(true, opt.GuardDeopt), knobOff(&o2FastCells))},
		{name: "O2-policy-nofast", mode: mirO2, spec: true, setup: both(o2(false, opt.GuardDeopt), knobOff(&o2FastEntries))},
		{name: "O2-policy-old", mode: mirO2, spec: true, setup: both(o2(false, opt.GuardDeopt), knob(&o2DeferCallsOld))},
		{name: "O2-policy-none", mode: mirO2, spec: true, setup: both(o2(false, opt.GuardDeopt), both(knobOff(&o2DeferInlines), knobOff(&o2DeferDirectLoop)))},
		{name: "O2-policy-noloop", mode: mirO2, spec: true, setup: both(o2(false, opt.GuardDeopt), knobOff(&o2DeferDirectLoop))},
		{name: "O2-all-defer", mode: mirO2, spec: true, setup: both(o2(true, opt.GuardDeopt), knobOff(&o2AllOverInlines))},
		{name: "O2-all-inlines", mode: mirO2, spec: true, setup: both(o2(true, opt.GuardDeopt), knob(&o2AllOverInlines))},
		{name: "O2-all-inlines-nopoly", mode: mirO2, spec: true, setup: both(o2(true, opt.GuardDeopt), both(knob(&o2AllOverInlines), knobOff(&o2PolyInline)))},
		{name: "O2-all-inlines-nobody", mode: mirO2, spec: true, setup: both(o2(true, opt.GuardDeopt), both(knob(&o2AllOverInlines), knobOff(&o2InlineBodyOps)))},
		{name: "O2-all-inlines-noretry", mode: mirO2, spec: true, setup: both(o2(true, opt.GuardDeopt), both(knob(&o2AllOverInlines), knobOff(&o2InlineRetry)))},
		{name: "O2-all-inlines-nomisscall", mode: mirO2, spec: true, setup: both(o2(true, opt.GuardDeopt), both(knob(&o2AllOverInlines), knobOff(&o2InlineMissCalls)))},
		{name: "O2-all-inlines-noarr", mode: mirO2, spec: true, setup: both(o2(true, opt.GuardDeopt), both(knob(&o2AllOverInlines), knobOff(&o2ArrayIntrinsics)))},
		{name: "T1", mode: -1},
		{name: "O0", mode: mirO0},
	}
}

// TestMIRO2CallMeasure times the o2CallVariants against Tier 1.5,
// interleaved (QNGG_MIR_O2_CALL_MEASURE=1; QNGG_MIR_MEASURE_ROUNDS,
// QNGG_MIR_MEASURE_ONLY as for TestMIRO2Measure, QNGG_MIR_O2_VARIANTS a
// comma-separated subset of the variant names).
func TestMIRO2CallMeasure(t *testing.T) {
	if os.Getenv("QNGG_MIR_O2_CALL_MEASURE") == "" {
		t.Skip("set QNGG_MIR_O2_CALL_MEASURE=1")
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

	variants := o2CallVariants()

	if sel := os.Getenv("QNGG_MIR_O2_VARIANTS"); sel != "" {
		keep := strings.Split(sel, ",")
		variants = slices.DeleteFunc(variants, func(v o2Variant) bool {
			return v.name != "T1.5" && !slices.Contains(keep, v.name)
		})
	}

	defer mirOverride.Store(0)

	logs := make([][]float64, len(variants))

	for _, w := range mirMeasureWorkloads(t) {
		if len(only) > 0 && !only[w.name] {
			continue
		}

		loads := make([]*o2Load, len(variants))

		for i, v := range variants {
			undo := func() {}
			if v.setup != nil {
				undo = v.setup()
			}

			loads[i] = o2MeasureLoad(t, w, v.mode, v.spec)

			undo()
		}

		reps := max(1, int(150*time.Millisecond/max(loads[0].once, time.Microsecond)))
		ratios := make([][]float64, len(variants))
		modsBefore, o2Before := specCompiles.snapshot().Modules, o2Snapshot()

		for r := range rounds {
			order := make([]int, len(loads))
			for i := range order {
				order[i] = (i + r) % len(loads)
			}

			d := make([]time.Duration, len(loads))

			for _, i := range order {
				t0 := time.Now()
				for range reps {
					loads[i].run()
				}

				d[i] = time.Since(t0)
			}

			for i := range loads {
				ratios[i] = append(ratios[i], float64(d[i])/float64(d[0]))
			}
		}

		o2After := o2Snapshot()
		line := fmt.Sprintf("%s (modules compiled while timing %d, invalidations %d, recompiles %d, capped %d):",
			w.name, specCompiles.snapshot().Modules-modsBefore, o2After.Invalidations-o2Before.Invalidations,
			o2After.Recompiles-o2Before.Recompiles, o2After.Capped-o2Before.Capped)

		for i, v := range variants {
			slices.Sort(ratios[i])
			med := ratios[i][len(ratios[i])/2]
			logs[i] = append(logs[i], math.Log(med))
			line += " " + v.name + "=" + strconv.FormatFloat(med, 'f', 3, 64)

			if v.mode == mirO2 {
				o := &loads[i].o2
				line += fmt.Sprintf(" (%d/%d O2, inval %d recomp %d capped %d, deopts %d, direct %d inlined %d intrinsics %d)",
					loads[i].spec.AltFuncs, loads[i].spec.Funcs, o.Invalidations, o.Recompiles,
					o.Capped, loads[i].deopts(), o.DirectCalls, o.Inlined, o.Intrinsics)
			}
		}

		t.Log(line)

		if os.Getenv("QNGG_MIR_O2_REJECTS") != "" {
			for i, v := range variants {
				if v.mode == mirO2 {
					t.Logf("  %s rejects: %v", v.name, loads[i].rejects)
				}
			}
		}

		if os.Getenv("QNGG_MIR_O2_DEOPT_SITES") != "" {
			for i, v := range variants {
				if v.mode == mirO2 {
					o2LogDeoptSites(t, v.name, loads[i])
				}
			}
		}
	}

	line := "geomean:"

	for i, v := range variants {
		if len(logs[i]) == 0 {
			continue
		}

		s := 0.0
		for _, x := range logs[i] {
			s += x
		}

		line += " " + v.name + "=" + strconv.FormatFloat(math.Exp(s/float64(len(logs[i]))), 'f', 3, 64)
	}

	t.Log(line)
}

// o2LogDeoptSites logs the sites l's runtime deopted at most.
func o2LogDeoptSites(t *testing.T, name string, l *o2Load) {
	t.Helper()

	host, err := aotbridge.HostFor(l.rt)
	if err != nil {
		return
	}

	counts, err := deoptSiteCounts(host, deoptStressStateAddr(host))
	if err != nil {
		return
	}

	slices.SortFunc(counts, func(a, b DeoptSiteCount) int { return int(b.Count) - int(a.Count) })

	for i, c := range counts {
		if i == 12 {
			break
		}

		t.Logf("  %s deopt site bc %#x pc %d: %d", name, c.Bytecode, c.PC, c.Count)
	}
}
