package irinterp

import (
	"math"
	"math/bits"

	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/jsmath"
)

// The JavaScript numeric semantics of the IR ops, written from the
// ECMAScript specification and the op comments in ir.go. Deliberately
// independent of the code generator's helpers.

var nan = math.NaN()

func b2f(b bool) float64 {
	if b {
		return 1
	}

	return 0
}

func trunc(x float64) float64 { return math.Trunc(x) }

// toUint32 is ECMAScript ToUint32: NaN and ±Inf give 0; otherwise the
// truncated value modulo 2^32. It works on the binary representation, so
// it is exact for every float64 and never converts an out-of-range float
// to an integer.
func toUint32(x float64) uint32 {
	if math.IsNaN(x) || math.IsInf(x, 0) {
		return 0
	}

	t := math.Abs(math.Trunc(x))

	var r uint32

	if t < 1<<63 {
		r = uint32(uint64(t))
	} else {
		// t = mant * 2^exp with exp >= 11; the low 32 bits of mant << exp.
		b := math.Float64bits(t)
		exp := int(b>>52&0x7ff) - 1075
		mant := b&(1<<52-1) | 1<<52

		if exp < 32 {
			r = uint32(mant << uint(exp))
		}
	}

	if x < 0 {
		r = -r
	}

	return r
}

// toInt32 is ECMAScript ToInt32.
func toInt32(x float64) int32 { return int32(toUint32(x)) }

// jsMod is ECMAScript a % b on numbers.
func jsMod(a, b float64) float64 {
	switch {
	case math.IsNaN(a) || math.IsInf(a, 0) || math.IsNaN(b) || b == 0:
		return nan
	case math.IsInf(b, 0) || a == 0:
		return a
	default:
		return jsmath.Mod(a, b) // exact; sign of a
	}
}

// jsPow is ECMAScript Number::exponentiate (a ** b, Math.pow).
func jsPow(a, b float64) float64 {
	switch {
	case math.IsNaN(b):
		return nan
	case b == 0:
		return 1
	case math.Abs(a) == 1 && math.IsInf(b, 0):
		return nan
	default:
		return jsmath.Pow(a, b)
	}
}

// jsRound is Math.round: the integer closest to x, ties toward +Inf; -0
// for x in [-0.5, -0].
func jsRound(x float64) float64 {
	switch {
	case math.IsNaN(x) || math.IsInf(x, 0) || x == 0:
		return x
	case x > 0 && x < 0.5:
		return 0
	case x < 0 && x >= -0.5:
		return math.Copysign(0, -1)
	case math.Abs(x) >= 1<<52:
		return x // already an integer
	}

	f := math.Floor(x)
	if x-f >= 0.5 { // exact: x and f are within 1 and |x| >= 0.5
		f++
	}

	return f
}

func jsSign(x float64) float64 {
	switch {
	case math.IsNaN(x) || x == 0:
		return x
	case x > 0:
		return 1
	default:
		return -1
	}
}

// jsMin is ECMAScript Math.min of two numbers: NaN wins, -0 < +0.
func jsMin(a, b float64) float64 {
	switch {
	case math.IsNaN(a) || math.IsNaN(b):
		return nan
	case a == b:
		if math.Signbit(a) {
			return a
		}

		return b
	case a < b:
		return a
	default:
		return b
	}
}

// jsMax is ECMAScript Math.max of two numbers: NaN wins, +0 > -0.
func jsMax(a, b float64) float64 {
	switch {
	case math.IsNaN(a) || math.IsNaN(b):
		return nan
	case a == b:
		if math.Signbit(a) {
			return b
		}

		return a
	case a > b:
		return a
	default:
		return b
	}
}

// toUint8Clamp is ECMAScript ToUint8Clamp: NaN → 0, clamp to [0, 255],
// round half to even.
func toUint8Clamp(x float64) uint8 {
	switch {
	case !(x > 0): // NaN, ±0, negative
		return 0
	case x >= 255:
		return 255
	}

	f := math.Floor(x) // in [0, 254]
	switch {
	case x > f+0.5:
		return uint8(f) + 1
	case x < f+0.5 || uint8(f)%2 == 0:
		return uint8(f)
	default:
		return uint8(f) + 1
	}
}

// index converts x to an array index: valid iff x is an integer value
// (-0 is 0) with 0 <= x < n.
func index(x float64, n int) (int, bool) {
	if !(x >= 0) || x >= float64(n) || math.Trunc(x) != x {
		return 0, false
	}

	return int(x), true
}

var unaryOps = [ir.NumOps]func(float64) float64{
	ir.OpNeg:       func(a float64) float64 { return -a },
	ir.OpBitNot:    func(a float64) float64 { return float64(^toInt32(a)) },
	ir.OpNot:       func(a float64) float64 { return b2f(a == 0) },
	ir.OpToBool:    func(a float64) float64 { return b2f(a != 0 && !math.IsNaN(a)) },
	ir.OpBoolToNum: func(a float64) float64 { return a },
}

var binaryOps = [ir.NumOps]func(a, b float64) float64{
	ir.OpAdd:    func(a, b float64) float64 { return a + b },
	ir.OpSub:    func(a, b float64) float64 { return a - b },
	ir.OpMul:    func(a, b float64) float64 { return float64(a * b) },
	ir.OpDiv:    func(a, b float64) float64 { return a / b },
	ir.OpMod:    jsMod,
	ir.OpPow:    jsPow,
	ir.OpAnd:    func(a, b float64) float64 { return float64(toInt32(a) & toInt32(b)) },
	ir.OpOr:     func(a, b float64) float64 { return float64(toInt32(a) | toInt32(b)) },
	ir.OpXor:    func(a, b float64) float64 { return float64(toInt32(a) ^ toInt32(b)) },
	ir.OpShl:    func(a, b float64) float64 { return float64(toInt32(a) << (toUint32(b) & 31)) },
	ir.OpSar:    func(a, b float64) float64 { return float64(toInt32(a) >> (toUint32(b) & 31)) },
	ir.OpShr:    func(a, b float64) float64 { return float64(toUint32(a) >> (toUint32(b) & 31)) },
	ir.OpLt:     func(a, b float64) float64 { return b2f(a < b) },
	ir.OpLe:     func(a, b float64) float64 { return b2f(a <= b) },
	ir.OpGt:     func(a, b float64) float64 { return b2f(a > b) },
	ir.OpGe:     func(a, b float64) float64 { return b2f(a >= b) },
	ir.OpEq:     func(a, b float64) float64 { return b2f(a == b) },
	ir.OpNe:     func(a, b float64) float64 { return b2f(a != b) },
	ir.OpBoolEq: func(a, b float64) float64 { return b2f(a == b) },
	ir.OpBoolNe: func(a, b float64) float64 { return b2f(a != b) },
}

// Math builtins. Transcendentals use Go's math package, like the host
// imports of the generated code.
var mathUnary = [ir.NumMathFns]func(float64) float64{
	ir.MathSqrt:     math.Sqrt,
	ir.MathFloor:    math.Floor,
	ir.MathCeil:     math.Ceil,
	ir.MathTrunc:    math.Trunc,
	ir.MathAbs:      math.Abs,
	ir.MathRound:    jsRound,
	ir.MathSign:     jsSign,
	ir.MathFround:   func(x float64) float64 { return float64(float32(x)) },
	ir.MathClz32:    func(x float64) float64 { return float64(bits.LeadingZeros32(toUint32(x))) },
	ir.MathIsNaN:    func(x float64) float64 { return b2f(math.IsNaN(x)) },
	ir.MathIsFinite: func(x float64) float64 { return b2f(!math.IsNaN(x) && !math.IsInf(x, 0)) },
	ir.MathSin:      jsmath.Sin,
	ir.MathCos:      jsmath.Cos,
	ir.MathTan:      jsmath.Tan,
	ir.MathAsin:     jsmath.Asin,
	ir.MathAcos:     jsmath.Acos,
	ir.MathAtan:     jsmath.Atan,
	ir.MathExp:      jsmath.Exp,
	ir.MathLog:      jsmath.Log,
	ir.MathLog2:     jsmath.Log2,
	ir.MathLog10:    jsmath.Log10,
	ir.MathCbrt:     jsmath.Cbrt,
}

var mathBinary = [ir.NumMathFns]func(a, b float64) float64{
	ir.MathMin:   jsMin,
	ir.MathMax:   jsMax,
	ir.MathImul:  func(a, b float64) float64 { return float64(toInt32(a) * toInt32(b)) },
	ir.MathAtan2: jsmath.Atan2,
	ir.MathHypot: jsmath.Hypot,
}

// evalMath applies fn to args; min and max fold left over any arity.
func evalMath(fn ir.MathFn, vals []slot, args []*ir.Value) float64 {
	if f := mathUnary[fn]; f != nil {
		return f(vals[args[0].ID].num)
	}

	f := mathBinary[fn]
	acc := vals[args[0].ID].num

	for _, a := range args[1:] {
		acc = f(acc, vals[a.ID].num)
	}

	return acc
}
