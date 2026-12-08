package aot_test

import (
	"context"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func evalBaselineParity(t *testing.T, name, src string, nonStrict bool) {
	t.Helper()

	ctx := context.Background()

	rtInterp, err := qngg.New(qngg.Config{})
	require.NoError(t, err)
	defer rtInterp.Close()

	var (
		vInterp   *qngg.Value
		errInterp error
	)

	if nonStrict {
		evalFn, err := rtInterp.Get("eval")
		require.NoError(t, err)
		vInterp, errInterp = evalFn.Call(ctx, nil, src)
		evalFn.Free()
	} else {
		vInterp, errInterp = rtInterp.Eval(ctx, name, src)
	}
	defer vInterp.Free()

	rtAOT, err := qngg.New(qngg.Config{})
	require.NoError(t, err)
	defer rtAOT.Close()

	vAOT, b, errAOT := aot.EvalBaseline(ctx, rtAOT, name, src, aot.BaselineConfig{NonStrict: nonStrict})
	defer vAOT.Free()
	defer b.Close()

	if errInterp != nil {
		require.Error(t, errAOT)

		return
	}

	require.NoError(t, errAOT)
	assert.Positive(t, b.Stats().CompiledFunctions, "expected compiled baseline functions for %s", name)
	assertParity(t, vInterp, errInterp, vAOT, errAOT)
	rtAOT.GC()
}

func TestBaselineArrayEdgeCases(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		nonStrict bool
		src       string
	}{
		{
			name: "DenseReadWriteAndTypes",
			src: `
				function run() {
					const a = [1, 2.5, "hi", true, null, undefined, { x: 9 }];
					let sum = a[0] + a[1] + a[6].x;
					a[0] = 40;
					a[2] = "bye";
					a[5] = 7;
					a[6] = { x: 100 };
					return [sum, a[0], a[2], a[3], a[4], a[5], a[6].x, a.length];
				}
				run();
			`,
		},
		{
			name: "HolesAndDelete",
			src: `
				function run() {
					const a = [10, , 30, , 50];
					const r1 = [a[0], a[1], a[2], a[3], a[4], 1 in a, 3 in a];
					delete a[2];
					const r2 = [a[2], 2 in a, a.length];
					a[1] = 20;
					a[2] = 35;
					const b = new Array(4);
					const r3 = [b[0], b[3], 0 in b, b.length];
					b[2] = "filled";
					return [r1, r2, a[1], a[2], r3, b[2], 2 in b];
				}
				run();
			`,
		},
		{
			name: "SparseAndTruncationAndNonIntKeys",
			src: `
				function run() {
					const a = [1, 2, 3, 4, 5];
					a[100000] = 99;
					const sparseRead = [a[0], a[500], a[100000], a.length];
					a.length = 3;
					const afterTrunc = [a[2], a[3], a[100000], a.length];
					const b = [10, 20, 30];
					b[-1] = "neg";
					b[1.5] = "frac";
					b["foo"] = "bar";
					const objKey = { valueOf() { return 1; }, toString() { return "1"; } };
					return [
						sparseRead,
						afterTrunc,
						b[-1], b[1.5], b["foo"], b[objKey], b[b.length], b[-2], b[1e9],
					];
				}
				run();
			`,
		},
		{
			name: "OOBWriteExtendsDenseArray",
			src: `
				function run() {
					const a = [];
					for (let i = 0; i < 64; i++) {
						a[i] = i * 3;
					}
					a[70] = 700;
					return [a.length, a[0], a[63], a[64], a[70]];
				}
				run();
			`,
		},
		{
			name: "FrozenSealedNonExtensibleStrict",
			src: `
				function tryWrite(a, idx, val) {
					try {
						a[idx] = val;
						return "ok:" + a[idx];
					} catch (e) {
						return e.name + ":" + a[idx];
					}
				}
				function run() {
					const frozen = Object.freeze([1, 2, 3]);
					const sealed = Object.seal([10, 20, 30]);
					const nonExt = Object.preventExtensions([100, 200]);
					const fixedLen = [7, 8];
					Object.defineProperty(fixedLen, "length", { writable: false });
					return [
						tryWrite(frozen, 1, 99),
						tryWrite(frozen, 5, 99),
						tryWrite(sealed, 1, 25),
						tryWrite(sealed, 3, 40),
						tryWrite(nonExt, 0, 111),
						tryWrite(nonExt, 2, 333),
						tryWrite(fixedLen, 0, 77),
						tryWrite(fixedLen, 2, 99),
					];
				}
				run();
			`,
		},
		{
			name:      "FrozenSealedNonExtensibleSloppy",
			nonStrict: true,
			src: `
				function write(a, idx, val) {
					a[idx] = val;
					return [a[idx], a.length];
				}
				function run() {
					const frozen = Object.freeze([1, 2, 3]);
					const sealed = Object.seal([10, 20, 30]);
					const nonExt = Object.preventExtensions([100, 200]);
					return [
						write(frozen, 1, 99),
						write(sealed, 1, 25),
						write(sealed, 3, 40),
						write(nonExt, 2, 333),
					];
				}
				run();
			`,
		},
		{
			name: "ArrayPrototypeGetterSetter",
			src: `
				function run() {
					const log = [];
					Object.defineProperty(Array.prototype, 1, {
						configurable: true,
						get() { log.push("get1"); return 777; },
						set(v) { log.push("set1:" + v); },
					});
					try {
						const holey = [10, , 30];
						const dense = [10, 20, 30];
						const r1 = holey[1];
						const r2 = dense[1];
						holey[1] = 42;
						dense[1] = 99;
						const empty = [];
						empty[1] = 55;
						return [r1, r2, holey[1], dense[1], empty[1], log];
					} finally {
						delete Array.prototype[1];
					}
				}
				run();
			`,
		},
		{
			name: "GetArrayEl2MethodCallAndGetLength",
			src: `
				function run() {
					const arr = [
						function(x) { return this.length + x; },
						function(x) { return this[2] * x; },
						7,
					];
					const r1 = arr[0](10);
					const r2 = arr[1](6);
					const ta = new Float64Array([1.5, 2.5, 3.5, 4.5]);
					const custom = { length: 123 };
					const s = "hello";
					return [r1, r2, arr.length, ta.length, custom.length, s.length];
				}
				run();
			`,
		},
		{
			name: "CustomArrayPrototypeAppendAndTypedArrayLengthGetter",
			src: `
				function run() {
					const log = [];
					const customProto = Object.create(Array.prototype);
					Object.defineProperty(customProto, 2, {
						set(v) { log.push("custom-set2:" + v); },
						get() { return 888; },
					});
					const a = [10, 20];
					Object.setPrototypeOf(a, customProto);
					a[2] = 30;
					const ta = new Uint8Array([1, 2, 3]);
					Object.defineProperty(ta, "length", { get() { return 999; } });
					return [a[0], a[1], a[2], a.length, ta.length, log];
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

func TestBaselineTypedArrayEdgeCases(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		nonStrict bool
		src       string
	}{
		{
			name: "AllNumericTypedArrayKinds",
			src: `
				function run() {
					const i8 = new Int8Array(4);
					const u8 = new Uint8Array(4);
					const u8c = new Uint8ClampedArray(6);
					const i16 = new Int16Array(4);
					const u16 = new Uint16Array(4);
					const i32 = new Int32Array(4);
					const u32 = new Uint32Array(4);
					const f32 = new Float32Array(4);
					const f64 = new Float64Array(4);

					i8[0] = -128; i8[1] = 127; i8[2] = 257; i8[3] = -1.9;
					u8[0] = 0; u8[1] = 255; u8[2] = -1; u8[3] = 260.7;
					u8c[0] = -5; u8c[1] = 300; u8c[2] = NaN; u8c[3] = 2.5; u8c[4] = 3.5; u8c[5] = 254.6;
					i16[0] = -32768; i16[1] = 32767; i16[2] = 40000; i16[3] = -40000;
					u16[0] = 0; u16[1] = 65535; u16[2] = -1; u16[3] = 70000;
					i32[0] = -2147483648; i32[1] = 2147483647; i32[2] = 2147483648; i32[3] = -1.7;
					u32[0] = 0; u32[1] = 2147483647; u32[2] = 2147483648; u32[3] = 4294967295;
					f32[0] = 1.5; f32[1] = -0.25; f32[2] = 1e20; f32[3] = 0.1;
					f64[0] = Math.PI; f64[1] = -0; f64[2] = Infinity; f64[3] = 1e-300;

					const readAll = (a) => {
						const out = [];
						for (let i = 0; i < a.length; i++) out.push(a[i]);
						out.push(a[-1], a[a.length], a[1.5]);
						return out;
					};

					return {
						i8: readAll(i8),
						u8: readAll(u8),
						u8c: readAll(u8c),
						i16: readAll(i16),
						u16: readAll(u16),
						i32: readAll(i32),
						u32: readAll(u32),
						f32: readAll(f32),
						f64: [f64[0], Object.is(f64[1], -0), f64[2] === Infinity, f64[3], f64[-1], f64[4]],
					};
				}
				run();
			`,
		},
		{
			name: "BigIntAndFloat16TypedArrays",
			src: `
				function run() {
					const bi64 = new BigInt64Array(3);
					const bu64 = new BigUint64Array(3);
					bi64[0] = -1n; bi64[1] = 9007199254740993n; bi64[2] = 0n;
					bu64[0] = 0n; bu64[1] = 18446744073709551615n; bu64[2] = 42n;
					const out = [
						String(bi64[0]), String(bi64[1]), String(bi64[2]), bi64[3],
						String(bu64[0]), String(bu64[1]), String(bu64[2]), bu64[-1],
					];
					if (typeof Float16Array === "function") {
						const f16 = new Float16Array(3);
						f16[0] = 1.5; f16[1] = -2.25; f16[2] = 65504;
						out.push(f16[0], f16[1], f16[2], f16[3]);
					}
					return out;
				}
				run();
			`,
		},
		{
			name: "SubarrayAndByteOffsetViews",
			src: `
				function run() {
					const buf = new ArrayBuffer(64);
					const f64 = new Float64Array(buf);
					for (let i = 0; i < f64.length; i++) f64[i] = (i + 1) * 10.5;
					const sub = f64.subarray(2, 6);
					const sliced = new Float64Array(buf, 16, 3);
					sub[1] = 999.25;
					sliced[2] = -42.5;
					const i32Sub = new Int32Array(buf, 8, 6).subarray(1, 4);
					i32Sub[0] = 123456;
					return [
						sub.length, sub[0], sub[1], sub[2], sub[3], sub[4],
						sliced[0], sliced[1], sliced[2],
						f64[2], f64[3], f64[4],
						i32Sub.length, i32Sub[0],
					];
				}
				run();
			`,
		},
		{
			name: "TypedArrayCoercionSideEffectsAndOOBWrites",
			src: `
				function run() {
					const log = [];
					const ta = new Int32Array([10, 20, 30]);
					ta[1] = { valueOf() { log.push("v1"); return 77; } };
					ta[5] = { valueOf() { log.push("oob"); return 88; } };
					ta[-1] = { valueOf() { log.push("neg"); return 99; } };
					ta[2] = "123";
					return [ta[0], ta[1], ta[2], ta[5], ta[-1], log];
				}
				run();
			`,
		},
		{
			name: "DetachedArrayBuffer",
			src: `
				function run() {
					const buf = new ArrayBuffer(32);
					const ta = new Float64Array(buf);
					ta[0] = 1.25; ta[1] = 2.5;
					const before = [ta[0], ta[1], ta.length];
					const moved = buf.transfer();
					const afterRead = [ta[0], ta[1], ta.length];
					ta[0] = 99;
					const ta2 = new Float64Array(moved);
					return [before, afterRead, ta[0], ta2[0], ta2[1], ta2.length];
				}
				run();
			`,
		},
		{
			name: "ImmutableArrayBufferStrict",
			src: `
				function run() {
					const buf = new ArrayBuffer(16);
					const orig = new Int32Array(buf);
					orig[0] = 11; orig[1] = 22;
					if (typeof buf.transferToImmutable !== "function") {
						return ["unsupported"];
					}
					const imm = buf.transferToImmutable();
					const view = new Int32Array(imm);
					const r = [view[0], view[1], view.length];
					let threw = "none";
					try {
						view[0] = 999;
					} catch (e) {
						threw = e.name;
					}
					return [r, threw, view[0]];
				}
				run();
			`,
		},
		{
			name: "ResizableArrayBufferShrinkOOB",
			src: `
				function run() {
					const buf = new ArrayBuffer(32, { maxByteLength: 64 });
					const ta = new Int32Array(buf, 8, 4);
					ta[0] = 1; ta[1] = 2; ta[2] = 3; ta[3] = 4;
					const before = [ta[0], ta[3], ta.length];
					buf.resize(12);
					const afterShrink = [ta[0], ta[1], ta.length];
					ta[0] = 99;
					buf.resize(32);
					const afterGrow = [ta[0], ta[1], ta.length];
					return [before, afterShrink, afterGrow];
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

func TestBaselineArrayRefcountGCStress(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	rt, err := qngg.New(qngg.Config{})
	require.NoError(t, err)
	defer rt.Close()

	v, b, err := aot.EvalBaseline(ctx, rt, "gc_arr.js", `
		const arr = new Array(256);
		for (let i = 0; i < 256; i++) arr[i] = i;

		function churn(round) {
			let acc = 0;
			for (let i = 0; i < 256; i++) {
				arr[i] = { k: round + i, s: "str-" + round + "-" + i };
			}
			for (let i = 0; i < 256; i++) {
				const item = arr[i];
				acc += item.k + item.s.length;
			}
			for (let i = 0; i < 256; i++) {
				arr[i] = i;
			}
			return acc;
		}
	`, aot.BaselineConfig{})
	require.NoError(t, err)
	v.Free()
	defer b.Close()

	churn, err := rt.Get("churn")
	require.NoError(t, err)
	defer churn.Free()

	// Warm up.
	for i := range 5 {
		r, err := churn.Call(ctx, nil, i)
		require.NoError(t, err)
		r.Free()
	}

	rt.GC()
	before := rt.MemoryUsage()

	for i := range 50 {
		r, err := churn.Call(ctx, nil, 100+i)
		require.NoError(t, err)
		assert.Positive(t, r.Int64())
		r.Free()
	}

	rt.GC()
	after := rt.MemoryUsage()

	assert.LessOrEqual(t, after.ObjectCount-before.ObjectCount, int64(8),
		"object refcount leak: before=%d after=%d", before.ObjectCount, after.ObjectCount)
	assert.LessOrEqual(t, after.StringCount-before.StringCount, int64(8),
		"string refcount leak: before=%d after=%d", before.StringCount, after.StringCount)
}
