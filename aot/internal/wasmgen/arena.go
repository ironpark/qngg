package wasmgen

import "github.com/ironpark/qngg/aot/internal/ir"

// Loop-scoped arena reclamation.
//
// Arrays live in a bump arena ($heap). A loop iteration may hand an array
// to the next iteration only through the header's phis, and to the code
// after the loop only through uses outside the loop; callees can neither
// return nor store arrays, so whatever they allocate is dead once they
// return. When no array allocated inside a loop escapes either way, the
// arena top saved on entry to the loop can be restored at the start of
// every iteration, keeping an allocating loop's footprint to one
// iteration's worth.
//
// Only the header phis can carry an array across a reset; a use outside
// the loop always sees an array of the final iteration, above the last
// reset. Rejecting those uses too follows the design (§3.3(3)) and is
// conservative.

// loopResets reports whether loop l may restore $heap at every iteration:
// it allocates (directly or through a call), and no array it allocates
// reaches its header phis or a use outside the loop.
func loopResets(m *moduleEmitter, f *ir.Func, l *ir.Loop) bool {
	in := make([]bool, len(f.Blocks))
	for _, b := range l.Blocks {
		in[b] = true
	}

	fresh := make([]bool, f.NumValues)
	allocates := false

	for _, id := range l.Blocks {
		for _, v := range f.Blocks[id].Insts {
			switch {
			case v.Op == ir.OpNewArray:
				fresh[v.ID] = true
				allocates = true
			case v.Op == ir.OpCall && m.allocs[v.Aux]:
				allocates = true
			}
		}
	}

	if !allocates {
		return false
	}

	propagateFresh(f, in, fresh)

	for _, b := range f.Blocks {
		for _, p := range b.Phis {
			if (b.ID == l.Header || !in[b.ID]) && anyFresh(fresh, p.Args) {
				return false
			}
		}

		if in[b.ID] {
			continue
		}

		for _, v := range b.Insts {
			if anyFresh(fresh, v.Args) {
				return false
			}
		}

		if anyFresh(fresh, b.Term.Args) {
			return false
		}
	}

	return true
}

// selfTailResets reports whether the self-tail-call loop around the body
// may restore $heap at each call: the function allocates (directly or
// through a call to another function), and no array it allocates is an
// argument of a self tail call (which would carry it into the next
// iteration as a parameter).
func selfTailResets(m *moduleEmitter, f *ir.Func) bool {
	in := make([]bool, len(f.Blocks))
	fresh := make([]bool, f.NumValues)
	allocates := false

	for _, b := range f.Blocks {
		in[b.ID] = true

		for _, v := range b.Insts {
			switch {
			case v.Op == ir.OpNewArray:
				fresh[v.ID] = true
				allocates = true
			case v.Op == ir.OpCall && m.allocs[v.Aux]:
				allocates = true
			}
		}
	}

	if !allocates {
		return false
	}

	propagateFresh(f, in, fresh)

	for _, b := range f.Blocks {
		if t := b.Term; t.Kind == ir.TermTailCall && t.Callee == f.Index && anyFresh(fresh, t.Args) {
			return false
		}
	}

	return true
}

// propagateFresh marks the array phis of blocks in `in` that may carry a
// fresh array, to a fixed point.
func propagateFresh(f *ir.Func, in, fresh []bool) {
	for changed := true; changed; {
		changed = false

		for _, b := range f.Blocks {
			if !in[b.ID] {
				continue
			}

			for _, p := range b.Phis {
				if p.Type.Kind == ir.KindArray && !fresh[p.ID] && anyFresh(fresh, p.Args) {
					fresh[p.ID] = true
					changed = true
				}
			}
		}
	}
}

func anyFresh(fresh []bool, args []*ir.Value) bool {
	for _, a := range args {
		if a != nil && fresh[a.ID] {
			return true
		}
	}

	return false
}
