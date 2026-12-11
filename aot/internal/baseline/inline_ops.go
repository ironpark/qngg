package baseline

import (
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
)

func (em *inlineEmitter) emitInst(ci *cfgInst) {
	in := ci.inst
	switch in.Op {
	case qjsbc.OpNop:
		return
	case qjsbc.OpPushI32, qjsbc.OpPushConst, qjsbc.OpPushEmptyString, qjsbc.OpPushAtomValue,
		qjsbc.OpUndefined, qjsbc.OpNull,
		qjsbc.OpPushFalse, qjsbc.OpPushTrue, qjsbc.OpPushThis,
		qjsbc.OpGetArg, qjsbc.OpPutArg, qjsbc.OpSetArg,
		qjsbc.OpGetLoc, qjsbc.OpPutLoc, qjsbc.OpSetLoc,
		qjsbc.OpDrop, qjsbc.OpNip, qjsbc.OpDup, qjsbc.OpDup1, qjsbc.OpSwap, qjsbc.OpInsert2:
		em.emitStackAndLocalOp(ci)
	case qjsbc.OpGetField, qjsbc.OpGetField2, qjsbc.OpPutField, qjsbc.OpGetLength, qjsbc.OpGetArrayEl,
		qjsbc.OpPutArrayEl, qjsbc.OpGetVar, qjsbc.OpGetVarUndef, qjsbc.OpGetVarRef, qjsbc.OpGetVarRefCheck:
		em.emitMemOp(ci)
	case qjsbc.OpAdd, qjsbc.OpSub, qjsbc.OpMul, qjsbc.OpDiv, qjsbc.OpMod:
		em.emitBinaryArithOp(ci)
	case qjsbc.OpShl, qjsbc.OpSar, qjsbc.OpShr, qjsbc.OpAnd, qjsbc.OpXor, qjsbc.OpOr:
		em.emitBinaryBitOp(ci)
	case qjsbc.OpNeg, qjsbc.OpPlus, qjsbc.OpNot, qjsbc.OpLnot, qjsbc.OpTypeof,
		qjsbc.OpInc, qjsbc.OpDec, qjsbc.OpPostInc, qjsbc.OpPostDec,
		qjsbc.OpIncLoc, qjsbc.OpDecLoc, qjsbc.OpAddLoc,
		qjsbc.OpIsUndefined, qjsbc.OpIsNull, qjsbc.OpIsUndefinedOrNull:
		em.emitUnaryAndMutOp(ci)
	case qjsbc.OpLt, qjsbc.OpLte, qjsbc.OpGt, qjsbc.OpGte,
		qjsbc.OpEq, qjsbc.OpNeq, qjsbc.OpStrictEq, qjsbc.OpStrictNeq:
		em.emitCmpOp(ci)
	case qjsbc.OpInstanceof:
		em.emitInlineInstanceof(ci)
	case qjsbc.OpCallConstructor:
		em.emitInlineCallCtor(ci)
	case qjsbc.OpReturn, qjsbc.OpReturnUndef:
		em.emitReturnOp(ci)
	}
}

func (em *inlineEmitter) clearSlot(slot uint32) {
	em.fc.c.u64Const(rtabi.JSUndefined)
	em.fc.c.localSet(slot)
}

func (em *inlineEmitter) emitStackAndLocalOp(ci *cfgInst) {
	fc := em.fc
	in := ci.inst
	d := ci.depth
	s := em.stack

	switch in.Op {
	case qjsbc.OpPushI32:
		fc.c.u64Const(rtabi.BoxInt32(in.A))
		fc.c.localSet(s[d])
	case qjsbc.OpPushConst:
		em.emitPushConstOp(ci)
	case qjsbc.OpPushEmptyString:
		fc.mod.needMemory = true
		fc.emitLoadPredefAtomStringConst(rtabi.AtomEmptyString)
		fc.c.localSet(s[d])
	case qjsbc.OpPushAtomValue:
		fc.mod.needMemory = true
		fc.emitLoadPredefAtomStringConst(uint32(in.Atom))
		fc.c.localSet(s[d])
	case qjsbc.OpUndefined:
		fc.c.u64Const(rtabi.JSUndefined)
		fc.c.localSet(s[d])
	case qjsbc.OpNull:
		fc.c.u64Const(rtabi.JSNull)
		fc.c.localSet(s[d])
	case qjsbc.OpPushFalse:
		fc.c.u64Const(rtabi.JSFalse)
		fc.c.localSet(s[d])
	case qjsbc.OpPushTrue:
		fc.c.u64Const(rtabi.JSTrue)
		fc.c.localSet(s[d])
	case qjsbc.OpPushThis:
		fc.c.localGet(em.thisReg)
		fc.c.localSet(s[d])
		fc.emitDupIfRC(s[d])
	case qjsbc.OpGetArg:
		em.emitGetArgOp(ci)
	case qjsbc.OpPutArg:
		em.ensureSlotBoxed(d - 1)

		idx := int(in.A)
		fc.emitReplaceLocal(em.argRegs[idx], s[d-1])
		em.clearSlot(s[d-1])
	case qjsbc.OpSetArg:
		em.ensureSlotBoxed(d - 1)

		idx := int(in.A)

		fc.c.localGet(s[d-1])
		fc.c.localSet(fc.tmpA)
		fc.emitDupIfRC(fc.tmpA)
		fc.emitReplaceLocal(em.argRegs[idx], fc.tmpA)
	case qjsbc.OpGetLoc:
		if int(in.A) == em.prep.thisLoc {
			fc.c.localGet(em.thisReg)
		} else {
			fc.c.localGet(em.vars[int(in.A)])
		}

		fc.c.localSet(s[d])
		fc.emitDupIfRC(s[d])
	case qjsbc.OpPutLoc:
		em.ensureSlotBoxed(d - 1)

		idx := int(in.A)
		fc.emitReplaceLocal(em.vars[idx], s[d-1])
		em.clearSlot(s[d-1])
	case qjsbc.OpSetLoc:
		em.ensureSlotBoxed(d - 1)

		idx := int(in.A)

		fc.c.localGet(s[d-1])
		fc.c.localSet(fc.tmpA)
		fc.emitDupIfRC(fc.tmpA)
		fc.emitReplaceLocal(em.vars[idx], fc.tmpA)
	case qjsbc.OpDrop, qjsbc.OpNip, qjsbc.OpDup, qjsbc.OpDup1, qjsbc.OpSwap, qjsbc.OpInsert2:
		em.emitStackReorderOp(ci)
	}
}

func (em *inlineEmitter) emitPushConstOp(ci *cfgInst) {
	fc := em.fc
	d := ci.depth
	c := em.prep.cfg.fn.CPool[ci.inst.A]

	if c.Kind == qjsbc.ConstFloat64 && len(em.stackF64) > d && em.inlineSlotFeedsFloatOp(d) {
		fc.c.f64Const(c.Num)
		fc.c.localSet(em.stackF64[d])
		em.slotIsF64[d] = true

		return
	}

	switch c.Kind {
	case qjsbc.ConstInt32:
		fc.c.u64Const(rtabi.BoxInt32(c.Int))
	case qjsbc.ConstFloat64:
		fc.c.u64Const(rtabi.BoxFloat64(c.Num))
	case qjsbc.ConstBool:
		if c.Bool {
			fc.c.u64Const(rtabi.JSTrue)
		} else {
			fc.c.u64Const(rtabi.JSFalse)
		}
	case qjsbc.ConstNull:
		fc.c.u64Const(rtabi.JSNull)
	default:
		fc.c.u64Const(rtabi.JSUndefined)
	}

	fc.c.localSet(em.stack[d])
}

func (em *inlineEmitter) emitGetArgOp(ci *cfgInst) {
	fc := em.fc
	d := ci.depth
	argIdx := int(ci.inst.A)

	if len(em.stackF64) > d &&
		len(em.prep.preGuardThisNumSlots) == 0 &&
		(em.vobjCons == nil || em.vobjCons.argBinds[argIdx] == nil) &&
		em.inlineSlotFeedsStrictNumericOp(d) {
		em.emitUnboxNumberInline(em.argRegs[argIdx])
		fc.c.localSet(em.stackF64[d])
		em.slotIsF64[d] = true

		return
	}

	fc.c.localGet(em.argRegs[argIdx])
	fc.c.localSet(em.stack[d])
	fc.emitDupIfRC(em.stack[d])
}

func (em *inlineEmitter) emitStackReorderOp(ci *cfgInst) {
	fc := em.fc
	d := ci.depth
	s := em.stack

	switch ci.inst.Op {
	case qjsbc.OpDrop:
		if em.slotIsF64[d-1] {
			em.slotIsF64[d-1] = false

			return
		}

		fc.emitFreeIfRC(s[d-1])
		em.clearSlot(s[d-1])
	case qjsbc.OpNip:
		em.ensureSlotBoxed(d - 2)
		em.ensureSlotBoxed(d - 1)
		fc.emitFreeIfRC(s[d-2])
		fc.c.localGet(s[d-1])
		fc.c.localSet(s[d-2])
		em.clearSlot(s[d-1])
	case qjsbc.OpDup:
		em.ensureSlotBoxed(d - 1)
		fc.c.localGet(s[d-1])
		fc.c.localSet(s[d])
		fc.emitDupIfRC(s[d])
	case qjsbc.OpDup1:
		em.ensureSlotBoxed(d - 2)
		em.ensureSlotBoxed(d - 1)
		fc.c.localGet(s[d-1])
		fc.c.localSet(s[d])
		fc.c.localGet(s[d-2])
		fc.c.localSet(s[d-1])
		fc.emitDupIfRC(s[d-1])
	case qjsbc.OpSwap:
		em.ensureSlotBoxed(d - 2)
		em.ensureSlotBoxed(d - 1)
		fc.c.localGet(s[d-2])
		fc.c.localSet(fc.tmpA)
		fc.c.localGet(s[d-1])
		fc.c.localSet(s[d-2])
		fc.c.localGet(fc.tmpA)
		fc.c.localSet(s[d-1])
	case qjsbc.OpInsert2:
		em.ensureSlotBoxed(d - 2)
		em.ensureSlotBoxed(d - 1)
		fc.c.localGet(s[d-1])
		fc.c.localSet(fc.tmpA)
		fc.emitDupIfRC(fc.tmpA)
		fc.c.localGet(s[d-1])
		fc.c.localSet(s[d])
		fc.c.localGet(s[d-2])
		fc.c.localSet(s[d-1])
		fc.c.localGet(fc.tmpA)
		fc.c.localSet(s[d-2])
	}
}

func (em *inlineEmitter) borrowReadReg(fallback uint32) uint32 {
	switch em.curBorrow.kind {
	case inlineBorrowThis:
		return em.thisReg
	case inlineBorrowArg:
		return em.argRegs[em.curBorrow.argIdx]
	case inlineBorrowFresh:
		return em.vars[em.prep.freshObj.locIdx]
	default:
		return fallback
	}
}

func (em *inlineEmitter) inlineSlotFeedsFloatOp(slotD int) bool {
	b := em.curBlock
	if b == nil {
		return false
	}

	cfg := em.prep.cfg
	for k := em.curInstIdx + 1; k < b.end; k++ {
		if em.prep.nestedSkipLkup[k] || em.prep.nestedInlines[k] != nil {
			return false
		}

		ck := &cfg.insts[k]

		if pIntr := em.prep.intrinsics[k]; pIntr != nil {
			kind := pIntr.target.Kind
			if (kind.isMathUnary() || kind == IntrinsicCFuncFF) && ck.depth-1 == slotD {
				return true
			}

			return kind == IntrinsicCFuncFFF && (ck.depth-1 == slotD || ck.depth-2 == slotD)
		}

		switch ck.inst.Op {
		case qjsbc.OpAdd, qjsbc.OpSub, qjsbc.OpMul, qjsbc.OpDiv,
			qjsbc.OpLt, qjsbc.OpLte, qjsbc.OpGt, qjsbc.OpGte:
			if ck.depth-2 == slotD || ck.depth-1 == slotD {
				return true
			}
		case qjsbc.OpNeg, qjsbc.OpPlus:
			if ck.depth-1 == slotD {
				return true
			}
		}

		pop, _, err := opStackDelta(ck.inst, ck.depth, ck.catches)
		if err != nil || ck.depth-pop <= slotD {
			return false
		}
	}

	return false
}

func (em *inlineEmitter) inlineSlotFeedsStrictNumericOp(slotD int) bool {
	b := em.curBlock
	if b == nil {
		return false
	}

	cfg := em.prep.cfg
	for k := em.curInstIdx + 1; k < b.end; k++ {
		if em.prep.nestedSkipLkup[k] || em.prep.nestedInlines[k] != nil || em.prep.intrinsics[k] != nil {
			return false
		}

		ck := &cfg.insts[k]

		switch ck.inst.Op {
		case qjsbc.OpSub, qjsbc.OpMul, qjsbc.OpDiv:
			if ck.depth-2 == slotD || ck.depth-1 == slotD {
				return true
			}
		case qjsbc.OpNeg, qjsbc.OpPlus:
			if ck.depth-1 == slotD {
				return true
			}
		}

		pop, _, err := opStackDelta(ck.inst, ck.depth, ck.catches)
		if err != nil || ck.depth-pop <= slotD {
			return false
		}
	}

	return false
}

func (em *inlineEmitter) shouldUnboxFieldToF64(
	ci *cfgInst,
	fb SpecFieldFeedback,
	keepObj, allowZeroHint bool,
) bool {
	if keepObj || len(em.stackF64) <= ci.depth-1 || fb.HolderPtr != 0 {
		return false
	}

	if fb.ValHint&rtabi.ValHintOther != 0 {
		return false
	}

	if fb.ValHint&rtabi.ValHintFloat64 == 0 && (!allowZeroHint || fb.ValHint != 0) {
		return false
	}

	return em.inlineSlotFeedsFloatOp(ci.depth - 1)
}

// emitStoreRawFieldToSlot stores rawLocal (a borrowed raw JSValue loaded from
// a property or virtual field) into dstSlot either directly unboxed into
// stackF64[dstSlot] (zero dup/free!) or duped into stack[dstSlot].
func (em *inlineEmitter) emitStoreRawFieldToSlot(rawLocal uint32, dstSlot int, unboxF64 bool) {
	fc := em.fc

	if unboxF64 {
		em.emitUnboxNumberInline(rawLocal)
		fc.c.localSet(em.stackF64[dstSlot])
		em.slotIsF64[dstSlot] = true
		em.clearSlot(em.stack[dstSlot])

		return
	}

	fc.emitDupIfRC(rawLocal)
	fc.c.localGet(rawLocal)
	fc.c.localSet(em.stack[dstSlot])
	em.slotIsF64[dstSlot] = false
}

func (em *inlineEmitter) resolveVirtualField(isPut bool) (vobjID, fieldIdx int, ok bool) {
	switch em.curBorrow.kind {
	case inlineBorrowThis:
		if em.vobjCons != nil && em.vobjCons.thisBind != nil {
			if fIdx, found := em.vobjCons.thisBind.instToField[em.curInstIdx]; found {
				return em.vobjCons.thisBind.vobjID, fIdx, true
			}
		}
	case inlineBorrowArg:
		if em.vobjCons != nil {
			if ab := em.vobjCons.argBinds[em.curBorrow.argIdx]; ab != nil {
				if fIdx, found := ab.instToField[em.curInstIdx]; found {
					return ab.vobjID, fIdx, true
				}
			}
		}
	case inlineBorrowFresh:
		if em.vobjOut != nil && em.vobjOut.prod.kind == vprodCtorWithPuts {
			fieldMap := em.vobjOut.prod.getToField
			if isPut {
				fieldMap = em.vobjOut.prod.putToField
			}

			if fIdx, found := fieldMap[em.curInstIdx]; found {
				return em.vobjOut.id, fIdx, true
			}
		}
	}

	return 0, 0, false
}

func (em *inlineEmitter) tryEmitVirtualGetField(ci *cfgInst, fb SpecFieldFeedback, keepObj bool) bool {
	if keepObj {
		return false
	}

	vobjID, fieldIdx, ok := em.resolveVirtualField(false)
	if !ok {
		return false
	}

	fc := em.fc
	fieldLocal := fc.inlinePool.vobjFields[vobjID][fieldIdx]
	unboxF64 := em.shouldUnboxFieldToF64(ci, fb, false, true)
	em.emitStoreRawFieldToSlot(fieldLocal, ci.depth-1, unboxF64)

	return true
}

func (em *inlineEmitter) tryEmitVirtualPutField(ci *cfgInst) bool {
	vobjID, fieldIdx, ok := em.resolveVirtualField(true)
	if !ok {
		return false
	}

	fc := em.fc
	d := ci.depth
	em.ensureSlotBoxed(d - 1)
	valSlot := em.stack[d-1]
	fieldLocal := fc.inlinePool.vobjFields[vobjID][fieldIdx]

	fc.emitFreeIfRC(fieldLocal)
	fc.c.localGet(valSlot)
	fc.c.localSet(fieldLocal)
	em.clearSlot(valSlot)

	return true
}

func (em *inlineEmitter) emitMemOp(ci *cfgInst) {
	switch ci.inst.Op {
	case qjsbc.OpGetField, qjsbc.OpGetField2:
		em.emitInlineGetField(ci)
	case qjsbc.OpPutField:
		em.emitInlinePutField(ci)
	case qjsbc.OpGetLength:
		em.emitInlineGetLength(ci)
	case qjsbc.OpGetArrayEl:
		em.emitInlineGetArrayEl(ci)
	case qjsbc.OpPutArrayEl:
		em.emitInlinePutArrayEl(ci)
	case qjsbc.OpGetVar, qjsbc.OpGetVarUndef:
		em.emitInlineGetVar(ci)
	case qjsbc.OpGetVarRef, qjsbc.OpGetVarRefCheck:
		em.emitInlineGetVarRef(ci)
	}
}

func (em *inlineEmitter) emitInlineGetField(ci *cfgInst) {
	fc := em.fc
	d := ci.depth
	s := em.stack
	abort := em.frameDepth(ctrlInlineAbort, -1)
	borrowed := em.curBorrow.kind != inlineBorrowNone
	keepObj := ci.inst.Op == qjsbc.OpGetField2

	if !borrowed {
		em.ensureSlotBoxed(d - 1)
	}

	var fb SpecFieldFeedback
	if em.prep.target.CalleeFeedback != nil && ci.icIndex >= 0 {
		fb = em.prep.target.CalleeFeedback.Fields[ci.icIndex]
	}

	if em.tryEmitVirtualGetField(ci, fb, keepObj) {
		return
	}

	// Cold-IC uncommon trap: unexecuted GetField site aborts cleanly to Tier 1.
	if fb.ShapeID == 0 || fb.ShapeID == 0xFFFFFFFF {
		fc.c.br(abort)

		return
	}

	objSlot := s[d-1]
	readReg := em.borrowReadReg(objSlot)

	if em.tryEmitPreGuardedGetField(ci, fb, keepObj) {
		return
	}

	fc.c.localGet(readReg)
	fc.c.u64Const(rtabi.ObjectTagThreshold)
	fc.c.op(opI64LtU)
	fc.c.brIf(abort)

	fc.c.localGet(readReg)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjShape)
	fc.c.mem(opI32Load, 2, fc.abi.OffShapeID)
	fc.c.i32Const(int32(fb.ShapeID))
	fc.c.op(opI32Ne)
	fc.c.brIf(abort)

	if fb.HolderPtr == 0 {
		fc.c.localGet(fc.tmpPtr)
		fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)

		// Cache arg->prop and record verified shape for subsequent accesses to
		// the same read-only arg in this basic block (eliminates redundant guards!).
		if em.curBorrow.kind == inlineBorrowArg && em.curBorrow.argIdx < len(em.blockArgShape) {
			fc.c.localTee(em.argProp[em.curBorrow.argIdx])
			em.blockArgShape[em.curBorrow.argIdx] = fb.ShapeID
		}

		fc.c.mem(opI64Load, 3, fb.SlotOffset+fc.abi.OffPropValue)
	} else {
		fc.c.localGet(fc.fnRT)
		fc.c.mem(opI32Load, 2, fc.abi.OffRTProtoEpoch)
		fc.c.i32Const(int32(fb.ProtoEpoch))
		fc.c.op(opI32Ne)
		fc.c.brIf(abort)

		fc.c.i32Const(int32(fb.HolderPtr))
		fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
		fc.c.mem(opI64Load, 3, fb.SlotOffset+fc.abi.OffPropValue)
	}

	fc.c.localSet(fc.tmpRes)

	if keepObj {
		fc.emitDupIfRC(fc.tmpRes)
		fc.c.localGet(fc.tmpRes)
		fc.c.localSet(s[d])

		return
	}

	unboxF64 := em.shouldUnboxFieldToF64(ci, fb, false, false)

	if unboxF64 {
		// Validate numeric BEFORE freeing non-borrowed receiver so abort stays balanced.
		em.emitUnboxNumberInline(fc.tmpRes)
		fc.c.localSet(em.stackF64[d-1])

		if !borrowed {
			fc.emitFreeKnownObj(objSlot, fc.tmpPtr)
		}

		em.clearSlot(objSlot)
		em.slotIsF64[d-1] = true

		return
	}

	fc.emitDupIfRC(fc.tmpRes)

	if !borrowed {
		fc.emitFreeKnownObj(objSlot, fc.tmpPtr)
	}

	fc.c.localGet(fc.tmpRes)
	fc.c.localSet(objSlot)
}

func (em *inlineEmitter) tryEmitPreGuardedGetField(
	ci *cfgInst,
	fb SpecFieldFeedback,
	keepObj bool,
) bool {
	if fb.HolderPtr != 0 || fb.ShapeID == 0 {
		return false
	}

	fc := em.fc

	switch {
	case em.curBorrow.kind == inlineBorrowThis && fb.ShapeID == em.prep.target.ShapeID:
		fc.c.localGet(em.thisProp)
	case em.curBorrow.kind == inlineBorrowArg &&
		em.curBorrow.argIdx < len(em.blockArgShape) &&
		em.blockArgShape[em.curBorrow.argIdx] == fb.ShapeID:
		fc.c.localGet(em.argProp[em.curBorrow.argIdx])
	case em.curBorrow.kind == inlineBorrowFresh &&
		em.prep.freshObj != nil &&
		fb.ShapeID == em.prep.freshObj.shapeID:
		fc.c.localGet(em.freshProp)
	default:
		return false
	}

	fc.c.mem(opI64Load, 3, fb.SlotOffset+fc.abi.OffPropValue)
	fc.c.localSet(fc.tmpRes)

	if keepObj {
		fc.emitDupIfRC(fc.tmpRes)
		fc.c.localGet(fc.tmpRes)
		fc.c.localSet(em.stack[ci.depth])

		return true
	}

	unboxF64 := em.shouldUnboxFieldToF64(ci, fb, false, false)
	em.emitStoreRawFieldToSlot(fc.tmpRes, ci.depth-1, unboxF64)

	return true
}

func (em *inlineEmitter) emitInlinePutField(ci *cfgInst) {
	fc := em.fc
	d := ci.depth
	s := em.stack
	borrowed := em.curBorrow.kind != inlineBorrowNone

	em.ensureSlotBoxed(d - 1)

	if !borrowed {
		em.ensureSlotBoxed(d - 2)
	}

	if em.tryEmitVirtualPutField(ci) {
		return
	}

	fb := em.prep.target.CalleeFeedback.Fields[ci.icIndex]
	objSlot := s[d-2]
	valSlot := s[d-1]

	switch {
	case em.curBorrow.kind == inlineBorrowFresh && em.prep.freshObj != nil && fb.ShapeID == em.prep.freshObj.shapeID:
		fc.c.localGet(em.freshProp)
		fc.c.localSet(fc.tmpI1)
	case em.curBorrow.kind == inlineBorrowThis && em.prep.putPreGuarded[em.curInstIdx]:
		fc.c.localGet(em.thisProp)
		fc.c.localSet(fc.tmpI1)
	case em.curBorrow.kind == inlineBorrowArg &&
		em.curBorrow.argIdx < len(em.blockArgShape) &&
		em.blockArgShape[em.curBorrow.argIdx] == fb.ShapeID:
		fc.c.localGet(em.argProp[em.curBorrow.argIdx])
		fc.c.localSet(fc.tmpI1)
	case em.prep.putPreGuarded[em.curInstIdx]:
		fc.c.localGet(em.borrowReadReg(objSlot))
		fc.c.op(opI32WrapI64)
		fc.c.localTee(fc.tmpPtr)
		fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
		fc.c.localSet(fc.tmpI1)
	default:
		// First mutation in callee on an arbitrary receiver: guard object tag
		// and shape_id before performing the store; abort cleanly on mismatch.
		abort := em.frameDepth(ctrlInlineAbort, -1)
		readReg := em.borrowReadReg(objSlot)

		fc.c.localGet(readReg)
		fc.c.u64Const(rtabi.ObjectTagThreshold)
		fc.c.op(opI64LtU)
		fc.c.brIf(abort)

		fc.c.localGet(readReg)
		fc.c.op(opI32WrapI64)
		fc.c.localTee(fc.tmpPtr)
		fc.c.mem(opI32Load, 2, fc.abi.OffObjShape)
		fc.c.mem(opI32Load, 2, fc.abi.OffShapeID)
		fc.c.i32Const(int32(fb.ShapeID))
		fc.c.op(opI32Ne)
		fc.c.brIf(abort)

		fc.c.localGet(fc.tmpPtr)
		fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
		fc.c.localSet(fc.tmpI1)

		if em.curBorrow.kind == inlineBorrowArg && em.curBorrow.argIdx < len(em.blockArgShape) {
			fc.c.localGet(fc.tmpI1)
			fc.c.localSet(em.argProp[em.curBorrow.argIdx])
			em.blockArgShape[em.curBorrow.argIdx] = fb.ShapeID
		}
	}

	fc.c.localGet(fc.tmpI1)
	fc.c.mem(opI64Load, 3, fb.SlotOffset+fc.abi.OffPropValue)
	fc.c.localSet(fc.tmpOld)

	fc.c.localGet(fc.tmpI1)
	fc.c.localGet(valSlot)
	fc.c.mem(opI64Store, 3, fb.SlotOffset+fc.abi.OffPropValue)

	fc.emitFreeIfRC(fc.tmpOld)

	if !borrowed {
		fc.emitFreeKnownObj(objSlot, fc.tmpPtr)
		em.clearSlot(objSlot)
	}

	em.clearSlot(valSlot)
}

func (em *inlineEmitter) emitInlineGetLength(ci *cfgInst) {
	fc := em.fc
	d := ci.depth
	s := em.stack
	borrowed := em.curBorrow.kind != inlineBorrowNone

	if !borrowed {
		em.ensureSlotBoxed(d - 1)
	}

	objSlot := s[d-1]
	readReg := em.borrowReadReg(objSlot)

	fc.c.block(tVoid) // $len_done
	em.pushFrame(ctrlBlock, -1)

	abort := em.frameDepth(ctrlInlineAbort, -1)
	fc.emitGetLengthFastPaths(readReg, objSlot, borrowed, abort, 0)

	em.popFrame()
	fc.c.end() // $len_done
}

func (em *inlineEmitter) emitInlineGetArrayEl(ci *cfgInst) {
	fc := em.fc
	d := ci.depth
	s := em.stack
	abort := em.frameDepth(ctrlInlineAbort, -1)
	borrowed := em.curBorrow.kind != inlineBorrowNone

	if !borrowed {
		em.ensureSlotBoxed(d - 2)
	}

	em.ensureSlotBoxed(d - 1)

	objSlot := s[d-2]
	keySlot := s[d-1]
	readReg := em.borrowReadReg(objSlot)

	fc.c.localGet(readReg)
	fc.c.u64Const(rtabi.ObjectTagThreshold)
	fc.c.op(opI64LtU)
	fc.c.localGet(keySlot)
	fc.c.u64Const(1 << 32)
	fc.c.op(opI64GeU)
	fc.c.op(opI32Or)
	fc.c.brIf(abort)

	fc.c.localGet(readReg)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(fc.tmpPtr)
	fc.c.mem(opI32Load16U, 1, fc.abi.OffObjClassID)
	fc.c.i32Const(int32(fc.abi.ClassArray))
	fc.c.op(opI32Ne)
	fc.c.brIf(abort)

	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI32Load8U, 0, fc.abi.OffObjFastArrayByte)
	fc.c.i32Const(int32(fc.abi.MaskObjFastArray))
	fc.c.op(opI32And)
	fc.c.op(opI32Eqz)
	fc.c.brIf(abort)

	fc.c.localGet(keySlot)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(fc.tmpI0)
	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjArrayCount)
	fc.c.op(opI32GeU)
	fc.c.brIf(abort)

	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjArrayValues)
	fc.c.localGet(fc.tmpI0)
	fc.c.i32Const(3)
	fc.c.op(opI32Shl)
	fc.c.op(opI32Add)
	fc.c.mem(opI64Load, 3, 0)
	fc.c.localSet(fc.tmpRes)

	fc.emitDupIfRC(fc.tmpRes)

	if !borrowed {
		fc.emitFreeKnownObj(objSlot, fc.tmpPtr)
	}

	fc.c.localGet(fc.tmpRes)
	fc.c.localSet(objSlot)
	em.clearSlot(keySlot)
}

// emitInlinePutArrayEl lowers OpPutArrayEl (obj, idx, val ->) inside an
// inlined callee with the Tier 1 fast paths of emitPutArrayEl: in-bounds dense
// JS_CLASS_ARRAY overwrite, $arr_append (idx == count with spare capacity on an
// extensible array whose prototype is the standard Array.prototype) and
// $ta_put (numeric TypedArray stores). Every other case (holes, growth past
// count, frozen or non-fast arrays, Array.prototype index setters, non-int32
// keys, non-numeric TypedArray values) branches to $inline_abort before
// anything is written, so the whole call re-runs on the Tier 1 path where
// qjs_rt_put_array_el applies full semantics, exceptions included.
// checkInlineInst admits it only as the callee's first mutation.
func (em *inlineEmitter) emitInlinePutArrayEl(ci *cfgInst) {
	fc := em.fc
	d := ci.depth
	s := em.stack
	borrowed := em.curBorrow.kind != inlineBorrowNone

	if !borrowed {
		em.ensureSlotBoxed(d - 3)
	}

	em.ensureSlotBoxed(d - 2)
	em.ensureSlotBoxed(d - 1)

	objSlot := s[d-3]
	keySlot := s[d-2]
	valSlot := s[d-1]
	readReg := em.borrowReadReg(objSlot)

	fc.mod.needMemory = true

	fc.c.localGet(readReg)
	fc.c.u64Const(rtabi.ObjectTagThreshold)
	fc.c.op(opI64LtU)
	fc.c.localGet(keySlot)
	fc.c.u64Const(1 << 32)
	fc.c.op(opI64GeU)
	fc.c.op(opI32Or)
	fc.c.brIf(em.frameDepth(ctrlInlineAbort, -1))

	fc.c.localGet(readReg)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(fc.tmpPtr)
	fc.c.mem(opI32Load16U, 1, fc.abi.OffObjClassID)
	fc.c.localSet(fc.tmpI1)

	fc.c.localGet(keySlot)
	fc.c.op(opI32WrapI64)
	fc.c.localSet(fc.tmpI0)

	fc.c.block(tVoid) // $put_done
	em.pushFrame(ctrlBlock, -1)

	// Dense JS_CLASS_ARRAY: in-bounds overwrite inline, append via helper.
	fc.c.localGet(fc.tmpI1)
	fc.c.i32Const(int32(fc.abi.ClassArray))
	fc.c.op(opI32Eq)
	fc.c.ifOpen(tVoid)
	em.pushFrame(ctrlBlock, -1)

	fc.c.localGet(fc.tmpI0)
	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjArrayCount)
	fc.c.op(opI32LtU)
	fc.c.ifOpen(tVoid)
	em.pushFrame(ctrlBlock, -1)

	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjArrayValues)
	fc.c.localGet(fc.tmpI0)
	fc.c.i32Const(3)
	fc.c.op(opI32Shl)
	fc.c.op(opI32Add)
	fc.c.localTee(fc.tmpI1)
	fc.c.mem(opI64Load, 3, 0)
	fc.c.localSet(fc.tmpOld)

	emitClearNumElemsUnlessNumber(fc.c, fc.abi, fc.tmpPtr, valSlot)

	fc.c.localGet(fc.tmpI1)
	fc.c.localGet(valSlot)
	fc.c.mem(opI64Store, 3, 0)

	fc.emitFreeIfRC(fc.tmpOld)
	fc.c.br(2) // -> $put_done

	em.popFrame()
	fc.c.end()

	fc.mod.useHelper(helperArrAppend, func() wasmFunc { return buildArrAppendHelper(fc.abi) })
	fc.c.localGet(paramCtx)
	fc.c.localGet(fc.tmpPtr)
	fc.c.localGet(fc.tmpI0)
	fc.c.localGet(valSlot)
	fc.c.callHelper(helperArrAppend)
	fc.c.op(opI32Eqz)
	fc.c.brIf(em.frameDepth(ctrlInlineAbort, -1))
	fc.c.br(1) // -> $put_done

	em.popFrame()
	fc.c.end()

	if fc.abi.HasContiguousTypedArrays() {
		// $ta_put stores only numeric (non-RC) values and leaves the
		// TypedArray untouched when it returns 0.
		fc.mod.useHelper(helperTAPut, func() wasmFunc { return buildTAPutHelper(fc.abi) })
		fc.c.localGet(fc.tmpPtr)
		fc.c.localGet(fc.tmpI0)
		fc.c.localGet(fc.tmpI1)
		fc.c.localGet(valSlot)
		fc.c.callHelper(helperTAPut)
		fc.c.brIf(0) // -> $put_done
	}

	fc.c.br(em.frameDepth(ctrlInlineAbort, -1))

	em.popFrame()
	fc.c.end() // $put_done

	// The array now owns the value (TypedArray stores only take numbers).
	if !borrowed {
		fc.emitFreeKnownObj(objSlot, fc.tmpPtr)
		em.clearSlot(objSlot)
	}

	em.clearSlot(keySlot)
	em.clearSlot(valSlot)
}

func (em *inlineEmitter) emitInlineGetVar(ci *cfgInst) {
	fc := em.fc
	abort := em.frameDepth(ctrlInlineAbort, -1)

	var fb SpecFieldFeedback
	if em.prep.target.CalleeFeedback != nil && ci.icIndex >= 0 {
		fb = em.prep.target.CalleeFeedback.Fields[ci.icIndex]

		gc, ok := em.prep.target.CalleeFeedback.GlobalConsts[ci.icIndex]
		if ok && gc.Value < rtabi.RefCountThreshold {
			// The variable still holds gc.Value while its guard cell is valid.
			if gc.CellAddr != 0 {
				fc.mod.needMemory = true
				fc.c.i32Const(int32(gc.CellAddr))
				fc.c.mem(opI32Load, 2, 0)
				fc.c.op(opI32Eqz)
				fc.c.brIf(abort)
			}

			fc.c.u64Const(gc.Value)
			fc.c.localSet(em.stack[ci.depth])

			return
		}
	}

	if fb.ShapeID == 0 || fb.ShapeID == 0xFFFFFFFF {
		fc.c.br(abort)

		return
	}

	fc.c.localGet(paramCtx)
	fc.c.mem(opI32Load, 2, fc.abi.OffCtxGlobalVarObj)
	fc.c.localTee(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjShape)
	fc.c.mem(opI32Load, 2, fc.abi.OffShapeID)
	fc.c.i32Const(int32(fb.ShapeID))
	fc.c.op(opI32Ne)
	fc.c.brIf(abort)

	if fb.HolderPtr == 0 {
		fc.c.localGet(paramCtx)
		fc.c.mem(opI32Load, 2, fc.abi.OffCtxGlobalObj)
		fc.c.localTee(fc.tmpPtr)
		fc.c.mem(opI32Load, 2, fc.abi.OffObjShape)
		fc.c.mem(opI32Load, 2, fc.abi.OffShapeID)
		fc.c.i32Const(int32(fb.ProtoEpoch))
		fc.c.op(opI32Ne)
		fc.c.brIf(abort)
	}

	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
	fc.c.mem(opI64Load, 3, fb.SlotOffset+fc.abi.OffPropValue)
	fc.c.localSet(fc.tmpRes)

	if fb.HolderPtr != 0 {
		fc.c.localGet(fc.tmpRes)
		fc.c.u64Const(rtabi.JSUninitialized)
		fc.c.op(opI64Eq)
		fc.c.brIf(abort)
	}

	fc.emitDupIfRC(fc.tmpRes)
	fc.c.localGet(fc.tmpRes)
	fc.c.localSet(em.stack[ci.depth])
}

func (em *inlineEmitter) emitInlineGetVarRef(ci *cfgInst) {
	fc := em.fc
	idx := int(ci.inst.A)
	fnObjPtr := uint32(em.prep.target.ExpectedFunc)

	fc.mod.needMemory = true

	// The inline guard already verified callee == ExpectedFunc (the exact live
	// closure JSObject*) and rt->proto_epoch == ProtoEpoch (with aot_inlined=1
	// on CalleeBC), so var_refs[idx]->pvalue points to the live captured slot.
	fc.c.i32Const(int32(fnObjPtr))
	fc.c.mem(opI32Load, 2, fc.abi.OffObjFuncVarRefs)
	fc.c.mem(opI32Load, 2, uint32(idx)*4)
	fc.c.mem(opI32Load, 2, fc.abi.OffVarRefPValue)
	fc.c.mem(opI64Load, 3, 0)
	fc.c.localSet(fc.tmpRes)

	if ci.inst.Op == qjsbc.OpGetVarRefCheck {
		abort := em.frameDepth(ctrlInlineAbort, -1)

		fc.c.localGet(fc.tmpRes)
		fc.c.u64Const(rtabi.JSUninitialized)
		fc.c.op(opI64Eq)
		fc.c.brIf(abort)
	}

	fc.emitDupIfRC(fc.tmpRes)
	fc.c.localGet(fc.tmpRes)
	fc.c.localSet(em.stack[ci.depth])
}

// emitUnboxNumberInline converts valLocal (int32 or float64) into f64 on the
// Wasm stack, branching to $inline_abort on any non-number value.
func (em *inlineEmitter) emitUnboxNumberInline(valLocal uint32) {
	fc := em.fc
	abort := em.frameDepth(ctrlInlineAbort, -1)

	fc.c.localGet(valLocal)
	fc.c.u64Const(1 << 32)
	fc.c.op(opI64LtU)
	fc.c.ifOpen(tF64)
	fc.c.localGet(valLocal)
	fc.c.op(opI32WrapI64)
	fc.c.op(opF64ConvertI32S)
	fc.c.elseOp()
	fc.emitIsFloat64(valLocal)
	fc.c.ifOpen(tF64)
	fc.c.localGet(valLocal)
	fc.c.u64Const(rtabi.Float64TagAddend << 32)
	fc.c.op(opI64Add)
	fc.c.op(opF64ReinterpretI64)
	fc.c.elseOp()
	fc.c.br(abort + 2)
	fc.c.f64Const(0)
	fc.c.end()
	fc.c.end()
}

// emitToInt32Inline extracts an int32 from valLocal (int32 fast path; bails out
// on non-int32 for simplicity and speed).
func (em *inlineEmitter) emitToInt32Inline(valLocal uint32) {
	fc := em.fc
	abort := em.frameDepth(ctrlInlineAbort, -1)

	fc.c.localGet(valLocal)
	fc.c.u64Const(1 << 32)
	fc.c.op(opI64GeU)
	fc.c.brIf(abort)

	fc.c.localGet(valLocal)
	fc.c.op(opI32WrapI64)
}

func (em *inlineEmitter) emitPushSlotAsF64(slot int) {
	if slot < len(em.slotIsF64) && em.slotIsF64[slot] {
		em.fc.c.localGet(em.stackF64[slot])

		return
	}

	em.emitUnboxNumberInline(em.stack[slot])
}

func (em *inlineEmitter) emitBinaryArithOp(ci *cfgInst) {
	fc := em.fc
	d := ci.depth
	s := em.stack
	op := ci.inst.Op

	if op == qjsbc.OpMod {
		em.emitBinaryModOp(d)

		return
	}

	// Unboxed f64 fast path: skip int32 branch checks and keep result in stackF64
	// with zero intermediate NaN-boxing/unboxing.
	if op == qjsbc.OpDiv || em.slotIsF64[d-2] || em.slotIsF64[d-1] {
		em.emitBinaryF64FastOp(d, op)

		return
	}

	// Fast int32 path for +, -, * when both are int32; falls through to f64 path otherwise.
	fc.c.block(tVoid) // $arith_done
	em.pushFrame(ctrlBlock, -1)

	if op == qjsbc.OpAdd || op == qjsbc.OpSub || op == qjsbc.OpMul {
		fc.c.localGet(s[d-2])
		fc.c.localGet(s[d-1])
		fc.c.op(opI64Or)
		fc.c.u64Const(1 << 32)
		fc.c.op(opI64LtU)
		fc.c.ifOpen(tVoid)
		em.pushFrame(ctrlIf, -1)

		fc.c.localGet(s[d-2])
		fc.c.op(opI32WrapI64)
		fc.c.op(opI64ExtendI32S)
		fc.c.localGet(s[d-1])
		fc.c.op(opI32WrapI64)
		fc.c.op(opI64ExtendI32S)

		switch op {
		case qjsbc.OpAdd:
			fc.c.op(opI64Add)
		case qjsbc.OpSub:
			fc.c.op(opI64Sub)
		case qjsbc.OpMul:
			fc.c.op(opI64Mul)
		}

		fc.c.localTee(fc.tmpRes)
		fc.c.localGet(fc.tmpRes)
		fc.c.op(opI32WrapI64)
		fc.c.op(opI64ExtendI32S)
		fc.c.op(opI64Eq)

		if op == qjsbc.OpMul {
			// Guard against -0.0: (a == 0 && b < 0) || (b == 0 && a < 0) -> res == 0 && (a|b) < 0.
			fc.c.localGet(fc.tmpRes)
			fc.c.op(opI64Eqz)
			fc.c.localGet(s[d-2])
			fc.c.op(opI32WrapI64)
			fc.c.localGet(s[d-1])
			fc.c.op(opI32WrapI64)
			fc.c.op(opI32Or)
			fc.c.i32Const(0)
			fc.c.op(opI32LtS)
			fc.c.op(opI32And)
			fc.c.op(opI32Eqz)
			fc.c.op(opI32And)
		}

		fc.c.ifOpen(tVoid)
		fc.c.localGet(fc.tmpRes)
		fc.c.op(opI32WrapI64)
		fc.c.op(opI64ExtendI32U)
		fc.c.localSet(s[d-2])
		em.clearSlot(s[d-1])
		fc.c.br(2) // -> $arith_done
		fc.c.end()

		em.popFrame()
		fc.c.end()
	}

	// Number (int32/float64) f64 path; bails out on non-number.
	em.emitUnboxNumberInline(s[d-2])
	fc.c.localSet(fc.tmpF0)
	em.emitUnboxNumberInline(s[d-1])
	fc.c.localSet(fc.tmpF1)

	fc.c.localGet(fc.tmpF0)
	fc.c.localGet(fc.tmpF1)

	switch op {
	case qjsbc.OpAdd:
		fc.c.op(opF64Add)
	case qjsbc.OpSub:
		fc.c.op(opF64Sub)
	case qjsbc.OpMul:
		fc.c.op(opF64Mul)
	case qjsbc.OpDiv:
		fc.c.op(opF64Div)
	}

	fc.c.localSet(fc.tmpF0)
	fc.emitBoxNumberF64(fc.tmpF0)
	fc.c.localSet(s[d-2])
	em.clearSlot(s[d-1])

	em.popFrame()
	fc.c.end() // $arith_done
}

func (em *inlineEmitter) emitBinaryModOp(d int) {
	fc := em.fc
	s := em.stack

	em.ensureSlotBoxed(d - 2)
	em.ensureSlotBoxed(d - 1)

	// Bail out on mod if non-int32 or divisor <= 0 or INT32_MIN % -1.
	em.emitToInt32Inline(s[d-2])
	fc.c.localSet(fc.tmpI0)
	em.emitToInt32Inline(s[d-1])
	fc.c.localTee(fc.tmpI1)
	fc.c.i32Const(0)
	fc.c.op(opI32LeS)
	fc.c.brIf(em.frameDepth(ctrlInlineAbort, -1))
	fc.c.localGet(fc.tmpI0)
	fc.c.i32Const(0)
	fc.c.op(opI32LtS)
	fc.c.brIf(em.frameDepth(ctrlInlineAbort, -1))
	fc.c.localGet(fc.tmpI0)
	fc.c.localGet(fc.tmpI1)
	fc.c.op(opI32RemS)
	fc.c.op(opI64ExtendI32U)
	fc.c.localSet(s[d-2])
	em.clearSlot(s[d-1])
}

func (em *inlineEmitter) emitBinaryF64FastOp(d int, op qjsbc.Op) {
	fc := em.fc
	s := em.stack

	em.emitPushSlotAsF64(d - 2)
	fc.c.localSet(fc.tmpF0)
	em.emitPushSlotAsF64(d - 1)
	fc.c.localSet(fc.tmpF1)

	fc.c.localGet(fc.tmpF0)
	fc.c.localGet(fc.tmpF1)

	switch op {
	case qjsbc.OpAdd:
		fc.c.op(opF64Add)
	case qjsbc.OpSub:
		fc.c.op(opF64Sub)
	case qjsbc.OpMul:
		fc.c.op(opF64Mul)
	case qjsbc.OpDiv:
		fc.c.op(opF64Div)
	}

	fc.c.localSet(em.stackF64[d-2])

	if !em.slotIsF64[d-2] {
		em.clearSlot(s[d-2])
	}

	if !em.slotIsF64[d-1] {
		em.clearSlot(s[d-1])
	}

	em.slotIsF64[d-2] = true
	em.slotIsF64[d-1] = false
}

func (em *inlineEmitter) emitBinaryBitOp(ci *cfgInst) {
	fc := em.fc
	d := ci.depth
	s := em.stack

	em.ensureSlotBoxed(d - 2)
	em.ensureSlotBoxed(d - 1)

	em.emitToInt32Inline(s[d-2])
	fc.c.localSet(fc.tmpI0)
	em.emitToInt32Inline(s[d-1])
	fc.c.localSet(fc.tmpI1)

	fc.c.localGet(fc.tmpI0)
	fc.c.localGet(fc.tmpI1)

	switch ci.inst.Op {
	case qjsbc.OpAnd:
		fc.c.op(opI32And)
		fc.c.op(opI64ExtendI32U)
	case qjsbc.OpOr:
		fc.c.op(opI32Or)
		fc.c.op(opI64ExtendI32U)
	case qjsbc.OpXor:
		fc.c.op(opI32Xor)
		fc.c.op(opI64ExtendI32U)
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
		fc.c.op(opI64ReinterpretF64)
		fc.c.u64Const(rtabi.Float64TagAddend << 32)
		fc.c.op(opI64Sub)
		fc.c.elseOp()
		fc.c.localGet(fc.tmpI0)
		fc.c.op(opI64ExtendI32U)
		fc.c.end()
	}

	fc.c.localSet(s[d-2])
	em.clearSlot(s[d-1])
}

func (em *inlineEmitter) isVirtualIsNullAt(instIdx int) bool {
	if em.vobjCons == nil {
		return false
	}

	switch em.curBorrow.kind {
	case inlineBorrowThis:
		return em.vobjCons.thisBind != nil && em.vobjCons.thisBind.isNullInsts[instIdx]
	case inlineBorrowArg:
		ab := em.vobjCons.argBinds[em.curBorrow.argIdx]

		return ab != nil && ab.isNullInsts[instIdx]
	default:
		return false
	}
}

func (em *inlineEmitter) emitUnaryAndMutOp(ci *cfgInst) {
	fc := em.fc
	d := ci.depth
	s := em.stack

	switch ci.inst.Op {
	case qjsbc.OpIsUndefined, qjsbc.OpIsNull, qjsbc.OpIsUndefinedOrNull:
		if em.curBorrow.kind != inlineBorrowNone && em.isVirtualIsNullAt(em.curInstIdx) {
			fc.c.u64Const(rtabi.JSFalse)
			fc.c.localSet(s[d-1])

			return
		}

		em.ensureSlotBoxed(d - 1)

		switch ci.inst.Op {
		case qjsbc.OpIsUndefined:
			fc.c.localGet(s[d-1])
			fc.c.u64Const(rtabi.JSUndefined)
			fc.c.op(opI64Eq)
		case qjsbc.OpIsNull:
			fc.c.localGet(s[d-1])
			fc.c.u64Const(rtabi.JSNull)
			fc.c.op(opI64Eq)
		case qjsbc.OpIsUndefinedOrNull:
			fc.c.localGet(s[d-1])
			fc.c.u64Const(rtabi.JSUndefined)
			fc.c.op(opI64Eq)
			fc.c.localGet(s[d-1])
			fc.c.u64Const(rtabi.JSNull)
			fc.c.op(opI64Eq)
			fc.c.op(opI32Or)
		}

		fc.c.localSet(fc.tmpI0)
		fc.emitFreeIfRC(s[d-1])
		fc.c.localGet(fc.tmpI0)
		fc.emitBoxBool()
		fc.c.localSet(s[d-1])
	case qjsbc.OpLnot:
		if em.curBorrow.kind != inlineBorrowNone && em.isVirtualTruthyAt(em.curInstIdx) {
			fc.c.u64Const(rtabi.JSFalse)
			fc.c.localSet(s[d-1])

			return
		}

		em.ensureSlotBoxed(d - 1)
		em.emitToBoolInline(s[d-1])
		fc.c.op(opI32Eqz)
		fc.c.localSet(fc.tmpI0)
		fc.emitFreeIfRC(s[d-1])
		fc.c.localGet(fc.tmpI0)
		fc.emitBoxBool()
		fc.c.localSet(s[d-1])
	case qjsbc.OpNot:
		em.ensureSlotBoxed(d - 1)
		em.emitToInt32Inline(s[d-1])
		fc.c.i32Const(-1)
		fc.c.op(opI32Xor)
		fc.c.op(opI64ExtendI32U)
		fc.c.localSet(s[d-1])
	case qjsbc.OpPlus:
		if em.slotIsF64[d-1] {
			return
		}

		em.emitUnboxNumberInline(s[d-1])
		fc.c.localSet(em.stackF64[d-1])
		em.clearSlot(s[d-1])
		em.slotIsF64[d-1] = true
	case qjsbc.OpNeg:
		if em.slotIsF64[d-1] {
			fc.c.localGet(em.stackF64[d-1])
			fc.c.op(opF64Neg)
			fc.c.localSet(em.stackF64[d-1])

			return
		}

		em.emitUnboxNumberInline(s[d-1])
		fc.c.op(opF64Neg)
		fc.c.localSet(em.stackF64[d-1])
		em.clearSlot(s[d-1])
		em.slotIsF64[d-1] = true
	case qjsbc.OpTypeof:
		em.emitInlineTypeof(ci)
	case qjsbc.OpInc, qjsbc.OpDec:
		em.ensureSlotBoxed(d - 1)
		em.emitInlineIncDec(s[d-1], s[d-1], ci.inst.Op == qjsbc.OpInc)
	case qjsbc.OpPostInc, qjsbc.OpPostDec:
		em.ensureSlotBoxed(d - 1)
		em.emitInlinePostIncDec(s[d-1], s[d], ci.inst.Op == qjsbc.OpPostInc)
	case qjsbc.OpIncLoc, qjsbc.OpDecLoc:
		idx := int(ci.inst.A)
		em.emitInlineIncDec(em.vars[idx], em.vars[idx], ci.inst.Op == qjsbc.OpIncLoc)
	case qjsbc.OpAddLoc:
		em.ensureSlotBoxed(d - 1)

		idx := int(ci.inst.A)
		em.emitInlineAddLoc(em.vars[idx], s[d-1])
		em.clearSlot(s[d-1])
	}
}

func (em *inlineEmitter) emitInlineTypeof(ci *cfgInst) {
	fc := em.fc
	d := ci.depth
	top := em.stack[d-1]
	fc.mod.needMemory = true

	if em.slotIsF64[d-1] {
		em.slotIsF64[d-1] = false

		fc.emitLoadPredefAtomStringConst(fc.abi.AtomNumber)
		fc.c.localSet(top)

		return
	}

	fc.c.block(tVoid) // $done
	em.pushFrame(ctrlBlock, -1)
	fc.c.block(tVoid) // $slow_abort (label 1 from inside $have_atom)
	em.pushFrame(ctrlBlock, -1)
	fc.c.block(tI32) // $have_atom (label 0)

	fc.emitTypeofInlineDispatch(top)

	fc.c.br(1) // -> $slow_abort
	fc.c.end() // $have_atom: leaves predefined JSAtom i32 on stack

	fc.emitLoadPredefAtomStringDynamic()
	fc.c.localSet(top)
	fc.c.br(1) // -> $done

	em.popFrame()
	fc.c.end() // $slow_abort
	fc.c.br(em.frameDepth(ctrlInlineAbort, -1))

	em.popFrame()
	fc.c.end() // $done
}

func (em *inlineEmitter) emitInlineIncDec(srcLocal, dstLocal uint32, isInc bool) {
	fc := em.fc

	// Fast int32 path (avoids f64 conversion/reboxing on counters).
	fc.c.block(tVoid)
	em.pushFrame(ctrlBlock, -1)

	fc.c.localGet(srcLocal)
	fc.c.u64Const(1 << 32)
	fc.c.op(opI64LtU)
	fc.c.ifOpen(tVoid)
	fc.c.localGet(srcLocal)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(fc.tmpI0)

	if isInc {
		fc.c.i32Const(0x7FFFFFFF)
	} else {
		fc.c.i32Const(-0x80000000)
	}

	fc.c.op(opI32Ne)
	fc.c.ifOpen(tVoid)
	fc.c.localGet(fc.tmpI0)
	fc.c.i32Const(1)

	if isInc {
		fc.c.op(opI32Add)
	} else {
		fc.c.op(opI32Sub)
	}

	fc.c.op(opI64ExtendI32U)
	fc.c.localSet(dstLocal)
	fc.c.br(2)
	fc.c.end()
	fc.c.end()

	em.emitUnboxNumberInline(srcLocal)
	fc.c.f64Const(1)

	if isInc {
		fc.c.op(opF64Add)
	} else {
		fc.c.op(opF64Sub)
	}

	fc.c.localSet(fc.tmpF0)
	fc.emitBoxNumberF64(fc.tmpF0)
	fc.c.localSet(dstLocal)

	em.popFrame()
	fc.c.end()
}

func (em *inlineEmitter) emitInlinePostIncDec(oldDst, newDst uint32, isInc bool) {
	fc := em.fc

	fc.c.block(tVoid)
	em.pushFrame(ctrlBlock, -1)

	fc.c.localGet(oldDst)
	fc.c.u64Const(1 << 32)
	fc.c.op(opI64LtU)
	fc.c.ifOpen(tVoid)
	fc.c.localGet(oldDst)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(fc.tmpI0)

	if isInc {
		fc.c.i32Const(0x7FFFFFFF)
	} else {
		fc.c.i32Const(-0x80000000)
	}

	fc.c.op(opI32Ne)
	fc.c.ifOpen(tVoid)
	fc.c.localGet(fc.tmpI0)
	fc.c.i32Const(1)

	if isInc {
		fc.c.op(opI32Add)
	} else {
		fc.c.op(opI32Sub)
	}

	fc.c.op(opI64ExtendI32U)
	fc.c.localSet(newDst)
	fc.c.br(2)
	fc.c.end()
	fc.c.end()

	em.emitUnboxNumberInline(oldDst)
	fc.c.localTee(fc.tmpF0)
	fc.c.f64Const(1)

	if isInc {
		fc.c.op(opF64Add)
	} else {
		fc.c.op(opF64Sub)
	}

	fc.c.localSet(fc.tmpF1)
	fc.emitBoxNumberF64(fc.tmpF0)
	fc.c.localSet(oldDst)
	fc.emitBoxNumberF64(fc.tmpF1)
	fc.c.localSet(newDst)

	em.popFrame()
	fc.c.end()
}

func (em *inlineEmitter) emitInlineAddLoc(locLocal, rhsLocal uint32) {
	fc := em.fc

	fc.c.block(tVoid)
	em.pushFrame(ctrlBlock, -1)

	fc.c.localGet(locLocal)
	fc.c.localGet(rhsLocal)
	fc.c.op(opI64Or)
	fc.c.u64Const(1 << 32)
	fc.c.op(opI64LtU)
	fc.c.ifOpen(tVoid)
	fc.c.localGet(locLocal)
	fc.c.op(opI32WrapI64)
	fc.c.op(opI64ExtendI32S)
	fc.c.localGet(rhsLocal)
	fc.c.op(opI32WrapI64)
	fc.c.op(opI64ExtendI32S)
	fc.c.op(opI64Add)
	fc.c.localTee(fc.tmpRes)
	fc.c.localGet(fc.tmpRes)
	fc.c.op(opI32WrapI64)
	fc.c.op(opI64ExtendI32S)
	fc.c.op(opI64Eq)
	fc.c.ifOpen(tVoid)
	fc.c.localGet(fc.tmpRes)
	fc.c.op(opI32WrapI64)
	fc.c.op(opI64ExtendI32U)
	fc.c.localSet(locLocal)
	fc.c.br(2)
	fc.c.end()
	fc.c.end()

	em.emitUnboxNumberInline(locLocal)
	fc.c.localSet(fc.tmpF0)
	em.emitUnboxNumberInline(rhsLocal)
	fc.c.localGet(fc.tmpF0)
	fc.c.op(opF64Add)
	fc.c.localSet(fc.tmpF0)
	fc.emitBoxNumberF64(fc.tmpF0)
	fc.c.localSet(locLocal)

	em.popFrame()
	fc.c.end()
}

func (em *inlineEmitter) emitInlineInstanceof(ci *cfgInst) {
	fc := em.fc
	d := ci.depth
	s := em.stack
	abort := em.frameDepth(ctrlInlineAbort, -1)
	borrowed := em.curBorrow.kind != inlineBorrowNone

	if !borrowed {
		em.ensureSlotBoxed(d - 2)
	}

	em.ensureSlotBoxed(d - 1)

	var fb SpecFieldFeedback
	if em.prep.target.CalleeFeedback != nil && ci.icIndex >= 0 {
		fb = em.prep.target.CalleeFeedback.Fields[ci.icIndex]
	}

	if fb.ShapeID == 0 || fb.ShapeID == 0xFFFFFFFF {
		fc.c.br(abort)

		return
	}

	lhsSlot := s[d-2]
	rhsSlot := s[d-1]
	aReg := em.borrowReadReg(lhsSlot)

	// ES2023 RHS guard FIRST (preserves TypeError on non-callable RHS or non-object .prototype).
	fc.emitInstanceofRHSHeaderCheck(rhsSlot, abort)
	fc.c.i32Const(int32(fb.ShapeID))
	fc.c.op(opI32Ne)
	fc.c.brIf(abort)

	fc.c.localGet(fc.fnRT)
	fc.c.mem(opI32Load, 2, fc.abi.OffRTProtoEpoch)
	fc.c.i32Const(int32(fb.ProtoEpoch))
	fc.c.op(opI32Ne)
	fc.c.brIf(abort)

	// Dynamically load rhs.prototype (writable property!).
	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
	fc.c.mem(opI64Load, 3, fb.SlotOffset+fc.abi.OffPropValue)
	fc.c.localTee(fc.tmpRes)
	fc.c.u64Const(rtabi.ObjectTagThreshold)
	fc.c.op(opI64LtU)
	fc.c.brIf(abort)

	fc.c.localGet(fc.tmpRes)
	fc.c.op(opI32WrapI64)
	fc.c.localSet(fc.tmpI1) // protoPtr

	// Primitive LHS fast path -> JSFalse.
	fc.c.localGet(aReg)
	fc.c.u64Const(rtabi.ObjectTagThreshold)
	fc.c.op(opI64LtU)
	fc.c.ifOpen(tVoid)
	em.pushFrame(ctrlIf, -1)

	if !borrowed {
		fc.emitFreeIfRC(lhsSlot)
	}

	fc.emitFreeKnownRC(rhsSlot, 0, false)
	fc.c.u64Const(rtabi.JSFalse)
	fc.c.localSet(lhsSlot)
	em.clearSlot(rhsSlot)

	fc.c.elseOp()

	// Object LHS: walk prototype chain inline up to instanceofMaxInlineHops.
	fc.emitInstanceofProtoWalk(aReg, em.frameDepth(ctrlInlineAbort, -1))
	fc.c.localSet(fc.tmpRes)

	if !borrowed {
		fc.emitFreeKnownRC(lhsSlot, 0, false)
	}

	fc.emitFreeKnownRC(rhsSlot, 0, false)
	fc.c.localGet(fc.tmpRes)
	fc.c.localSet(lhsSlot)
	em.clearSlot(rhsSlot)

	em.popFrame()
	fc.c.end()
}

func (em *inlineEmitter) emitCmpOp(ci *cfgInst) {
	switch ci.inst.Op {
	case qjsbc.OpLt, qjsbc.OpLte, qjsbc.OpGt, qjsbc.OpGte:
		em.emitInlineRelCmp(ci)
	case qjsbc.OpEq, qjsbc.OpNeq, qjsbc.OpStrictEq, qjsbc.OpStrictNeq:
		em.emitInlineEqCmp(ci)
	}
}

func (em *inlineEmitter) emitInlineRelCmp(ci *cfgInst) {
	fc := em.fc
	d := ci.depth
	s := em.stack
	op := ci.inst.Op

	// Unboxed f64 fast path: direct f64 compare with zero int32/boxing overhead.
	if em.slotIsF64[d-2] || em.slotIsF64[d-1] {
		em.emitPushSlotAsF64(d - 2)
		fc.c.localSet(fc.tmpF0)
		em.emitPushSlotAsF64(d - 1)
		fc.c.localSet(fc.tmpF1)

		fc.c.localGet(fc.tmpF0)
		fc.c.localGet(fc.tmpF1)
		fc.emitFloatCmpOp(op)

		fc.emitBoxBool()
		fc.c.localSet(s[d-2])

		if !em.slotIsF64[d-1] {
			em.clearSlot(s[d-1])
		}

		em.slotIsF64[d-2] = false
		em.slotIsF64[d-1] = false

		return
	}

	fc.c.block(tI32)
	em.pushFrame(ctrlBlock, -1)

	// Fast path: both int32 -> direct signed i32 compare.
	fc.c.localGet(s[d-2])
	fc.c.localGet(s[d-1])
	fc.c.op(opI64Or)
	fc.c.u64Const(1 << 32)
	fc.c.op(opI64LtU)
	fc.c.ifOpen(tVoid)
	fc.c.localGet(s[d-2])
	fc.c.op(opI32WrapI64)
	fc.c.localGet(s[d-1])
	fc.c.op(opI32WrapI64)
	fc.emitIntRelOp(op)
	fc.c.br(1)
	fc.c.end()

	em.emitUnboxNumberInline(s[d-2])
	fc.c.localSet(fc.tmpF0)
	em.emitUnboxNumberInline(s[d-1])
	fc.c.localSet(fc.tmpF1)

	fc.c.localGet(fc.tmpF0)
	fc.c.localGet(fc.tmpF1)
	fc.emitFloatCmpOp(op)

	em.popFrame()
	fc.c.end()

	fc.emitBoxBool()
	fc.c.localSet(s[d-2])
	em.clearSlot(s[d-1])
}

func (em *inlineEmitter) emitInlineEqCmp(ci *cfgInst) {
	fc := em.fc
	d := ci.depth
	s := em.stack
	op := ci.inst.Op
	isNeq := op == qjsbc.OpNeq || op == qjsbc.OpStrictNeq

	em.ensureSlotBoxed(d - 2)
	em.ensureSlotBoxed(d - 1)

	a := s[d-2]
	b := s[d-1]

	fc.c.block(tI32) // $eq_done: result = 0 or 1 (final boolean for op)
	em.pushFrame(ctrlBlock, -1)

	// Fast path 1: both int32.
	fc.c.localGet(a)
	fc.c.localGet(b)
	fc.c.op(opI64Or)
	fc.c.u64Const(1 << 32)
	fc.c.op(opI64LtU)
	fc.c.ifOpen(tVoid)
	fc.c.localGet(a)
	fc.c.localGet(b)

	if isNeq {
		fc.c.op(opI64Ne)
	} else {
		fc.c.op(opI64Eq)
	}

	fc.c.br(1)
	fc.c.end()

	// Fast paths 2-3: shared object identity, null/undefined, and string equality.
	fc.emitEqObjAndNullishFast(a, b, true, true, op, 0)
	fc.emitEqStringFast(a, b, true, true, op, em.frameDepth(ctrlInlineAbort, -1), 0)

	// Fast path 4: both JS_TAG_BOOL -> value identity.
	fc.c.localGet(a)
	fc.c.i64Const(32)
	fc.c.op(opI64ShrU)
	fc.c.u64Const(uint64(rtabi.TagBool))
	fc.c.op(opI64Eq)
	fc.c.localGet(b)
	fc.c.i64Const(32)
	fc.c.op(opI64ShrU)
	fc.c.u64Const(uint64(rtabi.TagBool))
	fc.c.op(opI64Eq)
	fc.c.op(opI32And)
	fc.c.ifOpen(tVoid)
	fc.c.localGet(a)
	fc.c.localGet(b)

	if isNeq {
		fc.c.op(opI64Ne)
	} else {
		fc.c.op(opI64Eq)
	}

	fc.c.br(1)
	fc.c.end()

	// Fast path 5: both numbers (int32 or float64) -> direct f64 eq/ne.
	em.emitUnboxNumberInline(a)
	fc.c.localSet(fc.tmpF0)
	em.emitUnboxNumberInline(b)
	fc.c.localGet(fc.tmpF0)
	fc.emitFloatCmpOp(op)

	em.popFrame()
	fc.c.end() // $eq_done

	fc.c.localSet(fc.tmpI0)
	fc.emitFreeIfRC(a)
	fc.emitFreeIfRC(b)
	fc.c.localGet(fc.tmpI0)
	fc.emitBoxBool()
	fc.c.localSet(a)
	em.clearSlot(b)
}

func (em *inlineEmitter) emitReturnOp(ci *cfgInst) {
	fc := em.fc
	d := ci.depth
	s := em.stack

	if em.vobjOut != nil {
		// Virtual-object producer: result fields are already in vobjFields[vobjOut.id].
		fc.c.u64Const(rtabi.JSUndefined)
		fc.c.localSet(fc.tmpRes)

		for k := range d {
			if !em.slotIsF64[k] {
				fc.emitFreeIfRC(s[k])
				em.clearSlot(s[k])
			}
		}

		em.emitFreeVars()
		fc.c.br(em.frameDepth(ctrlInlineExit, -1))

		return
	}

	if ci.inst.Op == qjsbc.OpReturn {
		if em.slotIsF64[d-1] {
			fc.emitBoxNumberF64(em.stackF64[d-1])
			fc.c.localSet(fc.tmpRes)

			em.slotIsF64[d-1] = false
		} else {
			fc.c.localGet(s[d-1])
			fc.c.localSet(fc.tmpRes)
			em.clearSlot(s[d-1])
		}

		for k := range d - 1 {
			if !em.slotIsF64[k] {
				fc.emitFreeIfRC(s[k])
				em.clearSlot(s[k])
			}
		}
	} else {
		fc.c.u64Const(rtabi.JSUndefined)
		fc.c.localSet(fc.tmpRes)

		for k := range d {
			if !em.slotIsF64[k] {
				fc.emitFreeIfRC(s[k])
				em.clearSlot(s[k])
			}
		}
	}

	em.emitFreeVars()
	fc.c.br(em.frameDepth(ctrlInlineExit, -1))
}
