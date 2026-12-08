package wasmgen_test

import (
	"bytes"
	"errors"
	"testing"

	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/ir/irtest"
	"github.com/ironpark/qngg/aot/internal/irinterp"
	"github.com/ironpark/qngg/aot/internal/wasmgen"
)

// swapLoop: a, b, c rotate (or swap) on every back edge.
//
//	a, b, c, k := 1, 2, 3, 7
//	for i := 0; i < n; i++ { a, b, c = b, c, a  (or a, b = b, a) ; k stays }
//	return a*100 + b*10 + c + k*1000
func swapLoop(rotate bool) *irtest.Builder {
	b := irtest.New(0, "swap", []ir.Type{ir.Number}, ir.Number)
	entry, head, body, exit := b.Block(), b.Block(), b.Block(), b.Block()

	n := b.Param(entry, 0)
	one, two, three, seven := b.Num(entry, 1), b.Num(entry, 2), b.Num(entry, 3), b.Num(entry, 7)
	zero := b.Num(entry, 0)

	irtest.Jump(entry, head)
	irtest.Jump(body, head)

	a := b.Phi(head, ir.Number)
	bb := b.Phi(head, ir.Number)
	c := b.Phi(head, ir.Number)
	k := b.Phi(head, ir.Number)
	i := b.Phi(head, ir.Number)
	irtest.Branch(head, b.Op(head, ir.OpLt, i, n), body, exit)

	inc := b.Op(body, ir.OpAdd, i, b.Num(body, 1))
	a.Args = []*ir.Value{one, bb}
	k.Args = []*ir.Value{seven, k} // loop-invariant: a self-move on the back edge
	i.Args = []*ir.Value{zero, inc}

	if rotate {
		bb.Args = []*ir.Value{two, c}
		c.Args = []*ir.Value{three, a}
	} else {
		bb.Args = []*ir.Value{two, a}
		c.Args = []*ir.Value{three, c}
	}

	r := b.Op(exit, ir.OpAdd, b.Op(exit, ir.OpMul, a, b.Num(exit, 100)), b.Op(exit, ir.OpMul, bb, b.Num(exit, 10)))
	r = b.Op(exit, ir.OpAdd, r, c)
	irtest.Return(exit, b.Op(exit, ir.OpAdd, r, b.Op(exit, ir.OpMul, k, b.Num(exit, 1000))))

	return b
}

func TestPhiSwapCycles(t *testing.T) {
	t.Parallel()

	for _, rotate := range []bool{false, true} {
		in := instantiate(t, build(t, swapLoop(rotate)))
		seen := map[float64]bool{}

		for n := range 7 {
			seen[in.diff(t, 0, num(float64(n))).res.Num] = true
		}

		if want := map[bool]int{false: 2, true: 3}[rotate]; len(seen) != want {
			t.Fatalf("rotate=%v: %d distinct results %v, want %d", rotate, len(seen), seen, want)
		}
	}
}

// TestCriticalEdgeCopies: the copies of an edge from a two-way branch into
// a merge block with phis run only when that edge is taken.
//
//	b0: x = p0; branch p0 < 0 → b3 [phi x], b1
//	b1: y = x*2; branch y > 10 → b3 [phi y], b2
//	b2: jump b3 [phi 99]
//	b3: r = phi(x, y, 99); return r + phi2
func TestCriticalEdgeCopies(t *testing.T) {
	t.Parallel()

	b := irtest.New(0, "crit", []ir.Type{ir.Number}, ir.Number)
	b0, b1, b2, b3 := b.Block(), b.Block(), b.Block(), b.Block()
	x := b.Param(b0, 0)
	irtest.Branch(b0, b.Op(b0, ir.OpLt, x, b.Num(b0, 0)), b3, b1)
	y := b.Op(b1, ir.OpMul, x, b.Num(b1, 2))
	irtest.Branch(b1, b.Op(b1, ir.OpGt, y, b.Num(b1, 10)), b3, b2)
	irtest.Jump(b2, b3)

	r := b.Phi(b3, ir.Number, x, y, b.Num(b2, 99))
	flag := b.Phi(b3, ir.Bool, b.Bool(b0, true), b.Bool(b1, false), b.Bool(b2, true))
	irtest.Return(b3, b.Op(b3, ir.OpAdd, r, b.Op(b3, ir.OpBoolToNum, flag)))

	in := instantiate(t, build(t, b))
	for _, v := range []float64{-3, 0, 4, 5, 6, 100, nan} {
		in.diff(t, 0, num(v))
	}
}

// TestArrayPhi: return (flag ? a : b) after storing through the merged
// array, and a loop whose array phi alternates between two arrays.
func TestArrayPhi(t *testing.T) {
	t.Parallel()

	// pick(a, b, x): c = x > 0 ? a : b; c[0] = x; return c[1] + c.length
	p := irtest.New(0, "pick", []ir.Type{f64T, f64T, ir.Number}, ir.Number)
	e, tb, fb, m := p.Block(), p.Block(), p.Block(), p.Block()
	a, bArr, x := p.Param(e, 0), p.Param(e, 1), p.Param(e, 2)
	irtest.Branch(e, p.Op(e, ir.OpGt, x, p.Num(e, 0)), tb, fb)
	irtest.Jump(tb, m)
	irtest.Jump(fb, m)

	c := p.Phi(m, f64T, a, bArr)
	p.Store(m, c, p.Num(m, 0), x)
	irtest.Return(m, p.Op(m, ir.OpAdd, p.Load(m, c, p.Num(m, 1), ir.OOBNaN), p.Len(m, c)))

	// alt(a, b, n): u, v := a, b; for i < n { u[i] += 1; u, v = v, u }; return u[0]*10 + v[0]
	q := irtest.New(1, "alt", []ir.Type{f64T, f64T, ir.Number}, ir.Number)
	qe, qh, qb, qx := q.Block(), q.Block(), q.Block(), q.Block()
	qa, qbv, qn := q.Param(qe, 0), q.Param(qe, 1), q.Param(qe, 2)
	zero := q.Num(qe, 0)

	irtest.Jump(qe, qh)
	irtest.Jump(qb, qh)

	u := q.Phi(qh, f64T)
	v := q.Phi(qh, f64T)
	i := q.Phi(qh, ir.Number)
	irtest.Branch(qh, q.Op(qh, ir.OpLt, i, qn), qb, qx)

	old := q.Load(qb, u, i, ir.OOBNaN)
	q.Store(qb, u, i, q.Op(qb, ir.OpAdd, old, q.Num(qb, 1)))
	inc := q.Op(qb, ir.OpAdd, i, q.Num(qb, 1))
	u.Args = []*ir.Value{qa, v}
	v.Args = []*ir.Value{qbv, u}
	i.Args = []*ir.Value{zero, inc}

	r := q.Op(qx, ir.OpMul, q.Load(qx, u, q.Num(qx, 0), ir.OOBNaN), q.Num(qx, 10))
	irtest.Return(qx, q.Op(qx, ir.OpAdd, r, q.Load(qx, v, q.Num(qx, 0), ir.OOBNaN)))

	in := instantiate(t, build(t, p, q))

	for _, xv := range []float64{1, -1, 0, nan} {
		in.diff(t, 0, f64s(10, 20), f64s(30, 40, 50), num(xv))
		in.diff(t, 0, f64s(), f64s(7), num(xv))
	}

	for n := range 6 {
		in.diff(t, 1, f64s(0, 0, 0, 0, 0), f64s(0, 0, 0, 0, 0), num(float64(n)))
	}
}

// nestedLoops builds
//
//	s := 0
//	for i := 0; i < n; i++ {          // b1 header
//	    for j := 0; j < m; j++ {      // b3 header
//	        if j == 3 { break }       // → b9 (inner exit, outer latch path)
//	        if i+j == 5 { continue outer } // → b10 (outer latch) directly
//	        if i*j == 12 { return -s }    // early return from the inner loop
//	        s += i*j + 1
//	    }
//	    s += 100
//	}
//	return s
func nestedLoops() *irtest.Builder {
	b := irtest.New(0, "nest", []ir.Type{ir.Number, ir.Number}, ir.Number)
	blk := make([]*ir.Block, 12)

	for k := range blk {
		blk[k] = b.Block()
	}

	entry, oh, ob, ih, c1, c2, c3, body, iexit, olatch, ret, oexit :=
		blk[0], blk[1], blk[2], blk[3], blk[4], blk[5], blk[6], blk[7], blk[8], blk[9], blk[10], blk[11]

	n, m := b.Param(entry, 0), b.Param(entry, 1)
	zero := b.Num(entry, 0)
	one := b.Num(entry, 1)

	irtest.Jump(entry, oh)
	// outer header preds: entry, olatch
	si := b.Phi(oh, ir.Number)
	i := b.Phi(oh, ir.Number)
	irtest.Branch(oh, b.Op(oh, ir.OpLt, i, n), ob, oexit)

	irtest.Jump(ob, ih)
	// inner header preds: ob, body
	sj := b.Phi(ih, ir.Number)
	j := b.Phi(ih, ir.Number)
	irtest.Branch(ih, b.Op(ih, ir.OpLt, j, m), c1, iexit)

	irtest.Branch(c1, b.Op(c1, ir.OpEq, j, b.Num(c1, 3)), iexit, c2)
	irtest.Branch(c2, b.Op(c2, ir.OpEq, b.Op(c2, ir.OpAdd, i, j), b.Num(c2, 5)), olatch, c3)
	ij := b.Op(c3, ir.OpMul, i, j)
	irtest.Branch(c3, b.Op(c3, ir.OpEq, ij, b.Num(c3, 12)), ret, body)

	s2 := b.Op(body, ir.OpAdd, sj, b.Op(body, ir.OpAdd, ij, one))
	j2 := b.Op(body, ir.OpAdd, j, one)
	irtest.Jump(body, ih)
	sj.Args = []*ir.Value{si, s2}
	j.Args = []*ir.Value{zero, j2}

	// inner exit preds: ih (false), c1 (break)
	irtest.Jump(iexit, olatch)
	se := b.Phi(iexit, ir.Number, sj, sj)
	s3 := b.Op(iexit, ir.OpAdd, se, b.Num(iexit, 100))

	// outer latch preds: c2 (continue outer), iexit
	sl := b.Phi(olatch, ir.Number, sj, s3)
	i2 := b.Op(olatch, ir.OpAdd, i, one)
	irtest.Jump(olatch, oh)
	si.Args = []*ir.Value{zero, sl}
	i.Args = []*ir.Value{zero, i2}

	irtest.Return(ret, b.Op(ret, ir.OpNeg, sj))
	irtest.Return(oexit, si)

	return b
}

func TestNestedLoopsMultipleExits(t *testing.T) {
	t.Parallel()

	in := instantiate(t, build(t, nestedLoops()))

	for n := range 7 {
		for _, m := range []float64{0, 1, 2, 3, 5, 8} {
			in.diff(t, 0, num(float64(n)), num(m))
		}
	}
}

// TestLoopHeaderShapes: a loop header that is a merge node (two forward
// preds), a self loop, and a loop entered by a single forward edge from a
// branch (inlined in an if arm).
func TestLoopHeaderShapes(t *testing.T) {
	t.Parallel()

	// merge(x): s = x < 0 ? -x : x*2; while s > 1 { s = s/2 - 0.25 }; return s
	b := irtest.New(0, "mergehead", []ir.Type{ir.Number}, ir.Number)
	e, l, r, h, bd, x := b.Block(), b.Block(), b.Block(), b.Block(), b.Block(), b.Block()
	p := b.Param(e, 0)
	irtest.Branch(e, b.Op(e, ir.OpLt, p, b.Num(e, 0)), l, r)
	nl := b.Op(l, ir.OpNeg, p)
	irtest.Jump(l, h)
	nr := b.Op(r, ir.OpMul, p, b.Num(r, 2))
	irtest.Jump(r, h)
	irtest.Jump(bd, h)

	s := b.Phi(h, ir.Number)
	irtest.Branch(h, b.Op(h, ir.OpGt, s, b.Num(h, 1)), bd, x)
	s2 := b.Op(bd, ir.OpSub, b.Op(bd, ir.OpDiv, s, b.Num(bd, 2)), b.Num(bd, 0.25))
	s.Args = []*ir.Value{nl, nr, s2}
	irtest.Return(x, s)

	// self(x): a single-block loop: do { x = x*3 % 1000; k++ } while (x > 7 && k < 50); return x + k
	c := irtest.New(1, "selfloop", []ir.Type{ir.Number}, ir.Number)
	ce, cl, cx := c.Block(), c.Block(), c.Block()
	cp := c.Param(ce, 0)
	cz := c.Num(ce, 0)
	irtest.Jump(ce, cl)

	xv := c.Phi(cl, ir.Number)
	k := c.Phi(cl, ir.Number)
	x2 := c.Op(cl, ir.OpMod, c.Op(cl, ir.OpMul, xv, c.Num(cl, 3)), c.Num(cl, 1000))
	k2 := c.Op(cl, ir.OpAdd, k, c.Num(cl, 1))
	more := c.Op(cl, ir.OpAnd, c.Op(cl, ir.OpBoolToNum, c.Op(cl, ir.OpGt, x2, c.Num(cl, 7))),
		c.Op(cl, ir.OpBoolToNum, c.Op(cl, ir.OpLt, k2, c.Num(cl, 50))))
	irtest.Branch(cl, c.Op(cl, ir.OpToBool, more), cl, cx)
	xv.Args = []*ir.Value{cp, x2}
	k.Args = []*ir.Value{cz, k2}
	irtest.Return(cx, c.Op(cx, ir.OpAdd, x2, k2))

	// armloop(x, n): if x > 0 { for i < n { x = x + i } return x } else { return -1 }
	d := irtest.New(2, "armloop", []ir.Type{ir.Number, ir.Number}, ir.Number)
	de, dh, db, dx, dn := d.Block(), d.Block(), d.Block(), d.Block(), d.Block()
	dp, dnv := d.Param(de, 0), d.Param(de, 1)
	dz := d.Num(de, 0)
	irtest.Branch(de, d.Op(de, ir.OpGt, dp, dz), dh, dn)
	irtest.Jump(db, dh)

	dxv := d.Phi(dh, ir.Number)
	di := d.Phi(dh, ir.Number)
	irtest.Branch(dh, d.Op(dh, ir.OpLt, di, dnv), db, dx)
	dx2 := d.Op(db, ir.OpAdd, dxv, di)
	di2 := d.Op(db, ir.OpAdd, di, d.Num(db, 1))
	dxv.Args = []*ir.Value{dp, dx2}
	di.Args = []*ir.Value{dz, di2}
	irtest.Return(dx, dxv)
	irtest.Return(dn, d.Num(dn, -1))

	in := instantiate(t, build(t, b, c, d))

	for _, v := range []float64{-9, -1, 0, 0.5, 3, 17, 1e6, nan, inf} {
		if v != inf { // inf/2 - 0.25 > 1 forever
			in.diff(t, 0, num(v))
		}

		in.diff(t, 1, num(v))
		in.diff(t, 2, num(v), num(4))
	}
}

// TestUndefAndBoolResults: functions returning undefined and booleans,
// ignored parameters, and calls that skip them.
func TestUndefAndBoolResults(t *testing.T) {
	t.Parallel()

	// f0(a, _, x): a[0] = x; return undefined
	f0 := irtest.New(0, "set", []ir.Type{f64T, ir.Ignored, ir.Number}, ir.Undef)
	e0 := f0.Block()
	f0.Undef(e0)
	f0.Store(e0, f0.Param(e0, 0), f0.Num(e0, 0), f0.Param(e0, 2))
	irtest.Return(e0, nil)

	// f1(x, a): f0(a, _, x*2); return a[0] > 3
	f1 := irtest.New(1, "gt", []ir.Type{ir.Number, f64T}, ir.Bool)
	e1 := f1.Block()
	x1, a1 := f1.Param(e1, 0), f1.Param(e1, 1)
	f1.Call(e1, f0.F, a1, nil, f1.Op(e1, ir.OpMul, x1, f1.Num(e1, 2)))
	irtest.Return(e1, f1.Op(e1, ir.OpGt, f1.Load(e1, a1, f1.Num(e1, 0), ir.OOBNaN), f1.Num(e1, 3)))

	// f2(x, a): tail call f0 (an Undef tail call)
	f2 := irtest.New(2, "tail", []ir.Type{ir.Number, f64T}, ir.Undef)
	e2 := f2.Block()
	irtest.TailCall(e2, f0.F, f2.Param(e2, 1), nil, f2.Param(e2, 0))

	in := instantiate(t, build(t, f0, f1, f2))

	for _, v := range []float64{1, 2, 5, nan} {
		in.diff(t, 0, f64s(9), num(0), num(v))
		in.diff(t, 1, num(v), f64s(0, 1))
		in.diff(t, 1, num(v), f64s())
		in.diff(t, 2, num(v), f64s(4))
	}
}

// TestBails: TermBail sets $bail; an OOBBail load bails with
// BailOutOfBounds after earlier stores happened.
func TestBails(t *testing.T) {
	t.Parallel()

	// f0(a, x): a[0] = 1; if x > 0 bail TDZ; return a[x] (OOBBail)
	b := irtest.New(0, "bail", []ir.Type{f64T, ir.Number}, ir.Number)
	e, bb, ok := b.Block(), b.Block(), b.Block()
	a, x := b.Param(e, 0), b.Param(e, 1)
	b.Store(e, a, b.Num(e, 0), b.Num(e, 1))
	irtest.Branch(e, b.Op(e, ir.OpGt, x, b.Num(e, 10)), bb, ok)
	irtest.Bail(bb, ir.BailTDZ)
	irtest.Return(ok, b.Load(ok, a, x, ir.OOBBail))

	in := instantiate(t, build(t, b))

	wantBail := map[float64]ir.BailCode{11: ir.BailTDZ, 2: ir.BailOutOfBounds, -1: ir.BailOutOfBounds, 0.5: ir.BailOutOfBounds}
	for _, xv := range []float64{0, 1, 2, 11, -1, 0.5, negZero, nan} {
		got := in.diff(t, 0, f64s(5, 6), num(xv))
		if code, ok := wantBail[xv]; ok && (got.kind != outBail || got.bail != code) {
			t.Fatalf("x=%v: %v, want bail %d", xv, got, code)
		}
	}

	// After a bail, the next call starts clean.
	if got := in.diff(t, 0, f64s(5, 6), num(1)); got.kind != outResult || got.res.Num != 6 {
		t.Fatalf("after bail: %v", got)
	}
}

// TestRecursion: non-tail recursion (fib), deep self tail recursion and
// deep mutual tail recursion in O(1) stack.
func TestRecursion(t *testing.T) {
	t.Parallel()

	// fib(n) = n < 2 ? n : fib(n-1) + fib(n-2)
	fib := irtest.New(0, "fib", []ir.Type{ir.Number}, ir.Number)
	fe, fr, fb := fib.Block(), fib.Block(), fib.Block()
	n := fib.Param(fe, 0)
	irtest.Branch(fe, fib.Op(fe, ir.OpLt, n, fib.Num(fe, 2)), fr, fb)
	irtest.Return(fr, n)
	a := fib.Call(fb, fib.F, fib.Op(fb, ir.OpSub, n, fib.Num(fb, 1)))
	c := fib.Call(fb, fib.F, fib.Op(fb, ir.OpSub, n, fib.Num(fb, 2)))
	irtest.Return(fb, fib.Op(fb, ir.OpAdd, a, c))

	// sum(n, acc) = n <= 0 ? acc : sum(n-1, acc+n)   (self tail call)
	sum := irtest.New(1, "sum", []ir.Type{ir.Number, ir.Number}, ir.Number)
	se, sr, sb := sum.Block(), sum.Block(), sum.Block()
	sn, sacc := sum.Param(se, 0), sum.Param(se, 1)
	irtest.Branch(se, sum.Op(se, ir.OpLe, sn, sum.Num(se, 0)), sr, sb)
	irtest.Return(sr, sacc)
	// Arguments swapped through the parallel copy: (n-1, acc+n).
	irtest.TailCall(sb, sum.F, sum.Op(sb, ir.OpSub, sn, sum.Num(sb, 1)), sum.Op(sb, ir.OpAdd, sacc, sn))

	// even(n) = n == 0 ? true : odd(n-1); odd(n) = n == 0 ? false : even(n-1)
	even := irtest.New(2, "even", []ir.Type{ir.Number}, ir.Bool)
	odd := irtest.New(3, "odd", []ir.Type{ir.Number}, ir.Bool)

	for k, fb := range []*irtest.Builder{even, odd} {
		other := []*irtest.Builder{odd, even}[k]
		e, z, nz := fb.Block(), fb.Block(), fb.Block()
		p := fb.Param(e, 0)
		irtest.Branch(e, fb.Op(e, ir.OpEq, p, fb.Num(e, 0)), z, nz)
		irtest.Return(z, fb.Bool(z, k == 0))
		irtest.TailCall(nz, other.F, fb.Op(nz, ir.OpSub, p, fb.Num(nz, 1)))
	}

	// swap(a, b, n): n == 0 ? a - b : swap(b, a, n-1)  (a swap cycle in the tail copy)
	sw := irtest.New(4, "swapargs", []ir.Type{ir.Number, ir.Number, ir.Number}, ir.Number)
	we, wr, wb := sw.Block(), sw.Block(), sw.Block()
	wa, wbv, wn := sw.Param(we, 0), sw.Param(we, 1), sw.Param(we, 2)
	irtest.Branch(we, sw.Op(we, ir.OpEq, wn, sw.Num(we, 0)), wr, wb)
	irtest.Return(wr, sw.Op(wr, ir.OpSub, wa, wbv))
	irtest.TailCall(wb, sw.F, wbv, wa, sw.Op(wb, ir.OpSub, wn, sw.Num(wb, 1)))

	mod := build(t, fib, sum, even, odd, sw)
	in := instantiate(t, mod)

	for k := range 20 {
		in.diff(t, 0, num(float64(k)))
	}

	big := irinterp.Limits{MaxSteps: 50_000_000, MaxDepth: 100}

	if got := in.diffLimits(t, big, 1, num(1e6), num(0)); got.res.Num != 500000500000 {
		t.Fatalf("sum(1e6) = %v", got)
	}

	for _, k := range []float64{0, 1, 7, 1e6, 1e6 + 1} {
		got := in.diffLimits(t, big, 2, num(k))
		if got.kind != outResult || got.res.Bool != (int(k)%2 == 0) {
			t.Fatalf("even(%v) = %v", k, got)
		}
	}

	for _, k := range []float64{0, 1, 2, 3, 1e6 + 1} {
		in.diffLimits(t, big, 4, num(3), num(5), num(k))
	}

	// return_call only for the non-allocating mutual recursion; self tail
	// calls are loops (checkShape counts those).
	for f, s := range checkShape(t, mod, in.out.Wasm) {
		if want := []int{0, 0, 1, 1, 0}[f]; s.returnCalls != want {
			t.Fatalf("f%d: %d return_call, want %d", f, s.returnCalls, want)
		}
	}
}

// TestTailCallLowering: a tail call is return_call only when the callee
// does not allocate, directly or through calls and tail calls of its own
// (see docs/aot.md); otherwise it is call + return.
func TestTailCallLowering(t *testing.T) {
	t.Parallel()

	// f0(n) = new Float64Array(4)[0] + n (allocates)
	alloc := irtest.New(0, "alloc", []ir.Type{ir.Number}, ir.Number)
	ae := alloc.Block()
	an := alloc.Param(ae, 0)
	arr := alloc.NewArray(ae, ir.ElemFloat64, alloc.Num(ae, 4))
	irtest.Return(ae, alloc.Op(ae, ir.OpAdd, alloc.Load(ae, arr, alloc.Num(ae, 0), ir.OOBBail), an))

	// f3(n) = n + 1 (pure)
	pure := irtest.New(3, "pure", []ir.Type{ir.Number}, ir.Number)
	pe := pure.Block()
	irtest.Return(pe, pure.Op(pe, ir.OpAdd, pure.Param(pe, 0), pure.Num(pe, 1)))

	tail := func(index int, name string, callee *irtest.Builder) *irtest.Builder {
		b := irtest.New(index, name, []ir.Type{ir.Number}, ir.Number)
		e := b.Block()
		irtest.TailCall(e, callee.F, b.Op(e, ir.OpMul, b.Param(e, 0), b.Num(e, 2)))

		return b
	}

	toAlloc := tail(1, "toAlloc", alloc)   // f1 → f0
	viaTail := tail(2, "viaTail", toAlloc) // f2 → f1 → f0
	toPure := tail(4, "toPure", pure)      // f4 → f3

	mod := build(t, alloc, toAlloc, viaTail, pure, toPure)
	in := instantiate(t, mod)

	for f := range mod.Funcs {
		in.diff(t, f, num(5))
	}

	for f, s := range checkShape(t, mod, in.out.Wasm) {
		want := [][2]int{{0, 1}, {0, 1}, {0, 1}, {0, 0}, {1, 0}}[f] // return_call, call
		if got := [2]int{s.returnCalls, s.calls}; got != want {
			t.Fatalf("f%d: (return_call, call) = %v, want %v", f, got, want)
		}
	}
}

// TestHarnessVerdicts pins the harness's classification: Wasm stack
// exhaustion is a resource limit, and no oracle outcome excuses a trap.
func TestHarnessVerdicts(t *testing.T) {
	t.Parallel()

	// f(n) = n <= 0 ? 0 : f(n-1) + 1 (not a tail call)
	b := irtest.New(0, "deep", []ir.Type{ir.Number}, ir.Number)
	e, z, r := b.Block(), b.Block(), b.Block()
	n := b.Param(e, 0)
	irtest.Branch(e, b.Op(e, ir.OpLe, n, b.Num(e, 0)), z, r)
	irtest.Return(z, b.Num(z, 0))
	rec := b.Call(r, b.F, b.Op(r, ir.OpSub, n, b.Num(r, 1)))
	irtest.Return(r, b.Op(r, ir.OpAdd, rec, b.Num(r, 1)))

	in := instantiate(t, build(t, b))
	if got := in.call(t, 0, []arg{num(1e8)}); got.kind != outLimit {
		t.Fatalf("deep recursion: %v, want a resource limit", got)
	}

	trap := outcome{kind: outTrap, err: errors.New("unreachable")}
	for _, want := range []outcome{
		{kind: outResult},
		{kind: outBail, bail: ir.BailOutOfBounds},
		{kind: outBail, bail: ir.BailMemoryLimit},
	} {
		if verdict(want, trap) == "" {
			t.Fatalf("oracle %v accepts a trap", want)
		}
	}
}

func TestIrreducibleIsAnError(t *testing.T) {
	t.Parallel()

	// b0 → b1 | b2; b1 → b2 | b3; b2 → b1 | b3: a cycle with two entries.
	b := irtest.New(0, "irr", []ir.Type{ir.Number}, ir.Number)
	b0, b1, b2, b3 := b.Block(), b.Block(), b.Block(), b.Block()
	x := b.Param(b0, 0)
	c := b.Op(b0, ir.OpLt, x, b.Num(b0, 0))
	irtest.Branch(b0, c, b1, b2)
	irtest.Branch(b1, c, b2, b3)
	irtest.Branch(b2, c, b1, b3)
	irtest.Return(b3, x)

	mod := build(t, b)

	_, err := wasmgen.Emit(mod)
	if !errors.Is(err, ir.ErrIrreducible) {
		t.Fatalf("Emit = %v, want ir.ErrIrreducible", err)
	}
}

// TestMalformedInputErrors: Emit reports bad modules instead of panicking.
func TestMalformedInputErrors(t *testing.T) {
	t.Parallel()

	ok := func() *ir.Func {
		b := irtest.New(0, "ok", []ir.Type{ir.Number}, ir.Number)
		e := b.Block()
		irtest.Return(e, b.Param(e, 0))

		if err := b.Finalize(); err != nil {
			t.Fatal(err)
		}

		return b.F
	}

	unfinalized := irtest.New(0, "raw", []ir.Type{ir.Number}, ir.Number)
	e := unfinalized.Block()
	irtest.Return(e, unfinalized.Op(e, ir.OpAdd, unfinalized.Param(e, 0), nil))

	wrongIndex := ok()
	wrongIndex.Index = 3

	badCall := irtest.New(0, "call", []ir.Type{ir.Number}, ir.Number)
	ce := badCall.Block()
	v := badCall.Add(ce, ir.OpCall, ir.Number, badCall.Param(ce, 0))
	v.Aux = 9
	irtest.Return(ce, v)
	_ = badCall.Finalize()

	cases := map[string]*ir.Module{
		"nil module":  nil,
		"nil func":    {Funcs: []*ir.Func{nil}},
		"wrong index": {Funcs: []*ir.Func{wrongIndex}},
		"nil operand": {Funcs: []*ir.Func{unfinalized.F}},
		"bad callee":  {Funcs: []*ir.Func{badCall.F}},
	}

	for name, mod := range cases {
		if out, err := wasmgen.Emit(mod); err == nil {
			t.Errorf("%s: Emit succeeded (%d bytes)", name, len(out.Wasm))
		}
	}

	// The empty module emits, validates and instantiates (checkABI).
	if in := instantiate(t, &ir.Module{}); in.heapTop() != wasmgen.HeapBase {
		t.Errorf("empty module: $heap = %d", in.heapTop())
	}
}

// TestDeterministic: the same IR, built twice, emits identical bytes.
func TestDeterministic(t *testing.T) {
	t.Parallel()

	mk := func() *ir.Module {
		return build(t, nestedLoops())
	}

	out1, err1 := wasmgen.Emit(mk())
	out2, err2 := wasmgen.Emit(mk())

	if err1 != nil || err2 != nil {
		t.Fatal(err1, err2)
	}

	if !bytes.Equal(out1.Wasm, out2.Wasm) {
		t.Fatal("two emissions of the same IR differ")
	}

	for range 5 {
		out, err := wasmgen.Emit(mk())
		if err != nil || !bytes.Equal(out.Wasm, out1.Wasm) {
			t.Fatal("emission is not deterministic")
		}
	}
}

// TestLocalLimit: a function at the engine's local limit (parameters plus
// declared locals) compiles; one local more is an Emit error, not a
// module Wasmtime rejects.
func TestLocalLimit(t *testing.T) {
	t.Parallel()

	chain := func(n int) *ir.Module {
		b := irtest.New(0, "chain", []ir.Type{ir.Number}, ir.Number)
		e := b.Block()
		v := b.Param(e, 0)

		for range n {
			v = b.Op(e, ir.OpMul, v, b.Num(e, 1))
		}

		irtest.Return(e, v)

		return build(t, b)
	}

	// 1 parameter + n value locals + 4 scratch locals.
	in := instantiate(t, chain(50000-5))
	in.diff(t, 0, num(3))

	if _, err := wasmgen.Emit(chain(50000 - 4)); err == nil {
		t.Fatal("Emit accepted a function over the local limit")
	}
}
