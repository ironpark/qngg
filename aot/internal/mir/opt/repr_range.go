package opt

import (
	"math"
	"math/bits"

	"github.com/ironpark/qngg/aot/internal/mir"
)

// Value ranges of a fast version's int32s (baseline's loop versions do
// the same): +, - and * of operands whose ranges keep the exact result
// an int32, and that cannot make -0, need no exactness guard. The ranges
// come from constants and the bitwise ops that bound their results (a
// mask, a shift); anything else spans the int32s.

type i32Range struct{ lo, hi int64 }

var fullRange = i32Range{math.MinInt32, math.MaxInt32}

func (g i32Range) fits() bool { return g.lo >= math.MinInt32 && g.hi <= math.MaxInt32 }

// rangeOf returns the range of int32 x.
func (r *rewriter) rangeOf(x *mir.Value) i32Range {
	if g, ok := r.ranges[x]; ok {
		return g
	}

	r.ranges[x] = fullRange // cycles through phis span the int32s
	g := r.computeRange(x)
	r.ranges[x] = g

	return g
}

func (r *rewriter) computeRange(x *mir.Value) i32Range {
	switch x.Op {
	case mir.OpUnboxInt32:
		return r.taggedRange(x.Args[0], 0)
	case mir.OpArrayCount:
		return i32Range{0, math.MaxInt32}
	case mir.OpI32Arith:
		a, b := r.rangeOf(x.Args[0]), r.rangeOf(x.Args[1])

		switch op := mir.BinaryOp(x.Aux); op {
		case mir.BinAdd, mir.BinSub, mir.BinMul:
			if g := arithRange(op, a, b); g.fits() {
				return g
			}
		case mir.BinAnd:
			switch {
			case a.lo >= 0 && b.lo >= 0:
				return i32Range{0, min(a.hi, b.hi)}
			case a.lo >= 0:
				return i32Range{0, a.hi}
			case b.lo >= 0:
				return i32Range{0, b.hi}
			}
		case mir.BinOr, mir.BinXor:
			if a.lo >= 0 && b.lo >= 0 {
				return i32Range{0, int64(1)<<bits.Len64(uint64(max(a.hi, b.hi))) - 1}
			}
		case mir.BinSar:
			if b.lo == b.hi {
				k := b.lo & 31

				return i32Range{a.lo >> k, a.hi >> k}
			}
		case mir.BinShl:
			if b.lo == b.hi {
				if g := (i32Range{a.lo << (b.lo & 31), a.hi << (b.lo & 31)}); g.fits() {
					return g
				}
			}
		default:
		}
	default:
	}

	return fullRange
}

// taggedRange returns the range of a tagged int32 defined before the
// loop: a constant, or a bitwise op of one.
func (r *rewriter) taggedRange(x *mir.Value, depth int) i32Range {
	if x.Type&^mir.TInt32 != 0 || depth > 8 {
		return fullRange
	}

	switch x.Op {
	case mir.OpConstInt32:
		return i32Range{x.Aux, x.Aux}
	case mir.OpAssume:
		return r.taggedRange(x.Args[0], depth+1)
	case mir.OpBinary:
		a, b := r.taggedRange(x.Args[0], depth+1), r.taggedRange(x.Args[1], depth+1)

		switch mir.BinaryOp(x.Aux) {
		case mir.BinAnd:
			switch {
			case a.lo >= 0 && b.lo >= 0:
				return i32Range{0, min(a.hi, b.hi)}
			case a.lo >= 0:
				return i32Range{0, a.hi}
			case b.lo >= 0:
				return i32Range{0, b.hi}
			}
		case mir.BinSar:
			if b.lo == b.hi {
				k := b.lo & 31

				return i32Range{a.lo >> k, a.hi >> k}
			}
		case mir.BinShr:
			if b.lo == b.hi && b.lo&31 != 0 {
				return i32Range{0, math.MaxUint32 >> (b.lo & 31)}
			}
		default:
		}
	default:
	}

	return fullRange
}

// arithRange is the range of the exact results of op on a and b.
func arithRange(op mir.BinaryOp, a, b i32Range) i32Range {
	switch op {
	case mir.BinAdd:
		return i32Range{a.lo + b.lo, a.hi + b.hi}
	case mir.BinSub:
		return i32Range{a.lo - b.hi, a.hi - b.lo}
	default:
		p := [4]int64{a.lo * b.lo, a.lo * b.hi, a.hi * b.lo, a.hi * b.hi}

		return i32Range{min(p[0], p[1], p[2], p[3]), max(p[0], p[1], p[2], p[3])}
	}
}

// exactness returns the check on int32s x and y that x op y needs: none
// when their ranges keep the exact result an int32 that is not -0;
// OpI32MulZeroOK (Aux mulZeroOne when the first operand, which the
// rewriter swaps in, is known not negative) when only -0 is possible;
// else OpI32ArithOK (overflow, and -0 for a multiplication).
func (r *rewriter) exactness(op mir.BinaryOp, x, y *mir.Value) (chk mir.Op, aux int64, swap, ok bool) {
	a, b := r.rangeOf(x), r.rangeOf(y)
	if !arithRange(op, a, b).fits() {
		return mir.OpI32ArithOK, int64(op), false, true
	}

	// -0: a zero product with a negative operand.
	zero := func(g i32Range) bool { return g.lo <= 0 && g.hi >= 0 }

	if op != mir.BinMul || (!zero(a) || b.lo >= 0) && (!zero(b) || a.lo >= 0) {
		return 0, 0, false, false
	}

	switch {
	case a.lo >= 0:
		return mir.OpI32MulZeroOK, mulZeroOne, false, true
	case b.lo >= 0:
		return mir.OpI32MulZeroOK, mulZeroOne, true, true
	default:
		return mir.OpI32MulZeroOK, 0, false, true
	}
}

// mulZeroOne is OpI32MulZeroOK's Aux when Args[0] is not negative: the
// product is -0 when it is 0 and Args[1] is negative (baseline's
// i32ProofMulANonNeg; Crypto's am3 multiplies by masked digits).
const mulZeroOne = 1
