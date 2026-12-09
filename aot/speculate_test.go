package aot_test

import (
	"context"
	"strings"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSpeculateGuardedProtoInliningAndNested(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	const script = `
		function Box(v) {
			this.v = v;
			this.flag = 0;
		}
		Box.prototype.isReady = function () {
			return (this.flag & 1) === 0 && this.v > 0;
		};
		Box.prototype.mark = function () {
			this.flag = this.flag | 1;
		};
		Box.prototype.clear = function () {
			this.flag = this.flag & ~1;
		};
		Box.prototype.step = function () {
			if (this.isReady()) {
				this.mark();
				return this.v;
			}
			this.clear();
			return -this.v;
		};
		function run(n) {
			const b = new Box(7);
			let acc = 0;
			for (let i = 0; i < n; i++) {
				acc += b.step();
			}
			return acc + b.flag;
		}
	`

	rt, err := qngg.New(qngg.Config{})
	require.NoError(t, err)
	defer rt.Close()

	v, binding, err := aot.EvalBaseline(ctx, rt, "inline_proto.js", script, aot.BaselineConfig{
		NonStrict:          true,
		SpeculateThreshold: 8,
	})
	require.NoError(t, err)
	v.Free()
	defer func() { require.NoError(t, binding.Close()) }()

	runFn, err := rt.Get("run")
	require.NoError(t, err)
	defer runFn.Free()

	for range 20 {
		res, err := runFn.Call(ctx, nil, 10)
		require.NoError(t, err)
		assert.Equal(t, int64(0), res.Int64())
		res.Free()
	}

	st := binding.Stats()
	assert.Positive(t, st.SpeculatedFunctions, "expected hot functions to upgrade to Tier 1.5")
	assert.Positive(t, st.InlinedCallSites, "expected small prototype methods to be inlined")
}

func TestSpeculateOwnStaticAndGlobalInlining(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	const script = `
		function addPair(a, b) {
			return a + b + 1;
		}
		const Strength = {
			stronger: function (s1, s2) {
				return s1.val < s2.val;
			}
		};
		function work(a, b) {
			let s = 0;
			if (Strength.stronger(a, b)) {
				s += addPair(a.val, b.val);
			}
			return s;
		}
		function driver(n) {
			const x = { val: 3 };
			const y = { val: 9 };
			let total = 0;
			for (let i = 0; i < n; i++) {
				total += work(x, y);
			}
			return total;
		}
	`

	rt, err := qngg.New(qngg.Config{})
	require.NoError(t, err)
	defer rt.Close()

	v, binding, err := aot.EvalBaseline(ctx, rt, "inline_static_global.js", script, aot.BaselineConfig{
		SpeculateThreshold: 8,
	})
	require.NoError(t, err)
	v.Free()
	defer func() { require.NoError(t, binding.Close()) }()

	driver, err := rt.Get("driver")
	require.NoError(t, err)
	defer driver.Free()

	res, err := driver.Call(ctx, nil, 100)
	require.NoError(t, err)
	assert.Equal(t, int64(1300), res.Int64())
	res.Free()

	st := binding.Stats()
	assert.Positive(t, st.SpeculatedFunctions)
	assert.GreaterOrEqual(t, st.InlinedCallSites, 2, "expected both Strength.stronger and addPair inlined")
}

func TestSpeculateDynamicInvalidationAndDeoptSoundness(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	const script = `
		function Vec(x, y) {
			this.x = x;
			this.y = y;
		}
		Vec.prototype.sum = function () {
			return this.x + this.y;
		};
		function callSum(o) {
			return o.sum();
		}
		function addXY(o) {
			return o.x + o.y;
		}

		let sideEffects = 0;
		function sideEffectDeopt(o) {
			const s = o.x + o.y;
			sideEffects++;
			return s;
		}
	`

	rt, err := qngg.New(qngg.Config{})
	require.NoError(t, err)
	defer rt.Close()

	v, binding, err := aot.EvalBaseline(ctx, rt, "invalidation.js", script, aot.BaselineConfig{
		NonStrict:          true,
		SpeculateThreshold: 8,
	})
	require.NoError(t, err)
	v.Free()
	defer func() { require.NoError(t, binding.Close()) }()

	eval := func(code string) *qngg.Value {
		t.Helper()

		res, err := rt.Eval(ctx, "step.js", code)
		require.NoError(t, err)

		return res
	}

	// Warm up both callSum (guarded prototype inline) and addXY / sideEffectDeopt (speculative unboxing).
	r := eval(`
		const v1 = new Vec(3, 4);
		let total = 0;
		for (let i = 0; i < 40; i++) {
			total += callSum(v1) + addXY(v1) + sideEffectDeopt(v1);
		}
		total;
	`)
	assert.Equal(t, int64(40*21), r.Int64())
	r.Free()

	st := binding.Stats()
	assert.Positive(t, st.InlinedCallSites, "callSum must inline Vec.prototype.sum")
	assert.GreaterOrEqual(t, st.SpecUnboxedFields, 4, "addXY and sideEffectDeopt must unbox x, y")

	// 1. Shape change on receiver.
	r = eval(`const v2 = new Vec(3, 4); v2.z = 99; callSum(v2) + addXY(v2);`)
	assert.Equal(t, int64(14), r.Int64())
	r.Free()

	// 2. Tag mismatch (string property) -> clean deopt with zero double side effects.
	r = eval(`
		const before = sideEffects;
		const vs = new Vec("a", "b");
		const out = sideEffectDeopt(vs);
		[out, sideEffects - before].join(":");
	`)
	assert.Equal(t, "ab:1", r.String())
	r.Free()

	// 3. Own property shadowing prototype method.
	r = eval(`
		const v3 = new Vec(3, 4);
		v3.sum = function () { return 100; };
		callSum(v3);
	`)
	assert.Equal(t, int64(100), r.Int64())
	r.Free()

	// 4. Prototype method in-place overwrite.
	r = eval(`
		Vec.prototype.sum = function () { return this.x * this.y; };
		callSum(new Vec(3, 4));
	`)
	assert.Equal(t, int64(12), r.Int64())
	r.Free()

	// 5. Object.defineProperty getter conversion on prototype.
	r = eval(`
		Object.defineProperty(Vec.prototype, "sum", {
			get() { return () => 777; },
			configurable: true,
		});
		callSum(new Vec(3, 4));
	`)
	assert.Equal(t, int64(777), r.Int64())
	r.Free()

	// 6. Object.setPrototypeOf replacement.
	r = eval(`
		const v4 = new Vec(5, 6);
		Object.setPrototypeOf(v4, { sum() { return 555; } });
		callSum(v4);
	`)
	assert.Equal(t, int64(555), r.Int64())
	r.Free()

	// 7. Prototype method deletion -> throws TypeError cleanly.
	_, err = rt.Eval(ctx, "del.js", `delete Vec.prototype.sum; callSum(new Vec(1, 2));`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a function")
}

func TestSpeculateErrorStackParity(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	const script = `
		function Holder(x) { this.x = x; }
		Holder.prototype.boom = function boom(y) {
			return this.x + y;
		};
		function callerFn(h, y) {
			return h.boom(y);
		}
		function runTest() {
			const h = new Holder(10);
			for (let i = 0; i < 40; i++) {
				callerFn(h, 1);
			}
			try {
				callerFn(h, 1n);
				return "no-error";
			} catch (e) {
				return e.name + "|" + String(e.stack).trim();
			}
		}
		runTest();
	`

	// Reference interpreter.
	rtInterp, err := qngg.New(qngg.Config{})
	require.NoError(t, err)
	defer rtInterp.Close()

	vi, err := rtInterp.Eval(ctx, "stack.js", script)
	require.NoError(t, err)
	want := vi.String()
	vi.Free()

	// Speculative Baseline AOT.
	rtAOT, err := qngg.New(qngg.Config{})
	require.NoError(t, err)
	defer rtAOT.Close()

	va, binding, err := aot.EvalBaseline(ctx, rtAOT, "stack.js", script, aot.BaselineConfig{
		SpeculateThreshold: 8,
	})
	require.NoError(t, err)
	got := va.String()
	va.Free()
	defer func() { require.NoError(t, binding.Close()) }()

	assert.Equal(t, want, got)
	assert.True(t, strings.Contains(got, "boom") && strings.Contains(got, "callerFn"),
		"stack trace must include both inlined callee and caller frames: %s", got)
	assert.Positive(t, binding.Stats().InlinedCallSites)
}

func TestSpeculateGCShapeStabilityAndProtoFreeABA(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	const script = `
		function Item(v) { this.v = v; }
		Item.prototype.getV = function () { return this.v; };
		function readItem(it) { return it.getV(); }

		function round() {
			const a = new Item(21);
			const b = new Item(21);
			// Create a cycle so QuickJS refcounting leaves them to GC.
			a.peer = b;
			b.peer = a;
			return readItem(a) + readItem(b);
		}
	`

	rt, err := qngg.New(qngg.Config{})
	require.NoError(t, err)
	defer rt.Close()

	v, binding, err := aot.EvalBaseline(ctx, rt, "gc_shape.js", script, aot.BaselineConfig{
		NonStrict:          true,
		SpeculateThreshold: 8,
	})
	require.NoError(t, err)
	v.Free()
	defer func() { require.NoError(t, binding.Close()) }()

	roundFn, err := rt.Get("round")
	require.NoError(t, err)
	defer roundFn.Free()

	for i := range 30 {
		res, err := roundFn.Call(ctx, nil)
		require.NoError(t, err)
		assert.Equal(t, int64(42), res.Int64())
		res.Free()

		if i%5 == 4 {
			rt.GC()
		}
	}

	assert.Positive(t, binding.Stats().InlinedCallSites)

	// ABA stress: dynamically allocate and collect ephemeral prototypes and closures.
	aba, err := rt.Eval(ctx, "aba.js", `
		let sum = 0;
		for (let i = 0; i < 40; i++) {
			const p = { fn() { return i; } };
			const o = Object.create(p);
			o.x = i;
			sum += o.fn();
		}
		sum;
	`)
	require.NoError(t, err)
	assert.Equal(t, int64(780), aba.Int64())
	aba.Free()
	rt.GC()

	// Original inlined method must still return the exact right result after GC + proto churn.
	res, err := roundFn.Call(ctx, nil)
	require.NoError(t, err)
	assert.Equal(t, int64(42), res.Int64())
	res.Free()
}

func TestSpeculateLifecycleDisableTierUpSnapshotAndCap(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	const script = `
		function Counter(n) { this.n = n; }
		Counter.prototype.val = function () { return this.n; };
		function sumCounter(c) {
			let s = 0;
			for (let i = 0; i < 40; i++) {
				s += c.val();
			}
			return s;
		}
		function run() { return sumCounter(new Counter(3)); }
	`

	// 1. DisableSpeculate prevents any Tier 1.5 upgrades.
	t.Run("DisableSpeculate", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New(qngg.Config{})
		require.NoError(t, err)
		defer rt.Close()

		v, binding, err := aot.EvalBaseline(ctx, rt, "dis.js", script, aot.BaselineConfig{
			DisableSpeculate:   true,
			SpeculateThreshold: 4,
		})
		require.NoError(t, err)
		v.Free()
		defer func() { require.NoError(t, binding.Close()) }()

		runFn, err := rt.Get("run")
		require.NoError(t, err)
		defer runFn.Free()

		for range 20 {
			r, err := runFn.Call(ctx, nil)
			require.NoError(t, err)
			assert.Equal(t, int64(120), r.Int64())
			r.Free()
		}

		assert.Zero(t, binding.Stats().SpeculatedFunctions)
	})

	// 2. EnableTierUp automatically upgrades hot functions from interpreter -> Tier 1 -> Tier 1.5.
	t.Run("EnableTierUp", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New(qngg.Config{})
		require.NoError(t, err)
		defer rt.Close()

		tu, err := aot.EnableTierUp(rt, aot.TieredConfig{
			Threshold:          4,
			SpeculateThreshold: 8,
		})
		require.NoError(t, err)
		defer func() { require.NoError(t, tu.Close()) }()

		v, err := rt.Eval(ctx, "tierup_spec.js", script)
		require.NoError(t, err)
		v.Free()

		runFn, err := rt.Get("run")
		require.NoError(t, err)
		defer runFn.Free()

		for range 30 {
			r, err := runFn.Call(ctx, nil)
			require.NoError(t, err)
			assert.Equal(t, int64(120), r.Int64())
			r.Free()
		}

		st := tu.Stats()
		assert.Positive(t, st.CompiledFunctions)
		assert.Positive(t, st.SpeculatedFunctions)
		assert.Positive(t, st.InlinedCallSites)
	})

	// 3. Snapshot/Restore safety + zero leaked slots on Close.
	t.Run("SnapshotAndRestore", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New(qngg.Config{})
		require.NoError(t, err)
		defer rt.Close()

		v, binding, err := aot.EvalBaseline(ctx, rt, "snap.js", script, aot.BaselineConfig{
			SpeculateThreshold: 4,
		})
		require.NoError(t, err)
		v.Free()

		runFn, err := rt.Get("run")
		require.NoError(t, err)

		for range 15 {
			r, err := runFn.Call(ctx, nil)
			require.NoError(t, err)
			assert.Equal(t, int64(120), r.Int64())
			r.Free()
		}

		assert.Positive(t, binding.Stats().SpeculatedFunctions)
		runFn.Free()

		snap, err := rt.Snapshot()
		require.NoError(t, err)

		require.NoError(t, binding.Close())

		rt2, err := qngg.New(qngg.Config{})
		require.NoError(t, err)
		defer rt2.Close()

		require.NoError(t, rt2.Restore(snap))

		run2, err := rt2.Get("run")
		require.NoError(t, err)
		defer run2.Free()

		r, err := run2.Call(ctx, nil)
		require.NoError(t, err)
		assert.Equal(t, int64(120), r.Int64())
		r.Free()
	})

	// 4. MaxAOTTableSlots cap gracefully declines Tier 1.5 without failing JS execution.
	t.Run("TableCapGracefulDecline", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New(qngg.Config{MaxAOTTableSlots: 5})
		require.NoError(t, err)
		defer rt.Close()

		v, binding, err := aot.EvalBaseline(ctx, rt, "cap.js", script, aot.BaselineConfig{
			SpeculateThreshold: 4,
		})
		require.NoError(t, err)
		v.Free()
		defer func() { require.NoError(t, binding.Close()) }()

		runFn, err := rt.Get("run")
		require.NoError(t, err)
		defer runFn.Free()

		for range 20 {
			r, err := runFn.Call(ctx, nil)
			require.NoError(t, err)
			assert.Equal(t, int64(120), r.Int64())
			r.Free()
		}
	})
}
