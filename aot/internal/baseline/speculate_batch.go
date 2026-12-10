package baseline

import (
	"fmt"
	"slices"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

// maxInlinedCalleeBCs matches the fixed buffer capacity of inlined_buf in
// internal/qjswasm/aot_rt.c:qjs_rt_speculate. Every CalleeBC referenced by a
// Tier 1.5 function (either via guarded inlining or an intra-batch direct Wasm
// call) must fit within this cap so C marks cb->aot_inlined = 1 for GC/ABA
// proto_epoch invalidation.
const maxInlinedCalleeBCs = 32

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
}

// SpecBatchItem describes one hot function to compile inside a coalesced
// multi-function Tier 1.5 Wasm module.
type SpecBatchItem struct {
	BC        uint32        // live JSFunctionBytecode* of this function
	Tier1Slot uint32        // current Tier 1 aot_slot of this function
	Func      *qjsbc.Func   // decoded bytecode
	Opt       Options       // baseline options (EnableSpeculate is forced false)
	Feedback  *SpecFeedback // live IC feedback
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
	DirectBatchCalls  int      // call sites lowered to intra-batch direct Wasm `call`
	InlinedCalleeBCs  []uint32 // unique live CalleeBC pointers to mark aot_inlined = 1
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
	argcKey       int // 0..3 for fixed arity, -1 for varargs (>=4)
}

type resolvedBatchDirectCall struct {
	targetFuncIdx uint32
	target        SpecDirectCallTarget
	tier1Slot     uint32
	strict        bool
}

type batchCompileCtx struct {
	bcToFuncIdx     map[uint32]uint32
	bcToTier1Slot   map[uint32]uint32
	bcToStrict      map[uint32]bool
	bcToFastABI     map[uint32]fastABISpec
	helperCache     map[batchDirectCallKey]uint32
	lazyFrameHelper lazyFrameHelperCache
}

type preparedFastTarget struct {
	prepIdx int
	spec    fastABISpec
}

// CompileSpeculativeBatch compiles a batch of hot functions into ONE shared
// Tier 1.5 Wasm module exporting "f0".."f{k-1}". Functions share one VMContext,
// one JIT code buffer, and one set of internal helpers ($call0..$call3), and
// monomorphic call sites targeting another function in the same batch lower to
// guarded direct Wasm `call` instructions (skipping call_indirect + table lookup).
func CompileSpeculativeBatch(items []SpecBatchItem, abi ABI) (*SpecBatchOutput, error) {
	if err := abi.Validate(); err != nil {
		return nil, err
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

func collectNonInlinedDirectCallBCs(prepared []preparedBatchItem, abi *ABI) map[uint32]bool {
	targetedBCs := make(map[uint32]bool, len(prepared))

	for _, p := range prepared {
		if p.item.Feedback == nil || len(p.item.Feedback.DirectCalls) == 0 {
			continue
		}

		var inlinedSites map[int]*preparedInline
		if len(p.item.Feedback.Inlines) > 0 {
			inlinedSites, _ = prepareSpecInlinesWithABI(p.cfg, p.item.Feedback, abi)
		}

		for callIdx, dt := range p.item.Feedback.DirectCalls {
			if dt.CalleeBC == 0 {
				continue
			}

			if _, alreadyInlined := inlinedSites[callIdx]; alreadyInlined {
				continue
			}

			targetedBCs[dt.CalleeBC] = true
		}
	}

	return targetedBCs
}

func compilePreparedSpecBatch(prepared []preparedBatchItem, abi *ABI) (*SpecBatchOutput, int) {
	bctx := &batchCompileCtx{
		bcToFuncIdx:   make(map[uint32]uint32, len(prepared)),
		bcToTier1Slot: make(map[uint32]uint32, len(prepared)),
		bcToStrict:    make(map[uint32]bool, len(prepared)),
		bcToFastABI:   make(map[uint32]fastABISpec, len(prepared)),
		helperCache:   make(map[batchDirectCallKey]uint32),
	}

	targetedBCs := collectNonInlinedDirectCallBCs(prepared, abi)

	mod := &wasmModule{}
	fastTargets := make([]preparedFastTarget, 0, len(prepared))

	for idx, p := range prepared {
		if p.item.BC == 0 || p.item.Tier1Slot == 0 || p.item.Func.VarRefCount != 0 {
			continue
		}

		// Only the first entry for a given BC is registered if duplicates exist.
		if _, exists := bctx.bcToFuncIdx[p.item.BC]; !exists {
			bctx.bcToFuncIdx[p.item.BC] = uint32(idx)
			bctx.bcToTier1Slot[p.item.BC] = p.item.Tier1Slot
			bctx.bcToStrict[p.item.BC] = p.item.Func.Strict

			if targetedBCs[p.item.BC] {
				spec := analyzeFastABI(p.cfg, abi, p.item.BC)
				if spec.eligible {
					spec.extraIdx = mod.addExtraHelper(wasmFunc{})
					bctx.bcToFastABI[p.item.BC] = spec
					fastTargets = append(fastTargets, preparedFastTarget{prepIdx: idx, spec: spec})
				}
			}
		}
	}

	out := &SpecBatchOutput{
		Items: make([]SpecBatchFuncOutput, 0, len(prepared)),
	}
	out.Funcs = make([]CompiledFunc, 0, len(prepared))

	for idx, p := range prepared {
		opt := p.item.Opt
		opt.EnableSpeculate = false
		exportName := fmt.Sprintf("f%d", idx)

		wf, metrics, err := compileFuncSpecWithBatch(mod, p.cfg, abi, opt, exportName, p.item.Feedback, bctx, p.item.BC, nil)
		if err != nil {
			return nil, idx
		}

		mod.funcs = append(mod.funcs, wf)
		out.Funcs = append(out.Funcs, CompiledFunc{
			PreorderIndex: p.itemIdx,
			ExportName:    exportName,
			Name:          "<spec>",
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
			DirectBatchCalls:  metrics.directBatchCalls,
			InlinedCalleeBCs:  metrics.inlinedBCs,
		})
	}

	for _, ft := range fastTargets {
		p := prepared[ft.prepIdx]
		opt := p.item.Opt
		opt.EnableSpeculate = false

		wfFast, err := compileFuncFastABI(mod, p.cfg, abi, opt, p.item.Feedback, bctx, ft.spec, &bctx.lazyFrameHelper)
		if err != nil {
			return nil, ft.prepIdx
		}

		mod.extraHelpers[ft.spec.extraIdx] = wfFast
	}

	wasmBytes, imports := mod.encode()
	out.Wasm = wasmBytes
	out.Imports = imports
	out.NeedMemory = mod.needMemory
	out.NeedStackPointer = mod.needSP
	out.NeedTable = mod.needTable

	return out, -1
}

// prepareBatchDirectCalls resolves monomorphic non-inlined call sites whose
// callee is co-compiled in the same batch, while respecting maxInlinedCalleeBCs
// so every referenced CalleeBC is guaranteed to be marked aot_inlined = 1 by C.
func (fc *funcCompiler) prepareBatchDirectCalls(inlinedBCs []uint32) ([]uint32, int) {
	if fc.batchCtx == nil || fc.spec == nil || len(fc.spec.DirectCalls) == 0 || !fc.abi.hasDirectCall() {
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
	callIdxs := make([]int, 0, len(fc.spec.DirectCalls))
	for callIdx := range fc.spec.DirectCalls {
		callIdxs = append(callIdxs, callIdx)
	}

	slices.Sort(callIdxs)

	resolved := make(map[int]resolvedBatchDirectCall)

	for _, callIdx := range callIdxs {
		if _, alreadyInlined := fc.specInlines[callIdx]; alreadyInlined {
			continue
		}

		dt := fc.spec.DirectCalls[callIdx]
		if dt.CalleeBC == 0 || dt.ExpectedFunc < ObjectTagThreshold {
			continue
		}

		targetFuncIdx, ok := fc.batchCtx.bcToFuncIdx[dt.CalleeBC]
		if !ok {
			continue
		}

		tier1Slot := dt.Tier1Slot
		if tier1Slot == 0 {
			tier1Slot = fc.batchCtx.bcToTier1Slot[dt.CalleeBC]
		}

		if tier1Slot == 0 {
			continue
		}

		if !bcSet[dt.CalleeBC] {
			if len(inlinedBCs) >= maxInlinedCalleeBCs {
				continue
			}

			bcSet[dt.CalleeBC] = true
			inlinedBCs = append(inlinedBCs, dt.CalleeBC)
		}

		resolved[callIdx] = resolvedBatchDirectCall{
			targetFuncIdx: targetFuncIdx,
			target:        dt,
			tier1Slot:     tier1Slot,
			strict:        fc.batchCtx.bcToStrict[dt.CalleeBC],
		}
	}

	if len(resolved) == 0 {
		return inlinedBCs, 0
	}

	fc.batchDirectCalls = resolved

	return inlinedBCs, len(resolved)
}
