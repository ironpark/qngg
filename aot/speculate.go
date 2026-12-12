package aot

import (
	"bytes"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ironpark/qngg/aot/internal/baseline"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmmod"
	"github.com/ironpark/qngg/internal/aotbridge"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

// EscapeStats reports cumulative escape-analysis and scalar-replacement
// diagnostics across speculated functions, Tier 1.5's and MIR O2's (M4d:
// its objects scalar-replaced, and those of them no frame state names as
// dead constructors), exposed only in tests via export_test.go.
type escapeStats struct {
	VirtualizedObjects       int64
	DeadCtorsElided          int64
	ModulesWithoutCtorImport int64
}

var specNoCtorImportCount atomic.Int64

func specEscapeStats() escapeStats {
	return escapeStats{
		VirtualizedObjects:       baseline.VirtualizedObjectCount() + o2VirtualObjects.Load(),
		DeadCtorsElided:          baseline.DeadCtorElidedCount() + o2DeadAllocs.Load(),
		ModulesWithoutCtorImport: specNoCtorImportCount.Load(),
	}
}

func feedbackHasCtorTemplate(fb *baseline.SpecFeedback) bool {
	if fb == nil {
		return false
	}

	for _, ct := range fb.Ctors {
		if ct.Template != nil || ct.CtorFn != nil {
			return true
		}
	}

	for _, arms := range fb.Inlines {
		for i := range arms {
			if feedbackHasCtorTemplate(arms[i].CalleeFeedback) {
				return true
			}
		}
	}

	return false
}

func recordBatchCtorElimination(items []baseline.SpecBatchItem, wasmBytes []byte) {
	if len(wasmBytes) == 0 {
		return
	}

	hasTpl := false

	for i := range items {
		if feedbackHasCtorTemplate(items[i].Feedback) {
			hasTpl = true

			break
		}
	}

	if hasTpl && !bytes.Contains(wasmBytes, []byte("qjs_rt_call_ctor")) {
		specNoCtorImportCount.Add(1)
	}
}

// DefaultSpeculateThreshold is the default number of Tier 1 calls a function
// with inline cache sites executes before triggering automatic Tier 1.5
// speculative recompilation (guarded small-method inlining, speculative
// numeric property unboxing, and intra-batch direct Wasm calls).
const DefaultSpeculateThreshold uint32 = 256

const (
	// syncSpeculateThresholdCutoff runs small-threshold configurations (such as
	// unit tests with SpeculateThreshold <= 16) synchronously so short test
	// loops upgrade deterministically without racing a background worker.
	syncSpeculateThresholdCutoff uint32 = 16

	// maxSpecCallerInsts and maxSpecCallerICs bound Tier 1.5 recompilation.
	// With Cranelift running off the JS thread in coalesced batches, larger hot
	// callers (such as RayTrace.rayTrace) can be specialized without stalling JS.
	maxSpecCallerInsts = 512
	maxSpecCallerICs   = 96

	// Async batch coalescing and re-poll tuning.
	batchQuietWindow       = 2 * time.Millisecond
	batchMaxCoalesceWindow = 6 * time.Millisecond
	workerIdleTimeout      = 2 * time.Second
	maxSpecBatchSize       = 48
	specJobQueueCap        = 96
	specReadyQueueCap      = 32
	maxDirectPromoteDepth  = 2
	maxDirectPromoteCount  = 16
	initialRePollBudget    = uint32(16)
	maxRePollBudget        = uint32(256)
)

func shouldUseSyncSpeculate(syncFlag bool, threshold uint32) bool {
	return syncFlag || (threshold > 0 && threshold <= syncSpeculateThresholdCutoff)
}

// specOwner receives newly compiled Tier 1.5 modules, slots, and metrics so
// Close() releases all Tier 1 and Tier 1.5 resources together.
type specOwner interface {
	addSpecModule(mod *wasmtime.Module, slots []uint32, gen uint64)
	recordSpecFunc(st specFuncStats)
	isClosed() bool
}

// specFuncStats are the metrics of one installed Tier 1.5 function.
type specFuncStats struct {
	inlined    int // guarded inline call sites
	unboxed    int // pure-prefix unboxed numeric field loads
	constShape int // property sites with a constant-shape fast path
	shapeReuse int // constant-shape sites reusing an earlier shape check
}

func specStatsOf(it baseline.SpecBatchFuncOutput) specFuncStats {
	return specFuncStats{
		inlined:    it.InlinedSites,
		unboxed:    it.SpecUnboxedFields,
		constShape: it.ConstShapeSites,
		shapeReuse: it.ShapeChecksReused,
	}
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

type specState uint8

const (
	specIdle specState = iota
	specQueued
	specReady
	specDone
)

type specEntry struct {
	owner     specOwner
	script    *specScript
	preIdx    int
	tier1Slot uint32
	specSlot  uint32
	icCount   uint32
	opt       baseline.Options
	syncMode  bool
	siteMap   *baseline.FuncSiteMap
	siteErr   bool

	state           specState
	rePollBudget    uint32
	readyStats      specFuncStats
	readyInlinedBCs []uint32
	readyChecks     []liveTargetCheck
	readyProtoEpoch uint32

	o2 o2EntryState // MIR O2's state of the function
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

// liveTargetCheckKind identifies how a resolved callee JSObject* is re-verified
// on the JS thread before installing an asynchronously compiled Tier 1.5 slot
// and passing its CalleeBC pointers to C for aot_inlined marking.
type liveTargetCheckKind uint8

const (
	checkProtoMethod liveTargetCheckKind = iota + 1
	checkGlobalFunc
	checkGlobalChain
	checkDelegatedInit
	checkDirectCall
)

type liveTargetCheck struct {
	kind           liveTargetCheckKind
	holderPtr      uint32
	slotOffset     uint32
	shapeID        uint32
	globalObjShape uint32
	chain          []rawICEntry
	expectedFunc   uint64
	calleeBC       uint32
	calleeEntry    *specEntry
	isCtor         bool
	isIntrinsic    bool
	expectedCFunc  uint64

	// Optional constructor prototype / delegated initializer verification.
	ctorShapeID     uint32
	protoSlotOffset uint32
	expectedProto   uint64
	initShapeID     uint32
	fnProto         uint32
	applySlotOffset uint32
	expectedApply   uint64
}

// specDirectCompanion carries an immutable snapshot of a direct-call callee
// co-compiled as a CompanionOnly fast-ABI helper inside the caller's batch so
// 1..4-way direct calls fire even before every callee arm independently hits
// SpeculateThreshold.
type specDirectCompanion struct {
	bcPtr     uint32
	tier1Slot uint32
	fn        *qjsbc.Func
	opt       baseline.Options
	fb        *baseline.SpecFeedback
	checks    []liveTargetCheck
	hasIntr   bool
}

// specJob is an immutable compilation request sent from the JS goroutine to
// the background Cranelift worker. The worker never reads linear memory, never
// touches wasmtime.Store/Table, and never mutates entry or owner.
type specJob struct {
	owner      specOwner
	entry      *specEntry
	bcPtr      uint32
	tier1Slot  uint32
	fn         *qjsbc.Func
	opt        baseline.Options
	fb         *baseline.SpecFeedback
	checks     []liveTargetCheck
	companions []specDirectCompanion
	protoEpoch uint32
	o2         *o2Input // MIR O2's input, nil without MIR O2
}

type specBatchItemResult struct {
	entry            *specEntry
	exportName       string
	inlinedSites     int
	intrinsicSites   int
	stats            specFuncStats
	directBatchCalls int
	inlinedCalleeBCs []uint32
	checks           []liveTargetCheck
	protoEpoch       uint32
	alt              bool   // compiled by MIR O2
	genCell          uint32 // its generation cell (O2), 0 if none
	fastExport       string // the export of its fast-ABI entry (O2), for its fast cell, or ""
}

type specBatchResult struct {
	owner     specOwner
	mod       *wasmtime.Module
	funcNames []string // names of mod's functions, for profiles
	itemSlots []uint32 // Tier 1 slots of the batch items, for profiles
	items     []specBatchItemResult
	declined  []*specEntry
}

// specManager coordinates Tier 1 -> Tier 1.5 speculative recompilation for one
// qngg.Runtime. All Store, Table, Memory, and entry mutations run exclusively
// on the Runtime's JS goroutine; Cranelift compilation of coalesced batches
// runs on a lazy background worker goroutine using only the thread-safe Engine.
type specManager struct {
	host           aotbridge.Host
	engine         *wasmtime.Engine
	abi            rtabi.ABI
	gen            uint64
	threshold      uint32
	bySlot         map[uint32]*specEntry
	owners         map[specOwner]bool
	builtinsLoaded bool
	builtins       map[uint64]baseline.SpecIntrinsicKind
	epochPools     map[uint32]*epochCellPool // by QJSAOTGConstTable address
	deoptState     uint32                    // QJSDeoptStress address (per-site deopt counts), 0 if none
	o2             bool                      // MIR O2 available to non-legacy bindings
	knobs          specKnobs                 // settings captured when the manager was made
	genCells       uint64                    // generation cells allocated (genCell keys)

	jobCh   chan specJob
	readyCh chan *specBatchResult
	stopCh  chan struct{}

	workerMu      sync.Mutex
	workerRunning bool
	stopped       bool
	workerDone    chan struct{}
}

var (
	specManagersMu sync.Mutex
	specManagers   = map[aotbridge.Table]*specManager{}
)

// Let direct-call feedback mature before the first asynchronous strict
// batch. Promoted callees still join their caller immediately. A runtime
// shared by several bindings keeps the lowest requested budget.
func speculateThreshold(n uint32, syncMode, legacy bool) uint32 {
	if n != 0 {
		return n
	}

	if !syncMode && !legacy && mirO2Enabled() {
		k := captureSpecKnobs()
		if k.o2Only() {
			return 4 * DefaultSpeculateThreshold
		}
	}

	return DefaultSpeculateThreshold
}

func getOrCreateSpecManager(
	host aotbridge.Host,
	abi rtabi.ABI,
	threshold uint32,
) (*specManager, error) {
	tbl := host.Table()
	gen := tbl.Generation()

	var staleMgr *specManager

	specManagersMu.Lock()

	mgr := specManagers[tbl]
	if mgr != nil && mgr.gen != gen {
		delete(specManagers, tbl)

		staleMgr = mgr
		mgr = nil
	}

	if mgr == nil {
		mgr = &specManager{
			host:      host,
			engine:    host.Engine(),
			abi:       abi,
			gen:       gen,
			threshold: threshold,
			bySlot:    make(map[uint32]*specEntry),
			owners:    make(map[specOwner]bool),
			jobCh:     make(chan specJob, specJobQueueCap),
			readyCh:   make(chan *specBatchResult, specReadyQueueCap),
			stopCh:    make(chan struct{}),
			knobs:     captureSpecKnobs(),
		}
		if mirO2Enabled() {
			mgr.o2 = true
			mgr.deoptState = deoptStressStateAddr(host)
		}

		specManagers[tbl] = mgr
	} else if threshold < mgr.threshold {
		mgr.threshold = threshold
	}

	specManagersMu.Unlock()

	if staleMgr != nil {
		staleMgr.shutdown()
	}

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
	syncMode, legacy bool,
) {
	if m == nil || len(funcs) == 0 || len(funcs) != len(slots) {
		return
	}

	// Copy options without SkipPreorder so background compilation never shares
	// a mutable map with the JS goroutine.
	opt.SkipPreorder = nil
	opt.EnableSpeculate = false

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
			syncMode:  syncMode,
			// Automatic and eager bindings can share one runtime manager.
			o2: o2EntryState{off: legacy, only: !legacy && m.o2 && m.knobs.o2Only()},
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
		m.shutdown()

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

	// Always drain completed background batches first on the JS goroutine.
	m.drainReadyBatches()

	slot, ok := m.readU32(bcPtr + m.abi.OffFuncBCAOTSlot)
	if !ok || slot == 0 {
		return 0, nil
	}

	entry := m.bySlot[slot]
	if entry == nil || entry.owner.isClosed() || entry.tier1Slot != slot {
		return 0, nil
	}

	if entry.state == specDone && entry.o2.live {
		// O2 code deopted too often and reverted the function to Tier 1,
		// re-arming its budget (OpDeoptCount).
		m.o2Invalidated(bcPtr, entry)
	}

	switch entry.state {
	case specDone:
		return 0, nil
	case specReady:
		return m.installReadyEntry(ctxPtr, bcPtr, entry)
	case specQueued:
		m.bumpRePollBudget(bcPtr, entry)

		return 0, nil
	default:
		return m.startSpeculate(ctxPtr, bcPtr, entry)
	}
}

func (m *specManager) installReadyEntry(ctxPtr, bcPtr uint32, entry *specEntry) (uint32, []uint32) {
	entry.state = specDone
	checks := entry.readyChecks
	inlinedBCs := entry.readyInlinedBCs
	entry.readyChecks = nil
	entry.readyInlinedBCs = nil

	if (len(inlinedBCs) > 0 || len(checks) > 0) &&
		!m.verifyLiveTargets(ctxPtr, entry.readyProtoEpoch, checks, inlinedBCs) {
		m.o2Unverified(entry)

		if entry.o2.retryInstall() {
			// Back off to 32 times the threshold (8,192 calls by default).
			budget := m.knobs.o2Policy.o2Rearm(m.threshold, o2MaxRecompiles+1)
			if m.writeU32(bcPtr+m.abi.OffFuncBCAOTSpecBudget, budget) {
				entry.state = specIdle
			}
		}

		return 0, nil
	}

	entry.owner.recordSpecFunc(entry.readyStats)
	entry.o2.live = entry.o2.ready
	m.installedGen(entry, entry.o2.readyGen)

	return entry.specSlot, inlinedBCs
}

func (m *specManager) bumpRePollBudget(bcPtr uint32, entry *specEntry) {
	if entry.rePollBudget == 0 {
		entry.rePollBudget = initialRePollBudget
	} else if entry.rePollBudget < maxRePollBudget {
		entry.rePollBudget = min(entry.rePollBudget*2, maxRePollBudget)
	}

	_ = m.writeU32(bcPtr+m.abi.OffFuncBCAOTSpecBudget, entry.rePollBudget)
}

func (m *specManager) startSpeculate(ctxPtr, bcPtr uint32, entry *specEntry) (uint32, []uint32) {
	if m.host.Table().Available() == 0 {
		entry.state = specDone

		return 0, nil
	}

	fn := entry.fn()
	if fn == nil || len(fn.Insts) > maxSpecCallerInsts || entry.icCount > maxSpecCallerICs {
		entry.state = specDone

		return 0, nil
	}

	rctx, ok := m.newReadCtx(ctxPtr, entry.owner)
	if !ok {
		entry.state = specDone

		return 0, nil
	}

	rctx.rootScript = entry.script
	rctx.rootBC = bcPtr
	rctx.o2Only = entry.o2.only
	rctx.collectCompanions = true
	rctx.syncMode = entry.syncMode

	fb, checks := rctx.extractFeedbackForShape(bcPtr, entry, 0, make(map[uint32]bool), 0)
	rctx.stripCallSpec(fb)
	o2 := rctx.o2Input(bcPtr, entry, fb)

	fb = withO2Feedback(fb, o2)
	if fb == nil {
		entry.state = specDone

		return 0, nil
	}

	if entry.syncMode {
		return m.compileSync(bcPtr, entry, fn, fb, rctx.companions, o2)
	}

	if !isAsyncCandidate(fb) && (o2 == nil || !o2Speculative(o2.fb)) {
		entry.state = specDone

		return 0, nil
	}

	if !m.enqueueSpecJob(bcPtr, entry, fn, fb, checks, rctx.companions, rctx.curEpoch, o2) {
		return 0, nil
	}

	// Proactively promote specIdle direct-call targets (1..4-way polymorphic
	// and monomorphic callees) into the same coalesced batch so callers and
	// callees co-compile as full first-class Tier 1.5 batch members sharing
	// intra-module fast-ABI direct calls.
	m.promoteDirectCallees(ctxPtr, entry.owner, rctx.directCallees)

	return 0, nil
}

type directCalleeRef struct {
	bcPtr uint32
	entry *specEntry
}

func (m *specManager) enqueueSpecJob(
	bcPtr uint32,
	entry *specEntry,
	fn *qjsbc.Func,
	fb *baseline.SpecFeedback,
	checks []liveTargetCheck,
	companions []specDirectCompanion,
	protoEpoch uint32,
	o2 *o2Input,
) bool {
	job := specJob{
		owner:      entry.owner,
		entry:      entry,
		bcPtr:      bcPtr,
		tier1Slot:  entry.tier1Slot,
		fn:         fn,
		opt:        entry.opt,
		fb:         fb,
		checks:     checks,
		companions: companions,
		protoEpoch: protoEpoch,
		o2:         o2,
	}

	select {
	case m.jobCh <- job:
		entry.state = specQueued
		entry.rePollBudget = initialRePollBudget
		_ = m.writeU32(bcPtr+m.abi.OffFuncBCAOTSpecBudget, entry.rePollBudget)
		m.ensureWorker()

		return true
	default:
		// Queue temporarily saturated: re-poll after a short budget.
		_ = m.writeU32(bcPtr+m.abi.OffFuncBCAOTSpecBudget, initialRePollBudget)

		return false
	}
}

func (m *specManager) promoteDirectCallees(ctxPtr uint32, owner specOwner, initial []directCalleeRef) {
	if len(initial) == 0 {
		return
	}

	type queueItem struct {
		ref   directCalleeRef
		depth int
	}

	queue := make([]queueItem, 0, len(initial))
	seen := make(map[uint32]bool, len(initial))

	for _, ref := range initial {
		if ref.bcPtr != 0 && !seen[ref.bcPtr] {
			seen[ref.bcPtr] = true
			queue = append(queue, queueItem{ref: ref, depth: 1})
		}
	}

	promoted := 0

	for len(queue) > 0 && promoted < maxDirectPromoteCount {
		cur := queue[0]
		queue = queue[1:]

		e := cur.ref.entry
		if e == nil || e.state != specIdle || e.syncMode || e.owner != owner || e.owner.isClosed() {
			continue
		}

		// Verify live bytecode is still bound to e.tier1Slot before inspecting ICs.
		liveSlot, ok := m.readU32(cur.ref.bcPtr + m.abi.OffFuncBCAOTSlot)
		if !ok || liveSlot != e.tier1Slot {
			continue
		}

		fn := e.fn()
		if fn == nil || len(fn.Insts) > maxSpecCallerInsts || e.icCount > maxSpecCallerICs {
			continue
		}

		rctx, ok := m.newReadCtx(ctxPtr, owner)
		if !ok {
			continue
		}

		rctx.rootScript = e.script
		rctx.rootBC = cur.ref.bcPtr
		rctx.o2Only = e.o2.only
		rctx.collectCompanions = true

		fb, checks := rctx.extractFeedbackForShape(cur.ref.bcPtr, e, 0, make(map[uint32]bool), 0)
		rctx.stripCallSpec(fb)
		o2 := rctx.o2Input(cur.ref.bcPtr, e, fb)

		if !m.enqueueSpecJob(cur.ref.bcPtr, e, fn, withO2Feedback(fb, o2), checks, rctx.companions, rctx.curEpoch, o2) {
			return
		}

		promoted++

		if cur.depth < maxDirectPromoteDepth {
			for _, next := range rctx.directCallees {
				if next.bcPtr != 0 && !seen[next.bcPtr] {
					seen[next.bcPtr] = true
					queue = append(queue, queueItem{ref: next, depth: cur.depth + 1})
				}
			}
		}
	}
}

func (m *specManager) compileSync(
	bcPtr uint32,
	entry *specEntry,
	fn *qjsbc.Func,
	fb *baseline.SpecFeedback,
	companions []specDirectCompanion,
	o2 *o2Input,
) (uint32, []uint32) {
	entry.state = specDone

	var (
		alt   func(*wasmmod.Module, string, *baseline.BatchCalls) (wasmmod.Func, bool)
		preps []*o2Prepared
	)

	var (
		genCell, fastCell uint32
		altFast           func(*wasmmod.Module, *baseline.BatchCalls, baseline.AltFastEntry) (wasmmod.Func, bool)
	)

	if o2 != nil && o2.members == nil {
		// (A synchronous compile's batch is the function and companions.)
		o2.members = map[uint32]bool{bcPtr: true}
	}

	p := m.o2Prepare(fn, o2, fb, entry.opt)
	if p == nil && entry.stayTier1(o2) {
		// O2 everywhere leaves it in Tier 1 (mir_o2_policy.go).
		return 0, nil
	}

	if p != nil {
		alt, preps, genCell = p.alt(&m.abi, entry.opt), []*o2Prepared{p}, o2.genCell
		if m.knobs.o2Fast {
			altFast = p.altFast(&m.abi, entry.opt)

			if o2.fastUsed {
				fastCell = o2.fastCell
			}
		}
	}

	if alt == nil && !isFeedbackProfitable(fb) && !hasSelfDirectCall(bcPtr, fb) && len(companions) == 0 {
		return 0, nil
	}

	syncItems := make([]baseline.SpecBatchItem, 0, 1+len(companions))
	syncItems = append(syncItems, baseline.SpecBatchItem{
		BC:          bcPtr,
		Tier1Slot:   entry.tier1Slot,
		Func:        fn,
		Opt:         entry.opt,
		Feedback:    fb,
		Alt:         alt,
		AltOnly:     entry.o2.only,
		AltGenCell:  genCell,
		AltFast:     altFast,
		AltFastCell: fastCell,
	})

	for _, comp := range companions {
		if comp.bcPtr == 0 || comp.bcPtr == bcPtr {
			continue
		}

		syncItems = append(syncItems, baseline.SpecBatchItem{
			BC:            comp.bcPtr,
			Tier1Slot:     comp.tier1Slot,
			Func:          comp.fn,
			Opt:           comp.opt,
			Feedback:      comp.fb,
			CompanionOnly: true,
		})
	}

	batchOut, err := baseline.CompileSpeculativeBatch(syncItems, m.abi)
	if err != nil || batchOut == nil || len(batchOut.Items) == 0 {
		return 0, nil
	}

	item := batchOut.Items[0]
	if !item.Alt && !isBatchItemProfitable(item) {
		return 0, nil
	}

	specGlobalConstSites.Add(int64(itemGlobalConsts(item, preps)))

	recordBatchCtorElimination(syncItems, batchOut.Wasm)

	t0 := time.Now()
	mod, err := m.host.CompileModule(batchOut.Wasm)

	specCompiles.add(batchOut, time.Since(t0), err)

	if err != nil {
		return 0, nil
	}

	dumpModule(batchOut.Wasm, mod)

	describeModule(m.host, mod, aotbridge.ModuleInfo{
		Kind:      profileKindSpec,
		FuncNames: batchOut.FuncNames,
		Labels: m.specBatchLabels(batchOut.FuncNames, map[string]*specEntry{item.ExportName: entry},
			batchItemSlots(syncItems)),
	})

	inst, err := m.host.Instantiate(mod)
	if err != nil {
		mod.Close()

		return 0, nil
	}

	wasmFn := inst.GetFunc(m.host.Store(), item.ExportName)
	if wasmFn == nil {
		mod.Close()

		return 0, nil
	}

	wasmFns := []*wasmtime.Func{wasmFn}
	if fast := inst.GetFunc(m.host.Store(), item.FastExport); item.FastExport != "" && fast != nil {
		wasmFns = append(wasmFns, fast)
	}

	slots, gen, err := m.host.Table().InstallFuncs(wasmFns)
	if err != nil {
		mod.Close()

		return 0, nil
	}

	entry.specSlot = slots[0]
	entry.o2.live = item.Alt
	entry.o2.readyFast = 0

	if len(slots) > 1 {
		entry.o2.readyFast = slots[1]
	}

	if item.Alt {
		m.installedGen(entry, genCell)
	} else {
		m.installedGen(entry, 0)
	}

	m.bySlot[entry.specSlot] = entry
	entry.owner.addSpecModule(mod, slots, gen)
	entry.readyStats = itemStats(item, preps)
	entry.owner.recordSpecFunc(entry.readyStats)

	return entry.specSlot, item.InlinedCalleeBCs
}

func (m *specManager) newReadCtx(ctxPtr uint32, owner specOwner) (specReadCtx, bool) {
	rtPtr, ok := m.readU32(ctxPtr + m.abi.OffCtxRuntime)
	if !ok || rtPtr == 0 {
		return specReadCtx{}, false
	}

	curEpoch, ok := m.readU32(rtPtr + m.abi.OffRTProtoEpoch)
	if !ok {
		return specReadCtx{}, false
	}

	globalObjVal, ok := m.readU64(ctxPtr + m.abi.OffCtxGlobalObj)
	if !ok || globalObjVal < rtabi.ObjectTagThreshold {
		return specReadCtx{}, false
	}

	globalVarObjVal, ok := m.readU64(ctxPtr + m.abi.OffCtxGlobalVarObj)
	if !ok || globalVarObjVal < rtabi.ObjectTagThreshold {
		return specReadCtx{}, false
	}

	if !m.builtinsLoaded {
		m.loadBuiltins()
	}

	return specReadCtx{
		m:               m,
		ctxPtr:          ctxPtr,
		rtPtr:           rtPtr,
		callerOwner:     owner,
		curEpoch:        curEpoch,
		globalObjPtr:    uint32(globalObjVal),
		globalVarObjPtr: uint32(globalVarObjVal),
	}, true
}

func (m *specManager) loadBuiltins() {
	m.builtinsLoaded = true

	bp, ok := m.host.(aotbridge.BuiltinFuncsProvider)
	if !ok {
		return
	}

	funcs, ok := bp.BuiltinFuncs()
	if !ok || len(funcs) == 0 {
		return
	}

	kinds := [...]struct {
		idx  int
		kind baseline.SpecIntrinsicKind
	}{
		{aotbridge.BuiltinMathSqrt, baseline.IntrinsicMathSqrt},
		{aotbridge.BuiltinMathAbs, baseline.IntrinsicMathAbs},
		{aotbridge.BuiltinMathFloor, baseline.IntrinsicMathFloor},
		{aotbridge.BuiltinMathCeil, baseline.IntrinsicMathCeil},
		{aotbridge.BuiltinMathTrunc, baseline.IntrinsicMathTrunc},
		{aotbridge.BuiltinMathMin, baseline.IntrinsicMathMin},
		{aotbridge.BuiltinMathMax, baseline.IntrinsicMathMax},
		{aotbridge.BuiltinMathImul, baseline.IntrinsicMathImul},
		{aotbridge.BuiltinArrayPush, baseline.IntrinsicArrayPush},
		{aotbridge.BuiltinArrayPop, baseline.IntrinsicArrayPop},
		{aotbridge.BuiltinFuncCall, baseline.IntrinsicFuncCall},
		{aotbridge.BuiltinStringCharCodeAt, baseline.IntrinsicStringCharCodeAt},
	}

	bm := make(map[uint64]baseline.SpecIntrinsicKind, len(kinds))
	for _, entry := range kinds {
		if entry.idx < len(funcs) && funcs[entry.idx] >= rtabi.ObjectTagThreshold {
			bm[funcs[entry.idx]] = entry.kind
		}
	}

	if len(bm) > 0 {
		m.builtins = bm
	}
}
