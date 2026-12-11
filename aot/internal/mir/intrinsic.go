package mir

// MathOp is the operation of an OpMathF64 (an intrinsic call, M4b): its
// low byte is the kind, and a C function's (MathCFunc) table index is in
// the bits above.
type MathOp int64

// The kinds of MathOp.
const (
	MathSqrt  MathOp = iota + 1 // Math.sqrt(x)
	MathAbs                     // Math.abs(x)
	MathFloor                   // Math.floor(x)
	MathCeil                    // Math.ceil(x)
	MathTrunc                   // Math.trunc(x)
	MathMin                     // Math.min(x, y)
	MathMax                     // Math.max(x, y)
	MathCFunc                   // a JS_CFUNC_f_f or JS_CFUNC_f_f_f, called with its operands
)

// Kind returns op's kind.
func (op MathOp) Kind() MathOp { return op & 0xff }

// Table returns the table index of a MathCFunc op's C function.
func (op MathOp) Table() uint32 { return uint32(op >> 8) }

// MathCFuncOp returns the MathOp calling the C function at table index idx.
func MathCFuncOp(idx uint32) MathOp { return MathCFunc | MathOp(idx)<<8 }

// Arity returns the operand count of a kind other than MathCFunc.
func (op MathOp) Arity() int {
	if k := op.Kind(); k == MathMin || k == MathMax {
		return 2
	}

	return 1
}
