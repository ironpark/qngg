package wasmgen

import (
	"fmt"
	"math"

	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/jsmath"
)

// ECMAScript numeric semantics in inline Wasm, with the host imports only
// where an exact inline sequence would be long (pow) or rare (ToInt32 of
// NaN, ±Inf and |x| >= 2^63).

const (
	two32 = 1 << 32
	two52 = 1 << 52
	two63 = 1 << 63
)

// toInt32 pushes ECMAScript ToInt32(v) as an i32 (equally ToUint32's bits).
// For |x| < 2^63 truncation to i64 is exact and wrapping takes it modulo
// 2^32; NaN, ±Inf and larger magnitudes go to the to_int32_slow import.
func (e *funcEmitter) toInt32(v *ir.Value) {
	if v.Op == ir.OpConstNum {
		e.c.i32Const(ToInt32(v.Num))

		return
	}

	x := e.loc[v.ID]
	e.c.localGet(x)
	e.c.op(opF64Abs)
	e.c.f64Const(two63)
	e.c.op(opF64Lt)
	e.c.structured(opIf, tI32)
	e.c.localGet(x)
	e.c.fc(fcI64TruncSatF64S)
	e.c.op(opI32WrapI64, opElse)
	e.c.localGet(x)
	e.c.call(opCall, e.m.useHost(hostToInt32))
	e.c.end()
}

// operand returns a local holding v, first storing a constant into the
// given scratch local.
func (e *funcEmitter) operand(v *ir.Value, scratch uint32) uint32 {
	if v.Op == ir.OpConstNum {
		e.c.f64Const(v.Num)
		e.c.localSet(scratch)

		return scratch
	}

	return e.loc[v.ID]
}

// isUint32 reports whether x is an integer in [0, 2^32) without its sign
// bit set (so not -0).
func isUint32(x float64) bool {
	return !math.Signbit(x) && x < two32 && x == math.Trunc(x)
}

// mod pushes a % b. The fast path i32.rem_u is exact when a is an integer
// in [0, 2^32) other than -0 (whose remainder is -0) and b an integer in
// [1, 2^32); every other case runs the inline fmod. The fmod arm comes
// first: with the cold arm ahead of the hot one in the code, Cranelift
// keeps a surrounding loop's values in registers far better when the loop
// also holds an epoch-interruption check (BenchmarkAOTVsInterpreter's
// FloatMath100k: about 30% faster).
func (e *funcEmitter) mod(a, b *ir.Value) {
	aConst, bConst := a.Op == ir.OpConstNum, b.Op == ir.OpConstNum
	if aConst && bConst {
		e.c.f64Const(jsmath.Mod(a.Num, b.Num))

		return
	}

	aFast := !aConst || isUint32(a.Num)
	bFast := !bConst || (isUint32(b.Num) && b.Num >= 1)

	if !aFast || !bFast {
		e.fmod(a, b)

		return
	}

	if !aConst {
		// u32(a) converts back to a, and a's sign bit is clear.
		x := e.loc[a.ID]
		e.c.localGet(x)
		e.c.fc(fcI32TruncSatF64U)
		e.c.localTee(e.scratchI0)
		e.c.op(opF64ConvertI32U)
		e.c.localGet(x)
		e.c.op(opF64Eq)
		e.c.localGet(x)
		e.c.op(opI64ReinterpretF64)
		e.c.i64Const(0)
		e.c.op(opI64GeS, opI32And)
	}

	if !bConst {
		// u32(b) converts back to b, and b >= 1.
		y := e.loc[b.ID]
		e.c.localGet(y)
		e.c.fc(fcI32TruncSatF64U)
		e.c.localTee(e.scratchI1)
		e.c.op(opF64ConvertI32U)
		e.c.localGet(y)
		e.c.op(opF64Eq)
		e.c.localGet(y)
		e.c.f64Const(1)
		e.c.op(opF64Ge, opI32And)

		if !aConst {
			e.c.op(opI32And)
		}
	}

	e.c.op(opI32Eqz)
	e.c.structured(opIf, tF64)
	e.fmod(a, b)
	e.c.op(opElse)

	if aConst {
		e.c.i32Const(int32(uint32(a.Num)))
	} else {
		e.c.localGet(e.scratchI0)
	}

	if bConst {
		e.c.i32Const(int32(uint32(b.Num)))
	} else {
		e.c.localGet(e.scratchI1)
	}

	e.c.op(opI32RemU, opF64ConvertI32U)
	e.c.end()
}

// fmod pushes a % b for any operands with musl's fmod, the libm function
// QuickJS-NG computes % with (ported as jsmath.Mod), inline: special
// cases, then an exact shift-and-subtract remainder of the significands.
// It is inline rather than a host call for speed: a call anywhere in a
// loop, even on a path that never runs, makes Cranelift keep the loop's
// floating-point values in stack slots. Uses the i32 scratch locals for
// the exponents and the i64 ones for the significands.
func (e *funcEmitter) fmod(a, b *ir.Value) {
	c := e.c
	x, y := e.operand(a, e.scratchF0), e.operand(b, e.scratchF1)
	ux, uy, t := e.scratchL0, e.scratchL1, e.scratchL2
	ex, ey := e.scratchI0, e.scratchI1

	// ±0 with the sign of x (musl's 0*x), as the result.
	zero := func(depth uint32) {
		c.f64Const(0)
		c.localGet(x)
		c.op(opF64Copysign)
		c.br(depth)
	}

	c.structured(opBlock, tF64) // the result

	for _, v := range [2][3]uint32{{x, ux, ex}, {y, uy, ey}} {
		c.localGet(v[0])
		c.op(opI64ReinterpretF64)
		c.localTee(v[1])
		c.i64Const(52)
		c.op(opI64ShrU, opI32WrapI64)
		c.i32Const(0x7ff)
		c.op(opI32And)
		c.localSet(v[2])
	}

	// y is ±0 or NaN, or x is NaN or ±Inf: (x*y)/(x*y), a NaN.
	c.localGet(uy)
	c.i64Const(1)
	c.op(opI64Shl, opI64Eqz)
	c.localGet(y)
	c.localGet(y)
	c.op(opF64Ne, opI32Or)
	c.localGet(ex)
	c.i32Const(0x7ff)
	c.op(opI32Eq, opI32Or)
	c.structured(opIf, tVoid)
	c.localGet(x)
	c.localGet(y)
	c.op(opF64Mul)
	c.localGet(x)
	c.localGet(y)
	c.op(opF64Mul, opF64Div)
	c.br(1)
	c.end()

	// |x| == |y|: ±0; |x| < |y|: x.
	for _, cmp := range [2]byte{opI64Eq, opI64LtU} {
		for _, u := range [2]uint32{ux, uy} {
			c.localGet(u)
			c.i64Const(1)
			c.op(opI64Shl)
		}

		c.op(cmp)
		c.structured(opIf, tVoid)

		if cmp == opI64Eq {
			zero(1)
		} else {
			c.localGet(x)
			c.br(1)
		}

		c.end()
	}

	e.fmodSignificand(ux, ex)
	e.fmodSignificand(uy, ey)

	// One step of the long division: t = ux - uy; if t >= 0, the remainder
	// is ±0 when t == 0 and t otherwise. depth is the result's br depth
	// from inside the inner if.
	step := func(depth uint32) {
		c.localGet(ux)
		c.localGet(uy)
		c.op(opI64Sub)
		c.localTee(t)
		c.i64Const(0)
		c.op(opI64GeS)
		c.structured(opIf, tVoid)
		c.localGet(t)
		c.op(opI64Eqz)
		c.structured(opIf, tVoid)
		zero(depth)
		c.end()
		c.localGet(t)
		c.localSet(ux)
		c.end()
	}

	// for (; ex > ey; ex--) { step; ux <<= 1 }
	c.structured(opBlock, tVoid)
	c.structured(opLoop, tVoid)
	c.localGet(ex)
	c.localGet(ey)
	c.op(opI32GtS, opI32Eqz)
	c.brIf(1)
	step(4) // inner if, outer if, loop, block, result
	c.localGet(ux)
	c.i64Const(1)
	c.op(opI64Shl)
	c.localSet(ux)
	c.localGet(ex)
	c.i32Const(1)
	c.op(opI32Sub)
	c.localSet(ex)
	c.br(0)
	c.end()
	c.end()

	step(2) // inner if, outer if, result

	e.fmodResult(x)
	c.end()
}

// fmodSignificand turns the bits of an operand in u, with its exponent
// field in exp, into its significand with the implicit bit at bit 52. A
// subnormal's leading zeros below the exponent field, lz, make its
// exponent -lz.
func (e *funcEmitter) fmodSignificand(u, exp uint32) {
	c, t := e.c, e.scratchL2

	c.localGet(exp)
	c.op(opI32Eqz)
	c.structured(opIf, tVoid)
	c.localGet(u)
	c.i64Const(12)
	c.op(opI64Shl, opI64Clz)
	c.localSet(t)
	c.i32Const(0)
	c.localGet(t)
	c.op(opI32WrapI64, opI32Sub)
	c.localSet(exp)
	c.localGet(u)
	c.localGet(t)
	c.i64Const(1)
	c.op(opI64Add, opI64Shl)
	c.localSet(u)
	c.op(opElse)
	c.localGet(u)
	c.i64Const(1<<52 - 1)
	c.op(opI64And)
	c.i64Const(1 << 52)
	c.op(opI64Or)
	c.localSet(u)
	c.end()
}

// fmodResult pushes the remainder from its nonzero significand and
// exponent, with the sign of x.
func (e *funcEmitter) fmodResult(x uint32) {
	c, ux, ex, t := e.c, e.scratchL0, e.scratchI0, e.scratchL2

	// 0 < ux < 2^53: move its top bit to bit 52.
	c.localGet(ux)
	c.op(opI64Clz)
	c.i64Const(11)
	c.op(opI64Sub)
	c.localSet(t)
	c.localGet(ux)
	c.localGet(t)
	c.op(opI64Shl)
	c.localSet(ux)
	c.localGet(ex)
	c.localGet(t)
	c.op(opI32WrapI64, opI32Sub)
	c.localSet(ex)

	// A normal result takes ex as its exponent field; a subnormal one
	// (ex <= 0) shifts right by 1-ex, at most 52 as the result is nonzero.
	c.localGet(ex)
	c.i32Const(0)
	c.op(opI32GtS)
	c.structured(opIf, tI64)
	c.localGet(ux)
	c.i64Const(1 << 52)
	c.op(opI64Sub)
	c.localGet(ex)
	c.op(opI64ExtendI32U)
	c.i64Const(52)
	c.op(opI64Shl, opI64Or, opElse)
	c.localGet(ux)
	c.i32Const(1)
	c.localGet(ex)
	c.op(opI32Sub, opI64ExtendI32U, opI64ShrU)
	c.end()

	// The sign of x.
	c.localGet(x)
	c.op(opI64ReinterpretF64)
	c.i64Const(math.MinInt64)
	c.op(opI64And, opI64Or, opF64ReinterpretI64)
}

// mathUnary maps the MathFns that are one f64 instruction.
var mathUnary = [ir.NumMathFns]byte{
	ir.MathSqrt:  opF64Sqrt,
	ir.MathFloor: opF64Floor,
	ir.MathCeil:  opF64Ceil,
	ir.MathTrunc: opF64Trunc,
	ir.MathAbs:   opF64Abs,
}

// math lowers OpMath and stores the result.
func (e *funcEmitter) math(v *ir.Value) error {
	fn := ir.MathFn(v.Aux)
	args := v.Args

	switch {
	case mathUnary[fn] != 0:
		e.get(args[0])
		e.c.op(mathUnary[fn])
	case mathHostByFunc[fn] >= 0:
		e.args(args)

		if e.m.fastMath {
			if fk, ok := mathFastKind(fn); ok {
				e.c.call(opCall, e.m.useFastMath(fk))

				break
			}
		}

		e.c.call(opCall, e.m.useHost(mathHostByFunc[fn]))
	case fn == ir.MathMin || fn == ir.MathMax:
		// Wasm min/max propagate NaN and order -0 below +0, as JS does.
		op := opF64Min
		if fn == ir.MathMax {
			op = opF64Max
		}

		e.get(args[0])

		for _, a := range args[1:] {
			e.get(a)
			e.c.op(op)
		}
	default:
		if err := e.mathSpecial(fn, args); err != nil {
			return fmt.Errorf("v%d: %w", v.ID, err)
		}
	}

	e.set(v)

	return nil
}

func (e *funcEmitter) mathSpecial(fn ir.MathFn, args []*ir.Value) error {
	switch fn {
	case ir.MathRound:
		e.round(args[0])
	case ir.MathSign:
		// ±1 with x's sign unless x is ±0 or NaN (|x| > 0 is false).
		x := e.operand(args[0], e.scratchF0)
		e.c.localGet(x)
		e.c.op(opF64Abs)
		e.c.f64Const(0)
		e.c.op(opF64Gt)
		e.c.structured(opIf, tF64)
		e.c.f64Const(1)
		e.c.localGet(x)
		e.c.op(opF64Copysign, opElse)
		e.c.localGet(x)
		e.c.end()
	case ir.MathFround:
		e.get(args[0])
		e.c.op(opF32DemoteF64, opF64PromoteF32)
	case ir.MathImul:
		e.toInt32(args[0])
		e.toInt32(args[1])
		e.c.op(opI32Mul, opF64ConvertI32S)
	case ir.MathClz32:
		e.toInt32(args[0])
		e.c.op(opI32Clz, opF64ConvertI32U)
	case ir.MathIsNaN:
		e.get(args[0])
		e.get(args[0])
		e.c.op(opF64Ne)
	case ir.MathIsFinite:
		e.get(args[0])
		e.c.op(opF64Abs)
		e.c.f64Const(math.Inf(1))
		e.c.op(opF64Lt)
	default:
		return fmt.Errorf("%w: MathFn %d", errUnsupported, fn)
	}

	return nil
}

// round pushes ECMAScript Math.round(x):
//
//	!(|x| < 2^52) or x == ±0  → x (NaN, ±Inf, already integral, ±0)
//	-0.5 <= x < 0             → -0
//	otherwise                 → f = floor(x); f + (x - f >= 0.5)
//
// For |x| < 2^52, x - floor(x) is exact, so 0.49999999999999994 rounds
// to 0 and 2^52-0.5 to 2^52.
func (e *funcEmitter) round(arg *ir.Value) {
	x := e.operand(arg, e.scratchF0)
	f := e.scratchF1

	e.c.localGet(x)
	e.c.op(opF64Abs)
	e.c.f64Const(two52)
	e.c.op(opF64Lt)
	e.c.localGet(x)
	e.c.f64Const(0)
	e.c.op(opF64Ne, opI32And)
	e.c.structured(opIf, tF64)

	e.c.localGet(x)
	e.c.f64Const(0)
	e.c.op(opF64Lt)
	e.c.localGet(x)
	e.c.f64Const(-0.5)
	e.c.op(opF64Ge, opI32And)
	e.c.structured(opIf, tF64)
	e.c.f64Const(math.Copysign(0, -1))
	e.c.op(opElse)
	e.c.localGet(x)
	e.c.op(opF64Floor)
	e.c.localTee(f)
	e.c.f64Const(1)
	e.c.op(opF64Add)
	e.c.localGet(f)
	e.c.localGet(x)
	e.c.localGet(f)
	e.c.op(opF64Sub)
	e.c.f64Const(0.5)
	e.c.op(opF64Ge, opSelect)
	e.c.end()

	e.c.op(opElse)
	e.c.localGet(x)
	e.c.end()
}
