package aot

import (
	"encoding/binary"
	"fmt"
	"sync"

	"github.com/ironpark/qngg/aot/internal/baseline"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/internal/aotbridge"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

// DefaultSpeculateThreshold is the default number of Tier 1 calls a function
// with inline cache sites executes before triggering automatic Tier 1.5
// speculative recompilation (guarded small-method inlining and speculative
// numeric property unboxing).
const DefaultSpeculateThreshold uint32 = 256

// maxSpecCallerInsts and maxSpecCallerICs bound synchronous Tier 1.5
// recompilation to small and medium hot functions so Cranelift latency stays
// in the low-millisecond range during normal execution.
const (
	maxSpecCallerInsts = 128
	maxSpecCallerICs   = 24
)

// specOwner receives newly compiled Tier 1.5 modules, slots, and metrics so
// Close() releases all Tier 1 and Tier 1.5 resources together.
type specOwner interface {
	addSpecArtifact(mod *wasmtime.Module, slot uint32, gen uint64, inlined, unboxed int)
	isClosed() bool
}

// specScript holds lazily decoded QuickJS bytecode for a compiled script or
// tier-up subtree so cache hits incur zero qjsbc.Decode cost unless a function
// actually becomes hot enough to speculate.
type specScript struct {
	bcBytes   []byte
	limits    CompileLimits
	detached  bool
	decoded   *qjsbc.File
	decodeErr bool
}

func (s *specScript) funcAt(preIdx int) *qjsbc.Func {
	if s == nil {
		return nil
	}

	if s.decoded == nil && !s.decodeErr {
		var (
			file *qjsbc.File
			err  error
		)

		if s.detached {
			file, err = qjsbc.DecodeFunction(s.bcBytes, qjsbc.Limits(s.limits))
		} else {
			file, err = qjsbc.Decode(s.bcBytes, qjsbc.Limits(s.limits))
		}

		if err != nil {
			s.decodeErr = true

			return nil
		}

		s.decoded = file
	}

	if s.decoded == nil {
		return nil
	}

	funcs := s.decoded.Funcs()
	if preIdx < 0 || preIdx >= len(funcs) {
		return nil
	}

	return funcs[preIdx]
}

type specEntry struct {
	owner      specOwner
	script     *specScript
	preIdx     int
	tier1Slot  uint32
	specSlot   uint32
	icCount    uint32
	opt        baseline.Options
	siteMap    *baseline.FuncSiteMap
	siteErr    bool
	speculated bool
}

func (e *specEntry) fn() *qjsbc.Func {
	return e.script.funcAt(e.preIdx)
}

func (e *specEntry) ensureSiteMap() *baseline.FuncSiteMap {
	if e.siteMap != nil || e.siteErr {
		return e.siteMap
	}

	fn := e.fn()
	if fn == nil {
		e.siteErr = true

		return nil
	}

	sm, err := baseline.InspectFuncSites(fn)
	if err != nil {
		e.siteErr = true

		return nil
	}

	e.siteMap = sm

	return sm
}

// specManager coordinates Tier 1 -> Tier 1.5 speculative recompilation for one
// qngg.Runtime. All methods follow the Runtime's single-goroutine discipline.
type specManager struct {
	host      aotbridge.Host
	abi       baseline.ABI
	gen       uint64
	threshold uint32
	bySlot    map[uint32]*specEntry
	owners    map[specOwner]bool
}

var (
	specManagersMu sync.Mutex
	specManagers   = map[aotbridge.Table]*specManager{}
)

func getOrCreateSpecManager(
	host aotbridge.Host,
	abi baseline.ABI,
	threshold uint32,
) (*specManager, error) {
	if threshold == 0 {
		threshold = DefaultSpeculateThreshold
	}

	tbl := host.Table()
	gen := tbl.Generation()

	specManagersMu.Lock()

	mgr := specManagers[tbl]
	if mgr != nil && mgr.gen != gen {
		delete(specManagers, tbl)

		mgr = nil
	}

	if mgr == nil {
		mgr = &specManager{
			host:      host,
			abi:       abi,
			gen:       gen,
			threshold: threshold,
			bySlot:    make(map[uint32]*specEntry),
			owners:    make(map[specOwner]bool),
		}
		specManagers[tbl] = mgr
	} else if threshold < mgr.threshold {
		mgr.threshold = threshold
	}

	specManagersMu.Unlock()

	if err := host.Loader().SetSpeculate(mgr.threshold, mgr.handleSpeculate); err != nil {
		return nil, fmt.Errorf("aot: set speculate threshold: %w", err)
	}

	return mgr, nil
}

func (m *specManager) register(
	owner specOwner,
	bcBytes []byte,
	limits CompileLimits,
	detached bool,
	opt baseline.Options,
	funcs []baseline.CompiledFunc,
	slots []uint32,
) {
	if m == nil || len(funcs) == 0 || len(funcs) != len(slots) {
		return
	}

	m.owners[owner] = true
	script := &specScript{bcBytes: bcBytes, limits: limits, detached: detached}

	for i, cf := range funcs {
		slot := slots[i]
		if slot == 0 {
			continue
		}

		m.bySlot[slot] = &specEntry{
			owner:     owner,
			script:    script,
			preIdx:    cf.PreorderIndex,
			tier1Slot: slot,
			icCount:   cf.ICCount,
			opt:       opt,
		}
	}
}

func (m *specManager) unregisterOwner(owner specOwner) {
	if m == nil {
		return
	}

	delete(m.owners, owner)

	for slot, entry := range m.bySlot {
		if entry.owner == owner {
			delete(m.bySlot, slot)
		}
	}

	if len(m.owners) == 0 {
		if m.host != nil && m.host.Table().Generation() == m.gen {
			_ = m.host.Loader().SetSpeculate(0, nil)
		}

		specManagersMu.Lock()
		if specManagers[m.host.Table()] == m {
			delete(specManagers, m.host.Table())
		}
		specManagersMu.Unlock()
	}
}

func (m *specManager) handleSpeculate(ctxPtr, bcPtr uint32) (uint32, []uint32) {
	if m == nil || m.host.Table().Generation() != m.gen {
		return 0, nil
	}

	if m.host.Table().Available() == 0 {
		return 0, nil
	}

	slot, ok := m.readU32(bcPtr + m.abi.OffFuncBCAOTSlot)
	if !ok || slot == 0 {
		return 0, nil
	}

	entry := m.bySlot[slot]
	if entry == nil || entry.speculated || entry.owner.isClosed() || entry.tier1Slot != slot {
		return 0, nil
	}

	entry.speculated = true

	fn := entry.fn()
	if fn == nil || len(fn.Insts) > maxSpecCallerInsts || entry.icCount > maxSpecCallerICs {
		return 0, nil
	}

	rtPtr, ok := m.readU32(ctxPtr + m.abi.OffCtxRuntime)
	if !ok || rtPtr == 0 {
		return 0, nil
	}

	curEpoch, ok := m.readU32(rtPtr + m.abi.OffRTProtoEpoch)
	if !ok {
		return 0, nil
	}

	globalObjVal, ok := m.readU64(ctxPtr + m.abi.OffCtxGlobalObj)
	if !ok || globalObjVal < baseline.ObjectTagThreshold {
		return 0, nil
	}

	globalVarObjVal, ok := m.readU64(ctxPtr + m.abi.OffCtxGlobalVarObj)
	if !ok || globalVarObjVal < baseline.ObjectTagThreshold {
		return 0, nil
	}

	rctx := specReadCtx{
		m:               m,
		curEpoch:        curEpoch,
		globalObjPtr:    uint32(globalObjVal),
		globalVarObjPtr: uint32(globalVarObjVal),
	}

	fb := rctx.extractFeedback(bcPtr, entry, 0, make(map[uint32]bool))
	if fb == nil || !isFeedbackProfitable(fb) {
		return 0, nil
	}

	specOut, err := baseline.CompileSpeculative(fn, m.abi, entry.opt, fb)
	if err != nil {
		return 0, nil
	}

	if specOut.InlinedSites == 0 && specOut.SpecUnboxedFields < 2 {
		return 0, nil
	}

	mod, err := m.host.CompileModule(specOut.Wasm)
	if err != nil {
		return 0, nil
	}

	inst, err := m.host.Instantiate(mod)
	if err != nil {
		mod.Close()

		return 0, nil
	}

	wasmFn := inst.GetFunc(m.host.Store(), "f0")
	if wasmFn == nil {
		mod.Close()

		return 0, nil
	}

	slots, gen, err := m.host.Table().InstallFuncs([]*wasmtime.Func{wasmFn})
	if err != nil {
		mod.Close()

		return 0, nil
	}

	newSlot := slots[0]
	entry.specSlot = newSlot
	m.bySlot[newSlot] = entry
	entry.owner.addSpecArtifact(mod, newSlot, gen, specOut.InlinedSites, specOut.SpecUnboxedFields)

	return newSlot, specOut.InlinedCalleeBCs
}

func isFeedbackProfitable(fb *baseline.SpecFeedback) bool {
	if len(fb.Inlines) > 0 {
		return true
	}

	numFields := 0

	for _, f := range fb.Fields {
		if f.HolderPtr == 0 && (f.ValHint == baseline.ValHintInt ||
			f.ValHint == baseline.ValHintFloat64 ||
			f.ValHint == baseline.ValHintInt|baseline.ValHintFloat64) {
			numFields++
			if numFields >= 2 {
				return true
			}
		}
	}

	return false
}

type specReadCtx struct {
	m               *specManager
	curEpoch        uint32
	globalObjPtr    uint32
	globalVarObjPtr uint32
}

type rawICEntry struct {
	shapeID    uint32
	slotOffset uint32
	protoEpoch uint32
	holderPtr  uint32
}

func readMonoICEntry(icBytes []byte, icIdx int) (rawICEntry, bool) {
	off := icIdx * int(baseline.PropICSize)
	if off < 0 || off+int(baseline.PropICSize) > len(icBytes) {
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

func (rc *specReadCtx) extractFeedback(
	bcPtr uint32,
	entry *specEntry,
	depth int,
	visiting map[uint32]bool,
) *baseline.SpecFeedback {
	if visiting[bcPtr] {
		return nil
	}

	visiting[bcPtr] = true
	defer delete(visiting, bcPtr)

	sm := entry.ensureSiteMap()
	if sm == nil || sm.ICCount == 0 {
		return nil
	}

	icPtr, ok := rc.m.readU32(bcPtr + rc.m.abi.OffFuncBCAOTIC)
	if !ok || icPtr == 0 {
		return nil
	}

	icBytes, err := rc.m.host.Memory().Read(icPtr, uint32(sm.ICCount)*baseline.PropICSize)
	if err != nil {
		return nil
	}

	fb := &baseline.SpecFeedback{
		Fields:     make(map[int]baseline.SpecFieldFeedback),
		Inlines:    make(map[int]baseline.SpecInlineTarget),
		ProtoEpoch: rc.curEpoch,
	}

	for _, site := range sm.Sites {
		e0, ok := readMonoICEntry(icBytes, site.ICIndex)
		if !ok {
			continue
		}

		rc.recordSiteFeedback(fb, icBytes, site, e0, depth, visiting)
	}

	if len(fb.Fields) == 0 && len(fb.Inlines) == 0 {
		return nil
	}

	return fb
}

func (rc *specReadCtx) recordSiteFeedback(
	fb *baseline.SpecFeedback,
	icBytes []byte,
	site baseline.FuncSite,
	e0 rawICEntry,
	depth int,
	visiting map[uint32]bool,
) {
	switch site.Kind {
	case baseline.SiteGetField:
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

	case baseline.SitePutField:
		if e0.holderPtr == 0 {
			fb.Fields[site.ICIndex] = baseline.SpecFieldFeedback{
				ShapeID:    e0.shapeID,
				SlotOffset: e0.slotOffset,
			}
		}

	case baseline.SiteGetVar:
		fb.Fields[site.ICIndex] = baseline.SpecFieldFeedback{
			ShapeID:    e0.shapeID,
			SlotOffset: e0.slotOffset,
			ProtoEpoch: e0.protoEpoch,
			HolderPtr:  e0.holderPtr,
		}

		if site.CallInstIdx >= 0 && depth < 2 {
			if target, ok := rc.resolveGlobalInline(site, e0, depth, visiting); ok {
				fb.Inlines[site.CallInstIdx] = target
			}
		}

	case baseline.SiteGetField2:
		if e0.holderPtr == 0 {
			fb.Fields[site.ICIndex] = baseline.SpecFieldFeedback{
				ShapeID:    e0.shapeID,
				SlotOffset: e0.slotOffset,
			}
		} else if e0.protoEpoch == rc.curEpoch {
			fb.Fields[site.ICIndex] = baseline.SpecFieldFeedback{
				ShapeID:    e0.shapeID,
				SlotOffset: e0.slotOffset,
				ProtoEpoch: e0.protoEpoch,
				HolderPtr:  e0.holderPtr,
			}
		}

		if site.CallInstIdx >= 0 && depth < 2 {
			if target, ok := rc.resolveMethodInline(icBytes, site, e0, depth, visiting); ok {
				fb.Inlines[site.CallInstIdx] = target
			}
		}
	}
}

func (rc *specReadCtx) resolveMethodInline(
	icBytes []byte,
	site baseline.FuncSite,
	e0 rawICEntry,
	depth int,
	visiting map[uint32]bool,
) (baseline.SpecInlineTarget, bool) {
	if e0.holderPtr != 0 {
		// Prototype method lookup: read *(holder->prop + slot_offset).
		if e0.protoEpoch != rc.curEpoch {
			return baseline.SpecInlineTarget{}, false
		}

		fnVal, ok := rc.readObjPropValue(e0.holderPtr, e0.slotOffset)
		if !ok {
			return baseline.SpecInlineTarget{}, false
		}

		return rc.buildInlineTarget(
			baseline.InlineProtoMethod, site, e0, fnVal, 0, depth, visiting,
		)
	}

	// Own/static method lookup: walk global receiver chain (e.g. Strength.stronger).
	if len(site.ChainICs) < 2 {
		return baseline.SpecInlineTarget{}, false
	}

	fnVal, ok := rc.walkGlobalChain(icBytes, site.ChainICs)
	if !ok {
		return baseline.SpecInlineTarget{}, false
	}

	return rc.buildInlineTarget(
		baseline.InlineOwnMethod, site, e0, fnVal, 0, depth, visiting,
	)
}

func (rc *specReadCtx) resolveGlobalInline(
	site baseline.FuncSite,
	e0 rawICEntry,
	depth int,
	visiting map[uint32]bool,
) (baseline.SpecInlineTarget, bool) {
	gvShape, ok := rc.readObjShapeID(rc.globalVarObjPtr)
	if !ok || gvShape != e0.shapeID {
		return baseline.SpecInlineTarget{}, false
	}

	targetObj := rc.globalVarObjPtr
	globalObjShape := uint32(0)

	if e0.holderPtr == 0 {
		gShape, ok := rc.readObjShapeID(rc.globalObjPtr)
		if !ok || gShape != e0.protoEpoch {
			return baseline.SpecInlineTarget{}, false
		}

		targetObj = rc.globalObjPtr
		globalObjShape = gShape
	}

	fnVal, ok := rc.readObjPropValue(targetObj, e0.slotOffset)
	if !ok {
		return baseline.SpecInlineTarget{}, false
	}

	return rc.buildInlineTarget(
		baseline.InlineGlobalFunc, site, e0, fnVal, globalObjShape, depth, visiting,
	)
}

func (rc *specReadCtx) walkGlobalChain(icBytes []byte, chainICs []int) (uint64, bool) {
	// Link 0 is OpGetVar.
	gvIC, ok := readMonoICEntry(icBytes, chainICs[0])
	if !ok {
		return 0, false
	}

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

	for _, icIdx := range chainICs[1:] {
		if curVal < baseline.ObjectTagThreshold {
			return 0, false
		}

		objPtr := uint32(curVal)

		stepIC, ok := readMonoICEntry(icBytes, icIdx)
		if !ok {
			return 0, false
		}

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

func (rc *specReadCtx) buildInlineTarget(
	kind baseline.SpecInlineKind,
	site baseline.FuncSite,
	e0 rawICEntry,
	fnVal uint64,
	globalObjShape uint32,
	depth int,
	visiting map[uint32]bool,
) (baseline.SpecInlineTarget, bool) {
	if fnVal < baseline.ObjectTagThreshold {
		return baseline.SpecInlineTarget{}, false
	}

	fnObj := uint32(fnVal)

	classID, ok := rc.m.readU16(fnObj + rc.m.abi.OffObjClassID)
	if !ok || uint32(classID) != rc.m.abi.ClassBytecodeFunction {
		return baseline.SpecInlineTarget{}, false
	}

	calleeBC, ok := rc.m.readU32(fnObj + rc.m.abi.OffObjFuncBytecode)
	if !ok || calleeBC == 0 || visiting[calleeBC] {
		return baseline.SpecInlineTarget{}, false
	}

	calleeSlot, ok := rc.m.readU32(calleeBC + rc.m.abi.OffFuncBCAOTSlot)
	if !ok || calleeSlot == 0 {
		return baseline.SpecInlineTarget{}, false
	}

	calleeEntry := rc.m.bySlot[calleeSlot]
	if calleeEntry == nil || calleeEntry.owner.isClosed() {
		return baseline.SpecInlineTarget{}, false
	}

	calleeFn := calleeEntry.fn()
	if !baseline.IsInlineEligible(calleeFn) {
		return baseline.SpecInlineTarget{}, false
	}

	calleeFB := rc.extractFeedback(calleeBC, calleeEntry, depth+1, visiting)

	return baseline.SpecInlineTarget{
		Kind:           kind,
		CallInstIdx:    site.CallInstIdx,
		LookupInstIdx:  site.InstIdx,
		ShapeID:        e0.shapeID,
		SlotOffset:     e0.slotOffset,
		ProtoEpoch:     rc.curEpoch,
		HolderPtr:      e0.holderPtr,
		GlobalObjShape: globalObjShape,
		ExpectedFunc:   fnVal,
		CalleeBC:       calleeBC,
		Callee:         calleeFn,
		CalleeFeedback: calleeFB,
	}, true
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

func (m *specManager) readU64(addr uint32) (uint64, bool) {
	b, err := m.host.Memory().Read(addr, 8)
	if err != nil || len(b) < 8 {
		return 0, false
	}

	return binary.LittleEndian.Uint64(b), true
}
