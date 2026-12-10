package aot_test

import (
	"context"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBaselinePrimitiveStringLengthParity(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		src  string
	}{
		{
			name: "8bit_16bit_slice_rope_borrowed_and_temp",
			src: `
				function getLen(s) { return s.length; }
				const ascii = "hello world";
				const empty = "";
				const utf16 = "héllo 🌍🚀";
				const sliced = "abcdefghijklmno".slice(3, 11);
				let rope = "ab";
				for (let i = 0; i < 40; i++) {
					rope = rope + "cd";
				}
				let wideRope = "가나";
				for (let i = 0; i < 25; i++) {
					wideRope = wideRope + "다😀";
				}
				let sum = 0;
				for (let i = 0; i < 50; i++) {
					sum += getLen(ascii) + getLen(empty) + getLen(utf16) +
						getLen(sliced) + getLen(rope) + getLen(wideRope);
					// Non-borrowed temporary strings and ropes
					sum += ("tmp" + i).length + (rope + "z").length;
				}
				JSON.stringify([
					getLen(empty),
					getLen(ascii),
					getLen(utf16),
					getLen(sliced),
					getLen(rope),
					getLen(wideRope),
					sum,
				]);
			`,
		},
		{
			name: "wrapper_proxy_array_polymorphic_and_nullish",
			src: `
				function getLen(x) { return x.length; }
				const wrapped = new String("abcdef");
				let proxyHits = 0;
				const proxiedStr = new Proxy(new String("xyz"), {
					get(target, prop, receiver) {
						if (prop === "length") {
							proxyHits++;
							return target.length;
						}
						return Reflect.get(target, prop, receiver);
					}
				});
				const proxiedObj = new Proxy({ length: 3 }, {
					get(target, prop, receiver) {
						if (prop === "length") return 999;
						return Reflect.get(target, prop, receiver);
					}
				});
				const arr = [1, 2, 3, 4];
				const custom = { length: 77 };
				const out = [];
				for (let i = 0; i < 40; i++) {
					const r = [
						getLen("prim"),
						getLen(wrapped),
						getLen(proxiedStr),
						getLen(proxiedObj),
						getLen(arr),
						getLen(custom),
					];
					if (i === 39) out.push(r, proxyHits);
				}
				for (const bad of [null, undefined]) {
					try {
						getLen(bad);
						out.push("no-throw");
					} catch (e) {
						out.push(e.name);
					}
				}
				JSON.stringify(out);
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

func TestBaselineTypeofPeepholeParity(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		src  string
	}{
		{
			name: "all_types_fused_strict_loose_and_negated",
			src: `
				function checkAll(x) {
					return [
						typeof x === "undefined",
						typeof x !== "undefined",
						typeof x == "undefined",
						typeof x != "undefined",
						typeof x === "boolean",
						typeof x !== "boolean",
						typeof x === "number",
						typeof x !== "number",
						typeof x === "string",
						typeof x !== "string",
						typeof x === "object",
						typeof x !== "object",
						typeof x === "function",
						typeof x !== "function",
						typeof x === "symbol",
						typeof x !== "symbol",
						typeof x === "bigint",
						typeof x !== "bigint",
						// Standalone typeof and reversed literal comparison
						typeof x,
						"number" === typeof x,
						"object" !== typeof x,
					];
				}
				let rope = "a";
				for (let i = 0; i < 30; i++) rope += "bc";
				function jsFn() {}
				const arrow = () => 1;
				const bound = jsFn.bind(null);
				const callableProxy = new Proxy(jsFn, {});
				const objProxy = new Proxy({}, {});
				const vals = [
					undefined,
					null,
					true,
					false,
					0,
					-0,
					42,
					3.14,
					NaN,
					Infinity,
					"",
					"hello",
					rope,
					{},
					[1, 2],
					new Date(0),
					/abc/,
					new String("w"),
					jsFn,
					arrow,
					Math.sin,
					bound,
					callableProxy,
					objProxy,
					Symbol("sym"),
					10n,
					1n << 100n,
				];
				let last;
				for (let iter = 0; iter < 25; iter++) {
					last = vals.map(checkAll);
				}
				JSON.stringify(last);
			`,
		},
		{
			name: "fused_typeof_branches_and_unboxed_numbers",
			src: `
				function classify(x) {
					if (typeof x === "number") return 1;
					if (typeof x === "string") return 2;
					if (typeof x === "boolean") return 3;
					if (typeof x === "undefined") return 4;
					if (typeof x === "function") return 5;
					if (typeof x === "object") return 6;
					if (typeof x === "symbol") return 7;
					if (typeof x === "bigint") return 8;
					return 0;
				}
				function numericLoop(n) {
					let acc = 0;
					for (let i = 0; i < n; i++) {
						if (typeof i === "number") acc++;
						if (typeof i !== "string") acc++;
						if (typeof (i + 0.5) === "number") acc++;
						if (typeof (i + 0.5) === "object") acc += 100;
					}
					return acc;
				}
				const mix = [1, 1.5, "s", false, undefined, () => {}, null, {}, [], Symbol(), 5n, Math.abs];
				let sum = 0;
				for (let i = 0; i < 40; i++) {
					for (let j = 0; j < mix.length; j++) {
						sum += classify(mix[j]);
					}
				}
				JSON.stringify([sum, numericLoop(100)]);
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

func TestBaselineStringEqFastPathParity(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		src  string
	}{
		{
			name: "same_ptr_diff_len_atoms_contents_ropes_and_symbol_descriptions",
			src: `
				function eq(a, b) {
					return [a === b, a !== b, a == b, a != b];
				}
				const atomFoo = "foo";
				const atomBar = "bar";
				const atomLong = "foobar";
				const dynFoo = "f" + "o" + "o";
				const slicedFoo = "xxfooyy".slice(2, 5);
				const wideA = "héllo";
				const wideB = "h" + "éllo";
				const symDesc1 = Symbol("foo").description;
				const symDesc2 = Symbol("foo").description;
				const symDescBar = Symbol("bar").description;
				const globalSymDesc = Symbol.for("foo").description;
				let rope1 = "ab";
				let rope2 = "a";
				for (let i = 0; i < 30; i++) rope1 += "cd";
				rope2 += "b";
				for (let i = 0; i < 30; i++) rope2 += "cd";
				const pairs = [
					[atomFoo, atomFoo],
					[atomFoo, atomBar],
					[atomFoo, atomLong],
					[atomFoo, dynFoo],
					[atomFoo, slicedFoo],
					[dynFoo, slicedFoo],
					[wideA, wideB],
					[wideA, atomFoo],
					[symDesc1, atomFoo],
					[symDesc1, symDesc2],
					[symDesc1, symDescBar],
					[globalSymDesc, atomFoo],
					[globalSymDesc, symDesc1],
					[rope1, rope2],
					[rope1, rope1],
					[rope1, atomFoo],
					["1", 1],
					["", 0],
					["foo", null],
					["foo", undefined],
					["foo", {}],
				];
				let out;
				for (let iter = 0; iter < 30; iter++) {
					out = pairs.map(([a, b]) => eq(a, b));
				}
				JSON.stringify(out);
			`,
		},
		{
			name: "temp_and_borrowed_string_comparisons_in_branches",
			src: `
				function matchKey(k) {
					if (k === "alpha") return 1;
					if (k === "beta") return 2;
					if (k !== "gamma") return 3;
					return 4;
				}
				let sum = 0;
				const keys = ["alpha", "beta", "gamma", "delta", "al" + "pha", "gam" + "ma"];
				for (let i = 0; i < 60; i++) {
					const k = keys[i % keys.length];
					sum += matchKey(k);
					if ((k + "") === "beta") sum += 10;
					if ((k + "!") !== "beta!") sum += 1;
				}
				JSON.stringify(sum);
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

func TestClosureFastShapeES2023ParityAndLifecycle(t *testing.T) {
	t.Parallel()

	t.Run("descriptors_prototype_autoinit_and_mutation", func(t *testing.T) {
		t.Parallel()

		evalParityJSON(t, `
			function makeClosures(x) {
				const arrow = (a, b) => a + b + x;
				const anon = function(a) { return a * x; };
				const named = function myFn(a, b, c) { this.v = a + b + c + x; };
				const obj = { 0(v) { return v + x; }, m(v) { return v - x; } };
				function* gen(v) { yield v + x; }
				return { arrow, anon, named, zero: obj[0], meth: obj.m, gen };
			}
			const c = makeClosures(10);
			const desc = (fn, prop) => {
				const d = Object.getOwnPropertyDescriptor(fn, prop);
				if (!d) return null;
				return {
					hasVal: "value" in d,
					type: typeof d.value,
					val: typeof d.value === "object" ? "obj" : d.value,
					w: d.writable,
					e: d.enumerable,
					c: d.configurable,
				};
			};
			const inst = new c.named(1, 2, 3);
			// Add > QJS_INLINE_PROP_MAX (8) properties to exercise inline->heap prop growth.
			for (let i = 0; i < 12; i++) {
				c.arrow["p" + i] = i;
				c.anon["p" + i] = i * 2;
			}
			// Mutate / delete configurable properties and writable prototype.
			delete c.arrow.name;
			const customProto = { tag: "custom" };
			c.anon.prototype = customProto;
			const anonInst = new c.anon(5);
			JSON.stringify([
				c.arrow(2, 3),
				c.anon(4),
				inst.v,
				inst instanceof c.named,
				c.named.prototype.constructor === c.named,
				Object.getPrototypeOf(anonInst) === customProto,
				c.zero(7),
				c.meth(7),
				c.gen(9).next().value,
				Object.getOwnPropertyNames(c.named),
				desc(c.named, "length"),
				desc(c.named, "name"),
				desc(c.named, "prototype"),
				desc(c.arrow, "length"),
				desc(c.arrow, "prototype"),
				c.arrow.p11,
				c.anon.p11,
				"name" in c.arrow,
			]);
		`)
	})

	t.Run("gc_and_leak_check_heavy_closures", func(t *testing.T) {
		t.Parallel()

		ctx := context.Background()

		rt, err := qngg.New(qngg.WithLeakCheck())
		require.NoError(t, err)
		defer rt.Close()

		src := `
			function run(n) {
				let acc = 0;
				for (let i = 0; i < n; i++) {
					const f1 = () => i;
					const f2 = function(a) { return a + i; };
					acc += f1() + f2(1);
					if ((i & 63) === 0) {
						// Trigger autoinit prototype on some closures
						acc += typeof f2.prototype === "object" ? 1 : 0;
					}
				}
				return acc;
			}
			globalThis.run = run;
			run(500);
		`

		val, b, err := aot.EvalBaseline(ctx, rt, src, aot.BaselineConfig{NonStrict: true})
		require.NoError(t, err)
		defer b.Close()

		assert.Greater(t, val.Int64(), int64(0))
		val.Free()

		for range 5 {
			rt.GC()

			v, err := rt.Eval(ctx, `run(500)`)
			require.NoError(t, err)
			assert.Greater(t, v.Int64(), int64(0))
			v.Free()
		}
	})

	t.Run("memory_limit_oom_no_leaks", func(t *testing.T) {
		t.Parallel()

		ctx := context.Background()

		rt, err := qngg.New(
			qngg.WithMemoryLimit(512*1024),
			qngg.WithLeakCheck(),
		)
		require.NoError(t, err)
		defer rt.Close()

		_, err = rt.Eval(ctx, `
			const keep = [];
			for (let i = 0; i < 100000; i++) {
				const captured = i;
				keep.push(function(a) { return a + captured; });
				keep.push(() => captured);
			}
		`)
		require.Error(t, err, "exceeding memory limit during closure allocation must return an error")
	})

	t.Run("snapshot_restore_roundtrip", func(t *testing.T) {
		t.Parallel()

		ctx := context.Background()

		rt, err := qngg.New(qngg.WithLeakCheck())
		require.NoError(t, err)
		defer rt.Close()

		v, err := rt.Eval(ctx, `
			globalThis.makeAdder = function(base) {
				const arrow = (x) => base + x;
				const ctor = function(x) { this.sum = base + x; };
				return { arrow, ctor };
			};
			makeAdder(10).arrow(5);
		`)
		require.NoError(t, err)
		assert.Equal(t, int64(15), v.Int64())
		v.Free()

		snap, err := rt.Snapshot()
		require.NoError(t, err)

		rt2, err := qngg.New(qngg.WithLeakCheck())
		require.NoError(t, err)
		defer rt2.Close()

		require.NoError(t, rt2.Restore(snap))

		v2, b2, err := aot.EvalBaseline(ctx, rt2, `
			const m = makeAdder(20);
			const obj = new m.ctor(7);
			m.arrow(3) + obj.sum + (m.ctor.prototype.constructor === m.ctor ? 1 : 0);
		`, aot.BaselineConfig{NonStrict: true})
		require.NoError(t, err)
		defer b2.Close()
		defer v2.Free()

		assert.Equal(t, int64(51), v2.Int64())
	})
}

func benchBaselineLoop(b *testing.B, setupJS, callJS string) {
	b.Helper()

	ctx := context.Background()

	rt, err := qngg.New()
	require.NoError(b, err)
	defer rt.Close()

	val, binding, err := aot.EvalBaseline(ctx, rt, setupJS, aot.BaselineConfig{NonStrict: true})
	require.NoError(b, err)
	defer binding.Close()
	val.Free()

	// Warm up Tier 1.5 speculation before timing.
	for range 20 {
		w, err := rt.Eval(ctx, callJS)
		require.NoError(b, err)
		w.Free()
	}

	b.ResetTimer()

	for range b.N {
		res, err := rt.Eval(ctx, callJS)
		if err != nil {
			b.Fatal(err)
		}

		res.Free()
	}
}

func BenchmarkBaselineStringLength(b *testing.B) {
	cases := []struct {
		name  string
		setup string
	}{
		{
			name: "8bit",
			setup: `
				const s = "abcdefghijklmnopqrstuvwxyz0123456789";
				globalThis.run = function(n) {
					let acc = 0;
					for (let i = 0; i < n; i++) acc += s.length;
					return acc;
				};
				run(100);
			`,
		},
		{
			name: "16bit",
			setup: `
				const s = "가나다라마바사아자차카타파하🌍🚀";
				globalThis.run = function(n) {
					let acc = 0;
					for (let i = 0; i < n; i++) acc += s.length;
					return acc;
				};
				run(100);
			`,
		},
		{
			name: "rope",
			setup: `
				let s = "ab";
				for (let i = 0; i < 40; i++) s = s + "cd";
				globalThis.run = function(n) {
					let acc = 0;
					for (let i = 0; i < n; i++) acc += s.length;
					return acc;
				};
				run(100);
			`,
		},
		{
			name: "wrapper_new_String",
			setup: `
				const s = new String("abcdefghijklmnopqrstuvwxyz");
				globalThis.run = function(n) {
					let acc = 0;
					for (let i = 0; i < n; i++) acc += s.length;
					return acc;
				};
				run(100);
			`,
		},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			benchBaselineLoop(b, tc.setup, `run(10000)`)
		})
	}
}

func BenchmarkBaselineTypeofLit(b *testing.B) {
	cases := []struct {
		name  string
		setup string
	}{
		{
			name: "number",
			setup: `
				const arr = [1, 2.5, 3, 4.5];
				globalThis.run = function(n) {
					let acc = 0;
					for (let i = 0; i < n; i++) {
						const x = arr[i & 3];
						if (typeof x === "number") acc++;
					}
					return acc;
				};
				run(100);
			`,
		},
		{
			name: "string",
			setup: `
				const arr = ["a", "bb", "ccc", "dddd"];
				globalThis.run = function(n) {
					let acc = 0;
					for (let i = 0; i < n; i++) {
						const x = arr[i & 3];
						if (typeof x === "string") acc++;
					}
					return acc;
				};
				run(100);
			`,
		},
		{
			name: "object",
			setup: `
				const arr = [{ a: 1 }, [1, 2], null, { b: 2 }];
				globalThis.run = function(n) {
					let acc = 0;
					for (let i = 0; i < n; i++) {
						const x = arr[i & 3];
						if (typeof x === "object") acc++;
					}
					return acc;
				};
				run(100);
			`,
		},
		{
			name: "function",
			setup: `
				function f1() {}
				const f2 = () => 1;
				const arr = [f1, f2, f1, f2];
				globalThis.run = function(n) {
					let acc = 0;
					for (let i = 0; i < n; i++) {
						const x = arr[i & 3];
						if (typeof x === "function") acc++;
					}
					return acc;
				};
				run(100);
			`,
		},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			benchBaselineLoop(b, tc.setup, `run(10000)`)
		})
	}
}

func BenchmarkBaselineStringStrictEq(b *testing.B) {
	cases := []struct {
		name  string
		setup string
	}{
		{
			name: "same_ptr",
			setup: `
				const s = "identifier_name";
				globalThis.run = function(n) {
					let acc = 0;
					for (let i = 0; i < n; i++) {
						if (s === s) acc++;
					}
					return acc;
				};
				run(100);
			`,
		},
		{
			name: "diff_len",
			setup: `
				const a = "short";
				const b = "much_longer_string";
				globalThis.run = function(n) {
					let acc = 0;
					for (let i = 0; i < n; i++) {
						if (a === b) acc++;
					}
					return acc;
				};
				run(100);
			`,
		},
		{
			name: "diff_atoms",
			setup: `
				const a = "number";
				const b = "string";
				globalThis.run = function(n) {
					let acc = 0;
					for (let i = 0; i < n; i++) {
						if (a === b) acc++;
					}
					return acc;
				};
				run(100);
			`,
		},
		{
			name: "equal_contents",
			setup: `
				const a = "hel" + "lo_world";
				const b = "hello_" + "world";
				globalThis.run = function(n) {
					let acc = 0;
					for (let i = 0; i < n; i++) {
						if (a === b) acc++;
					}
					return acc;
				};
				run(100);
			`,
		},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			benchBaselineLoop(b, tc.setup, `run(10000)`)
		})
	}
}

func BenchmarkBaselineClosureCreate(b *testing.B) {
	cases := []struct {
		name  string
		setup string
	}{
		{
			name: "arrow_capture",
			setup: `
				globalThis.run = function(n) {
					let acc = 0;
					const x = 42;
					for (let i = 0; i < n; i++) {
						const f = () => x;
						if (f) acc++;
					}
					return acc;
				};
				run(100);
			`,
		},
		{
			name: "function_ctor_capture",
			setup: `
				globalThis.run = function(n) {
					let acc = 0;
					const x = 42;
					for (let i = 0; i < n; i++) {
						const f = function(a) { return a + x; };
						if (f) acc++;
					}
					return acc;
				};
				run(100);
			`,
		},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			benchBaselineLoop(b, tc.setup, `run(10000)`)
		})
	}
}
