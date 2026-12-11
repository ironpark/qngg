package baseline

import "github.com/ironpark/qngg/aot/internal/qjsbc"

// Phase 3 / v2.2 inline property and global caches (QJSAOTPropIC, 4-way
// polymorphic, 64 bytes per site = four 16-byte QJSAOTPropICEntry records at
// +0, +16, +32, +48):
//
//	+0  shape_id    (u32): 0 = empty, 0xFFFFFFFF = megamorphic, 1..0xFFFFFFFE = valid
//	                       (or global_var_obj shape_id for global IC)
//	+4  slot_offset (u32): byte offset into holder->prop
//	+8  proto_epoch (u32): JSRuntime.proto_epoch at fill (0 for own overwrite;
//	                       global_obj shape_id for global_obj IC)
//	+12 holder_ptr  (u32): 0 = own data property / global_obj IC;
//	                       1 = global_var_obj IC;
//	                       JSObject* proto holder for get_field proto IC
//
// ABA & GC safety:
//   - sid == 0 always misses (cannot match empty slot 0 or post-overflow shapes).
//   - Valid sid in 1..0xFFFFFFFE never matches megamorphic 0xFFFFFFFF.
//   - Prototype hits verify both sid and rt->proto_epoch before dereferencing holder_ptr.
//   - Global IC hits verify both global_var_obj and global_obj shape_ids plus TDZ
//     (JS_UNINITIALIZED) on lexical global_var_obj entries.

// PropICSize is the per-site QJSAOTPropIC size in bytes (4-way × 16 bytes).
const PropICSize uint32 = 64

// StringICShapeID is the sentinel QJSAOTPropICEntry.shape_id cached by
// qjs_rt_get_field_ic for primitive string/rope method lookups on
// String.prototype (aligned with QJS_AOT_IC_STRING_SHAPE in aot_rt_abi.c).
const StringICShapeID uint32 = 0xFFFFFFFE

const (
	propICSize      uint32 = PropICSize
	propICEntrySize uint32 = 16
	offICShapeID    uint32 = 0
	offICSlotOffset uint32 = 4
	offICProtoEpoch uint32 = 8
	offICHolderPtr  uint32 = 12
)

func (a *ABI) hasPropIC() bool {
	return a.SizeofPropIC == propICSize &&
		a.OffShapeID != 0 &&
		a.OffRTProtoEpoch != 0
}

func (a *ABI) hasGlobalIC() bool {
	return a.hasPropIC() &&
		a.OffCtxGlobalObj != 0 &&
		a.OffCtxGlobalVarObj != 0
}

func (fc *funcCompiler) icFastEnabled(ci *cfgInst) bool {
	return fc.opt.EnableICFastPath && ci.icIndex >= 0 && fc.abi.hasPropIC()
}

func (fc *funcCompiler) globalICEnabled(ci *cfgInst) bool {
	return fc.opt.EnableICFastPath && ci.icIndex >= 0 && fc.abi.hasGlobalIC()
}

func (fc *funcCompiler) emitICPtr(ci *cfgInst) {
	if ci.icIndex < 0 {
		fc.c.i32Const(0)

		return
	}

	// If paramICData == 0, pass 0; else paramICData + icIndex * SizeofPropIC.
	fc.c.localGet(paramICData)
	fc.c.ifOpen(tI32)
	fc.c.localGet(paramICData)

	if off := uint32(ci.icIndex) * fc.abi.SizeofPropIC; off != 0 {
		fc.c.i32Const(int32(off))
		fc.c.op(opI32Add)
	}

	fc.c.elseOp()
	fc.c.i32Const(0)
	fc.c.end()
}

func (fc *funcCompiler) emitGetField(ci *cfgInst, keepObj bool, forcedAtom uint32) {
	if forcedAtom == AtomLength && !keepObj && fc.opt.EnableArrayFastPath {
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
	fc.c.block(tVoid)

	// Entry 0 (monomorphic fast path: 1 compare + branch taken).
	fc.c.localGet(fc.tmpI0)
	fc.c.localGet(fc.tmpI1)
	fc.c.mem(opI32Load, 2, offICShapeID)
	fc.c.op(opI32Eq)
	fc.c.brIf(0) // -> $hit (entry 0)

	// Entry 1 (early exit to $slow if uninitialized == 0).
	fc.c.localGet(fc.tmpI1)
	fc.c.mem(opI32Load, 2, propICEntrySize+offICShapeID)
	fc.c.localTee(fc.rcCnt)
	fc.c.op(opI32Eqz)
	fc.c.brIf(1) // -> $slow (monomorphic miss)

	fc.c.localGet(fc.tmpI0)
	fc.c.localGet(fc.rcCnt)
	fc.c.op(opI32Eq)
	fc.c.ifOpen(tVoid)
	fc.c.localGet(fc.tmpI1)
	fc.c.i32Const(int32(propICEntrySize))
	fc.c.op(opI32Add)
	fc.c.localSet(fc.tmpI1)
	fc.c.br(1) // -> $hit (entry 1)
	fc.c.end()

	// Entry 2.
	fc.c.localGet(fc.tmpI1)
	fc.c.mem(opI32Load, 2, 2*propICEntrySize+offICShapeID)
	fc.c.localTee(fc.rcCnt)
	fc.c.op(opI32Eqz)
	fc.c.brIf(1) // -> $slow

	fc.c.localGet(fc.tmpI0)
	fc.c.localGet(fc.rcCnt)
	fc.c.op(opI32Eq)
	fc.c.ifOpen(tVoid)
	fc.c.localGet(fc.tmpI1)
	fc.c.i32Const(int32(2 * propICEntrySize))
	fc.c.op(opI32Add)
	fc.c.localSet(fc.tmpI1)
	fc.c.br(1) // -> $hit (entry 2)
	fc.c.end()

	// Entry 3.
	fc.c.localGet(fc.tmpI0)
	fc.c.localGet(fc.tmpI1)
	fc.c.mem(opI32Load, 2, 3*propICEntrySize+offICShapeID)
	fc.c.op(opI32Ne)
	fc.c.brIf(1) // -> $slow (miss or megamorphic)

	fc.c.localGet(fc.tmpI1)
	fc.c.i32Const(int32(3 * propICEntrySize))
	fc.c.op(opI32Add)
	fc.c.localSet(fc.tmpI1)

	fc.c.end() // $hit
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

	fc.mod.needMemory = true
	fc.c.block(tVoid) // $done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.block(tVoid) // $slow
	fc.pushFrame(ctrlBlock, -1)

	fc.emitGuardICGetReceiverAndShape(objReadSlot, ci)
	fc.emitIC4WayMatch()

	// Shared property load for entry 0..3.
	fc.c.localGet(fc.tmpI1)
	fc.c.mem(opI32Load, 2, offICHolderPtr)
	fc.c.localTee(fc.tmpI0)
	fc.c.op(opI32Eqz)
	fc.c.ifOpen(tI64)
	// Own data property: *(objPtr->prop + entry->slot_offset).
	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
	fc.c.localGet(fc.tmpI1)
	fc.c.mem(opI32Load, 2, offICSlotOffset)
	fc.c.op(opI32Add)
	fc.c.mem(opI64Load, 3, fc.abi.OffPropValue)
	fc.c.elseOp()
	// Prototype property/method: verify rt->proto_epoch == entry->proto_epoch.
	fc.c.localGet(fc.fnRT)
	fc.c.mem(opI32Load, 2, fc.abi.OffRTProtoEpoch)
	fc.c.localGet(fc.tmpI1)
	fc.c.mem(opI32Load, 2, offICProtoEpoch)
	fc.c.op(opI32Ne)
	fc.c.brIf(1) // inside else of if(tI64) -> label 1 is $slow
	fc.c.localGet(fc.tmpI0)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
	fc.c.localGet(fc.tmpI1)
	fc.c.mem(opI32Load, 2, offICSlotOffset)
	fc.c.op(opI32Add)
	fc.c.mem(opI64Load, 3, fc.abi.OffPropValue)
	fc.c.end()
	fc.c.localSet(fc.tmpRes)

	fc.emitDupIfRC(fc.tmpRes)

	if keepObj {
		fc.c.localGet(fc.tmpRes)
		fc.c.localSet(fc.stackSlot[ci.depth])
	} else {
		if !borrowed {
			fc.emitFreeKnownObj(stackObjSlot, fc.tmpPtr)
		}

		fc.c.localGet(fc.tmpRes)
		fc.c.localSet(stackObjSlot)
	}

	fc.c.br(1) // -> $done

	fc.popFrame()
	fc.c.end() // $slow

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
	fc.c.end() // $done
}

// emitGetField2SlowBorrowed runs qjs_rt_get_field_ic for a borrowed OpGetField2
// paired with a downstream OpCallMethod without duping an already-object receiver.
func (fc *funcCompiler) emitGetField2SlowBorrowed(ci *cfgInst, stackObjSlot uint32, forcedAtom uint32) {
	fc.emitUpdateCurPC()
	fc.mod.useRT(rtGetFieldIC)

	if !fc.borrowedIsThis || fc.fn.Strict {
		fc.c.localGet(paramCtx)
		fc.c.localGet(fc.borrowedObj)
	} else {
		// Sloppy `this`: if already JS_TAG_OBJECT, pass paramThisVal directly
		// (leaving stackObjSlot = JSUndefined); otherwise box once into stackObjSlot.
		fc.mod.useRT(rtPushThis)
		fc.c.localGet(paramThisVal)
		fc.c.u64Const(ObjectTagThreshold)
		fc.c.op(opI64LtU)
		fc.c.ifOpen(tVoid)
		fc.pushFrame(ctrlIf, -1)
		fc.c.localGet(paramCtx)
		fc.c.localGet(paramThisVal)
		fc.c.callRT(rtPushThis)
		fc.c.localTee(fc.tmpRes)
		fc.c.localSet(stackObjSlot)
		fc.emitCheckException(fc.tmpRes, ci.depth-1, ci.catches)
		fc.popFrame()
		fc.c.end()

		fc.c.localGet(paramCtx)
		fc.c.localGet(paramThisVal)
		fc.c.localGet(stackObjSlot)
		fc.c.localGet(paramThisVal)
		fc.c.u64Const(ObjectTagThreshold)
		fc.c.op(opI64GeU)
		fc.c.op(opSelect)
	}

	if forcedAtom != 0 {
		fc.c.i32Const(int32(forcedAtom))
	} else {
		fc.emitLoadAtom(ci)
	}

	fc.emitICPtr(ci)
	fc.c.callRT(rtGetFieldIC)
	fc.c.localSet(fc.tmpRes)
	fc.emitCheckException(fc.tmpRes, ci.depth, ci.catches)

	fc.c.localGet(fc.tmpRes)
	fc.c.localSet(fc.stackSlot[ci.depth])
}

func (fc *funcCompiler) emitGetFieldSlow(ci *cfgInst, keepObj bool, forcedAtom uint32) {
	objSlot := fc.stackSlot[ci.depth-1]

	// qjs_rt_get_field_ic(ctx, obj, atom, ic) borrows obj.
	// On exception, obj remains owned at stack[depth-1], so unwindDepth = depth.
	fc.emitUpdateCurPC()
	fc.mod.useRT(rtGetFieldIC)
	fc.c.localGet(paramCtx)
	fc.c.localGet(objSlot)

	if forcedAtom != 0 {
		fc.c.i32Const(int32(forcedAtom))
	} else {
		fc.emitLoadAtom(ci)
	}

	fc.emitICPtr(ci)
	fc.c.callRT(rtGetFieldIC)
	fc.c.localSet(fc.tmpRes)
	fc.emitCheckException(fc.tmpRes, ci.depth, ci.catches)

	if keepObj {
		fc.c.localGet(fc.tmpRes)
		fc.c.localSet(fc.stackSlot[ci.depth])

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

	fc.mod.needMemory = true
	fc.c.block(tVoid) // $done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.block(tVoid) // $slow
	fc.pushFrame(ctrlBlock, -1)

	fc.emitGuardICObjAndShape(objReadSlot, ci)
	// 4-way polymorphic match: qjs_rt_put_field_ic only caches own writable
	// non-length JS_PROP_NORMAL slots (holder_ptr is guaranteed 0).
	fc.emitIC4WayMatch()

	// Store val into *(objPtr->prop + slot_offset), freeing previous value.
	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
	fc.c.localGet(fc.tmpI1)
	fc.c.mem(opI32Load, 2, offICSlotOffset)
	fc.c.op(opI32Add)
	fc.c.localTee(fc.tmpI1)
	fc.c.mem(opI64Load, 3, fc.abi.OffPropValue)
	fc.c.localSet(fc.tmpOld)

	fc.c.localGet(fc.tmpI1)
	fc.c.localGet(valSlot)
	fc.c.mem(opI64Store, 3, fc.abi.OffPropValue)

	fc.emitFreeIfRC(fc.tmpOld)

	if !borrowed {
		fc.emitFreeKnownObj(stackObjSlot, fc.tmpPtr)
	}

	fc.c.br(1) // -> $done

	fc.popFrame()
	fc.c.end() // $slow

	if borrowed {
		fc.emitMaterializeBorrowedObj(stackObjSlot, fc.borrowedIsThis, ci.depth, ci.catches)
	}

	fc.emitPutFieldSlow(ci)

	fc.popFrame()
	fc.c.end() // $done
}

// emitGuardICGetReceiverAndShape validates paramICData != 0 and extracts either
// JSObject->shape->shape_id (for JS_TAG_OBJECT) or StringICShapeID (for
// primitive JS_TAG_STRING / JS_TAG_STRING_ROPE), branching to $slow at label 0
// otherwise. Populates tmpPtr, tmpI0 = shape_id, tmpI1 = &icData[ci.icIndex].
func (fc *funcCompiler) emitGuardICGetReceiverAndShape(objReadSlot uint32, ci *cfgInst) {
	fc.c.localGet(paramICData)
	fc.c.op(opI32Eqz)
	fc.c.brIf(0) // -> $slow

	fc.c.localGet(objReadSlot)
	fc.c.u64Const(ObjectTagThreshold)
	fc.c.op(opI64GeU)
	fc.c.ifOpen(tVoid) // inside if/else: label 1 = $slow

	fc.c.localGet(objReadSlot)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjShape)
	fc.c.mem(opI32Load, 2, fc.abi.OffShapeID)
	fc.c.localTee(fc.tmpI0)
	fc.c.op(opI32Eqz)
	fc.c.brIf(1) // -> $slow

	fc.c.elseOp()

	// Primitive JS_TAG_STRING (-7) or JS_TAG_STRING_ROPE (-6) -> StringICShapeID.
	fc.c.localGet(objReadSlot)
	fc.c.i64Const(32)
	fc.c.op(opI64ShrU)
	fc.c.op(opI32WrapI64)
	fc.c.i32Const(TagString)
	fc.c.op(opI32Sub)
	fc.c.i32Const(1)
	fc.c.op(opI32GtU)
	fc.c.brIf(1) // -> $slow

	fc.c.localGet(objReadSlot)
	fc.c.op(opI32WrapI64)
	fc.c.localSet(fc.tmpPtr)
	fc.c.i32Const(-2) // StringICShapeID (0xFFFFFFFE)
	fc.c.localSet(fc.tmpI0)

	fc.c.end()

	fc.c.localGet(paramICData)

	if off := uint32(ci.icIndex) * fc.abi.SizeofPropIC; off != 0 {
		fc.c.i32Const(int32(off))
		fc.c.op(opI32Add)
	}

	fc.c.localSet(fc.tmpI1)
}

// emitRecordCallIC records observed live bytecode callees on standalone Tier 1
// OpCall/OpTailCall sites into icData[ci.icIndex] for Tier 1.5 specialization.
// Monomorphic hits take a single load+compare with zero C calls.
func (fc *funcCompiler) emitRecordCallIC(ci *cfgInst, fnReg uint32) {
	fc.mod.needMemory = true
	fc.c.localGet(paramICData)
	fc.c.ifOpen(tVoid)
	fc.c.localGet(fnReg)
	fc.c.u64Const(ObjectTagThreshold)
	fc.c.op(opI64GeU)
	fc.c.ifOpen(tVoid)

	fc.c.localGet(paramICData)

	if off := uint32(ci.icIndex) * fc.abi.SizeofPropIC; off != 0 {
		fc.c.i32Const(int32(off))
		fc.c.op(opI32Add)
	}

	fc.c.localTee(fc.tmpI1)
	fc.c.mem(opI32Load, 2, offICShapeID)
	fc.c.localTee(fc.tmpI0)
	fc.c.localGet(fnReg)
	fc.c.op(opI32WrapI64)
	fc.c.op(opI32Ne)
	fc.c.localGet(fc.tmpI0)
	fc.c.i32Const(-1)
	fc.c.op(opI32Ne)
	fc.c.op(opI32And)
	fc.c.ifOpen(tVoid)

	fc.mod.useRT(rtRecordCallIC)
	fc.c.localGet(paramCtx)
	fc.c.localGet(fnReg)
	fc.c.localGet(fc.tmpI1)
	fc.c.callRT(rtRecordCallIC)

	fc.c.end()
	fc.c.end()
	fc.c.end()
}

// emitGuardICObjAndShape verifies paramICData != 0, objReadSlot is JS_TAG_OBJECT,
// and obj->shape->shape_id != 0 (branching to $slow at label 0 otherwise).
// Populates tmpPtr = JSObject*, tmpI0 = shape_id, tmpI1 = &icData[ci.icIndex].
func (fc *funcCompiler) emitGuardICObjAndShape(objReadSlot uint32, ci *cfgInst) {
	fc.c.localGet(paramICData)
	fc.c.op(opI32Eqz)
	fc.c.localGet(objReadSlot)
	fc.c.u64Const(ObjectTagThreshold)
	fc.c.op(opI64LtU)
	fc.c.op(opI32Or)
	fc.c.brIf(0) // -> $slow

	fc.c.localGet(objReadSlot)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjShape)
	fc.c.mem(opI32Load, 2, fc.abi.OffShapeID)
	fc.c.localTee(fc.tmpI0)
	fc.c.op(opI32Eqz)
	fc.c.brIf(0) // -> $slow (sid == 0 must never match uninitialized IC slot 0)

	fc.c.localGet(paramICData)

	if off := uint32(ci.icIndex) * fc.abi.SizeofPropIC; off != 0 {
		fc.c.i32Const(int32(off))
		fc.c.op(opI32Add)
	}

	fc.c.localSet(fc.tmpI1)
}

func (fc *funcCompiler) emitPutFieldSlow(ci *cfgInst) {
	objSlot := fc.stackSlot[ci.depth-2]
	valSlot := fc.stackSlot[ci.depth-1]

	// qjs_rt_put_field_ic(ctx, obj, atom, val, ic) consumes obj and val.
	fc.emitUpdateCurPC()
	fc.mod.useRT(rtPutFieldIC)
	fc.c.localGet(paramCtx)
	fc.c.localGet(objSlot)
	fc.emitLoadAtom(ci)
	fc.c.localGet(valSlot)
	fc.emitICPtr(ci)
	fc.c.callRT(rtPutFieldIC)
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
		fc.c.u64Const(gc.Value)
		fc.c.localSet(dst)

		return
	}

	// The variable still holds gc.Value while its guard cell is valid.
	fc.mod.needMemory = true
	fc.c.block(tVoid) // $done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.block(tVoid) // $changed
	fc.pushFrame(ctrlBlock, -1)

	fc.c.i32Const(int32(gc.CellAddr))
	fc.c.mem(opI32Load, 2, 0)
	fc.c.op(opI32Eqz)
	fc.c.brIf(0) // -> $changed
	fc.c.u64Const(gc.Value)
	fc.c.localSet(dst)
	fc.c.br(1) // -> $done

	fc.popFrame()
	fc.c.end() // $changed

	fc.emitGetVarIC(ci, undefOK)

	fc.popFrame()
	fc.c.end() // $done
}

// specGlobalConst returns the Tier 1.5 constant feedback of a global variable
// read site.
func (fc *funcCompiler) specGlobalConst(ci *cfgInst) (SpecGlobalConst, bool) {
	if fc.spec == nil || ci.icIndex < 0 || len(fc.spec.GlobalConsts) == 0 {
		return SpecGlobalConst{}, false
	}

	gc, ok := fc.spec.GlobalConsts[ci.icIndex]
	if !ok || gc.Value >= RefCountThreshold {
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

		if gc, ok := spec.GlobalConsts[ci.icIndex]; ok && gc.Value < RefCountThreshold {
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

	fc.mod.needMemory = true
	fc.c.block(tVoid) // $done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.block(tVoid) // $slow
	fc.pushFrame(ctrlBlock, -1)

	fc.emitGuardGlobalICTarget(ci)

	// Load *(target->prop + slot_offset) where tmpPtr = target JSObject*, tmpI1 = &icEntry,
	// tmpI0 = holder_ptr (0 = global_obj, 1 = global_var_obj).
	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
	fc.c.localGet(fc.tmpI1)
	fc.c.mem(opI32Load, 2, offICSlotOffset)
	fc.c.op(opI32Add)
	fc.c.mem(opI64Load, 3, fc.abi.OffPropValue)
	fc.c.localSet(fc.tmpRes)

	// Lexical global_var_obj entries must still check TDZ (JS_UNINITIALIZED).
	fc.c.localGet(fc.tmpI0)
	fc.c.ifOpen(tVoid)
	fc.c.localGet(fc.tmpRes)
	fc.c.u64Const(JSUninitialized)
	fc.c.op(opI64Eq)
	fc.c.brIf(1) // -> $slow (throws ReferenceError)
	fc.c.end()

	fc.emitDupIfRC(fc.tmpRes)
	fc.c.localGet(fc.tmpRes)
	fc.c.localSet(dst)
	fc.c.br(1) // -> $done

	fc.popFrame()
	fc.c.end() // $slow

	fc.emitGetVarSlow(ci, undefOK, dst, true)

	fc.popFrame()
	fc.c.end() // $done
}

func (fc *funcCompiler) emitGetVarSlow(ci *cfgInst, undefOK bool, dst uint32, useIC bool) {
	fc.emitUpdateCurPC()
	fc.c.localGet(paramCtx)
	fc.emitLoadAtom(ci)

	if undefOK {
		fc.c.i32Const(1)
	} else {
		fc.c.i32Const(0)
	}

	if useIC {
		fc.mod.useRT(rtGetVarIC)
		fc.emitICPtr(ci)
		fc.c.callRT(rtGetVarIC)
	} else {
		fc.mod.useRT(rtGetVar)
		fc.c.callRT(rtGetVar)
	}

	fc.c.localTee(fc.tmpRes)
	fc.c.localSet(dst)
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

	fc.mod.needMemory = true
	fc.c.block(tVoid) // $done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.block(tVoid) // $slow
	fc.pushFrame(ctrlBlock, -1)

	fc.emitGuardGlobalICTarget(ci)

	// Compute property slot address into rcPtr (reusing scratch i32).
	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
	fc.c.localGet(fc.tmpI1)
	fc.c.mem(opI32Load, 2, offICSlotOffset)
	fc.c.op(opI32Add)
	fc.c.localTee(fc.rcPtr)
	fc.c.mem(opI64Load, 3, fc.abi.OffPropValue)
	fc.c.localSet(fc.tmpOld)

	// Lexical global_var_obj entries must still check TDZ (JS_UNINITIALIZED).
	fc.c.localGet(fc.tmpI0)
	fc.c.ifOpen(tVoid)
	fc.c.localGet(fc.tmpOld)
	fc.c.u64Const(JSUninitialized)
	fc.c.op(opI64Eq)
	fc.c.brIf(1) // -> $slow (throws ReferenceError)
	fc.c.end()

	fc.c.localGet(fc.rcPtr)
	fc.c.localGet(valSlot)
	fc.c.mem(opI64Store, 3, fc.abi.OffPropValue)

	fc.emitFreeIfRC(fc.tmpOld)
	fc.c.br(1) // -> $done

	fc.popFrame()
	fc.c.end() // $slow

	fc.emitPutVarSlow(ci, false, valSlot, true)

	fc.popFrame()
	fc.c.end() // $done
}

func (fc *funcCompiler) emitPutVarSlow(ci *cfgInst, isInit bool, valSlot uint32, useIC bool) {
	fc.emitUpdateCurPC()
	fc.c.localGet(paramCtx)
	fc.emitLoadAtom(ci)
	fc.c.localGet(valSlot)

	if isInit {
		fc.c.i32Const(1)
	} else {
		fc.c.i32Const(0)
	}

	if useIC {
		fc.mod.useRT(rtPutVarIC)
		fc.emitICPtr(ci)
		fc.c.callRT(rtPutVarIC)
	} else {
		fc.mod.useRT(rtPutVar)
		fc.c.callRT(rtPutVar)
	}

	fc.emitCheckStatus(ci.depth-1, ci.catches)
}

// emitGuardGlobalICTarget verifies paramICData != 0, global_var_obj shape_id
// matches ic->e[0].shape_id (non-zero), and when holder_ptr == 0 verifies
// global_obj shape_id matches ic->e[0].proto_epoch (non-zero).
// Populates: tmpI1 = &icEntry, tmpI0 = holder_ptr (0=global_obj, 1=global_var_obj),
// tmpPtr = target JSObject* (global_obj or global_var_obj).
func (fc *funcCompiler) emitGuardGlobalICTarget(ci *cfgInst) {
	fc.c.localGet(paramICData)
	fc.c.op(opI32Eqz)
	fc.c.brIf(0) // -> $slow

	fc.c.localGet(paramICData)

	if off := uint32(ci.icIndex) * fc.abi.SizeofPropIC; off != 0 {
		fc.c.i32Const(int32(off))
		fc.c.op(opI32Add)
	}

	fc.c.localSet(fc.tmpI1)

	// Load ctx->global_var_obj (low 32 bits = JSObject*) and verify its shape_id.
	fc.c.localGet(paramCtx)
	fc.c.mem(opI32Load, 2, fc.abi.OffCtxGlobalVarObj)
	fc.c.localTee(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjShape)
	fc.c.mem(opI32Load, 2, fc.abi.OffShapeID)
	fc.c.localTee(fc.tmpI0)
	fc.c.op(opI32Eqz)
	fc.c.brIf(0) // -> $slow

	fc.c.localGet(fc.tmpI0)
	fc.c.localGet(fc.tmpI1)
	fc.c.mem(opI32Load, 2, offICShapeID)
	fc.c.op(opI32Ne)
	fc.c.brIf(0) // -> $slow

	// holder_ptr == 0 -> target is ctx->global_obj (must also check its shape_id).
	// holder_ptr == 1 -> target is ctx->global_var_obj (already in tmpPtr).
	fc.c.localGet(fc.tmpI1)
	fc.c.mem(opI32Load, 2, offICHolderPtr)
	fc.c.localTee(fc.tmpI0)
	fc.c.op(opI32Eqz)
	fc.c.ifOpen(tVoid) // inside if: label 1 is $slow
	fc.c.localGet(paramCtx)
	fc.c.mem(opI32Load, 2, fc.abi.OffCtxGlobalObj)
	fc.c.localTee(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjShape)
	fc.c.mem(opI32Load, 2, fc.abi.OffShapeID)
	fc.c.localTee(fc.rcCnt)
	fc.c.op(opI32Eqz)
	fc.c.brIf(1) // -> $slow
	fc.c.localGet(fc.rcCnt)
	fc.c.localGet(fc.tmpI1)
	fc.c.mem(opI32Load, 2, offICProtoEpoch)
	fc.c.op(opI32Ne)
	fc.c.brIf(1) // -> $slow
	fc.c.end()
}
