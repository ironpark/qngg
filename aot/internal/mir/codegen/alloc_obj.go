package codegen

import (
	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmenc"
)

// Constructor templates (M4d, opt.CtorTemplates): OpCtorOK checks, inline,
// what a constructor whose bits the code already compared must still be
// (mir.CtorGuard), and OpAllocObj allocates the object of a template
// (qjs_rt_alloc_obj in internal/qjswasm/aot_rt_escape.c), deopting at the
// new expression when the allocation fails.

// ctorOK lowers OpCtorOK: the constructor's shape, bytecode and prototype
// slot (the object is live: the code holds it), then the epoch cell, then
// for a delegated constructor the initializer and Function.prototype.apply
// in their holders (live while the cell holds: revalidation found them,
// marked is_prototype, and their death bumps the epoch).
func (g *gen) ctorOK(v *mir.Value) {
	c := g.c
	abi := g.abi
	cg := g.f.Ctors[v.Aux]
	fn := int32(uint32(cg.Expected))

	g.needMemory = true

	var conds []func()

	shapeIs := func(obj int32, id uint32) func() {
		return func() {
			c.I32Const(obj)
			g.mem(wasmenc.OpI32Load, 2, abi.OffObjShape)
			g.mem(wasmenc.OpI32Load, 2, abi.OffShapeID)
			c.I32Const(int32(id))
			g.op(wasmenc.OpI32Eq)
		}
	}

	slotIs := func(obj int32, off uint32, bits uint64) func() {
		return func() {
			c.I32Const(obj)
			g.mem(wasmenc.OpI32Load, 2, abi.OffObjProp)
			g.mem(wasmenc.OpI64Load, 3, off+abi.OffPropValue)
			c.U64Const(bits)
			g.op(wasmenc.OpI64Eq)
		}
	}

	conds = append(conds,
		shapeIs(fn, cg.ShapeID),
		func() {
			c.I32Const(fn)
			g.mem(wasmenc.OpI32Load, 2, abi.OffObjFuncBytecode)
			c.I32Const(int32(cg.CtorBC))
			g.op(wasmenc.OpI32Eq)
		},
		slotIs(fn, cg.ProtoSlotOff, cg.Proto),
		func() { g.ctorCell(v, &cg) },
	)

	if cg.Delegated {
		conds = append(conds,
			slotIs(int32(cg.InitHolder), cg.InitSlotOff, cg.Init),
			shapeIs(int32(uint32(cg.Init)), cg.InitShapeID),
			slotIs(int32(cg.FnProto), cg.ApplySlotOff, cg.Apply),
		)
	}

	g.andChain(conds)
	g.set(v)
}

// andChain pushes the conjunction of conds (each pushing an i32 0 or 1),
// evaluated in order until one is 0.
func (g *gen) andChain(conds []func()) {
	c := g.c

	for i, cond := range conds {
		cond()

		if i < len(conds)-1 {
			c.If(wasmenc.TypeI32)
		}
	}

	for range len(conds) - 1 {
		c.Else()
		c.I32Const(0)
		c.End()
	}
}

// ctorCell pushes whether the epoch cell of constructor guard cg holds,
// revalidating it when stale (qjs_rt_ctor_revalidate), unless revalidation
// already failed at this epoch.
func (g *gen) ctorCell(v *mir.Value, cg *mir.CtorGuard) {
	c := g.c
	abi := g.abi

	g.useRT(rtabi.CtorRevalidate)

	c.LocalGet(g.fnRT)
	g.mem(wasmenc.OpI32Load, 2, abi.OffRTProtoEpoch)
	c.LocalTee(g.tmpI0)
	c.I32Const(int32(cg.Cell))
	g.mem(wasmenc.OpI32Load, 2, 0)
	g.op(wasmenc.OpI32Eq)
	c.If(wasmenc.TypeI32)
	c.I32Const(1)
	c.Else()
	c.LocalGet(g.tmpI0)
	c.I32Const(int32(cg.Cell))
	g.mem(wasmenc.OpI32Load, 2, 4)
	g.op(wasmenc.OpI32Eq)
	c.If(wasmenc.TypeI32)
	c.I32Const(0)
	c.Else()
	c.LocalGet(paramCtx)
	c.I32Const(int32(cg.Cell))
	g.get(v.Args[0])
	c.I32Const(int32(uint32(cg.Proto)))

	initBC, holder, fnProto := cg.CtorBC, uint32(0), uint32(0)
	if cg.Delegated {
		initBC, holder, fnProto = cg.InitBC, cg.InitHolder, cg.FnProto
	}

	c.I32Const(int32(initBC))
	c.I32Const(int32(holder))
	c.I32Const(int32(fnProto))
	c.I32Const(int32(len(g.f.Layouts[cg.Layout].Atoms)))
	g.call(rtabi.CtorRevalidate)
	g.op(wasmenc.OpI32Eqz, wasmenc.OpI32Eqz)
	c.End()
	c.End()
}

// allocObj lowers OpAllocObj: the values and atoms in a buffer on the C
// stack, the call, and the deopt when it declines.
func (g *gen) allocObj(b *mir.Block, v *mir.Value) {
	c := g.c
	l := g.f.Layouts[v.Aux]
	vals := v.Args[1:]
	n := len(vals)

	g.tempSP(2 * n)

	for i, a := range vals {
		c.LocalGet(g.tmpPtr)
		g.boxed(a)
		g.mem(wasmenc.OpI64Store, 3, uint32(i)*8)
	}

	for i, atom := range l.Atoms {
		c.LocalGet(g.tmpPtr)
		c.U64Const(uint64(atom))
		g.mem(wasmenc.OpI64Store, 3, uint32(n+i)*8)
	}

	c.LocalGet(paramCtx)
	c.I32Const(int32(uint32(l.Proto)))
	c.I32Const(int32(n))
	c.LocalGet(g.tmpPtr)
	g.call(rtabi.AllocObj)
	c.LocalSet(g.tmpL0)
	g.restoreSP()

	c.LocalGet(g.tmpL0)
	c.U64Const(uint64(uint32(rtabi.TagUninitialized)) << 32)
	g.op(wasmenc.OpI64Eq)
	g.ifVoid()
	g.deoptSpill(b, v)
	g.end()

	c.LocalGet(g.tmpL0)
	g.set(v)
}

// epochOKVirtual lowers an OpEpochOK marked Virtual (M4d): Args[0] is a
// virtual object's prototype, the way's holder. The way holds while its
// cell has the live epoch; else qjs_rt_spec_revalidate_virtual checks the
// holder alone (the cell, which is about real receivers, is left as is).
func (g *gen) epochOKVirtual(v *mir.Value, eg *mir.EpochGuard) {
	c := g.c

	g.useRT(rtabi.SpecRevalidateVirtual)

	c.LocalGet(g.fnRT)
	g.mem(wasmenc.OpI32Load, 2, g.abi.OffRTProtoEpoch)
	c.I32Const(int32(eg.Cell))
	g.mem(wasmenc.OpI32Load, 2, 0)
	g.op(wasmenc.OpI32Eq)
	c.If(wasmenc.TypeI32)
	c.I32Const(1)
	c.Else()
	c.LocalGet(paramCtx)
	g.get(v.Args[0])

	if eg.BC != 0 {
		c.I32Const(int32(eg.BC))
	} else {
		c.LocalGet(g.fnBytecode)
	}

	c.I32Const(eg.PC)
	c.I32Const(int32(eg.SlotOff))
	g.call(rtabi.SpecRevalidateVirtual)
	c.End()
	g.set(v)
}
