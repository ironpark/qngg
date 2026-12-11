package opt

import (
	"fmt"
	"slices"

	"github.com/ironpark/qngg/aot/internal/mir"
)

// Escape analysis and scalar replacement (plan §10 M4d).
//
// The candidates are the objects O2 allocates (OpAllocObj: constructor
// templates, escape_ctor.go). One does not escape when every use of it
// (or of an alias: OpAssume, an OpCheckTag it passes, a load of a field of
// another such object that only ever holds it) is
//
//   - a frame state's slot;
//   - the receiver of a speculated access its layout answers: an own way
//     (OpLoadSlot, OpStoreSlot) reading or writing the property its atom
//     names at the offset of that property in the layout, a prototype way
//     (OpEpochOK, OpLoadHolderSlot) whose holder is the layout's prototype
//     and whose property is not one of the layout's;
//   - a shape load (OpShapeOf) whose comparisons (OpWordEq) only steer
//     branches, a type test (OpTagIn, OpToBool) that only steers branches;
//   - the value of a field of another candidate that does not escape,
//     when every value that field ever holds is it (so the field's loads
//     are aliases of it).
//
// A comparison of its shape with a way's shape folds to true when every
// access the way guards is one the layout answers, else to false (those
// accesses become unreachable; a dispatch with no such way makes the
// object escape, as an access no way guards that the layout does not
// answer does). Any way the layout answers computes what the object's
// real shape would, so the choice is free.
//
// An object that does not escape is not allocated: each field is an SSA
// variable (on-demand SSA construction, Braun et al. 2013), whose
// definitions are the allocation's operands and the stores, and the loads
// become its values. A prototype way's guard takes the prototype as its
// receiver and a copy of its epoch guard marked Virtual. Each frame state
// naming the object gets a SlotVirtual slot and, on the state its op or
// terminator holds, the object's contents at that point
// (mir.VirtualObject): a deopt there materializes it (codegen
// deopt_virtual.go), once per state whatever the number of slots naming
// it, nested objects included.

// EscapeStats counts what EscapeAnalysis did.
type EscapeStats struct {
	// Candidates counts the allocations analyzed; Virtual those
	// scalar-replaced; Dead those of them no frame state names (the
	// allocation and every access are gone).
	Candidates, Virtual, Dead int
	// Loads and Stores count the field accesses removed.
	Loads, Stores int
	// Escapes counts the allocations kept, by reason.
	Escapes map[string]int
}

// Add adds o to s.
func (s *EscapeStats) Add(o EscapeStats) {
	s.Candidates += o.Candidates
	s.Virtual += o.Virtual
	s.Dead += o.Dead
	s.Loads += o.Loads
	s.Stores += o.Stores

	for k, n := range o.Escapes {
		if s.Escapes == nil {
			s.Escapes = map[string]int{}
		}

		s.Escapes[k] += n
	}
}

// EscapeOptions configures EscapeAnalysis.
type EscapeOptions struct {
	// Stats, if set, receives what was done.
	Stats *EscapeStats
}

// vobj is a candidate.
type vobj struct {
	alloc   *mir.Value
	layout  *mir.ObjLayout
	aliases []*mir.Value // alloc, then its aliases
	escaped string       // why it escapes, "" if it does not
	named   bool         // a frame state names it (virtual)
}

func (o *vobj) proto() *mir.Value { return o.alloc.Args[0] }

// field returns the field index an own access (off, atom) reads, or -1.
func (o *vobj) field(off, atom uint32) int {
	if off%8 != 0 || atom == 0 {
		return -1
	}

	i := int(off / 8)
	if i >= len(o.layout.Atoms) || o.layout.Atoms[i] != atom {
		return -1
	}

	return i
}

type escaper struct {
	f     *mir.Func
	dom   *mir.DomTree
	st    *EscapeStats
	objs  []*vobj
	of    map[*mir.Value]*vobj // alias -> candidate
	pos   map[*mir.Value]int   // instruction -> index in its block
	ssa   *fieldSSA
	vids  map[int]*vobj // VirtualObject ID -> candidate
	guard map[int]int   // epoch guard -> its Virtual copy
}

// MaxVirtualObjects bounds a function's virtual objects, and so those of a
// state, which a deopt materializes at once (QJS_DEOPT_MAX_VIRTUAL in
// aot_rt_escape.c): the allocations after the first ones stay.
const MaxVirtualObjects = 64

// EscapeAnalysis scalar-replaces the allocations of f that do not escape
// (see above), then Finalizes f.
func EscapeAnalysis(f *mir.Func, o EscapeOptions) error {
	if o.Stats == nil {
		o.Stats = &EscapeStats{}
	}

	e := &escaper{f: f, st: o.Stats, of: map[*mir.Value]*vobj{}}

	for _, b := range f.Blocks {
		for _, v := range b.Insts {
			if v.Op == mir.OpAllocObj {
				e.objs = append(e.objs, &vobj{alloc: v, layout: &f.Layouts[v.Aux], aliases: []*mir.Value{v}})
			}
		}
	}

	if len(e.objs) == 0 {
		return nil
	}

	e.st.Candidates += len(e.objs)
	e.dom = mir.ComputeDominators(f)

	for i, o := range e.objs {
		e.of[o.alloc] = o

		if i >= MaxVirtualObjects {
			o.escaped = "too many"
		}
	}

	e.analyze()

	var virt []*vobj

	for _, o := range e.objs {
		if o.escaped != "" {
			if e.st.Escapes == nil {
				e.st.Escapes = map[string]int{}
			}

			e.st.Escapes[o.escaped]++

			continue
		}

		virt = append(virt, o)
	}

	if len(virt) == 0 {
		return nil
	}

	if err := e.replace(virt); err != nil {
		return err
	}

	return mir.Finalize(f) //nolint:wrapcheck // the pipeline names the pass
}

// analyze finds the candidates that escape, to a fixpoint.
func (e *escaper) analyze() {
	for changed := true; changed; {
		changed = false

		// The aliases, to a fixpoint (a field's loads are aliases once
		// the stores into the field through aliases are seen).
		for grew := true; grew; {
			grew = false

			for _, o := range e.objs {
				if o.escaped == "" {
					n := len(o.aliases)
					e.collectAliases(o)
					grew = grew || len(o.aliases) != n
				}
			}
		}

		for _, o := range e.objs {
			if o.escaped != "" {
				continue
			}

			if why := e.escapes(o); why != "" {
				o.escaped = why
				changed = true
			}
		}
	}
}

// collectAliases recomputes o's aliases: the values that are o.
func (e *escaper) collectAliases(o *vobj) {
	for _, x := range o.aliases[1:] {
		if e.of[x] == o {
			delete(e.of, x)
		}
	}

	o.aliases = o.aliases[:1]

	for k := 0; k < len(o.aliases); k++ {
		for _, u := range o.aliases[k].Uses() {
			x := u.User
			if x == nil {
				continue
			}

			switch x.Op {
			case mir.OpAssume:
				if e.of[x] != nil {
					continue
				}
			case mir.OpCheckTag:
				if e.of[x] != nil || mir.TypeSet(x.Aux)&mir.TObject == 0 {
					continue
				}
			case mir.OpStoreSlot, mir.OpAllocObj:
				e.fieldAliases(o, x, u.Index)

				continue
			default:
				continue
			}

			e.of[x] = o
			o.aliases = append(o.aliases, x)
		}
	}
}

// fieldAliases adds to o's aliases the loads of a field of another
// candidate that o is stored into (use k of x, a store or an allocation)
// when the field only ever holds o.
func (e *escaper) fieldAliases(o *vobj, x *mir.Value, k int) {
	if x.Op == mir.OpStoreSlot && k != 1 || x.Op == mir.OpAllocObj && k == 0 {
		return
	}

	y := e.of[x.Args[0]]
	if x.Op == mir.OpAllocObj {
		y = e.of[x]
	}

	if y == nil || y.escaped != "" {
		return
	}

	i := e.storedField(y, x, k)
	if i < 0 || !e.fieldOnlyHolds(y, i, o) {
		return
	}

	for _, ld := range e.fieldLoads(y, i) {
		if e.of[ld] == nil {
			e.of[ld] = o
			o.aliases = append(o.aliases, ld)
		}
	}
}

// storedField returns the field of y that use k of x (a store into y, or
// y's allocation) writes, or -1.
func (e *escaper) storedField(y *vobj, x *mir.Value, k int) int {
	if x.Op == mir.OpAllocObj {
		return k - 1
	}

	return y.field(SlotOff(x), SlotAtom(x))
}

// fieldDefs returns the values field i of y is ever given: its
// allocation's operand and the values of the stores into it.
func (e *escaper) fieldDefs(y *vobj, i int) []*mir.Value {
	defs := []*mir.Value{y.alloc.Args[1+i]}

	for _, x := range y.aliases {
		for _, u := range x.Uses() {
			if s := u.User; s != nil && s.Op == mir.OpStoreSlot && u.Index == 0 && y.field(SlotOff(s), SlotAtom(s)) == i {
				defs = append(defs, s.Args[1])
			}
		}
	}

	return defs
}

// fieldOnlyHolds reports whether field i of y only ever holds o.
func (e *escaper) fieldOnlyHolds(y *vobj, i int, o *vobj) bool {
	for _, d := range e.fieldDefs(y, i) {
		if e.of[d] != o {
			return false
		}
	}

	return true
}

// fieldLoads returns the loads of field i of y.
func (e *escaper) fieldLoads(y *vobj, i int) []*mir.Value {
	var lds []*mir.Value

	for _, x := range y.aliases {
		for _, u := range x.Uses() {
			if l := u.User; l != nil && l.Op == mir.OpLoadSlot && y.field(SlotOff(l), SlotAtom(l)) == i {
				lds = append(lds, l)
			}
		}
	}

	return lds
}

// escapes returns why o escapes, or "".
//
//nolint:gocognit,gocyclo // one switch over the uses
func (e *escaper) escapes(o *vobj) string {
	// The accesses the layout does not answer, and the shapes whose
	// comparisons guard one.
	var bad []*mir.Value

	var dispatches []*mir.Value

	for _, x := range o.aliases {
		for _, u := range x.Uses() {
			if u.State != nil {
				continue
			}

			if u.Block != nil {
				return "terminator " + u.Block.Term.Kind.String()
			}

			y := u.User

			switch y.Op {
			case mir.OpAssume, mir.OpCheckTag:
				if e.of[y] != o {
					return "check " + y.Op.String()
				}
			case mir.OpLoadSlot:
				if e.of[y] != nil && e.of[y] != o {
					break // a load of o's field holding another candidate
				}

				if o.field(SlotOff(y), SlotAtom(y)) < 0 {
					bad = append(bad, y)
				}
			case mir.OpStoreSlot:
				if u.Index == 0 {
					if o.field(SlotOff(y), SlotAtom(y)) < 0 {
						bad = append(bad, y)
					}

					break
				}

				if !e.storedInto(o, y, u.Index) {
					return "stored"
				}
			case mir.OpAllocObj:
				if u.Index == 0 || !e.storedInto(o, y, u.Index) {
					return "stored"
				}
			case mir.OpEpochOK:
				if !e.protoWay(o, &e.f.EpochGuards[y.Aux]) {
					bad = append(bad, y)
				}
			case mir.OpLoadHolderSlot:
				if uint32(y.Aux) != uint32(o.layout.Proto) {
					bad = append(bad, y)
				}
			case mir.OpShapeOf:
				for _, w := range y.Uses() {
					if w.User == nil || w.User.Op != mir.OpWordEq || !branchesOnly(w.User) {
						return "shape use"
					}
				}

				dispatches = append(dispatches, y)
			case mir.OpTagIn, mir.OpToBool:
				if !branchesOnly(y) {
					return "test " + y.Op.String()
				}
			default:
				return "op " + y.Op.String()
			}
		}
	}

	// The shapes whose ways guard an access the layout does not answer
	// fold to false; the rest to true.
	ok := map[*mir.Value]bool{} // shape comparison -> folds to true

	for _, sh := range dispatches {
		for _, w := range sh.Uses() {
			ok[w.User] = true
		}
	}

	for _, x := range bad {
		guarded := false

		for w := range ok {
			if t := trueSucc(w); t != nil && e.dom.Dominates(t.ID, x.Block.ID) {
				ok[w] = false
				guarded = true
			}
		}

		if !guarded {
			return "access " + x.Op.String()
		}
	}

	// A shape comparing false everywhere would always deopt.
	for _, sh := range dispatches {
		hit := false

		for _, w := range sh.Uses() {
			hit = hit || ok[w.User]
		}

		if !hit {
			return "no way"
		}
	}

	return ""
}

// storedInto reports whether o, operand k of x (a store into, or the
// allocation of, another candidate), may stay virtual there: that
// candidate does not escape and the field only ever holds o.
func (e *escaper) storedInto(o *vobj, x *mir.Value, k int) bool {
	y := e.of[x.Args[0]]
	if x.Op == mir.OpAllocObj {
		y = e.of[x]
	}

	if y == nil || y == o || y.escaped != "" {
		return false
	}

	i := e.storedField(y, x, k)

	return i >= 0 && e.fieldOnlyHolds(y, i, o)
}

// protoWay reports whether the layout of o answers the prototype way of
// guard g: its holder is the prototype, which has the property, and the
// property is not one of the layout's.
func (e *escaper) protoWay(o *vobj, g *mir.EpochGuard) bool {
	return g.Expected == 0 && g.Atom != 0 && g.Holder == uint32(o.layout.Proto) && o.layout.Field(g.Atom) < 0
}

// branchesOnly reports whether every use of v is a branch's condition.
func branchesOnly(v *mir.Value) bool {
	for _, u := range v.Uses() {
		if u.Block == nil || u.Block.Term.Kind != mir.TermBranch {
			return false
		}
	}

	return true
}

// trueSucc returns the successor a branch on w takes when w is true, if
// that edge is the successor's only entry, else nil.
func trueSucc(w *mir.Value) *mir.Block {
	for _, u := range w.Uses() {
		if b := u.Block; b != nil && b.Term.Kind == mir.TermBranch {
			if t := b.Succs[0]; len(t.Preds) == 1 {
				return t
			}
		}
	}

	return nil
}

// replace scalar-replaces the candidates virt.
//
//nolint:gocognit,gocyclo,funlen,maintidx // the steps of the replacement
func (e *escaper) replace(virt []*vobj) error {
	f := e.f

	e.guard = map[int]int{}

	// 1. Fold the shape comparisons and type tests and redirect the
	// prototype ways, then drop what became unreachable.
	var dead []*mir.Value

	for _, o := range virt {
		for _, x := range o.aliases {
			for _, u := range slices.Clone(x.Uses()) {
				y := u.User
				if y == nil {
					continue
				}

				switch y.Op {
				case mir.OpShapeOf:
					for _, w := range slices.Clone(y.Uses()) {
						e.foldBranches(w.User, e.wayOK(o, w.User))
						dead = append(dead, w.User)
					}

					dead = append(dead, y)
				case mir.OpTagIn:
					e.foldBranches(y, mir.TypeSet(y.Aux)&mir.TObject != 0)
					dead = append(dead, y)
				case mir.OpToBool:
					e.foldBranches(y, true)
					dead = append(dead, y)
				case mir.OpEpochOK:
					if e.protoWay(o, &f.EpochGuards[y.Aux]) {
						y.SetArg(0, o.proto())
						y.Aux = int64(e.virtualGuard(int(y.Aux)))
					}
				case mir.OpLoadHolderSlot:
					y.SetArg(0, o.proto())
				default:
				}
			}
		}
	}

	if err := mir.Finalize(f); err != nil {
		return fmt.Errorf("escape: %w", err)
	}

	e.pos = map[*mir.Value]int{}

	for _, b := range f.Blocks {
		for i, v := range b.Insts {
			e.pos[v] = i
		}
	}

	// (Finalize renumbered the values: the objects' IDs are their
	// allocations' from here on.)
	e.vids = map[int]*vobj{}

	for _, o := range virt {
		if o.alloc.Block != nil { // else unreachable
			e.vids[o.alloc.ID] = o
		}
	}

	replaced := map[*mir.Value]*mir.Value{}

	// 2. The aliases are the allocation (a load of a field that only
	// holds it too: its SSA value would be the allocation).
	for _, o := range virt {
		for _, x := range o.aliases[1:] {
			if x.Block != nil {
				x.ReplaceAllUsesWith(o.alloc)
				replaced[x] = o.alloc
				dead = append(dead, x)
			}
		}
	}

	// 3. The fields' SSA: the loads become their values.
	e.ssa = newFieldSSA(f, e.pos, replaced)

	var stores, loads []*mir.Value

	for _, o := range virt {
		if o.alloc.Block == nil {
			continue
		}

		for i := range o.layout.Atoms {
			e.ssa.def(fieldVar{o, i}, o.alloc, 1+i)
		}

		for _, u := range o.alloc.Uses() {
			x := u.User
			if x == nil || u.Index != 0 || x.Op != mir.OpStoreSlot && x.Op != mir.OpLoadSlot {
				continue
			}

			i := o.field(SlotOff(x), SlotAtom(x))
			if i < 0 {
				return fmt.Errorf("escape: %v %v of %v answers no field", x, x.Op, o.alloc)
			}

			if x.Op == mir.OpStoreSlot {
				e.ssa.def(fieldVar{o, i}, x, 1)
				stores = append(stores, x)
			} else {
				loads = append(loads, x)
			}
		}
	}

	for _, l := range loads {
		o := e.of[o0(l)]
		w := e.ssa.read(fieldVar{o, o.field(SlotOff(l), SlotAtom(l))}, l.Block, e.pos[l])
		l.ReplaceAllUsesWith(w)
		replaced[l] = w
		dead = append(dead, l)
	}

	// 4. The frame states.
	isDead := map[*mir.Value]bool{}
	for _, x := range dead {
		isDead[x] = true
	}

	if err := e.states(isDead); err != nil {
		return err
	}

	// 5. What is left of the candidates.
	e.ssa.cleanup()

	dead = append(dead, stores...)

	e.st.Stores += len(stores)
	e.st.Loads += len(loads)

	for _, x := range dead {
		if x.Block == nil {
			continue
		}

		if x.NumUses() > 0 {
			return fmt.Errorf("escape: %v (%v) still has %d uses", x, x.Op, x.NumUses())
		}

		if err := f.RemoveValue(x); err != nil {
			return fmt.Errorf("escape: %w", err)
		}
	}

	// States only the removed values had (an inlined body's) may still
	// name an allocation.
	mir.PruneStates(f)

	// Containers first: an allocation's operands are defined before it.
	for _, o := range slices.Backward(virt) {
		if o.alloc.Block == nil {
			continue
		}

		if o.alloc.NumUses() > 0 {
			return fmt.Errorf("escape: %v still has %d uses", o.alloc, o.alloc.NumUses())
		}

		if !o.named {
			e.st.Dead++
		}

		if err := f.RemoveValue(o.alloc); err != nil {
			return fmt.Errorf("escape: %w", err)
		}

		e.st.Virtual++
	}

	return nil
}

// o0 returns operand 0 of x.
func o0(x *mir.Value) *mir.Value { return x.Args[0] }

// wayOK reports whether the shape comparison w of o folds to true: no
// access the layout does not answer is under its true edge.
func (e *escaper) wayOK(o *vobj, w *mir.Value) bool {
	t := trueSucc(w)

	for _, x := range o.aliases {
		for _, u := range x.Uses() {
			y := u.User
			if y == nil {
				continue
			}

			var bad bool

			switch y.Op {
			case mir.OpLoadSlot:
				bad = e.of[y] == nil && o.field(SlotOff(y), SlotAtom(y)) < 0
			case mir.OpStoreSlot:
				bad = u.Index == 0 && o.field(SlotOff(y), SlotAtom(y)) < 0
			case mir.OpEpochOK:
				bad = !e.protoWay(o, &e.f.EpochGuards[y.Aux])
			case mir.OpLoadHolderSlot:
				bad = uint32(y.Aux) != uint32(o.layout.Proto)
			default:
			}

			if bad && t != nil && e.dom.Dominates(t.ID, y.Block.ID) {
				return false
			}
		}
	}

	return true
}

// foldBranches makes every branch on cond take its true (or false) edge.
func (e *escaper) foldBranches(cond *mir.Value, val bool) {
	for _, u := range slices.Clone(cond.Uses()) {
		b := u.Block
		if b == nil || b.Term.Kind != mir.TermBranch {
			continue
		}

		drop := 1
		if !val {
			drop = 0
		}

		removeSucc(b, drop)
		b.SetTerm(mir.Term{Kind: mir.TermJump, PC: b.Term.PC, Site: -1})
	}
}

// virtualGuard returns the index of guard g's Virtual copy.
func (e *escaper) virtualGuard(g int) int {
	if k, ok := e.guard[g]; ok {
		return k
	}

	c := e.f.EpochGuards[g]
	c.Virtual = true
	e.f.EpochGuards = append(e.f.EpochGuards, c)
	k := len(e.f.EpochGuards) - 1
	e.guard[g] = k

	return k
}

// states gives each frame state naming a virtual object, as an op or
// terminator holds it, the objects' contents there, and turns the slots
// naming them into SlotVirtual ones. A state that ops at different
// points share is copied first.
func (e *escaper) states(dead map[*mir.Value]bool) error {
	f := e.f
	claimed := map[*mir.FrameState]bool{}

	type user struct {
		b   *mir.Block
		v   *mir.Value // nil: the terminator
		idx int
	}

	var users []user

	for _, b := range f.Blocks {
		for _, v := range b.Insts {
			// (A virtual allocation's own state too: it goes with the
			// allocation, but must not name it meanwhile.)
			if v.State != nil && !dead[v] {
				users = append(users, user{b, v, e.pos[v]})
			}
		}

		if b.Term.State != nil {
			users = append(users, user{b, nil, endOfBlock})
		}
	}

	for _, u := range users {
		s := u.b.Term.State
		if u.v != nil {
			s = u.v.State
		}

		if !e.namesVirtual(s) {
			continue
		}

		if claimed[s] {
			s = f.CopyState(s)

			if u.v != nil {
				u.v.State = s
			} else {
				u.b.Term.State = s
			}
		}

		claimed[s] = true

		if err := e.fillState(s, u.b, u.idx); err != nil {
			return err
		}
	}

	return nil
}

// namesVirtual reports whether the chain of s names a virtual object.
func (e *escaper) namesVirtual(s *mir.FrameState) bool {
	for o := s; o != nil; o = o.Outer {
		for i := range o.NumSlots() {
			sl := o.Slot(i)
			if sl.Kind == mir.SlotVirtual || sl.V != nil && e.vids[sl.V.ID] != nil && sl.V.Op == mir.OpAllocObj {
				return true
			}
		}
	}

	return false
}

// fillState sets the objects of s, held at position idx of b.
func (e *escaper) fillState(s *mir.FrameState, b *mir.Block, idx int) error {
	var (
		order []*vobj
		seen  = map[*vobj]bool{}
	)

	add := func(o *vobj) {
		if !seen[o] {
			seen[o] = true
			order = append(order, o)
		}
	}

	for st := s; st != nil; st = st.Outer {
		for i := range st.NumSlots() {
			sl := st.Slot(i)

			switch {
			case sl.Kind == mir.SlotVirtual:
				o := e.vids[int(sl.Aux)]
				if o == nil {
					return fmt.Errorf("escape: s%d slot %d names an unknown object %d", st.ID, i, sl.Aux)
				}

				add(o)
			case sl.V != nil && sl.V.Op == mir.OpAllocObj && e.vids[sl.V.ID] != nil:
				add(e.vids[sl.V.ID])
				st.MakeVirtual(i, sl.V.ID)
			}
		}
	}

	objs := make([]mir.VirtualObject, 0, len(order))

	for k := 0; k < len(order); k++ { //nolint:intrange // order grows (nested objects)
		o := order[k]
		o.named = true
		vo := mir.VirtualObject{
			ID: o.alloc.ID, Layout: int(o.alloc.Aux), Proto: mir.Slot{Kind: mir.SlotValue, V: o.proto()},
			Fields: make([]mir.Slot, len(o.layout.Atoms)),
		}

		for i := range o.layout.Atoms {
			w := e.ssa.read(fieldVar{o, i}, b, idx)

			switch {
			case w.Op == mir.OpAllocObj && e.vids[w.ID] != nil:
				vo.Fields[i] = mir.Slot{Kind: mir.SlotVirtual, Aux: int64(w.ID)}
				add(e.vids[w.ID])
			case w.Op.IsConst():
				vo.Fields[i] = mir.Slot{Kind: mir.SlotConst, V: w}
			default:
				vo.Fields[i] = mir.Slot{Kind: mir.SlotValue, V: w}
			}
		}

		objs = append(objs, vo)
	}

	s.SetObjects(objs)

	return nil
}
