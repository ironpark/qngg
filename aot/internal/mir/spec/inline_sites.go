package spec

import (
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/rtmod"
)

// InlinedCall is a call site MIR O2 inlines (InlinedCalls).
type InlinedCall struct {
	// Arms are the inlined callees: one for a monomorphic site, 2-4 for
	// a polymorphic dispatch.
	Arms []InlinedArm
}

// InlinedArm is a callee MIR O2 inlines at a site, with the calls it
// inlines in turn, by the callee's call instruction.
type InlinedArm struct {
	CalleeBC uint32
	Nested   map[int]InlinedCall
}

// InlinedCalls returns the call sites of fn, by call instruction, at which
// the inline planner accepts targets from fb. MIR O2 checks the
// resulting plan against its own lowering.
func InlinedCalls(fn *qjsbc.Func, fb *Feedback, abi *rtabi.ABI) map[int]InlinedCall {
	if fn == nil || fb == nil || len(fb.Inlines) == 0 {
		return nil
	}

	if reason, _ := rtmod.UnsupportedReason(fn); reason != "" {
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
