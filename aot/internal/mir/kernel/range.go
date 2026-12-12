package kernel

import (
	"math"
	"slices"

	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/mir"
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

// Limit bounds the magnitude of every value an ERG computes.
const Limit = 1 << 51

type ergOp uint8

const (
	Const ergOp = iota
	Param       // number parameter (checked to be an integer)
	Len         // length of an array parameter
	Add
	Sub
	Mul
	Min
	Max
	Trunc // a only
)

// Expr is a hash-consed expression over the entry values.
type Expr struct {
	Op    ergOp
	Num   float64 // Const
	Param int     // Param, Len
	A, B  *Expr
}

type ergExprKey struct {
	Op    ergOp
	bits  uint64
	Param int
	A, B  *Expr
}

type ergRange struct {
	Lo, Hi *Expr
	// nan: the value may also be NaN. frac: it may not be an integer.
	nan, frac bool
}

func rng(lo, hi *Expr) ergRange { return ergRange{Lo: lo, Hi: hi} }

// exact reports whether every value of r is an integer (not NaN).
func (r ergRange) exact() bool { return !r.nan && !r.frac }

// flags returns r with the flags of x and y.
func (r ergRange) flags(x, y ergRange) ergRange {
	r.nan = x.nan || y.nan
	r.frac = x.frac || y.frac

	return r
}

// Check is lo >= 0 && hi < length of array parameter arr, or, with arr
// -1, lo > -2^31-1 && hi < 2^31 (ToInt32 truncates).
type Check struct {
	R   ergRange
	Arr int
}

type Call struct {
	Callee int
	Args   []*ir.Value
}

// Guard is the ERG of one function.
type Guard struct {
	OK     bool
	Checks []Check
	Calls  []Call
	// relevant marks the parameters the ERG reads: callers must pass them
	// entry values.
	relevant []bool
	// IntParams are the number parameters that must be integers.
	IntParams []int
}

// ergAnalyzer computes the ERG of one function.
type ergAnalyzer struct {
	f      *Graph
	dom    *mir.DomTree
	byHdr  map[int]*mir.Loop
	nodes  map[ergExprKey]*Expr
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
	trip *Expr
}

func (a *ergAnalyzer) node(k ergExprKey) *Expr {
	if n, ok := a.nodes[k]; ok {
		return n
	}

	n := &Expr{Op: k.Op, Num: math.Float64frombits(k.bits), Param: k.Param, A: k.A, B: k.B}
	a.nodes[k] = n

	return n
}

func (a *ergAnalyzer) cnst(x float64) *Expr {
	return a.node(ergExprKey{Op: Const, bits: math.Float64bits(x)})
}

func isConst(e *Expr) bool { return e.Op == Const }

func smallInt(x float64) bool { return x == math.Trunc(x) && math.Abs(x) <= Limit }

func (a *ergAnalyzer) bin(op ergOp, x, y *Expr) *Expr {
	if isConst(x) && isConst(y) {
		var r float64

		switch op {
		case Add:
			r = x.Num + y.Num
		case Sub:
			r = x.Num - y.Num
		case Mul:
			r = x.Num * y.Num
		case Min:
			r = math.Min(x.Num, y.Num)
		case Max:
			r = math.Max(x.Num, y.Num)
		}

		if math.Abs(r) <= Limit {
			return a.cnst(r + 0) // no -0
		}
	}

	switch {
	case op == Add && isConst(y) && y.Num == 0, op == Sub && isConst(y) && y.Num == 0,
		op == Mul && isConst(y) && y.Num == 1:
		return x
	case op == Add && isConst(x) && x.Num == 0, op == Mul && isConst(x) && x.Num == 1:
		return y
	case (op == Min || op == Max) && x == y:
		return x
	}

	return a.node(ergExprKey{Op: op, A: x, B: y})
}

func (a *ergAnalyzer) add(x, y ergRange) ergRange {
	return rng(a.bin(Add, x.Lo, y.Lo), a.bin(Add, x.Hi, y.Hi)).flags(x, y)
}

func (a *ergAnalyzer) sub(x, y ergRange) ergRange {
	return rng(a.bin(Sub, x.Lo, y.Hi), a.bin(Sub, x.Hi, y.Lo)).flags(x, y)
}

func (a *ergAnalyzer) mul(x, y ergRange) ergRange {
	return a.mulBounds(x, y).flags(x, y)
}

func (a *ergAnalyzer) mulBounds(x, y ergRange) ergRange {
	if x.Lo == x.Hi && y.Lo == y.Hi {
		p := a.bin(Mul, x.Lo, y.Lo)

		return rng(p, p)
	}

	if y.Lo == y.Hi && isConst(y.Lo) {
		x, y = y, x
	}

	if x.Lo == x.Hi && isConst(x.Lo) {
		c := x.Lo
		if c.Num >= 0 {
			return rng(a.bin(Mul, c, y.Lo), a.bin(Mul, c, y.Hi))
		}

		return rng(a.bin(Mul, c, y.Hi), a.bin(Mul, c, y.Lo))
	}

	p1 := a.bin(Mul, x.Lo, y.Lo)
	p2 := a.bin(Mul, x.Lo, y.Hi)
	p3 := a.bin(Mul, x.Hi, y.Lo)
	p4 := a.bin(Mul, x.Hi, y.Hi)

	return rng(
		a.bin(Min, a.bin(Min, p1, p2), a.bin(Min, p3, p4)),
		a.bin(Max, a.bin(Max, p1, p2), a.bin(Max, p3, p4)),
	)
}

func (a *ergAnalyzer) union(x, y ergRange) ergRange {
	return rng(a.bin(Min, x.Lo, y.Lo), a.bin(Max, x.Hi, y.Hi)).flags(x, y)
}

// toInt32 returns the range of ToInt32(x), adding the check that x is
// within (-2^31-1, 2^31), where ToInt32 truncates: a NaN gives 0.
func (a *ergAnalyzer) toInt32(x ergRange) ergRange {
	a.int32Checks = append(a.int32Checks, x)

	lo := a.node(ergExprKey{Op: Trunc, A: x.Lo})
	hi := a.node(ergExprKey{Op: Trunc, A: x.Hi})

	if !x.frac {
		lo, hi = x.Lo, x.Hi
	}

	if x.nan {
		zero := a.cnst(0)
		lo, hi = a.bin(Min, lo, zero), a.bin(Max, hi, zero)
	}

	return rng(lo, hi)
}

// rangeAt returns the range of the number v as observed in block use.
func (a *ergAnalyzer) rangeAt(v *mir.Value, use *mir.Block) (ergRange, bool) {
	return a.rangeEdge(v, use, nil)
}

// rangeEdge returns the range of the number v as observed in block use,
// or on its edge to block to when to is not nil.
func (a *ergAnalyzer) rangeEdge(v *mir.Value, use, to *mir.Block) (ergRange, bool) {
	if v.Op == mir.OpPhi && a.byHdr[v.Block.ID] != nil {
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
func (a *ergAnalyzer) value(v *mir.Value) (ergRange, bool) {
	key := ergMemoKey{id: v.ID}

	if r, ok := a.memo[key]; ok {
		return r, r.Lo != nil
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
func (a *ergAnalyzer) refine(v *mir.Value, use, to *mir.Block) (ergRange, bool) {
	if v.Type != mir.TNumber || a.refining[v.ID] {
		return ergRange{}, false
	}

	a.refining[v.ID] = true
	defer delete(a.refining, v.ID)

	var (
		lo, hi *Expr
		nan    = true
	)

	apply := func(br *mir.Block, taken bool) {
		upper, w, ok := comparedWith(br.Term.Args[0], v, taken)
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
			hi = a.tighter(Min, hi, r.Hi)
		} else {
			lo = a.tighter(Max, lo, r.Lo)
		}
	}

	if to != nil && use.Term.Kind == mir.TermBranch {
		apply(use, to == use.Succs[0])
	}

	// Branches whose one successor, entered only from them, dominates use.
	for b := use.ID; b > 0; {
		d := a.dom.Idom[b]
		if d < 0 {
			break
		}

		db := a.f.Blocks[d]
		if db.Term.Kind == mir.TermBranch {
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

func (a *ergAnalyzer) tighter(op ergOp, cur, e *Expr) *Expr {
	if cur == nil {
		return e
	}

	return a.bin(op, cur, e)
}

// comparedWith returns w when cond is a comparison of v with w, and
// whether, when cond is taken (true) or not, it bounds v above by w
// (v < w, v <= w) or below (v > w, v >= w; or NaN when not taken).
func comparedWith(cond, v *mir.Value, taken bool) (upper bool, w *mir.Value, ok bool) {
	for cond != nil && cond.Op == mir.OpKernelScalar && ir.Op(cond.Aux) == ir.OpNot {
		cond, taken = cond.Args[0], !taken
	}

	if cond == nil || cond.Op != mir.OpF64Cmp {
		return false, nil, false
	}

	switch mir.CompareOp(cond.Aux) {
	case mir.CmpLt, mir.CmpLte:
		upper = true
	case mir.CmpGt, mir.CmpGte:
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

func (a *ergAnalyzer) compute(v *mir.Value) (ergRange, bool) {
	if v.Type != mir.TNumber {
		return ergRange{}, false
	}

	switch v.Op {
	case mir.OpConstFloat64:
		if math.IsNaN(number(v)) || math.Abs(number(v)) > Limit {
			return ergRange{}, false
		}

		c := a.cnst(number(v) + 0)
		r := rng(c, c)
		r.frac = !smallInt(number(v))

		return r, true
	case mir.OpParam:
		// Checked to be an integer at entry when the ERG reads it.
		p := a.node(ergExprKey{Op: Param, Param: int(v.Aux)})

		return rng(p, p), true
	case mir.OpKernelScalar:
		if ir.Op(v.Aux) == ir.OpNeg {
			return a.arith(v)
		}

		if ir.Op(v.Aux) != ir.OpOr {
			return ergRange{}, false
		}

		// x | 0
		x, k := v.Args[0], v.Args[1]
		if x.Op == mir.OpConstFloat64 {
			x, k = k, x
		}

		if k.Op != mir.OpConstFloat64 || number(k) != 0 {
			return ergRange{}, false
		}

		r, ok := a.rangeAt(x, v.Block)
		if !ok {
			return ergRange{}, false
		}

		return a.toInt32(r), true
	case mir.OpKernelLen:
		arr := v.Args[0]
		if arr.Op != mir.OpCheckNumElems && arr.Op != mir.OpCheckFloat64Array {
			return ergRange{}, false
		}

		l := a.node(ergExprKey{Op: Len, Param: int(arr.Aux)})

		return rng(l, l), true
	case mir.OpF64Arith:
		if mir.BinaryOp(v.Aux) == mir.BinDiv {
			return ergRange{}, false
		}

		return a.arith(v)
	case mir.OpPhi:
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

func (a *ergAnalyzer) arith(v *mir.Value) (ergRange, bool) {
	x, ok := a.rangeAt(v.Args[0], v.Block)
	if !ok {
		return ergRange{}, false
	}

	if v.Op == mir.OpKernelScalar {
		zero := a.cnst(0)
		r := rng(a.bin(Sub, zero, x.Hi), a.bin(Sub, zero, x.Lo))
		r.nan, r.frac = x.nan, x.frac

		return r, true
	}

	y, ok := a.rangeAt(v.Args[1], v.Block)
	if !ok {
		return ergRange{}, false
	}

	switch mir.BinaryOp(v.Aux) {
	case mir.BinAdd:
		return a.add(x, y), true
	case mir.BinSub:
		return a.sub(x, y), true
	default:
		return a.mul(x, y), true
	}
}

// loopEntry returns the successor of header h inside its loop, when it has
// exactly one such successor, reached only from h.
func (a *ergAnalyzer) loopEntry(h *mir.Block) *mir.Block {
	l := a.byHdr[h.ID]
	if l == nil || h.Term.Kind != mir.TermBranch {
		return nil
	}

	var in *mir.Block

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
func (a *ergAnalyzer) inBody(h, use *mir.Block) bool {
	in := a.loopEntry(h)

	return in != nil && a.dom.Dominates(in.ID, use.ID)
}

// stepOf returns k when v is phi + k for an integer constant k.
func stepOf(v, phi *mir.Value, depth int) (float64, bool) {
	if v == phi {
		return 0, true
	}

	if depth > 8 || v.Op != mir.OpF64Arith {
		return 0, false
	}

	x, y := v.Args[0], v.Args[1]

	switch mir.BinaryOp(v.Aux) {
	case mir.BinAdd:
		if x.Op == mir.OpConstFloat64 {
			x, y = y, x
		}

		if y.Op != mir.OpConstFloat64 || !smallInt(number(y)) {
			return 0, false
		}

		k, ok := stepOf(x, phi, depth+1)

		return k + number(y), ok && smallInt(k+number(y))
	case mir.BinSub:
		if y.Op != mir.OpConstFloat64 || !smallInt(number(y)) {
			return 0, false
		}

		k, ok := stepOf(x, phi, depth+1)

		return k - number(y), ok && smallInt(k-number(y))
	default:
		return 0, false
	}
}

// bound describes the test of a loop header on one of its phis, as it holds
// in the loop body: phi < B, phi <= B, phi > B or phi >= B.
type bound struct {
	upper  bool // phi < B or phi <= B
	strict bool
	b      *mir.Value
	h      *mir.Block // the loop header
}

// headerBound returns the test of header h on phi, if h's branch compares
// phi with another value and the loop body is one branch of it.
func (a *ergAnalyzer) headerBound(h *mir.Block, phi *mir.Value) (bound, bool) {
	in := a.loopEntry(h)
	if in == nil {
		return bound{}, false
	}

	c := h.Term.Args[0]
	if c == nil || c.Op != mir.OpF64Cmp {
		return bound{}, false
	}

	var upper, strict bool

	switch mir.CompareOp(c.Aux) {
	case mir.CmpLt:
		upper, strict = true, true
	case mir.CmpLte:
		upper, strict = true, false
	case mir.CmpGt:
		upper, strict = false, true
	case mir.CmpGte:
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
func (a *ergAnalyzer) iv(phi *mir.Value) *ergIV {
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

	steps := func(n *Expr) ergRange {
		lo, hi := st.init.Lo, st.init.Hi
		if st.kmin < 0 {
			lo = a.bin(Add, lo, a.bin(Mul, a.cnst(st.kmin), n))
		}

		if st.kmax > 0 {
			hi = a.bin(Add, hi, a.bin(Mul, a.cnst(st.kmax), n))
		}

		return rng(lo, hi)
	}

	// After k back edges the phi is init + k*step: k <= trip-1 in the body,
	// k <= trip at the header.
	res.body = steps(a.bin(Max, a.cnst(0), a.bin(Sub, trip, a.cnst(1))))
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
func (a *ergAnalyzer) ivSteps(phi *mir.Value) (ivStep, bool) {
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
		u := b.Hi
		if bd.strict {
			u = a.bin(Sub, u, one)
		}

		res.body = rng(st.init.Lo, u)
		res.header = rng(st.init.Lo, a.bin(Max, st.init.Hi, a.bin(Add, u, a.cnst(st.kmax))))

		if st.kmin == 1 && st.kmax == 1 {
			// The body runs at most u - init.Lo + 1 times.
			res.trip = a.bin(Max, a.cnst(0), a.bin(Add, a.bin(Sub, u, st.init.Lo), one))
		}
	case !bd.upper && st.kmax <= 0:
		lb := b.Lo
		if bd.strict {
			lb = a.bin(Add, lb, one)
		}

		res.body = rng(lb, st.init.Hi)
		res.header = rng(a.bin(Min, st.init.Lo, a.bin(Add, lb, a.cnst(st.kmin))), st.init.Hi)

		if st.kmin == -1 && st.kmax == -1 {
			res.trip = a.bin(Max, a.cnst(0), a.bin(Add, a.bin(Sub, st.init.Hi, lb), one))
		}
	default:
		return
	}

	res.ok = true
}

// tripCount returns a bound on the body executions of the loop at header
// h, from a unit-step phi its test bounds.
func (a *ergAnalyzer) tripCount(h *mir.Block) *Expr {
	for _, p := range h.Phis {
		if p.Type != mir.TNumber {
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

// Analyze computes the ERG of f. ergs holds the ERGs of the functions f
// calls that access plain Arrays (needs), or nil for the others.
func Analyze(f *Graph, ergs []*Guard, needs []bool) *Guard {
	out := &Guard{relevant: make([]bool, len(f.source.Params))}

	if f.loopErr != nil {
		return out
	}

	a := &ergAnalyzer{
		f:        f,
		dom:      f.dom,
		byHdr:    make(map[int]*mir.Loop),
		nodes:    make(map[ergExprKey]*Expr),
		memo:     make(map[ergMemoKey]ergRange),
		active:   make(map[ergMemoKey]bool),
		ivs:      make(map[int]*ergIV),
		ints:     make(map[int]bool),
		refining: make(map[int]bool),
	}

	for _, l := range f.forest.Loops {
		a.byHdr[l.Header] = l
	}

	for _, b := range f.Blocks {
		if !a.block(b, out, ergs, needs) {
			return out
		}
	}

	for _, r := range a.int32Checks {
		out.Checks = append(out.Checks, Check{R: r, Arr: -1})
	}

	// Every number parameter the checks read must be an integer.
	for _, c := range out.Checks {
		markLeaves(c.R.Lo, out.relevant, a.ints)
		markLeaves(c.R.Hi, out.relevant, a.ints)
	}

	for p := range a.ints {
		out.relevant[p] = true
		out.IntParams = append(out.IntParams, p)
	}

	slices.Sort(out.IntParams)
	out.OK = true

	return out
}

// block adds the checks and callee ERGs of b to out, or returns false.
func (a *ergAnalyzer) block(b *mir.Block, out *Guard, ergs []*Guard, needs []bool) bool {
	for _, v := range b.Insts {
		switch v.Op {
		case mir.OpLoadElemF64, mir.OpStoreElemF64:
			arr := v.Args[0]
			if a.f.plainIdx == nil && a.f.origin[v].Args[0].Type.Elem != ir.ElemValue {
				continue
			}

			if arr.Op != mir.OpCheckNumElems {
				return false
			}

			r, ok := a.rangeAt(v.Args[1], b)
			if !ok || !r.exact() {
				return false
			}

			out.relevant[arr.Aux] = true
			out.Checks = append(out.Checks, Check{R: r, Arr: int(arr.Aux)})
		case mir.OpKernelCall:
			if !a.call(out, int(v.Aux), v.Args, ergs, needs) {
				return false
			}
		}
	}

	return b.Term.Kind != mir.TermTailCall || a.call(out, int(b.Term.Aux), b.Term.Args, ergs, needs)
}

// call adds the ERG of a call to out: the callee's ERG, given args, which
// must be entry values where the callee's ERG reads them.
func (a *ergAnalyzer) call(out *Guard, callee int, args []*mir.Value, ergs []*Guard, needs []bool) bool {
	if !needs[callee] {
		return true
	}

	g := ergs[callee]
	if g == nil || !g.OK {
		return false
	}

	for i, arg := range args {
		if i >= len(g.relevant) || !g.relevant[i] {
			continue
		}

		if arg == nil {
			return false
		}

		switch arg.Op {
		case mir.OpConstFloat64:
			continue
		case mir.OpParam, mir.OpCheckNumElems, mir.OpCheckFloat64Array:
			out.relevant[arg.Aux] = true

			if arg.Type == mir.TNumber {
				a.ints[int(arg.Aux)] = true
			}
		default:
			return false
		}
	}

	lowered := make([]*ir.Value, len(args))
	for i, arg := range args {
		if arg != nil && (arg.Op == mir.OpCheckNumElems || arg.Op == mir.OpCheckFloat64Array) {
			arg = arg.Args[0]
		}

		lowered[i] = a.f.origin[arg]
	}

	out.Calls = append(out.Calls, Call{Callee: callee, Args: lowered})

	return true
}

func markLeaves(e *Expr, rel []bool, ints map[int]bool) {
	if e == nil {
		return
	}

	switch e.Op {
	case Param:
		rel[e.Param] = true
		ints[e.Param] = true
	case Len:
		rel[e.Param] = true
	case Const:
	default:
		markLeaves(e.A, rel, ints)
		markLeaves(e.B, rel, ints)
	}
}
