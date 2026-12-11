package baseline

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

// emitInlineCtorGuards checks constructor identity, new.target, rt->proto_epoch,
// and (when fullVirtual is true) optional prototype and delegated initializer
// guards matching qjs_ctor_cache_hit in aot_rt.c.
func (fc *funcCompiler) emitInlineCtorGuards(
	ct SpecCtorTarget,
	ctorReg, newTargetReg uint32,
	bailDepth uint32,
	fullVirtual bool,
) {
	// Guard: ctor == ExpectedCtor && new.target == ExpectedCtor.
	fc.c.localGet(ctorReg)
	fc.c.u64Const(ct.ExpectedCtor)
	fc.c.op(opI64Ne)
	fc.c.localGet(newTargetReg)
	fc.c.u64Const(ct.ExpectedCtor)
	fc.c.op(opI64Ne)
	fc.c.op(opI32Or)
	fc.c.brIf(bailDepth)

	// Guard: rt->proto_epoch == ProtoEpoch.
	fc.c.localGet(fc.fnRT)
	fc.c.mem(opI32Load, 2, fc.abi.OffRTProtoEpoch)
	fc.c.i32Const(int32(ct.ProtoEpoch))
	fc.c.op(opI32Ne)
	fc.c.brIf(bailDepth)

	if !fullVirtual {
		return
	}

	// Guard: fn_p->shape->shape_id == CtorShapeID && *(fn_p->prop + ProtoSlotOffset) == ExpectedProto.
	if ct.CtorShapeID != 0 {
		fc.c.localGet(ctorReg)
		fc.c.op(opI32WrapI64)
		fc.c.localTee(fc.tmpPtr)
		fc.c.mem(opI32Load, 2, fc.abi.OffObjShape)
		fc.c.mem(opI32Load, 2, fc.abi.OffShapeID)
		fc.c.i32Const(int32(ct.CtorShapeID))
		fc.c.op(opI32Ne)
		fc.c.brIf(bailDepth)

		fc.c.localGet(fc.tmpPtr)
		fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
		fc.c.mem(opI64Load, 3, ct.ProtoSlotOffset+fc.abi.OffPropValue)
		fc.c.u64Const(ct.ExpectedProto)
		fc.c.op(opI64Ne)
		fc.c.brIf(bailDepth)
	}

	// Guard delegated Class.create() invariants:
	// *(InitHolder->prop + InitSlotOffset) == ExpectedInit,
	// init_p->shape->shape_id == InitShapeID,
	// *(FnProto->prop + ApplySlotOffset) == ExpectedApply.
	if ct.Delegated {
		fc.c.i32Const(int32(ct.InitHolder))
		fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
		fc.c.mem(opI64Load, 3, ct.InitSlotOffset+fc.abi.OffPropValue)
		fc.c.localTee(fc.tmpA)
		fc.c.u64Const(ct.ExpectedInit)
		fc.c.op(opI64Ne)
		fc.c.brIf(bailDepth)

		if ct.InitShapeID != 0 {
			fc.c.localGet(fc.tmpA)
			fc.c.op(opI32WrapI64)
			fc.c.mem(opI32Load, 2, fc.abi.OffObjShape)
			fc.c.mem(opI32Load, 2, fc.abi.OffShapeID)
			fc.c.i32Const(int32(ct.InitShapeID))
			fc.c.op(opI32Ne)
			fc.c.brIf(bailDepth)
		}

		fc.c.i32Const(int32(ct.FnProto))
		fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
		fc.c.mem(opI64Load, 3, ct.ApplySlotOffset+fc.abi.OffPropValue)
		fc.c.u64Const(ct.ExpectedApply)
		fc.c.op(opI64Ne)
		fc.c.brIf(bailDepth)
	}
}

// emitInlineCallCtor lowers a guarded OpCallConstructor inside an inlined
// callee. When the callee is executing in virtual-producer mode (scalar
// replacement), it bypasses qjs_rt_call_ctor completely and writes field values
// straight into the virtual object's per-field Wasm locals. Otherwise it
// invokes qjs_rt_call_ctor in direct-fill-only mode and aborts cleanly to
// $inline_abort on any guard miss or decline.
func (em *inlineEmitter) emitInlineCallCtor(ci *cfgInst) {
	fc := em.fc
	d := ci.depth
	s := em.stack
	argc := int(ci.inst.A)
	base := d - argc - 2
	abort := em.frameDepth(ctrlInlineAbort, -1)
	ct := em.prep.target.CalleeFeedback.Ctors[em.curInstIdx]

	// Box any unboxed f64 constructor arguments before guarding/calling.
	for k := base; k < d; k++ {
		em.ensureSlotBoxed(k)
	}

	// Virtual-object scalar replacement fast path: ZERO C allocation calls!
	if em.vobjOut != nil && em.curInstIdx == em.vobjOut.prod.ctorInstIdx {
		em.emitVirtualCallCtor(ci, ct, base, argc, abort)

		return
	}

	fc.emitInlineCtorGuards(ct, s[base], s[base+1], abort, false)

	// Invoke qjs_rt_call_ctor in direct-fill-only mode: borrows operands and
	// returns JS_UNINITIALIZED on any non-direct-fill decline; consumes
	// s[base..d) only on direct-fill hit (or OOM JS_EXCEPTION).
	fc.emitUpdateCurPC()
	fc.mod.useRT(rtabi.CallCtor)

	if argc == 0 {
		fc.c.localGet(paramCtx)
		fc.c.localGet(s[base])
		fc.c.localGet(s[base+1])
		fc.c.i32Const(ctorDirectFillOnlyFlag)
		fc.c.i32Const(0)
		fc.c.callRT(rtabi.CallCtor)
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
		fc.c.callRT(rtabi.CallCtor)
		fc.c.localSet(fc.tmpRes)
		fc.emitRestoreTempSP()
	}

	// Decline -> s[base..d) were NOT consumed; $inline_abort frees them cleanly.
	fc.c.localGet(fc.tmpRes)
	fc.c.u64Const(rtabi.JSUninitialized)
	fc.c.op(opI64Eq)
	fc.c.brIf(abort)

	// Direct-fill executed -> qjs_rt_call_ctor consumed s[base..d).
	for k := base; k < d; k++ {
		em.clearSlot(s[k])
	}

	// Propagate OOM exceptions cleanly out to the caller's handler.
	fc.c.localGet(fc.tmpRes)
	fc.c.u64Const(rtabi.JSException)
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

	// If this constructor creates a tracked fresh-object local (e.g. Color.add:
	// `var result = new Color(0,0,0); result.red = ...;`), verify its shape ONCE
	// and cache result->prop in freshProp so subsequent PutFields emit zero
	// tag/shape checks and zero prop pointer reloads.
	if em.prep.freshObj != nil && em.curInstIdx == em.prep.freshObj.ctorInstIdx {
		abortAfter := em.frameDepth(ctrlInlineAbort, -1)

		fc.c.localGet(s[base])
		fc.c.u64Const(rtabi.ObjectTagThreshold)
		fc.c.op(opI64LtU)
		fc.c.brIf(abortAfter)

		fc.c.localGet(s[base])
		fc.c.op(opI32WrapI64)
		fc.c.localTee(fc.tmpPtr)
		fc.c.mem(opI32Load, 2, fc.abi.OffObjShape)
		fc.c.mem(opI32Load, 2, fc.abi.OffShapeID)
		fc.c.i32Const(int32(em.prep.freshObj.shapeID))
		fc.c.op(opI32Ne)
		fc.c.brIf(abortAfter)

		fc.c.localGet(fc.tmpPtr)
		fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
		fc.c.localSet(em.freshProp)
	}
}
