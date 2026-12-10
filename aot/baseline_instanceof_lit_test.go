package aot_test

import (
	"context"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	"github.com/ironpark/qngg/internal/aotbridge"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func evalParityJSON(t *testing.T, src string) {
	t.Helper()

	ctx := context.Background()

	run := func(useAOT bool) string {
		rt, err := qngg.New(qngg.WithLeakCheck())
		require.NoError(t, err)
		defer rt.Close()

		var val *qngg.Value

		if useAOT {
			var b *aot.BaselineBinding

			val, b, err = aot.EvalBaseline(ctx, rt, src, aot.BaselineConfig{
				NonStrict: true,
			})
			require.NoError(t, err)
			defer b.Close()
		} else {
			val, err = rt.Eval(ctx, src, qngg.WithFilename("parity.js"))
			require.NoError(t, err)
		}

		defer val.Free()

		return val.String()
	}

	want := run(false)
	got := run(true)
	assert.Equal(t, want, got)
}

func TestBaselineInstanceofICParityAndEdgeCases(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		src  string
	}{
		{
			name: "basic_monomorphic_and_primitives",
			src: `
				function Pair(a, b) { this.a = a; this.b = b; }
				function Other(x) { this.x = x; }
				function check(x) { return x instanceof Pair; }
				const p = new Pair(1, 2);
				const o = new Other(3);
				let trues = 0, falses = 0;
				const prims = [1, 3.14, "hello", null, undefined, true, false, Symbol("s"), 10n];
				for (let i = 0; i < 60; i++) {
					if (check(p)) trues++; else falses++;
					if (check(o)) trues++; else falses++;
					if (check(prims[i % prims.length])) trues++; else falses++;
					// Non-borrowed temporary operands
					if (new Pair(i, i) instanceof Pair) trues++; else falses++;
					if (({ a: i }) instanceof Pair) trues++; else falses++;
				}
				JSON.stringify([trues, falses]);
			`,
		},
		{
			name: "es2023_rhs_checked_before_primitive_lhs",
			src: `
				function check(x, rhs) {
					try {
						return String(x instanceof rhs);
					} catch (e) {
						return e.name;
					}
				}
				function C() {}
				// Warm up IC first with valid constructor
				const warm = [];
				for (let i = 0; i < 30; i++) warm.push(check(new C(), C));
				// Now test non-callable / non-object RHS with primitive LHS
				const res = [
					check(1, 42),
					check("a", {}),
					check(null, null),
					check(undefined, undefined),
					check({}, 42),
					check(1, Object.create(Function.prototype)),
				];
				JSON.stringify([warm.length, res]);
			`,
		},
		{
			name: "writable_prototype_and_non_object_prototype",
			src: `
				function C() {}
				function check(x) { return x instanceof C; }
				const a = new C();
				const altProto = {};
				const b = Object.create(altProto);
				const out = [];
				// Warm up IC
				for (let i = 0; i < 30; i++) {
					if (i === 29) out.push(check(a), check(b), check(1));
					else check(a);
				}
				// Reassign writable C.prototype
				C.prototype = altProto;
				out.push(check(a), check(b), check(1));
				// Set C.prototype = null: primitive LHS -> false, object LHS -> TypeError
				C.prototype = null;
				out.push(check(1), check("str"));
				let errName = "";
				try { check(b); } catch (e) { errName = e.name; }
				out.push(errName);
				// Set C.prototype = 42 (primitive): object LHS -> TypeError, primitive -> false
				C.prototype = 42;
				out.push(check(1));
				let errName2 = "";
				try { check(b); } catch (e) { errName2 = e.name; }
				out.push(errName2);
				// Restore C.prototype = altProto -> hits fast path again
				C.prototype = altProto;
				out.push(check(a), check(b));
				JSON.stringify(out);
			`,
		},
		{
			name: "getter_prototype_and_delete_prototype_on_arrow_fn",
			src: `
				function check(x, fn) { return x instanceof fn; }
				function C() {}
				const cInst = new C();
				// Warm up IC on standard constructor
				for (let i = 0; i < 20; i++) check(cInst, C);
				// Arrow function has configurable own prototype property
				const A = () => {};
				const protoObj = {};
				const aInst = Object.create(protoObj);
				let gets = 0;
				Object.defineProperty(A, "prototype", {
					get() { gets++; return protoObj; },
					configurable: true,
				});
				const r1 = check(aInst, A);
				const r2 = check({}, A);
				const r3 = check(123, A); // primitive LHS does not access .prototype per ES2023
				// Now convert A.prototype to data property, warm up, then delete it
				Object.defineProperty(A, "prototype", {
					value: protoObj,
					writable: true,
					configurable: true,
				});
				let warmTrue = 0;
				for (let i = 0; i < 15; i++) if (check(aInst, A)) warmTrue++;
				delete A.prototype;
				const r4 = check(123, A);
				let delErr = "";
				try { check(aInst, A); } catch (e) { delErr = e.name; }
				JSON.stringify([r1, r2, r3, gets, warmTrue, r4, delErr]);
			`,
		},
		{
			name: "custom_symbol_hasInstance_own_and_inherited",
			src: `
				class Base {}
				class Sub extends Base {}
				function checkSub(x) { return x instanceof Sub; }
				function checkBase(x) { return x instanceof Base; }
				const s = new Sub();
				const b = new Base();
				const out = [];
				for (let i = 0; i < 25; i++) {
					checkSub(s);
					checkBase(s);
				}
				out.push(checkSub(s), checkBase(s), checkSub(b));
				// Override Symbol.hasInstance on Base (prototype of Sub!)
				let baseCalls = 0;
				Object.defineProperty(Base, Symbol.hasInstance, {
					value(x) { baseCalls++; return x === 777; },
					configurable: true,
				});
				out.push(checkSub(s), checkSub(777), checkBase(s), checkBase(777), baseCalls);
				// Own override on a plain function after warmup
				function F() {}
				function checkF(x) { return x instanceof F; }
				const fInst = new F();
				for (let i = 0; i < 25; i++) checkF(fInst);
				Object.defineProperty(F, Symbol.hasInstance, {
					value(x) { return x === "magic"; },
					configurable: true,
				});
				out.push(checkF(fInst), checkF("magic"));
				JSON.stringify(out);
			`,
		},
		{
			name: "writable_copied_hasInstance_on_custom_proto",
			src: `
				function F() {}
				const p = { [Symbol.hasInstance]: Function.prototype[Symbol.hasInstance] };
				Object.setPrototypeOf(F, p);
				function check(x) { return x instanceof F; }
				const inst = new F();
				const out = [];
				for (let i = 0; i < 20; i++) check(inst);
				out.push(check(inst));
				p[Symbol.hasInstance] = function(x) { return x === 42; };
				out.push(check(inst), check(42));
				JSON.stringify(out);
			`,
		},
		{
			name: "bound_arrow_proxy_nullproto_deep_chain",
			src: `
				function C() {}
				function check(x, rhs) { return x instanceof rhs; }
				const inst = new C();
				const BoundC = C.bind(null);
				const Arrow = () => {};
				// Warm up IC on C
				for (let i = 0; i < 25; i++) check(inst, C);
				// Bound function
				const out = [check(inst, BoundC), check({}, BoundC)];
				// Arrow function
				out.push(check(1, Arrow));
				let arrowErr = "";
				try { check({}, Arrow); } catch (e) { arrowErr = e.name; }
				out.push(arrowErr);
				// Direct Proxy LHS & Proxy in prototype chain
				let proxyHits = 0;
				const px = new Proxy({}, {
					getPrototypeOf() { proxyHits++; return C.prototype; }
				});
				const childOfPx = Object.create(px);
				for (let i = 0; i < 10; i++) {
					out.push(check(px, C));
					out.push(check(childOfPx, C));
				}
				out.push(proxyHits);
				// Object.create(null)
				out.push(check(Object.create(null), C));
				// Deep prototype chain (> 8 inline hops: 12 hops positive, 15 hops negative)
				let deepPos = C.prototype;
				for (let i = 0; i < 12; i++) deepPos = Object.create(deepPos);
				let deepNeg = Object.create(null);
				for (let i = 0; i < 15; i++) deepNeg = Object.create(deepNeg);
				out.push(check(deepPos, C), check(deepNeg, C));
				JSON.stringify(out);
			`,
		},
		{
			name: "polymorphic_and_megamorphic_ctors",
			src: `
				function mkCtor(extraProp) {
					function K() {}
					K[extraProp] = 1;
					return K;
				}
				const ctors = [mkCtor("a"), mkCtor("b"), mkCtor("c"), mkCtor("d"), mkCtor("e"), mkCtor("f")];
				const insts = ctors.map(C => new C());
				function check(x, C) { return x instanceof C; }
				let matches = 0, misses = 0;
				for (let round = 0; round < 10; round++) {
					for (let i = 0; i < ctors.length; i++) {
						for (let j = 0; j < ctors.length; j++) {
							if (check(insts[i], ctors[j])) matches++;
							else misses++;
						}
					}
				}
				JSON.stringify([matches, misses]);
			`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			evalParityJSON(t, tc.src)
		})
	}
}

func TestBaselineFusedObjLiteralParityAndEdgeCases(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		src  string
	}{
		{
			name: "various_sizes_and_nested_splay_tree",
			src: `
				function mk1(a) { return { a }; }
				function mk2(a, b) { return { left: a, right: b }; }
				function mk8(v) {
					return { p0: v, p1: v+1, p2: v+2, p3: v+3, p4: v+4, p5: v+5, p6: v+6, p7: v+7 };
				}
				function mk10(v) {
					return {
						p0: v, p1: v+1, p2: v+2, p3: v+3, p4: v+4,
						p5: v+5, p6: v+6, p7: v+7, p8: v+8, p9: v+9
					};
				}
				function tree(depth, tag) {
					if (depth === 0) {
						return { array: [0, 1, 2, 3], string: "leaf-" + tag };
					}
					return { left: tree(depth - 1, tag), right: tree(depth - 1, tag) };
				}
				function nestedLit(x) {
					return { outerA: { in1: x, in2: x + 1 }, outerB: { in3: x + 2 } };
				}
				let sum = 0;
				for (let i = 0; i < 40; i++) {
					const o1 = mk1(i);
					const o2 = mk2(i, i * 2);
					const o8 = mk8(i);
					const o10 = mk10(i);
					const nl = nestedLit(i);
					sum += o1.a + o2.left + o2.right + o8.p7 + o10.p9 + nl.outerA.in2 + nl.outerB.in3;
				}
				const t3 = tree(3, "ok");
				JSON.stringify([
					sum,
					Object.keys(mk8(0)),
					Object.keys(mk10(0)),
					t3.left.right.left.string,
					t3.right.right.right.array.length,
				]);
			`,
		},
		{
			name: "throwing_rhs_no_leak",
			src: `
				function boom(msg) { throw new Error(msg); }
				function makeHeap(i) { return { payload: "str-" + i, arr: [i, i + 1] }; }
				function run(i) {
					let caught = 0;
					try {
						const x = { first: makeHeap(i), second: boom("b2") };
						return x;
					} catch (e) {
						caught++;
					}
					try {
						const y = { a: makeHeap(i), b: makeHeap(i + 1), c: boom("b3"), d: 42 };
						return y;
					} catch (e) {
						caught++;
					}
					try {
						const z = { a: boom("b1"), b: makeHeap(i) };
						return z;
					} catch (e) {
						caught++;
					}
					return caught;
				}
				let total = 0;
				for (let i = 0; i < 100; i++) total += run(i);
				JSON.stringify(total);
			`,
		},
		{
			name: "duplicate_keys_proto_numeric_getset_computed_spread",
			src: `
				function mkDup(x) { return { a: x, b: x + 1, a: x + 2 }; }
				function mkProto(p, x) {
					return [
						{ __proto__: p, a: x },
						{ a: x, __proto__: p, b: x + 1 },
						{ a: x, __proto__: null },
					];
				}
				function mkNumeric(x) {
					return [
						{ 0: "z", a: x, "1": "o" },
						{ a: x, "0": "z", b: x + 1 },
					];
				}
				function mkGetSet(x) {
					return { a: x, get b() { return this.a * 10; }, c: x + 1, m() { return this.c; } };
				}
				function mkComputed(k, x) {
					return [
						{ a: x, [k]: x + 5, b: x + 6 },
						{ a: x, ["a"]: x + 99 },
					];
				}
				function mkSpread(src, x) {
					return { a: x, ...src, b: x + 2 };
				}
				function mkFnName() {
					return { myFn: function() {}, other: 1 };
				}
				const proto = { inherited: 999 };
				const out = [];
				for (let i = 0; i < 20; i++) {
					const d = mkDup(i);
					const pr = mkProto(proto, i);
					const nu = mkNumeric(i);
					const gs = mkGetSet(i);
					const co = mkComputed("dyn", i);
					const sp = mkSpread({ a: 50, mid: 60 }, i);
					const fn = mkFnName();
					if (i === 19) {
						out.push(
							d, Object.keys(d),
							pr[0].inherited, pr[0].a,
							pr[1].inherited, pr[1].a, pr[1].b,
							Object.getPrototypeOf(pr[2]) === null, pr[2].a,
							nu[0], nu[1],
							gs.a, gs.b, gs.c, gs.m(),
							co[0], co[1],
							sp, fn.myFn.name
						);
					}
				}
				JSON.stringify(out);
			`,
		},
		{
			name: "object_prototype_setter_must_not_trigger",
			src: `
				let triggered = 0;
				Object.defineProperty(Object.prototype, "trapField", {
					set() { triggered++; },
					get() { return -1; },
					configurable: true,
				});
				function mk(v) { return { trapField: v, plain: v + 1 }; }
				let sum = 0;
				for (let i = 0; i < 40; i++) {
					const o = mk(i);
					sum += o.trapField + o.plain;
				}
				delete Object.prototype.trapField;
				JSON.stringify([triggered, sum]);
			`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			evalParityJSON(t, tc.src)
		})
	}
}

func TestBaselineInstanceofAndObjLitGCChurn(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	rt, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)
	defer rt.Close()

	src := `
		function Node(v) { this.v = v; }
		function check(x) { return x instanceof Node; }
		function mk(i) { return { left: i, right: "s" + i }; }
		function step(n) {
			let count = 0;
			for (let i = 0; i < n; i++) {
				const lit = mk(i);
				const node = new Node(lit.left);
				if (check(node) && !check(lit)) count++;
			}
			return count;
		}
		globalThis.step = step;
		step(20);
	`

	val, b, err := aot.EvalBaseline(ctx, rt, src, aot.BaselineConfig{NonStrict: true})
	require.NoError(t, err)
	defer b.Close()

	assert.Equal(t, int64(20), val.Int64())
	val.Free()

	for range 5 {
		rt.GC()

		res, err := rt.Eval(ctx, `step(50)`)
		require.NoError(t, err)
		assert.Equal(t, int64(50), res.Int64())
		res.Free()
	}
}

func TestBuiltinFuncsBridge(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	t.Run("all_12_standard_builtins_valid_and_cached", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New(qngg.WithLeakCheck())
		require.NoError(t, err)
		defer rt.Close()

		host, err := aotbridge.HostFor(rt)
		require.NoError(t, err)

		bp, ok := host.(aotbridge.BuiltinFuncsProvider)
		require.True(t, ok, "host should implement BuiltinFuncsProvider")

		funcs, ok := bp.BuiltinFuncs()
		require.True(t, ok, "QJS_GetBuiltinFuncs should be exported by qjs.wasm")
		require.Len(t, funcs, aotbridge.BuiltinFuncCount)

		const objTagThreshold uint64 = 0xffffffff00000000

		seen := make(map[uint64]int, len(funcs))
		for i, v := range funcs {
			assert.GreaterOrEqual(t, v, objTagThreshold, "builtin[%d] must be a JS_TAG_OBJECT", i)

			prev, dup := seen[v]
			assert.False(t, dup, "builtin[%d] duplicates builtin[%d]", i, prev)
			seen[v] = i
		}

		// Second call returns cached identical values.
		funcs2, ok2 := bp.BuiltinFuncs()
		require.True(t, ok2)
		assert.Equal(t, funcs, funcs2)
	})

	t.Run("monkey_patched_builtin_excluded", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New(qngg.WithLeakCheck())
		require.NoError(t, err)
		defer rt.Close()

		v, err := rt.Eval(ctx, `Math.sqrt = function() { return 0; };`)
		require.NoError(t, err)
		v.Free()

		host, err := aotbridge.HostFor(rt)
		require.NoError(t, err)

		bp, ok := host.(aotbridge.BuiltinFuncsProvider)
		require.True(t, ok, "host should implement BuiltinFuncsProvider")

		funcs, ok := bp.BuiltinFuncs()
		require.True(t, ok)
		require.Len(t, funcs, aotbridge.BuiltinFuncCount)

		assert.Equal(t, uint64(0), funcs[aotbridge.BuiltinMathSqrt], "overridden Math.sqrt must report 0")

		const objTagThreshold uint64 = 0xffffffff00000000

		for i, raw := range funcs {
			if i == aotbridge.BuiltinMathSqrt {
				continue
			}

			assert.GreaterOrEqual(t, raw, objTagThreshold, "unmodified builtin[%d] must remain valid", i)
		}
	})
}
