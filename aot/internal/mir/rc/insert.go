package rc

import (
	"fmt"
	"slices"

	"github.com/ironpark/qngg/aot/internal/mir"
)

// Pass is Insert as a pipeline pass whose result is discarded (tests and
// pipelines that only need the ops).
var Pass = mir.Pass{Name: "rc", Run: func(f *mir.Func) error {
	_, err := Insert(f)

	return err
}}

// Insert inserts the Dup and Free ops f needs (plan D4, §5 step 11) and
// returns the exit annotations the code generator needs (see Result). f
// must be Finalize'd and valid (mir.Verify) and hold no Dup or Free yet;
// Insert leaves it Finalize'd and valid. See the package documentation
// for the rules.
func Insert(f *mir.Func) (*Result, error) {
	return insert(f, true)
}

// InsertO0 omits the comparison with naive RC and the held references
// used only for deoptimization and ownership verification. It still
// records every exception unwind set.
func InsertO0(f *mir.Func) (*Result, error) { return insert(f, false) }

func insert(f *mir.Func, full bool) (*Result, error) {
	r := &Result{
		unwind:     map[*mir.Value][]*mir.Value{},
		termUnwind: map[*mir.Block][]*mir.Value{},
	}

	if err := precheck(f); err != nil {
		return nil, err
	}

	if full {
		r.held = map[*mir.Value][]*mir.Value{}
		r.termHeld = map[*mir.Block][]*mir.Value{}
		r.Stats.NaiveDups, r.Stats.NaiveFrees = naiveCounts(f)
	}

	if err := ensureProjs(f); err != nil {
		return nil, err
	}

	if err := promoteHeapBorrows(f, &r.Stats); err != nil {
		return nil, err
	}

	ins := &inserter{f: f, r: r, live: computeLiveness(f), full: full}
	if err := ins.run(); err != nil {
		return nil, err
	}

	if err := cancelPairs(f, r); err != nil {
		return nil, err
	}

	if err := mir.Finalize(f); err != nil {
		return nil, fmt.Errorf("rc: %w", err)
	}

	for _, s := range r.unwind {
		sortExit(s)
	}

	for _, s := range r.termUnwind {
		sortExit(s)
	}

	return r, nil
}

func precheck(f *mir.Func) error {
	if len(f.Blocks) == 0 {
		return fmt.Errorf("rc: %s: no blocks", f.Name)
	}

	for i, b := range f.Blocks {
		if b.ID != i {
			return fmt.Errorf("rc: %s: not finalized", f.Name)
		}

		for _, v := range b.Insts {
			if v.Op == mir.OpDup || v.Op == mir.OpFree {
				return fmt.Errorf("rc: %s: %v: %v before the RC pass", f.Name, v, v.Op)
			}
		}

		for _, phi := range b.Phis {
			if KindOf(phi) != KindNone {
				continue
			}

			for _, a := range phi.Args {
				if KindOf(a) != KindNone {
					return fmt.Errorf("rc: %s: %v of type %v has the refcounted operand %v", f.Name, phi, phi.Type, a)
				}
			}
		}
	}

	return nil
}

// naiveCounts counts what dup-on-every-use would insert (Stats).
func naiveCounts(f *mir.Func) (dups, frees int) {
	use := func(a *mir.Value, own mir.Own) {
		if KindOf(a) == KindNone {
			return
		}

		dups++

		if own == mir.Borrow {
			frees++
		}
	}

	for _, b := range f.Blocks {
		for _, v := range slices.Concat(b.Phis, b.Insts) {
			if KindOf(v) == KindOwned {
				frees++
			}

			if !UsesValues(v) {
				continue
			}

			for i, a := range v.Args {
				use(a, OperandOwn(v, i))
			}
		}

		for _, a := range b.Term.Args {
			use(a, mir.Consume)
		}
	}

	return dups, frees
}

// ensureProjs gives every refcounted extra result of a multi-result op
// its projection (DCE may have removed an unused one; the reference still
// exists and must be freed), placed with the op's other projections:
// right after the op, or at the start of the normal successor of a
// trying op. It fails if a result has two projections or a projection is
// elsewhere: an owned reference must have one name from its creation on.
func ensureProjs(f *mir.Func) error {
	for _, b := range f.Blocks {
		for _, v := range b.Insts {
			extra := v.Info().Extra
			if len(extra) == 0 {
				continue
			}

			home, start := b, slices.Index(b.Insts, v)+1
			if IsTryOp(v) {
				home, start = b.Succs[0], 0
			}

			end := projRunEnd(home, v)
			seen := make([]bool, len(extra)+1)

			for _, u := range v.Uses() {
				if u.User == nil || u.User.Op != mir.OpProj {
					continue
				}

				p, k := u.User, int(u.User.Aux)
				i := slices.Index(home.Insts, p)

				if p.Block != home || i < start || i >= end || k < 1 || k > len(extra) || seen[k] {
					return fmt.Errorf("rc: %s: %v: projection %d of %v out of place or repeated", f.Name, p, k, v)
				}

				seen[k] = true
			}

			for k, t := range extra {
				if seen[k+1] || t&RCTypes == 0 {
					continue
				}

				p := home.InsertValueAt(end, mir.OpProj, int64(k+1), v)
				p.Type, p.PC = t, v.PC
				end++
			}
		}
	}

	return nil
}

// heldSet is the ordered set of owned values a point holds.
type heldSet struct {
	// order lists the members in insertion order, with nil where a member
	// was removed; in maps each member to its index in order plus one.
	order []*mir.Value
	in    map[*mir.Value]int
	holes int
}

func newHeldSet() *heldSet { return &heldSet{in: map[*mir.Value]int{}} }

func (h *heldSet) add(v *mir.Value) {
	if h.in[v] == 0 {
		h.order = append(h.order, v)
		h.in[v] = len(h.order)
	}
}

func (h *heldSet) remove(v *mir.Value) {
	if p := h.in[v]; p > 0 {
		h.order[p-1] = nil
		h.holes++

		delete(h.in, v)
	}
}

func (h *heldSet) has(v *mir.Value) bool { return h.in[v] > 0 }

// list returns the members, in insertion order.
func (h *heldSet) list() []*mir.Value {
	out := make([]*mir.Value, 0, len(h.in))

	for _, v := range h.order {
		if v != nil {
			out = append(out, v)
		}
	}

	// Compact order once holes make up half of it.
	if h.holes > len(out) {
		h.order = append(h.order[:0], out...)
		h.holes = 0

		for i, v := range h.order {
			h.in[v] = i + 1
		}
	}

	return out
}

func (h *heldSet) clone() *heldSet {
	c := newHeldSet()
	for _, v := range h.list() {
		c.add(v)
	}

	return c
}

// plan is where the inserted ops of one block go, by position in its
// original instructions (p = len for the end): pre[p] before dup[p]
// before the instruction at p; end after dup[len] (before the
// terminator).
type plan struct {
	orig     []*mir.Value
	pre, dup [][]*mir.Value
	end      []*mir.Value
	// heldEnd is what a block holds at its end (after its trying op, with
	// the op's result, for a TermTry block); heldExc what the landing pad
	// edge of a TermTry or TermThrow block carries.
	heldEnd, heldExc *heldSet
}

type inserter struct {
	f     *mir.Func
	r     *Result
	live  *liveness
	full  bool
	plans []plan
	byID  []*mir.Value
}

func (ins *inserter) run() error {
	f := ins.f
	// Finalize assigned dense IDs. NewBlock appends split blocks after
	// this prefix. NewValue only appends to the instruction slices, so
	// keep their original lengths without copying the operands.
	blocks := f.Blocks
	ins.plans = make([]plan, len(blocks))
	ins.byID = make([]*mir.Value, f.NumValues)

	for _, b := range blocks {
		for _, v := range b.Phis {
			ins.byID[v.ID] = v
		}

		for _, v := range b.Insts {
			ins.byID[v.ID] = v
		}

		n := len(b.Insts) + 1
		slots := make([][]*mir.Value, 2*n)
		ins.plans[b.ID] = plan{orig: b.Insts, pre: slots[:n:n], dup: slots[n:]}
	}

	for _, b := range blocks {
		if err := ins.walk(b); err != nil {
			return err
		}
	}

	for _, b := range blocks {
		if err := ins.edges(b); err != nil {
			return err
		}
	}

	for _, b := range f.Blocks {
		ins.materialize(b)
	}

	return nil
}

func (ins *inserter) newDup(b *mir.Block, a *mir.Value) *mir.Value {
	d := b.NewValue(mir.OpDup, 0, a)
	d.Type, d.PC = a.Type, a.PC
	ins.r.Stats.Dups++

	return d
}

func (ins *inserter) newFree(b *mir.Block, h *mir.Value) *mir.Value {
	v := b.NewValue(mir.OpFree, 0, h)
	v.PC = h.PC
	ins.r.Stats.Frees++

	return v
}

// fastPathOps are the ops baseline lowers with an inline fast path on
// borrowed operands (Stats.FastPathDups).
var fastPathOps = map[mir.Op]bool{
	mir.OpBinary: true, mir.OpCompare: true, mir.OpStrictEq: true, mir.OpUnary: true, mir.OpPostIncDec: true,
	mir.OpInstanceof: true, mir.OpPutField: true, mir.OpPutElem: true, mir.OpGetElem: true, mir.OpCall: true,
	mir.OpCallMethod: true, mir.OpConstruct: true,
}

// consumeOperands gives each consuming position of an op (or terminator)
// with operands args an owned reference, adding Dups to b's plan at
// position p, and returns the holders whose references the op takes
// (Dups included). keep reports whether holder h must stay held across
// the op; set renames operand i.
func (ins *inserter) consumeOperands(b *mir.Block, p int, op mir.Op, args []*mir.Value, own func(i int) mir.Own,
	keep func(h *mir.Value) bool, set func(i int, d *mir.Value), held *heldSet,
) []*mir.Value {
	var taken []*mir.Value

	moved := map[*mir.Value]bool{}
	pl := &ins.plans[b.ID]

	for i, a := range args {
		if own(i) != mir.Consume || KindOf(a) == KindNone {
			continue
		}

		if h := Holder(a); h != nil && !moved[h] && held.has(h) && !keep(h) {
			moved[h] = true
			taken = append(taken, h)

			continue
		}

		d := ins.newDup(b, a)
		pl.dup[p] = append(pl.dup[p], d)
		set(i, d)
		held.add(d)
		taken = append(taken, d)

		if fastPathOps[op] {
			ins.r.Stats.FastPathDups++
		}
	}

	return taken
}

// walk inserts the Dups and Frees inside b and records its exits.
func (ins *inserter) walk(b *mir.Block) error {
	pl := &ins.plans[b.ID]
	n := len(pl.orig)
	d := ins.live.scanDeaths(b)
	held := newHeldSet()

	for _, id := range ins.live.in[b.ID].Members() {
		held.add(ins.valueByID(id))
	}

	for i, phi := range b.Phis {
		if KindOf(phi) != KindOwned {
			continue
		}

		if d.deadPhi[i] {
			pl.pre[0] = append(pl.pre[0], ins.newFree(b, phi))
		} else {
			held.add(phi)
		}
	}

	for i, v := range pl.orig {
		if err := ins.inst(b, i, v, d, held); err != nil {
			return err
		}

		if ins.trying(b, i) {
			break
		}
	}

	if n > 0 && ins.trying(b, n-1) {
		pl.heldEnd = held

		return nil
	}

	return ins.term(b, d, held)
}

// inst handles instruction i of b.
func (ins *inserter) inst(b *mir.Block, i int, v *mir.Value, d *blockDeaths, held *heldSet) error {
	pl := &ins.plans[b.ID]
	dies := map[*mir.Value]bool{}

	for _, h := range d.dies[i] {
		dies[h] = true
	}

	var consumed []*mir.Value

	if UsesValues(v) {
		borrowed := map[*mir.Value]bool{}

		for k, a := range v.Args {
			if h := Holder(a); h != nil && OperandOwn(v, k) == mir.Borrow {
				borrowed[h] = true
			}
		}

		keep := func(h *mir.Value) bool { return !dies[h] || borrowed[h] }
		consumed = ins.consumeOperands(b, i, v.Op, v.Args, func(k int) mir.Own { return OperandOwn(v, k) }, keep,
			v.SetArg, held)
	}

	if ins.full && v.State != nil {
		ins.r.held[v] = held.list()
	}

	for _, h := range consumed {
		held.remove(h)
	}

	if MayThrow(v) {
		ins.r.unwind[v] = held.list()
	}

	if ins.trying(b, i) {
		pl.heldExc = held.clone()

		if KindOf(v) == KindOwned {
			held.add(v)
		}

		return nil
	}

	after := afterRun(pl.orig, i)

	for _, h := range d.dies[i] {
		if held.has(h) {
			pl.pre[after] = append(pl.pre[after], ins.newFree(b, h))
			held.remove(h)
		}
	}

	if KindOf(v) == KindOwned {
		if d.deadDef[i] {
			pl.pre[after] = append(pl.pre[after], ins.newFree(b, v))
		} else {
			held.add(v)
		}
	}

	return nil
}

// term handles b's terminator (b does not end in a trying op).
func (ins *inserter) term(b *mir.Block, d *blockDeaths, held *heldSet) error {
	pl := &ins.plans[b.ID]
	n := len(pl.orig)
	t := &b.Term

	switch t.Kind {
	case mir.TermReturn, mir.TermThrow, mir.TermTailCall:
		dies := map[*mir.Value]bool{}
		for _, h := range d.termDies {
			dies[h] = true
		}

		set := func(i int, x *mir.Value) {
			nt := *t
			nt.Args = slices.Clone(t.Args)
			nt.Args[i] = x
			b.SetTerm(nt)
		}

		consumed := ins.consumeOperands(b, n, mir.OpInvalid, t.Args, func(int) mir.Own { return mir.Consume },
			func(h *mir.Value) bool { return !dies[h] }, set, held)

		if ins.full && t.State != nil {
			ins.r.termHeld[b] = held.list()
		}

		for _, h := range consumed {
			held.remove(h)
		}

		switch {
		case t.Kind == mir.TermReturn:
			for _, h := range held.list() {
				pl.end = append(pl.end, ins.newFree(b, h))
			}
		case t.Kind == mir.TermThrow && len(b.Succs) == 1:
			pl.heldExc = held
		default:
			ins.r.termUnwind[b] = held.list()
		}
	case mir.TermDeopt:
		if !ins.full {
			return fmt.Errorf("rc: unexpected deopt in O0 block %v", b)
		}

		ins.r.termHeld[b] = held.list()
	case mir.TermJump, mir.TermBranch:
		pl.heldEnd = held
	default:
		return fmt.Errorf("rc: %v: unexpected %v", b, t.Kind)
	}

	return nil
}

func (ins *inserter) valueByID(id int) *mir.Value { return ins.byID[id] }

// trying reports whether instruction i of b is its trying op.
func (ins *inserter) trying(b *mir.Block, i int) bool {
	return b.Term.Kind == mir.TermTry && i == len(ins.plans[b.ID].orig)-1
}

// afterRun returns the position after instruction i of insts and the
// projections that follow it (of it, or of the op a projection at i
// reads).
func afterRun(insts []*mir.Value, i int) int {
	op := insts[i]
	if op.Op == mir.OpProj {
		op = op.Args[0]
	}

	j := i + 1
	for j < len(insts) && insts[j].Op == mir.OpProj && insts[j].Args[0] == op {
		j++
	}

	return j
}

// edges places the code of b's outgoing edges: the phi operands that need
// a reference of their own and the Frees of what b holds that the
// successor does not need.
func (ins *inserter) edges(b *mir.Block) error {
	for j, s := range slices.Clone(b.Succs) {
		pad := b.Term.Kind == mir.TermTry && j == 1 || b.Term.Kind == mir.TermThrow

		held := ins.plans[b.ID].heldEnd
		if pad {
			held = ins.plans[b.ID].heldExc
		}

		if held == nil {
			return fmt.Errorf("rc: %v: no state for its edge to %v", b, s)
		}

		k := predIndex(b, j, s)
		if k < 0 {
			return fmt.Errorf("rc: %v: edge to %v missing from its predecessors", b, s)
		}

		if pad {
			if len(s.Insts) == 0 || s.Insts[0].Op != mir.OpCatch {
				return fmt.Errorf("rc: %v: landing pad %v without catch", b, s)
			}

			ins.r.unwind[s.Insts[0]] = held.list()
		}

		dupArgs, frees := ins.edgeNeeds(held, s, k)

		if len(dupArgs) == 0 && len(frees) == 0 {
			continue
		}

		home, list := ins.edgeHome(b, j, s, pad)

		for _, phi := range dupArgs {
			d := ins.newDup(home, phi.Args[k])
			phi.SetArg(k, d)
			*list = append(*list, d)
		}

		for _, h := range frees {
			*list = append(*list, ins.newFree(home, h))
		}
	}

	return nil
}

// edgeNeeds returns the phis of s whose operand k needs a Dup and the
// held values to free on the edge: an owned operand moves into its phi
// unless s needs it or another phi took it.
func (ins *inserter) edgeNeeds(held *heldSet, s *mir.Block, k int) (dupArgs, frees []*mir.Value) {
	taken := map[*mir.Value]bool{}
	live := ins.live.in[s.ID]

	for _, phi := range s.Phis {
		a := phi.Args[k]
		if KindOf(a) == KindNone {
			continue
		}

		if h := Holder(a); h != nil && held.has(h) && !live.Has(h.ID) && !taken[h] {
			taken[h] = true

			continue
		}

		dupArgs = append(dupArgs, phi)
	}

	for _, h := range held.list() {
		if !taken[h] && !live.Has(h.ID) {
			frees = append(frees, h)
		}
	}

	return dupArgs, frees
}

// edgeHome returns where the code of edge j of b (to s) goes: after the
// catch of a landing pad, at the end of b if it has one successor, at the
// start of s (after the projections of b's trying op) if s has one
// predecessor and no phis, else in a new block splitting the edge.
func (ins *inserter) edgeHome(b *mir.Block, j int, s *mir.Block, pad bool) (*mir.Block, *[]*mir.Value) {
	switch {
	case pad:
		pl := &ins.plans[s.ID]

		return s, &pl.pre[min(1, len(pl.orig))]
	case len(b.Succs) == 1:
		return b, &ins.plans[b.ID].end
	case len(s.Preds) == 1 && len(s.Phis) == 0:
		pl := &ins.plans[s.ID]
		at := 0

		if b.Term.Kind == mir.TermTry {
			trying := ins.plans[b.ID].orig[len(ins.plans[b.ID].orig)-1]
			for at < len(pl.orig) && pl.orig[at].Op == mir.OpProj && pl.orig[at].Args[0] == trying {
				at++
			}
		}

		return s, &pl.pre[at]
	}

	nb := ins.f.NewBlock()
	k := predIndex(b, j, s)
	b.Succs[j] = nb
	s.Preds[k] = nb
	nb.Preds = []*mir.Block{b}
	nb.Succs = []*mir.Block{s}
	nb.SetTerm(mir.Term{Kind: mir.TermJump, Site: -1, PC: -1})

	ins.r.Stats.SplitEdges++

	ins.plans = append(ins.plans, plan{pre: make([][]*mir.Value, 1), dup: make([][]*mir.Value, 1)})
	pl := &ins.plans[nb.ID]

	return nb, &pl.end
}

// predIndex returns the index in s.Preds of the edge b.Succs[j], -1 if
// none: the n-th occurrence of b for the n-th occurrence of s.
func predIndex(b *mir.Block, j int, s *mir.Block) int {
	occ := 0

	for _, x := range b.Succs[:j] {
		if x == s {
			occ++
		}
	}

	for k, p := range s.Preds {
		if p == b {
			if occ == 0 {
				return k
			}

			occ--
		}
	}

	return -1
}

// materialize lays out b's instructions with the inserted ops.
func (ins *inserter) materialize(b *mir.Block) {
	pl := &ins.plans[b.ID]
	out := make([]*mir.Value, 0, len(b.Insts))

	for p := range len(pl.orig) + 1 {
		out = append(out, pl.pre[p]...)
		out = append(out, pl.dup[p]...)

		if p < len(pl.orig) {
			out = append(out, pl.orig[p])
		}
	}

	out = append(out, pl.end...)
	b.Insts = out
}

// cancelPairs removes each Dup whose only use is a Free, with the Free
// (and from the exit annotations, which list the Dup while it is held).
func cancelPairs(f *mir.Func, r *Result) error {
	gone := map[*mir.Value]bool{}

	for _, b := range f.Blocks {
		for _, d := range slices.Clone(b.Insts) {
			if d.Op != mir.OpDup || d.NumUses() != 1 || d.Uses()[0].User == nil ||
				d.Uses()[0].User.Op != mir.OpFree {
				continue
			}

			if err := f.RemoveValue(d.Uses()[0].User); err != nil {
				return fmt.Errorf("rc: %w", err)
			}

			if err := f.RemoveValue(d); err != nil {
				return fmt.Errorf("rc: %w", err)
			}

			gone[d] = true
			r.Stats.Dups--
			r.Stats.Frees--
			r.Stats.Cancelled++
		}
	}

	if len(gone) > 0 {
		r.forget(gone)
	}

	return nil
}

// forget removes the values of gone from the exit annotations.
func (r *Result) forget(gone map[*mir.Value]bool) {
	drop := func(vs []*mir.Value) []*mir.Value {
		return slices.DeleteFunc(vs, func(v *mir.Value) bool { return gone[v] })
	}

	for _, m := range []map[*mir.Value][]*mir.Value{r.unwind, r.held} {
		for k, vs := range m {
			m[k] = drop(vs)
		}
	}

	for _, m := range []map[*mir.Block][]*mir.Value{r.termUnwind, r.termHeld} {
		for k, vs := range m {
			m[k] = drop(vs)
		}
	}
}
