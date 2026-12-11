package wasmgen

import (
	"math"
	"slices"

	"github.com/ironpark/qngg/aot/internal/ir"
)

// Entry range guards (ERG) for plain Array kernels.
//
// A plain Array (ir.ElemValue) store at an invalid index would add a
// property or grow the array, which shared Tier 2 code cannot do, and a
// mid-function bail after a store cannot be undone. So a function that
// accesses plain Arrays is only compiled when every such access can be
// proven in bounds from the values the function is entered with: its number
// parameters (captures included) and the lengths of its array parameters.
//
// The analysis gives every index an interval whose ends are expressions
// over those entry values (constants, parameters, lengths, +, -, *, min,
// max). Loop induction variables get theirs from the loop test (i <= n in
// the body) or, for variables stepped alongside one (++row), from the trip
// count it bounds. A per-function $erg function evaluates the ends at entry
// and checks 0 <= lo and hi < length for every access, and the ERG of every
// compiled callee with the arguments it will get (which must be entry
// values themselves). Every leaf parameter must be an integer and every
// intermediate value at most 2^51 in magnitude, so the f64 arithmetic of
// the check and of the indexes in the body is exact. The guard declines a
// call that fails its ERG before running anything; the body then accesses
// plain Arrays without any check.

// ergLimit bounds the magnitude of every value an ERG computes.
const ergLimit = 1 << 51

type ergOp uint8

const (
	ergConst ergOp = iota
	ergParam       // number parameter (checked to be an integer)
	ergLen         // length of an array parameter
	ergAdd
	ergSub
	ergMul
	ergMin
	ergMax
)

// ergExpr is a hash-consed expression over the entry values.
type ergExpr struct {
	op    ergOp
	num   float64 // ergConst
	param int     // ergParam, ergLen
	a, b  *ergExpr

	local uint32 // emission: the f64 local holding a computed node
	done  bool
}

type ergExprKey struct {
	op    ergOp
	bits  uint64
	param int
	a, b  *ergExpr
}

type ergRange struct{ lo, hi *ergExpr }

type ergCheck struct {
	r   ergRange
	arr int // array parameter index
}

type ergCall struct {
	callee int
	args   []*ir.Value
}

// ergFunc is the ERG of one function.
type ergFunc struct {
	ok     bool
	checks []ergCheck
	calls  []ergCall
	// relevant marks the parameters the ERG reads: callers must pass them
	// entry values.
	relevant []bool
	// intParams are the number parameters that must be integers.
	intParams []int
}

// ergAnalyzer computes the ERG of one function.
type ergAnalyzer struct {
	f      *ir.Func
	dom    *ir.DomTree
	forest *ir.LoopForest
	byHdr  map[int]*ir.Loop
	nodes  map[ergExprKey]*ergExpr
	memo   map[ergMemoKey]ergRange
	active map[ergMemoKey]bool
	ivs    map[int]*ergIV
	ints   map[int]bool
}

type ergMemoKey struct{ id int }

// ergIV is the range of a loop header phi in the loop body and at the
// header (where the value that exits the loop is also seen).
type ergIV struct {
	ok           bool
	body, header ergRange
	// trip bounds the body executions of the loop, from a unit-step test
	// on this phi; nil when it gives none.
	trip *ergExpr
}

func (a *ergAnalyzer) node(k ergExprKey) *ergExpr {
	if n, ok := a.nodes[k]; ok {
		return n
	}

	n := &ergExpr{op: k.op, num: math.Float64frombits(k.bits), param: k.param, a: k.a, b: k.b}
	a.nodes[k] = n

	return n
}

func (a *ergAnalyzer) cnst(x float64) *ergExpr {
	return a.node(ergExprKey{op: ergConst, bits: math.Float64bits(x)})
}

func isConst(e *ergExpr) bool { return e.op == ergConst }

func smallInt(x float64) bool { return x == math.Trunc(x) && math.Abs(x) <= ergLimit }

func (a *ergAnalyzer) bin(op ergOp, x, y *ergExpr) *ergExpr {
	if isConst(x) && isConst(y) {
		var r float64

		switch op {
		case ergAdd:
			r = x.num + y.num
		case ergSub:
			r = x.num - y.num
		case ergMul:
			r = x.num * y.num
		case ergMin:
			r = math.Min(x.num, y.num)
		case ergMax:
			r = math.Max(x.num, y.num)
		}

		if smallInt(r) {
			return a.cnst(r + 0) // no -0
		}
	}

	switch {
	case op == ergAdd && isConst(y) && y.num == 0, op == ergSub && isConst(y) && y.num == 0,
		op == ergMul && isConst(y) && y.num == 1:
		return x
	case op == ergAdd && isConst(x) && x.num == 0, op == ergMul && isConst(x) && x.num == 1:
		return y
	case (op == ergMin || op == ergMax) && x == y:
		return x
	}

	return a.node(ergExprKey{op: op, a: x, b: y})
}

func (a *ergAnalyzer) add(x, y ergRange) ergRange {
	return ergRange{a.bin(ergAdd, x.lo, y.lo), a.bin(ergAdd, x.hi, y.hi)}
}

func (a *ergAnalyzer) sub(x, y ergRange) ergRange {
	return ergRange{a.bin(ergSub, x.lo, y.hi), a.bin(ergSub, x.hi, y.lo)}
}

func (a *ergAnalyzer) mul(x, y ergRange) ergRange {
	if x.lo == x.hi && y.lo == y.hi {
		p := a.bin(ergMul, x.lo, y.lo)

		return ergRange{p, p}
	}

	if y.lo == y.hi && isConst(y.lo) {
		x, y = y, x
	}

	if x.lo == x.hi && isConst(x.lo) {
		c := x.lo
		if c.num >= 0 {
			return ergRange{a.bin(ergMul, c, y.lo), a.bin(ergMul, c, y.hi)}
		}

		return ergRange{a.bin(ergMul, c, y.hi), a.bin(ergMul, c, y.lo)}
	}

	p1 := a.bin(ergMul, x.lo, y.lo)
	p2 := a.bin(ergMul, x.lo, y.hi)
	p3 := a.bin(ergMul, x.hi, y.lo)
	p4 := a.bin(ergMul, x.hi, y.hi)

	return ergRange{
		a.bin(ergMin, a.bin(ergMin, p1, p2), a.bin(ergMin, p3, p4)),
		a.bin(ergMax, a.bin(ergMax, p1, p2), a.bin(ergMax, p3, p4)),
	}
}

func (a *ergAnalyzer) union(x, y ergRange) ergRange {
	return ergRange{a.bin(ergMin, x.lo, y.lo), a.bin(ergMax, x.hi, y.hi)}
}

// rangeAt returns the range of the number v as observed in block use.
func (a *ergAnalyzer) rangeAt(v *ir.Value, use *ir.Block) (ergRange, bool) {
	key := ergMemoKey{id: v.ID}

	var iv *ergIV

	if v.Op == ir.OpPhi && a.byHdr[v.Block.ID] != nil {
		iv = a.iv(v)
		if !iv.ok {
			return ergRange{}, false
		}

		if a.inBody(v.Block, use) {
			return iv.body, true
		}

		return iv.header, true
	}

	if r, ok := a.memo[key]; ok {
		return r, r.lo != nil
	}

	if a.active[key] {
		return ergRange{}, false
	}

	a.active[key] = true
	r, ok := a.compute(v)
	delete(a.active, key)

	if !ok {
		r = ergRange{}
	}

	a.memo[key] = r

	return r, ok
}

func (a *ergAnalyzer) compute(v *ir.Value) (ergRange, bool) {
	if v.Type != ir.Number {
		return ergRange{}, false
	}

	switch v.Op {
	case ir.OpConstNum:
		if !smallInt(v.Num) {
			return ergRange{}, false
		}

		c := a.cnst(v.Num + 0)

		return ergRange{c, c}, true
	case ir.OpParam:
		p := a.node(ergExprKey{op: ergParam, param: int(v.Aux)})
		a.ints[int(v.Aux)] = true

		return ergRange{p, p}, true
	case ir.OpArrayLen:
		arr := v.Args[0]
		if arr.Op != ir.OpParam {
			return ergRange{}, false
		}

		l := a.node(ergExprKey{op: ergLen, param: int(arr.Aux)})

		return ergRange{l, l}, true
	case ir.OpAdd, ir.OpSub, ir.OpMul:
		x, ok := a.rangeAt(v.Args[0], v.Block)
		if !ok {
			return ergRange{}, false
		}

		y, ok := a.rangeAt(v.Args[1], v.Block)
		if !ok {
			return ergRange{}, false
		}

		switch v.Op {
		case ir.OpAdd:
			return a.add(x, y), true
		case ir.OpSub:
			return a.sub(x, y), true
		default:
			return a.mul(x, y), true
		}
	case ir.OpNeg:
		x, ok := a.rangeAt(v.Args[0], v.Block)
		if !ok {
			return ergRange{}, false
		}

		zero := a.cnst(0)

		return ergRange{a.bin(ergSub, zero, x.hi), a.bin(ergSub, zero, x.lo)}, true
	case ir.OpPhi:
		// A merge outside loop headers: the union of the incoming values.
		var r ergRange

		for k, arg := range v.Args {
			x, ok := a.rangeAt(arg, v.Block.Preds[k])
			if !ok {
				return ergRange{}, false
			}

			if k == 0 {
				r = x
			} else {
				r = a.union(r, x)
			}
		}

		return r, len(v.Args) > 0
	default:
		return ergRange{}, false
	}
}

// loopEntry returns the successor of header h inside its loop, when it has
// exactly one such successor, reached only from h.
func (a *ergAnalyzer) loopEntry(h *ir.Block) *ir.Block {
	l := a.byHdr[h.ID]
	if l == nil || h.Term.Kind != ir.TermBranch {
		return nil
	}

	var in *ir.Block

	for _, s := range h.Succs {
		if _, found := slices.BinarySearch(l.Blocks, s.ID); found {
			if in != nil {
				return nil
			}

			in = s
		}
	}

	if in == nil || len(in.Preds) != 1 {
		return nil
	}

	return in
}

// inBody reports whether use only runs after header h took the edge into
// its loop, with h's phis unchanged since.
func (a *ergAnalyzer) inBody(h, use *ir.Block) bool {
	in := a.loopEntry(h)

	return in != nil && a.dom.Dominates(in.ID, use.ID)
}

// stepOf returns k when v is phi + k for an integer constant k.
func stepOf(v, phi *ir.Value, depth int) (float64, bool) {
	if v == phi {
		return 0, true
	}

	if depth > 8 || len(v.Args) != 2 {
		return 0, false
	}

	x, y := v.Args[0], v.Args[1]

	switch v.Op {
	case ir.OpAdd:
		if x.Op == ir.OpConstNum {
			x, y = y, x
		}

		if y.Op != ir.OpConstNum || !smallInt(y.Num) {
			return 0, false
		}

		k, ok := stepOf(x, phi, depth+1)

		return k + y.Num, ok && smallInt(k+y.Num)
	case ir.OpSub:
		if y.Op != ir.OpConstNum || !smallInt(y.Num) {
			return 0, false
		}

		k, ok := stepOf(x, phi, depth+1)

		return k - y.Num, ok && smallInt(k-y.Num)
	default:
		return 0, false
	}
}

// bound describes the test of a loop header on one of its phis, as it holds
// in the loop body: phi < B, phi <= B, phi > B or phi >= B.
type bound struct {
	upper  bool // phi < B or phi <= B
	strict bool
	b      *ir.Value
	h      *ir.Block // the loop header
}

// headerBound returns the test of header h on phi, if h's branch compares
// phi with another value and the loop body is one branch of it.
func (a *ergAnalyzer) headerBound(h *ir.Block, phi *ir.Value) (bound, bool) {
	in := a.loopEntry(h)
	if in == nil {
		return bound{}, false
	}

	c := h.Term.Cond
	if c == nil || len(c.Args) != 2 {
		return bound{}, false
	}

	var upper, strict bool

	switch c.Op {
	case ir.OpLt:
		upper, strict = true, true
	case ir.OpLe:
		upper, strict = true, false
	case ir.OpGt:
		upper, strict = false, true
	case ir.OpGe:
		upper, strict = false, false
	default:
		return bound{}, false
	}

	other := c.Args[1]

	switch phi {
	case c.Args[0]:
	case c.Args[1]:
		upper, other = !upper, c.Args[0] // B < phi is phi > B
	default:
		return bound{}, false
	}

	if in == h.Succs[1] {
		// The body runs when the test is false; both operands are integers
		// (they have ranges), so !(phi < B) is phi >= B.
		upper, strict = !upper, !strict
	}

	return bound{upper: upper, strict: strict, b: other, h: h}, true
}

// iv analyzes the loop header phi.
func (a *ergAnalyzer) iv(phi *ir.Value) *ergIV {
	if r, ok := a.ivs[phi.ID]; ok {
		return r
	}

	res := &ergIV{}
	a.ivs[phi.ID] = res // a cycle back into this phi fails

	st, ok := a.ivSteps(phi)
	if !ok {
		return res
	}

	if bd, ok := a.headerBound(phi.Block, phi); ok {
		a.ivBounded(res, st, bd)

		return res
	}

	// A variable stepped alongside a counted one: bound by the trip count.
	trip := a.tripCount(phi.Block)
	if trip == nil {
		return res
	}

	steps := func(n *ergExpr) ergRange {
		lo, hi := st.init.lo, st.init.hi
		if st.kmin < 0 {
			lo = a.bin(ergAdd, lo, a.bin(ergMul, a.cnst(st.kmin), n))
		}

		if st.kmax > 0 {
			hi = a.bin(ergAdd, hi, a.bin(ergMul, a.cnst(st.kmax), n))
		}

		return ergRange{lo, hi}
	}

	// After k back edges the phi is init + k*step: k <= trip-1 in the body,
	// k <= trip at the header.
	res.body = steps(a.bin(ergMax, a.cnst(0), a.bin(ergSub, trip, a.cnst(1))))
	res.header = steps(trip)
	res.ok = true

	return res
}

// ivStep is a loop header phi's entry range and back edge steps.
type ivStep struct {
	init       ergRange
	kmin, kmax float64
}

// ivSteps returns the range of phi's values from outside its loop and the
// constant steps its back edges add.
func (a *ergAnalyzer) ivSteps(phi *ir.Value) (ivStep, bool) {
	var (
		st                 ivStep
		haveInit, haveStep bool
	)

	l := a.byHdr[phi.Block.ID]

	for k, p := range phi.Block.Preds {
		arg := phi.Args[k]

		if _, latch := slices.BinarySearch(l.Blocks, p.ID); latch {
			s, ok := stepOf(arg, phi, 0)
			if !ok {
				return st, false
			}

			if haveStep {
				st.kmin, st.kmax = math.Min(st.kmin, s), math.Max(st.kmax, s)
			} else {
				st.kmin, st.kmax, haveStep = s, s, true
			}

			continue
		}

		r, ok := a.rangeAt(arg, p)
		if !ok {
			return st, false
		}

		if haveInit {
			st.init = a.union(st.init, r)
		} else {
			st.init, haveInit = r, true
		}
	}

	return st, haveInit && haveStep
}

// ivBounded sets the ranges of a phi its loop test bounds, moving toward
// the bound.
func (a *ergAnalyzer) ivBounded(res *ergIV, st ivStep, bd bound) {
	b, ok := a.rangeAt(bd.b, bd.h)
	if !ok {
		return
	}

	one := a.cnst(1)

	switch {
	case bd.upper && st.kmin >= 0:
		u := b.hi
		if bd.strict {
			u = a.bin(ergSub, u, one)
		}

		res.body = ergRange{st.init.lo, u}
		res.header = ergRange{st.init.lo, a.bin(ergMax, st.init.hi, a.bin(ergAdd, u, a.cnst(st.kmax)))}

		if st.kmin == 1 && st.kmax == 1 {
			// The body runs at most u - init.lo + 1 times.
			res.trip = a.bin(ergMax, a.cnst(0), a.bin(ergAdd, a.bin(ergSub, u, st.init.lo), one))
		}
	case !bd.upper && st.kmax <= 0:
		lb := b.lo
		if bd.strict {
			lb = a.bin(ergAdd, lb, one)
		}

		res.body = ergRange{lb, st.init.hi}
		res.header = ergRange{a.bin(ergMin, st.init.lo, a.bin(ergAdd, lb, a.cnst(st.kmin))), st.init.hi}

		if st.kmin == -1 && st.kmax == -1 {
			res.trip = a.bin(ergMax, a.cnst(0), a.bin(ergAdd, a.bin(ergSub, st.init.hi, lb), one))
		}
	default:
		return
	}

	res.ok = true
}

// tripCount returns a bound on the body executions of the loop at header
// h, from a unit-step phi its test bounds.
func (a *ergAnalyzer) tripCount(h *ir.Block) *ergExpr {
	for _, p := range h.Phis {
		if p.Type != ir.Number {
			continue
		}

		if _, ok := a.headerBound(h, p); !ok {
			continue
		}

		if r := a.iv(p); r.ok && r.trip != nil {
			return r.trip
		}
	}

	return nil
}

// analyzeERG computes the ERG of f. ergs holds the ERGs of the functions f
// calls that access plain Arrays (needs), or nil for the others.
func analyzeERG(f *ir.Func, ergs []*ergFunc, needs []bool) *ergFunc {
	out := &ergFunc{relevant: make([]bool, len(f.Params))}

	dom := ir.ComputeDominators(f)

	forest, err := ir.FindLoops(f, dom)
	if err != nil {
		return out
	}

	a := &ergAnalyzer{
		f:      f,
		dom:    dom,
		forest: forest,
		byHdr:  make(map[int]*ir.Loop),
		nodes:  make(map[ergExprKey]*ergExpr),
		memo:   make(map[ergMemoKey]ergRange),
		active: make(map[ergMemoKey]bool),
		ivs:    make(map[int]*ergIV),
		ints:   make(map[int]bool),
	}

	for _, l := range forest.Loops {
		a.byHdr[l.Header] = l
	}

	for _, b := range f.Blocks {
		if !a.block(b, out, ergs, needs) {
			return out
		}
	}

	for _, c := range out.checks {
		markLeaves(c.r.lo, out.relevant)
		markLeaves(c.r.hi, out.relevant)
	}

	for p := range a.ints {
		out.relevant[p] = true
		out.intParams = append(out.intParams, p)
	}

	slices.Sort(out.intParams)
	out.ok = true

	return out
}

// block adds the checks and callee ERGs of b to out, or returns false.
func (a *ergAnalyzer) block(b *ir.Block, out *ergFunc, ergs []*ergFunc, needs []bool) bool {
	for _, v := range b.Insts {
		switch v.Op {
		case ir.OpArrayLoad, ir.OpArrayStore:
			arr := v.Args[0]
			if arr.Type.Elem != ir.ElemValue {
				continue
			}

			if arr.Op != ir.OpParam {
				return false
			}

			r, ok := a.rangeAt(v.Args[1], b)
			if !ok {
				return false
			}

			out.relevant[arr.Aux] = true
			out.checks = append(out.checks, ergCheck{r: r, arr: int(arr.Aux)})
		case ir.OpCall:
			if !a.call(out, int(v.Aux), v.Args, ergs, needs) {
				return false
			}
		}
	}

	return b.Term.Kind != ir.TermTailCall || a.call(out, b.Term.Callee, b.Term.Args, ergs, needs)
}

// call adds the ERG of a call to out: the callee's ERG, given args, which
// must be entry values where the callee's ERG reads them.
func (a *ergAnalyzer) call(out *ergFunc, callee int, args []*ir.Value, ergs []*ergFunc, needs []bool) bool {
	if !needs[callee] {
		return true
	}

	g := ergs[callee]
	if g == nil || !g.ok {
		return false
	}

	for i, arg := range args {
		if i >= len(g.relevant) || !g.relevant[i] {
			continue
		}

		if arg == nil || (arg.Op != ir.OpParam && arg.Op != ir.OpConstNum) {
			return false
		}

		if arg.Op == ir.OpParam {
			out.relevant[arg.Aux] = true

			if arg.Type == ir.Number {
				a.ints[int(arg.Aux)] = true
			}
		}
	}

	out.calls = append(out.calls, ergCall{callee: callee, args: args})

	return true
}

func markLeaves(e *ergExpr, rel []bool) {
	if e == nil {
		return
	}

	switch e.op {
	case ergParam, ergLen:
		rel[e.param] = true
	case ergConst:
	default:
		markLeaves(e.a, rel)
		markLeaves(e.b, rel)
	}
}

// buildERGFunc emits $erg for f: (f's Wasm parameters) -> i32, 1 when every
// plain Array access of f and of its callees is in bounds.
func buildERGFunc(f *ir.Func, g *ergFunc) moduleFunc {
	sig := funcSig(f)
	sig.Results = []ValType{I32}

	slot := make([]uint32, len(f.Params))

	var next uint32

	for i, p := range f.Params {
		slot[i] = next

		switch p.Kind {
		case ir.KindNumber:
			next++
		case ir.KindArray:
			next += 2
		}
	}

	c := &code{}

	var locals []byte

	newLocal := func() uint32 {
		l := next + uint32(len(locals))
		locals = append(locals, tF64)

		return l
	}

	c.structured(opBlock, tVoid) // $fail

	// Integer leaves of at most 2^51 (NaN and ±Inf fail too).
	for _, p := range g.intParams {
		c.localGet(slot[p])
		c.op(opF64Trunc)
		c.localGet(slot[p])
		c.op(opF64Ne)
		c.brIf(0)
		c.localGet(slot[p])
		c.op(opF64Abs)
		c.f64Const(ergLimit)
		c.op(opF64Gt)
		c.brIf(0)
	}

	var emit func(e *ergExpr)

	push := func(e *ergExpr) {
		switch e.op {
		case ergConst:
			c.f64Const(e.num)
		case ergParam:
			c.localGet(slot[e.param])
		case ergLen:
			c.localGet(slot[e.param] + 1)
			c.op(opF64ConvertI32U)
		default:
			c.localGet(e.local)
		}
	}

	emit = func(e *ergExpr) {
		if e.done || e.op == ergConst || e.op == ergParam || e.op == ergLen {
			return
		}

		emit(e.a)
		emit(e.b)

		e.local = newLocal()
		e.done = true

		push(e.a)
		push(e.b)

		switch e.op {
		case ergAdd:
			c.op(opF64Add)
		case ergSub:
			c.op(opF64Sub)
		case ergMul:
			c.op(opF64Mul)
		case ergMin:
			c.op(opF64Min)
		case ergMax:
			c.op(opF64Max)
		}

		c.localTee(e.local)

		if e.op == ergMin || e.op == ergMax {
			c.op(opDrop)

			return
		}

		c.op(opF64Abs)
		c.f64Const(ergLimit)
		c.op(opF64Gt)
		c.brIf(0)
	}

	for _, ck := range g.checks {
		emit(ck.r.lo)
		emit(ck.r.hi)

		// 0 <= lo
		push(ck.r.lo)
		c.f64Const(0)
		c.op(opF64Lt)
		c.brIf(0)

		// hi < length
		push(ck.r.hi)
		c.localGet(slot[ck.arr] + 1)
		c.op(opF64ConvertI32U)
		c.op(opF64Ge)
		c.brIf(0)
	}

	for _, call := range g.calls {
		for _, arg := range call.args {
			switch {
			case arg == nil:
			case arg.Op == ir.OpConstNum:
				c.f64Const(arg.Num)
			case arg.Op == ir.OpParam && arg.Type.Kind == ir.KindArray:
				c.localGet(slot[arg.Aux])
				c.localGet(slot[arg.Aux] + 1)
			case arg.Op == ir.OpParam:
				c.localGet(slot[arg.Aux])
			case arg.Type.Kind == ir.KindArray:
				// Not read by the callee's ERG (relevant is false).
				c.i32Const(0)
				c.i32Const(0)
			default:
				c.f64Const(0)
			}
		}

		c.call(opCall, funcRef{kind: refERG, index: call.callee})
		c.op(opI32Eqz)
		c.brIf(0)
	}

	c.i32Const(1)
	c.op(opReturn)
	c.end() // $fail
	c.i32Const(0)

	return moduleFunc{sig: sig, locals: locals, body: c}
}
