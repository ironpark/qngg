package rc

import (
	"fmt"
	"slices"

	"github.com/ironpark/qngg/aot/internal/mir"
)

// Result holds what the code generator needs besides the Dup and Free ops
// Insert put into the function: the references to release where control
// leaves the function abnormally. Every list is ordered by descending
// Value.ID (the latest definition first, IDs as Insert's final Finalize
// numbered them), so the sets of nearby exits tend to share suffixes and
// one cleanup chain (baseline's waterfall) can serve them: an exit enters
// the chain at its first value and falls through to the end.
//
// The lists are keyed by the *mir.Value and *mir.Block they annotate.
// Passes that run after Insert must not remove, add or move Tagged values
// (the code generator only lowers).
type Result struct {
	unwind     map[*mir.Value][]*mir.Value
	termUnwind map[*mir.Block][]*mir.Value
	held       map[*mir.Value][]*mir.Value
	termHeld   map[*mir.Block][]*mir.Value

	// Stats counts what Insert did.
	Stats Stats
}

// Stats counts the work of Insert on one function.
type Stats struct {
	// Dups and Frees are the Dup and Free ops inserted; PromotedHeap
	// counts the Dups (among Dups) that keep a heap-borrowed value past
	// the end of its borrow.
	Dups, Frees, PromotedHeap int
	// SplitEdges is the number of critical edges split to hold Frees.
	SplitEdges int
	// Cancelled counts the Dup/Free pairs removed (see the package
	// documentation: none are expected).
	Cancelled int
	// NaiveDups and NaiveFrees are what a scheme that dups every use of a
	// refcounted value (each operand, phi operand and terminator operand
	// taking its own reference, as baseline's get_loc does) would insert:
	// a Dup per use, a Free per borrowing use and per owned definition.
	NaiveDups, NaiveFrees int
	// FastPathDups are the inserted Dups whose only use is a Consume
	// operand of an op that baseline lowers with an inline fast path
	// (arithmetic, comparisons, property and element stores, calls): the
	// cost of mirroring the helpers' ownership, which a lowering could
	// move to its helper path.
	FastPathDups int
}

// Add adds o to s.
func (s *Stats) Add(o Stats) {
	s.Dups += o.Dups
	s.Frees += o.Frees
	s.PromotedHeap += o.PromotedHeap
	s.SplitEdges += o.SplitEdges
	s.Cancelled += o.Cancelled
	s.NaiveDups += o.NaiveDups
	s.NaiveFrees += o.NaiveFrees
	s.FastPathDups += o.FastPathDups
}

// UnwindSet returns the owned values whose references the code generator
// must release when op v raises an exception that leaves the function: v
// may throw (FMayThrow), its Consume operands are already released (the
// helpers free them on error too) and its results do not exist. For the
// trying op of a TermTry block it is the set the landing pad receives;
// the pad's leading Catch has the same set, for an uncatchable exception
// (which never takes the pad: qjs_rt_catch_exception reports it, and the
// function leaves). It returns nil for an op that cannot throw.
func (r *Result) UnwindSet(v *mir.Value) []*mir.Value { return r.unwind[v] }

// TermUnwindSet returns the owned values to release when b's terminator
// leaves the function: a throw without a landing pad (after
// qjs_rt_throw took the thrown value) or a tail call (after the callee,
// this and arguments were evaluated, before the call, which consumes
// them). Other terminators return nil: a return's Frees precede it.
func (r *Result) TermUnwindSet(b *mir.Block) []*mir.Value { return r.termUnwind[b] }

// HeldBefore returns the owned values whose references the function holds
// just before op v (after the Dups inserted for v), for an op with a frame
// state: the input of DeoptExit.
func (r *Result) HeldBefore(v *mir.Value) []*mir.Value { return r.held[v] }

// DeoptExit is how a deopt exit at a frame state hands the frame's
// references over to the interpreter (plan §6.1): each slot's value is
// written to the spill buffer, which owns it afterwards.
type DeoptExit struct {
	State *mir.FrameState
	// Move[i] reports that slot i (State's slots in NumSlots order, then
	// its Outer states') takes the reference the function holds: write the
	// value without a Dup. Other slots holding a refcounted value are
	// dup'd into the buffer (a borrowed value, a constant, or a second
	// slot of a value already moved).
	Move []bool
	// Free are the held values no slot takes: release them before
	// resuming.
	Free []*mir.Value
}

// DeoptExitAt returns the deopt exit of op v at its frame state, as if v
// deopted before executing (O0 has no guards; the deopt stress mode and
// O2's guards use this). ok is false without a state or after InsertO0.
func (r *Result) DeoptExitAt(v *mir.Value) (DeoptExit, bool) {
	held, ok := r.held[v]
	if !ok || v.State == nil {
		return DeoptExit{}, false
	}

	return deoptExit(v.State, held), true
}

// TermDeoptExit is DeoptExitAt for the terminator of b (a throw, tail call
// or deopt terminator with a state).
func (r *Result) TermDeoptExit(b *mir.Block) (DeoptExit, bool) {
	held, ok := r.termHeld[b]
	if !ok || b.Term.State == nil {
		return DeoptExit{}, false
	}

	return deoptExit(b.Term.State, held), true
}

func deoptExit(s *mir.FrameState, held []*mir.Value) DeoptExit {
	in := make(map[*mir.Value]bool, len(held))
	for _, h := range held {
		in[h] = true
	}

	n := 0
	for o := s; o != nil; o = o.Outer {
		n += o.NumSlots()
	}

	d := DeoptExit{State: s, Move: make([]bool, n)}

	stateValues(s, func(i int, v *mir.Value) {
		if i >= n {
			return // a virtual object's: borrowed
		}

		if h := Holder(v); h != nil && in[h] {
			d.Move[i] = true

			delete(in, h)
		}
	})

	for _, h := range held {
		if in[h] {
			d.Free = append(d.Free, h)
		}
	}

	return d
}

// sortExit orders an exit list by descending ID.
func sortExit(vs []*mir.Value) {
	slices.SortFunc(vs, func(a, b *mir.Value) int { return b.ID - a.ID })
}

func (s *Stats) String() string {
	return fmt.Sprintf("dups %d (heap %d, fast-path %d) frees %d split %d cancelled %d; naive dups %d frees %d",
		s.Dups, s.PromotedHeap, s.FastPathDups, s.Frees, s.SplitEdges, s.Cancelled, s.NaiveDups, s.NaiveFrees)
}
