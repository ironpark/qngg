package codegen

import (
	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmenc"
)

// Arithmetic, bitwise and comparison fast paths: baseline's emitAddSub,
// emitMul, emitDiv, emitMod, emitBitOp, emitCmpBoolI32, emitNeg, emitPlus,
// emitIncDec, emitPostIncDec, emitBitNot and emitToBoolConsuming on tagged
// values, with the same results (int32 overflow to float64, -0, NaN,
// js_number normalization for / only).

// bitFastF64Limit bounds the float64s whose ToInt32 the bitwise fast path
// computes with a truncation (baseline's: |d| < 2^52).
const bitFastF64Limit = 4503599627370496.0

// fastBinary lowers OpBinary; pow has no fast path.
func (g *gen) fastBinary(_ *mir.Block, _ int, v *mir.Value) bool {
	switch op := mir.BinaryOp(v.Aux); op {
	case mir.BinAdd, mir.BinSub, mir.BinMul:
		g.arith(v, op)
	case mir.BinDiv:
		g.divOp(v)
	case mir.BinMod:
		g.modOp(v)
	case mir.BinShl, mir.BinSar, mir.BinShr, mir.BinAnd, mir.BinOr, mir.BinXor:
		g.bitOp(v, op)
	default:
		return false
	}

	return true
}

// binarySlow calls the binary helper (operands consumed, as the op).
func (g *gen) binarySlow(v *mir.Value) {
	a, b := v.Args[0], v.Args[1]
	op := mir.BinaryOp(v.Aux)

	if op == mir.BinAdd {
		g.valueCall(v, rtabi.Add, consAll, func() { g.get(a); g.get(b) })

		return
	}

	imp := rtabi.BinaryArith
	if op >= mir.BinShl {
		imp = rtabi.BinaryBit
	}

	g.valueCall(v, imp, consAll, func() {
		g.c.I32Const(int32(binaryOpcodes[op]))
		g.get(a)
		g.get(b)
	})
}

// arith lowers +, - and *: int32 operands in int64 (overflow boxes a
// float64; * of a zero result with a negative operand is -0), numbers in
// f64 (boxed as float64), anything else through the helper.
func (g *gen) arith(v *mir.Value, op mir.BinaryOp) {
	a, b := v.Args[0], v.Args[1]

	intPath := func() {
		c := g.c
		g.int32Of(a)
		c.LocalTee(g.fx.i1)
		g.op(wasmenc.OpI64ExtendI32S)
		g.int32Of(b)
		c.LocalTee(g.fx.i2)
		g.op(wasmenc.OpI64ExtendI32S)

		switch op {
		case mir.BinAdd:
			g.op(wasmenc.OpI64Add)
		case mir.BinSub:
			g.op(wasmenc.OpI64Sub)
		default:
			g.op(wasmenc.OpI64Mul)
		}

		c.LocalSet(g.fx.l0)

		if op != mir.BinMul {
			g.boxInt64(g.fx.l0)

			return
		}

		// -0: a zero product with a negative operand.
		c.LocalGet(g.fx.l0)
		g.op(wasmenc.OpI64Eqz)
		c.LocalGet(g.fx.i1)
		c.LocalGet(g.fx.i2)
		g.op(wasmenc.OpI32Or)
		c.I32Const(0)
		g.op(wasmenc.OpI32LtS, wasmenc.OpI32And)
		c.If(wasmenc.TypeI64)
		c.U64Const(rtabi.JSNegZero)
		c.Else()
		g.boxInt64(g.fx.l0)
		c.End()
	}

	floatOp := func() {
		switch op {
		case mir.BinAdd:
			g.op(wasmenc.OpF64Add)
		case mir.BinSub:
			g.op(wasmenc.OpF64Sub)
		default:
			g.op(wasmenc.OpF64Mul)
		}
	}

	if isInt(a) && isInt(b) {
		intPath()
		g.set(v)

		return
	}

	if isNum(a) && isNum(b) {
		g.bothIntTag(a, b)
		g.iff(wasmenc.TypeI64)
		intPath()
		g.elseArm()
		g.f64Of(a)
		g.f64Of(b)
		floatOp()
		g.c.LocalSet(g.fx.f0)
		g.boxF64(g.fx.f0)
		g.end()
		g.set(v)

		return
	}

	done := g.blk(wasmenc.TypeVoid)
	slow := g.blk(wasmenc.TypeVoid)

	g.bothIntTag(a, b)
	g.iff(wasmenc.TypeVoid)
	intPath()
	g.set(v)
	g.br(done)
	g.end()

	g.f64OrSlow(a, g.fx.f0, slow)
	g.f64OrSlow(b, g.fx.f1, slow)
	g.c.LocalGet(g.fx.f0)
	g.c.LocalGet(g.fx.f1)
	floatOp()
	g.c.LocalSet(g.fx.f0)
	g.boxF64(g.fx.f0)
	g.set(v)
	g.br(done)
	g.end() // slow

	g.binarySlow(v)
	g.end() // done
}

// divOp lowers /: numbers in f64, the quotient normalized as js_number.
func (g *gen) divOp(v *mir.Value) {
	a, b := v.Args[0], v.Args[1]

	quotient := func() {
		g.c.LocalGet(g.fx.f0)
		g.c.LocalGet(g.fx.f1)
		g.op(wasmenc.OpF64Div)
		g.c.LocalSet(g.fx.f0)
		g.boxNumberF64(g.fx.f0)
		g.set(v)
	}

	if isNum(a) && isNum(b) {
		g.f64Of(a)
		g.c.LocalSet(g.fx.f0)
		g.f64Of(b)
		g.c.LocalSet(g.fx.f1)
		quotient()

		return
	}

	done := g.blk(wasmenc.TypeVoid)
	slow := g.blk(wasmenc.TypeVoid)

	g.f64OrSlow(a, g.fx.f0, slow)
	g.f64OrSlow(b, g.fx.f1, slow)
	quotient()
	g.br(done)
	g.end() // slow

	g.binarySlow(v)
	g.end() // done
}

// modOp lowers %: int32 operands with a >= 0 and b > 0 inline (no -0, no
// division by zero, no INT32_MIN % -1), everything else through the
// helper, as baseline.
func (g *gen) modOp(v *mir.Value) {
	a, b := v.Args[0], v.Args[1]
	c := g.c

	done := g.blk(wasmenc.TypeVoid)
	slow := g.blk(wasmenc.TypeVoid)

	if !isInt(a) || !isInt(b) {
		g.bothIntTag(a, b)
		g.op(wasmenc.OpI32Eqz)
		g.brIf(slow)
	}

	g.int32Of(a)
	c.LocalTee(g.fx.i1)
	c.I32Const(0)
	g.op(wasmenc.OpI32GeS)
	g.int32Of(b)
	c.LocalTee(g.fx.i2)
	c.I32Const(0)
	g.op(wasmenc.OpI32GtS, wasmenc.OpI32And)
	g.op(wasmenc.OpI32Eqz)
	g.brIf(slow)
	c.LocalGet(g.fx.i1)
	c.LocalGet(g.fx.i2)
	g.op(wasmenc.OpI32RemS, wasmenc.OpI64ExtendI32U)
	g.set(v)
	g.br(done)
	g.end() // slow

	g.binarySlow(v)
	g.end() // done
}

// bitOpI32 applies op to the two i32s on the stack and pushes the boxed
// result (>>> may need a float64).
func (g *gen) bitOpI32(op mir.BinaryOp) {
	switch op {
	case mir.BinShl:
		g.op(wasmenc.OpI32Shl)
	case mir.BinSar:
		g.op(wasmenc.OpI32ShrS)
	case mir.BinAnd:
		g.op(wasmenc.OpI32And)
	case mir.BinOr:
		g.op(wasmenc.OpI32Or)
	case mir.BinXor:
		g.op(wasmenc.OpI32Xor)
	case mir.BinShr:
		g.op(wasmenc.OpI32ShrU)
		g.c.LocalSet(g.fx.i0)
		g.boxUint32(g.fx.i0)

		return
	default:
	}

	g.op(wasmenc.OpI64ExtendI32U)
}

// int32OrSlow sets dst to ToInt32(v) for a number v, branching to label
// slow for a float64 that is NaN, infinite or of magnitude 2^52 or more
// (baseline's emitNumberToInt32OrSlow).
func (g *gen) int32OrSlow(v *mir.Value, dst uint32, slow int) {
	c := g.c

	if isInt(v) {
		g.int32Of(v)
		c.LocalSet(dst)

		return
	}

	g.isIntTag(v)
	g.iff(wasmenc.TypeI32)
	g.int32Of(v)
	g.elseArm()
	g.floatBits(v)
	c.LocalTee(g.fx.f0)
	g.op(wasmenc.OpF64Abs)
	c.F64Const(bitFastF64Limit)
	g.op(wasmenc.OpF64Lt, wasmenc.OpI32Eqz)
	g.brIf(slow)
	c.LocalGet(g.fx.f0)
	c.FC(wasmenc.FCI64TruncSatF64S)
	g.op(wasmenc.OpI32WrapI64)
	g.end()
	c.LocalSet(dst)
}

// bitOp lowers the bitwise operators: int32 operands directly, numbers
// through ToInt32, anything else through the helper.
func (g *gen) bitOp(v *mir.Value, op mir.BinaryOp) {
	a, b := v.Args[0], v.Args[1]

	if isInt(a) && isInt(b) {
		g.int32Of(a)
		g.int32Of(b)
		g.bitOpI32(op)
		g.set(v)

		return
	}

	done := g.blk(wasmenc.TypeVoid)
	slow := g.blk(wasmenc.TypeVoid)

	if !isNum(a) || !isNum(b) {
		switch {
		case isNum(a):
			g.isNumTag(b)
		case isNum(b):
			g.isNumTag(a)
		default:
			g.isNumTag(a)
			g.isNumTag(b)
			g.op(wasmenc.OpI32And)
		}

		g.op(wasmenc.OpI32Eqz)
		g.brIf(slow)
	}

	g.int32OrSlow(a, g.fx.i1, slow)
	g.int32OrSlow(b, g.fx.i2, slow)
	g.c.LocalGet(g.fx.i1)
	g.c.LocalGet(g.fx.i2)
	g.bitOpI32(op)
	g.set(v)
	g.br(done)
	g.end() // slow

	g.binarySlow(v)
	g.end() // done
}

// cmpOpcode is the bytecode opcode of a comparison (the Cmp helper's).
func cmpOpcode(v *mir.Value) qjsbc.Op {
	if v.Op == mir.OpStrictEq {
		if v.Aux != 0 {
			return qjsbc.OpStrictNeq
		}

		return qjsbc.OpStrictEq
	}

	return compareOpcodes[v.Aux]
}

func intRelOp(op qjsbc.Op) byte {
	switch op {
	case qjsbc.OpLt:
		return wasmenc.OpI32LtS
	case qjsbc.OpLte:
		return wasmenc.OpI32LeS
	case qjsbc.OpGt:
		return wasmenc.OpI32GtS
	case qjsbc.OpGte:
		return wasmenc.OpI32GeS
	case qjsbc.OpEq, qjsbc.OpStrictEq:
		return wasmenc.OpI32Eq
	default:
		return wasmenc.OpI32Ne
	}
}

func floatCmpOp(op qjsbc.Op) byte {
	switch op {
	case qjsbc.OpLt:
		return wasmenc.OpF64Lt
	case qjsbc.OpLte:
		return wasmenc.OpF64Le
	case qjsbc.OpGt:
		return wasmenc.OpF64Gt
	case qjsbc.OpGte:
		return wasmenc.OpF64Ge
	case qjsbc.OpEq, qjsbc.OpStrictEq:
		return wasmenc.OpF64Eq
	default:
		return wasmenc.OpF64Ne
	}
}

func isEqOp(op qjsbc.Op) bool {
	return op == qjsbc.OpEq || op == qjsbc.OpNeq || op == qjsbc.OpStrictEq || op == qjsbc.OpStrictNeq
}

func isPositiveEq(op qjsbc.Op) bool { return op == qjsbc.OpEq || op == qjsbc.OpStrictEq }

// fastCompare lowers a comparison (OpCompare, OpStrictEq) to an i32 truth
// value: int32s and numbers inline, objects, null/undefined and strings
// for the equality operators (baseline's emitEqObjAndNullishFast and
// emitEqStringFast), the Cmp helper otherwise. The operands are borrowed.
func (g *gen) fastCompare(b *mir.Block, i int, v *mir.Value) {
	g.compareI32(v)
	g.setCond(b, i, v)
}

func (g *gen) compareI32(v *mir.Value) {
	a, b := v.Args[0], v.Args[1]
	op := cmpOpcode(v)
	c := g.c

	switch {
	case isInt(a) && isInt(b):
		g.int32Of(a)
		g.int32Of(b)
		g.op(intRelOp(op))

		return
	case isNum(a) && isNum(b):
		g.f64Of(a)
		g.f64Of(b)
		g.op(floatCmpOp(op))

		return
	}

	strict := op == qjsbc.OpStrictEq || op == qjsbc.OpStrictNeq

	if strict {
		// int, bool, null and undefined (tags 0..3) are strictly equal iff
		// their bits are.
		g.get(a)
		g.get(b)
		g.op(wasmenc.OpI64Or)
		c.U64Const(4 << 32)
		g.op(wasmenc.OpI64LtU)
	} else {
		g.bothIntTag(a, b)
	}

	g.iff(wasmenc.TypeI32)

	switch op {
	case qjsbc.OpEq, qjsbc.OpStrictEq:
		g.get(a)
		g.get(b)
		g.op(wasmenc.OpI64Eq)
	case qjsbc.OpNeq, qjsbc.OpStrictNeq:
		g.get(a)
		g.get(b)
		g.op(wasmenc.OpI64Ne)
	default:
		g.int32Of(a)
		g.int32Of(b)
		g.op(intRelOp(op))
	}

	g.elseArm()

	done := g.blk(wasmenc.TypeI32)
	slow := g.blk(wasmenc.TypeVoid)

	if isEqOp(op) {
		g.eqObjNullish(a, b, op, done)
		g.eqString(a, b, op, slow, done)
	}

	g.f64OrSlow(a, g.fx.f0, slow)
	g.f64OrSlow(b, g.fx.f1, slow)
	c.LocalGet(g.fx.f0)
	c.LocalGet(g.fx.f1)
	g.op(floatCmpOp(op))
	g.br(done)
	g.end() // slow

	// qjs_rt_cmp consumes its operands; the op borrows them (prep dups).
	g.prep(v, consAll)
	c.LocalGet(paramCtx)
	c.I32Const(int32(op))
	g.get(a)
	g.get(b)
	g.call(rtabi.Cmp)
	c.LocalTee(g.fx.l0)
	g.post(v, consAll)
	c.U64Const(rtabi.JSException)
	g.op(wasmenc.OpI64Eq)
	c.BrIf(g.excDepth(v))
	c.LocalGet(g.fx.l0)
	g.op(wasmenc.OpI32WrapI64)
	g.end() // done
	g.end() // if
}

// eqObjNullish: two objects are equal iff they are the same object; if
// either operand is null or undefined, == holds iff both are and ===
// compares bits. Branches to label done with the i32 result.
func (g *gen) eqObjNullish(a, b *mir.Value, op qjsbc.Op, done int) {
	c := g.c

	if a.Type&mir.TObject != 0 && b.Type&mir.TObject != 0 {
		g.get(a)
		g.get(b)
		g.op(wasmenc.OpI64And)
		c.U64Const(rtabi.ObjectTagThreshold)
		g.op(wasmenc.OpI64GeU)
		g.iff(wasmenc.TypeVoid)
		g.get(a)
		g.get(b)

		if isPositiveEq(op) {
			g.op(wasmenc.OpI64Eq)
		} else {
			g.op(wasmenc.OpI64Ne)
		}

		g.br(done)
		g.end()
	}

	if (a.Type|b.Type)&mir.TNullish == 0 {
		return
	}

	// (x & ^(1<<32)) == JS_NULL holds for null and undefined only.
	const nullishMask = ^uint64(1 << 32)

	g.get(a)
	c.U64Const(nullishMask)
	g.op(wasmenc.OpI64And)
	c.U64Const(rtabi.JSNull)
	g.op(wasmenc.OpI64Eq)
	c.LocalTee(g.fx.i1)
	g.get(b)
	c.U64Const(nullishMask)
	g.op(wasmenc.OpI64And)
	c.U64Const(rtabi.JSNull)
	g.op(wasmenc.OpI64Eq)
	c.LocalTee(g.fx.i2)
	g.op(wasmenc.OpI32Or)
	g.iff(wasmenc.TypeVoid)

	switch op {
	case qjsbc.OpEq:
		c.LocalGet(g.fx.i1)
		c.LocalGet(g.fx.i2)
		g.op(wasmenc.OpI32And)
	case qjsbc.OpNeq:
		c.LocalGet(g.fx.i1)
		c.LocalGet(g.fx.i2)
		g.op(wasmenc.OpI32And, wasmenc.OpI32Eqz)
	case qjsbc.OpStrictEq:
		g.get(a)
		g.get(b)
		g.op(wasmenc.OpI64Eq)
	default:
		g.get(a)
		g.get(b)
		g.op(wasmenc.OpI64Ne)
	}

	g.br(done)
	g.end()
}

// eqString compares two JS_TAG_STRING operands: the same string is equal;
// different lengths, or two distinct interned string atoms, are not;
// anything else goes to label slow. Branches to label done with the i32
// result (baseline's emitEqStringFast).
func (g *gen) eqString(a, b *mir.Value, op qjsbc.Op, slow, done int) {
	if a.Type&mir.TString == 0 || b.Type&mir.TString == 0 {
		return
	}

	c := g.c
	abi := g.abi

	eqRes, neqRes := int32(0), int32(1)
	if isPositiveEq(op) {
		eqRes, neqRes = 1, 0
	}

	tagXor := func(x *mir.Value) {
		g.get(x)
		c.I64Const(32)
		g.op(wasmenc.OpI64ShrU, wasmenc.OpI32WrapI64)
		c.I32Const(rtabi.TagString)
		g.op(wasmenc.OpI32Xor)
	}

	tagXor(a)
	tagXor(b)
	g.op(wasmenc.OpI32Or, wasmenc.OpI32Eqz)
	g.iff(wasmenc.TypeVoid)

	g.get(a)
	g.get(b)
	g.op(wasmenc.OpI64Eq)
	g.iff(wasmenc.TypeVoid)
	c.I32Const(eqRes)
	g.br(done)
	g.end()

	if abi.StrLenMask != 0 {
		strLen := func(x *mir.Value, ptr uint32) {
			g.get(x)
			g.op(wasmenc.OpI32WrapI64)
			c.LocalTee(ptr)
			g.mem(wasmenc.OpI32Load, 2, abi.OffStrLen)

			if abi.StrLenShift != 0 {
				c.I32Const(int32(abi.StrLenShift))
				g.op(wasmenc.OpI32ShrU)
			}

			if abi.StrLenMask != 0xffffffff {
				c.I32Const(int32(abi.StrLenMask))
				g.op(wasmenc.OpI32And)
			}
		}

		strLen(a, g.fx.i1)
		strLen(b, g.fx.i2)
		g.op(wasmenc.OpI32Ne)

		if abi.MaskStrAtomType != 0 {
			isAtom := func(ptr uint32) {
				c.LocalGet(ptr)
				g.mem(wasmenc.OpI32Load8U, 0, abi.OffStrAtomTypeByte)
				c.I32Const(int32(abi.MaskStrAtomType))
				g.op(wasmenc.OpI32And)
				c.I32Const(int32(abi.ValStrAtomTypeString))
				g.op(wasmenc.OpI32Eq)
			}

			isAtom(g.fx.i1)
			isAtom(g.fx.i2)
			g.op(wasmenc.OpI32And, wasmenc.OpI32Or)
		}

		g.iff(wasmenc.TypeVoid)
		c.I32Const(neqRes)
		g.br(done)
		g.end()
	}

	g.br(slow)
	g.end()
}

// truth pushes the truth value of x (borrowed) as an i32: inline for
// int32, booleans, null, undefined, objects and float64s, through
// qjs_rt_to_bool otherwise (baseline's emitToBoolConsuming).
func (g *gen) truth(x *mir.Value) {
	c := g.c

	switch t := x.Type; {
	case t&^(mir.TInt32|mir.TBool|mir.TNull|mir.TUndefined) == 0:
		g.get(x)
		g.op(wasmenc.OpI32WrapI64)

		if t&^mir.TBool != 0 {
			c.I32Const(0)
			g.op(wasmenc.OpI32Ne)
		}

		return
	case t&^mir.TObject == 0:
		c.I32Const(1)

		return
	}

	g.get(x)
	c.U64Const(4 << 32)
	g.op(wasmenc.OpI64LtU)
	c.If(wasmenc.TypeI32)
	g.get(x)
	g.op(wasmenc.OpI32WrapI64)
	c.I32Const(0)
	g.op(wasmenc.OpI32Ne)
	c.Else()

	g.get(x)
	c.U64Const(rtabi.ObjectTagThreshold)
	g.op(wasmenc.OpI64GeU)
	c.If(wasmenc.TypeI32)
	c.I32Const(1)
	c.Else()

	g.isFloatTag(x)
	c.If(wasmenc.TypeI32)
	g.floatBits(x)
	c.LocalTee(g.fx.f0)
	c.LocalGet(g.fx.f0)
	g.op(wasmenc.OpF64Eq)
	c.LocalGet(g.fx.f0)
	c.F64Const(0)
	g.op(wasmenc.OpF64Ne, wasmenc.OpI32And)
	c.Else()
	g.dupVal(x)
	c.LocalGet(paramCtx)
	g.get(x)
	g.call(rtabi.ToBool)
	c.End()

	c.End()
	c.End()
}

// fastToBool lowers ToBool, reading the fused comparison's result when its
// operand left it in cond.
func (g *gen) fastToBool(v *mir.Value) {
	if g.fx.fused[v] {
		g.c.LocalGet(g.fx.cond)
	} else {
		g.truth(v.Args[0])
	}

	g.set(v)
}

// fastTypeTest lowers the type tests that need no helper so a following
// ToBool can take their i32 directly.
func (g *gen) fastTypeTest(b *mir.Block, i int, v *mir.Value) bool {
	x := v.Args[0]

	switch mir.TestOp(v.Aux) {
	case mir.TestUndefined:
		g.get(x)
		g.c.U64Const(rtabi.JSUndefined)
		g.op(wasmenc.OpI64Eq)
	case mir.TestNull:
		g.get(x)
		g.c.U64Const(rtabi.JSNull)
		g.op(wasmenc.OpI64Eq)
	case mir.TestNullish:
		g.get(x)
		g.isNullish()
	default:
		return false
	}

	g.setCond(b, i, v)

	return true
}

// unarySlow calls the unary helper (operand consumed, as the op).
func (g *gen) unarySlow(v *mir.Value) {
	g.valueCall(v, rtabi.Unary, consAll, func() {
		g.c.I32Const(int32(unaryOpcodes[v.Aux]))
		g.get(v.Args[0])
	})
}

// fastUnary lowers -, +, ++, -- and ~ (baseline's emitNeg, emitPlus,
// emitIncDec, emitBitNot): int32 and float64 operands inline.
func (g *gen) fastUnary(v *mir.Value) bool {
	x := v.Args[0]
	c := g.c

	done := g.blk(wasmenc.TypeVoid)
	slow := g.blk(wasmenc.TypeVoid)

	switch op := mir.UnaryOp(v.Aux); op {
	case mir.UnNeg:
		// 0 negates to -0 and INT32_MIN to 2^31, both float64s.
		g.isIntTag(x)
		g.iff(wasmenc.TypeVoid)
		g.int32Of(x)
		c.LocalTee(g.fx.i1)
		g.op(wasmenc.OpI32Eqz)
		c.If(wasmenc.TypeI64)
		c.U64Const(rtabi.JSNegZero)
		c.Else()
		c.LocalGet(g.fx.i1)
		c.I32Const(-0x80000000)
		g.op(wasmenc.OpI32Eq)
		c.If(wasmenc.TypeI64)
		c.U64Const(rtabi.BoxFloat64(2147483648.0))
		c.Else()
		c.I32Const(0)
		c.LocalGet(g.fx.i1)
		g.op(wasmenc.OpI32Sub, wasmenc.OpI64ExtendI32U)
		c.End()
		c.End()
		g.set(v)
		g.br(done)
		g.end()

		g.floatArm(v, x, slow, func() { g.op(wasmenc.OpF64Neg) })
	case mir.UnPlus:
		if !isNum(x) {
			g.isNumTag(x)
			g.op(wasmenc.OpI32Eqz)
			g.brIf(slow)
		}

		g.get(x)
		g.set(v)
	case mir.UnInc, mir.UnDec:
		bound, delta, fdelta := int32(0x7fffffff), int32(1), 1.0
		if op == mir.UnDec {
			bound, delta, fdelta = -0x80000000, -1, -1.0
		}

		g.isIntTag(x)
		g.iff(wasmenc.TypeVoid)
		g.int32Of(x)
		c.LocalTee(g.fx.i1)
		c.I32Const(bound)
		g.op(wasmenc.OpI32Ne)
		g.iff(wasmenc.TypeVoid)
		c.LocalGet(g.fx.i1)
		c.I32Const(delta)
		g.op(wasmenc.OpI32Add, wasmenc.OpI64ExtendI32U)
		g.set(v)
		g.br(done)
		g.end()
		g.end()

		g.floatArm(v, x, slow, func() {
			c.F64Const(fdelta)
			g.op(wasmenc.OpF64Add)
		})
	case mir.UnBitNot:
		g.int32OrSlowChecked(x, g.fx.i1, slow)
		c.LocalGet(g.fx.i1)
		c.I32Const(-1)
		g.op(wasmenc.OpI32Xor, wasmenc.OpI64ExtendI32U)
		g.set(v)
	default:
		g.end()
		g.end()

		return false
	}

	g.br(done)
	g.end() // slow

	g.unarySlow(v)
	g.end() // done

	return true
}

// floatArm sets v to f applied to float64 x (f transforms the f64 on the
// stack), boxed as a float64; any other x branches to label slow.
func (g *gen) floatArm(v, x *mir.Value, slow int, f func()) {
	if x.Type&mir.TDouble == 0 {
		g.br(slow)

		return
	}

	g.isFloatTag(x)
	g.op(wasmenc.OpI32Eqz)
	g.brIf(slow)
	g.floatBits(x)
	f()
	g.c.LocalSet(g.fx.f0)
	g.boxF64(g.fx.f0)
	g.set(v)
}

// int32OrSlowChecked is int32OrSlow for any x: non-numbers branch to slow.
func (g *gen) int32OrSlowChecked(x *mir.Value, dst uint32, slow int) {
	if !isNum(x) {
		g.isNumTag(x)
		g.op(wasmenc.OpI32Eqz)
		g.brIf(slow)
	}

	g.int32OrSlow(x, dst, slow)
}

// fastPostIncDec lowers x++ and x--: an int32 x short of the bound gives
// itself and x±1, anything else goes through qjs_rt_post_inc.
func (g *gen) fastPostIncDec(v *mir.Value) {
	x := v.Args[0]
	c := g.c

	bound, delta := int32(0x7fffffff), int32(1)
	if mir.UnaryOp(v.Aux) == mir.UnDec {
		bound, delta = -0x80000000, -1
	}

	done := g.blk(wasmenc.TypeVoid)
	slow := g.blk(wasmenc.TypeVoid)

	if !isInt(x) {
		g.isIntTag(x)
		g.op(wasmenc.OpI32Eqz)
		g.brIf(slow)
	}

	g.int32Of(x)
	c.LocalTee(g.fx.i1)
	c.I32Const(bound)
	g.op(wasmenc.OpI32Eq)
	g.brIf(slow)
	c.LocalGet(g.fx.i1)
	c.I32Const(delta)
	g.op(wasmenc.OpI32Add, wasmenc.OpI64ExtendI32U)
	c.LocalSet(g.fx.l0)
	g.get(x)
	g.set(v)
	g.setProj(v, 1, g.fx.l0)
	g.br(done)
	g.end() // slow

	g.postIncDec(v)
	g.end() // done
}
