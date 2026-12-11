package mir

import (
	"fmt"
	"slices"
)

// succCount returns the number of successors terminator kind k needs: lo
// to hi inclusive.
func succCount(k TermKind) (lo, hi int) {
	switch k {
	case TermJump:
		return 1, 1
	case TermBranch, TermTry:
		return 2, 2
	case TermThrow:
		return 0, 1
	case TermReturn, TermDeopt, TermTailCall:
		return 0, 0
	default:
		return -1, -1
	}
}

// Finalize puts f into canonical form (generalized from ir.Finalize): it
// drops the blocks unreachable from Blocks[0] (and their entries in the
// Preds of reachable blocks with the matching phi operands), orders Blocks
// in reverse postorder (a block is directly followed by the subtree of its
// first successor), renumbers blocks, values and frame states densely and
// drops the states no value or terminator uses. Succs are the front end's
// (AddEdge); Preds must list every edge between reachable blocks. It
// returns an error, never panics, on a malformed function.
func Finalize(f *Func) error {
	index, err := checkFinalizeInput(f)
	if err != nil {
		return err
	}

	post := newGraph(f).postorder()
	reachable := make([]bool, len(f.Blocks))

	for _, i := range post {
		reachable[i] = true
	}

	if err := dropUnreachable(f, index, reachable); err != nil {
		return err
	}

	order := make([]*Block, 0, len(post))
	for _, i := range slices.Backward(post) {
		order = append(order, f.Blocks[i])
	}

	f.Blocks = order
	f.nextBlock = len(order)
	id := 0

	for bi, b := range order {
		b.ID = bi

		for _, v := range b.Phis {
			v.ID = id
			id++
		}

		for _, v := range b.Insts {
			v.ID = id
			id++
		}
	}

	f.NumValues = id
	pruneStates(f)

	return nil
}

// checkFinalizeInput checks the blocks and edges Finalize relies on and
// returns each block's position.
func checkFinalizeInput(f *Func) (map[*Block]int, error) {
	if len(f.Blocks) == 0 {
		return nil, fmt.Errorf("mir: finalize %s: no blocks", f.Name)
	}

	index := make(map[*Block]int, len(f.Blocks))

	for i, b := range f.Blocks {
		if b == nil {
			return nil, fmt.Errorf("mir: finalize %s: Blocks[%d] is nil", f.Name, i)
		}

		if _, dup := index[b]; dup {
			return nil, fmt.Errorf("mir: finalize %s: block %v listed twice", f.Name, b)
		}

		index[b] = i
	}

	for _, b := range f.Blocks {
		lo, hi := succCount(b.Term.Kind)
		if lo < 0 || len(b.Succs) < lo || len(b.Succs) > hi {
			return nil, fmt.Errorf("mir: finalize %s: %v: %v with %d successors", f.Name, b, b.Term.Kind, len(b.Succs))
		}

		for _, s := range b.Succs {
			if _, ok := index[s]; !ok {
				return nil, fmt.Errorf("mir: finalize %s: %v: successor outside the function", f.Name, b)
			}
		}
	}

	return index, nil
}

// dropUnreachable removes the edges from unreachable blocks (with the
// matching phi operands) and the uses the unreachable blocks make.
func dropUnreachable(f *Func, index map[*Block]int, reachable []bool) error {
	for i, b := range f.Blocks {
		if !reachable[i] {
			continue
		}

		if i == 0 && len(b.Preds) > 0 {
			return fmt.Errorf("mir: finalize %s: entry block has predecessors", f.Name)
		}

		for k, pred := range slices.Backward(b.Preds) {
			if p, ok := index[pred]; ok && reachable[p] {
				continue
			}

			b.Preds = slices.Delete(b.Preds, k, k+1)

			for _, phi := range b.Phis {
				if k < len(phi.Args) {
					phi.RemoveArg(k)
				}
			}
		}
	}

	// Afterwards only frame states may still use the unreachable blocks'
	// values (and Verify rejects a kept state that does).
	for i, b := range f.Blocks {
		if reachable[i] {
			continue
		}

		for _, v := range slices.Concat(b.Phis, b.Insts) {
			v.dropArgs()
		}

		b.SetTerm(Term{})
	}

	for i, b := range f.Blocks {
		if reachable[i] {
			continue
		}

		if v := usedOutsideStates(b); v != nil {
			return fmt.Errorf("mir: finalize %s: %v of unreachable %v is used", f.Name, v, b)
		}
	}

	return nil
}

// usedOutsideStates returns a value of b used by an operand or a
// terminator, nil if none.
func usedOutsideStates(b *Block) *Value {
	for _, v := range slices.Concat(b.Phis, b.Insts) {
		for _, u := range v.uses {
			if u.State == nil {
				return v
			}
		}
	}

	return nil
}

// PruneStates drops the frame states no value or terminator uses (their
// uses of values with them) and renumbers the rest.
func PruneStates(f *Func) { pruneStates(f) }

// pruneStates drops the frame states no reachable value or terminator
// uses and renumbers the rest.
func pruneStates(f *Func) {
	used := make(map[*FrameState]bool, len(f.States))

	mark := func(s *FrameState) {
		for ; s != nil && !used[s]; s = s.Outer {
			used[s] = true
		}
	}

	for _, b := range f.Blocks {
		for _, v := range b.Insts {
			mark(v.State)
		}

		mark(b.Term.State)
	}

	kept := f.States[:0]

	for _, s := range f.States {
		if used[s] {
			s.ID = len(kept)
			kept = append(kept, s)

			continue
		}

		for i := range s.NumAllSlots() {
			if sl := s.slotAt(i); sl.V != nil {
				sl.V.removeUse(Use{State: s, Index: i})
			}
		}
	}

	clear(f.States[len(kept):])
	f.States = kept
}
