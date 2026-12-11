package baseline

import (
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
)

// emitInst lowers one non-branching instruction ci.
func (fc *funcCompiler) emitInst(ci *cfgInst) {
	in := ci.inst

	switch in.Op {
	case qjsbc.OpNop:
		return
	case qjsbc.OpPushI32, qjsbc.OpPushBigintI32, qjsbc.OpPushConst,
		qjsbc.OpPushAtomValue, qjsbc.OpPrivateSymbol, qjsbc.OpPushEmptyString,
		qjsbc.OpUndefined, qjsbc.OpNull, qjsbc.OpPushThis, qjsbc.OpPushFalse, qjsbc.OpPushTrue,
		qjsbc.OpObject, qjsbc.OpSpecialObject, qjsbc.OpRest, qjsbc.OpRegexp,
		qjsbc.OpFclosure:
		fc.emitLiteralOp(ci)
	case qjsbc.OpDrop, qjsbc.OpNip, qjsbc.OpNip1,
		qjsbc.OpDup, qjsbc.OpDup1, qjsbc.OpDup2, qjsbc.OpDup3,
		qjsbc.OpInsert2, qjsbc.OpInsert3, qjsbc.OpInsert4,
		qjsbc.OpPerm3, qjsbc.OpPerm4, qjsbc.OpPerm5,
		qjsbc.OpSwap, qjsbc.OpSwap2, qjsbc.OpRot3l, qjsbc.OpRot3r, qjsbc.OpRot4l, qjsbc.OpRot5l:
		fc.emitStackOp(ci)
	case qjsbc.OpGetLoc, qjsbc.OpPutLoc, qjsbc.OpSetLoc,
		qjsbc.OpGetArg, qjsbc.OpPutArg, qjsbc.OpSetArg,
		qjsbc.OpGetVarRef, qjsbc.OpPutVarRef, qjsbc.OpSetVarRef,
		qjsbc.OpSetLocUninitialized,
		qjsbc.OpGetLocCheck, qjsbc.OpPutLocCheck, qjsbc.OpPutLocCheckInit,
		qjsbc.OpGetVarRefCheck, qjsbc.OpPutVarRefCheck, qjsbc.OpPutVarRefCheckInit,
		qjsbc.OpCloseLoc, qjsbc.OpIncLoc, qjsbc.OpDecLoc, qjsbc.OpAddLoc:
		fc.emitLocalOp(ci)
	case qjsbc.OpAdd, qjsbc.OpSub, qjsbc.OpMul, qjsbc.OpDiv, qjsbc.OpMod, qjsbc.OpPow,
		qjsbc.OpShl, qjsbc.OpSar, qjsbc.OpShr, qjsbc.OpAnd, qjsbc.OpXor, qjsbc.OpOr,
		qjsbc.OpNeg, qjsbc.OpPlus, qjsbc.OpInc, qjsbc.OpDec, qjsbc.OpPostInc, qjsbc.OpPostDec,
		qjsbc.OpNot, qjsbc.OpLnot,
		qjsbc.OpLt, qjsbc.OpLte, qjsbc.OpGt, qjsbc.OpGte,
		qjsbc.OpEq, qjsbc.OpNeq, qjsbc.OpStrictEq, qjsbc.OpStrictNeq,
		qjsbc.OpIn, qjsbc.OpPrivateIn, qjsbc.OpInstanceof,
		qjsbc.OpTypeof, qjsbc.OpTypeofIsUndefined, qjsbc.OpTypeofIsFunction,
		qjsbc.OpIsUndefined, qjsbc.OpIsNull, qjsbc.OpIsUndefinedOrNull,
		qjsbc.OpCheckObject, qjsbc.OpToObject, qjsbc.OpToPropkey, qjsbc.OpToPropkey2:
		fc.emitArithOrCmpOp(ci)
	case qjsbc.OpGetField, qjsbc.OpGetField2, qjsbc.OpGetLength, qjsbc.OpPutField,
		qjsbc.OpGetArrayEl, qjsbc.OpGetArrayEl2, qjsbc.OpPutArrayEl,
		qjsbc.OpGetVar, qjsbc.OpGetVarUndef, qjsbc.OpPutVar, qjsbc.OpPutVarInit,
		qjsbc.OpDefineVar, qjsbc.OpCheckDefineVar, qjsbc.OpDefineFunc,
		qjsbc.OpDelete, qjsbc.OpDeleteVar,
		qjsbc.OpGetRefValue, qjsbc.OpPutRefValue,
		qjsbc.OpMakeVarRef, qjsbc.OpMakeLocRef, qjsbc.OpMakeArgRef, qjsbc.OpMakeVarRefRef:
		fc.emitPropOrGlobalOp(ci)
	case qjsbc.OpDefineField, qjsbc.OpDefineArrayEl, qjsbc.OpAppend, qjsbc.OpCopyDataProperties,
		qjsbc.OpSetName, qjsbc.OpSetNameComputed, qjsbc.OpSetProto, qjsbc.OpSetHomeObject,
		qjsbc.OpDefineMethod, qjsbc.OpDefineMethodComputed:
		fc.emitObjPropOp(ci)
	case qjsbc.OpDefineClass, qjsbc.OpDefineClassComputed,
		qjsbc.OpGetSuper, qjsbc.OpGetSuperValue, qjsbc.OpPutSuperValue,
		qjsbc.OpGetPrivateField, qjsbc.OpPutPrivateField, qjsbc.OpDefinePrivateField,
		qjsbc.OpCheckCtorReturn, qjsbc.OpCheckCtor, qjsbc.OpInitCtor,
		qjsbc.OpCheckBrand, qjsbc.OpAddBrand:
		fc.emitClassPrivateOp(ci)
	case qjsbc.OpCall, qjsbc.OpTailCall, qjsbc.OpCallMethod, qjsbc.OpTailCallMethod,
		qjsbc.OpCallConstructor, qjsbc.OpArrayFrom, qjsbc.OpApply:
		fc.emitCallOp(ci)
	case qjsbc.OpReturn, qjsbc.OpReturnUndef, qjsbc.OpThrow, qjsbc.OpThrowError,
		qjsbc.OpCatch, qjsbc.OpNipCatch:
		fc.emitControlOp(ci)
	case qjsbc.OpForInStart, qjsbc.OpForInNext, qjsbc.OpForOfStart, qjsbc.OpForOfNext,
		qjsbc.OpIteratorGetValueDone, qjsbc.OpIteratorClose, qjsbc.OpIteratorNext, qjsbc.OpIteratorCall:
		fc.emitIterOp(ci)
	default:
		panic("baseline: unhandled opcode " + in.Op.String())
	}
}

func (fc *funcCompiler) emitLiteralOp(ci *cfgInst) {
	in := ci.inst
	if in.Op == qjsbc.OpRegexp {
		fc.emitEnsureRangeBoxed(ci.depth-2, ci.depth)

		dst2 := fc.stackSlot[ci.depth-2]
		fc.emitUpdateCurPC()
		fc.mod.UseRT(rtabi.Regexp)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(dst2)
		fc.c.LocalGet(fc.stackSlot[ci.depth-1])
		fc.c.CallRT(rtabi.Regexp)
		fc.c.LocalTee(fc.tmpRes)
		fc.c.LocalSet(dst2)
		fc.emitCheckException(fc.tmpRes, ci.depth-2, ci.catches)

		return
	}

	dst := fc.stackSlot[ci.depth]

	switch in.Op {
	case qjsbc.OpPushI32:
		if fc.outType(ci.depth).isUnboxedI32() {
			fc.c.I32Const(in.A)
			fc.c.LocalSet(fc.stackI32[ci.depth])
		} else {
			fc.c.U64Const(rtabi.BoxInt32(in.A))
			fc.c.LocalSet(dst)
		}
	case qjsbc.OpPushBigintI32:
		fc.c.U64Const(rtabi.BoxShortBigInt(in.A))
		fc.c.LocalSet(dst)
	case qjsbc.OpUndefined:
		fc.c.U64Const(rtabi.JSUndefined)
		fc.c.LocalSet(dst)
	case qjsbc.OpNull:
		fc.c.U64Const(rtabi.JSNull)
		fc.c.LocalSet(dst)
	case qjsbc.OpPushFalse:
		fc.c.U64Const(rtabi.JSFalse)
		fc.c.LocalSet(dst)
	case qjsbc.OpPushTrue:
		fc.c.U64Const(rtabi.JSTrue)
		fc.c.LocalSet(dst)
	case qjsbc.OpPushConst:
		fc.emitPushConst(in.A, ci.depth)
	case qjsbc.OpPushEmptyString:
		fc.mod.UseRT(rtabi.AtomToValue)
		fc.c.LocalGet(paramCtx)
		fc.c.I32Const(int32(rtabi.AtomEmptyString))
		fc.c.CallRT(rtabi.AtomToValue)
		fc.c.LocalTee(fc.tmpRes)
		fc.c.LocalSet(dst)
		fc.emitCheckException(fc.tmpRes, ci.depth, ci.catches)
	case qjsbc.OpPushAtomValue:
		fc.mod.UseRT(rtabi.AtomToValue)
		fc.c.LocalGet(paramCtx)
		fc.emitLoadAtom(ci)
		fc.c.CallRT(rtabi.AtomToValue)
		fc.c.LocalTee(fc.tmpRes)
		fc.c.LocalSet(dst)
		fc.emitCheckException(fc.tmpRes, ci.depth, ci.catches)
	case qjsbc.OpPrivateSymbol:
		fc.mod.UseRT(rtabi.PrivateSymbol)
		fc.c.LocalGet(paramCtx)
		fc.emitLoadAtom(ci)
		fc.c.CallRT(rtabi.PrivateSymbol)
		fc.c.LocalTee(fc.tmpRes)
		fc.c.LocalSet(dst)
		fc.emitCheckException(fc.tmpRes, ci.depth, ci.catches)
	case qjsbc.OpPushThis:
		if fc.isBorrowedThisInit(fc.curInstIdx) {
			fc.emitPushThisBorrowedInit(ci, dst)
		} else {
			fc.emitPushThis(ci, dst)
		}
	case qjsbc.OpObject:
		if len(ci.litFields) > 0 && fc.abi.OffObjProp != 0 {
			fc.emitFusedObjLiteral(ci, dst)

			return
		}

		fc.emitUpdateCurPC()
		fc.mod.UseRT(rtabi.NewObject)
		fc.c.LocalGet(paramCtx)
		fc.c.CallRT(rtabi.NewObject)
		fc.c.LocalTee(fc.tmpRes)
		fc.c.LocalSet(dst)
		fc.emitCheckException(fc.tmpRes, ci.depth, ci.catches)
	case qjsbc.OpSpecialObject:
		fc.emitSpecialObject(ci, dst)
	case qjsbc.OpRest:
		fc.emitUpdateCurPC()
		fc.mod.UseRT(rtabi.Rest)
		fc.c.LocalGet(paramCtx)
		fc.c.I32Const(in.A)
		fc.c.LocalGet(paramArgc)
		fc.c.LocalGet(paramArgv)
		fc.c.CallRT(rtabi.Rest)
		fc.c.LocalTee(fc.tmpRes)
		fc.c.LocalSet(dst)
		fc.emitCheckException(fc.tmpRes, ci.depth, ci.catches)
	case qjsbc.OpFclosure:
		fc.emitUpdateCurPC()
		fc.mod.UseRT(rtabi.Fclosure)
		fc.c.LocalGet(paramCtx)
		fc.c.I32Const(in.A)
		fc.c.CallRT(rtabi.Fclosure)
		fc.c.LocalTee(fc.tmpRes)
		fc.c.LocalSet(dst)
		fc.emitCheckException(fc.tmpRes, ci.depth, ci.catches)
	}
}

func (fc *funcCompiler) emitFusedObjLiteral(ci *cfgInst, dst uint32) {
	k := len(ci.litFields)

	fc.emitUpdateCurPC()
	fc.emitAllocTempSP((k + 1) / 2)

	for j, fIdx := range ci.litFields {
		fc.c.LocalGet(fc.tmpPtr)
		fc.emitLoadAtom(&fc.cfg.insts[fIdx])
		fc.c.Mem(opI32Store, 2, uint32(j)*4)
	}

	fc.mod.UseRT(rtabi.NewLitObj)
	fc.c.LocalGet(paramCtx)
	fc.emitICPtr(ci)
	fc.c.I32Const(int32(k))
	fc.c.LocalGet(fc.tmpPtr)
	fc.c.CallRT(rtabi.NewLitObj)
	fc.c.LocalTee(fc.tmpRes)
	fc.c.LocalSet(dst)
	fc.emitRestoreTempSP()
	fc.emitCheckException(fc.tmpRes, ci.depth, ci.catches)
}

func (fc *funcCompiler) emitPushConst(idx int32, depth int) {
	c := fc.fn.CPool[idx]
	dst := fc.stackSlot[depth]
	outT := fc.outType(depth)

	switch c.Kind {
	case qjsbc.ConstUndefined:
		fc.c.U64Const(rtabi.JSUndefined)
		fc.c.LocalSet(dst)
	case qjsbc.ConstNull:
		fc.c.U64Const(rtabi.JSNull)
		fc.c.LocalSet(dst)
	case qjsbc.ConstBool:
		if c.Bool {
			fc.c.U64Const(rtabi.JSTrue)
		} else {
			fc.c.U64Const(rtabi.JSFalse)
		}

		fc.c.LocalSet(dst)
	case qjsbc.ConstInt32:
		if outT.isUnboxedI32() {
			fc.c.I32Const(c.Int)
			fc.c.LocalSet(fc.stackI32[depth])
		} else {
			fc.c.U64Const(rtabi.BoxInt32(c.Int))
			fc.c.LocalSet(dst)
		}
	case qjsbc.ConstFloat64:
		if outT.isUnboxedF64() {
			fc.c.F64Const(c.Num)
			fc.c.LocalSet(fc.stackF64[depth])
		} else {
			fc.c.U64Const(rtabi.BoxFloat64(c.Num))
			fc.c.LocalSet(dst)
		}
	default:
		fc.mod.NeedMemory = true
		fc.c.LocalGet(fc.fnCPool)
		fc.c.Mem(opI64Load, 3, uint32(idx)*8)
		fc.c.LocalSet(dst)
		fc.emitDupIfRC(dst)
	}
}

func (fc *funcCompiler) emitPushThis(ci *cfgInst, dst uint32) {
	if fc.fn.Strict {
		fc.c.LocalGet(paramThisVal)
		fc.c.LocalSet(dst)
		fc.emitDupIfRC(dst)

		return
	}

	// Non-strict fast path: if thisVal is already JS_TAG_OBJECT (upper 32 bits == -1),
	// just dup it; otherwise call qjs_rt_push_this(ctx, thisVal).
	fc.mod.UseRT(rtabi.PushThis)
	fc.c.LocalGet(paramThisVal)
	fc.c.I64Const(32)
	fc.c.Op(opI64ShrU)
	fc.c.Op(opI32WrapI64)
	fc.c.I32Const(rtabi.TagObject)
	fc.c.Op(opI32Eq)
	fc.c.If(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.c.LocalGet(paramThisVal)
	fc.c.LocalSet(dst)
	fc.emitDupIfRC(dst)
	fc.c.Else()
	fc.emitUpdateCurPC()
	fc.c.LocalGet(paramCtx)
	fc.c.LocalGet(paramThisVal)
	fc.c.CallRT(rtabi.PushThis)
	fc.c.LocalTee(fc.tmpRes)
	fc.c.LocalSet(dst)
	fc.emitCheckException(fc.tmpRes, ci.depth, ci.catches)
	fc.popFrame()
	fc.c.End()
}

func (fc *funcCompiler) emitSpecialObject(ci *cfgInst, dst uint32) {
	kind := ci.inst.A
	if kind == rtabi.SpecialObjectThisFunc {
		fc.c.LocalGet(paramFuncObj)
		fc.c.LocalSet(dst)
		fc.emitDupIfRC(dst)

		return
	}

	fc.emitUpdateCurPC()
	fc.mod.UseRT(rtabi.SpecialObject)
	fc.c.LocalGet(paramCtx)
	fc.c.I32Const(kind)
	fc.c.LocalGet(paramArgc)
	fc.c.LocalGet(paramArgv)
	fc.c.CallRT(rtabi.SpecialObject)
	fc.c.LocalTee(fc.tmpRes)
	fc.c.LocalSet(dst)
	fc.emitCheckException(fc.tmpRes, ci.depth, ci.catches)
}

func (fc *funcCompiler) emitStackOp(ci *cfgInst) {
	d := ci.depth

	switch ci.inst.Op {
	case qjsbc.OpDrop:
		fc.emitFreeStackSlot(d-1, fc.inType(d-1))
	case qjsbc.OpNip:
		fc.emitFreeStackSlot(d-2, fc.inType(d-2))
		fc.emitCopyStackSlot(d-1, d-2, fc.inType(d-1))
	case qjsbc.OpNip1:
		fc.emitFreeStackSlot(d-3, fc.inType(d-3))
		fc.emitCopyStackSlot(d-2, d-3, fc.inType(d-2))
		fc.emitCopyStackSlot(d-1, d-2, fc.inType(d-1))
	case qjsbc.OpDup:
		fc.emitDupStackSlot(d-1, d, fc.inType(d-1))
	case qjsbc.OpDup1:
		fc.emitCopyStackSlot(d-1, d, fc.inType(d-1))
		fc.emitDupStackSlot(d-2, d-1, fc.inType(d-2))
	case qjsbc.OpDup2:
		fc.emitDupStackSlot(d-2, d, fc.inType(d-2))
		fc.emitDupStackSlot(d-1, d+1, fc.inType(d-1))
	case qjsbc.OpDup3:
		fc.emitDupStackSlot(d-3, d, fc.inType(d-3))
		fc.emitDupStackSlot(d-2, d+1, fc.inType(d-2))
		fc.emitDupStackSlot(d-1, d+2, fc.inType(d-1))
	case qjsbc.OpInsert2:
		tTop := fc.inType(d - 1)
		fc.emitCopyStackSlot(d-1, d, tTop)
		fc.emitCopyStackSlot(d-2, d-1, fc.inType(d-2))
		fc.emitDupStackSlot(d, d-2, tTop)
	case qjsbc.OpInsert3:
		tTop := fc.inType(d - 1)
		fc.emitCopyStackSlot(d-1, d, tTop)
		fc.emitCopyStackSlot(d-2, d-1, fc.inType(d-2))
		fc.emitCopyStackSlot(d-3, d-2, fc.inType(d-3))
		fc.emitDupStackSlot(d, d-3, tTop)
	case qjsbc.OpInsert4:
		tTop := fc.inType(d - 1)
		fc.emitCopyStackSlot(d-1, d, tTop)
		fc.emitCopyStackSlot(d-2, d-1, fc.inType(d-2))
		fc.emitCopyStackSlot(d-3, d-2, fc.inType(d-3))
		fc.emitCopyStackSlot(d-4, d-3, fc.inType(d-4))
		fc.emitDupStackSlot(d, d-4, tTop)
	case qjsbc.OpSwap:
		tA, tB := fc.inType(d-2), fc.inType(d-1)
		fc.emitSaveStackToTmp(d-2, tA, 0)
		fc.emitCopyStackSlot(d-1, d-2, tB)
		fc.emitLoadTmpToStack(d-1, tA, 0)
	case qjsbc.OpSwap2:
		t0, t1, t2, t3 := fc.inType(d-4), fc.inType(d-3), fc.inType(d-2), fc.inType(d-1)
		fc.emitSaveStackToTmp(d-4, t0, 0)
		fc.emitSaveStackToTmp(d-3, t1, 1)
		fc.emitCopyStackSlot(d-2, d-4, t2)
		fc.emitCopyStackSlot(d-1, d-3, t3)
		fc.emitLoadTmpToStack(d-2, t0, 0)
		fc.emitLoadTmpToStack(d-1, t1, 1)
	case qjsbc.OpPerm3:
		tA, tB := fc.inType(d-2), fc.inType(d-3)
		fc.emitSaveStackToTmp(d-2, tA, 0)
		fc.emitCopyStackSlot(d-3, d-2, tB)
		fc.emitLoadTmpToStack(d-3, tA, 0)
	case qjsbc.OpPerm4:
		t := fc.inType(d - 2)
		fc.emitSaveStackToTmp(d-2, t, 0)
		fc.emitCopyStackSlot(d-3, d-2, fc.inType(d-3))
		fc.emitCopyStackSlot(d-4, d-3, fc.inType(d-4))
		fc.emitLoadTmpToStack(d-4, t, 0)
	case qjsbc.OpPerm5:
		t := fc.inType(d - 2)
		fc.emitSaveStackToTmp(d-2, t, 0)
		fc.emitCopyStackSlot(d-3, d-2, fc.inType(d-3))
		fc.emitCopyStackSlot(d-4, d-3, fc.inType(d-4))
		fc.emitCopyStackSlot(d-5, d-4, fc.inType(d-5))
		fc.emitLoadTmpToStack(d-5, t, 0)
	case qjsbc.OpRot3l:
		t := fc.inType(d - 3)
		fc.emitSaveStackToTmp(d-3, t, 0)
		fc.emitCopyStackSlot(d-2, d-3, fc.inType(d-2))
		fc.emitCopyStackSlot(d-1, d-2, fc.inType(d-1))
		fc.emitLoadTmpToStack(d-1, t, 0)
	case qjsbc.OpRot3r:
		t := fc.inType(d - 1)
		fc.emitSaveStackToTmp(d-1, t, 0)
		fc.emitCopyStackSlot(d-2, d-1, fc.inType(d-2))
		fc.emitCopyStackSlot(d-3, d-2, fc.inType(d-3))
		fc.emitLoadTmpToStack(d-3, t, 0)
	case qjsbc.OpRot4l:
		t := fc.inType(d - 4)
		fc.emitSaveStackToTmp(d-4, t, 0)
		fc.emitCopyStackSlot(d-3, d-4, fc.inType(d-3))
		fc.emitCopyStackSlot(d-2, d-3, fc.inType(d-2))
		fc.emitCopyStackSlot(d-1, d-2, fc.inType(d-1))
		fc.emitLoadTmpToStack(d-1, t, 0)
	case qjsbc.OpRot5l:
		t := fc.inType(d - 5)
		fc.emitSaveStackToTmp(d-5, t, 0)
		fc.emitCopyStackSlot(d-4, d-5, fc.inType(d-4))
		fc.emitCopyStackSlot(d-3, d-4, fc.inType(d-3))
		fc.emitCopyStackSlot(d-2, d-3, fc.inType(d-2))
		fc.emitCopyStackSlot(d-1, d-2, fc.inType(d-1))
		fc.emitLoadTmpToStack(d-1, t, 0)
	}
}

func (fc *funcCompiler) emitLocalOp(ci *cfgInst) {
	in := ci.inst
	idx := int(in.A)
	d := ci.depth

	switch in.Op {
	case qjsbc.OpGetLoc:
		fc.emitGetLocTyped(idx, d)
	case qjsbc.OpPutLoc:
		fc.emitPutOrSetLocTyped(idx, d-1, false)
	case qjsbc.OpSetLoc:
		fc.emitPutOrSetLocTyped(idx, d-1, true)
	case qjsbc.OpGetArg:
		fc.emitLoadArgBorrowed(idx, fc.stackSlot[d])
		fc.emitDupIfRC(fc.stackSlot[d])
	case qjsbc.OpPutArg:
		fc.emitEnsureStackBoxed(d-1, fc.inType(d-1))
		fc.emitStoreArg(idx, fc.stackSlot[d-1])
	case qjsbc.OpSetArg:
		inT := fc.inType(d - 1)
		fc.emitEnsureStackBoxed(d-1, inT)
		fc.c.LocalGet(fc.stackSlot[d-1])
		fc.c.LocalSet(fc.tmpA)

		if inT == vtAny {
			fc.emitDupIfRC(fc.tmpA)
		}

		fc.emitStoreArg(idx, fc.tmpA)
	case qjsbc.OpSetLocUninitialized:
		fc.c.U64Const(rtabi.JSUninitialized)
		fc.c.LocalSet(fc.tmpA)
		fc.emitStoreVar(idx, fc.tmpA)
	case qjsbc.OpGetLocCheck:
		fc.emitLoadVarBorrowed(idx, fc.tmpA)
		fc.emitCheckTDZ(fc.tmpA, true, int32(idx), rtabi.ThrowUninitLocal, d, ci.catches)
		fc.c.LocalGet(fc.tmpA)
		fc.c.LocalSet(fc.stackSlot[d])

		if fc.outType(d) == vtAny {
			fc.emitDupIfRC(fc.stackSlot[d])
		}
	case qjsbc.OpPutLocCheck:
		fc.emitLoadVarBorrowed(idx, fc.tmpA)
		fc.emitCheckTDZ(fc.tmpA, true, int32(idx), rtabi.ThrowUninitLocal, d, ci.catches)
		fc.emitEnsureStackBoxed(d-1, fc.inType(d-1))
		fc.emitStoreVar(idx, fc.stackSlot[d-1])
	case qjsbc.OpPutLocCheckInit:
		fc.emitLoadVarBorrowed(idx, fc.tmpA)
		fc.emitCheckTDZ(fc.tmpA, false, 0, rtabi.ThrowThisInitOnce, d, ci.catches)
		fc.emitEnsureStackBoxed(d-1, fc.inType(d-1))
		fc.emitStoreVar(idx, fc.stackSlot[d-1])
	case qjsbc.OpGetVarRef:
		fc.emitLoadOuterVarRefPtr(idx)
		fc.c.LocalGet(fc.tmpPtr)
		fc.c.Mem(opI64Load, 3, 0)
		fc.c.LocalSet(fc.stackSlot[d])
		fc.emitDupIfRC(fc.stackSlot[d])
	case qjsbc.OpPutVarRef:
		fc.emitEnsureStackBoxed(d-1, fc.inType(d-1))
		fc.emitStoreOuterVarRef(idx, fc.stackSlot[d-1])
	case qjsbc.OpSetVarRef:
		inT := fc.inType(d - 1)
		fc.emitEnsureStackBoxed(d-1, inT)
		fc.c.LocalGet(fc.stackSlot[d-1])
		fc.c.LocalSet(fc.tmpA)

		if inT == vtAny {
			fc.emitDupIfRC(fc.tmpA)
		}

		fc.emitStoreOuterVarRef(idx, fc.tmpA)
	case qjsbc.OpGetVarRefCheck:
		fc.emitLoadOuterVarRefPtr(idx)
		fc.c.LocalGet(fc.tmpPtr)
		fc.c.Mem(opI64Load, 3, 0)
		fc.c.LocalSet(fc.tmpA)
		fc.emitCheckTDZ(fc.tmpA, true, int32(idx), rtabi.ThrowUninitVarRef, d, ci.catches)
		fc.c.LocalGet(fc.tmpA)
		fc.c.LocalSet(fc.stackSlot[d])
		fc.emitDupIfRC(fc.stackSlot[d])
	case qjsbc.OpPutVarRefCheck:
		fc.emitLoadOuterVarRefPtr(idx)
		fc.c.LocalGet(fc.tmpPtr)
		fc.c.Mem(opI64Load, 3, 0)
		fc.c.LocalSet(fc.tmpA)
		fc.emitCheckTDZ(fc.tmpA, true, int32(idx), rtabi.ThrowUninitVarRef, d, ci.catches)
		fc.emitEnsureStackBoxed(d-1, fc.inType(d-1))
		fc.emitStoreOuterVarRef(idx, fc.stackSlot[d-1])
	case qjsbc.OpPutVarRefCheckInit:
		fc.emitLoadOuterVarRefPtr(idx)
		fc.c.LocalGet(fc.tmpPtr)
		fc.c.Mem(opI64Load, 3, 0)
		fc.c.LocalSet(fc.tmpA)
		fc.emitCheckTDZ(fc.tmpA, false, int32(idx), rtabi.ThrowUninitVarRef, d, ci.catches)
		fc.emitEnsureStackBoxed(d-1, fc.inType(d-1))
		fc.emitStoreOuterVarRef(idx, fc.stackSlot[d-1])
	case qjsbc.OpCloseLoc:
		if vrIdx, ok := fc.locVarRef[idx]; ok {
			fc.mod.UseRT(rtabi.CloseLoc)
			fc.c.LocalGet(paramCtx)
			fc.c.I32Const(int32(vrIdx))
			fc.c.CallRT(rtabi.CloseLoc)
			fc.emitTeeVarRefPtr(vrIdx)
			fc.c.Op(opI32Eqz)
			fc.c.If(tVoid)
			fc.pushFrame(ctrlIf, -1)
			fc.emitOnException(d, ci.catches)
			fc.popFrame()
			fc.c.End()
			fc.emitStoreVarRefPtr(vrIdx)
		}
	case qjsbc.OpIncLoc:
		fc.emitIncDecLoc(ci, idx, true)
	case qjsbc.OpDecLoc:
		fc.emitIncDecLoc(ci, idx, false)
	case qjsbc.OpAddLoc:
		fc.emitAddLoc(ci, idx)
	}
}

func (fc *funcCompiler) emitGetLocTyped(idx, d int) {
	if _, isCap := fc.locVarRef[idx]; isCap {
		fc.emitLoadVarBorrowed(idx, fc.stackSlot[d])
		fc.emitDupIfRC(fc.stackSlot[d])

		return
	}

	outT := fc.outType(d)

	switch fc.varRepOf(idx) {
	case repI32:
		fc.c.LocalGet(fc.varI32[idx])
		fc.c.LocalSet(fc.stackI32[d])
	case repF64:
		fc.c.LocalGet(fc.varF64[idx])
		fc.c.LocalSet(fc.stackF64[d])
	case repNonRC:
		fc.c.LocalGet(fc.varLocal[idx])

		if outT.isUnboxedI32() {
			fc.c.Op(opI32WrapI64)
			fc.c.LocalSet(fc.stackI32[d])
		} else {
			fc.c.LocalSet(fc.stackSlot[d])
		}
	default:
		fc.c.LocalGet(fc.varLocal[idx])

		switch {
		case outT.isUnboxedI32():
			fc.c.Op(opI32WrapI64)
			fc.c.LocalSet(fc.stackI32[d])
		case outT == vtNonRC:
			fc.c.LocalSet(fc.stackSlot[d])
		default:
			fc.c.LocalSet(fc.stackSlot[d])
			fc.emitDupIfRC(fc.stackSlot[d])
		}
	}
}

func (fc *funcCompiler) emitPutOrSetLocTyped(idx, valIdx int, keepOnStack bool) {
	inT := fc.inType(valIdx)

	if _, isCap := fc.locVarRef[idx]; isCap {
		fc.emitEnsureStackBoxed(valIdx, inT)

		if keepOnStack {
			fc.c.LocalGet(fc.stackSlot[valIdx])
			fc.c.LocalSet(fc.tmpA)

			if inT == vtAny {
				fc.emitDupIfRC(fc.tmpA)
			}

			fc.emitStoreVar(idx, fc.tmpA)
		} else {
			fc.emitStoreVar(idx, fc.stackSlot[valIdx])
		}

		return
	}

	switch fc.varRepOf(idx) {
	case repI32:
		fc.c.LocalGet(fc.stackI32[valIdx])
		fc.c.LocalSet(fc.varI32[idx])
	case repF64:
		fc.emitPushStackF64(valIdx, inT)
		fc.c.LocalSet(fc.varF64[idx])
	case repNonRC:
		fc.emitPushStackBoxed(valIdx, inT)
		fc.c.LocalSet(fc.varLocal[idx])
	default:
		fc.emitPushStackBoxed(valIdx, inT)
		fc.c.LocalSet(fc.tmpA)

		if keepOnStack && inT == vtAny {
			fc.emitDupIfRC(fc.tmpA)
		}

		prevT := fc.types.instVarIn[fc.curInstIdx]
		if prevT.isNonRC() {
			fc.c.LocalGet(fc.tmpA)
			fc.c.LocalSet(fc.varLocal[idx])
		} else {
			fc.emitReplaceLocal(fc.varLocal[idx], fc.tmpA)
		}
	}
}

func (fc *funcCompiler) emitStoreOuterVarRef(idx int, newValLocal uint32) {
	fc.emitLoadOuterVarRefPtr(idx)
	fc.c.LocalGet(fc.tmpPtr)
	fc.c.Mem(opI64Load, 3, 0)
	fc.c.LocalSet(fc.tmpOld)

	fc.c.LocalGet(fc.tmpPtr)
	fc.c.LocalGet(newValLocal)
	fc.c.Mem(opI64Store, 3, 0)

	fc.emitFreeIfRC(fc.tmpOld)
}

func (fc *funcCompiler) emitCheckTDZ(
	valLocal uint32,
	throwIfUninit bool,
	atomOrIdx, errCode int32,
	unwindDepth int,
	catches []catchFrame,
) {
	fc.mod.UseRT(rtabi.ThrowError)
	fc.c.LocalGet(valLocal)
	fc.c.U64Const(rtabi.JSUninitialized)

	if throwIfUninit {
		fc.c.Op(opI64Eq)
	} else {
		fc.c.Op(opI64Ne)
	}

	fc.c.If(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.emitUpdateCurPC()
	fc.c.LocalGet(paramCtx)
	fc.c.I32Const(atomOrIdx)
	fc.c.I32Const(errCode)
	fc.c.CallRT(rtabi.ThrowError)
	fc.c.Op(opDrop)
	fc.emitOnException(unwindDepth, catches)
	fc.popFrame()
	fc.c.End()
}

func (fc *funcCompiler) emitPropOrGlobalOp(ci *cfgInst) {
	in := ci.inst
	d := ci.depth
	s := fc.stackSlot

	switch in.Op {
	case qjsbc.OpGetField:
		if !fc.hasBorrowedObj {
			fc.emitEnsureStackBoxed(d-1, fc.inType(d-1))
		}

		fc.emitGetField(ci, false, 0)
	case qjsbc.OpGetField2:
		if !fc.hasBorrowedObj {
			fc.emitEnsureStackBoxed(d-1, fc.inType(d-1))
		}

		fc.emitGetField(ci, true, 0)
	case qjsbc.OpGetLength:
		if !fc.hasBorrowedObj {
			fc.emitEnsureStackBoxed(d-1, fc.inType(d-1))
		}

		fc.emitGetField(ci, false, rtabi.AtomLength)
	case qjsbc.OpPutField:
		if !fc.hasBorrowedObj {
			fc.emitEnsureStackBoxed(d-2, fc.inType(d-2))
		}

		fc.emitEnsureStackBoxed(d-1, fc.inType(d-1))
		fc.emitPutField(ci)
	case qjsbc.OpGetArrayEl:
		fc.emitGetArrayEl(ci, false)
	case qjsbc.OpGetArrayEl2:
		fc.emitGetArrayEl(ci, true)
	case qjsbc.OpPutArrayEl:
		fc.emitPutArrayEl(ci)
	case qjsbc.OpGetVar, qjsbc.OpGetVarUndef:
		fc.emitGetVar(ci, in.Op == qjsbc.OpGetVarUndef)
	case qjsbc.OpPutVar, qjsbc.OpPutVarInit:
		fc.emitEnsureStackBoxed(d-1, fc.inType(d-1))
		fc.emitPutVar(ci, in.Op == qjsbc.OpPutVarInit)
	case qjsbc.OpDefineVar, qjsbc.OpCheckDefineVar:
		fc.emitUpdateCurPC()
		fc.mod.UseRT(rtabi.DefineVar)
		fc.c.LocalGet(paramCtx)
		fc.emitLoadAtom(ci)
		fc.c.I32Const(in.B)

		if in.Op == qjsbc.OpCheckDefineVar {
			fc.c.I32Const(1)
		} else {
			fc.c.I32Const(0)
		}

		fc.c.CallRT(rtabi.DefineVar)
		fc.emitCheckStatus(d, ci.catches)
	case qjsbc.OpDefineFunc:
		fc.emitEnsureStackBoxed(d-1, fc.inType(d-1))
		fc.emitUpdateCurPC()
		fc.mod.UseRT(rtabi.DefineFunc)
		fc.c.LocalGet(paramCtx)
		fc.emitLoadAtom(ci)
		fc.c.LocalGet(s[d-1])
		fc.c.I32Const(in.B)
		fc.c.CallRT(rtabi.DefineFunc)
		fc.emitCheckStatus(d-1, ci.catches)
	case qjsbc.OpDelete:
		fc.emitEnsureRangeBoxed(d-2, d)
		fc.emitUpdateCurPC()
		fc.mod.UseRT(rtabi.Delete)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(s[d-2])
		fc.c.LocalGet(s[d-1])
		fc.c.CallRT(rtabi.Delete)
		fc.c.LocalTee(fc.tmpRes)
		fc.c.LocalSet(s[d-2])
		fc.emitCheckException(fc.tmpRes, d-2, ci.catches)
	case qjsbc.OpDeleteVar:
		fc.emitUpdateCurPC()
		fc.mod.UseRT(rtabi.DeleteVar)
		fc.c.LocalGet(paramCtx)
		fc.emitLoadAtom(ci)
		fc.c.CallRT(rtabi.DeleteVar)
		fc.c.LocalTee(fc.tmpRes)
		fc.c.LocalSet(s[d])
		fc.emitCheckException(fc.tmpRes, d, ci.catches)
	case qjsbc.OpGetRefValue:
		fc.emitEnsureRangeBoxed(d-2, d)
		fc.emitUpdateCurPC()
		fc.mod.UseRT(rtabi.GetRefValue)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(s[d-2])
		fc.c.LocalGet(s[d-1])
		fc.c.CallRT(rtabi.GetRefValue)
		fc.c.LocalTee(fc.tmpRes)
		fc.c.LocalSet(s[d])
		fc.emitCheckException(fc.tmpRes, d, ci.catches)
	case qjsbc.OpPutRefValue:
		fc.emitEnsureRangeBoxed(d-3, d)
		fc.emitUpdateCurPC()
		fc.mod.UseRT(rtabi.PutRefValue)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(s[d-3])
		fc.c.LocalGet(s[d-2])
		fc.c.LocalGet(s[d-1])
		fc.c.CallRT(rtabi.PutRefValue)
		fc.emitCheckStatus(d-3, ci.catches)
	case qjsbc.OpMakeVarRef, qjsbc.OpMakeLocRef, qjsbc.OpMakeArgRef, qjsbc.OpMakeVarRefRef:
		fc.emitMakeRef(ci)
	}
}

func (fc *funcCompiler) emitMakeRef(ci *cfgInst) {
	in := ci.inst
	d := ci.depth
	s := fc.stackSlot

	fc.emitUpdateCurPC()
	fc.emitAllocTempSP(1)

	if in.Op == qjsbc.OpMakeVarRef {
		fc.mod.UseRT(rtabi.MakeVarRef)
		fc.c.LocalGet(paramCtx)
		fc.emitLoadAtom(ci)
		fc.c.LocalGet(fc.tmpPtr)
		fc.c.CallRT(rtabi.MakeVarRef)
	} else {
		var kind int32

		switch in.Op {
		case qjsbc.OpMakeLocRef:
			kind = 0
		case qjsbc.OpMakeArgRef:
			kind = 1
		default:
			kind = 2
		}

		fc.mod.UseRT(rtabi.MakeLocalRef)
		fc.c.LocalGet(paramCtx)
		fc.c.I32Const(kind)
		fc.emitLoadAtom(ci)
		fc.c.I32Const(in.B)
		fc.c.LocalGet(fc.tmpPtr)
		fc.c.CallRT(rtabi.MakeLocalRef)
	}

	fc.c.LocalSet(fc.tmpRes)
	fc.c.LocalGet(fc.tmpPtr)
	fc.c.Mem(opI64Load, 3, 0)
	fc.c.LocalSet(fc.tmpB)
	fc.emitRestoreTempSP()

	fc.emitCheckException(fc.tmpRes, d, ci.catches)
	fc.c.LocalGet(fc.tmpRes)
	fc.c.LocalSet(s[d])
	fc.c.LocalGet(fc.tmpB)
	fc.c.LocalSet(s[d+1])
}

func (fc *funcCompiler) emitObjPropOp(ci *cfgInst) {
	in := ci.inst
	d := ci.depth
	s := fc.stackSlot

	if in.Op == qjsbc.OpCopyDataProperties {
		mask := in.A
		i0 := d - 1 - int(mask&3)
		i1 := d - 1 - int((mask>>2)&7)
		i2 := d - 1 - int((mask>>5)&7)

		fc.emitEnsureStackBoxed(i0, fc.inType(i0))
		fc.emitEnsureStackBoxed(i1, fc.inType(i1))
		fc.emitEnsureStackBoxed(i2, fc.inType(i2))
	} else if pop, _, err := opStackDelta(in, d, ci.catches); err == nil && pop > 0 {
		fc.emitEnsureRangeBoxed(d-pop, d)
	}

	switch in.Op {
	case qjsbc.OpDefineField:
		if ci.litSlotIdx >= 0 && fc.abi.OffObjProp != 0 {
			fc.mod.NeedMemory = true
			fc.c.LocalGet(s[d-2])
			fc.c.Op(opI32WrapI64)
			fc.c.Mem(opI32Load, 2, fc.abi.OffObjProp)
			fc.c.LocalGet(s[d-1])
			fc.c.Mem(opI64Store, 3, uint32(ci.litSlotIdx)*fc.abi.SizeofJSProperty+fc.abi.OffPropValue)

			return
		}

		fc.emitUpdateCurPC()
		fc.mod.UseRT(rtabi.DefineField)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(s[d-2])
		fc.emitLoadAtom(ci)
		fc.c.LocalGet(s[d-1])
		fc.c.CallRT(rtabi.DefineField)
		fc.emitCheckStatus(d-1, ci.catches)
	case qjsbc.OpDefineArrayEl:
		fc.emitUpdateCurPC()
		fc.mod.UseRT(rtabi.DefineArrayEl)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(s[d-3])
		fc.c.LocalGet(s[d-2])
		fc.c.LocalGet(s[d-1])
		fc.c.CallRT(rtabi.DefineArrayEl)
		fc.emitCheckStatus(d-1, ci.catches)
	case qjsbc.OpAppend:
		fc.emitUpdateCurPC()
		fc.emitAllocTempSP(3)
		fc.c.LocalGet(fc.tmpPtr)
		fc.c.LocalGet(s[d-3])
		fc.c.Mem(opI64Store, 3, 0)
		fc.c.LocalGet(fc.tmpPtr)
		fc.c.LocalGet(s[d-2])
		fc.c.Mem(opI64Store, 3, 8)
		fc.c.LocalGet(fc.tmpPtr)
		fc.c.LocalGet(s[d-1])
		fc.c.Mem(opI64Store, 3, 16)
		fc.mod.UseRT(rtabi.Append)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(fc.tmpPtr)
		fc.c.CallRT(rtabi.Append)
		fc.c.LocalSet(fc.tmpI0)
		fc.c.LocalGet(fc.tmpPtr)
		fc.c.Mem(opI64Load, 3, 8)
		fc.c.LocalSet(s[d-2])
		fc.emitRestoreTempSP()
		fc.c.LocalGet(fc.tmpI0)
		fc.emitCheckStatus(d-1, ci.catches)
	case qjsbc.OpCopyDataProperties:
		mask := in.A

		fc.emitUpdateCurPC()
		fc.mod.UseRT(rtabi.CopyDataProperties)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(s[d-1-int(mask&3)])
		fc.c.LocalGet(s[d-1-int((mask>>2)&7)])
		fc.c.LocalGet(s[d-1-int((mask>>5)&7)])
		fc.c.CallRT(rtabi.CopyDataProperties)
		fc.emitCheckStatus(d, ci.catches)
	case qjsbc.OpSetName:
		fc.emitUpdateCurPC()
		fc.mod.UseRT(rtabi.SetName)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(s[d-1])
		fc.emitLoadAtom(ci)
		fc.c.CallRT(rtabi.SetName)
		fc.emitCheckStatus(d, ci.catches)
	case qjsbc.OpSetNameComputed:
		fc.emitUpdateCurPC()
		fc.mod.UseRT(rtabi.SetNameComputed)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(s[d-1])
		fc.c.LocalGet(s[d-2])
		fc.c.CallRT(rtabi.SetNameComputed)
		fc.emitCheckStatus(d, ci.catches)
	case qjsbc.OpSetProto:
		fc.emitUpdateCurPC()
		fc.mod.UseRT(rtabi.SetProto)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(s[d-2])
		fc.c.LocalGet(s[d-1])
		fc.c.CallRT(rtabi.SetProto)
		fc.emitCheckStatus(d-1, ci.catches)
	case qjsbc.OpSetHomeObject:
		fc.mod.UseRT(rtabi.SetHomeObject)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(s[d-2])
		fc.c.LocalGet(s[d-1])
		fc.c.CallRT(rtabi.SetHomeObject)
	case qjsbc.OpDefineMethod:
		fc.emitUpdateCurPC()
		fc.mod.UseRT(rtabi.DefineMethod)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(s[d-2])
		fc.emitLoadAtom(ci)
		fc.c.LocalGet(s[d-1])
		fc.c.I32Const(in.B)
		fc.c.CallRT(rtabi.DefineMethod)
		fc.emitCheckStatus(d-1, ci.catches)
	case qjsbc.OpDefineMethodComputed:
		fc.emitUpdateCurPC()
		fc.mod.UseRT(rtabi.DefineMethodComputed)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(s[d-3])
		fc.c.LocalGet(s[d-2])
		fc.c.LocalGet(s[d-1])
		fc.c.I32Const(in.A)
		fc.c.CallRT(rtabi.DefineMethodComputed)
		fc.emitCheckStatus(d-2, ci.catches)
	}
}

func (fc *funcCompiler) emitClassPrivateOp(ci *cfgInst) {
	in := ci.inst
	d := ci.depth
	s := fc.stackSlot

	if pop, _, err := opStackDelta(in, d, ci.catches); err == nil && pop > 0 {
		fc.emitEnsureRangeBoxed(d-pop, d)
	}

	switch in.Op {
	case qjsbc.OpDefineClass, qjsbc.OpDefineClassComputed:
		fc.emitDefineClass(ci)
	case qjsbc.OpGetSuper:
		fc.emitUpdateCurPC()
		fc.mod.UseRT(rtabi.GetSuper)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(s[d-1])
		fc.c.CallRT(rtabi.GetSuper)
		fc.c.LocalTee(fc.tmpRes)
		fc.c.LocalSet(s[d-1])
		fc.emitCheckException(fc.tmpRes, d-1, ci.catches)
	case qjsbc.OpGetSuperValue:
		fc.emitUpdateCurPC()
		fc.mod.UseRT(rtabi.GetSuperValue)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(s[d-3])
		fc.c.LocalGet(s[d-2])
		fc.c.LocalGet(s[d-1])
		fc.c.CallRT(rtabi.GetSuperValue)
		fc.c.LocalTee(fc.tmpRes)
		fc.c.LocalSet(s[d-3])
		fc.emitCheckException(fc.tmpRes, d-3, ci.catches)
	case qjsbc.OpPutSuperValue:
		fc.emitUpdateCurPC()
		fc.mod.UseRT(rtabi.PutSuperValue)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(s[d-4])
		fc.c.LocalGet(s[d-3])
		fc.c.LocalGet(s[d-2])
		fc.c.LocalGet(s[d-1])
		fc.c.CallRT(rtabi.PutSuperValue)
		fc.emitCheckStatus(d-4, ci.catches)
	case qjsbc.OpGetPrivateField:
		fc.emitUpdateCurPC()
		fc.mod.UseRT(rtabi.GetPrivateField)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(s[d-2])
		fc.c.LocalGet(s[d-1])
		fc.c.CallRT(rtabi.GetPrivateField)
		fc.c.LocalTee(fc.tmpRes)
		fc.c.LocalSet(s[d-2])
		fc.emitCheckException(fc.tmpRes, d-2, ci.catches)
	case qjsbc.OpPutPrivateField:
		fc.emitUpdateCurPC()
		fc.mod.UseRT(rtabi.PutPrivateField)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(s[d-3])
		fc.c.LocalGet(s[d-2])
		fc.c.LocalGet(s[d-1])
		fc.c.CallRT(rtabi.PutPrivateField)
		fc.emitCheckStatus(d-3, ci.catches)
	case qjsbc.OpDefinePrivateField:
		fc.emitUpdateCurPC()
		fc.mod.UseRT(rtabi.DefinePrivateField)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(s[d-3])
		fc.c.LocalGet(s[d-2])
		fc.c.LocalGet(s[d-1])
		fc.c.CallRT(rtabi.DefinePrivateField)
		fc.emitCheckStatus(d-2, ci.catches)
	case qjsbc.OpCheckCtorReturn:
		fc.emitCheckCtorReturn(ci)
	case qjsbc.OpCheckCtor:
		fc.mod.UseRT(rtabi.GetNewTarget)
		fc.mod.UseRT(rtabi.ThrowError)
		fc.c.LocalGet(paramCtx)
		fc.c.CallRT(rtabi.GetNewTarget)
		fc.c.LocalTee(fc.tmpA)
		fc.c.U64Const(rtabi.JSUndefined)
		fc.c.Op(opI64Eq)
		fc.c.If(tVoid)
		fc.pushFrame(ctrlIf, -1)
		fc.emitUpdateCurPC()
		fc.c.LocalGet(paramCtx)
		fc.c.I32Const(0)
		fc.c.I32Const(rtabi.ThrowClassCtorNoNew)
		fc.c.CallRT(rtabi.ThrowError)
		fc.c.Op(opDrop)
		fc.emitOnException(d, ci.catches)
		fc.popFrame()
		fc.c.End()
		fc.emitFreeIfRC(fc.tmpA)
	case qjsbc.OpInitCtor:
		fc.emitUpdateCurPC()
		fc.mod.UseRT(rtabi.InitCtor)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(paramFuncObj)
		fc.c.LocalGet(paramArgc)
		fc.c.LocalGet(paramArgv)
		fc.c.CallRT(rtabi.InitCtor)
		fc.c.LocalTee(fc.tmpRes)
		fc.c.LocalSet(s[d])
		fc.emitCheckException(fc.tmpRes, d, ci.catches)
	case qjsbc.OpCheckBrand:
		fc.emitUpdateCurPC()
		fc.mod.UseRT(rtabi.CheckBrand)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(s[d-2])
		fc.c.LocalGet(s[d-1])
		fc.c.CallRT(rtabi.CheckBrand)
		fc.emitCheckStatus(d, ci.catches)
	case qjsbc.OpAddBrand:
		fc.emitUpdateCurPC()
		fc.mod.UseRT(rtabi.AddBrand)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(s[d-2])
		fc.c.LocalGet(s[d-1])
		fc.c.CallRT(rtabi.AddBrand)
		fc.emitCheckStatus(d-2, ci.catches)
	}
}

func (fc *funcCompiler) emitDefineClass(ci *cfgInst) {
	in := ci.inst
	d := ci.depth
	s := fc.stackSlot
	computed := in.Op == qjsbc.OpDefineClassComputed
	nSlots := 2

	if computed {
		nSlots = 3
	}

	fc.emitUpdateCurPC()
	fc.emitAllocTempSP(nSlots)

	for i := range nSlots {
		fc.c.LocalGet(fc.tmpPtr)
		fc.c.LocalGet(s[d-nSlots+i])
		fc.c.Mem(opI64Store, 3, uint32(i)*8)
	}

	fc.mod.UseRT(rtabi.DefineClass)
	fc.c.LocalGet(paramCtx)
	fc.c.LocalGet(fc.tmpPtr)
	fc.emitLoadAtom(ci)
	fc.c.I32Const(in.B)

	if computed {
		fc.c.I32Const(1)
	} else {
		fc.c.I32Const(0)
	}

	fc.c.CallRT(rtabi.DefineClass)
	fc.c.LocalSet(fc.tmpI0)

	// Load resulting (ctor, proto) from the last 2 slots of tmpPtr.
	base := uint32(nSlots - 2)

	fc.c.LocalGet(fc.tmpPtr)
	fc.c.Mem(opI64Load, 3, base*8)
	fc.c.LocalSet(fc.tmpA)
	fc.c.LocalGet(fc.tmpPtr)
	fc.c.Mem(opI64Load, 3, (base+1)*8)
	fc.c.LocalSet(fc.tmpB)
	fc.emitRestoreTempSP()

	unwindDepth := d - 2

	fc.c.LocalGet(fc.tmpI0)
	fc.emitCheckStatus(unwindDepth, ci.catches)

	fc.c.LocalGet(fc.tmpA)
	fc.c.LocalSet(s[d-2])
	fc.c.LocalGet(fc.tmpB)
	fc.c.LocalSet(s[d-1])
}

func (fc *funcCompiler) emitCheckCtorReturn(ci *cfgInst) {
	d := ci.depth
	s := fc.stackSlot
	top := s[d-1]

	// If top is JS_TAG_OBJECT -> push JS_FALSE.
	// Else if top is JS_UNDEFINED -> push JS_TRUE.
	// Else -> throw TypeError.
	fc.c.LocalGet(top)
	fc.c.I64Const(32)
	fc.c.Op(opI64ShrU)
	fc.c.Op(opI32WrapI64)
	fc.c.I32Const(rtabi.TagObject)
	fc.c.Op(opI32Eq)
	fc.c.If(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.c.U64Const(rtabi.JSFalse)
	fc.c.LocalSet(s[d])
	fc.c.Else()
	fc.c.LocalGet(top)
	fc.c.U64Const(rtabi.JSUndefined)
	fc.c.Op(opI64Eq)
	fc.c.If(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.c.U64Const(rtabi.JSTrue)
	fc.c.LocalSet(s[d])
	fc.c.Else()
	fc.emitUpdateCurPC()
	fc.mod.UseRT(rtabi.ThrowError)
	fc.c.LocalGet(paramCtx)
	fc.c.I32Const(0)
	fc.c.I32Const(rtabi.ThrowDerivedCtorReturn)
	fc.c.CallRT(rtabi.ThrowError)
	fc.c.Op(opDrop)
	fc.emitOnException(d, ci.catches)
	fc.popFrame()
	fc.c.End()
	fc.popFrame()
	fc.c.End()
}

func (fc *funcCompiler) emitPlainCallOp(ci *cfgInst) {
	in := ci.inst
	d := ci.depth
	s := fc.stackSlot
	argc := int(in.A)
	base := d - argc - 1

	if !fc.activeCallBorrow.hasFunc {
		fc.emitEnsureStackBoxed(base, fc.inType(base))
	}

	for i := range argc {
		if i >= maxBorrowedCallArgs || !fc.activeCallBorrow.argValid[i] {
			fc.emitEnsureStackBoxed(base+1+i, fc.inType(base+1+i))
		}
	}

	if fc.opt.EnableSpeculate && fc.spec == nil && ci.icIndex >= 0 && fc.abi.HasPropIC() {
		fnReg := s[base]
		if fc.activeCallBorrow.hasFunc {
			fnReg = fc.activeCallBorrow.funcReg
		}

		fc.emitRecordCallIC(ci, fnReg)
	}

	fc.emitCallOrInline(s[base], 0, false, argc, base+1, s[base+1:d], base, ci.catches)

	if in.Op == qjsbc.OpTailCall {
		fc.c.LocalGet(fc.tmpRes)
		fc.c.LocalSet(fc.retVal)
		fc.emitClearUnboxedStackSlots(base, fc.curInTypes)
		fc.c.I32Const(int32(base))
		fc.c.LocalSet(fc.errDepth)
		fc.c.Br(fc.frameDepth(ctrlReturn, -1))

		return
	}

	fc.c.LocalGet(fc.tmpRes)
	fc.c.LocalSet(s[base])
}

func (fc *funcCompiler) emitCallOp(ci *cfgInst) {
	in := ci.inst
	d := ci.depth
	s := fc.stackSlot

	switch in.Op {
	case qjsbc.OpCall, qjsbc.OpTailCall:
		fc.emitPlainCallOp(ci)
	case qjsbc.OpCallMethod, qjsbc.OpTailCallMethod:
		argc := int(in.A)
		base := d - argc - 2

		if !fc.activeCallBorrow.hasThis {
			fc.emitEnsureStackBoxed(base, fc.inType(base))
		}

		fc.emitEnsureStackBoxed(base+1, fc.inType(base+1))

		for i := range argc {
			if i >= maxBorrowedCallArgs || !fc.activeCallBorrow.argValid[i] {
				fc.emitEnsureStackBoxed(base+2+i, fc.inType(base+2+i))
			}
		}

		fc.emitCallOrInline(s[base+1], s[base], true, argc, base+2, s[base+2:d], base, ci.catches)

		if in.Op == qjsbc.OpTailCallMethod {
			fc.c.LocalGet(fc.tmpRes)
			fc.c.LocalSet(fc.retVal)
			fc.emitClearUnboxedStackSlots(base, fc.curInTypes)
			fc.c.I32Const(int32(base))
			fc.c.LocalSet(fc.errDepth)
			fc.c.Br(fc.frameDepth(ctrlReturn, -1))

			return
		}

		fc.c.LocalGet(fc.tmpRes)
		fc.c.LocalSet(s[base])
	case qjsbc.OpCallConstructor:
		argc := int(in.A)
		base := d - argc - 2
		fc.emitEnsureRangeBoxed(base, d)

		if ct, dead := fc.deadCtors[fc.curInstIdx]; dead {
			fc.emitElidedDeadCtor(ct, s, base, argc, ci.catches)
		} else {
			fc.emitCallCtor(s[base], s[base+1], argc, s[base+2:d], base, ci.catches)
		}

		fc.c.LocalGet(fc.tmpRes)
		fc.c.LocalSet(s[base])
	case qjsbc.OpArrayFrom:
		argc := int(in.A)
		base := d - argc
		fc.emitEnsureRangeBoxed(base, d)

		fc.emitUpdateCurPC()

		if argc == 0 {
			fc.mod.UseRT(rtabi.NewArray)
			fc.c.LocalGet(paramCtx)
			fc.c.CallRT(rtabi.NewArray)
			fc.c.LocalSet(fc.tmpRes)
		} else {
			fc.emitAllocTempSP(argc)

			for i := range argc {
				fc.c.LocalGet(fc.tmpPtr)
				fc.c.LocalGet(s[base+i])
				fc.c.Mem(opI64Store, 3, uint32(i)*8)
			}

			fc.mod.UseRT(rtabi.ArrayFrom)
			fc.c.LocalGet(paramCtx)
			fc.c.I32Const(int32(argc))
			fc.c.LocalGet(fc.tmpPtr)
			fc.c.CallRT(rtabi.ArrayFrom)
			fc.c.LocalSet(fc.tmpRes)
			fc.emitRestoreTempSP()
		}

		fc.emitCheckException(fc.tmpRes, base, ci.catches)
		fc.c.LocalGet(fc.tmpRes)
		fc.c.LocalSet(s[base])
	case qjsbc.OpApply:
		base := d - 3
		fc.emitEnsureRangeBoxed(base, d)

		fc.emitUpdateCurPC()
		fc.mod.UseRT(rtabi.Apply)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(s[base])
		fc.c.LocalGet(s[base+1])
		fc.c.LocalGet(s[base+2])
		fc.c.I32Const(in.A)
		fc.c.CallRT(rtabi.Apply)
		fc.c.LocalTee(fc.tmpRes)
		fc.c.LocalSet(s[base])
		fc.emitCheckException(fc.tmpRes, base, ci.catches)
	}
}

func (fc *funcCompiler) emitCallOrInline(
	funcSlot, thisSlot uint32,
	hasThis bool,
	argc, argStackBase int,
	argSlots []uint32,
	unwindDepth int,
	catches []catchFrame,
) {
	if prep, ok := fc.specInlines[fc.curInstIdx]; ok {
		fc.emitGuardedInlineCall(prep, funcSlot, thisSlot, hasThis, argc, argStackBase, argSlots, unwindDepth, catches)

		return
	}

	if intr, ok := fc.specIntrinsics[fc.curInstIdx]; ok {
		fc.emitGuardedIntrinsicCall(intr, funcSlot, thisSlot, hasThis, argc, argStackBase, argSlots, unwindDepth, catches)

		return
	}

	fc.emitCallHelper(funcSlot, thisSlot, hasThis, argc, argStackBase, argSlots, unwindDepth, catches)
}

func (fc *funcCompiler) emitCallHelper(
	funcSlot, thisSlot uint32,
	hasThis bool,
	argc, argStackBase int,
	argSlots []uint32,
	unwindDepth int,
	catches []catchFrame,
) {
	if fc.directCallEnabled() {
		fc.emitCallDirect(funcSlot, thisSlot, hasThis, argc, argStackBase, argSlots, unwindDepth, catches)

		return
	}

	fc.emitUpdateCurPC()
	fc.emitCallSlow(funcSlot, thisSlot, hasThis, argc, argSlots)
	fc.emitCheckException(fc.tmpRes, unwindDepth, catches)
}

func (fc *funcCompiler) emitCallCtor(
	funcSlot, newTargetSlot uint32,
	argc int,
	argSlots []uint32,
	unwindDepth int,
	catches []catchFrame,
) {
	fc.emitUpdateCurPC()

	if argc == 0 {
		fc.mod.UseRT(rtabi.CallCtor)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(funcSlot)
		fc.c.LocalGet(newTargetSlot)
		fc.c.I32Const(0)
		fc.c.I32Const(0)
		fc.c.CallRT(rtabi.CallCtor)
		fc.c.LocalSet(fc.tmpRes)
	} else {
		fc.emitAllocTempSP(argc)

		for i := range argc {
			fc.c.LocalGet(fc.tmpPtr)
			fc.c.LocalGet(argSlots[i])
			fc.c.Mem(opI64Store, 3, uint32(i)*8)
		}

		fc.mod.UseRT(rtabi.CallCtor)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(funcSlot)
		fc.c.LocalGet(newTargetSlot)
		fc.c.I32Const(int32(argc))
		fc.c.LocalGet(fc.tmpPtr)
		fc.c.CallRT(rtabi.CallCtor)
		fc.c.LocalSet(fc.tmpRes)
		fc.emitRestoreTempSP()
	}

	fc.emitCheckException(fc.tmpRes, unwindDepth, catches)
}

func (fc *funcCompiler) emitControlOp(ci *cfgInst) {
	in := ci.inst
	d := ci.depth
	s := fc.stackSlot

	switch in.Op {
	case qjsbc.OpReturn:
		fc.emitPushStackBoxed(d-1, fc.inType(d-1))
		fc.c.LocalSet(fc.retVal)
		fc.emitClearUnboxedStackSlots(d-1, fc.curInTypes)
		fc.c.I32Const(int32(d - 1))
		fc.c.LocalSet(fc.errDepth)
		fc.c.Br(fc.frameDepth(ctrlReturn, -1))
	case qjsbc.OpReturnUndef:
		fc.c.U64Const(rtabi.JSUndefined)
		fc.c.LocalSet(fc.retVal)
		fc.emitClearUnboxedStackSlots(d, fc.curInTypes)
		fc.c.I32Const(int32(d))
		fc.c.LocalSet(fc.errDepth)
		fc.c.Br(fc.frameDepth(ctrlReturn, -1))
	case qjsbc.OpThrow:
		fc.emitEnsureStackBoxed(d-1, fc.inType(d-1))
		fc.emitUpdateCurPC()
		fc.mod.UseRT(rtabi.Throw)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(s[d-1])
		fc.c.CallRT(rtabi.Throw)
		fc.c.Op(opDrop)
		fc.emitOnException(d-1, ci.catches)
	case qjsbc.OpThrowError:
		fc.emitUpdateCurPC()
		fc.mod.UseRT(rtabi.ThrowError)
		fc.c.LocalGet(paramCtx)
		fc.emitLoadAtom(ci)
		fc.c.I32Const(in.B)
		fc.c.CallRT(rtabi.ThrowError)
		fc.c.Op(opDrop)
		fc.emitOnException(d, ci.catches)
	case qjsbc.OpCatch:
		// Non-RC catch marker keeps stack slot valid and non-refcounted.
		fc.c.U64Const(uint64(uint32(rtabi.TagCatchOffset)) << 32)
		fc.c.LocalSet(s[d])
	case qjsbc.OpNipCatch:
		// Move top ret_val aside, free intermediate slots down to nipSlot+1,
		// overwrite catch marker at nipSlot with ret_val.
		tTop := fc.inType(d - 1)
		fc.emitSaveStackToTmp(d-1, tTop, 0)

		for k := d - 2; k > ci.nipSlot; k-- {
			fc.emitFreeStackSlot(k, fc.inType(k))
		}

		fc.emitLoadTmpToStack(ci.nipSlot, tTop, 0)
	}
}

func (fc *funcCompiler) emitIterOp(ci *cfgInst) {
	in := ci.inst
	d := ci.depth
	s := fc.stackSlot

	if in.Op != qjsbc.OpForOfNext && in.Op != qjsbc.OpIteratorClose && d > 0 {
		fc.emitEnsureStackBoxed(d-1, fc.inType(d-1))
	}

	switch in.Op {
	case qjsbc.OpForInStart:
		fc.emitUpdateCurPC()
		fc.mod.UseRT(rtabi.ForInStart)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(s[d-1])
		fc.c.CallRT(rtabi.ForInStart)
		fc.c.LocalTee(fc.tmpRes)
		fc.c.LocalSet(s[d-1])
		fc.emitCheckException(fc.tmpRes, d-1, ci.catches)
	case qjsbc.OpForInNext:
		fc.emitUpdateCurPC()
		fc.emitAllocTempSP(1)
		fc.mod.UseRT(rtabi.ForInNext)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(s[d-1])
		fc.c.LocalGet(fc.tmpPtr)
		fc.c.CallRT(rtabi.ForInNext)
		fc.c.LocalSet(fc.tmpRes)
		fc.c.LocalGet(fc.tmpPtr)
		fc.c.Mem(opI64Load, 3, 0)
		fc.c.LocalSet(fc.tmpB)
		fc.emitRestoreTempSP()
		fc.emitCheckException(fc.tmpRes, d, ci.catches)
		fc.c.LocalGet(fc.tmpRes)
		fc.c.LocalSet(s[d])
		fc.c.LocalGet(fc.tmpB)
		fc.c.LocalSet(s[d+1])
	case qjsbc.OpForOfStart:
		fc.emitUpdateCurPC()
		fc.emitAllocTempSP(1)
		fc.mod.UseRT(rtabi.ForOfStart)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(s[d-1])
		fc.c.LocalGet(fc.tmpPtr)
		fc.c.CallRT(rtabi.ForOfStart)
		fc.c.LocalSet(fc.tmpRes)
		fc.c.LocalGet(fc.tmpPtr)
		fc.c.Mem(opI64Load, 3, 0)
		fc.c.LocalSet(fc.tmpB)
		fc.emitRestoreTempSP()
		fc.emitCheckException(fc.tmpRes, d-1, ci.catches)
		fc.c.LocalGet(fc.tmpRes)
		fc.c.LocalSet(s[d-1])
		fc.c.LocalGet(fc.tmpB)
		fc.c.LocalSet(s[d])
		fc.c.U64Const(uint64(uint32(rtabi.TagCatchOffset)) << 32)
		fc.c.LocalSet(s[d+1])
	case qjsbc.OpForOfNext:
		fc.emitForOfNext(ci)
	case qjsbc.OpIteratorGetValueDone:
		fc.emitUpdateCurPC()
		fc.emitAllocTempSP(1)
		fc.mod.UseRT(rtabi.IteratorGetValueDone)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(s[d-1])
		fc.c.LocalGet(fc.tmpPtr)
		fc.c.CallRT(rtabi.IteratorGetValueDone)
		fc.c.LocalSet(fc.tmpRes)
		fc.c.LocalGet(fc.tmpPtr)
		fc.c.Mem(opI64Load, 3, 0)
		fc.c.LocalSet(fc.tmpB)
		fc.emitRestoreTempSP()
		fc.emitCheckException(fc.tmpRes, d-1, ci.catches)
		fc.c.LocalGet(fc.tmpRes)
		fc.c.LocalSet(s[d-1])
		fc.c.LocalGet(fc.tmpB)
		fc.c.LocalSet(s[d])
	case qjsbc.OpIteratorClose:
		// Stack: iter (d-3), next (d-2), catch_offset (d-1).
		// Note: catch_offset is popped first so closing errors escape to outer catch!
		fc.emitUpdateCurPC()
		fc.emitFreeIfRC(s[d-2])
		fc.mod.UseRT(rtabi.IteratorClose)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(s[d-3])
		fc.c.I32Const(0)
		fc.c.CallRT(rtabi.IteratorClose)
		// Outer catch stack is ci.catches without the closed iterator marker.
		outerCatches := ci.catches[:len(ci.catches)-1]
		fc.emitCheckStatus(d-3, outerCatches)
	case qjsbc.OpIteratorNext:
		// Stack: iter (d-4), next (d-3), catch_offset (d-2), val (d-1).
		fc.emitUpdateCurPC()
		fc.c.LocalGet(s[d-3])
		fc.c.LocalSet(fc.tmpA)
		fc.emitDupIfRC(fc.tmpA)
		fc.c.LocalGet(s[d-4])
		fc.c.LocalSet(fc.tmpB)
		fc.emitDupIfRC(fc.tmpB)
		fc.mod.UseRT(rtabi.Call1)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(fc.tmpA)
		fc.c.LocalGet(fc.tmpB)
		fc.c.LocalGet(s[d-1])
		fc.c.CallRT(rtabi.Call1)
		fc.c.LocalTee(fc.tmpRes)
		fc.c.LocalSet(s[d-1])
		fc.emitCheckException(fc.tmpRes, d-1, ci.catches)
	case qjsbc.OpIteratorCall:
		fc.emitUpdateCurPC()
		fc.emitAllocTempSP(1)
		fc.mod.UseRT(rtabi.IteratorCall)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(s[d-4])
		fc.c.LocalGet(s[d-1])
		fc.c.I32Const(in.A)
		fc.c.LocalGet(fc.tmpPtr)
		fc.c.CallRT(rtabi.IteratorCall)
		fc.c.LocalSet(fc.tmpRes)
		fc.c.LocalGet(fc.tmpPtr)
		fc.c.Mem(opI64Load, 3, 0)
		fc.c.LocalSet(fc.tmpB)
		fc.emitRestoreTempSP()
		fc.emitCheckException(fc.tmpRes, d-1, ci.catches)
		fc.c.LocalGet(fc.tmpRes)
		fc.c.LocalSet(s[d-1])
		fc.c.LocalGet(fc.tmpB)
		fc.c.LocalSet(s[d])
	}
}

func (fc *funcCompiler) emitForOfNext(ci *cfgInst) {
	d := ci.depth
	s := fc.stackSlot
	base := d - 3 - int(ci.inst.A)

	fc.emitUpdateCurPC()
	fc.emitAllocTempSP(4)
	fc.c.LocalGet(fc.tmpPtr)
	fc.c.LocalGet(s[base])
	fc.c.Mem(opI64Store, 3, 0)
	fc.c.LocalGet(fc.tmpPtr)
	fc.c.LocalGet(s[base+1])
	fc.c.Mem(opI64Store, 3, 8)
	fc.c.LocalGet(fc.tmpPtr)
	fc.c.LocalGet(s[base+2])
	fc.c.Mem(opI64Store, 3, 16)
	fc.mod.UseRT(rtabi.ForOfNext)
	fc.c.LocalGet(paramCtx)
	fc.c.LocalGet(fc.tmpPtr)
	fc.c.LocalGet(fc.tmpPtr)
	fc.c.I32Const(24)
	fc.c.Op(opI32Add)
	fc.c.CallRT(rtabi.ForOfNext)
	fc.c.LocalSet(fc.tmpRes)
	// Write back possibly updated iter (set to JS_UNDEFINED when done/error).
	fc.c.LocalGet(fc.tmpPtr)
	fc.c.Mem(opI64Load, 3, 0)
	fc.c.LocalSet(s[base])
	fc.c.LocalGet(fc.tmpPtr)
	fc.c.Mem(opI64Load, 3, 24)
	fc.c.LocalSet(fc.tmpB)
	fc.emitRestoreTempSP()
	fc.emitCheckException(fc.tmpRes, d, ci.catches)
	fc.c.LocalGet(fc.tmpRes)
	fc.c.LocalSet(s[d])
	fc.c.LocalGet(fc.tmpB)
	fc.c.LocalSet(s[d+1])
}
