package baseline

// Phase 3 inline property caches (QJSAOTPropIC, 2-way polymorphic, 32 bytes per
// site: two 16-byte QJSAOTPropICEntry records at +0 and +16):
//
//	+0  shape_id    (u32): 0 = empty, 0xFFFFFFFF = megamorphic, 1..0xFFFFFFFE = valid
//	+4  slot_offset (u32): byte offset into holder->prop
//	+8  proto_epoch (u32): JSRuntime.proto_epoch at fill (0 for own property)
//	+12 holder_ptr  (u32): 0 for own property; JSObject* of prototype holder
//
// ABA safety: sid == 0 always misses (cannot match empty slot 0 or post-overflow
// uncacheable shapes); valid sid in 1..0xFFFFFFFE never matches megamorphic
// 0xFFFFFFFF. Prototype hits verify both sid and rt->proto_epoch before
// dereferencing holder_ptr.

const (
	propICSize      uint32 = 32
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

func (fc *funcCompiler) icFastEnabled(ci *cfgInst) bool {
	return fc.opt.EnableICFastPath && ci.icIndex >= 0 && fc.abi.hasPropIC()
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

	if fc.icFastEnabled(ci) {
		fc.emitGetFieldIC(ci, keepObj, forcedAtom)

		return
	}

	fc.emitGetFieldSlow(ci, keepObj, forcedAtom)
}

// emitGetFieldIC lowers OpGetField, OpGetField2, and OpGetLength with an inline
// monomorphic + 2-way polymorphic JSShape IC (own data properties and prototype
// chain properties/methods).
func (fc *funcCompiler) emitGetFieldIC(ci *cfgInst, keepObj bool, forcedAtom uint32) {
	stackObjSlot := fc.stackSlot[ci.depth-1]
	borrowed := fc.hasBorrowedObj && !keepObj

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

	// 2-way polymorphic match: on hit, tmpI1 points to matching QJSAOTPropICEntry.
	fc.c.block(tVoid) // $hit (0=$hit, 1=$slow, 2=$done)
	fc.c.localGet(fc.tmpI0)
	fc.c.localGet(fc.tmpI1)
	fc.c.mem(opI32Load, 2, offICShapeID)
	fc.c.op(opI32Eq)
	fc.c.brIf(0) // -> $hit (entry 0)

	fc.c.localGet(fc.tmpI0)
	fc.c.localGet(fc.tmpI1)
	fc.c.mem(opI32Load, 2, propICEntrySize+offICShapeID)
	fc.c.op(opI32Ne)
	fc.c.brIf(1) // -> $slow (miss or megamorphic)

	fc.c.localGet(fc.tmpI1)
	fc.c.i32Const(int32(propICEntrySize))
	fc.c.op(opI32Add)
	fc.c.localSet(fc.tmpI1)
	fc.c.end() // $hit

	// Shared property load for entry 0 or entry 1.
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
		fc.emitMaterializeBorrowedObj(stackObjSlot, fc.borrowedIsThis, ci.depth-1, ci.catches)
	}

	fc.emitGetFieldSlow(ci, keepObj, forcedAtom)

	fc.popFrame()
	fc.c.end() // $done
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

	// 2-way polymorphic match: qjs_rt_put_field_ic only caches own writable
	// non-length JS_PROP_NORMAL slots (holder_ptr is guaranteed 0).
	fc.c.block(tI32) // $hit returns slot_offset (0=$hit, 1=$slow, 2=$done)
	fc.c.localGet(fc.tmpI0)
	fc.c.localGet(fc.tmpI1)
	fc.c.mem(opI32Load, 2, offICShapeID)
	fc.c.op(opI32Eq)
	fc.c.ifOpen(tVoid)
	fc.c.localGet(fc.tmpI1)
	fc.c.mem(opI32Load, 2, offICSlotOffset)
	fc.c.br(1) // -> $hit with slot_offset
	fc.c.end()

	fc.c.localGet(fc.tmpI0)
	fc.c.localGet(fc.tmpI1)
	fc.c.mem(opI32Load, 2, propICEntrySize+offICShapeID)
	fc.c.op(opI32Ne)
	fc.c.brIf(1) // -> $slow (miss or megamorphic)

	fc.c.localGet(fc.tmpI1)
	fc.c.mem(opI32Load, 2, propICEntrySize+offICSlotOffset)
	fc.c.end() // $hit (slot_offset i32 on Wasm stack)

	// Store val into *(objPtr->prop + slot_offset), freeing previous value.
	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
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
