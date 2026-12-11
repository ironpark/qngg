package opt

import (
	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

// InferTypes narrows the TypeSet of every value of a Finalize'd function
// to what its definition can produce given its operands' types (plan §5
// step 4, the O0 "simple" type propagation; plan D6). Types stay upper
// bounds: every rule below holds for every input of the given types,
// without guards, so the result is sound whatever runs (a valueOf that
// returns a BigInt, a getter, a proxy).
//
// The analysis is an optimistic forward fixpoint over the SSA graph: phis
// start empty and grow to the union of their operands until nothing
// changes; the lattice (TypeSet bits) is finite and every transfer
// function is monotone, so it terminates.
//
// What it buys O0: the RC pass tracks only values that may be refcounted
// (rc.RCTypes), so numbers proved here need no Dup or Free; and the
// lowering skips the tag checks and slow paths its operands' types rule
// out. fn, if non-nil, types constant pool entries.
func InferTypes(f *mir.Func, fn *qjsbc.Func) {
	vals := make([]*mir.Value, 0, f.NumValues)

	for _, b := range f.Blocks {
		for _, v := range b.Phis {
			if v.Rep == mir.RepTagged {
				vals = append(vals, v)
			}
		}

		for _, v := range b.Insts {
			if v.Rep == mir.RepTagged {
				vals = append(vals, v)
			}
		}
	}

	// Start from nothing and iterate in reverse postorder until no type
	// grows: an operand is computed before its user except across back
	// edges, so only loop phis and their dependents change after the first
	// round.
	for _, v := range vals {
		v.Type = mir.TNone
	}

	for changed := true; changed; {
		changed = false

		for _, v := range vals {
			t := transfer(v, fn)
			if v.Op == mir.OpPhi {
				t |= v.Type
			}

			if t != v.Type {
				v.Type = t
				changed = true
			}
		}
	}
}

// InferTypesPass runs InferTypes without a constant pool.
var InferTypesPass = mir.Pass{Name: "types", Run: func(f *mir.Func) error {
	InferTypes(f, nil)

	return nil
}}

// toNumericOK are the types whose ToNumeric is a Number without running
// JavaScript (a symbol throws, which produces no result).
const toNumericOK = mir.TUndefined | mir.TNull | mir.TBool | mir.TInt32 | mir.TDouble | mir.TString | mir.TSymbol

// numberOnly reports whether ToNumeric of every value of type t is a
// Number: t has no BigInt and no object (whose ToPrimitive may return
// one).
func numberOnly(t mir.TypeSet) bool {
	return t&^toNumericOK == 0
}

// notBigInt reports whether a binary operator on operands of types a and
// b cannot produce a BigInt: one operand always converts to a Number, and
// mixing a BigInt with a Number throws a TypeError.
func notBigInt(a, b mir.TypeSet) bool {
	return numberOnly(a) || numberOnly(b)
}

// transfer returns the type v's definition produces from its operands'
// current types, within the op's declared type.
func transfer(v *mir.Value, fn *qjsbc.Func) mir.TypeSet {
	in := v.Info()
	decl := in.Type
	a := func(i int) mir.TypeSet { return v.Args[i].Type }

	switch v.Op {
	case mir.OpPhi:
		var t mir.TypeSet
		for _, x := range v.Args {
			t |= x.Type
		}

		return t
	case mir.OpConstFloat64:
		return mir.TDouble // boxed with the float64 tag, never as an int
	case mir.OpConstPool:
		return cpoolType(v, fn)
	case mir.OpCheckInit:
		return a(0) &^ mir.TUninit
	case mir.OpAssume, mir.OpCheckTag:
		return a(0) & mir.TypeSet(v.Aux)
	case mir.OpDup:
		return a(0)
	case mir.OpBox:
		switch v.Args[0].Rep {
		case mir.RepInt32:
			return mir.TInt32
		case mir.RepBool:
			return mir.TBool
		default:
			return mir.TNumber
		}
	case mir.OpProj:
		return projType(v)
	case mir.OpBinary:
		return binaryType(mir.BinaryOp(v.Aux), a(0), a(1))
	case mir.OpUnary:
		return unaryType(mir.UnaryOp(v.Aux), a(0))
	case mir.OpPostIncDec:
		if numberOnly(a(0)) {
			return mir.TNumber
		}

		return decl
	default:
		return decl
	}
}

// binaryType is the result type of a binary operator.
func binaryType(op mir.BinaryOp, x, y mir.TypeSet) mir.TypeSet {
	nb := notBigInt(x, y)

	switch op {
	case mir.BinAdd:
		// Strings concatenate; objects may convert to strings or BigInts.
		switch {
		case (x|y)&^(toNumericOK&^mir.TString) == 0:
			return mir.TNumber
		case nb:
			return mir.TNumber | mir.TString
		default:
			return mir.TNumeric | mir.TString
		}
	case mir.BinShr:
		return mir.TNumber // >>> throws on BigInts
	case mir.BinAnd, mir.BinOr, mir.BinXor, mir.BinShl, mir.BinSar:
		if nb {
			return mir.TInt32
		}

		return mir.TInt32 | mir.TBigInt
	default: // sub, mul, div, mod, pow
		if nb {
			return mir.TNumber
		}

		return mir.TNumeric
	}
}

// unaryType is the result type of a unary operator.
func unaryType(op mir.UnaryOp, x mir.TypeSet) mir.TypeSet {
	nb := numberOnly(x)

	switch op {
	case mir.UnPlus:
		return mir.TNumber // unary + throws on BigInts
	case mir.UnBitNot:
		if nb {
			return mir.TInt32
		}

		return mir.TInt32 | mir.TBigInt
	default: // neg, inc, dec
		if nb {
			return mir.TNumber
		}

		return mir.TNumeric
	}
}

// projType is the type of an extra result.
func projType(v *mir.Value) mir.TypeSet {
	p := v.Args[0]
	k := int(v.Aux)

	if p.Op == mir.OpPostIncDec && k == 1 && numberOnly(p.Args[0].Type) {
		return mir.TNumber
	}

	if extra := p.Info().Extra; k >= 1 && k <= len(extra) {
		return extra[k-1]
	}

	return v.Type
}

// cpoolType types a constant pool entry by its kind.
func cpoolType(v *mir.Value, fn *qjsbc.Func) mir.TypeSet {
	if fn == nil || v.Aux < 0 || int(v.Aux) >= len(fn.CPool) {
		return v.Info().Type
	}

	switch fn.CPool[v.Aux].Kind {
	case qjsbc.ConstUndefined:
		return mir.TUndefined
	case qjsbc.ConstNull:
		return mir.TNull
	case qjsbc.ConstBool:
		return mir.TBool
	case qjsbc.ConstInt32:
		return mir.TInt32
	case qjsbc.ConstFloat64:
		return mir.TDouble
	case qjsbc.ConstString:
		return mir.TString
	default:
		return v.Info().Type
	}
}
