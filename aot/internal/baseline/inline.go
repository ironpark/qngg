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
// var, arg, and virtual-object counts actually required across active inline call sites.
type inlineLocalPool struct {
	ready      bool
	stack      [][]uint32 // [depth][slot] i64 slots
	stackF64   [][]uint32 // [depth][slot] unboxed f64 slots
	vars       [][]uint32 // [depth][varIdx] i64 slots
	args       [][]uint32 // [depth][argIdx] i64 slots
	argProp    [][]uint32 // [depth][argIdx] i32 cached JSObject->prop pointer
	thisReg    []uint32   // [depth] i64 borrowed receiver
	thisP      []uint32   // [depth] i32 cached JSObject* of inlined receiver
	thisProp   []uint32   // [depth] i32 cached this->prop pointer
	thisSID    []uint32   // [depth] i32 cached receiver shape_id for polymorphic dispatch
	freshProp  []uint32   // [depth] i32 cached freshObj->prop pointer
	vobjFields [][]uint32 // [vobjID][fieldIdx] i64 virtual object field locals
	vobjLive   []uint32   // [vobjID] i32 live flag (1 = virtual, 0 = materialized/dead)
}

func (fc *funcCompiler) measureInlinePoolCaps() (stackCaps, varCaps, argCaps, vobjFieldCounts []int) {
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

		if d == 0 && p.vobjOut != nil {
			vobjFieldCounts = fc.measureVirtualObjPool(p.vobjOut, vobjFieldCounts, &stackCaps[0])
		}

		for _, n := range p.nestedInlines {
			measure(n, d+1)
		}
	}

	for _, p := range fc.specInlines {
		measure(p, 0)
	}

	return stackCaps, varCaps, argCaps, vobjFieldCounts
}

func (fc *funcCompiler) measureVirtualObjPool(
	v *virtualObjSpec,
	vobjFieldCounts []int,
	stackCap0 *int,
) []int {
	for len(vobjFieldCounts) <= v.id {
		vobjFieldCounts = append(vobjFieldCounts, 0)
	}

	vobjFieldCounts[v.id] = max(vobjFieldCounts[v.id], len(v.prod.template.Fields))

	if v.fusedRet != nil {
		for i := v.fusedRet.startIdx + 1; i <= v.fusedRet.retIdx; i++ {
			ci := &fc.cfg.insts[i]
			*stackCap0 = max(*stackCap0, ci.depth+1, ci.afterDepth+1)
		}
	}

	return vobjFieldCounts
}

func (fc *funcCompiler) ensureInlinePool() {
	if fc.inlinePool.ready {
		return
	}

	stackCaps, varCaps, argCaps, vobjFieldCounts := fc.measureInlinePoolCaps()

	depth := max(len(stackCaps), 1)
	fc.inlinePool = inlineLocalPool{
		ready:      true,
		stack:      make([][]uint32, depth),
		stackF64:   make([][]uint32, depth),
		vars:       make([][]uint32, depth),
		args:       make([][]uint32, depth),
		argProp:    make([][]uint32, depth),
		thisReg:    make([]uint32, depth),
		thisP:      make([]uint32, depth),
		thisProp:   make([]uint32, depth),
		thisSID:    make([]uint32, depth),
		freshProp:  make([]uint32, depth),
		vobjFields: make([][]uint32, len(vobjFieldCounts)),
		vobjLive:   make([]uint32, len(vobjFieldCounts)),
	}

	for d := range depth {
		fc.inlinePool.thisReg[d] = fc.allocLocal(tI64)
		fc.inlinePool.thisP[d] = fc.allocLocal(tI32)
		fc.inlinePool.thisProp[d] = fc.allocLocal(tI32)
		fc.inlinePool.thisSID[d] = fc.allocLocal(tI32)
		fc.inlinePool.freshProp[d] = fc.allocLocal(tI32)

		if d < len(stackCaps) && stackCaps[d] > 0 {
			fc.inlinePool.stack[d] = make([]uint32, stackCaps[d])
			fc.inlinePool.stackF64[d] = make([]uint32, stackCaps[d])

			for i := range stackCaps[d] {
				fc.inlinePool.stack[d][i] = fc.allocLocal(tI64)
				fc.inlinePool.stackF64[d][i] = fc.allocLocal(tF64)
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
			fc.inlinePool.argProp[d] = make([]uint32, argCaps[d])

			for i := range argCaps[d] {
				fc.inlinePool.args[d][i] = fc.allocLocal(tI64)
				fc.inlinePool.argProp[d][i] = fc.allocLocal(tI32)
			}
		}
	}

	for vid, nFields := range vobjFieldCounts {
		fc.inlinePool.vobjLive[vid] = fc.allocLocal(tI32)
		fc.inlinePool.vobjFields[vid] = make([]uint32, nFields)

		for f := range nFields {
			fc.inlinePool.vobjFields[vid][f] = fc.allocLocal(tI64)
		}
	}
}

// preparedInline holds the pre-validated CFG and pre-guard plan for one
// eligible inline call target, or (when polyArms has >=2 elements) a 2-4-way
// polymorphic dispatch site sharing a single receiver shape_id load.
type preparedInline struct {
	target               SpecInlineTarget
	cfg                  *funcCFG
	thisLoc              int            // >=0 if block 0 starts with immutable `push_this; put_loc k`
	deferLookup          bool           // true if lookup (OpGetField2/OpGetVar) can be skipped on fast path
	preGuardArg          map[int]uint32 // argIdx -> required shape_id guarded before any mutation
	putPreGuarded        map[int]bool   // instIdx -> PutField receiver already guarded before mutation
	coldThrowBlocks      map[int]bool   // blockID -> unconditional throw leaf block (emits br $inline_abort)
	mutatedArgs          []bool         // [argIdx] true if OpPutArg/OpSetArg mutates this formal arg
	nestedInlines        map[int]*preparedInline
	intrinsics           map[int]*preparedIntrinsic
	nestedSkipLkup       map[int]bool
	hasMutation          bool
	hasArrayMutIntr      bool
	mutatesOnlyThis      bool // true if callee's only external mutations are PutFields on `this`
	hasCtorCall          bool
	ctorBCs              []uint32
	freshObj             *inlineFreshObjInfo  // private ctor-allocated local mutated before return
	preGuardThisNumSlots []uint32             // `this` own-property slot offsets verified numeric before mutation
	vprod                *virtualProducer     // non-nil if callee returns a fixed-shape ctor object
	vobjOut              *virtualObjSpec      // non-nil when this call site produces a non-escaping virtual object
	vobjCons             *virtualConsumerPlan // non-nil when this call site consumes one or more virtual objects
	polyArms             []*preparedInline    // non-empty (>=2) for polymorphic method dispatch sites
}

// prepareSpecInlines validates every SpecInlineTarget arm in fb against the
// caller's CFG, returning only sites that satisfy strict acyclic, refcount,
// evaluation-order, GC/ABA BC cap, and no-throw-after-mutation soundness rules.
func prepareSpecInlines(cfg *funcCFG, fb *SpecFeedback) (map[int]*preparedInline, map[int]bool) {
	return prepareSpecInlinesWithABI(cfg, fb, nil)
}

func prepareSpecInlinesWithABI(cfg *funcCFG, fb *SpecFeedback, abi *ABI) (map[int]*preparedInline, map[int]bool) {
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

		prep := prepareInlineSite(cfg, callIdx, callCI, targets, 0, maxDepth, usedBCs, abi)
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

	analyzeCallerEscape(cfg, byCall, skipLookup, fb)

	return byCall, skipLookup
}

func prepareMonoInlineSite(
	cfg *funcCFG,
	lookupIdx, callIdx int,
	callCI *cfgInst,
	t *SpecInlineTarget,
	depth, maxDepth int,
	usedBCs map[uint32]bool,
	abi *ABI,
) *preparedInline {
	if !isInlineableCallSiteOp(callCI.inst.Op, t.Kind) {
		return nil
	}

	prep, ok := validateInlineTargetWithABI(t, depth, maxDepth, abi)
	if !ok {
		return nil
	}

	if usedBCs != nil && !tryAdmitInlineBCs(usedBCs, prep) {
		return nil
	}

	if t.Kind != InlineDirectFunc && sameBlockPureBetween(cfg, lookupIdx, callIdx) {
		prep.deferLookup = true
	}

	return prep
}

func prepareInlineSite(
	cfg *funcCFG,
	callIdx int,
	callCI *cfgInst,
	targets []SpecInlineTarget,
	depth, maxDepth int,
	usedBCs map[uint32]bool,
	abi *ABI,
) *preparedInline {
	lookupIdx := targets[0].LookupInstIdx
	if lookupIdx < 0 || lookupIdx >= callIdx {
		return nil
	}

	if len(targets) == 1 {
		return prepareMonoInlineSite(cfg, lookupIdx, callIdx, callCI, &targets[0], depth, maxDepth, usedBCs, abi)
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

		arm, ok := validateInlineTargetWithABI(&t, depth, maxDepth, abi)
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
	case InlineGlobalFunc, InlineDirectFunc:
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

	if fn.VarRefCount != 0 {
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
	return validateInlineTargetWithABI(target, depth, maxDepth, nil)
}

func validateInlineTargetWithABI(target *SpecInlineTarget, depth, maxDepth int, abi *ABI) (*preparedInline, bool) {
	fn := target.Callee
	if !IsInlineEligible(fn) || target.ExpectedFunc == 0 {
		return nil, false
	}

	if len(fn.ClosureVars) > 0 {
		if target.ExpectedFunc < ObjectTagThreshold {
			return nil, false
		}

		if abi != nil && (abi.OffObjFuncVarRefs == 0 || abi.OffVarRefPValue == 0) {
			return nil, false
		}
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
		intrinsics:      make(map[int]*preparedIntrinsic),
		nestedSkipLkup:  make(map[int]bool),
	}

	// Pre-validate nested inline calls if depth allows.
	if depth+1 < maxDepth && target.CalleeFeedback != nil {
		prepareNestedInlines(prep, target.CalleeFeedback, depth, maxDepth, abi)
	}

	// Pre-validate verified C builtin intrinsic calls (Math.*, Array.{push,pop}).
	if target.CalleeFeedback != nil {
		prepareInlineIntrinsics(prep, target.CalleeFeedback, abi)
	}

	// Detect private ctor-allocated local objects (e.g. Color.add / multiply /
	// addScalar) whose own-field mutations do not taint external heap state.
	prep.freshObj = detectInlineFreshObj(prep, target.CalleeFeedback, depth)

	if !checkInlineBodySafety(prep, target, depth) {
		if slots, ok := analyzePostMutSafeNumeric(prep, target); ok {
			prep.preGuardThisNumSlots = slots
			prep.hasMutation = true
			prep.mutatesOnlyThis = true
		} else {
			return nil, false
		}
	} else {
		prep.mutatesOnlyThis = computeMutatesOnlyThis(prep, target)
	}

	hoistBlock0ArgGuards(prep)
	prep.vprod = analyzeVirtualProducer(prep)

	return prep, true
}

func computeMutatesOnlyThis(prep *preparedInline, target *SpecInlineTarget) bool {
	if prep.hasCtorCall || prep.hasArrayMutIntr || (target.Kind != InlineProtoMethod && target.Kind != InlineOwnMethod) {
		return false
	}

	for _, nPrep := range prep.nestedInlines {
		if nPrep.hasMutation && !nPrep.mutatesOnlyThis {
			return false
		}
	}

	cfg := prep.cfg
	for _, b := range cfg.blocks {
		for i := b.start; i < b.end; i++ {
			if cfg.insts[i].inst.Op != qjsbc.OpPutField {
				continue
			}

			objIdx := findPutFieldReceiverInst(cfg, b, i)
			if objIdx < 0 || !isInlineThisPush(prep, cfg.insts[objIdx].inst) {
				return false
			}
		}
	}

	return true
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

func prepareNestedInlines(prep *preparedInline, fb *SpecFeedback, depth, maxDepth int, abi *ABI) {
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

		nPrep := prepareInlineSite(cfg, nCallIdx, &cfg.insts[nCallIdx], filtered, depth+1, maxDepth, nil, abi)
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

			// A nested this-only method call on a private fresh object (e.g.
			// `result.limit()` in Color.addScalar) does not mutate external state.
			if nPrep.hasMutation && (prep.freshObj == nil || !prep.freshObj.nestedCalls[i]) {
				mutated = true
				prep.hasMutation = true
			}

			continue
		}

		if pIntr, isIntr := prep.intrinsics[i]; isIntr {
			if mutated {
				return false, false
			}

			if pIntr.target.Kind.isArrayMut() {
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
		if prep.freshObj != nil {
			if _, isFreshPut := prep.freshObj.putInsts[instIdx]; isFreshPut {
				return true, false
			}
		}

		return checkInlinePutField(prep, b, instIdx, ci, fb, target, mutated), true

	case qjsbc.OpGetVarRef:
		idx := int(in.A)

		return target.ExpectedFunc >= ObjectTagThreshold && idx >= 0 && idx < len(prep.cfg.fn.ClosureVars), false

	case qjsbc.OpGetVarRefCheck:
		idx := int(in.A)

		return !mutated && target.ExpectedFunc >= ObjectTagThreshold && idx >= 0 && idx < len(prep.cfg.fn.ClosureVars), false

	case qjsbc.OpGetVar, qjsbc.OpGetVarUndef, qjsbc.OpInstanceof:
		if mutated || fb == nil || ci.icIndex < 0 {
			return false, false
		}

		f, found := fb.Fields[ci.icIndex]
		if found && f.ShapeID == 0xFFFFFFFF {
			return false, false
		}

		return true, false

	case qjsbc.OpCallConstructor:
		ok := checkInlineCallCtor(prep, instIdx, ci, fb, depth, mutated)
		if ok && prep.freshObj != nil && instIdx == prep.freshObj.ctorInstIdx {
			// Fresh private direct-fill object has zero external side effects;
			// aborting before return frees em.vars[freshObj.locIdx] cleanly.
			return true, false
		}

		return ok, true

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
	if found && f.ShapeID == 0xFFFFFFFF {
		return false
	}

	// Cold-IC uncommon trap: an unexecuted branch's GetField (ShapeID == 0) is
	// allowed before any mutation and lowers to `br $inline_abort`.
	if !found || f.ShapeID == 0 {
		return !mutated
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
		fc.emitMonoGuardedInlineCall(
			prep, thisReg, argRegs, funcSlot, thisSlot, hasThis, argc, argStackBase, argSlots, &info, unwindDepth, catches,
		)
	}

	fc.popFrame()
	fc.c.end() // $inline_bailout

	// Fallback: materialize any live consumed virtual objects, then materialize
	// deferred lookup if skipped, then run normal Tier 1 call.
	if prep.vobjCons != nil {
		fc.emitVirtualConsumerBailMaterialize(prep, thisSlot, hasThis, argc, argSlots, &info, unwindDepth, catches)
	}

	if prep.deferLookup {
		fc.emitDeferredInlineLookup(prep, thisSlot, funcSlot, &info, unwindDepth, catches)
	}

	fc.emitCallHelper(funcSlot, thisSlot, hasThis, argc, argStackBase, argSlots, unwindDepth, catches)

	// For fusedGet (`call().prop`), replay the skipped OpGetField on the real returned object.
	if prep.vobjOut != nil && prep.vobjOut.fusedGet != nil {
		fg := prep.vobjOut.fusedGet
		gfCI := &fc.cfg.insts[fg.getFieldIdx]
		savedIdx := fc.curInstIdx
		savedPC := fc.curPC
		savedIn := fc.curInTypes
		savedOut := fc.curOutTypes
		savedUnwind := fc.curUnwindTypes
		savedBorrow := fc.hasBorrowedObj
		savedCallBorrow := fc.activeCallBorrow
		types := fc.curTypes()

		fc.c.localGet(fc.tmpRes)
		fc.c.localSet(fc.stackSlot[unwindDepth])

		fc.curInstIdx = fg.getFieldIdx
		fc.curPC = gfCI.inst.PC
		fc.curInTypes = types.instIn[fg.getFieldIdx]
		fc.curOutTypes = types.instOut[fg.getFieldIdx]
		fc.curUnwindTypes = fc.curInTypes
		fc.hasBorrowedObj = false
		fc.activeCallBorrow = borrowedCallInfo{}

		fc.emitInst(gfCI)

		fc.c.localGet(fc.stackSlot[unwindDepth])
		fc.c.localSet(fc.tmpRes)

		fc.curInstIdx = savedIdx
		fc.curPC = savedPC
		fc.curInTypes = savedIn
		fc.curOutTypes = savedOut
		fc.curUnwindTypes = savedUnwind
		fc.hasBorrowedObj = savedBorrow
		fc.activeCallBorrow = savedCallBorrow
	}

	fc.popFrame()
	fc.c.end() // $inline_done
}

func (fc *funcCompiler) emitMonoGuardedInlineCall(
	prep *preparedInline,
	thisReg uint32,
	argRegs []uint32,
	funcSlot, thisSlot uint32,
	hasThis bool,
	argc, argStackBase int,
	argSlots []uint32,
	info *borrowedCallInfo,
	unwindDepth int,
	catches []catchFrame,
) {
	// If this call consumes virtual objects, verify all are currently live;
	// if any producer already bailed out (vobjLive == 0 -> real JSObject),
	// branch straight to $inline_bailout (which skips materialization when 0).
	if prep.vobjCons != nil {
		for _, vobj := range prep.vobjCons.allVObjs {
			fc.c.localGet(fc.inlinePool.vobjLive[vobj.id])
			fc.c.op(opI32Eqz)
			fc.c.brIf(0) // -> $inline_bailout
		}
	}

	skipThisShape := prep.vobjCons != nil && prep.vobjCons.thisBind != nil

	// Monomorphic / global fast path.
	fc.emitInlineTargetGuard(
		&prep.target, thisReg, funcSlot, prep.deferLookup, info,
		fc.inlinePool.thisP[0], fc.inlinePool.thisProp[0], skipThisShape,
	)
	fc.emitInlinePreGuardArgs(prep, argRegs, fc.inlinePool.argProp[0], 0)
	fc.emitInlinePreGuardThisNumSlots(prep, fc.inlinePool.thisProp[0], 0)

	em := &inlineEmitter{
		fc:        fc,
		prep:      prep,
		depth:     0,
		thisReg:   thisReg,
		thisPtr:   fc.inlinePool.thisP[0],
		thisProp:  fc.inlinePool.thisProp[0],
		argRegs:   argRegs,
		argProp:   fc.inlinePool.argProp[0],
		freshProp: fc.inlinePool.freshProp[0],
		stack:     fc.inlinePool.stack[0],
		stackF64:  fc.inlinePool.stackF64[0],
		vars:      fc.inlinePool.vars[0],
		vobjOut:   prep.vobjOut,
		vobjCons:  prep.vobjCons,
	}
	em.emit(1)

	// Release consumed virtual objects on their final use.
	if prep.vobjCons != nil {
		if prep.vobjCons.thisBind != nil && prep.vobjCons.thisBind.isLastUse {
			fc.emitFreeVirtualObjFields(prep.vobjCons.thisBind.vobj)
		}

		for _, ab := range prep.vobjCons.argBinds {
			if ab.isLastUse {
				fc.emitFreeVirtualObjFields(ab.vobj)
			}
		}
	}

	if prep.vobjOut != nil {
		fc.emitVirtualProducerCompletion(
			prep, funcSlot, thisSlot, hasThis, argc, argStackBase, argSlots, info,
		)

		return
	}

	fc.emitInlineCallerCleanup(funcSlot, thisSlot, hasThis, prep.deferLookup, argc, argStackBase, argSlots, info)

	if prep.usesCtorCall() {
		fc.emitCheckException(fc.tmpRes, unwindDepth, catches)
	}

	fc.c.br(1) // -> $inline_done
}

func (fc *funcCompiler) emitVirtualProducerCompletion(
	prep *preparedInline,
	funcSlot, thisSlot uint32,
	hasThis bool,
	argc, argStackBase int,
	argSlots []uint32,
	info *borrowedCallInfo,
) {
	vobj := prep.vobjOut

	switch {
	case vobj.fusedRet != nil:
		fc.emitVirtualFusedReturnTail(
			vobj, funcSlot, thisSlot, hasThis, prep.deferLookup,
			argc, argStackBase, argSlots, info, 0,
		)
	case vobj.fusedGet != nil:
		fields := fc.inlinePool.vobjFields[vobj.id]
		fc.c.localGet(fields[vobj.fusedGet.fieldIdx])
		fc.c.localSet(fc.tmpRes)
		fc.emitDupIfRC(fc.tmpRes)
		fc.emitFreeVirtualObjFields(vobj)
		fc.emitInlineCallerCleanup(funcSlot, thisSlot, hasThis, prep.deferLookup, argc, argStackBase, argSlots, info)
		fc.c.br(1) // -> $inline_done
	case vobj.isDeadDrop:
		fc.emitFreeVirtualObjFields(vobj)
		fc.c.u64Const(JSUndefined)
		fc.c.localSet(fc.tmpRes)
		fc.emitInlineCallerCleanup(funcSlot, thisSlot, hasThis, prep.deferLookup, argc, argStackBase, argSlots, info)
		fc.c.br(1) // -> $inline_done
	default:
		fc.c.i32Const(1)
		fc.c.localSet(fc.inlinePool.vobjLive[vobj.id])
		fc.c.u64Const(JSUndefined)
		fc.c.localSet(fc.tmpRes)
		fc.emitInlineCallerCleanup(funcSlot, thisSlot, hasThis, prep.deferLookup, argc, argStackBase, argSlots, info)
		fc.c.br(1) // -> $inline_done
	}
}

func (fc *funcCompiler) emitInlinePreGuardArgs(
	prep *preparedInline,
	argRegs, argProp []uint32,
	bailDepth uint32,
) {
	if len(prep.preGuardArg) == 0 {
		return
	}

	for argIdx := range prep.cfg.fn.ArgCount {
		wantShape, ok := prep.preGuardArg[argIdx]
		if !ok {
			continue
		}

		// Skip heap tag/shape guard when argIdx is backed by a virtual object.
		if prep.vobjCons != nil && prep.vobjCons.argBinds[argIdx] != nil {
			continue
		}

		fc.c.localGet(argRegs[argIdx])
		fc.c.u64Const(ObjectTagThreshold)
		fc.c.op(opI64LtU)
		fc.c.brIf(bailDepth)

		fc.c.localGet(argRegs[argIdx])
		fc.c.op(opI32WrapI64)
		fc.c.localTee(fc.tmpPtr)
		fc.c.mem(opI32Load, 2, fc.abi.OffObjShape)
		fc.c.mem(opI32Load, 2, fc.abi.OffShapeID)
		fc.c.i32Const(int32(wantShape))
		fc.c.op(opI32Ne)
		fc.c.brIf(bailDepth)

		fc.c.localGet(fc.tmpPtr)
		fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
		fc.c.localSet(argProp[argIdx])
	}
}

func (fc *funcCompiler) emitInlinePreGuardThisNumSlots(
	prep *preparedInline,
	thisProp uint32,
	bailDepth uint32,
) {
	if len(prep.preGuardThisNumSlots) == 0 {
		return
	}

	for _, slotOff := range prep.preGuardThisNumSlots {
		fc.c.localGet(thisProp)
		fc.c.mem(opI64Load, 3, slotOff+fc.abi.OffPropValue)
		fc.c.localTee(fc.tmpA)
		fc.c.u64Const(1 << 32)
		fc.c.op(opI64LtU)
		fc.emitIsFloat64(fc.tmpA)
		fc.c.op(opI32Or)
		fc.c.op(opI32Eqz)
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
	thisProp := fc.inlinePool.thisProp[0]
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
		fc.emitInlinePreGuardArgs(arm, argRegs, fc.inlinePool.argProp[0], 1)

		fc.c.localGet(thisPtr)
		fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
		fc.c.localSet(thisProp)
		fc.emitInlinePreGuardThisNumSlots(arm, thisProp, 1)

		em := &inlineEmitter{
			fc:        fc,
			prep:      arm,
			depth:     0,
			thisReg:   thisReg,
			thisPtr:   thisPtr,
			thisProp:  thisProp,
			argRegs:   argRegs,
			argProp:   fc.inlinePool.argProp[0],
			freshProp: fc.inlinePool.freshProp[0],
			stack:     fc.inlinePool.stack[0],
			stackF64:  fc.inlinePool.stackF64[0],
			vars:      fc.inlinePool.vars[0],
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
	thisPtrLocal, thisPropLocal uint32,
	skipThisShape bool,
) {
	switch target.Kind {
	case InlineProtoMethod:
		// Guard: this is JS_TAG_OBJECT, this->shape->shape_id == ShapeID (skipped
		// when receiver is a known-shape virtual object), rt->proto_epoch == ProtoEpoch,
		// *(HolderPtr->prop + SlotOffset) == ExpectedFunc.
		if !skipThisShape {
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
		}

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

		if !skipThisShape {
			fc.c.localGet(thisPtrLocal)
			fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
			fc.c.localSet(thisPropLocal)
		}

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

		fc.c.localGet(thisPtrLocal)
		fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
		fc.c.localSet(thisPropLocal)

		if deferLookup {
			fc.c.localGet(thisPropLocal)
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

	case InlineDirectFunc:
		fc.c.localGet(fc.fnRT)
		fc.c.mem(opI32Load, 2, fc.abi.OffRTProtoEpoch)
		fc.c.i32Const(int32(target.ProtoEpoch))
		fc.c.op(opI32Ne)
		fc.c.brIf(0)

		if info != nil && info.hasFunc {
			fc.c.localGet(info.funcReg)
		} else {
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
	_ = unwindDepth

	fc.emitDeferredLookupByTarget(
		prep.target.Kind, prep.target.LookupInstIdx, prep.target.CallInstIdx,
		thisSlot, funcSlot, info, catches,
	)
}

type inlineBorrowKind uint8

const (
	inlineBorrowNone inlineBorrowKind = iota
	inlineBorrowThis
	inlineBorrowArg
	inlineBorrowFresh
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
	fc        *funcCompiler
	prep      *preparedInline
	depth     int
	thisReg   uint32
	thisPtr   uint32
	thisProp  uint32
	argRegs   []uint32
	argProp   []uint32
	freshProp uint32
	stack     []uint32
	stackF64  []uint32
	vars      []uint32

	vobjOut  *virtualObjSpec
	vobjCons *virtualConsumerPlan

	curBlock      *cfgBlock
	curInstIdx    int
	curBorrow     inlineBorrowSrc
	slotIsF64     []bool
	blockArgShape []uint32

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

func (em *inlineEmitter) ensureSlotBoxed(slot int) {
	if slot < len(em.slotIsF64) && em.slotIsF64[slot] {
		em.fc.emitBoxNumberF64(em.stackF64[slot])
		em.fc.c.localSet(em.stack[slot])
		em.slotIsF64[slot] = false
	}
}

func (em *inlineEmitter) boxAllF64Slots(maxSlot int) {
	n := min(maxSlot, len(em.slotIsF64))
	for k := range n {
		em.ensureSlotBoxed(k)
	}
}

func (em *inlineEmitter) emit(abortBailDepth uint32) {
	fc := em.fc
	cfg := em.prep.cfg

	em.slotIsF64 = make([]bool, cfg.maxStack)
	em.blockArgShape = make([]uint32, cfg.fn.ArgCount)

	// Initialize virtual output fields to JSUndefined so abort cleanup is always safe.
	if em.vobjOut != nil {
		fields := fc.inlinePool.vobjFields[em.vobjOut.id]
		for i := range len(em.vobjOut.prod.template.Fields) {
			fc.c.u64Const(JSUndefined)
			fc.c.localSet(fields[i])
		}

		fc.c.i32Const(0)
		fc.c.localSet(fc.inlinePool.vobjLive[em.vobjOut.id])
	}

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

	// Bailout cleanup: free any owned RC values left on inline stack/vars/vobj and
	// branch out to caller's $inline_bailout.
	for i := range cfg.maxStack {
		fc.emitFreeIfRC(em.stack[i])
	}

	if em.vobjOut != nil {
		fc.emitFreeVirtualObjFields(em.vobjOut)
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

func (em *inlineEmitter) resetBlockArgShapes() {
	for i := range em.blockArgShape {
		em.blockArgShape[i] = 0
	}

	for argIdx, sid := range em.prep.preGuardArg {
		if argIdx >= 0 && argIdx < len(em.blockArgShape) {
			if em.vobjCons != nil && em.vobjCons.argBinds[argIdx] != nil {
				continue
			}

			em.blockArgShape[argIdx] = sid
		}
	}
}

func (em *inlineEmitter) emitBlock(b *cfgBlock) {
	if em.prep.coldThrowBlocks[b.id] {
		em.fc.c.br(em.frameDepth(ctrlInlineAbort, -1))

		return
	}

	em.curBlock = b
	clear(em.slotIsF64)
	em.resetBlockArgShapes()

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

		// When emitting a vprodCtorWithPuts producer in virtual mode, skip
		// `put_loc freshLoc` right after OpCallConstructor since fields live in vobjFields.
		if em.vobjOut != nil && em.vobjOut.prod.kind == vprodCtorWithPuts &&
			i == em.vobjOut.prod.ctorInstIdx+1 && ci.inst.Op == qjsbc.OpPutLoc &&
			int(ci.inst.A) == em.vobjOut.prod.freshLoc {
			continue
		}

		if nPrep, ok := em.prep.nestedInlines[i]; ok {
			em.curInstIdx = i
			em.boxAllF64Slots(ci.depth)
			em.emitNestedInline(ci, nPrep)

			continue
		}

		if pIntr, ok := em.prep.intrinsics[i]; ok {
			em.curInstIdx = i
			em.emitInlineIntrinsic(ci, pIntr)

			continue
		}

		if i == b.end-1 {
			switch ci.inst.Op {
			case qjsbc.OpGoto:
				em.boxAllF64Slots(ci.depth)
				em.emitTransfer(b.succs[0])

				return
			case qjsbc.OpIfTrue, qjsbc.OpIfFalse:
				em.curInstIdx = i
				em.curBorrow = plan.borrow[i]
				em.emitBranch(b, ci)
				em.curBorrow = inlineBorrowSrc{}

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
			em.boxAllF64Slots(last.afterDepth)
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
		if em.prep.nestedSkipLkup[i] || em.prep.nestedInlines[i] != nil || em.prep.intrinsics[i] != nil {
			continue
		}

		ci := &cfg.insts[i]

		var src inlineBorrowSrc

		switch {
		case thisIsGuardedObj && isInlineThisPush(em.prep, ci.inst):
			src = inlineBorrowSrc{kind: inlineBorrowThis}
		case ci.inst.Op == qjsbc.OpGetArg && isInlineArgReadOnly(cfg, int(ci.inst.A)):
			src = inlineBorrowSrc{kind: inlineBorrowArg, argIdx: int(ci.inst.A)}
		case em.prep.freshObj != nil && ci.inst.Op == qjsbc.OpGetLoc && int(ci.inst.A) == em.prep.freshObj.locIdx:
			src = inlineBorrowSrc{kind: inlineBorrowFresh}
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

	// Virtual-object consumers also borrow receiver/arg for truthiness & null checks.
	var vbind *virtualArgBinding

	if em.vobjCons != nil {
		switch src.kind {
		case inlineBorrowThis:
			vbind = em.vobjCons.thisBind
		case inlineBorrowArg:
			vbind = em.vobjCons.argBinds[src.argIdx]
		}
	}

	for k := start + 1; k < b.end; k++ {
		if em.prep.nestedSkipLkup[k] || em.prep.nestedInlines[k] != nil || em.prep.intrinsics[k] != nil {
			return
		}

		ck := &cfg.insts[k]
		if em.matchInlineBorrowAt(b, ck, k, start, slotD, src, vbind, plan) {
			return
		}

		pop, _, err := opStackDelta(ck.inst, ck.depth, ck.catches)
		if err != nil || ck.depth-pop <= slotD {
			return
		}
	}
}

func (em *inlineEmitter) matchInlineBorrowAt(
	b *cfgBlock,
	ck *cfgInst,
	k, start, slotD int,
	src inlineBorrowSrc,
	vbind *virtualArgBinding,
	plan *inlineBorrowPlan,
) bool {
	switch ck.inst.Op {
	case qjsbc.OpGetField, qjsbc.OpGetLength:
		if ck.depth-1 == slotD {
			plan.record(start, src, k)

			return true
		}
	case qjsbc.OpPutField, qjsbc.OpGetArrayEl:
		if ck.depth-2 == slotD {
			plan.record(start, src, k)

			return true
		}
	case qjsbc.OpInstanceof:
		if vbind == nil && ck.depth-2 == slotD {
			plan.record(start, src, k)

			return true
		}
	case qjsbc.OpGetField2:
		if ck.depth-1 == slotD {
			if putIdx := em.findPairedInlinePutField(b, k, slotD); putIdx >= 0 {
				plan.record(start, src, k, putIdx)
			}

			return true
		}
	case qjsbc.OpIfTrue, qjsbc.OpIfFalse, qjsbc.OpLnot:
		if vbind != nil && vbind.truthyInsts[k] && ck.depth-1 == slotD {
			plan.record(start, src, k)

			return true
		}
	case qjsbc.OpIsUndefined, qjsbc.OpIsNull, qjsbc.OpIsUndefinedOrNull:
		if vbind != nil && vbind.isNullInsts[k] && ck.depth-1 == slotD {
			plan.record(start, src, k)

			return true
		}
	}

	return false
}

func (em *inlineEmitter) findPairedInlinePutField(b *cfgBlock, gf2Idx, slotD int) int {
	cfg := em.prep.cfg

	for m := gf2Idx + 1; m < b.end; m++ {
		if em.prep.nestedSkipLkup[m] || em.prep.nestedInlines[m] != nil || em.prep.intrinsics[m] != nil {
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
	condIdx := ci.depth - 1

	// Box any other live f64 slots before branching so target blocks see uniform i64.
	em.boxAllF64Slots(condIdx)

	// Virtual-object truthiness fast path (`if (!w || !v) throw ...`): a JS object is always truthy!
	if em.curBorrow.kind != inlineBorrowNone && em.isVirtualTruthyAt(em.curInstIdx) {
		taken := b.succs[0]
		fall := b.succs[1]

		if ci.inst.Op == qjsbc.OpIfTrue {
			em.emitTransfer(taken)
		} else {
			em.emitTransfer(fall)
		}

		return
	}

	if condIdx < len(em.slotIsF64) && em.slotIsF64[condIdx] {
		em.slotIsF64[condIdx] = false
		fc.c.localGet(em.stackF64[condIdx])
		fc.c.localGet(em.stackF64[condIdx])
		fc.c.op(opF64Eq)
		fc.c.localGet(em.stackF64[condIdx])
		fc.c.f64Const(0)
		fc.c.op(opF64Ne)
		fc.c.op(opI32And)
	} else {
		condSlot := s[condIdx]
		em.emitToBoolInline(condSlot)
		fc.emitFreeIfRC(condSlot)
		fc.c.u64Const(JSUndefined)
		fc.c.localSet(condSlot)
	}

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

func (em *inlineEmitter) isVirtualTruthyAt(instIdx int) bool {
	if em.vobjCons == nil {
		return false
	}

	switch em.curBorrow.kind {
	case inlineBorrowThis:
		return em.vobjCons.thisBind != nil && em.vobjCons.thisBind.truthyInsts[instIdx]
	case inlineBorrowArg:
		ab := em.vobjCons.argBinds[em.curBorrow.argIdx]

		return ab != nil && ab.truthyInsts[instIdx]
	default:
		return false
	}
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
		// Check if nested receiver's shape & prop pointer are already verified by outer frame.
		skipNestedShape := false
		knownProp := uint32(0)
		lkIdx := nPrep.target.LookupInstIdx

		if hasThis && lkIdx > 0 && (nPrep.target.Kind == InlineProtoMethod || nPrep.target.Kind == InlineOwnMethod) {
			prevIn := em.prep.cfg.insts[lkIdx-1].inst
			if (em.prep.target.Kind == InlineProtoMethod || em.prep.target.Kind == InlineOwnMethod) &&
				isInlineThisPush(em.prep, prevIn) && nPrep.target.ShapeID == em.prep.target.ShapeID &&
				(em.vobjCons == nil || em.vobjCons.thisBind == nil) {
				skipNestedShape = true
				knownProp = em.thisProp
				fc.c.localGet(em.thisPtr)
				fc.c.localSet(fc.inlinePool.thisP[nd])
			} else if em.prep.freshObj != nil && em.prep.freshObj.nestedCalls[em.curInstIdx] &&
				nPrep.target.ShapeID == em.prep.freshObj.shapeID {
				skipNestedShape = true
				knownProp = em.freshProp

				fc.c.localGet(nThisReg)
				fc.c.op(opI32WrapI64)
				fc.c.localSet(fc.inlinePool.thisP[nd])
			}
		}

		// Monomorphic / global nested call.
		abortDepth := em.frameDepth(ctrlInlineAbort, -1)
		em.emitNestedTargetGuard(
			&nPrep.target, nThisReg, fc.inlinePool.thisP[nd],
			fc.inlinePool.thisProp[nd], knownProp, skipNestedShape,
		)
		fc.emitInlinePreGuardArgs(nPrep, nArgRegs, fc.inlinePool.argProp[nd], abortDepth)
		fc.emitInlinePreGuardThisNumSlots(nPrep, fc.inlinePool.thisProp[nd], abortDepth)
		em.emitNestedSubBody(
			nPrep, nd, nThisReg, fc.inlinePool.thisP[nd],
			fc.inlinePool.thisProp[nd], nArgRegs, abortDepth+1,
		)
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
	nThisProp := fc.inlinePool.thisProp[nd]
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
		fc.emitInlinePreGuardArgs(arm, nArgRegs, fc.inlinePool.argProp[nd], armAbort)

		fc.c.localGet(nThisPtr)
		fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
		fc.c.localSet(nThisProp)
		fc.emitInlinePreGuardThisNumSlots(arm, nThisProp, armAbort)

		em.emitNestedSubBody(arm, nd, nThisReg, nThisPtr, nThisProp, nArgRegs, armAbort+1)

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
	nThisReg, nThisPtr, nThisProp uint32,
	nArgRegs []uint32,
	outerAbortDepth uint32,
) {
	fc := em.fc

	sub := &inlineEmitter{
		fc:        fc,
		prep:      arm,
		depth:     nd,
		thisReg:   nThisReg,
		thisPtr:   nThisPtr,
		thisProp:  nThisProp,
		argRegs:   nArgRegs,
		argProp:   fc.inlinePool.argProp[nd],
		freshProp: fc.inlinePool.freshProp[nd],
		stack:     fc.inlinePool.stack[nd],
		stackF64:  fc.inlinePool.stackF64[nd],
		vars:      fc.inlinePool.vars[nd],
	}
	sub.emit(outerAbortDepth)
}

func (em *inlineEmitter) emitNestedObjShapeGuard(
	thisReg, thisPtrLocal, shapeID, abort uint32,
) {
	fc := em.fc

	fc.c.localGet(thisReg)
	fc.c.u64Const(ObjectTagThreshold)
	fc.c.op(opI64LtU)
	fc.c.brIf(abort)

	fc.c.localGet(thisReg)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(thisPtrLocal)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjShape)
	fc.c.mem(opI32Load, 2, fc.abi.OffShapeID)
	fc.c.i32Const(int32(shapeID))
	fc.c.op(opI32Ne)
	fc.c.brIf(abort)
}

func (em *inlineEmitter) emitNestedTargetGuard(
	target *SpecInlineTarget,
	thisReg, thisPtrLocal, thisPropLocal, knownProp uint32,
	skipShapeCheck bool,
) {
	fc := em.fc
	abort := em.frameDepth(ctrlInlineAbort, -1)

	switch target.Kind {
	case InlineProtoMethod:
		if !skipShapeCheck {
			em.emitNestedObjShapeGuard(thisReg, thisPtrLocal, target.ShapeID, abort)
		}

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

		if skipShapeCheck {
			fc.c.localGet(knownProp)
			fc.c.localSet(thisPropLocal)
		} else {
			fc.c.localGet(thisPtrLocal)
			fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
			fc.c.localSet(thisPropLocal)
		}

	case InlineOwnMethod:
		if !skipShapeCheck {
			em.emitNestedObjShapeGuard(thisReg, thisPtrLocal, target.ShapeID, abort)
		}

		fc.c.localGet(fc.fnRT)
		fc.c.mem(opI32Load, 2, fc.abi.OffRTProtoEpoch)
		fc.c.i32Const(int32(target.ProtoEpoch))
		fc.c.op(opI32Ne)
		fc.c.brIf(abort)

		if skipShapeCheck {
			fc.c.localGet(knownProp)
			fc.c.localSet(thisPropLocal)
		} else {
			fc.c.localGet(thisPtrLocal)
			fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
			fc.c.localSet(thisPropLocal)
		}

		fc.c.localGet(thisPropLocal)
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
