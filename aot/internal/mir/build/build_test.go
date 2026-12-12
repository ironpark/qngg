package build

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/mir/mirtest"
)

// coverage counts functions and bytecode instructions accepted.
type coverage struct {
	funcs, accepted   int
	insts, instsBuilt int
	reasons           map[string][2]int // key -> functions, instructions
}

func (c *coverage) add(n int, rej *Reject) {
	c.funcs++
	c.insts += n

	if rej == nil {
		c.accepted++
		c.instsBuilt += n

		return
	}

	if c.reasons == nil {
		c.reasons = map[string][2]int{}
	}

	r := c.reasons[rej.Key()]
	c.reasons[rej.Key()] = [2]int{r[0] + 1, r[1] + n}
}

func (c *coverage) String() string {
	var sb strings.Builder

	fmt.Fprintf(&sb, "functions %d/%d (%.1f%%), instructions %d/%d (%.1f%%)", c.accepted, c.funcs,
		pct(c.accepted, c.funcs), c.instsBuilt, c.insts, pct(c.instsBuilt, c.insts))

	keys := slices.SortedFunc(maps.Keys(c.reasons), func(a, b string) int {
		return cmp.Or(cmp.Compare(c.reasons[b][1], c.reasons[a][1]), cmp.Compare(a, b))
	})

	for k, key := range keys {
		if k == 12 {
			break
		}

		r := c.reasons[key]
		fmt.Fprintf(&sb, "\n    %-36s %6d funcs %9d insts", key, r[0], r[1])
	}

	return sb.String()
}

func pct(a, b int) float64 {
	if b == 0 {
		return 0
	}

	return 100 * float64(a) / float64(b)
}

// TestBuildCorpus builds every function of the corpus: Build must not
// panic, every built function must pass mir.Verify, and no state may follow
// an observable write of its own instruction.
func TestBuildCorpus(t *testing.T) {
	t.Parallel()

	total := &coverage{}
	groups := map[string]*coverage{}

	for _, cf := range mirtest.LoadCorpus(t) {
		g := groups[cf.Group]
		if g == nil {
			g = &coverage{}
			groups[cf.Group] = g
		}

		for fi, fn := range cf.File.Funcs() {
			f, rej := Build(fn, Options{File: cf.File})
			g.add(len(fn.Insts), rej)
			total.add(len(fn.Insts), rej)

			if rej != nil {
				if rej.Reason == ReasonInternal || rej.Reason == ReasonBadBytecode || rej.Reason == ReasonMarkerAsValue {
					t.Errorf("%s func %d: %v", cf.Name, fi, rej)
				}

				continue
			}

			if err := mir.Verify(f); err != nil {
				t.Errorf("%s func %d: %v", cf.Name, fi, err)
			}

			if v := writeBeforeState(f); v != nil {
				t.Errorf("%s func %d: %v writes before the state of a later op of its instruction", cf.Name, fi, v)
			}
		}
	}

	for _, name := range slices.Sorted(maps.Keys(groups)) {
		t.Logf("%s: %v", name, groups[name])
	}

	t.Logf("total: %v", total)

	// Floors well below today's coverage (Octane 95.6% of functions,
	// everything 99.5% with the Web Tooling bundles, 89.9% without them,
	// as in CI), so a regression that rejects much cannot pass.
	totalFloor := 85.0
	if groups["webtooling"] != nil {
		totalFloor = 90
	}
	if o := groups["octane"]; pct(o.accepted, o.funcs) < 90 || pct(total.accepted, total.funcs) < totalFloor {
		t.Errorf("coverage fell: octane %v; total %v", o, total)
	}
}

// writeBeforeState returns an op with observable writes that precedes,
// within the ops of one instruction in a block, an op carrying a ResumeAt
// state: none may, so that every O0 state is also valid for a guard
// (Verify checks this for guards only).
func writeBeforeState(f *mir.Func) *mir.Value {
	for _, b := range f.Blocks {
		for i, v := range b.Insts {
			if v.State == nil || v.State.Mode != mir.ResumeAt || v.State.Entry {
				continue
			}

			for k := i - 1; k >= 0 && b.Insts[k].PC == v.PC; k-- {
				if b.Insts[k].Info().ObservableWrites() != 0 {
					return b.Insts[k]
				}
			}
		}
	}

	return nil
}

// TestO0NestedPhis exercises lazy reads through nested loop headers.
// With no state uses to force early reads, simplifying the inner phis
// used to leave references to removed phis in the outer loop.
func TestO0NestedPhis(t *testing.T) {
	t.Parallel()
	file := mirtest.CompileSource(t, `
 function scan(text,limit) {
  let pos=0,depth=0,indent=0,out="";
  while(depth<limit) {
   let i=pos, n=indent;
   while(text[i]===" " || text[i]==="\t") {n++; i++;}
   if(text[i]!==">") break;
   out+=text[i]; depth++; pos=i+1; indent=n+1;
  }
  if(!depth)return text;
  let tail="";
  while(text[pos]===" " || text[pos]==="\t") { tail+=text[pos++]; }
  return out+tail+indent;
 }`)
	fn := mirtest.FindFunc(file, "scan")
	f, rej := Build(fn, Options{O0: true})
	if rej != nil {
		t.Fatal(rej)
	}
	if err := mir.Verify(f); err != nil {
		t.Fatal(err)
	}
	for _, s := range f.States {
		if !s.StackOnly || mir.Guardable(s) || len(s.Args)+len(s.Vars) != 0 {
			t.Fatalf("O0 state %d: expected a non-resumable stack-only state", s.ID)
		}
		for i := range s.NumSlots() {
			if s.Slot(i).V != nil {
				t.Fatalf("O0 state %d: slot %d retains a value", s.ID, i)
			}
		}
	}
}
