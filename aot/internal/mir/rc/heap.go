package rc

import (
	"fmt"
	"slices"

	"github.com/ironpark/qngg/aot/internal/mir"
)

// stateUsers maps each frame state to the values and terminator blocks
// carrying it or a state of an inlined body it is an outer state of: an
// inlined body's states share their callers' states (FrameState.Outer),
// whose slots a deopt at any of them reads (a call of a function read
// from a closure variable keeps the function, a heap borrow, in its
// state; Web Tooling's source-map and uglify failed VerifyOwnership when
// those carriers were left out).
type stateUsers struct {
	vals  map[*mir.FrameState][]*mir.Value
	terms map[*mir.FrameState][]*mir.Block
}

func collectStateUsers(f *mir.Func) stateUsers {
	su := stateUsers{vals: map[*mir.FrameState][]*mir.Value{}, terms: map[*mir.FrameState][]*mir.Block{}}

	for _, b := range f.Blocks {
		for _, v := range b.Insts {
			for s := v.State; s != nil; s = s.Outer {
				su.vals[s] = append(su.vals[s], v)
			}
		}

		for s := b.Term.State; s != nil; s = s.Outer {
			su.terms[s] = append(su.terms[s], b)
		}
	}

	return su
}

// window is the borrow of one heap-borrowed value in its block: from its
// definition to the first op that clobbers it (end: the op's index, or
// len(Insts) if none does). members are the root and the aliases of it
// defined inside the window.
type window struct {
	root    *mir.Value
	end     int
	members []*mir.Value
}

// promoteHeapBorrows keeps every heap-borrowed value (and alias of one)
// valid at each of its uses (plan D4): a use past the end of the borrow
// (after a clobbering op, as a borrowed operand of the clobbering op
// itself, in another block or as a phi operand) is renamed to a Dup taken
// at the end of the borrow, which is owned from then on. Uses inside the
// window stay borrowed; Insert dups them only where they are consumed.
func promoteHeapBorrows(f *mir.Func, st *Stats) error {
	su := collectStateUsers(f)

	for _, b := range f.Blocks {
		if err := promoteBlock(b, su, st); err != nil {
			return err
		}
	}

	return nil
}

// promoteBlock promotes the heap borrows defined in b.
func promoteBlock(b *mir.Block, su stateUsers, st *Stats) error {
	wins := heapWindows(b)
	if len(wins) == 0 {
		return nil
	}

	n := len(b.Insts)

	var trying *mir.Value
	if b.Term.Kind == mir.TermTry && n > 0 {
		trying = b.Insts[n-1]
	}

	pos := make(map[*mir.Value]int, n)
	for i, v := range b.Insts {
		pos[v] = i
	}

	// before[i] are the Dups to place before instruction i (n: at the end).
	before := make([][]*mir.Value, n+1)
	promoted := false

	for _, w := range wins {
		for _, m := range w.members {
			uses, err := pastUses(b, w, m, pos, su)
			if err != nil {
				return err
			}

			if len(uses) == 0 {
				continue
			}

			st.Dups++
			st.PromotedHeap++

			if m == trying {
				// Defined on the normal edge only: copy it at the start of
				// the normal successor, where the borrow still holds.
				s := b.Succs[0]
				renameUses(uses, newDup(s, projRunEnd(s, m), m))

				continue
			}

			at := w.end
			if at == n && trying != nil {
				at-- // keep the trying op last; it does not clobber m
			}

			d := b.NewValue(mir.OpDup, 0, m)
			d.Type, d.PC = m.Type, m.PC
			renameUses(uses, d)
			before[at] = append(before[at], d)
			promoted = true
		}
	}

	if promoted {
		// NewValue appended the Dups; place each before its window's end.
		out := make([]*mir.Value, 0, len(b.Insts))

		for i := range n + 1 {
			out = append(out, before[i]...)

			if i < n {
				out = append(out, b.Insts[i])
			}
		}

		b.Insts = out
	}

	return nil
}

// heapWindows returns the borrow windows of the heap-borrowed values
// defined in b.
func heapWindows(b *mir.Block) []*window {
	var (
		all  []*window
		open []*window
	)

	member := map[*mir.Value]*window{}

	for i, v := range b.Insts {
		// v's own clobber ends windows before v's result exists.
		open = slices.DeleteFunc(open, func(w *window) bool {
			if Clobbers(v, w.root) {
				w.end = i

				return true
			}

			return false
		})

		switch KindOf(v) {
		case KindHeap:
			w := &window{root: v, end: -1, members: []*mir.Value{v}}
			all = append(all, w)
			open = append(open, w)
			member[v] = w
		case KindArg:
			if w := member[v.Args[v.Info().ResFrom]]; w != nil && w.end < 0 {
				w.members = append(w.members, v)
				member[v] = w
			}
		default:
		}
	}

	for _, w := range open {
		w.end = len(b.Insts)
	}

	return all
}

// pastUses returns the uses of member m of window w past the end of the
// borrow.
func pastUses(b *mir.Block, w *window, m *mir.Value, pos map[*mir.Value]int, su stateUsers) ([]mir.Use, error) {
	n := len(b.Insts)

	// userPast reports whether a use by u is past the window; a borrowing
	// use by the clobbering op is.
	userPast := func(u *mir.Value, borrow bool) bool {
		if u.Block != b {
			return true
		}

		p := pos[u]

		return p > w.end || p == w.end && borrow && p < n
	}
	termPast := func(tb *mir.Block) bool { return tb != b || w.end < n }

	var out []mir.Use

	for _, u := range m.Uses() {
		past := false

		switch {
		case u.User != nil:
			past = UsesValues(u.User) &&
				(u.User.Op == mir.OpPhi || userPast(u.User, OperandOwn(u.User, u.Index) == mir.Borrow))
		case u.Block != nil:
			past = termPast(u.Block)
		case u.State != nil:
			var err error
			if past, err = stateUsePast(u.State, su, userPast, termPast); err != nil {
				return nil, fmt.Errorf("rc: %v: %w %v", b, err, m)
			}
		}

		if past {
			out = append(out, u)
		}
	}

	return out, nil
}

// stateUsePast reports whether the users of s are past a window; they
// must all be or none.
func stateUsePast(s *mir.FrameState, su stateUsers, userPast func(*mir.Value, bool) bool,
	termPast func(*mir.Block) bool,
) (bool, error) {
	in, beyond := 0, 0

	for _, x := range su.vals[s] {
		if userPast(x, false) {
			beyond++
		} else {
			in++
		}
	}

	for _, tb := range su.terms[s] {
		if termPast(tb) {
			beyond++
		} else {
			in++
		}
	}

	if in > 0 && beyond > 0 {
		return false, fmt.Errorf("s%d is used inside and past the borrow of", s.ID)
	}

	return beyond > 0, nil
}

// renameUses makes each of uses (operand, terminator or state uses of one
// value) use d instead.
func renameUses(uses []mir.Use, d *mir.Value) {
	for _, u := range uses {
		switch {
		case u.User != nil:
			u.User.SetArg(u.Index, d)
		case u.Block != nil:
			t := u.Block.Term
			t.Args = slices.Clone(t.Args)
			t.Args[u.Index] = d
			u.Block.SetTerm(t)
		case u.State != nil:
			u.State.SetSlot(u.Index, d)
		}
	}
}

// newDup inserts a Dup of v at position i of b.
func newDup(b *mir.Block, i int, v *mir.Value) *mir.Value {
	d := b.InsertValueAt(i, mir.OpDup, 0, v)
	d.Type, d.PC = v.Type, v.PC

	return d
}

// projRunEnd returns the index in b after the projections of op that
// start b (or follow op in b).
func projRunEnd(b *mir.Block, op *mir.Value) int {
	i := 0
	if op.Block == b {
		i = slices.Index(b.Insts, op) + 1
	}

	for i < len(b.Insts) && b.Insts[i].Op == mir.OpProj && b.Insts[i].Args[0] == op {
		i++
	}

	return i
}
