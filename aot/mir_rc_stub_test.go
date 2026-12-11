package aot

import (
	"fmt"
	"slices"

	"github.com/ironpark/qngg/aot/internal/mir"
)

// A temporary stand-in for the RC pass (mir/rc, written in parallel), so
// the MIR O0 tests can run before it lands. It is deliberately naive: every
// consuming use takes a fresh Dup, borrowed heap and argument results are
// duplicated at once, and every owned value is freed where it dies, on
// each path (critical edges split for that). Frees after an op ending a
// try go to both successors; frees on a handler edge go into the landing
// pad after its closes. Delete it when mir/rc lands.
func init() {
	mirRCPass = stubRC
}

const stubRCTypes = mir.TString | mir.TSymbol | mir.TBigInt | mir.TObject

func stubRCValue(v *mir.Value) bool {
	return v.Rep == mir.RepTagged && v.Type&stubRCTypes != 0
}

func stubIsPad(b *mir.Block) bool {
	return len(b.Insts) > 0 && b.Insts[0].Op == mir.OpCatch
}

func stubRC(f *mir.Func) error {
	stubSplitCriticalEdges(f)

	if err := mir.Finalize(f); err != nil {
		return fmt.Errorf("rc stub: %w", err)
	}

	stubOwnBorrows(f)
	consumed := stubDupConsumed(f)
	stubInsertFrees(f, consumed)

	return nil
}

// stubSplitCriticalEdges splits the edges of branches into blocks with
// several predecessors.
func stubSplitCriticalEdges(f *mir.Func) {
	for _, p := range slices.Clone(f.Blocks) {
		if p.Term.Kind != mir.TermBranch {
			continue
		}

		for k, s := range p.Succs {
			if len(s.Preds) < 2 {
				continue
			}

			n := f.NewBlock()
			n.SetTerm(mir.Term{Kind: mir.TermJump, Site: -1, PC: -1})

			// The k-th edge of p to s: count p's earlier edges to s.
			nth := 0

			for j := range k {
				if p.Succs[j] == s {
					nth++
				}
			}

			for i, q := range s.Preds {
				if q != p {
					continue
				}

				if nth == 0 {
					s.Preds[i] = n

					break
				}

				nth--
			}

			p.Succs[k] = n
			n.Preds = []*mir.Block{p}
			n.Succs = []*mir.Block{s}
		}
	}
}

// stubInsertAfter inserts a value after v: after it in its block, or at
// the start of the normal successor of the try v ends.
func stubInsertAfter(v *mir.Value, op mir.Op, args ...*mir.Value) *mir.Value {
	b := v.Block
	i := slices.Index(b.Insts, v)

	if i == len(b.Insts)-1 && b.Term.Kind == mir.TermTry {
		return b.Succs[0].InsertValueAt(0, op, 0, args...)
	}

	return b.InsertValueAt(i+1, op, 0, args...)
}

// stubOwnBorrows replaces the results borrowed from the heap by owned
// duplicates, and the results borrowed from an operand (CheckInit's) by
// that operand, which they equal.
func stubOwnBorrows(f *mir.Func) {
	for _, b := range f.Blocks {
		for _, v := range slices.Clone(b.Insts) {
			in := v.Info()

			switch {
			case in.ResOwn == mir.ResBorrowArg:
				v.ReplaceAllUsesWith(v.Args[in.ResFrom])
			case in.ResOwn == mir.ResBorrowHeap && stubRCValue(v) && v.NumUses() > 0:
				d := stubInsertAfter(v, mir.OpDup, v)
				d.Type = v.Type
				v.ReplaceAllUsesWith(d)
				d.SetArg(0, v)
			}
		}
	}
}

// stubDupConsumed gives each consuming use (op operands, phi operands,
// the operands of returns, throws and tail calls) a fresh duplicate, and
// returns those.
func stubDupConsumed(f *mir.Func) map[*mir.Value]bool {
	consumed := map[*mir.Value]bool{}

	dup := func(b *mir.Block, at int, a *mir.Value) *mir.Value {
		d := b.InsertValueAt(at, mir.OpDup, 0, a)
		d.Type = a.Type
		consumed[d] = true

		return d
	}

	for _, b := range f.Blocks {
		rethrow := stubIsPad(b) && b.Term.Kind == mir.TermThrow

		for i := 0; i < len(b.Insts); i++ {
			v := b.Insts[i]
			if consumed[v] {
				continue
			}

			in := v.Info()

			for k, a := range v.Args {
				// A pad's closes run before its other ops (gen.pad): they
				// consume the iterator itself.
				if in.OperandOwn(k) == mir.Consume && stubRCValue(a) && v.Op != mir.OpIteratorCloseThrow {
					d := dup(b, i, a)
					v.SetArg(k, d)
					i++
				}
			}
		}

		switch b.Term.Kind {
		case mir.TermReturn, mir.TermThrow, mir.TermTailCall:
			if rethrow {
				break
			}

			t := b.Term
			t.Args = slices.Clone(t.Args)

			for k, a := range t.Args {
				if stubRCValue(a) {
					t.Args[k] = dup(b, len(b.Insts), a)
				}
			}

			b.SetTerm(t)
		default:
		}
	}

	for _, b := range f.Blocks {
		for _, phi := range b.Phis {
			for k, a := range phi.Args {
				if stubRCValue(a) {
					p := b.Preds[k]
					phi.SetArg(k, dup(p, len(p.Insts), a))
				}
			}
		}
	}

	return consumed
}

type stubFree struct {
	b   *mir.Block
	pos int
	v   *mir.Value
}

// stubStart is where code entering b starts: after a landing pad's catch
// and closes.
func stubStart(b *mir.Block) int {
	if !stubIsPad(b) {
		return 0
	}

	i := 1
	for i < len(b.Insts) && (b.Insts[i].Op == mir.OpIteratorCloseThrow || b.Insts[i].Op.IsConst()) {
		i++
	}

	return i
}

// stubInsertFrees frees each owned value (except the consumed duplicates)
// where it dies.
func stubInsertFrees(f *mir.Func, consumed map[*mir.Value]bool) {
	live := mir.ComputeLiveness(f)

	var frees []stubFree

	owned := func(v *mir.Value) bool {
		if consumed[v] || !stubRCValue(v) || v.Info().ResOwn != mir.ResOwned {
			return false
		}

		// A rethrowing pad leaves its exception pending.
		return v.Op != mir.OpCatch || v.Block.Term.Kind == mir.TermJump
	}

	atStart := func(s *mir.Block, v *mir.Value) {
		if stubIsPad(s) && s.Term.Kind != mir.TermJump {
			return // the exception exit frees it
		}

		frees = append(frees, stubFree{s, stubStart(s), v})
	}

	byID := map[int]*mir.Value{}

	for _, b := range f.Blocks {
		for _, v := range b.Phis {
			byID[v.ID] = v
		}

		for _, v := range b.Insts {
			byID[v.ID] = v
		}
	}

	for _, b := range f.Blocks {
		in, out := live.In[b.ID], live.Out[b.ID]

		var cands []*mir.Value

		for _, id := range in.Members() {
			if v := byID[id]; v != nil && owned(v) {
				cands = append(cands, v)
			}
		}

		for _, v := range b.Phis {
			if owned(v) {
				cands = append(cands, v)
			}
		}

		for _, v := range b.Insts {
			if owned(v) {
				cands = append(cands, v)
			}
		}

		tryOp := (*mir.Value)(nil)
		if b.Term.Kind == mir.TermTry && len(b.Insts) > 0 {
			tryOp = b.Insts[len(b.Insts)-1]
		}

		for _, v := range cands {
			if v == tryOp {
				// Defined on the normal edge only.
				if !live.In[b.Succs[0].ID].Has(v.ID) {
					atStart(b.Succs[0], v)
				}

				continue
			}

			if out.Has(v.ID) {
				for _, s := range b.Succs {
					if !live.In[s.ID].Has(v.ID) {
						atStart(s, v)
					}
				}

				continue
			}

			last := -1
			closed := false

			for i, u := range b.Insts {
				if u == v {
					last = i
				}

				if slices.Contains(u.Args, v) {
					last = i
					closed = u.Op == mir.OpIteratorCloseThrow
				}
			}

			switch {
			case closed:
				// Consumed by the close.
			case last < 0 && v.Op == mir.OpPhi:
				frees = append(frees, stubFree{b, 0, v})
			case last < 0:
				atStart(b, v)
			case b.Insts[last] == tryOp:
				for _, s := range b.Succs {
					atStart(s, v)
				}
			case stubIsPad(b) && last < stubStart(b):
				if b.Term.Kind == mir.TermJump {
					frees = append(frees, stubFree{b, stubStart(b), v})
				}
			default:
				frees = append(frees, stubFree{b, last + 1, v})
			}
		}
	}

	// Insert from the back so positions stay valid.
	slices.SortStableFunc(frees, func(x, y stubFree) int {
		if x.b.ID != y.b.ID {
			return x.b.ID - y.b.ID
		}

		return y.pos - x.pos
	})

	for _, fr := range frees {
		fr.b.InsertValueAt(fr.pos, mir.OpFree, 0, fr.v)
	}
}
