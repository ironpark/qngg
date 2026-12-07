package ir_test

import (
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/ir/irtest"
)

// deadInputs builds a merge block with phis whose middle input comes from a
// block that is unreachable (it only has an edge from another dead block),
// and a loop header whose back edge is the only live input besides entry.
//
//	entry: branch c -> left, right
//	left:  jump join
//	dead0: jump dead1          (unreachable)
//	dead1: jump join           (unreachable)
//	right: jump join
//	join:  x = phi(left: 1, dead1: 2, right: 3); return x
func deadInputs() (*irtest.Builder, map[string]*ir.Block, *ir.Value) {
	b := irtest.New(0, "dead", []ir.Type{ir.Number}, ir.Number)
	entry, left, dead0, dead1, right, join := b.Block(), b.Block(), b.Block(), b.Block(), b.Block(), b.Block()
	c := b.Op(entry, ir.OpToBool, b.Param(entry, 0))
	one, two, three := b.Num(entry, 1), b.Num(entry, 2), b.Num(entry, 3)
	irtest.Branch(entry, c, left, right)
	irtest.Jump(left, join)
	irtest.Jump(dead0, dead1)
	irtest.Jump(dead1, join)
	irtest.Jump(right, join)

	b.Num(dead0, 42) // values of dead blocks disappear
	x := b.Phi(join, ir.Number, one, two, three)
	irtest.Return(join, x)

	return b, map[string]*ir.Block{
		"entry": entry, "left": left, "dead0": dead0, "dead1": dead1, "right": right, "join": join,
	}, x
}

func TestFinalizeDropsUnreachable(t *testing.T) {
	t.Parallel()

	b, blk, x := deadInputs()
	f := b.F
	mustFinalize(t, f)
	mustVerify(t, f, nil)

	want := []*ir.Block{blk["entry"], blk["left"], blk["right"], blk["join"]}
	if !slices.Equal(f.Blocks, want) {
		t.Fatalf("blocks after Finalize:\n%s", ir.Format(f))
	}

	join := blk["join"]
	if !slices.Equal(join.Preds, []*ir.Block{blk["left"], blk["right"]}) {
		t.Fatalf("join preds %v", join.Preds)
	}

	if len(x.Args) != 2 || x.Args[0].Num != 1 || x.Args[1].Num != 3 {
		t.Fatalf("phi operands after Finalize: %s", ir.Format(f))
	}

	if f.NumValues != 6 { // param, tobool, three constants and the phi; dead0's constant is gone
		t.Fatalf("NumValues = %d:\n%s", f.NumValues, ir.Format(f))
	}

	ids := map[int]bool{}

	for i, bb := range f.Blocks {
		if bb.ID != i {
			t.Fatalf("Blocks[%d].ID = %d", i, bb.ID)
		}

		for _, list := range [2][]*ir.Value{bb.Phis, bb.Insts} {
			for _, v := range list {
				if v.ID < 0 || v.ID >= f.NumValues || ids[v.ID] || v.Block != bb {
					t.Fatalf("bad value numbering:\n%s", ir.Format(f))
				}

				ids[v.ID] = true
			}
		}
	}

	if len(ids) != f.NumValues {
		t.Fatalf("NumValues = %d, %d values", f.NumValues, len(ids))
	}
}

// TestFinalizeStaleEdges: a front end that turns a block into a bail after
// wiring its edges leaves stale Succs and Preds behind; Finalize clears the
// former and prunes the latter with their phi operands.
func TestFinalizeStaleEdges(t *testing.T) {
	t.Parallel()

	b := irtest.New(0, "stale", []ir.Type{ir.Number}, ir.Number)
	entry, tdz, ok, join := b.Block(), b.Block(), b.Block(), b.Block()
	n := b.Param(entry, 0)
	irtest.Branch(entry, b.Op(entry, ir.OpToBool, n), tdz, ok)
	irtest.Jump(tdz, join)
	irtest.Jump(ok, join)
	x := b.Phi(join, ir.Number, b.Num(entry, 1), n)
	irtest.Return(join, x)
	irtest.Bail(tdz, ir.BailTDZ) // tdz.Succs still says join

	mustFinalize(t, b.F)
	mustVerify(t, b.F, nil)

	if tdz.Succs != nil {
		t.Fatalf("bail block keeps successors %v", tdz.Succs)
	}

	if !slices.Equal(join.Preds, []*ir.Block{ok}) || len(x.Args) != 1 || x.Args[0] != n {
		t.Fatalf("stale edge not pruned:\n%s", ir.Format(b.F))
	}
}

// TestFinalizeOrderIndependent: the canonical form depends only on the
// graph, the order of each block's Succs and Preds and the value lists, not
// on the input order of non-entry blocks.
func TestFinalizeOrderIndependent(t *testing.T) {
	t.Parallel()

	var want string

	rng := rand.New(rand.NewPCG(9, 10))

	for i := range 50 {
		fx := newFixtureUnfinalized()
		bs := fx.F.Blocks[1:]
		rng.Shuffle(len(bs), func(i, j int) { bs[i], bs[j] = bs[j], bs[i] })

		mustFinalize(t, fx.F)

		got := ir.Format(fx.F)
		if i == 0 {
			want = got
		} else if got != want {
			t.Fatalf("Finalize depends on block order:\n%s\nvs\n%s", got, want)
		}
	}
}

// newFixtureUnfinalized builds a nested loop with an inner diamond and an
// unreachable block, without finalizing it.
func newFixtureUnfinalized() *irtest.Builder {
	b := irtest.New(0, "nest", []ir.Type{ir.Number}, ir.Number)
	entry, oh, ih, ib, l, r, ij, ol, exit, dead := b.Block(), b.Block(), b.Block(), b.Block(),
		b.Block(), b.Block(), b.Block(), b.Block(), b.Block(), b.Block()
	n := b.Param(entry, 0)
	zero, one := b.Num(entry, 0), b.Num(entry, 1)
	irtest.Jump(entry, oh)

	i := b.Phi(oh, ir.Number)
	irtest.Branch(oh, b.Op(oh, ir.OpLt, i, n), ih, exit)

	j := b.Phi(ih, ir.Number)
	irtest.Branch(ih, b.Op(ih, ir.OpLt, j, i), ib, ol)
	irtest.Branch(ib, b.Op(ib, ir.OpToBool, j), l, r)
	irtest.Jump(l, ij)
	irtest.Jump(r, ij)
	irtest.Jump(dead, ij)

	k := b.Phi(ij, ir.Number, one, zero, n)
	j2 := b.Op(ij, ir.OpAdd, j, k)
	irtest.Jump(ij, ih)

	i2 := b.Op(ol, ir.OpAdd, i, one)
	irtest.Jump(ol, oh)

	i.Args = []*ir.Value{zero, i2}
	j.Args = []*ir.Value{zero, j2}
	irtest.Return(exit, i)
	irtest.Return(dead, nil)

	return b
}

func TestFinalizeIdempotent(t *testing.T) {
	t.Parallel()

	b := newFixtureUnfinalized()
	mustFinalize(t, b.F)
	mustVerify(t, b.F, nil)
	once := ir.Format(b.F)

	mustFinalize(t, b.F)

	if twice := ir.Format(b.F); twice != once {
		t.Fatalf("second Finalize changed the function:\n%s\nvs\n%s", once, twice)
	}
}

// TestFinalizeCanonicalOrder pins the documented order: each block is
// followed by the subtree of its first successor, so loop bodies come
// before loop exits and then-blocks before else-blocks.
func TestFinalizeCanonicalOrder(t *testing.T) {
	t.Parallel()

	b := irtest.New(0, "order", []ir.Type{ir.Number}, ir.Undef)
	entry, h, exit, body, els, then := b.Block(), b.Block(), b.Block(), b.Block(), b.Block(), b.Block()
	c := b.Op(entry, ir.OpToBool, b.Param(entry, 0))
	irtest.Jump(entry, h)
	irtest.Branch(h, c, body, exit)
	irtest.Branch(body, c, then, els)
	irtest.Jump(then, h)
	irtest.Jump(els, h)
	irtest.Return(exit, nil)
	mustFinalize(t, b.F)

	if want := []*ir.Block{entry, h, body, then, els, exit}; !slices.Equal(b.F.Blocks, want) {
		t.Fatalf("order:\n%s", ir.Format(b.F))
	}
}

// TestFinalizeUnreachableNotInspected: a dead block may be half built.
func TestFinalizeUnreachableNotInspected(t *testing.T) {
	t.Parallel()

	b := irtest.New(0, "halfbuilt", nil, ir.Undef)
	entry, dead := b.Block(), b.Block()
	irtest.Return(entry, nil)

	dead.Insts = []*ir.Value{nil}
	dead.Succs = []*ir.Block{nil, nil, {}}

	mustFinalize(t, b.F)
	mustVerify(t, b.F, nil)

	if len(b.F.Blocks) != 1 {
		t.Fatalf("dead block kept:\n%s", ir.Format(b.F))
	}
}

func TestFinalizeErrors(t *testing.T) {
	t.Parallel()

	type mk = func() *ir.Func

	// diamond: entry -> l, r -> j; j has a phi.
	diamond := func(edit func(entry, l, r, j *ir.Block, phi *ir.Value)) mk {
		return func() *ir.Func {
			b := irtest.New(0, "diamond", []ir.Type{ir.Number}, ir.Number)
			entry, l, r, j := b.Block(), b.Block(), b.Block(), b.Block()
			x := b.Param(entry, 0)
			irtest.Branch(entry, b.Op(entry, ir.OpToBool, x), l, r)
			irtest.Jump(l, j)
			irtest.Jump(r, j)
			phi := b.Phi(j, ir.Number, x, x)
			irtest.Return(j, phi)

			if edit != nil {
				edit(entry, l, r, j, phi)
			}

			return b.F
		}
	}

	cases := []struct {
		name string
		f    mk
		want string
	}{
		{"no blocks", func() *ir.Func { return &ir.Func{Name: "empty"} }, "no blocks"},
		{"nil block", func() *ir.Func {
			f := diamond(nil)()
			f.Blocks[2] = nil

			return f
		}, "Blocks[2] is nil"},
		{"block listed twice", func() *ir.Func {
			f := diamond(nil)()
			f.Blocks[3] = f.Blocks[1]

			return f
		}, "are the same block"},
		{"no terminator", diamond(func(_, l, _, _ *ir.Block, _ *ir.Value) { l.Term.Kind = ir.TermInvalid }), "has no terminator"},
		{"unknown terminator", diamond(func(_, l, _, _ *ir.Block, _ *ir.Value) { l.Term.Kind = 77 }), "unknown terminator kind 77"},
		{"jump without target", diamond(func(_, l, _, _ *ir.Block, _ *ir.Value) { l.Succs = nil }), "has 0 successors, want 1"},
		{"jump with two targets", diamond(func(_, l, r, _ *ir.Block, _ *ir.Value) {
			l.Succs = append(l.Succs, r)
		}), "has 2 successors, want 1"},
		{"branch with one target", diamond(func(entry, _, _, _ *ir.Block, _ *ir.Value) {
			entry.Succs = entry.Succs[:1]
		}), "has 1 successors, want 2"},
		{"branch to the same block", diamond(func(entry, l, _, _ *ir.Block, _ *ir.Value) {
			entry.Succs[1] = l
		}), "both branch targets"},
		{"nil target", diamond(func(_, l, _, _ *ir.Block, _ *ir.Value) { l.Succs[0] = nil }), "successor 0 is nil"},
		{"foreign target", diamond(func(_, l, _, _ *ir.Block, _ *ir.Value) {
			l.Succs[0] = &ir.Block{ID: 99, Term: ir.Term{Kind: ir.TermReturn}}
		}), "is not in Blocks"},
		{"nil predecessor", diamond(func(_, _, _, j *ir.Block, phi *ir.Value) {
			j.Preds = append(j.Preds, nil)
			phi.Args = append(phi.Args, phi.Args[0])
		}), "Preds[2] is nil"},
		{"predecessor listed twice", diamond(func(_, l, _, j *ir.Block, phi *ir.Value) {
			j.Preds = append(j.Preds, l)
			phi.Args = append(phi.Args, phi.Args[0])
		}), "twice"},
		{"edge missing from Preds", diamond(func(_, _, _, j *ir.Block, phi *ir.Value) {
			j.Preds = j.Preds[:1]
			phi.Args = phi.Args[:1]
		}), "is missing from the target's Preds"},
		{"phi arity", diamond(func(_, _, _, _ *ir.Block, phi *ir.Value) {
			phi.Args = phi.Args[:1]
		}), "1 operands for 2 predecessors"},
		{"nil phi", diamond(func(_, _, _, j *ir.Block, _ *ir.Value) { j.Phis[0] = nil }), "Phis[0] is nil"},
		{"nil inst", diamond(func(_, l, _, _ *ir.Block, _ *ir.Value) { l.Insts = []*ir.Value{nil} }), "Insts[0] is nil"},
		{"value in two blocks", diamond(func(entry, l, _, _ *ir.Block, _ *ir.Value) {
			l.Insts = append(l.Insts, entry.Insts[0])
		}), "is listed in both"},
		{"loop to the entry", diamond(func(entry, _, _, j *ir.Block, _ *ir.Value) {
			irtest.Jump(j, entry)
		}), "the entry"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := tc.f()
			before := snapshot(f)

			err := ir.Finalize(f)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Finalize = %v, want an error mentioning %q", err, tc.want)
			}

			if after := snapshot(f); after != before {
				t.Fatalf("Finalize modified the function before failing:\n%s\nvs\n%s", before, after)
			}
		})
	}

	if err := ir.Finalize(nil); err == nil {
		t.Fatal("Finalize(nil) succeeded")
	}
}

// snapshot captures what Finalize may change: the block list and IDs,
// edges (Format prints Preds and the terminators' targets), phi operands,
// value IDs and Value.Block.
func snapshot(f *ir.Func) string {
	var sb strings.Builder

	sb.WriteString(ir.Format(f))

	for _, b := range f.Blocks {
		if b == nil {
			continue
		}

		for _, list := range [2][]*ir.Value{b.Phis, b.Insts} {
			for _, v := range list {
				if v != nil && v.Block != b {
					sb.WriteString(" moved")
				}
			}
		}
	}

	return sb.String()
}
