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
		fc.mod.UseHelper(wasmmod.HelperTAGet, func() wasmmod.Func { return wasmmod.BuildTAGet(fc.abi) })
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
		wasmmod.EmitClearNumElemsUnlessNumber(fc.c, fc.abi, fc.tmpPtr, fc.stackSlot[valIdx])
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
	fc.mod.UseHelper(wasmmod.HelperArrAppend, func() wasmmod.Func { return wasmmod.BuildArrAppend(fc.abi) })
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
		fc.mod.UseHelper(wasmmod.HelperTAPut, func() wasmmod.Func { return wasmmod.BuildTAPut(fc.abi) })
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
