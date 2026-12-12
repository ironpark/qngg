package codegen

import (
	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmenc"
	"github.com/ironpark/qngg/aot/internal/wasmmod"
)

// Array.prototype.push and pop intrinsics (opt.Intrinsics, M4.5): the
// guards (OpArrayPushOK, OpArrayPopOK) run baseline's checks without the
// store ($intr_arr_push_ok, $intr_arr_pop_ok), a full array getting room
// from qjs_rt_arr_reserve; OpArrayPush and OpArrayPop then call
// $intr_arr_push and $intr_arr_pop, which the guards made succeed.

// useArrayHelper makes the module have helper h.
func (g *gen) useArrayHelper(h wasmmod.HelperID) {
	g.needMemory = true

	abi := g.abi

	g.in.Module.UseHelper(h, func() wasmmod.Func {
		switch h {
		case wasmmod.HelperIntrArrPush:
			return wasmmod.BuildIntrArrPush(abi)
		case wasmmod.HelperIntrArrPop:
			return wasmmod.BuildIntrArrPop(abi)
		case wasmmod.HelperIntrArrPushOK:
			return wasmmod.BuildIntrArrPushOK(abi)
		default:
			return wasmmod.BuildIntrArrPopOK(abi)
		}
	})
}

// arrayIntrinsic lowers an array push or pop op.
func (g *gen) arrayIntrinsic(v *mir.Value) {
	c := g.c
	a := v.Args

	switch v.Op {
	case mir.OpArrayPushOK:
		g.useArrayHelper(wasmmod.HelperIntrArrPushOK)
		c.LocalGet(paramCtx)
		g.get(a[0])
		c.CallHelper(wasmmod.HelperIntrArrPushOK)
		c.LocalTee(g.tmpI0)
		c.I32Const(wasmmod.ArrPushFull)
		g.op(wasmenc.OpI32Eq)
		c.If(wasmenc.TypeI32)
		c.LocalGet(paramCtx)
		g.get(a[0])
		g.call(rtabi.ArrReserve)
		c.I32Const(0)
		g.op(wasmenc.OpI32Ne)
		c.Else()
		c.LocalGet(g.tmpI0)
		c.End()
		g.set(v)
	case mir.OpArrayPush:
		g.useArrayHelper(wasmmod.HelperIntrArrPush)
		c.LocalGet(paramCtx)
		g.get(a[0])
		g.get(a[1])
		c.CallHelper(wasmmod.HelperIntrArrPush)
		c.LocalTee(g.tmpL0)
		c.U64Const(rtabi.JSUninitialized)
		g.op(wasmenc.OpI64Eq)
		c.If(wasmenc.TypeVoid)
		g.op(wasmenc.OpUnreachable) // OpArrayPushOK said it would not miss
		c.End()
		// The array holds the value's bits now: a reference of its own.
		g.dupVal(a[1])
		c.LocalGet(g.tmpL0)
		g.set(v)
	case mir.OpArrayPopOK:
		g.useArrayHelper(wasmmod.HelperIntrArrPopOK)
		c.LocalGet(paramCtx)
		g.get(a[0])
		c.CallHelper(wasmmod.HelperIntrArrPopOK)
		g.set(v)
	case mir.OpArrayPop:
		// The element's reference moves to the result.
		g.useArrayHelper(wasmmod.HelperIntrArrPop)
		c.LocalGet(paramCtx)
		g.get(a[0])
		c.CallHelper(wasmmod.HelperIntrArrPop)
		g.set(v)
	default:
	}
}
