package aot

import (
	"context"
	"testing"
	"time"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/internal/aotbridge"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBindSharedNumericMathAndCalls(t *testing.T) {
	ctx := context.Background()

	const src = `
		function add(a, b) { return a + b; }
		function negZero() { return -0.0; }
		function isPositive(x) { return x > 0; }
		function hyp(a, b) { return Math.sqrt(a * a + b * b); }
		function sum3(a, b, c) { return add(a, b) + add(b, c); }
		function nothing(x) { const y = x + 1; }
		const origAdd = add;
		const origHyp = hyp;
	`

	rt, err := qngg.New()
	require.NoError(t, err)
	defer rt.Close()

	mod, binding, err := Load(ctx, rt, "shared.js", src, Config{}, BindConfig{
		TrustedBindings: true,
		SharedMemory:    true,
	})
	require.NoError(t, err)
	defer mod.Close()
	defer binding.Close()

	// Pure shared-memory binding creates no isolated Instance and preserves
	// original JS function identity (no JS wrapper object).
	assert.Nil(t, binding.inst)
	assert.Equal(t, []string{"add", "negZero", "isPositive", "hyp", "sum3", "nothing"}, binding.BoundFunctions())

	sameID, err := rt.EvalAs[bool](ctx, `add === origAdd && hyp === origHyp`, qngg.WithFilename("id.js"))
	require.NoError(t, err)
	assert.True(t, sameID)

	gotAdd, err := rt.EvalAs[float64](ctx, `add(20, 22) + add(1.5, 2.25)`, qngg.WithFilename("add.js"))
	require.NoError(t, err)
	assert.Equal(t, 45.75, gotAdd)

	gotNegZero, err := rt.EvalAs[bool](ctx, `Object.is(negZero(), -0)`, qngg.WithFilename("nz.js"))
	require.NoError(t, err)
	assert.True(t, gotNegZero)

	gotBool, err := rt.EvalAs[bool](ctx, `isPositive(5) && !isPositive(-1)`, qngg.WithFilename("bool.js"))
	require.NoError(t, err)
	assert.True(t, gotBool)

	gotHyp, err := rt.EvalAs[float64](ctx, `hyp(3, 4)`, qngg.WithFilename("hyp.js"))
	require.NoError(t, err)
	assert.Equal(t, 5.0, gotHyp)

	gotSum3, err := rt.EvalAs[float64](ctx, `sum3(10, 20, 30)`, qngg.WithFilename("sum3.js"))
	require.NoError(t, err)
	assert.Equal(t, 80.0, gotSum3)

	gotUndef, err := rt.EvalAs[bool](ctx, `nothing(7) === undefined`, qngg.WithFilename("undef.js"))
	require.NoError(t, err)
	assert.True(t, gotUndef)

	gotNaN, err := rt.EvalAs[bool](ctx, `Number.isNaN(add(NaN, 1))`, qngg.WithFilename("nan.js"))
	require.NoError(t, err)
	assert.True(t, gotNaN)

	st := binding.Stats()
	assert.Equal(t, uint64(9), st.NativeCalls)
	assert.Equal(t, uint64(0), st.GuardDeclines)
	assert.Equal(t, uint64(0), st.DeoptBailouts)
}

func TestBindSharedZeroCopyFloat64Array(t *testing.T) {
	ctx := context.Background()

	const src = `
		function dot(a, b) {
			const n = a.length < b.length ? a.length : b.length;
			let s = 0;
			for (let i = 0; i < n; i++) s += a[i] * b[i];
			return s;
		}
		function saxpy(k, x, y) {
			const n = x.length < y.length ? x.length : y.length;
			for (let i = 0; i < n; i++) y[i] = k * x[i] + y[i];
		}
	`

	rt, err := qngg.New()
	require.NoError(t, err)
	defer rt.Close()

	mod, binding, err := Load(ctx, rt, "arrays.js", src, Config{}, BindConfig{
		TrustedBindings: true,
		SharedMemory:    true,
	})
	require.NoError(t, err)
	defer mod.Close()
	defer binding.Close()

	assert.Nil(t, binding.inst, "expected both dot and saxpy on pure shared-memory path")

	got, err := rt.EvalAs[string](ctx, `
		const a = new Float64Array([1, 2, 3, 4]);
		const b = new Float64Array([10, 20, 30, 40]);
		const d1 = dot(a, b);
		saxpy(2, a, b);

		// Subarray with non-zero byteOffset and overlapping aliased views.
		const backing = new Float64Array([1, 2, 3, 4, 5, 6]);
		const sub1 = backing.subarray(1, 5); // [2, 3, 4, 5]
		const sub2 = backing.subarray(2, 6); // [3, 4, 5, 6]
		saxpy(10, sub1, sub2);

		// Empty Float64Array(0)
		const empty = new Float64Array(0);
		const dEmpty = dot(empty, empty);

		JSON.stringify([d1, Array.from(b), Array.from(backing), dEmpty]);
	`, qngg.WithFilename("run.js"),
	)
	require.NoError(t, err)
	// sub2[0] = 10*2 + 3 = 23 (modifies backing[2], which is also sub1[1]!)
	// sub2[1] = 10*23 + 4 = 234 (modifies backing[3], which is sub1[2]!)
	// sub2[2] = 10*234 + 5 = 2345 (modifies backing[4], which is sub1[3]!)
	// sub2[3] = 10*2345 + 6 = 23456 (modifies backing[5])
	assert.Equal(t, `[300,[12,24,36,48],[1,2,23,234,2345,23456],0]`, got)

	st := binding.Stats()
	assert.Equal(t, uint64(4), st.NativeCalls)
	assert.Equal(t, uint64(0), st.GuardDeclines)
	assert.Equal(t, uint64(0), st.DeoptBailouts)
}

func TestBindSharedGuardDeclinesAndDeopts(t *testing.T) {
	ctx := context.Background()

	const src = `
		function add(a, b) { return a + b; }
		function first(a) { return a[0]; }
		function setFirst(a, v) {
			if (a.length > 0) a[0] = v;
		}
		function sumRec(n) {
			if (n <= 0) return 0;
			return 1 + sumRec(n - 1);
		}
	`

	rt, err := qngg.New(qngg.WithMaxStackSize(8 << 20))
	require.NoError(t, err)
	defer rt.Close()

	mod, binding, err := Load(ctx, rt, "guards.js", src, Config{}, BindConfig{
		TrustedBindings: true,
		SharedMemory:    true,
	})
	require.NoError(t, err)
	defer mod.Close()
	defer binding.Close()

	assert.Nil(t, binding.inst)

	// 1. Wrong arg types, missing args, constructor call, non-Float64Array -> GuardDeclines.
	gotStr, err := rt.EvalAs[string](ctx, `
		const r1 = add("hi", "!");
		const r2 = add(5); // NaN (missing arg)
		const r3 = typeof (new add(1, 2)); // constructor call -> object
		const r4 = first([99, 100]); // regular Array -> declined
		const r5 = first(new Int32Array([7, 8])); // Int32Array -> declined

		// Resizable ArrayBuffer -> declined to QuickJS
		const rab = new ArrayBuffer(16, { maxByteLength: 64 });
		const rview = new Float64Array(rab);
		rview[0] = 123;
		const r6 = first(rview);

		// Detached ArrayBuffer -> declined to QuickJS
		const dab = new ArrayBuffer(16);
		const dview = new Float64Array(dab);
		dab.transfer();
		const r7 = first(dview);

		JSON.stringify([r1, Number.isNaN(r2), r3, r4, r5, r6, r7 === undefined]);
	`, qngg.WithFilename("declines.js"),
	)
	require.NoError(t, err)
	assert.Equal(t, `["hi!",true,"object",99,7,123,true]`, gotStr)

	st := binding.Stats()
	assert.Equal(t, uint64(0), st.NativeCalls)
	assert.Equal(t, uint64(7), st.GuardDeclines)
	assert.Equal(t, uint64(0), st.DeoptBailouts)

	// 2. OOB Float64Array read -> DeoptBailout -> QuickJS returns undefined.
	oobUndef, err := rt.EvalAs[bool](ctx, `first(new Float64Array(0)) === undefined`, qngg.WithFilename("oob.js"))
	require.NoError(t, err)
	assert.True(t, oobUndef)

	stAfterOOB := binding.Stats()
	assert.Equal(t, uint64(0), stAfterOOB.NativeCalls)
	assert.Equal(t, uint64(7), stAfterOOB.GuardDeclines)
	assert.Equal(t, uint64(1), stAfterOOB.DeoptBailouts)

	// 3. Recursion deeper than sharedMaxRecDepth (2048) -> DeoptBailout -> QuickJS completes
	// (and once QuickJS unwinds below 2048, the remaining subcall completes natively).
	recRes, err := rt.EvalAs[int64](ctx, `sumRec(2500)`, qngg.WithFilename("rec.js"))
	require.NoError(t, err)
	assert.Equal(t, int64(2500), recRes)

	stAfterRec := binding.Stats()
	assert.Greater(t, stAfterRec.DeoptBailouts, stAfterOOB.DeoptBailouts)

	// 4. Normal native calls after declines/deopts still succeed.
	okRes, err := rt.EvalAs[float64](ctx, `
		const buf = new Float64Array(2);
		setFirst(buf, 42.5);
		first(buf) + sumRec(10);
	`, qngg.WithFilename("ok.js"),
	)
	require.NoError(t, err)
	assert.Equal(t, 52.5, okRes)

	st = binding.Stats()
	assert.Equal(t, stAfterRec.NativeCalls+3, st.NativeCalls)
	assert.Equal(t, uint64(7), st.GuardDeclines)
	assert.Equal(t, stAfterRec.DeoptBailouts, st.DeoptBailouts)
}

func TestBindSharedHybridAndUntrusted(t *testing.T) {
	ctx := context.Background()

	const src = `
		function add(a, b) { return a + b; }
		function hyp(a, b) { return Math.sqrt(a * a + b * b); }
		function allocSum(n) {
			const tmp = new Float64Array(4);
			tmp[0] = n;
			tmp[1] = n + 1;
			return tmp[0] + tmp[1];
		}
		const origAdd = add;
		const origHyp = hyp;
		const origAlloc = allocSum;
	`

	t.Run("hybrid_trusted", func(t *testing.T) {
		rt, err := qngg.New()
		require.NoError(t, err)
		defer rt.Close()

		mod, binding, err := Load(ctx, rt, "hybrid.js", src, Config{}, BindConfig{
			TrustedBindings: true,
			SharedMemory:    true,
		})
		require.NoError(t, err)
		defer mod.Close()
		defer binding.Close()

		// add & hyp are on shared-memory (original identity preserved); allocSum
		// allocates a local Float64Array so it stays on isolated Instance wrapper.
		assert.NotNil(t, binding.shared)
		assert.NotNil(t, binding.inst)
		assert.Equal(t, []string{"add", "hyp", "allocSum"}, binding.BoundFunctions())

		ident, err := rt.EvalAs[bool](ctx,
			`add === origAdd && hyp === origHyp && allocSum !== origAlloc`, qngg.WithFilename("ident.js"),
		)
		require.NoError(t, err)
		assert.True(t, ident)

		got, err := rt.EvalAs[float64](ctx, `add(2, 3) + hyp(3, 4) + allocSum(10)`, qngg.WithFilename("run.js"))
		require.NoError(t, err)
		assert.Equal(t, 31.0, got)

		st := binding.Stats()
		assert.Equal(t, uint64(3), st.NativeCalls)
		assert.Equal(t, uint64(0), st.GuardDeclines)
	})

	t.Run("untrusted_respects_mutations", func(t *testing.T) {
		const depSrc = `
			function pureAdd(a, b) { return a + b; }
			function helper(x) { return x * 2; }
			function caller(x) { return helper(x) + 1; }
			function hyp(a, b) { return Math.sqrt(a * a + b * b); }
			const origPureAdd = pureAdd;
			const origHelper = helper;
			const origHyp = hyp;
		`

		rt, err := qngg.New()
		require.NoError(t, err)
		defer rt.Close()

		mod, binding, err := Load(ctx, rt, "untrusted.js", depSrc, Config{}, BindConfig{
			TrustedBindings: false,
			SharedMemory:    true,
		})
		require.NoError(t, err)
		defer mod.Close()
		defer binding.Close()

		// pureAdd has zero mutable deps and isn't called by any isolated wrapper -> shared-memory!
		// helper IS called by caller (isolated wrapper) -> kept in isolated plan so
		// mutating globalThis.helper invalidates caller's wrapper guard cleanly!
		ident, err := rt.EvalAs[bool](ctx,
			`pureAdd === origPureAdd && helper !== origHelper && hyp !== origHyp`, qngg.WithFilename("ident.js"),
		)
		require.NoError(t, err)
		assert.True(t, ident)

		gotBefore, err := rt.EvalAs[float64](ctx, `pureAdd(1, 2) + caller(5) + hyp(3, 4)`, qngg.WithFilename("before.js"))
		require.NoError(t, err)
		assert.Equal(t, 19.0, gotBefore)

		// Mutate helper and Math.sqrt: untrusted guards must observe both mutations!
		gotAfter, err := rt.EvalAs[float64](ctx, `
			helper = (x) => 100;
			Math.sqrt = () => 999;
			pureAdd(1, 2) + caller(5) + hyp(3, 4);
		`, qngg.WithFilename("after.js"),
		)
		require.NoError(t, err)
		assert.Equal(t, 3.0+101.0+999.0, gotAfter)

		st := binding.Stats()
		assert.GreaterOrEqual(t, st.NativeCalls, uint64(4))
		assert.GreaterOrEqual(t, st.GuardDeclines, uint64(2))
	})
}

func TestBindSharedTableCapFallback(t *testing.T) {
	ctx := context.Background()

	const src = `
		function f1(x) { return x + 1; }
		function f2(x) { return x + 2; }
		const o1 = f1;
		const o2 = f2;
	`

	rt, err := qngg.New(qngg.WithMaxAOTTableSlots(1))
	require.NoError(t, err)
	defer rt.Close()

	mod, binding, err := Load(ctx, rt, "cap.js", src, Config{}, BindConfig{
		TrustedBindings: true,
		SharedMemory:    true,
	})
	require.NoError(t, err)
	defer mod.Close()
	defer binding.Close()

	// f1 takes the 1 available shared-memory slot; f2 falls back to isolated wrapper.
	ident, err := rt.EvalAs[bool](ctx, `f1 === o1 && f2 !== o2`, qngg.WithFilename("ident.js"))
	require.NoError(t, err)
	assert.True(t, ident)

	got, err := rt.EvalAs[float64](ctx, `f1(10) + f2(20)`, qngg.WithFilename("run.js"))
	require.NoError(t, err)
	assert.Equal(t, 33.0, got)
	assert.Equal(t, uint64(2), binding.Stats().NativeCalls)
}

func TestBindSharedSnapshotRestoreAndClose(t *testing.T) {
	ctx := context.Background()

	const src = `function add(a, b) { return a + b; }`

	rt, err := qngg.New()
	require.NoError(t, err)
	defer rt.Close()

	mod, binding, err := Load(ctx, rt, "snap.js", src, Config{}, BindConfig{
		TrustedBindings: true,
		SharedMemory:    true,
	})
	require.NoError(t, err)
	defer mod.Close()

	got, err := rt.EvalAs[float64](ctx, `add(4, 5)`, qngg.WithFilename("call1.js"))
	require.NoError(t, err)
	assert.Equal(t, 9.0, got)
	assert.Equal(t, uint64(1), binding.Stats().NativeCalls)

	// Pure shared-memory binding registers zero Go proxies, so Snapshot succeeds!
	snap, err := rt.Snapshot()
	require.NoError(t, err)

	// Stats still readable after Snapshot, and Close is safe with stale table gen.
	assert.Equal(t, uint64(1), binding.Stats().NativeCalls)
	require.NoError(t, binding.Close())
	require.NoError(t, binding.Close()) // idempotent
	assert.Equal(t, uint64(1), binding.Stats().NativeCalls)

	// Restore and re-bind cleanly, then verify Close unbinds AOT slots.
	require.NoError(t, rt.Restore(snap))

	binding2, err := mod.Bind(rt, BindConfig{TrustedBindings: true, SharedMemory: true})
	require.NoError(t, err)

	got2, err := rt.EvalAs[float64](ctx, `add(10, 20)`, qngg.WithFilename("call2.js"))
	require.NoError(t, err)
	assert.Equal(t, 30.0, got2)

	host, err := aotbridge.HostFor(rt)
	require.NoError(t, err)
	assert.Equal(t, 1, host.Table().Allocated())

	require.NoError(t, binding2.Close())
	assert.Equal(t, uint64(1), binding2.Stats().NativeCalls)
	assert.Equal(t, 0, host.Table().Allocated())

	active, err := host.Binder().ActiveCount()
	require.NoError(t, err)
	assert.Equal(t, 0, active)

	// Calls after Close run interpreted and do not increment stats.
	got3, err := rt.EvalAs[float64](ctx, `add(1, 2)`, qngg.WithFilename("call3.js"))
	require.NoError(t, err)
	assert.Equal(t, 3.0, got3)
	assert.Equal(t, uint64(1), binding2.Stats().NativeCalls)
}

func TestBindSharedInterruption(t *testing.T) {
	const src = `
		function spin(n) {
			let s = 0;
			for (let i = 0; i < n; i++) s += i;
			return s;
		}
	`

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

			mod, binding, err := Load(context.Background(), rt, "spin.js", src, Config{}, BindConfig{
				TrustedBindings: true,
				SharedMemory:    true,
			})
			require.NoError(t, err)
			defer mod.Close()
			defer binding.Close()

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

			// Interrupted call must not be counted as NativeCalls/Declines/Deopts.
			assert.Equal(t, BindStats{}, binding.Stats())
		})
	}
}
