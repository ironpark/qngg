package baseline

import (
	"slices"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

const (
	maxInlineInsts         = 64
	maxInlineStack         = 16
	maxInlineVars          = 8
	maxInlineArgs          = 4
	defaultMaxInlineDepth  = 2
	maxPolyInlineArms      = 4
	maxInlinedBCsPerCaller = 32
)

// inlineLocalPool holds reusable Wasm locals sized to the exact maximum stack,
// var, and arg counts actually required across active inline call sites.
type inlineLocalPool struct {
	ready   bool
	stack   [][]uint32 // [depth][slot] i64 slots
	vars    [][]uint32 // [depth][varIdx] i64 slots
	args    [][]uint32 // [depth][argIdx] i64 slots
	thisReg []uint32   // [depth] i64 borrowed receiver
	thisP   []uint32   // [depth] i32 cached JSObject* of inlined receiver
	thisSID []uint32   // [depth] i32 cached receiver shape_id for polymorphic dispatch
}

func (fc *funcCompiler) ensureInlinePool() {
	if fc.inlinePool.ready {
		return
	}

	var stackCaps, varCaps, argCaps []int

	var measure func(p *preparedInline, d int)

	measure = func(p *preparedInline, d int) {
		if len(p.polyArms) > 0 {
			for _, arm := range p.polyArms {
				measure(arm, d)
			}

			return
		}

		for len(stackCaps) <= d {
			stackCaps = append(stackCaps, 0)
			varCaps = append(varCaps, 0)
			argCaps = append(argCaps, 0)
		}

		stackCaps[d] = max(stackCaps[d], p.cfg.maxStack)
		varCaps[d] = max(varCaps[d], p.cfg.fn.VarCount)
		argCaps[d] = max(argCaps[d], p.cfg.fn.ArgCount)

		for _, n := range p.nestedInlines {
			measure(n, d+1)
		}
	}

	for _, p := range fc.specInlines {
		measure(p, 0)
	}

	depth := max(len(stackCaps), 1)
	fc.inlinePool = inlineLocalPool{
		ready:   true,
		stack:   make([][]uint32, depth),
		vars:    make([][]uint32, depth),
		args:    make([][]uint32, depth),
		thisReg: make([]uint32, depth),
		thisP:   make([]uint32, depth),
		thisSID: make([]uint32, depth),
	}

	for d := range depth {
		fc.inlinePool.thisReg[d] = fc.allocLocal(tI64)
		fc.inlinePool.thisP[d] = fc.allocLocal(tI32)
		fc.inlinePool.thisSID[d] = fc.allocLocal(tI32)

		if d < len(stackCaps) && stackCaps[d] > 0 {
			fc.inlinePool.stack[d] = make([]uint32, stackCaps[d])
			for i := range stackCaps[d] {
				fc.inlinePool.stack[d][i] = fc.allocLocal(tI64)
			}
		}

		if d < len(varCaps) && varCaps[d] > 0 {
			fc.inlinePool.vars[d] = make([]uint32, varCaps[d])
			for i := range varCaps[d] {
				fc.inlinePool.vars[d][i] = fc.allocLocal(tI64)
			}
		}

		if d < len(argCaps) && argCaps[d] > 0 {
			fc.inlinePool.args[d] = make([]uint32, argCaps[d])
			for i := range argCaps[d] {
				fc.inlinePool.args[d][i] = fc.allocLocal(tI64)
			}
		}
	}
}

// preparedInline holds the pre-validated CFG and pre-guard plan for one
// eligible inline call target, or (when polyArms has >=2 elements) a 2-4-way
// polymorphic dispatch site sharing a single receiver shape_id load.
type preparedInline struct {
	target          SpecInlineTarget
	cfg             *funcCFG
	thisLoc         int            // >=0 if block 0 starts with immutable `push_this; put_loc k`
	deferLookup     bool           // true if lookup (OpGetField2/OpGetVar) can be skipped on fast path
	preGuardArg     map[int]uint32 // argIdx -> required shape_id guarded before any mutation
	putPreGuarded   map[int]bool   // instIdx -> PutField receiver already guarded before mutation
	coldThrowBlocks map[int]bool   // blockID -> unconditional throw leaf block (emits br $inline_abort)
	mutatedArgs     []bool         // [argIdx] true if OpPutArg/OpSetArg mutates this formal arg
	nestedInlines   map[int]*preparedInline
	nestedSkipLkup  map[int]bool
	hasMutation     bool
	hasCtorCall     bool
	ctorBCs         []uint32
	polyArms        []*preparedInline // non-empty (>=2) for polymorphic method dispatch sites
}

// prepareSpecInlines validates every SpecInlineTarget arm in fb against the
// caller's CFG, returning only sites that satisfy strict acyclic, refcount,
// evaluation-order, GC/ABA BC cap, and no-throw-after-mutation soundness rules.
func prepareSpecInlines(cfg *funcCFG, fb *SpecFeedback) (map[int]*preparedInline, map[int]bool) {
	if fb == nil || len(fb.Inlines) == 0 {
		return nil, nil
	}

	maxDepth := fb.MaxDepth
	if maxDepth <= 0 {
		maxDepth = defaultMaxInlineDepth
	}

	callIdxs := make([]int, 0, len(fb.Inlines))
	for callIdx := range fb.Inlines {
		callIdxs = append(callIdxs, callIdx)
	}

	slices.Sort(callIdxs)

	byCall := make(map[int]*preparedInline)
	skipLookup := make(map[int]bool)
	usedBCs := make(map[uint32]bool)

	for _, callIdx := range callIdxs {
		targets := fb.Inlines[callIdx]
		if len(targets) == 0 || callIdx < 0 || callIdx >= len(cfg.insts) {
			continue
		}

		callCI := &cfg.insts[callIdx]
		if int(callCI.inst.A) > maxInlineArgs {
			continue
		}

		prep := prepareInlineSite(cfg, callIdx, callCI, targets, 0, maxDepth, usedBCs)
		if prep == nil {
			continue
		}

		if prep.deferLookup {
			skipLookup[prep.target.LookupInstIdx] = true
		}

		byCall[callIdx] = prep
	}

	if len(byCall) == 0 {
		return nil, nil
	}

	return byCall, skipLookup
}

func prepareInlineSite(
	cfg *funcCFG,
	callIdx int,
	callCI *cfgInst,
	targets []SpecInlineTarget,
	depth, maxDepth int,
	usedBCs map[uint32]bool,
) *preparedInline {
	lookupIdx := targets[0].LookupInstIdx
	if lookupIdx < 0 || lookupIdx >= callIdx {
		return nil
	}

	if len(targets) == 1 {
		t := targets[0]
		if !isInlineableCallSiteOp(callCI.inst.Op, t.Kind) {
			return nil
		}

		prep, ok := validateInlineTarget(&t, depth, maxDepth)
		if !ok {
			return nil
		}

		if usedBCs != nil && !tryAdmitInlineBCs(usedBCs, prep) {
			return nil
		}

		if sameBlockPureBetween(cfg, lookupIdx, callIdx) {
			prep.deferLookup = true
		}

		return prep
	}

	// Polymorphic method dispatch (2..4 distinct shape_id arms).
	seenShape := make(map[uint32]bool, len(targets))
	arms := make([]*preparedInline, 0, min(len(targets), maxPolyInlineArms))

	for i := range targets {
		if len(arms) >= maxPolyInlineArms {
			break
		}

		t := targets[i]
		if (t.Kind != InlineProtoMethod && t.Kind != InlineOwnMethod) ||
			!isInlineableCallSiteOp(callCI.inst.Op, t.Kind) ||
			t.LookupInstIdx != lookupIdx ||
			t.ShapeID == 0 || seenShape[t.ShapeID] {
			continue
		}

		arm, ok := validateInlineTarget(&t, depth, maxDepth)
		if !ok {
			continue
		}

		if usedBCs != nil && !tryAdmitInlineBCs(usedBCs, arm) {
			continue
		}

		seenShape[t.ShapeID] = true

		arms = append(arms, arm)
	}

	if len(arms) == 0 {
		return nil
	}

	deferLookup := sameBlockPureBetween(cfg, lookupIdx, callIdx)
	if len(arms) == 1 {
		arms[0].deferLookup = deferLookup

		return arms[0]
	}

	hasMut := false

	for _, a := range arms {
		if a.hasMutation {
			hasMut = true
		}
	}

	return &preparedInline{
		target:      arms[0].target,
		deferLookup: deferLookup,
		hasMutation: hasMut,
		polyArms:    arms,
	}
}

// tryAdmitInlineBCs checks whether adding all unique CalleeBC pointers in p
// stays within maxInlinedBCsPerCaller (matching C's inlined_buf capacity) and
// records them into usedBCs when admitted.
func tryAdmitInlineBCs(usedBCs map[uint32]bool, p *preparedInline) bool {
	added := make([]uint32, 0, 4)

	var collect func(cur *preparedInline)

	collect = func(cur *preparedInline) {
		if len(cur.polyArms) > 0 {
			for _, arm := range cur.polyArms {
				collect(arm)
			}

			return
		}

		if bc := cur.target.CalleeBC; bc != 0 && !usedBCs[bc] && !slices.Contains(added, bc) {
			added = append(added, bc)
		}

		for _, bc := range cur.ctorBCs {
			if bc != 0 && !usedBCs[bc] && !slices.Contains(added, bc) {
				added = append(added, bc)
			}
		}

		for _, n := range cur.nestedInlines {
			collect(n)
		}
	}

	collect(p)

	if len(usedBCs)+len(added) > maxInlinedBCsPerCaller {
		return false
	}

	for _, bc := range added {
		usedBCs[bc] = true
	}

	return true
}

func isInlineableCallSiteOp(op qjsbc.Op, kind SpecInlineKind) bool {
	switch kind {
	case InlineProtoMethod, InlineOwnMethod:
		return op == qjsbc.OpCallMethod || op == qjsbc.OpTailCallMethod
	case InlineGlobalFunc:
		return op == qjsbc.OpCall || op == qjsbc.OpTailCall
	default:
		return false
	}
}

func sameBlockPureBetween(cfg *funcCFG, lookupIdx, callIdx int) bool {
	bIdx := -1

	for i, b := range cfg.blocks {
		if lookupIdx >= b.start && lookupIdx < b.end {
			bIdx = i

			break
		}
	}

	if bIdx < 0 || callIdx >= cfg.blocks[bIdx].end {
		return false
	}

	for k := lookupIdx + 1; k < callIdx; k++ {
		if !isPureArgExprOp(cfg.insts[k].inst.Op) {
			return false
		}
	}

	return true
}

func isPureArgExprOp(op qjsbc.Op) bool {
	switch op {
	case qjsbc.OpPushI32, qjsbc.OpPushConst, qjsbc.OpPushEmptyString,
		qjsbc.OpUndefined, qjsbc.OpNull, qjsbc.OpPushFalse, qjsbc.OpPushTrue,
		qjsbc.OpPushThis, qjsbc.OpGetLoc, qjsbc.OpGetArg,
		qjsbc.OpDup, qjsbc.OpDrop, qjsbc.OpSwap, qjsbc.OpNop:
		return true
	default:
		return false
	}
}

// IsInlineEligible performs a fast static check on whether fn could ever be
// inlined (before inspecting its runtime ICs).
func IsInlineEligible(fn *qjsbc.Func) bool {
	if fn == nil || fn.Kind != qjsbc.FuncNormal {
		return false
	}

	if len(fn.Insts) == 0 || len(fn.Insts) > maxInlineInsts {
		return false
	}

	if fn.VarRefCount != 0 || len(fn.ClosureVars) != 0 {
		return false
	}

	if fn.ArgCount > maxInlineArgs || fn.VarCount > maxInlineVars {
		return false
	}

	if reason, _ := unsupportedReason(fn); reason != "" {
		return false
	}

	return true
}

func validateInlineTarget(target *SpecInlineTarget, depth, maxDepth int) (*preparedInline, bool) {
	fn := target.Callee
	if !IsInlineEligible(fn) || target.ExpectedFunc == 0 {
		return nil, false
	}

	cfg, err := buildCFG(fn)
	if err != nil || !cfg.reducible || cfg.hasCatches || cfg.hasIterClose {
		return nil, false
	}

	if len(cfg.insts) > maxInlineInsts || cfg.maxStack > maxInlineStack {
		return nil, false
	}

	// Must be an acyclic DAG (no loops/backedges -> guaranteed termination, zero interrupts).
	if !isAcyclicCFG(cfg) {
		return nil, false
	}

	if err := VerifyRefcount(cfg); err != nil {
		return nil, false
	}

	thisLoc := -1
	if target.Kind == InlineProtoMethod || target.Kind == InlineOwnMethod {
		thisLoc = detectInlineThisLoc(cfg)
	}

	mutatedArgs := detectMutatedInlineArgs(cfg)

	prep := &preparedInline{
		target:          *target,
		cfg:             cfg,
		thisLoc:         thisLoc,
		preGuardArg:     make(map[int]uint32),
		putPreGuarded:   make(map[int]bool),
		coldThrowBlocks: make(map[int]bool),
		mutatedArgs:     mutatedArgs,
		nestedInlines:   make(map[int]*preparedInline),
		nestedSkipLkup:  make(map[int]bool),
	}

	// Pre-validate nested inline calls if depth allows.
	if depth+1 < maxDepth && target.CalleeFeedback != nil {
		prepareNestedInlines(prep, target.CalleeFeedback, depth, maxDepth)
	}

	if !checkInlineBodySafety(prep, target, depth) {
		return nil, false
	}

	return prep, true
}

func isAcyclicCFG(cfg *funcCFG) bool {
	for _, b := range cfg.blocks {
		for _, succ := range b.succs {
			if succ.id <= b.id {
				return false
			}
		}
	}

	return true
}

func detectMutatedInlineArgs(cfg *funcCFG) []bool {
	if cfg.fn.ArgCount == 0 {
		return nil
	}

	mut := make([]bool, cfg.fn.ArgCount)
	anyMut := false

	for i := range cfg.insts {
		in := cfg.insts[i].inst
		if (in.Op == qjsbc.OpPutArg || in.Op == qjsbc.OpSetArg) && int(in.A) < len(mut) {
			mut[int(in.A)] = true
			anyMut = true
		}
	}

	if !anyMut {
		return nil
	}

	return mut
}

func prepareNestedInlines(prep *preparedInline, fb *SpecFeedback, depth, maxDepth int) {
	cfg := prep.cfg

	callIdxs := make([]int, 0, len(fb.Inlines))
	for nCallIdx := range fb.Inlines {
		callIdxs = append(callIdxs, nCallIdx)
	}

	slices.Sort(callIdxs)

	for _, nCallIdx := range callIdxs {
		nTargets := fb.Inlines[nCallIdx]
		if len(nTargets) == 0 || !isNestedInlineSiteCandidate(cfg, nCallIdx, nTargets) {
			continue
		}

		// When calling a method directly on `this` inside a shape-specialized
		// method callee, narrow polymorphic arms to the single matching ShapeID.
		nLookupIdx := nTargets[0].LookupInstIdx
		filtered := nTargets

		if len(nTargets) > 1 &&
			(prep.target.Kind == InlineProtoMethod || prep.target.Kind == InlineOwnMethod) &&
			nLookupIdx > 0 && isInlineThisPush(prep, cfg.insts[nLookupIdx-1].inst) {
			for i := range nTargets {
				if nTargets[i].ShapeID == prep.target.ShapeID {
					filtered = nTargets[i : i+1]

					break
				}
			}
		}

		nPrep := prepareInlineSite(cfg, nCallIdx, &cfg.insts[nCallIdx], filtered, depth+1, maxDepth, nil)
		if nPrep != nil && nPrep.deferLookup {
			prep.nestedInlines[nCallIdx] = nPrep
			prep.nestedSkipLkup[nLookupIdx] = true
		}
	}
}

func isNestedInlineSiteCandidate(cfg *funcCFG, nCallIdx int, nTargets []SpecInlineTarget) bool {
	if nCallIdx < 0 || nCallIdx >= len(cfg.insts) {
		return false
	}

	nLookupIdx := nTargets[0].LookupInstIdx
	if nLookupIdx < 0 || nLookupIdx >= nCallIdx {
		return false
	}

	if int(cfg.insts[nCallIdx].inst.A) > maxInlineArgs {
		return false
	}

	return sameBlockPureBetween(cfg, nLookupIdx, nCallIdx)
}

// checkInlineBodySafety verifies that every instruction in prep.cfg is
// supported by inlineEmitter and enforces the No-Throw-After-Mutation rule.
func checkInlineBodySafety(prep *preparedInline, target *SpecInlineTarget, depth int) bool {
	cfg := prep.cfg
	mutatedEntry := make([]bool, len(cfg.blocks))

	for bIdx, b := range cfg.blocks {
		mutated, ok := checkInlineBlockSafety(prep, b, target, depth, mutatedEntry[bIdx])
		if !ok {
			return false
		}

		if mutated {
			for _, succ := range b.succs {
				mutatedEntry[succ.id] = true
			}
		}
	}

	return true
}

func checkInlineBlockSafety(
	prep *preparedInline,
	b *cfgBlock,
	target *SpecInlineTarget,
	depth int,
	mutated bool,
) (bool, bool) {
	cfg := prep.cfg
	fb := target.CalleeFeedback

	if !mutated && isColdThrowBlock(cfg, b) {
		prep.coldThrowBlocks[b.id] = true

		return false, true
	}

	for i := b.start; i < b.end; i++ {
		if prep.nestedSkipLkup[i] {
			continue
		}

		ci := &cfg.insts[i]

		if nPrep, isNested := prep.nestedInlines[i]; isNested {
			if mutated {
				return false, false
			}

			if nPrep.hasMutation {
				mutated = true
				prep.hasMutation = true
			}

			continue
		}

		ok, nowMutated := checkInlineInst(prep, b, i, ci, fb, target, depth, mutated)
		if !ok {
			return false, false
		}

		if nowMutated {
			mutated = true
			prep.hasMutation = true
		}
	}

	return mutated, true
}

func checkInlineInst(
	prep *preparedInline,
	b *cfgBlock,
	instIdx int,
	ci *cfgInst,
	fb *SpecFeedback,
	target *SpecInlineTarget,
	depth int,
	mutated bool,
) (ok, setsMutated bool) {
	in := ci.inst
	switch in.Op {
	case qjsbc.OpPushI32, qjsbc.OpUndefined, qjsbc.OpNull, qjsbc.OpPushFalse, qjsbc.OpPushTrue,
		qjsbc.OpPushThis, qjsbc.OpGetLoc, qjsbc.OpPutLoc, qjsbc.OpSetLoc,
		qjsbc.OpGetArg, qjsbc.OpPutArg, qjsbc.OpSetArg,
		qjsbc.OpDrop, qjsbc.OpNip, qjsbc.OpDup, qjsbc.OpDup1, qjsbc.OpSwap, qjsbc.OpInsert2,
		qjsbc.OpGoto, qjsbc.OpReturn, qjsbc.OpReturnUndef, qjsbc.OpNop,
		qjsbc.OpIsUndefined, qjsbc.OpIsNull, qjsbc.OpIsUndefinedOrNull:
		return true, false

	case qjsbc.OpPushConst:
		k := prep.cfg.fn.CPool[in.A].Kind

		return k == qjsbc.ConstInt32 || k == qjsbc.ConstFloat64 ||
			k == qjsbc.ConstBool || k == qjsbc.ConstNull || k == qjsbc.ConstUndefined, false

	case qjsbc.OpIfTrue, qjsbc.OpIfFalse, qjsbc.OpLnot,
		qjsbc.OpAdd, qjsbc.OpSub, qjsbc.OpMul, qjsbc.OpDiv, qjsbc.OpMod,
		qjsbc.OpShl, qjsbc.OpSar, qjsbc.OpShr, qjsbc.OpAnd, qjsbc.OpXor, qjsbc.OpOr,
		qjsbc.OpNeg, qjsbc.OpPlus, qjsbc.OpNot, qjsbc.OpInc, qjsbc.OpDec,
		qjsbc.OpPostInc, qjsbc.OpPostDec, qjsbc.OpIncLoc, qjsbc.OpDecLoc, qjsbc.OpAddLoc,
		qjsbc.OpLt, qjsbc.OpLte, qjsbc.OpGt, qjsbc.OpGte,
		qjsbc.OpEq, qjsbc.OpNeq, qjsbc.OpStrictEq, qjsbc.OpStrictNeq,
		qjsbc.OpGetLength, qjsbc.OpGetArrayEl:
		return !mutated, false

	case qjsbc.OpGetField, qjsbc.OpGetField2:
		return checkInlineGetField(prep, b, instIdx, ci, fb, target, mutated), false

	case qjsbc.OpPutField:
		return checkInlinePutField(prep, b, instIdx, ci, fb, target, mutated), true

	case qjsbc.OpGetVar, qjsbc.OpGetVarUndef:
		if mutated || fb == nil || ci.icIndex < 0 {
			return false, false
		}

		f, found := fb.Fields[ci.icIndex]

		return found && f.ShapeID != 0 && f.ShapeID != 0xFFFFFFFF, false

	case qjsbc.OpCallConstructor:
		return checkInlineCallCtor(prep, instIdx, ci, fb, depth, mutated), true

	default:
		return false, false
	}
}

func checkInlineGetField(
	prep *preparedInline,
	b *cfgBlock,
	instIdx int,
	ci *cfgInst,
	fb *SpecFeedback,
	target *SpecInlineTarget,
	mutated bool,
) bool {
	if fb == nil || ci.icIndex < 0 {
		return false
	}

	f, found := fb.Fields[ci.icIndex]
	if !found || f.ShapeID == 0 || f.ShapeID == 0xFFFFFFFF {
		return false
	}

	if !mutated {
		return true
	}

	if f.HolderPtr != 0 {
		return false
	}

	return checkAlreadyGuardedReceiver(prep, b, instIdx-1, f.ShapeID, target)
}

func checkInlinePutField(
	prep *preparedInline,
	b *cfgBlock,
	instIdx int,
	ci *cfgInst,
	fb *SpecFeedback,
	target *SpecInlineTarget,
	mutated bool,
) bool {
	if fb == nil || ci.icIndex < 0 {
		return false
	}

	f, found := fb.Fields[ci.icIndex]
	if !found || f.HolderPtr != 0 || f.ShapeID == 0 || f.ShapeID == 0xFFFFFFFF {
		return false
	}

	objIdx := findPutFieldReceiverInst(prep.cfg, b, instIdx)
	if objIdx >= 0 && bindGuardedPutReceiver(prep, objIdx, f.ShapeID, target) {
		prep.putPreGuarded[instIdx] = true

		return true
	}

	// Before any mutation has happened in the callee, we can guard an arbitrary
	// receiver's object tag and shape_id right before the store and cleanly
	// abort to $inline_abort on mismatch.
	return !mutated
}

func detectInlineThisLoc(cfg *funcCFG) int {
	if len(cfg.blocks) == 0 {
		return -1
	}

	b0 := cfg.blocks[0]
	if b0.end-b0.start < 2 {
		return -1
	}

	if cfg.insts[b0.start].inst.Op != qjsbc.OpPushThis || cfg.insts[b0.start+1].inst.Op != qjsbc.OpPutLoc {
		return -1
	}

	k := int(cfg.insts[b0.start+1].inst.A)
	for i := b0.start + 2; i < len(cfg.insts); i++ {
		if isWriteToLocal(cfg.insts[i].inst, false, k) {
			return -1
		}
	}

	return k
}

func isInlineThisPush(prep *preparedInline, in qjsbc.Inst) bool {
	if in.Op == qjsbc.OpPushThis {
		return true
	}

	return prep.thisLoc >= 0 && in.Op == qjsbc.OpGetLoc && int(in.A) == prep.thisLoc
}

func checkAlreadyGuardedReceiver(
	prep *preparedInline,
	b *cfgBlock,
	recvIdx int,
	wantShape uint32,
	target *SpecInlineTarget,
) bool {
	if recvIdx < b.start {
		return false
	}

	rc := &prep.cfg.insts[recvIdx]
	if isInlineThisPush(prep, rc.inst) &&
		(target.Kind == InlineProtoMethod || target.Kind == InlineOwnMethod) &&
		target.ShapeID == wantShape {
		return true
	}

	if rc.inst.Op == qjsbc.OpGetArg {
		argIdx := int(rc.inst.A)
		if isInlineArgReadOnly(prep.cfg, argIdx) {
			if prev, ok := prep.preGuardArg[argIdx]; !ok || prev == wantShape {
				prep.preGuardArg[argIdx] = wantShape

				return true
			}
		}
	}

	return false
}

func findPutFieldReceiverInst(cfg *funcCFG, b *cfgBlock, putIdx int) int {
	objSlot := cfg.insts[putIdx].depth - 2

	for k := putIdx - 1; k >= b.start; k-- {
		ck := &cfg.insts[k]
		if ck.depth == objSlot && ck.afterDepth == objSlot+1 {
			return k
		}

		if ck.depth < objSlot {
			return -1
		}
	}

	return -1
}

func bindGuardedPutReceiver(prep *preparedInline, objIdx int, wantShape uint32, target *SpecInlineTarget) bool {
	oc := &prep.cfg.insts[objIdx]
	if isInlineThisPush(prep, oc.inst) &&
		(target.Kind == InlineProtoMethod || target.Kind == InlineOwnMethod) &&
		target.ShapeID == wantShape {
		return true
	}

	if oc.inst.Op == qjsbc.OpGetArg {
		argIdx := int(oc.inst.A)
		if isInlineArgReadOnly(prep.cfg, argIdx) {
			if prev, ok := prep.preGuardArg[argIdx]; !ok || prev == wantShape {
				prep.preGuardArg[argIdx] = wantShape

				return true
			}
		}
	}

	return false
}

func isInlineArgReadOnly(cfg *funcCFG, argIdx int) bool {
	for i := range cfg.insts {
		op := cfg.insts[i].inst.Op
		if (op == qjsbc.OpPutArg || op == qjsbc.OpSetArg) && int(cfg.insts[i].inst.A) == argIdx {
			return false
		}
	}

	return true
}

// collectInlinedBCs gathers all unique CalleeBC pointers referenced by prep
// (including nested depth-2 callees) for C aot_inlined marking.
func collectInlinedBCs(inlines map[int]*preparedInline) []uint32 {
	seen := make(map[uint32]bool)

	var out []uint32

	var walk func(p *preparedInline)

	walk = func(p *preparedInline) {
		if len(p.polyArms) > 0 {
			for _, arm := range p.polyArms {
				walk(arm)
			}

			return
		}

		if p.target.CalleeBC != 0 && !seen[p.target.CalleeBC] {
			seen[p.target.CalleeBC] = true
			out = append(out, p.target.CalleeBC)
		}

		for _, bc := range p.ctorBCs {
			if bc != 0 && !seen[bc] {
				seen[bc] = true
				out = append(out, bc)
			}
		}

		for _, n := range p.nestedInlines {
			walk(n)
		}
	}

	for _, p := range inlines {
		walk(p)
	}

	slices.Sort(out)

	return out
}

func (p *preparedInline) maxArgCount() int {
	if len(p.polyArms) == 0 {
		return p.cfg.fn.ArgCount
	}

	n := 0
	for _, arm := range p.polyArms {
		n = max(n, arm.cfg.fn.ArgCount)
	}

	return n
}

func polySharedProtoEpoch(arms []*preparedInline) (uint32, bool) {
	if len(arms) == 0 {
		return 0, false
	}

	ep := arms[0].target.ProtoEpoch
	for _, arm := range arms[1:] {
		if arm.target.ProtoEpoch != ep {
			return 0, false
		}
	}

	return ep, true
}

// emitGuardedInlineCall emits a guarded inline expansion for prep at the
// caller's call instruction ci, falling back cleanly to the normal Tier 1 call
// path (plus deferred lookup if prep.deferLookup) on any guard or slow-path miss.
func (fc *funcCompiler) emitGuardedInlineCall(
	prep *preparedInline,
	funcSlot, thisSlot uint32,
	hasThis bool,
	argc, argStackBase int,
	argSlots []uint32,
	unwindDepth int,
	catches []catchFrame,
) {
	info := fc.activeCallBorrow
	fc.mod.needMemory = true

	// Prepare caller argument / receiver locals into the inline pool (borrowed).
	thisReg := fc.inlinePool.thisReg[0]
	argRegs := fc.inlinePool.args[0]

	fc.emitPushThisBorrowed(thisSlot, hasThis, &info)
	fc.c.localSet(thisReg)

	for i := range prep.maxArgCount() {
		if i < argc {
			if i < maxBorrowedCallArgs && info.argValid[i] {
				fc.c.localGet(info.argSrc[i].localReg)
			} else {
				fc.c.localGet(argSlots[i])
			}
		} else {
			fc.c.u64Const(JSUndefined)
		}

		fc.c.localSet(argRegs[i])
	}

	fc.c.block(tVoid) // $inline_done
	fc.pushFrame(ctrlBlock, -1)

	fc.c.block(tVoid) // $inline_bailout
	fc.pushFrame(ctrlBlock, -1)

	if len(prep.polyArms) >= 2 {
		fc.emitPolyGuardedInlineArms(
			prep, funcSlot, thisSlot, hasThis, argc, argStackBase, argSlots, &info, unwindDepth, catches,
		)
	} else {
		// Monomorphic / global fast path.
		fc.emitInlineTargetGuard(&prep.target, thisReg, funcSlot, prep.deferLookup, &info, fc.inlinePool.thisP[0])
		fc.emitInlinePreGuardArgs(prep, argRegs, 0)

		em := &inlineEmitter{
			fc:      fc,
			prep:    prep,
			depth:   0,
			thisReg: thisReg,
			thisPtr: fc.inlinePool.thisP[0],
			argRegs: argRegs,
			stack:   fc.inlinePool.stack[0],
			vars:    fc.inlinePool.vars[0],
		}
		em.emit(1)

		fc.emitInlineCallerCleanup(funcSlot, thisSlot, hasThis, prep.deferLookup, argc, argStackBase, argSlots, &info)

		if prep.usesCtorCall() {
			fc.emitCheckException(fc.tmpRes, unwindDepth, catches)
		}

		fc.c.br(1) // -> $inline_done
	}

	fc.popFrame()
	fc.c.end() // $inline_bailout

	// Fallback: materialize deferred lookup if skipped, then run normal Tier 1 call.
	if prep.deferLookup {
		fc.emitDeferredInlineLookup(prep, thisSlot, funcSlot, &info, unwindDepth, catches)
	}

	fc.emitCallHelper(funcSlot, thisSlot, hasThis, argc, argStackBase, argSlots, unwindDepth, catches)

	fc.popFrame()
	fc.c.end() // $inline_done
}

func (fc *funcCompiler) emitInlinePreGuardArgs(prep *preparedInline, argRegs []uint32, bailDepth uint32) {
	if len(prep.preGuardArg) == 0 {
		return
	}

	for argIdx := range prep.cfg.fn.ArgCount {
		wantShape, ok := prep.preGuardArg[argIdx]
		if !ok {
			continue
		}

		fc.c.localGet(argRegs[argIdx])
		fc.c.u64Const(ObjectTagThreshold)
		fc.c.op(opI64LtU)
		fc.c.brIf(bailDepth)

		fc.c.localGet(argRegs[argIdx])
		fc.c.op(opI32WrapI64)
		fc.c.mem(opI32Load, 2, fc.abi.OffObjShape)
		fc.c.mem(opI32Load, 2, fc.abi.OffShapeID)
		fc.c.i32Const(int32(wantShape))
		fc.c.op(opI32Ne)
		fc.c.brIf(bailDepth)
	}
}

func (fc *funcCompiler) emitPolyGuardedInlineArms(
	prep *preparedInline,
	funcSlot, thisSlot uint32,
	hasThis bool,
	argc, argStackBase int,
	argSlots []uint32,
	info *borrowedCallInfo,
	unwindDepth int,
	catches []catchFrame,
) {
	thisReg := fc.inlinePool.thisReg[0]
	thisPtr := fc.inlinePool.thisP[0]
	thisSID := fc.inlinePool.thisSID[0]
	argRegs := fc.inlinePool.args[0]

	// Single shared receiver object check + JSObject* + shape_id load for all arms.
	fc.c.localGet(thisReg)
	fc.c.u64Const(ObjectTagThreshold)
	fc.c.op(opI64LtU)
	fc.c.brIf(0) // -> $inline_bailout

	fc.c.localGet(thisReg)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(thisPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjShape)
	fc.c.mem(opI32Load, 2, fc.abi.OffShapeID)
	fc.c.localSet(thisSID)

	sharedEpoch, hasSharedEpoch := polySharedProtoEpoch(prep.polyArms)
	if hasSharedEpoch {
		fc.c.localGet(fc.fnRT)
		fc.c.mem(opI32Load, 2, fc.abi.OffRTProtoEpoch)
		fc.c.i32Const(int32(sharedEpoch))
		fc.c.op(opI32Ne)
		fc.c.brIf(0) // -> $inline_bailout
	}

	for _, arm := range prep.polyArms {
		fc.c.localGet(thisSID)
		fc.c.i32Const(int32(arm.target.ShapeID))
		fc.c.op(opI32Eq)
		fc.c.ifOpen(tVoid)
		fc.pushFrame(ctrlIf, -1)

		// Inside `if`: depth 1 = $inline_bailout, depth 2 = $inline_done.
		fc.emitPolyArmFuncGuard(&arm.target, thisPtr, funcSlot, prep.deferLookup, hasSharedEpoch, 1)
		fc.emitInlinePreGuardArgs(arm, argRegs, 1)

		em := &inlineEmitter{
			fc:      fc,
			prep:    arm,
			depth:   0,
			thisReg: thisReg,
			thisPtr: thisPtr,
			argRegs: argRegs,
			stack:   fc.inlinePool.stack[0],
			vars:    fc.inlinePool.vars[0],
		}
		em.emit(2) // abort jumps past $inline_exit(0) and if(1) -> $inline_bailout(2)

		fc.emitInlineCallerCleanup(funcSlot, thisSlot, hasThis, prep.deferLookup, argc, argStackBase, argSlots, info)

		if arm.hasCtorCall {
			fc.emitCheckException(fc.tmpRes, unwindDepth, catches)
		}

		fc.c.br(2) // -> $inline_done

		fc.popFrame()
		fc.c.end()
	}
}

func (fc *funcCompiler) emitPolyArmFuncGuard(
	target *SpecInlineTarget,
	thisPtrLocal, funcSlot uint32,
	deferLookup, epochAlreadyChecked bool,
	bailDepth uint32,
) {
	if !epochAlreadyChecked {
		fc.c.localGet(fc.fnRT)
		fc.c.mem(opI32Load, 2, fc.abi.OffRTProtoEpoch)
		fc.c.i32Const(int32(target.ProtoEpoch))
		fc.c.op(opI32Ne)
		fc.c.brIf(bailDepth)
	}

	switch {
	case !deferLookup:
		fc.c.localGet(funcSlot)
	case target.Kind == InlineProtoMethod:
		fc.c.i32Const(int32(target.HolderPtr))
		fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
		fc.c.mem(opI64Load, 3, target.SlotOffset+fc.abi.OffPropValue)
	default: // InlineOwnMethod
		fc.c.localGet(thisPtrLocal)
		fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
		fc.c.mem(opI64Load, 3, target.SlotOffset+fc.abi.OffPropValue)
	}

	fc.c.u64Const(target.ExpectedFunc)
	fc.c.op(opI64Ne)
	fc.c.brIf(bailDepth)
}

func (fc *funcCompiler) emitInlineTargetGuard(
	target *SpecInlineTarget,
	thisReg, funcSlot uint32,
	deferLookup bool,
	info *borrowedCallInfo,
	thisPtrLocal uint32,
) {
	switch target.Kind {
	case InlineProtoMethod:
		// Guard: this is JS_TAG_OBJECT, this->shape->shape_id == ShapeID,
		// rt->proto_epoch == ProtoEpoch, *(HolderPtr->prop + SlotOffset) == ExpectedFunc.
		fc.c.localGet(thisReg)
		fc.c.u64Const(ObjectTagThreshold)
		fc.c.op(opI64LtU)
		fc.c.brIf(0)

		fc.c.localGet(thisReg)
		fc.c.op(opI32WrapI64)
		fc.c.localTee(thisPtrLocal)
		fc.c.mem(opI32Load, 2, fc.abi.OffObjShape)
		fc.c.mem(opI32Load, 2, fc.abi.OffShapeID)
		fc.c.i32Const(int32(target.ShapeID))
		fc.c.op(opI32Ne)
		fc.c.brIf(0)

		fc.c.localGet(fc.fnRT)
		fc.c.mem(opI32Load, 2, fc.abi.OffRTProtoEpoch)
		fc.c.i32Const(int32(target.ProtoEpoch))
		fc.c.op(opI32Ne)
		fc.c.brIf(0)

		if deferLookup {
			fc.c.i32Const(int32(target.HolderPtr))
			fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
			fc.c.mem(opI64Load, 3, target.SlotOffset+fc.abi.OffPropValue)
		} else {
			fc.c.localGet(funcSlot)
		}

		fc.c.u64Const(target.ExpectedFunc)
		fc.c.op(opI64Ne)
		fc.c.brIf(0)

	case InlineOwnMethod:
		fc.c.localGet(thisReg)
		fc.c.u64Const(ObjectTagThreshold)
		fc.c.op(opI64LtU)
		fc.c.brIf(0)

		fc.c.localGet(thisReg)
		fc.c.op(opI32WrapI64)
		fc.c.localTee(thisPtrLocal)
		fc.c.mem(opI32Load, 2, fc.abi.OffObjShape)
		fc.c.mem(opI32Load, 2, fc.abi.OffShapeID)
		fc.c.i32Const(int32(target.ShapeID))
		fc.c.op(opI32Ne)
		fc.c.brIf(0)

		fc.c.localGet(fc.fnRT)
		fc.c.mem(opI32Load, 2, fc.abi.OffRTProtoEpoch)
		fc.c.i32Const(int32(target.ProtoEpoch))
		fc.c.op(opI32Ne)
		fc.c.brIf(0)

		if deferLookup {
			fc.c.localGet(thisPtrLocal)
			fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
			fc.c.mem(opI64Load, 3, target.SlotOffset+fc.abi.OffPropValue)
		} else {
			fc.c.localGet(funcSlot)
		}

		fc.c.u64Const(target.ExpectedFunc)
		fc.c.op(opI64Ne)
		fc.c.brIf(0)

	case InlineGlobalFunc:
		fc.c.localGet(fc.fnRT)
		fc.c.mem(opI32Load, 2, fc.abi.OffRTProtoEpoch)
		fc.c.i32Const(int32(target.ProtoEpoch))
		fc.c.op(opI32Ne)
		fc.c.brIf(0)

		switch {
		case deferLookup:
			fc.c.localGet(paramCtx)
			fc.c.mem(opI32Load, 2, fc.abi.OffCtxGlobalVarObj)
			fc.c.localTee(fc.tmpPtr)
			fc.c.mem(opI32Load, 2, fc.abi.OffObjShape)
			fc.c.mem(opI32Load, 2, fc.abi.OffShapeID)
			fc.c.i32Const(int32(target.ShapeID))
			fc.c.op(opI32Ne)
			fc.c.brIf(0)

			if target.HolderPtr == 0 {
				fc.c.localGet(paramCtx)
				fc.c.mem(opI32Load, 2, fc.abi.OffCtxGlobalObj)
				fc.c.localTee(fc.tmpPtr)
				fc.c.mem(opI32Load, 2, fc.abi.OffObjShape)
				fc.c.mem(opI32Load, 2, fc.abi.OffShapeID)
				fc.c.i32Const(int32(target.GlobalObjShape))
				fc.c.op(opI32Ne)
				fc.c.brIf(0)
			}

			fc.c.localGet(fc.tmpPtr)
			fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
			fc.c.mem(opI64Load, 3, target.SlotOffset+fc.abi.OffPropValue)
		case info != nil && info.hasFunc:
			fc.c.localGet(info.funcReg)
		default:
			fc.c.localGet(funcSlot)
		}

		fc.c.u64Const(target.ExpectedFunc)
		fc.c.op(opI64Ne)
		fc.c.brIf(0)
	}
}

func (fc *funcCompiler) emitInlineCallerCleanup(
	funcSlot, thisSlot uint32,
	hasThis, deferLookup bool,
	argc, argStackBase int,
	argSlots []uint32,
	info *borrowedCallInfo,
) {
	if !deferLookup && !info.hasFunc {
		fc.emitFreeKnownRC(funcSlot, 0, false)
	}

	if hasThis {
		if !info.hasThis {
			if fc.inType(argStackBase-2) == vtAny {
				fc.emitFreeIfRC(thisSlot)
			}
		} else if info.thisSrc.isThis && !fc.fn.Strict {
			fc.emitFreeIfRC(thisSlot)
		}
	}

	for i := range argc {
		if (i >= maxBorrowedCallArgs || !info.argValid[i]) && fc.inType(argStackBase+i) == vtAny {
			fc.emitFreeIfRC(argSlots[i])
		}
	}
}

func (fc *funcCompiler) emitDeferredInlineLookup(
	prep *preparedInline,
	thisSlot, funcSlot uint32,
	info *borrowedCallInfo,
	unwindDepth int,
	catches []catchFrame,
) {
	lkCI := &fc.cfg.insts[prep.target.LookupInstIdx]
	savedPC := fc.curPC
	savedUnwind := fc.curUnwindTypes
	fc.curPC = lkCI.inst.PC
	fc.curUnwindTypes = fc.curInTypes

	// Note: caller's argSlots [argStackBase..d) are already evaluated on the
	// stack, so unwindDepth on lookup exception must free all live slots!
	d := fc.cfg.insts[prep.target.CallInstIdx].depth

	switch prep.target.Kind {
	case InlineProtoMethod, InlineOwnMethod:
		fc.emitUpdateCurPC()
		fc.mod.useRT(rtGetFieldIC)

		if info.hasThis {
			if !info.thisSrc.isThis || fc.fn.Strict {
				fc.c.localGet(paramCtx)
				fc.c.localGet(info.thisSrc.localReg)
			} else {
				fc.mod.useRT(rtPushThis)
				fc.c.localGet(paramThisVal)
				fc.c.u64Const(ObjectTagThreshold)
				fc.c.op(opI64LtU)
				fc.c.ifOpen(tVoid)
				fc.pushFrame(ctrlIf, -1)
				fc.c.localGet(paramCtx)
				fc.c.localGet(paramThisVal)
				fc.c.callRT(rtPushThis)
				fc.c.localTee(fc.tmpRes)
				fc.c.localSet(thisSlot)
				fc.emitCheckException(fc.tmpRes, d, catches)
				fc.popFrame()
				fc.c.end()

				fc.c.localGet(paramCtx)
				fc.c.localGet(paramThisVal)
				fc.c.localGet(thisSlot)
				fc.c.localGet(paramThisVal)
				fc.c.u64Const(ObjectTagThreshold)
				fc.c.op(opI64GeU)
				fc.c.op(opSelect)
			}
		} else {
			fc.c.localGet(paramCtx)
			fc.c.localGet(thisSlot)
		}

		fc.emitLoadAtom(lkCI)
		fc.emitICPtr(lkCI)
		fc.c.callRT(rtGetFieldIC)
		fc.c.localTee(fc.tmpRes)
		fc.c.localSet(funcSlot)
		fc.emitCheckException(fc.tmpRes, d, catches)

	case InlineGlobalFunc:
		fc.emitUpdateCurPC()
		fc.mod.useRT(rtGetVarIC)
		fc.c.localGet(paramCtx)
		fc.emitLoadAtom(lkCI)

		if lkCI.inst.Op == qjsbc.OpGetVarUndef {
			fc.c.i32Const(1)
		} else {
			fc.c.i32Const(0)
		}

		fc.emitICPtr(lkCI)
		fc.c.callRT(rtGetVarIC)
		fc.c.localTee(fc.tmpRes)
		fc.c.localSet(funcSlot)
		fc.emitCheckException(fc.tmpRes, d, catches)
	}

	_ = unwindDepth
	fc.curPC = savedPC
	fc.curUnwindTypes = savedUnwind
}

type inlineBorrowKind uint8

const (
	inlineBorrowNone inlineBorrowKind = iota
	inlineBorrowThis
	inlineBorrowArg
)

type inlineBorrowSrc struct {
	kind   inlineBorrowKind
	argIdx int
}

type inlineBorrowPlan struct {
	skipPush map[int]bool
	borrow   map[int]inlineBorrowSrc
}

// inlineEmitter lowers one validated acyclic callee CFG directly into fc.c.
type inlineEmitter struct {
	fc      *funcCompiler
	prep    *preparedInline
	depth   int
	thisReg uint32
	thisPtr uint32
	argRegs []uint32
	stack   []uint32
	vars    []uint32

	curInstIdx int
	curBorrow  inlineBorrowSrc

	// Inline frame nesting: $inline_exit (normal return) and $inline_abort
	// (bailout after freeing any dirty inline stack/var slots).
	frames []ctrlFrame
}

const (
	ctrlInlineExit  ctrlKind = 100
	ctrlInlineAbort ctrlKind = 101
)

func (em *inlineEmitter) pushFrame(kind ctrlKind, block int) {
	em.frames = append(em.frames, ctrlFrame{kind: kind, block: block})
	em.fc.pushFrame(kind, block)
}

func (em *inlineEmitter) popFrame() {
	em.frames = em.frames[:len(em.frames)-1]
	em.fc.popFrame()
}

func (em *inlineEmitter) frameDepth(kind ctrlKind, block int) uint32 {
	for i, fr := range slices.Backward(em.frames) {
		if fr.kind == kind && fr.block == block {
			return uint32(len(em.frames) - 1 - i)
		}
	}

	panic("baseline: missing inline control frame")
}

func (em *inlineEmitter) emit(abortBailDepth uint32) {
	fc := em.fc
	cfg := em.prep.cfg

	// Promote mutated formal arguments from borrowed to owned so OpPutArg /
	// OpSetArg can safely replace them without disturbing caller's copies.
	for i, isMut := range em.prep.mutatedArgs {
		if isMut {
			fc.emitDupIfRC(em.argRegs[i])
		}
	}

	// Initialize inline locals and stack slots to non-RC JSUndefined so
	// bailout cleanup can unconditionally free every slot safely.
	for i := range cfg.fn.VarCount {
		if i == em.prep.thisLoc {
			continue
		}

		fc.c.u64Const(JSUndefined)
		fc.c.localSet(em.vars[i])
	}

	for i := range cfg.maxStack {
		fc.c.u64Const(JSUndefined)
		fc.c.localSet(em.stack[i])
	}

	// Outer block $inline_exit (normal return lands here with result in fc.tmpRes).
	fc.c.block(tVoid)
	em.pushFrame(ctrlInlineExit, -1)

	// Inner block $inline_abort (bailout lands here, frees dirty slots, then brs to caller $inline_bailout).
	fc.c.block(tVoid)
	em.pushFrame(ctrlInlineAbort, -1)

	em.emitTree(0)

	// Implicit fallthrough returns JSUndefined.
	fc.c.u64Const(JSUndefined)
	fc.c.localSet(fc.tmpRes)
	em.emitFreeVars()
	fc.c.br(em.frameDepth(ctrlInlineExit, -1))

	em.popFrame()
	fc.c.end() // $inline_abort

	// Bailout cleanup: free any owned RC values left on inline stack/vars and
	// branch out to caller's $inline_bailout.
	for i := range cfg.maxStack {
		fc.emitFreeIfRC(em.stack[i])
	}

	em.emitFreeVars()
	fc.c.br(abortBailDepth)

	em.popFrame()
	fc.c.end() // $inline_exit
}

func (em *inlineEmitter) emitFreeVars() {
	for i := range em.prep.cfg.fn.VarCount {
		if i == em.prep.thisLoc {
			continue
		}

		em.fc.emitFreeIfRC(em.vars[i])
	}

	for i, isMut := range em.prep.mutatedArgs {
		if isMut {
			em.fc.emitFreeIfRC(em.argRegs[i])
		}
	}
}

func (em *inlineEmitter) emitTree(x int) {
	em.emitNodeWithin(x, em.prep.cfg.blocks[x].mergeKids)
}

func (em *inlineEmitter) emitNodeWithin(x int, ys []int) {
	if len(ys) > 0 {
		y := ys[0]

		em.fc.c.block(tVoid)
		em.pushFrame(ctrlBlock, y)

		em.emitNodeWithin(x, ys[1:])

		em.popFrame()
		em.fc.c.end()

		em.emitTree(y)

		return
	}

	em.emitBlock(em.prep.cfg.blocks[x])
}

func (em *inlineEmitter) emitBlock(b *cfgBlock) {
	if em.prep.coldThrowBlocks[b.id] {
		em.fc.c.br(em.frameDepth(ctrlInlineAbort, -1))

		return
	}

	cfg := em.prep.cfg
	start := b.start

	if b.id == 0 && em.prep.thisLoc >= 0 {
		start += 2 // skip initial `push_this; put_loc thisLoc`
	}

	plan := em.analyzeInlineBorrows(b, start)

	for i := start; i < b.end; i++ {
		if em.prep.nestedSkipLkup[i] || plan.skipPush[i] {
			continue
		}

		ci := &cfg.insts[i]

		if nPrep, ok := em.prep.nestedInlines[i]; ok {
			em.emitNestedInline(ci, nPrep)

			continue
		}

		if i == b.end-1 {
			switch ci.inst.Op {
			case qjsbc.OpGoto:
				em.emitTransfer(b.succs[0])

				return
			case qjsbc.OpIfTrue, qjsbc.OpIfFalse:
				em.emitBranch(b, ci)

				return
			}
		}

		em.curInstIdx = i
		em.curBorrow = plan.borrow[i]
		em.emitInst(ci)
		em.curBorrow = inlineBorrowSrc{}
	}

	if len(b.succs) == 1 {
		last := &cfg.insts[b.end-1]
		if !isTerminatorOp(last.inst.Op) {
			em.emitTransfer(b.succs[0])
		}
	}
}

func (em *inlineEmitter) analyzeInlineBorrows(b *cfgBlock, start int) inlineBorrowPlan {
	var plan inlineBorrowPlan

	cfg := em.prep.cfg
	target := &em.prep.target
	thisIsGuardedObj := target.Kind == InlineProtoMethod || target.Kind == InlineOwnMethod

	for i := start; i < b.end-1; i++ {
		if em.prep.nestedSkipLkup[i] || em.prep.nestedInlines[i] != nil {
			continue
		}

		ci := &cfg.insts[i]

		var src inlineBorrowSrc

		switch {
		case thisIsGuardedObj && isInlineThisPush(em.prep, ci.inst):
			src = inlineBorrowSrc{kind: inlineBorrowThis}
		case ci.inst.Op == qjsbc.OpGetArg && isInlineArgReadOnly(cfg, int(ci.inst.A)):
			src = inlineBorrowSrc{kind: inlineBorrowArg, argIdx: int(ci.inst.A)}
		default:
			continue
		}

		slotD := ci.depth
		em.matchInlineBorrow(b, i, slotD, src, &plan)
	}

	return plan
}

func (p *inlineBorrowPlan) record(start int, src inlineBorrowSrc, consumers ...int) {
	if p.skipPush == nil {
		p.skipPush = make(map[int]bool)
		p.borrow = make(map[int]inlineBorrowSrc)
	}

	p.skipPush[start] = true

	for _, c := range consumers {
		p.borrow[c] = src
	}
}

func (em *inlineEmitter) matchInlineBorrow(
	b *cfgBlock,
	start, slotD int,
	src inlineBorrowSrc,
	plan *inlineBorrowPlan,
) {
	cfg := em.prep.cfg

	for k := start + 1; k < b.end; k++ {
		if em.prep.nestedSkipLkup[k] || em.prep.nestedInlines[k] != nil {
			return
		}

		ck := &cfg.insts[k]

		switch ck.inst.Op {
		case qjsbc.OpGetField, qjsbc.OpGetLength:
			if ck.depth-1 == slotD {
				plan.record(start, src, k)

				return
			}
		case qjsbc.OpPutField, qjsbc.OpGetArrayEl:
			if ck.depth-2 == slotD {
				plan.record(start, src, k)

				return
			}
		case qjsbc.OpGetField2:
			if ck.depth-1 == slotD {
				if putIdx := em.findPairedInlinePutField(b, k, slotD); putIdx >= 0 {
					plan.record(start, src, k, putIdx)
				}

				return
			}
		}

		pop, _, err := opStackDelta(ck.inst, ck.depth, ck.catches)
		if err != nil || ck.depth-pop <= slotD {
			return
		}
	}
}

func (em *inlineEmitter) findPairedInlinePutField(b *cfgBlock, gf2Idx, slotD int) int {
	cfg := em.prep.cfg

	for m := gf2Idx + 1; m < b.end; m++ {
		if em.prep.nestedSkipLkup[m] || em.prep.nestedInlines[m] != nil {
			return -1
		}

		cm := &cfg.insts[m]
		if cm.inst.Op == qjsbc.OpPutField && cm.depth-2 == slotD {
			return m
		}

		pop, _, err := opStackDelta(cm.inst, cm.depth, cm.catches)
		if err != nil || cm.depth-pop <= slotD {
			return -1
		}
	}

	return -1
}

func (em *inlineEmitter) emitTransfer(target *cfgBlock) {
	if target.fwdPreds >= 2 {
		em.fc.c.br(em.frameDepth(ctrlBlock, target.id))

		return
	}

	em.emitTree(target.id)
}

func (em *inlineEmitter) emitBranch(b *cfgBlock, ci *cfgInst) {
	fc := em.fc
	s := em.stack
	condSlot := s[ci.depth-1]

	em.emitToBoolInline(condSlot)
	fc.emitFreeIfRC(condSlot)
	fc.c.u64Const(JSUndefined)
	fc.c.localSet(condSlot)

	if ci.inst.Op == qjsbc.OpIfFalse {
		fc.c.op(opI32Eqz)
	}

	taken := b.succs[0]
	fall := b.succs[1]

	if taken.fwdPreds >= 2 {
		fc.c.brIf(em.frameDepth(ctrlBlock, taken.id))
		em.emitTransfer(fall)

		return
	}

	fc.c.ifOpen(tVoid)
	em.pushFrame(ctrlIf, -1)
	em.emitTransfer(taken)
	em.popFrame()
	fc.c.end()

	em.emitTransfer(fall)
}

func (em *inlineEmitter) emitToBoolInline(valLocal uint32) {
	fc := em.fc

	// int / bool / null / undefined (tag <= 3 -> u64 < 4<<32).
	fc.c.localGet(valLocal)
	fc.c.u64Const(4 << 32)
	fc.c.op(opI64LtU)
	fc.c.ifOpen(tI32)
	fc.c.localGet(valLocal)
	fc.c.op(opI32WrapI64)
	fc.c.i32Const(0)
	fc.c.op(opI32Ne)
	fc.c.elseOp()
	// JS_TAG_OBJECT -> always truthy.
	fc.c.localGet(valLocal)
	fc.c.u64Const(ObjectTagThreshold)
	fc.c.op(opI64GeU)
	fc.c.ifOpen(tI32)
	fc.c.i32Const(1)
	fc.c.elseOp()
	// float64 -> d == d && d != 0.0.
	fc.emitIsFloat64(valLocal)
	fc.c.ifOpen(tI32)
	fc.c.localGet(valLocal)
	fc.c.u64Const(Float64TagAddend << 32)
	fc.c.op(opI64Add)
	fc.c.op(opF64ReinterpretI64)
	fc.c.localTee(fc.tmpF0)
	fc.c.localGet(fc.tmpF0)
	fc.c.op(opF64Eq)
	fc.c.localGet(fc.tmpF0)
	fc.c.f64Const(0)
	fc.c.op(opF64Ne)
	fc.c.op(opI32And)
	fc.c.elseOp()
	// String/symbol/BigInt: bail out to real call (inside 3 nested if blocks).
	fc.c.br(em.frameDepth(ctrlInlineAbort, -1) + 3)
	fc.c.i32Const(0)
	fc.c.end()
	fc.c.end()
	fc.c.end()
}

func (em *inlineEmitter) emitNestedInline(ci *cfgInst, nPrep *preparedInline) {
	fc := em.fc
	s := em.stack
	d := ci.depth
	argc := int(ci.inst.A)
	hasThis := nPrep.target.Kind == InlineProtoMethod || nPrep.target.Kind == InlineOwnMethod

	base := d - argc - 1
	argBase := base + 1

	if hasThis {
		base = d - argc - 2
		argBase = base + 2
	}

	nd := em.depth + 1
	nThisReg := fc.inlinePool.thisReg[nd]
	nArgRegs := fc.inlinePool.args[nd]

	if hasThis {
		fc.c.localGet(s[base])
	} else {
		fc.c.u64Const(JSUndefined)
	}

	fc.c.localSet(nThisReg)

	for i := range nPrep.maxArgCount() {
		if i < argc {
			fc.c.localGet(s[argBase+i])
		} else {
			fc.c.u64Const(JSUndefined)
		}

		fc.c.localSet(nArgRegs[i])
	}

	if len(nPrep.polyArms) >= 2 {
		em.emitNestedPolyArms(nPrep, nd, nThisReg, nArgRegs)
	} else {
		// Monomorphic / global nested call.
		em.emitNestedTargetGuard(&nPrep.target, nThisReg, fc.inlinePool.thisP[nd])
		fc.emitInlinePreGuardArgs(nPrep, nArgRegs, em.frameDepth(ctrlInlineAbort, -1))
		em.emitNestedSubBody(nPrep, nd, nThisReg, fc.inlinePool.thisP[nd], nArgRegs, em.frameDepth(ctrlInlineAbort, -1)+1)
	}

	// Free consumed receiver & argument slots on outer inline stack, place result at s[base].
	for k := base; k < d; k++ {
		fc.emitFreeIfRC(s[k])
		fc.c.u64Const(JSUndefined)
		fc.c.localSet(s[k])
	}

	if ci.inst.Op == qjsbc.OpTailCall || ci.inst.Op == qjsbc.OpTailCallMethod {
		for k := range base {
			fc.emitFreeIfRC(s[k])
			fc.c.u64Const(JSUndefined)
			fc.c.localSet(s[k])
		}

		em.emitFreeVars()
		fc.c.br(em.frameDepth(ctrlInlineExit, -1))

		return
	}

	fc.c.localGet(fc.tmpRes)
	fc.c.localSet(s[base])
}

func (em *inlineEmitter) emitNestedPolyArms(
	nPrep *preparedInline,
	nd int,
	nThisReg uint32,
	nArgRegs []uint32,
) {
	fc := em.fc
	nThisPtr := fc.inlinePool.thisP[nd]
	nThisSID := fc.inlinePool.thisSID[nd]

	fc.c.block(tVoid) // $sub_done
	em.pushFrame(ctrlBlock, -1)

	outerAbort := em.frameDepth(ctrlInlineAbort, -1)

	fc.c.localGet(nThisReg)
	fc.c.u64Const(ObjectTagThreshold)
	fc.c.op(opI64LtU)
	fc.c.brIf(outerAbort)

	fc.c.localGet(nThisReg)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(nThisPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjShape)
	fc.c.mem(opI32Load, 2, fc.abi.OffShapeID)
	fc.c.localSet(nThisSID)

	sharedEpoch, hasSharedEpoch := polySharedProtoEpoch(nPrep.polyArms)
	if hasSharedEpoch {
		fc.c.localGet(fc.fnRT)
		fc.c.mem(opI32Load, 2, fc.abi.OffRTProtoEpoch)
		fc.c.i32Const(int32(sharedEpoch))
		fc.c.op(opI32Ne)
		fc.c.brIf(outerAbort)
	}

	for _, arm := range nPrep.polyArms {
		fc.c.localGet(nThisSID)
		fc.c.i32Const(int32(arm.target.ShapeID))
		fc.c.op(opI32Eq)
		fc.c.ifOpen(tVoid)
		em.pushFrame(ctrlIf, -1)

		armAbort := em.frameDepth(ctrlInlineAbort, -1)
		fc.emitPolyArmFuncGuard(&arm.target, nThisPtr, 0, true, hasSharedEpoch, armAbort)
		fc.emitInlinePreGuardArgs(arm, nArgRegs, armAbort)
		em.emitNestedSubBody(arm, nd, nThisReg, nThisPtr, nArgRegs, armAbort+1)

		fc.c.br(1) // -> $sub_done

		em.popFrame()
		fc.c.end()
	}

	// No arm matched: abort outer inline frame cleanly.
	fc.c.br(outerAbort)

	em.popFrame()
	fc.c.end() // $sub_done
}

func (em *inlineEmitter) emitNestedSubBody(
	arm *preparedInline,
	nd int,
	nThisReg, nThisPtr uint32,
	nArgRegs []uint32,
	outerAbortDepth uint32,
) {
	fc := em.fc

	sub := &inlineEmitter{
		fc:      fc,
		prep:    arm,
		depth:   nd,
		thisReg: nThisReg,
		thisPtr: nThisPtr,
		argRegs: nArgRegs,
		stack:   fc.inlinePool.stack[nd],
		vars:    fc.inlinePool.vars[nd],
	}
	sub.emit(outerAbortDepth)
}

func (em *inlineEmitter) emitNestedTargetGuard(target *SpecInlineTarget, thisReg, thisPtrLocal uint32) {
	fc := em.fc
	abort := em.frameDepth(ctrlInlineAbort, -1)

	switch target.Kind {
	case InlineProtoMethod:
		fc.c.localGet(thisReg)
		fc.c.u64Const(ObjectTagThreshold)
		fc.c.op(opI64LtU)
		fc.c.brIf(abort)

		fc.c.localGet(thisReg)
		fc.c.op(opI32WrapI64)
		fc.c.localTee(thisPtrLocal)
		fc.c.mem(opI32Load, 2, fc.abi.OffObjShape)
		fc.c.mem(opI32Load, 2, fc.abi.OffShapeID)
		fc.c.i32Const(int32(target.ShapeID))
		fc.c.op(opI32Ne)
		fc.c.brIf(abort)

		fc.c.localGet(fc.fnRT)
		fc.c.mem(opI32Load, 2, fc.abi.OffRTProtoEpoch)
		fc.c.i32Const(int32(target.ProtoEpoch))
		fc.c.op(opI32Ne)
		fc.c.brIf(abort)

		fc.c.i32Const(int32(target.HolderPtr))
		fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
		fc.c.mem(opI64Load, 3, target.SlotOffset+fc.abi.OffPropValue)
		fc.c.u64Const(target.ExpectedFunc)
		fc.c.op(opI64Ne)
		fc.c.brIf(abort)

	case InlineOwnMethod:
		fc.c.localGet(thisReg)
		fc.c.u64Const(ObjectTagThreshold)
		fc.c.op(opI64LtU)
		fc.c.brIf(abort)

		fc.c.localGet(thisReg)
		fc.c.op(opI32WrapI64)
		fc.c.localTee(thisPtrLocal)
		fc.c.mem(opI32Load, 2, fc.abi.OffObjShape)
		fc.c.mem(opI32Load, 2, fc.abi.OffShapeID)
		fc.c.i32Const(int32(target.ShapeID))
		fc.c.op(opI32Ne)
		fc.c.brIf(abort)

		fc.c.localGet(fc.fnRT)
		fc.c.mem(opI32Load, 2, fc.abi.OffRTProtoEpoch)
		fc.c.i32Const(int32(target.ProtoEpoch))
		fc.c.op(opI32Ne)
		fc.c.brIf(abort)

		fc.c.localGet(thisPtrLocal)
		fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
		fc.c.mem(opI64Load, 3, target.SlotOffset+fc.abi.OffPropValue)
		fc.c.u64Const(target.ExpectedFunc)
		fc.c.op(opI64Ne)
		fc.c.brIf(abort)

	case InlineGlobalFunc:
		fc.c.localGet(fc.fnRT)
		fc.c.mem(opI32Load, 2, fc.abi.OffRTProtoEpoch)
		fc.c.i32Const(int32(target.ProtoEpoch))
		fc.c.op(opI32Ne)
		fc.c.brIf(abort)

		fc.c.localGet(paramCtx)
		fc.c.mem(opI32Load, 2, fc.abi.OffCtxGlobalVarObj)
		fc.c.localTee(fc.tmpPtr)
		fc.c.mem(opI32Load, 2, fc.abi.OffObjShape)
		fc.c.mem(opI32Load, 2, fc.abi.OffShapeID)
		fc.c.i32Const(int32(target.ShapeID))
		fc.c.op(opI32Ne)
		fc.c.brIf(abort)

		if target.HolderPtr == 0 {
			fc.c.localGet(paramCtx)
			fc.c.mem(opI32Load, 2, fc.abi.OffCtxGlobalObj)
			fc.c.localTee(fc.tmpPtr)
			fc.c.mem(opI32Load, 2, fc.abi.OffObjShape)
			fc.c.mem(opI32Load, 2, fc.abi.OffShapeID)
			fc.c.i32Const(int32(target.GlobalObjShape))
			fc.c.op(opI32Ne)
			fc.c.brIf(abort)
		}

		fc.c.localGet(fc.tmpPtr)
		fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
		fc.c.mem(opI64Load, 3, target.SlotOffset+fc.abi.OffPropValue)
		fc.c.u64Const(target.ExpectedFunc)
		fc.c.op(opI64Ne)
		fc.c.brIf(abort)
	}
}
