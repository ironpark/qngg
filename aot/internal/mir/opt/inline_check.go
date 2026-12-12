package opt

import (
	"slices"

	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

// What an inlined body may hold (see inline.go): Inlinable says why a
// callee's MIR may not be inlined, InlineNumericGuards makes its numeric
// operators effect-free.

// Inlinable returns "" if cf, a callee built, speculated and prepared by
// InlineNumericGuards, may be inlined, else why not.
func Inlinable(cf *mir.Func) string {
	n := 0

	for _, b := range cf.Blocks {
		switch b.Term.Kind {
		case mir.TermReturn, mir.TermJump, mir.TermBranch, mir.TermDeopt:
		default:
			return "terminator " + b.Term.Kind.String()
		}

		if len(b.Term.Args) > 0 && b.Term.Kind == mir.TermReturn && b.Term.Args[0].Rep != mir.RepTagged {
			return "untagged return"
		}

		for _, v := range b.Phis {
			if v.Rep != mir.RepTagged && v.Rep != mir.RepInt32 && v.Rep != mir.RepFloat64 && v.Rep != mir.RepBool {
				return "phi rep"
			}
		}

		for _, v := range b.Insts {
			n++

			if why := inlinableValue(v); why != "" {
				return why
			}
		}
	}

	if n > MaxInlineValues {
		return "too large"
	}

	return ""
}

// inlinableValue returns why v may not be in an inlined body, or "".
func inlinableValue(v *mir.Value) string {
	if v.Site >= 0 {
		return "ic site " + v.Op.String()
	}

	switch v.Op {
	case mir.OpStackCheck, mir.OpParam, mir.OpThis, mir.OpNewTarget, mir.OpFuncObj:
		return ""
	case mir.OpArgCount:
		if v.NumUses() > 0 {
			return "argument count"
		}

		return ""
	case mir.OpConstPool, mir.OpLoadClosure, mir.OpStoreClosure, mir.OpNewClosure, mir.OpSpecialObject,
		mir.OpRest, mir.OpInitLocalRef, mir.OpLoadLocalRef, mir.OpStoreLocalRef, mir.OpCloseLocalRef,
		mir.OpCatch, mir.OpInterruptPoll, mir.OpStressCheck:
		return "op " + v.Op.String()
	case mir.OpToThis:
		// The this of a sloppy function: an object's is itself, and
		// Inline guards that the call's is one.
		if v.Args[0].Type&^mir.TObject == 0 || v.Args[0].Op == mir.OpThis {
			return ""
		}

		return "sloppy this"
	default:
	}

	if k := v.Info().Aux; (k == mir.AuxAtom || k == mir.AuxAtomFlags) && atomIsLocal(uint32(v.Aux)) {
		return "file-local atom"
	}

	if v.Info().Flags&(mir.FMayThrow|mir.FMayRunJS|mir.FObservesFrames) == 0 {
		return ""
	}

	if numericSafe(v) {
		return ""
	}

	return "may throw: " + v.Op.String()
}

// atomIsLocal reports whether atom a is a file-local atom, which code
// reads from its function's bytecode.
func atomIsLocal(a uint32) bool {
	return a >= uint32(qjsbc.FirstLocalAtom) && a&uint32(qjsbc.AtomTagInt) == 0
}

// numericSafe reports whether v, a generic operator, can neither throw nor
// run JavaScript given its operands' types: numbers, or for == and != a
// nullish operand; === and !== never do.
func numericSafe(v *mir.Value) bool {
	switch v.Op {
	case mir.OpStrictEq:
		return true
	case mir.OpBinary, mir.OpUnary, mir.OpPostIncDec:
		return allNumeric(v.Args)
	case mir.OpCompare:
		if op := mir.CompareOp(v.Aux); op == mir.CmpEq || op == mir.CmpNeq {
			a, b := v.Args[0].Type, v.Args[1].Type
			// Nullish, or two objects (or null and undefined): identity.
			if a&^mir.TNullish == 0 || b&^mir.TNullish == 0 || a&^objOrNullish == 0 && b&^objOrNullish == 0 {
				return true
			}
		}

		return allNumeric(v.Args)
	default:
		return false
	}
}

func allNumeric(args []*mir.Value) bool {
	for _, a := range args {
		if a.Type&^mir.TNumber != 0 {
			return false
		}
	}

	return true
}

// objOrNullish are the types == compares by identity with each other.
const objOrNullish = mir.TObject | mir.TNullish

// InlineNumericGuards adds before each numeric operator of cf whose
// operands are not known numbers a guard deopting unless they are, then
// re-infers types (fn is cf's bytecode). It returns the number of guards.
func InlineNumericGuards(cf *mir.Func, fn *qjsbc.Func) int {
	n := 0

	for _, b := range cf.Blocks {
		for i := 0; i < len(b.Insts); i++ {
			v := b.Insts[i]
			if !wantsNumeric(v) || v.State == nil || !mir.Guardable(v.State) ||
				!mir.CheckpointClear(cf, b, i, v.State) {
				continue
			}

			for k, a := range v.Args {
				if a.Type&^mir.TNumber == 0 || a.Type&mir.TNumber == 0 {
					continue
				}

				g := b.InsertValueAt(i, mir.OpCheckTag, int64(mir.TNumber), a)
				g.Type, g.PC = a.Type&mir.TNumber, v.PC
				g.State = cf.CopyState(v.State)
				v.SetArg(k, g)

				i++
				n++
			}
		}
	}

	if n > 0 {
		InferTypes(cf, fn)
	}

	return n
}

// eqGuard returns the types a guard can make both operands of v, an == or
// != that is not numericSafe, so that it is: numbers when one operand is
// one, else objects or nullish values (compared by identity) when both
// may be; 0 when none.
func eqGuard(v *mir.Value) mir.TypeSet {
	if v.Op != mir.OpCompare || numericSafe(v) {
		return 0
	}

	if op := mir.CompareOp(v.Aux); op != mir.CmpEq && op != mir.CmpNeq {
		return 0
	}

	a, b := v.Args[0].Type, v.Args[1].Type

	switch {
	case (a&^mir.TNumber == 0 || b&^mir.TNumber == 0) && a&mir.TNumber != 0 && b&mir.TNumber != 0:
		return mir.TNumber
	case a&objOrNullish != 0 && b&objOrNullish != 0:
		return objOrNullish
	default:
		return 0
	}
}

// wantsNumeric reports whether v is an operator InlineNumericGuards
// guards: arithmetic, and relational comparisons.
func wantsNumeric(v *mir.Value) bool {
	switch v.Op {
	case mir.OpBinary, mir.OpUnary, mir.OpPostIncDec:
		return true
	case mir.OpCompare:
		op := mir.CompareOp(v.Aux)

		return !slices.Contains([]mir.CompareOp{mir.CmpEq, mir.CmpNeq}, op)
	default:
		return false
	}
}
