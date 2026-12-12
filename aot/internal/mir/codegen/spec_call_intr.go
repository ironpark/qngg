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

// methodIntrinsic lowers the receiver checks and the code unit load for
// charCodeAt. The tag check must precede any read through the receiver.
func (g *gen) methodIntrinsic(v *mir.Value) {
	c, abi := g.c, g.abi
	x := v.Args[0]

	switch v.Op {
	case mir.OpIsBytecodeFunc:
		g.get(x)
		c.U64Const(rtabi.ObjectTagThreshold)
		g.op(wasmenc.OpI64GeU)
		g.ifType(wasmenc.TypeI32)
		g.objPtr(x)
		g.mem(wasmenc.OpI32Load16U, 1, abi.OffObjClassID)
		c.I32Const(int32(abi.ClassBytecodeFunction))
		g.op(wasmenc.OpI32Eq)
		c.Else()
		c.I32Const(0)
		g.end()
	case mir.OpCharCodeAtOK:
		g.charCodeAtStringOK(x)
		g.isIntTag(v.Args[1])
		g.op(wasmenc.OpI32And)
	case mir.OpCharCodeAt:
		g.charCodeAt(x, v.Args[1])
	default:
	}

	g.set(v)
}

// charCodeAtStringOK accepts a flat string or a rope QuickJS has
// linearized. js_linearize_string_rope caches the whole string in left
// and never changes it again. An ordinary rope can have a flat left
// child too, so require it to span the full length.
func (g *gen) charCodeAtStringOK(x *mir.Value) {
	c, abi := g.c, g.abi
	normal := func() {
		g.mem(wasmenc.OpI32Load8U, 0, abi.OffStrKindByte)
		c.I32Const(int32(abi.MaskStrKind))
		g.op(wasmenc.OpI32And, wasmenc.OpI32Eqz)
	}

	g.get(x)
	c.I64Const(32)
	g.op(wasmenc.OpI64ShrU, wasmenc.OpI32WrapI64)
	c.LocalTee(g.tmpI0)
	c.I32Const(rtabi.TagString)
	g.op(wasmenc.OpI32Eq)
	g.ifType(wasmenc.TypeI32)
	g.objPtr(x)
	normal()
	c.Else()

	if abi.OffRopeLeft != 0 {
		c.LocalGet(g.tmpI0)
		c.I32Const(rtabi.TagStringRope)
		g.op(wasmenc.OpI32Eq)
		g.ifType(wasmenc.TypeI32)
		g.objPtr(x)
		g.mem(wasmenc.OpI64Load, 3, abi.OffRopeLeft)
		c.LocalTee(g.tmpL0)
		c.I64Const(32)
		g.op(wasmenc.OpI64ShrU, wasmenc.OpI32WrapI64)
		c.I32Const(rtabi.TagString)
		g.op(wasmenc.OpI32Eq)
		g.ifType(wasmenc.TypeI32)
		c.LocalGet(g.tmpL0)
		g.op(wasmenc.OpI32WrapI64)
		c.LocalTee(g.tmpPtr)
		normal()
		c.LocalGet(g.tmpPtr)
		g.flatStringLen()
		g.objPtr(x)
		g.mem(wasmenc.OpI32Load, 2, abi.OffRopeLen)
		g.op(wasmenc.OpI32Eq, wasmenc.OpI32And)
		c.Else()
		c.I32Const(0)
		g.end()
		c.Else()
		c.I32Const(0)
		g.end()
	} else {
		c.I32Const(0)
	}

	g.end()
}

// flatStringLen replaces a JSString pointer on the stack with its length.
func (g *gen) flatStringLen() {
	c, abi := g.c, g.abi

	g.mem(wasmenc.OpI32Load, 2, abi.OffStrLen)

	if abi.StrLenShift != 0 {
		c.I32Const(int32(abi.StrLenShift))
		g.op(wasmenc.OpI32ShrU)
	}

	if abi.StrLenMask != 0xffffffff {
		c.I32Const(int32(abi.StrLenMask))
		g.op(wasmenc.OpI32And)
	}
}

// charCodeAt pushes a boxed code unit of a flat Latin-1 or UTF-16 string.
func (g *gen) charCodeAt(str, idx *mir.Value) {
	c, abi := g.c, g.abi

	g.get(idx)
	g.op(wasmenc.OpI32WrapI64)
	c.LocalTee(g.tmpI0)

	if abi.OffRopeLeft != 0 {
		g.get(str)
		c.I64Const(32)
		g.op(wasmenc.OpI64ShrU, wasmenc.OpI32WrapI64)
		c.I32Const(rtabi.TagStringRope)
		g.op(wasmenc.OpI32Eq)
		g.ifType(wasmenc.TypeI32)
		g.objPtr(str)
		g.mem(wasmenc.OpI32Load, 2, abi.OffRopeLeft)
		c.Else()
		g.objPtr(str)
		g.end()
	} else {
		g.objPtr(str)
	}

	c.LocalTee(g.tmpPtr)
	g.flatStringLen()
	g.op(wasmenc.OpI32GeU) // also catches negative indices
	g.ifType(wasmenc.TypeI64)
	c.U64Const(rtabi.JSNaN)
	c.Else()
	c.LocalGet(g.tmpPtr)
	g.mem(wasmenc.OpI32Load8U, 0, abi.OffStrIsWideByte)
	c.I32Const(int32(abi.MaskStrIsWide))
	g.op(wasmenc.OpI32And)
	g.ifType(wasmenc.TypeI32)
	c.LocalGet(g.tmpPtr)
	c.LocalGet(g.tmpI0)
	c.I32Const(1)
	g.op(wasmenc.OpI32Shl, wasmenc.OpI32Add)
	g.mem(wasmenc.OpI32Load16U, 1, abi.OffStrBuf8)
	c.Else()
	c.LocalGet(g.tmpPtr)
	c.LocalGet(g.tmpI0)
	g.op(wasmenc.OpI32Add)
	g.mem(wasmenc.OpI32Load8U, 0, abi.OffStrBuf8)
	g.end()
	g.op(wasmenc.OpI64ExtendI32U)
	g.end()
}
