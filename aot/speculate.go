package aot

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ironpark/qngg/aot/internal/baseline"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/internal/aotbridge"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

// EscapeStats reports cumulative Tier 1.5 escape-analysis and scalar-replacement
// diagnostics across speculated functions.
type EscapeStats struct {
	// VirtualizedObjects is the total number of non-escaping constructor objects
	// scalar-replaced into Wasm locals by Tier 1.5 escape analysis.
	VirtualizedObjects int64
	// ModulesWithoutCtorImport counts Tier 1.5 modules compiled with verified
	// constructor templates whose emitted Wasm eliminated qjs_rt_call_ctor
	// completely (zero heap-allocation import).
	ModulesWithoutCtorImport int64
}

var specNoCtorImportCount atomic.Int64

// SpecEscapeStats returns cumulative Tier 1.5 escape-analysis diagnostics.
func SpecEscapeStats() EscapeStats {
	return EscapeStats{
		VirtualizedObjects:       baseline.VirtualizedObjectCount(),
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
	recordSpecFunc(inlined, unboxed int)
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
	readyInlined    int
	readyUnboxed    int
	readyInlinedBCs []uint32
	readyChecks     []liveTargetCheck
	readyProtoEpoch uint32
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
}

type specBatchItemResult struct {
	entry             *specEntry
	exportName        string
	inlinedSites      int
	intrinsicSites    int
	specUnboxedFields int
	directBatchCalls  int
	inlinedCalleeBCs  []uint32
	checks            []liveTargetCheck
	protoEpoch        uint32
}

type specBatchResult struct {
	owner    specOwner
	mod      *wasmtime.Module
	items    []specBatchItemResult
	declined []*specEntry
}

// specManager coordinates Tier 1 -> Tier 1.5 speculative recompilation for one
// qngg.Runtime. All Store, Table, Memory, and entry mutations run exclusively
// on the Runtime's JS goroutine; Cranelift compilation of coalesced batches
// runs on a lazy background worker goroutine using only the thread-safe Engine.
type specManager struct {
	host           aotbridge.Host
	engine         *wasmtime.Engine
	abi            baseline.ABI
	gen            uint64
	threshold      uint32
	bySlot         map[uint32]*specEntry
	owners         map[specOwner]bool
	builtinsLoaded bool
	builtins       map[uint64]baseline.SpecIntrinsicKind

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
	syncMode bool,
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

func (m *specManager) ensureWorker() {
	m.workerMu.Lock()
	if !m.stopped && !m.workerRunning {
		done := make(chan struct{})
		m.workerRunning = true
		m.workerDone = done

		go m.workerLoop(done)
	}
	m.workerMu.Unlock()
}

func (m *specManager) shutdown() {
	m.workerMu.Lock()
	if !m.stopped {
		m.stopped = true
		close(m.stopCh)
	}

	done := m.workerDone
	m.workerMu.Unlock()

	if done != nil {
		<-done
	}

	// Drain and close any unclaimed compiled modules left in readyCh.
	for {
		select {
		case res := <-m.readyCh:
			if res != nil && res.mod != nil {
				res.mod.Close()
			}
		default:
			return
		}
	}
}

func (m *specManager) workerLoop(done chan struct{}) {
	defer func() {
		m.workerMu.Lock()
		if m.workerRunning && m.workerDone == done {
			m.workerRunning = false

			close(done)
		}
		m.workerMu.Unlock()
	}()

	for {
		first, ok := m.waitForFirstJob(done)
		if !ok {
			return
		}

		batch := m.coalesceJobs(first)
		for _, group := range partitionJobsByOwner(batch) {
			if m.isStopping() {
				return
			}

			res := m.compileBatchAsync(group)
			if res == nil {
				continue
			}

			select {
			case m.readyCh <- res:
			case <-m.stopCh:
				if res.mod != nil {
					res.mod.Close()
				}

				return
			}
		}
	}
}

func (m *specManager) waitForFirstJob(done chan struct{}) (specJob, bool) {
	idle := time.NewTimer(workerIdleTimeout)
	defer idle.Stop()

	select {
	case <-m.stopCh:
		return specJob{}, false
	case first := <-m.jobCh:
		return first, true
	case <-idle.C:
		m.workerMu.Lock()
		select {
		case first := <-m.jobCh:
			m.workerMu.Unlock()

			return first, true
		default:
			if m.workerRunning && m.workerDone == done {
				m.workerRunning = false

				close(done)
			}
			m.workerMu.Unlock()

			return specJob{}, false
		}
	}
}

func (m *specManager) coalesceJobs(first specJob) []specJob {
	batch := make([]specJob, 1, min(maxSpecBatchSize, 16))
	batch[0] = first

	quietTimer := time.NewTimer(batchQuietWindow)
	defer quietTimer.Stop()

	maxTimer := time.NewTimer(batchMaxCoalesceWindow)
	defer maxTimer.Stop()

	for len(batch) < maxSpecBatchSize {
		select {
		case <-m.stopCh:
			return batch
		case next := <-m.jobCh:
			batch = append(batch, next)

			if !quietTimer.Stop() {
				select {
				case <-quietTimer.C:
				default:
				}
			}

			quietTimer.Reset(batchQuietWindow)
		case <-quietTimer.C:
			return batch
		case <-maxTimer.C:
			return batch
		}
	}

	return batch
}

func (m *specManager) isStopping() bool {
	select {
	case <-m.stopCh:
		return true
	default:
		return false
	}
}

func partitionJobsByOwner(batch []specJob) [][]specJob {
	if len(batch) <= 1 {
		return [][]specJob{batch}
	}

	var (
		groups [][]specJob
		index  = make(map[specOwner]int, 2)
	)

	for _, job := range batch {
		if gIdx, ok := index[job.owner]; ok {
			groups[gIdx] = append(groups[gIdx], job)

			continue
		}

		index[job.owner] = len(groups)
		groups = append(groups, []specJob{job})
	}

	return groups
}

func (m *specManager) compileBatchAsync(group []specJob) *specBatchResult {
	if len(group) == 0 {
		return nil
	}

	owner := group[0].owner

	items := buildBatchItems(group)

	batchOut, err := baseline.CompileSpeculativeBatch(items, m.abi)
	if err != nil || batchOut == nil || len(batchOut.Items) == 0 {
		return declineAllJobs(owner, group)
	}

	keptJobs, declined := selectProfitableBatchJobs(group, batchOut)
	if len(keptJobs) == 0 {
		return &specBatchResult{owner: owner, declined: declined}
	}

	if len(keptJobs) < len(group) {
		group = keptJobs
		items = buildBatchItems(group)

		batchOut, err = baseline.CompileSpeculativeBatch(items, m.abi)
		if err != nil || batchOut == nil || len(batchOut.Items) == 0 {
			return &specBatchResult{
				owner:    owner,
				declined: append(declined, jobEntries(group)...),
			}
		}
	}

	if len(batchOut.Wasm) == 0 || m.isStopping() {
		return &specBatchResult{
			owner:    owner,
			declined: append(declined, jobEntries(group)...),
		}
	}

	recordBatchCtorElimination(items, batchOut.Wasm)

	mod, err := wasmtime.NewModule(m.engine, batchOut.Wasm)
	if err != nil {
		return &specBatchResult{
			owner:    owner,
			declined: append(declined, jobEntries(group)...),
		}
	}

	regularBCs := make(map[uint32]bool, len(group))
	for _, job := range group {
		if job.bcPtr != 0 {
			regularBCs[job.bcPtr] = true
		}
	}

	compiled := make(map[int]bool, len(batchOut.Items))
	results := make([]specBatchItemResult, 0, len(batchOut.Items))

	for _, outItem := range batchOut.Items {
		job := group[outItem.ItemIndex]
		compiled[outItem.ItemIndex] = true

		keepIntr := outItem.IntrinsicSites > 0 || outItem.InlinedSites > 0

		results = append(results, specBatchItemResult{
			entry:             job.entry,
			exportName:        outItem.ExportName,
			inlinedSites:      outItem.InlinedSites,
			intrinsicSites:    outItem.IntrinsicSites,
			specUnboxedFields: outItem.SpecUnboxedFields,
			directBatchCalls:  outItem.DirectBatchCalls,
			inlinedCalleeBCs:  outItem.InlinedCalleeBCs,
			checks:            collectJobLiveChecks(job, regularBCs, outItem.InlinedCalleeBCs, keepIntr),
			protoEpoch:        job.protoEpoch,
		})
	}

	for i, job := range group {
		if !compiled[i] {
			declined = append(declined, job.entry)
		}
	}

	return &specBatchResult{
		owner:    owner,
		mod:      mod,
		items:    results,
		declined: declined,
	}
}

func buildBatchItems(group []specJob) []baseline.SpecBatchItem {
	items := make([]baseline.SpecBatchItem, 0, len(group))
	seenBC := make(map[uint32]bool, len(group))

	for _, job := range group {
		items = append(items, baseline.SpecBatchItem{
			BC:        job.bcPtr,
			Tier1Slot: job.tier1Slot,
			Func:      job.fn,
			Opt:       job.opt,
			Feedback:  job.fb,
		})

		if job.bcPtr != 0 {
			seenBC[job.bcPtr] = true
		}
	}

	for _, job := range group {
		for _, comp := range job.companions {
			if comp.bcPtr == 0 || seenBC[comp.bcPtr] {
				continue
			}

			seenBC[comp.bcPtr] = true
			items = append(items, baseline.SpecBatchItem{
				BC:            comp.bcPtr,
				Tier1Slot:     comp.tier1Slot,
				Func:          comp.fn,
				Opt:           comp.opt,
				Feedback:      comp.fb,
				CompanionOnly: true,
			})
		}
	}

	return items
}

func collectJobLiveChecks(
	job specJob,
	regularBCs map[uint32]bool,
	usedBCs []uint32,
	keepIntr bool,
) []liveTargetCheck {
	allChecks := job.checks

	if len(job.companions) > 0 && len(usedBCs) > 0 {
		used := make(map[uint32]bool, len(usedBCs))
		for _, bc := range usedBCs {
			used[bc] = true
		}

		copied := false

		for _, comp := range job.companions {
			if !used[comp.bcPtr] || regularBCs[comp.bcPtr] {
				continue
			}

			if comp.hasIntr {
				keepIntr = true
			}

			if len(comp.checks) > 0 {
				if !copied {
					allChecks = append([]liveTargetCheck(nil), job.checks...)
					copied = true
				}

				allChecks = append(allChecks, comp.checks...)
			}
		}
	}

	return filterLiveChecks(allChecks, usedBCs, keepIntr)
}

func selectProfitableBatchJobs(group []specJob, batchOut *baseline.SpecBatchOutput) ([]specJob, []*specEntry) {
	keepIdx := make([]bool, len(group))
	bcToIdx := make(map[uint32]int, len(group))

	for i, job := range group {
		if job.bcPtr != 0 {
			bcToIdx[job.bcPtr] = i
		}
	}

	for _, outItem := range batchOut.Items {
		if outItem.InlinedSites > 0 || outItem.IntrinsicSites > 0 ||
			outItem.SpecUnboxedFields >= 2 || outItem.DirectBatchCalls > 0 {
			keepIdx[outItem.ItemIndex] = true
		}
	}

	// Keep any batch member that is directly called by another kept member so
	// the caller's intra-batch direct Wasm `call` hits at runtime.
	changed := true
	for changed {
		changed = false

		for i, job := range group {
			if !keepIdx[i] || job.fb == nil {
				continue
			}

			if markDirectCallTargetsKept(job.fb, bcToIdx, keepIdx) {
				changed = true
			}
		}
	}

	kept := make([]specJob, 0, len(group))

	var declined []*specEntry

	for i, job := range group {
		if keepIdx[i] {
			kept = append(kept, job)
		} else {
			declined = append(declined, job.entry)
		}
	}

	return kept, declined
}

func markDirectCallTargetsKept(fb *baseline.SpecFeedback, bcToIdx map[uint32]int, keepIdx []bool) bool {
	changed := false

	for _, dt := range fb.DirectCalls {
		if targetIdx, ok := bcToIdx[dt.CalleeBC]; ok && !keepIdx[targetIdx] {
			keepIdx[targetIdx] = true
			changed = true
		}
	}

	for _, arms := range fb.PolyDirectCalls {
		for _, dt := range arms {
			if targetIdx, ok := bcToIdx[dt.CalleeBC]; ok && !keepIdx[targetIdx] {
				keepIdx[targetIdx] = true
				changed = true
			}
		}
	}

	return changed
}

func declineAllJobs(owner specOwner, group []specJob) *specBatchResult {
	return &specBatchResult{
		owner:    owner,
		declined: jobEntries(group),
	}
}

func jobEntries(group []specJob) []*specEntry {
	out := make([]*specEntry, len(group))
	for i, j := range group {
		out[i] = j.entry
	}

	return out
}

func filterLiveChecks(checks []liveTargetCheck, usedBCs []uint32, keepIntrinsics bool) []liveTargetCheck {
	if len(checks) == 0 || (len(usedBCs) == 0 && !keepIntrinsics) {
		return nil
	}

	used := make(map[uint32]bool, len(usedBCs))
	for _, bc := range usedBCs {
		used[bc] = true
	}

	filtered := make([]liveTargetCheck, 0, len(usedBCs))

	for _, chk := range checks {
		if (chk.isIntrinsic && keepIntrinsics) || (!chk.isIntrinsic && used[chk.calleeBC]) {
			filtered = append(filtered, chk)
		}
	}

	return filtered
}

func (m *specManager) drainReadyBatches() {
	for {
		select {
		case res := <-m.readyCh:
			m.applyBatchResult(res)
		default:
			return
		}
	}
}

func (m *specManager) applyBatchResult(res *specBatchResult) {
	if res == nil {
		return
	}

	for _, entry := range res.declined {
		if entry != nil && entry.state == specQueued {
			entry.state = specDone
		}
	}

	if res.mod == nil {
		return
	}

	if res.owner.isClosed() || m.host.Table().Generation() != m.gen {
		res.mod.Close()
		markBatchItemsDone(res.items)

		return
	}

	avail := m.host.Table().Available()
	if avail == 0 {
		res.mod.Close()
		markBatchItemsDone(res.items)

		return
	}

	toInstall := make([]specBatchItemResult, 0, min(len(res.items), avail))
	for _, it := range res.items {
		if it.entry == nil || it.entry.state != specQueued || it.entry.owner.isClosed() {
			continue
		}

		if len(toInstall) >= avail {
			it.entry.state = specDone

			continue
		}

		toInstall = append(toInstall, it)
	}

	if len(toInstall) == 0 {
		res.mod.Close()

		return
	}

	inst, err := m.host.Instantiate(res.mod)
	if err != nil {
		res.mod.Close()
		markBatchItemsDone(toInstall)

		return
	}

	st := m.host.Store()
	wasmFuncs := make([]*wasmtime.Func, len(toInstall))

	for i, it := range toInstall {
		fn := inst.GetFunc(st, it.exportName)
		if fn == nil {
			res.mod.Close()
			markBatchItemsDone(toInstall)

			return
		}

		wasmFuncs[i] = fn
	}

	slots, gen, err := m.host.Table().InstallFuncs(wasmFuncs)
	if err != nil {
		res.mod.Close()
		markBatchItemsDone(toInstall)

		return
	}

	res.owner.addSpecModule(res.mod, slots, gen)

	for i, it := range toInstall {
		slot := slots[i]
		entry := it.entry
		entry.specSlot = slot
		entry.readyInlined = it.inlinedSites
		entry.readyUnboxed = it.specUnboxedFields
		entry.readyInlinedBCs = it.inlinedCalleeBCs
		entry.readyChecks = it.checks
		entry.readyProtoEpoch = it.protoEpoch
		entry.state = specReady
		m.bySlot[slot] = entry
	}
}

func markBatchItemsDone(items []specBatchItemResult) {
	for _, it := range items {
		if it.entry != nil && it.entry.state == specQueued {
			it.entry.state = specDone
		}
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

	switch entry.state {
	case specDone:
		return 0, nil
	case specReady:
		return m.installReadyEntry(ctxPtr, entry)
	case specQueued:
		m.bumpRePollBudget(bcPtr, entry)

		return 0, nil
	default:
		return m.startSpeculate(ctxPtr, bcPtr, entry)
	}
}

func (m *specManager) installReadyEntry(ctxPtr uint32, entry *specEntry) (uint32, []uint32) {
	entry.state = specDone
	checks := entry.readyChecks
	inlinedBCs := entry.readyInlinedBCs
	entry.readyChecks = nil
	entry.readyInlinedBCs = nil

	if (len(inlinedBCs) > 0 || len(checks) > 0) &&
		!m.verifyLiveTargets(ctxPtr, entry.readyProtoEpoch, checks, inlinedBCs) {
		return 0, nil
	}

	entry.owner.recordSpecFunc(entry.readyInlined, entry.readyUnboxed)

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
	rctx.collectCompanions = true
	rctx.syncMode = entry.syncMode

	fb, checks := rctx.extractFeedbackForShape(bcPtr, entry, 0, make(map[uint32]bool), 0)
	if fb == nil {
		entry.state = specDone

		return 0, nil
	}

	if entry.syncMode {
		return m.compileSync(bcPtr, entry, fn, fb, rctx.companions)
	}

	if !isAsyncCandidate(fb) {
		entry.state = specDone

		return 0, nil
	}

	if !m.enqueueSpecJob(bcPtr, entry, fn, fb, checks, rctx.companions, rctx.curEpoch) {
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
		rctx.collectCompanions = true

		fb, checks := rctx.extractFeedbackForShape(cur.ref.bcPtr, e, 0, make(map[uint32]bool), 0)
		if !m.enqueueSpecJob(cur.ref.bcPtr, e, fn, fb, checks, rctx.companions, rctx.curEpoch) {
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
) (uint32, []uint32) {
	entry.state = specDone

	if !isFeedbackProfitable(fb) && !hasSelfDirectCall(bcPtr, fb) && len(companions) == 0 {
		return 0, nil
	}

	syncItems := make([]baseline.SpecBatchItem, 0, 1+len(companions))
	syncItems = append(syncItems, baseline.SpecBatchItem{
		BC:        bcPtr,
		Tier1Slot: entry.tier1Slot,
		Func:      fn,
		Opt:       entry.opt,
		Feedback:  fb,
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
	if item.InlinedSites == 0 && item.IntrinsicSites == 0 && item.SpecUnboxedFields < 2 && item.DirectBatchCalls == 0 {
		return 0, nil
	}

	recordBatchCtorElimination(syncItems, batchOut.Wasm)

	mod, err := m.host.CompileModule(batchOut.Wasm)
	if err != nil {
		return 0, nil
	}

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

	slots, gen, err := m.host.Table().InstallFuncs([]*wasmtime.Func{wasmFn})
	if err != nil {
		mod.Close()

		return 0, nil
	}

	newSlot := slots[0]
	entry.specSlot = newSlot
	m.bySlot[newSlot] = entry
	entry.owner.addSpecModule(mod, slots, gen)
	entry.owner.recordSpecFunc(item.InlinedSites, item.SpecUnboxedFields)

	return newSlot, item.InlinedCalleeBCs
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
	if !ok || globalObjVal < baseline.ObjectTagThreshold {
		return specReadCtx{}, false
	}

	globalVarObjVal, ok := m.readU64(ctxPtr + m.abi.OffCtxGlobalVarObj)
	if !ok || globalVarObjVal < baseline.ObjectTagThreshold {
		return specReadCtx{}, false
	}

	if !m.builtinsLoaded {
		m.loadBuiltins()
	}

	return specReadCtx{
		m:               m,
		ctxPtr:          ctxPtr,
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
	}

	bm := make(map[uint64]baseline.SpecIntrinsicKind, len(kinds))
	for _, entry := range kinds {
		if entry.idx < len(funcs) && funcs[entry.idx] >= baseline.ObjectTagThreshold {
			bm[funcs[entry.idx]] = entry.kind
		}
	}

	if len(bm) > 0 {
		m.builtins = bm
	}
}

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
	default:
		return false
	}

	if !ok || fnVal != chk.expectedFunc || fnVal < baseline.ObjectTagThreshold {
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
	if !ok || initVal != chk.expectedFunc || initVal < baseline.ObjectTagThreshold {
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
		if curVal < baseline.ObjectTagThreshold {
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
	if len(fb.Inlines) > 0 || len(fb.Intrinsics) > 0 {
		return true
	}

	return hasAtLeastTwoNumericFields(fb)
}

func isAsyncCandidate(fb *baseline.SpecFeedback) bool {
	return len(fb.Inlines) > 0 || len(fb.DirectCalls) > 0 || len(fb.PolyDirectCalls) > 0 ||
		len(fb.Intrinsics) > 0 || hasAtLeastTwoNumericFields(fb)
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
	m                 *specManager
	ctxPtr            uint32
	callerOwner       specOwner
	rootScript        *specScript
	rootBC            uint32
	curEpoch          uint32
	globalObjPtr      uint32
	globalVarObjPtr   uint32
	collectCompanions bool
	syncMode          bool
	companions        []specDirectCompanion
	directCallees     []directCalleeRef
	seenCompanionBC   map[uint32]bool
}

func (rc *specReadCtx) recordDirectCompanion(res resolvedCallee) {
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

func (rc *specReadCtx) recordSiteFeedback(
	fb *baseline.SpecFeedback,
	icBytes []byte,
	site baseline.FuncSite,
	e0 rawICEntry,
	depth int,
	visiting map[uint32]bool,
) []liveTargetCheck {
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

		if site.CallInstIdx >= 0 && depth <= 2 {
			return rc.recordGlobalCallSite(fb, site, e0, depth, visiting)
		}

	case baseline.SiteInstanceof:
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
	if fnVal < baseline.ObjectTagThreshold {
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
		if curVal < baseline.ObjectTagThreshold {
			return 0, nil, false
		}

		objPtr := uint32(curVal)

		stepIC, ok := readMonoICEntry(icBytes, icIdx)
		if !ok {
			return 0, nil, false
		}

		chain = append(chain, stepIC)

		sid, ok := rc.readObjShapeID(objPtr)
		if !ok || sid != stepIC.shapeID {
			return 0, nil, false
		}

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
