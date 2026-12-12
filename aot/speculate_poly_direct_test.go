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

func waitForSpeculated(
	t *testing.T,
	ctx context.Context,
	binding *aot.BaselineBinding,
	fn *qngg.Value,
	want string,
) {
	t.Helper()

	deadline := time.Now().Add(3 * time.Second)
	for binding.Stats().SpeculatedFunctions == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)

		res, err := fn.Call(ctx, nil)
		require.NoError(t, err)
		assert.Equal(t, want, res.String())
		res.Free()
	}

	require.Positive(t, binding.Stats().SpeculatedFunctions, "expected Tier 1.5 speculation to install")
}

func TestPolyDirectABIFourWayRichardsPattern(t *testing.T) {
	ctx := context.Background()

	// 4 distinct task classes whose run() methods contain loops so the inliner
	// rejects them, forcing 4-way polymorphic fast-ABI direct calls at
	// `this.task.run(p)` (with varying formal arities and extra/missing args).
	const script = `
		function TaskA(scale) { this.scale = scale; }
		TaskA.prototype.run = function() {
			let s = 0;
			for (let i = 0; i < 3; i++) s += this.scale + i;
			return s;
		};

		function TaskB(bias) { this.bias = bias; }
		TaskB.prototype.run = function(p) {
			let s = this.bias;
			for (let i = 0; i < 3; i++) s += p.v + i;
			return s;
		};

		function TaskC(mult) { this.mult = mult; }
		TaskC.prototype.run = function(p, extra) {
			let s = extra === undefined ? 7 : extra;
			for (let i = 0; i < 2; i++) s += p.v * this.mult + i;
			return s;
		};

		function TaskD(base) { this.base = base; }
		TaskD.prototype.run = function(p) {
			let s = this.base;
			for (let i = 0; i < 4; i++) s += (p.v ^ i);
			return s;
		};

		function Runner(task) { this.task = task; }
		Runner.prototype.step = function(p) {
			return this.task.run(p);
		};

		const runners = [
			new Runner(new TaskA(3)),
			new Runner(new TaskB(5)),
			new Runner(new TaskC(2)),
			new Runner(new TaskD(11)),
		];

		function workload() {
			let total = 0;
			for (let i = 0; i < 64; i++) {
				total += runners[i & 3].step({ v: i + 1 });
			}
			return total;
		}
		workload();
	`

	want := evalInterp(t, ctx, script, "poly_direct_4way.js")

	for _, thresh := range []uint32{8, 24} {
		rt, err := qngg.New(qngg.WithLeakCheck())
		require.NoError(t, err)

		v, binding, err := aot.EvalBaseline(ctx, rt, script, aot.BaselineConfig{
			Filename:           "poly_direct_4way.js",
			SpeculateThreshold: thresh,
		})
		require.NoError(t, err)
		assert.Equal(t, want, v.String(), "initial threshold=%d", thresh)
		v.Free()

		wl, err := rt.Get("workload")
		require.NoError(t, err)
		waitForSpeculated(t, ctx, binding, wl, want)

		// Run again on installed Tier 1.5 4-way polymorphic direct ABI.
		res, err := wl.Call(ctx, nil)
		require.NoError(t, err)
		assert.Equal(t, want, res.String(), "post-spec threshold=%d", thresh)
		res.Free()
		wl.Free()

		require.NoError(t, binding.Close())
		rt.Close()
	}
}

func TestPolyDirectABIMixedInlineAndDirectDeltaBluePattern(t *testing.T) {
	ctx := context.Background()

	// Mixed polymorphic call site (like DeltaBlue's c.execute()):
	// Arm 0 & 1 are tiny (inlineable), Arm 2 & 3 contain loops (non-inlineable,
	// dispatched via polymorphic fast-ABI direct calls on bailout).
	const script = `
		function StayC(v) { this.v = v; }
		StayC.prototype.execute = function() { return this.v; };

		function EditC(v) { this.v = v; }
		EditC.prototype.execute = function() { return this.v + 1; };

		function ScaleC(v, k) { this.v = v; this.k = k; }
		ScaleC.prototype.execute = function() {
			let acc = this.v;
			for (let i = 0; i < 3; i++) acc += this.k + i;
			return acc;
		};

		function EqualC(v, w) { this.v = v; this.w = w; }
		EqualC.prototype.execute = function() {
			let acc = 0;
			for (let i = 0; i < 2; i++) acc += this.v + this.w + i;
			return acc;
		};

		const list = [
			new StayC(10),
			new EditC(20),
			new ScaleC(3, 4),
			new EqualC(7, 8),
		];

		function execAll() {
			let sum = 0;
			for (let i = 0; i < 40; i++) {
				sum += list[i & 3].execute();
			}
			return sum;
		}
		execAll();
	`

	want := evalInterp(t, ctx, script, "poly_mixed.js")

	rt, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)
	defer rt.Close()

	v, binding, err := aot.EvalBaseline(ctx, rt, script, aot.BaselineConfig{
		Filename:           "poly_mixed.js",
		SpeculateThreshold: 20,
	})
	require.NoError(t, err)
	assert.Equal(t, want, v.String())
	v.Free()

	fn, err := rt.Get("execAll")
	require.NoError(t, err)
	waitForSpeculated(t, ctx, binding, fn, want)

	res, err := fn.Call(ctx, nil)
	require.NoError(t, err)
	assert.Equal(t, want, res.String())
	res.Free()
	fn.Free()

	require.NoError(t, binding.Close())
}

func TestPolyDirectABIMissMonkeyPatchGCAndErrorStack(t *testing.T) {
	ctx := context.Background()

	const baseScript = `
		function A(n) { this.n = n; }
		A.prototype.run = function(x) {
			let s = this.n;
			for (let i = 0; i < 2; i++) s += x + i;
			if (x < 0) throw new TypeError("boom-A:" + x);
			return s;
		};

		function B(n) { this.n = n; }
		B.prototype.run = function(x) {
			let s = this.n * 2;
			for (let i = 0; i < 2; i++) s += x + i;
			if (x < 0) throw new RangeError("boom-B:" + x);
			return s;
		};

		function C(n) { this.n = n; }
		C.prototype.run = function(x) {
			let s = this.n * 3;
			for (let i = 0; i < 2; i++) s += x + i;
			if (x < 0) throw new Error("boom-C:" + x);
			return s;
		};

		function D(n) { this.n = n; }
		D.prototype.run = function(x) {
			let s = this.n * 4;
			for (let i = 0; i < 2; i++) s += x + i;
			return s;
		};

		function dispatchOne(obj, x) {
			return obj.run(x);
		}

		const objs = [new A(1), new B(2), new C(3), new D(4)];
		function warm() {
			let acc = 0;
			for (let i = 0; i < 32; i++) {
				acc += dispatchOne(objs[i & 3], i);
			}
			return acc;
		}
		warm();
	`

	const postChecks = `
		// 1. Guard miss: 5th unseen class falls back cleanly to generic $call1.
		function E(n) { this.n = n; }
		E.prototype.run = function(x) { return this.n * 100 + x; };
		const rMiss = dispatchOne(new E(7), 5);

		// 2. Error.stack parity across polymorphic fast-ABI arms.
		let stackInfo = [];
		for (let i = 0; i < 3; i++) {
			try {
				dispatchOne(objs[i], -i - 1);
			} catch (e) {
				const hasDispatch = String(e.stack).indexOf("dispatchOne") >= 0;
				stackInfo.push(e.name + ":" + e.message + ":" + hasDispatch);
			}
		}

		// 3. Monkey-patch B.prototype.run after Tier 1.5 installation.
		B.prototype.run = function(x) { return 9000 + x + this.n; };
		const rPatched = dispatchOne(objs[1], 10);

		// 4. Delete & replace C.prototype.run, triggering GC invalidation.
		const origC = C.prototype.run;
		C.prototype.run = function(x) { return 5000 + x; };
		const rReplaced = dispatchOne(objs[2], 3);
		void origC;

		[rMiss, stackInfo.join("|"), rPatched, rReplaced].join(";")
	`

	want := evalInterp(t, ctx, baseScript+"\n"+postChecks, "poly_edge.js")

	rt, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)
	defer rt.Close()

	v, binding, err := aot.EvalBaseline(ctx, rt, baseScript, aot.BaselineConfig{
		Filename:           "poly_edge.js",
		SpeculateThreshold: 8,
	})
	require.NoError(t, err)
	v.Free()

	require.Positive(t, binding.Stats().SpeculatedFunctions)

	// Force GC before and during post-checks to verify aot_inlined/proto_epoch safety.
	rt.GC()

	res, err := rt.Eval(ctx, postChecks, qngg.WithFilename("poly_edge_post.js"))
	require.NoError(t, err)
	got := res.String()
	res.Free()
	assert.Equal(t, want, got)

	rt.GC()
	require.NoError(t, binding.Close())
}

func TestReadOnlyClosureVarsInliningAndNoAliasing(t *testing.T) {
	ctx := context.Background()

	const script = `
		// 1. Captured const & mutable outer let observed between calls.
		let outerMul = 3;
		const outerBias = 10;
		const outerObj = { tag: "ok", bonus: 7 };
		function makeClosures() {
			return {
				compute: function(x) {
					return x * outerMul + outerBias + outerObj.bonus;
				},
				makeAdder: function(k) {
					return function(x) { return x + k; };
				},
			};
		}
		const api = makeClosures();
		const add5 = api.makeAdder(5);
		const add100 = api.makeAdder(100);

		function callCompute(n) {
			let s = 0;
			for (let i = 0; i < n; i++) s += api.compute(i);
			return s;
		}

		// 2. Distinct closure instances sharing identical bytecode MUST NOT alias
		// even on objects with the exact same shape!
		const box5 = { fn: add5 };
		const box100 = { fn: add100 };
		function callBox(b, x) {
			return b.fn(x);
		}

		// 3. Global closure call + (0, ns.fn)(x) OpGetField+OpCall path.
		const ns = { f: add5 };
		function callDirectChain(x) {
			return (0, ns.f)(x) + add5(x);
		}

		// 4. Mutable closure var callee (OpPutVarRef) must NOT be mis-inlined.
		function makeCounter(start) {
			let c = start;
			return function(d) {
				c += d;
				return c;
			};
		}
		const inc = makeCounter(0);
		function callCounter(n) {
			let last = 0;
			for (let i = 0; i < n; i++) last = inc(1);
			return last;
		}

		// Warm up everything past SpeculateThreshold.
		let r1 = callCompute(20);
		outerMul = 5; // mutate outer captured let AFTER Tier 1.5 inlining!
		let r2 = callCompute(20);

		let rBox = 0;
		for (let i = 0; i < 20; i++) rBox += callBox(box5, i);
		// Now pass box100 (same shape, different closure JSObject* -> must bail out & return x + 100!)
		let rBox100 = callBox(box100, 7);

		let rChain = 0;
		for (let i = 0; i < 20; i++) rChain += callDirectChain(i);
		// Swap ns.f to add100 after Tier 1.5 -> must see new closure!
		ns.f = add100;
		let rChainSwapped = callDirectChain(4);

		let rCnt = callCounter(25);

		[r1, r2, rBox, rBox100, rChain, rChainSwapped, rCnt].join(",")
	`

	want := evalInterp(t, ctx, script, "closure_inline.js")

	rt, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)
	defer rt.Close()

	v, binding, err := aot.EvalBaseline(ctx, rt, script, aot.BaselineConfig{
		LegacyBaseline:     true,
		Filename:           "closure_inline.js",
		SpeculateThreshold: 8,
	})
	require.NoError(t, err)
	got := v.String()
	v.Free()

	assert.Equal(t, want, got)
	st := binding.Stats()
	assert.Positive(t, st.SpeculatedFunctions, "expected closure callers to speculate")
	assert.Positive(t, st.InlinedCallSites, "expected read-only closure callees to be inlined")

	require.NoError(t, binding.Close())
}

func TestReadOnlyClosureVarsTDZAbort(t *testing.T) {
	ctx := context.Background()

	// Closure captures a block-scoped `let` via OpGetVarRefCheck.
	// Calling the closure after initialization warms up Tier 1.5 inlining;
	// calling a fresh closure created BEFORE its `let` initializes must abort
	// cleanly and throw ReferenceError matching the interpreter.
	const script = `
		function invoke(holder) {
			return holder.read();
		}

		let ready;
		const okHolder = { read: function() { return ready + 1; } };
		ready = 41;

		let sum = 0;
		for (let i = 0; i < 25; i++) {
			sum += invoke(okHolder);
		}

		let tdzErr = "none";
		{
			const badHolder = { read: function() { return notYet + 1; } };
			try {
				invoke(badHolder);
			} catch (e) {
				tdzErr = e.name;
			}
			let notYet = 99;
			void notYet;
		}

		// Also test same-closure TDZ by passing a closure whose own outer let is
		// in TDZ into a caller already specialized on another closure.
		let tdzErr2 = "none";
		function makeTDZCase() {
			let res = "";
			const fn = function() { return late + 1; };
			function callIt() { return fn(); }
			try {
				callIt();
			} catch (e) {
				res = e.name;
			}
			let late = 10;
			let ok = 0;
			for (let i = 0; i < 25; i++) ok += callIt();
			return res + ":" + ok;
		}
		tdzErr2 = makeTDZCase();

		sum + "|" + tdzErr + "|" + tdzErr2
	`

	want := evalInterp(t, ctx, script, "closure_tdz.js")

	rt, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)
	defer rt.Close()

	v, binding, err := aot.EvalBaseline(ctx, rt, script, aot.BaselineConfig{
		Filename:           "closure_tdz.js",
		SpeculateThreshold: 8,
	})
	require.NoError(t, err)
	got := v.String()
	v.Free()

	assert.Equal(t, want, got)
	require.NoError(t, binding.Close())
}

func TestInterruptCoarseningCancellationNestedAndSpecAcceleration(t *testing.T) {
	// 1. Prompt cancellation of tight infinite loop and nested infinite loop.
	for _, tc := range []struct {
		name   string
		mode   qngg.InterruptionMode
		script string
	}{
		{
			name:   "tight_default",
			mode:   qngg.InterruptDefault,
			script: `function run() { for (;;) {} }`,
		},
		{
			name:   "tight_strict",
			mode:   qngg.InterruptStrict,
			script: `function run() { for (;;) {} }`,
		},
		{
			name: "nested_default",
			mode: qngg.InterruptDefault,
			script: `
				function run() {
					let x = 0;
					for (let i = 0; i < 1e9; i++) {
						for (let j = 0; j < 100; j++) {
							x = (x + j) | 0;
						}
					}
					return x;
				}
			`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt, err := qngg.New(qngg.WithLeakCheck(), qngg.WithInterruption(tc.mode))
			require.NoError(t, err)
			defer rt.Close()

			// Compile and bind the AOT loop with an uncanceled context first so
			// slow CI compilation never expires the timeout before entering JS.
			v, binding, err := aot.EvalBaseline(context.Background(), rt, tc.script, aot.BaselineConfig{
				Filename: tc.name + ".js",
			})
			require.NoError(t, err)
			v.Free()
			defer func() { require.NoError(t, binding.Close()) }()

			runFn, err := rt.Get("run")
			require.NoError(t, err)
			defer runFn.Free()

			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
			defer cancel()

			start := time.Now()
			res, err := runFn.Call(ctx, nil)
			elapsed := time.Since(start)

			if res != nil {
				res.Free()
			}

			require.ErrorIs(t, err, qngg.ErrInterrupted)
			assert.Less(t, elapsed, 2*time.Second, "interruption took too long: %v", elapsed)
		})
	}

	// 2. Bounded nested loops across 64-stride boundaries match interpreter exactly.
	t.Run("nested_stride_boundary_parity", func(t *testing.T) {
		ctx := context.Background()

		const script = `
			function sumGrid(rows, cols) {
				let s = 0;
				for (let r = 0; r < rows; r++) {
					for (let c = 0; c < cols; c++) {
						s += (r * 3 + c) & 7;
					}
				}
				return s;
			}
			[sumGrid(1, 1), sumGrid(8, 8), sumGrid(9, 9), sumGrid(20, 17)].join(",")
		`

		want := evalInterp(t, ctx, script, "grid.js")

		rt, err := qngg.New(qngg.WithLeakCheck())
		require.NoError(t, err)
		defer rt.Close()

		v, binding, err := aot.EvalBaseline(ctx, rt, script, aot.BaselineConfig{
			Filename: "grid.js",
		})
		require.NoError(t, err)
		assert.Equal(t, want, v.String())
		v.Free()
		require.NoError(t, binding.Close())
	})

	// 3. Tier 1.5 speculation acceleration still triggers on a hot loop inside a
	// function invoked far fewer times than DefaultSpeculateThreshold (256).
	t.Run("tier15_loop_spec_acceleration", func(t *testing.T) {
		ctx := context.Background()

		const script = `
			function Box(v) { this.v = v; }
			Box.prototype.get = function() { return this.v; };
			function hotLoop(b, n) {
				let s = 0;
				for (let i = 0; i < n; i++) {
					s += b.get();
				}
				return s;
			}
			var b = new Box(3);
			// Call 1 runs 25,000 iterations -> coarsened interrupt poll fires ->
			// accelerates hotLoop's aot_spec_budget down to 1!
			hotLoop(b, 25000);
		`

		rt, err := qngg.New(qngg.WithLeakCheck())
		require.NoError(t, err)
		defer rt.Close()

		v, binding, err := aot.EvalBaseline(ctx, rt, script, aot.BaselineConfig{
			Filename:           "accel.js",
			SpeculateThreshold: 256,
		})
		require.NoError(t, err)
		assert.Equal(t, "75000", v.String())
		v.Free()

		// A handful of tiny calls (far below 256) should now trigger async
		// Tier 1.5 speculation and install hotLoop's inlined version.
		hotLoop, err := rt.Get("hotLoop")
		require.NoError(t, err)
		boxVal, err := rt.Get("b")
		require.NoError(t, err)
		argN := rt.NewInt32(5)

		deadline := time.Now().Add(3 * time.Second)
		calls := 0

		// Until hotLoop's inlined version is in (with O2 everywhere,
		// Box.prototype.get may be compiled first).
		for st := binding.Stats(); (st.SpeculatedFunctions == 0 || st.InlinedCallSites == 0) &&
			time.Now().Before(deadline); st = binding.Stats() {
			time.Sleep(5 * time.Millisecond)

			res, callErr := hotLoop.Call(ctx, nil, boxVal, argN)
			require.NoError(t, callErr)
			assert.Equal(t, "15", res.String())
			res.Free()

			calls++
			if calls > 64 {
				break
			}
		}

		argN.Free()
		boxVal.Free()
		hotLoop.Free()

		st := binding.Stats()
		assert.Positive(t, st.SpeculatedFunctions, "expected hot loop to accelerate Tier 1.5 before 256 calls (calls=%d)", calls)
		assert.Positive(t, st.InlinedCallSites)

		require.NoError(t, binding.Close())
	})
}

func TestReadOnlyClosureVarsGCInvalidation(t *testing.T) {
	ctx := context.Background()

	// Ensure creating a closure, warming up Tier 1.5 on it, replacing it, and
	// running GC bumps proto_epoch via aot_inlined=1 and never dereferences a
	// freed closure's var_refs.
	const script = `
		function makeFn(seed) {
			const k = seed;
			return function(x) { return x + k; };
		}
		const holder = { f: makeFn(10) };
		function run(x) { return holder.f(x); }
		let acc = 0;
		for (let i = 0; i < 30; i++) acc += run(i);
		acc
	`

	rt, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)
	defer rt.Close()

	v, binding, err := aot.EvalBaseline(ctx, rt, script, aot.BaselineConfig{
		LegacyBaseline:     true,
		Filename:           "closure_gc.js",
		SpeculateThreshold: 8,
	})
	require.NoError(t, err)
	assert.Equal(t, "735", v.String())
	v.Free()

	assert.Positive(t, binding.Stats().InlinedCallSites)

	// Drop the old closure, trigger GC (frees JSObject* -> bumps proto_epoch),
	// allocate churn to reuse heap addresses, and verify run() returns the new value.
	v2, err := rt.Eval(ctx, `
		holder.f = makeFn(500);
		let churn = [];
		for (let i = 0; i < 200; i++) churn.push(makeFn(i));
		churn = null;
	`, qngg.WithFilename("closure_gc_swap.js"))
	require.NoError(t, err)
	v2.Free()

	rt.GC()

	v3, err := rt.Eval(ctx, `run(7)`, qngg.WithFilename("closure_gc_check.js"))
	require.NoError(t, err)
	assert.Equal(t, "507", strings.TrimSpace(v3.String()))
	v3.Free()

	require.NoError(t, binding.Close())
}
