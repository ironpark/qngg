package aot_test

import (
	"context"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBaselineShapeICEdgeCases(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		nonStrict bool
		src       string
	}{
		{
			name: "MonomorphicPolymorphicMegamorphic",
			src: `
				function readXY(o) { return o.x + o.y; }
				function writeX(o, v) { o.x = v; return o.x; }
				function run() {
					// Monomorphic shape A
					const a1 = { x: 1, y: 2 };
					const a2 = { x: 10, y: 20 };
					let sum = 0;
					for (let i = 0; i < 50; i++) {
						sum += readXY(a1) + readXY(a2);
						writeX(a1, i);
					}
					// 2-way polymorphic (shape B has reversed property order)
					const b1 = { y: 100, x: 5 };
					for (let i = 0; i < 50; i++) {
						sum += readXY(i % 2 === 0 ? a2 : b1);
						writeX(i % 2 === 0 ? a1 : b1, i + 1);
					}
					// Megamorphic (3rd and 4th shapes)
					const c1 = { z: 9, x: 3, y: 4 };
					const d1 = { w: 8, y: 7, z: 6, x: 2 };
					const objs = [a1, a2, b1, c1, d1];
					for (let i = 0; i < 50; i++) {
						const o = objs[i % objs.length];
						sum += readXY(o);
						writeX(o, i);
					}
					return [sum, a1.x, a2.x, b1.x, c1.x, d1.x];
				}
				run();
			`,
		},
		{
			name: "PrototypeMethodLookupAndMutations",
			src: `
				function Grand() {}
				Grand.prototype.tag = function(n) { return "G:" + (this.v + n); };
				Grand.prototype.k = 10;

				function Mid() {}
				Mid.prototype = Object.create(Grand.prototype);
				Mid.prototype.constructor = Mid;

				function Leaf(v) { this.v = v; }
				Leaf.prototype = Object.create(Mid.prototype);
				Leaf.prototype.constructor = Leaf;

				function callTag(o, n) { return o.tag(n); }
				function readK(o) { return o.k; }

				function run() {
					const x = new Leaf(5);
					const out = [];
					// Warm prototype IC on Grand.prototype
					for (let i = 0; i < 10; i++) out.push(callTag(x, i), readK(x));
					const snap1 = [out[out.length - 2], out[out.length - 1]];

					// 1) In-place value overwrite on Grand.prototype
					Grand.prototype.tag = function(n) { return "G2:" + (this.v + n); };
					Grand.prototype.k = 20;
					const snap2 = [callTag(x, 1), readK(x)];

					// 2) Shadow on intermediate prototype Mid.prototype (bumps proto_epoch)
					Mid.prototype.tag = function(n) { return "M:" + (this.v * n); };
					Mid.prototype.k = 30;
					const snap3 = [callTag(x, 3), readK(x)];

					// 3) Delete shadowed property on Mid.prototype (reveals Grand.prototype again)
					delete Mid.prototype.tag;
					delete Mid.prototype.k;
					const snap4 = [callTag(x, 2), readK(x)];

					// 4) Replace prototype of Mid.prototype mid-chain via Object.setPrototypeOf
					const alt = {
						tag(n) { return "ALT:" + (this.v - n); },
						k: 99,
					};
					Object.setPrototypeOf(Mid.prototype, alt);
					const snap5 = [callTag(x, 2), readK(x)];

					// 5) Convert prototype data property to getter
					Object.defineProperty(alt, "k", {
						configurable: true,
						get() { return this.v * 100; },
					});
					const snap6 = [callTag(x, 1), readK(x)];

					return [snap1, snap2, snap3, snap4, snap5, snap6];
				}
				run();
			`,
		},
		{
			name: "OwnPropertyDefinePropertyAccessorAndNonWritableStrict",
			src: `
				function getX(o) { return o.x; }
				function setX(o, v) { o.x = v; }
				function run() {
					const o = { x: 1, y: 2 };
					// Warm both get_field and put_field ICs
					for (let i = 0; i < 10; i++) {
						setX(o, getX(o) + 1);
					}
					const afterWarm = getX(o);

					// Transition to getter/setter accessor
					let backing = 100;
					let gets = 0, sets = 0;
					Object.defineProperty(o, "x", {
						configurable: true,
						get() { gets++; return backing; },
						set(v) { sets++; backing = v * 2; },
					});
					setX(o, 25);
					const afterAcc = [getX(o), gets, sets];

					// Transition back to non-writable data property
					const o2 = { x: 7, y: 8 };
					for (let i = 0; i < 5; i++) setX(o2, i);
					Object.defineProperty(o2, "x", { writable: false });
					let nonWritableErr = "none";
					try {
						setX(o2, 999);
					} catch (e) {
						nonWritableErr = e.name;
					}

					// Object.freeze after warming put_field IC
					const o3 = { x: 11, y: 12 };
					for (let i = 0; i < 5; i++) setX(o3, i + 10);
					Object.freeze(o3);
					let freezeErr = "none";
					try {
						setX(o3, 888);
					} catch (e) {
						freezeErr = e.name;
					}

					// Object.seal keeps existing writable property writable, forbids new property
					const o4 = { x: 20, y: 21 };
					for (let i = 0; i < 5; i++) setX(o4, i + 20);
					Object.seal(o4);
					setX(o4, 77);
					let sealAddErr = "none";
					try {
						o4.z = 1;
					} catch (e) {
						sealAddErr = e.name;
					}

					return [afterWarm, afterAcc, nonWritableErr, getX(o2), freezeErr, getX(o3), getX(o4), sealAddErr];
				}
				run();
			`,
		},
		{
			name:      "OwnPropertyFreezeAndNonWritableSloppy",
			nonStrict: true,
			src: `
				function setX(o, v) { o.x = v; return o.x; }
				function run() {
					const o = { x: 1, y: 2 };
					for (let i = 0; i < 5; i++) setX(o, i);
					Object.freeze(o);
					const afterFreeze = setX(o, 999);

					const o2 = { x: 5, y: 6 };
					for (let i = 0; i < 5; i++) setX(o2, i + 10);
					Object.defineProperty(o2, "x", { writable: false });
					const afterRO = setX(o2, 777);
					return [afterFreeze, afterRO];
				}
				run();
			`,
		},
		{
			name: "DeleteAndReAddShapeTransition",
			src: `
				function getB(o) { return o.b; }
				function setB(o, v) { o.b = v; }
				function run() {
					const o = { a: 1, b: 2, c: 3 };
					for (let i = 0; i < 10; i++) setB(o, getB(o) + 1);
					const v1 = getB(o);
					delete o.b;
					const v2 = getB(o);
					setB(o, 50);
					const v3 = getB(o);
					delete o.a;
					delete o.c;
					const v4 = getB(o);
					o.a = 9;
					o.c = 8;
					return [v1, v2, v3, v4, o.a, o.b, o.c];
				}
				run();
			`,
		},
		{
			name: "ProxyMixedWithPlainObjects",
			src: `
				function getVal(o) { return o.val; }
				function setVal(o, v) { o.val = v; }
				function callInc(o, d) { return o.inc(d); }
				function run() {
					const log = [];
					const target = { val: 10, inc(d) { return this.val + d; } };
					const proxy = new Proxy(target, {
						get(t, prop, recv) {
							log.push("get:" + String(prop));
							return Reflect.get(t, prop, recv);
						},
						set(t, prop, v, recv) {
							log.push("set:" + String(prop) + "=" + v);
							return Reflect.set(t, prop, v, recv);
						},
					});
					const plain = { val: 100, inc(d) { return this.val + d; } };

					// Warm on plain, then hit proxy, then alternate
					let sum = 0;
					for (let i = 0; i < 5; i++) {
						sum += getVal(plain);
						setVal(plain, plain.val + 1);
						sum += callInc(plain, 2);
					}
					sum += getVal(proxy);
					setVal(proxy, 42);
					sum += callInc(proxy, 8);
					sum += getVal(plain);
					return [sum, plain.val, target.val, log];
				}
				run();
			`,
		},
		{
			name: "ArrayProtoMethodAndLengthIC",
			src: `
				function pushAll(arr, n) {
					for (let i = 0; i < n; i++) arr.push(i);
					return arr.length;
				}
				function run() {
					const a = [];
					const len1 = pushAll(a, 20);
					const popped = a.pop();
					const origPush = Array.prototype.push;
					Array.prototype.push = function(x) { return origPush.call(this, x * 10); };
					try {
						const len2 = pushAll(a, 3);
						return [len1, popped, len2, a[a.length - 1]];
					} finally {
						Array.prototype.push = origPush;
					}
				}
				run();
			`,
		},
		{
			name: "FourWayPolymorphicAndMegamorphic",
			src: `
				function readV(o) { return o.v; }
				function callM(o, x) { return o.m(x); }
				function T1(v) { this.a = 1; this.v = v; }
				T1.prototype.m = function(x) { return this.v + x; };
				function T2(v) { this.b = 2; this.c = 3; this.v = v; }
				T2.prototype.m = function(x) { return this.v * 2 + x; };
				function T3(v) { this.d = 4; this.e = 5; this.f = 6; this.v = v; }
				T3.prototype.m = function(x) { return this.v * 3 + x; };
				function T4(v) { this.g = 7; this.v = v; }
				T4.prototype.m = function(x) { return this.v * 4 + x; };
				function T5(v) { this.h = 8; this.i = 9; this.v = v; }
				T5.prototype.m = function(x) { return this.v * 5 + x; };

				function run() {
					const four = [new T1(1), new T2(2), new T3(3), new T4(4)];
					let s4 = 0;
					for (let i = 0; i < 40; i++) {
						const o = four[i & 3];
						s4 += readV(o) + callM(o, i);
					}
					// Transition to 5-way megamorphic and verify all 5 still agree.
					const five = [...four, new T5(5)];
					let s5 = 0;
					for (let i = 0; i < 50; i++) {
						const o = five[i % 5];
						s5 += readV(o) + callM(o, i);
					}
					// Mutate T4.prototype.m after 4-way/mega warming.
					T4.prototype.m = function(x) { return this.v * 10 + x; };
					return [s4, s5, callM(four[3], 7), callM(five[4], 7)];
				}
				run();
			`,
		},
		{
			name:      "GlobalVariableICAndInvalidation",
			nonStrict: true,
			src: `
				var gVar = 10;
				let gLet = 20;
				const gConst = 30;
				globalThis.gProp = 40;

				function readGlobals() {
					return gVar + gLet + gConst + gProp + (typeof gMissing === "undefined" ? 1 : 0);
				}
				function writeGlobals(a, b, c) {
					gVar = a;
					gLet = b;
					gProp = c;
				}
				function writeConst() {
					gConst = 999;
				}
				function readTDZ() {
					return laterLet;
				}
				function writeTDZ() {
					laterLet = 1;
				}

				const out = [];
				for (let i = 0; i < 10; i++) {
					out.push(readGlobals());
					writeGlobals(10 + i, 20 + i, 40 + i);
				}

				// Writing to lexical const must still throw TypeError.
				try { writeConst(); out.push("no-throw"); } catch (e) { out.push(e.name); }

				// TDZ on lexical global_var_obj must still throw ReferenceError.
				try { readTDZ(); out.push("no-throw"); } catch (e) { out.push(e.name); }
				try { writeTDZ(); out.push("no-throw"); } catch (e) { out.push(e.name); }
				let laterLet = 77;
				out.push(readTDZ());
				writeTDZ();
				out.push(readTDZ());

				// Redefining globalThis.gProp as getter/setter must invalidate Global IC.
				let backing = 500;
				Object.defineProperty(globalThis, "gProp", {
					configurable: true,
					get() { return backing; },
					set(v) { backing = v * 3; },
				});
				writeGlobals(1, 2, 7);
				out.push(readGlobals(), backing);

				// Deleting globalThis.gProp must invalidate Global IC.
				delete globalThis.gProp;
				let delErr = "none";
				try { readGlobals(); } catch (e) { delErr = e.name; }
				out.push(delErr);

				// Non-writable globalThis property must invalidate Global PutVar IC.
				Object.defineProperty(globalThis, "gRO", { value: 5, writable: true, configurable: true });
				function setRO(v) { "use strict"; gRO = v; }
				for (let i = 0; i < 5; i++) setRO(i + 1);
				Object.defineProperty(globalThis, "gRO", { writable: false });
				try { setRO(99); out.push("no-throw"); } catch (e) { out.push(e.name); }
				out.push(gRO);

				out;
			`,
		},
		{
			name:      "DirectAOTCallsBorrowedArgsNewTargetAndSloppyThis",
			nonStrict: true,
			src: `
				function leaf0() { return 42; }
				function leaf1(a) { return a + 1; }
				function leaf2(a, b) { return a * 10 + b; }
				function leaf3(a, b, c) { return a + b + c; }
				function leaf5(a, b, c, d, e) { return a + b + c + d + e; }
				function mutArg(a, b) { a = a + 100; b = { n: a }; return b.n; }
				function getNT() { return typeof new.target; }

				function Ctor(x) {
					const own = new.target === Ctor;
					// Normal AOT->AOT call from inside constructor MUST clear new.target
					// and restore it upon return.
					const inner = getNT();
					const after = new.target === Ctor;
					this.res = [own, inner, after, x];
				}

				function Box(v) { this.v = v; }
				Box.prototype.add2 = function(a, b) { return this.v + a + b; };
				Box.prototype.selfDelete = function() {
					delete Box.prototype.selfDelete;
					return this.v + 99;
				};

				// Duplicate borrowed arg and arg mutated in subsequent arg expression.
				function dupAndMut(x) {
					const o = { k: x };
					const r1 = leaf2(x, x);
					const r2 = leaf2(x, (x = x + 5));
					const r3 = leaf3(o.k, o.k, x);
					return [r1, r2, r3, x];
				}

				// Exact Error.stack across AOT->AOT direct calls.
				function innerThrow() { throw new Error("deep-boom"); }
				function midCall() { return innerThrow(); }
				function outerCall() { return midCall(); }

				// Sloppy primitive receiver identity between getter and method body.
				let seenGetterThis = null;
				Object.defineProperty(Number.prototype, "__directCallId", {
					configurable: true,
					get() {
						seenGetterThis = this;
						return function(a) { return [this === seenGetterThis, typeof this, Number(this) + a]; };
					},
				});
				function callSloppyPrim(a) { return this.__directCallId(a); }

				const b = new Box(10);
				let sum = 0;
				for (let i = 0; i < 20; i++) {
					sum += leaf0() + leaf1(i) + leaf2(i, i + 1) + leaf3(i, 2, 3) + leaf5(1, 2, 3, 4, i);
					sum += b.add2(i, i + 2) + mutArg(i, null);
				}

				const c = new Ctor(7);
				const delRes = b.selfDelete();
				const primRes = callSloppyPrim.call(5, 3);
				delete Number.prototype.__directCallId;

				let stackHasAll = false;
				try {
					outerCall();
				} catch (e) {
					const st = String(e.stack);
					stackHasAll = st.indexOf("innerThrow") >= 0 &&
						st.indexOf("midCall") >= 0 &&
						st.indexOf("outerCall") >= 0;
				}

				// Deep direct AOT->AOT recursion must throw catchable RangeError.
				function recurse(n) { return recurse(n + 1) + 1; }
				let recErr = "none";
				try { recurse(0); } catch (e) { recErr = e.name; }

				// Calling a class constructor without new via direct call must throw TypeError.
				class Cls { constructor(x) { this.x = x; } }
				let clsErr = "none";
				try { Cls(1); } catch (e) { clsErr = e.name; }

				// Mapped arguments and rest params via direct AOT->AOT calls.
				function mappedArgs(a) { arguments[0] = 99; return a + arguments.length; }
				function restFn(a, ...rest) { return a + rest.length + (rest[0] || 0) + (rest[1] || 0); }
				const argRes = [mappedArgs(1, 2), restFn(10, 20, 30), restFn(5)];

				[sum, c.res, delRes, dupAndMut(3), primRes, stackHasAll, recErr, clsErr, argRes];
			`,
		},
		{
			name:      "UnboxedLocalsNumericCornerCasesAndBigInt",
			nonStrict: true,
			src: `
				function negZeroAndOverflow(n) {
					var z = 0;
					var nz = -z;
					var m = (-1) * z;
					var big = 2147483647;
					big++;
					var min = -2147483648;
					var negMin = -min;
					var inf = 1 / nz;
					var huge = 1e30;
					var hugeBit = huge | 0;
					var nanVal = 0 / 0;
					var nanBit = nanVal | 0;
					var nanBool = nanVal ? 1 : 0;
					var sum = 0;
					for (var i = 0; i < n; i++) {
						sum += i * 0.5;
					}
					return [
						Object.is(nz, -0),
						Object.is(m, -0),
						big,
						negMin,
						inf === -Infinity,
						hugeBit,
						nanBit,
						nanBool,
						sum,
					];
				}

				function condInitAndTryCatch(flag, failAt) {
					var maybe;
					if (flag) maybe = 7;
					var acc = 10;
					var mask = 0xff;
					var caught = "none";
					try {
						for (var i = 0; i < 4; i++) {
							acc = acc + (i * 2) + (mask & i);
							if (i === failAt) throw new Error("at:" + i);
						}
					} catch (e) {
						caught = e.message + ":" + acc + ":" + mask;
					}
					return [maybe, acc, mask, caught];
				}

				function bigIntOps(a, b) {
					const r1 = String(a + b);
					const r2 = String(a - b);
					const r3 = String(a * b);
					const r4 = String(a & b);
					const r5 = String(~a);
					let mixErr = "none";
					try { a - 1; } catch (e) { mixErr = e.name; }
					let shrErr = "none";
					try { a >>> b; } catch (e) { shrErr = e.name; }
					let plusErr = "none";
					try { +a; } catch (e) { plusErr = e.name; }
					return [r1, r2, r3, r4, r5, mixErr, shrErr, plusErr];
				}

				[
					negZeroAndOverflow(10),
					condInitAndTryCatch(false, 2),
					condInitAndTryCatch(true, 99),
					bigIntOps(10n, 3n),
				];
			`,
		},
		{
			name:      "BorrowedOperandsArithCmpBranchArrayKeyAndCalls",
			nonStrict: true,
			src: `
				function sum5(a, b, c, d, e) { return a + b + c + d + e; }

				function walkAndCompare(head, fn) {
					var cur = head;
					var total = 0;
					var same = 0;
					while (cur !== null) {
						if (cur) {
							total += cur.v;
							if (cur === head) same++;
							if (!cur) total -= 1000;
						}
						cur = cur.next;
					}
					// Borrowed callee + 5 borrowed args.
					var a = 1, b = 2, c = 3, d = 4, e = 5;
					var callRes = fn(a, b, c, d, e);
					return [total, same, callRes];
				}

				function slowPathsAndAliases(s, obj, arr) {
					// Same local borrowed for both LHS and RHS (string concat + strict eq).
					var doubled = s + s;
					var selfEq = (s === s);
					// Object with valueOf and throwing valueOf.
					var valAdd = obj + 5;
					var valCmp = obj < 20;
					var valNot = ~obj;
					var valInc = +obj;
					// Mid-expression mutation must abort borrowing.
					var x = 10;
					var mutAdd = x + (x = 30);
					var k = 0;
					var mutArr = arr[k] + (k = 2) + arr[k];
					// Borrowed arg mutated inside subsequent arg.
					var p = 2;
					var mutCall = sum5(p, p, (p = 7), p, 1);
					// Post-inc/dec on borrowed arg.
					function postOps(idx, n) {
						var out = 0;
						while (--n >= 0) {
							out += arr[idx++];
						}
						return [out, idx, n];
					}
					return [
						doubled, selfEq, valAdd, valCmp, valNot, valInc,
						mutAdd, x, mutArr, k, mutCall, p, postOps(0, 3),
					];
				}

				function throwingBorrowed(bad) {
					const errs = [];
					try { var r = bad + 1; errs.push(r); } catch (e) { errs.push(e.message); }
					try { var r = bad < 1; errs.push(r); } catch (e) { errs.push(e.message); }
					try { var r = bad & 1; errs.push(r); } catch (e) { errs.push(e.message); }
					try { var r = +bad; errs.push(r); } catch (e) { errs.push(e.message); }
					return errs;
				}

				const n3 = { v: 30, next: null };
				const n2 = { v: 20, next: n3 };
				const n1 = { v: 10, next: n2 };
				const vo = { valueOf() { return 12; } };
				const bad = { valueOf() { throw new Error("vo-boom"); } };

				[
					walkAndCompare(n1, sum5),
					slowPathsAndAliases("ab", vo, [100, 200, 300]),
					throwingBorrowed(bad),
				];
			`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			evalBaselineParity(t, tc.name+".js", tc.src, tc.nonStrict)
		})
	}
}

func TestBaselineShapeChurnABAAndGCStress(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	rt, err := qngg.New(qngg.Config{})
	require.NoError(t, err)
	defer rt.Close()

	v, b, err := aot.EvalBaseline(ctx, rt, "shape_churn.js", `
		function readTarget(o) { return o.target; }
		function writeTarget(o, v) { o.target = v; }

		function runRound(round) {
			let sum = 0;
			// Create many distinct ephemeral shapes so freed JSShape addresses are
			// recycled across GC cycles (ABA stress test for monotonic shape_id).
			for (let i = 0; i < 400; i++) {
				const o = {};
				o["k" + ((round * 400 + i) & 255)] = i;
				o["m" + (i & 31)] = "v-" + i;
				o.target = i;
				writeTarget(o, i + 1);
				sum += readTarget(o);
			}
			// Also hammer a stable monomorphic pair whose properties hold strings.
			const s1 = { target: "a", pad: 1 };
			const s2 = { pad: 2, target: "b" };
			for (let i = 0; i < 200; i++) {
				writeTarget(s1, "s1-" + round + "-" + i);
				writeTarget(s2, "s2-" + round + "-" + i);
				sum += readTarget(s1).length + readTarget(s2).length;
			}
			return sum;
		}
	`, aot.BaselineConfig{})
	require.NoError(t, err)
	v.Free()
	defer b.Close()
	assert.Positive(t, b.Stats().ICSites, "expected Phase 3 JSShape IC sites to be active")

	runRound, err := rt.Get("runRound")
	require.NoError(t, err)
	defer runRound.Free()

	// Warm up and collect.
	for i := range 3 {
		r, err := runRound.Call(ctx, nil, i)
		require.NoError(t, err)
		assert.Positive(t, r.Int64())
		r.Free()
		rt.GC()
	}

	before := rt.MemoryUsage()

	for i := range 20 {
		r, err := runRound.Call(ctx, nil, 100+i)
		require.NoError(t, err)
		assert.Positive(t, r.Int64())
		r.Free()

		if i%4 == 0 {
			rt.GC()
		}
	}

	rt.GC()
	after := rt.MemoryUsage()

	assert.LessOrEqual(t, after.ObjectCount-before.ObjectCount, int64(32),
		"object refcount leak under shape churn: before=%d after=%d", before.ObjectCount, after.ObjectCount)
	assert.LessOrEqual(t, after.StringCount-before.StringCount, int64(32),
		"string refcount leak under shape churn: before=%d after=%d", before.StringCount, after.StringCount)
}
