# MIR background inventory: baseline

Snapshot of the code at f0453ec, gathered for docs/mir-plan.md. Line references may drift; verify before relying on them.

I couldn't do two things: verify every inline rule line by line, or find any baseline compile-time benchmark. Everything else below comes from reading the code and docs, and no files were modified.

**Report: inventory of the Tier 1 / Tier 1.5 baseline (`aot/internal/baseline`) for the MIR replacement**

## 1. Pipeline

**Entry point.** `baseline.Compile(file, abi, Options)` is at `compile.go:78`. It loops over every function in `file.Funcs()` (preorder) and puts all compiled functions into one Wasm module. Each function is still compiled independently. Shared helpers (`$call0..3`, `$callN`, `$ta_get`, `$lazy_frame_enter`, fast-ABI `.fast` bodies) are added once per module.

Per function, the steps are:
1. `unsupportedReason`
2. `buildCFG`
3. `VerifyRefcount`
4. `compileFuncTier1`

Options (`compile.go:23-38`): `DisableInterrupts`, `DisableStackCheck`, `EnableArrayFastPath`, `EnableICFastPath`, `EnableSpeculate`, `SkipPreorder`.

**Callers.** All go through `loadOrCompileBaseline` → `cache.go:883`:
- **`EvalBaseline*`** (`aot/baseline.go:462`): compiles the whole script or module eagerly with `EnableArrayFastPath:true`, IC on if the ABI supports it, speculation on unless disabled. Tier 2 kernels are prepared first (`prepareBaselineTier2`, `baseline.go:638`).
- **`WithAOT` → `EnableTierUp`** (`tiered.go:160`, threshold `DefaultTierUpThreshold=50`):
  - The patched `JS_CallInternal` (`quickjs.patch` ~l.1027) counts `b->call_count`.
  - `qjs_aot_maybe_tierup` (`aot_rt_abi.c:1526`) calls `jsHostTierUp`.
  - Go decodes the detached subtree (`qjsbc.DecodeFunction`) and compiles with `SkipPreorder` covering already-bound functions (`tiered.go:353`).
  - Tier 2 is tried first (`tryTierUpTier2`, `tiered.go:487`).
- **Tier 1.5**: `CompileSpeculativeBatch` (`speculate_batch.go:115`), called from `aot/speculate.go:731` (sync) and `speculate_worker.go:197` (async). The single-function `CompileSpeculative` (`speculate.go:353`) only appears in tests.

**Reject list.** It is a deny-list with default-accept: `isSupportedOp` (`cfg.go:154`). Anything not listed must be handled by `emitInst`, which panics otherwise (`ops.go:6`).
- **Function kind:** any `fn.Kind != FuncNormal` is rejected (generators, async, async generators; `cfg.go:118`).
- **Opcodes:** `OpEval`/`OpApplyEval` (direct eval), `OpImport`, all `With*` ops, `OpForAwaitOfStart`, `Yield*`/`InitialYield`/`Await`/`ReturnAsync`, all `Using*`.
- **Supported:**
  - try/catch.
  - try/finally, via gosub/ret cloning (`eliminateGosub`, `cfg.go:241`; `maxGosubDepth=6`, `maxGosubInsts=65536`).
  - `arguments` and mapped `arguments`, through `qjs_rt_special_object(argc, argv)` using `sf` (`ops.go:295`, `aot_rt_ops.c:1241`).
  - Classes, private fields, for-in/for-of, closures, top-level await in modules.
- **Size limits** (`cfg.go:13-46`):
  - `maxBaselineInsts=32768`
  - `maxBaselineLocals=45000`
  - `maxBaselineSSACost = 1<<24`, where cost = Wasm locals × control constructs (`compile.go:499-512`)
  - Over-limit functions go to `Skipped`.
- **Tier 1.5 caps** (`aot/speculate.go:91-92`): `maxSpecCallerInsts=512`, `maxSpecCallerICs=96`.

**Compile-time costs** (the only measurements I found):
- `cfg.go:16-45`: a 39k-instruction prettier factory took 57 s in Cranelift; a 3,224-capture factory took 6.4 GB / 40M SSA values.
- `aot-v2-plan.md`: richards.js load+eval takes 23.5 ms cold vs 1.37 ms from the native-code cache.
- There is no benchmark of the Go-side codegen itself. `BenchmarkBaselineCacheHitVsCold` (`baseline_cache_test.go:436`) measures cold vs cached end-to-end.

## 2. Value and frame model

**ABI.** `JSAOTFunc(ctx i32, funcObj i64, this i64, argc i32, argv i32, icData i32) -> i64` (`compile.go:12-21`).
- `qjs_aot_dispatch` (`aot_rt_abi.c:643`) builds a real `JSStackFrame` on the C stack with `var_buf=NULL` and `arg_buf=argv`, plus a zeroed `var_refs` array, then `call_indirect`s `b->aot_slot`.
- `sf->cur_pc` is written only before throwing or calling paths, for `Error.stack` (`emitUpdateCurPC`, `compile.go:1896`).

**Storage** (`storageState`, `compile.go:207`; `assignLocals`, `compile.go:705`):
- Every JS arg, var and operand-stack slot is a Wasm `i64` local holding a NaN-boxed value.
- Stack slots also get side `i32`/`f64` locals (`stackI32`/`stackF64`) when type inference needs them.
- Non-captured vars can be `repI32`, `repF64` or `repNonRC`.
- Captured vars live in detached `JSVarRef`s created in the prologue (`emitInitCapturedVR`, `compile.go:987`). Their pointers sit in Wasm locals, or in a shadow-stack array when there are more than `maxVarRefLocals` (`varref.go:5-60`).
- Outer captures are read through `funcObj->var_refs`.
- Locals are allocated linearly by `allocLocal`. There is no liveness analysis and no reuse, except the fixed scratch set and the inline pool. Register allocation is left to Cranelift.

**Refcounting:**
- *Ownership model:* every arg/var/stack slot is owned. `emitDupIfRC`/`emitFreeIfRC` (`refcount.go:30,60`) inline the refcount update when `RefcountNegOffset` is set.
- *Read-only args:* non-captured args that are never written borrow `argv[i]` (`argReadOnly`, `compile.go:937-955`).
- *Borrowed `this`:* `this_borrow.go:34` aliases the receiver, with `thisOwned` for sloppy-mode boxing.
- *Intra-block borrowing:* `borrow.go` plus `analyzeBorrowedObjs` (`compile.go:1356`) find `get_loc`/`get_arg`/`push_this` → consumer pairs in the same block. The push is skipped and `JS_UNDEFINED` is written into the slot (`compile.go:1287-1295`).
- *Verifier:* `VerifyRefcount` (`verify.go:70`) is abstract interpretation over bytecode, using a per-opcode `opRCContract` table (`verify.go:419`). It verifies the bytecode-level ownership model, not the emitted Wasm.

**Exceptions** (`emitBodyAndEpilogue`, `compile.go:1011`). Nested blocks `$return` ⊃ `$deopt` (Tier 1.5 only) ⊃ `$unwind`.
- A throwing op sets `errDepth` and branches to `$unwind`.
- `emitStackWaterfall` (`compile.go:1077`) is a `br_table` into maxStack+1 nested blocks that frees `stackSlot[errDepth-1..0]`. It then frees vars/args, releases the var-ref spill, and returns `JS_EXCEPTION`.
- Inside try, `emitOnException` (`compile.go:1939`) is emitted inline at every throwing site:
  - frees temporaries above each catch frame;
  - closes for-of iterators;
  - calls `qjs_rt_catch_exception`;
  - coerces representations to the handler's entry types;
  - branches to the handler block (or sets `dispPC` in dispatcher mode).

**Interrupts and stack:**
- *Interrupts:* a register countdown with stride 64 on backedges, then a charge to `ctx->interrupt_counter` and `qjs_rt_poll_interrupt` (`compile.go:1824-1893`).
- *Stack check:* the prologue does an inline `__stack_pointer < rt->stack_limit` test before calling `qjs_rt_check_stack` (`compile.go:886-913`).
- *Fast ABI:* uses its own non-leaf guards (`direct_abi.go:765,790`).

## 3. Tier 1 vs Tier 1.5 and speculation

**Where feedback comes from.** Only Tier 1 code collects it; the interpreter collects nothing.

Tier 1 IC slow paths in C (`qjs_rt_get_field_ic` etc.) fill `b->aot_ic`: 64 B per site, 4 entries of (shape_id, slot_offset, proto_epoch, holder_ptr) (`ic.go:1-31`). Site kinds (`speculate.go` `SiteKind`) are:
- GetField / GetField2 / PutField
- GetVar / PutVar
- Instanceof
- Call (`emitRecordCallIC`, `ic.go:468`, which records the callee pointer)

Own-property GetField entries reuse `proto_epoch` as a value-tag bitmask (`ValHint*`). **There is no arithmetic or binary-op type feedback, and no feedback on arg types.**

Go reads linear memory directly (`aot/speculate_feedback.go`, `extractFeedbackForShape` at l.1123) to build `SpecFeedback` (`speculate.go:~145`):
- `Fields`, `GlobalConsts`
- `Inlines` (1–4 arms)
- `Intrinsics`, `Ctors`
- `DirectCalls`, `PolyDirectCalls`

**Trigger and manager:**
- The Tier 1 prologue decrements `b->aot_spec_budget` and calls `qjs_rt_speculate` at zero (`emitSpecBudgetCheck`, `speculate.go:581`). The budget is armed **only if `icCount>0`**. `DefaultSpeculateThreshold=256` (`aot/speculate.go:80`).
- The cold interrupt-poll path forces the budget to 1 (`compile.go:1866`).
- `qjs_rt_speculate` (`aot_rt_abi.c:1542`) → `jsHostSpeculate` → `specManager.handleSpeculate` (`aot/speculate.go:467`). States: idle / queued / ready / done.
- Async compiles are batched (2–6 ms coalescing, ≤48 items) and run Cranelift off the JS thread. Direct-call callees are co-compiled as companions.
- On install, `verifyLiveTargets` re-checks the targets. A rejection sets `specDone` **forever** (`installReadyEntry`, l.499).
- C then sets `aot_fallback_slot = Tier 1 slot` and `aot_slot = 1.5 slot`, and marks inlined callee bytecodes so that freeing them bumps `proto_epoch`.

**Speculative assumptions and guard-failure behavior.** There are four distinct mechanisms, and none of them resumes mid-function in the interpreter:

1. **Whole-function deopt.** Used *only* for speculatively unboxed own numeric `GetField` sites in the "pure prefix": `analyzePurePrefix`/`instHasSideEffect` (`speculate.go:430,500`) define it as no side-effecting op on any path from entry and no active catch.
   - A guard miss runs `emitDeoptJump` (`speculate.go:614`) → `$deopt` epilogue → `qjs_rt_deopt` (`aot_rt_abi.c:1581`).
   - `qjs_rt_deopt` permanently reverts `aot_slot` to Tier 1, zeroes the budget, and bumps `aot_deopt_count` (which nothing reads for re-speculation).
   - The function frees its live values and returns `JS_UNINITIALIZED`. `JS_CallInternal` then falls through and **re-runs that call from pc 0 in the interpreter**. Later calls use Tier 1.
   - No interpreter state is rebuilt; this is only sound because nothing observable happened before the guard.
2. **Inline, intrinsic and direct-call guards** (shape_id, proto_epoch, expected function value, `aot_slot`). A miss branches to the ordinary Tier 1 call sequence inside the same function. That is why the lookup can be deferred (`skipInlineLookup`).
   - If an inlined body bails mid-way (`$inline_abort`, `inline_emit.go:782-860`), it frees the inline slots and re-executes the *whole call* generically.
   - This requires the **No-Throw-After-Mutation** rule (`checkInlineBodySafety`, `inline.go:779`): an inlined callee may not mutate and then hit a bail point.
3. **Loop versioning:** preheader guards fail over to a generic copy of the same loop. Mid-iteration bails in `specUnbox` loops roll back to iteration start by restoring saved locals and continue in the fallback loop (`loopver_emit.go:225-262, 945`). This is effectively a hand-built, loop-local OSR.
4. **Global constants:** a cleared guard cell routes to the normal global IC (`aot/speculate_gconst.go`).

**Recompilation:** none. Speculation is one-shot per function; after a deopt or a rejection the function stays in Tier 1.

## 4. Optimization inventory

Implementation style is marked as:
- **[A]** a separate analysis over the bytecode CFG
- **[P]** ad-hoc pattern matching in the emitter or on instruction-index windows
- **[S]** static table or helper

| Optimization | What it does (file) | Style / port difficulty |
|---|---|---|
| Shape ICs | 4-way inline match on shape_id; proto hits also check `rt->proto_epoch`; megamorphic sentinel `0xFFFFFFFF`, string sentinel; global-var IC with TDZ check; C-side mega cache (`ic.go`, `aot_rt_abi.c:~600`). | [S]. Maps directly to MIR guard + load nodes; feedback plumbing is reusable. |
| Tier 1 local type inference | Lattice `vtBot<vtInt32,vtFloat<vtNum<vtNonRC<vtAny`; two-pass forward dataflow that picks `repI32/F64/NonRC` and per-instruction stack types, with coercion on edges and catch edges (`typeinfo.go:9-132`, `typeops.go`). | [A], but over a stack machine. Becomes SSA type and representation selection. |
| Unboxed arithmetic | Mixed boxed/unboxed paths, fused compare + branch (`ops_arith_unboxed.go`, `ops_arith.go`, `compile.go:1265`). | [P] peepholes; naturally subsumed by SSA. |
| Array fast paths | Inline dense `JS_CLASS_ARRAY` and TypedArray get/put/length, `$ta_get`/`$ta_put`/`$arr_append` helpers, `aot_num_elems` bit (`array.go`). | [S]. Lowering templates. |
| String ops | Inline string `===` (`emitEqStringFast`, `ops_arith.go:1176`), typeof-literal compare (`matchTypeofLitCmp`, l.2121), `charCodeAt` intrinsic, primitive string method IC. | [P]. |
| Intrinsics | Math sqrt/abs/floor/ceil/trunc/min/max/imul, any `JS_CFUNC_f_f`/`f_f_f` called directly through the table, `Array.push`/`pop`, `Function.call`, `charCodeAt`, guarded by identity + cfunc signature (`intrinsics.go`). Emitted twice: outer `fc` version and `inlineEmitter` version (l.1057+). | [P] + [S]. Duplicated per emitter. |
| Call ABI | Uniform `JSAOTFunc`; `$call0..3`/`$callN` do inline `call_indirect` with a linear-memory `JSStackFrame` and return `JS_UNINITIALIZED` to fall back to `qjs_rt_call*` (C builtins, closures with var_refs, cross-realm; `call.go:1-15`). | [S]. |
| Fast direct ABI | Args as Wasm params (≤8), lazy or eager `JSStackFrame`, leaf detection; disallowed for rest, ctor, closure-creating ops, `arguments` (`direct_abi.go:9-135`). Tier 1 self-calls plus intra-batch mono/poly (≤4) direct calls with `aot_slot` guards (l.986-1270). | [A] eligibility + [P] emission. |
| Inlining | Depth 2, ≤64 insts / 8 vars / 4 args / stack 16; acyclic, no catch; ≤4 poly arms sharing one shape load; ≤32 inlined bytecodes per caller (`inline.go:9-17,566`). Separate `inlineEmitter` with its own control frames and 41 op methods (`inline_ops.go`, `inline_emit.go`). `docs/aot.md` still says "≤48 insts" (stale). | Separate mini-compiler. Hardest duplication; trivial as SSA graph splicing. |
| Ctor inline / escape analysis | Fixed-shape constructor templates (`AnalyzeCtorTemplate`, `escape.go:27`), virtual objects held as per-field Wasm locals, materialization on bail (`escape_emit.go`), caller-level consumer binding and fused return tails (`escape_caller.go`), dead-ctor elision (`escape_deadctor.go:31`). | [P]-heavy, instruction-window matching inside inline callees. Classic SSA scalar replacement would replace about 3k lines. |
| Loop versioning | Natural loops ≤300 insts: invariant array/object hoisting, dense vs TypedArray versions + fallback, alias guards (`loopver.go`); BCE + countdown-fill (`loopver_bce.go`); loop-wide i32/f64 promotion with rollback (`loopver_unbox.go`); interval range proofs for i32 ops (`loopver_range.go`); op interception (`loopver_ops.go`). | Real [A] passes, but bound to bytecode slots and the emitter (`emitLoopVerInst`). Port as LICM, versioning, range analysis. |
| Global-constant embedding | Int/float/bool globals become immediates; guard cell in `rt->aot_gconst` cleared by a C write barrier; lexical `const` needs no guard (`aot/speculate_gconst.go`, `ic.go:599`). | [S]. Fits MIR constant + dependency nodes. |
| `proto_epoch` | Global epoch checked at every proto IC hit and every inline/direct guard; bumped when a pinned or inlined function or bytecode is freed. | [S]. Hoisting it needs an IR. |
| Object literals | Fused `OpObject` + K `DefineField` into a single allocation (`cfg.go:1242`). | [P]. |
| Tier 2 promotion | Not a hook inside baseline. Tier 2 uses the separate SSA compiler (`aot/internal/unit` → `ir` → `wasmgen`, with `irinterp` as reference interpreter and `seamtest`). It is chosen at tier-up or `EvalBaseline` time (`aot/tier2_auto.go:76`). Its guard declines into Tier 1 via `aot_fallback_slot`; such Tier 1 code is never speculated. | Existing SSA IR is numeric-only and monomorphic. |

## 5. Internal structure

**There is no IR.** The structures that exist are:
- `funcCFG` (`cfg.go:62-112`): gosub-cloned instruction stream, per-instruction static stack depth and catch-frame list, RPO blocks, dominators, merge children for Ramsey's "Beyond Relooper", IC indices.
- Side tables: `funcTypeInfo`, borrow plans, `versionedLoop`, `preparedInline`.

The emitter walks the bytecode and writes Wasm bytes straight into `wasmCode` (`emit.go:214`). That is a byte buffer with call fixups and a control-depth counter, using opcode constants from `wasmenc`. `wasmModule.encode` (`emit.go:386`) assembles imports, types and helpers. Branch depths are found by searching a `ctrlFrame` stack (`frameDepth`, `compile.go:1134`).

**Control flow:**
- Reducible CFGs use `emitStructuredTree` (`compile.go:1145`).
- Irreducible CFGs, including any catch edge pointing backwards (`classifyEdges`, `cfg.go:1194`), fall back to one `loop` + `br_table` dispatcher over all blocks (`emitDispatcher`, `compile.go:1197`).

## 6. Versioning, caching and tests

**Versioning and cache:**
- `CompilerVersion = "baseline-v2.14"` (`abi.go:25`). `TestCompilerVersionMatchesCodegenFingerprint` (`aot/baseline_cache_test.go:599`) pins the SHA-256 of the Wasm emitted for a fixed corpus; any codegen change must bump both.
- `RuntimeManifestHash` is at `abi.go:632`.
- The cache key (`baselineCacheKey`, `cache.go:271`) hashes: wasmtime version, GOOS/ARCH, `EngineProfile`, ABI-offsets hash, `CompilerVersion`, manifest hash, options, limits, and the bytecode SHA-256.

**Tests a replacement must pass:**
- **Parity suites:** `TestBaselineQuickJSSuites` (`test_language`/`test_builtin`/`test_closure`), `TestBaselineTestdataParity`, `TestBaselineOctaneParityAndGCLeak` (`aot/baseline_test.go`).
- **Tier-up:** `tiered_test.go`, including Richards parity, snapshot/restore and interruption.
- **Differential with leak check:** `evalDiffParity` (`speculate_escape_test.go:14`) runs the interpreter and Tier 1.5 under `WithLeakCheck` and requires matching output.
- **Fuzzer:** `FuzzBaselineDifferential` (`fuzz_baseline_test.go:1001`).
- **Feature tests:** many `baseline_*_test.go` and `speculate_*_test.go` files that assert stats such as inlined sites, unboxed fields, virtualized objects and `DeadCtorElidedCount`.
- **Internal package tests:** about 6.9k lines (`verify_test`, `loopver_test`, `escape_test`, `limits_test`).

## 7. Pain points an IR would fix

- **Three or more parallel emitters for the same opcodes:** the main `funcCompiler` (`ops*.go`), `inlineEmitter` (`inline_ops.go`, 41 methods, a subset of ops), versioned-loop interception (`loopver_ops.go`), and the fused-tail emitter (`escape_emit.go:703+`). Intrinsics are emitted twice. Every semantic fix has to be made in each.
- **Fragile pattern matching** over instruction-index windows and same-block adjacency: borrow plans, `findPairedMethodCall`, `traceGlobalReceiverChain`, `sameBlockPureBetween`, fused object literals, dead ctors (same-block overwrite), and the fused compare + branch at `b.end-2`. Optimizations fail when bytecode shape varies.
- **No mid-function deopt.** Speculation is therefore limited to the pure prefix, inlining needs No-Throw-After-Mutation, and loop unboxing needs rollback copies.
  - The research doc measured those per-iteration "frame-state copies" (`local.set 85..89`) becoming 4 stack stores per iteration (`aot-codegen-hot-loops.md` ~l.340).
  - `perf-v2-roadmap.md` §4.2 explicitly rejects mid-function OSR deopt as too costly in Wasm. A MIR design has to either accept the same restriction or offer resume points, for example a restart-at-safepoint plus an interpreter frame builder.
- **Guards are checked on every use, never hoisted or invalidated by dependency.** shape_id, `proto_epoch` and the IC table walk run on each access, and direct-call guards are not hoisted (research doc rec. 1 and "lacks three things"). Global constants cost about 32 instructions per read before gconst (−8.7% on Richards).
- **Representation is per slot, not per value.** There is no unboxing across most operations or calls, the loop counter is f64, and constants are spilled (research rec. 3). Wasm locals are never reused; the locals × joins SSA cost forced `maxBaselineSSACost`/`maxVarRefLocals`.
- **Speculation lifecycle:** one shot only; install rejection is permanent (`specDone`); functions with no IC sites (`set_bnd`) never get a budget; no re-speculation after a deopt; the Tier 1.5 caller cap is 512 instructions. No arithmetic or arg-type feedback exists, and the interpreter collects none.
- **Every try site gets its own inline unwind code.** A backward catch edge forces the entire function into the `br_table` dispatcher.
- **Refcount verification checks the abstract bytecode model, not the emitted code.** Borrow and elision optimizations are proven by construction, with no checker.