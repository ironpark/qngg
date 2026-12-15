# MIR background inventory: runtime

Snapshot of the code at f0453ec, gathered for docs/mir-plan.md. Line references may drift; verify before relying on them.

I couldn't skim this: the report runs about 2,600 words because each claim carries a `file:line` ref. Nothing was modified.

**Bottom line:**
- **Every deopt today is "before side effects."** Code either restarts the whole call (interpreter, or Tier 1 through the function table) or falls back to a slow path inside the same Wasm function.
- **Nothing hands back a partly executed frame.** I found no OSR entry or exit.
- **QuickJS's generator-resume path is close to a ready-made "resume the interpreter at a pc" entry.** It needs only C-side helpers, no Wasm features beyond what is enabled now.
- **AOT frames differ from interpreter frames in two places.** Captured variables are boxed in var_refs from the start, and finally blocks (`gosub`) are cloned. A state rebuilder has to convert both.

## 1. C side

**Hook in `JS_CallInternal`** (`patches/quickjs.patch:1027-1034`)
- It runs after the function's class check and *before* any interpreter frame or alloca setup: `if (b->aot_slot != 0 || (tierup_threshold && qjs_aot_maybe_tierup())) { r = qjs_aot_dispatch(...); if (!JS_IsUninitialized(r)) return r; }`.
- A `JS_UNINITIALIZED` return means "run this whole call on the interpreter from the start".
- The generator/async resume path (`quickjs/quickjs.c:18267-18287`, upstream line numbers) comes *before* the hook. Resumed frames therefore never dispatch to AOT.
- Note: the `quickjs/` submodule is unpatched upstream, so its line numbers are pre-patch.

**Fields added by the patch**
- `JSRuntime` (`patch:12-28`): `aot_cur_new_target`, `next_shape_id`, `proto_epoch`, `aot_spec_threshold`, `aot_tierup_threshold`, `aot_regexp_threshold`, shape-id/regexp caches, `aot_gconst`.
- `JSFunctionBytecode` (`patch:39-53`): `aot_slot`, `aot_fallback_slot`, `aot_spec_budget`, `aot_ic`, `aot_ic_count`, `call_count` (u16), `aot_deopt_count` (u8), `aot_inlined` flags (`CALL_IC`/`CTOR`/`SPEC`/`CHURN`, `patch:189-192`).
- `JSObject`: bits `aot_pinned` and `aot_num_elems` (`patch:66-67`).
- `JSShape`: `shape_id`.
- All AOT runtime C is `#include`d into `quickjs.c` (`patch:1466`, `aot_rt.c:13-16`), so it can call static internals such as `JS_CallInternal`, `build_backtrace` and `get_var_ref`.

**Compiled-function signature** (`aot_rt_abi.c:17-23`): `JSValue (*)(ctx, func_obj, this_val, int32 argc, argv, void *ic_data)`, which is Wasm `(i32,i64,i64,i32,i32,i32)->i64` (`baseline/abi.go:205`).

**`qjs_aot_dispatch`** (`aot_rt_abi.c:643-706`)
- Builds a `JSStackFrame sf` on the C shadow stack in linear memory, with these fields:
  - `arg_buf = argv` (the caller's array, not copied)
  - `var_buf = NULL`, `cur_sp = NULL`
  - `var_refs` = a zeroed array allocated with `alloca`
  - `cur_pc = byte_code_buf+1`
- Pushes `sf` on `rt->current_stack_frame`, saves and restores `rt->aot_cur_new_target`, and makes a `call_indirect` through `aot_slot`.
- On `JS_EXCEPTION` it calls `build_backtrace` if needed, then frees the var_refs and pops the frame.
- Compiled code keeps `sf->cur_pc` current before slow paths (`baseline/compile.go:1896-1926`), so Error.stack line:col matches the interpreter.

**AOT-to-AOT calls skip C entirely.**
- Generic direct helper (`baseline/call.go:59-120`): allocates a `JSStackFrame` plus args by bumping the imported `__stack_pointer`, then `call_indirect`. A decline returns `JS_UNINITIALIZED`, and the caller retries through `qjs_rt_call*`.
- "Fast ABI" functions pass args as i64 params and build the frame lazily on the first slow path or call, via `$lazy_frame_enter` (`direct_abi.go:850-905`). The epilogue unlinks it (`:908-960`).
- The exported frame ABI covers only `prev_frame`, `cur_func`, `arg_buf`, `arg_count`, `cur_pc`, and the `is_ctor`/`is_strict` bits (`aot_abi_enum.h:93-117`). There is nothing for `var_buf`, `var_refs`, `cur_sp` or `cur_gc_obj`.

**Exceptions** propagate as a `JS_EXCEPTION` return, with the value in `rt->current_exception`. `qjs_rt_catch_exception` serves try/catch inside AOT, and `qjs_rt_on_call_exception` builds the backtrace for direct frames (`aot_rt_ops.c:1615`). The Wasm exceptions proposal is not used.

**Interrupts and stack limits**
- Baseline keeps a local countdown and refreshes it from `ctx->interrupt_counter`, then calls `qjs_rt_poll_interrupt` (`compile.go:1829-1860`).
- `qjs_rt_check_stack` runs in the prologue; fast-ABI code compares `__stack_pointer` with `rt->stack_limit`.
- The patch also adds a poll on the threaded `with_*` jump (`patch:1061`).
- The handler just reads `QJSRuntime.interrupt_flag` (`qjs.c:51-56`). Wasmtime epoch interruption is a separate engine kind (`wasm.go:47-58`).

**`proto_epoch`** (`aot_rt_abi.c:470-478`)
- Bumped by any prototype mutation, `setPrototypeOf`, freeing a prototype, freeing a pinned or `SPEC` function, and freeing bytecode with `aot_inlined` (`patch:844,852,947`, `free_object` hunk `patch:~744-766`, `free_function_bytecode` hunk).
- On wrap it wipes every IC (`aot_rt_abi.c:60-78`).
- It is checked by polling at each use (IC proto entries, inline guards, direct-call guards). There is no code invalidation.

**`aot_gconst`** (`aot_rt_ops.c:824-948`)
- Watched global `var`s are marked with `JS_PROP_LENGTH` (`patch:173`). Writes go through `qjs_gconst_store`, which clears matching cells (`valid=0`).
- Tier 1.5 code embeds the constant and checks `cell.valid`. On a miss it takes the ordinary global IC slow path in place, not a deopt.

**`aot_num_elems`** (`patch:71-108`): a packed-double-like bit, cleared by `qjs_array_note_store` on any non-number store and re-established by a rescan. AOT reads it only together with the class and fast_array bits.

**Feedback sources**
- The interpreter collects no type feedback. Its only counter is `call_count`, incremented in `qjs_aot_maybe_tierup` (`aot_rt_abi.c:1526-1533`); `0xFFFF` marks "already attempted".
- All speculation feedback lives in Tier 1's `b->aot_ic`: 4-way, 64-byte entries `{shape_id, slot_offset, proto_epoch, holder_ptr}` (`aot_rt_abi.c:25-54`).
  - For own-data hits, the `proto_epoch` word holds a value-tag bitmask (`baseline/speculate.go:11-16`).
  - Call ICs record function and bytecode pointers and pin the function (`aot_rt_ops.c:575-640`).
- Go reads it straight from linear memory (`aot/speculate_feedback.go`).
- There are no interpreter back-edge counters, so no OSR *entry*: a hot loop in a function called once (for example top-level code) never tiers up under tier-up mode.

**Tier-up triggers**
- `qjs_aot_try_tierup` (`aot_rt_abi.c:1462-1524`) serializes the bytecode subtree with `JS_WriteObject`, calls `env.jsHostTierUp`, and binds the returned slots.
- `qjs_rt_speculate` (`:1535-1574`) runs from Tier 1's prologue when `aot_spec_budget` reaches 0. It calls `jsHostSpeculate` and installs `aot_fallback_slot = old aot_slot; aot_slot = new`. It refuses if `aot_fallback_slot != 0`.
- A process-global `static bool aot_in_tierup` (`:1460`) prevents re-entry for tier-up, speculation and RegExp compiles.

**Any mid-function interpreter entry?**
- Not in the AOT code. The only "resume at pc with stack and locals" mechanism is the generator path: `JS_CallInternal(ctx, JS_MKPTR(JS_TAG_INT, JSAsyncFunctionState*), this, new_target, argc, argv, JS_CALL_FLAG_GENERATOR)`.
  - It loads `sf = &s->frame` with `local_buf = arg_buf`, `var_buf`, `sp = cur_sp`, `pc = cur_pc`.
  - It pushes the frame, then `goto restart`, or `goto exception` if `throw_flag` is set (`quickjs.c:18267-18287`).
- The frame layout comes from `async_func_init`: one heap block of `[max(arg_count,argc) args | var_count vars | stack_size stack | var_refs[]]` (`quickjs.c:21336-21376`).
- For a `JS_FUNC_NORMAL` bytecode, the exit takes the normal `done:` path: `close_var_refs`, then free `local_buf..sp` (`quickjs.c:21142-21156`).
- Compiled code cannot currently hand a partly executed frame back to `JS_CallInternal`. The only return channels are a value, `JS_EXCEPTION`, or `JS_UNINITIALIZED` (full restart).

## 2. ABI plumbing

**ABI offsets**
- `QJS_GetABIOffsets` (`aot_rt_abi.c:742-982`) returns 124 u32 fields, version 1, with an FNV-1a hash (`aot_abi_enum.h:3,155`). Bitfield positions are discovered by probing.
- `cmd/genabi/main.go` is the single schema. It generates `aot_abi_enum.h`, `aotbridge/abi_offsets_gen.go` and `baseline/abi_gen.go`, with `MinABIFields = 77` (`abi_gen.go:7`).
- Validation: `baseline/abi.go:247-285`.

**Runtime helpers**
- `baseline/abi.go:333-421` (enum) and `:486-578` (specs) define 88 `qjs_rt_*` imports from module `"qjs"`:
  - **values/control:** dup, free, check_stack, poll_interrupt, throw, throw_error, catch_exception
  - **arithmetic/compare:** 12
  - **property/var ICs and refs:** about 20
  - **object/class construction:** about 30
  - **closures/var_refs:** fclosure, new_var_ref, close_loc
  - **calls:** on_call_exception, call, call0-3, record_call_ic, call_ctor, apply
  - **iterators:** 7
  - **speculate, deopt**
- `RuntimeManifestHash` covers names and signatures for cache keys (`:580-634`).
- Extra exports not in that list: `qjs_rt_new_shape_obj` (`aot_rt_ctor.c:160`); the `qjs_rt_lre_*` helpers used by the RegExp JIT; the `QJS_*` management exports (Bind/Unbind/Count/WriteBytecode/thresholds).

**Linking**
- Each runtime has one AOT `Linker` that runs `DefineInstance(store, "qjs", qjs.wasm instance)` plus a `qngg.regexp_poll` host function (`aot_bridge.go:301-331`).
- AOT modules import `qjs.memory`, `qjs.__stack_pointer` and `qjs.__indirect_function_table` (`baseline/abi.go:28-33`).
- Companion modules (libm) are instantiated once per runtime and defined under their own name (`aot_bridge.go:1097-1135`).
- Engines are shared per process, one per kind (epoch × perfmap) (`wasm.go:119,138-157`).

**Code installation**
- Compilation is per module: one tier-up covers the whole preorder bytecode subtree, and a Tier 1.5 batch holds up to 48 functions.
- Installation is per function: each export goes into a `__indirect_function_table` slot via `InstallFuncs`, which takes from a free list, then a bump pointer, then `Table.Grow` (`aot_bridge.go:581-640`). The default cap is 16384 slots (`aotbridge/bridge.go:25`).
- Each `JSFunctionBytecode` is bound by slot index through `QJS_BindAOTByPtr` and `qjs_bind_aot_bc` (`aot_rt_abi.c:1131-1163`). Only `JS_FUNC_NORMAL` is accepted.
- Unbinding scans the GC object list (`QJS_UnbindSlots`, `:1225-1270`).

## 3. Host side (`aot/`)

**Tier 1 tier-up**
- `EnableTierUp` (`tiered.go:160`), default threshold 50 (`:16`). `handleTierUp` (`:313`) runs **synchronously** inside `jsHostTierUp`, on the JS goroutine, without re-entering qjs.wasm.
- Order: try Tier 2 first (`tryTierUpTier2`), then compile Baseline (Cranelift inline), instantiate, install, register functions with the speculation manager.

**Tier 1.5 speculation**
- `speculate.go`: default threshold 256 (`:83`); caller limits 512 instructions and 96 IC sites (`:94-95`).
- Compiles are batched on a background worker: 2 ms quiet window, 6 ms max coalescing, batches of up to 48 (`:98-103`, `speculate_worker.go:11-80`).
- Results are installed on the JS goroutine at the next `qjs_rt_speculate` poll (`handleSpeculate` `speculate.go:467`). It drains ready batches first, re-validates `liveTargetCheck`s (`:239`), and re-arms the budget with exponential back-off (`:516-524`).
- `SyncSpeculate` is forced when the threshold is 16 or less.

**No recompilation after a guard failure.** `qjs_rt_deopt` sets `aot_spec_budget = 0` permanently, and the Go entry is `specDone`. `aot_deopt_count` is incremented but nothing reads it (not found). The Tier 1.5 table slot is not reclaimed until the controller closes (no reclaim found).

**Tier 2**
- `tier2_auto.go`: `ir`/`unit` plus `wasmgen.EmitShared`, which puts guard wrappers with the compiled-function signature in `aot_slot`.
- Under EvalBaseline with `plainArrays`, `bindTier2OverBaseline` writes `aot_fallback_slot = Tier1`, `aot_slot = Tier2`, `spec_budget = 0` (`baseline.go:580-625`), which disables Tier 1.5 for those functions.
- In tier-up mode Tier 2 has no fallback, and the function is skipped for Tier 1.

**Caches**
- One generic `DirCache` (internal/wasmcache), magic `QAOT1`, optional HMAC-SHA256 (`cache.go:46-118`); HMAC is required on non-Unix.
- Artifact formats: Baseline `QBL1`, keyed by ABI version/count/hash, engine profile, `CompilerVersion="baseline-v2.14"` (`abi.go:25`), manifest hash, options and bytecode (`cache.go:193,826-838`). Tier 2 `QT22`, `tier2-shared-v3`, plus Wasmtime version, OS and arch (`tier2_auto.go:19-21,795-830`). RegExp `QRX1`.
- `CompilerVersion` is enforced against a codegen fingerprint test.
- Tier 1.5 modules are not cached; they embed live pointers and shape_ids.

**Snapshot and Pool**
- `Snapshot`: `QJS_PrepareSnapshot` zeroes all thresholds, runs GC and `QJS_UnbindAllAOT` (`qjs.c:163-175`). Then `resetAOTSlots` nulls every table slot and bumps the generation (`aot_bridge.go:96-117`, `snapshot.go:149-150,457`).
- `WithAOT` re-attaches after Restore and Pool snapshot reset (`options.go:8-37`).

**RegExp JIT** shares the table, the `aot_in_tierup` lock and the cache. A JIT result of `QJS_REGEXP_JIT_FALLBACK` reruns `lre_exec` from the start (`aot_rt_regexp.c:286-336`): another "restart a pure operation" pattern.

## 4. Deopt paths today

| Path | When it may fire | State reconstructed | Cost |
|---|---|---|---|
| **Tier 2 guard decline** (`wasmgen/shared.go:1373-1490`): argument tag or kind, array class, detached buffer, entry range guard | At entry, no work done | None; returns `JS_UNINITIALIZED` → interpreter, or with `Fallback` a `call_indirect` to `aot_fallback_slot` (Tier 1) with the same args | Guard plus one indirect call; never unbound (declines only counted) |
| **Tier 2 body bail** (sets `$bail`, returns up the native chain, `shared.go:591-600`; checked `:1765-1799`) | Only where no array store has happened yet: functions where a bail can follow a store are ineligible (`shared.go:708-726`, `funcCanBailAfterStore`) | None; rerun on Tier 1 or the interpreter from the start | Work done so far is wasted |
| **Tier 2 interrupt** (`$bail=-1`) | Loop headers | Polls; on interrupt returns `JS_EXCEPTION`; else `JS_UNINITIALIZED` (restart) | Rare |
| **Isolated Tier 2** (own memory; trap with bail code, `wasmgen/contract.go:13-23`) | Anywhere | Go reruns the call on QuickJS (`docs/aot-reference.md:105`) | Trap |
| **Tier 1.5 speculative guards** (unboxed field shape and tag): `emitDeoptJump` → `$deopt` epilogue (`speculate.go:610-619`, `compile.go:1047-1061`) | Only at instructions where `pureBefore[i]`: no side-effecting op on any path from entry and no active catch (`analyzePurePrefix` `speculate.go:426-445`; whitelist `:498-534`) | Epilogue frees live values, calls `qjs_rt_deopt` (permanent revert to Tier 1, budget 0, `aot_rt_abi.c:1582-1597`), returns `JS_UNINITIALIZED` → **interpreter** reruns this call; later calls use Tier 1. Direct-call callers retry through `qjs_rt_call*` (`direct_abi.go:1107`) | One wasted prefix; permanent loss of Tier 1.5 |
| **Inlined callee guard miss** (`inline_emit.go:9-75`) | Inline body checks run only before the callee's first mutation: arithmetic, element ops and stores are allowed only `!mutated` (`inline.go:893-910`); stores need pre-guarded receivers (`:1049-1053`); cold IC or throw → `$inline_abort` | Branch to `$inline_bailout`: materializes live virtual (scalar-replaced) objects (`escape_emit.go:534-570`), redoes a deferred lookup, then makes the **normal Tier 1 call** in the same function | Cheap, no function exit; this is why inline bodies are so restricted |
| **Loop versioning** (`loopver.go:10-30`, `loopver_emit.go:225-265`) | Pre-loop guard failure → `$bail` → fallback loop. **Mid-loop** bail only before any heap write in the current iteration (`:945-957`) | `$mid_bail` restores iteration-start snapshots of promoted locals, re-boxes canonical slots, flushes the interrupt counter, continues in the generic `$L_fallback` loop | Cheap; **the only real mid-execution exit, and it stays inside one Wasm function** |
| **Global constant cell, IC miss, direct-call guard miss** | Anywhere | In-place slow path | Slow path cost |

## 5. Feasibility of mid-function deopt

**Wasm features enabled today** (`wasm.go:140-154`)
- Explicitly set: bulk memory, tail calls, SIMD, epoch interruption per engine kind, `MemoryMayMove(false)`.
- Multi-value: not set, so the Wasmtime default (on) applies; none of our code uses it (`wasmgen/contract.go:25`; baseline signatures all have one result).
- Exceptions, GC and function-references: never enabled. Go setters exist (`wasmtime-pure-go/config_feat_gc.go:6-27`).
- Stack switching: the C header has it (`gen/include/wasmtime/config.h:351`), but **wasmtime-pure-go has no binding**. Wasmtime is v51.0.0 (`embedded/embedded.go:9`); qngg pins v0.51.4.
- Usage: tail calls appear only in Tier 2 (`wasmgen/structure.go:497`); none found in baseline. SIMD only in Tier 2 (`wasmgen/simd.go`).
- Practical consequence: every exit must be cooperative. The optimized function writes its own state and returns or tail-calls; no one can inspect or patch Wasm frames.

**Option (b): rebuild an interpreter frame and resume `JS_CallInternal`.** This is the most direct.
- A new C helper in `aot_rt_abi.c` would:
  - allocate a `JSAsyncFunctionState`-like block with `async_func_init`'s layout;
  - fill owned args, vars and the operand stack from a spill buffer the optimized code writes to the shadow stack;
  - set `cur_pc`, `cur_sp`, `var_refs` and `cur_gc_obj = NULL`;
  - call `JS_CallInternal(ctx, JS_MKPTR(JS_TAG_INT,s), this, new_target, argc, argv, JS_CALL_FLAG_GENERATOR)`;
  - free the block afterwards.
- No patch to `quickjs.c` is needed, because `done:` handles `JS_FUNC_NORMAL` frames correctly. `throw_flag` makes "resume with an exception" free.
- Inlined frames: run the innermost frame first, push its result on the caller's rebuilt stack, then resume the caller. Before resuming the callee, link the caller's frame (with `cur_pc` set) into `rt->current_stack_frame` so backtraces stay correct.
- Pieces the rebuilder must handle:
  - **Captured variables.** AOT creates *detached*, GC-listed var_refs from the start (`qjs_rt_new_var_ref`, `aot_rt_ops.c:1572-1592`). The interpreter expects *attached* ones (`pvalue` into `var_buf`, `stack_frame`, `var_ref_idx`, not on the GC list; `quickjs.c:17693-17741`). Each must be converted: copy the value into `var_buf`, then `remove_gc_object`.
  - **Finally blocks.** Baseline clones gosub/ret per return stack (`cfg.go:238-245`). Exits inside a cloned finally must synthesize the `int` return-pc values and map back to the original pc.
  - **Operand stack format.** It must hold `JS_TAG_CATCH_OFFSET` markers and for-in/for-of iterator triples in interpreter format.
  - **Refcounts.** Borrowed or unboxed values must be dup'd or boxed. Baseline already has a refcount verifier and `emitStackWaterfall` to build on.
  - **Mapped `arguments`.** It aliases `arg_buf` through var_refs; simplest to make such functions ineligible.
  - **pc mapping.** It is already exact: compiled code uses the same bytecode offsets for `cur_pc`.
- Downside: the rest of the call runs at interpreter speed, and with no OSR entry a hot loop stays interpreted until the function returns.

**Option (a): baseline resume entries.** Wasm has no computed goto, so a resume entry needs either:
- a dispatcher-mode body: baseline already has `emitDispatcher`, a `br_table` over block IDs used for irreducible CFGs (`compile.go:1195-1222`); or
- per-site copies.

A uniform resume signature, the compiled-function signature plus a `statePtr`, reached by `return_call_indirect` (tail calls are on) would drop the optimized frame. The costs are a second cold copy of each function's baseline code and a state-map at every site. Compiling it lazily at deopt time means a synchronous Cranelift compile. A hybrid may work best: interpreter resume now (option b), baseline resume or OSR entry later.

**Prior position.** `docs/archive/perf-v2-roadmap.md:179-181` explicitly recommended *against* mid-function OSR deopt (state-map size, Cranelift time) in favour of the pure-prefix plus loop-versioning model.

## 6. C-side constraints and blockers for a new tier

- **Garbage collection.** QuickJS never scans stack frames: values held in Wasm locals are kept alive by refcounts. There is no GC map requirement, and a moving GC is ruled out (`perf-v2-roadmap.md:175-177`).
- **Frame consumers.** `build_backtrace` (`quickjs.c:8462-8520`) needs a correct `cur_func`/`cur_pc` chain *at throw time*. Other readers of the current frame: `is_strict_mode` (`:3195`), `JS_GetActiveFunction` (`:17673`), mapped arguments (`:16900`), `JS_GetScriptOrModuleName` (`:31981`), direct eval (`:38536`; eval and `with` are unsupported by baseline, `cfg.go:154-166`).
  - Real inlining therefore needs synthetic frames, or a guarantee of no throw or call inside inlined code, which is what today's restrictions enforce.
  - `get_var_ref` dereferences `sf->var_buf`, which is NULL for AOT frames, so every captured variable must be pre-created before `js_closure`.
- **Two code levels per function.** Only `aot_slot` and `aot_fallback_slot` exist; `qjs_rt_speculate` refuses when the fallback slot is set. A third or fourth tier needs more slots or guard chaining.
- **Generators and async functions are never compiled.** This is enforced in bind (`aot_rt_abi.c:1134`), tier-up (`:1528`) and baseline (`cfg.go:118-120,161-163`).
- **Compile hooks cannot re-enter qjs.wasm** (`aot_in_tierup`, process-global). Tier-up compilation is synchronous on the JS thread.
- **Thresholds.** `call_count` is u16 with `0xFFFF` as a sentinel, so the threshold is capped at `0xFFFE` (`aot_rt_abi.c:1326-1333`).
- **Assumptions are checked at use, not invalidated.** Code is never invalidated; if the new tier hoists `proto_epoch`, gconst or `num_elems` checks across calls, it must re-check after each call.
- **No unloading.** No per-instance free path was found: modules are released when the controller closes, and table slots are recycled only on unbind.