package codegen

import (
	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmenc"
)

// Inline caches (baseline's ic.go): the fast paths read the entries of
// b->aot_ic[site] that the slow-path helpers (qjs_rt_get_field_ic,
// qjs_rt_put_field_ic, qjs_rt_get_var_ic, qjs_rt_put_var_ic) fill, with
// baseline's layout and checks (4-way shape match, megamorphic sentinel,
// prototype hits validated by rt->proto_epoch, global hits by both global
// objects' shapes and the TDZ). Feedback is recorded by the helpers only,
// on the slow path, exactly as in baseline, so Tier 1.5 reads the same
// entries whichever tier compiled the function.

// propIC reports whether property site of v has an inline cache.
func (g *gen) propIC(v *mir.Value) bool {
	return g.opt.EnableICFastPath && v.Site >= 0 && g.abi.HasPropIC()
}

// scanFastNeeds adds the cached pointers the fast paths read to the
// prologue's needs.
func (g *gen) scanFastNeeds() {
	g.fx.lits = map[*mir.Value][]*mir.Value{}

	for _, b := range g.f.Blocks {
		for _, v := range b.Insts {
			switch v.Op {
			case mir.OpGetField, mir.OpGetLength, mir.OpInstanceof:
				if g.propIC(v) {
					g.needs.rt = true // rt->proto_epoch
				}
			case mir.OpDefineField:
				g.litField(v)
			default:
			}
		}
	}

	// A literal is fused when its object comes from a NewObject with a
	// site and each slot has exactly one field (the builder's
	// analyzeObjLiterals guarantees it; this keeps codegen consistent
	// regardless).
	for o, fs := range g.fx.lits {
		ok := o.Op == mir.OpNewObject && o.Site >= 0 && len(fs) <= maxLitProps

		for _, f := range fs {
			ok = ok && f != nil && f != o
		}

		if !ok {
			delete(g.fx.lits, o)
		}
	}
}

// litField records v, a DefineField, in its object literal's fields if
// it is fused.
func (g *gen) litField(v *mir.Value) {
	k := int(v.Aux >> 32)
	if k == 0 {
		return
	}

	o := v.Args[0]
	fs := g.fx.lits[o]

	for len(fs) < k {
		fs = append(fs, nil)
	}

	if fs[k-1] != nil {
		fs[k-1] = o // a duplicate slot: not fused
	} else {
		fs[k-1] = v
	}

	g.fx.lits[o] = fs
}

// maxLitProps is QJS_INLINE_PROP_MAX, the most fields qjs_rt_new_lit_obj
// takes (baseline's maxFusedObjLitProps).
const maxLitProps = 8

// fastNewObject lowers a fused object literal's NewObject: the object is
// created with its final shape (cached through its site, as baseline's
// emitFusedObjLiteral does) and undefined fields its DefineFields then
// store into.
func (g *gen) fastNewObject(v *mir.Value) bool {
	fs := g.fx.lits[v]
	if len(fs) == 0 || g.abi.OffObjProp == 0 {
		return false
	}

	c := g.c

	g.curPC(v.PC)
	g.tempSP((len(fs) + 1) / 2)

	for j, f := range fs {
		c.LocalGet(g.tmpPtr)
		g.atom(uint32(f.Aux), f.PC)
		g.mem(wasmenc.OpI32Store, 2, uint32(j)*4)
	}

	c.LocalGet(paramCtx)
	g.icPtr(v.Site)
	c.I32Const(int32(len(fs)))
	c.LocalGet(g.tmpPtr)
	g.call(rtabi.NewLitObj)
	g.set(v)
	g.restoreSP()
	g.checkVal(v)

	return true
}

// fastDefineField stores a fused literal's field (val consumed) into its
// slot, whose value is undefined.
func (g *gen) fastDefineField(v *mir.Value) bool {
	o := v.Args[0]
	if v.Aux>>32 == 0 || len(g.fx.lits[o]) == 0 || g.abi.OffObjProp == 0 {
		return false
	}

	g.get(o)
	g.op(wasmenc.OpI32WrapI64)
	g.mem(wasmenc.OpI32Load, 2, g.abi.OffObjProp)
	g.get(v.Args[1])
	g.mem(wasmenc.OpI64Store, 3, uint32(v.Aux>>32-1)*g.abi.SizeofJSProperty+g.abi.OffPropValue)

	return true
}

// icEntry sets fx.i2 to the address of site's aot_ic entry.
func (g *gen) icEntry(site int32) {
	g.c.LocalGet(paramICData)

	if off := uint32(site) * g.abi.SizeofPropIC; off != 0 {
		g.c.I32Const(int32(off))
		g.op(wasmenc.OpI32Add)
	}

	g.c.LocalSet(g.fx.i2)
}

// shapeOf sets fx.i1 to the object pointer of x (an object) and fx.i0 to
// its shape id, branching to label slow for shape id 0.
func (g *gen) shapeOf(x *mir.Value, slow int) {
	c := g.c

	g.get(x)
	g.op(wasmenc.OpI32WrapI64)
	c.LocalTee(g.fx.i1)
	g.mem(wasmenc.OpI32Load, 2, g.abi.OffObjShape)
	g.mem(wasmenc.OpI32Load, 2, g.abi.OffShapeID)
	c.LocalTee(g.fx.i0)
	g.op(wasmenc.OpI32Eqz)
	g.brIf(slow)
}

// icMatch matches shape id fx.i0 against the four entries at fx.i2,
// leaving the matching entry's address in fx.i2 or branching to label slow
// (a miss, an empty entry or the megamorphic sentinel; baseline's
// emitIC4WayMatch).
func (g *gen) icMatch(slow int) {
	c := g.c
	sid, ent, tmp := g.fx.i0, g.fx.i2, g.fx.i3

	hit := g.blk(wasmenc.TypeVoid)

	c.LocalGet(sid)
	c.LocalGet(ent)
	g.mem(wasmenc.OpI32Load, 2, rtabi.OffICShapeID)
	g.op(wasmenc.OpI32Eq)
	g.brIf(hit)

	for k := uint32(1); k <= 2; k++ {
		c.LocalGet(ent)
		g.mem(wasmenc.OpI32Load, 2, k*rtabi.PropICEntrySize+rtabi.OffICShapeID)
		c.LocalTee(tmp)
		g.op(wasmenc.OpI32Eqz)
		g.brIf(slow)
		c.LocalGet(sid)
		c.LocalGet(tmp)
		g.op(wasmenc.OpI32Eq)
		g.iff(wasmenc.TypeVoid)
		c.LocalGet(ent)
		c.I32Const(int32(k * rtabi.PropICEntrySize))
		g.op(wasmenc.OpI32Add)
		c.LocalSet(ent)
		g.br(hit)
		g.end()
	}

	c.LocalGet(sid)
	c.LocalGet(ent)
	g.mem(wasmenc.OpI32Load, 2, 3*rtabi.PropICEntrySize+rtabi.OffICShapeID)
	g.op(wasmenc.OpI32Ne)
	g.brIf(slow)
	c.LocalGet(ent)
	c.I32Const(int32(3 * rtabi.PropICEntrySize))
	g.op(wasmenc.OpI32Add)
	c.LocalSet(ent)
	g.end() // hit
}

// getFieldIC tries the property cache of v = x.atom (x borrowed), setting
// v and branching to label done on a hit; it branches to label slow
// otherwise (baseline's emitGetFieldIC).
func (g *gen) getFieldIC(v, x *mir.Value, slow, done int) {
	c := g.c
	abi := g.abi

	c.LocalGet(paramICData)
	g.op(wasmenc.OpI32Eqz)
	g.brIf(slow)

	if x.Type&^mir.TObject == 0 {
		g.shapeOf(x, slow)
	} else {
		g.get(x)
		c.U64Const(rtabi.ObjectTagThreshold)
		g.op(wasmenc.OpI64GeU)
		g.iff(wasmenc.TypeVoid)
		g.shapeOf(x, slow)
		g.elseArm()

		// A primitive string or rope looks up String.prototype.
		g.get(x)
		c.I64Const(32)
		g.op(wasmenc.OpI64ShrU, wasmenc.OpI32WrapI64)
		c.I32Const(rtabi.TagString)
		g.op(wasmenc.OpI32Sub)
		c.I32Const(1)
		g.op(wasmenc.OpI32GtU)
		g.brIf(slow)
		g.get(x)
		g.op(wasmenc.OpI32WrapI64)
		c.LocalSet(g.fx.i1)
		c.I32Const(-2) // rtabi.StringICShapeID
		c.LocalSet(g.fx.i0)
		g.end()
	}

	g.icEntry(v.Site)
	g.icMatch(slow)

	// An own data property (holder 0) or a prototype's, valid while
	// rt->proto_epoch is the entry's.
	c.LocalGet(g.fx.i2)
	g.mem(wasmenc.OpI32Load, 2, rtabi.OffICHolderPtr)
	c.LocalTee(g.fx.i0)
	g.op(wasmenc.OpI32Eqz)
	g.iff(wasmenc.TypeI32)
	c.LocalGet(g.fx.i1)
	g.elseArm()
	c.LocalGet(g.fnRT)
	g.mem(wasmenc.OpI32Load, 2, abi.OffRTProtoEpoch)
	c.LocalGet(g.fx.i2)
	g.mem(wasmenc.OpI32Load, 2, rtabi.OffICProtoEpoch)
	g.op(wasmenc.OpI32Ne)
	g.brIf(slow)
	c.LocalGet(g.fx.i0)
	g.end()
	g.mem(wasmenc.OpI32Load, 2, abi.OffObjProp)
	c.LocalGet(g.fx.i2)
	g.mem(wasmenc.OpI32Load, 2, rtabi.OffICSlotOffset)
	g.op(wasmenc.OpI32Add)
	g.mem(wasmenc.OpI64Load, 3, abi.OffPropValue)
	c.LocalSet(g.fx.l0)
	g.dupIfRC(g.fx.l0)
	c.LocalGet(g.fx.l0)
	g.set(v)
	g.br(done)
}

// fastGetField lowers x.atom and x.length (x borrowed): the inline lengths
// first (baseline tries them before the cache, so their hits leave the
// site empty), then the cache, then qjs_rt_get_field_ic.
func (g *gen) fastGetField(v *mir.Value) bool {
	x := v.Args[0]
	isLen := v.Op == mir.OpGetLength
	lenFast := isLen && g.opt.EnableArrayFastPath && x.Type&(mir.TObject|mir.TString) != 0
	ic := g.propIC(v) && x.Type&(mir.TObject|mir.TString) != 0

	if !lenFast && !ic {
		return false
	}

	done := g.blk(wasmenc.TypeVoid)
	slow := g.blk(wasmenc.TypeVoid)

	if lenFast {
		g.lengthFast(v, x, done)
	}

	if ic {
		g.getFieldIC(v, x, slow, done)
	} else {
		g.br(slow)
	}

	g.end() // slow

	g.valueCall(v, rtabi.GetFieldIC, consNone, func() {
		g.get(x)

		if isLen {
			g.c.I32Const(int32(rtabi.AtomLength))
		} else {
			g.atom(uint32(v.Aux), v.PC)
		}

		g.icPtr(v.Site)
	})
	g.end() // done

	return true
}

// fastPutField lowers x.atom = val (x borrowed, val consumed): a cached own
// writable slot is overwritten in place (baseline's emitPutField).
func (g *gen) fastPutField(v *mir.Value) bool {
	x, val := v.Args[0], v.Args[1]
	if !g.propIC(v) || x.Type&mir.TObject == 0 {
		return false
	}

	c := g.c
	abi := g.abi

	done := g.blk(wasmenc.TypeVoid)
	slow := g.blk(wasmenc.TypeVoid)

	c.LocalGet(paramICData)
	g.op(wasmenc.OpI32Eqz)

	if x.Type&^mir.TObject != 0 {
		g.get(x)
		c.U64Const(rtabi.ObjectTagThreshold)
		g.op(wasmenc.OpI64LtU, wasmenc.OpI32Or)
	}

	g.brIf(slow)
	g.shapeOf(x, slow)
	g.icEntry(v.Site)
	g.icMatch(slow)

	c.LocalGet(g.fx.i1)
	g.mem(wasmenc.OpI32Load, 2, abi.OffObjProp)
	c.LocalGet(g.fx.i2)
	g.mem(wasmenc.OpI32Load, 2, rtabi.OffICSlotOffset)
	g.op(wasmenc.OpI32Add)
	c.LocalTee(g.fx.i2)
	g.mem(wasmenc.OpI64Load, 3, abi.OffPropValue)
	c.LocalSet(g.fx.l0)
	c.LocalGet(g.fx.i2)
	g.get(val)
	g.mem(wasmenc.OpI64Store, 3, abi.OffPropValue)
	g.freeIfRC(g.fx.l0)
	g.br(done)
	g.end() // slow

	// qjs_rt_put_field_ic consumes the object and the value.
	g.statusCall(v, rtabi.PutFieldIC, consAll, func() {
		g.get(x)
		g.atom(uint32(v.Aux), v.PC)
		g.get(val)
		g.icPtr(v.Site)
	})
	g.end() // done

	return true
}

// instanceofMaxHops bounds the inline prototype walk of instanceof
// (baseline's instanceofMaxInlineHops).
const instanceofMaxHops = 8

// fastInstanceof lowers a instanceof b (both borrowed): a bytecode
// function b whose shape the site cached, with rt->proto_epoch unchanged,
// has its prototype object read from the cached slot, and a's prototype
// chain is walked for it inline (baseline's emitInstanceof).
func (g *gen) fastInstanceof(v *mir.Value) bool {
	if !g.propIC(v) {
		return false
	}

	a, b := v.Args[0], v.Args[1]
	c := g.c
	abi := g.abi

	done := g.blk(wasmenc.TypeVoid)
	slow := g.blk(wasmenc.TypeVoid)

	c.LocalGet(paramICData)
	g.op(wasmenc.OpI32Eqz)
	g.get(b)
	c.U64Const(rtabi.ObjectTagThreshold)
	g.op(wasmenc.OpI64LtU, wasmenc.OpI32Or)
	g.brIf(slow)
	g.get(b)
	g.op(wasmenc.OpI32WrapI64)
	c.LocalTee(g.fx.i1)
	g.mem(wasmenc.OpI32Load16U, 1, abi.OffObjClassID)
	c.I32Const(int32(abi.ClassBytecodeFunction))
	g.op(wasmenc.OpI32Ne)
	g.brIf(slow)
	g.shapeOf(b, slow)
	g.icEntry(v.Site)
	g.icMatch(slow)

	c.LocalGet(g.fnRT)
	g.mem(wasmenc.OpI32Load, 2, abi.OffRTProtoEpoch)
	c.LocalGet(g.fx.i2)
	g.mem(wasmenc.OpI32Load, 2, rtabi.OffICProtoEpoch)
	g.op(wasmenc.OpI32Ne)
	g.brIf(slow)

	// b.prototype, read from its slot (it is writable).
	c.LocalGet(g.fx.i1)
	g.mem(wasmenc.OpI32Load, 2, abi.OffObjProp)
	c.LocalGet(g.fx.i2)
	g.mem(wasmenc.OpI32Load, 2, rtabi.OffICSlotOffset)
	g.op(wasmenc.OpI32Add)
	g.mem(wasmenc.OpI64Load, 3, abi.OffPropValue)
	c.LocalTee(g.fx.l0)
	c.U64Const(rtabi.ObjectTagThreshold)
	g.op(wasmenc.OpI64LtU)
	g.brIf(slow)
	c.LocalGet(g.fx.l0)
	g.op(wasmenc.OpI32WrapI64)
	c.LocalSet(g.fx.i1)

	// A primitive is an instance of nothing. (v is set only on the way to
	// done: it may share a local with an operand.)
	g.get(a)
	c.U64Const(rtabi.ObjectTagThreshold)
	g.op(wasmenc.OpI64LtU)
	g.iff(wasmenc.TypeVoid)
	c.U64Const(rtabi.JSFalse)
	g.set(v)
	g.br(done)
	g.end()

	g.get(a)
	g.op(wasmenc.OpI32WrapI64)
	c.LocalSet(g.fx.i0)
	c.I32Const(instanceofMaxHops)
	c.LocalSet(g.fx.i3)

	walk := g.loop()

	c.LocalGet(g.fx.i0)
	g.mem(wasmenc.OpI32Load, 2, abi.OffObjShape)
	g.mem(wasmenc.OpI32Load, 2, abi.OffShapeProto)
	c.LocalTee(g.fx.i2)
	g.op(wasmenc.OpI32Eqz)
	g.iff(wasmenc.TypeVoid)
	// A Proxy has no shape prototype and is exotic: the helper walks it.
	c.LocalGet(g.fx.i0)
	g.mem(wasmenc.OpI32Load8U, 0, abi.OffObjIsExoticByte)
	c.I32Const(int32(abi.MaskObjIsExotic))
	g.op(wasmenc.OpI32And)
	g.brIf(slow)
	c.U64Const(rtabi.JSFalse)
	g.set(v)
	g.br(done)
	g.end()

	c.LocalGet(g.fx.i2)
	c.LocalGet(g.fx.i1)
	g.op(wasmenc.OpI32Eq)
	g.iff(wasmenc.TypeVoid)
	c.U64Const(rtabi.JSTrue)
	g.set(v)
	g.br(done)
	g.end()

	c.LocalGet(g.fx.i2)
	c.LocalSet(g.fx.i0)
	c.LocalGet(g.fx.i3)
	c.I32Const(1)
	g.op(wasmenc.OpI32Sub)
	c.LocalTee(g.fx.i3)
	g.brIf(walk)
	g.br(slow)
	g.end() // walk
	g.end() // slow

	// qjs_rt_instanceof_ic consumes both operands.
	g.valueCall(v, rtabi.InstanceofIC, consAll, func() {
		g.get(a)
		g.get(b)
		g.icPtr(v.Site)
	})
	g.end() // done

	return true
}

// globalTarget validates the global variable cache entry of site: the
// global var object's shape must be the entry's, and for a property of
// the global object (holder 0) the global object's shape must be the one
// it recorded in proto_epoch. It leaves the entry in fx.i2, the holder
// flag in fx.i0 (1: global_var_obj, a lexical binding) and the target
// object in fx.i1, or branches to label slow (baseline's
// emitGuardGlobalICTarget).
func (g *gen) globalTarget(site int32, slow int) {
	c := g.c
	abi := g.abi

	c.LocalGet(paramICData)
	g.op(wasmenc.OpI32Eqz)
	g.brIf(slow)
	g.icEntry(site)

	c.LocalGet(paramCtx)
	g.mem(wasmenc.OpI32Load, 2, abi.OffCtxGlobalVarObj)
	c.LocalTee(g.fx.i1)
	g.mem(wasmenc.OpI32Load, 2, abi.OffObjShape)
	g.mem(wasmenc.OpI32Load, 2, abi.OffShapeID)
	c.LocalTee(g.fx.i0)
	g.op(wasmenc.OpI32Eqz)
	g.brIf(slow)
	c.LocalGet(g.fx.i0)
	c.LocalGet(g.fx.i2)
	g.mem(wasmenc.OpI32Load, 2, rtabi.OffICShapeID)
	g.op(wasmenc.OpI32Ne)
	g.brIf(slow)

	c.LocalGet(g.fx.i2)
	g.mem(wasmenc.OpI32Load, 2, rtabi.OffICHolderPtr)
	c.LocalTee(g.fx.i0)
	g.op(wasmenc.OpI32Eqz)
	g.iff(wasmenc.TypeVoid)
	c.LocalGet(paramCtx)
	g.mem(wasmenc.OpI32Load, 2, abi.OffCtxGlobalObj)
	c.LocalTee(g.fx.i1)
	g.mem(wasmenc.OpI32Load, 2, abi.OffObjShape)
	g.mem(wasmenc.OpI32Load, 2, abi.OffShapeID)
	c.LocalTee(g.fx.i3)
	g.op(wasmenc.OpI32Eqz)
	g.brIf(slow)
	c.LocalGet(g.fx.i3)
	c.LocalGet(g.fx.i2)
	g.mem(wasmenc.OpI32Load, 2, rtabi.OffICProtoEpoch)
	g.op(wasmenc.OpI32Ne)
	g.brIf(slow)
	g.end()

	// The slot's address.
	c.LocalGet(g.fx.i1)
	g.mem(wasmenc.OpI32Load, 2, abi.OffObjProp)
	c.LocalGet(g.fx.i2)
	g.mem(wasmenc.OpI32Load, 2, rtabi.OffICSlotOffset)
	g.op(wasmenc.OpI32Add)
	c.LocalSet(g.fx.i1)
}

// tdzSlow branches to label slow when the lexical global binding (holder
// flag fx.i0 set) holding the value in local l is uninitialized; the
// helper throws the ReferenceError.
func (g *gen) tdzSlow(l uint32, slow int) {
	c := g.c

	c.LocalGet(g.fx.i0)
	g.iff(wasmenc.TypeVoid)
	c.LocalGet(l)
	c.U64Const(rtabi.JSUninitialized)
	g.op(wasmenc.OpI64Eq)
	g.brIf(slow)
	g.end()
}

// fastGetGlobal lowers a global variable read through the global cache.
func (g *gen) fastGetGlobal(v *mir.Value) bool {
	if !g.globalIC(v) {
		return false
	}

	c := g.c

	var undefOK int32
	if v.Op == mir.OpGetGlobalUndef {
		undefOK = 1
	}

	done := g.blk(wasmenc.TypeVoid)
	slow := g.blk(wasmenc.TypeVoid)

	g.globalTarget(v.Site, slow)
	c.LocalGet(g.fx.i1)
	g.mem(wasmenc.OpI64Load, 3, g.abi.OffPropValue)
	c.LocalSet(g.fx.l0)
	g.tdzSlow(g.fx.l0, slow)
	g.dupIfRC(g.fx.l0)
	c.LocalGet(g.fx.l0)
	g.set(v)
	g.br(done)
	g.end() // slow

	g.valueCall(v, rtabi.GetVarIC, consNone, func() {
		g.atom(uint32(v.Aux), v.PC)
		c.I32Const(undefOK)
		g.icPtr(v.Site)
	})
	g.end() // done

	return true
}

// fastPutGlobal lowers a plain global variable write (val consumed)
// through the global cache; initializations always take the helper.
func (g *gen) fastPutGlobal(v *mir.Value) bool {
	if v.Op != mir.OpPutGlobal || !g.globalIC(v) {
		return false
	}

	c := g.c
	val := v.Args[0]

	done := g.blk(wasmenc.TypeVoid)
	slow := g.blk(wasmenc.TypeVoid)

	g.globalTarget(v.Site, slow)
	c.LocalGet(g.fx.i1)
	g.mem(wasmenc.OpI64Load, 3, g.abi.OffPropValue)
	c.LocalSet(g.fx.l0)
	g.tdzSlow(g.fx.l0, slow)
	c.LocalGet(g.fx.i1)
	g.get(val)
	g.mem(wasmenc.OpI64Store, 3, g.abi.OffPropValue)
	g.freeIfRC(g.fx.l0)
	g.br(done)
	g.end() // slow

	g.statusCall(v, rtabi.PutVarIC, consAll, func() {
		g.atom(uint32(v.Aux), v.PC)
		g.get(val)
		c.I32Const(0)
		g.icPtr(v.Site)
	})
	g.end() // done

	return true
}
