package codegen

import (
	"fmt"

	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmenc"
)

// Fast-ABI entries (O2, baseline.AltFastEntry).
//
// With Input.Fast, Compile emits the function as baseline's fast-ABI
// entry instead of a JSAOTFunc: its callers in the batch (Tier 1.5 code
// and O2 code alike) pass the arguments as Wasm parameters, borrowed and
// padded with undefined, and set up no frame. The body is the same MIR;
// what the dispatcher or the direct call helper did for a JSAOTFunc, the
// entry does itself, as baseline's fast-ABI bodies do:
//
//   - The prologue polls interrupts (a call that bypasses JS_CallInternal
//     must count, or recursion would not be interruptible) and reserves C
//     stack for the frame, checking the stack limit, unless the function
//     is a leaf: one that makes no JS call cannot recurse. A leaf reserves
//     the frame's stack too, without the check, so that a frame made in the
//     middle of a temporary stack reservation stays below it.
//   - The JSStackFrame is made lazily ($lazy_frame_enter) at the first
//     instruction that observes frames (curPC), at any runtime call that
//     may (entryCall) and before a JS call, whose helpers link the
//     callee's frame to it. Until then rt->current_stack_frame is the
//     caller's, as for baseline's fast-ABI bodies.
//   - Every return (the function's, a tail call's, an exception exit's, the
//     deopt exit's) unlinks the frame if there is one, after building the
//     exception's backtrace (qjs_rt_on_call_exception) on an exception, and
//     releases the stack reservation.
//   - The argument count is the formal one and argv the deopt buffer (the
//     functions with an arguments object, rest parameters or new.target
//     have no fast-ABI entry); new_target is undefined.
//   - A deopt resumes nested (QJS_DEOPT_F_FAST_ABI) with the entry's own
//     frame, or none, as aot_sf: never rt->current_stack_frame, which may
//     be the caller's dispatch frame.

// FastEntry is the layout of a fast-ABI entry (baseline.AltFastEntry).
type FastEntry struct {
	// Self identifies monomorphic recursive calls to this entry.
	Self                         func(*mir.Value) bool
	ExtraIdx, Tier1Slot, GenCell uint32
	ArgParams                    []uint32 // the Wasm parameter of each formal argument
	ICParam                      int32    // the Wasm parameter holding icData, or -1
	Sig                          rtabi.FuncSig
	BC                           uint32 // the function's JSFunctionBytecode*
	Leaf                         bool
	// LazyFrameEnter is the module's $lazy_frame_enter extra helper.
	LazyFrameEnter uint32
	// StackStep is the stack reserved for the frame.
	StackStep uint32
}

// deoptFlagFastABI is QJS_DEOPT_F_FAST_ABI.
const deoptFlagFastABI = 1 << 0

// entryGen is the state of a fast-ABI entry's code generation.
type entryGen struct {
	e *FastEntry
	// baseSP holds the stack reserved for the frame.
	baseSP uint32
	// lastPC is the pc of the latest curPC emitted, for frames made by
	// entryCall.
	lastPC int32
}

// initEntry sets the parameter layout: a JSAOTFunc's, or with in.Fast the
// fast-ABI entry's, whose argument count, argv and (unless a parameter)
// icData are locals.
func (g *gen) initEntry() error {
	e := g.in.Fast
	if e == nil {
		g.pArgc, g.pArgv, g.pIC, g.nParams = paramArgc, paramArgv, paramICData, numParams

		return nil
	}

	if err := g.checkEntry(e); err != nil {
		return err
	}

	g.entry = &entryGen{e: e}
	g.nParams = uint32(len(e.Sig.Params))
	g.pArgc, g.pArgv = g.allocLocal(wasmenc.TypeI32), g.allocLocal(wasmenc.TypeI32)

	if e.ICParam >= 0 {
		g.pIC = uint32(e.ICParam)
	} else {
		g.pIC = g.allocLocal(wasmenc.TypeI32)
	}

	g.entry.baseSP = g.allocLocal(wasmenc.TypeI32)

	return nil
}

// checkEntry checks that the function can be compiled as fast-ABI entry
// e: no op needs the call's argument count, argv, new_target or var refs.
func (g *gen) checkEntry(e *FastEntry) error {
	fn := g.fn
	if fn.Kind != qjsbc.FuncNormal || fn.VarRefCount != 0 || len(e.ArgParams) != fn.ArgCount ||
		len(e.Sig.Params) < 3 || e.BC == 0 {
		return fmt.Errorf("%w: fast-ABI entry of %s", ErrUnsupported, g.f.Name)
	}

	for _, b := range g.f.Blocks {
		for _, v := range b.Insts {
			switch v.Op {
			case mir.OpSpecialObject, mir.OpRest, mir.OpInitCtor, mir.OpCheckCtor, mir.OpCheckCtorReturn,
				mir.OpNewClosure, mir.OpInitLocalRef, mir.OpLoadLocalRef,
				mir.OpStoreLocalRef, mir.OpCloseLocalRef, mir.OpDefineClass, mir.OpDefineClassComputed, mir.OpMakeLocalRef:
				return fmt.Errorf("%w: fast-ABI entry: op %v", ErrUnsupported, v.Op)
			case mir.OpArgCount, mir.OpNewTarget:
				// argc is the formal count, new_target undefined: uses
				// of them would see those.
				if v.NumUses() > 0 && v.Op == mir.OpArgCount {
					return fmt.Errorf("%w: fast-ABI entry: argument count", ErrUnsupported)
				}
			default:
			}
		}
	}

	return nil
}

// entryParam returns the parameter of argument v (an OpParam) in a
// fast-ABI entry, or noLocal.
func (g *gen) entryParam(v *mir.Value) uint32 {
	if g.entry == nil || v.Aux < 0 || int(v.Aux) >= len(g.entry.e.ArgParams) {
		return noLocal
	}

	return g.entry.e.ArgParams[v.Aux]
}

// sig returns the function's signature: empty for a JSAOTFunc.
func (g *gen) sig() rtabi.FuncSig {
	if g.entry == nil {
		return rtabi.FuncSig{}
	}

	return g.entry.e.Sig
}

// entryPrologue is the prologue of a fast-ABI entry (see the top of the
// file), then the loads the JSAOTFunc's prologue makes, from the constant
// bytecode.
func (g *gen) entryPrologue() {
	n := &g.needs
	c := g.c
	e := g.entry.e

	g.needMemory, g.needSP = true, true

	c.LocalGet(paramCtx)
	g.mem(wasmenc.OpI32Load, 2, g.abi.OffCtxRuntime)
	c.LocalSet(g.fnRT)

	if !e.Leaf && !g.opt.DisableInterrupts {
		// baseline's emitFastABINonLeafInterruptCheck.
		c.LocalGet(paramCtx)
		c.LocalGet(paramCtx)
		g.mem(wasmenc.OpI32Load, 2, g.abi.OffCtxInterruptCounter)
		c.I32Const(1)
		g.op(wasmenc.OpI32Sub)
		c.LocalTee(g.tmpI0)
		g.mem(wasmenc.OpI32Store, 2, g.abi.OffCtxInterruptCounter)
		c.LocalGet(g.tmpI0)
		c.I32Const(0)
		g.op(wasmenc.OpI32LeS)
		c.If(wasmenc.TypeVoid)
		c.LocalGet(paramCtx)
		g.useRT(rtabi.PollInterrupt)
		c.CallRT(rtabi.PollInterrupt)
		c.If(wasmenc.TypeVoid)
		c.U64Const(rtabi.JSException)
		g.op(wasmenc.OpReturn)
		c.End()
		c.End()
	}

	g.entryReserve()

	c.I32Const(int32(g.fn.ArgCount))
	c.LocalSet(g.pArgc)
	c.I32Const(0)
	c.LocalSet(g.pArgv)
	c.I32Const(0)
	c.LocalSet(g.fnStackFrame)

	if n.bytecode || n.specBudget {
		c.I32Const(int32(e.BC))
		c.LocalSet(g.fnBytecode)
	}

	if n.cpool {
		c.I32Const(int32(e.BC))
		g.mem(wasmenc.OpI32Load, 2, g.abi.OffFuncBCCPool)
		c.LocalSet(g.fnCPool)
	}

	if n.bcBuf {
		c.I32Const(int32(e.BC))
		g.mem(wasmenc.OpI32Load, 2, g.abi.OffFuncBCByteCodeBuf)
		c.LocalSet(g.fnBCBuf)
	}

	if n.outerVarRefs {
		c.LocalGet(paramFuncObj)
		g.op(wasmenc.OpI32WrapI64)
		g.mem(wasmenc.OpI32Load, 2, g.abi.OffObjFuncVarRefs)
		c.LocalSet(g.outerVarRefs)
	}

	if e.ICParam < 0 && g.f.ICCount > 0 {
		c.I32Const(int32(e.BC))
		g.mem(wasmenc.OpI32Load, 2, g.abi.OffFuncBCAOTIC)
		c.LocalSet(g.pIC)
	}

	if n.specBudget {
		g.specBudgetCheck()
	}

	if n.countdown {
		c.I32Const(interruptStride)
		c.LocalSet(g.intCountdown)
	}
}

// entryReserve reserves the frame's stack in baseSP; a non-leaf checks
// the stack limit first (baseline's emitFastABINonLeafStackGuard), and
// returns JS_EXCEPTION past it.
func (g *gen) entryReserve() {
	c := g.c
	base := g.entry.baseSP

	c.GlobalGet(0)
	c.LocalTee(g.savedSP)
	c.I32Const(int32(g.entry.e.StackStep))
	g.op(wasmenc.OpI32Sub)
	c.LocalSet(base)

	if !g.entry.e.Leaf && !g.opt.DisableStackCheck {
		// Past the limit, or wrapped around.
		c.LocalGet(base)
		c.LocalGet(g.fnRT)
		g.mem(wasmenc.OpI32Load, 2, g.abi.OffRTStackLimit)
		g.op(wasmenc.OpI32LtU)
		c.LocalGet(base)
		c.LocalGet(g.savedSP)
		g.op(wasmenc.OpI32GeU)
		g.op(wasmenc.OpI32Or)
		c.If(wasmenc.TypeVoid)
		// qjs_rt_check_stack sees the stack pointer past the limit
		// (unless that wrapped around) and throws.
		c.LocalGet(base)
		c.LocalGet(g.savedSP)
		g.op(wasmenc.OpI32LtU)
		c.If(wasmenc.TypeVoid)
		c.LocalGet(base)
		c.GlobalSet(0)
		c.End()
		c.LocalGet(paramCtx)
		g.useRT(rtabi.CheckStack)
		c.CallRT(rtabi.CheckStack)
		g.op(wasmenc.OpDrop)
		c.LocalGet(g.savedSP)
		c.GlobalSet(0)
		c.U64Const(rtabi.JSException)
		g.op(wasmenc.OpReturn)
		c.End()
	}

	c.LocalGet(base)
	c.GlobalSet(0)
}

// entryCurPC records pc in the frame of a fast-ABI entry, making the
// frame if there is none yet.
func (g *gen) entryCurPC(pc int32) {
	if pc < 0 {
		g.entryFrame()

		return
	}

	g.entry.lastPC = pc

	c := g.c

	c.LocalGet(g.fnStackFrame)
	c.If(wasmenc.TypeVoid)
	c.LocalGet(g.fnStackFrame)
	g.loadBCBuf()
	c.I32Const(pc + 1)
	g.op(wasmenc.OpI32Add)
	g.mem(wasmenc.OpI32Store, 2, g.abi.OffStackFrameCurPC)
	c.Else()
	g.enterFrame(pc)
	c.End()
}

// entryFrame makes the frame of a fast-ABI entry if there is none yet
// (with the pc of the latest curPC); a no-op for a JSAOTFunc.
func (g *gen) entryFrame() {
	if g.entry == nil {
		return
	}

	c := g.c

	c.LocalGet(g.fnStackFrame)
	g.op(wasmenc.OpI32Eqz)
	c.If(wasmenc.TypeVoid)
	g.enterFrame(g.entry.lastPC)
	c.End()
}

// enterFrame makes and links the frame, at pc, in the reserved stack.
func (g *gen) enterFrame(pc int32) {
	c := g.c

	c.LocalGet(g.fnRT)
	c.LocalGet(paramFuncObj)
	g.loadBCBuf()
	c.I32Const(max(pc, 0) + 1)

	if g.fn.Strict {
		c.I32Const(1)
	} else {
		c.I32Const(0)
	}

	c.LocalGet(g.entry.baseSP)
	c.CallExtraHelper(g.entry.e.LazyFrameEnter)
	c.LocalSet(g.fnStackFrame)
}

// loadBCBuf pushes the bytecode buffer of a fast-ABI entry.
func (g *gen) loadBCBuf() {
	if g.needs.bcBuf {
		g.c.LocalGet(g.fnBCBuf)

		return
	}

	g.c.I32Const(int32(g.entry.e.BC))
	g.mem(wasmenc.OpI32Load, 2, g.abi.OffFuncBCByteCodeBuf)
}

// entryCall makes the frame of a fast-ABI entry before runtime call imp,
// whose arguments are on the stack, unless imp never observes frames.
func (g *gen) entryCall(imp rtabi.Import) {
	if g.entry == nil {
		return
	}

	switch imp {
	case rtabi.FreeValue, rtabi.DeoptResume, rtabi.OnCallException, rtabi.CheckStack:
		return
	default:
		g.entryFrame()
	}
}

// entryLeave unlinks the frame of a fast-ABI entry, if made, building the
// backtrace of an exception first, and releases its stack; a no-op for a
// JSAOTFunc.
func (g *gen) entryLeave(exception bool) {
	if g.entry == nil {
		return
	}

	c := g.c

	c.LocalGet(g.fnStackFrame)
	c.If(wasmenc.TypeVoid)

	if exception {
		c.LocalGet(paramCtx)
		g.useRT(rtabi.OnCallException)
		c.CallRT(rtabi.OnCallException)
	}

	c.LocalGet(g.fnRT)
	c.LocalGet(g.fnStackFrame)
	g.mem(wasmenc.OpI32Load, 2, g.abi.OffStackFramePrevFrame)
	g.mem(wasmenc.OpI32Store, 2, g.abi.OffRTCurStackFrame)
	c.End()

	c.LocalGet(g.entry.baseSP)
	c.I32Const(int32(g.entry.e.StackStep))
	g.op(wasmenc.OpI32Add)
	c.GlobalSet(0)
}

// entryDeoptExit is the shared deopt exit of a fast-ABI entry (see
// deoptSharedExit): the call resumes nested, with the formal argument
// count, so that argv (the buffer, as baseline's fast-ABI bodies pass) is
// never read.
func (g *gen) entryDeoptExit() {
	c := g.c

	c.LocalGet(paramCtx)
	c.LocalGet(paramFuncObj)
	c.LocalGet(paramThisVal)
	c.U64Const(rtabi.JSUndefined)
	c.I32Const(int32(g.fn.ArgCount))
	c.LocalGet(g.tmpPtr)
	c.LocalGet(g.tmpPtr)
	c.LocalGet(g.dx.pc)
	c.LocalGet(g.dx.nstack)
	c.LocalGet(g.fnStackFrame)
	c.LocalGet(g.dx.flags)
	c.I32Const(deoptFlagFastABI)
	g.op(wasmenc.OpI32Or)
	g.call(rtabi.DeoptResume)
	c.LocalSet(g.tmpL0)
	g.restoreSP()

	c.LocalGet(g.tmpL0)
	c.U64Const(rtabi.JSException)
	g.op(wasmenc.OpI64Eq)
	c.If(wasmenc.TypeVoid)
	g.entryLeave(true)
	c.Else()
	g.entryLeave(false)
	c.End()

	c.LocalGet(g.tmpL0)
	g.op(wasmenc.OpReturn)
}

// toThis lowers OpToThis, a sloppy function's this: an object is itself
// (dup'd, the result is owned), anything else goes to qjs_rt_push_this
// (baseline's emitPushThis). Most sloppy functions are methods, whose
// this is an object: calling the helper on entry would also make a
// fast-ABI entry's frame.
func (g *gen) toThis(v *mir.Value) {
	c := g.c
	x := v.Args[0]

	if x.Type&^mir.TObject == 0 {
		g.get(x)
		g.set(v)
		g.dupVal(v)

		return
	}

	g.get(x)
	c.I64Const(32)
	g.op(wasmenc.OpI64ShrU, wasmenc.OpI32WrapI64)
	c.I32Const(rtabi.TagObject)
	g.op(wasmenc.OpI32Eq)
	g.ifVoid()
	g.get(x)
	g.set(v)
	g.dupVal(v)
	c.Else()
	g.valueCall(v, rtabi.PushThis, consNone, func() { g.get(x) })
	g.end()
}

// selfCall opens a result-producing if for a recursive call, leaving
// its else arm to callN's usual dispatch. Equality with our own function
// proves the class, bytecode and realm even across prototype mutations.
// A nested call may have unbound us or invalidated this generation.
func (g *gen) selfCall(v, fn, this *mir.Value, args []*mir.Value) bool {
	if g.entry == nil || v == nil || this != nil {
		return false
	}

	e := g.entry.e
	if e.Leaf || e.GenCell == 0 || e.Tier1Slot == 0 || len(args) != len(e.ArgParams) || e.Self == nil || !e.Self(v) {
		return false
	}

	c := g.c
	g.get(fn)
	c.LocalGet(paramFuncObj)
	g.op(wasmenc.OpI64Eq)
	c.I32Const(int32(e.BC))
	g.mem(wasmenc.OpI32Load, 2, g.abi.OffFuncBCAOTSlot)
	c.LocalTee(g.tmpI0)
	c.I32Const(0)
	g.op(wasmenc.OpI32Ne, wasmenc.OpI32And)
	c.LocalGet(g.tmpI0)
	c.I32Const(int32(e.Tier1Slot))
	g.op(wasmenc.OpI32Ne, wasmenc.OpI32And)
	c.I32Const(int32(e.GenCell))
	g.mem(wasmenc.OpI32Load, 2, 0)
	g.op(wasmenc.OpI32And)
	g.ifType(wasmenc.TypeI64)
	c.LocalGet(paramCtx)
	c.LocalGet(paramFuncObj)
	c.U64Const(rtabi.JSUndefined)

	for i, arg := range args {
		g.get(arg)

		if i == 1 && e.ICParam >= 0 {
			c.LocalGet(g.pIC)
		}
	}

	c.CallExtraHelper(e.ExtraIdx)
	c.Else()

	return true
}
