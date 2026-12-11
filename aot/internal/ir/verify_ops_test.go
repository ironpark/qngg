package ir_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/ir/irtest"
)

// opSignatures is an independent transcription of the op comments in
// ir.go ("Args: ... → ..."). An array operand or result is written as
// Float64Array; any array type is accepted there.
var opSignatures = []struct {
	op   ir.Op
	args []ir.Type
	res  ir.Type
}{
	{ir.OpAdd, []ir.Type{ir.Number, ir.Number}, ir.Number},
	{ir.OpSub, []ir.Type{ir.Number, ir.Number}, ir.Number},
	{ir.OpMul, []ir.Type{ir.Number, ir.Number}, ir.Number},
	{ir.OpDiv, []ir.Type{ir.Number, ir.Number}, ir.Number},
	{ir.OpMod, []ir.Type{ir.Number, ir.Number}, ir.Number},
	{ir.OpPow, []ir.Type{ir.Number, ir.Number}, ir.Number},
	{ir.OpNeg, []ir.Type{ir.Number}, ir.Number},
	{ir.OpAnd, []ir.Type{ir.Number, ir.Number}, ir.Number},
	{ir.OpOr, []ir.Type{ir.Number, ir.Number}, ir.Number},
	{ir.OpXor, []ir.Type{ir.Number, ir.Number}, ir.Number},
	{ir.OpShl, []ir.Type{ir.Number, ir.Number}, ir.Number},
	{ir.OpSar, []ir.Type{ir.Number, ir.Number}, ir.Number},
	{ir.OpShr, []ir.Type{ir.Number, ir.Number}, ir.Number},
	{ir.OpBitNot, []ir.Type{ir.Number}, ir.Number},
	{ir.OpLt, []ir.Type{ir.Number, ir.Number}, ir.Bool},
	{ir.OpLe, []ir.Type{ir.Number, ir.Number}, ir.Bool},
	{ir.OpGt, []ir.Type{ir.Number, ir.Number}, ir.Bool},
	{ir.OpGe, []ir.Type{ir.Number, ir.Number}, ir.Bool},
	{ir.OpEq, []ir.Type{ir.Number, ir.Number}, ir.Bool},
	{ir.OpNe, []ir.Type{ir.Number, ir.Number}, ir.Bool},
	{ir.OpBoolEq, []ir.Type{ir.Bool, ir.Bool}, ir.Bool},
	{ir.OpBoolNe, []ir.Type{ir.Bool, ir.Bool}, ir.Bool},
	{ir.OpNot, []ir.Type{ir.Bool}, ir.Bool},
	{ir.OpToBool, []ir.Type{ir.Number}, ir.Bool},
	{ir.OpBoolToNum, []ir.Type{ir.Bool}, ir.Number},
	{ir.OpNewArray, []ir.Type{ir.Number}, ir.ArrayOf(ir.ElemUint8Clamped)},
	{ir.OpArrayLen, []ir.Type{f64}, ir.Number},
	{ir.OpArrayLoad, []ir.Type{f64, ir.Number}, ir.Number},
	{ir.OpArrayStore, []ir.Type{f64, ir.Number, ir.Number}, ir.NoValue},
	{ir.OpConstNum, nil, ir.Number},
	{ir.OpConstBool, nil, ir.Bool},
	{ir.OpUndef, nil, ir.Undef},
	{ir.OpUninit, nil, ir.Uninit},
}

// opHarness is a function sig(n number, a Float64Array, i8 Int8Array)
// whose entry block holds one operand of each type; check appends one
// value with the given operands and verifies.
type opHarness struct {
	b              *irtest.Builder
	e              *ir.Block
	num, bool, arr *ir.Value
}

func newOpHarness() *opHarness {
	b := irtest.New(0, "op", []ir.Type{ir.Number, f64, ir.ArrayOf(ir.ElemInt8)}, ir.Undef)
	e := b.Block()

	return &opHarness{b: b, e: e, num: b.Param(e, 0), bool: b.Bool(e, true), arr: b.Param(e, 1)}
}

func (h *opHarness) operand(t ir.Type) *ir.Value {
	switch t.Kind {
	case ir.KindNumber:
		return h.num
	case ir.KindBool:
		return h.bool
	default:
		return h.arr
	}
}

func (h *opHarness) verify(op ir.Op, res ir.Type, args []ir.Type) error {
	vals := make([]*ir.Value, len(args))
	for i, a := range args {
		vals[i] = h.operand(a)
	}

	v := h.b.Add(h.e, op, res, vals...)
	if op == ir.OpArrayLoad {
		v.OOB = ir.OOBBail
	}

	irtest.Return(h.e, nil)

	if err := h.b.Finalize(); err != nil {
		return err
	}

	return ir.Verify(h.b.F, nil)
}

func TestVerifyOpSignatures(t *testing.T) {
	t.Parallel()

	operandTypes := []ir.Type{ir.Number, ir.Bool, f64}
	resultTypes := []ir.Type{ir.Number, ir.Bool, f64, ir.NoValue, ir.Undef, ir.Uninit, {Kind: ir.KindArray}}
	covered := map[ir.Op]bool{ir.OpInvalid: true, ir.OpPhi: true, ir.OpMath: true, ir.OpCall: true, ir.OpParam: true}

	for _, sig := range opSignatures {
		covered[sig.op] = true
		name := ir.Ops[sig.op].Name

		if err := newOpHarness().verify(sig.op, sig.res, sig.args); err != nil {
			t.Errorf("%s with its documented signature: %v", name, err)
		}

		if err := newOpHarness().verify(sig.op, sig.res, append(sig.args, ir.Number)); err == nil {
			t.Errorf("%s with an extra operand was accepted", name)
		}

		for i := range sig.args {
			for _, wrong := range operandTypes {
				if wrong.Kind == sig.args[i].Kind {
					continue
				}

				args := append([]ir.Type(nil), sig.args...)
				args[i] = wrong

				err := newOpHarness().verify(sig.op, sig.res, args)
				if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("operand %d", i)) {
					t.Errorf("%s with operand %d of type %v: got %v", name, i, wrong, err)
				}
			}
		}

		for _, wrong := range resultTypes {
			if wrong == sig.res || (sig.op == ir.OpNewArray && wrong.Kind == ir.KindArray && wrong.Elem != ir.ElemNone) {
				continue
			}

			if err := newOpHarness().verify(sig.op, wrong, sig.args); err == nil ||
				!strings.Contains(err.Error(), "result type") {
				t.Errorf("%s with result type %v: got %v", name, wrong, err)
			}
		}
	}

	for op := range ir.Op(ir.NumOps) {
		if !covered[op] {
			t.Errorf("op %s has no signature test", ir.Ops[op].Name)
		}
	}
}

func TestVerifyNewArrayAnyElem(t *testing.T) {
	t.Parallel()

	for e := ir.ElemInt8; e <= ir.ElemFloat64; e++ {
		if err := newOpHarness().verify(ir.OpNewArray, ir.ArrayOf(e), []ir.Type{ir.Number}); err != nil {
			t.Errorf("newarray %v: %v", e.CtorName(), err)
		}
	}

	for _, e := range []ir.Elem{ir.ElemNone, ir.ElemValue, ir.ElemValue + 1} {
		if err := newOpHarness().verify(ir.OpNewArray, ir.Type{Kind: ir.KindArray, Elem: e}, []ir.Type{ir.Number}); err == nil {
			t.Errorf("newarray with elem %d was accepted", e)
		}
	}
}

func TestVerifyMathArity(t *testing.T) {
	t.Parallel()

	for fn := ir.MathFn(1); int(fn) < ir.NumMathFns; fn++ {
		info := ir.MathFns[fn]

		for n := range 6 {
			want := n == info.Arity || (info.Arity < 0 && n >= 2)

			h := newOpHarness()
			args := make([]*ir.Value, n)

			for i := range args {
				args[i] = h.num
			}

			h.b.Math(h.e, fn, args...)
			irtest.Return(h.e, nil)
			mustFinalize(t, h.b.F)

			if err := ir.Verify(h.b.F, nil); (err == nil) != want {
				t.Errorf("math.%s with %d arguments: Verify = %v, want ok=%v", info.Name, n, err, want)
			}
		}
	}
}

// TestVerifyOOBNaNContexts checks which uses allow an OOBNaN load: exactly
// the ToNumber/ToBoolean contexts, where JS observes undefined and NaN
// alike. Every use is also accepted with OOBBail.
func TestVerifyOOBNaNContexts(t *testing.T) {
	t.Parallel()

	type useFn func(b *irtest.Builder, blk *ir.Block, x, num, arr *ir.Value)

	binary := func(op ir.Op, pos int) useFn {
		return func(b *irtest.Builder, blk *ir.Block, x, num, _ *ir.Value) {
			if pos == 0 {
				b.Op(blk, op, x, num)
			} else {
				b.Op(blk, op, num, x)
			}

			irtest.Return(blk, nil)
		}
	}
	math := func(fn ir.MathFn, n, pos int) useFn {
		return func(b *irtest.Builder, blk *ir.Block, x, num, _ *ir.Value) {
			args := make([]*ir.Value, n)
			for i := range args {
				args[i] = num
			}

			args[pos] = x
			b.Math(blk, fn, args...)
			irtest.Return(blk, nil)
		}
	}

	type ctx struct {
		name    string
		use     useFn
		numeric bool
		result  ir.Type
	}

	var cases []ctx

	for _, op := range []ir.Op{
		ir.OpAdd, ir.OpSub, ir.OpMul, ir.OpDiv, ir.OpMod, ir.OpPow,
		ir.OpAnd, ir.OpOr, ir.OpXor, ir.OpShl, ir.OpSar, ir.OpShr,
		ir.OpLt, ir.OpLe, ir.OpGt, ir.OpGe,
	} {
		for pos := range 2 {
			cases = append(cases, ctx{fmt.Sprintf("%s operand %d", ir.Ops[op].Name, pos), binary(op, pos), true, ir.Undef})
		}
	}

	for _, op := range []ir.Op{ir.OpEq, ir.OpNe} {
		for pos := range 2 {
			cases = append(cases, ctx{fmt.Sprintf("%s operand %d", ir.Ops[op].Name, pos), binary(op, pos), false, ir.Undef})
		}
	}

	for _, op := range []ir.Op{ir.OpNeg, ir.OpBitNot, ir.OpToBool} {
		cases = append(cases, ctx{ir.Ops[op].Name, func(b *irtest.Builder, blk *ir.Block, x, _, _ *ir.Value) {
			b.Op(blk, op, x)
			irtest.Return(blk, nil)
		}, true, ir.Undef})
	}

	for fn := ir.MathFn(1); int(fn) < ir.NumMathFns; fn++ {
		n := max(ir.MathFns[fn].Arity, 3)
		if ir.MathFns[fn].Arity >= 0 {
			n = ir.MathFns[fn].Arity
		}

		numeric := fn != ir.MathIsNaN && fn != ir.MathIsFinite
		cases = append(cases, ctx{"math." + ir.MathFns[fn].Name + " last argument", math(fn, n, n-1), numeric, ir.Undef})
	}

	cases = append(cases,
		ctx{"newarray length", func(b *irtest.Builder, blk *ir.Block, x, _, _ *ir.Value) {
			b.NewArray(blk, ir.ElemInt16, x)
			irtest.Return(blk, nil)
		}, true, ir.Undef},
		ctx{"arraystore value", func(b *irtest.Builder, blk *ir.Block, x, num, arr *ir.Value) {
			b.Store(blk, arr, num, x)
			irtest.Return(blk, nil)
		}, true, ir.Undef},
		ctx{"arraystore index", func(b *irtest.Builder, blk *ir.Block, x, num, arr *ir.Value) {
			b.Store(blk, arr, x, num)
			irtest.Return(blk, nil)
		}, false, ir.Undef},
		ctx{"arrayload index", func(b *irtest.Builder, blk *ir.Block, x, _, arr *ir.Value) {
			b.Op(blk, ir.OpNeg, b.Load(blk, arr, x, ir.OOBBail))
			irtest.Return(blk, nil)
		}, false, ir.Undef},
		ctx{"return value", func(_ *irtest.Builder, blk *ir.Block, x, _, _ *ir.Value) {
			irtest.Return(blk, x)
		}, false, ir.Number},
		ctx{"call argument", func(b *irtest.Builder, blk *ir.Block, x, _, arr *ir.Value) {
			b.Call(blk, b.F, x, arr, nil)
			irtest.Return(blk, nil)
		}, false, ir.Undef},
		ctx{"tail-call argument", func(b *irtest.Builder, blk *ir.Block, x, _, arr *ir.Value) {
			irtest.TailCall(blk, b.F, x, arr, nil)
		}, false, ir.Undef},
		ctx{"phi operand", func(b *irtest.Builder, blk *ir.Block, x, num, _ *ir.Value) {
			l, r, j := b.Block(), b.Block(), b.Block()
			irtest.Branch(blk, b.Op(blk, ir.OpToBool, num), l, r)
			irtest.Jump(l, j)
			irtest.Jump(r, j)
			b.Op(j, ir.OpNeg, b.Phi(j, ir.Number, x, num))
			irtest.Return(j, nil)
		}, false, ir.Undef},
	)

	for _, tc := range cases {
		for _, oob := range []ir.OOBMode{ir.OOBNaN, ir.OOBBail} {
			b := irtest.New(0, "use", []ir.Type{ir.Number, f64, ir.Ignored}, tc.result)
			e := b.Block()
			num, arr := b.Param(e, 0), b.Param(e, 1)
			x := b.Load(e, arr, num, oob)
			tc.use(b, e, x, num, arr)
			mustFinalize(t, b.F)

			err := ir.Verify(b.F, irtest.NewModule(b.F))
			if want := oob == ir.OOBBail || tc.numeric; (err == nil) != want {
				t.Errorf("%s with OOB mode %d: Verify = %v, want ok=%v", tc.name, oob, err, want)
			}

			if err != nil && !strings.Contains(err.Error(), "needs OOBBail") {
				t.Errorf("%s: unexpected error %v", tc.name, err)
			}
		}
	}
}
