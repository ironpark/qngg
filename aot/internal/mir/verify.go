package mir

import (
	"fmt"
	"slices"
	"strings"
)

// maxVerifyErrors bounds the errors one Verify reports.
const maxVerifyErrors = 16

// Verify checks that f is well-formed MIR (plan §4.4):
//
//   - structure: dense block IDs in reverse postorder from the entry, which
//     has no predecessors; successors as the terminator needs; Preds exactly
//     the incoming edges;
//   - values: dense unique IDs, op signatures (operand count and
//     representations, result representation and type, Aux and IC site),
//     phis with one operand per predecessor, parameters in the entry block;
//   - SSA: every operand, terminator operand and frame-state value dominates
//     its use (a frame state's values dominate the op that carries it);
//   - use lists are exact;
//   - frame states: slot counts match the frame, ResumeAt stack depth is
//     the static depth at the pc, slot kinds are legal (captured slots in
//     var_refs, markers only on the stack); an op has a state iff it may
//     throw or deopt;
//   - exceptions (TermTry): see verifyExceptions;
//   - the checkpoint invariant: see verifyCheckpoints.
//
// It returns nil or an error listing up to 16 problems.
func Verify(f *Func) error {
	vf := &verifier{f: f}
	vf.run()

	if len(vf.errs) == 0 {
		return nil
	}

	return fmt.Errorf("mir: verify %s: %s", f.Name, strings.Join(vf.errs, "; "))
}

type verifier struct {
	f    *Func
	errs []string
	dom  *DomTree
	pos  map[*Value]int // index in Block.Insts, -1 for phis
	// stateUsers lists the values and terminator blocks carrying each state.
	stateUsers map[*FrameState][]*Block
	stopped    bool
}

func (vf *verifier) errorf(format string, args ...any) {
	if len(vf.errs) >= maxVerifyErrors {
		vf.stopped = true

		return
	}

	vf.errs = append(vf.errs, fmt.Sprintf(format, args...))
}

func (vf *verifier) run() {
	if !vf.verifyBlocks() {
		return
	}

	vf.dom = ComputeDominators(vf.f)

	vf.verifyValues()
	vf.verifyTerms()
	vf.verifyStates()

	if len(vf.errs) > 0 {
		return // the rest assumes well-formed values and states
	}

	vf.verifyDominance()
	vf.verifyUses()
	vf.verifyExceptions()
	vf.verifyCheckpoints()
}

// verifyBlocks checks the block list and the edges. It returns false when
// the rest cannot run.
func (vf *verifier) verifyBlocks() bool {
	f := vf.f
	if len(f.Blocks) == 0 {
		vf.errorf("no blocks")

		return false
	}

	seen := make(map[*Block]bool, len(f.Blocks))

	for i, b := range f.Blocks {
		if b == nil {
			vf.errorf("Blocks[%d] is nil", i)

			return false
		}

		if seen[b] {
			vf.errorf("%v listed twice", b)

			return false
		}

		seen[b] = true

		if b.ID != i {
			vf.errorf("Blocks[%d] has ID %d", i, b.ID)
		}

		if b.f != f {
			vf.errorf("%v belongs to another function", b)
		}
	}

	if len(vf.errs) > 0 {
		return false
	}

	if len(f.Blocks[0].Preds) > 0 {
		vf.errorf("entry block has predecessors")
	}

	for _, b := range f.Blocks {
		vf.checkBlockEdges(b, seen)
	}

	if len(vf.errs) > 0 {
		return false
	}

	return vf.verifyEdges()
}

// verifyEdges checks that Preds are exactly the incoming edges and that the
// blocks are in canonical reverse postorder.
func (vf *verifier) verifyEdges() bool {
	f := vf.f

	// Preds must be exactly the incoming edges (as multisets).
	type edge struct{ from, to *Block }

	count := map[edge]int{}

	for _, b := range f.Blocks {
		for _, s := range b.Succs {
			count[edge{b, s}]++
		}

		for _, p := range b.Preds {
			count[edge{p, b}]--
		}
	}

	for e, n := range count {
		if n != 0 {
			vf.errorf("edge %v->%v: successor and predecessor lists disagree", e.from, e.to)
		}
	}

	post := newGraph(f).postorder()
	if len(post) != len(f.Blocks) {
		vf.errorf("%d blocks unreachable from the entry", len(f.Blocks)-len(post))

		return false
	}

	for i := range post {
		if b := post[len(post)-1-i]; b != i {
			vf.errorf("blocks are not in canonical reverse postorder (position %d should hold b%d)", i, b)

			return false
		}
	}

	return len(vf.errs) == 0
}

func (vf *verifier) checkBlockEdges(b *Block, seen map[*Block]bool) {
	lo, hi := succCount(b.Term.Kind)
	if lo < 0 || len(b.Succs) < lo || len(b.Succs) > hi {
		vf.errorf("%v: %v with %d successors", b, b.Term.Kind, len(b.Succs))
	}

	for _, s := range b.Succs {
		if !seen[s] {
			vf.errorf("%v: successor outside the function", b)
		}
	}

	if (b.Term.Kind == TermBranch || b.Term.Kind == TermTry) && len(b.Succs) == 2 && b.Succs[0] == b.Succs[1] {
		vf.errorf("%v: %v to the same block twice", b, b.Term.Kind)
	}

	for _, p := range b.Preds {
		if !seen[p] {
			vf.errorf("%v: predecessor outside the function", b)
		}
	}
}

func (vf *verifier) verifyValues() {
	f := vf.f
	vf.pos = make(map[*Value]int, f.NumValues)
	ids := make(map[int]*Value, f.NumValues)

	for _, b := range f.Blocks {
		for _, v := range b.Phis {
			vf.pos[v] = -1
			vf.checkValueHeader(b, v, ids)

			if v != nil && v.Op != OpPhi {
				vf.errorf("%v in %v phis is %v", v, b, v.Op)
			}
		}

		for i, v := range b.Insts {
			vf.pos[v] = i
			vf.checkValueHeader(b, v, ids)

			if v != nil && v.Op == OpPhi {
				vf.errorf("%v: phi among the instructions of %v", v, b)
			}
		}
	}

	for _, b := range f.Blocks {
		for _, v := range slices.Concat(b.Phis, b.Insts) {
			if v != nil {
				vf.checkValue(b, v)
			}
		}
	}

	vf.checkParams()
}

func (vf *verifier) checkValueHeader(b *Block, v *Value, ids map[int]*Value) {
	if v == nil {
		vf.errorf("%v: nil value", b)

		return
	}

	if v.Block != b {
		vf.errorf("%v: Block is %v, listed in %v", v, v.Block, b)
	}

	if v.ID < 0 || v.ID >= vf.f.NumValues {
		vf.errorf("%v: ID out of range [0,%d)", v, vf.f.NumValues)
	}

	if w, dup := ids[v.ID]; dup && w != v {
		vf.errorf("two values with ID %d", v.ID)
	}

	ids[v.ID] = v
}

func (vf *verifier) checkValue(b *Block, v *Value) {
	if v.Op == OpInvalid || v.Op >= NumOps {
		vf.errorf("%v: invalid op %d", v, v.Op)

		return
	}

	in := v.Info()

	switch {
	case v.Op == OpPhi:
		if len(v.Args) != len(b.Preds) {
			vf.errorf("%v: phi with %d operands in %v with %d predecessors", v, len(v.Args), b, len(b.Preds))
		}
	case in.Args == Variadic:
		if len(v.Args) < in.MinArgs {
			vf.errorf("%v: %v needs at least %d operands, has %d", v, v.Op, in.MinArgs, len(v.Args))
		}
	case len(v.Args) != in.Args:
		vf.errorf("%v: %v needs %d operands, has %d", v, v.Op, in.Args, len(v.Args))
	}

	for i, a := range v.Args {
		vf.checkOperand(v, i, a)
	}

	vf.checkResult(v, in)
	vf.checkAux(v, in)

	switch {
	case in.Site == SiteNone && v.Site != -1:
		vf.errorf("%v: %v carries IC site %d", v, v.Op, v.Site)
	case in.Site == SiteRequired && v.Site < 0:
		vf.errorf("%v: %v without an IC site", v, v.Op)
	case v.Site >= 0 && int(v.Site) >= vf.f.ICCount:
		vf.errorf("%v: IC site %d out of range [0,%d)", v, v.Site, vf.f.ICCount)
	}

	needState := in.Flags&(FMayThrow|FMayDeopt) != 0
	if needState && v.State == nil {
		vf.errorf("%v: %v may throw or deopt but has no frame state", v, v.Op)
	}

	if !needState && v.State != nil {
		vf.errorf("%v: %v has a frame state but can neither throw nor deopt", v, v.Op)
	}

	if isParam(v.Op) && b != vf.f.Blocks[0] {
		vf.errorf("%v: %v outside the entry block", v, v.Op)
	}
}

func (vf *verifier) checkOperand(v *Value, i int, a *Value) {
	if a == nil {
		vf.errorf("%v: operand %d is nil", v, i)

		return
	}

	if a.Block == nil || a.Block.f != vf.f {
		vf.errorf("%v: operand %d (%v) is not in the function", v, i, a)

		return
	}

	if _, ok := vf.pos[a]; !ok {
		vf.errorf("%v: operand %d (%v) is not in its block", v, i, a)

		return
	}

	if a.Rep == RepNone {
		vf.errorf("%v: operand %d (%v) has no result", v, i, a)

		return
	}

	in := v.Info()

	switch {
	case v.Op == OpPhi:
		if a.Rep != v.Rep {
			vf.errorf("%v: phi operand %d (%v) is %v, phi is %v", v, i, a, a.Rep, v.Rep)
		}
	case v.Op == OpBox:
		if a.Rep != RepInt32 && a.Rep != RepFloat64 && a.Rep != RepBool {
			vf.errorf("%v: box of a %v value", v, a.Rep)
		}
	case v.Op == OpProj:
		if a.Info().Results() < 2 {
			vf.errorf("%v: projection of single-result %v", v, a.Op)
		}
	case in.ArgRep != RepNone && a.Rep != in.ArgRep:
		vf.errorf("%v: operand %d (%v) of %v is %v, want %v", v, i, a, v.Op, a.Rep, in.ArgRep)
	}
}

func (vf *verifier) checkResult(v *Value, in *OpInfo) {
	switch {
	case v.Op == OpPhi:
		if v.Rep == RepNone || v.Rep >= numReps {
			vf.errorf("%v: phi with representation %v", v, v.Rep)
		}
	case v.Rep != in.Result:
		vf.errorf("%v: %v result is %v, want %v", v, v.Op, v.Rep, in.Result)
	}

	if !v.Rep.Admits(v.Type) {
		vf.errorf("%v: type %v does not fit representation %v", v, v.Type, v.Rep)
	}

	if v.Op != OpPhi && v.Op != OpProj && v.Type&^in.Type != 0 {
		vf.errorf("%v: type %v exceeds %v's %v", v, v.Type, v.Op, in.Type)
	}

	if v.Op == OpProj && len(v.Args) == 1 && v.Args[0] != nil {
		pin := v.Args[0].Info()
		if k := int(v.Aux); k >= 1 && k <= len(pin.Extra) && v.Type&^pin.Extra[k-1] != 0 {
			vf.errorf("%v: type %v exceeds result %d of %v (%v)", v, v.Type, k, v.Args[0].Op, pin.Extra[k-1])
		}
	}
}

func (vf *verifier) checkAux(v *Value, in *OpInfo) {
	f := vf.f
	nslots := int64(f.Frame.NumArgs + f.Frame.NumVars)

	if lim, ok := auxLimit[in.Aux]; ok && (v.Aux < 0 || v.Aux >= lim) {
		vf.errorf("%v: %v aux %d out of range [0,%d)", v, v.Op, v.Aux, lim)
	}

	switch in.Aux {
	case AuxSlot:
		if v.Aux < 0 || v.Aux >= nslots {
			vf.errorf("%v: frame slot %d out of range [0,%d)", v, v.Aux, nslots)
		} else if !vf.captured(int(v.Aux)) {
			vf.errorf("%v: %v of uncaptured slot %d", v, v.Op, v.Aux)
		}
	case AuxVarCheck:
		if v.Aux>>32 == 0 && (v.Aux < 0 || v.Aux >= nslots) {
			vf.errorf("%v: frame slot %d out of range [0,%d)", v, v.Aux, nslots)
		}
	case AuxEpochGuard:
		if v.Aux < 0 || v.Aux >= int64(len(f.EpochGuards)) {
			vf.errorf("%v: epoch guard %d out of range [0,%d)", v, v.Aux, len(f.EpochGuards))
		}
	case AuxCPool, AuxClosure:
		if v.Aux < 0 {
			vf.errorf("%v: negative index %d", v, v.Aux)
		}
	case AuxProj:
		if len(v.Args) == 1 && v.Args[0] != nil {
			if n := int64(v.Args[0].Info().Results()); v.Aux < 1 || v.Aux >= n {
				vf.errorf("%v: projection %d of %v with %d results", v, v.Aux, v.Args[0].Op, n)
			}
		}
	default:
	}
}

func (vf *verifier) captured(slot int) bool {
	c := vf.f.Frame.Captured

	return slot >= 0 && slot < len(c) && c[slot]
}

func (vf *verifier) checkParams() {
	f := vf.f
	if len(f.Params) < ParamArg0 {
		vf.errorf("%d parameters, want at least %d", len(f.Params), ParamArg0)

		return
	}

	want := []Op{OpThis, OpNewTarget, OpFuncObj, OpArgCount}

	for i, p := range f.Params {
		op := OpParam
		if i < ParamArg0 {
			op = want[i]
		}

		if p == nil || p.Op != op || p.Block != f.Blocks[0] {
			vf.errorf("Params[%d] is not a %v of the entry block", i, op)

			continue
		}

		if op == OpParam && p.Aux != int64(i-ParamArg0) {
			vf.errorf("Params[%d] is param %d", i, p.Aux)
		}
	}

	if n := len(f.Params) - ParamArg0; n != f.Frame.NumArgs {
		vf.errorf("%d argument parameters for %d arguments", n, f.Frame.NumArgs)
	}
}

func (vf *verifier) verifyTerms() {
	for _, b := range vf.f.Blocks {
		t := &b.Term
		nargs, needState := -1, false

		switch t.Kind {
		case TermJump, TermTry:
			nargs = 0
		case TermBranch:
			nargs = 1
		case TermReturn:
			nargs = 1
		case TermThrow:
			// A landing pad's rethrow continues the exception its trying
			// op raised, under that op's state.
			rethrow := len(b.Insts) > 0 && b.Insts[0].Op == OpCatch
			needState = !rethrow

			if len(t.Args) > 1 || rethrow && (len(t.Args) != 1 || len(b.Succs) != 0) {
				vf.errorf("%v: throw with %d operands and %d successors", b, len(t.Args), len(b.Succs))
			}
		case TermDeopt:
			nargs, needState = 0, true
		case TermTailCall:
			needState = true

			if len(t.Args) < 1+int(t.Aux>>32) {
				vf.errorf("%v: tail call without callee", b)
			}
		default:
			vf.errorf("%v: invalid terminator", b)
		}

		if nargs >= 0 && len(t.Args) != nargs {
			vf.errorf("%v: %v with %d operands", b, t.Kind, len(t.Args))
		}

		if needState != (t.State != nil) {
			vf.errorf("%v: %v state %v", b, t.Kind, t.State != nil)
		}

		if t.Kind != TermTailCall && t.Site != -1 {
			vf.errorf("%v: %v carries IC site %d", b, t.Kind, t.Site)
		}

		for i, a := range t.Args {
			switch {
			case a == nil:
				vf.errorf("%v: terminator operand %d is nil", b, i)
			case a.Block == nil || a.Block.f != vf.f:
				vf.errorf("%v: terminator operand %d (%v) is not in the function", b, i, a)
			case t.Kind == TermBranch && a.Rep != RepBool:
				vf.errorf("%v: branch on a %v value", b, a.Rep)
			case t.Kind != TermBranch && a.Rep != RepTagged:
				vf.errorf("%v: %v operand %d is %v", b, t.Kind, i, a.Rep)
			}
		}
	}
}

func (vf *verifier) verifyStates() {
	f := vf.f
	listed := make(map[*FrameState]bool, len(f.States))

	for i, s := range f.States {
		if s == nil {
			vf.errorf("States[%d] is nil", i)

			continue
		}

		if s.ID != i {
			vf.errorf("States[%d] has ID %d", i, s.ID)
		}

		listed[s] = true
	}

	vf.stateUsers = make(map[*FrameState][]*Block)

	use := func(s *FrameState, b *Block) {
		for ; s != nil; s = s.Outer {
			if !listed[s] {
				vf.errorf("%v uses a frame state not in States", b)

				return
			}

			vf.stateUsers[s] = append(vf.stateUsers[s], b)
		}
	}

	for _, b := range f.Blocks {
		for _, v := range b.Insts {
			if v.State != nil {
				use(v.State, b)
			}
		}

		if b.Term.State != nil {
			use(b.Term.State, b)
		}
	}

	for _, s := range f.States {
		if s != nil {
			vf.checkState(s)
		}
	}
}

func (vf *verifier) checkState(s *FrameState) {
	fr := &vf.f.Frame

	if s.Callee != nil {
		vf.checkInlinedState(s)

		return
	}

	if s.StackOnly {
		if len(s.Args) != 0 || len(s.Vars) != 0 {
			vf.errorf("s%d: stack-only state has frame slots", s.ID)
		}
	} else if len(s.Args) != fr.NumArgs || len(s.Vars) != fr.NumVars {
		vf.errorf("s%d: %d args and %d vars, frame has %d and %d", s.ID, len(s.Args), len(s.Vars), fr.NumArgs, fr.NumVars)

		return
	}

	if fr.StackSize > 0 && len(s.Stack) > fr.StackSize {
		vf.errorf("s%d: stack depth %d exceeds the frame's %d", s.ID, len(s.Stack), fr.StackSize)
	}

	if s.Mode == ResumeAt && s.Outer == nil {
		if d, ok := vf.f.PCDepth[s.PC]; ok && d >= 0 && int(d) != len(s.Stack) {
			vf.errorf("s%d: stack depth %d at pc %d, static depth is %d", s.ID, len(s.Stack), s.PC, d)
		}
	}

	for i := range s.NumSlots() {
		vf.checkSlot(s, i)
	}

	vf.checkObjects(s)
}

// checkObjects checks the virtual objects of s (M4d): unique IDs, known
// layouts, prototypes and fields with values (or nested objects of s).
func (vf *verifier) checkObjects(s *FrameState) {
	ids := map[int]bool{}

	for _, o := range s.Objects {
		if ids[o.ID] {
			vf.errorf("s%d: virtual object %d twice", s.ID, o.ID)
		}

		ids[o.ID] = true
	}

	for _, o := range s.Objects {
		if o.Layout < 0 || o.Layout >= len(vf.f.Layouts) || len(vf.f.Layouts[o.Layout].Atoms) != len(o.Fields) {
			vf.errorf("s%d: virtual object %d: bad layout %d", s.ID, o.ID, o.Layout)
		}

		if k := o.Proto.Kind; k != SlotValue && k != SlotConst || o.Proto.V == nil {
			vf.errorf("s%d: virtual object %d: prototype slot %v", s.ID, o.ID, o.Proto.Kind)
		}

		for k, sl := range o.Fields {
			switch sl.Kind {
			case SlotValue, SlotConst:
				if sl.V == nil {
					vf.errorf("s%d: virtual object %d field %d without a value", s.ID, o.ID, k)
				}
			case SlotVirtual:
				if sl.V != nil || !ids[int(sl.Aux)] {
					vf.errorf("s%d: virtual object %d field %d names object %d, not of the state", s.ID, o.ID, k, sl.Aux)
				}
			default:
				vf.errorf("s%d: virtual object %d field %d: %v slot", s.ID, o.ID, k, sl.Kind)
			}
		}
	}
}

// checkVirtualChain checks that the virtual objects the chain of s names
// are objects of s, the state an op or terminator holds.
func (vf *verifier) checkVirtualChain(s *FrameState, what string) {
	for o := s; o != nil; o = o.Outer {
		if o != s && len(o.Objects) > 0 {
			vf.errorf("%s: s%d, an outer state, has virtual objects", what, o.ID)
		}

		for i := range o.NumSlots() {
			if sl := o.slotAt(i); sl.Kind == SlotVirtual && s.Object(int(sl.Aux)) == nil {
				vf.errorf("%s: s%d slot %d names virtual object %d, not of s%d", what, o.ID, i, sl.Aux, s.ID)
			}
		}
	}
}

func (vf *verifier) checkSlot(s *FrameState, i int) {
	sl := s.slotAt(i)
	nargs, nvars := len(s.Args), len(s.Vars)
	isFrameSlot := i < nargs+nvars
	isStack := !isFrameSlot && i < nargs+nvars+len(s.Stack)

	switch sl.Kind {
	case SlotValue:
		if sl.V == nil {
			vf.errorf("s%d slot %d: value slot without a value", s.ID, i)
		} else if r := sl.V.Rep; r != RepTagged && r != RepInt32 && r != RepFloat64 && r != RepBool {
			vf.errorf("s%d slot %d: %v value %v", s.ID, i, r, sl.V)
		}
	case SlotConst:
		if sl.V == nil || !sl.V.Op.IsConst() {
			vf.errorf("s%d slot %d: constant slot without a constant", s.ID, i)
		}
	case SlotDead:
		if sl.V != nil {
			vf.errorf("s%d slot %d: dead slot with a value", s.ID, i)
		}
	case SlotInVarRef:
		if sl.V != nil || !isFrameSlot {
			vf.errorf("s%d slot %d: var_ref slot outside the args and vars, or with a value", s.ID, i)
		}
	case SlotCatchOffset, SlotRetPC:
		if sl.V != nil || !isStack {
			vf.errorf("s%d slot %d: %v slot off the stack, or with a value", s.ID, i, sl.Kind)
		}
	case SlotVirtual:
		if sl.V != nil {
			vf.errorf("s%d slot %d: virtual slot with a value", s.ID, i)
		}
	default:
		vf.errorf("s%d slot %d: unsupported kind %v", s.ID, i, sl.Kind)
	}

	if isFrameSlot && !s.Entry {
		if vf.captured(i) != (sl.Kind == SlotInVarRef) {
			vf.errorf("s%d slot %d: captured %v but kind %v", s.ID, i, vf.captured(i), sl.Kind)
		}
	}
}

// dominates reports whether def is available at position pos of block b
// (pos == len(b.Insts) is the end of the block).
func (vf *verifier) dominates(def *Value, b *Block, pos int) bool {
	if def.Block == b {
		return vf.pos[def] < pos
	}

	return vf.dom.Dominates(def.Block.ID, b.ID)
}

// stateDominates checks that the values of s dominate position pos of b.
func (vf *verifier) stateDominates(s *FrameState, b *Block, pos int, what string) {
	for ; s != nil; s = s.Outer {
		for i := range s.NumAllSlots() {
			if v := s.slotAt(i).V; v != nil && !vf.dominates(v, b, pos) {
				vf.errorf("%s: s%d slot %d value %v does not dominate it", what, s.ID, i, v)
			}
		}
	}
}

func (vf *verifier) verifyDominance() {
	for _, b := range vf.f.Blocks {
		for _, phi := range b.Phis {
			for k, a := range phi.Args {
				if p := b.Preds[k]; !vf.dominates(a, p, len(p.Insts)) {
					vf.errorf("%v: operand %d (%v) does not dominate the end of %v", phi, k, a, p)
				}
			}
		}

		for i, v := range b.Insts {
			for k, a := range v.Args {
				if !vf.dominates(a, b, i) {
					vf.errorf("%v: operand %d (%v) does not dominate it", v, k, a)
				}
			}

			vf.stateDominates(v.State, b, i, v.String())
			vf.checkVirtualChain(v.State, v.String())
		}

		for k, a := range b.Term.Args {
			if !vf.dominates(a, b, len(b.Insts)) {
				vf.errorf("%v: terminator operand %d (%v) does not dominate it", b, k, a)
			}
		}

		vf.stateDominates(b.Term.State, b, len(b.Insts), b.String()+" terminator")
		vf.checkVirtualChain(b.Term.State, b.String()+" terminator")
	}
}

func (vf *verifier) verifyUses() {
	want := make(map[*Value]map[Use]int, vf.f.NumValues)

	add := func(v *Value, u Use) {
		m := want[v]
		if m == nil {
			m = make(map[Use]int)
			want[v] = m
		}

		m[u]++
	}

	for _, b := range vf.f.Blocks {
		for _, v := range slices.Concat(b.Phis, b.Insts) {
			for i, a := range v.Args {
				add(a, Use{User: v, Index: i})
			}
		}

		for i, a := range b.Term.Args {
			add(a, Use{Block: b, Index: i})
		}
	}

	for _, s := range vf.f.States {
		for i := range s.NumAllSlots() {
			if v := s.slotAt(i).V; v != nil {
				add(v, Use{State: s, Index: i})
			}
		}
	}

	for _, b := range vf.f.Blocks {
		for _, v := range slices.Concat(b.Phis, b.Insts) {
			vf.compareUses(v, want[v])
		}
	}
}

func (vf *verifier) compareUses(v *Value, want map[Use]int) {
	got := make(map[Use]int, len(v.uses))
	for _, u := range v.uses {
		got[u]++
	}

	if len(got) != len(want) {
		vf.errorf("%v: use list has %d entries, want %d", v, len(v.uses), countUses(want))

		return
	}

	for u, n := range want {
		if got[u] != n {
			vf.errorf("%v: use list is not exact", v)

			return
		}
	}
}

func countUses(m map[Use]int) int {
	n := 0
	for _, c := range m {
		n += c
	}

	return n
}

// hasCatchMarker reports whether s's operand stack holds a catch offset
// (a try block's or a for-of iterator's), and the number of iterator
// markers above the innermost try marker (all of them if there is none).
func hasCatchMarker(s *FrameState) (anyMarker, try bool, iters int) {
	for _, sl := range slices.Backward(s.Stack) {
		if sl.Kind != SlotCatchOffset {
			continue
		}

		anyMarker = true

		if sl.Aux != 0 {
			return anyMarker, true, iters
		}

		iters++
	}

	return anyMarker, false, iters
}

// verifyExceptions checks the exception edges (plan D3):
//
//   - a catchable op whose state has a catch offset on its operand stack is
//     the last instruction of a block ending in TermTry, and a TermTry
//     block's last instruction is such an op;
//   - a TermThrow has a landing pad iff its state has a catch offset;
//   - landing pads are the handler successors of TermTry and TermThrow,
//     have only such predecessors, start with Catch, then hold only
//     iterator closes (one per iterator marker above the try marker), Dups
//     and Frees, and end in a Jump (to the handler) or a rethrowing Throw (no try
//     marker); Catch appears nowhere else;
//   - the trying op's result is used only where the normal successor,
//     which has no other predecessor, dominates.
func (vf *verifier) verifyExceptions() {
	f := vf.f
	pads := make(map[*Block][]*Block) // pad -> handler-edge predecessors

	for _, b := range f.Blocks {
		switch b.Term.Kind {
		case TermTry:
			pads[b.Succs[1]] = append(pads[b.Succs[1]], b)
		case TermThrow:
			if len(b.Succs) == 1 {
				pads[b.Succs[0]] = append(pads[b.Succs[0]], b)
			}
		default:
		}
	}

	for _, b := range f.Blocks {
		vf.checkThrowingInsts(b, pads[b] != nil)

		switch b.Term.Kind {
		case TermTry:
			vf.checkTry(b)
		case TermThrow:
			if b.Term.State == nil {
				break // a rethrow, checked by verifyTerms and checkPad
			}

			if anyMarker, _, _ := hasCatchMarker(b.Term.State); anyMarker != (len(b.Succs) == 1) {
				vf.errorf("%v: throw with %d landing pads, catch marker %v", b, len(b.Succs), anyMarker)
			}
		default:
		}
	}

	for pad, preds := range pads {
		vf.checkPad(pad, preds)
	}
}

// checkThrowingInsts checks that Catch starts landing pads only and that
// an op that may throw inside a try region ends its block with a try.
func (vf *verifier) checkThrowingInsts(b *Block, isPad bool) {
	for i, v := range b.Insts {
		in := v.Info()

		if v.Op == OpCatch && (i != 0 || !isPad) {
			vf.errorf("%v: catch outside the start of a landing pad", v)
		}

		if in.Flags&FMayThrow == 0 || in.Flags&FUncatchable != 0 || v.State == nil {
			continue
		}

		anyMarker, _, _ := hasCatchMarker(v.State)
		last := i == len(b.Insts)-1 && b.Term.Kind == TermTry

		if anyMarker && !last {
			vf.errorf("%v: %v may throw inside a try region but does not end its block with try", v, v.Op)
		}
	}
}

func (vf *verifier) checkTry(b *Block) {
	if len(b.Insts) == 0 {
		vf.errorf("%v: try without an instruction", b)

		return
	}

	v := b.Insts[len(b.Insts)-1]
	in := v.Info()

	if in.Flags&FMayThrow == 0 || in.Flags&FUncatchable != 0 {
		vf.errorf("%v: try on %v, which cannot throw a catchable exception", b, v.Op)

		return
	}

	if anyMarker, _, _ := hasCatchMarker(v.State); !anyMarker {
		vf.errorf("%v: try on %v whose state has no catch marker", b, v)
	}

	normal := b.Succs[0]
	if len(normal.Preds) != 1 {
		vf.errorf("%v: try's normal successor %v has %d predecessors", b, normal, len(normal.Preds))

		return
	}

	where := func(u *Block) {
		if !vf.dom.Dominates(normal.ID, u.ID) {
			vf.errorf("%v: result of trying %v used in %v, off the normal path", b, v, u)
		}
	}

	for _, u := range v.uses {
		switch {
		case u.User != nil && u.User.Op == OpPhi:
			where(u.User.Block.Preds[u.Index])
		case u.User != nil:
			where(u.User.Block)
		case u.Block != nil:
			where(u.Block)
		case u.State != nil:
			for _, ub := range vf.stateUsers[u.State] {
				where(ub)
			}
		}
	}
}

func (vf *verifier) checkPad(pad *Block, preds []*Block) {
	if len(pad.Phis) > 0 || len(pad.Insts) == 0 || pad.Insts[0].Op != OpCatch {
		vf.errorf("%v: landing pad does not start with catch", pad)

		return
	}

	for _, p := range pad.Preds {
		if !slices.Contains(preds, p) {
			vf.errorf("%v: landing pad reached from %v by a normal edge", pad, p)
		}
	}

	closes := 0

	for _, v := range pad.Insts[1:] {
		// Dup and Free are the RC pass's (plan D4): it releases there what
		// the frame holds and the handler does not use.
		if v.Op != OpIteratorCloseThrow && v.Op != OpDup && v.Op != OpFree && !v.Op.IsConst() {
			vf.errorf("%v: %v in a landing pad", pad, v)
		}

		if v.Op == OpIteratorCloseThrow {
			closes++
		}
	}

	if len(preds) != 1 {
		return // shared pads: the per-edge counts below need one edge
	}

	p := preds[0]

	s := p.Term.State
	if p.Term.Kind == TermTry && len(p.Insts) > 0 {
		s = p.Insts[len(p.Insts)-1].State
	}

	if s == nil {
		return
	}

	_, try, iters := hasCatchMarker(s)
	if closes != iters {
		vf.errorf("%v: landing pad closes %d iterators, %d are open", pad, closes, iters)
	}

	switch {
	case try && pad.Term.Kind != TermJump:
		vf.errorf("%v: landing pad inside a try block ends in %v", pad, pad.Term.Kind)
	case !try && pad.Term.Kind != TermThrow:
		vf.errorf("%v: landing pad without a try block ends in %v, not a rethrow", pad, pad.Term.Kind)
	}
}

// verifyCheckpoints checks the checkpoint invariant (plan §4.3): between
// the boundary of a ResumeAt state and a guard (an op that may deopt, or a
// deopt terminator) carrying it, no op writes anything a resumed
// interpreter could observe (ObservableWrites), or resuming would execute
// that write again. States of ops that may only throw are not resumed at:
// their exceptions go to landing pads or leave the function.
//
// The boundary of state S is where the run of ops tagged with S's pc that
// leads to the op begins: walking back from the op over ops whose PC is
// S.PC, through the start of a block only into the single predecessor
// that ends in a try on the same instruction.
func (vf *verifier) verifyCheckpoints() {
	for _, b := range vf.f.Blocks {
		for i, v := range b.Insts {
			if v.Info().Flags&FMayDeopt != 0 {
				vf.checkCheckpoint(b, i, v.State, v.String())
			}
		}

		if b.Term.Kind == TermDeopt {
			vf.checkCheckpoint(b, len(b.Insts), b.Term.State, b.String()+" deopt")
		}
	}
}

// checkCheckpoint checks the guard at position i of b with state s.
func (vf *verifier) checkCheckpoint(b *Block, i int, s *FrameState, what string) {
	if s == nil || s.Mode != ResumeAt || s.Outer != nil {
		return
	}

	if s.StackOnly {
		vf.errorf("%s: cannot deopt with stack-only state s%d", what, s.ID)
	}

	if w := vf.writeBefore(b, i, s.PC); w != nil {
		vf.errorf("%v: %v writes %v between the boundary of s%d (pc %d) and %s",
			w, w.Op, w.Info().ObservableWrites(), s.ID, s.PC, what)
	}
}

// writeBefore returns the first op with observable writes found walking
// back from position i of b within the run of ops at pc. The walk
// continues from the start of a block without phis into each
// predecessor that reaches it by a try on the same instruction, a branch
// or a jump (a speculated instruction's guards branch to a shared deopt
// block, O2), but not into the entry block, and stops on each path at the
// first op of another pc.
func (vf *verifier) writeBefore(b *Block, i int, pc int32) *Value {
	seen := map[*Block]bool{}

	var walk func(b *Block, i int) *Value

	walk = func(b *Block, i int) *Value {
		for k := i - 1; k >= 0; k-- {
			u := b.Insts[k]
			// An op with an inlined callee's state belongs to the call,
			// not to the caller's instruction at pc: the callee's pcs
			// number its own bytecode.
			if u.PC != pc || (u.State != nil && u.State.Outer != nil) {
				return nil
			}

			if u.Info().ObservableWrites() != 0 {
				return u
			}
		}

		if len(b.Phis) > 0 || seen[b] {
			return nil
		}

		seen[b] = true

		for _, p := range b.Preds {
			// The entry block's ops (the var_refs it creates) are the
			// prologue, not part of the first instruction.
			if p == vf.f.Blocks[0] {
				continue
			}

			switch p.Term.Kind {
			case TermTry:
				if p.Succs[0] != b || len(p.Insts) == 0 || p.Insts[len(p.Insts)-1].PC != pc {
					continue
				}
			case TermBranch, TermJump:
			default:
				continue
			}

			if w := walk(p, len(p.Insts)); w != nil {
				return w
			}
		}

		return nil
	}

	return walk(b, i)
}

// checkInlinedState checks the state of an inlined callee's frame (M4b):
// its caller's state is at the call (ResumeAfter), and its slots are
// values, constants or dead (an inlined callee has no captured variables
// and no try).
func (vf *verifier) checkInlinedState(s *FrameState) {
	if s.Outer == nil || s.Outer.Mode != ResumeAfter {
		vf.errorf("s%d: inlined frame without its caller's state at the call", s.ID)
	}

	for i := range s.NumSlots() {
		switch sl := s.slotAt(i); sl.Kind {
		case SlotValue, SlotConst:
			if sl.V == nil {
				vf.errorf("s%d slot %d: %v slot without a value", s.ID, i, sl.Kind)
			}
		case SlotDead, SlotVirtual:
		default:
			vf.errorf("s%d slot %d: %v slot in an inlined frame", s.ID, i, sl.Kind)
		}
	}

	vf.checkObjects(s)
}
