package wasmgen_test

import (
	"bytes"
	"errors"
	"math/rand/v2"
	"testing"

	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/ir/irtest"
	"github.com/ironpark/qngg/aot/internal/irinterp"
	"github.com/ironpark/qngg/aot/internal/wasmgen"
)

var fuzzLimits = irinterp.Limits{MaxSteps: 300_000, MaxDepth: 500, MaxArenaBytes: 16 << 20}

// fuzzStats counts what the generated programs exercised.
type fuzzStats struct {
	modules, irreducible           int
	results, bails, limits         int
	loops, arrayPhis, tailCalls    int
	selfTails, calls, criticalEdge int
	resets                         int // functions with an arena reset
}

// fuzzOne generates a module from (seed, mode), emits it and compares
// every callable function against irinterp on random arguments. Mode 3
// (mod 4) uses random control flow, the others structured programs; bit 3
// of mode adds the arena statements.
func fuzzOne(t *testing.T, seed uint64, mode uint8, st *fuzzStats) {
	t.Helper()

	rng := rand.New(rand.NewPCG(seed, uint64(mode)))

	var bs []*irtest.Builder
	if mode%4 == 3 {
		bs = []*irtest.Builder{genRandomCFG(rng)}
	} else {
		bs = genModule(rng, mode&8 != 0)
	}

	mod := build(t, bs...)
	st.modules++

	irreducible := false

	for _, f := range mod.Funcs {
		if _, err := ir.FindLoops(f, nil); err != nil {
			irreducible = true
		}

		countShapes(f, st)
	}

	out, err := wasmgen.Emit(mod)
	if irreducible {
		if !errors.Is(err, ir.ErrIrreducible) {
			t.Fatalf("irreducible module: Emit = %v, want ir.ErrIrreducible\n%s", err, formatModule(mod))
		}

		st.irreducible++

		return
	}

	if err != nil {
		t.Fatalf("Emit: %v\n%s", err, formatModule(mod))
	}

	if again, err := wasmgen.Emit(mod); err != nil || !bytes.Equal(again.Wasm, out.Wasm) {
		t.Fatalf("Emit is not deterministic (%v)", err)
	}

	for _, s := range checkShape(t, mod, out.Wasm) {
		if s.heapSets > 0 {
			st.resets++
		}
	}

	in := instantiateOutput(t, mod, out, 64<<20)

	for fn, f := range mod.Funcs {
		for range 3 {
			args, ok := genArgs(rng, f)
			if !ok {
				break
			}

			switch o := in.diffLimits(t, fuzzLimits, fn, args...); o.kind {
			case outResult:
				st.results++
			case outBail:
				st.bails++
			default:
				st.limits++
			}
		}
	}
}

func countShapes(f *ir.Func, st *fuzzStats) {
	for _, b := range f.Blocks {
		for _, p := range b.Phis {
			if p.Type.Kind == ir.KindArray {
				st.arrayPhis++
			}
		}

		for _, s := range b.Succs {
			if s.ID <= b.ID {
				st.loops++
			}

			if len(b.Succs) == 2 && len(s.Preds) > 1 && len(s.Phis) > 0 {
				st.criticalEdge++
			}
		}

		for _, v := range b.Insts {
			if v.Op == ir.OpCall {
				st.calls++
			}
		}

		if b.Term.Kind == ir.TermTailCall {
			st.tailCalls++

			if b.Term.Callee == f.Index {
				st.selfTails++
			}
		}
	}
}

// TestRandomPrograms runs a fixed set of generated modules in every test
// run and checks that the generator is not vacuous.
func TestRandomPrograms(t *testing.T) {
	t.Parallel()

	var st fuzzStats

	n := uint64(600)
	if testing.Short() {
		n = 100
	}

	for seed := range n {
		fuzzOne(t, seed, uint8(seed%16), &st)
	}

	t.Logf("%+v", st)

	if st.results == 0 || st.bails == 0 || st.loops == 0 || st.arrayPhis == 0 || st.irreducible == 0 ||
		st.selfTails == 0 || st.tailCalls == st.selfTails || st.calls == 0 || st.criticalEdge == 0 ||
		st.resets == 0 {
		t.Fatalf("vacuous generator: %+v", st)
	}
}

func FuzzEmit(f *testing.F) {
	for seed := range uint64(16) {
		f.Add(seed, uint8(seed))
	}

	f.Fuzz(func(t *testing.T, seed uint64, mode uint8) {
		var st fuzzStats
		fuzzOne(t, seed, mode, &st)
	})
}
