package mir

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Format returns a deterministic textual form of f: blocks in order, then
// frame states and IC sites. Every line depends only on the function's
// contents and IDs, so it is fit for golden tests.
func Format(f *Func) string {
	var b strings.Builder

	fmt.Fprintf(&b, "func %s args=%d vars=%d stack=%d", f.Name, f.Frame.NumArgs, f.Frame.NumVars, f.Frame.StackSize)

	if caps := capturedList(f.Frame.Captured); caps != "" {
		fmt.Fprintf(&b, " captured=[%s]", caps)
	}

	b.WriteString("\n")

	for _, blk := range f.Blocks {
		formatBlock(&b, f, blk)
	}

	for _, s := range f.States {
		formatState(&b, s)
	}

	for _, s := range f.Sites {
		fmt.Fprintf(&b, "site %d %s pc=%d copy=%d inst=%d\n", s.Index, SiteKindName(s.Kind), s.PC, s.CopyID, s.InstIdx)
	}

	if f.ICCount != len(f.Sites) {
		fmt.Fprintf(&b, "iccount %d\n", f.ICCount)
	}

	return b.String()
}

func capturedList(c []bool) string {
	var parts []string

	for i, x := range c {
		if x {
			parts = append(parts, strconv.Itoa(i))
		}
	}

	return strings.Join(parts, " ")
}

func formatBlock(b *strings.Builder, f *Func, blk *Block) {
	fmt.Fprintf(b, "%v:", blk)

	if len(blk.Preds) > 0 {
		b.WriteString(" <-")

		for _, p := range blk.Preds {
			fmt.Fprintf(b, " %v", p)
		}
	}

	if blk.PC >= 0 {
		fmt.Fprintf(b, " pc=%d", blk.PC)
	}

	b.WriteString("\n")

	for _, v := range blk.Phis {
		b.WriteString("  " + FormatValue(f, v) + "\n")
	}

	for _, v := range blk.Insts {
		b.WriteString("  " + FormatValue(f, v) + "\n")
	}

	b.WriteString("  " + formatTerm(f, blk) + "\n")
}

// FormatValue formats one value: "vN = op[aux] args [site] [@pc] [sK] : type rep".
func FormatValue(f *Func, v *Value) string {
	var b strings.Builder

	if v.Rep != RepNone || v.Info().Result != RepNone {
		fmt.Fprintf(&b, "%v = ", v)
	}

	b.WriteString(v.Op.String())

	if aux := formatAux(f, v.Info().Aux, v.Aux); aux != "" {
		b.WriteString("[" + aux + "]")
	}

	for _, a := range v.Args {
		fmt.Fprintf(&b, " %v", a)
	}

	if v.Site >= 0 {
		fmt.Fprintf(&b, " ic%d", v.Site)
	}

	if v.PC >= 0 {
		fmt.Fprintf(&b, " @%d", v.PC)
	}

	if v.State != nil {
		fmt.Fprintf(&b, " s%d", v.State.ID)
	}

	if v.Rep != RepNone {
		fmt.Fprintf(&b, " : %v %v", v.Type, v.Rep)
	}

	return b.String()
}

func formatAux(f *Func, k AuxKind, aux int64) string {
	switch k {
	case AuxNone:
		return ""
	case AuxBool:
		return strconv.FormatBool(aux != 0)
	case AuxFloat:
		return strconv.FormatFloat(math.Float64frombits(uint64(aux)), 'g', -1, 64)
	case AuxAtom:
		return atomName(f, uint32(aux))
	case AuxAtomFlags:
		return fmt.Sprintf("%s,%d", atomName(f, uint32(aux)), aux>>32)
	case AuxCPool:
		return "cpool" + strconv.FormatInt(aux, 10)
	case AuxSlot:
		return slotName(f, aux)
	case AuxClosure:
		return "closure" + strconv.FormatInt(aux, 10)
	case AuxVarCheck:
		if aux>>32 != 0 {
			return "closure" + strconv.FormatInt(aux&0xffffffff, 10)
		}

		return slotName(f, aux)
	case AuxBinary:
		return enumName(binaryNames[:], aux)
	case AuxCompare:
		return enumName(compareNames[:], aux)
	case AuxUnary:
		return enumName(unaryNames[:], aux)
	case AuxTest:
		return enumName(testNames[:], aux)
	case AuxTypes:
		return TypeSet(aux).String()
	case AuxEpochGuard:
		if f != nil && aux >= 0 && aux < int64(len(f.EpochGuards)) {
			g := f.EpochGuards[aux]

			return fmt.Sprintf("cell=%#x holder=%#x off=%d pc=%d", g.Cell, g.Holder, g.SlotOff, g.PC)
		}

		return "guard" + strconv.FormatInt(aux, 10)
	default:
		return strconv.FormatInt(aux, 10)
	}
}

func enumName(names []string, aux int64) string {
	if aux >= 0 && aux < int64(len(names)) {
		return names[aux]
	}

	return "?" + strconv.FormatInt(aux, 10)
}

func atomName(f *Func, a uint32) string {
	if f != nil && f.AtomName != nil {
		return strconv.Quote(f.AtomName(a))
	}

	return "atom" + strconv.FormatUint(uint64(a), 10)
}

func slotName(f *Func, slot int64) string {
	if f != nil && slot >= int64(f.Frame.NumArgs) {
		return "var" + strconv.FormatInt(slot-int64(f.Frame.NumArgs), 10)
	}

	return "arg" + strconv.FormatInt(slot, 10)
}

func formatTerm(f *Func, blk *Block) string {
	t := &blk.Term

	var b strings.Builder

	b.WriteString(t.Kind.String())

	switch t.Kind {
	case TermThrow:
		if len(t.Args) == 0 {
			fmt.Fprintf(&b, "[error %d %s]", t.Aux>>32, atomName(f, uint32(t.Aux)))
		}
	case TermTailCall:
		if t.Aux>>32 != 0 {
			b.WriteString("[method]")
		}
	default:
	}

	for _, a := range t.Args {
		fmt.Fprintf(&b, " %v", a)
	}

	if t.Site >= 0 && t.Kind == TermTailCall {
		fmt.Fprintf(&b, " ic%d", t.Site)
	}

	if len(blk.Succs) > 0 {
		b.WriteString(" ->")

		for _, s := range blk.Succs {
			fmt.Fprintf(&b, " %v", s)
		}
	}

	if t.PC >= 0 && t.Kind != TermJump {
		fmt.Fprintf(&b, " @%d", t.PC)
	}

	if t.State != nil {
		fmt.Fprintf(&b, " s%d", t.State.ID)
	}

	return b.String()
}

func formatState(b *strings.Builder, s *FrameState) {
	fmt.Fprintf(b, "s%d pc=%d %v", s.ID, s.PC, s.Mode)

	if s.CopyID != 0 {
		fmt.Fprintf(b, " copy=%d", s.CopyID)
	}

	if s.Entry {
		b.WriteString(" entry")
	}

	fmt.Fprintf(b, " args=[%s] vars=[%s] stack=[%s] this=%s nt=%s",
		formatSlots(s.Args), formatSlots(s.Vars), formatSlots(s.Stack), formatSlot(s.This), formatSlot(s.NewTarget))

	if s.Outer != nil {
		fmt.Fprintf(b, " outer=s%d", s.Outer.ID)
	}

	for _, o := range s.Objects {
		fmt.Fprintf(b, " obj%d=L%d{%s: %s}", o.ID, o.Layout, formatSlot(o.Proto), formatSlots(o.Fields))
	}

	b.WriteString("\n")
}

func formatSlots(slots []Slot) string {
	parts := make([]string, len(slots))
	for i, sl := range slots {
		parts[i] = formatSlot(sl)
	}

	return strings.Join(parts, " ")
}

func formatSlot(sl Slot) string {
	switch sl.Kind {
	case SlotValue:
		return sl.V.String()
	case SlotConst:
		return "=" + sl.V.String()
	case SlotCatchOffset:
		return "catch:" + strconv.FormatInt(sl.Aux, 10)
	case SlotRetPC:
		return "ret:" + strconv.FormatInt(sl.Aux, 10)
	case SlotVirtual:
		return "obj" + strconv.FormatInt(sl.Aux, 10)
	default:
		return sl.Kind.String()
	}
}
