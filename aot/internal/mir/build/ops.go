package build

import (
	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
)

// inst translates instruction i.
func (b *builder) inst(i int) {
	ci := &b.c.insts[i]
	b.idx, b.sp = i, ci.depth

	if b.stateIdx != i {
		b.state, b.stateIdx = nil, -1
	}

	switch {
	case b.pushOp(ci.inst):
	case b.stackOp(ci.inst):
	case b.localOp(ci.inst):
	case b.valueOp(ci.inst):
	case b.propertyOp(ci.inst):
	case b.callOp(ci.inst):
	case b.controlOp(ci):
	default:
		bailf(ReasonInternal, "no translation for %v", ci.inst.Op)
	}

	if b.cur != nil && ci.afterDepth >= 0 && b.sp != ci.afterDepth {
		bailf(ReasonInternal, "%v leaves depth %d, want %d", ci.inst.Op, b.sp, ci.afterDepth)
	}
}

// pushOp translates the pushes of constants.
func (b *builder) pushOp(in qjsbc.Inst) bool {
	switch in.Op {
	case qjsbc.OpPushI32:
		if b.c.placeholder != nil && b.c.placeholder[b.idx] {
			b.pushAny(b.retAddr) // the return address of a cloned gosub
		} else {
			b.push(b.constant(mir.OpConstInt32, int64(in.A)))
		}
	case qjsbc.OpPushConst:
		if b.o0 {
			b.push(b.cur.NewValue(mir.OpConstPool, int64(in.A)))
		} else {
			b.push(b.constant(mir.OpConstPool, int64(in.A)))
		}
	case qjsbc.OpUndefined:
		b.push(b.constant(mir.OpConstUndef, 0))
	case qjsbc.OpNull:
		b.push(b.constant(mir.OpConstNull, 0))
	case qjsbc.OpPushFalse:
		b.push(b.constant(mir.OpConstBool, 0))
	case qjsbc.OpPushTrue:
		b.push(b.constant(mir.OpConstBool, 1))
	case qjsbc.OpPushBigintI32:
		b.push(b.constant(mir.OpConstBigInt32, int64(in.A)))
	case qjsbc.OpPushEmptyString:
		b.push(b.constant(mir.OpConstEmptyString, 0))
	case qjsbc.OpNop:
	default:
		return false
	}

	return true
}

// stackOp translates the stack shuffles.
func (b *builder) stackOp(in qjsbc.Inst) bool {
	switch in.Op {
	case qjsbc.OpDrop:
		b.popAny()
	case qjsbc.OpNip: // a b -> b
		b.shuffle(2, 1)
	case qjsbc.OpNip1: // a b c -> b c
		b.shuffle(3, 1, 2)
	case qjsbc.OpDup: // a -> a, a
		b.shuffle(1, 0, 0)
	case qjsbc.OpDup1: // a b -> a, a b
		b.shuffle(2, 0, 0, 1)
	case qjsbc.OpDup2: // a b -> a b a b
		b.shuffle(2, 0, 1, 0, 1)
	case qjsbc.OpDup3: // a b c -> a b c a b c
		b.shuffle(3, 0, 1, 2, 0, 1, 2)
	case qjsbc.OpInsert2: // obj a -> a obj a
		b.shuffle(2, 1, 0, 1)
	case qjsbc.OpInsert3: // obj prop a -> a obj prop a
		b.shuffle(3, 2, 0, 1, 2)
	case qjsbc.OpInsert4: // this obj prop a -> a this obj prop a
		b.shuffle(4, 3, 0, 1, 2, 3)
	case qjsbc.OpPerm3: // obj a b -> a obj b
		b.shuffle(3, 1, 0, 2)
	case qjsbc.OpPerm4: // obj prop a b -> a obj prop b
		b.shuffle(4, 2, 0, 1, 3)
	case qjsbc.OpPerm5: // this obj prop a b -> a this obj prop b
		b.shuffle(5, 3, 0, 1, 2, 4)
	case qjsbc.OpSwap: // a b -> b a
		b.shuffle(2, 1, 0)
	case qjsbc.OpSwap2: // a b c d -> c d a b
		b.shuffle(4, 2, 3, 0, 1)
	case qjsbc.OpRot3l: // x a b -> a b x
		b.shuffle(3, 1, 2, 0)
	case qjsbc.OpRot3r: // a b x -> x a b
		b.shuffle(3, 2, 0, 1)
	case qjsbc.OpRot4l: // x a b c -> a b c x
		b.shuffle(4, 1, 2, 3, 0)
	case qjsbc.OpRot5l: // x a b c d -> a b c d x
		b.shuffle(5, 1, 2, 3, 4, 0)
	default:
		return false
	}

	return true
}

// localOp translates the accesses to arguments, locals and closure
// variables.
func (b *builder) localOp(in qjsbc.Inst) bool {
	arg, loc := int(in.A), b.nargs+int(in.A)

	switch in.Op {
	case qjsbc.OpGetArg:
		b.push(b.load(arg))
	case qjsbc.OpPutArg:
		b.store(arg, b.pop())
	case qjsbc.OpSetArg:
		v := b.pop()
		b.store(arg, v)
		b.push(v)
	case qjsbc.OpGetLoc:
		b.push(b.load(loc))
	case qjsbc.OpPutLoc:
		b.store(loc, b.pop())
	case qjsbc.OpSetLoc:
		v := b.pop()
		b.store(loc, v)
		b.push(v)
	case qjsbc.OpSetLocUninitialized:
		b.store(loc, b.constant(mir.OpConstUninit, 0))
	case qjsbc.OpGetLocCheck:
		b.push(b.emit(mir.OpCheckInit, int64(loc), b.load(loc)))
	case qjsbc.OpPutLocCheck:
		v := b.pop()
		b.emit(mir.OpCheckInit, int64(loc), b.load(loc))
		b.store(loc, v)
	case qjsbc.OpPutLocCheckInit:
		v := b.pop()
		b.emit(mir.OpCheckNotInit, int64(loc), b.load(loc))
		b.store(loc, v)
	case qjsbc.OpCloseLoc:
		if b.captured[b.slotOf(loc)] {
			b.emit(mir.OpCloseLocalRef, int64(loc))
		}
	case qjsbc.OpIncLoc, qjsbc.OpDecLoc:
		op := mir.UnInc
		if in.Op == qjsbc.OpDecLoc {
			op = mir.UnDec
		}

		b.store(loc, b.emit(mir.OpUnary, int64(op), b.load(loc)))
	case qjsbc.OpAddLoc:
		v := b.pop()
		b.store(loc, b.emit(mir.OpBinary, int64(mir.BinAdd), b.load(loc), v))
	case qjsbc.OpGetVarRef:
		b.push(b.emit(mir.OpLoadClosure, b.closure(in.A)))
	case qjsbc.OpPutVarRef:
		b.emit(mir.OpStoreClosure, b.closure(in.A), b.pop())
	case qjsbc.OpSetVarRef:
		v := b.pop()
		b.emit(mir.OpStoreClosure, b.closure(in.A), v)
		b.push(v)
	case qjsbc.OpGetVarRefCheck:
		k := b.closure(in.A)
		b.push(b.emit(mir.OpCheckInit, k|1<<32, b.emit(mir.OpLoadClosure, k)))
	case qjsbc.OpPutVarRefCheck, qjsbc.OpPutVarRefCheckInit:
		k := b.closure(in.A)
		v := b.pop()

		check := mir.OpCheckInit
		if in.Op == qjsbc.OpPutVarRefCheckInit {
			check = mir.OpCheckNotInit
		}

		b.emit(check, k|1<<32, b.emit(mir.OpLoadClosure, k))
		b.emit(mir.OpStoreClosure, k, v)
	default:
		return false
	}

	return true
}

var binaryOps = map[qjsbc.Op]mir.BinaryOp{
	qjsbc.OpAdd: mir.BinAdd, qjsbc.OpSub: mir.BinSub, qjsbc.OpMul: mir.BinMul, qjsbc.OpDiv: mir.BinDiv,
	qjsbc.OpMod: mir.BinMod, qjsbc.OpPow: mir.BinPow, qjsbc.OpShl: mir.BinShl, qjsbc.OpSar: mir.BinSar,
	qjsbc.OpShr: mir.BinShr, qjsbc.OpAnd: mir.BinAnd, qjsbc.OpOr: mir.BinOr, qjsbc.OpXor: mir.BinXor,
}

var compareOps = map[qjsbc.Op]mir.CompareOp{
	qjsbc.OpLt: mir.CmpLt, qjsbc.OpLte: mir.CmpLte, qjsbc.OpGt: mir.CmpGt, qjsbc.OpGte: mir.CmpGte,
	qjsbc.OpEq: mir.CmpEq, qjsbc.OpNeq: mir.CmpNeq,
}

var unaryOps = map[qjsbc.Op]mir.UnaryOp{
	qjsbc.OpNeg: mir.UnNeg, qjsbc.OpPlus: mir.UnPlus, qjsbc.OpInc: mir.UnInc, qjsbc.OpDec: mir.UnDec,
	qjsbc.OpNot: mir.UnBitNot,
}

var testOps = map[qjsbc.Op]mir.TestOp{
	qjsbc.OpIsUndefinedOrNull: mir.TestNullish, qjsbc.OpIsUndefined: mir.TestUndefined,
	qjsbc.OpIsNull: mir.TestNull, qjsbc.OpTypeofIsUndefined: mir.TestTypeofUndefined,
	qjsbc.OpTypeofIsFunction: mir.TestTypeofFunction,
}

// valueOp translates the operators and the value-producing instructions.
func (b *builder) valueOp(in qjsbc.Inst) bool {
	if op, ok := binaryOps[in.Op]; ok {
		b.binary(op)

		return true
	}

	if op, ok := compareOps[in.Op]; ok {
		b.compare(op)

		return true
	}

	if op, ok := unaryOps[in.Op]; ok {
		b.unary(mir.OpUnary, int64(op))

		return true
	}

	if op, ok := testOps[in.Op]; ok {
		b.unary(mir.OpTypeTest, int64(op))

		return true
	}

	switch in.Op {
	case qjsbc.OpStrictEq, qjsbc.OpStrictNeq:
		y := b.pop()
		x := b.pop()

		var neg int64
		if in.Op == qjsbc.OpStrictNeq {
			neg = 1
		}

		b.push(b.emit(mir.OpStrictEq, neg, x, y))
	case qjsbc.OpPostInc, qjsbc.OpPostDec:
		op := mir.UnInc
		if in.Op == qjsbc.OpPostDec {
			op = mir.UnDec
		}

		r := b.emit(mir.OpPostIncDec, int64(op), b.pop())
		b.push(r)
		b.push(b.proj(r, 1))
	case qjsbc.OpLnot:
		b.unary(mir.OpLNot, 0)
	case qjsbc.OpTypeof:
		b.unary(mir.OpTypeof, 0)
	case qjsbc.OpToPropkey:
		b.unary(mir.OpToPropKey, 0)
	case qjsbc.OpToObject:
		b.unary(mir.OpToObject, 0)
	case qjsbc.OpToPropkey2: // obj v -> obj key
		v := b.pop()
		o := b.pop()
		k := b.emit(mir.OpToPropKey2, 0, o, v)
		b.push(o)
		b.push(k)
	case qjsbc.OpCheckObject:
		v := b.pop()
		b.emit(mir.OpCheckObject, 0, v)
		b.push(v)
	case qjsbc.OpIn, qjsbc.OpInstanceof, qjsbc.OpDelete, qjsbc.OpPrivateIn:
		y := b.pop()
		x := b.pop()
		b.push(b.emit(map[qjsbc.Op]mir.Op{
			qjsbc.OpIn: mir.OpIn, qjsbc.OpInstanceof: mir.OpInstanceof,
			qjsbc.OpDelete: mir.OpDelete, qjsbc.OpPrivateIn: mir.OpPrivateIn,
		}[in.Op], 0, x, y))
	case qjsbc.OpFclosure:
		b.push(b.emit(mir.OpNewClosure, int64(in.A)))
	case qjsbc.OpPushAtomValue:
		b.push(b.emit(mir.OpConstAtom, int64(in.Atom)))
	case qjsbc.OpPrivateSymbol:
		b.push(b.emit(mir.OpPrivateSymbol, int64(in.Atom)))
	case qjsbc.OpPushThis:
		this := b.f.Params[mir.ParamThis]
		if !b.fn.Strict {
			this = b.emit(mir.OpToThis, 0, this)
		}

		b.push(this)
	case qjsbc.OpObject:
		b.push(b.emit(mir.OpNewObject, 0))
	case qjsbc.OpSpecialObject:
		switch in.A {
		case rtabi.SpecialObjectThisFunc:
			b.push(b.f.Params[mir.ParamFuncObj])
		case rtabi.SpecialObjectNewTarget:
			b.push(b.f.Params[mir.ParamNewTarget])
		default:
			b.push(b.emit(mir.OpSpecialObject, int64(in.A)))
		}
	case qjsbc.OpRest:
		b.push(b.emit(mir.OpRest, int64(in.A)))
	case qjsbc.OpRegexp: // pattern bytecode -> regexp
		y := b.pop()
		x := b.pop()
		b.push(b.emit(mir.OpRegexp, 0, x, y))
	case qjsbc.OpGetSuper:
		b.unary(mir.OpGetSuper, 0)
	default:
		return false
	}

	return true
}

// propertyOp translates the property, global and class instructions.
func (b *builder) propertyOp(in qjsbc.Inst) bool {
	atom := int64(in.Atom)

	switch in.Op {
	case qjsbc.OpGetField:
		b.push(b.emit(mir.OpGetField, atom, b.pop()))
	case qjsbc.OpGetField2: // obj -> obj value
		o := b.pop()
		v := b.emit(mir.OpGetField, atom, o)
		b.push(o)
		b.push(v)
	case qjsbc.OpGetLength:
		b.push(b.emit(mir.OpGetLength, 0, b.pop()))
	case qjsbc.OpPutField: // obj v ->
		v := b.pop()
		b.emit(mir.OpPutField, atom, b.pop(), v)
	case qjsbc.OpGetArrayEl, qjsbc.OpGetArrayEl2: // obj key -> value | obj value
		k := b.pop()
		o := b.pop()
		v := b.emit(mir.OpGetElem, 0, o, k)

		if in.Op == qjsbc.OpGetArrayEl2 {
			b.push(o)
		}

		b.push(v)
	case qjsbc.OpPutArrayEl: // obj key v ->
		vs := b.popN(3)
		b.emit(mir.OpPutElem, 0, vs...)
	case qjsbc.OpDefineField: // obj v -> obj
		v := b.pop()
		o := b.pop()
		// A field of a fused object literal (see analyzeObjLiterals).
		slot := int64(b.c.insts[b.idx].litSlotIdx + 1)
		b.emit(mir.OpDefineField, atom|slot<<32, o, v)
		b.push(o)
	case qjsbc.OpSetName: // f -> f
		v := b.pop()
		b.emit(mir.OpSetName, atom, v)
		b.push(v)
	case qjsbc.OpSetNameComputed, qjsbc.OpSetHomeObject: // name|home f -> name|home f
		vs := b.popN(2)

		op := mir.OpSetNameComputed
		if in.Op == qjsbc.OpSetHomeObject {
			op = mir.OpSetHomeObject
		}

		b.emit(op, 0, vs[1], vs[0]) // the function first
		b.push(vs[0])
		b.push(vs[1])
	case qjsbc.OpGetSuperValue: // this obj key -> value
		vs := b.popN(3)
		b.push(b.emit(mir.OpGetSuperValue, 0, vs...))
	case qjsbc.OpPutSuperValue: // this obj key v ->
		vs := b.popN(4)
		b.emit(mir.OpPutSuperValue, 0, vs...)
	case qjsbc.OpCopyDataProperties: // the stack is unchanged
		mask := int(in.A)
		at := func(off int) *mir.Value {
			v := b.readVar(b.nslots+b.sp-1-off, b.cur)
			if b.isSentinel(v) {
				bailf(ReasonMarkerAsValue, "catch offset or return address used as a value at inst %d", b.idx)
			}

			return v
		}
		b.emit(mir.OpCopyDataProperties, 0, at(mask&3), at((mask>>2)&7), at((mask>>5)&7))
	case qjsbc.OpSetProto: // obj proto -> obj
		p := b.pop()
		o := b.pop()
		b.emit(mir.OpSetProto, 0, o, p)
		b.push(o)
	case qjsbc.OpDefineArrayEl: // arr idx v -> arr idx
		vs := b.popN(3)
		b.emit(mir.OpDefineArrayEl, 0, vs...)
		b.push(vs[0])
		b.push(vs[1])
	case qjsbc.OpAppend: // arr pos enum -> arr pos'
		vs := b.popN(3)
		p := b.emit(mir.OpAppend, 0, vs...)
		b.push(vs[0])
		b.push(p)
	case qjsbc.OpDefineMethod: // obj f -> obj
		vs := b.popN(2)
		b.emit(mir.OpDefineMethod, atomFlags(in), vs...)
		b.push(vs[0])
	case qjsbc.OpDefineMethodComputed: // obj key f -> obj
		vs := b.popN(3)
		b.emit(mir.OpDefineMethodComputed, int64(in.A), vs...)
		b.push(vs[0])
	case qjsbc.OpDefineClass, qjsbc.OpDefineClassComputed: // [key] parent ctor -> [key] ctor proto
		op := mir.OpDefineClass
		if in.Op == qjsbc.OpDefineClassComputed {
			op = mir.OpDefineClassComputed
		}

		vs := b.popN(op.Info().Args)

		c := b.emit(op, atomFlags(in), vs...)
		if op == mir.OpDefineClassComputed {
			b.push(vs[0])
		}

		b.push(c)
		b.push(b.proj(c, 1))
	case qjsbc.OpGetPrivateField: // obj key -> v
		vs := b.popN(2)
		b.push(b.emit(mir.OpGetPrivateField, 0, vs...))
	case qjsbc.OpPutPrivateField: // obj v key ->
		vs := b.popN(3)
		b.emit(mir.OpPutPrivateField, 0, vs...)
	case qjsbc.OpDefinePrivateField: // obj key v -> obj
		vs := b.popN(3)
		b.emit(mir.OpDefinePrivateField, 0, vs...)
		b.push(vs[0])
	case qjsbc.OpCheckBrand: // obj f -> obj f
		vs := b.popN(2)
		b.emit(mir.OpCheckBrand, 0, vs...)
		b.push(vs[0])
		b.push(vs[1])
	case qjsbc.OpAddBrand: // obj home ->
		b.emit(mir.OpAddBrand, 0, b.popN(2)...)
	default:
		return b.globalOp(in)
	}

	return true
}

// globalOp translates global variables and variable references.
func (b *builder) globalOp(in qjsbc.Inst) bool {
	atom := int64(in.Atom)

	switch in.Op {
	case qjsbc.OpMakeVarRef, qjsbc.OpMakeLocRef, qjsbc.OpMakeArgRef, qjsbc.OpMakeVarRefRef:
		ref := b.makeRef(in)
		b.push(ref)
		b.push(b.proj(ref, 1))
	case qjsbc.OpGetRefValue:
		key, obj := b.pop(), b.pop()
		v := b.emit(mir.OpGetRefValue, 0, obj, key)
		b.push(obj)
		b.push(key)
		b.push(v)
	case qjsbc.OpPutRefValue:
		b.emit(mir.OpPutRefValue, 0, b.popN(3)...)
	case qjsbc.OpGetVar:
		b.push(b.emit(mir.OpGetGlobal, atom))
	case qjsbc.OpGetVarUndef:
		b.push(b.emit(mir.OpGetGlobalUndef, atom))
	case qjsbc.OpPutVar:
		b.emit(mir.OpPutGlobal, atom, b.pop())
	case qjsbc.OpPutVarInit:
		b.emit(mir.OpPutGlobalInit, atom, b.pop())
	case qjsbc.OpDefineVar:
		b.emit(mir.OpDefineGlobalVar, atomFlags(in))
	case qjsbc.OpCheckDefineVar:
		b.emit(mir.OpCheckDefineGlobalVar, atomFlags(in))
	case qjsbc.OpDefineFunc:
		b.emit(mir.OpDefineGlobalFunc, atomFlags(in), b.pop())
	case qjsbc.OpDeleteVar:
		b.push(b.emit(mir.OpDeleteGlobal, atom))
	default:
		return false
	}

	return true
}

// makeRef returns the base and key used by get/put_ref_value. For a
// frame binding the helper must find the existing captured var_ref.
func (b *builder) makeRef(in qjsbc.Inst) *mir.Value {
	var kind int64

	switch in.Op {
	case qjsbc.OpMakeVarRef:
		return b.emit(mir.OpMakeGlobalRef, int64(in.Atom))
	case qjsbc.OpMakeVarRefRef:
		b.closure(in.B)

		kind = 2
	default:
		slot := b.nargs + int(in.B)
		if in.Op == qjsbc.OpMakeArgRef {
			slot, kind = int(in.B), 1
		}

		if !b.captured[b.slotOf(slot)] {
			bailf(ReasonBadBytecode, "reference to uncaptured slot %d at inst %d", slot, b.idx)
		}
	}

	return b.emit(mir.OpMakeLocalRef, atomFlags(in)|kind<<48)
}

// callOp translates calls and constructor checks.
func (b *builder) callOp(in qjsbc.Inst) bool {
	argc := int(in.A)

	switch in.Op {
	case qjsbc.OpCall: // f args -> r
		args := b.popN(argc)
		f := b.pop()
		b.push(b.emit(mir.OpCall, int64(argc), append([]*mir.Value{f}, args...)...))
	case qjsbc.OpCallMethod: // this f args -> r
		args := b.popN(argc)
		f := b.pop()
		this := b.pop()
		b.push(b.emit(mir.OpCallMethod, int64(argc), append([]*mir.Value{f, this}, args...)...))
	case qjsbc.OpCallConstructor: // f new_target args -> r
		args := b.popN(argc)
		nt := b.pop()
		f := b.pop()
		b.push(b.emit(mir.OpConstruct, int64(argc), append([]*mir.Value{f, nt}, args...)...))
	case qjsbc.OpArrayFrom:
		b.push(b.emit(mir.OpNewArray, int64(argc), b.popN(argc)...))
	case qjsbc.OpApply: // f this array -> r
		b.push(b.emit(mir.OpApply, int64(in.A), b.popN(3)...))
	case qjsbc.OpCheckCtorReturn: // v -> v bool
		v := b.pop()
		r := b.emit(mir.OpCheckCtorReturn, 0, v)
		b.push(v)
		b.push(r)
	case qjsbc.OpCheckCtor:
		b.emit(mir.OpCheckCtor, 0, b.f.Params[mir.ParamNewTarget])
	case qjsbc.OpInitCtor:
		b.push(b.emit(mir.OpInitCtor, 0))
	case qjsbc.OpForInStart:
		b.unary(mir.OpForInStart, 0)
	case qjsbc.OpForInNext: // enum -> enum value done
		e := b.pop()
		v := b.emit(mir.OpForInNext, 0, e)
		b.push(e)
		b.push(v)
		b.push(b.proj(v, 1))
	case qjsbc.OpForOfStart: // obj -> iter next catch_offset
		it := b.emit(mir.OpForOfStart, 0, b.pop())
		b.push(it)
		b.push(b.proj(it, 1))
		b.pushAny(b.marker)
	case qjsbc.OpForOfNext:
		b.forOfNext(in)
	case qjsbc.OpIteratorGetValueDone:
		v := b.emit(mir.OpIteratorGetValueDone, 0, b.pop())
		b.push(v)
		b.push(b.proj(v, 1))
	case qjsbc.OpIteratorNext, qjsbc.OpIteratorCall: // iter next offset val -> iter next offset result [flag]
		val := b.pop()
		it := b.readVar(b.nslots+b.sp-3, b.cur)

		next := b.readVar(b.nslots+b.sp-2, b.cur)
		if b.isSentinel(it) || b.isSentinel(next) {
			bailf(ReasonMarkerAsValue, "iterator slot holds a marker at inst %d", b.idx)
		}

		if in.Op == qjsbc.OpIteratorNext {
			b.push(b.emit(mir.OpIteratorNext, 0, next, it, val))
		} else {
			v := b.emit(mir.OpIteratorCall, int64(in.A), it, val)
			b.push(v)
			b.push(b.proj(v, 1))
		}
	case qjsbc.OpIteratorClose:
		b.iteratorClose()
	default:
		return false
	}

	return true
}

// forOfNext translates for_of_next: iter next catch_offset (A more slots)
// -> the same, value, done. The iterator slot becomes undefined when the
// iteration ends or next() throws (the op's third result), so an
// exception of next() does not close it.
func (b *builder) forOfNext(in qjsbc.Inst) {
	itSlot := b.sp - 3 - int(in.A)
	if itSlot < 0 {
		bailf(ReasonBadBytecode, "for_of_next offset %d at depth %d", in.A, b.sp)
	}

	it := b.readVar(b.nslots+itSlot, b.cur)
	next := b.readVar(b.nslots+itSlot+1, b.cur)

	if b.isSentinel(it) || b.isSentinel(next) {
		bailf(ReasonMarkerAsValue, "for_of_next iterator slot holds a marker at inst %d", b.idx)
	}

	v := b.emitState(b.stateAt(b.idx), itSlot, mir.OpForOfNext, 0, it, next)
	b.writeVar(b.nslots+itSlot, b.cur, b.proj(v, 2))
	b.push(v)
	b.push(b.proj(v, 1))
}

// iteratorClose translates iterator_close: iter next catch_offset ->. The
// interpreter pops the frame before closing the iterator, so the op's
// state is the one after the instruction (ResumeAfter), and an exception
// it raises is not caught by its own frame.
func (b *builder) iteratorClose() {
	ci := &b.c.insts[b.idx]

	offset := b.popAny()
	if ci.dummyClose {
		// emit_return already popped this frame with nip_catch.
		if offset.Op != mir.OpConstUndef {
			bailf(ReasonBadBytecode, "iterator_close without a dummy offset at inst %d", b.idx)
		}
	} else if offset != b.marker {
		bailf(ReasonMarkerAsValue, "iterator_close without a catch offset at inst %d", b.idx)
	}

	b.pop() // next
	it := b.pop()

	st := b.makeState(b.idx, b.pc(), mir.ResumeAfter, b.sp, b.excFrames(), b.retsAt(b.idx))
	b.emitState(st, -1, mir.OpIteratorClose, 0, it)
}

// controlOp translates the instructions that end blocks or move markers.
func (b *builder) controlOp(ci *cfgInst) bool {
	in := ci.inst
	cb := b.cb

	switch in.Op {
	case qjsbc.OpGoto:
		b.jump(b.cur, cb.succs[0])
		b.cur = nil
	case qjsbc.OpIfFalse, qjsbc.OpIfTrue:
		b.branch(cb, b.pop(), in.Op == qjsbc.OpIfTrue)
	case qjsbc.OpReturn:
		b.ret(b.pop())
	case qjsbc.OpReturnUndef:
		b.ret(b.constant(mir.OpConstUndef, 0))
	case qjsbc.OpThrow:
		b.throwTerm(0, b.pop())
	case qjsbc.OpThrowError:
		b.throwTerm(atomFlags(in))
	case qjsbc.OpTailCall, qjsbc.OpTailCallMethod:
		b.tailCall(in)
	case qjsbc.OpCatch:
		b.pushAny(b.marker)
	case qjsbc.OpNipCatch: // catch_offset ... a -> a
		v := b.pop()
		if ci.nipSlot < 0 || ci.nipSlot >= b.sp {
			bailf(ReasonBadBytecode, "nip_catch at inst %d", b.idx)
		}

		b.sp = ci.nipSlot
		b.push(v)
	default:
		return false
	}

	return true
}

func (b *builder) ret(v *mir.Value) {
	b.cur.SetTerm(mir.Term{Kind: mir.TermReturn, Args: []*mir.Value{b.resolve(v)}, Site: -1, PC: b.pc()})
	b.cur = nil
}

// tailCall translates tail_call and tail_call_method: a TermTailCall, or
// a call and a return inside a try block or for-of loop, whose frames
// must see the callee's exceptions.
func (b *builder) tailCall(in qjsbc.Inst) {
	argc := int(in.A)
	args := b.popN(argc)
	f := b.pop()
	callee := []*mir.Value{f}
	aux := int64(argc)

	if in.Op == qjsbc.OpTailCallMethod {
		this := b.pop()
		callee = append(callee, this)
		aux |= 1 << 32
	}

	callee = append(callee, args...)

	if len(b.excFrames()) > 0 {
		op := mir.OpCall
		if in.Op == qjsbc.OpTailCallMethod {
			op = mir.OpCallMethod
		}

		b.ret(b.emit(op, int64(argc), callee...))

		return
	}

	for k, a := range callee {
		callee[k] = b.resolve(a)
	}

	site := int32(-1)

	if ci := &b.c.insts[b.idx]; ci.icIndex >= 0 {
		site = int32(ci.icIndex)
		b.f.Sites = append(b.f.Sites, mir.ICSite{
			Index: ci.icIndex, Kind: ci.icKind, PC: b.pc(), CopyID: b.copyID(b.retsAt(b.idx)), InstIdx: b.idx,
		})
	}

	b.cur.SetTerm(mir.Term{
		Kind: mir.TermTailCall, Args: callee, Aux: aux, Site: site, PC: b.pc(), State: b.stateAt(b.idx),
	})

	if b.f.TailCallInst == nil {
		b.f.TailCallInst = map[*mir.Block]int{}
	}

	b.f.TailCallInst[b.cur] = b.idx
	b.cur = nil
}
