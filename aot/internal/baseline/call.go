package baseline

import "github.com/ironpark/qngg/aot/internal/qjsbc"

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

func (a *ABI) hasInlineStackCheck() bool {
	return a.OffCtxRuntime != 0 && a.OffRTStackLimit != 0
}

func (a *ABI) hasDirectCall() bool {
	return a.OffRTCurStackFrame != 0 &&
		a.OffRTStackLimit != 0 &&
		a.OffRTAOTNewTarget != 0 &&
		a.OffObjFuncBytecode != 0 &&
		a.OffFuncBCAOTSlot != 0 &&
		a.OffFuncBCAOTIC != 0 &&
		a.OffFuncBCRealm != 0 &&
		a.OffFuncBCVarRefCount != 0 &&
		a.OffFuncBCByteCodeBuf != 0 &&
		a.MaskFuncBCIsStrict != 0 &&
		a.SizeofStackFrame >= 32 &&
		a.OffStackFrameCurFunc != 0 &&
		a.OffStackFrameArgBuf != 0 &&
		a.OffStackFrameArgCount != 0 &&
		a.OffStackFrameCurPC != 0 &&
		a.MaskStackFrameIsStrict != 0 &&
		a.ClassBytecodeFunction != 0
}

func (fc *funcCompiler) directCallEnabled() bool {
	return fc.abi.hasDirectCall()
}

func directCallHelperID(argc int) helperID {
	switch argc {
	case 0:
		return helperCall0
	case 1:
		return helperCall1
	case 2:
		return helperCall2
	case 3:
		return helperCall3
	default:
		return helperCallN
	}
}

// buildDirectCallFixedHelper builds a shared internal Wasm helper for 0..3
// argument direct AOT->AOT calls:
//
//	(ctx i32, callerSF i32, callerRT i32, fn i64, thisV i64 [, a0..a{K-1} i64]) -> i64
//
// All JSValue parameters are borrowed. Returns JSUninitialized on decline.
func (fc *funcCompiler) buildDirectCallFixedHelper(argc int) wasmFunc {
	abi := fc.abi

	fc.mod.needMemory = true
	fc.mod.needSP = true
	fc.mod.needTable = true
	fc.mod.useRT(rtOnCallException)

	params := make([]ValType, 0, 5+argc)
	params = append(params, I32, I32, I32, I64, I64)

	for range argc {
		params = append(params, I64)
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

	locals := []byte{tI32, tI32, tI32, tI32, tI32, tI32, tI64, tI64}
	c := &wasmCode{}

	sfAligned := (abi.SizeofStackFrame + 7) &^ 7
	frameBytes := max((sfAligned+uint32(argc)*8+15)&^15, 96)

	c.block(tVoid) // $decline (label 0)

	emitDirectCallGuards(c, abi, pCtx, pCallerRT, pFn, lPtr, lBC, lSlot, lSavedSP, lNewSP, frameBytes)

	if abi.hasPackedStackFrameLayout() {
		c.localGet(lNewSP)
		c.globalSet(0)

		if argc > 0 {
			c.localGet(lNewSP)
			c.i32Const(int32(sfAligned))
			c.op(opI32Add)
			c.localSet(lPtr)
		}

		emitPackedStackFrame(c, abi, lNewSP, packedSFSource{
			pushPrevFrame: func() {
				c.localGet(pCallerSF)
				c.op(opI64ExtendI32U)
			},
			pushCurFunc: func() {
				c.localGet(pFn)
			},
			pushArgBuf: func() {
				if argc > 0 {
					c.localGet(lPtr)
					c.op(opI64ExtendI32U)
				} else {
					c.i64Const(0)
				}
			},
			pushCurPC: func() {
				c.localGet(lBC)
				c.mem(opI32Load, 2, abi.OffFuncBCByteCodeBuf)
				c.localTee(lBCBuf)
				c.i32Const(1)
				c.op(opI32Add)
				c.i32Const(0)
				c.localGet(lBCBuf)
				c.op(opSelect)
				c.op(opI64ExtendI32U)
			},
			pushArgCount: func() {
				c.i64Const(int64(uint16(argc)))
			},
			pushStrict: func() {
				c.i64Const(int64(abi.MaskStackFrameIsStrict))
				c.i64Const(0)
				c.localGet(lBC)
				c.mem(opI32Load8U, 0, abi.OffFuncBCIsStrictByte)
				c.i32Const(int32(abi.MaskFuncBCIsStrict))
				c.op(opI32And)
				c.op(opSelect)
			},
		})

		for i := range argc {
			c.localGet(lPtr)
			c.localGet(pArgBase + uint32(i))
			c.mem(opI64Store, 3, uint32(i)*8)
		}
	} else {
		emitDirectCallSetupFrame(c, abi, pCallerSF, pFn, lPtr, lBC, lNewSP)

		if argc > 0 {
			emitDirectCallStoreArgs(c, abi, lNewSP, lPtr, sfAligned, pArgBase, argc)
		}
	}

	emitDirectCallLinkAndInvoke(
		c, abi, pCtx, pCallerSF, pCallerRT, pFn, pThis, lBC, lSlot, lSavedSP, lNewSP, lPrevNT, lRet,
		func() {
			c.i32Const(int32(argc))

			if argc > 0 {
				c.localGet(lPtr)
			} else {
				c.i32Const(0)
			}
		})

	c.end() // $decline
	c.u64Const(JSUninitialized)

	return wasmFunc{
		sig:    FuncSig{Params: params, Results: []ValType{I64}},
		locals: locals,
		body:   c,
	}
}

// buildDirectCallVarHelper builds a shared internal Wasm helper for >=4
// argument direct AOT->AOT calls where argv is already laid out in memory:
//
//	(ctx i32, callerSF i32, callerRT i32, fn i64, thisV i64, argc i32, argvPtr i32) -> i64
func (fc *funcCompiler) buildDirectCallVarHelper() wasmFunc {
	abi := fc.abi

	fc.mod.needMemory = true
	fc.mod.needSP = true
	fc.mod.needTable = true
	fc.mod.useRT(rtOnCallException)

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

	locals := []byte{tI32, tI32, tI32, tI32, tI32, tI64, tI64}
	c := &wasmCode{}

	frameBytes := max((abi.SizeofStackFrame+15)&^15, 96)

	c.block(tVoid) // $decline (label 0)

	emitDirectCallGuards(c, abi, pCtx, pCallerRT, pFn, lPtr, lBC, lSlot, lSavedSP, lNewSP, frameBytes)

	if abi.hasPackedStackFrameLayout() {
		c.localGet(lNewSP)
		c.globalSet(0)

		emitPackedStackFrame(c, abi, lNewSP, packedSFSource{
			pushPrevFrame: func() {
				c.localGet(pCallerSF)
				c.op(opI64ExtendI32U)
			},
			pushCurFunc: func() {
				c.localGet(pFn)
			},
			pushArgBuf: func() {
				c.localGet(pArgv)
				c.op(opI64ExtendI32U)
			},
			pushCurPC: func() {
				c.localGet(lBC)
				c.mem(opI32Load, 2, abi.OffFuncBCByteCodeBuf)
				c.localTee(lPtr)
				c.i32Const(1)
				c.op(opI32Add)
				c.i32Const(0)
				c.localGet(lPtr)
				c.op(opSelect)
				c.op(opI64ExtendI32U)
			},
			pushArgCount: func() {
				c.localGet(pArgc)
				c.i32Const(0xffff)
				c.op(opI32And)
				c.op(opI64ExtendI32U)
			},
			pushStrict: func() {
				c.i64Const(int64(abi.MaskStackFrameIsStrict))
				c.i64Const(0)
				c.localGet(lBC)
				c.mem(opI32Load8U, 0, abi.OffFuncBCIsStrictByte)
				c.i32Const(int32(abi.MaskFuncBCIsStrict))
				c.op(opI32And)
				c.op(opSelect)
			},
		})
	} else {
		emitDirectCallSetupFrame(c, abi, pCallerSF, pFn, lPtr, lBC, lNewSP)

		c.localGet(lNewSP)
		c.localGet(pArgv)
		c.mem(opI32Store, 2, abi.OffStackFrameArgBuf)

		c.localGet(lNewSP)
		c.localGet(pArgc)
		c.mem(opI32Store16, 1, abi.OffStackFrameArgCount)
	}

	emitDirectCallLinkAndInvoke(
		c, abi, pCtx, pCallerSF, pCallerRT, pFn, pThis, lBC, lSlot, lSavedSP, lNewSP, lPrevNT, lRet,
		func() {
			c.localGet(pArgc)
			c.localGet(pArgv)
		})

	c.end() // $decline
	c.u64Const(JSUninitialized)

	return wasmFunc{
		sig:    FuncSig{Params: []ValType{I32, I32, I32, I64, I64, I32, I32}, Results: []ValType{I64}},
		locals: locals,
		body:   c,
	}
}

func emitDirectCallGuards(
	c *wasmCode,
	abi *ABI,
	pCtx, pCallerRT, pFn uint32,
	lPtr, lBC, lSlot, lSavedSP, lNewSP uint32,
	frameBytes uint32,
) {
	// 1. fn must be JS_TAG_OBJECT.
	c.localGet(pFn)
	c.u64Const(ObjectTagThreshold)
	c.op(opI64LtU)
	c.brIf(0)

	// 2. fn->class_id == JS_CLASS_BYTECODE_FUNCTION.
	c.localGet(pFn)
	c.op(opI32WrapI64)
	c.localTee(lPtr)
	c.mem(opI32Load16U, 1, abi.OffObjClassID)
	c.i32Const(int32(abi.ClassBytecodeFunction))
	c.op(opI32Ne)
	c.brIf(0)

	// 3. b = fn->u.func.function_bytecode; slot = b->aot_slot != 0.
	c.localGet(lPtr)
	c.mem(opI32Load, 2, abi.OffObjFuncBytecode)
	c.localTee(lBC)
	c.mem(opI32Load, 2, abi.OffFuncBCAOTSlot)
	c.localTee(lSlot)
	c.op(opI32Eqz)
	c.brIf(0)

	// 4. b->var_ref_count == 0 && b->realm == ctx.
	c.localGet(lBC)
	c.mem(opI32Load16U, 1, abi.OffFuncBCVarRefCount)
	c.localGet(lBC)
	c.mem(opI32Load, 2, abi.OffFuncBCRealm)
	c.localGet(pCtx)
	c.op(opI32Ne)
	c.op(opI32Or)
	c.brIf(0)

	// 5. Stack check: newSP = savedSP - frameBytes >= rt->stack_limit (and no underflow).
	c.globalGet(0)
	c.localTee(lSavedSP)
	c.i32Const(int32(frameBytes))
	c.op(opI32Sub)
	c.localTee(lNewSP)
	c.localGet(pCallerRT)
	c.mem(opI32Load, 2, abi.OffRTStackLimit)
	c.op(opI32LtU)
	c.localGet(lNewSP)
	c.localGet(lSavedSP)
	c.op(opI32GeU)
	c.op(opI32Or)
	c.brIf(0)
}

func emitDirectCallSetupFrame(
	c *wasmCode,
	abi *ABI,
	pCallerSF, pFn uint32,
	lPtr, lBC, lNewSP uint32,
) {
	// Bump __stack_pointer to reserve sf (+ inline argv).
	c.localGet(lNewSP)
	c.globalSet(0)

	// Zero JSStackFrame (skipping the 8-byte cur_func slot overwritten below).
	var off uint32
	for ; off+8 <= abi.SizeofStackFrame; off += 8 {
		if off == abi.OffStackFrameCurFunc {
			continue
		}

		c.localGet(lNewSP)
		c.i64Const(0)
		c.mem(opI64Store, 3, off)
	}

	if off+4 <= abi.SizeofStackFrame {
		c.localGet(lNewSP)
		c.i32Const(0)
		c.mem(opI32Store, 2, off)
	}

	// sf->prev_frame = callerSF
	c.localGet(lNewSP)
	c.localGet(pCallerSF)
	c.mem(opI32Store, 2, abi.OffStackFramePrevFrame)

	// sf->cur_func = fn
	c.localGet(lNewSP)
	c.localGet(pFn)
	c.mem(opI64Store, 3, abi.OffStackFrameCurFunc)

	// sf->cur_pc = b->byte_code_buf + 1 (if non-null)
	c.localGet(lBC)
	c.mem(opI32Load, 2, abi.OffFuncBCByteCodeBuf)
	c.localTee(lPtr)
	c.ifOpen(tVoid)
	c.localGet(lNewSP)
	c.localGet(lPtr)
	c.i32Const(1)
	c.op(opI32Add)
	c.mem(opI32Store, 2, abi.OffStackFrameCurPC)
	c.end()

	// sf->is_strict_mode = b->is_strict_mode (sf was zeroed, only write when set)
	c.localGet(lBC)
	c.mem(opI32Load8U, 0, abi.OffFuncBCIsStrictByte)
	c.i32Const(int32(abi.MaskFuncBCIsStrict))
	c.op(opI32And)
	c.ifOpen(tVoid)
	c.localGet(lNewSP)
	c.i32Const(int32(abi.MaskStackFrameIsStrict))
	c.mem(opI32Store8, 0, abi.OffStackFrameIsStrictByte)
	c.end()
}

func emitDirectCallLinkAndInvoke(
	c *wasmCode,
	abi *ABI,
	pCtx, pCallerSF, pCallerRT, pFn, pThis uint32,
	lBC, lSlot, lSavedSP, lNewSP, lPrevNT, lRet uint32,
	pushArgcArgv func(),
) {
	// Link rt->current_stack_frame = &sf.
	c.localGet(pCallerRT)
	c.localGet(lNewSP)
	c.mem(opI32Store, 2, abi.OffRTCurStackFrame)

	// Save & clear rt->aot_cur_new_target (skip store when already undefined).
	c.localGet(pCallerRT)
	c.mem(opI64Load, 3, abi.OffRTAOTNewTarget)
	c.localTee(lPrevNT)
	c.u64Const(JSUndefined)
	c.op(opI64Ne)
	c.ifOpen(tVoid)
	c.localGet(pCallerRT)
	c.u64Const(JSUndefined)
	c.mem(opI64Store, 3, abi.OffRTAOTNewTarget)
	c.end()

	// call_indirect (type 0 = JSAOTFunc, table 0 = __indirect_function_table).
	c.localGet(pCtx)
	c.localGet(pFn)
	c.localGet(pThis)
	pushArgcArgv()
	c.localGet(lBC)
	c.mem(opI32Load, 2, abi.OffFuncBCAOTIC)
	c.localGet(lSlot)
	c.callIndirect(0, 0)
	c.localSet(lRet)

	// On exception, build backtrace while sf is still linked in rt->current_stack_frame.
	c.localGet(lRet)
	c.u64Const(JSException)
	c.op(opI64Eq)
	c.ifOpen(tVoid)
	c.localGet(pCtx)
	c.callRT(rtOnCallException)
	c.end()

	// Restore rt->aot_cur_new_target, rt->current_stack_frame, __stack_pointer.
	c.localGet(lPrevNT)
	c.u64Const(JSUndefined)
	c.op(opI64Ne)
	c.ifOpen(tVoid)
	c.localGet(pCallerRT)
	c.localGet(lPrevNT)
	c.mem(opI64Store, 3, abi.OffRTAOTNewTarget)
	c.end()

	c.localGet(pCallerRT)
	c.localGet(pCallerSF)
	c.mem(opI32Store, 2, abi.OffRTCurStackFrame)

	c.localGet(lSavedSP)
	c.globalSet(0)

	c.localGet(lRet)
	c.op(opReturn)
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
	if arms, ok := fc.fastDirectCallTargets(); ok {
		fc.emitCallFastDirect(
			arms,
			funcSlot, thisSlot, hasThis,
			argc, argStackBase, argSlots,
			unwindDepth, catches,
		)

		return
	}

	info := fc.activeCallBorrow
	hid := directCallHelperID(argc)

	if argc <= 3 {
		fc.mod.useHelper(hid, func() wasmFunc { return fc.buildDirectCallFixedHelper(argc) })
	} else {
		fc.mod.useHelper(hid, fc.buildDirectCallVarHelper)
	}

	invokeCall := func() {
		fc.c.callHelper(hid)
	}

	if arms, ok := fc.batchDirectCalls[fc.curInstIdx]; ok && len(arms) == 1 && !arms[0].isCompanion {
		extraIdx := fc.getOrCreateBatchDirectCallHelper(arms[0], argc, hid)
		invokeCall = func() {
			fc.c.callExtraHelper(extraIdx)
		}
	}

	fc.emitUpdateCurPC()
	fc.emitCallDirectInvoke(invokeCall, funcSlot, thisSlot, hasThis, argc, argSlots, &info)

	// Check if direct call declined (JSUninitialized -> fallback to qjs_rt_call*).
	fc.c.u64Const(JSUninitialized)
	fc.c.op(opI64Eq)
	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)

	fc.emitCallDirectSlowFallback(funcSlot, thisSlot, hasThis, argc, argSlots, &info)

	fc.c.elseOp()

	fc.emitCallDirectFastCleanup(funcSlot, thisSlot, hasThis, argc, argStackBase, argSlots, &info)

	fc.popFrame()
	fc.c.end()

	fc.emitCheckException(fc.tmpRes, unwindDepth, catches)
}

func (fc *funcCompiler) emitPushThisBorrowed(thisSlot uint32, hasThis bool, info *borrowedCallInfo) {
	if !hasThis {
		fc.c.u64Const(JSUndefined)

		return
	}

	if !info.hasThis {
		fc.c.localGet(thisSlot)

		return
	}

	if !info.thisSrc.isThis || fc.fn.Strict {
		fc.c.localGet(info.thisSrc.localReg)

		return
	}

	// Sloppy `this` paired with OpGetField2: paramThisVal if already an
	// object, else the boxed receiver materialized into thisSlot by OpGetField2.
	fc.c.localGet(paramThisVal)
	fc.c.localGet(thisSlot)
	fc.c.localGet(paramThisVal)
	fc.c.u64Const(ObjectTagThreshold)
	fc.c.op(opI64GeU)
	fc.c.op(opSelect)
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
			fc.c.localGet(info.funcReg)
		} else {
			fc.c.localGet(funcSlot)
		}
	}

	if argc <= 3 {
		fc.c.localGet(paramCtx)
		fc.c.localGet(fc.fnStackFrame)
		fc.c.localGet(fc.fnRT)
		pushFunc()
		fc.emitPushThisBorrowed(thisSlot, hasThis, info)

		for i := range argc {
			if info.argValid[i] {
				fc.c.localGet(info.argSrc[i].localReg)
			} else {
				fc.c.localGet(argSlots[i])
			}
		}

		invokeCall()
		fc.c.localTee(fc.tmpRes)

		return
	}

	fc.emitAllocTempSP(argc)

	for i := range argc {
		fc.c.localGet(fc.tmpPtr)

		if i < maxBorrowedCallArgs && info.argValid[i] {
			fc.c.localGet(info.argSrc[i].localReg)
		} else {
			fc.c.localGet(argSlots[i])
		}

		fc.c.mem(opI64Store, 3, uint32(i)*8)
	}

	fc.c.localGet(paramCtx)
	fc.c.localGet(fc.fnStackFrame)
	fc.c.localGet(fc.fnRT)
	pushFunc()
	fc.emitPushThisBorrowed(thisSlot, hasThis, info)
	fc.c.i32Const(int32(argc))
	fc.c.localGet(fc.tmpPtr)
	invokeCall()
	fc.c.localSet(fc.tmpRes)
	fc.emitRestoreTempSP()
	fc.c.localGet(fc.tmpRes)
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
		fc.c.localGet(info.funcReg)
		fc.c.localSet(funcSlot)
		fc.emitDupIfRC(funcSlot)
	}

	if hasThis && info.hasThis {
		fc.emitMaterializeCallThis(thisSlot, info.thisSrc)
	}

	for i := range min(argc, maxBorrowedCallArgs) {
		if info.argValid[i] {
			fc.c.localGet(info.argSrc[i].localReg)
			fc.c.localSet(argSlots[i])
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
		fc.c.localGet(src.localReg)
		fc.c.localSet(thisSlot)
		fc.emitDupIfRC(thisSlot)

		return
	}

	// Sloppy `this`: if paramThisVal was an object, OpGetField2 left thisSlot
	// as JSUndefined so dup paramThisVal now; otherwise thisSlot already holds
	// the owned boxed receiver from OpGetField2.
	fc.c.localGet(paramThisVal)
	fc.c.u64Const(ObjectTagThreshold)
	fc.c.op(opI64GeU)
	fc.c.ifOpen(tVoid)
	fc.c.localGet(paramThisVal)
	fc.c.localSet(thisSlot)
	fc.emitDupIfRC(thisSlot)
	fc.c.end()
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
			fc.c.localGet(thisSlot)
		} else {
			fc.c.u64Const(JSUndefined)
		}
	}

	switch argc {
	case 0:
		fc.mod.useRT(rtCall0)
		fc.c.localGet(paramCtx)
		fc.c.localGet(funcSlot)
		pushThis()
		fc.c.callRT(rtCall0)
		fc.c.localSet(fc.tmpRes)
	case 1:
		fc.mod.useRT(rtCall1)
		fc.c.localGet(paramCtx)
		fc.c.localGet(funcSlot)
		pushThis()
		fc.c.localGet(argSlots[0])
		fc.c.callRT(rtCall1)
		fc.c.localSet(fc.tmpRes)
	case 2:
		fc.mod.useRT(rtCall2)
		fc.c.localGet(paramCtx)
		fc.c.localGet(funcSlot)
		pushThis()
		fc.c.localGet(argSlots[0])
		fc.c.localGet(argSlots[1])
		fc.c.callRT(rtCall2)
		fc.c.localSet(fc.tmpRes)
	case 3:
		fc.mod.useRT(rtCall3)
		fc.c.localGet(paramCtx)
		fc.c.localGet(funcSlot)
		pushThis()
		fc.c.localGet(argSlots[0])
		fc.c.localGet(argSlots[1])
		fc.c.localGet(argSlots[2])
		fc.c.callRT(rtCall3)
		fc.c.localSet(fc.tmpRes)
	default:
		fc.emitAllocTempSP(argc)

		for i := range argc {
			fc.c.localGet(fc.tmpPtr)
			fc.c.localGet(argSlots[i])
			fc.c.mem(opI64Store, 3, uint32(i)*8)
		}

		fc.mod.useRT(rtCall)
		fc.c.localGet(paramCtx)
		fc.c.localGet(funcSlot)
		pushThis()
		fc.c.i32Const(int32(argc))
		fc.c.localGet(fc.tmpPtr)
		fc.c.callRT(rtCall)
		fc.c.localSet(fc.tmpRes)
		fc.emitRestoreTempSP()
	}
}

func isDirectCallOp(op qjsbc.Op) bool {
	return op == qjsbc.OpCall || op == qjsbc.OpTailCall ||
		op == qjsbc.OpCallMethod || op == qjsbc.OpTailCallMethod
}

func emitDirectCallStoreArgs(
	c *wasmCode,
	abi *ABI,
	lNewSP, lPtr, sfAligned, pArgBase uint32,
	argc int,
) {
	c.localGet(lNewSP)
	c.i32Const(int32(sfAligned))
	c.op(opI32Add)
	c.localSet(lPtr)

	c.localGet(lNewSP)
	c.localGet(lPtr)
	c.mem(opI32Store, 2, abi.OffStackFrameArgBuf)

	c.localGet(lNewSP)
	c.i32Const(int32(argc))
	c.mem(opI32Store16, 1, abi.OffStackFrameArgCount)

	for i := range argc {
		c.localGet(lPtr)
		c.localGet(pArgBase + uint32(i))
		c.mem(opI64Store, 3, uint32(i)*8)
	}
}

// getOrCreateBatchDirectCallHelper returns the module-internal extra helper
// index for a guarded intra-batch direct Wasm `call` to dc.targetFuncIdx.
// Helpers are deduplicated across all callers in the batch.
func (fc *funcCompiler) getOrCreateBatchDirectCallHelper(
	dc resolvedBatchDirectCall,
	argc int,
	fallbackHID helperID,
) uint32 {
	argcKey := argc
	if argcKey > 3 {
		argcKey = -1
	}

	key := batchDirectCallKey{
		targetFuncIdx: dc.targetFuncIdx,
		expectedFunc:  dc.target.ExpectedFunc,
		calleeBC:      dc.target.CalleeBC,
		tier1Slot:     dc.tier1Slot,
		protoEpoch:    dc.target.ProtoEpoch,
		argcKey:       argcKey,
	}

	if idx, ok := fc.batchCtx.helperCache[key]; ok {
		return idx
	}

	var wf wasmFunc
	if argc <= 3 {
		wf = fc.buildBatchDirectCallFixedHelper(dc, argc, fallbackHID)
	} else {
		wf = fc.buildBatchDirectCallVarHelper(dc, fallbackHID)
	}

	wf.debug = "$batch_direct_call"
	idx := fc.mod.addExtraHelper(wf)
	fc.batchCtx.helperCache[key] = idx

	return idx
}

func (fc *funcCompiler) buildBatchDirectCallFixedHelper(
	dc resolvedBatchDirectCall,
	argc int,
	fallbackHID helperID,
) wasmFunc {
	abi := fc.abi

	fc.mod.needMemory = true
	fc.mod.needSP = true
	fc.mod.useRT(rtOnCallException)

	params := make([]ValType, 0, 5+argc)
	params = append(params, I32, I32, I32, I64, I64)

	for range argc {
		params = append(params, I64)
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
	lSlot := base + 1
	lSavedSP := base + 2
	lNewSP := base + 3
	lPrevNT := base + 4
	lRet := base + 5

	locals := []byte{tI32, tI32, tI32, tI32, tI64, tI64}
	c := &wasmCode{}

	sfAligned := (abi.SizeofStackFrame + 7) &^ 7
	frameBytes := max((sfAligned+uint32(argc)*8+15)&^15, 96)

	c.block(tVoid) // $fallback (label 0)

	emitBatchDirectCallGuards(c, abi, dc, pCtx, pCallerRT, pFn, lSlot, lSavedSP, lNewSP, frameBytes)
	emitBatchDirectCallSetupFrame(c, abi, dc, pCallerSF, pFn, lPtr, lNewSP)

	if argc > 0 {
		emitDirectCallStoreArgs(c, abi, lNewSP, lPtr, sfAligned, pArgBase, argc)
	}

	emitBatchDirectCallLinkAndInvoke(
		c, abi, dc, pCtx, pCallerSF, pCallerRT, pFn, pThis, lSavedSP, lNewSP, lPrevNT, lRet,
		func() {
			c.i32Const(int32(argc))

			if argc > 0 {
				c.localGet(lPtr)
			} else {
				c.i32Const(0)
			}
		})

	c.end() // $fallback

	// Guard miss (polymorphic target, stale epoch, callee still Tier 1 or
	// deopted, or stack limit): delegate to generic $callK AOT->AOT helper.
	c.localGet(pCtx)
	c.localGet(pCallerSF)
	c.localGet(pCallerRT)
	c.localGet(pFn)
	c.localGet(pThis)

	for i := range argc {
		c.localGet(pArgBase + uint32(i))
	}

	c.callHelper(fallbackHID)

	return wasmFunc{
		sig:    FuncSig{Params: params, Results: []ValType{I64}},
		locals: locals,
		body:   c,
	}
}

func (fc *funcCompiler) buildBatchDirectCallVarHelper(
	dc resolvedBatchDirectCall,
	fallbackHID helperID,
) wasmFunc {
	abi := fc.abi

	fc.mod.needMemory = true
	fc.mod.needSP = true
	fc.mod.useRT(rtOnCallException)

	const (
		pCtx      uint32 = 0
		pCallerSF uint32 = 1
		pCallerRT uint32 = 2
		pFn       uint32 = 3
		pThis     uint32 = 4
		pArgc     uint32 = 5
		pArgv     uint32 = 6

		lPtr     uint32 = 7
		lSlot    uint32 = 8
		lSavedSP uint32 = 9
		lNewSP   uint32 = 10
		lPrevNT  uint32 = 11
		lRet     uint32 = 12
	)

	locals := []byte{tI32, tI32, tI32, tI32, tI64, tI64}
	c := &wasmCode{}

	frameBytes := max((abi.SizeofStackFrame+15)&^15, 96)

	c.block(tVoid) // $fallback (label 0)

	emitBatchDirectCallGuards(c, abi, dc, pCtx, pCallerRT, pFn, lSlot, lSavedSP, lNewSP, frameBytes)
	emitBatchDirectCallSetupFrame(c, abi, dc, pCallerSF, pFn, lPtr, lNewSP)

	c.localGet(lNewSP)
	c.localGet(pArgv)
	c.mem(opI32Store, 2, abi.OffStackFrameArgBuf)

	c.localGet(lNewSP)
	c.localGet(pArgc)
	c.mem(opI32Store16, 1, abi.OffStackFrameArgCount)

	emitBatchDirectCallLinkAndInvoke(
		c, abi, dc, pCtx, pCallerSF, pCallerRT, pFn, pThis, lSavedSP, lNewSP, lPrevNT, lRet,
		func() {
			c.localGet(pArgc)
			c.localGet(pArgv)
		})

	c.end() // $fallback

	c.localGet(pCtx)
	c.localGet(pCallerSF)
	c.localGet(pCallerRT)
	c.localGet(pFn)
	c.localGet(pThis)
	c.localGet(pArgc)
	c.localGet(pArgv)
	c.callHelper(fallbackHID)

	return wasmFunc{
		sig:    FuncSig{Params: []ValType{I32, I32, I32, I64, I64, I32, I32}, Results: []ValType{I64}},
		locals: locals,
		body:   c,
	}
}

func emitBatchDirectCallGuards(
	c *wasmCode,
	abi *ABI,
	dc resolvedBatchDirectCall,
	pCtx, pCallerRT, pFn uint32,
	lSlot, lSavedSP, lNewSP uint32,
	frameBytes uint32,
) {
	// 1. fn == ExpectedFunc (1 i64 compare proves JS_TAG_OBJECT, class_id,
	//    CalleeBC, and var_ref_count == 0 when paired with proto_epoch).
	c.localGet(pFn)
	c.u64Const(dc.target.ExpectedFunc)
	c.op(opI64Ne)
	c.brIf(0)

	// 2. rt->proto_epoch == ProtoEpoch (CalleeBC has aot_inlined = 1 so freeing
	//    either fn or CalleeBC bumps proto_epoch before any memory reuse).
	c.localGet(pCallerRT)
	c.mem(opI32Load, 2, abi.OffRTProtoEpoch)
	c.i32Const(int32(dc.target.ProtoEpoch))
	c.op(opI32Ne)
	c.brIf(0)

	// 3. slot = CalleeBC->aot_slot; require slot != 0 && slot != Tier1Slot
	//    so we only bypass call_indirect once CalleeBC's Tier 1.5 slot is
	//    installed (and stop immediately if CalleeBC deopts or unbinds).
	c.i32Const(int32(dc.target.CalleeBC))
	c.mem(opI32Load, 2, abi.OffFuncBCAOTSlot)
	c.localTee(lSlot)
	c.op(opI32Eqz)
	c.localGet(lSlot)
	c.i32Const(int32(dc.tier1Slot))
	c.op(opI32Eq)
	c.op(opI32Or)
	c.brIf(0)

	// 4. CalleeBC->realm == ctx.
	c.i32Const(int32(dc.target.CalleeBC))
	c.mem(opI32Load, 2, abi.OffFuncBCRealm)
	c.localGet(pCtx)
	c.op(opI32Ne)
	c.brIf(0)

	// 5. Stack check: newSP = savedSP - frameBytes >= rt->stack_limit (no underflow).
	c.globalGet(0)
	c.localTee(lSavedSP)
	c.i32Const(int32(frameBytes))
	c.op(opI32Sub)
	c.localTee(lNewSP)
	c.localGet(pCallerRT)
	c.mem(opI32Load, 2, abi.OffRTStackLimit)
	c.op(opI32LtU)
	c.localGet(lNewSP)
	c.localGet(lSavedSP)
	c.op(opI32GeU)
	c.op(opI32Or)
	c.brIf(0)
}

func emitBatchDirectCallSetupFrame(
	c *wasmCode,
	abi *ABI,
	dc resolvedBatchDirectCall,
	pCallerSF, pFn uint32,
	lPtr, lNewSP uint32,
) {
	c.localGet(lNewSP)
	c.globalSet(0)

	var off uint32
	for ; off+8 <= abi.SizeofStackFrame; off += 8 {
		if off == abi.OffStackFrameCurFunc {
			continue
		}

		c.localGet(lNewSP)
		c.i64Const(0)
		c.mem(opI64Store, 3, off)
	}

	if off+4 <= abi.SizeofStackFrame {
		c.localGet(lNewSP)
		c.i32Const(0)
		c.mem(opI32Store, 2, off)
	}

	c.localGet(lNewSP)
	c.localGet(pCallerSF)
	c.mem(opI32Store, 2, abi.OffStackFramePrevFrame)

	c.localGet(lNewSP)
	c.localGet(pFn)
	c.mem(opI64Store, 3, abi.OffStackFrameCurFunc)

	c.i32Const(int32(dc.target.CalleeBC))
	c.mem(opI32Load, 2, abi.OffFuncBCByteCodeBuf)
	c.localTee(lPtr)
	c.ifOpen(tVoid)
	c.localGet(lNewSP)
	c.localGet(lPtr)
	c.i32Const(1)
	c.op(opI32Add)
	c.mem(opI32Store, 2, abi.OffStackFrameCurPC)
	c.end()

	if dc.strict {
		c.localGet(lNewSP)
		c.i32Const(int32(abi.MaskStackFrameIsStrict))
		c.mem(opI32Store8, 0, abi.OffStackFrameIsStrictByte)
	}
}

func emitBatchDirectCallLinkAndInvoke(
	c *wasmCode,
	abi *ABI,
	dc resolvedBatchDirectCall,
	pCtx, pCallerSF, pCallerRT, pFn, pThis uint32,
	lSavedSP, lNewSP, lPrevNT, lRet uint32,
	pushArgcArgv func(),
) {
	c.localGet(pCallerRT)
	c.localGet(lNewSP)
	c.mem(opI32Store, 2, abi.OffRTCurStackFrame)

	c.localGet(pCallerRT)
	c.mem(opI64Load, 3, abi.OffRTAOTNewTarget)
	c.localTee(lPrevNT)
	c.u64Const(JSUndefined)
	c.op(opI64Ne)
	c.ifOpen(tVoid)
	c.localGet(pCallerRT)
	c.u64Const(JSUndefined)
	c.mem(opI64Store, 3, abi.OffRTAOTNewTarget)
	c.end()

	// Direct intra-module Wasm `call` (skips call_indirect + table lookup + VMContext switch).
	c.localGet(pCtx)
	c.localGet(pFn)
	c.localGet(pThis)
	pushArgcArgv()
	c.i32Const(int32(dc.target.CalleeBC))
	c.mem(opI32Load, 2, abi.OffFuncBCAOTIC)
	c.callModuleFunc(dc.targetFuncIdx)
	c.localSet(lRet)

	c.localGet(lRet)
	c.u64Const(JSException)
	c.op(opI64Eq)
	c.ifOpen(tVoid)
	c.localGet(pCtx)
	c.callRT(rtOnCallException)
	c.end()

	c.localGet(lPrevNT)
	c.u64Const(JSUndefined)
	c.op(opI64Ne)
	c.ifOpen(tVoid)
	c.localGet(pCallerRT)
	c.localGet(lPrevNT)
	c.mem(opI64Store, 3, abi.OffRTAOTNewTarget)
	c.end()

	c.localGet(pCallerRT)
	c.localGet(pCallerSF)
	c.mem(opI32Store, 2, abi.OffRTCurStackFrame)

	c.localGet(lSavedSP)
	c.globalSet(0)

	c.localGet(lRet)
	c.op(opReturn)
}
