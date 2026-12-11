package mir

import (
	"math/bits"
	"slices"
)

// BitSet is a dense set of small non-negative integers.
type BitSet []uint64

// NewBitSet returns an empty set for members below n.
func NewBitSet(n int) BitSet { return make(BitSet, (n+63)/64) }

// Has reports whether i is in s.
func (s BitSet) Has(i int) bool { return i >= 0 && i/64 < len(s) && s[i/64]&(1<<(i%64)) != 0 }

// Add adds i to s.
func (s BitSet) Add(i int) { s[i/64] |= 1 << (i % 64) }

// Remove removes i from s.
func (s BitSet) Remove(i int) { s[i/64] &^= 1 << (i % 64) }

// Union adds every member of o to s and reports whether s changed.
func (s BitSet) Union(o BitSet) bool {
	changed := false

	for i, w := range o {
		if n := s[i] | w; n != s[i] {
			s[i] = n
			changed = true
		}
	}

	return changed
}

// Len returns the number of members.
func (s BitSet) Len() int {
	n := 0
	for _, w := range s {
		n += bits.OnesCount64(w)
	}

	return n
}

// Members returns the members in ascending order.
func (s BitSet) Members() []int {
	var out []int

	for i, w := range s {
		for w != 0 {
			b := bits.TrailingZeros64(w)
			out = append(out, i*64+b)
			w &^= 1 << b
		}
	}

	return out
}

// Liveness is the SSA liveness of a Finalize'd function: the values live
// on entry to and exit from each block (by Block.ID), as sets of Value.ID.
//
// A use by a frame state counts as a use at the value carrying the state
// (a borrow that extends liveness, plan D4). A phi operand is live out of
// the corresponding predecessor, not into the phi's block.
type Liveness struct {
	In, Out []BitSet
}

// ComputeLiveness computes the liveness of f by backward dataflow.
func ComputeLiveness(f *Func) *Liveness {
	n := len(f.Blocks)
	l := &Liveness{In: make([]BitSet, n), Out: make([]BitSet, n)}

	for i := range n {
		l.In[i] = NewBitSet(f.NumValues)
		l.Out[i] = NewBitSet(f.NumValues)
	}

	// Phi operands flow out of predecessors.
	phiOut := make([]BitSet, n)
	for i := range n {
		phiOut[i] = NewBitSet(f.NumValues)
	}

	for _, b := range f.Blocks {
		for _, phi := range b.Phis {
			for k, a := range phi.Args {
				if k < len(b.Preds) && a != nil {
					phiOut[b.Preds[k].ID].Add(a.ID)
				}
			}
		}
	}

	for changed := true; changed; {
		changed = false

		for bi := n - 1; bi >= 0; bi-- {
			b := f.Blocks[bi]
			out := l.Out[bi]
			out.Union(phiOut[bi])

			for _, s := range b.Succs {
				out.Union(l.In[s.ID])
			}

			live := NewBitSet(f.NumValues)
			live.Union(out)
			transferBlock(b, live)

			if l.In[bi].Union(live) {
				changed = true
			}
		}
	}

	return l
}

// transferBlock turns live (live out of b) into the values live on entry
// to b.
func transferBlock(b *Block, live BitSet) {
	useState := func(s *FrameState) {
		for ; s != nil; s = s.Outer {
			for i := range s.NumAllSlots() {
				if v := s.slotAt(i).V; v != nil {
					live.Add(v.ID)
				}
			}
		}
	}

	for _, a := range b.Term.Args {
		if a != nil {
			live.Add(a.ID)
		}
	}

	useState(b.Term.State)

	for _, v := range slices.Backward(b.Insts) {
		live.Remove(v.ID)

		for _, a := range v.Args {
			if a != nil {
				live.Add(a.ID)
			}
		}

		useState(v.State)
	}

	for _, phi := range b.Phis {
		live.Remove(phi.ID)
	}
}

// LiveIn reports whether v is live on entry to b.
func (l *Liveness) LiveIn(b *Block, v *Value) bool { return l.In[b.ID].Has(v.ID) }

// LiveOut reports whether v is live on exit from b.
func (l *Liveness) LiveOut(b *Block, v *Value) bool { return l.Out[b.ID].Has(v.ID) }
