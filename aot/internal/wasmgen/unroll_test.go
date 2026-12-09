package wasmgen_test

import (
	"math"
	"testing"

	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/ir/irtest"
	"github.com/ironpark/qngg/aot/internal/wasmgen"
)

// TestScalarUnrollFloatMathLoop verifies 4x unrolling and 0-ULP bit-identical
// semantics for a counted f64 reduction loop containing Math.sqrt, Math.floor,
// Math.abs, and iv % 7 across edge cases (small/large trip counts, fractional
// bounds, negative/zero/NaN/Inf bounds, and -0.0 start).
func TestScalarUnrollFloatMathLoop(t *testing.T) {
	t.Parallel()

	// f0(start, n):
	//   s = 0
	//   for (i = start; i <= n; i += 1)
	//     s += sqrt(i) + floor(abs(i * 0.75 - 100)) + (i % 7)
	//   return s
	b := irtest.New(0, "floatMath", []ir.Type{ir.Number, ir.Number}, ir.Number)
	entry := b.Block()
	header := b.Block()
	body := b.Block()
	exit := b.Block()

	pStart := b.Param(entry, 0)
	pN := b.Param(entry, 1)
	z0 := b.Num(entry, 0)
	irtest.Jump(entry, header)

	iv := b.Phi(header, ir.Number)
	acc := b.Phi(header, ir.Number)
	cond := b.Op(header, ir.OpLe, iv, pN)
	irtest.Branch(header, cond, body, exit)

	sq := b.Math(body, ir.MathSqrt, iv)
	mul := b.Op(body, ir.OpMul, iv, b.Num(body, 0.75))
	sub := b.Op(body, ir.OpSub, mul, b.Num(body, 100))
	ab := b.Math(body, ir.MathAbs, sub)
	fl := b.Math(body, ir.MathFloor, ab)
	rem := b.Op(body, ir.OpMod, iv, b.Num(body, 7))
	sum1 := b.Op(body, ir.OpAdd, sq, fl)
	sum2 := b.Op(body, ir.OpAdd, sum1, rem)
	accNext := b.Op(body, ir.OpAdd, acc, sum2)
	ivNext := b.Op(body, ir.OpAdd, iv, b.Num(body, 1))
	irtest.Jump(body, header)

	iv.Args = []*ir.Value{pStart, ivNext}
	acc.Args = []*ir.Value{z0, accNext}
	irtest.Return(exit, acc)

	mod := build(t, b)
	if got := wasmgen.UnrollLoops(mod.Funcs[0]); got != 1 {
		t.Fatalf("UnrollLoops = %d, want 1", got)
	}

	in := instantiate(t, mod)
	shapes := checkShape(t, mod, in.out.Wasm)
	// 1 scalar loop + 1 mod fmod loop (in scalar epilogue) + 1 unrolled loop = 3 loops.
	if shapes[0].loops < 3 {
		t.Fatalf("expected unrolled Wasm loop, got %d loops", shapes[0].loops)
	}

	negZero := math.Copysign(0, -1)
	cases := [][2]float64{
		{1, 0},
		{1, 1},
		{1, 2},
		{1, 3},
		{1, 4},
		{1, 5},
		{1, 7},
		{1, 8},
		{1, 9},
		{1, 15},
		{1, 16},
		{1, 17},
		{1, 100},
		{1, 1000},
		{0, 10},
		{0, 10.5},
		{1, 3.9},
		{1, 4.1},
		{negZero, 10}, // -0.0 must take scalar path (preserves -0 % 7 == -0)
		{0.5, 10},     // non-integer start must take scalar path
		{-3, 10},      // negative start must take scalar path
		{1, -5},       // negative limit
		{1, math.NaN()},
		{math.NaN(), 10},
		{1, math.Inf(-1)},
	}

	for _, tc := range cases {
		in.diff(t, 0, num(tc[0]), num(tc[1]))
	}
}

// TestScalarUnrollDynamicStepAndBounds verifies 4x unrolling of non-unit
// dynamic stride loops (Sieve-style `for (j = start; j <= limit; j += step) a[j] = 1`)
// including out-of-bounds, fractional/negative/huge steps, and NaN edge cases.
func TestScalarUnrollDynamicStepAndBounds(t *testing.T) {
	t.Parallel()

	// f0(a Float64Array, start, limit, step):
	//   for (j = start; j <= limit; j += step) a[j] = 1
	b := irtest.New(0, "strideFill", []ir.Type{f64T, ir.Number, ir.Number, ir.Number}, ir.Undef)
	entry := b.Block()
	header := b.Block()
	body := b.Block()
	exit := b.Block()

	pa := b.Param(entry, 0)
	pStart := b.Param(entry, 1)
	pLimit := b.Param(entry, 2)
	pStep := b.Param(entry, 3)
	irtest.Jump(entry, header)

	iv := b.Phi(header, ir.Number)
	cond := b.Op(header, ir.OpLe, iv, pLimit)
	irtest.Branch(header, cond, body, exit)

	b.Store(body, pa, iv, b.Num(body, 1))
	ivNext := b.Op(body, ir.OpAdd, iv, pStep)
	irtest.Jump(body, header)

	iv.Args = []*ir.Value{pStart, ivNext}
	irtest.Return(exit, nil)

	mod := build(t, b)
	if got := wasmgen.UnrollLoops(mod.Funcs[0]); got != 1 {
		t.Fatalf("UnrollLoops = %d, want 1", got)
	}

	in := instantiate(t, mod)
	shapes := checkShape(t, mod, in.out.Wasm)
	if shapes[0].loops != 2 {
		t.Fatalf("got %d loops, want 2 (unrolled + scalar epilogue)", shapes[0].loops)
	}

	buf := make([]float64, 32)
	cases := [][3]float64{
		{0, 31, 1},
		{0, 31, 2},
		{4, 31, 3},
		{5, 31, 5},
		{9, 31, 3},
		{25, 31, 5},
		{32, 31, 2}, // empty
		{0, 3, 1},   // exactly 4 iterations (0..3)
		{0, 2, 1},   // < 4 iterations
		{0, 40, 2},  // out-of-bounds tail (must fall back to scalar safely)
		{0, 31, 1.5},
		{0, 31, 1e9},
		{-2, 10, 2},
		{math.NaN(), 10, 1}, // NaN index store bails
		{0, math.NaN(), 1},
		{0, 10, math.NaN()},
	}

	for _, tc := range cases {
		clear(buf)
		in.diff(t, 0, f64s(buf...), num(tc[0]), num(tc[1]), num(tc[2]))
	}
}

// TestScalarUnrollOffsetAndDotProduct verifies hoisted bounds checks for
// positive and negative constant offsets (a[i-1], a[i+1]) and exact f64
// reduction ordering in dot products.
func TestScalarUnrollOffsetAndDotProduct(t *testing.T) {
	t.Parallel()

	// f0(a, b): dot product with exact sequential f64 addition order.
	fDot := irtest.New(0, "dot", []ir.Type{f64T, f64T}, ir.Number)
	{
		entry := fDot.Block()
		header := fDot.Block()
		body := fDot.Block()
		exit := fDot.Block()

		pa := fDot.Param(entry, 0)
		pb := fDot.Param(entry, 1)
		z0 := fDot.Num(entry, 0)
		irtest.Jump(entry, header)

		iv := fDot.Phi(header, ir.Number)
		acc := fDot.Phi(header, ir.Number)
		n := fDot.Len(header, pa)
		cond := fDot.Op(header, ir.OpLt, iv, n)
		irtest.Branch(header, cond, body, exit)

		av := fDot.Load(body, pa, iv, ir.OOBNaN)
		bv := fDot.Load(body, pb, iv, ir.OOBNaN)
		prod := fDot.Op(body, ir.OpMul, av, bv)
		accNext := fDot.Op(body, ir.OpAdd, acc, prod)
		ivNext := fDot.Op(body, ir.OpAdd, iv, fDot.Num(body, 1))
		irtest.Jump(body, header)

		iv.Args = []*ir.Value{z0, ivNext}
		acc.Args = []*ir.Value{z0, accNext}
		irtest.Return(exit, acc)
	}

	// f1(a, start, end): sum of a[i-1] + a[i+1] (tests negative & positive offsets + OOBBail).
	fOff := irtest.New(1, "stencil", []ir.Type{f64T, ir.Number, ir.Number}, ir.Number)
	{
		entry := fOff.Block()
		header := fOff.Block()
		body := fOff.Block()
		exit := fOff.Block()

		pa := fOff.Param(entry, 0)
		pStart := fOff.Param(entry, 1)
		pEnd := fOff.Param(entry, 2)
		z0 := fOff.Num(entry, 0)
		irtest.Jump(entry, header)

		iv := fOff.Phi(header, ir.Number)
		acc := fOff.Phi(header, ir.Number)
		cond := fOff.Op(header, ir.OpLt, iv, pEnd)
		irtest.Branch(header, cond, body, exit)

		im1 := fOff.Op(body, ir.OpSub, iv, fOff.Num(body, 1))
		ip1 := fOff.Op(body, ir.OpAdd, iv, fOff.Num(body, 1))
		v1 := fOff.Load(body, pa, im1, ir.OOBBail)
		v2 := fOff.Load(body, pa, ip1, ir.OOBBail)
		s1 := fOff.Op(body, ir.OpAdd, v1, v2)
		accNext := fOff.Op(body, ir.OpAdd, acc, s1)
		ivNext := fOff.Op(body, ir.OpAdd, iv, fOff.Num(body, 1))
		irtest.Jump(body, header)

		iv.Args = []*ir.Value{pStart, ivNext}
		acc.Args = []*ir.Value{z0, accNext}
		irtest.Return(exit, acc)
	}

	mod := build(t, fDot, fOff)
	for i, fn := range mod.Funcs {
		if got := wasmgen.UnrollLoops(fn); got != 1 {
			t.Fatalf("f%d UnrollLoops = %d, want 1", i, got)
		}
	}

	in := instantiate(t, mod)
	checkShape(t, mod, in.out.Wasm)

	// Non-associative values where reordering f64 additions would change the ULP!
	for _, n := range []int{0, 1, 2, 3, 4, 5, 7, 8, 9, 17, 33} {
		a := make([]float64, n)
		b := make([]float64, n)

		for i := range n {
			a[i] = float64(i+1)*0.1 + 1e-12*float64(i%3)
			b[i] = float64(n-i)*0.3333333333333333 - 0.5
		}

		in.diff(t, 0, f64s(a...), f64s(b...))
		// Mismatched lengths: b shorter than a triggers OOBNaN via scalar fallback.
		if n > 2 {
			in.diff(t, 0, f64s(a...), f64s(b[:n-2]...))
		}
	}

	arr := make([]float64, 20)
	for i := range arr {
		arr[i] = float64(i)*1.25 + 0.5
	}

	// Valid stencil ranges and OOB bail cases (start=0 -> i-1=-1; end=20 -> i+1=20).
	for _, rng := range [][2]float64{{1, 19}, {1, 5}, {1, 6}, {1, 4}, {0, 10}, {1, 20}} {
		in.diff(t, 1, f64s(arr...), num(rng[0]), num(rng[1]))
	}
}

// TestScalarUnrollPhiReadsIV verifies a loop where a non-IV phi reads ivPhi
// or ivNext directly across iterations.
func TestScalarUnrollPhiReadsIV(t *testing.T) {
	t.Parallel()

	// f0(n): last = -1; for (i = 0; i < n; i++) { last = i; s += i * 2 } return last * 1000 + s
	b := irtest.New(0, "phiIV", []ir.Type{ir.Number}, ir.Number)
	entry := b.Block()
	header := b.Block()
	body := b.Block()
	exit := b.Block()

	pN := b.Param(entry, 0)
	z0 := b.Num(entry, 0)
	m1 := b.Num(entry, -1)
	irtest.Jump(entry, header)

	iv := b.Phi(header, ir.Number)
	last := b.Phi(header, ir.Number)
	s := b.Phi(header, ir.Number)
	cond := b.Op(header, ir.OpLt, iv, pN)
	irtest.Branch(header, cond, body, exit)

	d := b.Op(body, ir.OpMul, iv, b.Num(body, 2))
	sNext := b.Op(body, ir.OpAdd, s, d)
	ivNext := b.Op(body, ir.OpAdd, iv, b.Num(body, 1))
	irtest.Jump(body, header)

	iv.Args = []*ir.Value{z0, ivNext}
	last.Args = []*ir.Value{m1, iv}
	s.Args = []*ir.Value{z0, sNext}

	out := b.Op(exit, ir.OpAdd, b.Op(exit, ir.OpMul, last, b.Num(exit, 1000)), s)
	irtest.Return(exit, out)

	mod := build(t, b)
	if got := wasmgen.UnrollLoops(mod.Funcs[0]); got != 1 {
		t.Fatalf("UnrollLoops = %d, want 1", got)
	}

	in := instantiate(t, mod)
	checkShape(t, mod, in.out.Wasm)

	for _, n := range []float64{0, 1, 2, 3, 4, 5, 7, 8, 9, 16, 17, 100} {
		in.diff(t, 0, num(n))
	}
}
