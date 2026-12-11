package baseline

import (
	"slices"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
)

// Tier 1.5 constant-shape property access.
//
// A get_field / get_field2 / get_length / put_field site whose Tier 1
// feedback is monomorphic is compiled with a constant guard in front of the
// inline cache:
//
//	block $cmiss
//	  obj is not JS_TAG_OBJECT              -> br $cmiss
//	  obj->shape->shape_id != S             -> br $cmiss
//	  [proto hit: epoch guard (epoch_cell.go) -> br $cmiss]
//	  load/store *(holder->prop + off)      (holder = obj, or the constant proto)
//	  br $done
//	end
//	<the inline cache and its C slow path, unchanged>
//
// A miss falls into the ordinary IC path, never into a deopt, so a site that
// turns polymorphic after Tier 1.5 compiled it pays one compare more.
//
// Soundness rests on the shape_id invariant the inline caches already rely on
// (aot_rt_abi.c, qjs_live_twin_shape_id): a shape_id names one layout (proto
// pointer, property atoms and flags, in order). Every layout change of a
// live shape (add_shape_property, js_shape_prepare_update for attribute,
// getter/setter and delete changes, prototype changes) gives it a new
// shape_id, ids are never reused for another layout, and once they run out
// new shapes get shape_id 0, which a constant S never equals. The only
// change that keeps the id is qjs_gconst_store clearing QJS_PROP_AOT_WATCH,
// which only relaxes a property that a put IC never cached for writing.
// So shape_id == S implies the property the feedback saw at byte offset off
// is still there with the same flags: an own writable data property for a
// put, a data property for a get. The IC entry recorded those facts when C
// filled it; the constant reuses them. Prototype hits load from the holder
// the feedback saw, which is only valid while rt->proto_epoch is unchanged
// (every prototype layout change and every prototype free bumps it), exactly
// as the IC entry's own proto_epoch check; with an epoch cell, while the cell
// holds the current epoch, which qjs_rt_spec_revalidate stores only after
// redoing the lookup from the live receiver (aot_rt_ops.c, "Epoch cells").

// specConstField returns the feedback that lets the constant-shape path
// compile the property access ci, or false.
func (fc *funcCompiler) specConstField(ci *cfgInst, isPut bool) (SpecFieldFeedback, bool) {
	if fc.spec == nil || ci.icIndex < 0 {
		return SpecFieldFeedback{}, false
	}

	fb, ok := fc.spec.Fields[ci.icIndex]
	if !ok || fb.ShapeID == 0 || fb.ShapeID == 0xFFFFFFFF || fb.ShapeID == rtabi.StringICShapeID {
		return SpecFieldFeedback{}, false
	}

	switch {
	case fb.HolderPtr == 0:
		return fb, true
	case isPut || fb.HolderPtr == 1:
		return SpecFieldFeedback{}, false
	default:
		// A prototype hit: the feedback only records one whose epoch was the
		// live epoch when it was sampled.
		return fb, fb.ProtoEpoch != 0
	}
}

// noteConstField counts a site lowered by the constant-shape path.
func (fc *funcCompiler) noteConstField(instIdx int) {
	if fc.constFieldInsts == nil {
		fc.constFieldInsts = make(map[int]bool)
	}

	fc.constFieldInsts[instIdx] = true
}

// emitConstShapeGuard emits the receiver checks of the constant-shape path
// for objReadSlot against fb, branching to label 0 on a miss and leaving the
// receiver's JSObject* in tmpPtr.
func (fc *funcCompiler) emitConstShapeGuard(objReadSlot uint32, fb SpecFieldFeedback) {
	fc.c.LocalGet(objReadSlot)
	fc.c.U64Const(rtabi.ObjectTagThreshold)
	fc.c.Op(opI64LtU)
	fc.c.BrIf(0)

	fc.c.LocalGet(objReadSlot)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalTee(fc.tmpPtr)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjShape)
	fc.c.Mem(opI32Load, 2, fc.abi.OffShapeID)
	fc.c.I32Const(int32(fb.ShapeID))
	fc.c.Op(opI32Ne)
	fc.c.BrIf(0)
}

// emitConstGetFieldFast emits the constant-shape get path of the current
// instruction against fb into an open $cmiss block: on a hit the property
// value (not yet duplicated) is in tmpRes and the receiver pointer in tmpPtr.
func (fc *funcCompiler) emitConstGetFieldFast(fb SpecFieldFeedback, objReadSlot uint32, borrowed bool) {
	fc.noteConstField(fc.curInstIdx)
	fc.emitConstReceiverGuard(objReadSlot, borrowed, fb)

	if fb.HolderPtr == 0 {
		fc.c.LocalGet(fc.tmpPtr)
	} else {
		// The epoch cell revalidates the lookup from this receiver (whose
		// shape the guard above compared) when the epoch moves, so one
		// unrelated prototype change does not fail the site forever.
		// get_length names no atom in the bytecode for revalidation to read.
		// (Its feedback is own-only today, in LengthFields, so it never
		// reaches this path; the check keeps that from becoming unsound.)
		ci := &fc.cfg.insts[fc.curInstIdx]

		cell := fb.EpochCell
		if ci.inst.Op != qjsbc.OpGetField && ci.inst.Op != qjsbc.OpGetField2 {
			cell = 0
		}

		fc.emitEpochGuard(protoLookupGuard(cell, fb.ProtoEpoch, objReadSlot, 0, ci.inst.PC, fb.HolderPtr, fb.SlotOffset), 0)
		fc.c.I32Const(int32(fb.HolderPtr))
	}

	fc.c.Mem(opI32Load, 2, fc.abi.OffObjProp)
	fc.c.Mem(opI64Load, 3, fb.SlotOffset+fc.abi.OffPropValue)
	fc.c.LocalSet(fc.tmpRes)
}

// emitConstPutFieldFast emits the constant-shape store of the current
// instruction against fb into an open $cmiss block, leaving the replaced
// value in tmpOld (to be freed) and the receiver pointer in tmpPtr.
func (fc *funcCompiler) emitConstPutFieldFast(fb SpecFieldFeedback, objReadSlot, valSlot uint32, borrowed bool) {
	fc.noteConstField(fc.curInstIdx)
	fc.emitConstReceiverGuard(objReadSlot, borrowed, fb)

	fc.c.LocalGet(fc.tmpPtr)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjProp)
	fc.c.LocalTee(fc.tmpI1)
	fc.c.Mem(opI64Load, 3, fb.SlotOffset+fc.abi.OffPropValue)
	fc.c.LocalSet(fc.tmpOld)

	fc.c.LocalGet(fc.tmpI1)
	fc.c.LocalGet(valSlot)
	fc.c.Mem(opI64Store, 3, fb.SlotOffset+fc.abi.OffPropValue)
}

// Reusing a shape check within a basic block.
//
// When a constant-shape site's receiver is a borrowed local, argument or
// `this` (fc.borrowedObj: the value lives in a Wasm local that holds a
// reference, so the object stays alive and keeps its address), the check
// records a fact "receiver local R had shape_id S" together with an i32 flag
// local that is 1 exactly when the check passed. A later constant-shape site
// in the same block with the same receiver local and the same S tests the
// flag instead of loading the shape again. The flag is what keeps this sound
// across the generic paths: a site that misses runs the inline cache, whose
// C slow path may run a getter, setter or proxy trap that changes any shape,
// so every such slow path first zeroes the flags of all live facts
// (emitClearShapeFacts). A fact therefore always means "flag == 1 implies
// the receiver still has shape S".
//
// Facts are compile-time state of the block being emitted. They are dropped
// at the start of every block (a block can be entered from several paths),
// a fact on a local is dropped when that local is written, and all facts are
// dropped after any instruction that is not known to leave every shape alone
// (shapeFactSafeOp). Proto hits still check rt->proto_epoch every time: any
// refcount drop can free a prototype and bump it.

// maxShapeFacts bounds the facts of a block, and so the flag clears every
// slow path emits.
const maxShapeFacts = 4

type shapeFact struct {
	reg     uint32 // receiver Wasm local
	shapeID uint32
	flag    uint32 // i32 local: 1 iff the last check of reg against shapeID passed
}

// shapeFactState is the per-function state of shape check reuse.
type shapeFactState struct {
	shapeFacts     []shapeFact
	shapeFlagOf    map[uint32]uint32 // receiver local -> its flag local
	shapeCovered   bool              // the current instruction cleared the flags on its slow path
	shapeReuseInst map[int]bool      // instructions that tested a flag instead of the shape
}

func (fc *funcCompiler) shapeReuseOn() bool {
	return fc.spec != nil && !fc.deoptStressOn()
}

// emitConstReceiverGuard emits the constant-shape receiver check of the
// current instruction against fb (branching to label 0 on a miss, leaving
// the JSObject* in tmpPtr), reusing an earlier check of the same borrowed
// receiver local in this block when a fact allows it.
func (fc *funcCompiler) emitConstReceiverGuard(objReadSlot uint32, borrowed bool, fb SpecFieldFeedback) {
	if !borrowed || !fc.shapeReuseOn() {
		fc.emitConstShapeGuard(objReadSlot, fb)

		return
	}

	reg := fc.borrowedObj

	for _, f := range fc.shapeFacts {
		if f.reg == reg && f.shapeID == fb.ShapeID {
			if fc.shapeReuseInst == nil {
				fc.shapeReuseInst = make(map[int]bool)
			}

			fc.shapeReuseInst[fc.curInstIdx] = true
			fc.c.LocalGet(f.flag)
			fc.c.Op(opI32Eqz)
			fc.c.BrIf(0)
			fc.c.LocalGet(objReadSlot)
			fc.c.Op(opI32WrapI64)
			fc.c.LocalSet(fc.tmpPtr)

			return
		}
	}

	fc.dropShapeFactsOf(reg)

	if len(fc.shapeFacts) >= maxShapeFacts {
		fc.emitConstShapeGuard(objReadSlot, fb)

		return
	}

	if fc.shapeFlagOf == nil {
		fc.shapeFlagOf = make(map[uint32]uint32)
	}

	flag, ok := fc.shapeFlagOf[reg]
	if !ok {
		flag = fc.allocLocal(tI32)
		fc.shapeFlagOf[reg] = flag
	}

	fc.c.I32Const(0)
	fc.c.LocalSet(flag)
	fc.emitConstShapeGuard(objReadSlot, fb)
	fc.c.I32Const(1)
	fc.c.LocalSet(flag)

	fc.shapeFacts = append(fc.shapeFacts, shapeFact{reg: reg, shapeID: fb.ShapeID, flag: flag})
}

// emitClearShapeFacts zeroes the flags of all live facts. Every path of a
// property access that can run JavaScript calls it first, and an access
// whose slow path does so may sit between a check and its reuse.
func (fc *funcCompiler) emitClearShapeFacts() {
	fc.shapeCovered = true

	for _, f := range fc.shapeFacts {
		fc.c.I32Const(0)
		fc.c.LocalSet(f.flag)
	}
}

func (fc *funcCompiler) dropShapeFactsOf(reg uint32) {
	fc.shapeFacts = slices.DeleteFunc(fc.shapeFacts, func(f shapeFact) bool { return f.reg == reg })
}

// shapeFactsBeforeInst drops all facts at the start of a block.
func (fc *funcCompiler) shapeFactsBeforeInst(b *cfgBlock, i int) {
	fc.shapeCovered = false

	if i == b.start {
		fc.shapeFacts = fc.shapeFacts[:0]
	}
}

// shapeFactsAfterInst updates the facts after instruction ci was emitted.
func (fc *funcCompiler) shapeFactsAfterInst(ci *cfgInst) {
	if len(fc.shapeFacts) == 0 {
		return
	}

	switch ci.inst.Op {
	case qjsbc.OpGetField, qjsbc.OpGetField2, qjsbc.OpGetLength, qjsbc.OpPutField:
		// Safe only if every path that can run JS cleared the flags, which
		// emitGetFieldIC and emitPutField do; other lowerings (loop
		// versions, deferred inline lookups, the IC-less C call) do not.
		if !fc.shapeCovered {
			fc.shapeFacts = fc.shapeFacts[:0]
		}

		return
	}

	if isArg, idx, ok := localWriteOf(ci.inst); ok {
		if reg, ok := fc.localRegOf(isArg, idx); ok {
			fc.dropShapeFactsOf(reg)
		} else {
			fc.shapeFacts = fc.shapeFacts[:0]
		}

		return
	}

	if !fc.shapeFactSafeOp(ci) {
		fc.shapeFacts = fc.shapeFacts[:0]
	}
}

// localWriteOf reports the local or argument a plain store writes.
// inc_loc, dec_loc and add_loc are not plain stores (they convert their
// operand, which can run valueOf) and stay shape-clobbering.
func localWriteOf(in qjsbc.Inst) (isArg bool, idx int, ok bool) {
	switch in.Op {
	case qjsbc.OpPutLoc, qjsbc.OpSetLoc, qjsbc.OpPutLocCheck, qjsbc.OpPutLocCheckInit,
		qjsbc.OpSetLocUninitialized:
		return false, int(in.A), true
	case qjsbc.OpPutArg, qjsbc.OpSetArg:
		return true, int(in.A), true
	default:
		return false, 0, false
	}
}

// localRegOf returns the boxed Wasm local of a local variable or argument,
// the receiver register a borrowed load reads.
func (fc *funcCompiler) localRegOf(isArg bool, idx int) (uint32, bool) {
	if isArg {
		if idx < 0 || idx >= len(fc.argLocal) {
			return 0, false
		}

		return fc.argLocal[idx], true
	}

	if idx < 0 || idx >= len(fc.varLocal) {
		return 0, false
	}

	return fc.varLocal[idx], true
}

// shapeFactSafeOp reports whether ci can neither run JavaScript nor change
// any object's layout, so shape facts survive it. Everything not listed is
// shape-clobbering: calls (and inlined calls), constructors, property
// definitions and deletes, element accesses (getters, proxies, named keys),
// prototype changes, iteration, closures over the receiver, and any
// conversion of an operand that may be an object.
func (fc *funcCompiler) shapeFactSafeOp(ci *cfgInst) bool {
	switch ci.inst.Op {
	case qjsbc.OpPushI32, qjsbc.OpPushConst, qjsbc.OpPushAtomValue, qjsbc.OpPushThis,
		qjsbc.OpPushFalse, qjsbc.OpPushTrue, qjsbc.OpUndefined, qjsbc.OpNull,
		qjsbc.OpPushEmptyString, qjsbc.OpPushBigintI32,
		qjsbc.OpGetLoc, qjsbc.OpGetArg, qjsbc.OpGetLocCheck, qjsbc.OpGetLoc0Loc1,
		qjsbc.OpDrop, qjsbc.OpNip, qjsbc.OpNip1, qjsbc.OpDup, qjsbc.OpDup1, qjsbc.OpDup2, qjsbc.OpDup3,
		qjsbc.OpInsert2, qjsbc.OpInsert3, qjsbc.OpInsert4, qjsbc.OpPerm3, qjsbc.OpPerm4, qjsbc.OpPerm5,
		qjsbc.OpSwap, qjsbc.OpSwap2, qjsbc.OpRot3l, qjsbc.OpRot3r, qjsbc.OpRot4l, qjsbc.OpRot5l,
		qjsbc.OpTypeof, qjsbc.OpTypeofIsUndefined, qjsbc.OpTypeofIsFunction,
		qjsbc.OpIsUndefined, qjsbc.OpIsNull, qjsbc.OpIsUndefinedOrNull,
		qjsbc.OpLnot, qjsbc.OpStrictEq, qjsbc.OpStrictNeq, qjsbc.OpNop:
		// Pure stack and local traffic, typeof, ToBoolean and strict
		// equality never run JS. Dropping a reference can free an object,
		// but never one a fact names (its local holds a reference), and
		// freeing never changes a live object's layout.
		return true
	case qjsbc.OpAdd, qjsbc.OpSub, qjsbc.OpMul, qjsbc.OpDiv, qjsbc.OpMod, qjsbc.OpPow,
		qjsbc.OpShl, qjsbc.OpSar, qjsbc.OpShr, qjsbc.OpAnd, qjsbc.OpOr, qjsbc.OpXor,
		qjsbc.OpLt, qjsbc.OpLte, qjsbc.OpGt, qjsbc.OpGte, qjsbc.OpEq, qjsbc.OpNeq:
		// ToPrimitive of an object runs valueOf/toString/@@toPrimitive.
		return fc.operandsNonRC(ci, 2)
	case qjsbc.OpNeg, qjsbc.OpPlus, qjsbc.OpNot, qjsbc.OpInc, qjsbc.OpDec,
		qjsbc.OpPostInc, qjsbc.OpPostDec:
		return fc.operandsNonRC(ci, 1)
	default:
		return false
	}
}

// operandsNonRC reports whether the top n stack operands of ci are known to
// be primitives other than strings, symbols and BigInts, whose conversions
// never run JavaScript.
func (fc *funcCompiler) operandsNonRC(ci *cfgInst, n int) bool {
	if ci.depth < n || ci.depth > len(fc.curInTypes) {
		return false
	}

	for d := ci.depth - n; d < ci.depth; d++ {
		if !fc.curInTypes[d].isNonRC() {
			return false
		}
	}

	return true
}
