package regexpjit

// Local variable indices for compiled exec/exec16 functions.
const (
	vmCtx       uint32 = 0
	vmCapture   uint32 = 1
	vmCBuf      uint32 = 2
	vmCIndex    uint32 = 3
	vmCLen      uint32 = 4
	vmCBufType  uint32 = 5
	vmBTStack   uint32 = 6
	vmBTCap     uint32 = 7
	vmCBufEnd   uint32 = 8
	vmPos       uint32 = 9
	vmCPtr      uint32 = 10
	vmSP        uint32 = 11
	vmBP        uint32 = 12
	vmState     uint32 = 13
	vmChar      uint32 = 14
	vmTmp1      uint32 = 15
	vmTmp2      uint32 = 16
	vmTmp3      uint32 = 17
	vmIntCount  uint32 = 18
	vmCapsDirty uint32 = 19
	vmReqFound  uint32 = 20
	vmVecEnd    uint32 = 21
	vmChunkEnd  uint32 = 22
	vmVec0      uint32 = 23
)

type vmGen struct {
	prog      *Program
	a         *Analysis
	plan      *statePlan
	imps      vmImports
	opts      CompileOptions
	isWide    bool
	isUnicode bool
	usedVec0  bool
	w         wasmBuf
}

func (g *vmGen) step() int32 {
	if g.isWide {
		return 2
	}

	return 1
}

func (g *vmGen) emitFunc() []byte {
	w := &g.w

	// cbufEnd = cbuf + (clen << shift)
	w.localGet(vmCBuf)
	w.localGet(vmCLen)

	if g.isWide {
		w.i32Const(1)
		w.op(wI32Shl)
	}

	w.op(wI32Add)
	w.localSet(vmCBufEnd)

	// pos = cbuf + (cindex << shift)
	w.localGet(vmCBuf)
	w.localGet(vmCIndex)

	if g.isWide {
		w.i32Const(1)
		w.op(wI32Shl)
	}

	w.op(wI32Add)
	w.localSet(vmPos)

	// UTF-16 mid-surrogate start adjustment.
	if g.isWide && g.isUnicode {
		emitUTF16StartAdjust(w, vmCIndex, vmCLen, vmPos)
	}

	// Start-anchored shortcut (^): cannot match if pos != cbuf.
	if g.a.StartAnchored {
		w.localGet(vmPos)
		w.localGet(vmCBuf)
		w.op(wI32Ne)
		w.ifStart(blockVoid)
		w.i32Const(0)
		w.op(wReturn)
		w.end()
	}

	singleAttempt := !g.a.Unanchored || g.a.StartAnchored || g.a.StartOnly

	// Fast entry first-char reject for single-attempt (sticky / start-anchored)
	// patterns before touching captures, timeout counter, or backtrack state.
	if singleAttempt && g.a.FirstAtStart.Usable && !g.a.FirstAtStart.CanMatchEmptyMid {
		g.emitFirstAtStartGuard()
	}

	// Zero capture[0 .. 2*captureCount - 1].
	g.emitZeroCaptures(0)

	if g.a.NeedsTimeout {
		w.i32Const(interruptCounterInit)
		w.localSet(vmIntCount)
	}

	switch {
	case g.a.EndQuant != nil:
		g.emitEndQuant()
	case !singleAttempt:
		g.emitUnanchoredLoop()
	default:
		g.emitSingleAttempt()
	}

	w.i32Const(0)

	return w.b
}

func (g *vmGen) emitZeroCaptures(fromPair int) {
	w := &g.w
	for i := fromPair; i < g.prog.CaptureCount; i++ {
		w.localGet(vmCapture)
		w.i64Const(0)
		w.store64(uint32(i * 8))
	}
}

func (g *vmGen) emitPollTimeout() {
	if !g.a.NeedsTimeout {
		return
	}

	w := &g.w
	w.localGet(vmIntCount)
	w.i32Const(1)
	w.op(wI32Sub)
	w.localTee(vmIntCount)
	w.op(wI32Eqz)
	w.ifStart(blockVoid)
	w.i32Const(interruptCounterInit)
	w.localSet(vmIntCount)
	emitTimeoutCheckSlow(w, vmCtx, vmTmp3, g.imps.fnTimeout, g.opts.OffCtxInterruptCounter)
	w.end()
}

func (g *vmGen) pollChunkFn() func() {
	if !g.a.NeedsTimeout {
		return nil
	}

	return func() {
		emitTimeoutCheckSlow(&g.w, vmCtx, vmTmp3, g.imps.fnTimeout, g.opts.OffCtxInterruptCounter)
	}
}

func (g *vmGen) emitFirstAtStartGuard() {
	w := &g.w
	f := &g.a.FirstAtStart

	w.localGet(vmPos)
	w.localGet(vmCBufEnd)
	w.op(wI32GeU)
	w.ifStart(blockVoid)

	if !f.CanMatchOnlyAtEnd {
		w.i32Const(0)
		w.op(wReturn)
	}

	w.elseOp()
	w.localGet(vmPos)

	if g.isWide {
		w.load16U(0)
	} else {
		w.load8U(0)
	}

	w.localSet(vmChar)
	emitCharFilterMatch(w, vmChar, f, g.isWide)
	w.op(wI32Eqz)
	w.ifStart(blockVoid)
	w.i32Const(0)
	w.op(wReturn)
	w.end()
	w.end()
}

func (g *vmGen) canOmitDispatchLoop() bool {
	if len(g.plan.stateInsts) != 1 || g.a.HasBacktrack {
		return false
	}

	for i := g.a.BodyStart; i < len(g.prog.Insts); i++ {
		if fq, ok := g.a.FusedQuants[i]; ok {
			i += fq.Span - 1

			continue
		}

		switch g.prog.Insts[i].Op {
		case OpGoto, OpLoop, OpLoopSplitGotoFirst, OpLoopSplitNextFirst,
			OpLoopCheckAdvSplitGotoFirst, OpLoopCheckAdvSplitNextFirst,
			OpLookaheadMatch:
			return false
		}
	}

	return true
}

func (g *vmGen) hasBacktrackingQuant() bool {
	for _, fq := range g.a.FusedQuants {
		if !fq.NoBacktrack {
			return true
		}
	}

	return false
}

func (g *vmGen) emitSingleAttempt() {
	w := &g.w
	w.localGet(vmPos)
	w.localSet(vmCPtr)

	if g.canOmitDispatchLoop() {
		attemptDone := w.block(blockVoid)
		g.emitStateBody(0, -1, attemptDone)
		w.end()

		return
	}

	if g.a.HasBacktrack {
		w.i32Const(0)
		w.localSet(vmSP)
		w.i32Const(0)
		w.localSet(vmBP)
	}

	w.i32Const(0)
	w.localSet(vmState)

	attemptDone := w.block(blockVoid)
	g.emitDispatchLoop(attemptDone)
	w.end()
}

func (g *vmGen) emitEndQuant() {
	w := &g.w
	eq := g.a.EndQuant

	if eq.HasLeadArm {
		w.localGet(vmPos)
		w.localGet(vmCBuf)
		w.op(wI32Eq)
		w.ifStart(blockVoid)
		g.emitSingleAttempt()
		w.end()
	}

	// Backward scan from vmCBufEnd clamped below at vmPos: find the leftmost
	// k >= vmPos such that every character in [k, vmCBufEnd) matches eq.Matcher.
	w.localGet(vmCBufEnd)
	w.localSet(vmCPtr)

	scanDone := w.block(blockVoid)
	scanLoop := w.loop(blockVoid)

	w.localGet(vmCPtr)
	w.localGet(vmPos)
	w.op(wI32LeU)
	w.brIf(scanDone)

	emitPeekPrevChar(w, vmCPtr, vmPos, vmChar, vmTmp1, g.isWide, g.isUnicode)
	g.emitAtomicCharPred(eq.Matcher)
	w.op(wI32Eqz)
	w.brIf(scanDone)

	emitPrevChar(w, vmCPtr, vmPos, g.isWide, g.isUnicode)
	g.emitPollTimeout()
	w.br(scanLoop)

	w.end() // scanLoop
	w.end() // scanDone

	if eq.MinOne {
		w.localGet(vmCPtr)
		w.localGet(vmCBufEnd)
		w.op(wI32GeU)
		w.ifStart(blockVoid)
		w.i32Const(0)
		w.op(wReturn)
		w.end()
	}

	w.localGet(vmCapture)
	w.localGet(vmCPtr)
	w.store32(0)
	w.localGet(vmCapture)
	w.localGet(vmCBufEnd)
	w.store32(4)
	w.i32Const(1)
	w.op(wReturn)
}

func (g *vmGen) emitUnanchoredLoop() {
	w := &g.w
	omitDispatch := g.canOmitDispatchLoop()

	outerDone := w.block(blockVoid)
	outerLoop := w.loop(blockVoid)

	// Optional outer fast-scan skip before attempting NFA match.
	switch {
	case !g.isWide && g.a.Teddy != nil:
		g.emitTeddySkip()
	case g.a.RequiredLiteral != nil:
		g.emitReqLiteralSkip()
	case g.a.FirstAfterStart.Usable:
		g.emitFirstFilterSkip()
	}

	// Required interior multi-literal existence check (8-bit): if none of the
	// required alternation arms appear anywhere in [vmPos+minOff .. cbufEnd),
	// return 0 immediately without entering backtracking quantifiers.
	if !g.isWide && g.a.RequiredTeddy != nil {
		g.emitReqTeddyCheck()
	}

	// Attempt match starting at vmPos.
	w.localGet(vmPos)
	w.localSet(vmCPtr)

	if omitDispatch {
		attemptDone := w.block(blockVoid)
		g.emitStateBody(0, -1, attemptDone)
		w.end()
	} else {
		if g.a.HasBacktrack {
			w.i32Const(0)
			w.localSet(vmSP)
			w.i32Const(0)
			w.localSet(vmBP)
		}

		w.i32Const(0)
		w.localSet(vmState)

		attemptDone := w.block(blockVoid)
		g.emitDispatchLoop(attemptDone)
		w.end()
	}

	// Attempt failed: if vmPos >= vmCBufEnd, no more positions exist.
	w.localGet(vmPos)
	w.localGet(vmCBufEnd)
	w.op(wI32GeU)
	w.brIf(outerDone)

	// Clear sub-captures only if the failed attempt wrote any while bp == 0.
	if g.prog.CaptureCount > 1 {
		w.localGet(vmCapsDirty)
		w.ifStart(blockVoid)
		g.emitZeroCaptures(1)
		w.i32Const(0)
		w.localSet(vmCapsDirty)
		w.end()
	}

	// Advance vmPos by one character and retry.
	emitStepForward(w, vmPos, vmCBufEnd, g.isWide, g.isUnicode)
	g.emitPollTimeout()
	w.br(outerLoop)

	w.end() // outerLoop
	w.end() // outerDone
}

func (g *vmGen) emitTeddySkip() {
	w := &g.w
	teddy := g.a.Teddy

	if !teddy.ValidAtStart {
		w.localGet(vmPos)
		w.localGet(vmCBuf)
		w.op(wI32GtU)
		w.ifStart(blockVoid)
	}

	// No Teddy arm can match if fewer than teddy.MinLen bytes remain.
	w.localGet(vmCBufEnd)
	w.localGet(vmPos)
	w.op(wI32Sub)
	w.i32Const(int32(teddy.MinLen))
	w.op(wI32LtU)
	w.ifStart(blockVoid)
	w.i32Const(0)
	w.op(wReturn)
	w.end()

	// vmTmp2 = limit = vmCBufEnd - teddy.MinLen (inclusive upper bound on vmPos).
	w.localGet(vmCBufEnd)
	w.i32Const(int32(teddy.MinLen))
	w.op(wI32Sub)
	w.localSet(vmTmp2)

	emitSIMDAdvanceToTeddy8(w, vmPos, vmTmp2, vmTmp1, vmVecEnd, vmChunkEnd, vmVec0, teddy, g.pollChunkFn())
	g.usedVec0 = true

	// Scalar tail over remaining bytes <= limit.
	skipDone := w.block(blockVoid)
	skipLoop := w.loop(blockVoid)

	w.localGet(vmPos)
	w.localGet(vmTmp2)
	w.op(wI32GtU)
	w.ifStart(blockVoid)
	w.i32Const(0)
	w.op(wReturn)
	w.end()

	if g.a.FirstAfterStart.Usable {
		w.localGet(vmPos)
		w.load8U(0)
		w.localSet(vmChar)
		emitCharFilterMatch(w, vmChar, &g.a.FirstAfterStart, false)
		w.brIf(skipDone)

		w.localGet(vmPos)
		w.i32Const(1)
		w.op(wI32Add)
		w.localSet(vmPos)
		g.emitPollTimeout()
		w.br(skipLoop)
	} else {
		w.br(skipDone)
	}

	w.end() // skipLoop
	w.end() // skipDone

	if !teddy.ValidAtStart {
		w.end() // if vmPos > vmCBuf
	}
}

func (g *vmGen) emitReqTeddyCheck() {
	w := &g.w
	rt := g.a.RequiredTeddy
	teddy := rt.Plan
	minBytes := int32(rt.MinOff)

	// Re-verify existence only if not yet found or vmPos + minBytes moved past vmReqFound.
	w.localGet(vmReqFound)
	w.op(wI32Eqz)
	w.localGet(vmPos)

	if minBytes > 0 {
		w.i32Const(minBytes)
		w.op(wI32Add)
	}

	w.localGet(vmReqFound)
	w.op(wI32GtU)
	w.op(wI32Or)
	w.ifStart(blockVoid)

	// startPtr (vmTmp1) = vmPos + minBytes
	w.localGet(vmPos)

	if minBytes > 0 {
		w.i32Const(minBytes)
		w.op(wI32Add)
	}

	w.localSet(vmTmp1)

	w.localGet(vmTmp1)
	w.localGet(vmCBufEnd)
	w.op(wI32GeU)
	w.ifStart(blockVoid)
	w.i32Const(0)
	w.op(wReturn)
	w.end()

	w.localGet(vmCBufEnd)
	w.localGet(vmTmp1)
	w.op(wI32Sub)
	w.i32Const(int32(teddy.MinLen))
	w.op(wI32LtU)
	w.ifStart(blockVoid)
	w.i32Const(0)
	w.op(wReturn)
	w.end()

	// vmTmp2 = limit = vmCBufEnd - teddy.MinLen
	w.localGet(vmCBufEnd)
	w.i32Const(int32(teddy.MinLen))
	w.op(wI32Sub)
	w.localSet(vmTmp2)

	emitSIMDAdvanceToTeddy8(w, vmTmp1, vmTmp2, vmTmp3, vmVecEnd, vmChunkEnd, vmVec0, teddy, g.pollChunkFn())
	g.usedVec0 = true

	// Scalar tail check on remaining bytes <= limit using FirstByte filter.
	tailDone := w.block(blockVoid)
	tailLoop := w.loop(blockVoid)

	w.localGet(vmTmp1)
	w.localGet(vmTmp2)
	w.op(wI32GtU)
	w.ifStart(blockVoid)
	w.i32Const(0)
	w.op(wReturn)
	w.end()

	if teddy.FirstByte.Usable {
		w.localGet(vmTmp1)
		w.load8U(0)
		w.localSet(vmChar)
		emitCharFilterMatch(w, vmChar, &teddy.FirstByte, false)
		w.brIf(tailDone)

		w.localGet(vmTmp1)
		w.i32Const(1)
		w.op(wI32Add)
		w.localSet(vmTmp1)
		g.emitPollTimeout()
		w.br(tailLoop)
	} else {
		w.br(tailDone)
	}

	w.end() // tailLoop
	w.end() // tailDone

	w.localGet(vmTmp1)
	w.localSet(vmReqFound)
	w.end() // if rescan needed
}

func (g *vmGen) emitFirstFilterSkip() {
	w := &g.w
	f := &g.a.FirstAfterStart

	// Only apply FirstAfterStart when vmPos > vmCBuf (at vmPos == vmCBuf,
	// a leading `^` branch could still match).
	w.localGet(vmPos)
	w.localGet(vmCBuf)
	w.op(wI32GtU)
	w.ifStart(blockVoid)

	// SIMD128 fast-skip across 16 bytes for any 8-bit FirstAfterStart filter
	// (single byte, ASCII fold pair, small set, ranges, \s, \w, or swizzle) and
	// 16-bit single/fold/small-set filters.
	if emitSIMDAdvanceToFilter(w, vmPos, vmCBufEnd, vmTmp1, vmVecEnd, vmChunkEnd, vmVec0, f, g.isWide, g.pollChunkFn()) {
		g.usedVec0 = true
	}

	skipDone := w.block(blockVoid)
	skipLoop := w.loop(blockVoid)

	w.localGet(vmPos)
	w.localGet(vmCBufEnd)
	w.op(wI32GeU)
	w.ifStart(blockVoid)

	if !f.CanMatchOnlyAtEnd {
		w.i32Const(0)
		w.op(wReturn)
	}

	w.br(skipDone)
	w.end()

	// Load code unit at vmPos and test against FirstAfterStart.
	w.localGet(vmPos)

	if g.isWide {
		w.load16U(0)
	} else {
		w.load8U(0)
	}

	w.localSet(vmChar)
	emitCharFilterMatch(w, vmChar, f, g.isWide)
	w.brIf(skipDone)

	emitStepForward(w, vmPos, vmCBufEnd, g.isWide, g.isUnicode)
	g.emitPollTimeout()
	w.br(skipLoop)

	w.end() // skipLoop
	w.end() // skipDone
	w.end() // if vmPos > vmCBuf
}

func (g *vmGen) emitReqLiteralSkip() {
	w := &g.w
	rl := g.a.RequiredLiteral
	step := g.step()
	minBytes := int32(rl.MinOff) * step
	maxBytes := int32(rl.MaxOff) * step

	if g.isWide && g.isUnicode {
		maxBytes = int32(rl.MaxOff) * 4
	}

	litBytes := int32(len(rl.Chars)) * step

	// Re-scan if vmReqFound == 0 or vmPos + minBytes > vmReqFound.
	w.localGet(vmReqFound)
	w.op(wI32Eqz)
	w.localGet(vmPos)

	if minBytes > 0 {
		w.i32Const(minBytes)
		w.op(wI32Add)
	}

	w.localGet(vmReqFound)
	w.op(wI32GtU)
	w.op(wI32Or)
	w.ifStart(blockVoid)
	g.emitReqLiteralRescan(rl, step, minBytes, litBytes)
	w.end()

	// Advance vmPos to vmReqFound - maxBytes if that moves vmPos forward.
	w.localGet(vmReqFound)
	w.localGet(vmPos)

	if maxBytes > 0 {
		w.i32Const(maxBytes)
		w.op(wI32Add)
	}

	w.op(wI32GtU)
	w.ifStart(blockVoid)
	w.localGet(vmReqFound)

	if maxBytes > 0 {
		w.i32Const(maxBytes)
		w.op(wI32Sub)
	}

	w.localSet(vmPos)

	if g.isWide && g.isUnicode {
		g.emitUTF16MidSurrogateBackstep(vmPos)
	}

	w.end()
}

func (g *vmGen) emitReqLiteralRescan(rl *ReqLiteral, step, minBytes, litBytes int32) {
	w := &g.w

	w.localGet(vmPos)

	if minBytes > 0 {
		w.i32Const(minBytes)
		w.op(wI32Add)
	}

	w.localSet(vmTmp1)

	w.localGet(vmReqFound)
	w.ifStart(blockVoid)
	w.localGet(vmReqFound)
	w.i32Const(step)
	w.op(wI32Add)
	w.localTee(vmTmp2)
	w.localGet(vmTmp1)
	w.op(wI32GtU)
	w.ifStart(blockVoid)
	w.localGet(vmTmp2)
	w.localSet(vmTmp1)
	w.end()
	w.end()

	w.localGet(vmTmp1)
	w.localGet(vmCBufEnd)
	w.op(wI32GeU)
	w.ifStart(blockVoid)
	w.i32Const(0)
	w.op(wReturn)
	w.end()

	w.localGet(vmCBufEnd)
	w.localGet(vmTmp1)
	w.op(wI32Sub)
	w.i32Const(litBytes)
	w.op(wI32LtU)
	w.ifStart(blockVoid)
	w.i32Const(0)
	w.op(wReturn)
	w.end()

	w.localGet(vmCBufEnd)
	w.i32Const(litBytes)
	w.op(wI32Sub)
	w.localSet(vmTmp2)

	first := rl.Chars[0]

	foundBlk := w.block(blockVoid)
	scanLoop := w.loop(blockVoid)

	emitSIMDAdvanceToLiteral(w, vmTmp1, vmTmp2, vmTmp3, vmVecEnd, vmChunkEnd, rl.Chars, g.isWide, g.pollChunkFn(), nil)

	w.localGet(vmTmp1)
	w.localGet(vmTmp2)
	w.op(wI32GtU)
	w.ifStart(blockVoid)
	w.i32Const(0)
	w.op(wReturn)
	w.end()

	w.localGet(vmTmp1)

	if g.isWide {
		w.load16U(0)
	} else {
		w.load8U(0)
	}

	w.localSet(vmChar)
	emitLiteralCharCmp(w, vmChar, first)
	w.ifStart(blockVoid)
	missRest := w.block(blockVoid)

	for i := 1; i < len(rl.Chars); i++ {
		w.localGet(vmTmp1)

		off := uint32(int32(i) * step)
		if g.isWide {
			w.load16U(off)
		} else {
			w.load8U(off)
		}

		w.localSet(vmChar)
		emitLiteralCharCmp(w, vmChar, rl.Chars[i])
		w.op(wI32Eqz)
		w.brIf(missRest)
	}

	w.localGet(vmTmp1)
	w.localSet(vmReqFound)
	w.br(foundBlk)
	w.end() // missRest
	w.end()

	w.localGet(vmTmp1)
	w.i32Const(step)
	w.op(wI32Add)
	w.localTee(vmTmp1)
	w.localGet(vmTmp2)
	w.op(wI32GtU)
	w.ifStart(blockVoid)
	w.i32Const(0)
	w.op(wReturn)
	w.end()

	g.emitPollTimeout()
	w.br(scanLoop)

	w.end() // scanLoop
	w.end() // foundBlk
}

func (g *vmGen) emitUTF16MidSurrogateBackstep(ptrLocal uint32) {
	w := &g.w
	w.localGet(ptrLocal)
	w.localGet(vmCBuf)
	w.op(wI32GtU)
	w.ifStart(blockVoid)
	w.localGet(ptrLocal)
	w.load16U(0)
	w.u32Const(0xfc00)
	w.op(wI32And)
	w.u32Const(0xdc00)
	w.op(wI32Eq)
	w.ifStart(blockVoid)
	w.localGet(ptrLocal)
	w.i32Const(2)
	w.op(wI32Sub)
	w.load16U(0)
	w.u32Const(0xfc00)
	w.op(wI32And)
	w.u32Const(0xd800)
	w.op(wI32Eq)
	w.ifStart(blockVoid)
	w.localGet(ptrLocal)
	w.i32Const(2)
	w.op(wI32Sub)
	w.localSet(ptrLocal)
	w.end()
	w.end()
	w.end()
}

func (g *vmGen) emitDispatchLoop(attemptDone int) {
	w := &g.w
	numStates := len(g.plan.stateInsts)

	dispatchLoop := w.loop(blockVoid)
	noMatchBlk := w.block(blockVoid)

	// Open nested blocks: state numStates-1 down to state 0.
	stateBlocks := make([]int, numStates)
	for s := numStates - 1; s >= 0; s-- {
		stateBlocks[s] = w.block(blockVoid)
	}

	// Dispatch br_table on vmState.
	w.localGet(vmState)

	targets := make([]uint32, numStates)
	for s := range numStates {
		targets[s] = uint32(s)
	}

	w.brTable(targets, uint32(numStates))

	// Close each state block and emit its basic block instructions.
	for s := range numStates {
		w.end() // closes stateBlocks[s]
		g.emitStateBody(s, dispatchLoop, noMatchBlk)
	}

	w.end() // closes noMatchBlk

	// Backtrack handler: pops frames until a resumable state is found or bp == 0.
	g.emitBacktrackHandler(dispatchLoop, attemptDone)

	w.end() // closes dispatchLoop
}

func (g *vmGen) emitBacktrackHandler(dispatchLoop, attemptDone int) {
	w := &g.w

	if !g.a.HasBacktrack {
		w.br(attemptDone)

		return
	}

	btLoop := w.loop(blockVoid)

	// If bp == 0, this attempt failed completely.
	w.localGet(vmBP)
	w.op(wI32Eqz)
	w.brIf(attemptDone)

	// Undo capture/register writes above vmBP.
	g.emitUndoToBP()

	// Read tagged bp word at bt_stack[bp - 1]: low 3 bits = type, upper = prev_bp.
	g.emitBTLoad(vmBP, -1)
	w.localTee(vmTmp1)
	w.i32Const(7)
	w.op(wI32And)
	w.localSet(vmTmp2) // type
	w.localGet(vmTmp1)
	w.i32Const(3)
	w.op(wI32ShrU)
	w.localSet(vmTmp3) // prev_bp

	// Handle fused quantifier frame (4 words: resume_state, cur_cptr, min_cptr, tag).
	if g.hasBacktrackingQuant() {
		w.localGet(vmTmp2)
		w.i32Const(btQuant)
		w.op(wI32Eq)
		w.ifStart(blockVoid)

		g.emitBTLoad(vmBP, -3) // cur_cptr
		w.localTee(vmTmp1)
		g.emitBTLoad(vmBP, -2) // min_cptr
		w.op(wI32Ne)
		w.ifStart(blockVoid)
		// Step cur_cptr back by 1 char, update frame, resume at resume_state.
		emitPrevChar(w, vmTmp1, vmCBuf, g.isWide, g.isUnicode)
		g.emitBTStore(vmBP, -3, func() { w.localGet(vmTmp1) })
		w.localGet(vmTmp1)
		w.localSet(vmCPtr)
		g.emitBTLoad(vmBP, -4) // resume_state
		w.localSet(vmState)
		g.emitPollTimeout()
		w.br(dispatchLoop)
		w.end()

		// Exhausted quantifier: pop 4-word frame and keep backtracking.
		w.localGet(vmBP)
		w.i32Const(4)
		w.op(wI32Sub)
		w.localSet(vmSP)
		w.localGet(vmTmp3)
		w.localSet(vmBP)
		w.br(btLoop)
		w.end()
	}

	// Standard 3-word frame: [resume_state, saved_cptr, tag].
	g.emitBTLoad(vmBP, -3)
	w.localSet(vmState)
	g.emitBTLoad(vmBP, -2)
	w.localSet(vmCPtr)
	w.localGet(vmBP)
	w.i32Const(3)
	w.op(wI32Sub)
	w.localSet(vmSP)
	w.localGet(vmTmp3)
	w.localSet(vmBP)

	if g.a.HasLookahead {
		// Positive lookahead failure keeps backtracking; split and negative
		// lookahead failure resume execution.
		w.localGet(vmTmp2)
		w.i32Const(btLookahead)
		w.op(wI32Eq)
		w.brIf(btLoop)
	}

	g.emitPollTimeout()
	w.br(dispatchLoop)

	w.end() // btLoop
}

func (g *vmGen) emitUndoToBP() {
	w := &g.w

	undoDone := w.block(blockVoid)
	undoLoop := w.loop(blockVoid)
	w.localGet(vmSP)
	w.localGet(vmBP)
	w.op(wI32LeU)
	w.brIf(undoDone)

	w.localGet(vmSP)
	w.i32Const(2)
	w.op(wI32Sub)
	w.localSet(vmSP)

	// capture[bt_stack[sp]] = bt_stack[sp + 1]
	w.localGet(vmCapture)
	g.emitBTLoad(vmSP, 0)
	w.i32Const(2)
	w.op(wI32Shl)
	w.op(wI32Add)
	g.emitBTLoad(vmSP, 1)
	w.store32(0)

	w.br(undoLoop)
	w.end()
	w.end()
}

func (g *vmGen) emitJumpToState(stateID, targetState, dispatchLoop int) {
	if targetState == stateID+1 && stateID+1 < len(g.plan.stateInsts) {
		return
	}

	w := &g.w
	w.i32Const(int32(targetState))
	w.localSet(vmState)
	w.br(dispatchLoop)
}

func (g *vmGen) emitStateBody(stateID, dispatchLoop, noMatchBlk int) {
	w := &g.w
	insts := g.prog.Insts
	idx := g.plan.stateInsts[stateID]

	for idx < len(insts) {
		if idx != g.plan.stateInsts[stateID] && g.plan.instState[idx] >= 0 {
			g.emitJumpToState(stateID, g.plan.instState[idx], dispatchLoop)

			return
		}

		if fq, ok := g.a.FusedQuants[idx]; ok {
			if g.emitFusedQuant(fq, stateID, dispatchLoop, noMatchBlk) {
				return
			}

			idx = fq.ExitIdx

			continue
		}

		inst := insts[idx]

		done := g.emitInst(stateID, idx, inst, dispatchLoop, noMatchBlk)
		if done {
			return
		}

		idx++
	}

	w.br(noMatchBlk)
}

func (g *vmGen) emitFusedQuant(fq FusedQuant, stateID, dispatchLoop, noMatchBlk int) bool {
	w := &g.w

	// Greedy `+`: must match at least one character before entering loop.
	if fq.MinOne {
		w.localGet(vmCPtr)
		w.localGet(vmCBufEnd)
		w.op(wI32GeU)
		w.brIf(noMatchBlk)
		emitGetChar(w, vmCPtr, vmCBufEnd, vmChar, vmTmp1, g.isWide, g.isUnicode)
		g.emitAtomicCharPred(fq.Matcher)
		w.op(wI32Eqz)
		w.brIf(noMatchBlk)
	}

	// Save minimum cptr in vmTmp1 (for backtracking if !NoBacktrack).
	if !fq.NoBacktrack {
		w.localGet(vmCPtr)
		w.localSet(vmTmp1)
	}

	// Greedy loop: match fq.Matcher as many times as possible in registers.
	qDone := w.block(blockVoid)

	// 8-bit SIMD128 16-byte fast scan before scalar tail loop.
	if !g.isWide {
		if b0, b1, b2, b3, ok := atomicByteSet8(fq.Matcher); ok {
			usedVec := emitSIMDFusedQuant8(
				w, vmCPtr, vmCBufEnd, vmTmp2, vmVecEnd, vmChunkEnd, vmVec0,
				^b0, ^b1, ^b2, ^b3, qDone, g.pollChunkFn(),
			)
			if usedVec {
				g.usedVec0 = true
			}
		}
	}

	qLoop := w.loop(blockVoid)

	w.localGet(vmCPtr)
	w.localGet(vmCBufEnd)
	w.op(wI32GeU)
	w.brIf(qDone)

	if !g.isWide {
		w.localGet(vmCPtr)
		w.load8U(0)
		w.localSet(vmChar)
		g.emitAtomicCharPred(fq.Matcher)
		w.op(wI32Eqz)
		w.brIf(qDone)
		w.localGet(vmCPtr)
		w.i32Const(1)
		w.op(wI32Add)
		w.localSet(vmCPtr)
		w.br(qLoop)
	} else {
		w.localGet(vmCPtr)
		w.localSet(vmTmp2)
		emitGetChar(w, vmCPtr, vmCBufEnd, vmChar, vmTmp3, g.isWide, g.isUnicode)
		g.emitAtomicCharPred(fq.Matcher)
		w.ifStart(blockVoid)
		w.br(qLoop)
		w.end()
		w.localGet(vmTmp2)
		w.localSet(vmCPtr)
		w.br(qDone)
	}

	w.end() // qLoop
	w.end() // qDone

	if fq.NoBacktrack {
		return false
	}

	exitState := g.plan.instState[fq.ExitIdx]

	// Push a single compact BT_QUANT frame if we matched >= 1 extra char.
	w.localGet(vmCPtr)
	w.localGet(vmTmp1)
	w.op(wI32GtU)
	w.ifStart(blockVoid)
	g.emitCheckStack(4)
	g.emitBTStore(vmSP, 0, func() { w.i32Const(int32(exitState)) })
	g.emitBTStore(vmSP, 1, func() { w.localGet(vmCPtr) })
	g.emitBTStore(vmSP, 2, func() { w.localGet(vmTmp1) })
	g.emitBTStore(vmSP, 3, func() {
		w.localGet(vmBP)
		w.i32Const(3)
		w.op(wI32Shl)
		w.i32Const(btQuant)
		w.op(wI32Or)
	})
	w.localGet(vmSP)
	w.i32Const(4)
	w.op(wI32Add)
	w.localTee(vmSP)
	w.localSet(vmBP)
	w.end()

	g.emitJumpToState(stateID, exitState, dispatchLoop)

	return true
}

// emitInst emits one libregexp instruction. Returns true if it terminated the
// current basic block.
func (g *vmGen) emitInst(stateID, idx int, inst Inst, dispatchLoop, noMatchBlk int) bool {
	w := &g.w

	switch inst.Op {
	case OpMatch:
		w.i32Const(1)
		w.op(wReturn)

		return true

	case OpChar, OpCharI, OpChar32, OpChar32I,
		OpDot, OpAny, OpSpace, OpNotSpace,
		OpRange, OpRangeI, OpRange32, OpRange32I:
		w.localGet(vmCPtr)
		w.localGet(vmCBufEnd)
		w.op(wI32GeU)
		w.brIf(noMatchBlk)
		emitGetChar(w, vmCPtr, vmCBufEnd, vmChar, vmTmp1, g.isWide, g.isUnicode)
		g.emitAtomicCharPred(inst)
		w.op(wI32Eqz)
		w.brIf(noMatchBlk)

		return false

	case OpLineStart, OpLineStartM, OpLineEnd, OpLineEndM,
		OpWordBoundary, OpWordBoundaryI, OpNotWordBoundary, OpNotWordBoundaryI:
		g.emitAssertion(inst.Op, noMatchBlk)

		return false

	case OpSaveStart, OpSaveEnd, OpSaveReset, OpSetI32, OpSetCharPos, OpCheckAdvance:
		g.emitSaveOrReg(idx, inst, noMatchBlk)

		return false

	case OpGoto:
		if inst.TargetIdx <= idx {
			g.emitPollTimeout()
		}

		g.emitJumpToState(stateID, g.plan.instState[inst.TargetIdx], dispatchLoop)

		return true

	case OpSplitNextFirst:
		targetState := g.plan.instState[inst.TargetIdx]

		if guard, ok := g.a.SplitGuards[idx]; ok {
			g.emitSplitGuard(guard)
			w.op(wI32Eqz)
			w.ifStart(blockVoid)
			w.i32Const(int32(targetState))
			w.localSet(vmState)
			w.br(dispatchLoop)
			w.end()

			if guard.NoBacktrack {
				return false
			}
		}

		g.emitPushFrame3(btSplit, targetState)

		return false

	case OpSplitGotoFirst:
		nextState := g.plan.instState[idx+1]
		targetState := g.plan.instState[inst.TargetIdx]

		if guard, ok := g.a.SplitGuards[idx]; ok {
			g.emitSplitGuard(guard)
			w.ifStart(blockVoid)

			if !guard.NoBacktrack {
				g.emitPushFrame3(btSplit, nextState)
			}

			w.i32Const(int32(targetState))
			w.localSet(vmState)
			w.br(dispatchLoop)
			w.end()
			g.emitJumpToState(stateID, nextState, dispatchLoop)

			return true
		}

		g.emitPushFrame3(btSplit, nextState)
		g.emitJumpToState(stateID, targetState, dispatchLoop)

		return true

	case OpLoop:
		g.emitLoop(stateID, idx, inst, dispatchLoop)

		return true

	case OpLoopSplitGotoFirst, OpLoopSplitNextFirst,
		OpLoopCheckAdvSplitGotoFirst, OpLoopCheckAdvSplitNextFirst:
		g.emitLoopSplit(stateID, idx, inst, dispatchLoop, noMatchBlk)

		return true

	case OpLookahead, OpNegativeLookahead:
		ft := btLookahead
		if inst.Op == OpNegativeLookahead {
			ft = btNegLookahead
		}

		g.emitPushFrame3(ft, g.plan.instState[inst.TargetIdx])

		return false

	case OpLookaheadMatch:
		g.emitLookaheadMatch(dispatchLoop)

		return true

	case OpNegativeLookaheadMatch:
		g.emitNegLookaheadMatch(noMatchBlk)

		return true

	default:
		w.i32Const(retFallback)
		w.op(wReturn)

		return true
	}
}

func (g *vmGen) emitAssertion(op Opcode, noMatchBlk int) {
	w := &g.w

	switch op {
	case OpLineStart:
		w.localGet(vmCPtr)
		w.localGet(vmCBuf)
		w.op(wI32Ne)
		w.brIf(noMatchBlk)
	case OpLineStartM:
		w.localGet(vmCPtr)
		w.localGet(vmCBuf)
		w.op(wI32Ne)
		w.ifStart(blockVoid)
		emitPeekPrevChar(w, vmCPtr, vmCBuf, vmChar, vmTmp1, g.isWide, g.isUnicode)
		emitIsLineTerminator(w, vmChar, g.isWide)
		w.op(wI32Eqz)
		w.brIf(noMatchBlk)
		w.end()
	case OpLineEnd:
		w.localGet(vmCPtr)
		w.localGet(vmCBufEnd)
		w.op(wI32Ne)
		w.brIf(noMatchBlk)
	case OpLineEndM:
		w.localGet(vmCPtr)
		w.localGet(vmCBufEnd)
		w.op(wI32Ne)
		w.ifStart(blockVoid)
		emitPeekChar(w, vmCPtr, vmCBufEnd, vmChar, vmTmp1, g.isWide, g.isUnicode)
		emitIsLineTerminator(w, vmChar, g.isWide)
		w.op(wI32Eqz)
		w.brIf(noMatchBlk)
		w.end()
	case OpWordBoundary, OpWordBoundaryI, OpNotWordBoundary, OpNotWordBoundaryI:
		icase := op == OpWordBoundaryI || op == OpNotWordBoundaryI
		isBound := op == OpWordBoundary || op == OpWordBoundaryI
		emitWordBoundaryCheck(w, vmCPtr, vmCBuf, vmCBufEnd, vmChar, vmTmp1, g.isWide, g.isUnicode, icase, isBound, noMatchBlk)
	}
}

func (g *vmGen) emitSaveOrReg(idx int, inst Inst, noMatchBlk int) {
	w := &g.w
	skipUndo := len(g.a.GuaranteedMatch) > idx && g.a.GuaranteedMatch[idx]

	switch inst.Op {
	case OpSaveStart:
		if skipUndo {
			w.localGet(vmCapture)
			w.localGet(vmCPtr)
			w.store32(uint32(inst.CapIdx) * 8)

			return
		}

		g.emitSaveSlot(uint32(inst.CapIdx)*2, func() { w.localGet(vmCPtr) }, false)
	case OpSaveEnd:
		if skipUndo {
			w.localGet(vmCapture)
			w.localGet(vmCPtr)
			w.store32(uint32(inst.CapIdx)*8 + 4)

			return
		}

		g.emitSaveSlot(uint32(inst.CapIdx)*2+1, func() { w.localGet(vmCPtr) }, false)
	case OpSaveReset:
		for c := inst.CapIdx; c <= inst.CapEnd; c++ {
			if skipUndo {
				w.localGet(vmCapture)
				w.i64Const(0)
				w.store64(uint32(c) * 8)

				continue
			}

			g.emitResetCaptureSlot(uint32(c) * 2)
			g.emitResetCaptureSlot(uint32(c)*2 + 1)
		}
	case OpSetI32:
		slot := uint32(g.prog.CaptureCount)*2 + uint32(inst.RegIdx)
		g.emitSaveSlot(slot, func() { w.u32Const(inst.Val) }, true)
	case OpSetCharPos:
		slot := uint32(g.prog.CaptureCount)*2 + uint32(inst.RegIdx)
		g.emitSaveSlot(slot, func() { w.localGet(vmCPtr) }, true)
	case OpCheckAdvance:
		slot := uint32(g.prog.CaptureCount)*2 + uint32(inst.RegIdx)
		g.emitCapLoad(slot)
		w.localGet(vmCPtr)
		w.op(wI32Eq)
		w.brIf(noMatchBlk)
	}
}

func (g *vmGen) emitAtomicCharPred(inst Inst) {
	w := &g.w

	switch inst.Op {
	case OpAny:
		w.i32Const(1)
	case OpDot:
		emitIsLineTerminator(w, vmChar, g.isWide)
		w.op(wI32Eqz)
	case OpSpace:
		emitIsSpace(w, vmChar, g.isWide, g.imps.fnSpaceNon)
	case OpNotSpace:
		emitIsSpace(w, vmChar, g.isWide, g.imps.fnSpaceNon)
		w.op(wI32Eqz)
	case OpChar, OpChar32:
		if !g.isWide && inst.Char >= 256 {
			w.i32Const(0)
		} else {
			w.localGet(vmChar)
			w.u32Const(inst.Char)
			w.op(wI32Eq)
		}
	case OpCharI, OpChar32I:
		emitCanonicalize(w, vmChar, g.isUnicode, g.imps.fnCanon)
		w.localGet(vmChar)
		w.u32Const(inst.Char)
		w.op(wI32Eq)
	case OpRange, OpRange32:
		emitMatchRanges(w, vmChar, inst.Ranges, g.isWide)
	case OpRangeI, OpRange32I:
		emitCanonicalize(w, vmChar, g.isUnicode, g.imps.fnCanon)
		// Notice: on 8-bit strings, lre_canonicalize(c) can return >= 256
		// (e.g. U+00B5 -> U+03BC or U+00FF -> U+0178), so range_i must search
		// the full range table (isWide=true)!
		emitMatchRanges(w, vmChar, inst.Ranges, true)
	default:
		w.i32Const(0)
	}
}

func (g *vmGen) emitSplitGuard(guard SplitGuard) {
	w := &g.w

	switch guard.Kind {
	case GuardLineStart:
		w.localGet(vmCPtr)
		w.localGet(vmCBuf)
		w.op(wI32Eq)
	case GuardLineEnd:
		w.localGet(vmCPtr)
		w.localGet(vmCBufEnd)
		w.op(wI32Eq)
	case GuardAtomicChar:
		w.localGet(vmCPtr)
		w.localGet(vmCBufEnd)
		w.op(wI32LtU)
		w.ifStart(blockI32)
		emitPeekChar(w, vmCPtr, vmCBufEnd, vmChar, vmTmp1, g.isWide, g.isUnicode)
		g.emitAtomicCharPred(guard.Matcher)
		w.elseOp()
		w.i32Const(0)
		w.end()
	default:
		w.i32Const(1)
	}
}

func (g *vmGen) emitLoop(stateID, idx int, inst Inst, dispatchLoop int) {
	w := &g.w
	slot := uint32(g.prog.CaptureCount)*2 + uint32(inst.RegIdx)

	g.emitCapLoad(slot)
	w.i32Const(1)
	w.op(wI32Sub)
	w.localSet(vmTmp2) // val2 = reg - 1
	g.emitSaveSlot(slot, func() { w.localGet(vmTmp2) }, true)

	w.localGet(vmTmp2)
	w.ifStart(blockVoid)
	g.emitPollTimeout()
	w.i32Const(int32(g.plan.instState[inst.TargetIdx]))
	w.localSet(vmState)
	w.br(dispatchLoop)
	w.end()

	g.emitJumpToState(stateID, g.plan.instState[idx+1], dispatchLoop)
}

func (g *vmGen) emitLoopSplit(stateID, idx int, inst Inst, dispatchLoop, noMatchBlk int) {
	w := &g.w
	slot := uint32(g.prog.CaptureCount)*2 + uint32(inst.RegIdx)
	checkAdv := inst.Op == OpLoopCheckAdvSplitGotoFirst || inst.Op == OpLoopCheckAdvSplitNextFirst
	gotoFirst := inst.Op == OpLoopSplitGotoFirst || inst.Op == OpLoopCheckAdvSplitGotoFirst

	g.emitCapLoad(slot)
	w.i32Const(1)
	w.op(wI32Sub)
	w.localSet(vmTmp2) // val2 = reg - 1
	g.emitSaveSlot(slot, func() { w.localGet(vmTmp2) }, true)

	// If val2 >u limit: unconditional loop jump.
	w.localGet(vmTmp2)
	w.u32Const(inst.Val)
	w.op(wI32GtU)
	w.ifStart(blockVoid)
	g.emitPollTimeout()
	w.i32Const(int32(g.plan.instState[inst.TargetIdx]))
	w.localSet(vmState)
	w.br(dispatchLoop)
	w.end()

	if checkAdv {
		// If capture[slot+1] == cptr && val2 != limit -> no_match.
		g.emitCapLoad(slot + 1)
		w.localGet(vmCPtr)
		w.op(wI32Eq)
		w.localGet(vmTmp2)
		w.u32Const(inst.Val)
		w.op(wI32Ne)
		w.op(wI32And)
		w.brIf(noMatchBlk)
	}

	nextState := g.plan.instState[idx+1]
	targetState := g.plan.instState[inst.TargetIdx]

	// If val2 != 0: conditional split; else continue to nextState.
	w.localGet(vmTmp2)
	w.ifStart(blockVoid)

	pushState, jumpState := targetState, nextState
	if gotoFirst {
		pushState, jumpState = nextState, targetState
	}

	g.emitPushFrame3(btSplit, pushState)
	w.i32Const(int32(jumpState))
	w.localSet(vmState)
	w.br(dispatchLoop)
	w.end()

	g.emitJumpToState(stateID, nextState, dispatchLoop)
}

func (g *vmGen) emitLookaheadMatch(dispatchLoop int) {
	w := &g.w

	// Pass 1: unwind frames until btLookahead, recording [undoStart, undoEnd]
	// at the start of each frame so Pass 2 can compact undo entries even with
	// mixed 3-word and 4-word frames.
	w.localGet(vmSP)
	w.localSet(vmTmp3) // sp_top

	unwindDone := w.block(blockVoid)
	unwindLoop := w.loop(blockVoid)

	w.localGet(vmBP)
	w.op(wI32Eqz)
	w.ifStart(blockVoid)
	w.i32Const(retFallback)
	w.op(wReturn)
	w.end()

	// vmTmp1 = sp1 (current sp before popping this frame's undo entries)
	w.localGet(vmSP)
	w.localSet(vmTmp1)
	w.localGet(vmBP)
	w.localSet(vmSP)

	// Read tag at bt_stack[sp - 1]: vmChar = type, vmTmp2 = frameSize (3 or 4).
	g.emitBTLoad(vmSP, -1)
	w.localTee(vmTmp2)
	w.i32Const(7)
	w.op(wI32And)
	w.localSet(vmChar) // frame type
	w.localGet(vmTmp2)
	w.i32Const(3)
	w.op(wI32ShrU)
	w.localSet(vmBP) // prev_bp

	w.i32Const(4)
	w.i32Const(3)
	w.localGet(vmChar)
	w.i32Const(btQuant)
	w.op(wI32Eq)
	w.op(wSelect)
	w.localSet(vmTmp2) // frameSize

	// frameBase = sp - frameSize (stored in vmSP; keep undoStart = old sp in vmCPtr temporarily?
	// No: read state and cptr into vmState/vmCPtr only when type == btLookahead!)
	w.localGet(vmSP)
	w.localGet(vmTmp2)
	w.op(wI32Sub)
	w.localSet(vmTmp2) // frameBase

	w.localGet(vmChar)
	w.i32Const(btLookahead)
	w.op(wI32Eq)
	w.ifStart(blockVoid)
	g.emitBTLoad(vmTmp2, 0)
	w.localSet(vmState)
	g.emitBTLoad(vmTmp2, 1)
	w.localSet(vmCPtr)
	w.end()

	// Write [undoStart = vmSP, undoEnd = vmTmp1] at frameBase[0..1].
	g.emitBTStore(vmTmp2, 0, func() { w.localGet(vmSP) })
	g.emitBTStore(vmTmp2, 1, func() { w.localGet(vmTmp1) })

	w.localGet(vmTmp2)
	w.localSet(vmSP)

	w.localGet(vmChar)
	w.i32Const(btLookahead)
	w.op(wI32Eq)
	w.brIf(unwindDone)
	w.br(unwindLoop)
	w.end() // unwindLoop
	w.end() // unwindDone

	// Pass 2: if sp != 0 (there is an enclosing backtrack frame), compact all
	// undo pairs into [sp ..].
	w.localGet(vmSP)
	w.ifStart(blockVoid)
	w.localGet(vmSP)
	w.localSet(vmTmp1) // p = sp

	compDone := w.block(blockVoid)
	compLoop := w.loop(blockVoid)
	w.localGet(vmTmp1)
	w.localGet(vmTmp3) // sp_top
	w.op(wI32GeU)
	w.brIf(compDone)

	// vmTmp2 = undoEnd = bt[p + 1]; p = undoStart = bt[p]
	g.emitBTLoad(vmTmp1, 1)
	w.localSet(vmTmp2)
	g.emitBTLoad(vmTmp1, 0)
	w.localSet(vmTmp1)

	copyDone := w.block(blockVoid)
	copyLoop := w.loop(blockVoid)
	w.localGet(vmTmp1)
	w.localGet(vmTmp2)
	w.op(wI32GeU)
	w.brIf(copyDone)

	g.emitBTStore(vmSP, 0, func() { g.emitBTLoad(vmTmp1, 0) })
	w.localGet(vmSP)
	w.i32Const(1)
	w.op(wI32Add)
	w.localSet(vmSP)
	w.localGet(vmTmp1)
	w.i32Const(1)
	w.op(wI32Add)
	w.localSet(vmTmp1)
	w.br(copyLoop)
	w.end()
	w.end()

	w.br(compLoop)
	w.end()
	w.end()

	if g.prog.CaptureCount > 1 {
		w.elseOp()
		w.i32Const(1)
		w.localSet(vmCapsDirty)
	}

	w.end() // if sp != 0

	w.br(dispatchLoop)
}

func (g *vmGen) emitNegLookaheadMatch(noMatchBlk int) {
	w := &g.w

	negDone := w.block(blockVoid)
	negLoop := w.loop(blockVoid)

	w.localGet(vmBP)
	w.op(wI32Eqz)
	w.ifStart(blockVoid)
	w.i32Const(retFallback)
	w.op(wReturn)
	w.end()

	g.emitUndoToBP()

	g.emitBTLoad(vmBP, -1)
	w.localTee(vmTmp1)
	w.i32Const(7)
	w.op(wI32And)
	w.localSet(vmTmp2) // type
	w.localGet(vmTmp1)
	w.i32Const(3)
	w.op(wI32ShrU)
	w.localSet(vmTmp3) // prev_bp

	// frameSize = (type == btQuant) ? 4 : 3
	w.localGet(vmBP)
	w.i32Const(4)
	w.i32Const(3)
	w.localGet(vmTmp2)
	w.i32Const(btQuant)
	w.op(wI32Eq)
	w.op(wSelect)
	w.op(wI32Sub)
	w.localSet(vmSP)
	w.localGet(vmTmp3)
	w.localSet(vmBP)

	w.localGet(vmTmp2)
	w.i32Const(btNegLookahead)
	w.op(wI32Eq)
	w.brIf(negDone)
	w.br(negLoop)

	w.end()
	w.end()

	w.br(noMatchBlk)
}

func (g *vmGen) emitCheckStack(needWords int32) {
	w := &g.w
	w.localGet(vmSP)
	w.i32Const(needWords)
	w.op(wI32Add)
	w.localGet(vmBTCap)
	w.op(wI32GtU)
	w.ifStart(blockVoid)
	w.i32Const(retFallback)
	w.op(wReturn)
	w.end()
}

func (g *vmGen) emitPushFrame3(frameType, resumeState int) {
	w := &g.w
	g.emitCheckStack(3)
	g.emitBTStore(vmSP, 0, func() { w.i32Const(int32(resumeState)) })
	g.emitBTStore(vmSP, 1, func() { w.localGet(vmCPtr) })
	g.emitBTStore(vmSP, 2, func() {
		w.localGet(vmBP)
		w.i32Const(3)
		w.op(wI32Shl)
		w.i32Const(int32(frameType))
		w.op(wI32Or)
	})
	w.localGet(vmSP)
	w.i32Const(3)
	w.op(wI32Add)
	w.localTee(vmSP)
	w.localSet(vmBP)
}

func (g *vmGen) emitSaveSlot(slot uint32, emitVal func(), checkDup bool) {
	w := &g.w

	if !g.a.HasBacktrack {
		if g.a.Unanchored && !g.a.StartAnchored && slot >= 2 && slot < uint32(g.prog.CaptureCount)*2 {
			w.i32Const(1)
			w.localSet(vmCapsDirty)
		}

		w.localGet(vmCapture)
		emitVal()
		w.store32(slot * 4)

		return
	}

	w.localGet(vmBP)
	w.ifStart(blockVoid)

	if checkDup {
		// SAVE_CAPTURE_CHECK: avoid pushing duplicate undo entry in same frame.
		savedBlk := w.block(blockVoid)
		w.localGet(vmSP)
		w.localSet(vmTmp1)

		scanLoop := w.loop(blockVoid)
		w.localGet(vmTmp1)
		w.localGet(vmBP)
		w.op(wI32GtU)
		w.ifStart(blockVoid)
		w.localGet(vmTmp1)
		w.i32Const(2)
		w.op(wI32Sub)
		w.localTee(vmTmp1)
		// Check bt_stack[vmTmp1] == slot.
		w.i32Const(2)
		w.op(wI32Shl)
		w.localGet(vmBTStack)
		w.op(wI32Add)
		w.load32(0)
		w.u32Const(slot)
		w.op(wI32Eq)
		w.brIf(savedBlk)
		w.br(scanLoop)
		w.end()
		w.end() // scanLoop

		g.emitPushUndo(slot)
		w.end() // savedBlk
	} else {
		g.emitPushUndo(slot)
	}

	if slot >= 2 && slot < uint32(g.prog.CaptureCount)*2 {
		w.elseOp()
		w.i32Const(1)
		w.localSet(vmCapsDirty)
	}

	w.end()

	// capture[slot] = newVal
	w.localGet(vmCapture)
	emitVal()
	w.store32(slot * 4)
}

func (g *vmGen) emitResetCaptureSlot(slot uint32) {
	w := &g.w

	if !g.a.HasBacktrack {
		w.localGet(vmCapture)
		w.i32Const(0)
		w.store32(slot * 4)

		return
	}

	// Skip write & undo push if capture[slot] is already 0.
	g.emitCapLoad(slot)
	w.ifStart(blockVoid)
	w.localGet(vmBP)
	w.ifStart(blockVoid)
	g.emitPushUndo(slot)
	w.end()
	w.localGet(vmCapture)
	w.i32Const(0)
	w.store32(slot * 4)
	w.end()
}

func (g *vmGen) emitPushUndo(slot uint32) {
	w := &g.w
	g.emitCheckStack(2)
	g.emitBTStore(vmSP, 0, func() { w.u32Const(slot) })
	g.emitBTStore(vmSP, 1, func() { g.emitCapLoad(slot) })
	w.localGet(vmSP)
	w.i32Const(2)
	w.op(wI32Add)
	w.localSet(vmSP)
}

func (g *vmGen) emitCapLoad(slot uint32) {
	w := &g.w
	w.localGet(vmCapture)
	w.load32(slot * 4)
}

func (g *vmGen) emitBTAddr(baseLocal uint32, wordOff int32) {
	w := &g.w
	w.localGet(baseLocal)

	if wordOff != 0 {
		w.i32Const(wordOff)
		w.op(wI32Add)
	}

	w.i32Const(2)
	w.op(wI32Shl)
	w.localGet(vmBTStack)
	w.op(wI32Add)
}

func (g *vmGen) emitBTLoad(baseLocal uint32, wordOff int32) {
	g.emitBTAddr(baseLocal, wordOff)
	g.w.load32(0)
}

func (g *vmGen) emitBTStore(baseLocal uint32, wordOff int32, emitVal func()) {
	g.emitBTAddr(baseLocal, wordOff)
	emitVal()
	g.w.store32(0)
}
