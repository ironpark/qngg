package ir

// graph is a position-indexed view of a Func's control-flow graph, derived
// from Block.Succs. Node i is f.Blocks[i]; edges to nil blocks or to blocks
// outside f.Blocks are ignored, so building and walking a graph is safe on
// malformed input.
type graph struct {
	n    int
	succ [][]int
	pred [][]int
}

func newGraph(f *Func) *graph {
	g := &graph{}
	if f == nil {
		return g
	}

	g.n = len(f.Blocks)
	g.succ = make([][]int, g.n)
	g.pred = make([][]int, g.n)

	index := make(map[*Block]int, g.n)

	for i, b := range f.Blocks {
		if b == nil {
			continue
		}

		if _, dup := index[b]; !dup {
			index[b] = i
		}
	}

	for i, b := range f.Blocks {
		if b == nil {
			continue
		}

		for _, s := range b.Succs {
			j, ok := index[s]
			if !ok {
				continue
			}

			g.succ[i] = append(g.succ[i], j)
			g.pred[j] = append(g.pred[j], i)
		}
	}

	return g
}

// postorder returns the nodes reachable from node 0 in the postorder of a
// depth-first search that explores each node's successors from last to
// first. Reversed, it is the canonical block order of Finalize: a block is
// directly followed by the subtree of its first successor (the jump target
// or the true branch), so loop bodies precede loop exits.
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
