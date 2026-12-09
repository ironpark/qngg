package baseline

import (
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

const maxVersionedLoopInsts = 300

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
	f64Local uint32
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

type versionedLoop struct {
	header           int
	bodySet          []bool
	bodyBlocks       []int
	outerDomKids     []int // post-loop blocks w ∉ bodySet with idom[w] ∈ bodySet, descending RPO
	specUnbox        bool
	wantTAVersion    bool
	hasColdSlow      bool
	needRefreshLocal uint32 // i32: Level 1 flag set when a vtAny JS_TAG_OBJECT enters ToPrimitive

	arrays      []hoistedArray
	arrayInsts  map[int]int // instIdx -> index in arrays
	propkeyInst map[int]bool

	objs     []hoistedObj
	objInsts map[int]hoistedObjRef // instIdx -> (objIdx, siteIdx)

	numSources    []hoistedNumSource
	numSourceIdx  map[invSource]int // invSource -> index in numSources
	numSourceInst map[int]int       // instIdx -> index in numSources

	promoted       []promotedVar
	promotedLocMap map[int]int // loc idx -> index in promoted
	promotedArgMap map[int]int // arg idx -> index in promoted
	savedMuts      []savedMutVar
	mutBefore      []bool // per inst: true iff an OpPutArrayEl may precede inst in same iter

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
			if len(ci.catches) > 0 || !isLoopVerSafeOp(ci.inst.Op) {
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
		arrayInsts:     make(map[int]int),
		propkeyInst:    make(map[int]bool),
		objInsts:       make(map[int]hoistedObjRef),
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

	if !lp.specUnbox {
		lp.hasColdSlow = true
	}

	return lp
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
	switch op {
	case qjsbc.OpPushI32, qjsbc.OpPushConst, qjsbc.OpPushEmptyString,
		qjsbc.OpUndefined, qjsbc.OpNull, qjsbc.OpPushFalse, qjsbc.OpPushTrue,
		qjsbc.OpPushThis, qjsbc.OpPushBigintI32,
		qjsbc.OpDrop, qjsbc.OpNip, qjsbc.OpNip1, qjsbc.OpDup, qjsbc.OpDup1,
		qjsbc.OpDup2, qjsbc.OpDup3, qjsbc.OpInsert2, qjsbc.OpInsert3, qjsbc.OpInsert4,
		qjsbc.OpPerm3, qjsbc.OpPerm4, qjsbc.OpPerm5, qjsbc.OpSwap, qjsbc.OpSwap2,
		qjsbc.OpRot3l, qjsbc.OpRot3r, qjsbc.OpRot4l, qjsbc.OpRot5l,
		qjsbc.OpGetLoc, qjsbc.OpPutLoc, qjsbc.OpSetLoc,
		qjsbc.OpSetLocUninitialized, qjsbc.OpGetLocCheck,
		qjsbc.OpPutLocCheck, qjsbc.OpPutLocCheckInit,
		qjsbc.OpIncLoc, qjsbc.OpDecLoc, qjsbc.OpAddLoc,
		qjsbc.OpGetArg, qjsbc.OpPutArg, qjsbc.OpSetArg,
		qjsbc.OpGetVarRef,
		qjsbc.OpGetField, qjsbc.OpGetLength,
		qjsbc.OpGetArrayEl, qjsbc.OpGetArrayEl2, qjsbc.OpPutArrayEl,
		qjsbc.OpAdd, qjsbc.OpSub, qjsbc.OpMul, qjsbc.OpDiv, qjsbc.OpMod, qjsbc.OpPow,
		qjsbc.OpShl, qjsbc.OpSar, qjsbc.OpShr, qjsbc.OpAnd, qjsbc.OpXor, qjsbc.OpOr,
		qjsbc.OpNeg, qjsbc.OpPlus, qjsbc.OpNot, qjsbc.OpLnot,
		qjsbc.OpInc, qjsbc.OpDec, qjsbc.OpPostInc, qjsbc.OpPostDec,
		qjsbc.OpLt, qjsbc.OpLte, qjsbc.OpGt, qjsbc.OpGte,
		qjsbc.OpEq, qjsbc.OpNeq, qjsbc.OpStrictEq, qjsbc.OpStrictNeq,
		qjsbc.OpTypeof, qjsbc.OpTypeofIsUndefined, qjsbc.OpTypeofIsFunction,
		qjsbc.OpIsUndefined, qjsbc.OpIsNull, qjsbc.OpIsUndefinedOrNull,
		qjsbc.OpToPropkey2,
		qjsbc.OpGoto, qjsbc.OpIfFalse, qjsbc.OpIfTrue,
		qjsbc.OpReturn, qjsbc.OpReturnUndef, qjsbc.OpNop:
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

// collectLoopHoistTargets traces intra-block operand origins in bodyBlocks to
// find loop-invariant array receivers and monomorphic own-property objects.
// Returns false if any OpPutArrayEl targets a non-hoisted receiver (which could
// alias and resize a hoisted array).
func (fc *funcCompiler) collectLoopHoistTargets(
	lp *versionedLoop,
	writtenLoc, writtenArg []bool,
) bool {
	arrBySrc := make(map[invSource]int)
	objByKey := make(map[objHoistKey]int)
	origins := make([]slotOrigin, fc.cfg.maxStack+4)

	for _, bID := range lp.bodyBlocks {
		b := fc.cfg.blocks[bID]

		clear(origins)

		for i := b.start; i < b.end; i++ {
			ci := &fc.cfg.insts[i]
			if !fc.recordHoistTarget(lp, ci, i, origins, arrBySrc, objByKey) {
				return false
			}

			fc.stepSlotOrigins(ci, i, origins, writtenLoc, writtenArg)
		}
	}

	return true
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
		if !fc.recordHoistedFieldTarget(lp, ci, instIdx, origins[d-1], objByKey) {
			return false
		}
	case qjsbc.OpToPropkey2:
		if fc.opt.EnableArrayFastPath && origins[d-2].src.kind != invNone {
			lp.propkeyInst[instIdx] = true
		}
	}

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

func stepStackPermOrigin(op qjsbc.Op, d int, s []slotOrigin) bool {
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

// tryBuildSpecUnbox analyzes whether lp qualifies for loop-wide speculative
// i32/f64 unboxing with iteration-start rollback bailout to the fallback loop.
func (fc *funcCompiler) tryBuildSpecUnbox(
	lp *versionedLoop,
	writtenLoc, writtenArg, tdzLoc []bool,
) {
	if fc.cfg.blocks[lp.header].entryDepth != 0 {
		return
	}

	mutBefore, ok := checkNoGuardAfterMutation(fc.cfg, lp)
	if !ok || fc.hasCapturedMutation(writtenLoc, writtenArg) {
		return
	}

	lp.mutBefore = mutBefore
	fc.collectLoopNumSources(lp, writtenLoc, writtenArg, tdzLoc)

	liveInLoc, liveInArg := computeLoopLiveIn(fc.cfg, lp)
	candLoc, candI32, candArg := fc.initSpecUnboxCandidates(lp, writtenLoc, writtenArg, tdzLoc, liveInLoc)

	var loopTypes *funcTypeInfo

	for {
		var dropped bool

		loopTypes, dropped = fc.runLoopSpecTypeflow(lp, candLoc, candI32, candArg)
		if !dropped {
			break
		}
	}

	if !fc.allMutatedVarsNonRC(writtenLoc, writtenArg, candLoc, candArg) {
		return
	}

	if !fc.checkLoopFastPathPure(lp, loopTypes) {
		return
	}

	fc.commitSpecUnboxPlan(lp, loopTypes, writtenLoc, writtenArg, liveInLoc, liveInArg, candLoc, candI32, candArg)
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
	writtenLoc, writtenArg, tdzLoc, liveInLoc []bool,
) (candLoc, candI32, candArg []bool) {
	readOutside := fc.collectLocalsReadOutside(lp)
	candLoc = make([]bool, fc.fn.VarCount)
	candI32 = make([]bool, fc.fn.VarCount)
	candArg = make([]bool, fc.fn.ArgCount)

	for idx, w := range writtenLoc {
		if !w || tdzLoc[idx] {
			continue
		}

		switch fc.varRepOf(idx) {
		case repAny:
			if liveInLoc[idx] || !readOutside[idx] {
				candLoc[idx] = true
			}
		case repNonRC:
			if liveInLoc[idx] {
				candI32[idx] = true
			}
		}
	}

	copy(candArg, writtenArg)

	return candLoc, candI32, candArg
}

func (fc *funcCompiler) allMutatedVarsNonRC(writtenLoc, writtenArg, candLoc, candArg []bool) bool {
	for idx, w := range writtenLoc {
		if w && fc.varRepOf(idx) == repAny && !candLoc[idx] {
			return false
		}
	}

	for idx, w := range writtenArg {
		if w && !candArg[idx] {
			return false
		}
	}

	return true
}

func (fc *funcCompiler) commitSpecUnboxPlan(
	lp *versionedLoop,
	loopTypes *funcTypeInfo,
	writtenLoc, writtenArg, liveInLoc, liveInArg, candLoc, candI32, candArg []bool,
) {
	lp.specUnbox = true
	lp.types = loopTypes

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
		lp.promoted = append(lp.promoted, promotedVar{isI32: true, idx: idx, liveIn: true})
	}

	for idx, ok := range candArg {
		if !ok {
			continue
		}

		lp.promotedArgMap[idx] = len(lp.promoted)
		lp.promoted = append(lp.promoted, promotedVar{isArg: true, idx: idx, liveIn: liveInArg[idx] || true})
	}

	fc.recordSavedMutVars(lp, writtenLoc, writtenArg)
}

func (fc *funcCompiler) recordSavedMutVars(lp *versionedLoop, writtenLoc, writtenArg []bool) {
	for idx, w := range writtenLoc {
		if !w {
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
		lp.savedMuts = append(lp.savedMuts, savedMutVar{isArg: true, idx: idx, promoted: pIdx, rep: repF64})
	}
}

// checkNoGuardAfterMutation verifies that along any acyclic path from lp.header
// inside lp.bodySet, no OpPutArrayEl executes before another OpPutArrayEl or
// before any speculative guard (OpGetArrayEl/OpGetField/OpToPropkey2), and
// returns per-instruction mutBefore flags.
func checkNoGuardAfterMutation(cfg *funcCFG, lp *versionedLoop) ([]bool, bool) {
	mutEntry := make([]bool, len(cfg.blocks))
	mutExit := make([]bool, len(cfg.blocks))
	mutBefore := make([]bool, len(cfg.insts))

	changed := true
	for changed {
		changed = false

		for _, bID := range lp.bodyBlocks {
			b := cfg.blocks[bID]

			mut, ok := stepBlockMutation(cfg, lp, b, mutEntry[bID], mutBefore)
			if !ok {
				return nil, false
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

	return mutBefore, true
}

func stepBlockMutation(cfg *funcCFG, lp *versionedLoop, b *cfgBlock, mut bool, mutBefore []bool) (bool, bool) {
	for i := b.start; i < b.end; i++ {
		if mut {
			mutBefore[i] = true
		}

		switch cfg.insts[i].inst.Op {
		case qjsbc.OpPutArrayEl:
			if mut {
				return false, false
			}

			mut = true
		case qjsbc.OpGetArrayEl, qjsbc.OpGetArrayEl2, qjsbc.OpToPropkey2:
			if mut {
				return false, false
			}
		case qjsbc.OpGetField:
			if _, isHoisted := lp.objInsts[i]; isHoisted && mut {
				return false, false
			}
		}
	}

	return mut, true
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
	candLoc, candI32, candArg []bool,
) (*funcTypeInfo, bool) {
	varRep := buildLoopVarReps(fc.types.varRep, candLoc, candI32)
	entry := fc.solveLoopTypeEntry(lp, varRep, candArg)

	return fc.materializeLoopTypeInfo(lp, varRep, entry, candLoc, candI32, candArg)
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
	varRep []localRep,
	candArg []bool,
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
			fc.stepLoopSpecInst(lp, i, &cfg.insts[i], &cur, varRep, candArg)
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
	varRep []localRep,
	entry []*typeState,
	candLoc, candI32, candArg []bool,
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

			if checkDroppedCandidate(lp, i, ci, cur.stack, candLoc, candI32, candArg) {
				dropped = true
			}

			fc.stepLoopSpecInst(lp, i, ci, &cur, varRep, candArg)
			info.instOut[i] = slices.Clone(cur.stack[:ci.afterDepth])
			markSlotNeeds(info, info.instOut[i])
		}
	}

	return info, dropped
}

func checkDroppedCandidate(
	lp *versionedLoop,
	instIdx int,
	ci *cfgInst,
	stack []valType,
	candLoc, candI32, candArg []bool,
) bool {
	in := ci.inst
	d := ci.depth
	idx := int(in.A)

	switch in.Op {
	case qjsbc.OpPutLoc, qjsbc.OpSetLoc, qjsbc.OpPutLocCheck:
		if idx >= 0 && idx < len(candLoc) && candLoc[idx] && !stack[d-1].isNum() {
			candLoc[idx] = false

			return true
		}

		if idx >= 0 && idx < len(candI32) && candI32[idx] && stack[d-1] != vtInt32 {
			candI32[idx] = false

			return true
		}
	case qjsbc.OpIncLoc, qjsbc.OpDecLoc:
		if idx >= 0 && idx < len(candI32) && candI32[idx] && lp.mutBefore[instIdx] {
			candI32[idx] = false

			return true
		}
	case qjsbc.OpAddLoc:
		if idx >= 0 && idx < len(candLoc) && candLoc[idx] && !stack[d-1].isNum() {
			candLoc[idx] = false

			return true
		}

		if idx >= 0 && idx < len(candI32) && candI32[idx] {
			candI32[idx] = false

			return true
		}
	case qjsbc.OpPutArg, qjsbc.OpSetArg:
		if idx >= 0 && idx < len(candArg) && candArg[idx] && !stack[d-1].isNum() {
			candArg[idx] = false

			return true
		}
	}

	return false
}

func (fc *funcCompiler) stepLoopSpecInst(
	lp *versionedLoop,
	instIdx int,
	ci *cfgInst,
	cur *typeState,
	varRep []localRep,
	candArg []bool,
) {
	in := ci.inst
	d := ci.depth

	var inTopT valType
	if d > 0 {
		inTopT = cur.stack[d-1]
	}

	stepTypeInst(fc.fn, instIdx, ci, cur, fc.locVarRef, varRep, nil, fc.specFieldType)
	applyLoopSpecOverrides(lp, instIdx, in, d, inTopT, cur, varRep, candArg)
}

func applyLoopSpecOverrides(
	lp *versionedLoop,
	instIdx int,
	in qjsbc.Inst,
	d int,
	inTopT valType,
	cur *typeState,
	varRep []localRep,
	candArg []bool,
) {
	if applyLoopSpecVarOverrides(lp, instIdx, in, d, inTopT, cur, varRep, candArg) {
		return
	}

	switch in.Op {
	case qjsbc.OpGetArrayEl:
		if _, ok := lp.arrayInsts[instIdx]; ok {
			cur.stack[d-2] = vtNum
		}
	case qjsbc.OpGetArrayEl2:
		if _, ok := lp.arrayInsts[instIdx]; ok {
			cur.stack[d-1] = vtNum
		}
	case qjsbc.OpGetLength:
		if _, ok := lp.arrayInsts[instIdx]; ok {
			cur.stack[d-1] = vtInt32
		}
	case qjsbc.OpToPropkey2:
		if lp.propkeyInst[instIdx] && inTopT.isNonRC() {
			cur.stack[d-1] = vtInt32
		}
	case qjsbc.OpInc, qjsbc.OpDec:
		if inTopT == vtInt32 && !lp.mutBefore[instIdx] {
			cur.stack[d-1] = vtInt32
		}
	case qjsbc.OpPostInc, qjsbc.OpPostDec:
		if inTopT == vtInt32 && !lp.mutBefore[instIdx] {
			cur.stack[d-1] = vtInt32
			cur.stack[d] = vtInt32
		}
	case qjsbc.OpGetField:
		if ref, ok := lp.objInsts[instIdx]; ok {
			if st := lp.objs[ref.objIdx].sites[ref.siteIdx].specType; st != vtBot {
				cur.stack[d-1] = st
			}
		}
	}
}

func applyLoopSpecVarOverrides(
	lp *versionedLoop,
	instIdx int,
	in qjsbc.Inst,
	d int,
	inTopT valType,
	cur *typeState,
	varRep []localRep,
	candArg []bool,
) bool {
	idx := int(in.A)

	switch in.Op {
	case qjsbc.OpGetLoc, qjsbc.OpGetLocCheck:
		if idx >= 0 && idx < len(varRep) {
			if varRep[idx] == repI32 {
				cur.stack[d] = vtInt32
			} else if varRep[idx] == repF64 {
				cur.stack[d] = vtNum
			} else if _, ok := lp.numSourceInst[instIdx]; ok {
				cur.stack[d] = vtNum
			}
		}

		return true
	case qjsbc.OpIncLoc, qjsbc.OpDecLoc:
		if idx >= 0 && idx < len(varRep) && varRep[idx] == repI32 && !lp.mutBefore[instIdx] {
			cur.vars[idx] = vtInt32
		}

		return true
	case qjsbc.OpGetArg:
		if (idx >= 0 && idx < len(candArg) && candArg[idx]) || lp.hasNumSourceInst(instIdx) {
			cur.stack[d] = vtNum
		}

		return true
	case qjsbc.OpSetArg:
		if idx >= 0 && idx < len(candArg) && candArg[idx] {
			cur.stack[d-1] = inTopT
		}

		return true
	case qjsbc.OpGetVarRef:
		if lp.hasNumSourceInst(instIdx) {
			cur.stack[d] = vtNum
		}

		return true
	default:
		return false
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
		_, ok := lp.objInsts[instIdx]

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

	for i := range lp.numSources {
		lp.numSources[i].f64Local = fc.allocLocal(tF64)
	}

	for i := range lp.promoted {
		if lp.promoted[i].isI32 {
			lp.promoted[i].i32Local = fc.allocLocal(tI32)
		} else {
			lp.promoted[i].f64Local = fc.allocLocal(tF64)
		}
	}

	if !lp.specUnbox {
		lp.needRefreshLocal = fc.allocLocal(tI32)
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
		!fc.activeLoop.bodySet[target.id] && len(fc.activeLoop.promoted) > 0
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

	fc.c.loop(tVoid)
	fc.pushFrame(ctrlLoop, lp.header)
	fc.emitStructuredNodeWithin(lp.header, fc.cfg.blocks[lp.header].mergeKids)
	fc.popFrame()
	fc.c.end()

	fc.activeLoop = nil
	fc.activeLoopKind = loopVerNone
	fc.emittingLoopBody = nil

	fc.c.op(opUnreachable)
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
			fc.emitGuardDenseArray(lp, a, bailDepth)
		} else {
			fc.emitGuardTypedArray(lp, a, bailDepth)
		}
	}

	for i := range lp.objs {
		fc.emitGuardHoistedObj(&lp.objs[i], bailDepth)
	}

	if !lp.specUnbox {
		return
	}

	for i := range lp.numSources {
		ns := &lp.numSources[i]
		fc.emitLoadInvSource(ns.src, fc.tmpA)
		fc.emitUnboxNumberToF64OrSlow(fc.tmpA, ns.f64Local, bailDepth)
	}

	for i := range lp.promoted {
		pv := &lp.promoted[i]
		if pv.isArg {
			fc.c.localGet(fc.argLocal[pv.idx])
			fc.c.localSet(fc.tmpA)
			fc.emitUnboxNumberToF64OrSlow(fc.tmpA, pv.f64Local, bailDepth)

			continue
		}

		fc.c.localGet(fc.varLocal[pv.idx])
		fc.c.localSet(fc.tmpA)

		if pv.isI32 {
			fc.c.localGet(fc.tmpA)
			fc.c.u64Const(1 << 32)
			fc.c.op(opI64GeU)
			fc.c.brIf(bailDepth)
			fc.c.localGet(fc.tmpA)
			fc.c.op(opI32WrapI64)
			fc.c.localSet(pv.i32Local)

			continue
		}

		if pv.liveIn {
			fc.emitUnboxNumberToF64OrSlow(fc.tmpA, pv.f64Local, bailDepth)
		} else {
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

func (fc *funcCompiler) emitGuardDenseArray(lp *versionedLoop, a *hoistedArray, bailDepth uint32) {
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

	if a.hasGet || a.hasPut {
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

	// Reject BigInt64 (7), BigUint64 (8), Float16 (9).
	fc.c.localGet(a.kindLocal)
	fc.c.i32Const(7)
	fc.c.op(opI32Sub)
	fc.c.i32Const(3)
	fc.c.op(opI32LtU)
	fc.c.brIf(bailDepth)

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
// specUnbox loop header so any mid-iteration bailout restores exact entry state.
func (fc *funcCompiler) emitLoopHeaderSaves() {
	lp := fc.activeLoop
	if lp == nil || !lp.specUnbox {
		return
	}

	for i := range lp.savedMuts {
		sm := &lp.savedMuts[i]
		fc.c.localGet(fc.mutVarStorageReg(lp, sm))
		fc.c.localSet(sm.saveLocal)
	}
}

func (fc *funcCompiler) emitLoopRestoreSaves() {
	lp := fc.activeLoop
	for i := range lp.savedMuts {
		sm := &lp.savedMuts[i]
		fc.c.localGet(sm.saveLocal)
		fc.c.localSet(fc.mutVarStorageReg(lp, sm))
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
			fc.c.localGet(pv.i32Local)
			fc.c.op(opI64ExtendI32U)
			fc.c.localSet(fc.varLocal[pv.idx])

			continue
		}

		fc.emitBoxNumberF64(pv.f64Local)

		if pv.isArg {
			fc.c.localSet(fc.argLocal[pv.idx])
		} else {
			fc.c.localSet(fc.varLocal[pv.idx])
		}
	}
}

// emitLoopBailout aborts the current specUnbox iteration (before any heap
// mutation), frees any live RC operand-stack temporaries, restores saved
// mutated locals/args, syncs canonical slots, and branches to ctrlLoopBail.
// Borrowed operand slots (plan.skipPush[i]) are written with non-RC JSUndefined
// in emitBlockBody (compile.go), matching emitStackWaterfall's unwind invariant,
// so emitFreeIfRC on those slots is a guaranteed no-op.
func (fc *funcCompiler) emitLoopBailout(unwindDepth int) {
	for s := range unwindDepth {
		if s < len(fc.curInTypes) && fc.curInTypes[s] == vtAny {
			fc.emitFreeIfRC(fc.stackSlot[s])
		}
	}

	fc.emitLoopRestoreSaves()
	fc.emitLoopExitSync()
	fc.c.br(fc.frameDepth(ctrlLoopBail, fc.activeLoop.header))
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
			pv := &lp.promoted[pIdx]
			if pv.isI32 {
				fc.c.localGet(pv.i32Local)
				fc.c.localSet(fc.stackI32[d])
			} else {
				fc.c.localGet(pv.f64Local)
				fc.c.localSet(fc.stackF64[d])
			}

			return true
		}

		if nsIdx, ok := lp.numSourceInst[fc.curInstIdx]; ok {
			fc.c.localGet(lp.numSources[nsIdx].f64Local)
			fc.c.localSet(fc.stackF64[d])

			return true
		}
	case qjsbc.OpPutLoc, qjsbc.OpSetLoc, qjsbc.OpPutLocCheck:
		if pIdx, ok := lp.promotedLocMap[idx]; ok {
			pv := &lp.promoted[pIdx]
			if pv.isI32 {
				fc.c.localGet(fc.stackI32[d-1])
				fc.c.localSet(pv.i32Local)
			} else {
				fc.emitPushStackF64(d-1, fc.inType(d-1))
				fc.c.localSet(pv.f64Local)
			}

			return true
		}
	case qjsbc.OpIncLoc, qjsbc.OpDecLoc:
		if pIdx, ok := lp.promotedLocMap[idx]; ok {
			pv := &lp.promoted[pIdx]
			if pv.isI32 {
				fc.emitLoopSpecI32Step(pv.i32Local, pv.i32Local, in.Op == qjsbc.OpIncLoc, ci.depth)

				return true
			}

			fc.c.localGet(pv.f64Local)

			if in.Op == qjsbc.OpIncLoc {
				fc.c.f64Const(1.0)
			} else {
				fc.c.f64Const(-1.0)
			}

			fc.c.op(opF64Add)
			fc.c.localSet(pv.f64Local)

			return true
		}
	case qjsbc.OpAddLoc:
		if pIdx, ok := lp.promotedLocMap[idx]; ok {
			fc.c.localGet(lp.promoted[pIdx].f64Local)
			fc.emitPushStackF64(d-1, fc.inType(d-1))
			fc.c.op(opF64Add)
			fc.c.localSet(lp.promoted[pIdx].f64Local)

			return true
		}
	}

	return false
}

func (fc *funcCompiler) emitLoopVerArgOrOpInst(lp *versionedLoop, ci *cfgInst) bool {
	in := ci.inst
	idx := int(in.A)
	d := ci.depth

	switch in.Op {
	case qjsbc.OpInc, qjsbc.OpDec:
		if fc.inType(d-1) == vtInt32 && fc.outType(d-1) == vtInt32 {
			fc.emitLoopSpecI32Step(fc.stackI32[d-1], fc.stackI32[d-1], in.Op == qjsbc.OpInc, ci.depth)

			return true
		}
	case qjsbc.OpPostInc, qjsbc.OpPostDec:
		if fc.inType(d-1) == vtInt32 && fc.outType(d-1) == vtInt32 && fc.outType(d) == vtInt32 {
			fc.emitLoopSpecI32Step(fc.stackI32[d-1], fc.stackI32[d], in.Op == qjsbc.OpPostInc, ci.depth)

			return true
		}
	case qjsbc.OpToPropkey2:
		if lp.propkeyInst[fc.curInstIdx] && fc.outType(d-1) == vtInt32 {
			fc.emitLoopSpecToPropkey2(ci)

			return true
		}
	case qjsbc.OpGetArg:
		if pIdx, ok := lp.promotedArgMap[idx]; ok {
			fc.c.localGet(lp.promoted[pIdx].f64Local)
			fc.c.localSet(fc.stackF64[d])

			return true
		}

		if nsIdx, ok := lp.numSourceInst[fc.curInstIdx]; ok {
			fc.c.localGet(lp.numSources[nsIdx].f64Local)
			fc.c.localSet(fc.stackF64[d])

			return true
		}
	case qjsbc.OpPutArg, qjsbc.OpSetArg:
		if pIdx, ok := lp.promotedArgMap[idx]; ok {
			fc.emitPushStackF64(d-1, fc.inType(d-1))
			fc.c.localSet(lp.promoted[pIdx].f64Local)

			return true
		}
	case qjsbc.OpGetVarRef:
		if nsIdx, ok := lp.numSourceInst[fc.curInstIdx]; ok {
			fc.c.localGet(lp.numSources[nsIdx].f64Local)
			fc.c.localSet(fc.stackF64[d])

			return true
		}
	}

	return false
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
// bailout inside a specUnbox fast loop.
func (fc *funcCompiler) emitLoopSpecI32Step(src, dst uint32, isInc bool, unwindDepth int) {
	bound := int32(0x7fffffff)
	delta := int32(1)

	if !isInc {
		bound = -0x80000000
		delta = -1
	}

	fc.c.localGet(src)
	fc.c.i32Const(bound)
	fc.c.op(opI32Eq)
	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.emitLoopBailout(unwindDepth)
	fc.popFrame()
	fc.c.end()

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

	fc.mod.needMemory = true
	fc.c.block(tVoid) // $done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.block(tVoid) // $bail
	fc.pushFrame(ctrlBlock, -1)

	fc.emitLoopExtractKeyI32(keyIdx, keyT, borrowedKey, fc.activeBinBorrow.regB, 0)

	// Bounds check against cached count.
	fc.c.localGet(fc.tmpI0)
	fc.c.localGet(a.cntLocal)
	fc.c.op(opI32GeU)
	fc.c.brIf(0) // -> $bail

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

	if keepObj {
		fc.c.localGet(fc.tmpF0)
		fc.c.localSet(fc.stackF64[keyIdx])
	} else {
		if !borrowed {
			fc.emitFreeKnownObj(fc.stackSlot[objIdx], a.objPtrLocal)
		}

		fc.c.localGet(fc.tmpF0)
		fc.c.localSet(fc.stackF64[objIdx])
	}

	fc.c.br(1) // -> $done
	fc.popFrame()
	fc.c.end() // $bail

	fc.emitLoopBailout(ci.depth)

	fc.popFrame()
	fc.c.end() // $done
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

	fc.mod.needMemory = true
	fc.c.block(tVoid) // $done
	fc.pushFrame(ctrlBlock, -1)
	fc.c.block(tVoid) // $bail
	fc.pushFrame(ctrlBlock, -1)

	fc.emitLoopExtractKeyI32(keyIdx, keyT, borrowedKey, fc.activeBinBorrow.regB, 0)

	fc.c.localGet(fc.tmpI0)
	fc.c.localGet(a.cntLocal)
	fc.c.op(opI32GeU)
	fc.c.brIf(0) // -> $bail (BEFORE any heap write!)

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
