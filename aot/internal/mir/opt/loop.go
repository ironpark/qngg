package opt

import (
	"fmt"
	"slices"

	"github.com/ironpark/qngg/aot/internal/mir"
)

// LoopVerdict is the feedback on one loop: whether its entry guards held
// when it last ran.
type LoopVerdict uint8

// Loop verdicts.
const (
	// LoopUnknown: no feedback; the loop is versioned if it qualifies.
	LoopUnknown LoopVerdict = iota
	// LoopSupported: the entry guards held on most entries.
	LoopSupported
	// LoopRefuted: they failed on most entries; the loop is not versioned.
	LoopRefuted
)

// LoopOptions configures Loops.
type LoopOptions struct {
	// RestartOnMiss versions only restartable loops in a generic O0 graph.
	// A failed in-loop check transfers to the generic copy, without deopt.
	RestartOnMiss bool
	// SlowPCs are the bytecode offsets of instructions that deopted: an
	// arithmetic op or element load there is not speculated to be an
	// int32 (a load keeps its in-loop bounds check, unless the entry
	// proves the range; a loop with a store there is not versioned).
	// AgainPCs are those that deopted again after that: a loop with an
	// element access there is not versioned.
	SlowPCs, AgainPCs map[int32]bool
	// Feedback, if set, gives the verdict on the loop whose header starts
	// at a bytecode offset.
	Feedback func(pc int32) LoopVerdict
	// MaxInsts bounds the size of a versioned loop (0: 300, baseline's).
	MaxInsts int
	// DeoptLimit and Rearm configure the counting of in-loop deopts, as
	// SpecOptions'.
	DeoptLimit, Rearm uint32
	// Stats, if set, receives what Loops did.
	Stats *LoopStats

	// Mutations for tests, each unsound: HoistClobbered hoists a guard
	// out of a loop that writes what the guard reads; NoOverflowCheck
	// drops the overflow checks of int32 arithmetic; StepsUnranged drops
	// the step overflow checks of every induction variable, ranged or
	// not; NoZeroCheck drops the -0 checks of exact int32 products.
	HoistClobbered, NoOverflowCheck, StepsUnranged, NoZeroCheck bool
}

// LoopStats counts what Loops did.
type LoopStats struct {
	// Loops counts the innermost loops seen, Versioned those versioned;
	// Rejects the others by reason.
	Loops, Versioned int
	Rejects          map[string]int
	// Int32 counts the values given an int32 representation; Guards the
	// in-loop guards left (deopting); Hoisted the guards moved to a
	// loop's entry; Elems the element accesses compiled inline; Ranges
	// the entry range checks that removed in-loop bounds checks;
	// PreExtends the countdown fills pre-extended.
	Int32, Guards, Hoisted, Elems, Ranges, PreExtends int
}

// Add adds o to s.
func (s *LoopStats) Add(o LoopStats) {
	s.Loops += o.Loops
	s.Versioned += o.Versioned
	s.Int32 += o.Int32
	s.Guards += o.Guards
	s.Hoisted += o.Hoisted
	s.Elems += o.Elems
	s.Ranges += o.Ranges
	s.PreExtends += o.PreExtends

	for k, n := range o.Rejects {
		if s.Rejects == nil {
			s.Rejects = map[string]int{}
		}

		s.Rejects[k] += n
	}
}

func (s *LoopStats) reject(why string) {
	if s.Rejects == nil {
		s.Rejects = map[string]int{}
	}

	s.Rejects[why]++
}

const defaultMaxLoopInsts = 300

// Loops versions the innermost loops of a Finalize'd f (plan M4c; see the
// package documentation, "Loops"): each loop that qualifies gets a
// preheader that checks, once per entry, what the loop's fast version
// assumes of the values entering it (int32 tags, fast arrays, element
// ranges, hoisted shape guards) and runs either the fast version, with
// int32 arithmetic, inline element accesses and the guards that cannot
// be hoisted, or a copy of the loop as it was (the generic version).
// Failed checks inside the loop deopt in O2 and restart the iteration
// in the generic version under RestartOnMiss. Then f is Finalized.
func Loops(f *mir.Func, o LoopOptions) error {
	if o.Stats == nil {
		o.Stats = &LoopStats{}
	}

	if o.MaxInsts == 0 {
		o.MaxInsts = defaultMaxLoopInsts
	}

	dropInitChecks(f)

	forest, err := mir.FindLoops(f, nil)
	if err != nil {
		return nil //nolint:nilerr // an irreducible function keeps its loops
	}

	var headers []*mir.Block

	for _, l := range forest.Loops {
		if !innermost(forest, l) {
			continue
		}

		o.Stats.Loops++

		headers = append(headers, f.Blocks[l.Header])
	}

	for _, h := range headers {
		if err := versionLoop(f, h, &o); err != nil {
			return err
		}
	}

	if err := mir.Finalize(f); err != nil {
		return fmt.Errorf("loops: %w", err)
	}

	removeTrivialPhis(f)

	return DCE(f)
}

// dropInitChecks removes the TDZ checks of values that cannot be
// uninitialized (a const read in a loop checks a value loaded before it).
func dropInitChecks(f *mir.Func) {
	for _, b := range f.Blocks {
		for _, v := range slices.Clone(b.Insts) {
			if v.Op == mir.OpCheckInit && v.Args[0].Type&mir.TUninit == 0 {
				try := isTryOp(v)
				v.ReplaceAllUsesWith(v.Args[0])
				_ = f.RemoveValue(v)

				if try {
					endTry(b)
				}
			}
		}
	}
}

// innermost reports whether no other loop is nested in l.
func innermost(forest *mir.LoopForest, l *mir.Loop) bool {
	for _, m := range forest.Loops {
		if m.Parent == l {
			return false
		}
	}

	return true
}

// versionLoop versions the loop with header h, if it qualifies.
func versionLoop(f *mir.Func, h *mir.Block, o *LoopOptions) error {
	if err := mir.Finalize(f); err != nil {
		return fmt.Errorf("loops: %w", err)
	}

	forest, err := mir.FindLoops(f, nil)
	if err != nil {
		return nil //nolint:nilerr // see Loops
	}

	var l *mir.Loop

	for _, m := range forest.Loops {
		if f.Blocks[m.Header] == h {
			l = m
		}
	}

	if l == nil {
		return nil
	}

	if o.Feedback != nil && o.Feedback(h.PC) == LoopRefuted {
		o.Stats.reject("refuted")

		return nil
	}

	lp := newLoopPlan(f, l, o)
	if why := lp.analyze(); why != "" {
		o.Stats.reject(why)

		return nil
	}

	lp.version()

	o.Stats.Versioned++

	return nil
}

// loopPlan is one loop being versioned.
type loopPlan struct {
	f *mir.Func
	o *LoopOptions
	h *mir.Block
	// blocks is the loop (inL); region adds the deopt blocks only it
	// reaches (inR), which are copied with it.
	blocks, region []*mir.Block
	inL, inR       map[*mir.Block]bool

	// i32 holds the values of the loop that get an int32 version.
	i32 map[*mir.Value]bool
	// intUse holds the values integer code uses, intOK the values
	// entering the loop it uses (intUses).
	intUse, intOK map[*mir.Value]bool
	// slowArr holds the arrays an element load deopted on (slowArrays).
	slowArr map[*mir.Value]bool
	// num holds the values of the loop that are numbers in the fast
	// version but not int32s; numUse those arithmetic uses (numUses).
	num, numUse map[*mir.Value]bool
	// numLoads is set when an element load is typed as a number: every
	// value the loop stores is then checked to be one (at the entry, for
	// one entering the loop).
	numLoads bool
	// arrays are the loop-invariant receivers of element accesses.
	arrays []*mir.Value
	// distinct guards the pairs of receivers whose stores and loads
	// change order in an O0 latch (restartable).
	distinct [][2]*mir.Value

	// proven holds the fast version's blocks whose guard moved to the
	// entry (loop_licm.go): the loads it protected may move too.
	proven map[*mir.Block]bool
	// readsLength records even length reads that LICM later hoists.
	readsLength bool
	// fillState is the state of a countdown fill's pre-extension.
	fillState *mir.FrameState

	// Set by version.
	pre   *mir.Block // the preheader
	entry *entryChain
	cp    *loopCopy
	rw    *rewriter
}

func newLoopPlan(f *mir.Func, l *mir.Loop, o *LoopOptions) *loopPlan {
	lp := &loopPlan{f: f, o: o, h: f.Blocks[l.Header], inL: map[*mir.Block]bool{}, inR: map[*mir.Block]bool{},
		i32: map[*mir.Value]bool{}, num: map[*mir.Value]bool{}, proven: map[*mir.Block]bool{}}

	for _, i := range l.Blocks {
		b := f.Blocks[i]
		lp.blocks = append(lp.blocks, b)
		lp.inL[b] = true
		lp.inR[b] = true
	}

	lp.region = slices.Clone(lp.blocks)

	// Private exits: deopt blocks all of whose predecessors are in the
	// region.
	for changed := true; changed; {
		changed = false

		for _, b := range f.Blocks {
			if lp.inR[b] || b.Term.Kind != mir.TermDeopt || len(b.Preds) == 0 || len(b.Phis) > 0 {
				continue
			}

			all := true

			for _, p := range b.Preds {
				all = all && lp.inR[p]
			}

			if all {
				lp.inR[b] = true
				lp.region = append(lp.region, b)
				changed = true
			}
		}
	}

	return lp
}

// invariant reports whether x is defined outside the loop.
func (lp *loopPlan) invariant(x *mir.Value) bool { return !lp.inL[x.Block] }

// slow reports whether the instruction of v deopted before.
func (lp *loopPlan) slow(v *mir.Value) bool { return lp.o.SlowPCs[v.PC] }

// canGuard accepts stack-only states only for guards that transfer to
// the generic loop instead of resuming the interpreter.
func (lp *loopPlan) canGuard(st *mir.FrameState) bool {
	return st != nil && (mir.Guardable(st) || lp.o.RestartOnMiss && st.CanRestart())
}

// guardable also checks for observable effects before the guard.
func (lp *loopPlan) guardable(v *mir.Value) bool {
	st := v.State
	if !lp.canGuard(st) {
		return false
	}

	b := v.Block

	return mir.CheckpointClear(lp.f, b, slices.Index(b.Insts, v), st)
}

// canI32 reports whether operand x can be had as an int32 in the fast
// version: an int32 version of a loop value, a loop value whose type is
// int32, or a value entering the loop that may be one (the entry checks
// it).
func (lp *loopPlan) canI32(x *mir.Value) bool {
	switch {
	case x.Rep == mir.RepInt32:
		return true
	case x.Rep != mir.RepTagged:
		return false
	case lp.hoistClosure(x):
		return lp.intOK[x]
	case lp.invariant(x):
		// One whose type allows more is checked at the entry, if integer
		// code uses it (a check that fails sends every entry to the
		// generic version).
		return x.Type != 0 && x.Type&^mir.TInt32 == 0 || x.Type&mir.TInt32 != 0 && x.Type&^mir.TJS == 0 && lp.intOK[x]
	case lp.i32[x]:
		return true
	default:
		return x.Type != 0 && x.Type&^mir.TInt32 == 0
	}
}

// isNum reports whether operand x is a number in the fast version: an
// int32, a loop value the analysis made a number, a value whose type is a
// number, or a value entering the loop that may be one (the entry checks
// it).
func (lp *loopPlan) isNum(x *mir.Value) bool {
	switch {
	case lp.canI32(x) || lp.num[x]:
		return true
	case x.Rep != mir.RepTagged || x.Type == 0:
		return false
	case lp.hoistClosure(x):
		return true
	case lp.invariant(x):
		return x.Type&mir.TNumber != 0 && x.Type&^mir.TJS == 0
	default:
		return x.Type&^mir.TNumber == 0
	}
}

// arrayRecv reports whether a can be the receiver of inline element
// accesses: a value entering the loop that may be an object.
func (lp *loopPlan) arrayRecv(a *mir.Value) bool {
	return lp.invariant(a) && a.Rep == mir.RepTagged && a.Type&mir.TObject != 0
}

// analyze decides the int32 values and checks that every op of the loop
// has a fast form; it returns why the loop does not qualify, or "".
func (lp *loopPlan) analyze() string {
	n := 0

	for _, b := range lp.blocks {
		n += len(b.Insts)

		if b.Term.Kind == mir.TermTry || len(b.Insts) > 0 && b.Insts[0].Op == mir.OpCatch {
			return "try"
		}
	}

	if n > lp.o.MaxInsts {
		return "size"
	}

	// The generic copy would need copies of the callers' states (Outer)
	// of an inlined body's too.
	if slices.ContainsFunc(lp.region, inlinedStates) {
		return "inlined frame"
	}

	// Optimistic: every value that may be a number is one, until an
	// operand says otherwise; then every number that may be an int32 is
	// one.
	lp.intUse, lp.intOK = lp.intUses()
	lp.numUse = lp.numUses()
	lp.slowArrays()

	optimistic(lp.blocks, lp.num, lp.wantNum)
	optimistic(lp.blocks, lp.i32, lp.wantI32)

	for v := range lp.num {
		if lp.i32[v] {
			delete(lp.num, v)
		}
	}

	if !lp.numStores() {
		return "non-number store"
	}

	phis := 0

	for _, b := range lp.blocks {
		for _, v := range b.Insts {
			if v.Op == mir.OpGetLength || v.Op == mir.OpArrayLength {
				lp.readsLength = true
			}

			if why := lp.fastForm(v); why != "" {
				return why
			}
		}

		for _, v := range b.Phis {
			if lp.i32[v] {
				phis++
			}
		}
	}

	if lp.o.RestartOnMiss && !lp.restartable() {
		return "not restartable"
	}

	if len(lp.arrays) == 0 && phis == 0 {
		return "no gain"
	}

	return ""
}

// numStores reports whether the loop stores only numbers when it needs
// to: element loads typed as numbers trust the array's aot_num_elems bit
// at the entry, so the loop may store nothing else (into any array).
func (lp *loopPlan) numStores() bool {
	for v := range lp.num {
		lp.numLoads = lp.numLoads || v.Op == mir.OpGetElem
	}

	if !lp.numLoads {
		return true
	}

	for _, b := range lp.blocks {
		for _, v := range b.Insts {
			if v.Op == mir.OpPutElem && !lp.isNum(v.Args[2]) {
				return false
			}
		}
	}

	return true
}

// inlinedStates reports whether a state of b's values or terminator is
// an inlined body's (M4b).
func inlinedStates(b *mir.Block) bool {
	for _, v := range b.Insts {
		if st := v.State; st != nil && (st.Outer != nil || st.Callee != nil) {
			return true
		}
	}

	st := b.Term.State

	return st != nil && (st.Outer != nil || st.Callee != nil)
}

// optimistic computes the greatest set of the loop's values for which
// want holds, want reading the set.
func optimistic(blocks []*mir.Block, set map[*mir.Value]bool, want func(*mir.Value) bool) {
	for _, b := range blocks {
		for _, v := range slices.Concat(b.Phis, b.Insts) {
			set[v] = true
		}
	}

	for changed := true; changed; {
		changed = false

		for _, b := range blocks {
			for _, v := range slices.Concat(b.Phis, b.Insts) {
				if set[v] && !want(v) {
					delete(set, v)

					changed = true
				}
			}
		}
	}
}

// wantNum decides whether v is a number in the fast version, given the
// current decisions for its operands (before any for int32s).
func (lp *loopPlan) wantNum(v *mir.Value) bool {
	a := v.Args

	if v.Rep != mir.RepTagged {
		return false
	}

	switch v.Op {
	case mir.OpPhi:
		for _, x := range a {
			if x != v && !lp.isNum(x) {
				return false
			}
		}

		return true
	case mir.OpBinary:
		switch mir.BinaryOp(v.Aux) {
		case mir.BinAdd, mir.BinSub, mir.BinMul, mir.BinDiv, mir.BinAnd, mir.BinOr, mir.BinXor, mir.BinShl, mir.BinSar:
			return lp.isNum(a[0]) && lp.isNum(a[1])
		default:
			return false
		}
	case mir.OpUnary, mir.OpPostIncDec, mir.OpDup:
		return lp.isNum(a[0])
	case mir.OpProj:
		p := a[0]

		return p.Op == mir.OpPostIncDec && lp.isNum(p.Args[0])
	case mir.OpToPropKey2:
		return lp.o.RestartOnMiss && lp.isNum(a[1])
	case mir.OpGetElem:
		// Typed as a number only where arithmetic uses it.
		return (lp.numUse[v] || lp.intUse[v]) && lp.arrayRecv(a[0]) && lp.isNum(a[1]) && lp.guardable(v)
	case mir.OpGetLength:
		return lp.arrayRecv(a[0]) && lp.guardable(v)
	default:
		return false
	}
}

// wantI32 decides whether v gets an int32 version, given the current
// decisions for its operands.
func (lp *loopPlan) wantI32(v *mir.Value) bool {
	a := v.Args

	switch v.Op {
	case mir.OpPhi:
		return v.Rep == mir.RepTagged && v.Type&mir.TInt32 != 0 && lp.phiOf(v, lp.canI32)
	case mir.OpBinary:
		switch op := mir.BinaryOp(v.Aux); op {
		case mir.BinAdd, mir.BinSub, mir.BinMul:
			return lp.canI32(a[0]) && lp.canI32(a[1]) && lp.speculable(v)
		case mir.BinAnd, mir.BinOr, mir.BinXor, mir.BinShl, mir.BinSar:
			// ToInt32 of a number operand (OpNumToInt32).
			return lp.isNum(a[0]) && lp.isNum(a[1])
		default:
			return false
		}
	case mir.OpUnary:
		switch mir.UnaryOp(v.Aux) {
		case mir.UnBitNot:
			return lp.isNum(a[0])
		case mir.UnInc, mir.UnDec, mir.UnNeg:
			return lp.canI32(a[0]) && lp.speculable(v)
		default:
			return lp.canI32(a[0])
		}
	case mir.OpPostIncDec:
		return lp.canI32(a[0]) && lp.speculable(v)
	case mir.OpProj:
		return a[0].Op == mir.OpPostIncDec && lp.i32[a[0]]
	case mir.OpDup:
		return lp.canI32(a[0])
	case mir.OpGetElem:
		// Elements have no type feedback: one is speculated to be an
		// int32 only when integer code uses it. Once an element of the
		// array failed that (elemSlow), one only bitwise ops use is
		// loaded as a number instead (ToInt32 takes any), and others
		// accept a float64 holding an int32 (getElem).
		return lp.intUse[v] && lp.arrayRecv(a[0]) && lp.canI32(a[1]) && lp.guardable(v) &&
			(!lp.elemSlow(v) || !lp.bitsOnly(v))
	case mir.OpToPropKey2:
		return lp.o.RestartOnMiss && lp.arrayRecv(a[0]) && lp.canI32(a[1])
	case mir.OpGetLength:
		return lp.arrayRecv(a[0]) && lp.speculable(v)
	default:
		return false
	}
}

// slowArrays collects the arrays the loop reads an element of at an
// instruction that deopted (slowArr): their elements were not all int32s
// (Crypto's am3 reads this_array[i] twice; Tier 1.5's loop versions
// store integers as float64s).
func (lp *loopPlan) slowArrays() {
	lp.slowArr = map[*mir.Value]bool{}

	for _, b := range lp.blocks {
		for _, v := range b.Insts {
			if v.Op == mir.OpGetElem && lp.slow(v) {
				lp.slowArr[v.Args[0]] = true
			}
		}
	}
}

// elemSlow reports whether element load v reads an array an element
// load of the loop deopted on.
func (lp *loopPlan) elemSlow(v *mir.Value) bool { return lp.slow(v) || lp.slowArr[v.Args[0]] }

// bitsOnly reports whether only bitwise ops use v (frame states aside).
func (lp *loopPlan) bitsOnly(v *mir.Value) bool {
	for _, u := range v.Uses() {
		switch w := u.User; {
		case u.State != nil:
		case w == nil:
			return false
		case w.Op == mir.OpBinary && mir.BinaryOp(w.Aux) >= mir.BinShl:
		case w.Op == mir.OpUnary && mir.UnaryOp(w.Aux) == mir.UnBitNot:
		default:
			return false
		}
	}

	return true
}

// speculable reports whether v may get an in-loop guard: it did not
// deopt, and a deopt can resume at it.
func (lp *loopPlan) speculable(v *mir.Value) bool { return !lp.slow(v) && lp.guardable(v) }

// phiOf reports whether every operand of phi p but p itself satisfies ok.
func (lp *loopPlan) phiOf(p *mir.Value, ok func(*mir.Value) bool) bool {
	for _, x := range p.Args {
		if x != p && !ok(x) {
			return false
		}
	}

	return true
}

// intUses returns the loop's values whose int32 value integer code uses
// (operands of bitwise ops and comparisons, element indices, and the
// operands of the additive and multiplicative ops and phis that compute
// those), and the values entering the loop that such code uses.
func (lp *loopPlan) intUses() (use, ok map[*mir.Value]bool) {
	use, ok = map[*mir.Value]bool{}, map[*mir.Value]bool{}

	var work []*mir.Value

	mark := func(x *mir.Value) {
		switch {
		case !lp.inL[x.Block] || lp.hoistClosure(x):
			ok[x] = true
		case !use[x]:
			use[x] = true
			work = append(work, x)
		}
	}

	for _, b := range lp.blocks {
		for _, v := range b.Insts {
			switch v.Op {
			case mir.OpBinary:
				if mir.BinaryOp(v.Aux) >= mir.BinShl {
					mark(v.Args[0])
					mark(v.Args[1])
				}
			case mir.OpUnary:
				if mir.UnaryOp(v.Aux) == mir.UnBitNot {
					mark(v.Args[0])
				}
			case mir.OpGetElem, mir.OpPutElem:
				mark(v.Args[1])
			case mir.OpCompare, mir.OpStrictEq:
				// In O0 only the trip test suggests an integer comparison.
				// Body comparisons often clamp floating point coordinates.
				if lp.o.RestartOnMiss && b != lp.h {
					continue
				}

				mark(v.Args[0])
				mark(v.Args[1])
			default:
			}
		}
	}

	for len(work) > 0 {
		v := work[len(work)-1]
		work = work[:len(work)-1]

		lp.markIntInputs(v, mark)
	}

	return use, ok
}

// markIntInputs propagates an integer use to the operands that need
// to be int32 for v to have an integer representation.
func (lp *loopPlan) markIntInputs(v *mir.Value, mark func(*mir.Value)) {
	switch v.Op {
	case mir.OpToPropKey2:
		if lp.o.RestartOnMiss {
			mark(v.Args[1])
		}

		return
	case mir.OpUnary, mir.OpPostIncDec, mir.OpProj, mir.OpDup:
	case mir.OpPhi:
		// A bitwise use (e.g. x | 0) accepts any number. Don't
		// speculate on the inputs of an already floating point phi.
		if lp.o.RestartOnMiss && slices.ContainsFunc(v.Args, func(x *mir.Value) bool { return x.Type == mir.TDouble }) {
			return
		}
	case mir.OpBinary:
		if mir.BinaryOp(v.Aux) > mir.BinMul {
			return
		}
	default:
		return
	}

	for _, a := range v.Args {
		mark(a)
	}
}

// numUses returns the loop's values arithmetic uses: operands of
// arithmetic and comparisons, through phis.
func (lp *loopPlan) numUses() map[*mir.Value]bool {
	use := map[*mir.Value]bool{}

	var work []*mir.Value

	mark := func(x *mir.Value) {
		if lp.inL[x.Block] && !use[x] {
			use[x] = true
			work = append(work, x)
		}
	}

	for _, b := range lp.blocks {
		for _, v := range b.Insts {
			switch v.Op {
			case mir.OpBinary, mir.OpUnary, mir.OpPostIncDec, mir.OpCompare:
				for _, a := range v.Args {
					mark(a)
				}
			default:
			}
		}
	}

	for len(work) > 0 {
		v := work[len(work)-1]
		work = work[:len(work)-1]

		if v.Op == mir.OpPhi || v.Op == mir.OpDup {
			for _, a := range v.Args {
				mark(a)
			}
		}
	}

	return use
}

// fastForm checks that v has a form in the fast version that cannot run
// JavaScript, and collects the arrays it accesses; it returns why not,
// or "".
func (lp *loopPlan) fastForm(v *mir.Value) string {
	a := v.Args
	in := v.Info()

	switch v.Op {
	case mir.OpBinary:
		if lp.i32[v] {
			return ""
		}

		switch mir.BinaryOp(v.Aux) {
		case mir.BinAdd, mir.BinSub, mir.BinMul, mir.BinDiv:
			if lp.isNum(a[0]) && lp.isNum(a[1]) {
				return ""
			}
		default:
		}

		return "binary " + binaryNames[v.Aux]
	case mir.OpUnary:
		if lp.i32[v] {
			return ""
		}

		if u := mir.UnaryOp(v.Aux); u != mir.UnBitNot && lp.isNum(a[0]) {
			return ""
		}

		return "unary"
	case mir.OpPostIncDec:
		if lp.i32[v] || lp.isNum(a[0]) {
			return ""
		}

		return "postincdec"
	case mir.OpCompare:
		if mir.CompareOp(v.Aux) <= mir.CmpNeq && lp.isNum(a[0]) && lp.isNum(a[1]) {
			return ""
		}

		return "compare"
	case mir.OpGetElem, mir.OpPutElem:
		return lp.elementForm(v)
	case mir.OpToPropKey2:
		if lp.i32[v] && indexUsesOnly(v) {
			return ""
		}
	case mir.OpGetLength:
		if !lp.arrayRecv(a[0]) || lp.slow(v) || !lp.guardable(v) {
			return "length"
		}

		lp.addArray(a[0])

		return ""
	}

	// The fast version reads each array's count and element pointer once,
	// at the entry: nothing in it may change them.
	if in.Flags&mir.FMayRunJS != 0 || in.Writes&(mir.EElements|mir.EArrayLen) != 0 {
		return "op " + in.Name
	}

	return ""
}

func (lp *loopPlan) elementForm(v *mir.Value) string {
	a := v.Args

	switch {
	case !lp.arrayRecv(a[0]):
		return "element receiver"
	case !lp.canI32(a[1]):
		return "element key"
	case !lp.guardable(v):
		return "element state"
	case lp.o.AgainPCs[v.PC] || v.Op == mir.OpPutElem && lp.slow(v):
		// A store's one in-loop check is its bounds check.
		return "element deopted"
	}

	lp.addArray(a[0])

	return ""
}

var binaryNames = [...]string{"add", "sub", "mul", "div", "mod", "pow", "shl", "sar", "shr", "and", "or", "xor"}

func (lp *loopPlan) addArray(a *mir.Value) {
	if !slices.Contains(lp.arrays, a) {
		lp.arrays = append(lp.arrays, a)
	}
}

// version rewrites the loop: preheader, generic copy, entry checks, fast
// version.
func (lp *loopPlan) version() {
	f := lp.f
	lp.pre = ensurePreheader(f, lp.h, lp.inL)

	// The generic version: a copy of the loop as it is, entered from a
	// block every failing entry check branches to.
	lp.cp = cloneRegion(f, lp.region, lp.inR)
	gin := f.NewBlock()
	gin.PC = lp.h.PC
	gin.SetTerm(mir.Term{Kind: mir.TermJump, PC: -1, Site: -1})
	lp.cp.addEntry(gin, lp.h, lp.pre)
	repairSSA(f, lp.region, lp.cp)

	// The entry checks, between the preheader and the header.
	k := slices.Index(lp.pre.Succs, lp.h)
	lp.entry = &entryChain{f: f, cur: splitEdge(f, lp.pre, k), fail: gin, pc: lp.h.PC}

	var retry *mir.Block
	if lp.o.RestartOnMiss {
		retry = lp.retryEdge()
	}

	lp.rw = newRewriter(lp)
	lp.rw.run()

	if retry != nil {
		lp.rw.floatArithmetic()
	}

	lp.hoist()
	lp.ranges()

	if retry != nil {
		lp.redirectChecks(retry)
	}
}
