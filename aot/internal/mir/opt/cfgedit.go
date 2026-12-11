package opt

import (
	"slices"

	"github.com/ironpark/qngg/aot/internal/mir"
)

// CFG editing helpers for the O2 passes. They keep use lists exact and
// phi operands positional; the function needs a Finalize afterwards
// (new blocks are appended, unreachable ones are left for it to drop).

// splitBefore moves b's instructions from i on, its terminator and its
// successors into a new block that b jumps to, and returns it.
func splitBefore(f *mir.Func, b *mir.Block, i int) *mir.Block {
	nb := f.NewBlock()
	nb.Insts = slices.Clone(b.Insts[i:])
	b.Insts = slices.Clip(b.Insts[:i])

	for _, v := range nb.Insts {
		v.Block = nb
	}

	if len(nb.Insts) > 0 && nb.Insts[0].PC >= 0 {
		nb.PC = nb.Insts[0].PC
	}

	t := b.Term
	b.SetTerm(mir.Term{})
	nb.SetTerm(t)

	nb.Succs = b.Succs
	b.Succs = nil

	for _, s := range nb.Succs {
		replacePred(s, b, nb)
	}

	b.SetTerm(mir.Term{Kind: mir.TermJump, PC: -1, Site: -1})
	mir.AddEdge(b, nb)

	return nb
}

// replacePred makes s's predecessor entries for old name nb (the edges
// moved from old to nb).
func replacePred(s, old, nb *mir.Block) {
	for k, p := range s.Preds {
		if p == old {
			s.Preds[k] = nb
		}
	}
}

// splitAfter splits b after v (one of its instructions) and returns the
// block holding what followed v. When v is the trying op of a TermTry it
// stays last in b, and a new block on its normal edge is returned
// instead.
func splitAfter(f *mir.Func, b *mir.Block, v *mir.Value) *mir.Block {
	i := slices.Index(b.Insts, v)

	if i == len(b.Insts)-1 && b.Term.Kind == mir.TermTry {
		// The normal successor of a try must have it as its only
		// predecessor: join after it.
		return splitEdge(f, splitEdge(f, b, 0), 0)
	}

	return splitBefore(f, b, i+1)
}

// splitEdge puts a new block on edge k of b (b -> b.Succs[k]) and returns
// it.
func splitEdge(f *mir.Func, b *mir.Block, k int) *mir.Block {
	s := b.Succs[k]
	nb := f.NewBlock()
	nb.Succs = []*mir.Block{s}

	for j, p := range s.Preds {
		if p == b {
			s.Preds[j] = nb

			break
		}
	}

	b.Succs[k] = nb
	nb.Preds = []*mir.Block{b}
	nb.SetTerm(mir.Term{Kind: mir.TermJump, PC: -1, Site: -1})

	return nb
}

// setBranch ends b, which must have no successors, with a branch on cond.
func setBranch(b *mir.Block, cond *mir.Value, then, els *mir.Block, pc int32) {
	b.SetTerm(mir.Term{Kind: mir.TermBranch, Args: []*mir.Value{cond}, PC: pc, Site: -1})
	mir.AddEdge(b, then)
	mir.AddEdge(b, els)
}

// setJump ends b, which must have no successors, with a jump to to.
func setJump(b, to *mir.Block) {
	b.SetTerm(mir.Term{Kind: mir.TermJump, PC: -1, Site: -1})
	mir.AddEdge(b, to)
}

// removeSucc removes successor k of b: the edge, the predecessor entry
// of the successor and the matching phi operands.
func removeSucc(b *mir.Block, k int) {
	s := b.Succs[k]
	b.Succs = slices.Delete(b.Succs, k, k+1)

	j := slices.Index(s.Preds, b)
	if j < 0 {
		return
	}

	s.Preds = slices.Delete(s.Preds, j, j+1)

	for _, phi := range s.Phis {
		phi.RemoveArg(j)
	}
}

// clearTerm drops b's terminator and every outgoing edge.
func clearTerm(b *mir.Block) {
	for len(b.Succs) > 0 {
		removeSucc(b, len(b.Succs)-1)
	}

	b.SetTerm(mir.Term{})
}

// replaceUses makes every use of v but those of except use w instead.
func replaceUses(v, w, except *mir.Value) {
	if except == nil {
		v.ReplaceAllUsesWith(w)

		return
	}

	var keep []int

	for i, a := range except.Args {
		if a == v {
			keep = append(keep, i)
		}
	}

	v.ReplaceAllUsesWith(w)

	for _, i := range keep {
		except.SetArg(i, v)
	}
}

// endTry turns b's TermTry, whose trying op the caller removed, into a
// jump to its normal successor.
func endTry(b *mir.Block) {
	if b.Term.Kind != mir.TermTry {
		return
	}

	removeSucc(b, 1)
	b.SetTerm(mir.Term{Kind: mir.TermJump, PC: -1, Site: -1})
}

// isTryOp reports whether v is the trying op of a TermTry block.
func isTryOp(v *mir.Value) bool {
	b := v.Block

	return b.Term.Kind == mir.TermTry && len(b.Insts) > 0 && b.Insts[len(b.Insts)-1] == v
}
