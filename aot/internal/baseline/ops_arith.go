package baseline

import "github.com/ironpark/qngg/aot/internal/qjsbc"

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
		fc.emitBinarySlow(ci, rtBinaryArith, int32(qjsbc.OpPow))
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
	case qjsbc.OpIn, qjsbc.OpPrivateIn, qjsbc.OpInstanceof:
		fc.emitBinarySlow(ci, rtCmp, int32(ci.inst.Op))
	case qjsbc.OpTypeof, qjsbc.OpTypeofIsUndefined, qjsbc.OpTypeofIsFunction,
		qjsbc.OpIsUndefined, qjsbc.OpIsNull, qjsbc.OpIsUndefinedOrNull,
		qjsbc.OpCheckObject, qjsbc.OpToObject, qjsbc.OpToPropkey, qjsbc.OpToPropkey2:
		fc.emitTypeCoerceOp(ci)
	}
}

// emitBothIntCheck pushes i32 (1 iff both a and b have JS_TAG_INT == 0).
func (fc *funcCompiler) emitBothIntCheck(a, b uint32) {
	fc.c.localGet(a)
	fc.c.localGet(b)
	fc.c.op(opI64Or)
	fc.c.u64Const(1 << 32)
	fc.c.op(opI64LtU)
}

// emitIsInt pushes i32 (1 iff v has JS_TAG_INT == 0).
func (fc *funcCompiler) emitIsInt(v uint32) {
	fc.c.localGet(v)
	fc.c.u64Const(1 << 32)
	fc.c.op(opI64LtU)
}

// emitIsFloat64 pushes i32 (1 iff v is a NaN-boxed float64).
func (fc *funcCompiler) emitIsFloat64(v uint32) {
	fc.c.localGet(v)
	fc.c.u64Const(Float64AddShift)
	fc.c.op(opI64Add)
	fc.c.u64Const(Float64Threshold)
	fc.c.op(opI64GeU)
}

// emitIsNumber pushes i32 (1 iff v is JS_TAG_INT or JS_TAG_FLOAT64).
func (fc *funcCompiler) emitIsNumber(v uint32) {
	fc.emitIsInt(v)
	fc.emitIsFloat64(v)
	fc.c.op(opI32Or)
}

// emitUnboxNumberToF64OrSlow unboxes v (checking float64 first, then int32)
// into dstF64, branching to slowDepth if v is neither int32 nor float64.
func (fc *funcCompiler) emitUnboxNumberToF64OrSlow(v, dstF64 uint32, slowDepth uint32) {
	fc.emitIsFloat64(v)
	fc.c.ifOpen(tF64)
	fc.c.localGet(v)
	fc.c.u64Const(Float64TagAddend << 32)
	fc.c.op(opI64Add)
	fc.c.op(opF64ReinterpretI64)
	fc.c.elseOp()
	fc.c.localGet(v)
	fc.c.u64Const(1 << 32)
	fc.c.op(opI64GeU)
	fc.c.brIf(slowDepth + 1) // inside else -> +1 to reach target block
	fc.c.localGet(v)
	fc.c.op(opI32WrapI64)
	fc.c.op(opF64ConvertI32S)
	fc.c.end()
	fc.c.localSet(dstF64)
}

// emitBoxF64ToJSValue pushes the NaN-boxed i64 JSValue for f64 local srcF64
// (branchless select normalizing any NaN to JS_NAN).
func (fc *funcCompiler) emitBoxF64ToJSValue(srcF64 uint32) {
	fc.c.localGet(srcF64)
	fc.c.op(opI64ReinterpretF64)
	fc.c.u64Const(Float64TagAddend << 32)
	fc.c.op(opI64Sub)
	fc.c.u64Const(JSNaN)
	fc.c.localGet(srcF64)
	fc.c.localGet(srcF64)
	fc.c.op(opF64Eq)
	fc.c.op(opSelect)
}

// emitBoxNumberF64 pushes a JSValue matching QuickJS's js_number(d):
// JS_TAG_INT when d is an exact non-negative-zero int32, otherwise JS_TAG_FLOAT64.
func (fc *funcCompiler) emitBoxNumberF64(srcF64 uint32) {
	fc.c.localGet(srcF64)
	fc.c.fc(fcI32TruncSatF64S)
	fc.c.localTee(fc.tmpI0)
	fc.c.op(opF64ConvertI32S)
	fc.c.localGet(srcF64)
	fc.c.op(opF64Eq)
	fc.c.localGet(srcF64)
	fc.c.op(opI64ReinterpretF64)
	fc.c.u64Const(0x8000000000000000)
	fc.c.op(opI64Ne)
	fc.c.op(opI32And)
	fc.c.ifOpen(tI64)
	fc.c.localGet(fc.tmpI0)
	fc.c.op(opI64ExtendI32U)
	fc.c.elseOp()
	fc.emitBoxF64ToJSValue(srcF64)
	fc.c.end()
}

// emitBoxBool converts an i32 (0 or 1) on top of the Wasm stack to JS_FALSE/JS_TRUE.
func (fc *funcCompiler) emitBoxBool() {
	fc.c.op(opI64ExtendI32U)
	fc.c.u64Const(JSFalse)
	fc.c.op(opI64Or)
}

// emitBoxInt64Result boxes signed 64-bit integer tmpRes as JS_TAG_INT if it
// fits in int32, otherwise as JS_TAG_FLOAT64.
func (fc *funcCompiler) emitBoxInt64Result(res64 uint32) {
	fc.c.localGet(res64)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(fc.tmpI0)
	fc.c.op(opI64ExtendI32S)
	fc.c.localGet(res64)
	fc.c.op(opI64Eq)
	fc.c.ifOpen(tI64)
	fc.c.localGet(fc.tmpI0)
	fc.c.op(opI64ExtendI32U)
	fc.c.elseOp()
	fc.c.localGet(res64)
	fc.c.op(opF64ConvertI64S)
	fc.c.localSet(fc.tmpF0)
	fc.emitBoxF64ToJSValue(fc.tmpF0)
	fc.c.end()
}

// emitToBoolConsuming converts owned JSValue in valLocal to i32 (0 or 1) on
// the Wasm stack, freeing valLocal if refcounted (via qjs_rt_to_bool).
func (fc *funcCompiler) emitToBoolConsuming(valLocal uint32) {
	// Fast path 1: int / bool / null / undefined (tag <= JS_TAG_UNDEFINED -> u64 < 4<<32).
	fc.c.localGet(valLocal)
	fc.c.u64Const(4 << 32)
	fc.c.op(opI64LtU)
	fc.c.ifOpen(tI32)
	fc.c.localGet(valLocal)
	fc.c.op(opI32WrapI64)
	fc.c.i32Const(0)
	fc.c.op(opI32Ne)
	fc.c.elseOp()
	// Fast path 2: JS_TAG_OBJECT is always truthy (HTMLDDA is unused in qngg).
	fc.c.localGet(valLocal)
	fc.c.u64Const(ObjectTagThreshold)
	fc.c.op(opI64GeU)
	fc.c.ifOpen(tI32)
	fc.emitFreeKnownRC(valLocal, 0, false)
	fc.c.i32Const(1)
	fc.c.elseOp()
	// Fast path 3: float64 (truthy iff d == d && d != 0.0).
	fc.emitIsFloat64(valLocal)
	fc.c.ifOpen(tI32)
	fc.c.localGet(valLocal)
	fc.c.u64Const(Float64TagAddend << 32)
	fc.c.op(opI64Add)
	fc.c.op(opF64ReinterpretI64)
	fc.c.localTee(fc.tmpF0)
	fc.c.localGet(fc.tmpF0)
	fc.c.op(opF64Eq)
	fc.c.localGet(fc.tmpF0)
	fc.c.f64Const(0)
	fc.c.op(opF64Ne)
	fc.c.op(opI32And)
	fc.c.elseOp()
	fc.mod.useRT(rtToBool)
	fc.c.localGet(paramCtx)
	fc.c.localGet(valLocal)
	fc.c.callRT(rtToBool)
	fc.c.end()
	fc.c.end()
	fc.c.end()
}

func (fc *funcCompiler) emitAddSub(ci *cfgInst, isAdd bool) {
	a := fc.stackSlot[ci.depth-2]
	b := fc.stackSlot[ci.depth-1]

	fc.emitBothIntCheck(a, b)
	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)

	fc.c.localGet(a)
	fc.c.op(opI32WrapI64)
	fc.c.op(opI64ExtendI32S)
	fc.c.localGet(b)
	fc.c.op(opI32WrapI64)
	fc.c.op(opI64ExtendI32S)

	if isAdd {
		fc.c.op(opI64Add)
	} else {
		fc.c.op(opI64Sub)
	}

	fc.c.localSet(fc.tmpRes)
	fc.emitBoxInt64Result(fc.tmpRes)
	fc.c.localSet(a)

	fc.c.elseOp()

	fc.c.block(tVoid) // $done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.block(tVoid) // $slow
	fc.pushFrame(ctrlBlock, -1)

	fc.emitUnboxNumberToF64OrSlow(a, fc.tmpF0, 0)
	fc.emitUnboxNumberToF64OrSlow(b, fc.tmpF1, 0)
	fc.c.localGet(fc.tmpF0)
	fc.c.localGet(fc.tmpF1)

	if isAdd {
		fc.c.op(opF64Add)
	} else {
		fc.c.op(opF64Sub)
	}

	fc.c.localSet(fc.tmpF0)
	fc.emitBoxF64ToJSValue(fc.tmpF0)
	fc.c.localSet(a)
	fc.c.br(1) // -> $done

	fc.popFrame()
	fc.c.end() // $slow

	fc.emitUpdateCurPC()

	if isAdd {
		fc.mod.useRT(rtAdd)
		fc.c.localGet(paramCtx)
		fc.c.localGet(a)
		fc.c.localGet(b)
		fc.c.callRT(rtAdd)
	} else {
		fc.mod.useRT(rtBinaryArith)
		fc.c.localGet(paramCtx)
		fc.c.i32Const(int32(qjsbc.OpSub))
		fc.c.localGet(a)
		fc.c.localGet(b)
		fc.c.callRT(rtBinaryArith)
	}

	fc.c.localTee(fc.tmpRes)
	fc.c.localSet(a)
	fc.emitCheckException(fc.tmpRes, ci.depth-2, ci.catches)

	fc.popFrame()
	fc.c.end() // $done
	fc.popFrame()
	fc.c.end()
}

func (fc *funcCompiler) emitMul(ci *cfgInst) {
	a := fc.stackSlot[ci.depth-2]
	b := fc.stackSlot[ci.depth-1]

	fc.emitBothIntCheck(a, b)
	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)

	fc.c.localGet(a)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(fc.tmpI0)
	fc.c.op(opI64ExtendI32S)
	fc.c.localGet(b)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(fc.tmpI1)
	fc.c.op(opI64ExtendI32S)
	fc.c.op(opI64Mul)
	fc.c.localTee(fc.tmpRes)

	// Check -0 case: r == 0 && (a | b) < 0.
	fc.c.op(opI64Eqz)
	fc.c.localGet(fc.tmpI0)
	fc.c.localGet(fc.tmpI1)
	fc.c.op(opI32Or)
	fc.c.i32Const(0)
	fc.c.op(opI32LtS)
	fc.c.op(opI32And)
	fc.c.ifOpen(tI64)
	fc.c.u64Const(JSNegZero)
	fc.c.elseOp()
	fc.emitBoxInt64Result(fc.tmpRes)
	fc.c.end()
	fc.c.localSet(a)

	fc.c.elseOp()

	fc.c.block(tVoid) // $done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.block(tVoid) // $slow
	fc.pushFrame(ctrlBlock, -1)
	fc.emitUnboxNumberToF64OrSlow(a, fc.tmpF0, 0)
	fc.emitUnboxNumberToF64OrSlow(b, fc.tmpF1, 0)
	fc.c.localGet(fc.tmpF0)
	fc.c.localGet(fc.tmpF1)
	fc.c.op(opF64Mul)
	fc.c.localSet(fc.tmpF0)
	fc.emitBoxF64ToJSValue(fc.tmpF0)
	fc.c.localSet(a)
	fc.c.br(1) // -> $done
	fc.popFrame()
	fc.c.end() // $slow
	fc.emitBinarySlow(ci, rtBinaryArith, int32(qjsbc.OpMul))
	fc.popFrame()
	fc.c.end() // $done
	fc.popFrame()
	fc.c.end()
}

func (fc *funcCompiler) emitDiv(ci *cfgInst) {
	a := fc.stackSlot[ci.depth-2]
	b := fc.stackSlot[ci.depth-1]

	fc.c.block(tVoid) // $done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.block(tVoid) // $slow
	fc.pushFrame(ctrlBlock, -1)
	fc.emitUnboxNumberToF64OrSlow(a, fc.tmpF0, 0)
	fc.emitUnboxNumberToF64OrSlow(b, fc.tmpF1, 0)
	fc.c.localGet(fc.tmpF0)
	fc.c.localGet(fc.tmpF1)
	fc.c.op(opF64Div)
	fc.c.localSet(fc.tmpF0)
	fc.emitBoxNumberF64(fc.tmpF0)
	fc.c.localSet(a)
	fc.c.br(1) // -> $done
	fc.popFrame()
	fc.c.end() // $slow
	fc.emitBinarySlow(ci, rtBinaryArith, int32(qjsbc.OpDiv))
	fc.popFrame()
	fc.c.end() // $done
}

func (fc *funcCompiler) emitMod(ci *cfgInst) {
	a := fc.stackSlot[ci.depth-2]
	b := fc.stackSlot[ci.depth-1]

	fc.emitBothIntCheck(a, b)
	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)
	// Fast path only when a >= 0 && b > 0 (avoids -0, div-by-zero, INT32_MIN%-1).
	fc.c.localGet(a)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(fc.tmpI0)
	fc.c.i32Const(0)
	fc.c.op(opI32GeS)
	fc.c.localGet(b)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(fc.tmpI1)
	fc.c.i32Const(0)
	fc.c.op(opI32GtS)
	fc.c.op(opI32And)
	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.c.localGet(fc.tmpI0)
	fc.c.localGet(fc.tmpI1)
	fc.c.op(opI32RemS)
	fc.c.op(opI64ExtendI32U)
	fc.c.localSet(a)
	fc.c.elseOp()
	fc.emitBinarySlow(ci, rtBinaryArith, int32(qjsbc.OpMod))
	fc.popFrame()
	fc.c.end()
	fc.c.elseOp()
	fc.emitBinarySlow(ci, rtBinaryArith, int32(qjsbc.OpMod))
	fc.popFrame()
	fc.c.end()
}

const bitFastF64Limit = 4503599627370496.0 // 2^52: exact integer truncation to int64 -> mod 2^32

func (fc *funcCompiler) emitBitOp(ci *cfgInst) {
	a := fc.stackSlot[ci.depth-2]
	b := fc.stackSlot[ci.depth-1]
	op := ci.inst.Op

	fc.emitBothIntCheck(a, b)
	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)

	fc.c.localGet(a)
	fc.c.op(opI32WrapI64)
	fc.c.localGet(b)
	fc.c.op(opI32WrapI64)
	fc.emitBitOpI32(op)
	fc.c.localSet(a)

	fc.c.elseOp()

	// Fast path 2: both operands are numbers (e.g. `x | 0` on float64 in advect/crypto)
	// with finite magnitude < 2^52, where ToInt32(d) == i32.wrap_i64(i64.trunc_sat_f64_s(d)).
	fc.c.block(tVoid) // $bit_done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.block(tVoid) // $bit_slow
	fc.pushFrame(ctrlBlock, -1)

	fc.emitIsNumber(a)
	fc.emitIsNumber(b)
	fc.c.op(opI32And)
	fc.c.op(opI32Eqz)
	fc.c.brIf(0) // -> $bit_slow

	fc.emitNumberToInt32OrSlow(a, fc.tmpI0)
	fc.emitNumberToInt32OrSlow(b, fc.tmpI1)

	fc.c.localGet(fc.tmpI0)
	fc.c.localGet(fc.tmpI1)
	fc.emitBitOpI32(op)
	fc.c.localSet(a)
	fc.c.br(1) // -> $bit_done

	fc.popFrame()
	fc.c.end() // $bit_slow

	fc.emitBinarySlow(ci, rtBinaryBit, int32(op))

	fc.popFrame()
	fc.c.end() // $bit_done

	fc.popFrame()
	fc.c.end()
}

func (fc *funcCompiler) emitBitOpI32(op qjsbc.Op) {
	switch op {
	case qjsbc.OpShl:
		fc.c.op(opI32Shl)
		fc.c.op(opI64ExtendI32U)
	case qjsbc.OpSar:
		fc.c.op(opI32ShrS)
		fc.c.op(opI64ExtendI32U)
	case qjsbc.OpShr:
		fc.c.op(opI32ShrU)
		fc.c.localTee(fc.tmpI0)
		fc.c.i32Const(0)
		fc.c.op(opI32LtS)
		fc.c.ifOpen(tI64)
		fc.c.localGet(fc.tmpI0)
		fc.c.op(opF64ConvertI32U)
		fc.c.localSet(fc.tmpF0)
		fc.emitBoxF64ToJSValue(fc.tmpF0)
		fc.c.elseOp()
		fc.c.localGet(fc.tmpI0)
		fc.c.op(opI64ExtendI32U)
		fc.c.end()
	case qjsbc.OpAnd:
		fc.c.op(opI32And)
		fc.c.op(opI64ExtendI32U)
	case qjsbc.OpOr:
		fc.c.op(opI32Or)
		fc.c.op(opI64ExtendI32U)
	case qjsbc.OpXor:
		fc.c.op(opI32Xor)
		fc.c.op(opI64ExtendI32U)
	}
}

// emitNumberToInt32OrSlow converts a known number (JS_TAG_INT or JS_TAG_FLOAT64)
// to JS ToInt32 in dstI32, branching to label 0 ($slow) if float64 is NaN, Inf,
// or |d| >= 2^52.
func (fc *funcCompiler) emitNumberToInt32OrSlow(valSlot, dstI32 uint32) {
	fc.emitIsInt(valSlot)
	fc.c.ifOpen(tI32)
	fc.c.localGet(valSlot)
	fc.c.op(opI32WrapI64)
	fc.c.elseOp()
	fc.c.localGet(valSlot)
	fc.c.u64Const(Float64TagAddend << 32)
	fc.c.op(opI64Add)
	fc.c.op(opF64ReinterpretI64)
	fc.c.localTee(fc.tmpF0)
	fc.c.op(opF64Abs)
	fc.c.f64Const(bitFastF64Limit)
	fc.c.op(opF64Lt)
	fc.c.op(opI32Eqz)
	fc.c.brIf(1) // inside else -> label 1 is outer $bit_slow
	fc.c.localGet(fc.tmpF0)
	fc.c.fc(fcI64TruncSatF64S)
	fc.c.op(opI32WrapI64)
	fc.c.end()
	fc.c.localSet(dstI32)
}

func (fc *funcCompiler) emitRelCmp(ci *cfgInst) {
	a := fc.stackSlot[ci.depth-2]
	fc.emitCmpBoolI32(ci)
	fc.emitBoxBool()
	fc.c.localSet(a)
}

func (fc *funcCompiler) emitEqCmp(ci *cfgInst) {
	a := fc.stackSlot[ci.depth-2]
	fc.emitCmpBoolI32(ci)
	fc.emitBoxBool()
	fc.c.localSet(a)
}

// emitCmpBoolI32 evaluates a relational or equality comparison consuming
// stackSlot[depth-2] and stackSlot[depth-1] and leaves an i32 (0 or 1) on the
// Wasm stack. Used both by standalone comparisons and fused cmp+branch exits.
func (fc *funcCompiler) emitCmpBoolI32(ci *cfgInst) {
	a := fc.stackSlot[ci.depth-2]
	b := fc.stackSlot[ci.depth-1]
	op := ci.inst.Op
	isStrict := op == qjsbc.OpStrictEq || op == qjsbc.OpStrictNeq
	isEqOp := isStrict || op == qjsbc.OpEq || op == qjsbc.OpNeq

	if isStrict {
		// Fast path 1 (strict): int / bool / null / undefined (tags 0..3) are
		// strictly equal iff their 64-bit NaN-boxed representations match.
		fc.c.localGet(a)
		fc.c.localGet(b)
		fc.c.op(opI64Or)
		fc.c.u64Const(4 << 32)
		fc.c.op(opI64LtU)
	} else {
		fc.emitBothIntCheck(a, b)
	}

	fc.c.ifOpen(tI32)
	fc.pushFrame(ctrlIf, -1)

	switch op {
	case qjsbc.OpEq, qjsbc.OpStrictEq:
		fc.c.localGet(a)
		fc.c.localGet(b)
		fc.c.op(opI64Eq)
	case qjsbc.OpNeq, qjsbc.OpStrictNeq:
		fc.c.localGet(a)
		fc.c.localGet(b)
		fc.c.op(opI64Ne)
	default:
		fc.c.localGet(a)
		fc.c.op(opI32WrapI64)
		fc.c.localGet(b)
		fc.c.op(opI32WrapI64)
		fc.emitIntRelOp(op)
	}

	fc.c.elseOp()

	fc.c.block(tI32) // $cmp_done (returns i32)
	fc.pushFrame(ctrlBlock, -1)
	fc.c.block(tVoid) // $cmp_slow
	fc.pushFrame(ctrlBlock, -1)

	if isEqOp {
		fc.emitEqObjAndNullishFast(a, b, op)
	}

	fc.emitUnboxNumberToF64OrSlow(a, fc.tmpF0, 0)
	fc.emitUnboxNumberToF64OrSlow(b, fc.tmpF1, 0)
	fc.c.localGet(fc.tmpF0)
	fc.c.localGet(fc.tmpF1)
	fc.emitFloatCmpOp(op)
	fc.c.br(1) // -> $cmp_done with i32 result
	fc.popFrame()
	fc.c.end() // $cmp_slow

	fc.emitUpdateCurPC()
	fc.mod.useRT(rtCmp)
	fc.c.localGet(paramCtx)
	fc.c.i32Const(int32(op))
	fc.c.localGet(a)
	fc.c.localGet(b)
	fc.c.callRT(rtCmp)
	fc.c.localSet(fc.tmpRes)
	fc.emitCheckException(fc.tmpRes, ci.depth-2, ci.catches)
	fc.c.localGet(fc.tmpRes)
	fc.c.op(opI32WrapI64)

	fc.popFrame()
	fc.c.end() // $cmp_done
	fc.popFrame()
	fc.c.end()
}

// emitEqObjAndNullishFast handles object-object pointer equality and
// null/undefined equality inline inside emitCmpBoolI32's $cmp_slow block
// (branching to $cmp_done at label 2 inside each if with the i32 result).
func (fc *funcCompiler) emitEqObjAndNullishFast(a, b uint32, op qjsbc.Op) {
	// Both operands are JS_TAG_OBJECT iff (a & b) >= ObjectTagThreshold.
	// Two objects are equal (== and ===) iff they share the same pointer.
	fc.c.localGet(a)
	fc.c.localGet(b)
	fc.c.op(opI64And)
	fc.c.u64Const(ObjectTagThreshold)
	fc.c.op(opI64GeU)
	fc.c.ifOpen(tVoid)
	fc.c.localGet(a)
	fc.c.localGet(b)

	if op == qjsbc.OpEq || op == qjsbc.OpStrictEq {
		fc.c.op(opI64Eq)
	} else {
		fc.c.op(opI64Ne)
	}

	fc.c.localSet(fc.tmpI0)
	fc.emitFreeKnownRC(a, 0, false)
	fc.emitFreeKnownRC(b, 0, false)
	fc.c.localGet(fc.tmpI0)
	fc.c.br(2) // -> $cmp_done with i32 result
	fc.c.end()

	// Either operand is JSNull or JSUndefined (HTMLDDA is unused in qngg).
	// (v & ^uint64(1<<32)) == JSNull matches exclusively JSNull and JSUndefined.
	const nullishMask = ^uint64(1 << 32)

	fc.c.localGet(a)
	fc.c.u64Const(nullishMask)
	fc.c.op(opI64And)
	fc.c.u64Const(JSNull)
	fc.c.op(opI64Eq)
	fc.c.localTee(fc.tmpI0)
	fc.c.localGet(b)
	fc.c.u64Const(nullishMask)
	fc.c.op(opI64And)
	fc.c.u64Const(JSNull)
	fc.c.op(opI64Eq)
	fc.c.localTee(fc.tmpI1)
	fc.c.op(opI32Or)
	fc.c.ifOpen(tVoid)

	switch op {
	case qjsbc.OpEq:
		fc.c.localGet(fc.tmpI0)
		fc.c.localGet(fc.tmpI1)
		fc.c.op(opI32And)
	case qjsbc.OpNeq:
		fc.c.localGet(fc.tmpI0)
		fc.c.localGet(fc.tmpI1)
		fc.c.op(opI32And)
		fc.c.op(opI32Eqz)
	case qjsbc.OpStrictEq:
		fc.c.localGet(a)
		fc.c.localGet(b)
		fc.c.op(opI64Eq)
	case qjsbc.OpStrictNeq:
		fc.c.localGet(a)
		fc.c.localGet(b)
		fc.c.op(opI64Ne)
	}

	fc.c.localSet(fc.tmpI0)
	fc.emitFreeIfRC(a)
	fc.emitFreeIfRC(b)
	fc.c.localGet(fc.tmpI0)
	fc.c.br(2) // -> $cmp_done with i32 result
	fc.c.end()
}

func (fc *funcCompiler) emitIntRelOp(op qjsbc.Op) {
	switch op {
	case qjsbc.OpLt:
		fc.c.op(opI32LtS)
	case qjsbc.OpLte:
		fc.c.op(opI32LeS)
	case qjsbc.OpGt:
		fc.c.op(opI32GtS)
	case qjsbc.OpGte:
		fc.c.op(opI32GeS)
	}
}

func (fc *funcCompiler) emitFloatCmpOp(op qjsbc.Op) {
	switch op {
	case qjsbc.OpLt:
		fc.c.op(opF64Lt)
	case qjsbc.OpLte:
		fc.c.op(opF64Le)
	case qjsbc.OpGt:
		fc.c.op(opF64Gt)
	case qjsbc.OpGte:
		fc.c.op(opF64Ge)
	case qjsbc.OpEq, qjsbc.OpStrictEq:
		fc.c.op(opF64Eq)
	case qjsbc.OpNeq, qjsbc.OpStrictNeq:
		fc.c.op(opF64Ne)
	}
}

func (fc *funcCompiler) emitBinarySlow(ci *cfgInst, helper rtImport, opCode int32) {
	a := fc.stackSlot[ci.depth-2]
	b := fc.stackSlot[ci.depth-1]

	fc.emitUpdateCurPC()
	fc.mod.useRT(helper)
	fc.c.localGet(paramCtx)
	fc.c.i32Const(opCode)
	fc.c.localGet(a)
	fc.c.localGet(b)
	fc.c.callRT(helper)
	fc.c.localTee(fc.tmpRes)
	fc.c.localSet(a)
	fc.emitCheckException(fc.tmpRes, ci.depth-2, ci.catches)
}

func (fc *funcCompiler) emitNeg(ci *cfgInst) {
	s := fc.stackSlot[ci.depth-1]

	fc.emitIsInt(s)
	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.c.localGet(s)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(fc.tmpI0)
	fc.c.op(opI32Eqz)
	fc.c.ifOpen(tI64)
	fc.c.u64Const(JSNegZero)
	fc.c.elseOp()
	fc.c.localGet(fc.tmpI0)
	fc.c.i32Const(-0x80000000)
	fc.c.op(opI32Eq)
	fc.c.ifOpen(tI64)
	fc.c.u64Const(BoxFloat64(2147483648.0))
	fc.c.elseOp()
	fc.c.i32Const(0)
	fc.c.localGet(fc.tmpI0)
	fc.c.op(opI32Sub)
	fc.c.op(opI64ExtendI32U)
	fc.c.end()
	fc.c.end()
	fc.c.localSet(s)

	fc.c.elseOp()

	fc.emitIsFloat64(s)
	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.c.localGet(s)
	fc.c.u64Const(Float64TagAddend << 32)
	fc.c.op(opI64Add)
	fc.c.op(opF64ReinterpretI64)
	fc.c.op(opF64Neg)
	fc.c.localSet(fc.tmpF0)
	fc.emitBoxF64ToJSValue(fc.tmpF0)
	fc.c.localSet(s)
	fc.c.elseOp()
	fc.emitUnarySlow(ci, qjsbc.OpNeg)
	fc.popFrame()
	fc.c.end()
	fc.popFrame()
	fc.c.end()
}

func (fc *funcCompiler) emitPlus(ci *cfgInst) {
	s := fc.stackSlot[ci.depth-1]

	fc.emitIsNumber(s)
	fc.c.op(opI32Eqz)
	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.emitUnarySlow(ci, qjsbc.OpPlus)
	fc.popFrame()
	fc.c.end()
}

func (fc *funcCompiler) emitIncDec(ci *cfgInst, isInc bool) {
	s := fc.stackSlot[ci.depth-1]
	bound := int32(0x7fffffff)
	delta := int32(1)
	op := qjsbc.OpInc

	if !isInc {
		bound = -0x80000000
		delta = -1
		op = qjsbc.OpDec
	}

	fc.emitIsInt(s)
	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.c.localGet(s)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(fc.tmpI0)
	fc.c.i32Const(bound)
	fc.c.op(opI32Ne)
	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.c.localGet(fc.tmpI0)
	fc.c.i32Const(delta)
	fc.c.op(opI32Add)
	fc.c.op(opI64ExtendI32U)
	fc.c.localSet(s)
	fc.c.elseOp()
	fc.emitUnarySlow(ci, op)
	fc.popFrame()
	fc.c.end()
	fc.c.elseOp()
	fc.emitUnarySlow(ci, op)
	fc.popFrame()
	fc.c.end()
}

func (fc *funcCompiler) emitPostIncDec(ci *cfgInst, isInc bool) {
	oldSlot := fc.stackSlot[ci.depth-1]
	newSlot := fc.stackSlot[ci.depth]
	bound := int32(0x7fffffff)
	delta := int32(1)
	op := qjsbc.OpPostInc

	if !isInc {
		bound = -0x80000000
		delta = -1
		op = qjsbc.OpPostDec
	}

	slow := func() {
		fc.emitUpdateCurPC()
		fc.emitAllocTempSP(1)
		fc.mod.useRT(rtPostInc)
		fc.c.localGet(paramCtx)
		fc.c.i32Const(int32(op))
		fc.c.localGet(oldSlot)
		fc.c.localGet(fc.tmpPtr)
		fc.c.callRT(rtPostInc)
		fc.c.localSet(fc.tmpRes)
		fc.c.localGet(fc.tmpPtr)
		fc.c.mem(opI64Load, 3, 0)
		fc.c.localSet(fc.tmpA)
		fc.emitRestoreTempSP()
		fc.emitCheckException(fc.tmpRes, ci.depth-1, ci.catches)
		fc.c.localGet(fc.tmpA)
		fc.c.localSet(oldSlot)
		fc.c.localGet(fc.tmpRes)
		fc.c.localSet(newSlot)
	}

	fc.emitIsInt(oldSlot)
	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.c.localGet(oldSlot)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(fc.tmpI0)
	fc.c.i32Const(bound)
	fc.c.op(opI32Ne)
	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.c.localGet(fc.tmpI0)
	fc.c.i32Const(delta)
	fc.c.op(opI32Add)
	fc.c.op(opI64ExtendI32U)
	fc.c.localSet(newSlot)
	fc.c.elseOp()
	slow()
	fc.popFrame()
	fc.c.end()
	fc.c.elseOp()
	slow()
	fc.popFrame()
	fc.c.end()
}

func (fc *funcCompiler) emitIncDecLoc(ci *cfgInst, idx int, isInc bool) {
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
		fc.mod.useRT(rtUnary)
		fc.c.localGet(paramCtx)
		fc.c.i32Const(int32(op))
		fc.c.localGet(fc.tmpA)
		fc.c.callRT(rtUnary)
		fc.c.localSet(fc.tmpRes)
		fc.emitCheckException(fc.tmpRes, ci.depth, ci.catches)
		fc.emitStoreVar(idx, fc.tmpRes)
	}

	fc.emitLoadVarBorrowed(idx, fc.tmpA)
	fc.emitIsInt(fc.tmpA)
	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.c.localGet(fc.tmpA)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(fc.tmpI0)
	fc.c.i32Const(bound)
	fc.c.op(opI32Ne)
	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.c.localGet(fc.tmpI0)
	fc.c.i32Const(delta)
	fc.c.op(opI32Add)
	fc.c.op(opI64ExtendI32U)
	fc.c.localSet(fc.tmpRes)
	// Fast path knows old value is int32 (non-RC), store directly.
	if vrIdx, isCap := fc.locVarRef[idx]; isCap {
		fc.mod.needMemory = true
		fc.c.localGet(fc.capVR[vrIdx])
		fc.c.localGet(fc.tmpRes)
		fc.c.mem(opI64Store, 3, fc.abi.OffVarRefValue)
	} else {
		fc.c.localGet(fc.tmpRes)
		fc.c.localSet(fc.varLocal[idx])
	}

	fc.c.elseOp()
	slow()
	fc.popFrame()
	fc.c.end()
	fc.c.elseOp()
	slow()
	fc.popFrame()
	fc.c.end()
}

func (fc *funcCompiler) emitAddLoc(ci *cfgInst, idx int) {
	rhs := fc.stackSlot[ci.depth-1]
	fc.emitLoadVarBorrowed(idx, fc.tmpA)

	fc.emitBothIntCheck(fc.tmpA, rhs)
	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.c.localGet(fc.tmpA)
	fc.c.op(opI32WrapI64)
	fc.c.op(opI64ExtendI32S)
	fc.c.localGet(rhs)
	fc.c.op(opI32WrapI64)
	fc.c.op(opI64ExtendI32S)
	fc.c.op(opI64Add)
	fc.c.localSet(fc.tmpRes)
	fc.emitBoxInt64Result(fc.tmpRes)
	fc.c.localSet(fc.tmpRes)

	if vrIdx, isCap := fc.locVarRef[idx]; isCap {
		fc.mod.needMemory = true
		fc.c.localGet(fc.capVR[vrIdx])
		fc.c.localGet(fc.tmpRes)
		fc.c.mem(opI64Store, 3, fc.abi.OffVarRefValue)
	} else {
		fc.c.localGet(fc.tmpRes)
		fc.c.localSet(fc.varLocal[idx])
	}

	fc.c.elseOp()
	fc.c.block(tVoid) // $done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.block(tVoid) // $slow
	fc.pushFrame(ctrlBlock, -1)
	fc.emitUnboxNumberToF64OrSlow(fc.tmpA, fc.tmpF0, 0)
	fc.emitUnboxNumberToF64OrSlow(rhs, fc.tmpF1, 0)
	fc.c.localGet(fc.tmpF0)
	fc.c.localGet(fc.tmpF1)
	fc.c.op(opF64Add)
	fc.c.localSet(fc.tmpF0)
	fc.emitBoxF64ToJSValue(fc.tmpF0)
	fc.c.localSet(fc.tmpRes)

	if vrIdx, isCap := fc.locVarRef[idx]; isCap {
		fc.mod.needMemory = true
		fc.c.localGet(fc.capVR[vrIdx])
		fc.c.localGet(fc.tmpRes)
		fc.c.mem(opI64Store, 3, fc.abi.OffVarRefValue)
	} else {
		fc.c.localGet(fc.tmpRes)
		fc.c.localSet(fc.varLocal[idx])
	}

	fc.c.br(1) // -> $done
	fc.popFrame()
	fc.c.end() // $slow
	// Dup local before qjs_rt_add (which consumes both operands).
	fc.emitUpdateCurPC()
	fc.emitDupIfRC(fc.tmpA)
	fc.mod.useRT(rtAdd)
	fc.c.localGet(paramCtx)
	fc.c.localGet(fc.tmpA)
	fc.c.localGet(rhs)
	fc.c.callRT(rtAdd)
	fc.c.localSet(fc.tmpRes)
	fc.emitCheckException(fc.tmpRes, ci.depth-1, ci.catches)
	fc.emitStoreVar(idx, fc.tmpRes)
	fc.popFrame()
	fc.c.end() // $done
	fc.popFrame()
	fc.c.end()
}

func (fc *funcCompiler) emitBitNot(ci *cfgInst) {
	s := fc.stackSlot[ci.depth-1]

	fc.emitIsInt(s)
	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.c.localGet(s)
	fc.c.op(opI32WrapI64)
	fc.c.i32Const(-1)
	fc.c.op(opI32Xor)
	fc.c.op(opI64ExtendI32U)
	fc.c.localSet(s)
	fc.c.elseOp()
	fc.c.block(tVoid) // $not_done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.block(tVoid) // $not_slow
	fc.pushFrame(ctrlBlock, -1)
	fc.emitIsFloat64(s)
	fc.c.op(opI32Eqz)
	fc.c.brIf(0) // -> $not_slow
	fc.emitNumberToInt32OrSlow(s, fc.tmpI0)
	fc.c.localGet(fc.tmpI0)
	fc.c.i32Const(-1)
	fc.c.op(opI32Xor)
	fc.c.op(opI64ExtendI32U)
	fc.c.localSet(s)
	fc.c.br(1) // -> $not_done
	fc.popFrame()
	fc.c.end() // $not_slow
	fc.emitUnarySlow(ci, qjsbc.OpNot)
	fc.popFrame()
	fc.c.end() // $not_done
	fc.popFrame()
	fc.c.end()
}

func (fc *funcCompiler) emitUnarySlow(ci *cfgInst, op qjsbc.Op) {
	s := fc.stackSlot[ci.depth-1]
	fc.emitUpdateCurPC()
	fc.mod.useRT(rtUnary)
	fc.c.localGet(paramCtx)
	fc.c.i32Const(int32(op))
	fc.c.localGet(s)
	fc.c.callRT(rtUnary)
	fc.c.localTee(fc.tmpRes)
	fc.c.localSet(s)
	fc.emitCheckException(fc.tmpRes, ci.depth-1, ci.catches)
}

func (fc *funcCompiler) emitLnot(ci *cfgInst) {
	s := fc.stackSlot[ci.depth-1]
	fc.emitToBoolConsuming(s)
	fc.c.op(opI32Eqz)
	fc.emitBoxBool()
	fc.c.localSet(s)
}

func (fc *funcCompiler) emitTypeCoerceOp(ci *cfgInst) {
	d := ci.depth
	s := fc.stackSlot
	top := s[d-1]

	switch ci.inst.Op {
	case qjsbc.OpTypeof:
		fc.emitUpdateCurPC()
		fc.mod.useRT(rtTypeof)
		fc.c.localGet(paramCtx)
		fc.c.localGet(top)
		fc.c.callRT(rtTypeof)
		fc.c.localTee(fc.tmpRes)
		fc.c.localSet(top)
		fc.emitCheckException(fc.tmpRes, d-1, ci.catches)
	case qjsbc.OpTypeofIsUndefined, qjsbc.OpTypeofIsFunction:
		fc.mod.useRT(rtTypeofIs)
		fc.c.localGet(paramCtx)
		fc.c.localGet(top)

		if ci.inst.Op == qjsbc.OpTypeofIsFunction {
			fc.c.i32Const(1)
		} else {
			fc.c.i32Const(0)
		}

		fc.c.callRT(rtTypeofIs)
		fc.c.localSet(top)
	case qjsbc.OpIsUndefined:
		fc.c.localGet(top)
		fc.c.u64Const(JSUndefined)
		fc.c.op(opI64Eq)
		fc.c.ifOpen(tVoid)
		fc.c.u64Const(JSTrue)
		fc.c.localSet(top)
		fc.c.elseOp()
		fc.emitFreeIfRC(top)
		fc.c.u64Const(JSFalse)
		fc.c.localSet(top)
		fc.c.end()
	case qjsbc.OpIsNull:
		fc.c.localGet(top)
		fc.c.u64Const(JSNull)
		fc.c.op(opI64Eq)
		fc.c.ifOpen(tVoid)
		fc.c.u64Const(JSTrue)
		fc.c.localSet(top)
		fc.c.elseOp()
		fc.emitFreeIfRC(top)
		fc.c.u64Const(JSFalse)
		fc.c.localSet(top)
		fc.c.end()
	case qjsbc.OpIsUndefinedOrNull:
		fc.c.localGet(top)
		fc.c.u64Const(JSUndefined)
		fc.c.op(opI64Eq)
		fc.c.localGet(top)
		fc.c.u64Const(JSNull)
		fc.c.op(opI64Eq)
		fc.c.op(opI32Or)
		fc.c.ifOpen(tVoid)
		fc.c.u64Const(JSTrue)
		fc.c.localSet(top)
		fc.c.elseOp()
		fc.emitFreeIfRC(top)
		fc.c.u64Const(JSFalse)
		fc.c.localSet(top)
		fc.c.end()
	case qjsbc.OpCheckObject:
		fc.c.localGet(top)
		fc.c.i64Const(32)
		fc.c.op(opI64ShrU)
		fc.c.op(opI32WrapI64)
		fc.c.i32Const(TagObject)
		fc.c.op(opI32Ne)
		fc.c.ifOpen(tVoid)
		fc.pushFrame(ctrlIf, -1)
		fc.emitUpdateCurPC()
		fc.mod.useRT(rtThrowError)
		fc.c.localGet(paramCtx)
		fc.c.i32Const(0)
		fc.c.i32Const(ThrowNotAnObject)
		fc.c.callRT(rtThrowError)
		fc.c.op(opDrop)
		fc.emitOnException(d, ci.catches)
		fc.popFrame()
		fc.c.end()
	case qjsbc.OpToObject:
		fc.c.localGet(top)
		fc.c.i64Const(32)
		fc.c.op(opI64ShrU)
		fc.c.op(opI32WrapI64)
		fc.c.i32Const(TagObject)
		fc.c.op(opI32Ne)
		fc.c.ifOpen(tVoid)
		fc.pushFrame(ctrlIf, -1)
		fc.emitUpdateCurPC()
		fc.mod.useRT(rtToObject)
		fc.c.localGet(paramCtx)
		fc.c.localGet(top)
		fc.c.callRT(rtToObject)
		fc.c.localTee(fc.tmpRes)
		fc.c.localSet(top)
		fc.emitCheckException(fc.tmpRes, d-1, ci.catches)
		fc.popFrame()
		fc.c.end()
	case qjsbc.OpToPropkey:
		fc.emitToPropkey(top, d-1, ci.catches)
	case qjsbc.OpToPropkey2:
		// First check sp[-2] is not null/undefined (freeing top if throwing so unwindDepth = d-1 matches verify).
		obj := s[d-2]
		fc.c.localGet(obj)
		fc.c.u64Const(JSUndefined)
		fc.c.op(opI64Eq)
		fc.c.localGet(obj)
		fc.c.u64Const(JSNull)
		fc.c.op(opI64Eq)
		fc.c.op(opI32Or)
		fc.c.ifOpen(tVoid)
		fc.pushFrame(ctrlIf, -1)
		fc.emitUpdateCurPC()
		fc.emitFreeIfRC(top)
		fc.mod.useRT(rtThrowError)
		fc.c.localGet(paramCtx)
		fc.c.i32Const(0)
		fc.c.i32Const(ThrowValueHasNoProperty)
		fc.c.callRT(rtThrowError)
		fc.c.op(opDrop)
		fc.emitOnException(d-1, ci.catches)
		fc.popFrame()
		fc.c.end()
		fc.emitToPropkey(top, d-1, ci.catches)
	}
}

func (fc *funcCompiler) emitToPropkey(slot uint32, unwindDepth int, catches []catchFrame) {
	// Fast path: int, string, or symbol are already valid property keys.
	fc.c.localGet(slot)
	fc.c.i64Const(32)
	fc.c.op(opI64ShrU)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(fc.tmpI0)
	fc.c.i32Const(TagInt)
	fc.c.op(opI32Ne)
	fc.c.localGet(fc.tmpI0)
	fc.c.i32Const(TagString)
	fc.c.op(opI32Ne)
	fc.c.op(opI32And)
	fc.c.localGet(fc.tmpI0)
	fc.c.i32Const(TagSymbol)
	fc.c.op(opI32Ne)
	fc.c.op(opI32And)
	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.emitUpdateCurPC()
	fc.mod.useRT(rtToPropkey)
	fc.c.localGet(paramCtx)
	fc.c.localGet(slot)
	fc.c.callRT(rtToPropkey)
	fc.c.localTee(fc.tmpRes)
	fc.c.localSet(slot)
	fc.emitCheckException(fc.tmpRes, unwindDepth, catches)
	fc.popFrame()
	fc.c.end()
}
