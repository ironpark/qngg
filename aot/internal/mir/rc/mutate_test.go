package rc

import (
	"math/rand/v2"
	"testing"

	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/mir/build"
	"github.com/ironpark/qngg/aot/internal/mir/mirtest"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

// mutationFuncs are the functions the mutation tests break: the golden
// sources and the QuickJS suites.
func mutationFuncs(t *testing.T) []mutationFunc {
	t.Helper()

	var out []mutationFunc

	for _, tc := range goldenSources {
		file := mirtest.CompileSource(t, tc.src)
		out = append(out, mutationFunc{tc.name, file, mirtest.FindFunc(file, tc.fn)})
	}

	for _, cf := range mirtest.LoadCorpus(t) {
		if cf.Group != "quickjs" {
			continue
		}

		for fi, fn := range cf.File.Funcs() {
			out = append(out, mutationFunc{cf.Name + " func " + itoa(fi), cf.File, fn})
		}
	}

	return out
}

type mutationFunc struct {
	name string
	file *qjsbc.File
	fn   *qjsbc.Func
}

// insert builds and inserts mf; ok is false if Build rejects it.
func (mf mutationFunc) insert(t *testing.T) (*mir.Func, *Result, bool) {
	t.Helper()

	f, rej := build.Build(mf.fn, build.Options{File: mf.file})
	if rej != nil {
		return nil, nil, false
	}

	r, err := Insert(f)
	if err != nil {
		t.Fatalf("%s: %v", mf.name, err)
	}

	return f, r, true
}

func opsOf(f *mir.Func, op mir.Op) []*mir.Value {
	var out []*mir.Value

	for _, b := range f.Blocks {
		for _, v := range b.Insts {
			if v.Op == op {
				out = append(out, v)
			}
		}
	}

	return out
}

// dropOp removes the k-th op of kind op from f: a Free, or a Dup whose
// uses take its operand instead (and which the annotations forget, so
// only the ownership error can be reported).
func dropOp(t *testing.T, f *mir.Func, r *Result, op mir.Op, k int) {
	t.Helper()

	v := opsOf(f, op)[k]
	if op == mir.OpDup {
		v.ReplaceAllUsesWith(v.Args[0])
		r.forget(map[*mir.Value]bool{v: true})
	}

	if err := f.RemoveValue(v); err != nil {
		t.Fatal(err)
	}
}

// TestDropRCOp removes one inserted Dup or Free at a time (a few per
// function): VerifyOwnership must reject every such function.
func TestDropRCOp(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewPCG(1, 2))
	tried := map[mir.Op]int{}

	for _, mf := range mutationFuncs(t) {
		f, _, ok := mf.insert(t)
		if !ok {
			continue
		}

		for _, op := range []mir.Op{mir.OpDup, mir.OpFree} {
			n := len(opsOf(f, op))

			for _, k := range sample(rng, n, 4) {
				g, r, _ := mf.insert(t)
				dropOp(t, g, r, op, k)
				tried[op]++

				if VerifyOwnership(g, r) == nil {
					t.Errorf("%s: dropping %v %d of %d passes:\n%s", mf.name, op, k, n, mir.Format(g))
				}
			}
		}
	}

	t.Logf("dropped: %v", tried)

	if tried[mir.OpDup] < 100 || tried[mir.OpFree] < 100 {
		t.Errorf("too few mutations: %v", tried)
	}
}

// sample returns up to m distinct indexes below n.
func sample(rng *rand.Rand, n, m int) []int {
	p := rng.Perm(n)

	return p[:min(n, m)]
}

// TestDropUnwindEntry removes one entry from an exit annotation:
// VerifyOwnership must reject it.
func TestDropUnwindEntry(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewPCG(3, 4))
	tried := 0

	for _, mf := range mutationFuncs(t) {
		f, r, ok := mf.insert(t)
		if !ok {
			continue
		}

		var sites []*mir.Value

		for _, b := range f.Blocks {
			for _, v := range b.Insts {
				if len(r.unwind[v]) > 0 {
					sites = append(sites, v)
				}
			}
		}

		for _, k := range sample(rng, len(sites), 3) {
			v := sites[k]
			old := r.unwind[v]
			j := rng.IntN(len(old))
			r.unwind[v] = append(append([]*mir.Value(nil), old[:j]...), old[j+1:]...)
			tried++

			if VerifyOwnership(f, r) == nil {
				t.Errorf("%s: dropping %v from the unwind set of %v passes", mf.name, old[j], v)
			}

			r.unwind[v] = old
		}

		var terms []*mir.Block

		for _, b := range f.Blocks {
			if len(r.termUnwind[b]) > 0 {
				terms = append(terms, b)
			}
		}

		for _, b := range terms {
			old := r.termUnwind[b]
			r.termUnwind[b] = old[1:]
			tried++

			if VerifyOwnership(f, r) == nil {
				t.Errorf("%s: dropping %v from the unwind set of %v passes", mf.name, old[0], b)
			}

			r.termUnwind[b] = old
		}

		if err := VerifyOwnership(f, r); err != nil {
			t.Fatalf("%s: restored: %v", mf.name, err)
		}
	}

	t.Logf("dropped %d unwind entries", tried)

	if tried < 100 {
		t.Errorf("too few mutations: %d", tried)
	}
}

// TestCorruptOpTable flips the ownership of one operand of an op in the
// table, either while VerifyOwnership checks a function inserted with the
// right table or while Insert runs: every function where the op has a
// tracked operand must fail. It changes mir.OpTable, so it is not
// parallel (the parallel tests of the package start after it).
func TestCorruptOpTable(t *testing.T) {
	funcs := mutationFuncs(t)

	cases := []struct {
		op    mir.Op
		index int
	}{
		{mir.OpCall, 0},       // Consume -> Borrow
		{mir.OpPutField, 1},   // Consume -> Borrow
		{mir.OpGetField, 0},   // Borrow -> Consume
		{mir.OpGetElem, 0},    // Borrow -> Consume
		{mir.OpCallMethod, 1}, // Consume -> Borrow
	}

	for _, tc := range cases {
		info := &mir.OpTable[tc.op]
		orig := info.Own
		bad := make([]mir.Own, max(len(orig), tc.index+2))

		for i := range bad {
			bad[i] = info.OperandOwn(i)
		}

		bad[tc.index] ^= 1 // Borrow <-> Consume

		corrupt := func() { info.Own = bad }
		restore := func() { info.Own = orig }

		t.Cleanup(restore)

		for _, afterInsert := range []bool{true, false} {
			hit := 0

			for _, mf := range funcs {
				if !afterInsert {
					corrupt()
				}

				f, r, ok := mf.insert(t)

				if afterInsert {
					corrupt()
				} else {
					restore()
				}

				if ok && hasTracked(f, tc.op, tc.index) {
					hit++

					if VerifyOwnership(f, r) == nil {
						t.Errorf("%v operand %d corrupted (after insert %v): %s passes", tc.op, tc.index, afterInsert, mf.name)
					}
				}

				restore()
			}

			if hit == 0 {
				t.Errorf("%v operand %d: no function uses it", tc.op, tc.index)
			}
		}
	}
}

// hasTracked reports whether f has an op whose operand i is tracked.
func hasTracked(f *mir.Func, op mir.Op, i int) bool {
	for _, v := range opsOf(f, op) {
		if i < len(v.Args) && KindOf(v.Args[i]) != KindNone {
			return true
		}
	}

	return false
}
