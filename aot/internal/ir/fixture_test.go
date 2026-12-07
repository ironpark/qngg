package ir_test

import (
	"testing"

	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/ir/irtest"
)

var f64 = ir.ArrayOf(ir.ElemFloat64)

// fixture is a module whose kernel exercises every construct Verify
// checks. The named blocks and values let mutation tests target one
// invariant at a time.
//
//	f0 helper(x number, _ ignored) number      { return sqrt(x) }
//	f1 kernel(n number, a Float64Array, _ ignored) number {
//	  tmp := new Int32Array(n)
//	  for (i = 0, s = 0; i < a.length; i++) {   // head, body, neg, join
//	    s2 := s + a[i]                           // OOBNaN load
//	    s3 := s2 < 0 ? -s2 : s2
//	    a[i] = s3; tmp[i] = s3
//	  }
//	  r := helper(a[0], _)                       // exit; OOBBail load
//	  m := min(r, n, s)
//	  if (m == n) return m                       // done
//	  if (!tobool(n)) return helper(n, _)        // tail, tc (tail call)
//	  bail RangeError                            // fail
//	}
//	f2 pred(x number, _ ignored) bool           { return x > 0 }
type fixture struct {
	mod                  *ir.Module
	helper, kernel, pred *ir.Func

	entry, head, body, neg, join, exit, done, tail, tc, fail *ir.Block

	n, a, zero, one, tr, undef, uninit, ln, tmp *ir.Value
	i, s, c, x, s2, isNeg, s2n, s3, i2, st, st2 *ir.Value
	y, r, m, eq, tb, nt                         *ir.Value
}

func newFixture(t *testing.T) *fixture {
	t.Helper()

	fx := &fixture{}

	h := irtest.New(0, "helper", []ir.Type{ir.Number, ir.Ignored}, ir.Number)
	hb := h.Block()
	irtest.Return(hb, h.Math(hb, ir.MathSqrt, h.Param(hb, 0)))

	p := irtest.New(2, "pred", []ir.Type{ir.Number, ir.Ignored}, ir.Bool)
	pb := p.Block()
	irtest.Return(pb, p.Op(pb, ir.OpGt, p.Param(pb, 0), p.Num(pb, 0)))

	k := irtest.New(1, "kernel", []ir.Type{ir.Number, f64, ir.Ignored}, ir.Number)
	fx.helper, fx.kernel, fx.pred = h.F, k.F, p.F

	fx.entry, fx.head, fx.body, fx.neg, fx.join = k.Block(), k.Block(), k.Block(), k.Block(), k.Block()
	fx.exit, fx.done, fx.tail, fx.tc, fx.fail = k.Block(), k.Block(), k.Block(), k.Block(), k.Block()

	e := fx.entry
	fx.n, fx.a = k.Param(e, 0), k.Param(e, 1)
	fx.zero, fx.one, fx.tr = k.Num(e, 0), k.Num(e, 1), k.Bool(e, true)
	fx.undef, fx.uninit = k.Undef(e), k.Uninit(e)
	fx.ln = k.Len(e, fx.a)
	fx.tmp = k.NewArray(e, ir.ElemInt32, fx.n)
	irtest.Jump(e, fx.head)

	fx.i, fx.s = k.Phi(fx.head, ir.Number), k.Phi(fx.head, ir.Number)
	fx.c = k.Op(fx.head, ir.OpLt, fx.i, fx.ln)
	irtest.Branch(fx.head, fx.c, fx.body, fx.exit)

	fx.x = k.Load(fx.body, fx.a, fx.i, ir.OOBNaN)
	fx.s2 = k.Op(fx.body, ir.OpAdd, fx.s, fx.x)
	fx.isNeg = k.Op(fx.body, ir.OpLt, fx.s2, fx.zero)
	irtest.Branch(fx.body, fx.isNeg, fx.neg, fx.join)

	fx.s2n = k.Op(fx.neg, ir.OpNeg, fx.s2)
	irtest.Jump(fx.neg, fx.join)

	// join.Preds = [body, neg]
	fx.s3 = k.Phi(fx.join, ir.Number, fx.s2, fx.s2n)
	fx.i2 = k.Op(fx.join, ir.OpAdd, fx.i, fx.one)
	fx.st = k.Store(fx.join, fx.a, fx.i, fx.s3)
	fx.st2 = k.Store(fx.join, fx.tmp, fx.i, fx.s3)
	irtest.Jump(fx.join, fx.head)

	// head.Preds = [entry, join]
	fx.i.Args = []*ir.Value{fx.zero, fx.i2}
	fx.s.Args = []*ir.Value{fx.zero, fx.s3}

	fx.y = k.Load(fx.exit, fx.a, fx.zero, ir.OOBBail)
	fx.r = k.Call(fx.exit, fx.helper, fx.y, nil)
	fx.m = k.Math(fx.exit, ir.MathMin, fx.r, fx.n, fx.s)
	fx.eq = k.Op(fx.exit, ir.OpEq, fx.m, fx.n)
	irtest.Branch(fx.exit, fx.eq, fx.done, fx.tail)

	irtest.Return(fx.done, fx.m)

	fx.tb = k.Op(fx.tail, ir.OpToBool, fx.n)
	fx.nt = k.Op(fx.tail, ir.OpNot, fx.tb)
	irtest.Branch(fx.tail, fx.nt, fx.tc, fx.fail)
	irtest.TailCall(fx.tc, fx.helper, fx.n, nil)
	irtest.Bail(fx.fail, ir.BailRangeError)

	for _, b := range []*irtest.Builder{h, k, p} {
		if err := b.Finalize(); err != nil {
			t.Fatalf("Finalize %s: %v", b.F.Name, err)
		}
	}

	fx.mod = irtest.NewModule(h.F, k.F, p.F)

	return fx
}

// addValue appends v to the end of blk's Insts (or Phis) with a fresh ID,
// keeping NumValues consistent, so a mutation adds exactly one problem.
func (fx *fixture) addValue(blk *ir.Block, v *ir.Value) *ir.Value {
	v.ID = fx.kernel.NumValues
	v.Block = blk
	fx.kernel.NumValues++

	if v.Op == ir.OpPhi {
		blk.Phis = append(blk.Phis, v)
	} else {
		blk.Insts = append(blk.Insts, v)
	}

	return v
}

func mustVerify(t *testing.T, f *ir.Func, mod *ir.Module) {
	t.Helper()

	if err := ir.Verify(f, mod); err != nil {
		t.Fatalf("Verify: %v\n%s", err, ir.Format(f))
	}
}

func mustFinalize(t *testing.T, f *ir.Func) {
	t.Helper()

	if err := ir.Finalize(f); err != nil {
		t.Fatalf("Finalize: %v\n%s", err, ir.Format(f))
	}
}
