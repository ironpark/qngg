package rtmod

import (
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmmod"
)

// Direct AOT -> AOT calls go through the shared $call0..$call3 / $callN
// helpers of wasmmod (see wasmmod.BuildDirectCallFixed).

func (fc *funcCompiler) directCallEnabled() bool {
	return fc.abi.HasDirectCall()
}

const maxBorrowedCallArgs = 8

// borrowedCallInfo describes borrowed callee, receiver (`this`), and/or
// arguments for a direct call instruction so the AOT->AOT fast path skips
// dup/free RMWs.
type borrowedCallInfo struct {
	hasFunc  bool
	funcReg  uint32
	hasThis  bool
	thisSrc  borrowedSource
	argSrc   [maxBorrowedCallArgs]borrowedSource // valid when argValid[j] is true
	argValid [maxBorrowedCallArgs]bool
}

// emitCallDirect emits OpCall / OpTailCall / OpCallMethod / OpTailCallMethod
// using the direct AOT->AOT call_indirect fast path with fallback to qjs_rt_call*.
func (fc *funcCompiler) emitCallDirect(
	funcSlot, thisSlot uint32,
	hasThis bool,
	argc, argStackBase int,
	argSlots []uint32,
	unwindDepth int,
	catches []catchFrame,
) {

	info := fc.activeCallBorrow
	hid := wasmmod.DirectCallHelperID(argc)

	if argc <= 3 {
		fc.mod.UseHelper(hid, func() wasmmod.Func { return wasmmod.BuildDirectCallFixed(&fc.mod.Module, fc.abi, argc) })
	} else {
		fc.mod.UseHelper(hid, func() wasmmod.Func { return wasmmod.BuildDirectCallVar(&fc.mod.Module, fc.abi) })
	}

	invokeCall := func() {
		fc.c.CallHelper(hid)
	}

	fc.emitUpdateCurPC()
	fc.emitCallDirectInvoke(invokeCall, funcSlot, thisSlot, hasThis, argc, argSlots, &info)

	// Check if direct call declined (JSUninitialized -> fallback to qjs_rt_call*).
	fc.c.U64Const(rtabi.JSUninitialized)
	fc.c.Op(opI64Eq)
	fc.c.If(tVoid)
	fc.pushFrame(ctrlIf, -1)

	fc.emitCallDirectSlowFallback(funcSlot, thisSlot, hasThis, argc, argSlots, &info)

	fc.c.Else()

	fc.emitCallDirectFastCleanup(funcSlot, thisSlot, hasThis, argc, argStackBase, argSlots, &info)

	fc.popFrame()
	fc.c.End()

	fc.emitCheckException(fc.tmpRes, unwindDepth, catches)
}

func (fc *funcCompiler) emitPushThisBorrowed(thisSlot uint32, hasThis bool, info *borrowedCallInfo) {
	if !hasThis {
		fc.c.U64Const(rtabi.JSUndefined)

		return
	}

	if !info.hasThis {
		fc.c.LocalGet(thisSlot)

		return
	}

	if !info.thisSrc.isThis || fc.fn.Strict {
		fc.c.LocalGet(info.thisSrc.localReg)

		return
	}

	// Sloppy `this` paired with OpGetField2: paramThisVal if already an
	// object, else the boxed receiver materialized into thisSlot by OpGetField2.
	fc.c.LocalGet(paramThisVal)
	fc.c.LocalGet(thisSlot)
	fc.c.LocalGet(paramThisVal)
	fc.c.U64Const(rtabi.ObjectTagThreshold)
	fc.c.Op(opI64GeU)
	fc.c.Op(opSelect)
}

func (fc *funcCompiler) emitCallDirectInvoke(
	invokeCall func(),
	funcSlot, thisSlot uint32,
	hasThis bool,
	argc int,
	argSlots []uint32,
	info *borrowedCallInfo,
) {
	pushFunc := func() {
		if info.hasFunc {
			fc.c.LocalGet(info.funcReg)
		} else {
			fc.c.LocalGet(funcSlot)
		}
	}

	if argc <= 3 {
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(fc.fnStackFrame)
		fc.c.LocalGet(fc.fnRT)
		pushFunc()
		fc.emitPushThisBorrowed(thisSlot, hasThis, info)

		for i := range argc {
			if info.argValid[i] {
				fc.c.LocalGet(info.argSrc[i].localReg)
			} else {
				fc.c.LocalGet(argSlots[i])
			}
		}

		invokeCall()
		fc.c.LocalTee(fc.tmpRes)

		return
	}

	fc.emitAllocTempSP(argc)

	for i := range argc {
		fc.c.LocalGet(fc.tmpPtr)

		if i < maxBorrowedCallArgs && info.argValid[i] {
			fc.c.LocalGet(info.argSrc[i].localReg)
		} else {
			fc.c.LocalGet(argSlots[i])
		}

		fc.c.Mem(opI64Store, 3, uint32(i)*8)
	}

	fc.c.LocalGet(paramCtx)
	fc.c.LocalGet(fc.fnStackFrame)
	fc.c.LocalGet(fc.fnRT)
	pushFunc()
	fc.emitPushThisBorrowed(thisSlot, hasThis, info)
	fc.c.I32Const(int32(argc))
	fc.c.LocalGet(fc.tmpPtr)
	invokeCall()
	fc.c.LocalSet(fc.tmpRes)
	fc.emitRestoreTempSP()
	fc.c.LocalGet(fc.tmpRes)
}

func (fc *funcCompiler) emitCallDirectSlowFallback(
	funcSlot, thisSlot uint32,
	hasThis bool,
	argc int,
	argSlots []uint32,
	info *borrowedCallInfo,
) {
	// Slow path: materialize any borrowed callee/receiver/args into their owned
	// slots before calling qjs_rt_call* (which consumes all inputs).
	if info.hasFunc {
		fc.c.LocalGet(info.funcReg)
		fc.c.LocalSet(funcSlot)
		fc.emitDupIfRC(funcSlot)
	}

	if hasThis && info.hasThis {
		fc.emitMaterializeCallThis(thisSlot, info.thisSrc)
	}

	for i := range min(argc, maxBorrowedCallArgs) {
		if info.argValid[i] {
			fc.c.LocalGet(info.argSrc[i].localReg)
			fc.c.LocalSet(argSlots[i])
			fc.emitDupIfRC(argSlots[i])
		}
	}

	fc.emitCallSlow(funcSlot, thisSlot, hasThis, argc, argSlots)
}

func (fc *funcCompiler) emitCallDirectFastCleanup(
	funcSlot, thisSlot uint32,
	hasThis bool,
	argc, argStackBase int,
	argSlots []uint32,
	info *borrowedCallInfo,
) {
	// Fast path succeeded (normal return or JSException): inline-free every
	// owned (non-borrowed, possibly-RC) operand. funcSlot is guaranteed JS_TAG_OBJECT.
	if !info.hasFunc {
		fc.emitFreeKnownRC(funcSlot, 0, false)
	}

	if hasThis {
		if !info.hasThis {
			if fc.inType(argStackBase-2) == vtAny {
				fc.emitFreeIfRC(thisSlot)
			}
		} else if info.thisSrc.isThis && !fc.fn.Strict {
			// No-op (JSUndefined) when paramThisVal was an object; frees boxed
			// primitive materialized by OpGetField2 otherwise.
			fc.emitFreeIfRC(thisSlot)
		}
	}

	for i := range argc {
		if (i >= maxBorrowedCallArgs || !info.argValid[i]) && fc.inType(argStackBase+i) == vtAny {
			fc.emitFreeIfRC(argSlots[i])
		}
	}
}

// emitMaterializeCallThis prepares an owned receiver in thisSlot before
// entering qjs_rt_call* on a direct-call decline.
func (fc *funcCompiler) emitMaterializeCallThis(thisSlot uint32, src borrowedSource) {
	if !src.isThis || fc.fn.Strict {
		fc.c.LocalGet(src.localReg)
		fc.c.LocalSet(thisSlot)
		fc.emitDupIfRC(thisSlot)

		return
	}

	// Sloppy `this`: if paramThisVal was an object, OpGetField2 left thisSlot
	// as JSUndefined so dup paramThisVal now; otherwise thisSlot already holds
	// the owned boxed receiver from OpGetField2.
	fc.c.LocalGet(paramThisVal)
	fc.c.U64Const(rtabi.ObjectTagThreshold)
	fc.c.Op(opI64GeU)
	fc.c.If(tVoid)
	fc.c.LocalGet(paramThisVal)
	fc.c.LocalSet(thisSlot)
	fc.emitDupIfRC(thisSlot)
	fc.c.End()
}

// emitCallSlow invokes qjs_rt_call0..3 or qjs_rt_call (consuming all inputs)
// and stores the result in fc.tmpRes without checking JSException yet.
func (fc *funcCompiler) emitCallSlow(
	funcSlot, thisSlot uint32,
	hasThis bool,
	argc int,
	argSlots []uint32,
) {
	pushThis := func() {
		if hasThis {
			fc.c.LocalGet(thisSlot)
		} else {
			fc.c.U64Const(rtabi.JSUndefined)
		}
	}

	switch argc {
	case 0:
		fc.mod.UseRT(rtabi.Call0)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(funcSlot)
		pushThis()
		fc.c.CallRT(rtabi.Call0)
		fc.c.LocalSet(fc.tmpRes)
	case 1:
		fc.mod.UseRT(rtabi.Call1)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(funcSlot)
		pushThis()
		fc.c.LocalGet(argSlots[0])
		fc.c.CallRT(rtabi.Call1)
		fc.c.LocalSet(fc.tmpRes)
	case 2:
		fc.mod.UseRT(rtabi.Call2)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(funcSlot)
		pushThis()
		fc.c.LocalGet(argSlots[0])
		fc.c.LocalGet(argSlots[1])
		fc.c.CallRT(rtabi.Call2)
		fc.c.LocalSet(fc.tmpRes)
	case 3:
		fc.mod.UseRT(rtabi.Call3)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(funcSlot)
		pushThis()
		fc.c.LocalGet(argSlots[0])
		fc.c.LocalGet(argSlots[1])
		fc.c.LocalGet(argSlots[2])
		fc.c.CallRT(rtabi.Call3)
		fc.c.LocalSet(fc.tmpRes)
	default:
		fc.emitAllocTempSP(argc)

		for i := range argc {
			fc.c.LocalGet(fc.tmpPtr)
			fc.c.LocalGet(argSlots[i])
			fc.c.Mem(opI64Store, 3, uint32(i)*8)
		}

		fc.mod.UseRT(rtabi.Call)
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(funcSlot)
		pushThis()
		fc.c.I32Const(int32(argc))
		fc.c.LocalGet(fc.tmpPtr)
		fc.c.CallRT(rtabi.Call)
		fc.c.LocalSet(fc.tmpRes)
		fc.emitRestoreTempSP()
	}
}

func emitBatchDirectCallGuards(
	c *wasmmod.Code,
	abi *rtabi.ABI,
	dc resolvedBatchDirectCall,
	pCtx, pCallerRT, pFn uint32,
	lSlot, lSavedSP, lNewSP uint32,
	frameBytes uint32,
) {
	// 1. fn == ExpectedFunc (1 i64 compare proves JS_TAG_OBJECT, class_id,
	//    CalleeBC, and var_ref_count == 0 when paired with proto_epoch).
	c.LocalGet(pFn)
	c.U64Const(dc.target.ExpectedFunc)
	c.Op(opI64Ne)
	c.BrIf(0)

	// 2. rt->proto_epoch == ProtoEpoch (CalleeBC has aot_inlined = 1 so freeing
	//    either fn or CalleeBC bumps proto_epoch before any memory reuse), or
	//    the epoch cell, revalidated when it is stale (epoch_cell.go).
	t := &dc.target
	emitEpochGuardCode(c, abi, funcIdentityGuard(t.EpochCell, t.ProtoEpoch, t.ExpectedFunc, t.CalleeBC),
		pCtx, pCallerRT, nil, 0)

	// 3. slot = CalleeBC->aot_slot; require slot != 0 && slot != Tier1Slot
	//    so we only bypass call_indirect once CalleeBC's Tier 1.5 slot is
	//    installed (and stop immediately if CalleeBC deopts or unbinds).
	c.I32Const(int32(dc.target.CalleeBC))
	c.Mem(opI32Load, 2, abi.OffFuncBCAOTSlot)
	c.LocalTee(lSlot)
	c.Op(opI32Eqz)
	c.LocalGet(lSlot)
	c.I32Const(int32(dc.tier1Slot))
	c.Op(opI32Eq)
	c.Op(opI32Or)
	c.BrIf(0)

	// 4. CalleeBC->realm == ctx.
	c.I32Const(int32(dc.target.CalleeBC))
	c.Mem(opI32Load, 2, abi.OffFuncBCRealm)
	c.LocalGet(pCtx)
	c.Op(opI32Ne)
	c.BrIf(0)

	// 5. Stack check: newSP = savedSP - frameBytes >= rt->stack_limit (no underflow).
	c.GlobalGet(0)
	c.LocalTee(lSavedSP)
	c.I32Const(int32(frameBytes))
	c.Op(opI32Sub)
	c.LocalTee(lNewSP)
	c.LocalGet(pCallerRT)
	c.Mem(opI32Load, 2, abi.OffRTStackLimit)
	c.Op(opI32LtU)
	c.LocalGet(lNewSP)
	c.LocalGet(lSavedSP)
	c.Op(opI32GeU)
	c.Op(opI32Or)
	c.BrIf(0)

	// 6. A target Alt compiled: its generation cell is valid (it was not
	//    recompiled since).
	if dc.genCell != 0 {
		c.I32Const(int32(dc.genCell))
		c.Mem(opI32Load, 2, 0)
		c.Op(opI32Eqz)
		c.BrIf(0)
	}
}

func emitBatchDirectCallSetupFrame(
	c *wasmmod.Code,
	abi *rtabi.ABI,
	dc resolvedBatchDirectCall,
	pCallerSF, pFn uint32,
	lPtr, lNewSP uint32,
) {
	c.LocalGet(lNewSP)
	c.GlobalSet(0)

	var off uint32
	for ; off+8 <= abi.SizeofStackFrame; off += 8 {
		if off == abi.OffStackFrameCurFunc {
			continue
		}

		c.LocalGet(lNewSP)
		c.I64Const(0)
		c.Mem(opI64Store, 3, off)
	}

	if off+4 <= abi.SizeofStackFrame {
		c.LocalGet(lNewSP)
		c.I32Const(0)
		c.Mem(opI32Store, 2, off)
	}

	c.LocalGet(lNewSP)
	c.LocalGet(pCallerSF)
	c.Mem(opI32Store, 2, abi.OffStackFramePrevFrame)

	c.LocalGet(lNewSP)
	c.LocalGet(pFn)
	c.Mem(opI64Store, 3, abi.OffStackFrameCurFunc)

	c.I32Const(int32(dc.target.CalleeBC))
	c.Mem(opI32Load, 2, abi.OffFuncBCByteCodeBuf)
	c.LocalTee(lPtr)
	c.If(tVoid)
	c.LocalGet(lNewSP)
	c.LocalGet(lPtr)
	c.I32Const(1)
	c.Op(opI32Add)
	c.Mem(opI32Store, 2, abi.OffStackFrameCurPC)
	c.End()

	if dc.strict {
		c.LocalGet(lNewSP)
		c.I32Const(int32(abi.MaskStackFrameIsStrict))
		c.Mem(opI32Store8, 0, abi.OffStackFrameIsStrictByte)
	}
}

func emitBatchDirectCallLinkAndInvoke(
	c *wasmmod.Code,
	abi *rtabi.ABI,
	dc resolvedBatchDirectCall,
	pCtx, pCallerSF, pCallerRT, pFn, pThis uint32,
	lSavedSP, lNewSP, lPrevNT, lRet uint32,
	pushArgcArgv func(),
) {
	c.LocalGet(pCallerRT)
	c.LocalGet(lNewSP)
	c.Mem(opI32Store, 2, abi.OffRTCurStackFrame)

	c.LocalGet(pCallerRT)
	c.Mem(opI64Load, 3, abi.OffRTAOTNewTarget)
	c.LocalTee(lPrevNT)
	c.U64Const(rtabi.JSUndefined)
	c.Op(opI64Ne)
	c.If(tVoid)
	c.LocalGet(pCallerRT)
	c.U64Const(rtabi.JSUndefined)
	c.Mem(opI64Store, 3, abi.OffRTAOTNewTarget)
	c.End()

	// Direct intra-module Wasm `call` (skips call_indirect + table lookup + VMContext switch).
	c.LocalGet(pCtx)
	c.LocalGet(pFn)
	c.LocalGet(pThis)
	pushArgcArgv()
	c.I32Const(int32(dc.target.CalleeBC))
	c.Mem(opI32Load, 2, abi.OffFuncBCAOTIC)
	c.CallModuleFunc(dc.targetFuncIdx)
	c.LocalSet(lRet)

	c.LocalGet(lRet)
	c.U64Const(rtabi.JSException)
	c.Op(opI64Eq)
	c.If(tVoid)
	c.LocalGet(pCtx)
	c.CallRT(rtabi.OnCallException)
	c.End()

	c.LocalGet(lPrevNT)
	c.U64Const(rtabi.JSUndefined)
	c.Op(opI64Ne)
	c.If(tVoid)
	c.LocalGet(pCallerRT)
	c.LocalGet(lPrevNT)
	c.Mem(opI64Store, 3, abi.OffRTAOTNewTarget)
	c.End()

	c.LocalGet(pCallerRT)
	c.LocalGet(pCallerSF)
	c.Mem(opI32Store, 2, abi.OffRTCurStackFrame)

	c.LocalGet(lSavedSP)
	c.GlobalSet(0)

	c.LocalGet(lRet)
	c.Op(opReturn)
}
func isDirectCallOp(op qjsbc.Op) bool {
	return op == qjsbc.OpCall || op == qjsbc.OpTailCall ||
		op == qjsbc.OpCallMethod || op == qjsbc.OpTailCallMethod
}

// getOrCreateBatchDirectCallHelper returns the module-internal extra helper
// index for a guarded intra-batch direct Wasm `call` to dc.targetFuncIdx.
// Helpers are deduplicated across all callers in the batch.
