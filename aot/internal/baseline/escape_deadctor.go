package baseline

import (
	"slices"
	"sync/atomic"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
)

var deadCtorElidedCount atomic.Int64

// DeadCtorElidedCount returns the cumulative number of caller-level
// `new C(...)` sites whose allocation Tier 1.5 elides because the result is
// provably dead (for example RayTrace's `var result = new Color(0,0,0);`
// overwritten by the next statement in Color.prototype.blend).
func DeadCtorElidedCount() int64 {
	return deadCtorElidedCount.Load()
}

// prepareDeadCtorElision finds caller-level OpCallConstructor sites whose
// result is never observed: it is either dropped immediately or stored into a
// non-captured local that the same basic block overwrites before any read,
// with no exception handler active in between. The constructor must be a
// verified side-effect-free fixed-shape template (resolveCtorTemplate), so on
// the guarded fast path allocating and initializing the object is skipped
// entirely; any guard miss runs the real constructor call.
//
// Every elided constructor's bytecode (and delegated initializer bytecode) is
// appended to inlinedBCs, within maxInlinedCalleeBCs, so C marks it
// aot_inlined and freeing it bumps rt->proto_epoch (ABA-safe identity guard).
func prepareDeadCtorElision(cfg *funcCFG, fb *SpecFeedback, inlinedBCs []uint32) (map[int]SpecCtorTarget, []uint32) {
	if fb == nil || len(fb.Ctors) == 0 || cfg.hasCatches {
		return nil, inlinedBCs
	}

	idxs := make([]int, 0, len(fb.Ctors))
	for idx := range fb.Ctors {
		idxs = append(idxs, idx)
	}

	slices.Sort(idxs)

	var out map[int]SpecCtorTarget

	for _, idx := range idxs {
		ct := fb.Ctors[idx]
		if !isDeadCtorCandidate(cfg, idx, &ct) {
			continue
		}

		var newBCs []uint32

		for _, bc := range []uint32{ct.CtorBC, ct.InitBC} {
			if bc != 0 && !slices.Contains(inlinedBCs, bc) && !slices.Contains(newBCs, bc) {
				newBCs = append(newBCs, bc)
			}
		}

		if len(inlinedBCs)+len(newBCs) > maxInlinedCalleeBCs {
			continue
		}

		inlinedBCs = append(inlinedBCs, newBCs...)

		if out == nil {
			out = make(map[int]SpecCtorTarget)
		}

		out[idx] = ct
	}

	if len(out) > 0 {
		deadCtorElidedCount.Add(int64(len(out)))
	}

	return out, inlinedBCs
}

func isDeadCtorCandidate(cfg *funcCFG, idx int, ct *SpecCtorTarget) bool {
	if idx < 0 || idx+1 >= len(cfg.insts) {
		return false
	}

	ci := &cfg.insts[idx]
	if ci.inst.Op != qjsbc.OpCallConstructor || int(ci.inst.A) > maxInlineArgs || len(ci.catches) > 0 {
		return false
	}

	if ct.ExpectedCtor < rtabi.ObjectTagThreshold || ct.CtorBC == 0 || (ct.Delegated && ct.InitBC == 0) {
		return false
	}

	// The constructor shape + `.prototype` guards pin the prototype chain that
	// the template's field stores were verified against (no setters).
	if ct.CtorShapeID == 0 || ct.ExpectedProto < rtabi.ObjectTagThreshold {
		return false
	}

	// Only a verified field-initializer template proves the constructor (and
	// its delegated initializer) has no observable side effect.
	if resolveCtorTemplate(ct) == nil {
		return false
	}

	b := cfgBlockOf(cfg, idx)
	if b == nil || idx+1 >= b.end {
		return false
	}

	resSlot := ci.depth - int(ci.inst.A) - 2
	next := &cfg.insts[idx+1]

	switch next.inst.Op {
	case qjsbc.OpDrop:
		return next.depth-1 == resSlot
	case qjsbc.OpPutLoc:
		if next.depth-1 != resSlot {
			return false
		}

		return isLocalOverwrittenBeforeRead(cfg, b, idx+2, int(next.inst.A))
	default:
		return false
	}
}

func cfgBlockOf(cfg *funcCFG, idx int) *cfgBlock {
	for _, b := range cfg.blocks {
		if idx >= b.start && idx < b.end {
			return b
		}
	}

	return nil
}

// isLocalOverwrittenBeforeRead reports whether non-captured local locIdx is
// written by OpPutLoc/OpSetLoc inside block b at or after start before any
// other reference to it, with no exception handler that could observe it.
func isLocalOverwrittenBeforeRead(cfg *funcCFG, b *cfgBlock, start, locIdx int) bool {
	fn := cfg.fn
	if locIdx < 0 || locIdx >= fn.VarCount {
		return false
	}

	if fn.VarRefCount > 0 {
		if len(fn.VarDefs) != fn.ArgCount+fn.VarCount || fn.VarDefs[fn.ArgCount+locIdx].IsCaptured {
			return false
		}
	}

	for i := start; i < b.end; i++ {
		ci := &cfg.insts[i]
		if len(ci.catches) > 0 {
			return false
		}

		in := ci.inst
		if !isLocalIndexOp(in.Op) || int(in.A) != locIdx {
			continue
		}

		return in.Op == qjsbc.OpPutLoc || in.Op == qjsbc.OpSetLoc
	}

	return false
}

// isLocalIndexOp reports whether op addresses a local variable slot by A.
func isLocalIndexOp(op qjsbc.Op) bool {
	switch op {
	case qjsbc.OpGetLoc, qjsbc.OpPutLoc, qjsbc.OpSetLoc,
		qjsbc.OpGetLocCheck, qjsbc.OpPutLocCheck, qjsbc.OpPutLocCheckInit, qjsbc.OpSetLocUninitialized,
		qjsbc.OpIncLoc, qjsbc.OpDecLoc, qjsbc.OpAddLoc,
		qjsbc.OpMakeLocRef, qjsbc.OpCloseLoc:
		return true
	default:
		return false
	}
}

// emitElidedDeadCtor lowers a dead OpCallConstructor: when the constructor,
// new.target, prototype, and delegated-initializer guards all hold, it frees
// the operands and yields non-RC JSUndefined in fc.tmpRes without allocating;
// otherwise it performs the real constructor call.
func (fc *funcCompiler) emitElidedDeadCtor(
	ct SpecCtorTarget,
	s []uint32,
	base, argc int,
	catches []catchFrame,
) {
	fc.mod.NeedMemory = true

	fc.c.Block(tVoid) // $done
	fc.pushFrame(ctrlBlock, -1)

	fc.c.Block(tVoid) // $slow
	fc.pushFrame(ctrlBlock, -1)

	fc.emitInlineCtorGuards(ct, s[base], s[base+1], 0, true)

	for k := base; k < base+2+argc; k++ {
		fc.emitFreeIfRC(s[k])
		fc.c.U64Const(rtabi.JSUndefined)
		fc.c.LocalSet(s[k])
	}

	fc.c.U64Const(rtabi.JSUndefined)
	fc.c.LocalSet(fc.tmpRes)
	fc.c.Br(1) // -> $done

	fc.popFrame()
	fc.c.End() // $slow

	fc.emitCallCtor(s[base], s[base+1], argc, s[base+2:base+2+argc], base, catches)

	fc.popFrame()
	fc.c.End() // $done
}
