package opt

import (
	"slices"

	"github.com/ironpark/qngg/aot/internal/mir"
)

// Loop versioning's CFG surgery (loop.go): a preheader, a copy of the
// loop (the generic version that runs when the entry guards fail) and
// the SSA repair of the values the loop defines and the code after it
// uses.

// ensurePreheader returns a block outside the loop (in) that is the only
// predecessor of header h from outside and has h as its only successor,
// creating one (with phis merging the entry operands of h's phis) when
// h has several outside predecessors or the one it has branches.
func ensurePreheader(f *mir.Func, h *mir.Block, in map[*mir.Block]bool) *mir.Block {
	var outs []int

	for k, p := range h.Preds {
		if !in[p] {
			outs = append(outs, k)
		}
	}

	if len(outs) == 1 {
		if p := h.Preds[outs[0]]; len(p.Succs) == 1 {
			return p
		}
	}

	pre := f.NewBlock()
	pre.PC = h.PC

	// The entry operands of h's phis become pre's (phis when they
	// differ).
	entry := make([]*mir.Value, len(h.Phis))

	for i, phi := range h.Phis {
		vals := make([]*mir.Value, len(outs))
		same := true

		for j, k := range outs {
			vals[j] = phi.Args[k]
			same = same && vals[j] == vals[0]
		}

		if same {
			entry[i] = vals[0]

			continue
		}

		np := pre.NewPhi(phi.Rep, vals...)
		np.Type = phi.Type
		entry[i] = np
	}

	// Rebuild h's predecessors: pre first, then the loop's.
	var preds []*mir.Block

	for k, p := range h.Preds {
		if in[p] {
			preds = append(preds, p)

			continue
		}

		redirect(p, h, pre, k)
		pre.Preds = append(pre.Preds, p)
	}

	for i, phi := range h.Phis {
		var args []*mir.Value

		args = append(args, entry[i])

		for k, p := range h.Preds {
			if in[p] {
				args = append(args, phi.Args[k])
			}
		}

		setPhiArgs(phi, args)
	}

	h.Preds = append([]*mir.Block{pre}, preds...)
	pre.Succs = []*mir.Block{h}
	pre.SetTerm(mir.Term{Kind: mir.TermJump, PC: -1, Site: -1})

	return pre
}

// redirect points the edge p -> h that is h's k-th predecessor at pre.
func redirect(p, h, pre *mir.Block, k int) {
	occ := 0

	for _, q := range h.Preds[:k] {
		if q == p {
			occ++
		}
	}

	for j, s := range p.Succs {
		if s != h {
			continue
		}

		if occ == 0 {
			p.Succs[j] = pre

			return
		}

		occ--
	}
}

// setPhiArgs replaces phi's operands by args.
func setPhiArgs(phi *mir.Value, args []*mir.Value) {
	for len(phi.Args) > 0 {
		phi.RemoveArg(len(phi.Args) - 1)
	}

	for _, a := range args {
		phi.AddArg(a)
	}
}

// predIndex returns the index in s.Preds of the occ-th edge from p.
func predIndex(s, p *mir.Block, occ int) int {
	for k, q := range s.Preds {
		if q != p {
			continue
		}

		if occ == 0 {
			return k
		}

		occ--
	}

	return -1
}

// succOcc returns which edge to s (counting earlier edges to s) is b's
// successor k.
func succOcc(b *mir.Block, k int) int {
	occ := 0

	for _, s := range b.Succs[:k] {
		if s == b.Succs[k] {
			occ++
		}
	}

	return occ
}

// loopCopy is a copy of a region made by cloneRegion.
type loopCopy struct {
	blocks map[*mir.Block]*mir.Block
	values map[*mir.Value]*mir.Value
	states map[*mir.FrameState]*mir.FrameState
}

func (c *loopCopy) val(v *mir.Value) *mir.Value {
	if w, ok := c.values[v]; ok {
		return w
	}

	return v
}

// cloneRegion copies the blocks of region (a loop with header h and its
// private exits, in) into new blocks: values, states and terminators,
// with operands defined in the region renamed to their copies. Edges
// within the region connect the copies; edges leaving it reach the same
// blocks (whose phis get the renamed operand). The copy of h gets no
// entry edge: its phis keep only the operands of h's in-region
// predecessors' copies, and the caller adds the entry (addEntry).
func cloneRegion(f *mir.Func, region []*mir.Block, in map[*mir.Block]bool) *loopCopy {
	c := &loopCopy{
		blocks: map[*mir.Block]*mir.Block{},
		values: map[*mir.Value]*mir.Value{},
		states: map[*mir.FrameState]*mir.FrameState{},
	}

	for _, b := range region {
		nb := f.NewBlock()
		nb.PC = b.PC
		c.blocks[b] = nb
	}

	// Values first (operands still the originals), then rename.
	for _, b := range region {
		nb := c.blocks[b]

		for _, v := range b.Phis {
			w := nb.NewPhi(v.Rep)
			c.copyAttrs(v, w)
		}

		for _, v := range b.Insts {
			w := nb.NewValue(v.Op, v.Aux, v.Args...)
			c.copyAttrs(v, w)
		}
	}

	for _, b := range region {
		for _, v := range b.Insts {
			w := c.values[v]

			for i, a := range w.Args {
				if x := c.val(a); x != a {
					w.SetArg(i, x)
				}
			}

			if v.State != nil {
				w.State = c.state(f, v.State)
			}
		}
	}

	for _, b := range region {
		c.term(f, b, in)
	}

	c.phiArgs(region)

	return c
}

// term copies b's terminator and edges to its copy.
func (c *loopCopy) term(f *mir.Func, b *mir.Block, in map[*mir.Block]bool) {
	nb := c.blocks[b]
	t := b.Term

	nt := mir.Term{Kind: t.Kind, Aux: t.Aux, Site: t.Site, PC: t.PC}
	for _, a := range t.Args {
		nt.Args = append(nt.Args, c.val(a))
	}

	if t.State != nil {
		nt.State = c.state(f, t.State)
	}

	nb.SetTerm(nt)

	for k, s := range b.Succs {
		if in[s] {
			mir.AddEdge(nb, c.blocks[s])

			continue
		}

		// An exit: s gains a predecessor; its phis the renamed operand
		// of b's edge.
		j := predIndex(s, b, succOcc(b, k))
		mir.AddEdge(nb, s)

		for _, phi := range s.Phis {
			phi.AddArg(c.val(phi.Args[j]))
		}
	}
}

// phiArgs fills the copies' phi operands, positional over their
// predecessors (the header's copy has only the in-region ones so far).
func (c *loopCopy) phiArgs(region []*mir.Block) {
	for _, b := range region {
		nb := c.blocks[b]
		seen := map[*mir.Block]int{}

		for _, np := range nb.Preds {
			orig := origBlock(c, np)
			occ := seen[np]
			seen[np]++
			k := predIndex(b, orig, occ)

			for i, phi := range b.Phis {
				nb.Phis[i].AddArg(c.val(phi.Args[k]))
			}
		}
	}
}

// origBlock returns the block whose copy is nb.
func origBlock(c *loopCopy, nb *mir.Block) *mir.Block {
	for b, x := range c.blocks {
		if x == nb {
			return b
		}
	}

	return nil
}

func (c *loopCopy) copyAttrs(v, w *mir.Value) {
	w.Type, w.Rep, w.Site, w.PC = v.Type, v.Rep, v.Site, v.PC
	c.values[v] = w
}

// state returns the copy of s, its slots renamed (one copy per state, so
// the ops sharing a state share its copy).
func (c *loopCopy) state(f *mir.Func, s *mir.FrameState) *mir.FrameState {
	if ns, ok := c.states[s]; ok {
		return ns
	}

	ns := f.CopyState(s)

	for i := range ns.NumSlots() {
		if sl := ns.Slot(i); sl.V != nil {
			if x := c.val(sl.V); x != sl.V {
				ns.SetSlot(i, x)
			}
		}
	}

	c.states[s] = ns

	return ns
}

// addEntry adds an edge from block from into the copy of header h: the
// copy's phis get h's entry operands (those of h's predecessor pre).
func (c *loopCopy) addEntry(from, h, pre *mir.Block) {
	nh := c.blocks[h]
	k := slices.Index(h.Preds, pre)

	mir.AddEdge(from, nh)

	for i, phi := range h.Phis {
		nh.Phis[i].AddArg(phi.Args[k])
	}
}

// repairSSA gives the uses outside the region and its copy of each value
// defined in the region the definition that reaches them, now that the
// region's copy also reaches them: phis where the paths through the two
// versions join (Braun et al.'s on-demand construction).
func repairSSA(f *mir.Func, region []*mir.Block, c *loopCopy) {
	owner := indexStates(f)
	useBlock := func(u mir.Use) *mir.Block {
		switch {
		case u.User != nil:
			return u.User.Block
		case u.Block != nil:
			return u.Block
		default:
			return owner[u.State]
		}
	}

	inside := map[*mir.Block]bool{}

	for _, b := range region {
		inside[b] = true
		inside[c.blocks[b]] = true
	}

	for _, b := range region {
		for _, v := range slices.Concat(b.Phis, b.Insts) {
			var outside []mir.Use

			for _, u := range v.Uses() {
				if !inside[useBlock(u)] {
					outside = append(outside, u)
				}
			}

			if len(outside) == 0 {
				continue
			}

			r := &ssaReader{f: f, def: b, copyDef: c.blocks[b], v: v, w: c.values[v], memo: map[*mir.Block]*mir.Value{}}

			for _, u := range outside {
				var at *mir.Block

				if u.User != nil && u.User.Op == mir.OpPhi {
					// A phi operand is read at the end of its
					// predecessor.
					at = u.User.Block.Preds[u.Index]
				} else {
					at = useBlock(u)
				}

				if x := r.read(at); x != v {
					setUse(u, x)
				}
			}
		}
	}
}

// indexStates records the block of every state's user. The callers'
// states of an inlined body's (Outer, M4b) get a block of the body: the
// body's blocks all see the same definitions of the callers' slots.
func indexStates(f *mir.Func) map[*mir.FrameState]*mir.Block {
	m := map[*mir.FrameState]*mir.Block{}
	add := func(s *mir.FrameState, b *mir.Block) {
		for ; s != nil; s = s.Outer {
			if _, ok := m[s]; !ok {
				m[s] = b
			}
		}
	}

	for _, b := range f.Blocks {
		for _, v := range b.Insts {
			add(v.State, b)
		}

		add(b.Term.State, b)
	}

	return m
}

// setUse makes use u use x.
func setUse(u mir.Use, x *mir.Value) {
	switch {
	case u.User != nil:
		u.User.SetArg(u.Index, x)
	case u.Block != nil:
		t := u.Block.Term
		t.Args = slices.Clone(t.Args)
		t.Args[u.Index] = x
		u.Block.SetTerm(t)
	default:
		u.State.SetSlot(u.Index, x)
	}
}

// ssaReader finds the definition of a value with two versions (v in def,
// w in copyDef) that reaches the end of a block.
type ssaReader struct {
	f            *mir.Func
	def, copyDef *mir.Block
	v, w         *mir.Value
	memo         map[*mir.Block]*mir.Value
}

func (r *ssaReader) read(b *mir.Block) *mir.Value {
	switch b {
	case r.def:
		return r.v
	case r.copyDef:
		return r.w
	}

	if x, ok := r.memo[b]; ok {
		return x
	}

	if len(b.Preds) == 1 {
		x := r.read(b.Preds[0])
		r.memo[b] = x

		return x
	}

	// A placeholder phi breaks cycles; it is removed if trivial.
	phi := b.NewPhi(r.v.Rep)
	phi.Type = r.v.Type
	r.memo[b] = phi

	for _, p := range b.Preds {
		phi.AddArg(r.read(p))
	}

	var same *mir.Value

	for _, a := range phi.Args {
		if a == phi || a == same {
			continue
		}

		if same != nil {
			return phi
		}

		same = a
	}

	if same == nil {
		same = r.v
	}

	phi.ReplaceAllUsesWith(same)
	_ = r.f.RemoveValue(phi)

	for k, x := range r.memo {
		if x == phi {
			r.memo[k] = same
		}
	}

	return same
}
