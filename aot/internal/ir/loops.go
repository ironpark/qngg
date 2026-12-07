package ir

import (
	"errors"
	"fmt"
	"slices"
)

// Loop is a natural loop.
type Loop struct {
	Header  int   // header block ID; dominates every block of the loop
	Blocks  []int // IDs of all blocks in the loop, header included, ascending
	Latches []int // IDs of blocks with a back edge to Header, ascending
	Parent  *Loop // innermost enclosing loop, nil for an outermost loop
	Depth   int   // 1 for outermost loops
}

// LoopForest is the loop nesting structure of a Func.
type LoopForest struct {
	Loops     []*Loop // outer loops before inner ones, then by header ID
	Innermost []*Loop // Innermost[b] is the innermost loop containing block b, or nil
}

// FindLoops finds the natural loops of f. It returns ErrIrreducible (and a
// nil forest) when some edge u→v with v.ID <= u.ID has a target v that does
// not dominate u.
//
// f must be in Finalize'd form and dom must be ComputeDominators(f); a nil
// dom is computed. All back edges to the same header form one loop (a self
// loop is a loop whose header is its own latch). Loops are sorted by
// (Depth, Header), so every loop comes after its Parent.
func FindLoops(f *Func, dom *DomTree) (*LoopForest, error) {
	if f == nil {
		return nil, errors.New("ir: FindLoops: nil function")
	}

	g := newGraph(f)
	if dom == nil {
		dom = computeDominators(g)
	}

	if len(dom.Idom) != g.n {
		return nil, fmt.Errorf("ir: FindLoops %s: dominator tree has %d blocks, function has %d",
			f.Name, len(dom.Idom), g.n)
	}

	latches, err := backEdges(g, dom)
	if err != nil {
		return nil, err
	}

	forest := &LoopForest{Innermost: make([]*Loop, g.n)}
	mark := make([]int, g.n) // mark[b] == h+1 while collecting the body of header h

	// Ascending header order visits every loop after all loops enclosing it:
	// an enclosing loop's header dominates this header, so precedes it.
	for h := range g.n {
		if len(latches[h]) == 0 {
			continue
		}

		l := &Loop{
			Header:  h,
			Blocks:  loopBody(g, dom, h, latches[h], mark),
			Latches: latches[h],
			Parent:  forest.Innermost[h],
			Depth:   1,
		}
		if l.Parent != nil {
			l.Depth = l.Parent.Depth + 1
		}

		for _, b := range l.Blocks {
			forest.Innermost[b] = l
		}

		forest.Loops = append(forest.Loops, l)
	}

	slices.SortStableFunc(forest.Loops, func(a, b *Loop) int {
		if a.Depth != b.Depth {
			return a.Depth - b.Depth
		}

		return a.Header - b.Header
	})

	return forest, nil
}

// backEdges returns, per header, the ascending list of latches, or
// ErrIrreducible when a retreating edge is not a back edge.
func backEdges(g *graph, dom *DomTree) ([][]int, error) {
	latches := make([][]int, g.n)

	for u := range g.n {
		if u != 0 && dom.Idom[u] < 0 {
			continue // unreachable (malformed input only)
		}

		for _, v := range g.succ[u] {
			if v > u {
				continue
			}

			if !dom.Dominates(v, u) {
				return nil, ErrIrreducible
			}

			if l := latches[v]; len(l) == 0 || l[len(l)-1] != u {
				latches[v] = append(latches[v], u)
			}
		}
	}

	return latches, nil
}

// loopBody returns the ascending IDs of the natural loop of header h: h and
// every block that reaches a latch without passing through h.
func loopBody(g *graph, dom *DomTree, h int, latches []int, mark []int) []int {
	stamp := h + 1
	mark[h] = stamp
	body := []int{h}
	work := slices.Clone(latches)

	for len(work) > 0 {
		b := work[len(work)-1]
		work = work[:len(work)-1]

		if mark[b] == stamp {
			continue
		}

		mark[b] = stamp
		body = append(body, b)

		for _, p := range g.pred[b] {
			if mark[p] != stamp && (p == 0 || dom.Idom[p] >= 0) {
				work = append(work, p)
			}
		}
	}

	slices.Sort(body)

	return body
}
