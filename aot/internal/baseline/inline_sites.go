package baseline

import (
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
)

// InlinedCall is a call site Tier 1.5 inlines (InlinedCalls).
type InlinedCall struct {
	// Arms are the inlined callees: one for a monomorphic site, 2-4 for
	// a polymorphic dispatch.
	Arms []InlinedArm
}

// InlinedArm is a callee Tier 1.5 inlines at a site, with the calls it
// inlines in turn, by the callee's call instruction.
type InlinedArm struct {
	CalleeBC uint32
	Nested   map[int]InlinedCall
}

// InlinedCalls returns the call sites of fn, by call instruction, at which
// Tier 1.5 compiled with feedback fb inlines (fb.Inlines holds candidates,
// a superset: the bodies Tier 1.5 rejects are not in it), or nil. MIR O2
// compares what it inlines with this.
func InlinedCalls(fn *qjsbc.Func, fb *SpecFeedback, abi *rtabi.ABI) map[int]InlinedCall {
	if fn == nil || fb == nil || len(fb.Inlines) == 0 {
		return nil
	}

	if reason, _ := unsupportedReason(fn); reason != "" {
		return nil
	}

	cfg, err := buildCFG(fn)
	if err != nil {
		return nil
	}

	byCall, _ := prepareSpecInlinesWithABI(cfg, fb, abi)

	return inlinedCallsOf(byCall)
}

func inlinedCallsOf(byCall map[int]*preparedInline) map[int]InlinedCall {
	if len(byCall) == 0 {
		return nil
	}

	out := make(map[int]InlinedCall, len(byCall))

	for idx, p := range byCall {
		arms := p.polyArms
		if len(arms) == 0 {
			arms = []*preparedInline{p}
		}

		c := InlinedCall{Arms: make([]InlinedArm, 0, len(arms))}
		for _, a := range arms {
			c.Arms = append(c.Arms, InlinedArm{CalleeBC: a.target.CalleeBC, Nested: inlinedCallsOf(a.nestedInlines)})
		}

		out[idx] = c
	}

	return out
}
