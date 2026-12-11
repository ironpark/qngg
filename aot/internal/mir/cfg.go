package mir

import (
	"errors"
	"slices"
)

// graph is a position-indexed view of a Func's control-flow graph, derived
// from Block.Succs (generalized from ir/cfg.go). Node i is f.Blocks[i];
// edges to blocks outside f.Blocks are ignored, so building and walking a
// graph is safe on malformed input.
type graph struct {
	n    int
	succ [][]int
	pred [][]int
}

func newGraph(f *Func) *graph {
	g := &graph{n: len(f.Blocks)}
	g.succ = make([][]int, g.n)
	g.pred = make([][]int, g.n)

	index := make(map[*Block]int, g.n)

	for i, b := range f.Blocks {
		if _, dup := index[b]; b != nil && !dup {
			index[b] = i
		}
	}

	for i, b := range f.Blocks {
		if b == nil {
			continue
		}

		for _, s := range b.Succs {
			if j, ok := index[s]; ok {
				g.succ[i] = append(g.succ[i], j)
				g.pred[j] = append(g.pred[j], i)
			}
		}
	}

	return g
}

// postorder returns the nodes reachable from node 0 in the postorder of a
// depth-first search exploring each node's successors from last to first.
// Reversed, it is the canonical block order: a block is directly followed
// by the subtree of its first successor.
func (g *graph) postorder() []int {
	if g.n == 0 {
		return nil
	}

	type frame struct{ node, next int }

	visited := make([]bool, g.n)
	visited[0] = true
	stack := []frame{{node: 0, next: len(g.succ[0]) - 1}}
	post := make([]int, 0, g.n)

	for len(stack) > 0 {
		top := &stack[len(stack)-1]
		if top.next < 0 {
			post = append(post, top.node)
			stack = stack[:len(stack)-1]

			continue
		}

		s := g.succ[top.node][top.next]
		top.next--

		if !visited[s] {
			visited[s] = true
			stack = append(stack, frame{node: s, next: len(g.succ[s]) - 1})
		}
	}

	return post
}

// DomTree is the dominator tree of a function.
type DomTree struct {
	// Idom[b] is the immediate dominator of block b (by position in
	// Func.Blocks); Idom[0] == -1, and -1 for unreachable blocks.
	Idom []int
	// Children[b] lists the blocks b immediately dominates, ascending.
	Children [][]int

	pre, post []int
}

// ComputeDominators builds the dominator tree of f (Cooper, Harvey and
// Kennedy). It never panics on malformed input.
func ComputeDominators(f *Func) *DomTree {
	g := newGraph(f)
	d := &DomTree{
		Idom:     make([]int, g.n),
		Children: make([][]int, g.n),
		pre:      make([]int, g.n),
		post:     make([]int, g.n),
	}

	for i := range g.n {
		d.Idom[i], d.pre[i], d.post[i] = -1, -1, -1
	}

	if g.n == 0 {
		return d
	}

	idom := chkIdoms(g)

	for b := 1; b < g.n; b++ {
		if idom[b] >= 0 {
			d.Idom[b] = idom[b]
			d.Children[idom[b]] = append(d.Children[idom[b]], b)
		}
	}

	d.number()

	return d
}

func chkIdoms(g *graph) []int {
	post := g.postorder()
	order := make([]int, g.n)
	idom := make([]int, g.n)

	for i := range g.n {
		order[i], idom[i] = -1, -1
	}

	for i, b := range post {
		order[b] = i
	}

	idom[0] = 0

	intersect := func(a, b int) int {
		for a != b {
			for order[a] < order[b] {
				a = idom[a]
			}

			for order[b] < order[a] {
				b = idom[b]
			}
		}

		return a
	}

	for changed := true; changed; {
		changed = false

		for i := len(post) - 2; i >= 0; i-- {
			b := post[i]
			next := -1

			for _, p := range g.pred[b] {
				if idom[p] < 0 {
					continue
				}

				if next < 0 {
					next = p
				} else {
					next = intersect(p, next)
				}
			}

			if next != idom[b] {
				idom[b] = next
				changed = true
			}
		}
	}

	return idom
}

// Dominates reports whether block a dominates block b (positions).
func (d *DomTree) Dominates(a, b int) bool {
	if d == nil || a < 0 || b < 0 || a >= len(d.Idom) || b >= len(d.Idom) {
		return false
	}

	if a == b {
		return true
	}

	if d.pre[a] < 0 || d.pre[b] < 0 {
		return false
	}

	return d.pre[a] <= d.pre[b] && d.post[b] <= d.post[a]
}

func (d *DomTree) number() {
	type frame struct{ node, next int }

	clock := 0
	d.pre[0] = clock
	clock++
	stack := []frame{{node: 0}}

	for len(stack) > 0 {
		top := &stack[len(stack)-1]
		if top.next == len(d.Children[top.node]) {
			d.post[top.node] = clock
			clock++
			stack = stack[:len(stack)-1]

			continue
		}

		c := d.Children[top.node][top.next]
		top.next++
		d.pre[c] = clock
		clock++

		stack = append(stack, frame{node: c})
	}
}

// ErrIrreducible is returned by FindLoops for an irreducible CFG.
var ErrIrreducible = errors.New("mir: irreducible control flow")

// Loop is a natural loop.
type Loop struct {
	Header  int   // header block position; dominates the loop
	Blocks  []int // the loop's blocks, header included, ascending
	Latches []int // blocks with a back edge to Header, ascending
	Parent  *Loop
	Depth   int // 1 for outermost loops
}

// LoopForest is the loop nesting of a function.
type LoopForest struct {
	Loops     []*Loop // by (Depth, Header)
	Innermost []*Loop // per block, nil outside loops
}

// FindLoops finds the natural loops of a Finalize'd f (blocks in reverse
// postorder). It returns ErrIrreducible when a retreating edge u->v
// (v <= u) has a target that does not dominate u. dom may be nil.
func FindLoops(f *Func, dom *DomTree) (*LoopForest, error) {
	g := newGraph(f)
	if dom == nil {
		dom = ComputeDominators(f)
	}

	latches := make([][]int, g.n)

	for u := range g.n {
		if u != 0 && dom.Idom[u] < 0 {
			continue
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

	forest := &LoopForest{Innermost: make([]*Loop, g.n)}
	mark := make([]int, g.n)

	for h := range g.n {
		if len(latches[h]) == 0 {
			continue
		}

		l := &Loop{Header: h, Blocks: loopBody(g, dom, h, latches[h], mark), Latches: latches[h],
			Parent: forest.Innermost[h], Depth: 1}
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
