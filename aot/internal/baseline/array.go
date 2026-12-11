package baseline

// Phase 2 inline fast paths for OpGetArrayEl, OpGetArrayEl2, OpPutArrayEl, and
// OpGetLength on dense JS_CLASS_ARRAY (fast_array == 1) and TypedArrays
// (Uint8C..Float64). Dense JS_CLASS_ARRAY hits stay completely inline (~15 Wasm
// instructions); TypedArray dispatch and fast-array append share compact
// module-internal Wasm helpers ($ta_get, $ta_put, $arr_append) so hot loops
// stay tiny for Cranelift register allocation while still making zero C calls.

const maxFastArrayAppendIdx = 0x7fffffff

func (a *ABI) hasContiguousTypedArrays() bool {
	base := a.ClassUint8CArray

	return base != 0 &&
		a.ClassInt8Array == base+1 &&
		a.ClassUint8Array == base+2 &&
		a.ClassInt16Array == base+3 &&
		a.ClassUint16Array == base+4 &&
		a.ClassInt32Array == base+5 &&
		a.ClassUint32Array == base+6 &&
		a.ClassBigInt64Array == base+7 &&
		a.ClassBigUint64Array == base+8 &&
		a.ClassFloat16Array == base+9 &&
		a.ClassFloat32Array == base+10 &&
		a.ClassFloat64Array == base+11
}

// emitGetArrayEl lowers OpGetArrayEl (keepObj == false) and OpGetArrayEl2
// (keepObj == true).
func (fc *funcCompiler) emitGetArrayEl(ci *cfgInst, keepObj bool) {
	if fc.emitLoopVerGetArrayEl(ci, keepObj) {
		return
	}

	objIdx := ci.depth - 2
	keyIdx := ci.depth - 1
	keyT := fc.inType(keyIdx)

	if !fc.opt.EnableArrayFastPath {
		if !fc.hasBorrowedObj || keepObj {
			fc.emitEnsureStackBoxed(objIdx, fc.inType(objIdx))
		}

		fc.emitEnsureStackBoxed(keyIdx, keyT)
		fc.emitGetArrayElSlow(ci, keepObj)

		return
	}

	stackObjSlot := fc.stackSlot[objIdx]
	keySlot := fc.stackSlot[keyIdx]
	borrowed := fc.hasBorrowedObj && !keepObj
	borrowedKey := fc.activeBinBorrow.hasB && !keepObj

	if !borrowed {
		fc.emitEnsureStackBoxed(objIdx, fc.inType(objIdx))
	}

	objReadSlot := stackObjSlot
	if borrowed {
		objReadSlot = fc.borrowedObj
	}

	fc.mod.needMemory = true
	fc.c.block(tVoid) // $done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.block(tVoid) // $slow
	fc.pushFrame(ctrlBlock, -1)

	fc.emitGuardObjAndIntKey(objReadSlot, keyIdx, keyT, borrowedKey, fc.activeBinBorrow.regB)

	// Dense JS_CLASS_ARRAY fast path (count > 0 implies fast_array == 1 and no holes).
	fc.c.localGet(fc.tmpI1)
	fc.c.i32Const(int32(fc.abi.ClassArray))
	fc.c.op(opI32Eq)
	fc.c.ifOpen(tVoid) // inside if: $slow=1, $done=2
	fc.c.localGet(fc.tmpI0)
	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjArrayCount)
	fc.c.op(opI32GeU)
	fc.c.brIf(1) // -> $slow

	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjArrayValues)
	fc.c.localGet(fc.tmpI0)
	fc.c.i32Const(3)
	fc.c.op(opI32Shl)
	fc.c.op(opI32Add)
	fc.c.mem(opI64Load, 3, 0)
	fc.c.localSet(fc.tmpRes)
	fc.emitDupIfRC(fc.tmpRes)
	fc.emitFinishGetArrayEl(stackObjSlot, keySlot, keepObj, borrowed)
	fc.c.br(2) // -> $done
	fc.c.end()

	if fc.abi.hasContiguousTypedArrays() {
		fc.mod.useHelper(helperTAGet, func() wasmFunc { return buildTAGetHelper(fc.abi) })
		fc.c.localGet(fc.tmpPtr)
		fc.c.localGet(fc.tmpI0)
		fc.c.localGet(fc.tmpI1)
		fc.c.callHelper(helperTAGet)
		fc.c.localTee(fc.tmpRes)
		fc.c.u64Const(JSUninitialized)
		fc.c.op(opI64Eq)
		fc.c.brIf(0) // -> $slow

		// TypedArray fast-path result is always int32 or float64 (non-RC).
		fc.emitFinishGetArrayEl(stackObjSlot, keySlot, keepObj, borrowed)
		fc.c.br(1) // -> $done
	}

	fc.popFrame()
	fc.c.end() // $slow

	if borrowed {
		fc.emitMaterializeBorrowedObj(stackObjSlot, fc.borrowedIsThis, ci.depth, ci.catches)
	}

	if borrowedKey {
		fc.emitMaterializeBorrowedSlot(keyIdx, fc.activeBinBorrow.regB)
	} else {
		fc.emitEnsureStackBoxed(keyIdx, keyT)
	}

	fc.emitGetArrayElSlow(ci, keepObj)

	fc.popFrame()
	fc.c.end() // $done
}

// emitGuardObjAndIntKey verifies objSlot has JS_TAG_OBJECT and keyIdx holds an
// exact int32 index (branching to $slow at label 0 otherwise), then populates
// tmpPtr = JSObject*, tmpI0 = uint32 idx, tmpI1 = class_id.
func (fc *funcCompiler) emitGuardObjAndIntKey(
	objSlot uint32,
	keyIdx int,
	keyT valType,
	borrowedKey bool,
	borrowedKeyReg uint32,
) {
	switch {
	case keyT.isUnboxedI32():
		fc.c.localGet(objSlot)
		fc.c.u64Const(ObjectTagThreshold)
		fc.c.op(opI64LtU)
		fc.c.brIf(0) // -> $slow

		fc.c.localGet(objSlot)
		fc.c.op(opI32WrapI64)
		fc.c.localTee(fc.tmpPtr)
		fc.c.mem(opI32Load16U, 1, fc.abi.OffObjClassID)
		fc.c.localSet(fc.tmpI1)

		fc.c.localGet(fc.stackI32[keyIdx])
		fc.c.localSet(fc.tmpI0)
	case keyT.isUnboxedF64():
		// Check obj is JS_TAG_OBJECT and key f64 is an exact int32 (handles -0 -> 0).
		fc.c.localGet(objSlot)
		fc.c.u64Const(ObjectTagThreshold)
		fc.c.op(opI64LtU)
		fc.c.localGet(fc.stackF64[keyIdx])
		fc.c.fc(fcI32TruncSatF64S)
		fc.c.localTee(fc.tmpI0)
		fc.c.op(opF64ConvertI32S)
		fc.c.localGet(fc.stackF64[keyIdx])
		fc.c.op(opF64Ne)
		fc.c.op(opI32Or)
		fc.c.brIf(0) // -> $slow

		fc.c.localGet(objSlot)
		fc.c.op(opI32WrapI64)
		fc.c.localTee(fc.tmpPtr)
		fc.c.mem(opI32Load16U, 1, fc.abi.OffObjClassID)
		fc.c.localSet(fc.tmpI1)
	default:
		keySlot := fc.stackSlot[keyIdx]
		if borrowedKey {
			keySlot = borrowedKeyReg
		}

		fc.c.localGet(objSlot)
		fc.c.u64Const(ObjectTagThreshold)
		fc.c.op(opI64LtU)
		fc.c.localGet(keySlot)
		fc.c.u64Const(1 << 32)
		fc.c.op(opI64GeU)
		fc.c.op(opI32Or)
		fc.c.brIf(0) // -> $slow

		fc.c.localGet(objSlot)
		fc.c.op(opI32WrapI64)
		fc.c.localTee(fc.tmpPtr)
		fc.c.mem(opI32Load16U, 1, fc.abi.OffObjClassID)
		fc.c.localSet(fc.tmpI1)

		fc.c.localGet(keySlot)
		fc.c.op(opI32WrapI64)
		fc.c.localSet(fc.tmpI0)
	}
}

func (fc *funcCompiler) emitFinishGetArrayEl(stackObjSlot, keySlot uint32, keepObj, borrowed bool) {
	if keepObj {
		fc.c.localGet(fc.tmpRes)
		fc.c.localSet(keySlot)

		return
	}

	if !borrowed {
		fc.emitFreeKnownObj(stackObjSlot, fc.tmpPtr)
	}

	fc.c.localGet(fc.tmpRes)
	fc.c.localSet(stackObjSlot)
}

func (fc *funcCompiler) emitGetArrayElSlow(ci *cfgInst, keepObj bool) {
	objSlot := fc.stackSlot[ci.depth-2]
	keySlot := fc.stackSlot[ci.depth-1]

	// qjs_rt_get_array_el(ctx, obj, key) borrows obj and consumes key.
	// On exception, obj remains owned at stack[depth-2], so unwindDepth = depth-1.
	fc.emitUpdateCurPC()
	fc.mod.useRT(rtGetArrayEl)
	fc.c.localGet(paramCtx)
	fc.c.localGet(objSlot)
	fc.c.localGet(keySlot)
	fc.c.callRT(rtGetArrayEl)
	fc.c.localSet(fc.tmpRes)
	fc.emitCheckException(fc.tmpRes, ci.depth-1, ci.catches)

	if keepObj {
		fc.c.localGet(fc.tmpRes)
		fc.c.localSet(keySlot)

		return
	}

	fc.emitReplaceLocal(objSlot, fc.tmpRes)
}

// emitPutArrayEl lowers OpPutArrayEl with an inline fast path for dense
// JS_CLASS_ARRAY overwrites and internal Wasm helpers for fast-array append and
// TypedArray stores.
func (fc *funcCompiler) emitPutArrayEl(ci *cfgInst) {
	if fc.emitLoopVerPutArrayEl(ci) {
		return
	}

	objIdx := ci.depth - 3
	keyIdx := ci.depth - 2
	valIdx := ci.depth - 1
	keyT := fc.inType(keyIdx)
	valT := fc.inType(valIdx)

	if !fc.opt.EnableArrayFastPath {
		if !fc.hasBorrowedObj {
			fc.emitEnsureStackBoxed(objIdx, fc.inType(objIdx))
		}

		fc.emitEnsureStackBoxed(keyIdx, keyT)
		fc.emitEnsureStackBoxed(valIdx, valT)
		fc.emitPutArrayElSlow(ci)

		return
	}

	stackObjSlot := fc.stackSlot[objIdx]
	valSlot := fc.stackSlot[valIdx]
	borrowed := fc.hasBorrowedObj
	borrowedKey := fc.activeBinBorrow.hasB

	if !borrowed {
		fc.emitEnsureStackBoxed(objIdx, fc.inType(objIdx))
	}

	objReadSlot := stackObjSlot
	if borrowed {
		objReadSlot = fc.borrowedObj
	}

	fc.mod.needMemory = true
	fc.c.block(tVoid) // $done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.block(tVoid) // $slow
	fc.pushFrame(ctrlBlock, -1)

	fc.emitGuardObjAndIntKey(objReadSlot, keyIdx, keyT, borrowedKey, fc.activeBinBorrow.regB)

	// Dense JS_CLASS_ARRAY fast path (in-bounds overwrite inline; append via helper).
	fc.c.localGet(fc.tmpI1)
	fc.c.i32Const(int32(fc.abi.ClassArray))
	fc.c.op(opI32Eq)
	fc.c.ifOpen(tVoid) // inside if: $slow=1, $done=2
	fc.c.localGet(fc.tmpI0)
	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjArrayCount)
	fc.c.op(opI32LtU)
	fc.c.ifOpen(tVoid) // inside nested if: $slow=2, $done=3
	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjArrayValues)
	fc.c.localGet(fc.tmpI0)
	fc.c.i32Const(3)
	fc.c.op(opI32Shl)
	fc.c.op(opI32Add)
	fc.c.localTee(fc.tmpI1)
	fc.c.mem(opI64Load, 3, 0)
	fc.c.localSet(fc.tmpOld)

	if !valT.isNum() {
		emitClearNumElemsUnlessNumber(fc.c, fc.abi, fc.tmpPtr, fc.stackSlot[valIdx])
	}

	fc.c.localGet(fc.tmpI1)
	fc.emitPushStackBoxed(valIdx, valT)
	fc.c.mem(opI64Store, 3, 0)

	fc.emitFreeIfRC(fc.tmpOld)

	if !borrowed {
		fc.emitFreeKnownObj(stackObjSlot, fc.tmpPtr)
	}

	fc.c.br(3) // -> $done
	fc.c.end()

	// Fast append helper (idx == count && capacity && standard Array.prototype).
	fc.emitEnsureStackBoxed(valIdx, valT)
	fc.mod.useHelper(helperArrAppend, func() wasmFunc { return buildArrAppendHelper(fc.abi) })
	fc.c.localGet(paramCtx)
	fc.c.localGet(fc.tmpPtr)
	fc.c.localGet(fc.tmpI0)
	fc.c.localGet(valSlot)
	fc.c.callHelper(helperArrAppend)
	fc.c.op(opI32Eqz)
	fc.c.brIf(1) // -> $slow

	if !borrowed {
		fc.emitFreeKnownObj(stackObjSlot, fc.tmpPtr)
	}

	fc.c.br(2) // -> $done
	fc.c.end()

	if fc.abi.hasContiguousTypedArrays() {
		fc.emitEnsureStackBoxed(valIdx, valT)
		fc.mod.useHelper(helperTAPut, func() wasmFunc { return buildTAPutHelper(fc.abi) })
		fc.c.localGet(fc.tmpPtr)
		fc.c.localGet(fc.tmpI0)
		fc.c.localGet(fc.tmpI1)
		fc.c.localGet(valSlot)
		fc.c.callHelper(helperTAPut)
		fc.c.op(opI32Eqz)
		fc.c.brIf(0) // -> $slow

		// TypedArray helper succeeded only on numeric (non-RC) valSlot; free obj if owned.
		if !borrowed {
			fc.emitFreeKnownObj(stackObjSlot, fc.tmpPtr)
		}

		fc.c.br(1) // -> $done
	}

	fc.popFrame()
	fc.c.end() // $slow

	if borrowed {
		fc.emitMaterializeBorrowedObj(stackObjSlot, fc.borrowedIsThis, ci.depth, ci.catches)
	}

	if borrowedKey {
		fc.emitMaterializeBorrowedSlot(keyIdx, fc.activeBinBorrow.regB)
	} else {
		fc.emitEnsureStackBoxed(keyIdx, keyT)
	}

	fc.emitEnsureStackBoxed(valIdx, valT)
	fc.emitPutArrayElSlow(ci)

	fc.popFrame()
	fc.c.end() // $done
}

func (fc *funcCompiler) emitPutArrayElSlow(ci *cfgInst) {
	objSlot := fc.stackSlot[ci.depth-3]
	keySlot := fc.stackSlot[ci.depth-2]
	valSlot := fc.stackSlot[ci.depth-1]

	// qjs_rt_put_array_el(ctx, obj, key, val) consumes obj, key, and val.
	fc.emitUpdateCurPC()
	fc.mod.useRT(rtPutArrayEl)
	fc.c.localGet(paramCtx)
	fc.c.localGet(objSlot)
	fc.c.localGet(keySlot)
	fc.c.localGet(valSlot)
	fc.c.callRT(rtPutArrayEl)
	fc.emitCheckStatus(ci.depth-3, ci.catches)
}

// emitGetLengthFast lowers OpGetLength with inline fast paths for dense
// JS_CLASS_ARRAY (fast_array == 1), where p->prop[0].u.value is always the own
// non-configurable length (int32 or float64, never refcounted), and primitive
// strings (JS_TAG_STRING / JS_TAG_STRING_ROPE), whose UTF-16 code-unit length
// lives directly in the header without rope flattening or C calls.
func (fc *funcCompiler) emitGetLengthFast(ci *cfgInst) {
	if fc.emitLoopVerGetLength(ci) {
		return
	}

	stackObjSlot := fc.stackSlot[ci.depth-1]
	borrowed := fc.hasBorrowedObj

	objReadSlot := stackObjSlot
	if borrowed {
		objReadSlot = fc.borrowedObj
	}

	fc.mod.needMemory = true
	fc.c.block(tVoid) // $done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.block(tVoid) // $slow
	fc.pushFrame(ctrlBlock, -1)

	fc.emitGetLengthFastPaths(objReadSlot, stackObjSlot, borrowed, 0, 1)

	fc.popFrame()
	fc.c.end() // $slow

	if fc.icFastEnabled(ci) {
		fc.emitGetFieldIC(ci, false, AtomLength)
	} else {
		if borrowed {
			fc.emitMaterializeBorrowedObj(stackObjSlot, fc.borrowedIsThis, ci.depth-1, ci.catches)
		}

		fc.emitGetFieldSlow(ci, false, AtomLength)
	}

	fc.popFrame()
	fc.c.end() // $done
}

// emitGetLengthFastPaths emits the shared inline fast paths for OpGetLength:
// dense JS_CLASS_ARRAY (fast_array == 1, reading boxed logical length from
// prop[0]) and primitive strings (JS_TAG_STRING / JS_TAG_STRING_ROPE).
// On hit it frees dstSlot if !borrowed, stores the boxed length into dstSlot,
// and branches to doneDepth; on miss it branches to missDepth (falling through
// when missDepth == 0). Shared by emitGetLengthFast and emitInlineGetLength.
func (fc *funcCompiler) emitGetLengthFastPaths(
	objReadSlot, dstSlot uint32,
	borrowed bool,
	missDepth, doneDepth uint32,
) {
	fc.mod.needMemory = true
	fc.c.localGet(objReadSlot)
	fc.c.u64Const(ObjectTagThreshold)
	fc.c.op(opI64GeU)
	fc.c.ifOpen(tVoid) // inside if/else: miss = missDepth+1, done = doneDepth+1

	fc.c.localGet(objReadSlot)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(fc.tmpPtr)
	fc.c.mem(opI32Load16U, 1, fc.abi.OffObjClassID)
	fc.c.i32Const(int32(fc.abi.ClassArray))
	fc.c.op(opI32Ne)
	fc.c.brIf(missDepth + 1)

	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI32Load8U, 0, fc.abi.OffObjFastArrayByte)
	fc.c.i32Const(int32(fc.abi.MaskObjFastArray))
	fc.c.op(opI32And)
	fc.c.op(opI32Eqz)
	fc.c.brIf(missDepth + 1)

	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
	fc.c.mem(opI64Load, 3, fc.abi.OffPropValue)
	fc.c.localSet(fc.tmpRes)

	if !borrowed {
		fc.emitFreeKnownObj(dstSlot, fc.tmpPtr)
	}

	fc.c.localGet(fc.tmpRes)
	fc.c.localSet(dstSlot)
	fc.c.br(doneDepth + 1)

	fc.c.elseOp()

	if fc.abi.StrLenMask != 0 {
		fc.emitGetPrimitiveStringLengthFast(objReadSlot, dstSlot, borrowed, missDepth+1, doneDepth+1)
	} else if missDepth != 0 {
		fc.c.br(missDepth + 1)
	}

	fc.c.end()
}

// emitGetPrimitiveStringLengthFast emits the inline length load for primitive
// JS_TAG_STRING and JS_TAG_STRING_ROPE inside emitGetLengthFastPaths's
// non-object else branch.
func (fc *funcCompiler) emitGetPrimitiveStringLengthFast(
	objReadSlot, stackObjSlot uint32,
	borrowed bool,
	missLabel, doneLabel uint32,
) {
	// TagString (-7) and TagStringRope (-6) form a contiguous 2-tag range.
	fc.c.localGet(objReadSlot)
	fc.c.i64Const(32)
	fc.c.op(opI64ShrU)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(fc.tmpI0)
	fc.c.i32Const(TagString)
	fc.c.op(opI32Sub)
	fc.c.i32Const(1)
	fc.c.op(opI32GtU)
	fc.c.brIf(missLabel)

	fc.c.localGet(objReadSlot)
	fc.c.op(opI32WrapI64)
	fc.c.localSet(fc.tmpPtr)

	if fc.abi.OffStrLen == fc.abi.OffRopeLen && fc.abi.StrLenShift == 0 && fc.abi.StrLenMask == 0x7fffffff {
		fc.c.localGet(fc.tmpPtr)
		fc.c.mem(opI32Load, 2, fc.abi.OffStrLen)
		fc.c.i32Const(0x7fffffff)
		fc.c.op(opI32And)
	} else {
		fc.c.localGet(fc.tmpI0)
		fc.c.i32Const(TagString)
		fc.c.op(opI32Eq)
		fc.c.ifOpen(tI32)
		fc.c.localGet(fc.tmpPtr)
		fc.c.mem(opI32Load, 2, fc.abi.OffStrLen)

		if fc.abi.StrLenShift != 0 {
			fc.c.i32Const(int32(fc.abi.StrLenShift))
			fc.c.op(opI32ShrU)
		}

		if fc.abi.StrLenMask != 0xffffffff {
			fc.c.i32Const(int32(fc.abi.StrLenMask))
			fc.c.op(opI32And)
		}

		fc.c.elseOp()
		fc.c.localGet(fc.tmpPtr)
		fc.c.mem(opI32Load, 2, fc.abi.OffRopeLen)
		fc.c.end()
	}

	// QuickJS string lengths are bounded by JS_STRING_LEN_MAX (< 2^30), so
	// zero-extending to i64 produces BoxInt32(len) with JS_TAG_INT (0).
	fc.c.op(opI64ExtendI32U)
	fc.c.localSet(fc.tmpRes)

	if !borrowed {
		fc.emitFreeKnownRC(stackObjSlot, fc.tmpPtr, true)
	}

	fc.c.localGet(fc.tmpRes)
	fc.c.localSet(stackObjSlot)
	fc.c.br(doneLabel)
}

// buildTAGetHelper emits internal helper $ta_get(objPtr i32, idx i32, cid i32) -> i64.
// Returns the NaN-boxed int32/float64 element on hit, or JSUninitialized on miss.
func buildTAGetHelper(abi *ABI) wasmFunc {
	const (
		pObj uint32 = 0
		pIdx uint32 = 1
		pCid uint32 = 2
		lTmp uint32 = 3 // i32
		lF64 uint32 = 4 // f64
	)

	c := &wasmCode{}
	emitAddr := func(shift int32) {
		c.localGet(pObj)
		c.mem(opI32Load, 2, abi.OffObjArrayPtr)
		c.localGet(pIdx)

		if shift != 0 {
			c.i32Const(shift)
			c.op(opI32Shl)
		}

		c.op(opI32Add)
	}

	emitBoxF64 := func() {
		c.localGet(lF64)
		c.op(opI64ReinterpretF64)
		c.u64Const(Float64TagAddend << 32)
		c.op(opI64Sub)
		c.u64Const(JSNaN)
		c.localGet(lF64)
		c.localGet(lF64)
		c.op(opF64Eq)
		c.op(opSelect)
	}

	c.block(tVoid) // $miss

	c.localGet(pCid)
	c.i32Const(int32(abi.ClassUint8CArray))
	c.op(opI32Sub)
	c.localTee(lTmp)
	c.i32Const(11)
	c.op(opI32GtU)
	c.brIf(0) // -> $miss

	c.localGet(pIdx)
	c.localGet(pObj)
	c.mem(opI32Load, 2, abi.OffObjArrayCount)
	c.op(opI32GeU)
	c.brIf(0) // -> $miss (OOB, negative idx, detached, shrunk RAB)

	// 8 arms: 0=u8/u8c, 1=i8, 2=i16, 3=u16, 4=i32, 5=u32, 6=f32, 7=f64; 8=$miss.
	for range 8 {
		c.block(tVoid)
	}

	c.localGet(lTmp)
	c.brTable([]uint32{0, 1, 0, 2, 3, 4, 5, 8, 8, 8, 6, 7}, 8)

	// Arm 0: Uint8 / Uint8C.
	c.end()
	emitAddr(0)
	c.mem(opI32Load8U, 0, 0)
	c.op(opI64ExtendI32U)
	c.op(opReturn)

	// Arm 1: Int8.
	c.end()
	emitAddr(0)
	c.mem(opI32Load8S, 0, 0)
	c.op(opI64ExtendI32U)
	c.op(opReturn)

	// Arm 2: Int16.
	c.end()
	emitAddr(1)
	c.mem(opI32Load16S, 1, 0)
	c.op(opI64ExtendI32U)
	c.op(opReturn)

	// Arm 3: Uint16.
	c.end()
	emitAddr(1)
	c.mem(opI32Load16U, 1, 0)
	c.op(opI64ExtendI32U)
	c.op(opReturn)

	// Arm 4: Int32.
	c.end()
	emitAddr(2)
	c.mem(opI32Load, 2, 0)
	c.op(opI64ExtendI32U)
	c.op(opReturn)

	// Arm 5: Uint32.
	c.end()
	emitAddr(2)
	c.mem(opI32Load, 2, 0)
	c.localTee(lTmp)
	c.i32Const(0)
	c.op(opI32LtS)
	c.ifOpen(tI64)
	c.localGet(lTmp)
	c.op(opF64ConvertI32U)
	c.localSet(lF64)
	emitBoxF64()
	c.elseOp()
	c.localGet(lTmp)
	c.op(opI64ExtendI32U)
	c.end()
	c.op(opReturn)

	// Arm 6: Float32.
	c.end()
	emitAddr(2)
	c.mem(opF32Load, 2, 0)
	c.op(opF64PromoteF32)
	c.localSet(lF64)
	emitBoxF64()
	c.op(opReturn)

	// Arm 7: Float64.
	c.end()
	emitAddr(3)
	c.mem(opF64Load, 3, 0)
	c.localSet(lF64)
	emitBoxF64()
	c.op(opReturn)

	c.end() // $miss
	c.u64Const(JSUninitialized)

	return wasmFunc{
		sig:    FuncSig{Params: []ValType{I32, I32, I32}, Results: []ValType{I64}},
		locals: []byte{tI32, tF64},
		body:   c,
	}
}

// buildTAPutHelper emits internal helper $ta_put(objPtr i32, idx i32, cid i32, val i64) -> i32.
// Returns 1 on fast-path store, 0 to fall back to qjs_rt_put_array_el.
func buildTAPutHelper(abi *ABI) wasmFunc {
	const (
		pObj uint32 = 0
		pIdx uint32 = 1
		pCid uint32 = 2
		pVal uint32 = 3
		lTmp uint32 = 4 // i32
		lF64 uint32 = 5 // f64
	)

	c := &wasmCode{}
	emitAddr := func(shift int32) {
		c.localGet(pObj)
		c.mem(opI32Load, 2, abi.OffObjArrayPtr)
		c.localGet(pIdx)

		if shift != 0 {
			c.i32Const(shift)
			c.op(opI32Shl)
		}

		c.op(opI32Add)
	}

	emitRequireInt := func(missDepth uint32) {
		c.localGet(pVal)
		c.u64Const(1 << 32)
		c.op(opI64GeU)
		c.brIf(missDepth)
	}

	emitUnboxNum := func(missDepth uint32) {
		c.localGet(pVal)
		c.u64Const(1 << 32)
		c.op(opI64LtU)
		c.ifOpen(tF64)
		c.localGet(pVal)
		c.op(opI32WrapI64)
		c.op(opF64ConvertI32S)
		c.elseOp()
		c.localGet(pVal)
		c.u64Const(Float64AddShift)
		c.op(opI64Add)
		c.u64Const(Float64Threshold)
		c.op(opI64LtU)
		c.brIf(missDepth + 1) // inside else -> +1 to reach $miss
		c.localGet(pVal)
		c.u64Const(Float64TagAddend << 32)
		c.op(opI64Add)
		c.op(opF64ReinterpretI64)
		c.end()
		c.localSet(lF64)
	}

	c.block(tVoid) // $miss

	c.localGet(pCid)
	c.i32Const(int32(abi.ClassUint8CArray))
	c.op(opI32Sub)
	c.localTee(lTmp)
	c.i32Const(11)
	c.op(opI32GtU)
	c.brIf(0) // -> $miss

	c.localGet(pIdx)
	c.localGet(pObj)
	c.mem(opI32Load, 2, abi.OffObjArrayCount)
	c.op(opI32GeU)
	c.brIf(0) // -> $miss

	// Reject immutable ArrayBuffers.
	c.localGet(pObj)
	c.mem(opI32Load, 2, abi.OffObjArrayTypedArray)
	c.mem(opI32Load, 2, abi.OffTypedArrayBuffer)
	c.mem(opI32Load, 2, abi.OffObjArrayBuffer)
	c.mem(opI32Load8U, 0, abi.OffArrayBufferImmutable)
	c.brIf(0) // -> $miss

	// 6 arms: 0=u8c, 1=i8/u8, 2=i16/u16, 3=i32/u32, 4=f32, 5=f64; 6=$miss.
	for range 6 {
		c.block(tVoid)
	}

	c.localGet(lTmp)
	c.brTable([]uint32{0, 1, 1, 2, 2, 3, 3, 6, 6, 6, 4, 5}, 6)

	// Arm 0: Uint8C (int32 clamped to [0, 255]). $miss=5.
	c.end()
	emitRequireInt(5)
	emitAddr(0)
	c.localGet(pVal)
	c.op(opI32WrapI64)
	c.localTee(lTmp)
	c.i32Const(0)
	c.localGet(lTmp)
	c.i32Const(0)
	c.op(opI32GtS)
	c.op(opSelect)
	c.localTee(lTmp)
	c.i32Const(255)
	c.localGet(lTmp)
	c.i32Const(255)
	c.op(opI32LtS)
	c.op(opSelect)
	c.mem(opI32Store8, 0, 0)
	c.i32Const(1)
	c.op(opReturn)

	// Arm 1: Int8 / Uint8. $miss=4.
	c.end()
	emitRequireInt(4)
	emitAddr(0)
	c.localGet(pVal)
	c.op(opI32WrapI64)
	c.mem(opI32Store8, 0, 0)
	c.i32Const(1)
	c.op(opReturn)

	// Arm 2: Int16 / Uint16. $miss=3.
	c.end()
	emitRequireInt(3)
	emitAddr(1)
	c.localGet(pVal)
	c.op(opI32WrapI64)
	c.mem(opI32Store16, 1, 0)
	c.i32Const(1)
	c.op(opReturn)

	// Arm 3: Int32 / Uint32. $miss=2.
	c.end()
	emitRequireInt(2)
	emitAddr(2)
	c.localGet(pVal)
	c.op(opI32WrapI64)
	c.mem(opI32Store, 2, 0)
	c.i32Const(1)
	c.op(opReturn)

	// Arm 4: Float32. $miss=1.
	c.end()
	emitUnboxNum(1)
	emitAddr(2)
	c.localGet(lF64)
	c.op(opF32DemoteF64)
	c.mem(opF32Store, 2, 0)
	c.i32Const(1)
	c.op(opReturn)

	// Arm 5: Float64. $miss=0.
	c.end()
	emitUnboxNum(0)
	emitAddr(3)
	c.localGet(lF64)
	c.mem(opF64Store, 3, 0)
	c.i32Const(1)
	c.op(opReturn)

	c.end() // $miss
	c.i32Const(0)

	return wasmFunc{
		sig:    FuncSig{Params: []ValType{I32, I32, I32, I64}, Results: []ValType{I32}},
		locals: []byte{tI32, tF64},
		body:   c,
	}
}

// buildArrAppendHelper emits internal helper $arr_append(ctx i32, objPtr i32, idx i32, val i64) -> i32.
// Implements QuickJS's dense JS_CLASS_ARRAY fast append (quickjs.c:20166-20187).
func buildArrAppendHelper(abi *ABI) wasmFunc {
	const (
		pCtx   uint32 = 0
		pObj   uint32 = 1
		pIdx   uint32 = 2
		pVal   uint32 = 3
		lNew   uint32 = 4 // i32
		lOldLn uint32 = 5 // i64
	)

	c := &wasmCode{}
	c.block(tVoid) // $miss

	c.localGet(pIdx)
	c.localGet(pObj)
	c.mem(opI32Load, 2, abi.OffObjArrayCount)
	c.op(opI32Ne)
	c.brIf(0)

	c.localGet(pIdx)
	c.i32Const(maxFastArrayAppendIdx)
	c.op(opI32GeU)
	c.brIf(0)

	c.localGet(pObj)
	c.mem(opI32Load8U, 0, abi.OffObjFastArrayByte)
	c.i32Const(int32(abi.MaskObjFastArray))
	c.op(opI32And)
	c.op(opI32Eqz)
	c.brIf(0)

	c.localGet(pObj)
	c.mem(opI32Load8U, 0, abi.OffObjExtensibleByte)
	c.i32Const(int32(abi.MaskObjExtensible))
	c.op(opI32And)
	c.op(opI32Eqz)
	c.brIf(0)

	c.localGet(pCtx)
	c.mem(opI32Load8U, 0, abi.OffCtxStdArrayProtoByte)
	c.i32Const(int32(abi.MaskCtxStdArrayProto))
	c.op(opI32And)
	c.op(opI32Eqz)
	c.brIf(0)

	// shape->proto == JS_VALUE_GET_OBJ(ctx->class_proto[JS_CLASS_ARRAY]).
	c.localGet(pObj)
	c.mem(opI32Load, 2, abi.OffObjShape)
	c.mem(opI32Load, 2, abi.OffShapeProto)
	c.localGet(pCtx)
	c.mem(opI32Load, 2, abi.OffCtxClassProto)
	c.mem(opI32Load, 2, abi.ClassArray*8)
	c.op(opI32Ne)
	c.brIf(0)

	// newLen = idx + 1 <= p->u.array.u1.size.
	c.localGet(pIdx)
	c.i32Const(1)
	c.op(opI32Add)
	c.localTee(lNew)
	c.localGet(pObj)
	c.mem(opI32Load, 2, abi.OffObjArraySize)
	c.op(opI32GtU)
	c.brIf(0)

	// prop[0].u.value must be JS_TAG_INT.
	c.localGet(pObj)
	c.mem(opI32Load, 2, abi.OffObjProp)
	c.mem(opI64Load, 3, abi.OffPropValue)
	c.localTee(lOldLn)
	c.u64Const(1 << 32)
	c.op(opI64GeU)
	c.brIf(0)

	// Store val, update count, update length if newLen > arrayLen.
	emitClearNumElemsUnlessNumber(c, abi, pObj, pVal)

	c.localGet(pObj)
	c.mem(opI32Load, 2, abi.OffObjArrayValues)
	c.localGet(pIdx)
	c.i32Const(3)
	c.op(opI32Shl)
	c.op(opI32Add)
	c.localGet(pVal)
	c.mem(opI64Store, 3, 0)

	c.localGet(pObj)
	c.localGet(lNew)
	c.mem(opI32Store, 2, abi.OffObjArrayCount)

	c.localGet(lNew)
	c.localGet(lOldLn)
	c.op(opI32WrapI64)
	c.op(opI32GtU)
	c.ifOpen(tVoid)
	c.localGet(pObj)
	c.mem(opI32Load, 2, abi.OffObjProp)
	c.localGet(lNew)
	c.op(opI64ExtendI32U)
	c.mem(opI64Store, 3, abi.OffPropValue)
	c.end()

	c.i32Const(1)
	c.op(opReturn)

	c.end() // $miss
	c.i32Const(0)

	return wasmFunc{
		sig:    FuncSig{Params: []ValType{I32, I32, I32, I64}, Results: []ValType{I32}},
		locals: []byte{tI32, tI64},
		body:   c,
	}
}

// emitClearNumElemsUnlessNumber clears JSObject.aot_num_elems of the fast
// array objPtr (i32 local) unless v (NaN-boxed i64 local) is a number. The
// bit says that every element of the array is a number: every store into
// the element storage of a JS_CLASS_ARRAY whose value may not be a number
// must run this first, like qjs_array_note_store in C.
func emitClearNumElemsUnlessNumber(c *wasmCode, abi *ABI, objPtr, v uint32) {
	c.localGet(v)
	c.u64Const(1 << 32)
	c.op(opI64LtU)
	c.localGet(v)
	c.u64Const(Float64AddShift)
	c.op(opI64Add)
	c.u64Const(Float64Threshold)
	c.op(opI64GeU)
	c.op(opI32Or)
	c.op(opI32Eqz)
	c.ifOpen(tVoid)
	c.localGet(objPtr)
	c.localGet(objPtr)
	c.mem(opI32Load8U, 0, abi.OffObjNumElemsByte)
	c.i32Const(int32(^abi.MaskObjNumElems & 0xff))
	c.op(opI32And)
	c.mem(opI32Store8, 0, abi.OffObjNumElemsByte)
	c.end()
}
