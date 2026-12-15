package codegen

import (
	"fmt"
	"sync/atomic"

	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/mir/rc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmenc"
)

// Deopt exits (docs/mir-plan.md §6.1, M3).
//
// A guard (an op that may deopt: CheckTag, DeoptIf, or a TermDeopt
// terminator) leaves compiled code when it fails and resumes the call in
// the interpreter at its frame state. Its exit, inline at the guard, is
// straight-line code:
//
//  1. reserves a spill buffer on the C stack (__stack_pointer), fills its
//     slots with 0xff bytes if some slot has no value (memory.fill), and
//     writes the slots of the state that have one, in the interpreter's
//     representation: the arguments, variables and operand stack of the
//     frame, boxed (Int32, Bool and Float64 values), the handler pc of a
//     catch offset, the return pc of a finally block. Dead slots and slots
//     whose value is in a var_ref (the helper takes those from the frame's
//     var_refs) are left all-ones, which the helper reads as undefined;
//  2. writes after the slots a header and two lists: the slots the buffer
//     only borrows (the RC pass's exit moves the others,
//     rc.DeoptExit.Move), which the helper dups, and the references the
//     frame holds that no slot takes (rc.DeoptExit.Free, and this or
//     new_target if moved: the call's own are passed), which it frees
//     after the dups (QJS_DEOPT_F_PACKED, qjs_deopt_unpack in
//     internal/qjswasm/aot_rt_deopt.c);
//  3. sets the resume pc, the operand stack depth and the site flags, and
//     branches to the function's shared deopt exit.
//
// The shared exit calls qjs_rt_deopt_resume with the call's this,
// new_target (rt->aot_cur_new_target, which qjs_aot_dispatch and the
// direct call helpers keep for the duration of the call), argc and argv,
// the buffer and the function's frame (rt->current_stack_frame), releases
// the C stack it reserved and returns the helper's result: the call's
// result, JS_EXCEPTION, or the sentinel by which the JS_CallInternal that
// called the function resumes it in its own frame (aot_rt_deopt.c).
//
// Per-site spill code plus one shared exit is M0 E7's cheaper encoding:
// a br_table dispatch over spill sequences in a shared block cost Web
// Tooling +215% Cranelift time against +69% for this form, at a guard per
// instruction boundary. For MIR (aot TestMIRDeoptExitCost: a CheckTag
// before every op with an IC site and a tagged operand, Octane and eight
// Web Tooling bundles), packing the spill (no undefined stores, no inline
// dups and frees with their branches) took the cost from +142% module
// bytes and +166% Cranelift time to +35% and +22% (Web Tooling bundles
// alone about +30..42% and +35..55%, about 150 B and 8 us a guard),
// measured before M2c's fast paths grew the modules; on those, +20% and
// +8% (Web Tooling +17..22% and +24% summed). On a
// subset where packing measured +33% and +41%, leaving out the spill
// altogether, a lower bound for a cold stub per state called with
// return_call (the guard would still pass the live values to the stub),
// measured +16% and +19%; stubs were not built (docs/research/mir-milestones.md
// E7).

// MeasureStripDeoptExits, when set, makes every deopt exit (and its
// deopt count) a trap: what the exits cost is the difference
// (measurements only; the code is not runnable).
var MeasureStripDeoptExits atomic.Bool

// DeoptExits gives the exits of a function's guards: the RC pass's result
// (*rc.Result) implements it. Compile needs it when the function has
// guards.
type DeoptExits interface {
	DeoptExitAt(v *mir.Value) (rc.DeoptExit, bool)
	TermDeoptExit(b *mir.Block) (rc.DeoptExit, bool)
}

// Site flags of qjs_rt_deopt_resume (QJS_DEOPT_F_* in
// internal/qjswasm/aot_rt_deopt.c).
const (
	deoptFlagGosub        = 1 << 1
	deoptFlagCatchHandler = 1 << 2
	deoptFlagMIR          = 1 << 6
	deoptFlagCaptured     = 1 << 7
	deoptFlagPacked       = 1 << 8
)

// deoptGen is the deopt state of one function's code generation.
type deoptGen struct {
	exits DeoptExits
	// guards counts the guards; the function has a shared exit if any.
	guards int
	// inHandler[b] reports whether a catch handler's entry dominates
	// block b (QJS_DEOPT_F_CATCH_HANDLER, for the stress counters).
	inHandler []bool
	// Locals of the shared exit.
	pc, nstack, flags uint32
	// redundant are the guards that cannot fail (no exit).
	redundant map[*mir.Value]bool
	// The deopt count the shared exit takes over (deopt_stub.go): its
	// aux, the counts it replaces, and the local they set.
	countAux int64
	counted  map[*mir.Value]bool
	count    uint32
	// stubs are the shared stubs (an exit each), stubOf the stub of each
	// exit that branches to one.
	stubs  []exitRef
	stubOf map[exitRef]int
	// inStub: the spill being emitted is a shared stub's.
	inStub bool
}

// scanDeopts finds the guards and checks they can be lowered.
func (g *gen) scanDeopts(dom *mir.DomTree) error {
	d := &g.dx

	for _, b := range g.f.Blocks {
		for _, v := range b.Insts {
			if v.Info().Flags&mir.FMayDeopt == 0 {
				continue
			}

			switch v.Op {
			case mir.OpCheckTag, mir.OpDeoptIf, mir.OpAllocObj:
			default:
				return fmt.Errorf("%w: guard %v", ErrUnsupported, v.Op)
			}

			if redundantGuard(v) {
				if d.redundant == nil {
					d.redundant = map[*mir.Value]bool{}
				}

				d.redundant[v] = true

				MeasureDeoptExits.Redundant.Add(1)

				continue
			}

			if err := checkDeoptState(v.State, v.String()); err != nil {
				return err
			}

			d.guards++
		}

		if b.Term.Kind == mir.TermDeopt {
			if err := checkDeoptState(b.Term.State, b.String()+" deopt"); err != nil {
				return err
			}

			d.guards++
		}
	}

	if d.guards == 0 {
		return nil
	}

	if g.abi.OffRTAOTNewTarget == 0 || g.abi.OffRTCurStackFrame == 0 {
		return fmt.Errorf("%w: deopt exits need rt->aot_cur_new_target and rt->current_stack_frame", ErrUnsupported)
	}

	ex, ok := g.unwind.(DeoptExits)
	if !ok {
		return fmt.Errorf("codegen: %d guards but no deopt exits (run the RC pass)", d.guards)
	}

	d.exits = ex
	d.inHandler = handlerBlocks(g.f, dom)

	return nil
}

// checkDeoptState checks a guard can resume at s.
func checkDeoptState(s *mir.FrameState, what string) error {
	if s == nil {
		return fmt.Errorf("codegen: %s without a frame state", what)
	}

	if s.Mode != mir.ResumeAt {
		return fmt.Errorf("%w: %s resuming %v", ErrUnsupported, what, s.Mode)
	}

	if s.Outer != nil {
		return checkInlinedDeoptState(s, what)
	}

	return nil
}

// handlerBlocks reports, per block ID, whether the entry of a catch
// handler (a block a landing pad jumps to) dominates it.
func handlerBlocks(f *mir.Func, dom *mir.DomTree) []bool {
	var entries []int

	for _, b := range f.Blocks {
		if isPad(b) && b.Term.Kind == mir.TermJump {
			entries = append(entries, b.Succs[0].ID)
		}
	}

	in := make([]bool, len(f.Blocks))

	for _, b := range f.Blocks {
		for _, e := range entries {
			if dom.Dominates(e, b.ID) {
				in[b.ID] = true

				break
			}
		}
	}

	return in
}

// deoptExit returns the exit of the guard v (or of b's TermDeopt when v
// is nil).
func (g *gen) deoptExit(b *mir.Block, v *mir.Value) rc.DeoptExit {
	var (
		d  rc.DeoptExit
		ok bool
	)

	if v != nil {
		d, ok = g.dx.exits.DeoptExitAt(v)
	} else {
		d, ok = g.dx.exits.TermDeoptExit(b)
	}

	if !ok {
		panic(fmt.Sprintf("mir/codegen: no deopt exit for %v %v", b, v))
	}

	return d
}

// deoptUses adds the values each guard's exit reads: its state's
// slots and the references it frees.
func (g *gen) deoptUses(record func(*mir.Block, int, []*mir.Value)) {
	if g.dx.guards == 0 {
		return
	}

	add := func(b *mir.Block, i int, d rc.DeoptExit) {
		var vals []*mir.Value

		for st := d.State; st != nil; st = st.Outer {
			for i := range st.NumSlots() {
				if x := st.Slot(i).V; x != nil {
					vals = append(vals, x)
				}
			}
		}

		vals = objectValues(d.State, vals)
		record(b, i, append(vals, d.Free...))
	}

	for _, b := range g.f.Blocks {
		for i, v := range b.Insts {
			if v.Info().Flags&mir.FMayDeopt != 0 && !g.dx.redundant[v] {
				add(b, i, g.deoptExit(b, v))
			}
		}

		if b.Term.Kind == mir.TermDeopt {
			add(b, len(b.Insts), g.deoptExit(b, nil))
		}
	}
}

// layoutDeopt allocates the shared exit's locals.
func (g *gen) layoutDeopt() {
	if g.dx.guards == 0 {
		return
	}

	i32 := wasmenc.TypeI32
	g.dx.pc, g.dx.nstack, g.dx.flags = g.allocLocal(i32), g.allocLocal(i32), g.allocLocal(i32)
	g.needs.rt = true

	g.planDeoptExits()
}

// deoptInst lowers a guard op or a stress check.
func (g *gen) deoptInst(b *mir.Block, v *mir.Value) {
	c := g.c

	switch v.Op {
	case mir.OpStressCheck:
		c.LocalGet(paramCtx)
		c.I32Const(v.PC)
		g.call(rtabi.DeoptStressCheck)
		g.set(v)
	case mir.OpDeoptIf:
		g.get(v.Args[0])
		g.guardExit(b, v)
	case mir.OpCheckTag:
		x := v.Args[0]
		if l := g.loc[v.ID]; l != noLocal {
			g.get(x)
			c.LocalSet(l)
		}

		if g.dx.redundant[v] {
			return
		}

		g.tagIn(x, mir.TypeSet(v.Aux))
		g.op(wasmenc.OpI32Eqz)
		g.guardExit(b, v)
	}
}

// guardExit emits guard v's exit, taken when the i32 on the stack is not
// 0: a branch to its shared stub, or its spill in an if.
func (g *gen) guardExit(b *mir.Block, v *mir.Value) {
	if d, ok := g.stubDepth(exitRef{b, v}); ok {
		g.c.BrIf(d)

		return
	}

	g.ifVoid()
	g.deoptSpillCode(b, v)
	g.end()
}

// termDeopt lowers TermDeopt.
func (g *gen) termDeopt(b *mir.Block) {
	g.deoptSpill(b, nil)
}

// tagIn pushes whether x's tag is one of the types in ts (i32 0 or 1).
func (g *gen) tagIn(x *mir.Value, ts mir.TypeSet) {
	c := g.c

	// The tag's index from JS_TAG_FIRST, every float64 (NaN-boxed: a tag
	// past JS_TAG_FLOAT64) clamped to that of JS_TAG_FLOAT64.
	last := rtabi.TagFloat64 - rtabi.TagFirst
	tagType := map[int32]mir.TypeSet{
		rtabi.TagBigInt: mir.TBigInt, rtabi.TagShortBigInt: mir.TBigInt, rtabi.TagSymbol: mir.TSymbol,
		rtabi.TagString: mir.TString, rtabi.TagStringRope: mir.TString, rtabi.TagObject: mir.TObject,
		rtabi.TagInt: mir.TInt32, rtabi.TagBool: mir.TBool, rtabi.TagNull: mir.TNull,
		rtabi.TagUndefined: mir.TUndefined, rtabi.TagUninitialized: mir.TUninit, rtabi.TagFloat64: mir.TDouble,
	}

	var mask uint32

	for tag, t := range tagType {
		if ts&t != 0 {
			mask |= 1 << uint32(tag-rtabi.TagFirst)
		}
	}

	c.I32Const(int32(mask))
	g.get(x)
	c.I64Const(32)
	g.op(wasmenc.OpI64ShrU, wasmenc.OpI32WrapI64)
	c.I32Const(rtabi.TagFirst)
	g.op(wasmenc.OpI32Sub)
	c.LocalTee(g.tmpI0)
	c.I32Const(last)
	c.LocalGet(g.tmpI0)
	c.I32Const(last)
	g.op(wasmenc.OpI32LtU, wasmenc.OpSelect)
	g.op(wasmenc.OpI32ShrU)
	c.I32Const(1)
	g.op(wasmenc.OpI32And)
}

// deoptSpill emits the exit of the guard v (or of b's TermDeopt): a
// branch to its shared stub, or its spill.
func (g *gen) deoptSpill(b *mir.Block, v *mir.Value) {
	if d, ok := g.stubDepth(exitRef{b, v}); ok {
		g.c.Br(d)

		return
	}

	g.deoptSpillCode(b, v)
}

// deoptSpillCode emits the spill of the guard v (or of b's TermDeopt):
// the packed spill into a new buffer and the branch to the shared exit.
func (g *gen) deoptSpillCode(b *mir.Block, v *mir.Value) {
	c := g.c

	if MeasureStripDeoptExits.Load() {
		g.op(wasmenc.OpUnreachable)

		return
	}

	d := g.deoptExit(b, v)

	if d.State.Outer != nil {
		g.deoptSpillInlined(b, d)

		return
	}

	s := d.State
	n := len(s.Args) + len(s.Vars) + len(s.Stack)
	dupSlots, frees, unwritten := g.packDeopt(d, n)
	vs := g.newVirtualSpill(s, []*mir.FrameState{s})

	g.tempSP(n + 1 + len(dupSlots) + len(frees) + vs.size())

	if unwritten {
		c.LocalGet(g.tmpPtr)
		c.I32Const(0xff)
		c.I32Const(int32(n * 8))
		c.FC(wasmenc.FCMemoryFill)
		c.U32(0)
	}

	at := g.mutatedSlots(d, n)

	for k := range n {
		if sl := s.Slot(k); spilled(sl) {
			c.LocalGet(g.tmpPtr)
			g.slotValue(sl)
			g.mem(wasmenc.OpI64Store, 3, uint32(at(k))*8)
		}
	}

	word := func(i int) uint32 { return uint32(n+i) * 8 }

	c.LocalGet(g.tmpPtr)
	c.U64Const(uint64(len(dupSlots)) | uint64(len(frees))<<32)
	g.mem(wasmenc.OpI64Store, 3, word(0))

	for i, k := range dupSlots {
		c.LocalGet(g.tmpPtr)
		c.U64Const(uint64(k))
		g.mem(wasmenc.OpI64Store, 3, word(1+i))
	}

	for i, h := range frees {
		c.LocalGet(g.tmpPtr)
		g.get(h)
		g.mem(wasmenc.OpI64Store, 3, word(1+len(dupSlots)+i))
	}

	g.emitVirtualSpill(vs, word(1+len(dupSlots)+len(frees)))

	flags := int32(deoptFlagMIR|deoptFlagCaptured|deoptFlagPacked) | vs.flag()
	if s.CopyID != 0 {
		flags |= deoptFlagGosub
	}

	if g.dx.inHandler[b.ID] {
		flags |= deoptFlagCatchHandler
	}

	c.I32Const(s.PC)
	c.LocalSet(g.dx.pc)
	c.I32Const(int32(len(s.Stack)))
	c.LocalSet(g.dx.nstack)
	c.I32Const(flags)
	c.LocalSet(g.dx.flags)
	c.Br(g.mustDepth(frameDeopt, 0))
}

// spilled reports whether the exit writes slot sl: a value, a constant,
// a catch offset or a return pc (the others are dead or in a var_ref).
func spilled(sl mir.Slot) bool {
	switch sl.Kind {
	case mir.SlotCatchOffset, mir.SlotRetPC:
		return true
	case mir.SlotValue, mir.SlotConst:
		return sl.V != nil
	default:
		return false
	}
}

// packDeopt returns the lists of the packed spill of exit d with n frame
// slots: the slots the buffer borrows (to dup), the references to free,
// and whether some slot is not written.
func (g *gen) packDeopt(d rc.DeoptExit, n int) (dupSlots []int, frees []*mir.Value, unwritten bool) {
	s := d.State

	for k := range n {
		sl := s.Slot(k)

		switch {
		case !spilled(sl):
			unwritten = true
		case sl.V != nil && !d.Move[k] && g.mayRC(sl.V):
			dupSlots = append(dupSlots, k)
		}
	}

	// This and new_target: the call's own are passed.
	for k := n; k < n+2; k++ {
		if d.Move[k] && g.mayRC(s.Slot(k).V) {
			frees = append(frees, s.Slot(k).V)
		}
	}

	for _, h := range d.Free {
		if g.mayRC(h) {
			frees = append(frees, h)
		}
	}

	return dupSlots, frees, unwritten
}

// slotValue pushes the interpreter's value of a frame slot.
func (g *gen) slotValue(sl mir.Slot) {
	c := g.c

	switch sl.Kind {
	case mir.SlotValue, mir.SlotConst:
		g.boxed(sl.V)
	case mir.SlotCatchOffset:
		c.U64Const(uint64(uint32(rtabi.TagCatchOffset))<<32 | uint64(uint32(sl.Aux)))
	case mir.SlotRetPC:
		c.U64Const(rtabi.BoxInt32(int32(sl.Aux)))
	default:
		panic(fmt.Sprintf("mir/codegen: spill of a %v slot", sl.Kind))
	}
}

// boxed pushes v as a JSValue.
func (g *gen) boxed(v *mir.Value) {
	c := g.c

	switch v.Rep {
	case mir.RepInt32:
		g.get(v)
		g.op(wasmenc.OpI64ExtendI32U)
	case mir.RepBool:
		g.get(v)
		g.boolToJS()
	case mir.RepFloat64:
		c.U64Const(rtabi.JSNaN)
		g.get(v)
		g.op(wasmenc.OpI64ReinterpretF64)
		c.U64Const(rtabi.Float64TagAddend << 32)
		g.op(wasmenc.OpI64Sub)
		g.get(v)
		g.get(v)
		g.op(wasmenc.OpF64Ne)
		g.op(wasmenc.OpSelect)
	default:
		g.get(v)
	}
}

// deoptSharedExit emits the code after the shared exit's block: resume
// the call in the interpreter and return the result.
func (g *gen) deoptSharedExit() {
	c := g.c

	g.sharedDeoptCount()

	if g.entry != nil {
		g.entryDeoptExit()

		return
	}

	c.LocalGet(paramCtx)
	c.LocalGet(paramFuncObj)
	c.LocalGet(paramThisVal)
	c.LocalGet(g.fnRT)
	g.mem(wasmenc.OpI64Load, 3, g.abi.OffRTAOTNewTarget)
	c.LocalGet(g.pArgc)
	c.LocalGet(g.pArgv)
	c.LocalGet(g.tmpPtr)
	c.LocalGet(g.dx.pc)
	c.LocalGet(g.dx.nstack)
	c.LocalGet(g.fnRT)
	g.mem(wasmenc.OpI32Load, 2, g.abi.OffRTCurStackFrame)
	c.LocalGet(g.dx.flags)
	g.call(rtabi.DeoptResume)
	c.LocalSet(g.tmpL0)
	g.restoreSP()
	g.releaseVarRefSpill()
	c.LocalGet(g.tmpL0)
	g.op(wasmenc.OpReturn)
}
