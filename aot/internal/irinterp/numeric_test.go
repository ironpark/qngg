package irinterp_test

import (
	"fmt"
	"math"
	"testing"

	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/ir/irtest"
	"github.com/ironpark/qngg/aot/internal/irinterp"
	"github.com/ironpark/qngg/aot/internal/jsmath"
)

var (
	negZero = math.Copysign(0, -1)
	nan     = math.NaN()
	inf     = math.Inf(1)
	p31     = math.Exp2(31)
	p32     = math.Exp2(32)
	p52p1   = math.Exp2(52) + 1
	p63     = math.Exp2(63)
	almost  = 0.49999999999999994 // the largest double below 0.5
)

// same is SameValue: NaN equals NaN, +0 differs from -0.
func same(a, b float64) bool {
	if math.IsNaN(a) || math.IsNaN(b) {
		return math.IsNaN(a) && math.IsNaN(b)
	}

	return math.Float64bits(a) == math.Float64bits(b)
}

func numParams(n int) []ir.Type {
	ps := make([]ir.Type, n)
	for i := range ps {
		ps[i] = ir.Number
	}

	return ps
}

func numArgs(xs []float64) []irinterp.Arg {
	args := make([]irinterp.Arg, len(xs))
	for i, x := range xs {
		args[i] = irinterp.Num(x)
	}

	return args
}

// run finalizes a single-function module and runs it.
func run(t *testing.T, b *irtest.Builder, args []irinterp.Arg, lim irinterp.Limits) (irinterp.Result, error) {
	t.Helper()

	if err := b.Finalize(); err != nil {
		t.Fatalf("%v\n%s", err, ir.Format(b.F))
	}

	return irinterp.Run(irtest.NewModule(b.F), 0, args, lim)
}

// evalNum runs `return build(params...)` for a number-valued expression.
func evalNum(t *testing.T, args []float64, build func(b *irtest.Builder, e *ir.Block, ps []*ir.Value) *ir.Value) float64 {
	t.Helper()

	b := irtest.New(0, "expr", numParams(len(args)), ir.Number)
	e := b.Block()

	ps := make([]*ir.Value, len(args))
	for i := range ps {
		ps[i] = b.Param(e, i)
	}

	irtest.Return(e, build(b, e, ps))

	res, err := run(t, b, numArgs(args), irinterp.Limits{})
	if err != nil {
		t.Fatalf("Run: %v\n%s", err, ir.Format(b.F))
	}

	if res.Kind != ir.KindNumber {
		t.Fatalf("result kind %v", res.Kind)
	}

	return res.Num
}

// evalBool runs a bool-valued expression.
func evalBool(t *testing.T, args []float64, build func(b *irtest.Builder, e *ir.Block, ps []*ir.Value) *ir.Value) bool {
	t.Helper()

	b := irtest.New(0, "pred", numParams(len(args)), ir.Bool)
	e := b.Block()

	ps := make([]*ir.Value, len(args))
	for i := range ps {
		ps[i] = b.Param(e, i)
	}

	irtest.Return(e, build(b, e, ps))

	res, err := run(t, b, numArgs(args), irinterp.Limits{})
	if err != nil || res.Kind != ir.KindBool {
		t.Fatalf("Run = %v, %v", res, err)
	}

	return res.Bool
}

type numCase struct {
	args []float64
	want float64
}

func checkOp(t *testing.T, op ir.Op, cases []numCase) {
	t.Helper()

	for _, c := range cases {
		got := evalNum(t, c.args, func(b *irtest.Builder, e *ir.Block, ps []*ir.Value) *ir.Value {
			return b.Op(e, op, ps...)
		})

		if !same(got, c.want) {
			t.Errorf("%s%v = %v (%#x), want %v", ir.Ops[op].Name, c.args, got, math.Float64bits(got), c.want)
		}
	}
}

func checkMath(t *testing.T, fn ir.MathFn, cases []numCase) {
	t.Helper()

	for _, c := range cases {
		got := evalNum(t, c.args, func(b *irtest.Builder, e *ir.Block, ps []*ir.Value) *ir.Value {
			return b.Math(e, fn, ps...)
		})

		if !same(got, c.want) {
			t.Errorf("math.%s%v = %v (%#x), want %v", ir.MathFns[fn].Name, c.args, got, math.Float64bits(got), c.want)
		}
	}
}

func n(args ...float64) []float64 { return args }

func TestToInt32(t *testing.T) {
	t.Parallel()

	// x | 0
	var cases []numCase

	for _, c := range []struct{ x, want float64 }{
		{0, 0}, {negZero, 0}, {nan, 0}, {inf, 0}, {-inf, 0},
		{p31, -2147483648}, {p31 - 1, 2147483647}, {-p31, -2147483648}, {-p31 - 1, 2147483647},
		{p32, 0}, {p32 + 1, 1}, {-p32, 0}, {4294967295, -1}, {4294967295.5, -1}, {-(p32 + 1), -1},
		{p52p1, 1}, {math.Exp2(53) + 2, 2},
		{p63, 0}, {p63 + 2048, 2048}, {-(p63 + 2048), -2048}, {math.Exp2(84), 0}, {math.MaxFloat64, 0},
		{1e20, 1661992960}, {-1e20, -1661992960},
		{1.9, 1}, {-1.9, -1}, {-0.5, 0}, {almost, 0}, {2147483648.5, -2147483648},
	} {
		cases = append(cases, numCase{n(c.x, 0), c.want})
	}

	checkOp(t, ir.OpOr, cases)

	// x >>> 0 is ToUint32.
	checkOp(t, ir.OpShr, []numCase{
		{n(-1, 0), 4294967295}, {n(negZero, 0), 0}, {n(p32, 0), 0}, {n(p32+1, 0), 1}, {n(nan, 0), 0},
		{n(-p31, 0), 2147483648}, {n(p63, 0), 0}, {n(1e20, 0), 1661992960}, {n(-inf, 0), 0},
		{n(p52p1, 0), 1}, {n(-(p63 + 2048), 0), 4294965248},
	})
}

func TestBitwise(t *testing.T) {
	t.Parallel()

	checkOp(t, ir.OpShl, []numCase{
		{n(1, 31), -2147483648}, {n(1, 32), 1}, {n(1, -1), -2147483648}, {n(1, p32), 1},
		{n(3, nan), 3}, {n(0x40000001, 2), 4}, {n(-1, 31), -2147483648},
	})
	checkOp(t, ir.OpSar, []numCase{
		{n(-8, 1), -4}, {n(5, 33), 2}, {n(p31, 31), -1}, {n(-1, 100), -1}, {n(p32+5, 0), 5},
	})
	checkOp(t, ir.OpShr, []numCase{
		{n(-8, 1), 2147483644}, {n(-1, 31), 1}, {n(-1, 32), 4294967295},
	})
	checkOp(t, ir.OpBitNot, []numCase{
		{n(0), -1}, {n(-1), 0}, {n(p31), 2147483647}, {n(nan), -1}, {n(p32), -1}, {n(negZero), -1},
	})
	checkOp(t, ir.OpAnd, []numCase{{n(p32+3, 1), 1}, {n(-1, p31), -2147483648}, {n(nan, -1), 0}})
	checkOp(t, ir.OpXor, []numCase{{n(-1, p31), 2147483647}, {n(p52p1, 1), 0}})
	checkOp(t, ir.OpOr, []numCase{{n(p31, 1), -2147483647}})
}

func TestMod(t *testing.T) {
	t.Parallel()

	checkOp(t, ir.OpMod, []numCase{
		{n(5.5, 2), 1.5}, {n(-5.5, 2), -1.5}, {n(5, -3), 2}, {n(-5, 3), -2},
		{n(-5, 5), negZero}, {n(5, 5), 0}, {n(0, 5), 0}, {n(negZero, 5), negZero},
		{n(5, 0), nan}, {n(5, negZero), nan}, {n(inf, 2), nan}, {n(-inf, 2), nan},
		{n(3, inf), 3}, {n(-3, -inf), -3}, {n(negZero, inf), negZero}, {n(inf, inf), nan},
		{n(nan, 1), nan}, {n(1, nan), nan},
		{n(math.Exp2(53), 3), 2}, {n(0.3, 0.1), 0.09999999999999998}, {n(-p63, 7), -1},
		{n(p52p1, 2), 1}, {n(-p52p1, -2), -1},
	})
}

func TestPow(t *testing.T) {
	t.Parallel()

	checkOp(t, ir.OpPow, []numCase{
		{n(nan, 0), 1}, {n(nan, negZero), 1}, {n(1, nan), nan}, {n(1, inf), nan}, {n(-1, inf), nan},
		{n(-1, -inf), nan}, {n(1, -inf), nan}, {n(2, -inf), 0}, {n(0.5, inf), 0}, {n(0.5, -inf), inf},
		{n(0, -1), inf}, {n(negZero, -1), -inf}, {n(negZero, -2), inf}, {n(negZero, 3), negZero},
		{n(negZero, 0.5), 0}, {n(-8, 1.0/3), nan}, {n(2, 0.5), math.Sqrt2}, {n(2, 10), 1024},
		{n(-2, 3), -8}, {n(inf, -1), 0}, {n(-inf, 3), -inf}, {n(-inf, 2), inf}, {n(-inf, -3), negZero},
		{n(1, 1e300), 1}, {n(-1, 0.5), nan},
	})
}

func TestArithmetic(t *testing.T) {
	t.Parallel()

	checkOp(t, ir.OpAdd, []numCase{
		{n(0.1, 0.2), 0.30000000000000004}, {n(negZero, negZero), negZero}, {n(negZero, 0), 0},
		{n(inf, -inf), nan}, {n(p52p1, 1), p52p1 + 1},
	})
	checkOp(t, ir.OpSub, []numCase{{n(0, 0), 0}, {n(negZero, 0), negZero}, {n(inf, inf), nan}})
	checkOp(t, ir.OpMul, []numCase{{n(negZero, 5), negZero}, {n(1e308, 10), inf}, {n(0, inf), nan}})
	checkOp(t, ir.OpDiv, []numCase{{n(1, negZero), -inf}, {n(0, 0), nan}, {n(-1, inf), negZero}})
	checkOp(t, ir.OpNeg, []numCase{{n(0), negZero}, {n(negZero), 0}, {n(nan), nan}, {n(-inf), inf}})
}

func TestMathFns(t *testing.T) {
	t.Parallel()

	checkMath(t, ir.MathRound, []numCase{
		{n(almost), 0}, {n(-0.5), negZero}, {n(0.5), 1}, {n(-0.4), negZero}, {n(2.5), 3}, {n(-2.5), -2},
		{n(-2.6), -3}, {n(1.5), 2}, {n(-1.5), -1}, {n(nan), nan}, {n(inf), inf}, {n(-inf), -inf},
		{n(negZero), negZero}, {n(0), 0}, {n(p52p1), p52p1}, {n(-p52p1), -p52p1},
		{n(4503599627370495.5), 4503599627370496}, {n(-4503599627370495.5), -4503599627370495},
		{n(0.5000000000000001), 1}, {n(-0.5000000000000001), -1}, {n(1.4999999999999998), 1},
		{n(p63), p63}, {n(-1e-300), negZero}, {n(5e-324), 0},
	})
	checkMath(t, ir.MathFloor, []numCase{{n(negZero), negZero}, {n(-0.5), -1}, {n(almost), 0}, {n(p52p1), p52p1}})
	checkMath(t, ir.MathCeil, []numCase{{n(-0.5), negZero}, {n(almost), 1}, {n(negZero), negZero}})
	checkMath(t, ir.MathTrunc, []numCase{{n(-0.9), negZero}, {n(p63 + 2048), p63 + 2048}, {n(nan), nan}})
	checkMath(t, ir.MathAbs, []numCase{{n(negZero), 0}, {n(-inf), inf}})
	checkMath(t, ir.MathSqrt, []numCase{{n(negZero), negZero}, {n(-1), nan}, {n(2), math.Sqrt2}})
	checkMath(t, ir.MathSign, []numCase{
		{n(negZero), negZero}, {n(0), 0}, {n(nan), nan}, {n(-3), -1}, {n(inf), 1}, {n(5e-324), 1},
	})
	checkMath(t, ir.MathFround, []numCase{
		{n(1.1), 1.100000023841858}, {n(5e-324), 0}, {n(-5e-324), negZero}, {n(1e300), inf}, {n(-1e300), -inf},
		{n(16777217), 16777216}, {n(16777219), 16777220}, {n(nan), nan}, {n(negZero), negZero},
		{n(3.4028235677973366e38), inf}, {n(3.4028234663852886e38), 3.4028234663852886e38},
	})
	checkMath(t, ir.MathMin, []numCase{
		{n(0, negZero), negZero}, {n(negZero, 0), negZero}, {n(-inf, nan), nan}, {n(nan, -inf), nan},
		{n(1, 2, 3), 1}, {n(3, 2, 1), 1}, {n(1, nan, -inf), nan}, {n(inf, 5), 5},
	})
	checkMath(t, ir.MathMax, []numCase{
		{n(negZero, 0), 0}, {n(0, negZero), 0}, {n(inf, nan), nan}, {n(nan, inf), nan},
		{n(1, nan, 3), nan}, {n(1, 3, 2), 3}, {n(negZero, negZero), negZero}, {n(-inf, -5), -5},
	})
	checkMath(t, ir.MathImul, []numCase{
		{n(4294967295, 5), -5}, {n(p32+3, 2), 6}, {n(0x7fffffff, 2), -2}, {n(nan, 1), 0},
		{n(negZero, 1), 0}, {n(65536, 65536), 0}, {n(-p31, -1), -2147483648},
	})
	checkMath(t, ir.MathClz32, []numCase{
		{n(0), 32}, {n(-1), 0}, {n(1), 31}, {n(p32), 32}, {n(0.5), 32}, {n(negZero), 32}, {n(nan), 32},
		{n(p31), 0}, {n(p52p1), 31},
	})
	checkMath(t, ir.MathHypot, []numCase{{n(inf, nan), inf}, {n(nan, -inf), inf}, {n(3, 4), 5}, {n(negZero, negZero), 0}})
	checkMath(t, ir.MathAtan2, []numCase{{n(negZero, negZero), -math.Pi}, {n(0, negZero), math.Pi}, {n(1, inf), 0}})

	// Transcendentals use package jsmath (bit-identical to QuickJS-NG), as
	// the host imports do.
	for _, fn := range []struct {
		fn ir.MathFn
		js func(float64) float64
	}{
		{ir.MathSin, jsmath.Sin}, {ir.MathCos, jsmath.Cos}, {ir.MathTan, jsmath.Tan}, {ir.MathAsin, jsmath.Asin},
		{ir.MathAcos, jsmath.Acos}, {ir.MathAtan, jsmath.Atan}, {ir.MathExp, jsmath.Exp}, {ir.MathLog, jsmath.Log},
		{ir.MathLog2, jsmath.Log2}, {ir.MathLog10, jsmath.Log10}, {ir.MathCbrt, jsmath.Cbrt},
	} {
		for _, x := range []float64{0.5, negZero, -2, 1e10, nan, inf} {
			checkMath(t, fn.fn, []numCase{{n(x), fn.js(x)}})
		}
	}

	// Values observed in QuickJS-NG where Go's math package differs.
	checkMath(t, ir.MathSin, []numCase{{n(math.Pi), math.Float64frombits(0x3ca1a62633145c07)}})
}

func TestPredicates(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		args []float64
		f    func(b *irtest.Builder, e *ir.Block, ps []*ir.Value) *ir.Value
		want bool
	}{
		{"isNaN(NaN)", n(nan), mathPred(ir.MathIsNaN), true},
		{"isNaN(Inf)", n(inf), mathPred(ir.MathIsNaN), false},
		{"isFinite(Inf)", n(inf), mathPred(ir.MathIsFinite), false},
		{"isFinite(NaN)", n(nan), mathPred(ir.MathIsFinite), false},
		{"isFinite(-0)", n(negZero), mathPred(ir.MathIsFinite), true},
		{"NaN < 1", n(nan, 1), opPred(ir.OpLt), false},
		{"NaN >= NaN", n(nan, nan), opPred(ir.OpGe), false},
		{"NaN != NaN", n(nan, nan), opPred(ir.OpNe), true},
		{"NaN == NaN", n(nan, nan), opPred(ir.OpEq), false},
		{"-0 == 0", n(negZero, 0), opPred(ir.OpEq), true},
		{"-0 < 0", n(negZero, 0), opPred(ir.OpLt), false},
		{"-0 <= 0", n(negZero, 0), opPred(ir.OpLe), true},
		{"Inf > MaxFloat64", n(inf, math.MaxFloat64), opPred(ir.OpGt), true},
		{"2^52+1 == 2^52", n(p52p1, p52p1-1), opPred(ir.OpEq), false},
		{"tobool(NaN)", n(nan), opPred(ir.OpToBool), false},
		{"tobool(-0)", n(negZero), opPred(ir.OpToBool), false},
		{"tobool(5e-324)", n(5e-324), opPred(ir.OpToBool), true},
		{"tobool(-Inf)", n(-inf), opPred(ir.OpToBool), true},
		{"!tobool(0)", n(0), func(b *irtest.Builder, e *ir.Block, ps []*ir.Value) *ir.Value {
			return b.Op(e, ir.OpNot, b.Op(e, ir.OpToBool, ps[0]))
		}, true},
		{"tobool(1) === tobool(NaN)", n(1, nan), func(b *irtest.Builder, e *ir.Block, ps []*ir.Value) *ir.Value {
			return b.Op(e, ir.OpBoolEq, b.Op(e, ir.OpToBool, ps[0]), b.Op(e, ir.OpToBool, ps[1]))
		}, false},
		{"true !== false", nil, func(b *irtest.Builder, e *ir.Block, _ []*ir.Value) *ir.Value {
			return b.Op(e, ir.OpBoolNe, b.Bool(e, true), b.Bool(e, false))
		}, true},
	}

	for _, c := range cases {
		if got := evalBool(t, c.args, c.f); got != c.want {
			t.Errorf("%s = %v, want %v", c.name, got, c.want)
		}
	}

	if got := evalNum(t, nil, func(b *irtest.Builder, e *ir.Block, _ []*ir.Value) *ir.Value {
		return b.Op(e, ir.OpAdd, b.Op(e, ir.OpBoolToNum, b.Bool(e, true)), b.Op(e, ir.OpBoolToNum, b.Bool(e, false)))
	}); got != 1 {
		t.Errorf("+true + +false = %v", got)
	}
}

func mathPred(fn ir.MathFn) func(b *irtest.Builder, e *ir.Block, ps []*ir.Value) *ir.Value {
	return func(b *irtest.Builder, e *ir.Block, ps []*ir.Value) *ir.Value { return b.Math(e, fn, ps...) }
}

func opPred(op ir.Op) func(b *irtest.Builder, e *ir.Block, ps []*ir.Value) *ir.Value {
	return func(b *irtest.Builder, e *ir.Block, ps []*ir.Value) *ir.Value { return b.Op(e, op, ps...) }
}

// TestConstants: constnum keeps its bit pattern, -0 included.
func TestConstants(t *testing.T) {
	t.Parallel()

	for _, x := range []float64{negZero, p52p1, 5e-324, -inf} {
		got := evalNum(t, nil, func(b *irtest.Builder, e *ir.Block, _ []*ir.Value) *ir.Value { return b.Num(e, x) })
		if !same(got, x) {
			t.Errorf("constnum %v = %v", x, got)
		}
	}

	payload := math.Float64frombits(0x7ff8000000000123)
	got := evalNum(t, nil, func(b *irtest.Builder, e *ir.Block, _ []*ir.Value) *ir.Value { return b.Num(e, payload) })

	if math.Float64bits(got) != 0x7ff8000000000123 {
		t.Errorf("constnum NaN payload = %#x", math.Float64bits(got))
	}
}

func Example() {
	b := irtest.New(0, "hyp", []ir.Type{ir.Number, ir.Number}, ir.Number)
	e := b.Block()
	x, y := b.Param(e, 0), b.Param(e, 1)
	irtest.Return(e, b.Math(e, ir.MathSqrt, b.Op(e, ir.OpAdd, b.Op(e, ir.OpMul, x, x), b.Op(e, ir.OpMul, y, y))))

	if err := b.Finalize(); err != nil {
		panic(err)
	}

	res, err := irinterp.Run(irtest.NewModule(b.F), 0, []irinterp.Arg{irinterp.Num(3), irinterp.Num(4)}, irinterp.Limits{})
	fmt.Println(res, err)
	// Output: 5 <nil>
}
