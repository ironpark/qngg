package baseline

import (
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
)

// emitSlotToBoolI32 converts stack slot idx (of abstract type typ) into an
// i32 boolean (0 or 1) on the Wasm stack, consuming any owned RC value.
func (fc *funcCompiler) emitSlotToBoolI32(slot int, typ valType) {
	if fc.activeUnaryBorrow.valid {
		fc.emitToBoolBorrowed(fc.activeUnaryBorrow.reg)

		return
	}

	switch {
	case typ.isUnboxedI32():
		fc.c.LocalGet(fc.stackI32[slot])
		fc.c.I32Const(0)
		fc.c.Op(opI32Ne)
	case typ.isUnboxedF64():
		fc.c.LocalGet(fc.stackF64[slot])
		fc.c.LocalGet(fc.stackF64[slot])
		fc.c.Op(opF64Eq)
		fc.c.LocalGet(fc.stackF64[slot])
		fc.c.F64Const(0)
		fc.c.Op(opF64Ne)
		fc.c.Op(opI32And)
	case typ == vtNonRC:
		valLocal := fc.stackSlot[slot]
		fc.c.LocalGet(valLocal)
		fc.c.U64Const(4 << 32)
		fc.c.Op(opI64LtU)
		fc.c.If(tI32)
		fc.c.LocalGet(valLocal)
		fc.c.Op(opI32WrapI64)
		fc.c.I32Const(0)
		fc.c.Op(opI32Ne)
		fc.c.Else()
		fc.c.LocalGet(valLocal)
		fc.c.U64Const(rtabi.Float64TagAddend << 32)
		fc.c.Op(opI64Add)
		fc.c.Op(opF64ReinterpretI64)
		fc.c.LocalTee(fc.tmpF0)
		fc.c.LocalGet(fc.tmpF0)
		fc.c.Op(opF64Eq)
		fc.c.LocalGet(fc.tmpF0)
		fc.c.F64Const(0)
		fc.c.Op(opF64Ne)
		fc.c.Op(opI32And)
		fc.c.End()
	default:
		fc.emitToBoolConsuming(fc.stackSlot[slot])
	}
}

// emitBinaryF64Mixed lowers a binary arithmetic op whose output is guaranteed
// vtNum (stackF64[d-2]), where at least one input is boxed.
func (fc *funcCompiler) emitBinaryF64Mixed(ci *cfgInst, f64Op byte, qjsOp qjsbc.Op) {
	aIdx := ci.depth - 2
	bIdx := ci.depth - 1
	aT, bT := fc.inType(aIdx), fc.inType(bIdx)
	aReg, bReg, borrowA, borrowB := fc.binOperandRegs(aIdx, bIdx)

	fc.c.Block(tVoid) // $done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.Block(tVoid) // $slow
	fc.pushFrame(ctrlBlock, -1)

	if aT.isBoxed() {
		fc.emitUnboxNumberToF64OrSlow(aReg, fc.tmpF0, 0)
	}

	if bT.isBoxed() {
		fc.emitUnboxNumberToF64OrSlow(bReg, fc.tmpF1, 0)
	}

	if aT.isBoxed() {
		fc.c.LocalGet(fc.tmpF0)
	} else {
		fc.emitPushStackF64(aIdx, aT)
	}

	if bT.isBoxed() {
		fc.c.LocalGet(fc.tmpF1)
	} else {
		fc.emitPushStackF64(bIdx, bT)
	}

	fc.c.Op(f64Op)
	fc.c.LocalSet(fc.stackF64[aIdx])
	fc.c.Br(1) // -> $done

	fc.popFrame()
	fc.c.End() // $slow

	fc.emitMaterializeBinInputs(aIdx, bIdx, aT, bT, borrowA, borrowB)
	fc.emitBinarySlow(ci, rtabi.BinaryArith, int32(qjsOp))
	fc.emitUnboxKnownNumberToF64(fc.stackSlot[aIdx], fc.stackF64[aIdx])

	fc.popFrame()
	fc.c.End() // $done
}

func (fc *funcCompiler) binOperandRegs(aIdx, bIdx int) (aReg, bReg uint32, borrowA, borrowB bool) {
	aReg = fc.stackSlot[aIdx]
	bReg = fc.stackSlot[bIdx]

	if fc.activeBinBorrow.hasA {
		aReg = fc.activeBinBorrow.regA
		borrowA = true
	}

	if fc.activeBinBorrow.hasB {
		bReg = fc.activeBinBorrow.regB
		borrowB = true
	}

	return aReg, bReg, borrowA, borrowB
}

func (fc *funcCompiler) emitMaterializeBinInputs(
	aIdx, bIdx int,
	aT, bT valType,
	borrowA, borrowB bool,
) {
	if borrowA {
		fc.emitMaterializeBorrowedSlot(aIdx, fc.activeBinBorrow.regA)
	} else {
		fc.emitEnsureStackBoxed(aIdx, aT)
	}

	if borrowB {
		fc.emitMaterializeBorrowedSlot(bIdx, fc.activeBinBorrow.regB)
	} else {
		fc.emitEnsureStackBoxed(bIdx, bT)
	}
}

// emitSlotToInt32OrSlow converts stack slot (of type typ) into JS ToInt32 in
// dstI32, branching to label 0 ($slow) if boxed non-number or |f64| >= 2^52 / NaN.
func (fc *funcCompiler) emitSlotToInt32OrSlow(
	slot int,
	typ valType,
	borrowed bool,
	borrowReg uint32,
	dstI32 uint32,
) {
	switch {
	case typ.isUnboxedI32():
		fc.c.LocalGet(fc.stackI32[slot])
		fc.c.LocalSet(dstI32)
	case typ.isUnboxedF64():
		fc.c.LocalGet(fc.stackF64[slot])
		fc.c.Op(opF64Abs)
		fc.c.F64Const(bitFastF64Limit)
		fc.c.Op(opF64Lt)
		fc.c.Op(opI32Eqz)
		fc.c.BrIf(0) // -> $slow
		fc.c.LocalGet(fc.stackF64[slot])
		fc.c.FC(fcI64TruncSatF64S)
		fc.c.Op(opI32WrapI64)
		fc.c.LocalSet(dstI32)
	default:
		valSlot := fc.stackSlot[slot]
		if borrowed {
			valSlot = borrowReg
		}

		fc.emitIsInt(valSlot)
		fc.c.If(tI32)
		fc.c.LocalGet(valSlot)
		fc.c.Op(opI32WrapI64)
		fc.c.Else()
		fc.emitIsFloat64(valSlot)
		fc.c.Op(opI32Eqz)
		fc.c.BrIf(1) // inside else -> label 1 is $slow
		fc.c.LocalGet(valSlot)
		fc.c.U64Const(rtabi.Float64TagAddend << 32)
		fc.c.Op(opI64Add)
		fc.c.Op(opF64ReinterpretI64)
		fc.c.LocalTee(fc.tmpF0)
		fc.c.Op(opF64Abs)
		fc.c.F64Const(bitFastF64Limit)
		fc.c.Op(opF64Lt)
		fc.c.Op(opI32Eqz)
		fc.c.BrIf(1) // -> $slow
		fc.c.LocalGet(fc.tmpF0)
		fc.c.FC(fcI64TruncSatF64S)
		fc.c.Op(opI32WrapI64)
		fc.c.End()
		fc.c.LocalSet(dstI32)
	}
}

func (fc *funcCompiler) emitRawBitOpI32(op qjsbc.Op) {
	switch op {
	case qjsbc.OpShl:
		fc.c.Op(opI32Shl)
	case qjsbc.OpSar:
		fc.c.Op(opI32ShrS)
	case qjsbc.OpShr:
		fc.c.Op(opI32ShrU)
	case qjsbc.OpAnd:
		fc.c.Op(opI32And)
	case qjsbc.OpOr:
		fc.c.Op(opI32Or)
	case qjsbc.OpXor:
		fc.c.Op(opI32Xor)
	}
}

// emitBitOpUnboxedMixed lowers a bitwise op whose output is unboxed
// (stackI32[d-2], or stackF64[d-2] for OpShr) with mixed input representations.
func (fc *funcCompiler) emitBitOpUnboxedMixed(ci *cfgInst) {
	aIdx := ci.depth - 2
	bIdx := ci.depth - 1
	aT, bT := fc.inType(aIdx), fc.inType(bIdx)
	aReg, bReg, borrowA, borrowB := fc.binOperandRegs(aIdx, bIdx)
	op := ci.inst.Op

	fc.c.Block(tVoid) // $bit_done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.Block(tVoid) // $bit_slow
	fc.pushFrame(ctrlBlock, -1)

	fc.emitSlotToInt32OrSlow(aIdx, aT, borrowA, aReg, fc.tmpI0)
	fc.emitSlotToInt32OrSlow(bIdx, bT, borrowB, bReg, fc.tmpI1)

	fc.c.LocalGet(fc.tmpI0)
	fc.c.LocalGet(fc.tmpI1)
	fc.emitRawBitOpI32(op)

	if op == qjsbc.OpShr {
		fc.c.Op(opF64ConvertI32U)
		fc.c.LocalSet(fc.stackF64[aIdx])
	} else {
		fc.c.LocalSet(fc.stackI32[aIdx])
	}

	fc.c.Br(1) // -> $bit_done

	fc.popFrame()
	fc.c.End() // $bit_slow

	fc.emitMaterializeBinInputs(aIdx, bIdx, aT, bT, borrowA, borrowB)
	fc.emitBinarySlow(ci, rtabi.BinaryBit, int32(op))

	if op == qjsbc.OpShr {
		fc.emitUnboxKnownNumberToF64(fc.stackSlot[aIdx], fc.stackF64[aIdx])
	} else {
		fc.c.LocalGet(fc.stackSlot[aIdx])
		fc.c.Op(opI32WrapI64)
		fc.c.LocalSet(fc.stackI32[aIdx])
	}

	fc.popFrame()
	fc.c.End() // $bit_done
}

func (fc *funcCompiler) emitIntCmpOp(op qjsbc.Op) {
	switch op {
	case qjsbc.OpLt:
		fc.c.Op(opI32LtS)
	case qjsbc.OpLte:
		fc.c.Op(opI32LeS)
	case qjsbc.OpGt:
		fc.c.Op(opI32GtS)
	case qjsbc.OpGte:
		fc.c.Op(opI32GeS)
	case qjsbc.OpEq, qjsbc.OpStrictEq:
		fc.c.Op(opI32Eq)
	case qjsbc.OpNeq, qjsbc.OpStrictNeq:
		fc.c.Op(opI32Ne)
	}
}

// emitCmpMixedNum lowers a comparison where exactly one operand is unboxed
// numeric (aT.isNum() XOR bT.isNum()) and leaves an i32 (0 or 1) on the Wasm stack.
func (fc *funcCompiler) emitCmpMixedNum(ci *cfgInst, aIdx, bIdx int, aT, bT valType) {
	op := ci.inst.Op
	isStrict := op == qjsbc.OpStrictEq || op == qjsbc.OpStrictNeq
	aReg, bReg, borrowA, borrowB := fc.binOperandRegs(aIdx, bIdx)

	fc.c.Block(tI32) // $cmp_done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.Block(tVoid) // $cmp_slow
	fc.pushFrame(ctrlBlock, -1)

	if aT.isBoxed() {
		fc.emitUnboxNumberToF64OrSlow(aReg, fc.tmpF0, 0)
	}

	if bT.isBoxed() {
		fc.emitUnboxNumberToF64OrSlow(bReg, fc.tmpF1, 0)
	}

	if aT.isBoxed() {
		fc.c.LocalGet(fc.tmpF0)
	} else {
		fc.emitPushStackF64(aIdx, aT)
	}

	if bT.isBoxed() {
		fc.c.LocalGet(fc.tmpF1)
	} else {
		fc.emitPushStackF64(bIdx, bT)
	}

	fc.emitFloatCmpOp(op)
	fc.c.Br(1) // -> $cmp_done

	fc.popFrame()
	fc.c.End() // $cmp_slow

	if isStrict {
		// A Number is never strictly equal to a non-Number (no C call needed).
		if aT == vtAny && !borrowA {
			fc.emitFreeIfRC(fc.stackSlot[aIdx])
		}

		if bT == vtAny && !borrowB {
			fc.emitFreeIfRC(fc.stackSlot[bIdx])
		}

		if op == qjsbc.OpStrictEq {
			fc.c.I32Const(0)
		} else {
			fc.c.I32Const(1)
		}
	} else {
		fc.emitMaterializeBinInputs(aIdx, bIdx, aT, bT, borrowA, borrowB)
		fc.emitUpdateCurPC()
		fc.mod.UseRT(rtabi.Cmp)
		fc.c.LocalGet(paramCtx)
		fc.c.I32Const(int32(op))
		fc.c.LocalGet(fc.stackSlot[aIdx])
		fc.c.LocalGet(fc.stackSlot[bIdx])
		fc.c.CallRT(rtabi.Cmp)
		fc.c.LocalSet(fc.tmpRes)
		fc.emitCheckException(fc.tmpRes, ci.depth-2, ci.catches)
		fc.c.LocalGet(fc.tmpRes)
		fc.c.Op(opI32WrapI64)
	}

	fc.popFrame()
	fc.c.End() // $cmp_done
}

func (fc *funcCompiler) emitIsExactConst(top uint32, topT valType, want uint64) {
	if topT.isNum() {
		fc.c.U64Const(rtabi.JSFalse)
		fc.c.LocalSet(top)

		return
	}

	src := top
	if fc.activeUnaryBorrow.valid {
		src = fc.activeUnaryBorrow.reg
	}

	fc.c.LocalGet(src)
	fc.c.U64Const(want)
	fc.c.Op(opI64Eq)
	fc.c.If(tVoid)
	fc.c.U64Const(rtabi.JSTrue)
	fc.c.LocalSet(top)
	fc.c.Else()

	if topT == vtAny && !fc.activeUnaryBorrow.valid {
		fc.emitFreeIfRC(top)
	}

	fc.c.U64Const(rtabi.JSFalse)
	fc.c.LocalSet(top)
	fc.c.End()
}
