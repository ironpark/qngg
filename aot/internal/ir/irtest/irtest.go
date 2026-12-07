// Package irtest builds ir.Funcs concisely for tests of the ir package and
// of its consumers (the SSA builder, the code generator, the reference
// interpreter).
//
// A Builder appends values to blocks in call order and numbers them
// sequentially, so Format output is readable even before Finalize. The edge
// helpers (Jump, Branch) set the terminator, Block.Succs and the targets'
// Preds, in the order they are called; create the edges into a block before
// its phis, or set the phi's Args afterwards, so that phi operands line up
// with Preds. Call Finalize once the function is complete.
//
//	b := irtest.New(0, "inc", []ir.Type{ir.Number}, ir.Number)
//	entry := b.Block()
//	x := b.Param(entry, 0)
//	irtest.Return(entry, b.Op(entry, ir.OpAdd, x, b.Num(entry, 1)))
//	err := b.Finalize()
package irtest

import (
	"fmt"

	"github.com/ironpark/qngg/aot/internal/ir"
)

// Builder builds one ir.Func.
type Builder struct {
	F    *ir.Func
	next int // next value ID
}

// New starts a function with the given module index, name and signature.
func New(index int, name string, params []ir.Type, result ir.Type) *Builder {
	return &Builder{F: &ir.Func{Name: name, Index: index, Params: params, Result: result}}
}

// NewModule returns a module of funcs. Each Func's Index must already equal
// its position (New takes the index for this reason).
func NewModule(funcs ...*ir.Func) *ir.Module {
	return &ir.Module{Funcs: funcs}
}

// Finalize runs ir.Finalize on the function.
func (b *Builder) Finalize() error {
	if err := ir.Finalize(b.F); err != nil {
		return fmt.Errorf("irtest: %w", err)
	}

	return nil
}

// Block appends a new, empty block. The first block is the entry.
func (b *Builder) Block() *ir.Block {
	blk := &ir.Block{ID: len(b.F.Blocks)}
	b.F.Blocks = append(b.F.Blocks, blk)

	return blk
}

// Add appends a value with an explicit op and type to blk: to Phis for
// OpPhi, to Insts otherwise.
func (b *Builder) Add(blk *ir.Block, op ir.Op, t ir.Type, args ...*ir.Value) *ir.Value {
	v := &ir.Value{ID: b.next, Op: op, Type: t, Args: args, Block: blk, PC: -1}
	b.next++
	b.F.NumValues = b.next

	if op == ir.OpPhi {
		blk.Phis = append(blk.Phis, v)
	} else {
		blk.Insts = append(blk.Insts, v)
	}

	return v
}

// ResultType returns the result type of the ops whose result type does not
// depend on Aux, the operands or the function: arithmetic, bitwise,
// comparison and boolean ops, conversions, constants, OpUndef, OpUninit,
// OpArrayLen, OpArrayLoad and OpArrayStore.
func ResultType(op ir.Op) (ir.Type, bool) {
	switch op {
	case ir.OpAdd, ir.OpSub, ir.OpMul, ir.OpDiv, ir.OpMod, ir.OpPow, ir.OpNeg,
		ir.OpAnd, ir.OpOr, ir.OpXor, ir.OpShl, ir.OpSar, ir.OpShr, ir.OpBitNot,
		ir.OpBoolToNum, ir.OpConstNum, ir.OpArrayLen, ir.OpArrayLoad:
		return ir.Number, true
	case ir.OpLt, ir.OpLe, ir.OpGt, ir.OpGe, ir.OpEq, ir.OpNe,
		ir.OpBoolEq, ir.OpBoolNe, ir.OpNot, ir.OpToBool, ir.OpConstBool:
		return ir.Bool, true
	case ir.OpUndef:
		return ir.Undef, true
	case ir.OpUninit:
		return ir.Uninit, true
	case ir.OpArrayStore:
		return ir.NoValue, true
	default:
		return ir.Type{}, false
	}
}

// Op appends an op whose result type ResultType knows (for other ops the
// value gets the invalid type ir.NoValue).
func (b *Builder) Op(blk *ir.Block, op ir.Op, args ...*ir.Value) *ir.Value {
	t, _ := ResultType(op)

	return b.Add(blk, op, t, args...)
}

// Param appends OpParam i, typed from the signature.
func (b *Builder) Param(blk *ir.Block, i int) *ir.Value {
	var t ir.Type
	if i >= 0 && i < len(b.F.Params) {
		t = b.F.Params[i]
	}

	v := b.Add(blk, ir.OpParam, t)
	v.Aux = int64(i)

	return v
}

// Num appends a number constant.
func (b *Builder) Num(blk *ir.Block, x float64) *ir.Value {
	v := b.Add(blk, ir.OpConstNum, ir.Number)
	v.Num = x

	return v
}

// Bool appends a boolean constant.
func (b *Builder) Bool(blk *ir.Block, x bool) *ir.Value {
	v := b.Add(blk, ir.OpConstBool, ir.Bool)
	if x {
		v.Aux = 1
	}

	return v
}

// Undef appends OpUndef.
func (b *Builder) Undef(blk *ir.Block) *ir.Value { return b.Add(blk, ir.OpUndef, ir.Undef) }

// Uninit appends OpUninit.
func (b *Builder) Uninit(blk *ir.Block) *ir.Value { return b.Add(blk, ir.OpUninit, ir.Uninit) }

// Phi appends a phi of type t. args may be given later by setting Args.
func (b *Builder) Phi(blk *ir.Block, t ir.Type, args ...*ir.Value) *ir.Value {
	return b.Add(blk, ir.OpPhi, t, args...)
}

// Math appends OpMath fn, typed from ir.MathFns.
func (b *Builder) Math(blk *ir.Block, fn ir.MathFn, args ...*ir.Value) *ir.Value {
	t := ir.Number
	if int(fn) < ir.NumMathFns && ir.MathFns[fn].ReturnsBool {
		t = ir.Bool
	}

	v := b.Add(blk, ir.OpMath, t, args...)
	v.Aux = int64(fn)

	return v
}

// NewArray appends new <e>Array(n).
func (b *Builder) NewArray(blk *ir.Block, e ir.Elem, n *ir.Value) *ir.Value {
	return b.Add(blk, ir.OpNewArray, ir.ArrayOf(e), n)
}

// Len appends a.length.
func (b *Builder) Len(blk *ir.Block, a *ir.Value) *ir.Value {
	return b.Add(blk, ir.OpArrayLen, ir.Number, a)
}

// Load appends a[i] with the given OOB mode.
func (b *Builder) Load(blk *ir.Block, a, i *ir.Value, oob ir.OOBMode) *ir.Value {
	v := b.Add(blk, ir.OpArrayLoad, ir.Number, a, i)
	v.OOB = oob

	return v
}

// Store appends a[i] = x.
func (b *Builder) Store(blk *ir.Block, a, i, x *ir.Value) *ir.Value {
	return b.Add(blk, ir.OpArrayStore, ir.NoValue, a, i, x)
}

// Call appends a direct call of callee (Aux = callee.Index, typed with
// callee.Result). Pass nil for the callee's ignored parameters.
func (b *Builder) Call(blk *ir.Block, callee *ir.Func, args ...*ir.Value) *ir.Value {
	v := b.Add(blk, ir.OpCall, callee.Result, args...)
	v.Aux = int64(callee.Index)

	return v
}

// Jump ends from with a jump to to.
func Jump(from, to *ir.Block) {
	from.Term = ir.Term{Kind: ir.TermJump, PC: -1}
	from.Succs = []*ir.Block{to}
	to.Preds = append(to.Preds, from)
}

// Branch ends from with a branch on cond: true → t, false → f.
func Branch(from *ir.Block, cond *ir.Value, t, f *ir.Block) {
	from.Term = ir.Term{Kind: ir.TermBranch, Cond: cond, PC: -1}
	from.Succs = []*ir.Block{t, f}
	t.Preds = append(t.Preds, from)
	f.Preds = append(f.Preds, from)
}

// Return ends blk with a return of v (nil for an Undef result).
func Return(blk *ir.Block, v *ir.Value) {
	blk.Term = ir.Term{Kind: ir.TermReturn, Value: v, PC: -1}
}

// TailCall ends blk with a tail call of callee.
func TailCall(blk *ir.Block, callee *ir.Func, args ...*ir.Value) {
	blk.Term = ir.Term{Kind: ir.TermTailCall, Callee: callee.Index, Args: args, PC: -1}
}

// Bail ends blk with a bail.
func Bail(blk *ir.Block, code ir.BailCode) {
	blk.Term = ir.Term{Kind: ir.TermBail, Bail: code, PC: -1}
}
