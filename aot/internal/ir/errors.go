package ir

import "errors"

// ErrIrreducible reports a control-flow graph that is not reducible.
var ErrIrreducible = errors.New("ir: irreducible control flow")

// VerifyError reports an IR invariant violation found by Verify. It always
// indicates a compiler bug, never bad user input.
type VerifyError struct {
	Func  string
	Block int // block ID, -1 if not block-specific
	Value int // value ID, -1 if not value-specific
	Msg   string
}

func (e *VerifyError) Error() string {
	return "ir: verify " + e.Func + ": " + e.Msg
}
