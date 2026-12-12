package opt

import (
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/mir/build"
	"github.com/ironpark/qngg/aot/internal/mir/mirtest"
	"github.com/ironpark/qngg/aot/internal/mir/rc"
)

// TestLoopsCorpus versions the loops of every corpus function the builder
// accepts, after speculation on random feedback and GVN, with random
// slow instructions, checking mir.Verify after each pass, the RC pass and
// VerifyOwnership.
func TestLoopsCorpus(t *testing.T) {
	t.Parallel()

	if testing.Short() {
		t.Skip("corpus")
	}

	var ls LoopStats

	funcs := 0
	rng := rand.New(rand.NewPCG(3, 4))

	for _, cf := range mirtest.LoadCorpus(t) {
		for fi, fn := range cf.File.Funcs() {
			f, rej := build.Build(fn, build.Options{File: cf.File})
			if rej != nil {
				continue
			}

			name := fmt.Sprintf("%s func %d", cf.Name, fi)
			funcs++

			if err := DCE(f); err != nil {
				t.Fatal(err)
			}

			InferTypes(f, fn)

			slow := map[int32]bool{}

			for _, b := range f.Blocks {
				for _, v := range b.Insts {
					if rng.IntN(8) == 0 {
						slow[v.PC] = true
					}
				}
			}

			types := mir.Pass{Name: "types", Run: func(f *mir.Func) error { InferTypes(f, fn); return nil }}
			pl := mir.NewPipeline(
				mir.Pass{Name: "speculate", Run: func(f *mir.Func) error {
					return Speculate(f, RandomFeedback(rng, f), SpecOptions{
						Mode: GuardDeopt, Prune: true, DeoptLimit: 8, Rearm: 100,
					})
				}},
				mir.Pass{Name: "gvn", Run: func(f *mir.Func) error { return GVN(f, GVNOptions{}) }},
				types,
				mir.Pass{Name: "loops", Run: func(f *mir.Func) error {
					return Loops(f, LoopOptions{SlowPCs: slow, DeoptLimit: 8, Rearm: 100, Stats: &ls})
				}},
				mir.Pass{Name: "gvn", Run: func(f *mir.Func) error { return GVN(f, GVNOptions{}) }},
				types,
			)
			pl.Verify = true

			if err := pl.Run(f); err != nil {
				t.Fatalf("%s: %v\n%s", name, err, mir.Format(f))
			}

			res, err := rc.Insert(f)
			if err != nil {
				t.Fatalf("%s: rc: %v\n%s", name, err, mir.Format(f))
			}

			if err := rc.VerifyOwnership(f, res); err != nil {
				t.Fatalf("%s: ownership: %v\n%s", name, err, mir.Format(f))
			}

			if err := mir.Verify(f); err != nil {
				t.Fatalf("%s: verify after rc: %v\n%s", name, err, mir.Format(f))
			}
		}
	}

	t.Logf("%d functions: %+v", funcs, ls)

	if ls.Versioned == 0 {
		t.Error("no loop versioned")
	}
}

// Intrinsic loads dereference guarded pointers. An invariant input may
// be any JS value on entry, including when the loop never runs.
func TestIntrinsicLoadsStayGuarded(t *testing.T) {
	t.Parallel()

	lp := loopPlan{}
	arg := &mir.Value{Op: mir.OpParam}
	for _, v := range []*mir.Value{
		{Op: mir.OpCFuncNe, Args: []*mir.Value{arg}},
		{Op: mir.OpCharCodeAt, Args: []*mir.Value{arg, arg}},
	} {
		if lp.movable(v, 0) {
			t.Errorf("%v may move above its guard", v.Op)
		}
	}
}
