package baseline

import "github.com/ironpark/qngg/aot/internal/rtabi"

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

// emitDupIfRC increments the refcount of valLocal iff JS_VALUE_HAS_REF_COUNT(val).
// When abi.RefcountNegOffset != 0, increments JSMallocBlockHeader.ref_count inline
// in shared linear memory with zero C calls; otherwise calls qjs_rt_dup_value.
func (fc *funcCompiler) emitDupIfRC(valLocal uint32) {
	fc.c.localGet(valLocal)
	fc.c.u64Const(rtabi.RefCountThreshold)
	fc.c.op(opI64GeU)
	fc.c.ifOpen(tVoid)

	if fc.abi.RefcountNegOffset != 0 {
		fc.mod.needMemory = true
		fc.c.localGet(valLocal)
		fc.c.op(opI32WrapI64)
		fc.c.i32Const(int32(fc.abi.RefcountNegOffset))
		fc.c.op(opI32Sub)
		fc.c.localTee(fc.rcPtr)
		fc.c.localGet(fc.rcPtr)
		fc.c.mem(opI32Load, 2, 0)
		fc.c.i32Const(1)
		fc.c.op(opI32Add)
		fc.c.mem(opI32Store, 2, 0)
	} else {
		fc.mod.useRT(rtabi.DupValue)
		fc.c.localGet(valLocal)
		fc.c.callRT(rtabi.DupValue)
	}

	fc.c.end()
}

// emitFreeIfRC releases one owned reference to valLocal iff JS_VALUE_HAS_REF_COUNT(val).
// When abi.RefcountNegOffset != 0, decrements JSMallocBlockHeader.ref_count inline
// when ref_count > 1 and calls qjs_rt_free_value only on the final reference (rc <= 1).
func (fc *funcCompiler) emitFreeIfRC(valLocal uint32) {
	fc.c.localGet(valLocal)
	fc.c.u64Const(rtabi.RefCountThreshold)
	fc.c.op(opI64GeU)
	fc.c.ifOpen(tVoid)
	fc.emitFreeKnownRC(valLocal, 0, false)
	fc.c.end()
}

// emitFreeKnownObj releases an owned JS_TAG_OBJECT value whose unwrapped
// linear-memory pointer is already held in objPtrLocal.
func (fc *funcCompiler) emitFreeKnownObj(objLocal, objPtrLocal uint32) {
	fc.emitFreeKnownRC(objLocal, objPtrLocal, true)
}

func (fc *funcCompiler) emitFreeKnownRC(valLocal, ptrLocal uint32, hasPtr bool) {
	fc.mod.useRT(rtabi.FreeValue)

	if fc.abi.RefcountNegOffset == 0 {
		fc.c.localGet(paramCtx)
		fc.c.localGet(valLocal)
		fc.c.callRT(rtabi.FreeValue)

		return
	}

	fc.mod.needMemory = true

	if hasPtr {
		fc.c.localGet(ptrLocal)
	} else {
		fc.c.localGet(valLocal)
		fc.c.op(opI32WrapI64)
	}

	fc.c.i32Const(int32(fc.abi.RefcountNegOffset))
	fc.c.op(opI32Sub)
	fc.c.localTee(fc.rcPtr)
	fc.c.mem(opI32Load, 2, 0)
	fc.c.i32Const(1)
	fc.c.op(opI32Sub)
	fc.c.localTee(fc.rcCnt)
	fc.c.i32Const(0)
	fc.c.op(opI32GtS)
	fc.c.ifOpen(tVoid)
	fc.c.localGet(fc.rcPtr)
	fc.c.localGet(fc.rcCnt)
	fc.c.mem(opI32Store, 2, 0)
	fc.c.elseOp()
	fc.c.localGet(paramCtx)
	fc.c.localGet(valLocal)
	fc.c.callRT(rtabi.FreeValue)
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
		fc.emitVarRefPtr(vrIdx)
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
		fc.emitVarRefPtr(vrIdx)
		fc.c.mem(opI64Load, 3, fc.abi.OffVarRefValue)
		fc.c.localSet(fc.tmpOld)

		fc.emitVarRefPtr(vrIdx)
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
	if _, isCap := fc.locVarRef[idx]; !isCap && fc.varRepOf(idx) == repNonRC {
		fc.c.localGet(newValLocal)
		fc.c.localSet(fc.varLocal[idx])

		return
	}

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
