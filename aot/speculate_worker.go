package aot

import (
	"time"

	"github.com/ironpark/qngg/aot/internal/baseline"
	"github.com/ironpark/qngg/internal/aotbridge"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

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

// specBatchObserver, if set, sees every asynchronous speculative batch
// module compiled, with the time Wasmtime took (measurements).
var specBatchObserver func(
	m *specManager, group []specJob, items []baseline.SpecBatchItem,
	out *baseline.SpecBatchOutput, cranelift time.Duration,
)

func (m *specManager) compileBatchAsync(group []specJob) *specBatchResult {
	if len(group) == 0 {
		return nil
	}

	owner := group[0].owner

	// (O2 everywhere leaves in Tier 1 the functions it declines.)
	group, items, preps, o2Declined := m.o2BatchItems(group)
	if len(group) == 0 {
		return &specBatchResult{owner: owner, declined: o2Declined}
	}

	batchOut, err := baseline.CompileSpeculativeBatch(items, m.abi)
	if err != nil || batchOut == nil || len(batchOut.Items) == 0 {
		res := declineAllJobs(owner, group)
		res.declined = append(res.declined, o2Declined...)

		return res
	}

	keptJobs, declined := selectProfitableBatchJobs(group, batchOut, preps)
	declined = append(declined, o2Declined...)

	if len(keptJobs) == 0 {
		return &specBatchResult{owner: owner, declined: declined}
	}

	if len(keptJobs) < len(group) {
		var o2More []*specEntry

		group, items, preps, o2More = m.o2BatchItems(keptJobs)
		declined = append(declined, o2More...)

		if len(group) == 0 {
			return &specBatchResult{owner: owner, declined: declined}
		}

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

	t0 := time.Now()
	mod, err := wasmtime.NewModule(m.engine, batchOut.Wasm)

	specCompiles.add(batchOut, time.Since(t0), err)

	if specBatchObserver != nil {
		specBatchObserver(m, group, items, batchOut, time.Since(t0))
	}

	if err != nil {
		return &specBatchResult{
			owner:    owner,
			declined: append(declined, jobEntries(group)...),
		}
	}

	dumpModule(batchOut.Wasm, mod)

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

		// (O2 code guards its inlined and intrinsic callees itself.)
		keepIntr := !outItem.Alt && (outItem.IntrinsicSites > 0 || outItem.InlinedSites > 0)

		results = append(results, specBatchItemResult{
			entry:            job.entry,
			exportName:       outItem.ExportName,
			inlinedSites:     outItem.InlinedSites,
			intrinsicSites:   outItem.IntrinsicSites,
			stats:            itemStats(outItem, preps),
			directBatchCalls: outItem.DirectBatchCalls,
			inlinedCalleeBCs: outItem.InlinedCalleeBCs,
			checks:           collectJobLiveChecks(job, regularBCs, outItem.InlinedCalleeBCs, keepIntr),
			protoEpoch:       job.protoEpoch,
			alt:              outItem.Alt,
			genCell:          itemGenCell(outItem, job),
			fastExport:       outItem.FastExport,
		})
	}

	for i, job := range group {
		if !compiled[i] {
			declined = append(declined, job.entry)
		}
	}

	return &specBatchResult{
		owner:     owner,
		mod:       mod,
		funcNames: batchOut.FuncNames,
		itemSlots: batchItemSlots(items),
		items:     results,
		declined:  declined,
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

func selectProfitableBatchJobs(
	group []specJob, batchOut *baseline.SpecBatchOutput, preps []*o2Prepared,
) ([]specJob, []*specEntry) {
	keepIdx := make([]bool, len(group))
	bcToIdx := make(map[uint32]int, len(group))

	for i, job := range group {
		if job.bcPtr != 0 {
			bcToIdx[job.bcPtr] = i
		}
	}

	for _, outItem := range batchOut.Items {
		if outItem.Alt || isBatchItemProfitable(outItem) {
			keepIdx[outItem.ItemIndex] = true

			specGlobalConstSites.Add(int64(itemGlobalConsts(outItem, preps)))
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

	exports := make(map[string]*specEntry, len(toInstall))
	for _, it := range toInstall {
		exports[it.exportName] = it.entry
	}

	describeModule(m.host, res.mod, aotbridge.ModuleInfo{
		Kind:      profileKindSpec,
		FuncNames: res.funcNames,
		Labels:    m.specBatchLabels(res.funcNames, exports, res.itemSlots),
	})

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

	fastAt := m.fastExports(inst, toInstall, &wasmFuncs)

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
		entry.readyStats = it.stats
		entry.readyInlinedBCs = it.inlinedCalleeBCs
		entry.readyChecks = it.checks
		entry.readyProtoEpoch = it.protoEpoch
		entry.o2.ready = it.alt
		entry.o2.readyGen = it.genCell
		entry.o2.readyFast = 0

		if k := fastAt[i]; k > 0 {
			entry.o2.readyFast = slots[k]
		}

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
