package wasmgen_test

import (
	"testing"

	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/ir/irtest"
	"github.com/ironpark/qngg/aot/internal/irinterp"
	"github.com/ironpark/qngg/aot/internal/wasmgen"
)

var allElems = []ir.Elem{
	ir.ElemInt8, ir.ElemUint8, ir.ElemUint8Clamped, ir.ElemInt16, ir.ElemUint16,
	ir.ElemInt32, ir.ElemUint32, ir.ElemFloat32, ir.ElemFloat64,
}

// TestElementConversions stores every tricky number into every element
// kind and reads it back, through a dynamic and a constant index, with
// neighbours checked for clobbering.
func TestElementConversions(t *testing.T) {
	t.Parallel()

	for _, el := range allElems {
		t.Run(el.CtorName(), func(t *testing.T) {
			t.Parallel()

			// f0(x, i): a = new E(4); a[i] = x; a[2] = x; return a[i]*1e6 + a[2] + a[1] + a[3] + a.length
			b := irtest.New(0, "conv", []ir.Type{ir.Number, ir.Number}, ir.Number)
			e := b.Block()
			x, i := b.Param(e, 0), b.Param(e, 1)
			a := b.NewArray(e, el, b.Num(e, 4))
			b.Store(e, a, i, x)
			b.Store(e, a, b.Num(e, 2), x)
			r := b.Op(e, ir.OpMul, b.Load(e, a, i, ir.OOBNaN), b.Num(e, 1e6))
			r = b.Op(e, ir.OpAdd, r, b.Load(e, a, b.Num(e, 2), ir.OOBNaN))
			r = b.Op(e, ir.OpAdd, r, b.Load(e, a, b.Num(e, 1), ir.OOBNaN))
			r = b.Op(e, ir.OpAdd, r, b.Load(e, a, b.Num(e, 3), ir.OOBNaN))
			irtest.Return(e, b.Op(e, ir.OpAdd, r, b.Len(e, a)))

			// f1(x): a = new E(1); a[0] = x; return a[0]   (the exact element value)
			c := irtest.New(1, "exact", []ir.Type{ir.Number}, ir.Number)
			ce := c.Block()
			ca := c.NewArray(ce, el, c.Num(ce, 1))
			c.Store(ce, ca, c.Num(ce, 0), c.Param(ce, 0))
			irtest.Return(ce, c.Load(ce, ca, c.Num(ce, 0), ir.OOBBail))

			in := instantiate(t, build(t, b, c))

			extra := []float64{-128, 127, 128, -129, 255, 256, -32768, 32767, 65535, 65536, 0.4, 0.6, 1.5, 2.5, 3.4e38, 3.5e38, 1e-46}
			for _, xv := range append(append([]float64{}, tricky...), extra...) {
				in.diff(t, 1, num(xv))

				for _, iv := range []float64{0, 1, 3, negZero} {
					in.diff(t, 0, num(xv), num(iv))
				}
			}
		})
	}
}

// TestIndexValidity: non-integer, negative, -0, huge and wrapped indexes
// on a Float64Array parameter, for loads (OOBNaN and OOBBail) and stores.
func TestIndexValidity(t *testing.T) {
	t.Parallel()

	// f0(a, i, x): a[i] = x; return a[i] (OOBNaN) + 0 ... as NaN-or-value
	b := irtest.New(0, "idx", []ir.Type{f64T, ir.Number, ir.Number}, ir.Number)
	e := b.Block()
	a, i, x := b.Param(e, 0), b.Param(e, 1), b.Param(e, 2)
	b.Store(e, a, i, x)
	irtest.Return(e, b.Op(e, ir.OpAdd, b.Load(e, a, i, ir.OOBNaN), b.Num(e, 0)))

	// f1(a, i): return a[i] (OOBBail)
	c := irtest.New(1, "bail", []ir.Type{f64T, ir.Number}, ir.Number)
	ce := c.Block()
	irtest.Return(ce, c.Load(ce, c.Param(ce, 0), c.Param(ce, 1), ir.OOBBail))

	in := instantiate(t, build(t, b, c))

	idx := []float64{0, negZero, 1, 2, 3, 4, -1, 0.5, -0.5, 1.5, 2.9999999999999996, nan, inf, -inf,
		1 << 31, 1 << 32, 1<<32 + 1, 1<<32 + 2, -(1 << 32), 1e300}
	for _, iv := range idx {
		got := in.diff(t, 0, f64s(10, 20, 30), num(iv), num(7))

		valid := iv == 0 || iv == 1 || iv == 2
		if valid != (got.res.Num == 7) {
			t.Fatalf("index %v: %v", iv, got)
		}

		got = in.diff(t, 1, f64s(10, 20, 30), num(iv))
		if valid != (got.kind == outResult) {
			t.Fatalf("index %v (bail mode): %v", iv, got)
		}
	}
}

// TestNaNIndex: a NaN index bails with BailOutOfBounds on a store and on
// a load in either OOB mode (QuickJS-NG treats NaN as the property key
// "NaN"); every other invalid index keeps its NaN/no-op behavior. The
// dead load must still run, and a constant NaN index bails too.
func TestNaNIndex(t *testing.T) {
	t.Parallel()

	var bs []*irtest.Builder

	fn := func(name string, body func(b *irtest.Builder, e *ir.Block, a, i *ir.Value) *ir.Value) {
		b := irtest.New(len(bs), name, []ir.Type{f64T, ir.Number}, ir.Number)
		e := b.Block()
		irtest.Return(e, body(b, e, b.Param(e, 0), b.Param(e, 1)))
		bs = append(bs, b)
	}

	one := func(b *irtest.Builder, e *ir.Block) *ir.Value { return b.Num(e, 1) }

	// f0: a[i] = 5; return 1
	fn("store", func(b *irtest.Builder, e *ir.Block, a, i *ir.Value) *ir.Value {
		b.Store(e, a, i, b.Num(e, 5))

		return one(b, e)
	})
	// f1: return a[i] (OOBNaN) + 0
	fn("loadNaN", func(b *irtest.Builder, e *ir.Block, a, i *ir.Value) *ir.Value {
		return b.Op(e, ir.OpAdd, b.Load(e, a, i, ir.OOBNaN), b.Num(e, 0))
	})
	// f2: a[i] (OOBNaN, unused); return 1
	fn("deadLoad", func(b *irtest.Builder, e *ir.Block, a, i *ir.Value) *ir.Value {
		b.Load(e, a, i, ir.OOBNaN)

		return one(b, e)
	})
	// f3: return a[i] (OOBBail)
	fn("loadBail", func(b *irtest.Builder, e *ir.Block, a, i *ir.Value) *ir.Value {
		return b.Load(e, a, i, ir.OOBBail)
	})
	// f4: a[NaN] = i; return 1
	fn("constStore", func(b *irtest.Builder, e *ir.Block, a, i *ir.Value) *ir.Value {
		b.Store(e, a, b.Num(e, nan), i)

		return one(b, e)
	})
	// f5: a[NaN] (OOBNaN, unused); return 1
	fn("constLoad", func(b *irtest.Builder, e *ir.Block, a, _ *ir.Value) *ir.Value {
		b.Load(e, a, b.Num(e, nan), ir.OOBNaN)

		return one(b, e)
	})

	in := instantiate(t, build(t, bs...))

	for f := range bs {
		got := in.diff(t, f, f64s(10, 20, 30), num(nan))
		if got.kind != outBail || got.bail != ir.BailOutOfBounds {
			t.Fatalf("f%d(NaN index): %v, want BailOutOfBounds", f, got)
		}
	}

	for _, iv := range []float64{3, -1, 1.5, inf, -inf, 1 << 32} {
		for f, want := range []float64{1, nan, 1} {
			if got := in.diff(t, f, f64s(10, 20, 30), num(iv)); got.kind != outResult || !sameNumber(got.res.Num, want) {
				t.Fatalf("f%d(index %v): %v, want %v", f, iv, got, want)
			}
		}
	}
}

// TestNewArrayLengths: ToIndex and the length limits of every element
// kind, including counts that overflow 32-bit byte arithmetic.
func TestNewArrayLengths(t *testing.T) {
	t.Parallel()

	lengths := []float64{0, negZero, 3, 3.7, -0.5, -0.9999, -1, nan, inf, -inf, 1 << 20,
		536870911, 536870912, 536870913, 268435455, 268435456, 1<<31 - 1, 1 << 31, 1 << 32, 1<<32 + 1, 1e300}

	for _, el := range allElems {
		// f(n): a = new E(n); a[0] = 5; return a.length + a[0] (OOBNaN)
		b := irtest.New(0, "len", []ir.Type{ir.Number}, ir.Number)
		e := b.Block()
		a := b.NewArray(e, el, b.Param(e, 0))
		b.Store(e, a, b.Num(e, 0), b.Num(e, 5))
		irtest.Return(e, b.Op(e, ir.OpAdd, b.Len(e, a), b.Load(e, a, b.Num(e, 0), ir.OOBNaN)))

		in := instantiateLimit(t, build(t, b), 64<<20)

		for _, n := range lengths {
			got := in.diff(t, 0, num(n))
			if n > float64(el.MaxElems()) && (got.kind != outBail || got.bail != ir.BailRangeError) {
				t.Fatalf("new %s(%v): %v, want RangeError", el.CtorName(), n, got)
			}

			// A failed allocation never advances the arena.
			if got.kind == outBail && in.heapTop() != wasmgen.HeapBase {
				t.Fatalf("new %s(%v) bailed with $heap = %d", el.CtorName(), n, in.heapTop())
			}
		}
	}
}

// TestMemoryLimit: an allocation the Store.Limiter refuses bails with
// BailMemoryLimit, leaving $heap unchanged, and the instance stays usable.
func TestMemoryLimit(t *testing.T) {
	t.Parallel()

	b := irtest.New(0, "big", []ir.Type{ir.Number}, ir.Number)
	e := b.Block()
	a := b.NewArray(e, ir.ElemFloat64, b.Param(e, 0))
	b.Store(e, a, b.Num(e, 0), b.Num(e, 1))
	irtest.Return(e, b.Len(e, a))

	in := instantiateLimit(t, build(t, b), 1<<20)

	for _, n := range []float64{1 << 18, 1 << 17, 268435455} {
		got := in.call(t, 0, nums(n))
		if got.kind != outBail || got.bail != ir.BailMemoryLimit {
			t.Fatalf("new Float64Array(%v) under a 1 MiB limit: %v", n, got)
		}

		if in.heapTop() != wasmgen.HeapBase {
			t.Fatalf("$heap = %d after a refused allocation", in.heapTop())
		}
	}

	if got := in.diff(t, 0, num(1000)); got.res.Num != 1000 {
		t.Fatalf("after the limit: %v", got)
	}
}

// loopAlloc(n): s = 0; for i < n { a = new Float64Array(1024); a[i % 1024] = i; s += a[i % 1024] + a.length }; return s
func loopAlloc(index int, viaCall *ir.Func) *irtest.Builder {
	b := irtest.New(index, "loopAlloc", []ir.Type{ir.Number}, ir.Number)
	e, h, body, x := b.Block(), b.Block(), b.Block(), b.Block()
	n := b.Param(e, 0)
	zero := b.Num(e, 0)
	irtest.Jump(e, h)
	irtest.Jump(body, h)

	s := b.Phi(h, ir.Number)
	i := b.Phi(h, ir.Number)
	irtest.Branch(h, b.Op(h, ir.OpLt, i, n), body, x)

	var add *ir.Value

	if viaCall != nil {
		add = b.Call(body, viaCall, i)
	} else {
		a := b.NewArray(body, ir.ElemFloat64, b.Num(body, 1024))
		k := b.Op(body, ir.OpMod, i, b.Num(body, 1024))
		b.Store(body, a, k, i)
		add = b.Op(body, ir.OpAdd, b.Load(body, a, k, ir.OOBNaN), b.Len(body, a))
	}

	s.Args = []*ir.Value{zero, b.Op(body, ir.OpAdd, s, add)}
	i.Args = []*ir.Value{zero, b.Op(body, ir.OpAdd, i, b.Num(body, 1))}
	irtest.Return(x, s)

	return b
}

// scratch(i): a = new Float64Array(1024); a[5] = i; return a[5]
func scratchAlloc(index int) *irtest.Builder {
	b := irtest.New(index, "scratch", []ir.Type{ir.Number}, ir.Number)
	e := b.Block()
	a := b.NewArray(e, ir.ElemFloat64, b.Num(e, 1024))
	b.Store(e, a, b.Num(e, 5), b.Param(e, 0))
	irtest.Return(e, b.Load(e, a, b.Num(e, 5), ir.OOBBail))

	return b
}

// TestLoopArenaBounded: a loop allocating an 8 KiB array 20000 times, or
// calling a function that does, stays within one page above HeapBase.
func TestLoopArenaBounded(t *testing.T) {
	t.Parallel()

	big := irinterp.Limits{MaxSteps: 50_000_000, MaxArenaBytes: 1 << 30}

	sc := scratchAlloc(0)
	mod := build(t, sc, loopAlloc(1, nil), loopAlloc(2, sc.F))
	in := instantiateLimit(t, mod, 64<<20)

	for _, fn := range []int{1, 2} {
		got := in.diffLimits(t, big, fn, num(20000))
		if got.kind != outResult {
			t.Fatalf("f%d: %v", fn, got)
		}

		if pages := in.mem.Size(in.store); pages > 1 {
			t.Fatalf("f%d: memory grew to %d pages", fn, pages)
		}

		if top := in.heapTop(); top > wasmgen.HeapBase+wasmgen.PageBytes {
			t.Fatalf("f%d: $heap = %d after the loop", fn, top)
		}
	}
}

// TestSelfTailArena: a self-tail-recursive function that allocates per
// call reuses the arena when the array does not flow into the next call,
// and keeps it when it does.
func TestSelfTailArena(t *testing.T) {
	t.Parallel()

	// f(n, acc) { a = new F64(1024); a[0] = n; if n <= 0 return acc; return f(n-1, acc + a[0]) }
	b := irtest.New(0, "tailAlloc", []ir.Type{ir.Number, ir.Number}, ir.Number)
	e, r, c := b.Block(), b.Block(), b.Block()
	n, acc := b.Param(e, 0), b.Param(e, 1)
	a := b.NewArray(e, ir.ElemFloat64, b.Num(e, 1024))
	b.Store(e, a, b.Num(e, 0), n)
	irtest.Branch(e, b.Op(e, ir.OpLe, n, b.Num(e, 0)), r, c)
	irtest.Return(r, acc)
	irtest.TailCall(c, b.F, b.Op(c, ir.OpSub, n, b.Num(c, 1)),
		b.Op(c, ir.OpAdd, acc, b.Load(c, a, b.Num(c, 0), ir.OOBNaN)))

	// g(p, n) { q = new F64(2); q[0] = p[0] + 1; if n <= 0 return q[0] + p.length; return g(q, n-1) }
	g := irtest.New(1, "tailPass", []ir.Type{f64T, ir.Number}, ir.Number)
	ge, gr, gc := g.Block(), g.Block(), g.Block()
	p, gn := g.Param(ge, 0), g.Param(ge, 1)
	q := g.NewArray(ge, ir.ElemFloat64, g.Num(ge, 2))
	g.Store(ge, q, g.Num(ge, 0), g.Op(ge, ir.OpAdd, g.Load(ge, p, g.Num(ge, 0), ir.OOBNaN), g.Num(ge, 1)))
	irtest.Branch(ge, g.Op(ge, ir.OpLe, gn, g.Num(ge, 0)), gr, gc)
	irtest.Return(gr, g.Op(gr, ir.OpAdd, g.Load(gr, q, g.Num(gr, 0), ir.OOBNaN), g.Len(gr, p)))
	irtest.TailCall(gc, g.F, q, g.Op(gc, ir.OpSub, gn, g.Num(gc, 1)))

	in := instantiateLimit(t, build(t, b, g), 64<<20)
	big := irinterp.Limits{MaxSteps: 50_000_000, MaxArenaBytes: 1 << 30}

	if got := in.diffLimits(t, big, 0, num(20000), num(0)); got.res.Num != 200010000 {
		t.Fatalf("tailAlloc: %v", got)
	}

	if pages := in.mem.Size(in.store); pages > 1 {
		t.Fatalf("tailAlloc grew memory to %d pages", pages)
	}

	if got := in.diffLimits(t, big, 1, f64s(1), num(500)); got.res.Num != 504 {
		t.Fatalf("tailPass: %v", got)
	}
}

// TestEscapingArrays: arrays allocated inside a loop that escape through a
// header phi, a phi after the loop, or a direct use after a break keep
// their contents (no arena reset), next to a non-escaping allocation in
// the same loop.
func TestEscapingArrays(t *testing.T) {
	t.Parallel()

	// f0(n): last = new F64(2); for i < n { a = new F64(2); a[0] = last[0] + 1; a[1] = last[1] + i;
	//        tmp = new F64(8); tmp[1] = i; last = a }; return last[0]*1000 + last[1]
	// An arena reset at the header would place the next a over last and
	// zero it before last is read.
	b := irtest.New(0, "viaHeaderPhi", []ir.Type{ir.Number}, ir.Number)
	e, h, body, x := b.Block(), b.Block(), b.Block(), b.Block()
	n := b.Param(e, 0)
	zero := b.Num(e, 0)
	first := b.NewArray(e, ir.ElemFloat64, b.Num(e, 2))
	irtest.Jump(e, h)
	irtest.Jump(body, h)

	last := b.Phi(h, f64T)
	i := b.Phi(h, ir.Number)
	irtest.Branch(h, b.Op(h, ir.OpLt, i, n), body, x)

	a := b.NewArray(body, ir.ElemFloat64, b.Num(body, 2))
	b.Store(body, a, b.Num(body, 0), b.Op(body, ir.OpAdd, b.Load(body, last, b.Num(body, 0), ir.OOBNaN), b.Num(body, 1)))
	b.Store(body, a, b.Num(body, 1), b.Op(body, ir.OpAdd, b.Load(body, last, b.Num(body, 1), ir.OOBNaN), i))
	tmp := b.NewArray(body, ir.ElemFloat64, b.Num(body, 8))
	b.Store(body, tmp, b.Num(body, 1), i)
	last.Args = []*ir.Value{first, a}
	i.Args = []*ir.Value{zero, b.Op(body, ir.OpAdd, i, b.Num(body, 1))}
	r := b.Op(x, ir.OpMul, b.Load(x, last, b.Num(x, 0), ir.OOBNaN), b.Num(x, 1000))
	irtest.Return(x, b.Op(x, ir.OpAdd, r, b.Load(x, last, b.Num(x, 1), ir.OOBNaN)))

	// f1(n): i = 0; loop { a = new F64(3); a[2] = i*7; junk = new F64(16); junk[0] = 1; if i >= n break; i++ }
	//        return a[2] + a.length   — a is used after the loop through the break edge.
	c := irtest.New(1, "viaBreak", []ir.Type{ir.Number}, ir.Number)
	ce, ch, cl, cx := c.Block(), c.Block(), c.Block(), c.Block()
	cn := c.Param(ce, 0)
	cz := c.Num(ce, 0)
	irtest.Jump(ce, ch)
	irtest.Jump(cl, ch)

	ci := c.Phi(ch, ir.Number)
	ca := c.NewArray(ch, ir.ElemFloat64, c.Num(ch, 3))
	c.Store(ch, ca, c.Num(ch, 2), c.Op(ch, ir.OpMul, ci, c.Num(ch, 7)))
	junk := c.NewArray(ch, ir.ElemFloat64, c.Num(ch, 16))
	c.Store(ch, junk, c.Num(ch, 0), c.Num(ch, 1))
	irtest.Branch(ch, c.Op(ch, ir.OpGe, ci, cn), cx, cl)
	ci.Args = []*ir.Value{cz, c.Op(cl, ir.OpAdd, ci, c.Num(cl, 1))}
	irtest.Return(cx, c.Op(cx, ir.OpAdd, c.Load(cx, ca, c.Num(cx, 2), ir.OOBNaN), c.Len(cx, ca)))

	// f2(n): out = new F64(1); for i < n { a = new F64(2); a[0] = i; if i == 3 { r = phi(a) at exit; break } ... }
	// exit phi: r = phi(out (from header), a (from the break))
	d := irtest.New(2, "viaExitPhi", []ir.Type{ir.Number}, ir.Number)
	de, dh, db, dc, dx := d.Block(), d.Block(), d.Block(), d.Block(), d.Block()
	dn := d.Param(de, 0)
	dz := d.Num(de, 0)
	out := d.NewArray(de, ir.ElemFloat64, d.Num(de, 1))
	d.Store(de, out, dz, d.Num(de, -1))
	irtest.Jump(de, dh)

	di := d.Phi(dh, ir.Number)
	irtest.Branch(dh, d.Op(dh, ir.OpLt, di, dn), db, dx)

	da := d.NewArray(db, ir.ElemFloat64, d.Num(db, 2))
	d.Store(db, da, d.Num(db, 0), d.Op(db, ir.OpAdd, di, d.Num(db, 100)))
	irtest.Branch(db, d.Op(db, ir.OpEq, di, d.Num(db, 3)), dx, dc)
	irtest.Jump(dc, dh)
	di.Args = []*ir.Value{dz, d.Op(dc, ir.OpAdd, di, d.Num(dc, 1))}

	dr := d.Phi(dx, f64T, out, da)
	irtest.Return(dx, d.Load(dx, dr, d.Num(dx, 0), ir.OOBBail))

	in := instantiate(t, build(t, b, c, d))

	for n := range 7 {
		in.diff(t, 0, num(float64(n)))
		in.diff(t, 1, num(float64(n)))
		in.diff(t, 2, num(float64(n)))
	}
}

// TestCallWritesArrayArgument: a callee's stores through an array
// argument are visible to the caller and to the host.
func TestCallWritesArrayArgument(t *testing.T) {
	t.Parallel()

	// fill(a, x): for i < a.length { a[i] = x + i }
	f := irtest.New(0, "fill", []ir.Type{f64T, ir.Number}, ir.Undef)
	e, h, body, x := f.Block(), f.Block(), f.Block(), f.Block()
	a, xv := f.Param(e, 0), f.Param(e, 1)
	zero := f.Num(e, 0)
	irtest.Jump(e, h)
	irtest.Jump(body, h)

	i := f.Phi(h, ir.Number)
	irtest.Branch(h, f.Op(h, ir.OpLt, i, f.Len(h, a)), body, x)
	f.Store(body, a, i, f.Op(body, ir.OpAdd, xv, i))
	i.Args = []*ir.Value{zero, f.Op(body, ir.OpAdd, i, f.Num(body, 1))}
	irtest.Return(x, nil)

	// g(a, b, x): fill(a, x); fill(b, x*10); return a[0] + b[1]  (a and b may alias)
	g := irtest.New(1, "twice", []ir.Type{f64T, f64T, ir.Number}, ir.Number)
	ge := g.Block()
	ga, gb, gx := g.Param(ge, 0), g.Param(ge, 1), g.Param(ge, 2)
	g.Call(ge, f.F, ga, gx)
	g.Call(ge, f.F, gb, g.Op(ge, ir.OpMul, gx, g.Num(ge, 10)))
	irtest.Return(ge, g.Op(ge, ir.OpAdd, g.Load(ge, ga, g.Num(ge, 0), ir.OOBNaN), g.Load(ge, gb, g.Num(ge, 1), ir.OOBNaN)))

	in := instantiate(t, build(t, f, g))
	in.diff(t, 0, f64s(0, 0, 0), num(4))
	in.diff(t, 1, f64s(0, 0, 0), f64s(9, 9), num(2))
	in.diff(t, 1, f64s(), f64s(), num(2))
}
