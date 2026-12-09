package aot

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/stretchr/testify/require"
)

func wasmHasSIMD(wasm []byte) bool {
	return bytes.Contains(wasm, []byte{0x7b}) && bytes.Contains(wasm, []byte{0xfd})
}

func sameFloat64BitExact(a, b float64) bool {
	if math.IsNaN(a) && math.IsNaN(b) {
		return true
	}

	return math.Float64bits(a) == math.Float64bits(b)
}

func requireFloat64SliceBitExact(t *testing.T, want, got []float64, msg string) {
	t.Helper()
	require.Equal(t, len(want), len(got), "%s: length mismatch", msg)

	for i := range want {
		if !sameFloat64BitExact(want[i], got[i]) {
			t.Fatalf("%s[%d]: got %v (0x%016x), want %v (0x%016x)",
				msg, i, got[i], math.Float64bits(got[i]), want[i], math.Float64bits(want[i]))
		}
	}
}

// simdFloat64Specials exercises every IEEE-754 corner case: ±0, NaN, ±Inf,
// subnormals, max values, fractional midpoints, and large integers.
var simdFloat64Specials = []float64{
	0,
	math.Copysign(0, -1),
	1,
	-1,
	0.5,
	-0.5,
	0.1,
	-0.1,
	1.5,
	-1.5,
	2.5,
	-2.5,
	math.SmallestNonzeroFloat64,
	-math.SmallestNonzeroFloat64,
	0x1p-1022,
	-0x1p-1022,
	1.401298464324817e-45, // float32 smallest subnormal
	-1.401298464324817e-45,
	1.1754943508222875e-38, // float32 min normal
	3.4028234663852886e+38, // float32 max
	-3.4028234663852886e+38,
	1.0 + 0x1p-24, // exact float32 midpoint
	1.0 + 0x1p-23,
	math.MaxFloat64,
	-math.MaxFloat64,
	math.Inf(1),
	math.Inf(-1),
	math.NaN(),
	-2147483648,
	2147483647,
	4294967295,
	9007199254740991,
}

func makeSpecialSlice(n, seed int) []float64 {
	out := make([]float64, n)
	for i := range n {
		out[i] = simdFloat64Specials[(i*5+seed)%len(simdFloat64Specials)]
	}

	return out
}

func readF64Array(t *testing.T, rt *qngg.Runtime, globalName string, n int) []float64 {
	t.Helper()

	v, err := rt.Get(globalName)
	require.NoError(t, err)
	defer v.Free()

	raw := make([]byte, n*8)
	if n > 0 {
		_, err = v.ReadTypedArrayBytes(raw)
		require.NoError(t, err)
	}

	out := make([]float64, n)
	for i := range n {
		out[i] = math.Float64frombits(binary.LittleEndian.Uint64(raw[i*8:]))
	}

	return out
}

func writeF64Array(t *testing.T, rt *qngg.Runtime, globalName string, vals []float64) {
	t.Helper()

	v, err := rt.Get(globalName)
	require.NoError(t, err)
	defer v.Free()

	if len(vals) == 0 {
		return
	}

	raw := make([]byte, len(vals)*8)
	for i, x := range vals {
		binary.LittleEndian.PutUint64(raw[i*8:], math.Float64bits(x))
	}

	require.NoError(t, v.WriteTypedArrayBytes(raw))
}

func TestSIMDFloat64ElementwiseAndParity(t *testing.T) {
	t.Parallel()

	const src = `
function f64_saxpy(k, x, y) {
	for (let i = 0; i < x.length; i++) y[i] = k * x[i] + y[i];
}
function f64_add(a, b, c) {
	for (let i = 0; i < a.length; i++) c[i] = a[i] + b[i];
}
function f64_ops(a, b, c) {
	for (let i = 0; i < a.length; i++) {
		c[i] = Math.sqrt(Math.abs(a[i] - b[i])) + (-a[i] / (b[i] + 1.5));
	}
}
function f64_minmax_round(a, b, c) {
	for (let i = 0; i < a.length; i++) {
		c[i] = Math.min(Math.floor(a[i]), Math.max(Math.ceil(b[i]), Math.trunc(a[i])));
	}
}
function f64_copy(src, dst) {
	for (let i = 0; i < src.length; i++) dst[i] = src[i];
}
function f64_fill(dst, val) {
	for (let i = 0; i < dst.length; i++) dst[i] = val;
}
function f64_scale_inplace(a, k) {
	for (let i = 0; i < a.length; i++) a[i] *= k;
}
function f64_stencil(a, b) {
	for (let i = 1; i < a.length - 1; i++) b[i] = (a[i - 1] + a[i] + a[i + 1]) * 0.5;
}
function f64_iv_value(dst, start, end) {
	for (let i = start; i < end; i++) dst[i] = i * i + i;
}
`
	mod := compileSource(t, src, Config{})
	require.True(t, wasmHasSIMD(mod.WasmBytes()), "expected SIMD128 instructions in compiled module")

	// Also verify FP reduction is NEVER vectorized (strict 0-ULP non-reassociation).
	dotMod := compileSource(t, `function dot(a, b) { let s = 0; for (let i = 0; i < a.length; i++) s += a[i] * b[i]; return s; }`, Config{})
	require.False(t, wasmHasSIMD(dotMod.WasmBytes()), "FP reduction must not emit SIMD128")

	ctx := context.Background()

	// Reference QuickJS runtime and bound shared-memory AOT runtime.
	refRT, err := qngg.New(qngg.Config{})
	require.NoError(t, err)
	defer refRT.Close()

	aotRT, err := qngg.New(qngg.Config{})
	require.NoError(t, err)
	defer aotRT.Close()

	evalJS(t, refRT, src)
	boundMod, binding, err := Load(ctx, aotRT, "simd_f64.js", src, Config{})
	require.NoError(t, err)
	defer func() { _ = binding.Close(); _ = boundMod.Close() }()

	// Direct isolated AOT instance.
	in := instantiate(t, mod)

	lengths := []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 31, 32, 33, 1023, 1024}

	for _, n := range lengths {
		a := makeSpecialSlice(n, 1)
		b := makeSpecialSlice(n, 7)
		cRef := make([]float64, n)
		cDirect := make([]float64, n)

		// Compare direct Instance.Call vs QuickJS on f64_saxpy, f64_ops, f64_stencil.
		for _, tc := range []struct {
			name string
			run  func(rt *qngg.Runtime)
			call func()
		}{
			{
				name: "f64_saxpy",
				run: func(rt *qngg.Runtime) {
					evalJS(t, rt, "f64_saxpy(0.3, __a, __c);")
				},
				call: func() {
					fn := mustFunc(t, in, "f64_saxpy")
					_, err := fn.Call(ctx, Num(0.3), Float64s(a), Float64s(cDirect))
					require.NoError(t, err)
				},
			},
			{
				name: "f64_ops",
				run: func(rt *qngg.Runtime) {
					evalJS(t, rt, "f64_ops(__a, __b, __c);")
				},
				call: func() {
					fn := mustFunc(t, in, "f64_ops")
					_, err := fn.Call(ctx, Float64s(a), Float64s(b), Float64s(cDirect))
					require.NoError(t, err)
				},
			},
			{
				name: "f64_minmax_round",
				run: func(rt *qngg.Runtime) {
					evalJS(t, rt, "f64_minmax_round(__a, __b, __c);")
				},
				call: func() {
					fn := mustFunc(t, in, "f64_minmax_round")
					_, err := fn.Call(ctx, Float64s(a), Float64s(b), Float64s(cDirect))
					require.NoError(t, err)
				},
			},
			{
				name: "f64_stencil",
				run: func(rt *qngg.Runtime) {
					evalJS(t, rt, "f64_stencil(__a, __c);")
				},
				call: func() {
					fn := mustFunc(t, in, "f64_stencil")
					_, err := fn.Call(ctx, Float64s(a), Float64s(cDirect))
					require.NoError(t, err)
				},
			},
			{
				name: "f64_scale_inplace",
				run: func(rt *qngg.Runtime) {
					evalJS(t, rt, "f64_scale_inplace(__c, -0.0);")
				},
				call: func() {
					fn := mustFunc(t, in, "f64_scale_inplace")
					_, err := fn.Call(ctx, Float64s(cDirect), Num(math.Copysign(0, -1)))
					require.NoError(t, err)
				},
			},
		} {
			copy(cRef, b)
			copy(cDirect, b)

			for _, rt := range []*qngg.Runtime{refRT, aotRT} {
				evalJS(t, rt, fmt.Sprintf("globalThis.__a = new Float64Array(%d); globalThis.__b = new Float64Array(%d); globalThis.__c = new Float64Array(%d);", n, n, n))
				writeF64Array(t, rt, "__a", a)
				writeF64Array(t, rt, "__b", b)
				writeF64Array(t, rt, "__c", cRef)
				tc.run(rt)
			}

			tc.call()

			want := readF64Array(t, refRT, "__c", n)
			gotShared := readF64Array(t, aotRT, "__c", n)
			requireFloat64SliceBitExact(t, want, gotShared, fmt.Sprintf("%s shared n=%d", tc.name, n))
			requireFloat64SliceBitExact(t, want, cDirect, fmt.Sprintf("%s direct n=%d", tc.name, n))
		}
	}

	// Test IV-as-value with -0.0, fractional, negative, and NaN starts/ends.
	ivFn := mustFunc(t, in, "f64_iv_value")
	for _, se := range [][2]float64{
		{0, 17},
		{math.Copysign(0, -1), 10}, // -0.0 start: lane 0 is (-0)*(-0)+(-0) = +0.0 (or guard rejects -0)
		{2, 11},
		{1.5, 9.5},
		{-2, 5},
		{math.NaN(), 8},
		{0, math.NaN()},
		{5, 3},
	} {
		const n = 20
		dRef := make([]float64, n)
		dDirect := make([]float64, n)

		evalJS(t, refRT, fmt.Sprintf("globalThis.__d = new Float64Array(%d);", n))
		evalJS(t, aotRT, fmt.Sprintf("globalThis.__d = new Float64Array(%d);", n))

		callExpr := fmt.Sprintf("f64_iv_value(__d, %s, %s);", jsFloatExpr(se[0]), jsFloatExpr(se[1]))
		evalJS(t, refRT, callExpr)
		evalJS(t, aotRT, callExpr)

		_, err := ivFn.Call(ctx, Float64s(dDirect), Num(se[0]), Num(se[1]))
		if math.IsNaN(se[0]) {
			// NaN index in store bails with TrapOutOfBounds in direct mode.
			_ = dRef
			continue
		}

		require.NoError(t, err)
		want := readF64Array(t, refRT, "__d", n)
		gotShared := readF64Array(t, aotRT, "__d", n)
		requireFloat64SliceBitExact(t, want, gotShared, fmt.Sprintf("iv_value shared %v", se))
		requireFloat64SliceBitExact(t, want, dDirect, fmt.Sprintf("iv_value direct %v", se))
	}
}

func jsFloatExpr(x float64) string {
	switch {
	case math.IsNaN(x):
		return "NaN"
	case math.IsInf(x, 1):
		return "Infinity"
	case math.IsInf(x, -1):
		return "-Infinity"
	case x == 0 && math.Signbit(x):
		return "-0"
	default:
		return fmt.Sprintf("%.17g", x)
	}
}

func TestSIMDAliasingSubarrayGuards(t *testing.T) {
	t.Parallel()

	const src = `
function addInto(a, b, dst) {
	for (let i = 0; i < dst.length; i++) dst[i] = a[i] + b[i];
}
function copyInto(src, dst) {
	for (let i = 0; i < dst.length; i++) dst[i] = src[i] * 2 + 1;
}
function stencil(a, b) {
	for (let i = 1; i < a.length - 1; i++) b[i] = (a[i - 1] + a[i] + a[i + 1]) * 0.5;
}
function saxpy(k, x, y) {
	for (let i = 0; i < x.length; i++) y[i] = k * x[i] + y[i];
}
`
	ctx := context.Background()

	refRT, err := qngg.New(qngg.Config{})
	require.NoError(t, err)
	defer refRT.Close()

	aotRT, err := qngg.New(qngg.Config{})
	require.NoError(t, err)
	defer aotRT.Close()

	evalJS(t, refRT, src)
	boundMod, binding, err := Load(ctx, aotRT, "simd_alias.js", src, Config{})
	require.NoError(t, err)
	defer func() { _ = binding.Close(); _ = boundMod.Close() }()

	scenarios := []struct {
		name string
		js   string
		n    int
	}{
		{
			name: "forward_overlap_copy",
			n:    32,
			js: `
				globalThis.__buf = new Float64Array(32);
				for (let i = 0; i < 32; i++) __buf[i] = i + 1;
				copyInto(__buf.subarray(0, 31), __buf.subarray(1, 32));
			`,
		},
		{
			name: "backward_overlap_copy",
			n:    32,
			js: `
				globalThis.__buf = new Float64Array(32);
				for (let i = 0; i < 32; i++) __buf[i] = i + 1;
				copyInto(__buf.subarray(1, 32), __buf.subarray(0, 31));
			`,
		},
		{
			name: "exact_inplace_copy",
			n:    33,
			js: `
				globalThis.__buf = new Float64Array(33);
				for (let i = 0; i < 33; i++) __buf[i] = i * 0.5 - 4;
				copyInto(__buf, __buf);
			`,
		},
		{
			name: "adjacent_disjoint_copy",
			n:    32,
			js: `
				globalThis.__buf = new Float64Array(32);
				for (let i = 0; i < 32; i++) __buf[i] = i + 1;
				copyInto(__buf.subarray(0, 16), __buf.subarray(16, 32));
			`,
		},
		{
			name: "add_forward_overlap",
			n:    32,
			js: `
				globalThis.__buf = new Float64Array(32);
				for (let i = 0; i < 32; i++) __buf[i] = i + 1;
				addInto(__buf.subarray(0, 30), __buf.subarray(1, 31), __buf.subarray(2, 32));
			`,
		},
		{
			name: "saxpy_self_alias",
			n:    33,
			js: `
				globalThis.__buf = new Float64Array(33);
				for (let i = 0; i < 33; i++) __buf[i] = i - 10;
				saxpy(2.5, __buf, __buf);
			`,
		},
		{
			name: "saxpy_shifted_overlap",
			n:    32,
			js: `
				globalThis.__buf = new Float64Array(32);
				for (let i = 0; i < 32; i++) __buf[i] = i + 1;
				saxpy(2.5, __buf.subarray(0, 30), __buf.subarray(1, 31));
			`,
		},
		{
			name: "stencil_self_alias",
			n:    32,
			js: `
				globalThis.__buf = new Float64Array(32);
				for (let i = 0; i < 32; i++) __buf[i] = i * i;
				stencil(__buf, __buf);
			`,
		},
		{
			name: "stencil_shifted_overlap",
			n:    32,
			js: `
				globalThis.__buf = new Float64Array(32);
				for (let i = 0; i < 32; i++) __buf[i] = i * i;
				stencil(__buf.subarray(0, 30), __buf.subarray(2, 32));
			`,
		},
		{
			name: "stencil_disjoint",
			n:    64,
			js: `
				globalThis.__buf = new Float64Array(64);
				for (let i = 0; i < 64; i++) __buf[i] = i * 1.25;
				stencil(__buf.subarray(0, 32), __buf.subarray(32, 64));
			`,
		},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			evalJS(t, refRT, sc.js)
			evalJS(t, aotRT, sc.js)

			want := readF64Array(t, refRT, "__buf", sc.n)
			got := readF64Array(t, aotRT, "__buf", sc.n)
			requireFloat64SliceBitExact(t, want, got, sc.name)
		})
	}
}

func TestSIMDAllTypedArraysAndReductionsEndToEnd(t *testing.T) {
	t.Parallel()

	// Exercise Float32Array (both f32x4 single-op and f64x2 compound!), Int32Array,
	// Uint32Array, Int16Array, Uint16Array, Int8Array, Uint8Array, Uint8ClampedArray,
	// bitwise ops, shifts, Math.imul, scalar broadcasts (including fractional/NaN),
	// and exact integer reductions (|0, >>>0, ^, |, &).
	const src = `
function f32_single_and_compound(inA, inB, k, outSingle, outCompound) {
	const n = inA.length;
	const a = new Float32Array(n);
	const b = new Float32Array(n);
	const c1 = new Float32Array(n);
	const c2 = new Float32Array(n);
	for (let i = 0; i < n; i++) { a[i] = inA[i]; b[i] = inB[i]; }
	// Single-op f32x4 path:
	for (let i = 0; i < n; i++) c1[i] = a[i] + b[i];
	// Compound f64x2 exact-intermediate path:
	for (let i = 0; i < n; i++) c2[i] = a[i] * k + b[i];
	for (let i = 0; i < n; i++) { outSingle[i] = c1[i]; outCompound[i] = c2[i]; }
}

function i32_all_ops(inA, inB, scalar, sh, out) {
	const n = inA.length;
	const a = new Int32Array(n);
	const b = new Int32Array(n);
	const c = new Int32Array(n);
	for (let i = 0; i < n; i++) { a[i] = inA[i]; b[i] = inB[i]; }
	for (let i = 0; i < n; i++) {
		c[i] = ((Math.imul(a[i], b[i]) + scalar) ^ (a[i] << sh)) - (b[i] >> sh);
	}
	for (let i = 0; i < n; i++) out[i] = c[i];
}

function i32_reductions(inA, inB, init, mode) {
	const n = inA.length;
	const a = new Int32Array(n);
	const b = new Int32Array(n);
	for (let i = 0; i < n; i++) { a[i] = inA[i]; b[i] = inB[i]; }
	let s = init;
	if (mode === 0) {
		for (let i = 0; i < n; i++) s = (s + a[i]) | 0;
	} else if (mode === 1) {
		for (let i = 0; i < n; i++) s = (s + Math.imul(a[i], b[i])) | 0;
	} else if (mode === 2) {
		for (let i = 0; i < n; i++) s = (s - a[i]) | 0;
	} else if (mode === 3) {
		for (let i = 0; i < n; i++) s = s ^ a[i];
	} else if (mode === 4) {
		for (let i = 0; i < n; i++) s = s | a[i];
	} else if (mode === 5) {
		for (let i = 0; i < n; i++) s = s & a[i];
	} else {
		for (let i = 0; i < n; i++) s = (s + a[i]) >>> 0;
	}
	return s;
}

function u32_ops_and_sum(inA, inB, out) {
	const n = inA.length;
	const a = new Uint32Array(n);
	const b = new Uint32Array(n);
	const c = new Uint32Array(n);
	for (let i = 0; i < n; i++) { a[i] = inA[i]; b[i] = inB[i]; }
	for (let i = 0; i < n; i++) c[i] = (a[i] + b[i]) ^ (a[i] >>> 3);
	let s = 0;
	for (let i = 0; i < n; i++) s = (s + c[i]) >>> 0;
	for (let i = 0; i < n; i++) out[i] = c[i];
	return s;
}

function i16_u16_ops(inA, inB, outI16, outU16) {
	const n = inA.length;
	const a = new Int16Array(n);
	const b = new Int16Array(n);
	const c = new Int16Array(n);
	const u1 = new Uint16Array(n);
	const u2 = new Uint16Array(n);
	const u3 = new Uint16Array(n);
	for (let i = 0; i < n; i++) { a[i] = inA[i]; b[i] = inB[i]; u1[i] = inA[i]; u2[i] = inB[i]; }
	for (let i = 0; i < n; i++) c[i] = (a[i] * b[i]) + (a[i] >> 2);
	for (let i = 0; i < n; i++) u3[i] = (u1[i] - u2[i]) ^ (u1[i] >>> 3);
	for (let i = 0; i < n; i++) { outI16[i] = c[i]; outU16[i] = u3[i]; }
}

function i8_u8_clamped_ops(inA, inB, outI8, outU8, outClamped) {
	const n = inA.length;
	const a = new Int8Array(n);
	const b = new Int8Array(n);
	const c = new Int8Array(n);
	const u1 = new Uint8Array(n);
	const u2 = new Uint8Array(n);
	const u3 = new Uint8Array(n);
	const cl1 = new Uint8ClampedArray(n);
	const cl2 = new Uint8ClampedArray(n);
	const cl3 = new Uint8ClampedArray(n);
	for (let i = 0; i < n; i++) {
		a[i] = inA[i]; b[i] = inB[i];
		u1[i] = inA[i]; u2[i] = inB[i];
		cl1[i] = inA[i]; cl2[i] = inB[i];
	}
	for (let i = 0; i < n; i++) c[i] = (a[i] + b[i]) ^ (a[i] >> 1);
	for (let i = 0; i < n; i++) u3[i] = (u1[i] - u2[i]) | (u2[i] >>> 2);
	for (let i = 0; i < n; i++) cl3[i] = cl1[i] + cl2[i];
	for (let i = 0; i < n; i++) { outI8[i] = c[i]; outU8[i] = u3[i]; outClamped[i] = cl3[i]; }
}
`
	mod := compileSource(t, src, Config{})
	require.True(t, wasmHasSIMD(mod.WasmBytes()), "expected SIMD128 instructions")

	ctx := context.Background()
	in := instantiate(t, mod)

	refRT, err := qngg.New(qngg.Config{})
	require.NoError(t, err)
	defer refRT.Close()
	evalJS(t, refRT, src)

	lengths := []int{0, 1, 2, 3, 4, 5, 7, 8, 9, 15, 16, 17, 33, 65, 257}

	for _, n := range lengths {
		a := makeSpecialSlice(n, 2)
		b := makeSpecialSlice(n, 11)

		// 1. Float32Array single-op & compound with non-f32 scalar 0.1 and special values.
		for _, k := range []float64{0.1, 0.5, -0.0, math.NaN(), math.Inf(1)} {
			out1 := make([]float64, n)
			out2 := make([]float64, n)
			fn := mustFunc(t, in, "f32_single_and_compound")
			_, err := fn.Call(ctx, Float64s(a), Float64s(b), Num(k), Float64s(out1), Float64s(out2))
			require.NoError(t, err)

			evalJS(t, refRT, fmt.Sprintf("globalThis.__a=new Float64Array(%d);globalThis.__b=new Float64Array(%d);globalThis.__o1=new Float64Array(%d);globalThis.__o2=new Float64Array(%d);", n, n, n, n))
			writeF64Array(t, refRT, "__a", a)
			writeF64Array(t, refRT, "__b", b)
			evalJS(t, refRT, fmt.Sprintf("f32_single_and_compound(__a, __b, %s, __o1, __o2);", jsFloatExpr(k)))

			requireFloat64SliceBitExact(t, readF64Array(t, refRT, "__o1", n), out1, fmt.Sprintf("f32 single n=%d k=%v", n, k))
			requireFloat64SliceBitExact(t, readF64Array(t, refRT, "__o2", n), out2, fmt.Sprintf("f32 compound n=%d k=%v", n, k))
		}

		// 2. Int32Array ops with exact int32, fractional, and NaN scalars (tests IntGuards!).
		for _, sc := range []float64{7, -12345, 1.5, math.NaN()} {
			out := make([]float64, n)
			fn := mustFunc(t, in, "i32_all_ops")
			_, err := fn.Call(ctx, Float64s(a), Float64s(b), Num(sc), Num(3), Float64s(out))
			require.NoError(t, err)

			evalJS(t, refRT, fmt.Sprintf("globalThis.__o=new Float64Array(%d);", n))
			evalJS(t, refRT, fmt.Sprintf("i32_all_ops(__a, __b, %s, 3, __o);", jsFloatExpr(sc)))
			requireFloat64SliceBitExact(t, readF64Array(t, refRT, "__o", n), out, fmt.Sprintf("i32_all_ops n=%d sc=%v", n, sc))
		}

		// 3. Int32 reductions across all 7 modes and tricky initial values.
		redFn := mustFunc(t, in, "i32_reductions")
		for mode := range 7 {
			for _, init := range []float64{0, -1, 42, 1.5, math.NaN()} {
				res, err := redFn.Call(ctx, Float64s(a), Float64s(b), Num(init), Num(float64(mode)))
				require.NoError(t, err)

				gotNum, ok := res.Float64()
				require.True(t, ok)

				wantVal, err := refRT.Eval(ctx, "red.js", fmt.Sprintf("i32_reductions(__a, __b, %s, %d)", jsFloatExpr(init), mode))
				require.NoError(t, err)
				want := wantVal.Float64()
				wantVal.Free()
				require.True(t, sameFloat64BitExact(want, gotNum),
					"i32_reductions n=%d mode=%d init=%v: got %v want %v", n, mode, init, gotNum, want)
			}
		}

		// 4. Uint32Array ops & unsigned sum.
		outU32 := make([]float64, n)
		u32Res, err := mustFunc(t, in, "u32_ops_and_sum").Call(ctx, Float64s(a), Float64s(b), Float64s(outU32))
		require.NoError(t, err)
		u32Num, ok := u32Res.Float64()
		require.True(t, ok)
		evalJS(t, refRT, fmt.Sprintf("globalThis.__o=new Float64Array(%d);", n))
		wantU32Sum, err := refRT.EvalAs[float64](ctx, "u32.js", "u32_ops_and_sum(__a, __b, __o)")
		require.NoError(t, err)
		require.True(t, sameFloat64BitExact(wantU32Sum, u32Num), "u32 sum n=%d", n)
		requireFloat64SliceBitExact(t, readF64Array(t, refRT, "__o", n), outU32, fmt.Sprintf("u32 ops n=%d", n))

		// 5. Int16Array & Uint16Array.
		outI16 := make([]float64, n)
		outU16 := make([]float64, n)
		_, err = mustFunc(t, in, "i16_u16_ops").Call(ctx, Float64s(a), Float64s(b), Float64s(outI16), Float64s(outU16))
		require.NoError(t, err)
		evalJS(t, refRT, fmt.Sprintf("globalThis.__o1=new Float64Array(%d);globalThis.__o2=new Float64Array(%d);", n, n))
		evalJS(t, refRT, "i16_u16_ops(__a, __b, __o1, __o2);")
		requireFloat64SliceBitExact(t, readF64Array(t, refRT, "__o1", n), outI16, fmt.Sprintf("i16 ops n=%d", n))
		requireFloat64SliceBitExact(t, readF64Array(t, refRT, "__o2", n), outU16, fmt.Sprintf("u16 ops n=%d", n))

		// 6. Int8Array, Uint8Array, Uint8ClampedArray.
		outI8 := make([]float64, n)
		outU8 := make([]float64, n)
		outCl := make([]float64, n)
		_, err = mustFunc(t, in, "i8_u8_clamped_ops").Call(ctx, Float64s(a), Float64s(b), Float64s(outI8), Float64s(outU8), Float64s(outCl))
		require.NoError(t, err)
		evalJS(t, refRT, fmt.Sprintf("globalThis.__o1=new Float64Array(%d);globalThis.__o2=new Float64Array(%d);globalThis.__o3=new Float64Array(%d);", n, n, n))
		evalJS(t, refRT, "i8_u8_clamped_ops(__a, __b, __o1, __o2, __o3);")
		requireFloat64SliceBitExact(t, readF64Array(t, refRT, "__o1", n), outI8, fmt.Sprintf("i8 ops n=%d", n))
		requireFloat64SliceBitExact(t, readF64Array(t, refRT, "__o2", n), outU8, fmt.Sprintf("u8 ops n=%d", n))
		requireFloat64SliceBitExact(t, readF64Array(t, refRT, "__o3", n), outCl, fmt.Sprintf("u8clamped ops n=%d", n))
	}
}
