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
}

// forUses calls fn with the holder of every use of v that needs one:
// operands (not phis'), then frame-state slots.
func forUses(v *mir.Value, fn func(h *mir.Value)) {
	if v.Op != mir.OpPhi && UsesValues(v) {
		for _, a := range v.Args {
			if h := Holder(a); h != nil {
				fn(h)
			}
		}
	}

	forStateUses(v.State, fn)
}

// forTermUses is forUses for b's terminator.
func forTermUses(b *mir.Block, fn func(h *mir.Value)) {
	for _, a := range b.Term.Args {
		if h := Holder(a); h != nil {
			fn(h)
		}
	}

	forStateUses(b.Term.State, fn)
}

func forStateUses(s *mir.FrameState, fn func(h *mir.Value)) {
	if s == nil {
		return
	}

	stateValues(s, func(_ int, v *mir.Value) {
		if h := Holder(v); h != nil {
			fn(h)
		}
	})
}

func computeLiveness(f *mir.Func) *liveness {
	n := len(f.Blocks)
	l := &liveness{in: make([]mir.BitSet, n), out: make([]mir.BitSet, n)}
	phiOut := make([]mir.BitSet, n)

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
	}

	for changed := true; changed; {
		changed = false

		for _, b := range slices.Backward(f.Blocks) {
			out := l.out[b.ID]
			out.Union(phiOut[b.ID])

			for _, s := range b.Succs {
				out.Union(l.in[s.ID])
			}

			live := mir.NewBitSet(f.NumValues)
			live.Union(out)
			transfer(b, live)

			if l.in[b.ID].Union(live) {
				changed = true
			}
		}
	}

	return l
}

// transfer turns live (live out of b) into the owned values live on entry
// to b (b's phis excluded).
func transfer(b *mir.Block, live mir.BitSet) {
	add := func(h *mir.Value) { live.Add(h.ID) }

	forTermUses(b, add)

	for _, v := range slices.Backward(b.Insts) {
		live.Remove(v.ID)
		forUses(v, add)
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

func scanDeaths(b *mir.Block, out mir.BitSet, numValues int) *blockDeaths {
	live := mir.NewBitSet(numValues)
	live.Union(out)

	d := &blockDeaths{
		dies:    make([][]*mir.Value, len(b.Insts)),
		deadDef: make([]bool, len(b.Insts)),
		deadPhi: make([]bool, len(b.Phis)),
	}

	forTermUses(b, func(h *mir.Value) {
		if !live.Has(h.ID) {
			live.Add(h.ID)
			d.termDies = append(d.termDies, h)
		}
	})

	for i := len(b.Insts) - 1; i >= 0; i-- {
		v := b.Insts[i]
		d.deadDef[i] = !live.Has(v.ID)
		live.Remove(v.ID)

		forUses(v, func(h *mir.Value) {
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
