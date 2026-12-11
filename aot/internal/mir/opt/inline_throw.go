package opt

import (
	"slices"

	"github.com/ironpark/qngg/aot/internal/mir"
)

// ThrowOptions configures DeoptThrows.
type ThrowOptions struct {
	// DeoptLimit and Rearm configure the deopts' OpDeoptCount (see
	// SpecOptions).
	DeoptLimit, Rearm uint32
}

// DeoptThrows makes the paths of a function to be inlined that end in a
// throw (TermThrow, with no landing pad: none in an inlinable body)
// deopts instead, from the earliest state of the throw's block where a
// guard may resume (no observable write since its boundary): the
// interpreter then runs them, from the inlined frames, and the exception
// gets its backtrace (an Error made there) and leaves through the callers
// as from a call. Such paths are cold (Tier 1.5 inlines callees with
// them: `if (!v) throw ...`); a deopt there counts, and the recompile
// does not inline the call (the call's pc is slow). It returns the number
// of throws made deopts; f is Finalized when there are any.
func DeoptThrows(f *mir.Func, o ThrowOptions) (int, error) {
	n := 0

	for _, b := range slices.Clone(f.Blocks) {
		if b.Term.Kind != mir.TermThrow || len(b.Succs) != 0 {
			continue
		}

		i, s := throwResume(f, b)
		if s == nil {
			continue
		}

		pc := b.Term.PC
		if i < len(b.Insts) {
			pc = b.Insts[i].PC
			splitBefore(f, b, i)
		}

		clearTerm(b)

		if o.DeoptLimit != 0 {
			c := b.NewValue(mir.OpDeoptCount, int64(max(o.Rearm, 1))|int64(o.DeoptLimit)<<32)
			c.PC = pc
		}

		b.SetTerm(mir.Term{Kind: mir.TermDeopt, State: f.CopyState(s), PC: pc, Site: -1})

		n++
	}

	if n == 0 {
		return 0, nil
	}

	return n, mir.Finalize(f) //nolint:wrapcheck // the pipeline names the pass
}

// throwResume returns the earliest position of b (an instruction's index,
// or len(b.Insts) for the terminator) whose state a deopt may resume at,
// and that state, or nil.
func throwResume(f *mir.Func, b *mir.Block) (int, *mir.FrameState) {
	for i, v := range b.Insts {
		if s := v.State; s != nil && mir.Guardable(s) && mir.CheckpointClear(f, b, i, s) {
			return i, s
		}
	}

	if s := b.Term.State; s != nil && mir.Guardable(s) && mir.CheckpointClear(f, b, len(b.Insts), s) {
		return len(b.Insts), s
	}

	return 0, nil
}
