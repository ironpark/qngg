package wasmgen_test

import (
	"bytes"
	"math"
	"testing"

	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/ir/irtest"
	"github.com/ironpark/qngg/aot/internal/wasmgen"
)

// containsSIMD reports whether a Wasm binary declares a v128 local (0x7b) and
// emits at least one 0xFD SIMD128 prefix byte in its code section.
func containsSIMD(wasm []byte) bool {
	return bytes.Contains(wasm, []byte{0x7b}) && bytes.Contains(wasm, []byte{0xfd})
}

// buildTypedBinLoop builds a 2-function module:
//   f0(inA f64[], inB f64[], outD f64[]):
//     allocates local a, b, d of type `elem` with length inA.length,
//     copies inA -> a and inB -> b (via scalar loops with a break-free init),
//     calls f1(a, b, d) which runs the target vectorized loop,
//     then copies d -> outD.
// Keeping the target loop isolated in f1 lets us assert containsSIMD specifically
// on the target kernel's module too.
func buildIsolatedBinLoop(elem ir.Elem, op ir.Op, mathFn ir.MathFn) *irtest.Builder {
	b := irtest.New(0, "bin_"+elem.CtorName(),
		[]ir.Type{ir.ArrayOf(elem), ir.ArrayOf(elem), ir.ArrayOf(elem)}, ir.Undef)
	entry := b.Block()
	header := b.Block()
	body := b.Block()
	exit := b.Block()

	pa := b.Param(entry, 0)
	pb := b.Param(entry, 1)
	pd := b.Param(entry, 2)
	z0 := b.Num(entry, 0)
	irtest.Jump(entry, header)

	iv := b.Phi(header, ir.Number)
	aLen := b.Len(header, pa)
	cond := b.Op(header, ir.OpLt, iv, aLen)
	irtest.Branch(header, cond, body, exit)

	av := b.Load(body, pa, iv, ir.OOBNaN)
	bv := b.Load(body, pb, iv, ir.OOBNaN)

	var res *ir.Value
	if mathFn != ir.MathInvalid {
		res = b.Math(body, mathFn, av, bv)
	} else {
		res = b.Op(body, op, av, bv)
	}

	b.Store(body, pd, iv, res)
	ivNext := b.Op(body, ir.OpAdd, iv, b.Num(body, 1))
	irtest.Jump(body, header)
	iv.Args = []*ir.Value{z0, ivNext}
	irtest.Return(exit, nil)

	return b
}

// buildBinWrapper wraps kernel f1(a, b, d) so f0 accepts Float64Array arguments
// compatible with harness_test.go's diff runner.
func buildBinWrapper(elem ir.Elem, kernel *irtest.Builder) (*irtest.Builder, *irtest.Builder) {
	kernel.F.Index = 1

	w := irtest.New(0, "wrap_"+elem.CtorName(), []ir.Type{f64T, f64T, f64T}, ir.Undef)
	entry := w.Block()
	inA := w.Param(entry, 0)
	inB := w.Param(entry, 1)
	outD := w.Param(entry, 2)
	n := w.Len(entry, inA)
	a := w.NewArray(entry, elem, n)
	b := w.NewArray(entry, elem, n)
	d := w.NewArray(entry, elem, n)

	// Init loop: copy inA -> a, inB -> b
	h1 := w.Block()
	b1 := w.Block()
	mid := w.Block()
	z0 := w.Num(entry, 0)
	irtest.Jump(entry, h1)

	i1 := w.Phi(h1, ir.Number)
	irtest.Branch(h1, w.Op(h1, ir.OpLt, i1, n), b1, mid)
	w.Store(b1, a, i1, w.Load(b1, inA, i1, ir.OOBNaN))
	w.Store(b1, b, i1, w.Load(b1, inB, i1, ir.OOBNaN))
	i1Next := w.Op(b1, ir.OpAdd, i1, w.Num(b1, 1))
	irtest.Jump(b1, h1)
	i1.Args = []*ir.Value{z0, i1Next}

	// Call the vectorized kernel f1(a, b, d)
	w.Call(mid, kernel.F, a, b, d)

	// Readout loop: copy d -> outD
	h2 := w.Block()
	b2 := w.Block()
	exit := w.Block()
	z1 := w.Num(mid, 0)
	irtest.Jump(mid, h2)

	i2 := w.Phi(h2, ir.Number)
	irtest.Branch(h2, w.Op(h2, ir.OpLt, i2, n), b2, exit)
	w.Store(b2, outD, i2, w.Load(b2, d, i2, ir.OOBNaN))
	i2Next := w.Op(b2, ir.OpAdd, i2, w.Num(b2, 1))
	irtest.Jump(b2, h2)
	i2.Args = []*ir.Value{z1, i2Next}

	irtest.Return(exit, nil)

	return w, kernel
}

func TestSIMDEmissionAllTypedArrays(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		elem     ir.Elem
		op       ir.Op
		mathFn   ir.MathFn
		wantSIMD bool
	}{
		{"f64_add", ir.ElemFloat64, ir.OpAdd, 0, true},
		{"f64_sub", ir.ElemFloat64, ir.OpSub, 0, true},
		{"f64_mul", ir.ElemFloat64, ir.OpMul, 0, true},
		{"f64_div", ir.ElemFloat64, ir.OpDiv, 0, true},
		{"f64_min", ir.ElemFloat64, 0, ir.MathMin, true},
		{"f64_max", ir.ElemFloat64, 0, ir.MathMax, true},
		{"f32_add", ir.ElemFloat32, ir.OpAdd, 0, true},
		{"f32_mul", ir.ElemFloat32, ir.OpMul, 0, true},
		{"f32_div", ir.ElemFloat32, ir.OpDiv, 0, true},
		{"i32_add", ir.ElemInt32, ir.OpAdd, 0, true},
		{"i32_sub", ir.ElemInt32, ir.OpSub, 0, true},
		{"i32_imul", ir.ElemInt32, 0, ir.MathImul, true},
		{"i32_xor", ir.ElemInt32, ir.OpXor, 0, true},
		{"i32_plain_mul_scalar", ir.ElemInt32, ir.OpMul, 0, false},
		{"u32_add", ir.ElemUint32, ir.OpAdd, 0, true},
		{"i16_add", ir.ElemInt16, ir.OpAdd, 0, true},
		{"i16_mul", ir.ElemInt16, ir.OpMul, 0, true},
		{"u16_sub", ir.ElemUint16, ir.OpSub, 0, true},
		{"i8_add", ir.ElemInt8, ir.OpAdd, 0, true},
		{"u8_xor", ir.ElemUint8, ir.OpXor, 0, true},
		{"u8clamped_add", ir.ElemUint8Clamped, ir.OpAdd, 0, true},
		{"u8clamped_sub", ir.ElemUint8Clamped, ir.OpSub, 0, true},
	}

	specials := []float64{
		0, math.Copysign(0, -1), 1, -1, 0.5, -0.5, 42, -128, 127, 255, 256,
		-32768, 32767, 65535, -2147483648, 2147483647, 4294967295,
		math.SmallestNonzeroFloat64, 1e-38, math.MaxFloat32, math.MaxFloat64,
		math.Inf(1), math.Inf(-1), math.NaN(),
	}

	lengths := []int{0, 1, 2, 3, 4, 5, 7, 8, 9, 15, 16, 17, 33}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Check SIMD presence on the isolated kernel binary.
			isoMod := build(t, buildIsolatedBinLoop(tc.elem, tc.op, tc.mathFn))

			out, err := wasmgen.Emit(isoMod)
			if err != nil {
				t.Fatalf("Emit: %v", err)
			}

			if got := containsSIMD(out.Wasm); got != tc.wantSIMD {
				t.Fatalf("containsSIMD = %v, want %v", got, tc.wantSIMD)
			}

			// Execute via wrapper and compare bit-for-bit against irinterp.
			w, k := buildBinWrapper(tc.elem, buildIsolatedBinLoop(tc.elem, tc.op, tc.mathFn))
			in := instantiate(t, build(t, w, k))
			checkShape(t, build(t, w, k), in.out.Wasm)

			for _, n := range lengths {
				va := make([]float64, n)
				vb := make([]float64, n)
				vd := make([]float64, n)

				for i := range n {
					va[i] = specials[i%len(specials)]
					vb[i] = specials[(i*7+3)%len(specials)]
				}

				in.diff(t, 0, f64s(va...), f64s(vb...), f64s(vd...))
			}
		})
	}
}

func TestSIMDReductionsBitIdentical(t *testing.T) {
	t.Parallel()

	type redCase struct {
		name     string
		elem     ir.Elem
		op       ir.Op
		wrapOp   ir.Op // OpOr(0) for |0, OpShr(0) for >>>0, 0 for direct bitwise
		wantSIMD bool
	}

	cases := []redCase{
		{"i32_sum_signed", ir.ElemInt32, ir.OpAdd, ir.OpOr, true},
		{"i32_sum_unsigned", ir.ElemInt32, ir.OpAdd, ir.OpShr, true},
		{"i32_sub_signed", ir.ElemInt32, ir.OpSub, ir.OpOr, true},
		{"u32_sum_signed", ir.ElemUint32, ir.OpAdd, ir.OpOr, true},
		{"u32_sum_unsigned", ir.ElemUint32, ir.OpAdd, ir.OpShr, true},
		{"i32_xor", ir.ElemInt32, ir.OpXor, 0, true},
		{"i32_or", ir.ElemInt32, ir.OpOr, 0, true},
		{"i32_and", ir.ElemInt32, ir.OpAnd, 0, true},
		{"i16_sum_signed", ir.ElemInt16, ir.OpAdd, ir.OpOr, true},
		{"u16_sum_signed", ir.ElemUint16, ir.OpAdd, ir.OpOr, true},
		{"i8_sum_signed", ir.ElemInt8, ir.OpAdd, ir.OpOr, true},
		{"u8_sum_signed", ir.ElemUint8, ir.OpAdd, ir.OpOr, true},
		{"f64_sum_no_simd", ir.ElemFloat64, ir.OpAdd, 0, false},
	}

	buildRedKernel := func(tc redCase, idx int) *irtest.Builder {
		b := irtest.New(idx, tc.name, []ir.Type{ir.ArrayOf(tc.elem), ir.Number}, ir.Number)
		entry := b.Block()
		header := b.Block()
		body := b.Block()
		exit := b.Block()

		pa := b.Param(entry, 0)
		initV := b.Param(entry, 1)
		z0 := b.Num(entry, 0)
		irtest.Jump(entry, header)

		iv := b.Phi(header, ir.Number)
		acc := b.Phi(header, ir.Number)
		aLen := b.Len(header, pa)
		cond := b.Op(header, ir.OpLt, iv, aLen)
		irtest.Branch(header, cond, body, exit)

		av := b.Load(body, pa, iv, ir.OOBNaN)
		next := b.Op(body, tc.op, acc, av)
		if tc.wrapOp != 0 {
			next = b.Op(body, tc.wrapOp, next, b.Num(body, 0))
		}

		ivNext := b.Op(body, ir.OpAdd, iv, b.Num(body, 1))
		irtest.Jump(body, header)
		iv.Args = []*ir.Value{z0, ivNext}
		acc.Args = []*ir.Value{initV, next}
		irtest.Return(exit, acc)

		return b
	}

	inits := []float64{0, 1, -1, 17, 1.5, math.NaN(), math.Inf(1), 2147483647, -2147483648, 4294967295}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			isoMod := build(t, buildRedKernel(tc, 0))

			out, err := wasmgen.Emit(isoMod)
			if err != nil {
				t.Fatalf("Emit: %v", err)
			}

			if got := containsSIMD(out.Wasm); got != tc.wantSIMD {
				t.Fatalf("containsSIMD = %v, want %v", got, tc.wantSIMD)
			}

			// Wrapper f0(in f64[], init) -> f1(local typed array, init)
			k := buildRedKernel(tc, 1)
			w := irtest.New(0, "wrap_"+tc.name, []ir.Type{f64T, ir.Number}, ir.Number)
			entry := w.Block()
			inArr := w.Param(entry, 0)
			initV := w.Param(entry, 1)
			n := w.Len(entry, inArr)
			a := w.NewArray(entry, tc.elem, n)
			h := w.Block()
			bd := w.Block()
			done := w.Block()
			z0 := w.Num(entry, 0)
			irtest.Jump(entry, h)

			iv := w.Phi(h, ir.Number)
			irtest.Branch(h, w.Op(h, ir.OpLt, iv, n), bd, done)
			w.Store(bd, a, iv, w.Load(bd, inArr, iv, ir.OOBNaN))
			ivNext := w.Op(bd, ir.OpAdd, iv, w.Num(bd, 1))
			irtest.Jump(bd, h)
			iv.Args = []*ir.Value{z0, ivNext}

			irtest.Return(done, w.Call(done, k.F, a, initV))

			in := instantiate(t, build(t, w, k))
			checkShape(t, build(t, w, k), in.out.Wasm)

			for _, n := range []int{0, 1, 3, 4, 5, 7, 8, 17, 33} {
				vals := make([]float64, n)
				for i := range n {
					vals[i] = float64((i*1103515245 + 12345) - 1000000000)
				}

				for _, init := range inits {
					in.diff(t, 0, f64s(vals...), num(init))
				}
			}
		})
	}
}
