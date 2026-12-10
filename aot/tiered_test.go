package aot

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/internal/aotbridge"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTieredColdDoesNotCompile(t *testing.T) {
	ctx := context.Background()

	rt, err := qngg.New()
	require.NoError(t, err)
	defer rt.Close()

	ctrl, err := EnableTierUp(rt, TieredConfig{Threshold: 20})
	require.NoError(t, err)
	defer ctrl.Close()

	// Cold script + functions called fewer than threshold times stay interpreted.
	got, err := rt.EvalAs[int64](ctx, `
		function add(a, b) { return a + b; }
		let s = 0;
		for (let i = 0; i < 19; i++) s += add(i, 1);
		s;
	`, qngg.WithFilename("cold.js"),
	)
	require.NoError(t, err)
	assert.Equal(t, int64(190), got)

	st := ctrl.Stats()
	assert.Equal(t, 0, st.TierUpEvents)
	assert.Equal(t, 0, st.CompiledFunctions)

	host, err := aotbridge.HostFor(rt)
	require.NoError(t, err)

	active, err := host.Binder().ActiveCount()
	require.NoError(t, err)
	assert.Equal(t, 0, active)
}

func TestTieredHotAutoCompilesAndMatchesInterpreter(t *testing.T) {
	ctx := context.Background()

	const script = `
		function makeCounter(step) {
			let acc = 0;
			return function inc(n) {
				acc += n * step;
				return acc;
			};
		}

		class Point {
			constructor(x, y) {
				this.x = x;
				this.y = y;
			}
			dist2(other) {
				const dx = this.x - other.x;
				const dy = this.y - other.y;
				return dx * dx + dy * dy;
			}
		}

		function sumTyped(arr) {
			let s = 0;
			for (let i = 0; i < arr.length; i++) s += arr[i];
			return s;
		}

		function runAll() {
			const c = makeCounter(3);
			let total = 0;
			for (let i = 0; i < 40; i++) total += c(i);

			const p0 = new Point(1, 2);
			for (let i = 0; i < 40; i++) {
				const p = new Point(i, i + 1);
				total += p.dist2(p0);
			}

			const ta = new Float64Array(32);
			for (let i = 0; i < ta.length; i++) ta[i] = i * 0.5;
			for (let i = 0; i < 40; i++) total += sumTyped(ta);

			return total;
		}
		runAll();
	`

	// Reference run on plain QuickJS interpreter.
	rtRef, err := qngg.New()
	require.NoError(t, err)
	defer rtRef.Close()

	want, err := rtRef.EvalAs[float64](ctx, script, qngg.WithFilename("ref.js"))
	require.NoError(t, err)

	// Tiered run with automatic Baseline AOT tier-up (including closures,
	// class constructor, prototype methods, and TypedArrays).
	rt, err := qngg.New()
	require.NoError(t, err)
	defer rt.Close()

	ctrl, err := EnableTierUp(rt, TieredConfig{Threshold: 10})
	require.NoError(t, err)
	defer ctrl.Close()

	got, err := rt.EvalAs[float64](ctx, script, qngg.WithFilename("tiered.js"))
	require.NoError(t, err)
	assert.Equal(t, want, got)

	st := ctrl.Stats()
	assert.GreaterOrEqual(t, st.TierUpEvents, 4, "expected inc, Point ctor, dist2, and sumTyped to tier up")
	assert.GreaterOrEqual(t, st.CompiledFunctions, 4)
	assert.GreaterOrEqual(t, st.Tier2Functions, 1, "expected sumTyped to auto-promote to Tier 2")
	assert.Positive(t, st.ICSites)

	host, err := aotbridge.HostFor(rt)
	require.NoError(t, err)

	active, err := host.Binder().ActiveCount()
	require.NoError(t, err)
	assert.GreaterOrEqual(t, active, 4)

	// Verify GC health after tiered execution.
	rt.GC()

	got2, err := rt.EvalAs[float64](ctx, `runAll();`, qngg.WithFilename("tiered2.js"))
	require.NoError(t, err)
	assert.Equal(t, want, got2)
}

func TestTieredUnsupportedFuncDoesNotRetry(t *testing.T) {
	ctx := context.Background()

	rt, err := qngg.New()
	require.NoError(t, err)
	defer rt.Close()

	ctrl, err := EnableTierUp(rt, TieredConfig{Threshold: 5})
	require.NoError(t, err)
	defer ctrl.Close()

	got, err := rt.EvalAs[int64](ctx, `
		function* gen(x) {
			yield x;
			yield x + 1;
		}
		function withEval(x) {
			return eval("x + 1");
		}
		let sum = 0;
		for (let i = 0; i < 30; i++) {
			for (const v of gen(i)) sum += v;
			sum += withEval(i);
		}
		sum;
	`, qngg.WithFilename("unsupported.js"),
	)
	require.NoError(t, err)
	// gen: sum_{i=0..29} (2i+1) = 900; withEval: sum_{i=0..29} (i+1) = 465; total = 1365.
	assert.Equal(t, int64(1365), got)

	// Generators are rejected in C before jsHostTierUp; withEval (normal func
	// with direct eval) triggers jsHostTierUp exactly once, is skipped by
	// baseline.Compile, and never re-triggers jsHostTierUp on later calls.
	st := ctrl.Stats()
	assert.Equal(t, 1, st.TierUpEvents, "unsupported normal func must not repeatedly re-trigger jsHostTierUp")
	assert.Equal(t, 0, st.CompiledFunctions)
	assert.Equal(t, 1, st.SkippedFunctions)
}

func TestTieredNestedAlreadyBoundSkipped(t *testing.T) {
	ctx := context.Background()

	rt, err := qngg.New()
	require.NoError(t, err)
	defer rt.Close()

	ctrl, err := EnableTierUp(rt, TieredConfig{Threshold: 5})
	require.NoError(t, err)
	defer ctrl.Close()

	// inner heats up during outer's very first call; later outer heats up and
	// must skip the already-bound inner via SkipPreorder (no duplicate slot).
	got, err := rt.EvalAs[int64](ctx, `
		function outer(n) {
			function inner(x) { return x * 2 + 1; }
			let s = 0;
			for (let i = 0; i < n; i++) s += inner(i);
			return s;
		}
		let total = 0;
		for (let k = 0; k < 10; k++) total += outer(10);
		total;
	`, qngg.WithFilename("nested.js"),
	)
	require.NoError(t, err)
	assert.Equal(t, int64(1000), got)

	st := ctrl.Stats()
	assert.Equal(t, 2, st.TierUpEvents)
	assert.Equal(t, 2, st.CompiledFunctions, "inner and outer should each be compiled exactly once")

	host, err := aotbridge.HostFor(rt)
	require.NoError(t, err)
	assert.Equal(t, 2, host.Table().Allocated())
}

func TestTieredTableCapFallback(t *testing.T) {
	ctx := context.Background()

	rt, err := qngg.New(qngg.WithMaxAOTTableSlots(2))
	require.NoError(t, err)
	defer rt.Close()

	ctrl, err := EnableTierUp(rt, TieredConfig{Threshold: 5})
	require.NoError(t, err)
	defer ctrl.Close()

	got, err := rt.EvalAs[int64](ctx, `
		function f1(x) { return x + 1; }
		function f2(x) { return x + 2; }
		function f3(x) { return x + 3; }
		function f4(x) { return x + 4; }
		let s = 0;
		for (let i = 0; i < 20; i++) s += f1(i) + f2(i) + f3(i) + f4(i);
		s;
	`, qngg.WithFilename("cap.js"),
	)
	require.NoError(t, err)
	assert.Equal(t, int64(960), got)

	st := ctrl.Stats()
	assert.Equal(t, 2, st.CompiledFunctions)
	assert.Positive(t, st.CapReached)

	host, err := aotbridge.HostFor(rt)
	require.NoError(t, err)
	assert.Equal(t, 2, host.Table().Allocated())
	assert.Equal(t, 0, host.Table().Available())
}

func TestTieredCloseAndReenable(t *testing.T) {
	ctx := context.Background()

	rt, err := qngg.New()
	require.NoError(t, err)
	defer rt.Close()

	ctrl1, err := EnableTierUp(rt, TieredConfig{Threshold: 5})
	require.NoError(t, err)

	v, err := rt.Eval(ctx, `
		function hot(x) { return x * 3; }
		let s = 0;
		for (let i = 0; i < 10; i++) s += hot(i);
		s;
	`, qngg.WithFilename("def.js"),
	)
	require.NoError(t, err)
	assert.Equal(t, int64(135), v.Int64())
	v.Free()

	assert.Equal(t, 1, ctrl1.Stats().CompiledFunctions)

	host, err := aotbridge.HostFor(rt)
	require.NoError(t, err)
	assert.Equal(t, 1, host.Table().Allocated())

	// Close disables tier-up, unbinds slots, and resets call_count = 0.
	require.NoError(t, ctrl1.Close())
	require.NoError(t, ctrl1.Close()) // idempotent

	thr, err := host.Loader().TierUpThreshold()
	require.NoError(t, err)
	assert.Equal(t, uint16(0), thr)
	assert.Equal(t, 0, host.Table().Allocated())

	active, err := host.Binder().ActiveCount()
	require.NoError(t, err)
	assert.Equal(t, 0, active)

	// Re-enabling tier-up re-compiles hot once it crosses threshold again.
	ctrl2, err := EnableTierUp(rt, TieredConfig{Threshold: 5})
	require.NoError(t, err)
	defer ctrl2.Close()

	got, err := rt.EvalAs[int64](ctx, `
		let s2 = 0;
		for (let i = 0; i < 10; i++) s2 += hot(i);
		s2;
	`, qngg.WithFilename("reheat.js"),
	)
	require.NoError(t, err)
	assert.Equal(t, int64(135), got)
	assert.Equal(t, 1, ctrl2.Stats().CompiledFunctions)
}

func TestTieredSnapshotRestoreSafety(t *testing.T) {
	ctx := context.Background()

	rt, err := qngg.New()
	require.NoError(t, err)
	defer rt.Close()

	ctrl, err := EnableTierUp(rt, TieredConfig{Threshold: 5})
	require.NoError(t, err)

	got, err := rt.EvalAs[int64](ctx, `
		function sq(x) { return x * x; }
		let s = 0;
		for (let i = 0; i < 10; i++) s += sq(i);
		s;
	`, qngg.WithFilename("snap.js"),
	)
	require.NoError(t, err)
	assert.Equal(t, int64(285), got)
	assert.Equal(t, 1, ctrl.Stats().CompiledFunctions)

	// Snapshot succeeds (zero Go proxies registered) and clears AOT slots/threshold.
	snap, err := rt.Snapshot()
	require.NoError(t, err)

	// Restoring into a fresh runtime runs sq cleanly on interpreter, and can
	// independently enable tier-up.
	rt2, err := snap.New()
	require.NoError(t, err)
	defer rt2.Close()

	ctrl2, err := EnableTierUp(rt2, TieredConfig{Threshold: 5})
	require.NoError(t, err)
	defer ctrl2.Close()

	got2, err := rt2.EvalAs[int64](ctx, `
		let t = 0;
		for (let i = 0; i < 10; i++) t += sq(i);
		t;
	`, qngg.WithFilename("after_restore.js"),
	)
	require.NoError(t, err)
	assert.Equal(t, int64(285), got2)
	assert.Equal(t, 1, ctrl2.Stats().CompiledFunctions)

	// Restoring original runtime in place and closing stale ctrl is safe.
	require.NoError(t, rt.Restore(snap))
	require.NoError(t, ctrl.Close())
}

func TestTieredInterruption(t *testing.T) {
	for _, strict := range []bool{false, true} {
		name := "fast"
		if strict {
			name = "strict"
		}

		t.Run(name, func(t *testing.T) {
			mode := qngg.InterruptDefault
			if strict {
				mode = qngg.InterruptStrict
			}

			rt, err := qngg.New(qngg.WithInterruption(mode))
			require.NoError(t, err)
			defer rt.Close()

			ctrl, err := EnableTierUp(rt, TieredConfig{Threshold: 3})
			require.NoError(t, err)
			defer ctrl.Close()

			// Warm up spin so it tiers up to Baseline AOT before running the infinite loop.
			v, err := rt.Eval(context.Background(), `
				function spin(limit) {
					let i = 0;
					while (i < limit) i++;
					return i;
				}
				spin(1); spin(1); spin(1); spin(1);
			`, qngg.WithFilename("warm.js"),
			)
			require.NoError(t, err)
			v.Free()
			assert.Equal(t, 1, ctrl.Stats().CompiledFunctions)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			var timer *time.Timer
			defer func() {
				if timer != nil {
					timer.Stop()
				}
			}()

			require.NoError(t, rt.Set("armCancel", func() {
				timer = time.AfterFunc(25*time.Millisecond, cancel)
			}))

			_, err = rt.Eval(ctx, `armCancel(); spin(1e15);`, qngg.WithFilename("inf.js"))
			require.ErrorIs(t, err, qngg.ErrInterrupted)
		})
	}
}

func TestTieredOctaneRichardsParity(t *testing.T) {
	baseBytes, err := os.ReadFile(filepath.Join("..", "benchmarks", "octane", "base.js"))
	require.NoError(t, err)

	srcBytes, err := os.ReadFile(filepath.Join("..", "benchmarks", "octane", "richards.js"))
	require.NoError(t, err)

	ctx := context.Background()

	rt, err := qngg.New(qngg.WithMaxStackSize(8 << 20))
	require.NoError(t, err)
	defer rt.Close()

	ctrl, err := EnableTierUp(rt, TieredConfig{Threshold: 20})
	require.NoError(t, err)
	defer ctrl.Close()

	evalFn, err := rt.Get("eval")
	require.NoError(t, err)
	defer evalFn.Free()

	v, err := evalFn.Call(ctx, nil, string(baseBytes)+"\n"+string(srcBytes)+`;
		runRichards();
		runRichards();
		"ok";
	`)
	require.NoError(t, err)
	assert.Equal(t, "ok", v.String())
	v.Free()

	st := ctrl.Stats()
	assert.GreaterOrEqual(t, st.CompiledFunctions, 10, "expected hot Richards methods to auto-tier-up")
}

func TestTieredAutoTier2PromotionWithLeakCheck(t *testing.T) {
	ctx := context.Background()

	rt, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)
	defer func() { require.NoError(t, rt.Close()) }()

	ctrl, err := EnableTierUp(rt, TieredConfig{Threshold: 4, FastMath: true})
	require.NoError(t, err)

	got, err := rt.EvalAs[float64](ctx, `
		function saxpy(k, x, y) {
			const n = x.length < y.length ? x.length : y.length;
			for (let i = 0; i < n; i++) y[i] = k * x[i] + y[i];
		}
		function trig(x) {
			return Math.sin(x) + Math.cos(x);
		}
		const a = new Float64Array(64);
		const b = new Float64Array(64);
		for (let i = 0; i < 64; i++) { a[i] = i + 1; b[i] = 0.5; }
		let total = 0;
		for (let r = 0; r < 10; r++) {
			saxpy(0.5, a, b);
			total += b[63] + trig(r * 0.1);
		}
		total;
	`, qngg.WithFilename("tiered_t2.js"))
	require.NoError(t, err)
	assert.Greater(t, got, 1500.0)

	st := ctrl.Stats()
	assert.Equal(t, 2, st.Tier2Functions, "expected saxpy and trig to auto-promote to Tier 2")
	assert.Equal(t, 2, st.CompiledFunctions)

	host, err := aotbridge.HostFor(rt)
	require.NoError(t, err)
	assert.Equal(t, 2, host.Table().Allocated())

	require.NoError(t, ctrl.Close())
	assert.Equal(t, 0, host.Table().Allocated())
}
