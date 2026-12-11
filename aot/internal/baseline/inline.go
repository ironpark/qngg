package baseline

import (
	"slices"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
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

	// vobjProto is the prototype (a NaN-boxed object) that each virtual
	// object holds a reference to while it is live, 0 for one that holds
	// none (see heldVirtualProto).
	vobjProto []uint64
	protoTmp  uint32 // i64 scratch holding a vobjProto value for dup/free
}

func (fc *funcCompiler) measureInlinePoolCaps() (
	stackCaps, varCaps, argCaps, vobjFieldCounts []int,
	vobjProto []uint64,
) {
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

			for len(vobjProto) <= p.vobjOut.id {
				vobjProto = append(vobjProto, 0)
			}

			vobjProto[p.vobjOut.id] = heldVirtualProto(p.vobjOut.prod)
		}

		for _, n := range p.nestedInlines {
			measure(n, d+1)
		}
	}

	for _, p := range fc.specInlines {
		measure(p, 0)
	}

	return stackCaps, varCaps, argCaps, vobjFieldCounts, vobjProto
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

	stackCaps, varCaps, argCaps, vobjFieldCounts, vobjProto := fc.measureInlinePoolCaps()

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
		vobjProto:  make([]uint64, len(vobjFieldCounts)),
	}

	copy(fc.inlinePool.vobjProto, vobjProto)

	if slices.ContainsFunc(vobjProto, func(p uint64) bool { return p != 0 }) {
		fc.inlinePool.protoTmp = fc.allocLocal(tI64)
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

func prepareSpecInlinesWithABI(cfg *funcCFG, fb *SpecFeedback, abi *rtabi.ABI) (map[int]*preparedInline, map[int]bool) {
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
	abi *rtabi.ABI,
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
	abi *rtabi.ABI,
) *preparedInline {
	lookupIdx := targets[0].LookupInstIdx
	if targets[0].Kind != InlineDirectFunc && (lookupIdx < 0 || lookupIdx >= callIdx) {
		return nil
	}

	if len(targets) == 1 {
		return prepareMonoInlineSite(cfg, lookupIdx, callIdx, callCI, &targets[0], depth, maxDepth, usedBCs, abi)
	}

	if targets[0].Kind == InlineDirectFunc {
		return preparePolyDirectInlineSite(callCI, targets, depth, maxDepth, usedBCs, abi)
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

func preparePolyDirectInlineSite(
	callCI *cfgInst,
	targets []SpecInlineTarget,
	depth, maxDepth int,
	usedBCs map[uint32]bool,
	abi *rtabi.ABI,
) *preparedInline {
	seenFunc := make(map[uint64]bool, len(targets))
	arms := make([]*preparedInline, 0, min(len(targets), maxPolyInlineArms))

	for i := range targets {
		if len(arms) >= maxPolyInlineArms {
			break
		}

		t := targets[i]
		if t.Kind != InlineDirectFunc ||
			!isInlineableCallSiteOp(callCI.inst.Op, t.Kind) ||
			t.ExpectedFunc < rtabi.ObjectTagThreshold ||
			seenFunc[t.ExpectedFunc] {
			continue
		}

		arm, ok := validateInlineTargetWithABI(&t, depth, maxDepth, abi)
		if !ok {
			continue
		}

		if usedBCs != nil && !tryAdmitInlineBCs(usedBCs, arm) {
			continue
		}

		seenFunc[t.ExpectedFunc] = true

		arms = append(arms, arm)
	}

	if len(arms) == 0 {
		return nil
	}

	if len(arms) == 1 {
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

func validateInlineTargetWithABI(
	target *SpecInlineTarget, depth, maxDepth int, abi *rtabi.ABI,
) (*preparedInline, bool) {
	fn := target.Callee
	if !IsInlineEligible(fn) || target.ExpectedFunc == 0 {
		return nil, false
	}

	if len(fn.ClosureVars) > 0 {
		if target.ExpectedFunc < rtabi.ObjectTagThreshold {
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

	if !checkInlineBodySafety(prep, target, depth, abi) {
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
			if cfg.insts[i].inst.Op == qjsbc.OpPutArrayEl {
				return false
			}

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

func prepareNestedInlines(prep *preparedInline, fb *SpecFeedback, depth, maxDepth int, abi *rtabi.ABI) {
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
func checkInlineBodySafety(prep *preparedInline, target *SpecInlineTarget, depth int, abi *rtabi.ABI) bool {
	cfg := prep.cfg
	mutatedEntry := make([]bool, len(cfg.blocks))

	for bIdx, b := range cfg.blocks {
		mutated, ok := checkInlineBlockSafety(prep, b, target, depth, mutatedEntry[bIdx], abi)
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
	abi *rtabi.ABI,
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

		ok, nowMutated := checkInlineInst(prep, b, i, ci, fb, target, depth, mutated, abi)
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
	abi *rtabi.ABI,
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

	case qjsbc.OpPushConst, qjsbc.OpPushEmptyString, qjsbc.OpPushAtomValue, qjsbc.OpTypeof:
		return checkInlineConstOrTypeof(prep, in, mutated, abi), false

	case qjsbc.OpIfTrue, qjsbc.OpIfFalse, qjsbc.OpLnot,
		qjsbc.OpAdd, qjsbc.OpSub, qjsbc.OpMul, qjsbc.OpDiv, qjsbc.OpMod,
		qjsbc.OpShl, qjsbc.OpSar, qjsbc.OpShr, qjsbc.OpAnd, qjsbc.OpXor, qjsbc.OpOr,
		qjsbc.OpNeg, qjsbc.OpPlus, qjsbc.OpNot, qjsbc.OpInc, qjsbc.OpDec,
		qjsbc.OpPostInc, qjsbc.OpPostDec, qjsbc.OpIncLoc, qjsbc.OpDecLoc, qjsbc.OpAddLoc,
		qjsbc.OpLt, qjsbc.OpLte, qjsbc.OpGt, qjsbc.OpGte,
		qjsbc.OpEq, qjsbc.OpNeq, qjsbc.OpStrictEq, qjsbc.OpStrictNeq,
		qjsbc.OpGetLength, qjsbc.OpGetArrayEl:
		return !mutated, false

	case qjsbc.OpPutArrayEl:
		// An indexed store may only be the callee's first mutation: all of
		// its guards (object tag, int32 key, class, bounds, append capacity)
		// run before the store and abort to the Tier 1 call on a miss.
		return !mutated && (abi == nil || abi.HasFastArrayIntrinsic()), true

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

		return target.ExpectedFunc >= rtabi.ObjectTagThreshold && idx >= 0 && idx < len(prep.cfg.fn.ClosureVars), false

	case qjsbc.OpGetVarRefCheck:
		idx := int(in.A)

		return !mutated && target.ExpectedFunc >= rtabi.ObjectTagThreshold &&
			idx >= 0 && idx < len(prep.cfg.fn.ClosureVars), false

	case qjsbc.OpGetVar, qjsbc.OpGetVarUndef, qjsbc.OpInstanceof:
		return checkInlineGlobalOrInstanceof(ci, fb, mutated), false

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

func checkInlineGlobalOrInstanceof(ci *cfgInst, fb *SpecFeedback, mutated bool) bool {
	if fb == nil || ci.icIndex < 0 {
		return false
	}

	// An unguarded constant (an initialized global lexical const) never
	// aborts, so it may follow a mutation.
	if gc, ok := fb.GlobalConsts[ci.icIndex]; ok && ci.inst.Op != qjsbc.OpInstanceof &&
		gc.CellAddr == 0 && gc.Value < rtabi.RefCountThreshold {
		return true
	}

	if mutated {
		return false
	}

	f, found := fb.Fields[ci.icIndex]

	return !found || f.ShapeID != 0xFFFFFFFF
}

func checkInlineConstOrTypeof(prep *preparedInline, in qjsbc.Inst, mutated bool, abi *rtabi.ABI) bool {
	switch in.Op {
	case qjsbc.OpPushConst:
		k := prep.cfg.fn.CPool[in.A].Kind

		return k == qjsbc.ConstInt32 || k == qjsbc.ConstFloat64 ||
			k == qjsbc.ConstBool || k == qjsbc.ConstNull || k == qjsbc.ConstUndefined
	case qjsbc.OpPushEmptyString:
		return abi == nil || abi.OffRTAtomArray != 0
	case qjsbc.OpPushAtomValue:
		atom := in.Atom

		return atom > 0 && atom < qjsbc.FirstLocalAtom && (abi == nil || abi.OffRTAtomArray != 0)
	case qjsbc.OpTypeof:
		if mutated {
			return false
		}

		return abi == nil || (abi.OffRTAtomArray != 0 && abi.AtomUndefined != 0 && abi.OffObjClassID != 0)
	default:
		return false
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
	for _, arm := range arms {
		// Arms with epoch cells revalidate one by one.
		if arm.target.ProtoEpoch != ep || arm.target.EpochCell != 0 {
			return 0, false
		}
	}

	return ep, true
}
