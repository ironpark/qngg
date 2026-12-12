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
	// Terminators makes each stress guard a branch on the stress check to
	// a new block ending in TermDeopt (splitting the guard's block)
	// instead of a DeoptIf (tests of TermDeopt's exits).
	Terminators bool
	// Stats, if set, accumulates what the pass did.
	Stats *DeoptStressStats
	// Inlined also guards the states of inlined bodies (whose exits
	// rebuild the inlined frames).
	Inlined bool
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
		p := &stressPlacer{
			opt: opt, f: f,
			guarded: make([]bool, len(f.States)),
			why:     make([]*int, len(f.States)),
		}

		for _, b := range f.Blocks {
			p.block(b)
		}

		if opt.Stats != nil {
			p.count()
			opt.Stats.Add(p.st)
		}

		if p.split {
			return Finalize(f)
		}

		return nil
	}}
}

// stressPlacer is DeoptStressPass's state for one function.
type stressPlacer struct {
	opt     DeoptStressOptions
	f       *Func
	st      DeoptStressStats
	guarded []bool // by state ID
	why     []*int // by state ID: the counter of the first reason it got no guard
	split   bool   // a block was split (Terminators)
}

// stressPos is a guard to insert before b.Insts[i] (or the terminator).
type stressPos struct {
	i int
	s *FrameState
	x *Value // CheckTag's operand, nil for a stress check
}

func (p *stressPlacer) miss(s *FrameState, n *int) {
	if p.why[s.ID] == nil {
		p.why[s.ID] = n
	}
}

// block places b's guards.
func (p *stressPlacer) block(b *Block) {
	if len(b.Insts) > 0 && b.Insts[0].Op == OpCatch {
		for _, v := range b.Insts {
			if v.State != nil {
				p.miss(v.State, &p.st.Pad)
			}
		}

		if b.Term.State != nil {
			p.miss(b.Term.State, &p.st.Pad)
		}

		return
	}

	var at []stressPos

	initRef := false

	for i, v := range b.Insts {
		if pos, ok := p.try(b, i, v, v.State, initRef); ok {
			at = append(at, pos)
		}

		if v.Op == OpInitLocalRef {
			initRef = true
		}
	}

	if b.Term.Kind == TermThrow || b.Term.Kind == TermTailCall {
		if pos, ok := p.try(b, len(b.Insts), nil, b.Term.State, initRef); ok {
			at = append(at, pos)
		}
	}

	for _, pos := range slices.Backward(at) {
		p.insert(b, pos)
	}
}

// try decides whether state s gets a guard before position i of b (op v,
// or the terminator if v is nil).
func (p *stressPlacer) try(b *Block, i int, v *Value, s *FrameState, initRef bool) (stressPos, bool) {
	switch {
	case s == nil || p.guarded[s.ID]:
		return stressPos{}, false
	case !guardable(s) && (!p.opt.Inlined || !guardableInlined(s)):
		p.miss(s, &p.st.NotResumable)
	case s.Entry && initRef:
		p.miss(s, &p.st.EntryAfterInit)
	case p.opt.Filter != nil && !p.opt.Filter(b, v), p.opt.CheckTag != 0 && tagged(v) == nil:
		p.miss(s, &p.st.Filtered)
	case !CheckpointClear(p.f, b, i, s):
		p.miss(s, &p.st.Checkpoint)
	default:
		p.guarded[s.ID] = true

		pos := stressPos{i: i, s: s}
		if p.opt.CheckTag != 0 {
			pos.x = tagged(v)
		}

		return pos, true
	}

	return stressPos{}, false
}

// insert inserts a guard. The guard gets its own copy of the state: the
// RC pass requires the users of a state to be on the same side of every
// heap borrow window, and an op that ends a window (a PutField clobbering
// a closure variable it borrowed, say) uses the state past the window
// while its guard, before it, is inside.
func (p *stressPlacer) insert(b *Block, pos stressPos) {
	s := p.f.NewState(cloneState(pos.s))

	if pos.x != nil {
		c := b.InsertValueAt(pos.i, OpCheckTag, int64(p.opt.CheckTag), pos.x)
		c.PC = s.PC
		c.State = s

		return
	}

	c := b.InsertValueAt(pos.i, OpStressCheck, 0)
	c.PC = s.PC

	if p.opt.Terminators {
		p.splitDeopt(b, pos.i+1, c, s)

		return
	}

	d := b.InsertValueAt(pos.i+1, OpDeoptIf, 0, c)
	d.PC = s.PC
	d.State = s
}

// splitDeopt moves b's instructions from i on, its terminator and its
// successors to a new block r, and ends b with a branch on c to a new
// block ending in TermDeopt at s (true) or to r.
func (p *stressPlacer) splitDeopt(b *Block, i int, c *Value, s *FrameState) {
	f := p.f
	p.split = true

	r := f.NewBlock()
	r.PC = s.PC
	r.Insts = slices.Clone(b.Insts[i:])
	b.Insts = b.Insts[:i]

	for _, v := range r.Insts {
		v.Block = r
	}

	t := b.Term
	t.Args = slices.Clone(t.Args)
	b.SetTerm(Term{Kind: TermBranch, Args: []*Value{c}, PC: s.PC, Site: -1})
	r.SetTerm(t)

	r.Succs, b.Succs = b.Succs, nil
	for _, succ := range r.Succs {
		for k, pred := range succ.Preds {
			if pred == b {
				succ.Preds[k] = r
			}
		}
	}

	d := f.NewBlock()
	d.SetTerm(Term{Kind: TermDeopt, PC: s.PC, State: s, Site: -1})
	AddEdge(b, d)
	AddEdge(b, r)
}

// cloneState returns an unregistered copy of s (for Func.NewState).
func cloneState(s *FrameState) *FrameState {
	c := *s
	c.ID = 0
	c.Args = slices.Clone(s.Args)
	c.Vars = slices.Clone(s.Vars)
	c.Stack = slices.Clone(s.Stack)
	c.Objects = cloneObjects(s.Objects)

	return &c
}

// cloneObjects returns a deep copy of objs.
func cloneObjects(objs []VirtualObject) []VirtualObject {
	if objs == nil {
		return nil
	}

	c := slices.Clone(objs)
	for i := range c {
		c[i].Fields = slices.Clone(c[i].Fields)
	}

	return c
}

// count totals the states by outcome.
func (p *stressPlacer) count() {
	for id, n := range p.why {
		switch {
		case p.guarded[id]:
			p.st.Guards++
			p.st.States++
		case n != nil:
			*n++
			p.st.States++
		}
	}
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

// Guardable reports whether a guard can resume at s.
func Guardable(s *FrameState) bool { return guardable(s) }

// CopyState registers and returns a copy of s, for a guard of its own (see
// stressPlacer.insert).
func (f *Func) CopyState(s *FrameState) *FrameState { return f.NewState(cloneState(s)) }

// guardable reports whether a guard can resume at s.
func guardable(s *FrameState) bool {
	return !s.StackOnly && s.CanRestart()
}

// CanRestart reports whether the state is at a top-level instruction
// boundary. O0 guards can restart the generic loop even with no slots
// to resume the interpreter.
func (s *FrameState) CanRestart() bool {
	return s.Mode == ResumeAt && s.Outer == nil && s.Callee == nil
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

// guardableInlined reports whether a guard can resume at s, the state of
// an inlined body: s resumes at its pc and each caller after its call,
// none with virtual slots.
func guardableInlined(s *FrameState) bool {
	if s.Mode != ResumeAt || s.Outer == nil {
		return false
	}

	for o := s.Outer; o != nil; o = o.Outer {
		if o.Mode != ResumeAfter {
			return false
		}
	}

	return true
}
