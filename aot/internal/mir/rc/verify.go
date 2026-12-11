package rc

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/ironpark/qngg/aot/internal/mir"
)

// VerifyOwnership checks the reference counting of f after Insert (plan
// D4, §4.4 rule 5) by abstract interpretation, independently of how
// Insert placed the ops (it computes no liveness). Walking each block
// forward from the state its predecessors hand it, it tracks which owned
// values hold their reference and which heap borrows are still valid,
// and checks that:
//
//   - every use (operand, terminator operand, phi operand on its edge,
//     frame-state slot at the op carrying the state) finds an owned value
//     still held, the holder of an alias still held, and a heap-borrowed
//     value (or its alias) before any op that clobbers it, in its block
//     or a block reached from there over edges into single-predecessor
//     blocks; a clobbering op does not borrow it as an operand;
//   - a Consume operand (op table, phi operands, Return, Throw and
//     TailCall operands, Free) takes a held reference: never a borrowed
//     value's, never twice, and an op does not consume what it borrows;
//   - every edge into a block carries the same held set, and a return
//     leaves nothing held;
//   - where control leaves the function abnormally, the held set is
//     exactly the annotation: Result.UnwindSet after an op that may throw
//     (its Consume operands taken), and of a landing pad's Catch;
//     Result.TermUnwindSet after a throw without a pad and a tail call;
//     at every frame state, the deopt exit's moved slots and Free
//     together are exactly the held set, each holder once, and every
//     other slot value is valid (it is dup'd).
//
// It returns nil or an error listing up to 16 problems.
func VerifyOwnership(f *mir.Func, r *Result) error {
	vf := &oVerifier{f: f, r: r, entry: map[*mir.Block]map[*mir.Value]bool{}, heap: map[*mir.Block]map[*mir.Value]bool{}}
	vf.run()

	if len(vf.errs) == 0 {
		return nil
	}

	return fmt.Errorf("rc: ownership of %s: %s", f.Name, strings.Join(vf.errs, "; "))
}

const maxErrors = 16

type oVerifier struct {
	f     *mir.Func
	r     *Result
	entry map[*mir.Block]map[*mir.Value]bool
	// heap are the valid heap borrows on entry to a block with one
	// predecessor (a borrow continues over such an edge).
	heap map[*mir.Block]map[*mir.Value]bool
	errs []string
	// seen (sameSet) and taken (deopt) are scratch sets of values.
	seen, taken valueMarks
}

// valueMarks is a set of values by ID, emptied by bumping its epoch.
type valueMarks struct {
	mark  []uint32
	epoch uint32
}

// where names the point a check is at, formatted only for an error: op v
// of b (b's terminator if v is nil), and its operand or frame-state slot.
type where struct {
	b *mir.Block
	v *mir.Value
	// operand is the operand index, -1 for none; state and slot name a
	// frame-state slot instead.
	operand int
	state   *mir.FrameState
	slot    int
}

func atOp(b *mir.Block, v *mir.Value) where { return where{b: b, v: v, operand: -1} }

func atTerm(b *mir.Block) where { return where{b: b, operand: -1} }

func (w where) String() string {
	var s string
	if w.v != nil {
		s = fmt.Sprintf("%v: %v", w.b, w.v)
	} else {
		s = fmt.Sprintf("%v: %v", w.b, w.b.Term.Kind)
	}

	switch {
	case w.state != nil:
		s += fmt.Sprintf(" state s%d slot %d", w.state.ID, w.slot)
	case w.operand >= 0:
		s += fmt.Sprintf(" operand %d", w.operand)
	}

	return s
}

func (w where) withOperand(i int) where {
	w.operand = i

	return w
}

// reset empties m.
func (m *valueMarks) reset() {
	m.epoch++
	if m.epoch == 0 {
		clear(m.mark)
		m.epoch = 1
	}
}

// add adds v and reports whether it was already in m.
func (m *valueMarks) add(v *mir.Value) bool {
	if v.ID >= len(m.mark) {
		m.mark = append(m.mark, make([]uint32, v.ID+1-len(m.mark))...)
	}

	if m.mark[v.ID] == m.epoch {
		return true
	}

	m.mark[v.ID] = m.epoch

	return false
}

func (m *valueMarks) has(v *mir.Value) bool {
	return v.ID < len(m.mark) && m.mark[v.ID] == m.epoch
}

func (vf *oVerifier) errorf(format string, args ...any) {
	if len(vf.errs) < maxErrors {
		vf.errs = append(vf.errs, fmt.Sprintf(format, args...))
	}
}

// oState is the abstract state at one point of a block: the owned values
// holding their reference, and the heap-borrowed values (of this block)
// whose borrow is valid. Both maps hold only true entries.
type oState struct {
	held map[*mir.Value]bool
	heap map[*mir.Value]bool
}

func (vf *oVerifier) run() {
	if len(vf.f.Blocks) == 0 {
		vf.errorf("no blocks")

		return
	}

	vf.entry[vf.f.Blocks[0]] = map[*mir.Value]bool{}

	for _, b := range vf.f.Blocks {
		in, ok := vf.entry[b]
		if !ok {
			vf.errorf("%v: no predecessor before it in reverse postorder", b)

			continue
		}

		heap := vf.heap[b]
		if heap == nil {
			heap = map[*mir.Value]bool{}
		}

		vf.block(b, &oState{held: cloneSet(in), heap: heap})
	}
}

func cloneSet(m map[*mir.Value]bool) map[*mir.Value]bool {
	out := make(map[*mir.Value]bool, len(m))
	maps.Copy(out, m)

	return out
}

// valid checks that a may be used at this point.
func (vf *oVerifier) valid(st *oState, a *mir.Value, where where) bool {
	if KindOf(a) == KindNone {
		return true
	}

	r := Root(a)

	switch KindOf(r) {
	case KindOwned:
		if !st.held[r] {
			vf.errorf("%s: %v used after its reference was released or before it was held", where, describe(a, r))

			return false
		}
	case KindHeap:
		if !st.heap[r] {
			vf.errorf("%s: %v used outside its heap borrow", where, describe(a, r))

			return false
		}
	default:
	}

	return true
}

func describe(a, r *mir.Value) string {
	if a == r {
		return a.String()
	}

	return fmt.Sprintf("%v (alias of %v)", a, r)
}

// consume takes a's reference.
func (vf *oVerifier) consume(st *oState, a *mir.Value, where where) {
	if KindOf(a) == KindNone || !vf.valid(st, a, where) {
		return
	}

	h := Holder(a)
	if h == nil {
		vf.errorf("%s: consumes the borrowed %v", where, a)

		return
	}

	delete(st.held, h)
}

// sameSet compares the held set with an annotation.
func (vf *oVerifier) sameSet(st *oState, got []*mir.Value, where where, what string) {
	want := st.held
	n := 0 // distinct held values listed

	vf.seen.reset()

	for _, v := range got {
		switch {
		case vf.seen.add(v):
			vf.errorf("%s: %s lists %v twice", where, what, v)
		case !want[v]:
			vf.errorf("%s: %s lists %v, which is not held", where, what, v)
		default:
			n++
		}
	}

	if n == len(want) {
		return
	}

	for v := range want {
		if !vf.seen.has(v) {
			vf.errorf("%s: %s misses the held %v", where, what, v)
		}
	}
}

// deopt checks the deopt exit at a frame state.
func (vf *oVerifier) deopt(st *oState, s *mir.FrameState, d DeoptExit, ok bool, where where) {
	if !ok || d.State != s {
		vf.errorf("%s: no deopt exit for s%d", where, s.ID)

		return
	}

	// all lists the members of vf.taken.
	var all []*mir.Value

	vf.taken.reset()

	n := 0

	stateValues(s, func(i int, v *mir.Value) {
		n = max(n, i+1)

		at := where
		at.state, at.slot = s, i

		if !vf.valid(st, v, at) {
			return
		}

		if i >= len(d.Move) || !d.Move[i] {
			return
		}

		h := Holder(v)

		switch {
		case h == nil:
			vf.errorf("%s: deopt exit moves slot %d (%v), which holds no reference of the frame", where, i, v)
		case vf.taken.add(h):
			vf.errorf("%s: deopt exit moves %v twice", where, h)
		default:
			all = append(all, h)
		}
	})

	for i, m := range d.Move {
		if m && i >= n {
			vf.errorf("%s: deopt exit moves the empty slot %d", where, i)
		}
	}

	for _, h := range d.Free {
		if vf.taken.add(h) {
			vf.errorf("%s: deopt exit moves and frees %v", where, h)
		} else {
			all = append(all, h)
		}
	}

	vf.sameSet(st, all, where, "deopt exit")
}

func (vf *oVerifier) block(b *mir.Block, st *oState) {
	for _, phi := range b.Phis {
		if KindOf(phi) == KindOwned {
			st.held[phi] = true
		}
	}

	var pad *oState

	for _, v := range b.Insts {
		if p := vf.inst(b, v, st); p != nil {
			pad = p
		}
	}

	vf.term(b, st, pad)
}

// inst steps st over v; for a trying op it returns the state its landing
// pad receives.
func (vf *oVerifier) inst(b *mir.Block, v *mir.Value, st *oState) *oState {
	where := atOp(b, v)

	if v.State != nil {
		d, ok := vf.r.DeoptExitAt(v)
		vf.deopt(st, v.State, d, ok, where)
	}

	if v.Op == mir.OpCatch {
		vf.sameSet(st, vf.r.UnwindSet(v), where, "unwind set")
	} else if !MayThrow(v) && vf.r.UnwindSet(v) != nil {
		vf.errorf("%s: unwind set on an op that cannot throw", where)
	}

	if UsesValues(v) && v.Op != mir.OpPhi {
		vf.operands(v, st, where)
	}

	var pad *oState

	if MayThrow(v) {
		vf.sameSet(st, vf.r.UnwindSet(v), where, "unwind set")

		if IsTryOp(v) {
			// The pad gets no result, and loses what the op clobbers.
			pad = &oState{held: cloneSet(st.held)}
		}
	}

	if KindOf(v) == KindOwned {
		if st.held[v] {
			vf.errorf("%s: defined while held", where)
		}

		st.held[v] = true
	}

	for r := range st.heap {
		if Clobbers(v, r) {
			delete(st.heap, r)
		}
	}

	if pad != nil {
		pad.heap = cloneSet(st.heap)
	}

	if KindOf(v) == KindHeap {
		st.heap[v] = true
	}

	return pad
}

// operands checks and applies v's operand uses.
func (vf *oVerifier) operands(v *mir.Value, st *oState, where where) {
	for i, a := range v.Args {
		vf.valid(st, a, where.withOperand(i))
	}

	for i, a := range v.Args {
		if OperandOwn(v, i) == mir.Consume {
			vf.consume(st, a, where.withOperand(i))
		}
	}

	for i, a := range v.Args {
		if OperandOwn(v, i) != mir.Borrow || KindOf(a) == KindNone {
			continue
		}

		r := Root(a)

		switch KindOf(r) {
		case KindOwned:
			if !st.held[r] {
				vf.errorf("%s: borrows operand %d (%v) and consumes its reference", where, i, a)
			}
		case KindHeap:
			if Clobbers(v, r) {
				vf.errorf("%s: borrows operand %d (%v) from the heap and may release it", where, i, a)
			}
		default:
		}
	}
}

func (vf *oVerifier) term(b *mir.Block, st *oState, pad *oState) {
	t := &b.Term
	where := atTerm(b)

	if t.State != nil {
		d, ok := vf.r.TermDeoptExit(b)
		vf.deopt(st, t.State, d, ok, where)
	}

	for i, a := range t.Args {
		vf.valid(st, a, where.withOperand(i))
	}

	if TermConsumes(b) {
		for i, a := range t.Args {
			vf.consume(st, a, where.withOperand(i))
		}
	}

	switch t.Kind {
	case mir.TermReturn:
		vf.sameSet(st, nil, where, "return")
	case mir.TermThrow:
		if len(b.Succs) == 1 {
			vf.edge(b, 0, st)

			return
		}

		vf.sameSet(st, vf.r.TermUnwindSet(b), where, "unwind set")
	case mir.TermTailCall:
		vf.sameSet(st, vf.r.TermUnwindSet(b), where, "unwind set")
	case mir.TermDeopt:
	case mir.TermTry:
		if pad == nil {
			vf.errorf("%s: no trying op", where)

			return
		}

		vf.edge(b, 0, st)
		vf.edge(b, 1, pad)
	default:
		for j := range b.Succs {
			vf.edge(b, j, st)
		}
	}

	if t.Kind != mir.TermThrow && t.Kind != mir.TermTailCall && vf.r.TermUnwindSet(b) != nil {
		vf.errorf("%s: unwind set on a terminator that does not leave", where)
	}
}

// edge hands st over the edge b.Succs[j], consuming the phi operands.
func (vf *oVerifier) edge(b *mir.Block, j int, st *oState) {
	s := b.Succs[j]
	k := predIndex(b, j, s)

	if k < 0 {
		vf.errorf("%v: edge to %v missing from its predecessors", b, s)

		return
	}

	es := &oState{held: cloneSet(st.held), heap: cloneSet(st.heap)}
	if len(s.Preds) == 1 {
		vf.heap[s] = es.heap
	}

	for _, phi := range s.Phis {
		vf.consume(es, phi.Args[k], atOp(s, phi).withOperand(k))
	}

	got := es.held

	want, ok := vf.entry[s]
	if !ok {
		vf.entry[s] = got

		return
	}

	if sameKeys(got, want) {
		return
	}

	for _, v := range sortedValues(got) {
		if !want[v] {
			vf.errorf("%v -> %v: holds %v, which another edge into %v does not", b, s, v, s)
		}
	}

	for _, v := range sortedValues(want) {
		if !got[v] {
			vf.errorf("%v -> %v: does not hold %v, which another edge into %v does", b, s, v, s)
		}
	}
}

// sameKeys reports whether a and b (of only true entries) are equal.
func sameKeys(a, b map[*mir.Value]bool) bool {
	if len(a) != len(b) {
		return false
	}

	for v := range a {
		if !b[v] {
			return false
		}
	}

	return true
}

func sortedValues(m map[*mir.Value]bool) []*mir.Value {
	var out []*mir.Value

	for v, h := range m {
		if h {
			out = append(out, v)
		}
	}

	slices.SortFunc(out, func(a, b *mir.Value) int { return a.ID - b.ID })

	return out
}
