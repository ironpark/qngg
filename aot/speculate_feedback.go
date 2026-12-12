package aot

import (
	"encoding/binary"
	"sync"

	"github.com/ironpark/qngg/aot/internal/baseline"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
)

type specReadCtx struct {
	m                 *specManager
	ctxPtr            uint32
	rtPtr             uint32
	callerOwner       specOwner
	rootScript        *specScript
	rootBC            uint32
	curEpoch          uint32
	globalObjPtr      uint32
	globalVarObjPtr   uint32
	collectCompanions bool
	o2Only            bool
	syncMode          bool
	companions        []specDirectCompanion
	directCallees     []directCalleeRef
	seenCompanionBC   map[uint32]bool
	external          map[uint32]baseline.FastTarget
}

func (rc *specReadCtx) recordDirectCompanion(res resolvedCallee) {
	markDirectTarget(res, rc.rootBC)

	if !rc.collectCompanions || res.calleeBC == 0 || res.calleeBC == rc.rootBC {
		return
	}

	if rc.seenCompanionBC[res.calleeBC] {
		return
	}

	if rc.seenCompanionBC == nil {
		rc.seenCompanionBC = make(map[uint32]bool)
	}

	rc.seenCompanionBC[res.calleeBC] = true
	// A caller may be compiled while the target is still queued, or after
	// its first installation. Never copy the live slot into generated code.
	if e := res.calleeEntry; rc.o2Only && !rc.syncMode && e.o2.fast != 0 &&
		(e.o2.fastUsed || e.state == specQueued || e.o2.readyFast != 0) {
		if rc.external == nil {
			rc.external = make(map[uint32]baseline.FastTarget)
		}

		rc.external[res.calleeBC] = baseline.FastTarget{Cell: e.o2.fast, Args: res.calleeFn.ArgCount}
	}

	rc.directCallees = append(rc.directCallees, directCalleeRef{
		bcPtr: res.calleeBC,
		entry: res.calleeEntry,
	})

	subCtx := *rc
	subCtx.collectCompanions = false
	subCtx.companions = nil
	subCtx.directCallees = nil
	subCtx.seenCompanionBC = nil

	compFB, compChecks := subCtx.extractFeedbackForShape(
		res.calleeBC, res.calleeEntry, 0, make(map[uint32]bool), 0,
	)

	hasExternalDirect := false

	if compFB != nil {
		for callIdx, dt := range compFB.DirectCalls {
			if dt.CalleeBC != res.calleeBC {
				hasExternalDirect = true

				delete(compFB.DirectCalls, callIdx)
			}
		}

		if len(compFB.PolyDirectCalls) > 0 {
			hasExternalDirect = true

			clear(compFB.PolyDirectCalls)
		}
	}

	// In async mode, do not attach a stripped CompanionOnly fallback for a
	// callee that has its own external direct calls (e.g. Richards task.run
	// calling scheduler.release/queue): either proactive promotion brings it
	// into the batch as a full first-class member, or it already has its own
	// Tier 1.5 slot with full intra-batch direct calls.
	if !rc.syncMode && hasExternalDirect {
		return
	}

	// A companion has no O2 deopt entry. Keep its fast calling convention,
	// but compile a generic body without Tier 1.5 feedback or dependencies.
	if rc.o2Only {
		compFB, compChecks = nil, nil
	}

	hasIntr := compFB != nil && (len(compFB.Intrinsics) > 0 || len(compFB.Inlines) > 0)

	rc.companions = append(rc.companions, specDirectCompanion{
		bcPtr:     res.calleeBC,
		tier1Slot: res.calleeEntry.tier1Slot,
		fn:        res.calleeFn,
		opt:       res.calleeEntry.opt,
		fb:        compFB,
		checks:    compChecks,
		hasIntr:   hasIntr,
	})
}

type rawICEntry struct {
	shapeID    uint32
	slotOffset uint32
	protoEpoch uint32
	holderPtr  uint32
}

func readMonoICEntry(icBytes []byte, icIdx int) (rawICEntry, bool) {
	off := icIdx * int(rtabi.PropICSize)
	if off < 0 || off+int(rtabi.PropICSize) > len(icBytes) {
		return rawICEntry{}, false
	}

	e0 := rawICEntry{
		shapeID:    binary.LittleEndian.Uint32(icBytes[off:]),
		slotOffset: binary.LittleEndian.Uint32(icBytes[off+4:]),
		protoEpoch: binary.LittleEndian.Uint32(icBytes[off+8:]),
		holderPtr:  binary.LittleEndian.Uint32(icBytes[off+12:]),
	}
	e1Shape := binary.LittleEndian.Uint32(icBytes[off+16:])

	if e0.shapeID == 0 || e0.shapeID == 0xFFFFFFFF || e1Shape != 0 {
		return rawICEntry{}, false
	}

	return e0, true
}

// readLiveICEntry returns the (possibly polymorphic) IC way at icIdx whose
// shape_id equals liveShape, the current shape of the IC's single receiver.
func readLiveICEntry(icBytes []byte, icIdx int, liveShape uint32) (rawICEntry, bool) {
	if liveShape == 0 || liveShape == 0xFFFFFFFF {
		return rawICEntry{}, false
	}

	entries, ok := readPolyICEntries(icBytes, icIdx)
	if !ok {
		return rawICEntry{}, false
	}

	for _, e := range entries {
		if e.shapeID == liveShape {
			return e, true
		}
	}

	return rawICEntry{}, false
}

func (rc *specReadCtx) recordSiteFeedback(
	fb *baseline.SpecFeedback,
	icBytes []byte,
	site baseline.FuncSite,
	e0 rawICEntry,
	depth int,
	visiting map[uint32]bool,
) []liveTargetCheck {
	switch site.Kind {
	case rtabi.SiteGetField:
		if e0.shapeID != rtabi.StringICShapeID {
			if e0.holderPtr == 0 {
				fb.Fields[site.ICIndex] = baseline.SpecFieldFeedback{
					ShapeID:    e0.shapeID,
					SlotOffset: e0.slotOffset,
					ValHint:    uint8(e0.protoEpoch),
				}
			} else if e0.protoEpoch == rc.curEpoch {
				fb.Fields[site.ICIndex] = baseline.SpecFieldFeedback{
					ShapeID:    e0.shapeID,
					SlotOffset: e0.slotOffset,
					ProtoEpoch: e0.protoEpoch,
					HolderPtr:  e0.holderPtr,
				}
			}
		}

		if site.CallInstIdx >= 0 && len(site.ChainICs) >= 2 && depth < 2 {
			if fnVal, chain, ok := rc.walkGlobalChain(icBytes, site.ChainICs); ok {
				if res, ok := rc.resolveCalleeFunc(fnVal, liveTargetCheck{
					kind:  checkGlobalChain,
					chain: chain,
				}); ok {
					return rc.attachResolvedCall(fb, baseline.InlineDirectFunc, site, e0, res, depth, visiting)
				}
			}
		}

	case rtabi.SitePutField:
		if e0.holderPtr == 0 {
			fb.Fields[site.ICIndex] = baseline.SpecFieldFeedback{
				ShapeID:    e0.shapeID,
				SlotOffset: e0.slotOffset,
			}
		}

	case rtabi.SiteGetVar:
		fb.Fields[site.ICIndex] = baseline.SpecFieldFeedback{
			ShapeID:    e0.shapeID,
			SlotOffset: e0.slotOffset,
			ProtoEpoch: e0.protoEpoch,
			HolderPtr:  e0.holderPtr,
		}

		if site.CallInstIdx >= 0 {
			if depth <= 2 {
				return rc.recordGlobalCallSite(fb, site, e0, depth, visiting)
			}
		} else {
			rc.recordGlobalConst(fb, site.ICIndex, e0)
		}

	case rtabi.SiteGetLength:
		recordOwnLength(fb, site.ICIndex, e0)

	case rtabi.SiteInstanceof:
		if e0.holderPtr == 0 && e0.protoEpoch == rc.curEpoch {
			fb.Fields[site.ICIndex] = baseline.SpecFieldFeedback{
				ShapeID:    e0.shapeID,
				SlotOffset: e0.slotOffset,
				ProtoEpoch: e0.protoEpoch,
			}
		}
	}

	return nil
}

// recordOwnLength records a get_length site whose IC saw an object with an
// own `length` data property. Arrays and strings take get_length's inline
// fast paths and do not reach the IC.
func recordOwnLength(fb *baseline.SpecFeedback, icIndex int, e0 rawICEntry) {
	if e0.holderPtr != 0 || e0.shapeID == rtabi.StringICShapeID {
		return
	}

	if fb.LengthFields == nil {
		fb.LengthFields = make(map[int]baseline.SpecFieldFeedback)
	}

	fb.LengthFields[icIndex] = baseline.SpecFieldFeedback{
		ShapeID:    e0.shapeID,
		SlotOffset: e0.slotOffset,
	}
}

type resolvedCallee struct {
	fnVal          uint64
	calleeBC       uint32
	calleeEntry    *specEntry
	calleeFn       *qjsbc.Func
	globalObjShape uint32
	check          liveTargetCheck
}

func (rc *specReadCtx) recordGlobalCallSite(
	fb *baseline.SpecFeedback,
	site baseline.FuncSite,
	e0 rawICEntry,
	depth int,
	visiting map[uint32]bool,
) []liveTargetCheck {
	gvShape, ok := rc.readObjShapeID(rc.globalVarObjPtr)
	if !ok || gvShape != e0.shapeID {
		return nil
	}

	targetObj := rc.globalVarObjPtr
	globalObjShape := uint32(0)

	if e0.holderPtr == 0 {
		gShape, ok := rc.readObjShapeID(rc.globalObjPtr)
		if !ok || gShape != e0.protoEpoch {
			return nil
		}

		targetObj = rc.globalObjPtr
		globalObjShape = gShape
	}

	fnVal, ok := rc.readObjPropValue(targetObj, e0.slotOffset)
	if !ok {
		return nil
	}

	if intrKind, cfuncSig, ok := rc.matchBuiltinIntrinsic(fnVal, depth); ok && intrKind.IsMath() {
		fb.Intrinsics[site.CallInstIdx] = baseline.SpecIntrinsicTarget{
			Kind:           intrKind,
			CallInstIdx:    site.CallInstIdx,
			LookupInstIdx:  site.InstIdx,
			LookupKind:     baseline.InlineGlobalFunc,
			ShapeID:        e0.shapeID,
			SlotOffset:     e0.slotOffset,
			ProtoEpoch:     rc.curEpoch,
			HolderPtr:      e0.holderPtr,
			GlobalObjShape: globalObjShape,
			ExpectedFunc:   fnVal,
			ExpectedCFunc:  cfuncSig,
		}

		return []liveTargetCheck{{
			kind:           checkGlobalFunc,
			holderPtr:      e0.holderPtr,
			slotOffset:     e0.slotOffset,
			shapeID:        e0.shapeID,
			globalObjShape: globalObjShape,
			expectedFunc:   fnVal,
			expectedCFunc:  cfuncSig,
			isIntrinsic:    true,
		}}
	}

	if depth >= 2 {
		return nil
	}

	res, ok := rc.resolveCalleeFunc(fnVal, liveTargetCheck{
		kind:           checkGlobalFunc,
		holderPtr:      e0.holderPtr,
		slotOffset:     e0.slotOffset,
		shapeID:        e0.shapeID,
		globalObjShape: globalObjShape,
	})
	if !ok {
		return nil
	}

	res.globalObjShape = globalObjShape

	return rc.attachResolvedCall(fb, baseline.InlineGlobalFunc, site, e0, res, depth, visiting)
}

func (rc *specReadCtx) resolveCalleeFunc(fnVal uint64, baseCheck liveTargetCheck) (resolvedCallee, bool) {
	if fnVal < rtabi.ObjectTagThreshold {
		return resolvedCallee{}, false
	}

	fnObj := uint32(fnVal)

	classID, ok := rc.m.readU16(fnObj + rc.m.abi.OffObjClassID)
	if !ok || uint32(classID) != rc.m.abi.ClassBytecodeFunction {
		return resolvedCallee{}, false
	}

	calleeBC, ok := rc.m.readU32(fnObj + rc.m.abi.OffObjFuncBytecode)
	if !ok || calleeBC == 0 {
		return resolvedCallee{}, false
	}

	calleeSlot, ok := rc.m.readU32(calleeBC + rc.m.abi.OffFuncBCAOTSlot)
	if !ok || calleeSlot == 0 {
		return resolvedCallee{}, false
	}

	calleeEntry := rc.m.bySlot[calleeSlot]
	if calleeEntry == nil || calleeEntry.owner.isClosed() {
		return resolvedCallee{}, false
	}

	calleeFn := calleeEntry.fn()
	if calleeFn == nil {
		return resolvedCallee{}, false
	}

	baseCheck.expectedFunc = fnVal
	baseCheck.calleeBC = calleeBC
	baseCheck.calleeEntry = calleeEntry

	return resolvedCallee{
		fnVal:       fnVal,
		calleeBC:    calleeBC,
		calleeEntry: calleeEntry,
		calleeFn:    calleeFn,
		check:       baseCheck,
	}, true
}

func (rc *specReadCtx) attachResolvedCall(
	fb *baseline.SpecFeedback,
	kind baseline.SpecInlineKind,
	site baseline.FuncSite,
	e0 rawICEntry,
	res resolvedCallee,
	depth int,
	visiting map[uint32]bool,
) []liveTargetCheck {
	var checks []liveTargetCheck

	addedCheck := false

	// Record candidate for guarded small-method inlining (acyclic only).
	if !visiting[res.calleeBC] && baseline.IsInlineEligible(res.calleeFn) {
		calleeFB, nestedChecks := rc.extractFeedbackForShape(res.calleeBC, res.calleeEntry, depth+1, visiting, 0)
		fb.Inlines[site.CallInstIdx] = []baseline.SpecInlineTarget{{
			Kind:           kind,
			CallInstIdx:    site.CallInstIdx,
			LookupInstIdx:  site.InstIdx,
			ShapeID:        e0.shapeID,
			SlotOffset:     e0.slotOffset,
			ProtoEpoch:     rc.curEpoch,
			HolderPtr:      e0.holderPtr,
			GlobalObjShape: res.globalObjShape,
			ExpectedFunc:   res.fnVal,
			CalleeBC:       res.calleeBC,
			Callee:         res.calleeFn,
			CalleeFeedback: calleeFB,
		}}
		checks = append(checks, res.check)
		checks = append(checks, nestedChecks...)
		addedCheck = true
	}

	// At top level (depth == 0), also record as an intra-batch direct Wasm
	// `call` candidate (including self-recursion and callees rejected by the
	// inliner) when the callee belongs to the same owner, has no captured
	// var_refs, and lives in the same realm.
	if depth == 0 && rc.canDirectCall(res) {
		fb.DirectCalls[site.CallInstIdx] = baseline.SpecDirectCallTarget{
			CallInstIdx:  site.CallInstIdx,
			ExpectedFunc: res.fnVal,
			CalleeBC:     res.calleeBC,
			Tier1Slot:    res.calleeEntry.tier1Slot,
			ProtoEpoch:   rc.curEpoch,
		}
		rc.recordDirectCompanion(res)

		if !addedCheck {
			checks = append(checks, res.check)
		}
	}

	return checks
}

func (rc *specReadCtx) canDirectCall(res resolvedCallee) bool {
	return rc.callerOwner != nil &&
		res.calleeEntry.owner == rc.callerOwner &&
		res.calleeEntry.tier1Slot != 0 &&
		res.calleeFn.VarRefCount == 0 &&
		rc.calleeInRealm(res.calleeBC)
}

func (rc *specReadCtx) calleeInRealm(calleeBC uint32) bool {
	if rc.m.abi.OffFuncBCRealm == 0 {
		return false
	}

	realm, ok := rc.m.readU32(calleeBC + rc.m.abi.OffFuncBCRealm)

	return ok && realm == rc.ctxPtr
}

func (rc *specReadCtx) walkGlobalChain(icBytes []byte, chainICs []int) (uint64, []rawICEntry, bool) {
	gvIC, ok := readMonoICEntry(icBytes, chainICs[0])
	if !ok {
		return 0, nil, false
	}

	chain := make([]rawICEntry, 0, len(chainICs))
	chain = append(chain, gvIC)

	gvShape, ok := rc.readObjShapeID(rc.globalVarObjPtr)
	if !ok || gvShape != gvIC.shapeID {
		return 0, nil, false
	}

	rootObj := rc.globalVarObjPtr
	if gvIC.holderPtr == 0 {
		gShape, ok := rc.readObjShapeID(rc.globalObjPtr)
		if !ok || gShape != gvIC.protoEpoch {
			return 0, nil, false
		}

		rootObj = rc.globalObjPtr
	}

	curVal, ok := rc.readObjPropValue(rootObj, gvIC.slotOffset)
	if !ok {
		return 0, nil, false
	}

	for _, icIdx := range chainICs[1:] {
		if curVal < rtabi.ObjectTagThreshold {
			return 0, nil, false
		}

		objPtr := uint32(curVal)

		sid, ok := rc.readObjShapeID(objPtr)
		if !ok {
			return 0, nil, false
		}

		// Each step's receiver is one fixed object (a namespace such as Math
		// or Flog.RayTracer), so only the IC way matching its live shape
		// matters. A stale way recorded before the object changed shape (as
		// Octane's base.js does by replacing Math.random) is ignored.
		stepIC, ok := readLiveICEntry(icBytes, icIdx, sid)
		if !ok {
			return 0, nil, false
		}

		chain = append(chain, stepIC)

		holder := objPtr

		if stepIC.holderPtr != 0 {
			if stepIC.protoEpoch != rc.curEpoch {
				return 0, nil, false
			}

			holder = stepIC.holderPtr
		}

		curVal, ok = rc.readObjPropValue(holder, stepIC.slotOffset)
		if !ok {
			return 0, nil, false
		}
	}

	return curVal, chain, true
}

const (
	maxPolyInlineWays = 4

	jsAtomPrototype uint32 = 63 // QuickJS predefined JS_ATOM_prototype
	jsAtomApply     uint32 = 98 // QuickJS predefined JS_ATOM_apply

	jsPropWritable uint8 = 1 << 1 // JS_PROP_WRITABLE
	jsPropTMask    uint8 = 3 << 4 // JS_PROP_TMASK
	jsPropNormal   uint8 = 0 << 4 // JS_PROP_NORMAL

	jsCFuncGenericMagic uint8 = 1 // JS_CFUNC_generic_magic

	maxShapeWalkProps  = 4096
	maxProtoChainDepth = 32
)

var (
	applyFuncPtrMu    sync.Mutex
	applyFuncPtrByABI = map[uint64]uint32{}
)

// readPolyICEntries reads all 1..4 valid (non-zero, non-megamorphic) entries
// from a 4-way QJSAOTPropIC slot, deduplicated by shape_id.
func readPolyICEntries(icBytes []byte, icIdx int) ([]rawICEntry, bool) {
	off := icIdx * int(rtabi.PropICSize)
	if off < 0 || off+int(rtabi.PropICSize) > len(icBytes) {
		return nil, false
	}

	var entries [maxPolyInlineWays]rawICEntry

	n := 0

	for w := range maxPolyInlineWays {
		eOff := off + w*16
		sid := binary.LittleEndian.Uint32(icBytes[eOff:])

		if sid == 0 {
			break
		}

		if sid == 0xFFFFFFFF {
			return nil, false
		}

		dup := false

		for j := range n {
			if entries[j].shapeID == sid {
				dup = true

				break
			}
		}

		if dup {
			continue
		}

		entries[n] = rawICEntry{
			shapeID:    sid,
			slotOffset: binary.LittleEndian.Uint32(icBytes[eOff+4:]),
			protoEpoch: binary.LittleEndian.Uint32(icBytes[eOff+8:]),
			holderPtr:  binary.LittleEndian.Uint32(icBytes[eOff+12:]),
		}
		n++
	}

	if n == 0 {
		return nil, false
	}

	out := make([]rawICEntry, n)
	copy(out, entries[:n])

	return out, true
}

// readFieldICEntry returns the monomorphic IC entry when the site has 1 way,
// or the entry matching receiverShapeID when specializing an inlined callee
// whose own `this.prop` IC is 2-4 way polymorphic across subclasses.
func readFieldICEntry(icBytes []byte, icIdx int, receiverShapeID uint32) (rawICEntry, bool) {
	entries, ok := readPolyICEntries(icBytes, icIdx)
	if !ok {
		return rawICEntry{}, false
	}

	if len(entries) == 1 {
		return entries[0], true
	}

	if receiverShapeID != 0 {
		for _, e := range entries {
			if e.shapeID == receiverShapeID {
				return e, true
			}
		}
	}

	return rawICEntry{}, false
}

// recordSiteFeedbackPoly handles all IC sites for extractFeedbackForShape,
// supporting 1..4-way polymorphic method inlining for SiteGetField2,
// intra-batch direct call candidates, and receiver-shape specialization for
// polymorphic fields inside inherited methods.
func (rc *specReadCtx) recordSiteFeedbackPoly(
	fb *baseline.SpecFeedback,
	icBytes []byte,
	site baseline.FuncSite,
	depth int,
	visiting map[uint32]bool,
	receiverShapeID uint32,
) []liveTargetCheck {
	switch site.Kind {
	case rtabi.SiteGetField2:
		return rc.recordGetField2Poly(fb, icBytes, site, depth, visiting, receiverShapeID)
	case rtabi.SiteCall:
		return rc.recordStandaloneCallSitePoly(fb, icBytes, site, depth, visiting)
	}

	e0, ok := readFieldICEntry(icBytes, site.ICIndex, receiverShapeID)
	if !ok {
		if site.Kind == rtabi.SiteGetField && depth > 0 {
			if entries, ok := readPolyICEntries(icBytes, site.ICIndex); ok {
				recordPolyOwnFields(fb, site.ICIndex, entries)
			}
		}

		return nil
	}

	return rc.recordSiteFeedback(fb, icBytes, site, e0, depth, visiting)
}

// recordPolyOwnFields records a field load whose IC saw several receiver
// shapes when every one holds the property as an own data property, for
// inlined bodies to dispatch on the shape (esprima's Parser.match reads
// the type of tokens of several shapes).
func recordPolyOwnFields(fb *baseline.SpecFeedback, icIndex int, entries []rawICEntry) {
	if len(entries) < 2 {
		return
	}

	arms := make([]baseline.SpecFieldFeedback, 0, len(entries))

	for _, e := range entries {
		if e.holderPtr != 0 || e.shapeID == 0 || e.shapeID >= rtabi.StringICShapeID {
			return
		}

		arms = append(arms, baseline.SpecFieldFeedback{ShapeID: e.shapeID, SlotOffset: e.slotOffset})
	}

	if fb.PolyFields == nil {
		fb.PolyFields = make(map[int][]baseline.SpecFieldFeedback)
	}

	fb.PolyFields[icIndex] = arms
}

func (rc *specReadCtx) recordGetField2Poly(
	fb *baseline.SpecFeedback,
	icBytes []byte,
	site baseline.FuncSite,
	depth int,
	visiting map[uint32]bool,
	receiverShapeID uint32,
) []liveTargetCheck {
	entries, ok := readPolyICEntries(icBytes, site.ICIndex)
	if !ok {
		return nil
	}

	rc.recordGetField2Field(fb, site.ICIndex, entries, receiverShapeID)

	if site.CallInstIdx < 0 {
		return nil
	}

	if intrChecks, matched := rc.tryRecordGetField2Intrinsic(fb, icBytes, site, entries, depth); matched {
		return intrChecks
	}

	if depth >= 2 {
		return nil
	}

	var (
		targets        []baseline.SpecInlineTarget
		checks         []liveTargetCheck
		directArms     []baseline.SpecDirectCallTarget
		seenDirectFunc map[uint64]bool
	)

	for _, e := range entries {
		if e.shapeID == rtabi.StringICShapeID {
			continue
		}

		kind, res, ok := rc.resolvePolyArmCallee(icBytes, site, e, len(entries))
		if !ok {
			continue
		}

		armCheckAdded := false

		if !visiting[res.calleeBC] && baseline.IsInlineEligible(res.calleeFn) {
			target, armChecks := rc.buildInlineArm(kind, site, e, res, depth, visiting)
			targets = append(targets, target)
			checks = append(checks, armChecks...)
			armCheckAdded = true
		}

		if depth == 0 {
			rc.recordPolyDirectArm(site.CallInstIdx, len(entries), res, armCheckAdded, &directArms, &seenDirectFunc, &checks)
		}
	}

	if len(targets) > 0 {
		prioritizeReceiverArm(targets, receiverShapeID)
		fb.Inlines[site.CallInstIdx] = targets
	}

	assignDirectCallTargets(fb, site.CallInstIdx, directArms)

	return checks
}

func (rc *specReadCtx) recordStandaloneCallSitePoly(
	fb *baseline.SpecFeedback,
	icBytes []byte,
	site baseline.FuncSite,
	depth int,
	visiting map[uint32]bool,
) []liveTargetCheck {
	if site.CallInstIdx < 0 || depth >= 2 {
		return nil
	}

	entries, ok := readPolyICEntries(icBytes, site.ICIndex)
	if !ok {
		return nil
	}

	var (
		targets        []baseline.SpecInlineTarget
		checks         []liveTargetCheck
		directArms     []baseline.SpecDirectCallTarget
		seenDirectFunc map[uint64]bool
	)

	for _, e := range entries {
		if e.protoEpoch != rc.curEpoch || e.slotOffset == 0 {
			continue
		}

		fnVal := rtabi.ObjectTagThreshold | uint64(e.shapeID)

		res, ok := rc.resolveCalleeFunc(fnVal, liveTargetCheck{kind: checkDirectCall})
		if !ok || res.calleeBC != e.slotOffset {
			continue
		}

		armCheckAdded := false

		if !visiting[res.calleeBC] && baseline.IsInlineEligible(res.calleeFn) {
			calleeFB, nestedChecks := rc.extractFeedbackForShape(res.calleeBC, res.calleeEntry, depth+1, visiting, 0)
			targets = append(targets, baseline.SpecInlineTarget{
				Kind:           baseline.InlineDirectFunc,
				CallInstIdx:    site.CallInstIdx,
				LookupInstIdx:  -1,
				ProtoEpoch:     rc.curEpoch,
				ExpectedFunc:   res.fnVal,
				CalleeBC:       res.calleeBC,
				Callee:         res.calleeFn,
				CalleeFeedback: calleeFB,
			})
			checks = append(checks, res.check)
			checks = append(checks, nestedChecks...)
			armCheckAdded = true
		}

		if depth == 0 {
			rc.recordPolyDirectArm(site.CallInstIdx, len(entries), res, armCheckAdded, &directArms, &seenDirectFunc, &checks)
		}
	}

	if len(targets) > 0 {
		fb.Inlines[site.CallInstIdx] = targets
	}

	assignDirectCallTargets(fb, site.CallInstIdx, directArms)

	return checks
}

func (rc *specReadCtx) recordPolyDirectArm(
	callInstIdx, capHint int,
	res resolvedCallee,
	armCheckAdded bool,
	directArms *[]baseline.SpecDirectCallTarget,
	seenDirectFunc *map[uint64]bool,
	checks *[]liveTargetCheck,
) {
	if !rc.canDirectCall(res) || len(*directArms) >= maxPolyInlineWays {
		return
	}

	if *seenDirectFunc == nil {
		*seenDirectFunc = make(map[uint64]bool, capHint)
	}

	if (*seenDirectFunc)[res.fnVal] {
		return
	}

	(*seenDirectFunc)[res.fnVal] = true
	*directArms = append(*directArms, baseline.SpecDirectCallTarget{
		CallInstIdx:  callInstIdx,
		ExpectedFunc: res.fnVal,
		CalleeBC:     res.calleeBC,
		Tier1Slot:    res.calleeEntry.tier1Slot,
		ProtoEpoch:   rc.curEpoch,
	})
	rc.recordDirectCompanion(res)

	if !armCheckAdded {
		*checks = append(*checks, res.check)
	}
}

func assignDirectCallTargets(
	fb *baseline.SpecFeedback,
	callInstIdx int,
	directArms []baseline.SpecDirectCallTarget,
) {
	if len(directArms) == 1 {
		fb.DirectCalls[callInstIdx] = directArms[0]
	} else if len(directArms) >= 2 {
		fb.PolyDirectCalls[callInstIdx] = directArms
	}
}

func (rc *specReadCtx) recordGetField2Field(
	fb *baseline.SpecFeedback,
	icIndex int,
	entries []rawICEntry,
	receiverShapeID uint32,
) {
	eField, match := selectFieldEntry(entries, receiverShapeID)
	if !match {
		recordPolyOwnFields(fb, icIndex, entries)

		return
	}

	if eField.shapeID == rtabi.StringICShapeID {
		return
	}

	if eField.holderPtr == 0 {
		fb.Fields[icIndex] = baseline.SpecFieldFeedback{
			ShapeID:    eField.shapeID,
			SlotOffset: eField.slotOffset,
		}
	} else if eField.protoEpoch == rc.curEpoch {
		fb.Fields[icIndex] = baseline.SpecFieldFeedback{
			ShapeID:    eField.shapeID,
			SlotOffset: eField.slotOffset,
			ProtoEpoch: eField.protoEpoch,
			HolderPtr:  eField.holderPtr,
		}
	}
}

func (rc *specReadCtx) buildInlineArm(
	kind baseline.SpecInlineKind,
	site baseline.FuncSite,
	e rawICEntry,
	res resolvedCallee,
	depth int,
	visiting map[uint32]bool,
) (baseline.SpecInlineTarget, []liveTargetCheck) {
	calleeFB, nestedChecks := rc.extractFeedbackForShape(
		res.calleeBC, res.calleeEntry, depth+1, visiting, e.shapeID,
	)

	target := baseline.SpecInlineTarget{
		Kind:           kind,
		CallInstIdx:    site.CallInstIdx,
		LookupInstIdx:  site.InstIdx,
		ShapeID:        e.shapeID,
		SlotOffset:     e.slotOffset,
		ProtoEpoch:     rc.curEpoch,
		HolderPtr:      e.holderPtr,
		ExpectedFunc:   res.fnVal,
		CalleeBC:       res.calleeBC,
		Callee:         res.calleeFn,
		CalleeFeedback: calleeFB,
	}

	armChecks := make([]liveTargetCheck, 0, 1+len(nestedChecks))
	armChecks = append(armChecks, res.check)
	armChecks = append(armChecks, nestedChecks...)

	return target, armChecks
}

func prioritizeReceiverArm(targets []baseline.SpecInlineTarget, receiverShapeID uint32) {
	if receiverShapeID == 0 || len(targets) <= 1 {
		return
	}

	for i := 1; i < len(targets); i++ {
		if targets[i].ShapeID == receiverShapeID {
			targets[0], targets[i] = targets[i], targets[0]

			return
		}
	}
}

func selectFieldEntry(entries []rawICEntry, receiverShapeID uint32) (rawICEntry, bool) {
	if len(entries) == 1 {
		return entries[0], true
	}

	if receiverShapeID != 0 {
		for _, e := range entries {
			if e.shapeID == receiverShapeID {
				return e, true
			}
		}
	}

	return rawICEntry{}, false
}

func (rc *specReadCtx) matchBuiltinIntrinsic(fnVal uint64, depth int) (baseline.SpecIntrinsicKind, uint64, bool) {
	if fnVal < rtabi.ObjectTagThreshold {
		return baseline.IntrinsicNone, 0, false
	}

	kind, ok := rc.m.builtins[fnVal]
	if !ok || kind == baseline.IntrinsicNone {
		return rc.matchCFuncF64Intrinsic(fnVal)
	}

	if kind == baseline.IntrinsicFuncCall && depth > 0 {
		return baseline.IntrinsicNone, 0, false
	}

	sig, ok := rc.readCFuncSig(uint32(fnVal))
	if !ok {
		return baseline.IntrinsicNone, 0, false
	}

	return kind, sig, true
}

// matchCFuncF64Intrinsic recognizes any C function of cproto JS_CFUNC_f_f or
// JS_CFUNC_f_f_f (Math.pow, Math.atan2, Math.sin, Math.exp, ...). Such a call
// with numeric arguments is exactly js_number(c_function(d1[, d2])) in
// js_call_c_function, so compiled code calls the very same C function through
// __indirect_function_table once the callee identity and its whole u.cfunc
// signature (c_function included) are guarded, which keeps results
// bit-identical and makes a reassigned Math.pow fall back to a normal call.
func (rc *specReadCtx) matchCFuncF64Intrinsic(fnVal uint64) (baseline.SpecIntrinsicKind, uint64, bool) {
	sig, ok := rc.readCFuncSig(uint32(fnVal))
	if !ok {
		return baseline.IntrinsicNone, 0, false
	}

	switch baseline.CFuncSigProto(sig) {
	case baseline.CProtoFF:
		return baseline.IntrinsicCFuncFF, sig, true
	case baseline.CProtoFFF:
		return baseline.IntrinsicCFuncFFF, sig, true
	default:
		return baseline.IntrinsicNone, 0, false
	}
}

func (rc *specReadCtx) readCFuncSig(objPtr uint32) (uint64, bool) {
	abi := rc.m.abi
	if abi.ClassBytecodeFunction == 0 || abi.OffObjFuncBytecode == 0 {
		return 0, false
	}

	classID, ok := rc.m.readU16(objPtr + abi.OffObjClassID)
	if !ok || uint32(classID) != abi.ClassBytecodeFunction-1 {
		return 0, false
	}

	// Read 8 bytes at u.cfunc.c_function (4B) + {length, cproto, magic} (4B).
	sig, ok := rc.m.readU64(objPtr + abi.OffObjFuncBytecode + 4)
	if !ok || uint32(sig) == 0 {
		return 0, false
	}

	return sig, true
}

func (rc *specReadCtx) tryRecordGetField2Intrinsic(
	fb *baseline.SpecFeedback,
	icBytes []byte,
	site baseline.FuncSite,
	entries []rawICEntry,
	depth int,
) ([]liveTargetCheck, bool) {
	if len(entries) == 0 {
		return nil, false
	}

	// Case 1: Prototype method (e.g. Array.prototype.{push,pop}, Function.prototype.call).
	if entries[0].holderPtr != 0 {
		var (
			commonFnVal uint64
			commonKind  baseline.SpecIntrinsicKind
			commonSig   uint64
		)

		for i, e := range entries {
			if e.holderPtr == 0 || e.protoEpoch != rc.curEpoch {
				return nil, false
			}

			fnVal, ok := rc.readObjPropValue(e.holderPtr, e.slotOffset)
			if !ok {
				return nil, false
			}

			kind, sig, ok := rc.matchBuiltinIntrinsic(fnVal, depth)
			if !ok {
				return nil, false
			}

			if i == 0 {
				commonFnVal = fnVal
				commonKind = kind
				commonSig = sig
			} else if fnVal != commonFnVal || kind != commonKind || sig != commonSig {
				return nil, false
			}
		}

		e0 := entries[0]
		lookupIdx := -1

		if len(entries) == 1 {
			lookupIdx = site.InstIdx
		}

		fb.Intrinsics[site.CallInstIdx] = baseline.SpecIntrinsicTarget{
			Kind:          commonKind,
			CallInstIdx:   site.CallInstIdx,
			LookupInstIdx: lookupIdx,
			LookupKind:    baseline.InlineProtoMethod,
			ShapeID:       e0.shapeID,
			SlotOffset:    e0.slotOffset,
			ProtoEpoch:    rc.curEpoch,
			HolderPtr:     e0.holderPtr,
			ExpectedFunc:  commonFnVal,
			ExpectedCFunc: commonSig,
		}

		return []liveTargetCheck{{
			kind:          checkProtoMethod,
			holderPtr:     e0.holderPtr,
			slotOffset:    e0.slotOffset,
			expectedFunc:  commonFnVal,
			expectedCFunc: commonSig,
			isIntrinsic:   true,
		}}, true
	}

	// Case 2: Own method on global chain (e.g. Math.{sqrt,abs,floor,ceil,trunc,min,max,imul}).
	// The receiver is a single namespace object, so a polymorphic IC only
	// carries stale ways; walkGlobalChain selects the way matching its live
	// shape (the last chain step is this site's own IC).
	if len(site.ChainICs) < 2 || site.ChainICs[len(site.ChainICs)-1] != site.ICIndex {
		return nil, false
	}

	fnVal, chain, ok := rc.walkGlobalChain(icBytes, site.ChainICs)
	if !ok || len(chain) == 0 {
		return nil, false
	}

	e0 := chain[len(chain)-1]
	if e0.holderPtr != 0 {
		return nil, false
	}

	kind, sig, ok := rc.matchBuiltinIntrinsic(fnVal, depth)
	if !ok {
		return nil, false
	}

	fb.Intrinsics[site.CallInstIdx] = baseline.SpecIntrinsicTarget{
		Kind:          kind,
		CallInstIdx:   site.CallInstIdx,
		LookupInstIdx: site.InstIdx,
		LookupKind:    baseline.InlineOwnMethod,
		ShapeID:       e0.shapeID,
		SlotOffset:    e0.slotOffset,
		ProtoEpoch:    rc.curEpoch,
		ExpectedFunc:  fnVal,
		ExpectedCFunc: sig,
	}

	return []liveTargetCheck{{
		kind:          checkGlobalChain,
		chain:         chain,
		expectedFunc:  fnVal,
		expectedCFunc: sig,
		isIntrinsic:   true,
	}}, true
}

func (rc *specReadCtx) resolvePolyArmCallee(
	icBytes []byte,
	site baseline.FuncSite,
	e rawICEntry,
	numWays int,
) (baseline.SpecInlineKind, resolvedCallee, bool) {
	if e.holderPtr != 0 {
		if e.protoEpoch != rc.curEpoch {
			return 0, resolvedCallee{}, false
		}

		fnVal, ok := rc.readObjPropValue(e.holderPtr, e.slotOffset)
		if !ok {
			return 0, resolvedCallee{}, false
		}

		res, ok := rc.resolveCalleeFunc(fnVal, liveTargetCheck{
			kind:       checkProtoMethod,
			holderPtr:  e.holderPtr,
			slotOffset: e.slotOffset,
		})

		return baseline.InlineProtoMethod, res, ok
	}

	if numWays != 1 || len(site.ChainICs) < 2 {
		return 0, resolvedCallee{}, false
	}

	fnVal, chain, ok := rc.walkGlobalChain(icBytes, site.ChainICs)
	if !ok {
		return 0, resolvedCallee{}, false
	}

	res, ok := rc.resolveCalleeFunc(fnVal, liveTargetCheck{
		kind:  checkGlobalChain,
		chain: chain,
	})

	return baseline.InlineOwnMethod, res, ok
}

func (rc *specReadCtx) extractFeedbackForShape(
	bcPtr uint32,
	entry *specEntry,
	depth int,
	visiting map[uint32]bool,
	receiverShapeID uint32,
) (*baseline.SpecFeedback, []liveTargetCheck) {
	if visiting[bcPtr] {
		return nil, nil
	}

	visiting[bcPtr] = true
	defer delete(visiting, bcPtr)

	sm := entry.ensureSiteMap()
	if sm == nil || sm.ICCount == 0 {
		return nil, nil
	}

	icPtr, ok := rc.m.readU32(bcPtr + rc.m.abi.OffFuncBCAOTIC)
	if !ok || icPtr == 0 {
		return nil, nil
	}

	icBytes, err := rc.m.host.Memory().Read(icPtr, uint32(sm.ICCount)*rtabi.PropICSize)
	if err != nil {
		return nil, nil
	}

	fb := &baseline.SpecFeedback{
		Fields:          make(map[int]baseline.SpecFieldFeedback),
		Inlines:         make(map[int][]baseline.SpecInlineTarget),
		Intrinsics:      make(map[int]baseline.SpecIntrinsicTarget),
		DirectCalls:     make(map[int]baseline.SpecDirectCallTarget),
		PolyDirectCalls: make(map[int][]baseline.SpecDirectCallTarget),
		ProtoEpoch:      rc.curEpoch,
	}

	var checks []liveTargetCheck

	for _, site := range sm.Sites {
		siteChecks := rc.recordSiteFeedbackPoly(fb, icBytes, site, depth, visiting, receiverShapeID)
		checks = append(checks, siteChecks...)
	}

	ctorChecks := rc.recordCtorFeedback(fb, icBytes, entry)
	checks = append(checks, ctorChecks...)

	if len(fb.Fields) == 0 && len(fb.GlobalConsts) == 0 && len(fb.Inlines) == 0 && len(fb.Intrinsics) == 0 &&
		len(fb.Ctors) == 0 && len(fb.DirectCalls) == 0 && len(fb.PolyDirectCalls) == 0 {
		return nil, nil
	}

	if depth == 0 {
		rc.assignEpochCells(fb)
	}

	return fb, checks
}
