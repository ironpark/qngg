package baseline

import (
	"strconv"

	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmmod"
)

// Fast-ABI entries of the code SpecBatchItem.Alt compiles (MIR O2).
//
// A batch member that other members call directly gets a fast-ABI entry
// (direct_abi.go): its arguments are Wasm parameters and its frame is
// made lazily, which the generic direct call (a JSStackFrame and arg_buf
// set up per call) costs about 1.4 times. When Alt compiled the member,
// SpecBatchItem.AltFast compiles that entry too, with the layout baseline
// gives the function (AltFastEntry), so Tier 1.5 code and Alt code call it
// as they call a Tier 1.5 fast-ABI body. If AltFast declines, or Alt did,
// baseline compiles the entry from the function's Tier 1.5 feedback, a
// valid body of the same function. A call to such an entry checks the
// target's generation cell (SpecBatchItem.AltGenCell) besides the guards
// of a Tier 1.5 target: the module's copy of the code may have been
// replaced by another compile.

// AltFastEntry is the fast-ABI entry layout of a batch member compiled by
// SpecBatchItem.Alt: parameters (ctx i32, funcObj i64, this i64, then
// the formal arguments, with icData i32 as parameter 5 when ICParam is 5)
// and an i64 result. Arguments past the call's are undefined, extra ones
// dropped; all are borrowed. The callee polls interrupts and checks the
// stack on entry unless Leaf, and links a JSStackFrame (made by the
// LazyFrameEnter helper) before anything that observes frames.
type AltFastEntry struct {
	// The batch-local entry and guards for a recursive call.
	ExtraIdx, Tier1Slot, GenCell uint32
	ArgParams                    []uint32 // the Wasm parameter of each formal argument
	ICParam                      int32    // the Wasm parameter holding icData, or -1 (load it from BC)
	Sig                          rtabi.FuncSig
	BC                           uint32 // the function's JSFunctionBytecode*
	// Leaf: the function makes no JS call, so it cannot recurse.
	Leaf bool
	// LazyFrameEnter is the module's $lazy_frame_enter extra helper
	// (wasmmod.BuildLazyFrameEnter).
	LazyFrameEnter uint32
	// StackStep is the C stack a non-leaf entry reserves for its frame
	// (wasmmod.FastABIStackStepSize).
	StackStep uint32
}

// altFastEntry returns the AltFastEntry of spec.
func (bc *BatchCalls) altFastEntry(spec fastABISpec) AltFastEntry {
	e := AltFastEntry{
		ExtraIdx:  spec.extraIdx,
		Tier1Slot: bc.fc.batchCtx.bcToTier1Slot[spec.bcPtr], GenCell: bc.fc.batchCtx.bcToGenCell[spec.bcPtr],
		ICParam: -1, Sig: spec.wasmSig(), BC: spec.bcPtr, Leaf: spec.isLeaf,
		LazyFrameEnter: bc.fc.getOrCreateLazyFrameHelper(), StackStep: wasmmod.FastABIStackStepSize(bc.fc.abi),
	}

	e.ArgParams = append(e.ArgParams, spec.argParamIdx[:spec.argCount]...)

	if spec.icInParam5 {
		e.ICParam = 5
	}

	return e
}

// emitGenCellGuard branches to missDepth unless the generation cell at
// address cell (0: none) is valid.
func emitGenCellGuard(c *wasmmod.Code, cell, missDepth uint32) {
	if cell == 0 {
		return
	}

	c.I32Const(int32(cell))
	c.Mem(opI32Load, 2, 0)
	c.Op(opI32Eqz)
	c.BrIf(missDepth)
}

// memberFastSpec returns the fast-ABI spec of batch member p, a direct
// call target, ineligible if it gets no fast-ABI entry. An Alt member's is
// baseline's layout, as able to throw (its code may deopt into the
// interpreter), if AltFast may compile it.
func memberFastSpec(p preparedBatchItem, abi *rtabi.ABI) fastABISpec {
	switch {
	case p.item.Opt.DisableFastABI:
		return fastABISpec{}
	case p.item.Alt == nil:
		return analyzeFastABI(p.cfg, abi, p.item.BC)
	case p.item.AltFast == nil:
		return fastABISpec{}
	}

	spec := analyzeFastABI(p.cfg, abi, p.item.BC)
	spec.canThrow = true

	return spec
}

// compileAltFast compiles the fast-ABI entry of prepared member p (at
// index idx, exported as exportName), which Alt compiled with calls,
// through its AltFast hook, if the batch gave it one. It returns the
// entry's export name, if it exports it for the fast cell.
func compileAltFast(
	mod *wasmModule, p preparedBatchItem, idx int, fastTargets []preparedFastTarget, calls *BatchCalls, exportName string,
) string {
	if p.item.AltFast == nil {
		return ""
	}

	for i := range fastTargets {
		ft := &fastTargets[i]
		if ft.prepIdx != idx || !ft.alt {
			continue
		}

		wf, ok := p.item.AltFast(&mod.Module, calls, calls.altFastEntry(ft.spec))
		if !ok {
			return ""
		}

		wf.Debug = "item" + strconv.Itoa(p.itemIdx) + ".fast"
		mod.ExtraHelpers[ft.spec.extraIdx] = wf
		ft.done = true

		if p.item.AltFastCell == 0 {
			return ""
		}

		name := exportName + ".fast"
		mod.ExtraExports = append(mod.ExtraExports, wasmmod.ExtraExport{Name: name, Extra: ft.spec.extraIdx})

		return name
	}

	return ""
}

// Fast cells (SpecBatchItem.AltFastCell).
//
// A direct call of a batch member Alt compiled calls the module's copy of
// the member's code while that compile is the function's live code (its
// generation cell). When the function is compiled again (an invalidation:
// Crypto's am3 is compiled three times), the batch's callers would make a
// generic call for the rest of the run. Each function Alt compiles has a
// fast cell instead, a word pair Go keeps: the table slot of the
// function's live code (the JSAOTFunc export, BC->aot_slot) and of its
// fast-ABI entry, which Go installs in the function table with the
// exports, or 0. A call whose generation cell missed calls the live
// compile's fast-ABI entry through the table, when the cell's first word
// is BC->aot_slot: every compile of a function has the same fast-ABI
// layout, which comes from its bytecode. (C clears the cell when
// proto_epoch wraps; slots of speculative code live as long as their
// binding.)

// emitFastCellCall calls the fast-ABI entry in the fast cell of dc (whose
// guards passed but the generation cell's) and returns, or branches to
// label 0. lSlot holds BC->aot_slot; push pushes the entry's arguments.
func (bc *BatchCalls) emitFastCellCall(
	c *wasmmod.Code, dc resolvedBatchDirectCall, spec fastABISpec, lSlot uint32, push func(),
) {
	cell := int32(dc.fastCell)

	c.I32Const(cell)
	c.Mem(opI32Load, 2, 0)
	c.LocalGet(lSlot)
	c.Op(opI32Ne)
	c.BrIf(0)

	c.I32Const(cell)
	c.Mem(opI32Load, 2, 4)
	c.LocalTee(lSlot)
	c.Op(opI32Eqz)
	c.BrIf(0)

	push()
	c.LocalGet(lSlot)
	c.CallIndirect(bc.fc.mod.IndirectType(spec.wasmSig()), 0)
	c.Op(opReturn)
}

// viaFastCell reports whether a call of arm, a Tier 1.5 caller's direct
// call of another function (its guards in fc.tmpI0 BC->aot_slot), falls
// back to the target's fast cell when its generation cell misses.
func (arm resolvedFastArm) viaFastCell() bool {
	return !arm.isSelf && arm.dc.fastCell != 0 && arm.dc.genCell != 0 && !arm.dc.isCompanion
}

// emitFastArmCall calls arm's fast-ABI entry, whose guards passed (but
// the generation cell's, viaFastCell), with the arguments push pushes,
// and branches to doneDepth with the result, or to missDepth.
func (fc *funcCompiler) emitFastArmCall(arm resolvedFastArm, push func(), missDepth, doneDepth uint32) {
	c := fc.c

	if !arm.viaFastCell() {
		push()
		c.CallExtraHelper(arm.spec.extraIdx)
		c.Br(doneDepth)

		return
	}

	cell := int32(arm.dc.fastCell)

	c.I32Const(int32(arm.dc.genCell))
	c.Mem(opI32Load, 2, 0)
	c.If(tVoid)
	fc.pushFrame(ctrlIf, -1)
	push()
	c.CallExtraHelper(arm.spec.extraIdx)
	c.Br(doneDepth + 1)
	fc.popFrame()
	c.End()

	c.I32Const(cell)
	c.Mem(opI32Load, 2, 0)
	c.LocalGet(fc.tmpI0)
	c.Op(opI32Ne)
	c.BrIf(missDepth)
	c.I32Const(cell)
	c.Mem(opI32Load, 2, 4)
	c.Op(opI32Eqz)
	c.BrIf(missDepth)

	push()
	c.I32Const(cell)
	c.Mem(opI32Load, 2, 4)
	c.CallIndirect(fc.mod.IndirectType(arm.spec.wasmSig()), 0)
	c.Br(doneDepth)
}
