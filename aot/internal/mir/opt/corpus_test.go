package opt

import (
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/mir/build"
	"github.com/ironpark/qngg/aot/internal/mir/mirtest"
	"github.com/ironpark/qngg/aot/internal/mir/rc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
)

// RandomFeedback returns random feedback for f's sites: empty, megamorphic
// or 1..4 ways of a few shapes, own or prototype, with random hints;
// random constants for global reads; empty or not for calls.
func RandomFeedback(rng *rand.Rand, f *mir.Func) *Feedback {
	fb := &Feedback{Sites: make([]SiteFeedback, f.ICCount)}

	for _, s := range f.Sites {
		sf := &fb.Sites[s.Index]

		switch s.Kind {
		case mir.SiteGetField, mir.SiteGetField2, mir.SitePutField, mir.SiteGetLength:
			switch rng.IntN(6) {
			case 0:
				sf.State = SiteEmpty
			case 1:
				sf.State = SiteMega
			default:
				sf.State = SiteWays

				for k := range 1 + rng.IntN(4) {
					w := Way{Shape: uint32(7 + k), SlotOff: uint32(16 * rng.IntN(8)), ValHint: uint8(rng.IntN(8))}
					if rng.IntN(3) == 0 {
						w.Holder, w.EpochCell = 0x5000, uint32(0x6000*rng.IntN(2))
					}

					sf.Ways = append(sf.Ways, w)
				}
			}
		case mir.SiteGetVar:
			sf.State = SiteWays

			switch rng.IntN(4) {
			case 0:
				sf.GConst = &GConst{Value: rtabi.BoxInt32(rng.Int32()), Cell: uint32(rng.IntN(2)) * 0x1000}
			case 1:
				sf.GConst = &GConst{Value: rtabi.BoxFloat64(rng.Float64()), Cell: 0x1000}
			case 2:
				sf.GConst = &GConst{Value: rtabi.JSTrue}
			default:
			}
		case mir.SiteCall:
			sf.State = SiteState(1 + rng.IntN(2))
		default:
		}
	}

	return fb
}

// TestSpeculateCorpus speculates every corpus function the builder
// accepts on random feedback, in both guard modes, numbers it and inserts
// the RC ops, checking mir.Verify after each pass and VerifyOwnership.
func TestSpeculateCorpus(t *testing.T) {
	t.Parallel()

	if testing.Short() {
		t.Skip("corpus")
	}

	var total SpecStats

	var gs GVNStats

	funcs := 0
	rng := rand.New(rand.NewPCG(1, 2))

	for _, cf := range mirtest.LoadCorpus(t) {
		for fi, fn := range cf.File.Funcs() {
			for _, mode := range []GuardMode{GuardSlow, GuardDeopt} {
				f, rej := build.Build(fn, build.Options{File: cf.File})
				if rej != nil {
					break
				}

				name := fmt.Sprintf("%s func %d mode %d", cf.Name, fi, mode)
				funcs++

				if err := DCE(f); err != nil {
					t.Fatal(err)
				}

				InferTypes(f, fn)

				pl := mir.NewPipeline(
					mir.Pass{Name: "speculate", Run: func(f *mir.Func) error {
						return Speculate(f, RandomFeedback(rng, f), SpecOptions{Mode: mode, Prune: true, DeoptLimit: 8, Rearm: 100, Stats: &total})
					}},
					mir.Pass{Name: "gvn", Run: func(f *mir.Func) error { return GVN(f, GVNOptions{Stats: &gs}) }},
					mir.Pass{Name: "types", Run: func(f *mir.Func) error { InferTypes(f, fn); return nil }},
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
	}

	t.Logf("%d functions: %+v, gvn %+v", funcs, total, gs)
}
