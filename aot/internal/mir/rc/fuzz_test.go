package rc

import (
	"math/rand/v2"
	"testing"

	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/mir/build"
	"github.com/ironpark/qngg/aot/internal/mir/mirtest"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

// insertMutated decodes bc, applies a few mutations and runs Build and
// Insert on every function: nothing may panic, and every function Insert
// accepts must pass VerifyOwnership and mir.Verify. It counts the
// functions inserted and those Insert refused.
func insertMutated(t testing.TB, bc []byte, rng *rand.Rand, counts map[string]int) {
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
		f, rej := build.Build(fn, build.Options{File: file})
		if rej != nil {
			counts["rejected by build"]++

			continue
		}

		if err := mir.Verify(f); err != nil {
			t.Fatalf("func %d after %v: Build: %v\n%s", fi, applied, err, mir.Format(f))
		}

		before := mir.Format(f)

		r, err := Insert(f)
		if err != nil {
			counts["refused by insert"]++

			continue
		}

		counts["inserted"]++

		if err := VerifyOwnership(f, r); err != nil {
			t.Fatalf("func %d after %v: %v\n%s", fi, applied, err, mir.Format(f))
		}

		if err := mir.Verify(f); err != nil {
			t.Fatalf("func %d after %v: %v\n%s\n%s", fi, applied, err, before, mir.Format(f))
		}
	}
}

// TestMutatedBytecode runs Insert over mutated bytecode.
func TestMutatedBytecode(t *testing.T) {
	t.Parallel()

	rounds := 3000
	if testing.Short() {
		rounds = 300
	}

	counts := map[string]int{}

	for si, bc := range mirtest.MutationBytecode(t) {
		rng := rand.New(rand.NewPCG(uint64(si), 0x2545f4914f6cdd1d))

		for range rounds {
			insertMutated(t, bc, rng, counts)
		}
	}

	t.Logf("functions: %v", counts)

	if counts["inserted"] == 0 {
		t.Errorf("nothing inserted: %v", counts)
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
		insertMutated(t, bc, rand.New(rand.NewPCG(seed, 0x2545f4914f6cdd1d)), map[string]int{})
	})
}
