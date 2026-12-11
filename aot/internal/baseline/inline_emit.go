package baseline

import (
	"slices"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
)

// emitGuardedInlineCall emits a guarded inline expansion for prep at the
// caller's call instruction ci, falling back cleanly to the normal Tier 1 call
// path (plus deferred lookup if prep.deferLookup) on any guard or slow-path miss.
func (fc *funcCompiler) emitGuardedInlineCall(
	prep *preparedInline,
	funcSlot, thisSlot uint32,
	hasThis bool,
	argc, argStackBase int,
	argSlots []uint32,
	unwindDepth int,
	catches []catchFrame,
) {
	info := fc.activeCallBorrow
	fc.mod.NeedMemory = true

	// Prepare caller argument / receiver locals into the inline pool (borrowed).
	thisReg := fc.inlinePool.thisReg[0]
	argRegs := fc.inlinePool.args[0]

	fc.emitPushThisBorrowed(thisSlot, hasThis, &info)
	fc.c.LocalSet(thisReg)

	for i := range prep.maxArgCount() {
		if i < argc {
			if i < maxBorrowedCallArgs && info.argValid[i] {
				fc.c.LocalGet(info.argSrc[i].localReg)
			} else {
				fc.c.LocalGet(argSlots[i])
			}
		} else {
			fc.c.U64Const(rtabi.JSUndefined)
		}

		fc.c.LocalSet(argRegs[i])
	}

	fc.c.Block(tVoid) // $inline_done
	fc.pushFrame(ctrlBlock, -1)

	fc.c.Block(tVoid) // $inline_bailout
	fc.pushFrame(ctrlBlock, -1)

	if len(prep.polyArms) >= 2 {
		fc.emitPolyGuardedInlineArms(
			prep, funcSlot, thisSlot, hasThis, argc, argStackBase, argSlots, &info, unwindDepth, catches,
		)
	} else {
		fc.emitMonoGuardedInlineCall(
			prep, thisReg, argRegs, funcSlot, thisSlot, hasThis, argc, argStackBase, argSlots, &info, unwindDepth, catches,
		)
	}

	fc.popFrame()
	fc.c.End() // $inline_bailout

	// Fallback: materialize any live consumed virtual objects, then materialize
	// deferred lookup if skipped, then run normal Tier 1 call.
	if prep.vobjCons != nil {
		fc.emitVirtualConsumerBailMaterialize(prep, thisSlot, hasThis, argc, argSlots, &info, unwindDepth, catches)
	}

	if prep.deferLookup {
		fc.emitDeferredInlineLookup(prep, thisSlot, funcSlot, &info, unwindDepth, catches)
	}

	fc.emitCallHelper(funcSlot, thisSlot, hasThis, argc, argStackBase, argSlots, unwindDepth, catches)

	// For fusedGet (`call().prop`), replay the skipped OpGetField on the real returned object.
	if prep.vobjOut != nil && prep.vobjOut.fusedGet != nil {
		fg := prep.vobjOut.fusedGet
		gfCI := &fc.cfg.insts[fg.getFieldIdx]
		savedIdx := fc.curInstIdx
		savedPC := fc.curPC
		savedIn := fc.curInTypes
		savedOut := fc.curOutTypes
		savedUnwind := fc.curUnwindTypes
		savedBorrow := fc.hasBorrowedObj
		savedCallBorrow := fc.activeCallBorrow
		types := fc.curTypes()

		fc.c.LocalGet(fc.tmpRes)
		fc.c.LocalSet(fc.stackSlot[unwindDepth])

		fc.curInstIdx = fg.getFieldIdx
		fc.curPC = gfCI.inst.PC
		fc.curInTypes = types.instIn[fg.getFieldIdx]
		fc.curOutTypes = types.instOut[fg.getFieldIdx]
		fc.curUnwindTypes = fc.curInTypes
		fc.hasBorrowedObj = false
		fc.activeCallBorrow = borrowedCallInfo{}

		fc.emitInst(gfCI)

		fc.c.LocalGet(fc.stackSlot[unwindDepth])
		fc.c.LocalSet(fc.tmpRes)

		fc.curInstIdx = savedIdx
		fc.curPC = savedPC
		fc.curInTypes = savedIn
		fc.curOutTypes = savedOut
		fc.curUnwindTypes = savedUnwind
		fc.hasBorrowedObj = savedBorrow
		fc.activeCallBorrow = savedCallBorrow
	}

	fc.popFrame()
	fc.c.End() // $inline_done
}

func (fc *funcCompiler) emitMonoGuardedInlineCall(
	prep *preparedInline,
	thisReg uint32,
	argRegs []uint32,
	funcSlot, thisSlot uint32,
	hasThis bool,
	argc, argStackBase int,
	argSlots []uint32,
	info *borrowedCallInfo,
	unwindDepth int,
	catches []catchFrame,
) {
	// If this call consumes virtual objects, verify all are currently live;
	// if any producer already bailed out (vobjLive == 0 -> real JSObject),
	// branch straight to $inline_bailout (which skips materialization when 0).
	if prep.vobjCons != nil {
		for _, vobj := range prep.vobjCons.allVObjs {
			fc.c.LocalGet(fc.inlinePool.vobjLive[vobj.id])
			fc.c.Op(opI32Eqz)
			fc.c.BrIf(0) // -> $inline_bailout
		}
	}

	skipThisShape := prep.vobjCons != nil && prep.vobjCons.thisBind != nil

	// Monomorphic / global fast path.
	fc.emitInlineTargetGuard(
		&prep.target, thisReg, funcSlot, prep.deferLookup, info,
		fc.inlinePool.thisP[0], fc.inlinePool.thisProp[0], skipThisShape,
	)
	fc.emitInlinePreGuardArgs(prep, argRegs, fc.inlinePool.argProp[0], 0)
	fc.emitInlinePreGuardThisNumSlots(prep, fc.inlinePool.thisProp[0], 0)

	em := &inlineEmitter{
		fc:        fc,
		prep:      prep,
		depth:     0,
		thisReg:   thisReg,
		thisPtr:   fc.inlinePool.thisP[0],
		thisProp:  fc.inlinePool.thisProp[0],
		argRegs:   argRegs,
		argProp:   fc.inlinePool.argProp[0],
		freshProp: fc.inlinePool.freshProp[0],
		stack:     fc.inlinePool.stack[0],
		stackF64:  fc.inlinePool.stackF64[0],
		vars:      fc.inlinePool.vars[0],
		vobjOut:   prep.vobjOut,
		vobjCons:  prep.vobjCons,
	}
	em.emit(1)

	// Release consumed virtual objects on their final use.
	if prep.vobjCons != nil {
		if prep.vobjCons.thisBind != nil && prep.vobjCons.thisBind.isLastUse {
			fc.emitFreeVirtualObjFields(prep.vobjCons.thisBind.vobj)
		}

		for _, ab := range prep.vobjCons.argBinds {
			if ab.isLastUse {
				fc.emitFreeVirtualObjFields(ab.vobj)
			}
		}
	}

	if prep.vobjOut != nil {
		fc.emitVirtualProducerCompletion(
			prep, funcSlot, thisSlot, hasThis, argc, argStackBase, argSlots, info,
		)

		return
	}

	fc.emitInlineCallerCleanup(funcSlot, thisSlot, hasThis, prep.deferLookup, argc, argStackBase, argSlots, info)

	if prep.usesCtorCall() {
		fc.emitCheckException(fc.tmpRes, unwindDepth, catches)
	}

	fc.c.Br(1) // -> $inline_done
}

func (fc *funcCompiler) emitVirtualProducerCompletion(
	prep *preparedInline,
	funcSlot, thisSlot uint32,
	hasThis bool,
	argc, argStackBase int,
	argSlots []uint32,
	info *borrowedCallInfo,
) {
	vobj := prep.vobjOut

	switch {
	case vobj.fusedRet != nil:
		fc.emitVirtualFusedReturnTail(
			vobj, funcSlot, thisSlot, hasThis, prep.deferLookup,
			argc, argStackBase, argSlots, info, 0,
		)
	case vobj.fusedGet != nil:
		fields := fc.inlinePool.vobjFields[vobj.id]
		fc.c.LocalGet(fields[vobj.fusedGet.fieldIdx])
		fc.c.LocalSet(fc.tmpRes)
		fc.emitDupIfRC(fc.tmpRes)
		fc.emitFreeVirtualObjFields(vobj)
		fc.emitInlineCallerCleanup(funcSlot, thisSlot, hasThis, prep.deferLookup, argc, argStackBase, argSlots, info)
		fc.c.Br(1) // -> $inline_done
	case vobj.isDeadDrop:
		fc.emitFreeVirtualObjFields(vobj)
		fc.c.U64Const(rtabi.JSUndefined)
		fc.c.LocalSet(fc.tmpRes)
		fc.emitInlineCallerCleanup(funcSlot, thisSlot, hasThis, prep.deferLookup, argc, argStackBase, argSlots, info)
		fc.c.Br(1) // -> $inline_done
	default:
		fc.emitDupVirtualProto(vobj.id)
		fc.c.I32Const(1)
		fc.c.LocalSet(fc.inlinePool.vobjLive[vobj.id])
		fc.c.U64Const(rtabi.JSUndefined)
		fc.c.LocalSet(fc.tmpRes)
		fc.emitInlineCallerCleanup(funcSlot, thisSlot, hasThis, prep.deferLookup, argc, argStackBase, argSlots, info)
		fc.c.Br(1) // -> $inline_done
	}
}

func (fc *funcCompiler) emitInlinePreGuardArgs(
	prep *preparedInline,
	argRegs, argProp []uint32,
	bailDepth uint32,
) {
	if len(prep.preGuardArg) == 0 {
		return
	}

	for argIdx := range prep.cfg.fn.ArgCount {
		wantShape, ok := prep.preGuardArg[argIdx]
		if !ok {
			continue
		}

		// Skip heap tag/shape guard when argIdx is backed by a virtual object.
		if prep.vobjCons != nil && prep.vobjCons.argBinds[argIdx] != nil {
			continue
		}

		fc.c.LocalGet(argRegs[argIdx])
		fc.c.U64Const(rtabi.ObjectTagThreshold)
		fc.c.Op(opI64LtU)
		fc.c.BrIf(bailDepth)

		fc.c.LocalGet(argRegs[argIdx])
		fc.c.Op(opI32WrapI64)
		fc.c.LocalTee(fc.tmpPtr)
		fc.c.Mem(opI32Load, 2, fc.abi.OffObjShape)
		fc.c.Mem(opI32Load, 2, fc.abi.OffShapeID)
		fc.c.I32Const(int32(wantShape))
		fc.c.Op(opI32Ne)
		fc.c.BrIf(bailDepth)

		fc.c.LocalGet(fc.tmpPtr)
		fc.c.Mem(opI32Load, 2, fc.abi.OffObjProp)
		fc.c.LocalSet(argProp[argIdx])
	}
}

func (fc *funcCompiler) emitInlinePreGuardThisNumSlots(
	prep *preparedInline,
	thisProp uint32,
	bailDepth uint32,
) {
	if len(prep.preGuardThisNumSlots) == 0 {
		return
	}

	for _, slotOff := range prep.preGuardThisNumSlots {
		fc.c.LocalGet(thisProp)
		fc.c.Mem(opI64Load, 3, slotOff+fc.abi.OffPropValue)
		fc.c.LocalTee(fc.tmpA)
		fc.c.U64Const(1 << 32)
		fc.c.Op(opI64LtU)
		fc.emitIsFloat64(fc.tmpA)
		fc.c.Op(opI32Or)
		fc.c.Op(opI32Eqz)
		fc.c.BrIf(bailDepth)
	}
}

func (fc *funcCompiler) emitPolyGuardedInlineArms(
	prep *preparedInline,
	funcSlot, thisSlot uint32,
	hasThis bool,
	argc, argStackBase int,
	argSlots []uint32,
	info *borrowedCallInfo,
	unwindDepth int,
	catches []catchFrame,
) {
	if prep.polyArms[0].target.Kind == InlineDirectFunc {
		fc.emitPolyDirectInlineArms(
			prep, funcSlot, thisSlot, hasThis, argc, argStackBase, argSlots, info, unwindDepth, catches,
		)

		return
	}

	thisReg := fc.inlinePool.thisReg[0]
	thisPtr := fc.inlinePool.thisP[0]
	thisProp := fc.inlinePool.thisProp[0]
	thisSID := fc.inlinePool.thisSID[0]
	argRegs := fc.inlinePool.args[0]

	// Single shared receiver object check + JSObject* + shape_id load for all arms.
	fc.c.LocalGet(thisReg)
	fc.c.U64Const(rtabi.ObjectTagThreshold)
	fc.c.Op(opI64LtU)
	fc.c.BrIf(0) // -> $inline_bailout

	fc.c.LocalGet(thisReg)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalTee(thisPtr)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjShape)
	fc.c.Mem(opI32Load, 2, fc.abi.OffShapeID)
	fc.c.LocalSet(thisSID)

	sharedEpoch, hasSharedEpoch := polySharedProtoEpoch(prep.polyArms)
	if hasSharedEpoch {
		fc.c.LocalGet(fc.fnRT)
		fc.c.Mem(opI32Load, 2, fc.abi.OffRTProtoEpoch)
		fc.c.I32Const(int32(sharedEpoch))
		fc.c.Op(opI32Ne)
		fc.c.BrIf(0) // -> $inline_bailout
	}

	for _, arm := range prep.polyArms {
		fc.c.LocalGet(thisSID)
		fc.c.I32Const(int32(arm.target.ShapeID))
		fc.c.Op(opI32Eq)
		fc.c.If(tVoid)
		fc.pushFrame(ctrlIf, -1)

		// Inside `if`: depth 1 = $inline_bailout, depth 2 = $inline_done.
		fc.emitPolyArmFuncGuard(&arm.target, thisReg, thisPtr, funcSlot, prep.deferLookup, hasSharedEpoch, 0, fc.cfg, 1)
		fc.emitInlinePreGuardArgs(arm, argRegs, fc.inlinePool.argProp[0], 1)

		fc.c.LocalGet(thisPtr)
		fc.c.Mem(opI32Load, 2, fc.abi.OffObjProp)
		fc.c.LocalSet(thisProp)
		fc.emitInlinePreGuardThisNumSlots(arm, thisProp, 1)

		em := &inlineEmitter{
			fc:        fc,
			prep:      arm,
			depth:     0,
			thisReg:   thisReg,
			thisPtr:   thisPtr,
			thisProp:  thisProp,
			argRegs:   argRegs,
			argProp:   fc.inlinePool.argProp[0],
			freshProp: fc.inlinePool.freshProp[0],
			stack:     fc.inlinePool.stack[0],
			stackF64:  fc.inlinePool.stackF64[0],
			vars:      fc.inlinePool.vars[0],
		}
		em.emit(2) // abort jumps past $inline_exit(0) and if(1) -> $inline_bailout(2)

		fc.emitInlineCallerCleanup(funcSlot, thisSlot, hasThis, prep.deferLookup, argc, argStackBase, argSlots, info)

		if arm.hasCtorCall {
			fc.emitCheckException(fc.tmpRes, unwindDepth, catches)
		}

		fc.c.Br(2) // -> $inline_done

		fc.popFrame()
		fc.c.End()
	}
}

func (fc *funcCompiler) emitPolyDirectInlineArms(
	prep *preparedInline,
	funcSlot, thisSlot uint32,
	hasThis bool,
	argc, argStackBase int,
	argSlots []uint32,
	info *borrowedCallInfo,
	unwindDepth int,
	catches []catchFrame,
) {
	thisReg := fc.inlinePool.thisReg[0]
	thisPtr := fc.inlinePool.thisP[0]
	thisProp := fc.inlinePool.thisProp[0]
	argRegs := fc.inlinePool.args[0]

	fnReg := funcSlot
	if info != nil && info.hasFunc {
		fnReg = info.funcReg
	}

	sharedEpoch, hasSharedEpoch := polySharedProtoEpoch(prep.polyArms)
	if hasSharedEpoch {
		fc.c.LocalGet(fc.fnRT)
		fc.c.Mem(opI32Load, 2, fc.abi.OffRTProtoEpoch)
		fc.c.I32Const(int32(sharedEpoch))
		fc.c.Op(opI32Ne)
		fc.c.BrIf(0) // -> $inline_bailout
	}

	for _, arm := range prep.polyArms {
		fc.c.LocalGet(fnReg)
		fc.c.U64Const(arm.target.ExpectedFunc)
		fc.c.Op(opI64Eq)
		fc.c.If(tVoid)
		fc.pushFrame(ctrlIf, -1)

		// Inside `if`: depth 1 = $inline_bailout, depth 2 = $inline_done.
		if !hasSharedEpoch {
			fc.emitEpochGuard(funcGuardOf(&arm.target), 1)
		}

		fc.emitInlinePreGuardArgs(arm, argRegs, fc.inlinePool.argProp[0], 1)

		em := &inlineEmitter{
			fc:        fc,
			prep:      arm,
			depth:     0,
			thisReg:   thisReg,
			thisPtr:   thisPtr,
			thisProp:  thisProp,
			argRegs:   argRegs,
			argProp:   fc.inlinePool.argProp[0],
			freshProp: fc.inlinePool.freshProp[0],
			stack:     fc.inlinePool.stack[0],
			stackF64:  fc.inlinePool.stackF64[0],
			vars:      fc.inlinePool.vars[0],
		}
		em.emit(2) // abort jumps past $inline_exit(0) and if(1) -> $inline_bailout(2)

		fc.emitInlineCallerCleanup(funcSlot, thisSlot, hasThis, false, argc, argStackBase, argSlots, info)

		if arm.hasCtorCall {
			fc.emitCheckException(fc.tmpRes, unwindDepth, catches)
		}

		fc.c.Br(2) // -> $inline_done

		fc.popFrame()
		fc.c.End()
	}
}

// emitPolyArmFuncGuard guards one arm of a polymorphic method dispatch whose
// receiver (recv, an i64 local, and thisPtrLocal, its JSObject*) has the
// arm's shape_id. lookupBC and lookupCFG locate the lookup instruction (see
// protoMethodGuard).
func (fc *funcCompiler) emitPolyArmFuncGuard(
	target *SpecInlineTarget,
	recv, thisPtrLocal, funcSlot uint32,
	deferLookup, epochAlreadyChecked bool,
	lookupBC uint32,
	lookupCFG *funcCFG,
	bailDepth uint32,
) {
	if !epochAlreadyChecked && target.Kind == InlineProtoMethod {
		fc.emitEpochGuard(protoMethodGuard(target, recv, lookupBC, lookupCFG), bailDepth)
	}

	switch {
	case !deferLookup:
		fc.c.LocalGet(funcSlot)
	case target.Kind == InlineProtoMethod:
		fc.c.I32Const(int32(target.HolderPtr))
		fc.c.Mem(opI32Load, 2, fc.abi.OffObjProp)
		fc.c.Mem(opI64Load, 3, target.SlotOffset+fc.abi.OffPropValue)
	default: // InlineOwnMethod
		fc.c.LocalGet(thisPtrLocal)
		fc.c.Mem(opI32Load, 2, fc.abi.OffObjProp)
		fc.c.Mem(opI64Load, 3, target.SlotOffset+fc.abi.OffPropValue)
	}

	fc.c.U64Const(target.ExpectedFunc)
	fc.c.Op(opI64Ne)
	fc.c.BrIf(bailDepth)

	if !epochAlreadyChecked && target.Kind != InlineProtoMethod {
		fc.emitEpochGuard(funcGuardOf(target), bailDepth)
	}
}

func (fc *funcCompiler) emitInlineTargetGuard(
	target *SpecInlineTarget,
	thisReg, funcSlot uint32,
	deferLookup bool,
	info *borrowedCallInfo,
	thisPtrLocal, thisPropLocal uint32,
	skipThisShape bool,
) {
	switch target.Kind {
	case InlineProtoMethod:
		// Guard: this is JS_TAG_OBJECT, this->shape->shape_id == ShapeID (skipped
		// when receiver is a known-shape virtual object), rt->proto_epoch == ProtoEpoch,
		// *(HolderPtr->prop + SlotOffset) == ExpectedFunc.
		if !skipThisShape {
			fc.c.LocalGet(thisReg)
			fc.c.U64Const(rtabi.ObjectTagThreshold)
			fc.c.Op(opI64LtU)
			fc.c.BrIf(0)

			fc.c.LocalGet(thisReg)
			fc.c.Op(opI32WrapI64)
			fc.c.LocalTee(thisPtrLocal)
			fc.c.Mem(opI32Load, 2, fc.abi.OffObjShape)
			fc.c.Mem(opI32Load, 2, fc.abi.OffShapeID)
			fc.c.I32Const(int32(target.ShapeID))
			fc.c.Op(opI32Ne)
			fc.c.BrIf(0)
		}

		// A virtual receiver is no object to look the method up from.
		g := protoMethodGuard(target, thisReg, 0, fc.cfg)
		if skipThisShape {
			g.cell = 0
		}

		fc.emitEpochGuard(g, 0)

		if deferLookup {
			fc.c.I32Const(int32(target.HolderPtr))
			fc.c.Mem(opI32Load, 2, fc.abi.OffObjProp)
			fc.c.Mem(opI64Load, 3, target.SlotOffset+fc.abi.OffPropValue)
		} else {
			fc.c.LocalGet(funcSlot)
		}

		fc.c.U64Const(target.ExpectedFunc)
		fc.c.Op(opI64Ne)
		fc.c.BrIf(0)

		if !skipThisShape {
			fc.c.LocalGet(thisPtrLocal)
			fc.c.Mem(opI32Load, 2, fc.abi.OffObjProp)
			fc.c.LocalSet(thisPropLocal)
		}

	case InlineOwnMethod:
		fc.c.LocalGet(thisReg)
		fc.c.U64Const(rtabi.ObjectTagThreshold)
		fc.c.Op(opI64LtU)
		fc.c.BrIf(0)

		fc.c.LocalGet(thisReg)
		fc.c.Op(opI32WrapI64)
		fc.c.LocalTee(thisPtrLocal)
		fc.c.Mem(opI32Load, 2, fc.abi.OffObjShape)
		fc.c.Mem(opI32Load, 2, fc.abi.OffShapeID)
		fc.c.I32Const(int32(target.ShapeID))
		fc.c.Op(opI32Ne)
		fc.c.BrIf(0)

		fc.c.LocalGet(thisPtrLocal)
		fc.c.Mem(opI32Load, 2, fc.abi.OffObjProp)
		fc.c.LocalSet(thisPropLocal)

		if deferLookup {
			fc.c.LocalGet(thisPropLocal)
			fc.c.Mem(opI64Load, 3, target.SlotOffset+fc.abi.OffPropValue)
		} else {
			fc.c.LocalGet(funcSlot)
		}

		fc.c.U64Const(target.ExpectedFunc)
		fc.c.Op(opI64Ne)
		fc.c.BrIf(0)

		fc.emitEpochGuard(funcGuardOf(target), 0)

	case InlineGlobalFunc:
		switch {
		case deferLookup:
			fc.c.LocalGet(paramCtx)
			fc.c.Mem(opI32Load, 2, fc.abi.OffCtxGlobalVarObj)
			fc.c.LocalTee(fc.tmpPtr)
			fc.c.Mem(opI32Load, 2, fc.abi.OffObjShape)
			fc.c.Mem(opI32Load, 2, fc.abi.OffShapeID)
			fc.c.I32Const(int32(target.ShapeID))
			fc.c.Op(opI32Ne)
			fc.c.BrIf(0)

			if target.HolderPtr == 0 {
				fc.c.LocalGet(paramCtx)
				fc.c.Mem(opI32Load, 2, fc.abi.OffCtxGlobalObj)
				fc.c.LocalTee(fc.tmpPtr)
				fc.c.Mem(opI32Load, 2, fc.abi.OffObjShape)
				fc.c.Mem(opI32Load, 2, fc.abi.OffShapeID)
				fc.c.I32Const(int32(target.GlobalObjShape))
				fc.c.Op(opI32Ne)
				fc.c.BrIf(0)
			}

			fc.c.LocalGet(fc.tmpPtr)
			fc.c.Mem(opI32Load, 2, fc.abi.OffObjProp)
			fc.c.Mem(opI64Load, 3, target.SlotOffset+fc.abi.OffPropValue)
		case info != nil && info.hasFunc:
			fc.c.LocalGet(info.funcReg)
		default:
			fc.c.LocalGet(funcSlot)
		}

		fc.c.U64Const(target.ExpectedFunc)
		fc.c.Op(opI64Ne)
		fc.c.BrIf(0)

		fc.emitEpochGuard(funcGuardOf(target), 0)

	case InlineDirectFunc:
		if info != nil && info.hasFunc {
			fc.c.LocalGet(info.funcReg)
		} else {
			fc.c.LocalGet(funcSlot)
		}

		fc.c.U64Const(target.ExpectedFunc)
		fc.c.Op(opI64Ne)
		fc.c.BrIf(0)

		fc.emitEpochGuard(funcGuardOf(target), 0)
	}
}

// funcGuardOf returns the epoch guard of an inline target whose callee the
// code has already compared with ExpectedFunc.
func funcGuardOf(target *SpecInlineTarget) epochGuard {
	return funcIdentityGuard(target.EpochCell, target.ProtoEpoch, target.ExpectedFunc, target.CalleeBC)
}

// protoMethodGuard returns the epoch guard of an InlineProtoMethod target
// whose receiver, in the i64 local recv, has the target's shape_id. lookupBC
// is the bytecode holding the lookup instruction: 0 for the compiled
// function, the enclosing callee's for a nested inline.
func protoMethodGuard(target *SpecInlineTarget, recv, lookupBC uint32, lookupCFG *funcCFG) epochGuard {
	return protoGuardAt(
		target.EpochCell, target.ProtoEpoch, recv, lookupBC, lookupCFG, target.LookupInstIdx,
		target.HolderPtr, target.SlotOffset,
	).withFunc(target.ExpectedFunc, target.CalleeBC)
}

// protoGuardAt returns the epoch guard of a prototype lookup made by
// instruction lookupIdx of lookupCFG, falling back to the baked epoch when
// the instruction is unknown.
func protoGuardAt(
	cell, epoch, recv, lookupBC uint32,
	lookupCFG *funcCFG,
	lookupIdx int,
	holder, slotOff uint32,
) epochGuard {
	if lookupCFG == nil || lookupIdx < 0 || lookupIdx >= len(lookupCFG.insts) {
		cell = 0
	}

	pc := 0
	if cell != 0 {
		pc = lookupCFG.insts[lookupIdx].inst.PC
	}

	return protoLookupGuard(cell, epoch, recv, lookupBC, pc, holder, slotOff)
}

func (fc *funcCompiler) emitInlineCallerCleanup(
	funcSlot, thisSlot uint32,
	hasThis, deferLookup bool,
	argc, argStackBase int,
	argSlots []uint32,
	info *borrowedCallInfo,
) {
	if !deferLookup && !info.hasFunc {
		fc.emitFreeKnownRC(funcSlot, 0, false)
	}

	if hasThis {
		if !info.hasThis {
			if fc.inType(argStackBase-2) == vtAny {
				fc.emitFreeIfRC(thisSlot)
			}
		} else if info.thisSrc.isThis && !fc.fn.Strict {
			fc.emitFreeIfRC(thisSlot)
		}
	}

	for i := range argc {
		if (i >= maxBorrowedCallArgs || !info.argValid[i]) && fc.inType(argStackBase+i) == vtAny {
			fc.emitFreeIfRC(argSlots[i])
		}
	}
}

func (fc *funcCompiler) emitDeferredInlineLookup(
	prep *preparedInline,
	thisSlot, funcSlot uint32,
	info *borrowedCallInfo,
	unwindDepth int,
	catches []catchFrame,
) {
	_ = unwindDepth

	fc.emitDeferredLookupByTarget(
		prep.target.Kind, prep.target.LookupInstIdx, prep.target.CallInstIdx,
		thisSlot, funcSlot, info, catches,
	)
}

type inlineBorrowKind uint8

const (
	inlineBorrowNone inlineBorrowKind = iota
	inlineBorrowThis
	inlineBorrowArg
	inlineBorrowFresh
)

type inlineBorrowSrc struct {
	kind   inlineBorrowKind
	argIdx int
}

type inlineBorrowPlan struct {
	skipPush map[int]bool
	borrow   map[int]inlineBorrowSrc
}

// inlineEmitter lowers one validated acyclic callee CFG directly into fc.c.
type inlineEmitter struct {
	fc        *funcCompiler
	prep      *preparedInline
	depth     int
	thisReg   uint32
	thisPtr   uint32
	thisProp  uint32
	argRegs   []uint32
	argProp   []uint32
	freshProp uint32
	stack     []uint32
	stackF64  []uint32
	vars      []uint32

	vobjOut  *virtualObjSpec
	vobjCons *virtualConsumerPlan

	curBlock      *cfgBlock
	curInstIdx    int
	curBorrow     inlineBorrowSrc
	slotIsF64     []bool
	blockArgShape []uint32

	// Inline frame nesting: $inline_exit (normal return) and $inline_abort
	// (bailout after freeing any dirty inline stack/var slots).
	frames []ctrlFrame
}

const (
	ctrlInlineExit  ctrlKind = 100
	ctrlInlineAbort ctrlKind = 101
)

func (em *inlineEmitter) pushFrame(kind ctrlKind, block int) {
	em.frames = append(em.frames, ctrlFrame{kind: kind, block: block})
	em.fc.pushFrame(kind, block)
}

func (em *inlineEmitter) popFrame() {
	em.frames = em.frames[:len(em.frames)-1]
	em.fc.popFrame()
}

func (em *inlineEmitter) frameDepth(kind ctrlKind, block int) uint32 {
	for i, fr := range slices.Backward(em.frames) {
		if fr.kind == kind && fr.block == block {
			return uint32(len(em.frames) - 1 - i)
		}
	}

	panic("baseline: missing inline control frame")
}

func (em *inlineEmitter) ensureSlotBoxed(slot int) {
	if slot < len(em.slotIsF64) && em.slotIsF64[slot] {
		em.fc.emitBoxNumberF64(em.stackF64[slot])
		em.fc.c.LocalSet(em.stack[slot])
		em.slotIsF64[slot] = false
	}
}

func (em *inlineEmitter) boxAllF64Slots(maxSlot int) {
	n := min(maxSlot, len(em.slotIsF64))
	for k := range n {
		em.ensureSlotBoxed(k)
	}
}

func (em *inlineEmitter) emit(abortBailDepth uint32) {
	fc := em.fc
	cfg := em.prep.cfg

	em.slotIsF64 = make([]bool, cfg.maxStack)
	em.blockArgShape = make([]uint32, cfg.fn.ArgCount)

	// Initialize virtual output fields to JSUndefined so abort cleanup is always safe.
	if em.vobjOut != nil {
		// Still live only if an exception that a handler of this function
		// caught skipped its consumers: drop its prototype reference.
		fc.emitReleaseVirtualProto(em.vobjOut.id)

		fields := fc.inlinePool.vobjFields[em.vobjOut.id]
		for i := range len(em.vobjOut.prod.template.Fields) {
			fc.c.U64Const(rtabi.JSUndefined)
			fc.c.LocalSet(fields[i])
		}

		fc.c.I32Const(0)
		fc.c.LocalSet(fc.inlinePool.vobjLive[em.vobjOut.id])
	}

	// Promote mutated formal arguments from borrowed to owned so OpPutArg /
	// OpSetArg can safely replace them without disturbing caller's copies.
	for i, isMut := range em.prep.mutatedArgs {
		if isMut {
			fc.emitDupIfRC(em.argRegs[i])
		}
	}

	// Initialize inline locals and stack slots to non-RC JSUndefined so
	// bailout cleanup can unconditionally free every slot safely.
	for i := range cfg.fn.VarCount {
		if i == em.prep.thisLoc {
			continue
		}

		fc.c.U64Const(rtabi.JSUndefined)
		fc.c.LocalSet(em.vars[i])
	}

	for i := range cfg.maxStack {
		fc.c.U64Const(rtabi.JSUndefined)
		fc.c.LocalSet(em.stack[i])
	}

	// Outer block $inline_exit (normal return lands here with result in fc.tmpRes).
	fc.c.Block(tVoid)
	em.pushFrame(ctrlInlineExit, -1)

	// Inner block $inline_abort (bailout lands here, frees dirty slots, then brs to caller $inline_bailout).
	fc.c.Block(tVoid)
	em.pushFrame(ctrlInlineAbort, -1)

	em.emitTree(0)

	// Implicit fallthrough returns JSUndefined.
	fc.c.U64Const(rtabi.JSUndefined)
	fc.c.LocalSet(fc.tmpRes)
	em.emitFreeVars()
	fc.c.Br(em.frameDepth(ctrlInlineExit, -1))

	em.popFrame()
	fc.c.End() // $inline_abort

	// Bailout cleanup: free any owned RC values left on inline stack/vars/vobj and
	// branch out to caller's $inline_bailout.
	for i := range cfg.maxStack {
		fc.emitFreeIfRC(em.stack[i])
	}

	if em.vobjOut != nil {
		fc.emitFreeVirtualObjFields(em.vobjOut)
	}

	em.emitFreeVars()
	fc.c.Br(abortBailDepth)

	em.popFrame()
	fc.c.End() // $inline_exit
}

func (em *inlineEmitter) emitFreeVars() {
	for i := range em.prep.cfg.fn.VarCount {
		if i == em.prep.thisLoc {
			continue
		}

		em.fc.emitFreeIfRC(em.vars[i])
	}

	for i, isMut := range em.prep.mutatedArgs {
		if isMut {
			em.fc.emitFreeIfRC(em.argRegs[i])
		}
	}
}

func (em *inlineEmitter) emitTree(x int) {
	em.emitNodeWithin(x, em.prep.cfg.blocks[x].mergeKids)
}

func (em *inlineEmitter) emitNodeWithin(x int, ys []int) {
	if len(ys) > 0 {
		y := ys[0]

		em.fc.c.Block(tVoid)
		em.pushFrame(ctrlBlock, y)

		em.emitNodeWithin(x, ys[1:])

		em.popFrame()
		em.fc.c.End()

		em.emitTree(y)

		return
	}

	em.emitBlock(em.prep.cfg.blocks[x])
}

func (em *inlineEmitter) resetBlockArgShapes() {
	for i := range em.blockArgShape {
		em.blockArgShape[i] = 0
	}

	for argIdx, sid := range em.prep.preGuardArg {
		if argIdx >= 0 && argIdx < len(em.blockArgShape) {
			if em.vobjCons != nil && em.vobjCons.argBinds[argIdx] != nil {
				continue
			}

			em.blockArgShape[argIdx] = sid
		}
	}
}

func (em *inlineEmitter) emitBlock(b *cfgBlock) {
	if em.prep.coldThrowBlocks[b.id] {
		em.fc.c.Br(em.frameDepth(ctrlInlineAbort, -1))

		return
	}

	em.curBlock = b
	clear(em.slotIsF64)
	em.resetBlockArgShapes()

	cfg := em.prep.cfg
	start := b.start

	if b.id == 0 && em.prep.thisLoc >= 0 {
		start += 2 // skip initial `push_this; put_loc thisLoc`
	}

	plan := em.analyzeInlineBorrows(b, start)

	for i := start; i < b.end; i++ {
		if em.prep.nestedSkipLkup[i] || plan.skipPush[i] {
			continue
		}

		ci := &cfg.insts[i]

		// When emitting a vprodCtorWithPuts producer in virtual mode, skip
		// `put_loc freshLoc` right after OpCallConstructor since fields live in vobjFields.
		if em.vobjOut != nil && em.vobjOut.prod.kind == vprodCtorWithPuts &&
			i == em.vobjOut.prod.ctorInstIdx+1 && ci.inst.Op == qjsbc.OpPutLoc &&
			int(ci.inst.A) == em.vobjOut.prod.freshLoc {
			continue
		}

		if nPrep, ok := em.prep.nestedInlines[i]; ok {
			em.curInstIdx = i
			em.boxAllF64Slots(ci.depth)
			em.emitNestedInline(ci, nPrep)

			continue
		}

		if pIntr, ok := em.prep.intrinsics[i]; ok {
			em.curInstIdx = i
			em.emitInlineIntrinsic(ci, pIntr)

			continue
		}

		if i == b.end-1 {
			switch ci.inst.Op {
			case qjsbc.OpGoto:
				em.boxAllF64Slots(ci.depth)
				em.emitTransfer(b.succs[0])

				return
			case qjsbc.OpIfTrue, qjsbc.OpIfFalse:
				em.curInstIdx = i
				em.curBorrow = plan.borrow[i]
				em.emitBranch(b, ci)
				em.curBorrow = inlineBorrowSrc{}

				return
			}
		}

		em.curInstIdx = i
		em.curBorrow = plan.borrow[i]
		em.emitInst(ci)
		em.curBorrow = inlineBorrowSrc{}
	}

	if len(b.succs) == 1 {
		last := &cfg.insts[b.end-1]
		if !isTerminatorOp(last.inst.Op) {
			em.boxAllF64Slots(last.afterDepth)
			em.emitTransfer(b.succs[0])
		}
	}
}

func (em *inlineEmitter) analyzeInlineBorrows(b *cfgBlock, start int) inlineBorrowPlan {
	var plan inlineBorrowPlan

	cfg := em.prep.cfg
	target := &em.prep.target
	thisIsGuardedObj := target.Kind == InlineProtoMethod || target.Kind == InlineOwnMethod

	for i := start; i < b.end-1; i++ {
		if em.prep.nestedSkipLkup[i] || em.prep.nestedInlines[i] != nil || em.prep.intrinsics[i] != nil {
			continue
		}

		ci := &cfg.insts[i]

		var src inlineBorrowSrc

		switch {
		case thisIsGuardedObj && isInlineThisPush(em.prep, ci.inst):
			src = inlineBorrowSrc{kind: inlineBorrowThis}
		case ci.inst.Op == qjsbc.OpGetArg && isInlineArgReadOnly(cfg, int(ci.inst.A)):
			src = inlineBorrowSrc{kind: inlineBorrowArg, argIdx: int(ci.inst.A)}
		case em.prep.freshObj != nil && ci.inst.Op == qjsbc.OpGetLoc && int(ci.inst.A) == em.prep.freshObj.locIdx:
			src = inlineBorrowSrc{kind: inlineBorrowFresh}
		default:
			continue
		}

		slotD := ci.depth
		em.matchInlineBorrow(b, i, slotD, src, &plan)
	}

	return plan
}

func (p *inlineBorrowPlan) record(start int, src inlineBorrowSrc, consumers ...int) {
	if p.skipPush == nil {
		p.skipPush = make(map[int]bool)
		p.borrow = make(map[int]inlineBorrowSrc)
	}

	p.skipPush[start] = true

	for _, c := range consumers {
		p.borrow[c] = src
	}
}

func (em *inlineEmitter) matchInlineBorrow(
	b *cfgBlock,
	start, slotD int,
	src inlineBorrowSrc,
	plan *inlineBorrowPlan,
) {
	cfg := em.prep.cfg

	// Virtual-object consumers also borrow receiver/arg for truthiness & null checks.
	var vbind *virtualArgBinding

	if em.vobjCons != nil {
		switch src.kind {
		case inlineBorrowThis:
			vbind = em.vobjCons.thisBind
		case inlineBorrowArg:
			vbind = em.vobjCons.argBinds[src.argIdx]
		}
	}

	for k := start + 1; k < b.end; k++ {
		if em.prep.nestedSkipLkup[k] || em.prep.nestedInlines[k] != nil || em.prep.intrinsics[k] != nil {
			return
		}

		ck := &cfg.insts[k]
		if em.matchInlineBorrowAt(b, ck, k, start, slotD, src, vbind, plan) {
			return
		}

		pop, _, err := opStackDelta(ck.inst, ck.depth, ck.catches)
		if err != nil || ck.depth-pop <= slotD {
			return
		}
	}
}

func (em *inlineEmitter) matchInlineBorrowAt(
	b *cfgBlock,
	ck *cfgInst,
	k, start, slotD int,
	src inlineBorrowSrc,
	vbind *virtualArgBinding,
	plan *inlineBorrowPlan,
) bool {
	switch ck.inst.Op {
	case qjsbc.OpGetField, qjsbc.OpGetLength:
		if ck.depth-1 == slotD {
			plan.record(start, src, k)

			return true
		}
	case qjsbc.OpPutField, qjsbc.OpGetArrayEl:
		if ck.depth-2 == slotD {
			plan.record(start, src, k)

			return true
		}
	case qjsbc.OpPutArrayEl:
		if vbind == nil && ck.depth-3 == slotD {
			plan.record(start, src, k)

			return true
		}
	case qjsbc.OpInstanceof:
		if vbind == nil && ck.depth-2 == slotD {
			plan.record(start, src, k)

			return true
		}
	case qjsbc.OpGetField2:
		if ck.depth-1 == slotD {
			if putIdx := em.findPairedInlinePutField(b, k, slotD); putIdx >= 0 {
				plan.record(start, src, k, putIdx)
			}

			return true
		}
	case qjsbc.OpIfTrue, qjsbc.OpIfFalse, qjsbc.OpLnot:
		if vbind != nil && vbind.truthyInsts[k] && ck.depth-1 == slotD {
			plan.record(start, src, k)

			return true
		}
	case qjsbc.OpIsUndefined, qjsbc.OpIsNull, qjsbc.OpIsUndefinedOrNull:
		if vbind != nil && vbind.isNullInsts[k] && ck.depth-1 == slotD {
			plan.record(start, src, k)

			return true
		}
	}

	return false
}

func (em *inlineEmitter) findPairedInlinePutField(b *cfgBlock, gf2Idx, slotD int) int {
	cfg := em.prep.cfg

	for m := gf2Idx + 1; m < b.end; m++ {
		if em.prep.nestedSkipLkup[m] || em.prep.nestedInlines[m] != nil || em.prep.intrinsics[m] != nil {
			return -1
		}

		cm := &cfg.insts[m]
		if cm.inst.Op == qjsbc.OpPutField && cm.depth-2 == slotD {
			return m
		}

		pop, _, err := opStackDelta(cm.inst, cm.depth, cm.catches)
		if err != nil || cm.depth-pop <= slotD {
			return -1
		}
	}

	return -1
}

func (em *inlineEmitter) emitTransfer(target *cfgBlock) {
	if target.fwdPreds >= 2 {
		em.fc.c.Br(em.frameDepth(ctrlBlock, target.id))

		return
	}

	em.emitTree(target.id)
}

func (em *inlineEmitter) emitBranch(b *cfgBlock, ci *cfgInst) {
	fc := em.fc
	s := em.stack
	condIdx := ci.depth - 1

	// Box any other live f64 slots before branching so target blocks see uniform i64.
	em.boxAllF64Slots(condIdx)

	// Virtual-object truthiness fast path (`if (!w || !v) throw ...`): a JS object is always truthy!
	if em.curBorrow.kind != inlineBorrowNone && em.isVirtualTruthyAt(em.curInstIdx) {
		taken := b.succs[0]
		fall := b.succs[1]

		if ci.inst.Op == qjsbc.OpIfTrue {
			em.emitTransfer(taken)
		} else {
			em.emitTransfer(fall)
		}

		return
	}

	if condIdx < len(em.slotIsF64) && em.slotIsF64[condIdx] {
		em.slotIsF64[condIdx] = false
		fc.c.LocalGet(em.stackF64[condIdx])
		fc.c.LocalGet(em.stackF64[condIdx])
		fc.c.Op(opF64Eq)
		fc.c.LocalGet(em.stackF64[condIdx])
		fc.c.F64Const(0)
		fc.c.Op(opF64Ne)
		fc.c.Op(opI32And)
	} else {
		condSlot := s[condIdx]
		em.emitToBoolInline(condSlot)
		fc.emitFreeIfRC(condSlot)
		fc.c.U64Const(rtabi.JSUndefined)
		fc.c.LocalSet(condSlot)
	}

	if ci.inst.Op == qjsbc.OpIfFalse {
		fc.c.Op(opI32Eqz)
	}

	taken := b.succs[0]
	fall := b.succs[1]

	if taken.fwdPreds >= 2 {
		fc.c.BrIf(em.frameDepth(ctrlBlock, taken.id))
		em.emitTransfer(fall)

		return
	}

	fc.c.If(tVoid)
	em.pushFrame(ctrlIf, -1)
	em.emitTransfer(taken)
	em.popFrame()
	fc.c.End()

	em.emitTransfer(fall)
}

func (em *inlineEmitter) isVirtualTruthyAt(instIdx int) bool {
	if em.vobjCons == nil {
		return false
	}

	switch em.curBorrow.kind {
	case inlineBorrowThis:
		return em.vobjCons.thisBind != nil && em.vobjCons.thisBind.truthyInsts[instIdx]
	case inlineBorrowArg:
		ab := em.vobjCons.argBinds[em.curBorrow.argIdx]

		return ab != nil && ab.truthyInsts[instIdx]
	default:
		return false
	}
}

func (em *inlineEmitter) emitToBoolInline(valLocal uint32) {
	fc := em.fc

	// int / bool / null / undefined (tag <= 3 -> u64 < 4<<32).
	fc.c.LocalGet(valLocal)
	fc.c.U64Const(4 << 32)
	fc.c.Op(opI64LtU)
	fc.c.If(tI32)
	fc.c.LocalGet(valLocal)
	fc.c.Op(opI32WrapI64)
	fc.c.I32Const(0)
	fc.c.Op(opI32Ne)
	fc.c.Else()
	// JS_TAG_OBJECT -> always truthy.
	fc.c.LocalGet(valLocal)
	fc.c.U64Const(rtabi.ObjectTagThreshold)
	fc.c.Op(opI64GeU)
	fc.c.If(tI32)
	fc.c.I32Const(1)
	fc.c.Else()
	// float64 -> d == d && d != 0.0.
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

	if fc.abi.StrLenMask == 0 {
		// String/symbol/BigInt: bail out to real call (inside 3 nested if blocks).
		fc.c.Br(em.frameDepth(ctrlInlineAbort, -1) + 3)
		fc.c.I32Const(0)
	} else {
		em.emitToBoolStringSymbol(valLocal, 3)
	}

	fc.c.End()
	fc.c.End()
	fc.c.End()
}

// emitToBoolStringSymbol pushes the truthiness of valLocal, a string (length
// != 0) or a symbol (true); anything else (BigInt) aborts the inlined body.
// depth is the number of blocks the caller has opened inside the inline
// body's innermost frame.
func (em *inlineEmitter) emitToBoolStringSymbol(valLocal uint32, depth uint32) {
	fc := em.fc

	countInlinePath(InlinePathStringTruthy)

	pushTag := func() {
		fc.c.LocalGet(valLocal)
		fc.c.I64Const(32)
		fc.c.Op(opI64ShrU)
		fc.c.Op(opI32WrapI64)
	}

	// TagString (-7) and TagStringRope (-6) form a contiguous 2-tag range.
	pushTag()
	fc.c.I32Const(rtabi.TagString)
	fc.c.Op(opI32Sub)
	fc.c.I32Const(1)
	fc.c.Op(opI32LeU)
	fc.c.If(tI32)

	if fc.abi.OffStrLen == fc.abi.OffRopeLen && fc.abi.StrLenShift == 0 && fc.abi.StrLenMask == 0x7fffffff {
		fc.c.LocalGet(valLocal)
		fc.c.Op(opI32WrapI64)
		fc.c.Mem(opI32Load, 2, fc.abi.OffStrLen)
		fc.c.I32Const(0x7fffffff)
		fc.c.Op(opI32And)
	} else {
		pushTag()
		fc.c.I32Const(rtabi.TagString)
		fc.c.Op(opI32Eq)
		fc.c.If(tI32)
		fc.c.LocalGet(valLocal)
		fc.c.Op(opI32WrapI64)
		fc.c.Mem(opI32Load, 2, fc.abi.OffStrLen)

		if fc.abi.StrLenShift != 0 {
			fc.c.I32Const(int32(fc.abi.StrLenShift))
			fc.c.Op(opI32ShrU)
		}

		if fc.abi.StrLenMask != 0xffffffff {
			fc.c.I32Const(int32(fc.abi.StrLenMask))
			fc.c.Op(opI32And)
		}

		fc.c.Else()
		fc.c.LocalGet(valLocal)
		fc.c.Op(opI32WrapI64)
		fc.c.Mem(opI32Load, 2, fc.abi.OffRopeLen)
		fc.c.End()
	}

	fc.c.I32Const(0)
	fc.c.Op(opI32Ne)
	fc.c.Else()
	pushTag()
	fc.c.I32Const(rtabi.TagSymbol)
	fc.c.Op(opI32Eq)
	fc.c.If(tI32)
	fc.c.I32Const(1)
	fc.c.Else()
	// BigInt: bail out to the real call.
	fc.c.Br(em.frameDepth(ctrlInlineAbort, -1) + depth + 2)
	fc.c.I32Const(0)
	fc.c.End()
	fc.c.End()
}

func (em *inlineEmitter) emitNestedInline(ci *cfgInst, nPrep *preparedInline) {
	fc := em.fc
	s := em.stack
	d := ci.depth
	argc := int(ci.inst.A)
	hasThis := nPrep.target.Kind == InlineProtoMethod || nPrep.target.Kind == InlineOwnMethod

	base := d - argc - 1
	argBase := base + 1

	if hasThis {
		base = d - argc - 2
		argBase = base + 2
	}

	nd := em.depth + 1
	nThisReg := fc.inlinePool.thisReg[nd]
	nArgRegs := fc.inlinePool.args[nd]

	if hasThis {
		fc.c.LocalGet(s[base])
	} else {
		fc.c.U64Const(rtabi.JSUndefined)
	}

	fc.c.LocalSet(nThisReg)

	for i := range nPrep.maxArgCount() {
		if i < argc {
			fc.c.LocalGet(s[argBase+i])
		} else {
			fc.c.U64Const(rtabi.JSUndefined)
		}

		fc.c.LocalSet(nArgRegs[i])
	}

	if len(nPrep.polyArms) >= 2 {
		em.emitNestedPolyArms(nPrep, nd, nThisReg, nArgRegs)
	} else {
		// Check if nested receiver's shape & prop pointer are already verified by outer frame.
		skipNestedShape := false
		virtualRecv := false
		knownProp := uint32(0)
		lkIdx := nPrep.target.LookupInstIdx

		if hasThis && nPrep.vobjCons != nil && nPrep.vobjCons.thisBind != nil {
			// Virtual receiver: escape analysis proved its shape equals the
			// nested target's ShapeID and every `this` access maps to a
			// virtual field local, so thisP/thisProp are never dereferenced.
			skipNestedShape = true
			virtualRecv = true
			knownProp = em.thisProp
		} else if hasThis && lkIdx > 0 && (nPrep.target.Kind == InlineProtoMethod || nPrep.target.Kind == InlineOwnMethod) {
			prevIn := em.prep.cfg.insts[lkIdx-1].inst
			if (em.prep.target.Kind == InlineProtoMethod || em.prep.target.Kind == InlineOwnMethod) &&
				isInlineThisPush(em.prep, prevIn) && nPrep.target.ShapeID == em.prep.target.ShapeID &&
				(em.vobjCons == nil || em.vobjCons.thisBind == nil) {
				skipNestedShape = true
				knownProp = em.thisProp
				fc.c.LocalGet(em.thisPtr)
				fc.c.LocalSet(fc.inlinePool.thisP[nd])
			} else if em.prep.freshObj != nil && em.prep.freshObj.nestedCalls[em.curInstIdx] &&
				nPrep.target.ShapeID == em.prep.freshObj.shapeID {
				skipNestedShape = true
				knownProp = em.freshProp

				fc.c.LocalGet(nThisReg)
				fc.c.Op(opI32WrapI64)
				fc.c.LocalSet(fc.inlinePool.thisP[nd])
			}
		}

		// Monomorphic / global nested call.
		abortDepth := em.frameDepth(ctrlInlineAbort, -1)
		em.emitNestedTargetGuard(
			&nPrep.target, nThisReg, fc.inlinePool.thisP[nd],
			fc.inlinePool.thisProp[nd], knownProp, skipNestedShape, virtualRecv,
		)
		fc.emitInlinePreGuardArgs(nPrep, nArgRegs, fc.inlinePool.argProp[nd], abortDepth)
		fc.emitInlinePreGuardThisNumSlots(nPrep, fc.inlinePool.thisProp[nd], abortDepth)
		em.emitNestedSubBody(
			nPrep, nd, nThisReg, fc.inlinePool.thisP[nd],
			fc.inlinePool.thisProp[nd], nArgRegs, abortDepth+1,
		)
	}

	// Free consumed receiver & argument slots on outer inline stack, place result at s[base].
	for k := base; k < d; k++ {
		fc.emitFreeIfRC(s[k])
		fc.c.U64Const(rtabi.JSUndefined)
		fc.c.LocalSet(s[k])
	}

	if ci.inst.Op == qjsbc.OpTailCall || ci.inst.Op == qjsbc.OpTailCallMethod {
		for k := range base {
			fc.emitFreeIfRC(s[k])
			fc.c.U64Const(rtabi.JSUndefined)
			fc.c.LocalSet(s[k])
		}

		em.emitFreeVars()
		fc.c.Br(em.frameDepth(ctrlInlineExit, -1))

		return
	}

	fc.c.LocalGet(fc.tmpRes)
	fc.c.LocalSet(s[base])
}

func (em *inlineEmitter) emitNestedPolyArms(
	nPrep *preparedInline,
	nd int,
	nThisReg uint32,
	nArgRegs []uint32,
) {
	fc := em.fc
	nThisPtr := fc.inlinePool.thisP[nd]
	nThisProp := fc.inlinePool.thisProp[nd]
	nThisSID := fc.inlinePool.thisSID[nd]

	fc.c.Block(tVoid) // $sub_done
	em.pushFrame(ctrlBlock, -1)

	outerAbort := em.frameDepth(ctrlInlineAbort, -1)

	fc.c.LocalGet(nThisReg)
	fc.c.U64Const(rtabi.ObjectTagThreshold)
	fc.c.Op(opI64LtU)
	fc.c.BrIf(outerAbort)

	fc.c.LocalGet(nThisReg)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalTee(nThisPtr)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjShape)
	fc.c.Mem(opI32Load, 2, fc.abi.OffShapeID)
	fc.c.LocalSet(nThisSID)

	sharedEpoch, hasSharedEpoch := polySharedProtoEpoch(nPrep.polyArms)
	if hasSharedEpoch {
		fc.c.LocalGet(fc.fnRT)
		fc.c.Mem(opI32Load, 2, fc.abi.OffRTProtoEpoch)
		fc.c.I32Const(int32(sharedEpoch))
		fc.c.Op(opI32Ne)
		fc.c.BrIf(outerAbort)
	}

	for _, arm := range nPrep.polyArms {
		fc.c.LocalGet(nThisSID)
		fc.c.I32Const(int32(arm.target.ShapeID))
		fc.c.Op(opI32Eq)
		fc.c.If(tVoid)
		em.pushFrame(ctrlIf, -1)

		armAbort := em.frameDepth(ctrlInlineAbort, -1)
		fc.emitPolyArmFuncGuard(
			&arm.target, nThisReg, nThisPtr, 0, true, hasSharedEpoch,
			em.prep.target.CalleeBC, em.prep.cfg, armAbort,
		)
		fc.emitInlinePreGuardArgs(arm, nArgRegs, fc.inlinePool.argProp[nd], armAbort)

		fc.c.LocalGet(nThisPtr)
		fc.c.Mem(opI32Load, 2, fc.abi.OffObjProp)
		fc.c.LocalSet(nThisProp)
		fc.emitInlinePreGuardThisNumSlots(arm, nThisProp, armAbort)

		em.emitNestedSubBody(arm, nd, nThisReg, nThisPtr, nThisProp, nArgRegs, armAbort+1)

		fc.c.Br(1) // -> $sub_done

		em.popFrame()
		fc.c.End()
	}

	// No arm matched: abort outer inline frame cleanly.
	fc.c.Br(outerAbort)

	em.popFrame()
	fc.c.End() // $sub_done
}

func (em *inlineEmitter) emitNestedSubBody(
	arm *preparedInline,
	nd int,
	nThisReg, nThisPtr, nThisProp uint32,
	nArgRegs []uint32,
	outerAbortDepth uint32,
) {
	fc := em.fc

	sub := &inlineEmitter{
		fc:        fc,
		prep:      arm,
		depth:     nd,
		thisReg:   nThisReg,
		thisPtr:   nThisPtr,
		thisProp:  nThisProp,
		argRegs:   nArgRegs,
		argProp:   fc.inlinePool.argProp[nd],
		freshProp: fc.inlinePool.freshProp[nd],
		stack:     fc.inlinePool.stack[nd],
		stackF64:  fc.inlinePool.stackF64[nd],
		vars:      fc.inlinePool.vars[nd],
		vobjCons:  arm.vobjCons,
	}
	sub.emit(outerAbortDepth)
}

func (em *inlineEmitter) emitNestedObjShapeGuard(
	thisReg, thisPtrLocal, shapeID, abort uint32,
) {
	fc := em.fc

	fc.c.LocalGet(thisReg)
	fc.c.U64Const(rtabi.ObjectTagThreshold)
	fc.c.Op(opI64LtU)
	fc.c.BrIf(abort)

	fc.c.LocalGet(thisReg)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalTee(thisPtrLocal)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjShape)
	fc.c.Mem(opI32Load, 2, fc.abi.OffShapeID)
	fc.c.I32Const(int32(shapeID))
	fc.c.Op(opI32Ne)
	fc.c.BrIf(abort)
}

func (em *inlineEmitter) emitNestedTargetGuard(
	target *SpecInlineTarget,
	thisReg, thisPtrLocal, thisPropLocal, knownProp uint32,
	skipShapeCheck, virtualRecv bool,
) {
	fc := em.fc
	abort := em.frameDepth(ctrlInlineAbort, -1)

	switch target.Kind {
	case InlineProtoMethod:
		if !skipShapeCheck {
			em.emitNestedObjShapeGuard(thisReg, thisPtrLocal, target.ShapeID, abort)
		}

		g := protoMethodGuard(target, thisReg, em.prep.target.CalleeBC, em.prep.cfg)
		if virtualRecv {
			g.cell = 0
		}

		fc.emitEpochGuard(g, abort)

		fc.c.I32Const(int32(target.HolderPtr))
		fc.c.Mem(opI32Load, 2, fc.abi.OffObjProp)
		fc.c.Mem(opI64Load, 3, target.SlotOffset+fc.abi.OffPropValue)
		fc.c.U64Const(target.ExpectedFunc)
		fc.c.Op(opI64Ne)
		fc.c.BrIf(abort)

		if skipShapeCheck {
			fc.c.LocalGet(knownProp)
			fc.c.LocalSet(thisPropLocal)
		} else {
			fc.c.LocalGet(thisPtrLocal)
			fc.c.Mem(opI32Load, 2, fc.abi.OffObjProp)
			fc.c.LocalSet(thisPropLocal)
		}

	case InlineOwnMethod:
		if !skipShapeCheck {
			em.emitNestedObjShapeGuard(thisReg, thisPtrLocal, target.ShapeID, abort)
		}

		if skipShapeCheck {
			fc.c.LocalGet(knownProp)
			fc.c.LocalSet(thisPropLocal)
		} else {
			fc.c.LocalGet(thisPtrLocal)
			fc.c.Mem(opI32Load, 2, fc.abi.OffObjProp)
			fc.c.LocalSet(thisPropLocal)
		}

		fc.c.LocalGet(thisPropLocal)
		fc.c.Mem(opI64Load, 3, target.SlotOffset+fc.abi.OffPropValue)
		fc.c.U64Const(target.ExpectedFunc)
		fc.c.Op(opI64Ne)
		fc.c.BrIf(abort)

		fc.emitEpochGuard(funcGuardOf(target), abort)

	case InlineGlobalFunc:
		fc.c.LocalGet(paramCtx)
		fc.c.Mem(opI32Load, 2, fc.abi.OffCtxGlobalVarObj)
		fc.c.LocalTee(fc.tmpPtr)
		fc.c.Mem(opI32Load, 2, fc.abi.OffObjShape)
		fc.c.Mem(opI32Load, 2, fc.abi.OffShapeID)
		fc.c.I32Const(int32(target.ShapeID))
		fc.c.Op(opI32Ne)
		fc.c.BrIf(abort)

		if target.HolderPtr == 0 {
			fc.c.LocalGet(paramCtx)
			fc.c.Mem(opI32Load, 2, fc.abi.OffCtxGlobalObj)
			fc.c.LocalTee(fc.tmpPtr)
			fc.c.Mem(opI32Load, 2, fc.abi.OffObjShape)
			fc.c.Mem(opI32Load, 2, fc.abi.OffShapeID)
			fc.c.I32Const(int32(target.GlobalObjShape))
			fc.c.Op(opI32Ne)
			fc.c.BrIf(abort)
		}

		fc.c.LocalGet(fc.tmpPtr)
		fc.c.Mem(opI32Load, 2, fc.abi.OffObjProp)
		fc.c.Mem(opI64Load, 3, target.SlotOffset+fc.abi.OffPropValue)
		fc.c.U64Const(target.ExpectedFunc)
		fc.c.Op(opI64Ne)
		fc.c.BrIf(abort)

		fc.emitEpochGuard(funcGuardOf(target), abort)
	}
}
