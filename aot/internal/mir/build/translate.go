package build

import (
	"slices"

	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

// build translates the function.
func (b *builder) build() {
	b.buildEntry()

	if b.pending[0] == 0 {
		b.seal(b.headOf(b.c.blocks[0]))
	}

	for _, cb := range b.c.blocks {
		h := b.headOf(cb)

		for _, s := range cb.catchSuccs {
			if s.id <= cb.id {
				bailf(ReasonIrreducible, "backward catch edge")
			}
		}

		if len(h.Preds) == 0 {
			// Only exception edges could reach it and none of its try
			// block's instructions throws (or its sources are dead too).
			for _, s := range cb.allSuccs {
				b.sourceDone(s)
			}

			b.f.Blocks = slices.DeleteFunc(b.f.Blocks, func(x *mir.Block) bool { return x == h })
			b.dead = append(b.dead, cb)

			continue
		}

		b.fillBlock(cb, h)

		for _, s := range cb.allSuccs {
			b.sourceDone(s)
		}
	}
}

// buildEntry emits the entry block: parameters, the stack check and the
// var_refs of captured slots.
func (b *builder) buildEntry() {
	f := b.f
	b.entry = b.newBlock(-1)
	e := b.entry

	f.Params = []*mir.Value{
		e.NewValue(mir.OpThis, 0),
		e.NewValue(mir.OpNewTarget, 0),
		e.NewValue(mir.OpFuncObj, 0),
		e.NewValue(mir.OpArgCount, 0),
	}

	for a := range b.nargs {
		p := e.NewValue(mir.OpParam, int64(a))
		f.Params = append(f.Params, p)
		b.writeVar(a, e, p)
	}

	undef := b.constant(mir.OpConstUndef, 0)

	for k := b.nargs; k < b.nslots; k++ {
		b.writeVar(k, e, undef)
	}

	first := &b.c.insts[0]
	s := &mir.FrameState{PC: int32(first.inst.PC), Entry: true, CopyID: b.copyID(b.retsAt(0))}

	s.StackOnly = b.o0
	if !b.o0 {
		s.Args = make([]mir.Slot, b.nargs)
		s.Vars = make([]mir.Slot, b.nslots-b.nargs)

		for a := range b.nargs {
			s.Args[a] = mir.Slot{Kind: mir.SlotValue, V: f.Params[mir.ParamArg0+a]}
		}

		s.This = mir.Slot{Kind: mir.SlotValue, V: f.Params[mir.ParamThis]}
		s.NewTarget = mir.Slot{Kind: mir.SlotValue, V: f.Params[mir.ParamNewTarget]}
	}

	s = f.NewState(s)

	pc := int32(first.inst.PC)
	sc := e.NewValue(mir.OpStackCheck, 0)
	sc.PC, sc.State = pc, s

	for k, c := range b.captured {
		if !c {
			continue
		}

		init := undef
		if k < b.nargs {
			init = f.Params[mir.ParamArg0+k]
		}

		v := e.NewValue(mir.OpInitLocalRef, int64(k), init)
		v.PC, v.State = pc, s
	}

	b.jump(e, b.c.blocks[0])
}

// jump ends blk with a jump to cfg block t.
func (b *builder) jump(blk *mir.Block, t *cfgBlock) {
	blk.SetTerm(mir.Term{Kind: mir.TermJump, Site: -1, PC: -1})
	mir.AddEdge(blk, b.headOf(t))
}

// fillBlock translates the instructions of cfg block cb into its head h
// and the blocks it splits into.
func (b *builder) fillBlock(cb *cfgBlock, h *mir.Block) {
	b.cur, b.cb = h, cb
	b.state, b.stateIdx = nil, -1
	b.blockLive, b.liveStart = nil, cb.start

	if b.live != nil {
		b.blockLive = b.live.blockLive(cb)
	}

	if cb.header {
		st := b.stateAt(cb.start)
		v := b.cur.NewValue(mir.OpInterruptPoll, 0)
		v.PC, v.State = st.PC, st
	}

	for i := cb.start; i < cb.end; i++ {
		if b.cur == nil {
			bailf(ReasonBadBytecode, "instruction after a terminator at inst %d", i)
		}

		b.inst(i)
	}

	if b.cur == nil {
		return
	}

	if len(cb.succs) != 1 {
		bailf(ReasonBadBytecode, "block at inst %d falls through to %d successors", cb.start, len(cb.succs))
	}

	b.jump(b.cur, cb.succs[0])
	b.cur = nil
}

// pc returns the bytecode offset of the instruction being translated.
func (b *builder) pc() int32 { return int32(b.c.insts[b.idx].inst.PC) }

// The operand stack of the instruction being translated.

func (b *builder) pushAny(v *mir.Value) {
	if b.sp >= b.fn.StackSize {
		bailf(ReasonBadBytecode, "stack overflow at inst %d", b.idx)
	}

	b.writeVar(b.nslots+b.sp, b.cur, v)
	b.sp++
}

func (b *builder) push(v *mir.Value) { b.pushAny(v) }

func (b *builder) popAny() *mir.Value {
	if b.sp <= 0 {
		bailf(ReasonBadBytecode, "stack underflow at inst %d", b.idx)
	}

	b.sp--

	return b.readVar(b.nslots+b.sp, b.cur)
}

func (b *builder) pop() *mir.Value {
	v := b.popAny()
	if b.isSentinel(v) {
		bailf(ReasonMarkerAsValue, "catch offset or return address used as a value at inst %d", b.idx)
	}

	return v
}

// popN pops n values, returning them bottom first.
func (b *builder) popN(n int) []*mir.Value {
	vs := make([]*mir.Value, n)
	for k := n - 1; k >= 0; k-- {
		vs[k] = b.pop()
	}

	return vs
}

// shuffle pops n slots (bottom first) and pushes them in the order perm
// gives (indexes into the popped slots).
func (b *builder) shuffle(n int, perm ...int) {
	vs := make([]*mir.Value, n)
	for k := n - 1; k >= 0; k-- {
		vs[k] = b.popAny()
	}

	for _, k := range perm {
		b.pushAny(vs[k])
	}
}

// emit appends op to the current block, with the instruction's frame state
// if the op may throw or deopt and its IC site if it has one. An op that
// may throw inside a try block or for-of loop ends the block with a
// TermTry; the instruction continues in the normal successor.
func (b *builder) emit(op mir.Op, aux int64, args ...*mir.Value) *mir.Value {
	var st *mir.FrameState
	if op.Info().Flags&(mir.FMayThrow|mir.FMayDeopt) != 0 {
		st = b.stateAt(b.idx)
	}

	return b.emitState(st, -1, op, aux, args...)
}

// emitState is emit with an explicit state; skipIter is the stack slot of
// an iterator the op itself retires on an exception (for_of_next), -1 if
// none.
func (b *builder) emitState(st *mir.FrameState, skipIter int, op mir.Op, aux int64, args ...*mir.Value) *mir.Value {
	for k, a := range args {
		args[k] = b.resolve(a)
	}

	v := b.cur.NewValue(op, aux, args...)
	v.PC, v.State = b.pc(), st

	switch op {
	case mir.OpCall, mir.OpCallMethod, mir.OpConstruct:
		if b.f.CallInst == nil {
			b.f.CallInst = map[*mir.Value]int{}
		}

		b.f.CallInst[v] = b.idx
	default:
	}

	in := op.Info()
	if ci := &b.c.insts[b.idx]; ci.icIndex >= 0 && in.Site != mir.SiteNone {
		v.Site = int32(ci.icIndex)
		b.f.Sites = append(b.f.Sites, mir.ICSite{
			Index: ci.icIndex, Kind: ci.icKind, PC: b.pc(), CopyID: b.copyID(b.retsAt(b.idx)), InstIdx: b.idx,
		})
	} else if in.Site == mir.SiteRequired {
		bailf(ReasonInternal, "%v without an IC site at inst %d", op, b.idx)
	}

	if in.Flags&mir.FMayThrow != 0 && in.Flags&mir.FUncatchable == 0 {
		b.splitTry(v, skipIter)
	}

	return v
}

// excFrames returns the catch frames an exception raised by the current
// instruction unwinds through, innermost last.
func (b *builder) excFrames() []catchFrame {
	ci := &b.c.insts[b.idx]
	if ci.inst.Op == qjsbc.OpIteratorClose && !ci.dummyClose && len(ci.catches) > 0 {
		return ci.catches[:len(ci.catches)-1] // it pops its own frame first
	}

	return ci.catches
}

// splitTry ends the current block after v with a TermTry when an
// exception of v would be caught (or would close an iterator).
func (b *builder) splitTry(v *mir.Value, skipIter int) {
	frames := b.excFrames()
	if len(frames) == 0 {
		return
	}

	x := b.cur
	pad := b.landingPad(x, frames, skipIter)
	cont := b.newBlock(-1)

	x.SetTerm(mir.Term{Kind: mir.TermTry, Site: -1, PC: v.PC})
	mir.AddEdge(x, cont)
	mir.AddEdge(x, pad)

	b.cur = cont
}

// landingPad builds the landing pad of an exception raised at the end of
// block x: it closes the iterators of the for-of frames above the
// innermost try block, innermost first, then enters the try block's
// handler with the exception in the catch offset's slot, or rethrows if
// there is none.
func (b *builder) landingPad(x *mir.Block, frames []catchFrame, skipIter int) *mir.Block {
	pad := b.newBlock(-1)
	e := pad.NewValue(mir.OpCatch, 0)
	e.PC = b.pc()

	for _, fr := range slices.Backward(frames) {
		if fr.isIter {
			it := b.constant(mir.OpConstUndef, 0)

			if fr.slot-2 != skipIter {
				if fr.slot < 2 {
					bailf(ReasonBadBytecode, "iterator frame at slot %d", fr.slot)
				}

				it = b.readVar(b.nslots+fr.slot-2, x)
				if b.isSentinel(it) {
					bailf(ReasonMarkerAsValue, "iterator slot holds a marker at inst %d", b.idx)
				}
			}

			c := pad.NewValue(mir.OpIteratorCloseThrow, 0, it)
			c.PC = b.pc()

			continue
		}

		b.writeVar(b.nslots+fr.slot, pad, e)
		pad.SetTerm(mir.Term{Kind: mir.TermJump, Site: -1, PC: -1})
		mir.AddEdge(pad, b.headOf(b.blockAtInst(fr.targetInst)))

		return pad
	}

	pad.SetTerm(mir.Term{Kind: mir.TermThrow, Args: []*mir.Value{e}, Site: -1, PC: b.pc()})

	return pad
}

// throwTerm ends the current block with a throw of args (one value, or
// none with aux for throw_error).
func (b *builder) throwTerm(aux int64, args ...*mir.Value) {
	st := b.stateAt(b.idx)
	x := b.cur
	x.SetTerm(mir.Term{Kind: mir.TermThrow, Args: args, Aux: aux, Site: -1, PC: b.pc(), State: st})

	if frames := b.excFrames(); len(frames) > 0 {
		mir.AddEdge(x, b.landingPad(x, frames, -1))
	}

	b.cur = nil
}

// slotOf checks a frame slot operand.
func (b *builder) slotOf(k int) int {
	if k < 0 || k >= b.nslots {
		bailf(ReasonBadBytecode, "frame slot %d out of range at inst %d", k, b.idx)
	}

	return k
}

func (b *builder) load(k int) *mir.Value {
	if b.captured[b.slotOf(k)] {
		return b.emit(mir.OpLoadLocalRef, int64(k))
	}

	return b.readVar(k, b.cur)
}

func (b *builder) store(k int, v *mir.Value) {
	if b.captured[b.slotOf(k)] {
		b.emit(mir.OpStoreLocalRef, int64(k), v)

		return
	}

	b.writeVar(k, b.cur, b.resolve(v))
}

func (b *builder) closure(k int32) int64 {
	if k < 0 || int(k) >= len(b.fn.ClosureVars) {
		bailf(ReasonBadBytecode, "closure variable %d out of range at inst %d", k, b.idx)
	}

	return int64(k)
}

// atomFlags packs an atom and the u8 operand of an atom_u8 instruction.
func atomFlags(in qjsbc.Inst) int64 { return int64(in.Atom) | int64(in.B)<<32 }

func (b *builder) binary(op mir.BinaryOp) {
	y := b.pop()
	x := b.pop()
	b.push(b.emit(mir.OpBinary, int64(op), x, y))
}

func (b *builder) compare(op mir.CompareOp) {
	y := b.pop()
	x := b.pop()
	b.push(b.emit(mir.OpCompare, int64(op), x, y))
}

func (b *builder) unary(op mir.Op, aux int64) {
	b.push(b.emit(op, aux, b.pop()))
}

func (b *builder) proj(v *mir.Value, k int64) *mir.Value {
	p := b.cur.NewValue(mir.OpProj, k, v)
	p.PC = b.pc()

	if extra := v.Info().Extra; k >= 1 && int(k) <= len(extra) {
		p.Type = extra[k-1]
	}

	return p
}

// branch ends the current block on the truth of v: if_true goes to the
// target when v is true, if_false when it is false.
func (b *builder) branch(cb *cfgBlock, v *mir.Value, ifTrue bool) {
	target, next := cb.succs[0], cb.succs[1]
	if target == next {
		b.jump(b.cur, target)
		b.cur = nil

		return
	}

	t, f := target, next
	if !ifTrue {
		t, f = next, target
	}

	cond := b.cur.NewValue(mir.OpToBool, 0, b.resolve(v))
	cond.PC = b.pc()
	b.cur.SetTerm(mir.Term{Kind: mir.TermBranch, Args: []*mir.Value{cond}, Site: -1, PC: b.pc()})
	mir.AddEdge(b.cur, b.headOf(t))
	mir.AddEdge(b.cur, b.headOf(f))
	b.cur = nil
}

// pruneSites drops the sites whose ops Finalize removed with their
// unreachable blocks and sorts the rest by index.
func (b *builder) pruneSites() {
	kept := map[int]bool{}

	for _, blk := range b.f.Blocks {
		for _, v := range blk.Insts {
			if v.Site >= 0 {
				kept[int(v.Site)] = true
			}
		}

		if blk.Term.Site >= 0 {
			kept[int(blk.Term.Site)] = true
		}
	}

	sites := b.f.Sites[:0]

	for _, s := range b.f.Sites {
		if kept[s.Index] {
			sites = append(sites, s)
		}
	}

	slices.SortFunc(sites, func(x, y mir.ICSite) int { return x.Index - y.Index })
	b.f.Sites = sites
}
