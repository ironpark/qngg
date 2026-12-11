package rc

import (
	"maps"
	"slices"
	"testing"

	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/mir/build"
	"github.com/ironpark/qngg/aot/internal/mir/mirtest"
	"github.com/ironpark/qngg/aot/internal/mir/opt"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

// insertChecked builds fn, inserts the RC ops and checks the result with
// VerifyOwnership and mir.Verify. It returns nil if Build rejects fn. With
// typed, the O0 passes before RC run first (opt.DropStateValues, DCE and
// opt.InferTypes).
func insertChecked(t testing.TB, file *qjsbc.File, fn *qjsbc.Func, name string, typed bool) (*mir.Func, *Result) {
	t.Helper()

	f, rej := build.Build(fn, build.Options{File: file})
	if rej != nil {
		return nil, nil
	}

	if typed {
		if err := mir.NewPipeline(opt.DropStateValuesPass, mir.DCEPass).Run(f); err != nil {
			t.Errorf("%s: %v", name, err)

			return nil, nil
		}

		opt.InferTypes(f, fn)
	}

	before := mir.Format(f)

	r, err := Insert(f)
	if err != nil {
		t.Errorf("%s: Insert: %v\n%s", name, err, before)

		return nil, nil
	}

	if err := VerifyOwnership(f, r); err != nil {
		t.Errorf("%s: %v\n%s\n%s", name, err, before, mir.Format(f))

		return nil, nil
	}

	if err := mir.Verify(f); err != nil {
		t.Errorf("%s: %v\n%s", name, err, mir.Format(f))

		return nil, nil
	}

	return f, r
}

// TestCorpus runs build, Insert, VerifyOwnership and mir.Verify over the
// whole corpus and reports the counts, on the built functions ("raw") and
// after the O0 passes that precede RC ("o0": state values dropped, DCE,
// type propagation).
func TestCorpus(t *testing.T) {
	t.Parallel()

	for _, typed := range []bool{false, true} {
		name := "raw"
		if typed {
			name = "o0"
		}

		t.Run(name, func(t *testing.T) {
			t.Parallel()
			corpusCounts(t, typed)
		})
	}
}

func corpusCounts(t *testing.T, typed bool) {

	groups := map[string]*Stats{}
	funcs := map[string]int{}

	for _, cf := range mirtest.LoadCorpus(t) {
		g := groups[cf.Group]
		if g == nil {
			g = &Stats{}
			groups[cf.Group] = g
		}

		for fi, fn := range cf.File.Funcs() {
			f, r := insertChecked(t, cf.File, fn, cf.Name+" func "+itoa(fi), typed)
			if f == nil {
				continue
			}

			funcs[cf.Group]++
			g.Add(r.Stats)

			if t.Failed() {
				return
			}
		}
	}

	var total Stats

	for _, name := range slices.Sorted(maps.Keys(groups)) {
		s := groups[name]
		total.Add(*s)
		t.Logf("%-10s %6d funcs: %v", name, funcs[name], s)
	}

	t.Logf("%-10s %6s        %v", "total", "", &total)

	if total.Cancelled != 0 {
		t.Errorf("%d Dup/Free pairs cancelled; Insert should not make them", total.Cancelled)
	}
}
