package wasmmod

import (
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmenc"
)

// Array push/pop guards of MIR O2 (mir.OpArrayPushOK, mir.OpArrayPopOK):
// the checks of $intr_arr_push and $intr_arr_pop, without the store, so
// that a guard can deopt before the array changes.

// Results of $intr_arr_push_ok.
const (
	ArrPushMiss = 0 // not a plain fast array
	ArrPushRoom = 1 // a plain fast array with room for one more element
	ArrPushFull = 2 // a plain fast array without room (qjs_rt_arr_reserve makes it)
)

// BuildIntrArrPushOK emits $intr_arr_push_ok(ctx i32, thisVal i64) -> i32:
// ArrPushRoom or ArrPushFull when $intr_arr_push's guards other than the
// capacity hold (ArrPushFull when only the capacity fails), else
// ArrPushMiss. It has no side effects.
func BuildIntrArrPushOK(abi *rtabi.ABI) Func {
	return buildIntrArrOK(abi, true)
}

// BuildIntrArrPopOK emits $intr_arr_pop_ok(ctx i32, thisVal i64) -> i32: 1
// when $intr_arr_pop's guards hold, else 0. It has no side effects.
func BuildIntrArrPopOK(abi *rtabi.ABI) Func {
	return buildIntrArrOK(abi, false)
}

func buildIntrArrOK(abi *rtabi.ABI, push bool) Func {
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

	emitFastArrayCommonGuards(c, abi, pCtx, pThis, lPtr, lShape, lCount, lProp, lLen, push)

	if push {
		// The count bound of $intr_arr_push (and of qjs_rt_arr_reserve).
		c.LocalGet(lCount)
		c.I32Const(maxFastArrayAppendIdx)
		c.Op(wasmenc.OpI32GeU)
		c.BrIf(0)

		c.I32Const(ArrPushFull)
		c.I32Const(ArrPushRoom)
		c.LocalGet(lCount)
		c.LocalGet(lPtr)
		c.Mem(wasmenc.OpI32Load, 2, abi.OffObjArraySize)
		c.Op(wasmenc.OpI32GeU)
		c.Op(wasmenc.OpSelect)
	} else {
		c.I32Const(1)
	}

	c.Op(wasmenc.OpReturn)
	c.End() // $miss
	c.I32Const(ArrPushMiss)

	return Func{
		Sig:    rtabi.FuncSig{Params: []rtabi.ValType{rtabi.I32, rtabi.I64}, Results: []rtabi.ValType{rtabi.I32}},
		Locals: []byte{wasmenc.TypeI32, wasmenc.TypeI32, wasmenc.TypeI32, wasmenc.TypeI32, wasmenc.TypeI64},
		Body:   c,
	}
}
