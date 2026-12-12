package opt

import (
	"fmt"
	"slices"

	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/rtabi"
)

// Intrinsic calls (M4b): a call whose feedback is a numeric C builtin
// (Math.sqrt, Math.min, a JS_CFUNC_f_f such as Math.sin, ...) becomes the
// operation on float64 operands (OpMathF64), behind guards that deopt at
// the call: the function's bits, then that the object at that address is
// still that C function (its class and u.cfunc signature), then that each
// operand is a number. With numbers, the builtins neither throw nor run
// JavaScript.

// Array.prototype.push with one operand and pop (M4.5) become
// OpArrayPush and OpArrayPop of the receiver, behind the same function
// guards and a guard that it is a plain fast array (OpArrayPushOK, which
// makes room for the element, OpArrayPopOK): everything that can fail
// deopts at the call before the array changes.

// IntrinsicKind is what kind of builtin an IntrinsicCall calls.
type IntrinsicKind uint8

// Intrinsic kinds.
const (
	IntrinsicMath       IntrinsicKind = iota // a numeric function (Op)
	IntrinsicArrayPush                       // Array.prototype.push(x)
	IntrinsicArrayPop                        // Array.prototype.pop()
	IntrinsicCharCodeAt                      // String.prototype.charCodeAt(index)
	IntrinsicFuncCall                        // Function.prototype.call([thisArg, ...args])
)

// IntrinsicCall is what Intrinsics replaces a call with.
type IntrinsicCall struct {
	Kind     IntrinsicKind
	Op       mir.MathOp
	Arity    int    // operand count the C function takes
	Expected uint64 // the function's bits
	CFunc    uint64 // its u.cfunc signature
}

// IsArray reports whether the call requires fast array support.
func (ic *IntrinsicCall) IsArray() bool {
	return ic.Kind == IntrinsicArrayPush || ic.Kind == IntrinsicArrayPop
}

// IntrinsicOptions configures Intrinsics.
type IntrinsicOptions struct {
	// Call returns what to replace call v with, or nil.
	Call func(v *mir.Value) *IntrinsicCall
	// DeoptLimit and Rearm configure the guards' OpDeoptCount (see
	// SpecOptions); no count if DeoptLimit is 0.
	DeoptLimit, Rearm int
	// Sites, if set, counts the calls replaced.
	Sites *int
}

// Intrinsics replaces the calls of f o.Call names, then Finalizes f.
func Intrinsics(f *mir.Func, o IntrinsicOptions) error {
	var calls []*mir.Value

	for _, b := range f.Blocks {
		for _, v := range b.Insts {
			if (v.Op == mir.OpCall || v.Op == mir.OpCallMethod) && v.State != nil && mir.Guardable(v.State) {
				calls = append(calls, v)
			}
		}
	}

	n := 0

	for _, v := range calls {
		ic := o.Call(v)
		if ic == nil || ic.Expected == 0 {
			continue
		}

		args := v.Args[1:]
		if v.Op == mir.OpCallMethod {
			args = v.Args[2:]
		}

		reduce := ic.Kind == IntrinsicMath && (ic.Op == mir.MathMin || ic.Op == mir.MathMax) && len(args) == 3
		if ic.Kind != IntrinsicFuncCall && !reduce && len(args) != ic.Arity ||
			ic.Kind != IntrinsicMath && v.Op != mir.OpCallMethod {
			continue
		}

		if ic.Kind == IntrinsicMath && slices.ContainsFunc(args, func(a *mir.Value) bool { return a.Type&mir.TNumber == 0 }) {
			continue // an operand is never a number
		}

		if err := intrinsicAt(f, v, args, ic, &o); err != nil {
			return err
		}

		n++
	}

	if o.Sites != nil {
		*o.Sites += n
	}

	if n == 0 {
		return nil
	}

	return mir.Finalize(f) //nolint:wrapcheck // the pipeline names the pass
}

// intrinsicAt replaces call v (operands args) with ic.
func intrinsicAt(f *mir.Func, v *mir.Value, args []*mir.Value, ic *IntrinsicCall, o *IntrinsicOptions) error {
	b := v.Block
	call := v.State

	var post *mir.Block
	if ic.Kind == IntrinsicFuncCall {
		// The forwarded call can still throw. Keep its exception edge.
		post = splitBefore(f, b, slices.Index(b.Insts, v))
	} else {
		if isTryOp(v) {
			removeSucc(b, 1)
			b.SetTerm(mir.Term{Kind: mir.TermJump, PC: -1, Site: -1})
		}

		post = splitAfter(f, b, v)
	}

	clearTerm(b)

	deopt := func() *mir.Block {
		d := f.NewBlock()
		d.PC = v.PC

		if o.DeoptLimit != 0 {
			c := d.NewValue(mir.OpDeoptCount, int64(max(o.Rearm, 1))|int64(o.DeoptLimit)<<32)
			c.PC = v.PC
		}

		d.SetTerm(mir.Term{Kind: mir.TermDeopt, State: f.CopyState(call), PC: v.PC, Site: -1})

		return d
	}

	// guard ends cur with a branch to a deopt if bad, else to a new
	// block, which it returns.
	guard := func(cur *mir.Block, bad *mir.Value, deoptIfTrue bool) *mir.Block {
		next := f.NewBlock()
		next.PC = v.PC

		if deoptIfTrue {
			setBranch(cur, bad, deopt(), next, v.PC)
		} else {
			setBranch(cur, bad, next, deopt(), v.PC)
		}

		return next
	}

	fn := v.Args[0]
	cur := b

	ne := cur.NewValue(mir.OpBitsNe, int64(ic.Expected), fn)
	ne.PC = v.PC
	cur = guard(cur, ne, true)

	cne := cur.NewValue(mir.OpCFuncNe, int64(ic.CFunc), fn)
	cne.PC = v.PC
	cur = guard(cur, cne, true)

	var r *mir.Value

	switch ic.Kind {
	case IntrinsicFuncCall:
		// f.call(receiver, args...) becomes a normal call of f. Guard
		// before changing operands so a miss resumes the original call.
		ok := cur.NewValue(mir.OpIsBytecodeFunc, 0, v.Args[1])
		ok.PC = v.PC
		cur = guard(cur, ok, false)

		v.RemoveArg(0)

		if len(v.Args) == 1 {
			v.AddArg(cur.NewValue(mir.OpConstUndef, 0))
		}

		v.Aux = int64(len(v.Args) - 2)
		delete(f.CallInst, v) // the old site's feedback names .call
		setJump(cur, post)

		return nil
	case IntrinsicCharCodeAt:
		ok := cur.NewValue(mir.OpCharCodeAtOK, 0, v.Args[1], args[0])
		ok.PC = v.PC
		cur = guard(cur, ok, false)
		r = cur.NewValue(mir.OpCharCodeAt, 0, v.Args[1], args[0])
		r.PC = v.PC
	case IntrinsicArrayPush, IntrinsicArrayPop:
		r = arrayIntrinsic(cur, guard, v, ic.Kind)
		cur = r.Block
	default:
		cur, r = mathIntrinsic(cur, guard, v, args, ic)
	}

	setJump(cur, post)
	v.ReplaceAllUsesWith(r)

	if err := f.RemoveValue(v); err != nil {
		return fmt.Errorf("intrinsic: %w", err)
	}

	return nil
}

// arrayIntrinsic makes push or pop call v (a method call) in cur: the
// receiver guard, then the op, which it returns.
func arrayIntrinsic(
	cur *mir.Block, guard func(*mir.Block, *mir.Value, bool) *mir.Block, v *mir.Value, kind IntrinsicKind,
) *mir.Value {
	this := v.Args[1]
	okOp, op := mir.OpArrayPopOK, mir.OpArrayPop

	if kind == IntrinsicArrayPush {
		okOp, op = mir.OpArrayPushOK, mir.OpArrayPush
	}

	ok := cur.NewValue(okOp, 0, this)
	ok.PC = v.PC
	cur = guard(cur, ok, false)

	args := []*mir.Value{this}
	if kind == IntrinsicArrayPush {
		args = append(args, v.Args[2])
	}

	r := cur.NewValue(op, 0, args...)
	r.PC = v.PC

	return r
}

// mathIntrinsic makes numeric intrinsic call v in cur: the operand
// guards, then the operation; it returns the block it ends in and the
// result.
func mathIntrinsic(
	cur *mir.Block, guard func(*mir.Block, *mir.Value, bool) *mir.Block, v *mir.Value, args []*mir.Value,
	ic *IntrinsicCall,
) (*mir.Block, *mir.Value) {
	nums := make([]*mir.Value, len(args))

	for i, a := range args {
		nums[i] = a
		if a.Type&^mir.TNumber == 0 {
			continue
		}

		in := cur.NewValue(mir.OpTagIn, int64(mir.TNumber), a)
		in.PC = v.PC
		cur = guard(cur, in, false)

		as := cur.NewValue(mir.OpAssume, int64(mir.TNumber), a)
		as.Type, as.PC = a.Type&mir.TNumber, v.PC
		nums[i] = as
	}

	for i, a := range nums {
		u := cur.NewValue(mir.OpUnboxFloat64, 0, a)
		u.PC = v.PC
		nums[i] = u
	}

	// Fold only after guarding all operands. A non-number must resume
	// the original call for ordered conversions, even after a NaN.
	if len(nums) == 3 {
		first := cur.NewValue(mir.OpMathF64, int64(ic.Op), nums[:2]...)
		first.PC = v.PC
		nums = []*mir.Value{first, nums[2]}
	}

	m := cur.NewValue(mir.OpMathF64, int64(ic.Op), nums...)
	m.PC = v.PC
	r := cur.NewValue(mir.OpBox, 0, m)
	r.Type, r.PC = mir.TNumber, v.PC

	return cur, r
}

// objConstOf returns the constant op of a NaN-boxed object: a global
// variable holding an object (a function, a namespace) is a constant
// while its cell is valid (M4b: inlined bodies cannot read globals).
func objConstOf(bits uint64) (mir.Op, int64, bool) {
	if bits < rtabi.ObjectTagThreshold {
		return mir.OpInvalid, 0, false
	}

	return mir.OpConstObj, int64(bits), true
}
