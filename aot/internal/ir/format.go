package ir

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Format renders f as deterministic, human-readable text for test failure
// messages and debugging: a header line, then for each block a label line,
// one line per value (phis first) and one line for the terminator. It is
// safe on malformed IR (nil blocks, values or operands, out-of-range ops)
// and never panics. The text is not a stable format; do not parse it.
func Format(f *Func) string {
	if f == nil {
		return "<nil func>\n"
	}

	var sb strings.Builder

	params := make([]string, len(f.Params))
	for i, p := range f.Params {
		params[i] = fmt.Sprintf("p%d %s", i, typeString(p))
	}

	fmt.Fprintf(&sb, "func f%d %s(%s) %s  ; %d values\n",
		f.Index, f.Name, strings.Join(params, ", "), typeString(f.Result), f.NumValues)

	for i, b := range f.Blocks {
		if b == nil {
			fmt.Fprintf(&sb, "<nil block at Blocks[%d]>\n", i)

			continue
		}

		formatBlock(&sb, b)
	}

	return sb.String()
}

func formatBlock(sb *strings.Builder, b *Block) {
	preds := make([]string, len(b.Preds))
	for i, p := range b.Preds {
		preds[i] = blockRef(p)
	}

	if len(preds) == 0 {
		fmt.Fprintf(sb, "b%d:\n", b.ID)
	} else {
		fmt.Fprintf(sb, "b%d:  ; preds: %s\n", b.ID, strings.Join(preds, " "))
	}

	for _, list := range [2][]*Value{b.Phis, b.Insts} {
		for _, v := range list {
			sb.WriteString("  ")
			sb.WriteString(formatValue(v))
			sb.WriteByte('\n')
		}
	}

	sb.WriteString("  ")
	sb.WriteString(formatTerm(b))
	sb.WriteByte('\n')
}

func formatValue(v *Value) string {
	if v == nil {
		return "<nil value>"
	}

	var body string

	switch v.Op {
	case OpParam:
		body = fmt.Sprintf("param %d", v.Aux)
	case OpConstNum:
		body = "constnum " + formatNum(v.Num)
	case OpConstBool:
		body = "constbool " + formatBool(v.Aux)
	case OpPhi:
		body = "phi " + formatPhiArgs(v)
	case OpMath:
		body = "math." + mathName(v.Aux) + " " + valueRefs(v.Args)
	case OpCall:
		body = fmt.Sprintf("call f%d(%s)", v.Aux, valueRefs(v.Args))
	case OpArrayLoad:
		body = "arrayload " + valueRefs(v.Args) + " oob=" + oobName(v.OOB)
	default:
		body = strings.TrimSuffix(opName(v.Op)+" "+valueRefs(v.Args), " ")
	}

	return fmt.Sprintf("v%d = %s : %s", v.ID, body, typeString(v.Type))
}

func formatPhiArgs(v *Value) string {
	parts := make([]string, len(v.Args))

	for i, a := range v.Args {
		from := "?"
		if v.Block != nil && i < len(v.Block.Preds) {
			from = blockRef(v.Block.Preds[i])
		}

		parts[i] = from + ": " + valueRef(a)
	}

	return "[" + strings.Join(parts, ", ") + "]"
}

func formatTerm(b *Block) string {
	t := &b.Term
	succ := func(i int) string {
		if i < len(b.Succs) {
			return blockRef(b.Succs[i])
		}

		return "?"
	}

	switch t.Kind {
	case TermJump:
		return "jump " + succ(0)
	case TermBranch:
		return "branch " + valueRef(t.Cond) + " -> " + succ(0) + ", " + succ(1)
	case TermReturn:
		if t.Value == nil {
			return "return"
		}

		return "return " + valueRef(t.Value)
	case TermTailCall:
		return fmt.Sprintf("tailcall f%d(%s)", t.Callee, valueRefs(t.Args))
	case TermBail:
		return "bail " + bailName(t.Bail)
	case TermInvalid:
		return "<no terminator>"
	default:
		return fmt.Sprintf("<terminator kind %d>", t.Kind)
	}
}

func formatNum(x float64) string {
	if math.IsNaN(x) {
		// Plain NaN for the canonical quiet NaN and Go's math.NaN(); the bit
		// pattern for any other payload or sign.
		if bits := math.Float64bits(x); bits != 0x7ff8000000000000 && bits != math.Float64bits(math.NaN()) {
			return fmt.Sprintf("NaN(%#x)", bits)
		}

		return "NaN"
	}

	return strconv.FormatFloat(x, 'g', -1, 64)
}

func formatBool(aux int64) string {
	switch aux {
	case 0:
		return "false"
	case 1:
		return "true"
	default:
		return fmt.Sprintf("<aux %d>", aux)
	}
}

func valueRef(v *Value) string {
	if v == nil {
		return "_"
	}

	return "v" + strconv.Itoa(v.ID)
}

func valueRefs(vs []*Value) string {
	parts := make([]string, len(vs))
	for i, v := range vs {
		parts[i] = valueRef(v)
	}

	return strings.Join(parts, ", ")
}

func blockRef(b *Block) string {
	if b == nil {
		return "<nil>"
	}

	return "b" + strconv.Itoa(b.ID)
}

func opName(op Op) string {
	if int(op) < NumOps {
		return Ops[op].Name
	}

	return fmt.Sprintf("op(%d)", op)
}

func mathName(aux int64) string {
	if aux > int64(MathInvalid) && aux < int64(NumMathFns) {
		return MathFns[aux].Name
	}

	return fmt.Sprintf("fn(%d)", aux)
}

func oobName(m OOBMode) string {
	switch m {
	case OOBUnset:
		return "unset"
	case OOBNaN:
		return "nan"
	case OOBBail:
		return "bail"
	default:
		return fmt.Sprintf("mode(%d)", m)
	}
}

func bailName(c BailCode) string {
	switch c {
	case BailNone:
		return "none"
	case BailRangeError:
		return "range-error"
	case BailMemoryLimit:
		return "memory-limit"
	case BailOutOfBounds:
		return "out-of-bounds"
	case BailTDZ:
		return "tdz"
	default:
		return fmt.Sprintf("code(%d)", c)
	}
}

func termName(k TermKind) string {
	switch k {
	case TermInvalid:
		return "invalid"
	case TermJump:
		return "jump"
	case TermBranch:
		return "branch"
	case TermReturn:
		return "return"
	case TermTailCall:
		return "tailcall"
	case TermBail:
		return "bail"
	default:
		return fmt.Sprintf("kind(%d)", k)
	}
}

func typeString(t Type) string {
	switch t.Kind {
	case KindNumber:
		return withElem("number", t.Elem)
	case KindBool:
		return withElem("bool", t.Elem)
	case KindUndef:
		return withElem("undef", t.Elem)
	case KindUninit:
		return withElem("uninit", t.Elem)
	case KindIgnored:
		return withElem("ignored", t.Elem)
	case KindInvalid:
		return withElem("novalue", t.Elem)
	case KindArray:
		if name := t.Elem.CtorName(); name != "" {
			return name
		}

		return fmt.Sprintf("array(elem %d)", t.Elem)
	default:
		return fmt.Sprintf("kind(%d)", t.Kind)
	}
}

// withElem shows a stray Elem on a non-array type, which is malformed.
func withElem(name string, e Elem) string {
	if e == ElemNone {
		return name
	}

	return fmt.Sprintf("%s(elem %d)", name, e)
}
