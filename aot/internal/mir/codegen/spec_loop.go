package codegen

import (
	"fmt"

	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/wasmenc"
)

// Lowering of the int32, number and range ops of O2's versioned loops
// (package mir/opt, loop*.go and repr.go). They compute values only:
// the guards that use the OK conditions are TermBranches to deopt blocks
// or, at a loop's entry, to its generic version.

// isLoopOp reports whether loopInst lowers op.
func isLoopOp(op mir.Op) bool {
	return op >= mir.OpI32Arith && op <= mir.OpNumToInt32
}

// loopInst lowers one loop op.
func (g *gen) loopInst(v *mir.Value) error {
	c := g.c
	a := v.Args

	switch v.Op {
	case mir.OpI32Arith:
		g.get(a[0])
		g.get(a[1])
		g.op(i32ArithOpcode(mir.BinaryOp(v.Aux)))
		g.set(v)
	case mir.OpI32ArithOK:
		g.i32ArithOK(v)
	case mir.OpI32NegOK:
		g.get(a[0])
		c.I32Const(0)
		g.op(wasmenc.OpI32Ne)
		g.get(a[0])
		c.I32Const(-1 << 31)
		g.op(wasmenc.OpI32Ne, wasmenc.OpI32And)
		g.set(v)
	case mir.OpI32MulZeroOK:
		// Aux 1 (a >= 0): !(a == 0 & b < 0); else
		// !((a == 0 | b == 0) & (a | b) < 0).
		g.get(a[0])
		g.op(wasmenc.OpI32Eqz)

		if v.Aux == 0 {
			g.get(a[1])
			g.op(wasmenc.OpI32Eqz, wasmenc.OpI32Or)
			g.get(a[0])
			g.get(a[1])
			g.op(wasmenc.OpI32Or)
		} else {
			g.get(a[1])
		}

		c.I32Const(0)
		g.op(wasmenc.OpI32LtS, wasmenc.OpI32And, wasmenc.OpI32Eqz)
		g.set(v)
	case mir.OpNumToInt32:
		if !isNum(a[0]) {
			return fmt.Errorf("%w: %v of a non-number", ErrUnsupported, v)
		}

		g.numToInt32(a[0])
		g.set(v)
	case mir.OpI32Cmp:
		g.get(a[0])
		g.get(a[1])
		g.op(intRelOp(compareOpcodes[v.Aux]))
		g.set(v)
	case mir.OpBoxDouble:
		g.get(a[0])
		c.LocalSet(g.fx.f0)
		g.boxF64(g.fx.f0)
		g.set(v)
	case mir.OpF64Cmp:
		g.get(a[0])
		g.get(a[1])
		g.op(floatCmpOp(compareOpcodes[v.Aux]))
		g.set(v)
	case mir.OpF64Arith:
		g.get(a[0])
		g.get(a[1])

		switch mir.BinaryOp(v.Aux) {
		case mir.BinAdd:
			g.op(wasmenc.OpF64Add)
		case mir.BinSub:
			g.op(wasmenc.OpF64Sub)
		case mir.BinMul:
			g.op(wasmenc.OpF64Mul)
		case mir.BinDiv:
			g.op(wasmenc.OpF64Div)
		default:
			return fmt.Errorf("%w: invalid f64 arithmetic %v", ErrUnsupported, v)
		}

		g.set(v)
	case mir.OpNumArith:
		if !isNum(a[0]) || !isNum(a[1]) {
			return fmt.Errorf("%w: %v of non-numbers", ErrUnsupported, v)
		}

		if op := mir.BinaryOp(v.Aux); op == mir.BinDiv {
			g.divOp(v)
		} else {
			g.arith(v, op)
		}
	case mir.OpNumCmp:
		if !isNum(a[0]) || !isNum(a[1]) {
			return fmt.Errorf("%w: %v of non-numbers", ErrUnsupported, v)
		}

		g.compareI32(v)
		g.set(v)
	case mir.OpIndexOK:
		g.get(a[0])
		g.get(a[1])
		g.op(wasmenc.OpI32LtU)
		g.set(v)
	case mir.OpLoopRangeOK:
		g.loopRangeOK(v)
	default:
		g.arrayInst(v)
	}

	return nil
}

func i32ArithOpcode(op mir.BinaryOp) byte {
	switch op {
	case mir.BinAdd:
		return wasmenc.OpI32Add
	case mir.BinSub:
		return wasmenc.OpI32Sub
	case mir.BinMul:
		return wasmenc.OpI32Mul
	case mir.BinAnd:
		return wasmenc.OpI32And
	case mir.BinOr:
		return wasmenc.OpI32Or
	case mir.BinXor:
		return wasmenc.OpI32Xor
	case mir.BinShl:
		return wasmenc.OpI32Shl // wasm masks the count by 31, as JS
	default:
		return wasmenc.OpI32ShrS
	}
}

// i32ArithOK computes in int64 and checks the result is an int32 (for *,
// also that it is not -0: a zero product with a negative operand).
func (g *gen) i32ArithOK(v *mir.Value) {
	c := g.c
	a, b := v.Args[0], v.Args[1]

	g.get(a)
	g.op(wasmenc.OpI64ExtendI32S)
	g.get(b)
	g.op(wasmenc.OpI64ExtendI32S)

	switch mir.BinaryOp(v.Aux) {
	case mir.BinAdd:
		g.op(wasmenc.OpI64Add)
	case mir.BinSub:
		g.op(wasmenc.OpI64Sub)
	default:
		g.op(wasmenc.OpI64Mul)
	}

	c.LocalTee(g.fx.l0)
	c.LocalGet(g.fx.l0)
	g.op(wasmenc.OpI32WrapI64, wasmenc.OpI64ExtendI32S, wasmenc.OpI64Eq)

	if mir.BinaryOp(v.Aux) == mir.BinMul {
		// ok && !(product == 0 && (a|b) < 0)
		c.LocalGet(g.fx.l0)
		g.op(wasmenc.OpI64Eqz)
		g.get(a)
		g.get(b)
		g.op(wasmenc.OpI32Or)
		c.I32Const(0)
		g.op(wasmenc.OpI32LtS, wasmenc.OpI32And, wasmenc.OpI32Eqz, wasmenc.OpI32And)
	}

	g.set(v)
}

// loopRangeOK lowers OpLoopRangeOK in int64: the trip count T of the
// loop, then the first and last index of the induction variable q
// against the count.
func (g *gen) loopRangeOK(v *mir.Value) {
	c := g.c
	a := v.Args
	r := mir.UnpackLoopRange(v.Aux)

	// s = p0 + C, b = bound; T = b - s (+1) up, s - b (+1) down.
	up := r.Step > 0
	incl := r.Cmp == mir.CmpLte || r.Cmp == mir.CmpGte

	pushS := func() {
		g.get(a[0])
		g.op(wasmenc.OpI64ExtendI32S)
		c.I64Const(int64(r.C))
		g.op(wasmenc.OpI64Add)
	}
	pushB := func() {
		g.get(a[1])
		g.op(wasmenc.OpI64ExtendI32S)
	}

	if up {
		pushB()
		pushS()
	} else {
		pushS()
		pushB()
	}

	g.op(wasmenc.OpI64Sub)

	if incl {
		c.I64Const(1)
		g.op(wasmenc.OpI64Add)
	}

	c.LocalTee(g.tmpL0)
	c.I64Const(0)
	g.op(wasmenc.OpI64LeS)
	g.ifType(wasmenc.TypeI32)
	c.I32Const(1)
	c.Else()

	// first = q0 (fx.l0), last = q0 + QStep*(T-1) (tmpL1).
	g.get(a[2])
	g.op(wasmenc.OpI64ExtendI32S)
	c.LocalTee(g.fx.l0)
	c.LocalGet(g.tmpL0)
	c.I64Const(1)
	g.op(wasmenc.OpI64Sub)
	c.I64Const(int64(r.QStep))
	g.op(wasmenc.OpI64Mul, wasmenc.OpI64Add)
	c.LocalSet(g.tmpL1)

	lo, hi := g.fx.l0, g.tmpL1
	if r.QStep < 0 {
		lo, hi = hi, lo
	}

	c.LocalGet(lo)
	c.I64Const(int64(r.DMin))
	g.op(wasmenc.OpI64Add)
	c.I64Const(0)
	g.op(wasmenc.OpI64GeS)
	c.LocalGet(hi)
	c.I64Const(int64(r.DMax))
	g.op(wasmenc.OpI64Add)
	g.get(a[3])
	g.op(wasmenc.OpI64ExtendI32U, wasmenc.OpI64LtS, wasmenc.OpI32And)
	g.end()
	g.set(v)
}

// numToInt32 pushes ToInt32 of number x without a slow path: an int32 as
// is; a float64 truncated, reduced modulo 2^32 exactly (t - floor(t /
// 2^32) * 2^32 is exact for an integral t) and wrapped. NaN and the
// infinities reduce to NaN, which the saturating truncation makes 0.
func (g *gen) numToInt32(x *mir.Value) {
	c := g.c

	if isInt(x) {
		g.int32Of(x)

		return
	}

	g.isIntTag(x)
	g.iff(wasmenc.TypeI32)
	g.int32Of(x)
	g.elseArm()
	g.floatBits(x)
	g.op(wasmenc.OpF64Trunc)
	c.LocalTee(g.fx.f0)
	c.LocalGet(g.fx.f0)
	c.F64Const(1.0 / 4294967296.0)
	g.op(wasmenc.OpF64Mul, wasmenc.OpF64Floor)
	c.F64Const(4294967296.0)
	g.op(wasmenc.OpF64Mul, wasmenc.OpF64Sub)
	c.FC(wasmenc.FCI64TruncSatF64S)
	g.op(wasmenc.OpI32WrapI64)
	g.end()
}
