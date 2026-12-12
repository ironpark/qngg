package opt

import (
	"slices"

	"github.com/ironpark/qngg/aot/internal/mir"
)

// Representation selection for a versioned loop's fast version (plan
// D6). loopPlan.analyze decided which values get an int32 version
// (loopPlan.i32); the rewriter gives them one and lowers the loop's
// generic ops to forms that cannot run JavaScript:
//
//   - An int32 value is an untagged RepInt32 value. Where tagged code
//     still uses it (frame states, ops left tagged, the code after the
//     loop) it is boxed (OpBox) right after its definition, and every
//     original use is renamed to the box; int32 consumers read through
//     the box (m32). Values entering the loop are unboxed once in the
//     entry checks, after an int32 tag check when their type allows
//     more (the check fails to the generic version, not a deopt).
//   - +, -, * and ++, --, unary - of int32s are an exactness condition
//     (OpI32ArithOK, OpI32NegOK: no overflow, no -0) that a guard
//     branches on, deopting at the instruction (and counting towards
//     invalidation), then the wrapping op: the interpreter computes the
//     instruction again with its float result. &, |, ^, <<, >> and ~ are
//     exact. An instruction that deopted before (SlowPCs) is not
//     speculated: on numbers it is OpNumArith, the inline number path
//     that boxes an overflow as a float64, as Tier 1 does.
//   - Comparisons of int32s are OpI32Cmp, of numbers OpNumCmp; their
//     truth values feed branches directly.
//   - Element accesses of invariant receivers check the index against
//     the count (deopting; loop_bce.go moves the check to the entry when
//     it can) and read or write the element inline; a read whose value
//     is used as an int32 checks the element's tag (deopting).
//
// -0 and NaN never reach an int32: the exactness conditions exclude -0,
// and NaN only comes from float operations, which stay tagged.
type rewriter struct {
	lp *loopPlan
	f  *mir.Func
	// m32 maps a box (or an int32-typed tagged loop value) to its int32.
	m32 map[*mir.Value]*mir.Value
	// in32 holds the entry unboxing of values entering the loop.
	in32 map[*mir.Value]*mir.Value
	// bools maps the box of a truth value to the value.
	bools map[*mir.Value]*mir.Value
	// consts are int32 constants (unboxed), tconsts tagged ones.
	consts, tconsts map[int64]*mir.Value
	// nums are boxes of int32s for number operands, innum the checked
	// numbers entering the loop (num).
	nums, innum map[*mir.Value]*mir.Value
	// numsOK holds the arrays whose elements the entry checked are
	// numbers.
	numsOK map[*mir.Value]bool
	// ranges memoizes rangeOf.
	ranges map[*mir.Value]i32Range
	// storage holds each array's count and element pointer.
	storage map[*mir.Value][2]*mir.Value
	// firstStore is the first deferred write in the current O0 latch.
	firstStore *mir.Value
	phis       [][2]*mir.Value // (original phi, int32 phi)
}

func newRewriter(lp *loopPlan) *rewriter {
	return &rewriter{
		lp: lp, f: lp.f,
		m32: map[*mir.Value]*mir.Value{}, in32: map[*mir.Value]*mir.Value{}, bools: map[*mir.Value]*mir.Value{},
		consts: map[int64]*mir.Value{}, tconsts: map[int64]*mir.Value{}, storage: map[*mir.Value][2]*mir.Value{},
		nums: map[*mir.Value]*mir.Value{}, innum: map[*mir.Value]*mir.Value{}, numsOK: map[*mir.Value]bool{},
		ranges: map[*mir.Value]i32Range{},
	}
}

// run rewrites the fast version.
func (r *rewriter) run() {
	lp := r.lp

	var todo []*mir.Value

	for _, b := range slices.Clone(lp.blocks) {
		for _, v := range b.Phis {
			if lp.i32[v] {
				r.phi(v)
			}
		}

		todo = append(todo, b.Insts...)
	}

	for _, v := range todo {
		if v.Block != nil {
			r.inst(v)
		}
	}

	r.numPhis()

	for _, pp := range r.phis {
		p, p32 := pp[0], pp[1]

		args := make([]*mir.Value, len(p.Args))
		for k, x := range p.Args {
			args[k] = r.i32(x)
		}

		setPhiArgs(p32, args)

		_ = r.f.RemoveValue(p)
	}

	r.states()

	lp.o.Stats.Int32 += len(r.m32)
}

// numPhis gives the number phis checked numbers from the entry.
func (r *rewriter) numPhis() {
	for _, b := range r.lp.blocks {
		for _, p := range b.Phis {
			if !r.lp.num[p] {
				continue
			}

			for k, x := range p.Args {
				if !r.lp.invariant(x) {
					continue
				}

				if n := r.num(x); n != x {
					p.SetArg(k, n)
				}
			}
		}
	}
}

// states makes frame states take the int32s (a deopt boxes them).
func (r *rewriter) states() {
	for box, x := range r.m32 {
		if box.Op != mir.OpBox {
			continue
		}

		for _, u := range slices.Clone(box.Uses()) {
			if u.State != nil {
				u.State.SetSlot(u.Index, x)
			}
		}
	}
}

// phi gives int32 phi p an int32 twin (operands filled after the loop is
// rewritten).
func (r *rewriter) phi(p *mir.Value) {
	b := p.Block
	p32 := b.NewPhi(mir.RepInt32)
	p32.Type = mir.TInt32
	box := b.InsertValueAt(0, mir.OpBox, 0, p32)
	box.Type = mir.TInt32
	box.PC = b.PC
	r.m32[box] = p32
	p.ReplaceAllUsesWith(box)
	r.phis = append(r.phis, [2]*mir.Value{p, p32})
}

// ins inserts a new value right before v.
func (r *rewriter) ins(v *mir.Value, op mir.Op, aux int64, args ...*mir.Value) *mir.Value {
	b := v.Block
	w := b.InsertValueAt(slices.Index(b.Insts, v), op, aux, args...)
	w.PC = v.PC

	return w
}

// after inserts a new value right after x (after the phis if x is one).
func (r *rewriter) after(x *mir.Value, op mir.Op, aux int64, args ...*mir.Value) *mir.Value {
	b := x.Block
	i := 0

	if x.Op != mir.OpPhi {
		i = slices.Index(b.Insts, x) + 1
	}

	w := b.InsertValueAt(i, op, aux, args...)
	w.PC = x.PC

	return w
}

// guard makes the code before v branch on cond: on to v, or to a deopt
// at state st.
func (r *rewriter) guard(v, cond *mir.Value, st *mir.FrameState) {
	lp := r.lp
	b := v.Block
	rest := splitBefore(r.f, b, slices.Index(b.Insts, v))
	clearTerm(b)
	setBranch(b, cond, rest, lp.deoptBlock(st, v.PC), v.PC)

	lp.inL[rest], lp.inR[rest] = true, true
	lp.blocks = append(lp.blocks, rest)
}

// deoptBlock returns a new block deopting at a copy of st (counted, as
// Speculate's).
func (lp *loopPlan) deoptBlock(st *mir.FrameState, pc int32) *mir.Block {
	d := lp.f.NewBlock()
	d.PC = pc

	if lp.o.DeoptLimit != 0 {
		c := d.NewValue(mir.OpDeoptCount, int64(lp.o.Rearm)|int64(lp.o.DeoptLimit)<<32)
		c.PC = pc
	}

	d.SetTerm(mir.Term{Kind: mir.TermDeopt, State: lp.f.CopyState(st), PC: pc, Site: -1})
	lp.o.Stats.Guards++

	return d
}

// box boxes int32 x32 right after its definition and makes v's uses use
// the box.
func (r *rewriter) replace(v, x32 *mir.Value) {
	box := r.after(x32, mir.OpBox, 0, x32)
	box.Type = mir.TInt32
	r.m32[box] = x32
	v.ReplaceAllUsesWith(box)
}

// replaceBool makes v's uses use truth value c (boxed where tagged).
func (r *rewriter) replaceBool(v, c *mir.Value) {
	box := r.after(c, mir.OpBox, 0, c)
	box.Type = mir.TBool
	r.bools[box] = c
	v.ReplaceAllUsesWith(box)
}

// i32 returns operand x as an int32 (canI32(x) holds).
func (r *rewriter) i32(x *mir.Value) *mir.Value {
	lp := r.lp

	switch {
	case x.Rep == mir.RepInt32:
		return x
	case r.m32[x] != nil:
		return r.m32[x]
	case lp.invariant(x):
		if u := r.in32[x]; u != nil {
			return u
		}

		e := lp.entry
		if x.Type&^mir.TInt32 != 0 {
			e.guard(e.val(mir.OpTagIn, int64(mir.TInt32), x))
		}

		u := e.val(mir.OpUnboxInt32, 0, x)
		r.in32[x] = u

		return u
	default:
		u := r.after(x, mir.OpUnboxInt32, 0, x)
		r.m32[x] = u

		return u
	}
}

// int returns operand x of v as an int32: x's int32 when it is one, else
// ToInt32 of the number it is (only bitwise ops take a number).
func (r *rewriter) int(v, x *mir.Value) *mir.Value {
	if r.lp.canI32(x) {
		return r.i32(x)
	}

	n := r.num(x)
	if r.lp.invariant(n) {
		e := r.lp.entry

		return e.val(mir.OpNumToInt32, 0, n)
	}

	return r.ins(v, mir.OpNumToInt32, 0, n)
}

// num returns operand x (isNum(x) holds) as a tagged value whose type
// says it is a number: x, or the box of its int32 for a value entering
// the loop whose entry check proved it one.
func (r *rewriter) num(x *mir.Value) *mir.Value {
	lp := r.lp

	switch {
	case x.Rep != mir.RepTagged:
	case x.Type != 0 && x.Type&^mir.TNumber == 0 || lp.num[x]:
		return x
	case lp.invariant(x) && r.in32[x] == nil:
		// Checked at the entry, and known a number after.
		if n := r.innum[x]; n != nil {
			return n
		}

		e := lp.entry
		e.guard(e.val(mir.OpTagIn, int64(mir.TNumber), x))
		n := e.val(mir.OpAssume, int64(mir.TNumber), x)
		r.innum[x] = n

		return n
	}

	x32 := r.i32(x)
	if b := r.nums[x32]; b != nil {
		return b
	}

	var b *mir.Value

	if r.lp.invariant(x32) {
		b = r.lp.entry.val(mir.OpBox, 0, x32)
	} else {
		b = r.after(x32, mir.OpBox, 0, x32)
	}

	b.Type = mir.TInt32
	r.nums[x32] = b

	return b
}

// c32 returns int32 constant k (unboxed, at the loop's entry).
func (r *rewriter) c32(k int64) *mir.Value {
	if c := r.consts[k]; c != nil {
		return c
	}

	c := r.lp.entry.val(mir.OpUnboxInt32, 0, r.tconst(k))
	r.consts[k] = c

	return c
}

// tconst returns tagged int32 constant k.
func (r *rewriter) tconst(k int64) *mir.Value {
	if c := r.tconsts[k]; c != nil {
		return c
	}

	c := r.lp.entry.val(mir.OpConstInt32, k)
	r.tconsts[k] = c

	return c
}

// arith emits the int32 op x op y before v, exact (guarded) for +, -, *.
func (r *rewriter) arith(v *mir.Value, op mir.BinaryOp, x, y *mir.Value) *mir.Value {
	switch op {
	case mir.BinAdd, mir.BinSub, mir.BinMul:
		if r.lp.o.NoOverflowCheck {
			break
		}

		chk, aux, swap, ok := r.exactness(op, x, y)
		if swap {
			x, y = y, x
		}

		switch {
		case !ok, chk == mir.OpI32MulZeroOK && (r.lp.o.NoZeroCheck || r.zeroAtEntry(x, y, aux)):
		default:
			r.guard(v, r.ins(v, chk, aux, x, y), v.State)
		}

		if swap {
			x, y = y, x
		}
	default:
	}

	return r.ins(v, mir.OpI32Arith, int64(op), x, y)
}

// zeroAtEntry checks at the loop's entry that int32 product x*y, exact
// but for -0 (OpI32MulZeroOK with Aux aux), is never -0, when x or y is
// loop-invariant: x > 0 when x is (nonzero and not negative), y >= 0 when
// y is and Aux says x is not negative, y > 0 otherwise. Failing it runs
// the generic version. Crypto's am3 multiplies its digits by x's halves:
// its products need no in-loop check (Tier 1.5 checks them in the loop).
func (r *rewriter) zeroAtEntry(x, y *mir.Value, aux int64) bool {
	lp := r.lp

	c, cmp := x, mir.CmpGt

	switch {
	case lp.invariant(x):
	case lp.invariant(y) && aux == mulZeroOne:
		c, cmp = y, mir.CmpGte
	case lp.invariant(y):
		c = y
	default:
		return false
	}

	if g := r.rangeOf(c); g.hi < 0 || g.hi == 0 && cmp == mir.CmpGt {
		return false // the check would always fail
	}

	e := lp.entry
	e.guard(e.val(mir.OpI32Cmp, int64(cmp), c, r.c32(0)))

	lp.o.Stats.Hoisted++

	return true
}

// remove drops v, whose uses were all replaced.
func (r *rewriter) remove(v *mir.Value) {
	for _, u := range slices.Clone(v.Uses()) {
		if u.User != nil && u.User.Op == mir.OpProj {
			r.remove(u.User)
		}
	}

	_ = r.f.RemoveValue(v)
}

// inst rewrites v.
func (r *rewriter) inst(v *mir.Value) {
	lp := r.lp
	a := v.Args

	switch v.Op {
	case mir.OpBinary:
		op := mir.BinaryOp(v.Aux)
		if lp.i32[v] {
			r.replace(v, r.arith(v, op, r.int(v, a[0]), r.int(v, a[1])))
		} else {
			v.ReplaceAllUsesWith(r.ins(v, mir.OpNumArith, v.Aux, r.num(a[0]), r.num(a[1])))
		}

		r.remove(v)
	case mir.OpUnary:
		r.unary(v)
	case mir.OpPostIncDec:
		r.postIncDec(v)
	case mir.OpCompare, mir.OpStrictEq:
		r.compare(v)
	case mir.OpToBool:
		switch x := a[0]; {
		case r.bools[x] != nil:
			v.ReplaceAllUsesWith(r.bools[x])
			r.remove(v)
		case r.m32[x] != nil:
			v.ReplaceAllUsesWith(r.ins(v, mir.OpI32Cmp, int64(mir.CmpNeq), r.m32[x], r.c32(0)))
			r.remove(v)
		}
	case mir.OpDup:
		// An int32 has no reference count.
		if lp.i32[v] {
			r.replace(v, r.i32(a[0]))
			r.remove(v)
		}
	case mir.OpToPropKey2:
		// Guard the receiver even if the consumer uses a different
		// array. Every use checks the integer key in bounds.
		r.storageOf(a[0])
		v.ReplaceAllUsesWith(a[1])
		r.remove(v)
	case mir.OpGetElem:
		r.getElem(v)
	case mir.OpPutElem:
		k := r.i32(a[1])
		vals := r.bounds(v, a[0], k)

		x := a[2]
		if lp.numLoads {
			x = r.num(x)
		}

		store := r.ins(v, mir.OpStoreElem, 0, a[0], vals, k, x)
		if lp.o.RestartOnMiss {
			if r.firstStore == nil || r.firstStore.Block != v.Block {
				r.firstStore = store
			}

			if r.numsOK[a[0]] {
				// numStores ensures all writes (even aliases) are numeric.
				store.Aux = 1
			}
		}

		r.remove(v)

		lp.o.Stats.Elems++
	case mir.OpGetLength:
		r.storageOf(a[0])
		n := r.ins(v, mir.OpArrayLength, 0, a[0])

		if lp.i32[v] {
			r.guard(v, r.ins(v, mir.OpTagIn, int64(mir.TInt32), n), v.State)
			r.replace(v, r.ins(v, mir.OpUnboxInt32, 0, n))
		} else {
			v.ReplaceAllUsesWith(n)
		}

		r.remove(v)
	default:
	}
}

func (r *rewriter) unary(v *mir.Value) {
	x := v.Args[0]
	op := mir.UnaryOp(v.Aux)

	if r.lp.i32[v] {
		x32 := r.int(v, x)

		var res *mir.Value

		switch op {
		case mir.UnInc:
			res = r.arith(v, mir.BinAdd, x32, r.c32(1))
		case mir.UnDec:
			res = r.arith(v, mir.BinSub, x32, r.c32(1))
		case mir.UnNeg:
			if !r.lp.o.NoOverflowCheck {
				r.guard(v, r.ins(v, mir.OpI32NegOK, 0, x32), v.State)
			}

			res = r.ins(v, mir.OpI32Arith, int64(mir.BinSub), r.c32(0), x32)
		case mir.UnBitNot:
			res = r.ins(v, mir.OpI32Arith, int64(mir.BinXor), x32, r.c32(-1))
		default: // plus
			res = x32
		}

		if res == x32 {
			v.ReplaceAllUsesWith(x)
		} else {
			r.replace(v, res)
		}

		r.remove(v)

		return
	}

	// A number (fastForm).
	x = r.num(x)

	var res *mir.Value

	switch op {
	case mir.UnInc:
		res = r.ins(v, mir.OpNumArith, int64(mir.BinAdd), x, r.tconst(1))
	case mir.UnDec:
		res = r.ins(v, mir.OpNumArith, int64(mir.BinSub), x, r.tconst(1))
	case mir.UnNeg:
		res = r.ins(v, mir.OpNumArith, int64(mir.BinMul), x, r.tconst(-1))
	default: // plus
		res = x
	}

	v.ReplaceAllUsesWith(res)
	r.remove(v)
}

func (r *rewriter) postIncDec(v *mir.Value) {
	x := v.Args[0]

	var proj *mir.Value

	for _, u := range v.Uses() {
		if u.User != nil && u.User.Op == mir.OpProj {
			proj = u.User
		}
	}

	bop := mir.BinAdd
	if mir.UnaryOp(v.Aux) == mir.UnDec {
		bop = mir.BinSub
	}

	if r.lp.i32[v] {
		x32 := r.i32(x)
		n := r.arith(v, bop, x32, r.c32(1))

		if proj != nil {
			r.replace(proj, n)
		}

		// The first result is ToNumeric(x): x itself.
		v.ReplaceAllUsesWith(x)
		r.remove(v)

		return
	}

	if proj != nil {
		proj.ReplaceAllUsesWith(r.ins(v, mir.OpNumArith, int64(bop), r.num(x), r.tconst(1)))
	}

	v.ReplaceAllUsesWith(x)
	r.remove(v)
}

func (r *rewriter) compare(v *mir.Value) {
	lp := r.lp
	a := v.Args

	cmp := mir.CompareOp(v.Aux)
	if v.Op == mir.OpStrictEq {
		cmp = mir.CmpEq
		if v.Aux != 0 {
			cmp = mir.CmpNeq
		}
	}

	var c *mir.Value

	switch {
	case lp.canI32(a[0]) && lp.canI32(a[1]):
		c = r.ins(v, mir.OpI32Cmp, int64(cmp), r.i32(a[0]), r.i32(a[1]))
	case lp.isNum(a[0]) && lp.isNum(a[1]):
		c = r.ins(v, mir.OpNumCmp, int64(cmp), r.num(a[0]), r.num(a[1]))
	default:
		return // a strict equality on other values stays
	}

	r.replaceBool(v, c)
	r.remove(v)
}

// storageOf checks at the loop's entry that a is a fast array and
// returns its count and element pointer there.
func (r *rewriter) storageOf(a *mir.Value) (cnt, vals *mir.Value) {
	if s, ok := r.storage[a]; ok {
		return s[0], s[1]
	}

	e := r.lp.entry
	e.guard(e.val(mir.OpArrayFastOK, 0, a))
	cnt = e.val(mir.OpArrayCount, 0, a)
	vals = e.val(mir.OpArrayValues, 0, a)
	r.storage[a] = [2]*mir.Value{cnt, vals}

	return cnt, vals
}

// bounds guards index k of a's elements before v and returns a's
// element pointer.
func (r *rewriter) bounds(v, a, k *mir.Value) *mir.Value {
	cnt, vals := r.storageOf(a)
	// Each guard splits the block. The first store moves with the
	// remaining stores to the success block, behind every check.
	before := v
	if r.firstStore != nil && r.firstStore.Block == v.Block {
		before = r.firstStore
	}

	r.guard(before, r.ins(before, mir.OpIndexOK, 0, k, cnt), v.State)

	return vals
}

func (r *rewriter) getElem(v *mir.Value) {
	a := v.Args[0]
	k := r.i32(v.Args[1])
	vals := r.bounds(v, a, k)

	r.lp.o.Stats.Elems++

	if r.lp.i32[v] {
		// After a deopt on the array, a float64 element holding an int32
		// is made one in place (Aux 1) rather than deopting again.
		tolerant := int64(0)
		if r.lp.elemSlow(v) {
			tolerant = 1
		}

		r.guard(v, r.ins(v, mir.OpElemIsI32, tolerant, a, vals, k), v.State)
		r.replace(v, r.ins(v, mir.OpLoadElemI32, 0, a, vals, k))
		r.remove(v)

		return
	}

	op := mir.OpLoadElem

	if r.lp.num[v] {
		if !r.numsOK[a] {
			e := r.lp.entry
			e.guard(e.val(mir.OpArrayNumsOK, 0, a))
			r.numsOK[a] = true
		}

		op = mir.OpLoadElemNum
	}

	x := r.ins(v, op, 0, a, vals, k)
	v.ReplaceAllUsesWith(x)
	r.remove(v)
}

// entryChain is the sequence of checks between a versioned loop's
// preheader and its header: every check branches to the generic version
// when it fails.
type entryChain struct {
	f *mir.Func
	// cur is the block the next check goes in; it jumps to the header.
	cur  *mir.Block
	fail *mir.Block
	pc   int32
}

// val appends a value to the current block.
func (e *entryChain) val(op mir.Op, aux int64, args ...*mir.Value) *mir.Value {
	v := e.cur.NewValue(op, aux, args...)
	v.PC = e.pc

	return v
}

// guard ends the current block with a branch on cond: true goes on to a
// new current block, false to the generic version.
func (e *entryChain) guard(cond *mir.Value) {
	next := splitEdge(e.f, e.cur, 0)
	e.cur.SetTerm(mir.Term{Kind: mir.TermBranch, Args: []*mir.Value{cond}, PC: e.pc, Site: -1})
	mir.AddEdge(e.cur, e.fail)
	e.cur = next
}
