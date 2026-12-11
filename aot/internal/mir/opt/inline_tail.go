package opt

import "github.com/ironpark/qngg/aot/internal/mir"

// Untail makes each tail call of f, as built, whose instruction index
// want accepts (all if want is nil) a call and a return (what the
// interpreter does for tail_call), recording the call's instruction in
// f.CallInst: an inlined body returns to its caller, and the call can be
// inlined or made intrinsic. It returns the count.
func Untail(f *mir.Func, want func(idx int) bool) int {
	n := 0

	for _, b := range f.Blocks {
		t := b.Term
		if t.Kind != mir.TermTailCall {
			continue
		}

		idx, ok := f.TailCallInst[b]
		if !ok || want != nil && !want(idx) {
			continue
		}

		op := mir.OpCall
		if t.Aux>>32 != 0 {
			op = mir.OpCallMethod
		}

		v := b.NewValue(op, int64(uint32(t.Aux)), t.Args...)
		v.PC, v.State, v.Site = t.PC, t.State, t.Site

		if f.CallInst == nil {
			f.CallInst = map[*mir.Value]int{}
		}

		f.CallInst[v] = idx
		b.SetTerm(mir.Term{Kind: mir.TermReturn, Args: []*mir.Value{v}, PC: t.PC, Site: -1})

		n++
	}

	f.TailCallInst = nil

	return n
}
