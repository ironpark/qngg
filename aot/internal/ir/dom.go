package ir

// DomTree is the dominator tree of a Finalize'd Func.
type DomTree struct {
	// Idom[b] is the ID of block b's immediate dominator; Idom[0] == -1.
	Idom []int
	// Children[b] lists the IDs of the blocks b immediately dominates, in
	// ascending (reverse-postorder) order.
	Children [][]int

	pre, post []int // DFS numbering of the tree for O(1) Dominates
}

// ComputeDominators builds the dominator tree of f with the iterative
// algorithm of Cooper, Harvey and Kennedy.
//
// Block b is f.Blocks[b]; edges are taken from Block.Succs. The algorithm
// runs over a reverse postorder it computes itself, so the result is
// correct even if f.Blocks is not ordered. On malformed input (which Verify
// rejects) it never panics: edges to blocks outside f.Blocks are ignored,
// and a block unreachable from the entry gets Idom -1 and is dominated only
// by itself. A nil f yields an empty tree.
func ComputeDominators(f *Func) *DomTree {
	return computeDominators(newGraph(f))
}

func computeDominators(g *graph) *DomTree {
	n := g.n
	d := &DomTree{
		Idom:     make([]int, n),
		Children: make([][]int, n),
		pre:      make([]int, n),
		post:     make([]int, n),
	}

	for i := range n {
		d.Idom[i], d.pre[i], d.post[i] = -1, -1, -1
	}

	if n == 0 {
		return d
	}

	idom := chkIdoms(g)

	for b := 1; b < n; b++ {
		if idom[b] >= 0 {
			d.Idom[b] = idom[b]
			d.Children[idom[b]] = append(d.Children[idom[b]], b)
		}
	}

	d.number()

	return d
}

// chkIdoms returns the immediate dominator of every node reachable from
// node 0 (node 0 is its own), and -1 for unreachable nodes.
func chkIdoms(g *graph) []int {
	post := g.postorder()
	order := make([]int, g.n) // postorder number; the entry has the largest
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

		// Reverse postorder, skipping the entry (the last node of post).
		for i := len(post) - 2; i >= 0; i-- {
			b := post[i]
			next := -1

			for _, p := range g.pred[b] {
				if idom[p] < 0 {
					continue // not processed yet, or unreachable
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

// Dominates reports whether block a dominates block b (every block
// dominates itself). It returns false for IDs out of range and, for a tree
// not built by ComputeDominators, for every a != b.
func (d *DomTree) Dominates(a, b int) bool {
	if d == nil || a < 0 || b < 0 || a >= len(d.Idom) || b >= len(d.Idom) {
		return false
	}

	if a == b {
		return true
	}

	if len(d.pre) != len(d.Idom) || len(d.post) != len(d.Idom) || d.pre[a] < 0 || d.pre[b] < 0 {
		return false
	}

	return d.pre[a] <= d.pre[b] && d.post[b] <= d.post[a]
}

// number assigns DFS entry and exit times over the tree for Dominates.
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
