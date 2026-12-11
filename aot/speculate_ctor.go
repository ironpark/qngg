package aot

import (
	"context"
	"encoding/binary"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/baseline"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/internal/aotbridge"
)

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
		if !ok || ctorVal < rtabi.ObjectTagThreshold {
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
	if !ok || !found || (protoFlags&jsPropTMask) != jsPropNormal || protoVal < rtabi.ObjectTagThreshold {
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
			if (flags&jsPropTMask) != jsPropNormal || val < rtabi.ObjectTagThreshold {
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
	if !ok || fnProtoVal < rtabi.ObjectTagThreshold {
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
	if !ok || !found || (applyFlags&jsPropTMask) != jsPropNormal || applyVal < rtabi.ObjectTagThreshold {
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

func offCtxFunctionProto(abi rtabi.ABI) uint32 {
	// JSContext.function_proto (8-byte aligned JSValue) immediately follows
	// JSContext.class_proto (4-byte pointer at OffCtxClassProto).
	return (abi.OffCtxClassProto + 4 + 7) &^ 7
}

func resolveCanonicalApplyFuncPtr(abi rtabi.ABI) (uint32, bool) {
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

func probeCanonicalApplyFuncPtr(abi rtabi.ABI) uint32 {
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
	if !ok || fnProtoVal < rtabi.ObjectTagThreshold {
		return 0
	}

	tmpRC := specReadCtx{m: tmpMgr, ctxPtr: ctxPtr}

	_, flags, applyVal, found, ok := tmpRC.findOwnPropByAtom(uint32(fnProtoVal), jsAtomApply)
	if !ok || !found || (flags&jsPropTMask) != jsPropNormal || applyVal < rtabi.ObjectTagThreshold {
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
