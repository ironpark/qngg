package mir

import (
	"strings"
	"testing"
)

// tf is a hand-built test function: entry block with parameters, then the
// caller's blocks.
type tf struct {
	f     *Func
	entry *Block
	undef *Value
}

func newTF(nargs, nvars, stack int, captured ...int) *tf {
	f := NewFunc("t")
	f.Frame = FrameLayout{NumArgs: nargs, NumVars: nvars, StackSize: stack, Captured: make([]bool, nargs+nvars)}

	for _, c := range captured {
		f.Frame.Captured[c] = true
	}

	f.PCDepth = map[int32]int32{}
	entry := f.NewBlock()

	for _, op := range []Op{OpThis, OpNewTarget, OpFuncObj, OpArgCount} {
		f.Params = append(f.Params, entry.NewValue(op, 0))
	}

	for i := range nargs {
		f.Params = append(f.Params, entry.NewValue(OpParam, int64(i)))
	}

	t := &tf{f: f, entry: entry}
	t.undef = entry.NewValue(OpConstUndef, 0)

	return t
}

// state builds a ResumeAt state at pc with the given stack slots; args
// hold the parameters (var_refs when captured), vars are dead.
func (t *tf) state(pc int32, stack ...Slot) *FrameState {
	f := t.f
	s := &FrameState{PC: pc, Mode: ResumeAt, Stack: stack,
		This: Slot{Kind: SlotValue, V: f.Params[ParamThis]}, NewTarget: Slot{Kind: SlotDead}}

	for i := range f.Frame.NumArgs {
		sl := Slot{Kind: SlotValue, V: f.Params[ParamArg0+i]}
		if f.Frame.Captured[i] {
			sl = Slot{Kind: SlotInVarRef}
		}

		s.Args = append(s.Args, sl)
	}

	for j := range f.Frame.NumVars {
		sl := Slot{Kind: SlotDead}
		if f.Frame.Captured[f.Frame.NumArgs+j] {
			sl = Slot{Kind: SlotInVarRef}
		}

		s.Vars = append(s.Vars, sl)
	}

	f.PCDepth[pc] = int32(len(stack))

	return f.NewState(s)
}

func val(v *Value) Slot { return Slot{Kind: SlotValue, V: v} }

// loopFunc builds: entry -> header(phi i) -> body(getfield, add) -> header;
// header -> exit(return).
func loopFunc() (*tf, map[string]*Value) {
	t := newTF(1, 1, 2)
	f := t.f
	header, body, exit := f.NewBlock(), f.NewBlock(), f.NewBlock()
	header.PC, body.PC, exit.PC = 2, 5, 20

	zero := t.entry.NewValue(OpConstInt32, 0)
	t.entry.SetTerm(Term{Kind: TermJump, PC: -1, Site: -1})
	AddEdge(t.entry, header)

	i := header.NewPhi(RepTagged, zero)
	poll := header.NewValue(OpInterruptPoll, 0)
	poll.PC, poll.State = 2, t.state(2)
	c := header.NewValue(OpToBool, 0, i)
	c.PC = 2
	header.SetTerm(Term{Kind: TermBranch, Args: []*Value{c}, PC: 3, Site: -1})
	AddEdge(header, body)
	AddEdge(header, exit)

	f.ICCount = 1
	f.Sites = []ICSite{{Index: 0, Kind: SiteGetField, PC: 5}}
	arg := f.Params[ParamArg0]
	g := body.NewValue(OpGetField, 7, arg)
	g.Site, g.PC, g.State = 0, 5, t.state(5, val(arg))
	add := body.NewValue(OpBinary, int64(BinAdd), i, g)
	add.PC, add.State = 9, t.state(9, val(i), val(g))
	body.SetTerm(Term{Kind: TermJump, PC: 10, Site: -1})
	AddEdge(body, header)
	i.AddArg(add)

	exit.SetTerm(Term{Kind: TermReturn, Args: []*Value{i}, PC: 20, Site: -1})

	return t, map[string]*Value{"i": i, "g": g, "add": add, "zero": zero, "c": c}
}

func mustVerify(t *testing.T, f *Func) {
	t.Helper()

	if err := Verify(f); err != nil {
		t.Fatalf("Verify: %v\n%s", err, Format(f))
	}
}

func TestLoopFuncVerifiesAndAnalyzes(t *testing.T) {
	t.Parallel()

	tt, vals := loopFunc()
	f := tt.f

	if err := Finalize(f); err != nil {
		t.Fatal(err)
	}

	mustVerify(t, f)

	dom := ComputeDominators(f)
	if dom.Idom[1] != 0 || !dom.Dominates(1, 3) {
		t.Fatalf("idom %v", dom.Idom)
	}

	loops, err := FindLoops(f, dom)
	if err != nil || len(loops.Loops) != 1 || loops.Loops[0].Header != 1 {
		t.Fatalf("loops %+v %v", loops, err)
	}

	live := ComputeLiveness(f)
	header := vals["i"].Block

	if !live.LiveIn(header, f.Params[ParamArg0]) {
		t.Errorf("arg not live into the header")
	}

	if live.LiveIn(header, vals["i"]) {
		t.Errorf("phi live into its own block")
	}

	body := vals["g"].Block
	if !live.LiveIn(body, vals["i"]) || !live.LiveOut(body, vals["add"]) {
		t.Errorf("liveness through the back edge is wrong")
	}

	out := Format(f)
	for _, want := range []string{
		"func t args=1 vars=1 stack=2",
		"v7 = phi v6 v11 : any tagged",
		"v10 = getfield[atom7] v4 ic0 @5 s1 : js tagged",
		"branch v9 -> b2 b3 @3",
		"s2 pc=9 at args=[v4] vars=[dead] stack=[v7 v10] this=v0 nt=dead",
		"site 0 getfield pc=5",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("Format lacks %q:\n%s", want, out)
		}
	}
}

func TestReplaceAllUsesWith(t *testing.T) {
	t.Parallel()

	tt, vals := loopFunc()
	f := tt.f
	i := vals["i"]
	repl := tt.entry.NewValue(OpConstInt32, 5)

	i.ReplaceAllUsesWith(repl)

	if i.NumUses() != 0 {
		t.Fatalf("%d uses left", i.NumUses())
	}

	if vals["add"].Args[0] != repl || vals["c"].Args[0] != repl {
		t.Errorf("operands not replaced")
	}

	exit := f.Blocks[3]
	if exit.Term.Args[0] != repl {
		t.Errorf("terminator operand not replaced")
	}

	if vals["add"].State.Stack[0].V != repl {
		t.Errorf("state slot not replaced")
	}

	// The phi now only feeds nothing: remove it.
	if err := f.RemoveValue(i); err != nil {
		t.Fatal(err)
	}

	if err := Finalize(f); err != nil {
		t.Fatal(err)
	}

	mustVerify(t, f)
}

func TestFinalizePrunes(t *testing.T) {
	t.Parallel()

	tt, _ := loopFunc()
	f := tt.f
	dead := f.NewBlock()
	dv := dead.NewValue(OpConstInt32, 1)
	dead.SetTerm(Term{Kind: TermJump, Site: -1})
	AddEdge(dead, f.Blocks[1])
	f.Blocks[1].Phis[0].AddArg(dv)

	orphan := tt.state(30)
	_ = orphan

	if err := Finalize(f); err != nil {
		t.Fatal(err)
	}

	if len(f.Blocks) != 4 || len(f.Blocks[1].Preds) != 2 || len(f.Blocks[1].Phis[0].Args) != 2 {
		t.Fatalf("unreachable block not pruned:\n%s", Format(f))
	}

	if len(f.States) != 3 {
		t.Errorf("%d states, want 3 (orphan dropped)", len(f.States))
	}

	if dv.NumUses() != 0 {
		t.Errorf("pruned phi operand still used")
	}

	mustVerify(t, f)
}

func TestVerifyRejects(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		mutate func(tt *tf, v map[string]*Value)
		want   string
	}{
		{"missing state", func(_ *tf, v map[string]*Value) { v["g"].State = nil }, "has no frame state"},
		{"extra state", func(_ *tf, v map[string]*Value) { v["c"].State = v["g"].State }, "can neither throw nor deopt"},
		{"operand rep", func(tt *tf, v map[string]*Value) {
			v["c"].SetArg(0, tt.f.Params[ParamArgCount])
		}, "is i32, want tagged"},
		{"missing site", func(_ *tf, v map[string]*Value) { v["g"].Site = -1 }, "without an IC site"},
		{"arity", func(_ *tf, v map[string]*Value) { v["add"].AddArg(v["g"]) }, "needs 2 operands"},
		{"dominance", func(_ *tf, v map[string]*Value) { v["c"].SetArg(0, v["g"]) }, "does not dominate"},
		{"state dominance", func(_ *tf, v map[string]*Value) {
			v["g"].State.Stack[0].V.removeUse(Use{State: v["g"].State, Index: 2})
			v["g"].State.Stack[0].V = v["add"]
			v["add"].addUse(Use{State: v["g"].State, Index: 2})
		}, "does not dominate it"},
		{"use list", func(_ *tf, v map[string]*Value) { v["g"].uses = nil }, "use list"},
		{"stack depth", func(tt *tf, v map[string]*Value) { tt.f.PCDepth[5] = 2 }, "static depth is 2"},
		{"captured slot", func(tt *tf, _ map[string]*Value) { tt.f.Frame.Captured[0] = true }, "captured true but kind value"},
		{"marker off stack", func(_ *tf, v map[string]*Value) { v["g"].State.Vars[0] = Slot{Kind: SlotCatchOffset} }, "off the stack"},
		{"bad aux", func(_ *tf, v map[string]*Value) { v["add"].Aux = 99 }, "aux 99 out of range"},
		{"try in region", func(tt *tf, v map[string]*Value) {
			v["g"].State.Stack[0].V.removeUse(Use{State: v["g"].State, Index: 2})
			v["g"].State.Stack[0] = Slot{Kind: SlotCatchOffset, Aux: 40}
		}, "inside a try region"},
		{"checkpoint", func(tt *tf, v map[string]*Value) {
			b := v["g"].Block
			st := b.InsertValueAt(0, OpStoreLocalRef, 1, tt.undef)
			st.PC = 5
			g := b.InsertValueAt(1, OpCheckTag, int64(TObject), tt.f.Params[ParamArg0])
			g.PC, g.State = 5, v["g"].State
			tt.f.Frame.Captured[1] = true
			for _, s := range tt.f.States {
				s.Vars[0] = Slot{Kind: SlotInVarRef}
			}
		}, "between the boundary of s1"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tt, vals := loopFunc()
			if err := Finalize(tt.f); err != nil {
				t.Fatal(err)
			}

			mustVerify(t, tt.f)
			tc.mutate(tt, vals)

			err := Verify(tt.f)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Verify = %v, want %q", err, tc.want)
			}
		})
	}
}

// tryFunc builds a try region: b1 calls (TermTry) -> b2 returns the result,
// pad b3 catches and jumps to handler b4, which returns the exception.
func tryFunc(iterClose bool) *tf {
	t := newTF(1, 0, 8)
	f := t.f
	tryB, normal, pad, handler := f.NewBlock(), f.NewBlock(), f.NewBlock(), f.NewBlock()

	t.entry.SetTerm(Term{Kind: TermJump, Site: -1})
	AddEdge(t.entry, tryB)

	arg := f.Params[ParamArg0]
	stack := []Slot{{Kind: SlotCatchOffset, Aux: 30}}

	if iterClose {
		stack = append(stack, val(arg), val(arg), Slot{Kind: SlotCatchOffset})
	}

	call := tryB.NewValue(OpCall, 0, arg)
	call.PC, call.State = 10, t.state(10, append(stack, val(arg))...)
	tryB.SetTerm(Term{Kind: TermTry, PC: 10, Site: -1})
	AddEdge(tryB, normal)
	AddEdge(tryB, pad)

	normal.SetTerm(Term{Kind: TermReturn, Args: []*Value{call}, Site: -1})

	exc := pad.NewValue(OpCatch, 0)
	if iterClose {
		pad.NewValue(OpIteratorCloseThrow, 0, arg)
	}

	pad.SetTerm(Term{Kind: TermJump, Site: -1})
	AddEdge(pad, handler)
	handler.SetTerm(Term{Kind: TermReturn, Args: []*Value{exc}, Site: -1})

	return t
}

func TestVerifyTry(t *testing.T) {
	t.Parallel()

	for _, iter := range []bool{false, true} {
		tt := tryFunc(iter)
		if err := Finalize(tt.f); err != nil {
			t.Fatal(err)
		}

		mustVerify(t, tt.f)
	}

	// The call's result used on the handler path.
	tt := tryFunc(false)
	if err := Finalize(tt.f); err != nil {
		t.Fatal(err)
	}

	call := tt.f.Blocks[1].Insts[0]
	handler := tt.f.Blocks[len(tt.f.Blocks)-1]
	handler.SetTerm(Term{Kind: TermReturn, Args: []*Value{call}, Site: -1})

	if err := Verify(tt.f); err == nil || !strings.Contains(err.Error(), "off the normal path") {
		t.Fatalf("Verify = %v", err)
	}

	// A pad that forgets the iterator.
	tt = tryFunc(true)
	if err := Finalize(tt.f); err != nil {
		t.Fatal(err)
	}

	for _, b := range tt.f.Blocks {
		if len(b.Insts) == 2 && b.Insts[1].Op == OpIteratorCloseThrow {
			if err := tt.f.RemoveValue(b.Insts[1]); err != nil {
				t.Fatal(err)
			}
		}
	}

	if err := Verify(tt.f); err == nil || !strings.Contains(err.Error(), "closes 0 iterators, 1 are open") {
		t.Fatalf("Verify = %v", err)
	}
}

func TestOpTableInvariants(t *testing.T) {
	t.Parallel()

	for op := Op(1); op < NumOps; op++ {
		in := op.Info()
		if in.Name == "" {
			t.Errorf("op %d has no name", op)

			continue
		}

		if in.Flags&FMayRunJS != 0 && (in.Reads != EAll || in.Writes != EAll || in.Flags&FMayRelease == 0) {
			t.Errorf("%v: runs JS without every category and release", op)
		}

		if in.Writes&EAlloc != 0 && in.Flags&FMayRelease == 0 {
			t.Errorf("%v: allocates without MayRelease", op)
		}

		if in.Flags&FMayRelease != 0 && in.Writes&EProtoEpoch == 0 {
			t.Errorf("%v: releases without writing proto_epoch", op)
		}

		// A release never changes a live object's layout: only ops that
		// run JavaScript or say so write shapes.
		if in.Flags&FMayRunJS == 0 && in.Writes&EShapesProto != 0 && in.observable&EShapesProto == 0 {
			t.Errorf("%v: writes shapes only by implication", op)
		}

		if in.Pure && (in.Flags != 0 || in.Writes != 0) {
			t.Errorf("%v: pure with effects", op)
		}

		if in.Result == RepNone && (len(in.Extra) > 0 || in.Type != TNone) {
			t.Errorf("%v: results without a representation", op)
		}

		if !in.Result.Admits(in.Type) {
			t.Errorf("%v: type %v does not fit %v", op, in.Type, in.Result)
		}
	}
}

func TestPipelineVerifiesEachPass(t *testing.T) {
	t.Parallel()

	tt, vals := loopFunc()
	p := &Pipeline{Passes: []Pass{FinalizePass, DCEPass, {Name: "break", Run: func(*Func) error {
		vals["g"].State = nil

		return nil
	}}}, Verify: false, Stats: []PassStat{}}

	if err := p.Run(tt.f); err != nil {
		t.Fatal(err)
	}

	if len(p.Stats) != 3 {
		t.Fatalf("%d stats", len(p.Stats))
	}

	tt, vals = loopFunc()

	if err := Finalize(tt.f); err != nil {
		t.Fatal(err)
	}

	p.Verify = true
	p.Passes[2].Run = func(*Func) error {
		vals["g"].State = nil

		return nil
	}

	if err := p.Run(tt.f); err == nil || !strings.Contains(err.Error(), "after pass break") {
		t.Fatalf("Run = %v", err)
	}
}
