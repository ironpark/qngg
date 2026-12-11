package codegen

import (
	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmenc"
	"github.com/ironpark/qngg/aot/internal/wasmmod"
)

// Element and length fast paths (baseline's array.go): dense
// JS_CLASS_ARRAY reads and in-bounds writes inline, appends and typed
// arrays through the module's $arr_append, $ta_get and $ta_put helpers,
// array and string lengths inline. Stores of values that may not be
// numbers clear the array's aot_num_elems bit first, as baseline and
// qjs_array_note_store do.

// guardObjIntKey branches to label slow unless obj is an object and key
// an int32; it leaves the object pointer in fx.i1, the index in fx.i2 and
// the class id in fx.i3 (baseline's emitGuardObjAndIntKey).
func (g *gen) guardObjIntKey(obj, key *mir.Value, slow int) {
	c := g.c

	g.get(obj)
	c.U64Const(rtabi.ObjectTagThreshold)
	g.op(wasmenc.OpI64LtU)

	if !isInt(key) {
		g.get(key)
		c.U64Const(1 << 32)
		g.op(wasmenc.OpI64GeU, wasmenc.OpI32Or)
	}

	g.brIf(slow)

	g.get(obj)
	g.op(wasmenc.OpI32WrapI64)
	c.LocalTee(g.fx.i1)
	g.mem(wasmenc.OpI32Load16U, 1, g.abi.OffObjClassID)
	c.LocalSet(g.fx.i3)
	g.int32Of(key)
	c.LocalSet(g.fx.i2)
}

// arrayFast reports whether element fast paths apply to obj[key].
func (g *gen) arrayFast(obj, key *mir.Value) bool {
	return g.opt.EnableArrayFastPath && obj.Type&mir.TObject != 0 && key.Type&mir.TInt32 != 0
}

// fastGetElem lowers obj[key] (obj and key borrowed).
func (g *gen) fastGetElem(v *mir.Value) bool {
	obj, key := v.Args[0], v.Args[1]
	if !g.arrayFast(obj, key) {
		return false
	}

	c := g.c
	abi := g.abi

	done := g.blk(wasmenc.TypeVoid)
	slow := g.blk(wasmenc.TypeVoid)

	g.guardObjIntKey(obj, key, slow)

	// A dense array: count > 0 implies fast_array and no holes.
	c.LocalGet(g.fx.i3)
	c.I32Const(int32(abi.ClassArray))
	g.op(wasmenc.OpI32Eq)
	g.iff(wasmenc.TypeVoid)
	c.LocalGet(g.fx.i2)
	c.LocalGet(g.fx.i1)
	g.mem(wasmenc.OpI32Load, 2, abi.OffObjArrayCount)
	g.op(wasmenc.OpI32GeU)
	g.brIf(slow)
	c.LocalGet(g.fx.i1)
	g.mem(wasmenc.OpI32Load, 2, abi.OffObjArrayValues)
	c.LocalGet(g.fx.i2)
	c.I32Const(3)
	g.op(wasmenc.OpI32Shl, wasmenc.OpI32Add)
	g.mem(wasmenc.OpI64Load, 3, 0)
	c.LocalSet(g.fx.l0)
	g.dupIfRC(g.fx.l0)
	c.LocalGet(g.fx.l0)
	g.set(v)
	g.br(done)
	g.end()

	if abi.HasContiguousTypedArrays() {
		g.useHelper(wasmmod.HelperTAGet)
		c.LocalGet(g.fx.i1)
		c.LocalGet(g.fx.i2)
		c.LocalGet(g.fx.i3)
		c.CallHelper(wasmmod.HelperTAGet)
		c.LocalTee(g.fx.l0)
		c.U64Const(rtabi.JSUninitialized)
		g.op(wasmenc.OpI64Eq)
		g.brIf(slow)
		// A typed array element is an int32 or a float64.
		c.LocalGet(g.fx.l0)
		g.set(v)
		g.br(done)
	}

	g.end() // slow

	// qjs_rt_get_array_el borrows obj and consumes key.
	g.valueCall(v, rtabi.GetArrayEl, cons1, func() { g.get(obj); g.get(key) })
	g.end() // done

	return true
}

// valLocal returns a local holding val: its own, or scratch tmpL1 for a
// rematerialized constant.
func (g *gen) valLocal(val *mir.Value) uint32 {
	if l := g.loc[val.ID]; l != noLocal {
		return l
	}

	g.get(val)
	g.c.LocalSet(g.tmpL1)

	return g.tmpL1
}

// fastPutElem lowers obj[key] = val (obj and key borrowed, val consumed).
func (g *gen) fastPutElem(v *mir.Value) bool {
	obj, key, val := v.Args[0], v.Args[1], v.Args[2]
	if !g.arrayFast(obj, key) {
		return false
	}

	c := g.c
	abi := g.abi

	done := g.blk(wasmenc.TypeVoid)
	slow := g.blk(wasmenc.TypeVoid)

	g.guardObjIntKey(obj, key, slow)

	c.LocalGet(g.fx.i3)
	c.I32Const(int32(abi.ClassArray))
	g.op(wasmenc.OpI32Eq)
	g.iff(wasmenc.TypeVoid)
	c.LocalGet(g.fx.i2)
	c.LocalGet(g.fx.i1)
	g.mem(wasmenc.OpI32Load, 2, abi.OffObjArrayCount)
	g.op(wasmenc.OpI32LtU)
	g.iff(wasmenc.TypeVoid)

	// An in-bounds overwrite.
	c.LocalGet(g.fx.i1)
	g.mem(wasmenc.OpI32Load, 2, abi.OffObjArrayValues)
	c.LocalGet(g.fx.i2)
	c.I32Const(3)
	g.op(wasmenc.OpI32Shl, wasmenc.OpI32Add)
	c.LocalTee(g.fx.i2)
	g.mem(wasmenc.OpI64Load, 3, 0)
	c.LocalSet(g.fx.l0)

	if !isNum(val) {
		wasmmod.EmitClearNumElemsUnlessNumber(c, abi, g.fx.i1, g.valLocal(val))
	}

	c.LocalGet(g.fx.i2)
	g.get(val)
	g.mem(wasmenc.OpI64Store, 3, 0)
	g.freeIfRC(g.fx.l0)
	g.br(done)
	g.end()

	// An append: idx == count with room, standard prototype ($arr_append;
	// it consumes val when it succeeds).
	g.useHelper(wasmmod.HelperArrAppend)
	c.LocalGet(paramCtx)
	c.LocalGet(g.fx.i1)
	c.LocalGet(g.fx.i2)
	g.get(val)
	c.CallHelper(wasmmod.HelperArrAppend)
	g.op(wasmenc.OpI32Eqz)
	g.brIf(slow)
	g.br(done)
	g.end()

	if abi.HasContiguousTypedArrays() {
		// It stores numbers only (non-refcounted), failing otherwise.
		g.useHelper(wasmmod.HelperTAPut)
		c.LocalGet(g.fx.i1)
		c.LocalGet(g.fx.i2)
		c.LocalGet(g.fx.i3)
		g.get(val)
		c.CallHelper(wasmmod.HelperTAPut)
		g.op(wasmenc.OpI32Eqz)
		g.brIf(slow)
		g.br(done)
	}

	g.end() // slow

	// qjs_rt_put_array_el consumes obj, key and val.
	g.statusCall(v, rtabi.PutArrayEl, consAll, func() { g.get(obj); g.get(key); g.get(val) })
	g.end() // done

	return true
}

// lengthFast tries the inline lengths of x (borrowed): a fast array's
// length (prop[0], an int32 or float64) and a primitive string's, setting
// v and branching to label done; otherwise it falls through (baseline's
// emitGetLengthFastPaths).
func (g *gen) lengthFast(v, x *mir.Value, done int) {
	c := g.c
	abi := g.abi

	if x.Type&mir.TObject != 0 {
		g.get(x)
		c.U64Const(rtabi.ObjectTagThreshold)
		g.op(wasmenc.OpI64GeU)
		g.iff(wasmenc.TypeVoid)
		g.get(x)
		g.op(wasmenc.OpI32WrapI64)
		c.LocalTee(g.fx.i1)
		g.mem(wasmenc.OpI32Load16U, 1, abi.OffObjClassID)
		c.I32Const(int32(abi.ClassArray))
		g.op(wasmenc.OpI32Eq)
		c.LocalGet(g.fx.i1)
		g.mem(wasmenc.OpI32Load8U, 0, abi.OffObjFastArrayByte)
		c.I32Const(int32(abi.MaskObjFastArray))
		g.op(wasmenc.OpI32And)
		c.I32Const(0)
		g.op(wasmenc.OpI32Ne, wasmenc.OpI32And)
		g.iff(wasmenc.TypeVoid)
		c.LocalGet(g.fx.i1)
		g.mem(wasmenc.OpI32Load, 2, abi.OffObjProp)
		g.mem(wasmenc.OpI64Load, 3, abi.OffPropValue)
		g.set(v)
		g.br(done)
		g.end()
		g.end()
	}

	if x.Type&mir.TString == 0 || abi.StrLenMask == 0 {
		return
	}

	// JS_TAG_STRING (-7) and JS_TAG_STRING_ROPE (-6).
	g.get(x)
	c.I64Const(32)
	g.op(wasmenc.OpI64ShrU, wasmenc.OpI32WrapI64)
	c.LocalTee(g.fx.i2)
	c.I32Const(rtabi.TagString)
	g.op(wasmenc.OpI32Sub)
	c.I32Const(1)
	g.op(wasmenc.OpI32LeU)
	g.iff(wasmenc.TypeVoid)
	g.get(x)
	g.op(wasmenc.OpI32WrapI64)
	c.LocalSet(g.fx.i1)

	if abi.OffStrLen == abi.OffRopeLen && abi.StrLenShift == 0 && abi.StrLenMask == 0x7fffffff {
		c.LocalGet(g.fx.i1)
		g.mem(wasmenc.OpI32Load, 2, abi.OffStrLen)
		c.I32Const(0x7fffffff)
		g.op(wasmenc.OpI32And)
	} else {
		c.LocalGet(g.fx.i2)
		c.I32Const(rtabi.TagString)
		g.op(wasmenc.OpI32Eq)
		c.If(wasmenc.TypeI32)
		c.LocalGet(g.fx.i1)
		g.mem(wasmenc.OpI32Load, 2, abi.OffStrLen)

		if abi.StrLenShift != 0 {
			c.I32Const(int32(abi.StrLenShift))
			g.op(wasmenc.OpI32ShrU)
		}

		if abi.StrLenMask != 0xffffffff {
			c.I32Const(int32(abi.StrLenMask))
			g.op(wasmenc.OpI32And)
		}

		c.Else()
		c.LocalGet(g.fx.i1)
		g.mem(wasmenc.OpI32Load, 2, abi.OffRopeLen)
		c.End()
	}

	// Lengths are below 2^30: the zero-extension is BoxInt32(len).
	g.op(wasmenc.OpI64ExtendI32U)
	g.set(v)
	g.br(done)
	g.end()
}
