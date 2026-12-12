package aot_test

import (
	"context"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func evalInterpString(t *testing.T, script string) string {
	t.Helper()

	ctx := context.Background()

	rt, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)
	defer func() { require.NoError(t, rt.Close()) }()

	evalFn, err := rt.Get("eval")
	require.NoError(t, err)
	defer evalFn.Free()

	v, err := evalFn.Call(ctx, nil, script)
	require.NoError(t, err)
	defer v.Free()

	return v.String()
}

func evalAOTSpecString(t *testing.T, filename, script string) (string, aot.BaselineStats) {
	t.Helper()

	return evalSpecString(t, filename, script, 4, false)
}

// Check parity on the selected compiler too, but measure Tier 1.5's
// inlining decisions only on the legacy compiler.
func evalLegacySpecString(t *testing.T, filename, script string) (string, aot.BaselineStats) {
	t.Helper()

	got, stats := evalSpecString(t, filename, script, 4, true)
	current, _ := evalAOTSpecString(t, filename, script)
	assert.Equal(t, got, current)

	return got, stats
}

func evalSpecString(t *testing.T, filename, script string, threshold uint32, legacy bool) (string, aot.BaselineStats) {
	t.Helper()

	ctx := context.Background()

	rt, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)
	defer func() { require.NoError(t, rt.Close()) }()

	v, binding, err := aot.EvalBaseline(ctx, rt, script, aot.BaselineConfig{
		LegacyBaseline:     legacy,
		Filename:           filename,
		NonStrict:          true,
		SpeculateThreshold: threshold,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, binding.Close()) }()

	res := v.String()
	v.Free()

	return res, binding.Stats()
}

func TestSpeculateMathIntrinsicsDifferential(t *testing.T) {
	const script = `
	var globalSqrt = Math.sqrt;
	function viaGlobalAlias(x) {
		return globalSqrt(x);
	}
	(function() {
		function fmt(v) {
			if (typeof v === 'number') {
				if (Number.isNaN(v)) return 'NaN';
				if (Object.is(v, -0)) return '-0';
				return String(v);
			}
			return String(v);
		}

		function unaryAll(x) {
			return fmt(Math.sqrt(x)) + ',' +
				fmt(Math.abs(x)) + ',' +
				fmt(Math.floor(x)) + ',' +
				fmt(Math.ceil(x)) + ',' +
				fmt(Math.trunc(x));
		}

		function binaryAll(a, b) {
			return fmt(Math.min(a, b)) + ',' +
				fmt(Math.max(a, b)) + ',' +
				fmt(Math.imul(a, b));
		}

		function impureExpr(x, y) {
			return fmt(Math.sqrt(x * x + y * y)) + ',' + fmt(Math.floor(x * 2.5));
		}

		function viaAlias(x) {
			return fmt(viaGlobalAlias(x));
		}

		// Warm up all functions past SpeculateThreshold=4 with numeric values.
		for (let i = 0; i < 16; i++) {
			unaryAll(i + 0.5);
			binaryAll(i - 5, i + 3);
			impureExpr(3, 4);
			viaAlias(9);
		}

		const out = [];
		const edgeVals = [
			0, -0, 1, -1, 9, -9, 0.5, -0.5, 1.9, -1.9,
			2147483647, -2147483648, 2147483648, -2147483649,
			1e20, -1e20, Infinity, -Infinity, NaN
		];
		for (let i = 0; i < edgeVals.length; i++) {
			out.push(unaryAll(edgeVals[i]));
		}

		const pairs = [
			[0, -0], [-0, 0], [-0, -0], [0, 0],
			[NaN, 1], [1, NaN], [NaN, NaN],
			[Infinity, -Infinity], [-Infinity, Infinity],
			[3, 5], [-10, 7], [1.5, 1.25], [-2.5, -2.25],
			[0x7fffffff, 0x7fffffff], [-0x80000000, -1],
			[0xffffffff, 5], [3.9, -4.9], [1e20, 3]
		];
		for (let i = 0; i < pairs.length; i++) {
			out.push(binaryAll(pairs[i][0], pairs[i][1]));
		}

		out.push(impureExpr(3, 4));
		out.push(impureExpr(-0, 0));
		out.push(viaAlias(16));
		out.push(viaAlias(-0));

		// Non-numeric object with valueOf side effect must execute exactly once.
		let calls = 0;
		const obj = { valueOf() { calls++; return 9; } };
		out.push('vo1=' + unaryAll(obj) + ':c=' + calls);
		calls = 0;
		out.push('vo2=' + binaryAll(obj, 4) + ':c=' + calls);
		calls = 0;
		out.push('vo3=' + binaryAll(4, obj) + ':c=' + calls);

		// Monkey-patching Math.sqrt and Math.floor after Tier 1.5 upgrade must take effect.
		const origSqrt = Math.sqrt;
		const origFloor = Math.floor;
		Math.sqrt = function(x) { return x * 100; };
		Math.floor = function(x) { return -777; };
		out.push('patched=' + unaryAll(4) + '|' + impureExpr(3, 4));
		Math.sqrt = origSqrt;
		Math.floor = origFloor;
		out.push('restored=' + unaryAll(4));

		return out.join(';');
	})()
	`

	want := evalInterpString(t, script)
	got, st := evalAOTSpecString(t, "math_intrinsics.js", script)
	assert.Equal(t, want, got)
	assert.Positive(t, st.SpeculatedFunctions, "expected Math intrinsic callers to upgrade to Tier 1.5")
}

func TestSpeculateArrayPushPopIntrinsics(t *testing.T) {
	const script = `
	(function() {
		function doPush(a, v) {
			return a.push(v);
		}
		function doPop(a) {
			return a.pop();
		}
		function doPushStrict(a, v) {
			"use strict";
			return a.push(v);
		}
		function doPopStrict(a) {
			"use strict";
			return a.pop();
		}

		// Warm up across capacity growth boundaries with both ints and refcounted values.
		const warm = [];
		for (let i = 0; i < 64; i++) {
			doPush(warm, i);
			doPushStrict(warm, "str-" + i);
		}
		for (let i = 0; i < 128; i++) {
			doPop(warm);
			doPopStrict(warm);
		}

		const out = [];

		// 1. Dense growth + drain + empty pop + refcounted objects/strings.
		const a = [];
		for (let i = 0; i < 40; i++) {
			doPush(a, { id: i, s: "v" + i });
		}
		out.push("len=" + a.length);
		let sum = 0;
		for (let i = 0; i < 40; i++) {
			const it = doPop(a);
			sum += it.id;
		}
		out.push("sum=" + sum + ",empty=" + String(doPop(a)) + ",len0=" + a.length);

		// 2. Self-push (rc cycle broken immediately by pop).
		const selfArr = [1, 2];
		doPush(selfArr, selfArr);
		const poppedSelf = doPop(selfArr);
		out.push("self=" + (poppedSelf === selfArr) + ",len=" + selfArr.length);

		// 3. Extended-length array with holes: a = [1]; a.length = 7; a.pop() -> undefined, length 6!
		const holey = [1];
		holey.length = 7;
		const hp = doPop(holey);
		out.push("holePop=" + String(hp) + ",holeLen=" + holey.length);
		const hpush = doPush(holey, 99);
		out.push("holePush=" + hpush + ",at6=" + holey[6] + ",at0=" + holey[0]);

		// 4. Frozen array: push & pop must throw TypeError in both strict and sloppy modes.
		const frozen = Object.freeze([10, 20]);
		for (const fn of [
			() => doPush(frozen, 30),
			() => doPushStrict(frozen, 30),
			() => doPop(frozen),
			() => doPopStrict(frozen),
		]) {
			try {
				fn();
				out.push("noerr");
			} catch (e) {
				out.push(e.name);
			}
		}

		// 5. Non-writable length on empty & non-empty arrays (extensible == true!).
		const roEmpty = [];
		Object.defineProperty(roEmpty, "length", { writable: false });
		const roNonEmpty = [1, 2];
		Object.defineProperty(roNonEmpty, "length", { writable: false });
		for (const fn of [
			() => doPush(roEmpty, 1),
			() => doPop(roEmpty),
			() => doPush(roNonEmpty, 3),
			() => doPop(roNonEmpty),
		]) {
			try {
				fn();
				out.push("noerr");
			} catch (e) {
				out.push(e.name);
			}
		}

		// 6. preventExtensions: push throws TypeError, pop succeeds!
		const noExt = Object.preventExtensions([5, 6]);
		try {
			doPush(noExt, 7);
			out.push("noExtPush=ok");
		} catch (e) {
			out.push("noExtPush=" + e.name);
		}
		out.push("noExtPop=" + doPop(noExt) + ",len=" + noExt.length);

		// 7. Prototype getter on Array.prototype[0] (clears std_array_prototype).
		const sparse = new Array(1);
		Object.defineProperty(Array.prototype, 0, {
			configurable: true,
			get() { return 4242; },
		});
		out.push("protoGetter=" + doPop(sparse));
		delete Array.prototype[0];

		// 8. Monkey-patched Array.prototype.push / pop after Tier 1.5 upgrade.
		const origPush = Array.prototype.push;
		const origPop = Array.prototype.pop;
		Array.prototype.push = function(x) { return x + 1000; };
		Array.prototype.pop = function() { return "patched-pop"; };
		out.push("mp=" + doPush([1], 7) + "," + doPop([1]));
		Array.prototype.push = origPush;
		Array.prototype.pop = origPop;

		return out.join("|");
	})()
	`

	want := evalInterpString(t, script)
	got, st := evalAOTSpecString(t, "array_push_pop.js", script)
	assert.Equal(t, want, got)
	assert.Positive(t, st.SpeculatedFunctions, "expected Array push/pop callers to upgrade to Tier 1.5 (or O2)")
}

func TestSpeculateFunctionPrototypeCall(t *testing.T) {
	const script = `
	(function() {
		function Base(a, b) {
			this.a = a;
			this.b = b;
		}
		function Sub(a, b, c) {
			Base.call(this, a, b);
			this.c = c;
		}
		function Sum5(a, b, c, d, e) {
			return (this ? this.base : 0) + a + b + c + d + e;
		}
		function callSum5(ctx, a, b, c, d, e) {
			return Sum5.call(ctx, a, b, c, d, e);
		}
		function strictThis() {
			"use strict";
			return typeof this;
		}
		function sloppyThis() {
			return this === globalThis;
		}
		function callNoArg(fn) {
			return fn.call();
		}
		function mayThrow(flag) {
			if (flag) throw new Error("boom-" + this.tag);
			return this.tag;
		}
		function callMayThrow(ctx, flag) {
			try {
				return mayThrow.call(ctx, flag);
			} catch (e) {
				return "caught:" + e.message;
			}
		}

		// Warm up past SpeculateThreshold=4.
		let acc = 0;
		for (let i = 0; i < 20; i++) {
			const s = new Sub(i, i + 1, i + 2);
			acc += s.a + s.b + s.c;
			acc += callSum5({ base: 10 }, 1, 2, 3, 4, 5);
			callNoArg(strictThis);
			callNoArg(sloppyThis);
			callMayThrow({ tag: "ok" }, false);
		}

		const out = [];
		out.push("acc=" + acc);
		out.push("noArgStrict=" + callNoArg(strictThis));
		out.push("noArgSloppy=" + callNoArg(sloppyThis));
		out.push("throw=" + callMayThrow({ tag: "x" }, true));

		// Non-callable receiver must throw TypeError.
		function callAny(target, x) {
			return target.call(x);
		}
		for (let i = 0; i < 10; i++) {
			callAny(strictThis, 1);
		}
		try {
			callAny({ call: Function.prototype.call }, 1);
			out.push("nonCallable=noerr");
		} catch (e) {
			out.push("nonCallable=" + e.name);
		}

		// Monkey-patched Function.prototype.call after Tier 1.5 upgrade.
		const origCall = Function.prototype.call;
		Function.prototype.call = function() { return "patched-call"; };
		out.push("patched=" + callSum5({ base: 1 }, 1, 2, 3, 4, 5));
		Function.prototype.call = origCall;
		out.push("restored=" + callSum5({ base: 1 }, 1, 2, 3, 4, 5));

		return out.join("|");
	})()
	`

	want := evalInterpString(t, script)
	got, st := evalAOTSpecString(t, "func_call.js", script)
	assert.Equal(t, want, got)
	assert.Positive(t, st.SpeculatedFunctions, "expected Function.prototype.call callers to be specialized")
}

func TestSpeculateInlinedInstanceof(t *testing.T) {
	const script = `
	function Pair(car, cdr) {
		this.car = car;
		this.cdr = cdr;
	}
	function SubPair(car, cdr) {
		Pair.call(this, car, cdr);
	}
	SubPair.prototype = Object.create(Pair.prototype);

	function isPair(o) {
		return o instanceof Pair;
	}
	function countPairs(arr) {
		let n = 0;
		for (let i = 0; i < arr.length; i++) {
			if (isPair(arr[i])) n++;
		}
		return n;
	}

	(function() {
		const p = new Pair(1, 2);
		const sp = new SubPair(3, 4);
		const other = { car: 1, cdr: 2 };
		const items = [p, sp, other, null, undefined, 42, "hello", true];

		let total = 0;
		for (let i = 0; i < 20; i++) {
			total += countPairs(items);
		}

		const out = ["total=" + total];

		// Proxy with getPrototypeOf trap must trigger trap (via abort -> Tier 1).
		let trapCount = 0;
		const px = new Proxy({}, {
			getPrototypeOf() {
				trapCount++;
				return Pair.prototype;
			}
		});
		out.push("proxy=" + countPairs([px]) + ",traps=" + trapCount);

		// Mutating Pair.prototype to a new object must immediately reflect.
		const origProto = Pair.prototype;
		Pair.prototype = {};
		out.push("reproto=" + countPairs([p, sp]));

		// Mutating Pair.prototype to a primitive must throw TypeError (ES2023).
		Pair.prototype = 123;
		try {
			countPairs([null]);
			out.push("primProto=noerr");
		} catch (e) {
			out.push("primProto=" + e.name);
		}
		Pair.prototype = origProto;

		// Custom Symbol.hasInstance override on Pair must take effect.
		Object.defineProperty(Pair, Symbol.hasInstance, {
			configurable: true,
			value(x) { return x === 999; },
		});
		out.push("hasInst=" + countPairs([p, 999]));
		delete Pair[Symbol.hasInstance];

		return out.join("|");
	})()
	`

	want := evalInterpString(t, script)
	got, st := evalLegacySpecString(t, "inline_instanceof.js", script)
	assert.Equal(t, want, got)
	assert.Positive(t, st.InlinedCallSites, "expected isPair (OpInstanceof) to be inlined into countPairs")
}

func TestSpeculateInlinedIntrinsicsPatterns(t *testing.T) {
	const script = `
	(function() {
		// DeltaBlue pattern: OrderedCollection.add & removeFirst.
		function OrderedCollection() {
			this.elms = [];
		}
		OrderedCollection.prototype.add = function(elm) {
			this.elms.push(elm);
		};
		OrderedCollection.prototype.removeFirst = function() {
			return this.elms.pop();
		};
		OrderedCollection.prototype.size = function() {
			return this.elms.length;
		};

		// RayTrace pattern: Vector.magnitude & normalize (depth-2 nested + Math.sqrt).
		function Vector(x, y, z) {
			this.x = x;
			this.y = y;
			this.z = z;
		}
		Vector.prototype.magnitude = function() {
			return Math.sqrt(this.x * this.x + this.y * this.y + this.z * this.z);
		};
		Vector.prototype.normalize = function() {
			const m = this.magnitude();
			return new Vector(this.x / m, this.y / m, this.z / m);
		};

		// RayTrace pattern: Color.brightness (3 Math.floor calls in one inlined method).
		function Color(r, g, b) {
			this.red = r;
			this.green = g;
			this.blue = b;
		}
		Color.prototype.brightness = function() {
			const r = Math.floor(this.red * 255);
			const g = Math.floor(this.green * 255);
			const b = Math.floor(this.blue * 255);
			return (r * 77 + g * 150 + b * 29) >> 8;
		};
		Color.prototype.mixMetrics = function(other) {
			return Math.min(this.red, other.red) +
				Math.max(this.green, other.green) +
				Math.abs(this.blue - other.blue) +
				Math.ceil(this.red * 3.1) +
				Math.trunc(-this.blue * 5.9) +
				Math.imul(7, 11);
		};

		function runOC(n) {
			const oc = new OrderedCollection();
			let sum = 0;
			for (let i = 0; i < n; i++) {
				oc.add({ v: i, s: "x" + i });
				if (oc.size() > 3) {
					sum += oc.removeFirst().v;
				}
			}
			while (oc.size() > 0) {
				sum += oc.removeFirst().v;
			}
			return sum;
		}

		function runRay(n) {
			const v = new Vector(3, 4, 12);
			const c = new Color(0.5, 0.25, 0.75);
			const c2 = new Color(0.2, 0.8, 0.1);
			let acc = 0;
			for (let i = 0; i < n; i++) {
				const u = v.normalize();
				acc += u.x + u.y + u.z + c.brightness() + c.mixMetrics(c2);
			}
			return Math.round(acc * 1000);
		}

		let ocRes = 0;
		let rayRes = 0;
		for (let i = 0; i < 20; i++) {
			ocRes = runOC(20);
			rayRes = runRay(10);
		}

		// Verify extended-length hole bailout still works inside inlined OrderedCollection.removeFirst.
		const holeOC = new OrderedCollection();
		holeOC.elms = [1];
		holeOC.elms.length = 5;
		const holeVal = (function(o) { return o.removeFirst(); })(holeOC);

		return ocRes + "|" + rayRes + "|" + String(holeVal) + "|" + holeOC.elms.length;
	})()
	`

	want := evalInterpString(t, script)
	got, st := evalAOTSpecString(t, "inlined_intrinsics.js", script)
	assert.Equal(t, want, got)
	assert.GreaterOrEqual(t, st.InlinedCallSites, 4,
		"expected OrderedCollection.{add,removeFirst}, Vector.normalize/magnitude, and Color.brightness to inline")
}

func TestSpeculateColdICUncommonTrap(t *testing.T) {
	const script = `
	(function() {
		function Binary(d, v1, v2) {
			this.d = d;
			this.v1 = v1;
			this.v2 = v2;
		}
		Binary.prototype.output = function() {
			return this.d === 1 ? this.v2 : this.v1;
		};

		function readOut(b) {
			return b.output();
		}

		// Warm up ONLY the d === 1 branch so this.v1 IC remains cold (ShapeID == 0).
		const warm = new Binary(1, { label: "cold-v1" }, { label: "warm-v2" });
		let warmHits = 0;
		for (let i = 0; i < 25; i++) {
			if (readOut(warm).label === "warm-v2") warmHits++;
		}

		// Now take the cold branch (d === 2): must abort cleanly to Tier 1 and return v1!
		const cold = new Binary(2, { label: "cold-v1-ok" }, { label: "unused-v2" });
		const coldRes = readOut(cold).label;
		const warmAfter = readOut(warm).label;

		return warmHits + "|" + coldRes + "|" + warmAfter;
	})()
	`

	want := evalInterpString(t, script)
	got, st := evalAOTSpecString(t, "cold_ic_trap.js", script)
	assert.Equal(t, want, got)
	assert.Positive(t, st.InlinedCallSites, "expected Binary.output with cold branch IC to be inlined")
}
