package codegen

import (
	"fmt"
	"math"

	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmenc"
	"github.com/ironpark/qngg/aot/internal/wasmmod"
)

// Operand masks of the runtime helpers: bit i set when the helper consumes
// operand i (on both its success and its exception path). The lowering
// reconciles them with the op table: an operand the op borrows but the
// helper consumes is duplicated before the call; one the op consumes but
// the helper borrows is freed after it.
const (
	consNone uint64 = 0
	cons0    uint64 = 1 << 0
	cons1    uint64 = 1 << 1
	cons2    uint64 = 1 << 2
	consAll  uint64 = ^uint64(0)
)

var binaryOpcodes = [...]qjsbc.Op{
	mir.BinSub: qjsbc.OpSub, mir.BinMul: qjsbc.OpMul, mir.BinDiv: qjsbc.OpDiv, mir.BinMod: qjsbc.OpMod,
	mir.BinPow: qjsbc.OpPow, mir.BinShl: qjsbc.OpShl, mir.BinSar: qjsbc.OpSar, mir.BinShr: qjsbc.OpShr,
	mir.BinAnd: qjsbc.OpAnd, mir.BinOr: qjsbc.OpOr, mir.BinXor: qjsbc.OpXor,
}

var compareOpcodes = [...]qjsbc.Op{
	mir.CmpLt: qjsbc.OpLt, mir.CmpLte: qjsbc.OpLte, mir.CmpGt: qjsbc.OpGt, mir.CmpGte: qjsbc.OpGte,
	mir.CmpEq: qjsbc.OpEq, mir.CmpNeq: qjsbc.OpNeq,
}

var unaryOpcodes = [...]qjsbc.Op{
	mir.UnNeg: qjsbc.OpNeg, mir.UnPlus: qjsbc.OpPlus, mir.UnInc: qjsbc.OpInc, mir.UnDec: qjsbc.OpDec,
	mir.UnBitNot: qjsbc.OpNot,
}

// get pushes v.
func (g *gen) get(v *mir.Value) {
	if l := g.loc[v.ID]; l != noLocal {
		g.c.LocalGet(l)

		return
	}

	g.c.U64Const(g.constBits(v))
}

// constBits returns the boxed value of a rematerialized constant.
func (g *gen) constBits(v *mir.Value) uint64 {
	switch v.Op {
	case mir.OpConstUndef:
		return rtabi.JSUndefined
	case mir.OpConstNull:
		return rtabi.JSNull
	case mir.OpConstUninit:
		return rtabi.JSUninitialized
	case mir.OpConstBool:
		if v.Aux != 0 {
			return rtabi.JSTrue
		}

		return rtabi.JSFalse
	case mir.OpConstInt32:
		return rtabi.BoxInt32(int32(v.Aux))
	case mir.OpConstFloat64:
		return rtabi.BoxFloat64(math.Float64frombits(uint64(v.Aux)))
	case mir.OpConstBigInt32:
		return rtabi.BoxShortBigInt(int32(v.Aux))
	case mir.OpConstPool:
		k := g.fn.CPool[v.Aux]

		switch k.Kind {
		case qjsbc.ConstNull:
			return rtabi.JSNull
		case qjsbc.ConstBool:
			if k.Bool {
				return rtabi.JSTrue
			}

			return rtabi.JSFalse
		case qjsbc.ConstInt32:
			return rtabi.BoxInt32(k.Int)
		case qjsbc.ConstFloat64:
			return rtabi.BoxFloat64(k.Num)
		default:
			return rtabi.JSUndefined
		}
	default:
		panic(fmt.Sprintf("mir/codegen: %v has no local", v))
	}
}

// set pops the result of v into its local.
func (g *gen) set(v *mir.Value) {
	if l := g.loc[v.ID]; l != noLocal {
		g.c.LocalSet(l)

		return
	}

	g.op(wasmenc.OpDrop)
}

// mayRC reports whether v may hold a reference count in a local.
func (g *gen) mayRC(v *mir.Value) bool {
	return v.Rep == mir.RepTagged && v.Type&rcTypes != 0 && g.loc[v.ID] != noLocal
}

func (g *gen) dupVal(v *mir.Value) {
	if g.mayRC(v) {
		g.dupIfRC(g.loc[v.ID])
	}
}

func (g *gen) freeVal(v *mir.Value) {
	if g.mayRC(v) {
		g.freeIfRC(g.loc[v.ID])
	}
}

// dupIfRC increments the reference count of the value in local l if it
// has one (inline, like baseline's emitDupIfRC).
func (g *gen) dupIfRC(l uint32) {
	c := g.c

	c.LocalGet(l)
	c.U64Const(rtabi.RefCountThreshold)
	g.op(wasmenc.OpI64GeU)
	c.If(wasmenc.TypeVoid)

	if g.abi.RefcountNegOffset != 0 {
		c.LocalGet(l)
		g.op(wasmenc.OpI32WrapI64)
		c.I32Const(int32(g.abi.RefcountNegOffset))
		g.op(wasmenc.OpI32Sub)
		c.LocalTee(g.rcPtr)
		c.LocalGet(g.rcPtr)
		g.mem(wasmenc.OpI32Load, 2, 0)
		c.I32Const(1)
		g.op(wasmenc.OpI32Add)
		g.mem(wasmenc.OpI32Store, 2, 0)
	} else {
		c.LocalGet(l)
		g.call(rtabi.DupValue)
	}

	c.End()
}

// freeIfRC releases the value in local l if it has a reference count,
// calling the runtime only for the last reference.
func (g *gen) freeIfRC(l uint32) {
	c := g.c

	c.LocalGet(l)
	c.U64Const(rtabi.RefCountThreshold)
	g.op(wasmenc.OpI64GeU)
	c.If(wasmenc.TypeVoid)

	if g.abi.RefcountNegOffset != 0 {
		c.LocalGet(l)
		g.op(wasmenc.OpI32WrapI64)
		c.I32Const(int32(g.abi.RefcountNegOffset))
		g.op(wasmenc.OpI32Sub)
		c.LocalTee(g.rcPtr)
		g.mem(wasmenc.OpI32Load, 2, 0)
		c.I32Const(1)
		g.op(wasmenc.OpI32Sub)
		c.LocalTee(g.rcCnt)
		c.I32Const(0)
		g.op(wasmenc.OpI32GtS)
		c.If(wasmenc.TypeVoid)
		c.LocalGet(g.rcPtr)
		c.LocalGet(g.rcCnt)
		g.mem(wasmenc.OpI32Store, 2, 0)
		c.Else()
		c.LocalGet(paramCtx)
		c.LocalGet(l)
		g.call(rtabi.FreeValue)
		c.End()
	} else {
		c.LocalGet(paramCtx)
		c.LocalGet(l)
		g.call(rtabi.FreeValue)
	}

	c.End()
}

// curPC records the bytecode position of pc in the frame, for backtraces
// (baseline's emitUpdateCurPC).
func (g *gen) curPC(pc int32) {
	if g.entry != nil {
		g.entryCurPC(pc)

		return
	}

	if pc < 0 || !g.needs.stackFrame {
		return
	}

	g.c.LocalGet(g.fnStackFrame)
	g.c.LocalGet(g.fnBCBuf)
	g.c.I32Const(pc + 1)
	g.op(wasmenc.OpI32Add)
	g.mem(wasmenc.OpI32Store, 2, g.abi.OffStackFrameCurPC)
}

// atom pushes the runtime atom of atom a of the instruction at pc: a
// file-local atom is read from the instruction in the bytecode.
func (g *gen) atom(a uint32, pc int32) {
	if !atomNeedsLoad(a) {
		g.c.I32Const(int32(a))

		return
	}

	g.c.LocalGet(g.fnBCBuf)
	g.mem(wasmenc.OpI32Load, 0, uint32(pc)+1)
}

// icPtr pushes the address of IC site's entry in aot_ic, or 0 without
// one (baseline's emitICPtr).
func (g *gen) icPtr(site int32) {
	c := g.c

	if site < 0 {
		c.I32Const(0)

		return
	}

	c.LocalGet(g.pIC)
	c.If(wasmenc.TypeI32)
	c.LocalGet(g.pIC)

	if off := uint32(site) * g.abi.SizeofPropIC; off != 0 {
		c.I32Const(int32(off))
		g.op(wasmenc.OpI32Add)
	}

	c.Else()
	c.I32Const(0)
	c.End()
}

// tempSP reserves n JSValue slots on the C stack at g.tmpPtr.
func (g *gen) tempSP(n int) {
	g.needSP = true
	bytes := (n*8 + 15) &^ 15

	if bytes == 0 {
		bytes = 16
	}

	g.c.GlobalGet(0)
	g.c.LocalTee(g.savedSP)
	g.c.I32Const(int32(bytes))
	g.op(wasmenc.OpI32Sub)
	g.c.LocalTee(g.tmpPtr)
	g.c.GlobalSet(0)
}

func (g *gen) restoreSP() {
	g.c.LocalGet(g.savedSP)
	g.c.GlobalSet(0)
}

// storeSlots writes vs to the slots at g.tmpPtr.
func (g *gen) storeSlots(vs []*mir.Value) {
	for i, a := range vs {
		g.c.LocalGet(g.tmpPtr)
		g.get(a)
		g.mem(wasmenc.OpI64Store, 3, uint32(i)*8)
	}
}

// excDepth returns the br depth of v's exception: its landing pad, or its
// exit node.
func (g *gen) excDepth(v *mir.Value) uint32 {
	b := v.Block
	if i := len(b.Insts) - 1; i >= 0 && b.Insts[i] == v && !g.throwsToExit(b, i) {
		return g.mustDepth(frameBlock, b.Succs[1].ID)
	}

	return g.mustDepth(frameExit, g.exitOf[v.ID])
}

// checkVal branches to v's exception target if v's result is
// JS_EXCEPTION.
func (g *gen) checkVal(v *mir.Value) {
	g.get(v)
	g.c.U64Const(rtabi.JSException)
	g.op(wasmenc.OpI64Eq)
	g.c.BrIf(g.excDepth(v))
}

// prep records the pc of an op that observes frames and duplicates the
// operands the helper consumes but the op borrows.
func (g *gen) prep(v *mir.Value, helperCons uint64) {
	if v.Info().Flags&mir.FObservesFrames != 0 {
		g.curPC(v.PC)
	}

	in := v.Info()

	for i, a := range v.Args {
		if consumes(helperCons, i) && in.OperandOwn(i) == mir.Borrow {
			g.dupVal(a)
		}
	}
}

// post frees the operands the op consumes but the helper borrows.
func (g *gen) post(v *mir.Value, helperCons uint64) {
	in := v.Info()

	for i, a := range v.Args {
		if !consumes(helperCons, i) && in.OperandOwn(i) == mir.Consume {
			g.freeVal(a)
		}
	}
}

func consumes(mask uint64, i int) bool {
	return i >= 64 && mask == consAll || i < 64 && mask&(1<<i) != 0
}

// valueCall lowers an op to a helper returning a JSValue: prep, args (the
// pushes after ctx), the call, the result, post and the exception check.
func (g *gen) valueCall(v *mir.Value, imp rtabi.Import, helperCons uint64, args func()) {
	g.prep(v, helperCons)
	g.c.LocalGet(paramCtx)
	args()
	g.call(imp)
	g.set(v)
	g.post(v, helperCons)

	if v.Info().Flags&mir.FMayThrow != 0 {
		g.checkVal(v)
	}
}

// statusCall lowers an op to a helper returning a status (nonzero on an
// exception).
func (g *gen) statusCall(v *mir.Value, imp rtabi.Import, helperCons uint64, args func()) {
	g.prep(v, helperCons)
	g.c.LocalGet(paramCtx)
	args()
	g.call(imp)
	g.c.LocalSet(g.tmpI0)
	g.post(v, helperCons)
	g.c.LocalGet(g.tmpI0)
	g.c.BrIf(g.excDepth(v))
}

// throwError raises one of the runtime's errors and branches to v's
// exception target.
func (g *gen) throwError(v *mir.Value, atom int32, code int32) {
	g.curPC(v.PC)
	g.c.LocalGet(paramCtx)
	g.c.I32Const(atom)
	g.c.I32Const(code)
	g.call(rtabi.ThrowError)
	g.op(wasmenc.OpDrop)
	g.c.Br(g.excDepth(v))
}

// isNullish pushes whether the tagged value on the stack is null or
// undefined.
func (g *gen) isNullish() {
	g.c.I64Const(32)
	g.op(wasmenc.OpI64ShrU, wasmenc.OpI32WrapI64)
	g.c.I32Const(rtabi.TagNull)
	g.op(wasmenc.OpI32Sub)
	g.c.I32Const(2)
	g.op(wasmenc.OpI32LtU)
}

// boolToJS turns the i32 on the stack into a JS boolean.
func (g *gen) boolToJS() {
	g.op(wasmenc.OpI64ExtendI32U)
	g.c.U64Const(rtabi.JSFalse)
	g.op(wasmenc.OpI64Or)
}

// toBool pushes the truth of x as an i32 (x borrowed).
func (g *gen) toBool(x *mir.Value) {
	c := g.c

	g.get(x)
	c.I64Const(32)
	g.op(wasmenc.OpI64ShrU, wasmenc.OpI32WrapI64)
	c.I32Const(rtabi.TagUninitialized)
	g.op(wasmenc.OpI32LtU) // int, bool, null, undefined: the payload
	c.If(wasmenc.TypeI32)
	g.get(x)
	g.op(wasmenc.OpI32WrapI64)
	c.I32Const(0)
	g.op(wasmenc.OpI32Ne)
	c.Else()
	g.dupVal(x)
	c.LocalGet(paramCtx)
	g.get(x)
	g.call(rtabi.ToBool)
	c.End()
}

// varRefPtr pushes the JSVarRef pointer of frame slot slot.
func (g *gen) varRefPtr(slot int64) {
	vr := g.varRefIdx(slot)
	if !g.vrSpill {
		g.c.LocalGet(g.capVR[vr])

		return
	}

	g.c.LocalGet(g.vrBase)
	g.mem(wasmenc.OpI32Load, 2, uint32(vr)*4)
}

// storeVarRefPtr stores the pointer in g.tmpI0 as slot's JSVarRef.
func (g *gen) storeVarRefPtr(slot int64) {
	vr := g.varRefIdx(slot)
	if !g.vrSpill {
		g.c.LocalGet(g.tmpI0)
		g.c.LocalSet(g.capVR[vr])

		return
	}

	g.c.LocalGet(g.vrBase)
	g.c.LocalGet(g.tmpI0)
	g.mem(wasmenc.OpI32Store, 2, uint32(vr)*4)
}

func (g *gen) varRefIdx(slot int64) int {
	return g.fn.VarDefs[slot].VarRefIdx
}

// closurePValue pushes the address of closure variable k's value.
func (g *gen) closurePValue(k int64) {
	g.c.LocalGet(g.outerVarRefs)
	g.mem(wasmenc.OpI32Load, 2, uint32(k)*4)
	g.mem(wasmenc.OpI32Load, 2, g.abi.OffVarRefPValue)
}

// setProj stores the extra result k of v, held in local src, into its
// projection, or frees it when no projection reads it.
func (g *gen) setProj(v *mir.Value, k int, src uint32) {
	if ps := g.projs[v]; k < len(ps) && ps[k] != nil && g.loc[ps[k].ID] != noLocal {
		g.c.LocalGet(src)
		g.c.LocalSet(g.loc[ps[k].ID])

		return
	}

	if extra := v.Info().Extra; k-1 < len(extra) && extra[k-1]&rcTypes != 0 {
		g.freeIfRC(src)
	}
}

// inst lowers b.Insts[i].
//
//nolint:gocyclo,cyclop,funlen,maintidx,gocognit // one case per op
func (g *gen) inst(b *mir.Block, i int, v *mir.Value) error {
	c := g.c
	a := v.Args
	atom := func() { g.atom(uint32(v.Aux), v.PC) }
	get := func(k int) func() { return func() { g.get(a[k]) } }

	if g.fast(b, i, v) {
		return nil
	}

	switch v.Op {
	case mir.OpProj, mir.OpCatch:
		// Written by their op (see setProj, pad).
	case mir.OpThis, mir.OpFuncObj, mir.OpArgCount:
		// Parameters.
	case mir.OpParam:
		if v.NumUses() == 0 || g.entry != nil {
			break
		}

		c.I32Const(int32(v.Aux))
		c.LocalGet(g.pArgc)
		g.op(wasmenc.OpI32LtS)
		c.If(wasmenc.TypeI64)
		c.LocalGet(g.pArgv)
		g.mem(wasmenc.OpI64Load, 3, uint32(v.Aux)*8)
		c.Else()
		c.U64Const(rtabi.JSUndefined)
		c.End()
		g.set(v)
	case mir.OpNewTarget:
		if v.NumUses() == 0 {
			break
		}

		if g.entry != nil {
			// A fast-ABI entry is never a constructor's.
			c.U64Const(rtabi.JSUndefined)
			g.set(v)

			break
		}

		if g.abi.OffRTAOTNewTarget == 0 {
			return fmt.Errorf("%w: no rt->aot_cur_new_target offset", ErrUnsupported)
		}

		c.LocalGet(g.fnRT)
		g.mem(wasmenc.OpI64Load, 3, g.abi.OffRTAOTNewTarget)
		g.set(v)
	case mir.OpConstUndef, mir.OpConstNull, mir.OpConstUninit, mir.OpConstBool, mir.OpConstInt32,
		mir.OpConstFloat64, mir.OpConstBigInt32:
		if l := g.loc[v.ID]; l != noLocal {
			c.U64Const(g.constBits(v))
			c.LocalSet(l)
		}
	case mir.OpConstPool:
		if isRemat(g.fn, v) {
			break
		}

		// Borrowed from the function's constant pool (ResBorrowFrame).
		c.LocalGet(g.fnCPool)
		g.mem(wasmenc.OpI64Load, 3, uint32(v.Aux)*8)
		g.set(v)
	case mir.OpConstEmptyString:
		// A constant is borrowed (ResBorrowFrame): the atom keeps the
		// string alive, so drop the reference the helper returns.
		c.LocalGet(paramCtx)
		c.I32Const(int32(rtabi.AtomEmptyString))
		g.call(rtabi.AtomToValue)
		g.set(v)
		g.freeVal(v)
	case mir.OpConstAtom:
		g.valueCall(v, rtabi.AtomToValue, consNone, atom)
	case mir.OpPrivateSymbol:
		g.valueCall(v, rtabi.PrivateSymbol, consNone, atom)

	case mir.OpInitLocalRef:
		g.curPC(v.PC)
		c.LocalGet(paramCtx)
		c.I32Const(int32(g.varRefIdx(v.Aux)))
		g.get(a[0])
		g.call(rtabi.NewVarRef)
		c.LocalTee(g.tmpI0)
		g.op(wasmenc.OpI32Eqz)
		c.BrIf(g.excDepth(v))
		g.storeVarRefPtr(v.Aux)
	case mir.OpLoadLocalRef:
		g.varRefPtr(v.Aux)
		g.mem(wasmenc.OpI64Load, 3, g.abi.OffVarRefValue)
		g.set(v)
	case mir.OpStoreLocalRef:
		g.varRefPtr(v.Aux)
		g.mem(wasmenc.OpI64Load, 3, g.abi.OffVarRefValue)
		c.LocalSet(g.tmpL0)
		g.varRefPtr(v.Aux)
		g.get(a[0])
		g.mem(wasmenc.OpI64Store, 3, g.abi.OffVarRefValue)
		g.freeIfRC(g.tmpL0)
	case mir.OpCloseLocalRef:
		g.curPC(v.PC)
		c.LocalGet(paramCtx)
		c.I32Const(int32(g.varRefIdx(v.Aux)))
		g.call(rtabi.CloseLoc)
		c.LocalTee(g.tmpI0)
		g.op(wasmenc.OpI32Eqz)
		c.BrIf(g.excDepth(v))
		g.storeVarRefPtr(v.Aux)
	case mir.OpLoadClosure:
		g.closurePValue(v.Aux)
		g.mem(wasmenc.OpI64Load, 3, 0)
		g.set(v)
	case mir.OpStoreClosure:
		g.closurePValue(v.Aux)
		c.LocalTee(g.tmpPtr)
		g.mem(wasmenc.OpI64Load, 3, 0)
		c.LocalSet(g.tmpL0)
		c.LocalGet(g.tmpPtr)
		g.get(a[0])
		g.mem(wasmenc.OpI64Store, 3, 0)
		g.freeIfRC(g.tmpL0)
	case mir.OpCheckInit, mir.OpCheckNotInit:
		g.get(a[0])
		c.U64Const(rtabi.JSUninitialized)

		if v.Op == mir.OpCheckInit {
			g.op(wasmenc.OpI64Eq)
		} else {
			g.op(wasmenc.OpI64Ne)
		}

		g.ifVoid()

		switch {
		case v.Aux>>32 != 0:
			g.throwError(v, int32(uint32(v.Aux)), rtabi.ThrowUninitVarRef)
		case v.Op == mir.OpCheckInit:
			g.throwError(v, int32(v.Aux)-int32(g.fn.ArgCount), rtabi.ThrowUninitLocal)
		default:
			g.throwError(v, 0, rtabi.ThrowThisInitOnce)
		}

		g.end()

		if v.Op == mir.OpCheckInit {
			g.get(a[0])
			g.set(v)
		}
	case mir.OpToThis:
		g.toThis(v)

	case mir.OpBinary:
		op := mir.BinaryOp(v.Aux)
		if op == mir.BinAdd {
			g.valueCall(v, rtabi.Add, consAll, func() { g.get(a[0]); g.get(a[1]) })

			break
		}

		imp := rtabi.BinaryArith
		if op >= mir.BinShl {
			imp = rtabi.BinaryBit
		}

		g.valueCall(v, imp, consAll, func() {
			c.I32Const(int32(binaryOpcodes[op]))
			g.get(a[0])
			g.get(a[1])
		})
	case mir.OpCompare:
		g.cmpCall(v, compareOpcodes[v.Aux])
	case mir.OpStrictEq:
		op := qjsbc.OpStrictEq
		if v.Aux != 0 {
			op = qjsbc.OpStrictNeq
		}

		g.cmpCall(v, op)
	case mir.OpIn:
		g.cmpCall(v, qjsbc.OpIn)
	case mir.OpPrivateIn:
		g.cmpCall(v, qjsbc.OpPrivateIn)
	case mir.OpInstanceof:
		if g.opt.EnableICFastPath && v.Site >= 0 && g.abi.HasPropIC() {
			g.valueCall(v, rtabi.InstanceofIC, consAll, func() {
				g.get(a[0])
				g.get(a[1])
				g.icPtr(v.Site)
			})

			break
		}

		g.cmpCall(v, qjsbc.OpInstanceof)
	case mir.OpUnary:
		g.valueCall(v, rtabi.Unary, consAll, func() {
			c.I32Const(int32(unaryOpcodes[v.Aux]))
			g.get(a[0])
		})
	case mir.OpPostIncDec:
		g.postIncDec(v)
	case mir.OpLNot:
		g.toBool(a[0])
		g.op(wasmenc.OpI32Eqz)
		g.boolToJS()
		g.set(v)
	case mir.OpTypeTest:
		g.typeTest(v)
	case mir.OpTypeof:
		g.valueCall(v, rtabi.Typeof, consAll, get(0))
	case mir.OpToPropKey:
		g.valueCall(v, rtabi.ToPropkey, consAll, get(0))
	case mir.OpToPropKey2:
		g.get(a[0])
		g.isNullish()
		g.ifVoid()
		g.throwError(v, 0, rtabi.ThrowValueHasNoProperty)
		g.end()
		g.valueCall(v, rtabi.ToPropkey, cons1, get(1))
	case mir.OpToObject:
		g.valueCall(v, rtabi.ToObject, consAll, get(0))
	case mir.OpDelete:
		g.valueCall(v, rtabi.Delete, consAll, func() { g.get(a[0]); g.get(a[1]) })

	case mir.OpGetField, mir.OpGetLength:
		g.valueCall(v, rtabi.GetFieldIC, consNone, func() {
			g.get(a[0])

			if v.Op == mir.OpGetLength {
				c.I32Const(int32(rtabi.AtomLength))
			} else {
				atom()
			}

			g.icPtr(v.Site)
		})
	case mir.OpPutField:
		g.statusCall(v, rtabi.PutFieldIC, consAll, func() {
			g.get(a[0])
			atom()
			g.get(a[1])
			g.icPtr(v.Site)
		})
	case mir.OpGetElem:
		g.valueCall(v, rtabi.GetArrayEl, cons1, func() { g.get(a[0]); g.get(a[1]) })
	case mir.OpPutElem:
		g.statusCall(v, rtabi.PutArrayEl, consAll, func() { g.get(a[0]); g.get(a[1]); g.get(a[2]) })
	case mir.OpDefineField:
		g.statusCall(v, rtabi.DefineField, cons1, func() { g.get(a[0]); atom(); g.get(a[1]) })
	case mir.OpDefineMethod:
		g.statusCall(v, rtabi.DefineMethod, cons1, func() {
			g.get(a[0])
			atom()
			g.get(a[1])
			c.I32Const(int32(v.Aux >> 32))
		})
	case mir.OpDefineMethodComputed:
		g.statusCall(v, rtabi.DefineMethodComputed, cons1|cons2, func() {
			g.get(a[0])
			g.get(a[1])
			g.get(a[2])
			c.I32Const(int32(v.Aux))
		})
	case mir.OpDefineArrayEl:
		g.statusCall(v, rtabi.DefineArrayEl, cons2, func() { g.get(a[0]); g.get(a[1]); g.get(a[2]) })
	case mir.OpAppend:
		g.appendOp(v)
	case mir.OpSetName:
		g.statusCall(v, rtabi.SetName, consNone, func() { g.get(a[0]); atom() })
	case mir.OpSetNameComputed:
		g.statusCall(v, rtabi.SetNameComputed, consNone, func() { g.get(a[1]); g.get(a[0]) })
	case mir.OpSetHomeObject:
		c.LocalGet(paramCtx)
		g.get(a[1])
		g.get(a[0])
		g.call(rtabi.SetHomeObject)
	case mir.OpSetProto:
		g.statusCall(v, rtabi.SetProto, cons1, func() { g.get(a[0]); g.get(a[1]) })
	case mir.OpGetSuper:
		g.valueCall(v, rtabi.GetSuper, consAll, get(0))
	case mir.OpGetSuperValue:
		g.valueCall(v, rtabi.GetSuperValue, consAll, func() { g.get(a[0]); g.get(a[1]); g.get(a[2]) })
	case mir.OpPutSuperValue:
		g.statusCall(v, rtabi.PutSuperValue, consAll, func() { g.get(a[0]); g.get(a[1]); g.get(a[2]); g.get(a[3]) })
	case mir.OpCopyDataProperties:
		g.statusCall(v, rtabi.CopyDataProperties, consNone, func() { g.get(a[0]); g.get(a[1]); g.get(a[2]) })
	case mir.OpGetPrivateField:
		g.valueCall(v, rtabi.GetPrivateField, consAll, func() { g.get(a[0]); g.get(a[1]) })
	case mir.OpPutPrivateField:
		g.statusCall(v, rtabi.PutPrivateField, consAll, func() { g.get(a[0]); g.get(a[1]); g.get(a[2]) })
	case mir.OpDefinePrivateField:
		g.statusCall(v, rtabi.DefinePrivateField, cons1|cons2, func() { g.get(a[0]); g.get(a[1]); g.get(a[2]) })
	case mir.OpAddBrand:
		g.statusCall(v, rtabi.AddBrand, consAll, func() { g.get(a[0]); g.get(a[1]) })
	case mir.OpCheckBrand:
		g.statusCall(v, rtabi.CheckBrand, consNone, func() { g.get(a[0]); g.get(a[1]) })

	case mir.OpGetGlobal, mir.OpGetGlobalUndef:
		var undefOK int32
		if v.Op == mir.OpGetGlobalUndef {
			undefOK = 1
		}

		if g.globalIC(v) {
			g.valueCall(v, rtabi.GetVarIC, consNone, func() { atom(); c.I32Const(undefOK); g.icPtr(v.Site) })
		} else {
			g.valueCall(v, rtabi.GetVar, consNone, func() { atom(); c.I32Const(undefOK) })
		}
	case mir.OpPutGlobal, mir.OpPutGlobalInit:
		var isInit int32
		if v.Op == mir.OpPutGlobalInit {
			isInit = 1
		}

		if g.globalIC(v) {
			g.statusCall(v, rtabi.PutVarIC, consAll, func() {
				atom()
				g.get(a[0])
				c.I32Const(isInit)
				g.icPtr(v.Site)
			})
		} else {
			g.statusCall(v, rtabi.PutVar, consAll, func() { atom(); g.get(a[0]); c.I32Const(isInit) })
		}
	case mir.OpDefineGlobalVar, mir.OpCheckDefineGlobalVar:
		var checkOnly int32
		if v.Op == mir.OpCheckDefineGlobalVar {
			checkOnly = 1
		}

		g.statusCall(v, rtabi.DefineVar, consNone, func() { atom(); c.I32Const(int32(v.Aux >> 32)); c.I32Const(checkOnly) })
	case mir.OpDefineGlobalFunc:
		g.statusCall(v, rtabi.DefineFunc, consAll, func() { atom(); g.get(a[0]); c.I32Const(int32(v.Aux >> 32)) })
	case mir.OpDeleteGlobal:
		g.valueCall(v, rtabi.DeleteVar, consNone, atom)
	case mir.OpMakeGlobalRef, mir.OpMakeLocalRef:
		imp, args := rtabi.MakeVarRef, atom
		if v.Op == mir.OpMakeLocalRef {
			imp = rtabi.MakeLocalRef
			args = func() {
				c.I32Const(int32(v.Aux >> 48))
				atom()
				c.I32Const(int32(uint16(v.Aux >> 32)))
			}
		}

		g.outCall(v, imp, consNone, 1, args, func() {
			g.mem(wasmenc.OpI64Load, 3, 0)
			c.LocalSet(g.tmpL1)
		})
		g.setProj(v, 1, g.tmpL1)
	case mir.OpGetRefValue:
		g.valueCall(v, rtabi.GetRefValue, consNone, func() { g.get(a[0]); g.get(a[1]) })
	case mir.OpPutRefValue:
		g.statusCall(v, rtabi.PutRefValue, consAll, func() { g.get(a[0]); g.get(a[1]); g.get(a[2]) })

	case mir.OpCall:
		if g.recordsCallIC(v.Site) {
			g.recordCallIC(v.Site, a[0])
		}

		g.prep(v, consAll)
		g.callN(v, a[0], nil, a[1:])
		g.set(v)
		g.checkVal(v)
	case mir.OpCallMethod:
		g.prep(v, consAll)
		g.callN(v, a[0], a[1], a[2:])
		g.set(v)
		g.checkVal(v)
	case mir.OpConstruct:
		g.prep(v, consAll)
		g.tempSP(len(a) - 2)
		g.storeSlots(a[2:])
		c.LocalGet(paramCtx)
		g.get(a[0])
		g.get(a[1])
		c.I32Const(int32(len(a) - 2))
		c.LocalGet(g.tmpPtr)
		g.call(rtabi.CallCtor)
		g.set(v)
		g.restoreSP()
		g.checkVal(v)
	case mir.OpApply:
		g.valueCall(v, rtabi.Apply, consAll, func() {
			g.get(a[0])
			g.get(a[1])
			g.get(a[2])
			c.I32Const(int32(v.Aux))
		})
	case mir.OpNewObject:
		g.valueCall(v, rtabi.NewObject, consNone, func() {})
	case mir.OpNewArray:
		if len(a) == 0 {
			g.valueCall(v, rtabi.NewArray, consNone, func() {})

			break
		}

		g.prep(v, consAll)
		g.tempSP(len(a))
		g.storeSlots(a)
		c.LocalGet(paramCtx)
		c.I32Const(int32(len(a)))
		c.LocalGet(g.tmpPtr)
		g.call(rtabi.ArrayFrom)
		g.set(v)
		g.restoreSP()
		g.checkVal(v)
	case mir.OpNewClosure:
		g.valueCall(v, rtabi.Fclosure, consNone, func() { c.I32Const(int32(v.Aux)) })
	case mir.OpSpecialObject:
		g.valueCall(v, rtabi.SpecialObject, consNone, func() {
			c.I32Const(int32(v.Aux))
			c.LocalGet(g.pArgc)
			c.LocalGet(g.pArgv)
		})
	case mir.OpRest:
		g.valueCall(v, rtabi.Rest, consNone, func() {
			c.I32Const(int32(v.Aux))
			c.LocalGet(g.pArgc)
			c.LocalGet(g.pArgv)
		})
	case mir.OpRegexp:
		g.valueCall(v, rtabi.Regexp, consAll, func() { g.get(a[0]); g.get(a[1]) })
	case mir.OpDefineClass, mir.OpDefineClassComputed:
		g.defineClass(v)
	case mir.OpInitCtor:
		g.valueCall(v, rtabi.InitCtor, consNone, func() {
			c.LocalGet(paramFuncObj)
			c.LocalGet(g.pArgc)
			c.LocalGet(g.pArgv)
		})
	case mir.OpCheckCtor:
		g.get(a[0])
		c.U64Const(rtabi.JSUndefined)
		g.op(wasmenc.OpI64Eq)
		g.ifVoid()
		g.throwError(v, 0, rtabi.ThrowClassCtorNoNew)
		g.end()
	case mir.OpCheckCtorReturn:
		g.get(a[0])
		c.U64Const(rtabi.JSUndefined)
		g.op(wasmenc.OpI64Ne)
		g.get(a[0])
		c.U64Const(rtabi.ObjectTagThreshold)
		g.op(wasmenc.OpI64LtU, wasmenc.OpI32And)
		g.ifVoid()
		g.throwError(v, 0, rtabi.ThrowDerivedCtorReturn)
		g.end()
		g.get(a[0])
		c.U64Const(rtabi.JSUndefined)
		g.op(wasmenc.OpI64Eq)
		g.boolToJS()
		g.set(v)
	case mir.OpCheckObject:
		g.get(a[0])
		c.U64Const(rtabi.ObjectTagThreshold)
		g.op(wasmenc.OpI64LtU)
		g.ifVoid()
		g.throwError(v, 0, rtabi.ThrowNotAnObject)
		g.end()
	case mir.OpForInStart:
		g.valueCall(v, rtabi.ForInStart, consAll, get(0))
	case mir.OpForInNext:
		g.outCall(v, rtabi.ForInNext, consNone, 1, func() { g.get(a[0]) }, func() {
			g.mem(wasmenc.OpI64Load, 3, 0)
			c.LocalSet(g.tmpL1)
		})
		g.setProj(v, 1, g.tmpL1)
	case mir.OpForOfStart:
		g.outCall(v, rtabi.ForOfStart, consAll, 1, func() { g.get(a[0]) }, func() {
			g.mem(wasmenc.OpI64Load, 3, 0)
			c.LocalSet(g.tmpL1)
		})
		g.setProj(v, 1, g.tmpL1)
	case mir.OpForOfNext:
		g.forOfNext(v)
	case mir.OpIteratorNext:
		g.valueCall(v, rtabi.Call1, consAll, func() { g.get(a[0]); g.get(a[1]); g.get(a[2]) })
	case mir.OpIteratorGetValueDone, mir.OpIteratorCall:
		imp, mask, args := rtabi.IteratorGetValueDone, consAll, get(0)
		if v.Op == mir.OpIteratorCall {
			imp, mask = rtabi.IteratorCall, cons1
			args = func() { g.get(a[0]); g.get(a[1]); c.I32Const(int32(v.Aux)) }
		}

		g.outCall(v, imp, mask, 1, args, func() {
			g.mem(wasmenc.OpI64Load, 3, 0)
			c.LocalSet(g.tmpL1)
		})
		g.setProj(v, 1, g.tmpL1)
	case mir.OpIteratorClose:
		g.statusCall(v, rtabi.IteratorClose, consAll, func() { g.get(a[0]); c.I32Const(0) })
	case mir.OpIteratorCloseThrow:
		return fmt.Errorf("%w: iterator close outside a landing pad", ErrUnsupported)

	case mir.OpToBool:
		g.toBool(a[0])
		g.set(v)
	case mir.OpBox:
		g.box(v)
	case mir.OpUnboxInt32:
		g.get(a[0])
		g.op(wasmenc.OpI32WrapI64)
		g.set(v)
	case mir.OpUnboxFloat64:
		g.unboxFloat64(v)

	case mir.OpInterruptPoll:
		g.interruptPoll(v)
	case mir.OpStackCheck:
		g.stackCheck(v)

	case mir.OpDup:
		g.get(a[0])
		g.set(v)

		if g.abi.HasDirectCall() && borrowCallArg(b, i, v) {
			g.fx.fused[v] = true
		} else {
			g.dupVal(v)
		}
	case mir.OpFree:
		g.freeVal(a[0])
	case mir.OpStressCheck, mir.OpDeoptIf, mir.OpCheckTag:
		g.deoptInst(b, v)
	case mir.OpAllocObj:
		g.allocObj(b, v)
	case mir.OpCharCodeAtOK, mir.OpCharCodeAt, mir.OpIsBytecodeFunc:
		g.methodIntrinsic(v)
	case mir.OpArrayPushOK, mir.OpArrayPush, mir.OpArrayPopOK, mir.OpArrayPop:
		g.arrayIntrinsic(v)
	default:
		if isSpecOp(v.Op) {
			g.specInst(v)

			break
		}

		if isLoopOp(v.Op) {
			return g.loopInst(v)
		}

		return fmt.Errorf("%w: op %v", ErrUnsupported, v.Op)
	}

	_ = b
	_ = i

	return nil
}

func (g *gen) cmpCall(v *mir.Value, op qjsbc.Op) {
	g.valueCall(v, rtabi.Cmp, consAll, func() {
		g.c.I32Const(int32(op))
		g.get(v.Args[0])
		g.get(v.Args[1])
	})
}

func (g *gen) globalIC(v *mir.Value) bool {
	return g.opt.EnableICFastPath && v.Site >= 0 && g.abi.HasGlobalIC()
}

func (g *gen) recordsCallIC(site int32) bool {
	return g.opt.EnableSpeculate && site >= 0 && g.abi.HasPropIC()
}

// recordCallIC records the callee of a call site for Tier 1.5 (baseline's
// emitRecordCallIC).
func (g *gen) recordCallIC(site int32, fn *mir.Value) {
	c := g.c

	c.LocalGet(g.pIC)
	c.If(wasmenc.TypeVoid)
	g.get(fn)
	c.U64Const(rtabi.ObjectTagThreshold)
	g.op(wasmenc.OpI64GeU)
	c.If(wasmenc.TypeVoid)
	c.LocalGet(g.pIC)

	if off := uint32(site) * g.abi.SizeofPropIC; off != 0 {
		c.I32Const(int32(off))
		g.op(wasmenc.OpI32Add)
	}

	c.LocalTee(g.rcPtr)
	g.mem(wasmenc.OpI32Load, 2, rtabi.OffICShapeID)
	c.LocalTee(g.tmpI0)
	g.get(fn)
	g.op(wasmenc.OpI32WrapI64, wasmenc.OpI32Ne)
	c.LocalGet(g.tmpI0)
	c.I32Const(-1)
	g.op(wasmenc.OpI32Ne, wasmenc.OpI32And)
	c.If(wasmenc.TypeVoid)
	c.LocalGet(paramCtx)
	g.get(fn)
	c.LocalGet(g.rcPtr)
	g.call(rtabi.RecordCallIC)
	c.End()
	c.End()
	c.End()
}

// callN calls fn with this (undefined if nil) and args, all consumed,
// leaving the result on the stack (the call v's).
func (g *gen) callN(v, fn, this *mir.Value, args []*mir.Value) {
	if !g.abi.HasDirectCall() {
		g.slowCallN(fn, this, args)

		return
	}

	// Try the direct AOT -> AOT call first (baseline's emitCallDirect): the
	// helper borrows its operands and returns JS_UNINITIALIZED when the
	// callee is not direct-callable, for the qjs_rt_call* fallback, which
	// consumes them.
	c := g.c
	n := len(args)

	if g.directArgc == nil {
		g.directArgc = map[int]bool{}
	}

	g.directArgc[min(n, 4)] = true
	g.needSP, g.needMemory = true, true

	// prep and tailCall already materialized the caller frame via curPC.
	pushHead := func() {
		c.LocalGet(paramCtx)
		c.LocalGet(g.fnStackFrame)
		c.LocalGet(g.fnRT)
		g.get(fn)

		if this != nil {
			g.get(this)
		} else {
			c.U64Const(rtabi.JSUndefined)
		}
	}

	invoke := func() { c.CallHelper(wasmmod.DirectCallHelperID(n)) }

	if g.in.DirectCall != nil && v != nil {
		if idx, ok := g.in.DirectCall(v, n); ok {
			invoke = func() { c.CallExtraHelper(idx) }
		}
	}

	if n <= 3 {
		self := g.selfCall(v, fn, this, args)

		pushHead()

		for _, x := range args {
			g.get(x)
		}

		invoke()

		if self {
			g.end()
		}

		c.LocalSet(g.tmpL1)
	} else {
		g.tempSP(n)
		g.storeSlots(args)
		pushHead()
		c.I32Const(int32(n))
		c.LocalGet(g.tmpPtr)
		invoke()
		c.LocalSet(g.tmpL1)
		g.restoreSP()
	}

	c.LocalGet(g.tmpL1)
	c.U64Const(rtabi.JSUninitialized)
	g.op(wasmenc.OpI64Eq)
	g.ifType(wasmenc.TypeI64)

	if v != nil {
		for _, a := range v.Args {
			if a.Op == mir.OpDup && g.fx.fused[a] {
				g.dupVal(a)
			}
		}
	}

	g.slowCallN(fn, this, args)
	c.Else()

	for _, x := range append([]*mir.Value{fn, this}, args...) {
		if x != nil && (x.Op != mir.OpDup || !g.fx.fused[x]) {
			g.freeVal(x)
		}
	}

	c.LocalGet(g.tmpL1)
	g.end()
}

// slowCallN calls fn through qjs_rt_call*, which consumes the callee, this
// and the arguments; the result is left on the stack.
func (g *gen) slowCallN(fn, this *mir.Value, args []*mir.Value) {
	c := g.c
	pushThis := func() {
		if this != nil {
			g.get(this)
		} else {
			c.U64Const(rtabi.JSUndefined)
		}
	}

	if len(args) <= 3 {
		c.LocalGet(paramCtx)
		g.get(fn)
		pushThis()

		for _, x := range args {
			g.get(x)
		}

		g.call([...]rtabi.Import{rtabi.Call0, rtabi.Call1, rtabi.Call2, rtabi.Call3}[len(args)])

		return
	}

	g.tempSP(len(args))
	g.storeSlots(args)
	c.LocalGet(paramCtx)
	g.get(fn)
	pushThis()
	c.I32Const(int32(len(args)))
	c.LocalGet(g.tmpPtr)
	g.call(rtabi.Call)
	c.LocalSet(g.tmpL0)
	g.restoreSP()
	c.LocalGet(g.tmpL0)
}

// outCall lowers an op whose helper returns a JSValue and writes more
// results through a pointer to nOut slots on the C stack; read loads them
// (the slot address is on the stack) before the stack is released.
func (g *gen) outCall(v *mir.Value, imp rtabi.Import, helperCons uint64, nOut int, args, read func()) {
	g.prep(v, helperCons)
	g.tempSP(nOut)
	g.c.LocalGet(paramCtx)
	args()
	g.c.LocalGet(g.tmpPtr)
	g.call(imp)
	g.set(v)
	g.c.LocalGet(g.tmpPtr)
	read()
	g.restoreSP()
	g.post(v, helperCons)
	g.checkVal(v)
}

// postIncDec: the helper returns the updated value and writes the old one
// (converted to a numeric) through a pointer; the op's result is the old
// value, its projection 1 the updated one.
func (g *gen) postIncDec(v *mir.Value) {
	c := g.c
	op := qjsbc.OpPostInc

	if mir.UnaryOp(v.Aux) == mir.UnDec {
		op = qjsbc.OpPostDec
	}

	g.prep(v, consAll)
	g.tempSP(1)
	c.LocalGet(paramCtx)
	c.I32Const(int32(op))
	g.get(v.Args[0])
	c.LocalGet(g.tmpPtr)
	g.call(rtabi.PostInc)
	c.LocalSet(g.tmpL1)
	c.LocalGet(g.tmpPtr)
	g.mem(wasmenc.OpI64Load, 3, 0)
	c.LocalSet(g.tmpL0)
	g.restoreSP()
	c.LocalGet(g.tmpL1)
	c.U64Const(rtabi.JSException)
	g.op(wasmenc.OpI64Eq)
	c.BrIf(g.excDepth(v))
	c.LocalGet(g.tmpL0)
	g.set(v)
	g.setProj(v, 1, g.tmpL1)
}

// appendOp: sp_buf = [arr, pos, enum]; the helper updates pos and
// consumes enum.
func (g *gen) appendOp(v *mir.Value) {
	c := g.c

	g.prep(v, cons2)
	g.tempSP(3)
	g.storeSlots(v.Args)
	c.LocalGet(paramCtx)
	c.LocalGet(g.tmpPtr)
	g.call(rtabi.Append)
	c.LocalSet(g.tmpI0)
	c.LocalGet(g.tmpPtr)
	g.mem(wasmenc.OpI64Load, 3, 8)
	g.set(v)
	g.restoreSP()
	c.LocalGet(g.tmpI0)
	c.BrIf(g.excDepth(v))
}

// defineClass: sp_buf = [key?, parent, bfunc] becomes [key?, ctor, proto].
// The optional computed name is borrowed; parent and
// bfunc are consumed either way.
func (g *gen) defineClass(v *mir.Value) {
	c := g.c

	computed := len(v.Args) - 2
	base := uint32(computed) * 8
	g.prep(v, consAll<<computed)
	g.tempSP(len(v.Args))
	g.storeSlots(v.Args)
	c.LocalGet(paramCtx)
	c.LocalGet(g.tmpPtr)
	g.atom(uint32(v.Aux), v.PC)
	c.I32Const(int32(v.Aux >> 32))
	c.I32Const(int32(computed))
	g.call(rtabi.DefineClass)
	c.LocalSet(g.tmpI0)
	c.LocalGet(g.tmpPtr)
	g.mem(wasmenc.OpI64Load, 3, base)
	c.LocalSet(g.tmpL0)
	c.LocalGet(g.tmpPtr)
	g.mem(wasmenc.OpI64Load, 3, base+8)
	c.LocalSet(g.tmpL1)
	g.restoreSP()
	c.LocalGet(g.tmpI0)
	c.BrIf(g.excDepth(v))
	c.LocalGet(g.tmpL0)
	g.set(v)
	g.setProj(v, 1, g.tmpL1)
}

// forOfNext: sp_buf = [iter, next, catch offset], then out_done; the
// helper replaces iter with undefined when the iteration ends or fails.
func (g *gen) forOfNext(v *mir.Value) {
	c := g.c

	g.prep(v, cons0)
	g.tempSP(4)
	g.storeSlots(v.Args)
	c.LocalGet(g.tmpPtr)
	c.U64Const(rtabi.JSUndefined)
	g.mem(wasmenc.OpI64Store, 3, 16)
	c.LocalGet(paramCtx)
	c.LocalGet(g.tmpPtr)
	c.LocalGet(g.tmpPtr)
	c.I32Const(24)
	g.op(wasmenc.OpI32Add)
	g.call(rtabi.ForOfNext)
	g.set(v)
	c.LocalGet(g.tmpPtr)
	g.mem(wasmenc.OpI64Load, 3, 24)
	c.LocalSet(g.tmpL1)
	c.LocalGet(g.tmpPtr)
	g.mem(wasmenc.OpI64Load, 3, 0)
	c.LocalSet(g.tmpL0)
	g.restoreSP()
	g.checkVal(v)
	g.setProj(v, 1, g.tmpL1)
	g.setProj(v, 2, g.tmpL0)
}

func (g *gen) typeTest(v *mir.Value) {
	c := g.c
	x := v.Args[0]

	switch mir.TestOp(v.Aux) {
	case mir.TestUndefined:
		g.get(x)
		c.U64Const(rtabi.JSUndefined)
		g.op(wasmenc.OpI64Eq)
	case mir.TestNull:
		g.get(x)
		c.U64Const(rtabi.JSNull)
		g.op(wasmenc.OpI64Eq)
	case mir.TestNullish:
		g.get(x)
		g.isNullish()
	case mir.TestTypeofUndefined, mir.TestTypeofFunction:
		var isFunc int32
		if mir.TestOp(v.Aux) == mir.TestTypeofFunction {
			isFunc = 1
		}

		g.dupVal(x)
		c.LocalGet(paramCtx)
		g.get(x)
		c.I32Const(isFunc)
		g.call(rtabi.TypeofIs)
		g.set(v)

		return
	}

	g.boolToJS()
	g.set(v)
}

func (g *gen) box(v *mir.Value) {
	if x := v.Args[0]; x.Rep == mir.RepFloat64 {
		// js_number, as baseline boxes its intrinsics' results: an int32
		// when exact (code that expects ints keeps its fast paths).
		g.get(x)
		g.c.LocalSet(g.fx.f1)
		g.boxNumberF64(g.fx.f1)
		g.set(v)

		return
	}

	g.boxed(v.Args[0])
	g.set(v)
}

func (g *gen) unboxFloat64(v *mir.Value) {
	c := g.c
	x := v.Args[0]

	g.get(x)
	c.I64Const(32)
	g.op(wasmenc.OpI64ShrU, wasmenc.OpI64Eqz)
	c.If(wasmenc.TypeF64)
	g.get(x)
	g.op(wasmenc.OpI32WrapI64, wasmenc.OpF64ConvertI32S)
	c.Else()
	g.get(x)
	c.U64Const(rtabi.Float64TagAddend << 32)
	g.op(wasmenc.OpI64Add, wasmenc.OpF64ReinterpretI64)
	c.End()
	g.set(v)
}

// interruptPoll counts loop iterations in a local and polls every
// interruptStride (baseline's emitInterruptCheck). An interrupt is
// uncatchable: it never goes to a landing pad.
func (g *gen) interruptPoll(v *mir.Value) {
	if g.opt.DisableInterrupts {
		return
	}

	c := g.c

	c.LocalGet(g.intCountdown)
	c.I32Const(1)
	g.op(wasmenc.OpI32Sub)
	c.LocalTee(g.intCountdown)
	c.I32Const(0)
	g.op(wasmenc.OpI32LeS)
	g.ifVoid()
	c.I32Const(interruptStride)
	c.LocalSet(g.intCountdown)
	c.LocalGet(paramCtx)
	c.LocalGet(paramCtx)
	g.mem(wasmenc.OpI32Load, 2, g.abi.OffCtxInterruptCounter)
	c.I32Const(interruptStride)
	g.op(wasmenc.OpI32Sub)
	c.LocalTee(g.tmpI0)
	g.mem(wasmenc.OpI32Store, 2, g.abi.OffCtxInterruptCounter)
	c.LocalGet(g.tmpI0)
	c.I32Const(0)
	g.op(wasmenc.OpI32LeS)
	g.ifVoid()

	if g.needs.specBudget {
		// A hot loop: make the next call speculate.
		c.LocalGet(g.fnBytecode)
		g.mem(wasmenc.OpI32Load, 2, g.abi.OffFuncBCAOTSpecBudget)
		c.I32Const(1)
		g.op(wasmenc.OpI32GtU)
		c.If(wasmenc.TypeVoid)
		c.LocalGet(g.fnBytecode)
		c.I32Const(1)
		g.mem(wasmenc.OpI32Store, 2, g.abi.OffFuncBCAOTSpecBudget)
		c.End()
	}

	g.curPC(v.PC)
	c.LocalGet(paramCtx)
	g.call(rtabi.PollInterrupt)
	c.BrIf(g.excDepth(v))
	g.end()
	g.end()
}

// stackCheck compares __stack_pointer with the runtime's limit before
// calling qjs_rt_check_stack (baseline's prologue check).
func (g *gen) stackCheck(v *mir.Value) {
	if g.opt.DisableStackCheck || g.entry != nil {
		// A fast-ABI entry checks the stack in its prologue.
		return
	}

	c := g.c

	if g.abi.HasInlineStackCheck() {
		g.needSP = true

		c.GlobalGet(0)
		c.LocalGet(g.fnRT)
		g.mem(wasmenc.OpI32Load, 2, g.abi.OffRTStackLimit)
		g.op(wasmenc.OpI32LtU)
		g.ifVoid()
		g.curPC(v.PC)
		c.LocalGet(paramCtx)
		g.call(rtabi.CheckStack)
		c.BrIf(g.excDepth(v))
		g.end()

		return
	}

	g.curPC(v.PC)
	c.LocalGet(paramCtx)
	g.call(rtabi.CheckStack)
	c.BrIf(g.excDepth(v))
}

// throwTerm lowers TermThrow: the value (or the error of throw_error) is
// thrown, then control goes to the landing pad or leaves the function.
func (g *gen) throwTerm(b *mir.Block) error {
	c := g.c
	t := &b.Term

	g.curPC(t.PC)
	c.LocalGet(paramCtx)

	if len(t.Args) == 1 {
		g.get(t.Args[0])
		g.call(rtabi.Throw)
	} else {
		g.atom(uint32(t.Aux), t.PC)
		c.I32Const(int32(t.Aux >> 32))
		g.call(rtabi.ThrowError)
	}

	g.op(wasmenc.OpDrop)

	if len(b.Succs) == 1 {
		return g.doBranch(b, 0)
	}

	c.Br(g.mustDepth(frameExit, g.exitOf[g.f.NumValues+b.ID]))

	return nil
}

// tailCall lowers TermTailCall as a call and a return; the terminator
// consumes its operands, as the call helpers do.
func (g *gen) tailCall(b *mir.Block) {
	c := g.c
	t := &b.Term
	method := t.Aux>>32 != 0

	if !method && g.recordsCallIC(t.Site) {
		g.recordCallIC(t.Site, t.Args[0])
	}

	// What the frame still holds is released before the call (the RC
	// pass's TermUnwindSet); the call's exception exit frees nothing.
	for _, x := range g.unwind.TermUnwindSet(b) {
		g.freeVal(x)
	}

	g.curPC(t.PC)

	if method {
		g.callN(nil, t.Args[0], t.Args[1], t.Args[2:])
	} else {
		g.callN(nil, t.Args[0], nil, t.Args[1:])
	}

	c.LocalTee(g.tmpL0)
	c.U64Const(rtabi.JSException)
	g.op(wasmenc.OpI64Eq)
	c.BrIf(g.mustDepth(frameExit, g.exitOf[g.f.NumValues+b.ID]))
	c.LocalGet(g.tmpL0)
	g.releaseVarRefSpill()
	g.entryLeave(false)
	g.op(wasmenc.OpReturn)
}

// borrowCallArg recognizes an RC copy made just for a call. A frame
// reference or an owned source stays live across the borrowing helper.
// Even when the call also consumes the source, it releases it only after
// the helper returns. A heap borrow could be invalidated by the callee.
// Only the consuming slow path needs the copy. Require adjacency (apart
// from other copies) so no exception exit has to unwind the deferred Dup.
func borrowCallArg(b *mir.Block, i int, v *mir.Value) bool {
	own := v.Args[0].Info().ResOwn
	if (own != mir.ResBorrowFrame && own != mir.ResOwned) || v.NumUses() != 1 {
		return false
	}

	u := v.Uses()[0].User
	if u == nil || (u.Op != mir.OpCall && u.Op != mir.OpCallMethod) || u.Block != b {
		return false
	}
	// Bound the scan for large argument lists.
	for _, w := range b.Insts[i+1 : min(i+9, len(b.Insts))] {
		if w.Op != mir.OpDup {
			return u == w
		}
	}

	return false
}
