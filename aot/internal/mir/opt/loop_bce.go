package opt

import (
	"math"
	"slices"

	"github.com/ironpark/qngg/aot/internal/mir"
)

// Bounds check elimination for a versioned loop (baseline's
// loopver_bce.go, on SSA): when the loop's trip test bounds its iteration
// count and an element index is an induction variable plus a constant,
// one check at the entry (OpLoopRangeOK) covers every index the loop can
// use, and the in-loop index checks go. A failing range check runs the
// generic version, which is what makes the loops that would read or
// write past the end (Crypto's am3 appending to its result) run Tier 1's
// code rather than deopt in the middle.
//
// A countdown fill (for (i = n; --i >= 0;) a[i] = x, writing every index
// below n once and reading nothing of a) whose array is shorter than n
// is pre-extended first (OpArrayPreExtend): QuickJS keeps an array fast
// only while it grows by appending, and the fill's first store past the
// end would make it sparse, and every later loop over it slow (Tier 1
// does the same, and Crypto needs it).

// iv is an induction variable of the fast version: an int32 header phi
// that every back edge steps by a constant.
type iv struct {
	phi   *mir.Value
	step  int64
	entry *mir.Value // its value entering the loop
}

// rangeKey is an array and an induction variable indexing it.
type rangeKey struct {
	arr *mir.Value
	q   *iv
}

// ranges replaces the in-loop index checks it can prove by entry range
// checks.
func (lp *loopPlan) ranges() {
	ivs := lp.inductionVars()
	if len(ivs) == 0 {
		return
	}

	t := lp.tripTest(ivs)
	if t == nil {
		return
	}

	lp.tripOverflow(t)

	dom := lp.domInLoop()

	type group struct {
		dmin, dmax int64
		guards     []*mir.Block
	}

	groups := map[rangeKey]*group{}
	ranged := map[*mir.Block]bool{}

	var order []rangeKey

	for _, b := range lp.liveBlocks() {
		if b.Term.Kind != mir.TermBranch || deoptSucc(b) != 1 || !dom(t.stay, b) {
			continue
		}

		c := b.Term.Args[0]
		if c.Op != mir.OpIndexOK || lp.inL[c.Args[1].Block] {
			continue
		}

		arr := lp.arrayOfCount(c.Args[1])
		q, d, ok := lp.ivOffset(ivs, c.Args[0], 0)

		if arr == nil || !ok || d < math.MinInt16 || d > math.MaxInt16 || q.step < math.MinInt8 || q.step > math.MaxInt8 {
			continue
		}

		k := rangeKey{arr, q}

		g := groups[k]
		if g == nil {
			g = &group{dmin: d, dmax: d}
			groups[k] = g
			order = append(order, k)
		}

		g.dmin, g.dmax = min(g.dmin, d), max(g.dmax, d)
		g.guards = append(g.guards, b)
		ranged[b] = true
	}

	fill := lp.countdownFill(ivs, t, dom, ranged)

	// The fill's pre-extension writes the array: every other range is
	// checked first (an aliasing array would otherwise see the zeros).
	for pass := range 2 {
		for _, k := range order {
			if (k.arr == fill) != (pass == 1) {
				continue
			}

			g := groups[k]
			cnt := lp.rw.storage[k.arr][0]

			if pass == 1 {
				cnt = lp.preExtend(fill, t)
			}

			rg := mir.LoopRange{Cmp: t.cmp, Step: int8(t.p.step), QStep: int8(k.q.step), C: int8(t.c),
				DMin: int16(g.dmin), DMax: int16(g.dmax)}
			e := lp.entry
			e.guard(e.val(mir.OpLoopRangeOK, rg.Pack(), t.p.entry, t.bound, k.q.entry, cnt))

			for _, b := range g.guards {
				removeSucc(b, 1)
				b.SetTerm(mir.Term{Kind: mir.TermJump, PC: -1, Site: -1})

				lp.o.Stats.Guards--
			}

			lp.o.Stats.Ranges++
		}
	}

	lp.stepsOf(order, ivs, t, dom)
}

// stepsOf drops the step overflow checks of the ranged induction
// variables (the keys' q; every one under StepsUnranged).
func (lp *loopPlan) stepsOf(keys []rangeKey, ivs map[*mir.Value]*iv, t *trip, dom func(a, b *mir.Block) bool) {
	var stepped []*iv

	for _, k := range keys {
		if !slices.Contains(stepped, k.q) {
			stepped = append(stepped, k.q)
			lp.rangedSteps(k.q, t, dom)
		}
	}

	if lp.o.StepsUnranged {
		for _, q := range ivs {
			lp.rangedSteps(q, t, dom)
		}
	}
}

// rangedSteps drops the overflow checks of the steps of q, an induction
// variable an entry range check covers, in the iterations the trip test
// lets in. Such an iteration starts with q+dmin >= 0 and q+dmax below
// the array's count, and a fast array's count is below 2^29 (its
// JSValues fill at most the wasm32 address space), so q+step (|step| <
// 2^7, |d| < 2^15) is an int32. Crypto's am3 steps two such variables
// besides its trip variable (Tier 1.5 checks neither).
func (lp *loopPlan) rangedSteps(q *iv, t *trip, dom func(a, b *mir.Block) bool) {
	if q == t.p {
		return // tripOverflow
	}

	for k, pred := range lp.h.Preds {
		u := q.phi.Args[k]
		if !lp.inL[pred] || u.Op != mir.OpI32Arith {
			continue
		}

		if g := lp.overflowGuard(u); g != nil && dom(t.stay, g) {
			removeSucc(g, 1)
			g.SetTerm(mir.Term{Kind: mir.TermJump, PC: -1, Site: -1})

			lp.o.Stats.Guards--
		}
	}
}

// tripOverflow replaces the in-loop overflow checks of the trip
// variable's steps with entry checks. In every iteration after the
// first, the phi is one step past a value that passed the trip test, so
// its step stays within bound-d+2*step; in the first, the step is from
// the entry value.
func (lp *loopPlan) tripOverflow(t *trip) {
	p, s := t.p, t.p.step

	// The tightest bound on a step of a later iteration, relative to
	// the trip bound: phi+d cmp bound held one step before.
	rel := -t.c + 2*s

	switch t.cmp {
	case mir.CmpGt:
		rel++
	case mir.CmpLt:
		rel--
	default:
	}

	e := lp.entry

	for k, pred := range lp.h.Preds {
		u := p.phi.Args[k]
		if !lp.inL[pred] || u.Op != mir.OpI32Arith {
			continue
		}

		g := lp.overflowGuard(u)
		if g == nil {
			continue
		}

		// The first step, from the entry value.
		e.guard(e.val(mir.OpI32ArithOK, int64(mir.BinAdd), p.entry, lp.rw.c32(s)))

		// Later steps: bound+rel must not pass the int32 limit the steps
		// head to (rel pointing the other way, it cannot).
		if b, ok := i32Const(t.bound); ok {
			if x := b + rel; x < math.MinInt32 || x > math.MaxInt32 {
				return
			}
		} else if s < 0 && rel < 0 || s > 0 && rel > 0 {
			e.guard(e.val(mir.OpI32ArithOK, int64(mir.BinAdd), t.bound, lp.rw.c32(rel)))
		}

		removeSucc(g, 1)
		g.SetTerm(mir.Term{Kind: mir.TermJump, PC: -1, Site: -1})

		lp.o.Stats.Guards--
		lp.o.Stats.Hoisted++
	}
}

// overflowGuard returns the block whose branch checks int32 arithmetic
// u for overflow, deopting when it fails.
func (lp *loopPlan) overflowGuard(u *mir.Value) *mir.Block {
	for _, b := range lp.liveBlocks() {
		if b.Term.Kind != mir.TermBranch || deoptSucc(b) != 1 {
			continue
		}

		c := b.Term.Args[0]
		if c.Op == mir.OpI32ArithOK && c.Aux == u.Aux && c.Args[0] == u.Args[0] && c.Args[1] == u.Args[1] {
			return b
		}
	}

	return nil
}

// arrayOfCount returns the array whose entry count is cnt.
func (lp *loopPlan) arrayOfCount(cnt *mir.Value) *mir.Value {
	for a, s := range lp.rw.storage {
		if s[0] == cnt {
			return a
		}
	}

	return nil
}

// inductionVars returns the fast version's induction variables.
func (lp *loopPlan) inductionVars() map[*mir.Value]*iv {
	ivs := map[*mir.Value]*iv{}

	for _, p := range lp.h.Phis {
		if p.Rep != mir.RepInt32 {
			continue
		}

		v := &iv{phi: p}
		ok := true

		for k, pred := range lp.h.Preds {
			x := p.Args[k]
			if !lp.inL[pred] {
				v.entry = x

				continue
			}

			s, isStep := stepOf(p, x)
			if !isStep || v.step != 0 && s != v.step || s == 0 {
				ok = false

				break
			}

			v.step = s
		}

		if ok && v.entry != nil && v.step != 0 {
			ivs[p] = v
		}
	}

	return ivs
}

// stepOf returns c when x is p+c (an int32 add or sub of a constant).
func stepOf(p, x *mir.Value) (int64, bool) {
	if x.Op != mir.OpI32Arith || x.Args[0] != p {
		return 0, false
	}

	c, ok := i32Const(x.Args[1])
	if !ok {
		return 0, false
	}

	switch mir.BinaryOp(x.Aux) {
	case mir.BinAdd:
		return c, true
	case mir.BinSub:
		return -c, true
	default:
		return 0, false
	}
}

// i32Const returns the value of an unboxed int32 constant.
func i32Const(x *mir.Value) (int64, bool) {
	if x.Op == mir.OpUnboxInt32 && x.Args[0].Op == mir.OpConstInt32 {
		return x.Args[0].Aux, true
	}

	return 0, false
}

// ivOffset returns (q, d) when x is q's phi plus d within an iteration.
func (lp *loopPlan) ivOffset(ivs map[*mir.Value]*iv, x *mir.Value, depth int) (*iv, int64, bool) {
	if v := ivs[x]; v != nil {
		return v, 0, true
	}

	if depth > 4 || x.Op != mir.OpI32Arith {
		return nil, 0, false
	}

	switch mir.BinaryOp(x.Aux) {
	case mir.BinAdd:
		if c, ok := i32Const(x.Args[1]); ok {
			q, d, ok := lp.ivOffset(ivs, x.Args[0], depth+1)

			return q, d + c, ok
		}

		if c, ok := i32Const(x.Args[0]); ok {
			q, d, ok := lp.ivOffset(ivs, x.Args[1], depth+1)

			return q, d + c, ok
		}
	case mir.BinSub:
		if c, ok := i32Const(x.Args[1]); ok {
			q, d, ok := lp.ivOffset(ivs, x.Args[0], depth+1)

			return q, d - c, ok
		}
	default:
	}

	return nil, 0, false
}

// trip is a versioned loop's trip test: it stays in the loop while
// p+c cmp bound, in block at, whose successor in the loop is stay.
type trip struct {
	at, stay *mir.Block
	p        *iv
	c        int64
	cmp      mir.CompareOp
	bound    *mir.Value
}

// tripTest finds the loop's trip test: a branch on an int32 comparison of
// an induction variable stepping by 1 with an invariant, in a block that
// runs on every iteration, exiting the loop on one side.
func (lp *loopPlan) tripTest(ivs map[*mir.Value]*iv) *trip {
	dom := lp.domInLoop()
	latches := lp.latches()

	for _, b := range lp.liveBlocks() {
		if b.Term.Kind != mir.TermBranch || b.Succs[0] == b.Succs[1] || b.Term.Args[0].Op != mir.OpI32Cmp {
			continue
		}

		every := true
		for _, l := range latches {
			every = every && dom(b, l)
		}

		if t := lp.tripAt(ivs, b); every && t != nil {
			return t
		}
	}

	return nil
}

// tripAt returns the trip test b's branch makes, or nil.
func (lp *loopPlan) tripAt(ivs map[*mir.Value]*iv, b *mir.Block) *trip {
	c := b.Term.Args[0]

	in0, in1 := lp.inL[b.Succs[0]], lp.inL[b.Succs[1]]
	if in0 == in1 || b.Succs[0].Term.Kind == mir.TermDeopt || b.Succs[1].Term.Kind == mir.TermDeopt {
		return nil
	}

	cmp := mir.CompareOp(c.Aux)
	x, y := c.Args[0], c.Args[1]

	if !lp.inL[x.Block] {
		// bound cmp e: e swapped-cmp bound.
		x, y = y, x
		cmp = swapCmp(cmp)
	}

	stay := b.Succs[0]
	if !in0 {
		stay = b.Succs[1]
		cmp = negateCmp(cmp)
	}

	// What stay dominates runs after a test that passed in the same
	// iteration only if the test is stay's sole way in (a do-while's test
	// branches back to the header, which the entry reaches too).
	if !lp.inL[x.Block] || lp.inL[y.Block] || cmp > mir.CmpGte || len(stay.Preds) != 1 {
		return nil
	}

	p, d, ok := lp.ivOffset(ivs, x, 0)
	if !ok || d < math.MinInt8 || d > math.MaxInt8 {
		return nil
	}

	up := cmp == mir.CmpLt || cmp == mir.CmpLte
	if up && p.step != 1 || !up && p.step != -1 {
		return nil
	}

	return &trip{at: b, stay: stay, p: p, c: d, cmp: cmp, bound: y}
}

// swapCmp is the comparison with its operands swapped.
func swapCmp(c mir.CompareOp) mir.CompareOp {
	switch c {
	case mir.CmpLt:
		return mir.CmpGt
	case mir.CmpLte:
		return mir.CmpGte
	case mir.CmpGt:
		return mir.CmpLt
	case mir.CmpGte:
		return mir.CmpLte
	default:
		return c
	}
}

// negateCmp is the comparison's negation on int32s.
func negateCmp(c mir.CompareOp) mir.CompareOp {
	switch c {
	case mir.CmpLt:
		return mir.CmpGte
	case mir.CmpLte:
		return mir.CmpGt
	case mir.CmpGt:
		return mir.CmpLte
	case mir.CmpGte:
		return mir.CmpLt
	case mir.CmpEq:
		return mir.CmpNeq
	default:
		return mir.CmpEq
	}
}

// countdownFill returns the array of a countdown fill: the loop counts
// its trip variable down to 0 (stay while p+c >= 0), stores to the array
// at p+c on every iteration and does nothing else with it, and leaves
// only through its trip test (its bounds checks become entry range
// checks, and it may not deopt otherwise), so it writes every index below
// p0+c+1 exactly once.
func (lp *loopPlan) countdownFill(
	ivs map[*mir.Value]*iv, t *trip, dom func(a, b *mir.Block) bool, ranged map[*mir.Block]bool,
) *mir.Value {
	// A length read (including through an alias) must see the original
	// length on the first iteration and the extended one thereafter.
	if lp.readsLength || t.cmp != mir.CmpGte || t.p.step != -1 {
		return nil
	}

	if b, ok := i32Const(t.bound); !ok || b != 0 || !lp.fillExits(t, ranged) {
		return nil
	}

	var (
		arr    *mir.Value
		stores int
	)

	uses := map[*mir.Value]int{}

	for _, b := range lp.liveBlocks() {
		for _, v := range b.Insts {
			switch v.Op {
			case mir.OpStoreElem:
				q, d, ok := lp.ivOffset(ivs, v.Args[2], 0)

				every := true
				for _, l := range lp.latches() {
					every = every && dom(b, l)
				}

				if !ok || q != t.p || d != t.c || !every || arr != nil && arr != v.Args[0] {
					uses[v.Args[0]]++
				}

				arr = v.Args[0]
				stores++
			case mir.OpElemIsI32, mir.OpLoadElem, mir.OpLoadElemI32, mir.OpLoadElemNum:
				uses[v.Args[0]]++
			default:
			}
		}
	}

	if arr == nil || stores != 1 || uses[arr] != 0 {
		return nil
	}

	if lp.fillState = lp.entryState(); lp.fillState == nil {
		return nil
	}

	return arr
}

// fillExits reports whether a countdown fill leaves only through its
// trip test. The array is extended before the loop runs: nothing in it
// may deopt, the interpreter would see the extension before the
// iteration that makes it (the entry range checks replace the bounds
// checks, ranged).
func (lp *loopPlan) fillExits(t *trip, ranged map[*mir.Block]bool) bool {
	for _, b := range lp.liveBlocks() {
		if b.Term.Kind != mir.TermJump && b.Term.Kind != mir.TermBranch {
			return false
		}

		for _, s := range b.Succs {
			switch {
			case s.Term.Kind == mir.TermDeopt:
				if !ranged[b] {
					return false
				}
			case !lp.inL[s] && b != t.at:
				return false
			}
		}
	}

	return true
}

// entryState returns a frame state for the loop's entry checks: the
// first state of the header, its header phis replaced by their entry
// operands, or nil when it uses other values of the header, cannot
// resume the interpreter or is in a try block (an op that throws there
// would have to end its block with a TermTry).
func (lp *loopPlan) entryState() *mir.FrameState {
	var st *mir.FrameState

	for _, v := range lp.h.Insts {
		if v.State != nil {
			st = v.State

			break
		}
	}

	if st == nil || !mir.Guardable(st) {
		return nil
	}

	k := slices.IndexFunc(lp.h.Preds, func(p *mir.Block) bool { return !lp.inL[p] })
	ns := lp.f.CopyState(st)

	for i := range ns.NumSlots() {
		if k := ns.Slot(i).Kind; k == mir.SlotCatchOffset || k == mir.SlotRetPC {
			return nil
		}

		x := ns.Slot(i).V
		switch {
		case x == nil || !lp.inL[x.Block]:
		case x.Op == mir.OpPhi && x.Block == lp.h:
			ns.SetSlot(i, x.Args[k])
		default:
			return nil
		}
	}

	return ns
}

// preExtend emits the countdown fill's pre-extension of arr in the entry
// checks and returns the count after it (the loop then uses the storage
// read after it).
func (lp *loopPlan) preExtend(arr *mir.Value, t *trip) *mir.Value {
	e := lp.entry
	n := e.val(mir.OpI32Arith, int64(mir.BinAdd), t.p.entry, lp.rw.c32(t.c+1))
	pe := e.val(mir.OpArrayPreExtend, 0, arr, n)
	pe.State = lp.fillState
	e.guard(pe)

	// The extension may move the elements of arr, and of any array that
	// is arr under another name: the loop reads every array's storage
	// again. (A count only grows, so the ranges checked before still
	// hold.)
	var cnt *mir.Value

	for _, a := range lp.arrays {
		old, ok := lp.rw.storage[a]
		if !ok {
			continue
		}

		c := e.val(mir.OpArrayCount, 0, a)
		vals := e.val(mir.OpArrayValues, 0, a)

		if a == arr {
			cnt = c
		}

		for _, x := range [][2]*mir.Value{{old[0], c}, {old[1], vals}} {
			for _, u := range append([]mir.Use(nil), x[0].Uses()...) {
				if u.User != nil && lp.inL[u.User.Block] {
					u.User.SetArg(u.Index, x[1])
				}
			}
		}
	}

	lp.o.Stats.PreExtends++

	return cnt
}
