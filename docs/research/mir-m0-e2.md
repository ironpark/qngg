# MIR M0 E2': baseline deopt stress and interpreter resume

Results of experiment E2' (and the E3 size measurements) of docs/mir-plan.md, on branch `worktree-agent-a904bb03bf569d605`, based on e710b74.

**Verdict: go.** Resuming a compiled call in the interpreter mid-function through the generator path is sound and practical:
- The Tier 1 baseline compiler deopts at 97% of the instruction boundaries of the Octane and Web Tooling code. The remaining 3% are excluded by construction, and each exclusion has a stated reason.
- The full parity, fuzz seed, Octane leak, tier-up, snapshot and interruption corpus passes under four fixed seeds, with every deopt category exercised.
- Targeted sweeps deopt at every reachable boundary of their scripts, one deopt per run. Each run matches the interpreter exactly, `Error.stack` text included, and leaves the QuickJS heap identical to a run without deopts.

One finding changes the plan: a resumed frame costs about 2.5 interpreter frames of C stack (see "Open problems").

## What was built

### C helper `qjs_rt_deopt_resume` (`internal/qjswasm/aot_rt_deopt.c`)

**Signature:**

```
JSValue qjs_rt_deopt_resume(ctx, func_obj, this_val, new_target, argc, argv,
                            JSValue *buf, uint32_t pc, uint32_t nstack,
                            JSStackFrame *aot_sf, uint32_t flags)
```

**Buffer contents.** `buf` holds `arg_count` args, then `var_count` vars, then `nstack` operand stack values. Every value is owned and in interpreter form:
- Catch offsets carry their handler's pc.
- A finally block's return address is the `js_int32(pc)` that `OP_gosub` pushes.
- Captured variables are not written: their values come from the compiled frame's var_refs.

**Steps:**
1. Check the C stack with `js_check_stack_overflow`. On overflow it frees the buffer and throws.
2. Lay out an `async_func_init` frame on the C stack (`alloca`): `max(arg_count, argc)` args (extras dup'd from argv), vars, `stack_size`, and the var_refs array.
3. Convert each captured variable, mapped through `vardefs[].var_ref_idx`. It moves the value into the slot first, because of the union. If the var_ref's refcount is 1, it frees the var_ref. Otherwise it calls `remove_gc_object`, marks the var_ref attached (`pvalue`, `var_ref_idx`, `stack_frame`), drops the compiled frame's reference, and NULLs the compiled slot so the compiled epilogue skips it.
4. Unlink `aot_sf` if it is `rt->current_stack_frame`.
5. Call `JS_CallInternal(..., JS_CALL_FLAG_GENERATOR)` with the call's `this`, `new_target`, `argc` and `argv`.
6. Relink `aot_sf`, so the compiled epilogue pops it as usual.
7. If `sf->cur_sp != NULL` afterwards, the entry poll fired before the frame was entered: `close_var_refs` plus free `arg_buf..cur_sp` (what `async_func_free` does).

**`OP_init_ctor` patch.** It now reads `sf->cur_func` instead of `func_obj`, because on the generator path `func_obj` is the `JSAsyncFunctionState` pointer. The patch was regenerated with `diff -up` (only the hunk headers after it shift).

**Other exports.** `qjs_rt_deopt_stress_check(ctx, pc)` is an xorshift64 draw, or a "fire at check N" knob. `QJS_DeoptStressState()` returns the address of the per-instance state: seed, rate, fire_at, knobs, and 22 counters.

### Baseline stress mode (`aot/internal/baseline/deopt_stress.go`)

**Turning it on:**
- `Options.DeoptStress`, or `QNGG_AOT_DEOPT_STRESS=<seed>[:rate]` (rate defaults to 0.01) through the aot package.
- Tests can enable it for one runtime with `ConfigureDeoptStress`.
- It forces speculation (Tier 1.5) off, skips Tier 2, and adds a cache-key bit plus the stress imports' hash.

**What each site does.** Before each instruction of a reachable block it emits `call qjs_rt_deopt_stress_check; if`. The branch then:
1. Allocates the buffer on `__stack_pointer`.
2. Moves every owned value into it: args, non-captured vars, stack slots.
3. Dups read-only args, which alias argv.
4. Boxes i32/f64 locals and slots.
5. Writes catch offsets with the handler's pc and finally return addresses with the original return pc.
6. Branches to a shared exit block between `$deopt` and `$unwind`.

The exit calls the helper and returns its result. It frees nothing, since the buffer owns everything. For fast-ABI bodies it runs the lazy-frame epilogue, with the exception variant if the result is `JS_EXCEPTION`.

**Inputs the exit reads:**
- `new_target`: from `rt->aot_cur_new_target` for generic bodies; `undefined` for fast-ABI bodies, which are never constructors.
- `aot_sf`: from `rt->current_stack_frame` for generic bodies; the lazy or eager frame for fast-ABI bodies, or 0.

**Gotos.** A site at a `goto` resumes at the goto's target. This also covers the gotos the gosub cloner adds after a pushed or popped return address.

**Finally return addresses.** The cloner records, per output instruction, the return stack it was cloned for. Each return address's slot is the depth of its placeholder push: the cloner's own `stackPos` drifts after `nip_catch`.

**Optimizations disabled under stress.** These span instruction boundaries:
- borrowed operands (`analyzeBorrowedObjs`)
- the borrowed `this` local
- loop versioning
- fused object literals
- fused `typeof` comparisons

### Default codegen is byte-identical

- The two new imports come last in the `rtImport` enum and stay out of `RuntimeManifestHash`. They are imported only by modules that use them.
- `CompilerVersion` stays `baseline-v2.14`, and the fingerprint digest is unchanged.
- I compiled all 8 Octane suites and all 18 Web Tooling bundles at e710b74 and on this branch, with speculation on and off. The 52 module SHA-256s, the bytecode hashes and the manifest hash are identical.

## Review items and what each required

| Item | Outcome |
|---|---|
| `OP_init_ctor` uses `func_obj` | Patched to `sf->cur_func`. The mutant fails `TestDeoptStressDerivedCtor` ("not a constructor" at the default derived constructor `class E extends A {}`, deopt at check 297). Under the parallel test run it hung Wasmtime. |
| Interrupt poll before the generator branch | `cur_sp != NULL` means never entered; release the frame. Tested with a knob that forces the entry poll to fire at every boundary of a script (frame holds a shared var_ref, a for-of iterator and a finally return address). |
| Unlink the AOT frame | Generic: unlink `rt->current_stack_frame` if it is the dispatch frame. Fast ABI: the lazy or eager frame. The mutant shows the function twice in `Error.stack`. |
| var_ref conversion | As designed in §6.3. Mapped `arguments` needed nothing extra: the parser captures every argument of such functions, so the same conversion covers them (`mapped_args` counter is non-zero everywhere). |
| `new_target` | Read from `rt->aot_cur_new_target` at the site. Correct for Tier 1: dispatch and the direct-call helpers keep it current for the duration of the call, which is what `qjs_rt_get_new_target` already relies on. Inlined frames (MIR) will still need it in frame state. |
| gosub cloning | Original pc plus synthesized return-pc ints. Slots come from the placeholder push's depth. |
| Catch markers, for-in/for-of | The catch offset gets the handler's absolute pc. The for-of triple and for-in enumerator already match the interpreter's layout. |
| Constructors | Base, derived before and after `super()`, `check_ctor_return` (a constructor returning an object), `new.target`, the default derived constructor. |
| `this`, arguments | Sloppy `this` (undefined becomes global, a primitive receiver), strict `this`, rest parameters, unmapped and mapped `arguments`, `argc` below and above `arg_count`. |
| `home_object` / `super` | `super.m()` and `super.getter` in classes and object literals, arrow capturing `this`. |
| Fast ABI | Covered (`fast_abi` counter non-zero). `argv` = the buffer's args. |
| Dispatcher mode | **Excluded.** No function in Octane, Web Tooling or the test corpus compiles in dispatcher mode (0 of 130,068 bodies): JS source does not produce irreducible CFGs; only mutated bytecode does. The mode leaves such functions without sites rather than ship untested ones. |
| Deopt inside try / catch / finally | Covered: the `try`, `catch_handler` and `gosub` counters. |

## Coverage

**Static, over the Octane and Web Tooling code.** There are 6,099,525 boundaries in reachable blocks, counted per compiled body (a function with a fast-ABI variant counts twice). Sites cover 5,924,160 of them (**97.12%**). Exclusions:

| Reason | Boundaries | Why |
|---|---|---|
| fused compare+branch | 166,129 (2.7%) | No materialized state between the compare and the branch |
| split `get_loc0_loc1` | 8,199 | Both halves have one pc, so resuming at the second would rerun the first |
| dead catch handler | 1,037 | Emitted as `unreachable` |
| dispatcher mode | 0 | See above |

Two functions (one in prettier, one in typescript) exceed the SSA cost cap only under stress and stay on the interpreter.

**Dynamic.** The targeted sweeps deopt once at every stress check their scripts reach: 26 to 576 runs per script, each with exact parity and heap equality.

## Tests

### `aot/deopt_stress_test.go`: targeted sweeps

Every sweep run is compared with the interpreter on its string result. Runs that throw compare error text and the full stack.

**Leak check.** The heap after a GC (objects, strings, atoms, malloc count and bytes) must equal that of the same script's baseline run without deopts. `WithLeakCheck` only sees Go value handles, so it is not enough on its own.

**Tests:**
- CapturedVars
- Finally (including nip_catch in finally and for-of inside finally)
- DerivedCtor
- Iterators
- Exceptions: `Error.stack` text, and the function appears once
- Uncaught
- ThisArgsSuper (sloppy and strict)
- FastABI
- Nested (40 seeds at rate 0.15, heap compared)
- EntryInterrupt: knob at every boundary; object, string, atom and malloc counts compared after rerunning and dropping the script. Byte totals differ by phase even without a leak.
- InterruptAfterResume (context cancel inside resumed frames)
- StackOverflow

### `aot/deopt_stress_corpus_test.go`: `TestDeoptStressCorpus`

It runs these tests in a child process per seed (`1:0.01`, `2:0.002`, `3:0.02`, `4:0.0005`):
- `TestBaselineQuickJSSuites`
- `TestBaselineTestdataParity`
- `TestBaselineOctaneParityAndGCLeak`
- `FuzzBaselineDifferential` (seed corpus)
- `TestTieredOctaneRichardsParity`
- `TestTieredSnapshotRestoreSafety`
- `TestTieredInterruption`
- `TestTieredCacheHitAcrossRuntimes`
- `TestDirectABIInterruptionInRecursion`
- `TestBaselineLoopVerInterruptParity`
- `TestBindInterrupt`
- a mixed-feature script (8 derived seeds)
- a forced entry-interrupt run (4 derived seeds)

It requires 14 categories to be non-zero for every seed.

**Exclusions from the corpus:**
- Tests that assert Tier 2 or speculation (`TestTieredHotAutoCompilesAndMatchesInterpreter`, `TestTieredAutoTier2PromotionWithLeakCheck`, `TestInterruptCoarseningCancellationNestedAndSpecAcceleration`) fail in stress mode by design, so they are left out.
- The corpus test skips under `-short` and `-race`.

**How counts are collected.** Each runtime's counters are collected when it closes. Runtimes killed by a context interrupt cannot be read back, so `entry_interrupt` counts come only from the forced-knob runs.

**Per-seed counts** (last run; counts vary by about 0.05% between runs of one seed, from GC timing):

| Counter | 1:0.01 | 2:0.002 | 3:0.02 | 4:0.0005 |
|---|---|---|---|---|
| runtimes | 73 | 73 | 73 | 73 |
| stress checks | 145.4M | 247.4M | 116.0M | 347.1M |
| resumes | 1,454,823 | 493,279 | 2,320,769 | 174,653 |
| captured var_refs (frames) | 15,423 | 4,058 | 24,226 | 1,534 |
| var_ref shared with a closure | 6,740 | 1,967 | 9,128 | 969 |
| cloned gosub (in finally) | 267 | 116 | 182 | 81 |
| derived ctor before super | 612 | 138 | 1,171 | 73 |
| derived ctor after super | 860 | 185 | 1,414 | 103 |
| for-of | 1,619 | 419 | 2,427 | 194 |
| for-in | 1,048 | 326 | 1,163 | 187 |
| try (catch offset on stack) | 765 | 333 | 667 | 205 |
| in catch handler | 429 | 187 | 298 | 122 |
| interrupt at entry | 4 | 4 | 4 | 4 |
| exception after resume | 391 | 92 | 747 | 36 |
| nested AOT→interp→AOT | 1,443,150 | 481,183 | 2,303,817 | 142,835 |
| fast ABI | 224,331 | 63,583 | 306,746 | 17,570 |
| mapped arguments | 14,595 | 2,254 | 33,606 | 590 |
| constructor calls | 34,825 | 2,231 | 112,367 | 423 |
| at goto | 19,235 | 8,758 | 23,566 | 3,186 |
| argc > arg_count | 13,133 | 2,120 | 30,120 | 534 |

Most resumes are nested: once a frame resumes, the rest of its body runs in the interpreter, and the compiled functions it calls deopt again.

## Mutation check

Each mutant was built and run against the targeted tests, then reverted. After reverting, rebuilding and `make build-linux` left `qjs.wasm` and `qjs.symbols` unchanged.

| Mutant | Killed by |
|---|---|
| Skip var_ref conversion | CapturedVars, DerivedCtor, Nested, ThisArgsSuper |
| Skip frame unlink | Exceptions, Uncaught, Finally (duplicate `at <eval>` frame in `Error.stack`) |
| Skip `OP_init_ctor` patch | DerivedCtor ("not a constructor" in `class E extends A {}`); hung Wasmtime in the parallel run |
| Skip never-entered cleanup | EntryInterrupt (one object more on the heap) |
| Wrong gosub return pc (pc of the instruction before) | Finally |
| Catch offset pc 0 (extra) | DerivedCtor, Exceptions, Finally, Iterators, StackOverflow |
| No dup of read-only args (extra) | CapturedVars, StackOverflow, plus a Wasm trap |

The heap comparison was added after finding that `WithLeakCheck` only tracks Go handles. Without it, the never-entered mutant survives.

## E3: sizes and counts (no timings)

All Tier 1 code of 8 Octane suites (with base.js) and 18 Web Tooling bundles. Sites are at **every** boundary, so these numbers bound a MIR tier whose guards cover only some boundaries from above.

**Totals:**

| | Octane | Web Tooling | All |
|---|---|---|---|
| Tier 1 module bytes, default | 7,961,731 | 480,780,867 | 488,742,598 |
| Tier 1 module bytes, stress | 28,070,782 | 1,936,350,386 | 1,964,421,168 |
| growth | +252.6% | +302.8% | +301.9% |
| sites / boundaries | 84,302 / 86,037 | 5,839,858 / 6,013,488 | 5,924,160 / 6,099,525 |
| distinct resume states | 83,160 | 5,741,190 | 5,824,350 (0.98 per site) |
| check bytes (call + if + end) | 736,894 | 50,052,457 | 8.6 per site |
| spill bytes | 14,128,358 | 1,040,545,183 | 178.0 per site |
| shared exit bytes | 86,169 | 7,486,362 | 58.2 per body |

**Per-suite growth.** Octane ranges from +157% (Richards) to +324% (NavierStokes); Web Tooling from +172% (chai) to +352% (babel). Spill bytes per site range from 87 (Richards) to 319 (NavierStokes).

**Values spilled per site:**

| | n | mean | p50 | p90 | p99 | max |
|---|---|---|---|---|---|---|
| args + non-captured vars + stack | 5,924,160 | 12.3 | 7 | 18 | 126 | 610 |
| with bytecode liveness | 5,924,160 | 6.2 | 4 | 10 | 46 | 607 |
| captured vars (moved from var_refs, not spilled) | 5,924,160 | 17.7 | 0 | 2 | 452 | 3,224 |

Bucketed: 37% of sites have 4–7 values and 29% have 8–15; with liveness, 39% have 4–7 and 31% have 2–3. The liveness used here is a backward dataflow over args and vars; values live into a catch handler count as live throughout.

**What the numbers say:**
- Spill code dominates: 178 B per site, about 14.5 B per spilled value. A store is `local.get buf; <value>; i64.store`, and an f64 value adds boxing. Liveness halves the values.
- Sharing states by pc barely helps when every boundary is a site (0.98 states per site). It helps only between a goto and its target, and between gosub clones.
- Captured variables cost nothing in the spill: the helper moves them from the var_refs. The first version wrote placeholders for them, which was over half the spill bytes (405 → 178 B per site).
- The cost per site is small, but at every boundary it multiplies module size by about 4. A MIR tier must keep sites rare and dead slots out, as §6.5 assumes.

**Not measured.** I did not measure a resume-cost microbenchmark, because other agents were running on the machine.

## Open problems and corrections to docs/mir-plan.md §6

1. **C stack per resumed frame (new).** Resuming leaves the compiled Wasm activation, its spill buffer, the `qjs_aot_dispatch` frame, the helper's alloca copy and a second `JS_CallInternal` frame on the stack. At the default stack size, a recursive function reaches:

   | Mode | Depth |
   |---|---|
   | Interpreter | 500 |
   | Tier 1 | 1,100 |
   | Every frame resumed | 200 |
   | Rate 0.05 | 300 |

   EarleyBoyer under stress therefore hits "Maximum call stack size exceeded" at seed `3:0.05` and `3:0.03` (it passes at 0.02, so the corpus uses `3:0.02`). The overflow is a clean `RangeError` without leaks (`TestDeoptStressStackOverflow`), but it is a behavior change that deopts can introduce.

   §6.2 resumes from inside the compiled frame. A cheaper design would avoid that: the compiled function returns a deopt sentinel plus its spilled frame to `qjs_aot_dispatch`, and the `JS_CallInternal` that called dispatch continues in its own interpreter loop from the rebuilt frame. That adds no C frames and frees the Wasm activation. It would need a small `JS_CallInternal` patch at the AOT hook.
2. **Mapped `arguments` need no special case.** §6.3 plans to keep such functions out of O2. Every argument of such a function is captured, so the general var_ref conversion handles it.
3. **`new_target`.** Reading `rt->aot_cur_new_target` at the site is correct for non-inlined frames. §6.1's frame-state slot is needed only for inlined frames.
4. **`this`.** The generator path reads `this` only through `OP_push_this` (and for sloppy coercion). Passing the call's raw `this` is enough; it need not be dup'd into the frame state (§6.2 step 9 lists "free this").
5. **gosub return slots.** Record the placeholder push, not a stack position: positions computed during cloning drift after `nip_catch` (2,727 Octane and Web Tooling boundaries failed a consistency check against the operand stack until the slots came from the push).
6. **Dispatcher-mode functions** do not occur from JS source. O0 or O2 can leave irreducible CFGs without deopt sites.
7. **Entry-interrupt counts in natural runs** are invisible, because qngg refuses memory reads after a context interrupt. Coverage of that path comes from the forced-knob tests.
8. **Loop versioning, borrowed operands and the fused literal/typeof forms** keep values where the interpreter has none across a boundary. A MIR frame state must either materialize them at exits or treat those spans as no-deopt regions.

## Files

- `internal/qjswasm/aot_rt_deopt.c`
- `internal/qjswasm/patches/quickjs.patch` (`OP_init_ctor`)
- `internal/qjswasm/qjswasm.cmake`
- `aot/internal/baseline/deopt_stress.go`
- `cfg.go`: gosub return stacks, `buildCFGOpts`
- `compile.go`, `abi.go`, `emit.go`, `ops_arith.go`, `direct_abi.go`
- `aot/deopt_stress.go`, `baseline.go`, `tiered.go`, `cache.go`
- `aot_bridge.go` and `internal/aotbridge/bridge.go`: `DeoptStressProvider`, `CloseNotifier`
- `wasm.go`
- Tests: `aot/deopt_stress_test.go`, `aot/deopt_stress_corpus_test.go`, `aot/deopt_stress_e3_test.go` (`QNGG_E3_REPORT=1`)
