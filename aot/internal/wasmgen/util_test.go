package wasmgen_test

import (
	"math"
	"testing"

	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/ir/irtest"
)

var (
	negZero = math.Copysign(0, -1)
	nan     = math.NaN()
	inf     = math.Inf(1)
	f64T    = ir.ArrayOf(ir.ElemFloat64)
)

// build finalizes every function (irtest.Builder.Finalize runs
// ir.Finalize) and verifies the module, as the middle end does before
// handing it to Emit.
func build(t testing.TB, bs ...*irtest.Builder) *ir.Module {
	t.Helper()

	funcs := make([]*ir.Func, len(bs))
	for i, b := range bs {
		funcs[i] = b.F
	}

	mod := irtest.NewModule(funcs...)

	for _, b := range bs {
		if err := b.Finalize(); err != nil {
			t.Fatalf("finalize: %v\n%s", err, ir.Format(b.F))
		}
	}

	for _, f := range mod.Funcs {
		if err := ir.Verify(f, mod); err != nil {
			t.Fatalf("verify: %v\n%s", err, ir.Format(f))
		}
	}

	return mod
}

// tricky are numbers on the edges of the lowered fast paths.
var tricky = []float64{
	0, negZero, 1, -1, 0.5, -0.5, 0.49999999999999994, -0.49999999999999994,
	1.5, -1.5, 2.5, -2.5, 3, 7, -4, 2, 5.5, -5.5, 254.5, 255.5, 253.5, 256, -255.5,
	nan, inf, -inf,
	1 << 31, 1<<31 - 1, -(1 << 31), -(1<<31 + 1), 1 << 32, 1<<32 + 1, 1<<32 - 1, 4294967295.5,
	1 << 52, 1<<52 + 1, 1<<52 - 0.5, -(1<<52 - 0.5), 1 << 53, 1 << 63, -(1 << 63), 1 << 64,
	1e20, -1e20, 1e22, 1e300, 5e-324, -5e-324, math.MaxFloat64,
}
