package unit

import (
	"math"

	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

// call implements call, call_method and their tail forms. The stack holds
// [this] fn args...; only statically resolved callees are supported.
func (b *builder) call(in *qjsbc.Inst, method, tail bool) {
	args := b.popN(int(in.A))
	fn := b.pop()

	if method {
		b.pop() // `this`: the supported callees ignore it
	}

	if b.err != nil {
		return
	}

	var result *ir.Value

	switch s := b.symOf[fn]; s.kind {
	case symFunc:
		result = b.callFunc(b.r.cands[s.aux], s, args, tail)
		if result == nil {
			return
		}
	case symMathFn:
		result = b.mathCall(s.aux, args)
	case symNumberFn:
		result = b.numberTest(ir.MathFn(s.aux), args)
	default:
		b.unsupported("call of a value that is not a statically known function")

		return
	}

	if tail {
		b.ret(result)

		return
	}

	b.push(result)
}

// callFunc emits a call to a candidate and returns its result. It returns
// nil when it ended the block itself: a tail call, a call that does not
// return in the current approximation, or an error.
func (b *builder) callFunc(callee *candidate, s symbol, actuals []*ir.Value, tail bool) *ir.Value {
	if callee.skip != nil {
		b.skip(SkipCalleeSkipped, "calls %s, which is not compiled", callee.debug)

		return nil
	}

	if len(callee.captures) > 0 && !s.closure {
		// The captured values live in the callee closure's var_refs, which
		// a call through a name cannot reach.
		b.skip(SkipClosureCapture, "calls %s, which reads captured variables", callee.debug)

		return nil
	}

	b.facts.calls[callee.id] = true

	if !s.closure {
		b.facts.namedCalls[callee.id] = true
	}

	args := b.matchArgs(callee, actuals)
	if b.err != nil {
		return nil
	}

	// The callee's captures follow its parameters: the caller reads the
	// same variables (resolver.closeCaptures).
	for _, cp := range callee.captures {
		k := b.c.captureIndex(append([]int{s.closureVar}, cp.path...), cp.key)
		if k < 0 {
			b.skip(SkipClosureCapture, "cannot pass the captured variables of %s", callee.debug)

			return nil
		}

		args = append(args, b.captureParam(k))
	}

	var t ir.Type

	switch callee.ret {
	case retNumber:
		t = ir.Number
	case retBool:
		t = ir.Bool
	case retUndef:
		t = ir.Undef
	default:
		b.deadEnd()

		return nil
	}

	if tail {
		b.rets = append(b.rets, retSite{kind: t.Kind, pc: b.pc})
		b.cur.ir.Term = ir.Term{Kind: ir.TermTailCall, Callee: callee.id, Args: args, PC: b.pc}
		b.terminated = true

		return nil
	}

	v := b.emit(ir.OpCall, t, args...)
	v.Aux = int64(callee.id)

	if t == ir.Undef {
		return b.undef
	}

	return v
}

// matchArgs lines the actual arguments up with the callee's parameters.
// Extra arguments were already evaluated and are dropped; a missing
// argument for a parameter the callee reads is a type conflict, because
// the callee was compiled for a number or an array, not undefined.
func (b *builder) matchArgs(callee *candidate, actuals []*ir.Value) []*ir.Value {
	args := make([]*ir.Value, callee.fn.ArgCount)

	for i := range args {
		want := callee.paramKind(i)

		switch want {
		case pkUnknown:
			b.provisional = true

			continue
		case pkIgnored:
			continue
		}

		if i >= len(actuals) {
			b.skip(SkipTypeConflict, "argument %d of %s is missing", i, callee.debug)

			return nil
		}

		args[i] = b.matchArg(callee, i, want, actuals[i])
	}

	return args
}

func (b *builder) matchArg(callee *candidate, i int, want pkind, a *ir.Value) *ir.Value {
	wantType := ir.Number
	if want == pkArray {
		wantType = ir.ArrayOf(ir.ElemFloat64)
	}

	switch {
	case b.kind(a) == vkUnknown:
		return b.constrain(a, want)
	case a.Type == wantType:
		return a
	case b.kind(a) == vkIgnored:
		return b.internal("an ignored parameter is passed to a parameter that is read")
	default:
		return b.skip(SkipTypeConflict, "argument %d of %s has the wrong type", i, callee.debug)
	}
}

// mathCall lowers Math.<fn>(args).
func (b *builder) mathCall(aux int64, args []*ir.Value) *ir.Value {
	if aux == mathPow {
		if len(args) < 2 {
			return b.unsupported("Math.pow with fewer than 2 arguments")
		}

		x := b.toNum(args[0])
		y := b.toNum(args[1])

		return b.emit(ir.OpPow, ir.Number, x, y)
	}

	fn := ir.MathFn(aux)
	info := ir.MathFns[fn]

	if info.Arity < 0 {
		return b.minMax(fn, args)
	}

	if len(args) < info.Arity || (fn == ir.MathHypot && len(args) != info.Arity) {
		return b.unsupported("Math.%s with %d arguments", info.Name, len(args))
	}

	nums := make([]*ir.Value, info.Arity)
	for i := range nums {
		nums[i] = b.toNum(args[i])
	}

	v := b.emit(ir.OpMath, ir.Number, nums...)
	v.Aux = aux

	return v
}

// minMax lowers Math.min / Math.max with any number of arguments.
func (b *builder) minMax(fn ir.MathFn, args []*ir.Value) *ir.Value {
	switch len(args) {
	case 0:
		if fn == ir.MathMin {
			return b.constNum(math.Inf(1))
		}

		return b.constNum(math.Inf(-1))
	case 1:
		return b.toNum(args[0])
	}

	nums := make([]*ir.Value, len(args))
	for i, a := range args {
		nums[i] = b.toNum(a)
	}

	v := b.emit(ir.OpMath, ir.Number, nums...)
	v.Aux = int64(fn)

	return v
}

// numberTest lowers Number.isNaN / Number.isFinite, which do not coerce:
// anything but a number gives false.
func (b *builder) numberTest(fn ir.MathFn, args []*ir.Value) *ir.Value {
	if len(args) == 0 {
		return b.constBool(false)
	}

	x := args[0]
	if b.kind(x) == vkUnknown {
		return b.constrain(x, pkNumber)
	}

	switch b.eqClass(x) {
	case eqNumber:
		v := b.emit(ir.OpMath, ir.Bool, x)
		v.Aux = int64(fn)

		return v
	case eqOther:
		return b.unsupported("Number.%s of a builtin", ir.MathFns[fn].Name)
	default:
		return b.constBool(false)
	}
}
