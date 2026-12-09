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

func TestSpeculatePolymorphic4WayInliningAndSubclassLayouts(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	// Models DeltaBlue-style subclass inheritance where two subclasses share an
	// inherited method on Base.prototype (`getVal`) with DIFFERENT property slot
	// offsets, plus 2 other classes with distinct methods (4-way polymorphic site).
	const script = `
		function Base() {}
		Base.prototype.getVal = function () { return this.val; };

		function SubA(v) {
			this.val = v;
		}
		SubA.prototype = Object.create(Base.prototype);

		function SubB(tag, v) {
			this.tag = tag;
			this.extra = 1;
			this.val = v; // different slot offset than SubA!
		}
		SubB.prototype = Object.create(Base.prototype);

		function MulC(v) {
			this.v = v;
		}
		MulC.prototype.getVal = function () { return this.v * 2; };

		function AddD(v) {
			this.v = v;
		}
		AddD.prototype.getVal = function () { return this.v + 10; };

		function OtherE(v) {
			this.v = v;
		}
		OtherE.prototype.getVal = function () { return this.v * 3; };

		function sumAll(items) {
			let s = 0;
			for (let i = 0; i < items.length; i++) {
				s += items[i].getVal();
			}
			return s;
		}
	`

	rt, err := qngg.New(qngg.Config{})
	require.NoError(t, err)
	defer rt.Close()

	v, binding, err := aot.EvalBaseline(ctx, rt, "poly4.js", script, aot.BaselineConfig{
		NonStrict:          true,
		SpeculateThreshold: 8,
	})
	require.NoError(t, err)
	v.Free()
	defer func() { require.NoError(t, binding.Close()) }()

	eval := func(code string) *qngg.Value {
		t.Helper()

		r, err := rt.Eval(ctx, "step.js", code)
		require.NoError(t, err)

		return r
	}

	// Warm up 4-way polymorphic call site (SubA, SubB, MulC, AddD).
	r := eval(`
		const items = [new SubA(5), new SubB("b", 7), new MulC(4), new AddD(3)];
		let total = 0;
		for (let i = 0; i < 40; i++) {
			total += sumAll(items);
		}
		total;
	`)
	// 5 + 7 + 8 + 13 = 33 per call; 40 * 33 = 1320.
	assert.Equal(t, int64(1320), r.Int64())
	r.Free()

	st := binding.Stats()
	assert.Positive(t, st.SpeculatedFunctions)
	assert.Positive(t, st.InlinedCallSites, "4-way polymorphic method site must inline")

	// Unseen 5th shape must cleanly fall back to Tier 1 call.
	r = eval(`sumAll([new SubA(1), new OtherE(9), new SubB("x", 2)]);`)
	assert.Equal(t, int64(1+27+2), r.Int64())
	r.Free()

	// Overwrite one arm's prototype method in-place -> immediate invalidation for that arm.
	r = eval(`
		MulC.prototype.getVal = function () { return this.v * 10; };
		sumAll([new SubA(5), new SubB("b", 7), new MulC(4), new AddD(3)]);
	`)
	assert.Equal(t, int64(5+7+40+13), r.Int64())
	r.Free()

	// Shadow method on one instance -> immediate guard miss & fallback.
	r = eval(`
		const shadowed = new SubA(5);
		shadowed.getVal = function () { return 999; };
		sumAll([shadowed, new SubB("b", 7)]);
	`)
	assert.Equal(t, int64(1006), r.Int64())
	r.Free()

	// Delete method on one prototype -> throws TypeError cleanly.
	_, err = rt.Eval(ctx, "del.js", `delete AddD.prototype.getVal; sumAll([new AddD(1)]);`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a function")
}

func TestSpeculateDirectAndDelegatedConstructorsParityAndInvalidation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	const script = `
		var Class = {
			create: function () {
				return function () {
					this.initialize.apply(this, arguments);
				};
			}
		};

		var Vec = Class.create();
		Vec.prototype = {
			x: 0.0,
			y: 0.0,
			z: 0.0,
			initialize: function (x, y, z) {
				this.x = (x ? x : 0);
				this.y = (y ? y : 0);
				this.z = (z ? z : 0);
			},
			add: function (v, w) {
				return new Vec(v.x + w.x, v.y + w.y, v.z + w.z);
			},
			sub: function (v, w) {
				if (!w || !v) throw new TypeError("missing vec");
				return new Vec(v.x - w.x, v.y - w.y, v.z - w.z);
			}
		};

		var Color = Class.create();
		Color.prototype = {
			red: 0.0,
			green: 0.0,
			blue: 0.0,
			initialize: function (r, g, b) {
				if (!r) r = 0.0;
				if (!g) g = 0.0;
				if (!b) b = 0.0;
				this.red = r;
				this.green = g;
				this.blue = b;
			}
		};

		// Edge case: repeated arg store + chained default-then-ternary must match JS exactly.
		function DupArg(a) {
			this.p = a;
			this.q = a;
		}
		function DoubleDefault(a) {
			if (!a) a = 5;
			this.x = a ? a : 9;
		}
		function OrDefault(a, b) {
			this.a = a || 7;
			this.b = b;
		}

		function runWorkload(n) {
			var acc = 0;
			var a = new Vec(1.5, -0.0, NaN);
			var b = new Vec(2.5, 4, 6);
			for (var i = 0; i < n; i++) {
				var c = Vec.prototype.add(a, b);
				var d = Vec.prototype.sub(c, a);
				var col = new Color(0, 0.5, undefined);
				acc += d.x + d.y + d.z + col.red + col.green + col.blue;
			}
			var da = new DupArg({ k: 42 });
			var dd = new DoubleDefault(0);
			var od = new OrDefault(0, 3);
			return acc + da.p.k + da.q.k + dd.x + od.a + od.b + (Object.is(a.y, 0) ? 1 : 0);
		}
	`

	// Reference interpreter.
	rtInterp, err := qngg.New(qngg.Config{})
	require.NoError(t, err)
	defer rtInterp.Close()

	vi, err := rtInterp.Eval(ctx, "ctor.js", script+"\nrunWorkload(50);")
	require.NoError(t, err)
	want := vi.Float64()
	vi.Free()

	// Baseline AOT + Speculative Tier 1.5.
	rtAOT, err := qngg.New(qngg.Config{})
	require.NoError(t, err)
	defer rtAOT.Close()

	va, binding, err := aot.EvalBaseline(ctx, rtAOT, "ctor.js", script, aot.BaselineConfig{
		NonStrict:          true,
		SpeculateThreshold: 8,
	})
	require.NoError(t, err)
	va.Free()
	defer func() { require.NoError(t, binding.Close()) }()

	eval := func(code string) *qngg.Value {
		t.Helper()

		r, err := rtAOT.Eval(ctx, "step.js", code)
		require.NoError(t, err)

		return r
	}

	r := eval(`runWorkload(50);`)
	assert.Equal(t, want, r.Float64())
	r.Free()

	// Cold throw guard clause in inlined Vec.prototype.sub must throw TypeError with exact stack frame.
	r = eval(`
		var msg = "";
		try {
			Vec.prototype.sub(new Vec(1, 2, 3), null);
		} catch (e) {
			msg = e.name + "|" + e.message + "|" + String(e.stack);
		}
		msg;
	`)
	assert.Contains(t, r.String(), "TypeError|missing vec|")
	assert.Contains(t, r.String(), "sub")
	r.Free()

	// In-place Vec.prototype.initialize overwrite must take effect immediately.
	r = eval(`
		Vec.prototype.initialize = function (x, y, z) {
			this.x = x * 10;
			this.y = y * 10;
			this.z = z * 10;
		};
		var v2 = new Vec(1, 2, 3);
		v2.x + v2.y + v2.z;
	`)
	assert.Equal(t, int64(60), r.Int64())
	r.Free()

	// Prototype setter on `x` must be invoked rather than bypassed by direct-fill cache.
	r = eval(`
		var setterHit = 0;
		Object.defineProperty(Color.prototype, "red", {
			set: function (v) { setterHit += 100 + v; },
			get: function () { return 0; },
			configurable: true,
		});
		new Color(5, 1, 2);
		setterHit;
	`)
	assert.Equal(t, int64(105), r.Int64())
	r.Free()

	// Function.prototype.apply override must invalidate delegated ctor fast path.
	r = eval(`
		var applyCalls = 0;
		var origApply = Function.prototype.apply;
		Function.prototype.apply = function (t, args) {
			applyCalls++;
			return origApply.call(this, t, args);
		};
		new Vec(1, 1, 1);
		Function.prototype.apply = origApply;
		applyCalls;
	`)
	assert.Equal(t, int64(1), r.Int64())
	r.Free()

	// Delegated ctor throwing inside initialize must preserve Error.stack parity with interpreter.
	const throwScript = `
		var Thrower = Class.create();
		Thrower.prototype = {
			initialize: function boomInit(n) {
				if (n < 0) throw new RangeError("bad n");
				this.n = n;
			}
		};
		function makeThrower(n) { return new Thrower(n); }
		(function () {
			for (var i = 0; i < 20; i++) makeThrower(i);
			try {
				makeThrower(-1);
				return "no-throw";
			} catch (e) {
				return e.name + "|" + e.message + "|" + String(e.stack).trim();
			}
		})();
	`

	ti, err := rtInterp.Eval(ctx, "delegated_throw.js", throwScript)
	require.NoError(t, err)
	wantStack := ti.String()
	ti.Free()

	ta, err := rtAOT.Eval(ctx, "delegated_throw.js", throwScript)
	require.NoError(t, err)
	gotStack := ta.String()
	ta.Free()

	assert.True(t, strings.Contains(gotStack, "RangeError|bad n|"))
	assert.Equal(t, wantStack, gotStack, "delegated ctor throw must match interpreter Error.stack")
}

func TestSpeculateMutableArgsAndGCStability(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	// Exercise OpPutArg on RC object values across both normal return and bailout paths.
	const script = `
		function Box(x) { this.x = x; }
		Box.prototype.pick = function (a, b) {
			if (!a) a = { val: 7 };
			return this.x + a.val + b;
		};
		function runPick(box, a, b) {
			return box.pick(a, b);
		}
	`

	rt, err := qngg.New(qngg.Config{})
	require.NoError(t, err)
	defer rt.Close()

	v, binding, err := aot.EvalBaseline(ctx, rt, "mutarg.js", script, aot.BaselineConfig{
		NonStrict:          true,
		SpeculateThreshold: 8,
	})
	require.NoError(t, err)
	v.Free()
	defer func() { require.NoError(t, binding.Close()) }()

	r, err := rt.Eval(ctx, "run.js", `
		const box = new Box(10);
		let sum = 0;
		for (let i = 0; i < 40; i++) {
			sum += runPick(box, { val: 2 }, 3);
		}
		// Trigger bailout inside pick (BigInt addition throws TypeError via fallback) after OpPutArg.
		let threw = false;
		try {
			runPick(box, { val: 2 }, 1n);
		} catch (e) {
			threw = e instanceof TypeError;
		}
		// Verify GC + Snapshot/Restore after polymorphic & ctor activity.
		sum + (threw ? 1 : 0);
	`)
	require.NoError(t, err)
	assert.Equal(t, int64(40*15+1), r.Int64())
	r.Free()

	rt.GC()
	snap, err := rt.Snapshot()
	require.NoError(t, err)
	require.NotEmpty(t, snap)
}

func TestCtorCacheSafetyRegressions(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	// 1. Snapshot/Restore + GC constructor churn must clear qjs_ctor_cache cleanly.
	t.Run("SnapshotRestoreAndGCCtorChurn", func(t *testing.T) {
		t.Parallel()

		const script = `
			function Point(x, y) { this.x = x; this.y = y; }
			function makeSum(n) {
				let s = 0;
				for (let i = 0; i < n; i++) {
					const p = new Point(i, i + 1);
					s += p.x + p.y;
				}
				return s;
			}
		`

		rt1, err := qngg.New(qngg.Config{})
		require.NoError(t, err)
		defer rt1.Close()

		v, binding, err := aot.EvalBaseline(ctx, rt1, "snap_ctor.js", script, aot.BaselineConfig{
			NonStrict:          true,
			SpeculateThreshold: 8,
		})
		require.NoError(t, err)
		v.Free()

		r, err := rt1.Eval(ctx, "warm.js", `makeSum(20);`)
		require.NoError(t, err)
		assert.Equal(t, int64(400), r.Int64())
		r.Free()

		snap, err := rt1.Snapshot()
		require.NoError(t, err)
		require.NoError(t, binding.Close())

		rt2, err := qngg.New(qngg.Config{})
		require.NoError(t, err)
		defer rt2.Close()

		require.NoError(t, rt2.Restore(snap))

		// Churn ephemeral constructors and GC on restored runtime, then call original Point.
		r2, err := rt2.Eval(ctx, "post_restore.js", `
			let extra = 0;
			for (let i = 0; i < 60; i++) {
				const Ephem = function (a) { this.a = a; };
				extra += (new Ephem(i)).a;
			}
			extra + makeSum(10);
		`)
		require.NoError(t, err)
		assert.Equal(t, int64(1770+100), r2.Int64())
		r2.Free()

		rt2.GC()

		r3, err := rt2.Eval(ctx, "post_gc.js", `makeSum(10);`)
		require.NoError(t, err)
		assert.Equal(t, int64(100), r3.Int64())
		r3.Free()
	})

	// 2. Throwing and shape-mutating constructors inside an inlined callee must
	// decline direct-fill-only and bail out to Tier 1 with exact Error.stack and
	// zero stale pre-guarded shape corruption.
	t.Run("InlinedCtorThrowAndShapeMutationSafety", func(t *testing.T) {
		t.Parallel()

		const script = `
			var Class = {
				create: function () {
					return function () { this.initialize.apply(this, arguments); };
				}
			};
			var Box = Class.create();
			Box.prototype = {
				initialize: function (v) { this.v = v; }
			};

			function MutCtor(o) {
				delete o.x;
				this.v = 1;
			}

			var Helper = {
				makeBox: function makeBox(v) {
					return new Box(v);
				},
				mutateAndWrite: function mutateAndWrite(o) {
					var r = new MutCtor(o);
					o.y = 42;
					return r.v + o.y + (o.x === undefined ? 10 : 0);
				}
			};

			function callMakeBox(v) { return Helper.makeBox(v); }
			function callMut(o) { return Helper.mutateAndWrite(o); }

			function runTest() {
				for (var i = 0; i < 30; i++) {
					callMakeBox(i);
					callMut({ x: 1, y: 2 });
				}
				var mutObj = { x: 1, y: 2 };
				var mutRes = callMut(mutObj);

				// Overwrite Box.prototype.initialize in-place (no proto_epoch bump) to throw.
				Box.prototype.initialize = function explodingInit(v) {
					if (v < 0) throw new TypeError("boom:" + v);
					this.v = v;
				};
				var stackOut = "";
				try {
					callMakeBox(-7);
				} catch (e) {
					stackOut = e.name + "|" + e.message + "|" + String(e.stack).trim();
				}
				return mutRes + "|" + mutObj.y + "|" + ("x" in mutObj) + "|" + stackOut;
			}
			runTest();
		`

		rtInterp, err := qngg.New(qngg.Config{})
		require.NoError(t, err)
		defer rtInterp.Close()

		vi, err := rtInterp.Eval(ctx, "inlined_ctor_err.js", script)
		require.NoError(t, err)
		want := vi.String()
		vi.Free()

		rtAOT, err := qngg.New(qngg.Config{})
		require.NoError(t, err)
		defer rtAOT.Close()

		va, binding, err := aot.EvalBaseline(ctx, rtAOT, "inlined_ctor_err.js", script, aot.BaselineConfig{
			NonStrict:          true,
			SpeculateThreshold: 8,
		})
		require.NoError(t, err)
		got := va.String()
		va.Free()
		defer func() { require.NoError(t, binding.Close()) }()

		assert.Equal(t, want, got, "throwing/mutating ctor inside inlined callee must match interpreter exactly")
		assert.Contains(t, got, "makeBox")
		assert.Contains(t, got, "explodingInit")
	})

	// 3. Object.setPrototypeOf(Foo.prototype, ...) must bump proto_epoch so
	// inherited setters and delegated init changes invalidate qjs_ctor_cache.
	t.Run("SetPrototypeOfProtoInvalidatesCtorCache", func(t *testing.T) {
		t.Parallel()

		const script = `
			var Class = {
				create: function () {
					return function () { this.initialize.apply(this, arguments); };
				}
			};

			function Item(x) { this.x = x; }
			var Sub = Class.create();
			var BaseProto = { initialize: function (v) { this.v = v; } };
			Sub.prototype = Object.create(BaseProto);

			function run() {
				let s = 0;
				for (let i = 0; i < 30; i++) {
					s += (new Item(i)).x + (new Sub(i)).v;
				}
				let setterVal = 0;
				Object.setPrototypeOf(Item.prototype, {
					set x(val) { setterVal += val * 10; },
					get x() { return 0; }
				});
				new Item(7);

				Object.setPrototypeOf(Sub.prototype, {
					initialize: function (v) { this.v = v * 100; }
				});
				const sub2 = new Sub(3);
				return s + ":" + setterVal + ":" + sub2.v;
			}
			run();
		`

		rt, err := qngg.New(qngg.Config{})
		require.NoError(t, err)
		defer rt.Close()

		v, binding, err := aot.EvalBaseline(ctx, rt, "setproto.js", script, aot.BaselineConfig{
			NonStrict:          true,
			SpeculateThreshold: 8,
		})
		require.NoError(t, err)
		assert.Equal(t, "870:70:300", v.String())
		v.Free()
		require.NoError(t, binding.Close())
	})
}

func TestSpeculateAsyncBatchPolyInlineAndCtorVerifyLiveTargets(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	const script = `
		function Vec(x, y) {
			this.x = x;
			this.y = y;
		}
		Vec.add = function (a, b) {
			return new Vec(a.x + b.x, a.y + b.y);
		};

		function ShapeA(v) { this.v = v; }
		ShapeA.prototype.score = function () { return this.v * 2; };

		function ShapeB(pad, v) { this.pad = pad; this.v = v; }
		ShapeB.prototype.score = function () { return this.v * 3; };

		function ShapeC(a, b, v) { this.a = a; this.b = b; this.v = v; }
		ShapeC.prototype.score = function () { return this.v * 5; };

		function hotStep(items, a, b) {
			const c = Vec.add(a, b);
			let sum = c.x + c.y;
			for (let i = 0; i < items.length; i++) {
				sum += items[i].score();
			}
			return sum;
		}
	`

	rt, err := qngg.New(qngg.Config{})
	require.NoError(t, err)
	defer rt.Close()

	// Threshold 32 (> syncSpeculateThresholdCutoff) exercises async batched
	// compilation + verifyLiveTargets across polymorphic arms AND inlined ctorBCs.
	v, binding, err := aot.EvalBaseline(ctx, rt, "async_poly_ctor.js", script, aot.BaselineConfig{
		NonStrict:          true,
		SpeculateThreshold: 32,
	})
	require.NoError(t, err)
	v.Free()
	defer func() { require.NoError(t, binding.Close()) }()

	eval := func(code string) *qngg.Value {
		t.Helper()

		res, err := rt.Eval(ctx, "run.js", code)
		require.NoError(t, err)

		return res
	}

	// Expected per call: (1+3) + (2+4) + 2*2 + 3*3 + 4*5 = 10 + 4 + 9 + 20 = 43.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		r := eval(`(() => {
			const items = [new ShapeA(2), new ShapeB(0, 3), new ShapeC(0, 0, 4)];
			const a = new Vec(1, 2);
			const b = new Vec(3, 4);
			let s = 0;
			for (let i = 0; i < 64; i++) {
				s += hotStep(items, a, b);
			}
			return s;
		})()`)
		assert.Equal(t, int64(64*43), r.Int64())
		r.Free()

		if st := binding.Stats(); st.SpeculatedFunctions >= 1 && st.InlinedCallSites >= 2 {
			break
		}

		time.Sleep(2 * time.Millisecond)
	}

	st := binding.Stats()
	assert.GreaterOrEqual(t, st.SpeculatedFunctions, 1, "expected async batch to install Tier 1.5 hotStep")
	assert.GreaterOrEqual(t, st.InlinedCallSites, 2, "expected both Vec.add (with ctor) and 3-way items[i].score() to inline")

	// Mutate both a polymorphic arm prototype method and Vec constructor to verify
	// aot_inlined / proto_epoch invalidation works after async installation.
	r := eval(`(() => {
		const items = [new ShapeA(2), new ShapeB(0, 3), new ShapeC(0, 0, 4)];
		const a = new Vec(1, 2);
		const b = new Vec(3, 4);
		ShapeB.prototype.score = function () { return this.v * 10; };
		const afterMethod = hotStep(items, a, b);
		const oldAdd = Vec.add;
		Vec = function (x, y) { this.x = x + 100; this.y = y + 200; };
		Vec.add = oldAdd;
		const afterCtor = hotStep(items, a, b);
		return afterMethod + ":" + afterCtor;
	})()`)
	// afterMethod: 10 + 4 + 30 + 20 = 64; afterCtor: 310 + 4 + 30 + 20 = 364.
	assert.Equal(t, "64:364", r.String())
	r.Free()
}
