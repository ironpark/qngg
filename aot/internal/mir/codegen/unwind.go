package codegen

import (
	"slices"

	"github.com/ironpark/qngg/aot/internal/mir"
)

// Unwind tells the code generator which owned values the frame must free
// when an exception leaves the function: the exit annotations of the RC
// pass (*rc.Result implements it).
type Unwind interface {
	// UnwindSet returns the values to free when op v exits the function
	// by an exception, after its Consume operands are taken. For a
	// landing pad's Catch it is what is held when the pad starts (asked
	// for an uncatchable exception on a pad entering a handler).
	UnwindSet(v *mir.Value) []*mir.Value
	// TermUnwindSet returns the values still held at the terminator of b
	// once its operands are taken: for a TermThrow without a landing pad,
	// freed on the exit after the throw, and for a TermTailCall, freed
	// before the call.
	TermUnwindSet(b *mir.Block) []*mir.Value
}

// rcTypes are the types whose values may carry a reference count.
const rcTypes = mir.TString | mir.TSymbol | mir.TBigInt | mir.TObject

// isPad reports whether b is a landing pad.
func isPad(b *mir.Block) bool {
	return len(b.Insts) > 0 && b.Insts[0].Op == mir.OpCatch
}

// padExit returns what landing pad b frees when it leaves the function:
// for a rethrowing pad, its TermUnwindSet; for a pad entering a handler,
// on an uncatchable exception (gen.pad: after the ops not reading the
// Catch value), the Catch's UnwindSet updated by those ops (Dups add,
// Frees and closes take).
func padExit(u Unwind, b *mir.Block) []*mir.Value {
	if b.Term.Kind != mir.TermJump {
		return u.TermUnwindSet(b)
	}

	held := slices.Clone(u.UnwindSet(b.Insts[0]))
	dep := catchDependent(b)

	for _, v := range b.Insts[1:] {
		if dep[v] {
			continue
		}

		in := v.Info()

		for k, a := range v.Args {
			if in.OperandOwn(k) == mir.Consume {
				if i := slices.Index(held, a); i >= 0 {
					held = slices.Delete(held, i, i+1)
				}
			}
		}

		if v.Op == mir.OpDup {
			held = append(held, v)
		}
	}

	return held
}

// predIndex returns the index in s.Preds of the k-th successor edge of p
// (which goes to s).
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
