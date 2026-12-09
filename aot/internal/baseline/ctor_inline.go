package baseline

import (
	"slices"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

// SpecCtorTarget describes a monomorphic constructor observed at an
// OpCallConstructor site inside an inlineable callee (such as Vector.add /
// Vector.subtract / Vector.multiplyScalar / Vector.cross), enabling the callee
// to be inlined into its caller with a fast constructor identity guard.
type SpecCtorTarget struct {
	ExpectedCtor uint64 // expected NaN-boxed JSValue of the constructor function object
	ProtoEpoch   uint32 // expected rt->proto_epoch
	CtorBC       uint32 // live JSFunctionBytecode* (marked aot_inlined = 1 by C)
}

// InspectCtorChains scans fn's CFG and returns a map from OpCallConstructor
// instruction index to the ordered global-property IC chain [GetVar, GetField*]
// that loads the constructor function object.
func InspectCtorChains(fn *qjsbc.Func) map[int][]int {
	if fn == nil {
		return nil
	}

	if reason, _ := unsupportedReason(fn); reason != "" {
		return nil
	}

	cfg, err := buildCFG(fn)
	if err != nil {
		return nil
	}

	var out map[int][]int

	for _, b := range cfg.blocks {
		for i := b.start; i < b.end; i++ {
			ci := &cfg.insts[i]
			if ci.inst.Op != qjsbc.OpCallConstructor || int(ci.inst.A) > maxInlineArgs {
				continue
			}

			chain := traceCtorGlobalChain(cfg, b, i)
			if len(chain) == 0 {
				continue
			}

			if out == nil {
				out = make(map[int][]int)
			}

			out[i] = chain
		}
	}

	return out
}

func traceCtorGlobalChain(cfg *funcCFG, b *cfgBlock, ctorIdx int) []int {
	ci := &cfg.insts[ctorIdx]
	argc := int(ci.inst.A)
	base := ci.depth - argc - 2

	if base < 0 {
		return nil
	}

	// Locate the OpDup that copies ctor -> new.target at slot base+1.
	dupIdx := -1

	for k := ctorIdx - 1; k >= b.start; k-- {
		ck := &cfg.insts[k]
		if ck.depth == base+1 && ck.afterDepth == base+2 {
			if ck.inst.Op == qjsbc.OpDup {
				dupIdx = k
			}

			break
		}

		if ck.depth < base+1 {
			return nil
		}
	}

	if dupIdx <= b.start {
		return nil
	}

	return traceGlobalChainBackward(cfg, b, dupIdx-1, base, -1)
}

func traceGlobalChainBackward(cfg *funcCFG, b *cfgBlock, startIdx, targetSlot, tailIC int) []int {
	var rev []int
	if tailIC >= 0 {
		rev = append(rev, tailIC)
	}

	for k := startIdx; k >= b.start; k-- {
		ck := &cfg.insts[k]
		if ck.afterDepth != targetSlot+1 {
			return nil
		}

		switch ck.inst.Op {
		case qjsbc.OpGetField:
			if ck.icIndex < 0 || ck.depth != targetSlot+1 {
				return nil
			}

			rev = append(rev, ck.icIndex)
		case qjsbc.OpGetVar, qjsbc.OpGetVarUndef:
			if ck.icIndex < 0 || ck.depth != targetSlot {
				return nil
			}

			rev = append(rev, ck.icIndex)
			slices.Reverse(rev)

			return rev
		default:
			return nil
		}
	}

	return nil
}

// isColdThrowBlock reports whether b is an unconditional exception-throwing
// leaf block (e.g. guard clause `if (!v || !w) throw ...`). Before any heap
// mutation, entering such a block inside an inlined callee safely aborts to
// the caller's Tier 1 fallback, preserving exact exception and Error.stack.
func isColdThrowBlock(cfg *funcCFG, b *cfgBlock) bool {
	if len(b.succs) != 0 || b.end <= b.start {
		return false
	}

	lastOp := cfg.insts[b.end-1].inst.Op

	return lastOp == qjsbc.OpThrow || lastOp == qjsbc.OpThrowError
}

func checkInlineCallCtor(
	prep *preparedInline,
	instIdx int,
	ci *cfgInst,
	fb *SpecFeedback,
	depth int,
	mutated bool,
) bool {
	// Only permit constructor calls at top-level inline depth (depth 0) and
	// before any prior heap mutation so guard misses abort cleanly and OOM /
	// interrupt exceptions propagate directly to the caller's catch handler.
	if depth != 0 || mutated || fb == nil || len(fb.Ctors) == 0 {
		return false
	}

	if int(ci.inst.A) > maxInlineArgs {
		return false
	}

	ct, ok := fb.Ctors[instIdx]
	if !ok || ct.ExpectedCtor == 0 || ct.CtorBC == 0 {
		return false
	}

	prep.hasCtorCall = true
	if !slices.Contains(prep.ctorBCs, ct.CtorBC) {
		prep.ctorBCs = append(prep.ctorBCs, ct.CtorBC)
	}

	return true
}

func (p *preparedInline) usesCtorCall() bool {
	if len(p.polyArms) > 0 {
		for _, arm := range p.polyArms {
			if arm.hasCtorCall {
				return true
			}
		}

		return false
	}

	return p.hasCtorCall
}

// ctorDirectFillOnlyFlag matches QJS_CTOR_FLAG_DIRECT_FILL_ONLY in aot_rt.c.
// When set on argc, qjs_rt_call_ctor executes ONLY verified direct-fill
// fixed-shape constructors (never running arbitrary JS or throwing user
// exceptions) and returns JS_UNINITIALIZED (borrowing all operands) on any
// decline so inline callers abort cleanly to Tier 1.
const ctorDirectFillOnlyFlag int32 = 0x40000000

// emitInlineCallCtor lowers a guarded OpCallConstructor inside an inlined
// callee. On constructor identity, proto_epoch, or direct-fill-only decline it
// aborts cleanly to $inline_abort before any mutation or user JS execution,
// preserving exact Error.stack and pre-guarded shape invariants.
func (em *inlineEmitter) emitInlineCallCtor(ci *cfgInst) {
	fc := em.fc
	d := ci.depth
	s := em.stack
	argc := int(ci.inst.A)
	base := d - argc - 2
	abort := em.frameDepth(ctrlInlineAbort, -1)
	ct := em.prep.target.CalleeFeedback.Ctors[em.curInstIdx]

	// Guard: ctor == ExpectedCtor && new.target == ExpectedCtor && rt->proto_epoch == ProtoEpoch.
	fc.c.localGet(s[base])
	fc.c.u64Const(ct.ExpectedCtor)
	fc.c.op(opI64Ne)
	fc.c.localGet(s[base+1])
	fc.c.u64Const(ct.ExpectedCtor)
	fc.c.op(opI64Ne)
	fc.c.op(opI32Or)
	fc.c.brIf(abort)

	fc.c.localGet(fc.fnRT)
	fc.c.mem(opI32Load, 2, fc.abi.OffRTProtoEpoch)
	fc.c.i32Const(int32(ct.ProtoEpoch))
	fc.c.op(opI32Ne)
	fc.c.brIf(abort)

	// Invoke qjs_rt_call_ctor in direct-fill-only mode: borrows operands and
	// returns JS_UNINITIALIZED on any non-direct-fill decline; consumes
	// s[base..d) only on direct-fill hit (or OOM JS_EXCEPTION).
	fc.emitUpdateCurPC()
	fc.mod.useRT(rtCallCtor)

	if argc == 0 {
		fc.c.localGet(paramCtx)
		fc.c.localGet(s[base])
		fc.c.localGet(s[base+1])
		fc.c.i32Const(ctorDirectFillOnlyFlag)
		fc.c.i32Const(0)
		fc.c.callRT(rtCallCtor)
		fc.c.localSet(fc.tmpRes)
	} else {
		fc.emitAllocTempSP(argc)

		for i := range argc {
			fc.c.localGet(fc.tmpPtr)
			fc.c.localGet(s[base+2+i])
			fc.c.mem(opI64Store, 3, uint32(i)*8)
		}

		fc.c.localGet(paramCtx)
		fc.c.localGet(s[base])
		fc.c.localGet(s[base+1])
		fc.c.i32Const(int32(argc) | ctorDirectFillOnlyFlag)
		fc.c.localGet(fc.tmpPtr)
		fc.c.callRT(rtCallCtor)
		fc.c.localSet(fc.tmpRes)
		fc.emitRestoreTempSP()
	}

	// Decline -> s[base..d) were NOT consumed; $inline_abort frees them cleanly.
	fc.c.localGet(fc.tmpRes)
	fc.c.u64Const(JSUninitialized)
	fc.c.op(opI64Eq)
	fc.c.brIf(abort)

	// Direct-fill executed -> qjs_rt_call_ctor consumed s[base..d).
	for k := base; k < d; k++ {
		em.clearSlot(s[k])
	}

	// Propagate OOM exceptions cleanly out to the caller's handler.
	fc.c.localGet(fc.tmpRes)
	fc.c.u64Const(JSException)
	fc.c.op(opI64Eq)
	fc.c.ifOpen(tVoid)
	em.pushFrame(ctrlIf, -1)

	for k := range base {
		fc.emitFreeIfRC(s[k])
		em.clearSlot(s[k])
	}

	em.emitFreeVars()
	fc.c.br(em.frameDepth(ctrlInlineExit, -1))

	em.popFrame()
	fc.c.end()

	fc.c.localGet(fc.tmpRes)
	fc.c.localSet(s[base])
}
