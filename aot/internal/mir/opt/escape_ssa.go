package opt

import (
	"math"
	"slices"

	"github.com/ironpark/qngg/aot/internal/mir"
)

// The SSA form of scalar-replaced fields: on-demand construction (Braun,
// Buchwald, Hack, Leißa, Mallon, Zwinkau, "Simple and Efficient
// Construction of Static Single Assignment Form", CC 2013) over the
// finalized CFG, one variable per field of a virtual object.

// fieldVar is field i of virtual object o.
type fieldVar struct {
	o *vobj
	i int
}

// fieldDef is a definition of a field: operand k of op x (the allocation
// or a store), read when used so that replacements of the operand show.
type fieldDef struct {
	idx int
	x   *mir.Value
	k   int
}

type fieldSSA struct {
	f        *mir.Func
	pos      map[*mir.Value]int
	defs     map[fieldVar]map[*mir.Block][]fieldDef
	start    map[fieldVar]map[*mir.Block]*mir.Value
	replaced map[*mir.Value]*mir.Value
	phis     []*mir.Value
}

func newFieldSSA(f *mir.Func, pos map[*mir.Value]int, replaced map[*mir.Value]*mir.Value) *fieldSSA {
	return &fieldSSA{
		f: f, pos: pos, defs: map[fieldVar]map[*mir.Block][]fieldDef{},
		start: map[fieldVar]map[*mir.Block]*mir.Value{}, replaced: replaced,
	}
}

// endOfBlock is the position of a block's terminator.
const endOfBlock = math.MaxInt32

// def records that operand k of x defines field x.
func (s *fieldSSA) def(fv fieldVar, x *mir.Value, k int) {
	m := s.defs[fv]
	if m == nil {
		m = map[*mir.Block][]fieldDef{}
		s.defs[fv] = m
	}

	d := fieldDef{idx: s.pos[x], x: x, k: k}
	ds := m[x.Block]
	i, _ := slices.BinarySearchFunc(ds, d.idx, func(a fieldDef, idx int) int { return a.idx - idx })
	m[x.Block] = slices.Insert(ds, i, d)
}

// resolve follows the replacements of v.
func (s *fieldSSA) resolve(v *mir.Value) *mir.Value {
	for {
		w, ok := s.replaced[v]
		if !ok {
			return v
		}

		v = w
	}
}

// read returns the value of fv before position idx of b.
func (s *fieldSSA) read(fv fieldVar, b *mir.Block, idx int) *mir.Value {
	ds := s.defs[fv][b]
	for k := len(ds) - 1; k >= 0; k-- {
		if ds[k].idx < idx {
			return s.resolve(ds[k].x.Args[ds[k].k])
		}
	}

	return s.readStart(fv, b)
}

func (s *fieldSSA) readStart(fv fieldVar, b *mir.Block) *mir.Value {
	m := s.start[fv]
	if m == nil {
		m = map[*mir.Block]*mir.Value{}
		s.start[fv] = m
	}

	if v, ok := m[b]; ok {
		return s.resolve(v)
	}

	if len(b.Preds) == 1 {
		v := s.read(fv, b.Preds[0], endOfBlock)
		m[b] = v

		return v
	}

	if len(b.Preds) == 0 {
		panic("mir/opt: escape: a field read before its object's allocation")
	}

	phi := b.NewPhi(mir.RepTagged)
	phi.Type = mir.TJS
	m[b] = phi

	for _, p := range b.Preds {
		phi.AddArg(s.read(fv, p, endOfBlock))
	}

	s.phis = append(s.phis, phi)

	return s.trivial(phi)
}

// trivial removes phi if it merges one value (besides itself), returning
// what stands for it.
func (s *fieldSSA) trivial(phi *mir.Value) *mir.Value {
	var same *mir.Value

	for _, a := range phi.Args {
		a = s.resolve(a)
		if a == same || a == phi {
			continue
		}

		if same != nil {
			// A real merge: its type is its operands'.
			var ts mir.TypeSet
			for _, x := range phi.Args {
				ts |= x.Type
			}

			phi.Type = ts

			return phi
		}

		same = a
	}

	if same == nil {
		panic("mir/opt: escape: a field phi without a value")
	}

	users := slices.Clone(phi.Uses())

	phi.ReplaceAllUsesWith(same)
	s.replaced[phi] = same

	for _, u := range users {
		if x := u.User; x != nil && x.Op == mir.OpPhi && x != phi && x.Block != nil && slices.Contains(s.phis, x) {
			s.trivial(x)
		}
	}

	return same
}

// cleanup removes the phis trivial removed (now without uses).
func (s *fieldSSA) cleanup() {
	for _, phi := range s.phis {
		if _, gone := s.replaced[phi]; gone && phi.Block != nil && phi.NumUses() == 0 {
			_ = s.f.RemoveValue(phi)
		}
	}
}
