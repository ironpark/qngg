package aot

import (
	"context"
	"maps"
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
func o2MeasureLoad(t *testing.T, w mirWorkload, spec bool) *o2Load {
	t.Helper()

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

// TestMIRMeasure times warmed Tier 1 execution without speculation.
func TestMIRMeasure(t *testing.T) {
	measureMIR(t, "QNGG_MIR_MEASURE", false)
}

// TestMIRO2Measure times the default pipeline and reports its speculative cost.
func TestMIRO2Measure(t *testing.T) {
	measureMIR(t, "QNGG_MIR_O2_MEASURE", true)
}

func measureMIR(t *testing.T, flag string, spec bool) {
	t.Helper()
	if os.Getenv(flag) == "" {
		t.Skip("set " + flag + "=1")
	}
	rounds, err := strconv.Atoi(os.Getenv("QNGG_MIR_MEASURE_ROUNDS"))
	if err != nil || rounds < 1 {
		rounds = 7
	}
	filter := os.Getenv("QNGG_MIR_MEASURE_ONLY")
	mirNoTier2.Store(os.Getenv("QNGG_MIR_NO_TIER2") != "")
	defer mirNoTier2.Store(false)
	for _, w := range mirMeasureWorkloads(t) {
		if filter != "" && !slices.Contains(strings.Split(filter, ","), w.name) {
			continue
		}
		t.Run(w.name, func(t *testing.T) {
			l := o2MeasureLoad(t, w, spec)
			reps := max(1, int(150*time.Millisecond/max(l.once, time.Microsecond)))
			samples := make([]time.Duration, rounds)
			for i := range samples {
				start := time.Now()
				for range reps {
					l.run()
				}
				samples[i] = time.Since(start) / time.Duration(reps)
			}
			slices.Sort(samples)
			t.Logf("median %v, O2 functions %d, Wasm %d bytes, Cranelift %v, deopts %d", samples[rounds/2], l.spec.Funcs, l.spec.WasmBytes, l.spec.Cranelift, l.deopts())
		})
	}
}
