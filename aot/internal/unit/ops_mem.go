package unit

import (
	"math"

	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

// ---- argument and local slots ----

func addSlotHandlers(h *[qjsbc.OpCount]handler) {
	h[qjsbc.OpGetLoc] = func(b *builder, in *qjsbc.Inst) { b.getSlot(b.locVar(int(in.A)), false) }
	h[qjsbc.OpGetLocCheck] = func(b *builder, in *qjsbc.Inst) { b.getSlot(b.locVar(int(in.A)), true) }
	h[qjsbc.OpPutLoc] = func(b *builder, in *qjsbc.Inst) { b.writeSlot(b.locVar(int(in.A)), b.pop()) }
	h[qjsbc.OpPutLocCheck] = func(b *builder, in *qjsbc.Inst) { b.putChecked(b.locVar(int(in.A))) }
	h[qjsbc.OpSetLoc] = func(b *builder, in *qjsbc.Inst) { b.setSlot(b.locVar(int(in.A))) }
	h[qjsbc.OpGetArg] = func(b *builder, in *qjsbc.Inst) { b.getSlot(b.argVar(int(in.A)), false) }
	h[qjsbc.OpPutArg] = func(b *builder, in *qjsbc.Inst) { b.writeSlot(b.argVar(int(in.A)), b.pop()) }
	h[qjsbc.OpSetArg] = func(b *builder, in *qjsbc.Inst) { b.setSlot(b.argVar(int(in.A))) }
	h[qjsbc.OpSetLocUninitialized] = func(b *builder, in *qjsbc.Inst) {
		b.writeVar(b.locVar(int(in.A)), b.uninit)
	}
	h[qjsbc.OpIncLoc] = func(b *builder, in *qjsbc.Inst) { b.updateLoc(in, ir.OpAdd, nil) }
	h[qjsbc.OpDecLoc] = func(b *builder, in *qjsbc.Inst) { b.updateLoc(in, ir.OpSub, nil) }
	h[qjsbc.OpAddLoc] = func(b *builder, in *qjsbc.Inst) { b.updateLoc(in, ir.OpAdd, b.pop()) }

	h[qjsbc.OpGetVar] = func(b *builder, in *qjsbc.Inst) { b.pushRef(b.r.lookupGlobal(in.Atom), in.Atom) }
	h[qjsbc.OpGetVarUndef] = h[qjsbc.OpGetVar]
	h[qjsbc.OpGetVarRef] = func(b *builder, in *qjsbc.Inst) {
		if b.r.isCaptureRead(b.fn, int(in.A)) {
			b.push(b.capture(int(in.A)))

			return
		}

		b.pushRef(b.r.lookupVarRef(b.fn, int(in.A)), qjsbc.AtomNull)
	}
	h[qjsbc.OpGetVarRefCheck] = h[qjsbc.OpGetVarRef]

	assign := func(b *builder, _ *qjsbc.Inst) {
		b.skip(SkipDynamicBinding, "assigns to a global or module binding")
	}
	for _, op := range []qjsbc.Op{
		qjsbc.OpPutVar, qjsbc.OpPutVarInit, qjsbc.OpPutVarRef, qjsbc.OpSetVarRef,
		qjsbc.OpPutVarRefCheck, qjsbc.OpPutVarRefCheckInit,
	} {
		h[op] = assign
	}
}

// getSlot pushes the reaching value of a slot. With check set, reading a
// binding that is definitely in its temporal dead zone bails.
func (b *builder) getSlot(v int, check bool) {
	val := b.readVar(v, b.cur)
	if b.kind(val) == vkUninit {
		if !check {
			b.unsupported("unchecked read of an uninitialized binding")

			return
		}

		b.bail(ir.BailTDZ)

		return
	}

	b.push(val)
}

// writeSlot is the single path for put_loc, set_loc, put_arg and set_arg:
// it only replaces the slot's reaching definition.
func (b *builder) writeSlot(v int, val *ir.Value) {
	if b.kind(val) == vkSym {
		b.unsupported("a builtin, null or a string is stored in a variable")

		return
	}

	b.writeVar(v, val)
}

func (b *builder) setSlot(v int) {
	if b.need(1) {
		b.writeSlot(v, b.stack[len(b.stack)-1])
	}
}

// putChecked implements put_loc_check: assigning a lexical binding that is
// still in its temporal dead zone throws.
func (b *builder) putChecked(v int) {
	val := b.pop()

	if b.kind(b.readVar(v, b.cur)) == vkUninit {
		b.bail(ir.BailTDZ)

		return
	}

	b.writeSlot(v, val)
}

// updateLoc implements inc_loc, dec_loc (operand nil) and add_loc.
func (b *builder) updateLoc(in *qjsbc.Inst, op ir.Op, operand *ir.Value) {
	v := b.locVar(int(in.A))

	old := b.readVar(v, b.cur)
	if b.kind(old) == vkUninit {
		b.unsupported("unchecked update of an uninitialized binding")

		return
	}

	x := b.toNum(old)

	if operand == nil {
		b.writeVar(v, b.addConst(x, op))

		return
	}

	b.writeVar(v, b.emit(op, ir.Number, x, b.toNum(operand)))
}

// pushRef pushes the value of a resolved global or module binding.
func (b *builder) pushRef(rf ref, atom qjsbc.AtomID) {
	switch rf.kind {
	case refFunc:
		b.push(b.sym(symbol{kind: symFunc, aux: int64(rf.cand.id), closure: rf.closure, closureVar: rf.closureVar}))
	case refConst:
		if rf.name != "" && !builtinConst(rf.name) {
			b.facts.consts[rf.name] = rf.num
		}

		b.push(b.constNum(rf.num))
	case refUndefined:
		b.push(b.undef)
	case refMath:
		b.facts.globals[rf.name] = true
		b.push(b.sym(symbol{kind: symMath}))
	case refNumber:
		b.facts.globals[rf.name] = true
		b.push(b.sym(symbol{kind: symNumber}))
	case refTACtor:
		b.facts.globals[rf.name] = true
		b.push(b.sym(symbol{kind: symTACtor, aux: int64(rf.elem)}))
	case refCapture:
		b.skip(SkipClosureCapture, "reads a variable of the enclosing scope")
	default:
		name := "a module binding"
		if atom != qjsbc.AtomNull {
			name = "global " + b.r.f.AtomString(atom)
		}

		b.skip(SkipDynamicBinding, "%s is not statically known", name)
	}
}

// builtinConst reports the immutable global constants, which need no guard.
func builtinConst(name string) bool { return name == "NaN" || name == "Infinity" }

// ---- properties, typed arrays ----

func addObjectHandlers(h *[qjsbc.OpCount]handler) {
	h[qjsbc.OpGetField] = func(b *builder, in *qjsbc.Inst) { b.push(b.field(b.pop(), in.Atom)) }
	h[qjsbc.OpGetField2] = func(b *builder, in *qjsbc.Inst) {
		if b.need(1) {
			b.push(b.field(b.stack[len(b.stack)-1], in.Atom))
		}
	}
	h[qjsbc.OpGetLength] = func(b *builder, _ *qjsbc.Inst) {
		b.push(b.emit(ir.OpArrayLen, ir.Number, b.array(b.pop())))
	}
	h[qjsbc.OpGetArrayEl] = func(b *builder, _ *qjsbc.Inst) {
		idx := b.pop()
		arr := b.array(b.pop())
		b.push(b.emit(ir.OpArrayLoad, ir.Number, arr, b.index(idx)))
	}
	h[qjsbc.OpPutArrayEl] = opPutArrayEl
	h[qjsbc.OpToPropkey2] = func(b *builder, _ *qjsbc.Inst) {
		// obj key -> obj ToPropertyKey(key): the identity for a typed
		// array indexed by a number.
		if b.need(2) {
			b.array(b.stack[len(b.stack)-2])
			b.index(b.stack[len(b.stack)-1])
		}
	}
	h[qjsbc.OpToPropkey] = func(b *builder, _ *qjsbc.Inst) {
		if b.need(1) {
			b.index(b.stack[len(b.stack)-1])
		}
	}
}

func opPutArrayEl(b *builder, _ *qjsbc.Inst) {
	val := b.pop()
	idx := b.pop()
	arr := b.array(b.pop())
	i := b.index(idx)
	b.emit(ir.OpArrayStore, ir.NoValue, arr, i, b.toNum(val))
}

// mathConsts and numberConsts are the constant properties that fold.
var mathConsts = map[string]float64{
	"PI":      math.Pi,
	"E":       math.E,
	"LN2":     math.Ln2,
	"LN10":    math.Ln10,
	"LOG2E":   math.Log2E,
	"LOG10E":  math.Log10E,
	"SQRT2":   math.Sqrt2,
	"SQRT1_2": 0.7071067811865476,
}

var numberConsts = map[string]float64{
	"MAX_SAFE_INTEGER":  9007199254740991,
	"MIN_SAFE_INTEGER":  -9007199254740991,
	"EPSILON":           0x1p-52,
	"MAX_VALUE":         math.MaxFloat64,
	"MIN_VALUE":         math.SmallestNonzeroFloat64,
	"POSITIVE_INFINITY": math.Inf(1),
	"NEGATIVE_INFINITY": math.Inf(-1),
	"NaN":               math.NaN(),
}

// mathFnByName maps Math method names to their MathFn (or mathPow).
var mathFnByName = newMathFnByName()

func newMathFnByName() map[string]int64 {
	m := map[string]int64{"pow": mathPow}

	for fn := ir.MathInvalid + 1; int(fn) < ir.NumMathFns; fn++ {
		if fn != ir.MathIsNaN && fn != ir.MathIsFinite {
			m[ir.MathFns[fn].Name] = int64(fn)
		}
	}

	return m
}

// field resolves obj.name for the objects the compiler understands.
func (b *builder) field(obj *ir.Value, atom qjsbc.AtomID) *ir.Value {
	name, ok := b.r.f.AtomName(atom)
	if !ok {
		return b.unsupported("property name that is not a well-formed string")
	}

	switch b.kind(obj) {
	case vkSym:
		return b.symField(b.symOf[obj], name)
	case vkArray, vkUnknown:
		if name == "length" {
			return b.emit(ir.OpArrayLen, ir.Number, b.array(obj))
		}

		return b.unsupported("property %s of a value", name)
	default:
		return b.unsupported("property %s of a primitive", name)
	}
}

func (b *builder) symField(s symbol, name string) *ir.Value {
	switch s.kind {
	case symMath:
		if c, ok := mathConsts[name]; ok {
			b.facts.mathProps[name] = true

			return b.constNum(c)
		}

		if fn, ok := mathFnByName[name]; ok {
			b.facts.mathProps[name] = true

			return b.sym(symbol{kind: symMathFn, aux: fn})
		}
	case symNumber:
		if c, ok := numberConsts[name]; ok {
			b.facts.numberProps[name] = true

			return b.constNum(c)
		}

		if name == "isNaN" || name == "isFinite" {
			b.facts.numberProps[name] = true

			fn := ir.MathIsNaN
			if name == "isFinite" {
				fn = ir.MathIsFinite
			}

			return b.sym(symbol{kind: symNumberFn, aux: int64(fn)})
		}
	}

	return b.unsupported("builtin property %s", name)
}

// opCallConstructor implements `new C(args)`: ctor new.target args -> obj.
func opCallConstructor(b *builder, in *qjsbc.Inst) {
	args := b.popN(int(in.A))
	newTarget := b.pop()
	ctor := b.pop()

	s, ok := b.symOf[ctor]
	if b.err != nil || !ok || s.kind != symTACtor || newTarget != ctor {
		b.unsupported("constructor call other than a TypedArray")

		return
	}

	var length *ir.Value

	switch len(args) {
	case 0:
		length = b.constNum(0)
	case 1:
		switch b.kind(args[0]) {
		case vkNumber:
			length = args[0]
		case vkUnknown:
			length = b.constrain(args[0], pkNumber)
		default:
			b.unsupported("TypedArray constructor with a non-number argument")

			return
		}
	default:
		b.unsupported("TypedArray constructor with %d arguments", len(args))

		return
	}

	b.facts.allocates = true
	b.push(b.emit(ir.OpNewArray, ir.ArrayOf(ir.Elem(s.aux)), length))
}
