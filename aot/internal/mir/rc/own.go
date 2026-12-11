package rc

import "github.com/ironpark/qngg/aot/internal/mir"

// RCTypes are the TypeSet members whose values may carry a reference
// count (JS_VALUE_HAS_REF_COUNT). A Tagged value whose type has none of
// them is not tracked: copying, using or consuming it needs no Dup or Free.
const RCTypes = mir.TString | mir.TSymbol | mir.TBigInt | mir.TObject

// Kind is the ownership kind of a value (plan D4).
type Kind uint8

// Ownership kinds.
const (
	// KindNone: not tracked (no result, not Tagged, or no refcounted
	// type, or an alias of such a value).
	KindNone Kind = iota
	// KindOwned: the value holds one reference, which exactly one consume
	// (a Consume operand, a phi operand, a consuming terminator, a Free or
	// an exit annotation) must release on every path.
	KindOwned
	// KindFrame: borrowed for the whole call (parameters, this,
	// new_target, the function object, constants); never freed.
	KindFrame
	// KindHeap: borrowed from a heap location (a var_ref); valid in its
	// block until the first op that writes the location's category or may
	// run JavaScript (see Clobbers).
	KindHeap
	// KindArg: an alias of operand ResFrom (CheckInit, CheckTag): the same
	// reference, valid while its root is.
	KindArg
)

var kindNames = [...]string{"none", "owned", "frame", "heap", "alias"}

func (k Kind) String() string {
	if int(k) < len(kindNames) {
		return kindNames[k]
	}

	return "kind?"
}

// KindOf returns the ownership kind of v.
func KindOf(v *mir.Value) Kind {
	if v == nil || v.Rep != mir.RepTagged || v.Type&RCTypes == 0 {
		return KindNone
	}

	if v.Op == mir.OpPhi {
		return KindOwned
	}

	in := v.Info()

	switch in.ResOwn {
	case mir.ResOwned:
		return KindOwned
	case mir.ResBorrowFrame:
		return KindFrame
	case mir.ResBorrowHeap:
		return KindHeap
	case mir.ResBorrowArg:
		if in.ResFrom >= len(v.Args) || KindOf(v.Args[in.ResFrom]) == KindNone {
			return KindNone
		}

		return KindArg
	default:
		return KindNone
	}
}

// Root follows the aliases of v (KindArg) to the value whose reference v
// is: v itself unless v is an alias.
func Root(v *mir.Value) *mir.Value {
	for range 1 << 16 {
		if KindOf(v) != KindArg {
			return v
		}

		v = v.Args[v.Info().ResFrom]
	}

	return v
}

// Holder returns the owned value whose reference v is (v or the root of
// the alias v), nil if v is borrowed or not tracked. Consuming v consumes
// the holder's reference; borrowing v needs the holder held.
func Holder(v *mir.Value) *mir.Value {
	if KindOf(v) == KindNone {
		return nil
	}

	if r := Root(v); KindOf(r) == KindOwned {
		return r
	}

	return nil
}

// Clobbers reports whether op ends the borrow of the heap-borrowed value
// root (KindHeap): op writes a category root's op reads, or may run
// JavaScript (which writes every category). A clobbering op may not
// borrow root as an operand: its own execution may release it.
func Clobbers(op *mir.Value, root *mir.Value) bool {
	return op.Info().Writes&root.Info().Reads != 0
}

// OperandOwn returns how v treats operand i: the op table's Own, Consume
// for phi operands (on the incoming edge), and Borrow for the operand of
// a projection, which names a result of its operand's op rather than
// using a value (see UsesValues).
func OperandOwn(v *mir.Value, i int) mir.Own {
	if v.Op == mir.OpPhi {
		return mir.Consume
	}

	return v.Info().OperandOwn(i)
}

// UsesValues reports whether v's operands are value uses: every op's but
// a projection's, whose operand names the op whose result it reads.
func UsesValues(v *mir.Value) bool { return v.Op != mir.OpProj }

// TermConsumes reports whether the terminator of b consumes its operands:
// a return, a throw and a tail call do (the tail call's callee, this and
// arguments, as qjs_rt_call does); a branch's operand is a RepBool.
func TermConsumes(b *mir.Block) bool {
	switch b.Term.Kind {
	case mir.TermReturn, mir.TermThrow, mir.TermTailCall:
		return true
	default:
		return false
	}
}

// IsTryOp reports whether v is the trying op of a TermTry block (its last
// instruction).
func IsTryOp(v *mir.Value) bool {
	b := v.Block

	return b != nil && b.Term.Kind == mir.TermTry && len(b.Insts) > 0 && b.Insts[len(b.Insts)-1] == v
}

// MayThrow reports whether v may raise an exception (catchable or not).
func MayThrow(v *mir.Value) bool { return v.Info().Flags&mir.FMayThrow != 0 }

// stateValues calls fn with every slot value of s and its outer states,
// then with the values of s's virtual objects (M4d), numbered from the
// chain's slot count on: a deopt borrows those (the materialized object
// takes references of its own), so they extend liveness but no exit moves
// them.
func stateValues(s *mir.FrameState, fn func(slot int, v *mir.Value)) {
	base := 0
	inner := s

	defer func() {
		if inner == nil {
			return
		}

		for i := inner.NumSlots(); i < inner.NumAllSlots(); i++ {
			if v := inner.Slot(i).V; v != nil {
				fn(base+i-inner.NumSlots(), v)
			}
		}
	}()

	for ; s != nil; s = s.Outer {
		// The slots in NumSlots order (FrameState.Slot), read in place.
		i := base

		for _, part := range [...][]mir.Slot{s.Args, s.Vars, s.Stack} {
			for k := range part {
				if v := part[k].V; v != nil {
					fn(i+k, v)
				}
			}

			i += len(part)
		}

		if v := s.This.V; v != nil {
			fn(i, v)
		}

		if v := s.NewTarget.V; v != nil {
			fn(i+1, v)
		}

		base += s.NumSlots()
	}
}
