package unit

import (
	"math"

	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

// handler translates one bytecode instruction.
type handler func(b *builder, in *qjsbc.Inst)

// handlers is indexed by opcode; a nil entry is an unsupported opcode.
var handlers = newHandlers()

func newHandlers() *[qjsbc.OpCount]handler {
	var h [qjsbc.OpCount]handler

	addStackHandlers(&h)
	addSlotHandlers(&h)
	addArithHandlers(&h)
	addCompareHandlers(&h)
	addObjectHandlers(&h)
	addControlHandlers(&h)

	return &h
}

// ---- constants and stack shuffles ----

func addStackHandlers(h *[qjsbc.OpCount]handler) {
	h[qjsbc.OpNop] = func(*builder, *qjsbc.Inst) {}
	h[qjsbc.OpPushI32] = func(b *builder, in *qjsbc.Inst) { b.push(b.constNum(float64(in.A))) }
	h[qjsbc.OpPushConst] = opPushConst
	h[qjsbc.OpPushTrue] = func(b *builder, _ *qjsbc.Inst) { b.push(b.constBool(true)) }
	h[qjsbc.OpPushFalse] = func(b *builder, _ *qjsbc.Inst) { b.push(b.constBool(false)) }
	h[qjsbc.OpUndefined] = func(b *builder, _ *qjsbc.Inst) { b.push(b.undef) }
	h[qjsbc.OpNull] = func(b *builder, _ *qjsbc.Inst) { b.push(b.sym(symbol{kind: symNull})) }
	h[qjsbc.OpPushAtomValue] = opPushAtomValue
	h[qjsbc.OpDrop] = func(b *builder, _ *qjsbc.Inst) { b.pop() }

	// Each shuffle lists, for every result slot from the bottom, the index
	// of the input slot it takes (inputs numbered from the bottom of the
	// window). They only permute pointers: no IR is produced.
	shuffles := map[qjsbc.Op]struct {
		in  int
		out []int
	}{
		qjsbc.OpNip:     {2, []int{1}},                // a b -> b
		qjsbc.OpNip1:    {3, []int{1, 2}},             // a b c -> b c
		qjsbc.OpDup:     {1, []int{0, 0}},             // a -> a a
		qjsbc.OpDup1:    {2, []int{0, 0, 1}},          // a b -> a (a) b
		qjsbc.OpDup2:    {2, []int{0, 1, 0, 1}},       // a b -> a b a b
		qjsbc.OpDup3:    {3, []int{0, 1, 2, 0, 1, 2}}, // a b c -> a b c a b c
		qjsbc.OpInsert2: {2, []int{1, 0, 1}},          // obj a -> a obj a
		qjsbc.OpInsert3: {3, []int{2, 0, 1, 2}},       // obj prop a -> a obj prop a
		qjsbc.OpInsert4: {4, []int{3, 0, 1, 2, 3}},    // this obj prop a -> a this obj prop a
		qjsbc.OpPerm3:   {3, []int{1, 0, 2}},          // obj a b -> a obj b
		qjsbc.OpPerm4:   {4, []int{2, 0, 1, 3}},       // obj prop a b -> a obj prop b
		qjsbc.OpPerm5:   {5, []int{3, 0, 1, 2, 4}},    // this obj prop a b -> a this obj prop b
		qjsbc.OpSwap:    {2, []int{1, 0}},             // a b -> b a
		qjsbc.OpSwap2:   {4, []int{2, 3, 0, 1}},       // a b c d -> c d a b
		qjsbc.OpRot3l:   {3, []int{1, 2, 0}},          // x a b -> a b x
		qjsbc.OpRot3r:   {3, []int{2, 0, 1}},          // a b x -> x a b
		qjsbc.OpRot4l:   {4, []int{1, 2, 3, 0}},       // x a b c -> a b c x
		qjsbc.OpRot5l:   {5, []int{1, 2, 3, 4, 0}},    // x a b c d -> a b c d x
	}

	for op, s := range shuffles {
		h[op] = func(b *builder, _ *qjsbc.Inst) {
			in := b.popN(s.in)
			for _, i := range s.out {
				b.push(in[i])
			}
		}
	}
}

func opPushConst(b *builder, in *qjsbc.Inst) {
	v := constVal(b.fn, int(in.A))
	if !v.isNum {
		b.unsupported("non-numeric constant")

		return
	}

	b.push(b.constNum(v.num))
}

func opPushAtomValue(b *builder, in *qjsbc.Inst) {
	s, ok := b.r.f.AtomName(in.Atom)
	if !ok {
		b.unsupported("string literal that is not well-formed")

		return
	}

	b.push(b.sym(symbol{kind: symStr, str: s}))
}

// ---- conversions ----

// toNum converts a primitive to a number the way ToNumber does.
func (b *builder) toNum(v *ir.Value) *ir.Value {
	switch b.kind(v) {
	case vkNumber:
		return v
	case vkBool:
		return b.emit(ir.OpBoolToNum, ir.Number, v)
	case vkUndef:
		return b.constNum(math.NaN())
	case vkUnknown:
		return b.constrain(v, pkNumber)
	case vkArray:
		return b.skip(SkipTypeConflict, "a typed array is used as a number")
	case vkSym:
		if b.symOf[v].kind == symNull {
			return b.constNum(0)
		}

		return b.unsupported("a builtin or string is used as a number")
	default:
		return b.badValue(v)
	}
}

// toBool converts a value to a boolean the way ToBoolean does.
func (b *builder) toBool(v *ir.Value) *ir.Value {
	switch b.kind(v) {
	case vkBool:
		return v
	case vkNumber:
		return b.emit(ir.OpToBool, ir.Bool, v)
	case vkUndef:
		return b.constBool(false)
	case vkArray:
		return b.constBool(true)
	case vkUnknown:
		return b.constrain(v, pkNumber)
	case vkSym:
		if b.symOf[v].kind == symNull {
			return b.constBool(false)
		}

		return b.unsupported("a builtin or string is used as a condition")
	default:
		return b.badValue(v)
	}
}

// badValue reports a use of a value that has no JavaScript meaning here:
// the TDZ marker or an ignored parameter.
func (b *builder) badValue(v *ir.Value) *ir.Value {
	if b.kind(v) == vkIgnored {
		return b.internal("an ignored parameter is used")
	}

	return b.unsupported("an uninitialized binding is used as a value")
}

// array returns v when it is a typed array, constraining unknown parameters.
func (b *builder) array(v *ir.Value) *ir.Value {
	switch b.kind(v) {
	case vkArray:
		return v
	case vkUnknown:
		return b.constrain(v, pkArray)
	case vkNumber, vkBool, vkUndef:
		return b.skip(SkipTypeConflict, "a primitive is used as a typed array")
	case vkSym:
		return b.unsupported("property access on a builtin")
	default:
		return b.badValue(v)
	}
}

// index returns v when it is usable as a typed-array index. Only numbers
// are: any other key is a named property.
func (b *builder) index(v *ir.Value) *ir.Value {
	switch b.kind(v) {
	case vkNumber:
		return v
	case vkUnknown:
		return b.constrain(v, pkNumber)
	case vkBool, vkUndef, vkSym:
		return b.unsupported("a typed array is indexed with a non-number")
	case vkArray:
		return b.skip(SkipTypeConflict, "a typed array is used as an index")
	default:
		return b.badValue(v)
	}
}

// ---- arithmetic ----

func addArithHandlers(h *[qjsbc.OpCount]handler) {
	binary := map[qjsbc.Op]ir.Op{
		qjsbc.OpAdd: ir.OpAdd, qjsbc.OpSub: ir.OpSub, qjsbc.OpMul: ir.OpMul, qjsbc.OpDiv: ir.OpDiv,
		qjsbc.OpMod: ir.OpMod, qjsbc.OpPow: ir.OpPow,
		qjsbc.OpAnd: ir.OpAnd, qjsbc.OpOr: ir.OpOr, qjsbc.OpXor: ir.OpXor,
		qjsbc.OpShl: ir.OpShl, qjsbc.OpSar: ir.OpSar, qjsbc.OpShr: ir.OpShr,
	}
	for op, irOp := range binary {
		h[op] = func(b *builder, _ *qjsbc.Inst) { b.binary(irOp, ir.Number) }
	}

	h[qjsbc.OpNeg] = func(b *builder, _ *qjsbc.Inst) { b.push(b.emit(ir.OpNeg, ir.Number, b.toNum(b.pop()))) }
	h[qjsbc.OpNot] = func(b *builder, _ *qjsbc.Inst) { b.push(b.emit(ir.OpBitNot, ir.Number, b.toNum(b.pop()))) }
	h[qjsbc.OpPlus] = func(b *builder, _ *qjsbc.Inst) { b.push(b.toNum(b.pop())) }
	h[qjsbc.OpInc] = func(b *builder, _ *qjsbc.Inst) { b.push(b.addConst(b.toNum(b.pop()), ir.OpAdd)) }
	h[qjsbc.OpDec] = func(b *builder, _ *qjsbc.Inst) { b.push(b.addConst(b.toNum(b.pop()), ir.OpSub)) }
	h[qjsbc.OpPostInc] = func(b *builder, _ *qjsbc.Inst) { b.postfix(ir.OpAdd) }
	h[qjsbc.OpPostDec] = func(b *builder, _ *qjsbc.Inst) { b.postfix(ir.OpSub) }
	h[qjsbc.OpLnot] = func(b *builder, _ *qjsbc.Inst) { b.push(b.not(b.toBool(b.pop()))) }
}

// binary pops two operands, converts them to numbers and pushes op.
func (b *builder) binary(op ir.Op, t ir.Type) {
	y := b.pop()
	x := b.pop()

	// Convert in evaluation order so parameter constraints are stable.
	xn := b.toNum(x)
	yn := b.toNum(y)

	b.push(b.emit(op, t, xn, yn))
}

// addConst emits x+1 or x-1.
func (b *builder) addConst(x *ir.Value, op ir.Op) *ir.Value {
	return b.emit(op, ir.Number, x, b.constNum(1))
}

// postfix implements post_inc/post_dec: a -> ToNumber(a) a±1.
func (b *builder) postfix(op ir.Op) {
	x := b.toNum(b.pop())
	b.push(x)
	b.push(b.addConst(x, op))
}

// not negates a boolean, folding constants.
func (b *builder) not(v *ir.Value) *ir.Value {
	if v.Op == ir.OpConstBool {
		return b.constBool(v.Aux == 0)
	}

	return b.emit(ir.OpNot, ir.Bool, v)
}

// ---- comparisons ----

func addCompareHandlers(h *[qjsbc.OpCount]handler) {
	relational := map[qjsbc.Op]ir.Op{
		qjsbc.OpLt: ir.OpLt, qjsbc.OpLte: ir.OpLe, qjsbc.OpGt: ir.OpGt, qjsbc.OpGte: ir.OpGe,
	}
	for op, irOp := range relational {
		h[op] = func(b *builder, _ *qjsbc.Inst) { b.binary(irOp, ir.Bool) }
	}

	h[qjsbc.OpStrictEq] = func(b *builder, _ *qjsbc.Inst) { b.equality(true, false) }
	h[qjsbc.OpStrictNeq] = func(b *builder, _ *qjsbc.Inst) { b.equality(true, true) }
	h[qjsbc.OpEq] = func(b *builder, _ *qjsbc.Inst) { b.equality(false, false) }
	h[qjsbc.OpNeq] = func(b *builder, _ *qjsbc.Inst) { b.equality(false, true) }

	h[qjsbc.OpIsUndefined] = func(b *builder, _ *qjsbc.Inst) { b.push(b.constBool(b.isNullish(b.pop(), true, false))) }
	h[qjsbc.OpIsNull] = func(b *builder, _ *qjsbc.Inst) { b.push(b.constBool(b.isNullish(b.pop(), false, true))) }
	h[qjsbc.OpIsUndefinedOrNull] = func(b *builder, _ *qjsbc.Inst) {
		b.push(b.constBool(b.isNullish(b.pop(), true, true)))
	}
	h[qjsbc.OpTypeofIsUndefined] = func(b *builder, _ *qjsbc.Inst) {
		b.push(b.constBool(b.typeOf(b.pop()) == typeUndefined))
	}
	h[qjsbc.OpTypeofIsFunction] = func(b *builder, _ *qjsbc.Inst) {
		b.push(b.constBool(b.typeOf(b.pop()) == "function"))
	}
	h[qjsbc.OpTypeof] = func(b *builder, _ *qjsbc.Inst) {
		b.push(b.sym(symbol{kind: symStr, str: b.typeOf(b.pop())}))
	}
}

// eqClass is the type class of an equality operand.
type eqClass uint8

const (
	eqNumber eqClass = iota + 1
	eqBool
	eqUndef
	eqNull
	eqString
	eqObject // a typed array
	eqOther  // not comparable at compile time
)

func (b *builder) eqClass(v *ir.Value) eqClass {
	switch b.kind(v) {
	case vkNumber:
		return eqNumber
	case vkBool:
		return eqBool
	case vkUndef:
		return eqUndef
	case vkArray:
		return eqObject
	case vkSym:
		switch b.symOf[v].kind {
		case symNull:
			return eqNull
		case symStr:
			return eqString
		default:
			return eqOther
		}
	default:
		return eqOther
	}
}

// observe records that a fold consumed the number v in a position where
// JavaScript would have distinguished undefined from a number. If v turns
// out to be an out-of-bounds-capable array load, that load must bail.
func (b *builder) observe(v *ir.Value) {
	if b.kind(v) == vkNumber {
		b.observed = append(b.observed, v)
	}
}

// equality implements ===, !==, == and !=. Operands of the same type are
// compared; operands of different primitive types fold to a constant where
// ECMAScript fixes the answer.
func (b *builder) equality(strict, negate bool) {
	y := b.pop()
	x := b.pop()

	if b.kind(x) == vkUnknown {
		x = b.constrain(x, pkNumber)
	}

	if b.kind(y) == vkUnknown {
		y = b.constrain(y, pkNumber)
	}

	if b.err != nil {
		b.push(b.poison)

		return
	}

	cx, cy := b.eqClass(x), b.eqClass(y)

	switch {
	case cx == eqOther || cy == eqOther:
		b.unsupported("equality on a builtin or an uninitialized binding")
	case cx == cy:
		b.push(b.sameTypeEq(cx, x, y, negate))
	case !strict && isBoolNum(cx, cy):
		// ToNumber(bool) == number.
		b.push(b.numEq(b.toNum(x), b.toNum(y), negate))
	case strict || looseNeverEqual(cx, cy):
		// Different types are never equal. A number compared with
		// undefined or null would be equal if it were really undefined.
		if cx == eqUndef || cy == eqUndef || !strict {
			b.observe(x)
			b.observe(y)
		}

		equal := !strict && nullish(cx) && nullish(cy)
		b.push(b.constBool(equal != negate))
	default:
		b.unsupported("loose equality that needs a runtime conversion")
	}
}

func nullish(c eqClass) bool { return c == eqUndef || c == eqNull }

func isBoolNum(x, y eqClass) bool {
	return (x == eqBool && y == eqNumber) || (x == eqNumber && y == eqBool)
}

// looseNeverEqual reports whether == between the two different classes has
// a fixed answer: undefined == null is true, and undefined/null never
// equal anything else.
func looseNeverEqual(x, y eqClass) bool {
	return nullish(x) || nullish(y)
}

func (b *builder) numEq(x, y *ir.Value, negate bool) *ir.Value {
	if negate {
		return b.emit(ir.OpNe, ir.Bool, x, y)
	}

	return b.emit(ir.OpEq, ir.Bool, x, y)
}

func (b *builder) sameTypeEq(c eqClass, x, y *ir.Value, negate bool) *ir.Value {
	switch c {
	case eqNumber:
		return b.numEq(x, y, negate)
	case eqBool:
		if negate {
			return b.emit(ir.OpBoolNe, ir.Bool, x, y)
		}

		return b.emit(ir.OpBoolEq, ir.Bool, x, y)
	case eqUndef, eqNull:
		return b.constBool(!negate)
	case eqString:
		return b.constBool((b.symOf[x].str == b.symOf[y].str) != negate)
	default:
		return b.unsupported("identity comparison of typed arrays")
	}
}

// isNullish folds x === undefined / x === null / x == null style tests.
func (b *builder) isNullish(v *ir.Value, undef, null bool) bool {
	if b.kind(v) == vkUnknown {
		v = b.constrain(v, pkNumber)
	}

	switch b.eqClass(v) {
	case eqUndef:
		return undef
	case eqNull:
		return null
	case eqNumber:
		if undef {
			b.observe(v)
		}

		return false
	case eqBool, eqString, eqObject:
		return false
	default:
		b.unsupported("nullish test on a builtin or an uninitialized binding")

		return false
	}
}

// typeof results that are compared by the handlers.
const (
	typeUndefined = "undefined"
	typeObject    = "object"
)

// typeOf folds typeof v.
func (b *builder) typeOf(v *ir.Value) string {
	switch b.kind(v) {
	case vkNumber:
		b.observe(v)

		return "number"
	case vkBool:
		return "boolean"
	case vkUndef:
		return typeUndefined
	case vkArray:
		return typeObject
	case vkUnknown:
		b.constrain(v, pkNumber)

		return "number"
	case vkSym:
		return b.typeOfSym(b.symOf[v])
	default:
		b.badValue(v)

		return ""
	}
}

func (b *builder) typeOfSym(s symbol) string {
	switch s.kind {
	case symNull, symMath:
		return typeObject
	case symStr:
		return "string"
	default:
		return "function"
	}
}

// ---- control flow ----

func addControlHandlers(h *[qjsbc.OpCount]handler) {
	h[qjsbc.OpGoto] = func(b *builder, in *qjsbc.Inst) { b.jump(b.target(in)) }
	h[qjsbc.OpIfFalse] = func(b *builder, in *qjsbc.Inst) { b.condBranch(in, false) }
	h[qjsbc.OpIfTrue] = func(b *builder, in *qjsbc.Inst) { b.condBranch(in, true) }
	h[qjsbc.OpReturn] = func(b *builder, _ *qjsbc.Inst) { b.ret(b.pop()) }
	h[qjsbc.OpReturnUndef] = func(b *builder, _ *qjsbc.Inst) { b.ret(b.undef) }
	h[qjsbc.OpCall] = func(b *builder, in *qjsbc.Inst) { b.call(in, false, false) }
	h[qjsbc.OpTailCall] = func(b *builder, in *qjsbc.Inst) { b.call(in, false, true) }
	h[qjsbc.OpCallMethod] = func(b *builder, in *qjsbc.Inst) { b.call(in, true, false) }
	h[qjsbc.OpTailCallMethod] = func(b *builder, in *qjsbc.Inst) { b.call(in, true, true) }
	h[qjsbc.OpCallConstructor] = opCallConstructor
}

func (b *builder) target(in *qjsbc.Inst) *bblock {
	return b.blocks[b.blockAt[in.Target]]
}

// condBranch implements if_false / if_true: the branch is taken when the
// popped condition equals jumpIf.
func (b *builder) condBranch(in *qjsbc.Inst, jumpIf bool) {
	cond := b.toBool(b.pop())
	if b.err != nil {
		return
	}

	// The instruction after a branch always starts a block.
	next := b.cur.end
	if next >= len(b.fn.Insts) {
		b.unsupported("control falls off the end of the function")

		return
	}

	taken, fall := b.target(in), b.blocks[b.blockAt[next]]
	if jumpIf {
		b.branch(cond, taken, fall)
	} else {
		b.branch(cond, fall, taken)
	}
}

// ret ends the block with a return of v.
func (b *builder) ret(v *ir.Value) {
	if b.err != nil {
		return
	}

	t := ir.Term{Kind: ir.TermReturn, PC: b.pc}

	switch b.kind(v) {
	case vkNumber, vkBool:
		t.Value = v
		b.rets = append(b.rets, retSite{kind: v.Type.Kind, pc: b.pc})
	case vkUndef:
		b.rets = append(b.rets, retSite{kind: ir.KindUndef, pc: b.pc})
	case vkUnknown:
		b.constrain(v, pkNumber)

		return
	case vkArray:
		b.unsupported("a typed array is returned")

		return
	case vkSym:
		b.unsupported("a builtin, null or a string is returned")

		return
	default:
		b.badValue(v)

		return
	}

	b.cur.ir.Term = t
	b.terminated = true
}
