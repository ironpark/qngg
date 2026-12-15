# Octane after the MIR cutover

At `80bb750`, the best shared target is **creating and initializing objects**, especially in RayTrace and DeltaBlue. EarleyBoyer loses O2 code between compilation and installation. Crypto still reaches generic indexed access from optimized loops. Richards spends almost all its time in O2, including 18.8% of the suite in two generated helpers. NavierStokes spends 96.3% in the separate numeric Tier 2.

The supplied 5.91× over QuickJS-NG and ~8× gap to v8go are context. This is a warmed AOT profile. It does not measure either ratio or explain the whole V8 gap.

## Native self time

Percent of macOS `sample` stacks with Wasm present (N). Columns are disjoint, rounded to 0.1%. O0/O2 include generated Wasm helpers. T2 is automatic numeric code. RX combines pattern JIT and regexp C. RT is the profiler's AOT C helper group, P property/shape, GC includes refcounts, A allocator, VM the profiler's interpreter group, C remaining guest runtime including strings, H host frames and bridges.

| Suite | N | O0 | O2 | T2 | RX | RT | P | GC | A | VM | C | H |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| Richards | 2590 | 0.1 | 97.5 | 0 | 0 | 0.5 | 0.5 | 0.6 | 0.6 | 0.1 | 0.0 | 0.1 |
| DeltaBlue | 2638 | 0.7 | 56.4 | 0 | 0 | 9.2 | 9.6 | 7.6 | 9.7 | 2.8 | 2.1 | 1.9 |
| Crypto | 2812 | 0.4 | 81.7 | 0 | 0 | 2.6 | 12.3 | 0.1 | 0.2 | 0.7 | 1.7 | 0.2 |
| RayTrace | 2816 | 15.2 | 33.9 | 0 | 0 | 19.2 | 6.9 | 8.7 | 9.2 | 3.1 | 2.1 | 1.7 |
| EarleyBoyer | 2906 | 48.7 | 4.2 | 0 | 0 | 15.7 | 0.4 | 17.7 | 9.6 | 1.0 | 2.4 | 0.2 |
| RegExp | 2937 | 26.7 | 0 | 0 | 38.4 | 2.3 | 2.1 | 6.2 | 6.3 | 7.3 | 7.6 | 3.1 |
| Splay | 2531 | 25.8 | 9.9 | 0 | 0 | 8.0 | 4.1 | 23.4 | 11.0 | 0.2 | 10.7 | 6.9 |
| NavierStokes | 2600 | 0.0 | 3.6 | 96.3 | 0 | 0.1 | 0 | 0 | 0.0 | 0.0 | 0 | 0 |

**Interpreter attribution.** `JS_CallInternal` dispatches compiled JS too. Its self share in table order was 0.0/1.8/0.4/2.7/0.8/4.4/0.1/0.0%. VM also includes C calls, constructors and closures (`js_call_c_function` alone 3.0% on RegExp). Only EarleyBoyer skipped any bytecode, `sc_jsNew` at PC 73, unsupported `with_get_var`. No native or guest samples named a deopt/resume helper. The VM column bounds possible interpreter-loop self time. Exact interpreted bytecode time inside the dispatcher is unresolved.

**Boundary attribution.** `_platform_memmove` and `wasmtime_builtin_memory_copy` together account for 6.1 points of Splay, 2.6 RegExp, 1.3 DeltaBlue, 0.8 RayTrace and 0.2 Crypto. Remaining H is under 1% everywhere. Separate busy samples without Wasm were 1.1/0.3/3.6/1.1/1.3/0.1/1.4/3.1% of busy samples, including background compilation. Neither view isolates entry/exit latency.

## Which operations survive optimization?

Native numbers below are self % unless marked inclusive. Guest percentages use **all** guest samples in each suite. Walk from leaf to the first JS body, skipping compiler helpers named `$…`, then charge the frame immediately below that body to its operation. This includes work inside that helper and stops attribution at nested JS bodies. O2 here requires the owning body to be in `spec`. Prefix `qjs_rt_` omitted. Inclusive shares overlap and guest sampling can strongly favor polling sites.

| Suite | Native evidence | Guest operation and owner |
|---|---|---|
| Richards | `schedule` 26.3, `$o2_direct_call` 15.0, `$lazy_frame_enter` 3.8 | O2 direct helper 23.3, lazy frame 20.8. `schedule` alone accounts for 9.7 direct, line 715 for 10.0 frame. Generic constructor 0.7, field put 0.6. |
| DeltaBlue | `Plan.execute` 28.0, `JS_RunGC` 3.9, `put_field_ic` 3.8 (18.2 inclusive), `find_hashed_shape_prop` 2.5 | O2 put 18.3 (12.1 in `Variable`), `call_ctor` 8.4, direct 7.8, `$intr_arr_push_ok` 3.7. O0 `OrderedCollection` spends 12.4 in `call_ctor` for `new Array()`. Native `js_array_constructor` 10.2 inclusive. |
| Crypto | `am3` 53.9 across bodies, `JS_GetPropertyInternal` 4.2, `js_get_fast_array_element` 3.0, `JS_GetPropertyValue` 1.7 | O2 `get_array_el` 13.7, `put_array_el` 5.0 (11.3 and 3.5 in `am3`), `to_propkey` 7.0 (3.5 `montReduce`, 3.0 `bnpSquareTo`), `$arr_append` 3.6. Native inclusive get/put/key 11.2/4.1/0.5. `js_string_charCodeAt` 0.5 guest inclusive. |
| RayTrace | `free_object` 4.6, `new_shape_obj` 4.0, `js_malloc_rt` 3.4, `js_free_rt` 3.2, put 2.9 | O2 put 26.1 (13.0 in sphere `intersect`), `alloc_obj` 23.6, `QJS_FreeValue` 8.1, `call_ctor` 5.7. Native inclusive put/alloc 16.6/10.4. `js_math_pow` 0.2 guest inclusive. |
| EarleyBoyer | `call_ctor` 10.0 (25.8 inclusive), `free_object` 7.0, `$call2` 6.0, `$call1` 4.7, `JS_RunGC` 4.5 | O0 `rewrite_nboyer`, `one_way_unify1_nboyer`, `rewrite_args_nboyer` charge 15.1/8.2/7.4 to `call_ctor`. O2 `instanceof_ic` 0.7, ctor and alloc ~0.1 each. `fclosure` 1.1 guest inclusive across tiers. |
| RegExp | Pattern JIT 17.2, regexp C 21.2 including `js_regexp_exec` 7.5, `qjs_lre_exec_jit` 6.8, `js_regexp_Symbol_replace` 2.7. Strings 6.2. | No O2 body sampled. O0 `Exec` charges 27.6 to `call1` for `re.exec`, 7.0 to free. `js_string_replace` and `js_string_split` 23.5/1.6 guest inclusive. |
| Splay | `splay_` 25.2, `js_free_value_rt` 10.7, `free_object` 9.6, `js_free_rt` 5.5, `new_lit_obj` 3.3 | O2 `SplayRun` free 26.1. `GeneratePayloadTree` add 11.6 (string concat), `new_lit_obj` 8.3, `array_from` 5.5, `JS_AtomToValue` 5.0. O0 `splay_` put 7.3, ctor 6.4. |
| NavierStokes | T2 `lin_solve` 78.8, `advect` 10.2, `project` 4.3. O2 `queryUI` 3.3. | O2 free 0.1, no substantial generic operation. O0 `Field` closure creation 0.1. |

## Admission and deoptimization

Guest EvalStats give bound/skipped, O2 installations (can include replacements), installed inline sites and T2 functions. The last three columns come from a separate observation run. D/I/B count compiled batch direct, inlined and intrinsic sites including code that may fail installation. Declines count empty admission reasons before a batch can rescue direct targets. I/R/G count invalidations, recompiles and functions given up. These are events at different stages.

| Suite | Guest N | Bound/skip | O2 | Inline | T2 | D/I/B | Declines | I/R/G |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| Richards | 4971 | 69/0 | 20 | 20 | 1 | 16/21/0 | 5 | 0/0/0 |
| DeltaBlue | 5000 | 105/0 | 62 | 155 | 1 | 48/155/47 | 11 | 4/4/0 |
| Crypto | 5001 | 163/0 | 53 | 27 | 2 | 61/16/11 | 8 | 5/4/1 |
| RayTrace | 4782 | 92/0 | 24 | 34 | 1 | 12/36/15 | 2 | 0/0/0 |
| EarleyBoyer | 4904 | 440/1 | 11 | 0 | 0 | 44/2/0 | 11 | 0/0/0 |
| RegExp | 4766 | 50/0 | 0 | 0 | 1 | 2/0/3 | 6 | 0/0/0 |
| Splay | 4763 | 51/0 | 13 | 5 | 1 | 16/5/0 | 2 | 2/1/1 |
| NavierStokes | 3960 | 67/0 | 7 | 2 | 7 | 8/2/0 | 3 | 0/0/0 |

`aot/speculate.go` defaults to 256 calls, at most 512 instructions and 96 ICs (128 for async direct targets). `mir_o2_policy.go` requires a benefit such as profitable calls, unboxed loads, loop versions or eliminated work. Recompile caps are three, one from 50 instructions, zero from 120 unless inlining warrants one. Lines below refer to concatenated `octane.Suite.Source`. Shares are guest time attributed to the innermost JS body including helpers.

| Suite | Where O2 coverage ends |
|---|---|
| Richards | `schedule` L579 owns 52.9% in O2. Benefit declines include `Packet` L906 (0.8%) and `Scheduler` L490 (0.1%). Little O0 opportunity. |
| DeltaBlue | `OrderedCollection` L450 (17.0%) and `Constraint` L547 (1.8%) reached done with zero slot, no admission callback. Only 8/2 and 6/1 instructions/ICs. Consistent with insufficient feedback before admission. Their stores create `elms` and `strength`, and Array construction has no matching intrinsic. Exact early return unknown. |
| Crypto | `am3` L499 admitted for loop versioning. 22 of 44 loops versioned suite-wide. `BigInteger` L449 declined (0.2%). `bnCompareTo` L678 hit the 52-instruction function's one-recompile cap in one run, survived in another. |
| RayTrace | `rayTrace` L1100 (24.2%, 12.5 native self) has 321 instructions but **152 ICs**. Exceeds both caps on ICs. `intersect` L817 (18.4%) and `testIntersection` L1071 (16.2%) reach O2. |
| EarleyBoyer | L3995/4026/4021 own 42.1/26.0/10.4% in O0. All fit (76/26, 88/23, 31/9). First two admitted for direct calls. All three had a nonzero spec slot, ready O2, done, never live, zero invalidations. This identifies failed live verification in `installReadyEntry`. Epoch, target and inlinee checks share that exit. L4663 declined, L4158 still idle. |
| RegExp | `Exec` L465 (47.9%, 32/4) and `runBlock1` L664 (12.0%) declined on benefit. Seven blocks exceed 512 instructions including `runBlock0` L524 (15.9%, 657/66) and `runBlock11` L1752 (5.9%, 3074/683). Pattern JIT is independent. |
| Splay | `splay_` L713 (27.9%, 113/35) invalidated twice, recompiled once and stayed O0 in both runs. Saved site counts at PCs 120/210 were 6/2, both `put_field` (`left`/`right`). No sustained compile loop. |
| NavierStokes | T2 guards exclude hot kernels from O2 registration (`aot/eval.go`). O0 `Field` L715 owns 0.1%. `dens_step` L692 and `vel_step` L699 had benefit declines but also appeared live as compiled targets. |

## Rechecking the v2 roadmap

* **Instanceof** has an eight-hop inline walk in `mir/codegen/fast_ic.go`. EarleyBoyer fallback was 0.5% native inclusive. There were still 25 `inline: ic site instanceof` rejections and three loop rejections. The remaining opportunity is inlining.
* **Object literals** already fuse up to eight properties in `fast_ic.go`. Splay had 394 guest samples under `new_lit_obj`, zero under `define_field`. Allocation and destruction remain. Constructor templates and escape analysis are active too. RayTrace virtualized 7/31 candidates, EarleyBoyer 0/16 (10 escaped via phi), DeltaBlue 0/2 (both global stores).
* **C builtins** have guarded Math operations, Array push/pop and String charCodeAt in `mir/spec/intrinsics.go` and `mir/codegen/spec_call_intr.go`. The remaining large builtin paths are Array construction and regexp operations.
* **Closures** cost 0.8% native inclusive in EarleyBoyer. **Polymorphic direct calls** already support multiple arms in `mir/spec/batch_calls.go`. Richards pays for generated dispatch and frames. **Primitive length** handles strings and ropes in `mir/codegen/fast_array.go`, which also reads logical array length. No RegExp length helper hotspot.

## Ranked experiments

Estimates are **percent less suite time**, conditional on the proposed path hitting. The ordering roughly follows the sum of midpoints across equally weighted suites, discounting uncertain coverage. For example, removing a quarter to half of DeltaBlue's 18.2% inclusive put cost saves ~5–9%. No A/B tests were run. Zero or regression is possible. Do not add overlapping rows. M ≈ 1–2 engineer-weeks, L ≈ 3–6 including parity and deopt tests. Paths use MIR = `aot/internal/mir`, C = `internal/qjswasm`.

| # | Experiment and basis | Estimated saving | Size and files | Risk |
|---|---|---|---|---|
| 1 | Cache guarded shape transitions for first writes and pre-size property storage for predictable constructor prefixes. Start with `Variable` and intersection records. Target 25–50% of inclusive put work. | DeltaBlue 5–9%, RayTrace 4–8%, Splay 1–2% | L · C/`aot_rt_ops.c`, C/`aot_rt_ctor.c`, MIR/`codegen/fast_ic.go`, MIR/`opt/escape_ctor.go` | High. Inherited setters, shape lifetime, partial initialization and OOM. |
| 2 | Recover EarleyBoyer O2 installs. Count verification failures by branch first. Retry a hot first install with fresh feedback and remove unstable targets from the replacement. Aim to save 10–20% of the three bodies' 78.5% combined guest share via direct calls and guarded Pair templates. | EarleyBoyer 8–16% | M–L · `aot/speculate.go`, `aot/speculate_verify.go`, `aot/mir_o2_policy.go`, MIR/`spec/batch_calls.go` | High uncertainty. Recreated closures and epoch churn may invalidate every retry. Preserve all live checks and bound compilation. |
| 3 | Keep a fast prefix when `am3` extends the result. Range failure currently selects the generic loop (`loop_bce.go`). Test a checked append tail and integer keys for compound updates. Recover ⅓–⅔ of ~15% inclusive indexed work. | Crypto 5–10% | L · MIR/`opt/loop_bce.go`, `opt/loop.go`, `codegen/spec_array.go`, `codegen/fast_array.go` | High. Aliasing, holes, prototype setters, overflow and interrupt state. Measure range failures first. |
| 4 | Reduce direct-call and frame overhead. Specialize stable hot arms and eliminate redundant frame setup checks when a frame already exists. Target 25–50% of Richards' 18.8% and smaller callers elsewhere. | Richards 5–9%, Crypto and DeltaBlue 0–2% each | M · MIR/`spec/batch_calls.go`, `codegen/spec_call_fast.go`, `aot/internal/wasmmod/frame.go` | Medium–high. Stack traces, re-entry, invalidated fast cells and interrupt budgets. |
| 5 | Reduce payload teardown and creation costs. Try a short release path for plain final-shape records with inline properties, then a dense immediate-array literal path. Target 15–25% of Splay's 20.3% value/object frees plus part of 5.8% inclusive array creation. | Splay 4–7%, EarleyBoyer 1–3%, RayTrace 0–2% | L · C/`patches/quickjs.patch`, C/`aot_rt_ops.c`, C/`aot_rt_ctor.c`, MIR/`codegen/lower.go` | High. Cycle GC, finalizers, recursive release depth and ownership. Verify actual object classes first. |
| 6 | Guard the original RegExp exec builtin and streamline match-result allocation and capture filling. Aim at 15–30% of the 26.4% inclusive exec path, preserving pattern execution. | RegExp 4–8% | L · C/`patches/quickjs.patch`, C/`aot_rt_regexp.c`, `aot/mir_o2_feedback.go`, MIR/`codegen/spec_call_intr.go` | High. Overridden exec, lastIndex, captures, Unicode and observable arrays. Admission must recognize the gain in `Exec`. |
| 7 | Specialize the zero-argument Array constructor behind an identity/new.target guard available to O0. Target 30–60% of 10.2% inclusive constructor time. | DeltaBlue 3–6% | M · C/`aot_rt_ctor.c`, MIR/`codegen/lower.go`, `aot/internal/rtabi/imports.go` | Medium. Cross-realm Array, rebinding and subclass prototypes. |
| 8 | Permit a bounded O2 trial for hot, high-IC functions with profitable calls. Evaluate `rayTrace` at 152 ICs. Target 10–25% of its 24.2% guest share. | RayTrace 2–6% | M · `aot/speculate.go`, `aot/mir_o2_policy.go`, `aot/mir_o2.go` | Medium–high. Compile latency, code size and first invalidation ending speculation. Track generated bytes and Web Tooling impact. |

Keep Splay's store invalidations as a follow-up to #1. O0 already caches existing properties, so 25.2% self in `splay_` is a poor estimate of recoverable time. For NavierStokes, first inspect machine code in `aot/internal/wasmgen` for redundant indexing. The `lastX` recurrence in `lin_solve` constrains vectorization. The profiles provide no evidence for a profitable change to that kernel yet.

## Reproduction and limits

2026-12-15, Apple M5 Ultra, darwin/arm64, Go 1.27.4, Wasmtime 51.0.0. One-minute load 4.05 → 12.56 on a shared machine. No comparative timings. Only the category labels in `55ea4c7` differed from main.

```sh
cd benchmarks
out=$(mktemp -d)
mkdir "$out/dump"
QNGG_AOT_DUMP="$out/dump" ../scripts/profile-report.sh -no-overhead \
  -guest-duration 5s -native-duration 4s -top 80 -out "$out/run"
```

The script uses the same `workload.Guest` as `cmd/octane-profile`. Fresh processes, default 2 s minimum warm-up, ~1 ms sampling, all tearDown checks passed. Group `*.native.json` Funcs by Kind and Category, divide Self by Samples. Read guest frame names via `samples.stack → stackTable → frameTable.func → funcTable` in `*.guest.json`. T2 bodies are unnamed. In the NavierStokes dump, `wasm-tools print` shows guards g10/g12/g13 calling functions 9/11/12, defined indices 5/7/8 after four imports.

Uncovered guest modules numbered 5 Crypto, 1 each EarleyBoyer, RayTrace and NavierStokes. Native maps had 2 unbound RegExp modules and 1 Splay. Async batches vary (Crypto had 42 native vs 53 guest O2 installs). Treat sub-percent differences and exact site counts cautiously.

For internal counts, a temporary `go test -overlay` package-aot observer used the same base + suite + driver and non-strict Eval in a fresh runtime per suite. Reset `o2Counters` before Eval, log `p.fn.Line` and `why` from `o2AdmitHook`, call `run` in two 2.2 s windows, snapshot `EvalBinding.Stats()` and `o2Counters.report` after each. Read `Skipped()`, `DirectCalls/Inlined/Intrinsics` and `binding.specMgr.bySlot` before tearDown. Deduplicate aliased entries by pointer, inspect `fn().Insts`, `icCount`, `state`, `specSlot` and `o2.{ready,live,off,recompiles,counts}`. A repeat checked installation state and a targeted decode mapped Splay PCs. The two EarleyBoyer build rejections were mapped arguments. All eight suites reported zero site mismatches. Only `admission: declined` means policy refusal in the report's admission histogram. No compiler changes or forced admissions.
