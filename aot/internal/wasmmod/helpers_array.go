package wasmmod

import (
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmenc"
)

// Shared helpers for fast arrays and typed arrays. Hot loops call these
// compact module-internal functions ($ta_get, $ta_put, $arr_append,
// $intr_arr_push, $intr_arr_pop) instead of inlining their bodies, which keeps
// call sites small for Cranelift register allocation while still making zero
// C calls. Each helper returns a sentinel on a guard miss so the caller can
// fall back to the runtime import.

// maxFastArrayAppendIdx bounds the index of an inline fast-array append
// (QuickJS keeps array lengths below 2^31 on this path).
const maxFastArrayAppendIdx = 0x7fffffff

// BuildTAGet emits internal helper $ta_get(objPtr i32, idx i32, cid i32) -> i64.
// Returns the NaN-boxed int32/float64 element on hit, or JSUninitialized on miss.
func BuildTAGet(abi *rtabi.ABI) Func {
	const (
		pObj uint32 = 0
		pIdx uint32 = 1
		pCid uint32 = 2
		lTmp uint32 = 3 // i32
		lF64 uint32 = 4 // f64
	)

	c := &Code{}
	emitAddr := func(shift int32) {
		c.LocalGet(pObj)
		c.Mem(wasmenc.OpI32Load, 2, abi.OffObjArrayPtr)
		c.LocalGet(pIdx)

		if shift != 0 {
			c.I32Const(shift)
			c.Op(wasmenc.OpI32Shl)
		}

		c.Op(wasmenc.OpI32Add)
	}

	emitBoxF64 := func() {
		c.LocalGet(lF64)
		c.Op(wasmenc.OpI64ReinterpretF64)
		c.U64Const(rtabi.Float64TagAddend << 32)
		c.Op(wasmenc.OpI64Sub)
		c.U64Const(rtabi.JSNaN)
		c.LocalGet(lF64)
		c.LocalGet(lF64)
		c.Op(wasmenc.OpF64Eq)
		c.Op(wasmenc.OpSelect)
	}

	c.Block(wasmenc.TypeVoid) // $miss

	c.LocalGet(pCid)
	c.I32Const(int32(abi.ClassUint8CArray))
	c.Op(wasmenc.OpI32Sub)
	c.LocalTee(lTmp)
	c.I32Const(11)
	c.Op(wasmenc.OpI32GtU)
	c.BrIf(0) // -> $miss

	c.LocalGet(pIdx)
	c.LocalGet(pObj)
	c.Mem(wasmenc.OpI32Load, 2, abi.OffObjArrayCount)
	c.Op(wasmenc.OpI32GeU)
	c.BrIf(0) // -> $miss (OOB, negative idx, detached, shrunk RAB)

	// 8 arms: 0=u8/u8c, 1=i8, 2=i16, 3=u16, 4=i32, 5=u32, 6=f32, 7=f64; 8=$miss.
	for range 8 {
		c.Block(wasmenc.TypeVoid)
	}

	c.LocalGet(lTmp)
	c.BrTable([]uint32{0, 1, 0, 2, 3, 4, 5, 8, 8, 8, 6, 7}, 8)

	// Arm 0: Uint8 / Uint8C.
	c.End()
	emitAddr(0)
	c.Mem(wasmenc.OpI32Load8U, 0, 0)
	c.Op(wasmenc.OpI64ExtendI32U)
	c.Op(wasmenc.OpReturn)

	// Arm 1: Int8.
	c.End()
	emitAddr(0)
	c.Mem(wasmenc.OpI32Load8S, 0, 0)
	c.Op(wasmenc.OpI64ExtendI32U)
	c.Op(wasmenc.OpReturn)

	// Arm 2: Int16.
	c.End()
	emitAddr(1)
	c.Mem(wasmenc.OpI32Load16S, 1, 0)
	c.Op(wasmenc.OpI64ExtendI32U)
	c.Op(wasmenc.OpReturn)

	// Arm 3: Uint16.
	c.End()
	emitAddr(1)
	c.Mem(wasmenc.OpI32Load16U, 1, 0)
	c.Op(wasmenc.OpI64ExtendI32U)
	c.Op(wasmenc.OpReturn)

	// Arm 4: Int32.
	c.End()
	emitAddr(2)
	c.Mem(wasmenc.OpI32Load, 2, 0)
	c.Op(wasmenc.OpI64ExtendI32U)
	c.Op(wasmenc.OpReturn)

	// Arm 5: Uint32.
	c.End()
	emitAddr(2)
	c.Mem(wasmenc.OpI32Load, 2, 0)
	c.LocalTee(lTmp)
	c.I32Const(0)
	c.Op(wasmenc.OpI32LtS)
	c.If(wasmenc.TypeI64)
	c.LocalGet(lTmp)
	c.Op(wasmenc.OpF64ConvertI32U)
	c.LocalSet(lF64)
	emitBoxF64()
	c.Else()
	c.LocalGet(lTmp)
	c.Op(wasmenc.OpI64ExtendI32U)
	c.End()
	c.Op(wasmenc.OpReturn)

	// Arm 6: Float32.
	c.End()
	emitAddr(2)
	c.Mem(wasmenc.OpF32Load, 2, 0)
	c.Op(wasmenc.OpF64PromoteF32)
	c.LocalSet(lF64)
	emitBoxF64()
	c.Op(wasmenc.OpReturn)

	// Arm 7: Float64.
	c.End()
	emitAddr(3)
	c.Mem(wasmenc.OpF64Load, 3, 0)
	c.LocalSet(lF64)
	emitBoxF64()
	c.Op(wasmenc.OpReturn)

	c.End() // $miss
	c.U64Const(rtabi.JSUninitialized)

	return Func{
		Sig:    rtabi.FuncSig{Params: []rtabi.ValType{rtabi.I32, rtabi.I32, rtabi.I32}, Results: []rtabi.ValType{rtabi.I64}},
		Locals: []byte{wasmenc.TypeI32, wasmenc.TypeF64},
		Body:   c,
	}
}

// BuildTAPut emits internal helper $ta_put(objPtr i32, idx i32, cid i32, val i64) -> i32.
// Returns 1 on fast-path store, 0 to fall back to qjs_rt_put_array_el.
func BuildTAPut(abi *rtabi.ABI) Func {
	const (
		pObj uint32 = 0
		pIdx uint32 = 1
		pCid uint32 = 2
		pVal uint32 = 3
		lTmp uint32 = 4 // i32
		lF64 uint32 = 5 // f64
	)

	c := &Code{}
	emitAddr := func(shift int32) {
		c.LocalGet(pObj)
		c.Mem(wasmenc.OpI32Load, 2, abi.OffObjArrayPtr)
		c.LocalGet(pIdx)

		if shift != 0 {
			c.I32Const(shift)
			c.Op(wasmenc.OpI32Shl)
		}

		c.Op(wasmenc.OpI32Add)
	}

	emitRequireInt := func(missDepth uint32) {
		c.LocalGet(pVal)
		c.U64Const(1 << 32)
		c.Op(wasmenc.OpI64GeU)
		c.BrIf(missDepth)
	}

	emitUnboxNum := func(missDepth uint32) {
		c.LocalGet(pVal)
		c.U64Const(1 << 32)
		c.Op(wasmenc.OpI64LtU)
		c.If(wasmenc.TypeF64)
		c.LocalGet(pVal)
		c.Op(wasmenc.OpI32WrapI64)
		c.Op(wasmenc.OpF64ConvertI32S)
		c.Else()
		c.LocalGet(pVal)
		c.U64Const(rtabi.Float64AddShift)
		c.Op(wasmenc.OpI64Add)
		c.U64Const(rtabi.Float64Threshold)
		c.Op(wasmenc.OpI64LtU)
		c.BrIf(missDepth + 1) // inside else -> +1 to reach $miss
		c.LocalGet(pVal)
		c.U64Const(rtabi.Float64TagAddend << 32)
		c.Op(wasmenc.OpI64Add)
		c.Op(wasmenc.OpF64ReinterpretI64)
		c.End()
		c.LocalSet(lF64)
	}

	c.Block(wasmenc.TypeVoid) // $miss

	c.LocalGet(pCid)
	c.I32Const(int32(abi.ClassUint8CArray))
	c.Op(wasmenc.OpI32Sub)
	c.LocalTee(lTmp)
	c.I32Const(11)
	c.Op(wasmenc.OpI32GtU)
	c.BrIf(0) // -> $miss

	c.LocalGet(pIdx)
	c.LocalGet(pObj)
	c.Mem(wasmenc.OpI32Load, 2, abi.OffObjArrayCount)
	c.Op(wasmenc.OpI32GeU)
	c.BrIf(0) // -> $miss

	// Reject immutable ArrayBuffers.
	c.LocalGet(pObj)
	c.Mem(wasmenc.OpI32Load, 2, abi.OffObjArrayTypedArray)
	c.Mem(wasmenc.OpI32Load, 2, abi.OffTypedArrayBuffer)
	c.Mem(wasmenc.OpI32Load, 2, abi.OffObjArrayBuffer)
	c.Mem(wasmenc.OpI32Load8U, 0, abi.OffArrayBufferImmutable)
	c.BrIf(0) // -> $miss

	// 6 arms: 0=u8c, 1=i8/u8, 2=i16/u16, 3=i32/u32, 4=f32, 5=f64; 6=$miss.
	for range 6 {
		c.Block(wasmenc.TypeVoid)
	}

	c.LocalGet(lTmp)
	c.BrTable([]uint32{0, 1, 1, 2, 2, 3, 3, 6, 6, 6, 4, 5}, 6)

	// Arm 0: Uint8C (int32 clamped to [0, 255]). $miss=5.
	c.End()
	emitRequireInt(5)
	emitAddr(0)
	c.LocalGet(pVal)
	c.Op(wasmenc.OpI32WrapI64)
	c.LocalTee(lTmp)
	c.I32Const(0)
	c.LocalGet(lTmp)
	c.I32Const(0)
	c.Op(wasmenc.OpI32GtS)
	c.Op(wasmenc.OpSelect)
	c.LocalTee(lTmp)
	c.I32Const(255)
	c.LocalGet(lTmp)
	c.I32Const(255)
	c.Op(wasmenc.OpI32LtS)
	c.Op(wasmenc.OpSelect)
	c.Mem(wasmenc.OpI32Store8, 0, 0)
	c.I32Const(1)
	c.Op(wasmenc.OpReturn)

	// Arm 1: Int8 / Uint8. $miss=4.
	c.End()
	emitRequireInt(4)
	emitAddr(0)
	c.LocalGet(pVal)
	c.Op(wasmenc.OpI32WrapI64)
	c.Mem(wasmenc.OpI32Store8, 0, 0)
	c.I32Const(1)
	c.Op(wasmenc.OpReturn)

	// Arm 2: Int16 / Uint16. $miss=3.
	c.End()
	emitRequireInt(3)
	emitAddr(1)
	c.LocalGet(pVal)
	c.Op(wasmenc.OpI32WrapI64)
	c.Mem(wasmenc.OpI32Store16, 1, 0)
	c.I32Const(1)
	c.Op(wasmenc.OpReturn)

	// Arm 3: Int32 / Uint32. $miss=2.
	c.End()
	emitRequireInt(2)
	emitAddr(2)
	c.LocalGet(pVal)
	c.Op(wasmenc.OpI32WrapI64)
	c.Mem(wasmenc.OpI32Store, 2, 0)
	c.I32Const(1)
	c.Op(wasmenc.OpReturn)

	// Arm 4: Float32. $miss=1.
	c.End()
	emitUnboxNum(1)
	emitAddr(2)
	c.LocalGet(lF64)
	c.Op(wasmenc.OpF32DemoteF64)
	c.Mem(wasmenc.OpF32Store, 2, 0)
	c.I32Const(1)
	c.Op(wasmenc.OpReturn)

	// Arm 5: Float64. $miss=0.
	c.End()
	emitUnboxNum(0)
	emitAddr(3)
	c.LocalGet(lF64)
	c.Mem(wasmenc.OpF64Store, 3, 0)
	c.I32Const(1)
	c.Op(wasmenc.OpReturn)

	c.End() // $miss
	c.I32Const(0)

	return Func{
		Sig: rtabi.FuncSig{Params: []rtabi.ValType{rtabi.I32, rtabi.I32, rtabi.I32, rtabi.I64},
			Results: []rtabi.ValType{rtabi.I32}},
		Locals: []byte{wasmenc.TypeI32, wasmenc.TypeF64},
		Body:   c,
	}
}

// BuildArrAppend emits internal helper $arr_append(ctx i32, objPtr i32, idx i32, val i64) -> i32.
// Implements QuickJS's dense JS_CLASS_ARRAY fast append (quickjs.c:20166-20187).
func BuildArrAppend(abi *rtabi.ABI) Func {
	const (
		pCtx   uint32 = 0
		pObj   uint32 = 1
		pIdx   uint32 = 2
		pVal   uint32 = 3
		lNew   uint32 = 4 // i32
		lOldLn uint32 = 5 // i64
	)

	c := &Code{}
	c.Block(wasmenc.TypeVoid) // $miss

	c.LocalGet(pIdx)
	c.LocalGet(pObj)
	c.Mem(wasmenc.OpI32Load, 2, abi.OffObjArrayCount)
	c.Op(wasmenc.OpI32Ne)
	c.BrIf(0)

	c.LocalGet(pIdx)
	c.I32Const(maxFastArrayAppendIdx)
	c.Op(wasmenc.OpI32GeU)
	c.BrIf(0)

	c.LocalGet(pObj)
	c.Mem(wasmenc.OpI32Load8U, 0, abi.OffObjFastArrayByte)
	c.I32Const(int32(abi.MaskObjFastArray))
	c.Op(wasmenc.OpI32And)
	c.Op(wasmenc.OpI32Eqz)
	c.BrIf(0)

	c.LocalGet(pObj)
	c.Mem(wasmenc.OpI32Load8U, 0, abi.OffObjExtensibleByte)
	c.I32Const(int32(abi.MaskObjExtensible))
	c.Op(wasmenc.OpI32And)
	c.Op(wasmenc.OpI32Eqz)
	c.BrIf(0)

	c.LocalGet(pCtx)
	c.Mem(wasmenc.OpI32Load8U, 0, abi.OffCtxStdArrayProtoByte)
	c.I32Const(int32(abi.MaskCtxStdArrayProto))
	c.Op(wasmenc.OpI32And)
	c.Op(wasmenc.OpI32Eqz)
	c.BrIf(0)

	// shape->proto == JS_VALUE_GET_OBJ(ctx->class_proto[JS_CLASS_ARRAY]).
	c.LocalGet(pObj)
	c.Mem(wasmenc.OpI32Load, 2, abi.OffObjShape)
	c.Mem(wasmenc.OpI32Load, 2, abi.OffShapeProto)
	c.LocalGet(pCtx)
	c.Mem(wasmenc.OpI32Load, 2, abi.OffCtxClassProto)
	c.Mem(wasmenc.OpI32Load, 2, abi.ClassArray*8)
	c.Op(wasmenc.OpI32Ne)
	c.BrIf(0)

	// newLen = idx + 1 <= p->u.array.u1.size.
	c.LocalGet(pIdx)
	c.I32Const(1)
	c.Op(wasmenc.OpI32Add)
	c.LocalTee(lNew)
	c.LocalGet(pObj)
	c.Mem(wasmenc.OpI32Load, 2, abi.OffObjArraySize)
	c.Op(wasmenc.OpI32GtU)
	c.BrIf(0)

	// prop[0].u.value must be JS_TAG_INT.
	c.LocalGet(pObj)
	c.Mem(wasmenc.OpI32Load, 2, abi.OffObjProp)
	c.Mem(wasmenc.OpI64Load, 3, abi.OffPropValue)
	c.LocalTee(lOldLn)
	c.U64Const(1 << 32)
	c.Op(wasmenc.OpI64GeU)
	c.BrIf(0)

	// Store val, update count, update length if newLen > arrayLen.
	EmitClearNumElemsUnlessNumber(c, abi, pObj, pVal)

	c.LocalGet(pObj)
	c.Mem(wasmenc.OpI32Load, 2, abi.OffObjArrayValues)
	c.LocalGet(pIdx)
	c.I32Const(3)
	c.Op(wasmenc.OpI32Shl)
	c.Op(wasmenc.OpI32Add)
	c.LocalGet(pVal)
	c.Mem(wasmenc.OpI64Store, 3, 0)

	c.LocalGet(pObj)
	c.LocalGet(lNew)
	c.Mem(wasmenc.OpI32Store, 2, abi.OffObjArrayCount)

	c.LocalGet(lNew)
	c.LocalGet(lOldLn)
	c.Op(wasmenc.OpI32WrapI64)
	c.Op(wasmenc.OpI32GtU)
	c.If(wasmenc.TypeVoid)
	c.LocalGet(pObj)
	c.Mem(wasmenc.OpI32Load, 2, abi.OffObjProp)
	c.LocalGet(lNew)
	c.Op(wasmenc.OpI64ExtendI32U)
	c.Mem(wasmenc.OpI64Store, 3, abi.OffPropValue)
	c.End()

	c.I32Const(1)
	c.Op(wasmenc.OpReturn)

	c.End() // $miss
	c.I32Const(0)

	return Func{
		Sig: rtabi.FuncSig{
			Params:  []rtabi.ValType{rtabi.I32, rtabi.I32, rtabi.I32, rtabi.I64},
			Results: []rtabi.ValType{rtabi.I32},
		},
		Locals: []byte{wasmenc.TypeI32, wasmenc.TypeI64},
		Body:   c,
	}
}

// BuildIntrArrPush emits shared helper $intr_arr_push(ctx i32, thisVal i64, val i64) -> i64.
// Returns BoxInt32(newLen) on fast-path dense append (caller handles RC ownership of val),
// or JSUninitialized on any guard miss (including full capacity) with zero side effects.
func BuildIntrArrPush(abi *rtabi.ABI) Func {
	const (
		pCtx   uint32 = 0
		pThis  uint32 = 1
		pVal   uint32 = 2
		lPtr   uint32 = 3 // i32
		lShape uint32 = 4 // i32
		lCount uint32 = 5 // i32
		lProp  uint32 = 6 // i32
		lLen   uint32 = 7 // i64
	)

	c := &Code{}
	c.Block(wasmenc.TypeVoid) // $miss

	emitFastArrayCommonGuards(c, abi, pCtx, pThis, lPtr, lShape, lCount, lProp, lLen, true)

	// Guard count < maxFastArrayAppendIdx && count < u.array.u1.size.
	c.LocalGet(lCount)
	c.I32Const(maxFastArrayAppendIdx)
	c.Op(wasmenc.OpI32GeU)
	c.LocalGet(lCount)
	c.LocalGet(lPtr)
	c.Mem(wasmenc.OpI32Load, 2, abi.OffObjArraySize)
	c.Op(wasmenc.OpI32GeU)
	c.Op(wasmenc.OpI32Or)
	c.BrIf(0)

	// Store val into values[count], bump count and logical prop[0].u.value.
	EmitClearNumElemsUnlessNumber(c, abi, lPtr, pVal)

	c.LocalGet(lPtr)
	c.Mem(wasmenc.OpI32Load, 2, abi.OffObjArrayValues)
	c.LocalGet(lCount)
	c.I32Const(3)
	c.Op(wasmenc.OpI32Shl)
	c.Op(wasmenc.OpI32Add)
	c.LocalGet(pVal)
	c.Mem(wasmenc.OpI64Store, 3, 0)

	c.LocalGet(lCount)
	c.I32Const(1)
	c.Op(wasmenc.OpI32Add)
	c.LocalSet(lCount)

	c.LocalGet(lPtr)
	c.LocalGet(lCount)
	c.Mem(wasmenc.OpI32Store, 2, abi.OffObjArrayCount)

	c.LocalGet(lProp)
	c.LocalGet(lCount)
	c.Op(wasmenc.OpI64ExtendI32U)
	c.Mem(wasmenc.OpI64Store, 3, abi.OffPropValue)

	c.LocalGet(lCount)
	c.Op(wasmenc.OpI64ExtendI32U)
	c.Op(wasmenc.OpReturn)

	c.End() // $miss
	c.U64Const(rtabi.JSUninitialized)

	return Func{
		Sig:    rtabi.FuncSig{Params: []rtabi.ValType{rtabi.I32, rtabi.I64, rtabi.I64}, Results: []rtabi.ValType{rtabi.I64}},
		Locals: []byte{wasmenc.TypeI32, wasmenc.TypeI32, wasmenc.TypeI32, wasmenc.TypeI32, wasmenc.TypeI64},
		Body:   c,
	}
}

// BuildIntrArrPop emits shared helper $intr_arr_pop(ctx i32, thisVal i64) -> i64.
// Returns the popped element (with transferred RC ownership) or JSUndefined when empty,
// or JSUninitialized on any guard miss with zero side effects.
func BuildIntrArrPop(abi *rtabi.ABI) Func {
	const (
		pCtx   uint32 = 0
		pThis  uint32 = 1
		lPtr   uint32 = 2 // i32
		lShape uint32 = 3 // i32
		lCount uint32 = 4 // i32
		lProp  uint32 = 5 // i32
		lLen   uint32 = 6 // i64
	)

	c := &Code{}
	c.Block(wasmenc.TypeVoid) // $miss

	emitFastArrayCommonGuards(c, abi, pCtx, pThis, lPtr, lShape, lCount, lProp, lLen, false)

	// Empty fast array with writable length & std_array_prototype -> JSUndefined.
	c.LocalGet(lCount)
	c.Op(wasmenc.OpI32Eqz)
	c.If(wasmenc.TypeVoid)
	c.U64Const(rtabi.JSUndefined)
	c.Op(wasmenc.OpReturn)
	c.End()

	// Non-empty dense array: decrement count, update prop[0], transfer values[count-1].
	c.LocalGet(lCount)
	c.I32Const(1)
	c.Op(wasmenc.OpI32Sub)
	c.LocalSet(lCount)

	c.LocalGet(lPtr)
	c.LocalGet(lCount)
	c.Mem(wasmenc.OpI32Store, 2, abi.OffObjArrayCount)

	c.LocalGet(lProp)
	c.LocalGet(lCount)
	c.Op(wasmenc.OpI64ExtendI32U)
	c.Mem(wasmenc.OpI64Store, 3, abi.OffPropValue)

	c.LocalGet(lPtr)
	c.Mem(wasmenc.OpI32Load, 2, abi.OffObjArrayValues)
	c.LocalGet(lCount)
	c.I32Const(3)
	c.Op(wasmenc.OpI32Shl)
	c.Op(wasmenc.OpI32Add)
	c.Mem(wasmenc.OpI64Load, 3, 0)
	c.Op(wasmenc.OpReturn)

	c.End() // $miss
	c.U64Const(rtabi.JSUninitialized)

	return Func{
		Sig:    rtabi.FuncSig{Params: []rtabi.ValType{rtabi.I32, rtabi.I64}, Results: []rtabi.ValType{rtabi.I64}},
		Locals: []byte{wasmenc.TypeI32, wasmenc.TypeI32, wasmenc.TypeI32, wasmenc.TypeI32, wasmenc.TypeI64},
		Body:   c,
	}
}

// EmitClearNumElemsUnlessNumber clears JSObject.aot_num_elems of the fast
// array objPtr (i32 local) unless v (NaN-boxed i64 local) is a number. The
// bit says that every element of the array is a number: every store into
// the element storage of a JS_CLASS_ARRAY whose value may not be a number
// must run this first, like qjs_array_note_store in C.
func EmitClearNumElemsUnlessNumber(c *Code, abi *rtabi.ABI, objPtr, v uint32) {
	c.LocalGet(v)
	c.U64Const(1 << 32)
	c.Op(wasmenc.OpI64LtU)
	c.LocalGet(v)
	c.U64Const(rtabi.Float64AddShift)
	c.Op(wasmenc.OpI64Add)
	c.U64Const(rtabi.Float64Threshold)
	c.Op(wasmenc.OpI64GeU)
	c.Op(wasmenc.OpI32Or)
	c.Op(wasmenc.OpI32Eqz)
	c.If(wasmenc.TypeVoid)
	c.LocalGet(objPtr)
	c.LocalGet(objPtr)
	c.Mem(wasmenc.OpI32Load8U, 0, abi.OffObjNumElemsByte)
	c.I32Const(int32(^abi.MaskObjNumElems & 0xff))
	c.Op(wasmenc.OpI32And)
	c.Mem(wasmenc.OpI32Store8, 0, abi.OffObjNumElemsByte)
	c.End()
}

// emitFastArrayCommonGuards validates that pThis is a dense fast JS_CLASS_ARRAY
// with standard Array.prototype, writable `length`, and boxed int32 `length == count`,
// branching to label 0 ($miss) otherwise.
func emitFastArrayCommonGuards(
	c *Code,
	abi *rtabi.ABI,
	pCtx, pThis, lPtr, lShape, lCount, lProp, lLen uint32,
	requireExtensible bool,
) {
	// 1. JS_TAG_OBJECT.
	c.LocalGet(pThis)
	c.U64Const(rtabi.ObjectTagThreshold)
	c.Op(wasmenc.OpI64LtU)
	c.BrIf(0)

	// 2. class_id == JS_CLASS_ARRAY.
	c.LocalGet(pThis)
	c.Op(wasmenc.OpI32WrapI64)
	c.LocalTee(lPtr)
	c.Mem(wasmenc.OpI32Load16U, 1, abi.OffObjClassID)
	c.I32Const(int32(abi.ClassArray))
	c.Op(wasmenc.OpI32Ne)
	c.BrIf(0)

	// 3. fast_array == 1 (and extensible == 1 for push).
	c.LocalGet(lPtr)
	c.Mem(wasmenc.OpI32Load8U, 0, abi.OffObjFastArrayByte)
	c.I32Const(int32(abi.MaskObjFastArray))
	c.Op(wasmenc.OpI32And)
	c.Op(wasmenc.OpI32Eqz)
	c.BrIf(0)

	if requireExtensible {
		c.LocalGet(lPtr)
		c.Mem(wasmenc.OpI32Load8U, 0, abi.OffObjExtensibleByte)
		c.I32Const(int32(abi.MaskObjExtensible))
		c.Op(wasmenc.OpI32And)
		c.Op(wasmenc.OpI32Eqz)
		c.BrIf(0)
	}

	// 4. ctx->std_array_prototype == 1.
	c.LocalGet(pCtx)
	c.Mem(wasmenc.OpI32Load8U, 0, abi.OffCtxStdArrayProtoByte)
	c.I32Const(int32(abi.MaskCtxStdArrayProto))
	c.Op(wasmenc.OpI32And)
	c.Op(wasmenc.OpI32Eqz)
	c.BrIf(0)

	// 5. shape->proto == JS_VALUE_GET_OBJ(ctx->class_proto[JS_CLASS_ARRAY]).
	c.LocalGet(lPtr)
	c.Mem(wasmenc.OpI32Load, 2, abi.OffObjShape)
	c.LocalTee(lShape)
	c.Mem(wasmenc.OpI32Load, 2, abi.OffShapeProto)
	c.LocalGet(pCtx)
	c.Mem(wasmenc.OpI32Load, 2, abi.OffCtxClassProto)
	c.Mem(wasmenc.OpI32Load, 2, abi.ClassArray*8)
	c.Op(wasmenc.OpI32Ne)
	c.BrIf(0)

	// 6. get_shape_prop(shape)[0].flags & JS_PROP_WRITABLE (writable `length`).
	c.LocalGet(lShape)
	c.LocalGet(lShape)
	c.Mem(wasmenc.OpI32Load, 2, abi.OffShapeProto-20) // prop_hash_mask
	c.I32Const(1)
	c.Op(wasmenc.OpI32Add)
	c.I32Const(2)
	c.Op(wasmenc.OpI32Shl)
	c.Op(wasmenc.OpI32Add)
	c.Mem(wasmenc.OpI32Load, 2, abi.OffShapeID+4) // prop[0] word 0 (hash_next:26 | flags:6)
	c.I32Const(rtabi.JSPropWritableMask)
	c.Op(wasmenc.OpI32And)
	c.Op(wasmenc.OpI32Eqz)
	c.BrIf(0)

	// 7. prop[0].u.value is JS_TAG_INT and equals u.array.count (no holes / extended length).
	c.LocalGet(lPtr)
	c.Mem(wasmenc.OpI32Load, 2, abi.OffObjProp)
	c.LocalTee(lProp)
	c.Mem(wasmenc.OpI64Load, 3, abi.OffPropValue)
	c.LocalTee(lLen)
	c.U64Const(1 << 32)
	c.Op(wasmenc.OpI64GeU)
	c.BrIf(0)

	c.LocalGet(lPtr)
	c.Mem(wasmenc.OpI32Load, 2, abi.OffObjArrayCount)
	c.LocalTee(lCount)
	c.LocalGet(lLen)
	c.Op(wasmenc.OpI32WrapI64)
	c.Op(wasmenc.OpI32Ne)
	c.BrIf(0)
}
