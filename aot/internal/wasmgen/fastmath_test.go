package wasmgen_test

import (
	"math"
	"math/rand/v2"
	"testing"

	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/ir/irtest"
	"github.com/ironpark/qngg/aot/internal/jsmath"
	"github.com/ironpark/qngg/aot/internal/wasmgen"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

func instantiateWithOptions(t *testing.T, mod *ir.Module, opt wasmgen.EmitOptions) (*wasmtime.Store, []*wasmtime.Func, *wasmgen.Output) {
	t.Helper()

	out, err := wasmgen.EmitWithOptions(mod, opt)
	if err != nil {
		t.Fatalf("EmitWithOptions(%+v): %v", opt, err)
	}

	eng, linker := engine(t)

	wm, err := wasmtime.NewModule(eng, out.Wasm)
	if err != nil {
		t.Fatalf("wasmtime.NewModule: %v", err)
	}

	t.Cleanup(wm.Close)

	store := wasmtime.NewStore(eng)
	store.SetEpochDeadline(callTicks)
	t.Cleanup(store.Close)

	inst, err := linker.Instantiate(store, wm)
	if err != nil {
		t.Fatalf("linker.Instantiate: %v", err)
	}

	fns := make([]*wasmtime.Func, len(mod.Funcs))
	for i := range mod.Funcs {
		fns[i] = inst.GetFunc(store, wasmgen.FuncExportName(i))
		if fns[i] == nil {
			t.Fatalf("missing export f%d", i)
		}
	}

	return store, fns, out
}

func callF1(t *testing.T, store *wasmtime.Store, fn *wasmtime.Func, x float64) float64 {
	t.Helper()

	vals := []wasmtime.ValRaw{wasmtime.ValRawI64(int64(math.Float64bits(x)))}
	if err := fn.CallUnchecked(store, vals); err != nil {
		t.Fatalf("call(%.17g): %v", x, err)
	}

	return math.Float64frombits(uint64(vals[0].I64()))
}

func callF2(t *testing.T, store *wasmtime.Store, fn *wasmtime.Func, x, y float64) float64 {
	t.Helper()

	vals := []wasmtime.ValRaw{
		wasmtime.ValRawI64(int64(math.Float64bits(x))),
		wasmtime.ValRawI64(int64(math.Float64bits(y))),
	}
	if err := fn.CallUnchecked(store, vals); err != nil {
		t.Fatalf("call(%.17g, %.17g): %v", x, y, err)
	}

	return math.Float64frombits(uint64(vals[0].I64()))
}

func ulpDistance(a, b float64) uint64 {
	if math.IsNaN(a) && math.IsNaN(b) {
		return 0
	}

	if a == b {
		if math.Signbit(a) != math.Signbit(b) {
			return 1
		}

		return 0
	}

	if math.IsInf(a, 0) || math.IsInf(b, 0) || math.IsNaN(a) || math.IsNaN(b) {
		return math.MaxUint64
	}

	ia := int64(math.Float64bits(a))
	if ia < 0 {
		ia = math.MinInt64 - ia
	}

	ib := int64(math.Float64bits(b))
	if ib < 0 {
		ib = math.MinInt64 - ib
	}

	if ia > ib {
		return uint64(ia - ib)
	}

	return uint64(ib - ia)
}

func assertExactBits(t *testing.T, label string, got, want float64) {
	t.Helper()

	if math.IsNaN(want) {
		if !math.IsNaN(got) {
			t.Fatalf("%s: got %.17g, want NaN", label, got)
		}

		return
	}

	if math.Float64bits(got) != math.Float64bits(want) {
		t.Fatalf("%s: got %.17g (0x%016x), want %.17g (0x%016x)",
			label, got, math.Float64bits(got), want, math.Float64bits(want))
	}
}

func TestFastMathUnaryAccuracyAndEdgeCases(t *testing.T) {
	t.Parallel()

	type spec struct {
		name   string
		fn     ir.MathFn
		ref    func(float64) float64
		maxULP uint64
		noLibm bool
		gen    func(rng *rand.Rand) float64
	}

	specs := []spec{
		{
			name: "sin", fn: ir.MathSin, ref: jsmath.Sin, maxULP: 2,
			gen: func(rng *rand.Rand) float64 { return (rng.Float64()*2 - 1) * 1e6 },
		},
		{
			name: "cos", fn: ir.MathCos, ref: jsmath.Cos, maxULP: 2,
			gen: func(rng *rand.Rand) float64 { return (rng.Float64()*2 - 1) * 1e6 },
		},
		{
			name: "tan", fn: ir.MathTan, ref: jsmath.Tan, maxULP: 4,
			gen: func(rng *rand.Rand) float64 { return (rng.Float64()*2 - 1) * 1e6 },
		},
		{
			name: "exp", fn: ir.MathExp, ref: jsmath.Exp, maxULP: 2, noLibm: true,
			gen: func(rng *rand.Rand) float64 { return rng.Float64()*1454 - 745 },
		},
		{
			name: "log", fn: ir.MathLog, ref: jsmath.Log, maxULP: 2, noLibm: true,
			gen: func(rng *rand.Rand) float64 { return math.Exp(rng.Float64()*1400 - 700) },
		},
	}

	negZero := math.Copysign(0, -1)
	edgeInputs := []float64{
		0, negZero, 1, -1, 0.5, -0.5, 2, -2,
		math.Pi / 4, math.Pi / 2, math.Pi, 3 * math.Pi / 2, 2 * math.Pi,
		-math.Pi / 4, -math.Pi / 2, -math.Pi,
		1e-308, -1e-308, 1e-320, 5e-324, 1e-16, -1e-16, 1e-8, -1e-8,
		1 + 1e-15, 1 - 1e-15, math.Sqrt2, math.Sqrt2 / 2,
		709.0, 709.78, 709.782712893384, 710.0, -708.5, -745.0, -745.13, -746.0,
		1048575.5, 1048576.0, 1e10, -1e10, 1e20, -1e20, 1e308,
		math.Inf(1), math.Inf(-1), math.NaN(),
	}

	for _, sp := range specs {
		t.Run(sp.name, func(t *testing.T) {
			t.Parallel()

			b := irtest.New(0, sp.name, []ir.Type{ir.Number}, ir.Number)
			e := b.Block()
			irtest.Return(e, b.Math(e, sp.fn, b.Param(e, 0)))
			mod := build(t, b)

			// Default (FastMath: false) must be 0-ULP bit-identical to jsmath.
			stExact, fnsExact, _ := instantiateWithOptions(t, mod, wasmgen.EmitOptions{FastMath: false})
			for _, x := range edgeInputs {
				assertExactBits(t, sp.name+" exact", callF1(t, stExact, fnsExact[0], x), sp.ref(x))
			}

			// FastMath: true.
			stFast, fnsFast, outFast := instantiateWithOptions(t, mod, wasmgen.EmitOptions{FastMath: true})
			if sp.noLibm && len(outFast.Manifest.Imports) != 0 {
				t.Fatalf("%s FastMath imported %v, want zero imports", sp.name, outFast.Manifest.Imports)
			}

			for _, x := range edgeInputs {
				got := callF1(t, stFast, fnsFast[0], x)
				want := sp.ref(x)

				if math.IsNaN(want) || math.IsInf(want, 0) || x == 0 || math.Abs(x) >= 1048576.0 {
					assertExactBits(t, sp.name+" edge", got, want)

					continue
				}

				if u := ulpDistance(got, want); u > sp.maxULP {
					t.Fatalf("%s(%.17g): got %.17g want %.17g (ULP %d > %d)",
						sp.name, x, got, want, u, sp.maxULP)
				}
			}

			rng := rand.New(rand.NewPCG(12345, 67890))
			var worstULP uint64

			for range 20000 {
				x := sp.gen(rng)
				got := callF1(t, stFast, fnsFast[0], x)
				want := sp.ref(x)

				if u := ulpDistance(got, want); u > worstULP {
					worstULP = u
					if u > sp.maxULP {
						t.Fatalf("%s(%.17g): got %.17g want %.17g (ULP %d > %d)",
							sp.name, x, got, want, u, sp.maxULP)
					}
				}
			}
		})
	}
}

func TestFastMathPowAccuracyAndEdgeCases(t *testing.T) {
	t.Parallel()

	// f0(x, y) = pow(x, y)
	// f1..f7: constant exponent fast paths (0.5, 1.5, -0.5, -1, 2, 3, 4)
	constExps := []float64{0.5, 1.5, -0.5, -1.0, 2.0, 3.0, 4.0}
	builders := make([]*irtest.Builder, 0, 1+len(constExps))

	b0 := irtest.New(0, "pow_xy", []ir.Type{ir.Number, ir.Number}, ir.Number)
	e0 := b0.Block()
	irtest.Return(e0, b0.Op(e0, ir.OpPow, b0.Param(e0, 0), b0.Param(e0, 1)))
	builders = append(builders, b0)

	for i, c := range constExps {
		bi := irtest.New(i+1, "pow_c", []ir.Type{ir.Number}, ir.Number)
		ei := bi.Block()
		irtest.Return(ei, bi.Op(ei, ir.OpPow, bi.Param(ei, 0), bi.Num(ei, c)))
		builders = append(builders, bi)
	}

	mod := build(t, builders...)
	stExact, fnsExact, _ := instantiateWithOptions(t, mod, wasmgen.EmitOptions{FastMath: false})
	stFast, fnsFast, _ := instantiateWithOptions(t, mod, wasmgen.EmitOptions{FastMath: true})

	// Constant-exponent-only module must have ZERO libm imports under FastMath.
	modConstOnly := build(t, func() *irtest.Builder {
		b := irtest.New(0, "pow15", []ir.Type{ir.Number}, ir.Number)
		e := b.Block()
		irtest.Return(e, b.Op(e, ir.OpPow, b.Param(e, 0), b.Num(e, 1.5)))

		return b
	}())
	_, _, outConstOnly := instantiateWithOptions(t, modConstOnly, wasmgen.EmitOptions{FastMath: true})
	if len(outConstOnly.Manifest.Imports) != 0 {
		t.Fatalf("pow(x, 1.5) FastMath imported %v, want zero imports", outConstOnly.Manifest.Imports)
	}

	negZero := math.Copysign(0, -1)
	edgeVals := []float64{
		0, negZero, 1, -1, 0.5, -0.5, 2, -2, 3, -3, 1.5, -1.5,
		1e-200, 1e-320, 1e200, 1e308, math.Inf(1), math.Inf(-1), math.NaN(),
	}

	// Verify general pow(x, y) exactness on all ECMAScript edge cases.
	for _, x := range edgeVals {
		for _, y := range edgeVals {
			want := jsmath.Pow(x, y)
			assertExactBits(t, "pow exact", callF2(t, stExact, fnsExact[0], x, y), want)

			got := callF2(t, stFast, fnsFast[0], x, y)
			if !(x > 0 && x < math.Inf(1) && math.Abs(y) < math.Inf(1)) || math.IsNaN(want) || math.IsInf(want, 0) || want == 0 {
				assertExactBits(t, "pow fast edge", got, want)
			} else if u := ulpDistance(got, want); u > 3 {
				t.Fatalf("pow(%.17g, %.17g): got %.17g want %.17g (ULP %d > 3)", x, y, got, want, u)
			}
		}
	}

	// Verify constant-exponent fast paths on all edge values + random positive inputs.
	for i, exp := range constExps {
		for _, x := range edgeVals {
			want := jsmath.Pow(x, exp)
			assertExactBits(t, "pow const exact", callF1(t, stExact, fnsExact[i+1], x), want)

			got := callF1(t, stFast, fnsFast[i+1], x)
			if math.IsNaN(want) || math.IsInf(want, 0) || want == 0 {
				assertExactBits(t, "pow const fast edge", got, want)
			} else if u := ulpDistance(got, want); u > 2 {
				t.Fatalf("pow(%.17g, %.17g): got %.17g want %.17g (ULP %d > 2)", x, exp, got, want, u)
			}
		}
	}

	// Random positive finite pairs for general pow(x, y).
	rng := rand.New(rand.NewPCG(98765, 43210))
	for range 20000 {
		x := math.Exp(rng.Float64()*40 - 20)
		y := (rng.Float64()*2 - 1) * 30
		got := callF2(t, stFast, fnsFast[0], x, y)
		want := jsmath.Pow(x, y)

		if u := ulpDistance(got, want); u > 3 {
			t.Fatalf("pow(%.17g, %.17g): got %.17g want %.17g (ULP %d > 3)", x, y, got, want, u)
		}
	}
}

func TestFastMathEmitSharedValidates(t *testing.T) {
	t.Parallel()

	b := irtest.New(0, "trigMix", []ir.Type{ir.Number}, ir.Number)
	e := b.Block()
	x := b.Param(e, 0)
	s := b.Math(e, ir.MathSin, x)
	c := b.Math(e, ir.MathCos, x)
	l := b.Math(e, ir.MathLog, b.Op(e, ir.OpAdd, x, b.Num(e, 1)))
	p := b.Op(e, ir.OpPow, b.Op(e, ir.OpAdd, x, b.Num(e, 1)), b.Num(e, 1.5))
	irtest.Return(e, b.Op(e, ir.OpAdd, b.Op(e, ir.OpMul, s, c), b.Op(e, ir.OpAdd, l, p)))

	mod := build(t, b)
	out, err := wasmgen.EmitShared(mod, wasmgen.SharedABI{}, wasmgen.SharedConfig{
		FastMath: true,
		Funcs:    []wasmgen.SharedFuncSpec{{FuncIndex: 0}},
	})
	if err != nil {
		t.Fatalf("EmitShared(FastMath): %v", err)
	}

	if len(out.Wasm) == 0 {
		t.Fatal("expected non-empty Wasm from EmitShared(FastMath)")
	}

	eng, _ := engine(t)
	wm, err := wasmtime.NewModule(eng, out.Wasm)
	if err != nil {
		t.Fatalf("Wasmtime validation failed for EmitShared(FastMath): %v", err)
	}

	wm.Close()
}
