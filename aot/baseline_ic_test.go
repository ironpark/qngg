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
