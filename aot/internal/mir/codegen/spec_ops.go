package codegen

import (
	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmenc"
)

// Lowering of the speculation ops of MIR O2 (package mir/opt): the
// conditions guards branch on and the property accesses they protect. A
// guard is a TermBranch on one of the conditions, so these ops only
// compute values; the deopt exits are TermDeopt blocks.

// isSpecOp reports whether specInst lowers op.
func isSpecOp(op mir.Op) bool {
	switch op {
	case mir.OpShapeOf, mir.OpWordEq, mir.OpTagIn, mir.OpAssume, mir.OpLoadSlot, mir.OpLoadHolderSlot,
		mir.OpStoreSlot, mir.OpEpochOK, mir.OpCellValid, mir.OpDeoptCount, mir.OpBitsNe,
		mir.OpCFuncNe, mir.OpMathF64, mir.OpConstObj, mir.OpCtorOK:
		return true
	default:
		return false
	}
}

// scanSpecNeeds adds what the prologue must load for the speculation ops.
func (g *gen) scanSpecNeeds(v *mir.Value) {
	switch v.Op {
	case mir.OpEpochOK:
		g.needs.rt, g.needs.bytecode = true, true
	case mir.OpCtorOK:
		g.needs.rt = true
	case mir.OpDeoptCount:
		g.needs.bytecode = true
	default:
	}
}

// specInst lowers one speculation op.
func (g *gen) specInst(v *mir.Value) {
	c := g.c
	abi := g.abi
	a := v.Args

	switch v.Op {
	case mir.OpShapeOf:
		x := a[0]
		if x.Type&^mir.TObject == 0 {
			g.get(x)
			g.op(wasmenc.OpI32WrapI64)
			g.mem(wasmenc.OpI32Load, 2, abi.OffObjShape)
			g.mem(wasmenc.OpI32Load, 2, abi.OffShapeID)
		} else {
			g.get(x)
			c.U64Const(rtabi.ObjectTagThreshold)
			g.op(wasmenc.OpI64GeU)
			c.If(wasmenc.TypeI32)
			g.get(x)
			g.op(wasmenc.OpI32WrapI64)
			g.mem(wasmenc.OpI32Load, 2, abi.OffObjShape)
			g.mem(wasmenc.OpI32Load, 2, abi.OffShapeID)
			c.Else()
			c.I32Const(0)
			c.End()
		}

		g.set(v)
	case mir.OpWordEq:
		g.get(a[0])
		c.I32Const(int32(uint32(v.Aux)))
		g.op(wasmenc.OpI32Eq)
		g.set(v)
	case mir.OpTagIn:
		g.tagIn(a[0], mir.TypeSet(v.Aux))
		g.set(v)
	case mir.OpAssume:
		g.get(a[0])
		g.set(v)
	case mir.OpLoadSlot:
		g.get(a[0])
		g.op(wasmenc.OpI32WrapI64)
		g.mem(wasmenc.OpI32Load, 2, abi.OffObjProp)
		g.mem(wasmenc.OpI64Load, 3, uint32(v.Aux)+abi.OffPropValue)
		g.set(v)
		g.dupVal(v)
	case mir.OpLoadHolderSlot:
		c.I32Const(int32(uint32(v.Aux)))
		g.mem(wasmenc.OpI32Load, 2, abi.OffObjProp)
		g.mem(wasmenc.OpI64Load, 3, uint32(v.Aux>>32)+abi.OffPropValue)
		g.set(v)
		g.dupVal(v)
	case mir.OpStoreSlot:
		// The old value is released after the store (a finalizer it
		// runs then sees the new value).
		g.get(a[0])
		g.op(wasmenc.OpI32WrapI64)
		g.mem(wasmenc.OpI32Load, 2, abi.OffObjProp)
		c.LocalTee(g.tmpPtr)
		g.mem(wasmenc.OpI64Load, 3, uint32(v.Aux)+abi.OffPropValue)
		c.LocalSet(g.tmpL0)
		c.LocalGet(g.tmpPtr)
		g.get(a[1])
		g.mem(wasmenc.OpI64Store, 3, uint32(v.Aux)+abi.OffPropValue)
		g.freeIfRC(g.tmpL0)
	case mir.OpEpochOK:
		g.epochOK(v)
	case mir.OpCtorOK:
		g.ctorOK(v)
	case mir.OpCellValid:
		c.I32Const(int32(uint32(v.Aux)))
		g.mem(wasmenc.OpI32Load, 2, 0)
		g.op(wasmenc.OpI32Eqz, wasmenc.OpI32Eqz)
		g.set(v)
	case mir.OpDeoptCount:
		g.deoptCount(uint32(v.Aux), uint32(v.Aux>>32))
	case mir.OpBitsNe:
		g.get(a[0])
		c.U64Const(uint64(v.Aux))
		g.op(wasmenc.OpI64Ne)
		g.set(v)
	default:
		g.callSpecInst(v)
	}
}

// deoptCount lowers OpDeoptCount: b->aot_spec_budget counts the deopts
// (the speculated code runs no budget countdown, and installing it zeroed
// the budget); the limit-th calls qjs_rt_deopt, which reverts b->aot_slot
// to the fallback code, and re-arms the budget of that code's countdown.
func (g *gen) deoptCount(rearm, limit uint32) {
	c := g.c

	if MeasureStripDeoptExits.Load() {
		return
	}
	off := g.abi.OffFuncBCAOTSpecBudget

	c.LocalGet(g.fnBytecode)
	c.LocalGet(g.fnBytecode)
	g.mem(wasmenc.OpI32Load, 2, off)
	c.I32Const(1)
	g.op(wasmenc.OpI32Add)
	c.LocalTee(g.tmpI0)
	g.mem(wasmenc.OpI32Store, 2, off)

	c.LocalGet(g.tmpI0)
	c.I32Const(int32(limit))
	g.op(wasmenc.OpI32GeU)
	c.If(wasmenc.TypeVoid)
	c.LocalGet(paramCtx)
	c.LocalGet(paramFuncObj)
	g.call(rtabi.Deopt)
	c.LocalGet(g.fnBytecode)
	c.I32Const(int32(rearm))
	g.mem(wasmenc.OpI32Store, 2, off)
	c.End()
}

// epochOK lowers OpEpochOK as baseline's emitEpochGuardCode does with a
// cell: the site holds while the cell has the live rt->proto_epoch; else,
// unless revalidation already failed at this epoch (the cell's fail
// word), qjs_rt_spec_revalidate checks the lookup again from the receiver
// and refreshes the cell.
func (g *gen) epochOK(v *mir.Value) {
	c := g.c
	abi := g.abi
	eg := g.f.EpochGuards[v.Aux]

	if eg.Virtual {
		g.epochOKVirtual(v, &eg)

		return
	}

	g.useRT(rtabi.SpecRevalidate)

	c.LocalGet(g.fnRT)
	g.mem(wasmenc.OpI32Load, 2, abi.OffRTProtoEpoch)
	c.LocalTee(g.tmpI0)
	c.I32Const(int32(eg.Cell))
	g.mem(wasmenc.OpI32Load, 2, 0)
	g.op(wasmenc.OpI32Eq)
	c.If(wasmenc.TypeI32)
	c.I32Const(1)
	c.Else()
	c.LocalGet(g.tmpI0)
	c.I32Const(int32(eg.Cell))
	g.mem(wasmenc.OpI32Load, 2, 4)
	g.op(wasmenc.OpI32Eq)
	c.If(wasmenc.TypeI32)
	c.I32Const(0)
	c.Else()
	c.LocalGet(paramCtx)
	c.I32Const(int32(eg.Cell))

	switch {
	case eg.Expected != 0: // a function identity (spec_call.go)
		c.U64Const(eg.Expected)
		c.I32Const(0)
		c.I32Const(0)
	case eg.BC != 0: // an inlined callee's lookup
		g.get(v.Args[0])
		c.I32Const(int32(eg.BC))
		c.I32Const(eg.PC)
	default:
		g.get(v.Args[0])
		c.LocalGet(g.fnBytecode)
		c.I32Const(eg.PC)
	}

	c.I32Const(int32(eg.Holder))
	c.I32Const(int32(eg.SlotOff))
	c.U64Const(eg.Expected)
	c.I32Const(int32(eg.CalleeBC))
	g.call(rtabi.SpecRevalidate)
	g.op(wasmenc.OpI32Eqz, wasmenc.OpI32Eqz)
	c.End()
	c.End()
	g.set(v)
}
