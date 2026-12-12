package rtmod

import (
	"slices"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
)

// CtorFieldSrcKind identifies how a fixed-shape constructor initializes one own
// property slot.
type CtorFieldSrcKind uint8

const (
	// CtorFieldConst stores a constant non-RC NaN-boxed JSValue.
	CtorFieldConst CtorFieldSrcKind = iota + 1
	// CtorFieldArg stores formal argument ArgIdx (or JSUndefined if omitted).
	CtorFieldArg
	// CtorFieldArgOrConst stores formal argument ArgIdx when truthy, else
	// ConstVal (matching `if (!a) a = c; this.p = a;`, `this.p = a ? a : c;`,
	// and `this.p = a || c;`).
	CtorFieldArgOrConst
)

// CtorFieldSpec describes one own property written by a fixed-shape constructor
// in property slot order (slot 0 -> byte offset 0, slot 1 -> byte offset 8, ...).
type CtorFieldSpec struct {
	Atom     qjsbc.AtomID
	SrcKind  CtorFieldSrcKind
	ArgIdx   int
	ConstVal uint64
}

// CtorTemplate describes a statically verified fixed-shape constructor whose
// body only initializes own properties `this.<prop> = <expr>` and returns `this`.
type CtorTemplate struct {
	Fields    []CtorFieldSpec
	PutPCs    []int    // optional bytecode PC of each field's OpPutField (parallel to Fields)
	LiveAtoms []uint32 // optional live QuickJS runtime JSAtoms (parallel to Fields)
	CrossFile bool     // true when CtorFn was decoded from a different qjsbc.File than caller/consumer
}

// SpecCtorTarget describes a monomorphic constructor observed at an
// OpCallConstructor site inside an inlineable callee (such as Vector.add /
// Vector.subtract / Vector.multiplyScalar / Vector.cross), enabling the callee
// to be inlined into its caller with a fast constructor identity guard and
// optional escape-analysis scalar replacement.
type SpecCtorTarget struct {
	ExpectedCtor uint64 // expected NaN-boxed JSValue of the constructor function object
	ProtoEpoch   uint32 // expected rt->proto_epoch
	CtorBC       uint32 // live JSFunctionBytecode* (marked aot_inlined = 1 by C)

	// Optional verified fixed-shape constructor metadata enabling zero-allocation
	// escape analysis & scalar replacement when the constructed object does not
	// escape the caller.
	CtorFn          *qjsbc.Func   // decoded direct constructor or delegated initialize bytecode
	Template        *CtorTemplate // optional pre-extracted template (derived from CtorFn if nil)
	ResultShapeID   uint32        // expected final instance shape_id (0 if matched by atom)
	CtorShapeID     uint32        // expected fn_p->shape->shape_id (guards fn_p.prototype)
	ProtoSlotOffset uint32        // byte offset of `prototype` in fn_p->prop (when CtorShapeID != 0)
	ExpectedProto   uint64        // expected NaN-boxed JSValue of fn_p.prototype

	// Optional delegated constructor (Class.create / this.initialize.apply) guards.
	Delegated       bool
	InitBC          uint32 // live JSFunctionBytecode* of ExpectedInit (marked aot_inlined = 1 by C)
	InitHolder      uint32
	InitSlotOffset  uint32
	ExpectedInit    uint64
	InitShapeID     uint32
	FnProto         uint32
	ApplySlotOffset uint32
	ExpectedApply   uint64
}

const atomApply qjsbc.AtomID = 98 // QuickJS predefined JS_ATOM_apply

// IsDelegatedApplyCtor reports whether fn matches the Prototype.js / ES5
// Class.create() delegated constructor wrapper:
//
//	function() { this.<init>.apply(this, arguments); }
//
// Mirroring qjs_is_delegated_apply_ctor in internal/qjswasm/aot_rt.c, it
// returns the property AtomID of <init> and the bytecode PC of the OpGetField
// instruction so the caller can read the live QuickJS JSAtom from linear memory.
func IsDelegatedApplyCtor(fn *qjsbc.Func) (qjsbc.AtomID, int, bool) {
	if fn == nil || fn.Kind != qjsbc.FuncNormal || fn.IsDerivedCtor {
		return qjsbc.AtomNull, 0, false
	}

	if fn.ArgCount != 0 || fn.VarCount != 2 || fn.VarRefCount != 0 || len(fn.ClosureVars) != 0 {
		return qjsbc.AtomNull, 0, false
	}

	insts := fn.Insts
	if !matchesDelegatedApplyPrologue(insts) || !matchesDelegatedApplyCallTail(insts) {
		return qjsbc.AtomNull, 0, false
	}

	initAtom := insts[5].Atom
	if initAtom == qjsbc.AtomNull || initAtom&qjsbc.AtomTagInt != 0 {
		return qjsbc.AtomNull, 0, false
	}

	return initAtom, insts[5].PC, true
}

func matchesDelegatedApplyPrologue(insts []qjsbc.Inst) bool {
	if len(insts) != 11 && len(insts) != 12 {
		return false
	}

	return insts[0].Op == qjsbc.OpPushThis &&
		insts[1].Op == qjsbc.OpPutLoc && insts[1].A == 0 &&
		insts[2].Op == qjsbc.OpSpecialObject &&
		(insts[2].A == rtabi.SpecialObjectArguments || insts[2].A == rtabi.SpecialObjectMappedArguments) &&
		insts[3].Op == qjsbc.OpPutLoc && insts[3].A == 1 &&
		insts[4].Op == qjsbc.OpGetLoc && insts[4].A == 0 &&
		insts[5].Op == qjsbc.OpGetField
}

func matchesDelegatedApplyCallTail(insts []qjsbc.Inst) bool {
	if insts[6].Op != qjsbc.OpGetField2 || insts[6].Atom != atomApply ||
		insts[7].Op != qjsbc.OpGetLoc || insts[7].A != 0 ||
		insts[8].Op != qjsbc.OpGetLoc || insts[8].A != 1 ||
		insts[9].Op != qjsbc.OpCallMethod || insts[9].A != 2 {
		return false
	}

	tail := 10

	if len(insts) == 12 {
		if insts[10].Op != qjsbc.OpDrop {
			return false
		}

		tail = 11
	}

	return insts[tail].Op == qjsbc.OpReturnUndef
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

	if ct.Delegated && ct.InitBC != 0 && !slices.Contains(prep.ctorBCs, ct.InitBC) {
		prep.ctorBCs = append(prep.ctorBCs, ct.InitBC)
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
