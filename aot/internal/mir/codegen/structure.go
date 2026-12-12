package codegen

import (
	"fmt"
	"slices"

	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmenc"
)

// Structured control flow from the reducible CFG, after Norman Ramsey,
// "Beyond Relooper: Recursive Translation of Unstructured Control Flow to
// Structured Control Flow" (ICFP 2022), adapted from wasmgen/structure.go.
//
// Blocks are numbered in reverse postorder, so an edge u→v is a back edge
// iff v.ID <= u.ID; reducibility (checked by mir.FindLoops, and by the
// builder) makes every such v a loop header dominating u. A block is a
// merge node when it has two or more forward predecessors. The code of
// block x is
//
//	[loop]                       if x is a loop header
//	  block                      one per merge-node child y of x in the
//	    block                    dominator tree, the highest ID outermost,
//	      block                  and innermost the landing pad of x's
//	        <x's instructions>   TermTry (its exception exit branches
//	        <x's terminator>     there)
//	      end
//	      <code of the pad>
//	    end
//	    <code of y1>
//	  end
//	  <code of y2>
//	[end]
//
// Each edge carries its own parallel copy for the target's phis, emitted
// right before the edge's br (or inlined target code); for a conditional
// branch the copy is inside the arm taken, which splits critical edges.
type structure struct {
	fwdPreds []int   // per block: number of forward predecessors
	header   []bool  // per block: heads a natural loop
	kids     [][]int // per block: merge-node dominator children, descending ID, then its pad
	predPos  [][]int // predPos[b][k]: position of b in Succs[k].Preds
}

func analyze(f *mir.Func, dom *mir.DomTree) (*structure, error) {
	forest, err := mir.FindLoops(f, dom)
	if err != nil {
		return nil, fmt.Errorf("%w: cannot structure control flow: %w", ErrUnsupported, err)
	}

	n := len(f.Blocks)
	s := &structure{
		fwdPreds: make([]int, n),
		header:   make([]bool, n),
		kids:     make([][]int, n),
		predPos:  make([][]int, n),
	}

	for _, b := range f.Blocks {
		for _, p := range b.Preds {
			if p.ID < b.ID {
				s.fwdPreds[b.ID]++
			}
		}

		s.predPos[b.ID] = make([]int, len(b.Succs))
		for k, t := range b.Succs {
			s.predPos[b.ID][k] = predIndex(t, b, k)
		}
	}

	for x := range n {
		for _, y := range slices.Backward(dom.Children[x]) {
			if s.fwdPreds[y] >= 2 {
				s.kids[x] = append(s.kids[x], y)
			}
		}

		// The landing pad of a try is reached from the middle of x's
		// code, so it gets a block like a merge node.
		if b := f.Blocks[x]; b.Term.Kind == mir.TermTry {
			if pad := b.Succs[1]; s.fwdPreds[pad.ID] < 2 {
				s.kids[x] = append(s.kids[x], pad.ID)
			}
		}
	}

	for _, l := range forest.Loops {
		s.header[l.Header] = true
	}

	return s, nil
}

// frame is one enclosing Wasm control construct.
type frame struct {
	kind  frameKind
	block int // the block a frameBlock ends before, a frameLoop header, or an exit node
}

type frameKind uint8

const (
	frameBlock frameKind = iota + 1 // br continues at the block after its end
	frameLoop                       // br continues at the loop header
	frameIf                         // if/else arm; never a branch target
	frameExit                       // br continues at an exception exit node
	frameDeopt                      // br continues at the shared deopt exit
	frameOther                      // a construct of an op's lowering
)

func (g *gen) push(kind frameKind, block int) {
	g.ctx = append(g.ctx, frame{kind: kind, block: block})
}

func (g *gen) pop() { g.ctx = g.ctx[:len(g.ctx)-1] }

// depth returns the br label index of the innermost frame of kind for
// block.
func (g *gen) depth(kind frameKind, block int) (uint32, error) {
	for i, fr := range slices.Backward(g.ctx) {
		if fr.kind == kind && fr.block == block {
			return uint32(len(g.ctx) - 1 - i), nil
		}
	}

	return 0, fmt.Errorf("mir/codegen: no enclosing construct for a branch to %d (kind %d)", block, kind)
}

func (g *gen) mustDepth(kind frameKind, block int) uint32 {
	d, err := g.depth(kind, block)
	if err != nil {
		panic(err)
	}

	return d
}

// Structured constructs opened by op lowerings, so branch depths stay
// right inside them.
func (g *gen) ifVoid()       { g.c.If(wasmenc.TypeVoid); g.push(frameOther, -1) }
func (g *gen) ifType(t byte) { g.c.If(t); g.push(frameOther, -1) }
func (g *gen) end()          { g.pop(); g.c.End() }

// doTree emits block x and the blocks it dominates.
func (g *gen) doTree(x int) error {
	if !g.cfg.header[x] {
		return g.nodeWithin(x, g.cfg.kids[x])
	}

	g.c.Loop(wasmenc.TypeVoid)
	g.push(frameLoop, x)

	if err := g.nodeWithin(x, g.cfg.kids[x]); err != nil {
		return err
	}

	g.pop()
	g.c.End()

	return nil
}

// nodeWithin emits x inside blocks for its merge children ys, each
// child's code following its block's end.
func (g *gen) nodeWithin(x int, ys []int) error {
	if len(ys) > 0 {
		y := ys[0]

		g.c.Block(wasmenc.TypeVoid)
		g.push(frameBlock, y)

		if err := g.nodeWithin(x, ys[1:]); err != nil {
			return err
		}

		g.pop()
		g.c.End()

		return g.doTree(y)
	}

	b := g.f.Blocks[x]

	if isPad(b) {
		return g.pad(b)
	}

	for i, v := range b.Insts {
		if err := g.inst(b, i, v); err != nil {
			return err
		}
	}

	switch b.Term.Kind {
	case mir.TermJump, mir.TermTry:
		return g.doBranch(b, 0)
	case mir.TermBranch:
		return g.branch(b)
	case mir.TermReturn:
		g.get(b.Term.Args[0])
		g.releaseVarRefSpill()
		g.entryLeave(false)
		g.op(wasmenc.OpReturn)
	case mir.TermThrow:
		return g.throwTerm(b)
	case mir.TermTailCall:
		g.tailCall(b)
	case mir.TermDeopt:
		g.termDeopt(b)
	default:
		return fmt.Errorf("%w: terminator %v", ErrUnsupported, b.Term.Kind)
	}

	return nil
}

// target classifies edge k of b: a back edge, an edge to a merge node, or
// an edge to a block b dominates (whose code is inlined).
func (g *gen) target(b *mir.Block, k int) (frameKind, int) {
	t := b.Succs[k].ID

	switch {
	case t <= b.ID:
		return frameLoop, t
	case g.cfg.fwdPreds[t] >= 2:
		return frameBlock, t
	default:
		return 0, t
	}
}

// doBranch emits edge k of b: its phi copies, then the transfer.
func (g *gen) doBranch(b *mir.Block, k int) error {
	g.copies(g.edgeMoves(b, k))

	kind, t := g.target(b, k)
	if kind == 0 {
		return g.doTree(t)
	}

	d, err := g.depth(kind, t)
	if err != nil {
		return err
	}

	g.c.Br(d)

	return nil
}

// branch emits a conditional terminator: br_if when an arm is a bare br,
// a one-armed if when an arm is a br after copies, if/else otherwise.
func (g *gen) branch(b *mir.Block) error {
	cond := b.Term.Args[0]

	for k := range 2 {
		kind, t := g.target(b, k)
		if mv := g.edgeMoves(b, k); kind == 0 || !mv.empty() {
			continue
		}

		d, err := g.depth(kind, t)
		if err != nil {
			return err
		}

		g.get(cond)

		if k == 1 {
			g.op(wasmenc.OpI32Eqz)
		}

		g.c.BrIf(d)

		return g.doBranch(b, 1-k)
	}

	if k := g.guardArm(b); k >= 0 {
		g.get(cond)

		if k == 1 {
			g.op(wasmenc.OpI32Eqz)
		}

		g.c.If(wasmenc.TypeVoid)
		g.push(frameIf, -1)

		if err := g.doBranch(b, k); err != nil {
			return err
		}

		g.pop()
		g.c.End()

		return g.doBranch(b, 1-k)
	}

	g.get(cond)
	g.c.If(wasmenc.TypeVoid)
	g.push(frameIf, -1)

	if err := g.doBranch(b, 0); err != nil {
		return err
	}

	g.c.Else()

	if err := g.doBranch(b, 1); err != nil {
		return err
	}

	g.pop()
	g.c.End()

	return nil
}

// guardArm picks the arm of a conditional terminator to emit as a
// one-armed if: one that branches rather than inlining code, preferring a
// merge node over a back edge. It returns -1 when both arms inline code.
func (g *gen) guardArm(b *mir.Block) int {
	pick := -1

	for k := range 2 {
		kind, _ := g.target(b, k)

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

// moves is a parallel copy into locals, per class, and constants (which
// read nothing, so they go last).
type moves struct {
	byClass [numClasses][]Move
	consts  []constMove
}

type constMove struct {
	dst uint32
	src *mir.Value
}

func (mv *moves) empty() bool {
	for _, list := range mv.byClass {
		for _, m := range list {
			if m.Dst != m.Src {
				return false
			}
		}
	}

	return len(mv.consts) == 0
}

// edgeMoves is the parallel copy of edge k of b into the target's phis.
func (g *gen) edgeMoves(b *mir.Block, k int) moves {
	var mv moves

	pos := g.cfg.predPos[b.ID][k]
	if pos < 0 {
		return mv
	}

	for _, p := range b.Succs[k].Phis {
		dst := g.loc[p.ID]
		if dst == noLocal {
			continue
		}

		a := p.Args[pos]
		if src := g.loc[a.ID]; src != noLocal {
			c := classOf(p.Rep)
			mv.byClass[c] = append(mv.byClass[c], Move{Dst: int(dst), Src: int(src)})
		} else {
			mv.consts = append(mv.consts, constMove{dst: dst, src: a})
		}
	}

	return mv
}

// copies emits a parallel copy, breaking cycles through the scratch locals.
func (g *gen) copies(mv moves) {
	for c, list := range mv.byClass {
		for _, m := range SequentializeMoves(list, int(g.scratch[c])) {
			g.c.LocalGet(uint32(m.Src))
			g.c.LocalSet(uint32(m.Dst))
		}
	}

	for _, m := range mv.consts {
		g.get(m.src)
		g.c.LocalSet(m.dst)
	}
}

// pad emits a landing pad as a unit. The iterators close first, while the
// exception is still pending (JS_IteratorClose saves and rethrows it, and
// skips an uncatchable one); then a pad that enters a handler pops the
// exception (qjs_rt_catch_exception, which declines an uncatchable one:
// that leaves the function) and runs its other ops (the RC pass's Dup and
// Free) in order, and a rethrowing pad leaves the function with the
// exception pending.
func (g *gen) pad(b *mir.Block) error {
	catch := b.Insts[0]
	dep := catchDependent(b)

	// The pad's ops run in order with the exception still pending (the
	// closes need that), except those reading the Catch value, which run
	// once catch_exception has produced it.
	for i, v := range b.Insts[1:] {
		if dep[v] {
			continue
		}

		if err := g.padOp(b, i+1, v); err != nil {
			return err
		}
	}

	switch {
	case b.Term.Kind == mir.TermThrow && len(b.Succs) == 1:
		// A rethrow into an enclosing pad: the builder emits none (one pad
		// per try region closes every iterator it unwinds), so it is left
		// unsupported rather than lowered untested.
		return fmt.Errorf("%w: landing pad rethrowing into another", ErrUnsupported)
	case b.Term.Kind != mir.TermJump:
		g.c.Br(g.mustDepth(frameExit, g.exitOf[g.f.NumValues+b.ID]))

		return nil
	}

	g.c.LocalGet(paramCtx)
	g.call(rtabi.CatchException)
	g.c.LocalTee(g.tmpL0)
	g.c.U64Const(rtabi.JSException)
	g.op(wasmenc.OpI64Eq)
	g.c.BrIf(g.mustDepth(frameExit, g.exitOf[g.f.NumValues+b.ID]))

	if l := g.loc[catch.ID]; l != noLocal {
		g.c.LocalGet(g.tmpL0)
		g.c.LocalSet(l)
	} else {
		g.freeIfRC(g.tmpL0)
	}

	for i, v := range b.Insts[1:] {
		if dep[v] {
			if err := g.padOp(b, i+1, v); err != nil {
				return err
			}
		}
	}

	return g.doBranch(b, 0)
}

// padOp lowers op v = b.Insts[i] of landing pad b.
func (g *gen) padOp(b *mir.Block, i int, v *mir.Value) error {
	switch {
	case v.Op == mir.OpIteratorCloseThrow:
		// iterator_close(ctx, it, 1) consumes the iterator and keeps the
		// pending exception.
		g.c.LocalGet(paramCtx)
		g.get(v.Args[0])
		g.c.I32Const(1)
		g.call(rtabi.IteratorClose)
		g.op(wasmenc.OpDrop)

		return nil
	case v.Op == mir.OpFree:
		// Landing pads are cold. Use the same compact release as the
		// shared exception exits, especially for nested for-of loops.
		g.c.LocalGet(paramCtx)
		g.get(v.Args[0])
		g.call(rtabi.FreeValue)

		return nil
	case v.Op.IsConst(), v.Op == mir.OpDup:
		return g.inst(b, i, v)
	default:
		return fmt.Errorf("%w: %v in a landing pad", ErrUnsupported, v.Op)
	}
}

// catchDependent returns the ops of landing pad b that read its Catch
// value, directly or through a Dup.
func catchDependent(b *mir.Block) map[*mir.Value]bool {
	dep := map[*mir.Value]bool{b.Insts[0]: true}

	for _, v := range b.Insts[1:] {
		for _, a := range v.Args {
			if dep[a] {
				dep[v] = true
			}
		}
	}

	return dep
}
