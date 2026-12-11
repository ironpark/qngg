package opt

import (
	"strings"
	"testing"

	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/mir/build"
	"github.com/ironpark/qngg/aot/internal/mir/mirtest"
	"github.com/ironpark/qngg/aot/internal/mir/rc"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

// buildFunc compiles src and builds function name in MIR, typed.
func buildFunc(t *testing.T, src, name string) (*mir.Func, *qjsbc.Func) {
	t.Helper()

	file := mirtest.CompileSource(t, src)

	fn := mirtest.FindFunc(file, name)
	if fn == nil {
		t.Fatalf("no function %s", name)
	}

	f, rej := build.Build(fn, build.Options{File: file})
	if rej != nil {
		t.Fatalf("build: %v", rej)
	}

	if err := DCE(f); err != nil {
		t.Fatal(err)
	}

	InferTypes(f, fn)

	return f, fn
}

// monoFeedback gives every get_field/put_field site one own way of shape
// 100+site at slot 16*site, and every call site emptiness as asked.
func monoFeedback(f *mir.Func, emptyCalls bool) *Feedback {
	fb := &Feedback{Sites: make([]SiteFeedback, f.ICCount)}

	for _, s := range f.Sites {
		switch s.Kind {
		case mir.SiteGetField, mir.SiteGetField2, mir.SitePutField:
			fb.Sites[s.Index] = SiteFeedback{State: SiteWays, Ways: []Way{{Shape: 7, SlotOff: uint32(16 * s.Index)}}}
		case mir.SiteCall:
			if emptyCalls {
				fb.Sites[s.Index] = SiteFeedback{State: SiteEmpty}
			} else {
				fb.Sites[s.Index] = SiteFeedback{State: SiteWays}
			}
		default:
		}
	}

	return fb
}

func count(f *mir.Func, op mir.Op) int {
	n := 0

	for _, b := range f.Blocks {
		for _, v := range b.Insts {
			if v.Op == op {
				n++
			}
		}
	}

	return n
}

func countTerm(f *mir.Func, k mir.TermKind) int {
	n := 0

	for _, b := range f.Blocks {
		if b.Term.Kind == k {
			n++
		}
	}

	return n
}

// runO2 speculates and numbers f, verifying after each step and checking
// the RC pass's result.
func runO2(t *testing.T, f *mir.Func, fn *qjsbc.Func, fb *Feedback, o SpecOptions, g GVNOptions) {
	t.Helper()

	if err := Speculate(f, fb, o); err != nil {
		t.Fatalf("speculate: %v", err)
	}

	if err := mir.Verify(f); err != nil {
		t.Fatalf("verify after speculate: %v\n%s", err, mir.Format(f))
	}

	if err := GVN(f, g); err != nil {
		t.Fatalf("gvn: %v", err)
	}

	if err := mir.Verify(f); err != nil {
		t.Fatalf("verify after gvn: %v\n%s", err, mir.Format(f))
	}

	InferTypes(f, fn)

	res, err := rc.Insert(f)
	if err != nil {
		t.Fatalf("rc: %v\n%s", err, mir.Format(f))
	}

	if err := rc.VerifyOwnership(f, res); err != nil {
		t.Fatalf("ownership: %v\n%s", err, mir.Format(f))
	}

	if err := mir.Verify(f); err != nil {
		t.Fatalf("verify after rc: %v\n%s", err, mir.Format(f))
	}
}

func TestSpeculateMonoGuardsShared(t *testing.T) {
	t.Parallel()

	// No op between the reads may change o's shape (a generic + could:
	// valueOf).
	src := `function f(o) { return [o.x, o.y, o.z]; }`

	for _, mode := range []GuardMode{GuardSlow, GuardDeopt} {
		f, fn := buildFunc(t, src, "f")

		var (
			st SpecStats
			gs GVNStats
		)

		runO2(t, f, fn, monoFeedback(f, false), SpecOptions{Mode: mode, Stats: &st}, GVNOptions{Stats: &gs})

		if st.Gets != 3 || count(f, mir.OpLoadSlot) != 3 || count(f, mir.OpGetField) != 3*int(1-mode) {
			t.Errorf("mode %d: %+v, %d loads, %d generic gets\n%s", mode, st, count(f, mir.OpLoadSlot),
				count(f, mir.OpGetField), mir.Format(f))
		}

		// Deopting guards: one shape check for the three reads (the
		// shape of o cannot change between them); slow paths run JS, so
		// each read checks again.
		want := 3
		if mode == GuardDeopt {
			want = 1
		}

		if n := count(f, mir.OpShapeOf); n != want {
			t.Errorf("mode %d: %d shape loads, want %d\n%s", mode, n, want, mir.Format(f))
		}
	}
}

func TestGVNKeepsGuardsAcrossCalls(t *testing.T) {
	t.Parallel()

	src := `function f(o, g) { var a = o.x; g(o); return a + o.x; }`

	for _, ignore := range []bool{false, true} {
		f, fn := buildFunc(t, src, "f")
		runO2(t, f, fn, monoFeedback(f, false), SpecOptions{Mode: GuardDeopt}, GVNOptions{IgnoreRunJS: ignore})

		// The call may change o's shape: two checks, two loads. The
		// mutation (calls write nothing) merges both.
		want := 2
		if ignore {
			want = 1
		}

		if n := count(f, mir.OpShapeOf); n != want {
			t.Errorf("ignoreRunJS=%v: %d shape loads, want %d\n%s", ignore, n, want, mir.Format(f))
		}
	}
}

func TestSpeculatePolyProtoPutGConstPrune(t *testing.T) {
	t.Parallel()

	src := `function f(o, h) { o.w = 1; var r = o.x + o.p + K + C; if (r > 3) h(); return r; }`
	f, fn := buildFunc(t, src, "f")
	fb := &Feedback{Sites: make([]SiteFeedback, f.ICCount)}

	var gets []int

	for _, s := range f.Sites {
		switch s.Kind {
		case mir.SitePutField:
			fb.Sites[s.Index] = SiteFeedback{State: SiteWays, Ways: []Way{{Shape: 7, SlotOff: 0}}}
		case mir.SiteGetField:
			gets = append(gets, s.Index)
		case mir.SiteGetVar:
			fb.Sites[s.Index] = SiteFeedback{State: SiteWays, GConst: &GConst{Value: 3, Cell: 0x1000}}
		case mir.SiteCall:
			fb.Sites[s.Index] = SiteFeedback{State: SiteEmpty}
		default:
		}
	}

	if len(gets) != 2 {
		t.Fatalf("sites %v", f.Sites)
	}

	// o.x: two own ways; o.p: a prototype way.
	fb.Sites[gets[0]] = SiteFeedback{State: SiteWays, Ways: []Way{{Shape: 7, SlotOff: 16}, {Shape: 8, SlotOff: 32}}}
	fb.Sites[gets[1]] = SiteFeedback{State: SiteWays, Ways: []Way{{Shape: 7, SlotOff: 48, Holder: 0x5000, EpochCell: 0x6000}}}

	var st SpecStats

	runO2(t, f, fn, fb, SpecOptions{Mode: GuardDeopt, Prune: true, Stats: &st}, GVNOptions{})

	if st.Gets != 2 || st.PolyGets != 1 || st.ProtoWays != 1 || st.Puts != 1 || st.GConsts != 2 || st.Pruned != 1 {
		t.Errorf("stats %+v", st)
	}

	text := mir.Format(f)
	for _, want := range []string{"storeslot", "loadholderslot", "epochok", "cellvalid", "deopt"} {
		if !strings.Contains(text, want) {
			t.Errorf("no %s in\n%s", want, text)
		}
	}

	if count(f, mir.OpCall) != 0 || count(f, mir.OpGetGlobal) != 0 || count(f, mir.OpGetField) != 0 {
		t.Errorf("generic ops left\n%s", text)
	}

	// The store does not change o's shape: the gets reuse its check.
	if n := count(f, mir.OpShapeOf); n != 1 {
		t.Errorf("%d shape loads\n%s", n, text)
	}
}
