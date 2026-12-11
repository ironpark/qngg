package baseline

import (
	"slices"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
)

// assignLoopVerLocals allocates Wasm locals for all versioned loops in fc.
func (fc *funcCompiler) assignLoopVerLocals() {
	if len(fc.versionedLoops) == 0 {
		return
	}

	// Deterministic allocation order by header block ID.
	headers := make([]int, 0, len(fc.versionedLoops))
	for h := range fc.versionedLoops {
		headers = append(headers, h)
	}

	slices.Sort(headers)

	for _, h := range headers {
		lp := fc.versionedLoops[h]
		fc.assignOneLoopLocals(lp)
	}
}

func (fc *funcCompiler) assignOneLoopLocals(lp *versionedLoop) {
	fc.assignLoopHoistedLocals(lp)
	fc.assignLoopSpecLocals(lp)
}

func (fc *funcCompiler) assignLoopHoistedLocals(lp *versionedLoop) {
	for i := range lp.arrays {
		a := &lp.arrays[i]
		a.objPtrLocal = fc.allocLocal(tI32)
		a.ptrLocal = fc.allocLocal(tI32)
		a.cntLocal = fc.allocLocal(tI32)

		if a.hasLen {
			a.lenLocal = fc.allocLocal(tI64)
			if lp.specUnbox {
				a.lenI32Local = fc.allocLocal(tI32)
			}
		}

		if lp.wantTAVersion {
			a.kindLocal = fc.allocLocal(tI32)
		}
	}

	for i := range lp.objs {
		o := &lp.objs[i]
		o.objPtrLocal = fc.allocLocal(tI32)
		o.propPtrLocal = fc.allocLocal(tI32)

		if o.shapeID == 0 {
			o.sidLocal = fc.allocLocal(tI32)
			for j := range o.sites {
				o.sites[j].slotOffLocal = fc.allocLocal(tI32)
			}
		}
	}
}

func (fc *funcCompiler) assignLoopSpecLocals(lp *versionedLoop) {
	for i := range lp.numSources {
		if lp.numSources[i].isI32 {
			lp.numSources[i].i32Local = fc.allocLocal(tI32)
		} else {
			lp.numSources[i].f64Local = fc.allocLocal(tF64)
		}
	}

	for i := range lp.promoted {
		if lp.promoted[i].isI32 {
			lp.promoted[i].i32Local = fc.allocLocal(tI32)
		} else {
			lp.promoted[i].f64Local = fc.allocLocal(tF64)
		}
	}

	for i := range lp.sunkFields {
		sf := &lp.sunkFields[i]
		if sf.shapeID == 0 {
			sf.slotOffLocal = fc.allocLocal(tI32)
		}

		if sf.isI32 {
			sf.i32Local = fc.allocLocal(tI32)
			sf.saveLocal = fc.allocLocal(tI32)
		} else {
			sf.f64Local = fc.allocLocal(tF64)
			sf.saveLocal = fc.allocLocal(tF64)
		}
	}

	if !lp.specUnbox {
		lp.needRefreshLocal = fc.allocLocal(tI32)
	}

	if lp.coarsenInt {
		lp.intCntLocal = fc.allocLocal(tI32)
	}

	for i := range lp.savedMuts {
		sm := &lp.savedMuts[i]
		switch {
		case sm.promoted >= 0 && lp.promoted[sm.promoted].isI32:
			sm.saveLocal = fc.allocLocal(tI32)
		case sm.promoted >= 0 || sm.rep == repF64:
			sm.saveLocal = fc.allocLocal(tF64)
		case sm.rep == repI32:
			sm.saveLocal = fc.allocLocal(tI32)
		default:
			sm.saveLocal = fc.allocLocal(tI64)
		}
	}

	if lp.bce != nil {
		lp.bce.itersLocal = fc.allocLocal(tI64)
		if lp.bce.countdownDstArr >= 0 {
			lp.bce.preGrowIdxLocal = fc.allocLocal(tI32)
		}

		if lp.hasPrescanArr() {
			lp.bce.prescanIdxLocal = fc.allocLocal(tI32)
			lp.bce.prescanEndLocal = fc.allocLocal(tI32)
		}
	}
}

// curTypes returns the active type info (loop-local during specUnbox fast-loop
// emission, function-wide otherwise).
func (fc *funcCompiler) curTypes() *funcTypeInfo {
	if fc.activeLoop != nil && fc.activeLoop.types != nil {
		return fc.activeLoop.types
	}

	return fc.types
}

func (fc *funcCompiler) edgeTargetEntryTypes(target *cfgBlock) []valType {
	if fc.activeLoop != nil && fc.activeLoop.types != nil && fc.activeLoop.bodySet[target.id] {
		return fc.activeLoop.types.blockEntry[target.id]
	}

	return fc.types.blockEntry[target.id]
}

func (fc *funcCompiler) isBlockTarget(target *cfgBlock) bool {
	if target.fwdPreds >= 2 || target.isCatchEntry {
		return true
	}

	return target.id < len(fc.versionedExit) && fc.versionedExit[target.id]
}

func (fc *funcCompiler) activeLoopNeedsExitSync(target *cfgBlock) bool {
	return fc.activeLoop != nil && fc.activeLoop.specUnbox &&
		!fc.activeLoop.bodySet[target.id] &&
		(len(fc.activeLoop.promoted) > 0 || len(fc.activeLoop.sunkFields) > 0 || fc.activeLoop.coarsenInt)
}

func (fc *funcCompiler) isLoopPromotedVar(isArg bool, idx int) bool {
	if fc.activeLoop == nil || !fc.activeLoop.specUnbox {
		return false
	}

	if isArg {
		if _, ok := fc.activeLoop.promotedArgMap[idx]; ok {
			return true
		}

		_, isNum := fc.activeLoop.numSourceIdx[invSource{kind: invArg, idx: idx}]

		return isNum
	}

	if _, ok := fc.activeLoop.promotedLocMap[idx]; ok {
		return true
	}

	_, isNum := fc.activeLoop.numSourceIdx[invSource{kind: invLoc, idx: idx}]

	return isNum
}

// emitVersionedLoop lowers a versioned natural loop with outer exit blocks,
// fast dense-array version, optional TypedArray version, and standard fallback.
func (fc *funcCompiler) emitVersionedLoop(lp *versionedLoop) {
	for _, w := range lp.outerDomKids {
		fc.versionedExit[w] = true
		fc.c.block(tVoid)
		fc.pushFrame(ctrlBlock, w)
	}

	// Version 1: Dense JS_CLASS_ARRAY (and/or hoisted objects/VarRefs/args).
	fc.emitOneLoopVersion(lp, loopVerDense)

	// Version 2: Hoisted TypedArray fast loop.
	if lp.wantTAVersion {
		fc.emitOneLoopVersion(lp, loopVerTypedArray)
	}

	// Fallback: standard baseline loop lowering.
	fc.emittingLoopBody = lp.bodySet
	fc.c.loop(tVoid)
	fc.pushFrame(ctrlLoop, lp.header)
	fc.emitStructuredNodeWithin(lp.header, fc.cfg.blocks[lp.header].mergeKids)
	fc.popFrame()
	fc.c.end()
	fc.emittingLoopBody = nil
	fc.c.op(opUnreachable)

	// Close outer exit blocks and emit each post-loop subtree once.
	for _, w := range slices.Backward(lp.outerDomKids) {
		fc.popFrame()
		fc.c.end()
		fc.versionedExit[w] = false
		fc.emitStructuredTree(w)
	}
}

func (fc *funcCompiler) emitOneLoopVersion(lp *versionedLoop, kind loopVerKind) {
	fc.c.block(tVoid) // $bail
	fc.pushFrame(ctrlLoopBail, lp.header)

	fc.emitLoopGuards(lp, kind)

	fc.activeLoop = lp
	fc.activeLoopKind = kind
	fc.emittingLoopBody = lp.bodySet

	origDisableInt := fc.opt.DisableInterrupts
	if lp.coarsenInt {
		fc.opt.DisableInterrupts = true
	}

	if lp.specUnbox {
		fc.c.block(tVoid) // $mid_bail: single shared restore+sync epilogue outside hot loop
		fc.pushFrame(ctrlLoopMidBail, lp.header)
	}

	fc.c.loop(tVoid)
	fc.pushFrame(ctrlLoop, lp.header)
	fc.emitStructuredNodeWithin(lp.header, fc.cfg.blocks[lp.header].mergeKids)
	fc.popFrame()
	fc.c.end()

	fc.opt.DisableInterrupts = origDisableInt

	if lp.specUnbox {
		fc.c.op(opUnreachable)
		fc.popFrame()
		fc.c.end() // $mid_bail

		fc.emitLoopRestoreSaves()
		fc.emitLoopExitSync()
		fc.c.br(fc.frameDepth(ctrlLoopBail, lp.header))
	} else {
		fc.c.op(opUnreachable)
	}

	fc.activeLoop = nil
	fc.activeLoopKind = loopVerNone
	fc.emittingLoopBody = nil

	fc.popFrame()
	fc.c.end() // $bail
}

// emitLoopGuards emits all pre-loop invariant checks and caches pointers/counts/
// unboxed values into lp's Wasm locals, branching to ctrlLoopBail on any failure.
func (fc *funcCompiler) emitLoopGuards(lp *versionedLoop, kind loopVerKind) {
	fc.mod.needMemory = true
	bailDepth := fc.frameDepth(ctrlLoopBail, lp.header)

	for i := range lp.arrays {
		a := &lp.arrays[i]
		if kind == loopVerDense {
			allowEmpty := lp.bce != nil && lp.bce.countdownDstArr == i
			fc.emitGuardDenseArray(lp, a, allowEmpty, bailDepth)
		} else {
			fc.emitGuardTypedArray(lp, a, bailDepth)
		}
	}

	for _, pair := range lp.aliasPairs {
		fc.c.localGet(lp.arrays[pair.a].objPtrLocal)
		fc.c.localGet(lp.arrays[pair.b].objPtrLocal)
		fc.c.op(opI32Eq)
		fc.c.brIf(bailDepth)
	}

	for i := range lp.objs {
		fc.emitGuardHoistedObj(&lp.objs[i], bailDepth)
	}

	for _, pair := range lp.objAliasPairs {
		fc.c.localGet(lp.objs[pair.a].objPtrLocal)
		fc.c.localGet(lp.objs[pair.b].objPtrLocal)
		fc.c.op(opI32Eq)
		fc.c.brIf(bailDepth)
	}

	if !lp.specUnbox {
		return
	}

	fc.emitLoopGuardSunkFields(lp, bailDepth)
	fc.emitLoopGuardNumSources(lp, bailDepth)
	fc.emitLoopGuardPromotedVars(lp, bailDepth)

	if lp.coarsenInt {
		fc.emitLoopGuardInterruptCounter(lp, bailDepth)
	}

	if lp.bce != nil {
		fc.emitLoopBCEGuards(lp, kind)
	}
}

func (fc *funcCompiler) emitLoopGuardNumSources(lp *versionedLoop, bailDepth uint32) {
	for i := range lp.numSources {
		ns := &lp.numSources[i]
		fc.emitLoadInvSource(ns.src, fc.tmpA)

		if ns.isI32 {
			fc.emitUnboxI32OrBail(fc.tmpA, ns.i32Local, bailDepth)

			continue
		}

		fc.emitUnboxNumberToF64OrSlow(fc.tmpA, ns.f64Local, bailDepth)

		if i < len(lp.safeBoundNumSrc) && lp.safeBoundNumSrc[i] {
			// Require bound <= INT32_MAX (and not NaN) so `i < bound` implies `i + 1` cannot overflow i32.
			fc.c.localGet(ns.f64Local)
			fc.c.f64Const(2147483647.0)
			fc.c.op(opF64Le)
			fc.c.op(opI32Eqz)
			fc.c.brIf(bailDepth)
		}
	}
}

func (fc *funcCompiler) emitLoopGuardPromotedVars(lp *versionedLoop, bailDepth uint32) {
	for i := range lp.promoted {
		pv := &lp.promoted[i]
		if pv.isArg {
			fc.c.localGet(fc.argLocal[pv.idx])
			fc.c.localSet(fc.tmpA)

			if pv.isI32 {
				fc.emitUnboxI32OrBail(fc.tmpA, pv.i32Local, bailDepth)
			} else {
				fc.emitUnboxNumberToF64OrSlow(fc.tmpA, pv.f64Local, bailDepth)
			}

			continue
		}

		fc.emitLoopGuardPromotedLocal(pv, bailDepth)
	}
}

func (fc *funcCompiler) emitLoopGuardPromotedLocal(pv *promotedVar, bailDepth uint32) {
	rep := fc.varRepOf(pv.idx)
	if pv.isI32 && rep == repF64 {
		if pv.liveIn {
			fc.c.localGet(fc.varF64[pv.idx])
			fc.c.fc(fcI32TruncSatF64S)
			fc.c.localTee(pv.i32Local)
			fc.c.op(opF64ConvertI32S)
			fc.c.localGet(fc.varF64[pv.idx])
			fc.c.op(opF64Ne)
			fc.c.localGet(fc.varF64[pv.idx])
			fc.c.op(opI64ReinterpretF64)
			fc.c.u64Const(0x8000000000000000)
			fc.c.op(opI64Eq)
			fc.c.op(opI32Or)
			fc.c.brIf(bailDepth)
		}

		return
	}

	fc.c.localGet(fc.varLocal[pv.idx])
	fc.c.localSet(fc.tmpA)

	if pv.liveIn {
		if pv.isI32 {
			fc.emitUnboxI32OrBail(fc.tmpA, pv.i32Local, bailDepth)
		} else {
			fc.emitUnboxNumberToF64OrSlow(fc.tmpA, pv.f64Local, bailDepth)
		}

		return
	}

	if rep == repAny {
		// Dead-out local: ensure canonical slot holds neither an RC value
		// (so epilogue free is a no-op) nor JSUninitialized (preserving TDZ).
		fc.c.localGet(fc.tmpA)
		fc.c.u64Const(rtabi.RefCountThreshold)
		fc.c.op(opI64GeU)
		fc.c.localGet(fc.tmpA)
		fc.c.u64Const(rtabi.JSUninitialized)
		fc.c.op(opI64Eq)
		fc.c.op(opI32Or)
		fc.c.brIf(bailDepth)
	}
}

func (fc *funcCompiler) emitUnboxI32OrBail(srcI64, dstI32, bailDepth uint32) {
	fc.c.localGet(srcI64)
	fc.c.u64Const(1 << 32)
	fc.c.op(opI64GeU)
	fc.c.brIf(bailDepth)
	fc.c.localGet(srcI64)
	fc.c.op(opI32WrapI64)
	fc.c.localSet(dstI32)
}

func (fc *funcCompiler) emitLoopGuardInterruptCounter(lp *versionedLoop, bailDepth uint32) {
	// Cache ctx->interrupt_counter in a Wasm local (pre-biased by +1 so the
	// first header check matches backedge-only decrement semantics). Check
	// before emitLoopBCEGuards so countdown pre-extension never runs if this
	// guard bails.
	fc.c.localGet(paramCtx)
	fc.c.mem(opI32Load, 2, fc.abi.OffCtxInterruptCounter)
	fc.c.localTee(fc.tmpI0)
	fc.c.i32Const(0)
	fc.c.op(opI32LeS)
	fc.c.localGet(fc.tmpI0)
	fc.c.i32Const(0x7fffffff)
	fc.c.op(opI32Eq)
	fc.c.op(opI32Or)
	fc.c.brIf(bailDepth)

	fc.c.localGet(fc.tmpI0)
	fc.c.i32Const(1)
	fc.c.op(opI32Add)
	fc.c.localSet(lp.intCntLocal)
}

func (fc *funcCompiler) emitLoadInvSource(src invSource, dstI64 uint32) {
	switch src.kind {
	case invArg:
		fc.c.localGet(fc.argLocal[src.idx])
		fc.c.localSet(dstI64)
	case invLoc:
		fc.c.localGet(fc.varLocal[src.idx])
		fc.c.localSet(dstI64)
	case invThis:
		fc.c.localGet(paramThisVal)
		fc.c.localSet(dstI64)
	case invVarRef:
		fc.emitLoadOuterVarRefPtr(src.idx)
		fc.c.localGet(fc.tmpPtr)
		fc.c.mem(opI64Load, 3, 0)
		fc.c.localSet(dstI64)
	}
}

func (fc *funcCompiler) emitGuardDenseArray(lp *versionedLoop, a *hoistedArray, allowEmpty bool, bailDepth uint32) {
	fc.emitLoadInvSource(a.src, fc.tmpA)

	fc.c.localGet(fc.tmpA)
	fc.c.u64Const(rtabi.ObjectTagThreshold)
	fc.c.op(opI64LtU)
	fc.c.brIf(bailDepth)

	fc.c.localGet(fc.tmpA)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(a.objPtrLocal)
	fc.c.mem(opI32Load16U, 1, fc.abi.OffObjClassID)
	fc.c.i32Const(int32(fc.abi.ClassArray))
	fc.c.op(opI32Ne)
	fc.c.brIf(bailDepth)

	fc.c.localGet(a.objPtrLocal)
	fc.c.mem(opI32Load8U, 0, fc.abi.OffObjFastArrayByte)
	fc.c.i32Const(int32(fc.abi.MaskObjFastArray))
	fc.c.op(opI32And)
	fc.c.op(opI32Eqz)
	fc.c.brIf(bailDepth)

	fc.c.localGet(a.objPtrLocal)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjArrayCount)
	fc.c.localTee(a.cntLocal)

	if (a.hasGet || a.hasPut) && !allowEmpty {
		fc.c.op(opI32Eqz)
		fc.c.brIf(bailDepth)
	} else {
		fc.c.op(opDrop)
	}

	fc.c.localGet(a.objPtrLocal)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjArrayValues)
	fc.c.localSet(a.ptrLocal)

	if a.hasLen {
		fc.c.localGet(a.objPtrLocal)
		fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
		fc.c.mem(opI64Load, 3, fc.abi.OffPropValue)
		fc.c.localSet(a.lenLocal)

		if lp.specUnbox {
			fc.c.localGet(a.lenLocal)
			fc.c.u64Const(1 << 32)
			fc.c.op(opI64GeU)
			fc.c.brIf(bailDepth)
			fc.c.localGet(a.lenLocal)
			fc.c.op(opI32WrapI64)
			fc.c.localSet(a.lenI32Local)
		}
	}
}

func (fc *funcCompiler) emitGuardTypedArray(lp *versionedLoop, a *hoistedArray, bailDepth uint32) {
	fc.emitLoadInvSource(a.src, fc.tmpA)

	fc.c.localGet(fc.tmpA)
	fc.c.u64Const(rtabi.ObjectTagThreshold)
	fc.c.op(opI64LtU)
	fc.c.brIf(bailDepth)

	fc.c.localGet(fc.tmpA)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(a.objPtrLocal)
	fc.c.mem(opI32Load16U, 1, fc.abi.OffObjClassID)
	fc.c.i32Const(int32(fc.abi.ClassUint8CArray))
	fc.c.op(opI32Sub)
	fc.c.localTee(a.kindLocal)
	fc.c.i32Const(11)
	fc.c.op(opI32GtU)
	fc.c.brIf(bailDepth)

	if lp.specI32 {
		// Speculative i32 loops only accept signed-i32-safe TypedArrays (Uint8C..Int32).
		fc.c.localGet(a.kindLocal)
		fc.c.i32Const(5)
		fc.c.op(opI32GtU)
		fc.c.brIf(bailDepth)

		if lp.hasPostMutPut && a.hasPut {
			// Uint8C store can still bail on non-int32; reject it when post-mutation stores must be bailout-free.
			fc.c.localGet(a.kindLocal)
			fc.c.op(opI32Eqz)
			fc.c.brIf(bailDepth)
		}
	} else {
		// Reject BigInt64 (7), BigUint64 (8), Float16 (9).
		fc.c.localGet(a.kindLocal)
		fc.c.i32Const(7)
		fc.c.op(opI32Sub)
		fc.c.i32Const(3)
		fc.c.op(opI32LtU)
		fc.c.brIf(bailDepth)

		if lp.hasPostMutPut && a.hasPut {
			// Require Float32Array (10) or Float64Array (11) so post-mutation TA stores cannot bail.
			fc.c.localGet(a.kindLocal)
			fc.c.i32Const(10)
			fc.c.op(opI32LtU)
			fc.c.brIf(bailDepth)
		}
	}

	// Require 0 < count < 0x80000000 (signed > 0; rejects empty/detached/shrunk).
	fc.c.localGet(a.objPtrLocal)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjArrayCount)
	fc.c.localTee(a.cntLocal)
	fc.c.i32Const(0)
	fc.c.op(opI32LeS)
	fc.c.brIf(bailDepth)

	// Check ArrayBuffer not detached (and not immutable if written).
	fc.c.localGet(a.objPtrLocal)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjArrayTypedArray)
	fc.c.mem(opI32Load, 2, fc.abi.OffTypedArrayBuffer)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjArrayBuffer)
	fc.c.localTee(fc.tmpPtr)
	fc.c.mem(opI32Load8U, 0, fc.abi.OffArrayBufferDetached)
	fc.c.brIf(bailDepth)

	if a.hasPut {
		fc.c.localGet(fc.tmpPtr)
		fc.c.mem(opI32Load8U, 0, fc.abi.OffArrayBufferImmutable)
		fc.c.brIf(bailDepth)
	}

	fc.c.localGet(a.objPtrLocal)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjArrayPtr)
	fc.c.localSet(a.ptrLocal)

	if a.hasLen {
		if lp.specUnbox {
			fc.c.localGet(a.cntLocal)
			fc.c.localSet(a.lenI32Local)
		} else {
			fc.c.localGet(a.cntLocal)
			fc.c.op(opI64ExtendI32U)
			fc.c.localSet(a.lenLocal)
		}
	}
}

func (fc *funcCompiler) emitGuardHoistedObj(o *hoistedObj, bailDepth uint32) {
	fc.emitLoadInvSource(o.src, fc.tmpA)

	fc.c.localGet(fc.tmpA)
	fc.c.u64Const(rtabi.ObjectTagThreshold)
	fc.c.op(opI64LtU)
	fc.c.brIf(bailDepth)

	fc.c.localGet(fc.tmpA)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(o.objPtrLocal)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjShape)
	fc.c.mem(opI32Load, 2, fc.abi.OffShapeID)
	fc.c.localTee(fc.tmpI0)

	if o.shapeID != 0 {
		fc.c.i32Const(int32(o.shapeID))
		fc.c.op(opI32Ne)
		fc.c.brIf(bailDepth)
	} else {
		fc.c.op(opI32Eqz)
		fc.c.localGet(paramICData)
		fc.c.op(opI32Eqz)
		fc.c.op(opI32Or)
		fc.c.brIf(bailDepth)

		fc.c.localGet(fc.tmpI0)
		fc.c.localSet(o.sidLocal)

		for j := range o.sites {
			s := &o.sites[j]

			fc.c.localGet(paramICData)

			if off := uint32(s.icIndex) * fc.abi.SizeofPropIC; off != 0 {
				fc.c.i32Const(int32(off))
				fc.c.op(opI32Add)
			}

			fc.c.localTee(fc.tmpI1)
			fc.c.mem(opI32Load, 2, rtabi.OffICShapeID)
			fc.c.localGet(o.sidLocal)
			fc.c.op(opI32Ne)
			fc.c.localGet(fc.tmpI1)
			fc.c.mem(opI32Load, 2, rtabi.OffICHolderPtr)
			fc.c.op(opI32Or)
			fc.c.brIf(bailDepth)

			fc.c.localGet(fc.tmpI1)
			fc.c.mem(opI32Load, 2, rtabi.OffICSlotOffset)
			fc.c.localSet(s.slotOffLocal)
		}
	}

	fc.c.localGet(o.objPtrLocal)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
	fc.c.localSet(o.propPtrLocal)
}

func (fc *funcCompiler) mutVarStorageReg(lp *versionedLoop, sm *savedMutVar) uint32 {
	switch {
	case sm.promoted >= 0 && lp.promoted[sm.promoted].isI32:
		return lp.promoted[sm.promoted].i32Local
	case sm.promoted >= 0:
		return lp.promoted[sm.promoted].f64Local
	case sm.rep == repF64:
		return fc.varF64[sm.idx]
	case sm.rep == repI32:
		return fc.varI32[sm.idx]
	default:
		return fc.varLocal[sm.idx]
	}
}

// emitLoopHeaderSaves snapshots all loop-mutated locals/args at the top of a
// specUnbox loop header so any mid-iteration bailout restores exact entry state,
// and performs the register-only interrupt countdown when coarsenInt is enabled.
func (fc *funcCompiler) emitLoopHeaderSaves() {
	lp := fc.activeLoop
	if lp == nil || !lp.specUnbox {
		return
	}

	if lp.coarsenInt {
		fc.emitCoarsenedLoopInterruptCheck(lp)
	}

	for i := range lp.savedMuts {
		sm := &lp.savedMuts[i]
		fc.c.localGet(fc.mutVarStorageReg(lp, sm))
		fc.c.localSet(sm.saveLocal)
	}

	for i := range lp.sunkFields {
		sf := &lp.sunkFields[i]
		if sf.isI32 {
			fc.c.localGet(sf.i32Local)
		} else {
			fc.c.localGet(sf.f64Local)
		}

		fc.c.localSet(sf.saveLocal)
	}
}

func hasInnerBackedge(cfg *funcCFG, lp *versionedLoop) bool {
	for _, bID := range lp.bodyBlocks {
		for _, s := range cfg.blocks[bID].succs {
			if s.id <= bID && s.id != lp.header {
				return true
			}
		}
	}

	return false
}

func (fc *funcCompiler) emitFlushLoopInterruptCounter(lp *versionedLoop) {
	fc.mod.needMemory = true
	fc.c.localGet(paramCtx)
	fc.c.localGet(lp.intCntLocal)
	fc.c.mem(opI32Store, 2, fc.abi.OffCtxInterruptCounter)
}

func (fc *funcCompiler) emitCoarsenedLoopInterruptCheck(lp *versionedLoop) {
	fc.mod.needMemory = true
	fc.mod.useRT(rtabi.PollInterrupt)

	fc.c.localGet(lp.intCntLocal)
	fc.c.i32Const(1)
	fc.c.op(opI32Sub)
	fc.c.localTee(lp.intCntLocal)
	fc.c.i32Const(0)
	fc.c.op(opI32LeS)
	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)

	fc.c.localGet(paramCtx)
	fc.c.i32Const(0)
	fc.c.mem(opI32Store, 2, fc.abi.OffCtxInterruptCounter)

	fc.emitLoopSpecBudgetAccelerate()

	fc.curPC = fc.cfg.insts[fc.cfg.blocks[lp.header].start].inst.PC
	fc.emitUpdateCurPC()
	fc.c.localGet(paramCtx)
	fc.c.callRT(rtabi.PollInterrupt)
	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.emitLoopExitSync()
	fc.emitOnException(0, nil)
	fc.popFrame()
	fc.c.end()

	fc.c.localGet(paramCtx)
	fc.c.mem(opI32Load, 2, fc.abi.OffCtxInterruptCounter)
	fc.c.localSet(lp.intCntLocal)

	fc.popFrame()
	fc.c.end()
}

func (fc *funcCompiler) emitLoopSpecBudgetAccelerate() {
	if !fc.opt.EnableSpeculate || fc.spec != nil || fc.cfg.icCount <= 0 || !fc.abi.HasSpeculate() {
		return
	}

	off := fc.abi.OffFuncBCAOTSpecBudget
	fc.c.localGet(fc.fnBytecode)
	fc.c.mem(opI32Load, 2, off)
	fc.c.i32Const(1)
	fc.c.op(opI32GtU)
	fc.c.ifOpen(tVoid)
	fc.c.localGet(fc.fnBytecode)
	fc.c.i32Const(1)
	fc.c.mem(opI32Store, 2, off)
	fc.c.end()
}

func (fc *funcCompiler) emitLoopRestoreSaves() {
	lp := fc.activeLoop
	for i := range lp.savedMuts {
		sm := &lp.savedMuts[i]
		fc.c.localGet(sm.saveLocal)
		fc.c.localSet(fc.mutVarStorageReg(lp, sm))
	}

	for i := range lp.sunkFields {
		sf := &lp.sunkFields[i]
		fc.c.localGet(sf.saveLocal)

		if sf.isI32 {
			fc.c.localSet(sf.i32Local)
		} else {
			fc.c.localSet(sf.f64Local)
		}
	}
}

// emitLoopExitSync writes all live-in loop-promoted locals/args back into
// their canonical boxed varLocal/argLocal slots before leaving a specUnbox loop.
func (fc *funcCompiler) emitLoopExitSync() {
	lp := fc.activeLoop
	if lp == nil || !lp.specUnbox {
		return
	}

	for i := range lp.promoted {
		pv := &lp.promoted[i]
		if !pv.liveIn {
			continue
		}

		if pv.isI32 {
			if !pv.isArg && fc.varRepOf(pv.idx) == repF64 {
				fc.c.localGet(pv.i32Local)
				fc.c.op(opF64ConvertI32S)
				fc.c.localSet(fc.varF64[pv.idx])

				continue
			}

			fc.c.localGet(pv.i32Local)
			fc.c.op(opI64ExtendI32U)

			if pv.isArg {
				fc.c.localSet(fc.argLocal[pv.idx])
			} else {
				fc.c.localSet(fc.varLocal[pv.idx])
			}

			continue
		}

		fc.emitBoxNumberF64(pv.f64Local)

		if pv.isArg {
			fc.c.localSet(fc.argLocal[pv.idx])
		} else {
			fc.c.localSet(fc.varLocal[pv.idx])
		}
	}

	fc.emitFlushSunkFields(lp)

	if lp.coarsenInt {
		fc.emitFlushLoopInterruptCounter(lp)
	}
}

func (fc *funcCompiler) emitLoopGuardSunkFields(lp *versionedLoop, bailDepth uint32) {
	for i := range lp.sunkFields {
		sf := &lp.sunkFields[i]
		o := &lp.objs[sf.objIdx]

		if sf.shapeID == 0 {
			// Verify PutField IC entry 0 matches observed shape_id (guarantees
			// own writable non-length JS_PROP_NORMAL data property).
			fc.c.localGet(paramICData)

			if off := uint32(sf.putICIndex) * fc.abi.SizeofPropIC; off != 0 {
				fc.c.i32Const(int32(off))
				fc.c.op(opI32Add)
			}

			fc.c.localTee(fc.tmpI1)
			fc.c.mem(opI32Load, 2, rtabi.OffICShapeID)
			fc.c.localGet(o.sidLocal)
			fc.c.op(opI32Ne)
			fc.c.localGet(fc.tmpI1)
			fc.c.mem(opI32Load, 2, rtabi.OffICHolderPtr)
			fc.c.op(opI32Or)
			fc.c.brIf(bailDepth)

			fc.c.localGet(fc.tmpI1)
			fc.c.mem(opI32Load, 2, rtabi.OffICSlotOffset)
			fc.c.localSet(sf.slotOffLocal)

			fc.c.localGet(o.propPtrLocal)
			fc.c.localGet(sf.slotOffLocal)
			fc.c.op(opI32Add)
			fc.c.mem(opI64Load, 3, fc.abi.OffPropValue)
		} else {
			fc.c.localGet(o.propPtrLocal)
			fc.c.mem(opI64Load, 3, sf.slotOffset+fc.abi.OffPropValue)
		}

		fc.c.localSet(fc.tmpA)

		if sf.isI32 {
			fc.emitUnboxI32OrBail(fc.tmpA, sf.i32Local, bailDepth)
		} else {
			fc.emitUnboxNumberToF64OrSlow(fc.tmpA, sf.f64Local, bailDepth)
		}
	}
}

func (fc *funcCompiler) emitFlushSunkFields(lp *versionedLoop) {
	if len(lp.sunkFields) == 0 {
		return
	}

	fc.mod.needMemory = true

	for i := range lp.sunkFields {
		sf := &lp.sunkFields[i]
		o := &lp.objs[sf.objIdx]

		fc.c.localGet(o.propPtrLocal)

		if sf.shapeID == 0 {
			fc.c.localGet(sf.slotOffLocal)
			fc.c.op(opI32Add)
		}

		if sf.isI32 {
			fc.c.localGet(sf.i32Local)
			fc.c.op(opI64ExtendI32U)
		} else {
			fc.emitBoxNumberF64(sf.f64Local)
		}

		if sf.shapeID != 0 {
			fc.c.mem(opI64Store, 3, sf.slotOffset+fc.abi.OffPropValue)
		} else {
			fc.c.mem(opI64Store, 3, fc.abi.OffPropValue)
		}
	}
}

// emitLoopBailout aborts the current specUnbox iteration (before any heap
// mutation), frees any live RC operand-stack temporaries, and branches to the
// shared ctrlLoopMidBail epilogue outside the loop (which restores saved locals,
// syncs canonical slots, flushes interrupt counter, and branches to ctrlLoopBail).
// Borrowed operand slots (plan.skipPush[i]) are written with non-RC JSUndefined
// in emitBlockBody (compile.go), matching emitStackWaterfall's unwind invariant,
// so emitFreeIfRC on those slots is a guaranteed no-op.
func (fc *funcCompiler) emitLoopBailout(unwindDepth int) {
	for s := range unwindDepth {
		if s < len(fc.curInTypes) && fc.curInTypes[s] == vtAny {
			fc.emitFreeIfRC(fc.stackSlot[s])
		}
	}

	fc.c.br(fc.frameDepth(ctrlLoopMidBail, fc.activeLoop.header))
}

func (fc *funcCompiler) hasLiveRCStackBefore(unwindDepth, skipSlot int) bool {
	for s := range unwindDepth {
		if s == skipSlot {
			continue
		}

		if s < len(fc.curInTypes) && fc.curInTypes[s] == vtAny {
			return true
		}
	}

	return false
}

// emitLoopBailIf branches to ctrlLoopMidBail if the i32 condition on top of the
// Wasm stack is nonzero, using a single bare br_if when no live RC stack slots
// need freeing.
func (fc *funcCompiler) emitLoopBailIf(unwindDepth int) {
	if !fc.hasLiveRCStackBefore(unwindDepth, -1) {
		fc.c.brIf(fc.frameDepth(ctrlLoopMidBail, fc.activeLoop.header))

		return
	}

	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.emitLoopBailout(unwindDepth)
	fc.popFrame()
	fc.c.end()
}

// emitRefreshHoisted re-validates and reloads cached pointers/counts/lengths
// after a cold slow C call inside a Level 1 fast loop (zero hot-path cost).
func (fc *funcCompiler) emitRefreshHoisted() {
	lp := fc.activeLoop
	if lp == nil || lp.specUnbox {
		return
	}

	fc.mod.needMemory = true

	for i := range lp.arrays {
		a := &lp.arrays[i]
		if fc.activeLoopKind == loopVerDense {
			fc.emitRefreshDenseArray(a)
		} else {
			fc.emitRefreshTypedArray(a)
		}
	}

	for i := range lp.objs {
		fc.emitRefreshHoistedObj(&lp.objs[i])
	}
}

func (fc *funcCompiler) emitRefreshDenseArray(a *hoistedArray) {
	fc.emitLoadInvSource(a.src, fc.tmpA)

	fc.c.block(tVoid) // $done
	fc.c.block(tVoid) // $invalid

	fc.c.localGet(fc.tmpA)
	fc.c.u64Const(rtabi.ObjectTagThreshold)
	fc.c.op(opI64LtU)
	fc.c.brIf(0)

	fc.c.localGet(fc.tmpA)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(fc.tmpPtr)
	fc.c.mem(opI32Load16U, 1, fc.abi.OffObjClassID)
	fc.c.i32Const(int32(fc.abi.ClassArray))
	fc.c.op(opI32Ne)
	fc.c.brIf(0)

	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI32Load8U, 0, fc.abi.OffObjFastArrayByte)
	fc.c.i32Const(int32(fc.abi.MaskObjFastArray))
	fc.c.op(opI32And)
	fc.c.op(opI32Eqz)
	fc.c.brIf(0)

	fc.c.localGet(fc.tmpPtr)
	fc.c.localSet(a.objPtrLocal)
	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjArrayCount)
	fc.c.localSet(a.cntLocal)
	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjArrayValues)
	fc.c.localSet(a.ptrLocal)

	if a.hasLen {
		fc.c.localGet(fc.tmpPtr)
		fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
		fc.c.mem(opI64Load, 3, fc.abi.OffPropValue)
		fc.c.localSet(a.lenLocal)
	}

	fc.c.br(1) // -> $done
	fc.c.end() // $invalid

	fc.c.i32Const(0)
	fc.c.localSet(a.cntLocal)
	fc.c.i32Const(0)
	fc.c.localSet(a.objPtrLocal)

	fc.c.end() // $done
}

func (fc *funcCompiler) emitRefreshTypedArray(a *hoistedArray) {
	fc.emitLoadInvSource(a.src, fc.tmpA)

	fc.c.block(tVoid) // $done
	fc.c.block(tVoid) // $invalid

	fc.c.localGet(fc.tmpA)
	fc.c.u64Const(rtabi.ObjectTagThreshold)
	fc.c.op(opI64LtU)
	fc.c.brIf(0)

	fc.c.localGet(fc.tmpA)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(fc.tmpPtr)
	fc.c.mem(opI32Load16U, 1, fc.abi.OffObjClassID)
	fc.c.i32Const(int32(fc.abi.ClassUint8CArray))
	fc.c.op(opI32Sub)
	fc.c.localGet(a.kindLocal)
	fc.c.op(opI32Ne)
	fc.c.brIf(0)

	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjArrayTypedArray)
	fc.c.mem(opI32Load, 2, fc.abi.OffTypedArrayBuffer)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjArrayBuffer)
	fc.c.localTee(fc.tmpI0)
	fc.c.mem(opI32Load8U, 0, fc.abi.OffArrayBufferDetached)
	fc.c.brIf(0)

	if a.hasPut {
		fc.c.localGet(fc.tmpI0)
		fc.c.mem(opI32Load8U, 0, fc.abi.OffArrayBufferImmutable)
		fc.c.brIf(0)
	}

	fc.c.localGet(fc.tmpPtr)
	fc.c.localSet(a.objPtrLocal)
	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjArrayCount)
	fc.c.localTee(a.cntLocal)
	fc.c.i32Const(0)
	fc.c.op(opI32LeS)
	fc.c.brIf(0)

	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjArrayPtr)
	fc.c.localSet(a.ptrLocal)

	if a.hasLen {
		fc.c.localGet(a.cntLocal)
		fc.c.op(opI64ExtendI32U)
		fc.c.localSet(a.lenLocal)
	}

	fc.c.br(1) // -> $done
	fc.c.end() // $invalid

	fc.c.i32Const(0)
	fc.c.localSet(a.cntLocal)
	fc.c.i32Const(0)
	fc.c.localSet(a.objPtrLocal)

	fc.c.end() // $done
}

func (fc *funcCompiler) emitRefreshHoistedObj(o *hoistedObj) {
	fc.emitLoadInvSource(o.src, fc.tmpA)

	fc.c.block(tVoid) // $done
	fc.c.block(tVoid) // $invalid

	fc.c.localGet(fc.tmpA)
	fc.c.u64Const(rtabi.ObjectTagThreshold)
	fc.c.op(opI64LtU)
	fc.c.brIf(0)

	fc.c.localGet(fc.tmpA)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjShape)
	fc.c.mem(opI32Load, 2, fc.abi.OffShapeID)

	if o.shapeID != 0 {
		fc.c.i32Const(int32(o.shapeID))
	} else {
		fc.c.localGet(o.sidLocal)
	}

	fc.c.op(opI32Ne)
	fc.c.brIf(0)

	fc.c.localGet(fc.tmpPtr)
	fc.c.localSet(o.objPtrLocal)
	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
	fc.c.localSet(o.propPtrLocal)

	fc.c.br(1) // -> $done
	fc.c.end() // $invalid

	fc.c.i32Const(0)
	fc.c.localSet(o.propPtrLocal)

	fc.c.end() // $done
}

// loopL1OpMayCallJS reports whether ci inside a Level 1 (non-specUnbox) fast
// loop can invoke ToPrimitive (valueOf/toString/@@toPrimitive) on a vtAny
// JS_TAG_OBJECT operand and therefore mutate hoisted arrays/objects/VarRefs.
func (fc *funcCompiler) loopL1OpMayCallJS(ci *cfgInst) bool {
	if fc.activeLoop == nil || fc.activeLoop.specUnbox {
		return false
	}

	d := ci.depth

	switch ci.inst.Op {
	case qjsbc.OpAdd, qjsbc.OpSub, qjsbc.OpMul, qjsbc.OpDiv, qjsbc.OpMod, qjsbc.OpPow,
		qjsbc.OpShl, qjsbc.OpSar, qjsbc.OpShr, qjsbc.OpAnd, qjsbc.OpXor, qjsbc.OpOr,
		qjsbc.OpLt, qjsbc.OpLte, qjsbc.OpGt, qjsbc.OpGte,
		qjsbc.OpEq, qjsbc.OpNeq:
		return fc.inType(d-2) == vtAny || fc.inType(d-1) == vtAny
	case qjsbc.OpNeg, qjsbc.OpPlus, qjsbc.OpInc, qjsbc.OpDec,
		qjsbc.OpPostInc, qjsbc.OpPostDec, qjsbc.OpNot, qjsbc.OpToPropkey2:
		return fc.inType(d-1) == vtAny
	case qjsbc.OpIncLoc, qjsbc.OpDecLoc:
		return fc.varRepOf(int(ci.inst.A)) == repAny
	case qjsbc.OpAddLoc:
		return fc.varRepOf(int(ci.inst.A)) == repAny || fc.inType(d-1) == vtAny
	case qjsbc.OpCall, qjsbc.OpCallMethod:
		return true
	default:
		return false
	}
}

// emitLoopL1PreCheck records in lp.needRefreshLocal whether any vtAny input to
// ci is a JS_TAG_OBJECT (the only ES2023 values that can invoke user JS during
// ToPrimitive). Returns true when emitLoopL1PostRefresh must follow emitInst.
func (fc *funcCompiler) emitLoopL1PreCheck(ci *cfgInst) bool {
	if !fc.loopL1OpMayCallJS(ci) {
		return false
	}

	lp := fc.activeLoop
	d := ci.depth
	first := true

	emitCheckObj := func(reg uint32) {
		fc.c.localGet(reg)
		fc.c.u64Const(rtabi.ObjectTagThreshold)
		fc.c.op(opI64GeU)

		if !first {
			fc.c.op(opI32Or)
		}

		first = false
	}

	switch ci.inst.Op {
	case qjsbc.OpAdd, qjsbc.OpSub, qjsbc.OpMul, qjsbc.OpDiv, qjsbc.OpMod, qjsbc.OpPow,
		qjsbc.OpShl, qjsbc.OpSar, qjsbc.OpShr, qjsbc.OpAnd, qjsbc.OpXor, qjsbc.OpOr,
		qjsbc.OpLt, qjsbc.OpLte, qjsbc.OpGt, qjsbc.OpGte,
		qjsbc.OpEq, qjsbc.OpNeq:
		aReg, bReg, _, _ := fc.binOperandRegs(d-2, d-1)
		if fc.inType(d-2) == vtAny {
			emitCheckObj(aReg)
		}

		if fc.inType(d-1) == vtAny {
			emitCheckObj(bReg)
		}
	case qjsbc.OpNeg, qjsbc.OpPlus, qjsbc.OpInc, qjsbc.OpDec,
		qjsbc.OpPostInc, qjsbc.OpPostDec, qjsbc.OpNot, qjsbc.OpToPropkey2:
		reg := fc.stackSlot[d-1]
		if fc.activeUnaryBorrow.valid {
			reg = fc.activeUnaryBorrow.reg
		}

		emitCheckObj(reg)
	case qjsbc.OpIncLoc, qjsbc.OpDecLoc:
		fc.emitLoadVarBorrowed(int(ci.inst.A), fc.tmpA)
		emitCheckObj(fc.tmpA)
	case qjsbc.OpAddLoc:
		if fc.varRepOf(int(ci.inst.A)) == repAny {
			fc.emitLoadVarBorrowed(int(ci.inst.A), fc.tmpA)
			emitCheckObj(fc.tmpA)
		}

		if fc.inType(d-1) == vtAny {
			emitCheckObj(fc.stackSlot[d-1])
		}
	case qjsbc.OpCall, qjsbc.OpCallMethod:
		// An inlined call's $inline_bailout fallback may execute arbitrary JS;
		// always refresh hoisted caches after the call in Level 1.
		fc.c.i32Const(1)
		fc.c.localSet(lp.needRefreshLocal)

		return true
	}

	if first {
		return false
	}

	fc.c.localSet(lp.needRefreshLocal)

	return true
}

func (fc *funcCompiler) emitLoopL1PostRefresh() {
	fc.c.localGet(fc.activeLoop.needRefreshLocal)
	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.emitRefreshHoisted()
	fc.popFrame()
	fc.c.end()
}
