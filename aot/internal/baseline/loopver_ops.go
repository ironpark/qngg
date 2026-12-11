package baseline

import (
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
)

// emitLoopVerInst intercepts local/arg/VarRef/step/propkey ops promoted inside
// a specUnbox fast loop. Returns true if ci was lowered here.
func (fc *funcCompiler) emitLoopVerInst(ci *cfgInst) bool {
	lp := fc.activeLoop
	if lp == nil || !lp.specUnbox {
		return false
	}

	if fc.emitLoopVerLocalInst(lp, ci) {
		return true
	}

	return fc.emitLoopVerArgOrOpInst(lp, ci)
}

func (fc *funcCompiler) emitLoopVerLocalInst(lp *versionedLoop, ci *cfgInst) bool {
	in := ci.inst
	idx := int(in.A)
	d := ci.depth

	switch in.Op {
	case qjsbc.OpGetLoc, qjsbc.OpGetLocCheck:
		if pIdx, ok := lp.promotedLocMap[idx]; ok {
			fc.emitLoopLoadPromoted(&lp.promoted[pIdx], d)

			return true
		}

		return fc.emitLoopLoadNumSource(lp, d)
	case qjsbc.OpPutLoc, qjsbc.OpSetLoc, qjsbc.OpPutLocCheck:
		if pIdx, ok := lp.promotedLocMap[idx]; ok {
			fc.emitLoopStorePromoted(&lp.promoted[pIdx], d-1)

			return true
		}
	case qjsbc.OpIncLoc, qjsbc.OpDecLoc:
		if pIdx, ok := lp.promotedLocMap[idx]; ok {
			fc.emitLoopStepPromotedLocal(lp, &lp.promoted[pIdx], idx, in.Op == qjsbc.OpIncLoc, ci.depth)

			return true
		}
	case qjsbc.OpAddLoc:
		if pIdx, ok := lp.promotedLocMap[idx]; ok {
			fc.emitLoopAddPromotedLocal(&lp.promoted[pIdx], d-1, ci.depth)

			return true
		}
	}

	return false
}

func (fc *funcCompiler) emitLoopLoadPromoted(pv *promotedVar, dstSlot int) {
	if pv.isI32 {
		fc.c.localGet(pv.i32Local)
		fc.c.localSet(fc.stackI32[dstSlot])
	} else {
		fc.c.localGet(pv.f64Local)
		fc.c.localSet(fc.stackF64[dstSlot])
	}
}

func (fc *funcCompiler) emitLoopStorePromoted(pv *promotedVar, srcSlot int) {
	if pv.isI32 {
		fc.c.localGet(fc.stackI32[srcSlot])
		fc.c.localSet(pv.i32Local)
	} else {
		fc.emitPushStackF64(srcSlot, fc.inType(srcSlot))
		fc.c.localSet(pv.f64Local)
	}
}

func (fc *funcCompiler) emitLoopLoadNumSource(lp *versionedLoop, dstSlot int) bool {
	nsIdx, ok := lp.numSourceInst[fc.curInstIdx]
	if !ok {
		return false
	}

	ns := &lp.numSources[nsIdx]
	if ns.isI32 {
		fc.c.localGet(ns.i32Local)
		fc.c.localSet(fc.stackI32[dstSlot])
	} else {
		fc.c.localGet(ns.f64Local)
		fc.c.localSet(fc.stackF64[dstSlot])
	}

	return true
}

func (fc *funcCompiler) emitLoopStepPromotedLocal(
	lp *versionedLoop,
	pv *promotedVar,
	idx int,
	isInc bool,
	unwindDepth int,
) {
	if pv.isI32 {
		if lp.isSafeNoOvfLoc(idx) || lp.hasI32Proof(fc.curInstIdx, i32ProofNoOvf) {
			delta := int32(1)
			if !isInc {
				delta = -1
			}

			fc.c.localGet(pv.i32Local)
			fc.c.i32Const(delta)
			fc.c.op(opI32Add)
			fc.c.localSet(pv.i32Local)
		} else {
			fc.emitLoopSpecI32Step(pv.i32Local, pv.i32Local, isInc, unwindDepth)
		}

		return
	}

	fc.c.localGet(pv.f64Local)

	if isInc {
		fc.c.f64Const(1.0)
	} else {
		fc.c.f64Const(-1.0)
	}

	fc.c.op(opF64Add)
	fc.c.localSet(pv.f64Local)
}

func (fc *funcCompiler) emitLoopAddPromotedLocal(pv *promotedVar, srcSlot, unwindDepth int) {
	if pv.isI32 {
		fc.emitLoopSpecI32AddSub(pv.i32Local, fc.stackI32[srcSlot], pv.i32Local, true, unwindDepth)

		return
	}

	fc.c.localGet(pv.f64Local)
	fc.emitPushStackF64(srcSlot, fc.inType(srcSlot))
	fc.c.op(opF64Add)
	fc.c.localSet(pv.f64Local)
}

func (fc *funcCompiler) emitLoopVerArgOrOpInst(lp *versionedLoop, ci *cfgInst) bool {
	if fc.emitLoopVerI32Op(ci) || fc.emitLoopVerSunkFieldInst(lp, ci) {
		return true
	}

	in := ci.inst
	idx := int(in.A)
	d := ci.depth

	switch in.Op {
	case qjsbc.OpToPropkey2:
		if lp.propkeyInst[fc.curInstIdx] && fc.outType(d-1) == vtInt32 {
			fc.emitLoopSpecToPropkey2(ci)

			return true
		}
	case qjsbc.OpGetArg:
		if pIdx, ok := lp.promotedArgMap[idx]; ok {
			fc.emitLoopLoadPromoted(&lp.promoted[pIdx], d)

			return true
		}

		return fc.emitLoopLoadNumSource(lp, d)
	case qjsbc.OpPutArg, qjsbc.OpSetArg:
		if pIdx, ok := lp.promotedArgMap[idx]; ok {
			fc.emitLoopStorePromoted(&lp.promoted[pIdx], d-1)

			return true
		}
	case qjsbc.OpReturn, qjsbc.OpReturnUndef:
		fc.emitFlushSunkFields(lp)

		if lp.coarsenInt {
			fc.emitFlushLoopInterruptCounter(lp)
		}

		return false
	case qjsbc.OpGetVarRef:
		return fc.emitLoopLoadNumSource(lp, d)
	}

	return false
}

func (fc *funcCompiler) emitLoopVerSunkFieldInst(lp *versionedLoop, ci *cfgInst) bool {
	sfIdx, ok := lp.sunkFieldInsts[fc.curInstIdx]
	if !ok {
		return false
	}

	sf := &lp.sunkFields[sfIdx]
	d := ci.depth

	switch ci.inst.Op {
	case qjsbc.OpGetField:
		if !fc.hasBorrowedObj {
			fc.emitFreeKnownObj(fc.stackSlot[d-1], lp.objs[sf.objIdx].objPtrLocal)
		}

		if sf.isI32 {
			fc.c.localGet(sf.i32Local)
			fc.c.localSet(fc.stackI32[d-1])
		} else {
			fc.c.localGet(sf.f64Local)
			fc.c.localSet(fc.stackF64[d-1])
		}

		return true
	case qjsbc.OpGetField2:
		if sf.isI32 {
			fc.c.localGet(sf.i32Local)
			fc.c.localSet(fc.stackI32[d])
		} else {
			fc.c.localGet(sf.f64Local)
			fc.c.localSet(fc.stackF64[d])
		}

		return true
	case qjsbc.OpPutField:
		if sf.isI32 {
			fc.c.localGet(fc.stackI32[d-1])
			fc.c.localSet(sf.i32Local)
		} else {
			fc.emitPushStackF64(d-1, fc.inType(d-1))
			fc.c.localSet(sf.f64Local)
		}

		if !fc.hasBorrowedObj {
			fc.emitFreeKnownObj(fc.stackSlot[d-2], lp.objs[sf.objIdx].objPtrLocal)
		}

		return true
	default:
		return false
	}
}

func (fc *funcCompiler) emitLoopVerI32Op(ci *cfgInst) bool {
	op := ci.inst.Op
	d := ci.depth

	switch op {
	case qjsbc.OpAdd, qjsbc.OpSub, qjsbc.OpMul, qjsbc.OpShr:
		if fc.inType(d-2) != vtInt32 || fc.inType(d-1) != vtInt32 || fc.outType(d-2) != vtInt32 {
			return false
		}

		a, b := fc.stackI32[d-2], fc.stackI32[d-1]

		switch op {
		case qjsbc.OpAdd:
			fc.emitLoopSpecI32AddSub(a, b, a, true, d)
		case qjsbc.OpSub:
			fc.emitLoopSpecI32AddSub(a, b, a, false, d)
		case qjsbc.OpMul:
			fc.emitLoopSpecI32Mul(a, b, a, d)
		case qjsbc.OpShr:
			fc.emitLoopSpecI32Shr(a, b, a, d)
		}

		return true
	case qjsbc.OpNeg:
		if fc.inType(d-1) == vtInt32 && fc.outType(d-1) == vtInt32 {
			fc.emitLoopSpecI32Neg(fc.stackI32[d-1], fc.stackI32[d-1], d)

			return true
		}
	case qjsbc.OpInc, qjsbc.OpDec:
		if fc.inType(d-1) == vtInt32 && fc.outType(d-1) == vtInt32 {
			fc.emitLoopSpecI32Step(fc.stackI32[d-1], fc.stackI32[d-1], op == qjsbc.OpInc, d)

			return true
		}
	case qjsbc.OpPostInc, qjsbc.OpPostDec:
		if fc.inType(d-1) == vtInt32 && fc.outType(d-1) == vtInt32 && fc.outType(d) == vtInt32 {
			fc.emitLoopSpecI32Step(fc.stackI32[d-1], fc.stackI32[d], op == qjsbc.OpPostInc, d)

			return true
		}
	}

	return false
}

func (lp *versionedLoop) hasI32Proof(instIdx int, flag i32OpProof) bool {
	return lp != nil && lp.i32Proof != nil && lp.i32Proof[instIdx]&flag == flag
}

func (fc *funcCompiler) emitLoopSpecI32AddSub(a, b, dst uint32, isAdd bool, unwindDepth int) {
	if fc.activeLoop.hasI32Proof(fc.curInstIdx, i32ProofNoOvf) {
		fc.c.localGet(a)
		fc.c.localGet(b)

		if isAdd {
			fc.c.op(opI32Add)
		} else {
			fc.c.op(opI32Sub)
		}

		fc.c.localSet(dst)

		return
	}

	fc.c.localGet(a)
	fc.c.op(opI64ExtendI32S)
	fc.c.localGet(b)
	fc.c.op(opI64ExtendI32S)

	if isAdd {
		fc.c.op(opI64Add)
	} else {
		fc.c.op(opI64Sub)
	}

	fc.c.localTee(fc.tmpRes)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(fc.tmpI0)
	fc.c.op(opI64ExtendI32S)
	fc.c.localGet(fc.tmpRes)
	fc.c.op(opI64Ne)
	fc.emitLoopBailIf(unwindDepth)

	fc.c.localGet(fc.tmpI0)
	fc.c.localSet(dst)
}

func (fc *funcCompiler) emitLoopSpecI32Mul(a, b, dst uint32, unwindDepth int) {
	var proof i32OpProof
	if fc.activeLoop != nil && fc.activeLoop.i32Proof != nil {
		proof = fc.activeLoop.i32Proof[fc.curInstIdx]
	}

	noOvf := proof&i32ProofNoOvf != 0
	noNegZero := proof&i32ProofNoNegZero != 0

	if noOvf && noNegZero {
		fc.c.localGet(a)
		fc.c.localGet(b)
		fc.c.op(opI32Mul)
		fc.c.localSet(dst)

		return
	}

	if noOvf {
		switch {
		case proof&i32ProofMulBNonNeg != 0:
			fc.c.localGet(b)
			fc.c.op(opI32Eqz)
			fc.c.localGet(a)
			fc.c.i32Const(0)
			fc.c.op(opI32LtS)
			fc.c.op(opI32And)
			fc.emitLoopBailIf(unwindDepth)

			fc.c.localGet(a)
			fc.c.localGet(b)
			fc.c.op(opI32Mul)
			fc.c.localSet(dst)
		case proof&i32ProofMulANonNeg != 0:
			fc.c.localGet(a)
			fc.c.op(opI32Eqz)
			fc.c.localGet(b)
			fc.c.i32Const(0)
			fc.c.op(opI32LtS)
			fc.c.op(opI32And)
			fc.emitLoopBailIf(unwindDepth)

			fc.c.localGet(a)
			fc.c.localGet(b)
			fc.c.op(opI32Mul)
			fc.c.localSet(dst)
		default:
			fc.c.localGet(a)
			fc.c.localGet(b)
			fc.c.op(opI32Mul)
			fc.c.localTee(fc.tmpI0)
			fc.c.op(opI32Eqz)
			fc.c.localGet(a)
			fc.c.localGet(b)
			fc.c.op(opI32Or)
			fc.c.i32Const(0)
			fc.c.op(opI32LtS)
			fc.c.op(opI32And)
			fc.emitLoopBailIf(unwindDepth)

			fc.c.localGet(fc.tmpI0)
			fc.c.localSet(dst)
		}

		return
	}

	fc.c.localGet(a)
	fc.c.op(opI64ExtendI32S)
	fc.c.localGet(b)
	fc.c.op(opI64ExtendI32S)
	fc.c.op(opI64Mul)
	fc.c.localTee(fc.tmpRes)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(fc.tmpI0)
	fc.c.op(opI64ExtendI32S)
	fc.c.localGet(fc.tmpRes)
	fc.c.op(opI64Ne)

	if !noNegZero {
		// Guard against ES2023 negative zero: result == 0 && (a | b) < 0.
		fc.c.localGet(fc.tmpI0)
		fc.c.op(opI32Eqz)
		fc.c.localGet(a)
		fc.c.localGet(b)
		fc.c.op(opI32Or)
		fc.c.i32Const(0)
		fc.c.op(opI32LtS)
		fc.c.op(opI32And)
		fc.c.op(opI32Or)
	}

	fc.emitLoopBailIf(unwindDepth)

	fc.c.localGet(fc.tmpI0)
	fc.c.localSet(dst)
}

func (fc *funcCompiler) emitLoopSpecI32Neg(src, dst uint32, unwindDepth int) {
	noOvf := fc.activeLoop.hasI32Proof(fc.curInstIdx, i32ProofNoOvf)
	noNegZero := fc.activeLoop.hasI32Proof(fc.curInstIdx, i32ProofNoNegZero)

	switch {
	case noOvf && noNegZero:
	case noOvf:
		fc.c.localGet(src)
		fc.c.op(opI32Eqz)
		fc.emitLoopBailIf(unwindDepth)
	case noNegZero:
		fc.c.localGet(src)
		fc.c.i32Const(-0x80000000)
		fc.c.op(opI32Eq)
		fc.emitLoopBailIf(unwindDepth)
	default:
		// Guard against -0 (src == 0) and INT32_MIN overflow (src == -0x80000000).
		fc.c.localGet(src)
		fc.c.op(opI32Eqz)
		fc.c.localGet(src)
		fc.c.i32Const(-0x80000000)
		fc.c.op(opI32Eq)
		fc.c.op(opI32Or)
		fc.emitLoopBailIf(unwindDepth)
	}

	fc.c.i32Const(0)
	fc.c.localGet(src)
	fc.c.op(opI32Sub)
	fc.c.localSet(dst)
}

func (fc *funcCompiler) emitLoopSpecI32Shr(a, b, dst uint32, unwindDepth int) {
	if fc.activeLoop.hasI32Proof(fc.curInstIdx, i32ProofShrNonNeg) {
		fc.c.localGet(a)
		fc.c.localGet(b)
		fc.c.op(opI32ShrU)
		fc.c.localSet(dst)

		return
	}

	fc.c.localGet(a)
	fc.c.localGet(b)
	fc.c.op(opI32ShrU)
	fc.c.localTee(fc.tmpI0)
	fc.c.i32Const(0)
	fc.c.op(opI32LtS)
	fc.emitLoopBailIf(unwindDepth)

	fc.c.localGet(fc.tmpI0)
	fc.c.localSet(dst)
}

func (fc *funcCompiler) emitLoopSpecToPropkey2(ci *cfgInst) {
	keyIdx := ci.depth - 1
	keyT := fc.inType(keyIdx)

	if keyT.isUnboxedI32() {
		return
	}

	fc.c.block(tVoid) // $done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.block(tVoid) // $bail
	fc.pushFrame(ctrlBlock, -1)

	fc.emitLoopExtractKeyI32(keyIdx, keyT, false, 0, 0)
	fc.c.localGet(fc.tmpI0)
	fc.c.localSet(fc.stackI32[keyIdx])
	fc.c.br(1)

	fc.popFrame()
	fc.c.end() // $bail
	fc.emitLoopBailout(ci.depth)
	fc.popFrame()
	fc.c.end() // $done
}

// emitLoopSpecI32Step computes dst = src +/- 1 with signed int32 overflow
// bailout inside a specUnbox fast loop (omitting the overflow check when BCE
// proved the induction step cannot overflow across the loop).
func (fc *funcCompiler) emitLoopSpecI32Step(src, dst uint32, isInc bool, unwindDepth int) {
	delta := int32(1)
	if !isInc {
		delta = -1
	}

	if !fc.activeLoop.isNoOvfStepInst(fc.curInstIdx) &&
		!fc.activeLoop.hasI32Proof(fc.curInstIdx, i32ProofNoOvf) {
		bound := int32(0x7fffffff)
		if !isInc {
			bound = -0x80000000
		}

		fc.c.localGet(src)
		fc.c.i32Const(bound)
		fc.c.op(opI32Eq)
		fc.emitLoopBailIf(unwindDepth)
	}

	fc.c.localGet(src)
	fc.c.i32Const(delta)
	fc.c.op(opI32Add)
	fc.c.localSet(dst)
}

// emitLoopVerGetLength lowers OpGetLength on a hoisted dense array or TypedArray.
func (fc *funcCompiler) emitLoopVerGetLength(ci *cfgInst) bool {
	lp := fc.activeLoop
	if lp == nil {
		return false
	}

	arrIdx, ok := lp.arrayInsts[fc.curInstIdx]
	if !ok {
		return false
	}

	a := &lp.arrays[arrIdx]
	stackObjSlot := fc.stackSlot[ci.depth-1]
	borrowed := fc.hasBorrowedObj

	if lp.specUnbox {
		if !borrowed {
			fc.emitFreeKnownObj(stackObjSlot, a.objPtrLocal)
		}

		fc.c.localGet(a.lenI32Local)
		fc.c.localSet(fc.stackI32[ci.depth-1])

		return true
	}

	// Level 1: check objPtrLocal != 0 (invalidated only after a cold slow path).
	fc.c.localGet(a.objPtrLocal)
	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)

	if !borrowed {
		fc.emitFreeKnownObj(stackObjSlot, a.objPtrLocal)
	}

	fc.c.localGet(a.lenLocal)
	fc.c.localSet(stackObjSlot)
	fc.c.elseOp()

	if borrowed {
		fc.emitMaterializeBorrowedObj(stackObjSlot, fc.borrowedIsThis, ci.depth-1, ci.catches)
	}

	fc.emitGetFieldSlow(ci, false, rtabi.AtomLength)
	fc.emitRefreshHoisted()
	fc.popFrame()
	fc.c.end()

	return true
}

// emitLoopVerGetArrayEl lowers OpGetArrayEl / OpGetArrayEl2 on a hoisted dense
// JS_CLASS_ARRAY or TypedArray.
func (fc *funcCompiler) emitLoopVerGetArrayEl(ci *cfgInst, keepObj bool) bool {
	lp := fc.activeLoop
	if lp == nil {
		return false
	}

	arrIdx, ok := lp.arrayInsts[fc.curInstIdx]
	if !ok {
		return false
	}

	a := &lp.arrays[arrIdx]
	if lp.specUnbox {
		fc.emitLoopSpecGetArrayEl(ci, a, keepObj)

		return true
	}

	fc.emitLoopL1GetArrayEl(ci, a, keepObj)

	return true
}

// emitLoopExtractKeyI32 converts keyIdx into an int32 in fc.tmpI0, branching
// to label missDepth if key is not an exact int32.
func (fc *funcCompiler) emitLoopExtractKeyI32(
	keyIdx int,
	keyT valType,
	borrowedKey bool,
	borrowedKeyReg uint32,
	missDepth uint32,
) {
	switch {
	case keyT.isUnboxedI32():
		fc.c.localGet(fc.stackI32[keyIdx])
		fc.c.localSet(fc.tmpI0)
	case keyT.isUnboxedF64():
		fc.c.localGet(fc.stackF64[keyIdx])
		fc.c.fc(fcI32TruncSatF64S)
		fc.c.localTee(fc.tmpI0)
		fc.c.op(opF64ConvertI32S)
		fc.c.localGet(fc.stackF64[keyIdx])
		fc.c.op(opF64Ne)
		fc.c.brIf(missDepth)
	default:
		keySlot := fc.stackSlot[keyIdx]
		if borrowedKey {
			keySlot = borrowedKeyReg
		}

		fc.c.localGet(keySlot)
		fc.c.u64Const(1 << 32)
		fc.c.op(opI64GeU)
		fc.c.brIf(missDepth)
		fc.c.localGet(keySlot)
		fc.c.op(opI32WrapI64)
		fc.c.localSet(fc.tmpI0)
	}
}

func (fc *funcCompiler) emitLoopSpecGetArrayEl(ci *cfgInst, a *hoistedArray, keepObj bool) {
	objIdx := ci.depth - 2
	keyIdx := ci.depth - 1
	keyT := fc.inType(keyIdx)
	borrowed := fc.hasBorrowedObj && !keepObj
	borrowedKey := fc.activeBinBorrow.hasB && !keepObj
	dstSlot := objIdx

	if keepObj {
		dstSlot = keyIdx
	}

	wantI32 := fc.outType(dstSlot) == vtInt32
	noBail := fc.activeLoop.isNoBailGetInst(fc.curInstIdx)
	skipBounds := keyT == vtInt32 && (fc.activeLoop.isBCEInst(fc.curInstIdx) || noBail)

	fc.mod.needMemory = true

	if skipBounds && fc.emitLoopSpecGetArrayElDirect(ci, a, objIdx, keyIdx, dstSlot, keepObj, borrowed, wantI32, noBail) {
		return
	}

	fc.c.block(tVoid) // $done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.block(tVoid) // $bail
	fc.pushFrame(ctrlBlock, -1)

	fc.emitLoopExtractKeyI32(keyIdx, keyT, borrowedKey, fc.activeBinBorrow.regB, 0)

	if !skipBounds {
		// Bounds check against cached count.
		fc.c.localGet(fc.tmpI0)
		fc.c.localGet(a.cntLocal)
		fc.c.op(opI32GeU)
		fc.c.brIf(0) // -> $bail
	}

	fc.emitLoopSpecGetArrayElLoad(a, objIdx, dstSlot, keepObj, borrowed, wantI32)

	fc.c.br(1) // -> $done
	fc.popFrame()
	fc.c.end() // $bail

	fc.emitLoopBailout(ci.depth)

	fc.popFrame()
	fc.c.end() // $done
}

func (fc *funcCompiler) emitLoopSpecGetArrayElDirect(
	ci *cfgInst,
	a *hoistedArray,
	objIdx, keyIdx, dstSlot int,
	keepObj, borrowed, wantI32, noBail bool,
) bool {
	// TypedArray load with BCE-proven i32 key cannot fail at runtime.
	if fc.activeLoopKind == loopVerTypedArray {
		if wantI32 {
			fc.emitCachedTALoadI32(a, fc.stackI32[keyIdx], fc.stackI32[dstSlot])
		} else {
			fc.emitCachedTALoadF64(a, fc.stackI32[keyIdx], fc.stackF64[dstSlot])
		}

		if !keepObj && !borrowed {
			fc.emitFreeKnownObj(fc.stackSlot[objIdx], a.objPtrLocal)
		}

		return true
	}

	// Dense array load proven in-bounds AND numeric/int32 by loop-entry pre-scan
	// or earlier non-aliased same-index read in this iteration: zero bailout.
	if noBail && fc.activeLoopKind == loopVerDense {
		fc.c.localGet(a.ptrLocal)
		fc.c.localGet(fc.stackI32[keyIdx])
		fc.c.i32Const(3)
		fc.c.op(opI32Shl)
		fc.c.op(opI32Add)
		fc.c.mem(opI64Load, 3, 0)

		if wantI32 {
			fc.c.op(opI32WrapI64)
			fc.c.localSet(fc.stackI32[dstSlot])
		} else {
			fc.c.localSet(fc.tmpRes)
			fc.emitUnboxKnownNumberToF64(fc.tmpRes, fc.stackF64[dstSlot])
		}

		if !keepObj && !borrowed {
			fc.emitFreeKnownObj(fc.stackSlot[objIdx], a.objPtrLocal)
		}

		return true
	}

	// Dense array load with BCE-proven i32 key, borrowed receiver, and no live RC
	// stack temps: straight-line load + tag check branching directly to $mid_bail.
	if fc.activeLoopKind == loopVerDense && !keepObj && borrowed &&
		!fc.hasLiveRCStackBefore(ci.depth, objIdx) {
		midBail := fc.frameDepth(ctrlLoopMidBail, fc.activeLoop.header)

		fc.c.localGet(a.ptrLocal)
		fc.c.localGet(fc.stackI32[keyIdx])
		fc.c.i32Const(3)
		fc.c.op(opI32Shl)
		fc.c.op(opI32Add)
		fc.c.mem(opI64Load, 3, 0)

		if wantI32 {
			fc.c.localTee(fc.tmpRes)
			fc.c.u64Const(1 << 32)
			fc.c.op(opI64GeU)
			fc.c.brIf(midBail)
			fc.c.localGet(fc.tmpRes)
			fc.c.op(opI32WrapI64)
			fc.c.localSet(fc.stackI32[dstSlot])
		} else {
			fc.c.localSet(fc.tmpRes)
			fc.emitUnboxNumberToF64OrSlow(fc.tmpRes, fc.stackF64[dstSlot], midBail)
		}

		return true
	}

	return false
}

func (fc *funcCompiler) emitLoopSpecGetArrayElLoad(
	a *hoistedArray,
	objIdx, dstSlot int,
	keepObj, borrowed, wantI32 bool,
) {
	if wantI32 {
		if fc.activeLoopKind == loopVerDense {
			fc.c.localGet(a.ptrLocal)
			fc.c.localGet(fc.tmpI0)
			fc.c.i32Const(3)
			fc.c.op(opI32Shl)
			fc.c.op(opI32Add)
			fc.c.mem(opI64Load, 3, 0)
			fc.c.localTee(fc.tmpRes)
			fc.c.u64Const(1 << 32)
			fc.c.op(opI64GeU)
			fc.c.brIf(0) // -> $bail (non-int32 element)

			fc.c.localGet(fc.tmpRes)
			fc.c.op(opI32WrapI64)
			fc.c.localSet(fc.tmpI1)
		} else {
			fc.emitCachedTALoadI32(a, fc.tmpI0, fc.tmpI1)
		}

		if !keepObj && !borrowed {
			fc.emitFreeKnownObj(fc.stackSlot[objIdx], a.objPtrLocal)
		}

		fc.c.localGet(fc.tmpI1)
		fc.c.localSet(fc.stackI32[dstSlot])

		return
	}

	if fc.activeLoopKind == loopVerDense {
		fc.c.localGet(a.ptrLocal)
		fc.c.localGet(fc.tmpI0)
		fc.c.i32Const(3)
		fc.c.op(opI32Shl)
		fc.c.op(opI32Add)
		fc.c.mem(opI64Load, 3, 0)
		fc.c.localSet(fc.tmpRes)
		fc.emitUnboxNumberToF64OrSlow(fc.tmpRes, fc.tmpF0, 0)
	} else {
		fc.emitCachedTALoadF64(a, fc.tmpI0, fc.tmpF0)
	}

	if !keepObj && !borrowed {
		fc.emitFreeKnownObj(fc.stackSlot[objIdx], a.objPtrLocal)
	}

	fc.c.localGet(fc.tmpF0)
	fc.c.localSet(fc.stackF64[dstSlot])
}

// emitCachedTALoadI32 loads element idx from a cached signed-i32-safe TypedArray
// (kinds 0..5: Uint8C, Int8, Uint8, Int16, Uint16, Int32) into dstI32.
func (fc *funcCompiler) emitCachedTALoadI32(a *hoistedArray, idxLocal, dstI32 uint32) {
	emitAddr := func(shift int32) {
		fc.c.localGet(a.ptrLocal)
		fc.c.localGet(idxLocal)

		if shift != 0 {
			fc.c.i32Const(shift)
			fc.c.op(opI32Shl)
		}

		fc.c.op(opI32Add)
	}

	fc.c.localGet(a.kindLocal)
	fc.c.i32Const(5) // Int32Array
	fc.c.op(opI32Eq)
	fc.c.ifOpen(tI32)
	emitAddr(2)
	fc.c.mem(opI32Load, 2, 0)
	fc.c.elseOp()

	// 4 arms: 0=u8/u8c, 1=i8, 2=i16, 3=u16.
	fc.c.block(tI32) // $ta_i32_done

	for range 4 {
		fc.c.block(tVoid)
	}

	fc.c.localGet(a.kindLocal)
	fc.c.brTable([]uint32{0, 1, 0, 2, 3}, 3)

	// Arm 0: Uint8 / Uint8C.
	fc.c.end()
	emitAddr(0)
	fc.c.mem(opI32Load8U, 0, 0)
	fc.c.br(3)

	// Arm 1: Int8.
	fc.c.end()
	emitAddr(0)
	fc.c.mem(opI32Load8S, 0, 0)
	fc.c.br(2)

	// Arm 2: Int16.
	fc.c.end()
	emitAddr(1)
	fc.c.mem(opI32Load16S, 1, 0)
	fc.c.br(1)

	// Arm 3: Uint16.
	fc.c.end()
	emitAddr(1)
	fc.c.mem(opI32Load16U, 1, 0)

	fc.c.end() // $ta_i32_done
	fc.c.end() // if/else
	fc.c.localSet(dstI32)
}

func (fc *funcCompiler) emitLoopL1GetArrayEl(ci *cfgInst, a *hoistedArray, keepObj bool) {
	objIdx := ci.depth - 2
	keyIdx := ci.depth - 1
	keyT := fc.inType(keyIdx)
	stackObjSlot := fc.stackSlot[objIdx]
	keySlot := fc.stackSlot[keyIdx]
	borrowed := fc.hasBorrowedObj && !keepObj
	borrowedKey := fc.activeBinBorrow.hasB && !keepObj

	fc.mod.needMemory = true
	fc.c.block(tVoid) // $done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.block(tVoid) // $slow
	fc.pushFrame(ctrlBlock, -1)

	fc.emitLoopExtractKeyI32(keyIdx, keyT, borrowedKey, fc.activeBinBorrow.regB, 0)

	fc.c.localGet(fc.tmpI0)
	fc.c.localGet(a.cntLocal)
	fc.c.op(opI32GeU)
	fc.c.brIf(0) // -> $slow

	if fc.activeLoopKind == loopVerDense {
		fc.c.localGet(a.ptrLocal)
		fc.c.localGet(fc.tmpI0)
		fc.c.i32Const(3)
		fc.c.op(opI32Shl)
		fc.c.op(opI32Add)
		fc.c.mem(opI64Load, 3, 0)
		fc.c.localSet(fc.tmpRes)
		fc.emitDupIfRC(fc.tmpRes)
	} else {
		fc.emitCachedTALoadBoxed(a, fc.tmpI0, fc.tmpRes)
	}

	if keepObj {
		fc.c.localGet(fc.tmpRes)
		fc.c.localSet(keySlot)
	} else {
		if !borrowed {
			fc.emitFreeKnownObj(stackObjSlot, a.objPtrLocal)
		}

		fc.c.localGet(fc.tmpRes)
		fc.c.localSet(stackObjSlot)
	}

	fc.c.br(1) // -> $done
	fc.popFrame()
	fc.c.end() // $slow

	if borrowed {
		fc.emitMaterializeBorrowedObj(stackObjSlot, fc.borrowedIsThis, ci.depth, ci.catches)
	}

	if borrowedKey {
		fc.emitMaterializeBorrowedSlot(keyIdx, fc.activeBinBorrow.regB)
	} else {
		fc.emitEnsureStackBoxed(keyIdx, keyT)
	}

	fc.emitGetArrayElSlow(ci, keepObj)
	fc.emitRefreshHoisted()

	fc.popFrame()
	fc.c.end() // $done
}

// emitLoopVerPutArrayEl lowers OpPutArrayEl on a hoisted dense array or TypedArray.
func (fc *funcCompiler) emitLoopVerPutArrayEl(ci *cfgInst) bool {
	lp := fc.activeLoop
	if lp == nil {
		return false
	}

	arrIdx, ok := lp.arrayInsts[fc.curInstIdx]
	if !ok {
		return false
	}

	a := &lp.arrays[arrIdx]
	if lp.specUnbox {
		fc.emitLoopSpecPutArrayEl(ci, a)

		return true
	}

	fc.emitLoopL1PutArrayEl(ci, a)

	return true
}

func (fc *funcCompiler) emitLoopFastArrayStore(a *hoistedArray, valIdx int, valT valType) {
	if fc.activeLoopKind == loopVerDense {
		fc.c.localGet(a.ptrLocal)
		fc.c.localGet(fc.tmpI0)
		fc.c.i32Const(3)
		fc.c.op(opI32Shl)
		fc.c.op(opI32Add)
		fc.c.localTee(fc.tmpI1)
		fc.c.mem(opI64Load, 3, 0)
		fc.c.localSet(fc.tmpOld)

		if !valT.isNum() {
			emitClearNumElemsUnlessNumber(fc.c, fc.abi, a.objPtrLocal, fc.stackSlot[valIdx])
		}

		fc.c.localGet(fc.tmpI1)

		if valT.isUnboxedF64() {
			fc.emitBoxF64ToJSValue(fc.stackF64[valIdx])
		} else {
			fc.emitPushStackBoxed(valIdx, valT)
		}

		fc.c.mem(opI64Store, 3, 0)
		fc.emitFreeIfRC(fc.tmpOld)

		return
	}

	fc.emitCachedTAStore(a, fc.tmpI0, valIdx, valT, 0)
}

func (fc *funcCompiler) emitLoopSpecPutArrayEl(ci *cfgInst, a *hoistedArray) {
	objIdx := ci.depth - 3
	keyIdx := ci.depth - 2
	valIdx := ci.depth - 1
	keyT := fc.inType(keyIdx)
	valT := fc.inType(valIdx)
	borrowed := fc.hasBorrowedObj
	borrowedKey := fc.activeBinBorrow.hasB
	skipBounds := keyT == vtInt32 && fc.activeLoop.isBCEInst(fc.curInstIdx)

	fc.mod.needMemory = true

	// Dense array store with BCE-proven i32 key cannot fail at runtime.
	if skipBounds && fc.activeLoopKind == loopVerDense {
		fc.c.localGet(fc.stackI32[keyIdx])
		fc.c.localSet(fc.tmpI0)
		fc.emitLoopFastArrayStore(a, valIdx, valT)

		if !borrowed {
			fc.emitFreeKnownObj(fc.stackSlot[objIdx], a.objPtrLocal)
		}

		return
	}

	fc.c.block(tVoid) // $done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.block(tVoid) // $bail
	fc.pushFrame(ctrlBlock, -1)

	fc.emitLoopExtractKeyI32(keyIdx, keyT, borrowedKey, fc.activeBinBorrow.regB, 0)

	if !skipBounds {
		fc.c.localGet(fc.tmpI0)
		fc.c.localGet(a.cntLocal)
		fc.c.op(opI32GeU)
		fc.c.brIf(0) // -> $bail (BEFORE any heap write!)
	}

	fc.emitLoopFastArrayStore(a, valIdx, valT)

	if !borrowed {
		fc.emitFreeKnownObj(fc.stackSlot[objIdx], a.objPtrLocal)
	}

	fc.c.br(1) // -> $done
	fc.popFrame()
	fc.c.end() // $bail

	fc.emitLoopBailout(ci.depth)

	fc.popFrame()
	fc.c.end() // $done
}

func (fc *funcCompiler) emitLoopL1PutArrayEl(ci *cfgInst, a *hoistedArray) {
	objIdx := ci.depth - 3
	keyIdx := ci.depth - 2
	valIdx := ci.depth - 1
	keyT := fc.inType(keyIdx)
	valT := fc.inType(valIdx)
	stackObjSlot := fc.stackSlot[objIdx]
	borrowed := fc.hasBorrowedObj
	borrowedKey := fc.activeBinBorrow.hasB

	fc.mod.needMemory = true
	fc.c.block(tVoid) // $done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.block(tVoid) // $slow
	fc.pushFrame(ctrlBlock, -1)

	fc.emitLoopExtractKeyI32(keyIdx, keyT, borrowedKey, fc.activeBinBorrow.regB, 0)

	fc.c.localGet(fc.tmpI0)
	fc.c.localGet(a.cntLocal)
	fc.c.op(opI32GeU)
	fc.c.brIf(0) // -> $slow

	fc.emitLoopFastArrayStore(a, valIdx, valT)

	if !borrowed {
		fc.emitFreeKnownObj(stackObjSlot, a.objPtrLocal)
	}

	fc.c.br(1) // -> $done
	fc.popFrame()
	fc.c.end() // $slow

	if borrowed {
		fc.emitMaterializeBorrowedObj(stackObjSlot, fc.borrowedIsThis, ci.depth, ci.catches)
	}

	if borrowedKey {
		fc.emitMaterializeBorrowedSlot(keyIdx, fc.activeBinBorrow.regB)
	} else {
		fc.emitEnsureStackBoxed(keyIdx, keyT)
	}

	fc.emitEnsureStackBoxed(valIdx, valT)
	fc.emitPutArrayElSlow(ci)
	fc.emitRefreshHoisted()

	fc.popFrame()
	fc.c.end() // $done
}

// emitCachedTALoadF64 loads element idx from a cached TypedArray view into dstF64.
// Inline fast path for Float64Array (kind 11), br_table for all other numeric kinds.
func (fc *funcCompiler) emitCachedTALoadF64(a *hoistedArray, idxLocal, dstF64 uint32) {
	emitAddr := func(shift int32) {
		fc.c.localGet(a.ptrLocal)
		fc.c.localGet(idxLocal)

		if shift != 0 {
			fc.c.i32Const(shift)
			fc.c.op(opI32Shl)
		}

		fc.c.op(opI32Add)
	}

	fc.c.localGet(a.kindLocal)
	fc.c.i32Const(11) // Float64Array
	fc.c.op(opI32Eq)
	fc.c.ifOpen(tF64)
	emitAddr(3)
	fc.c.mem(opF64Load, 3, 0)
	fc.c.elseOp()

	// 7 arms: 0=u8/u8c, 1=i8, 2=i16, 3=u16, 4=i32, 5=u32, 6=f32.
	fc.c.block(tF64) // $ta_done

	for range 7 {
		fc.c.block(tVoid)
	}

	fc.c.localGet(a.kindLocal)
	fc.c.brTable([]uint32{0, 1, 0, 2, 3, 4, 5, 6, 6, 6, 6}, 6)

	// Arm 0: Uint8 / Uint8C.
	fc.c.end()
	emitAddr(0)
	fc.c.mem(opI32Load8U, 0, 0)
	fc.c.op(opF64ConvertI32S)
	fc.c.br(6)

	// Arm 1: Int8.
	fc.c.end()
	emitAddr(0)
	fc.c.mem(opI32Load8S, 0, 0)
	fc.c.op(opF64ConvertI32S)
	fc.c.br(5)

	// Arm 2: Int16.
	fc.c.end()
	emitAddr(1)
	fc.c.mem(opI32Load16S, 1, 0)
	fc.c.op(opF64ConvertI32S)
	fc.c.br(4)

	// Arm 3: Uint16.
	fc.c.end()
	emitAddr(1)
	fc.c.mem(opI32Load16U, 1, 0)
	fc.c.op(opF64ConvertI32S)
	fc.c.br(3)

	// Arm 4: Int32.
	fc.c.end()
	emitAddr(2)
	fc.c.mem(opI32Load, 2, 0)
	fc.c.op(opF64ConvertI32S)
	fc.c.br(2)

	// Arm 5: Uint32.
	fc.c.end()
	emitAddr(2)
	fc.c.mem(opI32Load, 2, 0)
	fc.c.op(opF64ConvertI32U)
	fc.c.br(1)

	// Arm 6: Float32.
	fc.c.end()
	emitAddr(2)
	fc.c.mem(opF32Load, 2, 0)
	fc.c.op(opF64PromoteF32)

	fc.c.end() // $ta_done
	fc.c.end() // if/else
	fc.c.localSet(dstF64)
}

func (fc *funcCompiler) emitCachedTALoadBoxed(a *hoistedArray, idxLocal, dstI64 uint32) {
	fc.emitCachedTALoadF64(a, idxLocal, fc.tmpF0)

	// For integer kinds (0..5), box directly as JS_TAG_INT; otherwise box as number.
	fc.c.localGet(a.kindLocal)
	fc.c.i32Const(5)
	fc.c.op(opI32LeU)
	fc.c.ifOpen(tI64)
	fc.c.localGet(fc.tmpF0)
	fc.c.fc(fcI32TruncSatF64S)
	fc.c.op(opI64ExtendI32U)
	fc.c.elseOp()
	fc.emitBoxNumberF64(fc.tmpF0)
	fc.c.end()
	fc.c.localSet(dstI64)
}

// emitCachedTAStore writes valIdx (of type valT) into a cached TypedArray view
// at idxLocal, branching to missDepth on non-numeric or slow-path edge cases.
func (fc *funcCompiler) emitCachedTAStore(
	a *hoistedArray,
	idxLocal uint32,
	valIdx int,
	valT valType,
	missDepth uint32,
) {
	emitAddr := func(shift int32) {
		fc.c.localGet(a.ptrLocal)
		fc.c.localGet(idxLocal)

		if shift != 0 {
			fc.c.i32Const(shift)
			fc.c.op(opI32Shl)
		}

		fc.c.op(opI32Add)
	}

	// Unbox value into fc.tmpF0 (branching to missDepth if not a Number).
	switch {
	case valT.isUnboxedI32():
		fc.c.localGet(fc.stackI32[valIdx])
		fc.c.op(opF64ConvertI32S)
		fc.c.localSet(fc.tmpF0)
	case valT.isUnboxedF64():
		fc.c.localGet(fc.stackF64[valIdx])
		fc.c.localSet(fc.tmpF0)
	default:
		fc.emitUnboxNumberToF64OrSlow(fc.stackSlot[valIdx], fc.tmpF0, missDepth)
	}

	// Fast path: Float64Array (kind 11).
	fc.c.localGet(a.kindLocal)
	fc.c.i32Const(11)
	fc.c.op(opI32Eq)
	fc.c.ifOpen(tVoid)
	emitAddr(3)
	fc.c.localGet(fc.tmpF0)
	fc.c.mem(opF64Store, 3, 0)
	fc.c.elseOp()

	// Fast path: Float32Array (kind 10).
	fc.c.localGet(a.kindLocal)
	fc.c.i32Const(10)
	fc.c.op(opI32Eq)
	fc.c.ifOpen(tVoid)
	emitAddr(2)
	fc.c.localGet(fc.tmpF0)
	fc.c.op(opF32DemoteF64)
	fc.c.mem(opF32Store, 2, 0)
	fc.c.elseOp()

	// Integer TypedArrays (kinds 0..6): require finite |d| < 2^52 for exact ToInt32.
	fc.c.localGet(fc.tmpF0)
	fc.c.op(opF64Abs)
	fc.c.f64Const(bitFastF64Limit)
	fc.c.op(opF64Lt)
	fc.c.op(opI32Eqz)
	fc.c.brIf(missDepth + 2) // inside 2 nested elses

	fc.c.localGet(fc.tmpF0)
	fc.c.fc(fcI64TruncSatF64S)
	fc.c.op(opI32WrapI64)
	fc.c.localSet(fc.tmpI1)

	// 4 arms: 0=u8c, 1=i8/u8, 2=i16/u16, 3=i32/u32.
	fc.c.block(tVoid) // $st_done

	for range 4 {
		fc.c.block(tVoid)
	}

	fc.c.localGet(a.kindLocal)
	fc.c.brTable([]uint32{0, 1, 1, 2, 2, 3, 3}, 3)

	// Arm 0: Uint8C (only exact int32 handled inline; fractional/non-int32 misses).
	fc.c.end()
	fc.c.localGet(fc.tmpI1)
	fc.c.op(opF64ConvertI32S)
	fc.c.localGet(fc.tmpF0)
	fc.c.op(opF64Ne)
	fc.c.brIf(missDepth + 6) // 2 elses + $st_done + 3 remaining arm blocks
	emitAddr(0)
	fc.c.localGet(fc.tmpI1)
	fc.c.i32Const(0)
	fc.c.localGet(fc.tmpI1)
	fc.c.i32Const(0)
	fc.c.op(opI32GtS)
	fc.c.op(opSelect)
	fc.c.localTee(fc.tmpI1)
	fc.c.i32Const(255)
	fc.c.localGet(fc.tmpI1)
	fc.c.i32Const(255)
	fc.c.op(opI32LtS)
	fc.c.op(opSelect)
	fc.c.mem(opI32Store8, 0, 0)
	fc.c.br(3)

	// Arm 1: Int8 / Uint8.
	fc.c.end()
	emitAddr(0)
	fc.c.localGet(fc.tmpI1)
	fc.c.mem(opI32Store8, 0, 0)
	fc.c.br(2)

	// Arm 2: Int16 / Uint16.
	fc.c.end()
	emitAddr(1)
	fc.c.localGet(fc.tmpI1)
	fc.c.mem(opI32Store16, 1, 0)
	fc.c.br(1)

	// Arm 3: Int32 / Uint32.
	fc.c.end()
	emitAddr(2)
	fc.c.localGet(fc.tmpI1)
	fc.c.mem(opI32Store, 2, 0)

	fc.c.end() // $st_done
	fc.c.end() // else f32
	fc.c.end() // else f64
}

// emitLoopVerGetField lowers OpGetField on a hoisted monomorphic own-property
// object directly via cached propPtr + slotOffset (1 memory load).
func (fc *funcCompiler) emitLoopVerGetField(ci *cfgInst) bool {
	lp := fc.activeLoop
	if lp == nil {
		return false
	}

	ref, ok := lp.objInsts[fc.curInstIdx]
	if !ok {
		return false
	}

	o := &lp.objs[ref.objIdx]
	site := &o.sites[ref.siteIdx]
	stackObjSlot := fc.stackSlot[ci.depth-1]
	borrowed := fc.hasBorrowedObj

	fc.mod.needMemory = true

	emitPropLoad := func() {
		fc.c.localGet(o.propPtrLocal)

		if o.shapeID != 0 {
			fc.c.mem(opI64Load, 3, site.slotOffset+fc.abi.OffPropValue)
		} else {
			fc.c.localGet(site.slotOffLocal)
			fc.c.op(opI32Add)
			fc.c.mem(opI64Load, 3, fc.abi.OffPropValue)
		}

		fc.c.localSet(fc.tmpRes)
	}

	if lp.specUnbox && site.specType != vtBot {
		emitPropLoad()

		fc.c.block(tVoid) // $done
		fc.pushFrame(ctrlBlock, -1)
		fc.c.block(tVoid) // $bail
		fc.pushFrame(ctrlBlock, -1)

		if site.specType == vtInt32 {
			fc.c.localGet(fc.tmpRes)
			fc.c.u64Const(1 << 32)
			fc.c.op(opI64GeU)
			fc.c.brIf(0)

			if !borrowed {
				fc.emitFreeKnownObj(stackObjSlot, o.objPtrLocal)
			}

			fc.c.localGet(fc.tmpRes)
			fc.c.op(opI32WrapI64)
			fc.c.localSet(fc.stackI32[ci.depth-1])
		} else {
			fc.emitUnboxNumberToF64OrSlow(fc.tmpRes, fc.tmpF0, 0)

			if !borrowed {
				fc.emitFreeKnownObj(stackObjSlot, o.objPtrLocal)
			}

			fc.c.localGet(fc.tmpF0)
			fc.c.localSet(fc.stackF64[ci.depth-1])
		}

		fc.c.br(1)
		fc.popFrame()
		fc.c.end() // $bail

		fc.emitLoopBailout(ci.depth)

		fc.popFrame()
		fc.c.end() // $done

		return true
	}

	if lp.specUnbox {
		emitPropLoad()
		fc.emitDupIfRC(fc.tmpRes)

		if !borrowed {
			fc.emitFreeKnownObj(stackObjSlot, o.objPtrLocal)
		}

		fc.c.localGet(fc.tmpRes)
		fc.c.localSet(stackObjSlot)

		return true
	}

	// Level 1: guard propPtrLocal != 0 in case a cold slow path invalidated it.
	fc.c.localGet(o.propPtrLocal)
	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)

	emitPropLoad()
	fc.emitDupIfRC(fc.tmpRes)

	if !borrowed {
		fc.emitFreeKnownObj(stackObjSlot, o.objPtrLocal)
	}

	fc.c.localGet(fc.tmpRes)
	fc.c.localSet(stackObjSlot)

	fc.c.elseOp()

	if borrowed {
		fc.emitMaterializeBorrowedObj(stackObjSlot, fc.borrowedIsThis, ci.depth-1, ci.catches)
	}

	fc.emitGetFieldSlow(ci, false, 0)
	fc.emitRefreshHoisted()

	fc.popFrame()
	fc.c.end()

	return true
}
