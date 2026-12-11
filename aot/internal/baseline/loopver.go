package baseline

import (
	"math"
	"slices"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmmod"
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

	lp.wantTAVersion = len(lp.arrays) > 0 && fc.opt.EnableArrayFastPath && fc.abi.HasContiguousTypedArrays()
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
		case rtabi.ValHintInt:
			specT = vtInt32
		case rtabi.ValHintFloat64, rtabi.ValHintInt | rtabi.ValHintFloat64:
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

// HasVersionedLoops reports whether baseline compiles a loop of fn with
// loop versioning under opt (MIR O2 does not version loops yet, so aot
// leaves such functions to baseline).
func HasVersionedLoops(fn *qjsbc.Func, abi *rtabi.ABI, opt Options) bool {
	if reason, _ := unsupportedReason(fn); reason != "" {
		return false
	}

	cfg, err := buildCFG(fn)
	if err != nil {
		return false
	}

	fc := &funcCompiler{
		mod: &wasmModule{}, cfg: cfg, fn: fn, abi: abi, opt: opt, c: &wasmmod.Code{}, paramCount: numParams,
		argVarRef: make(map[int]int), locVarRef: make(map[int]int),
	}

	if len(fn.VarDefs) == fn.ArgCount+fn.VarCount && fn.VarRefCount > 0 {
		for i := range fn.ArgCount {
			if vd := fn.VarDefs[i]; vd.IsCaptured {
				fc.argVarRef[i] = vd.VarRefIdx
			}
		}

		for i := range fn.VarCount {
			if vd := fn.VarDefs[fn.ArgCount+i]; vd.IsCaptured {
				fc.locVarRef[i] = vd.VarRefIdx
			}
		}
	}

	fc.types = analyzeFuncTypes(cfg, fc.locVarRef, nil)
	fc.analyzeVersionedLoops()

	return len(fc.versionedLoops) > 0
}
