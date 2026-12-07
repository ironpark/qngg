package jsmath_test

import (
	"math"
	"testing"

	"github.com/ironpark/qngg/aot/internal/jsmath"
)

// TestOracleControl checks that the oracle reports QuickJS-NG's own results,
// which differ from Go's math package on known inputs: a harness reading the
// wrong buffer would let every comparison pass. It also checks that the
// comparison does see Go's math results as mismatches.
func TestOracleControl(t *testing.T) {
	orc := getOracle(t)

	for _, c := range []struct {
		op     op
		x, y   float64
		jsBits uint64
		goMath func(x, y float64) float64
	}{
		{unaryOps[0], math.Pi, 0, 0x3ca1a62633145c07, func(x, _ float64) float64 { return math.Sin(x) }},
		{unaryOps[1], 0x1p63, 0, 0, func(x, _ float64) float64 { return math.Cos(x) }},
		{powOps[0], 0x1p63, 0.49999999999999994, 0x41e6a09e667f3bbd, math.Pow},
		{powOps[1], 0x1p63, 0.49999999999999994, 0x41e6a09e667f3bbd, math.Pow},
	} {
		js, err := orc.eval(c.op, []float64{c.x}, []float64{c.y}, nil)
		if err != nil {
			t.Fatal(err)
		}

		if c.jsBits != 0 && math.Float64bits(js[0]) != c.jsBits {
			t.Errorf("QuickJS %s(%v, %v) = %#016x, want %#016x", c.op.name, c.x, c.y, math.Float64bits(js[0]), c.jsBits)
		}

		if gm := c.goMath(c.x, c.y); sameBits(gm, js[0]) {
			t.Errorf("Go's math gives QuickJS's %s(%v, %v) = %#016x: not a control", c.op.name, c.x, c.y, math.Float64bits(gm))
		}

		if got := c.op.f(c.x, c.y, 0); !sameBits(got, js[0]) {
			t.Errorf("jsmath %s(%v, %v) = %#016x, QuickJS %#016x", c.op.name, c.x, c.y, math.Float64bits(got), math.Float64bits(js[0]))
		}
	}

	// A comparison against Go's math.Sin must report mismatches.
	goSin := op{name: "sin", js: "Math.sin(x)", arity: 1, f: func(x, _, _ float64) float64 { return math.Sin(x) }}

	xs := make([]float64, 1000)
	for i := range xs {
		xs[i] = float64(i) * 0.37
	}

	orcBad := 0

	for i, js := range must(orc.eval(goSin, xs, nil, nil)) {
		if !sameBits(goSin.f(xs[i], 0, 0), js) {
			orcBad++
		}
	}

	if orcBad == 0 {
		t.Error("Go's math.Sin matches QuickJS on 1000 inputs: the oracle is not discriminating")
	}

	t.Logf("Go's math.Sin differs from QuickJS on %d of %d inputs; jsmath.Sin(pi) = %#016x",
		orcBad, len(xs), math.Float64bits(jsmath.Sin(math.Pi)))
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}

	return v
}
