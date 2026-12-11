package build

import (
	"math/rand/v2"
	"testing"

	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/mir/mirtest"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

// buildMutated decodes bc, applies a few mutations and builds every
// function: Build must not panic or fail internally, and what it accepts
// must verify.
func buildMutated(t testing.TB, bc []byte, rng *rand.Rand, reasons map[Reason]int) {
	t.Helper()

	file, err := qjsbc.Decode(bc, qjsbc.Limits{})
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}

	funcs := file.Funcs()

	var applied []string

	for range 1 + rng.IntN(3) {
		if fn := funcs[rng.IntN(len(funcs))]; len(fn.Insts) > 0 {
			applied = append(applied, mirtest.Mutate(rng, fn))
		}
	}

	for fi, fn := range funcs {
		f, rej := Build(fn, Options{File: file})
		if rej != nil {
			reasons[rej.Reason]++

			if rej.Reason == ReasonInternal {
				t.Fatalf("func %d after %v: %v", fi, applied, rej)
			}

			continue
		}

		reasons[ReasonNone]++

		if err := mir.Verify(f); err != nil {
			t.Fatalf("func %d after %v: %v\n%s", fi, applied, err, mir.Format(f))
		}
	}
}

// TestMutatedBytecode builds mutated bytecode: no input qjsbc accepts may
// make Build panic or fail internally, and every function it accepts must
// verify.
func TestMutatedBytecode(t *testing.T) {
	t.Parallel()

	rounds := 3000
	if testing.Short() {
		rounds = 300
	}

	reasons := map[Reason]int{}

	for si, bc := range mirtest.MutationBytecode(t) {
		rng := rand.New(rand.NewPCG(uint64(si), 0x9e3779b97f4a7c15))

		for range rounds {
			buildMutated(t, bc, rng, reasons)
		}
	}

	t.Logf("results by reason (none = built): %v", reasons)

	for _, r := range []Reason{ReasonNone, ReasonCFG, ReasonBadBytecode, ReasonMarkerAsValue} {
		if reasons[r] == 0 {
			t.Errorf("the mutations no longer reach %v: %v", r, reasons)
		}
	}
}

// FuzzMutatedBytecode is TestMutatedBytecode driven by the fuzzer's seeds.
func FuzzMutatedBytecode(f *testing.F) {
	for i := range 8 {
		f.Add(uint64(i), uint8(i))
	}

	f.Fuzz(func(t *testing.T, seed uint64, src uint8) {
		srcs := mirtest.MutationBytecode(t)
		bc := srcs[int(src)%len(srcs)]
		buildMutated(t, bc, rand.New(rand.NewPCG(seed, 0x9e3779b97f4a7c15)), map[Reason]int{})
	})
}
