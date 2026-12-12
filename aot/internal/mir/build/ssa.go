package build

import (
	"encoding/binary"
	"slices"

	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

// builder translates one function. Its SSA variables are the frame slots:
// argument a is variable a, local v is NumArgs+v and operand stack slot k
// is NumArgs+NumVars+k. Captured arguments and locals are not variables:
// they are read and written through their var_refs.
type builder struct {
	o0       bool
	fn       *qjsbc.Func
	c        *funcCFG
	f        *mir.Func
	nargs    int
	nslots   int // arguments and locals
	captured []bool
	live     *liveVars // nil: every slot live

	blocks  []*binfo     // by mir block ID
	head    []*mir.Block // by cfg block ID
	pending []int        // unfilled sources of each cfg block
	dead    []*cfgBlock  // cfg blocks no edge reaches (handlers of try blocks that cannot throw)
	entry   *mir.Block

	consts  map[constKey]*mir.Value
	forward map[*mir.Value]*mir.Value

	// marker and retAddr stand for a catch offset and a finally return
	// address on the operand stack. They are not in any block and never
	// become operands: frame states describe those slots statically.
	marker, retAddr *mir.Value

	// The instruction being translated.
	cur       *mir.Block
	cb        *cfgBlock
	idx       int
	sp        int
	blockLive [][]bool
	liveStart int

	state     *mir.FrameState // memoized state at the boundary of stateIdx
	stateIdx  int
	slotCount int
	copyIDs   map[string]int32
}

// binfo is the SSA construction state of a mir block.
type binfo struct {
	defs       map[int]*mir.Value
	sealed     bool
	incomplete []incompletePhi
	// entryInst is the cfg instruction a cfg block's head starts at, -1
	// for blocks with a single predecessor (continuations and pads).
	entryInst int
}

type incompletePhi struct {
	slot int
	phi  *mir.Value
}

type constKey struct {
	op  mir.Op
	aux int64
}

func newBuilder(fn *qjsbc.Func, c *funcCFG, opts Options) *builder {
	name := opts.Name
	if name == "" {
		name = "anonymous"

		if opts.File != nil && fn.Name != qjsbc.AtomNull {
			name = opts.File.AtomString(fn.Name)
		}
	}

	f := mir.NewFunc(name)
	f.Frame = mir.FrameLayout{NumArgs: fn.ArgCount, NumVars: fn.VarCount, StackSize: fn.StackSize}
	f.ICCount = c.icCount

	if file := opts.File; file != nil {
		f.AtomName = func(a uint32) string { return file.AtomString(qjsbc.AtomID(a)) }
	}

	b := &builder{
		fn:       fn,
		c:        c,
		f:        f,
		nargs:    fn.ArgCount,
		nslots:   fn.ArgCount + fn.VarCount,
		captured: make([]bool, fn.ArgCount+fn.VarCount),
		o0:       opts.O0,
		head:     make([]*mir.Block, len(c.blocks)),
		pending:  make([]int, len(c.blocks)),
		consts:   map[constKey]*mir.Value{},
		forward:  map[*mir.Value]*mir.Value{},
		marker:   &mir.Value{ID: -1},
		retAddr:  &mir.Value{ID: -2},
		stateIdx: -1,
		copyIDs:  map[string]int32{},
	}

	if !b.o0 {
		b.live = liveFrameSlots(c)
	}

	if fn.VarRefCount > 0 && len(fn.VarDefs) == b.nslots {
		for i, d := range fn.VarDefs {
			b.captured[i] = d.IsCaptured
		}
	}

	f.Frame.Captured = b.captured
	f.PCDepth = b.pcDepths()

	for _, cb := range c.blocks {
		b.pending[cb.id] = len(cb.preds)
	}

	return b
}

// pcDepths returns the static stack depth before each instruction start
// (-1 where clones disagree). The instructions that are not boundaries of
// their own are left out: the second half of a split get_loc0_loc1 and
// the goto the finally cloner adds after the push or drop that replaces a
// gosub or ret.
func (b *builder) pcDepths() map[int32]int32 {
	orig := map[int]qjsbc.Op{}

	for _, in := range b.fn.Insts {
		if _, ok := orig[in.PC]; !ok {
			orig[in.PC] = in.Op
		}
	}

	m := map[int32]int32{}
	second := false

	for i := range b.c.insts {
		ci := &b.c.insts[i]
		in := ci.inst
		split := !second && i > 0 && in.Op == qjsbc.OpGetLoc && b.c.insts[i-1].inst.Op == qjsbc.OpGetLoc &&
			b.c.insts[i-1].inst.PC == in.PC
		second = split

		cloned := in.Op == qjsbc.OpGoto && (orig[in.PC] == qjsbc.OpGosub || orig[in.PC] == qjsbc.OpRet)
		if ci.depth < 0 || split || cloned {
			continue
		}

		pc := int32(in.PC)
		if d, ok := m[pc]; ok && d != int32(ci.depth) {
			m[pc] = -1
		} else if !ok {
			m[pc] = int32(ci.depth)
		}
	}

	return m
}

// newBlock adds a block; heads of cfg blocks pass the instruction they
// start at, others -1 (and are sealed: their one predecessor is known).
func (b *builder) newBlock(entryInst int) *mir.Block {
	blk := b.f.NewBlock()
	bi := &binfo{defs: map[int]*mir.Value{}, entryInst: entryInst, sealed: entryInst < 0}

	for len(b.blocks) <= blk.ID {
		b.blocks = append(b.blocks, nil)
	}

	b.blocks[blk.ID] = bi

	if entryInst >= 0 {
		blk.PC = int32(b.c.insts[entryInst].inst.PC)
	}

	return blk
}

func (b *builder) info(blk *mir.Block) *binfo { return b.blocks[blk.ID] }

// headOf returns the mir block cfg block cb starts with.
func (b *builder) headOf(cb *cfgBlock) *mir.Block {
	if b.head[cb.id] == nil {
		b.head[cb.id] = b.newBlock(cb.start)
	}

	return b.head[cb.id]
}

// blockAtInst returns the cfg block starting at instruction i.
func (b *builder) blockAtInst(i int) *cfgBlock {
	if i < 0 || i >= len(b.c.blockAt) || b.c.blockAt[i] < 0 {
		bailf(ReasonBadBytecode, "no block at inst %d", i)
	}

	return b.c.blocks[b.c.blockAt[i]]
}

// sourceDone records that a source of cb has been filled (or found dead),
// sealing cb's head when it was the last.
func (b *builder) sourceDone(cb *cfgBlock) {
	b.pending[cb.id]--
	if b.pending[cb.id] == 0 {
		b.seal(b.headOf(cb))
	}
}

// resolve follows the replacements of removed trivial phis.
func (b *builder) resolve(v *mir.Value) *mir.Value {
	for {
		w, ok := b.forward[v]
		if !ok {
			return v
		}

		v = w
	}
}

func (b *builder) writeVar(slot int, blk *mir.Block, v *mir.Value) {
	b.info(blk).defs[slot] = v
}

func (b *builder) readVar(slot int, blk *mir.Block) *mir.Value {
	if v, ok := b.info(blk).defs[slot]; ok {
		return b.resolve(v)
	}

	return b.readVarRecursive(slot, blk)
}

func (b *builder) readVarRecursive(slot int, blk *mir.Block) *mir.Value {
	bi := b.info(blk)

	var v *mir.Value

	switch {
	case bi.entryInst >= 0 && slot >= b.nslots && b.staticStackSlot(slot-b.nslots, bi.entryInst) != nil:
		v = b.staticStackSlot(slot-b.nslots, bi.entryInst)
	case !bi.sealed:
		v = b.newPhi(blk)
		bi.incomplete = append(bi.incomplete, incompletePhi{slot: slot, phi: v})
	case len(blk.Preds) == 0:
		if blk == b.entry {
			bailf(ReasonBadBytecode, "read of stack slot %d before any write", slot-b.nslots)
		}

		bailf(ReasonInternal, "read in unreachable %v", blk)
	case len(blk.Preds) == 1:
		v = b.readVar(slot, blk.Preds[0])
	default:
		phi := b.newPhi(blk)
		b.writeVar(slot, blk, phi)
		v = b.addPhiOperands(slot, phi)
	}

	b.writeVar(slot, blk, v)

	return v
}

// staticStackSlot returns the sentinel of stack slot k before instruction
// i if the slot holds a catch offset or a finally return address there,
// and bails if k is not on the stack.
func (b *builder) staticStackSlot(k, i int) *mir.Value {
	ci := &b.c.insts[i]
	if k >= ci.depth {
		bailf(ReasonBadBytecode, "read of stack slot %d above depth %d", k, ci.depth)
	}

	for _, fr := range ci.catches {
		if fr.slot == k {
			return b.marker
		}
	}

	if b.c.gosubRets != nil {
		for _, r := range b.c.gosubRets[i] {
			if r.slot == k {
				return b.retAddr
			}
		}
	}

	return nil
}

func (b *builder) newPhi(blk *mir.Block) *mir.Value {
	phi := blk.NewPhi(mir.RepTagged)
	phi.Type = mir.TAny

	return phi
}

func (b *builder) addPhiOperands(slot int, phi *mir.Value) *mir.Value {
	for _, p := range phi.Block.Preds {
		v := b.readVar(slot, p)
		if b.isSentinel(v) {
			bailf(ReasonMarkerAsValue, "catch offset or return address merged with a value at %v", phi.Block)
		}

		phi.AddArg(v)
	}

	return b.tryRemoveTrivialPhi(phi)
}

func (b *builder) isSentinel(v *mir.Value) bool { return v == b.marker || v == b.retAddr }

func (b *builder) tryRemoveTrivialPhi(phi *mir.Value) *mir.Value {
	var same *mir.Value

	for _, a := range phi.Args {
		if a == same || a == phi {
			continue
		}

		if same != nil {
			return phi
		}

		same = a
	}

	if same == nil {
		same = b.constant(mir.OpConstUndef, 0) // unreachable or undefined
	}

	var users []*mir.Value

	for _, u := range phi.Uses() {
		if u.User != nil && u.User != phi && u.User.Op == mir.OpPhi {
			users = append(users, u.User)
		}
	}

	phi.ReplaceAllUsesWith(same)

	if err := b.f.RemoveValue(phi); err != nil {
		bailf(ReasonInternal, "%v", err)
	}

	b.forward[phi] = same

	// A recursive read may still be filling a user's remaining
	// operands. It will do its own triviality check once complete.
	for _, u := range users {
		if u.Block != nil && len(u.Args) == len(u.Block.Preds) {
			b.tryRemoveTrivialPhi(u)
		}
	}

	// Removing a user may have replaced same as well.
	return b.resolve(same)
}

func (b *builder) seal(blk *mir.Block) {
	bi := b.info(blk)
	if bi.sealed {
		return
	}

	bi.sealed = true

	for _, ip := range bi.incomplete {
		b.addPhiOperands(ip.slot, ip.phi)
	}

	bi.incomplete = nil
}

// constant returns the shared constant of op and aux, defined in the
// entry block.
func (b *builder) constant(op mir.Op, aux int64) *mir.Value {
	k := constKey{op, aux}
	if v, ok := b.consts[k]; ok {
		return v
	}

	v := b.entry.NewValue(op, aux)
	b.consts[k] = v

	return v
}

// copyID interns the finally return stack of a clone.
func (b *builder) copyID(rets []gosubRet) int32 {
	if len(rets) == 0 {
		return 0
	}

	key := make([]byte, 0, 16*len(rets))
	for _, r := range rets {
		key = binary.LittleEndian.AppendUint64(key, uint64(r.retPC))
		key = binary.LittleEndian.AppendUint64(key, uint64(r.slot))
	}

	id, ok := b.copyIDs[string(key)]
	if !ok {
		id = int32(len(b.copyIDs) + 1)
		b.copyIDs[string(key)] = id
	}

	return id
}

func (b *builder) retsAt(i int) []gosubRet {
	if b.c.gosubRets == nil {
		return nil
	}

	return b.c.gosubRets[i]
}

// stateAt returns the frame state at the boundary before instruction i
// (shared by the ops of the instruction). A goto's boundary is its
// target's, as in baseline's deopt stress sites.
func (b *builder) stateAt(i int) *mir.FrameState {
	if b.state != nil && b.stateIdx == i {
		return b.state
	}

	ri := i
	if in := b.c.insts[i].inst; in.Op == qjsbc.OpGoto && in.Target >= 0 {
		ri = in.Target
	}

	ci := &b.c.insts[i]
	b.state = b.makeState(i, int32(b.c.insts[ri].inst.PC), mir.ResumeAt, ci.depth, ci.catches, b.retsAt(ri))
	b.stateIdx = i

	return b.state
}

// makeState builds a frame state of the current block: the slots live
// before instruction i, depth stack slots with the given catch frames and
// finally return addresses.
func (b *builder) makeState(i int, pc int32, mode mir.ResumeMode, depth int, catches []catchFrame,
	rets []gosubRet,
) *mir.FrameState {
	s := &mir.FrameState{PC: pc, Mode: mode, CopyID: b.copyID(rets), StackOnly: b.o0}

	b.slotCount += depth + 2
	if !b.o0 {
		b.slotCount += b.nslots
	}

	if b.slotCount > maxStateSlots {
		bailf(ReasonTooLarge, "frame states exceed %d slots", maxStateSlots)
	}

	if !b.o0 {
		b.resumeSlots(s, i)
	}

	s.Stack = make([]mir.Slot, depth)

	for k := range depth {
		v := b.readVar(b.nslots+k, b.cur)

		switch fr, isMarker := frameAt(catches, k); {
		case isMarker:
			if v != b.marker {
				bailf(ReasonMarkerAsValue, "stack slot %d is not a catch offset at inst %d", k, i)
			}

			s.Stack[k] = mir.Slot{Kind: mir.SlotCatchOffset}

			if !fr.isIter {
				pc := b.c.insts[fr.targetInst].inst.PC
				if pc == 0 {
					// The runtime's marker for an iterator (only mutated
					// bytecode catches at the function's first byte).
					bailf(ReasonBadBytecode, "catch handler at pc 0 at inst %d", i)
				}

				s.Stack[k].Aux = int64(pc)
			}
		case retAt(rets, k) >= 0:
			if v != b.retAddr {
				bailf(ReasonMarkerAsValue, "stack slot %d is not a return address at inst %d", k, i)
			}

			s.Stack[k] = mir.Slot{Kind: mir.SlotRetPC, Aux: int64(rets[retAt(rets, k)].retPC)}
		default:
			if b.isSentinel(v) {
				bailf(ReasonMarkerAsValue, "catch offset or return address in value slot %d at inst %d", k, i)
			}

			s.Stack[k] = b.valueSlot(v)
		}
	}

	for _, r := range rets {
		if r.slot < 0 || r.slot >= depth {
			bailf(ReasonMarkerAsValue, "finally return address off the stack at inst %d", i)
		}
	}

	return b.f.NewState(s)
}

// resumeSlots records the frame bindings needed to resume in the interpreter.
// O0 skips both this allocation and the corresponding liveness analysis.
func (b *builder) resumeSlots(s *mir.FrameState, i int) {
	live := b.liveAt(i)

	slots := make([]mir.Slot, b.nslots)
	for k := range slots {
		switch {
		case b.captured[k]:
			slots[k] = mir.Slot{Kind: mir.SlotInVarRef}
		case live != nil && !live[k]:
			slots[k] = mir.Slot{Kind: mir.SlotDead}
		default:
			slots[k] = b.valueSlot(b.readVar(k, b.cur))
		}
	}

	s.Args, s.Vars = slots[:b.nargs:b.nargs], slots[b.nargs:]
	s.This = mir.Slot{Kind: mir.SlotValue, V: b.f.Params[mir.ParamThis]}
	s.NewTarget = mir.Slot{Kind: mir.SlotValue, V: b.f.Params[mir.ParamNewTarget]}
}

func (b *builder) valueSlot(v *mir.Value) mir.Slot {
	if b.o0 {
		return mir.Slot{Kind: mir.SlotDead}
	}

	if v.Op.IsConst() {
		return mir.Slot{Kind: mir.SlotConst, V: v}
	}

	return mir.Slot{Kind: mir.SlotValue, V: v}
}

func frameAt(catches []catchFrame, k int) (catchFrame, bool) {
	for _, fr := range catches {
		if fr.slot == k {
			return fr, true
		}
	}

	return catchFrame{}, false
}

func retAt(rets []gosubRet, k int) int {
	return slices.IndexFunc(rets, func(r gosubRet) bool { return r.slot == k })
}

// liveAt returns the slots live before instruction i of the cfg block
// being translated, nil if all are.
func (b *builder) liveAt(i int) []bool {
	if b.blockLive == nil {
		return nil
	}

	k := i - b.liveStart
	if k < 0 || k >= len(b.blockLive) {
		return nil
	}

	return b.blockLive[k]
}
