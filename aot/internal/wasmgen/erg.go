package wasmgen

import (
	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/mir/kernel"
)

// buildERGFunc emits $erg for f: (f's Wasm parameters) -> i32, 1 when every
// plain Array access of f and of its callees is in bounds.
func buildERGFunc(mod *ir.Module, f *ir.Func, g *kernel.Guard) moduleFunc {
	sig := funcSig(f)
	sig.Results = []ValType{I32}

	e := &ergEmitter{c: &code{}, computed: make(map[*kernel.Expr]uint32), slot: make([]uint32, len(f.Params))}

	for i, p := range f.Params {
		e.slot[i] = e.next

		switch p.Kind {
		case ir.KindNumber:
			e.next++
		case ir.KindArray:
			e.next += 2
		}
	}

	c := e.c
	c.structured(opBlock, tVoid) // $fail

	// Integer leaves of at most 2^51 (NaN and ±Inf fail too).
	for _, p := range g.IntParams {
		c.localGet(e.slot[p])
		c.op(opF64Trunc)
		c.localGet(e.slot[p])
		c.op(opF64Ne)
		c.brIf(0)
		c.localGet(e.slot[p])
		c.op(opF64Abs)
		c.f64Const(kernel.Limit)
		c.op(opF64Gt)
		c.brIf(0)
	}

	for _, ck := range g.Checks {
		e.check(ck)
	}

	for _, call := range g.Calls {
		e.call(mod.Funcs[call.Callee], call)
	}

	c.i32Const(1)
	c.op(opReturn)
	c.end() // $fail
	c.i32Const(0)

	return moduleFunc{sig: sig, locals: e.locals, body: c}
}

// ergEmitter emits the body of an $erg function, inside its $fail block.
type ergEmitter struct {
	c        *code
	slot     []uint32 // first Wasm local of each parameter
	next     uint32   // locals after the parameters
	locals   []byte
	computed map[*kernel.Expr]uint32
}

// push pushes the value of e, computed earlier.
func (em *ergEmitter) push(e *kernel.Expr) {
	switch e.Op {
	case kernel.Const:
		em.c.f64Const(e.Num)
	case kernel.Param:
		em.c.localGet(em.slot[e.Param])
	case kernel.Len:
		em.c.localGet(em.slot[e.Param] + 1)
		em.c.op(opF64ConvertI32U)
	default:
		em.c.localGet(em.computed[e])
	}
}

// compute computes e and its operands into locals, failing when a value is
// above 2^51 in magnitude.
func (em *ergEmitter) compute(e *kernel.Expr) {
	if _, done := em.computed[e]; done || e.Op == kernel.Const || e.Op == kernel.Param || e.Op == kernel.Len {
		return
	}

	unary := e.Op == kernel.Trunc

	em.compute(e.A)

	if !unary {
		em.compute(e.B)
	}

	em.computed[e] = em.next + uint32(len(em.locals))

	em.locals = append(em.locals, tF64)

	c := em.c
	em.push(e.A)

	if !unary {
		em.push(e.B)
	}

	c.op([...]byte{
		kernel.Add: opF64Add, kernel.Sub: opF64Sub, kernel.Mul: opF64Mul,
		kernel.Min: opF64Min, kernel.Max: opF64Max, kernel.Trunc: opF64Trunc,
	}[e.Op])
	c.localTee(em.computed[e])

	if e.Op == kernel.Min || e.Op == kernel.Max {
		c.op(opDrop)

		return
	}

	c.op(opF64Abs)
	c.f64Const(kernel.Limit)
	c.op(opF64Gt)
	c.brIf(0)
}

func (em *ergEmitter) check(ck kernel.Check) {
	c := em.c

	em.compute(ck.R.Lo)
	em.compute(ck.R.Hi)

	if ck.Arr < 0 {
		// -2^31-1 < lo && hi < 2^31
		em.push(ck.R.Lo)
		c.f64Const(-(1 << 31) - 1)
		c.op(opF64Le)
		c.brIf(0)
		em.push(ck.R.Hi)
		c.f64Const(1 << 31)
		c.op(opF64Ge)
		c.brIf(0)

		return
	}

	// 0 <= lo
	em.push(ck.R.Lo)
	c.f64Const(0)
	c.op(opF64Lt)
	c.brIf(0)

	// hi < length
	em.push(ck.R.Hi)
	c.localGet(em.slot[ck.Arr] + 1)
	c.op(opF64ConvertI32U)
	c.op(opF64Ge)
	c.brIf(0)
}

// call checks the ERG of callee for the arguments of call. The arguments
// its ERG reads are parameters or constants; the others are zeros.
func (em *ergEmitter) call(callee *ir.Func, call kernel.Call) {
	c := em.c

	for i, p := range callee.Params {
		var arg *ir.Value
		if i < len(call.Args) {
			arg = call.Args[i]
		}

		fromParam := arg != nil && arg.Op == ir.OpParam && arg.Type.Kind == p.Kind

		switch p.Kind {
		case ir.KindNumber:
			switch {
			case fromParam:
				c.localGet(em.slot[arg.Aux])
			case arg != nil && arg.Op == ir.OpConstNum:
				c.f64Const(arg.Num)
			default:
				c.f64Const(0)
			}
		case ir.KindArray:
			if fromParam {
				c.localGet(em.slot[arg.Aux])
				c.localGet(em.slot[arg.Aux] + 1)
			} else {
				c.i32Const(0)
				c.i32Const(0)
			}
		}
	}

	c.call(opCall, funcRef{kind: refERG, index: call.Callee})
	c.op(opI32Eqz)
	c.brIf(0)
}
