# M7 dependency inventory at eacf0e0

A means shared with MIR, B means removable compiler code, C means a legacy
assertion or comparison. Mixed files need a split. The old directory totals
43,303 lines including tests.

## Inside aot/internal/baseline

* A. abi.go wraps rtabi manifest hashes. compile.go owns prefiltering,
  parallel compilation, ordered assembly and binding metadata. cfg.go,
  verify.go and speculate.go provide instruction numbering, IC sites, call
  pairing and feedback. batch_calls.go, alt_fast.go, direct_abi.go and
  speculate_batch.go allocate helpers, preserve pins, guard direct calls
  and implement generation and fast cells. ctor_inline.go, inline.go,
  inline_sites.go and related analysis identify inline candidates and
  constructor templates. O2 uses these decisions even in strict mode.
* A/B. Strict batches still request compileFuncFastABI for companion
  copies and declined fast entries. Their feedback is nil. The generic
  body needs CFG, type and borrow analysis, RC, loopver*, array, IC, call,
  ops*, emit and frame code. Changing that lowering changes the module
  bytes. Only the internal fast signature needs to survive.
* B. Standalone Tier 1, speculative exports, deopt_stress.go's baseline
  spiller, pure_prefix.go restart checks, speculative unboxing, constant
  IC emission, inline emission, escape materialization and intrinsic
  lowering. Preserve analysis where used for call selection. MIR owns
  deopt, ownership verification, guards, escape and intrinsic emission.
* C. The package tests pin byte sequences, the compiler digest, CFG,
  verifier, representations and legacy specialization. Keep independent
  shared analysis coverage and MIR's codegen fingerprint.

## Consumers

A covers the public EvalBaseline family, BaselineBinding, BaselineConfig,
TieredConfig, EnableTierUp, WithAOT, stats, profiles, dumps and cache.
Retain these names. Consider terminology changes separately. M6 automatic
array kernels always use MIR. Explicit Tier 2 stays on ir.
B covers WithLegacyBaseline, both LegacyBaseline fields, off/baseline,
baseline-first o2, and Tier 1.5 policy fallback. The manager, worker,
epoch checks, constructor verification and watched globals supply O2 too.
C covers legacy mode and key tests, mixed-tier experiments and legacy
optimization counts. Keep JS results, leak, mutation, exception, invalidation
and resume checks. The separate benchmarks module only uses public APIs.

### Direct imports and symbols

* A/B `aot/baseline.go` CompiledFunc, Options
* A/C `aot/baseline_cache_test.go` Compile, CompiledFunc, CompilerVersion, Options, RuntimeManifestHash
* A/B `aot/cache.go` Compile, CompiledFunc, CompilerVersion, DeoptStressManifestHash, Options, RuntimeManifestHash, SkippedFunc
* A/C `aot/deopt_stress_e3_test.go` Compile, DeoptStressReport, Options
* A/C `aot/internal/mir/build/sites_test.go` InspectFuncSites
* A/C `aot/internal/mir/build/states_test.go` Compile, Options, Output
* A `aot/internal/mir/func.go`
* A/B `aot/mir.go` Options
* A/C `aot/mir_deopt_measure_test.go` Compile, Options
* A/C `aot/mir_measure_test.go` Compile, Options
* A/C `aot/mir_o0_corpus_test.go` Compile, Options
* A/B `aot/mir_o2.go` BatchCalls, FastTarget, FuncSiteMap, HasVersionedLoops, InlinedCall, InlinedCalls, Options, SpecBatchFuncOutput, SpecBatchItem, SpecBatchOutput, SpecFeedback
* A/C `aot/mir_o2_admit_bisect_test.go` SpecBatchItem, SpecBatchOutput
* A/C `aot/mir_o2_cost_test.go` CompileSpeculativeBatch, SpecBatchItem, SpecBatchOutput
* A/B `aot/mir_o2_escape.go` CtorFieldArg, CtorFieldArgOrConst, CtorFieldConst, SpecCtorTarget, SpecFeedback
* A/B `aot/mir_o2_fastabi.go` AltFastEntry, BatchCalls, Options, SpecBatchItem, SpecFeedback
* A/B `aot/mir_o2_feedback.go` FuncSite, IntrinsicMathMax, IntrinsicMathMin, SpecFeedback, SpecIntrinsicTarget
* A/B `aot/mir_o2_inline.go` BatchCalls, CFuncSigFunc, CFuncSigProto, CProtoFF, CProtoFFF, FuncSiteMap, InlinedCall, InlinedCalls, IntrinsicArrayPop, IntrinsicArrayPush, IntrinsicCFuncFF, IntrinsicCFuncFFF, IntrinsicFuncCall, IntrinsicMathAbs, IntrinsicMathCeil, IntrinsicMathFloor, IntrinsicMathMax, IntrinsicMathMin, IntrinsicMathSqrt, IntrinsicMathTrunc, IntrinsicStringCharCodeAt, SpecBatchFuncOutput, SpecBatchItem, SpecDirectCallTarget, SpecFeedback, SpecInlineTarget, SpecIntrinsicKind, SpecIntrinsicTarget
* A/B `aot/mir_o2_policy.go` BatchCalls, Options, SpecBatchItem, SpecFeedback
* A/C `aot/mir_o2_policy_measure_test.go` CompileSpeculativeBatch, SpecBatchFuncOutput, SpecBatchItem, SpecBatchOutput, SpecFeedback
* A/C `aot/mir_test.go` Compile, CompilerVersion, Options, RuntimeManifestHash
* A `aot/profile.go` CompiledFunc, Output, SpecBatchItem
* A/B `aot/speculate.go` AltFastEntry, BatchCalls, CompileSpeculativeBatch, CompiledFunc, DeadCtorElidedCount, FuncSiteMap, InspectFuncSites, IntrinsicArrayPop, IntrinsicArrayPush, IntrinsicFuncCall, IntrinsicMathAbs, IntrinsicMathCeil, IntrinsicMathFloor, IntrinsicMathImul, IntrinsicMathMax, IntrinsicMathMin, IntrinsicMathSqrt, IntrinsicMathTrunc, IntrinsicStringCharCodeAt, Options, SpecBatchFuncOutput, SpecBatchItem, SpecFeedback, SpecIntrinsicKind, VirtualizedObjectCount
* A/B `aot/speculate_ctor.go` AnalyzeCtorTemplate, CtorTemplate, InspectCtorChains, IsDelegatedApplyCtor, SpecCtorTarget, SpecFeedback
* A/B `aot/speculate_epoch.go` InlineDirectFunc, InlineGlobalFunc, InlineOwnMethod, InlineProtoMethod, SpecFeedback, SpecInlineTarget
* A/B `aot/speculate_feedback.go` CFuncSigProto, CProtoFF, CProtoFFF, FastTarget, FuncSite, InlineDirectFunc, InlineGlobalFunc, InlineOwnMethod, InlineProtoMethod, IntrinsicCFuncFF, IntrinsicCFuncFFF, IntrinsicFuncCall, IntrinsicNone, IsInlineEligible, SpecDirectCallTarget, SpecFeedback, SpecFieldFeedback, SpecInlineKind, SpecInlineTarget, SpecIntrinsicKind, SpecIntrinsicTarget
* A/B `aot/speculate_gconst.go` SpecFeedback, SpecGlobalConst
* A/C `aot/speculate_inline_abort_test.go` InlinePath, InlinePathFloatMod, InlinePathOwnLength, InlinePathPolyOwnField, InlinePathPolyOwnFieldSlots, InlinePathPushGrow, InlinePathSites, InlinePathStringConcat, InlinePathStringEq, InlinePathStringKeyGet, InlinePathStringTruthy
* A/B `aot/speculate_verify.go` SpecBatchFuncOutput, SpecFeedback
* A/B `aot/speculate_worker.go` CompileSpeculativeBatch, SpecBatchItem, SpecBatchOutput, SpecFeedback
* A/B `aot/tiered.go` CompiledFunc, Options

### Indirect users through API, selectors, feedback or tests

* A `aot/aot.go`
* A `aot/array_num_elems_test.go`
* A `aot/baseline_array_test.go`
* A/C `aot/baseline_fast_misc_test.go`
* A `aot/baseline_ic_test.go`
* A `aot/baseline_instanceof_lit_test.go`
* A `aot/baseline_limits_test.go`
* A/C `aot/baseline_localrep_argmax_test.go`
* A `aot/baseline_localrep_test.go`
* A/C `aot/baseline_loopver_test.go`
* A `aot/baseline_megacache_test.go`
* A/C `aot/baseline_test.go`
* A `aot/baseline_varref_test.go`
* A/C `aot/call_abi_test.go`
* A/C `aot/deopt_stress_corpus_test.go`
* A/C `aot/deopt_stress_test.go`
* A/C `aot/dump_test.go`
* A/C `aot/export_test.go`
* A `aot/fuzz_baseline_test.go`
* A/C `aot/gconst_watch_test.go`
* A `aot/mir_deopt_test.go`
* A `aot/mir_fast_test.go`
* A `aot/mir_o0_test.go`
* A/C `aot/mir_o2_escape_test.go`
* A/C `aot/mir_o2_fastabi_test.go`
* A/C `aot/mir_o2_inline_gaps_test.go`
* A `aot/mir_o2_inline_test.go`
* A `aot/mir_o2_loop_inline_test.go`
* A/C `aot/mir_o2_loop_test.go`
* A/C `aot/mir_o2_measure_test.go`
* A/C `aot/mir_o2_policy_test.go`
* A/C `aot/mir_o2_test.go`
* A/C `aot/o2_pending_test.go`
* A/B `aot/options.go`
* A `aot/options_test.go`
* A/C `aot/proto_epoch_test.go`
* A `aot/regexp.go`
* A `aot/regexp_async_test.go`
* A `aot/regexp_test.go`
* A `aot/shape_id_cache_test.go`
* A `aot/speculate_alloc_test.go`
* A/C `aot/speculate_direct_abi_test.go`
* A/C `aot/speculate_epoch_test.go`
* A/C `aot/speculate_escape_test.go`
* A/C `aot/speculate_gconst_test.go`
* A/C `aot/speculate_intrinsics_test.go`
* A/C `aot/speculate_poly_direct_test.go`
* A/C `aot/speculate_poly_test.go`
* A/C `aot/speculate_restart_test.go`
* A/C `aot/speculate_test.go`
* A `aot/tier2_auto_test.go`
* A `aot/tier2_closures_test.go`
* A/C `aot/tier2_plain_test.go`
* A `aot/tiered_test.go`
* A `benchmarks/cmd/octane-profile/main.go`
* A `benchmarks/coldstart_test.go`
* A `benchmarks/internal/workload/octane.go`
* A `benchmarks/internal/workload/webtooling.go`
* A `benchmarks/octane_test.go`
* A `benchmarks/scenario_test.go`
* A `benchmarks/webtooling_test.go`
* A `options.go`
* A `profile/integration_test.go`

## M7 result

The old package had 36,414 production lines and 6,889 test lines.
`aot/internal/rtmod` retains 24,500 production lines and 1,540 test lines.
The repository has 19,979 fewer Go lines overall. The generic fast entry
remains necessary when an O2 batch calls a companion or declines to
specialize an internal entry. Only MIR supplies installable functions.
The existing `EvalBaseline`, `BaselineBinding`, `BaselineConfig` and
`BaselineStats` names are candidates for a separate API review.

The array, IC, feature, Octane and loop parity checks moved to
`aot/mir_o0_*_test.go`. The effect and guard tests now check actual MIR
deopt counts on the running function. Shared tests still validate fast
entry layout, call-site planning, constructor templates and verification.
The previous emitter digest, spill parser, prefix classifier and mixed
compiler comparisons retired with their respective implementations.

### Wasm comparison against eacf0e0

A temporary Go test ran on both revisions with the same pinned QuickJS
suite and Web Tooling bundles. It hashed each complete O0 module and the
ordered concatenation of O2 batch modules for each input. All 16 measurement
inputs and 60 corpus entries matched, covering 96,876 O0 functions and
87,509 O2 batch members across the two sets, counting repeats.

The O2 comparison fixes feedback before code generation. It takes functions
in preorder with at most 512 instructions and 1–96 IC sites, supplies a
single way per site (shape 7, slot offset 16, value hint 1), and compiles
accepted functions in groups of 32 with deopting guards. Bytecode IDs and
Tier 1 slots use the preorder index plus 1 and 2 respectively. Generation
and fast cells use 1234 and 5678. The SHA-256 of the 76 newline-terminated
`HASH <name> <O0 count> <O0 hex digest> <O2 count> <O2 hex digest>` records,
measurement workloads first, was
`bcfbc41122bcc72845999165f3622969c08195b5173efe16b2c037450a457c3c`.

Uncontrolled live O2 streams vary even between two runs of eacf0e0.
For example, Go map iteration can swap the epoch cell addresses embedded
in Richards. Acorn can produce different numbers of speculative batches.
The fixed-input check isolates the compiler from that runtime variation.
