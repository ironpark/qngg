package codegen

import (
	"fmt"

	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/wasmenc"
)

// Virtual objects at deopt exits (M4d, opt.EscapeAnalysis).
//
// A state naming objects escape analysis scalar-replaced (SlotVirtual
// slots, mir.FrameState.Objects) has its exit write a virtual section
// after the free list and set QJS_DEOPT_F_VIRTUAL: the helper makes each
// object once, after the buffer's dups and before its frees, and stores a
// reference in every slot naming it (qjs_deopt_materialize in
// internal/qjswasm/aot_rt_escape.c). The section:
//
//   - a word: the number of objects, and in the high 32 bits the number
//     of slot references;
//   - per object (the state's Objects, in order): its prototype, its
//     field count, then per field two words, the atom (and in the high 32
//     bits the kind: 0 a value, 1 a nested object) and the value (boxed;
//     for a nested object its index in the section);
//   - per slot naming an object, a word: the slot's index in the buffer's
//     slots and, in the high 32 bits, the object's index.
//
// The fields' and prototypes' values are borrowed (the state's): the
// objects take references of their own. The slots naming objects are not
// written (all-ones, then the reference).

// deoptFlagVirtual is QJS_DEOPT_F_VIRTUAL.
const deoptFlagVirtual = 1 << 10

// virtualSpill is the virtual section of one exit.
type virtualSpill struct {
	s     *mir.FrameState // the state holding the objects
	index map[int]int     // object ID -> index in the section
	refs  []uint64
	words int
}

// newVirtualSpill returns the virtual section of the exit at s whose
// frames (outermost first) are spilled in order, or nil if s names no
// object.
func (g *gen) newVirtualSpill(s *mir.FrameState, frames []*mir.FrameState) *virtualSpill {
	if len(s.Objects) == 0 {
		return nil
	}

	vs := &virtualSpill{s: s, index: map[int]int{}, words: 1}

	for i, o := range s.Objects {
		vs.index[o.ID] = i
		vs.words += 2 + 2*len(o.Fields)
	}

	base := 0

	for _, st := range frames {
		nf := len(st.Args) + len(st.Vars) + len(st.Stack)

		for k := range nf {
			if sl := st.Slot(k); sl.Kind == mir.SlotVirtual {
				vs.refs = append(vs.refs, uint64(base+k)|uint64(vs.object(sl))<<32)
			}
		}

		base += nf
	}

	vs.words += len(vs.refs)

	return vs
}

// object returns the section index of the object virtual slot sl names.
func (vs *virtualSpill) object(sl mir.Slot) int {
	i, ok := vs.index[int(sl.Aux)]
	if !ok {
		panic(fmt.Sprintf("mir/codegen: s%d names virtual object %d it does not hold", vs.s.ID, sl.Aux))
	}

	return i
}

// size returns the words of the section (0 if none).
func (vs *virtualSpill) size() int {
	if vs == nil {
		return 0
	}

	return vs.words
}

// flag returns the exit's QJS_DEOPT_F_VIRTUAL flag.
func (vs *virtualSpill) flag() int32 {
	if vs == nil {
		return 0
	}

	return deoptFlagVirtual
}

// emit writes the section at byte offset off of the buffer at g.tmpPtr.
func (g *gen) emitVirtualSpill(vs *virtualSpill, off uint32) {
	if vs == nil {
		return
	}

	c := g.c
	w := off

	word := func(push func()) {
		c.LocalGet(g.tmpPtr)
		push()
		g.mem(wasmenc.OpI64Store, 3, w)
		w += 8
	}

	konst := func(x uint64) func() { return func() { c.U64Const(x) } }

	word(konst(uint64(len(vs.s.Objects)) | uint64(len(vs.refs))<<32))

	for _, o := range vs.s.Objects {
		atoms := g.f.Layouts[o.Layout].Atoms

		word(func() { g.boxed(o.Proto.V) })
		word(konst(uint64(len(o.Fields))))

		for i, sl := range o.Fields {
			if sl.Kind == mir.SlotVirtual {
				word(konst(uint64(atoms[i]) | 1<<32))
				word(konst(uint64(vs.object(sl))))

				continue
			}

			word(konst(uint64(atoms[i])))
			word(func() { g.boxed(sl.V) })
		}
	}

	for _, r := range vs.refs {
		word(konst(r))
	}
}

// objectValues appends the values of s's virtual objects to m.
func objectValues(s *mir.FrameState, m []*mir.Value) []*mir.Value {
	for i := s.NumSlots(); i < s.NumAllSlots(); i++ {
		if x := s.Slot(i).V; x != nil {
			m = append(m, x)
		}
	}

	return m
}
