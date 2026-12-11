package rc

import (
	"slices"

	"github.com/ironpark/qngg/aot/internal/mir"
)

// liveness is the liveness of the owned values (by Value.ID) at the
// boundaries of each block (by Block.ID), over the uses that need the
// value's reference held: value operands (an alias's use is a use of its
// holder), terminator operands and frame-state slots (plan D4: a state's
// reference is a borrow at the op carrying it). A phi operand is live out
// of its predecessor, not into the phi's block. It differs from
// mir.ComputeLiveness in following aliases to their holder and in
// ignoring projections' operands.
type liveness struct {
	in, out []mir.BitSet
	// holders caches Holder for the values f had when the liveness was
	// computed (Insert does not change what they hold: it renames only
	// Consume operands, and an alias borrows its operand).
	holders   holderCache
	numValues int
}

// holderCache is Holder memoized by Value.ID, for IDs below its length.
type holderCache struct {
	h     []*mir.Value
	known []bool
}

func newHolderCache(n int) holderCache {
	return holderCache{h: make([]*mir.Value, n), known: make([]bool, n)}
}

func (c *holderCache) of(v *mir.Value) *mir.Value {
	if v.ID >= len(c.h) {
		return Holder(v)
	}

	if !c.known[v.ID] {
		c.h[v.ID], c.known[v.ID] = Holder(v), true
	}

	return c.h[v.ID]
}

// forUses calls fn with the holder of every use of v that needs one:
// operands (not phis'), then frame-state slots.
func (c *holderCache) forUses(v *mir.Value, fn func(h *mir.Value)) {
	if v.Op != mir.OpPhi && UsesValues(v) {
		for _, a := range v.Args {
			if a == nil {
				continue
			}

			if h := c.of(a); h != nil {
				fn(h)
			}
		}
	}

	c.forStateUses(v.State, fn)
}

// forTermUses is forUses for b's terminator.
func (c *holderCache) forTermUses(b *mir.Block, fn func(h *mir.Value)) {
	for _, a := range b.Term.Args {
		if a == nil {
			continue
		}

		if h := c.of(a); h != nil {
			fn(h)
		}
	}

	c.forStateUses(b.Term.State, fn)
}

func (c *holderCache) forStateUses(s *mir.FrameState, fn func(h *mir.Value)) {
	if s == nil {
		return
	}

	stateValues(s, func(_ int, v *mir.Value) {
		if h := c.of(v); h != nil {
			fn(h)
		}
	})
}

// computeLiveness solves the liveness by backward dataflow over each
// block's transfer function, in = gen ∪ (out − kill), summarized once.
func computeLiveness(f *mir.Func) *liveness {
	n := len(f.Blocks)
	l := &liveness{
		in: make([]mir.BitSet, n), out: make([]mir.BitSet, n),
		holders: newHolderCache(f.NumValues), numValues: f.NumValues,
	}
	phiOut := make([]mir.BitSet, n)
	gen := make([]mir.BitSet, n)
	kill := make([]mir.BitSet, n)

	for i := range n {
		l.in[i] = mir.NewBitSet(f.NumValues)
		l.out[i] = mir.NewBitSet(f.NumValues)
		phiOut[i] = mir.NewBitSet(f.NumValues)
	}

	for _, b := range f.Blocks {
		for _, phi := range b.Phis {
			for k, a := range phi.Args {
				if h := Holder(a); h != nil && k < len(b.Preds) {
					phiOut[b.Preds[k].ID].Add(h.ID)
				}
			}
		}

		g, k := mir.NewBitSet(f.NumValues), mir.NewBitSet(f.NumValues)
		l.transfer(b, g)

		for _, v := range b.Insts {
			k.Add(v.ID)
		}

		for _, phi := range b.Phis {
			k.Add(phi.ID)
		}

		gen[b.ID], kill[b.ID] = g, k
	}

	for changed := true; changed; {
		changed = false

		for _, b := range slices.Backward(f.Blocks) {
			out := l.out[b.ID]
			out.Union(phiOut[b.ID])

			for _, s := range b.Succs {
				out.Union(l.in[s.ID])
			}

			in, g, k := l.in[b.ID], gen[b.ID], kill[b.ID]

			for w := range in {
				if nw := in[w] | g[w] | out[w]&^k[w]; nw != in[w] {
					in[w] = nw
					changed = true
				}
			}
		}
	}

	return l
}

// transfer turns live (live out of b) into the owned values live on entry
// to b (b's phis excluded).
func (l *liveness) transfer(b *mir.Block, live mir.BitSet) {
	add := func(h *mir.Value) { live.Add(h.ID) }

	l.holders.forTermUses(b, add)

	for _, v := range slices.Backward(b.Insts) {
		live.Remove(v.ID)
		l.holders.forUses(v, add)
	}

	for _, phi := range b.Phis {
		live.Remove(phi.ID)
	}
}

// blockDeaths is the result of a backward scan of one block from its live
// out: for each instruction, the holders it uses that are dead after it,
// and whether its own result is dead at its definition; the same for the
// terminator and the phis.
type blockDeaths struct {
	dies     [][]*mir.Value
	deadDef  []bool
	termDies []*mir.Value
	deadPhi  []bool
}

// scanDeaths scans b (before Insert changes it).
func (l *liveness) scanDeaths(b *mir.Block) *blockDeaths {
	live := mir.NewBitSet(l.numValues)
	live.Union(l.out[b.ID])

	d := &blockDeaths{
		dies:    make([][]*mir.Value, len(b.Insts)),
		deadDef: make([]bool, len(b.Insts)),
		deadPhi: make([]bool, len(b.Phis)),
	}

	l.holders.forTermUses(b, func(h *mir.Value) {
		if !live.Has(h.ID) {
			live.Add(h.ID)
			d.termDies = append(d.termDies, h)
		}
	})

	for i := len(b.Insts) - 1; i >= 0; i-- {
		v := b.Insts[i]
		d.deadDef[i] = !live.Has(v.ID)
		live.Remove(v.ID)

		l.holders.forUses(v, func(h *mir.Value) {
			if !live.Has(h.ID) {
				live.Add(h.ID)
				d.dies[i] = append(d.dies[i], h)
			}
		})
	}

	for i, phi := range b.Phis {
		d.deadPhi[i] = !live.Has(phi.ID)
	}

	return d
}
