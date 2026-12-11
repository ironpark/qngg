package wasmmod

import (
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmenc"
)

// Direct AOT -> AOT call_indirect dispatch (bypassing qjs_rt_call* ->
// JS_CallInternal -> qjs_aot_dispatch).
//
// Each shared module-internal helper ($call0..$call3, $callN) borrows all
// JSValue operands and attempts an inline Wasm call_indirect through
// qjs.__indirect_function_table with a minimal linear-memory JSStackFrame on
// __stack_pointer. If the callee is not a direct-callable AOT bytecode
// function (C builtin, interpreter function, var_ref_count > 0, cross-realm,
// stack overflow, or Tier 2 shared-memory guard decline returning
// JS_UNINITIALIZED), the helper returns JS_UNINITIALIZED so the caller falls
// back cleanly to qjs_rt_call*.

// DirectCallHelperID returns the helper for a direct call with argc arguments:
// $call0..$call3, or $callN for more.
func DirectCallHelperID(argc int) HelperID {
	switch argc {
	case 0:
		return HelperCall0
	case 1:
		return HelperCall1
	case 2:
		return HelperCall2
	case 3:
		return HelperCall3
	default:
		return HelperCallN
	}
}

// BuildDirectCallFixed builds a shared internal Wasm helper for 0..3
// argument direct AOT->AOT calls:
//
//	(ctx i32, callerSF i32, callerRT i32, fn i64, thisV i64 [, a0..a{K-1} i64]) -> i64
//
// All JSValue parameters are borrowed. Returns JSUninitialized on decline.
func BuildDirectCallFixed(m *Module, abi *rtabi.ABI, argc int) Func {
	m.NeedMemory = true
	m.NeedSP = true
	m.NeedTable = true
	m.UseRT(rtabi.OnCallException)

	params := make([]rtabi.ValType, 0, 5+argc)
	params = append(params, rtabi.I32, rtabi.I32, rtabi.I32, rtabi.I64, rtabi.I64)

	for range argc {
		params = append(params, rtabi.I64)
	}

	const (
		pCtx      uint32 = 0
		pCallerSF uint32 = 1
		pCallerRT uint32 = 2
		pFn       uint32 = 3
		pThis     uint32 = 4
		pArgBase  uint32 = 5
	)

	base := pArgBase + uint32(argc)
	lPtr := base + 0
	lBC := base + 1
	lSlot := base + 2
	lSavedSP := base + 3
	lNewSP := base + 4
	lBCBuf := base + 5
	lPrevNT := base + 6
	lRet := base + 7

	locals := []byte{
		wasmenc.TypeI32, wasmenc.TypeI32, wasmenc.TypeI32, wasmenc.TypeI32,
		wasmenc.TypeI32, wasmenc.TypeI32, wasmenc.TypeI64, wasmenc.TypeI64,
	}
	c := &Code{}

	sfAligned := (abi.SizeofStackFrame + 7) &^ 7
	frameBytes := max((sfAligned+uint32(argc)*8+15)&^15, 96)

	c.Block(wasmenc.TypeVoid) // $decline (label 0)

	emitDirectCallGuards(c, abi, pCtx, pCallerRT, pFn, lPtr, lBC, lSlot, lSavedSP, lNewSP, frameBytes)

	if abi.HasPackedStackFrameLayout() {
		c.LocalGet(lNewSP)
		c.GlobalSet(0)

		if argc > 0 {
			c.LocalGet(lNewSP)
			c.I32Const(int32(sfAligned))
			c.Op(wasmenc.OpI32Add)
			c.LocalSet(lPtr)
		}

		EmitPackedStackFrame(c, abi, lNewSP, PackedSFSource{
			PushPrevFrame: func() {
				c.LocalGet(pCallerSF)
				c.Op(wasmenc.OpI64ExtendI32U)
			},
			PushCurFunc: func() {
				c.LocalGet(pFn)
			},
			PushArgBuf: func() {
				if argc > 0 {
					c.LocalGet(lPtr)
					c.Op(wasmenc.OpI64ExtendI32U)
				} else {
					c.I64Const(0)
				}
			},
			PushCurPC: func() {
				c.LocalGet(lBC)
				c.Mem(wasmenc.OpI32Load, 2, abi.OffFuncBCByteCodeBuf)
				c.LocalTee(lBCBuf)
				c.I32Const(1)
				c.Op(wasmenc.OpI32Add)
				c.I32Const(0)
				c.LocalGet(lBCBuf)
				c.Op(wasmenc.OpSelect)
				c.Op(wasmenc.OpI64ExtendI32U)
			},
			PushArgCount: func() {
				c.I64Const(int64(uint16(argc)))
			},
			PushStrict: func() {
				c.I64Const(int64(abi.MaskStackFrameIsStrict))
				c.I64Const(0)
				c.LocalGet(lBC)
				c.Mem(wasmenc.OpI32Load8U, 0, abi.OffFuncBCIsStrictByte)
				c.I32Const(int32(abi.MaskFuncBCIsStrict))
				c.Op(wasmenc.OpI32And)
				c.Op(wasmenc.OpSelect)
			},
		})

		for i := range argc {
			c.LocalGet(lPtr)
			c.LocalGet(pArgBase + uint32(i))
			c.Mem(wasmenc.OpI64Store, 3, uint32(i)*8)
		}
	} else {
		emitDirectCallSetupFrame(c, abi, pCallerSF, pFn, lPtr, lBC, lNewSP)

		if argc > 0 {
			EmitDirectCallStoreArgs(c, abi, lNewSP, lPtr, sfAligned, pArgBase, argc)
		}
	}

	emitDirectCallLinkAndInvoke(
		c, abi, pCtx, pCallerSF, pCallerRT, pFn, pThis, lBC, lSlot, lSavedSP, lNewSP, lPrevNT, lRet,
		func() {
			c.I32Const(int32(argc))

			if argc > 0 {
				c.LocalGet(lPtr)
			} else {
				c.I32Const(0)
			}
		})

	c.End() // $decline
	c.U64Const(rtabi.JSUninitialized)

	return Func{
		Sig:    rtabi.FuncSig{Params: params, Results: []rtabi.ValType{rtabi.I64}},
		Locals: locals,
		Body:   c,
	}
}

// BuildDirectCallVar builds a shared internal Wasm helper for >=4
// argument direct AOT->AOT calls where argv is already laid out in memory:
//
//	(ctx i32, callerSF i32, callerRT i32, fn i64, thisV i64, argc i32, argvPtr i32) -> i64
func BuildDirectCallVar(m *Module, abi *rtabi.ABI) Func {
	m.NeedMemory = true
	m.NeedSP = true
	m.NeedTable = true
	m.UseRT(rtabi.OnCallException)

	const (
		pCtx      uint32 = 0
		pCallerSF uint32 = 1
		pCallerRT uint32 = 2
		pFn       uint32 = 3
		pThis     uint32 = 4
		pArgc     uint32 = 5
		pArgv     uint32 = 6

		lPtr     uint32 = 7
		lBC      uint32 = 8
		lSlot    uint32 = 9
		lSavedSP uint32 = 10
		lNewSP   uint32 = 11
		lPrevNT  uint32 = 12
		lRet     uint32 = 13
	)

	locals := []byte{
		wasmenc.TypeI32, wasmenc.TypeI32, wasmenc.TypeI32, wasmenc.TypeI32,
		wasmenc.TypeI32, wasmenc.TypeI64, wasmenc.TypeI64,
	}
	c := &Code{}

	frameBytes := max((abi.SizeofStackFrame+15)&^15, 96)

	c.Block(wasmenc.TypeVoid) // $decline (label 0)

	emitDirectCallGuards(c, abi, pCtx, pCallerRT, pFn, lPtr, lBC, lSlot, lSavedSP, lNewSP, frameBytes)

	if abi.HasPackedStackFrameLayout() {
		c.LocalGet(lNewSP)
		c.GlobalSet(0)

		EmitPackedStackFrame(c, abi, lNewSP, PackedSFSource{
			PushPrevFrame: func() {
				c.LocalGet(pCallerSF)
				c.Op(wasmenc.OpI64ExtendI32U)
			},
			PushCurFunc: func() {
				c.LocalGet(pFn)
			},
			PushArgBuf: func() {
				c.LocalGet(pArgv)
				c.Op(wasmenc.OpI64ExtendI32U)
			},
			PushCurPC: func() {
				c.LocalGet(lBC)
				c.Mem(wasmenc.OpI32Load, 2, abi.OffFuncBCByteCodeBuf)
				c.LocalTee(lPtr)
				c.I32Const(1)
				c.Op(wasmenc.OpI32Add)
				c.I32Const(0)
				c.LocalGet(lPtr)
				c.Op(wasmenc.OpSelect)
				c.Op(wasmenc.OpI64ExtendI32U)
			},
			PushArgCount: func() {
				c.LocalGet(pArgc)
				c.I32Const(0xffff)
				c.Op(wasmenc.OpI32And)
				c.Op(wasmenc.OpI64ExtendI32U)
			},
			PushStrict: func() {
				c.I64Const(int64(abi.MaskStackFrameIsStrict))
				c.I64Const(0)
				c.LocalGet(lBC)
				c.Mem(wasmenc.OpI32Load8U, 0, abi.OffFuncBCIsStrictByte)
				c.I32Const(int32(abi.MaskFuncBCIsStrict))
				c.Op(wasmenc.OpI32And)
				c.Op(wasmenc.OpSelect)
			},
		})
	} else {
		emitDirectCallSetupFrame(c, abi, pCallerSF, pFn, lPtr, lBC, lNewSP)

		c.LocalGet(lNewSP)
		c.LocalGet(pArgv)
		c.Mem(wasmenc.OpI32Store, 2, abi.OffStackFrameArgBuf)

		c.LocalGet(lNewSP)
		c.LocalGet(pArgc)
		c.Mem(wasmenc.OpI32Store16, 1, abi.OffStackFrameArgCount)
	}

	emitDirectCallLinkAndInvoke(
		c, abi, pCtx, pCallerSF, pCallerRT, pFn, pThis, lBC, lSlot, lSavedSP, lNewSP, lPrevNT, lRet,
		func() {
			c.LocalGet(pArgc)
			c.LocalGet(pArgv)
		})

	c.End() // $decline
	c.U64Const(rtabi.JSUninitialized)

	return Func{
		Sig: rtabi.FuncSig{
			Params:  []rtabi.ValType{rtabi.I32, rtabi.I32, rtabi.I32, rtabi.I64, rtabi.I64, rtabi.I32, rtabi.I32},
			Results: []rtabi.ValType{rtabi.I64},
		},
		Locals: locals,
		Body:   c,
	}
}

func emitDirectCallGuards(
	c *Code,
	abi *rtabi.ABI,
	pCtx, pCallerRT, pFn uint32,
	lPtr, lBC, lSlot, lSavedSP, lNewSP uint32,
	frameBytes uint32,
) {
	// 1. fn must be JS_TAG_OBJECT.
	c.LocalGet(pFn)
	c.U64Const(rtabi.ObjectTagThreshold)
	c.Op(wasmenc.OpI64LtU)
	c.BrIf(0)

	// 2. fn->class_id == JS_CLASS_BYTECODE_FUNCTION.
	c.LocalGet(pFn)
	c.Op(wasmenc.OpI32WrapI64)
	c.LocalTee(lPtr)
	c.Mem(wasmenc.OpI32Load16U, 1, abi.OffObjClassID)
	c.I32Const(int32(abi.ClassBytecodeFunction))
	c.Op(wasmenc.OpI32Ne)
	c.BrIf(0)

	// 3. b = fn->u.func.function_bytecode; slot = b->aot_slot != 0.
	c.LocalGet(lPtr)
	c.Mem(wasmenc.OpI32Load, 2, abi.OffObjFuncBytecode)
	c.LocalTee(lBC)
	c.Mem(wasmenc.OpI32Load, 2, abi.OffFuncBCAOTSlot)
	c.LocalTee(lSlot)
	c.Op(wasmenc.OpI32Eqz)
	c.BrIf(0)

	// 4. b->var_ref_count == 0 && b->realm == ctx.
	c.LocalGet(lBC)
	c.Mem(wasmenc.OpI32Load16U, 1, abi.OffFuncBCVarRefCount)
	c.LocalGet(lBC)
	c.Mem(wasmenc.OpI32Load, 2, abi.OffFuncBCRealm)
	c.LocalGet(pCtx)
	c.Op(wasmenc.OpI32Ne)
	c.Op(wasmenc.OpI32Or)
	c.BrIf(0)

	// 5. Stack check: newSP = savedSP - frameBytes >= rt->stack_limit (and no underflow).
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
}

func emitDirectCallSetupFrame(
	c *Code,
	abi *rtabi.ABI,
	pCallerSF, pFn uint32,
	lPtr, lBC, lNewSP uint32,
) {
	// Bump __stack_pointer to reserve sf (+ inline argv).
	c.LocalGet(lNewSP)
	c.GlobalSet(0)

	// Zero JSStackFrame (skipping the 8-byte cur_func slot overwritten below).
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

	// sf->prev_frame = callerSF
	c.LocalGet(lNewSP)
	c.LocalGet(pCallerSF)
	c.Mem(wasmenc.OpI32Store, 2, abi.OffStackFramePrevFrame)

	// sf->cur_func = fn
	c.LocalGet(lNewSP)
	c.LocalGet(pFn)
	c.Mem(wasmenc.OpI64Store, 3, abi.OffStackFrameCurFunc)

	// sf->cur_pc = b->byte_code_buf + 1 (if non-null)
	c.LocalGet(lBC)
	c.Mem(wasmenc.OpI32Load, 2, abi.OffFuncBCByteCodeBuf)
	c.LocalTee(lPtr)
	c.If(wasmenc.TypeVoid)
	c.LocalGet(lNewSP)
	c.LocalGet(lPtr)
	c.I32Const(1)
	c.Op(wasmenc.OpI32Add)
	c.Mem(wasmenc.OpI32Store, 2, abi.OffStackFrameCurPC)
	c.End()

	// sf->is_strict_mode = b->is_strict_mode (sf was zeroed, only write when set)
	c.LocalGet(lBC)
	c.Mem(wasmenc.OpI32Load8U, 0, abi.OffFuncBCIsStrictByte)
	c.I32Const(int32(abi.MaskFuncBCIsStrict))
	c.Op(wasmenc.OpI32And)
	c.If(wasmenc.TypeVoid)
	c.LocalGet(lNewSP)
	c.I32Const(int32(abi.MaskStackFrameIsStrict))
	c.Mem(wasmenc.OpI32Store8, 0, abi.OffStackFrameIsStrictByte)
	c.End()
}

func emitDirectCallLinkAndInvoke(
	c *Code,
	abi *rtabi.ABI,
	pCtx, pCallerSF, pCallerRT, pFn, pThis uint32,
	lBC, lSlot, lSavedSP, lNewSP, lPrevNT, lRet uint32,
	pushArgcArgv func(),
) {
	// Link rt->current_stack_frame = &sf.
	c.LocalGet(pCallerRT)
	c.LocalGet(lNewSP)
	c.Mem(wasmenc.OpI32Store, 2, abi.OffRTCurStackFrame)

	// Save & clear rt->aot_cur_new_target (skip store when already undefined).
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

	// call_indirect (type 0 = JSAOTFunc, table 0 = __indirect_function_table).
	c.LocalGet(pCtx)
	c.LocalGet(pFn)
	c.LocalGet(pThis)
	pushArgcArgv()
	c.LocalGet(lBC)
	c.Mem(wasmenc.OpI32Load, 2, abi.OffFuncBCAOTIC)
	c.LocalGet(lSlot)
	c.CallIndirect(0, 0)
	c.LocalSet(lRet)

	// On exception, build backtrace while sf is still linked in rt->current_stack_frame.
	c.LocalGet(lRet)
	c.U64Const(rtabi.JSException)
	c.Op(wasmenc.OpI64Eq)
	c.If(wasmenc.TypeVoid)
	c.LocalGet(pCtx)
	c.CallRT(rtabi.OnCallException)
	c.End()

	// Restore rt->aot_cur_new_target, rt->current_stack_frame, __stack_pointer.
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

// EmitDirectCallStoreArgs points the frame at lNewSP to an inline argv
// sfAligned bytes above it (address left in lPtr), stores argc, and copies the
// argc i64 locals from pArgBase into argv. It serves frames that are not
// written with EmitPackedStackFrame.
func EmitDirectCallStoreArgs(
	c *Code,
	abi *rtabi.ABI,
	lNewSP, lPtr, sfAligned, pArgBase uint32,
	argc int,
) {
	c.LocalGet(lNewSP)
	c.I32Const(int32(sfAligned))
	c.Op(wasmenc.OpI32Add)
	c.LocalSet(lPtr)

	c.LocalGet(lNewSP)
	c.LocalGet(lPtr)
	c.Mem(wasmenc.OpI32Store, 2, abi.OffStackFrameArgBuf)

	c.LocalGet(lNewSP)
	c.I32Const(int32(argc))
	c.Mem(wasmenc.OpI32Store16, 1, abi.OffStackFrameArgCount)

	for i := range argc {
		c.LocalGet(lPtr)
		c.LocalGet(pArgBase + uint32(i))
		c.Mem(wasmenc.OpI64Store, 3, uint32(i)*8)
	}
}
