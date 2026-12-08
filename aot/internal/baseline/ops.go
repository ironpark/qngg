package baseline

import "github.com/ironpark/qngg/aot/internal/qjsbc"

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
		dst2 := fc.stackSlot[ci.depth-2]
		fc.emitUpdateCurPC()
		fc.mod.useRT(rtRegexp)
		fc.c.localGet(paramCtx)
		fc.c.localGet(dst2)
		fc.c.localGet(fc.stackSlot[ci.depth-1])
		fc.c.callRT(rtRegexp)
		fc.c.localTee(fc.tmpRes)
		fc.c.localSet(dst2)
		fc.emitCheckException(fc.tmpRes, ci.depth-2, ci.catches)

		return
	}

	dst := fc.stackSlot[ci.depth]

	switch in.Op {
	case qjsbc.OpPushI32:
		fc.c.u64Const(BoxInt32(in.A))
		fc.c.localSet(dst)
	case qjsbc.OpPushBigintI32:
		fc.c.u64Const(BoxShortBigInt(in.A))
		fc.c.localSet(dst)
	case qjsbc.OpUndefined:
		fc.c.u64Const(JSUndefined)
		fc.c.localSet(dst)
	case qjsbc.OpNull:
		fc.c.u64Const(JSNull)
		fc.c.localSet(dst)
	case qjsbc.OpPushFalse:
		fc.c.u64Const(JSFalse)
		fc.c.localSet(dst)
	case qjsbc.OpPushTrue:
		fc.c.u64Const(JSTrue)
		fc.c.localSet(dst)
	case qjsbc.OpPushConst:
		fc.emitPushConst(in.A, dst)
	case qjsbc.OpPushEmptyString:
		fc.mod.useRT(rtAtomToValue)
		fc.c.localGet(paramCtx)
		fc.c.i32Const(int32(AtomEmptyString))
		fc.c.callRT(rtAtomToValue)
		fc.c.localTee(fc.tmpRes)
		fc.c.localSet(dst)
		fc.emitCheckException(fc.tmpRes, ci.depth, ci.catches)
	case qjsbc.OpPushAtomValue:
		fc.mod.useRT(rtAtomToValue)
		fc.c.localGet(paramCtx)
		fc.emitLoadAtom(ci)
		fc.c.callRT(rtAtomToValue)
		fc.c.localTee(fc.tmpRes)
		fc.c.localSet(dst)
		fc.emitCheckException(fc.tmpRes, ci.depth, ci.catches)
	case qjsbc.OpPrivateSymbol:
		fc.mod.useRT(rtPrivateSymbol)
		fc.c.localGet(paramCtx)
		fc.emitLoadAtom(ci)
		fc.c.callRT(rtPrivateSymbol)
		fc.c.localTee(fc.tmpRes)
		fc.c.localSet(dst)
		fc.emitCheckException(fc.tmpRes, ci.depth, ci.catches)
	case qjsbc.OpPushThis:
		fc.emitPushThis(ci, dst)
	case qjsbc.OpObject:
		fc.emitUpdateCurPC()
		fc.mod.useRT(rtNewObject)
		fc.c.localGet(paramCtx)
		fc.c.callRT(rtNewObject)
		fc.c.localTee(fc.tmpRes)
		fc.c.localSet(dst)
		fc.emitCheckException(fc.tmpRes, ci.depth, ci.catches)
	case qjsbc.OpSpecialObject:
		fc.emitSpecialObject(ci, dst)
	case qjsbc.OpRest:
		fc.emitUpdateCurPC()
		fc.mod.useRT(rtRest)
		fc.c.localGet(paramCtx)
		fc.c.i32Const(in.A)
		fc.c.localGet(paramArgc)
		fc.c.localGet(paramArgv)
		fc.c.callRT(rtRest)
		fc.c.localTee(fc.tmpRes)
		fc.c.localSet(dst)
		fc.emitCheckException(fc.tmpRes, ci.depth, ci.catches)
	case qjsbc.OpFclosure:
		fc.emitUpdateCurPC()
		fc.mod.useRT(rtFclosure)
		fc.c.localGet(paramCtx)
		fc.c.i32Const(in.A)
		fc.c.callRT(rtFclosure)
		fc.c.localTee(fc.tmpRes)
		fc.c.localSet(dst)
		fc.emitCheckException(fc.tmpRes, ci.depth, ci.catches)
	}
}

func (fc *funcCompiler) emitPushConst(idx int32, dst uint32) {
	c := fc.fn.CPool[idx]

	switch c.Kind {
	case qjsbc.ConstUndefined:
		fc.c.u64Const(JSUndefined)
		fc.c.localSet(dst)
	case qjsbc.ConstNull:
		fc.c.u64Const(JSNull)
		fc.c.localSet(dst)
	case qjsbc.ConstBool:
		if c.Bool {
			fc.c.u64Const(JSTrue)
		} else {
			fc.c.u64Const(JSFalse)
		}

		fc.c.localSet(dst)
	case qjsbc.ConstInt32:
		fc.c.u64Const(BoxInt32(c.Int))
		fc.c.localSet(dst)
	case qjsbc.ConstFloat64:
		fc.c.u64Const(BoxFloat64(c.Num))
		fc.c.localSet(dst)
	default:
		fc.mod.needMemory = true
		fc.c.localGet(fc.fnCPool)
		fc.c.mem(opI64Load, 3, uint32(idx)*8)
		fc.c.localSet(dst)
		fc.emitDupIfRC(dst)
	}
}

func (fc *funcCompiler) emitPushThis(ci *cfgInst, dst uint32) {
	if fc.fn.Strict {
		fc.c.localGet(paramThisVal)
		fc.c.localSet(dst)
		fc.emitDupIfRC(dst)

		return
	}

	// Non-strict fast path: if thisVal is already JS_TAG_OBJECT (upper 32 bits == -1),
	// just dup it; otherwise call qjs_rt_push_this(ctx, thisVal).
	fc.mod.useRT(rtPushThis)
	fc.c.localGet(paramThisVal)
	fc.c.i64Const(32)
	fc.c.op(opI64ShrU)
	fc.c.op(opI32WrapI64)
	fc.c.i32Const(TagObject)
	fc.c.op(opI32Eq)
	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.c.localGet(paramThisVal)
	fc.c.localSet(dst)
	fc.emitDupIfRC(dst)
	fc.c.elseOp()
	fc.emitUpdateCurPC()
	fc.c.localGet(paramCtx)
	fc.c.localGet(paramThisVal)
	fc.c.callRT(rtPushThis)
	fc.c.localTee(fc.tmpRes)
	fc.c.localSet(dst)
	fc.emitCheckException(fc.tmpRes, ci.depth, ci.catches)
	fc.popFrame()
	fc.c.end()
}

func (fc *funcCompiler) emitSpecialObject(ci *cfgInst, dst uint32) {
	kind := ci.inst.A
	if kind == SpecialObjectThisFunc {
		fc.c.localGet(paramFuncObj)
		fc.c.localSet(dst)
		fc.emitDupIfRC(dst)

		return
	}

	fc.emitUpdateCurPC()
	fc.mod.useRT(rtSpecialObject)
	fc.c.localGet(paramCtx)
	fc.c.i32Const(kind)
	fc.c.localGet(paramArgc)
	fc.c.localGet(paramArgv)
	fc.c.callRT(rtSpecialObject)
	fc.c.localTee(fc.tmpRes)
	fc.c.localSet(dst)
	fc.emitCheckException(fc.tmpRes, ci.depth, ci.catches)
}

func (fc *funcCompiler) emitStackOp(ci *cfgInst) {
	d := ci.depth
	s := fc.stackSlot

	copyVal := func(src, dst uint32) {
		fc.c.localGet(src)
		fc.c.localSet(dst)
	}

	dupVal := func(src, dst uint32) {
		copyVal(src, dst)
		fc.emitDupIfRC(dst)
	}

	switch ci.inst.Op {
	case qjsbc.OpDrop:
		fc.emitFreeIfRC(s[d-1])
	case qjsbc.OpNip:
		fc.emitFreeIfRC(s[d-2])
		copyVal(s[d-1], s[d-2])
	case qjsbc.OpNip1:
		fc.emitFreeIfRC(s[d-3])
		copyVal(s[d-2], s[d-3])
		copyVal(s[d-1], s[d-2])
	case qjsbc.OpDup:
		dupVal(s[d-1], s[d])
	case qjsbc.OpDup1:
		copyVal(s[d-1], s[d])
		dupVal(s[d-2], s[d-1])
	case qjsbc.OpDup2:
		dupVal(s[d-2], s[d])
		dupVal(s[d-1], s[d+1])
	case qjsbc.OpDup3:
		dupVal(s[d-3], s[d])
		dupVal(s[d-2], s[d+1])
		dupVal(s[d-1], s[d+2])
	case qjsbc.OpInsert2:
		copyVal(s[d-1], s[d])
		copyVal(s[d-2], s[d-1])
		dupVal(s[d], s[d-2])
	case qjsbc.OpInsert3:
		copyVal(s[d-1], s[d])
		copyVal(s[d-2], s[d-1])
		copyVal(s[d-3], s[d-2])
		dupVal(s[d], s[d-3])
	case qjsbc.OpInsert4:
		copyVal(s[d-1], s[d])
		copyVal(s[d-2], s[d-1])
		copyVal(s[d-3], s[d-2])
		copyVal(s[d-4], s[d-3])
		dupVal(s[d], s[d-4])
	case qjsbc.OpSwap:
		copyVal(s[d-2], fc.tmpA)
		copyVal(s[d-1], s[d-2])
		copyVal(fc.tmpA, s[d-1])
	case qjsbc.OpSwap2:
		copyVal(s[d-4], fc.tmpA)
		copyVal(s[d-3], fc.tmpB)
		copyVal(s[d-2], s[d-4])
		copyVal(s[d-1], s[d-3])
		copyVal(fc.tmpA, s[d-2])
		copyVal(fc.tmpB, s[d-1])
	case qjsbc.OpPerm3:
		copyVal(s[d-2], fc.tmpA)
		copyVal(s[d-3], s[d-2])
		copyVal(fc.tmpA, s[d-3])
	case qjsbc.OpPerm4:
		copyVal(s[d-2], fc.tmpA)
		copyVal(s[d-3], s[d-2])
		copyVal(s[d-4], s[d-3])
		copyVal(fc.tmpA, s[d-4])
	case qjsbc.OpPerm5:
		copyVal(s[d-2], fc.tmpA)
		copyVal(s[d-3], s[d-2])
		copyVal(s[d-4], s[d-3])
		copyVal(s[d-5], s[d-4])
		copyVal(fc.tmpA, s[d-5])
	case qjsbc.OpRot3l:
		copyVal(s[d-3], fc.tmpA)
		copyVal(s[d-2], s[d-3])
		copyVal(s[d-1], s[d-2])
		copyVal(fc.tmpA, s[d-1])
	case qjsbc.OpRot3r:
		copyVal(s[d-1], fc.tmpA)
		copyVal(s[d-2], s[d-1])
		copyVal(s[d-3], s[d-2])
		copyVal(fc.tmpA, s[d-3])
	case qjsbc.OpRot4l:
		copyVal(s[d-4], fc.tmpA)
		copyVal(s[d-3], s[d-4])
		copyVal(s[d-2], s[d-3])
		copyVal(s[d-1], s[d-2])
		copyVal(fc.tmpA, s[d-1])
	case qjsbc.OpRot5l:
		copyVal(s[d-5], fc.tmpA)
		copyVal(s[d-4], s[d-5])
		copyVal(s[d-3], s[d-4])
		copyVal(s[d-2], s[d-3])
		copyVal(s[d-1], s[d-2])
		copyVal(fc.tmpA, s[d-1])
	}
}

func (fc *funcCompiler) emitLocalOp(ci *cfgInst) {
	in := ci.inst
	idx := int(in.A)
	d := ci.depth

	switch in.Op {
	case qjsbc.OpGetLoc:
		fc.emitLoadVarBorrowed(idx, fc.stackSlot[d])
		fc.emitDupIfRC(fc.stackSlot[d])
	case qjsbc.OpPutLoc:
		fc.emitStoreVar(idx, fc.stackSlot[d-1])
	case qjsbc.OpSetLoc:
		fc.c.localGet(fc.stackSlot[d-1])
		fc.c.localSet(fc.tmpA)
		fc.emitDupIfRC(fc.tmpA)
		fc.emitStoreVar(idx, fc.tmpA)
	case qjsbc.OpGetArg:
		fc.emitLoadArgBorrowed(idx, fc.stackSlot[d])
		fc.emitDupIfRC(fc.stackSlot[d])
	case qjsbc.OpPutArg:
		fc.emitStoreArg(idx, fc.stackSlot[d-1])
	case qjsbc.OpSetArg:
		fc.c.localGet(fc.stackSlot[d-1])
		fc.c.localSet(fc.tmpA)
		fc.emitDupIfRC(fc.tmpA)
		fc.emitStoreArg(idx, fc.tmpA)
	case qjsbc.OpSetLocUninitialized:
		fc.c.u64Const(JSUninitialized)
		fc.c.localSet(fc.tmpA)
		fc.emitStoreVar(idx, fc.tmpA)
	case qjsbc.OpGetLocCheck:
		fc.emitLoadVarBorrowed(idx, fc.tmpA)
		fc.emitCheckTDZ(fc.tmpA, true, int32(idx), ThrowUninitLocal, d, ci.catches)
		fc.c.localGet(fc.tmpA)
		fc.c.localSet(fc.stackSlot[d])
		fc.emitDupIfRC(fc.stackSlot[d])
	case qjsbc.OpPutLocCheck:
		fc.emitLoadVarBorrowed(idx, fc.tmpA)
		fc.emitCheckTDZ(fc.tmpA, true, int32(idx), ThrowUninitLocal, d, ci.catches)
		fc.emitStoreVar(idx, fc.stackSlot[d-1])
	case qjsbc.OpPutLocCheckInit:
		fc.emitLoadVarBorrowed(idx, fc.tmpA)
		fc.emitCheckTDZ(fc.tmpA, false, 0, ThrowThisInitOnce, d, ci.catches)
		fc.emitStoreVar(idx, fc.stackSlot[d-1])
	case qjsbc.OpGetVarRef:
		fc.emitLoadOuterVarRefPtr(idx)
		fc.c.localGet(fc.tmpPtr)
		fc.c.mem(opI64Load, 3, 0)
		fc.c.localSet(fc.stackSlot[d])
		fc.emitDupIfRC(fc.stackSlot[d])
	case qjsbc.OpPutVarRef:
		fc.emitStoreOuterVarRef(idx, fc.stackSlot[d-1])
	case qjsbc.OpSetVarRef:
		fc.c.localGet(fc.stackSlot[d-1])
		fc.c.localSet(fc.tmpA)
		fc.emitDupIfRC(fc.tmpA)
		fc.emitStoreOuterVarRef(idx, fc.tmpA)
	case qjsbc.OpGetVarRefCheck:
		fc.emitLoadOuterVarRefPtr(idx)
		fc.c.localGet(fc.tmpPtr)
		fc.c.mem(opI64Load, 3, 0)
		fc.c.localSet(fc.tmpA)
		fc.emitCheckTDZ(fc.tmpA, true, int32(idx), ThrowUninitVarRef, d, ci.catches)
		fc.c.localGet(fc.tmpA)
		fc.c.localSet(fc.stackSlot[d])
		fc.emitDupIfRC(fc.stackSlot[d])
	case qjsbc.OpPutVarRefCheck:
		fc.emitLoadOuterVarRefPtr(idx)
		fc.c.localGet(fc.tmpPtr)
		fc.c.mem(opI64Load, 3, 0)
		fc.c.localSet(fc.tmpA)
		fc.emitCheckTDZ(fc.tmpA, true, int32(idx), ThrowUninitVarRef, d, ci.catches)
		fc.emitStoreOuterVarRef(idx, fc.stackSlot[d-1])
	case qjsbc.OpPutVarRefCheckInit:
		fc.emitLoadOuterVarRefPtr(idx)
		fc.c.localGet(fc.tmpPtr)
		fc.c.mem(opI64Load, 3, 0)
		fc.c.localSet(fc.tmpA)
		fc.emitCheckTDZ(fc.tmpA, false, int32(idx), ThrowUninitVarRef, d, ci.catches)
		fc.emitStoreOuterVarRef(idx, fc.stackSlot[d-1])
	case qjsbc.OpCloseLoc:
		if vrIdx, ok := fc.locVarRef[idx]; ok {
			fc.mod.useRT(rtCloseLoc)
			fc.c.localGet(paramCtx)
			fc.c.i32Const(int32(vrIdx))
			fc.c.callRT(rtCloseLoc)
			fc.c.localTee(fc.capVR[vrIdx])
			fc.c.op(opI32Eqz)
			fc.c.ifOpen(tVoid)
			fc.pushFrame(ctrlIf, -1)
			fc.emitOnException(d, ci.catches)
			fc.popFrame()
			fc.c.end()
		}
	case qjsbc.OpIncLoc:
		fc.emitIncDecLoc(ci, idx, true)
	case qjsbc.OpDecLoc:
		fc.emitIncDecLoc(ci, idx, false)
	case qjsbc.OpAddLoc:
		fc.emitAddLoc(ci, idx)
	}
}

func (fc *funcCompiler) emitStoreOuterVarRef(idx int, newValLocal uint32) {
	fc.emitLoadOuterVarRefPtr(idx)
	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI64Load, 3, 0)
	fc.c.localSet(fc.tmpOld)

	fc.c.localGet(fc.tmpPtr)
	fc.c.localGet(newValLocal)
	fc.c.mem(opI64Store, 3, 0)

	fc.emitFreeIfRC(fc.tmpOld)
}

func (fc *funcCompiler) emitCheckTDZ(
	valLocal uint32,
	throwIfUninit bool,
	atomOrIdx, errCode int32,
	unwindDepth int,
	catches []catchFrame,
) {
	fc.mod.useRT(rtThrowError)
	fc.c.localGet(valLocal)
	fc.c.u64Const(JSUninitialized)

	if throwIfUninit {
		fc.c.op(opI64Eq)
	} else {
		fc.c.op(opI64Ne)
	}

	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.emitUpdateCurPC()
	fc.c.localGet(paramCtx)
	fc.c.i32Const(atomOrIdx)
	fc.c.i32Const(errCode)
	fc.c.callRT(rtThrowError)
	fc.c.op(opDrop)
	fc.emitOnException(unwindDepth, catches)
	fc.popFrame()
	fc.c.end()
}

func (fc *funcCompiler) emitPropOrGlobalOp(ci *cfgInst) {
	in := ci.inst
	d := ci.depth
	s := fc.stackSlot

	switch in.Op {
	case qjsbc.OpGetField:
		fc.emitGetField(ci, false, 0)
	case qjsbc.OpGetField2:
		fc.emitGetField(ci, true, 0)
	case qjsbc.OpGetLength:
		fc.emitGetField(ci, false, AtomLength)
	case qjsbc.OpPutField:
		fc.emitPutField(ci)
	case qjsbc.OpGetArrayEl:
		fc.emitGetArrayEl(ci, false)
	case qjsbc.OpGetArrayEl2:
		fc.emitGetArrayEl(ci, true)
	case qjsbc.OpPutArrayEl:
		fc.emitPutArrayEl(ci)
	case qjsbc.OpGetVar, qjsbc.OpGetVarUndef:
		fc.emitUpdateCurPC()
		fc.mod.useRT(rtGetVar)
		fc.c.localGet(paramCtx)
		fc.emitLoadAtom(ci)

		if in.Op == qjsbc.OpGetVarUndef {
			fc.c.i32Const(1)
		} else {
			fc.c.i32Const(0)
		}

		fc.c.callRT(rtGetVar)
		fc.c.localTee(fc.tmpRes)
		fc.c.localSet(s[d])
		fc.emitCheckException(fc.tmpRes, d, ci.catches)
	case qjsbc.OpPutVar, qjsbc.OpPutVarInit:
		fc.emitUpdateCurPC()
		fc.mod.useRT(rtPutVar)
		fc.c.localGet(paramCtx)
		fc.emitLoadAtom(ci)
		fc.c.localGet(s[d-1])

		if in.Op == qjsbc.OpPutVarInit {
			fc.c.i32Const(1)
		} else {
			fc.c.i32Const(0)
		}

		fc.c.callRT(rtPutVar)
		fc.emitCheckStatus(d-1, ci.catches)
	case qjsbc.OpDefineVar, qjsbc.OpCheckDefineVar:
		fc.emitUpdateCurPC()
		fc.mod.useRT(rtDefineVar)
		fc.c.localGet(paramCtx)
		fc.emitLoadAtom(ci)
		fc.c.i32Const(in.B)

		if in.Op == qjsbc.OpCheckDefineVar {
			fc.c.i32Const(1)
		} else {
			fc.c.i32Const(0)
		}

		fc.c.callRT(rtDefineVar)
		fc.emitCheckStatus(d, ci.catches)
	case qjsbc.OpDefineFunc:
		fc.emitUpdateCurPC()
		fc.mod.useRT(rtDefineFunc)
		fc.c.localGet(paramCtx)
		fc.emitLoadAtom(ci)
		fc.c.localGet(s[d-1])
		fc.c.i32Const(in.B)
		fc.c.callRT(rtDefineFunc)
		fc.emitCheckStatus(d-1, ci.catches)
	case qjsbc.OpDelete:
		fc.emitUpdateCurPC()
		fc.mod.useRT(rtDelete)
		fc.c.localGet(paramCtx)
		fc.c.localGet(s[d-2])
		fc.c.localGet(s[d-1])
		fc.c.callRT(rtDelete)
		fc.c.localTee(fc.tmpRes)
		fc.c.localSet(s[d-2])
		fc.emitCheckException(fc.tmpRes, d-2, ci.catches)
	case qjsbc.OpDeleteVar:
		fc.emitUpdateCurPC()
		fc.mod.useRT(rtDeleteVar)
		fc.c.localGet(paramCtx)
		fc.emitLoadAtom(ci)
		fc.c.callRT(rtDeleteVar)
		fc.c.localTee(fc.tmpRes)
		fc.c.localSet(s[d])
		fc.emitCheckException(fc.tmpRes, d, ci.catches)
	case qjsbc.OpGetRefValue:
		fc.emitUpdateCurPC()
		fc.mod.useRT(rtGetRefValue)
		fc.c.localGet(paramCtx)
		fc.c.localGet(s[d-2])
		fc.c.localGet(s[d-1])
		fc.c.callRT(rtGetRefValue)
		fc.c.localTee(fc.tmpRes)
		fc.c.localSet(s[d])
		fc.emitCheckException(fc.tmpRes, d, ci.catches)
	case qjsbc.OpPutRefValue:
		fc.emitUpdateCurPC()
		fc.mod.useRT(rtPutRefValue)
		fc.c.localGet(paramCtx)
		fc.c.localGet(s[d-3])
		fc.c.localGet(s[d-2])
		fc.c.localGet(s[d-1])
		fc.c.callRT(rtPutRefValue)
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
		fc.mod.useRT(rtMakeVarRef)
		fc.c.localGet(paramCtx)
		fc.emitLoadAtom(ci)
		fc.c.localGet(fc.tmpPtr)
		fc.c.callRT(rtMakeVarRef)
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

		fc.mod.useRT(rtMakeLocalRef)
		fc.c.localGet(paramCtx)
		fc.c.i32Const(kind)
		fc.emitLoadAtom(ci)
		fc.c.i32Const(in.B)
		fc.c.localGet(fc.tmpPtr)
		fc.c.callRT(rtMakeLocalRef)
	}

	fc.c.localSet(fc.tmpRes)
	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI64Load, 3, 0)
	fc.c.localSet(fc.tmpB)
	fc.emitRestoreTempSP()

	fc.emitCheckException(fc.tmpRes, d, ci.catches)
	fc.c.localGet(fc.tmpRes)
	fc.c.localSet(s[d])
	fc.c.localGet(fc.tmpB)
	fc.c.localSet(s[d+1])
}

func (fc *funcCompiler) emitObjPropOp(ci *cfgInst) {
	in := ci.inst
	d := ci.depth
	s := fc.stackSlot

	switch in.Op {
	case qjsbc.OpDefineField:
		fc.emitUpdateCurPC()
		fc.mod.useRT(rtDefineField)
		fc.c.localGet(paramCtx)
		fc.c.localGet(s[d-2])
		fc.emitLoadAtom(ci)
		fc.c.localGet(s[d-1])
		fc.c.callRT(rtDefineField)
		fc.emitCheckStatus(d-1, ci.catches)
	case qjsbc.OpDefineArrayEl:
		fc.emitUpdateCurPC()
		fc.mod.useRT(rtDefineArrayEl)
		fc.c.localGet(paramCtx)
		fc.c.localGet(s[d-3])
		fc.c.localGet(s[d-2])
		fc.c.localGet(s[d-1])
		fc.c.callRT(rtDefineArrayEl)
		fc.emitCheckStatus(d-1, ci.catches)
	case qjsbc.OpAppend:
		fc.emitUpdateCurPC()
		fc.emitAllocTempSP(3)
		fc.c.localGet(fc.tmpPtr)
		fc.c.localGet(s[d-3])
		fc.c.mem(opI64Store, 3, 0)
		fc.c.localGet(fc.tmpPtr)
		fc.c.localGet(s[d-2])
		fc.c.mem(opI64Store, 3, 8)
		fc.c.localGet(fc.tmpPtr)
		fc.c.localGet(s[d-1])
		fc.c.mem(opI64Store, 3, 16)
		fc.mod.useRT(rtAppend)
		fc.c.localGet(paramCtx)
		fc.c.localGet(fc.tmpPtr)
		fc.c.callRT(rtAppend)
		fc.c.localSet(fc.tmpI0)
		fc.c.localGet(fc.tmpPtr)
		fc.c.mem(opI64Load, 3, 8)
		fc.c.localSet(s[d-2])
		fc.emitRestoreTempSP()
		fc.c.localGet(fc.tmpI0)
		fc.emitCheckStatus(d-1, ci.catches)
	case qjsbc.OpCopyDataProperties:
		mask := in.A

		fc.emitUpdateCurPC()
		fc.mod.useRT(rtCopyDataProperties)
		fc.c.localGet(paramCtx)
		fc.c.localGet(s[d-1-int(mask&3)])
		fc.c.localGet(s[d-1-int((mask>>2)&7)])
		fc.c.localGet(s[d-1-int((mask>>5)&7)])
		fc.c.callRT(rtCopyDataProperties)
		fc.emitCheckStatus(d, ci.catches)
	case qjsbc.OpSetName:
		fc.emitUpdateCurPC()
		fc.mod.useRT(rtSetName)
		fc.c.localGet(paramCtx)
		fc.c.localGet(s[d-1])
		fc.emitLoadAtom(ci)
		fc.c.callRT(rtSetName)
		fc.emitCheckStatus(d, ci.catches)
	case qjsbc.OpSetNameComputed:
		fc.emitUpdateCurPC()
		fc.mod.useRT(rtSetNameComputed)
		fc.c.localGet(paramCtx)
		fc.c.localGet(s[d-1])
		fc.c.localGet(s[d-2])
		fc.c.callRT(rtSetNameComputed)
		fc.emitCheckStatus(d, ci.catches)
	case qjsbc.OpSetProto:
		fc.emitUpdateCurPC()
		fc.mod.useRT(rtSetProto)
		fc.c.localGet(paramCtx)
		fc.c.localGet(s[d-2])
		fc.c.localGet(s[d-1])
		fc.c.callRT(rtSetProto)
		fc.emitCheckStatus(d-1, ci.catches)
	case qjsbc.OpSetHomeObject:
		fc.mod.useRT(rtSetHomeObject)
		fc.c.localGet(paramCtx)
		fc.c.localGet(s[d-2])
		fc.c.localGet(s[d-1])
		fc.c.callRT(rtSetHomeObject)
	case qjsbc.OpDefineMethod:
		fc.emitUpdateCurPC()
		fc.mod.useRT(rtDefineMethod)
		fc.c.localGet(paramCtx)
		fc.c.localGet(s[d-2])
		fc.emitLoadAtom(ci)
		fc.c.localGet(s[d-1])
		fc.c.i32Const(in.B)
		fc.c.callRT(rtDefineMethod)
		fc.emitCheckStatus(d-1, ci.catches)
	case qjsbc.OpDefineMethodComputed:
		fc.emitUpdateCurPC()
		fc.mod.useRT(rtDefineMethodComputed)
		fc.c.localGet(paramCtx)
		fc.c.localGet(s[d-3])
		fc.c.localGet(s[d-2])
		fc.c.localGet(s[d-1])
		fc.c.i32Const(in.A)
		fc.c.callRT(rtDefineMethodComputed)
		fc.emitCheckStatus(d-2, ci.catches)
	}
}

func (fc *funcCompiler) emitClassPrivateOp(ci *cfgInst) {
	in := ci.inst
	d := ci.depth
	s := fc.stackSlot

	switch in.Op {
	case qjsbc.OpDefineClass, qjsbc.OpDefineClassComputed:
		fc.emitDefineClass(ci)
	case qjsbc.OpGetSuper:
		fc.emitUpdateCurPC()
		fc.mod.useRT(rtGetSuper)
		fc.c.localGet(paramCtx)
		fc.c.localGet(s[d-1])
		fc.c.callRT(rtGetSuper)
		fc.c.localTee(fc.tmpRes)
		fc.c.localSet(s[d-1])
		fc.emitCheckException(fc.tmpRes, d-1, ci.catches)
	case qjsbc.OpGetSuperValue:
		fc.emitUpdateCurPC()
		fc.mod.useRT(rtGetSuperValue)
		fc.c.localGet(paramCtx)
		fc.c.localGet(s[d-3])
		fc.c.localGet(s[d-2])
		fc.c.localGet(s[d-1])
		fc.c.callRT(rtGetSuperValue)
		fc.c.localTee(fc.tmpRes)
		fc.c.localSet(s[d-3])
		fc.emitCheckException(fc.tmpRes, d-3, ci.catches)
	case qjsbc.OpPutSuperValue:
		fc.emitUpdateCurPC()
		fc.mod.useRT(rtPutSuperValue)
		fc.c.localGet(paramCtx)
		fc.c.localGet(s[d-4])
		fc.c.localGet(s[d-3])
		fc.c.localGet(s[d-2])
		fc.c.localGet(s[d-1])
		fc.c.callRT(rtPutSuperValue)
		fc.emitCheckStatus(d-4, ci.catches)
	case qjsbc.OpGetPrivateField:
		fc.emitUpdateCurPC()
		fc.mod.useRT(rtGetPrivateField)
		fc.c.localGet(paramCtx)
		fc.c.localGet(s[d-2])
		fc.c.localGet(s[d-1])
		fc.c.callRT(rtGetPrivateField)
		fc.c.localTee(fc.tmpRes)
		fc.c.localSet(s[d-2])
		fc.emitCheckException(fc.tmpRes, d-2, ci.catches)
	case qjsbc.OpPutPrivateField:
		fc.emitUpdateCurPC()
		fc.mod.useRT(rtPutPrivateField)
		fc.c.localGet(paramCtx)
		fc.c.localGet(s[d-3])
		fc.c.localGet(s[d-2])
		fc.c.localGet(s[d-1])
		fc.c.callRT(rtPutPrivateField)
		fc.emitCheckStatus(d-3, ci.catches)
	case qjsbc.OpDefinePrivateField:
		fc.emitUpdateCurPC()
		fc.mod.useRT(rtDefinePrivateField)
		fc.c.localGet(paramCtx)
		fc.c.localGet(s[d-3])
		fc.c.localGet(s[d-2])
		fc.c.localGet(s[d-1])
		fc.c.callRT(rtDefinePrivateField)
		fc.emitCheckStatus(d-2, ci.catches)
	case qjsbc.OpCheckCtorReturn:
		fc.emitCheckCtorReturn(ci)
	case qjsbc.OpCheckCtor:
		fc.mod.useRT(rtGetNewTarget)
		fc.mod.useRT(rtThrowError)
		fc.c.localGet(paramCtx)
		fc.c.callRT(rtGetNewTarget)
		fc.c.localTee(fc.tmpA)
		fc.c.u64Const(JSUndefined)
		fc.c.op(opI64Eq)
		fc.c.ifOpen(tVoid)
		fc.pushFrame(ctrlIf, -1)
		fc.emitUpdateCurPC()
		fc.c.localGet(paramCtx)
		fc.c.i32Const(0)
		fc.c.i32Const(ThrowClassCtorNoNew)
		fc.c.callRT(rtThrowError)
		fc.c.op(opDrop)
		fc.emitOnException(d, ci.catches)
		fc.popFrame()
		fc.c.end()
		fc.emitFreeIfRC(fc.tmpA)
	case qjsbc.OpInitCtor:
		fc.emitUpdateCurPC()
		fc.mod.useRT(rtInitCtor)
		fc.c.localGet(paramCtx)
		fc.c.localGet(paramFuncObj)
		fc.c.localGet(paramArgc)
		fc.c.localGet(paramArgv)
		fc.c.callRT(rtInitCtor)
		fc.c.localTee(fc.tmpRes)
		fc.c.localSet(s[d])
		fc.emitCheckException(fc.tmpRes, d, ci.catches)
	case qjsbc.OpCheckBrand:
		fc.emitUpdateCurPC()
		fc.mod.useRT(rtCheckBrand)
		fc.c.localGet(paramCtx)
		fc.c.localGet(s[d-2])
		fc.c.localGet(s[d-1])
		fc.c.callRT(rtCheckBrand)
		fc.emitCheckStatus(d, ci.catches)
	case qjsbc.OpAddBrand:
		fc.emitUpdateCurPC()
		fc.mod.useRT(rtAddBrand)
		fc.c.localGet(paramCtx)
		fc.c.localGet(s[d-2])
		fc.c.localGet(s[d-1])
		fc.c.callRT(rtAddBrand)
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
		fc.c.localGet(fc.tmpPtr)
		fc.c.localGet(s[d-nSlots+i])
		fc.c.mem(opI64Store, 3, uint32(i)*8)
	}

	fc.mod.useRT(rtDefineClass)
	fc.c.localGet(paramCtx)
	fc.c.localGet(fc.tmpPtr)
	fc.emitLoadAtom(ci)
	fc.c.i32Const(in.B)

	if computed {
		fc.c.i32Const(1)
	} else {
		fc.c.i32Const(0)
	}

	fc.c.callRT(rtDefineClass)
	fc.c.localSet(fc.tmpI0)

	// Load resulting (ctor, proto) from the last 2 slots of tmpPtr.
	base := uint32(nSlots - 2)

	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI64Load, 3, base*8)
	fc.c.localSet(fc.tmpA)
	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI64Load, 3, (base+1)*8)
	fc.c.localSet(fc.tmpB)
	fc.emitRestoreTempSP()

	unwindDepth := d - 2

	fc.c.localGet(fc.tmpI0)
	fc.emitCheckStatus(unwindDepth, ci.catches)

	fc.c.localGet(fc.tmpA)
	fc.c.localSet(s[d-2])
	fc.c.localGet(fc.tmpB)
	fc.c.localSet(s[d-1])
}

func (fc *funcCompiler) emitCheckCtorReturn(ci *cfgInst) {
	d := ci.depth
	s := fc.stackSlot
	top := s[d-1]

	// If top is JS_TAG_OBJECT -> push JS_FALSE.
	// Else if top is JS_UNDEFINED -> push JS_TRUE.
	// Else -> throw TypeError.
	fc.c.localGet(top)
	fc.c.i64Const(32)
	fc.c.op(opI64ShrU)
	fc.c.op(opI32WrapI64)
	fc.c.i32Const(TagObject)
	fc.c.op(opI32Eq)
	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.c.u64Const(JSFalse)
	fc.c.localSet(s[d])
	fc.c.elseOp()
	fc.c.localGet(top)
	fc.c.u64Const(JSUndefined)
	fc.c.op(opI64Eq)
	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.c.u64Const(JSTrue)
	fc.c.localSet(s[d])
	fc.c.elseOp()
	fc.emitUpdateCurPC()
	fc.mod.useRT(rtThrowError)
	fc.c.localGet(paramCtx)
	fc.c.i32Const(0)
	fc.c.i32Const(ThrowDerivedCtorReturn)
	fc.c.callRT(rtThrowError)
	fc.c.op(opDrop)
	fc.emitOnException(d, ci.catches)
	fc.popFrame()
	fc.c.end()
	fc.popFrame()
	fc.c.end()
}

func (fc *funcCompiler) emitCallOp(ci *cfgInst) {
	in := ci.inst
	d := ci.depth
	s := fc.stackSlot

	switch in.Op {
	case qjsbc.OpCall, qjsbc.OpTailCall:
		argc := int(in.A)
		base := d - argc - 1
		fc.emitCallHelper(s[base], 0, false, argc, s[base+1:d], base, ci.catches)

		if in.Op == qjsbc.OpTailCall {
			fc.c.localGet(fc.tmpRes)
			fc.c.localSet(fc.retVal)
			fc.c.i32Const(int32(base))
			fc.c.localSet(fc.errDepth)
			fc.c.br(fc.frameDepth(ctrlReturn, -1))

			return
		}

		fc.c.localGet(fc.tmpRes)
		fc.c.localSet(s[base])
	case qjsbc.OpCallMethod, qjsbc.OpTailCallMethod:
		argc := int(in.A)
		base := d - argc - 2
		fc.emitCallHelper(s[base+1], s[base], true, argc, s[base+2:d], base, ci.catches)

		if in.Op == qjsbc.OpTailCallMethod {
			fc.c.localGet(fc.tmpRes)
			fc.c.localSet(fc.retVal)
			fc.c.i32Const(int32(base))
			fc.c.localSet(fc.errDepth)
			fc.c.br(fc.frameDepth(ctrlReturn, -1))

			return
		}

		fc.c.localGet(fc.tmpRes)
		fc.c.localSet(s[base])
	case qjsbc.OpCallConstructor:
		argc := int(in.A)
		base := d - argc - 2
		fc.emitCallCtor(s[base], s[base+1], argc, s[base+2:d], base, ci.catches)
		fc.c.localGet(fc.tmpRes)
		fc.c.localSet(s[base])
	case qjsbc.OpArrayFrom:
		argc := int(in.A)
		base := d - argc

		fc.emitUpdateCurPC()

		if argc == 0 {
			fc.mod.useRT(rtNewArray)
			fc.c.localGet(paramCtx)
			fc.c.callRT(rtNewArray)
			fc.c.localSet(fc.tmpRes)
		} else {
			fc.emitAllocTempSP(argc)

			for i := range argc {
				fc.c.localGet(fc.tmpPtr)
				fc.c.localGet(s[base+i])
				fc.c.mem(opI64Store, 3, uint32(i)*8)
			}

			fc.mod.useRT(rtArrayFrom)
			fc.c.localGet(paramCtx)
			fc.c.i32Const(int32(argc))
			fc.c.localGet(fc.tmpPtr)
			fc.c.callRT(rtArrayFrom)
			fc.c.localSet(fc.tmpRes)
			fc.emitRestoreTempSP()
		}

		fc.emitCheckException(fc.tmpRes, base, ci.catches)
		fc.c.localGet(fc.tmpRes)
		fc.c.localSet(s[base])
	case qjsbc.OpApply:
		base := d - 3

		fc.emitUpdateCurPC()
		fc.mod.useRT(rtApply)
		fc.c.localGet(paramCtx)
		fc.c.localGet(s[base])
		fc.c.localGet(s[base+1])
		fc.c.localGet(s[base+2])
		fc.c.i32Const(in.A)
		fc.c.callRT(rtApply)
		fc.c.localTee(fc.tmpRes)
		fc.c.localSet(s[base])
		fc.emitCheckException(fc.tmpRes, base, ci.catches)
	}
}

func (fc *funcCompiler) emitCallHelper(
	funcSlot, thisSlot uint32,
	hasThis bool,
	argc int,
	argSlots []uint32,
	unwindDepth int,
	catches []catchFrame,
) {
	pushThis := func() {
		if hasThis {
			fc.c.localGet(thisSlot)
		} else {
			fc.c.u64Const(JSUndefined)
		}
	}

	fc.emitUpdateCurPC()

	switch argc {
	case 0:
		fc.mod.useRT(rtCall0)
		fc.c.localGet(paramCtx)
		fc.c.localGet(funcSlot)
		pushThis()
		fc.c.callRT(rtCall0)
		fc.c.localSet(fc.tmpRes)
	case 1:
		fc.mod.useRT(rtCall1)
		fc.c.localGet(paramCtx)
		fc.c.localGet(funcSlot)
		pushThis()
		fc.c.localGet(argSlots[0])
		fc.c.callRT(rtCall1)
		fc.c.localSet(fc.tmpRes)
	case 2:
		fc.mod.useRT(rtCall2)
		fc.c.localGet(paramCtx)
		fc.c.localGet(funcSlot)
		pushThis()
		fc.c.localGet(argSlots[0])
		fc.c.localGet(argSlots[1])
		fc.c.callRT(rtCall2)
		fc.c.localSet(fc.tmpRes)
	case 3:
		fc.mod.useRT(rtCall3)
		fc.c.localGet(paramCtx)
		fc.c.localGet(funcSlot)
		pushThis()
		fc.c.localGet(argSlots[0])
		fc.c.localGet(argSlots[1])
		fc.c.localGet(argSlots[2])
		fc.c.callRT(rtCall3)
		fc.c.localSet(fc.tmpRes)
	default:
		fc.emitAllocTempSP(argc)

		for i := range argc {
			fc.c.localGet(fc.tmpPtr)
			fc.c.localGet(argSlots[i])
			fc.c.mem(opI64Store, 3, uint32(i)*8)
		}

		fc.mod.useRT(rtCall)
		fc.c.localGet(paramCtx)
		fc.c.localGet(funcSlot)
		pushThis()
		fc.c.i32Const(int32(argc))
		fc.c.localGet(fc.tmpPtr)
		fc.c.callRT(rtCall)
		fc.c.localSet(fc.tmpRes)
		fc.emitRestoreTempSP()
	}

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
		fc.mod.useRT(rtCallCtor)
		fc.c.localGet(paramCtx)
		fc.c.localGet(funcSlot)
		fc.c.localGet(newTargetSlot)
		fc.c.i32Const(0)
		fc.c.i32Const(0)
		fc.c.callRT(rtCallCtor)
		fc.c.localSet(fc.tmpRes)
	} else {
		fc.emitAllocTempSP(argc)

		for i := range argc {
			fc.c.localGet(fc.tmpPtr)
			fc.c.localGet(argSlots[i])
			fc.c.mem(opI64Store, 3, uint32(i)*8)
		}

		fc.mod.useRT(rtCallCtor)
		fc.c.localGet(paramCtx)
		fc.c.localGet(funcSlot)
		fc.c.localGet(newTargetSlot)
		fc.c.i32Const(int32(argc))
		fc.c.localGet(fc.tmpPtr)
		fc.c.callRT(rtCallCtor)
		fc.c.localSet(fc.tmpRes)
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
		fc.c.localGet(s[d-1])
		fc.c.localSet(fc.retVal)
		fc.c.i32Const(int32(d - 1))
		fc.c.localSet(fc.errDepth)
		fc.c.br(fc.frameDepth(ctrlReturn, -1))
	case qjsbc.OpReturnUndef:
		fc.c.u64Const(JSUndefined)
		fc.c.localSet(fc.retVal)
		fc.c.i32Const(int32(d))
		fc.c.localSet(fc.errDepth)
		fc.c.br(fc.frameDepth(ctrlReturn, -1))
	case qjsbc.OpThrow:
		fc.emitUpdateCurPC()
		fc.mod.useRT(rtThrow)
		fc.c.localGet(paramCtx)
		fc.c.localGet(s[d-1])
		fc.c.callRT(rtThrow)
		fc.c.op(opDrop)
		fc.emitOnException(d-1, ci.catches)
	case qjsbc.OpThrowError:
		fc.emitUpdateCurPC()
		fc.mod.useRT(rtThrowError)
		fc.c.localGet(paramCtx)
		fc.emitLoadAtom(ci)
		fc.c.i32Const(in.B)
		fc.c.callRT(rtThrowError)
		fc.c.op(opDrop)
		fc.emitOnException(d, ci.catches)
	case qjsbc.OpCatch:
		// Non-RC catch marker keeps stack slot valid and non-refcounted.
		fc.c.u64Const(uint64(uint32(TagCatchOffset)) << 32)
		fc.c.localSet(s[d])
	case qjsbc.OpNipCatch:
		// Move top ret_val aside, free intermediate slots down to nipSlot+1,
		// overwrite catch marker at nipSlot with ret_val.
		fc.c.localGet(s[d-1])
		fc.c.localSet(fc.tmpA)

		for k := d - 2; k > ci.nipSlot; k-- {
			fc.emitFreeIfRC(s[k])
		}

		fc.c.localGet(fc.tmpA)
		fc.c.localSet(s[ci.nipSlot])
	}
}

func (fc *funcCompiler) emitIterOp(ci *cfgInst) {
	in := ci.inst
	d := ci.depth
	s := fc.stackSlot

	switch in.Op {
	case qjsbc.OpForInStart:
		fc.emitUpdateCurPC()
		fc.mod.useRT(rtForInStart)
		fc.c.localGet(paramCtx)
		fc.c.localGet(s[d-1])
		fc.c.callRT(rtForInStart)
		fc.c.localTee(fc.tmpRes)
		fc.c.localSet(s[d-1])
		fc.emitCheckException(fc.tmpRes, d-1, ci.catches)
	case qjsbc.OpForInNext:
		fc.emitUpdateCurPC()
		fc.emitAllocTempSP(1)
		fc.mod.useRT(rtForInNext)
		fc.c.localGet(paramCtx)
		fc.c.localGet(s[d-1])
		fc.c.localGet(fc.tmpPtr)
		fc.c.callRT(rtForInNext)
		fc.c.localSet(fc.tmpRes)
		fc.c.localGet(fc.tmpPtr)
		fc.c.mem(opI64Load, 3, 0)
		fc.c.localSet(fc.tmpB)
		fc.emitRestoreTempSP()
		fc.emitCheckException(fc.tmpRes, d, ci.catches)
		fc.c.localGet(fc.tmpRes)
		fc.c.localSet(s[d])
		fc.c.localGet(fc.tmpB)
		fc.c.localSet(s[d+1])
	case qjsbc.OpForOfStart:
		fc.emitUpdateCurPC()
		fc.emitAllocTempSP(1)
		fc.mod.useRT(rtForOfStart)
		fc.c.localGet(paramCtx)
		fc.c.localGet(s[d-1])
		fc.c.localGet(fc.tmpPtr)
		fc.c.callRT(rtForOfStart)
		fc.c.localSet(fc.tmpRes)
		fc.c.localGet(fc.tmpPtr)
		fc.c.mem(opI64Load, 3, 0)
		fc.c.localSet(fc.tmpB)
		fc.emitRestoreTempSP()
		fc.emitCheckException(fc.tmpRes, d-1, ci.catches)
		fc.c.localGet(fc.tmpRes)
		fc.c.localSet(s[d-1])
		fc.c.localGet(fc.tmpB)
		fc.c.localSet(s[d])
		fc.c.u64Const(uint64(uint32(TagCatchOffset)) << 32)
		fc.c.localSet(s[d+1])
	case qjsbc.OpForOfNext:
		fc.emitForOfNext(ci)
	case qjsbc.OpIteratorGetValueDone:
		fc.emitUpdateCurPC()
		fc.emitAllocTempSP(1)
		fc.mod.useRT(rtIteratorGetValueDone)
		fc.c.localGet(paramCtx)
		fc.c.localGet(s[d-1])
		fc.c.localGet(fc.tmpPtr)
		fc.c.callRT(rtIteratorGetValueDone)
		fc.c.localSet(fc.tmpRes)
		fc.c.localGet(fc.tmpPtr)
		fc.c.mem(opI64Load, 3, 0)
		fc.c.localSet(fc.tmpB)
		fc.emitRestoreTempSP()
		fc.emitCheckException(fc.tmpRes, d-1, ci.catches)
		fc.c.localGet(fc.tmpRes)
		fc.c.localSet(s[d-1])
		fc.c.localGet(fc.tmpB)
		fc.c.localSet(s[d])
	case qjsbc.OpIteratorClose:
		// Stack: iter (d-3), next (d-2), catch_offset (d-1).
		// Note: catch_offset is popped first so closing errors escape to outer catch!
		fc.emitUpdateCurPC()
		fc.emitFreeIfRC(s[d-2])
		fc.mod.useRT(rtIteratorClose)
		fc.c.localGet(paramCtx)
		fc.c.localGet(s[d-3])
		fc.c.i32Const(0)
		fc.c.callRT(rtIteratorClose)
		// Outer catch stack is ci.catches without the closed iterator marker.
		outerCatches := ci.catches[:len(ci.catches)-1]
		fc.emitCheckStatus(d-3, outerCatches)
	case qjsbc.OpIteratorNext:
		// Stack: iter (d-4), next (d-3), catch_offset (d-2), val (d-1).
		fc.emitUpdateCurPC()
		fc.c.localGet(s[d-3])
		fc.c.localSet(fc.tmpA)
		fc.emitDupIfRC(fc.tmpA)
		fc.c.localGet(s[d-4])
		fc.c.localSet(fc.tmpB)
		fc.emitDupIfRC(fc.tmpB)
		fc.mod.useRT(rtCall1)
		fc.c.localGet(paramCtx)
		fc.c.localGet(fc.tmpA)
		fc.c.localGet(fc.tmpB)
		fc.c.localGet(s[d-1])
		fc.c.callRT(rtCall1)
		fc.c.localTee(fc.tmpRes)
		fc.c.localSet(s[d-1])
		fc.emitCheckException(fc.tmpRes, d-1, ci.catches)
	case qjsbc.OpIteratorCall:
		fc.emitUpdateCurPC()
		fc.emitAllocTempSP(1)
		fc.mod.useRT(rtIteratorCall)
		fc.c.localGet(paramCtx)
		fc.c.localGet(s[d-4])
		fc.c.localGet(s[d-1])
		fc.c.i32Const(in.A)
		fc.c.localGet(fc.tmpPtr)
		fc.c.callRT(rtIteratorCall)
		fc.c.localSet(fc.tmpRes)
		fc.c.localGet(fc.tmpPtr)
		fc.c.mem(opI64Load, 3, 0)
		fc.c.localSet(fc.tmpB)
		fc.emitRestoreTempSP()
		fc.emitCheckException(fc.tmpRes, d-1, ci.catches)
		fc.c.localGet(fc.tmpRes)
		fc.c.localSet(s[d-1])
		fc.c.localGet(fc.tmpB)
		fc.c.localSet(s[d])
	}
}

func (fc *funcCompiler) emitForOfNext(ci *cfgInst) {
	d := ci.depth
	s := fc.stackSlot
	base := d - 3 - int(ci.inst.A)

	fc.emitUpdateCurPC()
	fc.emitAllocTempSP(4)
	fc.c.localGet(fc.tmpPtr)
	fc.c.localGet(s[base])
	fc.c.mem(opI64Store, 3, 0)
	fc.c.localGet(fc.tmpPtr)
	fc.c.localGet(s[base+1])
	fc.c.mem(opI64Store, 3, 8)
	fc.c.localGet(fc.tmpPtr)
	fc.c.localGet(s[base+2])
	fc.c.mem(opI64Store, 3, 16)
	fc.mod.useRT(rtForOfNext)
	fc.c.localGet(paramCtx)
	fc.c.localGet(fc.tmpPtr)
	fc.c.localGet(fc.tmpPtr)
	fc.c.i32Const(24)
	fc.c.op(opI32Add)
	fc.c.callRT(rtForOfNext)
	fc.c.localSet(fc.tmpRes)
	// Write back possibly updated iter (set to JS_UNDEFINED when done/error).
	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI64Load, 3, 0)
	fc.c.localSet(s[base])
	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI64Load, 3, 24)
	fc.c.localSet(fc.tmpB)
	fc.emitRestoreTempSP()
	fc.emitCheckException(fc.tmpRes, d, ci.catches)
	fc.c.localGet(fc.tmpRes)
	fc.c.localSet(s[d])
	fc.c.localGet(fc.tmpB)
	fc.c.localSet(s[d+1])
}
