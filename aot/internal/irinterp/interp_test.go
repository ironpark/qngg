package irinterp_test

import (
	"errors"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/ir/irtest"
	"github.com/ironpark/qngg/aot/internal/irinterp"
)

var f64 = ir.ArrayOf(ir.ElemFloat64)

func wantBail(t *testing.T, err error, code ir.BailCode) *irinterp.BailError {
	t.Helper()

	var be *irinterp.BailError
	if !errors.As(err, &be) || be.Code != code {
		t.Fatalf("error %v, want a bail with code %d", err, code)
	}

	return be
}

// roundTrip stores x into element 0 of a fresh array of element type e
// and loads it back.
func roundTrip(t *testing.T, e ir.Elem, x float64) float64 {
	t.Helper()

	b := irtest.New(0, "rt", []ir.Type{ir.Number}, ir.Number)
	blk := b.Block()
	zero := b.Num(blk, 0)
	a := b.NewArray(blk, e, b.Num(blk, 1))
	b.Store(blk, a, zero, b.Param(blk, 0))
	irtest.Return(blk, b.Load(blk, a, zero, ir.OOBBail))

	res, err := run(t, b, []irinterp.Arg{irinterp.Num(x)}, irinterp.Limits{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	return res.Num
}

func TestElementConversions(t *testing.T) {
	t.Parallel()

	cases := map[ir.Elem][][2]float64{
		ir.ElemInt8: {
			{127, 127}, {128, -128}, {255, -1}, {-129, 127}, {p32 + 5, 5}, {nan, 0}, {negZero, 0},
			{1.9, 1}, {-1.9, -1}, {inf, 0}, {p63, 0}, {-0.5, 0},
		},
		ir.ElemUint8: {{-1, 255}, {256, 0}, {257.9, 1}, {-p31, 0}, {nan, 0}},
		ir.ElemUint8Clamped: {
			{1.5, 2}, {2.5, 2}, {0.5, 0}, {254.5, 254}, {253.5, 254}, {255.5, 255}, {-1, 0}, {300, 255},
			{nan, 0}, {inf, 255}, {-inf, 0}, {negZero, 0}, {almost, 0}, {254.50000000000003, 255},
			{0.5000000000000001, 1}, {3.49, 3},
		},
		ir.ElemInt16:   {{32768, -32768}, {-1, -1}, {65535, -1}, {-32769, 32767}},
		ir.ElemUint16:  {{-1, 65535}, {65536, 0}, {p52p1, 1}},
		ir.ElemInt32:   {{p31, -p31}, {p32 + 7, 7}, {-p31 - 1, p31 - 1}, {1e20, 1661992960}},
		ir.ElemUint32:  {{-1, p32 - 1}, {p32, 0}, {p52p1, 1}, {-0.9, 0}},
		ir.ElemFloat32: {{1.1, 1.100000023841858}, {1e300, inf}, {negZero, negZero}, {16777217, 16777216}, {nan, nan}},
		ir.ElemFloat64: {{negZero, negZero}, {nan, nan}, {p52p1, p52p1}, {5e-324, 5e-324}},
	}

	for e, pairs := range cases {
		for _, p := range pairs {
			if got := roundTrip(t, e, p[0]); !same(got, p[1]) {
				t.Errorf("%s: store %v, load %v, want %v", e.CtorName(), p[0], got, p[1])
			}
		}
	}
}

// TestNewArrayLength checks OpNewArray's length rules, element by element.
func TestNewArrayLength(t *testing.T) {
	t.Parallel()

	lengthOf := func(e ir.Elem, x float64, lim irinterp.Limits) (float64, error) {
		b := irtest.New(0, "len", []ir.Type{ir.Number}, ir.Number)
		blk := b.Block()
		irtest.Return(blk, b.Len(blk, b.NewArray(blk, e, b.Param(blk, 0))))

		res, err := run(t, b, []irinterp.Arg{irinterp.Num(x)}, lim)

		return res.Num, err
	}

	for _, c := range []struct{ x, want float64 }{
		{nan, 0}, {-0.5, 0}, {negZero, 0}, {almost, 0}, {1.9, 1}, {3, 3},
	} {
		if got, err := lengthOf(ir.ElemFloat64, c.x, irinterp.Limits{}); err != nil || !same(got, c.want) {
			t.Errorf("new Float64Array(%v).length = %v, %v; want %v", c.x, got, err, c.want)
		}
	}

	for _, c := range []struct {
		e    ir.Elem
		x    float64
		code ir.BailCode
	}{
		{ir.ElemFloat64, -1, ir.BailRangeError},
		{ir.ElemFloat64, -inf, ir.BailRangeError},
		{ir.ElemFloat64, inf, ir.BailRangeError},
		{ir.ElemFloat64, 268435456, ir.BailRangeError}, // MaxElems + 1
		{ir.ElemFloat64, 268435455, ir.BailMemoryLimit},
		{ir.ElemInt8, p31, ir.BailRangeError},
		{ir.ElemInt8, p31 - 1, ir.BailMemoryLimit},
		{ir.ElemInt16, p31 / 2, ir.BailRangeError},
		{ir.ElemUint32, p32, ir.BailRangeError},
		{ir.ElemInt8, p63, ir.BailRangeError},
	} {
		_, err := lengthOf(c.e, c.x, irinterp.Limits{})
		wantBail(t, err, c.code)
	}

	// The budget counts each array rounded up to 8 bytes.
	if _, err := lengthOf(ir.ElemFloat64, 8, irinterp.Limits{MaxArenaBytes: 64}); err != nil {
		t.Fatalf("64 bytes within a 64-byte arena: %v", err)
	}

	_, err := lengthOf(ir.ElemFloat64, 9, irinterp.Limits{MaxArenaBytes: 64})
	wantBail(t, err, ir.BailMemoryLimit)
}

func TestArenaAccumulates(t *testing.T) {
	t.Parallel()

	// for (i = 0; i < n; i++) new Int8Array(1)   // 8 bytes each
	build := func() *irtest.Builder {
		b := irtest.New(0, "alloc", []ir.Type{ir.Number}, ir.Number)
		e, h, body, exit := b.Block(), b.Block(), b.Block(), b.Block()
		n, zero, one := b.Param(e, 0), b.Num(e, 0), b.Num(e, 1)
		irtest.Jump(e, h)
		i := b.Phi(h, ir.Number)
		irtest.Branch(h, b.Op(h, ir.OpLt, i, n), body, exit)
		b.NewArray(body, ir.ElemInt8, one)
		i2 := b.Op(body, ir.OpAdd, i, one)
		irtest.Jump(body, h)
		i.Args = []*ir.Value{zero, i2}
		irtest.Return(exit, i)

		return b
	}

	if res, err := run(t, build(), numArgs(n(8)), irinterp.Limits{MaxArenaBytes: 64}); err != nil || res.Num != 8 {
		t.Fatalf("8 allocations of 8 bytes in 64: %v, %v", res, err)
	}

	_, err := run(t, build(), numArgs(n(9)), irinterp.Limits{MaxArenaBytes: 64})
	wantBail(t, err, ir.BailMemoryLimit)
}

// loadAt runs `return a[i]` with the given OOB mode.
func loadAt(t *testing.T, data []float64, i float64, oob ir.OOBMode) (float64, error) {
	t.Helper()

	b := irtest.New(0, "load", []ir.Type{f64, ir.Number}, ir.Number)
	e := b.Block()
	x := b.Load(e, b.Param(e, 0), b.Param(e, 1), oob)
	irtest.Return(e, b.Op(e, ir.OpAdd, x, b.Num(e, 0))) // a numeric use, so OOBNaN is legal

	res, err := run(t, b, []irinterp.Arg{irinterp.Array(data), irinterp.Num(i)}, irinterp.Limits{})

	return res.Num, err
}

func TestArrayIndexValidity(t *testing.T) {
	t.Parallel()

	data := []float64{10, 20, 30}

	for _, c := range []struct{ i, want float64 }{{negZero, 10}, {0, 10}, {2, 30}, {1, 20}} {
		if got, err := loadAt(t, data, c.i, ir.OOBBail); err != nil || got != c.want {
			t.Errorf("a[%v] = %v, %v; want %v", c.i, got, err, c.want)
		}
	}

	for _, i := range []float64{1.5, -1, 3, p32, p32 + 1, inf, -inf, almost, -0.5, p63} {
		got, err := loadAt(t, data, i, ir.OOBNaN)
		if err != nil || !math.IsNaN(got) {
			t.Errorf("OOBNaN a[%v] = %v, %v; want NaN", i, got, err)
		}

		_, err = loadAt(t, data, i, ir.OOBBail)
		wantBail(t, err, ir.BailOutOfBounds)
	}

	// A NaN index bails in both modes (QuickJS-NG reads a "NaN" property).
	for _, oob := range []ir.OOBMode{ir.OOBNaN, ir.OOBBail} {
		_, err := loadAt(t, data, nan, oob)
		wantBail(t, err, ir.BailOutOfBounds)
	}
}

func TestArrayStoreVisibleAndInvalidIgnored(t *testing.T) {
	t.Parallel()

	b := irtest.New(0, "store", []ir.Type{f64, ir.Number, ir.Number}, ir.Undef)
	e := b.Block()
	b.Store(e, b.Param(e, 0), b.Param(e, 1), b.Param(e, 2))
	irtest.Return(e, nil)
	mustOK(t, b.Finalize())

	mod := irtest.NewModule(b.F)
	data := []float64{1, 2, 3}

	for _, c := range []struct{ i, x float64 }{
		{1.5, 9}, {-1, 9}, {3, 9}, {p32, 9}, {inf, 9}, // ignored
		{negZero, 7}, {2, negZero}, // element 0 and 2
	} {
		res, err := irinterp.Run(mod, 0, []irinterp.Arg{irinterp.Array(data), irinterp.Num(c.i), irinterp.Num(c.x)}, irinterp.Limits{})
		if err != nil || res.Kind != ir.KindUndef {
			t.Fatalf("Run = %v, %v", res, err)
		}
	}

	if data[0] != 7 || data[1] != 2 || !same(data[2], negZero) {
		t.Fatalf("data = %v", data)
	}

	// A NaN index bails (QuickJS-NG would create a "NaN" property) and
	// leaves the elements alone.
	_, err := irinterp.Run(mod, 0, []irinterp.Arg{irinterp.Array(data), irinterp.Num(nan), irinterp.Num(9)}, irinterp.Limits{})
	wantBail(t, err, ir.BailOutOfBounds)

	if data[0] != 7 || data[1] != 2 || !same(data[2], negZero) {
		t.Fatalf("data after NaN store = %v", data)
	}
}

func TestArrayAliasing(t *testing.T) {
	t.Parallel()

	// f(a, b) { a[0] = 42; return b[0] }
	b := irtest.New(0, "alias", []ir.Type{f64, f64}, ir.Number)
	e := b.Block()
	zero := b.Num(e, 0)
	b.Store(e, b.Param(e, 0), zero, b.Num(e, 42))
	irtest.Return(e, b.Load(e, b.Param(e, 1), zero, ir.OOBBail))

	data := []float64{1}

	res, err := run(t, b, []irinterp.Arg{irinterp.Array(data), irinterp.Array(data)}, irinterp.Limits{})
	if err != nil || res.Num != 42 {
		t.Fatalf("aliased load = %v, %v", res, err)
	}
}

// TestParallelPhis: a loop header with phis that swap each other must read
// all operands before writing any.
func TestParallelPhis(t *testing.T) {
	t.Parallel()

	// a, b = 1, 2; repeat n times: a, b = b, a; return a*10 + b
	b := irtest.New(0, "swap", []ir.Type{ir.Number}, ir.Number)
	e, h, body, exit := b.Block(), b.Block(), b.Block(), b.Block()
	count, one, two, ten := b.Param(e, 0), b.Num(e, 1), b.Num(e, 2), b.Num(e, 10)
	zero := b.Num(e, 0)
	irtest.Jump(e, h)
	pa, pb, i := b.Phi(h, ir.Number), b.Phi(h, ir.Number), b.Phi(h, ir.Number)
	irtest.Branch(h, b.Op(h, ir.OpLt, i, count), body, exit)
	i2 := b.Op(body, ir.OpAdd, i, one)
	irtest.Jump(body, h)
	pa.Args = []*ir.Value{one, pb}
	pb.Args = []*ir.Value{two, pa}
	i.Args = []*ir.Value{zero, i2}
	irtest.Return(exit, b.Op(exit, ir.OpAdd, b.Op(exit, ir.OpMul, pa, ten), pb))
	mustOK(t, b.Finalize())

	mod := irtest.NewModule(b.F)

	for _, c := range []struct{ n, want float64 }{{0, 12}, {1, 21}, {2, 12}, {7, 21}} {
		res, err := irinterp.Run(mod, 0, numArgs(n(c.n)), irinterp.Limits{})
		if err != nil || res.Num != c.want {
			t.Errorf("swap %v times = %v, %v; want %v", c.n, res, err, c.want)
		}
	}
}

func mustOK(t *testing.T, err error) {
	t.Helper()

	if err != nil {
		t.Fatal(err)
	}
}

// callModule builds:
//
//	f0 fact(n) = n <= 1 ? 1 : n * fact(n-1)              (non-tail recursion)
//	f1 count(n, acc) = n <= 0 ? acc : count(n-1, acc+1)  (self tail call)
//	f2 pick(_, a, i) = a[i]                              (ignored parameter)
//	f3 main(a) = pick(_, a, 1) + fact(5)                 (calls, Undef call)
//	f4 nop(a) { a[0] = -1 }                              (Undef result)
//	f5 isPos(x) = x > 0                                  (Bool result)
//	f6 viaTail(n) = tail count(n, 0)                     (tail call to another function)
func callModule(t *testing.T) *ir.Module {
	t.Helper()

	fact := irtest.New(0, "fact", []ir.Type{ir.Number}, ir.Number)
	count := irtest.New(1, "count", []ir.Type{ir.Number, ir.Number}, ir.Number)
	pick := irtest.New(2, "pick", []ir.Type{ir.Ignored, f64, ir.Number}, ir.Number)
	mainF := irtest.New(3, "main", []ir.Type{f64}, ir.Number)
	nop := irtest.New(4, "nop", []ir.Type{f64}, ir.Undef)
	isPos := irtest.New(5, "isPos", []ir.Type{ir.Number}, ir.Bool)
	viaTail := irtest.New(6, "viaTail", []ir.Type{ir.Number}, ir.Number)

	{
		b := fact
		e, base, rec := b.Block(), b.Block(), b.Block()
		x, one := b.Param(e, 0), b.Num(e, 1)
		irtest.Branch(e, b.Op(e, ir.OpLe, x, one), base, rec)
		irtest.Return(base, one)
		irtest.Return(rec, b.Op(rec, ir.OpMul, x, b.Call(rec, b.F, b.Op(rec, ir.OpSub, x, one))))
	}
	{
		b := count
		e, base, rec := b.Block(), b.Block(), b.Block()
		x, acc, zero, one := b.Param(e, 0), b.Param(e, 1), b.Num(e, 0), b.Num(e, 1)
		irtest.Branch(e, b.Op(e, ir.OpLe, x, zero), base, rec)
		irtest.Return(base, acc)
		irtest.TailCall(rec, b.F, b.Op(rec, ir.OpSub, x, one), b.Op(rec, ir.OpAdd, acc, one))
	}
	{
		b := pick
		e := b.Block()
		irtest.Return(e, b.Load(e, b.Param(e, 1), b.Param(e, 2), ir.OOBBail))
	}
	{
		b := mainF
		e := b.Block()
		a := b.Param(e, 0)
		b.Call(e, nop.F, a)
		p := b.Call(e, pick.F, nil, a, b.Num(e, 1))
		irtest.Return(e, b.Op(e, ir.OpAdd, p, b.Call(e, fact.F, b.Num(e, 5))))
	}
	{
		b := nop
		e := b.Block()
		b.Store(e, b.Param(e, 0), b.Num(e, 0), b.Num(e, -1))
		irtest.Return(e, nil)
	}
	{
		b := isPos
		e := b.Block()
		irtest.Return(e, b.Op(e, ir.OpGt, b.Param(e, 0), b.Num(e, 0)))
	}
	{
		b := viaTail
		e := b.Block()
		irtest.TailCall(e, count.F, b.Param(e, 0), b.Num(e, 0))
	}

	for _, b := range []*irtest.Builder{fact, count, pick, mainF, nop, isPos, viaTail} {
		mustOK(t, b.Finalize())
	}

	return irtest.NewModule(fact.F, count.F, pick.F, mainF.F, nop.F, isPos.F, viaTail.F)
}

func TestCalls(t *testing.T) {
	t.Parallel()

	mod := callModule(t)
	noLim := irinterp.Limits{}

	if res, err := irinterp.Run(mod, 0, numArgs(n(10)), noLim); err != nil || res.Num != 3628800 {
		t.Errorf("fact(10) = %v, %v", res, err)
	}

	data := []float64{5, 6, 7}
	if res, err := irinterp.Run(mod, 3, []irinterp.Arg{irinterp.Array(data)}, noLim); err != nil || res.Num != 126 {
		t.Errorf("main = %v, %v", res, err)
	}

	if data[0] != -1 {
		t.Errorf("callee store not visible: %v", data)
	}

	// pick's ignored parameter accepts any argument.
	if res, err := irinterp.Run(mod, 2, []irinterp.Arg{irinterp.Array(nil), irinterp.Array(data), irinterp.Num(2)}, noLim); err != nil || res.Num != 7 {
		t.Errorf("pick = %v, %v", res, err)
	}

	if res, err := irinterp.Run(mod, 4, []irinterp.Arg{irinterp.Array(data)}, noLim); err != nil || res.Kind != ir.KindUndef || res.String() != "undefined" {
		t.Errorf("nop = %v, %v", res, err)
	}

	for x, want := range map[float64]bool{1: true, negZero: false, nan: false} {
		if res, err := irinterp.Run(mod, 5, numArgs(n(x)), noLim); err != nil || res.Kind != ir.KindBool || res.Bool != want {
			t.Errorf("isPos(%v) = %v, %v", x, res, err)
		}
	}

	// A bail inside a callee carries the callee's index.
	_, err := irinterp.Run(mod, 2, []irinterp.Arg{irinterp.Num(0), irinterp.Array(data), irinterp.Num(3)}, noLim)
	if be := wantBail(t, err, ir.BailOutOfBounds); be.Func != 2 {
		t.Errorf("bail in f%d, want f2", be.Func)
	}
}

func TestLimits(t *testing.T) {
	t.Parallel()

	mod := callModule(t)

	// Tail calls do not grow the stack.
	if res, err := irinterp.Run(mod, 1, numArgs(n(100000, 0)), irinterp.Limits{MaxDepth: 2}); err != nil || res.Num != 100000 {
		t.Errorf("count(100000) = %v, %v", res, err)
	}

	if res, err := irinterp.Run(mod, 6, numArgs(n(1000)), irinterp.Limits{MaxDepth: 1}); err != nil || res.Num != 1000 {
		t.Errorf("viaTail(1000) = %v, %v", res, err)
	}

	// Non-tail recursion does: fact(n) needs n frames.
	if res, err := irinterp.Run(mod, 0, numArgs(n(40)), irinterp.Limits{MaxDepth: 40}); err != nil || res.Num != 815915283247897734345611269596115894272000000000 {
		t.Errorf("fact(40) with depth 40 = %v, %v", res, err)
	}

	if _, err := irinterp.Run(mod, 0, numArgs(n(41)), irinterp.Limits{MaxDepth: 40}); !errors.Is(err, irinterp.ErrDepthLimit) {
		t.Errorf("fact(41) with depth 40: %v", err)
	}

	// Tail calls still count steps.
	if _, err := irinterp.Run(mod, 1, numArgs(n(1e9, 0)), irinterp.Limits{MaxSteps: 10000}); !errors.Is(err, irinterp.ErrStepLimit) {
		t.Errorf("count(1e9) with 10000 steps: %v", err)
	}

	// An infinite loop stops.
	b := irtest.New(0, "spin", nil, ir.Undef)
	e, l := b.Block(), b.Block()
	irtest.Jump(e, l)
	irtest.Jump(l, l)

	if _, err := run(t, b, nil, irinterp.Limits{MaxSteps: 100000}); !errors.Is(err, irinterp.ErrStepLimit) {
		t.Errorf("infinite loop: %v", err)
	}

	var be *irinterp.BailError
	if _, err := irinterp.Run(mod, 0, numArgs(n(41)), irinterp.Limits{MaxDepth: 40}); errors.As(err, &be) {
		t.Errorf("a limit must not be a bail: %v", err)
	}
}

func TestBail(t *testing.T) {
	t.Parallel()

	b := irtest.New(0, "tdz", []ir.Type{ir.Number}, ir.Number)
	e, ok, tdz := b.Block(), b.Block(), b.Block()
	x := b.Param(e, 0)
	b.Uninit(e)
	irtest.Branch(e, b.Op(e, ir.OpToBool, x), ok, tdz)
	irtest.Return(ok, x)
	irtest.Bail(tdz, ir.BailTDZ)
	tdz.Term.PC = 17
	mustOK(t, b.Finalize())

	mod := irtest.NewModule(b.F)

	_, err := irinterp.Run(mod, 0, numArgs(n(0)), irinterp.Limits{})
	if be := wantBail(t, err, ir.BailTDZ); be.Block != tdz.ID || be.PC != 17 || !strings.Contains(be.Error(), "TDZ") {
		t.Errorf("bail = %+v (%v)", be, be)
	}

	if res, err := irinterp.Run(mod, 0, numArgs(n(2)), irinterp.Limits{}); err != nil || res.Num != 2 {
		t.Errorf("no bail: %v, %v", res, err)
	}
}

// TestArrayPhisAndInternalArrays: arrays of any element type flow through
// phis and calls between compiled functions.
func TestArrayPhisAndInternalArrays(t *testing.T) {
	t.Parallel()

	// sum(a Int16Array) = a[0] + a[1]
	sum := irtest.New(0, "sum", []ir.Type{ir.ArrayOf(ir.ElemInt16), ir.Number}, ir.Number)
	{
		e := sum.Block()
		a := sum.Param(e, 0)
		irtest.Return(e, sum.Op(e, ir.OpAdd, sum.Load(e, a, sum.Num(e, 0), ir.OOBBail), sum.Load(e, a, sum.Num(e, 1), ir.OOBBail)))
	}

	// main(c) { x = new Int16Array(2); y = new Int16Array(2); x[0]=1; x[1]=2; y[0]=40000; y[1]=-1;
	//           z = c ? x : y; return sum(z, 0) }
	m := irtest.New(1, "main", []ir.Type{ir.Number}, ir.Number)
	{
		e, l, r, j := m.Block(), m.Block(), m.Block(), m.Block()
		c, two, zero, one := m.Param(e, 0), m.Num(e, 2), m.Num(e, 0), m.Num(e, 1)
		x, y := m.NewArray(e, ir.ElemInt16, two), m.NewArray(e, ir.ElemInt16, two)
		m.Store(e, x, zero, one)
		m.Store(e, x, one, two)
		m.Store(e, y, zero, m.Num(e, 40000))
		m.Store(e, y, one, m.Num(e, -1))
		irtest.Branch(e, m.Op(e, ir.OpToBool, c), l, r)
		irtest.Jump(l, j)
		irtest.Jump(r, j)
		z := m.Phi(j, ir.ArrayOf(ir.ElemInt16), x, y)
		irtest.Return(j, m.Call(j, sum.F, z, zero))
	}

	mustOK(t, sum.Finalize())
	mustOK(t, m.Finalize())

	mod := irtest.NewModule(sum.F, m.F)

	for c, want := range map[float64]float64{1: 3, 0: 40000 - 65536 - 1} {
		if res, err := irinterp.Run(mod, 1, numArgs(n(c)), irinterp.Limits{}); err != nil || res.Num != want {
			t.Errorf("main(%v) = %v, %v; want %v", c, res, err, want)
		}
	}

	// The entry function's array parameters must be Float64Arrays.
	if _, err := irinterp.Run(mod, 0, []irinterp.Arg{irinterp.Array(nil), irinterp.Num(0)}, irinterp.Limits{}); err == nil {
		t.Error("Run accepted an Int16Array parameter")
	}
}

func TestRunErrors(t *testing.T) {
	t.Parallel()

	mod := callModule(t)

	for name, run := range map[string]func() error{
		"nil module":         func() error { _, err := irinterp.Run(nil, 0, nil, irinterp.Limits{}); return err },
		"index out of range": func() error { _, err := irinterp.Run(mod, 7, nil, irinterp.Limits{}); return err },
		"negative index":     func() error { _, err := irinterp.Run(mod, -1, nil, irinterp.Limits{}); return err },
		"too few arguments":  func() error { _, err := irinterp.Run(mod, 1, numArgs(n(1)), irinterp.Limits{}); return err },
		"array for a number": func() error {
			_, err := irinterp.Run(mod, 0, []irinterp.Arg{irinterp.Array(nil)}, irinterp.Limits{})
			return err
		},
		"number for an array": func() error {
			_, err := irinterp.Run(mod, 4, []irinterp.Arg{irinterp.Num(1)}, irinterp.Limits{})
			return err
		},
	} {
		if err := run(); err == nil {
			t.Errorf("%s: no error", name)
		}
	}

	// Invalid IR anywhere in the module is reported as a VerifyError.
	mod.Funcs[5].Blocks[0].Term.Value = nil

	_, err := irinterp.Run(mod, 0, numArgs(n(3)), irinterp.Limits{})

	var ve *ir.VerifyError
	if !errors.As(err, &ve) || ve.Func != "isPos" {
		t.Errorf("Run with invalid IR: %v", err)
	}

	mod.Funcs[5] = nil
	if _, err := irinterp.Run(mod, 0, numArgs(n(3)), irinterp.Limits{}); err == nil {
		t.Error("Run with a nil function succeeded")
	}
}

// TestDeterministic: identical runs give identical results (no map order,
// no shared state between Runs).
func TestDeterministic(t *testing.T) {
	t.Parallel()

	mod := callModule(t)
	data := []float64{5, 6, 7}

	var results []float64

	for range 3 {
		data[0] = 5
		res, err := irinterp.Run(mod, 3, []irinterp.Arg{irinterp.Array(data)}, irinterp.Limits{})
		mustOK(t, err)

		results = append(results, res.Num)
	}

	if !slices.Equal(results, []float64{126, 126, 126}) {
		t.Fatalf("results %v", results)
	}
}
