// Package build translates a QuickJS bytecode function into MIR in its
// generic (O0) form: every JavaScript operation is a generic op, every
// value is tagged, and every op that may throw carries the frame state at
// its instruction's boundary (docs/mir-plan.md §5, M2a).
//
// The translation runs over baseline's bytecode CFG (cfg.go, ported so the
// IC site numbering stays identical): finally blocks are cloned per return
// stack (each clone's frame states carry the clone's copy id), the operand
// stack, arguments and variables become SSA values by Braun et al.'s
// on-the-fly construction, and each instruction that may throw inside a try
// block or a for-of loop ends its MIR block with a TermTry whose landing
// pad closes the open iterators and enters the bytecode handler (see
// package mir's documentation for the exception model).
package build

import (
	"errors"
	"fmt"

	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
)

// Options configures Build.
type Options struct {
	// O0 builds non-resumable states directly, without SSA uses for
	// dead slots. Load pool constants at their bytecode instruction to
	// avoid making them all live at entry in large initialization code.
	O0 bool
	// File, if set, names atoms for mir.Format.
	File *qjsbc.File
	// Name names the function; by default its name atom or "anonymous".
	Name string
	// MappedArguments translates functions building a sloppy-mode
	// (mapped) arguments object. Its elements alias the arguments, which
	// the bytecode then captures and the function reaches through the
	// var refs it creates at entry; the interpreter has no such frame to
	// resume in, so pipelines that deoptimize must leave it unset.
	MappedArguments bool
}

// Reason classifies why Build rejected a function.
type Reason uint8

// Rejection reasons.
const (
	ReasonNone Reason = iota
	// ReasonFuncKind: a generator or async function (as baseline).
	ReasonFuncKind
	// ReasonEmpty: no bytecode.
	ReasonEmpty
	// ReasonVarDefs: captured variables without variable definitions.
	ReasonVarDefs
	// ReasonTooLarge: over baseline's size limits, or frame states would
	// exceed the slot budget.
	ReasonTooLarge
	// ReasonUnsupportedOp: an opcode baseline or this builder does not
	// handle (Reject.Op names it).
	ReasonUnsupportedOp
	// ReasonMappedArguments: a sloppy-mode arguments object, which aliases
	// the argument slots.
	ReasonMappedArguments
	// ReasonGosub: finally blocks nested or cloned beyond baseline's limits.
	ReasonGosub
	// ReasonCFG: baseline's CFG analysis rejects the stack use (for
	// example an iterator_close its catch stack model does not match).
	ReasonCFG
	// ReasonIrreducible: irreducible control flow or a backward catch edge
	// (never produced from JavaScript source).
	ReasonIrreducible
	// ReasonBadBytecode: inconsistent stack depths, a stack underflow or a
	// read of an undefined stack slot (mutated bytecode).
	ReasonBadBytecode
	// ReasonMarkerAsValue: a catch offset or finally return address used
	// as a value or found off its static slot (mutated bytecode).
	ReasonMarkerAsValue
	// ReasonInternal: the built function failed Finalize.
	ReasonInternal
	numReasons
)

var reasonNames = [numReasons]string{
	"", "func-kind", "empty", "vardefs", "too-large", "unsupported-op", "mapped-arguments", "gosub", "cfg",
	"irreducible", "bad-bytecode", "marker-as-value", "internal",
}

func (r Reason) String() string {
	if r < numReasons {
		return reasonNames[r]
	}

	return "reason?"
}

// Reject says why Build rejected a function.
type Reject struct {
	Reason Reason
	// Op is the offending opcode of ReasonUnsupportedOp.
	Op     qjsbc.Op
	Detail string
}

func (r *Reject) String() string {
	if r.Reason == ReasonUnsupportedOp {
		return fmt.Sprintf("mir build: %v %v", r.Reason, r.Op)
	}

	return fmt.Sprintf("mir build: %v: %s", r.Reason, r.Detail)
}

// Key is the coverage table key of r: its reason, and the opcode of an
// unsupported one.
func (r *Reject) Key() string {
	if r.Reason == ReasonUnsupportedOp {
		return r.Reason.String() + " " + r.Op.String()
	}

	return r.Reason.String()
}

// bailout carries a Reject out of the builder's recursion; Build recovers
// it and nothing else.
type bailout struct{ rej *Reject }

func bailf(reason Reason, format string, args ...any) {
	panic(bailout{&Reject{Reason: reason, Detail: fmt.Sprintf(format, args...)}})
}

// Limits beyond baseline's.
const (
	// maxStateSlots caps the slots of all frame states of a function.
	maxStateSlots = 4 << 20
	// maxLivenessCells caps the frame slots times the instructions of a
	// function, the size of the liveness analysis.
	maxLivenessCells = 64 << 20
)

// errGosub marks the finally specialization's limit errors.
var errGosub = errors.New("finally specialization")

// Build translates fn into MIR. It returns a Reject for the functions it
// does not handle; it never panics on decoded bytecode, however malformed
// its control flow or stack use. The result is finalized but not
// verified: callers run mir.Verify.
func Build(fn *qjsbc.Func, opts Options) (*mir.Func, *Reject) {
	b, rej := build(fn, opts)
	if rej != nil {
		return nil, rej
	}

	return b.f, nil
}

// build is Build, returning the builder.
func build(fn *qjsbc.Func, opts Options) (b *builder, rej *Reject) {
	if fn == nil {
		return nil, &Reject{Reason: ReasonEmpty, Detail: "nil function"}
	}

	if r := checkFunc(fn, opts.O0); r != nil {
		return nil, r
	}

	c, err := buildCFG(fn, opts.O0)
	if err != nil {
		reason := ReasonCFG
		if errors.Is(err, errGosub) {
			reason = ReasonGosub
		}

		return nil, &Reject{Reason: reason, Detail: err.Error()}
	}

	if !c.reducible {
		return nil, &Reject{Reason: ReasonIrreducible, Detail: "irreducible control flow or backward catch edge"}
	}

	if r := checkInsts(fn, c, opts); r != nil {
		return nil, r
	}

	defer func() {
		if x := recover(); x != nil {
			bo, ok := x.(bailout)
			if !ok {
				panic(x)
			}

			b, rej = nil, bo.rej
		}
	}()

	b = newBuilder(fn, c, opts)
	b.build()

	if err := mir.Finalize(b.f); err != nil {
		return nil, &Reject{Reason: ReasonInternal, Detail: err.Error()}
	}

	b.pruneSites()

	return b, nil
}

// checkFunc applies baseline's function-level limits (unsupportedReason).
func checkFunc(fn *qjsbc.Func, o0 bool) *Reject {
	msg, _ := unsupportedReason(fn)
	if msg == "" {
		if n := (fn.ArgCount + fn.VarCount) * len(fn.Insts); !o0 && n > maxLivenessCells {
			return &Reject{Reason: ReasonTooLarge, Detail: fmt.Sprintf("%d liveness cells", n)}
		}

		return nil
	}

	switch {
	case fn.Kind != qjsbc.FuncNormal:
		return &Reject{Reason: ReasonFuncKind, Detail: msg}
	case len(fn.Insts) == 0:
		return &Reject{Reason: ReasonEmpty, Detail: msg}
	case fn.VarRefCount > 0 && len(fn.VarDefs) != fn.ArgCount+fn.VarCount:
		return &Reject{Reason: ReasonVarDefs, Detail: msg}
	}

	for _, in := range fn.Insts {
		if !isSupportedOp(in.Op) {
			return &Reject{Reason: ReasonUnsupportedOp, Op: in.Op, Detail: msg}
		}
	}

	return &Reject{Reason: ReasonTooLarge, Detail: msg}
}

// checkInsts rejects reachable instructions the builder does not handle.
func checkInsts(fn *qjsbc.Func, c *funcCFG, opts Options) *Reject {
	for i := range c.insts {
		ci := &c.insts[i]
		if ci.depth < 0 {
			continue
		}

		if !builderOps[ci.inst.Op] {
			return &Reject{Reason: ReasonUnsupportedOp, Op: ci.inst.Op}
		}

		// The decoder splits get_loc0_loc1 into two get_locs at one PC
		// (pcDepths); only mutated bytecode branches to the second.
		if k := ci.inst.Target; k > 0 && k < len(c.insts) && c.insts[k].inst.Op == qjsbc.OpGetLoc &&
			c.insts[k-1].inst.Op == qjsbc.OpGetLoc && c.insts[k].inst.PC == c.insts[k-1].inst.PC {
			return &Reject{Reason: ReasonBadBytecode, Detail: fmt.Sprintf("branch into the middle of pc %d", c.insts[k].inst.PC)}
		}

		if ci.inst.Op == qjsbc.OpSpecialObject && ci.inst.A == rtabi.SpecialObjectMappedArguments && !opts.MappedArguments {
			return &Reject{Reason: ReasonMappedArguments, Detail: "mapped arguments object"}
		}

		if ci.depth > fn.StackSize || ci.afterDepth > fn.StackSize {
			return &Reject{Reason: ReasonBadBytecode, Detail: fmt.Sprintf("stack depth %d exceeds %d at inst %d",
				max(ci.depth, ci.afterDepth), fn.StackSize, i)}
		}
	}

	return nil
}

// builderOps are the opcodes the builder translates.
var builderOps = func() [qjsbc.OpCount]bool {
	var ok [qjsbc.OpCount]bool

	for _, op := range []qjsbc.Op{
		qjsbc.OpPushI32, qjsbc.OpPushConst, qjsbc.OpFclosure, qjsbc.OpPushAtomValue, qjsbc.OpPrivateSymbol,
		qjsbc.OpUndefined, qjsbc.OpNull, qjsbc.OpPushThis, qjsbc.OpPushFalse, qjsbc.OpPushTrue, qjsbc.OpObject,
		qjsbc.OpSpecialObject, qjsbc.OpRest, qjsbc.OpPushBigintI32, qjsbc.OpPushEmptyString,
		qjsbc.OpDrop, qjsbc.OpNip, qjsbc.OpNip1, qjsbc.OpDup, qjsbc.OpDup1, qjsbc.OpDup2, qjsbc.OpDup3,
		qjsbc.OpInsert2, qjsbc.OpInsert3, qjsbc.OpInsert4, qjsbc.OpPerm3, qjsbc.OpPerm4, qjsbc.OpPerm5,
		qjsbc.OpSwap, qjsbc.OpSwap2, qjsbc.OpRot3l, qjsbc.OpRot3r, qjsbc.OpRot4l, qjsbc.OpRot5l,
		qjsbc.OpCallConstructor, qjsbc.OpCall, qjsbc.OpTailCall, qjsbc.OpCallMethod, qjsbc.OpTailCallMethod,
		qjsbc.OpArrayFrom, qjsbc.OpApply, qjsbc.OpReturn, qjsbc.OpReturnUndef,
		qjsbc.OpCheckCtorReturn, qjsbc.OpCheckCtor, qjsbc.OpInitCtor, qjsbc.OpCheckBrand, qjsbc.OpAddBrand,
		qjsbc.OpThrow, qjsbc.OpThrowError, qjsbc.OpRegexp, qjsbc.OpGetSuper,
		qjsbc.OpGetSuperValue, qjsbc.OpPutSuperValue, qjsbc.OpCopyDataProperties,
		qjsbc.OpGetVarUndef, qjsbc.OpGetVar, qjsbc.OpPutVar, qjsbc.OpPutVarInit,
		qjsbc.OpDefineVar, qjsbc.OpCheckDefineVar, qjsbc.OpDefineFunc,
		qjsbc.OpGetField, qjsbc.OpGetField2, qjsbc.OpPutField,
		qjsbc.OpGetPrivateField, qjsbc.OpPutPrivateField, qjsbc.OpDefinePrivateField,
		qjsbc.OpGetArrayEl, qjsbc.OpGetArrayEl2, qjsbc.OpPutArrayEl,
		qjsbc.OpDefineField, qjsbc.OpSetName, qjsbc.OpSetNameComputed, qjsbc.OpSetProto, qjsbc.OpSetHomeObject,
		qjsbc.OpDefineArrayEl, qjsbc.OpAppend, qjsbc.OpDefineMethod, qjsbc.OpDefineMethodComputed,
		qjsbc.OpDefineClass, qjsbc.OpDefineClassComputed,
		qjsbc.OpMakeVarRef, qjsbc.OpMakeLocRef, qjsbc.OpMakeArgRef, qjsbc.OpMakeVarRefRef,
		qjsbc.OpGetRefValue, qjsbc.OpPutRefValue,
		qjsbc.OpIteratorGetValueDone, qjsbc.OpIteratorNext, qjsbc.OpIteratorCall,
		qjsbc.OpGetLoc, qjsbc.OpPutLoc, qjsbc.OpSetLoc, qjsbc.OpGetArg, qjsbc.OpPutArg, qjsbc.OpSetArg,
		qjsbc.OpGetVarRef, qjsbc.OpPutVarRef, qjsbc.OpSetVarRef, qjsbc.OpSetLocUninitialized,
		qjsbc.OpGetLocCheck, qjsbc.OpPutLocCheck, qjsbc.OpPutLocCheckInit,
		qjsbc.OpGetVarRefCheck, qjsbc.OpPutVarRefCheck, qjsbc.OpPutVarRefCheckInit, qjsbc.OpCloseLoc,
		qjsbc.OpIfFalse, qjsbc.OpIfTrue, qjsbc.OpGoto, qjsbc.OpCatch, qjsbc.OpNipCatch,
		qjsbc.OpCheckObject, qjsbc.OpToObject, qjsbc.OpToPropkey, qjsbc.OpToPropkey2,
		qjsbc.OpForInStart, qjsbc.OpForOfStart, qjsbc.OpForInNext, qjsbc.OpForOfNext, qjsbc.OpIteratorClose,
		qjsbc.OpNeg, qjsbc.OpPlus, qjsbc.OpDec, qjsbc.OpInc, qjsbc.OpPostDec, qjsbc.OpPostInc,
		qjsbc.OpDecLoc, qjsbc.OpIncLoc, qjsbc.OpAddLoc, qjsbc.OpNot, qjsbc.OpLnot, qjsbc.OpTypeof,
		qjsbc.OpDelete, qjsbc.OpDeleteVar,
		qjsbc.OpMul, qjsbc.OpDiv, qjsbc.OpMod, qjsbc.OpAdd, qjsbc.OpSub, qjsbc.OpShl, qjsbc.OpSar,
		qjsbc.OpShr, qjsbc.OpAnd, qjsbc.OpXor, qjsbc.OpOr, qjsbc.OpPow,
		qjsbc.OpLt, qjsbc.OpLte, qjsbc.OpGt, qjsbc.OpGte, qjsbc.OpInstanceof, qjsbc.OpIn,
		qjsbc.OpEq, qjsbc.OpNeq, qjsbc.OpStrictEq, qjsbc.OpStrictNeq, qjsbc.OpIsUndefinedOrNull,
		qjsbc.OpPrivateIn, qjsbc.OpNop, qjsbc.OpGetLength,
		qjsbc.OpIsUndefined, qjsbc.OpIsNull, qjsbc.OpTypeofIsUndefined, qjsbc.OpTypeofIsFunction,
	} {
		ok[op] = true
	}

	return ok
}()
