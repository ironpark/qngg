package baseline

import "github.com/ironpark/qngg/aot/internal/rtabi"

// Tier 1.5 constant-shape property access.
//
// A get_field / get_field2 / get_length / put_field site whose Tier 1
// feedback is monomorphic is compiled with a constant guard in front of the
// inline cache:
//
//	block $cmiss
//	  obj is not JS_TAG_OBJECT              -> br $cmiss
//	  obj->shape->shape_id != S             -> br $cmiss
//	  [proto hit: rt->proto_epoch != E      -> br $cmiss]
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
// as the IC entry's own proto_epoch check.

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
func (fc *funcCompiler) emitConstGetFieldFast(fb SpecFieldFeedback, objReadSlot uint32) {
	fc.noteConstField(fc.curInstIdx)
	fc.emitConstShapeGuard(objReadSlot, fb)

	if fb.HolderPtr == 0 {
		fc.c.LocalGet(fc.tmpPtr)
	} else {
		fc.c.LocalGet(fc.fnRT)
		fc.c.Mem(opI32Load, 2, fc.abi.OffRTProtoEpoch)
		fc.c.I32Const(int32(fb.ProtoEpoch))
		fc.c.Op(opI32Ne)
		fc.c.BrIf(0)
		fc.c.I32Const(int32(fb.HolderPtr))
	}

	fc.c.Mem(opI32Load, 2, fc.abi.OffObjProp)
	fc.c.Mem(opI64Load, 3, fb.SlotOffset+fc.abi.OffPropValue)
	fc.c.LocalSet(fc.tmpRes)
}

// emitConstPutFieldFast emits the constant-shape store of the current
// instruction against fb into an open $cmiss block, leaving the replaced
// value in tmpOld (to be freed) and the receiver pointer in tmpPtr.
func (fc *funcCompiler) emitConstPutFieldFast(fb SpecFieldFeedback, objReadSlot, valSlot uint32) {
	fc.noteConstField(fc.curInstIdx)
	fc.emitConstShapeGuard(objReadSlot, fb)

	fc.c.LocalGet(fc.tmpPtr)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjProp)
	fc.c.LocalTee(fc.tmpI1)
	fc.c.Mem(opI64Load, 3, fb.SlotOffset+fc.abi.OffPropValue)
	fc.c.LocalSet(fc.tmpOld)

	fc.c.LocalGet(fc.tmpI1)
	fc.c.LocalGet(valSlot)
	fc.c.Mem(opI64Store, 3, fb.SlotOffset+fc.abi.OffPropValue)
}
