package baseline

import (
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmmod"
)

// Epoch cells.
//
// A guard of Tier 1.5 code that trusts an address it was compiled against
// (the prototype holding an inlined method or a prototype field, the
// function object an inline or direct call compares its callee with) is
// valid only while rt->proto_epoch is unchanged since the assumption was
// checked. Tier 1.5 code is never recompiled, so comparing with the epoch
// the feedback was read at fails forever after one unrelated bump during
// warm-up. When the feedback carries an epoch cell (an address in
// JSRuntime.aot_gconst that Go allocated), the guard compares rt->proto_epoch
// with the cell instead, and on a mismatch calls qjs_rt_spec_revalidate,
// which checks the assumption again from live objects and, if it holds,
// stores the current epoch in the cell (or, if it does not, in the cell's
// fail word, which the guard checks first so a broken site does not call C
// on every execution). The soundness argument is in
// aot_rt_ops.c ("Epoch cells"). What a guard passes it:
//
//   - holder != 0, for a prototype lookup: the receiver (whose shape_id the
//     guard has already compared), and the bytecode and pc of the get_field
//     or get_field2 instruction that names the property, so C reads the atom
//     from the bytecode instead of compiled code embedding it.
//   - calleeBC != 0, for a function identity: the expected function and its
//     bytecode. The guard has already compared the callee with
//     expectedFunc, so C reads a live object.
//
// A guard without a cell compares with the baked epoch as before.

// epochGuard describes the proto_epoch guard of one speculation site.
type epochGuard struct {
	cell  uint32 // epoch cell address; 0 compares with baked
	baked uint32 // epoch the feedback was read at

	// (H) prototype lookup, when holder != 0.
	recv    uint32 // i64 local holding the receiver
	bc      uint32 // JSFunctionBytecode* of the lookup instruction; 0 = the compiled function's
	pc      int    // pc of the lookup instruction (get_field / get_field2)
	holder  uint32 // prototype JSObject* the property was found on
	slotOff uint32 // byte offset of the property in holder->prop

	// (F) function identity, when calleeBC != 0.
	expected uint64 // NaN-boxed callee function object
	calleeBC uint32 // its JSFunctionBytecode*
}

// protoLookupGuard returns the guard of a prototype lookup of a receiver
// held in recv, made by the instruction at pc of bytecode bc (0 = this
// function), with feedback (cell, epoch, holder, slotOff).
func protoLookupGuard(cell, epoch, recv, bc uint32, pc int, holder, slotOff uint32) epochGuard {
	return epochGuard{cell: cell, baked: epoch, recv: recv, bc: bc, pc: pc, holder: holder, slotOff: slotOff}
}

// funcIdentityGuard returns the guard of a callee already compared equal to
// expected.
func funcIdentityGuard(cell, epoch uint32, expected uint64, calleeBC uint32) epochGuard {
	return epochGuard{cell: cell, baked: epoch, expected: expected, calleeBC: calleeBC}
}

// withFunc adds the function identity check (F) to a prototype lookup guard.
func (g epochGuard) withFunc(expected uint64, calleeBC uint32) epochGuard {
	g.expected = expected
	g.calleeBC = calleeBC

	return g
}

// emitEpochGuard emits g, branching to bailDepth when the site may not use
// its fast path.
func (fc *funcCompiler) emitEpochGuard(g epochGuard, bailDepth uint32) {
	fc.mod.NeedMemory = true

	if g.cell != 0 {
		fc.mod.UseRT(rtabi.SpecRevalidate)
	}

	emitEpochGuardCode(fc.c, fc.abi, g, paramCtx, fc.fnRT, fc.emitOwnBytecodePtr, bailDepth)
}

// emitOwnBytecodePtr pushes the JSFunctionBytecode* of the function being
// compiled.
func (fc *funcCompiler) emitOwnBytecodePtr() {
	if fc.curBC != 0 {
		fc.c.I32Const(int32(fc.curBC))

		return
	}

	fc.c.LocalGet(paramFuncObj)
	fc.c.Op(opI32WrapI64)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjFuncBytecode)
}

// emitEpochGuardCode emits g into c, for code that keeps the JSContext* in
// ctxLocal and the JSRuntime* in rtLocal. ownBC pushes the bytecode of a
// lookup made by the compiled function itself (g.bc == 0); it is not called
// when g has no prototype lookup. The caller marks rtSpecRevalidate used.
func emitEpochGuardCode(
	c *wasmmod.Code,
	abi *rtabi.ABI,
	g epochGuard,
	ctxLocal, rtLocal uint32,
	ownBC func(),
	bailDepth uint32,
) {
	c.LocalGet(rtLocal)
	c.Mem(opI32Load, 2, abi.OffRTProtoEpoch)

	if g.cell == 0 {
		c.I32Const(int32(g.baked))
		c.Op(opI32Ne)
		c.BrIf(bailDepth)

		return
	}

	c.I32Const(int32(g.cell))
	c.Mem(opI32Load, 2, 0)
	c.Op(opI32Ne)
	c.If(tVoid) // cold: the epoch moved since the cell was last valid

	// Revalidation already failed at this epoch: bail without calling C.
	c.LocalGet(rtLocal)
	c.Mem(opI32Load, 2, abi.OffRTProtoEpoch)
	c.I32Const(int32(g.cell))
	c.Mem(opI32Load, 2, 4)
	c.Op(opI32Eq)
	c.BrIf(bailDepth + 1)

	c.LocalGet(ctxLocal)
	c.I32Const(int32(g.cell))

	if g.holder != 0 {
		c.LocalGet(g.recv)

		if g.bc != 0 {
			c.I32Const(int32(g.bc))
		} else {
			ownBC()
		}

		c.I32Const(int32(g.pc))
	} else {
		c.U64Const(g.expected)
		c.I32Const(0)
		c.I32Const(0)
	}

	c.I32Const(int32(g.holder))
	c.I32Const(int32(g.slotOff))
	c.U64Const(g.expected)
	c.I32Const(int32(g.calleeBC))
	c.CallRT(rtabi.SpecRevalidate)
	c.Op(opI32Eqz)
	c.BrIf(bailDepth + 1)
	c.End()
}
