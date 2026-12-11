package aot

import (
	"encoding/binary"

	"github.com/ironpark/qngg/aot/internal/baseline"
	"github.com/ironpark/qngg/aot/internal/rtabi"
)

func (m *specManager) verifyLiveTargets(
	ctxPtr uint32,
	expectedEpoch uint32,
	checks []liveTargetCheck,
	inlinedBCs []uint32,
) bool {
	rctx, ok := m.newReadCtx(ctxPtr, nil)
	if !ok || rctx.curEpoch != expectedEpoch {
		return false
	}

	verifiedBCs := make(map[uint32]bool, len(checks))

	for _, chk := range checks {
		if !rctx.verifyOneTarget(chk) {
			return false
		}

		if !chk.isIntrinsic {
			verifiedBCs[chk.calleeBC] = true
		}
	}

	for _, bc := range inlinedBCs {
		if !verifiedBCs[bc] {
			return false
		}
	}

	return true
}

func (rc *specReadCtx) verifyOneTarget(chk liveTargetCheck) bool {
	if !chk.isCtor && !chk.isIntrinsic && chk.calleeEntry == nil {
		return false
	}

	if chk.calleeEntry != nil && chk.calleeEntry.owner.isClosed() {
		return false
	}

	var (
		fnVal uint64
		ok    bool
	)

	switch chk.kind {
	case checkProtoMethod:
		fnVal, ok = rc.readObjPropValue(chk.holderPtr, chk.slotOffset)
	case checkGlobalFunc:
		fnVal, ok = rc.verifyGlobalTarget(chk)
	case checkGlobalChain:
		fnVal, ok = rc.walkSavedChain(chk.chain)
	case checkDelegatedInit:
		fnVal, ok = rc.verifyDelegatedInitTarget(chk)
	case checkDirectCall:
		fnVal, ok = chk.expectedFunc, true
	default:
		return false
	}

	if !ok || fnVal != chk.expectedFunc || fnVal < rtabi.ObjectTagThreshold {
		return false
	}

	fnObj := uint32(fnVal)

	if chk.isIntrinsic {
		sig, ok := rc.readCFuncSig(fnObj)

		return ok && sig == chk.expectedCFunc
	}

	classID, ok := rc.m.readU16(fnObj + rc.m.abi.OffObjClassID)
	if !ok || uint32(classID) != rc.m.abi.ClassBytecodeFunction {
		return false
	}

	calleeBC, ok := rc.m.readU32(fnObj + rc.m.abi.OffObjFuncBytecode)
	if !ok || calleeBC != chk.calleeBC {
		return false
	}

	if chk.ctorShapeID != 0 {
		sid, ok := rc.readObjShapeID(fnObj)
		if !ok || sid != chk.ctorShapeID {
			return false
		}

		protoVal, ok := rc.readObjPropValue(fnObj, chk.protoSlotOffset)
		if !ok || protoVal != chk.expectedProto {
			return false
		}
	}

	if chk.calleeEntry == nil {
		return chk.isCtor
	}

	calleeSlot, ok := rc.m.readU32(calleeBC + rc.m.abi.OffFuncBCAOTSlot)
	if !ok || calleeSlot == 0 {
		return false
	}

	return calleeSlot == chk.calleeEntry.tier1Slot || calleeSlot == chk.calleeEntry.specSlot
}

func (rc *specReadCtx) verifyDelegatedInitTarget(chk liveTargetCheck) (uint64, bool) {
	initVal, ok := rc.readObjPropValue(chk.holderPtr, chk.slotOffset)
	if !ok || initVal != chk.expectedFunc || initVal < rtabi.ObjectTagThreshold {
		return 0, false
	}

	if chk.initShapeID != 0 {
		sid, ok := rc.readObjShapeID(uint32(initVal))
		if !ok || sid != chk.initShapeID {
			return 0, false
		}
	}

	applyVal, ok := rc.readObjPropValue(chk.fnProto, chk.applySlotOffset)
	if !ok || applyVal != chk.expectedApply {
		return 0, false
	}

	return initVal, true
}

func (rc *specReadCtx) verifyGlobalTarget(chk liveTargetCheck) (uint64, bool) {
	gvShape, ok := rc.readObjShapeID(rc.globalVarObjPtr)
	if !ok || gvShape != chk.shapeID {
		return 0, false
	}

	targetObj := rc.globalVarObjPtr
	if chk.holderPtr == 0 {
		gShape, ok := rc.readObjShapeID(rc.globalObjPtr)
		if !ok || gShape != chk.globalObjShape {
			return 0, false
		}

		targetObj = rc.globalObjPtr
	}

	return rc.readObjPropValue(targetObj, chk.slotOffset)
}

func (rc *specReadCtx) walkSavedChain(chain []rawICEntry) (uint64, bool) {
	if len(chain) == 0 {
		return 0, false
	}

	gvIC := chain[0]

	gvShape, ok := rc.readObjShapeID(rc.globalVarObjPtr)
	if !ok || gvShape != gvIC.shapeID {
		return 0, false
	}

	rootObj := rc.globalVarObjPtr
	if gvIC.holderPtr == 0 {
		gShape, ok := rc.readObjShapeID(rc.globalObjPtr)
		if !ok || gShape != gvIC.protoEpoch {
			return 0, false
		}

		rootObj = rc.globalObjPtr
	}

	curVal, ok := rc.readObjPropValue(rootObj, gvIC.slotOffset)
	if !ok {
		return 0, false
	}

	for _, stepIC := range chain[1:] {
		if curVal < rtabi.ObjectTagThreshold {
			return 0, false
		}

		objPtr := uint32(curVal)

		sid, ok := rc.readObjShapeID(objPtr)
		if !ok || sid != stepIC.shapeID {
			return 0, false
		}

		holder := objPtr

		if stepIC.holderPtr != 0 {
			if stepIC.protoEpoch != rc.curEpoch {
				return 0, false
			}

			holder = stepIC.holderPtr
		}

		curVal, ok = rc.readObjPropValue(holder, stepIC.slotOffset)
		if !ok {
			return 0, false
		}
	}

	return curVal, true
}

func isFeedbackProfitable(fb *baseline.SpecFeedback) bool {
	if len(fb.Inlines) > 0 || len(fb.Intrinsics) > 0 || len(fb.GlobalConsts) >= minGlobalConstSites {
		return true
	}

	return hasAtLeastTwoNumericFields(fb)
}

func isAsyncCandidate(fb *baseline.SpecFeedback) bool {
	return len(fb.Inlines) > 0 || len(fb.DirectCalls) > 0 || len(fb.PolyDirectCalls) > 0 ||
		len(fb.Intrinsics) > 0 || len(fb.GlobalConsts) >= minGlobalConstSites || hasAtLeastTwoNumericFields(fb)
}

// minGlobalConstSites is the number of constant global variable reads that
// makes a function worth a Tier 1.5 compile on their own.
const minGlobalConstSites = 2

// isBatchItemProfitable reports whether a compiled Tier 1.5 function gains
// enough over its Tier 1 code to be installed.
func isBatchItemProfitable(item baseline.SpecBatchFuncOutput) bool {
	return item.InlinedSites > 0 || item.IntrinsicSites > 0 || item.SpecUnboxedFields >= 2 ||
		item.DirectBatchCalls > 0 || item.GlobalConstSites >= minGlobalConstSites
}

func hasSelfDirectCall(bcPtr uint32, fb *baseline.SpecFeedback) bool {
	for _, dt := range fb.DirectCalls {
		if dt.CalleeBC == bcPtr {
			return true
		}
	}

	for _, arms := range fb.PolyDirectCalls {
		for _, dt := range arms {
			if dt.CalleeBC == bcPtr {
				return true
			}
		}
	}

	return false
}

func hasAtLeastTwoNumericFields(fb *baseline.SpecFeedback) bool {
	numFields := 0

	for _, f := range fb.Fields {
		if f.HolderPtr == 0 && (f.ValHint == rtabi.ValHintInt ||
			f.ValHint == rtabi.ValHintFloat64 ||
			f.ValHint == rtabi.ValHintInt|rtabi.ValHintFloat64) {
			numFields++
			if numFields >= 2 {
				return true
			}
		}
	}

	return false
}

func (rc *specReadCtx) readObjShapeID(objPtr uint32) (uint32, bool) {
	shPtr, ok := rc.m.readU32(objPtr + rc.m.abi.OffObjShape)
	if !ok || shPtr == 0 {
		return 0, false
	}

	return rc.m.readU32(shPtr + rc.m.abi.OffShapeID)
}

func (rc *specReadCtx) readObjPropValue(objPtr, slotOffset uint32) (uint64, bool) {
	propPtr, ok := rc.m.readU32(objPtr + rc.m.abi.OffObjProp)
	if !ok || propPtr == 0 {
		return 0, false
	}

	return rc.m.readU64(propPtr + slotOffset + rc.m.abi.OffPropValue)
}

func (m *specManager) readU16(addr uint32) (uint16, bool) {
	b, err := m.host.Memory().Read(addr, 2)
	if err != nil || len(b) < 2 {
		return 0, false
	}

	return binary.LittleEndian.Uint16(b), true
}

func (m *specManager) readU32(addr uint32) (uint32, bool) {
	b, err := m.host.Memory().Read(addr, 4)
	if err != nil || len(b) < 4 {
		return 0, false
	}

	return binary.LittleEndian.Uint32(b), true
}

func (m *specManager) writeU32(addr, val uint32) bool {
	// Read first via Memory().Read (which uses storelike()/Caller) so the
	// runtime's cached linear-memory slice is up-to-date before Write.
	if _, ok := m.readU32(addr); !ok {
		return false
	}

	var buf [4]byte
	binary.LittleEndian.PutUint32(buf[:], val)

	return m.host.Memory().Write(addr, buf[:]) == nil
}

func (m *specManager) readU64(addr uint32) (uint64, bool) {
	b, err := m.host.Memory().Read(addr, 8)
	if err != nil || len(b) < 8 {
		return 0, false
	}

	return binary.LittleEndian.Uint64(b), true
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
