package ir_test

import (
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/ironpark/qngg/aot/internal/ir"
)

// runParallel applies moves as a parallel copy.
func runParallel(mem map[int]int, moves []ir.Move) map[int]int {
	out := make(map[int]int, len(mem))
	for k, v := range mem {
		out[k] = v
	}

	for _, m := range moves {
		out[m.Dst] = mem[m.Src]
	}

	return out
}

// runSequential applies moves one after another.
func runSequential(mem map[int]int, moves []ir.Move) map[int]int {
	out := make(map[int]int, len(mem))
	for k, v := range mem {
		out[k] = v
	}

	for _, m := range moves {
		out[m.Dst] = out[m.Src]
	}

	return out
}

// copyShape counts, independently of the implementation, the non-self
// moves, all cycles of the copy graph, and the "closed" cycles: those no
// move leaving the cycle reads from. An optimal sequence needs exactly one
// extra move per closed cycle.
func copyShape(moves []ir.Move) (nonSelf, cycles, closed int) {
	src := map[int]int{} // dst -> src
	readers := map[int]int{}

	for _, m := range moves {
		if m.Dst != m.Src {
			nonSelf++
			src[m.Dst] = m.Src
			readers[m.Src]++
		}
	}

	seen := map[int]bool{}

	for _, m := range moves {
		if m.Dst == m.Src || seen[m.Dst] {
			continue
		}

		// Walk sources from m.Dst; a cycle exists if the walk returns to a
		// node of this walk.
		var path []int

		onPath := map[int]bool{}
		x, closesCycle := m.Dst, false

		for {
			if onPath[x] {
				closesCycle = true

				break
			}

			if seen[x] {
				break
			}

			onPath[x] = true
			path = append(path, x)

			s, ok := src[x]
			if !ok {
				break
			}

			x = s
		}

		if closesCycle {
			cycles++
			i := slices.Index(path, x)
			escape := false

			for _, c := range path[i:] {
				if readers[c] > 1 { // read by its cycle successor and someone else
					escape = true
				}
			}

			if !escape {
				closed++
			}
		}

		for _, p := range path {
			seen[p] = true
		}
	}

	return nonSelf, cycles, closed
}

func checkMoves(t *testing.T, moves []ir.Move, slots []int, tmp int) {
	t.Helper()

	mem := map[int]int{tmp: -1}
	for _, s := range slots {
		mem[s] = 1000 + s
	}

	for _, m := range moves {
		mem[m.Dst] = 1000 + m.Dst
		mem[m.Src] = 1000 + m.Src
	}

	in := slices.Clone(moves)
	seq := ir.SequentializeMoves(moves, tmp)

	if !slices.Equal(in, moves) {
		t.Fatalf("SequentializeMoves modified its input")
	}

	want := runParallel(mem, moves)
	got := runSequential(mem, seq)

	for k, v := range want {
		if k != tmp && got[k] != v {
			t.Fatalf("moves %v: sequence %v leaves slot %d = %d, want %d", moves, seq, k, got[k], v)
		}
	}

	nonSelf, cycles, closed := copyShape(moves)
	if len(seq) > len(moves)+cycles {
		t.Fatalf("moves %v: %d moves in sequence %v, bound %d", moves, len(seq), seq, len(moves)+cycles)
	}

	if len(seq) != nonSelf+closed {
		t.Fatalf("moves %v: sequence %v has %d moves, optimal is %d", moves, seq, len(seq), nonSelf+closed)
	}

	dsts := map[int]bool{}
	for _, m := range moves {
		dsts[m.Dst] = true
	}

	tmpWrites := 0

	for _, m := range seq {
		switch {
		case m.Dst == m.Src:
			t.Fatalf("moves %v: self move in %v", moves, seq)
		case m.Dst == tmp:
			tmpWrites++
		case !dsts[m.Dst]:
			t.Fatalf("moves %v: sequence %v writes slot %d, which is not a destination", moves, seq, m.Dst)
		}
	}

	if tmpWrites != closed {
		t.Fatalf("moves %v: tmp written %d times, %d closed cycles", moves, tmpWrites, closed)
	}
}

func TestSequentializeMovesCases(t *testing.T) {
	t.Parallel()

	cases := map[string][]ir.Move{
		"empty":       nil,
		"self only":   {{1, 1}, {2, 2}},
		"swap":        {{1, 2}, {2, 1}},
		"three-cycle": {{1, 2}, {2, 3}, {3, 1}},
		"chain":       {{1, 2}, {2, 3}, {3, 4}},
		"fan-out":     {{1, 0}, {2, 0}, {3, 0}},
		"cycle with fan-out": {
			{1, 2}, {2, 1}, {3, 1}, // 3 reads 1, so the swap needs no tmp
		},
		"cycle with tree":  {{1, 2}, {2, 1}, {3, 1}, {4, 3}, {5, 4}},
		"two cycles":       {{1, 2}, {2, 1}, {3, 4}, {4, 5}, {5, 3}},
		"cycle and self":   {{1, 2}, {2, 1}, {3, 3}, {4, 3}},
		"negative slots":   {{-5, -6}, {-6, -5}},
		"permutation of 6": {{0, 3}, {1, 0}, {2, 5}, {3, 1}, {4, 2}, {5, 4}},
	}

	for name, moves := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			checkMoves(t, moves, nil, 99)
		})
	}

	if seq := ir.SequentializeMoves([]ir.Move{{1, 2}, {2, 1}}, 99); !slices.Equal(seq, []ir.Move{{99, 1}, {1, 2}, {2, 99}}) {
		t.Fatalf("swap = %v", seq)
	}
}

// TestSequentializeMovesProperty: random parallel copies with permutations,
// cycles, fan-out and self moves.
func TestSequentializeMovesProperty(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewPCG(11, 12))

	for range 20000 {
		nslots := 1 + rng.IntN(10)
		slots := rng.Perm(nslots + 4)[:nslots] // sparse slot names
		ndst := rng.IntN(nslots + 1)
		dsts := slots[:ndst]

		var moves []ir.Move

		switch rng.IntN(3) {
		case 0: // permutation of the destinations (pure cycles and fixed points)
			perm := rng.Perm(ndst)
			for i, d := range dsts {
				moves = append(moves, ir.Move{Dst: d, Src: dsts[perm[i]]})
			}
		case 1: // any source, heavy fan-out
			for _, d := range dsts {
				moves = append(moves, ir.Move{Dst: d, Src: slots[rng.IntN(len(slots))]})
			}
		default: // sources from a small pool, including slots that are not destinations
			pool := slots[:1+rng.IntN(nslots)]
			for _, d := range dsts {
				moves = append(moves, ir.Move{Dst: d, Src: pool[rng.IntN(len(pool))]})
			}
		}

		rng.Shuffle(len(moves), func(i, j int) { moves[i], moves[j] = moves[j], moves[i] })
		checkMoves(t, moves, slots, -1-rng.IntN(3))
	}
}

// TestSequentializeMovesDeterministic: the output depends on the input only.
func TestSequentializeMovesDeterministic(t *testing.T) {
	t.Parallel()

	moves := []ir.Move{{0, 3}, {1, 0}, {2, 5}, {3, 1}, {4, 2}, {5, 4}, {6, 0}, {7, 6}}
	first := ir.SequentializeMoves(moves, 100)

	for range 100 {
		if got := ir.SequentializeMoves(moves, 100); !slices.Equal(got, first) {
			t.Fatalf("nondeterministic: %v vs %v", got, first)
		}
	}
}

// TestSequentializeMovesContractViolations: no panic, termination.
func TestSequentializeMovesContractViolations(t *testing.T) {
	t.Parallel()

	_ = ir.SequentializeMoves([]ir.Move{{1, 2}, {1, 3}, {2, 1}}, 9) // repeated Dst
	_ = ir.SequentializeMoves([]ir.Move{{1, 2}, {2, 1}}, 1)         // tmp is a slot
	_ = ir.SequentializeMoves([]ir.Move{{1, 1}, {1, 2}, {2, 1}}, 2) // both

	seq := ir.SequentializeMoves([]ir.Move{{1, 2}, {1, 3}}, 9)
	if got := runSequential(map[int]int{1: 1, 2: 2, 3: 3}, seq); got[1] != 3 {
		t.Fatalf("repeated Dst: last move should win, got %v from %v", got, seq)
	}
}
