package baseline

import (
	"fmt"
	"slices"
	"strconv"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmmod"
)

// maxInlinedCalleeBCs matches the fixed buffer capacity of inlined_buf in
// internal/qjswasm/aot_rt.c:qjs_rt_speculate. Every CalleeBC referenced by a
// Tier 1.5 function (either via guarded inlining or an intra-batch direct Wasm
// call) must fit within this cap so C marks cb->aot_inlined = 1 for GC/ABA
// proto_epoch invalidation.
const maxInlinedCalleeBCs = 32

// maxPolyDirectArms caps the number of distinct ExpectedFunc arms dispatched
// inline at a polymorphic intra-batch fast-ABI direct call site.
const maxPolyDirectArms = 4

// SpecDirectCallTarget describes a monomorphic AOT callee observed at an
// OpCall* / OpTailCall* site that was not inlined (for example because it is
// larger than maxInlineInsts, contains loops, or is recursive). When the
// callee is co-compiled in the same CompileSpeculativeBatch module, the call
// site lowers to a guarded direct Wasm `call` bypassing call_indirect and
// __indirect_function_table lookup.
type SpecDirectCallTarget struct {
	CallInstIdx  int    // CFG inst index of OpCall* / OpTailCall*
	ExpectedFunc uint64 // expected NaN-boxed JSValue of the callee function object
	CalleeBC     uint32 // live JSFunctionBytecode* (marked aot_inlined = 1 by C)
	Tier1Slot    uint32 // callee's Tier 1 aot_slot (guards Tier 1.5 active state)
	ProtoEpoch   uint32 // expected rt->proto_epoch when feedback was sampled
	EpochCell    uint32 // epoch cell address, or 0 to compare with ProtoEpoch
}

// SpecBatchItem describes one hot function to compile inside a coalesced
// multi-function Tier 1.5 Wasm module.
type SpecBatchItem struct {
	BC            uint32        // live JSFunctionBytecode* of this function
	Tier1Slot     uint32        // current Tier 1 aot_slot of this function
	Func          *qjsbc.Func   // decoded bytecode
	Opt           Options       // baseline options (EnableSpeculate is forced false)
	Feedback      *SpecFeedback // live IC feedback
	CompanionOnly bool          // internal fn_fast helper only (not exported, no spec deopt)
	// Alt, if non-nil, is offered the function before baseline compiles
	// it: when it reports ok it has compiled it into m with export name
	// exportName (the IC layout of baseline's), and the batch uses that.
	// calls gives it direct calls to the batch's functions. (MIR O2, see
	// aot/mir_o2.go.)
	Alt func(m *wasmmod.Module, exportName string, calls *BatchCalls) (wasmmod.Func, bool)
	// AltOnly drops this member and rebuilds the batch if Alt fails.
	AltOnly bool
	// AltGenCell is the address of the generation cell of the code Alt
	// compiles: a word that is non-zero while that code may be called
	// directly (its compile may be replaced by another of the same
	// function, whose code is the one to call). 0: none (only Tier 1.5
	// calls the function directly).
	AltGenCell uint32
	// AltFast, if non-nil, compiles the fast-ABI entry of the function
	// when Alt compiled it and the batch calls it directly (alt_fast.go);
	// calls is Alt's. When it reports false, baseline compiles the entry.
	AltFast func(m *wasmmod.Module, calls *BatchCalls, e AltFastEntry) (wasmmod.Func, bool)
	// AltFastCell is the address of the function's fast cell, or 0
	// (alt_fast.go). With a fast cell, the function gets a fast-ABI entry
	// even when the batch does not call it: older modules may.
	AltFastCell uint32
}

// SpecBatchFuncOutput reports per-function compilation metrics within a
// compiled speculative batch.
type SpecBatchFuncOutput struct {
	ItemIndex         int      // index into the input []SpecBatchItem slice
	ExportName        string   // Wasm export name ("f0", "f1", ...)
	ICCount           uint32   // number of IC slots
	InlinedSites      int      // guarded small-method inline sites
	IntrinsicSites    int      // verified C builtin intrinsic sites
	SpecUnboxedFields int      // pure-prefix speculatively unboxed numeric loads
	SpecMonoSites     int      // monomorphic IC sites observed
	ConstShapeSites   int      // property sites with a constant-shape fast path (ic_const.go)
	ShapeChecksReused int      // constant-shape sites reusing an earlier check of their receiver
	GlobalConstSites  int      // global variable reads compiled as constants
	DirectBatchCalls  int      // call sites lowered to intra-batch direct Wasm `call`
	InlinedCalleeBCs  []uint32 // unique live CalleeBC pointers to mark aot_inlined = 1
	Alt               bool     // compiled by SpecBatchItem.Alt (no baseline metrics)
	// FastExport exports the fast-ABI entry AltFast compiled, for the
	// fast cell (SpecBatchItem.AltFastCell), or is "".
	FastExport string
}

// SpecBatchOutput is the compiled single-module result for a batch of hot
// Tier 1.5 functions sharing one Wasm module, VMContext, and internal helpers.
type SpecBatchOutput struct {
	Output

	Items []SpecBatchFuncOutput
}

type preparedBatchItem struct {
	itemIdx int
	item    SpecBatchItem
	cfg     *funcCFG
}

type batchDirectCallKey struct {
	targetFuncIdx uint32
	expectedFunc  uint64
	calleeBC      uint32
	tier1Slot     uint32
	protoEpoch    uint32
	epochCell     uint32
	argcKey       int // 0..3 for fixed arity, -1 for varargs (>=4)
}

type resolvedBatchDirectCall struct {
	targetFuncIdx uint32
	target        SpecDirectCallTarget
	tier1Slot     uint32
	strict        bool
	isCompanion   bool
	genCell       uint32 // the target's generation cell (Alt), or 0
	fastCell      uint32 // the target's fast cell (Alt), or 0
}

type batchCompileCtx struct {
	bcToFuncIdx       map[uint32]uint32
	bcToTier1Slot     map[uint32]uint32
	bcToStrict        map[uint32]bool
	bcToFastABI       map[uint32]fastABISpec
	bcIsCompanion     map[uint32]bool
	companionExtraBCs map[uint32][]uint32
	helperCache       map[batchDirectCallKey]uint32
	lazyFrameHelper   lazyFrameHelperCache
	// bcToGenCell maps the functions Alt compiles to their generation
	// cells (SpecBatchItem.AltGenCell).
	bcToGenCell map[uint32]uint32
	// bcToFastCell maps them to their fast cells (AltFastCell).
	bcToFastCell map[uint32]uint32
}

type preparedFastTarget struct {
	prepIdx   int
	spec      fastABISpec
	companion bool
	// alt: an Alt member's entry, which AltFast may compile (done).
	alt, done bool
}

// CompileSpeculativeBatch compiles a batch of hot functions into ONE shared
// Tier 1.5 Wasm module exporting "f0".."f{k-1}". Functions share one VMContext,
// one JIT code buffer, and one set of internal helpers ($call0..$call3), and
// monomorphic call sites targeting another function in the same batch lower to
// guarded direct Wasm `call` instructions (skipping call_indirect + table lookup).
func CompileSpeculativeBatch(items []SpecBatchItem, abi rtabi.ABI) (*SpecBatchOutput, error) {
	if err := abi.Validate(); err != nil {
		return nil, err //nolint:wrapcheck // rtabi errors already carry the "baseline:" prefix
	}

	if len(items) == 0 {
		return &SpecBatchOutput{}, nil
	}

	prepared := make([]preparedBatchItem, 0, len(items))

	for i, it := range items {
		if it.Func == nil {
			continue
		}

		if reason, _ := unsupportedReason(it.Func); reason != "" {
			continue
		}

		cfg, err := buildCFG(it.Func)
		if err != nil {
			continue
		}

		if err := VerifyRefcount(cfg); err != nil {
			continue
		}

		prepared = append(prepared, preparedBatchItem{
			itemIdx: i,
			item:    it,
			cfg:     cfg,
		})
	}

	if len(prepared) == 0 {
		return &SpecBatchOutput{}, nil
	}

	// Retry loop handles the rare case where an individual function exceeds
	// maxBaselineLocals after inlining: drop that item and rebuild with
	// consistent 0..k-1 module function indices.
	for len(prepared) > 0 {
		out, failedIdx := compilePreparedSpecBatch(prepared, &abi)
		if failedIdx < 0 {
			return out, nil
		}

		prepared = slices.Delete(prepared, failedIdx, failedIdx+1)
	}

	return &SpecBatchOutput{}, nil
}

func inlinedExpectedFuncs(prep *preparedInline) map[uint64]bool {
	if prep == nil {
		return nil
	}

	if len(prep.polyArms) > 0 {
		m := make(map[uint64]bool, len(prep.polyArms))
		for _, arm := range prep.polyArms {
			if arm.target.ExpectedFunc != 0 {
				m[arm.target.ExpectedFunc] = true
			}
		}

		return m
	}

	if prep.target.ExpectedFunc != 0 {
		return map[uint64]bool{prep.target.ExpectedFunc: true}
	}

	return nil
}

func collectNonInlinedDirectCallBCs(prepared []preparedBatchItem, abi *rtabi.ABI) map[uint32]bool {
	targetedBCs := make(map[uint32]bool, len(prepared))

	for _, p := range prepared {
		if p.item.CompanionOnly || p.item.Feedback == nil {
			continue
		}

		fb := p.item.Feedback
		if len(fb.DirectCalls) == 0 && len(fb.PolyDirectCalls) == 0 {
			continue
		}

		// Alt's direct calls (BatchCalls) are fast-ABI calls too, except
		// at the sites Tier 1.5 would inline.
		var inlinedSites map[int]*preparedInline
		if len(fb.Inlines) > 0 {
			inlinedSites, _ = prepareSpecInlinesWithABI(p.cfg, fb, abi)
		}

		addTarget := func(callIdx int, dt SpecDirectCallTarget) {
			if dt.CalleeBC == 0 {
				return
			}

			if prep, alreadyInlined := inlinedSites[callIdx]; alreadyInlined {
				if inlinedFuncs := inlinedExpectedFuncs(prep); inlinedFuncs[dt.ExpectedFunc] {
					return
				}
			}

			targetedBCs[dt.CalleeBC] = true
		}

		for callIdx, dt := range fb.DirectCalls {
			addTarget(callIdx, dt)
		}

		for callIdx, arms := range fb.PolyDirectCalls {
			for _, dt := range arms {
				addTarget(callIdx, dt)
			}
		}
	}

	return targetedBCs
}

func registerBatchFastTargets(
	bctx *batchCompileCtx,
	mod *wasmModule,
	prepared []preparedBatchItem,
	targetedBCs map[uint32]bool,
	abi *rtabi.ABI,
) []preparedFastTarget {
	fastTargets := make([]preparedFastTarget, 0, len(prepared))
	modFuncIdx := uint32(0)

	// Register regular (exported) batch members first so they always take
	// precedence over CompanionOnly entries for the same CalleeBC.
	for idx, p := range prepared {
		if p.item.CompanionOnly {
			continue
		}

		// Code Alt compiles is a direct call target with a generation
		// cell; its fast-ABI entry is AltFast's (alt_fast.go).
		alt := p.item.Alt != nil
		if p.item.BC != 0 && p.item.Tier1Slot != 0 && p.item.Func.VarRefCount == 0 && (!alt || p.item.AltGenCell != 0) {
			if _, exists := bctx.bcToFuncIdx[p.item.BC]; !exists {
				bctx.bcToFuncIdx[p.item.BC] = modFuncIdx
				bctx.bcToTier1Slot[p.item.BC] = p.item.Tier1Slot
				bctx.bcToStrict[p.item.BC] = p.item.Func.Strict

				if alt {
					bctx.bcToGenCell[p.item.BC] = p.item.AltGenCell
					bctx.bcToFastCell[p.item.BC] = p.item.AltFastCell
				}

				if targetedBCs[p.item.BC] || alt && p.item.AltFastCell != 0 {
					if spec := memberFastSpec(p, abi); spec.eligible {
						spec.extraIdx = mod.AddExtraHelper(wasmmod.Func{})
						bctx.bcToFastABI[p.item.BC] = spec
						fastTargets = append(fastTargets, preparedFastTarget{prepIdx: idx, spec: spec, alt: alt})
					}
				}
			}
		}

		modFuncIdx++
	}

	// Register CompanionOnly fast-ABI helpers for targeted callees not already
	// present as regular batch items.
	for idx, p := range prepared {
		if ft, ok := registerCompanionFastTarget(bctx, mod, idx, p, targetedBCs, abi); ok {
			fastTargets = append(fastTargets, ft)
		}
	}

	return fastTargets
}

func registerCompanionFastTarget(
	bctx *batchCompileCtx,
	mod *wasmModule,
	idx int,
	p preparedBatchItem,
	targetedBCs map[uint32]bool,
	abi *rtabi.ABI,
) (preparedFastTarget, bool) {
	if !p.item.CompanionOnly || p.item.BC == 0 || p.item.Tier1Slot == 0 || p.item.Func.VarRefCount != 0 {
		return preparedFastTarget{}, false
	}

	if !targetedBCs[p.item.BC] || p.item.Opt.DisableFastABI {
		return preparedFastTarget{}, false
	}

	if _, exists := bctx.bcToFuncIdx[p.item.BC]; exists {
		return preparedFastTarget{}, false
	}

	if _, exists := bctx.bcToFastABI[p.item.BC]; exists {
		return preparedFastTarget{}, false
	}

	spec := analyzeFastABI(p.cfg, abi, p.item.BC)
	if !spec.eligible {
		return preparedFastTarget{}, false
	}

	spec.extraIdx = mod.AddExtraHelper(wasmmod.Func{})
	bctx.bcToFastABI[p.item.BC] = spec
	bctx.bcToTier1Slot[p.item.BC] = p.item.Tier1Slot
	bctx.bcToStrict[p.item.BC] = p.item.Func.Strict
	bctx.bcIsCompanion[p.item.BC] = true

	if p.item.Feedback != nil && len(p.item.Feedback.Inlines) > 0 {
		compInlines, _ := prepareSpecInlinesWithABI(p.cfg, p.item.Feedback, abi)
		if extra := collectInlinedBCs(compInlines); len(extra) > 0 {
			bctx.companionExtraBCs[p.item.BC] = extra
		}
	}

	return preparedFastTarget{prepIdx: idx, spec: spec, companion: true}, true
}

func compilePreparedSpecBatch(prepared []preparedBatchItem, abi *rtabi.ABI) (*SpecBatchOutput, int) {
	bctx := &batchCompileCtx{
		bcToFuncIdx:       make(map[uint32]uint32, len(prepared)),
		bcToTier1Slot:     make(map[uint32]uint32, len(prepared)),
		bcToStrict:        make(map[uint32]bool, len(prepared)),
		bcToFastABI:       make(map[uint32]fastABISpec, len(prepared)),
		bcIsCompanion:     make(map[uint32]bool),
		companionExtraBCs: make(map[uint32][]uint32),
		helperCache:       make(map[batchDirectCallKey]uint32),
		bcToGenCell:       make(map[uint32]uint32),
		bcToFastCell:      make(map[uint32]uint32),
	}

	targetedBCs := collectNonInlinedDirectCallBCs(prepared, abi)
	mod := &wasmModule{}
	fastTargets := registerBatchFastTargets(bctx, mod, prepared, targetedBCs, abi)

	out := &SpecBatchOutput{
		Items: make([]SpecBatchFuncOutput, 0, len(prepared)),
	}
	out.Funcs = make([]CompiledFunc, 0, len(prepared))

	for idx, p := range prepared {
		if p.item.CompanionOnly {
			continue
		}

		opt := p.item.Opt
		opt.EnableSpeculate = false
		exportName := fmt.Sprintf("f%d", len(mod.Funcs))

		if p.item.Alt != nil {
			calls := newBatchCalls(mod, abi, bctx, p.item.BC, p.item.Opt)
			if wf, ok := p.item.Alt(&mod.Module, exportName, calls); ok {
				fastExport := compileAltFast(mod, p, idx, fastTargets, calls, exportName)

				mod.Funcs = append(mod.Funcs, wf)
				out.Funcs = append(out.Funcs, CompiledFunc{
					PreorderIndex: p.itemIdx, ExportName: exportName, Name: specFuncName,
					ICCount: uint32(p.cfg.icCount), Reducible: true,
				})
				out.Items = append(out.Items, SpecBatchFuncOutput{
					ItemIndex: p.itemIdx, ExportName: exportName, ICCount: uint32(p.cfg.icCount), Alt: true,
					DirectBatchCalls: calls.Sites(), InlinedCalleeBCs: calls.Pinned(),
					InlinedSites: calls.inlined, IntrinsicSites: calls.intrinsics, FastExport: fastExport,
				})

				continue
			}
		}

		if p.item.AltOnly {
			return nil, idx
		}

		wf, metrics, err := compileFuncSpecWithBatch(mod, p.cfg, abi, opt, exportName, p.item.Feedback, bctx, p.item.BC, nil)
		if err != nil {
			return nil, idx
		}

		mod.Funcs = append(mod.Funcs, wf)
		out.Funcs = append(out.Funcs, CompiledFunc{
			PreorderIndex: p.itemIdx,
			ExportName:    exportName,
			Name:          specFuncName,
			ICCount:       uint32(p.cfg.icCount),
			Reducible:     p.cfg.reducible,
		})
		out.Items = append(out.Items, SpecBatchFuncOutput{
			ItemIndex:         p.itemIdx,
			ExportName:        exportName,
			ICCount:           uint32(p.cfg.icCount),
			InlinedSites:      metrics.inlinedSites,
			IntrinsicSites:    metrics.intrinsicSites,
			SpecUnboxedFields: metrics.specUnboxedFields,
			SpecMonoSites:     metrics.specMonoSites,
			ConstShapeSites:   metrics.constShapeSites,
			ShapeChecksReused: metrics.shapeChecksReused,
			GlobalConstSites:  metrics.globalConstSites,
			DirectBatchCalls:  metrics.directBatchCalls,
			InlinedCalleeBCs:  metrics.inlinedBCs,
		})
	}

	for _, ft := range fastTargets {
		if ft.done {
			continue
		}

		p := prepared[ft.prepIdx]
		opt := p.item.Opt
		opt.EnableSpeculate = false

		fb := p.item.Feedback
		if ft.alt {
			// AltFast declined: an entry without speculation (the batch
			// neither pins nor checks the callees Tier 1.5 feedback names
			// for an Alt member).
			fb = nil
		}

		wfFast, err := compileFuncFastABI(
			mod, p.cfg, abi, opt, fb, bctx, ft.spec, &bctx.lazyFrameHelper, ft.companion,
		)
		if err != nil {
			return nil, ft.prepIdx
		}

		wfFast.Debug = "item" + strconv.Itoa(p.itemIdx) + ".fast"
		mod.ExtraHelpers[ft.spec.extraIdx] = wfFast
	}

	wasmBytes, imports, names := mod.Encode()
	out.Wasm = wasmBytes
	out.Imports = imports
	out.FuncNames = names
	out.NeedMemory = mod.NeedMemory
	out.NeedStackPointer = mod.NeedSP
	out.NeedTable = mod.NeedTable

	return out, -1
}

// prepareBatchDirectCalls resolves monomorphic and 2..4-way polymorphic
// non-inlined call sites whose callees are co-compiled in the same batch, while
// respecting maxInlinedCalleeBCs so every referenced CalleeBC is guaranteed to
// be marked aot_inlined = 1 by C.
func (fc *funcCompiler) prepareBatchDirectCalls(inlinedBCs []uint32) ([]uint32, int) {
	if fc.batchCtx == nil || fc.spec == nil || !fc.abi.HasDirectCall() {
		return inlinedBCs, 0
	}

	if len(fc.spec.DirectCalls) == 0 && len(fc.spec.PolyDirectCalls) == 0 {
		return inlinedBCs, 0
	}

	if fc.abi.OffRTProtoEpoch == 0 {
		return inlinedBCs, 0
	}

	bcSet := make(map[uint32]bool, len(inlinedBCs))
	for _, bc := range inlinedBCs {
		bcSet[bc] = true
	}

	// Iterate in deterministic call-instruction order so Wasm output is
	// completely reproducible.
	callIdxSet := make(map[int]bool, len(fc.spec.DirectCalls)+len(fc.spec.PolyDirectCalls))
	for callIdx := range fc.spec.DirectCalls {
		callIdxSet[callIdx] = true
	}

	for callIdx := range fc.spec.PolyDirectCalls {
		callIdxSet[callIdx] = true
	}

	callIdxs := make([]int, 0, len(callIdxSet))
	for callIdx := range callIdxSet {
		callIdxs = append(callIdxs, callIdx)
	}

	slices.Sort(callIdxs)

	resolved := make(map[int][]resolvedBatchDirectCall)

	for _, callIdx := range callIdxs {
		var arms []resolvedBatchDirectCall

		arms, inlinedBCs = fc.resolveDirectCallSiteArms(callIdx, bcSet, inlinedBCs)
		if len(arms) > 0 {
			resolved[callIdx] = arms
		}
	}

	if len(resolved) == 0 {
		return inlinedBCs, 0
	}

	fc.batchDirectCalls = resolved

	return inlinedBCs, len(resolved)
}

func (fc *funcCompiler) resolveDirectCallSiteArms(
	callIdx int,
	bcSet map[uint32]bool,
	inlinedBCs []uint32,
) ([]resolvedBatchDirectCall, []uint32) {
	cands := fc.directCallCandidatesAt(callIdx)
	if len(cands) == 0 {
		return nil, inlinedBCs
	}

	inlinedFuncs := inlinedExpectedFuncs(fc.specInlines[callIdx])
	seenFunc := make(map[uint64]bool, len(cands))
	arms := make([]resolvedBatchDirectCall, 0, min(len(cands), maxPolyDirectArms))

	for _, dt := range cands {
		if len(arms) >= maxPolyDirectArms {
			break
		}

		if dt.CalleeBC == 0 || dt.ExpectedFunc < rtabi.ObjectTagThreshold ||
			inlinedFuncs[dt.ExpectedFunc] || seenFunc[dt.ExpectedFunc] {
			continue
		}

		arm, ok := fc.resolveBatchDirectArm(dt)
		if !ok {
			continue
		}

		newBCs := fc.collectNewDirectArmBCs(dt.CalleeBC, arm.isCompanion, bcSet)
		if len(inlinedBCs)+len(newBCs) > maxInlinedCalleeBCs {
			continue
		}

		for _, bc := range newBCs {
			bcSet[bc] = true
			inlinedBCs = append(inlinedBCs, bc)
		}

		seenFunc[dt.ExpectedFunc] = true

		arms = append(arms, arm)
	}

	return arms, inlinedBCs
}

func (fc *funcCompiler) directCallCandidatesAt(callIdx int) []SpecDirectCallTarget {
	if arms := fc.spec.PolyDirectCalls[callIdx]; len(arms) > 0 {
		return arms
	}

	if dt, ok := fc.spec.DirectCalls[callIdx]; ok {
		return []SpecDirectCallTarget{dt}
	}

	return nil
}

func (fc *funcCompiler) resolveBatchDirectArm(dt SpecDirectCallTarget) (resolvedBatchDirectCall, bool) {
	isComp := fc.batchCtx.bcIsCompanion[dt.CalleeBC]

	var targetFuncIdx uint32

	if isComp {
		if spec, ok := fc.batchCtx.bcToFastABI[dt.CalleeBC]; !ok || !spec.eligible {
			return resolvedBatchDirectCall{}, false
		}
	} else {
		var ok bool

		targetFuncIdx, ok = fc.batchCtx.bcToFuncIdx[dt.CalleeBC]
		if !ok {
			return resolvedBatchDirectCall{}, false
		}
	}

	tier1Slot := dt.Tier1Slot
	if tier1Slot == 0 {
		tier1Slot = fc.batchCtx.bcToTier1Slot[dt.CalleeBC]
	}

	if tier1Slot == 0 {
		return resolvedBatchDirectCall{}, false
	}

	return resolvedBatchDirectCall{
		targetFuncIdx: targetFuncIdx,
		target:        dt,
		tier1Slot:     tier1Slot,
		strict:        fc.batchCtx.bcToStrict[dt.CalleeBC],
		isCompanion:   isComp,
		genCell:       fc.batchCtx.bcToGenCell[dt.CalleeBC],
		fastCell:      fc.batchCtx.bcToFastCell[dt.CalleeBC],
	}, true
}

func (fc *funcCompiler) collectNewDirectArmBCs(calleeBC uint32, isComp bool, bcSet map[uint32]bool) []uint32 {
	var added []uint32

	add := func(bc uint32) {
		if bc != 0 && !bcSet[bc] && !slices.Contains(added, bc) {
			added = append(added, bc)
		}
	}

	add(calleeBC)

	if isComp {
		for _, bc := range fc.batchCtx.companionExtraBCs[calleeBC] {
			add(bc)
		}
	}

	return added
}
