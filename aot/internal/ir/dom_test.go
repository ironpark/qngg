package ir_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/ironpark/qngg/aot/internal/ir"
)

// finalCFG finalizes the graph and returns it with a map from node to the
// final block ID.
func finalCFG(t *testing.T, succ [][]int) (*ir.Func, []int) {
	t.Helper()

	f, blocks := cfgFunc(succ, identity(len(succ)))
	mustFinalize(t, f)
	mustVerify(t, f, nil)

	id := make([]int, len(blocks))
	for node, b := range blocks {
		id[node] = b.ID
	}

	return f, id
}

func TestDominatorsDiamond(t *testing.T) {
	t.Parallel()

	// 0 -> 1, 2; 1 -> 3; 2 -> 3
	f, id := finalCFG(t, [][]int{{1, 2}, {3}, {3}, {}})
	d := ir.ComputeDominators(f)

	if d.Idom[id[3]] != id[0] || d.Idom[id[1]] != id[0] || d.Idom[id[2]] != id[0] {
		t.Fatalf("Idom = %v", d.Idom)
	}

	if !slices.Equal(d.Children[0], []int{1, 2, 3}) {
		t.Fatalf("Children[0] = %v", d.Children[0])
	}

	if d.Dominates(id[1], id[3]) || d.Dominates(id[3], id[1]) || !d.Dominates(id[0], id[3]) || !d.Dominates(id[2], id[2]) {
		t.Fatal("Dominates wrong on a diamond")
	}
}

func TestLoopsNested(t *testing.T) {
	t.Parallel()

	// 0 -> 1 (outer header); 1 -> 2, 5; 2 (inner header) -> 3, 4;
	// 3 -> 2 (inner latch); 4 -> 1 (outer latch); 5 exit.
	f, id := finalCFG(t, [][]int{{1}, {2, 5}, {3, 4}, {2}, {1}, {}})
	forest, err := ir.FindLoops(f, nil)
	if err != nil {
		t.Fatal(err)
	}

	if len(forest.Loops) != 2 {
		t.Fatalf("%d loops", len(forest.Loops))
	}

	outer, inner := forest.Loops[0], forest.Loops[1]
	if outer.Header != id[1] || outer.Depth != 1 || outer.Parent != nil ||
		!slices.Equal(outer.Latches, []int{id[4]}) || len(outer.Blocks) != 4 {
		t.Fatalf("outer = %+v", outer)
	}

	if inner.Header != id[2] || inner.Depth != 2 || inner.Parent != outer ||
		!slices.Equal(inner.Latches, []int{id[3]}) || !slices.Equal(inner.Blocks, sorted(id[2], id[3])) {
		t.Fatalf("inner = %+v", inner)
	}

	wantInner := []*ir.Loop{nil, outer, inner, inner, outer, nil}
	for node, l := range wantInner {
		if forest.Innermost[id[node]] != l {
			t.Fatalf("Innermost[node %d] = %+v", node, forest.Innermost[id[node]])
		}
	}
}

func TestLoopsMultipleLatchesAndSelfLoop(t *testing.T) {
	t.Parallel()

	// 0 -> 1; 1 -> 2, 3; 2 -> 1 (latch); 3 -> 1, 4 (latch); 4 -> 4, 5 (self loop); 5 exit.
	f, id := finalCFG(t, [][]int{{1}, {2, 3}, {1}, {1, 4}, {4, 5}, {}})

	forest, err := ir.FindLoops(f, ir.ComputeDominators(f))
	if err != nil {
		t.Fatal(err)
	}

	if len(forest.Loops) != 2 {
		t.Fatalf("%d loops: %+v", len(forest.Loops), forest.Loops)
	}

	multi, self := forest.Loops[0], forest.Loops[1]
	if multi.Header > self.Header {
		multi, self = self, multi
	}

	if multi.Header != id[1] || !slices.Equal(multi.Latches, sorted(id[2], id[3])) ||
		!slices.Equal(multi.Blocks, sorted(id[1], id[2], id[3])) {
		t.Fatalf("multi-latch loop = %+v", multi)
	}

	if self.Header != id[4] || !slices.Equal(self.Latches, []int{id[4]}) ||
		!slices.Equal(self.Blocks, []int{id[4]}) || self.Parent != nil || self.Depth != 1 {
		t.Fatalf("self loop = %+v", self)
	}
}

func TestLoopsIrreducible(t *testing.T) {
	t.Parallel()

	f, _ := irreducibleFunc()
	mustVerify(t, f, nil)

	forest, err := ir.FindLoops(f, nil)
	if !errors.Is(err, ir.ErrIrreducible) || forest != nil {
		t.Fatalf("FindLoops = %v, %v; want ErrIrreducible", forest, err)
	}
}

func TestLoopsNone(t *testing.T) {
	t.Parallel()

	f, _ := finalCFG(t, [][]int{{1, 2}, {3}, {3}, {}})

	forest, err := ir.FindLoops(f, nil)
	if err != nil || len(forest.Loops) != 0 || len(forest.Innermost) != 4 || slices.ContainsFunc(forest.Innermost, func(l *ir.Loop) bool { return l != nil }) {
		t.Fatalf("FindLoops = %+v, %v", forest, err)
	}
}

// TestAnalysesRobust: the analyses never panic on input Verify rejects.
func TestAnalysesRobust(t *testing.T) {
	t.Parallel()

	if d := ir.ComputeDominators(nil); len(d.Idom) != 0 || d.Dominates(0, 0) {
		t.Fatalf("ComputeDominators(nil) = %+v", d)
	}

	var nilTree *ir.DomTree
	if nilTree.Dominates(0, 0) {
		t.Fatal("nil tree dominates")
	}

	if _, err := ir.FindLoops(nil, nil); err == nil {
		t.Fatal("FindLoops(nil) succeeded")
	}

	f, _ := finalCFG(t, [][]int{{1}, {}})
	if _, err := ir.FindLoops(f, &ir.DomTree{Idom: []int{-1}}); err == nil {
		t.Fatal("FindLoops with a foreign dominator tree succeeded")
	}

	d := ir.ComputeDominators(f)
	for _, ab := range [][2]int{{-1, 0}, {0, -1}, {2, 0}, {0, 2}} {
		if d.Dominates(ab[0], ab[1]) {
			t.Fatalf("Dominates(%d, %d) out of range", ab[0], ab[1])
		}
	}

	// Garbage: nil blocks, foreign and nil successors, unreachable cycles,
	// edges into the entry, blocks out of order.
	foreign := &ir.Block{}
	b := []*ir.Block{{}, {}, {}, {}, {}}
	b[0].Succs = []*ir.Block{b[2], nil, foreign}
	b[2].Succs = []*ir.Block{b[0], b[2], b[1]}
	b[3].Succs = []*ir.Block{b[4]}
	b[4].Succs = []*ir.Block{b[3], b[3]}
	garbage := &ir.Func{Blocks: []*ir.Block{b[0], nil, b[1], b[2], b[3], b[4], b[0]}}

	d = ir.ComputeDominators(garbage)
	if len(d.Idom) != len(garbage.Blocks) || d.Idom[0] != -1 {
		t.Fatalf("ComputeDominators(garbage) = %+v", d)
	}

	_, _ = ir.FindLoops(garbage, d)
	_, _ = ir.FindLoops(garbage, nil)
	_ = ir.Format(garbage)

	if err := ir.Verify(garbage, nil); err == nil {
		t.Fatal("Verify accepted garbage")
	}
}

func sorted(xs ...int) []int {
	slices.Sort(xs)

	return xs
}
