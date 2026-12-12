package opt

import "github.com/ironpark/qngg/aot/internal/mir"

// restartable limits O0 to loops where a failed check can repeat the
// current iteration in the generic copy. fastForm has already established
// that arithmetic and element accesses lower to non-JS operations. No
// writes may precede a check, even through an alias. A store as the last
// instruction of a latch is safe: its bounds check precedes the write.
// An interrupt poll can run once more on the transition to generic code.
func (lp *loopPlan) restartable() bool {
	for _, b := range lp.blocks {
		for i, v := range b.Insts {
			switch v.Op {
			case mir.OpInterruptPoll, mir.OpBinary, mir.OpUnary, mir.OpPostIncDec, mir.OpProj,
				mir.OpCompare, mir.OpStrictEq, mir.OpToBool, mir.OpDup, mir.OpGetElem, mir.OpGetLength:
			case mir.OpPutElem:
				if b.Term.Kind != mir.TermJump || b.Succs[0] != lp.h {
					return false
				}

				if i == len(b.Insts)-1 {
					continue
				}
				// A for-loop's final ++/-- of the index can move before
				// the store in the fast version (see retryEdge).
				if i != len(b.Insts)-2 {
					return false
				}

				step := b.Insts[i+1]
				if step.Op != mir.OpUnary || !lp.i32[step] || step.Args[0] != v.Args[1] ||
					mir.UnaryOp(step.Aux) != mir.UnInc && mir.UnaryOp(step.Aux) != mir.UnDec {
					return false
				}
			default:
				return false
			}
		}
	}

	return true
}

// retryEdge gives the generic header one more predecessor. Take the
// current iteration's header values, not the entry values or the latch
// updates. Register these uses before representation selection so that it
// supplies boxes for any phis it unboxes.
func (lp *loopPlan) retryEdge() *mir.Block {
	// The generic copy is already made. Only move a step checked by
	// restartable, whose operand is defined before the store and whose
	// only effect in the fast version is an overflow check.
	for _, b := range lp.blocks {
		a := b.Insts
		if n := len(a); n >= 2 && a[n-2].Op == mir.OpPutElem {
			a[n-1], a[n-2] = a[n-2], a[n-1]
		}
	}

	retry := lp.f.NewBlock()
	retry.PC = lp.h.PC
	retry.SetTerm(mir.Term{Kind: mir.TermJump, PC: -1, Site: -1})

	generic := lp.cp.blocks[lp.h]
	mir.AddEdge(retry, generic)

	for i, p := range lp.h.Phis {
		generic.Phis[i].AddArg(p)
	}

	return retry
}

// redirectChecks runs after LICM and BCE, which recognize checks by
// their deopt successor. Finalize drops all those now unreachable exits.
func (lp *loopPlan) redirectChecks(retry *mir.Block) {
	for _, b := range lp.liveBlocks() {
		if b.Term.Kind == mir.TermBranch && deoptSucc(b) == 1 {
			removeSucc(b, 1)
			mir.AddEdge(b, retry)
		}
	}
}
