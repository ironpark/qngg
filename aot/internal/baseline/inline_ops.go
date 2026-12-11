package baseline

import (
	"sync/atomic"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmmod"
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
	em.fc.c.U64Const(rtabi.JSUndefined)
	em.fc.c.LocalSet(slot)
}

func (em *inlineEmitter) emitStackAndLocalOp(ci *cfgInst) {
	fc := em.fc
	in := ci.inst
	d := ci.depth
	s := em.stack

	switch in.Op {
	case qjsbc.OpPushI32:
		fc.c.U64Const(rtabi.BoxInt32(in.A))
		fc.c.LocalSet(s[d])
	case qjsbc.OpPushConst:
		em.emitPushConstOp(ci)
	case qjsbc.OpPushEmptyString:
		fc.mod.NeedMemory = true
		fc.emitLoadPredefAtomStringConst(rtabi.AtomEmptyString)
		fc.c.LocalSet(s[d])
	case qjsbc.OpPushAtomValue:
		fc.mod.NeedMemory = true
		fc.emitLoadPredefAtomStringConst(uint32(in.Atom))
		fc.c.LocalSet(s[d])
	case qjsbc.OpUndefined:
		fc.c.U64Const(rtabi.JSUndefined)
		fc.c.LocalSet(s[d])
	case qjsbc.OpNull:
		fc.c.U64Const(rtabi.JSNull)
		fc.c.LocalSet(s[d])
	case qjsbc.OpPushFalse:
		fc.c.U64Const(rtabi.JSFalse)
		fc.c.LocalSet(s[d])
	case qjsbc.OpPushTrue:
		fc.c.U64Const(rtabi.JSTrue)
		fc.c.LocalSet(s[d])
	case qjsbc.OpPushThis:
		fc.c.LocalGet(em.thisReg)
		fc.c.LocalSet(s[d])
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

		fc.c.LocalGet(s[d-1])
		fc.c.LocalSet(fc.tmpA)
		fc.emitDupIfRC(fc.tmpA)
		fc.emitReplaceLocal(em.argRegs[idx], fc.tmpA)
	case qjsbc.OpGetLoc:
		if int(in.A) == em.prep.thisLoc {
			fc.c.LocalGet(em.thisReg)
		} else {
			fc.c.LocalGet(em.vars[int(in.A)])
		}

		fc.c.LocalSet(s[d])
		fc.emitDupIfRC(s[d])
	case qjsbc.OpPutLoc:
		em.ensureSlotBoxed(d - 1)

		idx := int(in.A)
		fc.emitReplaceLocal(em.vars[idx], s[d-1])
		em.clearSlot(s[d-1])
	case qjsbc.OpSetLoc:
		em.ensureSlotBoxed(d - 1)

		idx := int(in.A)

		fc.c.LocalGet(s[d-1])
		fc.c.LocalSet(fc.tmpA)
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
		fc.c.F64Const(c.Num)
		fc.c.LocalSet(em.stackF64[d])
		em.slotIsF64[d] = true

		return
	}

	switch c.Kind {
	case qjsbc.ConstInt32:
		fc.c.U64Const(rtabi.BoxInt32(c.Int))
	case qjsbc.ConstFloat64:
		fc.c.U64Const(rtabi.BoxFloat64(c.Num))
	case qjsbc.ConstBool:
		if c.Bool {
			fc.c.U64Const(rtabi.JSTrue)
		} else {
			fc.c.U64Const(rtabi.JSFalse)
		}
	case qjsbc.ConstNull:
		fc.c.U64Const(rtabi.JSNull)
	default:
		fc.c.U64Const(rtabi.JSUndefined)
	}

	fc.c.LocalSet(em.stack[d])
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
		fc.c.LocalSet(em.stackF64[d])
		em.slotIsF64[d] = true

		return
	}

	fc.c.LocalGet(em.argRegs[argIdx])
	fc.c.LocalSet(em.stack[d])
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
		fc.c.LocalGet(s[d-1])
		fc.c.LocalSet(s[d-2])
		em.clearSlot(s[d-1])
	case qjsbc.OpDup:
		em.ensureSlotBoxed(d - 1)
		fc.c.LocalGet(s[d-1])
		fc.c.LocalSet(s[d])
		fc.emitDupIfRC(s[d])
	case qjsbc.OpDup1:
		em.ensureSlotBoxed(d - 2)
		em.ensureSlotBoxed(d - 1)
		fc.c.LocalGet(s[d-1])
		fc.c.LocalSet(s[d])
		fc.c.LocalGet(s[d-2])
		fc.c.LocalSet(s[d-1])
		fc.emitDupIfRC(s[d-1])
	case qjsbc.OpSwap:
		em.ensureSlotBoxed(d - 2)
		em.ensureSlotBoxed(d - 1)
		fc.c.LocalGet(s[d-2])
		fc.c.LocalSet(fc.tmpA)
		fc.c.LocalGet(s[d-1])
		fc.c.LocalSet(s[d-2])
		fc.c.LocalGet(fc.tmpA)
		fc.c.LocalSet(s[d-1])
	case qjsbc.OpInsert2:
		em.ensureSlotBoxed(d - 2)
		em.ensureSlotBoxed(d - 1)
		fc.c.LocalGet(s[d-1])
		fc.c.LocalSet(fc.tmpA)
		fc.emitDupIfRC(fc.tmpA)
		fc.c.LocalGet(s[d-1])
		fc.c.LocalSet(s[d])
		fc.c.LocalGet(s[d-2])
		fc.c.LocalSet(s[d-1])
		fc.c.LocalGet(fc.tmpA)
		fc.c.LocalSet(s[d-2])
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
		fc.c.LocalSet(em.stackF64[dstSlot])
		em.slotIsF64[dstSlot] = true
		em.clearSlot(em.stack[dstSlot])

		return
	}

	fc.emitDupIfRC(rawLocal)
	fc.c.LocalGet(rawLocal)
	fc.c.LocalSet(em.stack[dstSlot])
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
	fc.c.LocalGet(valSlot)
	fc.c.LocalSet(fieldLocal)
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
		if arms := em.polyOwnFields(ci); arms != nil {
			em.emitInlinePolyGetField(ci, arms, keepObj, borrowed)

			return
		}

		fc.c.Br(abort)

		return
	}

	objSlot := s[d-1]
	readReg := em.borrowReadReg(objSlot)

	if em.tryEmitPreGuardedGetField(ci, fb, keepObj) {
		return
	}

	fc.c.LocalGet(readReg)
	fc.c.U64Const(rtabi.ObjectTagThreshold)
	fc.c.Op(opI64LtU)
	fc.c.BrIf(abort)

	fc.c.LocalGet(readReg)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalTee(fc.tmpPtr)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjShape)
	fc.c.Mem(opI32Load, 2, fc.abi.OffShapeID)
	fc.c.I32Const(int32(fb.ShapeID))
	fc.c.Op(opI32Ne)
	fc.c.BrIf(abort)

	if fb.HolderPtr == 0 {
		fc.c.LocalGet(fc.tmpPtr)
		fc.c.Mem(opI32Load, 2, fc.abi.OffObjProp)

		// Cache arg->prop and record verified shape for subsequent accesses to
		// the same read-only arg in this basic block (eliminates redundant guards!).
		if em.curBorrow.kind == inlineBorrowArg && em.curBorrow.argIdx < len(em.blockArgShape) {
			fc.c.LocalTee(em.argProp[em.curBorrow.argIdx])
			em.blockArgShape[em.curBorrow.argIdx] = fb.ShapeID
		}

		fc.c.Mem(opI64Load, 3, fb.SlotOffset+fc.abi.OffPropValue)
	} else {
		fc.emitEpochGuard(protoLookupGuard(
			fb.EpochCell, fb.ProtoEpoch, readReg, em.prep.target.CalleeBC, ci.inst.PC, fb.HolderPtr, fb.SlotOffset,
		), abort)

		fc.c.I32Const(int32(fb.HolderPtr))
		fc.c.Mem(opI32Load, 2, fc.abi.OffObjProp)
		fc.c.Mem(opI64Load, 3, fb.SlotOffset+fc.abi.OffPropValue)
	}

	fc.c.LocalSet(fc.tmpRes)

	if keepObj {
		fc.emitDupIfRC(fc.tmpRes)
		fc.c.LocalGet(fc.tmpRes)
		fc.c.LocalSet(s[d])

		return
	}

	unboxF64 := em.shouldUnboxFieldToF64(ci, fb, false, false)

	if unboxF64 {
		// Validate numeric BEFORE freeing non-borrowed receiver so abort stays balanced.
		em.emitUnboxNumberInline(fc.tmpRes)
		fc.c.LocalSet(em.stackF64[d-1])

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

	fc.c.LocalGet(fc.tmpRes)
	fc.c.LocalSet(objSlot)
}

// polyOwnFields returns the 2..4 (shape, own slot) arms the callee's IC saw
// for the field load ci, or nil.
func (em *inlineEmitter) polyOwnFields(ci *cfgInst) []SpecFieldFeedback {
	cfb := em.prep.target.CalleeFeedback
	if cfb == nil || ci.icIndex < 0 {
		return nil
	}

	arms := cfb.PolyFields[ci.icIndex]
	if len(arms) < 2 || len(arms) > 4 {
		return nil
	}

	return arms
}

// emitInlinePolyGetField loads an own data property of a receiver of one of
// the arms' shapes, and aborts the inlined body for any other receiver.
func (em *inlineEmitter) emitInlinePolyGetField(ci *cfgInst, arms []SpecFieldFeedback, keepObj, borrowed bool) {
	fc := em.fc
	d := ci.depth
	s := em.stack
	objSlot := s[d-1]
	readReg := em.borrowReadReg(objSlot)
	abort := em.frameDepth(ctrlInlineAbort, -1)

	fc.c.LocalGet(readReg)
	fc.c.U64Const(rtabi.ObjectTagThreshold)
	fc.c.Op(opI64LtU)
	fc.c.BrIf(abort)

	fc.c.LocalGet(readReg)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalTee(fc.tmpPtr)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjShape)
	fc.c.Mem(opI32Load, 2, fc.abi.OffShapeID)
	fc.c.LocalSet(fc.tmpI0)

	sameSlot := true
	for _, a := range arms[1:] {
		sameSlot = sameSlot && a.SlotOffset == arms[0].SlotOffset
	}

	fc.c.Block(tVoid) // $found
	em.pushFrame(ctrlBlock, -1)

	for _, a := range arms {
		fc.c.LocalGet(fc.tmpI0)
		fc.c.I32Const(int32(a.ShapeID))
		fc.c.Op(opI32Eq)

		if sameSlot {
			fc.c.BrIf(0)

			continue
		}

		fc.c.If(tVoid)
		fc.c.I32Const(int32(a.SlotOffset))
		fc.c.LocalSet(fc.tmpI1)
		fc.c.Br(1)
		fc.c.End()
	}

	fc.c.Br(em.frameDepth(ctrlInlineAbort, -1))
	em.popFrame()
	fc.c.End() // $found

	fc.c.LocalGet(fc.tmpPtr)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjProp)

	if sameSlot {
		fc.c.Mem(opI64Load, 3, arms[0].SlotOffset+fc.abi.OffPropValue)
	} else {
		fc.c.LocalGet(fc.tmpI1)
		fc.c.Op(opI32Add)
		fc.c.Mem(opI64Load, 3, fc.abi.OffPropValue)
	}

	fc.c.LocalSet(fc.tmpRes)
	fc.emitDupIfRC(fc.tmpRes)

	if keepObj {
		fc.c.LocalGet(fc.tmpRes)
		fc.c.LocalSet(s[d])

		return
	}

	if !borrowed {
		fc.emitFreeKnownObj(objSlot, fc.tmpPtr)
	}

	fc.c.LocalGet(fc.tmpRes)
	fc.c.LocalSet(objSlot)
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
		fc.c.LocalGet(em.thisProp)
	case em.curBorrow.kind == inlineBorrowArg &&
		em.curBorrow.argIdx < len(em.blockArgShape) &&
		em.blockArgShape[em.curBorrow.argIdx] == fb.ShapeID:
		fc.c.LocalGet(em.argProp[em.curBorrow.argIdx])
	case em.curBorrow.kind == inlineBorrowFresh &&
		em.prep.freshObj != nil &&
		fb.ShapeID == em.prep.freshObj.shapeID:
		fc.c.LocalGet(em.freshProp)
	default:
		return false
	}

	fc.c.Mem(opI64Load, 3, fb.SlotOffset+fc.abi.OffPropValue)
	fc.c.LocalSet(fc.tmpRes)

	if keepObj {
		fc.emitDupIfRC(fc.tmpRes)
		fc.c.LocalGet(fc.tmpRes)
		fc.c.LocalSet(em.stack[ci.depth])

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
		fc.c.LocalGet(em.freshProp)
		fc.c.LocalSet(fc.tmpI1)
	case em.curBorrow.kind == inlineBorrowThis && em.prep.putPreGuarded[em.curInstIdx]:
		fc.c.LocalGet(em.thisProp)
		fc.c.LocalSet(fc.tmpI1)
	case em.curBorrow.kind == inlineBorrowArg &&
		em.curBorrow.argIdx < len(em.blockArgShape) &&
		em.blockArgShape[em.curBorrow.argIdx] == fb.ShapeID:
		fc.c.LocalGet(em.argProp[em.curBorrow.argIdx])
		fc.c.LocalSet(fc.tmpI1)
	case em.prep.putPreGuarded[em.curInstIdx]:
		fc.c.LocalGet(em.borrowReadReg(objSlot))
		fc.c.Op(opI32WrapI64)
		fc.c.LocalTee(fc.tmpPtr)
		fc.c.Mem(opI32Load, 2, fc.abi.OffObjProp)
		fc.c.LocalSet(fc.tmpI1)
	default:
		// First mutation in callee on an arbitrary receiver: guard object tag
		// and shape_id before performing the store; abort cleanly on mismatch.
		abort := em.frameDepth(ctrlInlineAbort, -1)
		readReg := em.borrowReadReg(objSlot)

		fc.c.LocalGet(readReg)
		fc.c.U64Const(rtabi.ObjectTagThreshold)
		fc.c.Op(opI64LtU)
		fc.c.BrIf(abort)

		fc.c.LocalGet(readReg)
		fc.c.Op(opI32WrapI64)
		fc.c.LocalTee(fc.tmpPtr)
		fc.c.Mem(opI32Load, 2, fc.abi.OffObjShape)
		fc.c.Mem(opI32Load, 2, fc.abi.OffShapeID)
		fc.c.I32Const(int32(fb.ShapeID))
		fc.c.Op(opI32Ne)
		fc.c.BrIf(abort)

		fc.c.LocalGet(fc.tmpPtr)
		fc.c.Mem(opI32Load, 2, fc.abi.OffObjProp)
		fc.c.LocalSet(fc.tmpI1)

		if em.curBorrow.kind == inlineBorrowArg && em.curBorrow.argIdx < len(em.blockArgShape) {
			fc.c.LocalGet(fc.tmpI1)
			fc.c.LocalSet(em.argProp[em.curBorrow.argIdx])
			em.blockArgShape[em.curBorrow.argIdx] = fb.ShapeID
		}
	}

	fc.c.LocalGet(fc.tmpI1)
	fc.c.Mem(opI64Load, 3, fb.SlotOffset+fc.abi.OffPropValue)
	fc.c.LocalSet(fc.tmpOld)

	fc.c.LocalGet(fc.tmpI1)
	fc.c.LocalGet(valSlot)
	fc.c.Mem(opI64Store, 3, fb.SlotOffset+fc.abi.OffPropValue)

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

	fc.c.Block(tVoid) // $len_done
	em.pushFrame(ctrlBlock, -1)

	own, hasOwn := em.ownLengthFeedback(ci)
	if !hasOwn {
		abort := em.frameDepth(ctrlInlineAbort, -1)
		fc.emitGetLengthFastPaths(readReg, objSlot, borrowed, abort, 0)

		em.popFrame()
		fc.c.End() // $len_done

		return
	}

	fc.c.Block(tVoid) // $len_own
	em.pushFrame(ctrlBlock, -1)
	fc.emitGetLengthFastPaths(readReg, objSlot, borrowed, 0, 1)
	em.popFrame()
	fc.c.End() // $len_own

	// Neither a fast array nor a string: an object of the one shape the
	// callee's IC saw, with an own data property `length` (esprima's
	// Scanner, for one). Any other receiver aborts the inlined body.
	abort := em.frameDepth(ctrlInlineAbort, -1)

	fc.c.LocalGet(readReg)
	fc.c.U64Const(rtabi.ObjectTagThreshold)
	fc.c.Op(opI64LtU)
	fc.c.BrIf(abort)

	fc.c.LocalGet(readReg)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalTee(fc.tmpPtr)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjShape)
	fc.c.Mem(opI32Load, 2, fc.abi.OffShapeID)
	fc.c.I32Const(int32(own.ShapeID))
	fc.c.Op(opI32Ne)
	fc.c.BrIf(abort)

	fc.c.LocalGet(fc.tmpPtr)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjProp)
	fc.c.Mem(opI64Load, 3, own.SlotOffset+fc.abi.OffPropValue)
	fc.c.LocalSet(fc.tmpRes)
	fc.emitDupIfRC(fc.tmpRes)

	if !borrowed {
		fc.emitFreeKnownObj(objSlot, fc.tmpPtr)
	}

	fc.c.LocalGet(fc.tmpRes)
	fc.c.LocalSet(objSlot)

	em.popFrame()
	fc.c.End() // $len_done

	inlineOwnLengthCount.Add(1)
}

var inlineOwnLengthCount atomic.Int64

// InlineOwnLengthSites returns the cumulative number of get_length sites in
// inlined bodies compiled with an own-property path (a test diagnostic).
func InlineOwnLengthSites() int64 { return inlineOwnLengthCount.Load() }

// ownLengthFeedback returns the callee feedback of the OpGetLength ci when
// its IC saw a single object shape with an own `length` data property.
func (em *inlineEmitter) ownLengthFeedback(ci *cfgInst) (SpecFieldFeedback, bool) {
	cfb := em.prep.target.CalleeFeedback
	if cfb == nil || ci.icIndex < 0 {
		return SpecFieldFeedback{}, false
	}

	f, ok := cfb.LengthFields[ci.icIndex]
	if !ok || f.HolderPtr != 0 || f.ShapeID == 0 || f.ShapeID >= rtabi.StringICShapeID {
		return SpecFieldFeedback{}, false
	}

	return f, true
}

func (em *inlineEmitter) emitInlineGetArrayEl(ci *cfgInst) {
	fc := em.fc
	d := ci.depth
	s := em.stack
	borrowed := em.curBorrow.kind != inlineBorrowNone

	if !borrowed {
		em.ensureSlotBoxed(d - 2)
	}

	em.ensureSlotBoxed(d - 1)

	objSlot := s[d-2]
	keySlot := s[d-1]
	readReg := em.borrowReadReg(objSlot)

	// An int key indexes a fast array below; any other key leaves the
	// lookup to qjs_rt_get_str_el, which answers for a string key on a chain
	// of ordinary objects holding data properties (dictionary reads such as
	// babel's `this.bindings[name]`) and aborts the inlined body otherwise.
	fc.c.LocalGet(keySlot)
	fc.c.U64Const(1 << 32)
	fc.c.Op(opI64GeU)
	fc.c.If(tVoid)
	em.pushFrame(ctrlIf, -1)
	em.emitInlineGetStrEl(readReg, objSlot, keySlot, borrowed)
	fc.c.Else()
	em.emitInlineGetIntEl(readReg, objSlot, keySlot, borrowed)
	em.popFrame()
	fc.c.End()

	em.clearSlot(keySlot)
}

func (em *inlineEmitter) emitInlineGetStrEl(readReg, objSlot, keySlot uint32, borrowed bool) {
	fc := em.fc
	abort := em.frameDepth(ctrlInlineAbort, -1)

	fc.mod.UseRT(rtabi.GetStrEl)
	fc.c.LocalGet(paramCtx)
	fc.c.LocalGet(readReg)
	fc.c.LocalGet(keySlot)
	fc.c.CallRT(rtabi.GetStrEl)
	fc.c.LocalTee(fc.tmpRes)
	fc.c.U64Const(rtabi.JSUninitialized)
	fc.c.Op(opI64Eq)
	fc.c.BrIf(abort)

	fc.emitFreeIfRC(keySlot)

	if !borrowed {
		fc.emitFreeIfRC(objSlot)
	}

	fc.c.LocalGet(fc.tmpRes)
	fc.c.LocalSet(objSlot)
}

func (em *inlineEmitter) emitInlineGetIntEl(readReg, objSlot, keySlot uint32, borrowed bool) {
	fc := em.fc
	abort := em.frameDepth(ctrlInlineAbort, -1)

	fc.c.LocalGet(readReg)
	fc.c.U64Const(rtabi.ObjectTagThreshold)
	fc.c.Op(opI64LtU)
	fc.c.BrIf(abort)

	fc.c.LocalGet(readReg)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalTee(fc.tmpPtr)
	fc.c.Mem(opI32Load16U, 1, fc.abi.OffObjClassID)
	fc.c.I32Const(int32(fc.abi.ClassArray))
	fc.c.Op(opI32Ne)
	fc.c.BrIf(abort)

	fc.c.LocalGet(fc.tmpPtr)
	fc.c.Mem(opI32Load8U, 0, fc.abi.OffObjFastArrayByte)
	fc.c.I32Const(int32(fc.abi.MaskObjFastArray))
	fc.c.Op(opI32And)
	fc.c.Op(opI32Eqz)
	fc.c.BrIf(abort)

	fc.c.LocalGet(keySlot)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalTee(fc.tmpI0)
	fc.c.LocalGet(fc.tmpPtr)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjArrayCount)
	fc.c.Op(opI32GeU)
	fc.c.BrIf(abort)

	fc.c.LocalGet(fc.tmpPtr)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjArrayValues)
	fc.c.LocalGet(fc.tmpI0)
	fc.c.I32Const(3)
	fc.c.Op(opI32Shl)
	fc.c.Op(opI32Add)
	fc.c.Mem(opI64Load, 3, 0)
	fc.c.LocalSet(fc.tmpRes)

	fc.emitDupIfRC(fc.tmpRes)

	if !borrowed {
		fc.emitFreeKnownObj(objSlot, fc.tmpPtr)
	}

	fc.c.LocalGet(fc.tmpRes)
	fc.c.LocalSet(objSlot)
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

	fc.mod.NeedMemory = true

	fc.c.LocalGet(readReg)
	fc.c.U64Const(rtabi.ObjectTagThreshold)
	fc.c.Op(opI64LtU)
	fc.c.LocalGet(keySlot)
	fc.c.U64Const(1 << 32)
	fc.c.Op(opI64GeU)
	fc.c.Op(opI32Or)
	fc.c.BrIf(em.frameDepth(ctrlInlineAbort, -1))

	fc.c.LocalGet(readReg)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalTee(fc.tmpPtr)
	fc.c.Mem(opI32Load16U, 1, fc.abi.OffObjClassID)
	fc.c.LocalSet(fc.tmpI1)

	fc.c.LocalGet(keySlot)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalSet(fc.tmpI0)

	fc.c.Block(tVoid) // $put_done
	em.pushFrame(ctrlBlock, -1)

	// Dense JS_CLASS_ARRAY: in-bounds overwrite inline, append via helper.
	fc.c.LocalGet(fc.tmpI1)
	fc.c.I32Const(int32(fc.abi.ClassArray))
	fc.c.Op(opI32Eq)
	fc.c.If(tVoid)
	em.pushFrame(ctrlBlock, -1)

	fc.c.LocalGet(fc.tmpI0)
	fc.c.LocalGet(fc.tmpPtr)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjArrayCount)
	fc.c.Op(opI32LtU)
	fc.c.If(tVoid)
	em.pushFrame(ctrlBlock, -1)

	fc.c.LocalGet(fc.tmpPtr)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjArrayValues)
	fc.c.LocalGet(fc.tmpI0)
	fc.c.I32Const(3)
	fc.c.Op(opI32Shl)
	fc.c.Op(opI32Add)
	fc.c.LocalTee(fc.tmpI1)
	fc.c.Mem(opI64Load, 3, 0)
	fc.c.LocalSet(fc.tmpOld)

	wasmmod.EmitClearNumElemsUnlessNumber(fc.c, fc.abi, fc.tmpPtr, valSlot)

	fc.c.LocalGet(fc.tmpI1)
	fc.c.LocalGet(valSlot)
	fc.c.Mem(opI64Store, 3, 0)

	fc.emitFreeIfRC(fc.tmpOld)
	fc.c.Br(2) // -> $put_done

	em.popFrame()
	fc.c.End()

	fc.mod.UseHelper(wasmmod.HelperArrAppend, func() wasmmod.Func { return wasmmod.BuildArrAppend(fc.abi) })
	fc.c.LocalGet(paramCtx)
	fc.c.LocalGet(fc.tmpPtr)
	fc.c.LocalGet(fc.tmpI0)
	fc.c.LocalGet(valSlot)
	fc.c.CallHelper(wasmmod.HelperArrAppend)
	fc.c.Op(opI32Eqz)
	fc.c.BrIf(em.frameDepth(ctrlInlineAbort, -1))
	fc.c.Br(1) // -> $put_done

	em.popFrame()
	fc.c.End()

	if fc.abi.HasContiguousTypedArrays() {
		// $ta_put stores only numeric (non-RC) values and leaves the
		// TypedArray untouched when it returns 0.
		fc.mod.UseHelper(wasmmod.HelperTAPut, func() wasmmod.Func { return wasmmod.BuildTAPut(fc.abi) })
		fc.c.LocalGet(fc.tmpPtr)
		fc.c.LocalGet(fc.tmpI0)
		fc.c.LocalGet(fc.tmpI1)
		fc.c.LocalGet(valSlot)
		fc.c.CallHelper(wasmmod.HelperTAPut)
		fc.c.BrIf(0) // -> $put_done
	}

	fc.c.Br(em.frameDepth(ctrlInlineAbort, -1))

	em.popFrame()
	fc.c.End() // $put_done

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
				fc.mod.NeedMemory = true
				fc.c.I32Const(int32(gc.CellAddr))
				fc.c.Mem(opI32Load, 2, 0)
				fc.c.Op(opI32Eqz)
				fc.c.BrIf(abort)
			}

			fc.c.U64Const(gc.Value)
			fc.c.LocalSet(em.stack[ci.depth])

			return
		}
	}

	if fb.ShapeID == 0 || fb.ShapeID == 0xFFFFFFFF {
		fc.c.Br(abort)

		return
	}

	fc.c.LocalGet(paramCtx)
	fc.c.Mem(opI32Load, 2, fc.abi.OffCtxGlobalVarObj)
	fc.c.LocalTee(fc.tmpPtr)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjShape)
	fc.c.Mem(opI32Load, 2, fc.abi.OffShapeID)
	fc.c.I32Const(int32(fb.ShapeID))
	fc.c.Op(opI32Ne)
	fc.c.BrIf(abort)

	if fb.HolderPtr == 0 {
		fc.c.LocalGet(paramCtx)
		fc.c.Mem(opI32Load, 2, fc.abi.OffCtxGlobalObj)
		fc.c.LocalTee(fc.tmpPtr)
		fc.c.Mem(opI32Load, 2, fc.abi.OffObjShape)
		fc.c.Mem(opI32Load, 2, fc.abi.OffShapeID)
		fc.c.I32Const(int32(fb.ProtoEpoch))
		fc.c.Op(opI32Ne)
		fc.c.BrIf(abort)
	}

	fc.c.LocalGet(fc.tmpPtr)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjProp)
	fc.c.Mem(opI64Load, 3, fb.SlotOffset+fc.abi.OffPropValue)
	fc.c.LocalSet(fc.tmpRes)

	if fb.HolderPtr != 0 {
		fc.c.LocalGet(fc.tmpRes)
		fc.c.U64Const(rtabi.JSUninitialized)
		fc.c.Op(opI64Eq)
		fc.c.BrIf(abort)
	}

	fc.emitDupIfRC(fc.tmpRes)
	fc.c.LocalGet(fc.tmpRes)
	fc.c.LocalSet(em.stack[ci.depth])
}

func (em *inlineEmitter) emitInlineGetVarRef(ci *cfgInst) {
	fc := em.fc
	idx := int(ci.inst.A)
	fnObjPtr := uint32(em.prep.target.ExpectedFunc)

	fc.mod.NeedMemory = true

	// The inline guard already verified callee == ExpectedFunc (the exact live
	// closure JSObject*) and rt->proto_epoch == ProtoEpoch (with aot_inlined=1
	// on CalleeBC), so var_refs[idx]->pvalue points to the live captured slot.
	fc.c.I32Const(int32(fnObjPtr))
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjFuncVarRefs)
	fc.c.Mem(opI32Load, 2, uint32(idx)*4)
	fc.c.Mem(opI32Load, 2, fc.abi.OffVarRefPValue)
	fc.c.Mem(opI64Load, 3, 0)
	fc.c.LocalSet(fc.tmpRes)

	if ci.inst.Op == qjsbc.OpGetVarRefCheck {
		abort := em.frameDepth(ctrlInlineAbort, -1)

		fc.c.LocalGet(fc.tmpRes)
		fc.c.U64Const(rtabi.JSUninitialized)
		fc.c.Op(opI64Eq)
		fc.c.BrIf(abort)
	}

	fc.emitDupIfRC(fc.tmpRes)
	fc.c.LocalGet(fc.tmpRes)
	fc.c.LocalSet(em.stack[ci.depth])
}

// emitUnboxNumberInline converts valLocal (int32 or float64) into f64 on the
// Wasm stack, branching to $inline_abort on any non-number value.
func (em *inlineEmitter) emitUnboxNumberInline(valLocal uint32) {
	fc := em.fc
	abort := em.frameDepth(ctrlInlineAbort, -1)

	fc.c.LocalGet(valLocal)
	fc.c.U64Const(1 << 32)
	fc.c.Op(opI64LtU)
	fc.c.If(tF64)
	fc.c.LocalGet(valLocal)
	fc.c.Op(opI32WrapI64)
	fc.c.Op(opF64ConvertI32S)
	fc.c.Else()
	fc.emitIsFloat64(valLocal)
	fc.c.If(tF64)
	fc.c.LocalGet(valLocal)
	fc.c.U64Const(rtabi.Float64TagAddend << 32)
	fc.c.Op(opI64Add)
	fc.c.Op(opF64ReinterpretI64)
	fc.c.Else()
	fc.c.Br(abort + 2)
	fc.c.F64Const(0)
	fc.c.End()
	fc.c.End()
}

// emitToInt32Inline extracts an int32 from valLocal (int32 fast path; bails out
// on non-int32 for simplicity and speed).
func (em *inlineEmitter) emitToInt32Inline(valLocal uint32) {
	fc := em.fc
	abort := em.frameDepth(ctrlInlineAbort, -1)

	fc.c.LocalGet(valLocal)
	fc.c.U64Const(1 << 32)
	fc.c.Op(opI64GeU)
	fc.c.BrIf(abort)

	fc.c.LocalGet(valLocal)
	fc.c.Op(opI32WrapI64)
}

func (em *inlineEmitter) emitPushSlotAsF64(slot int) {
	if slot < len(em.slotIsF64) && em.slotIsF64[slot] {
		em.fc.c.LocalGet(em.stackF64[slot])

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
	fc.c.Block(tVoid) // $arith_done
	em.pushFrame(ctrlBlock, -1)

	if op == qjsbc.OpAdd || op == qjsbc.OpSub || op == qjsbc.OpMul {
		fc.c.LocalGet(s[d-2])
		fc.c.LocalGet(s[d-1])
		fc.c.Op(opI64Or)
		fc.c.U64Const(1 << 32)
		fc.c.Op(opI64LtU)
		fc.c.If(tVoid)
		em.pushFrame(ctrlIf, -1)

		fc.c.LocalGet(s[d-2])
		fc.c.Op(opI32WrapI64)
		fc.c.Op(opI64ExtendI32S)
		fc.c.LocalGet(s[d-1])
		fc.c.Op(opI32WrapI64)
		fc.c.Op(opI64ExtendI32S)

		switch op {
		case qjsbc.OpAdd:
			fc.c.Op(opI64Add)
		case qjsbc.OpSub:
			fc.c.Op(opI64Sub)
		case qjsbc.OpMul:
			fc.c.Op(opI64Mul)
		}

		fc.c.LocalTee(fc.tmpRes)
		fc.c.LocalGet(fc.tmpRes)
		fc.c.Op(opI32WrapI64)
		fc.c.Op(opI64ExtendI32S)
		fc.c.Op(opI64Eq)

		if op == qjsbc.OpMul {
			// Guard against -0.0: (a == 0 && b < 0) || (b == 0 && a < 0) -> res == 0 && (a|b) < 0.
			fc.c.LocalGet(fc.tmpRes)
			fc.c.Op(opI64Eqz)
			fc.c.LocalGet(s[d-2])
			fc.c.Op(opI32WrapI64)
			fc.c.LocalGet(s[d-1])
			fc.c.Op(opI32WrapI64)
			fc.c.Op(opI32Or)
			fc.c.I32Const(0)
			fc.c.Op(opI32LtS)
			fc.c.Op(opI32And)
			fc.c.Op(opI32Eqz)
			fc.c.Op(opI32And)
		}

		fc.c.If(tVoid)
		fc.c.LocalGet(fc.tmpRes)
		fc.c.Op(opI32WrapI64)
		fc.c.Op(opI64ExtendI32U)
		fc.c.LocalSet(s[d-2])
		em.clearSlot(s[d-1])
		fc.c.Br(2) // -> $arith_done
		fc.c.End()

		em.popFrame()
		fc.c.End()
	}

	if op == qjsbc.OpAdd {
		em.emitInlineStringConcat(s[d-2], s[d-1])
	}

	// Number (int32/float64) f64 path; bails out on non-number.
	em.emitUnboxNumberInline(s[d-2])
	fc.c.LocalSet(fc.tmpF0)
	em.emitUnboxNumberInline(s[d-1])
	fc.c.LocalSet(fc.tmpF1)

	fc.c.LocalGet(fc.tmpF0)
	fc.c.LocalGet(fc.tmpF1)

	switch op {
	case qjsbc.OpAdd:
		fc.c.Op(opF64Add)
	case qjsbc.OpSub:
		fc.c.Op(opF64Sub)
	case qjsbc.OpMul:
		fc.c.Op(opF64Mul)
	case qjsbc.OpDiv:
		fc.c.Op(opF64Div)
	}

	fc.c.LocalSet(fc.tmpF0)
	fc.emitBoxNumberF64(fc.tmpF0)
	fc.c.LocalSet(s[d-2])
	em.clearSlot(s[d-1])

	em.popFrame()
	fc.c.End() // $arith_done
}

// emitInlineStringConcat stores a + b in a and branches to the enclosing
// $arith_done when a and b are both strings (flat or ropes), and falls
// through otherwise. The concatenation is qjs_rt_str_concat's; if it fails
// (a too long result, out of memory) the body aborts before changing
// anything.
func (em *inlineEmitter) emitInlineStringConcat(a, b uint32) {
	fc := em.fc

	// tag - TagString is 0 for a flat string and 1 for a rope; their OR is
	// at most 1 only when both are strings.
	for _, v := range []uint32{a, b} {
		fc.c.LocalGet(v)
		fc.c.I64Const(32)
		fc.c.Op(opI64ShrU)
		fc.c.Op(opI32WrapI64)
		fc.c.I32Const(rtabi.TagString)
		fc.c.Op(opI32Sub)
	}

	fc.c.Op(opI32Or)
	fc.c.I32Const(rtabi.TagStringRope - rtabi.TagString)
	fc.c.Op(opI32LeU)
	fc.c.If(tVoid)
	em.pushFrame(ctrlIf, -1)

	fc.mod.UseRT(rtabi.StrConcat)
	fc.c.LocalGet(paramCtx)
	fc.c.LocalGet(a)
	fc.c.LocalGet(b)
	fc.c.CallRT(rtabi.StrConcat)
	fc.c.LocalTee(fc.tmpRes)
	fc.c.U64Const(rtabi.JSUninitialized)
	fc.c.Op(opI64Eq)
	fc.c.BrIf(em.frameDepth(ctrlInlineAbort, -1))

	fc.emitFreeIfRC(a)
	fc.emitFreeIfRC(b)
	fc.c.LocalGet(fc.tmpRes)
	fc.c.LocalSet(a)
	em.clearSlot(b)
	fc.c.Br(1) // -> $arith_done

	em.popFrame()
	fc.c.End()
}

func (em *inlineEmitter) emitBinaryModOp(d int) {
	fc := em.fc
	s := em.stack

	em.ensureSlotBoxed(d - 2)
	em.ensureSlotBoxed(d - 1)

	fc.c.Block(tVoid) // $mod_done
	em.pushFrame(ctrlBlock, -1)

	// Two int32s with a >= 0 and b > 0: i32.rem_s (no -0, no division by
	// zero, no INT32_MIN % -1).
	fc.c.LocalGet(s[d-2])
	fc.c.LocalGet(s[d-1])
	fc.c.Op(opI64Or)
	fc.c.U64Const(1 << 32)
	fc.c.Op(opI64LtU)
	fc.c.If(tVoid)
	fc.c.LocalGet(s[d-2])
	fc.c.Op(opI32WrapI64)
	fc.c.LocalTee(fc.tmpI0)
	fc.c.I32Const(0)
	fc.c.Op(opI32GeS)
	fc.c.LocalGet(s[d-1])
	fc.c.Op(opI32WrapI64)
	fc.c.LocalTee(fc.tmpI1)
	fc.c.I32Const(0)
	fc.c.Op(opI32GtS)
	fc.c.Op(opI32And)
	fc.c.If(tVoid)
	fc.c.LocalGet(fc.tmpI0)
	fc.c.LocalGet(fc.tmpI1)
	fc.c.Op(opI32RemS)
	fc.c.Op(opI64ExtendI32U)
	fc.c.LocalSet(s[d-2])
	fc.c.Br(2) // -> $mod_done
	fc.c.End()
	fc.c.End()

	// Any other two numbers: fmod, as OP_mod computes it. A non-number
	// aborts the body.
	em.emitUnboxNumberInline(s[d-2])
	fc.c.LocalSet(fc.tmpF0)
	em.emitUnboxNumberInline(s[d-1])
	fc.c.LocalSet(fc.tmpF1)
	fc.mod.UseRT(rtabi.Fmod)
	fc.c.LocalGet(fc.tmpF0)
	fc.c.LocalGet(fc.tmpF1)
	fc.c.CallRT(rtabi.Fmod)
	fc.c.LocalSet(fc.tmpF0)
	fc.emitBoxNumberF64(fc.tmpF0)
	fc.c.LocalSet(s[d-2])

	em.popFrame()
	fc.c.End() // $mod_done
	em.clearSlot(s[d-1])
}

func (em *inlineEmitter) emitBinaryF64FastOp(d int, op qjsbc.Op) {
	fc := em.fc
	s := em.stack

	em.emitPushSlotAsF64(d - 2)
	fc.c.LocalSet(fc.tmpF0)
	em.emitPushSlotAsF64(d - 1)
	fc.c.LocalSet(fc.tmpF1)

	fc.c.LocalGet(fc.tmpF0)
	fc.c.LocalGet(fc.tmpF1)

	switch op {
	case qjsbc.OpAdd:
		fc.c.Op(opF64Add)
	case qjsbc.OpSub:
		fc.c.Op(opF64Sub)
	case qjsbc.OpMul:
		fc.c.Op(opF64Mul)
	case qjsbc.OpDiv:
		fc.c.Op(opF64Div)
	}

	fc.c.LocalSet(em.stackF64[d-2])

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
	fc.c.LocalSet(fc.tmpI0)
	em.emitToInt32Inline(s[d-1])
	fc.c.LocalSet(fc.tmpI1)

	fc.c.LocalGet(fc.tmpI0)
	fc.c.LocalGet(fc.tmpI1)

	switch ci.inst.Op {
	case qjsbc.OpAnd:
		fc.c.Op(opI32And)
		fc.c.Op(opI64ExtendI32U)
	case qjsbc.OpOr:
		fc.c.Op(opI32Or)
		fc.c.Op(opI64ExtendI32U)
	case qjsbc.OpXor:
		fc.c.Op(opI32Xor)
		fc.c.Op(opI64ExtendI32U)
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
		fc.c.Op(opI64ReinterpretF64)
		fc.c.U64Const(rtabi.Float64TagAddend << 32)
		fc.c.Op(opI64Sub)
		fc.c.Else()
		fc.c.LocalGet(fc.tmpI0)
		fc.c.Op(opI64ExtendI32U)
		fc.c.End()
	}

	fc.c.LocalSet(s[d-2])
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
			fc.c.U64Const(rtabi.JSFalse)
			fc.c.LocalSet(s[d-1])

			return
		}

		em.ensureSlotBoxed(d - 1)

		switch ci.inst.Op {
		case qjsbc.OpIsUndefined:
			fc.c.LocalGet(s[d-1])
			fc.c.U64Const(rtabi.JSUndefined)
			fc.c.Op(opI64Eq)
		case qjsbc.OpIsNull:
			fc.c.LocalGet(s[d-1])
			fc.c.U64Const(rtabi.JSNull)
			fc.c.Op(opI64Eq)
		case qjsbc.OpIsUndefinedOrNull:
			fc.c.LocalGet(s[d-1])
			fc.c.U64Const(rtabi.JSUndefined)
			fc.c.Op(opI64Eq)
			fc.c.LocalGet(s[d-1])
			fc.c.U64Const(rtabi.JSNull)
			fc.c.Op(opI64Eq)
			fc.c.Op(opI32Or)
		}

		fc.c.LocalSet(fc.tmpI0)
		fc.emitFreeIfRC(s[d-1])
		fc.c.LocalGet(fc.tmpI0)
		fc.emitBoxBool()
		fc.c.LocalSet(s[d-1])
	case qjsbc.OpLnot:
		if em.curBorrow.kind != inlineBorrowNone && em.isVirtualTruthyAt(em.curInstIdx) {
			fc.c.U64Const(rtabi.JSFalse)
			fc.c.LocalSet(s[d-1])

			return
		}

		em.ensureSlotBoxed(d - 1)
		em.emitToBoolInline(s[d-1])
		fc.c.Op(opI32Eqz)
		fc.c.LocalSet(fc.tmpI0)
		fc.emitFreeIfRC(s[d-1])
		fc.c.LocalGet(fc.tmpI0)
		fc.emitBoxBool()
		fc.c.LocalSet(s[d-1])
	case qjsbc.OpNot:
		em.ensureSlotBoxed(d - 1)
		em.emitToInt32Inline(s[d-1])
		fc.c.I32Const(-1)
		fc.c.Op(opI32Xor)
		fc.c.Op(opI64ExtendI32U)
		fc.c.LocalSet(s[d-1])
	case qjsbc.OpPlus:
		if em.slotIsF64[d-1] {
			return
		}

		em.emitUnboxNumberInline(s[d-1])
		fc.c.LocalSet(em.stackF64[d-1])
		em.clearSlot(s[d-1])
		em.slotIsF64[d-1] = true
	case qjsbc.OpNeg:
		if em.slotIsF64[d-1] {
			fc.c.LocalGet(em.stackF64[d-1])
			fc.c.Op(opF64Neg)
			fc.c.LocalSet(em.stackF64[d-1])

			return
		}

		em.emitUnboxNumberInline(s[d-1])
		fc.c.Op(opF64Neg)
		fc.c.LocalSet(em.stackF64[d-1])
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
	fc.mod.NeedMemory = true

	if em.slotIsF64[d-1] {
		em.slotIsF64[d-1] = false

		fc.emitLoadPredefAtomStringConst(fc.abi.AtomNumber)
		fc.c.LocalSet(top)

		return
	}

	fc.c.Block(tVoid) // $done
	em.pushFrame(ctrlBlock, -1)
	fc.c.Block(tVoid) // $slow_abort (label 1 from inside $have_atom)
	em.pushFrame(ctrlBlock, -1)
	fc.c.Block(tI32) // $have_atom (label 0)

	fc.emitTypeofInlineDispatch(top)

	fc.c.Br(1) // -> $slow_abort
	fc.c.End() // $have_atom: leaves predefined JSAtom i32 on stack

	fc.emitLoadPredefAtomStringDynamic()
	fc.c.LocalSet(top)
	fc.c.Br(1) // -> $done

	em.popFrame()
	fc.c.End() // $slow_abort
	fc.c.Br(em.frameDepth(ctrlInlineAbort, -1))

	em.popFrame()
	fc.c.End() // $done
}

func (em *inlineEmitter) emitInlineIncDec(srcLocal, dstLocal uint32, isInc bool) {
	fc := em.fc

	// Fast int32 path (avoids f64 conversion/reboxing on counters).
	fc.c.Block(tVoid)
	em.pushFrame(ctrlBlock, -1)

	fc.c.LocalGet(srcLocal)
	fc.c.U64Const(1 << 32)
	fc.c.Op(opI64LtU)
	fc.c.If(tVoid)
	fc.c.LocalGet(srcLocal)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalTee(fc.tmpI0)

	if isInc {
		fc.c.I32Const(0x7FFFFFFF)
	} else {
		fc.c.I32Const(-0x80000000)
	}

	fc.c.Op(opI32Ne)
	fc.c.If(tVoid)
	fc.c.LocalGet(fc.tmpI0)
	fc.c.I32Const(1)

	if isInc {
		fc.c.Op(opI32Add)
	} else {
		fc.c.Op(opI32Sub)
	}

	fc.c.Op(opI64ExtendI32U)
	fc.c.LocalSet(dstLocal)
	fc.c.Br(2)
	fc.c.End()
	fc.c.End()

	em.emitUnboxNumberInline(srcLocal)
	fc.c.F64Const(1)

	if isInc {
		fc.c.Op(opF64Add)
	} else {
		fc.c.Op(opF64Sub)
	}

	fc.c.LocalSet(fc.tmpF0)
	fc.emitBoxNumberF64(fc.tmpF0)
	fc.c.LocalSet(dstLocal)

	em.popFrame()
	fc.c.End()
}

func (em *inlineEmitter) emitInlinePostIncDec(oldDst, newDst uint32, isInc bool) {
	fc := em.fc

	fc.c.Block(tVoid)
	em.pushFrame(ctrlBlock, -1)

	fc.c.LocalGet(oldDst)
	fc.c.U64Const(1 << 32)
	fc.c.Op(opI64LtU)
	fc.c.If(tVoid)
	fc.c.LocalGet(oldDst)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalTee(fc.tmpI0)

	if isInc {
		fc.c.I32Const(0x7FFFFFFF)
	} else {
		fc.c.I32Const(-0x80000000)
	}

	fc.c.Op(opI32Ne)
	fc.c.If(tVoid)
	fc.c.LocalGet(fc.tmpI0)
	fc.c.I32Const(1)

	if isInc {
		fc.c.Op(opI32Add)
	} else {
		fc.c.Op(opI32Sub)
	}

	fc.c.Op(opI64ExtendI32U)
	fc.c.LocalSet(newDst)
	fc.c.Br(2)
	fc.c.End()
	fc.c.End()

	em.emitUnboxNumberInline(oldDst)
	fc.c.LocalTee(fc.tmpF0)
	fc.c.F64Const(1)

	if isInc {
		fc.c.Op(opF64Add)
	} else {
		fc.c.Op(opF64Sub)
	}

	fc.c.LocalSet(fc.tmpF1)
	fc.emitBoxNumberF64(fc.tmpF0)
	fc.c.LocalSet(oldDst)
	fc.emitBoxNumberF64(fc.tmpF1)
	fc.c.LocalSet(newDst)

	em.popFrame()
	fc.c.End()
}

func (em *inlineEmitter) emitInlineAddLoc(locLocal, rhsLocal uint32) {
	fc := em.fc

	fc.c.Block(tVoid)
	em.pushFrame(ctrlBlock, -1)

	fc.c.LocalGet(locLocal)
	fc.c.LocalGet(rhsLocal)
	fc.c.Op(opI64Or)
	fc.c.U64Const(1 << 32)
	fc.c.Op(opI64LtU)
	fc.c.If(tVoid)
	fc.c.LocalGet(locLocal)
	fc.c.Op(opI32WrapI64)
	fc.c.Op(opI64ExtendI32S)
	fc.c.LocalGet(rhsLocal)
	fc.c.Op(opI32WrapI64)
	fc.c.Op(opI64ExtendI32S)
	fc.c.Op(opI64Add)
	fc.c.LocalTee(fc.tmpRes)
	fc.c.LocalGet(fc.tmpRes)
	fc.c.Op(opI32WrapI64)
	fc.c.Op(opI64ExtendI32S)
	fc.c.Op(opI64Eq)
	fc.c.If(tVoid)
	fc.c.LocalGet(fc.tmpRes)
	fc.c.Op(opI32WrapI64)
	fc.c.Op(opI64ExtendI32U)
	fc.c.LocalSet(locLocal)
	fc.c.Br(2)
	fc.c.End()
	fc.c.End()

	em.emitUnboxNumberInline(locLocal)
	fc.c.LocalSet(fc.tmpF0)
	em.emitUnboxNumberInline(rhsLocal)
	fc.c.LocalGet(fc.tmpF0)
	fc.c.Op(opF64Add)
	fc.c.LocalSet(fc.tmpF0)
	fc.emitBoxNumberF64(fc.tmpF0)
	fc.c.LocalSet(locLocal)

	em.popFrame()
	fc.c.End()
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
		fc.c.Br(abort)

		return
	}

	lhsSlot := s[d-2]
	rhsSlot := s[d-1]
	aReg := em.borrowReadReg(lhsSlot)

	// ES2023 RHS guard FIRST (preserves TypeError on non-callable RHS or non-object .prototype).
	fc.emitInstanceofRHSHeaderCheck(rhsSlot, abort)
	fc.c.I32Const(int32(fb.ShapeID))
	fc.c.Op(opI32Ne)
	fc.c.BrIf(abort)

	fc.c.LocalGet(fc.fnRT)
	fc.c.Mem(opI32Load, 2, fc.abi.OffRTProtoEpoch)
	fc.c.I32Const(int32(fb.ProtoEpoch))
	fc.c.Op(opI32Ne)
	fc.c.BrIf(abort)

	// Dynamically load rhs.prototype (writable property!).
	fc.c.LocalGet(fc.tmpPtr)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjProp)
	fc.c.Mem(opI64Load, 3, fb.SlotOffset+fc.abi.OffPropValue)
	fc.c.LocalTee(fc.tmpRes)
	fc.c.U64Const(rtabi.ObjectTagThreshold)
	fc.c.Op(opI64LtU)
	fc.c.BrIf(abort)

	fc.c.LocalGet(fc.tmpRes)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalSet(fc.tmpI1) // protoPtr

	// Primitive LHS fast path -> JSFalse.
	fc.c.LocalGet(aReg)
	fc.c.U64Const(rtabi.ObjectTagThreshold)
	fc.c.Op(opI64LtU)
	fc.c.If(tVoid)
	em.pushFrame(ctrlIf, -1)

	if !borrowed {
		fc.emitFreeIfRC(lhsSlot)
	}

	fc.emitFreeKnownRC(rhsSlot, 0, false)
	fc.c.U64Const(rtabi.JSFalse)
	fc.c.LocalSet(lhsSlot)
	em.clearSlot(rhsSlot)

	fc.c.Else()

	// Object LHS: walk prototype chain inline up to instanceofMaxInlineHops.
	fc.emitInstanceofProtoWalk(aReg, em.frameDepth(ctrlInlineAbort, -1))
	fc.c.LocalSet(fc.tmpRes)

	if !borrowed {
		fc.emitFreeKnownRC(lhsSlot, 0, false)
	}

	fc.emitFreeKnownRC(rhsSlot, 0, false)
	fc.c.LocalGet(fc.tmpRes)
	fc.c.LocalSet(lhsSlot)
	em.clearSlot(rhsSlot)

	em.popFrame()
	fc.c.End()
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
		fc.c.LocalSet(fc.tmpF0)
		em.emitPushSlotAsF64(d - 1)
		fc.c.LocalSet(fc.tmpF1)

		fc.c.LocalGet(fc.tmpF0)
		fc.c.LocalGet(fc.tmpF1)
		fc.emitFloatCmpOp(op)

		fc.emitBoxBool()
		fc.c.LocalSet(s[d-2])

		if !em.slotIsF64[d-1] {
			em.clearSlot(s[d-1])
		}

		em.slotIsF64[d-2] = false
		em.slotIsF64[d-1] = false

		return
	}

	fc.c.Block(tI32)
	em.pushFrame(ctrlBlock, -1)

	// Fast path: both int32 -> direct signed i32 compare.
	fc.c.LocalGet(s[d-2])
	fc.c.LocalGet(s[d-1])
	fc.c.Op(opI64Or)
	fc.c.U64Const(1 << 32)
	fc.c.Op(opI64LtU)
	fc.c.If(tVoid)
	fc.c.LocalGet(s[d-2])
	fc.c.Op(opI32WrapI64)
	fc.c.LocalGet(s[d-1])
	fc.c.Op(opI32WrapI64)
	fc.emitIntRelOp(op)
	fc.c.Br(1)
	fc.c.End()

	em.emitUnboxNumberInline(s[d-2])
	fc.c.LocalSet(fc.tmpF0)
	em.emitUnboxNumberInline(s[d-1])
	fc.c.LocalSet(fc.tmpF1)

	fc.c.LocalGet(fc.tmpF0)
	fc.c.LocalGet(fc.tmpF1)
	fc.emitFloatCmpOp(op)

	em.popFrame()
	fc.c.End()

	fc.emitBoxBool()
	fc.c.LocalSet(s[d-2])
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

	fc.c.Block(tI32) // $eq_done: result = 0 or 1 (final boolean for op)
	em.pushFrame(ctrlBlock, -1)

	// Fast path 1: both int32.
	fc.c.LocalGet(a)
	fc.c.LocalGet(b)
	fc.c.Op(opI64Or)
	fc.c.U64Const(1 << 32)
	fc.c.Op(opI64LtU)
	fc.c.If(tVoid)
	fc.c.LocalGet(a)
	fc.c.LocalGet(b)

	if isNeq {
		fc.c.Op(opI64Ne)
	} else {
		fc.c.Op(opI64Eq)
	}

	fc.c.Br(1)
	fc.c.End()

	// Fast paths 2-3: shared object identity, null/undefined, and string equality.
	fc.emitEqObjAndNullishFast(a, b, true, true, op, 0)
	em.emitInlineEqString(a, b, isNeq, op)

	// Fast path 4: both JS_TAG_BOOL -> value identity.
	fc.c.LocalGet(a)
	fc.c.I64Const(32)
	fc.c.Op(opI64ShrU)
	fc.c.U64Const(uint64(rtabi.TagBool))
	fc.c.Op(opI64Eq)
	fc.c.LocalGet(b)
	fc.c.I64Const(32)
	fc.c.Op(opI64ShrU)
	fc.c.U64Const(uint64(rtabi.TagBool))
	fc.c.Op(opI64Eq)
	fc.c.Op(opI32And)
	fc.c.If(tVoid)
	fc.c.LocalGet(a)
	fc.c.LocalGet(b)

	if isNeq {
		fc.c.Op(opI64Ne)
	} else {
		fc.c.Op(opI64Eq)
	}

	fc.c.Br(1)
	fc.c.End()

	// Fast path 5: both numbers (int32 or float64) -> direct f64 eq/ne.
	em.emitUnboxNumberInline(a)
	fc.c.LocalSet(fc.tmpF0)
	em.emitUnboxNumberInline(b)
	fc.c.LocalGet(fc.tmpF0)
	fc.emitFloatCmpOp(op)

	em.popFrame()
	fc.c.End() // $eq_done

	fc.c.LocalSet(fc.tmpI0)
	fc.emitFreeIfRC(a)
	fc.emitFreeIfRC(b)
	fc.c.LocalGet(fc.tmpI0)
	fc.emitBoxBool()
	fc.c.LocalSet(a)
	em.clearSlot(b)
}

// emitInlineEqString answers a == b, a != b, a === b or a !== b of two
// JS_TAG_STRING values by branching to the enclosing $eq_done with the
// result, and falls through for any other operands. emitEqStringFast
// settles identical strings, different lengths and two different atoms; any
// other pair of strings is compared by qjs_rt_str_eq instead of aborting
// the body.
func (em *inlineEmitter) emitInlineEqString(a, b uint32, isNeq bool, op qjsbc.Op) {
	fc := em.fc

	fc.c.Block(tVoid) // $not_str
	em.pushFrame(ctrlBlock, -1)
	fc.c.Block(tVoid) // $str_cmp
	em.pushFrame(ctrlBlock, -1)

	fc.emitEqStringFast(a, b, true, true, op, 0, 2)
	fc.c.Br(1) // -> $not_str: not two strings

	em.popFrame()
	fc.c.End() // $str_cmp

	fc.mod.UseRT(rtabi.StrEq)
	fc.c.LocalGet(a)
	fc.c.LocalGet(b)
	fc.c.CallRT(rtabi.StrEq)

	if isNeq {
		fc.c.Op(opI32Eqz)
	}

	fc.c.Br(1) // -> $eq_done

	em.popFrame()
	fc.c.End() // $not_str
}

func (em *inlineEmitter) emitReturnOp(ci *cfgInst) {
	fc := em.fc
	d := ci.depth
	s := em.stack

	if em.vobjOut != nil {
		// Virtual-object producer: result fields are already in vobjFields[vobjOut.id].
		fc.c.U64Const(rtabi.JSUndefined)
		fc.c.LocalSet(fc.tmpRes)

		for k := range d {
			if !em.slotIsF64[k] {
				fc.emitFreeIfRC(s[k])
				em.clearSlot(s[k])
			}
		}

		em.emitFreeVars()
		fc.c.Br(em.frameDepth(ctrlInlineExit, -1))

		return
	}

	if ci.inst.Op == qjsbc.OpReturn {
		if em.slotIsF64[d-1] {
			fc.emitBoxNumberF64(em.stackF64[d-1])
			fc.c.LocalSet(fc.tmpRes)

			em.slotIsF64[d-1] = false
		} else {
			fc.c.LocalGet(s[d-1])
			fc.c.LocalSet(fc.tmpRes)
			em.clearSlot(s[d-1])
		}

		for k := range d - 1 {
			if !em.slotIsF64[k] {
				fc.emitFreeIfRC(s[k])
				em.clearSlot(s[k])
			}
		}
	} else {
		fc.c.U64Const(rtabi.JSUndefined)
		fc.c.LocalSet(fc.tmpRes)

		for k := range d {
			if !em.slotIsF64[k] {
				fc.emitFreeIfRC(s[k])
				em.clearSlot(s[k])
			}
		}
	}

	em.emitFreeVars()
	fc.c.Br(em.frameDepth(ctrlInlineExit, -1))
}
