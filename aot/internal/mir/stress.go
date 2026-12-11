package mir

import "slices"

// Deopt stress mode (docs/mir-plan.md M3): DeoptStressPass puts a guard
// that deopts when the stress PRNG fires (an OpStressCheck feeding an
// OpDeoptIf) at every frame state the interpreter can resume at, so that
// every deopt exit the code generator can produce is taken somewhere in the
// test corpus. It runs before the RC pass, which then gives each guard its
// exit (rc.Result.DeoptExitAt).

// DeoptStressOptions configures DeoptStressPass.
type DeoptStressOptions struct {
	// Filter, if set, keeps only the guard positions it accepts: before op
	// v of b, or before b's terminator when v is nil (measurements).
	Filter func(b *Block, v *Value) bool
	// CheckTag, if not 0, makes the guards real type guards instead:
	// a CheckTag with these types of the op's first tagged operand,
	// placed only before ops with one (tests of CheckTag, and
	// measurements of the exits at a realistic guard).
	CheckTag TypeSet
	// Stats, if set, accumulates what the pass did.
	Stats *DeoptStressStats
}

// DeoptStressStats counts the frame states DeoptStressPass saw, by
// outcome. A state is counted once, at its first op or terminator.
type DeoptStressStats struct {
	States int // states carried by an op or terminator
	Guards int // states that got a guard
	// States without a guard: not ResumeAt, inlined or with virtual
	// objects (NotResumable); only in landing pads (Pad); the entry state
	// after the first InitLocalRef only (EntryAfterInit); after an
	// observable write of their instruction only (Checkpoint); rejected
	// by Filter (Filtered).
	NotResumable, Pad, EntryAfterInit, Checkpoint, Filtered int
}

// Add adds o to s.
func (s *DeoptStressStats) Add(o DeoptStressStats) {
	s.States += o.States
	s.Guards += o.Guards
	s.NotResumable += o.NotResumable
	s.Pad += o.Pad
	s.EntryAfterInit += o.EntryAfterInit
	s.Checkpoint += o.Checkpoint
	s.Filtered += o.Filtered
}

// DeoptStressPass inserts a stress guard before the first op (or
// terminator) of each frame state that a guard may use: a ResumeAt state
// of a non-inlined frame without virtual objects, at a position the
// checkpoint invariant allows (CheckpointClear), outside landing pads (the
// exception is pending there and the trying op has run), and, for the
// function's entry state, before the first InitLocalRef (the state's
// captured slots hold the initial values, not var_refs).
func DeoptStressPass(opt DeoptStressOptions) Pass {
	return Pass{Name: "deopt-stress", Run: func(f *Func) error {
		guarded := make([]bool, len(f.States))
		// why[s] is the first reason state s got no guard (0: none yet).
		why := make([]*int, len(f.States))

		var st DeoptStressStats

		miss := func(s *FrameState, n *int) {
			if why[s.ID] == nil {
				why[s.ID] = n
			}
		}

		for _, b := range f.Blocks {
			if len(b.Insts) > 0 && b.Insts[0].Op == OpCatch {
				for _, v := range b.Insts {
					if v.State != nil {
						miss(v.State, &st.Pad)
					}
				}

				if b.Term.State != nil {
					miss(b.Term.State, &st.Pad)
				}

				continue
			}

			type pos struct {
				i int
				s *FrameState
				x *Value // CheckTag's operand
			}

			var at []pos

			initRef := false

			try := func(i int, v *Value, s *FrameState) {
				switch {
				case s == nil || guarded[s.ID]:
					return
				case !guardable(s):
					miss(s, &st.NotResumable)

					return
				case s.Entry && initRef:
					miss(s, &st.EntryAfterInit)

					return
				case opt.Filter != nil && !opt.Filter(b, v),
					opt.CheckTag != 0 && tagged(v) == nil:
					miss(s, &st.Filtered)

					return
				case !CheckpointClear(f, b, i, s):
					miss(s, &st.Checkpoint)

					return
				}

				guarded[s.ID] = true

				var x *Value
				if opt.CheckTag != 0 {
					x = tagged(v)
				}

				at = append(at, pos{i, s, x})
			}

			for i, v := range b.Insts {
				try(i, v, v.State)

				if v.Op == OpInitLocalRef {
					initRef = true
				}
			}

			if b.Term.Kind == TermThrow || b.Term.Kind == TermTailCall {
				try(len(b.Insts), nil, b.Term.State)
			}

			for _, p := range slices.Backward(at) {
				if p.x != nil {
					c := b.InsertValueAt(p.i, OpCheckTag, int64(opt.CheckTag), p.x)
					c.PC = p.s.PC
					c.State = p.s

					continue
				}

				c := b.InsertValueAt(p.i, OpStressCheck, 0)
				c.PC = p.s.PC
				d := b.InsertValueAt(p.i+1, OpDeoptIf, 0, c)
				d.PC = p.s.PC
				d.State = p.s
			}
		}

		if opt.Stats != nil {
			for id, n := range why {
				switch {
				case guarded[id]:
					st.Guards++
					st.States++
				case n != nil:
					*n++
					st.States++
				}
			}

			opt.Stats.Add(st)
		}

		return nil
	}}
}

// tagged returns the first tagged operand of v, or nil.
func tagged(v *Value) *Value {
	if v == nil {
		return nil
	}

	for _, a := range v.Args {
		if a.Rep == RepTagged {
			return a
		}
	}

	return nil
}

// guardable reports whether a guard can resume at s.
func guardable(s *FrameState) bool {
	if s.Mode != ResumeAt || s.Outer != nil || s.Callee != nil {
		return false
	}

	for i := range s.NumSlots() {
		if s.Slot(i).Kind == SlotVirtual {
			return false
		}
	}

	return true
}

// CheckpointClear reports whether a guard with state s may be placed at
// position i of b (before b.Insts[i], or before the terminator if i is
// len(b.Insts)): no op with observable writes runs between the boundary of
// s and that position (the checkpoint invariant, plan §4.3; Verify checks
// it for every guard).
func CheckpointClear(f *Func, b *Block, i int, s *FrameState) bool {
	vf := &verifier{f: f}

	return vf.writeBefore(b, i, s.PC) == nil
}
