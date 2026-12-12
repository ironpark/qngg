package baseline

import (
	"slices"

	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmmod"
)

// BatchCalls lets the code SpecBatchItem.Alt compiles (MIR O2) call the
// functions of its batch directly, as Tier 1.5 code does: DirectCall
// returns an extra helper of the module with the signature of the
// generic direct call helper (wasmmod.DirectCallHelperID), which a call
// site calls instead of it. The helper checks that the callee is one of
// the targets (function identity, its epoch cell, its compiled code still
// installed, its realm) and calls the target's code in the module: its
// fast-ABI entry when it has one, its export otherwise; any other callee
// goes to the next target's helper and, after the last, to the generic
// helper. The callees' bytecodes are pinned (SpecBatchFuncOutput.
// InlinedCalleeBCs) like those of Tier 1.5's direct calls.
type BatchCalls struct {
	fc *funcCompiler // the module, ABI and batch context the helpers use
	// self is the bytecode of the function being compiled.
	self uint32
	// bcs are the pinned callee bytecodes; bcSet the same as a set.
	bcs   []uint32
	bcSet map[uint32]bool
	// sites counts the call sites given a helper.
	sites int
	// noCompanions: DirectCall calls only functions compiled in the batch,
	// not companions (CompanionOnly fast-ABI copies of callees compiled
	// elsewhere), see AvoidCompanions.
	noCompanions bool
	external     map[uint32]FastTarget
	// inlined and intrinsics count the call sites the Alt code inlined
	// and made intrinsic (its SpecBatchFuncOutput's InlinedSites and
	// IntrinsicSites).
	inlined, intrinsics int
}

// NoteSpecialized records how many call sites the Alt code inlined and
// how many it made intrinsic calls.
func (bc *BatchCalls) NoteSpecialized(inlined, intrinsics int) {
	bc.inlined, bc.intrinsics = inlined, intrinsics
}

func newBatchCalls(mod *wasmModule, abi *rtabi.ABI, bctx *batchCompileCtx, self uint32, opt Options) *BatchCalls {
	return &BatchCalls{
		fc: &funcCompiler{
			mod: mod, abi: abi, batchCtx: bctx, curBC: self, opt: opt, lazyFrameHelper: &bctx.lazyFrameHelper,
		},
		self:  self,
		bcSet: map[uint32]bool{},
	}
}

// AvoidCompanions makes DirectCall leave out the targets the batch has
// only as companions: the callee's own (O2) code, called through its slot,
// may be faster than the companion's Tier 1.5 copy compiled from its
// feedback when the caller was compiled.
func (bc *BatchCalls) AvoidCompanions() {
	bc.noCompanions = true
}

// Pin pins bc for the compiled function (an inlined or directly called
// callee), unless the function pins maxInlinedCalleeBCs already; it
// reports whether bc is pinned.
func (bc *BatchCalls) Pin(b uint32) bool {
	if b == 0 {
		return false
	}

	if bc.bcSet[b] {
		return true
	}

	if len(bc.bcs) >= maxInlinedCalleeBCs {
		return false
	}

	bc.bcSet[b] = true
	bc.bcs = append(bc.bcs, b)

	return true
}

// Pinned returns the pinned bytecodes.
func (bc *BatchCalls) Pinned() []uint32 {
	if bc == nil {
		return nil
	}

	return slices.Clone(bc.bcs)
}

// Sites returns the number of call sites DirectCall gave a helper.
func (bc *BatchCalls) Sites() int {
	if bc == nil {
		return 0
	}

	return bc.sites
}

// FastTarget describes an O2 fast entry in another module. O2 requires
// at least one IC, so formal arity determines the entire Wasm signature.
type FastTarget struct {
	Cell uint32
	Args int
}

// SetFastTargets supplies the JS thread's snapshot of out-of-batch targets.
// The cell itself is checked at every call, including after recompilation.
func (bc *BatchCalls) SetFastTargets(targets map[uint32]FastTarget) {
	bc.external = targets
}

// DirectCall returns the extra helper calling targets (1..4 arms) with
// argc arguments, or ok false when no target can be called directly.
func (bc *BatchCalls) DirectCall(targets []SpecDirectCallTarget, argc int) (idx uint32, ok bool) {
	fc := bc.fc
	if fc.batchCtx == nil || !fc.abi.HasDirectCall() || fc.abi.OffRTProtoEpoch == 0 {
		return 0, false
	}

	var arms []resolvedBatchDirectCall

	seen := map[uint64]bool{}

	for _, dt := range targets {
		if len(arms) == maxPolyDirectArms {
			break
		}

		if dt.CalleeBC == 0 || dt.ExpectedFunc < rtabi.ObjectTagThreshold || seen[dt.ExpectedFunc] {
			continue
		}

		arm, ok := fc.resolveBatchDirectArm(dt)
		if !ok {
			t := bc.external[dt.CalleeBC]
			if t.Cell != 0 && t.Args >= 0 && t.Args <= maxFastABIArgs && dt.Tier1Slot != 0 {
				arm = resolvedBatchDirectCall{target: dt, tier1Slot: dt.Tier1Slot, fastCell: t.Cell}
				ok = true
			}
		}

		if !ok || arm.isCompanion && bc.noCompanions {
			continue
		}

		extra := fc.collectNewDirectArmBCs(dt.CalleeBC, arm.isCompanion, bc.bcSet)
		if len(bc.bcs)+len(extra) > maxInlinedCalleeBCs {
			continue
		}

		for _, b := range extra {
			bc.Pin(b)
		}

		seen[dt.ExpectedFunc] = true

		arms = append(arms, arm)
	}

	if len(arms) == 0 {
		return 0, false
	}

	hid := wasmmod.DirectCallHelperID(argc)
	fallback := func(c *wasmmod.Code) { c.CallHelper(hid) }

	// Build the chain from its end: each arm falls back to the next.
	for _, arm := range slices.Backward(arms) {
		wf := bc.armHelper(arm, argc, fallback)
		wf.Debug = "$o2_direct_call"
		next := fc.mod.AddExtraHelper(wf)
		idx = next
		fallback = func(c *wasmmod.Code) { c.CallExtraHelper(next) }
	}

	bc.sites++

	return idx, true
}

// armHelper builds the helper of one target, which calls fallback (with
// its own parameters on the stack) for any other callee.
func (bc *BatchCalls) armHelper(dc resolvedBatchDirectCall, argc int, fallback func(*wasmmod.Code)) wasmmod.Func {
	fc := bc.fc
	abi := fc.abi

	fc.mod.NeedMemory = true
	fc.mod.NeedSP = true
	fc.mod.UseRT(rtabi.OnCallException)

	if dc.target.EpochCell != 0 {
		fc.mod.UseRT(rtabi.SpecRevalidate)
	}

	const (
		pCtx      uint32 = 0
		pCallerSF uint32 = 1
		pCallerRT uint32 = 2
		pFn       uint32 = 3
		pThis     uint32 = 4
		pArgBase  uint32 = 5
	)

	params := []rtabi.ValType{rtabi.I32, rtabi.I32, rtabi.I32, rtabi.I64, rtabi.I64}

	fixed := argc <= 3
	if fixed {
		for range argc {
			params = append(params, rtabi.I64)
		}
	} else {
		params = append(params, rtabi.I32, rtabi.I32) // argc, argv
	}

	nparams := uint32(len(params))
	lPtr, lSlot, lSavedSP, lNewSP, lPrevNT, lRet := nparams, nparams+1, nparams+2, nparams+3, nparams+4, nparams+5
	locals := []byte{tI32, tI32, tI32, tI32, tI64, tI64}
	c := &wasmmod.Code{}

	// pushArg pushes argument i (undefined past argc).
	pushArg := func(i int) {
		switch {
		case i >= argc:
			c.U64Const(rtabi.JSUndefined)
		case fixed:
			c.LocalGet(pArgBase + uint32(i))
		default:
			c.LocalGet(pArgBase + 1)
			c.Mem(opI64Load, 3, uint32(i)*8)
		}
	}

	c.Block(tVoid) // $fallback (label 0)

	if dc.fastCell != 0 && dc.genCell == 0 {
		spec := fastABISpec{argCount: bc.external[dc.target.CalleeBC].Args, usesIC: true}
		spec.initParamLayout()
		bc.fastCall(c, dc, spec, pCtx, pCallerRT, pFn, pThis, lSlot, pushArg)
	} else if spec, ok := fc.batchCtx.bcToFastABI[dc.target.CalleeBC]; ok && spec.eligible {
		bc.fastCall(c, dc, spec, pCtx, pCallerRT, pFn, pThis, lSlot, pushArg)
	} else {
		sfAligned := (abi.SizeofStackFrame + 7) &^ 7

		frameBytes := max((abi.SizeofStackFrame+15)&^15, 96)
		if fixed {
			frameBytes = max((sfAligned+uint32(argc)*8+15)&^15, 96)
		}

		emitBatchDirectCallGuards(c, abi, dc, pCtx, pCallerRT, pFn, lSlot, lSavedSP, lNewSP, frameBytes)
		bc.interruptPoll(c, pCtx)
		emitBatchDirectCallSetupFrame(c, abi, dc, pCallerSF, pFn, lPtr, lNewSP)

		if fixed {
			if argc > 0 {
				wasmmod.EmitDirectCallStoreArgs(c, abi, lNewSP, lPtr, sfAligned, pArgBase, argc)
			}
		} else {
			c.LocalGet(lNewSP)
			c.LocalGet(pArgBase + 1)
			c.Mem(opI32Store, 2, abi.OffStackFrameArgBuf)
			c.LocalGet(lNewSP)
			c.LocalGet(pArgBase)
			c.Mem(opI32Store16, 1, abi.OffStackFrameArgCount)
		}

		emitBatchDirectCallLinkAndInvoke(
			c, abi, dc, pCtx, pCallerSF, pCallerRT, pFn, pThis, lSavedSP, lNewSP, lPrevNT, lRet,
			func() {
				switch {
				case !fixed:
					c.LocalGet(pArgBase)
					c.LocalGet(pArgBase + 1)
				case argc > 0:
					c.I32Const(int32(argc))
					c.LocalGet(lPtr)
				default:
					c.I32Const(0)
					c.I32Const(0)
				}
			})
	}

	c.End() // $fallback

	for i := range nparams {
		c.LocalGet(i)
	}

	fallback(c)

	return wasmmod.Func{
		Sig:    rtabi.FuncSig{Params: params, Results: []rtabi.ValType{rtabi.I64}},
		Locals: locals,
		Body:   c,
	}
}

// fastCall emits the guards and the call of a target's fast-ABI entry
// (baseline's emitFastDirectCallGuards and emitPushFastABIInvokeArgs),
// returning its result; a guard miss branches to label 0.
func (bc *BatchCalls) fastCall(
	c *wasmmod.Code, dc resolvedBatchDirectCall, spec fastABISpec,
	pCtx, pCallerRT, pFn, pThis, lSlot uint32, pushArg func(int),
) {
	abi := bc.fc.abi

	c.LocalGet(pFn)
	c.U64Const(dc.target.ExpectedFunc)
	c.Op(opI64Ne)
	c.BrIf(0)

	t := &dc.target
	emitEpochGuardCode(c, abi, funcIdentityGuard(t.EpochCell, t.ProtoEpoch, t.ExpectedFunc, t.CalleeBC),
		pCtx, pCallerRT, nil, 0)

	// With a fast cell, the generation cell's guard comes last (below).
	viaCell := dc.fastCell != 0 && !dc.isCompanion
	if !viaCell {
		emitGenCellGuard(c, dc.genCell, 0)
	}

	c.I32Const(int32(t.CalleeBC))
	c.Mem(opI32Load, 2, abi.OffFuncBCAOTSlot)

	if dc.isCompanion {
		c.Op(opI32Eqz)
		c.BrIf(0)
	} else {
		c.LocalTee(lSlot)
		c.Op(opI32Eqz)
		c.LocalGet(lSlot)
		c.I32Const(int32(dc.tier1Slot))
		c.Op(opI32Eq)
		c.Op(opI32Or)
		c.BrIf(0)
	}

	c.I32Const(int32(t.CalleeBC))
	c.Mem(opI32Load, 2, abi.OffFuncBCRealm)
	c.LocalGet(pCtx)
	c.Op(opI32Ne)
	c.BrIf(0)

	push := func() {
		c.LocalGet(pCtx)
		c.LocalGet(pFn)
		c.LocalGet(pThis)

		if spec.icInParam5 {
			pushArg(0)
			pushArg(1)
			c.I32Const(int32(t.CalleeBC))
			c.Mem(opI32Load, 2, abi.OffFuncBCAOTIC)

			for i := 2; i < spec.argCount; i++ {
				pushArg(i)
			}
		} else {
			for i := range spec.argCount {
				pushArg(i)
			}
		}
	}

	if !viaCell {
		push()
		c.CallExtraHelper(spec.extraIdx)
		c.Op(opReturn)

		return
	}

	if dc.genCell != 0 {
		c.I32Const(int32(dc.genCell))
		c.Mem(opI32Load, 2, 0)
		c.If(tVoid)
		push()
		c.CallExtraHelper(spec.extraIdx)
		c.Op(opReturn)
		c.End()
	}

	bc.emitFastCellCall(c, dc, spec, lSlot, push)
}

// interruptPoll charges the call to ctx->interrupt_counter and polls the
// interrupt handler when it runs out, returning JS_EXCEPTION if it
// interrupts: a direct call bypasses JS_CallInternal's poll, and the
// callee (a std-ABI body) polls only at loop backedges, so recursion would
// not be interruptible (fast-ABI bodies poll on entry,
// emitFastABINonLeafInterruptCheck).
func (bc *BatchCalls) interruptPoll(c *wasmmod.Code, pCtx uint32) {
	fc := bc.fc
	if fc.opt.DisableInterrupts {
		return
	}

	fc.mod.UseRT(rtabi.PollInterrupt)

	c.LocalGet(pCtx)
	c.LocalGet(pCtx)
	c.Mem(opI32Load, 2, fc.abi.OffCtxInterruptCounter)
	c.I32Const(1)
	c.Op(opI32Sub)
	c.Mem(opI32Store, 2, fc.abi.OffCtxInterruptCounter)
	c.LocalGet(pCtx)
	c.Mem(opI32Load, 2, fc.abi.OffCtxInterruptCounter)
	c.I32Const(0)
	c.Op(opI32LeS)
	c.If(tVoid)
	c.LocalGet(pCtx)
	c.CallRT(rtabi.PollInterrupt)
	c.If(tVoid)
	c.U64Const(rtabi.JSException)
	c.Op(opReturn)
	c.End()
	c.End()
}
