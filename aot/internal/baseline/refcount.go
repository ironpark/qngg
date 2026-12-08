package baseline

// ownState describes the static reference-count ownership state of one value
// slot during abstract verification.
type ownState uint8

const (
	ownEmpty ownState = iota // slot is dead / not holding a live reference
	ownOwned                 // slot holds one owned JSValue (must be freed or moved)
)

// rcContract describes the reference-count ownership behavior of one runtime
// helper or instruction on exception unwind.
type rcContract struct {
	// popOwned is the number of owned stack operands consumed (popped) by the
	// operation. On error (JS_EXCEPTION), these consumed operands are ALREADY
	// freed by the callee unless keepOnError > 0.
	popOwned int
	// keepOnError is the number of leading popped operands that are NOT freed
	// by the helper on exception (e.g. borrowed obj in get_field / get_array_el
	// which remains on the stack for the unwind path to free).
	keepOnError int
	// canThrow indicates whether the operation can produce JS_EXCEPTION.
	canThrow bool
}

// emitDupIfRC emits: if uint64(val) >= RefCountThreshold { call qjs_rt_dup_value(val) }.
// valLocal must be an i64 local holding the JSValue.
func (fc *funcCompiler) emitDupIfRC(valLocal uint32) {
	fc.mod.useRT(rtDupValue)
	fc.c.localGet(valLocal)
	fc.c.u64Const(RefCountThreshold)
	fc.c.op(opI64GeU)
	fc.c.ifOpen(tVoid)
	fc.c.localGet(valLocal)
	fc.c.callRT(rtDupValue)
	fc.c.end()
}

// emitFreeIfRC emits: if uint64(val) >= RefCountThreshold { call qjs_rt_free_value(ctx, val) }.
// valLocal must be an i64 local holding the owned JSValue.
func (fc *funcCompiler) emitFreeIfRC(valLocal uint32) {
	fc.mod.useRT(rtFreeValue)
	fc.c.localGet(valLocal)
	fc.c.u64Const(RefCountThreshold)
	fc.c.op(opI64GeU)
	fc.c.ifOpen(tVoid)
	fc.c.localGet(paramCtx)
	fc.c.localGet(valLocal)
	fc.c.callRT(rtFreeValue)
	fc.c.end()
}

// emitReplaceLocal replaces an owned i64 local dstLocal with newValLocal
// (consuming newValLocal and freeing the previous value of dstLocal if RC).
func (fc *funcCompiler) emitReplaceLocal(dstLocal, newValLocal uint32) {
	fc.c.localGet(dstLocal)
	fc.c.localSet(fc.tmpOld)
	fc.c.localGet(newValLocal)
	fc.c.localSet(dstLocal)
	fc.emitFreeIfRC(fc.tmpOld)
}

func (fc *funcCompiler) emitLoadSlotBorrowed(vrMap map[int]int, locals []uint32, idx int, dstLocal uint32) {
	if vrIdx, ok := vrMap[idx]; ok {
		fc.mod.needMemory = true
		fc.c.localGet(fc.capVR[vrIdx])
		fc.c.mem(opI64Load, 3, fc.abi.OffVarRefValue)
		fc.c.localSet(dstLocal)

		return
	}

	fc.c.localGet(locals[idx])
	fc.c.localSet(dstLocal)
}

func (fc *funcCompiler) emitStoreSlot(vrMap map[int]int, locals []uint32, idx int, newValLocal uint32) {
	if vrIdx, ok := vrMap[idx]; ok {
		fc.mod.needMemory = true
		fc.c.localGet(fc.capVR[vrIdx])
		fc.c.mem(opI64Load, 3, fc.abi.OffVarRefValue)
		fc.c.localSet(fc.tmpOld)

		fc.c.localGet(fc.capVR[vrIdx])
		fc.c.localGet(newValLocal)
		fc.c.mem(opI64Store, 3, fc.abi.OffVarRefValue)

		fc.emitFreeIfRC(fc.tmpOld)

		return
	}

	fc.emitReplaceLocal(locals[idx], newValLocal)
}

// emitLoadVarBorrowed loads local var idx (normal or captured detached JSVarRef)
// into dstLocal without duping.
func (fc *funcCompiler) emitLoadVarBorrowed(idx int, dstLocal uint32) {
	fc.emitLoadSlotBorrowed(fc.locVarRef, fc.varLocal, idx, dstLocal)
}

// emitStoreVar stores owned newValLocal into local var idx, freeing the previous value.
func (fc *funcCompiler) emitStoreVar(idx int, newValLocal uint32) {
	fc.emitStoreSlot(fc.locVarRef, fc.varLocal, idx, newValLocal)
}

// emitLoadArgBorrowed loads arg idx (normal or captured detached JSVarRef) into dstLocal.
func (fc *funcCompiler) emitLoadArgBorrowed(idx int, dstLocal uint32) {
	fc.emitLoadSlotBorrowed(fc.argVarRef, fc.argLocal, idx, dstLocal)
}

// emitStoreArg stores owned newValLocal into arg idx, freeing the previous value.
func (fc *funcCompiler) emitStoreArg(idx int, newValLocal uint32) {
	fc.emitStoreSlot(fc.argVarRef, fc.argLocal, idx, newValLocal)
}

// emitLoadOuterVarRefPtr loads *var_refs[idx]->pvalue (an i32 pointer in
// linear memory) into fc.tmpPtr.
func (fc *funcCompiler) emitLoadOuterVarRefPtr(idx int) {
	fc.mod.needMemory = true
	fc.c.localGet(fc.outerVarRefs)
	fc.c.mem(opI32Load, 2, uint32(idx)*4)
	fc.c.mem(opI32Load, 2, fc.abi.OffVarRefPValue)
	fc.c.localSet(fc.tmpPtr)
}
