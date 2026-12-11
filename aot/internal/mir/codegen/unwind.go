package codegen

import (
	"github.com/ironpark/qngg/aot/internal/mir"
)

// Unwind tells the code generator which owned values the frame must free
// when an exception leaves the function. It is the RC pass's annotation of
// the exception exits (plan §7); OwnershipUnwind derives it from the op
// table for MIR whose Dup and Free ops are explicit.
//
// Ownership contract the code generator assumes, beyond the op table:
//
//   - a value is owned by the frame from its definition when its op's
//     ResOwn is ResOwned (phis, projections, Dup and Catch included), until
//     an op consumes it (OpInfo.OperandOwn), a phi of a successor takes it
//     on the edge, or a terminator takes it: TermReturn, TermThrow and
//     TermTailCall consume all their operands; TermBranch borrows its
//     condition (an i32);
//   - an op that throws has consumed the operands the op table says it
//     consumes, and nothing else; its results are not defined.
type Unwind interface {
	// Op returns the values to free when op v exits the function by an
	// exception: the owned values just before v minus the operands v
	// consumes. It is not asked for an op whose exception goes to a
	// landing pad (the last op of a block ending in TermTry).
	Op(v *mir.Value) []*mir.Value
	// Term returns the values to free when the terminator of b (a
	// TermThrow without a landing pad, or a TermTailCall whose call
	// throws) leaves the function, the terminator's operands excluded.
	Term(b *mir.Block) []*mir.Value
	// Pad returns the values to free when the exception leaves the
	// function from landing pad pad, after the pad's IteratorCloseThrow
	// ops: always for a rethrowing pad, and for an uncatchable exception
	// on a pad that enters a handler. The pad's Catch value is excluded
	// (the exception stays pending).
	Pad(pad *mir.Block) []*mir.Value
}

// OwnershipUnwind computes the Unwind of f by a forward dataflow of the
// owned values over the ownership contract above. At a join it keeps the
// values owned on every incoming edge.
func OwnershipUnwind(f *mir.Func) Unwind {
	u := &ownUnwind{
		op:   map[*mir.Value][]*mir.Value{},
		term: map[*mir.Block][]*mir.Value{},
		pad:  map[*mir.Block][]*mir.Value{},
	}
	u.run(f)

	return u
}

type ownUnwind struct {
	op   map[*mir.Value][]*mir.Value
	term map[*mir.Block][]*mir.Value
	pad  map[*mir.Block][]*mir.Value
}

func (u *ownUnwind) Op(v *mir.Value) []*mir.Value   { return u.op[v] }
func (u *ownUnwind) Term(b *mir.Block) []*mir.Value { return u.term[b] }
func (u *ownUnwind) Pad(b *mir.Block) []*mir.Value  { return u.pad[b] }

// rcTypes are the types whose values may carry a reference count.
const rcTypes = mir.TString | mir.TSymbol | mir.TBigInt | mir.TObject

// ownsResult reports whether v's definition gives the frame a reference
// that must be released.
func ownsResult(v *mir.Value) bool {
	return v.Rep == mir.RepTagged && v.Info().ResOwn == mir.ResOwned && v.Type&rcTypes != 0
}

// isPad reports whether b is a landing pad.
func isPad(b *mir.Block) bool {
	return len(b.Insts) > 0 && b.Insts[0].Op == mir.OpCatch
}

func (u *ownUnwind) run(f *mir.Func) {
	n := len(f.Blocks)
	in := make([]mir.BitSet, n) // nil: not reached yet (top)
	// out[b][k] is the owned set leaving b along edge k.
	out := make([][]mir.BitSet, n)

	byID := make([]*mir.Value, f.NumValues)

	for _, b := range f.Blocks {
		for _, v := range b.Phis {
			byID[v.ID] = v
		}

		for _, v := range b.Insts {
			byID[v.ID] = v
		}
	}

	list := func(s mir.BitSet) []*mir.Value {
		var vs []*mir.Value

		for _, id := range s.Members() {
			if v := byID[id]; v != nil {
				vs = append(vs, v)
			}
		}

		return vs
	}

	cur := mir.NewBitSet(f.NumValues)
	tmp := mir.NewBitSet(f.NumValues)

	for changed := true; changed; {
		changed = false

		for bi, b := range f.Blocks {
			// Meet over the reached incoming edges.
			clear(cur)

			first := true

			for _, p := range b.Preds {
				po := out[p.ID]
				if po == nil {
					continue
				}

				for k, s := range p.Succs {
					if s != b || po[k] == nil {
						continue
					}

					if first {
						copy(cur, po[k])
						first = false
					} else {
						intersect(cur, po[k])
					}
				}
			}

			if first && bi != 0 {
				continue // unreached so far
			}

			for _, phi := range b.Phis {
				if ownsResult(phi) {
					cur.Add(phi.ID)
				}
			}

			if in[bi] == nil {
				in[bi] = mir.NewBitSet(f.NumValues)
			}

			copy(in[bi], cur)

			u.block(b, cur, tmp, list)

			if out[bi] == nil {
				out[bi] = make([]mir.BitSet, len(b.Succs))
			}

			for k, s := range b.Succs {
				var e mir.BitSet

				switch {
				case b.Term.Kind == mir.TermTry && k == 1:
					e = excOut(b, in[bi])
				case b.Term.Kind == mir.TermThrow:
					e = cloneSet(cur) // into the pad: the thrown value is consumed
				default:
					e = cloneSet(cur)

					pos := predIndex(s, b, k)
					for _, phi := range s.Phis {
						if pos >= 0 && pos < len(phi.Args) {
							e.Remove(phi.Args[pos].ID)
						}
					}
				}

				if out[bi][k] == nil || !equalSet(out[bi][k], e) {
					out[bi][k] = e
					changed = true
				}
			}
		}
	}
}

// block runs the transfer function of b from the owned set cur (in
// place), recording the exit sets of its throwing ops and terminator.
func (u *ownUnwind) block(b *mir.Block, cur, tmp mir.BitSet, list func(mir.BitSet) []*mir.Value) {
	insts := b.Insts

	if isPad(b) {
		// A pad runs its closes first, with the exception pending; then a
		// pad entering a handler pops the exception and runs the rest
		// (Dup and Free ops of the RC pass) in order. See gen.pad.
		for _, v := range insts[1:] {
			if v.Op == mir.OpIteratorCloseThrow {
				cur.Remove(v.Args[0].ID)
			}
		}

		copy(tmp, cur)
		u.pad[b] = list(tmp)

		if b.Term.Kind != mir.TermJump {
			clear(cur)

			return
		}

		if ownsResult(insts[0]) {
			cur.Add(insts[0].ID)
		}

		var rest []*mir.Value

		for _, v := range insts[1:] {
			if v.Op != mir.OpIteratorCloseThrow {
				rest = append(rest, v)
			}
		}

		insts = rest
	}

	for i, v := range insts {
		in := v.Info()

		if in.Flags&mir.FMayThrow != 0 && !(i == len(insts)-1 && b.Term.Kind == mir.TermTry &&
			in.Flags&mir.FUncatchable == 0) {
			copy(tmp, cur)

			for k, a := range v.Args {
				if in.OperandOwn(k) == mir.Consume {
					tmp.Remove(a.ID)
				}
			}

			u.op[v] = list(tmp)
		}

		for k, a := range v.Args {
			if in.OperandOwn(k) == mir.Consume {
				cur.Remove(a.ID)
			}
		}

		if ownsResult(v) {
			cur.Add(v.ID)
		}
	}

	switch b.Term.Kind {
	case mir.TermThrow, mir.TermTailCall:
		for _, a := range b.Term.Args {
			cur.Remove(a.ID)
		}

		if !(b.Term.Kind == mir.TermThrow && len(b.Succs) == 1) {
			u.term[b] = list(cur)
		}
	case mir.TermReturn:
		for _, a := range b.Term.Args {
			cur.Remove(a.ID)
		}
	default:
	}
}

// excOut is the owned set on the exception edge of a block ending in
// TermTry: the set before its last op, minus the operands it consumes.
func excOut(b *mir.Block, in mir.BitSet) mir.BitSet {
	s := cloneSet(in)

	for i, v := range b.Insts {
		info := v.Info()

		for k, a := range v.Args {
			if info.OperandOwn(k) == mir.Consume {
				s.Remove(a.ID)
			}
		}

		if i < len(b.Insts)-1 && ownsResult(v) {
			s.Add(v.ID)
		}
	}

	return s
}

// predIndex returns the position of edge k of p in s.Preds.
func predIndex(s, p *mir.Block, k int) int {
	n := 0

	for j := range k {
		if p.Succs[j] == s {
			n++
		}
	}

	for i, q := range s.Preds {
		if q == p {
			if n == 0 {
				return i
			}

			n--
		}
	}

	return -1
}

func cloneSet(s mir.BitSet) mir.BitSet {
	return append(mir.BitSet(nil), s...)
}

func intersect(s, o mir.BitSet) {
	for i := range s {
		s[i] &= o[i]
	}
}

func equalSet(a, b mir.BitSet) bool {
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}

	return true
}
