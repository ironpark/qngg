package aot

import (
	"context"
	"encoding/binary"
	"sync"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/baseline"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/internal/aotbridge"
)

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
	off := icIdx * int(baseline.PropICSize)
	if off < 0 || off+int(baseline.PropICSize) > len(icBytes) {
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
	if site.Kind == baseline.SiteGetField2 {
		return rc.recordGetField2Poly(fb, icBytes, site, depth, visiting, receiverShapeID)
	}

	e0, ok := readFieldICEntry(icBytes, site.ICIndex, receiverShapeID)
	if !ok {
		return nil
	}

	return rc.recordSiteFeedback(fb, site, e0, depth, visiting)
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
		commonDirect   resolvedCallee
		hasCommon      bool
		allSameDirect  = true
		directHasCheck bool
	)

	for _, e := range entries {
		kind, res, ok := rc.resolvePolyArmCallee(icBytes, site, e, len(entries))
		if !ok {
			allSameDirect = false

			continue
		}

		armCheckAdded := false

		if !visiting[res.calleeBC] && baseline.IsInlineEligible(res.calleeFn) {
			target, armChecks := rc.buildInlineArm(kind, site, e, res, depth, visiting)
			targets = append(targets, target)
			checks = append(checks, armChecks...)
			armCheckAdded = true
		}

		if depth == 0 && allSameDirect {
			hasCommon, allSameDirect, directHasCheck, commonDirect = trackCommonDirect(
				hasCommon, directHasCheck, commonDirect, res, armCheckAdded,
			)
		}
	}

	if len(targets) > 0 {
		prioritizeReceiverArm(targets, receiverShapeID)
		fb.Inlines[site.CallInstIdx] = targets
	}

	if depth == 0 && hasCommon && allSameDirect && rc.canDirectCall(commonDirect) {
		fb.DirectCalls[site.CallInstIdx] = baseline.SpecDirectCallTarget{
			CallInstIdx:  site.CallInstIdx,
			ExpectedFunc: commonDirect.fnVal,
			CalleeBC:     commonDirect.calleeBC,
			Tier1Slot:    commonDirect.calleeEntry.tier1Slot,
			ProtoEpoch:   rc.curEpoch,
		}

		if !directHasCheck {
			checks = append(checks, commonDirect.check)
		}
	}

	return checks
}

func (rc *specReadCtx) recordGetField2Field(
	fb *baseline.SpecFeedback,
	icIndex int,
	entries []rawICEntry,
	receiverShapeID uint32,
) {
	eField, match := selectFieldEntry(entries, receiverShapeID)
	if !match {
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

func trackCommonDirect(
	hasCommon, directHasCheck bool,
	commonDirect, res resolvedCallee,
	armCheckAdded bool,
) (bool, bool, bool, resolvedCallee) {
	if !hasCommon {
		return true, true, armCheckAdded, res
	}

	if commonDirect.fnVal != res.fnVal || commonDirect.calleeBC != res.calleeBC {
		return true, false, directHasCheck, commonDirect
	}

	return true, true, directHasCheck || armCheckAdded, commonDirect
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
	if len(rc.m.builtins) == 0 || fnVal < baseline.ObjectTagThreshold {
		return baseline.IntrinsicNone, 0, false
	}

	kind, ok := rc.m.builtins[fnVal]
	if !ok || kind == baseline.IntrinsicNone {
		return baseline.IntrinsicNone, 0, false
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
	if len(rc.m.builtins) == 0 || len(entries) == 0 {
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
	if len(entries) != 1 || len(site.ChainICs) < 2 {
		return nil, false
	}

	fnVal, chain, ok := rc.walkGlobalChain(icBytes, site.ChainICs)
	if !ok {
		return nil, false
	}

	kind, sig, ok := rc.matchBuiltinIntrinsic(fnVal, depth)
	if !ok {
		return nil, false
	}

	e0 := entries[0]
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

	icBytes, err := rc.m.host.Memory().Read(icPtr, uint32(sm.ICCount)*baseline.PropICSize)
	if err != nil {
		return nil, nil
	}

	fb := &baseline.SpecFeedback{
		Fields:      make(map[int]baseline.SpecFieldFeedback),
		Inlines:     make(map[int][]baseline.SpecInlineTarget),
		Intrinsics:  make(map[int]baseline.SpecIntrinsicTarget),
		DirectCalls: make(map[int]baseline.SpecDirectCallTarget),
		ProtoEpoch:  rc.curEpoch,
	}

	var checks []liveTargetCheck

	for _, site := range sm.Sites {
		siteChecks := rc.recordSiteFeedbackPoly(fb, icBytes, site, depth, visiting, receiverShapeID)
		checks = append(checks, siteChecks...)
	}

	ctorChecks := rc.recordCtorFeedback(fb, icBytes, entry)
	checks = append(checks, ctorChecks...)

	if len(fb.Fields) == 0 && len(fb.Inlines) == 0 && len(fb.Intrinsics) == 0 &&
		len(fb.Ctors) == 0 && len(fb.DirectCalls) == 0 {
		return nil, nil
	}

	return fb, checks
}

func (rc *specReadCtx) recordCtorFeedback(
	fb *baseline.SpecFeedback,
	icBytes []byte,
	entry *specEntry,
) []liveTargetCheck {
	chains := baseline.InspectCtorChains(entry.fn())
	if len(chains) == 0 {
		return nil
	}

	var checks []liveTargetCheck

	for ctorIdx, chainICs := range chains {
		ctorVal, chain, ok := rc.walkGlobalChain(icBytes, chainICs)
		if !ok || ctorVal < baseline.ObjectTagThreshold {
			continue
		}

		ctorObj := uint32(ctorVal)

		classID, ok := rc.m.readU16(ctorObj + rc.m.abi.OffObjClassID)
		if !ok || uint32(classID) != rc.m.abi.ClassBytecodeFunction {
			continue
		}

		ctorBC, ok := rc.m.readU32(ctorObj + rc.m.abi.OffObjFuncBytecode)
		if !ok || ctorBC == 0 {
			continue
		}

		var ctorEntry *specEntry

		if ctorSlot, ok := rc.m.readU32(ctorBC + rc.m.abi.OffFuncBCAOTSlot); ok && ctorSlot != 0 {
			if e := rc.m.bySlot[ctorSlot]; e != nil {
				if e.owner.isClosed() {
					continue
				}

				ctorEntry = e
			}
		}

		ct := baseline.SpecCtorTarget{
			ExpectedCtor: ctorVal,
			ProtoEpoch:   rc.curEpoch,
			CtorBC:       ctorBC,
		}

		baseCheck := liveTargetCheck{
			kind:         checkGlobalChain,
			chain:        chain,
			expectedFunc: ctorVal,
			calleeBC:     ctorBC,
			calleeEntry:  ctorEntry,
			isCtor:       true,
		}

		initCheck := rc.enrichCtorTarget(&ct, &baseCheck, ctorObj, ctorEntry, entry)

		if fb.Ctors == nil {
			fb.Ctors = make(map[int]baseline.SpecCtorTarget)
		}

		fb.Ctors[ctorIdx] = ct

		checks = append(checks, baseCheck)

		if initCheck != nil {
			checks = append(checks, *initCheck)
		}
	}

	return checks
}

func (rc *specReadCtx) enrichCtorTarget(
	ct *baseline.SpecCtorTarget,
	baseCheck *liveTargetCheck,
	ctorObj uint32,
	ctorEntry *specEntry,
	callerEntry *specEntry,
) *liveTargetCheck {
	if ctorEntry == nil {
		return nil
	}

	ctorFn := ctorEntry.fn()
	if ctorFn == nil || !ctorFn.HasPrototype || ctorFn.IsDerivedCtor {
		return nil
	}

	isExotic, ok := rc.isObjExotic(ctorObj)
	if !ok || isExotic {
		return nil
	}

	isCtor, ok := rc.isObjConstructor(ctorObj)
	if !ok || !isCtor {
		return nil
	}

	ctorShapeID, ok := rc.readObjShapeID(ctorObj)
	if !ok || ctorShapeID == 0 || ctorShapeID == 0xFFFFFFFF {
		return nil
	}

	protoSlotOff, protoFlags, protoVal, found, ok := rc.findOwnPropByAtom(ctorObj, jsAtomPrototype)
	if !ok || !found || (protoFlags&jsPropTMask) != jsPropNormal || protoVal < baseline.ObjectTagThreshold {
		return nil
	}

	protoObj := uint32(protoVal)

	isProto, ok := rc.isObjPrototype(protoObj)
	if !ok || !isProto {
		return nil
	}

	// Case 1: Direct fixed-shape constructor (`function Point(x, y) { this.x = x; this.y = y; }`).
	if tmpl, ok := baseline.AnalyzeCtorTemplate(ctorFn); ok {
		liveAtoms, ok := rc.readTemplateLiveAtoms(ct.CtorBC, tmpl)
		if !ok || !rc.protoChainAllowsCreate(protoObj, liveAtoms) {
			return nil
		}

		tmpl.LiveAtoms = liveAtoms
		tmpl.CrossFile = ctorEntry.script != rc.rootScript || ctorEntry.script != callerEntry.script
		ct.CtorFn = ctorFn
		ct.Template = tmpl
		ct.CtorShapeID = ctorShapeID
		ct.ProtoSlotOffset = protoSlotOff
		ct.ExpectedProto = protoVal

		baseCheck.ctorShapeID = ctorShapeID
		baseCheck.protoSlotOffset = protoSlotOff
		baseCheck.expectedProto = protoVal

		return nil
	}

	// Case 2: Prototype.js Class.create() delegated constructor wrapper:
	// `function() { this.initialize.apply(this, arguments); }`.
	return rc.enrichDelegatedCtorTarget(
		ct, baseCheck, ctorFn, ctorShapeID, protoSlotOff, protoVal, protoObj, callerEntry,
	)
}

func (rc *specReadCtx) enrichDelegatedCtorTarget(
	ct *baseline.SpecCtorTarget,
	baseCheck *liveTargetCheck,
	ctorFn *qjsbc.Func,
	ctorShapeID, protoSlotOff uint32,
	protoVal uint64,
	protoObj uint32,
	callerEntry *specEntry,
) *liveTargetCheck {
	_, getFieldPC, isDel := baseline.IsDelegatedApplyCtor(ctorFn)
	if !isDel {
		return nil
	}

	liveInitAtom, ok := rc.readLiveAtomAtPC(ct.CtorBC, getFieldPC)
	if !ok {
		return nil
	}

	initHolder, initSlotOff, initVal, ok := rc.resolveDelegatedInitProp(protoObj, liveInitAtom)
	if !ok {
		return nil
	}

	initObj := uint32(initVal)

	initClassID, ok := rc.m.readU16(initObj + rc.m.abi.OffObjClassID)
	if !ok || uint32(initClassID) != rc.m.abi.ClassBytecodeFunction {
		return nil
	}

	initExotic, ok := rc.isObjExotic(initObj)
	if !ok || initExotic {
		return nil
	}

	initShapeID, ok := rc.readObjShapeID(initObj)
	if !ok || initShapeID == 0 || initShapeID == 0xFFFFFFFF {
		return nil
	}

	// Ensure `initialize` has no shadowing own `.apply` property.
	if _, _, _, hasOwnApply, ok := rc.findOwnPropByAtom(initObj, jsAtomApply); !ok || hasOwnApply {
		return nil
	}

	fnProtoObj, applySlotOff, applyVal, ok := rc.verifyFunctionProtoApply(initObj)
	if !ok {
		return nil
	}

	initBC, ok := rc.m.readU32(initObj + rc.m.abi.OffObjFuncBytecode)
	if !ok || initBC == 0 {
		return nil
	}

	initSlot, ok := rc.m.readU32(initBC + rc.m.abi.OffFuncBCAOTSlot)
	if !ok || initSlot == 0 {
		return nil
	}

	initEntry := rc.m.bySlot[initSlot]
	if initEntry == nil || initEntry.owner.isClosed() {
		return nil
	}

	initFn := initEntry.fn()
	if initFn == nil {
		return nil
	}

	tmpl, ok := baseline.AnalyzeCtorTemplate(initFn)
	if !ok {
		return nil
	}

	liveAtoms, ok := rc.readTemplateLiveAtoms(initBC, tmpl)
	if !ok || !rc.protoChainAllowsCreate(protoObj, liveAtoms) {
		return nil
	}

	tmpl.LiveAtoms = liveAtoms
	tmpl.CrossFile = initEntry.script != rc.rootScript || initEntry.script != callerEntry.script

	ct.CtorFn = initFn
	ct.Template = tmpl
	ct.CtorShapeID = ctorShapeID
	ct.ProtoSlotOffset = protoSlotOff
	ct.ExpectedProto = protoVal
	ct.Delegated = true
	ct.InitBC = initBC
	ct.InitHolder = initHolder
	ct.InitSlotOffset = initSlotOff
	ct.ExpectedInit = initVal
	ct.InitShapeID = initShapeID
	ct.FnProto = fnProtoObj
	ct.ApplySlotOffset = applySlotOff
	ct.ExpectedApply = applyVal

	baseCheck.ctorShapeID = ctorShapeID
	baseCheck.protoSlotOffset = protoSlotOff
	baseCheck.expectedProto = protoVal

	return &liveTargetCheck{
		kind:            checkDelegatedInit,
		holderPtr:       initHolder,
		slotOffset:      initSlotOff,
		expectedFunc:    initVal,
		calleeBC:        initBC,
		calleeEntry:     initEntry,
		isCtor:          true,
		initShapeID:     initShapeID,
		fnProto:         fnProtoObj,
		applySlotOffset: applySlotOff,
		expectedApply:   applyVal,
	}
}

func (rc *specReadCtx) resolveDelegatedInitProp(protoObj, liveInitAtom uint32) (uint32, uint32, uint64, bool) {
	cur := protoObj
	for step := 0; cur != 0 && step < maxProtoChainDepth; step++ {
		exotic, ok := rc.isObjExotic(cur)
		if !ok || exotic {
			return 0, 0, 0, false
		}

		isProto, ok := rc.isObjPrototype(cur)
		if !ok || !isProto {
			return 0, 0, 0, false
		}

		slotOff, flags, val, found, ok := rc.findOwnPropByAtom(cur, liveInitAtom)
		if !ok {
			return 0, 0, 0, false
		}

		if found {
			if (flags&jsPropTMask) != jsPropNormal || val < baseline.ObjectTagThreshold {
				return 0, 0, 0, false
			}

			return cur, slotOff, val, true
		}

		cur, ok = rc.readObjProto(cur)
		if !ok {
			return 0, 0, 0, false
		}
	}

	return 0, 0, 0, false
}

func (rc *specReadCtx) verifyFunctionProtoApply(initObj uint32) (uint32, uint32, uint64, bool) {
	fnProtoVal, ok := rc.m.readU64(rc.ctxPtr + offCtxFunctionProto(rc.m.abi))
	if !ok || fnProtoVal < baseline.ObjectTagThreshold {
		return 0, 0, 0, false
	}

	fnProtoObj := uint32(fnProtoVal)

	initProto, ok := rc.readObjProto(initObj)
	if !ok || initProto != fnProtoObj {
		return 0, 0, 0, false
	}

	fnProtoExotic, ok := rc.isObjExotic(fnProtoObj)
	if !ok || fnProtoExotic {
		return 0, 0, 0, false
	}

	fnProtoFlag, ok := rc.isObjPrototype(fnProtoObj)
	if !ok || !fnProtoFlag {
		return 0, 0, 0, false
	}

	applySlotOff, applyFlags, applyVal, found, ok := rc.findOwnPropByAtom(fnProtoObj, jsAtomApply)
	if !ok || !found || (applyFlags&jsPropTMask) != jsPropNormal || applyVal < baseline.ObjectTagThreshold {
		return 0, 0, 0, false
	}

	if !rc.isCanonicalFunctionApply(uint32(applyVal)) {
		return 0, 0, 0, false
	}

	return fnProtoObj, applySlotOff, applyVal, true
}

func (rc *specReadCtx) isCanonicalFunctionApply(applyObj uint32) bool {
	cfuncPtr, ok := readApplyCFuncPtr(rc.m, applyObj)
	if !ok || cfuncPtr == 0 {
		return false
	}

	wantPtr, ok := resolveCanonicalApplyFuncPtr(rc.m.abi)

	return ok && cfuncPtr == wantPtr
}

func readApplyCFuncPtr(m *specManager, objPtr uint32) (uint32, bool) {
	abi := m.abi
	if abi.ClassBytecodeFunction == 0 {
		return 0, false
	}

	classID, ok := m.readU16(objPtr + abi.OffObjClassID)
	if !ok || uint32(classID) != abi.ClassBytecodeFunction-1 {
		return 0, false
	}

	// JSObject.u.cfunc layout (wasm32, union at OffObjFuncBytecode):
	//   +0 realm (4B), +4 c_function (4B), +8 length (1B), +9 cproto (1B), +10 magic (2B).
	buf, err := m.host.Memory().Read(objPtr+abi.OffObjFuncBytecode, 12)
	if err != nil || len(buf) < 12 {
		return 0, false
	}

	cfuncPtr := binary.LittleEndian.Uint32(buf[4:8])
	length := buf[8]
	cproto := buf[9]
	magic := int16(binary.LittleEndian.Uint16(buf[10:12]))

	if length != 2 || cproto != jsCFuncGenericMagic || magic != 0 || cfuncPtr == 0 {
		return 0, false
	}

	return cfuncPtr, true
}

func offCtxFunctionProto(abi baseline.ABI) uint32 {
	// JSContext.function_proto (8-byte aligned JSValue) immediately follows
	// JSContext.class_proto (4-byte pointer at OffCtxClassProto).
	return (abi.OffCtxClassProto + 4 + 7) &^ 7
}

func resolveCanonicalApplyFuncPtr(abi baseline.ABI) (uint32, bool) {
	if abi.Hash == 0 {
		return 0, false
	}

	applyFuncPtrMu.Lock()
	if ptr, ok := applyFuncPtrByABI[abi.Hash]; ok {
		applyFuncPtrMu.Unlock()

		return ptr, ptr != 0
	}
	applyFuncPtrMu.Unlock()

	ptr := probeCanonicalApplyFuncPtr(abi)

	applyFuncPtrMu.Lock()
	applyFuncPtrByABI[abi.Hash] = ptr
	applyFuncPtrMu.Unlock()

	return ptr, ptr != 0
}

func probeCanonicalApplyFuncPtr(abi baseline.ABI) uint32 {
	ctx := context.Background()

	rt, err := qngg.New()
	if err != nil {
		return 0
	}
	defer func() { _ = rt.Close() }()

	// Materialize QuickJS's lazy JS_PROP_AUTOINIT Function.prototype.apply
	// entry into its real JS_CLASS_C_FUNCTION object before reading u.cfunc.
	v, err := rt.Eval(ctx, "Function.prototype.apply")
	if err != nil {
		return 0
	}

	v.Free()

	host, err := aotbridge.HostFor(rt)
	if err != nil {
		return 0
	}

	probeABI, err := host.ABIOffsets()
	if err != nil || probeABI.Hash != abi.Hash {
		return 0
	}

	ls, err := host.Loader().CompileAndLoad(ctx, "<probe>", "function _(){}", 0)
	if err != nil {
		return 0
	}
	defer ls.Free()

	rootBC, err := ls.RootBytecodePtr()
	if err != nil || rootBC == 0 {
		return 0
	}

	tmpMgr := &specManager{host: host, abi: abi}

	ctxPtr, ok := tmpMgr.readU32(rootBC + abi.OffFuncBCRealm)
	if !ok || ctxPtr == 0 {
		return 0
	}

	fnProtoVal, ok := tmpMgr.readU64(ctxPtr + offCtxFunctionProto(abi))
	if !ok || fnProtoVal < baseline.ObjectTagThreshold {
		return 0
	}

	tmpRC := specReadCtx{m: tmpMgr, ctxPtr: ctxPtr}

	_, flags, applyVal, found, ok := tmpRC.findOwnPropByAtom(uint32(fnProtoVal), jsAtomApply)
	if !ok || !found || (flags&jsPropTMask) != jsPropNormal || applyVal < baseline.ObjectTagThreshold {
		return 0
	}

	cfuncPtr, ok := readApplyCFuncPtr(tmpMgr, uint32(applyVal))
	if !ok {
		return 0
	}

	return cfuncPtr
}

func (rc *specReadCtx) readTemplateLiveAtoms(bcPtr uint32, tmpl *baseline.CtorTemplate) ([]uint32, bool) {
	if tmpl == nil || len(tmpl.PutPCs) != len(tmpl.Fields) {
		return nil, false
	}

	atoms := make([]uint32, len(tmpl.Fields))
	for i, pc := range tmpl.PutPCs {
		a, ok := rc.readLiveAtomAtPC(bcPtr, pc)
		if !ok || a&(1<<31) != 0 {
			return nil, false
		}

		atoms[i] = a
	}

	return atoms, true
}

func (rc *specReadCtx) readLiveAtomAtPC(bcPtr uint32, pc int) (uint32, bool) {
	if pc < 0 {
		return 0, false
	}

	bcBuf, ok := rc.m.readU32(bcPtr + rc.m.abi.OffFuncBCByteCodeBuf)
	if !ok || bcBuf == 0 {
		return 0, false
	}

	bcLen, ok := rc.m.readU32(bcPtr + rc.m.abi.OffFuncBCByteCodeLen)
	if !ok || uint32(pc)+5 > bcLen {
		return 0, false
	}

	atom, ok := rc.m.readU32(bcBuf + uint32(pc) + 1)
	if !ok || atom == 0 {
		return 0, false
	}

	return atom, true
}

func (rc *specReadCtx) protoChainAllowsCreate(protoObj uint32, liveAtoms []uint32) bool {
	var chain []uint32

	cur := protoObj
	for cur != 0 {
		if len(chain) >= maxProtoChainDepth {
			return false
		}

		exotic, ok := rc.isObjExotic(cur)
		if !ok || exotic {
			return false
		}

		isProto, ok := rc.isObjPrototype(cur)
		if !ok || !isProto {
			return false
		}

		chain = append(chain, cur)

		cur, ok = rc.readObjProto(cur)
		if !ok {
			return false
		}
	}

	for _, atom := range liveAtoms {
		if atom == 0 || atom&(1<<31) != 0 {
			return false
		}

		for _, holder := range chain {
			_, flags, _, found, ok := rc.findOwnPropByAtom(holder, atom)
			if !ok {
				return false
			}

			if found {
				if (flags & (jsPropTMask | jsPropWritable)) != jsPropWritable {
					return false
				}

				break
			}
		}
	}

	return true
}

func (rc *specReadCtx) readObjFlag(objPtr, byteOff, mask uint32) (bool, bool) {
	if mask == 0 {
		return false, false
	}

	b, err := rc.m.host.Memory().Read(objPtr+byteOff, 1)
	if err != nil || len(b) < 1 {
		return false, false
	}

	return (uint32(b[0]) & mask) != 0, true
}

func (rc *specReadCtx) isObjExotic(objPtr uint32) (bool, bool) {
	return rc.readObjFlag(objPtr, rc.m.abi.OffObjIsExoticByte, rc.m.abi.MaskObjIsExotic)
}

func (rc *specReadCtx) isObjPrototype(objPtr uint32) (bool, bool) {
	return rc.readObjFlag(objPtr, rc.m.abi.OffObjIsPrototypeByte, rc.m.abi.MaskObjIsPrototype)
}

func (rc *specReadCtx) isObjConstructor(objPtr uint32) (bool, bool) {
	return rc.readObjFlag(objPtr, rc.m.abi.OffObjFastArrayByte, rc.m.abi.MaskObjFastArray<<1)
}

func (rc *specReadCtx) readObjProto(objPtr uint32) (uint32, bool) {
	shPtr, ok := rc.m.readU32(objPtr + rc.m.abi.OffObjShape)
	if !ok || shPtr == 0 {
		return 0, false
	}

	return rc.m.readU32(shPtr + rc.m.abi.OffShapeProto)
}

func (rc *specReadCtx) findOwnPropByAtom(objPtr, atom uint32) (uint32, uint8, uint64, bool, bool) {
	abi := rc.m.abi
	if abi.OffShapeProto < 20 || abi.OffShapeID != abi.OffShapeProto+4 || abi.SizeofJSProperty == 0 {
		return 0, 0, 0, false, false
	}

	shPtr, ok := rc.m.readU32(objPtr + abi.OffObjShape)
	if !ok || shPtr == 0 {
		return 0, 0, 0, false, false
	}

	// Read JSShape fields: prop_hash_mask (-20), prop_size (-16), prop_count (-12).
	hdr, err := rc.m.host.Memory().Read(shPtr+abi.OffShapeProto-20, 12)
	if err != nil || len(hdr) < 12 {
		return 0, 0, 0, false, false
	}

	hashMask := binary.LittleEndian.Uint32(hdr[0:4])
	propSize := int32(binary.LittleEndian.Uint32(hdr[4:8]))
	propCount := int32(binary.LittleEndian.Uint32(hdr[8:12]))

	if propSize < 0 || propCount < 0 || propCount > propSize || propCount > maxShapeWalkProps {
		return 0, 0, 0, false, false
	}

	if (hashMask&(hashMask+1)) != 0 || hashMask > 65535 {
		return 0, 0, 0, false, false
	}

	if propCount == 0 {
		return 0, 0, 0, false, true
	}

	propsAddr := shPtr + (abi.OffShapeID + 4) + (hashMask+1)*4

	propBytes, err := rc.m.host.Memory().Read(propsAddr, uint32(propCount)*8)
	if err != nil || len(propBytes) < int(propCount)*8 {
		return 0, 0, 0, false, false
	}

	for i := range int(propCount) {
		off := i * 8
		propAtom := binary.LittleEndian.Uint32(propBytes[off+4 : off+8])

		if propAtom != atom {
			continue
		}

		word0 := binary.LittleEndian.Uint32(propBytes[off : off+4])
		flags := uint8(word0 >> 26)
		slotOff := uint32(i) * abi.SizeofJSProperty

		if (flags & jsPropTMask) != jsPropNormal {
			return slotOff, flags, 0, true, true
		}

		val, ok := rc.readObjPropValue(objPtr, slotOff)
		if !ok {
			return 0, 0, 0, false, false
		}

		return slotOff, flags, val, true, true
	}

	return 0, 0, 0, false, true
}
