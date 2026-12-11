package opt

import (
	"fmt"
	"slices"

	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/rtabi"
)

// Constructor templates (M4d): a new expression whose constructor only
// assigns its arguments and constants to properties of this (Tier 1.5's
// constructor templates, baseline.AnalyzeCtorTemplate) becomes the
// allocation of the object it would make, behind guards that deopt at the
// new: the constructor's bits (and new.target's), then OpCtorOK, which
// checks that the constructor, its prototype property and, for a
// delegated constructor, the initializer and Function.prototype.apply are
// still the ones the template was read from, and that the prototype chain
// still lets every assignment create its property (an epoch cell, see
// mir.CtorGuard). The allocation (OpAllocObj) takes the prototype as an
// operand (OpConstObj): a virtual object holds that reference while it
// lives (EscapeAnalysis).

// CtorFieldKind is where a template's property value comes from.
type CtorFieldKind uint8

// Field kinds.
const (
	// FieldArg: argument Arg (undefined when the new passes fewer).
	FieldArg CtorFieldKind = iota
	// FieldConst: the constant Const (a non-refcounted value).
	FieldConst
	// FieldArgOrConst: argument Arg if truthy, else Const.
	FieldArgOrConst
)

// CtorField is one property of a template.
type CtorField struct {
	Kind  CtorFieldKind
	Arg   int
	Const uint64
}

// CtorTemplate is a constructor new expressions of it O2 allocates the
// object of. Guard's Layout is ignored (CtorTemplates sets it).
type CtorTemplate struct {
	Guard  mir.CtorGuard
	Atoms  []uint32 // runtime atoms, in assignment order
	Fields []CtorField
}

// CtorOptions configures CtorTemplates.
type CtorOptions struct {
	// Template returns the template of new expression v, or nil.
	Template func(v *mir.Value) *CtorTemplate
	// DeoptLimit and Rearm configure the guards' OpDeoptCount (see
	// SpecOptions).
	DeoptLimit, Rearm uint32
	// Sites, if set, counts the new expressions replaced.
	Sites *int
}

// CtorTemplates replaces the new expressions o.Template names, then
// Finalizes f.
func CtorTemplates(f *mir.Func, o CtorOptions) error {
	var news []*mir.Value

	for _, b := range f.Blocks {
		for i, v := range b.Insts {
			if v.Op == mir.OpConstruct && v.State != nil && mir.Guardable(v.State) &&
				mir.CheckpointClear(f, b, i, v.State) {
				news = append(news, v)
			}
		}
	}

	n := 0

	for _, v := range news {
		t := o.Template(v)
		if !validTemplate(t) {
			continue
		}

		if err := ctorAt(f, v, t, &o); err != nil {
			return err
		}

		n++
	}

	if o.Sites != nil {
		*o.Sites += n
	}

	if n == 0 {
		return nil
	}

	return mir.Finalize(f) //nolint:wrapcheck // the pipeline names the pass
}

// validTemplate reports whether t can be compiled.
func validTemplate(t *CtorTemplate) bool {
	if t == nil || t.Guard.Expected < rtabi.ObjectTagThreshold || t.Guard.Proto < rtabi.ObjectTagThreshold ||
		t.Guard.Cell == 0 || t.Guard.ShapeID == 0 || len(t.Atoms) != len(t.Fields) || len(t.Atoms) == 0 ||
		len(t.Atoms) > MaxObjFields {
		return false
	}

	for i, a := range t.Atoms {
		if a == 0 || slices.Contains(t.Atoms[:i], a) {
			return false
		}
	}

	for _, fl := range t.Fields {
		if fl.Kind != FieldArg {
			if _, _, ok := templateConst(fl.Const); !ok {
				return false
			}
		}
	}

	return true
}

// MaxObjFields bounds the properties of an allocated object
// (QJS_CTOR_SHAPE_MAX_PROPS).
const MaxObjFields = 8

// templateConst returns the constant op of a template constant.
func templateConst(bits uint64) (mir.Op, int64, bool) {
	switch int32(uint32(bits >> 32)) {
	case rtabi.TagUndefined:
		return mir.OpConstUndef, 0, true
	case rtabi.TagNull:
		return mir.OpConstNull, 0, true
	}

	return constOf(bits)
}

// AddLayout appends layout l to f (sharing an equal one) and returns its
// index.
func AddLayout(f *mir.Func, l mir.ObjLayout) int {
	for i := range f.Layouts {
		if f.Layouts[i].Proto == l.Proto && slices.Equal(f.Layouts[i].Atoms, l.Atoms) {
			return i
		}
	}

	f.Layouts = append(f.Layouts, l)

	return len(f.Layouts) - 1
}

// ctorAt replaces new expression v with t's allocation.
func ctorAt(f *mir.Func, v *mir.Value, t *CtorTemplate, o *CtorOptions) error {
	b := v.Block
	st := v.State

	if isTryOp(v) { // the allocation does not throw
		removeSucc(b, 1)
		b.SetTerm(mir.Term{Kind: mir.TermJump, PC: -1, Site: -1})
	}

	post := splitAfter(f, b, v)
	clearTerm(b)

	deopt := func() *mir.Block {
		d := f.NewBlock()
		d.PC = v.PC

		if o.DeoptLimit != 0 {
			c := d.NewValue(mir.OpDeoptCount, int64(max(o.Rearm, 1))|int64(o.DeoptLimit)<<32)
			c.PC = v.PC
		}

		d.SetTerm(mir.Term{Kind: mir.TermDeopt, State: f.CopyState(st), PC: v.PC, Site: -1})

		return d
	}

	next := func(cur *mir.Block, cond *mir.Value, deoptIfTrue bool) *mir.Block {
		nb := f.NewBlock()
		nb.PC = v.PC

		if deoptIfTrue {
			setBranch(cur, cond, deopt(), nb, v.PC)
		} else {
			setBranch(cur, cond, nb, deopt(), v.PC)
		}

		return nb
	}

	val := func(cur *mir.Block, op mir.Op, aux int64, args ...*mir.Value) *mir.Value {
		x := cur.NewValue(op, aux, args...)
		x.PC = v.PC

		return x
	}

	fn, nt, args := v.Args[0], v.Args[1], v.Args[2:]
	cur := b

	cur = next(cur, val(cur, mir.OpBitsNe, int64(t.Guard.Expected), fn), true)
	if nt != fn {
		cur = next(cur, val(cur, mir.OpBitsNe, int64(t.Guard.Expected), nt), true)
	}

	layout := AddLayout(f, mir.ObjLayout{Proto: t.Guard.Proto, Atoms: slices.Clone(t.Atoms)})
	g := t.Guard
	g.Layout = layout
	f.Ctors = append(f.Ctors, g)
	cur = next(cur, val(cur, mir.OpCtorOK, int64(len(f.Ctors)-1), fn), false)

	proto := val(cur, mir.OpConstObj, int64(t.Guard.Proto))
	ops := []*mir.Value{proto}

	for _, fl := range t.Fields {
		var arg *mir.Value
		if fl.Kind != FieldConst && fl.Arg >= 0 && fl.Arg < len(args) {
			arg = args[fl.Arg]
		}

		switch {
		case fl.Kind == FieldArg && arg == nil:
			ops = append(ops, val(cur, mir.OpConstUndef, 0))
		case fl.Kind == FieldArg:
			ops = append(ops, arg)
		case fl.Kind == FieldConst || arg == nil:
			op, aux, _ := templateConst(fl.Const)
			ops = append(ops, val(cur, op, aux))
		default: // arg if truthy, else the constant
			op, aux, _ := templateConst(fl.Const)
			c := val(cur, op, aux)
			tb, eb, join := f.NewBlock(), f.NewBlock(), f.NewBlock()
			setBranch(cur, val(cur, mir.OpToBool, 0, arg), tb, eb, v.PC)
			setJump(tb, join)
			setJump(eb, join)

			phi := join.NewPhi(mir.RepTagged, arg, c)
			phi.Type = arg.Type | c.Type
			ops = append(ops, phi)
			cur = join
		}
	}

	obj := val(cur, mir.OpAllocObj, int64(layout), ops...)
	obj.State = f.CopyState(st)

	setJump(cur, post)

	v.ReplaceAllUsesWith(obj)

	if err := f.RemoveValue(v); err != nil {
		return fmt.Errorf("ctor: %w", err)
	}

	return nil
}
