package opt

import (
	"slices"

	"github.com/ironpark/qngg/aot/internal/mir"
)

// hoistClosure recognizes a raw closure read for representation selection.
// Only restartable loops qualify. They cannot write a cell or run JS, and
// the entry tag checks reject non-numbers (including the TDZ marker).
func (lp *loopPlan) hoistClosure(x *mir.Value) bool {
	return lp.o.RestartOnMiss && x.Op == mir.OpLoadClosure
}

// indexUsesOnly permits eliding ToPropertyKey in a compound assignment
// when the only consumers check the key as a dense array index.
func indexUsesOnly(v *mir.Value) bool {
	for _, u := range v.Uses() {
		if u.User == nil || u.Index != 1 || u.User.Op != mir.OpGetElem && u.User.Op != mir.OpPutElem {
			return false
		}
	}

	return true
}

// restartable limits O0 to loops where a failed check can repeat the
// current iteration in the generic copy. fastForm has already established
// that arithmetic and element accesses lower to non-JS operations. No
// writes may precede a check, even through an alias. Only stores in a
// latch can be deferred until all its checks (including the final index
// steps) pass. An interrupt poll can run once more on the transition.
func (lp *loopPlan) restartable() bool {
	for _, b := range lp.blocks {
		if !lp.restartableBlock(b) {
			return false
		}
	}

	return true
}

func (lp *loopPlan) restartableBlock(b *mir.Block) bool {
	last := -1

	for i, v := range b.Insts {
		if v.Op == mir.OpPutElem {
			last = i
		}
	}

	var writes []*mir.Value

	for i, v := range b.Insts {
		if last >= 0 && i > last {
			if v.Op != mir.OpUnary || !lp.i32[v] || mir.UnaryOp(v.Aux) != mir.UnInc && mir.UnaryOp(v.Aux) != mir.UnDec {
				return false
			}

			continue
		}

		switch v.Op {
		case mir.OpToPropKey2, mir.OpLoadClosure, mir.OpConstPool, mir.OpBinary, mir.OpUnary, mir.OpPostIncDec, mir.OpProj,
			mir.OpCompare, mir.OpStrictEq, mir.OpToBool, mir.OpDup, mir.OpGetLength:
		case mir.OpInterruptPoll:
			if len(writes) != 0 {
				return false
			}
		case mir.OpGetElem:
			// Preserve read-after-write dependencies. Distinct SSA
			// values can still be the same array at run time.
			if !lp.checkAliases(writes, v.Args[0]) {
				return false
			}
		case mir.OpPutElem:
			if b.Term.Kind != mir.TermJump || b.Succs[0] != lp.h {
				return false
			}

			writes = append(writes, v.Args[0])
		default:
			return false
		}
	}

	return true
}

// checkAliases records the entry checks required to move a read
// ahead of the preceding stores in this latch.
func (lp *loopPlan) checkAliases(writes []*mir.Value, read *mir.Value) bool {
	for _, a := range writes {
		pair := [2]*mir.Value{a, read}
		if a == read {
			return false
		}

		if !slices.Contains(lp.distinct, pair) {
			// Bound the quadratic case of alternating reads and writes.
			if len(lp.distinct) >= 16 {
				return false
			}

			lp.distinct = append(lp.distinct, pair)
		}
	}

	return true
}

// prepareRetry runs after cloning. Keep closure reads in the generic
// copy so getters and conversions there can change the next iteration's
// bound. In the fast copy move the writes to the end, in source order.
// The rewriter places all their bounds checks before the first store.
func (lp *loopPlan) prepareRetry() {
	for _, pair := range lp.distinct {
		lp.entry.guard(lp.entry.val(mir.OpArrayDistinct, 0, pair[0], pair[1]))
	}

	for _, b := range lp.blocks {
		var stores []*mir.Value

		b.Insts = slices.DeleteFunc(b.Insts, func(v *mir.Value) bool {
			switch v.Op {
			case mir.OpLoadClosure:
				v.Block = lp.entry.cur
				v.Block.Insts = append(v.Block.Insts, v)
			case mir.OpPutElem:
				stores = append(stores, v)
			default:
				return false
			}

			return true
		})
		b.Insts = append(b.Insts, stores...)
	}
}

// retryEdge gives the generic header one more predecessor. Take the
// current iteration's header values, not the entry values or the latch
// updates. Register these uses before representation selection so that it
// supplies boxes for any phis it unboxes.
func (lp *loopPlan) retryEdge() *mir.Block {
	lp.prepareRetry()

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

// floatArithmetic keeps the fast loop's non-integer arithmetic in f64,
// including loop-carried accumulators. The rewriter has already checked
// every input (including the incoming operands of number phis). First
// box results for tagged consumers, such as stores and the retry edge,
// then bypass those boxes inside the chain. DCE removes unused boxes.
func (r *rewriter) floatArithmetic() {
	var vals []*mir.Value

	for _, b := range r.lp.liveBlocks() {
		for _, p := range b.Phis {
			if r.lp.num[p] && slices.ContainsFunc(p.Uses(), func(u mir.Use) bool {
				return u.User != nil && u.User.Op == mir.OpNumArith
			}) {
				vals = append(vals, p)
			}
		}

		for _, v := range b.Insts {
			if v.Op == mir.OpNumArith || v.Op == mir.OpNumCmp {
				vals = append(vals, v)
			}
		}
	}

	for _, v := range vals {
		if v.Op == mir.OpNumCmp {
			v.Op = mir.OpF64Cmp

			continue
		}

		if v.Op == mir.OpNumArith {
			v.Op = mir.OpF64Arith
		}

		v.Rep = mir.RepFloat64
		v.Type = mir.TNumber
		box := r.after(v, mir.OpBoxDouble, 0)
		v.ReplaceAllUsesWith(box)
		box.AddArg(v)
	}

	for _, v := range vals {
		for i, x := range v.Args {
			var f *mir.Value

			switch {
			case x.Op == mir.OpBoxDouble:
				f = x.Args[0]
			case v.Op == mir.OpPhi:
				f = v.Block.Preds[i].NewValue(mir.OpUnboxFloat64, 0, x)
			default:
				f = r.ins(v, mir.OpUnboxFloat64, 0, x)
			}

			v.SetArg(i, f)
		}
	}
}
