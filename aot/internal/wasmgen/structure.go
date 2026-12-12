package wasmgen

import (
	"fmt"
	"slices"

	"github.com/ironpark/qngg/aot/internal/ir"
)

// Structured control flow from a reducible CFG, after Norman Ramsey,
// "Beyond Relooper: Recursive Translation of Unstructured Control Flow to
// Structured Control Flow" (ICFP 2022).
//
// Blocks are numbered in reverse postorder (Block.ID), so an edge u→v is
// a back edge iff v.ID <= u.ID; reducibility (checked by ir.FindLoops)
// makes every such v a loop header dominating u. A block is a merge node
// when it has two or more forward predecessors. The code of block x is
//
//	[loop]                       if x is a loop header
//	  block                      one per merge-node child y of x in the
//	    block                    dominator tree, the highest ID outermost
//	      <x's instructions>
//	      <x's terminator>       branches: br to a block end (merge node),
//	    end                      br to a loop start (back edge), or the
//	    <code of y1>             inlined code of a successor x dominates
//	  end
//	  <code of y2>
//	[end]
//
// Each edge carries its own parallel copy for the target's phis, emitted
// right before the edge's br (or inlined target code); for a conditional
// branch the copy is inside the arm taken, which splits critical edges.

// structure is the control-flow analysis of one function.
type structure struct {
	fwdPreds []int   // per block: number of forward predecessors
	header   []bool  // per block: heads a natural loop
	kids     [][]int // per block: merge-node dominator children, descending ID
	predPos  [][]int // predPos[b][k]: position of b in Succs[k].Preds

	// Arena reset: reset[h] for loop headers whose loop restores $heap at
	// every iteration; loopHP[h] is the local holding the saved $heap.
	reset  []bool
	loopHP []uint32

	selfTail  bool   // the function tail-calls itself
	selfReset bool   // ... and each self tail call may restore $heap
	selfHP    uint32 // local holding $heap saved at function entry

	// SIMD128 vectorization plans keyed by loop header block ID.
	vecPlans map[int]*ir.VecPlan

	// Scalar 4x unrolling plans keyed by loop header block ID.
	unrollPlans map[int]*unrollPlan
}

func analyze(m *moduleEmitter, f *ir.Func, live []bool) (*structure, error) {
	var (
		children [][]int
		dom      *ir.DomTree
		forest   *ir.LoopForest
		err      error
	)
	if g := m.kernels[f.Index]; g != nil {
		children, forest, err = g.Loops()
	} else {
		dom = ir.ComputeDominators(f)
		children = dom.Children
		forest, err = ir.FindLoops(f, dom)
	}

	if err != nil {
		return nil, fmt.Errorf("cannot structure control flow: %w", err)
	}

	n := len(f.Blocks)
	s := &structure{
		fwdPreds: make([]int, n),
		header:   make([]bool, n),
		kids:     make([][]int, n),
		predPos:  make([][]int, n),
		reset:    make([]bool, n),
		loopHP:   make([]uint32, n),
	}

	for _, b := range f.Blocks {
		s.loopHP[b.ID] = noLocal

		for _, p := range b.Preds {
			if p.ID < b.ID {
				s.fwdPreds[b.ID]++
			}
		}

		s.predPos[b.ID] = make([]int, len(b.Succs))
		for k, t := range b.Succs {
			s.predPos[b.ID][k] = slices.Index(t.Preds, b)
		}

		if b.Term.Kind == ir.TermTailCall && b.Term.Callee == f.Index {
			s.selfTail = true
		}
	}

	for x := range n {
		for _, y := range slices.Backward(children[x]) {
			if s.fwdPreds[y] >= 2 {
				s.kids[x] = append(s.kids[x], y)
			}
		}
	}

	for _, l := range forest.Loops {
		s.header[l.Header] = true
		s.reset[l.Header] = loopResets(m, f, l)
	}

	s.selfReset = s.selfTail && selfTailResets(m, f)
	s.vecPlans = ir.AnalyzeVectorLoops(f, dom, forest)
	s.unrollPlans = analyzeUnrollLoops(f, forest, s.vecPlans, s.reset, live)

	return s, nil
}

// assignArenaLocals numbers the i32 locals saving $heap from next on and
// returns the next free local.
func (s *structure) assignArenaLocals(next uint32) uint32 {
	for h, r := range s.reset {
		if r {
			s.loopHP[h] = next
			next++
		}
	}

	if s.selfReset {
		s.selfHP = next
		next++
	}

	return next
}

// frame is one enclosing Wasm control construct.
type frame struct {
	kind  frameKind
	block int // the merge node a frameBlock ends before, or a frameLoop header
}

type frameKind uint8

const (
	frameBlock frameKind = iota + 1 // br continues at the merge node after its end
	frameLoop                       // br continues at the loop header
	frameIf                         // if/else arm; never a branch target
	frameSelf                       // the self-tail-call loop around the body
)

// blockType is the block type of a construct: the function's result in
// tail position (the construct ends the function body, and each of its
// paths ends in a transfer), otherwise none.
func (e *funcEmitter) blockType(tail bool) byte {
	if !tail {
		return tVoid
	}

	switch e.f.Result.Kind {
	case ir.KindNumber:
		return tF64
	case ir.KindBool:
		return tI32
	default:
		return tVoid
	}
}

// body emits the function body.
func (e *funcEmitter) body() error {
	if e.m.shared && e.m.recursive[e.f.Index] {
		e.emitSharedRecursionPrologue()
	}

	s := e.cfg
	if !s.selfTail {
		return e.doTree(0, true)
	}

	if s.selfReset {
		e.c.globalGet(globalHeap)
		e.c.localSet(s.selfHP)
	}

	e.c.structured(opLoop, e.blockType(true))
	e.push(frameSelf, -1)

	if e.m.shared && !e.m.disableInterrupts {
		e.emitSharedInterruptCheck()
	}

	if s.selfReset {
		e.c.localGet(s.selfHP)
		e.c.globalSet(globalHeap)
	}

	if err := e.doTree(0, true); err != nil {
		return err
	}

	e.pop()
	e.c.end()

	return nil
}

func (e *funcEmitter) push(kind frameKind, block int) {
	e.ctx = append(e.ctx, frame{kind: kind, block: block})
}

func (e *funcEmitter) pop() { e.ctx = e.ctx[:len(e.ctx)-1] }

// depth returns the br label index of the innermost frame of kind for block.
func (e *funcEmitter) depth(kind frameKind, block int) (uint32, error) {
	for i, fr := range slices.Backward(e.ctx) {
		if fr.kind == kind && fr.block == block {
			return uint32(len(e.ctx) - 1 - i), nil
		}
	}

	return 0, fmt.Errorf("no enclosing construct for a branch to b%d", block)
}

// doTree emits block x and the blocks it dominates.
func (e *funcEmitter) doTree(x int, tail bool) error {
	s := e.cfg
	if !s.header[x] {
		return e.nodeWithin(x, s.kids[x], tail)
	}

	// Save $heap on entry to the loop, restore it at every iteration.
	hp := s.loopHP[x]
	if hp != noLocal {
		e.c.globalGet(globalHeap)
		e.c.localSet(hp)
	} else if plan := s.vecPlans[x]; plan != nil {
		if err := e.emitVectorLoop(plan); err != nil {
			return err
		}
	} else if uplan := s.unrollPlans[x]; uplan != nil {
		if err := e.emitUnrollLoop(uplan); err != nil {
			return err
		}
	}

	e.c.structured(opLoop, e.blockType(tail))
	e.push(frameLoop, x)

	if e.m.shared && !e.m.disableInterrupts {
		e.emitSharedInterruptCheck()
	}

	if hp != noLocal {
		e.c.localGet(hp)
		e.c.globalSet(globalHeap)
	}

	if err := e.nodeWithin(x, s.kids[x], tail); err != nil {
		return err
	}

	e.pop()
	e.c.end()

	return nil
}

// nodeWithin emits x inside blocks for its merge children ys, each
// child's code following its block's end.
func (e *funcEmitter) nodeWithin(x int, ys []int, tail bool) error {
	if len(ys) > 0 {
		y := ys[0]

		e.c.structured(opBlock, tVoid)
		e.push(frameBlock, y)

		if err := e.nodeWithin(x, ys[1:], false); err != nil {
			return err
		}

		e.pop()
		e.c.end()

		return e.doTree(y, tail)
	}

	b := e.f.Blocks[x]

	for _, v := range b.Insts {
		if e.live[v.ID] {
			if err := e.inst(v); err != nil {
				return err
			}
		}
	}

	switch b.Term.Kind {
	case ir.TermJump:
		return e.doBranch(b, 0, tail)
	case ir.TermBranch:
		return e.branch(b, tail)
	case ir.TermReturn:
		if e.m.shared && e.m.recursive[e.f.Index] && !e.m.disableStackCheck {
			e.emitSharedRecursionDec()
		}

		if v := b.Term.Value; v != nil {
			e.get(v)
		}

		e.c.op(opReturn)
	case ir.TermTailCall:
		return e.tailCall(b)
	case ir.TermBail:
		e.emitBail(int32(b.Term.Bail))
	default:
		return fmt.Errorf("%w: b%d terminator kind %d", errUnsupported, x, b.Term.Kind)
	}

	return nil
}

// target classifies edge k of b: a back edge, an edge to a merge node, or
// an edge to a block b dominates (whose code is inlined).
func (e *funcEmitter) target(b *ir.Block, k int) (frameKind, int) {
	t := b.Succs[k].ID

	switch {
	case t <= b.ID:
		return frameLoop, t
	case e.cfg.fwdPreds[t] >= 2:
		return frameBlock, t
	default:
		return 0, t
	}
}

// doBranch emits edge k of b: its phi copies, then the transfer.
func (e *funcEmitter) doBranch(b *ir.Block, k int, tail bool) error {
	e.copies(e.edgeMoves(b, k))

	kind, t := e.target(b, k)
	if kind == 0 {
		return e.doTree(t, tail)
	}

	d, err := e.depth(kind, t)
	if err != nil {
		return err
	}

	e.c.br(d)

	return nil
}

// branch emits a conditional terminator. An arm that is a bare br
// becomes br_if, the other arm following it. An arm that is a br after
// phi copies becomes a one-armed if, the other arm again following it;
// only two inlined arms nest as if/else.
//
// Keeping the other arm out of an if matters for speed, not just size:
// with the body of a loop nested in the then arm and its exit in the
// else arm, Cranelift's register allocator spills and reloads values
// that live across the loop (such as the result accumulated by an outer
// loop) at every iteration whenever the loop contains a call, which an
// epoch-interruption check always is. The flat shape keeps them in their
// spill slots until the exit.
func (e *funcEmitter) branch(b *ir.Block, tail bool) error {
	cond := b.Term.Cond

	for k := range 2 {
		kind, t := e.target(b, k)
		if mv := e.edgeMoves(b, k); kind == 0 || !mv.empty() {
			continue
		}

		d, err := e.depth(kind, t)
		if err != nil {
			return err
		}

		e.get(cond)

		if k == 1 {
			e.c.op(opI32Eqz)
		}

		e.c.brIf(d)

		return e.doBranch(b, 1-k, tail)
	}

	if k := e.guardArm(b); k >= 0 {
		e.get(cond)

		if k == 1 {
			e.c.op(opI32Eqz)
		}

		// The arm ends in its br, so the if needs no result even in tail
		// position: the arm after it is the one that ends the construct.
		e.c.structured(opIf, tVoid)
		e.push(frameIf, -1)

		if err := e.doBranch(b, k, false); err != nil {
			return err
		}

		e.pop()
		e.c.end()

		return e.doBranch(b, 1-k, tail)
	}

	e.get(cond)
	e.c.structured(opIf, e.blockType(tail))
	e.push(frameIf, -1)

	if err := e.doBranch(b, 0, tail); err != nil {
		return err
	}

	e.c.op(opElse)

	if err := e.doBranch(b, 1, tail); err != nil {
		return err
	}

	e.pop()
	e.c.end()

	return nil
}

// guardArm picks the arm of a conditional terminator to emit as a
// one-armed if: an arm that branches (to a merge node or a loop header)
// rather than inlining code, preferring one that leaves the loop over a
// back edge, which stays on the flat path. It returns -1 when both arms
// inline code.
func (e *funcEmitter) guardArm(b *ir.Block) int {
	pick := -1

	for k := range 2 {
		kind, _ := e.target(b, k)

		switch {
		case kind == 0:
		case kind == frameBlock:
			return k
		case pick < 0:
			pick = k
		}
	}

	return pick
}

// tailCall lowers TermTailCall. A self call assigns the arguments to the
// parameters as one parallel copy and restarts the body loop; a call to a
// function that cannot allocate is a return_call; any other is call +
// return.
func (e *funcEmitter) tailCall(b *ir.Block) error {
	t := &b.Term

	if t.Callee == e.f.Index {
		var mv moves

		for i, p := range e.f.Params {
			if a := t.Args[i]; a != nil {
				mv.add(e, e.paramSlot[i], p, a)
			}
		}

		e.copies(mv)

		d, err := e.depth(frameSelf, -1)
		if err != nil {
			return err
		}

		e.c.br(d)

		return nil
	}

	if e.m.shared {
		if !e.m.disableInterrupts {
			e.emitSharedInterruptCheck()
		}

		if e.m.recursive[e.f.Index] && !e.m.disableStackCheck {
			e.emitSharedRecursionDec()
		}
	}

	e.args(t.Args)

	ref := funcRef{kind: refFunc, index: t.Callee}
	if !e.m.allocs[t.Callee] {
		e.c.call(opReturnCall, ref)

		return nil
	}

	e.c.call(opCall, ref)
	e.c.op(opReturn)

	return nil
}

// moves is a parallel copy into locals: local-to-local moves per Wasm
// value type, and constants (which read nothing, so they go last).
type moves struct {
	f64, i32 []ir.Move
	consts   []constMove
}

type constMove struct {
	dst uint32
	src *ir.Value
}

// add records dst := a for a value of type t whose storage starts at dst.
func (mv *moves) add(e *funcEmitter, dst uint32, t ir.Type, a *ir.Value) {
	switch {
	case a.Op == ir.OpConstNum || a.Op == ir.OpConstBool:
		mv.consts = append(mv.consts, constMove{dst: dst, src: a})
	case t.Kind == ir.KindNumber:
		mv.f64 = append(mv.f64, ir.Move{Dst: int(dst), Src: int(e.loc[a.ID])})
	case t.Kind == ir.KindBool:
		mv.i32 = append(mv.i32, ir.Move{Dst: int(dst), Src: int(e.loc[a.ID])})
	case t.Kind == ir.KindArray:
		src := e.loc[a.ID]
		mv.i32 = append(mv.i32,
			ir.Move{Dst: int(dst), Src: int(src)},
			ir.Move{Dst: int(dst) + 1, Src: int(src) + 1})
	}
}

// empty reports whether the copy does nothing (self-moves only).
func (mv *moves) empty() bool {
	for _, list := range [2][]ir.Move{mv.f64, mv.i32} {
		for _, m := range list {
			if m.Dst != m.Src {
				return false
			}
		}
	}

	return len(mv.consts) == 0
}

// edgeMoves is the parallel copy of edge k of b into the target's used phis.
func (e *funcEmitter) edgeMoves(b *ir.Block, k int) moves {
	var mv moves

	pos := e.cfg.predPos[b.ID][k]
	for _, p := range b.Succs[k].Phis {
		if l := e.loc[p.ID]; l != noLocal {
			mv.add(e, l, p.Type, p.Args[pos])
		}
	}

	return mv
}

// copies emits a parallel copy, breaking cycles through the scratch locals.
func (e *funcEmitter) copies(mv moves) {
	for _, g := range [2]struct {
		list []ir.Move
		tmp  uint32
	}{{mv.f64, e.scratchF0}, {mv.i32, e.scratchI0}} {
		for _, m := range ir.SequentializeMoves(g.list, int(g.tmp)) {
			e.c.localGet(uint32(m.Src))
			e.c.localSet(uint32(m.Dst))
		}
	}

	for _, m := range mv.consts {
		e.get(m.src)
		e.c.localSet(m.dst)
	}
}
