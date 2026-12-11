package codegen

// Copied from aot/internal/ir/moves.go (the Tier 2 IR is frozen; see
// docs/mir-plan.md D1).

// Move is one assignment Dst := Src between abstract storage slots (for the
// code generator: Wasm locals of a single value type).
type Move struct{ Dst, Src int }

// SequentializeMoves turns a parallel copy — every Src read before any Dst
// is written; each Dst appears at most once — into an equivalent sequence of
// ordinary moves. Self-moves are dropped. Cycles are broken through tmp, a
// slot distinct from every Dst and Src. The result has at most
// len(moves) + (number of cycles) entries.
//
// The sequence is optimal: every non-self move is emitted exactly once,
// and tmp is used once per cycle of the copy graph that no other move
// reads from (a cycle with an outgoing copy is broken through that copy's
// destination instead). The output depends only on the input order, never
// on map iteration. moves is not modified. If the preconditions do not
// hold (a repeated Dst, or tmp among the slots) the result is unspecified,
// but SequentializeMoves still terminates without panicking; for a
// repeated Dst the last move wins.
func SequentializeMoves(moves []Move, tmp int) []Move {
	s := newMoveSet(moves)
	if len(s.dsts) == 0 {
		return nil
	}

	return s.sequence(tmp)
}

// moveSet is a parallel copy over dense slot numbers. Slot k is
// names[k]; the extra slot len(names) stands for tmp.
type moveSet struct {
	names []int
	pred  []int // pred[d]: source slot of the pending copy into d, -1 if none
	dsts  []int // destination slots in input order
}

func newMoveSet(moves []Move) *moveSet {
	s := &moveSet{}
	index := make(map[int]int, 2*len(moves))
	slot := func(name int) int {
		k, ok := index[name]
		if !ok {
			k = len(s.names)
			index[name] = k
			s.names = append(s.names, name)
			s.pred = append(s.pred, -1)
		}

		return k
	}

	for _, m := range moves {
		if m.Dst == m.Src {
			continue
		}

		d, src := slot(m.Dst), slot(m.Src)
		if s.pred[d] < 0 {
			s.dsts = append(s.dsts, d)
		}

		s.pred[d] = src
	}

	return s
}

func (s *moveSet) sequence(tmp int) []Move {
	n := len(s.names)
	tmpSlot := n
	name := func(k int) int {
		if k == tmpSlot {
			return tmp
		}

		return s.names[k]
	}

	// loc[a] is the slot currently holding the original value of slot a.
	loc := make([]int, n)
	readers := make([]int, n)

	for k := range loc {
		loc[k] = k
	}

	for _, d := range s.dsts {
		readers[s.pred[d]]++
	}

	// ready holds destinations that may be overwritten: their original value
	// is not needed, or it already lives in another slot.
	ready := make([]int, 0, len(s.dsts))
	queued := make([]bool, n)

	for _, d := range s.dsts {
		if readers[d] == 0 {
			ready = append(ready, d)
			queued[d] = true
		}
	}

	out := make([]Move, 0, len(s.dsts)+1)
	done := make([]bool, n)

	for next := 0; ; {
		for len(ready) > 0 {
			d := ready[len(ready)-1]
			ready = ready[:len(ready)-1]
			a := s.pred[d]
			out = append(out, Move{Dst: name(d), Src: name(loc[a])})
			done[d] = true

			// a's original value now also lives in d, so a pending copy
			// into a may overwrite it; later readers of a read d.
			if loc[a] == a && s.pred[a] >= 0 && !queued[a] {
				loc[a] = d
				queued[a] = true
				ready = append(ready, a)
			}
		}

		for next < len(s.dsts) && done[s.dsts[next]] {
			next++
		}

		if next == len(s.dsts) {
			return out
		}

		// Every remaining copy is on a cycle nobody else reads from: save
		// one destination's value in tmp to open the cycle.
		d := s.dsts[next]
		out = append(out, Move{Dst: tmp, Src: name(d)})
		loc[d] = tmpSlot
		queued[d] = true
		ready = append(ready, d)
	}
}
