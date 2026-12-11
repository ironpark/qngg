package baseline

import (
	"slices"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
)

// Tier 1.5's speculatively unboxed field loads (computeSpecFieldTypes) deopt
// by returning JS_UNINITIALIZED, and the caller then runs the whole call
// again from the start on Tier 1. That is sound only where nothing the call
// did before the guard is observable when it runs a second time: no heap
// write and no JavaScript (a valueOf, toString or Symbol.toPrimitive of an
// operand, a getter, a Proxy trap).
//
// analyzePurePrefix computes pureBefore[i] == true iff on every path from
// the function's entry to instruction i only such restartable instructions
// ran (and i is in no try block). It tracks, for every local, argument and
// stack slot, whether the value may be an object: an arithmetic, relational
// or loose equality operator, an increment or a unary numeric operator runs
// user code only through ToPrimitive of an object operand, so it is
// restartable when its operands are never objects. Property reads are not
// restartable (getters, proxies, ToPropertyKey of the key), except a field
// load that is itself unboxed: its shape and tag guards run before the load,
// so a miss deopts before anything happens, and its value is a number.
//
// The analysis uses valType as a two-point lattice: vtNonRC means "never an
// object" (strings and other primitives included, unlike in typeinfo.go) and
// vtAny "may be an object".
func analyzePurePrefix(cfg *funcCFG, fb *SpecFeedback) []bool {
	pureBefore := make([]bool, len(cfg.insts))
	if len(cfg.blocks) == 0 {
		return pureBefore
	}

	entry := make([]*prefixState, len(cfg.blocks))
	entry[0] = newPrefixEntryState(cfg.fn)

	inQueue := make([]bool, len(cfg.blocks))
	work := []int{0}
	inQueue[0] = true

	merge := func(target int, st *prefixState, depth int) {
		if mergePrefixState(entry, target, st, depth) && !inQueue[target] {
			work = append(work, target)
			inQueue[target] = true
		}
	}

	for len(work) > 0 {
		bIdx := work[0]
		work = work[1:]
		inQueue[bIdx] = false

		b := cfg.blocks[bIdx]
		cur := entry[bIdx].clone()

		for i := b.start; i < b.end; i++ {
			stepPurePrefix(cfg, i, cur, fb)
		}

		depth := b.entryDepth
		if b.end > b.start {
			depth = cfg.insts[b.end-1].afterDepth
		}

		for _, succ := range b.succs {
			merge(succ.id, cur, depth)
		}

		// A handler entered through an exception is not followed: it
		// counts as dirty.
		for _, succ := range b.catchSuccs {
			merge(succ.id, &prefixState{dirty: true}, 0)
		}
	}

	for bIdx, b := range cfg.blocks {
		if entry[bIdx] == nil {
			continue
		}

		cur := entry[bIdx].clone()

		for i := b.start; i < b.end; i++ {
			if !cur.dirty && len(cfg.insts[i].catches) == 0 {
				pureBefore[i] = true
			}

			stepPurePrefix(cfg, i, cur, fb)
		}
	}

	return pureBefore
}

// prefixState is analyzePurePrefix's state before an instruction. Once
// dirty, vars and stack are meaningless.
type prefixState struct {
	dirty bool
	vars  []valType // locals [0, VarCount), then arguments
	stack []valType
}

func newPrefixEntryState(fn *qjsbc.Func) *prefixState {
	vars := make([]valType, fn.VarCount+fn.ArgCount)
	for i := range vars {
		if i < fn.VarCount {
			vars[i] = vtNonRC // undefined (or uninitialized) at entry
		} else {
			vars[i] = vtAny
		}
	}

	return &prefixState{vars: vars}
}

func (s *prefixState) clone() *prefixState {
	if s.dirty {
		return &prefixState{dirty: true}
	}

	return &prefixState{vars: slices.Clone(s.vars), stack: slices.Clone(s.stack)}
}

func mergePrefixState(entry []*prefixState, target int, st *prefixState, depth int) bool {
	cur := entry[target]

	if st.dirty {
		if cur != nil && cur.dirty {
			return false
		}

		entry[target] = &prefixState{dirty: true}

		return true
	}

	if cur != nil && cur.dirty {
		return false
	}

	if len(st.stack) < depth || (cur != nil && len(cur.stack) != depth) {
		entry[target] = &prefixState{dirty: true}

		return true
	}

	if cur == nil {
		entry[target] = &prefixState{vars: slices.Clone(st.vars), stack: slices.Clone(st.stack[:depth])}

		return true
	}

	changed := false

	for i := range cur.vars {
		if j := joinValType(cur.vars[i], st.vars[i]); j != cur.vars[i] {
			cur.vars[i] = j
			changed = true
		}
	}

	for i := range cur.stack {
		if j := joinValType(cur.stack[i], st.stack[i]); j != cur.stack[i] {
			cur.stack[i] = j
			changed = true
		}
	}

	return changed
}

// notObject reports whether a value of type t is known never to be an
// object.
func notObject(t valType) bool { return t != vtAny }

// stepPurePrefix applies instruction i to cur.
func stepPurePrefix(cfg *funcCFG, i int, cur *prefixState, fb *SpecFeedback) {
	if cur.dirty {
		return
	}

	ci := &cfg.insts[i]
	if len(cur.stack) != ci.depth {
		*cur = prefixState{dirty: true}

		return
	}

	for len(cur.stack) < max(ci.afterDepth, ci.depth+3) {
		cur.stack = append(cur.stack, vtBot)
	}

	if !stepPureInst(cfg, i, cur, fb) {
		*cur = prefixState{dirty: true}

		return
	}

	cur.stack = cur.stack[:ci.afterDepth]
}

// stepPureInst applies instruction i to the clean state cur, whose stack
// has room for its pushes, and reports whether it is restartable.
func stepPureInst(cfg *funcCFG, i int, cur *prefixState, fb *SpecFeedback) bool {
	ci := &cfg.insts[i]

	if stepStackPermType(ci, &typeState{stack: cur.stack}) {
		return true
	}

	if handled, ok := stepPureVarInst(cfg.fn, ci, cur); handled {
		return ok
	}

	return stepPureValueInst(cfg, i, cur, fb)
}

// stepPureVarInst applies a local, argument or closure variable access.
// Writes are restartable: a restart runs on a fresh frame, and nothing
// that could see a captured local runs before the guard.
func stepPureVarInst(fn *qjsbc.Func, ci *cfgInst, cur *prefixState) (handled, ok bool) {
	in := ci.inst
	d := ci.depth
	s := cur.stack
	idx := int(in.A)
	isLocal := idx >= 0 && idx < fn.VarCount
	isArg := idx >= 0 && idx < fn.ArgCount
	argVar := fn.VarCount + idx

	switch in.Op {
	case qjsbc.OpGetLoc, qjsbc.OpGetLocCheck:
		if isLocal {
			s[d] = cur.vars[idx]
		}
	case qjsbc.OpPutLoc, qjsbc.OpSetLoc, qjsbc.OpPutLocCheck, qjsbc.OpPutLocCheckInit:
		if isLocal {
			cur.vars[idx] = s[d-1]
		}
	case qjsbc.OpSetLocUninitialized:
		if isLocal {
			cur.vars[idx] = vtNonRC
		}
	case qjsbc.OpGetArg:
		if isArg {
			s[d] = cur.vars[argVar]
		}

		return true, isArg
	case qjsbc.OpPutArg, qjsbc.OpSetArg:
		if isArg {
			cur.vars[argVar] = s[d-1]
		}

		return true, isArg
	case qjsbc.OpGetVarRef, qjsbc.OpGetVarRefCheck:
		s[d] = vtAny

		return true, true
	case qjsbc.OpIncLoc, qjsbc.OpDecLoc:
		// ToNumeric of the old value.
		isLocal = isLocal && notObject(cur.vars[idx])
		if isLocal {
			cur.vars[idx] = vtNonRC
		}
	case qjsbc.OpAddLoc:
		isLocal = isLocal && notObject(cur.vars[idx]) && notObject(s[d-1])
		if isLocal {
			cur.vars[idx] = vtNonRC
		}
	default:
		return false, false
	}

	return true, isLocal
}

// stepPureValueInst applies any other instruction.
func stepPureValueInst(cfg *funcCFG, i int, cur *prefixState, fb *SpecFeedback) bool {
	ci := &cfg.insts[i]
	in := ci.inst
	fn := cfg.fn
	d := ci.depth
	s := cur.stack

	switch in.Op {
	case qjsbc.OpPushI32, qjsbc.OpPushBigintI32, qjsbc.OpPushEmptyString, qjsbc.OpPushAtomValue,
		qjsbc.OpUndefined, qjsbc.OpNull, qjsbc.OpPushFalse, qjsbc.OpPushTrue:
		s[d] = vtNonRC
	case qjsbc.OpPushConst:
		if int(in.A) >= len(fn.CPool) {
			return false
		}

		s[d] = vtNonRC
		if k := fn.CPool[in.A].Kind; k == qjsbc.ConstFunc || k == qjsbc.ConstOther {
			s[d] = vtAny
		}
	case qjsbc.OpPushThis:
		s[d] = vtAny

	// ToPrimitive / ToNumeric of an object operand runs its valueOf,
	// toString or Symbol.toPrimitive.
	case qjsbc.OpAdd, qjsbc.OpSub, qjsbc.OpMul, qjsbc.OpDiv, qjsbc.OpMod, qjsbc.OpPow,
		qjsbc.OpShl, qjsbc.OpSar, qjsbc.OpShr, qjsbc.OpAnd, qjsbc.OpXor, qjsbc.OpOr,
		qjsbc.OpLt, qjsbc.OpLte, qjsbc.OpGt, qjsbc.OpGte, qjsbc.OpEq, qjsbc.OpNeq:
		if !notObject(s[d-2]) || !notObject(s[d-1]) {
			return false
		}

		s[d-2] = vtNonRC
	case qjsbc.OpNeg, qjsbc.OpPlus, qjsbc.OpNot, qjsbc.OpInc, qjsbc.OpDec:
		if !notObject(s[d-1]) {
			return false
		}

		s[d-1] = vtNonRC
	case qjsbc.OpPostInc, qjsbc.OpPostDec:
		if !notObject(s[d-1]) {
			return false
		}

		s[d-1], s[d] = vtNonRC, vtNonRC
	case qjsbc.OpStrictEq, qjsbc.OpStrictNeq:
		s[d-2] = vtNonRC
	case qjsbc.OpTypeof, qjsbc.OpTypeofIsUndefined, qjsbc.OpTypeofIsFunction,
		qjsbc.OpIsUndefined, qjsbc.OpIsNull, qjsbc.OpIsUndefinedOrNull, qjsbc.OpLnot:
		s[d-1] = vtNonRC

	case qjsbc.OpGoto, qjsbc.OpIfFalse, qjsbc.OpIfTrue,
		qjsbc.OpReturn, qjsbc.OpReturnUndef, qjsbc.OpNop:

	case qjsbc.OpGetField:
		// Only a load that is unboxed itself: it deopts before anything
		// runs, and it yields a number.
		if len(ci.catches) > 0 || specFieldCandidate(cfg, i, fb) == vtBot {
			return false
		}

		s[d-1] = vtNonRC
	case qjsbc.OpGetVar, qjsbc.OpGetVarUndef:
		// Only a global read compiled as an unguarded constant (an
		// initialized global lexical const holding a primitive).
		gc, ok := globalConstFeedback(ci, fb)
		if !ok || gc.CellAddr != 0 {
			return false
		}

		s[d] = vtNonRC

	default:
		// Calls, stores, other property reads (getters, Proxy traps,
		// ToPropertyKey), in, instanceof, iterators, allocation of
		// observable objects, ...
		return false
	}

	return true
}

func globalConstFeedback(ci *cfgInst, fb *SpecFeedback) (SpecGlobalConst, bool) {
	if fb == nil || ci.icIndex < 0 || len(fb.GlobalConsts) == 0 {
		return SpecGlobalConst{}, false
	}

	gc, ok := fb.GlobalConsts[ci.icIndex]
	if !ok || gc.Value >= rtabi.RefCountThreshold {
		return SpecGlobalConst{}, false
	}

	return gc, true
}
