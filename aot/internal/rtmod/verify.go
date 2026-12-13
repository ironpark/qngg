package rtmod

import (
	"fmt"
	"slices"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

// RefcountError reports a static reference-count or ownership balance violation
// detected by VerifyRefcount before emitting WebAssembly.
type RefcountError struct {
	Block  int
	PC     int
	Detail string
}

func (e *RefcountError) Error() string {
	return fmt.Sprintf("baseline: refcount verification failed at b%d pc %d: %s", e.Block, e.PC, e.Detail)
}

// rcState is the abstract ownership snapshot at a program point.
type rcState struct {
	args    []ownState
	vars    []ownState
	stack   []ownState // length == maxStack; [0..depth) must be ownOwned, [depth..) ownEmpty
	depth   int
	catches []catchFrame
}

func (s *rcState) clone() rcState {
	return rcState{
		args:    slices.Clone(s.args),
		vars:    slices.Clone(s.vars),
		stack:   slices.Clone(s.stack),
		depth:   s.depth,
		catches: slices.Clone(s.catches),
	}
}

func (s *rcState) equal(other *rcState) bool {
	return s.depth == other.depth &&
		slices.Equal(s.args, other.args) &&
		slices.Equal(s.vars, other.vars) &&
		slices.Equal(s.stack, other.stack) &&
		catchesEqual(s.catches, other.catches)
}

type rcVerifier struct {
	cfg         *funcCFG
	entryStates []*rcState
	work        []int
}

// VerifyRefcount statically proves that every control-flow path, catch handler,
// return edge, and JS_EXCEPTION unwind path in cfg maintains strictly balanced
// reference-count ownership:
//
//   - Every formal argument slot [0..ArgCount) and local slot [0..VarCount)
//     starts owned and stays owned until function epilogue/unwind frees all of them.
//   - At every instruction, operand stack slots [0..depth) are ownOwned and
//     slots [depth..maxStack) are ownEmpty.
//   - Every merge point receives identical ownership and catch states from all
//     predecessors.
//   - Every exception edge unwinds exactly the owned stack slots above the
//     catching handler (or all owned stack + local + arg slots on function exit),
//     releasing every iterator-close frame on the way.
//   - Every return edge transfers ownership of the return value and frees every
//     remaining live stack, local, and arg slot.
func VerifyRefcount(cfg *funcCFG) error {
	if cfg == nil || len(cfg.blocks) == 0 {
		return &RefcountError{Block: -1, PC: -1, Detail: "empty CFG"}
	}

	fn := cfg.fn
	entry := rcState{
		args:  make([]ownState, fn.ArgCount),
		vars:  make([]ownState, fn.VarCount),
		stack: make([]ownState, cfg.maxStack),
	}

	for i := range entry.args {
		entry.args[i] = ownOwned
	}

	for i := range entry.vars {
		entry.vars[i] = ownOwned
	}

	v := &rcVerifier{
		cfg:         cfg,
		entryStates: make([]*rcState, len(cfg.blocks)),
		work:        []int{0},
	}
	v.entryStates[0] = &entry

	for len(v.work) > 0 {
		bid := v.work[len(v.work)-1]
		v.work = v.work[:len(v.work)-1]

		if err := v.verifyBlock(bid); err != nil {
			return err
		}
	}

	for bid, st := range v.entryStates {
		if st == nil {
			return &RefcountError{Block: bid, PC: -1, Detail: "reachable block was not verified"}
		}
	}

	return nil
}

func (v *rcVerifier) mergeInto(targetID int, st rcState, fromBlock, pc int) error {
	if targetID < 0 || targetID >= len(v.cfg.blocks) {
		return &RefcountError{Block: fromBlock, PC: pc, Detail: fmt.Sprintf("invalid target block %d", targetID)}
	}

	if cur := v.entryStates[targetID]; cur != nil {
		if !cur.equal(&st) {
			return &RefcountError{
				Block:  targetID,
				PC:     pc,
				Detail: fmt.Sprintf("ownership state mismatch on merge from b%d (depth %d vs %d)", fromBlock, st.depth, cur.depth),
			}
		}

		return nil
	}

	cp := st.clone()
	v.entryStates[targetID] = &cp
	v.work = append(v.work, targetID)

	return nil
}

func (v *rcVerifier) verifyBlock(bid int) error {
	b := v.cfg.blocks[bid]
	st := v.entryStates[bid].clone()
	startPC := v.cfg.insts[b.start].inst.PC

	if err := verifyStateInvariants(&st, bid, startPC); err != nil {
		return err
	}

	if st.depth != b.entryDepth || !catchesEqual(st.catches, b.entryCatches) {
		return &RefcountError{
			Block:  bid,
			PC:     startPC,
			Detail: fmt.Sprintf("block entry depth %d != CFG depth %d", st.depth, b.entryDepth),
		}
	}

	for i := b.start; i < b.end; i++ {
		if err := v.verifyInst(&st, &v.cfg.insts[i], bid); err != nil {
			return err
		}
	}

	last := v.cfg.insts[b.end-1].inst
	if isTerminatorOp(last.Op) {
		return verifyExitCleanup(&st, last, bid)
	}

	for _, s := range b.succs {
		if err := v.mergeInto(s.id, st, bid, last.PC); err != nil {
			return err
		}
	}

	return nil
}

func (v *rcVerifier) verifyInst(st *rcState, ci *cfgInst, bid int) error {
	in := ci.inst
	if st.depth != ci.depth {
		return &RefcountError{
			Block:  bid,
			PC:     in.PC,
			Detail: fmt.Sprintf("pre-inst depth %d != expected %d for %s", st.depth, ci.depth, in.Op),
		}
	}

	if err := v.verifyExceptionPath(st, ci, bid); err != nil {
		return err
	}

	if in.Op == qjsbc.OpCatch {
		catchSt := st.clone()
		catchSt.stack[catchSt.depth] = ownOwned
		catchSt.depth++

		if err := v.mergeInto(v.cfg.blockAt[in.Target], catchSt, bid, in.PC); err != nil {
			return err
		}
	}

	if err := stepOwnership(st, v.cfg, ci, bid); err != nil {
		return err
	}

	if st.depth != ci.afterDepth {
		return &RefcountError{
			Block:  bid,
			PC:     in.PC,
			Detail: fmt.Sprintf("post-inst depth %d != expected %d for %s", st.depth, ci.afterDepth, in.Op),
		}
	}

	return verifyStateInvariants(st, bid, in.PC)
}

func verifyStateInvariants(st *rcState, bid, pc int) error {
	for i, a := range st.args {
		if a != ownOwned {
			return &RefcountError{Block: bid, PC: pc, Detail: fmt.Sprintf("arg[%d] lost ownership", i)}
		}
	}

	for i, v := range st.vars {
		if v != ownOwned {
			return &RefcountError{Block: bid, PC: pc, Detail: fmt.Sprintf("var[%d] lost ownership", i)}
		}
	}

	for i := range st.depth {
		if st.stack[i] != ownOwned {
			return &RefcountError{Block: bid, PC: pc, Detail: fmt.Sprintf("live stack[%d] is not owned", i)}
		}
	}

	for i := st.depth; i < len(st.stack); i++ {
		if st.stack[i] != ownEmpty {
			return &RefcountError{Block: bid, PC: pc, Detail: fmt.Sprintf("dead stack[%d] leaked ownership", i)}
		}
	}

	return nil
}

// verifyExceptionPath checks that if ci throws JS_EXCEPTION, unwinding frees
// exactly the live owned slots above any handler (or all owned slots on exit)
// and delivers a valid owned exception value into the catch handler block.
func (v *rcVerifier) verifyExceptionPath(st *rcState, ci *cfgInst, bid int) error {
	ct := opRCContract(ci)
	if !ct.canThrow {
		return nil
	}

	in := ci.inst
	unwindDepth := st.depth - ct.popOwned + ct.keepOnError

	if unwindDepth < 0 || unwindDepth > st.depth {
		return &RefcountError{
			Block:  bid,
			PC:     in.PC,
			Detail: fmt.Sprintf("invalid exception unwind depth %d from depth %d", unwindDepth, st.depth),
		}
	}

	unw := st.clone()
	if err := clearOwnedRange(&unw, unwindDepth, unw.depth, bid, in.PC, "consumed operand"); err != nil {
		return err
	}

	unw.depth = unwindDepth
	if in.Op == qjsbc.OpIteratorClose && len(unw.catches) > 0 && unw.catches[len(unw.catches)-1].isIter {
		unw.catches = unw.catches[:len(unw.catches)-1]
	}

	return v.unwindCatches(&unw, bid, in.PC)
}

func (v *rcVerifier) unwindCatches(unw *rcState, bid, pc int) error {
	for k, fr := range slices.Backward(unw.catches) {
		if fr.slot >= unw.depth {
			return &RefcountError{
				Block:  bid,
				PC:     pc,
				Detail: fmt.Sprintf("catch frame slot %d >= unwind depth %d", fr.slot, unw.depth),
			}
		}

		if err := clearOwnedRange(unw, fr.slot+1, unw.depth, bid, pc, "unwind double-free"); err != nil {
			return err
		}

		if fr.isIter {
			if fr.slot < 2 {
				return &RefcountError{Block: bid, PC: pc, Detail: "malformed iterator catch frame"}
			}

			if err := clearOwnedRange(unw, fr.slot-2, fr.slot+1, bid, pc, "iterator unwind double-free"); err != nil {
				return err
			}

			unw.depth = fr.slot - 2
			unw.catches = unw.catches[:k]

			continue
		}

		// Catchable exception: replace catch marker with owned exception and merge into handler.
		unw.stack[fr.slot] = ownOwned
		unw.depth = fr.slot + 1
		unw.catches = slices.Clone(unw.catches[:k])

		if err := v.mergeInto(fr.targetBlk, *unw, bid, pc); err != nil {
			return err
		}

		// Uncatchable exception: free everything below fr.slot and exit.
		unw.stack[fr.slot] = ownEmpty
		unw.depth = fr.slot

		return verifyFullStackRelease(unw, bid, pc)
	}

	return verifyFullStackRelease(unw, bid, pc)
}

func clearOwnedRange(st *rcState, lo, hi, bid, pc int, label string) error {
	for s := lo; s < hi; s++ {
		if st.stack[s] != ownOwned {
			return &RefcountError{Block: bid, PC: pc, Detail: fmt.Sprintf("%s at stack[%d]", label, s)}
		}

		st.stack[s] = ownEmpty
	}

	return nil
}

func verifyFullStackRelease(st *rcState, bid, pc int) error {
	if err := clearOwnedRange(st, 0, st.depth, bid, pc, "function unwind double-free"); err != nil {
		return err
	}

	st.depth = 0

	return verifyAllReleased(st, bid, pc)
}

func verifyExitCleanup(st *rcState, last qjsbc.Inst, bid int) error {
	cp := st.clone()

	return verifyFullStackRelease(&cp, bid, last.PC)
}

func verifyAllReleased(st *rcState, bid, pc int) error {
	for i := range st.stack {
		if st.stack[i] != ownEmpty {
			return &RefcountError{Block: bid, PC: pc, Detail: fmt.Sprintf("stack[%d] leaked on function exit", i)}
		}
	}

	for i := range st.vars {
		if st.vars[i] != ownOwned {
			return &RefcountError{Block: bid, PC: pc, Detail: fmt.Sprintf("var[%d] not owned at epilogue free", i)}
		}
	}

	for i := range st.args {
		if st.args[i] != ownOwned {
			return &RefcountError{Block: bid, PC: pc, Detail: fmt.Sprintf("arg[%d] not owned at epilogue free", i)}
		}
	}

	return nil
}

// stepOwnership advances st across the normal completion of ci.
func stepOwnership(st *rcState, cfg *funcCFG, ci *cfgInst, bid int) error {
	in := ci.inst

	pop, push, err := opStackDelta(in, st.depth, st.catches)
	if err != nil {
		return &RefcountError{Block: bid, PC: in.PC, Detail: err.Error()}
	}

	if st.depth < pop {
		return &RefcountError{Block: bid, PC: in.PC, Detail: fmt.Sprintf("underflow popping %d from %d", pop, st.depth)}
	}

	if err := clearOwnedRange(st, st.depth-pop, st.depth, bid, in.PC, "use-after-free"); err != nil {
		return err
	}

	st.depth -= pop

	for range push {
		if st.depth >= len(st.stack) {
			return &RefcountError{Block: bid, PC: in.PC, Detail: "operand stack overflow"}
		}

		st.stack[st.depth] = ownOwned
		st.depth++
	}

	_, nextCatches, _, err := stepStackState(in, ci.depth, st.catches)
	if err != nil {
		return &RefcountError{Block: bid, PC: in.PC, Detail: err.Error()}
	}

	for i := range nextCatches {
		if !nextCatches[i].isIter && nextCatches[i].targetBlk < 0 {
			nextCatches[i].targetBlk = cfg.blockAt[nextCatches[i].targetInst]
		}
	}

	st.catches = nextCatches

	return nil
}

// opRCContract returns the exception-unwind ownership contract of ci.
func opRCContract(ci *cfgInst) rcContract {
	in := ci.inst

	switch in.Op {
	case qjsbc.OpNop, qjsbc.OpPushI32, qjsbc.OpPushBigintI32, qjsbc.OpPushConst,
		qjsbc.OpUndefined, qjsbc.OpNull, qjsbc.OpPushFalse, qjsbc.OpPushTrue,
		qjsbc.OpDrop, qjsbc.OpNip, qjsbc.OpNip1,
		qjsbc.OpDup, qjsbc.OpDup1, qjsbc.OpDup2, qjsbc.OpDup3,
		qjsbc.OpInsert2, qjsbc.OpInsert3, qjsbc.OpInsert4,
		qjsbc.OpPerm3, qjsbc.OpPerm4, qjsbc.OpPerm5,
		qjsbc.OpSwap, qjsbc.OpSwap2, qjsbc.OpRot3l, qjsbc.OpRot3r, qjsbc.OpRot4l, qjsbc.OpRot5l,
		qjsbc.OpGetLoc, qjsbc.OpPutLoc, qjsbc.OpSetLoc,
		qjsbc.OpGetArg, qjsbc.OpPutArg, qjsbc.OpSetArg,
		qjsbc.OpGetVarRef, qjsbc.OpPutVarRef, qjsbc.OpSetVarRef,
		qjsbc.OpSetLocUninitialized, qjsbc.OpCatch, qjsbc.OpNipCatch,
		qjsbc.OpLnot, qjsbc.OpIsUndefined, qjsbc.OpIsNull, qjsbc.OpIsUndefinedOrNull,
		qjsbc.OpTypeofIsUndefined, qjsbc.OpTypeofIsFunction,
		qjsbc.OpSetHomeObject, qjsbc.OpReturn, qjsbc.OpReturnUndef:
		return rcContract{}

	case qjsbc.OpGoto:
		return rcContract{canThrow: true}
	case qjsbc.OpIfFalse, qjsbc.OpIfTrue, qjsbc.OpThrow:
		return rcContract{popOwned: 1, canThrow: true}

	case qjsbc.OpThrowError, qjsbc.OpCheckCtor,
		qjsbc.OpGetLocCheck, qjsbc.OpGetVarRefCheck,
		qjsbc.OpPutLocCheck, qjsbc.OpPutLocCheckInit,
		qjsbc.OpPutVarRefCheck, qjsbc.OpPutVarRefCheckInit,
		qjsbc.OpObject, qjsbc.OpSpecialObject, qjsbc.OpRest, qjsbc.OpInitCtor,
		qjsbc.OpFclosure, qjsbc.OpPushAtomValue, qjsbc.OpPrivateSymbol, qjsbc.OpPushEmptyString,
		qjsbc.OpPushThis, qjsbc.OpGetVar, qjsbc.OpGetVarUndef, qjsbc.OpDeleteVar,
		qjsbc.OpDefineVar, qjsbc.OpCheckDefineVar,
		qjsbc.OpMakeVarRef, qjsbc.OpMakeLocRef, qjsbc.OpMakeArgRef, qjsbc.OpMakeVarRefRef,
		qjsbc.OpCloseLoc, qjsbc.OpIncLoc, qjsbc.OpDecLoc,
		qjsbc.OpCheckCtorReturn, qjsbc.OpCheckObject, qjsbc.OpCheckBrand,
		qjsbc.OpSetName, qjsbc.OpSetNameComputed, qjsbc.OpCopyDataProperties,
		qjsbc.OpGetRefValue, qjsbc.OpForInNext, qjsbc.OpForOfNext:
		return rcContract{canThrow: true}

	// 1-operand consuming ops (callee frees operand on exception).
	// OpToPropkey2 frees top before throwing on null/undef object so unwindDepth = d-1.
	case qjsbc.OpAddLoc, qjsbc.OpPutVar, qjsbc.OpPutVarInit, qjsbc.OpDefineFunc,
		qjsbc.OpNeg, qjsbc.OpPlus, qjsbc.OpDec, qjsbc.OpInc, qjsbc.OpPostDec, qjsbc.OpPostInc,
		qjsbc.OpNot, qjsbc.OpTypeof, qjsbc.OpToObject, qjsbc.OpToPropkey, qjsbc.OpToPropkey2,
		qjsbc.OpGetSuper, qjsbc.OpForInStart, qjsbc.OpForOfStart, qjsbc.OpIteratorGetValueDone,
		qjsbc.OpIteratorNext, qjsbc.OpIteratorCall:
		return rcContract{popOwned: 1, canThrow: true}

	// Field reads borrow obj: obj stays on stack at depth-1 so unwind frees it on exception.
	case qjsbc.OpGetField, qjsbc.OpGetField2, qjsbc.OpGetLength:
		return rcContract{popOwned: 1, keepOnError: 1, canThrow: true}

	// Array element reads borrow obj (kept on stack) and consume key.
	case qjsbc.OpGetArrayEl, qjsbc.OpGetArrayEl2:
		return rcContract{popOwned: 2, keepOnError: 1, canThrow: true}

	// Define ops borrow target (kept on stack) and consume val (and computed key).
	case qjsbc.OpDefineField, qjsbc.OpSetProto, qjsbc.OpDefineMethod, qjsbc.OpAppend:
		return rcContract{popOwned: 2, keepOnError: 1, canThrow: true}
	case qjsbc.OpDefineArrayEl:
		return rcContract{popOwned: 3, keepOnError: 2, canThrow: true}
	case qjsbc.OpDefineMethodComputed, qjsbc.OpDefinePrivateField, qjsbc.OpDefineClassComputed:
		return rcContract{popOwned: 3, keepOnError: 1, canThrow: true}

	// 2-operand consuming ops.
	case qjsbc.OpAdd, qjsbc.OpSub, qjsbc.OpMul, qjsbc.OpDiv, qjsbc.OpMod, qjsbc.OpPow,
		qjsbc.OpShl, qjsbc.OpSar, qjsbc.OpShr, qjsbc.OpAnd, qjsbc.OpXor, qjsbc.OpOr,
		qjsbc.OpLt, qjsbc.OpLte, qjsbc.OpGt, qjsbc.OpGte,
		qjsbc.OpEq, qjsbc.OpNeq, qjsbc.OpStrictEq, qjsbc.OpStrictNeq,
		qjsbc.OpIn, qjsbc.OpPrivateIn, qjsbc.OpInstanceof,
		qjsbc.OpDelete, qjsbc.OpPutField, qjsbc.OpRegexp, qjsbc.OpGetPrivateField,
		qjsbc.OpAddBrand, qjsbc.OpDefineClass:
		return rcContract{popOwned: 2, canThrow: true}

	// 3-operand consuming ops.
	case qjsbc.OpPutArrayEl, qjsbc.OpPutRefValue, qjsbc.OpPutPrivateField,
		qjsbc.OpGetSuperValue, qjsbc.OpApply, qjsbc.OpIteratorClose:
		return rcContract{popOwned: 3, canThrow: true}

	// 4-operand consuming ops.
	case qjsbc.OpPutSuperValue:
		return rcContract{popOwned: 4, canThrow: true}

	// Variable-arity consuming ops.
	case qjsbc.OpCall, qjsbc.OpTailCall:
		return rcContract{popOwned: 1 + int(in.A), canThrow: true}
	case qjsbc.OpCallMethod, qjsbc.OpTailCallMethod, qjsbc.OpCallConstructor:
		return rcContract{popOwned: 2 + int(in.A), canThrow: true}
	case qjsbc.OpArrayFrom:
		return rcContract{popOwned: int(in.A), canThrow: true}

	default:
		return rcContract{canThrow: true}
	}
}

// ownState describes the static reference-count ownership state of one value
// slot during abstract verification.
type ownState uint8

const (
	ownEmpty ownState = iota // slot is dead / not holding a live reference
	ownOwned                 // slot holds one owned JSValue (must be freed or moved)
)

// rcContract describes the reference-count ownership behavior of one runtime
// helper or instruction on exception unwind.
type rcContract struct {
	// popOwned is the number of owned stack operands consumed (popped) by the
	// operation. On error (JS_EXCEPTION), these consumed operands are ALREADY
	// freed by the callee unless keepOnError > 0.
	popOwned int
	// keepOnError is the number of leading popped operands that are NOT freed
	// by the helper on exception (e.g. borrowed obj in get_field / get_array_el
	// which remains on the stack for the unwind path to free).
	keepOnError int
	// canThrow indicates whether the operation can produce JS_EXCEPTION.
	canThrow bool
}
