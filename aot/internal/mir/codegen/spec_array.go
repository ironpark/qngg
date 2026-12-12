package codegen

import (
	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmenc"
	"github.com/ironpark/qngg/aot/internal/wasmmod"
)

// Lowering of the fast array ops of O2's versioned loops: the storage
// (count, element pointer) is read once at the loop's entry, and the
// in-loop accesses index it directly (baseline's loop versions do the
// same with locals).

// maxPreExtend bounds a countdown fill's pre-extension (baseline's
// maxCountdownPreExtendLen).
const maxPreExtend = 4096

// objPtr pushes the object pointer of a (an object).
func (g *gen) objPtr(a *mir.Value) {
	g.get(a)
	g.op(wasmenc.OpI32WrapI64)
}

// elemAddr pushes the address of element k of values vals.
func (g *gen) elemAddr(vals, k *mir.Value) {
	g.get(vals)
	g.get(k)
	g.c.I32Const(3)
	g.op(wasmenc.OpI32Shl, wasmenc.OpI32Add)
}

// arrayInst lowers one array op.
func (g *gen) arrayInst(v *mir.Value) {
	c := g.c
	abi := g.abi
	a := v.Args

	switch v.Op {
	case mir.OpArrayDistinct:
		g.get(a[0])
		g.get(a[1])
		g.op(wasmenc.OpI64Ne)
		g.set(v)
	case mir.OpArrayFastOK:
		g.arrayFastOK(a[0])
		g.set(v)
	case mir.OpArrayNumsOK:
		if abi.MaskObjNumElems == 0 {
			c.I32Const(0)
		} else {
			g.objPtr(a[0])
			g.mem(wasmenc.OpI32Load8U, 0, abi.OffObjNumElemsByte)
			c.I32Const(int32(abi.MaskObjNumElems))
			g.op(wasmenc.OpI32And)
			c.I32Const(0)
			g.op(wasmenc.OpI32Ne)
		}

		g.set(v)
	case mir.OpArrayCount:
		g.objPtr(a[0])
		g.mem(wasmenc.OpI32Load, 2, abi.OffObjArrayCount)
		g.set(v)
	case mir.OpArrayValues:
		g.objPtr(a[0])
		g.mem(wasmenc.OpI32Load, 2, abi.OffObjArrayValues)
		g.set(v)
	case mir.OpArrayLength:
		// A number: nothing to dup.
		g.objPtr(a[0])
		g.mem(wasmenc.OpI32Load, 2, abi.OffObjProp)
		g.mem(wasmenc.OpI64Load, 3, abi.OffPropValue)
		g.set(v)
	case mir.OpElemIsI32:
		if v.Aux == 0 {
			g.elemAddr(a[1], a[2])
			g.mem(wasmenc.OpI64Load, 3, 0)
			c.U64Const(1 << 32)
			g.op(wasmenc.OpI64LtU)
			g.set(v)

			break
		}

		g.elemIsI32(v)
	case mir.OpLoadElem:
		g.elemAddr(a[1], a[2])
		g.mem(wasmenc.OpI64Load, 3, 0)
		g.set(v)
		g.dupVal(v)
	case mir.OpLoadElemNum:
		// A number: nothing to dup.
		g.elemAddr(a[1], a[2])
		g.mem(wasmenc.OpI64Load, 3, 0)
		g.set(v)
	case mir.OpLoadElemI32:
		// The int32 of the element OpElemIsI32 loaded (the same load,
		// which Cranelift merges with it).
		g.elemAddr(a[1], a[2])
		g.mem(wasmenc.OpI32Load, 2, 0)
		g.set(v)
	case mir.OpStoreElem:
		g.storeElem(v)
	case mir.OpArrayPreExtend:
		g.preExtend(v)
	default:
	}
}

// elemIsI32 lowers OpElemIsI32: whether the element is an int32. A
// float64 element that holds an int32 other than -0 (Tier 1.5's loop
// versions store the integers of their unboxed float64 values as
// float64s, as QuickJS's own mixed int32/float64 arithmetic does) is made
// that int32 in place first: the same JavaScript value, which the int32
// load after the check reads.
func (g *gen) elemIsI32(v *mir.Value) {
	c := g.c

	g.elemAddr(v.Args[1], v.Args[2])
	c.LocalTee(g.fx.i1)
	g.mem(wasmenc.OpI64Load, 3, 0)
	c.LocalTee(g.fx.l0)
	c.U64Const(1 << 32)
	g.op(wasmenc.OpI64LtU)
	g.ifType(wasmenc.TypeI32)
	c.I32Const(1)
	c.Else()
	c.LocalGet(g.fx.l0)
	c.U64Const(rtabi.Float64AddShift)
	g.op(wasmenc.OpI64Add)
	c.U64Const(rtabi.Float64Threshold)
	g.op(wasmenc.OpI64GeU)
	g.ifType(wasmenc.TypeI32)
	// f0 = the float64; i0 = its int32 truncation, exact unless the
	// conversion back differs (NaN, a fraction, out of range) or it is -0.
	c.LocalGet(g.fx.l0)
	c.U64Const(rtabi.Float64TagAddend << 32)
	g.op(wasmenc.OpI64Add, wasmenc.OpF64ReinterpretI64)
	c.LocalTee(g.fx.f0)
	c.FC(wasmenc.FCI32TruncSatF64S)
	c.LocalTee(g.fx.i0)
	g.op(wasmenc.OpF64ConvertI32S)
	c.LocalGet(g.fx.f0)
	g.op(wasmenc.OpF64Eq)
	c.LocalGet(g.fx.l0)
	c.U64Const(rtabi.JSNegZero)
	g.op(wasmenc.OpI64Ne, wasmenc.OpI32And)
	g.ifType(wasmenc.TypeI32)
	c.LocalGet(g.fx.i1)
	c.LocalGet(g.fx.i0)
	g.op(wasmenc.OpI64ExtendI32U)
	g.mem(wasmenc.OpI64Store, 3, 0)
	c.I32Const(1)
	c.Else()
	c.I32Const(0)
	g.end()
	c.Else()
	c.I32Const(0)
	g.end()
	g.end()
	g.set(v)
}

// arrayFastOK pushes whether x is a fast JS_CLASS_ARRAY.
func (g *gen) arrayFastOK(x *mir.Value) {
	c := g.c
	abi := g.abi

	test := func() {
		g.objPtr(x)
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
	}

	if x.Type&^mir.TObject == 0 {
		test()

		return
	}

	g.get(x)
	c.U64Const(rtabi.ObjectTagThreshold)
	g.op(wasmenc.OpI64GeU)
	g.ifType(wasmenc.TypeI32)
	test()
	c.Else()
	c.I32Const(0)
	g.end()
}

// storeElem overwrites an element in bounds, clearing the array's
// aot_num_elems bit first unless the value is a number (as fastPutElem),
// and releases the old value after the store.
func (g *gen) storeElem(v *mir.Value) {
	c := g.c
	a := v.Args
	val := a[3]

	g.elemAddr(a[1], a[2])

	if v.Aux != 0 { // numeric array, numeric store: no old reference to release
		g.get(val)
		g.mem(wasmenc.OpI64Store, 3, 0)

		return
	}

	c.LocalTee(g.fx.i2)
	g.mem(wasmenc.OpI64Load, 3, 0)
	c.LocalSet(g.fx.l0)

	if !isNum(val) {
		g.objPtr(a[0])
		c.LocalSet(g.fx.i1)
		wasmmod.EmitClearNumElemsUnlessNumber(c, g.abi, g.fx.i1, g.valLocal(val))
	}

	c.LocalGet(g.fx.i2)
	g.get(val)
	g.mem(wasmenc.OpI64Store, 3, 0)
	g.freeIfRC(g.fx.l0)
}

// preExtend lowers OpArrayPreExtend as baseline's emitCountdownPreExtend:
// when the array has fewer than n elements, and it may (n is at most
// maxPreExtend, the array is extensible with the standard
// Array.prototype and an int32 length, and the interrupt counter cannot
// run out during the n iterations of the fill), append zeros up to n,
// then report whether it is still fast. The result is 1 when nothing was
// needed.
func (g *gen) preExtend(v *mir.Value) {
	c := g.c
	abi := g.abi
	arr, n := v.Args[0], v.Args[1]

	g.objPtr(arr)
	c.LocalSet(g.fx.i1)

	// fx.i3: the result.
	c.I32Const(1)
	c.LocalSet(g.fx.i3)

	g.get(n)
	c.LocalGet(g.fx.i1)
	g.mem(wasmenc.OpI32Load, 2, abi.OffObjArrayCount)
	g.op(wasmenc.OpI32GtS)
	g.ifVoid()

	c.I32Const(0)
	c.LocalSet(g.fx.i3)

	fail := g.blk(wasmenc.TypeVoid)

	g.get(n)
	c.I32Const(maxPreExtend)
	g.op(wasmenc.OpI32GtS)
	g.brIf(fail)

	c.LocalGet(g.fx.i1)
	g.mem(wasmenc.OpI32Load8U, 0, abi.OffObjExtensibleByte)
	c.I32Const(int32(abi.MaskObjExtensible))
	g.op(wasmenc.OpI32And, wasmenc.OpI32Eqz)
	g.brIf(fail)

	c.LocalGet(paramCtx)
	g.mem(wasmenc.OpI32Load8U, 0, abi.OffCtxStdArrayProtoByte)
	c.I32Const(int32(abi.MaskCtxStdArrayProto))
	g.op(wasmenc.OpI32And, wasmenc.OpI32Eqz)
	g.brIf(fail)

	c.LocalGet(g.fx.i1)
	g.mem(wasmenc.OpI32Load, 2, abi.OffObjShape)
	g.mem(wasmenc.OpI32Load, 2, abi.OffShapeProto)
	c.LocalGet(paramCtx)
	g.mem(wasmenc.OpI32Load, 2, abi.OffCtxClassProto)
	g.mem(wasmenc.OpI32Load, 2, abi.ClassArray*8)
	g.op(wasmenc.OpI32Ne)
	g.brIf(fail)

	c.LocalGet(g.fx.i1)
	g.mem(wasmenc.OpI32Load, 2, abi.OffObjProp)
	g.mem(wasmenc.OpI64Load, 3, abi.OffPropValue)
	c.U64Const(1 << 32)
	g.op(wasmenc.OpI64GeU)
	g.brIf(fail)

	if !g.opt.DisableInterrupts {
		// A descending first store makes the array sparse permanently.
		// Poll early when the remaining budget would force that fallback
		// (Crypto's am3 charges each iteration in a companion). Recheck
		// after polling: a fresh budget may still be too small, and an
		// interrupt must never see a partially filled extension.
		lowBudget := func() {
			c.LocalGet(paramCtx)
			g.mem(wasmenc.OpI32Load, 2, abi.OffCtxInterruptCounter)
			g.get(n)
			c.I32Const(interruptStride)
			g.op(wasmenc.OpI32Add, wasmenc.OpI32LeS)
		}

		lowBudget()
		g.ifVoid()
		g.curPC(v.PC)
		c.LocalGet(paramCtx)
		g.call(rtabi.PollInterrupt)
		c.BrIf(g.excDepth(v))
		lowBudget()
		g.brIf(fail)
		g.end()
	}

	// Append zeros from count to n-1: $arr_append, or
	// qjs_rt_put_array_el when the storage is full.
	g.useHelper(wasmmod.HelperArrAppend)
	g.useRT(rtabi.PutArrayEl)

	c.LocalGet(g.fx.i1)
	g.mem(wasmenc.OpI32Load, 2, abi.OffObjArrayCount)
	c.LocalSet(g.fx.i2)

	g.loop()
	c.LocalGet(paramCtx)
	c.LocalGet(g.fx.i1)
	c.LocalGet(g.fx.i2)
	c.I64Const(0)
	c.CallHelper(wasmmod.HelperArrAppend)
	g.op(wasmenc.OpI32Eqz)
	g.ifVoid()
	// It consumes the object (dup'd), the key and the value.
	g.get(arr)
	c.LocalSet(g.tmpL0)
	g.dupIfRC(g.tmpL0)
	g.curPC(v.PC)
	c.LocalGet(paramCtx)
	c.LocalGet(g.tmpL0)
	c.LocalGet(g.fx.i2)
	g.op(wasmenc.OpI64ExtendI32U)
	c.I64Const(0)
	g.call(rtabi.PutArrayEl)
	c.BrIf(g.excDepth(v))
	g.end()
	c.LocalGet(g.fx.i2)
	c.I32Const(1)
	g.op(wasmenc.OpI32Add)
	c.LocalTee(g.fx.i2)
	g.get(n)
	g.op(wasmenc.OpI32LtS)
	c.BrIf(0)
	g.end() // loop

	c.LocalGet(g.fx.i1)
	g.mem(wasmenc.OpI32Load8U, 0, abi.OffObjFastArrayByte)
	c.I32Const(int32(abi.MaskObjFastArray))
	g.op(wasmenc.OpI32And)
	c.I32Const(0)
	g.op(wasmenc.OpI32Ne)
	c.LocalSet(g.fx.i3)
	g.end() // fail
	g.end() // if

	c.LocalGet(g.fx.i3)
	g.set(v)
}
