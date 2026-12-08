package baseline

// Phase 3 inline cache (QJSAOTPropIC) hooks. In Phase 1 these compute the
// per-site IC pointer (0 when icData == 0, else icData + icIndex*sizeof(IC))
// and invoke qjs_rt_get_field_ic / qjs_rt_put_field_ic. Phase 3 will inline
// monomorphic + 2-way polymorphic shape_id / proto_epoch guards before the
// slow-path call.

func (fc *funcCompiler) emitICPtr(ci *cfgInst) {
	if ci.icIndex < 0 {
		fc.c.i32Const(0)

		return
	}

	// If paramICData == 0, pass 0; else paramICData + icIndex * SizeofPropIC.
	fc.c.localGet(paramICData)
	fc.c.ifOpen(tI32)
	fc.c.localGet(paramICData)

	if off := uint32(ci.icIndex) * fc.abi.SizeofPropIC; off != 0 {
		fc.c.i32Const(int32(off))
		fc.c.op(opI32Add)
	}

	fc.c.elseOp()
	fc.c.i32Const(0)
	fc.c.end()
}

func (fc *funcCompiler) emitGetField(ci *cfgInst, keepObj bool, forcedAtom uint32) {
	if forcedAtom == AtomLength && !keepObj && fc.opt.EnableArrayFastPath {
		fc.emitGetLengthFast(ci)

		return
	}

	fc.emitGetFieldSlow(ci, keepObj, forcedAtom)
}

func (fc *funcCompiler) emitGetFieldSlow(ci *cfgInst, keepObj bool, forcedAtom uint32) {
	objSlot := fc.stackSlot[ci.depth-1]

	// qjs_rt_get_field_ic(ctx, obj, atom, ic) borrows obj.
	// On exception, obj remains owned at stack[depth-1], so unwindDepth = depth.
	fc.emitUpdateCurPC()
	fc.mod.useRT(rtGetFieldIC)
	fc.c.localGet(paramCtx)
	fc.c.localGet(objSlot)

	if forcedAtom != 0 {
		fc.c.i32Const(int32(forcedAtom))
	} else {
		fc.emitLoadAtom(ci)
	}

	fc.emitICPtr(ci)
	fc.c.callRT(rtGetFieldIC)
	fc.c.localSet(fc.tmpRes)
	fc.emitCheckException(fc.tmpRes, ci.depth, ci.catches)

	if keepObj {
		fc.c.localGet(fc.tmpRes)
		fc.c.localSet(fc.stackSlot[ci.depth])

		return
	}

	fc.emitReplaceLocal(objSlot, fc.tmpRes)
}

func (fc *funcCompiler) emitPutField(ci *cfgInst) {
	objSlot := fc.stackSlot[ci.depth-2]
	valSlot := fc.stackSlot[ci.depth-1]

	// qjs_rt_put_field_ic(ctx, obj, atom, val, ic) consumes obj and val.
	fc.emitUpdateCurPC()
	fc.mod.useRT(rtPutFieldIC)
	fc.c.localGet(paramCtx)
	fc.c.localGet(objSlot)
	fc.emitLoadAtom(ci)
	fc.c.localGet(valSlot)
	fc.emitICPtr(ci)
	fc.c.callRT(rtPutFieldIC)
	fc.emitCheckStatus(ci.depth-2, ci.catches)
}
