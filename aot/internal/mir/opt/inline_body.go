package opt

import (
	"slices"

	"github.com/ironpark/qngg/aot/internal/mir"
)

// Generic ops in bodies to inline (M4.5): an inlined body never throws or
// runs JavaScript (inline.go), so the generic ops Tier 1.5 inlines on
// their fast cases (a fast array's length and elements) become those
// cases behind guards that deopt at the op, which a multi-frame deopt
// resumes in the inlined frames; and the property sites that never ran
// (their inline cache is empty: a cold branch of the body) deopt, as
// Speculate prunes calls that never ran.

// BodyOptions configures InlineBodyOps.
type BodyOptions struct {
	// Feedback is the body's own (its IC sites').
	Feedback *Feedback
	// DeoptLimit and Rearm configure the deopts' OpDeoptCount (see
	// SpecOptions).
	DeoptLimit, Rearm uint32
	// Stats, if set, counts what was done.
	Stats *BodyStats
	// NoArrayCheck is a mutation for tests: lengths and elements are
	// read without checking that the receiver is a fast array.
	NoArrayCheck bool
}

// BodyStats counts what InlineBodyOps did.
type BodyStats struct {
	// Lengths and Elems count the array lengths and element loads
	// guarded, Equalities the == and != guarded to compare numbers, or
	// objects or nullish values, Pruned the property sites made deopts.
	Lengths, Elems, Equalities, Pruned int
}

// InlineBodyOps rewrites the generic ops of f, a callee to inline, that
// guards can make effect-free: get_length and get_array_el of a fast
// array, == and != of numbers or of objects or nullish values, and
// property sites that never ran. Each needs a state a guard
// may resume at (mir.Guardable, the checkpoint invariant). f is Finalized
// when anything changed.
func InlineBodyOps(f *mir.Func, o BodyOptions) error {
	st := o.Stats
	if st == nil {
		st = &BodyStats{}
	}

	var todo []*mir.Value

	for _, b := range f.Blocks {
		for _, v := range b.Insts {
			switch {
			case v.Op == mir.OpGetLength, v.Op == mir.OpGetElem, eqGuard(v) != 0:
			case v.Site >= 0 && prunableSite(v) && o.Feedback.Site(v.Site).State == SiteEmpty:
			default:
				continue
			}

			todo = append(todo, v)
		}
	}

	n := 0

	for _, v := range todo {
		b := v.Block
		if b == nil || v.State == nil || !mir.Guardable(v.State) ||
			!mir.CheckpointClear(f, b, slices.Index(b.Insts, v), v.State) {
			continue
		}

		bo := bodyRewriter{f: f, o: &o}

		switch v.Op {
		case mir.OpGetLength:
			bo.length(v)

			st.Lengths++
		case mir.OpGetElem:
			if v.Args[1].Type&mir.TInt32 == 0 {
				continue
			}

			bo.elem(v)

			st.Elems++
		case mir.OpCompare:
			bo.eq(v, eqGuard(v))

			st.Equalities++
		default:
			splitBefore(f, b, slices.Index(b.Insts, v))
			clearTerm(b)
			bo.endDeopt(b, v)

			st.Pruned++
		}

		n++
	}

	if n == 0 {
		return nil
	}

	return mir.Finalize(f) //nolint:wrapcheck // the pipeline names the pass
}

// prunableSite reports whether v, an op with an IC site, is a property
// access whose empty cache means it never ran (calls are Speculate's;
// get_length's cache stays empty on arrays).
func prunableSite(v *mir.Value) bool {
	switch v.Op {
	case mir.OpGetField, mir.OpPutField, mir.OpGetGlobal, mir.OpGetGlobalUndef:
		return true
	default:
		return false
	}
}

type bodyRewriter struct {
	f *mir.Func
	o *BodyOptions
}

// endDeopt ends b, which has no terminator, with a counted deopt at v's
// state.
func (r *bodyRewriter) endDeopt(b *mir.Block, v *mir.Value) {
	if r.o.DeoptLimit != 0 {
		c := b.NewValue(mir.OpDeoptCount, int64(max(r.o.Rearm, 1))|int64(r.o.DeoptLimit)<<32)
		c.PC = v.PC
	}

	b.SetTerm(mir.Term{Kind: mir.TermDeopt, State: r.f.CopyState(v.State), PC: v.PC, Site: -1})
}

// guard makes cond, computed by the values mk appends to v's block before
// v, a guard deopting at v when false: v and what follows it move to a
// new block, which it returns.
func (r *bodyRewriter) guard(v *mir.Value, mk func(b *mir.Block) *mir.Value) *mir.Block {
	b := v.Block
	rest := splitBefore(r.f, b, slices.Index(b.Insts, v))
	clearTerm(b)

	cond := mk(b)

	d := r.f.NewBlock()
	d.PC = v.PC
	r.endDeopt(d, v)
	setBranch(b, cond, rest, d, v.PC)

	return rest
}

func (r *bodyRewriter) at(b *mir.Block, v *mir.Value, op mir.Op, aux int64, args ...*mir.Value) *mir.Value {
	x := b.InsertValueAt(slices.Index(b.Insts, v), op, aux, args...)
	x.PC = v.PC

	return x
}

func (r *bodyRewriter) val(b *mir.Block, v *mir.Value, op mir.Op, aux int64, args ...*mir.Value) *mir.Value {
	x := b.NewValue(op, aux, args...)
	x.PC = v.PC

	return x
}

// arrayGuard guards that a is a fast array before v and returns the
// block v is in then.
func (r *bodyRewriter) arrayGuard(v, a *mir.Value) *mir.Block {
	if r.o.NoArrayCheck {
		return v.Block
	}

	return r.guard(v, func(b *mir.Block) *mir.Value { return r.val(b, v, mir.OpArrayFastOK, 0, a) })
}

// length makes x.length (v) the length of fast array x.
func (r *bodyRewriter) length(v *mir.Value) {
	x := v.Args[0]
	rest := r.arrayGuard(v, x)

	n := r.at(rest, v, mir.OpArrayLength, 0, x)
	n.Type = mir.TNumber
	r.replace(v, n)
}

// elem makes a[k] (v) element k of fast array a, an int32 in bounds.
func (r *bodyRewriter) elem(v *mir.Value) {
	a, k := v.Args[0], v.Args[1]

	// Each guard splits v's block: v ends in the last one's.
	r.arrayGuard(v, a)

	if k.Type&^mir.TInt32 != 0 {
		r.guard(v, func(b *mir.Block) *mir.Value { return r.val(b, v, mir.OpTagIn, int64(mir.TInt32), k) })
	}

	var k32 *mir.Value

	rest := r.guard(v, func(b *mir.Block) *mir.Value {
		k32 = r.val(b, v, mir.OpUnboxInt32, 0, k)
		cnt := r.val(b, v, mir.OpArrayCount, 0, a)

		return r.val(b, v, mir.OpIndexOK, 0, k32, cnt)
	})

	vals := r.at(rest, v, mir.OpArrayValues, 0, a)
	x := r.at(rest, v, mir.OpLoadElem, 0, a, vals, k32)
	x.Type = mir.TJS
	r.replace(v, x)
}

// eq guards that both operands of == or != v are of types ts (numbers,
// or objects or nullish values), which it then compares without running
// JavaScript.
func (r *bodyRewriter) eq(v *mir.Value, ts mir.TypeSet) {
	for k, a := range v.Args {
		if a.Type&^ts == 0 {
			continue
		}

		rest := r.guard(v, func(b *mir.Block) *mir.Value { return r.val(b, v, mir.OpTagIn, int64(ts), a) })

		as := r.at(rest, v, mir.OpAssume, int64(ts), a)
		as.Type = a.Type & ts
		v.SetArg(k, as)
	}
}

// replace replaces v with x and removes v.
func (r *bodyRewriter) replace(v, x *mir.Value) {
	v.ReplaceAllUsesWith(x)
	_ = r.f.RemoveValue(v)
}
