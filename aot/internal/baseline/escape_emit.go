package baseline

import (
	"slices"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
)

// ============================================================================
// Virtual Object Codegen (Emitter Helpers)
// ============================================================================

// emitVirtualCallCtor initializes the virtual object's per-field Wasm locals
// directly from the constructor template without invoking qjs_rt_call_ctor.
func (em *inlineEmitter) emitVirtualCallCtor(
	ci *cfgInst,
	ct SpecCtorTarget,
	base, argc int,
	abort uint32,
) {
	fc := em.fc
	s := em.stack
	d := ci.depth
	vobj := em.vobjOut
	tmpl := vobj.prod.template
	fields := fc.inlinePool.vobjFields[vobj.id]

	// 1. Run full constructor + proto_epoch + prototype + delegated guards BEFORE
	// modifying any virtual field locals so any guard miss aborts cleanly.
	fc.emitInlineCtorGuards(ct, s[base], s[base+1], abort, true)

	// 2. Pre-check truthiness of any CtorFieldArgOrConst arguments BEFORE
	// consuming stack slots, so bailout on string/symbol/BigInt is leak-free.
	for _, f := range tmpl.Fields {
		if f.SrcKind == CtorFieldArgOrConst && f.ArgIdx < argc {
			em.emitToBoolInline(s[base+2+f.ArgIdx])
			fc.c.op(opDrop)
		}
	}

	// 3. Populate virtual fields from template.
	argTotalUses := make([]int, argc)
	for _, f := range tmpl.Fields {
		if (f.SrcKind == CtorFieldArg || f.SrcKind == CtorFieldArgOrConst) && f.ArgIdx < argc {
			argTotalUses[f.ArgIdx]++
		}
	}

	argConsumed := make([]bool, argc)

	for fi, f := range tmpl.Fields {
		em.emitVirtualCtorFieldInit(f, fields[fi], base, argc, argTotalUses, argConsumed)
	}

	// 4. Free ctor, new.target, and any non-consumed constructor arguments; clear s[base..d).
	fc.emitFreeIfRC(s[base])
	fc.emitFreeIfRC(s[base+1])

	for i := range argc {
		if !argConsumed[i] {
			fc.emitFreeIfRC(s[base+2+i])
		}
	}

	for k := base; k < d; k++ {
		em.clearSlot(s[k])
	}

	// Mark the virtual object slot with non-RC JSUndefined (value lives in vobjFields).
	fc.c.u64Const(rtabi.JSUndefined)
	fc.c.localSet(s[base])
}

func (em *inlineEmitter) emitVirtualCtorFieldInit(
	f CtorFieldSpec,
	fieldLocal uint32,
	base, argc int,
	argTotalUses []int,
	argConsumed []bool,
) {
	fc := em.fc
	s := em.stack

	switch f.SrcKind {
	case CtorFieldConst:
		fc.c.u64Const(f.ConstVal)
		fc.c.localSet(fieldLocal)
	case CtorFieldArg:
		if f.ArgIdx >= argc {
			fc.c.u64Const(rtabi.JSUndefined)
			fc.c.localSet(fieldLocal)

			return
		}

		argSlot := s[base+2+f.ArgIdx]
		fc.c.localGet(argSlot)
		fc.c.localSet(fieldLocal)

		if argTotalUses[f.ArgIdx] == 1 {
			argConsumed[f.ArgIdx] = true
		} else {
			fc.emitDupIfRC(fieldLocal)
		}
	case CtorFieldArgOrConst:
		if f.ArgIdx >= argc {
			fc.c.u64Const(f.ConstVal)
			fc.c.localSet(fieldLocal)

			return
		}

		argSlot := s[base+2+f.ArgIdx]
		em.emitToBoolInline(argSlot)
		fc.c.ifOpen(tI64)
		fc.c.localGet(argSlot)

		if argTotalUses[f.ArgIdx] > 1 {
			fc.c.localTee(fc.tmpA)
			fc.emitDupIfRC(fc.tmpA)
			fc.c.localGet(fc.tmpA)
		}

		fc.c.elseOp()

		if argTotalUses[f.ArgIdx] == 1 {
			fc.emitFreeIfRC(argSlot)
		}

		fc.c.u64Const(f.ConstVal)
		fc.c.end()
		fc.c.localSet(fieldLocal)

		if argTotalUses[f.ArgIdx] == 1 {
			argConsumed[f.ArgIdx] = true
		}
	}
}

// heldVirtualProto returns the prototype that a virtual object produced by
// prod holds a reference to while it is live, or 0 if it holds none.
//
// The object the virtual one stands for got its prototype when the producer
// ran, and keeps it whatever happens to the constructor afterwards: code that
// runs before a consumer bails out may assign the constructor's prototype
// property, add a setter to the prototype chain, or drop the last other
// reference to the prototype. Such an object is therefore materialized from
// this prototype and its field values (emitMaterializeVirtualObjFromProto),
// never by running the constructor again, and the reference keeps the
// prototype alive until then. The producer's guards check the constructor's
// prototype property against ExpectedProto only when CtorShapeID is set, and
// the fields are defined by their live atoms.
func heldVirtualProto(prod *virtualProducer) uint64 {
	if prod == nil || prod.template == nil {
		return 0
	}

	ct := &prod.ctorTarget
	if ct.CtorShapeID == 0 || ct.ExpectedProto < rtabi.ObjectTagThreshold {
		return 0
	}

	tmpl := prod.template
	if len(tmpl.LiveAtoms) != len(tmpl.Fields) || slices.Contains(tmpl.LiveAtoms, 0) {
		return 0
	}

	return ct.ExpectedProto
}

func (fc *funcCompiler) vobjHeldProto(id int) uint64 {
	if id < len(fc.inlinePool.vobjProto) {
		return fc.inlinePool.vobjProto[id]
	}

	return 0
}

// emitDupVirtualProto takes the reference virtual object id holds on its
// prototype, if it holds one. The producer's guards have just checked that
// the constructor's prototype property holds it, so it is alive.
func (fc *funcCompiler) emitDupVirtualProto(id int) {
	proto := fc.vobjHeldProto(id)
	if proto == 0 {
		return
	}

	fc.c.u64Const(proto)
	fc.c.localSet(fc.inlinePool.protoTmp)
	fc.emitDupIfRC(fc.inlinePool.protoTmp)
}

// emitReleaseVirtualProto drops the reference virtual object id holds on its
// prototype if the object is live, and marks it dead.
func (fc *funcCompiler) emitReleaseVirtualProto(id int) {
	proto := fc.vobjHeldProto(id)
	if proto == 0 {
		return
	}

	fc.c.localGet(fc.inlinePool.vobjLive[id])
	fc.c.ifOpen(tVoid)
	fc.c.u64Const(proto)
	fc.c.localSet(fc.inlinePool.protoTmp)
	fc.emitFreeIfRC(fc.inlinePool.protoTmp)
	fc.c.i32Const(0)
	fc.c.localSet(fc.inlinePool.vobjLive[id])
	fc.c.end()
}

// emitReleaseLiveVirtualProtos drops the prototype references of the virtual
// objects still live when the function exits: after an exception thrown
// between a producer and its last consumer.
func (fc *funcCompiler) emitReleaseLiveVirtualProtos() {
	for id := range fc.inlinePool.vobjProto {
		fc.emitReleaseVirtualProto(id)
	}
}

// emitFreeVirtualObjFields frees all refcounted values held in vobjID's field
// locals and resets them to JSUndefined plus vobjLive[vobjID] = 0.
func (fc *funcCompiler) emitFreeVirtualObjFields(vobj *virtualObjSpec) {
	fields := fc.inlinePool.vobjFields[vobj.id]

	fc.emitReleaseVirtualProto(vobj.id)

	if !vobj.prod.allFieldsNum {
		for i := range len(vobj.prod.template.Fields) {
			fc.emitFreeIfRC(fields[i])
			fc.c.u64Const(rtabi.JSUndefined)
			fc.c.localSet(fields[i])
		}
	}

	fc.c.i32Const(0)
	fc.c.localSet(fc.inlinePool.vobjLive[vobj.id])
}

// emitMaterializeVirtualObj constructs a real heap JSObject from vobj's live
// virtual fields via qjs_rt_call_ctor (on cold bailout paths only), leaving
// the owned JSObject in fc.tmpRes and resetting vobjLive[vobj.id] = 0.
func (fc *funcCompiler) emitMaterializeVirtualObj(
	vobj *virtualObjSpec,
	unwindDepth int,
	catches []catchFrame,
) {
	if proto := fc.vobjHeldProto(vobj.id); proto != 0 {
		fc.emitMaterializeVirtualObjFromProto(vobj, proto, unwindDepth, catches)

		return
	}

	if !canDirectCtorArgMaterialize(vobj.prod) {
		fc.emitMaterializeVirtualObjPatch(vobj, unwindDepth, catches)

		return
	}

	ct := vobj.prod.ctorTarget
	tmpl := vobj.prod.template
	fields := fc.inlinePool.vobjFields[vobj.id]
	argc := len(tmpl.Fields)

	fc.emitUpdateCurPC()
	fc.mod.useRT(rtabi.CallCtor)

	// Pass ExpectedCtor as owned (dup) + new.target as owned (dup) + fields as owned args.
	fc.c.u64Const(ct.ExpectedCtor)
	fc.c.localSet(fc.tmpA)
	fc.emitDupIfRC(fc.tmpA)
	fc.emitDupIfRC(fc.tmpA)

	if argc == 0 {
		fc.c.localGet(paramCtx)
		fc.c.localGet(fc.tmpA)
		fc.c.localGet(fc.tmpA)
		fc.c.i32Const(0)
		fc.c.i32Const(0)
		fc.c.callRT(rtabi.CallCtor)
		fc.c.localSet(fc.tmpRes)
	} else {
		fc.emitAllocTempSP(argc)

		for i := range argc {
			fc.c.localGet(fc.tmpPtr)
			fc.c.localGet(fields[i])
			fc.c.mem(opI64Store, 3, uint32(i)*8)
			fc.c.u64Const(rtabi.JSUndefined)
			fc.c.localSet(fields[i])
		}

		fc.c.localGet(paramCtx)
		fc.c.localGet(fc.tmpA)
		fc.c.localGet(fc.tmpA)
		fc.c.i32Const(int32(argc))
		fc.c.localGet(fc.tmpPtr)
		fc.c.callRT(rtabi.CallCtor)
		fc.c.localSet(fc.tmpRes)
		fc.emitRestoreTempSP()
	}

	fc.c.i32Const(0)
	fc.c.localSet(fc.inlinePool.vobjLive[vobj.id])

	fc.emitCheckException(fc.tmpRes, unwindDepth, catches)
}

// emitMaterializeVirtualObjFromProto materializes live virtual object vobj as
// a plain object with prototype proto, which it holds a reference to (see
// heldVirtualProto), and an own data property per field with its current
// value, defined in the constructor's order so that the object gets the
// constructor's shape. It runs no JS code: no constructor, no setter. It
// leaves the owned object in fc.tmpRes and vobjLive[vobj.id] = 0.
func (fc *funcCompiler) emitMaterializeVirtualObjFromProto(
	vobj *virtualObjSpec,
	proto uint64,
	unwindDepth int,
	catches []catchFrame,
) {
	tmpl := vobj.prod.template
	fields := fc.inlinePool.vobjFields[vobj.id]
	nFields := len(tmpl.Fields)

	fc.emitUpdateCurPC()
	fc.mod.useRT(rtabi.NewObjectProto)
	fc.mod.useRT(rtabi.DefineField)

	fc.c.localGet(paramCtx)
	fc.c.u64Const(proto)
	fc.c.callRT(rtabi.NewObjectProto)
	fc.c.localSet(fc.tmpRes)

	// The object holds its own reference to proto now (or was not made).
	fc.emitReleaseVirtualProto(vobj.id)

	fc.c.localGet(fc.tmpRes)
	fc.c.u64Const(rtabi.JSException)
	fc.c.op(opI64Eq)
	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.emitFreeVirtualObjFields(vobj)
	fc.emitOnException(unwindDepth, catches)
	fc.popFrame()
	fc.c.end()

	for i := range nFields {
		fc.c.localGet(paramCtx)
		fc.c.localGet(fc.tmpRes)
		fc.c.i32Const(int32(tmpl.LiveAtoms[i]))
		fc.c.localGet(fields[i])
		fc.c.callRT(rtabi.DefineField)
		fc.c.localSet(fc.tmpI0)

		fc.c.u64Const(rtabi.JSUndefined)
		fc.c.localSet(fields[i])

		fc.c.localGet(fc.tmpI0)
		fc.c.i32Const(0)
		fc.c.op(opI32LtS)
		fc.c.ifOpen(tVoid)
		fc.pushFrame(ctrlIf, -1)

		if !vobj.prod.allFieldsNum {
			for j := i + 1; j < nFields; j++ {
				fc.emitFreeIfRC(fields[j])
				fc.c.u64Const(rtabi.JSUndefined)
				fc.c.localSet(fields[j])
			}
		}

		fc.emitFreeIfRC(fc.tmpRes)
		fc.c.u64Const(rtabi.JSException)
		fc.c.localSet(fc.tmpRes)
		fc.emitOnException(unwindDepth, catches)
		fc.popFrame()
		fc.c.end()
	}
}

// emitMaterializeVirtualObjPatch materializes a virtual object whose
// constructor applies falsy defaults (such as Color.initialize or RayTrace's
// Vector `x ? x : 0`) by allocating a fresh instance via zero-arg
// qjs_rt_call_ctor and writing the exact current field values directly into
// its own property slots when the instance has the expected resultShapeID, or
// via qjs_rt_put_field_ic otherwise (no known result shape, or the
// constructor's shape changed before bailout). This preserves values such as
// NaN / -0 / false that a consumer stored and the constructor would coerce.
func (fc *funcCompiler) emitMaterializeVirtualObjPatch(
	vobj *virtualObjSpec,
	unwindDepth int,
	catches []catchFrame,
) {
	ct := vobj.prod.ctorTarget
	tmpl := vobj.prod.template
	fields := fc.inlinePool.vobjFields[vobj.id]
	nFields := len(tmpl.Fields)

	fc.emitUpdateCurPC()
	fc.mod.useRT(rtabi.CallCtor)
	fc.mod.useRT(rtabi.PutFieldIC)
	fc.mod.needMemory = true

	fc.c.u64Const(ct.ExpectedCtor)
	fc.c.localSet(fc.tmpA)
	fc.emitDupIfRC(fc.tmpA)
	fc.emitDupIfRC(fc.tmpA)

	fc.c.localGet(paramCtx)
	fc.c.localGet(fc.tmpA)
	fc.c.localGet(fc.tmpA)
	fc.c.i32Const(0)
	fc.c.i32Const(0)
	fc.c.callRT(rtabi.CallCtor)
	fc.c.localSet(fc.tmpRes)

	// On OOM/exception from zero-arg ctor, free remaining virtual fields first.
	fc.c.localGet(fc.tmpRes)
	fc.c.u64Const(rtabi.JSException)
	fc.c.op(opI64Eq)
	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.emitFreeVirtualObjFields(vobj)
	fc.emitOnException(unwindDepth, catches)
	fc.popFrame()
	fc.c.end()

	fc.c.i32Const(0)
	fc.c.localSet(fc.inlinePool.vobjLive[vobj.id])

	if vobj.prod.resultShapeID == 0 {
		fc.emitMaterializePutFields(vobj, unwindDepth, catches)

		return
	}

	// Fast path: returned object has exact expected ResultShapeID -> overwrite
	// prop[0..nFields-1] in place, preserving -0.0 / NaN / arbitrary values.
	fc.c.localGet(fc.tmpRes)
	fc.c.u64Const(rtabi.ObjectTagThreshold)
	fc.c.op(opI64GeU)
	fc.c.ifOpen(tI32)
	fc.c.localGet(fc.tmpRes)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjShape)
	fc.c.mem(opI32Load, 2, fc.abi.OffShapeID)
	fc.c.i32Const(int32(vobj.prod.resultShapeID))
	fc.c.op(opI32Eq)
	fc.c.elseOp()
	fc.c.i32Const(0)
	fc.c.end()

	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)

	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
	fc.c.localSet(fc.tmpPtr)

	for i := range nFields {
		off := uint32(i)*8 + fc.abi.OffPropValue
		fc.c.localGet(fc.tmpPtr)
		fc.c.mem(opI64Load, 3, off)
		fc.c.localSet(fc.tmpOld)

		fc.c.localGet(fc.tmpPtr)
		fc.c.localGet(fields[i])
		fc.c.mem(opI64Store, 3, off)
		fc.c.u64Const(rtabi.JSUndefined)
		fc.c.localSet(fields[i])

		fc.emitFreeIfRC(fc.tmpOld)
	}

	fc.c.elseOp()

	// Cold fallback: shape differed (ctor/proto mutated between producer and
	// bailout).
	fc.emitMaterializePutFields(vobj, unwindDepth, catches)

	fc.popFrame()
	fc.c.end()
}

// emitMaterializePutFields assigns every virtual field of vobj to the freshly
// constructed instance in fc.tmpRes through qjs_rt_put_field_ic (ic = 0),
// consuming the field locals. On exception it frees the remaining fields and
// the instance before unwinding.
func (fc *funcCompiler) emitMaterializePutFields(
	vobj *virtualObjSpec,
	unwindDepth int,
	catches []catchFrame,
) {
	tmpl := vobj.prod.template
	fields := fc.inlinePool.vobjFields[vobj.id]
	nFields := len(tmpl.Fields)

	for i := range nFields {
		fc.emitDupIfRC(fc.tmpRes)
		fc.c.localGet(paramCtx)
		fc.c.localGet(fc.tmpRes)
		fc.c.i32Const(int32(tmpl.LiveAtoms[i]))
		fc.c.localGet(fields[i])
		fc.c.i32Const(0)
		fc.c.callRT(rtabi.PutFieldIC)
		fc.c.localSet(fc.tmpI0)

		fc.c.u64Const(rtabi.JSUndefined)
		fc.c.localSet(fields[i])

		fc.c.localGet(fc.tmpI0)
		fc.c.i32Const(0)
		fc.c.op(opI32LtS)
		fc.c.ifOpen(tVoid)
		fc.pushFrame(ctrlIf, -1)

		if !vobj.prod.allFieldsNum {
			for j := i + 1; j < nFields; j++ {
				fc.emitFreeIfRC(fields[j])
				fc.c.u64Const(rtabi.JSUndefined)
				fc.c.localSet(fields[j])
			}
		}

		fc.emitFreeIfRC(fc.tmpRes)
		fc.c.u64Const(rtabi.JSException)
		fc.c.localSet(fc.tmpRes)
		fc.emitOnException(unwindDepth, catches)
		fc.popFrame()
		fc.c.end()
	}
}

// emitVirtualConsumerBailMaterialize materializes any live virtual objects
// consumed by prep before entering the normal Tier 1 fallback call.
func (fc *funcCompiler) emitVirtualConsumerBailMaterialize(
	prep *preparedInline,
	thisSlot uint32,
	hasThis bool,
	argc int,
	argSlots []uint32,
	info *borrowedCallInfo,
	unwindDepth int,
	catches []catchFrame,
) {
	if prep.vobjCons == nil {
		return
	}

	for _, vobj := range prep.vobjCons.allVObjs {
		fc.c.localGet(fc.inlinePool.vobjLive[vobj.id])
		fc.c.ifOpen(tVoid)
		fc.pushFrame(ctrlIf, -1)

		fc.emitMaterializeVirtualObj(vobj, unwindDepth, catches)

		// Store materialized JSObject into the caller local or operand slots that reference vobj.
		if vobj.localIdx >= 0 {
			// Replace caller's varLocal[localIdx] (which currently holds JSUndefined).
			fc.c.localGet(fc.tmpRes)
			fc.c.localSet(fc.varLocal[vobj.localIdx])

			// If thisSlot or any argSlot wasn't borrowed from varLocal[localIdx], populate it too.
			if hasThis && prep.vobjCons.thisBind != nil && prep.vobjCons.thisBind.vobj == vobj && !info.hasThis {
				fc.c.localGet(fc.tmpRes)
				fc.c.localSet(thisSlot)
				fc.emitDupIfRC(thisSlot)
			}

			for aIdx, ab := range prep.vobjCons.argBinds {
				if ab.vobj == vobj && aIdx < argc && (aIdx >= maxBorrowedCallArgs || !info.argValid[aIdx]) {
					fc.c.localGet(fc.tmpRes)
					fc.c.localSet(argSlots[aIdx])
					fc.emitDupIfRC(argSlots[aIdx])
				}
			}
		} else {
			// Stack-chained virtual object: place directly into thisSlot or argSlots[aIdx].
			if hasThis && prep.vobjCons.thisBind != nil && prep.vobjCons.thisBind.vobj == vobj {
				fc.c.localGet(fc.tmpRes)
				fc.c.localSet(thisSlot)
			}

			for aIdx, ab := range prep.vobjCons.argBinds {
				if ab.vobj == vobj && aIdx < argc {
					fc.c.localGet(fc.tmpRes)
					fc.c.localSet(argSlots[aIdx])
				}
			}
		}

		fc.popFrame()
		fc.c.end()
	}
}

// emitVirtualFusedReturnTail emits the fast-path scalar tail for a caller-level
// `var d = prod(); return <expr using d.x, d.y, ...>;` directly on the virtual
// object's Wasm locals, branching straight to ctrlReturn on success or to
// bailDepth on any non-number/unexpected bailout.
func (fc *funcCompiler) emitVirtualFusedReturnTail(
	vobj *virtualObjSpec,
	funcSlot, thisSlot uint32,
	hasThis, deferLookup bool,
	argc, argStackBase int,
	argSlots []uint32,
	info *borrowedCallInfo,
	bailDepth uint32,
) {
	tail := vobj.fusedRet
	fields := fc.inlinePool.vobjFields[vobj.id]
	s := fc.inlinePool.stack[0]
	f64s := fc.inlinePool.stackF64[0]

	// Use an inlineEmitter helper on the caller's tail instructions so we reuse
	// the exact same f64 unboxing, arithmetic, and cleanup logic cleanly!
	// All values on s[] start as JSUndefined (non-RC).
	tailMaxStack := 0
	for i := tail.startIdx + 1; i <= tail.retIdx; i++ {
		tailMaxStack = max(tailMaxStack, fc.cfg.insts[i].depth+1, fc.cfg.insts[i].afterDepth+1)
	}

	// Ensure inlinePool.stack[0] is large enough (guaranteed by ensureInlinePool).
	for k := range tailMaxStack {
		fc.c.u64Const(rtabi.JSUndefined)
		fc.c.localSet(s[k])
	}

	fc.c.block(tVoid) // $tail_abort
	fc.pushFrame(ctrlInlineAbort, -1)

	slotF64 := make([]bool, tailMaxStack)

	for i := tail.startIdx + 1; i < tail.retIdx; i++ {
		if tail.skipGetLoc[i] {
			continue
		}

		fc.emitFusedTailInst(tail, fields, s, f64s, slotF64, i)
	}

	// Normal return from fused tail: box result into fc.retVal, free virtual fields
	// and caller call operands, and jump directly to ctrlReturn!
	fc.emitFusedTailBoxSlot(s, f64s, slotF64, 0)
	fc.c.localGet(s[0])
	fc.c.localSet(fc.retVal)
	fc.emitFreeVirtualObjFields(vobj)
	fc.emitInlineCallerCleanup(funcSlot, thisSlot, hasThis, deferLookup, argc, argStackBase, argSlots, info)
	fc.c.i32Const(0)
	fc.c.localSet(fc.errDepth)
	fc.c.br(fc.frameDepth(ctrlReturn, -1))

	fc.popFrame()
	fc.c.end() // $tail_abort

	// Abort cleanup: free dirty tail stack slots + virtual object fields and fall back to Tier 1!
	for k := range tailMaxStack {
		fc.emitFreeIfRC(s[k])
	}

	fc.emitFreeVirtualObjFields(vobj)
	fc.c.br(bailDepth)
}

func (fc *funcCompiler) emitFusedTailBoxSlot(s, f64s []uint32, slotF64 []bool, slot int) {
	if slotF64[slot] {
		fc.emitBoxNumberF64(f64s[slot])
		fc.c.localSet(s[slot])
		slotF64[slot] = false
	}
}

func (fc *funcCompiler) emitFusedTailUnboxF64(s, f64s []uint32, slotF64 []bool, slot int) {
	if slotF64[slot] {
		fc.c.localGet(f64s[slot])

		return
	}

	abort := fc.frameDepth(ctrlInlineAbort, -1)

	fc.c.localGet(s[slot])
	fc.c.u64Const(1 << 32)
	fc.c.op(opI64LtU)
	fc.c.ifOpen(tF64)
	fc.c.localGet(s[slot])
	fc.c.op(opI32WrapI64)
	fc.c.op(opF64ConvertI32S)
	fc.c.elseOp()
	fc.emitIsFloat64(s[slot])
	fc.c.ifOpen(tF64)
	fc.c.localGet(s[slot])
	fc.c.u64Const(rtabi.Float64TagAddend << 32)
	fc.c.op(opI64Add)
	fc.c.op(opF64ReinterpretI64)
	fc.c.elseOp()
	fc.c.br(abort + 2)
	fc.c.f64Const(0)
	fc.c.end()
	fc.c.end()
}

func (fc *funcCompiler) emitFusedTailInst(
	tail *fusedVirtualReturnTail,
	fields, s, f64s []uint32,
	slotF64 []bool,
	i int,
) {
	ci := &fc.cfg.insts[i]
	in := ci.inst
	d := ci.depth

	if fIdx, isGet := tail.fieldGets[i]; isGet {
		fc.c.localGet(fields[fIdx])
		fc.c.localSet(s[d-1])
		fc.emitDupIfRC(s[d-1])
		slotF64[d-1] = false

		return
	}

	if fIdx, isPut := tail.fieldPuts[i]; isPut {
		fc.emitFusedTailBoxSlot(s, f64s, slotF64, d-1)
		fc.emitFreeIfRC(fields[fIdx])
		fc.c.localGet(s[d-1])
		fc.c.localSet(fields[fIdx])
		fc.c.u64Const(rtabi.JSUndefined)
		fc.c.localSet(s[d-1])

		return
	}

	switch in.Op {
	case qjsbc.OpGetLoc:
		fc.emitFusedTailGetLoc(s, f64s, slotF64, d, int(in.A))
	case qjsbc.OpGetArg:
		fc.c.localGet(fc.argLocal[int(in.A)])
		fc.c.localSet(s[d])
		fc.emitDupIfRC(s[d])
		slotF64[d] = false
	case qjsbc.OpPushI32:
		fc.c.u64Const(rtabi.BoxInt32(in.A))
		fc.c.localSet(s[d])
		slotF64[d] = false
	case qjsbc.OpUndefined:
		fc.c.u64Const(rtabi.JSUndefined)
		fc.c.localSet(s[d])
		slotF64[d] = false
	case qjsbc.OpNull:
		fc.c.u64Const(rtabi.JSNull)
		fc.c.localSet(s[d])
		slotF64[d] = false
	case qjsbc.OpPushFalse:
		fc.c.u64Const(rtabi.JSFalse)
		fc.c.localSet(s[d])
		slotF64[d] = false
	case qjsbc.OpPushTrue:
		fc.c.u64Const(rtabi.JSTrue)
		fc.c.localSet(s[d])
		slotF64[d] = false
	case qjsbc.OpPushConst:
		cval, _ := decodeNonRCConstInst(fc.fn, in)
		fc.c.u64Const(cval)
		fc.c.localSet(s[d])
		slotF64[d] = false
	case qjsbc.OpAdd, qjsbc.OpSub, qjsbc.OpMul, qjsbc.OpDiv:
		fc.emitFusedTailBinaryArith(s, f64s, slotF64, d, in.Op)
	case qjsbc.OpNeg, qjsbc.OpPlus, qjsbc.OpInc, qjsbc.OpDec:
		fc.emitFusedTailUnaryArith(s, f64s, slotF64, d, in.Op)
	case qjsbc.OpLt, qjsbc.OpLte, qjsbc.OpGt, qjsbc.OpGte:
		fc.emitFusedTailCmp(s, f64s, slotF64, d, in.Op)
	case qjsbc.OpNot:
		fc.emitFusedTailBoxSlot(s, f64s, slotF64, d-1)

		abort := fc.frameDepth(ctrlInlineAbort, -1)
		fc.c.localGet(s[d-1])
		fc.c.u64Const(1 << 32)
		fc.c.op(opI64GeU)
		fc.c.brIf(abort)
		fc.c.localGet(s[d-1])
		fc.c.op(opI32WrapI64)
		fc.c.i32Const(-1)
		fc.c.op(opI32Xor)
		fc.c.op(opI64ExtendI32U)
		fc.c.localSet(s[d-1])
	case qjsbc.OpDrop:
		if !slotF64[d-1] {
			fc.emitFreeIfRC(s[d-1])
			fc.c.u64Const(rtabi.JSUndefined)
			fc.c.localSet(s[d-1])
		}

		slotF64[d-1] = false
	}
}

func (fc *funcCompiler) emitFusedTailGetLoc(s, f64s []uint32, slotF64 []bool, d, idx int) {
	switch fc.varRepOf(idx) {
	case repI32:
		fc.c.localGet(fc.varI32[idx])
		fc.c.op(opI64ExtendI32U)
		fc.c.localSet(s[d])
		slotF64[d] = false
	case repF64:
		fc.c.localGet(fc.varF64[idx])
		fc.c.localSet(f64s[d])
		slotF64[d] = true
	default:
		fc.c.localGet(fc.varLocal[idx])
		fc.c.localSet(s[d])
		fc.emitDupIfRC(s[d])
		slotF64[d] = false
	}
}

func (fc *funcCompiler) emitFusedTailBinaryArith(
	s, f64s []uint32,
	slotF64 []bool,
	d int,
	op qjsbc.Op,
) {
	fc.emitFusedTailUnboxF64(s, f64s, slotF64, d-2)
	fc.c.localSet(fc.tmpF0)
	fc.emitFusedTailUnboxF64(s, f64s, slotF64, d-1)
	fc.c.localSet(fc.tmpF1)
	fc.c.localGet(fc.tmpF0)
	fc.c.localGet(fc.tmpF1)

	switch op {
	case qjsbc.OpAdd:
		fc.c.op(opF64Add)
	case qjsbc.OpSub:
		fc.c.op(opF64Sub)
	case qjsbc.OpMul:
		fc.c.op(opF64Mul)
	case qjsbc.OpDiv:
		fc.c.op(opF64Div)
	}

	fc.c.localSet(f64s[d-2])
	slotF64[d-2] = true
	slotF64[d-1] = false

	fc.c.u64Const(rtabi.JSUndefined)
	fc.c.localSet(s[d-2])
	fc.c.u64Const(rtabi.JSUndefined)
	fc.c.localSet(s[d-1])
}

func (fc *funcCompiler) emitFusedTailUnaryArith(
	s, f64s []uint32,
	slotF64 []bool,
	d int,
	op qjsbc.Op,
) {
	fc.emitFusedTailUnboxF64(s, f64s, slotF64, d-1)

	switch op {
	case qjsbc.OpNeg:
		fc.c.op(opF64Neg)
	case qjsbc.OpInc:
		fc.c.f64Const(1)
		fc.c.op(opF64Add)
	case qjsbc.OpDec:
		fc.c.f64Const(1)
		fc.c.op(opF64Sub)
	}

	fc.c.localSet(f64s[d-1])
	slotF64[d-1] = true

	fc.c.u64Const(rtabi.JSUndefined)
	fc.c.localSet(s[d-1])
}

func (fc *funcCompiler) emitFusedTailCmp(
	s, f64s []uint32,
	slotF64 []bool,
	d int,
	op qjsbc.Op,
) {
	fc.emitFusedTailUnboxF64(s, f64s, slotF64, d-2)
	fc.c.localSet(fc.tmpF0)
	fc.emitFusedTailUnboxF64(s, f64s, slotF64, d-1)
	fc.c.localSet(fc.tmpF1)
	fc.c.localGet(fc.tmpF0)
	fc.c.localGet(fc.tmpF1)

	switch op {
	case qjsbc.OpLt:
		fc.c.op(opF64Lt)
	case qjsbc.OpLte:
		fc.c.op(opF64Le)
	case qjsbc.OpGt:
		fc.c.op(opF64Gt)
	case qjsbc.OpGte:
		fc.c.op(opF64Ge)
	}

	fc.emitBoxBool()
	fc.c.localSet(s[d-2])
	slotF64[d-2] = false
	slotF64[d-1] = false

	fc.c.u64Const(rtabi.JSUndefined)
	fc.c.localSet(s[d-1])
}
