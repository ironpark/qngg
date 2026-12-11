package baseline

import (
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmmod"
)

// Phase 2 inline fast paths for OpGetArrayEl, OpGetArrayEl2, OpPutArrayEl, and
// OpGetLength on dense JS_CLASS_ARRAY (fast_array == 1) and TypedArrays
// (Uint8C..Float64). Dense JS_CLASS_ARRAY hits stay completely inline (~15 Wasm
// instructions); TypedArray dispatch and fast-array append share compact
// module-internal Wasm helpers ($ta_get, $ta_put, $arr_append) so hot loops
// stay tiny for Cranelift register allocation while still making zero C calls.

const maxFastArrayAppendIdx = 0x7fffffff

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

	fc.mod.NeedMemory = true
	fc.c.Block(tVoid) // $done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.Block(tVoid) // $slow
	fc.pushFrame(ctrlBlock, -1)

	fc.emitGuardObjAndIntKey(objReadSlot, keyIdx, keyT, borrowedKey, fc.activeBinBorrow.regB)

	// Dense JS_CLASS_ARRAY fast path (count > 0 implies fast_array == 1 and no holes).
	fc.c.LocalGet(fc.tmpI1)
	fc.c.I32Const(int32(fc.abi.ClassArray))
	fc.c.Op(opI32Eq)
	fc.c.If(tVoid) // inside if: $slow=1, $done=2
	fc.c.LocalGet(fc.tmpI0)
	fc.c.LocalGet(fc.tmpPtr)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjArrayCount)
	fc.c.Op(opI32GeU)
	fc.c.BrIf(1) // -> $slow

	fc.c.LocalGet(fc.tmpPtr)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjArrayValues)
	fc.c.LocalGet(fc.tmpI0)
	fc.c.I32Const(3)
	fc.c.Op(opI32Shl)
	fc.c.Op(opI32Add)
	fc.c.Mem(opI64Load, 3, 0)
	fc.c.LocalSet(fc.tmpRes)
	fc.emitDupIfRC(fc.tmpRes)
	fc.emitFinishGetArrayEl(stackObjSlot, keySlot, keepObj, borrowed)
	fc.c.Br(2) // -> $done
	fc.c.End()

	if fc.abi.HasContiguousTypedArrays() {
		fc.mod.UseHelper(wasmmod.HelperTAGet, func() wasmmod.Func { return buildTAGetHelper(fc.abi) })
		fc.c.LocalGet(fc.tmpPtr)
		fc.c.LocalGet(fc.tmpI0)
		fc.c.LocalGet(fc.tmpI1)
		fc.c.CallHelper(wasmmod.HelperTAGet)
		fc.c.LocalTee(fc.tmpRes)
		fc.c.U64Const(rtabi.JSUninitialized)
		fc.c.Op(opI64Eq)
		fc.c.BrIf(0) // -> $slow

		// TypedArray fast-path result is always int32 or float64 (non-RC).
		fc.emitFinishGetArrayEl(stackObjSlot, keySlot, keepObj, borrowed)
		fc.c.Br(1) // -> $done
	}

	fc.popFrame()
	fc.c.End() // $slow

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
	fc.c.End() // $done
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
		fc.c.LocalGet(objSlot)
		fc.c.U64Const(rtabi.ObjectTagThreshold)
		fc.c.Op(opI64LtU)
		fc.c.BrIf(0) // -> $slow

		fc.c.LocalGet(objSlot)
		fc.c.Op(opI32WrapI64)
		fc.c.LocalTee(fc.tmpPtr)
		fc.c.Mem(opI32Load16U, 1, fc.abi.OffObjClassID)
		fc.c.LocalSet(fc.tmpI1)

		fc.c.LocalGet(fc.stackI32[keyIdx])
		fc.c.LocalSet(fc.tmpI0)
	case keyT.isUnboxedF64():
		// Check obj is JS_TAG_OBJECT and key f64 is an exact int32 (handles -0 -> 0).
		fc.c.LocalGet(objSlot)
		fc.c.U64Const(rtabi.ObjectTagThreshold)
		fc.c.Op(opI64LtU)
		fc.c.LocalGet(fc.stackF64[keyIdx])
		fc.c.FC(fcI32TruncSatF64S)
		fc.c.LocalTee(fc.tmpI0)
		fc.c.Op(opF64ConvertI32S)
		fc.c.LocalGet(fc.stackF64[keyIdx])
		fc.c.Op(opF64Ne)
		fc.c.Op(opI32Or)
		fc.c.BrIf(0) // -> $slow

		fc.c.LocalGet(objSlot)
		fc.c.Op(opI32WrapI64)
		fc.c.LocalTee(fc.tmpPtr)
		fc.c.Mem(opI32Load16U, 1, fc.abi.OffObjClassID)
		fc.c.LocalSet(fc.tmpI1)
	default:
		keySlot := fc.stackSlot[keyIdx]
		if borrowedKey {
			keySlot = borrowedKeyReg
		}

		fc.c.LocalGet(objSlot)
		fc.c.U64Const(rtabi.ObjectTagThreshold)
		fc.c.Op(opI64LtU)
		fc.c.LocalGet(keySlot)
		fc.c.U64Const(1 << 32)
		fc.c.Op(opI64GeU)
		fc.c.Op(opI32Or)
		fc.c.BrIf(0) // -> $slow

		fc.c.LocalGet(objSlot)
		fc.c.Op(opI32WrapI64)
		fc.c.LocalTee(fc.tmpPtr)
		fc.c.Mem(opI32Load16U, 1, fc.abi.OffObjClassID)
		fc.c.LocalSet(fc.tmpI1)

		fc.c.LocalGet(keySlot)
		fc.c.Op(opI32WrapI64)
		fc.c.LocalSet(fc.tmpI0)
	}
}

func (fc *funcCompiler) emitFinishGetArrayEl(stackObjSlot, keySlot uint32, keepObj, borrowed bool) {
	if keepObj {
		fc.c.LocalGet(fc.tmpRes)
		fc.c.LocalSet(keySlot)

		return
	}

	if !borrowed {
		fc.emitFreeKnownObj(stackObjSlot, fc.tmpPtr)
	}

	fc.c.LocalGet(fc.tmpRes)
	fc.c.LocalSet(stackObjSlot)
}

func (fc *funcCompiler) emitGetArrayElSlow(ci *cfgInst, keepObj bool) {
	objSlot := fc.stackSlot[ci.depth-2]
	keySlot := fc.stackSlot[ci.depth-1]

	// qjs_rt_get_array_el(ctx, obj, key) borrows obj and consumes key.
	// On exception, obj remains owned at stack[depth-2], so unwindDepth = depth-1.
	fc.emitUpdateCurPC()
	fc.mod.UseRT(rtabi.GetArrayEl)
	fc.c.LocalGet(paramCtx)
	fc.c.LocalGet(objSlot)
	fc.c.LocalGet(keySlot)
	fc.c.CallRT(rtabi.GetArrayEl)
	fc.c.LocalSet(fc.tmpRes)
	fc.emitCheckException(fc.tmpRes, ci.depth-1, ci.catches)

	if keepObj {
		fc.c.LocalGet(fc.tmpRes)
		fc.c.LocalSet(keySlot)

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

	fc.mod.NeedMemory = true
	fc.c.Block(tVoid) // $done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.Block(tVoid) // $slow
	fc.pushFrame(ctrlBlock, -1)

	fc.emitGuardObjAndIntKey(objReadSlot, keyIdx, keyT, borrowedKey, fc.activeBinBorrow.regB)

	// Dense JS_CLASS_ARRAY fast path (in-bounds overwrite inline; append via helper).
	fc.c.LocalGet(fc.tmpI1)
	fc.c.I32Const(int32(fc.abi.ClassArray))
	fc.c.Op(opI32Eq)
	fc.c.If(tVoid) // inside if: $slow=1, $done=2
	fc.c.LocalGet(fc.tmpI0)
	fc.c.LocalGet(fc.tmpPtr)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjArrayCount)
	fc.c.Op(opI32LtU)
	fc.c.If(tVoid) // inside nested if: $slow=2, $done=3
	fc.c.LocalGet(fc.tmpPtr)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjArrayValues)
	fc.c.LocalGet(fc.tmpI0)
	fc.c.I32Const(3)
	fc.c.Op(opI32Shl)
	fc.c.Op(opI32Add)
	fc.c.LocalTee(fc.tmpI1)
	fc.c.Mem(opI64Load, 3, 0)
	fc.c.LocalSet(fc.tmpOld)

	if !valT.isNum() {
		emitClearNumElemsUnlessNumber(fc.c, fc.abi, fc.tmpPtr, fc.stackSlot[valIdx])
	}

	fc.c.LocalGet(fc.tmpI1)
	fc.emitPushStackBoxed(valIdx, valT)
	fc.c.Mem(opI64Store, 3, 0)

	fc.emitFreeIfRC(fc.tmpOld)

	if !borrowed {
		fc.emitFreeKnownObj(stackObjSlot, fc.tmpPtr)
	}

	fc.c.Br(3) // -> $done
	fc.c.End()

	// Fast append helper (idx == count && capacity && standard Array.prototype).
	fc.emitEnsureStackBoxed(valIdx, valT)
	fc.mod.UseHelper(wasmmod.HelperArrAppend, func() wasmmod.Func { return buildArrAppendHelper(fc.abi) })
	fc.c.LocalGet(paramCtx)
	fc.c.LocalGet(fc.tmpPtr)
	fc.c.LocalGet(fc.tmpI0)
	fc.c.LocalGet(valSlot)
	fc.c.CallHelper(wasmmod.HelperArrAppend)
	fc.c.Op(opI32Eqz)
	fc.c.BrIf(1) // -> $slow

	if !borrowed {
		fc.emitFreeKnownObj(stackObjSlot, fc.tmpPtr)
	}

	fc.c.Br(2) // -> $done
	fc.c.End()

	if fc.abi.HasContiguousTypedArrays() {
		fc.emitEnsureStackBoxed(valIdx, valT)
		fc.mod.UseHelper(wasmmod.HelperTAPut, func() wasmmod.Func { return buildTAPutHelper(fc.abi) })
		fc.c.LocalGet(fc.tmpPtr)
		fc.c.LocalGet(fc.tmpI0)
		fc.c.LocalGet(fc.tmpI1)
		fc.c.LocalGet(valSlot)
		fc.c.CallHelper(wasmmod.HelperTAPut)
		fc.c.Op(opI32Eqz)
		fc.c.BrIf(0) // -> $slow

		// TypedArray helper succeeded only on numeric (non-RC) valSlot; free obj if owned.
		if !borrowed {
			fc.emitFreeKnownObj(stackObjSlot, fc.tmpPtr)
		}

		fc.c.Br(1) // -> $done
	}

	fc.popFrame()
	fc.c.End() // $slow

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
	fc.c.End() // $done
}

func (fc *funcCompiler) emitPutArrayElSlow(ci *cfgInst) {
	objSlot := fc.stackSlot[ci.depth-3]
	keySlot := fc.stackSlot[ci.depth-2]
	valSlot := fc.stackSlot[ci.depth-1]

	// qjs_rt_put_array_el(ctx, obj, key, val) consumes obj, key, and val.
	fc.emitUpdateCurPC()
	fc.mod.UseRT(rtabi.PutArrayEl)
	fc.c.LocalGet(paramCtx)
	fc.c.LocalGet(objSlot)
	fc.c.LocalGet(keySlot)
	fc.c.LocalGet(valSlot)
	fc.c.CallRT(rtabi.PutArrayEl)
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

	fc.mod.NeedMemory = true
	fc.c.Block(tVoid) // $done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.Block(tVoid) // $slow
	fc.pushFrame(ctrlBlock, -1)

	fc.emitGetLengthFastPaths(objReadSlot, stackObjSlot, borrowed, 0, 1)

	fc.popFrame()
	fc.c.End() // $slow

	if fc.icFastEnabled(ci) {
		fc.emitGetFieldIC(ci, false, rtabi.AtomLength)
	} else {
		if borrowed {
			fc.emitMaterializeBorrowedObj(stackObjSlot, fc.borrowedIsThis, ci.depth-1, ci.catches)
		}

		fc.emitGetFieldSlow(ci, false, rtabi.AtomLength)
	}

	fc.popFrame()
	fc.c.End() // $done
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
	fc.mod.NeedMemory = true
	fc.c.LocalGet(objReadSlot)
	fc.c.U64Const(rtabi.ObjectTagThreshold)
	fc.c.Op(opI64GeU)
	fc.c.If(tVoid) // inside if/else: miss = missDepth+1, done = doneDepth+1

	fc.c.LocalGet(objReadSlot)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalTee(fc.tmpPtr)
	fc.c.Mem(opI32Load16U, 1, fc.abi.OffObjClassID)
	fc.c.I32Const(int32(fc.abi.ClassArray))
	fc.c.Op(opI32Ne)
	fc.c.BrIf(missDepth + 1)

	fc.c.LocalGet(fc.tmpPtr)
	fc.c.Mem(opI32Load8U, 0, fc.abi.OffObjFastArrayByte)
	fc.c.I32Const(int32(fc.abi.MaskObjFastArray))
	fc.c.Op(opI32And)
	fc.c.Op(opI32Eqz)
	fc.c.BrIf(missDepth + 1)

	fc.c.LocalGet(fc.tmpPtr)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjProp)
	fc.c.Mem(opI64Load, 3, fc.abi.OffPropValue)
	fc.c.LocalSet(fc.tmpRes)

	if !borrowed {
		fc.emitFreeKnownObj(dstSlot, fc.tmpPtr)
	}

	fc.c.LocalGet(fc.tmpRes)
	fc.c.LocalSet(dstSlot)
	fc.c.Br(doneDepth + 1)

	fc.c.Else()

	if fc.abi.StrLenMask != 0 {
		fc.emitGetPrimitiveStringLengthFast(objReadSlot, dstSlot, borrowed, missDepth+1, doneDepth+1)
	} else if missDepth != 0 {
		fc.c.Br(missDepth + 1)
	}

	fc.c.End()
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
	fc.c.LocalGet(objReadSlot)
	fc.c.I64Const(32)
	fc.c.Op(opI64ShrU)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalTee(fc.tmpI0)
	fc.c.I32Const(rtabi.TagString)
	fc.c.Op(opI32Sub)
	fc.c.I32Const(1)
	fc.c.Op(opI32GtU)
	fc.c.BrIf(missLabel)

	fc.c.LocalGet(objReadSlot)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalSet(fc.tmpPtr)

	if fc.abi.OffStrLen == fc.abi.OffRopeLen && fc.abi.StrLenShift == 0 && fc.abi.StrLenMask == 0x7fffffff {
		fc.c.LocalGet(fc.tmpPtr)
		fc.c.Mem(opI32Load, 2, fc.abi.OffStrLen)
		fc.c.I32Const(0x7fffffff)
		fc.c.Op(opI32And)
	} else {
		fc.c.LocalGet(fc.tmpI0)
		fc.c.I32Const(rtabi.TagString)
		fc.c.Op(opI32Eq)
		fc.c.If(tI32)
		fc.c.LocalGet(fc.tmpPtr)
		fc.c.Mem(opI32Load, 2, fc.abi.OffStrLen)

		if fc.abi.StrLenShift != 0 {
			fc.c.I32Const(int32(fc.abi.StrLenShift))
			fc.c.Op(opI32ShrU)
		}

		if fc.abi.StrLenMask != 0xffffffff {
			fc.c.I32Const(int32(fc.abi.StrLenMask))
			fc.c.Op(opI32And)
		}

		fc.c.Else()
		fc.c.LocalGet(fc.tmpPtr)
		fc.c.Mem(opI32Load, 2, fc.abi.OffRopeLen)
		fc.c.End()
	}

	// QuickJS string lengths are bounded by JS_STRING_LEN_MAX (< 2^30), so
	// zero-extending to i64 produces BoxInt32(len) with JS_TAG_INT (0).
	fc.c.Op(opI64ExtendI32U)
	fc.c.LocalSet(fc.tmpRes)

	if !borrowed {
		fc.emitFreeKnownRC(stackObjSlot, fc.tmpPtr, true)
	}

	fc.c.LocalGet(fc.tmpRes)
	fc.c.LocalSet(stackObjSlot)
	fc.c.Br(doneLabel)
}

// buildTAGetHelper emits internal helper $ta_get(objPtr i32, idx i32, cid i32) -> i64.
// Returns the NaN-boxed int32/float64 element on hit, or JSUninitialized on miss.
func buildTAGetHelper(abi *rtabi.ABI) wasmmod.Func {
	const (
		pObj uint32 = 0
		pIdx uint32 = 1
		pCid uint32 = 2
		lTmp uint32 = 3 // i32
		lF64 uint32 = 4 // f64
	)

	c := &wasmmod.Code{}
	emitAddr := func(shift int32) {
		c.LocalGet(pObj)
		c.Mem(opI32Load, 2, abi.OffObjArrayPtr)
		c.LocalGet(pIdx)

		if shift != 0 {
			c.I32Const(shift)
			c.Op(opI32Shl)
		}

		c.Op(opI32Add)
	}

	emitBoxF64 := func() {
		c.LocalGet(lF64)
		c.Op(opI64ReinterpretF64)
		c.U64Const(rtabi.Float64TagAddend << 32)
		c.Op(opI64Sub)
		c.U64Const(rtabi.JSNaN)
		c.LocalGet(lF64)
		c.LocalGet(lF64)
		c.Op(opF64Eq)
		c.Op(opSelect)
	}

	c.Block(tVoid) // $miss

	c.LocalGet(pCid)
	c.I32Const(int32(abi.ClassUint8CArray))
	c.Op(opI32Sub)
	c.LocalTee(lTmp)
	c.I32Const(11)
	c.Op(opI32GtU)
	c.BrIf(0) // -> $miss

	c.LocalGet(pIdx)
	c.LocalGet(pObj)
	c.Mem(opI32Load, 2, abi.OffObjArrayCount)
	c.Op(opI32GeU)
	c.BrIf(0) // -> $miss (OOB, negative idx, detached, shrunk RAB)

	// 8 arms: 0=u8/u8c, 1=i8, 2=i16, 3=u16, 4=i32, 5=u32, 6=f32, 7=f64; 8=$miss.
	for range 8 {
		c.Block(tVoid)
	}

	c.LocalGet(lTmp)
	c.BrTable([]uint32{0, 1, 0, 2, 3, 4, 5, 8, 8, 8, 6, 7}, 8)

	// Arm 0: Uint8 / Uint8C.
	c.End()
	emitAddr(0)
	c.Mem(opI32Load8U, 0, 0)
	c.Op(opI64ExtendI32U)
	c.Op(opReturn)

	// Arm 1: Int8.
	c.End()
	emitAddr(0)
	c.Mem(opI32Load8S, 0, 0)
	c.Op(opI64ExtendI32U)
	c.Op(opReturn)

	// Arm 2: Int16.
	c.End()
	emitAddr(1)
	c.Mem(opI32Load16S, 1, 0)
	c.Op(opI64ExtendI32U)
	c.Op(opReturn)

	// Arm 3: Uint16.
	c.End()
	emitAddr(1)
	c.Mem(opI32Load16U, 1, 0)
	c.Op(opI64ExtendI32U)
	c.Op(opReturn)

	// Arm 4: Int32.
	c.End()
	emitAddr(2)
	c.Mem(opI32Load, 2, 0)
	c.Op(opI64ExtendI32U)
	c.Op(opReturn)

	// Arm 5: Uint32.
	c.End()
	emitAddr(2)
	c.Mem(opI32Load, 2, 0)
	c.LocalTee(lTmp)
	c.I32Const(0)
	c.Op(opI32LtS)
	c.If(tI64)
	c.LocalGet(lTmp)
	c.Op(opF64ConvertI32U)
	c.LocalSet(lF64)
	emitBoxF64()
	c.Else()
	c.LocalGet(lTmp)
	c.Op(opI64ExtendI32U)
	c.End()
	c.Op(opReturn)

	// Arm 6: Float32.
	c.End()
	emitAddr(2)
	c.Mem(opF32Load, 2, 0)
	c.Op(opF64PromoteF32)
	c.LocalSet(lF64)
	emitBoxF64()
	c.Op(opReturn)

	// Arm 7: Float64.
	c.End()
	emitAddr(3)
	c.Mem(opF64Load, 3, 0)
	c.LocalSet(lF64)
	emitBoxF64()
	c.Op(opReturn)

	c.End() // $miss
	c.U64Const(rtabi.JSUninitialized)

	return wasmmod.Func{
		Sig:    rtabi.FuncSig{Params: []rtabi.ValType{rtabi.I32, rtabi.I32, rtabi.I32}, Results: []rtabi.ValType{rtabi.I64}},
		Locals: []byte{tI32, tF64},
		Body:   c,
	}
}

// buildTAPutHelper emits internal helper $ta_put(objPtr i32, idx i32, cid i32, val i64) -> i32.
// Returns 1 on fast-path store, 0 to fall back to qjs_rt_put_array_el.
func buildTAPutHelper(abi *rtabi.ABI) wasmmod.Func {
	const (
		pObj uint32 = 0
		pIdx uint32 = 1
		pCid uint32 = 2
		pVal uint32 = 3
		lTmp uint32 = 4 // i32
		lF64 uint32 = 5 // f64
	)

	c := &wasmmod.Code{}
	emitAddr := func(shift int32) {
		c.LocalGet(pObj)
		c.Mem(opI32Load, 2, abi.OffObjArrayPtr)
		c.LocalGet(pIdx)

		if shift != 0 {
			c.I32Const(shift)
			c.Op(opI32Shl)
		}

		c.Op(opI32Add)
	}

	emitRequireInt := func(missDepth uint32) {
		c.LocalGet(pVal)
		c.U64Const(1 << 32)
		c.Op(opI64GeU)
		c.BrIf(missDepth)
	}

	emitUnboxNum := func(missDepth uint32) {
		c.LocalGet(pVal)
		c.U64Const(1 << 32)
		c.Op(opI64LtU)
		c.If(tF64)
		c.LocalGet(pVal)
		c.Op(opI32WrapI64)
		c.Op(opF64ConvertI32S)
		c.Else()
		c.LocalGet(pVal)
		c.U64Const(rtabi.Float64AddShift)
		c.Op(opI64Add)
		c.U64Const(rtabi.Float64Threshold)
		c.Op(opI64LtU)
		c.BrIf(missDepth + 1) // inside else -> +1 to reach $miss
		c.LocalGet(pVal)
		c.U64Const(rtabi.Float64TagAddend << 32)
		c.Op(opI64Add)
		c.Op(opF64ReinterpretI64)
		c.End()
		c.LocalSet(lF64)
	}

	c.Block(tVoid) // $miss

	c.LocalGet(pCid)
	c.I32Const(int32(abi.ClassUint8CArray))
	c.Op(opI32Sub)
	c.LocalTee(lTmp)
	c.I32Const(11)
	c.Op(opI32GtU)
	c.BrIf(0) // -> $miss

	c.LocalGet(pIdx)
	c.LocalGet(pObj)
	c.Mem(opI32Load, 2, abi.OffObjArrayCount)
	c.Op(opI32GeU)
	c.BrIf(0) // -> $miss

	// Reject immutable ArrayBuffers.
	c.LocalGet(pObj)
	c.Mem(opI32Load, 2, abi.OffObjArrayTypedArray)
	c.Mem(opI32Load, 2, abi.OffTypedArrayBuffer)
	c.Mem(opI32Load, 2, abi.OffObjArrayBuffer)
	c.Mem(opI32Load8U, 0, abi.OffArrayBufferImmutable)
	c.BrIf(0) // -> $miss

	// 6 arms: 0=u8c, 1=i8/u8, 2=i16/u16, 3=i32/u32, 4=f32, 5=f64; 6=$miss.
	for range 6 {
		c.Block(tVoid)
	}

	c.LocalGet(lTmp)
	c.BrTable([]uint32{0, 1, 1, 2, 2, 3, 3, 6, 6, 6, 4, 5}, 6)

	// Arm 0: Uint8C (int32 clamped to [0, 255]). $miss=5.
	c.End()
	emitRequireInt(5)
	emitAddr(0)
	c.LocalGet(pVal)
	c.Op(opI32WrapI64)
	c.LocalTee(lTmp)
	c.I32Const(0)
	c.LocalGet(lTmp)
	c.I32Const(0)
	c.Op(opI32GtS)
	c.Op(opSelect)
	c.LocalTee(lTmp)
	c.I32Const(255)
	c.LocalGet(lTmp)
	c.I32Const(255)
	c.Op(opI32LtS)
	c.Op(opSelect)
	c.Mem(opI32Store8, 0, 0)
	c.I32Const(1)
	c.Op(opReturn)

	// Arm 1: Int8 / Uint8. $miss=4.
	c.End()
	emitRequireInt(4)
	emitAddr(0)
	c.LocalGet(pVal)
	c.Op(opI32WrapI64)
	c.Mem(opI32Store8, 0, 0)
	c.I32Const(1)
	c.Op(opReturn)

	// Arm 2: Int16 / Uint16. $miss=3.
	c.End()
	emitRequireInt(3)
	emitAddr(1)
	c.LocalGet(pVal)
	c.Op(opI32WrapI64)
	c.Mem(opI32Store16, 1, 0)
	c.I32Const(1)
	c.Op(opReturn)

	// Arm 3: Int32 / Uint32. $miss=2.
	c.End()
	emitRequireInt(2)
	emitAddr(2)
	c.LocalGet(pVal)
	c.Op(opI32WrapI64)
	c.Mem(opI32Store, 2, 0)
	c.I32Const(1)
	c.Op(opReturn)

	// Arm 4: Float32. $miss=1.
	c.End()
	emitUnboxNum(1)
	emitAddr(2)
	c.LocalGet(lF64)
	c.Op(opF32DemoteF64)
	c.Mem(opF32Store, 2, 0)
	c.I32Const(1)
	c.Op(opReturn)

	// Arm 5: Float64. $miss=0.
	c.End()
	emitUnboxNum(0)
	emitAddr(3)
	c.LocalGet(lF64)
	c.Mem(opF64Store, 3, 0)
	c.I32Const(1)
	c.Op(opReturn)

	c.End() // $miss
	c.I32Const(0)

	return wasmmod.Func{
		Sig: rtabi.FuncSig{Params: []rtabi.ValType{rtabi.I32, rtabi.I32, rtabi.I32, rtabi.I64},
			Results: []rtabi.ValType{rtabi.I32}},
		Locals: []byte{tI32, tF64},
		Body:   c,
	}
}

// buildArrAppendHelper emits internal helper $arr_append(ctx i32, objPtr i32, idx i32, val i64) -> i32.
// Implements QuickJS's dense JS_CLASS_ARRAY fast append (quickjs.c:20166-20187).
func buildArrAppendHelper(abi *rtabi.ABI) wasmmod.Func {
	const (
		pCtx   uint32 = 0
		pObj   uint32 = 1
		pIdx   uint32 = 2
		pVal   uint32 = 3
		lNew   uint32 = 4 // i32
		lOldLn uint32 = 5 // i64
	)

	c := &wasmmod.Code{}
	c.Block(tVoid) // $miss

	c.LocalGet(pIdx)
	c.LocalGet(pObj)
	c.Mem(opI32Load, 2, abi.OffObjArrayCount)
	c.Op(opI32Ne)
	c.BrIf(0)

	c.LocalGet(pIdx)
	c.I32Const(maxFastArrayAppendIdx)
	c.Op(opI32GeU)
	c.BrIf(0)

	c.LocalGet(pObj)
	c.Mem(opI32Load8U, 0, abi.OffObjFastArrayByte)
	c.I32Const(int32(abi.MaskObjFastArray))
	c.Op(opI32And)
	c.Op(opI32Eqz)
	c.BrIf(0)

	c.LocalGet(pObj)
	c.Mem(opI32Load8U, 0, abi.OffObjExtensibleByte)
	c.I32Const(int32(abi.MaskObjExtensible))
	c.Op(opI32And)
	c.Op(opI32Eqz)
	c.BrIf(0)

	c.LocalGet(pCtx)
	c.Mem(opI32Load8U, 0, abi.OffCtxStdArrayProtoByte)
	c.I32Const(int32(abi.MaskCtxStdArrayProto))
	c.Op(opI32And)
	c.Op(opI32Eqz)
	c.BrIf(0)

	// shape->proto == JS_VALUE_GET_OBJ(ctx->class_proto[JS_CLASS_ARRAY]).
	c.LocalGet(pObj)
	c.Mem(opI32Load, 2, abi.OffObjShape)
	c.Mem(opI32Load, 2, abi.OffShapeProto)
	c.LocalGet(pCtx)
	c.Mem(opI32Load, 2, abi.OffCtxClassProto)
	c.Mem(opI32Load, 2, abi.ClassArray*8)
	c.Op(opI32Ne)
	c.BrIf(0)

	// newLen = idx + 1 <= p->u.array.u1.size.
	c.LocalGet(pIdx)
	c.I32Const(1)
	c.Op(opI32Add)
	c.LocalTee(lNew)
	c.LocalGet(pObj)
	c.Mem(opI32Load, 2, abi.OffObjArraySize)
	c.Op(opI32GtU)
	c.BrIf(0)

	// prop[0].u.value must be JS_TAG_INT.
	c.LocalGet(pObj)
	c.Mem(opI32Load, 2, abi.OffObjProp)
	c.Mem(opI64Load, 3, abi.OffPropValue)
	c.LocalTee(lOldLn)
	c.U64Const(1 << 32)
	c.Op(opI64GeU)
	c.BrIf(0)

	// Store val, update count, update length if newLen > arrayLen.
	emitClearNumElemsUnlessNumber(c, abi, pObj, pVal)

	c.LocalGet(pObj)
	c.Mem(opI32Load, 2, abi.OffObjArrayValues)
	c.LocalGet(pIdx)
	c.I32Const(3)
	c.Op(opI32Shl)
	c.Op(opI32Add)
	c.LocalGet(pVal)
	c.Mem(opI64Store, 3, 0)

	c.LocalGet(pObj)
	c.LocalGet(lNew)
	c.Mem(opI32Store, 2, abi.OffObjArrayCount)

	c.LocalGet(lNew)
	c.LocalGet(lOldLn)
	c.Op(opI32WrapI64)
	c.Op(opI32GtU)
	c.If(tVoid)
	c.LocalGet(pObj)
	c.Mem(opI32Load, 2, abi.OffObjProp)
	c.LocalGet(lNew)
	c.Op(opI64ExtendI32U)
	c.Mem(opI64Store, 3, abi.OffPropValue)
	c.End()

	c.I32Const(1)
	c.Op(opReturn)

	c.End() // $miss
	c.I32Const(0)

	return wasmmod.Func{
		Sig: rtabi.FuncSig{
			Params:  []rtabi.ValType{rtabi.I32, rtabi.I32, rtabi.I32, rtabi.I64},
			Results: []rtabi.ValType{rtabi.I32},
		},
		Locals: []byte{tI32, tI64},
		Body:   c,
	}
}

// emitClearNumElemsUnlessNumber clears JSObject.aot_num_elems of the fast
// array objPtr (i32 local) unless v (NaN-boxed i64 local) is a number. The
// bit says that every element of the array is a number: every store into
// the element storage of a JS_CLASS_ARRAY whose value may not be a number
// must run this first, like qjs_array_note_store in C.
func emitClearNumElemsUnlessNumber(c *wasmmod.Code, abi *rtabi.ABI, objPtr, v uint32) {
	c.LocalGet(v)
	c.U64Const(1 << 32)
	c.Op(opI64LtU)
	c.LocalGet(v)
	c.U64Const(rtabi.Float64AddShift)
	c.Op(opI64Add)
	c.U64Const(rtabi.Float64Threshold)
	c.Op(opI64GeU)
	c.Op(opI32Or)
	c.Op(opI32Eqz)
	c.If(tVoid)
	c.LocalGet(objPtr)
	c.LocalGet(objPtr)
	c.Mem(opI32Load8U, 0, abi.OffObjNumElemsByte)
	c.I32Const(int32(^abi.MaskObjNumElems & 0xff))
	c.Op(opI32And)
	c.Mem(opI32Store8, 0, abi.OffObjNumElemsByte)
	c.End()
}
