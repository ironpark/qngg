package baseline

import (
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
)

// Borrowed `this` local.
//
// QuickJS compiles every non-arrow function that mentions `this` with a hidden
// local initialized once at entry:
//
//	push_this
//	put_loc <this_var>
//
// and every later `this` is a `get_loc <this_var>`. Lowered literally, the
// push_this dups the receiver on entry and the local's epilogue free drops it
// again on every return and unwind: two refcount read-modify-writes per call
// of every method.
//
// The receiver is borrowed from the caller for the whole call (JS_CallInternal
// convention, which every AOT entry point and AOT->AOT call path keeps: the
// caller holds its reference until the callee returns). So when the local is
// never written again, it can alias the borrowed receiver: no dup on entry,
// no free on exit. Reads through get_loc still dup as usual, so a callee that
// stores or captures `this` takes its own reference.
//
// Sloppy-mode functions box a primitive receiver (or substitute the global
// object for undefined/null) through qjs_rt_push_this, which returns an owned
// value. In that case the local does own its value: push_this sets the i32
// local thisOwned (Wasm zero-initializes it) and the epilogue frees the local
// iff it is set. Testing paramThisVal there instead would keep the receiver
// parameter live across the whole function, which costs spills in hot loops.

// detectBorrowedThisLoc sets fc.thisBorrowed, fc.thisLoc and fc.thisInitIdx when the function's
// `this` local qualifies for borrowing.
func (fc *funcCompiler) detectBorrowedThisLoc() {
	fc.thisBorrowed = false

	fn := fc.fn
	if fn.Kind != qjsbc.FuncNormal || fn.IsDerivedCtor ||
		len(fc.cfg.blocks) == 0 {
		return
	}

	// The init must run at most once: block 0 must not be a loop header.
	b0 := fc.cfg.blocks[0]
	if len(b0.preds) != 0 {
		return
	}

	initIdx, loc := -1, -1

	for i := b0.start; i+1 < b0.end; i++ {
		ci, next := &fc.cfg.insts[i], &fc.cfg.insts[i+1]
		if ci.inst.Op == qjsbc.OpPushThis && next.inst.Op == qjsbc.OpPutLoc &&
			ci.depth >= 0 && next.depth == ci.depth+1 {
			initIdx, loc = i, int(next.inst.A)

			break
		}
	}

	if initIdx < 0 || loc < 0 || loc >= fn.VarCount {
		return
	}

	if _, isCap := fc.locVarRef[loc]; isCap || fc.varRepOf(loc) != repAny {
		return
	}

	for i := range fc.cfg.insts {
		if i == initIdx+1 {
			continue
		}

		in := fc.cfg.insts[i].inst
		if isWriteToLocal(in, false, loc) {
			return
		}

		switch in.Op {
		case qjsbc.OpMakeLocRef:
			if int(in.B) == loc {
				return
			}
		case qjsbc.OpCloseLoc:
			if int(in.A) == loc {
				return
			}
		}
	}

	fc.thisBorrowed = true
	fc.thisLoc = loc
	fc.thisInitIdx = initIdx
}

// isBorrowedThisInit reports whether instruction idx is the push_this that
// initializes the borrowed `this` local.
func (fc *funcCompiler) isBorrowedThisInit(idx int) bool {
	return fc.thisBorrowed && idx == fc.thisInitIdx
}

// emitPushThisBorrowedInit lowers the entry push_this of a borrowed `this`
// local into dst without taking a reference (see the file comment).
func (fc *funcCompiler) emitPushThisBorrowedInit(ci *cfgInst, dst uint32) {
	if fc.fn.Strict {
		fc.c.localGet(paramThisVal)
		fc.c.localSet(dst)

		return
	}

	fc.mod.useRT(rtabi.PushThis)
	fc.c.localGet(paramThisVal)
	fc.c.u64Const(rtabi.ObjectTagThreshold)
	fc.c.op(opI64GeU)
	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.c.localGet(paramThisVal)
	fc.c.localSet(dst)
	fc.c.elseOp()
	fc.emitUpdateCurPC()
	fc.c.localGet(paramCtx)
	fc.c.localGet(paramThisVal)
	fc.c.callRT(rtabi.PushThis)
	fc.c.localTee(fc.tmpRes)
	fc.c.localSet(dst)
	fc.c.i32Const(1)
	fc.c.localSet(fc.thisOwned)
	fc.emitCheckException(fc.tmpRes, ci.depth, ci.catches)
	fc.popFrame()
	fc.c.end()
}

// emitFreeBorrowedThisLoc releases the `this` local in the epilogue: never in
// strict mode, and only when push_this boxed a non-object receiver in sloppy
// mode. If push_this threw, the local still holds JS_UNDEFINED (a no-op free).
func (fc *funcCompiler) emitFreeBorrowedThisLoc() {
	if fc.fn.Strict {
		return
	}

	fc.c.localGet(fc.thisOwned)
	fc.c.ifOpen(tVoid)
	fc.emitFreeIfRC(fc.varLocal[fc.thisLoc])
	fc.c.end()
}
