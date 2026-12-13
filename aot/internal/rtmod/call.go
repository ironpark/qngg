package rtmod

import (
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmenc"
	"github.com/ironpark/qngg/aot/internal/wasmmod"
)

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
	c.Op(wasmenc.OpI64Ne)
	c.BrIf(0)

	// 2. rt->proto_epoch == ProtoEpoch (CalleeBC has aot_inlined = 1 so freeing
	//    either fn or CalleeBC bumps proto_epoch before any memory reuse), or
	//    the epoch cell, revalidated when it is stale (epoch_cell.go).
	t := &dc.target
	emitEpochGuardCode(c, abi, funcIdentityGuard(t.EpochCell, t.ProtoEpoch, t.ExpectedFunc, t.CalleeBC),
		pCtx, pCallerRT, nil, 0)

	// 3. slot = CalleeBC->aot_slot; require slot != 0 && slot != Tier1Slot
	//    so we only bypass call_indirect once CalleeBC's MIR O2 slot is
	//    installed (and stop immediately if CalleeBC deopts or unbinds).
	c.I32Const(int32(dc.target.CalleeBC))
	c.Mem(wasmenc.OpI32Load, 2, abi.OffFuncBCAOTSlot)
	c.LocalTee(lSlot)
	c.Op(wasmenc.OpI32Eqz)
	c.LocalGet(lSlot)
	c.I32Const(int32(dc.tier1Slot))
	c.Op(wasmenc.OpI32Eq)
	c.Op(wasmenc.OpI32Or)
	c.BrIf(0)

	// 4. CalleeBC->realm == ctx.
	c.I32Const(int32(dc.target.CalleeBC))
	c.Mem(wasmenc.OpI32Load, 2, abi.OffFuncBCRealm)
	c.LocalGet(pCtx)
	c.Op(wasmenc.OpI32Ne)
	c.BrIf(0)

	// 5. Stack check: newSP = savedSP - frameBytes >= rt->stack_limit (no underflow).
	c.GlobalGet(0)
	c.LocalTee(lSavedSP)
	c.I32Const(int32(frameBytes))
	c.Op(wasmenc.OpI32Sub)
	c.LocalTee(lNewSP)
	c.LocalGet(pCallerRT)
	c.Mem(wasmenc.OpI32Load, 2, abi.OffRTStackLimit)
	c.Op(wasmenc.OpI32LtU)
	c.LocalGet(lNewSP)
	c.LocalGet(lSavedSP)
	c.Op(wasmenc.OpI32GeU)
	c.Op(wasmenc.OpI32Or)
	c.BrIf(0)

	// 6. A target Alt compiled: its generation cell is valid (it was not
	//    recompiled since).
	if dc.genCell != 0 {
		c.I32Const(int32(dc.genCell))
		c.Mem(wasmenc.OpI32Load, 2, 0)
		c.Op(wasmenc.OpI32Eqz)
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
		c.Mem(wasmenc.OpI64Store, 3, off)
	}

	if off+4 <= abi.SizeofStackFrame {
		c.LocalGet(lNewSP)
		c.I32Const(0)
		c.Mem(wasmenc.OpI32Store, 2, off)
	}

	c.LocalGet(lNewSP)
	c.LocalGet(pCallerSF)
	c.Mem(wasmenc.OpI32Store, 2, abi.OffStackFramePrevFrame)

	c.LocalGet(lNewSP)
	c.LocalGet(pFn)
	c.Mem(wasmenc.OpI64Store, 3, abi.OffStackFrameCurFunc)

	c.I32Const(int32(dc.target.CalleeBC))
	c.Mem(wasmenc.OpI32Load, 2, abi.OffFuncBCByteCodeBuf)
	c.LocalTee(lPtr)
	c.If(wasmenc.TypeVoid)
	c.LocalGet(lNewSP)
	c.LocalGet(lPtr)
	c.I32Const(1)
	c.Op(wasmenc.OpI32Add)
	c.Mem(wasmenc.OpI32Store, 2, abi.OffStackFrameCurPC)
	c.End()

	if dc.strict {
		c.LocalGet(lNewSP)
		c.I32Const(int32(abi.MaskStackFrameIsStrict))
		c.Mem(wasmenc.OpI32Store8, 0, abi.OffStackFrameIsStrictByte)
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
	c.Mem(wasmenc.OpI32Store, 2, abi.OffRTCurStackFrame)

	c.LocalGet(pCallerRT)
	c.Mem(wasmenc.OpI64Load, 3, abi.OffRTAOTNewTarget)
	c.LocalTee(lPrevNT)
	c.U64Const(rtabi.JSUndefined)
	c.Op(wasmenc.OpI64Ne)
	c.If(wasmenc.TypeVoid)
	c.LocalGet(pCallerRT)
	c.U64Const(rtabi.JSUndefined)
	c.Mem(wasmenc.OpI64Store, 3, abi.OffRTAOTNewTarget)
	c.End()

	// Direct intra-module Wasm `call` (skips call_indirect + table lookup + VMContext switch).
	c.LocalGet(pCtx)
	c.LocalGet(pFn)
	c.LocalGet(pThis)
	pushArgcArgv()
	c.I32Const(int32(dc.target.CalleeBC))
	c.Mem(wasmenc.OpI32Load, 2, abi.OffFuncBCAOTIC)
	c.CallModuleFunc(dc.targetFuncIdx)
	c.LocalSet(lRet)

	c.LocalGet(lRet)
	c.U64Const(rtabi.JSException)
	c.Op(wasmenc.OpI64Eq)
	c.If(wasmenc.TypeVoid)
	c.LocalGet(pCtx)
	c.CallRT(rtabi.OnCallException)
	c.End()

	c.LocalGet(lPrevNT)
	c.U64Const(rtabi.JSUndefined)
	c.Op(wasmenc.OpI64Ne)
	c.If(wasmenc.TypeVoid)
	c.LocalGet(pCallerRT)
	c.LocalGet(lPrevNT)
	c.Mem(wasmenc.OpI64Store, 3, abi.OffRTAOTNewTarget)
	c.End()

	c.LocalGet(pCallerRT)
	c.LocalGet(pCallerSF)
	c.Mem(wasmenc.OpI32Store, 2, abi.OffRTCurStackFrame)

	c.LocalGet(lSavedSP)
	c.GlobalSet(0)

	c.LocalGet(lRet)
	c.Op(wasmenc.OpReturn)
}
