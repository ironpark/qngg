package ir_test

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/qngg/aot/internal/ir"
)

// randomCFG returns the successor lists of a random graph of n nodes. Node
// 0 is the entry and has no incoming edges; a node has 0 (return), 1
// (jump) or 2 distinct (branch) successors. Some nodes may be unreachable.
func randomCFG(rng *rand.Rand, n int) [][]int {
	succ := make([][]int, n)

	for u := range n {
		k := rng.IntN(6)

		switch {
		case n < 2 || k == 0:
		case k <= 2 || n < 3:
			succ[u] = []int{1 + rng.IntN(n-1)}
		default:
			a := 1 + rng.IntN(n-1)
			b := 1 + rng.IntN(n-2)

			if b >= a {
				b++
			}

			succ[u] = []int{a, b}
		}
	}

	return succ
}

// cfgFunc builds a function with the given successor lists, its blocks in
// the given order of nodes (order[0] must be 0). The entry holds a single
// constbool used by every branch; blocks hold no other values. Preds are
// listed in order of the source's position. Block IDs are positions.
func cfgFunc(succ [][]int, order []int) (*ir.Func, []*ir.Block) {
	f := &ir.Func{Name: "cfg", Result: ir.Undef}
	blocks := make([]*ir.Block, len(succ))

	for pos, node := range order {
		blocks[node] = &ir.Block{ID: pos}
		f.Blocks = append(f.Blocks, blocks[node])
	}

	cond := &ir.Value{Op: ir.OpConstBool, Type: ir.Bool, Block: blocks[0], Aux: 1}
	blocks[0].Insts = []*ir.Value{cond}
	f.NumValues = 1

	for _, node := range order {
		b := blocks[node]

		switch len(succ[node]) {
		case 0:
			b.Term = ir.Term{Kind: ir.TermReturn}
		case 1:
			b.Term = ir.Term{Kind: ir.TermJump}
		default:
			b.Term = ir.Term{Kind: ir.TermBranch, Cond: cond}
		}

		for _, s := range succ[node] {
			b.Succs = append(b.Succs, blocks[s])
			blocks[s].Preds = append(blocks[s].Preds, b)
		}
	}

	return f, blocks
}

// graphOf returns the successor lists of f by block ID.
func graphOf(f *ir.Func) [][]int {
	succ := make([][]int, len(f.Blocks))

	for i, b := range f.Blocks {
		for _, s := range b.Succs {
			succ[i] = append(succ[i], s.ID)
		}
	}

	return succ
}

// reachableAvoiding returns the nodes reachable from 0 without entering
// avoid (-1 for none).
func reachableAvoiding(succ [][]int, avoid int) []bool {
	seen := make([]bool, len(succ))
	if avoid == 0 {
		return seen
	}

	seen[0] = true

	for work := []int{0}; len(work) > 0; {
		u := work[len(work)-1]
		work = work[:len(work)-1]

		for _, v := range succ[u] {
			if v != avoid && !seen[v] {
				seen[v] = true
				work = append(work, v)
			}
		}
	}

	return seen
}

// bruteDominates[a][b]: every path from the entry to b passes a.
func bruteDominates(succ [][]int) [][]bool {
	n := len(succ)
	reach := reachableAvoiding(succ, -1)
	dom := make([][]bool, n)

	for a := range n {
		dom[a] = make([]bool, n)
		without := reachableAvoiding(succ, a)

		for b := range n {
			dom[a][b] = reach[a] && reach[b] && (a == b || !without[b])
		}
	}

	return dom
}

// reducible reports whether the reachable part of the graph reduces to a
// single node under the T1 (remove a self loop) and T2 (merge a node with a
// unique predecessor into it) transformations: the classic definition,
// independent of dominators and DFS orders.
func reducible(succ [][]int) bool {
	reach := reachableAvoiding(succ, -1)
	out := map[int]map[int]bool{}
	in := map[int]map[int]bool{}

	for u := range succ {
		if reach[u] {
			out[u], in[u] = map[int]bool{}, map[int]bool{}
		}
	}

	for u := range out {
		for _, v := range succ[u] {
			out[u][v], in[v][u] = true, true
		}
	}

	for changed := true; changed; {
		changed = false

		for x := range out {
			delete(out[x], x) // T1
			delete(in[x], x)

			if x == 0 || len(in[x]) != 1 {
				continue
			}

			var p int
			for p = range in[x] {
			}

			for s := range out[x] { // T2: p takes over x's edges
				delete(in[s], x)
				out[p][s], in[s][p] = true, true
			}

			delete(out[p], x)
			delete(out, x)
			delete(in, x)

			changed = true
		}
	}

	return len(out) == 1
}

// allRPOs returns every reverse postorder of a depth-first search from node
// 0, over all choices of successor order, as keys of orderKey.
func allRPOs(succ [][]int) map[string]bool {
	var branches []int

	for u, s := range succ {
		if len(s) == 2 {
			branches = append(branches, u)
		}
	}

	set := map[string]bool{}

	for mask := range 1 << len(branches) {
		flip := make([]bool, len(succ))
		for i, u := range branches {
			flip[u] = mask&(1<<i) != 0
		}

		seen := make([]bool, len(succ))

		var post []int

		var dfs func(u int)
		dfs = func(u int) {
			seen[u] = true
			s := slices.Clone(succ[u])

			if flip[u] {
				slices.Reverse(s)
			}

			for _, v := range s {
				if !seen[v] {
					dfs(v)
				}
			}

			post = append(post, u)
		}
		dfs(0)
		slices.Reverse(post)
		set[orderKey(post)] = true
	}

	return set
}

func orderKey(order []int) string {
	return strings.Trim(fmt.Sprint(order), "[]")
}

// permutations calls fn with every permutation of xs (xs is reused).
func permutations(xs []int, fn func([]int)) {
	var rec func(k int)
	rec = func(k int) {
		if k == len(xs) {
			fn(xs)

			return
		}

		for i := k; i < len(xs); i++ {
			xs[k], xs[i] = xs[i], xs[k]
			rec(k + 1)
			xs[k], xs[i] = xs[i], xs[k]
		}
	}
	rec(0)
}

// TestVerifyOrderExhaustive checks Verify's reverse-postorder check against
// brute force: on small random graphs, every block order (entry first) is
// accepted iff some depth-first search produces it.
func TestVerifyOrderExhaustive(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewPCG(1, 2))
	graphs, accepted, rejected := 0, 0, 0

	for graphs < 400 {
		n := 2 + rng.IntN(5)
		succ := randomCFG(rng, n)

		if slices.Contains(reachableAvoiding(succ, -1), false) {
			continue
		}

		graphs++
		rpos := allRPOs(succ)
		rest := make([]int, n-1)

		for i := range rest {
			rest[i] = i + 1
		}

		permutations(rest, func(p []int) {
			order := append([]int{0}, p...)
			f, _ := cfgFunc(succ, order)
			err := ir.Verify(f, nil)

			if want := rpos[orderKey(order)]; (err == nil) != want {
				t.Fatalf("graph %v, order %v: Verify = %v, want ok=%v", succ, order, err, want)
			}

			if err == nil {
				accepted++
			} else {
				rejected++

				if !strings.Contains(err.Error(), "reverse postorder") {
					t.Fatalf("graph %v, order %v: unexpected error %v", succ, order, err)
				}
			}
		})
	}

	if accepted == 0 || rejected == 0 {
		t.Fatalf("vacuous: %d accepted, %d rejected", accepted, rejected)
	}
}

// TestFinalizeRandom finalizes random graphs in random block order (with
// unreachable blocks) and checks the result against brute force.
func TestFinalizeRandom(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewPCG(3, 4))

	for range 3000 {
		n := 1 + rng.IntN(12)
		succ := randomCFG(rng, n)
		order := identity(n)
		rng.Shuffle(n-1, func(i, j int) { order[1+i], order[1+j] = order[1+j], order[1+i] })

		f, blocks := cfgFunc(succ, order)
		tagPhis(f, blocks)

		if err := ir.Finalize(f); err != nil {
			t.Fatalf("graph %v: Finalize: %v", succ, err)
		}

		mustVerify(t, f, nil)

		reach := reachableAvoiding(succ, -1)
		live := 0

		for node, b := range blocks {
			if !reach[node] {
				continue
			}

			live++

			if b.ID < 0 || b.ID >= len(f.Blocks) || f.Blocks[b.ID] != b {
				t.Fatalf("graph %v: reachable node %d lost", succ, node)
			}

			checkPhiTags(t, b, blocks)
		}

		if live != len(f.Blocks) {
			t.Fatalf("graph %v: %d blocks after Finalize, %d reachable", succ, len(f.Blocks), live)
		}
	}
}

// tagPhis gives every block with predecessors a phi whose operand k is a
// constant (in the entry) holding the node number of Preds[k].
func tagPhis(f *ir.Func, blocks []*ir.Block) {
	entry := blocks[0]
	consts := map[*ir.Block]*ir.Value{}

	for node, b := range blocks {
		c := &ir.Value{Op: ir.OpConstNum, Type: ir.Number, Num: float64(node), Block: entry}
		entry.Insts = append(entry.Insts, c)
		consts[b] = c
	}

	for _, b := range blocks {
		if len(b.Preds) == 0 {
			continue
		}

		phi := &ir.Value{Op: ir.OpPhi, Type: ir.Number, Block: b}
		for _, p := range b.Preds {
			phi.Args = append(phi.Args, consts[p])
		}

		b.Phis = append(b.Phis, phi)
	}

	f.NumValues = 0 // Finalize recomputes it
}

func checkPhiTags(t *testing.T, b *ir.Block, blocks []*ir.Block) {
	t.Helper()

	if len(b.Phis) == 0 {
		if len(b.Preds) != 0 {
			t.Fatalf("b%d has predecessors but lost its phi", b.ID)
		}

		return
	}

	phi := b.Phis[0]
	if len(phi.Args) != len(b.Preds) {
		t.Fatalf("b%d: phi has %d operands for %d preds", b.ID, len(phi.Args), len(b.Preds))
	}

	for k, p := range b.Preds {
		if blocks[int(phi.Args[k].Num)] != p {
			t.Fatalf("b%d: phi operand %d belongs to node %v, Preds[%d] is b%d", b.ID, k, phi.Args[k].Num, k, p.ID)
		}
	}
}

// TestDominatorsRandom compares ComputeDominators with brute force.
func TestDominatorsRandom(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewPCG(5, 6))

	for range 3000 {
		n := 1 + rng.IntN(14)
		f, _ := cfgFunc(randomCFG(rng, n), identity(n))
		mustFinalize(t, f)

		succ := graphOf(f)
		want := bruteDominates(succ)
		d := ir.ComputeDominators(f)

		for a := range succ {
			for b := range succ {
				if got := d.Dominates(a, b); got != want[a][b] {
					t.Fatalf("graph %v: Dominates(%d, %d) = %v, want %v", succ, a, b, got, want[a][b])
				}
			}
		}

		checkIdoms(t, succ, d, want)
	}
}

// checkIdoms checks that Idom[b] is the strict dominator of b that every
// other strict dominator of b dominates, and that Children mirrors Idom.
func checkIdoms(t *testing.T, succ [][]int, d *ir.DomTree, dom [][]bool) {
	t.Helper()

	if d.Idom[0] != -1 {
		t.Fatalf("graph %v: Idom[0] = %d", succ, d.Idom[0])
	}

	for b := 1; b < len(succ); b++ {
		id := d.Idom[b]
		if id < 0 || id == b || !dom[id][b] {
			t.Fatalf("graph %v: Idom[%d] = %d is not a strict dominator", succ, b, id)
		}

		for a := range succ {
			if a != b && dom[a][b] && !dom[a][id] {
				t.Fatalf("graph %v: Idom[%d] = %d, but %d is a closer dominator", succ, b, id, a)
			}
		}

		if !slices.Contains(d.Children[id], b) {
			t.Fatalf("graph %v: Children[%d] = %v lacks %d", succ, id, d.Children[id], b)
		}
	}

	for a, cs := range d.Children {
		if !slices.IsSorted(cs) {
			t.Fatalf("graph %v: Children[%d] = %v not sorted", succ, a, cs)
		}

		for _, c := range cs {
			if d.Idom[c] != a {
				t.Fatalf("graph %v: Children[%d] contains %d, whose Idom is %d", succ, a, c, d.Idom[c])
			}
		}
	}
}

func identity(n int) []int {
	order := make([]int, n)
	for i := range order {
		order[i] = i
	}

	return order
}

// TestFindLoopsRandom compares FindLoops with T1/T2 reducibility and with
// natural loops computed by brute force.
func TestFindLoopsRandom(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewPCG(7, 8))
	irreducibles, loops := 0, 0

	for range 4000 {
		n := 1 + rng.IntN(12)
		f, _ := cfgFunc(randomCFG(rng, n), identity(n))
		mustFinalize(t, f)

		succ := graphOf(f)
		forest, err := ir.FindLoops(f, ir.ComputeDominators(f))

		if !reducible(succ) {
			irreducibles++

			if !errors.Is(err, ir.ErrIrreducible) || forest != nil {
				t.Fatalf("graph %v is irreducible: FindLoops = %v, %v", succ, forest, err)
			}

			continue
		}

		if err != nil {
			t.Fatalf("graph %v is reducible: FindLoops: %v", succ, err)
		}

		loops += len(forest.Loops)
		checkForest(t, succ, forest)
	}

	if irreducibles == 0 || loops == 0 {
		t.Fatalf("vacuous: %d irreducible graphs, %d loops", irreducibles, loops)
	}
}

// naturalLoops returns, per header, the latches and the body of the natural
// loop, by brute force.
func naturalLoops(succ [][]int) map[int][2][]int {
	dom := bruteDominates(succ)
	loops := map[int][2][]int{}

	for u := range succ {
		for _, h := range succ[u] {
			if !dom[h][u] {
				continue
			}

			l := loops[h]
			l[0] = append(l[0], u)
			loops[h] = l
		}
	}

	for h, l := range loops {
		slices.Sort(l[0])

		// x is in the loop iff x == h or x reaches a latch avoiding h.
		for x := range succ {
			if x == h || reachesAvoiding(succ, x, l[0], h) {
				l[1] = append(l[1], x)
			}
		}

		loops[h] = l
	}

	return loops
}

func reachesAvoiding(succ [][]int, from int, targets []int, avoid int) bool {
	seen := map[int]bool{from: true}

	for work := []int{from}; len(work) > 0; {
		u := work[len(work)-1]
		work = work[:len(work)-1]

		if slices.Contains(targets, u) {
			return true
		}

		for _, v := range succ[u] {
			if v != avoid && !seen[v] {
				seen[v] = true
				work = append(work, v)
			}
		}
	}

	return false
}

func checkForest(t *testing.T, succ [][]int, forest *ir.LoopForest) {
	t.Helper()

	want := naturalLoops(succ)
	if len(forest.Loops) != len(want) {
		t.Fatalf("graph %v: %d loops, want %d", succ, len(forest.Loops), len(want))
	}

	contains := func(outer, inner *ir.Loop) bool {
		return outer != inner && slices.Contains(outer.Blocks, inner.Header)
	}

	for i, l := range forest.Loops {
		w, ok := want[l.Header]
		if !ok || !slices.Equal(l.Latches, w[0]) || !slices.Equal(l.Blocks, w[1]) {
			t.Fatalf("graph %v: loop %+v, want latches %v blocks %v", succ, l, w[0], w[1])
		}

		// Parent: the smallest other loop containing this one.
		var parent *ir.Loop

		depth := 1

		for _, o := range forest.Loops {
			if contains(o, l) {
				depth++

				if parent == nil || len(o.Blocks) < len(parent.Blocks) {
					parent = o
				}
			}
		}

		if l.Parent != parent || l.Depth != depth {
			t.Fatalf("graph %v: loop at b%d has parent %v depth %d, want %v depth %d",
				succ, l.Header, l.Parent, l.Depth, parent, depth)
		}

		if i > 0 {
			p := forest.Loops[i-1]
			if p.Depth > l.Depth || (p.Depth == l.Depth && p.Header >= l.Header) {
				t.Fatalf("graph %v: loops not sorted by (Depth, Header)", succ)
			}
		}
	}

	for b := range succ {
		var inner *ir.Loop

		for _, l := range forest.Loops {
			if slices.Contains(l.Blocks, b) && (inner == nil || len(l.Blocks) < len(inner.Blocks)) {
				inner = l
			}
		}

		if forest.Innermost[b] != inner {
			t.Fatalf("graph %v: Innermost[%d] = %v, want %v", succ, b, forest.Innermost[b], inner)
		}
	}
}
