package codegen

import (
	"slices"
	"sync/atomic"

	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/mir/rc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmenc"
	"github.com/ironpark/qngg/aot/internal/wasmmod"
)

// Smaller deopt exits (docs/mir-plan.md M4f).
//
// The deopt count. Every deopt block of O2 code counts the function's
// deopts (OpDeoptCount: the limit-th reverts the function to its fallback
// code and re-arms its budget), about 45 bytes and a call in each exit.
// The counts of a function's deopt blocks are all alike, so the shared
// exit counts instead (sharedDeoptCount): a deopt block whose count is
// the function's sets a local the shared exit tests. The count then runs
// after the spill rather than before it: the spill reads only the frame's
// values, and qjs_rt_deopt only the function's tiering fields.
//
// Shared stubs. Two exits whose spill code is the same (the same state in
// the same locals, the same lists and flags) share it: their guards branch
// to a stub, a Wasm block enclosing the body (as the exception exits do)
// whose code after its end is the spill, which branches on to the shared
// exit. The locals the spill reads hold the same values at every guard
// branching there, since the spill code is the same. An exit used once
// stays inline.

// frameDeoptStub is the frame of a shared stub (frame.block is its index).
const frameDeoptStub frameKind = 64

// exitRef names a guard's exit: a guard op, or a block's TermDeopt (v nil).
type exitRef struct {
	b *mir.Block
	v *mir.Value
}

// MeasureDeoptExits counts the exits code generation emits: exits, those
// branching to a shared stub, the stubs, the deopt counts the shared exit
// took over, and guards dropped as redundant (measurements).
var MeasureDeoptExits struct {
	Exits, Shared, Stubs, Counts, Redundant atomic.Int64
	// Mutated counts the stubs MutateDeoptStubSlots changed.
	Mutated atomic.Int64
}

// planDeoptExits finds the deopt counts the shared exit takes over and the
// exits that share stubs. It runs once the locals are laid out: the spill
// code depends on them.
func (g *gen) planDeoptExits() {
	if g.dx.guards == 0 {
		return
	}

	g.planDeoptCount()

	if !MeasureStripDeoptExits.Load() {
		g.planDeoptStubs()
	}
}

// blockDeoptCount returns the deopt count of b, a deopt block, or nil.
func blockDeoptCount(b *mir.Block) *mir.Value {
	if b.Term.Kind != mir.TermDeopt {
		return nil
	}

	for _, v := range b.Insts {
		if v.Op == mir.OpDeoptCount {
			return v
		}
	}

	return nil
}

// planDeoptCount moves the function's deopt count, the most frequent of
// its deopt blocks', to the shared exit: those blocks set a flag.
func (g *gen) planDeoptCount() {
	d := &g.dx
	freq := map[int64]int{}

	for _, b := range g.f.Blocks {
		if v := blockDeoptCount(b); v != nil {
			freq[v.Aux]++
		}
	}

	best := 0

	for aux, n := range freq {
		if n > best || n == best && aux < d.countAux {
			d.countAux, best = aux, n
		}
	}

	if best == 0 {
		return
	}

	d.counted = map[*mir.Value]bool{}

	for _, b := range g.f.Blocks {
		if v := blockDeoptCount(b); v != nil && v.Aux == d.countAux {
			d.counted[v] = true
		}
	}

	d.count = g.allocLocal(wasmenc.TypeI32)
	MeasureDeoptExits.Counts.Add(int64(len(d.counted)))
}

// planDeoptStubs generates the spill code of each exit aside, with the
// shared exit as the only enclosing frame (the branch to it is then the
// same), and makes a stub of each spill two or more exits have.
func (g *gen) planDeoptStubs() {
	d := &g.dx

	var refs []exitRef

	for _, b := range g.f.Blocks {
		for _, v := range b.Insts {
			if v.Info().Flags&mir.FMayDeopt != 0 && !d.redundant[v] {
				refs = append(refs, exitRef{b, v})
			}
		}

		if b.Term.Kind == mir.TermDeopt {
			refs = append(refs, exitRef{b: b})
		}
	}

	keys := make([]string, len(refs))
	uses := map[string]int{}
	saved, savedCtx := g.c, g.ctx
	g.ctx = []frame{{kind: frameDeopt}}

	for i, r := range refs {
		g.c = &wasmmod.Code{}
		g.deoptSpillCode(r.b, r.v)
		keys[i] = string(g.c.Bytes())
		uses[keys[i]]++
	}

	g.c, g.ctx = saved, savedCtx
	stubOf := map[string]int{}

	for i, r := range refs {
		k := keys[i]
		if uses[k] < 2 {
			continue
		}

		s, ok := stubOf[k]
		if !ok {
			s, stubOf[k] = len(d.stubs), len(d.stubs)
			d.stubs = append(d.stubs, r)
		}

		if d.stubOf == nil {
			d.stubOf = map[exitRef]int{}
		}

		d.stubOf[r] = s
	}

	MeasureDeoptExits.Exits.Add(int64(len(refs)))
	MeasureDeoptExits.Shared.Add(int64(len(d.stubOf)))
	MeasureDeoptExits.Stubs.Add(int64(len(d.stubs)))
}

// openDeoptStubs opens the blocks of the shared stubs (the first
// innermost), inside the shared exit's.
func (g *gen) openDeoptStubs() {
	for k := range slices.Backward(g.dx.stubs) {
		g.c.Block(wasmenc.TypeVoid)
		g.push(frameDeoptStub, k)
	}
}

// closeDeoptStubs ends the stubs' blocks, each followed by its spill.
func (g *gen) closeDeoptStubs() {
	for _, r := range g.dx.stubs {
		g.pop()
		g.c.End()

		g.dx.inStub = true
		g.deoptSpillCode(r.b, r.v)
		g.dx.inStub = false
	}
}

// MutateDeoptStubSlots is a mutation for tests: the spill of a shared
// stub (of a function's own frame) swaps the buffer slots of two of its
// values whose references are treated alike (neither counted, both
// borrowed or both moved), so the interpreter resumes with them in each
// other's place.
var MutateDeoptStubSlots atomic.Bool

// mutatedSlots returns the buffer slot of each of exit d's n frame slots:
// k, but for MutateDeoptStubSlots in a stub.
func (g *gen) mutatedSlots(d rc.DeoptExit, n int) func(int) int {
	id := func(k int) int { return k }

	if !g.dx.inStub || !MutateDeoptStubSlots.Load() {
		return id
	}

	s := d.State
	kind := func(k int) int {
		sl := s.Slot(k)

		switch {
		case sl.Kind != mir.SlotValue || sl.V == nil:
			return -1
		case !g.mayRC(sl.V):
			return 0
		case d.Move[k]:
			return 2
		default:
			return 1
		}
	}

	for k1 := range n {
		for k2 := k1 + 1; k2 < n; k2++ {
			if kind(k1) >= 0 && kind(k1) == kind(k2) && s.Slot(k1).V != s.Slot(k2).V {
				MeasureDeoptExits.Mutated.Add(1)

				return func(k int) int {
					switch k {
					case k1:
						return k2
					case k2:
						return k1
					}

					return k
				}
			}
		}
	}

	return id
}

// stubDepth returns the br depth of the shared stub of exit r, if it has
// one.
func (g *gen) stubDepth(r exitRef) (uint32, bool) {
	k, ok := g.dx.stubOf[r]
	if !ok {
		return 0, false
	}

	return g.mustDepth(frameDeoptStub, k), true
}

// deoptCountOp lowers OpDeoptCount: in a deopt block whose count the
// shared exit takes over, it only sets the local the shared exit tests.
func (g *gen) deoptCountOp(v *mir.Value) {
	if g.dx.counted[v] {
		if !MeasureStripDeoptExits.Load() {
			g.c.I32Const(1)
			g.c.LocalSet(g.dx.count)
		}

		return
	}

	g.deoptCount(uint32(v.Aux), uint32(v.Aux>>32))
}

// sharedDeoptCount emits the shared exit's deopt count, if it has one.
func (g *gen) sharedDeoptCount() {
	if g.dx.counted == nil {
		return
	}

	g.c.LocalGet(g.dx.count)
	g.c.If(wasmenc.TypeVoid)
	g.deoptCount(uint32(g.dx.countAux), uint32(g.dx.countAux>>32))
	g.c.End()
}

// deoptCount counts a deopt: b->aot_spec_budget counts the deopts (the
// speculated code runs no budget countdown, and installing it zeroed the
// budget); the limit-th calls qjs_rt_deopt, which reverts b->aot_slot to
// the fallback code, and re-arms the budget of that code's countdown.
func (g *gen) deoptCount(rearm, limit uint32) {
	c := g.c

	if MeasureStripDeoptExits.Load() {
		return
	}

	off := g.abi.OffFuncBCAOTSpecBudget

	c.LocalGet(g.fnBytecode)
	c.LocalGet(g.fnBytecode)
	g.mem(wasmenc.OpI32Load, 2, off)
	c.I32Const(1)
	g.op(wasmenc.OpI32Add)
	c.LocalTee(g.tmpI0)
	g.mem(wasmenc.OpI32Store, 2, off)

	c.LocalGet(g.tmpI0)
	c.I32Const(int32(limit))
	g.op(wasmenc.OpI32GeU)
	c.If(wasmenc.TypeVoid)
	c.LocalGet(paramCtx)
	c.LocalGet(paramFuncObj)
	g.call(rtabi.Deopt)
	c.LocalGet(g.fnBytecode)
	c.I32Const(int32(rearm))
	g.mem(wasmenc.OpI32Store, 2, off)
	c.End()
}

// redundantGuard reports whether guard v can never fail: a CheckTag of a
// value whose type is among the checked ones.
func redundantGuard(v *mir.Value) bool {
	return v.Op == mir.OpCheckTag && v.Args[0].Type != 0 && v.Args[0].Type&^mir.TypeSet(v.Aux) == 0
}
