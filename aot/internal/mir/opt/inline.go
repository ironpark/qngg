package opt

import (
	"fmt"
	"slices"

	"github.com/ironpark/qngg/aot/internal/mir"
)

// Inlining (M4b, docs/mir-plan.md §10 M4b).
//
// Inline replaces a monomorphic call (OpCall, OpCallMethod) by the body
// of its callee, built from the callee's bytecode and speculated on the
// callee's own feedback (the caller's pipeline does that, InlineCallee),
// behind a guard that the called function is the expected one: its bits,
// then its identity epoch cell (the function object may have been freed
// and its address reused; the cell's assumption is broken by the free of
// a pinned callee, rt->proto_epoch, and revalidated by
// qjs_rt_spec_revalidate). The guards deopt at the call (ResumeAt), so
// the interpreter makes the call.
//
// The bodies are deopt-only: an inlined body never throws, runs
// JavaScript or observes the frame chain (no Error.stack can miss the
// callee's frame), and has no IC site, closure variable, constant pool or
// file-local atom of the callee (its code has the caller's frame, IC data
// and bytecode). Its numeric operators get guards that their operands are
// numbers (InlineNumericGuards), which makes them effect-free. Whatever it
// cannot do generically, it deopts for: the deopt resumes the callee's
// frame in the interpreter at its state, whose Outer is the caller's state
// at the call (ResumeAfter: the caller resumes after the call with the
// callee's result; mir/codegen spec_call.go, aot_rt_deopt.c
// qjs_deopt_resume_inlined). A deopt anywhere in an inlined body is
// counted at the outermost call (the frames resumed are the interpreter's),
// so a recompile marks that call slow and does not inline it again
// (mir-m0 E6: a body that always aborts is not inlined twice).

// InlineCallee is a callee to inline at one call site.
type InlineCallee struct {
	// F is the callee's MIR: built, speculated on its own feedback with
	// deopting guards, its own calls inlined, prepared by
	// InlineNumericGuards and accepted by Inlinable. Inline consumes it.
	F *mir.Func
	// Expected is the bits of the function object the call must call;
	// Cell the address of its identity epoch cell and CalleeBC its
	// bytecode (mir.EpochGuard).
	Expected uint64
	Cell     uint32
	CalleeBC uint32
	// Poly, if set, are the arms of a polymorphic call (2 to 4 callees,
	// each with its F, Expected, Cell and CalleeBC): the call dispatches
	// on the function's bits, and calls none of them deopt. F and the
	// rest of ic are then unused.
	Poly []*InlineCallee

	values int // the values of the copy of F
}

// InlineOptions configures Inline.
type InlineOptions struct {
	// Callee returns the callee to inline at call v, or nil.
	Callee func(v *mir.Value) *InlineCallee
	// DeoptLimit and Rearm count the deopts of the guards (as
	// SpecOptions').
	DeoptLimit, Rearm uint32
	// Stats, if set, receives what was inlined.
	Stats *InlineStats
	// MissCalls makes a polymorphic call of none of its callees a call
	// (f may call: it is not a body to inline) rather than a deopt, as
	// Tier 1.5's do: a deopt would mark the call slow, and the recompile
	// not inline it. (A monomorphic call deopts: a call there would let
	// the receiver and arguments escape.)
	MissCalls bool
	// PolyMissLastArm is a mutation for tests: a polymorphic call of none
	// of its arms runs the last arm's body instead of deopting.
	PolyMissLastArm bool
}

// InlineStats counts what Inline did.
type InlineStats struct {
	// Sites counts the calls inlined, Values the values of their bodies.
	Sites, Values int
}

// MaxInlineValues bounds the size of an inlined body (its values).
const MaxInlineValues = 120

// Inline inlines the calls of a Finalize'd f that o.Callee gives a callee
// for, then Finalizes f.
func Inline(f *mir.Func, o InlineOptions) error {
	if o.Stats == nil {
		o.Stats = &InlineStats{}
	}

	var calls []*mir.Value

	for _, b := range f.Blocks {
		for _, v := range b.Insts {
			if (v.Op == mir.OpCall || v.Op == mir.OpCallMethod) && v.State != nil {
				calls = append(calls, v)
			}
		}
	}

	for _, v := range calls {
		if v.Block == nil {
			continue
		}

		ic := o.Callee(v)
		if ic == nil || !ic.usable() {
			continue
		}

		if err := inlineAt(f, v, ic, &o); err != nil {
			return err
		}
	}

	if o.Stats.Sites == 0 {
		return nil
	}

	return mir.Finalize(f) //nolint:wrapcheck // the pipeline names the pass
}

// usable reports whether ic has what Inline needs.
func (ic *InlineCallee) usable() bool {
	if len(ic.Poly) > 0 {
		return !slices.ContainsFunc(ic.Poly, func(a *InlineCallee) bool { return len(a.Poly) > 0 || !a.usable() })
	}

	return ic.F != nil && ic.Expected != 0 && ic.Cell != 0
}

// inlineAt splices ic's body (or with ic.Poly, each arm's, behind a
// dispatch on the function's bits) in place of call v.
func inlineAt(f *mir.Func, v *mir.Value, ic *InlineCallee, o *InlineOptions) error {
	arms := ic.Poly
	if len(arms) == 0 {
		arms = []*InlineCallee{ic}
	}

	b := v.Block
	call := v.State

	fn := v.Args[0]
	this, args := (*mir.Value)(nil), v.Args[1:]

	if v.Op == mir.OpCallMethod {
		this, args = v.Args[1], v.Args[2:]
	}

	// A call ending a try block: the body does not throw (and a call of
	// none of the callees deopts).
	missCall := o.MissCalls && len(ic.Poly) > 0 && !isTryOp(v) && !o.PolyMissLastArm
	if isTryOp(v) {
		removeSucc(b, 1)
		b.SetTerm(mir.Term{Kind: mir.TermJump, PC: -1, Site: -1})
	}

	post := splitAfter(f, b, v)
	clearTerm(b)

	// A sloppy callee's this (OpToThis of its this): the call's, which
	// must be an object (then it is itself).
	if this != nil && slices.ContainsFunc(arms, func(a *InlineCallee) bool { return sloppyThis(a.F) }) &&
		this.Type&^mir.TObject != 0 {
		g := b.NewValue(mir.OpCheckTag, int64(mir.TObject), this)
		g.Type, g.PC, g.State = this.Type&mir.TObject, v.PC, f.CopyState(call)
		this = g
	}

	deopt := func() *mir.Block {
		d := f.NewBlock()
		d.PC = v.PC

		if o.DeoptLimit != 0 {
			c := d.NewValue(mir.OpDeoptCount, int64(o.Rearm)|int64(o.DeoptLimit)<<32)
			c.PC = v.PC
		}

		d.SetTerm(mir.Term{Kind: mir.TermDeopt, State: f.CopyState(call), PC: v.PC, Site: -1})

		return d
	}

	var (
		rets []inlineReturn
		miss *mir.Block // the call, when it calls none of the callees
	)

	if missCall {
		miss = f.NewBlock()
		miss.PC = v.PC
	}

	// The guards, from b: each arm's function bits, then its identity
	// cell; a call of none of them deopts, or calls (miss).
	cur := b

	for k, arm := range arms {
		ne := cur.NewValue(mir.OpBitsNe, int64(arm.Expected), fn)
		ne.PC = v.PC

		var next *mir.Block

		switch {
		case k < len(arms)-1:
			next = f.NewBlock()
			next.PC = v.PC
		case miss != nil:
			next = miss
		default:
			next = deopt()
		}

		cellBlk := f.NewBlock()
		cellBlk.PC = v.PC

		if k == len(arms)-1 && k > 0 && o.PolyMissLastArm {
			setJump(cur, cellBlk)

			_ = f.RemoveValue(ne)
		} else {
			setBranch(cur, ne, next, cellBlk, v.PC)
		}

		f.EpochGuards = append(f.EpochGuards, mir.EpochGuard{Cell: arm.Cell, Expected: arm.Expected, CalleeBC: arm.CalleeBC})

		ok := cellBlk.NewValue(mir.OpEpochOK, int64(len(f.EpochGuards)-1), fn)
		ok.PC = v.PC

		entry, armRets, err := spliceArm(f, cellBlk, v, arm, fn, this, args)
		if err != nil {
			return err
		}

		setBranch(cellBlk, ok, entry, deopt(), v.PC)

		rets = append(rets, armRets...)
		o.Stats.Values += arm.values
		cur = next
	}

	if miss != nil {
		// v moves to miss, which joins the returns.
		b.Insts = slices.DeleteFunc(b.Insts, func(x *mir.Value) bool { return x == v })
		miss.Insts = append(miss.Insts, v)
		v.Block = miss
		rets = append(rets, inlineReturn{b: miss, val: v})
	}

	// The returns join in post.
	var result *mir.Value

	switch len(rets) {
	case 0:
		// Every path deopts: post is unreachable.
		result = b.NewValue(mir.OpConstUndef, 0)
	case 1:
		result = rets[0].val
		setJump(rets[0].b, post)
	default:
		vals := make([]*mir.Value, len(rets))
		for i, r := range rets {
			vals[i] = r.val
			setJump(r.b, post)
		}

		if miss != nil {
			// v is the phi's last operand, set once v's uses are
			// the phi's.
			vals[len(vals)-1] = vals[0]
		}

		result = post.NewPhi(mir.RepTagged, vals...)
		result.Type = mir.TAny
	}

	if result != v {
		v.ReplaceAllUsesWith(result)
	}

	switch {
	case miss == nil:
		if err := f.RemoveValue(v); err != nil {
			return fmt.Errorf("inline: %w", err)
		}
	case result != v:
		result.SetArg(len(result.Args)-1, v)
	}

	o.Stats.Sites++

	return nil
}

// spliceArm copies the body of arm into f for call v and returns its
// entry and returns; its undefined (for missing arguments and the
// new.target) is made in blk, the arm's guard block.
func spliceArm(
	f *mir.Func, blk *mir.Block, v *mir.Value, arm *InlineCallee, fn, this *mir.Value, args []*mir.Value,
) (*mir.Block, []inlineReturn, error) {
	cf := arm.F
	undef := blk.NewValue(mir.OpConstUndef, 0)

	// The caller's state at the call, resumed after it.
	outer := f.NewState(cloneOuter(v.State))

	sp := &splicer{f: f, cf: cf, outer: outer, fn: fn, vm: map[*mir.Value]*mir.Value{}, bm: map[*mir.Block]*mir.Block{}}

	// The parameters.
	sp.vm[cf.Params[mir.ParamThis]] = undef
	if this != nil {
		sp.vm[cf.Params[mir.ParamThis]] = this
	}

	sp.vm[cf.Params[mir.ParamNewTarget]] = undef
	sp.vm[cf.Params[mir.ParamFuncObj]] = fn
	// The argument count is a constant at the call. inlinableValue only
	// admits an unused one; mapping it keeps a parameter op out of the
	// caller's non-entry blocks, which the verifier rejects.
	sp.vm[cf.Params[mir.ParamArgCount]] = blk.NewValue(mir.OpConstInt32, int64(len(args)))

	for i, p := range cf.Params[mir.ParamArg0:] {
		sp.vm[p] = undef
		if i < len(args) {
			sp.vm[p] = args[i]
		}
	}

	if this != nil {
		for _, x := range sloppyThisOps(cf) {
			sp.vm[x] = this
		}
	}

	entry, rets, err := sp.clone()
	if err != nil {
		return nil, nil, err
	}

	arm.values = sp.values

	return entry, rets, nil
}

// cloneOuter returns a copy of the call's state, resumed after the call.
func cloneOuter(s *mir.FrameState) *mir.FrameState {
	c := *s
	c.ID = 0
	c.Mode = mir.ResumeAfter
	c.Args = slices.Clone(s.Args)
	c.Vars = slices.Clone(s.Vars)
	c.Stack = slices.Clone(s.Stack)

	return &c
}

// splicer copies a callee's blocks into the caller.
type splicer struct {
	f, cf  *mir.Func
	outer  *mir.FrameState // the caller's state at the call
	fn     *mir.Value      // the callee's function object
	vm     map[*mir.Value]*mir.Value
	bm     map[*mir.Block]*mir.Block
	sm     map[*mir.FrameState]*mir.FrameState
	values int
}

type inlineReturn struct {
	b   *mir.Block
	val *mir.Value
}

// tableBases are where the callee's tables start in the caller's.
type tableBases struct{ guard, layout, ctor int64 }

// appendTables appends the callee's epoch guards, layouts and constructor
// guards (M4d) to the caller's.
func (sp *splicer) appendTables() tableBases {
	f, cf := sp.f, sp.cf
	tb := tableBases{int64(len(f.EpochGuards)), int64(len(f.Layouts)), int64(len(f.Ctors))}

	f.EpochGuards = append(f.EpochGuards, cf.EpochGuards...)
	f.Layouts = append(f.Layouts, cf.Layouts...)

	for _, c := range cf.Ctors {
		c.Layout += int(tb.layout)
		f.Ctors = append(f.Ctors, c)
	}

	return tb
}

// rebase makes the table index of a cloned op the caller's.
func (tb tableBases) rebase(x *mir.Value) {
	switch x.Op {
	case mir.OpEpochOK:
		x.Aux += tb.guard
	case mir.OpAllocObj:
		x.Aux += tb.layout
	case mir.OpCtorOK:
		x.Aux += tb.ctor
	default:
	}
}

// clone copies the callee's blocks, values and states and returns the
// copy of its entry block and its returns (each block ends without a
// terminator, for the caller to jump to the join).
//
//nolint:gocognit,gocyclo // one pass over the callee's blocks
func (sp *splicer) clone() (*mir.Block, []inlineReturn, error) {
	f, cf := sp.f, sp.cf
	sp.sm = map[*mir.FrameState]*mir.FrameState{}

	tb := sp.appendTables()

	for _, cb := range cf.Blocks {
		nb := f.NewBlock()
		nb.PC = cb.PC
		sp.bm[cb] = nb
	}

	// Values first (operands may be defined later in block order: phis).
	for _, cb := range cf.Blocks {
		nb := sp.bm[cb]

		for _, phi := range cb.Phis {
			np := nb.NewPhi(phi.Rep)
			np.Type, np.PC = phi.Type, phi.PC
			sp.vm[phi] = np
		}

		for _, x := range cb.Insts {
			if x.Op == mir.OpStackCheck {
				continue
			}

			if _, ok := sp.vm[x]; ok { // a parameter
				continue
			}

			nx := nb.NewValue(x.Op, x.Aux)
			nx.Type, nx.Rep, nx.PC, nx.Site = x.Type, x.Rep, x.PC, x.Site

			tb.rebase(nx)

			sp.vm[x] = nx
			sp.values++
		}
	}

	mapv := func(x *mir.Value) (*mir.Value, error) {
		if y, ok := sp.vm[x]; ok {
			return y, nil
		}

		return nil, fmt.Errorf("inline: %v of the callee has no copy", x)
	}

	for _, cb := range cf.Blocks {
		for _, phi := range cb.Phis {
			for _, a := range phi.Args {
				y, err := mapv(a)
				if err != nil {
					return nil, nil, err
				}

				sp.vm[phi].AddArg(y)
			}
		}

		for _, x := range cb.Insts {
			nx := sp.vm[x]
			if nx == nil || nx.Block != sp.bm[cb] || x.Op == mir.OpParam || x.Op == mir.OpThis {
				continue
			}

			for _, a := range x.Args {
				y, err := mapv(a)
				if err != nil {
					return nil, nil, err
				}

				nx.AddArg(y)
			}

			if x.State != nil {
				ns, err := sp.state(x.State)
				if err != nil {
					return nil, nil, err
				}

				nx.State = ns
			}
		}
	}

	var rets []inlineReturn

	for _, cb := range cf.Blocks {
		nb := sp.bm[cb]
		t := cb.Term

		switch t.Kind {
		case mir.TermReturn:
			y, err := mapv(t.Args[0])
			if err != nil {
				return nil, nil, err
			}

			rets = append(rets, inlineReturn{nb, y})

			continue
		case mir.TermJump, mir.TermBranch, mir.TermDeopt:
		default:
			return nil, nil, fmt.Errorf("inline: callee terminator %v", t.Kind)
		}

		nt := mir.Term{Kind: t.Kind, Aux: t.Aux, Site: t.Site, PC: t.PC}

		for _, a := range t.Args {
			y, err := mapv(a)
			if err != nil {
				return nil, nil, err
			}

			nt.Args = append(nt.Args, y)
		}

		if t.State != nil {
			ns, err := sp.state(t.State)
			if err != nil {
				return nil, nil, err
			}

			nt.State = ns
		}

		nb.SetTerm(nt)
	}

	// The edges, in the callee's order (phi operands are positional).
	for _, cb := range cf.Blocks {
		nb := sp.bm[cb]

		for _, s := range cb.Succs {
			nb.Succs = append(nb.Succs, sp.bm[s])
		}

		for _, p := range cb.Preds {
			nb.Preds = append(nb.Preds, sp.bm[p])
		}
	}

	return sp.bm[cf.Blocks[0]], rets, nil
}

// state returns the copy of callee state s: its values mapped, its Outer
// the caller's state at the call (or the copy of its own Outer, a state
// of a call the callee inlined), its Callee the function object.
func (sp *splicer) state(s *mir.FrameState) (*mir.FrameState, error) {
	if ns, ok := sp.sm[s]; ok {
		return ns, nil
	}

	c := cloneOuter(s)
	c.Mode = s.Mode

	for i := range c.NumSlots() {
		sl := s.Slot(i)
		if sl.V == nil {
			continue
		}

		y, ok := sp.vm[sl.V]
		if !ok {
			return nil, fmt.Errorf("inline: state s%d slot %d: %v has no copy", s.ID, i, sl.V)
		}

		setSlotValue(c, i, y)
	}

	if s.Outer == nil {
		c.Outer, c.Callee = sp.outer, sp.fn
	} else {
		o, err := sp.state(s.Outer)
		if err != nil {
			return nil, err
		}

		c.Outer = o

		if s.Callee != nil {
			y, ok := sp.vm[s.Callee]
			if !ok {
				return nil, fmt.Errorf("inline: state s%d: callee %v has no copy", s.ID, s.Callee)
			}

			c.Callee = y
		}
	}

	ns := sp.f.NewState(c)
	sp.sm[s] = ns

	return ns, nil
}

// setSlotValue sets the value of slot i of an unregistered state.
func setSlotValue(s *mir.FrameState, i int, v *mir.Value) {
	switch {
	case i < len(s.Args):
		s.Args[i].V = v
	case i < len(s.Args)+len(s.Vars):
		s.Vars[i-len(s.Args)].V = v
	case i < len(s.Args)+len(s.Vars)+len(s.Stack):
		s.Stack[i-len(s.Args)-len(s.Vars)].V = v
	case i == s.NumSlots()-2:
		s.This.V = v
	default:
		s.NewTarget.V = v
	}
}

// sloppyThisOps returns the OpToThis values of cf's own this.
func sloppyThisOps(cf *mir.Func) []*mir.Value {
	var out []*mir.Value

	for _, b := range cf.Blocks {
		for _, v := range b.Insts {
			if v.Op == mir.OpToThis && v.Args[0].Op == mir.OpThis {
				out = append(out, v)
			}
		}
	}

	return out
}

func sloppyThis(cf *mir.Func) bool { return len(sloppyThisOps(cf)) > 0 }
