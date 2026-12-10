package regexpjit

// compilePureLiteral emits a dedicated zero-backtrack Wasm module for ASCII
// literal patterns (optionally anchored with ^, $, or \b).
func compilePureLiteral(prog *Program, a *Analysis, opts CompileOptions) []byte {
	plan := a.PureLiteral
	unanchored := a.Unanchored && !plan.LeadLineStart
	needsTimeout := unanchored && !plan.TrailLineEnd

	var mod wasmModule

	mod.memMod = "qjs"
	mod.memName = "memory"

	execParams := []byte{valI32, valI32, valI32, valI32, valI32, valI32, valI32, valI32}
	execType := mod.addType(execParams, []byte{valI32})

	var fnTimeout uint32

	if needsTimeout {
		timeoutType := mod.addType([]byte{valI32}, []byte{valI32})
		fnTimeout = mod.addFuncImport("qjs", "qjs_rt_lre_check_timeout", timeoutType)
	}

	subParams := []byte{valI32, valI32, valI32, valI32, valI32}
	subType := mod.addType(subParams, []byte{valI32})

	fn16 := mod.addFunc(subType, []localDecl{{count: 8, typ: valI32}},
		emitPureLiteralBody(plan, unanchored, true, prog.Flags.IsUnicode(), fnTimeout, opts.OffCtxInterruptCounter, 5))

	// Inline the 8-bit fast path directly in exec to avoid a sub-call on the
	// dominant Latin-1/ASCII case; dispatch cbuf_type != 0 to fn16.
	var w wasmBuf
	w.localGet(5) // cbuf_type
	w.ifStart(blockVoid)
	w.localGet(0) // ctx
	w.localGet(1) // capture
	w.localGet(2) // cbuf
	w.localGet(3) // cindex
	w.localGet(4) // clen
	w.call(fn16)
	w.op(wReturn)
	w.end()

	body8 := emitPureLiteralBody(
		plan, unanchored, false, prog.Flags.IsUnicode(), fnTimeout, opts.OffCtxInterruptCounter, 8,
	)
	w.b = append(w.b, body8...)

	fnExec := mod.addFunc(execType, []localDecl{{count: 8, typ: valI32}}, w.b)
	mod.addExport("exec", fnExec)

	return mod.encode()
}

// Local layout for emitPureLiteralBody:
// Params: 0=ctx, 1=capture, 2=cbuf, 3=cindex, 4=clen
// Locals starting at localBase:
// +0=pos, +1=limit, +2=cbufEnd, +3=ch, +4=tmp, +5=intCounter, +6=vecEnd, +7=chunkEnd.
func emitPureLiteralBody(
	plan *PureLiteralPlan,
	unanchored, isWide, isUnicode bool,
	fnTimeout, offCtxIntCounter, localBase uint32,
) []byte {
	const (
		lCtx     = 0
		lCapture = 1
		lCBuf    = 2
		lCIndex  = 3
		lCLen    = 4
	)

	lPos := localBase
	lLimit := localBase + 1
	lCBufEnd := localBase + 2
	lChar := localBase + 3
	lTmp := localBase + 4
	lIntCount := localBase + 5
	lVecEnd := localBase + 6
	lChunkEnd := localBase + 7

	step := int32(1)
	shift := int32(0)

	if isWide {
		step = 2
		shift = 1
	}

	litBytes := int32(len(plan.Chars)) * step

	var w wasmBuf

	emitPureLiteralPrologue(&w, lCBuf, lCIndex, lCLen, lPos, lCBufEnd, shift, litBytes, isWide, isUnicode)

	if plan.LeadLineStart {
		w.localGet(lPos)
		w.localGet(lCBuf)
		w.op(wI32Ne)
		w.ifStart(blockVoid)
		w.i32Const(0)
		w.op(wReturn)
		w.end()
	}

	if plan.TrailLineEnd && !unanchored {
		w.localGet(lPos)
		w.i32Const(litBytes)
		w.op(wI32Add)
		w.localGet(lCBufEnd)
		w.op(wI32Ne)
		w.ifStart(blockVoid)
		w.i32Const(0)
		w.op(wReturn)
		w.end()
	}

	if unanchored && plan.TrailLineEnd {
		w.localGet(lCBufEnd)
		w.i32Const(litBytes)
		w.op(wI32Sub)
		w.localSet(lPos)
		emitPureLiteralCheckAt(&w, plan, lCapture, lCBuf, lCBufEnd, lPos, lChar, lTmp, isWide, isUnicode, step, litBytes)
		w.i32Const(0)
		w.op(wReturn)

		return w.b
	}

	if !unanchored {
		emitPureLiteralCheckAt(&w, plan, lCapture, lCBuf, lCBufEnd, lPos, lChar, lTmp, isWide, isUnicode, step, litBytes)
		w.i32Const(0)
		w.op(wReturn)

		return w.b
	}

	emitPureLiteralScanLoop(
		&w, plan, lCtx, lCapture, lCBuf, lCBufEnd, lPos, lLimit, lChar, lTmp, lIntCount, lVecEnd, lChunkEnd,
		isWide, isUnicode, step, litBytes, fnTimeout, offCtxIntCounter,
	)
	w.i32Const(0)

	return w.b
}

func emitPureLiteralPrologue(
	w *wasmBuf,
	lCBuf, lCIndex, lCLen, lPos, lCBufEnd uint32,
	shift, litBytes int32,
	isWide, isUnicode bool,
) {
	w.localGet(lCBuf)
	w.localGet(lCLen)

	if shift > 0 {
		w.i32Const(shift)
		w.op(wI32Shl)
	}

	w.op(wI32Add)
	w.localSet(lCBufEnd)

	w.localGet(lCBuf)
	w.localGet(lCIndex)

	if shift > 0 {
		w.i32Const(shift)
		w.op(wI32Shl)
	}

	w.op(wI32Add)
	w.localSet(lPos)

	if isWide && isUnicode {
		emitUTF16StartAdjust(w, lCIndex, lCLen, lPos)
	}

	w.localGet(lCBufEnd)
	w.localGet(lPos)
	w.op(wI32Sub)
	w.i32Const(litBytes)
	w.op(wI32LtU)
	w.ifStart(blockVoid)
	w.i32Const(0)
	w.op(wReturn)
	w.end()
}

func emitPureLiteralScanLoop(
	w *wasmBuf,
	plan *PureLiteralPlan,
	lCtx, lCapture, lCBuf, lCBufEnd, lPos, lLimit, lChar, lTmp, lIntCount, lVecEnd, lChunkEnd uint32,
	isWide, isUnicode bool,
	step, litBytes int32,
	fnTimeout, offCtxIntCounter uint32,
) {
	w.localGet(lCBufEnd)
	w.i32Const(litBytes)
	w.op(wI32Sub)
	w.localSet(lLimit)

	w.i32Const(interruptCounterInit)
	w.localSet(lIntCount)

	pollChunk := func() {
		emitTimeoutCheckSlow(w, lCtx, lTmp, fnTimeout, offCtxIntCounter)
	}

	pollTimeout := func() {
		w.localGet(lIntCount)
		w.i32Const(1)
		w.op(wI32Sub)
		w.localTee(lIntCount)
		w.op(wI32Eqz)
		w.ifStart(blockVoid)
		w.i32Const(interruptCounterInit)
		w.localSet(lIntCount)
		emitTimeoutCheckSlow(w, lCtx, lTmp, fnTimeout, offCtxIntCounter)
		w.end()
	}

	// For 1-char or 2-char pure literals without word boundaries, a SIMD hit
	// already verified every character in the pattern — write captures and
	// return 1 immediately without reloading from memory.
	var onSIMDHit func()
	if len(plan.Chars) <= 2 && !plan.LeadWordBoundary && !plan.TrailWordBoundary {
		onSIMDHit = func() {
			w.localGet(lCapture)
			w.localGet(lPos)
			w.store32(0)
			w.localGet(lCapture)
			w.localGet(lPos)
			w.i32Const(litBytes)
			w.op(wI32Add)
			w.store32(4)
			w.i32Const(1)
			w.op(wReturn)
		}
	}

	first := plan.Chars[0]

	outerBlk := w.block(blockVoid)
	scanLoop := w.loop(blockVoid)

	// SIMD128 16-byte / 8-code-unit dual-offset fast skip straight to next candidate.
	emitSIMDAdvanceToLiteral(w, lPos, lLimit, lTmp, lVecEnd, lChunkEnd, plan.Chars, isWide, pollChunk, onSIMDHit)

	w.localGet(lPos)
	w.localGet(lLimit)
	w.op(wI32GtU)
	w.brIf(outerBlk)

	w.localGet(lPos)

	if isWide {
		w.load16U(0)
	} else {
		w.load8U(0)
	}

	w.localSet(lChar)
	emitLiteralCharCmp(w, lChar, first)
	w.ifStart(blockVoid)
	emitPureLiteralVerifyRest(w, plan, lCapture, lCBuf, lCBufEnd, lPos, lChar, lTmp, isWide, isUnicode, step, litBytes)
	w.end()

	w.localGet(lPos)
	w.i32Const(step)
	w.op(wI32Add)
	w.localTee(lPos)
	w.localGet(lLimit)
	w.op(wI32GtU)
	w.brIf(outerBlk)

	pollTimeout()
	w.br(scanLoop)

	w.end() // scanLoop
	w.end() // outerBlk
}

func emitUTF16StartAdjust(w *wasmBuf, lCIndex, lCLen, lPos uint32) {
	w.localGet(lCIndex)
	w.i32Const(0)
	w.op(wI32GtU)
	w.localGet(lCIndex)
	w.localGet(lCLen)
	w.op(wI32LtU)
	w.op(wI32And)
	w.ifStart(blockVoid)
	w.localGet(lPos)
	w.load16U(0)
	w.u32Const(0xfc00)
	w.op(wI32And)
	w.u32Const(0xdc00)
	w.op(wI32Eq)
	w.ifStart(blockVoid)
	w.localGet(lPos)
	w.i32Const(2)
	w.op(wI32Sub)
	w.load16U(0)
	w.u32Const(0xfc00)
	w.op(wI32And)
	w.u32Const(0xd800)
	w.op(wI32Eq)
	w.ifStart(blockVoid)
	w.localGet(lPos)
	w.i32Const(2)
	w.op(wI32Sub)
	w.localSet(lPos)
	w.end()
	w.end()
	w.end()
}

func emitPureLiteralCheckAt(
	w *wasmBuf,
	plan *PureLiteralPlan,
	lCapture, lCBuf, lCBufEnd, lPos, lChar, lTmp uint32,
	isWide, isUnicode bool,
	step, litBytes int32,
) {
	blk := w.block(blockVoid)

	// Check char 0 first.
	w.localGet(lPos)

	if isWide {
		w.load16U(0)
	} else {
		w.load8U(0)
	}

	w.localSet(lChar)
	emitLiteralCharCmp(w, lChar, plan.Chars[0])
	w.op(wI32Eqz)
	w.brIf(blk)

	emitPureLiteralVerifyRest(w, plan, lCapture, lCBuf, lCBufEnd, lPos, lChar, lTmp, isWide, isUnicode, step, litBytes)
	w.end()
}

func emitPureLiteralVerifyRest(
	w *wasmBuf,
	plan *PureLiteralPlan,
	lCapture, lCBuf, lCBufEnd, lPos, lChar, lTmp uint32,
	isWide, isUnicode bool,
	step, litBytes int32,
) {
	miss := w.block(blockVoid)

	for i := 1; i < len(plan.Chars); i++ {
		w.localGet(lPos)

		off := uint32(int32(i) * step)
		if isWide {
			w.load16U(off)
		} else {
			w.load8U(off)
		}

		w.localSet(lChar)
		emitLiteralCharCmp(w, lChar, plan.Chars[i])
		w.op(wI32Eqz)
		w.brIf(miss)
	}

	// Leading \b check (between char before pos and first literal char).
	if plan.LeadWordBoundary {
		emitWordBoundaryCheck(w, lPos, lCBuf, lCBufEnd, lChar, lTmp, isWide, isUnicode, plan.LeadWordBoundaryI, true, miss)
	}

	// Trailing \b check (between last literal char and char at pos + litBytes).
	if plan.TrailWordBoundary {
		w.localGet(lPos)
		w.i32Const(litBytes)
		w.op(wI32Add)
		w.localSet(lTmp)
		emitWordBoundaryCheckAt(w, lTmp, lCBuf, lCBufEnd, lChar, lTmp, isWide, isUnicode, plan.TrailWordBoundI, true, miss)
	}

	// Matched! Write capture[0] = pos, capture[1] = pos + litBytes, return 1.
	w.localGet(lCapture)
	w.localGet(lPos)
	w.store32(0)
	w.localGet(lCapture)
	w.localGet(lPos)
	w.i32Const(litBytes)
	w.op(wI32Add)
	w.store32(4)
	w.i32Const(1)
	w.op(wReturn)

	w.end()
}

// emitWordBoundaryCheck branches to failBlk if the word boundary condition
// (isBoundary ? \b : \B) fails at ptrLocal.
func emitWordBoundaryCheck(
	w *wasmBuf,
	ptrLocal, cbufLocal, cbufEndLocal, charLocal, tmpLocal uint32,
	isWide, isUnicode, icase, isBoundary bool,
	failBlk int,
) {
	// v1: word(prevChar) if ptr > cbuf else 0
	w.localGet(ptrLocal)
	w.localGet(cbufLocal)
	w.op(wI32Eq)
	w.ifStart(blockI32)
	w.i32Const(0)
	w.elseOp()
	emitPeekPrevChar(w, ptrLocal, cbufLocal, charLocal, tmpLocal, isWide, isUnicode)
	emitIsWord(w, charLocal, isWide, icase)
	w.end()

	// v2: word(curChar) if ptr < cbufEnd else 0
	w.localGet(ptrLocal)
	w.localGet(cbufEndLocal)
	w.op(wI32GeU)
	w.ifStart(blockI32)
	w.i32Const(0)
	w.elseOp()
	emitPeekChar(w, ptrLocal, cbufEndLocal, charLocal, tmpLocal, isWide, isUnicode)
	emitIsWord(w, charLocal, isWide, icase)
	w.end()

	// If isBoundary: fail when v1 == v2; if !isBoundary: fail when v1 != v2.
	if isBoundary {
		w.op(wI32Eq)
	} else {
		w.op(wI32Ne)
	}

	w.brIf(failBlk)
}

// emitWordBoundaryCheckAt is used when ptrLocal and tmpLocal alias (for trailing
// \b in pure literals where the end position is stored in tmpLocal and the last
// char is guaranteed ASCII < 128).
func emitWordBoundaryCheckAt(
	w *wasmBuf,
	endPtrLocal, _, cbufEndLocal, charLocal, _ uint32,
	isWide, _, icase, isBoundary bool,
	failBlk int,
) {
	// Previous char is the last char of the ASCII literal (never a surrogate pair).
	w.localGet(endPtrLocal)

	if isWide {
		w.i32Const(2)
		w.op(wI32Sub)
		w.load16U(0)
	} else {
		w.i32Const(1)
		w.op(wI32Sub)
		w.load8U(0)
	}

	w.localSet(charLocal)
	emitIsWord(w, charLocal, isWide, icase)

	// Next char at endPtrLocal (if < cbufEndLocal): note surrogate pairs (>0xFFFF)
	// are never word chars, so loading the first 16-bit code unit is exact!
	w.localGet(endPtrLocal)
	w.localGet(cbufEndLocal)
	w.op(wI32GeU)
	w.ifStart(blockI32)
	w.i32Const(0)
	w.elseOp()
	w.localGet(endPtrLocal)

	if isWide {
		w.load16U(0)
	} else {
		w.load8U(0)
	}

	w.localSet(charLocal)
	emitIsWord(w, charLocal, isWide, icase)
	w.end()

	if isBoundary {
		w.op(wI32Eq)
	} else {
		w.op(wI32Ne)
	}

	w.brIf(failBlk)
}
