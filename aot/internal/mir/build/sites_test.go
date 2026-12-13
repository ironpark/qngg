package build

import (
	"testing"

	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/mir/mirtest"
	"github.com/ironpark/qngg/aot/internal/mir/spec"
)

// cfgSite is one IC site of the ported CFG analysis.
type cfgSite struct {
	index, inst int
	kind        mir.SiteKind
}

// cfgSites lists the IC sites of c in block order, as the feedback planner's
// InspectFuncSites walks them.
func cfgSites(c *funcCFG) []cfgSite {
	var sites []cfgSite

	for _, b := range c.blocks {
		for i := b.start; i < b.end; i++ {
			if ci := &c.insts[i]; ci.icIndex >= 0 {
				sites = append(sites, cfgSite{index: ci.icIndex, inst: i, kind: ci.icKind})
			}
		}
	}

	return sites
}

// TestSiteNumberingMatchesBaseline checks, for every function of the corpus,
// that the ported CFG analysis accepts exactly the functions the planner's
// InspectFuncSites accepts, with the same aot_ic count, and gives every
// feedback planner IC site (get_field, get_field2, put_field, get_var, put_var,
// instanceof, standalone call) the same index at the same cloned
// instruction. The get_length and object literal sites, which
// InspectFuncSites does not list, must take exactly the remaining indices.
// It then checks that every function Build accepts records those sites.
func TestSiteNumberingMatchesBaseline(t *testing.T) {
	t.Parallel()

	var funcs, accepted, sites, built, builtSites, dropped int

	for _, cf := range mirtest.LoadCorpus(t) {
		for fi, fn := range cf.File.Funcs() {
			funcs++

			want, werr := spec.InspectFuncSites(fn)

			var c *funcCFG

			reason, _ := unsupportedReason(fn)
			if reason == "" {
				var err error
				if c, err = buildCFG(fn, false); err != nil {
					reason = err.Error()
				}
			}

			if (werr == nil) != (reason == "") {
				t.Errorf("%s func %d: feedback planner error %v, port %q", cf.Name, fi, werr, reason)

				continue
			}

			if werr != nil {
				continue
			}

			accepted++

			if c.icCount != want.ICCount {
				t.Errorf("%s func %d: ICCount %d, feedback planner %d", cf.Name, fi, c.icCount, want.ICCount)

				continue
			}

			got := cfgSites(c)
			byIndex := map[int]cfgSite{}

			for _, s := range got {
				if _, dup := byIndex[s.index]; dup {
					t.Errorf("%s func %d: IC index %d used twice", cf.Name, fi, s.index)
				}

				byIndex[s.index] = s
			}

			if len(byIndex) != c.icCount {
				t.Errorf("%s func %d: %d distinct sites, ICCount %d", cf.Name, fi, len(byIndex), c.icCount)
			}

			for _, ws := range want.Sites {
				s, ok := byIndex[ws.ICIndex]
				if !ok || s.inst != ws.InstIdx || int(s.kind) != int(ws.Kind) {
					t.Errorf("%s func %d: feedback planner site %d (%v at inst %d), port %+v", cf.Name, fi,
						ws.ICIndex, ws.Kind, ws.InstIdx, s)
				}

				delete(byIndex, ws.ICIndex)
			}

			for _, s := range byIndex {
				if s.kind != mir.SiteGetLength && s.kind != mir.SiteObjectLiteral {
					t.Errorf("%s func %d: site %+v missing from feedback planner", cf.Name, fi, s)
				}
			}

			sites += c.icCount

			f, rej := Build(fn, Options{File: cf.File})
			if rej != nil {
				continue
			}

			built++
			builtSites += len(f.Sites)

			if f.ICCount != c.icCount {
				t.Errorf("%s func %d: MIR ICCount %d, feedback planner %d", cf.Name, fi, f.ICCount, c.icCount)
			}

			dropped += checkBuiltSites(t, cf.Name, fi, f, got, handlerInsts(c))
		}
	}

	if accepted == 0 || built == 0 || sites == 0 {
		t.Errorf("nothing compared: %d accepted, %d built, %d sites", accepted, built, sites)
	}

	t.Logf("site numbering: %d funcs, %d accepted by feedback planner with %d IC sites, all equal; "+
		"%d built by MIR with %d sites, %d dropped in unreachable catch handlers",
		funcs, accepted, sites, built, builtSites, dropped)
}

// checkBuiltSites checks that MIR's sites are among the CFG's (index, inst,
// kind), once each, and that every CFG site outside a catch handler was
// built. It returns the number of handler sites dropped.
func checkBuiltSites(t *testing.T, name string, fi int, f *mir.Func, want []cfgSite, inHandler []bool) int {
	t.Helper()

	byIndex := map[int]cfgSite{}
	for _, s := range want {
		byIndex[s.index] = s
	}

	seen := map[int]bool{}

	for _, s := range f.Sites {
		w, ok := byIndex[s.Index]
		if !ok || w.inst != s.InstIdx || w.kind != s.Kind {
			t.Errorf("%s func %d: MIR site %+v, CFG %+v", name, fi, s, w)
		}

		if seen[s.Index] {
			t.Errorf("%s func %d: MIR site %d listed twice", name, fi, s.Index)
		}

		seen[s.Index] = true
	}

	for _, s := range want {
		if !seen[s.index] && !inHandler[s.inst] {
			t.Errorf("%s func %d: CFG site %+v missing from MIR outside a catch handler", name, fi, s)
		}
	}

	return len(want) - len(seen)
}

// handlerInsts marks the instructions of blocks a catch handler entry
// dominates: the only ones Build may drop (as unreachable when no
// instruction of the try block throws).
func handlerInsts(c *funcCFG) []bool {
	in := make([]bool, len(c.insts))

	for _, b := range c.blocks {
		for x := b; ; x = c.blocks[x.idom] {
			if x.isCatchEntry {
				for i := b.start; i < b.end; i++ {
					in[i] = true
				}

				break
			}

			if x.id == 0 || x.idom == x.id || x.idom < 0 {
				break
			}
		}
	}

	return in
}
