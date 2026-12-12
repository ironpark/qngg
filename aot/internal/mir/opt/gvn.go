package opt

import (
	"fmt"
	"github.com/ironpark/qngg/aot/internal/mir"
)

// GVN and guard elimination (plan §5 step 5, D5).
//
// GVN replaces a value by an equal one that dominates it, walking the
// dominator tree with a scoped table. Two values are equal when they have
// the same op, immediate and operands (looking through OpAssume, which
// renames a value) and, for ops that read the heap, when no op that may
// write a category they read can run between them. That last condition
// comes only from the op table (OpInfo.Reads, Writes; an op that may run
// JavaScript writes every category, one that may release objects writes
// proto_epoch): every category has a generation, bumped at each write; a
// block starts with its immediate dominator's generations at its end,
// bumped for every category written by a block on some path between the
// two (for a loop header, the loop's body). Only ops without flags,
// writes or a frame state take part, and not the borrows of heap
// locations (their validity window is the RC pass's business).
//
// Guards are branches (opt.Speculate). A block entered only through the
// true (false) edge of a branch on c knows c is true (false) until the
// end of its dominator subtree; a branch on a known condition becomes a
// jump. With CSE this removes repeated guards: a second shape check of a
// receiver whose shape no op could have changed computes the same
// ShapeOf, the same WordEq, and branches on a known condition. A known
// WordEq(s, S) also decides WordEq(s, S') for every other S'.

// GVNOptions configures GVN.
type GVNOptions struct {
	// IgnoreRunJS treats ops that may run JavaScript as writing nothing:
	// a deliberately unsound mutation for tests, which must then fail.
	IgnoreRunJS bool
	// Stats, if set, receives what GVN removed.
	Stats *GVNStats
}

// GVNStats counts what GVN did.
type GVNStats struct {
	// Values counts the values replaced by an equal dominating one;
	// Branches the branches on known conditions turned into jumps.
	Values, Branches int
}

// Add adds o to s.
func (s *GVNStats) Add(o GVNStats) {
	s.Values += o.Values
	s.Branches += o.Branches
}

const numCategories = 12

// gens are the generations of the heap categories.
type gens [numCategories]uint32

type gvnKey struct {
	op   mir.Op
	aux  int64
	rep  mir.Rep
	args [3]int
	n    int
	gen  uint64 // hash of the generations of the read categories
}

type gvn struct {
	f     *mir.Func
	o     GVNOptions
	dom   *mir.DomTree
	clock uint32
	table map[gvnKey]*mir.Value
	known map[*mir.Value]bool
	// eq[s] is the constant a known WordEq(s, S) gave s.
	eq      map[*mir.Value]int64
	exit    []gens
	kill    []mir.Effects
	writes  []mir.Effects
	removed []*mir.Value
}

// GVN runs value numbering and guard elimination on a Finalize'd f,
// then Finalizes it and removes the values left unused (DCE).
func GVN(f *mir.Func, o GVNOptions) error {
	if o.Stats == nil {
		o.Stats = &GVNStats{}
	}

	removeTrivialPhis(f)

	g := &gvn{
		f:     f,
		o:     o,
		dom:   mir.ComputeDominators(f),
		table: map[gvnKey]*mir.Value{},
		known: map[*mir.Value]bool{},
		eq:    map[*mir.Value]int64{},
		exit:  make([]gens, len(f.Blocks)),
	}

	g.summarize()
	g.walk(0, gens{})

	for _, v := range g.removed {
		if err := f.RemoveValue(v); err != nil {
			return fmt.Errorf("gvn: %w", err)
		}
	}

	if err := mir.Finalize(f); err != nil {
		return fmt.Errorf("gvn: %w", err)
	}

	removeTrivialPhis(f)
	mergeBlocks(f)

	if err := mir.Finalize(f); err != nil {
		return fmt.Errorf("gvn: %w", err)
	}

	return DCE(f)
}

// writesOf is what v may write for GVN.
func (g *gvn) writesOf(v *mir.Value) mir.Effects {
	in := v.Info()
	if g.o.IgnoreRunJS && in.Flags&mir.FMayRunJS != 0 {
		return 0
	}

	// A generic operator on numbers runs no JavaScript and writes nothing
	// (inline_check.go: what inlined bodies may hold).
	if numericSafe(v) {
		return 0
	}

	return in.Writes
}

// summarize computes each block's writes and the writes on the paths
// from its immediate dominator to it.
func (g *gvn) summarize() {
	n := len(g.f.Blocks)
	g.writes = make([]mir.Effects, n)
	g.kill = make([]mir.Effects, n)

	for i, b := range g.f.Blocks {
		for _, v := range b.Insts {
			g.writes[i] |= g.writesOf(v)
		}
	}

	seen := make([]int, n)
	for i := range seen {
		seen[i] = -1
	}

	for i, b := range g.f.Blocks {
		idom := g.dom.Idom[i]
		if idom < 0 || (len(b.Preds) == 1 && b.Preds[0].ID == idom) {
			continue
		}

		// The blocks that reach b without passing through idom.
		var k mir.Effects

		stack := make([]int, 0, len(b.Preds))
		for _, p := range b.Preds {
			stack = append(stack, p.ID)
		}

		for len(stack) > 0 {
			x := stack[len(stack)-1]
			stack = stack[:len(stack)-1]

			if x == idom || seen[x] == i {
				continue
			}

			seen[x] = i
			k |= g.writes[x]

			for _, p := range g.f.Blocks[x].Preds {
				stack = append(stack, p.ID)
			}
		}

		g.kill[i] = k
	}
}

func (g *gvn) bump(gs *gens, e mir.Effects) {
	for c := range numCategories {
		if e&(1<<c) != 0 {
			g.clock++
			gs[c] = g.clock
		}
	}
}

// numberable reports whether v takes part in GVN.
func numberable(v *mir.Value) bool {
	in := v.Info()

	switch {
	case v.Op == mir.OpPhi, v.Op == mir.OpProj, v.State != nil:
		return false
	case in.Flags != 0 || in.Writes != 0 || in.ResOwn == mir.ResBorrowHeap:
		return false
	case in.Args == mir.Variadic || len(v.Args) > 3:
		return false
	default:
		return true
	}
}

// canon looks through the renamings of a value.
func canon(v *mir.Value) *mir.Value {
	for v.Op == mir.OpAssume {
		v = v.Args[0]
	}

	return v
}

func (g *gvn) keyOf(v *mir.Value, gs *gens) gvnKey {
	k := gvnKey{op: v.Op, aux: v.Aux, rep: v.Rep, n: len(v.Args)}

	for i, a := range v.Args {
		k.args[i] = canon(a).ID
	}

	if r := v.Info().Reads; r != 0 {
		h := uint64(14695981039346656037)

		for c := range numCategories {
			if r&(1<<c) != 0 {
				h = (h ^ uint64(gs[c])) * 1099511628211
			}
		}

		k.gen = h
	}

	return k
}

// walk numbers block bi and its dominator subtree, with gs the
// generations at the end of its immediate dominator.
func (g *gvn) walk(bi int, gs gens) {
	b := g.f.Blocks[bi]

	g.bump(&gs, g.kill[bi])

	var (
		keys  []gvnKey
		facts []*mir.Value
		eqs   []*mir.Value
	)

	if len(b.Preds) == 1 {
		p := b.Preds[0]
		if p.Term.Kind == mir.TermBranch && p.Succs[0] != p.Succs[1] {
			c := p.Term.Args[0]
			if _, ok := g.known[c]; !ok {
				val := p.Succs[0] == b
				g.known[c] = val
				facts = append(facts, c)

				if val && c.Op == mir.OpWordEq {
					s := canon(c.Args[0])
					if _, ok := g.eq[s]; !ok {
						g.eq[s] = c.Aux
						eqs = append(eqs, s)
					}
				}
			}
		}
	}

	for _, v := range b.Insts {
		if numberable(v) {
			k := g.keyOf(v, &gs)
			if w, ok := g.table[k]; ok && w != v {
				v.ReplaceAllUsesWith(w)
				g.removed = append(g.removed, v)
				g.o.Stats.Values++

				continue
			}

			g.table[k] = v
			keys = append(keys, k)
		}

		g.bump(&gs, g.writesOf(v))
	}

	g.exit[bi] = gs
	g.foldBranch(b)

	for _, c := range g.dom.Children[bi] {
		g.walk(c, gs)
	}

	for _, k := range keys {
		delete(g.table, k)
	}

	for _, c := range facts {
		delete(g.known, c)
	}

	for _, s := range eqs {
		delete(g.eq, s)
	}
}

// foldBranch turns b's branch on a known condition into a jump.
func (g *gvn) foldBranch(b *mir.Block) {
	if b.Term.Kind != mir.TermBranch {
		return
	}

	c := b.Term.Args[0]

	val, ok := g.known[c]
	if !ok && c.Op == mir.OpWordEq {
		var s int64

		if s, ok = g.eq[canon(c.Args[0])]; ok {
			val = s == c.Aux
		}
	}

	if !ok {
		return
	}

	dead := 1
	if !val {
		dead = 0
	}

	if b.Succs[0] != b.Succs[1] {
		removeSucc(b, dead)
	} else {
		removeSucc(b, 1)
	}

	b.SetTerm(mir.Term{Kind: mir.TermJump, PC: b.Term.PC, Site: -1})

	g.o.Stats.Branches++
}

// removeTrivialPhis replaces each phi whose operands are all one value
// (or the phi itself) by that value.
func removeTrivialPhis(f *mir.Func) {
	for changed := true; changed; {
		changed = false

		for _, b := range f.Blocks {
			for _, phi := range append([]*mir.Value(nil), b.Phis...) {
				var same *mir.Value

				trivial := true

				for _, a := range phi.Args {
					if a == phi || a == same {
						continue
					}

					if same != nil {
						trivial = false

						break
					}

					same = a
				}

				if !trivial || same == nil || same.Rep != phi.Rep {
					continue
				}

				phi.ReplaceAllUsesWith(same)
				_ = f.RemoveValue(phi)
				changed = true
			}
		}
	}
}

// mergeBlocks appends to a block ending in a jump the block it jumps to
// when it is that block's only predecessor. Landing pads and the entry
// block keep their shape (the code generator lowers them specially).
func mergeBlocks(f *mir.Func) {
	merged := map[*mir.Block]bool{}

	for _, b := range f.Blocks {
		if merged[b] || b == f.Blocks[0] || len(b.Insts) > 0 && b.Insts[0].Op == mir.OpCatch {
			continue
		}

		for b.Term.Kind == mir.TermJump {
			s := b.Succs[0]
			if s == b || len(s.Preds) != 1 || len(s.Phis) > 0 || s == f.Blocks[0] ||
				len(s.Insts) > 0 && s.Insts[0].Op == mir.OpCatch {
				break
			}

			for _, v := range s.Insts {
				v.Block = b
			}

			b.Insts = append(b.Insts, s.Insts...)
			s.Insts = nil

			t := s.Term
			s.SetTerm(mir.Term{})
			b.SetTerm(t)

			b.Succs = s.Succs
			s.Succs, s.Preds = nil, nil

			for _, x := range b.Succs {
				replacePred(x, s, b)
			}

			merged[s] = true
		}
	}

	if len(merged) == 0 {
		return
	}

	kept := f.Blocks[:0]

	for _, b := range f.Blocks {
		if !merged[b] {
			kept = append(kept, b)
		}
	}

	clear(f.Blocks[len(kept):])
	f.Blocks = kept
}

// DCE removes the values without uses whose op has no effect, flag or
// frame state (pure ops and plain reads), repeating until nothing changes.
func DCE(f *mir.Func) error {
	for changed := true; changed; {
		changed = false

		for _, b := range f.Blocks {
			for _, v := range append(append([]*mir.Value(nil), b.Phis...), b.Insts...) {
				if v.NumUses() > 0 || v.State != nil || !removable(v) {
					continue
				}

				if err := f.RemoveValue(v); err != nil {
					return fmt.Errorf("dce: %w", err)
				}

				changed = true
			}
		}
	}

	return nil
}

func removable(v *mir.Value) bool {
	switch v.Op {
	case mir.OpParam, mir.OpThis, mir.OpNewTarget, mir.OpFuncObj, mir.OpArgCount:
		return false
	}

	in := v.Info()

	return in.Flags == 0 && in.Writes == 0
}
