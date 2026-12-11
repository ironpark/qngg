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
	ergTrunc // a only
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

type ergRange struct {
	lo, hi *ergExpr
	// nan: the value may also be NaN. frac: it may not be an integer.
	nan, frac bool
}

func rng(lo, hi *ergExpr) ergRange { return ergRange{lo: lo, hi: hi} }

// exact reports whether every value of r is an integer (not NaN).
func (r ergRange) exact() bool { return !r.nan && !r.frac }

// flags returns r with the flags of x and y.
func (r ergRange) flags(x, y ergRange) ergRange {
	r.nan = x.nan || y.nan
	r.frac = x.frac || y.frac

	return r
}

// ergCheck is lo >= 0 && hi < length of array parameter arr, or, with arr
// -1, lo > -2^31-1 && hi < 2^31 (ToInt32 truncates).
type ergCheck struct {
	r   ergRange
	arr int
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
	// int32Checks are the ranges ToInt32 is applied to (toInt32).
	int32Checks []ergRange
	refining    map[int]bool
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

		if math.Abs(r) <= ergLimit {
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
	return rng(a.bin(ergAdd, x.lo, y.lo), a.bin(ergAdd, x.hi, y.hi)).flags(x, y)
}

func (a *ergAnalyzer) sub(x, y ergRange) ergRange {
	return rng(a.bin(ergSub, x.lo, y.hi), a.bin(ergSub, x.hi, y.lo)).flags(x, y)
}

func (a *ergAnalyzer) mul(x, y ergRange) ergRange {
	return a.mulBounds(x, y).flags(x, y)
}

func (a *ergAnalyzer) mulBounds(x, y ergRange) ergRange {
	if x.lo == x.hi && y.lo == y.hi {
		p := a.bin(ergMul, x.lo, y.lo)

		return rng(p, p)
	}

	if y.lo == y.hi && isConst(y.lo) {
		x, y = y, x
	}

	if x.lo == x.hi && isConst(x.lo) {
		c := x.lo
		if c.num >= 0 {
			return rng(a.bin(ergMul, c, y.lo), a.bin(ergMul, c, y.hi))
		}

		return rng(a.bin(ergMul, c, y.hi), a.bin(ergMul, c, y.lo))
	}

	p1 := a.bin(ergMul, x.lo, y.lo)
	p2 := a.bin(ergMul, x.lo, y.hi)
	p3 := a.bin(ergMul, x.hi, y.lo)
	p4 := a.bin(ergMul, x.hi, y.hi)

	return rng(
		a.bin(ergMin, a.bin(ergMin, p1, p2), a.bin(ergMin, p3, p4)),
		a.bin(ergMax, a.bin(ergMax, p1, p2), a.bin(ergMax, p3, p4)),
	)
}

func (a *ergAnalyzer) union(x, y ergRange) ergRange {
	return rng(a.bin(ergMin, x.lo, y.lo), a.bin(ergMax, x.hi, y.hi)).flags(x, y)
}

// toInt32 returns the range of ToInt32(x), adding the check that x is
// within (-2^31-1, 2^31), where ToInt32 truncates: a NaN gives 0.
func (a *ergAnalyzer) toInt32(x ergRange) ergRange {
	a.int32Checks = append(a.int32Checks, x)

	lo := a.node(ergExprKey{op: ergTrunc, a: x.lo})
	hi := a.node(ergExprKey{op: ergTrunc, a: x.hi})

	if !x.frac {
		lo, hi = x.lo, x.hi
	}

	if x.nan {
		zero := a.cnst(0)
		lo, hi = a.bin(ergMin, lo, zero), a.bin(ergMax, hi, zero)
	}

	return rng(lo, hi)
}

// rangeAt returns the range of the number v as observed in block use.
func (a *ergAnalyzer) rangeAt(v *ir.Value, use *ir.Block) (ergRange, bool) {
	return a.rangeEdge(v, use, nil)
}

// rangeEdge returns the range of the number v as observed in block use,
// or on its edge to block to when to is not nil.
func (a *ergAnalyzer) rangeEdge(v *ir.Value, use, to *ir.Block) (ergRange, bool) {
	if v.Op == ir.OpPhi && a.byHdr[v.Block.ID] != nil {
		iv := a.iv(v)
		if !iv.ok {
			return ergRange{}, false
		}

		if a.inBody(v.Block, use) {
			return iv.body, true
		}

		return iv.header, true
	}

	if r, ok := a.value(v); ok {
		return r, true
	}

	return a.refine(v, use, to)
}

// value returns the range of v wherever it is observed.
func (a *ergAnalyzer) value(v *ir.Value) (ergRange, bool) {
	key := ergMemoKey{id: v.ID}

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

// refine bounds v, which has no range of its own, by the comparisons the
// paths to use (and its edge to block to) have passed: v < w on the true
// edge of the branch bounds v above by w; on the false edge it bounds v
// below by w, or v is NaN.
func (a *ergAnalyzer) refine(v *ir.Value, use, to *ir.Block) (ergRange, bool) {
	if v.Type != ir.Number || a.refining[v.ID] {
		return ergRange{}, false
	}

	a.refining[v.ID] = true
	defer delete(a.refining, v.ID)

	var (
		lo, hi *ergExpr
		nan    = true
	)

	apply := func(br *ir.Block, taken bool) {
		upper, w, ok := comparedWith(br.Term.Cond, v, taken)
		if !ok {
			return
		}

		r, ok := a.rangeAt(w, br)
		if !ok || r.nan {
			return
		}

		if taken {
			nan = false // a comparison with NaN is false
		}

		if upper {
			hi = a.tighter(ergMin, hi, r.hi)
		} else {
			lo = a.tighter(ergMax, lo, r.lo)
		}
	}

	if to != nil && use.Term.Kind == ir.TermBranch {
		apply(use, to == use.Succs[0])
	}

	// Branches whose one successor, entered only from them, dominates use.
	for b := use.ID; b > 0; {
		d := a.dom.Idom[b]
		if d < 0 {
			break
		}

		db := a.f.Blocks[d]
		if db.Term.Kind == ir.TermBranch {
			for k, s := range db.Succs {
				if len(s.Preds) == 1 && a.dom.Dominates(s.ID, use.ID) {
					apply(db, k == 0)
				}
			}
		}

		b = d
	}

	if lo == nil || hi == nil {
		return ergRange{}, false
	}

	r := rng(lo, hi)
	r.nan, r.frac = nan, true

	return r, true
}

func (a *ergAnalyzer) tighter(op ergOp, cur, e *ergExpr) *ergExpr {
	if cur == nil {
		return e
	}

	return a.bin(op, cur, e)
}

// comparedWith returns w when cond is a comparison of v with w, and
// whether, when cond is taken (true) or not, it bounds v above by w
// (v < w, v <= w) or below (v > w, v >= w; or NaN when not taken).
func comparedWith(cond, v *ir.Value, taken bool) (upper bool, w *ir.Value, ok bool) {
	for cond != nil && cond.Op == ir.OpNot {
		cond, taken = cond.Args[0], !taken
	}

	if cond == nil || len(cond.Args) != 2 {
		return false, nil, false
	}

	switch cond.Op {
	case ir.OpLt, ir.OpLe:
		upper = true
	case ir.OpGt, ir.OpGe:
	default:
		return false, nil, false
	}

	switch v {
	case cond.Args[0]:
		w = cond.Args[1]
	case cond.Args[1]:
		w, upper = cond.Args[0], !upper
	default:
		return false, nil, false
	}

	if !taken {
		upper = !upper
	}

	return upper, w, true
}

func (a *ergAnalyzer) compute(v *ir.Value) (ergRange, bool) {
	if v.Type != ir.Number {
		return ergRange{}, false
	}

	switch v.Op {
	case ir.OpConstNum:
		if math.IsNaN(v.Num) || math.Abs(v.Num) > ergLimit {
			return ergRange{}, false
		}

		c := a.cnst(v.Num + 0)
		r := rng(c, c)
		r.frac = !smallInt(v.Num)

		return r, true
	case ir.OpParam:
		// Checked to be an integer at entry when the ERG reads it.
		p := a.node(ergExprKey{op: ergParam, param: int(v.Aux)})

		return rng(p, p), true
	case ir.OpOr:
		// x | 0
		x, k := v.Args[0], v.Args[1]
		if x.Op == ir.OpConstNum {
			x, k = k, x
		}

		if k.Op != ir.OpConstNum || k.Num != 0 {
			return ergRange{}, false
		}

		r, ok := a.rangeAt(x, v.Block)
		if !ok {
			return ergRange{}, false
		}

		return a.toInt32(r), true
	case ir.OpArrayLen:
		arr := v.Args[0]
		if arr.Op != ir.OpParam {
			return ergRange{}, false
		}

		l := a.node(ergExprKey{op: ergLen, param: int(arr.Aux)})

		return rng(l, l), true
	case ir.OpAdd, ir.OpSub, ir.OpMul, ir.OpNeg:
		return a.arith(v)
	case ir.OpPhi:
		// A merge outside loop headers: the union of the incoming values.
		var r ergRange

		for k, arg := range v.Args {
			x, ok := a.rangeEdge(arg, v.Block.Preds[k], v.Block)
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

func (a *ergAnalyzer) arith(v *ir.Value) (ergRange, bool) {
	x, ok := a.rangeAt(v.Args[0], v.Block)
	if !ok {
		return ergRange{}, false
	}

	if v.Op == ir.OpNeg {
		zero := a.cnst(0)
		r := rng(a.bin(ergSub, zero, x.hi), a.bin(ergSub, zero, x.lo))
		r.nan, r.frac = x.nan, x.frac

		return r, true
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

		return rng(lo, hi)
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

	return st, haveInit && haveStep && st.init.exact()
}

// ivBounded sets the ranges of a phi its loop test bounds, moving toward
// the bound.
func (a *ergAnalyzer) ivBounded(res *ergIV, st ivStep, bd bound) {
	b, ok := a.rangeAt(bd.b, bd.h)
	if !ok || !b.exact() {
		return
	}

	one := a.cnst(1)

	switch {
	case bd.upper && st.kmin >= 0:
		u := b.hi
		if bd.strict {
			u = a.bin(ergSub, u, one)
		}

		res.body = rng(st.init.lo, u)
		res.header = rng(st.init.lo, a.bin(ergMax, st.init.hi, a.bin(ergAdd, u, a.cnst(st.kmax))))

		if st.kmin == 1 && st.kmax == 1 {
			// The body runs at most u - init.lo + 1 times.
			res.trip = a.bin(ergMax, a.cnst(0), a.bin(ergAdd, a.bin(ergSub, u, st.init.lo), one))
		}
	case !bd.upper && st.kmax <= 0:
		lb := b.lo
		if bd.strict {
			lb = a.bin(ergAdd, lb, one)
		}

		res.body = rng(lb, st.init.hi)
		res.header = rng(a.bin(ergMin, st.init.lo, a.bin(ergAdd, lb, a.cnst(st.kmin))), st.init.hi)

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
		f:        f,
		dom:      dom,
		forest:   forest,
		byHdr:    make(map[int]*ir.Loop),
		nodes:    make(map[ergExprKey]*ergExpr),
		memo:     make(map[ergMemoKey]ergRange),
		active:   make(map[ergMemoKey]bool),
		ivs:      make(map[int]*ergIV),
		ints:     make(map[int]bool),
		refining: make(map[int]bool),
	}

	for _, l := range forest.Loops {
		a.byHdr[l.Header] = l
	}

	for _, b := range f.Blocks {
		if !a.block(b, out, ergs, needs) {
			return out
		}
	}

	for _, r := range a.int32Checks {
		out.checks = append(out.checks, ergCheck{r: r, arr: -1})
	}

	// Every number parameter the checks read must be an integer.
	for _, c := range out.checks {
		markLeaves(c.r.lo, out.relevant, a.ints)
		markLeaves(c.r.hi, out.relevant, a.ints)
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
			if !ok || !r.exact() {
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

func markLeaves(e *ergExpr, rel []bool, ints map[int]bool) {
	if e == nil {
		return
	}

	switch e.op {
	case ergParam:
		rel[e.param] = true
		ints[e.param] = true
	case ergLen:
		rel[e.param] = true
	case ergConst:
	default:
		markLeaves(e.a, rel, ints)
		markLeaves(e.b, rel, ints)
	}
}

// buildERGFunc emits $erg for f: (f's Wasm parameters) -> i32, 1 when every
// plain Array access of f and of its callees is in bounds.
func buildERGFunc(mod *ir.Module, f *ir.Func, g *ergFunc) moduleFunc {
	sig := funcSig(f)
	sig.Results = []ValType{I32}

	e := &ergEmitter{c: &code{}, slot: make([]uint32, len(f.Params))}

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
	for _, p := range g.intParams {
		c.localGet(e.slot[p])
		c.op(opF64Trunc)
		c.localGet(e.slot[p])
		c.op(opF64Ne)
		c.brIf(0)
		c.localGet(e.slot[p])
		c.op(opF64Abs)
		c.f64Const(ergLimit)
		c.op(opF64Gt)
		c.brIf(0)
	}

	for _, ck := range g.checks {
		e.check(ck)
	}

	for _, call := range g.calls {
		e.call(mod.Funcs[call.callee], call)
	}

	c.i32Const(1)
	c.op(opReturn)
	c.end() // $fail
	c.i32Const(0)

	return moduleFunc{sig: sig, locals: e.locals, body: c}
}

// ergEmitter emits the body of an $erg function, inside its $fail block.
type ergEmitter struct {
	c      *code
	slot   []uint32 // first Wasm local of each parameter
	next   uint32   // locals after the parameters
	locals []byte
}

// push pushes the value of e, computed earlier.
func (em *ergEmitter) push(e *ergExpr) {
	switch e.op {
	case ergConst:
		em.c.f64Const(e.num)
	case ergParam:
		em.c.localGet(em.slot[e.param])
	case ergLen:
		em.c.localGet(em.slot[e.param] + 1)
		em.c.op(opF64ConvertI32U)
	default:
		em.c.localGet(e.local)
	}
}

// compute computes e and its operands into locals, failing when a value is
// above 2^51 in magnitude.
func (em *ergEmitter) compute(e *ergExpr) {
	if e.done || e.op == ergConst || e.op == ergParam || e.op == ergLen {
		return
	}

	unary := e.op == ergTrunc

	em.compute(e.a)

	if !unary {
		em.compute(e.b)
	}

	e.local = em.next + uint32(len(em.locals))
	e.done = true

	em.locals = append(em.locals, tF64)

	c := em.c
	em.push(e.a)

	if !unary {
		em.push(e.b)
	}

	c.op([...]byte{
		ergAdd: opF64Add, ergSub: opF64Sub, ergMul: opF64Mul,
		ergMin: opF64Min, ergMax: opF64Max, ergTrunc: opF64Trunc,
	}[e.op])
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

func (em *ergEmitter) check(ck ergCheck) {
	c := em.c

	em.compute(ck.r.lo)
	em.compute(ck.r.hi)

	if ck.arr < 0 {
		// -2^31-1 < lo && hi < 2^31
		em.push(ck.r.lo)
		c.f64Const(-(1 << 31) - 1)
		c.op(opF64Le)
		c.brIf(0)
		em.push(ck.r.hi)
		c.f64Const(1 << 31)
		c.op(opF64Ge)
		c.brIf(0)

		return
	}

	// 0 <= lo
	em.push(ck.r.lo)
	c.f64Const(0)
	c.op(opF64Lt)
	c.brIf(0)

	// hi < length
	em.push(ck.r.hi)
	c.localGet(em.slot[ck.arr] + 1)
	c.op(opF64ConvertI32U)
	c.op(opF64Ge)
	c.brIf(0)
}

// call checks the ERG of callee for the arguments of call. The arguments
// its ERG reads are parameters or constants; the others are zeros.
func (em *ergEmitter) call(callee *ir.Func, call ergCall) {
	c := em.c

	for i, p := range callee.Params {
		var arg *ir.Value
		if i < len(call.args) {
			arg = call.args[i]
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

	c.call(opCall, funcRef{kind: refERG, index: call.callee})
	c.op(opI32Eqz)
	c.brIf(0)
}
