package opt

import (
	"slices"

	"github.com/ironpark/qngg/aot/internal/mir"
)

// Loop-invariant code motion and guard hoisting for a versioned loop's
// fast version (plan D5, D10). Only the effect model says what may move:
//
//   - A value moves to the entry checks when its operands are defined
//     outside the loop, it carries no frame state and no flag, it writes
//     nothing, and nothing in the loop writes a category it reads. Reads
//     that are only valid under a guard (a slot load) move only once that
//     guard has moved; an epoch check never moves (the RC pass inserts
//     releases later, which may bump the epoch).
//   - A guard (a branch to a deopt block) whose condition is invariant
//     and whose block runs on every iteration (it dominates the latches)
//     becomes an entry check: failing it at the entry runs the generic
//     version instead of deopting, and the loop's copy of the guard
//     becomes a jump.

// hoist runs LICM and guard hoisting on the fast version until nothing
// moves.
func (lp *loopPlan) hoist() {
	for {
		writes := lp.loopWrites()
		moved := lp.licm(writes)

		if !lp.hoistGuards(writes) && !moved {
			return
		}
	}
}

// loopWrites is what the fast version's ops may write.
func (lp *loopPlan) loopWrites() mir.Effects {
	var w mir.Effects

	for _, b := range lp.blocks {
		if !lp.inL[b] {
			continue
		}

		for _, v := range b.Insts {
			w |= v.Info().Writes
		}
	}

	return w
}

// licm moves the invariant values of the fast version to the entry
// checks and reports whether it moved any.
func (lp *loopPlan) licm(writes mir.Effects) bool {
	moved := false

	for _, b := range lp.liveBlocks() {
		for _, v := range slices.Clone(b.Insts) {
			if !lp.movable(v, writes) {
				continue
			}

			b.Insts = slices.DeleteFunc(b.Insts, func(x *mir.Value) bool { return x == v })
			e := lp.entry.cur
			e.Insts = append(e.Insts, v)
			v.Block = e
			moved = true
		}
	}

	return moved
}

// liveBlocks returns the blocks of the fast version, header first and in
// an order where a block's dominators come before it.
func (lp *loopPlan) liveBlocks() []*mir.Block {
	var out []*mir.Block

	seen := map[*mir.Block]bool{}

	var walk func(b *mir.Block)

	walk = func(b *mir.Block) {
		if seen[b] || !lp.inL[b] {
			return
		}

		seen[b] = true

		for _, s := range b.Succs {
			if s != lp.h {
				walk(s)
			}
		}

		out = append(out, b)
	}

	walk(lp.h)
	slices.Reverse(out)

	return out
}

// movable reports whether v can move to the loop's entry.
func (lp *loopPlan) movable(v *mir.Value, writes mir.Effects) bool {
	in := v.Info()

	switch {
	case v.State != nil || in.Flags != 0 || in.Writes != 0 || in.ResOwn == mir.ResBorrowHeap:
		return false
	case in.Reads&writes != 0 && !lp.o.HoistClobbered:
		return false
	}

	for _, a := range v.Args {
		if lp.inL[a.Block] {
			return false
		}
	}

	switch v.Op {
	case mir.OpAssume, mir.OpStressCheck, mir.OpEpochOK, mir.OpLoadHolderSlot, mir.OpDeoptCount:
		return false
	case mir.OpCharCodeAt, mir.OpCFuncNe:
		// The string or C function can only be dereferenced after its
		// receiver or identity guard, even if its operands are invariant.
		return false
	case mir.OpLoadSlot:
		// Valid only under its shape guard: hoisted with it.
		return lp.proven[v.Block]
	case mir.OpLoadElem, mir.OpLoadElemI32, mir.OpLoadElemNum, mir.OpElemIsI32:
		// The index is in bounds only under its (in-loop) check.
		return false
	}

	return in.Pure || in.Reads != 0
}

// hoistGuards turns the fast version's invariant guards into entry
// checks and reports whether it moved any.
func (lp *loopPlan) hoistGuards(writes mir.Effects) bool {
	dom := lp.domInLoop()
	latches := lp.latches()
	moved := false

	for _, b := range lp.liveBlocks() {
		if b.Term.Kind != mir.TermBranch {
			continue
		}

		k := deoptSucc(b)
		if k != 1 {
			continue
		}

		cond := b.Term.Args[0]
		if lp.inL[cond.Block] {
			continue
		}

		every := true
		for _, l := range latches {
			every = every && dom(b, l)
		}

		if !every {
			continue
		}

		// cond's operands may read what the loop writes only if the
		// mutation says so (movable checked them when cond moved; a
		// condition defined before the loop reads the entry state).
		_ = writes

		lp.entry.guard(cond)
		removeSucc(b, k)
		b.SetTerm(mir.Term{Kind: mir.TermJump, PC: -1, Site: -1})

		next := b.Succs[0]
		lp.proven[next] = true
		lp.o.Stats.Hoisted++
		lp.o.Stats.Guards--
		moved = true
	}

	return moved
}

// deoptSucc returns the successor of b's branch that is a deopt block
// only b reaches, or -1.
func deoptSucc(b *mir.Block) int {
	for k, s := range b.Succs {
		if s.Term.Kind == mir.TermDeopt && len(s.Preds) == 1 && len(s.Insts) <= 1 {
			return k
		}
	}

	return -1
}

// latches returns the fast version's blocks that branch back to the
// header.
func (lp *loopPlan) latches() []*mir.Block {
	var out []*mir.Block

	for _, p := range lp.h.Preds {
		if lp.inL[p] {
			out = append(out, p)
		}
	}

	return out
}

// domInLoop returns the dominance relation of the fast version's blocks
// (from the header, over the loop's edges).
func (lp *loopPlan) domInLoop() func(a, b *mir.Block) bool {
	blocks := lp.liveBlocks()
	idx := map[*mir.Block]int{}

	for i, b := range blocks {
		idx[b] = i
	}

	n := len(blocks)
	dom := make([][]bool, n)

	for i := range dom {
		dom[i] = make([]bool, n)

		for j := range dom[i] {
			dom[i][j] = i != 0 || j == 0
		}
	}

	for changed := true; changed; {
		changed = false

		for i := 1; i < n; i++ {
			nd := make([]bool, n)

			first := true

			for _, p := range blocks[i].Preds {
				j, ok := idx[p]
				if !ok {
					continue
				}

				for k := range nd {
					if first {
						nd[k] = dom[j][k]
					} else {
						nd[k] = nd[k] && dom[j][k]
					}
				}

				first = false
			}

			nd[i] = true

			if !slices.Equal(nd, dom[i]) {
				dom[i] = nd
				changed = true
			}
		}
	}

	return func(a, b *mir.Block) bool {
		i, ok1 := idx[a]
		j, ok2 := idx[b]

		return ok1 && ok2 && dom[j][i]
	}
}
