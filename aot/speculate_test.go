package aot_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSpeculateGuardedProtoInliningAndNested(t *testing.T) {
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

	rt, err := qngg.New()
	require.NoError(t, err)
	defer rt.Close()

	v, binding, err := aot.EvalBaseline(ctx, rt, script, aot.BaselineConfig{Filename: "inline_proto.js", NonStrict: true,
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
	pendingO2(t, o2Inlining).Positive(st.InlinedCallSites, "expected small prototype methods to be inlined")
}

func TestSpeculateOwnStaticAndGlobalInlining(t *testing.T) {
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

	rt, err := qngg.New()
	require.NoError(t, err)
	defer rt.Close()

	v, binding, err := aot.EvalBaseline(ctx, rt, script, aot.BaselineConfig{Filename: "inline_static_global.js", SpeculateThreshold: 8})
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
	pendingO2(t, o2Inlining).GreaterOrEqual(st.InlinedCallSites, 2, "expected both Strength.stronger and addPair inlined")
}

func TestSpeculateDynamicInvalidationAndDeoptSoundness(t *testing.T) {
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

	rt, err := qngg.New()
	require.NoError(t, err)
	defer rt.Close()

	v, binding, err := aot.EvalBaseline(ctx, rt, script, aot.BaselineConfig{Filename: "invalidation.js", NonStrict: true,
		SpeculateThreshold: 8,
	})
	require.NoError(t, err)
	v.Free()
	defer func() { require.NoError(t, binding.Close()) }()

	eval := func(code string) *qngg.Value {
		t.Helper()

		res, err := rt.Eval(ctx, code, qngg.WithFilename("step.js"))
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
	pendingO2(t, o2Inlining).Positive(st.InlinedCallSites, "callSum must inline Vec.prototype.sum")
	pendingO2(t, o2Unboxing).GreaterOrEqual(st.SpecUnboxedFields, 4, "addXY and sideEffectDeopt must unbox x, y")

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
	_, err = rt.Eval(ctx, `delete Vec.prototype.sum; callSum(new Vec(1, 2));`, qngg.WithFilename("del.js"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a function")
}

func TestSpeculateErrorStackParity(t *testing.T) {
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
	rtInterp, err := qngg.New()
	require.NoError(t, err)
	defer rtInterp.Close()

	vi, err := rtInterp.Eval(ctx, script, qngg.WithFilename("stack.js"))
	require.NoError(t, err)
	want := vi.String()
	vi.Free()

	// Speculative Baseline AOT.
	rtAOT, err := qngg.New()
	require.NoError(t, err)
	defer rtAOT.Close()

	va, binding, err := aot.EvalBaseline(ctx, rtAOT, script, aot.BaselineConfig{Filename: "stack.js", SpeculateThreshold: 8})
	require.NoError(t, err)
	got := va.String()
	va.Free()
	defer func() { require.NoError(t, binding.Close()) }()

	assert.Equal(t, want, got)
	assert.True(t, strings.Contains(got, "boom") && strings.Contains(got, "callerFn"),
		"stack trace must include both inlined callee and caller frames: %s", got)
	pendingO2(t, o2Inlining).Positive(binding.Stats().InlinedCallSites)
}

func TestSpeculateGCShapeStabilityAndProtoFreeABA(t *testing.T) {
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

	rt, err := qngg.New()
	require.NoError(t, err)
	defer rt.Close()

	v, binding, err := aot.EvalBaseline(ctx, rt, script, aot.BaselineConfig{Filename: "gc_shape.js", NonStrict: true,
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
	aba, err := rt.Eval(ctx, `
		let sum = 0;
		for (let i = 0; i < 40; i++) {
			const p = { fn() { return i; } };
			const o = Object.create(p);
			o.x = i;
			sum += o.fn();
		}
		sum;
	`, qngg.WithFilename("aba.js"),
	)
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
		rt, err := qngg.New()
		require.NoError(t, err)
		defer rt.Close()

		v, binding, err := aot.EvalBaseline(ctx, rt, script, aot.BaselineConfig{Filename: "dis.js", DisableSpeculate: true,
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
		rt, err := qngg.New()
		require.NoError(t, err)
		defer rt.Close()

		tu, err := aot.EnableTierUp(rt, aot.TieredConfig{
			Threshold:          4,
			SpeculateThreshold: 8,
		})
		require.NoError(t, err)
		defer func() { require.NoError(t, tu.Close()) }()

		v, err := rt.Eval(ctx, script, qngg.WithFilename("tierup_spec.js"))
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
		pendingO2(t, o2Inlining).Positive(st.InlinedCallSites)
	})

	// 3. Snapshot/Restore safety + zero leaked slots on Close.
	t.Run("SnapshotAndRestore", func(t *testing.T) {
		rt, err := qngg.New()
		require.NoError(t, err)
		defer rt.Close()

		v, binding, err := aot.EvalBaseline(ctx, rt, script, aot.BaselineConfig{Filename: "snap.js", SpeculateThreshold: 4})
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

		rt2, err := qngg.New()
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
		rt, err := qngg.New(qngg.WithMaxAOTTableSlots(5))
		require.NoError(t, err)
		defer rt.Close()

		v, binding, err := aot.EvalBaseline(ctx, rt, script, aot.BaselineConfig{Filename: "cap.js", SpeculateThreshold: 4})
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

func TestSpeculateAsyncBatchCoalescingAndDirectCall(t *testing.T) {
	ctx := context.Background()

	const script = `
		function Acc(x, y) {
			this.x = x;
			this.y = y;
		}
		Acc.prototype.pairSum = function () {
			return this.x + this.y;
		};
		// Cyclic callee (contains a loop -> not inlined, exercises intra-batch direct call).
		Acc.prototype.loopAdd = function (n) {
			let total = 0;
			for (let i = 0; i < n; i++) {
				total += this.pairSum();
			}
			return total;
		};
		// Self-recursive callee (exercises self direct Wasm call).
		function sumDown(n) {
			if (n <= 0) return 0;
			return n + sumDown(n - 1);
		}
		function work(a, n) {
			return a.loopAdd(n) + sumDown(n);
		}
	`

	rt, err := qngg.New()
	require.NoError(t, err)
	defer rt.Close()

	// Threshold 32 (> syncSpeculateThresholdCutoff) exercises the async
	// background coalescing worker and batched multi-function module compilation.
	v, binding, err := aot.EvalBaseline(ctx, rt, script, aot.BaselineConfig{Filename: "async_batch.js", NonStrict: true,
		SpeculateThreshold: 32,
	})
	require.NoError(t, err)
	v.Free()
	defer func() { require.NoError(t, binding.Close()) }()

	eval := func(code string) *qngg.Value {
		t.Helper()

		res, err := rt.Eval(ctx, code, qngg.WithFilename("run.js"))
		require.NoError(t, err)

		return res
	}

	// Keep calling until the background batch compiles and re-polls install.
	deadline := time.Now().Add(20 * time.Second)

	for time.Now().Before(deadline) {
		r := eval(`(() => {
			const a = new Acc(3, 4);
			let s = 0;
			for (let i = 0; i < 64; i++) {
				s += work(a, 5);
			}
			return s;
		})()`)
		assert.Equal(t, int64(64*(5*7+15)), r.Int64())
		r.Free()

		if st := binding.Stats(); st.SpeculatedFunctions >= 2 && st.InlinedCallSites > 0 {
			break
		}

		time.Sleep(2 * time.Millisecond)
	}

	st := binding.Stats()
	assert.GreaterOrEqual(t, st.SpeculatedFunctions, 2, "expected async batch to upgrade multiple hot functions")
	pendingO2(t, o2Inlining).Positive(st.InlinedCallSites, "expected loopAdd to inline pairSum")

	// Execute more iterations directly on the installed Tier 1.5 batch with
	// intra-batch direct Wasm calls active.
	r := eval(`(() => {
		const a = new Acc(10, 20);
		let s = 0;
		for (let i = 0; i < 100; i++) {
			s += work(a, 6);
		}
		return s;
	})()`)
	assert.Equal(t, int64(100*(6*30+21)), r.Int64())
	r.Free()
}

func TestSpeculateAsyncBatchDeoptInvalidationAndStackParity(t *testing.T) {
	ctx := context.Background()

	const script = `
		let sideEffects = 0;
		function Item(x, y) {
			this.x = x;
			this.y = y;
		}
		// Non-inlinable cyclic callee with pure-prefix numeric unboxing + side effect.
		Item.prototype.compute = function (n) {
			const base = this.x + this.y;
			sideEffects++;
			let s = base;
			for (let i = 0; i < n; i++) {
				s = s + base;
			}
			return s;
		};
		function callerFn(it, n) {
			return it.compute(n);
		}
		function throwViaDirect(it) {
			try {
				return callerFn(it, 1);
			} catch (e) {
				return e.name + "|" + String(e.stack).trim();
			}
		}
	`

	// Reference interpreter for Error.stack parity.
	rtInterp, err := qngg.New()
	require.NoError(t, err)

	vi, err := rtInterp.Eval(ctx, script, qngg.WithFilename("deopt_batch.js"))
	require.NoError(t, err)
	vi.Free()

	wantStackVal, err := rtInterp.Eval(ctx, `throwViaDirect(new Item(10, 1n))`, qngg.WithFilename("boom.js"))
	require.NoError(t, err)
	wantStack := wantStackVal.String()
	wantStackVal.Free()
	rtInterp.Close()

	// Async batched Baseline AOT.
	rt, err := qngg.New()
	require.NoError(t, err)
	defer rt.Close()

	v, binding, err := aot.EvalBaseline(ctx, rt, script, aot.BaselineConfig{Filename: "deopt_batch.js", NonStrict: true,
		SpeculateThreshold: 32,
	})
	require.NoError(t, err)
	v.Free()
	defer func() { require.NoError(t, binding.Close()) }()

	eval := func(code string) *qngg.Value {
		t.Helper()

		res, err := rt.Eval(ctx, code, qngg.WithFilename("step.js"))
		require.NoError(t, err)

		return res
	}

	deadline := time.Now().Add(20 * time.Second)

	wantSpec := 2
	if aot.MIRO2Enabled() {
		wantSpec = 1
	}

	for time.Now().Before(deadline) {
		r := eval(`(() => {
			const it = new Item(2, 3);
			let acc = 0;
			for (let i = 0; i < 64; i++) {
				acc += callerFn(it, 2);
			}
			return acc;
		})()`)
		assert.Equal(t, int64(64*15), r.Int64())
		r.Free()

		if binding.Stats().SpeculatedFunctions >= wantSpec {
			break
		}

		time.Sleep(2 * time.Millisecond)
	}

	// With MIR O2, compute is O2's and callerFn's only gain, a direct call
	// into it, is gone (no direct calls into O2 code before M4b).
	require.GreaterOrEqual(t, binding.Stats().SpeculatedFunctions, wantSpec)

	// 1. Error.stack parity when exception is thrown inside a batch direct-called callee.
	r, err := rt.Eval(ctx, `throwViaDirect(new Item(10, 1n))`, qngg.WithFilename("boom.js"))
	require.NoError(t, err)
	assert.Equal(t, wantStack, r.String())
	r.Free()

	// 2. Callee deopts cleanly on string property with zero duplicate side effects;
	//    subsequent calls through callerFn fall back cleanly to Tier 1.
	r = eval(`(() => {
		const before = sideEffects;
		const out = callerFn(new Item("a", "b"), 1);
		return [out, sideEffects - before].join(":");
	})()`)
	assert.Equal(t, "abab:1", r.String())
	r.Free()

	// 3. Subsequent numeric calls still work cleanly after callee deopt.
	r = eval(`callerFn(new Item(4, 5), 2)`)
	assert.Equal(t, int64(27), r.Int64())
	r.Free()

	// 4. Prototype method overwrite invalidates direct call guard cleanly.
	r = eval(`
		Item.prototype.compute = function (n) { return (this.x * this.y) + n; };
		callerFn(new Item(4, 5), 7);
	`)
	assert.Equal(t, int64(27), r.Int64())
	r.Free()

	// 5. GC + ephemeral prototype churn stays sound.
	rt.GC()
	r = eval(`callerFn(new Item(6, 7), 1)`)
	assert.Equal(t, int64(43), r.Int64())
	r.Free()
}

func TestSpeculateAsyncBatchCloseAndSnapshotRaceFree(t *testing.T) {
	ctx := context.Background()

	const script = `
		function Pair(a, b) { this.a = a; this.b = b; }
		Pair.prototype.sum = function () { return this.a + this.b; };
		function run(n) {
			const p = new Pair(1, 2);
			let s = 0;
			for (let i = 0; i < n; i++) {
				s += p.sum();
			}
			return s;
		}
	`

	// Rapidly enqueue async compilation and immediately Close or Snapshot while
	// Cranelift compilation may still be in flight. Must be 100% race- and leak-free.
	for iter := range 6 {
		rt, err := qngg.New()
		require.NoError(t, err)

		v, binding, err := aot.EvalBaseline(ctx, rt, script, aot.BaselineConfig{Filename: "race.js", NonStrict: true,
			SpeculateThreshold: 32,
		})
		require.NoError(t, err)
		v.Free()

		runFn, err := rt.Get("run")
		require.NoError(t, err)

		for range 40 {
			r, err := runFn.Call(ctx, nil, 5)
			require.NoError(t, err)
			assert.Equal(t, int64(15), r.Int64())
			r.Free()
		}

		runFn.Free()

		if iter%2 == 0 {
			snap, err := rt.Snapshot()
			require.NoError(t, err)
			require.NotEmpty(t, snap)
		}

		require.NoError(t, binding.Close())
		rt.Close()
	}
}

func TestSpeculateSyncFlagOverride(t *testing.T) {
	ctx := context.Background()

	const script = `
		function Box(v) { this.v = v; }
		Box.prototype.get = function () { return this.v; };
		function readBox(b) { return b.get(); }
		function driver(n) {
			const b = new Box(9);
			let s = 0;
			for (let i = 0; i < n; i++) {
				s += readBox(b);
			}
			return s;
		}
	`

	t.Run("Baseline", func(t *testing.T) {
		rt, err := qngg.New()
		require.NoError(t, err)
		defer rt.Close()

		v, binding, err := aot.EvalBaseline(ctx, rt, script, aot.BaselineConfig{Filename: "sync_flag.js", NonStrict: true,
			SpeculateThreshold: 32,
			SyncSpeculate:      true,
		})
		require.NoError(t, err)
		v.Free()
		defer func() { require.NoError(t, binding.Close()) }()

		driver, err := rt.Get("driver")
		require.NoError(t, err)
		defer driver.Free()

		r, err := driver.Call(ctx, nil, 40)
		require.NoError(t, err)
		assert.Equal(t, int64(360), r.Int64())
		r.Free()

		assert.Positive(t, binding.Stats().SpeculatedFunctions)
		pendingO2(t, o2Inlining).Positive(binding.Stats().InlinedCallSites)
	})

	t.Run("Tiered", func(t *testing.T) {
		rt, err := qngg.New()
		require.NoError(t, err)
		defer rt.Close()

		tu, err := aot.EnableTierUp(rt, aot.TieredConfig{
			Threshold:          4,
			SpeculateThreshold: 32,
			SyncSpeculate:      true,
		})
		require.NoError(t, err)
		defer func() { require.NoError(t, tu.Close()) }()

		v, err := rt.Eval(ctx, script, qngg.WithFilename("sync_tiered.js"))
		require.NoError(t, err)
		v.Free()

		driver, err := rt.Get("driver")
		require.NoError(t, err)
		defer driver.Free()

		r, err := driver.Call(ctx, nil, 50)
		require.NoError(t, err)
		assert.Equal(t, int64(450), r.Int64())
		r.Free()

		assert.Positive(t, tu.Stats().SpeculatedFunctions)
		pendingO2(t, o2Inlining).Positive(tu.Stats().InlinedCallSites)
	})
}

func TestSpeculateInlineGetLengthExtendedArray(t *testing.T) {
	ctx := context.Background()

	const script = `
		function Holder(arr) { this.arr = arr; }
		Holder.prototype.size = function () { return this.arr.length; };
		function readSize(h) { return h.size(); }
		function run() {
			const a = [1];
			a.length = 7;
			const h = new Holder(a);
			const out = [];
			for (let i = 0; i < 32; i++) {
				out.push(readSize(h));
			}
			const big = [1];
			big.length = 0x80000001;
			const hBig = new Holder(big);
			out.push(readSize(hBig));
			return out.join(",");
		}
	`

	rt, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)
	defer func() { require.NoError(t, rt.Close()) }()

	v, binding, err := aot.EvalBaseline(ctx, rt, script, aot.BaselineConfig{
		Filename:           "inline_len.js",
		NonStrict:          true,
		SpeculateThreshold: 8,
		SyncSpeculate:      true,
	})
	require.NoError(t, err)
	v.Free()
	defer func() { require.NoError(t, binding.Close()) }()

	got, err := rt.EvalAs[string](ctx, `run()`)
	require.NoError(t, err)

	var wantParts []string
	for range 32 {
		wantParts = append(wantParts, "7")
	}

	wantParts = append(wantParts, "2147483649")
	assert.Equal(t, strings.Join(wantParts, ","), got)
	pendingO2(t, o2Inlining).Positive(binding.Stats().InlinedCallSites)
}

func TestSpeculateInlineStringLengthAndEquality(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	const script = `
		function getLen(v) { return v.length; }
		function sameStr(a, b) { return a === b; }
		function diffStr(a, b) { return a !== b; }
		function looseEq(a, b) { return a == b; }
		function runLen(arr, s, rope, custom) {
			return getLen(arr) + getLen(s) + getLen(rope) + getLen(custom);
		}
		function runEq(a, b, c, d) {
			return (sameStr(a, b) ? 1 : 0) +
				(sameStr(a, c) ? 2 : 0) +
				(diffStr(a, d) ? 4 : 0) +
				(looseEq(null, undefined) ? 8 : 0) +
				(looseEq(NaN, NaN) ? 16 : 0) +
				(looseEq(-0, 0) ? 32 : 0);
		}
	`

	rt, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)
	defer func() { require.NoError(t, rt.Close()) }()

	v, binding, err := aot.EvalBaseline(ctx, rt, script, aot.BaselineConfig{
		Filename:           "inline_unified.js",
		SpeculateThreshold: 8,
		SyncSpeculate:      true,
	})
	require.NoError(t, err)
	v.Free()
	defer func() { require.NoError(t, binding.Close()) }()

	got, err := rt.EvalAs[string](ctx, `
		const arr = [1, 2, 3];
		const dyn1 = "hel" + "lo";
		const dyn2 = "he" + "llo";
		const rope = "abcdef0123456789" + "ghijkl0123456789";
		const custom = { length: 100 };
		let lenSum = 0;
		let eqSum = 0;
		for (let i = 0; i < 40; i++) {
			lenSum += runLen(arr, dyn1, rope, custom);
			eqSum += runEq(dyn1, dyn2, "world", "hi");
		}
		lenSum + ":" + eqSum;
	`)
	require.NoError(t, err)
	// runLen = 3 + 5 + 32 + 100 = 140; 40 * 140 = 5600
	// runEq  = 1 (dyn1===dyn2) + 0 (dyn1==="world") + 4 (dyn1!=="hi") + 8 (null==undef) + 0 (NaN==NaN) + 32 (-0==0) = 45; 40 * 45 = 1800
	assert.Equal(t, "5600:1800", got)
	assert.GreaterOrEqual(t, binding.Stats().InlinedCallSites, 4)
}
