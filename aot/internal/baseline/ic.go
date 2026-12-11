package baseline

import (
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
)

func (fc *funcCompiler) icFastEnabled(ci *cfgInst) bool {
	return fc.opt.EnableICFastPath && ci.icIndex >= 0 && fc.abi.HasPropIC()
}

func (fc *funcCompiler) globalICEnabled(ci *cfgInst) bool {
	return fc.opt.EnableICFastPath && ci.icIndex >= 0 && fc.abi.HasGlobalIC()
}

func (fc *funcCompiler) emitICPtr(ci *cfgInst) {
	if ci.icIndex < 0 {
		fc.c.I32Const(0)

		return
	}

	// If paramICData == 0, pass 0; else paramICData + icIndex * SizeofPropIC.
	fc.c.LocalGet(paramICData)
	fc.c.If(tI32)
	fc.c.LocalGet(paramICData)

	if off := uint32(ci.icIndex) * fc.abi.SizeofPropIC; off != 0 {
		fc.c.I32Const(int32(off))
		fc.c.Op(opI32Add)
	}

	fc.c.Else()
	fc.c.I32Const(0)
	fc.c.End()
}

func (fc *funcCompiler) emitGetField(ci *cfgInst, keepObj bool, forcedAtom uint32) {
	if forcedAtom == rtabi.AtomLength && !keepObj && fc.opt.EnableArrayFastPath {
		fc.emitGetLengthFast(ci)

		return
	}

	if !keepObj && fc.specFieldType != nil && fc.curInstIdx < len(fc.specFieldType) {
		if wantT := fc.specFieldType[fc.curInstIdx]; wantT != vtBot {
			fc.emitGetFieldSpecUnboxed(ci, fc.spec.Fields[ci.icIndex], wantT)

			return
		}
	}

	if !keepObj && forcedAtom == 0 && fc.emitLoopVerGetField(ci) {
		return
	}

	if fc.icFastEnabled(ci) {
		fc.emitGetFieldIC(ci, keepObj, forcedAtom)

		return
	}

	fc.emitGetFieldSlow(ci, keepObj, forcedAtom)
}

// emitIC4WayMatch matches tmpI0 (shape_id != 0) against the 4 entries at tmpI1.
// On hit, tmpI1 points to the matching 16-byte QJSAOTPropICEntry; on miss (or
// megamorphic), branches to $slow at label 0 (relative to caller's $slow block).
func (fc *funcCompiler) emitIC4WayMatch() {
	// Nested $hit block: label 0 = $hit, label 1 = $slow.
	fc.c.Block(tVoid)

	// Entry 0 (monomorphic fast path: 1 compare + branch taken).
	fc.c.LocalGet(fc.tmpI0)
	fc.c.LocalGet(fc.tmpI1)
	fc.c.Mem(opI32Load, 2, rtabi.OffICShapeID)
	fc.c.Op(opI32Eq)
	fc.c.BrIf(0) // -> $hit (entry 0)

	// Entry 1 (early exit to $slow if uninitialized == 0).
	fc.c.LocalGet(fc.tmpI1)
	fc.c.Mem(opI32Load, 2, rtabi.PropICEntrySize+rtabi.OffICShapeID)
	fc.c.LocalTee(fc.rcCnt)
	fc.c.Op(opI32Eqz)
	fc.c.BrIf(1) // -> $slow (monomorphic miss)

	fc.c.LocalGet(fc.tmpI0)
	fc.c.LocalGet(fc.rcCnt)
	fc.c.Op(opI32Eq)
	fc.c.If(tVoid)
	fc.c.LocalGet(fc.tmpI1)
	fc.c.I32Const(int32(rtabi.PropICEntrySize))
	fc.c.Op(opI32Add)
	fc.c.LocalSet(fc.tmpI1)
	fc.c.Br(1) // -> $hit (entry 1)
	fc.c.End()

	// Entry 2.
	fc.c.LocalGet(fc.tmpI1)
	fc.c.Mem(opI32Load, 2, 2*rtabi.PropICEntrySize+rtabi.OffICShapeID)
	fc.c.LocalTee(fc.rcCnt)
	fc.c.Op(opI32Eqz)
	fc.c.BrIf(1) // -> $slow

	fc.c.LocalGet(fc.tmpI0)
	fc.c.LocalGet(fc.rcCnt)
	fc.c.Op(opI32Eq)
	fc.c.If(tVoid)
	fc.c.LocalGet(fc.tmpI1)
	fc.c.I32Const(int32(2 * rtabi.PropICEntrySize))
	fc.c.Op(opI32Add)
	fc.c.LocalSet(fc.tmpI1)
	fc.c.Br(1) // -> $hit (entry 2)
	fc.c.End()

	// Entry 3.
	fc.c.LocalGet(fc.tmpI0)
	fc.c.LocalGet(fc.tmpI1)
	fc.c.Mem(opI32Load, 2, 3*rtabi.PropICEntrySize+rtabi.OffICShapeID)
	fc.c.Op(opI32Ne)
	fc.c.BrIf(1) // -> $slow (miss or megamorphic)

	fc.c.LocalGet(fc.tmpI1)
	fc.c.I32Const(int32(3 * rtabi.PropICEntrySize))
	fc.c.Op(opI32Add)
	fc.c.LocalSet(fc.tmpI1)

	fc.c.End() // $hit
}

// emitGetFieldIC lowers OpGetField, OpGetField2, and OpGetLength with an inline
// 4-way polymorphic JSShape IC (own data properties and prototype chain
// properties/methods).
func (fc *funcCompiler) emitGetFieldIC(ci *cfgInst, keepObj bool, forcedAtom uint32) {
	stackObjSlot := fc.stackSlot[ci.depth-1]
	borrowed := fc.hasBorrowedObj

	objReadSlot := stackObjSlot
	if borrowed {
		objReadSlot = fc.borrowedObj
	}

	fc.mod.NeedMemory = true
	fc.c.Block(tVoid) // $done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.Block(tVoid) // $slow
	fc.pushFrame(ctrlBlock, -1)

	if fb, ok := fc.specConstField(ci, false); ok {
		fc.c.Block(tVoid) // $cmiss: the constant-shape path misses into the IC
		fc.pushFrame(ctrlBlock, -1)
		fc.emitConstGetFieldFast(fb, objReadSlot, borrowed)
		fc.emitGetFieldHitTail(ci, keepObj, borrowed, stackObjSlot, 2) // $cmiss, $slow, $done
		fc.popFrame()
		fc.c.End() // $cmiss
	}

	fc.emitGuardICGetReceiverAndShape(objReadSlot, ci)
	fc.emitIC4WayMatch()

	// Shared property load for entry 0..3.
	fc.c.LocalGet(fc.tmpI1)
	fc.c.Mem(opI32Load, 2, rtabi.OffICHolderPtr)
	fc.c.LocalTee(fc.tmpI0)
	fc.c.Op(opI32Eqz)
	fc.c.If(tI64)
	// Own data property: *(objPtr->prop + entry->slot_offset).
	fc.c.LocalGet(fc.tmpPtr)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjProp)
	fc.c.LocalGet(fc.tmpI1)
	fc.c.Mem(opI32Load, 2, rtabi.OffICSlotOffset)
	fc.c.Op(opI32Add)
	fc.c.Mem(opI64Load, 3, fc.abi.OffPropValue)
	fc.c.Else()
	// Prototype property/method: verify rt->proto_epoch == entry->proto_epoch.
	fc.c.LocalGet(fc.fnRT)
	fc.c.Mem(opI32Load, 2, fc.abi.OffRTProtoEpoch)
	fc.c.LocalGet(fc.tmpI1)
	fc.c.Mem(opI32Load, 2, rtabi.OffICProtoEpoch)
	fc.c.Op(opI32Ne)
	fc.c.BrIf(1) // inside else of if(tI64) -> label 1 is $slow
	fc.c.LocalGet(fc.tmpI0)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjProp)
	fc.c.LocalGet(fc.tmpI1)
	fc.c.Mem(opI32Load, 2, rtabi.OffICSlotOffset)
	fc.c.Op(opI32Add)
	fc.c.Mem(opI64Load, 3, fc.abi.OffPropValue)
	fc.c.End()
	fc.c.LocalSet(fc.tmpRes)

	fc.emitGetFieldHitTail(ci, keepObj, borrowed, stackObjSlot, 1) // -> $done

	fc.popFrame()
	fc.c.End() // $slow

	fc.emitClearShapeFacts()

	if borrowed {
		if keepObj {
			// OpGetField2 fused with OpCallMethod: qjs_rt_get_field_ic borrows obj.
			// Keep stackObjSlot as JSUndefined when obj is already an object or
			// local/arg/strict-this; only box sloppy non-object `this` once into
			// stackObjSlot so both OpGetField2 and OpCallMethod observe the same
			// receiver object.
			fc.emitGetField2SlowBorrowed(ci, stackObjSlot, forcedAtom)
		} else {
			fc.emitMaterializeBorrowedObj(stackObjSlot, fc.borrowedIsThis, ci.depth-1, ci.catches)
			fc.emitGetFieldSlow(ci, false, forcedAtom)
		}
	} else {
		fc.emitGetFieldSlow(ci, keepObj, forcedAtom)
	}

	fc.popFrame()
	fc.c.End() // $done
}

// emitGetFieldHitTail finishes an inline get_field hit whose property value
// is in tmpRes and receiver pointer in tmpPtr: it takes a reference to the
// value, stores it, releases an owned receiver, and branches to $done at
// label doneDepth.
func (fc *funcCompiler) emitGetFieldHitTail(ci *cfgInst, keepObj, borrowed bool, stackObjSlot, doneDepth uint32) {
	fc.emitDupIfRC(fc.tmpRes)

	if keepObj {
		fc.c.LocalGet(fc.tmpRes)
		fc.c.LocalSet(fc.stackSlot[ci.depth])
	} else {
		if !borrowed {
			fc.emitFreeKnownObj(stackObjSlot, fc.tmpPtr)
		}

		fc.c.LocalGet(fc.tmpRes)
		fc.c.LocalSet(stackObjSlot)
	}

	fc.c.Br(doneDepth)
}

// emitGetField2SlowBorrowed runs qjs_rt_get_field_ic for a borrowed OpGetField2
// paired with a downstream OpCallMethod without duping an already-object receiver.
func (fc *funcCompiler) emitGetField2SlowBorrowed(ci *cfgInst, stackObjSlot uint32, forcedAtom uint32) {
	fc.emitUpdateCurPC()
	fc.mod.UseRT(rtabi.GetFieldIC)

	if !fc.borrowedIsThis || fc.fn.Strict {
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(fc.borrowedObj)
	} else {
		// Sloppy `this`: if already JS_TAG_OBJECT, pass paramThisVal directly
		// (leaving stackObjSlot = JSUndefined); otherwise box once into stackObjSlot.
		fc.mod.UseRT(rtabi.PushThis)
		fc.c.LocalGet(paramThisVal)
		fc.c.U64Const(rtabi.ObjectTagThreshold)
		fc.c.Op(opI64LtU)
		fc.c.If(tVoid)
		fc.pushFrame(ctrlIf, -1)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(paramThisVal)
		fc.c.CallRT(rtabi.PushThis)
		fc.c.LocalTee(fc.tmpRes)
		fc.c.LocalSet(stackObjSlot)
		fc.emitCheckException(fc.tmpRes, ci.depth-1, ci.catches)
		fc.popFrame()
		fc.c.End()

		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(paramThisVal)
		fc.c.LocalGet(stackObjSlot)
		fc.c.LocalGet(paramThisVal)
		fc.c.U64Const(rtabi.ObjectTagThreshold)
		fc.c.Op(opI64GeU)
		fc.c.Op(opSelect)
	}

	if forcedAtom != 0 {
		fc.c.I32Const(int32(forcedAtom))
	} else {
		fc.emitLoadAtom(ci)
	}

	fc.emitICPtr(ci)
	fc.c.CallRT(rtabi.GetFieldIC)
	fc.c.LocalSet(fc.tmpRes)
	fc.emitCheckException(fc.tmpRes, ci.depth, ci.catches)

	fc.c.LocalGet(fc.tmpRes)
	fc.c.LocalSet(fc.stackSlot[ci.depth])
}

func (fc *funcCompiler) emitGetFieldSlow(ci *cfgInst, keepObj bool, forcedAtom uint32) {
	objSlot := fc.stackSlot[ci.depth-1]

	// qjs_rt_get_field_ic(ctx, obj, atom, ic) borrows obj.
	// On exception, obj remains owned at stack[depth-1], so unwindDepth = depth.
	fc.emitUpdateCurPC()
	fc.mod.UseRT(rtabi.GetFieldIC)
	fc.c.LocalGet(paramCtx)
	fc.c.LocalGet(objSlot)

	if forcedAtom != 0 {
		fc.c.I32Const(int32(forcedAtom))
	} else {
		fc.emitLoadAtom(ci)
	}

	fc.emitICPtr(ci)
	fc.c.CallRT(rtabi.GetFieldIC)
	fc.c.LocalSet(fc.tmpRes)
	fc.emitCheckException(fc.tmpRes, ci.depth, ci.catches)

	if keepObj {
		fc.c.LocalGet(fc.tmpRes)
		fc.c.LocalSet(fc.stackSlot[ci.depth])

		return
	}

	fc.emitReplaceLocal(objSlot, fc.tmpRes)
}

func (fc *funcCompiler) emitPutField(ci *cfgInst) {
	if !fc.icFastEnabled(ci) {
		fc.emitPutFieldSlow(ci)

		return
	}

	stackObjSlot := fc.stackSlot[ci.depth-2]
	valSlot := fc.stackSlot[ci.depth-1]
	borrowed := fc.hasBorrowedObj

	objReadSlot := stackObjSlot
	if borrowed {
		objReadSlot = fc.borrowedObj
	}

	fc.mod.NeedMemory = true
	fc.c.Block(tVoid) // $done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.Block(tVoid) // $slow
	fc.pushFrame(ctrlBlock, -1)

	if fb, ok := fc.specConstField(ci, true); ok {
		fc.c.Block(tVoid) // $cmiss: the constant-shape path misses into the IC
		fc.pushFrame(ctrlBlock, -1)
		fc.emitConstPutFieldFast(fb, objReadSlot, valSlot, borrowed)
		fc.emitPutFieldHitTail(borrowed, stackObjSlot, 2) // $cmiss, $slow, $done
		fc.popFrame()
		fc.c.End() // $cmiss
	}

	fc.emitGuardICObjAndShape(objReadSlot, ci)
	// 4-way polymorphic match: qjs_rt_put_field_ic only caches own writable
	// non-length JS_PROP_NORMAL slots (holder_ptr is guaranteed 0).
	fc.emitIC4WayMatch()

	// Store val into *(objPtr->prop + slot_offset), freeing previous value.
	fc.c.LocalGet(fc.tmpPtr)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjProp)
	fc.c.LocalGet(fc.tmpI1)
	fc.c.Mem(opI32Load, 2, rtabi.OffICSlotOffset)
	fc.c.Op(opI32Add)
	fc.c.LocalTee(fc.tmpI1)
	fc.c.Mem(opI64Load, 3, fc.abi.OffPropValue)
	fc.c.LocalSet(fc.tmpOld)

	fc.c.LocalGet(fc.tmpI1)
	fc.c.LocalGet(valSlot)
	fc.c.Mem(opI64Store, 3, fc.abi.OffPropValue)

	fc.emitPutFieldHitTail(borrowed, stackObjSlot, 1) // -> $done

	fc.popFrame()
	fc.c.End() // $slow

	fc.emitClearShapeFacts()

	if borrowed {
		fc.emitMaterializeBorrowedObj(stackObjSlot, fc.borrowedIsThis, ci.depth, ci.catches)
	}

	fc.emitPutFieldSlow(ci)

	fc.popFrame()
	fc.c.End() // $done
}

// emitPutFieldHitTail finishes an inline put_field hit that replaced the
// value now in tmpOld on the receiver in tmpPtr, and branches to $done at
// label doneDepth.
func (fc *funcCompiler) emitPutFieldHitTail(borrowed bool, stackObjSlot, doneDepth uint32) {
	fc.emitFreeIfRC(fc.tmpOld)

	if !borrowed {
		fc.emitFreeKnownObj(stackObjSlot, fc.tmpPtr)
	}

	fc.c.Br(doneDepth)
}

// emitGuardICGetReceiverAndShape validates paramICData != 0 and extracts either
// JSObject->shape->shape_id (for JS_TAG_OBJECT) or rtabi.StringICShapeID (for
// primitive JS_TAG_STRING / JS_TAG_STRING_ROPE), branching to $slow at label 0
// otherwise. Populates tmpPtr, tmpI0 = shape_id, tmpI1 = &icData[ci.icIndex].
func (fc *funcCompiler) emitGuardICGetReceiverAndShape(objReadSlot uint32, ci *cfgInst) {
	fc.c.LocalGet(paramICData)
	fc.c.Op(opI32Eqz)
	fc.c.BrIf(0) // -> $slow

	fc.c.LocalGet(objReadSlot)
	fc.c.U64Const(rtabi.ObjectTagThreshold)
	fc.c.Op(opI64GeU)
	fc.c.If(tVoid) // inside if/else: label 1 = $slow

	fc.c.LocalGet(objReadSlot)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalTee(fc.tmpPtr)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjShape)
	fc.c.Mem(opI32Load, 2, fc.abi.OffShapeID)
	fc.c.LocalTee(fc.tmpI0)
	fc.c.Op(opI32Eqz)
	fc.c.BrIf(1) // -> $slow

	fc.c.Else()

	// Primitive JS_TAG_STRING (-7) or JS_TAG_STRING_ROPE (-6) -> rtabi.StringICShapeID.
	fc.c.LocalGet(objReadSlot)
	fc.c.I64Const(32)
	fc.c.Op(opI64ShrU)
	fc.c.Op(opI32WrapI64)
	fc.c.I32Const(rtabi.TagString)
	fc.c.Op(opI32Sub)
	fc.c.I32Const(1)
	fc.c.Op(opI32GtU)
	fc.c.BrIf(1) // -> $slow

	fc.c.LocalGet(objReadSlot)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalSet(fc.tmpPtr)
	fc.c.I32Const(-2) // rtabi.StringICShapeID (0xFFFFFFFE)
	fc.c.LocalSet(fc.tmpI0)

	fc.c.End()

	fc.c.LocalGet(paramICData)

	if off := uint32(ci.icIndex) * fc.abi.SizeofPropIC; off != 0 {
		fc.c.I32Const(int32(off))
		fc.c.Op(opI32Add)
	}

	fc.c.LocalSet(fc.tmpI1)
}

// emitRecordCallIC records observed live bytecode callees on standalone Tier 1
// OpCall/OpTailCall sites into icData[ci.icIndex] for Tier 1.5 specialization.
// Monomorphic hits take a single load+compare with zero C calls.
func (fc *funcCompiler) emitRecordCallIC(ci *cfgInst, fnReg uint32) {
	fc.mod.NeedMemory = true
	fc.c.LocalGet(paramICData)
	fc.c.If(tVoid)
	fc.c.LocalGet(fnReg)
	fc.c.U64Const(rtabi.ObjectTagThreshold)
	fc.c.Op(opI64GeU)
	fc.c.If(tVoid)

	fc.c.LocalGet(paramICData)

	if off := uint32(ci.icIndex) * fc.abi.SizeofPropIC; off != 0 {
		fc.c.I32Const(int32(off))
		fc.c.Op(opI32Add)
	}

	fc.c.LocalTee(fc.tmpI1)
	fc.c.Mem(opI32Load, 2, rtabi.OffICShapeID)
	fc.c.LocalTee(fc.tmpI0)
	fc.c.LocalGet(fnReg)
	fc.c.Op(opI32WrapI64)
	fc.c.Op(opI32Ne)
	fc.c.LocalGet(fc.tmpI0)
	fc.c.I32Const(-1)
	fc.c.Op(opI32Ne)
	fc.c.Op(opI32And)
	fc.c.If(tVoid)

	fc.mod.UseRT(rtabi.RecordCallIC)
	fc.c.LocalGet(paramCtx)
	fc.c.LocalGet(fnReg)
	fc.c.LocalGet(fc.tmpI1)
	fc.c.CallRT(rtabi.RecordCallIC)

	fc.c.End()
	fc.c.End()
	fc.c.End()
}

// emitGuardICObjAndShape verifies paramICData != 0, objReadSlot is JS_TAG_OBJECT,
// and obj->shape->shape_id != 0 (branching to $slow at label 0 otherwise).
// Populates tmpPtr = JSObject*, tmpI0 = shape_id, tmpI1 = &icData[ci.icIndex].
func (fc *funcCompiler) emitGuardICObjAndShape(objReadSlot uint32, ci *cfgInst) {
	fc.c.LocalGet(paramICData)
	fc.c.Op(opI32Eqz)
	fc.c.LocalGet(objReadSlot)
	fc.c.U64Const(rtabi.ObjectTagThreshold)
	fc.c.Op(opI64LtU)
	fc.c.Op(opI32Or)
	fc.c.BrIf(0) // -> $slow

	fc.c.LocalGet(objReadSlot)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalTee(fc.tmpPtr)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjShape)
	fc.c.Mem(opI32Load, 2, fc.abi.OffShapeID)
	fc.c.LocalTee(fc.tmpI0)
	fc.c.Op(opI32Eqz)
	fc.c.BrIf(0) // -> $slow (sid == 0 must never match uninitialized IC slot 0)

	fc.c.LocalGet(paramICData)

	if off := uint32(ci.icIndex) * fc.abi.SizeofPropIC; off != 0 {
		fc.c.I32Const(int32(off))
		fc.c.Op(opI32Add)
	}

	fc.c.LocalSet(fc.tmpI1)
}

func (fc *funcCompiler) emitPutFieldSlow(ci *cfgInst) {
	objSlot := fc.stackSlot[ci.depth-2]
	valSlot := fc.stackSlot[ci.depth-1]

	// qjs_rt_put_field_ic(ctx, obj, atom, val, ic) consumes obj and val.
	fc.emitUpdateCurPC()
	fc.mod.UseRT(rtabi.PutFieldIC)
	fc.c.LocalGet(paramCtx)
	fc.c.LocalGet(objSlot)
	fc.emitLoadAtom(ci)
	fc.c.LocalGet(valSlot)
	fc.emitICPtr(ci)
	fc.c.CallRT(rtabi.PutFieldIC)
	fc.emitCheckStatus(ci.depth-2, ci.catches)
}

// emitGetVar lowers OpGetVar and OpGetVarUndef using an inline Global Variable
// IC over (ctx->global_var_obj, ctx->global_obj) when supported.
func (fc *funcCompiler) emitGetVar(ci *cfgInst, undefOK bool) {
	gc, ok := fc.specGlobalConst(ci)
	if !ok {
		fc.emitGetVarIC(ci, undefOK)

		return
	}

	dst := fc.stackSlot[ci.depth]

	if gc.CellAddr == 0 {
		fc.c.U64Const(gc.Value)
		fc.c.LocalSet(dst)

		return
	}

	// The variable still holds gc.Value while its guard cell is valid.
	fc.mod.NeedMemory = true
	fc.c.Block(tVoid) // $done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.Block(tVoid) // $changed
	fc.pushFrame(ctrlBlock, -1)

	fc.c.I32Const(int32(gc.CellAddr))
	fc.c.Mem(opI32Load, 2, 0)
	fc.c.Op(opI32Eqz)
	fc.c.BrIf(0) // -> $changed
	fc.c.U64Const(gc.Value)
	fc.c.LocalSet(dst)
	fc.c.Br(1) // -> $done

	fc.popFrame()
	fc.c.End() // $changed

	fc.emitGetVarIC(ci, undefOK)

	fc.popFrame()
	fc.c.End() // $done
}

// specGlobalConst returns the Tier 1.5 constant feedback of a global variable
// read site.
func (fc *funcCompiler) specGlobalConst(ci *cfgInst) (SpecGlobalConst, bool) {
	if fc.spec == nil || ci.icIndex < 0 || len(fc.spec.GlobalConsts) == 0 {
		return SpecGlobalConst{}, false
	}

	gc, ok := fc.spec.GlobalConsts[ci.icIndex]
	if !ok || gc.Value >= rtabi.RefCountThreshold {
		return SpecGlobalConst{}, false
	}

	return gc, true
}

// countGlobalConstSites counts the global variable reads of cfg that spec
// compiles as constants.
func countGlobalConstSites(cfg *funcCFG, spec *SpecFeedback) int {
	if spec == nil || len(spec.GlobalConsts) == 0 {
		return 0
	}

	n := 0

	for i := range cfg.insts {
		ci := &cfg.insts[i]
		if ci.icIndex < 0 || (ci.inst.Op != qjsbc.OpGetVar && ci.inst.Op != qjsbc.OpGetVarUndef) {
			continue
		}

		if gc, ok := spec.GlobalConsts[ci.icIndex]; ok && gc.Value < rtabi.RefCountThreshold {
			n++
		}
	}

	return n
}

// emitGetVarIC lowers a global variable read through the global variable IC
// (or the C helper when the IC is disabled).
func (fc *funcCompiler) emitGetVarIC(ci *cfgInst, undefOK bool) {
	dst := fc.stackSlot[ci.depth]

	if !fc.globalICEnabled(ci) {
		fc.emitGetVarSlow(ci, undefOK, dst, false)

		return
	}

	fc.mod.NeedMemory = true
	fc.c.Block(tVoid) // $done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.Block(tVoid) // $slow
	fc.pushFrame(ctrlBlock, -1)

	fc.emitGuardGlobalICTarget(ci)

	// Load *(target->prop + slot_offset) where tmpPtr = target JSObject*, tmpI1 = &icEntry,
	// tmpI0 = holder_ptr (0 = global_obj, 1 = global_var_obj).
	fc.c.LocalGet(fc.tmpPtr)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjProp)
	fc.c.LocalGet(fc.tmpI1)
	fc.c.Mem(opI32Load, 2, rtabi.OffICSlotOffset)
	fc.c.Op(opI32Add)
	fc.c.Mem(opI64Load, 3, fc.abi.OffPropValue)
	fc.c.LocalSet(fc.tmpRes)

	// Lexical global_var_obj entries must still check TDZ (JS_UNINITIALIZED).
	fc.c.LocalGet(fc.tmpI0)
	fc.c.If(tVoid)
	fc.c.LocalGet(fc.tmpRes)
	fc.c.U64Const(rtabi.JSUninitialized)
	fc.c.Op(opI64Eq)
	fc.c.BrIf(1) // -> $slow (throws ReferenceError)
	fc.c.End()

	fc.emitDupIfRC(fc.tmpRes)
	fc.c.LocalGet(fc.tmpRes)
	fc.c.LocalSet(dst)
	fc.c.Br(1) // -> $done

	fc.popFrame()
	fc.c.End() // $slow

	fc.emitGetVarSlow(ci, undefOK, dst, true)

	fc.popFrame()
	fc.c.End() // $done
}

func (fc *funcCompiler) emitGetVarSlow(ci *cfgInst, undefOK bool, dst uint32, useIC bool) {
	fc.emitUpdateCurPC()
	fc.c.LocalGet(paramCtx)
	fc.emitLoadAtom(ci)

	if undefOK {
		fc.c.I32Const(1)
	} else {
		fc.c.I32Const(0)
	}

	if useIC {
		fc.mod.UseRT(rtabi.GetVarIC)
		fc.emitICPtr(ci)
		fc.c.CallRT(rtabi.GetVarIC)
	} else {
		fc.mod.UseRT(rtabi.GetVar)
		fc.c.CallRT(rtabi.GetVar)
	}

	fc.c.LocalTee(fc.tmpRes)
	fc.c.LocalSet(dst)
	fc.emitCheckException(fc.tmpRes, ci.depth, ci.catches)
}

// emitPutVar lowers OpPutVar (and OpPutVarInit) using an inline Global Variable
// IC for non-init writes to writable normal globals.
func (fc *funcCompiler) emitPutVar(ci *cfgInst, isInit bool) {
	valSlot := fc.stackSlot[ci.depth-1]

	if isInit || !fc.globalICEnabled(ci) {
		fc.emitPutVarSlow(ci, isInit, valSlot, false)

		return
	}

	fc.mod.NeedMemory = true
	fc.c.Block(tVoid) // $done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.Block(tVoid) // $slow
	fc.pushFrame(ctrlBlock, -1)

	fc.emitGuardGlobalICTarget(ci)

	// Compute property slot address into rcPtr (reusing scratch i32).
	fc.c.LocalGet(fc.tmpPtr)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjProp)
	fc.c.LocalGet(fc.tmpI1)
	fc.c.Mem(opI32Load, 2, rtabi.OffICSlotOffset)
	fc.c.Op(opI32Add)
	fc.c.LocalTee(fc.rcPtr)
	fc.c.Mem(opI64Load, 3, fc.abi.OffPropValue)
	fc.c.LocalSet(fc.tmpOld)

	// Lexical global_var_obj entries must still check TDZ (JS_UNINITIALIZED).
	fc.c.LocalGet(fc.tmpI0)
	fc.c.If(tVoid)
	fc.c.LocalGet(fc.tmpOld)
	fc.c.U64Const(rtabi.JSUninitialized)
	fc.c.Op(opI64Eq)
	fc.c.BrIf(1) // -> $slow (throws ReferenceError)
	fc.c.End()

	fc.c.LocalGet(fc.rcPtr)
	fc.c.LocalGet(valSlot)
	fc.c.Mem(opI64Store, 3, fc.abi.OffPropValue)

	fc.emitFreeIfRC(fc.tmpOld)
	fc.c.Br(1) // -> $done

	fc.popFrame()
	fc.c.End() // $slow

	fc.emitPutVarSlow(ci, false, valSlot, true)

	fc.popFrame()
	fc.c.End() // $done
}

func (fc *funcCompiler) emitPutVarSlow(ci *cfgInst, isInit bool, valSlot uint32, useIC bool) {
	fc.emitUpdateCurPC()
	fc.c.LocalGet(paramCtx)
	fc.emitLoadAtom(ci)
	fc.c.LocalGet(valSlot)

	if isInit {
		fc.c.I32Const(1)
	} else {
		fc.c.I32Const(0)
	}

	if useIC {
		fc.mod.UseRT(rtabi.PutVarIC)
		fc.emitICPtr(ci)
		fc.c.CallRT(rtabi.PutVarIC)
	} else {
		fc.mod.UseRT(rtabi.PutVar)
		fc.c.CallRT(rtabi.PutVar)
	}

	fc.emitCheckStatus(ci.depth-1, ci.catches)
}

// emitGuardGlobalICTarget verifies paramICData != 0, global_var_obj shape_id
// matches ic->e[0].shape_id (non-zero), and when holder_ptr == 0 verifies
// global_obj shape_id matches ic->e[0].proto_epoch (non-zero).
// Populates: tmpI1 = &icEntry, tmpI0 = holder_ptr (0=global_obj, 1=global_var_obj),
// tmpPtr = target JSObject* (global_obj or global_var_obj).
func (fc *funcCompiler) emitGuardGlobalICTarget(ci *cfgInst) {
	fc.c.LocalGet(paramICData)
	fc.c.Op(opI32Eqz)
	fc.c.BrIf(0) // -> $slow

	fc.c.LocalGet(paramICData)

	if off := uint32(ci.icIndex) * fc.abi.SizeofPropIC; off != 0 {
		fc.c.I32Const(int32(off))
		fc.c.Op(opI32Add)
	}

	fc.c.LocalSet(fc.tmpI1)

	// Load ctx->global_var_obj (low 32 bits = JSObject*) and verify its shape_id.
	fc.c.LocalGet(paramCtx)
	fc.c.Mem(opI32Load, 2, fc.abi.OffCtxGlobalVarObj)
	fc.c.LocalTee(fc.tmpPtr)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjShape)
	fc.c.Mem(opI32Load, 2, fc.abi.OffShapeID)
	fc.c.LocalTee(fc.tmpI0)
	fc.c.Op(opI32Eqz)
	fc.c.BrIf(0) // -> $slow

	fc.c.LocalGet(fc.tmpI0)
	fc.c.LocalGet(fc.tmpI1)
	fc.c.Mem(opI32Load, 2, rtabi.OffICShapeID)
	fc.c.Op(opI32Ne)
	fc.c.BrIf(0) // -> $slow

	// holder_ptr == 0 -> target is ctx->global_obj (must also check its shape_id).
	// holder_ptr == 1 -> target is ctx->global_var_obj (already in tmpPtr).
	fc.c.LocalGet(fc.tmpI1)
	fc.c.Mem(opI32Load, 2, rtabi.OffICHolderPtr)
	fc.c.LocalTee(fc.tmpI0)
	fc.c.Op(opI32Eqz)
	fc.c.If(tVoid) // inside if: label 1 is $slow
	fc.c.LocalGet(paramCtx)
	fc.c.Mem(opI32Load, 2, fc.abi.OffCtxGlobalObj)
	fc.c.LocalTee(fc.tmpPtr)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjShape)
	fc.c.Mem(opI32Load, 2, fc.abi.OffShapeID)
	fc.c.LocalTee(fc.rcCnt)
	fc.c.Op(opI32Eqz)
	fc.c.BrIf(1) // -> $slow
	fc.c.LocalGet(fc.rcCnt)
	fc.c.LocalGet(fc.tmpI1)
	fc.c.Mem(opI32Load, 2, rtabi.OffICProtoEpoch)
	fc.c.Op(opI32Ne)
	fc.c.BrIf(1) // -> $slow
	fc.c.End()
}
