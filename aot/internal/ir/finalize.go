package ir

import (
	"errors"
	"fmt"
	"slices"
)

// Finalize puts a function built by a front end into canonical form:
// recomputes every block's Succs from its Term; drops blocks unreachable
// from the entry (removing their entries from the Preds of reachable
// blocks and the matching phi operands); orders Blocks in reverse postorder
// with the entry first; renumbers Block.ID and Value.ID densely and sets
// NumValues. The relative order of each block's remaining Preds is kept.
// It returns an error (never panics) if a terminator is malformed.
//
// Input conventions:
//
//   - f.Blocks[0] is the entry block. The other blocks may be in any order
//     and may include blocks that are unreachable from the entry; those are
//     dropped without being inspected.
//   - Jump and branch targets are the block's Succs as set by the front
//     end: TermJump needs exactly one successor, TermBranch exactly two
//     distinct ones (Succs[0] is the true target). TermReturn, TermTailCall
//     and TermBail have no successors; whatever Succs they hold is cleared.
//     Every target must be a block of f.Blocks.
//   - Preds is the front end's predecessor list; phi operands are positional
//     over it. An entry is kept only when it is a reachable block whose
//     (recomputed) successors include this block; every other entry is
//     removed together with the matching operand of each phi. Every edge
//     between reachable blocks must be listed exactly once, nil entries are
//     not allowed, and each phi must have one operand per original Preds
//     entry. The entry block must not keep any predecessor.
//   - Value.Block is set to the block whose Phis or Insts hold the value.
//     A value may be listed in only one reachable block.
//
// Reverse postorder is that of a depth-first search exploring successors
// from last to first, so each block is directly followed by the subtree of
// its first successor. On error f is left unchanged. Finalize is
// idempotent.
func Finalize(f *Func) error {
	if f == nil {
		return errors.New("ir: finalize: nil function")
	}

	fz := &finalizer{f: f}
	if err := fz.check(); err != nil {
		return err
	}

	fz.apply()

	return nil
}

// finalizer holds the state of one Finalize call. check validates without
// mutating anything; apply then cannot fail.
type finalizer struct {
	f         *Func
	index     map[*Block]int // position of each block in f.Blocks
	reachable []bool         // by position
}

func (fz *finalizer) errorf(format string, args ...any) error {
	return fmt.Errorf("ir: finalize %s: %s", fz.f.Name, fmt.Sprintf(format, args...))
}

func (fz *finalizer) name(b *Block) string {
	return fmt.Sprintf("block b%d (Blocks[%d])", b.ID, fz.index[b])
}

func (fz *finalizer) check() error {
	f := fz.f
	if len(f.Blocks) == 0 {
		return fz.errorf("function has no blocks")
	}

	fz.index = make(map[*Block]int, len(f.Blocks))

	for i, b := range f.Blocks {
		if b == nil {
			return fz.errorf("Blocks[%d] is nil", i)
		}

		if j, dup := fz.index[b]; dup {
			return fz.errorf("Blocks[%d] and Blocks[%d] are the same block", j, i)
		}

		fz.index[b] = i
	}

	if err := fz.walk(); err != nil {
		return err
	}

	for i, b := range f.Blocks {
		if !fz.reachable[i] {
			continue
		}

		if err := fz.checkBlock(b, i == 0); err != nil {
			return err
		}
	}

	return fz.checkValues()
}

// targets returns the successors b's terminator transfers control to.
func (fz *finalizer) targets(b *Block) ([]*Block, error) {
	var want int

	switch b.Term.Kind {
	case TermJump:
		want = 1
	case TermBranch:
		want = 2
	case TermReturn, TermTailCall, TermBail:
		return nil, nil
	case TermInvalid:
		return nil, fz.errorf("%s has no terminator", fz.name(b))
	default:
		return nil, fz.errorf("%s has unknown terminator kind %d", fz.name(b), b.Term.Kind)
	}

	if len(b.Succs) != want {
		return nil, fz.errorf("%s: %s terminator has %d successors, want %d",
			fz.name(b), termName(b.Term.Kind), len(b.Succs), want)
	}

	for k, s := range b.Succs {
		if s == nil {
			return nil, fz.errorf("%s: successor %d is nil", fz.name(b), k)
		}

		if _, ok := fz.index[s]; !ok {
			return nil, fz.errorf("%s: successor %d (b%d) is not in Blocks", fz.name(b), k, s.ID)
		}
	}

	if want == 2 && b.Succs[0] == b.Succs[1] {
		return nil, fz.errorf("%s: both branch targets are %s", fz.name(b), fz.name(b.Succs[0]))
	}

	return b.Succs, nil
}

// walk marks the blocks reachable from the entry, validating the
// terminator of every block it reaches.
func (fz *finalizer) walk() error {
	fz.reachable = make([]bool, len(fz.f.Blocks))
	fz.reachable[0] = true
	work := []*Block{fz.f.Blocks[0]}

	for len(work) > 0 {
		b := work[len(work)-1]
		work = work[:len(work)-1]

		succs, err := fz.targets(b)
		if err != nil {
			return err
		}

		for _, s := range succs {
			if i := fz.index[s]; !fz.reachable[i] {
				fz.reachable[i] = true

				work = append(work, s)
			}
		}
	}

	return nil
}

// keeps reports whether the Preds entry p of block b survives: p is a
// reachable block with an edge to b. Only valid after walk succeeded.
func (fz *finalizer) keeps(p, b *Block) bool {
	i, ok := fz.index[p]
	if !ok || !fz.reachable[i] || !hasTarget(p, b) {
		return false
	}

	return true
}

// hasTarget reports whether p's terminator transfers control to b.
func hasTarget(p, b *Block) bool {
	if p.Term.Kind != TermJump && p.Term.Kind != TermBranch {
		return false
	}

	return slices.Contains(p.Succs, b)
}

func (fz *finalizer) checkBlock(b *Block, entry bool) error {
	kept := make(map[*Block]bool, len(b.Preds))

	for k, p := range b.Preds {
		if p == nil {
			return fz.errorf("%s: Preds[%d] is nil", fz.name(b), k)
		}

		if !fz.keeps(p, b) {
			continue
		}

		if entry {
			return fz.errorf("the entry %s has a reachable predecessor %s", fz.name(b), fz.name(p))
		}

		if kept[p] {
			return fz.errorf("%s lists predecessor %s twice", fz.name(b), fz.name(p))
		}

		kept[p] = true
	}

	for k, phi := range b.Phis {
		if phi == nil {
			return fz.errorf("%s: Phis[%d] is nil", fz.name(b), k)
		}

		if len(phi.Args) != len(b.Preds) {
			return fz.errorf("%s: phi v%d has %d operands for %d predecessors",
				fz.name(b), phi.ID, len(phi.Args), len(b.Preds))
		}
	}

	for k, v := range b.Insts {
		if v == nil {
			return fz.errorf("%s: Insts[%d] is nil", fz.name(b), k)
		}
	}

	succs, err := fz.targets(b)
	if err != nil {
		return err
	}

	for _, s := range succs {
		if !containsBlock(s.Preds, b) {
			return fz.errorf("edge %s -> %s is missing from the target's Preds", fz.name(b), fz.name(s))
		}
	}

	return nil
}

func containsBlock(list []*Block, b *Block) bool {
	return slices.Contains(list, b)
}

// checkValues rejects a value listed more than once in reachable blocks.
func (fz *finalizer) checkValues() error {
	seen := make(map[*Value]*Block)

	for i, b := range fz.f.Blocks {
		if !fz.reachable[i] {
			continue
		}

		for _, list := range [2][]*Value{b.Phis, b.Insts} {
			for _, v := range list {
				if prev, dup := seen[v]; dup {
					return fz.errorf("value v%d is listed in both %s and %s", v.ID, fz.name(prev), fz.name(b))
				}

				seen[v] = b
			}
		}
	}

	return nil
}

func (fz *finalizer) apply() {
	f := fz.f

	for i, b := range f.Blocks {
		if !fz.reachable[i] {
			continue
		}

		fz.prune(b)

		if b.Term.Kind != TermJump && b.Term.Kind != TermBranch {
			b.Succs = nil
		}
	}

	post := newGraph(f).postorder()
	blocks := make([]*Block, len(post))

	for i, node := range post {
		blocks[len(post)-1-i] = f.Blocks[node]
	}

	f.Blocks = blocks
	id := 0

	for bi, b := range blocks {
		b.ID = bi

		for _, list := range [2][]*Value{b.Phis, b.Insts} {
			for _, v := range list {
				v.ID = id
				v.Block = b
				id++
			}
		}
	}

	f.NumValues = id
}

// prune removes the Preds entries of b that do not survive, and the
// matching phi operands.
func (fz *finalizer) prune(b *Block) {
	keep := make([]bool, len(b.Preds))
	all := true

	for k, p := range b.Preds {
		keep[k] = fz.keeps(p, b)
		all = all && keep[k]
	}

	if all {
		return
	}

	preds := make([]*Block, 0, len(b.Preds))

	for k, p := range b.Preds {
		if keep[k] {
			preds = append(preds, p)
		}
	}

	b.Preds = preds

	for _, phi := range b.Phis {
		args := make([]*Value, 0, len(preds))

		for k, a := range phi.Args {
			if keep[k] {
				args = append(args, a)
			}
		}

		phi.Args = args
	}
}
