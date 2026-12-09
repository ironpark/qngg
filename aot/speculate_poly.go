package aot

import (
	"encoding/binary"

	"github.com/ironpark/qngg/aot/internal/baseline"
)

const maxPolyInlineWays = 4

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

	if site.CallInstIdx < 0 || depth >= 2 {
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
		DirectCalls: make(map[int]baseline.SpecDirectCallTarget),
		ProtoEpoch:  rc.curEpoch,
	}

	var checks []liveTargetCheck

	for _, site := range sm.Sites {
		siteChecks := rc.recordSiteFeedbackPoly(fb, icBytes, site, depth, visiting, receiverShapeID)
		checks = append(checks, siteChecks...)
	}

	if depth > 0 {
		ctorChecks := rc.recordCtorFeedback(fb, icBytes, entry)
		checks = append(checks, ctorChecks...)
	}

	if len(fb.Fields) == 0 && len(fb.Inlines) == 0 && len(fb.Ctors) == 0 && len(fb.DirectCalls) == 0 {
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

		if fb.Ctors == nil {
			fb.Ctors = make(map[int]baseline.SpecCtorTarget)
		}

		fb.Ctors[ctorIdx] = baseline.SpecCtorTarget{
			ExpectedCtor: ctorVal,
			ProtoEpoch:   rc.curEpoch,
			CtorBC:       ctorBC,
		}

		checks = append(checks, liveTargetCheck{
			kind:         checkGlobalChain,
			chain:        chain,
			expectedFunc: ctorVal,
			calleeBC:     ctorBC,
			calleeEntry:  ctorEntry,
			isCtor:       true,
		})
	}

	return checks
}
