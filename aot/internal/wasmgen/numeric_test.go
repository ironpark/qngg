package wasmgen_test

import (
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/ir/irtest"
	"github.com/ironpark/qngg/aot/internal/jsmath"
	"github.com/ironpark/qngg/aot/internal/wasmgen"
)

// binaryModule builds, for op, the functions
//
//	f0(x, y) = op(x, y)
//	f(1+k)(x) = op(x, tricky[k])   (constant right operand)
//	f(1+n+k)(y) = op(tricky[k], y) (constant left operand)
//
// so both the general and the constant-folded lowerings are compared.
func binaryModule(t *testing.T, build1 func(b *irtest.Builder, blk *ir.Block, x, y *ir.Value) *ir.Value,
	result ir.Type,
) *ir.Module {
	t.Helper()

	var bs []*irtest.Builder

	b := irtest.New(0, "xy", []ir.Type{ir.Number, ir.Number}, result)
	e := b.Block()
	irtest.Return(e, build1(b, e, b.Param(e, 0), b.Param(e, 1)))
	bs = append(bs, b)

	for side := range 2 {
		for _, c := range tricky {
			b := irtest.New(len(bs), "c", []ir.Type{ir.Number}, result)
			e := b.Block()
			p, k := b.Param(e, 0), b.Num(e, c)

			if side == 0 {
				irtest.Return(e, build1(b, e, p, k))
			} else {
				irtest.Return(e, build1(b, e, k, p))
			}

			bs = append(bs, b)
		}
	}

	return build(t, bs...)
}

func runBinaryGrid(t *testing.T, mod *ir.Module) {
	t.Helper()

	in := instantiate(t, mod)

	for _, x := range tricky {
		for _, y := range tricky {
			in.diff(t, 0, num(x), num(y))
		}
	}

	for f := 1; f < len(mod.Funcs); f++ {
		for _, x := range tricky {
			in.diff(t, f, num(x))
		}
	}
}

func TestBinaryOpsMatchOracle(t *testing.T) {
	t.Parallel()

	ops := []ir.Op{
		ir.OpAdd, ir.OpSub, ir.OpMul, ir.OpDiv, ir.OpMod, ir.OpPow,
		ir.OpAnd, ir.OpOr, ir.OpXor, ir.OpShl, ir.OpSar, ir.OpShr,
		ir.OpLt, ir.OpLe, ir.OpGt, ir.OpGe, ir.OpEq, ir.OpNe,
	}

	for _, op := range ops {
		t.Run(ir.Ops[op].Name, func(t *testing.T) {
			t.Parallel()

			res, _ := irtest.ResultType(op)
			mod := binaryModule(t, func(b *irtest.Builder, blk *ir.Block, x, y *ir.Value) *ir.Value {
				return b.Op(blk, op, x, y)
			}, res)
			runBinaryGrid(t, mod)
		})
	}
}

func TestBinaryMathMatchOracle(t *testing.T) {
	t.Parallel()

	for _, fn := range []ir.MathFn{ir.MathMin, ir.MathMax, ir.MathImul, ir.MathAtan2, ir.MathHypot} {
		t.Run(ir.MathFns[fn].Name, func(t *testing.T) {
			t.Parallel()

			mod := binaryModule(t, func(b *irtest.Builder, blk *ir.Block, x, y *ir.Value) *ir.Value {
				return b.Math(blk, fn, x, y)
			}, ir.Number)
			runBinaryGrid(t, mod)
		})
	}
}

// TestUnaryMatchOracle covers every one-argument op and MathFn, on a
// parameter and on a constant operand.
func TestUnaryMatchOracle(t *testing.T) {
	t.Parallel()

	type unary struct {
		name string
		res  ir.Type
		emit func(b *irtest.Builder, blk *ir.Block, x *ir.Value) *ir.Value
	}

	var cases []unary

	for _, op := range []ir.Op{ir.OpNeg, ir.OpBitNot, ir.OpToBool} {
		res, _ := irtest.ResultType(op)
		cases = append(cases, unary{ir.Ops[op].Name, res, func(b *irtest.Builder, blk *ir.Block, x *ir.Value) *ir.Value {
			return b.Op(blk, op, x)
		}})
	}

	for fn := ir.MathFn(1); int(fn) < ir.NumMathFns; fn++ {
		info := ir.MathFns[fn]
		if info.Arity != 1 {
			continue
		}

		res := ir.Number
		if info.ReturnsBool {
			res = ir.Bool
		}

		cases = append(cases, unary{info.Name, res, func(b *irtest.Builder, blk *ir.Block, x *ir.Value) *ir.Value {
			return b.Math(blk, fn, x)
		}})
	}

	// Bool-typed ops, through a comparison so they see both values.
	cases = append(cases,
		unary{"not", ir.Bool, func(b *irtest.Builder, blk *ir.Block, x *ir.Value) *ir.Value {
			return b.Op(blk, ir.OpNot, b.Op(blk, ir.OpLt, x, b.Num(blk, 1)))
		}},
		unary{"booltonum", ir.Number, func(b *irtest.Builder, blk *ir.Block, x *ir.Value) *ir.Value {
			return b.Op(blk, ir.OpBoolToNum, b.Op(blk, ir.OpLt, x, b.Num(blk, 1)))
		}},
		unary{"booleq", ir.Bool, func(b *irtest.Builder, blk *ir.Block, x *ir.Value) *ir.Value {
			return b.Op(blk, ir.OpBoolEq, b.Op(blk, ir.OpLt, x, b.Num(blk, 1)), b.Op(blk, ir.OpGt, x, b.Num(blk, -1)))
		}},
		unary{"boolne", ir.Bool, func(b *irtest.Builder, blk *ir.Block, x *ir.Value) *ir.Value {
			return b.Op(blk, ir.OpBoolNe, b.Op(blk, ir.OpLt, x, b.Num(blk, 1)), b.Op(blk, ir.OpGt, x, b.Num(blk, -1)))
		}},
	)

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			bs := []*irtest.Builder{irtest.New(0, c.name, []ir.Type{ir.Number}, c.res)}
			e := bs[0].Block()
			irtest.Return(e, c.emit(bs[0], e, bs[0].Param(e, 0)))

			for _, k := range tricky {
				b := irtest.New(len(bs), c.name, nil, c.res)
				e := b.Block()
				irtest.Return(e, c.emit(b, e, b.Num(e, k)))
				bs = append(bs, b)
			}

			in := instantiate(t, build(t, bs...))

			for _, x := range tricky {
				in.diff(t, 0, num(x))
			}

			for f := 1; f < len(bs); f++ {
				in.diff(t, f)
			}
		})
	}
}

// TestVariadicMinMax folds 3 and 4 arguments, NaN and ±0 in any position.
func TestVariadicMinMax(t *testing.T) {
	t.Parallel()

	vals := []float64{0, negZero, 1, -1, nan, inf, -inf}

	for _, fn := range []ir.MathFn{ir.MathMin, ir.MathMax} {
		for _, n := range []int{3, 4} {
			params := make([]ir.Type, n)
			for i := range params {
				params[i] = ir.Number
			}

			b := irtest.New(0, "minmax", params, ir.Number)
			e := b.Block()
			args := make([]*ir.Value, n)

			for i := range args {
				args[i] = b.Param(e, i)
			}

			irtest.Return(e, b.Math(e, fn, args...))
			in := instantiate(t, build(t, b))

			idx := make([]int, n)
			for {
				xs := make([]arg, n)
				for i, k := range idx {
					xs[i] = num(vals[k])
				}

				in.diff(t, 0, xs...)

				i := 0
				for ; i < n; i++ {
					if idx[i]++; idx[i] < len(vals) {
						break
					}

					idx[i] = 0
				}

				if i == n {
					break
				}
			}
		}
	}
}

// TestNumericEdges pins the specific results the design calls out,
// independently of the oracle.
func TestNumericEdges(t *testing.T) {
	t.Parallel()

	type tc struct {
		name string
		fn   func(b *irtest.Builder, blk *ir.Block, x, y *ir.Value) *ir.Value
		x, y float64
		want float64
	}

	op := func(o ir.Op) func(b *irtest.Builder, blk *ir.Block, x, y *ir.Value) *ir.Value {
		return func(b *irtest.Builder, blk *ir.Block, x, y *ir.Value) *ir.Value { return b.Op(blk, o, x, y) }
	}
	m1 := func(fn ir.MathFn) func(b *irtest.Builder, blk *ir.Block, x, y *ir.Value) *ir.Value {
		return func(b *irtest.Builder, blk *ir.Block, x, _ *ir.Value) *ir.Value { return b.Math(blk, fn, x) }
	}
	m2 := func(fn ir.MathFn) func(b *irtest.Builder, blk *ir.Block, x, y *ir.Value) *ir.Value {
		return func(b *irtest.Builder, blk *ir.Block, x, y *ir.Value) *ir.Value { return b.Math(blk, fn, x, y) }
	}

	cases := []tc{
		{"5.5 % Infinity", op(ir.OpMod), 5.5, inf, 5.5},
		{"-4 % 2", op(ir.OpMod), -4, 2, negZero},
		{"-0 % 5", op(ir.OpMod), negZero, 5, negZero},
		{"0 % 5", op(ir.OpMod), 0, 5, 0},
		{"1e22 % 7", op(ir.OpMod), 1e22, 7, 4},
		{"7 % 3", op(ir.OpMod), 7, 3, 1},
		{"4294967295 % 2", op(ir.OpMod), 1<<32 - 1, 2, 1},
		{"x % 0", op(ir.OpMod), 5, 0, nan},
		{"x % -0", op(ir.OpMod), 5, negZero, nan},
		{"Infinity % 2", op(ir.OpMod), inf, 2, nan},
		{"Infinity | 0", op(ir.OpOr), inf, 0, 0},
		{"-Infinity | 0", op(ir.OpOr), -inf, 0, 0},
		{"NaN | 0", op(ir.OpOr), nan, 0, 0},
		{"1e20 | 0", op(ir.OpOr), 1e20, 0, 1661992960},
		{"-1e20 | 0", op(ir.OpOr), -1e20, 0, -1661992960},
		{"2**63 >>> 0", op(ir.OpShr), 1 << 63, 0, 0},
		{"2**32+5 | 0", op(ir.OpOr), 1<<32 + 5, 0, 5},
		{"-1 >>> 0", op(ir.OpShr), -1, 0, 4294967295},
		{"1 << 33", op(ir.OpShl), 1, 33, 2},
		{"-1 >> 31", op(ir.OpSar), -1, 31, -1},
		{"1 ** NaN", op(ir.OpPow), 1, nan, nan},
		{"(-1) ** Infinity", op(ir.OpPow), -1, inf, nan},
		{"1 ** -Infinity", op(ir.OpPow), 1, -inf, nan},
		{"NaN ** 0", op(ir.OpPow), nan, 0, 1},
		{"2 ** 10", op(ir.OpPow), 2, 10, 1024},
		{"round(0.49999999999999994)", m1(ir.MathRound), 0.49999999999999994, 0, 0},
		{"round(2**52+1)", m1(ir.MathRound), 1<<52 + 1, 0, 1<<52 + 1},
		{"round(2**52-0.5)", m1(ir.MathRound), 1<<52 - 0.5, 0, 1 << 52},
		{"round(-0.5)", m1(ir.MathRound), -0.5, 0, negZero},
		{"round(-0)", m1(ir.MathRound), negZero, 0, negZero},
		{"round(-0.2)", m1(ir.MathRound), -0.2, 0, negZero},
		{"round(0.5)", m1(ir.MathRound), 0.5, 0, 1},
		{"round(-1.5)", m1(ir.MathRound), -1.5, 0, -1},
		{"round(2.5)", m1(ir.MathRound), 2.5, 0, 3},
		{"round(-2.5)", m1(ir.MathRound), -2.5, 0, -2},
		{"min(0, -0)", m2(ir.MathMin), 0, negZero, negZero},
		{"min(-0, 0)", m2(ir.MathMin), negZero, 0, negZero},
		{"max(-0, 0)", m2(ir.MathMax), negZero, 0, 0},
		{"max(0, -0)", m2(ir.MathMax), 0, negZero, 0},
		{"min(NaN, 1)", m2(ir.MathMin), nan, 1, nan},
		{"max(1, NaN)", m2(ir.MathMax), 1, nan, nan},
		{"sign(-0)", m1(ir.MathSign), negZero, 0, negZero},
		{"sign(-3)", m1(ir.MathSign), -3, 0, -1},
		{"sign(NaN)", m1(ir.MathSign), nan, 0, nan},
		{"fround(5.5e-46)", m1(ir.MathFround), 5.5e-46, 0, 0},
		{"fround(0.1)", m1(ir.MathFround), 0.1, 0, float64(float32(0.1))},
		{"clz32(0)", m1(ir.MathClz32), 0, 0, 32},
		{"clz32(-1)", m1(ir.MathClz32), -1, 0, 0},
		{"clz32(2**32)", m1(ir.MathClz32), 1 << 32, 0, 32},
		{"imul(2**32-1, 5)", m2(ir.MathImul), 1<<32 - 1, 5, -5},
		{"imul(Infinity, 5)", m2(ir.MathImul), inf, 5, 0},
	}

	for _, c := range cases {
		b := irtest.New(0, "edge", []ir.Type{ir.Number, ir.Number}, ir.Number)
		e := b.Block()
		irtest.Return(e, c.fn(b, e, b.Param(e, 0), b.Param(e, 1)))
		in := instantiate(t, build(t, b))
		got := in.diff(t, 0, num(c.x), num(c.y))

		if !sameNumber(got.res.Num, c.want) {
			t.Errorf("%s = %v, want %v", c.name, got.res.Num, c.want)
		}
	}
}

// TestPredicateEdges pins the Bool-valued numeric ops.
func TestPredicateEdges(t *testing.T) {
	t.Parallel()

	type tc struct {
		name string
		emit func(b *irtest.Builder, blk *ir.Block, x *ir.Value) *ir.Value
		x    float64
		want bool
	}

	cases := []tc{
		{"isNaN(NaN)", func(b *irtest.Builder, e *ir.Block, x *ir.Value) *ir.Value { return b.Math(e, ir.MathIsNaN, x) }, nan, true},
		{"isNaN(Inf)", func(b *irtest.Builder, e *ir.Block, x *ir.Value) *ir.Value { return b.Math(e, ir.MathIsNaN, x) }, inf, false},
		{"isFinite(Inf)", func(b *irtest.Builder, e *ir.Block, x *ir.Value) *ir.Value { return b.Math(e, ir.MathIsFinite, x) }, inf, false},
		{"isFinite(NaN)", func(b *irtest.Builder, e *ir.Block, x *ir.Value) *ir.Value { return b.Math(e, ir.MathIsFinite, x) }, nan, false},
		{"isFinite(1e308)", func(b *irtest.Builder, e *ir.Block, x *ir.Value) *ir.Value { return b.Math(e, ir.MathIsFinite, x) }, 1e308, true},
		{"ToBoolean(NaN)", func(b *irtest.Builder, e *ir.Block, x *ir.Value) *ir.Value { return b.Op(e, ir.OpToBool, x) }, nan, false},
		{"ToBoolean(-0)", func(b *irtest.Builder, e *ir.Block, x *ir.Value) *ir.Value { return b.Op(e, ir.OpToBool, x) }, negZero, false},
		{"ToBoolean(5e-324)", func(b *irtest.Builder, e *ir.Block, x *ir.Value) *ir.Value { return b.Op(e, ir.OpToBool, x) }, 5e-324, true},
		{"NaN != NaN", func(b *irtest.Builder, e *ir.Block, x *ir.Value) *ir.Value { return b.Op(e, ir.OpNe, x, x) }, nan, true},
		{"-0 === 0", func(b *irtest.Builder, e *ir.Block, x *ir.Value) *ir.Value { return b.Op(e, ir.OpEq, x, b.Num(e, 0)) }, negZero, true},
	}

	for _, c := range cases {
		b := irtest.New(0, "pred", []ir.Type{ir.Number}, ir.Bool)
		e := b.Block()
		irtest.Return(e, c.emit(b, e, b.Param(e, 0)))
		in := instantiate(t, build(t, b))

		if got := in.diff(t, 0, num(c.x)); got.res.Bool != c.want {
			t.Errorf("%s = %v, want %v", c.name, got.res.Bool, c.want)
		}
	}
}

// TestImportsOnlyWhatIsUsed checks that a module imports exactly the hosts
// its code calls, in Hosts order, whatever order the code uses them in.
// TestHostTable: a function using every host (dynamic %, **, a ToInt32
// that may take the slow path, every transcendental MathFn) imports
// exactly wasmgen.Hosts, in order: the lowering's host indices, resolved
// by name from the frozen table, all exist and are distinct.
func TestHostTable(t *testing.T) {
	t.Parallel()

	b := irtest.New(0, "hosts", []ir.Type{ir.Number, ir.Number}, ir.Number)
	e := b.Block()
	x, y := b.Param(e, 0), b.Param(e, 1)
	acc := b.Op(e, ir.OpMod, x, y)
	acc = b.Op(e, ir.OpAdd, acc, b.Op(e, ir.OpPow, x, y))
	acc = b.Op(e, ir.OpAdd, acc, b.Op(e, ir.OpOr, x, y))

	for fn := ir.MathInvalid + 1; int(fn) < ir.NumMathFns; fn++ {
		info := ir.MathFns[fn]
		if !info.Transcendental {
			continue
		}

		args := []*ir.Value{x, y}[:info.Arity]
		acc = b.Op(e, ir.OpAdd, acc, b.Math(e, fn, args...))
	}

	irtest.Return(e, acc)

	in := instantiate(t, build(t, b))

	var got, want []string

	for _, im := range in.out.Manifest.Imports {
		got = append(got, im.Name)
	}

	for _, h := range wasmgen.Hosts {
		want = append(want, h.Name)
	}

	// % is inline: "fmod" stays in the table for the ABI only.
	want = slices.DeleteFunc(want, func(name string) bool { return name == "fmod" })

	if !slices.Equal(got, want) {
		t.Fatalf("imports %v, want %v", got, want)
	}

	in.diff(t, 0, num(0.5), num(0.25))
	in.diff(t, 0, num(1e300), num(3))
}

func TestImportsOnlyWhatIsUsed(t *testing.T) {
	t.Parallel()

	b := irtest.New(0, "f", []ir.Type{ir.Number, ir.Number}, ir.Number)
	e := b.Block()
	x, y := b.Param(e, 0), b.Param(e, 1)
	s := b.Math(e, ir.MathHypot, x, y)
	p := b.Op(e, ir.OpPow, s, x)
	m := b.Op(e, ir.OpMod, p, y)
	irtest.Return(e, b.Math(e, ir.MathSin, m))

	in := instantiate(t, build(t, b))

	var names []string
	for _, im := range in.out.Manifest.Imports {
		names = append(names, im.Name)
	}

	if got := fmt.Sprint(names); got != "[pow sin hypot]" {
		t.Fatalf("imports %s", got)
	}

	in.diff(t, 0, num(3), num(4))

	// Dead pure values import nothing.
	b = irtest.New(0, "dead", []ir.Type{ir.Number}, ir.Number)
	e = b.Block()
	x = b.Param(e, 0)
	b.Math(e, ir.MathCos, x)
	b.Op(e, ir.OpPow, x, x)
	irtest.Return(e, x)

	if in = instantiate(t, build(t, b)); len(in.out.Manifest.Imports) != 0 {
		t.Fatalf("dead code imports %v", in.out.Manifest.Imports)
	}
}

// TestModMatchesJSMath compares the inline % with jsmath.Mod, the host
// port of QuickJS-NG's fmod, bit for bit (any NaN for a NaN: payloads are
// outside the contract, see ir.go, and differ even between Go builds of
// (x*y)/(x*y)) on operands drawn from every class the algorithm
// distinguishes: zeros,
// subnormals, normals with small and huge exponent gaps, integers, equal
// and adjacent magnitudes, ±Inf and NaNs with payloads. The constant
// right-operand form is covered by TestBinaryOpsMatchOracle.
func TestModMatchesJSMath(t *testing.T) {
	t.Parallel()

	b := irtest.New(0, "mod", []ir.Type{ir.Number, ir.Number}, ir.Number)
	e := b.Block()
	irtest.Return(e, b.Op(e, ir.OpMod, b.Param(e, 0), b.Param(e, 1)))
	in := instantiate(t, build(t, b))

	rng := rand.New(rand.NewPCG(1, 2))
	draw := func() float64 {
		sign := uint64(rng.IntN(2)) << 63

		switch rng.IntN(9) {
		case 0: // any bits
			return math.Float64frombits(rng.Uint64())
		case 1: // subnormal
			return math.Float64frombits(sign | rng.Uint64N(1<<52))
		case 2: // tiny normal
			return math.Float64frombits(sign | uint64(1+rng.IntN(60))<<52 | rng.Uint64N(1<<52))
		case 3: // huge normal
			return math.Float64frombits(sign | uint64(0x7fe-rng.IntN(60))<<52 | rng.Uint64N(1<<52))
		case 4: // small integer
			return math.Copysign(float64(rng.IntN(1000)), float64(int64(sign)>>63|1))
		case 5: // integer up to 2^53
			return math.Copysign(float64(rng.Uint64N(1<<53)), float64(int64(sign)>>63|1))
		case 6: // a few ulps around a power of two
			return math.Float64frombits(sign | uint64(rng.IntN(0x7ff))<<52 | uint64(rng.IntN(3)))
		case 7: // NaN with payload, or ±Inf
			return math.Float64frombits(sign | 0x7ff<<52 | rng.Uint64N(1<<52))
		default:
			return tricky[rng.IntN(len(tricky))]
		}
	}

	check := func(x, y float64) {
		t.Helper()

		got := in.call(t, 0, nums(x, y))
		want := jsmath.Mod(x, y)

		if got.kind != outResult || !sameNumber(got.res.Num, want) {
			t.Fatalf("%v %% %v (%#016x %% %#016x): got %v (%#016x), want %v (%#016x)",
				x, y, math.Float64bits(x), math.Float64bits(y),
				got, math.Float64bits(got.res.Num), want, math.Float64bits(want))
		}
	}

	for range 200_000 {
		x, y := draw(), draw()
		check(x, y)

		// Operands with equal and adjacent magnitudes.
		check(x, math.Copysign(x, y))
		check(math.Nextafter(x, y), x)
	}
}
