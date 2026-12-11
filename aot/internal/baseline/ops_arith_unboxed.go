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
		fc.c.localGet(fc.stackI32[slot])
		fc.c.i32Const(0)
		fc.c.op(opI32Ne)
	case typ.isUnboxedF64():
		fc.c.localGet(fc.stackF64[slot])
		fc.c.localGet(fc.stackF64[slot])
		fc.c.op(opF64Eq)
		fc.c.localGet(fc.stackF64[slot])
		fc.c.f64Const(0)
		fc.c.op(opF64Ne)
		fc.c.op(opI32And)
	case typ == vtNonRC:
		valLocal := fc.stackSlot[slot]
		fc.c.localGet(valLocal)
		fc.c.u64Const(4 << 32)
		fc.c.op(opI64LtU)
		fc.c.ifOpen(tI32)
		fc.c.localGet(valLocal)
		fc.c.op(opI32WrapI64)
		fc.c.i32Const(0)
		fc.c.op(opI32Ne)
		fc.c.elseOp()
		fc.c.localGet(valLocal)
		fc.c.u64Const(rtabi.Float64TagAddend << 32)
		fc.c.op(opI64Add)
		fc.c.op(opF64ReinterpretI64)
		fc.c.localTee(fc.tmpF0)
		fc.c.localGet(fc.tmpF0)
		fc.c.op(opF64Eq)
		fc.c.localGet(fc.tmpF0)
		fc.c.f64Const(0)
		fc.c.op(opF64Ne)
		fc.c.op(opI32And)
		fc.c.end()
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

	fc.c.block(tVoid) // $done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.block(tVoid) // $slow
	fc.pushFrame(ctrlBlock, -1)

	if aT.isBoxed() {
		fc.emitUnboxNumberToF64OrSlow(aReg, fc.tmpF0, 0)
	}

	if bT.isBoxed() {
		fc.emitUnboxNumberToF64OrSlow(bReg, fc.tmpF1, 0)
	}

	if aT.isBoxed() {
		fc.c.localGet(fc.tmpF0)
	} else {
		fc.emitPushStackF64(aIdx, aT)
	}

	if bT.isBoxed() {
		fc.c.localGet(fc.tmpF1)
	} else {
		fc.emitPushStackF64(bIdx, bT)
	}

	fc.c.op(f64Op)
	fc.c.localSet(fc.stackF64[aIdx])
	fc.c.br(1) // -> $done

	fc.popFrame()
	fc.c.end() // $slow

	fc.emitMaterializeBinInputs(aIdx, bIdx, aT, bT, borrowA, borrowB)
	fc.emitBinarySlow(ci, rtabi.BinaryArith, int32(qjsOp))
	fc.emitUnboxKnownNumberToF64(fc.stackSlot[aIdx], fc.stackF64[aIdx])

	fc.popFrame()
	fc.c.end() // $done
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
		fc.c.localGet(fc.stackI32[slot])
		fc.c.localSet(dstI32)
	case typ.isUnboxedF64():
		fc.c.localGet(fc.stackF64[slot])
		fc.c.op(opF64Abs)
		fc.c.f64Const(bitFastF64Limit)
		fc.c.op(opF64Lt)
		fc.c.op(opI32Eqz)
		fc.c.brIf(0) // -> $slow
		fc.c.localGet(fc.stackF64[slot])
		fc.c.fc(fcI64TruncSatF64S)
		fc.c.op(opI32WrapI64)
		fc.c.localSet(dstI32)
	default:
		valSlot := fc.stackSlot[slot]
		if borrowed {
			valSlot = borrowReg
		}

		fc.emitIsInt(valSlot)
		fc.c.ifOpen(tI32)
		fc.c.localGet(valSlot)
		fc.c.op(opI32WrapI64)
		fc.c.elseOp()
		fc.emitIsFloat64(valSlot)
		fc.c.op(opI32Eqz)
		fc.c.brIf(1) // inside else -> label 1 is $slow
		fc.c.localGet(valSlot)
		fc.c.u64Const(rtabi.Float64TagAddend << 32)
		fc.c.op(opI64Add)
		fc.c.op(opF64ReinterpretI64)
		fc.c.localTee(fc.tmpF0)
		fc.c.op(opF64Abs)
		fc.c.f64Const(bitFastF64Limit)
		fc.c.op(opF64Lt)
		fc.c.op(opI32Eqz)
		fc.c.brIf(1) // -> $slow
		fc.c.localGet(fc.tmpF0)
		fc.c.fc(fcI64TruncSatF64S)
		fc.c.op(opI32WrapI64)
		fc.c.end()
		fc.c.localSet(dstI32)
	}
}

func (fc *funcCompiler) emitRawBitOpI32(op qjsbc.Op) {
	switch op {
	case qjsbc.OpShl:
		fc.c.op(opI32Shl)
	case qjsbc.OpSar:
		fc.c.op(opI32ShrS)
	case qjsbc.OpShr:
		fc.c.op(opI32ShrU)
	case qjsbc.OpAnd:
		fc.c.op(opI32And)
	case qjsbc.OpOr:
		fc.c.op(opI32Or)
	case qjsbc.OpXor:
		fc.c.op(opI32Xor)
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

	fc.c.block(tVoid) // $bit_done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.block(tVoid) // $bit_slow
	fc.pushFrame(ctrlBlock, -1)

	fc.emitSlotToInt32OrSlow(aIdx, aT, borrowA, aReg, fc.tmpI0)
	fc.emitSlotToInt32OrSlow(bIdx, bT, borrowB, bReg, fc.tmpI1)

	fc.c.localGet(fc.tmpI0)
	fc.c.localGet(fc.tmpI1)
	fc.emitRawBitOpI32(op)

	if op == qjsbc.OpShr {
		fc.c.op(opF64ConvertI32U)
		fc.c.localSet(fc.stackF64[aIdx])
	} else {
		fc.c.localSet(fc.stackI32[aIdx])
	}

	fc.c.br(1) // -> $bit_done

	fc.popFrame()
	fc.c.end() // $bit_slow

	fc.emitMaterializeBinInputs(aIdx, bIdx, aT, bT, borrowA, borrowB)
	fc.emitBinarySlow(ci, rtabi.BinaryBit, int32(op))

	if op == qjsbc.OpShr {
		fc.emitUnboxKnownNumberToF64(fc.stackSlot[aIdx], fc.stackF64[aIdx])
	} else {
		fc.c.localGet(fc.stackSlot[aIdx])
		fc.c.op(opI32WrapI64)
		fc.c.localSet(fc.stackI32[aIdx])
	}

	fc.popFrame()
	fc.c.end() // $bit_done
}

func (fc *funcCompiler) emitIntCmpOp(op qjsbc.Op) {
	switch op {
	case qjsbc.OpLt:
		fc.c.op(opI32LtS)
	case qjsbc.OpLte:
		fc.c.op(opI32LeS)
	case qjsbc.OpGt:
		fc.c.op(opI32GtS)
	case qjsbc.OpGte:
		fc.c.op(opI32GeS)
	case qjsbc.OpEq, qjsbc.OpStrictEq:
		fc.c.op(opI32Eq)
	case qjsbc.OpNeq, qjsbc.OpStrictNeq:
		fc.c.op(opI32Ne)
	}
}

// emitCmpMixedNum lowers a comparison where exactly one operand is unboxed
// numeric (aT.isNum() XOR bT.isNum()) and leaves an i32 (0 or 1) on the Wasm stack.
func (fc *funcCompiler) emitCmpMixedNum(ci *cfgInst, aIdx, bIdx int, aT, bT valType) {
	op := ci.inst.Op
	isStrict := op == qjsbc.OpStrictEq || op == qjsbc.OpStrictNeq
	aReg, bReg, borrowA, borrowB := fc.binOperandRegs(aIdx, bIdx)

	fc.c.block(tI32) // $cmp_done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.block(tVoid) // $cmp_slow
	fc.pushFrame(ctrlBlock, -1)

	if aT.isBoxed() {
		fc.emitUnboxNumberToF64OrSlow(aReg, fc.tmpF0, 0)
	}

	if bT.isBoxed() {
		fc.emitUnboxNumberToF64OrSlow(bReg, fc.tmpF1, 0)
	}

	if aT.isBoxed() {
		fc.c.localGet(fc.tmpF0)
	} else {
		fc.emitPushStackF64(aIdx, aT)
	}

	if bT.isBoxed() {
		fc.c.localGet(fc.tmpF1)
	} else {
		fc.emitPushStackF64(bIdx, bT)
	}

	fc.emitFloatCmpOp(op)
	fc.c.br(1) // -> $cmp_done

	fc.popFrame()
	fc.c.end() // $cmp_slow

	if isStrict {
		// A Number is never strictly equal to a non-Number (no C call needed).
		if aT == vtAny && !borrowA {
			fc.emitFreeIfRC(fc.stackSlot[aIdx])
		}

		if bT == vtAny && !borrowB {
			fc.emitFreeIfRC(fc.stackSlot[bIdx])
		}

		if op == qjsbc.OpStrictEq {
			fc.c.i32Const(0)
		} else {
			fc.c.i32Const(1)
		}
	} else {
		fc.emitMaterializeBinInputs(aIdx, bIdx, aT, bT, borrowA, borrowB)
		fc.emitUpdateCurPC()
		fc.mod.useRT(rtabi.Cmp)
		fc.c.localGet(paramCtx)
		fc.c.i32Const(int32(op))
		fc.c.localGet(fc.stackSlot[aIdx])
		fc.c.localGet(fc.stackSlot[bIdx])
		fc.c.callRT(rtabi.Cmp)
		fc.c.localSet(fc.tmpRes)
		fc.emitCheckException(fc.tmpRes, ci.depth-2, ci.catches)
		fc.c.localGet(fc.tmpRes)
		fc.c.op(opI32WrapI64)
	}

	fc.popFrame()
	fc.c.end() // $cmp_done
}

func (fc *funcCompiler) emitIsExactConst(top uint32, topT valType, want uint64) {
	if topT.isNum() {
		fc.c.u64Const(rtabi.JSFalse)
		fc.c.localSet(top)

		return
	}

	src := top
	if fc.activeUnaryBorrow.valid {
		src = fc.activeUnaryBorrow.reg
	}

	fc.c.localGet(src)
	fc.c.u64Const(want)
	fc.c.op(opI64Eq)
	fc.c.ifOpen(tVoid)
	fc.c.u64Const(rtabi.JSTrue)
	fc.c.localSet(top)
	fc.c.elseOp()

	if topT == vtAny && !fc.activeUnaryBorrow.valid {
		fc.emitFreeIfRC(top)
	}

	fc.c.u64Const(rtabi.JSFalse)
	fc.c.localSet(top)
	fc.c.end()
}
