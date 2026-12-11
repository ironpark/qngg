package codegen

import (
	"slices"

	"github.com/ironpark/qngg/aot/internal/mir"
)

// usesFunc returns the values used at position i of b: the operands of
// b.Insts[i], or of the terminator for i == len(b.Insts), plus the values
// the code generator reads there on its own (the owned values an
// exception exit frees).
type usesFunc func(b *mir.Block, i int) []*mir.Value

// liveness is the SSA liveness of a function over the uses usesFunc
// reports, and phi operands (live out of the corresponding predecessor).
// Unlike mir.ComputeLiveness it ignores frame-state uses, which O0 code
// never reads (it has no deopt exits), so values kept only for states do
// not hold Wasm locals.
type liveness struct {
	in, out []mir.BitSet // by block ID, sets of value IDs
}

func computeLiveness(f *mir.Func, uses usesFunc) *liveness {
	n := len(f.Blocks)
	l := &liveness{in: make([]mir.BitSet, n), out: make([]mir.BitSet, n)}

	for i := range n {
		l.in[i] = mir.NewBitSet(f.NumValues)
		l.out[i] = mir.NewBitSet(f.NumValues)
	}

	phiOut := phiOperands(f)

	// Each block's transfer is in = gen | (out &^ kill): its upward
	// exposed uses, and its definitions.
	gen := make([]mir.BitSet, n)
	kill := make([]mir.BitSet, n)

	for bi, b := range f.Blocks {
		gen[bi], kill[bi] = mir.NewBitSet(f.NumValues), mir.NewBitSet(f.NumValues)
		transfer(b, gen[bi], uses)

		for _, v := range b.Insts {
			kill[bi].Add(v.ID)
		}

		for _, phi := range b.Phis {
			kill[bi].Add(phi.ID)
		}
	}

	for changed := true; changed; {
		changed = false

		for bi := n - 1; bi >= 0; bi-- {
			b := f.Blocks[bi]
			out := l.out[bi]
			out.Union(phiOut[bi])

			for _, s := range b.Succs {
				out.Union(l.in[s.ID])
			}

			in, g, k := l.in[bi], gen[bi], kill[bi]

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

// phiOperands returns, by block ID, the phi operands flowing out of each
// block.
func phiOperands(f *mir.Func) []mir.BitSet {
	phiOut := make([]mir.BitSet, len(f.Blocks))
	for i := range phiOut {
		phiOut[i] = mir.NewBitSet(f.NumValues)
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

	return phiOut
}

// transfer turns live (live out of b) into the values live into b.
func transfer(b *mir.Block, live mir.BitSet, uses usesFunc) {
	for _, a := range uses(b, len(b.Insts)) {
		live.Add(a.ID)
	}

	for i, v := range slices.Backward(b.Insts) {
		live.Remove(v.ID)

		for _, a := range uses(b, i) {
			live.Add(a.ID)
		}
	}

	for _, phi := range b.Phis {
		live.Remove(phi.ID)
	}
}
