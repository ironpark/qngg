package ir

import "testing"

// TestOpSigsMatchOps keeps Verify's signature table consistent with the
// Ops table of the contract.
func TestOpSigsMatchOps(t *testing.T) {
	t.Parallel()

	special := map[Op]bool{OpInvalid: true, OpParam: true, OpPhi: true, OpMath: true, OpCall: true}

	for op := range Op(NumOps) {
		sig := opSigs[op]

		switch {
		case special[op]:
			if sig.args != nil || sig.res != resSpecial {
				t.Errorf("%s: special op has a fixed signature", Ops[op].Name)
			}
		case Ops[op].NumArgs != len(sig.args):
			t.Errorf("%s: %d operand types, Ops says %d", Ops[op].Name, len(sig.args), Ops[op].NumArgs)
		case sig.res == resSpecial:
			t.Errorf("%s: no result type", Ops[op].Name)
		}

		// A ToNumber context only makes sense on number operands.
		if numericOperands[op] {
			for i, c := range sig.args {
				if c != argNumber {
					t.Errorf("%s: operand %d is a numeric context but has class %v", Ops[op].Name, i, c)
				}
			}
		}
	}
}
