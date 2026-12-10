package baseline

import (
	"math"
	"math/bits"
	"slices"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

// Loop Versioning (LICM + Guard Hoisting) and Loop-Wide Speculative i32/f64
// Unboxing for reducible natural loops.
//
// For eligible hot natural loops (single header, no catches, no arbitrary JS
// execution / shape mutation / resizing), we emit:
//
//	block $exit_w0 ... {
//	  block $bail_dense {
//	    if !guards_dense { br $bail_dense }
//	    loop $L_fast_dense { ... }
//	    unreachable
//	  }
//	  [block $bail_ta {
//	    if !guards_ta { br $bail_ta }
//	    loop $L_fast_ta { ... }
//	    unreachable
//	  }]
//	  loop $L_fallback { ... }
//	  unreachable
//	}
//	emitStructuredTree(w0) // post-loop code emitted ONCE, never duplicated.

const (
	maxVersionedLoopInsts          = 300
	ctrlLoopMidBail       ctrlKind = 110
)

type loopVerKind uint8

const (
	loopVerNone loopVerKind = iota
	loopVerDense
	loopVerTypedArray
)

type invSourceKind uint8

const (
	invNone   invSourceKind = iota
	invArg                  // non-captured loop-invariant formal arg
	invLoc                  // non-captured loop-invariant local (repAny)
	invThis                 // `this`
	invVarRef               // outer closure var_ref (no PutVarRef/calls in loop)
)

type invSource struct {
	kind invSourceKind
	idx  int
}

type hoistedArray struct {
	src         invSource
	hasGet      bool
	hasPut      bool
	hasLen      bool
	objPtrLocal uint32 // i32: JSObject* (0 if invalidated after cold slow path)
	ptrLocal    uint32 // i32: valuesPtr (dense) or dataPtr (TypedArray)
	cntLocal    uint32 // i32: arrCount / elemCount (0 if invalidated)
	lenLocal    uint32 // i64: boxed JSValue length (Level 1)
	lenI32Local uint32 // i32: unboxed length (specUnbox)
	kindLocal   uint32 // i32: TypedArray kind (cid - ClassUint8CArray)
}

type hoistedObjSite struct {
	instIdx      int
	icIndex      int
	slotOffset   uint32 // constant in Tier 1.5; 0 in Tier 1 (uses slotOffLocal)
	slotOffLocal uint32 // i32 local (Tier 1 dynamic IC entry 0 slot_offset)
	specType     valType
}

type hoistedObj struct {
	src          invSource
	shapeID      uint32 // constant in Tier 1.5; 0 in Tier 1
	objPtrLocal  uint32 // i32: JSObject*
	propPtrLocal uint32 // i32: obj->prop (0 if invalidated)
	sidLocal     uint32 // i32: observed shape_id (Tier 1)
	sites        []hoistedObjSite
}

type hoistedNumSource struct {
	src      invSource
	isI32    bool
	f64Local uint32
	i32Local uint32
}

type promotedVar struct {
	isArg    bool
	isI32    bool // true for lvI32 (repNonRC -> i32); false for lvF64 (repAny/arg -> f64)
	idx      int
	liveIn   bool   // true if read before write (guard isNumber/isInt & sync on exit/bailout)
	f64Local uint32 // unboxed f64 storage inside specUnbox fast loop
	i32Local uint32 // unboxed i32 storage inside specUnbox fast loop
}

type savedMutVar struct {
	isArg     bool
	idx       int
	promoted  int // index into lp.promoted, or -1 if canonical storage
	rep       localRep
	saveLocal uint32 // matches storage type (i32, f64, or i64)
}

type i32OpProof uint8

const (
	i32ProofNone       i32OpProof = 0
	i32ProofNoOvf      i32OpProof = 1 << 0 // result fits in [MinInt32, MaxInt32]
	i32ProofNoNegZero  i32OpProof = 1 << 1 // cannot produce -0 (OpMul / OpNeg)
	i32ProofMulANonNeg i32OpProof = 1 << 2 // OpMul: lhs >= 0, so -0 iff a == 0 && b < 0
	i32ProofMulBNonNeg i32OpProof = 1 << 3 // OpMul: rhs >= 0, so -0 iff b == 0 && a < 0
	i32ProofShrNonNeg  i32OpProof = 1 << 4 // OpShr: result always in [0, MaxInt32]
)

type i32Interval struct {
	valid bool  // false = unknown/bottom; true = guaranteed int32 in [lo, hi]
	lo    int64 // math.MinInt32 <= lo <= hi <= math.MaxInt32
	hi    int64
}

func i32RangeTop() i32Interval {
	return i32Interval{valid: true, lo: math.MinInt32, hi: math.MaxInt32}
}

func i32RangeConst(c int32) i32Interval {
	return i32Interval{valid: true, lo: int64(c), hi: int64(c)}
}

type arrayAliasPair struct {
	a, b int // indices into lp.arrays; guard objPtrLocal !=
}

type objAliasPair struct {
	a, b int // indices into lp.objs; guard objPtrLocal !=
}

type sunkField struct {
	objIdx       int          // index into lp.objs
	atom         qjsbc.AtomID // property atom shared by GetField/GetField2/PutField
	putICIndex   int          // IC index of an OpPutField site (proves own writable data prop)
	shapeID      uint32       // constant in Tier 1.5; 0 in Tier 1
	slotOffset   uint32       // constant in Tier 1.5; 0 in Tier 1
	slotOffLocal uint32       // Tier 1 i32 local loaded from putSite's IC entry 0
	isI32        bool         // true -> promoted to i32Local; false -> f64Local
	i32Local     uint32
	f64Local     uint32
	saveLocal    uint32 // iteration-start snapshot for mid-loop bailout rollback
}

type versionedLoop struct {
	header           int
	bodySet          []bool
	bodyBlocks       []int
	outerDomKids     []int // post-loop blocks w ∉ bodySet with idom[w] ∈ bodySet, descending RPO
	specUnbox        bool
	specI32          bool
	coarsenInt       bool
	wantTAVersion    bool
	hasColdSlow      bool
	hasInlinedCall   bool         // true iff loop contains a pure/loop-free specInline (Level 1 only)
	hasPutField      bool         // true iff loop body contains any OpPutField
	hasPostMutOps    bool         // true iff loop has bailout-free BCE/no-alias ops after an OpPutArrayEl
	hasPostMutPut    bool         // true iff loop has a subsequent OpPutArrayEl after an OpPutArrayEl
	needRefreshLocal uint32       // i32: Level 1 flag set when a vtAny JS_TAG_OBJECT enters ToPrimitive
	intCntLocal      uint32       // i32: register-cached ctx->interrupt_counter for coarsened loop polling
	safeNoOvfLocs    []bool       // per-local: true iff inc_loc/dec_loc after mutBefore cannot overflow i32
	safeBoundNumSrc  []bool       // per-numSource: true iff must guard f64 <= INT32_MAX at loop entry
	bce              *loopBCEPlan // loop-entry range check elimination & countdown pre-extend plan

	arrays      []hoistedArray
	arrayInsts  map[int]int // instIdx -> index in arrays
	propkeyInst map[int]bool

	objs     []hoistedObj
	objInsts map[int]hoistedObjRef // instIdx -> (objIdx, siteIdx)

	sunkFields     []sunkField
	sunkFieldInsts map[int]int // instIdx (GetField/GetField2/PutField) -> index in sunkFields
	objAliasPairs  []objAliasPair

	aliasPairs    []arrayAliasPair
	prescanArrs   []bool       // per lp.arrays index: dense array needs loop-entry numeric pre-scan
	noBailGetInst map[int]bool // per GetArrayEl/GetArrayEl2 instIdx: proven in-bounds & numeric

	numSources    []hoistedNumSource
	numSourceIdx  map[invSource]int // invSource -> index in numSources
	numSourceInst map[int]int       // instIdx -> index in numSources

	promoted       []promotedVar
	promotedLocMap map[int]int // loc idx -> index in promoted
	promotedArgMap map[int]int // arg idx -> index in promoted
	savedMuts      []savedMutVar
	mutBefore      []bool             // per inst: true iff an OpPutArrayEl may precede inst in same iter
	i32Proof       map[int]i32OpProof // per instIdx in specI32 loop: proven overflow/-0/shr-sign flags

	types *funcTypeInfo // loop-local types for specUnbox (nil for Level 1)
}

type hoistedObjRef struct {
	objIdx  int
	siteIdx int
}

// analyzeVersionedLoops discovers eligible natural loops in reducible CFGs,
// collects loop-invariant arrays/TypedArrays/monomorphic objects/VarRefs/args,
// and computes loop-local speculative unboxing plans when sound.
func (fc *funcCompiler) analyzeVersionedLoops() {
	if !fc.cfg.reducible || (!fc.opt.EnableArrayFastPath && !fc.opt.EnableICFastPath) {
		return
	}

	nBlocks := len(fc.cfg.blocks)
	candidates := make([]*versionedLoop, 0)

	for h := range nBlocks {
		if !fc.cfg.blocks[h].header {
			continue
		}

		lp := fc.buildVersionedLoopCandidate(h)
		if lp != nil {
			candidates = append(candidates, lp)
		}
	}

	if len(candidates) == 0 {
		return
	}

	// Prefer innermost eligible loops and avoid nesting two versioned loops
	// so code size never grows exponentially.
	selected := selectNonNestedLoops(candidates)
	if len(selected) == 0 {
		return
	}

	fc.versionedLoops = make(map[int]*versionedLoop, len(selected))
	fc.versionedExit = make([]bool, nBlocks)

	for _, lp := range selected {
		fc.versionedLoops[lp.header] = lp
		if lp.types != nil {
			for s := range fc.cfg.maxStack {
				if lp.types.needI32Slot[s] {
					fc.types.needI32Slot[s] = true
				}

				if lp.types.needF64Slot[s] {
					fc.types.needF64Slot[s] = true
				}
			}
		}
	}
}

func selectNonNestedLoops(candidates []*versionedLoop) []*versionedLoop {
	// Sort by ascending body size so innermost loops win.
	slices.SortFunc(candidates, func(a, b *versionedLoop) int {
		if len(a.bodyBlocks) != len(b.bodyBlocks) {
			return len(a.bodyBlocks) - len(b.bodyBlocks)
		}

		return a.header - b.header
	})

	selected := make([]*versionedLoop, 0, len(candidates))

	for _, c := range candidates {
		overlaps := false

		for _, s := range selected {
			if c.bodySet[s.header] || s.bodySet[c.header] {
				overlaps = true

				break
			}
		}

		if !overlaps {
			selected = append(selected, c)
		}
	}

	return selected
}

func (fc *funcCompiler) buildVersionedLoopCandidate(h int) *versionedLoop {
	bodySet, bodyBlocks := computeNaturalLoop(fc.cfg, h)
	if len(bodyBlocks) == 0 {
		return nil
	}

	instCount := 0
	hasInlinedCall := false

	for _, bID := range bodyBlocks {
		b := fc.cfg.blocks[bID]
		if len(b.catchSuccs) > 0 {
			return nil
		}

		instCount += b.end - b.start
		if instCount > maxVersionedLoopInsts {
			return nil
		}

		for i := b.start; i < b.end; i++ {
			ci := &fc.cfg.insts[i]
			if len(ci.catches) > 0 || !fc.isLoopVerSafeInst(i, ci, bodySet, &hasInlinedCall) {
				return nil
			}
		}
	}

	writtenLoc, writtenArg, tdzLoc := collectLoopMutations(fc.cfg, bodyBlocks)

	lp := &versionedLoop{
		header:         h,
		bodySet:        bodySet,
		bodyBlocks:     bodyBlocks,
		outerDomKids:   computeOuterDomKids(fc.cfg, bodySet),
		hasInlinedCall: hasInlinedCall,
		arrayInsts:     make(map[int]int),
		propkeyInst:    make(map[int]bool),
		objInsts:       make(map[int]hoistedObjRef),
		sunkFieldInsts: make(map[int]int),
		numSourceIdx:   make(map[invSource]int),
		numSourceInst:  make(map[int]int),
		promotedLocMap: make(map[int]int),
		promotedArgMap: make(map[int]int),
	}

	if !fc.collectLoopHoistTargets(lp, writtenLoc, writtenArg) {
		return nil
	}

	if len(lp.arrays) == 0 && len(lp.objs) == 0 {
		return nil
	}

	lp.wantTAVersion = len(lp.arrays) > 0 && fc.opt.EnableArrayFastPath && fc.abi.hasContiguousTypedArrays()
	fc.tryBuildSpecUnbox(lp, writtenLoc, writtenArg, tdzLoc)

	// Store-sinking for OpPutField requires specUnbox; never run Level 1 with OpPutField.
	if lp.hasPutField && !lp.specUnbox {
		return nil
	}

	if !lp.specUnbox {
		lp.hasColdSlow = true
	}

	return lp
}

func isLoopSafePureInline(prep *preparedInline) bool {
	if prep == nil || !prep.deferLookup ||
		prep.hasMutation || prep.hasArrayMutIntr || prep.hasCtorCall ||
		prep.vobjOut != nil || prep.vobjCons != nil {
		return false
	}

	for _, arm := range prep.polyArms {
		if arm.hasMutation || arm.hasArrayMutIntr || arm.hasCtorCall ||
			arm.vobjOut != nil || arm.vobjCons != nil {
			return false
		}
	}

	return true
}

func (fc *funcCompiler) isLoopVerSafeInst(
	instIdx int,
	ci *cfgInst,
	bodySet []bool,
	hasInlinedCall *bool,
) bool {
	if isLoopVerSafeOp(ci.inst.Op) {
		return true
	}

	if fc.spec == nil || len(fc.specInlines) == 0 {
		return false
	}

	switch ci.inst.Op {
	case qjsbc.OpCall, qjsbc.OpCallMethod:
		if prep, ok := fc.specInlines[instIdx]; ok && isLoopSafePureInline(prep) {
			*hasInlinedCall = true

			return true
		}
	case qjsbc.OpGetVar, qjsbc.OpGetVarUndef:
		if fc.skipInlineLookup[instIdx] && fc.isPureInlineLookupInLoop(instIdx, bodySet) {
			return true
		}
	}

	return false
}

func (fc *funcCompiler) isPureInlineLookupInLoop(lookupIdx int, bodySet []bool) bool {
	for callIdx, prep := range fc.specInlines {
		if prep.target.LookupInstIdx != lookupIdx || !isLoopSafePureInline(prep) {
			continue
		}

		// Verify the paired call resides inside the loop body.
		for bID, inLoop := range bodySet {
			if !inLoop {
				continue
			}

			b := fc.cfg.blocks[bID]
			if callIdx >= b.start && callIdx < b.end {
				return true
			}
		}
	}

	return false
}

func computeNaturalLoop(cfg *funcCFG, h int) ([]bool, []int) {
	nBlocks := len(cfg.blocks)
	bodySet := make([]bool, nBlocks)
	bodySet[h] = true

	work := make([]int, 0, 4)

	for _, p := range cfg.blocks[h].preds {
		if p.id >= h && !bodySet[p.id] {
			bodySet[p.id] = true
			work = append(work, p.id)
		}
	}

	for len(work) > 0 {
		u := work[len(work)-1]
		work = work[:len(work)-1]

		for _, p := range cfg.blocks[u].preds {
			if !bodySet[p.id] {
				bodySet[p.id] = true
				work = append(work, p.id)
			}
		}
	}

	bodyBlocks := make([]int, 0, 8)

	for id, in := range bodySet {
		if in {
			bodyBlocks = append(bodyBlocks, id)
		}
	}

	return bodySet, bodyBlocks
}

// computeOuterDomKids returns all blocks w ∉ bodySet whose immediate dominator
// is in bodySet, sorted in descending RPO order.
func computeOuterDomKids(cfg *funcCFG, bodySet []bool) []int {
	var out []int

	for id := range slices.Backward(cfg.blocks) {
		if bodySet[id] {
			continue
		}

		idom := cfg.blocks[id].idom
		if idom >= 0 && bodySet[idom] {
			out = append(out, id)
		}
	}

	return out
}

func isLoopVerSafeOp(op qjsbc.Op) bool {
	if isLoopVerSafeMemOp(op) || isLoopVerSafeStackOrLocalOp(op) {
		return true
	}

	switch op {
	case qjsbc.OpPushI32, qjsbc.OpPushConst, qjsbc.OpPushEmptyString,
		qjsbc.OpUndefined, qjsbc.OpNull, qjsbc.OpPushFalse, qjsbc.OpPushTrue,
		qjsbc.OpPushThis, qjsbc.OpPushBigintI32,
		qjsbc.OpAdd, qjsbc.OpSub, qjsbc.OpMul, qjsbc.OpDiv, qjsbc.OpMod, qjsbc.OpPow,
		qjsbc.OpShl, qjsbc.OpSar, qjsbc.OpShr, qjsbc.OpAnd, qjsbc.OpXor, qjsbc.OpOr,
		qjsbc.OpNeg, qjsbc.OpPlus, qjsbc.OpNot, qjsbc.OpLnot,
		qjsbc.OpInc, qjsbc.OpDec, qjsbc.OpPostInc, qjsbc.OpPostDec,
		qjsbc.OpLt, qjsbc.OpLte, qjsbc.OpGt, qjsbc.OpGte,
		qjsbc.OpEq, qjsbc.OpNeq, qjsbc.OpStrictEq, qjsbc.OpStrictNeq,
		qjsbc.OpTypeof, qjsbc.OpTypeofIsUndefined, qjsbc.OpTypeofIsFunction,
		qjsbc.OpIsUndefined, qjsbc.OpIsNull, qjsbc.OpIsUndefinedOrNull,
		qjsbc.OpGoto, qjsbc.OpIfFalse, qjsbc.OpIfTrue,
		qjsbc.OpReturn, qjsbc.OpReturnUndef, qjsbc.OpNop:
		return true
	default:
		return false
	}
}

func isLoopVerSafeMemOp(op qjsbc.Op) bool {
	switch op {
	case qjsbc.OpGetVarRef,
		qjsbc.OpGetField, qjsbc.OpGetField2, qjsbc.OpPutField, qjsbc.OpGetLength,
		qjsbc.OpGetArrayEl, qjsbc.OpGetArrayEl2, qjsbc.OpPutArrayEl,
		qjsbc.OpToPropkey2:
		return true
	default:
		return false
	}
}

func isLoopVerSafeStackOrLocalOp(op qjsbc.Op) bool {
	switch op {
	case qjsbc.OpDrop, qjsbc.OpNip, qjsbc.OpNip1, qjsbc.OpDup, qjsbc.OpDup1,
		qjsbc.OpDup2, qjsbc.OpDup3, qjsbc.OpInsert2, qjsbc.OpInsert3, qjsbc.OpInsert4,
		qjsbc.OpPerm3, qjsbc.OpPerm4, qjsbc.OpPerm5, qjsbc.OpSwap, qjsbc.OpSwap2,
		qjsbc.OpRot3l, qjsbc.OpRot3r, qjsbc.OpRot4l, qjsbc.OpRot5l,
		qjsbc.OpGetLoc, qjsbc.OpPutLoc, qjsbc.OpSetLoc,
		qjsbc.OpSetLocUninitialized, qjsbc.OpGetLocCheck,
		qjsbc.OpPutLocCheck, qjsbc.OpPutLocCheckInit,
		qjsbc.OpIncLoc, qjsbc.OpDecLoc, qjsbc.OpAddLoc,
		qjsbc.OpGetArg, qjsbc.OpPutArg, qjsbc.OpSetArg:
		return true
	default:
		return false
	}
}

func collectLoopMutations(cfg *funcCFG, bodyBlocks []int) (writtenLoc, writtenArg, uninitLoc []bool) {
	writtenLoc = make([]bool, cfg.fn.VarCount)
	writtenArg = make([]bool, cfg.fn.ArgCount)
	uninitLoc = make([]bool, cfg.fn.VarCount)

	for _, bID := range bodyBlocks {
		b := cfg.blocks[bID]
		for i := b.start; i < b.end; i++ {
			in := cfg.insts[i].inst
			idx := int(in.A)

			switch in.Op {
			case qjsbc.OpPutLoc, qjsbc.OpSetLoc, qjsbc.OpIncLoc, qjsbc.OpDecLoc, qjsbc.OpAddLoc,
				qjsbc.OpPutLocCheck:
				if idx >= 0 && idx < len(writtenLoc) {
					writtenLoc[idx] = true
				}
			case qjsbc.OpSetLocUninitialized, qjsbc.OpPutLocCheckInit:
				if idx >= 0 && idx < len(writtenLoc) {
					writtenLoc[idx] = true
					uninitLoc[idx] = true
				}
			case qjsbc.OpPutArg, qjsbc.OpSetArg:
				if idx >= 0 && idx < len(writtenArg) {
					writtenArg[idx] = true
				}
			}
		}
	}

	return writtenLoc, writtenArg, uninitLoc
}

type slotOrigin struct {
	src      invSource
	loadInst int
}

type sunkFieldKey struct {
	src  invSource
	atom qjsbc.AtomID
}

type sunkFieldSpec struct {
	putICIndex int
	shapeID    uint32
	slotOffset uint32
}

// collectLoopHoistTargets traces intra-block operand origins in bodyBlocks to
// find loop-invariant array receivers, monomorphic own-property objects, and
// store-sunk numeric object fields. Returns false if any OpPutArrayEl or
// OpPutField targets a non-hoisted receiver.
func (fc *funcCompiler) collectLoopHoistTargets(
	lp *versionedLoop,
	writtenLoc, writtenArg []bool,
) bool {
	putFields, ok := fc.collectLoopPutFieldSpecs(lp, writtenLoc, writtenArg)
	if !ok {
		return false
	}

	arrBySrc := make(map[invSource]int)
	objByKey := make(map[objHoistKey]int)
	sunkByKey := make(map[sunkFieldKey]int)
	origins := make([]slotOrigin, fc.cfg.maxStack+4)

	for _, bID := range lp.bodyBlocks {
		b := fc.cfg.blocks[bID]

		clear(origins)

		for i := b.start; i < b.end; i++ {
			ci := &fc.cfg.insts[i]
			if !fc.recordHoistTarget(lp, ci, i, origins, arrBySrc, objByKey, putFields, sunkByKey) {
				return false
			}

			fc.stepSlotOrigins(ci, i, origins, writtenLoc, writtenArg)
		}
	}

	if len(lp.sunkFields) > 0 && len(lp.objs) > 1 {
		lp.objAliasPairs = buildObjAliasPairs(lp)
	}

	return true
}

func (fc *funcCompiler) collectLoopPutFieldSpecs(
	lp *versionedLoop,
	writtenLoc, writtenArg []bool,
) (map[sunkFieldKey]sunkFieldSpec, bool) {
	var specs map[sunkFieldKey]sunkFieldSpec

	origins := make([]slotOrigin, fc.cfg.maxStack+4)

	for _, bID := range lp.bodyBlocks {
		b := fc.cfg.blocks[bID]

		clear(origins)

		for i := b.start; i < b.end; i++ {
			ci := &fc.cfg.insts[i]
			if ci.inst.Op == qjsbc.OpPutField {
				if !fc.recordOnePutFieldSpec(lp, ci, origins[ci.depth-2], &specs) {
					return nil, false
				}
			}

			fc.stepSlotOrigins(ci, i, origins, writtenLoc, writtenArg)
		}
	}

	return specs, true
}

func (fc *funcCompiler) recordOnePutFieldSpec(
	lp *versionedLoop,
	ci *cfgInst,
	orig slotOrigin,
	specs *map[sunkFieldKey]sunkFieldSpec,
) bool {
	lp.hasPutField = true
	if lp.hasInlinedCall || orig.src.kind == invNone || orig.src.kind == invVarRef || ci.icIndex < 0 {
		return false
	}

	var (
		shapeID    uint32
		slotOffset uint32
	)

	if fc.spec != nil {
		fb, ok := fc.spec.Fields[ci.icIndex]
		if !ok || fb.HolderPtr != 0 || fb.ShapeID == 0 || fb.ShapeID == 0xFFFFFFFF {
			return false
		}

		shapeID = fb.ShapeID
		slotOffset = fb.SlotOffset
	} else if !fc.icFastEnabled(ci) {
		return false
	}

	if *specs == nil {
		*specs = make(map[sunkFieldKey]sunkFieldSpec)
	}

	key := sunkFieldKey{src: orig.src, atom: ci.inst.Atom}
	if prev, exists := (*specs)[key]; exists {
		return prev.shapeID == shapeID && prev.slotOffset == slotOffset
	}

	(*specs)[key] = sunkFieldSpec{
		putICIndex: ci.icIndex,
		shapeID:    shapeID,
		slotOffset: slotOffset,
	}

	return true
}

func buildObjAliasPairs(lp *versionedLoop) []objAliasPair {
	var pairs []objAliasPair

	for _, sf := range lp.sunkFields {
		for oIdx := range lp.objs {
			if oIdx == sf.objIdx {
				continue
			}

			a, b := sf.objIdx, oIdx
			if a > b {
				a, b = b, a
			}

			dup := false

			for _, p := range pairs {
				if p.a == a && p.b == b {
					dup = true

					break
				}
			}

			if !dup {
				pairs = append(pairs, objAliasPair{a: a, b: b})
			}
		}
	}

	return pairs
}

type objHoistKey struct {
	src     invSource
	shapeID uint32
}

func (fc *funcCompiler) recordHoistTarget(
	lp *versionedLoop,
	ci *cfgInst,
	instIdx int,
	origins []slotOrigin,
	arrBySrc map[invSource]int,
	objByKey map[objHoistKey]int,
	putFields map[sunkFieldKey]sunkFieldSpec,
	sunkByKey map[sunkFieldKey]int,
) bool {
	in := ci.inst
	d := ci.depth

	switch in.Op {
	case qjsbc.OpGetArrayEl, qjsbc.OpGetArrayEl2:
		if !fc.opt.EnableArrayFastPath {
			return false
		}

		orig := origins[d-2]
		if orig.src.kind == invNone {
			return false
		}

		idx := internHoistedArray(lp, arrBySrc, orig.src)
		lp.arrays[idx].hasGet = true
		lp.arrayInsts[instIdx] = idx
	case qjsbc.OpPutArrayEl:
		if !fc.opt.EnableArrayFastPath {
			return false
		}

		orig := origins[d-3]
		if orig.src.kind == invNone {
			return false
		}

		idx := internHoistedArray(lp, arrBySrc, orig.src)
		lp.arrays[idx].hasPut = true
		lp.arrayInsts[instIdx] = idx
	case qjsbc.OpGetLength:
		if !fc.opt.EnableArrayFastPath {
			return false
		}

		orig := origins[d-1]
		if orig.src.kind == invNone {
			return false
		}

		idx := internHoistedArray(lp, arrBySrc, orig.src)
		lp.arrays[idx].hasLen = true
		lp.arrayInsts[instIdx] = idx
	case qjsbc.OpGetField:
		if spec, isSunk := putFields[sunkFieldKey{src: origins[d-1].src, atom: in.Atom}]; isSunk {
			return fc.recordSunkFieldInst(lp, ci, instIdx, origins[d-1].src, spec, objByKey, sunkByKey)
		}

		if !fc.recordHoistedFieldTarget(lp, ci, instIdx, origins[d-1], objByKey) {
			return false
		}
	case qjsbc.OpGetField2:
		if fc.skipInlineLookup[instIdx] && fc.isPureInlineLookupInLoop(instIdx, lp.bodySet) {
			return true
		}

		if spec, isSunk := putFields[sunkFieldKey{src: origins[d-1].src, atom: in.Atom}]; isSunk {
			return fc.recordSunkFieldInst(lp, ci, instIdx, origins[d-1].src, spec, objByKey, sunkByKey)
		}

		return false
	case qjsbc.OpPutField:
		spec, isSunk := putFields[sunkFieldKey{src: origins[d-2].src, atom: in.Atom}]
		if !isSunk {
			return false
		}

		return fc.recordSunkFieldInst(lp, ci, instIdx, origins[d-2].src, spec, objByKey, sunkByKey)
	case qjsbc.OpToPropkey2:
		if fc.opt.EnableArrayFastPath && origins[d-2].src.kind != invNone {
			lp.propkeyInst[instIdx] = true
		}
	}

	return true
}

func (fc *funcCompiler) recordSunkFieldInst(
	lp *versionedLoop,
	ci *cfgInst,
	instIdx int,
	src invSource,
	spec sunkFieldSpec,
	objByKey map[objHoistKey]int,
	sunkByKey map[sunkFieldKey]int,
) bool {
	if fc.specFieldType != nil && instIdx < len(fc.specFieldType) && fc.specFieldType[instIdx] != vtBot {
		return false
	}

	if fc.spec != nil && ci.icIndex >= 0 {
		if fb, ok := fc.spec.Fields[ci.icIndex]; ok && fb.ShapeID != 0 {
			if fb.HolderPtr != 0 || fb.ShapeID != spec.shapeID || fb.SlotOffset != spec.slotOffset {
				return false
			}
		}
	}

	objKey := objHoistKey{src: src, shapeID: spec.shapeID}

	objIdx, ok := objByKey[objKey]
	if !ok {
		objIdx = len(lp.objs)
		lp.objs = append(lp.objs, hoistedObj{
			src:     src,
			shapeID: spec.shapeID,
		})
		objByKey[objKey] = objIdx
	}

	sfKey := sunkFieldKey{src: src, atom: ci.inst.Atom}

	sfIdx, ok := sunkByKey[sfKey]
	if !ok {
		sfIdx = len(lp.sunkFields)
		lp.sunkFields = append(lp.sunkFields, sunkField{
			objIdx:     objIdx,
			atom:       ci.inst.Atom,
			putICIndex: spec.putICIndex,
			shapeID:    spec.shapeID,
			slotOffset: spec.slotOffset,
		})
		sunkByKey[sfKey] = sfIdx
	}

	lp.sunkFieldInsts[instIdx] = sfIdx

	return true
}

func internHoistedArray(lp *versionedLoop, arrBySrc map[invSource]int, src invSource) int {
	if idx, ok := arrBySrc[src]; ok {
		return idx
	}

	idx := len(lp.arrays)
	lp.arrays = append(lp.arrays, hoistedArray{src: src})
	arrBySrc[src] = idx

	return idx
}

func (fc *funcCompiler) recordHoistedFieldTarget(
	lp *versionedLoop,
	ci *cfgInst,
	instIdx int,
	orig slotOrigin,
	objByKey map[objHoistKey]int,
) bool {
	if orig.src.kind == invNone || orig.src.kind == invVarRef || ci.icIndex < 0 {
		return false
	}

	// Skip sites already handled by pure-prefix speculative unboxing.
	if fc.specFieldType != nil && instIdx < len(fc.specFieldType) && fc.specFieldType[instIdx] != vtBot {
		return false
	}

	var (
		shapeID    uint32
		slotOffset uint32
		specT      valType
	)

	if fc.spec != nil {
		fb, ok := fc.spec.Fields[ci.icIndex]
		if !ok || fb.HolderPtr != 0 || fb.ShapeID == 0 || fb.ShapeID == 0xFFFFFFFF {
			return false
		}

		shapeID = fb.ShapeID
		slotOffset = fb.SlotOffset

		switch fb.ValHint {
		case ValHintInt:
			specT = vtInt32
		case ValHintFloat64, ValHintInt | ValHintFloat64:
			specT = vtNum
		}
	} else if !fc.icFastEnabled(ci) {
		return false
	}

	key := objHoistKey{src: orig.src, shapeID: shapeID}

	objIdx, ok := objByKey[key]
	if !ok {
		objIdx = len(lp.objs)
		lp.objs = append(lp.objs, hoistedObj{
			src:     orig.src,
			shapeID: shapeID,
		})
		objByKey[key] = objIdx
	}

	siteIdx := len(lp.objs[objIdx].sites)
	lp.objs[objIdx].sites = append(lp.objs[objIdx].sites, hoistedObjSite{
		instIdx:    instIdx,
		icIndex:    ci.icIndex,
		slotOffset: slotOffset,
		specType:   specT,
	})
	lp.objInsts[instIdx] = hoistedObjRef{objIdx: objIdx, siteIdx: siteIdx}

	return true
}

func (fc *funcCompiler) stepSlotOrigins(
	ci *cfgInst,
	instIdx int,
	s []slotOrigin,
	writtenLoc, writtenArg []bool,
) {
	in := ci.inst
	d := ci.depth

	switch in.Op {
	case qjsbc.OpGetArg:
		idx := int(in.A)
		if _, isCap := fc.argVarRef[idx]; !isCap && idx >= 0 && idx < len(writtenArg) && !writtenArg[idx] {
			s[d] = slotOrigin{src: invSource{kind: invArg, idx: idx}, loadInst: instIdx}
		} else {
			s[d] = slotOrigin{}
		}
	case qjsbc.OpGetLoc, qjsbc.OpGetLocCheck:
		idx := int(in.A)
		if _, isCap := fc.locVarRef[idx]; !isCap && idx >= 0 && idx < len(writtenLoc) &&
			!writtenLoc[idx] && fc.varRepOf(idx) == repAny {
			s[d] = slotOrigin{src: invSource{kind: invLoc, idx: idx}, loadInst: instIdx}
		} else {
			s[d] = slotOrigin{}
		}
	case qjsbc.OpPushThis:
		s[d] = slotOrigin{src: invSource{kind: invThis}, loadInst: instIdx}
	case qjsbc.OpGetVarRef:
		s[d] = slotOrigin{src: invSource{kind: invVarRef, idx: int(in.A)}, loadInst: instIdx}
	case qjsbc.OpGetArrayEl2, qjsbc.OpToPropkey2:
		// OpGetArrayEl2 and OpToPropkey2 preserve obj at d-2 and update d-1.
		s[d-1] = slotOrigin{}
	case qjsbc.OpGetField2:
		// OpGetField2 preserves obj at d-1 and pushes field value at d.
		s[d] = slotOrigin{}
	default:
		if !stepStackPermOrigin(in.Op, d, s) {
			pop, _, _ := opStackDelta(in, d, ci.catches)
			base := d - pop

			for k := base; k < ci.afterDepth; k++ {
				s[k] = slotOrigin{}
			}
		}
	}

	for k := ci.afterDepth; k < len(s); k++ {
		s[k] = slotOrigin{}
	}
}

func stepStackPerm[T any](op qjsbc.Op, d int, s []T) bool {
	switch op {
	case qjsbc.OpDrop:
		return true
	case qjsbc.OpNip:
		s[d-2] = s[d-1]

		return true
	case qjsbc.OpNip1:
		s[d-3] = s[d-2]
		s[d-2] = s[d-1]

		return true
	case qjsbc.OpDup:
		s[d] = s[d-1]

		return true
	case qjsbc.OpDup1:
		s[d] = s[d-1]
		s[d-1] = s[d-2]

		return true
	case qjsbc.OpDup2:
		s[d] = s[d-2]
		s[d+1] = s[d-1]

		return true
	case qjsbc.OpDup3:
		s[d] = s[d-3]
		s[d+1] = s[d-2]
		s[d+2] = s[d-1]

		return true
	case qjsbc.OpInsert2:
		s[d] = s[d-1]
		s[d-1] = s[d-2]
		s[d-2] = s[d]

		return true
	case qjsbc.OpInsert3:
		s[d] = s[d-1]
		s[d-1] = s[d-2]
		s[d-2] = s[d-3]
		s[d-3] = s[d]

		return true
	case qjsbc.OpInsert4:
		s[d] = s[d-1]
		s[d-1] = s[d-2]
		s[d-2] = s[d-3]
		s[d-3] = s[d-4]
		s[d-4] = s[d]

		return true
	case qjsbc.OpSwap:
		s[d-2], s[d-1] = s[d-1], s[d-2]

		return true
	case qjsbc.OpSwap2:
		s[d-4], s[d-3], s[d-2], s[d-1] = s[d-2], s[d-1], s[d-4], s[d-3]

		return true
	case qjsbc.OpPerm3:
		s[d-3], s[d-2] = s[d-2], s[d-3]

		return true
	case qjsbc.OpPerm4:
		t := s[d-2]
		s[d-2], s[d-3], s[d-4] = s[d-3], s[d-4], t

		return true
	case qjsbc.OpPerm5:
		t := s[d-2]
		s[d-2], s[d-3], s[d-4], s[d-5] = s[d-3], s[d-4], s[d-5], t

		return true
	case qjsbc.OpRot3l:
		t := s[d-3]
		s[d-3], s[d-2], s[d-1] = s[d-2], s[d-1], t

		return true
	case qjsbc.OpRot3r:
		t := s[d-1]
		s[d-1], s[d-2], s[d-3] = s[d-2], s[d-3], t

		return true
	case qjsbc.OpRot4l:
		t := s[d-4]
		s[d-4], s[d-3], s[d-2], s[d-1] = s[d-3], s[d-2], s[d-1], t

		return true
	case qjsbc.OpRot5l:
		t := s[d-5]
		s[d-5], s[d-4], s[d-3], s[d-2], s[d-1] = s[d-4], s[d-3], s[d-2], s[d-1], t

		return true
	default:
		return false
	}
}

func stepStackPermOrigin(op qjsbc.Op, d int, s []slotOrigin) bool {
	return stepStackPerm(op, d, s)
}

// tryBuildSpecUnbox analyzes whether lp qualifies for loop-wide speculative
// i32/f64 unboxing with iteration-start rollback bailout to the fallback loop.
func (fc *funcCompiler) tryBuildSpecUnbox(
	lp *versionedLoop,
	writtenLoc, writtenArg, tdzLoc []bool,
) {
	if fc.cfg.blocks[lp.header].entryDepth != 0 || lp.hasInlinedCall {
		return
	}

	if fc.hasCapturedMutation(writtenLoc, writtenArg) {
		return
	}

	mutBefore, hasPostMutGuard := analyzeLoopMutation(fc.cfg, lp)
	if hasPostMutGuard {
		if _, _, ok := fc.matchSimple2BlockLoop(lp); !ok {
			return
		}
	}

	lp.mutBefore = mutBefore
	fc.collectLoopNumSources(lp, writtenLoc, writtenArg, tdzLoc)

	liveInLoc, liveInArg := computeLoopLiveIn(fc.cfg, lp)
	readOutside := fc.collectLocalsReadOutside(lp)
	lp.safeNoOvfLocs, lp.safeBoundNumSrc = fc.detectSafeNoOvfStepLocs(lp)

	if fc.shouldTrySpecI32(lp, writtenLoc) {
		if fc.tryCommitSpecUnboxWithPostMut(
			lp, true, hasPostMutGuard, writtenLoc, writtenArg, tdzLoc, liveInLoc, liveInArg, readOutside,
		) {
			return
		}
	}

	fc.tryCommitSpecUnboxWithPostMut(
		lp, false, hasPostMutGuard, writtenLoc, writtenArg, tdzLoc, liveInLoc, liveInArg, readOutside,
	)
}

func (fc *funcCompiler) tryCommitSpecUnboxWithPostMut(
	lp *versionedLoop,
	tryI32, hasPostMutGuard bool,
	writtenLoc, writtenArg, tdzLoc, liveInLoc, liveInArg, readOutside []bool,
) bool {
	if !fc.tryCommitSpecUnbox(
		lp, tryI32, hasPostMutGuard, writtenLoc, writtenArg, tdzLoc, liveInLoc, liveInArg, readOutside,
	) {
		return false
	}

	lp.bce = fc.analyzeLoopBCE(lp)
	if tryI32 {
		fc.analyzeLoopI32Ranges(lp)
	}

	if hasPostMutGuard && !fc.verifyAndBuildPostMutPlan(lp) {
		resetLoopSpecUnbox(lp)

		return false
	}

	return true
}

func resetLoopSpecUnbox(lp *versionedLoop) {
	lp.specUnbox = false
	lp.specI32 = false
	lp.coarsenInt = false
	lp.hasPostMutOps = false
	lp.hasPostMutPut = false
	lp.types = nil
	lp.bce = nil
	lp.i32Proof = nil
	lp.promoted = nil
	clear(lp.promotedLocMap)
	clear(lp.promotedArgMap)
	lp.savedMuts = nil
	lp.aliasPairs = nil
	lp.prescanArrs = nil
	lp.noBailGetInst = nil

	for i := range lp.numSources {
		lp.numSources[i].isI32 = false
	}

	for i := range lp.sunkFields {
		lp.sunkFields[i].isI32 = false
	}
}

func (fc *funcCompiler) shouldTrySpecI32(lp *versionedLoop, writtenLoc []bool) bool {
	for i := range lp.objs {
		for j := range lp.objs[i].sites {
			if lp.objs[i].sites[j].specType == vtNum {
				return false
			}
		}
	}

	hasBitOp := false

	for _, bID := range lp.bodyBlocks {
		b := fc.cfg.blocks[bID]
		for i := b.start; i < b.end; i++ {
			in := fc.cfg.insts[i].inst
			switch in.Op {
			case qjsbc.OpAnd, qjsbc.OpOr, qjsbc.OpXor, qjsbc.OpShl, qjsbc.OpSar, qjsbc.OpShr, qjsbc.OpNot:
				hasBitOp = true
			case qjsbc.OpDiv, qjsbc.OpMod, qjsbc.OpPow:
				return false
			case qjsbc.OpPushConst:
				if fc.fn.CPool[in.A].Kind != qjsbc.ConstInt32 {
					return false
				}
			case qjsbc.OpGetLoc, qjsbc.OpGetLocCheck:
				idx := int(in.A)
				if idx >= 0 && idx < fc.fn.VarCount && !writtenLoc[idx] && fc.varRepOf(idx) == repF64 {
					return false
				}
			}
		}
	}

	return hasBitOp
}

// detectSafeNoOvfStepLocs finds loop-counter locals in simple 2-block loops
// whose single trailing OpIncLoc / OpDecLoc cannot overflow int32 because of
// the header's loop-entry guard (e.g. `i >= 0` before `--i`, or `i < a.length`
// / `i < const` / `i < numSource` before `++i`).
func (fc *funcCompiler) detectSafeNoOvfStepLocs(lp *versionedLoop) (safeLoc, safeNumSrc []bool) {
	safeLoc = make([]bool, fc.fn.VarCount)
	safeNumSrc = make([]bool, len(lp.numSources))

	hBlk, _, ok := fc.matchSimple2BlockLoop(lp)
	if !ok || hBlk.end-hBlk.start < 4 {
		return safeLoc, safeNumSrc
	}

	brCI := &fc.cfg.insts[hBlk.end-1]
	if brCI.inst.Op != qjsbc.OpIfFalse || lp.bodySet[hBlk.succs[0].id] {
		return safeLoc, safeNumSrc
	}

	incCount, decCount, otherWrite := fc.countLoopLocSteps(lp)
	fc.markSafeStepHeaderLoc(lp, hBlk, incCount, decCount, otherWrite, safeLoc, safeNumSrc)

	return safeLoc, safeNumSrc
}

func (fc *funcCompiler) countLoopLocSteps(lp *versionedLoop) (incCount, decCount []int, otherWrite []bool) {
	incCount = make([]int, fc.fn.VarCount)
	decCount = make([]int, fc.fn.VarCount)
	otherWrite = make([]bool, fc.fn.VarCount)

	for _, bID := range lp.bodyBlocks {
		b := fc.cfg.blocks[bID]
		for i := b.start; i < b.end; i++ {
			in := fc.cfg.insts[i].inst
			idx := int(in.A)

			if idx < 0 || idx >= fc.fn.VarCount {
				continue
			}

			switch in.Op {
			case qjsbc.OpIncLoc:
				incCount[idx]++
			case qjsbc.OpDecLoc:
				decCount[idx]++
			case qjsbc.OpPutLoc, qjsbc.OpSetLoc, qjsbc.OpPutLocCheck,
				qjsbc.OpPutLocCheckInit, qjsbc.OpSetLocUninitialized, qjsbc.OpAddLoc:
				otherWrite[idx] = true
			}
		}
	}

	return incCount, decCount, otherWrite
}

func (fc *funcCompiler) markSafeStepHeaderLoc(
	lp *versionedLoop,
	hBlk *cfgBlock,
	incCount, decCount []int,
	otherWrite, safeLoc, safeNumSrc []bool,
) {
	cmpOp := fc.cfg.insts[hBlk.end-2].inst.Op
	i0 := fc.cfg.insts[hBlk.start].inst

	if i0.Op != qjsbc.OpGetLoc {
		return
	}

	idx := int(i0.A)
	if idx < 0 || idx >= fc.fn.VarCount || otherWrite[idx] {
		return
	}

	switch hBlk.end - hBlk.start {
	case 4:
		i1 := fc.cfg.insts[hBlk.start+1].inst
		if (cmpOp == qjsbc.OpGte || cmpOp == qjsbc.OpGt) &&
			decCount[idx] == 1 && incCount[idx] == 0 &&
			i1.Op == qjsbc.OpPushI32 && i1.A >= -0x7fffffff {
			safeLoc[idx] = true
		}

		if cmpOp == qjsbc.OpLt && incCount[idx] == 1 && decCount[idx] == 0 {
			if i1.Op == qjsbc.OpPushI32 {
				safeLoc[idx] = true
			} else if nsIdx, ok := lp.numSourceInst[hBlk.start+1]; ok {
				safeLoc[idx] = true
				safeNumSrc[nsIdx] = true
			}
		}
	case 5:
		i2 := fc.cfg.insts[hBlk.start+2].inst
		if cmpOp == qjsbc.OpLt && i2.Op == qjsbc.OpGetLength && incCount[idx] == 1 && decCount[idx] == 0 {
			if _, ok := lp.arrayInsts[hBlk.start+2]; ok {
				safeLoc[idx] = true
			}
		}
	}
}

// matchSimple2BlockLoop returns (header, body, true) iff lp consists of exactly
// two blocks: header branching out on taken (succs[0]) / into body (succs[1]),
// and body unconditionally jumping back to header.
func (fc *funcCompiler) matchSimple2BlockLoop(lp *versionedLoop) (hBlk, bBlk *cfgBlock, ok bool) {
	if len(lp.bodyBlocks) != 2 {
		return nil, nil, false
	}

	hBlk = fc.cfg.blocks[lp.header]
	if len(hBlk.succs) != 2 || lp.bodySet[hBlk.succs[0].id] || !lp.bodySet[hBlk.succs[1].id] {
		return nil, nil, false
	}

	if hBlk.succs[1].id == lp.header {
		return nil, nil, false
	}

	bBlk = fc.cfg.blocks[hBlk.succs[1].id]
	if len(bBlk.succs) != 1 || bBlk.succs[0].id != lp.header {
		return nil, nil, false
	}

	return hBlk, bBlk, true
}

// isSimpleIncDecLocal reports whether every write to local idx inside lp is a
// +/-1 step (OpIncLoc/OpDecLoc or get_loc+inc/dec/post_inc/post_dec+set/put_loc).
func (fc *funcCompiler) isSimpleIncDecLocal(lp *versionedLoop, idx int, allowPostMut bool) bool {
	sawStep := false
	v := loopVarRef{kind: lvLoc, idx: idx}

	for _, bID := range lp.bodyBlocks {
		b := fc.cfg.blocks[bID]
		for i := b.start; i < b.end; i++ {
			in := fc.cfg.insts[i].inst
			if int(in.A) != idx {
				continue
			}

			switch in.Op {
			case qjsbc.OpIncLoc, qjsbc.OpDecLoc:
				sawStep = true
			case qjsbc.OpSetLoc, qjsbc.OpPutLoc, qjsbc.OpPutLocCheck:
				_, stepIdx, ok := fc.matchInlineStepWrite(b, i, v)
				if !ok || (!allowPostMut && lp.mutBefore[stepIdx]) {
					return false
				}

				sawStep = true
			case qjsbc.OpPutLocCheckInit, qjsbc.OpSetLocUninitialized, qjsbc.OpAddLoc:
				return false
			}
		}
	}

	return sawStep
}

func (lp *versionedLoop) isSafeNoOvfLoc(idx int) bool {
	return idx >= 0 && idx < len(lp.safeNoOvfLocs) && lp.safeNoOvfLocs[idx]
}

func (fc *funcCompiler) tryCommitSpecUnbox(
	lp *versionedLoop,
	tryI32, allowPostMut bool,
	writtenLoc, writtenArg, tdzLoc, liveInLoc, liveInArg, readOutside []bool,
) bool {
	candLoc, candI32, candArg, candArgI32 := fc.initSpecUnboxCandidates(
		lp, tryI32, allowPostMut, writtenLoc, writtenArg, tdzLoc, liveInLoc, readOutside,
	)
	candSunkI32 := fc.initSunkFieldI32Candidates(lp, tryI32, allowPostMut)

	var loopTypes *funcTypeInfo

	for {
		var dropped bool

		loopTypes, dropped = fc.runLoopSpecTypeflow(
			lp, tryI32, allowPostMut, candLoc, candI32, candArg, candArgI32, candSunkI32,
		)
		if !dropped {
			break
		}
	}

	if !fc.allMutatedVarsNonRC(writtenLoc, writtenArg, candLoc, candI32, candArg, candArgI32) {
		return false
	}

	if !fc.allSunkFieldStoresNumeric(lp, loopTypes, candSunkI32) {
		return false
	}

	if !fc.checkLoopFastPathPure(lp, loopTypes) {
		return false
	}

	fc.commitSpecUnboxPlan(
		lp, tryI32, loopTypes, writtenLoc, writtenArg,
		liveInLoc, liveInArg, readOutside,
		candLoc, candI32, candArg, candArgI32, candSunkI32,
	)

	return true
}

func (fc *funcCompiler) initSunkFieldI32Candidates(lp *versionedLoop, tryI32, allowPostMut bool) []bool {
	if len(lp.sunkFields) == 0 {
		return nil
	}

	cand := make([]bool, len(lp.sunkFields))
	for sfIdx := range lp.sunkFields {
		if tryI32 || fc.isSimpleIncDecSunkField(lp, sfIdx, allowPostMut) {
			cand[sfIdx] = true
		}
	}

	return cand
}

func (fc *funcCompiler) isSimpleIncDecSunkField(lp *versionedLoop, sfIdx int, allowPostMut bool) bool {
	sawPut := false

	for _, bID := range lp.bodyBlocks {
		b := fc.cfg.blocks[bID]
		for i := b.start; i < b.end; i++ {
			if fc.cfg.insts[i].inst.Op != qjsbc.OpPutField {
				continue
			}

			if got, ok := lp.sunkFieldInsts[i]; !ok || got != sfIdx {
				continue
			}

			if !fc.matchSunkFieldStepPut(lp, b, i, sfIdx, allowPostMut) {
				return false
			}

			sawPut = true
		}
	}

	return sawPut
}

func (fc *funcCompiler) matchSunkFieldStepPut(
	lp *versionedLoop,
	b *cfgBlock,
	putIdx, sfIdx int,
	allowPostMut bool,
) bool {
	stepIdx := putIdx - 1
	if stepIdx >= b.start+2 {
		op := fc.cfg.insts[stepIdx].inst.Op
		if op == qjsbc.OpPerm3 || op == qjsbc.OpInsert2 || op == qjsbc.OpDup {
			stepIdx--
		}
	}

	if stepIdx < b.start+1 || (!allowPostMut && lp.mutBefore[stepIdx]) {
		return false
	}

	stepOp := fc.cfg.insts[stepIdx].inst.Op
	if stepOp != qjsbc.OpInc && stepOp != qjsbc.OpDec &&
		stepOp != qjsbc.OpPostInc && stepOp != qjsbc.OpPostDec {
		return false
	}

	if fc.cfg.insts[stepIdx-1].inst.Op != qjsbc.OpGetField2 {
		return false
	}

	got, ok := lp.sunkFieldInsts[stepIdx-1]

	return ok && got == sfIdx
}

func (fc *funcCompiler) allSunkFieldStoresNumeric(
	lp *versionedLoop,
	types *funcTypeInfo,
	candSunkI32 []bool,
) bool {
	if len(lp.sunkFields) == 0 {
		return true
	}

	for _, bID := range lp.bodyBlocks {
		b := fc.cfg.blocks[bID]
		for i := b.start; i < b.end; i++ {
			ci := &fc.cfg.insts[i]
			if ci.inst.Op != qjsbc.OpPutField {
				continue
			}

			sfIdx, ok := lp.sunkFieldInsts[i]
			if !ok {
				return false
			}

			valT := types.instIn[i][ci.depth-1]
			if candSunkI32[sfIdx] {
				if valT != vtInt32 {
					return false
				}
			} else if !valT.isNum() {
				return false
			}
		}
	}

	return true
}

func (fc *funcCompiler) hasCapturedMutation(writtenLoc, writtenArg []bool) bool {
	for idx, w := range writtenLoc {
		if w {
			if _, isCap := fc.locVarRef[idx]; isCap {
				return true
			}
		}
	}

	for idx, w := range writtenArg {
		if w {
			if _, isCap := fc.argVarRef[idx]; isCap {
				return true
			}
		}
	}

	return false
}

func (fc *funcCompiler) initSpecUnboxCandidates(
	lp *versionedLoop,
	tryI32, allowPostMut bool,
	writtenLoc, writtenArg, tdzLoc, liveInLoc, readOutside []bool,
) (candLoc, candI32, candArg, candArgI32 []bool) {
	candLoc = make([]bool, fc.fn.VarCount)
	candI32 = make([]bool, fc.fn.VarCount)
	candArg = make([]bool, fc.fn.ArgCount)
	candArgI32 = make([]bool, fc.fn.ArgCount)

	for idx, w := range writtenLoc {
		if !w || tdzLoc[idx] {
			continue
		}

		switch fc.varRepOf(idx) {
		case repAny:
			if liveInLoc[idx] || !readOutside[idx] {
				if tryI32 || (liveInLoc[idx] && fc.isSimpleIncDecLocal(lp, idx, allowPostMut)) {
					candI32[idx] = true
				} else {
					candLoc[idx] = true
				}
			}
		case repNonRC:
			if liveInLoc[idx] || (tryI32 && !readOutside[idx]) {
				candI32[idx] = true
			}
		case repF64:
			if (tryI32 && (liveInLoc[idx] || !readOutside[idx])) ||
				(liveInLoc[idx] && fc.isSimpleIncDecLocal(lp, idx, allowPostMut)) {
				candI32[idx] = true
			}
		}
	}

	if tryI32 {
		copy(candArgI32, writtenArg)
	} else {
		copy(candArg, writtenArg)
	}

	return candLoc, candI32, candArg, candArgI32
}

func (fc *funcCompiler) allMutatedVarsNonRC(
	writtenLoc, writtenArg, candLoc, candI32, candArg, candArgI32 []bool,
) bool {
	for idx, w := range writtenLoc {
		if w && fc.varRepOf(idx) == repAny && !candLoc[idx] && !candI32[idx] {
			return false
		}
	}

	for idx, w := range writtenArg {
		if w && !candArg[idx] && !candArgI32[idx] {
			return false
		}
	}

	return true
}

func (fc *funcCompiler) commitSpecUnboxPlan(
	lp *versionedLoop,
	tryI32 bool,
	loopTypes *funcTypeInfo,
	writtenLoc, writtenArg, liveInLoc, liveInArg, readOutside []bool,
	candLoc, candI32, candArg, candArgI32, candSunkI32 []bool,
) {
	lp.specUnbox = true
	lp.specI32 = tryI32
	lp.coarsenInt = !fc.opt.DisableInterrupts && !hasInnerBackedge(fc.cfg, lp)
	lp.types = loopTypes

	if tryI32 {
		for i := range lp.numSources {
			lp.numSources[i].isI32 = true
		}
	}

	for sfIdx, isI32 := range candSunkI32 {
		lp.sunkFields[sfIdx].isI32 = isI32
	}

	for idx, ok := range candLoc {
		if !ok {
			continue
		}

		lp.promotedLocMap[idx] = len(lp.promoted)
		lp.promoted = append(lp.promoted, promotedVar{idx: idx, liveIn: liveInLoc[idx]})
	}

	for idx, ok := range candI32 {
		if !ok {
			continue
		}

		lp.promotedLocMap[idx] = len(lp.promoted)
		lp.promoted = append(lp.promoted, promotedVar{isI32: true, idx: idx, liveIn: liveInLoc[idx]})
	}

	for idx, ok := range candArg {
		if !ok {
			continue
		}

		lp.promotedArgMap[idx] = len(lp.promoted)
		lp.promoted = append(lp.promoted, promotedVar{isArg: true, idx: idx, liveIn: liveInArg[idx] || true})
	}

	for idx, ok := range candArgI32 {
		if !ok {
			continue
		}

		lp.promotedArgMap[idx] = len(lp.promoted)
		lp.promoted = append(lp.promoted, promotedVar{
			isArg:  true,
			isI32:  true,
			idx:    idx,
			liveIn: liveInArg[idx] || true,
		})
	}

	fc.recordSavedMutVars(lp, writtenLoc, writtenArg, liveInLoc, readOutside)
}

func (fc *funcCompiler) recordSavedMutVars(
	lp *versionedLoop,
	writtenLoc, writtenArg, liveInLoc, readOutside []bool,
) {
	for idx, w := range writtenLoc {
		if !w || (!liveInLoc[idx] && !readOutside[idx]) {
			continue
		}

		pIdx := -1
		rep := fc.varRepOf(idx)

		if p, ok := lp.promotedLocMap[idx]; ok {
			pIdx = p
			if lp.promoted[pIdx].isI32 {
				rep = repI32
			} else {
				rep = repF64
			}
		}

		lp.savedMuts = append(lp.savedMuts, savedMutVar{idx: idx, promoted: pIdx, rep: rep})
	}

	for idx, w := range writtenArg {
		if !w {
			continue
		}

		pIdx := lp.promotedArgMap[idx]
		rep := repF64

		if lp.promoted[pIdx].isI32 {
			rep = repI32
		}

		lp.savedMuts = append(lp.savedMuts, savedMutVar{isArg: true, idx: idx, promoted: pIdx, rep: rep})
	}
}

// analyzeLoopMutation computes per-instruction mutBefore flags (true iff an
// OpPutArrayEl may precede inst in the same iteration along an acyclic path
// from lp.header) and reports whether any OpPutArrayEl or speculative guard
// (OpGetArrayEl/OpGetArrayEl2/OpToPropkey2/non-sunk OpGetField) appears after
// a mutation.
func analyzeLoopMutation(cfg *funcCFG, lp *versionedLoop) (mutBefore []bool, hasPostMutGuard bool) {
	mutEntry := make([]bool, len(cfg.blocks))
	mutExit := make([]bool, len(cfg.blocks))
	mutBefore = make([]bool, len(cfg.insts))

	changed := true
	for changed {
		changed = false

		for _, bID := range lp.bodyBlocks {
			b := cfg.blocks[bID]

			mut, postGuard := stepBlockMutation(cfg, lp, b, mutEntry[bID], mutBefore)
			if postGuard {
				hasPostMutGuard = true
			}

			if mut && !mutExit[bID] {
				mutExit[bID] = true
				changed = true
			}

			if mutExit[bID] && propagateBlockMut(lp, b, mutEntry) {
				changed = true
			}
		}
	}

	return mutBefore, hasPostMutGuard
}

func stepBlockMutation(cfg *funcCFG, lp *versionedLoop, b *cfgBlock, mut bool, mutBefore []bool) (bool, bool) {
	postGuard := false

	for i := b.start; i < b.end; i++ {
		if mut {
			mutBefore[i] = true
		}

		switch cfg.insts[i].inst.Op {
		case qjsbc.OpPutArrayEl:
			if mut {
				postGuard = true
			}

			mut = true
		case qjsbc.OpGetArrayEl, qjsbc.OpGetArrayEl2, qjsbc.OpToPropkey2:
			if mut {
				postGuard = true
			}
		case qjsbc.OpGetField:
			if _, isHoisted := lp.objInsts[i]; isHoisted && mut {
				postGuard = true
			}
		}
	}

	return mut, postGuard
}

func propagateBlockMut(lp *versionedLoop, b *cfgBlock, mutEntry []bool) bool {
	changed := false

	for _, succ := range b.succs {
		if succ.id != lp.header && lp.bodySet[succ.id] && !mutEntry[succ.id] {
			mutEntry[succ.id] = true
			changed = true
		}
	}

	return changed
}

func (fc *funcCompiler) collectLoopNumSources(lp *versionedLoop, writtenLoc, writtenArg, tdzLoc []bool) {
	isObjOrArr := make(map[invSource]bool)
	for _, a := range lp.arrays {
		isObjOrArr[a.src] = true
	}

	for _, o := range lp.objs {
		isObjOrArr[o.src] = true
	}

	for _, bID := range lp.bodyBlocks {
		b := fc.cfg.blocks[bID]
		for i := b.start; i < b.end; i++ {
			in := fc.cfg.insts[i].inst

			var src invSource

			switch in.Op {
			case qjsbc.OpGetArg:
				idx := int(in.A)
				if _, isCap := fc.argVarRef[idx]; !isCap && idx >= 0 && idx < len(writtenArg) && !writtenArg[idx] {
					src = invSource{kind: invArg, idx: idx}
				}
			case qjsbc.OpGetLoc, qjsbc.OpGetLocCheck:
				idx := int(in.A)
				if _, isCap := fc.locVarRef[idx]; !isCap && idx >= 0 && idx < len(writtenLoc) &&
					!writtenLoc[idx] && !tdzLoc[idx] && fc.varRepOf(idx) == repAny {
					src = invSource{kind: invLoc, idx: idx}
				}
			case qjsbc.OpGetVarRef:
				src = invSource{kind: invVarRef, idx: int(in.A)}
			}

			if src.kind == invNone || isObjOrArr[src] {
				continue
			}

			nsIdx, ok := lp.numSourceIdx[src]
			if !ok {
				nsIdx = len(lp.numSources)
				lp.numSources = append(lp.numSources, hoistedNumSource{src: src})
				lp.numSourceIdx[src] = nsIdx
			}

			lp.numSourceInst[i] = nsIdx
		}
	}
}

func (fc *funcCompiler) collectLocalsReadOutside(lp *versionedLoop) []bool {
	readOut := make([]bool, fc.fn.VarCount)

	for bID, b := range fc.cfg.blocks {
		if lp.bodySet[bID] {
			continue
		}

		for i := b.start; i < b.end; i++ {
			in := fc.cfg.insts[i].inst
			idx := int(in.A)

			switch in.Op {
			case qjsbc.OpGetLoc, qjsbc.OpGetLocCheck, qjsbc.OpIncLoc, qjsbc.OpDecLoc, qjsbc.OpAddLoc:
				if idx >= 0 && idx < len(readOut) {
					readOut[idx] = true
				}
			}
		}
	}

	return readOut
}

// computeLoopLiveIn computes whether each local/arg can be read inside bodySet
// along a path from lp.header before being written.
func computeLoopLiveIn(cfg *funcCFG, lp *versionedLoop) (liveLoc, liveArg []bool) {
	nBlocks := len(cfg.blocks)
	liveInLoc := make([][]bool, nBlocks)
	liveInArg := make([][]bool, nBlocks)

	for _, bID := range lp.bodyBlocks {
		liveInLoc[bID] = make([]bool, cfg.fn.VarCount)
		liveInArg[bID] = make([]bool, cfg.fn.ArgCount)
	}

	changed := true
	for changed {
		changed = false

		for _, bID := range slices.Backward(lp.bodyBlocks) {
			if updateBlockLiveIn(cfg, lp, bID, liveInLoc, liveInArg) {
				changed = true
			}
		}
	}

	return liveInLoc[lp.header], liveInArg[lp.header]
}

func updateBlockLiveIn(cfg *funcCFG, lp *versionedLoop, bID int, liveInLoc, liveInArg [][]bool) bool {
	b := cfg.blocks[bID]
	loc := make([]bool, cfg.fn.VarCount)
	arg := make([]bool, cfg.fn.ArgCount)

	for _, s := range b.succs {
		if !lp.bodySet[s.id] {
			continue
		}

		orBoolSlice(loc, liveInLoc[s.id])
		orBoolSlice(arg, liveInArg[s.id])
	}

	for i := b.end - 1; i >= b.start; i-- {
		stepInstLiveIn(cfg.insts[i].inst, loc, arg)
	}

	c1 := orBoolSlice(liveInLoc[bID], loc)
	c2 := orBoolSlice(liveInArg[bID], arg)

	return c1 || c2
}

func stepInstLiveIn(in qjsbc.Inst, loc, arg []bool) {
	idx := int(in.A)

	switch in.Op {
	case qjsbc.OpPutLoc, qjsbc.OpSetLoc, qjsbc.OpPutLocCheck, qjsbc.OpPutLocCheckInit,
		qjsbc.OpSetLocUninitialized:
		if idx >= 0 && idx < len(loc) {
			loc[idx] = false
		}
	case qjsbc.OpGetLoc, qjsbc.OpGetLocCheck, qjsbc.OpIncLoc, qjsbc.OpDecLoc, qjsbc.OpAddLoc:
		if idx >= 0 && idx < len(loc) {
			loc[idx] = true
		}
	case qjsbc.OpPutArg, qjsbc.OpSetArg:
		if idx >= 0 && idx < len(arg) {
			arg[idx] = false
		}
	case qjsbc.OpGetArg:
		if idx >= 0 && idx < len(arg) {
			arg[idx] = true
		}
	}
}

func orBoolSlice(dst, src []bool) bool {
	changed := false

	for k := range dst {
		if src[k] && !dst[k] {
			dst[k] = true
			changed = true
		}
	}

	return changed
}

// runLoopSpecTypeflow runs forward type dataflow over lp.bodySet assuming
// hoisted array reads, lengths, numeric sources, and candLoc/candArg are
// unboxed numeric values. Returns (info, droppedAnyCandidate).
func (fc *funcCompiler) runLoopSpecTypeflow(
	lp *versionedLoop,
	tryI32, allowPostMut bool,
	candLoc, candI32, candArg, candArgI32, candSunkI32 []bool,
) (*funcTypeInfo, bool) {
	varRep := buildLoopVarReps(fc.types.varRep, candLoc, candI32)
	entry := fc.solveLoopTypeEntry(lp, tryI32, allowPostMut, varRep, candArg, candArgI32, candSunkI32)

	return fc.materializeLoopTypeInfo(
		lp, tryI32, allowPostMut, varRep, entry, candLoc, candI32, candArg, candArgI32, candSunkI32,
	)
}

func buildLoopVarReps(base []localRep, candLoc, candI32 []bool) []localRep {
	varRep := slices.Clone(base)

	for idx, ok := range candLoc {
		if ok {
			varRep[idx] = repF64
		}
	}

	for idx, ok := range candI32 {
		if ok {
			varRep[idx] = repI32
		}
	}

	return varRep
}

func (fc *funcCompiler) solveLoopTypeEntry(
	lp *versionedLoop,
	tryI32, allowPostMut bool,
	varRep []localRep,
	candArg, candArgI32, candSunkI32 []bool,
) []*typeState {
	cfg := fc.cfg
	initVars := make([]valType, fc.fn.VarCount)

	for i := range fc.fn.VarCount {
		switch varRep[i] {
		case repI32:
			initVars[i] = vtInt32
		case repF64:
			initVars[i] = vtNum
		case repNonRC:
			initVars[i] = vtNonRC
		default:
			initVars[i] = vtAny
		}
	}

	entry := make([]*typeState, len(cfg.blocks))
	entry[lp.header] = &typeState{vars: initVars, stack: make([]valType, 0)}

	inQueue := make([]bool, len(cfg.blocks))
	work := []int{lp.header}
	inQueue[lp.header] = true

	for len(work) > 0 {
		bID := work[0]
		work = work[1:]
		inQueue[bID] = false

		b := cfg.blocks[bID]
		cur := entry[bID].clone()

		for i := b.start; i < b.end; i++ {
			fc.stepLoopSpecInst(lp, tryI32, allowPostMut, i, &cfg.insts[i], &cur, varRep, candArg, candArgI32, candSunkI32)
		}

		if b.end == b.start {
			continue
		}

		last := &cfg.insts[b.end-1]
		for _, succ := range b.succs {
			if !lp.bodySet[succ.id] {
				continue
			}

			if mergeTypeState(entry, succ.id, cur.vars, cur.stack[:last.afterDepth]) && !inQueue[succ.id] {
				work = append(work, succ.id)
				inQueue[succ.id] = true
			}
		}
	}

	return entry
}

func (fc *funcCompiler) materializeLoopTypeInfo(
	lp *versionedLoop,
	tryI32, allowPostMut bool,
	varRep []localRep,
	entry []*typeState,
	candLoc, candI32, candArg, candArgI32, candSunkI32 []bool,
) (*funcTypeInfo, bool) {
	cfg := fc.cfg
	info := &funcTypeInfo{
		varRep:      varRep,
		blockEntry:  make([][]valType, len(cfg.blocks)),
		instIn:      make([][]valType, len(cfg.insts)),
		instOut:     make([][]valType, len(cfg.insts)),
		instVarIn:   make([]valType, len(cfg.insts)),
		needI32Slot: make([]bool, cfg.maxStack),
		needF64Slot: make([]bool, cfg.maxStack),
	}

	dropped := false

	for _, bID := range lp.bodyBlocks {
		b := cfg.blocks[bID]

		st := entry[bID]
		if st == nil {
			continue
		}

		info.blockEntry[bID] = slices.Clone(st.stack)
		markSlotNeeds(info, st.stack)

		cur := st.clone()

		for i := b.start; i < b.end; i++ {
			ci := &cfg.insts[i]
			info.instIn[i] = slices.Clone(cur.stack[:ci.depth])
			markSlotNeeds(info, info.instIn[i])

			if idx := localOpIndex(ci.inst); idx >= 0 && idx < fc.fn.VarCount {
				info.instVarIn[i] = cur.vars[idx]
			}

			if checkDroppedCandidate(
				lp, tryI32, allowPostMut, i, ci, cur.stack, candLoc, candI32, candArg, candArgI32, candSunkI32,
			) {
				dropped = true
			}

			fc.stepLoopSpecInst(lp, tryI32, allowPostMut, i, ci, &cur, varRep, candArg, candArgI32, candSunkI32)
			info.instOut[i] = slices.Clone(cur.stack[:ci.afterDepth])
			markSlotNeeds(info, info.instOut[i])
		}
	}

	return info, dropped
}

func checkDroppedCandidate(
	lp *versionedLoop,
	tryI32, allowPostMut bool,
	instIdx int,
	ci *cfgInst,
	stack []valType,
	candLoc, candI32, candArg, candArgI32, candSunkI32 []bool,
) bool {
	in := ci.inst
	d := ci.depth
	idx := int(in.A)

	switch in.Op {
	case qjsbc.OpPutLoc, qjsbc.OpSetLoc, qjsbc.OpPutLocCheck:
		return dropLocCandidate(idx, stack[d-1], candLoc, candI32)
	case qjsbc.OpIncLoc, qjsbc.OpDecLoc:
		if idx >= 0 && idx < len(candI32) && candI32[idx] && lp.mutBefore[instIdx] &&
			!lp.isSafeNoOvfLoc(idx) && !allowPostMut {
			candI32[idx] = false

			return true
		}
	case qjsbc.OpAddLoc:
		return dropAddLocCandidate(lp, tryI32, instIdx, idx, stack[d-1], candLoc, candI32)
	case qjsbc.OpPutArg, qjsbc.OpSetArg:
		return dropLocCandidate(idx, stack[d-1], candArg, candArgI32)
	case qjsbc.OpPutField:
		if sfIdx, ok := lp.sunkFieldInsts[instIdx]; ok && sfIdx < len(candSunkI32) &&
			candSunkI32[sfIdx] && stack[d-1] != vtInt32 {
			candSunkI32[sfIdx] = false

			return true
		}
	}

	return false
}

func dropLocCandidate(idx int, topT valType, candF64, candI32 []bool) bool {
	if idx >= 0 && idx < len(candF64) && candF64[idx] && !topT.isNum() {
		candF64[idx] = false

		return true
	}

	if idx >= 0 && idx < len(candI32) && candI32[idx] && topT != vtInt32 {
		candI32[idx] = false

		return true
	}

	return false
}

func dropAddLocCandidate(
	lp *versionedLoop,
	tryI32 bool,
	instIdx, idx int,
	topT valType,
	candLoc, candI32 []bool,
) bool {
	if idx >= 0 && idx < len(candLoc) && candLoc[idx] && !topT.isNum() {
		candLoc[idx] = false

		return true
	}

	if idx >= 0 && idx < len(candI32) && candI32[idx] &&
		(!tryI32 || topT != vtInt32 || lp.mutBefore[instIdx]) {
		candI32[idx] = false

		return true
	}

	return false
}

func (fc *funcCompiler) stepLoopSpecInst(
	lp *versionedLoop,
	tryI32, allowPostMut bool,
	instIdx int,
	ci *cfgInst,
	cur *typeState,
	varRep []localRep,
	candArg, candArgI32, candSunkI32 []bool,
) {
	in := ci.inst
	d := ci.depth

	var inA, inB valType
	if d >= 2 {
		inA = cur.stack[d-2]
	}

	if d >= 1 {
		inB = cur.stack[d-1]
	}

	stepTypeInst(fc.fn, instIdx, ci, cur, fc.locVarRef, varRep, nil, fc.specFieldType)
	applyLoopSpecOverrides(
		lp, tryI32, allowPostMut, instIdx, in, d, inA, inB, cur, varRep, candArg, candArgI32, candSunkI32,
	)
}

func applyLoopSpecOverrides(
	lp *versionedLoop,
	tryI32, allowPostMut bool,
	instIdx int,
	in qjsbc.Inst,
	d int,
	inA, inB valType,
	cur *typeState,
	varRep []localRep,
	candArg, candArgI32, candSunkI32 []bool,
) {
	if applyLoopSpecVarOverrides(lp, tryI32, allowPostMut, instIdx, in, d, inB, cur, varRep, candArg, candArgI32) {
		return
	}

	if applyLoopSpecFieldOverride(lp, instIdx, in.Op, d, cur, candSunkI32) {
		return
	}

	arrOut := vtNum
	if tryI32 {
		arrOut = vtInt32
	}

	switch in.Op {
	case qjsbc.OpGetArrayEl:
		if _, ok := lp.arrayInsts[instIdx]; ok {
			cur.stack[d-2] = arrOut
		}
	case qjsbc.OpGetArrayEl2:
		if _, ok := lp.arrayInsts[instIdx]; ok {
			cur.stack[d-1] = arrOut
		}
	case qjsbc.OpGetLength:
		if _, ok := lp.arrayInsts[instIdx]; ok {
			cur.stack[d-1] = vtInt32
		}
	case qjsbc.OpToPropkey2:
		if lp.propkeyInst[instIdx] && inB.isNonRC() {
			cur.stack[d-1] = vtInt32
		}
	case qjsbc.OpAdd, qjsbc.OpSub, qjsbc.OpMul, qjsbc.OpShr:
		if tryI32 && inA == vtInt32 && inB == vtInt32 && !lp.mutBefore[instIdx] {
			cur.stack[d-2] = vtInt32
		}
	case qjsbc.OpNeg:
		if tryI32 && inB == vtInt32 && !lp.mutBefore[instIdx] {
			cur.stack[d-1] = vtInt32
		}
	case qjsbc.OpInc, qjsbc.OpDec:
		if inB == vtInt32 && (!lp.mutBefore[instIdx] || allowPostMut) {
			cur.stack[d-1] = vtInt32
		}
	case qjsbc.OpPostInc, qjsbc.OpPostDec:
		if inB == vtInt32 && (!lp.mutBefore[instIdx] || allowPostMut) {
			cur.stack[d-1] = vtInt32
			cur.stack[d] = vtInt32
		}
	}
}

func applyLoopSpecFieldOverride(
	lp *versionedLoop,
	instIdx int,
	op qjsbc.Op,
	d int,
	cur *typeState,
	candSunkI32 []bool,
) bool {
	switch op {
	case qjsbc.OpGetField:
		if sfIdx, ok := lp.sunkFieldInsts[instIdx]; ok {
			if boolSliceAt(candSunkI32, sfIdx) {
				cur.stack[d-1] = vtInt32
			} else {
				cur.stack[d-1] = vtNum
			}
		} else if ref, ok := lp.objInsts[instIdx]; ok {
			if st := lp.objs[ref.objIdx].sites[ref.siteIdx].specType; st != vtBot {
				cur.stack[d-1] = st
			}
		}

		return true
	case qjsbc.OpGetField2:
		if sfIdx, ok := lp.sunkFieldInsts[instIdx]; ok {
			if boolSliceAt(candSunkI32, sfIdx) {
				cur.stack[d] = vtInt32
			} else {
				cur.stack[d] = vtNum
			}
		}

		return true
	default:
		return false
	}
}

func applyLoopSpecVarOverrides(
	lp *versionedLoop,
	tryI32, allowPostMut bool,
	instIdx int,
	in qjsbc.Inst,
	d int,
	inTopT valType,
	cur *typeState,
	varRep []localRep,
	candArg, candArgI32 []bool,
) bool {
	idx := int(in.A)
	nsOut := vtNum

	if tryI32 {
		nsOut = vtInt32
	}

	switch in.Op {
	case qjsbc.OpGetLoc, qjsbc.OpGetLocCheck:
		applyLoopSpecGetLocOverride(lp, instIdx, idx, d, nsOut, cur, varRep)

		return true
	case qjsbc.OpIncLoc, qjsbc.OpDecLoc:
		if idx >= 0 && idx < len(varRep) && varRep[idx] == repI32 &&
			(!lp.mutBefore[instIdx] || lp.isSafeNoOvfLoc(idx) || allowPostMut) {
			cur.vars[idx] = vtInt32
		}

		return true
	case qjsbc.OpAddLoc:
		if tryI32 && idx >= 0 && idx < len(varRep) && varRep[idx] == repI32 &&
			inTopT == vtInt32 && !lp.mutBefore[instIdx] {
			cur.vars[idx] = vtInt32
		}

		return true
	case qjsbc.OpGetArg:
		applyLoopSpecGetArgOverride(lp, instIdx, idx, d, nsOut, cur, candArg, candArgI32)

		return true
	case qjsbc.OpSetArg:
		if boolSliceAt(candArgI32, idx) || boolSliceAt(candArg, idx) {
			cur.stack[d-1] = inTopT
		}

		return true
	case qjsbc.OpGetVarRef:
		if lp.hasNumSourceInst(instIdx) {
			cur.stack[d] = nsOut
		}

		return true
	default:
		return false
	}
}

func boolSliceAt(s []bool, idx int) bool {
	return idx >= 0 && idx < len(s) && s[idx]
}

func applyLoopSpecGetLocOverride(
	lp *versionedLoop,
	instIdx, idx, d int,
	nsOut valType,
	cur *typeState,
	varRep []localRep,
) {
	if idx < 0 || idx >= len(varRep) {
		return
	}

	switch varRep[idx] {
	case repI32:
		cur.stack[d] = vtInt32
	case repF64:
		cur.stack[d] = vtNum
	default:
		if lp.hasNumSourceInst(instIdx) {
			cur.stack[d] = nsOut
		}
	}
}

func applyLoopSpecGetArgOverride(
	lp *versionedLoop,
	instIdx, idx, d int,
	nsOut valType,
	cur *typeState,
	candArg, candArgI32 []bool,
) {
	switch {
	case boolSliceAt(candArgI32, idx):
		cur.stack[d] = vtInt32
	case boolSliceAt(candArg, idx):
		cur.stack[d] = vtNum
	case lp.hasNumSourceInst(instIdx):
		cur.stack[d] = nsOut
	}
}

func (lp *versionedLoop) hasNumSourceInst(instIdx int) bool {
	_, ok := lp.numSourceInst[instIdx]

	return ok
}

// checkLoopFastPathPure verifies that no instruction in lp.bodySet can trigger
// arbitrary JS execution (valueOf/toString/getter/setter) on its fast path.
func (fc *funcCompiler) checkLoopFastPathPure(lp *versionedLoop, types *funcTypeInfo) bool {
	for _, bID := range lp.bodyBlocks {
		b := fc.cfg.blocks[bID]
		for i := b.start; i < b.end; i++ {
			if !isLoopInstFastPathPure(lp, i, &fc.cfg.insts[i], types.instIn[i]) {
				return false
			}
		}
	}

	return true
}

func isLoopInstFastPathPure(lp *versionedLoop, instIdx int, ci *cfgInst, inT []valType) bool {
	d := ci.depth

	switch ci.inst.Op {
	case qjsbc.OpGetVar, qjsbc.OpGetVarUndef, qjsbc.OpGetVarRefCheck:
		return false
	case qjsbc.OpGetArrayEl, qjsbc.OpGetArrayEl2, qjsbc.OpPutArrayEl, qjsbc.OpGetLength:
		_, ok := lp.arrayInsts[instIdx]

		return ok
	case qjsbc.OpGetField:
		if _, ok := lp.objInsts[instIdx]; ok {
			return true
		}

		_, ok := lp.sunkFieldInsts[instIdx]

		return ok
	case qjsbc.OpGetField2, qjsbc.OpPutField:
		_, ok := lp.sunkFieldInsts[instIdx]

		return ok
	case qjsbc.OpToPropkey2:
		return lp.propkeyInst[instIdx] && inT[d-1].isNonRC()
	case qjsbc.OpAdd, qjsbc.OpSub, qjsbc.OpMul, qjsbc.OpDiv, qjsbc.OpMod, qjsbc.OpPow,
		qjsbc.OpShl, qjsbc.OpSar, qjsbc.OpShr, qjsbc.OpAnd, qjsbc.OpXor, qjsbc.OpOr,
		qjsbc.OpLt, qjsbc.OpLte, qjsbc.OpGt, qjsbc.OpGte,
		qjsbc.OpEq, qjsbc.OpNeq, qjsbc.OpStrictEq, qjsbc.OpStrictNeq:
		return inT[d-2].isNonRC() && inT[d-1].isNonRC()
	case qjsbc.OpNeg, qjsbc.OpPlus, qjsbc.OpInc, qjsbc.OpDec,
		qjsbc.OpPostInc, qjsbc.OpPostDec, qjsbc.OpNot, qjsbc.OpLnot,
		qjsbc.OpIfFalse, qjsbc.OpIfTrue, qjsbc.OpAddLoc:
		return inT[d-1].isNonRC()
	default:
		return true
	}
}

// assignLoopVerLocals allocates Wasm locals for all versioned loops in fc.
func (fc *funcCompiler) assignLoopVerLocals() {
	if len(fc.versionedLoops) == 0 {
		return
	}

	// Deterministic allocation order by header block ID.
	headers := make([]int, 0, len(fc.versionedLoops))
	for h := range fc.versionedLoops {
		headers = append(headers, h)
	}

	slices.Sort(headers)

	for _, h := range headers {
		lp := fc.versionedLoops[h]
		fc.assignOneLoopLocals(lp)
	}
}

func (fc *funcCompiler) assignOneLoopLocals(lp *versionedLoop) {
	fc.assignLoopHoistedLocals(lp)
	fc.assignLoopSpecLocals(lp)
}

func (fc *funcCompiler) assignLoopHoistedLocals(lp *versionedLoop) {
	for i := range lp.arrays {
		a := &lp.arrays[i]
		a.objPtrLocal = fc.allocLocal(tI32)
		a.ptrLocal = fc.allocLocal(tI32)
		a.cntLocal = fc.allocLocal(tI32)

		if a.hasLen {
			a.lenLocal = fc.allocLocal(tI64)
			if lp.specUnbox {
				a.lenI32Local = fc.allocLocal(tI32)
			}
		}

		if lp.wantTAVersion {
			a.kindLocal = fc.allocLocal(tI32)
		}
	}

	for i := range lp.objs {
		o := &lp.objs[i]
		o.objPtrLocal = fc.allocLocal(tI32)
		o.propPtrLocal = fc.allocLocal(tI32)

		if o.shapeID == 0 {
			o.sidLocal = fc.allocLocal(tI32)
			for j := range o.sites {
				o.sites[j].slotOffLocal = fc.allocLocal(tI32)
			}
		}
	}
}

func (fc *funcCompiler) assignLoopSpecLocals(lp *versionedLoop) {
	for i := range lp.numSources {
		if lp.numSources[i].isI32 {
			lp.numSources[i].i32Local = fc.allocLocal(tI32)
		} else {
			lp.numSources[i].f64Local = fc.allocLocal(tF64)
		}
	}

	for i := range lp.promoted {
		if lp.promoted[i].isI32 {
			lp.promoted[i].i32Local = fc.allocLocal(tI32)
		} else {
			lp.promoted[i].f64Local = fc.allocLocal(tF64)
		}
	}

	for i := range lp.sunkFields {
		sf := &lp.sunkFields[i]
		if sf.shapeID == 0 {
			sf.slotOffLocal = fc.allocLocal(tI32)
		}

		if sf.isI32 {
			sf.i32Local = fc.allocLocal(tI32)
			sf.saveLocal = fc.allocLocal(tI32)
		} else {
			sf.f64Local = fc.allocLocal(tF64)
			sf.saveLocal = fc.allocLocal(tF64)
		}
	}

	if !lp.specUnbox {
		lp.needRefreshLocal = fc.allocLocal(tI32)
	}

	if lp.coarsenInt {
		lp.intCntLocal = fc.allocLocal(tI32)
	}

	for i := range lp.savedMuts {
		sm := &lp.savedMuts[i]
		switch {
		case sm.promoted >= 0 && lp.promoted[sm.promoted].isI32:
			sm.saveLocal = fc.allocLocal(tI32)
		case sm.promoted >= 0 || sm.rep == repF64:
			sm.saveLocal = fc.allocLocal(tF64)
		case sm.rep == repI32:
			sm.saveLocal = fc.allocLocal(tI32)
		default:
			sm.saveLocal = fc.allocLocal(tI64)
		}
	}

	if lp.bce != nil {
		lp.bce.itersLocal = fc.allocLocal(tI64)
		if lp.bce.countdownDstArr >= 0 {
			lp.bce.preGrowIdxLocal = fc.allocLocal(tI32)
		}

		if lp.hasPrescanArr() {
			lp.bce.prescanIdxLocal = fc.allocLocal(tI32)
			lp.bce.prescanEndLocal = fc.allocLocal(tI32)
		}
	}
}

// curTypes returns the active type info (loop-local during specUnbox fast-loop
// emission, function-wide otherwise).
func (fc *funcCompiler) curTypes() *funcTypeInfo {
	if fc.activeLoop != nil && fc.activeLoop.types != nil {
		return fc.activeLoop.types
	}

	return fc.types
}

func (fc *funcCompiler) edgeTargetEntryTypes(target *cfgBlock) []valType {
	if fc.activeLoop != nil && fc.activeLoop.types != nil && fc.activeLoop.bodySet[target.id] {
		return fc.activeLoop.types.blockEntry[target.id]
	}

	return fc.types.blockEntry[target.id]
}

func (fc *funcCompiler) isBlockTarget(target *cfgBlock) bool {
	if target.fwdPreds >= 2 || target.isCatchEntry {
		return true
	}

	return target.id < len(fc.versionedExit) && fc.versionedExit[target.id]
}

func (fc *funcCompiler) activeLoopNeedsExitSync(target *cfgBlock) bool {
	return fc.activeLoop != nil && fc.activeLoop.specUnbox &&
		!fc.activeLoop.bodySet[target.id] &&
		(len(fc.activeLoop.promoted) > 0 || len(fc.activeLoop.sunkFields) > 0 || fc.activeLoop.coarsenInt)
}

func (fc *funcCompiler) isLoopPromotedVar(isArg bool, idx int) bool {
	if fc.activeLoop == nil || !fc.activeLoop.specUnbox {
		return false
	}

	if isArg {
		if _, ok := fc.activeLoop.promotedArgMap[idx]; ok {
			return true
		}

		_, isNum := fc.activeLoop.numSourceIdx[invSource{kind: invArg, idx: idx}]

		return isNum
	}

	if _, ok := fc.activeLoop.promotedLocMap[idx]; ok {
		return true
	}

	_, isNum := fc.activeLoop.numSourceIdx[invSource{kind: invLoc, idx: idx}]

	return isNum
}

// emitVersionedLoop lowers a versioned natural loop with outer exit blocks,
// fast dense-array version, optional TypedArray version, and standard fallback.
func (fc *funcCompiler) emitVersionedLoop(lp *versionedLoop) {
	for _, w := range lp.outerDomKids {
		fc.versionedExit[w] = true
		fc.c.block(tVoid)
		fc.pushFrame(ctrlBlock, w)
	}

	// Version 1: Dense JS_CLASS_ARRAY (and/or hoisted objects/VarRefs/args).
	fc.emitOneLoopVersion(lp, loopVerDense)

	// Version 2: Hoisted TypedArray fast loop.
	if lp.wantTAVersion {
		fc.emitOneLoopVersion(lp, loopVerTypedArray)
	}

	// Fallback: standard baseline loop lowering.
	fc.emittingLoopBody = lp.bodySet
	fc.c.loop(tVoid)
	fc.pushFrame(ctrlLoop, lp.header)
	fc.emitStructuredNodeWithin(lp.header, fc.cfg.blocks[lp.header].mergeKids)
	fc.popFrame()
	fc.c.end()
	fc.emittingLoopBody = nil
	fc.c.op(opUnreachable)

	// Close outer exit blocks and emit each post-loop subtree once.
	for _, w := range slices.Backward(lp.outerDomKids) {
		fc.popFrame()
		fc.c.end()
		fc.versionedExit[w] = false
		fc.emitStructuredTree(w)
	}
}

func (fc *funcCompiler) emitOneLoopVersion(lp *versionedLoop, kind loopVerKind) {
	fc.c.block(tVoid) // $bail
	fc.pushFrame(ctrlLoopBail, lp.header)

	fc.emitLoopGuards(lp, kind)

	fc.activeLoop = lp
	fc.activeLoopKind = kind
	fc.emittingLoopBody = lp.bodySet

	origDisableInt := fc.opt.DisableInterrupts
	if lp.coarsenInt {
		fc.opt.DisableInterrupts = true
	}

	if lp.specUnbox {
		fc.c.block(tVoid) // $mid_bail: single shared restore+sync epilogue outside hot loop
		fc.pushFrame(ctrlLoopMidBail, lp.header)
	}

	fc.c.loop(tVoid)
	fc.pushFrame(ctrlLoop, lp.header)
	fc.emitStructuredNodeWithin(lp.header, fc.cfg.blocks[lp.header].mergeKids)
	fc.popFrame()
	fc.c.end()

	fc.opt.DisableInterrupts = origDisableInt

	if lp.specUnbox {
		fc.c.op(opUnreachable)
		fc.popFrame()
		fc.c.end() // $mid_bail

		fc.emitLoopRestoreSaves()
		fc.emitLoopExitSync()
		fc.c.br(fc.frameDepth(ctrlLoopBail, lp.header))
	} else {
		fc.c.op(opUnreachable)
	}

	fc.activeLoop = nil
	fc.activeLoopKind = loopVerNone
	fc.emittingLoopBody = nil

	fc.popFrame()
	fc.c.end() // $bail
}

// emitLoopGuards emits all pre-loop invariant checks and caches pointers/counts/
// unboxed values into lp's Wasm locals, branching to ctrlLoopBail on any failure.
func (fc *funcCompiler) emitLoopGuards(lp *versionedLoop, kind loopVerKind) {
	fc.mod.needMemory = true
	bailDepth := fc.frameDepth(ctrlLoopBail, lp.header)

	for i := range lp.arrays {
		a := &lp.arrays[i]
		if kind == loopVerDense {
			allowEmpty := lp.bce != nil && lp.bce.countdownDstArr == i
			fc.emitGuardDenseArray(lp, a, allowEmpty, bailDepth)
		} else {
			fc.emitGuardTypedArray(lp, a, bailDepth)
		}
	}

	for _, pair := range lp.aliasPairs {
		fc.c.localGet(lp.arrays[pair.a].objPtrLocal)
		fc.c.localGet(lp.arrays[pair.b].objPtrLocal)
		fc.c.op(opI32Eq)
		fc.c.brIf(bailDepth)
	}

	for i := range lp.objs {
		fc.emitGuardHoistedObj(&lp.objs[i], bailDepth)
	}

	for _, pair := range lp.objAliasPairs {
		fc.c.localGet(lp.objs[pair.a].objPtrLocal)
		fc.c.localGet(lp.objs[pair.b].objPtrLocal)
		fc.c.op(opI32Eq)
		fc.c.brIf(bailDepth)
	}

	if !lp.specUnbox {
		return
	}

	fc.emitLoopGuardSunkFields(lp, bailDepth)
	fc.emitLoopGuardNumSources(lp, bailDepth)
	fc.emitLoopGuardPromotedVars(lp, bailDepth)

	if lp.coarsenInt {
		fc.emitLoopGuardInterruptCounter(lp, bailDepth)
	}

	if lp.bce != nil {
		fc.emitLoopBCEGuards(lp, kind)
	}
}

func (fc *funcCompiler) emitLoopGuardNumSources(lp *versionedLoop, bailDepth uint32) {
	for i := range lp.numSources {
		ns := &lp.numSources[i]
		fc.emitLoadInvSource(ns.src, fc.tmpA)

		if ns.isI32 {
			fc.emitUnboxI32OrBail(fc.tmpA, ns.i32Local, bailDepth)

			continue
		}

		fc.emitUnboxNumberToF64OrSlow(fc.tmpA, ns.f64Local, bailDepth)

		if i < len(lp.safeBoundNumSrc) && lp.safeBoundNumSrc[i] {
			// Require bound <= INT32_MAX (and not NaN) so `i < bound` implies `i + 1` cannot overflow i32.
			fc.c.localGet(ns.f64Local)
			fc.c.f64Const(2147483647.0)
			fc.c.op(opF64Le)
			fc.c.op(opI32Eqz)
			fc.c.brIf(bailDepth)
		}
	}
}

func (fc *funcCompiler) emitLoopGuardPromotedVars(lp *versionedLoop, bailDepth uint32) {
	for i := range lp.promoted {
		pv := &lp.promoted[i]
		if pv.isArg {
			fc.c.localGet(fc.argLocal[pv.idx])
			fc.c.localSet(fc.tmpA)

			if pv.isI32 {
				fc.emitUnboxI32OrBail(fc.tmpA, pv.i32Local, bailDepth)
			} else {
				fc.emitUnboxNumberToF64OrSlow(fc.tmpA, pv.f64Local, bailDepth)
			}

			continue
		}

		fc.emitLoopGuardPromotedLocal(pv, bailDepth)
	}
}

func (fc *funcCompiler) emitLoopGuardPromotedLocal(pv *promotedVar, bailDepth uint32) {
	rep := fc.varRepOf(pv.idx)
	if pv.isI32 && rep == repF64 {
		if pv.liveIn {
			fc.c.localGet(fc.varF64[pv.idx])
			fc.c.fc(fcI32TruncSatF64S)
			fc.c.localTee(pv.i32Local)
			fc.c.op(opF64ConvertI32S)
			fc.c.localGet(fc.varF64[pv.idx])
			fc.c.op(opF64Ne)
			fc.c.localGet(fc.varF64[pv.idx])
			fc.c.op(opI64ReinterpretF64)
			fc.c.u64Const(0x8000000000000000)
			fc.c.op(opI64Eq)
			fc.c.op(opI32Or)
			fc.c.brIf(bailDepth)
		}

		return
	}

	fc.c.localGet(fc.varLocal[pv.idx])
	fc.c.localSet(fc.tmpA)

	if pv.liveIn {
		if pv.isI32 {
			fc.emitUnboxI32OrBail(fc.tmpA, pv.i32Local, bailDepth)
		} else {
			fc.emitUnboxNumberToF64OrSlow(fc.tmpA, pv.f64Local, bailDepth)
		}

		return
	}

	if rep == repAny {
		// Dead-out local: ensure canonical slot holds neither an RC value
		// (so epilogue free is a no-op) nor JSUninitialized (preserving TDZ).
		fc.c.localGet(fc.tmpA)
		fc.c.u64Const(RefCountThreshold)
		fc.c.op(opI64GeU)
		fc.c.localGet(fc.tmpA)
		fc.c.u64Const(JSUninitialized)
		fc.c.op(opI64Eq)
		fc.c.op(opI32Or)
		fc.c.brIf(bailDepth)
	}
}

func (fc *funcCompiler) emitUnboxI32OrBail(srcI64, dstI32, bailDepth uint32) {
	fc.c.localGet(srcI64)
	fc.c.u64Const(1 << 32)
	fc.c.op(opI64GeU)
	fc.c.brIf(bailDepth)
	fc.c.localGet(srcI64)
	fc.c.op(opI32WrapI64)
	fc.c.localSet(dstI32)
}

func (fc *funcCompiler) emitLoopGuardInterruptCounter(lp *versionedLoop, bailDepth uint32) {
	// Cache ctx->interrupt_counter in a Wasm local (pre-biased by +1 so the
	// first header check matches backedge-only decrement semantics). Check
	// before emitLoopBCEGuards so countdown pre-extension never runs if this
	// guard bails.
	fc.c.localGet(paramCtx)
	fc.c.mem(opI32Load, 2, fc.abi.OffCtxInterruptCounter)
	fc.c.localTee(fc.tmpI0)
	fc.c.i32Const(0)
	fc.c.op(opI32LeS)
	fc.c.localGet(fc.tmpI0)
	fc.c.i32Const(0x7fffffff)
	fc.c.op(opI32Eq)
	fc.c.op(opI32Or)
	fc.c.brIf(bailDepth)

	fc.c.localGet(fc.tmpI0)
	fc.c.i32Const(1)
	fc.c.op(opI32Add)
	fc.c.localSet(lp.intCntLocal)
}

func (fc *funcCompiler) emitLoadInvSource(src invSource, dstI64 uint32) {
	switch src.kind {
	case invArg:
		fc.c.localGet(fc.argLocal[src.idx])
		fc.c.localSet(dstI64)
	case invLoc:
		fc.c.localGet(fc.varLocal[src.idx])
		fc.c.localSet(dstI64)
	case invThis:
		fc.c.localGet(paramThisVal)
		fc.c.localSet(dstI64)
	case invVarRef:
		fc.emitLoadOuterVarRefPtr(src.idx)
		fc.c.localGet(fc.tmpPtr)
		fc.c.mem(opI64Load, 3, 0)
		fc.c.localSet(dstI64)
	}
}

func (fc *funcCompiler) emitGuardDenseArray(lp *versionedLoop, a *hoistedArray, allowEmpty bool, bailDepth uint32) {
	fc.emitLoadInvSource(a.src, fc.tmpA)

	fc.c.localGet(fc.tmpA)
	fc.c.u64Const(ObjectTagThreshold)
	fc.c.op(opI64LtU)
	fc.c.brIf(bailDepth)

	fc.c.localGet(fc.tmpA)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(a.objPtrLocal)
	fc.c.mem(opI32Load16U, 1, fc.abi.OffObjClassID)
	fc.c.i32Const(int32(fc.abi.ClassArray))
	fc.c.op(opI32Ne)
	fc.c.brIf(bailDepth)

	fc.c.localGet(a.objPtrLocal)
	fc.c.mem(opI32Load8U, 0, fc.abi.OffObjFastArrayByte)
	fc.c.i32Const(int32(fc.abi.MaskObjFastArray))
	fc.c.op(opI32And)
	fc.c.op(opI32Eqz)
	fc.c.brIf(bailDepth)

	fc.c.localGet(a.objPtrLocal)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjArrayCount)
	fc.c.localTee(a.cntLocal)

	if (a.hasGet || a.hasPut) && !allowEmpty {
		fc.c.op(opI32Eqz)
		fc.c.brIf(bailDepth)
	} else {
		fc.c.op(opDrop)
	}

	fc.c.localGet(a.objPtrLocal)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjArrayValues)
	fc.c.localSet(a.ptrLocal)

	if a.hasLen {
		fc.c.localGet(a.objPtrLocal)
		fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
		fc.c.mem(opI64Load, 3, fc.abi.OffPropValue)
		fc.c.localSet(a.lenLocal)

		if lp.specUnbox {
			fc.c.localGet(a.lenLocal)
			fc.c.u64Const(1 << 32)
			fc.c.op(opI64GeU)
			fc.c.brIf(bailDepth)
			fc.c.localGet(a.lenLocal)
			fc.c.op(opI32WrapI64)
			fc.c.localSet(a.lenI32Local)
		}
	}
}

func (fc *funcCompiler) emitGuardTypedArray(lp *versionedLoop, a *hoistedArray, bailDepth uint32) {
	fc.emitLoadInvSource(a.src, fc.tmpA)

	fc.c.localGet(fc.tmpA)
	fc.c.u64Const(ObjectTagThreshold)
	fc.c.op(opI64LtU)
	fc.c.brIf(bailDepth)

	fc.c.localGet(fc.tmpA)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(a.objPtrLocal)
	fc.c.mem(opI32Load16U, 1, fc.abi.OffObjClassID)
	fc.c.i32Const(int32(fc.abi.ClassUint8CArray))
	fc.c.op(opI32Sub)
	fc.c.localTee(a.kindLocal)
	fc.c.i32Const(11)
	fc.c.op(opI32GtU)
	fc.c.brIf(bailDepth)

	if lp.specI32 {
		// Speculative i32 loops only accept signed-i32-safe TypedArrays (Uint8C..Int32).
		fc.c.localGet(a.kindLocal)
		fc.c.i32Const(5)
		fc.c.op(opI32GtU)
		fc.c.brIf(bailDepth)

		if lp.hasPostMutPut && a.hasPut {
			// Uint8C store can still bail on non-int32; reject it when post-mutation stores must be bailout-free.
			fc.c.localGet(a.kindLocal)
			fc.c.op(opI32Eqz)
			fc.c.brIf(bailDepth)
		}
	} else {
		// Reject BigInt64 (7), BigUint64 (8), Float16 (9).
		fc.c.localGet(a.kindLocal)
		fc.c.i32Const(7)
		fc.c.op(opI32Sub)
		fc.c.i32Const(3)
		fc.c.op(opI32LtU)
		fc.c.brIf(bailDepth)

		if lp.hasPostMutPut && a.hasPut {
			// Require Float32Array (10) or Float64Array (11) so post-mutation TA stores cannot bail.
			fc.c.localGet(a.kindLocal)
			fc.c.i32Const(10)
			fc.c.op(opI32LtU)
			fc.c.brIf(bailDepth)
		}
	}

	// Require 0 < count < 0x80000000 (signed > 0; rejects empty/detached/shrunk).
	fc.c.localGet(a.objPtrLocal)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjArrayCount)
	fc.c.localTee(a.cntLocal)
	fc.c.i32Const(0)
	fc.c.op(opI32LeS)
	fc.c.brIf(bailDepth)

	// Check ArrayBuffer not detached (and not immutable if written).
	fc.c.localGet(a.objPtrLocal)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjArrayTypedArray)
	fc.c.mem(opI32Load, 2, fc.abi.OffTypedArrayBuffer)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjArrayBuffer)
	fc.c.localTee(fc.tmpPtr)
	fc.c.mem(opI32Load8U, 0, fc.abi.OffArrayBufferDetached)
	fc.c.brIf(bailDepth)

	if a.hasPut {
		fc.c.localGet(fc.tmpPtr)
		fc.c.mem(opI32Load8U, 0, fc.abi.OffArrayBufferImmutable)
		fc.c.brIf(bailDepth)
	}

	fc.c.localGet(a.objPtrLocal)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjArrayPtr)
	fc.c.localSet(a.ptrLocal)

	if a.hasLen {
		if lp.specUnbox {
			fc.c.localGet(a.cntLocal)
			fc.c.localSet(a.lenI32Local)
		} else {
			fc.c.localGet(a.cntLocal)
			fc.c.op(opI64ExtendI32U)
			fc.c.localSet(a.lenLocal)
		}
	}
}

func (fc *funcCompiler) emitGuardHoistedObj(o *hoistedObj, bailDepth uint32) {
	fc.emitLoadInvSource(o.src, fc.tmpA)

	fc.c.localGet(fc.tmpA)
	fc.c.u64Const(ObjectTagThreshold)
	fc.c.op(opI64LtU)
	fc.c.brIf(bailDepth)

	fc.c.localGet(fc.tmpA)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(o.objPtrLocal)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjShape)
	fc.c.mem(opI32Load, 2, fc.abi.OffShapeID)
	fc.c.localTee(fc.tmpI0)

	if o.shapeID != 0 {
		fc.c.i32Const(int32(o.shapeID))
		fc.c.op(opI32Ne)
		fc.c.brIf(bailDepth)
	} else {
		fc.c.op(opI32Eqz)
		fc.c.localGet(paramICData)
		fc.c.op(opI32Eqz)
		fc.c.op(opI32Or)
		fc.c.brIf(bailDepth)

		fc.c.localGet(fc.tmpI0)
		fc.c.localSet(o.sidLocal)

		for j := range o.sites {
			s := &o.sites[j]

			fc.c.localGet(paramICData)

			if off := uint32(s.icIndex) * fc.abi.SizeofPropIC; off != 0 {
				fc.c.i32Const(int32(off))
				fc.c.op(opI32Add)
			}

			fc.c.localTee(fc.tmpI1)
			fc.c.mem(opI32Load, 2, offICShapeID)
			fc.c.localGet(o.sidLocal)
			fc.c.op(opI32Ne)
			fc.c.localGet(fc.tmpI1)
			fc.c.mem(opI32Load, 2, offICHolderPtr)
			fc.c.op(opI32Or)
			fc.c.brIf(bailDepth)

			fc.c.localGet(fc.tmpI1)
			fc.c.mem(opI32Load, 2, offICSlotOffset)
			fc.c.localSet(s.slotOffLocal)
		}
	}

	fc.c.localGet(o.objPtrLocal)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
	fc.c.localSet(o.propPtrLocal)
}

func (fc *funcCompiler) mutVarStorageReg(lp *versionedLoop, sm *savedMutVar) uint32 {
	switch {
	case sm.promoted >= 0 && lp.promoted[sm.promoted].isI32:
		return lp.promoted[sm.promoted].i32Local
	case sm.promoted >= 0:
		return lp.promoted[sm.promoted].f64Local
	case sm.rep == repF64:
		return fc.varF64[sm.idx]
	case sm.rep == repI32:
		return fc.varI32[sm.idx]
	default:
		return fc.varLocal[sm.idx]
	}
}

// emitLoopHeaderSaves snapshots all loop-mutated locals/args at the top of a
// specUnbox loop header so any mid-iteration bailout restores exact entry state,
// and performs the register-only interrupt countdown when coarsenInt is enabled.
func (fc *funcCompiler) emitLoopHeaderSaves() {
	lp := fc.activeLoop
	if lp == nil || !lp.specUnbox {
		return
	}

	if lp.coarsenInt {
		fc.emitCoarsenedLoopInterruptCheck(lp)
	}

	for i := range lp.savedMuts {
		sm := &lp.savedMuts[i]
		fc.c.localGet(fc.mutVarStorageReg(lp, sm))
		fc.c.localSet(sm.saveLocal)
	}

	for i := range lp.sunkFields {
		sf := &lp.sunkFields[i]
		if sf.isI32 {
			fc.c.localGet(sf.i32Local)
		} else {
			fc.c.localGet(sf.f64Local)
		}

		fc.c.localSet(sf.saveLocal)
	}
}

func hasInnerBackedge(cfg *funcCFG, lp *versionedLoop) bool {
	for _, bID := range lp.bodyBlocks {
		for _, s := range cfg.blocks[bID].succs {
			if s.id <= bID && s.id != lp.header {
				return true
			}
		}
	}

	return false
}

func (fc *funcCompiler) emitFlushLoopInterruptCounter(lp *versionedLoop) {
	fc.mod.needMemory = true
	fc.c.localGet(paramCtx)
	fc.c.localGet(lp.intCntLocal)
	fc.c.mem(opI32Store, 2, fc.abi.OffCtxInterruptCounter)
}

func (fc *funcCompiler) emitCoarsenedLoopInterruptCheck(lp *versionedLoop) {
	fc.mod.needMemory = true
	fc.mod.useRT(rtPollInterrupt)

	fc.c.localGet(lp.intCntLocal)
	fc.c.i32Const(1)
	fc.c.op(opI32Sub)
	fc.c.localTee(lp.intCntLocal)
	fc.c.i32Const(0)
	fc.c.op(opI32LeS)
	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)

	fc.c.localGet(paramCtx)
	fc.c.i32Const(0)
	fc.c.mem(opI32Store, 2, fc.abi.OffCtxInterruptCounter)

	fc.emitLoopSpecBudgetAccelerate()

	fc.curPC = fc.cfg.insts[fc.cfg.blocks[lp.header].start].inst.PC
	fc.emitUpdateCurPC()
	fc.c.localGet(paramCtx)
	fc.c.callRT(rtPollInterrupt)
	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.emitLoopExitSync()
	fc.emitOnException(0, nil)
	fc.popFrame()
	fc.c.end()

	fc.c.localGet(paramCtx)
	fc.c.mem(opI32Load, 2, fc.abi.OffCtxInterruptCounter)
	fc.c.localSet(lp.intCntLocal)

	fc.popFrame()
	fc.c.end()
}

func (fc *funcCompiler) emitLoopSpecBudgetAccelerate() {
	if !fc.opt.EnableSpeculate || fc.spec != nil || fc.cfg.icCount <= 0 || !fc.abi.hasSpeculate() {
		return
	}

	off := fc.abi.OffFuncBCAOTSpecBudget
	fc.c.localGet(fc.fnBytecode)
	fc.c.mem(opI32Load, 2, off)
	fc.c.i32Const(1)
	fc.c.op(opI32GtU)
	fc.c.ifOpen(tVoid)
	fc.c.localGet(fc.fnBytecode)
	fc.c.i32Const(1)
	fc.c.mem(opI32Store, 2, off)
	fc.c.end()
}

func (fc *funcCompiler) emitLoopRestoreSaves() {
	lp := fc.activeLoop
	for i := range lp.savedMuts {
		sm := &lp.savedMuts[i]
		fc.c.localGet(sm.saveLocal)
		fc.c.localSet(fc.mutVarStorageReg(lp, sm))
	}

	for i := range lp.sunkFields {
		sf := &lp.sunkFields[i]
		fc.c.localGet(sf.saveLocal)

		if sf.isI32 {
			fc.c.localSet(sf.i32Local)
		} else {
			fc.c.localSet(sf.f64Local)
		}
	}
}

// emitLoopExitSync writes all live-in loop-promoted locals/args back into
// their canonical boxed varLocal/argLocal slots before leaving a specUnbox loop.
func (fc *funcCompiler) emitLoopExitSync() {
	lp := fc.activeLoop
	if lp == nil || !lp.specUnbox {
		return
	}

	for i := range lp.promoted {
		pv := &lp.promoted[i]
		if !pv.liveIn {
			continue
		}

		if pv.isI32 {
			if !pv.isArg && fc.varRepOf(pv.idx) == repF64 {
				fc.c.localGet(pv.i32Local)
				fc.c.op(opF64ConvertI32S)
				fc.c.localSet(fc.varF64[pv.idx])

				continue
			}

			fc.c.localGet(pv.i32Local)
			fc.c.op(opI64ExtendI32U)

			if pv.isArg {
				fc.c.localSet(fc.argLocal[pv.idx])
			} else {
				fc.c.localSet(fc.varLocal[pv.idx])
			}

			continue
		}

		fc.emitBoxNumberF64(pv.f64Local)

		if pv.isArg {
			fc.c.localSet(fc.argLocal[pv.idx])
		} else {
			fc.c.localSet(fc.varLocal[pv.idx])
		}
	}

	fc.emitFlushSunkFields(lp)

	if lp.coarsenInt {
		fc.emitFlushLoopInterruptCounter(lp)
	}
}

func (fc *funcCompiler) emitLoopGuardSunkFields(lp *versionedLoop, bailDepth uint32) {
	for i := range lp.sunkFields {
		sf := &lp.sunkFields[i]
		o := &lp.objs[sf.objIdx]

		if sf.shapeID == 0 {
			// Verify PutField IC entry 0 matches observed shape_id (guarantees
			// own writable non-length JS_PROP_NORMAL data property).
			fc.c.localGet(paramICData)

			if off := uint32(sf.putICIndex) * fc.abi.SizeofPropIC; off != 0 {
				fc.c.i32Const(int32(off))
				fc.c.op(opI32Add)
			}

			fc.c.localTee(fc.tmpI1)
			fc.c.mem(opI32Load, 2, offICShapeID)
			fc.c.localGet(o.sidLocal)
			fc.c.op(opI32Ne)
			fc.c.localGet(fc.tmpI1)
			fc.c.mem(opI32Load, 2, offICHolderPtr)
			fc.c.op(opI32Or)
			fc.c.brIf(bailDepth)

			fc.c.localGet(fc.tmpI1)
			fc.c.mem(opI32Load, 2, offICSlotOffset)
			fc.c.localSet(sf.slotOffLocal)

			fc.c.localGet(o.propPtrLocal)
			fc.c.localGet(sf.slotOffLocal)
			fc.c.op(opI32Add)
			fc.c.mem(opI64Load, 3, fc.abi.OffPropValue)
		} else {
			fc.c.localGet(o.propPtrLocal)
			fc.c.mem(opI64Load, 3, sf.slotOffset+fc.abi.OffPropValue)
		}

		fc.c.localSet(fc.tmpA)

		if sf.isI32 {
			fc.emitUnboxI32OrBail(fc.tmpA, sf.i32Local, bailDepth)
		} else {
			fc.emitUnboxNumberToF64OrSlow(fc.tmpA, sf.f64Local, bailDepth)
		}
	}
}

func (fc *funcCompiler) emitFlushSunkFields(lp *versionedLoop) {
	if len(lp.sunkFields) == 0 {
		return
	}

	fc.mod.needMemory = true

	for i := range lp.sunkFields {
		sf := &lp.sunkFields[i]
		o := &lp.objs[sf.objIdx]

		fc.c.localGet(o.propPtrLocal)

		if sf.shapeID == 0 {
			fc.c.localGet(sf.slotOffLocal)
			fc.c.op(opI32Add)
		}

		if sf.isI32 {
			fc.c.localGet(sf.i32Local)
			fc.c.op(opI64ExtendI32U)
		} else {
			fc.emitBoxNumberF64(sf.f64Local)
		}

		if sf.shapeID != 0 {
			fc.c.mem(opI64Store, 3, sf.slotOffset+fc.abi.OffPropValue)
		} else {
			fc.c.mem(opI64Store, 3, fc.abi.OffPropValue)
		}
	}
}

// emitLoopBailout aborts the current specUnbox iteration (before any heap
// mutation), frees any live RC operand-stack temporaries, and branches to the
// shared ctrlLoopMidBail epilogue outside the loop (which restores saved locals,
// syncs canonical slots, flushes interrupt counter, and branches to ctrlLoopBail).
// Borrowed operand slots (plan.skipPush[i]) are written with non-RC JSUndefined
// in emitBlockBody (compile.go), matching emitStackWaterfall's unwind invariant,
// so emitFreeIfRC on those slots is a guaranteed no-op.
func (fc *funcCompiler) emitLoopBailout(unwindDepth int) {
	for s := range unwindDepth {
		if s < len(fc.curInTypes) && fc.curInTypes[s] == vtAny {
			fc.emitFreeIfRC(fc.stackSlot[s])
		}
	}

	fc.c.br(fc.frameDepth(ctrlLoopMidBail, fc.activeLoop.header))
}

func (fc *funcCompiler) hasLiveRCStackBefore(unwindDepth, skipSlot int) bool {
	for s := range unwindDepth {
		if s == skipSlot {
			continue
		}

		if s < len(fc.curInTypes) && fc.curInTypes[s] == vtAny {
			return true
		}
	}

	return false
}

// emitLoopBailIf branches to ctrlLoopMidBail if the i32 condition on top of the
// Wasm stack is nonzero, using a single bare br_if when no live RC stack slots
// need freeing.
func (fc *funcCompiler) emitLoopBailIf(unwindDepth int) {
	if !fc.hasLiveRCStackBefore(unwindDepth, -1) {
		fc.c.brIf(fc.frameDepth(ctrlLoopMidBail, fc.activeLoop.header))

		return
	}

	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.emitLoopBailout(unwindDepth)
	fc.popFrame()
	fc.c.end()
}

// emitRefreshHoisted re-validates and reloads cached pointers/counts/lengths
// after a cold slow C call inside a Level 1 fast loop (zero hot-path cost).
func (fc *funcCompiler) emitRefreshHoisted() {
	lp := fc.activeLoop
	if lp == nil || lp.specUnbox {
		return
	}

	fc.mod.needMemory = true

	for i := range lp.arrays {
		a := &lp.arrays[i]
		if fc.activeLoopKind == loopVerDense {
			fc.emitRefreshDenseArray(a)
		} else {
			fc.emitRefreshTypedArray(a)
		}
	}

	for i := range lp.objs {
		fc.emitRefreshHoistedObj(&lp.objs[i])
	}
}

func (fc *funcCompiler) emitRefreshDenseArray(a *hoistedArray) {
	fc.emitLoadInvSource(a.src, fc.tmpA)

	fc.c.block(tVoid) // $done
	fc.c.block(tVoid) // $invalid

	fc.c.localGet(fc.tmpA)
	fc.c.u64Const(ObjectTagThreshold)
	fc.c.op(opI64LtU)
	fc.c.brIf(0)

	fc.c.localGet(fc.tmpA)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(fc.tmpPtr)
	fc.c.mem(opI32Load16U, 1, fc.abi.OffObjClassID)
	fc.c.i32Const(int32(fc.abi.ClassArray))
	fc.c.op(opI32Ne)
	fc.c.brIf(0)

	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI32Load8U, 0, fc.abi.OffObjFastArrayByte)
	fc.c.i32Const(int32(fc.abi.MaskObjFastArray))
	fc.c.op(opI32And)
	fc.c.op(opI32Eqz)
	fc.c.brIf(0)

	fc.c.localGet(fc.tmpPtr)
	fc.c.localSet(a.objPtrLocal)
	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjArrayCount)
	fc.c.localSet(a.cntLocal)
	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjArrayValues)
	fc.c.localSet(a.ptrLocal)

	if a.hasLen {
		fc.c.localGet(fc.tmpPtr)
		fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
		fc.c.mem(opI64Load, 3, fc.abi.OffPropValue)
		fc.c.localSet(a.lenLocal)
	}

	fc.c.br(1) // -> $done
	fc.c.end() // $invalid

	fc.c.i32Const(0)
	fc.c.localSet(a.cntLocal)
	fc.c.i32Const(0)
	fc.c.localSet(a.objPtrLocal)

	fc.c.end() // $done
}

func (fc *funcCompiler) emitRefreshTypedArray(a *hoistedArray) {
	fc.emitLoadInvSource(a.src, fc.tmpA)

	fc.c.block(tVoid) // $done
	fc.c.block(tVoid) // $invalid

	fc.c.localGet(fc.tmpA)
	fc.c.u64Const(ObjectTagThreshold)
	fc.c.op(opI64LtU)
	fc.c.brIf(0)

	fc.c.localGet(fc.tmpA)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(fc.tmpPtr)
	fc.c.mem(opI32Load16U, 1, fc.abi.OffObjClassID)
	fc.c.i32Const(int32(fc.abi.ClassUint8CArray))
	fc.c.op(opI32Sub)
	fc.c.localGet(a.kindLocal)
	fc.c.op(opI32Ne)
	fc.c.brIf(0)

	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjArrayTypedArray)
	fc.c.mem(opI32Load, 2, fc.abi.OffTypedArrayBuffer)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjArrayBuffer)
	fc.c.localTee(fc.tmpI0)
	fc.c.mem(opI32Load8U, 0, fc.abi.OffArrayBufferDetached)
	fc.c.brIf(0)

	if a.hasPut {
		fc.c.localGet(fc.tmpI0)
		fc.c.mem(opI32Load8U, 0, fc.abi.OffArrayBufferImmutable)
		fc.c.brIf(0)
	}

	fc.c.localGet(fc.tmpPtr)
	fc.c.localSet(a.objPtrLocal)
	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjArrayCount)
	fc.c.localTee(a.cntLocal)
	fc.c.i32Const(0)
	fc.c.op(opI32LeS)
	fc.c.brIf(0)

	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjArrayPtr)
	fc.c.localSet(a.ptrLocal)

	if a.hasLen {
		fc.c.localGet(a.cntLocal)
		fc.c.op(opI64ExtendI32U)
		fc.c.localSet(a.lenLocal)
	}

	fc.c.br(1) // -> $done
	fc.c.end() // $invalid

	fc.c.i32Const(0)
	fc.c.localSet(a.cntLocal)
	fc.c.i32Const(0)
	fc.c.localSet(a.objPtrLocal)

	fc.c.end() // $done
}

func (fc *funcCompiler) emitRefreshHoistedObj(o *hoistedObj) {
	fc.emitLoadInvSource(o.src, fc.tmpA)

	fc.c.block(tVoid) // $done
	fc.c.block(tVoid) // $invalid

	fc.c.localGet(fc.tmpA)
	fc.c.u64Const(ObjectTagThreshold)
	fc.c.op(opI64LtU)
	fc.c.brIf(0)

	fc.c.localGet(fc.tmpA)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjShape)
	fc.c.mem(opI32Load, 2, fc.abi.OffShapeID)

	if o.shapeID != 0 {
		fc.c.i32Const(int32(o.shapeID))
	} else {
		fc.c.localGet(o.sidLocal)
	}

	fc.c.op(opI32Ne)
	fc.c.brIf(0)

	fc.c.localGet(fc.tmpPtr)
	fc.c.localSet(o.objPtrLocal)
	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
	fc.c.localSet(o.propPtrLocal)

	fc.c.br(1) // -> $done
	fc.c.end() // $invalid

	fc.c.i32Const(0)
	fc.c.localSet(o.propPtrLocal)

	fc.c.end() // $done
}

// loopL1OpMayCallJS reports whether ci inside a Level 1 (non-specUnbox) fast
// loop can invoke ToPrimitive (valueOf/toString/@@toPrimitive) on a vtAny
// JS_TAG_OBJECT operand and therefore mutate hoisted arrays/objects/VarRefs.
func (fc *funcCompiler) loopL1OpMayCallJS(ci *cfgInst) bool {
	if fc.activeLoop == nil || fc.activeLoop.specUnbox {
		return false
	}

	d := ci.depth

	switch ci.inst.Op {
	case qjsbc.OpAdd, qjsbc.OpSub, qjsbc.OpMul, qjsbc.OpDiv, qjsbc.OpMod, qjsbc.OpPow,
		qjsbc.OpShl, qjsbc.OpSar, qjsbc.OpShr, qjsbc.OpAnd, qjsbc.OpXor, qjsbc.OpOr,
		qjsbc.OpLt, qjsbc.OpLte, qjsbc.OpGt, qjsbc.OpGte,
		qjsbc.OpEq, qjsbc.OpNeq:
		return fc.inType(d-2) == vtAny || fc.inType(d-1) == vtAny
	case qjsbc.OpNeg, qjsbc.OpPlus, qjsbc.OpInc, qjsbc.OpDec,
		qjsbc.OpPostInc, qjsbc.OpPostDec, qjsbc.OpNot, qjsbc.OpToPropkey2:
		return fc.inType(d-1) == vtAny
	case qjsbc.OpIncLoc, qjsbc.OpDecLoc:
		return fc.varRepOf(int(ci.inst.A)) == repAny
	case qjsbc.OpAddLoc:
		return fc.varRepOf(int(ci.inst.A)) == repAny || fc.inType(d-1) == vtAny
	case qjsbc.OpCall, qjsbc.OpCallMethod:
		return true
	default:
		return false
	}
}

// emitLoopL1PreCheck records in lp.needRefreshLocal whether any vtAny input to
// ci is a JS_TAG_OBJECT (the only ES2023 values that can invoke user JS during
// ToPrimitive). Returns true when emitLoopL1PostRefresh must follow emitInst.
func (fc *funcCompiler) emitLoopL1PreCheck(ci *cfgInst) bool {
	if !fc.loopL1OpMayCallJS(ci) {
		return false
	}

	lp := fc.activeLoop
	d := ci.depth
	first := true

	emitCheckObj := func(reg uint32) {
		fc.c.localGet(reg)
		fc.c.u64Const(ObjectTagThreshold)
		fc.c.op(opI64GeU)

		if !first {
			fc.c.op(opI32Or)
		}

		first = false
	}

	switch ci.inst.Op {
	case qjsbc.OpAdd, qjsbc.OpSub, qjsbc.OpMul, qjsbc.OpDiv, qjsbc.OpMod, qjsbc.OpPow,
		qjsbc.OpShl, qjsbc.OpSar, qjsbc.OpShr, qjsbc.OpAnd, qjsbc.OpXor, qjsbc.OpOr,
		qjsbc.OpLt, qjsbc.OpLte, qjsbc.OpGt, qjsbc.OpGte,
		qjsbc.OpEq, qjsbc.OpNeq:
		aReg, bReg, _, _ := fc.binOperandRegs(d-2, d-1)
		if fc.inType(d-2) == vtAny {
			emitCheckObj(aReg)
		}

		if fc.inType(d-1) == vtAny {
			emitCheckObj(bReg)
		}
	case qjsbc.OpNeg, qjsbc.OpPlus, qjsbc.OpInc, qjsbc.OpDec,
		qjsbc.OpPostInc, qjsbc.OpPostDec, qjsbc.OpNot, qjsbc.OpToPropkey2:
		reg := fc.stackSlot[d-1]
		if fc.activeUnaryBorrow.valid {
			reg = fc.activeUnaryBorrow.reg
		}

		emitCheckObj(reg)
	case qjsbc.OpIncLoc, qjsbc.OpDecLoc:
		fc.emitLoadVarBorrowed(int(ci.inst.A), fc.tmpA)
		emitCheckObj(fc.tmpA)
	case qjsbc.OpAddLoc:
		if fc.varRepOf(int(ci.inst.A)) == repAny {
			fc.emitLoadVarBorrowed(int(ci.inst.A), fc.tmpA)
			emitCheckObj(fc.tmpA)
		}

		if fc.inType(d-1) == vtAny {
			emitCheckObj(fc.stackSlot[d-1])
		}
	case qjsbc.OpCall, qjsbc.OpCallMethod:
		// An inlined call's $inline_bailout fallback may execute arbitrary JS;
		// always refresh hoisted caches after the call in Level 1.
		fc.c.i32Const(1)
		fc.c.localSet(lp.needRefreshLocal)

		return true
	}

	if first {
		return false
	}

	fc.c.localSet(lp.needRefreshLocal)

	return true
}

func (fc *funcCompiler) emitLoopL1PostRefresh() {
	fc.c.localGet(fc.activeLoop.needRefreshLocal)
	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.emitRefreshHoisted()
	fc.popFrame()
	fc.c.end()
}

// emitLoopVerInst intercepts local/arg/VarRef/step/propkey ops promoted inside
// a specUnbox fast loop. Returns true if ci was lowered here.
func (fc *funcCompiler) emitLoopVerInst(ci *cfgInst) bool {
	lp := fc.activeLoop
	if lp == nil || !lp.specUnbox {
		return false
	}

	if fc.emitLoopVerLocalInst(lp, ci) {
		return true
	}

	return fc.emitLoopVerArgOrOpInst(lp, ci)
}

func (fc *funcCompiler) emitLoopVerLocalInst(lp *versionedLoop, ci *cfgInst) bool {
	in := ci.inst
	idx := int(in.A)
	d := ci.depth

	switch in.Op {
	case qjsbc.OpGetLoc, qjsbc.OpGetLocCheck:
		if pIdx, ok := lp.promotedLocMap[idx]; ok {
			fc.emitLoopLoadPromoted(&lp.promoted[pIdx], d)

			return true
		}

		return fc.emitLoopLoadNumSource(lp, d)
	case qjsbc.OpPutLoc, qjsbc.OpSetLoc, qjsbc.OpPutLocCheck:
		if pIdx, ok := lp.promotedLocMap[idx]; ok {
			fc.emitLoopStorePromoted(&lp.promoted[pIdx], d-1)

			return true
		}
	case qjsbc.OpIncLoc, qjsbc.OpDecLoc:
		if pIdx, ok := lp.promotedLocMap[idx]; ok {
			fc.emitLoopStepPromotedLocal(lp, &lp.promoted[pIdx], idx, in.Op == qjsbc.OpIncLoc, ci.depth)

			return true
		}
	case qjsbc.OpAddLoc:
		if pIdx, ok := lp.promotedLocMap[idx]; ok {
			fc.emitLoopAddPromotedLocal(&lp.promoted[pIdx], d-1, ci.depth)

			return true
		}
	}

	return false
}

func (fc *funcCompiler) emitLoopLoadPromoted(pv *promotedVar, dstSlot int) {
	if pv.isI32 {
		fc.c.localGet(pv.i32Local)
		fc.c.localSet(fc.stackI32[dstSlot])
	} else {
		fc.c.localGet(pv.f64Local)
		fc.c.localSet(fc.stackF64[dstSlot])
	}
}

func (fc *funcCompiler) emitLoopStorePromoted(pv *promotedVar, srcSlot int) {
	if pv.isI32 {
		fc.c.localGet(fc.stackI32[srcSlot])
		fc.c.localSet(pv.i32Local)
	} else {
		fc.emitPushStackF64(srcSlot, fc.inType(srcSlot))
		fc.c.localSet(pv.f64Local)
	}
}

func (fc *funcCompiler) emitLoopLoadNumSource(lp *versionedLoop, dstSlot int) bool {
	nsIdx, ok := lp.numSourceInst[fc.curInstIdx]
	if !ok {
		return false
	}

	ns := &lp.numSources[nsIdx]
	if ns.isI32 {
		fc.c.localGet(ns.i32Local)
		fc.c.localSet(fc.stackI32[dstSlot])
	} else {
		fc.c.localGet(ns.f64Local)
		fc.c.localSet(fc.stackF64[dstSlot])
	}

	return true
}

func (fc *funcCompiler) emitLoopStepPromotedLocal(
	lp *versionedLoop,
	pv *promotedVar,
	idx int,
	isInc bool,
	unwindDepth int,
) {
	if pv.isI32 {
		if lp.isSafeNoOvfLoc(idx) || lp.hasI32Proof(fc.curInstIdx, i32ProofNoOvf) {
			delta := int32(1)
			if !isInc {
				delta = -1
			}

			fc.c.localGet(pv.i32Local)
			fc.c.i32Const(delta)
			fc.c.op(opI32Add)
			fc.c.localSet(pv.i32Local)
		} else {
			fc.emitLoopSpecI32Step(pv.i32Local, pv.i32Local, isInc, unwindDepth)
		}

		return
	}

	fc.c.localGet(pv.f64Local)

	if isInc {
		fc.c.f64Const(1.0)
	} else {
		fc.c.f64Const(-1.0)
	}

	fc.c.op(opF64Add)
	fc.c.localSet(pv.f64Local)
}

func (fc *funcCompiler) emitLoopAddPromotedLocal(pv *promotedVar, srcSlot, unwindDepth int) {
	if pv.isI32 {
		fc.emitLoopSpecI32AddSub(pv.i32Local, fc.stackI32[srcSlot], pv.i32Local, true, unwindDepth)

		return
	}

	fc.c.localGet(pv.f64Local)
	fc.emitPushStackF64(srcSlot, fc.inType(srcSlot))
	fc.c.op(opF64Add)
	fc.c.localSet(pv.f64Local)
}

func (fc *funcCompiler) emitLoopVerArgOrOpInst(lp *versionedLoop, ci *cfgInst) bool {
	if fc.emitLoopVerI32Op(ci) || fc.emitLoopVerSunkFieldInst(lp, ci) {
		return true
	}

	in := ci.inst
	idx := int(in.A)
	d := ci.depth

	switch in.Op {
	case qjsbc.OpToPropkey2:
		if lp.propkeyInst[fc.curInstIdx] && fc.outType(d-1) == vtInt32 {
			fc.emitLoopSpecToPropkey2(ci)

			return true
		}
	case qjsbc.OpGetArg:
		if pIdx, ok := lp.promotedArgMap[idx]; ok {
			fc.emitLoopLoadPromoted(&lp.promoted[pIdx], d)

			return true
		}

		return fc.emitLoopLoadNumSource(lp, d)
	case qjsbc.OpPutArg, qjsbc.OpSetArg:
		if pIdx, ok := lp.promotedArgMap[idx]; ok {
			fc.emitLoopStorePromoted(&lp.promoted[pIdx], d-1)

			return true
		}
	case qjsbc.OpReturn, qjsbc.OpReturnUndef:
		fc.emitFlushSunkFields(lp)

		if lp.coarsenInt {
			fc.emitFlushLoopInterruptCounter(lp)
		}

		return false
	case qjsbc.OpGetVarRef:
		return fc.emitLoopLoadNumSource(lp, d)
	}

	return false
}

func (fc *funcCompiler) emitLoopVerSunkFieldInst(lp *versionedLoop, ci *cfgInst) bool {
	sfIdx, ok := lp.sunkFieldInsts[fc.curInstIdx]
	if !ok {
		return false
	}

	sf := &lp.sunkFields[sfIdx]
	d := ci.depth

	switch ci.inst.Op {
	case qjsbc.OpGetField:
		if !fc.hasBorrowedObj {
			fc.emitFreeKnownObj(fc.stackSlot[d-1], lp.objs[sf.objIdx].objPtrLocal)
		}

		if sf.isI32 {
			fc.c.localGet(sf.i32Local)
			fc.c.localSet(fc.stackI32[d-1])
		} else {
			fc.c.localGet(sf.f64Local)
			fc.c.localSet(fc.stackF64[d-1])
		}

		return true
	case qjsbc.OpGetField2:
		if sf.isI32 {
			fc.c.localGet(sf.i32Local)
			fc.c.localSet(fc.stackI32[d])
		} else {
			fc.c.localGet(sf.f64Local)
			fc.c.localSet(fc.stackF64[d])
		}

		return true
	case qjsbc.OpPutField:
		if sf.isI32 {
			fc.c.localGet(fc.stackI32[d-1])
			fc.c.localSet(sf.i32Local)
		} else {
			fc.emitPushStackF64(d-1, fc.inType(d-1))
			fc.c.localSet(sf.f64Local)
		}

		if !fc.hasBorrowedObj {
			fc.emitFreeKnownObj(fc.stackSlot[d-2], lp.objs[sf.objIdx].objPtrLocal)
		}

		return true
	default:
		return false
	}
}

func (fc *funcCompiler) emitLoopVerI32Op(ci *cfgInst) bool {
	op := ci.inst.Op
	d := ci.depth

	switch op {
	case qjsbc.OpAdd, qjsbc.OpSub, qjsbc.OpMul, qjsbc.OpShr:
		if fc.inType(d-2) != vtInt32 || fc.inType(d-1) != vtInt32 || fc.outType(d-2) != vtInt32 {
			return false
		}

		a, b := fc.stackI32[d-2], fc.stackI32[d-1]

		switch op {
		case qjsbc.OpAdd:
			fc.emitLoopSpecI32AddSub(a, b, a, true, d)
		case qjsbc.OpSub:
			fc.emitLoopSpecI32AddSub(a, b, a, false, d)
		case qjsbc.OpMul:
			fc.emitLoopSpecI32Mul(a, b, a, d)
		case qjsbc.OpShr:
			fc.emitLoopSpecI32Shr(a, b, a, d)
		}

		return true
	case qjsbc.OpNeg:
		if fc.inType(d-1) == vtInt32 && fc.outType(d-1) == vtInt32 {
			fc.emitLoopSpecI32Neg(fc.stackI32[d-1], fc.stackI32[d-1], d)

			return true
		}
	case qjsbc.OpInc, qjsbc.OpDec:
		if fc.inType(d-1) == vtInt32 && fc.outType(d-1) == vtInt32 {
			fc.emitLoopSpecI32Step(fc.stackI32[d-1], fc.stackI32[d-1], op == qjsbc.OpInc, d)

			return true
		}
	case qjsbc.OpPostInc, qjsbc.OpPostDec:
		if fc.inType(d-1) == vtInt32 && fc.outType(d-1) == vtInt32 && fc.outType(d) == vtInt32 {
			fc.emitLoopSpecI32Step(fc.stackI32[d-1], fc.stackI32[d], op == qjsbc.OpPostInc, d)

			return true
		}
	}

	return false
}

func (lp *versionedLoop) hasI32Proof(instIdx int, flag i32OpProof) bool {
	return lp != nil && lp.i32Proof != nil && lp.i32Proof[instIdx]&flag == flag
}

func (fc *funcCompiler) emitLoopSpecI32AddSub(a, b, dst uint32, isAdd bool, unwindDepth int) {
	if fc.activeLoop.hasI32Proof(fc.curInstIdx, i32ProofNoOvf) {
		fc.c.localGet(a)
		fc.c.localGet(b)

		if isAdd {
			fc.c.op(opI32Add)
		} else {
			fc.c.op(opI32Sub)
		}

		fc.c.localSet(dst)

		return
	}

	fc.c.localGet(a)
	fc.c.op(opI64ExtendI32S)
	fc.c.localGet(b)
	fc.c.op(opI64ExtendI32S)

	if isAdd {
		fc.c.op(opI64Add)
	} else {
		fc.c.op(opI64Sub)
	}

	fc.c.localTee(fc.tmpRes)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(fc.tmpI0)
	fc.c.op(opI64ExtendI32S)
	fc.c.localGet(fc.tmpRes)
	fc.c.op(opI64Ne)
	fc.emitLoopBailIf(unwindDepth)

	fc.c.localGet(fc.tmpI0)
	fc.c.localSet(dst)
}

func (fc *funcCompiler) emitLoopSpecI32Mul(a, b, dst uint32, unwindDepth int) {
	var proof i32OpProof
	if fc.activeLoop != nil && fc.activeLoop.i32Proof != nil {
		proof = fc.activeLoop.i32Proof[fc.curInstIdx]
	}

	noOvf := proof&i32ProofNoOvf != 0
	noNegZero := proof&i32ProofNoNegZero != 0

	if noOvf && noNegZero {
		fc.c.localGet(a)
		fc.c.localGet(b)
		fc.c.op(opI32Mul)
		fc.c.localSet(dst)

		return
	}

	if noOvf {
		switch {
		case proof&i32ProofMulBNonNeg != 0:
			fc.c.localGet(b)
			fc.c.op(opI32Eqz)
			fc.c.localGet(a)
			fc.c.i32Const(0)
			fc.c.op(opI32LtS)
			fc.c.op(opI32And)
			fc.emitLoopBailIf(unwindDepth)

			fc.c.localGet(a)
			fc.c.localGet(b)
			fc.c.op(opI32Mul)
			fc.c.localSet(dst)
		case proof&i32ProofMulANonNeg != 0:
			fc.c.localGet(a)
			fc.c.op(opI32Eqz)
			fc.c.localGet(b)
			fc.c.i32Const(0)
			fc.c.op(opI32LtS)
			fc.c.op(opI32And)
			fc.emitLoopBailIf(unwindDepth)

			fc.c.localGet(a)
			fc.c.localGet(b)
			fc.c.op(opI32Mul)
			fc.c.localSet(dst)
		default:
			fc.c.localGet(a)
			fc.c.localGet(b)
			fc.c.op(opI32Mul)
			fc.c.localTee(fc.tmpI0)
			fc.c.op(opI32Eqz)
			fc.c.localGet(a)
			fc.c.localGet(b)
			fc.c.op(opI32Or)
			fc.c.i32Const(0)
			fc.c.op(opI32LtS)
			fc.c.op(opI32And)
			fc.emitLoopBailIf(unwindDepth)

			fc.c.localGet(fc.tmpI0)
			fc.c.localSet(dst)
		}

		return
	}

	fc.c.localGet(a)
	fc.c.op(opI64ExtendI32S)
	fc.c.localGet(b)
	fc.c.op(opI64ExtendI32S)
	fc.c.op(opI64Mul)
	fc.c.localTee(fc.tmpRes)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(fc.tmpI0)
	fc.c.op(opI64ExtendI32S)
	fc.c.localGet(fc.tmpRes)
	fc.c.op(opI64Ne)

	if !noNegZero {
		// Guard against ES2023 negative zero: result == 0 && (a | b) < 0.
		fc.c.localGet(fc.tmpI0)
		fc.c.op(opI32Eqz)
		fc.c.localGet(a)
		fc.c.localGet(b)
		fc.c.op(opI32Or)
		fc.c.i32Const(0)
		fc.c.op(opI32LtS)
		fc.c.op(opI32And)
		fc.c.op(opI32Or)
	}

	fc.emitLoopBailIf(unwindDepth)

	fc.c.localGet(fc.tmpI0)
	fc.c.localSet(dst)
}

func (fc *funcCompiler) emitLoopSpecI32Neg(src, dst uint32, unwindDepth int) {
	noOvf := fc.activeLoop.hasI32Proof(fc.curInstIdx, i32ProofNoOvf)
	noNegZero := fc.activeLoop.hasI32Proof(fc.curInstIdx, i32ProofNoNegZero)

	switch {
	case noOvf && noNegZero:
	case noOvf:
		fc.c.localGet(src)
		fc.c.op(opI32Eqz)
		fc.emitLoopBailIf(unwindDepth)
	case noNegZero:
		fc.c.localGet(src)
		fc.c.i32Const(-0x80000000)
		fc.c.op(opI32Eq)
		fc.emitLoopBailIf(unwindDepth)
	default:
		// Guard against -0 (src == 0) and INT32_MIN overflow (src == -0x80000000).
		fc.c.localGet(src)
		fc.c.op(opI32Eqz)
		fc.c.localGet(src)
		fc.c.i32Const(-0x80000000)
		fc.c.op(opI32Eq)
		fc.c.op(opI32Or)
		fc.emitLoopBailIf(unwindDepth)
	}

	fc.c.i32Const(0)
	fc.c.localGet(src)
	fc.c.op(opI32Sub)
	fc.c.localSet(dst)
}

func (fc *funcCompiler) emitLoopSpecI32Shr(a, b, dst uint32, unwindDepth int) {
	if fc.activeLoop.hasI32Proof(fc.curInstIdx, i32ProofShrNonNeg) {
		fc.c.localGet(a)
		fc.c.localGet(b)
		fc.c.op(opI32ShrU)
		fc.c.localSet(dst)

		return
	}

	fc.c.localGet(a)
	fc.c.localGet(b)
	fc.c.op(opI32ShrU)
	fc.c.localTee(fc.tmpI0)
	fc.c.i32Const(0)
	fc.c.op(opI32LtS)
	fc.emitLoopBailIf(unwindDepth)

	fc.c.localGet(fc.tmpI0)
	fc.c.localSet(dst)
}

func (fc *funcCompiler) emitLoopSpecToPropkey2(ci *cfgInst) {
	keyIdx := ci.depth - 1
	keyT := fc.inType(keyIdx)

	if keyT.isUnboxedI32() {
		return
	}

	fc.c.block(tVoid) // $done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.block(tVoid) // $bail
	fc.pushFrame(ctrlBlock, -1)

	fc.emitLoopExtractKeyI32(keyIdx, keyT, false, 0, 0)
	fc.c.localGet(fc.tmpI0)
	fc.c.localSet(fc.stackI32[keyIdx])
	fc.c.br(1)

	fc.popFrame()
	fc.c.end() // $bail
	fc.emitLoopBailout(ci.depth)
	fc.popFrame()
	fc.c.end() // $done
}

// emitLoopSpecI32Step computes dst = src +/- 1 with signed int32 overflow
// bailout inside a specUnbox fast loop (omitting the overflow check when BCE
// proved the induction step cannot overflow across the loop).
func (fc *funcCompiler) emitLoopSpecI32Step(src, dst uint32, isInc bool, unwindDepth int) {
	delta := int32(1)
	if !isInc {
		delta = -1
	}

	if !fc.activeLoop.isNoOvfStepInst(fc.curInstIdx) &&
		!fc.activeLoop.hasI32Proof(fc.curInstIdx, i32ProofNoOvf) {
		bound := int32(0x7fffffff)
		if !isInc {
			bound = -0x80000000
		}

		fc.c.localGet(src)
		fc.c.i32Const(bound)
		fc.c.op(opI32Eq)
		fc.emitLoopBailIf(unwindDepth)
	}

	fc.c.localGet(src)
	fc.c.i32Const(delta)
	fc.c.op(opI32Add)
	fc.c.localSet(dst)
}

// emitLoopVerGetLength lowers OpGetLength on a hoisted dense array or TypedArray.
func (fc *funcCompiler) emitLoopVerGetLength(ci *cfgInst) bool {
	lp := fc.activeLoop
	if lp == nil {
		return false
	}

	arrIdx, ok := lp.arrayInsts[fc.curInstIdx]
	if !ok {
		return false
	}

	a := &lp.arrays[arrIdx]
	stackObjSlot := fc.stackSlot[ci.depth-1]
	borrowed := fc.hasBorrowedObj

	if lp.specUnbox {
		if !borrowed {
			fc.emitFreeKnownObj(stackObjSlot, a.objPtrLocal)
		}

		fc.c.localGet(a.lenI32Local)
		fc.c.localSet(fc.stackI32[ci.depth-1])

		return true
	}

	// Level 1: check objPtrLocal != 0 (invalidated only after a cold slow path).
	fc.c.localGet(a.objPtrLocal)
	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)

	if !borrowed {
		fc.emitFreeKnownObj(stackObjSlot, a.objPtrLocal)
	}

	fc.c.localGet(a.lenLocal)
	fc.c.localSet(stackObjSlot)
	fc.c.elseOp()

	if borrowed {
		fc.emitMaterializeBorrowedObj(stackObjSlot, fc.borrowedIsThis, ci.depth-1, ci.catches)
	}

	fc.emitGetFieldSlow(ci, false, AtomLength)
	fc.emitRefreshHoisted()
	fc.popFrame()
	fc.c.end()

	return true
}

// emitLoopVerGetArrayEl lowers OpGetArrayEl / OpGetArrayEl2 on a hoisted dense
// JS_CLASS_ARRAY or TypedArray.
func (fc *funcCompiler) emitLoopVerGetArrayEl(ci *cfgInst, keepObj bool) bool {
	lp := fc.activeLoop
	if lp == nil {
		return false
	}

	arrIdx, ok := lp.arrayInsts[fc.curInstIdx]
	if !ok {
		return false
	}

	a := &lp.arrays[arrIdx]
	if lp.specUnbox {
		fc.emitLoopSpecGetArrayEl(ci, a, keepObj)

		return true
	}

	fc.emitLoopL1GetArrayEl(ci, a, keepObj)

	return true
}

// emitLoopExtractKeyI32 converts keyIdx into an int32 in fc.tmpI0, branching
// to label missDepth if key is not an exact int32.
func (fc *funcCompiler) emitLoopExtractKeyI32(
	keyIdx int,
	keyT valType,
	borrowedKey bool,
	borrowedKeyReg uint32,
	missDepth uint32,
) {
	switch {
	case keyT.isUnboxedI32():
		fc.c.localGet(fc.stackI32[keyIdx])
		fc.c.localSet(fc.tmpI0)
	case keyT.isUnboxedF64():
		fc.c.localGet(fc.stackF64[keyIdx])
		fc.c.fc(fcI32TruncSatF64S)
		fc.c.localTee(fc.tmpI0)
		fc.c.op(opF64ConvertI32S)
		fc.c.localGet(fc.stackF64[keyIdx])
		fc.c.op(opF64Ne)
		fc.c.brIf(missDepth)
	default:
		keySlot := fc.stackSlot[keyIdx]
		if borrowedKey {
			keySlot = borrowedKeyReg
		}

		fc.c.localGet(keySlot)
		fc.c.u64Const(1 << 32)
		fc.c.op(opI64GeU)
		fc.c.brIf(missDepth)
		fc.c.localGet(keySlot)
		fc.c.op(opI32WrapI64)
		fc.c.localSet(fc.tmpI0)
	}
}

func (fc *funcCompiler) emitLoopSpecGetArrayEl(ci *cfgInst, a *hoistedArray, keepObj bool) {
	objIdx := ci.depth - 2
	keyIdx := ci.depth - 1
	keyT := fc.inType(keyIdx)
	borrowed := fc.hasBorrowedObj && !keepObj
	borrowedKey := fc.activeBinBorrow.hasB && !keepObj
	dstSlot := objIdx

	if keepObj {
		dstSlot = keyIdx
	}

	wantI32 := fc.outType(dstSlot) == vtInt32
	noBail := fc.activeLoop.isNoBailGetInst(fc.curInstIdx)
	skipBounds := keyT == vtInt32 && (fc.activeLoop.isBCEInst(fc.curInstIdx) || noBail)

	fc.mod.needMemory = true

	if skipBounds && fc.emitLoopSpecGetArrayElDirect(ci, a, objIdx, keyIdx, dstSlot, keepObj, borrowed, wantI32, noBail) {
		return
	}

	fc.c.block(tVoid) // $done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.block(tVoid) // $bail
	fc.pushFrame(ctrlBlock, -1)

	fc.emitLoopExtractKeyI32(keyIdx, keyT, borrowedKey, fc.activeBinBorrow.regB, 0)

	if !skipBounds {
		// Bounds check against cached count.
		fc.c.localGet(fc.tmpI0)
		fc.c.localGet(a.cntLocal)
		fc.c.op(opI32GeU)
		fc.c.brIf(0) // -> $bail
	}

	fc.emitLoopSpecGetArrayElLoad(a, objIdx, dstSlot, keepObj, borrowed, wantI32)

	fc.c.br(1) // -> $done
	fc.popFrame()
	fc.c.end() // $bail

	fc.emitLoopBailout(ci.depth)

	fc.popFrame()
	fc.c.end() // $done
}

func (fc *funcCompiler) emitLoopSpecGetArrayElDirect(
	ci *cfgInst,
	a *hoistedArray,
	objIdx, keyIdx, dstSlot int,
	keepObj, borrowed, wantI32, noBail bool,
) bool {
	// TypedArray load with BCE-proven i32 key cannot fail at runtime.
	if fc.activeLoopKind == loopVerTypedArray {
		if wantI32 {
			fc.emitCachedTALoadI32(a, fc.stackI32[keyIdx], fc.stackI32[dstSlot])
		} else {
			fc.emitCachedTALoadF64(a, fc.stackI32[keyIdx], fc.stackF64[dstSlot])
		}

		if !keepObj && !borrowed {
			fc.emitFreeKnownObj(fc.stackSlot[objIdx], a.objPtrLocal)
		}

		return true
	}

	// Dense array load proven in-bounds AND numeric/int32 by loop-entry pre-scan
	// or earlier non-aliased same-index read in this iteration: zero bailout.
	if noBail && fc.activeLoopKind == loopVerDense {
		fc.c.localGet(a.ptrLocal)
		fc.c.localGet(fc.stackI32[keyIdx])
		fc.c.i32Const(3)
		fc.c.op(opI32Shl)
		fc.c.op(opI32Add)
		fc.c.mem(opI64Load, 3, 0)

		if wantI32 {
			fc.c.op(opI32WrapI64)
			fc.c.localSet(fc.stackI32[dstSlot])
		} else {
			fc.c.localSet(fc.tmpRes)
			fc.emitUnboxKnownNumberToF64(fc.tmpRes, fc.stackF64[dstSlot])
		}

		if !keepObj && !borrowed {
			fc.emitFreeKnownObj(fc.stackSlot[objIdx], a.objPtrLocal)
		}

		return true
	}

	// Dense array load with BCE-proven i32 key, borrowed receiver, and no live RC
	// stack temps: straight-line load + tag check branching directly to $mid_bail.
	if fc.activeLoopKind == loopVerDense && !keepObj && borrowed &&
		!fc.hasLiveRCStackBefore(ci.depth, objIdx) {
		midBail := fc.frameDepth(ctrlLoopMidBail, fc.activeLoop.header)

		fc.c.localGet(a.ptrLocal)
		fc.c.localGet(fc.stackI32[keyIdx])
		fc.c.i32Const(3)
		fc.c.op(opI32Shl)
		fc.c.op(opI32Add)
		fc.c.mem(opI64Load, 3, 0)

		if wantI32 {
			fc.c.localTee(fc.tmpRes)
			fc.c.u64Const(1 << 32)
			fc.c.op(opI64GeU)
			fc.c.brIf(midBail)
			fc.c.localGet(fc.tmpRes)
			fc.c.op(opI32WrapI64)
			fc.c.localSet(fc.stackI32[dstSlot])
		} else {
			fc.c.localSet(fc.tmpRes)
			fc.emitUnboxNumberToF64OrSlow(fc.tmpRes, fc.stackF64[dstSlot], midBail)
		}

		return true
	}

	return false
}

func (fc *funcCompiler) emitLoopSpecGetArrayElLoad(
	a *hoistedArray,
	objIdx, dstSlot int,
	keepObj, borrowed, wantI32 bool,
) {
	if wantI32 {
		if fc.activeLoopKind == loopVerDense {
			fc.c.localGet(a.ptrLocal)
			fc.c.localGet(fc.tmpI0)
			fc.c.i32Const(3)
			fc.c.op(opI32Shl)
			fc.c.op(opI32Add)
			fc.c.mem(opI64Load, 3, 0)
			fc.c.localTee(fc.tmpRes)
			fc.c.u64Const(1 << 32)
			fc.c.op(opI64GeU)
			fc.c.brIf(0) // -> $bail (non-int32 element)

			fc.c.localGet(fc.tmpRes)
			fc.c.op(opI32WrapI64)
			fc.c.localSet(fc.tmpI1)
		} else {
			fc.emitCachedTALoadI32(a, fc.tmpI0, fc.tmpI1)
		}

		if !keepObj && !borrowed {
			fc.emitFreeKnownObj(fc.stackSlot[objIdx], a.objPtrLocal)
		}

		fc.c.localGet(fc.tmpI1)
		fc.c.localSet(fc.stackI32[dstSlot])

		return
	}

	if fc.activeLoopKind == loopVerDense {
		fc.c.localGet(a.ptrLocal)
		fc.c.localGet(fc.tmpI0)
		fc.c.i32Const(3)
		fc.c.op(opI32Shl)
		fc.c.op(opI32Add)
		fc.c.mem(opI64Load, 3, 0)
		fc.c.localSet(fc.tmpRes)
		fc.emitUnboxNumberToF64OrSlow(fc.tmpRes, fc.tmpF0, 0)
	} else {
		fc.emitCachedTALoadF64(a, fc.tmpI0, fc.tmpF0)
	}

	if !keepObj && !borrowed {
		fc.emitFreeKnownObj(fc.stackSlot[objIdx], a.objPtrLocal)
	}

	fc.c.localGet(fc.tmpF0)
	fc.c.localSet(fc.stackF64[dstSlot])
}

// emitCachedTALoadI32 loads element idx from a cached signed-i32-safe TypedArray
// (kinds 0..5: Uint8C, Int8, Uint8, Int16, Uint16, Int32) into dstI32.
func (fc *funcCompiler) emitCachedTALoadI32(a *hoistedArray, idxLocal, dstI32 uint32) {
	emitAddr := func(shift int32) {
		fc.c.localGet(a.ptrLocal)
		fc.c.localGet(idxLocal)

		if shift != 0 {
			fc.c.i32Const(shift)
			fc.c.op(opI32Shl)
		}

		fc.c.op(opI32Add)
	}

	fc.c.localGet(a.kindLocal)
	fc.c.i32Const(5) // Int32Array
	fc.c.op(opI32Eq)
	fc.c.ifOpen(tI32)
	emitAddr(2)
	fc.c.mem(opI32Load, 2, 0)
	fc.c.elseOp()

	// 4 arms: 0=u8/u8c, 1=i8, 2=i16, 3=u16.
	fc.c.block(tI32) // $ta_i32_done

	for range 4 {
		fc.c.block(tVoid)
	}

	fc.c.localGet(a.kindLocal)
	fc.c.brTable([]uint32{0, 1, 0, 2, 3}, 3)

	// Arm 0: Uint8 / Uint8C.
	fc.c.end()
	emitAddr(0)
	fc.c.mem(opI32Load8U, 0, 0)
	fc.c.br(3)

	// Arm 1: Int8.
	fc.c.end()
	emitAddr(0)
	fc.c.mem(opI32Load8S, 0, 0)
	fc.c.br(2)

	// Arm 2: Int16.
	fc.c.end()
	emitAddr(1)
	fc.c.mem(opI32Load16S, 1, 0)
	fc.c.br(1)

	// Arm 3: Uint16.
	fc.c.end()
	emitAddr(1)
	fc.c.mem(opI32Load16U, 1, 0)

	fc.c.end() // $ta_i32_done
	fc.c.end() // if/else
	fc.c.localSet(dstI32)
}

func (fc *funcCompiler) emitLoopL1GetArrayEl(ci *cfgInst, a *hoistedArray, keepObj bool) {
	objIdx := ci.depth - 2
	keyIdx := ci.depth - 1
	keyT := fc.inType(keyIdx)
	stackObjSlot := fc.stackSlot[objIdx]
	keySlot := fc.stackSlot[keyIdx]
	borrowed := fc.hasBorrowedObj && !keepObj
	borrowedKey := fc.activeBinBorrow.hasB && !keepObj

	fc.mod.needMemory = true
	fc.c.block(tVoid) // $done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.block(tVoid) // $slow
	fc.pushFrame(ctrlBlock, -1)

	fc.emitLoopExtractKeyI32(keyIdx, keyT, borrowedKey, fc.activeBinBorrow.regB, 0)

	fc.c.localGet(fc.tmpI0)
	fc.c.localGet(a.cntLocal)
	fc.c.op(opI32GeU)
	fc.c.brIf(0) // -> $slow

	if fc.activeLoopKind == loopVerDense {
		fc.c.localGet(a.ptrLocal)
		fc.c.localGet(fc.tmpI0)
		fc.c.i32Const(3)
		fc.c.op(opI32Shl)
		fc.c.op(opI32Add)
		fc.c.mem(opI64Load, 3, 0)
		fc.c.localSet(fc.tmpRes)
		fc.emitDupIfRC(fc.tmpRes)
	} else {
		fc.emitCachedTALoadBoxed(a, fc.tmpI0, fc.tmpRes)
	}

	if keepObj {
		fc.c.localGet(fc.tmpRes)
		fc.c.localSet(keySlot)
	} else {
		if !borrowed {
			fc.emitFreeKnownObj(stackObjSlot, a.objPtrLocal)
		}

		fc.c.localGet(fc.tmpRes)
		fc.c.localSet(stackObjSlot)
	}

	fc.c.br(1) // -> $done
	fc.popFrame()
	fc.c.end() // $slow

	if borrowed {
		fc.emitMaterializeBorrowedObj(stackObjSlot, fc.borrowedIsThis, ci.depth, ci.catches)
	}

	if borrowedKey {
		fc.emitMaterializeBorrowedSlot(keyIdx, fc.activeBinBorrow.regB)
	} else {
		fc.emitEnsureStackBoxed(keyIdx, keyT)
	}

	fc.emitGetArrayElSlow(ci, keepObj)
	fc.emitRefreshHoisted()

	fc.popFrame()
	fc.c.end() // $done
}

// emitLoopVerPutArrayEl lowers OpPutArrayEl on a hoisted dense array or TypedArray.
func (fc *funcCompiler) emitLoopVerPutArrayEl(ci *cfgInst) bool {
	lp := fc.activeLoop
	if lp == nil {
		return false
	}

	arrIdx, ok := lp.arrayInsts[fc.curInstIdx]
	if !ok {
		return false
	}

	a := &lp.arrays[arrIdx]
	if lp.specUnbox {
		fc.emitLoopSpecPutArrayEl(ci, a)

		return true
	}

	fc.emitLoopL1PutArrayEl(ci, a)

	return true
}

func (fc *funcCompiler) emitLoopFastArrayStore(a *hoistedArray, valIdx int, valT valType) {
	if fc.activeLoopKind == loopVerDense {
		fc.c.localGet(a.ptrLocal)
		fc.c.localGet(fc.tmpI0)
		fc.c.i32Const(3)
		fc.c.op(opI32Shl)
		fc.c.op(opI32Add)
		fc.c.localTee(fc.tmpI1)
		fc.c.mem(opI64Load, 3, 0)
		fc.c.localSet(fc.tmpOld)

		fc.c.localGet(fc.tmpI1)

		if valT.isUnboxedF64() {
			fc.emitBoxF64ToJSValue(fc.stackF64[valIdx])
		} else {
			fc.emitPushStackBoxed(valIdx, valT)
		}

		fc.c.mem(opI64Store, 3, 0)
		fc.emitFreeIfRC(fc.tmpOld)

		return
	}

	fc.emitCachedTAStore(a, fc.tmpI0, valIdx, valT, 0)
}

func (fc *funcCompiler) emitLoopSpecPutArrayEl(ci *cfgInst, a *hoistedArray) {
	objIdx := ci.depth - 3
	keyIdx := ci.depth - 2
	valIdx := ci.depth - 1
	keyT := fc.inType(keyIdx)
	valT := fc.inType(valIdx)
	borrowed := fc.hasBorrowedObj
	borrowedKey := fc.activeBinBorrow.hasB
	skipBounds := keyT == vtInt32 && fc.activeLoop.isBCEInst(fc.curInstIdx)

	fc.mod.needMemory = true

	// Dense array store with BCE-proven i32 key cannot fail at runtime.
	if skipBounds && fc.activeLoopKind == loopVerDense {
		fc.c.localGet(fc.stackI32[keyIdx])
		fc.c.localSet(fc.tmpI0)
		fc.emitLoopFastArrayStore(a, valIdx, valT)

		if !borrowed {
			fc.emitFreeKnownObj(fc.stackSlot[objIdx], a.objPtrLocal)
		}

		return
	}

	fc.c.block(tVoid) // $done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.block(tVoid) // $bail
	fc.pushFrame(ctrlBlock, -1)

	fc.emitLoopExtractKeyI32(keyIdx, keyT, borrowedKey, fc.activeBinBorrow.regB, 0)

	if !skipBounds {
		fc.c.localGet(fc.tmpI0)
		fc.c.localGet(a.cntLocal)
		fc.c.op(opI32GeU)
		fc.c.brIf(0) // -> $bail (BEFORE any heap write!)
	}

	fc.emitLoopFastArrayStore(a, valIdx, valT)

	if !borrowed {
		fc.emitFreeKnownObj(fc.stackSlot[objIdx], a.objPtrLocal)
	}

	fc.c.br(1) // -> $done
	fc.popFrame()
	fc.c.end() // $bail

	fc.emitLoopBailout(ci.depth)

	fc.popFrame()
	fc.c.end() // $done
}

func (fc *funcCompiler) emitLoopL1PutArrayEl(ci *cfgInst, a *hoistedArray) {
	objIdx := ci.depth - 3
	keyIdx := ci.depth - 2
	valIdx := ci.depth - 1
	keyT := fc.inType(keyIdx)
	valT := fc.inType(valIdx)
	stackObjSlot := fc.stackSlot[objIdx]
	borrowed := fc.hasBorrowedObj
	borrowedKey := fc.activeBinBorrow.hasB

	fc.mod.needMemory = true
	fc.c.block(tVoid) // $done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.block(tVoid) // $slow
	fc.pushFrame(ctrlBlock, -1)

	fc.emitLoopExtractKeyI32(keyIdx, keyT, borrowedKey, fc.activeBinBorrow.regB, 0)

	fc.c.localGet(fc.tmpI0)
	fc.c.localGet(a.cntLocal)
	fc.c.op(opI32GeU)
	fc.c.brIf(0) // -> $slow

	fc.emitLoopFastArrayStore(a, valIdx, valT)

	if !borrowed {
		fc.emitFreeKnownObj(stackObjSlot, a.objPtrLocal)
	}

	fc.c.br(1) // -> $done
	fc.popFrame()
	fc.c.end() // $slow

	if borrowed {
		fc.emitMaterializeBorrowedObj(stackObjSlot, fc.borrowedIsThis, ci.depth, ci.catches)
	}

	if borrowedKey {
		fc.emitMaterializeBorrowedSlot(keyIdx, fc.activeBinBorrow.regB)
	} else {
		fc.emitEnsureStackBoxed(keyIdx, keyT)
	}

	fc.emitEnsureStackBoxed(valIdx, valT)
	fc.emitPutArrayElSlow(ci)
	fc.emitRefreshHoisted()

	fc.popFrame()
	fc.c.end() // $done
}

// emitCachedTALoadF64 loads element idx from a cached TypedArray view into dstF64.
// Inline fast path for Float64Array (kind 11), br_table for all other numeric kinds.
func (fc *funcCompiler) emitCachedTALoadF64(a *hoistedArray, idxLocal, dstF64 uint32) {
	emitAddr := func(shift int32) {
		fc.c.localGet(a.ptrLocal)
		fc.c.localGet(idxLocal)

		if shift != 0 {
			fc.c.i32Const(shift)
			fc.c.op(opI32Shl)
		}

		fc.c.op(opI32Add)
	}

	fc.c.localGet(a.kindLocal)
	fc.c.i32Const(11) // Float64Array
	fc.c.op(opI32Eq)
	fc.c.ifOpen(tF64)
	emitAddr(3)
	fc.c.mem(opF64Load, 3, 0)
	fc.c.elseOp()

	// 7 arms: 0=u8/u8c, 1=i8, 2=i16, 3=u16, 4=i32, 5=u32, 6=f32.
	fc.c.block(tF64) // $ta_done

	for range 7 {
		fc.c.block(tVoid)
	}

	fc.c.localGet(a.kindLocal)
	fc.c.brTable([]uint32{0, 1, 0, 2, 3, 4, 5, 6, 6, 6, 6}, 6)

	// Arm 0: Uint8 / Uint8C.
	fc.c.end()
	emitAddr(0)
	fc.c.mem(opI32Load8U, 0, 0)
	fc.c.op(opF64ConvertI32S)
	fc.c.br(6)

	// Arm 1: Int8.
	fc.c.end()
	emitAddr(0)
	fc.c.mem(opI32Load8S, 0, 0)
	fc.c.op(opF64ConvertI32S)
	fc.c.br(5)

	// Arm 2: Int16.
	fc.c.end()
	emitAddr(1)
	fc.c.mem(opI32Load16S, 1, 0)
	fc.c.op(opF64ConvertI32S)
	fc.c.br(4)

	// Arm 3: Uint16.
	fc.c.end()
	emitAddr(1)
	fc.c.mem(opI32Load16U, 1, 0)
	fc.c.op(opF64ConvertI32S)
	fc.c.br(3)

	// Arm 4: Int32.
	fc.c.end()
	emitAddr(2)
	fc.c.mem(opI32Load, 2, 0)
	fc.c.op(opF64ConvertI32S)
	fc.c.br(2)

	// Arm 5: Uint32.
	fc.c.end()
	emitAddr(2)
	fc.c.mem(opI32Load, 2, 0)
	fc.c.op(opF64ConvertI32U)
	fc.c.br(1)

	// Arm 6: Float32.
	fc.c.end()
	emitAddr(2)
	fc.c.mem(opF32Load, 2, 0)
	fc.c.op(opF64PromoteF32)

	fc.c.end() // $ta_done
	fc.c.end() // if/else
	fc.c.localSet(dstF64)
}

func (fc *funcCompiler) emitCachedTALoadBoxed(a *hoistedArray, idxLocal, dstI64 uint32) {
	fc.emitCachedTALoadF64(a, idxLocal, fc.tmpF0)

	// For integer kinds (0..5), box directly as JS_TAG_INT; otherwise box as number.
	fc.c.localGet(a.kindLocal)
	fc.c.i32Const(5)
	fc.c.op(opI32LeU)
	fc.c.ifOpen(tI64)
	fc.c.localGet(fc.tmpF0)
	fc.c.fc(fcI32TruncSatF64S)
	fc.c.op(opI64ExtendI32U)
	fc.c.elseOp()
	fc.emitBoxNumberF64(fc.tmpF0)
	fc.c.end()
	fc.c.localSet(dstI64)
}

// emitCachedTAStore writes valIdx (of type valT) into a cached TypedArray view
// at idxLocal, branching to missDepth on non-numeric or slow-path edge cases.
func (fc *funcCompiler) emitCachedTAStore(
	a *hoistedArray,
	idxLocal uint32,
	valIdx int,
	valT valType,
	missDepth uint32,
) {
	emitAddr := func(shift int32) {
		fc.c.localGet(a.ptrLocal)
		fc.c.localGet(idxLocal)

		if shift != 0 {
			fc.c.i32Const(shift)
			fc.c.op(opI32Shl)
		}

		fc.c.op(opI32Add)
	}

	// Unbox value into fc.tmpF0 (branching to missDepth if not a Number).
	switch {
	case valT.isUnboxedI32():
		fc.c.localGet(fc.stackI32[valIdx])
		fc.c.op(opF64ConvertI32S)
		fc.c.localSet(fc.tmpF0)
	case valT.isUnboxedF64():
		fc.c.localGet(fc.stackF64[valIdx])
		fc.c.localSet(fc.tmpF0)
	default:
		fc.emitUnboxNumberToF64OrSlow(fc.stackSlot[valIdx], fc.tmpF0, missDepth)
	}

	// Fast path: Float64Array (kind 11).
	fc.c.localGet(a.kindLocal)
	fc.c.i32Const(11)
	fc.c.op(opI32Eq)
	fc.c.ifOpen(tVoid)
	emitAddr(3)
	fc.c.localGet(fc.tmpF0)
	fc.c.mem(opF64Store, 3, 0)
	fc.c.elseOp()

	// Fast path: Float32Array (kind 10).
	fc.c.localGet(a.kindLocal)
	fc.c.i32Const(10)
	fc.c.op(opI32Eq)
	fc.c.ifOpen(tVoid)
	emitAddr(2)
	fc.c.localGet(fc.tmpF0)
	fc.c.op(opF32DemoteF64)
	fc.c.mem(opF32Store, 2, 0)
	fc.c.elseOp()

	// Integer TypedArrays (kinds 0..6): require finite |d| < 2^52 for exact ToInt32.
	fc.c.localGet(fc.tmpF0)
	fc.c.op(opF64Abs)
	fc.c.f64Const(bitFastF64Limit)
	fc.c.op(opF64Lt)
	fc.c.op(opI32Eqz)
	fc.c.brIf(missDepth + 2) // inside 2 nested elses

	fc.c.localGet(fc.tmpF0)
	fc.c.fc(fcI64TruncSatF64S)
	fc.c.op(opI32WrapI64)
	fc.c.localSet(fc.tmpI1)

	// 4 arms: 0=u8c, 1=i8/u8, 2=i16/u16, 3=i32/u32.
	fc.c.block(tVoid) // $st_done

	for range 4 {
		fc.c.block(tVoid)
	}

	fc.c.localGet(a.kindLocal)
	fc.c.brTable([]uint32{0, 1, 1, 2, 2, 3, 3}, 3)

	// Arm 0: Uint8C (only exact int32 handled inline; fractional/non-int32 misses).
	fc.c.end()
	fc.c.localGet(fc.tmpI1)
	fc.c.op(opF64ConvertI32S)
	fc.c.localGet(fc.tmpF0)
	fc.c.op(opF64Ne)
	fc.c.brIf(missDepth + 6) // 2 elses + $st_done + 3 remaining arm blocks
	emitAddr(0)
	fc.c.localGet(fc.tmpI1)
	fc.c.i32Const(0)
	fc.c.localGet(fc.tmpI1)
	fc.c.i32Const(0)
	fc.c.op(opI32GtS)
	fc.c.op(opSelect)
	fc.c.localTee(fc.tmpI1)
	fc.c.i32Const(255)
	fc.c.localGet(fc.tmpI1)
	fc.c.i32Const(255)
	fc.c.op(opI32LtS)
	fc.c.op(opSelect)
	fc.c.mem(opI32Store8, 0, 0)
	fc.c.br(3)

	// Arm 1: Int8 / Uint8.
	fc.c.end()
	emitAddr(0)
	fc.c.localGet(fc.tmpI1)
	fc.c.mem(opI32Store8, 0, 0)
	fc.c.br(2)

	// Arm 2: Int16 / Uint16.
	fc.c.end()
	emitAddr(1)
	fc.c.localGet(fc.tmpI1)
	fc.c.mem(opI32Store16, 1, 0)
	fc.c.br(1)

	// Arm 3: Int32 / Uint32.
	fc.c.end()
	emitAddr(2)
	fc.c.localGet(fc.tmpI1)
	fc.c.mem(opI32Store, 2, 0)

	fc.c.end() // $st_done
	fc.c.end() // else f32
	fc.c.end() // else f64
}

// emitLoopVerGetField lowers OpGetField on a hoisted monomorphic own-property
// object directly via cached propPtr + slotOffset (1 memory load).
func (fc *funcCompiler) emitLoopVerGetField(ci *cfgInst) bool {
	lp := fc.activeLoop
	if lp == nil {
		return false
	}

	ref, ok := lp.objInsts[fc.curInstIdx]
	if !ok {
		return false
	}

	o := &lp.objs[ref.objIdx]
	site := &o.sites[ref.siteIdx]
	stackObjSlot := fc.stackSlot[ci.depth-1]
	borrowed := fc.hasBorrowedObj

	fc.mod.needMemory = true

	emitPropLoad := func() {
		fc.c.localGet(o.propPtrLocal)

		if o.shapeID != 0 {
			fc.c.mem(opI64Load, 3, site.slotOffset+fc.abi.OffPropValue)
		} else {
			fc.c.localGet(site.slotOffLocal)
			fc.c.op(opI32Add)
			fc.c.mem(opI64Load, 3, fc.abi.OffPropValue)
		}

		fc.c.localSet(fc.tmpRes)
	}

	if lp.specUnbox && site.specType != vtBot {
		emitPropLoad()

		fc.c.block(tVoid) // $done
		fc.pushFrame(ctrlBlock, -1)
		fc.c.block(tVoid) // $bail
		fc.pushFrame(ctrlBlock, -1)

		if site.specType == vtInt32 {
			fc.c.localGet(fc.tmpRes)
			fc.c.u64Const(1 << 32)
			fc.c.op(opI64GeU)
			fc.c.brIf(0)

			if !borrowed {
				fc.emitFreeKnownObj(stackObjSlot, o.objPtrLocal)
			}

			fc.c.localGet(fc.tmpRes)
			fc.c.op(opI32WrapI64)
			fc.c.localSet(fc.stackI32[ci.depth-1])
		} else {
			fc.emitUnboxNumberToF64OrSlow(fc.tmpRes, fc.tmpF0, 0)

			if !borrowed {
				fc.emitFreeKnownObj(stackObjSlot, o.objPtrLocal)
			}

			fc.c.localGet(fc.tmpF0)
			fc.c.localSet(fc.stackF64[ci.depth-1])
		}

		fc.c.br(1)
		fc.popFrame()
		fc.c.end() // $bail

		fc.emitLoopBailout(ci.depth)

		fc.popFrame()
		fc.c.end() // $done

		return true
	}

	if lp.specUnbox {
		emitPropLoad()
		fc.emitDupIfRC(fc.tmpRes)

		if !borrowed {
			fc.emitFreeKnownObj(stackObjSlot, o.objPtrLocal)
		}

		fc.c.localGet(fc.tmpRes)
		fc.c.localSet(stackObjSlot)

		return true
	}

	// Level 1: guard propPtrLocal != 0 in case a cold slow path invalidated it.
	fc.c.localGet(o.propPtrLocal)
	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)

	emitPropLoad()
	fc.emitDupIfRC(fc.tmpRes)

	if !borrowed {
		fc.emitFreeKnownObj(stackObjSlot, o.objPtrLocal)
	}

	fc.c.localGet(fc.tmpRes)
	fc.c.localSet(stackObjSlot)

	fc.c.elseOp()

	if borrowed {
		fc.emitMaterializeBorrowedObj(stackObjSlot, fc.borrowedIsThis, ci.depth-1, ci.catches)
	}

	fc.emitGetFieldSlow(ci, false, 0)
	fc.emitRefreshHoisted()

	fc.popFrame()
	fc.c.end()

	return true
}

// Loop-Entry Range Check Elimination (BCE) and Countdown-Fill Dense Array
// Pre-Extension for simple 2-block specUnbox loops.

const maxCountdownPreExtendLen = 4096

type loopVarKind uint8

const (
	lvNone loopVarKind = iota
	lvLoc
	lvArg
)

type loopVarRef struct {
	kind loopVarKind
	idx  int
}

type bceBoundKind uint8

const (
	boundConstI32 bceBoundKind = iota
	boundArrLen
	boundNumSrc
	boundInvLoc
)

type bceBound struct {
	kind   bceBoundKind
	val    int32
	refIdx int
}

type bceTripKind uint8

const (
	tripPreDecGte bceTripKind = iota // while (--v >= bound): iters = max(0, v0 - bound)
	tripPreDecGt                     // while (--v > bound):  iters = max(0, v0 - bound - 1)
	tripUpLt                         // for (; v < bound; ++v):  iters = max(0, bound - v0)
	tripUpLte                        // for (; v <= bound; ++v): iters = max(0, bound - v0 + 1)
	tripDownGte                      // for (; v >= bound; --v): iters = max(0, v0 - bound + 1)
	tripDownGt                       // for (; v > bound; --v):  iters = max(0, v0 - bound)
)

type bceTripSpec struct {
	kind  bceTripKind
	v     loopVarRef
	bound bceBound
}

type bceArrayRange struct {
	arrIdx int
	v      loopVarRef
	step   int32
	minOff int32
	maxOff int32
}

type bceIVCheck struct {
	v      loopVarRef
	step   int32
	minOff int32
	maxOff int32
}

type loopBCEPlan struct {
	trip            bceTripSpec
	ranges          []bceArrayRange
	noOvfIVs        []bceIVCheck
	bceInsts        map[int]bool
	noOvfStepInsts  map[int]bool
	countdownDstArr int // hoisted array index for countdown-to-0 dense pre-extend, or -1
	itersLocal      uint32
	preGrowIdxLocal uint32
	prescanIdxLocal uint32
	prescanEndLocal uint32
}

func (lp *versionedLoop) isBCEInst(instIdx int) bool {
	return lp != nil && lp.bce != nil && lp.bce.bceInsts[instIdx]
}

func (lp *versionedLoop) isNoBailGetInst(instIdx int) bool {
	return lp != nil && lp.noBailGetInst != nil && lp.noBailGetInst[instIdx]
}

func (lp *versionedLoop) hasPrescanArr() bool {
	for _, p := range lp.prescanArrs {
		if p {
			return true
		}
	}

	return false
}

func (lp *versionedLoop) isNoOvfStepInst(instIdx int) bool {
	return lp != nil && lp.bce != nil && lp.bce.noOvfStepInsts[instIdx]
}

type ivInfo struct {
	step      int32
	minOff    int32
	maxOff    int32
	stepInsts []int
	isI32     bool
}

type symIV struct {
	valid bool
	v     loopVarRef
	off   int32
}

func (fc *funcCompiler) analyzeLoopBCE(lp *versionedLoop) *loopBCEPlan {
	hBlk, bBlk, ok := fc.matchSimple2BlockLoop(lp)
	if !ok {
		return nil
	}

	ivs := fc.collectLinearIVs(lp, hBlk, bBlk)
	if len(ivs) == 0 {
		return nil
	}

	trip, ok := fc.matchBCETripSpec(lp, hBlk, ivs)
	if !ok {
		return nil
	}

	// Symbolically trace header + body to collect array accesses indexed by linear i32 IVs.
	bceInsts, rangeMap := fc.traceBCEArrayAccesses(lp, hBlk, bBlk, ivs)
	if len(bceInsts) == 0 {
		return nil
	}

	ranges := make([]bceArrayRange, 0, len(rangeMap))
	for _, rg := range rangeMap {
		ranges = append(ranges, rg)
	}

	// Sort ranges deterministically by (arrIdx, v.kind, v.idx).
	slices.SortFunc(ranges, func(a, b bceArrayRange) int {
		if a.arrIdx != b.arrIdx {
			return a.arrIdx - b.arrIdx
		}

		if a.v.kind != b.v.kind {
			return int(a.v.kind) - int(b.v.kind)
		}

		return a.v.idx - b.v.idx
	})

	// Collect i32 IVs whose step overflow guards can be hoisted to loop entry.
	noOvfIVs := make([]bceIVCheck, 0, len(ivs))
	noOvfStepInsts := make(map[int]bool)

	for v, info := range ivs {
		if !info.isI32 || len(info.stepInsts) == 0 {
			continue
		}

		noOvfIVs = append(noOvfIVs, bceIVCheck{
			v:      v,
			step:   info.step,
			minOff: info.minOff,
			maxOff: info.maxOff,
		})

		for _, instIdx := range info.stepInsts {
			noOvfStepInsts[instIdx] = true
		}
	}

	slices.SortFunc(noOvfIVs, func(a, b bceIVCheck) int {
		if a.v.kind != b.v.kind {
			return int(a.v.kind) - int(b.v.kind)
		}

		return a.v.idx - b.v.idx
	})

	plan := &loopBCEPlan{
		trip:            trip,
		ranges:          ranges,
		noOvfIVs:        noOvfIVs,
		bceInsts:        bceInsts,
		noOvfStepInsts:  noOvfStepInsts,
		countdownDstArr: -1,
	}

	plan.countdownDstArr = fc.detectCountdownFillDst(lp, bBlk, plan)

	return plan
}

// collectLinearIVs identifies every loop variable (promoted or repI32/repF64)
// whose only writes in hBlk+bBlk are +/-1 steps.
func (fc *funcCompiler) collectLinearIVs(lp *versionedLoop, hBlk, bBlk *cfgBlock) map[loopVarRef]*ivInfo {
	disqualified := make(map[loopVarRef]bool)
	ivs := make(map[loopVarRef]*ivInfo)

	for _, b := range []*cfgBlock{hBlk, bBlk} {
		for i := b.start; i < b.end; i++ {
			fc.scanLinearIVInst(lp, b, i, ivs, disqualified)
		}
	}

	for v := range disqualified {
		delete(ivs, v)
	}

	return ivs
}

func (fc *funcCompiler) isEligibleLinearIV(lp *versionedLoop, v loopVarRef) (isI32, ok bool) {
	if v.kind == lvArg {
		pIdx, exists := lp.promotedArgMap[v.idx]
		if !exists {
			return false, false
		}

		return lp.promoted[pIdx].isI32, true
	}

	if pIdx, exists := lp.promotedLocMap[v.idx]; exists {
		return lp.promoted[pIdx].isI32, true
	}

	switch fc.varRepOf(v.idx) {
	case repI32:
		return true, true
	case repF64:
		return false, true
	default:
		return false, false
	}
}

func (fc *funcCompiler) recordLinearIVStep(
	lp *versionedLoop,
	v loopVarRef,
	delta int32,
	stepInst int,
	ivs map[loopVarRef]*ivInfo,
	disqualified map[loopVarRef]bool,
) {
	if disqualified[v] {
		return
	}

	isI32, ok := fc.isEligibleLinearIV(lp, v)
	if !ok {
		disqualified[v] = true

		return
	}

	info, exists := ivs[v]
	if !exists {
		info = &ivInfo{isI32: isI32}
		ivs[v] = info
	}

	info.step += delta
	if info.step < info.minOff {
		info.minOff = info.step
	}

	if info.step > info.maxOff {
		info.maxOff = info.step
	}

	info.stepInsts = append(info.stepInsts, stepInst)
}

func (fc *funcCompiler) scanLinearIVInst(
	lp *versionedLoop,
	b *cfgBlock,
	i int,
	ivs map[loopVarRef]*ivInfo,
	disqualified map[loopVarRef]bool,
) {
	in := fc.cfg.insts[i].inst
	idx := int(in.A)

	switch in.Op {
	case qjsbc.OpIncLoc:
		fc.recordLinearIVStep(lp, loopVarRef{kind: lvLoc, idx: idx}, 1, i, ivs, disqualified)
	case qjsbc.OpDecLoc:
		fc.recordLinearIVStep(lp, loopVarRef{kind: lvLoc, idx: idx}, -1, i, ivs, disqualified)
	case qjsbc.OpSetLoc, qjsbc.OpPutLoc, qjsbc.OpPutLocCheck:
		v := loopVarRef{kind: lvLoc, idx: idx}
		if delta, stepInst, ok := fc.matchInlineStepWrite(b, i, v); ok {
			fc.recordLinearIVStep(lp, v, delta, stepInst, ivs, disqualified)
		} else {
			disqualified[v] = true
		}
	case qjsbc.OpSetArg, qjsbc.OpPutArg:
		v := loopVarRef{kind: lvArg, idx: idx}
		if delta, stepInst, ok := fc.matchInlineStepWrite(b, i, v); ok {
			fc.recordLinearIVStep(lp, v, delta, stepInst, ivs, disqualified)
		} else {
			disqualified[v] = true
		}
	case qjsbc.OpPutLocCheckInit, qjsbc.OpSetLocUninitialized, qjsbc.OpAddLoc:
		disqualified[loopVarRef{kind: lvLoc, idx: idx}] = true
	}
}

func (fc *funcCompiler) matchInlineStepWrite(
	b *cfgBlock,
	writeIdx int,
	v loopVarRef,
) (delta int32, stepInst int, ok bool) {
	stepIdx := writeIdx - 1
	if stepIdx >= b.start+2 && fc.cfg.insts[stepIdx].inst.Op == qjsbc.OpDup {
		stepIdx--
	}

	if stepIdx < b.start+1 {
		return 0, -1, false
	}

	prev := fc.cfg.insts[stepIdx].inst
	prev2 := fc.cfg.insts[stepIdx-1].inst

	if v.kind == lvArg {
		if prev2.Op != qjsbc.OpGetArg || int(prev2.A) != v.idx {
			return 0, -1, false
		}
	} else if (prev2.Op != qjsbc.OpGetLoc && prev2.Op != qjsbc.OpGetLocCheck) || int(prev2.A) != v.idx {
		return 0, -1, false
	}

	switch prev.Op {
	case qjsbc.OpInc, qjsbc.OpPostInc:
		return 1, stepIdx, true
	case qjsbc.OpDec, qjsbc.OpPostDec:
		return -1, stepIdx, true
	default:
		return 0, -1, false
	}
}

func (fc *funcCompiler) matchBCETripSpec(
	lp *versionedLoop,
	hBlk *cfgBlock,
	ivs map[loopVarRef]*ivInfo,
) (bceTripSpec, bool) {
	n := hBlk.end - hBlk.start
	if n < 4 || n > 6 {
		return bceTripSpec{}, false
	}

	brCI := &fc.cfg.insts[hBlk.end-1]
	cmpCI := &fc.cfg.insts[hBlk.end-2]

	if brCI.inst.Op != qjsbc.OpIfFalse {
		return bceTripSpec{}, false
	}

	// Form A: while (--v >= bound) or while (--v > bound) -> 6 insts:
	//   get_loc/arg v; dec; set_loc/arg v; <bound>; gte/gt; if_false
	if n == 6 {
		i0 := fc.cfg.insts[hBlk.start].inst
		i1 := fc.cfg.insts[hBlk.start+1].inst
		i2 := fc.cfg.insts[hBlk.start+2].inst

		v, ok := matchGetAndSetSameVar(i0, i2)
		if !ok || i1.Op != qjsbc.OpDec {
			return bceTripSpec{}, false
		}

		info, isIV := ivs[v]
		if !isIV || info.step != -1 || len(info.stepInsts) != 1 {
			return bceTripSpec{}, false
		}

		bound, ok := fc.matchSingleInstBound(lp, hBlk.start+3)
		if !ok {
			return bceTripSpec{}, false
		}

		switch cmpCI.inst.Op {
		case qjsbc.OpGte:
			return bceTripSpec{kind: tripPreDecGte, v: v, bound: bound}, true
		case qjsbc.OpGt:
			return bceTripSpec{kind: tripPreDecGt, v: v, bound: bound}, true
		default:
			return bceTripSpec{}, false
		}
	}

	// Form B: for (; v <cmp> bound; ++v/--v) -> 4 insts (single-inst bound) or 5 insts (arr.length).
	i0 := fc.cfg.insts[hBlk.start].inst

	var v loopVarRef

	switch i0.Op {
	case qjsbc.OpGetLoc, qjsbc.OpGetLocCheck:
		v = loopVarRef{kind: lvLoc, idx: int(i0.A)}
	case qjsbc.OpGetArg:
		v = loopVarRef{kind: lvArg, idx: int(i0.A)}
	default:
		return bceTripSpec{}, false
	}

	info, isIV := ivs[v]
	if !isIV || len(info.stepInsts) != 1 {
		return bceTripSpec{}, false
	}

	var (
		bound bceBound
		ok    bool
	)

	switch n {
	case 4:
		bound, ok = fc.matchSingleInstBound(lp, hBlk.start+1)
	case 5:
		if arrIdx, isLen := lp.arrayInsts[hBlk.start+2]; isLen && fc.cfg.insts[hBlk.start+2].inst.Op == qjsbc.OpGetLength {
			bound = bceBound{kind: boundArrLen, refIdx: arrIdx}
			ok = true
		}
	}

	if !ok {
		return bceTripSpec{}, false
	}

	switch {
	case info.step == 1 && cmpCI.inst.Op == qjsbc.OpLt:
		return bceTripSpec{kind: tripUpLt, v: v, bound: bound}, true
	case info.step == 1 && cmpCI.inst.Op == qjsbc.OpLte:
		return bceTripSpec{kind: tripUpLte, v: v, bound: bound}, true
	case info.step == -1 && cmpCI.inst.Op == qjsbc.OpGte:
		return bceTripSpec{kind: tripDownGte, v: v, bound: bound}, true
	case info.step == -1 && cmpCI.inst.Op == qjsbc.OpGt:
		return bceTripSpec{kind: tripDownGt, v: v, bound: bound}, true
	default:
		return bceTripSpec{}, false
	}
}

func matchGetAndSetSameVar(getIn, setIn qjsbc.Inst) (loopVarRef, bool) {
	if (getIn.Op == qjsbc.OpGetLoc || getIn.Op == qjsbc.OpGetLocCheck) &&
		setIn.Op == qjsbc.OpSetLoc && getIn.A == setIn.A {
		return loopVarRef{kind: lvLoc, idx: int(getIn.A)}, true
	}

	if getIn.Op == qjsbc.OpGetArg && setIn.Op == qjsbc.OpSetArg && getIn.A == setIn.A {
		return loopVarRef{kind: lvArg, idx: int(getIn.A)}, true
	}

	return loopVarRef{}, false
}

func (fc *funcCompiler) matchSingleInstBound(lp *versionedLoop, instIdx int) (bceBound, bool) {
	in := fc.cfg.insts[instIdx].inst
	if in.Op == qjsbc.OpPushI32 {
		return bceBound{kind: boundConstI32, val: in.A}, true
	}

	if nsIdx, ok := lp.numSourceInst[instIdx]; ok {
		return bceBound{kind: boundNumSrc, refIdx: nsIdx}, true
	}

	if in.Op == qjsbc.OpGetLoc {
		idx := int(in.A)
		if idx >= 0 && idx < fc.fn.VarCount && fc.varRepOf(idx) == repI32 {
			if _, isProm := lp.promotedLocMap[idx]; !isProm {
				return bceBound{kind: boundInvLoc, refIdx: idx}, true
			}
		}
	}

	return bceBound{}, false
}

type bceRangeKey struct {
	arrIdx int
	v      loopVarRef
}

func (fc *funcCompiler) traceBCEArrayAccesses(
	lp *versionedLoop,
	hBlk, bBlk *cfgBlock,
	ivs map[loopVarRef]*ivInfo,
) (map[int]bool, map[bceRangeKey]bceArrayRange) {
	curOff := make(map[loopVarRef]int32, len(ivs))
	s := make([]symIV, fc.cfg.maxStack+4)
	bceInsts := make(map[int]bool)
	rangeMap := make(map[bceRangeKey]bceArrayRange)

	recordAccess := func(instIdx, arrIdx, keySlot int) {
		k := s[keySlot]
		if !k.valid {
			return
		}

		info, ok := ivs[k.v]
		if !ok || !info.isI32 {
			return
		}

		if lp.types.instIn[instIdx][keySlot] != vtInt32 {
			return
		}

		bceInsts[instIdx] = true

		rk := bceRangeKey{arrIdx: arrIdx, v: k.v}
		if rg, exists := rangeMap[rk]; exists {
			if k.off < rg.minOff {
				rg.minOff = k.off
			}

			if k.off > rg.maxOff {
				rg.maxOff = k.off
			}

			rangeMap[rk] = rg
		} else {
			rangeMap[rk] = bceArrayRange{
				arrIdx: arrIdx,
				v:      k.v,
				step:   info.step,
				minOff: k.off,
				maxOff: k.off,
			}
		}
	}

	for _, b := range []*cfgBlock{hBlk, bBlk} {
		clear(s)

		for i := b.start; i < b.end; i++ {
			ci := &fc.cfg.insts[i]
			in := ci.inst
			d := ci.depth

			if arrIdx, ok := lp.arrayInsts[i]; ok {
				switch in.Op {
				case qjsbc.OpGetArrayEl, qjsbc.OpGetArrayEl2:
					recordAccess(i, arrIdx, d-1)
				case qjsbc.OpPutArrayEl:
					recordAccess(i, arrIdx, d-2)
				}
			}

			stepSymIV(ci, s, ivs, curOff)
		}
	}

	return bceInsts, rangeMap
}

func stepSymIV(ci *cfgInst, s []symIV, ivs map[loopVarRef]*ivInfo, curOff map[loopVarRef]int32) {
	if !stepSymIVVarOp(ci, s, ivs, curOff) && !stepSymIVStepOp(ci, s) {
		in := ci.inst
		d := ci.depth

		if in.Op != qjsbc.OpToPropkey2 && !stepStackPermSymIV(in.Op, d, s) {
			pop, _, _ := opStackDelta(in, d, ci.catches)
			base := d - pop

			for k := base; k < ci.afterDepth; k++ {
				s[k] = symIV{}
			}
		}
	}

	for k := ci.afterDepth; k < len(s); k++ {
		s[k] = symIV{}
	}
}

func stepSymIVVarOp(ci *cfgInst, s []symIV, ivs map[loopVarRef]*ivInfo, curOff map[loopVarRef]int32) bool {
	in := ci.inst
	d := ci.depth

	switch in.Op {
	case qjsbc.OpGetLoc, qjsbc.OpGetLocCheck:
		v := loopVarRef{kind: lvLoc, idx: int(in.A)}
		if _, ok := ivs[v]; ok {
			s[d] = symIV{valid: true, v: v, off: curOff[v]}
		} else {
			s[d] = symIV{}
		}

		return true
	case qjsbc.OpGetArg:
		v := loopVarRef{kind: lvArg, idx: int(in.A)}
		if _, ok := ivs[v]; ok {
			s[d] = symIV{valid: true, v: v, off: curOff[v]}
		} else {
			s[d] = symIV{}
		}

		return true
	case qjsbc.OpSetLoc, qjsbc.OpPutLoc, qjsbc.OpPutLocCheck:
		v := loopVarRef{kind: lvLoc, idx: int(in.A)}
		if _, ok := ivs[v]; ok && s[d-1].valid && s[d-1].v == v {
			curOff[v] = s[d-1].off
		}

		return true
	case qjsbc.OpSetArg, qjsbc.OpPutArg:
		v := loopVarRef{kind: lvArg, idx: int(in.A)}
		if _, ok := ivs[v]; ok && s[d-1].valid && s[d-1].v == v {
			curOff[v] = s[d-1].off
		}

		return true
	case qjsbc.OpIncLoc:
		v := loopVarRef{kind: lvLoc, idx: int(in.A)}
		if _, ok := ivs[v]; ok {
			curOff[v]++
		}

		return true
	case qjsbc.OpDecLoc:
		v := loopVarRef{kind: lvLoc, idx: int(in.A)}
		if _, ok := ivs[v]; ok {
			curOff[v]--
		}

		return true
	default:
		return false
	}
}

func stepSymIVStepOp(ci *cfgInst, s []symIV) bool {
	d := ci.depth

	switch ci.inst.Op {
	case qjsbc.OpInc:
		if s[d-1].valid {
			s[d-1].off++
		}

		return true
	case qjsbc.OpDec:
		if s[d-1].valid {
			s[d-1].off--
		}

		return true
	case qjsbc.OpPostInc:
		if s[d-1].valid {
			s[d] = symIV{valid: true, v: s[d-1].v, off: s[d-1].off + 1}
		} else {
			s[d] = symIV{}
		}

		return true
	case qjsbc.OpPostDec:
		if s[d-1].valid {
			s[d] = symIV{valid: true, v: s[d-1].v, off: s[d-1].off - 1}
		} else {
			s[d] = symIV{}
		}

		return true
	default:
		return false
	}
}

func stepStackPermSymIV(op qjsbc.Op, d int, s []symIV) bool {
	return stepStackPerm(op, d, s)
}

// detectCountdownFillDst checks whether lp is a countdown-to-0 loop writing
// every index 0..iters-1 of a single hoisted dense array (e.g. `while (--i >= 0) r[i] = 0`
// or `for (var i = t-1; i >= 0; --i) r[i] = a[i]`). Pre-extending dst in ascending
// order preserves QuickJS's fast_array representation instead of converting dst to sparse.
func (fc *funcCompiler) detectCountdownFillDst(lp *versionedLoop, bBlk *cfgBlock, plan *loopBCEPlan) int {
	if plan.trip.bound.kind != boundConstI32 || plan.trip.bound.val != 0 {
		return -1
	}

	var wantOff int32

	switch plan.trip.kind {
	case tripPreDecGte:
		wantOff = -1
	case tripDownGte:
		wantOff = 0
	default:
		return -1
	}

	dstArr := -1
	putCount := 0

	for i := bBlk.start; i < bBlk.end; i++ {
		in := fc.cfg.insts[i].inst
		switch in.Op {
		case qjsbc.OpPutArrayEl:
			putCount++

			if !plan.bceInsts[i] {
				return -1
			}

			dstArr = lp.arrayInsts[i]
		case qjsbc.OpGetArrayEl, qjsbc.OpGetArrayEl2:
			if !plan.bceInsts[i] {
				return -1
			}
		case qjsbc.OpReturn, qjsbc.OpReturnUndef:
			return -1
		}
	}

	if putCount != 1 || dstArr < 0 {
		return -1
	}

	// dstArr must not also be read in the loop, and its BCE range must cover exactly 0..iters-1.
	if lp.arrays[dstArr].hasGet {
		return -1
	}

	matchedDstRange := false

	for _, rg := range plan.ranges {
		if rg.arrIdx != dstArr {
			continue
		}

		if rg.v != plan.trip.v || rg.step != -1 || rg.minOff != wantOff || rg.maxOff != wantOff {
			return -1
		}

		matchedDstRange = true
	}

	if !matchedDstRange {
		return -1
	}

	return dstArr
}

func (fc *funcCompiler) emitLoadLoopVarI64(lp *versionedLoop, v loopVarRef, dstI64 uint32, bailDepth uint32) {
	if v.kind == lvArg {
		pv := &lp.promoted[lp.promotedArgMap[v.idx]]
		if pv.isI32 {
			fc.c.localGet(pv.i32Local)
			fc.c.op(opI64ExtendI32S)
			fc.c.localSet(dstI64)

			return
		}

		fc.emitUnboxExactF64ToI64(pv.f64Local, dstI64, bailDepth)

		return
	}

	if pIdx, ok := lp.promotedLocMap[v.idx]; ok {
		pv := &lp.promoted[pIdx]
		if pv.isI32 {
			fc.c.localGet(pv.i32Local)
			fc.c.op(opI64ExtendI32S)
			fc.c.localSet(dstI64)

			return
		}

		fc.emitUnboxExactF64ToI64(pv.f64Local, dstI64, bailDepth)

		return
	}

	if fc.varRepOf(v.idx) == repI32 {
		fc.c.localGet(fc.varI32[v.idx])
		fc.c.op(opI64ExtendI32S)
		fc.c.localSet(dstI64)

		return
	}

	fc.emitUnboxExactF64ToI64(fc.varF64[v.idx], dstI64, bailDepth)
}

func (fc *funcCompiler) emitUnboxExactF64ToI64(srcF64, dstI64 uint32, bailDepth uint32) {
	fc.c.localGet(srcF64)
	fc.c.fc(fcI32TruncSatF64S)
	fc.c.localTee(fc.tmpI0)
	fc.c.op(opF64ConvertI32S)
	fc.c.localGet(srcF64)
	fc.c.op(opF64Ne)
	fc.c.brIf(bailDepth)

	fc.c.localGet(fc.tmpI0)
	fc.c.op(opI64ExtendI32S)
	fc.c.localSet(dstI64)
}

func (fc *funcCompiler) emitLoadBCEBoundI64(lp *versionedLoop, b bceBound, dstI64 uint32, bailDepth uint32) {
	switch b.kind {
	case boundConstI32:
		fc.c.i64Const(int64(b.val))
		fc.c.localSet(dstI64)
	case boundArrLen:
		fc.c.localGet(lp.arrays[b.refIdx].lenI32Local)
		fc.c.op(opI64ExtendI32S)
		fc.c.localSet(dstI64)
	case boundNumSrc:
		ns := &lp.numSources[b.refIdx]
		if ns.isI32 {
			fc.c.localGet(ns.i32Local)
			fc.c.op(opI64ExtendI32S)
			fc.c.localSet(dstI64)
		} else {
			fc.emitUnboxExactF64ToI64(ns.f64Local, dstI64, bailDepth)
		}
	case boundInvLoc:
		fc.c.localGet(fc.varI32[b.refIdx])
		fc.c.op(opI64ExtendI32S)
		fc.c.localSet(dstI64)
	}
}

func (fc *funcCompiler) emitLoopBCEGuards(lp *versionedLoop, kind loopVerKind) {
	plan := lp.bce
	bailDepth := fc.frameDepth(ctrlLoopBail, lp.header)

	// Load trip start v0 into tmpA and bound into tmpB.
	fc.emitLoadLoopVarI64(lp, plan.trip.v, fc.tmpA, bailDepth)
	fc.emitLoadBCEBoundI64(lp, plan.trip.bound, fc.tmpB, bailDepth)

	// Compute raw iteration count diff into tmpRes.
	switch plan.trip.kind {
	case tripPreDecGte, tripDownGt:
		fc.c.localGet(fc.tmpA)
		fc.c.localGet(fc.tmpB)
		fc.c.op(opI64Sub)
	case tripPreDecGt:
		fc.c.localGet(fc.tmpA)
		fc.c.localGet(fc.tmpB)
		fc.c.op(opI64Sub)
		fc.c.i64Const(1)
		fc.c.op(opI64Sub)
	case tripUpLt:
		fc.c.localGet(fc.tmpB)
		fc.c.localGet(fc.tmpA)
		fc.c.op(opI64Sub)
	case tripUpLte:
		fc.c.localGet(fc.tmpB)
		fc.c.localGet(fc.tmpA)
		fc.c.op(opI64Sub)
		fc.c.i64Const(1)
		fc.c.op(opI64Add)
	case tripDownGte:
		fc.c.localGet(fc.tmpA)
		fc.c.localGet(fc.tmpB)
		fc.c.op(opI64Sub)
		fc.c.i64Const(1)
		fc.c.op(opI64Add)
	}

	fc.c.localTee(fc.tmpRes)
	fc.c.i64Const(0)
	fc.c.localGet(fc.tmpRes)
	fc.c.i64Const(0)
	fc.c.op(opI64GtS)
	fc.c.op(opSelect)
	fc.c.localSet(plan.itersLocal)

	// For pre-decrement header (--v >= bound), the exiting --v runs even on 0 iterations.
	if plan.trip.kind == tripPreDecGte || plan.trip.kind == tripPreDecGt {
		fc.c.localGet(fc.tmpA)
		fc.c.localGet(plan.itersLocal)
		fc.c.op(opI64Sub)
		fc.c.i64Const(1)
		fc.c.op(opI64Sub)
		fc.c.i64Const(-0x80000000)
		fc.c.op(opI64LtS)
		fc.c.brIf(bailDepth)
	}

	// Range and IV overflow checks only apply when iters > 0.
	fc.c.localGet(plan.itersLocal)
	fc.c.i64Const(0)
	fc.c.op(opI64GtS)
	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)

	innerBail := fc.frameDepth(ctrlLoopBail, lp.header)

	for _, iv := range plan.noOvfIVs {
		fc.emitBCEIVOverflowGuard(lp, iv, innerBail)
	}

	// Guard all non-countdownFill array ranges BEFORE any countdown pre-extension.
	for _, rg := range plan.ranges {
		if kind == loopVerDense && rg.arrIdx == plan.countdownDstArr {
			continue
		}

		fc.emitBCEArrayRangeGuard(lp, rg, innerBail)
	}

	if kind == loopVerDense && lp.hasPrescanArr() {
		for _, rg := range plan.ranges {
			if rg.arrIdx < len(lp.prescanArrs) && lp.prescanArrs[rg.arrIdx] {
				fc.emitDenseArrayNumericPrescan(lp, rg)
			}
		}
	}

	if kind == loopVerDense && plan.countdownDstArr >= 0 {
		fc.emitCountdownPreExtend(lp, plan.countdownDstArr)

		for _, rg := range plan.ranges {
			if rg.arrIdx == plan.countdownDstArr {
				fc.emitBCEArrayRangeGuard(lp, rg, innerBail)
			}
		}
	}

	fc.popFrame()
	fc.c.end()
}

// emitBCEInterval computes [lo (tmpB), hi (tmpRes)] across k in [0, iters-1]
// for an IV with initial i64 value in tmpA, per-iter step, and [minOff, maxOff].
func (fc *funcCompiler) emitBCEInterval(itersLocal uint32, step, minOff, maxOff int32) {
	// tmpRes = (iters - 1) * step
	fc.c.localGet(itersLocal)
	fc.c.i64Const(1)
	fc.c.op(opI64Sub)

	if step != 1 {
		fc.c.i64Const(int64(step))
		fc.c.op(opI64Mul)
	}

	fc.c.localSet(fc.tmpRes)

	if step >= 0 {
		// lo = v0 + minOff; hi = v0 + (iters-1)*step + maxOff
		fc.c.localGet(fc.tmpA)

		if minOff != 0 {
			fc.c.i64Const(int64(minOff))
			fc.c.op(opI64Add)
		}

		fc.c.localSet(fc.tmpB)

		fc.c.localGet(fc.tmpA)
		fc.c.localGet(fc.tmpRes)
		fc.c.op(opI64Add)

		if maxOff != 0 {
			fc.c.i64Const(int64(maxOff))
			fc.c.op(opI64Add)
		}

		fc.c.localSet(fc.tmpRes)
	} else {
		// lo = v0 + (iters-1)*step + minOff; hi = v0 + maxOff
		fc.c.localGet(fc.tmpA)
		fc.c.localGet(fc.tmpRes)
		fc.c.op(opI64Add)

		if minOff != 0 {
			fc.c.i64Const(int64(minOff))
			fc.c.op(opI64Add)
		}

		fc.c.localSet(fc.tmpB)

		fc.c.localGet(fc.tmpA)

		if maxOff != 0 {
			fc.c.i64Const(int64(maxOff))
			fc.c.op(opI64Add)
		}

		fc.c.localSet(fc.tmpRes)
	}
}

func (fc *funcCompiler) emitBCEIVOverflowGuard(lp *versionedLoop, iv bceIVCheck, bailDepth uint32) {
	fc.emitLoadLoopVarI64(lp, iv.v, fc.tmpA, bailDepth)
	fc.emitBCEInterval(lp.bce.itersLocal, iv.step, iv.minOff, iv.maxOff)

	fc.c.localGet(fc.tmpB)
	fc.c.i64Const(-0x80000000)
	fc.c.op(opI64LtS)
	fc.c.localGet(fc.tmpRes)
	fc.c.i64Const(0x7fffffff)
	fc.c.op(opI64GtS)
	fc.c.op(opI32Or)
	fc.c.brIf(bailDepth)
}

func (fc *funcCompiler) emitBCEArrayRangeGuard(lp *versionedLoop, rg bceArrayRange, bailDepth uint32) {
	fc.emitLoadLoopVarI64(lp, rg.v, fc.tmpA, bailDepth)
	fc.emitBCEInterval(lp.bce.itersLocal, rg.step, rg.minOff, rg.maxOff)

	fc.c.localGet(fc.tmpB)
	fc.c.i64Const(0)
	fc.c.op(opI64LtS)
	fc.c.localGet(fc.tmpRes)
	fc.c.localGet(lp.arrays[rg.arrIdx].cntLocal)
	fc.c.op(opI64ExtendI32U)
	fc.c.op(opI64GeS)
	fc.c.op(opI32Or)
	fc.c.brIf(bailDepth)
}

// emitCountdownPreExtend grows dstArr in ascending index order (count..iters-1)
// when dstArr is a dense JS_CLASS_ARRAY shorter than iters, preventing QuickJS
// from converting dstArr into a sparse hash-table object on reverse-order writes.
func (fc *funcCompiler) emitCountdownPreExtend(lp *versionedLoop, dstIdx int) {
	a := &lp.arrays[dstIdx]
	plan := lp.bce

	fc.c.localGet(plan.itersLocal)
	fc.c.localGet(a.cntLocal)
	fc.c.op(opI64ExtendI32U)
	fc.c.op(opI64GtS)
	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)

	bailDepth := fc.frameDepth(ctrlLoopBail, lp.header)

	// Bound pre-extension length to avoid large allocations before loop execution.
	fc.c.localGet(plan.itersLocal)
	fc.c.i64Const(maxCountdownPreExtendLen)
	fc.c.op(opI64GtS)
	fc.c.brIf(bailDepth)

	// Require extensible array, standard Array.prototype, own Array.prototype, int32 length.
	fc.c.localGet(a.objPtrLocal)
	fc.c.mem(opI32Load8U, 0, fc.abi.OffObjExtensibleByte)
	fc.c.i32Const(int32(fc.abi.MaskObjExtensible))
	fc.c.op(opI32And)
	fc.c.op(opI32Eqz)
	fc.c.brIf(bailDepth)

	fc.c.localGet(paramCtx)
	fc.c.mem(opI32Load8U, 0, fc.abi.OffCtxStdArrayProtoByte)
	fc.c.i32Const(int32(fc.abi.MaskCtxStdArrayProto))
	fc.c.op(opI32And)
	fc.c.op(opI32Eqz)
	fc.c.brIf(bailDepth)

	fc.c.localGet(a.objPtrLocal)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjShape)
	fc.c.mem(opI32Load, 2, fc.abi.OffShapeProto)
	fc.c.localGet(paramCtx)
	fc.c.mem(opI32Load, 2, fc.abi.OffCtxClassProto)
	fc.c.mem(opI32Load, 2, fc.abi.ClassArray*8)
	fc.c.op(opI32Ne)
	fc.c.brIf(bailDepth)

	fc.c.localGet(a.objPtrLocal)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
	fc.c.mem(opI64Load, 3, fc.abi.OffPropValue)
	fc.c.u64Const(1 << 32)
	fc.c.op(opI64GeU)
	fc.c.brIf(bailDepth)

	// Require enough interrupt budget so no interrupt can observe pre-filled slots mid-loop.
	if !fc.opt.DisableInterrupts {
		fc.c.localGet(paramCtx)
		fc.c.mem(opI32Load, 2, fc.abi.OffCtxInterruptCounter)
		fc.c.localGet(plan.itersLocal)
		fc.c.op(opI32WrapI64)
		fc.c.op(opI32LeS)
		fc.c.brIf(bailDepth)
	}

	// Grow in ascending order k = a.cntLocal .. iters-1 using $arr_append + rtPutArrayEl on realloc.
	fc.mod.useHelper(helperArrAppend, func() wasmFunc { return buildArrAppendHelper(fc.abi) })
	fc.mod.useRT(rtPutArrayEl)

	fc.c.localGet(a.cntLocal)
	fc.c.localSet(plan.preGrowIdxLocal)

	fc.c.loop(tVoid)
	fc.pushFrame(ctrlLoop, -1)

	fc.c.localGet(paramCtx)
	fc.c.localGet(a.objPtrLocal)
	fc.c.localGet(plan.preGrowIdxLocal)
	fc.c.i64Const(0) // BoxInt32(0)
	fc.c.callHelper(helperArrAppend)
	fc.c.op(opI32Eqz)
	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)

	// Capacity full: call qjs_rt_put_array_el(ctx, dup(dst), k, 0) to realloc while keeping fast_array.
	fc.c.localGet(a.objPtrLocal)
	fc.c.op(opI64ExtendI32U)
	fc.c.u64Const(ObjectTagThreshold)
	fc.c.op(opI64Or)
	fc.c.localSet(fc.tmpA)
	fc.emitDupIfRC(fc.tmpA)

	fc.curPC = fc.cfg.insts[fc.cfg.blocks[lp.header].start].inst.PC
	fc.emitUpdateCurPC()
	fc.c.localGet(paramCtx)
	fc.c.localGet(fc.tmpA)
	fc.c.localGet(plan.preGrowIdxLocal)
	fc.c.op(opI64ExtendI32U)
	fc.c.i64Const(0)
	fc.c.callRT(rtPutArrayEl)
	fc.emitCheckStatus(0, nil)

	fc.popFrame()
	fc.c.end()

	fc.c.localGet(plan.preGrowIdxLocal)
	fc.c.i32Const(1)
	fc.c.op(opI32Add)
	fc.c.localTee(plan.preGrowIdxLocal)
	fc.c.localGet(plan.itersLocal)
	fc.c.op(opI32WrapI64)
	fc.c.op(opI32LtU)
	fc.c.brIf(0)

	fc.popFrame()
	fc.c.end()

	// Re-verify fast_array and reload count/valuesPtr/length after growth.
	fc.c.localGet(a.objPtrLocal)
	fc.c.mem(opI32Load8U, 0, fc.abi.OffObjFastArrayByte)
	fc.c.i32Const(int32(fc.abi.MaskObjFastArray))
	fc.c.op(opI32And)
	fc.c.op(opI32Eqz)
	fc.c.brIf(bailDepth)

	fc.c.localGet(a.objPtrLocal)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjArrayCount)
	fc.c.localSet(a.cntLocal)
	fc.c.localGet(a.objPtrLocal)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjArrayValues)
	fc.c.localSet(a.ptrLocal)

	if a.hasLen {
		fc.c.localGet(a.objPtrLocal)
		fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
		fc.c.mem(opI64Load, 3, fc.abi.OffPropValue)
		fc.c.localSet(a.lenLocal)
		fc.c.localGet(a.lenLocal)
		fc.c.u64Const(1 << 32)
		fc.c.op(opI64GeU)
		fc.c.brIf(bailDepth)
		fc.c.localGet(a.lenLocal)
		fc.c.op(opI32WrapI64)
		fc.c.localSet(a.lenI32Local)
	}

	fc.popFrame()
	fc.c.end()
}

// Interval Range Proof for specI32 loops.
//
// Propagates sound [lo, hi] int64 value intervals from preheader blocks and
// loop-body bitwise/shift/constant producers into specI32 arithmetic ops so
// provably overflow-free additions/subtractions/multiplications, -0-free
// multiplications/negations, and non-negative unsigned right shifts emit bare
// i32 Wasm instructions without i64 promotion or bailout guards.

type i32RangeState struct {
	vars  []i32Interval
	args  []i32Interval
	sunk  []i32Interval
	stack []i32Interval
}

func (s *i32RangeState) clone() i32RangeState {
	return i32RangeState{
		vars:  slices.Clone(s.vars),
		args:  slices.Clone(s.args),
		sunk:  slices.Clone(s.sunk),
		stack: slices.Clone(s.stack),
	}
}

func joinI32Interval(a, b i32Interval) i32Interval {
	if !a.valid {
		return b
	}

	if !b.valid {
		return a
	}

	return i32Interval{valid: true, lo: min(a.lo, b.lo), hi: max(a.hi, b.hi)}
}

func widenI32Interval(old, cur i32Interval) i32Interval {
	if !old.valid {
		return cur
	}

	if !cur.valid {
		return old
	}

	lo := old.lo
	if cur.lo < old.lo {
		lo = math.MinInt32
	}

	hi := old.hi
	if cur.hi > old.hi {
		hi = math.MaxInt32
	}

	return i32Interval{valid: true, lo: lo, hi: hi}
}

// meetPreLoopInterval meets two pre-loop intervals where !valid means "unknown
// JSValue (not proven int32)" (top).
func meetPreLoopInterval(old, cur i32Interval, widen bool) i32Interval {
	if !old.valid || !cur.valid {
		return i32Interval{}
	}

	if widen {
		return widenI32Interval(old, cur)
	}

	return i32Interval{valid: true, lo: min(old.lo, cur.lo), hi: max(old.hi, cur.hi)}
}

func i32BitMaskUpper(v int64) int64 {
	if v <= 0 {
		return 0
	}

	n := bits.Len64(uint64(v))
	if n >= 31 {
		return math.MaxInt32
	}

	return (int64(1) << n) - 1
}

func clampI32Range(lo, hi int64) i32Interval {
	if lo < math.MinInt32 {
		lo = math.MinInt32
	}

	if hi > math.MaxInt32 {
		hi = math.MaxInt32
	}

	if lo > hi {
		return i32RangeTop()
	}

	return i32Interval{valid: true, lo: lo, hi: hi}
}

func (fc *funcCompiler) analyzeLoopI32Ranges(lp *versionedLoop) {
	if lp == nil || !lp.specI32 {
		return
	}

	preLoc, preArg := fc.computePreLoopI32Ranges(lp)
	lp.i32Proof = fc.solveLoopI32Ranges(lp, preLoc, preArg)
}

func (fc *funcCompiler) computePreLoopI32Ranges(lp *versionedLoop) (preLoc, preArg []i32Interval) {
	cfg := fc.cfg
	varCount := fc.fn.VarCount
	argCount := fc.fn.ArgCount

	preLoc = make([]i32Interval, varCount)
	preArg = make([]i32Interval, argCount)

	if lp.header == 0 {
		return preLoc, preArg
	}

	stackCap := cfg.maxStack + 4
	entry := make([]*i32RangeState, len(cfg.blocks))
	entry[0] = &i32RangeState{
		vars:  make([]i32Interval, varCount),
		args:  make([]i32Interval, argCount),
		stack: make([]i32Interval, stackCap),
	}

	inQueue := make([]bool, len(cfg.blocks))
	work := []int{0}
	inQueue[0] = true

	emptyState := i32RangeState{
		vars:  make([]i32Interval, varCount),
		args:  make([]i32Interval, argCount),
		stack: make([]i32Interval, stackCap),
	}
	headerSeen := false

	for len(work) > 0 {
		bID := work[0]
		work = work[1:]
		inQueue[bID] = false

		b := cfg.blocks[bID]
		cur := entry[bID].clone()

		if b.isCatchEntry {
			clear(cur.vars)
			clear(cur.args)
			clear(cur.stack)
		}

		for i := b.start; i < b.end; i++ {
			fc.stepI32RangeInst(lp, i, &cfg.insts[i], &cur, false)
		}

		for _, cs := range b.catchSuccs {
			if !lp.bodySet[cs.id] &&
				mergePreLoopBlockState(entry, cs.id, &emptyState, cs.entryDepth, cs.id <= bID, stackCap) &&
				!inQueue[cs.id] {
				work = append(work, cs.id)
				inQueue[cs.id] = true
			}
		}

		if b.end == b.start {
			continue
		}

		afterDepth := cfg.insts[b.end-1].afterDepth
		for _, succ := range b.succs {
			if succ.id == lp.header {
				mergePreLoopHeaderVars(preLoc, preArg, &cur, &headerSeen)

				continue
			}

			if !lp.bodySet[succ.id] &&
				mergePreLoopBlockState(entry, succ.id, &cur, afterDepth, succ.id <= bID, stackCap) &&
				!inQueue[succ.id] {
				work = append(work, succ.id)
				inQueue[succ.id] = true
			}
		}
	}

	return preLoc, preArg
}

func mergePreLoopHeaderVars(preLoc, preArg []i32Interval, cur *i32RangeState, headerSeen *bool) {
	if !*headerSeen {
		copy(preLoc, cur.vars)
		copy(preArg, cur.args)

		*headerSeen = true

		return
	}

	for k := range preLoc {
		preLoc[k] = meetPreLoopInterval(preLoc[k], cur.vars[k], false)
	}

	for k := range preArg {
		preArg[k] = meetPreLoopInterval(preArg[k], cur.args[k], false)
	}
}

func mergePreLoopBlockState(
	entry []*i32RangeState,
	target int,
	src *i32RangeState,
	depth int,
	widen bool,
	stackCap int,
) bool {
	if entry[target] == nil {
		st := &i32RangeState{
			vars:  slices.Clone(src.vars),
			args:  slices.Clone(src.args),
			stack: make([]i32Interval, stackCap),
		}
		copy(st.stack[:depth], src.stack[:depth])
		entry[target] = st

		return true
	}

	dst := entry[target]
	changed := false

	for k := range dst.vars {
		if m := meetPreLoopInterval(dst.vars[k], src.vars[k], widen); m != dst.vars[k] {
			dst.vars[k] = m
			changed = true
		}
	}

	for k := range dst.args {
		if m := meetPreLoopInterval(dst.args[k], src.args[k], widen); m != dst.args[k] {
			dst.args[k] = m
			changed = true
		}
	}

	for k := range depth {
		if m := meetPreLoopInterval(dst.stack[k], src.stack[k], widen); m != dst.stack[k] {
			dst.stack[k] = m
			changed = true
		}
	}

	return changed
}

func (fc *funcCompiler) solveLoopI32Ranges(
	lp *versionedLoop,
	preLoc, preArg []i32Interval,
) map[int]i32OpProof {
	cfg := fc.cfg
	entry := make([]*i32RangeState, len(cfg.blocks))
	entry[lp.header] = fc.initLoopRangeEntry(lp, preLoc, preArg)

	inQueue := make([]bool, len(cfg.blocks))
	work := []int{lp.header}
	inQueue[lp.header] = true

	for len(work) > 0 {
		bID := work[0]
		work = work[1:]
		inQueue[bID] = false

		b := cfg.blocks[bID]
		cur := entry[bID].clone()

		for i := b.start; i < b.end; i++ {
			fc.stepI32RangeInst(lp, i, &cfg.insts[i], &cur, true)
		}

		if b.end == b.start {
			continue
		}

		afterDepth := cfg.insts[b.end-1].afterDepth
		for _, succ := range b.succs {
			if lp.bodySet[succ.id] &&
				mergeLoopRangeState(entry, succ.id, &cur, afterDepth, succ.id <= bID, cfg.maxStack+4) &&
				!inQueue[succ.id] {
				work = append(work, succ.id)
				inQueue[succ.id] = true
			}
		}
	}

	return fc.collectLoopI32Proofs(lp, entry)
}

func (fc *funcCompiler) initLoopRangeEntry(
	lp *versionedLoop,
	preLoc, preArg []i32Interval,
) *i32RangeState {
	initVars := make([]i32Interval, fc.fn.VarCount)
	for i := range initVars {
		if preLoc[i].valid {
			initVars[i] = preLoc[i]
		} else {
			initVars[i] = i32RangeTop()
		}
	}

	initArgs := make([]i32Interval, fc.fn.ArgCount)
	for i := range initArgs {
		if preArg[i].valid {
			initArgs[i] = preArg[i]
		} else {
			initArgs[i] = i32RangeTop()
		}
	}

	initSunk := make([]i32Interval, len(lp.sunkFields))
	for i := range initSunk {
		initSunk[i] = i32RangeTop()
	}

	return &i32RangeState{
		vars:  initVars,
		args:  initArgs,
		sunk:  initSunk,
		stack: make([]i32Interval, fc.cfg.maxStack+4),
	}
}

func (fc *funcCompiler) collectLoopI32Proofs(
	lp *versionedLoop,
	entry []*i32RangeState,
) map[int]i32OpProof {
	var proofs map[int]i32OpProof

	for _, bID := range lp.bodyBlocks {
		st := entry[bID]
		if st == nil {
			continue
		}

		b := fc.cfg.blocks[bID]
		cur := st.clone()

		for i := b.start; i < b.end; i++ {
			if p := fc.stepI32RangeInst(lp, i, &fc.cfg.insts[i], &cur, true); p != i32ProofNone {
				if proofs == nil {
					proofs = make(map[int]i32OpProof)
				}

				proofs[i] = p
			}
		}
	}

	return proofs
}

func mergeLoopRangeState(
	entry []*i32RangeState,
	target int,
	src *i32RangeState,
	depth int,
	widen bool,
	stackCap int,
) bool {
	if entry[target] == nil {
		st := &i32RangeState{
			vars:  slices.Clone(src.vars),
			args:  slices.Clone(src.args),
			sunk:  slices.Clone(src.sunk),
			stack: make([]i32Interval, stackCap),
		}
		copy(st.stack[:depth], src.stack[:depth])
		entry[target] = st

		return true
	}

	dst := entry[target]
	changed := false

	merge := joinI32Interval
	if widen {
		merge = widenI32Interval
	}

	for k := range dst.vars {
		m := merge(dst.vars[k], src.vars[k])
		if m != dst.vars[k] {
			dst.vars[k] = m
			changed = true
		}
	}

	for k := range dst.args {
		m := merge(dst.args[k], src.args[k])
		if m != dst.args[k] {
			dst.args[k] = m
			changed = true
		}
	}

	for k := range dst.sunk {
		m := merge(dst.sunk[k], src.sunk[k])
		if m != dst.sunk[k] {
			dst.sunk[k] = m
			changed = true
		}
	}

	for k := range depth {
		m := merge(dst.stack[k], src.stack[k])
		if m != dst.stack[k] {
			dst.stack[k] = m
			changed = true
		}
	}

	return changed
}

func (fc *funcCompiler) stepI32RangeInst(
	lp *versionedLoop,
	instIdx int,
	ci *cfgInst,
	cur *i32RangeState,
	inLoop bool,
) i32OpProof {
	in := ci.inst
	d := ci.depth
	proof := i32ProofNone

	if p, handled := fc.stepI32RangeVarOrMemInst(lp, instIdx, in, d, cur, inLoop); handled {
		proof = p
	} else {
		switch in.Op {
		case qjsbc.OpPushI32:
			cur.stack[d] = i32RangeConst(in.A)
		case qjsbc.OpPushConst:
			if c := fc.fn.CPool[in.A]; c.Kind == qjsbc.ConstInt32 {
				cur.stack[d] = i32RangeConst(c.Int)
			} else {
				cur.stack[d] = i32Interval{}
			}
		case qjsbc.OpToPropkey2:
			// Preserves stack[d-2] and stack[d-1].
		case qjsbc.OpAnd, qjsbc.OpOr, qjsbc.OpXor, qjsbc.OpShl, qjsbc.OpSar, qjsbc.OpShr,
			qjsbc.OpAdd, qjsbc.OpSub, qjsbc.OpMul:
			cur.stack[d-2], proof = evalI32BinOp(in.Op, cur.stack[d-2], cur.stack[d-1], inLoop)
		case qjsbc.OpNot:
			a := cur.stack[d-1]
			if a.valid {
				cur.stack[d-1] = i32Interval{valid: true, lo: -a.hi - 1, hi: -a.lo - 1}
			} else {
				cur.stack[d-1] = i32RangeTop()
			}
		case qjsbc.OpNeg:
			cur.stack[d-1], proof = evalI32Neg(cur.stack[d-1], inLoop)
		case qjsbc.OpInc, qjsbc.OpDec:
			if inLoop {
				cur.stack[d-1], proof = evalI32Step(cur.stack[d-1], in.Op == qjsbc.OpInc)
			} else {
				cur.stack[d-1] = i32Interval{}
			}
		case qjsbc.OpPostInc, qjsbc.OpPostDec:
			if inLoop {
				cur.stack[d], proof = evalI32Step(cur.stack[d-1], in.Op == qjsbc.OpPostInc)
			} else {
				cur.stack[d] = i32Interval{}
			}
		default:
			if !stepStackPerm(in.Op, d, cur.stack) {
				pop, _, _ := opStackDelta(in, d, ci.catches)
				base := d - pop

				for k := base; k < ci.afterDepth; k++ {
					cur.stack[k] = i32Interval{}
				}
			}
		}
	}

	for k := ci.afterDepth; k < len(cur.stack); k++ {
		cur.stack[k] = i32Interval{}
	}

	return proof
}

func (fc *funcCompiler) stepI32RangeVarOrMemInst(
	lp *versionedLoop,
	instIdx int,
	in qjsbc.Inst,
	d int,
	cur *i32RangeState,
	inLoop bool,
) (i32OpProof, bool) {
	if p, ok := fc.stepI32RangeVarInst(in, d, cur, inLoop); ok {
		return p, true
	}

	return i32ProofNone, fc.stepI32RangeMemInst(lp, instIdx, in, d, cur, inLoop)
}

func i32DefaultInterval(inLoop bool) i32Interval {
	if inLoop {
		return i32RangeTop()
	}

	return i32Interval{}
}

func i32StoredInterval(v i32Interval, inLoop bool) i32Interval {
	if !v.valid && inLoop {
		return i32RangeTop()
	}

	return v
}

func (fc *funcCompiler) isTrackedRangeLoc(idx int, vars []i32Interval) bool {
	_, isCap := fc.locVarRef[idx]

	return !isCap && idx >= 0 && idx < len(vars)
}

func (fc *funcCompiler) isTrackedRangeArg(idx int, args []i32Interval) bool {
	_, isCap := fc.argVarRef[idx]

	return !isCap && idx >= 0 && idx < len(args)
}

func (fc *funcCompiler) stepI32RangeVarInst(
	in qjsbc.Inst,
	d int,
	cur *i32RangeState,
	inLoop bool,
) (i32OpProof, bool) {
	idx := int(in.A)
	proof := i32ProofNone

	switch in.Op {
	case qjsbc.OpGetLoc, qjsbc.OpGetLocCheck:
		if fc.isTrackedRangeLoc(idx, cur.vars) {
			cur.stack[d] = cur.vars[idx]
		} else {
			cur.stack[d] = i32DefaultInterval(inLoop)
		}
	case qjsbc.OpPutLoc, qjsbc.OpSetLoc, qjsbc.OpPutLocCheck:
		if fc.isTrackedRangeLoc(idx, cur.vars) {
			cur.vars[idx] = i32StoredInterval(cur.stack[d-1], inLoop)
		}
	case qjsbc.OpPutLocCheckInit, qjsbc.OpSetLocUninitialized:
		if idx >= 0 && idx < len(cur.vars) {
			cur.vars[idx] = i32Interval{}
		}
	case qjsbc.OpIncLoc, qjsbc.OpDecLoc:
		if !fc.isTrackedRangeLoc(idx, cur.vars) {
			return i32ProofNone, true
		}

		if inLoop {
			cur.vars[idx], proof = evalI32Step(cur.vars[idx], in.Op == qjsbc.OpIncLoc)
		} else {
			cur.vars[idx] = i32Interval{}
		}
	case qjsbc.OpAddLoc:
		if !fc.isTrackedRangeLoc(idx, cur.vars) {
			return i32ProofNone, true
		}

		if inLoop {
			cur.vars[idx], proof = evalI32BinOp(qjsbc.OpAdd, cur.vars[idx], cur.stack[d-1], true)
		} else {
			cur.vars[idx] = i32Interval{}
		}
	case qjsbc.OpGetArg:
		if fc.isTrackedRangeArg(idx, cur.args) {
			cur.stack[d] = cur.args[idx]
		} else {
			cur.stack[d] = i32DefaultInterval(inLoop)
		}
	case qjsbc.OpPutArg, qjsbc.OpSetArg:
		if fc.isTrackedRangeArg(idx, cur.args) {
			cur.args[idx] = i32StoredInterval(cur.stack[d-1], inLoop)
		}
	case qjsbc.OpGetVarRef:
		cur.stack[d] = i32DefaultInterval(inLoop)
	default:
		return i32ProofNone, false
	}

	return proof, true
}

func (fc *funcCompiler) stepI32RangeMemInst(
	lp *versionedLoop,
	instIdx int,
	in qjsbc.Inst,
	d int,
	cur *i32RangeState,
	inLoop bool,
) bool {
	def := i32DefaultInterval(inLoop)

	switch in.Op {
	case qjsbc.OpGetLength:
		if _, ok := lp.arrayInsts[instIdx]; inLoop && ok {
			cur.stack[d-1] = i32Interval{valid: true, lo: 0, hi: math.MaxInt32}
		} else {
			cur.stack[d-1] = def
		}
	case qjsbc.OpGetArrayEl:
		cur.stack[d-2] = def
	case qjsbc.OpGetArrayEl2:
		cur.stack[d-1] = def
	case qjsbc.OpGetField:
		if sfIdx, ok := lp.sunkFieldInsts[instIdx]; inLoop && ok && sfIdx < len(cur.sunk) {
			cur.stack[d-1] = cur.sunk[sfIdx]
		} else {
			cur.stack[d-1] = def
		}
	case qjsbc.OpGetField2:
		if sfIdx, ok := lp.sunkFieldInsts[instIdx]; inLoop && ok && sfIdx < len(cur.sunk) {
			cur.stack[d] = cur.sunk[sfIdx]
		} else {
			cur.stack[d] = def
		}
	case qjsbc.OpPutField:
		if sfIdx, ok := lp.sunkFieldInsts[instIdx]; inLoop && ok && sfIdx < len(cur.sunk) {
			cur.sunk[sfIdx] = i32StoredInterval(cur.stack[d-1], true)
		}
	default:
		return false
	}

	return true
}

func evalI32BinOp(op qjsbc.Op, a, b i32Interval, inLoop bool) (i32Interval, i32OpProof) {
	switch op {
	case qjsbc.OpAnd:
		return evalI32And(a, b), i32ProofNone
	case qjsbc.OpOr, qjsbc.OpXor:
		if a.valid && b.valid && a.lo >= 0 && b.lo >= 0 {
			return i32Interval{valid: true, lo: 0, hi: i32BitMaskUpper(a.hi | b.hi)}, i32ProofNone
		}

		return i32RangeTop(), i32ProofNone
	case qjsbc.OpSar:
		return evalI32Sar(a, b), i32ProofNone
	case qjsbc.OpShr:
		return evalI32Shr(a, b, inLoop)
	case qjsbc.OpShl:
		if a.valid && b.valid && b.lo == b.hi {
			s := uint(uint32(b.lo) & 31)
			lo, hi := a.lo<<s, a.hi<<s

			if lo >= math.MinInt32 && hi <= math.MaxInt32 {
				return i32Interval{valid: true, lo: lo, hi: hi}, i32ProofNone
			}
		}

		return i32RangeTop(), i32ProofNone
	case qjsbc.OpAdd:
		return evalI32AddSub(a, b, true, inLoop)
	case qjsbc.OpSub:
		return evalI32AddSub(a, b, false, inLoop)
	case qjsbc.OpMul:
		return evalI32Mul(a, b, inLoop)
	default:
		return i32Interval{}, i32ProofNone
	}
}

func evalI32And(a, b i32Interval) i32Interval {
	aNonNeg := a.valid && a.lo >= 0
	bNonNeg := b.valid && b.lo >= 0

	switch {
	case aNonNeg && bNonNeg:
		return i32Interval{valid: true, lo: 0, hi: min(a.hi, b.hi)}
	case aNonNeg:
		return i32Interval{valid: true, lo: 0, hi: a.hi}
	case bNonNeg:
		return i32Interval{valid: true, lo: 0, hi: b.hi}
	default:
		return i32RangeTop()
	}
}

func evalI32Sar(a, b i32Interval) i32Interval {
	src := a
	if !src.valid {
		src = i32RangeTop()
	}

	if b.valid && b.lo == b.hi {
		s := uint(uint32(b.lo) & 31)

		return i32Interval{valid: true, lo: src.lo >> s, hi: src.hi >> s}
	}

	if b.valid && b.lo >= 0 && b.hi <= 31 {
		lo := src.lo >> uint(b.hi)
		if src.lo < 0 {
			lo = src.lo >> uint(b.lo)
		}

		hi := src.hi >> uint(b.lo)
		if src.hi < 0 {
			hi = src.hi >> uint(b.hi)
		}

		return i32Interval{valid: true, lo: lo, hi: hi}
	}

	return i32RangeTop()
}

func evalI32Shr(a, b i32Interval, inLoop bool) (i32Interval, i32OpProof) {
	if b.valid && b.lo == b.hi {
		s := uint(uint32(b.lo) & 31)
		if s >= 1 {
			if a.valid && a.lo >= 0 {
				return i32Interval{valid: true, lo: a.lo >> s, hi: a.hi >> s}, i32ProofShrNonNeg
			}

			if a.valid && a.hi < 0 {
				lo := int64(uint32(int32(a.lo)) >> s)
				hi := int64(uint32(int32(a.hi)) >> s)

				return i32Interval{valid: true, lo: lo, hi: hi}, i32ProofShrNonNeg
			}

			return i32Interval{valid: true, lo: 0, hi: (int64(1) << (32 - s)) - 1}, i32ProofShrNonNeg
		}

		if a.valid && a.lo >= 0 {
			return a, i32ProofShrNonNeg
		}

		if inLoop {
			return i32Interval{valid: true, lo: 0, hi: math.MaxInt32}, i32ProofNone
		}

		return i32Interval{}, i32ProofNone
	}

	if b.valid && b.lo >= 1 && b.hi <= 31 {
		return i32Interval{valid: true, lo: 0, hi: (int64(1) << (32 - uint(b.lo))) - 1}, i32ProofShrNonNeg
	}

	if inLoop {
		return i32Interval{valid: true, lo: 0, hi: math.MaxInt32}, i32ProofNone
	}

	return i32Interval{}, i32ProofNone
}

func evalI32AddSub(a, b i32Interval, isAdd, inLoop bool) (i32Interval, i32OpProof) {
	if !a.valid || !b.valid {
		if !inLoop {
			return i32Interval{}, i32ProofNone
		}

		if !a.valid {
			a = i32RangeTop()
		}

		if !b.valid {
			b = i32RangeTop()
		}
	}

	var lo, hi int64
	if isAdd {
		lo, hi = a.lo+b.lo, a.hi+b.hi
	} else {
		lo, hi = a.lo-b.hi, a.hi-b.lo
	}

	if lo >= math.MinInt32 && hi <= math.MaxInt32 {
		return i32Interval{valid: true, lo: lo, hi: hi}, i32ProofNoOvf
	}

	if !inLoop {
		return i32Interval{}, i32ProofNone
	}

	return clampI32Range(lo, hi), i32ProofNone
}

func evalI32Mul(a, b i32Interval, inLoop bool) (i32Interval, i32OpProof) {
	if !a.valid || !b.valid {
		if !inLoop {
			return i32Interval{}, i32ProofNone
		}

		if !a.valid {
			a = i32RangeTop()
		}

		if !b.valid {
			b = i32RangeTop()
		}
	}

	p1, p2 := a.lo*b.lo, a.lo*b.hi
	p3, p4 := a.hi*b.lo, a.hi*b.hi
	lo := min(min(p1, p2), min(p3, p4))
	hi := max(max(p1, p2), max(p3, p4))

	noOvf := lo >= math.MinInt32 && hi <= math.MaxInt32
	aZero, aNeg := a.lo <= 0 && a.hi >= 0, a.lo < 0
	bZero, bNeg := b.lo <= 0 && b.hi >= 0, b.lo < 0
	canBeNegZero := (aZero && bNeg) || (bZero && aNeg)
	noNegZero := !canBeNegZero

	proof := i32ProofNone
	if noOvf {
		proof |= i32ProofNoOvf
	}

	switch {
	case noNegZero:
		proof |= i32ProofNoNegZero
	case a.lo >= 0:
		proof |= i32ProofMulANonNeg
	case b.lo >= 0:
		proof |= i32ProofMulBNonNeg
	}

	if !inLoop {
		if noOvf && noNegZero {
			return i32Interval{valid: true, lo: lo, hi: hi}, proof
		}

		return i32Interval{}, i32ProofNone
	}

	return clampI32Range(lo, hi), proof
}

func evalI32Neg(a i32Interval, inLoop bool) (i32Interval, i32OpProof) {
	if !a.valid {
		if !inLoop {
			return i32Interval{}, i32ProofNone
		}

		a = i32RangeTop()
	}

	noOvf := a.lo > math.MinInt32
	noNegZero := a.lo > 0 || a.hi < 0

	proof := i32ProofNone
	if noOvf {
		proof |= i32ProofNoOvf
	}

	if noNegZero {
		proof |= i32ProofNoNegZero
	}

	if !inLoop {
		if noOvf && noNegZero {
			return i32Interval{valid: true, lo: -a.hi, hi: -a.lo}, proof
		}

		return i32Interval{}, i32ProofNone
	}

	return clampI32Range(-a.hi, -a.lo), proof
}

func evalI32Step(a i32Interval, isInc bool) (i32Interval, i32OpProof) {
	if !a.valid {
		a = i32RangeTop()
	}

	if isInc {
		if a.hi < math.MaxInt32 {
			return i32Interval{valid: true, lo: a.lo + 1, hi: a.hi + 1}, i32ProofNoOvf
		}

		return clampI32Range(a.lo+1, a.hi+1), i32ProofNone
	}

	if a.lo > math.MinInt32 {
		return i32Interval{valid: true, lo: a.lo - 1, hi: a.hi - 1}, i32ProofNoOvf
	}

	return clampI32Range(a.lo-1, a.hi-1), i32ProofNone
}

// Multi-Array No-Alias BCE & Post-Mutation Bailout-Free Verification.

// emitDenseArrayNumericPrescan scans a dense array's BCE-proven [lo, hi] index
// range at loop entry, bailing to ctrlLoopBail if any element is non-numeric
// (or non-int32 for specI32). Caller has already verified 0 <= lo <= hi < cnt.
func (fc *funcCompiler) emitDenseArrayNumericPrescan(lp *versionedLoop, rg bceArrayRange) {
	plan := lp.bce
	a := &lp.arrays[rg.arrIdx]
	bailDepth := fc.frameDepth(ctrlLoopBail, lp.header)

	fc.emitLoadLoopVarI64(lp, rg.v, fc.tmpA, bailDepth)
	fc.emitBCEInterval(plan.itersLocal, rg.step, rg.minOff, rg.maxOff)

	fc.c.localGet(fc.tmpB)
	fc.c.op(opI32WrapI64)
	fc.c.localSet(plan.prescanIdxLocal)

	fc.c.localGet(fc.tmpRes)
	fc.c.op(opI32WrapI64)
	fc.c.localSet(plan.prescanEndLocal)

	fc.c.loop(tVoid)
	fc.pushFrame(ctrlLoop, -1)

	loopBail := fc.frameDepth(ctrlLoopBail, lp.header)

	fc.c.localGet(a.ptrLocal)
	fc.c.localGet(plan.prescanIdxLocal)
	fc.c.i32Const(3)
	fc.c.op(opI32Shl)
	fc.c.op(opI32Add)
	fc.c.mem(opI64Load, 3, 0)
	fc.c.localSet(fc.tmpA)

	if lp.specI32 {
		fc.c.localGet(fc.tmpA)
		fc.c.u64Const(1 << 32)
		fc.c.op(opI64GeU)
		fc.c.brIf(loopBail)
	} else {
		fc.emitIsNumber(fc.tmpA)
		fc.c.op(opI32Eqz)
		fc.c.brIf(loopBail)
	}

	fc.c.localGet(plan.prescanIdxLocal)
	fc.c.localGet(plan.prescanEndLocal)
	fc.c.op(opI32LtU)
	fc.c.ifOpen(tVoid)
	fc.c.localGet(plan.prescanIdxLocal)
	fc.c.i32Const(1)
	fc.c.op(opI32Add)
	fc.c.localSet(plan.prescanIdxLocal)
	fc.c.br(1) // continue $scan
	fc.c.end()

	fc.popFrame()
	fc.c.end()
}

type sameIdxReadKey struct {
	arrIdx int
	v      loopVarRef
}

// findSameIndexNonAliasedReads detects post-mutation OpGetArrayEl instructions
// inside a simple 2-block loop body that re-read the exact same read-only array
// and unmodified loop variable key as an earlier pre-mutation OpGetArrayEl.
func (fc *funcCompiler) findSameIndexNonAliasedReads(lp *versionedLoop, bBlk *cfgBlock) map[int]int {
	seenPre := make(map[sameIdxReadKey]bool)
	matched := make(map[int]int) // instIdx -> arrIdx
	keyVar := make([]loopVarRef, fc.cfg.maxStack+4)

	for i := bBlk.start; i < bBlk.end; i++ {
		ci := &fc.cfg.insts[i]
		in := ci.inst
		d := ci.depth

		if in.Op == qjsbc.OpGetArrayEl {
			if arrIdx, ok := lp.arrayInsts[i]; ok && !lp.arrays[arrIdx].hasPut {
				kv := keyVar[d-1]
				if kv.kind != lvNone && lp.types.instIn[i][d-1] == vtInt32 {
					rk := sameIdxReadKey{arrIdx: arrIdx, v: kv}
					if !lp.mutBefore[i] {
						seenPre[rk] = true
					} else if seenPre[rk] {
						matched[i] = arrIdx
					}
				}
			}
		}

		// Invalidate any seenPre entries whose key variable is mutated here.
		if mutV := writtenLoopVarOfInst(in); mutV.kind != lvNone {
			for rk := range seenPre {
				if rk.v == mutV {
					delete(seenPre, rk)
				}
			}
		}

		stepKeyVarStack(ci, keyVar)
	}

	return matched
}

func writtenLoopVarOfInst(in qjsbc.Inst) loopVarRef {
	switch in.Op {
	case qjsbc.OpPutLoc, qjsbc.OpSetLoc, qjsbc.OpPutLocCheck,
		qjsbc.OpPutLocCheckInit, qjsbc.OpSetLocUninitialized,
		qjsbc.OpIncLoc, qjsbc.OpDecLoc, qjsbc.OpAddLoc:
		return loopVarRef{kind: lvLoc, idx: int(in.A)}
	case qjsbc.OpPutArg, qjsbc.OpSetArg:
		return loopVarRef{kind: lvArg, idx: int(in.A)}
	default:
		return loopVarRef{}
	}
}

func stepKeyVarStack(ci *cfgInst, s []loopVarRef) {
	in := ci.inst
	d := ci.depth

	switch in.Op {
	case qjsbc.OpGetLoc, qjsbc.OpGetLocCheck:
		s[d] = loopVarRef{kind: lvLoc, idx: int(in.A)}
	case qjsbc.OpGetArg:
		s[d] = loopVarRef{kind: lvArg, idx: int(in.A)}
	default:
		if !stepStackPerm(in.Op, d, s) {
			pop, _, _ := opStackDelta(in, d, ci.catches)
			base := d - pop

			for k := base; k < ci.afterDepth; k++ {
				s[k] = loopVarRef{}
			}
		}
	}

	for k := ci.afterDepth; k < len(s); k++ {
		s[k] = loopVarRef{}
	}
}

func addUniqueAliasPair(pairs []arrayAliasPair, a, b int) []arrayAliasPair {
	if a == b {
		return pairs
	}

	if a > b {
		a, b = b, a
	}

	for _, p := range pairs {
		if p.a == a && p.b == b {
			return pairs
		}
	}

	return append(pairs, arrayAliasPair{a: a, b: b})
}

// verifyAndBuildPostMutPlan verifies that every instruction executing after an
// OpPutArrayEl in lp is 100% bailout-free (backed by BCE, loop-entry dense
// numeric pre-scans, non-aliasing guards, and/or specI32 range proofs).
func (fc *funcCompiler) verifyAndBuildPostMutPlan(lp *versionedLoop) bool {
	_, bBlk, ok := fc.matchSimple2BlockLoop(lp)
	if !ok {
		return false
	}

	sameIdxReads := fc.findSameIndexNonAliasedReads(lp, bBlk)
	prescanArrs := make([]bool, len(lp.arrays))
	noBailGet := make(map[int]bool)

	var aliasPairs []arrayAliasPair

	hasPostMutPut := false
	needAllPutsCompatible := false

	for _, bID := range lp.bodyBlocks {
		b := fc.cfg.blocks[bID]
		for i := b.start; i < b.end; i++ {
			if !lp.mutBefore[i] {
				continue
			}

			if !fc.verifyOnePostMutInst(
				lp, i, &fc.cfg.insts[i], sameIdxReads,
				prescanArrs, noBailGet, &aliasPairs,
				&hasPostMutPut, &needAllPutsCompatible,
			) {
				return false
			}
		}
	}

	if needAllPutsCompatible && !fc.allLoopArrayPutsNumeric(lp) {
		return false
	}

	lp.hasPostMutOps = true
	lp.hasPostMutPut = hasPostMutPut
	lp.aliasPairs = aliasPairs
	lp.prescanArrs = prescanArrs
	lp.noBailGetInst = noBailGet

	if lp.bce != nil {
		lp.bce.countdownDstArr = -1
	}

	return true
}

func (fc *funcCompiler) allLoopArrayPutsNumeric(lp *versionedLoop) bool {
	for _, bID := range lp.bodyBlocks {
		b := fc.cfg.blocks[bID]
		for i := b.start; i < b.end; i++ {
			ci := &fc.cfg.insts[i]
			if ci.inst.Op != qjsbc.OpPutArrayEl {
				continue
			}

			valT := lp.types.instIn[i][ci.depth-1]
			if lp.specI32 {
				if valT != vtInt32 {
					return false
				}
			} else if !valT.isNum() {
				return false
			}
		}
	}

	return true
}

func (fc *funcCompiler) verifyOnePostMutInst(
	lp *versionedLoop,
	i int,
	ci *cfgInst,
	sameIdxReads map[int]int,
	prescanArrs []bool,
	noBailGet map[int]bool,
	aliasPairs *[]arrayAliasPair,
	hasPostMutPut, needAllPutsCompatible *bool,
) bool {
	in := ci.inst
	d := ci.depth

	switch in.Op {
	case qjsbc.OpPutArrayEl:
		if !lp.isBCEInst(i) {
			return false
		}

		valT := lp.types.instIn[i][d-1]
		if (lp.specI32 && valT != vtInt32) || (!lp.specI32 && !valT.isNum()) {
			return false
		}

		*hasPostMutPut = true

		return true

	case qjsbc.OpGetArrayEl, qjsbc.OpGetArrayEl2:
		return verifyPostMutArrayGet(
			lp, i, sameIdxReads, prescanArrs, noBailGet, aliasPairs, needAllPutsCompatible,
		)

	case qjsbc.OpToPropkey2:
		return lp.types.instIn[i][d-1] == vtInt32

	case qjsbc.OpGetField, qjsbc.OpGetField2:
		_, isSunk := lp.sunkFieldInsts[i]

		return isSunk

	default:
		return fc.verifyPostMutArithInst(lp, i, ci)
	}
}

func verifyPostMutArrayGet(
	lp *versionedLoop,
	i int,
	sameIdxReads map[int]int,
	prescanArrs []bool,
	noBailGet map[int]bool,
	aliasPairs *[]arrayAliasPair,
	needAllPutsCompatible *bool,
) bool {
	if arrIdx, ok := sameIdxReads[i]; ok {
		noBailGet[i] = true

		for wIdx := range lp.arrays {
			if lp.arrays[wIdx].hasPut {
				*aliasPairs = addUniqueAliasPair(*aliasPairs, wIdx, arrIdx)
			}
		}

		return true
	}

	if !lp.isBCEInst(i) {
		return false
	}

	arrIdx := lp.arrayInsts[i]
	prescanArrs[arrIdx] = true
	noBailGet[i] = true
	*needAllPutsCompatible = true

	for wIdx := range lp.arrays {
		if lp.arrays[wIdx].hasPut && wIdx != arrIdx {
			*aliasPairs = addUniqueAliasPair(*aliasPairs, wIdx, arrIdx)
		}
	}

	return true
}

func (fc *funcCompiler) verifyPostMutArithInst(lp *versionedLoop, i int, ci *cfgInst) bool {
	in := ci.inst
	d := ci.depth

	switch in.Op {
	case qjsbc.OpInc, qjsbc.OpDec, qjsbc.OpPostInc, qjsbc.OpPostDec:
		return lp.types.instOut[i][d-1] != vtInt32 ||
			lp.isNoOvfStepInst(i) || lp.hasI32Proof(i, i32ProofNoOvf)

	case qjsbc.OpIncLoc, qjsbc.OpDecLoc:
		idx := int(in.A)

		isI32 := fc.varRepOf(idx) == repI32
		if pIdx, ok := lp.promotedLocMap[idx]; ok {
			isI32 = lp.promoted[pIdx].isI32
		}

		return !isI32 || lp.isSafeNoOvfLoc(idx) || lp.isNoOvfStepInst(i) || lp.hasI32Proof(i, i32ProofNoOvf)

	case qjsbc.OpAdd, qjsbc.OpSub:
		return lp.types.instOut[i][d-2] != vtInt32 || lp.hasI32Proof(i, i32ProofNoOvf)

	case qjsbc.OpAddLoc:
		idx := int(in.A)
		pIdx, ok := lp.promotedLocMap[idx]

		return !ok || !lp.promoted[pIdx].isI32 || lp.hasI32Proof(i, i32ProofNoOvf)

	case qjsbc.OpMul:
		return lp.types.instOut[i][d-2] != vtInt32 || lp.hasI32Proof(i, i32ProofNoOvf|i32ProofNoNegZero)

	case qjsbc.OpNeg:
		return lp.types.instOut[i][d-1] != vtInt32 || lp.hasI32Proof(i, i32ProofNoOvf|i32ProofNoNegZero)

	case qjsbc.OpShr:
		return lp.types.instOut[i][d-2] != vtInt32 || lp.hasI32Proof(i, i32ProofShrNonNeg)

	default:
		return true
	}
}
