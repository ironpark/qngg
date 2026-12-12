package aot

import (
	"context"
	"maps"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/mir/opt"
	"github.com/ironpark/qngg/internal/aotbridge"
	"github.com/stretchr/testify/require"
)

// TestMIRO2Measure measures MIR O2 against Tier 1.5 (and both against
// Tier 1, speculation off) on Octane and Web Tooling: interleaved run
// times, the speculative modules' bytes and Cranelift time, O2's own
// compile time, and the deopts and invalidations of O2 code. It only runs
// with QNGG_MIR_O2_MEASURE=1 (QNGG_MIR_MEASURE_ROUNDS sets the rounds,
// QNGG_MIR_MEASURE_ONLY a comma-separated list of workloads;
// QNGG_MIR_MEASURE_REPORT=1 prints O2's statistics per workload and the
// O2/T1.5 ratio of every round, sorted).
func TestMIRO2Measure(t *testing.T) {
	if os.Getenv("QNGG_MIR_O2_MEASURE") == "" {
		t.Skip("set QNGG_MIR_O2_MEASURE=1")
	}

	rounds := 7
	if n, err := strconv.Atoi(os.Getenv("QNGG_MIR_MEASURE_ROUNDS")); err == nil {
		rounds = n
	}

	only := map[string]bool{}

	for w := range strings.SplitSeq(os.Getenv("QNGG_MIR_MEASURE_ONLY"), ",") {
		if w != "" {
			only[w] = true
		}
	}

	defer mirOverride.Store(0)

	var logO2, logT1 []float64

	t.Logf("%-14s %8s %8s | %9s %9s %7s %7s | %8s %8s | %6s %6s %6s %6s %5s",
		"workload", "O2/T1.5", "T1.5/T1", "bytes1.5", "bytesO2", "cl1.5", "clO2", "o2funcs", "go-O2",
		"deopts", "inval", "recomp", "capped", "guards")

	for _, w := range mirMeasureWorkloads(t) {
		if len(only) > 0 && !only[w.name] {
			continue
		}

		t1 := o2MeasureLoad(t, w, -1, false)
		t15 := o2MeasureLoad(t, w, -1, true)
		o2 := o2MeasureLoad(t, w, mirO2, true)

		reps := max(1, int(150*time.Millisecond/max(t1.once, time.Microsecond)))
		ratiosO2, ratios15 := make([]float64, 0, rounds), make([]float64, 0, rounds)

		for i := range rounds {
			// Rotate the order between rounds.
			loads := []*o2Load{t1, t15, o2}
			loads = append(loads[i%3:], loads[:i%3]...)

			d := map[*o2Load]time.Duration{}

			for _, l := range loads {
				t0 := time.Now()
				for range reps {
					l.run()
				}

				d[l] = time.Since(t0)
			}

			ratiosO2 = append(ratiosO2, float64(d[o2])/float64(d[t15]))
			ratios15 = append(ratios15, float64(d[t15])/float64(d[t1]))
		}

		slices.Sort(ratiosO2)
		slices.Sort(ratios15)

		rO2, r15 := ratiosO2[len(ratiosO2)/2], ratios15[len(ratios15)/2]
		logO2 = append(logO2, math.Log(rO2))
		logT1 = append(logT1, math.Log(r15))

		deopts := o2.deopts()

		if os.Getenv("QNGG_MIR_MEASURE_REPORT") != "" {
			o2.o2.report(os.Stderr)
			t.Logf("%-14s rounds O2/T1.5 %.3f", w.name, ratiosO2)
		}

		t.Logf("%-14s %8.3f %8.3f | %9d %9d %7v %7v | %4d/%-3d %8v | %6d %6d %6d %6d %5d",
			w.name, rO2, r15, t15.spec.WasmBytes, o2.spec.WasmBytes,
			t15.spec.Cranelift.Round(time.Millisecond), o2.spec.Cranelift.Round(time.Millisecond),
			o2.spec.AltFuncs, o2.spec.Funcs, (o2.o2.Build + o2.o2.Passes + o2.o2.Codegen).Round(time.Millisecond),
			deopts, o2.o2.Invalidations, o2.o2.Recompiles, o2.o2.Capped, o2.o2.Spec.Deopting)

		callDefers := 0

		for k, n := range o2.rejects {
			if strings.HasPrefix(k, "deferred: tier 1.5") || strings.HasPrefix(k, "all: tier 1.5") {
				callDefers += n
			}
		}

		t.Logf("%-14s calls: direct %d, inlined %d, intrinsics %d; deferred for calls %d (M4a's rule %d)",
			"", o2.o2.DirectCalls, o2.o2.Inlined, o2.o2.Intrinsics, callDefers, o2.o2.M4aCallDefers)
		t.Logf("%-14s escape: allocations %d, candidates %d, virtual %d (dead %d), loads %d, stores %d; throw deopts %d",
			"", o2.o2.Ctors, o2.o2.Escape.Candidates, o2.o2.Escape.Virtual, o2.o2.Escape.Dead,
			o2.o2.Escape.Loads, o2.o2.Escape.Stores, o2.o2.ThrowDeopts)

		if os.Getenv("QNGG_MIR_MEASURE_REPORT") != "" {
			for _, k := range slices.Sorted(maps.Keys(o2.rejects)) {
				if strings.HasPrefix(k, "deferred: ") || strings.HasPrefix(k, "all: ") {
					t.Logf("%-14s %s %d", "", k, o2.rejects[k])
				}
			}
		}
	}

	if len(logO2) > 0 {
		geo := func(xs []float64) float64 {
			s := 0.0
			for _, x := range xs {
				s += x
			}

			return math.Exp(s / float64(len(xs)))
		}

		t.Logf("geomean O2/T1.5 %.3f, T1.5/T1 %.3f", geo(logO2), geo(logT1))
	}
}

// o2Load is a workload loaded in one mode and warmed up.
type o2Load struct {
	rt   *qngg.Runtime
	run  func()
	once time.Duration // one run, after warm-up
	spec specCompileStats
	o2   o2Stats
	// rejects are the O2 rejects (o2Counters.Rejects) of the load.
	rejects map[string]int
}

// o2Rejects returns a copy of o2Counters.Rejects.
func o2Rejects() map[string]int {
	o2Counters.mu.Lock()
	defer o2Counters.mu.Unlock()

	return maps.Clone(o2Counters.Rejects)
}

// o2MeasureLoad loads w with MIR mode mode (-1 off) and speculation on or
// off, runs it until its speculation settles, and returns it with what
// its speculative compiles cost.
func o2MeasureLoad(t *testing.T, w mirWorkload, mode int32, spec bool) *o2Load {
	t.Helper()

	mirOverride.Store(mode)

	sBefore, oBefore := specCompiles.snapshot(), o2Snapshot()
	rBefore := o2Rejects()

	var opts []qngg.Option
	if w.stack > 0 {
		opts = append(opts, qngg.WithMaxStackSize(w.stack))
	}

	rt, err := qngg.New(opts...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })

	v, b, err := EvalBaseline(context.Background(), rt, w.src, BaselineConfig{
		Filename: w.file, NonStrict: true, DisableSpeculate: !spec, Limits: w.limits,
	})
	require.NoError(t, err)
	v.Free()
	t.Cleanup(func() { _ = b.Close() })

	runFn, err := rt.Get("run")
	require.NoError(t, err)
	t.Cleanup(runFn.Free)

	run := func() {
		v, err := runFn.Call(context.Background(), nil)
		require.NoError(t, err)
		v.Free()
	}

	l := &o2Load{rt: rt, run: run}

	// Warm up: until a second without a new speculative module, at most
	// 20 s.
	deadline := time.Now().Add(20 * time.Second)
	last, quiet := specCompiles.snapshot().Modules, time.Now()

	for time.Now().Before(deadline) && time.Since(quiet) < time.Second {
		t0 := time.Now()
		run()
		l.once = time.Since(t0)

		if n := specCompiles.snapshot().Modules; n != last {
			last, quiet = n, time.Now()
		}
	}

	sAfter, oAfter := specCompiles.snapshot(), o2Snapshot()
	l.spec = specCompileStats{
		Modules: sAfter.Modules - sBefore.Modules, Funcs: sAfter.Funcs - sBefore.Funcs,
		AltFuncs: sAfter.AltFuncs - sBefore.AltFuncs, WasmBytes: sAfter.WasmBytes - sBefore.WasmBytes,
		Cranelift: sAfter.Cranelift - sBefore.Cranelift, Rejected: sAfter.Rejected - sBefore.Rejected,
	}

	if l.spec.Rejected > 0 {
		t.Errorf("%s: Wasmtime rejected %d speculative modules", w.name, l.spec.Rejected)
	}

	l.o2 = o2Stats{
		Build: oAfter.Build - oBefore.Build, Passes: oAfter.Passes - oBefore.Passes, Codegen: oAfter.Codegen - oBefore.Codegen,
		Invalidations: oAfter.Invalidations - oBefore.Invalidations, Recompiles: oAfter.Recompiles - oBefore.Recompiles,
		Capped: oAfter.Capped - oBefore.Capped, Generic: oAfter.Generic - oBefore.Generic, DirectCalls: oAfter.DirectCalls - oBefore.DirectCalls,
		Inlined: oAfter.Inlined - oBefore.Inlined, Intrinsics: oAfter.Intrinsics - oBefore.Intrinsics,
		Compiled: oAfter.Compiled - oBefore.Compiled, M4aCallDefers: oAfter.M4aCallDefers - oBefore.M4aCallDefers,
		NoSpec: oAfter.NoSpec - oBefore.NoSpec, Funcs: oAfter.Funcs - oBefore.Funcs,
	}
	l.o2.Spec.Deopting = oAfter.Spec.Deopting - oBefore.Spec.Deopting
	l.o2.Ctors, l.o2.ThrowDeopts = oAfter.Ctors-oBefore.Ctors, oAfter.ThrowDeopts-oBefore.ThrowDeopts
	l.o2.Escape = opt.EscapeStats{
		Candidates: oAfter.Escape.Candidates - oBefore.Escape.Candidates, Virtual: oAfter.Escape.Virtual - oBefore.Escape.Virtual,
		Dead: oAfter.Escape.Dead - oBefore.Escape.Dead, Loads: oAfter.Escape.Loads - oBefore.Escape.Loads,
		Stores: oAfter.Escape.Stores - oBefore.Escape.Stores,
	}
	l.rejects = o2Rejects()

	for k, n := range rBefore {
		if l.rejects[k] -= n; l.rejects[k] == 0 {
			delete(l.rejects, k)
		}
	}

	lb := oBefore.Loops
	for k, n := range lb.Rejects {
		lb.Rejects[k] = -n
	}

	lb.Loops, lb.Versioned, lb.Int32, lb.Guards = -lb.Loops, -lb.Versioned, -lb.Int32, -lb.Guards
	lb.Hoisted, lb.Elems, lb.Ranges, lb.PreExtends = -lb.Hoisted, -lb.Elems, -lb.Ranges, -lb.PreExtends
	l.o2.Loops.Add(oAfter.Loops)
	l.o2.Loops.Add(lb)

	mirOverride.Store(0)

	return l
}

// deopts returns the deopts l's runtime counted.
func (l *o2Load) deopts() uint64 {
	host, err := aotbridge.HostFor(l.rt)
	if err != nil {
		return 0
	}

	counts, err := deoptSiteCounts(host, deoptStressStateAddr(host))
	if err != nil {
		return 0
	}

	var n uint64
	for _, c := range counts {
		n += uint64(c.Count)
	}

	return n
}

// TestMIRDefaultMeasure compares both tiers together after speculation settles.
// Keep rounds in execution order for paired suite geomeans.
func TestMIRDefaultMeasure(t *testing.T) {
	if os.Getenv("QNGG_MIR_DEFAULT_MEASURE") == "" {
		t.Skip("set QNGG_MIR_DEFAULT_MEASURE=1")
	}
	require.Equal(t, int32(mirDefault), mirMode())
	defer mirOverride.Store(0)
	rounds, err := strconv.Atoi(os.Getenv("QNGG_MIR_MEASURE_ROUNDS"))
	if err != nil || rounds < 1 {
		rounds = 31
	}
	for _, w := range mirMeasureWorkloads(t) {
		if only := os.Getenv("QNGG_MIR_MEASURE_ONLY"); only != "" && !slices.Contains(strings.Split(only, ","), w.name) {
			continue
		}
		t.Run(w.name, func(t *testing.T) {
			legacy := o2MeasureLoad(t, w, -1, true)
			current := o2MeasureLoad(t, w, 0, true)
			reps := max(1, int(150*time.Millisecond/max(min(legacy.once, current.once), time.Microsecond)))
			measure := func(l *o2Load) time.Duration {
				start := time.Now()
				for range reps {
					l.run()
				}
				return time.Since(start)
			}
			ratios := make([]float64, rounds)
			for i := range rounds {
				var a, b time.Duration
				if i%2 == 0 {
					a, b = measure(current), measure(legacy)
				} else {
					b, a = measure(legacy), measure(current)
				}
				ratios[i] = float64(a) / float64(b)
			}
			t.Logf("%s default/legacy %.5f", w.name, ratios)
		})
	}
}
