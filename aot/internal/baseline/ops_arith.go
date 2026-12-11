package baseline

import (
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
)

// emitArithOrCmpOp lowers arithmetic, bitwise, comparison, unary, and
// coercion opcodes with inline NaN-boxed int32 / float64 fast paths.
func (fc *funcCompiler) emitArithOrCmpOp(ci *cfgInst) {
	switch ci.inst.Op {
	case qjsbc.OpAdd:
		fc.emitAddSub(ci, true)
	case qjsbc.OpSub:
		fc.emitAddSub(ci, false)
	case qjsbc.OpMul:
		fc.emitMul(ci)
	case qjsbc.OpDiv:
		fc.emitDiv(ci)
	case qjsbc.OpMod:
		fc.emitMod(ci)
	case qjsbc.OpPow:
		fc.emitEnsureRangeBoxed(ci.depth-2, ci.depth)
		fc.emitBinarySlow(ci, rtabi.BinaryArith, int32(qjsbc.OpPow))

		if fc.outType(ci.depth - 2).isUnboxedF64() {
			fc.emitUnboxKnownNumberToF64(fc.stackSlot[ci.depth-2], fc.stackF64[ci.depth-2])
		}
	case qjsbc.OpShl, qjsbc.OpSar, qjsbc.OpShr, qjsbc.OpAnd, qjsbc.OpXor, qjsbc.OpOr:
		fc.emitBitOp(ci)
	case qjsbc.OpNeg:
		fc.emitNeg(ci)
	case qjsbc.OpPlus:
		fc.emitPlus(ci)
	case qjsbc.OpInc:
		fc.emitIncDec(ci, true)
	case qjsbc.OpDec:
		fc.emitIncDec(ci, false)
	case qjsbc.OpPostInc:
		fc.emitPostIncDec(ci, true)
	case qjsbc.OpPostDec:
		fc.emitPostIncDec(ci, false)
	case qjsbc.OpNot:
		fc.emitBitNot(ci)
	case qjsbc.OpLnot:
		fc.emitLnot(ci)
	case qjsbc.OpLt, qjsbc.OpLte, qjsbc.OpGt, qjsbc.OpGte:
		fc.emitRelCmp(ci)
	case qjsbc.OpEq, qjsbc.OpNeq, qjsbc.OpStrictEq, qjsbc.OpStrictNeq:
		fc.emitEqCmp(ci)
	case qjsbc.OpIn, qjsbc.OpPrivateIn:
		fc.emitEnsureRangeBoxed(ci.depth-2, ci.depth)
		fc.emitBinarySlow(ci, rtabi.Cmp, int32(ci.inst.Op))
	case qjsbc.OpInstanceof:
		fc.emitInstanceof(ci)
	case qjsbc.OpTypeof, qjsbc.OpTypeofIsUndefined, qjsbc.OpTypeofIsFunction,
		qjsbc.OpIsUndefined, qjsbc.OpIsNull, qjsbc.OpIsUndefinedOrNull,
		qjsbc.OpCheckObject, qjsbc.OpToObject, qjsbc.OpToPropkey, qjsbc.OpToPropkey2:
		fc.emitTypeCoerceOp(ci)
	}
}

// emitBothIntCheck pushes i32 (1 iff both a and b have JS_TAG_INT == 0).
func (fc *funcCompiler) emitBothIntCheck(a, b uint32) {
	fc.c.LocalGet(a)
	fc.c.LocalGet(b)
	fc.c.Op(opI64Or)
	fc.c.U64Const(1 << 32)
	fc.c.Op(opI64LtU)
}

// emitIsInt pushes i32 (1 iff v has JS_TAG_INT == 0).
func (fc *funcCompiler) emitIsInt(v uint32) {
	fc.c.LocalGet(v)
	fc.c.U64Const(1 << 32)
	fc.c.Op(opI64LtU)
}

// emitIsFloat64 pushes i32 (1 iff v is a NaN-boxed float64).
func (fc *funcCompiler) emitIsFloat64(v uint32) {
	fc.c.LocalGet(v)
	fc.c.U64Const(rtabi.Float64AddShift)
	fc.c.Op(opI64Add)
	fc.c.U64Const(rtabi.Float64Threshold)
	fc.c.Op(opI64GeU)
}

// emitIsNumber pushes i32 (1 iff v is JS_TAG_INT or JS_TAG_FLOAT64).
func (fc *funcCompiler) emitIsNumber(v uint32) {
	fc.emitIsInt(v)
	fc.emitIsFloat64(v)
	fc.c.Op(opI32Or)
}

// emitUnboxNumberToF64OrSlow unboxes v (checking float64 first, then int32)
// into dstF64, branching to slowDepth if v is neither int32 nor float64.
func (fc *funcCompiler) emitUnboxNumberToF64OrSlow(v, dstF64 uint32, slowDepth uint32) {
	fc.emitIsFloat64(v)
	fc.c.If(tF64)
	fc.c.LocalGet(v)
	fc.c.U64Const(rtabi.Float64TagAddend << 32)
	fc.c.Op(opI64Add)
	fc.c.Op(opF64ReinterpretI64)
	fc.c.Else()
	fc.c.LocalGet(v)
	fc.c.U64Const(1 << 32)
	fc.c.Op(opI64GeU)
	fc.c.BrIf(slowDepth + 1) // inside else -> +1 to reach target block
	fc.c.LocalGet(v)
	fc.c.Op(opI32WrapI64)
	fc.c.Op(opF64ConvertI32S)
	fc.c.End()
	fc.c.LocalSet(dstF64)
}

// emitBoxF64ToJSValue pushes the NaN-boxed i64 JSValue for f64 local srcF64
// (branchless select normalizing any NaN to JS_NAN).
func (fc *funcCompiler) emitBoxF64ToJSValue(srcF64 uint32) {
	fc.c.LocalGet(srcF64)
	fc.c.Op(opI64ReinterpretF64)
	fc.c.U64Const(rtabi.Float64TagAddend << 32)
	fc.c.Op(opI64Sub)
	fc.c.U64Const(rtabi.JSNaN)
	fc.c.LocalGet(srcF64)
	fc.c.LocalGet(srcF64)
	fc.c.Op(opF64Eq)
	fc.c.Op(opSelect)
}

// emitBoxNumberF64 pushes a JSValue matching QuickJS's js_number(d):
// JS_TAG_INT when d is an exact non-negative-zero int32, otherwise JS_TAG_FLOAT64.
func (fc *funcCompiler) emitBoxNumberF64(srcF64 uint32) {
	fc.c.LocalGet(srcF64)
	fc.c.FC(fcI32TruncSatF64S)
	fc.c.LocalTee(fc.rcCnt)
	fc.c.Op(opF64ConvertI32S)
	fc.c.LocalGet(srcF64)
	fc.c.Op(opF64Eq)
	fc.c.LocalGet(srcF64)
	fc.c.Op(opI64ReinterpretF64)
	fc.c.U64Const(0x8000000000000000)
	fc.c.Op(opI64Ne)
	fc.c.Op(opI32And)
	fc.c.If(tI64)
	fc.c.LocalGet(fc.rcCnt)
	fc.c.Op(opI64ExtendI32U)
	fc.c.Else()
	fc.emitBoxF64ToJSValue(srcF64)
	fc.c.End()
}

// emitBoxBool converts an i32 (0 or 1) on top of the Wasm stack to JS_FALSE/JS_TRUE.
func (fc *funcCompiler) emitBoxBool() {
	fc.c.Op(opI64ExtendI32U)
	fc.c.U64Const(rtabi.JSFalse)
	fc.c.Op(opI64Or)
}

// emitBoxInt64Result boxes signed 64-bit integer tmpRes as JS_TAG_INT if it
// fits in int32, otherwise as JS_TAG_FLOAT64.
func (fc *funcCompiler) emitBoxInt64Result(res64 uint32) {
	fc.c.LocalGet(res64)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalTee(fc.tmpI0)
	fc.c.Op(opI64ExtendI32S)
	fc.c.LocalGet(res64)
	fc.c.Op(opI64Eq)
	fc.c.If(tI64)
	fc.c.LocalGet(fc.tmpI0)
	fc.c.Op(opI64ExtendI32U)
	fc.c.Else()
	fc.c.LocalGet(res64)
	fc.c.Op(opF64ConvertI64S)
	fc.c.LocalSet(fc.tmpF0)
	fc.emitBoxF64ToJSValue(fc.tmpF0)
	fc.c.End()
}

// emitToBoolConsuming converts owned JSValue in valLocal to i32 (0 or 1) on
// the Wasm stack, freeing valLocal if refcounted (via qjs_rt_to_bool).
func (fc *funcCompiler) emitToBoolConsuming(valLocal uint32) {
	// Fast path 1: int / bool / null / undefined (tag <= JS_TAG_UNDEFINED -> u64 < 4<<32).
	fc.c.LocalGet(valLocal)
	fc.c.U64Const(4 << 32)
	fc.c.Op(opI64LtU)
	fc.c.If(tI32)
	fc.c.LocalGet(valLocal)
	fc.c.Op(opI32WrapI64)
	fc.c.I32Const(0)
	fc.c.Op(opI32Ne)
	fc.c.Else()
	// Fast path 2: JS_TAG_OBJECT is always truthy (HTMLDDA is unused in qngg).
	fc.c.LocalGet(valLocal)
	fc.c.U64Const(rtabi.ObjectTagThreshold)
	fc.c.Op(opI64GeU)
	fc.c.If(tI32)
	fc.emitFreeKnownRC(valLocal, 0, false)
	fc.c.I32Const(1)
	fc.c.Else()
	// Fast path 3: float64 (truthy iff d == d && d != 0.0).
	fc.emitIsFloat64(valLocal)
	fc.c.If(tI32)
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
	fc.c.Else()
	fc.mod.UseRT(rtabi.ToBool)
	fc.c.LocalGet(paramCtx)
	fc.c.LocalGet(valLocal)
	fc.c.CallRT(rtabi.ToBool)
	fc.c.End()
	fc.c.End()
	fc.c.End()
}

func (fc *funcCompiler) emitAddSub(ci *cfgInst, isAdd bool) {
	aIdx := ci.depth - 2
	bIdx := ci.depth - 1
	aT, bT := fc.inType(aIdx), fc.inType(bIdx)
	outT := fc.outType(aIdx)

	if aT.isNum() && bT.isNum() && outT.isUnboxedF64() {
		fc.emitPushStackF64(aIdx, aT)
		fc.emitPushStackF64(bIdx, bT)

		if isAdd {
			fc.c.Op(opF64Add)
		} else {
			fc.c.Op(opF64Sub)
		}

		fc.c.LocalSet(fc.stackF64[aIdx])

		return
	}

	if !isAdd && outT.isUnboxedF64() {
		fc.emitBinaryF64Mixed(ci, opF64Sub, qjsbc.OpSub)

		return
	}

	dst := fc.stackSlot[aIdx]
	aReg, bReg, borrowA, borrowB := fc.binOperandRegs(aIdx, bIdx)

	if !borrowA {
		fc.emitEnsureStackBoxed(aIdx, aT)
	}

	if !borrowB {
		fc.emitEnsureStackBoxed(bIdx, bT)
	}

	fc.emitBothIntCheck(aReg, bReg)
	fc.c.If(tVoid)
	fc.pushFrame(ctrlIf, -1)

	fc.c.LocalGet(aReg)
	fc.c.Op(opI32WrapI64)
	fc.c.Op(opI64ExtendI32S)
	fc.c.LocalGet(bReg)
	fc.c.Op(opI32WrapI64)
	fc.c.Op(opI64ExtendI32S)

	if isAdd {
		fc.c.Op(opI64Add)
	} else {
		fc.c.Op(opI64Sub)
	}

	fc.c.LocalSet(fc.tmpRes)
	fc.emitBoxInt64Result(fc.tmpRes)
	fc.c.LocalSet(dst)

	fc.c.Else()

	fc.c.Block(tVoid) // $done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.Block(tVoid) // $slow
	fc.pushFrame(ctrlBlock, -1)

	fc.emitUnboxNumberToF64OrSlow(aReg, fc.tmpF0, 0)
	fc.emitUnboxNumberToF64OrSlow(bReg, fc.tmpF1, 0)
	fc.c.LocalGet(fc.tmpF0)
	fc.c.LocalGet(fc.tmpF1)

	if isAdd {
		fc.c.Op(opF64Add)
	} else {
		fc.c.Op(opF64Sub)
	}

	fc.c.LocalSet(fc.tmpF0)
	fc.emitBoxF64ToJSValue(fc.tmpF0)
	fc.c.LocalSet(dst)
	fc.c.Br(1) // -> $done

	fc.popFrame()
	fc.c.End() // $slow

	fc.emitMaterializeBinInputs(aIdx, bIdx, aT, bT, borrowA, borrowB)
	fc.emitUpdateCurPC()

	if isAdd {
		fc.mod.UseRT(rtabi.Add)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(fc.stackSlot[aIdx])
		fc.c.LocalGet(fc.stackSlot[bIdx])
		fc.c.CallRT(rtabi.Add)
	} else {
		fc.mod.UseRT(rtabi.BinaryArith)
		fc.c.LocalGet(paramCtx)
		fc.c.I32Const(int32(qjsbc.OpSub))
		fc.c.LocalGet(fc.stackSlot[aIdx])
		fc.c.LocalGet(fc.stackSlot[bIdx])
		fc.c.CallRT(rtabi.BinaryArith)
	}

	fc.c.LocalTee(fc.tmpRes)
	fc.c.LocalSet(dst)
	fc.emitCheckException(fc.tmpRes, ci.depth-2, ci.catches)

	fc.popFrame()
	fc.c.End() // $done
	fc.popFrame()
	fc.c.End()
}

func (fc *funcCompiler) emitMul(ci *cfgInst) {
	aIdx := ci.depth - 2
	bIdx := ci.depth - 1
	aT, bT := fc.inType(aIdx), fc.inType(bIdx)
	outT := fc.outType(aIdx)

	if aT.isNum() && bT.isNum() && outT.isUnboxedF64() {
		fc.emitPushStackF64(aIdx, aT)
		fc.emitPushStackF64(bIdx, bT)
		fc.c.Op(opF64Mul)
		fc.c.LocalSet(fc.stackF64[aIdx])

		return
	}

	if outT.isUnboxedF64() {
		fc.emitBinaryF64Mixed(ci, opF64Mul, qjsbc.OpMul)

		return
	}

	dst := fc.stackSlot[aIdx]
	aReg, bReg, borrowA, borrowB := fc.binOperandRegs(aIdx, bIdx)

	if !borrowA {
		fc.emitEnsureStackBoxed(aIdx, aT)
	}

	if !borrowB {
		fc.emitEnsureStackBoxed(bIdx, bT)
	}

	fc.emitBothIntCheck(aReg, bReg)
	fc.c.If(tVoid)
	fc.pushFrame(ctrlIf, -1)

	fc.c.LocalGet(aReg)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalTee(fc.tmpI0)
	fc.c.Op(opI64ExtendI32S)
	fc.c.LocalGet(bReg)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalTee(fc.tmpI1)
	fc.c.Op(opI64ExtendI32S)
	fc.c.Op(opI64Mul)
	fc.c.LocalTee(fc.tmpRes)

	// Check -0 case: r == 0 && (a | b) < 0.
	fc.c.Op(opI64Eqz)
	fc.c.LocalGet(fc.tmpI0)
	fc.c.LocalGet(fc.tmpI1)
	fc.c.Op(opI32Or)
	fc.c.I32Const(0)
	fc.c.Op(opI32LtS)
	fc.c.Op(opI32And)
	fc.c.If(tI64)
	fc.c.U64Const(rtabi.JSNegZero)
	fc.c.Else()
	fc.emitBoxInt64Result(fc.tmpRes)
	fc.c.End()
	fc.c.LocalSet(dst)

	fc.c.Else()

	fc.c.Block(tVoid) // $done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.Block(tVoid) // $slow
	fc.pushFrame(ctrlBlock, -1)
	fc.emitUnboxNumberToF64OrSlow(aReg, fc.tmpF0, 0)
	fc.emitUnboxNumberToF64OrSlow(bReg, fc.tmpF1, 0)
	fc.c.LocalGet(fc.tmpF0)
	fc.c.LocalGet(fc.tmpF1)
	fc.c.Op(opF64Mul)
	fc.c.LocalSet(fc.tmpF0)
	fc.emitBoxF64ToJSValue(fc.tmpF0)
	fc.c.LocalSet(dst)
	fc.c.Br(1) // -> $done
	fc.popFrame()
	fc.c.End() // $slow
	fc.emitMaterializeBinInputs(aIdx, bIdx, aT, bT, borrowA, borrowB)
	fc.emitBinarySlow(ci, rtabi.BinaryArith, int32(qjsbc.OpMul))
	fc.popFrame()
	fc.c.End() // $done
	fc.popFrame()
	fc.c.End()
}

func (fc *funcCompiler) emitDiv(ci *cfgInst) {
	aIdx := ci.depth - 2
	bIdx := ci.depth - 1
	aT, bT := fc.inType(aIdx), fc.inType(bIdx)
	outT := fc.outType(aIdx)

	if aT.isNum() && bT.isNum() && outT.isUnboxedF64() {
		fc.emitPushStackF64(aIdx, aT)
		fc.emitPushStackF64(bIdx, bT)
		fc.c.Op(opF64Div)
		fc.c.LocalSet(fc.stackF64[aIdx])

		return
	}

	if outT.isUnboxedF64() {
		fc.emitBinaryF64Mixed(ci, opF64Div, qjsbc.OpDiv)

		return
	}

	dst := fc.stackSlot[aIdx]
	aReg, bReg, borrowA, borrowB := fc.binOperandRegs(aIdx, bIdx)

	if !borrowA {
		fc.emitEnsureStackBoxed(aIdx, aT)
	}

	if !borrowB {
		fc.emitEnsureStackBoxed(bIdx, bT)
	}

	fc.c.Block(tVoid) // $done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.Block(tVoid) // $slow
	fc.pushFrame(ctrlBlock, -1)
	fc.emitUnboxNumberToF64OrSlow(aReg, fc.tmpF0, 0)
	fc.emitUnboxNumberToF64OrSlow(bReg, fc.tmpF1, 0)
	fc.c.LocalGet(fc.tmpF0)
	fc.c.LocalGet(fc.tmpF1)
	fc.c.Op(opF64Div)
	fc.c.LocalSet(fc.tmpF0)
	fc.emitBoxNumberF64(fc.tmpF0)
	fc.c.LocalSet(dst)
	fc.c.Br(1) // -> $done
	fc.popFrame()
	fc.c.End() // $slow
	fc.emitMaterializeBinInputs(aIdx, bIdx, aT, bT, borrowA, borrowB)
	fc.emitBinarySlow(ci, rtabi.BinaryArith, int32(qjsbc.OpDiv))
	fc.popFrame()
	fc.c.End() // $done
}

func (fc *funcCompiler) emitMod(ci *cfgInst) {
	aIdx := ci.depth - 2
	bIdx := ci.depth - 1
	aT, bT := fc.inType(aIdx), fc.inType(bIdx)
	outT := fc.outType(aIdx)

	if aT.isUnboxedI32() && bT.isUnboxedI32() && outT.isUnboxedF64() {
		fc.c.LocalGet(fc.stackI32[aIdx])
		fc.c.I32Const(0)
		fc.c.Op(opI32GeS)
		fc.c.LocalGet(fc.stackI32[bIdx])
		fc.c.I32Const(0)
		fc.c.Op(opI32GtS)
		fc.c.Op(opI32And)
		fc.c.If(tVoid)
		fc.pushFrame(ctrlIf, -1)
		fc.c.LocalGet(fc.stackI32[aIdx])
		fc.c.LocalGet(fc.stackI32[bIdx])
		fc.c.Op(opI32RemS)
		fc.c.Op(opF64ConvertI32S)
		fc.c.LocalSet(fc.stackF64[aIdx])
		fc.c.Else()
		fc.emitEnsureStackBoxed(aIdx, aT)
		fc.emitEnsureStackBoxed(bIdx, bT)
		fc.emitBinarySlow(ci, rtabi.BinaryArith, int32(qjsbc.OpMod))
		fc.emitUnboxKnownNumberToF64(fc.stackSlot[aIdx], fc.stackF64[aIdx])
		fc.popFrame()
		fc.c.End()

		return
	}

	dst := fc.stackSlot[aIdx]
	aReg, bReg, borrowA, borrowB := fc.binOperandRegs(aIdx, bIdx)

	if !borrowA {
		fc.emitEnsureStackBoxed(aIdx, aT)
	}

	if !borrowB {
		fc.emitEnsureStackBoxed(bIdx, bT)
	}

	fc.emitBothIntCheck(aReg, bReg)
	fc.c.If(tVoid)
	fc.pushFrame(ctrlIf, -1)
	// Fast path only when a >= 0 && b > 0 (avoids -0, div-by-zero, INT32_MIN%-1).
	fc.c.LocalGet(aReg)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalTee(fc.tmpI0)
	fc.c.I32Const(0)
	fc.c.Op(opI32GeS)
	fc.c.LocalGet(bReg)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalTee(fc.tmpI1)
	fc.c.I32Const(0)
	fc.c.Op(opI32GtS)
	fc.c.Op(opI32And)
	fc.c.If(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.c.LocalGet(fc.tmpI0)
	fc.c.LocalGet(fc.tmpI1)
	fc.c.Op(opI32RemS)
	fc.c.Op(opI64ExtendI32U)
	fc.c.LocalSet(dst)
	fc.c.Else()
	fc.emitMaterializeBinInputs(aIdx, bIdx, aT, bT, borrowA, borrowB)
	fc.emitBinarySlow(ci, rtabi.BinaryArith, int32(qjsbc.OpMod))
	fc.popFrame()
	fc.c.End()
	fc.c.Else()
	fc.emitMaterializeBinInputs(aIdx, bIdx, aT, bT, borrowA, borrowB)
	fc.emitBinarySlow(ci, rtabi.BinaryArith, int32(qjsbc.OpMod))
	fc.popFrame()
	fc.c.End()

	if outT.isUnboxedF64() {
		fc.emitUnboxKnownNumberToF64(dst, fc.stackF64[aIdx])
	}
}

const bitFastF64Limit = 4503599627370496.0 // 2^52: exact integer truncation to int64 -> mod 2^32

func (fc *funcCompiler) emitBitOp(ci *cfgInst) {
	aIdx := ci.depth - 2
	bIdx := ci.depth - 1
	aT, bT := fc.inType(aIdx), fc.inType(bIdx)
	outT := fc.outType(aIdx)
	op := ci.inst.Op

	if aT.isUnboxedI32() && bT.isUnboxedI32() {
		if op == qjsbc.OpShr && outT.isUnboxedF64() {
			fc.c.LocalGet(fc.stackI32[aIdx])
			fc.c.LocalGet(fc.stackI32[bIdx])
			fc.c.Op(opI32ShrU)
			fc.c.Op(opF64ConvertI32U)
			fc.c.LocalSet(fc.stackF64[aIdx])

			return
		}

		if op != qjsbc.OpShr && outT.isUnboxedI32() {
			fc.c.LocalGet(fc.stackI32[aIdx])
			fc.c.LocalGet(fc.stackI32[bIdx])
			fc.emitRawBitOpI32(op)
			fc.c.LocalSet(fc.stackI32[aIdx])

			return
		}
	}

	if outT.isUnboxedI32() || (op == qjsbc.OpShr && outT.isUnboxedF64()) {
		fc.emitBitOpUnboxedMixed(ci)

		return
	}

	dst := fc.stackSlot[aIdx]
	aReg, bReg, borrowA, borrowB := fc.binOperandRegs(aIdx, bIdx)

	if !borrowA {
		fc.emitEnsureStackBoxed(aIdx, aT)
	}

	if !borrowB {
		fc.emitEnsureStackBoxed(bIdx, bT)
	}

	fc.emitBothIntCheck(aReg, bReg)
	fc.c.If(tVoid)
	fc.pushFrame(ctrlIf, -1)

	fc.c.LocalGet(aReg)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalGet(bReg)
	fc.c.Op(opI32WrapI64)
	fc.emitBitOpI32(op)
	fc.c.LocalSet(dst)

	fc.c.Else()

	// Fast path 2: both operands are numbers (e.g. `x | 0` on float64 in advect/crypto)
	// with finite magnitude < 2^52, where ToInt32(d) == i32.wrap_i64(i64.trunc_sat_f64_s(d)).
	fc.c.Block(tVoid) // $bit_done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.Block(tVoid) // $bit_slow
	fc.pushFrame(ctrlBlock, -1)

	fc.emitIsNumber(aReg)
	fc.emitIsNumber(bReg)
	fc.c.Op(opI32And)
	fc.c.Op(opI32Eqz)
	fc.c.BrIf(0) // -> $bit_slow

	fc.emitNumberToInt32OrSlow(aReg, fc.tmpI0)
	fc.emitNumberToInt32OrSlow(bReg, fc.tmpI1)

	fc.c.LocalGet(fc.tmpI0)
	fc.c.LocalGet(fc.tmpI1)
	fc.emitBitOpI32(op)
	fc.c.LocalSet(dst)
	fc.c.Br(1) // -> $bit_done

	fc.popFrame()
	fc.c.End() // $bit_slow

	fc.emitMaterializeBinInputs(aIdx, bIdx, aT, bT, borrowA, borrowB)
	fc.emitBinarySlow(ci, rtabi.BinaryBit, int32(op))

	fc.popFrame()
	fc.c.End() // $bit_done

	fc.popFrame()
	fc.c.End()
}

func (fc *funcCompiler) emitBitOpI32(op qjsbc.Op) {
	switch op {
	case qjsbc.OpShl:
		fc.c.Op(opI32Shl)
		fc.c.Op(opI64ExtendI32U)
	case qjsbc.OpSar:
		fc.c.Op(opI32ShrS)
		fc.c.Op(opI64ExtendI32U)
	case qjsbc.OpShr:
		fc.c.Op(opI32ShrU)
		fc.c.LocalTee(fc.tmpI0)
		fc.c.I32Const(0)
		fc.c.Op(opI32LtS)
		fc.c.If(tI64)
		fc.c.LocalGet(fc.tmpI0)
		fc.c.Op(opF64ConvertI32U)
		fc.c.LocalSet(fc.tmpF0)
		fc.emitBoxF64ToJSValue(fc.tmpF0)
		fc.c.Else()
		fc.c.LocalGet(fc.tmpI0)
		fc.c.Op(opI64ExtendI32U)
		fc.c.End()
	case qjsbc.OpAnd:
		fc.c.Op(opI32And)
		fc.c.Op(opI64ExtendI32U)
	case qjsbc.OpOr:
		fc.c.Op(opI32Or)
		fc.c.Op(opI64ExtendI32U)
	case qjsbc.OpXor:
		fc.c.Op(opI32Xor)
		fc.c.Op(opI64ExtendI32U)
	}
}

// emitNumberToInt32OrSlow converts a known number (JS_TAG_INT or JS_TAG_FLOAT64)
// to JS ToInt32 in dstI32, branching to label 0 ($slow) if float64 is NaN, Inf,
// or |d| >= 2^52.
func (fc *funcCompiler) emitNumberToInt32OrSlow(valSlot, dstI32 uint32) {
	fc.emitIsInt(valSlot)
	fc.c.If(tI32)
	fc.c.LocalGet(valSlot)
	fc.c.Op(opI32WrapI64)
	fc.c.Else()
	fc.c.LocalGet(valSlot)
	fc.c.U64Const(rtabi.Float64TagAddend << 32)
	fc.c.Op(opI64Add)
	fc.c.Op(opF64ReinterpretI64)
	fc.c.LocalTee(fc.tmpF0)
	fc.c.Op(opF64Abs)
	fc.c.F64Const(bitFastF64Limit)
	fc.c.Op(opF64Lt)
	fc.c.Op(opI32Eqz)
	fc.c.BrIf(1) // inside else -> label 1 is outer $bit_slow
	fc.c.LocalGet(fc.tmpF0)
	fc.c.FC(fcI64TruncSatF64S)
	fc.c.Op(opI32WrapI64)
	fc.c.End()
	fc.c.LocalSet(dstI32)
}

func (fc *funcCompiler) emitRelCmp(ci *cfgInst) {
	a := fc.stackSlot[ci.depth-2]
	fc.emitCmpBoolI32(ci)
	fc.emitBoxBool()
	fc.c.LocalSet(a)
}

func (fc *funcCompiler) emitEqCmp(ci *cfgInst) {
	a := fc.stackSlot[ci.depth-2]
	fc.emitCmpBoolI32(ci)
	fc.emitBoxBool()
	fc.c.LocalSet(a)
}

// emitCmpBoolI32 evaluates a relational or equality comparison consuming
// stackSlot[depth-2] and stackSlot[depth-1] and leaves an i32 (0 or 1) on the
// Wasm stack. Used both by standalone comparisons and fused cmp+branch exits.
func (fc *funcCompiler) emitCmpBoolI32(ci *cfgInst) {
	aIdx := ci.depth - 2
	bIdx := ci.depth - 1

	if _, isNeg, ok := fc.matchTypeofLitCmp(fc.curInstIdx - 2); ok {
		// OpTypeof at curInstIdx-2 computed `typeof(x) == targetAtom` as
		// JSFalse/JSTrue in stackSlot[aIdx], and OpPushAtomValue at
		// curInstIdx-1 was skipped (leaving non-RC JSUndefined in stackSlot[bIdx]).
		fc.c.LocalGet(fc.stackSlot[aIdx])
		fc.c.Op(opI32WrapI64)

		if isNeg {
			fc.c.Op(opI32Eqz)
		}

		return
	}

	aT, bT := fc.inType(aIdx), fc.inType(bIdx)
	op := ci.inst.Op

	if aT.isUnboxedI32() && bT.isUnboxedI32() {
		fc.c.LocalGet(fc.stackI32[aIdx])
		fc.c.LocalGet(fc.stackI32[bIdx])
		fc.emitIntCmpOp(op)

		return
	}

	if aT.isNum() && bT.isNum() {
		fc.emitPushStackF64(aIdx, aT)
		fc.emitPushStackF64(bIdx, bT)
		fc.emitFloatCmpOp(op)

		return
	}

	if aT.isNum() || bT.isNum() {
		fc.emitCmpMixedNum(ci, aIdx, bIdx, aT, bT)

		return
	}

	aReg, bReg, borrowA, borrowB := fc.binOperandRegs(aIdx, bIdx)
	isStrict := op == qjsbc.OpStrictEq || op == qjsbc.OpStrictNeq
	isEqOp := isStrict || op == qjsbc.OpEq || op == qjsbc.OpNeq

	if isStrict {
		// Fast path 1 (strict): int / bool / null / undefined (tags 0..3) are
		// strictly equal iff their 64-bit NaN-boxed representations match.
		fc.c.LocalGet(aReg)
		fc.c.LocalGet(bReg)
		fc.c.Op(opI64Or)
		fc.c.U64Const(4 << 32)
		fc.c.Op(opI64LtU)
	} else {
		fc.emitBothIntCheck(aReg, bReg)
	}

	fc.c.If(tI32)
	fc.pushFrame(ctrlIf, -1)

	switch op {
	case qjsbc.OpEq, qjsbc.OpStrictEq:
		fc.c.LocalGet(aReg)
		fc.c.LocalGet(bReg)
		fc.c.Op(opI64Eq)
	case qjsbc.OpNeq, qjsbc.OpStrictNeq:
		fc.c.LocalGet(aReg)
		fc.c.LocalGet(bReg)
		fc.c.Op(opI64Ne)
	default:
		fc.c.LocalGet(aReg)
		fc.c.Op(opI32WrapI64)
		fc.c.LocalGet(bReg)
		fc.c.Op(opI32WrapI64)
		fc.emitIntRelOp(op)
	}

	fc.c.Else()

	fc.c.Block(tI32) // $cmp_done (returns i32)
	fc.pushFrame(ctrlBlock, -1)
	fc.c.Block(tVoid) // $cmp_slow
	fc.pushFrame(ctrlBlock, -1)

	if isEqOp {
		skipFreeA := borrowA || aT.isNonRC()
		skipFreeB := borrowB || bT.isNonRC()
		fc.emitEqObjAndNullishFast(aReg, bReg, skipFreeA, skipFreeB, op, 1)
		fc.emitEqStringFast(aReg, bReg, skipFreeA, skipFreeB, op, 0, 1)
	}

	fc.emitUnboxNumberToF64OrSlow(aReg, fc.tmpF0, 0)
	fc.emitUnboxNumberToF64OrSlow(bReg, fc.tmpF1, 0)
	fc.c.LocalGet(fc.tmpF0)
	fc.c.LocalGet(fc.tmpF1)
	fc.emitFloatCmpOp(op)
	fc.c.Br(1) // -> $cmp_done with i32 result
	fc.popFrame()
	fc.c.End() // $cmp_slow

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

	fc.popFrame()
	fc.c.End() // $cmp_done
	fc.popFrame()
	fc.c.End()
}

// instanceofMaxInlineHops bounds the inline prototype chain walk before falling
// back to C (which also handles arbitrarily deep chains and interrupt polling).
const instanceofMaxInlineHops = 8

// emitInstanceof lowers OpInstanceof with a 4-way inline IC on the constructor
// shape, verifying ES2023 RHS invariants before short-circuiting primitive LHS
// values and walking the prototype chain inline for objects.
func (fc *funcCompiler) emitInstanceof(ci *cfgInst) {
	aIdx := ci.depth - 2
	bIdx := ci.depth - 1
	aT, bT := fc.inType(aIdx), fc.inType(bIdx)
	dst := fc.stackSlot[aIdx]
	aReg, bReg, borrowA, borrowB := fc.binOperandRegs(aIdx, bIdx)

	if !fc.icFastEnabled(ci) {
		fc.emitMaterializeBinInputs(aIdx, bIdx, aT, bT, borrowA, borrowB)
		fc.emitBinarySlow(ci, rtabi.Cmp, int32(qjsbc.OpInstanceof))

		return
	}

	if !borrowA {
		fc.emitEnsureStackBoxed(aIdx, aT)
	}

	if !borrowB {
		fc.emitEnsureStackBoxed(bIdx, bT)
	}

	skipFreeA := borrowA || aT.isNonRC()
	skipFreeB := borrowB || bT.isNonRC()

	fc.mod.NeedMemory = true
	fc.c.Block(tVoid) // $done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.Block(tVoid) // $slow
	fc.pushFrame(ctrlBlock, -1)

	fc.emitInstanceofRHSGuard(ci, bReg)

	// Primitive LHS fast path (only after RHS guard confirmed standard function + object .prototype).
	fc.c.LocalGet(aReg)
	fc.c.U64Const(rtabi.ObjectTagThreshold)
	fc.c.Op(opI64LtU)
	fc.c.If(tVoid)

	if !skipFreeA {
		fc.emitFreeIfRC(aReg)
	}

	if !skipFreeB {
		fc.emitFreeKnownObj(bReg, fc.tmpPtr)
	}

	fc.c.U64Const(rtabi.JSFalse)
	fc.c.LocalSet(dst)
	fc.c.Br(2) // -> $done
	fc.c.End()

	// Object LHS: walk prototype chain inline up to instanceofMaxInlineHops.
	fc.emitInstanceofProtoWalk(aReg, 0)
	fc.c.LocalSet(fc.tmpRes)

	if !skipFreeA {
		fc.emitFreeKnownRC(aReg, 0, false)
	}

	if !skipFreeB {
		fc.emitFreeKnownRC(bReg, 0, false)
	}

	fc.c.LocalGet(fc.tmpRes)
	fc.c.LocalSet(dst)
	fc.c.Br(1) // -> $done

	fc.popFrame()
	fc.c.End() // $slow

	if borrowA {
		fc.emitMaterializeBorrowedSlot(aIdx, aReg)
	}

	if borrowB {
		fc.emitMaterializeBorrowedSlot(bIdx, bReg)
	}

	fc.emitUpdateCurPC()
	fc.mod.UseRT(rtabi.InstanceofIC)
	fc.c.LocalGet(paramCtx)
	fc.c.LocalGet(fc.stackSlot[aIdx])
	fc.c.LocalGet(fc.stackSlot[bIdx])
	fc.emitICPtr(ci)
	fc.c.CallRT(rtabi.InstanceofIC)
	fc.c.LocalTee(fc.tmpRes)
	fc.c.LocalSet(dst)
	fc.emitCheckException(fc.tmpRes, ci.depth-2, ci.catches)

	fc.popFrame()
	fc.c.End() // $done
}

// emitInstanceofRHSGuard validates the RHS constructor against the 4-way IC,
// loads its current .prototype property dynamically, and leaves rhs_ptr in
// tmpPtr and proto_ptr in tmpI1 (branching to label 0 = $slow on any miss).
func (fc *funcCompiler) emitInstanceofRHSGuard(ci *cfgInst, bReg uint32) {
	fc.c.LocalGet(paramICData)
	fc.c.Op(opI32Eqz)
	fc.c.BrIf(0)

	fc.emitInstanceofRHSHeaderCheck(bReg, 0)
	fc.c.LocalTee(fc.tmpI0)
	fc.c.Op(opI32Eqz)
	fc.c.BrIf(0)

	fc.c.LocalGet(paramICData)

	if off := uint32(ci.icIndex) * fc.abi.SizeofPropIC; off != 0 {
		fc.c.I32Const(int32(off))
		fc.c.Op(opI32Add)
	}

	fc.c.LocalSet(fc.tmpI1)
	fc.emitIC4WayMatch()

	fc.c.LocalGet(fc.fnRT)
	fc.c.Mem(opI32Load, 2, fc.abi.OffRTProtoEpoch)
	fc.c.LocalGet(fc.tmpI1)
	fc.c.Mem(opI32Load, 2, rtabi.OffICProtoEpoch)
	fc.c.Op(opI32Ne)
	fc.c.BrIf(0)

	// Always load rhs.prototype dynamically from the cached slot because .prototype is writable.
	fc.c.LocalGet(fc.tmpPtr)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjProp)
	fc.c.LocalGet(fc.tmpI1)
	fc.c.Mem(opI32Load, 2, rtabi.OffICSlotOffset)
	fc.c.Op(opI32Add)
	fc.c.Mem(opI64Load, 3, fc.abi.OffPropValue)
	fc.c.LocalTee(fc.tmpRes)
	fc.c.U64Const(rtabi.ObjectTagThreshold)
	fc.c.Op(opI64LtU)
	fc.c.BrIf(0)

	fc.c.LocalGet(fc.tmpRes)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalSet(fc.tmpI1)
}

// emitInstanceofRHSHeaderCheck validates that rhsReg is a JS_TAG_OBJECT of
// class JS_CLASS_BYTECODE_FUNCTION, stores its JSObject* in tmpPtr, and leaves
// its shape->shape_id (i32) on the Wasm stack, branching to missDepth on miss.
// Shared by emitInstanceofRHSGuard and emitInlineInstanceof.
func (fc *funcCompiler) emitInstanceofRHSHeaderCheck(rhsReg, missDepth uint32) {
	fc.c.LocalGet(rhsReg)
	fc.c.U64Const(rtabi.ObjectTagThreshold)
	fc.c.Op(opI64LtU)
	fc.c.BrIf(missDepth)

	fc.c.LocalGet(rhsReg)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalTee(fc.tmpPtr)
	fc.c.Mem(opI32Load16U, 1, fc.abi.OffObjClassID)
	fc.c.I32Const(int32(fc.abi.ClassBytecodeFunction))
	fc.c.Op(opI32Ne)
	fc.c.BrIf(missDepth)

	fc.c.LocalGet(fc.tmpPtr)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjShape)
	fc.c.Mem(opI32Load, 2, fc.abi.OffShapeID)
}

// emitInstanceofProtoWalk walks the prototype chain of JS_TAG_OBJECT aReg
// looking for proto_ptr in tmpI1, pushing JSTrue or JSFalse on the Wasm stack
// or branching to missDepth (measured outside $walk_done) if a Proxy/exotic
// null-proto or deep chain is hit. Shared by emitInstanceof and
// emitInlineInstanceof.
func (fc *funcCompiler) emitInstanceofProtoWalk(aReg, missDepth uint32) {
	fc.c.LocalGet(aReg)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalSet(fc.tmpI0)
	fc.c.I32Const(instanceofMaxInlineHops)
	fc.c.LocalSet(fc.rcCnt)

	fc.c.Block(tI64) // $walk_done (label 0 = $walk_done, miss = missDepth+1)
	fc.c.Loop(tVoid) // $walk_loop (label 0 = $walk_loop, label 1 = $walk_done, miss = missDepth+2)

	fc.c.LocalGet(fc.tmpI0)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjShape)
	fc.c.Mem(opI32Load, 2, fc.abi.OffShapeProto)
	fc.c.LocalTee(fc.tmpPtr)
	fc.c.Op(opI32Eqz)
	fc.c.If(tVoid)
	// JS_CLASS_PROXY always has shape->proto == NULL and is_exotic != 0; defer to C.
	fc.c.LocalGet(fc.tmpI0)
	fc.c.Mem(opI32Load8U, 0, fc.abi.OffObjIsExoticByte)
	fc.c.I32Const(int32(fc.abi.MaskObjIsExotic))
	fc.c.Op(opI32And)
	fc.c.BrIf(missDepth + 3)
	fc.c.U64Const(rtabi.JSFalse)
	fc.c.Br(2) // -> $walk_done
	fc.c.End()

	fc.c.LocalGet(fc.tmpPtr)
	fc.c.LocalGet(fc.tmpI1)
	fc.c.Op(opI32Eq)
	fc.c.If(tVoid)
	fc.c.U64Const(rtabi.JSTrue)
	fc.c.Br(2) // -> $walk_done
	fc.c.End()

	fc.c.LocalGet(fc.tmpPtr)
	fc.c.LocalSet(fc.tmpI0)
	fc.c.LocalGet(fc.rcCnt)
	fc.c.I32Const(1)
	fc.c.Op(opI32Sub)
	fc.c.LocalTee(fc.rcCnt)
	fc.c.BrIf(0) // -> $walk_loop
	fc.c.Br(missDepth + 2)

	fc.c.End() // $walk_loop
	fc.c.Op(opUnreachable)
	fc.c.End() // $walk_done
}

// emitEqObjAndNullishFast handles object-object pointer equality and
// null/undefined equality inline, branching to doneDepth (measured outside each
// if) with the final i32 result (0 or 1). Shared by emitCmpBoolI32 and
// emitInlineEqCmp.
func (fc *funcCompiler) emitEqObjAndNullishFast(
	a, b uint32,
	skipFreeA, skipFreeB bool,
	op qjsbc.Op,
	doneDepth uint32,
) {
	// Both operands are JS_TAG_OBJECT iff (a & b) >= ObjectTagThreshold.
	// Two objects are equal (== and ===) iff they share the same pointer.
	fc.c.LocalGet(a)
	fc.c.LocalGet(b)
	fc.c.Op(opI64And)
	fc.c.U64Const(rtabi.ObjectTagThreshold)
	fc.c.Op(opI64GeU)
	fc.c.If(tVoid)
	fc.c.LocalGet(a)
	fc.c.LocalGet(b)

	if op == qjsbc.OpEq || op == qjsbc.OpStrictEq {
		fc.c.Op(opI64Eq)
	} else {
		fc.c.Op(opI64Ne)
	}

	fc.c.LocalSet(fc.tmpI0)

	if !skipFreeA {
		fc.emitFreeKnownRC(a, 0, false)
	}

	if !skipFreeB {
		fc.emitFreeKnownRC(b, 0, false)
	}

	fc.c.LocalGet(fc.tmpI0)
	fc.c.Br(doneDepth + 1)
	fc.c.End()

	// Either operand is JSNull or JSUndefined (HTMLDDA is unused in qngg).
	// (v & ^uint64(1<<32)) == JSNull matches exclusively JSNull and JSUndefined.
	const nullishMask = ^uint64(1 << 32)

	fc.c.LocalGet(a)
	fc.c.U64Const(nullishMask)
	fc.c.Op(opI64And)
	fc.c.U64Const(rtabi.JSNull)
	fc.c.Op(opI64Eq)
	fc.c.LocalTee(fc.tmpI0)
	fc.c.LocalGet(b)
	fc.c.U64Const(nullishMask)
	fc.c.Op(opI64And)
	fc.c.U64Const(rtabi.JSNull)
	fc.c.Op(opI64Eq)
	fc.c.LocalTee(fc.tmpI1)
	fc.c.Op(opI32Or)
	fc.c.If(tVoid)

	switch op {
	case qjsbc.OpEq:
		fc.c.LocalGet(fc.tmpI0)
		fc.c.LocalGet(fc.tmpI1)
		fc.c.Op(opI32And)
	case qjsbc.OpNeq:
		fc.c.LocalGet(fc.tmpI0)
		fc.c.LocalGet(fc.tmpI1)
		fc.c.Op(opI32And)
		fc.c.Op(opI32Eqz)
	case qjsbc.OpStrictEq:
		fc.c.LocalGet(a)
		fc.c.LocalGet(b)
		fc.c.Op(opI64Eq)
	case qjsbc.OpStrictNeq:
		fc.c.LocalGet(a)
		fc.c.LocalGet(b)
		fc.c.Op(opI64Ne)
	}

	fc.c.LocalSet(fc.tmpI0)

	if !skipFreeA {
		fc.emitFreeIfRC(a)
	}

	if !skipFreeB {
		fc.emitFreeIfRC(b)
	}

	fc.c.LocalGet(fc.tmpI0)
	fc.c.Br(doneDepth + 1)
	fc.c.End()
}

// emitEqStringFast handles JS_TAG_STRING equality (===, !==, ==, !=) inline:
//   - identical JSString* pointer -> immediate true (=== / ==) or false (!== / !=),
//   - unequal UTF-16 lengths -> immediate false / true,
//   - distinct pointers where both are interned JS_ATOM_TYPE_STRING atoms ->
//     immediate false / true.
//
// Ropes, equal-length non-atom strings, and symbol descriptions (atom_type !=
// JS_ATOM_TYPE_STRING) branch to missDepth (measured outside the outer if).
// Shared by emitCmpBoolI32 and emitInlineEqCmp.
func (fc *funcCompiler) emitEqStringFast(
	a, b uint32,
	skipFreeA, skipFreeB bool,
	op qjsbc.Op,
	missDepth, doneDepth uint32,
) {
	eqRes := int32(0)
	neqRes := int32(1)

	if op == qjsbc.OpEq || op == qjsbc.OpStrictEq {
		eqRes = 1
		neqRes = 0
	}

	// Both operands are JS_TAG_STRING iff ((tag(a) ^ TagString) | (tag(b) ^ TagString)) == 0.
	fc.c.LocalGet(a)
	fc.c.I64Const(32)
	fc.c.Op(opI64ShrU)
	fc.c.Op(opI32WrapI64)
	fc.c.I32Const(rtabi.TagString)
	fc.c.Op(opI32Xor)
	fc.c.LocalGet(b)
	fc.c.I64Const(32)
	fc.c.Op(opI64ShrU)
	fc.c.Op(opI32WrapI64)
	fc.c.I32Const(rtabi.TagString)
	fc.c.Op(opI32Xor)
	fc.c.Op(opI32Or)
	fc.c.Op(opI32Eqz)
	fc.c.If(tVoid) // inside outer if: miss = missDepth+1, done = doneDepth+1

	// Fast path 1: identical JSString* pointer -> always equal.
	fc.c.LocalGet(a)
	fc.c.LocalGet(b)
	fc.c.Op(opI64Eq)
	fc.c.If(tVoid) // inside inner if: done = doneDepth+2

	if !skipFreeA {
		fc.emitFreeKnownRC(a, 0, false)
	}

	if !skipFreeB {
		fc.emitFreeKnownRC(b, 0, false)
	}

	fc.c.I32Const(eqRes)
	fc.c.Br(doneDepth + 2)
	fc.c.End()

	// Fast path 2: unequal lengths or dual JS_ATOM_TYPE_STRING atoms -> unequal.
	if fc.abi.StrLenMask != 0 {
		fc.mod.NeedMemory = true
		fc.c.LocalGet(a)
		fc.c.Op(opI32WrapI64)
		fc.c.LocalTee(fc.tmpPtr)
		fc.c.Mem(opI32Load, 2, fc.abi.OffStrLen)

		if fc.abi.StrLenShift != 0 {
			fc.c.I32Const(int32(fc.abi.StrLenShift))
			fc.c.Op(opI32ShrU)
		}

		if fc.abi.StrLenMask != 0xffffffff {
			fc.c.I32Const(int32(fc.abi.StrLenMask))
			fc.c.Op(opI32And)
		}

		fc.c.LocalGet(b)
		fc.c.Op(opI32WrapI64)
		fc.c.LocalTee(fc.tmpI1)
		fc.c.Mem(opI32Load, 2, fc.abi.OffStrLen)

		if fc.abi.StrLenShift != 0 {
			fc.c.I32Const(int32(fc.abi.StrLenShift))
			fc.c.Op(opI32ShrU)
		}

		if fc.abi.StrLenMask != 0xffffffff {
			fc.c.I32Const(int32(fc.abi.StrLenMask))
			fc.c.Op(opI32And)
		}

		fc.c.Op(opI32Ne)

		if fc.abi.MaskStrAtomType != 0 {
			fc.c.LocalGet(fc.tmpPtr)
			fc.c.Mem(opI32Load8U, 0, fc.abi.OffStrAtomTypeByte)
			fc.c.I32Const(int32(fc.abi.MaskStrAtomType))
			fc.c.Op(opI32And)
			fc.c.I32Const(int32(fc.abi.ValStrAtomTypeString))
			fc.c.Op(opI32Eq)

			fc.c.LocalGet(fc.tmpI1)
			fc.c.Mem(opI32Load8U, 0, fc.abi.OffStrAtomTypeByte)
			fc.c.I32Const(int32(fc.abi.MaskStrAtomType))
			fc.c.Op(opI32And)
			fc.c.I32Const(int32(fc.abi.ValStrAtomTypeString))
			fc.c.Op(opI32Eq)

			fc.c.Op(opI32And)
			fc.c.Op(opI32Or)
		}

		fc.c.If(tVoid) // inside inner if: done = doneDepth+2

		if !skipFreeA {
			fc.emitFreeKnownRC(a, fc.tmpPtr, true)
		}

		if !skipFreeB {
			fc.emitFreeKnownRC(b, fc.tmpI1, true)
		}

		fc.c.I32Const(neqRes)
		fc.c.Br(doneDepth + 2)
		fc.c.End()
	}

	// Both operands are strings (not numbers): branch to slow/abort path.
	fc.c.Br(missDepth + 1)
	fc.c.End()
}

func (fc *funcCompiler) emitIntRelOp(op qjsbc.Op) {
	switch op {
	case qjsbc.OpLt:
		fc.c.Op(opI32LtS)
	case qjsbc.OpLte:
		fc.c.Op(opI32LeS)
	case qjsbc.OpGt:
		fc.c.Op(opI32GtS)
	case qjsbc.OpGte:
		fc.c.Op(opI32GeS)
	}
}

func (fc *funcCompiler) emitFloatCmpOp(op qjsbc.Op) {
	switch op {
	case qjsbc.OpLt:
		fc.c.Op(opF64Lt)
	case qjsbc.OpLte:
		fc.c.Op(opF64Le)
	case qjsbc.OpGt:
		fc.c.Op(opF64Gt)
	case qjsbc.OpGte:
		fc.c.Op(opF64Ge)
	case qjsbc.OpEq, qjsbc.OpStrictEq:
		fc.c.Op(opF64Eq)
	case qjsbc.OpNeq, qjsbc.OpStrictNeq:
		fc.c.Op(opF64Ne)
	}
}

func (fc *funcCompiler) emitBinarySlow(ci *cfgInst, helper rtabi.Import, opCode int32) {
	a := fc.stackSlot[ci.depth-2]
	b := fc.stackSlot[ci.depth-1]

	fc.emitUpdateCurPC()
	fc.mod.UseRT(helper)
	fc.c.LocalGet(paramCtx)
	fc.c.I32Const(opCode)
	fc.c.LocalGet(a)
	fc.c.LocalGet(b)
	fc.c.CallRT(helper)
	fc.c.LocalTee(fc.tmpRes)
	fc.c.LocalSet(a)
	fc.emitCheckException(fc.tmpRes, ci.depth-2, ci.catches)
}

func (fc *funcCompiler) emitNeg(ci *cfgInst) {
	idx := ci.depth - 1
	inT := fc.inType(idx)

	if inT.isNum() && fc.outType(idx).isUnboxedF64() {
		fc.emitPushStackF64(idx, inT)
		fc.c.Op(opF64Neg)
		fc.c.LocalSet(fc.stackF64[idx])

		return
	}

	dst := fc.stackSlot[idx]
	src := dst
	borrowed := fc.activeUnaryBorrow.valid

	if borrowed {
		src = fc.activeUnaryBorrow.reg
	} else {
		fc.emitEnsureStackBoxed(idx, inT)
	}

	fc.emitIsInt(src)
	fc.c.If(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.c.LocalGet(src)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalTee(fc.tmpI0)
	fc.c.Op(opI32Eqz)
	fc.c.If(tI64)
	fc.c.U64Const(rtabi.JSNegZero)
	fc.c.Else()
	fc.c.LocalGet(fc.tmpI0)
	fc.c.I32Const(-0x80000000)
	fc.c.Op(opI32Eq)
	fc.c.If(tI64)
	fc.c.U64Const(rtabi.BoxFloat64(2147483648.0))
	fc.c.Else()
	fc.c.I32Const(0)
	fc.c.LocalGet(fc.tmpI0)
	fc.c.Op(opI32Sub)
	fc.c.Op(opI64ExtendI32U)
	fc.c.End()
	fc.c.End()
	fc.c.LocalSet(dst)

	fc.c.Else()

	fc.emitIsFloat64(src)
	fc.c.If(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.c.LocalGet(src)
	fc.c.U64Const(rtabi.Float64TagAddend << 32)
	fc.c.Op(opI64Add)
	fc.c.Op(opF64ReinterpretI64)
	fc.c.Op(opF64Neg)
	fc.c.LocalSet(fc.tmpF0)
	fc.emitBoxF64ToJSValue(fc.tmpF0)
	fc.c.LocalSet(dst)
	fc.c.Else()

	if borrowed {
		fc.emitMaterializeBorrowedSlot(idx, src)
	}

	fc.emitUnarySlow(ci, qjsbc.OpNeg)
	fc.popFrame()
	fc.c.End()
	fc.popFrame()
	fc.c.End()
}

func (fc *funcCompiler) emitPlus(ci *cfgInst) {
	idx := ci.depth - 1
	inT := fc.inType(idx)

	if inT.isNum() && fc.outType(idx).isUnboxedF64() {
		fc.emitPushStackF64(idx, inT)
		fc.c.LocalSet(fc.stackF64[idx])

		return
	}

	dst := fc.stackSlot[idx]
	src := dst
	borrowed := fc.activeUnaryBorrow.valid

	if borrowed {
		src = fc.activeUnaryBorrow.reg
	} else {
		fc.emitEnsureStackBoxed(idx, inT)
	}

	if fc.outType(idx).isUnboxedF64() {
		fc.c.Block(tVoid) // $done
		fc.pushFrame(ctrlBlock, -1)
		fc.c.Block(tVoid) // $slow
		fc.pushFrame(ctrlBlock, -1)
		fc.emitUnboxNumberToF64OrSlow(src, fc.stackF64[idx], 0)
		fc.c.Br(1)
		fc.popFrame()
		fc.c.End() // $slow

		if borrowed {
			fc.emitMaterializeBorrowedSlot(idx, src)
		}

		fc.emitUnarySlow(ci, qjsbc.OpPlus)
		fc.emitUnboxKnownNumberToF64(dst, fc.stackF64[idx])
		fc.popFrame()
		fc.c.End() // $done

		return
	}

	fc.emitIsNumber(src)
	fc.c.If(tVoid)
	fc.pushFrame(ctrlIf, -1)

	if borrowed {
		fc.c.LocalGet(src)
		fc.c.LocalSet(dst)
	}

	fc.c.Else()

	if borrowed {
		fc.emitMaterializeBorrowedSlot(idx, src)
	}

	fc.emitUnarySlow(ci, qjsbc.OpPlus)
	fc.popFrame()
	fc.c.End()
}

func (fc *funcCompiler) emitIncDec(ci *cfgInst, isInc bool) {
	idx := ci.depth - 1
	inT := fc.inType(idx)

	if inT.isNum() && fc.outType(idx).isUnboxedF64() {
		fc.emitPushStackF64(idx, inT)

		if isInc {
			fc.c.F64Const(1.0)
		} else {
			fc.c.F64Const(-1.0)
		}

		fc.c.Op(opF64Add)
		fc.c.LocalSet(fc.stackF64[idx])

		return
	}

	dst := fc.stackSlot[idx]
	src := dst
	borrowed := fc.activeUnaryBorrow.valid

	if borrowed {
		src = fc.activeUnaryBorrow.reg
	} else {
		fc.emitEnsureStackBoxed(idx, inT)
	}

	bound := int32(0x7fffffff)
	delta := int32(1)
	op := qjsbc.OpInc

	if !isInc {
		bound = -0x80000000
		delta = -1
		op = qjsbc.OpDec
	}

	slow := func() {
		if borrowed {
			fc.emitMaterializeBorrowedSlot(idx, src)
		}

		fc.emitUnarySlow(ci, op)
	}

	fc.emitIsInt(src)
	fc.c.If(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.c.LocalGet(src)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalTee(fc.tmpI0)
	fc.c.I32Const(bound)
	fc.c.Op(opI32Ne)
	fc.c.If(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.c.LocalGet(fc.tmpI0)
	fc.c.I32Const(delta)
	fc.c.Op(opI32Add)
	fc.c.Op(opI64ExtendI32U)
	fc.c.LocalSet(dst)
	fc.c.Else()
	slow()
	fc.popFrame()
	fc.c.End()
	fc.c.Else()
	slow()
	fc.popFrame()
	fc.c.End()
}

func (fc *funcCompiler) emitPostIncDec(ci *cfgInst, isInc bool) {
	oldIdx := ci.depth - 1
	newIdx := ci.depth
	inT := fc.inType(oldIdx)

	if inT.isNum() && fc.outType(oldIdx).isUnboxedF64() && fc.outType(newIdx).isUnboxedF64() {
		fc.emitPushStackF64(oldIdx, inT)
		fc.c.LocalTee(fc.stackF64[oldIdx])

		if isInc {
			fc.c.F64Const(1.0)
		} else {
			fc.c.F64Const(-1.0)
		}

		fc.c.Op(opF64Add)
		fc.c.LocalSet(fc.stackF64[newIdx])

		return
	}

	oldSlot := fc.stackSlot[oldIdx]
	newSlot := fc.stackSlot[newIdx]
	src := oldSlot
	borrowed := fc.activeUnaryBorrow.valid

	if borrowed {
		src = fc.activeUnaryBorrow.reg
	} else {
		fc.emitEnsureStackBoxed(oldIdx, inT)
	}

	bound := int32(0x7fffffff)
	delta := int32(1)
	op := qjsbc.OpPostInc

	if !isInc {
		bound = -0x80000000
		delta = -1
		op = qjsbc.OpPostDec
	}

	slow := func() {
		if borrowed {
			fc.emitMaterializeBorrowedSlot(oldIdx, src)
		}

		fc.emitUpdateCurPC()
		fc.emitAllocTempSP(1)
		fc.mod.UseRT(rtabi.PostInc)
		fc.c.LocalGet(paramCtx)
		fc.c.I32Const(int32(op))
		fc.c.LocalGet(oldSlot)
		fc.c.LocalGet(fc.tmpPtr)
		fc.c.CallRT(rtabi.PostInc)
		fc.c.LocalSet(fc.tmpRes)
		fc.c.LocalGet(fc.tmpPtr)
		fc.c.Mem(opI64Load, 3, 0)
		fc.c.LocalSet(fc.tmpA)
		fc.emitRestoreTempSP()
		fc.emitCheckException(fc.tmpRes, ci.depth-1, ci.catches)
		fc.c.LocalGet(fc.tmpA)
		fc.c.LocalSet(oldSlot)
		fc.c.LocalGet(fc.tmpRes)
		fc.c.LocalSet(newSlot)
	}

	fc.emitIsInt(src)
	fc.c.If(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.c.LocalGet(src)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalTee(fc.tmpI0)
	fc.c.I32Const(bound)
	fc.c.Op(opI32Ne)
	fc.c.If(tVoid)
	fc.pushFrame(ctrlIf, -1)

	if borrowed {
		fc.c.LocalGet(src)
		fc.c.LocalSet(oldSlot)
	}

	fc.c.LocalGet(fc.tmpI0)
	fc.c.I32Const(delta)
	fc.c.Op(opI32Add)
	fc.c.Op(opI64ExtendI32U)
	fc.c.LocalSet(newSlot)
	fc.c.Else()
	slow()
	fc.popFrame()
	fc.c.End()
	fc.c.Else()
	slow()
	fc.popFrame()
	fc.c.End()
}

func (fc *funcCompiler) emitIncDecLoc(ci *cfgInst, idx int, isInc bool) {
	if _, isCap := fc.locVarRef[idx]; !isCap && fc.varRepOf(idx) == repF64 {
		fc.c.LocalGet(fc.varF64[idx])

		if isInc {
			fc.c.F64Const(1.0)
		} else {
			fc.c.F64Const(-1.0)
		}

		fc.c.Op(opF64Add)
		fc.c.LocalSet(fc.varF64[idx])

		return
	}

	bound := int32(0x7fffffff)
	delta := int32(1)
	op := qjsbc.OpInc

	if !isInc {
		bound = -0x80000000
		delta = -1
		op = qjsbc.OpDec
	}

	slow := func() {
		// Dup local before slow call so JS valueOf sees live local.
		fc.emitUpdateCurPC()
		fc.emitDupIfRC(fc.tmpA)
		fc.mod.UseRT(rtabi.Unary)
		fc.c.LocalGet(paramCtx)
		fc.c.I32Const(int32(op))
		fc.c.LocalGet(fc.tmpA)
		fc.c.CallRT(rtabi.Unary)
		fc.c.LocalSet(fc.tmpRes)
		fc.emitCheckException(fc.tmpRes, ci.depth, ci.catches)
		fc.emitStoreVar(idx, fc.tmpRes)
	}

	fc.emitLoadVarBorrowed(idx, fc.tmpA)
	fc.emitIsInt(fc.tmpA)
	fc.c.If(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.c.LocalGet(fc.tmpA)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalTee(fc.tmpI0)
	fc.c.I32Const(bound)
	fc.c.Op(opI32Ne)
	fc.c.If(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.c.LocalGet(fc.tmpI0)
	fc.c.I32Const(delta)
	fc.c.Op(opI32Add)
	fc.c.Op(opI64ExtendI32U)
	fc.c.LocalSet(fc.tmpRes)
	// Fast path knows old value is int32 (non-RC), store directly.
	if vrIdx, isCap := fc.locVarRef[idx]; isCap {
		fc.mod.NeedMemory = true
		fc.emitVarRefPtr(vrIdx)
		fc.c.LocalGet(fc.tmpRes)
		fc.c.Mem(opI64Store, 3, fc.abi.OffVarRefValue)
	} else {
		fc.c.LocalGet(fc.tmpRes)
		fc.c.LocalSet(fc.varLocal[idx])
	}

	fc.c.Else()
	slow()
	fc.popFrame()
	fc.c.End()
	fc.c.Else()
	slow()
	fc.popFrame()
	fc.c.End()
}

func (fc *funcCompiler) emitAddLoc(ci *cfgInst, idx int) {
	rhsIdx := ci.depth - 1
	rhsT := fc.inType(rhsIdx)

	if _, isCap := fc.locVarRef[idx]; !isCap && fc.varRepOf(idx) == repF64 && rhsT.isNum() {
		fc.c.LocalGet(fc.varF64[idx])
		fc.emitPushStackF64(rhsIdx, rhsT)
		fc.c.Op(opF64Add)
		fc.c.LocalSet(fc.varF64[idx])

		return
	}

	fc.emitEnsureStackBoxed(rhsIdx, rhsT)
	rhs := fc.stackSlot[rhsIdx]
	fc.emitLoadVarBorrowed(idx, fc.tmpA)

	fc.emitBothIntCheck(fc.tmpA, rhs)
	fc.c.If(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.c.LocalGet(fc.tmpA)
	fc.c.Op(opI32WrapI64)
	fc.c.Op(opI64ExtendI32S)
	fc.c.LocalGet(rhs)
	fc.c.Op(opI32WrapI64)
	fc.c.Op(opI64ExtendI32S)
	fc.c.Op(opI64Add)
	fc.c.LocalSet(fc.tmpRes)
	fc.emitBoxInt64Result(fc.tmpRes)
	fc.c.LocalSet(fc.tmpRes)

	if vrIdx, isCap := fc.locVarRef[idx]; isCap {
		fc.mod.NeedMemory = true
		fc.emitVarRefPtr(vrIdx)
		fc.c.LocalGet(fc.tmpRes)
		fc.c.Mem(opI64Store, 3, fc.abi.OffVarRefValue)
	} else {
		fc.c.LocalGet(fc.tmpRes)
		fc.c.LocalSet(fc.varLocal[idx])
	}

	fc.c.Else()
	fc.c.Block(tVoid) // $done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.Block(tVoid) // $slow
	fc.pushFrame(ctrlBlock, -1)
	fc.emitUnboxNumberToF64OrSlow(fc.tmpA, fc.tmpF0, 0)
	fc.emitUnboxNumberToF64OrSlow(rhs, fc.tmpF1, 0)
	fc.c.LocalGet(fc.tmpF0)
	fc.c.LocalGet(fc.tmpF1)
	fc.c.Op(opF64Add)
	fc.c.LocalSet(fc.tmpF0)
	fc.emitBoxF64ToJSValue(fc.tmpF0)
	fc.c.LocalSet(fc.tmpRes)

	if vrIdx, isCap := fc.locVarRef[idx]; isCap {
		fc.mod.NeedMemory = true
		fc.emitVarRefPtr(vrIdx)
		fc.c.LocalGet(fc.tmpRes)
		fc.c.Mem(opI64Store, 3, fc.abi.OffVarRefValue)
	} else {
		fc.c.LocalGet(fc.tmpRes)
		fc.c.LocalSet(fc.varLocal[idx])
	}

	fc.c.Br(1) // -> $done
	fc.popFrame()
	fc.c.End() // $slow
	// Dup local before qjs_rt_add (which consumes both operands).
	fc.emitUpdateCurPC()
	fc.emitDupIfRC(fc.tmpA)
	fc.mod.UseRT(rtabi.Add)
	fc.c.LocalGet(paramCtx)
	fc.c.LocalGet(fc.tmpA)
	fc.c.LocalGet(rhs)
	fc.c.CallRT(rtabi.Add)
	fc.c.LocalSet(fc.tmpRes)
	fc.emitCheckException(fc.tmpRes, ci.depth-1, ci.catches)
	fc.emitStoreVar(idx, fc.tmpRes)
	fc.popFrame()
	fc.c.End() // $done
	fc.popFrame()
	fc.c.End()
}

func (fc *funcCompiler) emitBitNot(ci *cfgInst) {
	idx := ci.depth - 1
	inT := fc.inType(idx)
	outT := fc.outType(idx)

	if inT.isUnboxedI32() && outT.isUnboxedI32() {
		fc.c.LocalGet(fc.stackI32[idx])
		fc.c.I32Const(-1)
		fc.c.Op(opI32Xor)
		fc.c.LocalSet(fc.stackI32[idx])

		return
	}

	dst := fc.stackSlot[idx]
	src := dst
	borrowed := fc.activeUnaryBorrow.valid

	if borrowed {
		src = fc.activeUnaryBorrow.reg
	}

	if outT.isUnboxedI32() {
		fc.c.Block(tVoid) // $not_done
		fc.pushFrame(ctrlBlock, -1)
		fc.c.Block(tVoid) // $not_slow
		fc.pushFrame(ctrlBlock, -1)
		fc.emitSlotToInt32OrSlow(idx, inT, borrowed, src, fc.tmpI0)
		fc.c.LocalGet(fc.tmpI0)
		fc.c.I32Const(-1)
		fc.c.Op(opI32Xor)
		fc.c.LocalSet(fc.stackI32[idx])
		fc.c.Br(1) // -> $not_done
		fc.popFrame()
		fc.c.End() // $not_slow

		if borrowed {
			fc.emitMaterializeBorrowedSlot(idx, src)
		} else {
			fc.emitEnsureStackBoxed(idx, inT)
		}

		fc.emitUnarySlow(ci, qjsbc.OpNot)
		fc.c.LocalGet(dst)
		fc.c.Op(opI32WrapI64)
		fc.c.LocalSet(fc.stackI32[idx])
		fc.popFrame()
		fc.c.End() // $not_done

		return
	}

	if !borrowed {
		fc.emitEnsureStackBoxed(idx, inT)
	}

	fc.emitIsInt(src)
	fc.c.If(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.c.LocalGet(src)
	fc.c.Op(opI32WrapI64)
	fc.c.I32Const(-1)
	fc.c.Op(opI32Xor)
	fc.c.Op(opI64ExtendI32U)
	fc.c.LocalSet(dst)
	fc.c.Else()
	fc.c.Block(tVoid) // $not_done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.Block(tVoid) // $not_slow
	fc.pushFrame(ctrlBlock, -1)
	fc.emitIsFloat64(src)
	fc.c.Op(opI32Eqz)
	fc.c.BrIf(0) // -> $not_slow
	fc.emitNumberToInt32OrSlow(src, fc.tmpI0)
	fc.c.LocalGet(fc.tmpI0)
	fc.c.I32Const(-1)
	fc.c.Op(opI32Xor)
	fc.c.Op(opI64ExtendI32U)
	fc.c.LocalSet(dst)
	fc.c.Br(1) // -> $not_done
	fc.popFrame()
	fc.c.End() // $not_slow

	if borrowed {
		fc.emitMaterializeBorrowedSlot(idx, src)
	}

	fc.emitUnarySlow(ci, qjsbc.OpNot)
	fc.popFrame()
	fc.c.End() // $not_done
	fc.popFrame()
	fc.c.End()
}

func (fc *funcCompiler) emitUnarySlow(ci *cfgInst, op qjsbc.Op) {
	s := fc.stackSlot[ci.depth-1]
	fc.emitUpdateCurPC()
	fc.mod.UseRT(rtabi.Unary)
	fc.c.LocalGet(paramCtx)
	fc.c.I32Const(int32(op))
	fc.c.LocalGet(s)
	fc.c.CallRT(rtabi.Unary)
	fc.c.LocalTee(fc.tmpRes)
	fc.c.LocalSet(s)
	fc.emitCheckException(fc.tmpRes, ci.depth-1, ci.catches)
}

func (fc *funcCompiler) emitLnot(ci *cfgInst) {
	idx := ci.depth - 1
	fc.emitSlotToBoolI32(idx, fc.inType(idx))
	fc.c.Op(opI32Eqz)
	fc.emitBoxBool()
	fc.c.LocalSet(fc.stackSlot[idx])
}

func (fc *funcCompiler) emitTypeCoerceOp(ci *cfgInst) {
	d := ci.depth
	s := fc.stackSlot
	topIdx := d - 1
	topT := fc.inType(topIdx)
	top := s[topIdx]

	switch ci.inst.Op {
	case qjsbc.OpTypeof:
		if kind, _, ok := fc.matchTypeofLitCmp(fc.curInstIdx); ok {
			if fc.skipInlineLookup == nil {
				fc.skipInlineLookup = make(map[int]bool)
			}

			fc.skipInlineLookup[fc.curInstIdx+1] = true
			fc.emitTypeofIsKind(topIdx, topT, kind)

			return
		}

		if fc.abi.OffRTAtomArray != 0 && fc.abi.RefcountNegOffset != 0 && fc.abi.AtomNumber != 0 {
			fc.emitTypeofInline(ci, topIdx, topT)

			return
		}

		fc.emitEnsureStackBoxed(topIdx, topT)
		fc.emitUpdateCurPC()
		fc.mod.UseRT(rtabi.Typeof)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(top)
		fc.c.CallRT(rtabi.Typeof)
		fc.c.LocalTee(fc.tmpRes)
		fc.c.LocalSet(top)
		fc.emitCheckException(fc.tmpRes, d-1, ci.catches)
	case qjsbc.OpTypeofIsUndefined:
		fc.emitTypeofIsKind(topIdx, topT, typeofUndefined)
	case qjsbc.OpTypeofIsFunction:
		fc.emitTypeofIsKind(topIdx, topT, typeofFunction)
	case qjsbc.OpIsUndefined:
		fc.emitIsExactConst(top, topT, rtabi.JSUndefined)
	case qjsbc.OpIsNull:
		fc.emitIsExactConst(top, topT, rtabi.JSNull)
	case qjsbc.OpIsUndefinedOrNull:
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
		fc.c.U64Const(rtabi.JSUndefined)
		fc.c.Op(opI64Eq)
		fc.c.LocalGet(src)
		fc.c.U64Const(rtabi.JSNull)
		fc.c.Op(opI64Eq)
		fc.c.Op(opI32Or)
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
	case qjsbc.OpCheckObject:
		fc.emitEnsureStackBoxed(topIdx, topT)
		fc.c.LocalGet(top)
		fc.c.I64Const(32)
		fc.c.Op(opI64ShrU)
		fc.c.Op(opI32WrapI64)
		fc.c.I32Const(rtabi.TagObject)
		fc.c.Op(opI32Ne)
		fc.c.If(tVoid)
		fc.pushFrame(ctrlIf, -1)
		fc.emitUpdateCurPC()
		fc.mod.UseRT(rtabi.ThrowError)
		fc.c.LocalGet(paramCtx)
		fc.c.I32Const(0)
		fc.c.I32Const(rtabi.ThrowNotAnObject)
		fc.c.CallRT(rtabi.ThrowError)
		fc.c.Op(opDrop)
		fc.emitOnException(d, ci.catches)
		fc.popFrame()
		fc.c.End()
	case qjsbc.OpToObject:
		fc.emitEnsureStackBoxed(topIdx, topT)
		fc.c.LocalGet(top)
		fc.c.I64Const(32)
		fc.c.Op(opI64ShrU)
		fc.c.Op(opI32WrapI64)
		fc.c.I32Const(rtabi.TagObject)
		fc.c.Op(opI32Ne)
		fc.c.If(tVoid)
		fc.pushFrame(ctrlIf, -1)
		fc.emitUpdateCurPC()
		fc.mod.UseRT(rtabi.ToObject)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(top)
		fc.c.CallRT(rtabi.ToObject)
		fc.c.LocalTee(fc.tmpRes)
		fc.c.LocalSet(top)
		fc.emitCheckException(fc.tmpRes, d-1, ci.catches)
		fc.popFrame()
		fc.c.End()
	case qjsbc.OpToPropkey:
		fc.emitEnsureStackBoxed(topIdx, topT)
		fc.emitToPropkey(top, d-1, ci.catches)
	case qjsbc.OpToPropkey2:
		fc.emitEnsureRangeBoxed(d-2, d)
		// First check sp[-2] is not null/undefined (freeing top if throwing so unwindDepth = d-1 matches verify).
		obj := s[d-2]
		fc.c.LocalGet(obj)
		fc.c.U64Const(rtabi.JSUndefined)
		fc.c.Op(opI64Eq)
		fc.c.LocalGet(obj)
		fc.c.U64Const(rtabi.JSNull)
		fc.c.Op(opI64Eq)
		fc.c.Op(opI32Or)
		fc.c.If(tVoid)
		fc.pushFrame(ctrlIf, -1)
		fc.emitUpdateCurPC()
		fc.emitFreeIfRC(top)
		fc.mod.UseRT(rtabi.ThrowError)
		fc.c.LocalGet(paramCtx)
		fc.c.I32Const(0)
		fc.c.I32Const(rtabi.ThrowValueHasNoProperty)
		fc.c.CallRT(rtabi.ThrowError)
		fc.c.Op(opDrop)
		fc.emitOnException(d-1, ci.catches)
		fc.popFrame()
		fc.c.End()
		fc.emitToPropkey(top, d-1, ci.catches)
	}
}

func (fc *funcCompiler) emitToPropkey(slot uint32, unwindDepth int, catches []catchFrame) {
	// Fast path: int, string, or symbol are already valid property keys.
	fc.c.LocalGet(slot)
	fc.c.I64Const(32)
	fc.c.Op(opI64ShrU)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalTee(fc.tmpI0)
	fc.c.I32Const(rtabi.TagInt)
	fc.c.Op(opI32Ne)
	fc.c.LocalGet(fc.tmpI0)
	fc.c.I32Const(rtabi.TagString)
	fc.c.Op(opI32Ne)
	fc.c.Op(opI32And)
	fc.c.LocalGet(fc.tmpI0)
	fc.c.I32Const(rtabi.TagSymbol)
	fc.c.Op(opI32Ne)
	fc.c.Op(opI32And)
	fc.c.If(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.emitUpdateCurPC()
	fc.mod.UseRT(rtabi.ToPropkey)
	fc.c.LocalGet(paramCtx)
	fc.c.LocalGet(slot)
	fc.c.CallRT(rtabi.ToPropkey)
	fc.c.LocalTee(fc.tmpRes)
	fc.c.LocalSet(slot)
	fc.emitCheckException(fc.tmpRes, unwindDepth, catches)
	fc.popFrame()
	fc.c.End()
}

type typeofKind uint8

const (
	typeofUnknown typeofKind = iota
	typeofUndefined
	typeofBoolean
	typeofNumber
	typeofString
	typeofObject
	typeofFunction
	typeofSymbol
	typeofBigInt
)

// matchTypeofLitCmp reports whether cfg.insts[typeofIdx..typeofIdx+2] forms an
// intra-block `typeof x === "lit"` (or !== / == / !=) check against one of the
// 8 standard typeof result strings (encoded as predefined atoms).
func (fc *funcCompiler) matchTypeofLitCmp(typeofIdx int) (typeofKind, bool, bool) {
	if fc.deoptStressOn() {
		// The fused comparison skips the string push: no boundary state.
		return typeofUnknown, false, false
	}

	if typeofIdx < 0 || typeofIdx+2 >= len(fc.cfg.insts) {
		return typeofUnknown, false, false
	}

	if fc.cfg.blockAt[typeofIdx+1] >= 0 || fc.cfg.blockAt[typeofIdx+2] >= 0 {
		return typeofUnknown, false, false
	}

	tCI := &fc.cfg.insts[typeofIdx]
	aCI := &fc.cfg.insts[typeofIdx+1]
	cCI := &fc.cfg.insts[typeofIdx+2]

	if tCI.inst.Op != qjsbc.OpTypeof || aCI.inst.Op != qjsbc.OpPushAtomValue {
		return typeofUnknown, false, false
	}

	if aCI.depth != tCI.depth || cCI.depth != tCI.depth+1 {
		return typeofUnknown, false, false
	}

	var isNeg bool

	switch cCI.inst.Op {
	case qjsbc.OpStrictEq, qjsbc.OpEq:
		isNeg = false
	case qjsbc.OpStrictNeq, qjsbc.OpNeq:
		isNeg = true
	default:
		return typeofUnknown, false, false
	}

	atom := aCI.inst.Atom
	if atom == 0 || atom >= qjsbc.FirstLocalAtom {
		return typeofUnknown, false, false
	}

	kind := fc.typeofKindForAtom(uint32(atom))
	if kind == typeofUnknown {
		return typeofUnknown, false, false
	}

	return kind, isNeg, true
}

func (fc *funcCompiler) typeofKindForAtom(atom uint32) typeofKind {
	switch atom {
	case fc.abi.AtomUndefined:
		return typeofUndefined
	case fc.abi.AtomBoolean:
		return typeofBoolean
	case fc.abi.AtomNumber:
		return typeofNumber
	case fc.abi.AtomString:
		return typeofString
	case fc.abi.AtomObject:
		return typeofObject
	case fc.abi.AtomFunction:
		return typeofFunction
	case fc.abi.AtomSymbol:
		return typeofSymbol
	case fc.abi.AtomBigInt:
		return typeofBigInt
	default:
		return typeofUnknown
	}
}

// emitTypeofIsKind evaluates `typeof(stackSlot[topIdx]) === kind`, consumes the
// operand (freeing if RC), and writes JSTrue/JSFalse into stackSlot[topIdx].
func (fc *funcCompiler) emitTypeofIsKind(topIdx int, topT valType, kind typeofKind) {
	top := fc.stackSlot[topIdx]

	if topT.isNum() {
		if kind == typeofNumber {
			fc.c.U64Const(rtabi.JSTrue)
		} else {
			fc.c.U64Const(rtabi.JSFalse)
		}

		fc.c.LocalSet(top)

		return
	}

	fc.emitEnsureStackBoxed(topIdx, topT)

	switch kind {
	case typeofUndefined:
		fc.emitIsExactConst(top, topT, rtabi.JSUndefined)
	case typeofNumber:
		fc.emitIsNumber(top)
		fc.emitTypeofCondResult(top, topT, false)
	case typeofBoolean:
		fc.c.LocalGet(top)
		fc.c.I64Const(32)
		fc.c.Op(opI64ShrU)
		fc.c.Op(opI32WrapI64)
		fc.c.I32Const(rtabi.TagBool)
		fc.c.Op(opI32Eq)
		fc.emitTypeofCondResult(top, topT, false)
	case typeofString:
		fc.c.LocalGet(top)
		fc.c.I64Const(32)
		fc.c.Op(opI64ShrU)
		fc.c.Op(opI32WrapI64)
		fc.c.I32Const(rtabi.TagString)
		fc.c.Op(opI32Sub)
		fc.c.I32Const(1)
		fc.c.Op(opI32LeU)
		fc.emitTypeofCondResult(top, topT, true)
	case typeofSymbol:
		fc.c.LocalGet(top)
		fc.c.I64Const(32)
		fc.c.Op(opI64ShrU)
		fc.c.Op(opI32WrapI64)
		fc.c.I32Const(rtabi.TagSymbol)
		fc.c.Op(opI32Eq)
		fc.emitTypeofCondResult(top, topT, true)
	case typeofBigInt:
		fc.c.LocalGet(top)
		fc.c.I64Const(32)
		fc.c.Op(opI64ShrU)
		fc.c.Op(opI32WrapI64)
		fc.c.LocalTee(fc.tmpI0)
		fc.c.I32Const(rtabi.TagShortBigInt)
		fc.c.Op(opI32Eq)
		fc.c.If(tVoid)
		fc.c.U64Const(rtabi.JSTrue)
		fc.c.LocalSet(top)
		fc.c.Else()
		fc.c.LocalGet(fc.tmpI0)
		fc.c.I32Const(rtabi.TagBigInt)
		fc.c.Op(opI32Eq)
		fc.emitTypeofCondResult(top, topT, true)
		fc.c.End()
	case typeofFunction:
		fc.emitTypeofIsObjKind(top, topT, true)
	case typeofObject:
		fc.emitTypeofIsObjKind(top, topT, false)
	}
}

// emitTypeofCondResult finishes an inline typeof predicate given an i32 match
// flag on the Wasm stack. matchIsRC indicates whether a matching value is
// refcounted (and therefore must be freed on the true branch).
func (fc *funcCompiler) emitTypeofCondResult(top uint32, topT valType, matchIsRC bool) {
	fc.c.If(tVoid)

	if matchIsRC {
		fc.emitFreeKnownRC(top, 0, false)
	}

	fc.c.U64Const(rtabi.JSTrue)
	fc.c.LocalSet(top)
	fc.c.Else()

	if topT == vtAny {
		fc.emitFreeIfRC(top)
	}

	fc.c.U64Const(rtabi.JSFalse)
	fc.c.LocalSet(top)
	fc.c.End()
}

// emitTypeofIsObjKind handles `typeof x === "function"` (wantFunc == true) and
// `typeof x === "object"` (wantFunc == false) inline for primitives, plain
// objects, arrays, and bytecode functions, falling back to qjs_rt_typeof_is
// only for other object classes (C functions, bound functions, Proxy, etc.).
func (fc *funcCompiler) emitTypeofIsObjKind(top uint32, topT valType, wantFunc bool) {
	fc.mod.NeedMemory = true

	if !wantFunc {
		// typeof null === "object"
		fc.c.LocalGet(top)
		fc.c.U64Const(rtabi.JSNull)
		fc.c.Op(opI64Eq)
		fc.c.If(tVoid)
		fc.c.U64Const(rtabi.JSTrue)
		fc.c.LocalSet(top)
		fc.c.Else()
	}

	fc.c.LocalGet(top)
	fc.c.U64Const(rtabi.ObjectTagThreshold)
	fc.c.Op(opI64LtU)
	fc.c.If(tVoid)

	if topT == vtAny {
		fc.emitFreeIfRC(top)
	}

	fc.c.U64Const(rtabi.JSFalse)
	fc.c.LocalSet(top)
	fc.c.Else()

	fc.c.LocalGet(top)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalTee(fc.tmpPtr)
	fc.c.Mem(opI32Load16U, 1, fc.abi.OffObjClassID)
	fc.c.LocalTee(fc.tmpI0)
	fc.c.I32Const(int32(fc.abi.ClassBytecodeFunction))
	fc.c.Op(opI32Eq)
	fc.c.If(tVoid)
	fc.emitFreeKnownObj(top, fc.tmpPtr)

	if wantFunc {
		fc.c.U64Const(rtabi.JSTrue)
	} else {
		fc.c.U64Const(rtabi.JSFalse)
	}

	fc.c.LocalSet(top)
	fc.c.Else()

	fc.c.LocalGet(fc.tmpI0)
	fc.c.I32Const(int32(fc.abi.ClassObject))
	fc.c.Op(opI32Eq)
	fc.c.LocalGet(fc.tmpI0)
	fc.c.I32Const(int32(fc.abi.ClassArray))
	fc.c.Op(opI32Eq)
	fc.c.Op(opI32Or)
	fc.c.If(tVoid)
	fc.emitFreeKnownObj(top, fc.tmpPtr)

	if wantFunc {
		fc.c.U64Const(rtabi.JSFalse)
	} else {
		fc.c.U64Const(rtabi.JSTrue)
	}

	fc.c.LocalSet(top)
	fc.c.Else()

	// Other object classes (C function, Proxy, bound function, Date, RegExp, ...).
	// HTMLDDA is unused in qngg, so for any JS_TAG_OBJECT, typeof is "object"
	// iff it is not "function".
	fc.mod.UseRT(rtabi.TypeofIs)
	fc.c.LocalGet(paramCtx)
	fc.c.LocalGet(top)
	fc.c.I32Const(1)
	fc.c.CallRT(rtabi.TypeofIs)

	if !wantFunc {
		fc.c.I64Const(1)
		fc.c.Op(opI64Xor)
	}

	fc.c.LocalSet(top)
	fc.c.End()
	fc.c.End()
	fc.c.End()

	if !wantFunc {
		fc.c.End()
	}
}

// tagStringHigh is the NaN-boxed upper 32 bits of JS_TAG_STRING (-7).
const tagStringHigh uint64 = 0xfffffff9 << 32

// emitTypeofInline lowers standalone OpTypeof inline in Wasm for all primitive
// tags plus plain objects, arrays, and bytecode functions by loading the
// predefined atom JSString* from rt->atom_array[atom] and bumping its refcount.
func (fc *funcCompiler) emitTypeofInline(ci *cfgInst, topIdx int, topT valType) {
	top := fc.stackSlot[topIdx]
	fc.mod.NeedMemory = true

	if topT.isNum() {
		fc.emitLoadPredefAtomStringConst(fc.abi.AtomNumber)
		fc.c.LocalSet(top)

		return
	}

	fc.emitEnsureStackBoxed(topIdx, topT)

	fc.c.Block(tVoid) // $done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.Block(tVoid) // $slow
	fc.pushFrame(ctrlBlock, -1)
	fc.c.Block(tI32) // $have_atom (result i32 = predefined JSAtom)

	fc.emitTypeofInlineDispatch(top)

	fc.c.Br(1) // -> $slow
	fc.c.End() // $have_atom: leaves predefined JSAtom i32 on stack

	// Load rt->atom_array[atom], bump refcount, and box as JS_TAG_STRING.
	fc.emitLoadPredefAtomStringDynamic()
	fc.c.LocalSet(top)
	fc.c.Br(1) // -> $done

	fc.popFrame()
	fc.c.End() // $slow

	fc.emitUpdateCurPC()
	fc.mod.UseRT(rtabi.Typeof)
	fc.c.LocalGet(paramCtx)
	fc.c.LocalGet(top)
	fc.c.CallRT(rtabi.Typeof)
	fc.c.LocalTee(fc.tmpRes)
	fc.c.LocalSet(top)
	fc.emitCheckException(fc.tmpRes, ci.depth-1, ci.catches)

	fc.popFrame()
	fc.c.End() // $done
}

// emitLoadPredefAtomStringDynamic consumes a predefined JSAtom i32 from the
// Wasm stack, loads rt->atom_array[atom], increments its refcount, and pushes
// the boxed JS_TAG_STRING i64 result.
func (fc *funcCompiler) emitLoadPredefAtomStringDynamic() {
	fc.c.I32Const(2)
	fc.c.Op(opI32Shl)
	fc.c.LocalGet(paramCtx)
	fc.c.Mem(opI32Load, 2, fc.abi.OffCtxRuntime)
	fc.c.Mem(opI32Load, 2, fc.abi.OffRTAtomArray)
	fc.c.Op(opI32Add)
	fc.c.Mem(opI32Load, 2, 0)
	fc.c.LocalTee(fc.tmpPtr)
	fc.c.I32Const(int32(fc.abi.RefcountNegOffset))
	fc.c.Op(opI32Sub)
	fc.c.LocalTee(fc.rcPtr)
	fc.c.LocalGet(fc.rcPtr)
	fc.c.Mem(opI32Load, 2, 0)
	fc.c.I32Const(1)
	fc.c.Op(opI32Add)
	fc.c.Mem(opI32Store, 2, 0)
	fc.c.LocalGet(fc.tmpPtr)
	fc.c.Op(opI64ExtendI32U)
	fc.c.U64Const(tagStringHigh)
	fc.c.Op(opI64Or)
}

// emitTypeofInlineDispatch classifies top inside emitTypeofInline's $have_atom
// block (label 0 = $have_atom, label 1 = $slow), freeing top if RC on every
// branch that targets $have_atom.
func (fc *funcCompiler) emitTypeofInlineDispatch(top uint32) {
	// Fast path 1: number (int32 or float64, non-RC).
	fc.emitIsNumber(top)
	fc.c.If(tVoid)
	fc.c.I32Const(int32(fc.abi.AtomNumber))
	fc.c.Br(1) // -> $have_atom
	fc.c.End()

	// Fast path 2: JS_TAG_OBJECT -> inline plain object / array / bytecode function.
	fc.c.LocalGet(top)
	fc.c.U64Const(rtabi.ObjectTagThreshold)
	fc.c.Op(opI64GeU)
	fc.c.If(tVoid)
	fc.c.LocalGet(top)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalTee(fc.tmpPtr)
	fc.c.Mem(opI32Load16U, 1, fc.abi.OffObjClassID)
	fc.c.LocalTee(fc.tmpI0)
	fc.c.I32Const(int32(fc.abi.ClassObject))
	fc.c.Op(opI32Eq)
	fc.c.LocalGet(fc.tmpI0)
	fc.c.I32Const(int32(fc.abi.ClassArray))
	fc.c.Op(opI32Eq)
	fc.c.Op(opI32Or)
	fc.c.If(tVoid)
	fc.emitFreeKnownObj(top, fc.tmpPtr)
	fc.c.I32Const(int32(fc.abi.AtomObject))
	fc.c.Br(2) // -> $have_atom
	fc.c.End()
	fc.c.LocalGet(fc.tmpI0)
	fc.c.I32Const(int32(fc.abi.ClassBytecodeFunction))
	fc.c.Op(opI32Eq)
	fc.c.If(tVoid)
	fc.emitFreeKnownObj(top, fc.tmpPtr)
	fc.c.I32Const(int32(fc.abi.AtomFunction))
	fc.c.Br(2) // -> $have_atom
	fc.c.End()
	fc.c.Br(2) // -> $slow (other object classes)
	fc.c.End()

	// Fast path 3: remaining primitive tags.
	fc.c.LocalGet(top)
	fc.c.I64Const(32)
	fc.c.Op(opI64ShrU)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalTee(fc.tmpI0)

	// String / rope (RC).
	fc.c.I32Const(rtabi.TagString)
	fc.c.Op(opI32Sub)
	fc.c.I32Const(1)
	fc.c.Op(opI32LeU)
	fc.c.If(tVoid)
	fc.emitFreeKnownRC(top, 0, false)
	fc.c.I32Const(int32(fc.abi.AtomString))
	fc.c.Br(1) // -> $have_atom
	fc.c.End()

	// Undefined (non-RC).
	fc.c.LocalGet(fc.tmpI0)
	fc.c.I32Const(rtabi.TagUndefined)
	fc.c.Op(opI32Eq)
	fc.c.If(tVoid)
	fc.c.I32Const(int32(fc.abi.AtomUndefined))
	fc.c.Br(1) // -> $have_atom
	fc.c.End()

	// Bool (non-RC).
	fc.c.LocalGet(fc.tmpI0)
	fc.c.I32Const(rtabi.TagBool)
	fc.c.Op(opI32Eq)
	fc.c.If(tVoid)
	fc.c.I32Const(int32(fc.abi.AtomBoolean))
	fc.c.Br(1) // -> $have_atom
	fc.c.End()

	// Null (non-RC).
	fc.c.LocalGet(fc.tmpI0)
	fc.c.I32Const(rtabi.TagNull)
	fc.c.Op(opI32Eq)
	fc.c.If(tVoid)
	fc.c.I32Const(int32(fc.abi.AtomObject))
	fc.c.Br(1) // -> $have_atom
	fc.c.End()

	// Symbol (RC).
	fc.c.LocalGet(fc.tmpI0)
	fc.c.I32Const(rtabi.TagSymbol)
	fc.c.Op(opI32Eq)
	fc.c.If(tVoid)
	fc.emitFreeKnownRC(top, 0, false)
	fc.c.I32Const(int32(fc.abi.AtomSymbol))
	fc.c.Br(1) // -> $have_atom
	fc.c.End()

	// ShortBigInt (non-RC).
	fc.c.LocalGet(fc.tmpI0)
	fc.c.I32Const(rtabi.TagShortBigInt)
	fc.c.Op(opI32Eq)
	fc.c.If(tVoid)
	fc.c.I32Const(int32(fc.abi.AtomBigInt))
	fc.c.Br(1) // -> $have_atom
	fc.c.End()

	// BigInt (RC).
	fc.c.LocalGet(fc.tmpI0)
	fc.c.I32Const(rtabi.TagBigInt)
	fc.c.Op(opI32Eq)
	fc.c.If(tVoid)
	fc.emitFreeKnownRC(top, 0, false)
	fc.c.I32Const(int32(fc.abi.AtomBigInt))
	fc.c.Br(1) // -> $have_atom
	fc.c.End()
}

// emitLoadPredefAtomStringConst pushes a newly refcounted JS_TAG_STRING value
// for a compile-time constant predefined string atom (e.g. JS_ATOM_number).
func (fc *funcCompiler) emitLoadPredefAtomStringConst(atom uint32) {
	fc.c.LocalGet(paramCtx)
	fc.c.Mem(opI32Load, 2, fc.abi.OffCtxRuntime)
	fc.c.Mem(opI32Load, 2, fc.abi.OffRTAtomArray)
	fc.c.Mem(opI32Load, 2, atom*4)
	fc.c.LocalTee(fc.tmpPtr)
	fc.c.I32Const(int32(fc.abi.RefcountNegOffset))
	fc.c.Op(opI32Sub)
	fc.c.LocalTee(fc.rcPtr)
	fc.c.LocalGet(fc.rcPtr)
	fc.c.Mem(opI32Load, 2, 0)
	fc.c.I32Const(1)
	fc.c.Op(opI32Add)
	fc.c.Mem(opI32Store, 2, 0)
	fc.c.LocalGet(fc.tmpPtr)
	fc.c.Op(opI64ExtendI32U)
	fc.c.U64Const(tagStringHigh)
	fc.c.Op(opI64Or)
}
