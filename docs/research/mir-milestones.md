# MIR milestone records

Per-milestone measurements for the [MIR migration](../mir-plan.md), merged from the former `mir-m*.md` notes. The plan's progress table summarizes each one.


## MIR M0 측정 결과

`docs/mir-plan.md` §10 M0의 실험 결과를 모은다. 세부 자료:
- E2'/E3: `docs/research/mir-milestones.md` (병합됨, `0d36caf`)
- E5/E6: 측정 전용 브랜치 `worktree-agent-a14f59e89925c87c3`의 `benchmarks/m0/results/` (병합하지 않음). 요약은 아래.

### E2' — 인터프리터 재개 (go)

- `qjs_rt_deopt_resume`(`internal/qjswasm/aot_rt_deopt.c`)과 baseline deopt stress(`QNGG_AOT_DEOPT_STRESS=<seed>[:rate]`, 기본 꺼짐)를 구현했다.
- 기본 코드 생성은 바이트 단위로 같다(`baseline-v2.14`, 지문 digest 그대로, 런타임 manifest hash 그대로).
- 전체 코퍼스를 seed 4개(1:0.01, 2:0.002, 3:0.02, 4:0.0005)로 돌려 444만 번 재개했다. 14개 유형(var_ref, 복제된 finally, derived ctor super 전/후, for-of, for-in, try, catch handler, 진입 interrupt, 재개 후 예외, 중첩 AOT→interp→AOT, fast ABI, mapped arguments 등) 모두 실제로 발생했다. 결과는 인터프리터와 정확히 같고(`Error.stack` 포함), 힙도 같다.
- 명령어 경계의 97.12%(Octane + Web Tooling 610만 개 중)에 주입했다. 제외: fused compare+branch, 분리된 `get_loc0_loc1`, 죽은 catch handler. dispatcher 모드 함수는 제외했지만 실제로 0개다.
- mutation 7종 모두 테스트가 잡았다. 병합 후 frame unlink 제거 mutant를 직접 다시 확인했다(`TestDeoptStressFinally` 실패).
- **설계에 반영할 것:**
  1. **C 스택 깊이.** 재개된 프레임은 인터프리터 프레임 약 2.5개 분량의 스택을 쓴다(컴파일된 프레임, spill 버퍼, 헬퍼, 두 번째 `JS_CallInternal`이 모두 남음). 기본 스택에서 재귀 한도가 인터프리터 500, Tier 1 1100, 매번 재개 시 200이었다. M3에서는 컴파일된 함수가 "deopt" 표지 값을 dispatcher에 반환하고, 호출한 `JS_CallInternal`이 자기 루프 안에서 재개하도록 바꾼다(`quickjs.patch`의 dispatch 훅 변경).
  2. mapped `arguments`는 제외할 필요가 없다. 모든 인자가 캡처되므로 var_ref 변환이 처리한다.
  3. `new_target`은 인라인되지 않은 프레임이면 사이트에서 읽으면 된다. 인라인된 프레임만 frame state에 필요하다. `this`는 프레임이 소유하지 않고 빌린다.
  4. finally 반환 주소 슬롯은 복제 중 추적한 위치가 `nip_catch` 뒤 어긋난다. placeholder push의 깊이를 기록해야 한다.
  5. 경계를 걸치는 최적화(loop versioning, borrow된 피연산자, fused 리터럴/typeof)는 인터프리터에 없는 값을 경계 너머로 들고 간다. MIR은 exit에서 재구성하거나 deopt 금지 구간으로 다뤄야 한다.

### E3 — 상태 크기와 코드 크기 (모든 경계에 사이트를 둔 상한값)

| 항목 | 값 |
|---|---|
| Tier 1 모듈 크기 증가 | Octane +253%, Web Tooling +303% |
| 사이트당 크기 | 검사 8.6 B, spill 178 B, 함수당 공용 exit 58 B |
| 사이트당 상태 수 | 0.98 (모든 경계가 사이트이면 pc 공유 효과가 거의 없음) |
| 사이트당 살아 있는 슬롯 | 평균 12.3 (p50 7, p90 18, p99 126) |
| 바이트코드 liveness 적용 시 | 평균 6.2 (p50 4, p90 10, p99 46) |

해석: 모든 경계에서 deopt하면 코드가 3~4배가 된다. O2는 guard가 있는 곳에만 사이트를 두므로 실제 증가분은 guard 밀도에 비례한다. liveness는 슬롯을 절반으로 줄이므로 필수다. 사이트당 spill 178 B가 지배적이라서, exit 인코딩(E7)이 코드 크기를 좌우한다.

### E5 — 예외 빈도 (Octane 600회, Web Tooling 100회 반복, 정상 상태 반복당)

- Octane 8개와 Web Tooling 대부분: throw 0.
- chai: 반복당 478회, 전부 Tier 1에서 catch. `assertThrows` 하나가 448회.
- prepack 9, prettier 5(인터프리터, 함수 테이블 상한 16384에 걸려 584개 함수가 미컴파일), babel 4.
- Tier 1.5 코드에서 잡힌 예외는 prepack의 finally-rethrow 3회뿐이다.
- **finally는 정상 경로에서 뜨겁다:** babel-minify 1.6만 회(Babel이 변환한 for-of), typescript 4천 회(`__generator`), prepack 2.5천 회.
- **결론:** O2는 catch 블록을 baseline/O0의 catch 실행 기록이 있을 때만 컴파일하고, 없으면 deopt로 처리한다. finally 본문은 항상 컴파일한다.

### E6 (빈도) — 정상 상태 guard 실패

- Tier 1.5 함수 단위 deopt는 warm-up에만 있고 정상 상태에서는 0이다(구조상 재컴파일이 없으므로).
- gconst miss, Tier 2 거절/bail: 0.
- **지금 코드의 성능 문제 — stale `proto_epoch`:** 첫 반복 중 prototype이나 고정 함수가 한 번 해제되면 `proto_epoch`이 오르고, 그 전에 컴파일된 인라인 사이트는 이후 모든 호출에서 진입 guard에 실패한다. 반복당 esprima 141만, source-map 71만, babylon 57만~65만, babel 5.4만, lebab 4만 회. Octane은 epoch이 움직이지 않아 영향 없음. MIR과 별개로 지금 Tier 1.5에서 고칠 수 있다.
- **항상 중간에 중단되는 인라인 본문**(잘못된 speculation이 아니라 slow path 부재): esprima `this.length`(반복당 4.2만~7.3만), RayTrace `magnitude`(8064), DeltaBlue `OrderedCollection.add`의 `push`(1708).
- **데이터에 따른 진짜 실패:** DeltaBlue 1324/반복(다형성), coffeescript 21, prepack 18.
- **loop versioning:** Web Tooling의 버전 루프는 feedback 없이 버전을 나눠 거의 100% 진입 실패한다. 진짜 절벽 후보는 Crypto `am3` 하나: 반복당 약 3.6만 루프 반복(전체의 4.5%)이 guard 실패 뒤에 돈다.
- **결론:**
  1. O2는 epoch/holder 검사를 무효화로 다루고(D10) deopt 횟수로 재컴파일해야 한다. 그대로 옮기면 esprima에서 반복당 140만 번 deopt한다.
  2. 항상 중단되는 인라인 본문은 deopt가 아니라 slow path 호출로 만든다.
  3. feedback 없는 루프는 speculative 버전을 만들지 않는다.
  4. Crypto `am3` 패턴 때문에 O2에 루프 단위 fallback 또는 루프 헤더 OSR 진입이 필요하다(M4c).
  5. DeltaBlue의 다형성은 다형 dispatch로 처리한다.

### E1 — 성능 상한 (건전하지 않은 제거 knob, 같은 라운드 interleaved A/B 5회, A/A 대조 ±0.2%)

측정 브랜치 `worktree-agent-a5d46077fb3076096`(병합 안 함), knob은 `QNGG_M0_E1`.

| knob | 제거하는 것 | Octane geomean | 비고 |
|---|---|---|---|
| epochk | 인라인/direct call의 `proto_epoch` 검사 | +0.5% | Web Tooling에서는 stale epoch 해소로 +2.6% |
| epochic | IC 안의 epoch 검사 | −0.3% | Crypto −7.2% 재현됨(비건전성이 feedback을 바꾼 것으로 추정) |
| callee | callee 동일성 guard | +0.5% | Web Tooling 결과가 틀려짐 → 무효 |
| shape | 단형 상수 오프셋 로드 + 같은 블록 안 반복 shape 검사 제거 | **+2.6%** | Richards +11.5%, RayTrace +6.2% |
| rcfield | 연쇄 `get_field`의 dup/free | +0.8% | |
| 전부 | | **+4.05%** | Richards +20% |
| epochic 제외 전부 | | +5.1% | 데이터를 보고 고른 부분집합 |

- Web Tooling(babel, babylon, esprima, lebab, source-map): callee 제외 전부 +5.6%, stale epoch 해소만 +2.6%.
- `wasm-opt -O3`: 모듈 14% 축소, 속도 +0.1%(Octane), +0.4%(Web Tooling).
- **판정: 상한이 중단 기준(+5%)에 걸쳐 있다.** 이 상한은 guard·RC 제거만 잰 것이고, unboxing, LICM, 레지스터 승격, 다형 dispatch, escape analysis 확장은 포함하지 않는다. 계획의 +10% 가설은 이 제거들로는 뒷받침되지 않는다.

### E4 — 컴파일 시간 분해 (cold EvalBaseline, Cranelift 병렬)

| | Wasm | Go 코드 생성 | Cranelift(병렬 벽시계) | 미분류(파싱+top-level 실행 추정) |
|---|---|---|---|---|
| Web Tooling 18개 | 482 MB | 3.1 s (7%) | 29.3 s (70%) | 9.4 s (22%) |
| Octane 8개 | 8.1 MB | 0.08 s | 13.4 s (95%) | 0.6 s |

- Cranelift가 지배한다. Go 쪽 코드 생성은 작다. Web Tooling 직렬 Cranelift 합계는 234 s.
- 상한은 총량이 아니라 거대한 단일 함수다(RegExp 스위트 2 MB 모듈에 10.8 s).

### E6 (속도) — deopt 뒤 절벽

| 커널 (ns/반복) | 인터프리터 | Tier 1 | Tier 1.5 |
|---|---|---|---|
| am3 범위 안 | 58.5 | 3.9 | 4.0 |
| am3 append(진입 guard 실패) | 112 | 76 | 76 |
| linSolve | 39.0 | 26.8 | 26.1 |
| scan(charCodeAt) | 71.2 | 37.8 | 36.8 |
| callLeaf | 23.5 | 10.2 | 3.3 |

- 재개 비용: deopt당 약 26–32 ns.
- Crypto: guard 실패 뒤 반복이 인터프리터로 가면 +20~29% 느려진다(Octane geomean −2.3~−3.2%). 스위트별 −2% 게이트를 크게 넘는다.
- 실패 뒤 반복의 약 99%가 **루프 진입 시점** 실패 뒤에 돈다(중간 실패는 0.4%). → M4c는 루프 진입 시 선택하는 Tier 1 품질의 루프 단위 fallback이 필요하고, 루프 헤더 OSR은 필요 없다.

### E7

M3로 연기. 부분 데이터: 모든 경계에 사이트를 둘 때 (i) 공용 블록 + `br_table`은 Web Tooling Cranelift 시간 +215%, E2'의 사이트별 인라인 spill + 공용 exit는 +69%. (i)은 불리하다.

M3 측정(`aot` `TestMIRDeoptExitCost`, `QNGG_MIR_MEASURE=1`): MIR O0 모듈(Octane 8개 + Web Tooling 8개, 합계 41.8 MB, Cranelift 3.0 s)에 never-fail `CheckTag`를 넣었다. "ic"는 IC 사이트가 있고 tagged 피연산자가 있는 op마다(10.6만 guard, O2의 상한 밀도), "all"은 tagged 피연산자가 있는 모든 op 앞(24만 guard)이다.

전체 16개 workload(Cranelift 합계는 regexp·earley-boyer의 큰 모듈이 지배해서 흔들린다):

| exit 형태 | ic: 바이트 | ic: Cranelift | all: 바이트 | all: Cranelift |
|---|---|---|---|---|
| 인라인 spill: 모든 슬롯 저장, dup/free를 인라인 분기로 | +142% | +166% | +268% | +303% |
| **packed spill(채택)**: 값 있는 슬롯만 저장, dup/free는 헬퍼가 목록으로 | **+35%** | **+22%** | +82% | +58% |

같은 조건의 ablation(richards, raytrace, acorn, source-map, postcss; ic 밀도, 3.8만 guard; 측정용으로 틀린 코드도 허용):

| exit 형태 | 바이트 | Cranelift |
|---|---|---|
| 인라인 spill(이전) | +145% | +332% |
| dup/free만 제거 | +128% | +299% |
| dup/free와 undefined 저장 제거 | +26% | +30% |
| **packed spill(채택)** | +33% | +41% |
| spill 없음(분기와 exit 로컬만, (iii) cold stub의 하한) | +16% | +19% |

M2c(inline fast path) 병합 뒤(`6cf6b8e`) 기준 모듈이 커져서 같은 guard의 비율이 작아졌다(packed spill, 16개 workload): ic 밀도에서 바이트 +19.8%, Cranelift +7.5%(regexp 모듈 하나가 9.1 s로 합계를 지배), Web Tooling 번들만 바이트 +17~22%, Cranelift +17~37%(합계 +24%). all 밀도는 바이트 +45.5%, Cranelift +22.1%. guard당 바이트(acorn 약 148 B)는 그대로다.

- 병목은 dup 분기가 아니라 죽은 슬롯의 undefined 저장이었다. Web Tooling 번들의 큰 함수는 변수가 수백 개라 guard마다 수백 번 저장했다. dup/free만 없애면 Web Tooling Cranelift +332% → +299%, undefined 저장까지 없애면 +30%였다.
- packed spill에서 guard 하나의 비용은 Web Tooling에서 약 150 B, Cranelift 약 8 µs다(E3의 baseline 사이트 178 B와 비슷하다). M2c 이후 ic 밀도의 Web Tooling Cranelift +24%는 M4 게이트(코드 +30%, Cranelift +25%)의 경계다. O2는 IC 사이트마다 guard를 두지 말고 합치거나 줄여야 한다.
- (iii) cold stub은 만들지 않았다. stub도 살아 있는 값을 guard에서 인자로 넘겨야 하므로 본 함수 비용은 "spill 없음"(+19%)보다 크고, 저장은 stub으로 옮겨 갈 뿐 사라지지 않으며 상태마다 함수 하나의 고정 비용이 붙는다. 같은 부분집합에서 packed와 하한의 차이(+41% 대 +19%)가 (iii)으로 얻을 수 있는 최대치다. Cranelift가 함수를 병렬로 컴파일하므로 벽시계 시간은 줄 수도 있다. O2에서 guard를 합쳐도 게이트를 넘으면 그때 (iii)을 만들어 잰다. 필요한 것은 `wasmmod`의 `return_call` fixup과 상태별 함수 생성이다.


## MIR M0 E2': baseline deopt stress and interpreter resume

Results of experiment E2' (and the E3 size measurements) of docs/mir-plan.md, on branch `worktree-agent-a904bb03bf569d605`, based on e710b74.

**Verdict: go.** Resuming a compiled call in the interpreter mid-function through the generator path is sound and practical:
- The Tier 1 baseline compiler deopts at 97% of the instruction boundaries of the Octane and Web Tooling code. The remaining 3% are excluded by construction, and each exclusion has a stated reason.
- The full parity, fuzz seed, Octane leak, tier-up, snapshot and interruption corpus passes under four fixed seeds, with every deopt category exercised.
- Targeted sweeps deopt at every reachable boundary of their scripts, one deopt per run. Each run matches the interpreter exactly, `Error.stack` text included, and leaves the QuickJS heap identical to a run without deopts.

One finding changes the plan: a resumed frame costs about 2.5 interpreter frames of C stack (see "Open problems").

### What was built

#### C helper `qjs_rt_deopt_resume` (`internal/qjswasm/aot_rt_deopt.c`)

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

#### Baseline stress mode (`aot/internal/baseline/deopt_stress.go`)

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

#### Default codegen is byte-identical

- The two new imports come last in the `rtImport` enum and stay out of `RuntimeManifestHash`. They are imported only by modules that use them.
- `CompilerVersion` stays `baseline-v2.14`, and the fingerprint digest is unchanged.
- I compiled all 8 Octane suites and all 18 Web Tooling bundles at e710b74 and on this branch, with speculation on and off. The 52 module SHA-256s, the bytecode hashes and the manifest hash are identical.

### Review items and what each required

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

### Coverage

**Static, over the Octane and Web Tooling code.** There are 6,099,525 boundaries in reachable blocks, counted per compiled body (a function with a fast-ABI variant counts twice). Sites cover 5,924,160 of them (**97.12%**). Exclusions:

| Reason | Boundaries | Why |
|---|---|---|
| fused compare+branch | 166,129 (2.7%) | No materialized state between the compare and the branch |
| split `get_loc0_loc1` | 8,199 | Both halves have one pc, so resuming at the second would rerun the first |
| dead catch handler | 1,037 | Emitted as `unreachable` |
| dispatcher mode | 0 | See above |

Two functions (one in prettier, one in typescript) exceed the SSA cost cap only under stress and stay on the interpreter.

**Dynamic.** The targeted sweeps deopt once at every stress check their scripts reach: 26 to 576 runs per script, each with exact parity and heap equality.

### Tests

#### `aot/deopt_stress_test.go`: targeted sweeps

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

#### `aot/deopt_stress_corpus_test.go`: `TestDeoptStressCorpus`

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

### Mutation check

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

### E3: sizes and counts (no timings)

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

### Open problems and corrections to docs/mir-plan.md §6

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

### Files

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


## M4j — O2-everywhere의 RayTrace 컴파일 비용

`002870e`(M4i)에서 O2가 숫자만 관측한 자체 속성을 읽을 때 int32와 double을 모두 허용하는 규칙은 최상위 함수에만 적용됐다. 인라인 본문은 처음 관측한 숫자 태그가 바뀌면 여전히 호출자 전체를 무효화했다. 모든 인라인 깊이에서 이항 산술 연산에 직접 쓰이는 속성에 같은 규칙을 적용하자 RayTrace의 deopt 40회와 무효화 5회가 모두 사라졌다. admission과 인라인 예산은 그대로다. 정책 모드와 `narrowhints`에서는 이전 가드를 쓴다.

처음에는 인라인 본문의 모든 숫자 읽기에 이 규칙을 적용했다. Richards에서 비트 연산과 인덱스 등에도 좁은 int32 타입을 잃어 출력이 166,882 → 169,890 B로 늘었다. 31라운드씩 순서를 바꿔 두 번 비교하니 실행 시간 중앙값도 Tier 1.5 대비 1.001 → 1.029, 0.973 → 1.015로 늘었다. 그래서 `opt.usedInArithmetic`으로 범위를 좁혔다. Richards의 크기는 166,882 B로 돌아왔고 RayTrace는 무효화가 없었다. `TestMIRO2InlineNumberHints`에서 int32 → double은 기본값으로 덧셈에 쓰일 때만 통과하고 비트 OR, `narrowhints`, 숫자가 아닌 null에서는 인라인 안에서 deopt한다.

### 함수별 비용

`TestMIRO2CostCauses`에서 기록한 배치에 `wasmBodySizes`와 `soloCompile`을 적용했다. Tier 1.5 열은 M4i 실행의 기준 로드다. 각 칸은 **실제 배치의 Wasm 본문 바이트(+fast 진입 바이트) / 단독 Cranelift µs**다. 바이트는 코드 섹션의 길이 접두사를 포함한다. 시간은 같은 피드백에 배치의 다른 멤버와 O2 fast 진입을 빼고 모듈을 만들어 3회 중 최솟값을 썼다. 단독 모듈은 헬퍼 등을 중복 컴파일하고 배치 컴파일은 병렬로 진행되므로 시간을 더해 실제 로드 비용을 구할 수 없다.

줄 번호는 `base.js`와 드라이버를 포함한 스크립트 기준이다. —는 컴파일하지 않은 경우, →는 다음 재컴파일이다. ¹은 ALL에서도 처음부터 Tier 1.5가 맡은 함수다. M4i 재컴파일 열에서 각 행의 마지막은 Tier 1.5, 그 전은 O2다. M4j에는 재컴파일이 없다.

| 줄 | 함수 | Tier 1.5 | ALL M4i 첫 컴파일 | M4i 재컴파일 | ALL M4j |
|---:|---|---:|---:|---:|---:|
| 485 | Color.add | 7344 / 2910 | 4189 / 1607 | — | 4189 / 2210 |
| 495 | Color.addScalar | 9648 / 3885 | 5814 / 1989 | — | 5814 / 2764 |
| 517 | Color.multiply | — | 4264 / 1939 | — | 4264 / 2433 |
| 527 | Color.multiplyScalar | 6056 / 2469 | 4018 / 1546 | — | 4018 / 2379 |
| 547 | Color.limit | 6328 / 2442 | 1675 / 684 | — | 1675 / 3248 |
| 558 | Color.blend | 21096 / 7827 | 18033 / 5959 | 18033 / 5941 → 21096 / 7729 | 18327 / 6864 |
| 567 | Color.brightness | 7117 / 2850 | 4891+5341 / 1808 | — | 4891+5341 / 2778 |
| 626 | Vector.normalize ¹ | 7885 / 3047 | 7885 / 3150 | — | 7885 / 3789 |
| 631 | Vector.magnitude | 6182 / 2533 | 2903+3218 / 1309 | — | 2903+3218 / 1609 |
| 635 | Vector.cross | 11406 / 4286 | 5739+6194 / 2235 | — | 5739+6194 / 2543 |
| 642 | Vector.dot | 1954 / 729 | 2945 / 1329 | — | 2945 / 1626 |
| 646 | Vector.add | 5975 / 2390 | 4125+4418 / 1696 | — | 4125+4418 / 2272 |
| 650 | Vector.subtract | 7708 / 2821 | 5706 / 1936 | — | 5706 / 2753 |
| 659 | Vector.multiplyScalar | 4694 / 1838 | 3713 / 1710 | — | 3713 / 2048 |
| 697 | Scene.initialize | — | 7202 / 2915 | — | 7202 / 3832 |
| 789 | Chessboard.getColor | 10679+11065 / 4030 | 4224+4739 / 1635 | — | 4224+4739 / 2348 |
| 817 | Sphere.intersect | 28488+28661 / 11691 | 24527+27010 / 9788 | 47388 / 21348 | 24942+27425 / 10906 |
| 869 | Plane.intersect ¹ | 44463+44636 / 20677 | 44521+44694 / 20095 | — | 44521+44694 / 22703 |
| 922 | IntersectionInfo.initialize | — | 1793 / 915 | — | 1793 / 1542 |
| 943 | Camera.initialize ¹ | 19155 / 7318 | 19155 / 7347 | — | 19155 / 8027 |
| 951 | Camera.getRay ¹ | 44293 / 19827 | 44293 / 19678 | — | 44293 / 24357 |
| 998 | Engine.initialize | — | 3591 / 1597 | — | 3591 / 2491 |
| 1017 | Engine.setPixel ¹ | 13939 / 6015 | 13939 / 5610 | — | 13939 / 6989 |
| 1033 | Engine.renderScene | — | 7115 / 4020 | — | 7115 / 4581 |
| 1071 | Engine.testIntersection | 8992 / 4439 | 6792 / 3834 | — | 6792 / 4032 |
| 1091 | Engine.getReflectionRay | 15700 / 6475 | 17076 / 6295 | 17076 / 6408 → 15700 / 6690 | 13456 / 5444 |
| 1301 | run | — | 2047 / 1420 | — | 2047 / 1790 |

- **재컴파일**. M4i에서 처음 컴파일한 27개 중 세 함수(L558 pc 77, L817 pc 68, L1091 pc 66)가 무효화됐다. L558과 L1091은 인라인을 한 번 더 시도한 뒤 똑같은 크기의 O2 코드가 다시 무효화됐다. L817은 O2의 첫 컴파일에서 3곳, Tier 1.5 재컴파일에서 8곳을 인라인했다. O2 두 번과 Tier 1.5 세 번의 추가 본문은 119,293 B로 이 실행에서 줄어든 123,791 B(498,844 → 375,053)의 96%다. O2 함수만 세면 이 중 35,109 B만 보인다.
- **인라인과 가드**. 세 함수는 처음에 각각 3곳을 인라인했다. L558·817·1091 순으로 인라인된 MIR 값은 210·170·168개, 함수 전체의 deopt 가능한 지점은 48·36·40개였다. 배치 전체에서 deopt 출구를 trap으로 바꾸면 M4i 60,759 B(12%), M4j 45,148 B(12%)가 줄었다. M4i 출구 519개 중 228개는 이미 111개 stub을 공유했다. O2 fast 진입을 끄면 M4i 50,967 B, M4j 51,382 B가 줄었다. 이 두 실험은 재컴파일 본문과 비용이 겹친다.
- **다형성과 표현**. O2 함수 중 다형 직접 호출 피드백은 L1071 한 곳, 다형 속성 읽기는 L1071 다섯 곳과 L631 한 곳이었다. O2가 본 루프 3개 중 버전으로 나눈 것은 없어서 정수·실수용 루프 사본도 없었다. 숫자 표현 변화에 따라 같은 호출자를 거듭 컴파일한 것이 문제였다.
- **admission**. 단독으로는 Tier 1.5가 거절할 O2 컴파일이 13개(단독 모듈 68,099 B)였지만 실제 배치의 Tier 1.5 로드에 없던 함수는 6개(26,012 B)였다. 첫 컴파일에서 가장 큰 두 본문인 L869와 L951은 두 로드에서 모두 Tier 1.5가 맡았다.

### 전체 컴파일 비용

`TestMIRO2PolicyCost`에서 워크로드마다 새 프로세스로 Tier 1.5 → M4j → M4i 순으로 로드했다. 아래는 모듈 크기(B) / Cranelift 시간(ms), 뒤의 두 열은 Tier 1.5 대비 변화다. 시간은 출력된 0.1 ms 단위로 합산했다. 공유 머신의 부하와 비동기 배치 구성에 따라 달라지므로 소수점 차이의 의미는 작다.

| 입력 | Tier 1.5 | M4i | M4j | M4i 크기·시간 | M4j 크기·시간 |
|---|---:|---:|---:|---:|---:|
| raytrace | 379,298 / 56.3 | 498,845 / 81.9 | 375,053 / 67.1 | +31.5% / +45.4% | -1.1% / +19.1% |
| wt/acorn | 3,189,640 / 247.3 | 2,796,052 / 305.2 | 2,794,799 / 287.1 | -12.3% / +23.4% | -12.4% / +16.1% |
| wt/babylon | 3,555,248 / 357.1 | 2,897,371 / 286.2 | 2,905,847 / 312.5 | -18.5% / -19.8% | -18.3% / -12.5% |
| wt/esprima | 3,005,236 / 212.8 | 2,313,003 / 216.7 | 2,272,481 / 212.3 | -23.0% / +1.8% | -24.4% / -0.3% |
| wt/espree | 3,076,988 / 199.6 | 2,382,956 / 180.1 | 2,394,461 / 171.1 | -22.6% / -9.7% | -22.2% / -14.2% |
| wt/source-map | 466,524 / 86.6 | 369,960 / 99.2 | 330,296 / 80.3 | -20.7% / +14.6% | -29.2% / -7.2% |
| wt/chai | 250,997 / 70.7 | 166,405 / 76.3 | 166,728 / 69.6 | -33.7% / +7.9% | -33.6% / -1.6% |
| wt/postcss | 1,880,901 / 264.8 | 1,444,740 / 279.5 | 1,447,662 / 262.7 | -23.2% / +5.5% | -23.0% / -0.8% |
| wt/uglify-js | 1,866,850 / 271.7 | 1,363,341 / 235.5 | 1,411,074 / 285.0 | -27.0% / -13.3% | -24.4% / +4.9% |
| 합계 | 17,671,682 / 1766.9 | 14,232,673 / 1760.6 | 14,098,401 / 1747.7 | -19.5% / -0.4% | -20.2% / -1.1% |

- 같은 실험을 M4i → M4j 순으로 먼저 돌렸을 때는 다른 테스트와 겹쳐 부하가 100을 넘었다. 합계는 Tier 1.5 대비 크기 −19.7% → −20.4%, 시간 +3.8% → +9.1%였다. RayTrace는 +75.1% → +42.1%로 이때는 시간 목표를 넘었다.
- 테스트 종료 뒤 RayTrace만 세 번 더 재서 비교했다. 매번 새 프로세스에서 M4i·M4j 순서를 번갈아 실행했다. Tier 1.5 대비 시간 중앙값은 +51.5% [+29.1%, +59.2%] → +9.1% [−11.1%, +17.7%], 크기는 +32.3% [+31.4%, +34.3%] → −1.1% [−1.2%, +2.5%]였다. 3회 모두 수정 뒤 시간 +25%, 크기 +30% 이내였다.

### 실행 시간

`TestMIRO2Measure`의 O2/Tier 1.5 시간 비율이다. 워크로드마다 실행 순서를 바꾼 7라운드의 중앙값 [최소–최대]를 적었다. 기하평균은 16개 중앙값으로 계산했다. 교차 두 열은 `TestMIRO2PolicyMeasure`에서 두 버전을 한 바이너리로 비교한 별도 7라운드다. 교차 측정에는 인라인 산술 가드만 M4i 동작으로 돌리는 임시 옵션을 썼다. `narrowhints`는 최상위 함수까지 바꾸므로 M4i 비교에 쓰지 않았다. 정책 모드는 산술 연산으로 범위를 좁히기 전에 측정했다. 이 모드에서는 두 구현 모두 새 규칙을 적용하지 않는다. 마지막 열은 M4j 교차 측정에서 좁은 태그를 두 태그로 넓힌 횟수다. 인라인 후보를 만들다가 포기한 경우도 센다.

| 입력 | ALL M4i | ALL M4j | 정책 M4j | 교차 M4i | 교차 M4j | 가드 변경 |
|---|---:|---:|---:|---:|---:|---:|
| richards | 0.988 [0.879–1.038] | 0.976 [0.940–1.108] | 0.984 [0.934–1.774] | 1.032 [0.55–1.50] | 0.978 [0.59–1.25] | 0 |
| deltablue | 0.981 [0.796–1.228] | 1.026 [0.845–1.334] | 1.003 [0.948–1.326] | 0.969 [0.90–1.02] | 0.950 [0.92–1.29] | 18 |
| crypto | 1.094 [0.744–1.202] | 1.059 [0.686–1.208] | 0.996 [0.709–2.275] | 0.943 [0.65–1.16] | 0.933 [0.50–1.10] | 53 |
| raytrace | 0.976 [0.910–1.040] | 0.918 [0.874–0.954] | 0.996 [0.781–1.309] | 0.989 [0.78–2.24] | 0.941 [0.75–1.07] | 188 |
| earley-boyer | 1.015 [0.865–1.109] | 0.989 [0.809–2.018] | 1.004 [0.943–1.031] | 0.971 [0.62–1.03] | 0.960 [0.65–1.05] | 0 |
| regexp | 0.973 [0.953–1.044] | 0.965 [0.568–1.007] | 0.886 [0.637–0.988] | 0.959 [0.37–0.98] | 0.946 [0.48–0.98] | 0 |
| splay | 1.007 [0.991–1.060] | 1.014 [0.833–1.231] | 1.030 [0.926–1.549] | 1.013 [0.61–2.21] | 1.052 [0.68–3.75] | 0 |
| navier-stokes | 1.027 [0.999–1.089] | 1.033 [0.817–1.519] | 0.975 [0.520–1.062] | 1.388 [0.70–1.99] | 1.052 [0.90–1.69] | 0 |
| wt/acorn | 0.944 [0.937–1.060] | 0.931 [0.825–1.007] | 1.201 [0.683–1.335] | 0.969 [0.90–1.15] | 0.960 [0.89–1.14] | 86 |
| wt/babylon | 0.985 [0.733–1.031] | 1.015 [1.001–1.050] | 1.058 [0.897–1.502] | 0.997 [0.90–1.20] | 1.022 [0.96–1.13] | 69 |
| wt/esprima | 1.006 [0.843–1.075] | 1.012 [0.924–1.156] | 1.051 [0.563–1.286] | 1.001 [0.97–1.26] | 1.023 [0.98–1.28] | 36 |
| wt/espree | 0.874 [0.653–0.972] | 0.934 [0.875–1.028] | 0.988 [0.780–1.212] | 0.944 [0.82–0.97] | 0.940 [0.84–1.49] | 64 |
| wt/source-map | 0.970 [0.685–1.197] | 1.003 [0.992–1.304] | 0.908 [0.634–1.589] | 1.059 [1.03–1.09] | 1.008 [0.93–1.41] | 0 |
| wt/chai | 1.063 [0.774–1.143] | 1.034 [1.022–1.291] | 0.932 [0.736–1.065] | 1.037 [1.02–1.05] | 1.041 [1.02–1.05] | 0 |
| wt/postcss | 1.003 [0.701–2.631] | 0.982 [0.949–0.995] | 0.742 [0.613–1.593] | 0.994 [0.81–1.39] | 0.998 [0.88–1.04] | 0 |
| wt/uglify-js | 1.174 [0.616–1.380] | 0.953 [0.948–1.000] | 1.008 [0.782–1.334] | 0.982 [0.96–1.29] | 0.983 [0.95–1.12] | 0 |
| 기하평균 | 1.003 | 0.989 | 0.981 | 1.011 | 0.986 | — |

- 최종 규칙으로 31라운드씩 다시 비교한 중앙값은 Richards 0.995 [0.44–1.44] → 0.982 [0.39–1.38], RayTrace 0.979 [0.58–1.80] → 0.970 [0.55–2.90]이었다.
- 부하가 100을 넘긴 구간과 겹친 첫 7라운드에서 M4j ALL 기하평균은 1.008, RayTrace는 0.930 [0.769–1.177]이었다. 위 표의 ALL M4j와 교차 두 열은 재측정이다. 첫 교차 실행(M4i 먼저)은 기하평균 0.948 → 1.004였고, M4i의 DeltaBlue 0.704 [0.58–1.27], M4j의 EarleyBoyer 1.208 [0.99–2.19] 등 변동이 컸다. 가드 변경이 없던 NavierStokes에서도 교차 측정의 중앙값 차이가 30%p를 넘었다. 기하평균에 미치는 작은 효과의 방향은 단정하기 어렵다.

### 측정 방법

기준 커밋 `002870e`, 변경 후 `9f8e15b`. 비용은 워크로드별로 별도 프로세스를 띄웠다. 표의 비용 측정은 같은 프로세스 안에서 두 버전을 비교하도록 실행 시간 교차 측정과 같은 임시 옵션을 썼다. 아래 명령은 각 트리에서 실행한다. `TestMIRO2PolicyCost`는 각 모듈을 3회 컴파일한 최솟값을 더한다. `TestMIRO2CostCauses`의 M4j TSV에는 O2 함수의 원본 줄과 같은 피드백으로 단독 컴파일한 Tier 1.5 시간, 인라인된 값 수, 다형 직접 호출 피드백과 다형 읽기 수도 남긴다. 함수별 표는 추가 계측으로 양쪽 로드의 `recordedBatch`에서 Tier 1.5가 맡은 함수도 집계했다.

```sh
export QNGG_AOT_MIR=o2 QNGG_MIR_O2_ALL=1 QNGG_MIR_NO_VERIFY=1
export QNGG_MIR_O2_MEASURE=1 QNGG_MIR_MEASURE_REPORT=1 QNGG_MIR_MEASURE_ROUNDS=7
QNGG_MIR_MEASURE_ONLY=raytrace QNGG_MIR_O2_COST_TSV=raytrace.tsv \
    go test ./aot -run '^TestMIRO2CostCauses$' -v -count=1 -timeout 0
for w in raytrace wt/acorn wt/babylon wt/esprima wt/espree wt/source-map wt/chai wt/postcss wt/uglify-js; do
    QNGG_MIR_MEASURE_ONLY="$w" QNGG_MIR_POLICY_AB='' \
        go test ./aot -run '^TestMIRO2PolicyCost$' -v -count=1 -timeout 0
done
go test ./aot -run '^TestMIRO2Measure$' -v -count=1 -timeout 0
unset QNGG_MIR_O2_ALL
go test ./aot -run '^TestMIRO2Measure$' -v -count=1 -timeout 0
```


## M4k — Tier 1.5 없는 O2-all

### 어떤 함수가 Tier 1.5로 갔나

`bf05ebf`에서 `QNGG_AOT_MIR=o2 QNGG_MIR_O2_ALL=1`로 `mirMeasureWorkloads`의 각 입력을 `o2MeasureLoad`로 한 번씩 워밍업했다. 동기 경로는 수익성 검사 뒤, 비동기 경로는 최종 배치의 `Items`에서 `Alt == false`인 항목을 세고 준비 단계에서 거절한 이유를 붙였다. 설치 전의 컴파일 기준이며 재컴파일도 별개로 센다. 작업 큐가 어떤 함수를 함께 묶느냐에 따라 목록이 달라진다.

[RayTrace 다섯 함수](mir-milestones.md#m4j--o2-everywhere의-raytrace-컴파일-비용)는 모두 `coversInlines`에서 탈락했다. 총 인라인 수가 더 많아도 Tier 1.5가 인라인할 최상위 호출 하나가 빠지면 거절했다. `TestMIRO2InlineGaps`로 본 원인은 다음과 같다.

| 호출자 | O2가 인라인하지 못한 호출 | 남은 이득 |
|---|---|---|
| L626 Vector.normalize | L631 magnitude의 전역 읽기 IC | intrinsic |
| L869 Plane.intersect | L635 cross의 본문 크기 | 인라인 9곳 |
| L943 Camera.initialize | L626의 예외 가능 메서드 호출과 L635의 크기 | 인라인 1곳 |
| L951 Camera.getRay | L626의 예외 가능 메서드 호출 | 인라인 5곳 |
| L1017 Engine.setPixel | L567 brightness의 전역 읽기 IC | intrinsic |

아래 네 열은 드라이버를 포함한 소스의 시작 줄이다. **인라인**은 위와 같은 부분 커버리지, **입력 없음**은 직접 호출 대상의 선제 승격 등을 통해 O2 입력 없이 배치에 든 경우, **피드백 없음**은 입력은 있지만 O2가 특수화할 사이트나 호출이 없는 경우다. **매핑**은 인자와 `arguments`가 같은 슬롯을 참조해 deopt 후 상태를 복원할 수 없는 경우다. 뒤의 두 열은 횟수이며 앞 네 열의 합에 포함하지 않는다.

| 입력 | 인라인 | 입력 없음 | 피드백 없음 | 매핑 | 피드백 있는 보조 진입 | O2 포기 |
|---|---|---|---|---|---:|---:|
| richards | — | — | — | — | 1 | 0 |
| deltablue | 566 | 639, 714, 718 | — | — | 1 | 0 |
| crypto | 591, 843, 896, 957, 966, 1012, 1362, 1365, 1368, 1489, 1821, 1902, 1969, 2034 | 692 | — | — | 13 | 7 |
| raytrace | 626, 869, 943, 951, 1017 | — | — | — | 0 | 0 |
| earley-boyer | 3568, 4026 | 549 | 1824 | 1176, 1300 | 0 | 0 |
| regexp | — | 122 | — | — | 0 | 0 |
| splay | 613, 656, 672 | 122 | — | — | 1 | 1 |
| navier-stokes | — | 460 | — | — | 0 | 0 |
| wt/acorn | 792, 920, 1932 | 1910, 3061, 21068 | 274 | — | 42 | 9 |
| wt/babylon | 20745 | 16134, 18015, 18180, 18280, 20912 | 16273, 16693, 19587 | — | 21 | 8 |
| wt/esprima | 18173, 19262, 19703, 19861, 19957 | 21036, 21052 | — | — | 24 | 7 |
| wt/espree | 1964 | 488, 3093 | — | — | 22 | 5 |
| wt/source-map | — | 696, 708, 17756, 18169, 18740 | — | — | 6 | 1 |
| wt/chai | — | — | — | 8373, 14536, 14545 | 0 | 1 |
| wt/postcss | 28104, 32598, 38132 | 2240, 2249, 32503, 40432 | 20461, 22632, 24102, 28083, 32364, 40099 | — | 12 | 1 |
| wt/uglify-js | 17207, 17581, 17660, 17845, 17899, 17956, 22817 | 15622, 15631, 16649 | 16898, 17165, 17171, 17182, 17953, 18191 | — | 6 | 4 |
| 합계 | 45 | 32 | 17 | 5 | 149 | 44 |

- 실제 Tier 1.5 항목은 **99개**다. 일반 admission 거절은 이미 Tier 1에 남았다. 포기 44회는 120명령어 이상 28회(첫 무효화), 50~119명령어 14회(재컴파일 1회), 나머지 2회(3회)다. 이 로드에서 generic 판정, 재컴파일 상한, 함수 전체 크기 제한, 코드 생성 실패로 Tier 1.5에 넘어간 항목은 없었다.
- 같은 설정의 `go test ./aot` 테스트 본체에서 관찰한 59개는 인라인 50개, 입력 없음 3개, 매핑 3개, 나머지 3개(피드백 없음 1개와 테스트에서 줄 번호로 강제한 혼합 호출자 2개)였다. 테스트가 직접 선택한 legacy 바인딩과 별도 프로세스의 stress 출력은 제외했다. 인라인 실패에는 읽기 전용 클로저, `typeof`, `instanceof`, 배열 쓰기, 내장 함수 호출이 있었다. Tier 1.5의 인라인 결과를 검사하는 테스트는 legacy를 명시한다.

<details>
<summary>테스트 본체에서 기록한 59개 항목의 시작 줄</summary>

별도 표시가 없으면 인라인 커버리지로 거절한 경우다. 테스트 이름은 로그에서 직전에 실행 또는 재개된 테스트다. 병렬 실행 구간에서는 출력이 섞일 수 있다.

| 테스트 | 시작 줄 |
|---|---|
| `TestMIRO2FastEntryUnlinksFrame` | 4 혼합 테스트 |
| `TestMIRO2Inline` | 5 |
| `TestMIRO2InlineDeoptStress` | 5 ×3 |
| `TestMIRO2Intrinsics` | 3 |
| `TestMIRO2DirectCallRecompile` | 4 혼합 테스트 |
| `TestBaselineOctaneParityAndGCLeak` | 626, 869, 1824 피드백 없음, 1176 매핑, 1300 매핑, 4026, 549 입력 없음, 3568, 122 입력 없음 ×2, 672, 656, 613, 806 |
| `TestSpeculateMathPowCFuncIntrinsic` | 34 |
| `TestSpecEpochCellSameBytecodeClosure` | 3 |
| `TestSpeculateEscapeNestedConsumerParity` | 22, 42, 45 |
| `TestSpeculateEscapeNestedConsumerBailoutParity` | 22, 42, 45 |
| `TestSpeculateEscapeColorAndVectorRayTraceParity` | 98 |
| `TestSpeculateEscapeDeoptAndMaterializationEdgeCases` | 4 매핑, 12 |
| `TestSpeculateGlobalConstInvalidation` | 13 ×2 |
| `TestSpeculateGlobalConstLexicals` | 13 ×2 |
| `TestSpecInlineOwnLengthParity` | 4, 5 |
| `TestSpecInlineStringKeyGetParity` | 4 |
| `TestSpecInlineStringEqualityParity` | 6 |
| `TestSpeculateInlinedInstanceof` | 14 |
| `TestSpeculateInlinedIntrinsicsPatterns` | 26, 67 |
| `TestReadOnlyClosureVarsInliningAndNoAliasing` | 36 |
| `TestReadOnlyClosureVarsTDZAbort` | 33 |
| `TestReadOnlyClosureVarsGCInvalidation` | 7 |
| `TestSpeculateInlinedPutArrayEl` | 23 ×2, 16 ×2 |
| `TestSpeculateConstShapeGetPutPolymorphicParity` | 5 |
| `TestBindConstants` | 21, 19 |
| `TestBindPreflight` | 66 |
| `TestGeneratorYield` | 3, 17, 19 ×2, 9 |

</details>

### 변경

O2-all에서 인라인이 일부만 가능해도 다른 최적화 이득으로 admission을 결정한다. O2 준비가 실패하면 동기 경로와 비동기 배치에서 모두 기존 Tier 1 슬롯을 유지한다. 배치에서 Wasm 생성이 뒤늦게 실패해도 그 항목을 빼고 함수 인덱스를 다시 만든다. 무효화 후 포기한 함수는 완료 상태로 남긴다. 직접 호출용 보조 진입(companion)은 별도의 특수화 슬롯이 없으므로 피드백을 빼고 일반 fast ABI 본문을 쓴다. 바인딩마다 모드를 구분해 같은 런타임에서 legacy와 함께 사용할 수 있다.

### 컴파일 비용

기준은 `bf05ebf` 기본값, 후보는 같은 O0에 `QNGG_MIR_O2_ALL=1`을 적용한 M4k다. `QNGG_AOT_MIR`는 양쪽 모두 해제했다. 워크로드와 버전마다 새 프로세스를 쓰고 먼저 실행할 버전을 번갈아 바꿨다. `TestMIRO2PolicyCost`와 같은 `loadCost.observe`로 각 비동기 모듈의 Cranelift 컴파일 3회 중 최솟값을 합쳤다. 크기는 Wasm 바이트, 시간은 ms다.

| 입력 | 기준 B / ms | 후보 B / ms | 후보 O2 / 전체 |
|---|---:|---:|---:|
| richards | 256139 / 24.6 | 166394 / 15.4 | 25/25 |
| deltablue | 525386 / 41.4 | 608331 / 38.1 | 69/69 |
| crypto | 1066274 / 135.6 | 893620 / 123.4 | 60/60 |
| raytrace | 465475 / 66.5 | 333300 / 27.4 | 25/25 |
| earley-boyer | 304011 / 45.1 | 205324 / 31.8 | 23/23 |
| regexp | 32885 / 9.3 | 22971 / 8.5 | 2/2 |
| splay | 164927 / 28.5 | 126103 / 25.5 | 13/13 |
| navier-stokes | 64582 / 7.3 | 49169 / 6.2 | 8/8 |
| wt/acorn | 3375729 / 268.1 | 2760834 / 259.3 | 208/208 |
| wt/babylon | 3715084 / 335.4 | 2873055 / 280.6 | 177/177 |
| wt/esprima | 2794356 / 206.5 | 2136265 / 187.6 | 92/92 |
| wt/espree | 2995278 / 174.1 | 2364299 / 157.7 | 163/163 |
| wt/source-map | 496020 / 97.7 | 368232 / 79.9 | 36/36 |
| wt/chai | 409555 / 118.3 | 114808 / 37.8 | 15/15 |
| wt/postcss | 1954569 / 289.9 | 1413320 / 282.5 | 142/142 |
| wt/uglify-js | 2154040 / 237.3 | 1264091 / 195.4 | 162/162 |
| 합계 | 20,774,310 / 2085.7 | 15,700,116 / 1757.2 | 1220/1220 |

합계로는 크기 −24.4%, Cranelift 시간 −15.8%다. 개별 입력 중 크기가 가장 늘어난 DeltaBlue도 +15.8%다. 재컴파일 상한에 걸린 32건과 generic으로 남긴 1건은 O0로 돌아갔다. MIR과 baseline의 코드 생성기는 그대로이며 피드백 의존 모듈은 디스크·메모리 캐시 대상이 아니다.

### 실행 시간

Apple M5 Ultra 공유 머신에서 측정했다. 아래는 후보 시간 / 기준 시간 중앙값 [최소–최대]다. 기하평균 행은 M5d와 같이 같은 번호의 라운드끼리 기하평균한 뒤 중앙값과 범위를 구했다. 실행 파일은 각각 `bf05ebf`와 M4k 트리에서 빌드했다.

- 벤치마크는 `benchmarks` 모듈의 `BenchmarkOctane`과 `BenchmarkWebTooling` 중 `qngg-aot`만 2초씩 실행했다. 매 쌍마다 두 프로세스의 순서를 바꿨다.
- 워밍업 비교는 `TestMIRDefaultMeasure`의 로드와 반복을 두 트리의 별도 프로세스에서 실행했다. 각 워크로드마다 두 런타임의 마지막 재컴파일 후 1초까지 기다렸다(최대 20초). 둘 중 빠른 쪽의 마지막 한 번을 기준으로 약 120 ms에 해당하는 횟수(최소 1회)를 양쪽에 똑같이 적용했다. 각 라운드에서 먼저 실행할 프로세스를 바꾸고 상대 프로세스는 입력을 기다렸다. 시간은 각 프로세스 안에서 측정했다.
- 첫 측정과 재측정 일부가 다른 테스트와 겹쳤다. 1분 부하가 140을 넘기도 했다. 개별 비교의 범위가 넓어 2% 차이의 원인을 이 결과만으로 단정하기 어렵다.

| Octane | 벤치마크 5쌍 | 워밍업 15쌍 | 워밍업 41쌍 | 테스트 종료 후 31쌍 |
|---|---:|---:|---:|---:|
| richards | 0.946 [0.884–1.113] | 0.989 [0.764–1.155] | 1.011 [0.573–1.631] | 1.008 [0.993–1.024] |
| deltablue | 1.048 [0.888–1.319] | 0.997 [0.974–1.077] | 1.031 [0.833–1.343] | 1.042 [1.022–1.109] |
| crypto | 1.026 [0.860–1.360] | 1.037 [0.901–1.109] | 1.006 [0.764–1.531] | 1.065 [0.817–1.100] |
| raytrace | 0.922 [0.802–2.375] | 0.975 [0.838–1.104] | 0.979 [0.656–2.140] | 0.938 [0.903–0.981] |
| earley-boyer | 1.030 [1.001–1.484] | 1.001 [0.938–1.041] | 0.993 [0.769–1.575] | 0.998 [0.973–1.036] |
| regexp | 1.015 [0.894–1.093] | 1.004 [0.605–1.124] | 1.057 [0.430–2.893] | 0.996 [0.953–1.050] |
| splay | 1.049 [1.006–1.247] | 0.967 [0.513–1.278] | 0.961 [0.841–1.321] | 0.970 [0.891–1.061] |
| navier-stokes | 1.040 [0.964–1.073] | 1.012 [0.756–1.148] | 1.020 [0.584–1.435] | 1.017 [0.977–1.053] |
| 기하평균 | 1.015 [0.980–1.292] | 0.984 [0.919–1.066] | 1.006 [0.871–1.196] | 1.002 [0.974–1.018] |

| Web Tooling | 벤치마크 3쌍 | 워밍업 11쌍 | 테스트 종료 후 11쌍 |
|---|---:|---:|---:|
| acorn | 1.118 [0.938–1.123] | 0.964 [0.817–1.086] | 0.952 [0.921–0.954] |
| babylon | 1.012 [0.951–1.674] | 1.022 [0.535–1.134] | 1.041 [1.021–1.066] |
| esprima | 1.134 [1.014–2.134] | 1.114 [0.492–2.096] | 1.064 [1.027–1.087] |
| espree | 1.069 [0.886–1.924] | 1.003 [0.768–1.056] | 1.005 [0.952–1.048] |
| source-map | 1.045 [1.025–1.286] | 1.088 [0.574–1.495] | 1.009 [0.984–1.026] |
| chai | 1.075 [1.006–1.263] | 1.014 [0.651–1.080] | 1.037 [1.008–1.069] |
| postcss | 0.961 [0.930–1.670] | 1.037 [0.839–1.137] | 0.999 [0.947–1.124] |
| uglify-js | 0.887 [0.879–1.257] | 0.966 [0.826–1.365] | 0.989 [0.923–1.044] |
| 기하평균 | 1.020 [0.966–1.505] | 0.970 [0.903–1.072] | 1.013 [0.988–1.023] |

| ColdStart/Marked | 10회씩 11쌍 | 3회씩 9쌍 재측정 |
|---|---:|---:|
| qngg-aot | 1.049 [0.734–1.602] | 0.988 [0.894–1.090] |
| qngg-aot-memcache | 0.978 [0.602–1.227] | 1.018 [0.963–1.089] |

시작 시간은 두 번의 측정에서 변화 방향이 달랐다. 메모리 캐시 키와 최초 컴파일은 바뀌지 않았다.

별도로 `QNGG_AOT_MIR=o2 QNGG_MIR_O2_ALL=1`에서 `TestMIRO2Measure` 7라운드를 실행했다. 16개 모두 합쳐 1,238/1,238개가 O2였다. Tier 1.5 대비 기하평균은 0.981이었다. 이 실험은 Tier 1이 baseline이고 비교 대상도 M5d 기본값과 다르므로 전환 판단에 쓰지 않았다.

### 판단

마지막 교차 측정은 전체 테스트가 끝난 뒤 진행했다. 시작·중간·종료 시 1분 부하는 13.2, 7.3, 6.6이었다. 라운드별 기하평균의 중앙값은 Octane 1.002, Web Tooling 1.013이고 워크로드별 중앙값의 기하평균도 각각 1.004, 1.011이었다. Octane에서 DeltaBlue와 Crypto가 개별 한도도 넘었다. 따라서 **기본값은 M5d 그대로 둔다**.

두 입력은 런타임을 새로 만들어 네 모드를 32라운드 교차 측정했다. 매번 실행 순서를 순환하고 네 라운드마다 방향을 뒤집었다. 마지막 열에서는 `QNGG_MIR_O2_ALL_INLINES=0`을 설정해 인라인 커버리지가 부족한 호출자를 O0에 남겼다. 아래 비율의 분모는 모두 `bf05ebf` 기본값이다.

| 입력 | 기존 ALL | M4k ALL | M4k 부분 인라인 거절 |
|---|---:|---:|---:|
| DeltaBlue | 0.998 [0.934–1.063] | 1.011 [0.887–1.152] | 1.012 [0.842–1.047] |
| Crypto | 1.053 [0.890–1.344] | 1.045 [0.878–1.278] | 1.061 [0.865–1.314] |

DeltaBlue의 초과 폭은 재현되지 않았다. Crypto는 기존 ALL에서도 느렸고 부분 인라인을 거절해도 회복되지 않았다. Crypto의 첫 로드에서는 `am3`(L499)와 `bnpMultiplyTo`(L806)가 재컴파일 1회 뒤, `bnpSquareTo`(L822)는 첫 무효화 때 포기됐다. 이 함수들의 재컴파일과 직접 호출 비용을 분리해서 볼 필요가 있다. Web Tooling은 esprima, babylon, chai에서 마지막 측정의 전 라운드가 느렸다.

### 재현

두 트리에서 QuickJS 서브모듈과 같은 Web Tooling 번들을 준비한다. 기준 트리에서는 `QNGG_MIR_O2_ALL`을 해제하고 후보 트리에서만 `1`로 설정한다. 실행 순서를 바꿔 가며 각 명령을 한 번씩 실행한다.

```sh
unset QNGG_AOT_MIR
export QNGG_MIR_NO_VERIFY=1
cd benchmarks
go test -run '^$' -bench '^BenchmarkOctane$/./qngg-aot$' -benchtime 2s
go test -run '^$' -bench '^BenchmarkWebTooling$/^(acorn|babylon|esprima|espree|source-map|chai|postcss|uglify-js)$/^qngg-aot$' -benchtime 2s
go test -run '^$' -bench '^BenchmarkColdStart$/^Marked$/^qngg-aot(-memcache)?$' -benchtime 10x
```

`TestMIRO2PolicyCost`는 원래 Tier 1을 baseline으로 고정한다. 두 트리의 기본 Tier 1으로 비교하려고 `aot` 패키지에 다음과 같은 임시 테스트를 추가했다. `W`에는 표의 입력 이름을 하나씩 넣는다. 워밍업 실행 시간을 잴 때는 observer를 해제하고 반환된 로드의 `run`을 두 프로세스에서 교대로 반복한다.

```go
func TestM4kCost(t *testing.T) {
    for _, w := range mirMeasureWorkloads(t) {
        if w.name != os.Getenv("W") {
            continue
        }
        var cost loadCost
        specBatchObserver = cost.observe
        t.Cleanup(func() { specBatchObserver = nil })
        o2MeasureLoad(t, w, 0, true)
        t.Log(w.name, cost.size, cost.clMin, cost.altFuncs, cost.funcs)
        return
    }
    t.Fatal("unknown workload")
}
```


## M4l — strict O2의 무효화와 재설치

비교 기준은 별도 worktree의 `eec4b20` 기본값(MIR O0 + 정책 O2 + Tier 1.5)이다. 후보는 `0882bd6`의 MIR O0 + `QNGG_MIR_O2_ALL=1`이다. 두 쪽 다 `QNGG_AOT_MIR`는 해제했다. 아래 비율은 후보 시간 / 기준 시간이며 작을수록 빠르다.

**기본값 전환 보류.** 두 번의 Octane 비교와 컴파일 비용 기준은 통과했다. Web Tooling은 부하가 낮아진 뒤에도 기하평균이 1.002였고 babylon과 chai의 격차가 남았다.

### 함수별 원인

[M4k](mir-milestones.md#m4k--tier-15-없는-o2-all)의 부분 인라인 목록은 이미 ALL을 켰을 때의 목록이다. 기본 정책이 Tier 1.5에 넘기던 함수는 더 많다. `specBatchObserver`의 `Items[].Alt`로 컴파일러를 구분하고, `o2Invalidated`에서 새로 증가한 PC의 opcode, `o2GiveUpHook`에서 포기한 함수, `o2Unverified`에서 설치 실패를 따로 확인했다. 실행 위치는 별도 프로파일 로드에서 150 µs 주기로 2초간 수집한 `profile.Analyze`의 `JSFuncs.Self`다. `spec`에는 다른 배치가 만든 fast ABI 사본도 있다. 표의 비중은 한 로드의 예이며, 컴파일 항목과 실행 시점의 진입점이 항상 일치하지는 않는다.

| 입력 | 기본 정책 | 수정 전 strict O2 | 수정과 한계 |
|---|---|---|---|
| Crypto | L499 am3, L806 bnpMultiplyTo, L822 bnpSquareTo, L974 montReduce 모두 Tier 1.5. am3 fast 진입 두 개가 66.75% + 9.19% | am3의 PC 5 get_field가 무효화됐다. am3 일반 진입 57.68%, fast 3.54%. L806의 PC 64·141, L822의 PC 37·230은 put_field였다(두 번째 PC는 크기 제한 해제 실험). strict의 L822는 첫 무효화로 O0에 남아 13.72% | 배열 루프를 포함할 가능성이 있는 함수에서 쓰기와 숫자 힌트가 없는 자체 속성 읽기의 shape miss는 해당 명령만 일반 경로로 보낸다. 수정 후 한 로드에서 am3 컴파일 1회, fast 53.25% + 8.92%, L822 fast 11.79%, L806 fast 1.90% |
| DeltaBlue | L566 Constraint.satisfy, L1085, L1167 Plan.execute 모두 Tier 1.5, 각각 인라인 4·5·3곳 | O2의 L566은 12곳을 인라인한 뒤 PC 9 call_method에서 두 번 무효화돼 O0(3.88%)로 돌아갔다. L1085의 PC 50도 call_method였다. L1167은 O2에 남았다(24.02%) | 실패한 호출을 다음 컴파일에서 인라인하지 않는다. L566은 O2(3.77%)에 남았고 L1085는 fast 진입으로 실행됐다. L1167의 큰 비중만으로 속도 차이를 설명할 수 없다 |
| esprima | L22303 getNextToken, L20951 scanComments, L21879, L21126 모두 Tier 1.5 | 앞 세 함수는 각각 214·218·152명령이다. PC 215·33·8의 call_method 무효화로 첫 컴파일 뒤 포기했다. O0 표본 15.63%·7.36%·4.35%. L21126은 60명령으로 재컴파일했다 | 인라인한 큰 호출자에 재컴파일 1회를 허용했다. 그 후에도 비동기 컴파일 중 prototype epoch가 바뀌어 세 함수 모두 설치가 거절된 로드를 확인했다. 이미 실행됐던 O2의 대체 코드에 한해 새 피드백으로 한 번 더 시도한다 |
| babylon | L17737 readWord1, L18727 parseSubscript는 Tier 1.5, L16818 skipSpace는 O2 뒤 Tier 1.5 | 세 함수 모두 get_field에서 무효화됐다. readWord1은 fast 5.67%에서 O0 6.09%로, parseSubscript는 spec 2.31%에서 O0 3.08%로 변했다. skipSpace는 포기 뒤에도 다른 배치의 fast 사본에서 5.55%가 관측됐다 | L18727은 인라인이 있어 다시 시도할 수 있다. L17737과 L16818은 인라인이 없어 기존 크기 제한이 적용된다 |
| chai | L14064 stringDistance는 Tier 1.5 fast 59.43% | O2 fast 57.34%와 일반 진입 3.21%. 두 컴파일러 모두 intrinsic 1개와 직접 호출 3개를 생성했다. L104 flag, L14001 proxyGetter는 양쪽 다 O0 | 이 함수의 포기가 원인이라는 근거는 없다. L14064를 제외하는 실험에서도 회복되지 않았다. 재귀 호출과 문자열 처리 비용은 더 분리해야 한다 |

#### 대조 실험

`parseO2PolicyLines`의 `decline`으로 admission에서 제외했다. 배치 내 직접 호출을 위해 다시 승격될 수 있으므로 강제로 O0에 고정한 결과로 해석하지 않는다. 각 행의 분모는 같은 실험의 기본 정책이다.

| 입력 | 수정 전 strict | 진단 설정 | 시간비 중앙값 [최소, 최대] |
|---|---:|---|---|
| Crypto 13쌍 | 1.048 | `decline=499` | 0.966 [0.800, 1.037] |
| Crypto 13쌍 | 1.048 | `decline=822:806` | 1.036 [0.856, 1.135] |
| Crypto 13쌍 | 1.048 | `recsize=0,norecsize=0` | 1.016 [0.848, 1.096] |
| DeltaBlue 13쌍 | 1.029 | L566·1085·1167 함께 제외 | 1.509 [1.466, 1.548] |
| esprima 13쌍 | 1.057 | `recsize=0,norecsize=0` | 1.053 [0.955, 1.114] |
| babylon 13쌍 | 1.096 | `recsize=0,norecsize=0` | 1.192 [1.128, 1.270] |
| babylon 13쌍 | 1.096 | L16818·17737 등 제외 | 1.016 [0.958, 1.067] |
| chai 9쌍 | 수정 후 1.043 | `decline=14064` | 1.052 [1.029, 1.119] |

DeltaBlue와 babylon의 묶음 실험에는 같은 `decline=566:1085:1167:22303:20951:21879:17737:16818`을 썼다. 입력에 따라 해당 줄에 다른 함수가 있을 수 있다.

### 정책 범위

- `opt.Speculate`가 이미 순회하는 그래프에서 interrupt poll과 원소 접근이 모두 있는지 확인한다. 둘이 같은 루프 안에 있는지까지 판별하지 않는다. 일반 경로는 기존 IC와 예외 간선을 보존한다. 숫자로만 관측된 읽기는 타입 가드를 유지한다.
- ALL admission 모드에서 이전에 무효화된 최상위 호출의 인라인을 중단한다. 120명령 이상도 인라인 이력이 있으면 한 번 재컴파일한다. 동기 설치도 비동기 설치와 같은 통계를 기록한다.
- 재컴파일한 strict O2 코드가 설치 전 검사를 통과하지 못하면 해당 generation을 폐기한다. 기본 예산의 32배(8,192회)를 재설정하고 함수당 한 번만 다시 시도한다. 최초 컴파일까지 재시도한 실험에서는 WT 8개 + RayTrace의 Cranelift 비용이 23.5%, 크기가 20.9% 늘었다.
- MIR 출력 버전은 `mir-v17`이다. baseline 코드 생성기와 `baseline-v2.17` 지문, C와 qjs.wasm은 변경하지 않았다.

#### 직접 호출 대상 재승격 통제

직접 호출에 의한 재승격을 분리하기 위해 별도 측정 빌드에서만 `o2ForceCallees`의 승격 조건에 `!group[j].o2.policy.decline[group[j].fn.Line]`을 추가했다. 다음 표는 **수정한 strict 대비** 9쌍이다. `force`는 피드백이 있는 admission 후보만 승격한다. 예를 들어 chai에서 세 줄을 지정했지만 세 줄 중 배치 출력에 나타난 것은 L14001뿐이었다. `decline`은 해당 줄이 배치 출력에서 빠짐을 확인했다. 다른 함수와의 배치 구성도 바뀌며 표본이 적어 개별 함수의 절대 시간으로 환산하지 않았다.

| 입력 | 제외한 줄과 시간비 | 다른 설정과 시간비 |
|---|---|---|
| DeltaBlue | L566 1.025 [0.815, 1.163] | L1085 제외 1.055 [0.785, 1.096] |
| Crypto | L499 0.989 [0.464, 1.079] | L822·806 제외 1.022 [0.501, 1.401] |
| esprima | L22303 1.012 [0.982, 1.027] | L20951·21879 제외 1.059 [1.017, 1.093] |
| babylon | L17737·16818 1.010 [0.991, 1.198] | `force=17970:16334` 1.057 [0.970, 1.079] |
| chai | L14064 1.014 [0.932, 1.095] | `force=104:14001:13452` 1.008 [0.944, 1.134] |

#### Tier 1.5와 직접 비교

`o2OnlyLines`로 모든 줄을 포함한 혼합 모드와 특정 줄만 Tier 1.5에 맡긴 혼합 모드를 추가해 네 로드를 교차 실행했다. 이 설정은 진단에만 사용했다. 혼합 모드에서는 strict 전용 설치 재시도가 꺼지므로 두 혼합 모드 사이의 차이를 본다.

- chai 17쌍에서 기본 정책 대비 strict 1.049 [1.019, 1.077], 혼합 대조군 1.057 [1.028, 1.090], **L14064만 Tier 1.5로 바꾸면 1.004 [0.985, 1.042]**였다. stringDistance를 O0로 내리면 더 느려지는 반면, Tier 1.5 본문으로 교체하면 거의 회복된다. 이 함수의 O2 코드 품질 차이를 직접 확인했다. 재귀 호출과 문자열 연산 중 어느 쪽이 차이를 만드는지는 분리하지 못했다.
- babylon의 재컴파일 조건을 바꾼 15쌍에서 strict 1.060 [1.032, 1.097], 인라인이 없더라도 숫자 필드를 두 곳 이상 특수화한 큰 함수에 한 번 더 허용하면 1.052 [1.012, 1.097], `norecsize=0`은 1.046 [0.999, 1.104], `narrowhints`는 1.079 [1.019, 1.097]였다. 크기 제한을 더 풀어도 차이가 남아 기본 정책에는 반영하지 않았다.
- babylon 15쌍은 strict 1.070 [1.030, 1.094], 혼합 대조군 1.023 [0.992, 1.111], L17737·16818·16762·16730·18727을 Tier 1.5에 넘긴 혼합 모드 1.082 [1.047, 1.133]였다. 이 다섯 함수의 컴파일러만 바꿔서는 회복되지 않았다. 다른 배치의 사본, 컴파일 시점과 설치 실패가 섞여 있어 특정 함수 하나의 O2 비용으로 결론 내릴 수 없다.

### 실행 시간

1차는 같은 비동기 정책으로 예산을 8,192회로 고정한 실험 빌드다. 최종 빌드는 설정한 threshold에 비례하게 계산한다(기본값은 동일). 같은 시기에 동기 설치도 인라인 통계를 기록하게 수정했다. 측정은 모두 비동기다. 1차는 검증 작업 일부와 겹쳤고, 2차는 순서를 바꿔 후보부터 시작했다.

#### Octane

각각 31쌍, 목표 140 ms와 120 ms, 1분 부하 평균 13~30과 9~15. 두 번 다 가장 큰 중앙값은 NavierStokes였다.

| 입력 | 1차 | 2차 |
|---|---:|---:|
| richards | 0.9778 [0.409, 1.605] | 1.0065 [0.993, 1.029] |
| deltablue | 1.0044 [0.588, 1.911] | 1.0123 [1.000, 1.047] |
| crypto | 1.0124 [0.725, 1.208] | 0.9367 [0.737, 1.053] |
| raytrace | 0.9468 [0.865, 1.243] | 0.9567 [0.692, 1.226] |
| earley-boyer | 1.0063 [0.908, 1.124] | 0.9955 [0.851, 1.044] |
| regexp | 1.0116 [0.848, 1.270] | 0.9984 [0.930, 1.029] |
| splay | 0.9558 [0.787, 1.101] | 0.9670 [0.864, 1.275] |
| navier-stokes | 1.0127 [0.967, 1.150] | 1.0156 [1.001, 1.120] |
| **기하평균** | 0.9889 [0.913, 1.065] | 0.9856 [0.943, 1.029] |

편차가 컸던 두 입력과 한계에 가장 가까운 NavierStokes를 테스트 종료 후 다시 비교했다(51쌍, 150 ms, 부하 4~5). DeltaBlue 1.007 [0.966, 1.118], Crypto 0.968 [0.789, 1.093], NavierStokes 1.016 [0.993, 1.039]였다.

#### Web Tooling

1차는 13쌍(부하 16~25), 2차는 11쌍(13~30)이었다. 2차 babylon은 0.587~1.913으로 편차가 커서 다른 테스트가 모두 끝난 뒤 8개를 15쌍씩 재측정했다(부하 4~6). 세 번 모두 한 라운드에 각 런타임의 run을 한 번씩 실행했다.

| 입력 | 1차 | 2차 | 재측정 |
|---|---:|---:|---:|
| acorn | 0.9293 [0.890, 0.948] | 0.9711 [0.818, 1.478] | 0.9791 [0.942, 1.026] |
| babylon | 1.0361 [0.932, 1.094] | 1.2051 [0.587, 1.913] | 1.0616 [1.022, 1.155] |
| esprima | 0.9481 [0.749, 1.003] | 0.9464 [0.845, 1.399] | 0.9434 [0.913, 0.989] |
| espree | 1.0059 [0.746, 2.377] | 0.9725 [0.797, 1.051] | 0.9933 [0.936, 1.020] |
| source-map | 1.0234 [0.812, 1.285] | 1.0300 [0.863, 1.356] | 1.0057 [0.986, 1.049] |
| chai | 1.0346 [0.862, 1.108] | 1.0441 [0.836, 1.131] | 1.0394 [1.000, 1.064] |
| postcss | 0.9759 [0.877, 1.194] | 0.9903 [0.898, 1.055] | 1.0049 [0.943, 1.069] |
| uglify-js | 0.9301 [0.838, 1.097] | 0.9402 [0.923, 0.975] | 0.9501 [0.893, 1.027] |
| **기하평균** | 0.9805 [0.933, 1.090] | 1.0210 [0.886, 1.094] | 1.0020 [0.971, 1.013] |

재측정에서 esprima는 전 라운드가 빨랐고 babylon은 전 라운드가 느렸다. chai도 중앙값이 세 번 모두 3% 이상 느렸다. 최종 기하평균의 0.2% 차이는 측정 편차보다 작지만, 세 번 중 두 번 기준을 넘었으므로 반복 통과로 볼 수 없다.

#### Marked 시작 시간

| 측정 | 캐시 없음 | 메모리 캐시 |
|---|---:|---:|
| 11쌍, 3x, 부하 20~30 | 1.025 [0.715, 1.274] | 1.031 [0.879, 1.111] |
| 13쌍, 4x, 부하 7~9 | 1.002 [0.945, 1.046] | 1.008 [0.913, 1.062] |

재측정 중앙값은 1% 이내 차이였다. 두 중앙값 모두 1을 조금 넘어 엄밀히 시간 증가가 없다고 단정할 수는 없다.

### 측정 방법

Apple M5 Ultra, darwin/arm64. 베이스는 `eec4b20`에서 미리 빌드한 바이너리로 고정했다. main의 HEAD가 이동한 뒤에는 `git worktree add --detach`로 같은 커밋을 다시 체크아웃해 재측정했다. 두 트리에 같은 Web Tooling 번들을 복사하고 `QNGG_MIR_NO_VERIFY=1`을 사용했다. 기능 검증에는 이 변수를 설정하지 않았다.

두 트리의 `aot` 패키지에 아래 임시 테스트를 `go test -overlay`로 추가해 각각 `go test -c ./aot`로 빌드했다. `aot/`에서 `W=crypto` 또는 `W=wt/esprima` 등으로 지정하고 `-test.run '^TestM4L$'`로 실행한다. 프로파일링에는 별도 빌드에서만 `o2MeasureLoad`의 opts에 `qngg.WithProfiling()`을 추가했다.

```go
func TestM4L(t *testing.T) {
    for _, w := range mirMeasureWorkloads(t) {
        if w.name != os.Getenv("W") {
            continue
        }
        o2PolicyKnob = parseO2PolicyLines(os.Getenv("P"))
        var c loadCost
        if os.Getenv("C") != "" {
            specBatchObserver = c.observe
            t.Cleanup(func() { specBatchObserver = nil })
        }
        l := o2MeasureLoad(t, w, 0, true)
        fmt.Println("READY", l.once.Nanoseconds(), c.size, c.clMin.Nanoseconds(), c.altFuncs, c.funcs)
        in := bufio.NewScanner(os.Stdin)
        for in.Scan() {
            var n int
            fmt.Sscan(in.Text(), &n)
            start := time.Now()
            for range n {
                l.run()
            }
            fmt.Println("RUN", time.Since(start).Nanoseconds())
        }
        return
    }
    t.Fatal("unknown workload")
}
```

- 워밍업 후 양쪽 READY의 더 작은 단일 실행 시간으로 목표 시간에 해당하는 반복 횟수를 반올림했다(최소 1). 양쪽 프로세스에 동일한 횟수를 한 줄씩 전달하고 RUN을 받은 뒤 다음 프로세스를 실행했다. 매 라운드 순서를 바꿨고 재측정은 새 런타임에서 시작했다. 시간은 RUN의 ns 값으로 프로세스 간 통신과 컴파일을 제외했다. 각 열은 라운드별 비율의 중앙값 [최소, 최대]다. 기하평균도 라운드마다 구한 후 중앙값과 범위를 냈다.
- 비용은 `C=1`로 WT 8개와 RayTrace를 각기 별도 프로세스에서 한 번씩 로드하고 양쪽 순서를 뒤집어 반복했다. `loadCost.observe`가 측정하는 투기 모듈별 Cranelift 3회 최솟값의 합과 Wasm 바이트 합이다. 후보 1,002/1,002개와 1,001/1,001개 모두 O2였다. 기준 대비 Cranelift는 1,901→1,615 ms 및 1,894→1,485 ms로 시간비 중앙값 0.817 [0.784, 0.850], 크기는 18,360,742→13,837,283 B 및 18,238,736→13,874,730 B로 0.757 [0.754, 0.761]였다. 1분 부하 평균은 10~30이었다.
- 시작 시간은 두 트리의 `benchmarks`에서 `go test -c`로 빌드한 뒤 `-test.run '^$' -test.bench '^BenchmarkColdStart$/^Marked$/^qngg-aot(-memcache)?$'`로 프로세스 순서를 번갈아 실행했다.

### 검증

`go build ./...`, `go vet ./...`, `golangci-lint run`(0 issues), `gofmt -l .`(출력 없음), `go test ./... -count=1` 통과. `go test ./aot/ -count=1`도 `QNGG_AOT_MIR=off`, `o0`, `o2`, `o2` + `QNGG_MIR_O2_ALL=1`, ALL 단독에서 통과했다. `TestMIRO2ArrayFieldMiss`는 배열 루프의 shape 변경과 getter·setter, `TestMIRO2LargeInlineMiss`는 인라인에 실패한 큰 호출자의 재컴파일 횟수, `TestMIRO2RetryInstall`은 설치 재시도 조건과 상한을 확인한다.


## M4m — strict O2의 재귀 호출과 문자열 루프

기준은 별도 worktree의 `f6f73f1` 기본값(MIR O0 + 정책 O2 + Tier 1.5), 후보는 MIR O0 + `QNGG_MIR_O2_ALL=1`이다. 양쪽 모두 `QNGG_AOT_MIR`를 해제했다. 시간비는 후보 / 기준으로 작을수록 빠르다.

**기본값 전환 보류.** 검증 종료 후 Octane은 두 번 모두 통과했다. WT는 chai의 차이가 줄었으나 babylon이 반복해서 3%를 넘었고 source-map과 기하평균도 일관되게 통과하지 못했다. 기본 정책과 `QNGG_MIR_O2_ALL=1` 선택 방식을 유지한다.

### chai L14064 stringDistance

- 이 함수는 `charAt`이나 `charCodeAt` 대신 `slice`로 문자열을 잘라 재귀 호출하고 2차원 배열에 결과를 저장한다. [M4l](mir-milestones.md#m4l--strict-o2의-무효화와-재설치)에서 양쪽 모두 직접 호출 3개와 intrinsic 1개를 만들었지만 실제 호출 경로에는 차이가 있었다. Tier 1.5의 `emitFastDirectCallGuards`는 자기 자신과의 동일성을 호출 위치에서 검사한다. O2는 fast ABI 본문 안에서도 `$o2_direct_call`을 거쳐 일반 배치 대상과 같은 함수·epoch·realm 검사를 했다.
- fast ABI 안에서 같은 바이트코드로 관측된 단일 대상의 일반 호출은 실행 중인 함수 객체와 비교한다. 같으면 클래스·바이트코드·realm도 같다. 바인딩이 해제됐거나 Tier 1으로 돌아갔거나 generation이 무효화되면 기존 호출 경로를 쓴다. 인자 수가 형식 인자 수와 같은 0~3개인 경우에만 적용한다. 세 번째 인자 앞의 IC 매개변수도 전달한다. 별도 계측 빌드에서 PC 117·134·161 모두 이 경로를 생성했다.
- 기존 intrinsic은 두 인자의 `Math.max`(PC 81)였다. `Math.min`은 PC 98에서 읽고 세 번째 인자의 조건 분기 뒤 PC 190에서 호출하므로 같은 기본 블록만 보는 baseline의 짝 찾기가 실패한다. O2는 전역 객체와 메서드 읽기가 연속된 경우 IC에서 후보를 얻고, 속성 특수화 전에 SSA에서 실제 호출의 함수 피연산자를 확인한다. 호출 시 함수와 C 시그니처를 검사하고 세 인자가 모두 숫자일 때만 기존 f64 min/max 두 개로 계산한다. 숫자가 아니면 원래 호출에서 재개해 변환 순서와 예외를 보존한다. 변경 후 intrinsic 2개, 직접 호출 3개였다.
- `TestMIRO2MinMaxThree`는 부호 있는 0, NaN, 무한대, 객체 변환 순서, 메서드 교체를 검사한다. `TestMIRO2RecursiveRebind`는 재귀 도중 호출 대상을 바꾸고 세 번째 인자를 확인한다.

### babylon의 무효화

`o2Invalidated` 진입 시점에 함수별 누적 횟수에서 이전 컴파일까지의 횟수를 빼고 PC를 바이트코드와 대응시켰다. `specBatchObserver`와 `o2GiveUpHook`으로 컴파일과 포기를 따로 셌다.

| 함수 | 변경 전 strict 한 로드 | 변경 후 strict 한 로드 |
|---|---|---|
| L17737 readWord1, 137명령 | PC 5 `get_field` 8회, 재컴파일 0회 후 포기 | 컴파일 1회, 무효화·포기 없음 |
| L16818 skipSpace, 155명령 | PC 3 `get_field` 4회와 PC 48 `call_method` 4회, 재컴파일 0회 후 포기 | 컴파일 1회, 무효화·포기 없음 |

두 읽기는 모두 `this.state`였다. 컴파일 당시 shape 9005 하나, 자체 속성, 슬롯 오프셋 0, `ValHintOther`였으므로 숫자 태그 가드는 없었다. PC 48은 `charCodeAt`이다. 호출 가드 중 어느 검사가 실패했는지는 PC만으로 구분할 수 없다. 서로 다른 PC의 실패도 함수 단위 한도 8회에 합산된다. 두 함수 모두 인라인한 호출이 없어 120명령 이상에서 첫 무효화로 포기했다.

ALL admission에서 재컴파일 크기 제한에 걸리는 함수 중 interrupt poll과 `get_length`가 있고 원소 접근이 없는 경우 속성 가드 실패를 해당 IC에서 처리한다. 루프 분석 전이므로 두 명령이 같은 루프에 있는지는 검사하지 않는다. 원소 접근이 있는 함수는 M4l 규칙을 유지한다. `charCodeAt` 자체의 가드와 무효화 한도는 유지하므로 호출 실패만으로도 한도에 도달하면 포기할 수 있다. `TestMIRO2LengthLoopMiss`가 shape 변경과 getter·setter의 효과를 확인한다.

별도 프로파일 로드(150 µs 간격, 2초, JSFuncs.Self)에서 readWord1은 기본값의 fast 5.40%에서 후보의 일반 투기 진입 5.76%로, skipSpace는 일반 투기 진입 4.94%에서 fast 4.84%로 바뀌었다. fullCharCodeAtPos는 O0 4.25%에서 투기 진입 0.66%로 줄었다. 반면 processComment fast는 6.62% → 8.40%, nextToken은 일반 투기 진입 1.80% → fast 3.36%였다. processComment는 두 로드 모두 배치 출력 항목에 없었다. 다른 배치의 사본까지 실행되므로 단일 함수의 컴파일 통계나 표본 비율만으로 전체 시간 차이를 설명할 수 없다.

#### 대조 실험

- 모든 함수에서 숫자 힌트가 없는 `this` 읽기를 특수화하지 않으면 babylon 11쌍 1.119 [1.084, 1.165]였다. 이 범위 전체에 로컬 실패 경로를 두어도 13쌍 1.072 [0.995, 1.105]였다. 두 실험 모두 채택하지 않았다.
- 1분 부하 평균 7에서 15쌍씩 교차 비교한 결과 후보 1.064 [1.020, 1.106], 첫 설치 실패까지 재시도 1.070 [1.025, 1.121], 후보의 `SpeculateThreshold`를 256에서 4,096으로 높인 진단 설정 0.990 [0.942, 1.048]였다. 다른 11쌍에서도 4,096은 1.004 [0.627, 1.227]였다. 모든 함수의 컴파일 시점과 직접 호출 승격이 함께 바뀐다. 첫 요청에서 `push_this`로 시작하는 함수만 15배 예산을 추가하면 1.047, 큰 바인딩에서만 같은 예산을 추가하면 1.127이었다. 다른 13쌍에서 4,096은 esprima 1.027 [0.937, 1.096], chai 0.972 [0.951, 1.075]였다. 부하가 7~9로 내려간 뒤 17쌍씩 다시 측정한 4,096은 babylon 0.990 [0.825, 1.144]·0.987 [0.725, 1.205]였지만 esprima 1.043 [0.947, 1.136]으로 기준을 넘었다.
- 부하 4~6에서 중간값도 교차 측정했다(11쌍). 1,024와 2,048 순으로 babylon 1.017 [0.995, 1.037]·1.013 [1.000, 1.090], esprima 0.982 [0.959, 1.013]·1.009 [0.974, 1.062], source-map 1.017 [1.009, 1.271]·1.020 [1.010, 1.086]이었다.

### 측정 방법

Apple M5 Ultra, darwin/arm64. 후보 `458ba3f`, 기준 `f6f73f1`. 두 worktree에 같은 Web Tooling 번들을 복사했다. [M4l의 임시 테스트와 측정 절차](mir-milestones.md#측정-방법)를 사용했다. 두 트리에서 각각 임시 테스트를 overlay로 추가하고 `go test -c ./aot`로 빌드했다. 측정 프로세스만 `QNGG_MIR_NO_VERIFY=1`을 사용했다.

- 워크로드마다 새 프로세스 두 개에서 `o2MeasureLoad(t, w, 0, true)`로 준비했다. 두 프로세스의 READY 중 짧은 시간으로 목표 시간에 해당하는 반복 수를 반올림했다(최소 1). 같은 횟수로 양쪽의 RUN을 한 번씩 재고 매 라운드 순서를 뒤집었다. 1차는 기준, 2차는 후보를 먼저 로드하고 실행했다. 기하평균도 각 라운드에서 먼저 계산했다. 표는 시간비 중앙값 [최소, 최대]다.
- 컴파일 비용은 `C=1`로 WT 8개와 RayTrace를 각각 별도 프로세스에서 로드했다. 모듈별 Cranelift 3회 최솟값과 Wasm 바이트를 합산했다. 두 번째 측정은 후보부터 로드했다.
- Marked는 두 트리의 `benchmarks`에서 `go test -c`로 빌드해 `-test.run '^$' -test.bench '^BenchmarkColdStart$/^Marked$/^qngg-aot(-memcache)?$' -test.benchtime 4x`로 프로세스 순서를 번갈아 실행했다.
- 별도의 `benchmarks` 모듈에서도 `-test.run '^$' -test.bench '^BenchmarkWebTooling$/^(babylon|chai)$/^qngg-aot$' -test.benchtime 2s`로 5쌍을 교차 실행했다. 이 벤치마크는 1회 워밍업 뒤 측정한다. 부하 23~39에서 babylon 1.053 [0.896, 1.142], chai 0.992 [0.947, 1.036]였다.

### 컴파일 비용

| 회차 | 기준 → 후보 Cranelift (ms) | 시간비 | 기준 → 후보 Wasm (B) | 크기비 | 후보 O2 / 투기 함수 |
|---|---|---:|---|---:|---:|
| 1 | 1,974.8 → 1,631.9 | 0.826 | 18,447,814 → 13,947,787 | 0.756 | 999 / 999 |
| 2 | 2,393.1 → 2,167.6 | 0.906 | 18,086,634 → 14,033,093 | 0.776 | 1,007 / 1,007 |

중앙값은 Cranelift 0.866 [0.826, 0.906], 크기 0.766 [0.756, 0.776]이다. 부하 평균 16~67, 70~138에서 두 번 모두 합계 기준을 통과했다.

### 실행 시간

검증과 겹친 두 번은 Octane 25쌍(목표 110 ms), WT 13쌍(목표 100 ms)이었다. 부하 평균이 100을 넘어 편차가 커진 구간이 있어 별도로 다시 측정했다.

검증 종료 후에는 Octane 31쌍, WT 11쌍(모두 목표 100 ms)씩 새 런타임에서 반복했다. 각 입력 종료 시점의 1분 부하 평균 범위는 Octane 18~42와 9~19, WT 16~34와 6~13이었다. 같은 시기에 다른 벤치마크도 실행했다.

#### Octane

| 입력 | 검증 중 1차 | 검증 중 2차 | 재측정 1차 | 재측정 2차 |
|---|---:|---:|---:|---:|
| richards | 1.0096 [0.799, 1.093] | 0.9400 [0.659, 1.242] | 1.0058 [0.710, 1.088] | 1.0060 [0.660, 1.067] |
| deltablue | 1.0098 [0.903, 1.257] | 1.0544 [0.529, 2.764] | 1.0158 [0.759, 1.046] | 1.0133 [0.930, 1.402] |
| crypto | 0.9711 [0.386, 1.889] | 1.0299 [0.485, 1.977] | 1.0067 [0.687, 1.118] | 0.9552 [0.795, 1.059] |
| raytrace | 1.0244 [0.610, 2.565] | 1.0332 [0.475, 2.127] | 0.9395 [0.792, 1.131] | 0.9268 [0.734, 1.023] |
| earley-boyer | 1.0235 [0.801, 1.174] | 1.0210 [0.426, 1.480] | 1.0080 [0.725, 1.384] | 1.0025 [0.951, 1.227] |
| regexp | 0.9813 [0.629, 1.157] | 0.9868 [0.691, 1.528] | 0.9997 [0.774, 1.144] | 0.9996 [0.656, 1.246] |
| splay | 0.9591 [0.699, 1.147] | 0.9492 [0.600, 2.131] | 0.9514 [0.724, 1.172] | 0.9404 [0.680, 1.026] |
| navier-stokes | 1.0056 [0.437, 1.807] | 1.0201 [0.912, 1.210] | 1.0126 [0.860, 1.101] | 1.0160 [0.807, 1.189] |
| **기하평균** | 1.0038 [0.818, 1.130] | 1.0125 [0.874, 1.288] | 0.9812 [0.885, 1.046] | 0.9752 [0.912, 1.033] |

#### Web Tooling

| 입력 | 검증 중 1차 | 검증 중 2차 | 재측정 1차 | 재측정 2차 |
|---|---:|---:|---:|---:|
| acorn | 0.9229 [0.759, 1.644] | 0.9438 [0.867, 1.413] | 0.9640 [0.812, 1.132] | 0.9636 [0.895, 0.970] |
| babylon | 1.0574 [0.829, 1.182] | 1.0412 [0.902, 1.103] | 1.0534 [0.905, 1.276] | 1.0506 [1.013, 1.261] |
| esprima | 0.9339 [0.626, 1.057] | 0.9414 [0.846, 1.005] | 0.9644 [0.815, 1.148] | 0.9585 [0.763, 1.256] |
| espree | 0.9799 [0.850, 1.156] | 0.9992 [0.918, 1.144] | 1.0222 [0.927, 1.321] | 0.9941 [0.863, 1.089] |
| source-map | 0.9824 [0.397, 1.379] | 1.0177 [0.947, 1.244] | 1.0305 [0.975, 1.066] | 1.0145 [0.989, 1.028] |
| chai | 1.0205 [0.739, 1.817] | 0.9950 [0.930, 1.831] | 0.9858 [0.943, 1.179] | 0.9908 [0.950, 1.229] |
| postcss | 1.0074 [0.677, 1.267] | 0.9928 [0.814, 1.156] | 0.9989 [0.888, 1.141] | 0.9709 [0.834, 1.056] |
| uglify-js | 1.0343 [0.867, 1.368] | 0.9638 [0.780, 1.022] | 0.9643 [0.916, 1.013] | 0.9419 [0.932, 0.983] |
| **기하평균** | 0.9970 [0.862, 1.066] | 0.9900 [0.940, 1.096] | 1.0047 [0.962, 1.028] | 0.9849 [0.975, 1.025] |

Octane은 검증 종료 후 두 번 모두 각 스위트 1.02 이하, 기하평균 1 이하였다. WT는 babylon이 네 번 모두 1.03을 넘었고 기하평균도 재측정 1차에서 1.0047이었다. source-map은 두 재측정에서 기준 양쪽으로 갈렸다. 부하 7~9에서 세 입력을 25쌍씩 다시 측정하니 babylon 1.0616 [1.006, 1.294], source-map 1.0474 [0.850, 1.284], chai 1.0022 [0.678, 1.082]였다.

#### Marked 시작 시간

| 측정 | 캐시 없음 | 메모리 캐시 |
|---|---:|---:|
| 1차 13쌍 | 0.961 [0.673, 1.064] | 1.021 [0.780, 1.693] |
| 2차 13쌍 | 1.014 [0.868, 1.121] | 0.961 [0.473, 1.405] |
| 검증 종료 후 11쌍 | 0.989 [0.936, 1.069] | 1.018 [0.848, 1.142] |

메모리 캐시에서는 부하 17~22의 재측정에서 중앙값이 1.8% 높았다. 세 측정에서 방향이 일정하지 않았고 편차를 넘는 회귀는 확인하지 못했다.

### 1,024회 예산 대조 실험

기준은 그대로 두고 후보 로드에서만 `BaselineConfig.SpeculateThreshold`를 1,024로 바꿨다. 첫 탐색(배치 항목 기록, Octane 23쌍, WT 11쌍)은 각각 0.9920 [0.937, 1.027], 0.9815 [0.970, 1.051]이었다. DeltaBlue가 1.0209 [0.983, 1.050]였으나 별도 41쌍은 1.0060 [0.834, 1.080]이었다. 아래는 항목 기록 없이 위 재측정과 같은 방식으로 두 번 더 잰 결과다.

| 입력 | 1,024 1차 | 1,024 2차 |
|---|---:|---:|
| richards | 0.9939 [0.760, 1.043] | 1.0073 [0.840, 1.089] |
| deltablue | 1.0133 [0.651, 1.181] | 1.0016 [0.744, 1.061] |
| crypto | 0.9765 [0.748, 1.392] | 0.9841 [0.719, 1.267] |
| raytrace | 0.9279 [0.652, 0.993] | 0.9362 [0.642, 1.531] |
| earley-boyer | 1.0042 [0.922, 1.222] | 1.0124 [0.687, 1.219] |
| regexp | 1.0091 [0.683, 1.716] | 1.0015 [0.938, 1.169] |
| splay | 0.9466 [0.853, 1.264] | 0.9411 [0.858, 1.244] |
| navier-stokes | 1.0151 [0.934, 1.127] | 1.0132 [0.906, 1.051] |
| **기하평균** | 0.9899 [0.908, 1.041] | 0.9856 [0.893, 1.064] |

| 입력 | 1,024 1차 | 1,024 2차 |
|---|---:|---:|
| acorn | 0.9547 [0.842, 1.180] | 0.9438 [0.835, 1.034] |
| babylon | 1.0085 [0.980, 1.183] | 1.0242 [0.775, 1.449] |
| esprima | 0.9990 [0.885, 1.159] | 1.0002 [0.765, 1.111] |
| espree | 0.9101 [0.868, 1.300] | 0.9631 [0.954, 0.987] |
| source-map | 1.0192 [0.777, 1.472] | 1.0149 [1.002, 1.026] |
| chai | 1.0237 [0.921, 1.180] | 0.9818 [0.829, 0.996] |
| postcss | 1.0334 [0.850, 1.323] | 0.9800 [0.931, 1.070] |
| uglify-js | 0.9495 [0.761, 1.200] | 0.9604 [0.929, 1.185] |
| **기하평균** | 1.0070 [0.966, 1.056] | 0.9747 [0.947, 1.029] |

WT + RayTrace 합계는 Cranelift 0.922·0.919, 크기 0.703·0.716이었다. 투기 항목 896/896개와 901/901개가 O2였다. 별도 측정 빌드에서 기본 예산만 1,024로 설정한 Marked(9쌍, 3x)는 캐시 없이 0.947 [0.896, 1.057]·0.987 [0.843, 1.097], 메모리 캐시 0.974 [0.658, 1.043]·1.027 [0.899, 1.204]였다.

1,024에서는 babylon이 1.0085·1.0242로 줄었고 Octane도 두 번 모두 통과했다. 그러나 WT 기하평균 1.0070·0.9747, postcss 1.0334·0.9800으로 같은 설정에서 두 번 모두 기준을 만족하지 못했다. 부하 평균 10~12에서 따로 측정한 19쌍은 postcss 0.9892 [0.894, 1.186], chai 0.9953 [0.952, 1.490], source-map 1.0249 [1.009, 1.084]였다. 특정 입력만 다시 잰 결과로 전체 기하평균을 대체하지 않았다. 기본 예산 256을 유지한다.

### 검증

`GOMAXPROCS=3`에서 `go build ./...`, `go vet ./...`, `golangci-lint run`(0 issues), `gofmt -l .`(출력 없음), `go test ./... -count=1` 통과. `go test ./aot/ -count=1`도 `QNGG_AOT_MIR=off`, `o0`, `o2`, `o2` + `QNGG_MIR_O2_ALL=1`, ALL 단독에서 통과했다. MIR은 `mir-v18`로 올렸다. baseline의 AltFastEntry는 MIR에 배치 정보를 전달하며 기존 `baseline-v2.17` Wasm 지문은 그대로다. C와 qjs.wasm은 변경하지 않았다.


## M4n — 배치가 갈린 O2 호출

기준은 별도 worktree의 `9b1e8a6` 기본 정책(MIR O0 + 정책 O2 + Tier 1.5)이다. 기존 strict는 같은 커밋에서 `QNGG_MIR_O2_ALL=1`을 켠 경우, 후보는 `ad46f01`에서 같은 옵션을 켠 경우다. 세 경로 모두 `QNGG_AOT_MIR`를 해제했다. 시간비는 작을수록 빠르다.

**기본값 전환 보류.** 이미 다른 모듈에 있는 fast entry를 호출해 babylon의 미해결 대상 중앙값을 225개에서 120개로 줄였다. 부하가 내려간 두 번의 전체 재측정에서 babylon의 경과 시간비가 1.0433과 1.0561로 모두 1.03을 넘었다. 기본값은 정책 O2와 Tier 1.5를 유지한다.

### 호출자가 컴파일될 때의 차이

작업자는 첫 요청에서 최대 6 ms, 마지막 요청에서 2 ms까지 기다려 최대 48개를 모은 뒤 소유자별로 나눈다. JS 스레드는 호출자를 등록한 직후 같은 소유자의 아직 컴파일하지 않은 직접 호출 대상도 깊이 2, 최대 16개까지 등록한다. 먼저 큐에 들어갔거나 설치된 함수는 이 승격 대상에서 빠진다. 배치가 어디서 끊기는지는 앞 배치의 컴파일 시간에도 좌우된다.

- 같은 배치에 있으면 직접 호출할 수 있고, strict의 admission이 단독으로는 거절한 대상도 호출자와 함께 채택할 수 있다.
- 배치에 없는 함수도 내부 사본(companion)으로 들어오면 fast ABI로 호출할 수 있다. 기본 정책은 사본에 피드백을 쓰고 strict는 피드백을 제거한다. 자체적으로 외부 직접 호출이 있는 함수는 비동기 사본에서 빠진다.
- 이전에는 해당 함수의 fast entry가 이미 다른 모듈에 있어도 로컬 대상과 사본이 모두 없으면 그 호출 경로는 일반 호출로 남았다. 기존 fast cell은 같은 배치에 있던 대상의 **재컴파일**을 따라가는 데만 쓰였다.

#### 변경

비동기 strict의 JS 스레드가 직접 호출 피드백을 수집할 때 이미 fast cell이 있고 큐에 있거나 fast entry가 준비됐거나 설치 이력이 있는 대상의 셀 주소와 형식 인자 수를 저장한다. 작업자는 이 스냅샷만 읽는다. 로컬 대상과 사본이 없을 때만 이 정보로 호출을 만든다. O2 입력에는 IC가 하나 이상 있어 세 번째 인자부터 IC 포인터가 들어가는 기존 레이아웃을 쓸 수 있다.

기존과 같이 바이트코드를 고정하고 설치 시 살아 있는 대상을 검증한다. 실행 시 함수 동일성, epoch, 유효한 투기 슬롯, realm을 검사한다. 셀 첫 단어가 현재 슬롯과 같고 둘째 단어가 0이 아닐 때만 그 번호로 `call_indirect`한다. 실패하면 다음 다형 대상이나 일반 호출로 간다. 설치 전에는 셀이 비어 있고 설치·교체 시 새 슬롯을 기록하며 무효화 시 비운다. 호출자의 재컴파일은 필요 없다. 셀이 없을 때 얻은 피드백, 끝내 fast entry가 없는 함수, admission에서 빠진 호출자는 여전히 영향을 받는다.

[M4m의 예산 실험](mir-milestones.md#m4m--strict-o2의-재귀-호출과-문자열-루프)에 따라 비동기 strict의 초기 기본 예산은 256에서 1,024로 올렸다. 초기 피드백을 더 모으고 직접 호출 승격은 유지한다. 명시한 0 이외의 값은 유지하며 동기·기존 컴파일러·기본 정책은 그대로 256이다. 같은 런타임의 관리자는 가장 작은 예산을 유지한다. 무효화 후 예산도 이 기준에 비례한다.

### 실행별 배치 추적

측정용 Go overlay에서 `specBatchObserver`로 각 배치의 멤버·사본(BC와 시작 행), `Alt`, `DirectBatchCalls`, `FastExport`, 인라인 수와 피드백 대상을 기록했다. `resolveDirectCallSiteArms`와 `BatchCalls.DirectCall`에서 대상 해석 실패와 채택된 arm을 최종 모듈에 연결했다. 호출자 BC, 호출 명령 인덱스, 대상 BC, 경로가 같은 항목은 배치 안에서 한 번만 세고 사본 자체가 호출자인 경우는 제외했다.

입력마다 새 런타임을 다섯 번 로드했다. 각 로드에서 세 프로세스의 순서를 순환하며 9라운드씩 실행했다. ms는 각 로드의 중앙값을 다시 집계했다. 기본 대비는 라운드별 비율의 중앙값을 로드별로 집계했다. 표는 중앙값 [최소, 최대]다. 각 개수는 로드별 합계의 중앙값이다. 직접은 출력의 호출 위치 수, fast export는 셀용으로 내보낸 함수 수다. 로컬 fast·일반 ABI·사본·외부 셀·미해결은 개별 대상 수이며 다형 호출은 여러 대상을 가질 수 있다. 미해결은 그 대상용 직접 경로를 만들지 못한 경우다. 런타임 가드의 적중 횟수나 실제 일반 호출 횟수는 측정하지 않았다.

| 입력 | 모드 | ms | 기본 대비 | 배치 | O2/전체 | 직접 | fast export | 로컬 fast | 일반 ABI | 사본 | 외부 셀 | 미해결 |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| babylon | 기본 | 361.5 [346.1, 438.7] | — | 29 | 28/171 | 212 | 13 | 152 | 0 | 60 | 0 | 186 |
| babylon | 기존 strict | 349.3 [326.9, 414.4] | 0.932 [0.828, 1.183] | 33 | 204/204 | 281 | 128 | 185 | 0 | 94 | 0 | 225 |
| babylon | 후보 | 350.9 [344.1, 430.2] | 0.872 [0.751, 1.065] | 45 | 170/170 | 303 | 96 | 139 | 0 | 50 | 104 | 120 |
| esprima | 기본 | 491.8 [386.6, 748.3] | — | 19 | 24/93 | 195 | 10 | 157 | 0 | 38 | 0 | 54 |
| esprima | 기존 strict | 451.0 [375.3, 595.5] | 0.902 [0.720, 0.979] | 22 | 107/107 | 217 | 60 | 167 | 0 | 54 | 0 | 91 |
| esprima | 후보 | 481.6 [419.8, 672.0] | 1.012 [0.930, 1.087] | 25 | 94/94 | 212 | 51 | 112 | 2 | 66 | 32 | 62 |
| postcss | 기본 | 331.2 [282.5, 352.3] | — | 41 | 23/168 | 127 | 7 | 73 | 14 | 40 | 0 | 20 |
| postcss | 기존 strict | 325.9 [273.5, 355.7] | 0.901 [0.831, 0.984] | 41 | 144/144 | 99 | 53 | 63 | 9 | 27 | 0 | 25 |
| postcss | 후보 | 340.4 [272.5, 380.0] | 0.948 [0.851, 1.358] | 35 | 98/98 | 71 | 38 | 42 | 4 | 23 | 0 | 12 |
| source-map | 기본 | 264.8 [252.3, 296.0] | — | 18 | 12/44 | 26 | 5 | 17 | 3 | 6 | 0 | 4 |
| source-map | 기존 strict | 276.0 [251.5, 344.8] | 0.993 [0.956, 1.091] | 19 | 37/37 | 29 | 10 | 14 | 3 | 12 | 0 | 4 |
| source-map | 후보 | 274.9 [263.5, 339.4] | 1.012 [0.982, 1.246] | 15 | 31/31 | 26 | 8 | 13 | 3 | 11 | 0 | 2 |

| 입력 | 모드 | 로드별 ms | 로드별 배치 수 | 로드별 외부 셀 | 로드별 미해결 |
|---|---:|---:|---:|---:|---:|
| babylon | 기본 | 361.5 / 350.3 / 346.1 / 365.6 / 438.7 | 36 / 29 / 34 / 28 / 29 | 0 / 0 / 0 / 0 / 0 | 197 / 180 / 195 / 184 / 186 |
| babylon | 기존 strict | 334.8 / 414.4 / 384.4 / 349.3 / 326.9 | 29 / 33 / 34 / 34 / 32 | 0 / 0 / 0 / 0 / 0 | 223 / 225 / 246 / 232 / 223 |
| babylon | 후보 | 349.6 / 350.9 / 344.1 / 359.5 / 430.2 | 48 / 46 / 45 / 41 / 45 | 150 / 104 / 104 / 112 / 97 | 120 / 134 / 127 / 112 / 112 |
| esprima | 기본 | 748.3 / 386.6 / 735.6 / 452.9 / 491.8 | 19 / 19 / 17 / 19 / 19 | 0 / 0 / 0 / 0 / 0 | 53 / 54 / 54 / 55 / 55 |
| esprima | 기존 strict | 493.7 / 375.3 / 595.5 / 424.8 / 451.0 | 24 / 19 / 24 / 17 / 22 | 0 / 0 / 0 / 0 / 0 | 96 / 91 / 101 / 84 / 91 |
| esprima | 후보 | 495.0 / 419.8 / 672.0 / 481.6 / 479.6 | 22 / 25 / 22 / 25 / 28 | 23 / 32 / 32 / 26 / 38 | 73 / 62 / 60 / 62 / 71 |
| postcss | 기본 | 324.9 / 331.2 / 337.7 / 282.5 / 352.3 | 38 / 43 / 39 / 41 / 42 | 0 / 0 / 0 / 0 / 0 | 19 / 21 / 20 / 20 / 20 |
| postcss | 기존 strict | 334.0 / 275.1 / 355.7 / 273.5 / 325.9 | 38 / 41 / 42 / 38 / 41 | 0 / 0 / 0 / 0 / 0 | 25 / 25 / 24 / 25 / 22 |
| postcss | 후보 | 339.1 / 272.5 / 376.8 / 380.0 / 340.4 | 35 / 34 / 32 / 35 / 35 | 0 / 0 / 0 / 0 / 0 | 12 / 12 / 15 / 11 / 11 |
| source-map | 기본 | 296.0 / 252.3 / 264.8 / 269.7 / 259.1 | 18 / 19 / 18 / 18 / 19 | 0 / 0 / 0 / 0 / 0 | 4 / 4 / 4 / 4 / 4 |
| source-map | 기존 strict | 344.8 / 251.5 / 285.8 / 276.0 / 255.3 | 19 / 21 / 18 / 17 / 19 | 0 / 0 / 0 / 0 / 0 | 4 / 4 / 4 / 4 / 4 |
| source-map | 후보 | 303.0 / 268.1 / 274.9 / 339.4 / 263.5 | 14 / 15 / 15 / 14 / 15 | 0 / 0 / 0 / 0 / 0 | 2 / 2 / 2 / 2 / 2 |

#### 빠른 로드와 느린 로드

다섯 로드의 실행 시간 중앙값에 대한 표본 변동계수(표준편차/평균)는 아래와 같다. 측정 중 부하 평균 50~90에서 다른 작업도 실행됐다. 배치 차이와 CPU 경합이 함께 반영된다. 아래 호출의 괄호 안 숫자는 바이트코드 명령 인덱스다.

| 입력 | 기본 | 기존 strict | 후보 | 후보 최단 / 최장 로드 |
|---|---:|---:|---:|---|
| babylon | 10.2% | 10.1% | 9.8% | 3 / 5 |
| esprima | 29.8% | 17.8% | 18.7% | 2 / 3 |
| postcss | 8.0% | 11.8% | 12.7% | 2 / 4 |
| source-map | 6.2% | 13.3% | 10.9% | 5 / 4 |

- **babylon**. 기존 strict 최단(5)과 최장(2)에서 L17071(71) → L16880은 로컬 fast와 사본, L17626(68) → L16634는 사본과 로컬 fast였다. 후보 최단과 최장에서는 L16730(51) → L16880이 외부 셀과 로컬 fast였다. 두 경우 모두 일반 호출을 피할 경로가 생겼다. 1차 L16698(16) → L16665, L17284(93) → L17737은 기본과 기존 strict에서 미해결, 후보에서 셀이었다. 후보가 배치 수는 더 많아도 미해결 대상 중앙값은 225개에서 120개로 줄었다.
- **esprima**. 1차 L17669(9) → L20951은 기본과 기존 strict에서 미해결, 후보에서 셀이었다. 반대로 L17834(55) → L17827은 양쪽의 로컬 fast에서 미해결로 바뀌었다. 후보 최단과 최장의 차이 중 하나는 L19262(12) → L19205로, 최단은 미해결이고 최장은 셀이었다. 후보 양쪽 모두 셀 대상이 32개였다. 미해결 대상이 줄어도 실행 시간 편차까지 줄지 않았다.
- **postcss**. 1차 L24125(24) → L24102는 기본은 일반 ABI 직접 호출, 두 strict는 미해결이었다. 후보 최단과 최장에서 공통으로 나타난 호출자 행·명령·대상 행 조합은 같은 경로였다. 한쪽에만 나타난 조합은 5개였다. 다섯 번 모두 셀 호출이 0개였고 후보의 컴파일 수도 줄었다. 이 입력의 차이는 외부 셀로 설명할 수 없다.
- **source-map**. L298 `addMapping`의 L823 `ArraySet.add` 호출 두 개(58, 78)는 세 모드 15개 로드에서 모두 미해결이었다. 후보는 미해결이 매번 이 두 개였고 최단·최장에 공통된 호출은 경로가 같았다. 기존 strict의 1차 L17786 `doQuickSort` 재컴파일에서 L17770 등이 멤버에서 사본으로 바뀌었다. 기본은 같은 1차에서 L17786을 Tier 1.5로 컴파일했다.

계측 자체도 타이밍에 영향을 준다. 특히 1초 동안 새 모듈이 없으면 워밍업을 끝내므로 실행 중 늦은 재컴파일도 기록될 수 있다. 관측한 호출 경로만으로 전체 차이의 원인을 단정하거나 계측한 시간비를 전환 판정에 쓰지 않았다.

#### 셀을 미리 예약하는 대조 실험

Source-map의 L823은 L800에서 호출할 때 로컬 fast 본문이 있다. 그러나 L823의 작업을 만들 때는 아직 직접 호출 대상으로 표시되지 않아 셀이 없었다. 그 뒤 같은 배치에 L800이 들어와도 L823은 fast entry를 외부로 내보내지 않는다. L823은 L844를 직접 호출하므로 L298의 사본 대상에서도 빠진다.

별도 측정 빌드에서 `specReadCtx.fastCell`의 `directTarget` 조건을 비동기 strict에서만 제거했다. L298의 두 호출이 모두 셀을 쓰게 됐다. 후보 대비 시간비는 9쌍 1.0744 [0.392, 2.028], 항목 기록을 끈 11쌍씩은 0.9980 [0.641, 1.674]와 1.0175 [0.643, 1.152]였다. 1분 부하 평균은 65~85였다. 별도 한 번의 네 입력 비용 측정에서 모듈 크기는 0.946배, Cranelift는 0.802배였으나 컴파일한 함수 수도 365개에서 352개로 줄었다. 할당한 epoch cell은 네 런타임 합계 1,845개에서 2,055개, Source-map만 보면 81개에서 111개로 늘었다. 런타임당 4,096개인 공용 풀을 더 쓰면서 반복 측정에서 실행 시간 이득이 확인되지 않아 이 변경은 제외했다.

### 게이트 측정 방법

- 별도 worktree와 후보의 `benchmarks/webtooling/dist`에 같은 번들을 복사했다. [M4l의 방식](mir-milestones.md#m4l--strict-o2의-무효화와-재설치)으로 각 트리에 `go test -overlay`를 적용해 `o2MeasureLoad(t, w, 0, true)`로 실행했다. `QNGG_MIR_NO_VERIFY=1`이며 프로세스마다 런타임을 새로 만들고 투기 모듈이 1초간 더 생기지 않을 때까지 최대 20초 워밍업했다. 두 프로세스의 단일 실행 시간 중 작은 값으로 목표 100 ms에 해당하는 반복 수를 반올림했다(최소 1). 같은 반복 수를 전달하고 매 라운드 순서를 바꾸며 프로세스 내부 실행 시간만 비교했다. 두 번째 측정은 로드 순서도 바꿨다. 배치 기록은 껐다.
- 실행 시간 표는 라운드별 후보/기본의 중앙값 [최소, 최대]다. 기하평균도 매 라운드에서 먼저 구했다. 검증 중 두 번은 Octane 25쌍, WT 11쌍으로 측정했다. 1분 부하 평균 34~96에서 개별 라운드 차이가 컸다.
- 별도로 `QNGG_MIR_O2_ALL=1 QNGG_MIR_NO_VERIFY=1 QNGG_MIR_O2_MEASURE=1 QNGG_MIR_MEASURE_ONLY=wt/babylon,wt/source-map,wt/esprima,wt/postcss QNGG_MIR_MEASURE_REPORT=1 QNGG_MIR_MEASURE_ROUNDS=3 go test ./aot -run 'TestMIRO2Measure$' -v -timeout 0` 통과. 이 테스트는 MIR 모드를 내부에서 바꿔 Tier 1.5와 비교하므로 기본 정책 대비 게이트에 쓰지 않았다.

#### 투기 모듈 비용

WT 8개와 RayTrace를 각각 새 프로세스에서 로드했다. `loadCost.observe`가 같은 Wasm을 세 번 컴파일한 최솟값을 모듈별로 더했다. 표의 시간은 ms, 크기는 바이트다.

| 차수 | 기본 → 후보 Cranelift | 시간비 | 기본 → 후보 Wasm | 크기비 | 후보 O2 / 전체 |
|---|---:|---:|---:|---:|---:|
| 1 | 2,462.3 → 2,244.7 | 0.912 | 18,188,175 → 12,734,002 | 0.700 | 860/860 |
| 2 | 2,458.0 → 2,308.4 | 0.939 | 17,968,530 → 12,683,890 | 0.706 | 864/864 |

시간비 중앙값 0.925 [0.912, 0.939], 크기비 0.703 [0.700, 0.706]으로 두 번 모두 1.25와 1.30 이하였다.

#### Marked 시작 시간

각 worktree의 `benchmarks`에서 `go test -c`로 빌드했다. `-test.run '^$' -test.bench '^BenchmarkColdStart$/^Marked$/^qngg-aot(-memcache)?$' -test.benchtime 3x`를 프로세스 순서를 교대하며 11쌍씩 실행했다.

| 차수 | 캐시 없음 | 메모리 캐시 |
|---|---:|---:|
| 1 | 1.077 [0.860, 1.802] | 0.945 [0.525, 1.240] |
| 2 | 1.041 [0.537, 1.682] | 1.026 [0.569, 1.181] |
| 재측정 1 (`GOMAXPROCS=4`) | 1.007 [0.581, 1.148] | 0.983 [0.878, 1.210] |
| 재측정 2 (`GOMAXPROCS=4`) | 1.003 [0.892, 1.070] | 1.003 [0.848, 1.086] |

캐시 없이 네 번 모두 중앙값이 높았다. 부하가 내려간 마지막 측정에서는 두 모드 모두 0.3% 차이로 잡음을 넘는 회귀는 확인하지 못했다.

#### 실행 시간

재측정은 Octane 31쌍, WT 13쌍으로 세 번 실행했다. 두 번째와 세 번째 WT 측정은 서로 다른 런타임에서 동시에 진행했다. `GOMAXPROCS`는 검증 중에는 8, 재측정은 6이었다. 경과 시간 측정 바깥에서 `getrusage(RUSAGE_SELF)`로 프로세스의 사용자·시스템 CPU 시간 합계도 함께 수집했다. 다른 고루틴의 CPU 시간도 더해지므로 경과 시간 기준을 대체하지 않는다.

| 입력 | 검증 중 1차 | 검증 중 2차 | 재측정 1차 | 재측정 2차 | 재측정 3차 |
|---|---:|---:|---:|---:|---:|
| richards | 0.9721 [0.429, 2.124] | 1.0120 [0.418, 1.800] | 0.9517 [0.255, 1.556] | 1.0162 [0.980, 1.047] | 1.0210 [0.924, 1.264] |
| deltablue | 1.0596 [0.288, 2.530] | 0.9692 [0.387, 2.155] | 1.0336 [0.518, 2.157] | 1.0273 [0.840, 1.113] | 1.0021 [0.706, 1.162] |
| crypto | 0.9174 [0.354, 2.256] | 1.0412 [0.251, 3.537] | 1.0209 [0.678, 2.357] | 0.9705 [0.681, 1.087] | 0.9312 [0.639, 1.558] |
| raytrace | 0.8271 [0.311, 2.525] | 0.9413 [0.266, 3.110] | 0.9784 [0.465, 2.087] | 0.9279 [0.881, 0.976] | 0.9325 [0.565, 1.057] |
| earley-boyer | 0.9810 [0.205, 2.706] | 0.9310 [0.561, 2.519] | 1.0257 [0.537, 1.509] | 1.0135 [0.977, 1.264] | 1.0042 [0.838, 1.083] |
| regexp | 1.1241 [0.624, 3.064] | 1.0194 [0.871, 3.894] | 1.0011 [0.605, 1.507] | 1.0069 [0.875, 1.145] | 0.9968 [0.868, 1.258] |
| splay | 1.0166 [0.228, 1.669] | 0.9962 [0.561, 1.400] | 0.9813 [0.825, 1.169] | 0.9757 [0.776, 1.120] | 0.9709 [0.739, 1.172] |
| navier-stokes | 0.9748 [0.410, 1.400] | 0.9309 [0.343, 1.568] | 1.0158 [0.998, 1.312] | 1.0153 [0.938, 1.169] | 1.0173 [0.714, 1.460] |
| **기하평균** | 0.9522 [0.681, 1.235] | 0.9720 [0.650, 1.406] | 0.9912 [0.845, 1.217] | 0.9897 [0.957, 1.037] | 0.9784 [0.922, 1.100] |

| 입력 | 검증 중 1차 | 검증 중 2차 | 재측정 1차 | 재측정 2차 | 재측정 3차 |
|---|---:|---:|---:|---:|---:|
| acorn | 1.0619 [0.493, 1.955] | 0.9215 [0.510, 1.663] | 1.1225 [0.802, 1.481] | 0.9265 [0.844, 1.016] | 0.9620 [0.862, 1.047] |
| babylon | 1.0358 [0.301, 1.542] | 1.0612 [0.945, 1.973] | 1.0050 [0.726, 1.468] | 1.0433 [0.975, 1.103] | 1.0561 [0.756, 1.327] |
| esprima | 1.0969 [0.857, 1.648] | 1.0898 [0.920, 1.388] | 0.9165 [0.552, 1.476] | 1.0248 [0.893, 1.147] | 1.0052 [0.901, 1.036] |
| espree | 0.9232 [0.544, 1.694] | 0.8667 [0.485, 1.242] | 0.9467 [0.655, 1.226] | 0.9409 [0.888, 0.961] | 0.8789 [0.796, 0.904] |
| source-map | 1.1154 [0.759, 2.326] | 1.0407 [0.577, 1.851] | 1.0167 [0.916, 1.051] | 1.0065 [0.992, 1.085] | 1.0072 [0.868, 1.203] |
| chai | 1.0380 [0.542, 1.604] | 0.9816 [0.617, 2.016] | 0.9966 [0.968, 1.074] | 0.9965 [0.953, 1.137] | 0.9938 [0.953, 1.024] |
| postcss | 1.0729 [0.528, 1.460] | 1.0916 [0.434, 2.048] | 0.9807 [0.891, 1.063] | 0.9768 [0.815, 1.092] | 0.9870 [0.878, 1.295] |
| uglify-js | 0.9057 [0.406, 1.649] | 0.6718 [0.530, 2.435] | 0.9434 [0.894, 0.962] | 0.9445 [0.922, 1.018] | 0.9590 [0.922, 1.040] |
| **기하평균** | 1.0158 [0.726, 1.268] | 0.9835 [0.848, 1.258] | 0.9862 [0.904, 1.082] | 0.9874 [0.936, 1.011] | 0.9749 [0.931, 1.016] |

재측정 2·3차의 부하 평균은 각각 14~38, 13~23이었다. 두 번 모두 WT 기하평균은 통과했다. Octane 기하평균은 통과했지만 2차 DeltaBlue 1.0273, 3차 Richards 1.0210이 개별 기준을 넘었다. WT에서는 같은 두 번 모두 babylon이 1.03을 넘었다. 그때 babylon의 CPU 시간비는 각각 1.0016 [0.803, 1.431], 1.0102 [0.808, 1.464]였다. 경과 시간과 CPU 시간이 달라서 4~6% 차이를 전부 코드 생성이나 배치 순서에 귀속할 수 없다.

부하 평균 15~17에서 이 세 입력만 따로 31쌍(목표 120 ms) 더 실행하니 Richards 1.0048 [0.951, 1.029], DeltaBlue 1.0124 [0.719, 1.142], babylon 1.0221 [0.622, 1.363]이었다. 특정 입력의 재측정으로 전체 결과를 대체하지 않았다. 경과 시간 기준을 모두 만족한 전체 측정이 두 번 나오지 않아 전환을 보류했다.

### 검증

`GOMAXPROCS=3`에서 `go build ./...`, `go vet ./...`, `golangci-lint run`(0 issues), `gofmt -l .`(출력 없음), `go test ./... -count=1` 통과. `go test ./aot/ -count=1`도 `QNGG_AOT_MIR=off`, `o0`, `o2`, `o2` + `QNGG_MIR_O2_ALL=1`, ALL 단독에서 모두 통과했다.

- `TestMIRO2DirectCallRecompile/later_O2_caller`는 먼저 호출한 함수와 인자 다섯 개인 대상을 설치한 뒤 새 호출자를 실행한다. 사본 생성 조건을 피하고 새 호출자가 별도 모듈에서 호출하는지, 대상 무효화 후 새 fast entry를 쓰는지, 인터프리터와 결과가 같은지 검사한다. 셀 정보 전달만 제거한 overlay에서는 새 호출자의 직접 호출을 기다리다 실패했다.
- `TestMIRO2AdmissionDirectTarget`은 호출자가 leaf보다 먼저 예산에 도달하게 바꿨다. 새 런타임을 네 번까지 만들며 우연히 같은 배치가 되기를 기다리던 재시도를 없앴다. `TestMIRO2SpeculateThreshold`는 명시적 예산과 동기·기존·정책 모드의 기본 예산을 확인한다.
- O2 호출부가 바뀌어 `mir-v19`로 올렸다. O0과 `baseline-v2.17`의 Wasm 지문은 유지했다. C와 `qjs.wasm`은 변경하지 않았다.


## M4p — strict O2에서 첫 호출자와 다른 배치의 fast entry

**현재 코드**는 M7의 `2ca37a8`을 기반으로 한 `ad9cc0c`다. [M7 이후 재측정](#m7-이후-재측정)에 현재 기본값과의 비교를 기록했다. 앞부분의 정책 모드 및 호출 추적은 리베이스 전 측정값이다.

### M7 이전 기준

기준은 별도 worktree의 `eacf0e0` 기본값(MIR O0 + strict O2), 정책 모드는 같은 커밋의 `QNGG_MIR_O2_ALL=0`이다. 세 경로 모두 `QNGG_AOT_MIR`는 해제했다. [M4n](mir-milestones.md#m4n--배치가-갈린-o2-호출)의 외부 셀 경로를 그대로 쓰되, 호출자가 먼저 컴파일되는 경우와 호출 대상이 먼저 컴파일되는 경우를 모두 다뤘다.

**결과**. 부하가 내려간 두 로드에서 babylon은 정책 대비 0.980·1.011, 기본 대비 0.964·0.994였다. WT 재측정 두 차례와 Octane 4·6차에서 개별 기준을 통과했다. 전체 측정에는 실패도 있다. 특히 부하가 높은 babylon 3차는 정책 대비 1.078이었다. 직접 호출 경로 확보와 실행 시간 개선을 구분해 아래에 함께 기록했다.

### babylon 추적

측정용 overlay에서 JS 스레드의 `recordDirectCompanion`에 대상 상태·셀·명령 수·IC 수를 기록하고, 작업자의 O2 `directCall`과 `BatchCalls.DirectCall`에서 명령 인덱스별 해석 결과를 수집했다. `specBatchObserver`로 출력과 fast export를 대조했다. 로드별로 호출자 시작 행·명령 인덱스·대상 시작 행·경로가 같으면 한 번만 셌다. 재컴파일로 경로가 달라지면 양쪽에 들어간다. 같은 행의 익명 함수가 합쳐질 수 있고, M4n의 배치별 BC 집계와 단위가 다르다. 실행 중 가드 적중 횟수는 이 표에서 알 수 없다.

| 로드 | 로컬 | 사본 | 외부 셀 | 미해결 | 크기 초과 | 대기 전 | 큐 | 설치 대기 | 컴파일 출력 없음 | 출력 있으나 셀 경로 없음 |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 기본 1 | 127 | 56 | 141 | 104 | 5 | 16 | 21 | 2 | 3 | 57 |
| 기본 2 | 136 | 53 | 142 | 96 | 5 | 14 | 18 | 2 | 3 | 54 |
| 셀만 1 | 119 | 56 | 225 | 17 | 5 | 0 | 4 | 0 | 5 | 3 |
| 셀만 2 | 120 | 54 | 209 | 17 | 5 | 0 | 4 | 0 | 5 | 3 |
| 후보 1 | 149 | 72 | 236 | 11 | 3 | 0 | 1 | 0 | 4 | 3 |
| 후보 2 | 149 | 59 | 236 | 12 | 3 | 0 | 4 | 0 | 2 | 3 |

미해결 오른쪽 여섯 열은 원인별 분해다. 크기 제한을 먼저 적용하고, 같은 대상의 여러 스냅샷 중 해당 컴파일 직전의 마지막 상태를 썼다. 완료 상태에서 출력이 있는 경우에도 fast export가 없거나 그 시점까지 설치되지 않았을 수 있다.

- L16678 `eat`(15개 명령)과 L18027 `finishNode`(13개)가 기본 두 로드에서 각각 33·33개, 12·11개를 차지했다. L18727 `parseSubscript`의 9·159·186번에서 `eat`은 이미 큐에 들어갔고 셀이 없었다. 둘 다 자체 호출이 있어 비동기 사본으로 대체되지 않는다. 셀만 바꾼 두 로드와 최종 후보 두 로드에서 두 대상의 미해결은 0개였다.
- L16750 `readToken`의 20번 → L17089 `getTokenFromCode`(505개 명령, IC 106개)와 L18897 `parseExprAtom`(605개, IC 168개)은 512개 명령·96개 IC 한도를 넘는다. L16730 `nextToken`의 67번 → L24207(101개 명령)은 이미 큐에 들어가 셀이 없었다. IC 상한을 직접 호출 대상에 한해 두 배로 올린 실험은 L17089를 세 번 컴파일했고 L16334는 무효화 뒤 포기했다. 후보는 비동기 strict 직접 호출 대상의 IC만 128개까지 허용한다. L17089는 두 로드에서 모두 fast export를 얻었고 L18897은 계속 한도를 넘는다.
- 직접 호출 후보가 없는 일반 호출도 따로 봤다. 기본의 O2 helper 선택 시점에 대상이 0개인 위치 368·368개 중 294·293개는 대응 IC의 첫 단어가 관찰 내내 0이었다. 예를 들어 L16818의 44번이다. 메가모픽 표식은 L16328의 22번에서 보였지만 이 368곳과 겹치지 않았다. 별도 로드에서 L17737 `readWord1`의 28번 `isIdentifierChar`와 L16750의 4번 `isIdentifierStart`는 standalone call IC에 값이 있어도 epoch가 달랐다. 오래된 포인터는 사용하지 않았다. 문자열 내장 메서드(L17737의 134번 `slice` 등)는 JS 바이트코드용 fast ABI 대상이 아니다.

#### 함수별 비용

각 로드에서 워밍업 뒤 150 µs 주기로 2초 이상 샘플링했다. `profile.Analyze`의 `JSFuncs.Self`가 전체 샘플에서 차지한 비율(%)을 시작 행별로 합쳤다. 개별 항목 1/300 이하를 제외한 값이다. 호출 도우미와 런타임의 비용은 스택에서 보이는 JS 함수에 귀속되므로 이 비율로 개별 호출 한 번의 비용을 분리할 수 없다.

| 함수 | 정책 1·2 | 기본 1·2 | 후보 1·2 |
|---|---:|---:|---:|
| processComment | 6.55·6.50 | 8.33·8.98 | 8.64·7.97 |
| nextToken | 1.33·1.61 | 4.07·3.42 | 4.06·3.90 |
| skipSpace | 5.07·4.61 | 2.35·2.32 | 2.39·2.51 |
| readWord1 | 5.65·5.44 | 4.67·4.80 | 4.66·4.61 |
| parseSubscript | 2.93·2.94 | 3.07·3.14 | 3.05·3.12 |
| eat | 0.45·0.52 | 0.87·0.84 | 0.75·0.50 |
| getTokenFromCode | 1.80·1.38 | 1.52·1.90 | 1.78·1.96 |
| parseExprAtom | 2.83·2.76 | 2.67·3.02 | 2.97·2.85 |

`processComment`는 두 경로 모두 사본으로 실행됐다. strict의 사본은 피드백을 제거한다. 이 함수와 `nextToken`에 귀속된 시간 차이가 남고 `skipSpace`·`readWord1`은 반대 방향이다. 미해결 개수 감소만으로 전체 시간 차이를 설명하기 어렵다.

### 변경 범위 (`9fb8824`)

1. `withinSpecLimits`로 첫 요청·직접 승격·셀 예약에 같은 크기 제한을 적용한다. 직접 대상으로 표시된 비동기 strict 함수만 96개 대신 최대 128개의 IC를 허용한다. 512개 명령 한도는 그대로다.
2. 비동기 strict의 JS 스레드에서 직접 호출 대상이 아직 idle이면 승격 전에 fast cell을 예약한다. IC가 없거나 크기 제한을 넘는 함수는 제외한다. 작업자는 주소와 형식 인자 수의 스냅샷만 읽는다.
3. 먼저 큐에 들어간 작업은 나중에 바꿀 수 없다. 그래서 64개 명령 이하 함수는 호출자가 관찰되기 전에도 셀을 예약한다. 긴 함수는 기존처럼 직접 호출 대상 표시가 있어야 한다. 공용 epoch 풀(4,096개)을 다 쓴 경우에는 셀을 쓰지 않는다.
4. strict의 비동기 배치에서는 해당 셀이 있으면 같은 배치의 호출자가 없어도 가능한 fast entry를 내보낸다. 설치·교체·무효화, BC 고정, 함수 동일성·epoch·realm·슬롯 가드, 일반 호출 대체 경로는 M4n과 같다. 호출자를 다시 컴파일하지 않는다. `mir-v20`으로 올렸고 C와 `qjs.wasm`은 그대로다.

### 대조 실험

`QNGG_MIR_NO_VERIFY=1`에서 별도 작업 트리와 후보의 `benchmarks/webtooling/dist`에 같은 번들을 복사했다. M4n처럼 측정용 Go overlay에서 `o2MeasureLoad(t, w, 0, true)`로 각 프로세스의 런타임을 새로 만들고 새 투기 모듈이 1초 동안 없을 때까지 최대 20초 워밍업했다. 아래 시간비는 경과 시간 기준이며 작을수록 빠르다. 표기는 중앙값 [최소, 최대]다.

세 프로세스(기본·후보·정책)를 한 라운드에 한 번씩 실행하고 여섯 가지 순서를 순환했다. 두 번째 로드는 프로세스를 반대로 시작했다. 기본 대비와 정책 대비는 같은 라운드의 실행 시간을 나눴다. 셀만 바꾼 경우는 24라운드, 나머지 대조 실험은 18라운드다.

| babylon | 부하 | 기본/정책 | 후보/정책 | 후보/기본 |
|---|---:|---:|---:|---:|
| 셀만 1 | 41 | 1.055 [0.908, 1.539] | 1.052 [0.897, 1.293] | 0.994 [0.644, 1.349] |
| 셀만 2 | 28 | 1.014 [0.737, 1.525] | 1.064 [0.956, 1.352] | 1.038 [0.708, 1.661] |
| 셀 + 예산 4,096 1 | 32 | 1.029 [0.923, 1.199] | 1.096 [0.951, 1.264] | 1.061 [0.918, 1.264] |
| 셀 + 예산 4,096 2 | 26 | 1.022 [0.865, 1.205] | 1.026 [0.862, 1.369] | 1.037 [0.814, 1.286] |
| 셀 + IC 128 실험 1 | 32 | 1.041 [0.794, 1.151] | 1.032 [0.715, 1.172] | 0.980 [0.897, 1.172] |
| 셀 + IC 128 실험 2 | 25 | 0.995 [0.505, 1.482] | 0.967 [0.720, 1.286] | 0.984 [0.791, 1.425] |

셀만 바꿨을 때 WT 8개 기하평균은 25쌍씩 0.992·1.047, postcss는 1.056·1.054였다. 1분 부하 평균이 11~61로 올라갔다. 셀만으로는 시간 개선을 확인하지 못했다. 예산은 1,024로 유지했다. IC 128 실험에서 두 번 모두 기본보다 babylon이 빨라 이 변경까지 포함해 재측정했다.

### 투기 모듈 비용

WT 8개와 RayTrace를 각각 새 프로세스에서 실행하고, `loadCost.observe`에서 모듈별로 같은 Wasm을 세 번 컴파일한 최솟값을 합산했다. 두 번째는 로드 순서를 바꿨다. 테스트와 겹쳐 1분 부하 평균은 76~133이었다.

| 차수 | Cranelift ms 기본 → 후보 | 시간비 | Wasm 바이트 기본 → 후보 | 크기비 | 함수 수 기본 → 후보 |
|---|---:|---:|---:|---:|---:|
| 1 | 2,485.7 → 2,429.9 | 0.978 | 12,666,663 → 14,866,616 | 1.174 | 868 → 876 |
| 2 | 2,360.5 → 2,457.6 | 1.041 | 12,777,377 → 14,859,370 | 1.163 | 867 → 870 |

시간비 중앙값 1.009 [0.978, 1.041], 크기비 1.168 [1.163, 1.174]로 두 차례 모두 1.25·1.30 이하였다.

### 검증

- `GOMAXPROCS=3`에서 `go build ./...`, `go vet ./...`, `golangci-lint run`(0 issues), `gofmt -l .`(출력 없음), `go test ./... -count=1` 통과. `go test ./aot/ -count=1`도 기본값, `QNGG_AOT_MIR=off`, `o0`, `o2`, `QNGG_MIR_O2_ALL=0` 단독 모두 통과했다.
- `TestMIRO2DirectCallRecompile/callee_installed_alone`은 인터프리터로 `get`을 먼저 설치한 뒤에만 `drive`를 호출한다. 다른 모듈의 직접 호출, 교체 뒤 새 fast entry에서 발생하는 스트레스 deopt와 인터프리터 결과를 확인한다. 같은 테스트만 기준 커밋에 overlay로 적용하면 첫 설치에 fast cell이 없어 실패한다. `TestMIRO2FastTargetLimits`는 배치 순서와 무관하게 비동기 strict 직접 호출 대상에만 추가 IC를 허용하는지 확인한다.
- `QNGG_MIR_NO_VERIFY=1 QNGG_MIR_O2_MEASURE=1 QNGG_MIR_MEASURE_ONLY=wt/babylon QNGG_MIR_MEASURE_REPORT=1 QNGG_MIR_MEASURE_ROUNDS=5 go test ./aot -run 'TestMIRO2Measure$' -v -timeout 0` 통과. O2 158/158개, 시간비 0.986 [0.843, 1.017]. 이 테스트는 내부에서 모드를 바꿔 Tier 1.5와 비교하므로 아래 기본값·정책 모드 비교와 분리했다.

### 최종 실행 시간

테스트가 끝난 뒤 `GOMAXPROCS=4`, `QNGG_MIR_NO_VERIFY=1`로 측정했다. 각 프로세스의 단일 실행 시간 중 작은 값으로 목표 100 ms에 해당하는 반복 수를 반올림해 최소 1회로 정하고 같은 횟수를 두 프로세스에 전달했다. 매 라운드마다 순서를 바꿨고 2차는 로드 순서도 바꿨다. 입력마다 별도 프로세스에서 측정하고 Octane과 WT 각각 최대 세 입력을 동시에 실행했다. 시간비는 라운드별 후보/기본이고 기하평균도 라운드별로 먼저 계산했다. Octane 31쌍, WT 19쌍이다.

| 입력 | 1차 | 2차 |
|---|---:|---:|
| richards | 1.0089 [0.920, 1.337] | 0.9677 [0.392, 2.371] |
| deltablue | 0.9965 [0.620, 1.236] | 1.0165 [0.370, 2.420] |
| crypto | 0.9905 [0.774, 1.352] | 1.0158 [0.320, 2.571] |
| raytrace | 1.0363 [0.625, 1.180] | 1.0122 [0.240, 3.774] |
| earley-boyer | 1.0065 [0.628, 1.571] | 1.0458 [0.259, 2.202] |
| regexp | 0.9879 [0.383, 1.672] | 1.0000 [0.555, 1.345] |
| splay | 1.0051 [0.842, 1.552] | 0.9889 [0.675, 2.848] |
| navier-stokes | 1.0033 [0.908, 1.708] | 1.0108 [0.412, 1.138] |
| 기하평균 | 1.0132 [0.888, 1.086] | 0.9984 [0.689, 1.309] |

| 입력 | 1차 | 2차 |
|---|---:|---:|
| acorn | 0.9812 [0.607, 1.374] | 0.9849 [0.883, 1.407] |
| babylon | 1.0074 [0.852, 1.947] | 0.9499 [0.355, 2.077] |
| esprima | 0.9900 [0.718, 1.331] | 1.0296 [0.702, 2.026] |
| espree | 0.9619 [0.636, 1.291] | 0.9933 [0.729, 1.260] |
| source-map | 0.9891 [0.873, 1.906] | 0.9980 [0.782, 1.176] |
| chai | 1.0023 [0.812, 1.129] | 1.0177 [0.718, 1.658] |
| postcss | 1.0261 [0.909, 1.321] | 1.0137 [0.362, 1.241] |
| uglify-js | 1.0269 [0.920, 1.248] | 1.0240 [0.388, 1.881] |
| 기하평균 | 1.0048 [0.891, 1.096] | 0.9945 [0.799, 1.100] |

1분 부하 평균 37~64에서 1차 RayTrace와 2차 EarleyBoyer가 1.02를 넘었다. WT는 두 차례 모두 모든 개별 입력이 1.03 이하였다. 기하평균은 1차가 1을 넘었고 2차는 1 미만이었다. 예를 들어 2차 RayTrace의 최소·최대가 0.240과 3.774로 벌어져 전체 입력을 다시 측정했다.

#### babylon 세 경로 비교

위 WT와 독립된 로드다. 대조 실험과 같은 여섯 순서를 순환했다. ms는 각 경로의 중앙값이고 비율은 같은 라운드끼리 나눈 값의 중앙값이다.

| 차수 | 기본·후보·정책 ms | 기본/정책 | 후보/정책 | 후보/기본 |
|---|---:|---:|---:|---:|
| 1 | 265.26·261.83·271.13 | 0.983 [0.666, 1.166] | 0.980 [0.736, 2.059] | 1.010 [0.800, 2.221] |
| 2 | 344.71·356.00·336.41 | 1.026 [0.617, 1.559] | 1.029 [0.596, 1.760] | 1.029 [0.617, 1.791] |
| 3 | 296.56·329.95·325.13 | 0.993 [0.473, 1.550] | 1.078 [0.686, 2.022] | 1.049 [0.805, 2.243] |
| 4 | 284.34·288.16·283.97 | 1.000 [0.495, 1.582] | 1.003 [0.497, 2.626] | 1.004 [0.635, 2.829] |
| 5 | 264.99·257.93·263.58 | 1.018 [0.800, 1.470] | 0.980 [0.761, 1.239] | 0.964 [0.636, 1.189] |
| 6 | 250.85·252.71·247.49 | 1.012 [0.823, 1.175] | 1.011 [0.860, 1.116] | 0.994 [0.854, 1.091] |

1~4차는 30라운드, 5~6차는 36라운드다. 1분 부하 평균은 차례로 49·55·62·38·27·15였다. 3차부터 `GOMAXPROCS=3`을 사용했다. 후보/정책 CPU 시간비는 3~6차 1.067·1.013·0.983·1.007, 후보/기본은 1.057·1.015·0.965·0.993이었다. 5~6차는 경과 시간으로도 두 기준 모두 만족했다. 다만 이때 기본/정책도 1.018·1.012라서 과거 4~6% 차이가 같은 크기로 재현되지 않았다. 특히 3차에서 후보/정책은 CPU 시간으로도 1.02를 넘었다. 모든 로드에서 회귀를 없앴다고 단정할 수 없다.

#### Marked 시작 시간

각 작업 트리의 `benchmarks` 모듈에서 `go test -c`로 만든 실행 파일에 `-test.run '^$' -test.bench '^BenchmarkColdStart$/^Marked$/^qngg-aot(-memcache)?$'`를 지정했다. 매 쌍의 프로세스 순서를 바꿨다.

| 차수 | 캐시 없음 | 메모리 캐시 |
|---|---:|---:|
| 1 (9쌍, 3x) | 0.998 [0.802, 1.363] | 1.021 [0.869, 1.644] |
| 2 (9쌍, 3x) | 1.027 [0.721, 1.600] | 1.070 [0.818, 1.424] |
| 재측정 (11쌍, 2x) | 0.952 [0.678, 1.193] | 0.999 [0.849, 1.654] |
| 부하 하락 뒤 (11쌍, 2x) | 0.999 [0.926, 1.047] | 1.015 [0.911, 1.164] |

재측정에서는 `GOMAXPROCS`를 4에서 3으로 줄였다. 메모리 캐시 사용 시 앞 두 중앙값은 증가했으나 세 번째에는 차이가 없었다. 이 부하에서 작은 시작 시간 차이는 판별하기 어려웠다.

#### 전체 입력 재측정

`GOMAXPROCS=3`, Octane 41쌍(목표 120 ms), WT 23쌍(목표 100 ms)으로 각각 최대 두 입력을 동시에 실행했다. 경과 시간 측정 밖에서 `getrusage(RUSAGE_SELF)`로 프로세스의 사용자·시스템 CPU 시간 합계도 수집했다. 같은 프로세스의 다른 고루틴도 포함되므로 CPU 시간비는 보조 자료다.

| 입력 | 3차 경과 | 3차 CPU | 4차 경과 | 4차 CPU |
|---|---:|---:|---:|---:|
| richards | 0.9939 [0.572, 1.655] | 0.9978 [0.934, 1.103] | 1.0032 [0.782, 1.251] | 1.0063 [0.945, 1.126] |
| deltablue | 0.9728 [0.498, 1.652] | 0.9708 [0.865, 1.205] | 0.9928 [0.698, 1.525] | 1.0017 [0.811, 1.268] |
| crypto | 0.9941 [0.926, 1.323] | 0.9947 [0.668, 1.514] | 0.9894 [0.656, 1.321] | 0.9911 [0.519, 2.048] |
| raytrace | 1.0034 [0.859, 4.108] | 1.0088 [0.854, 1.145] | 1.0133 [0.740, 1.211] | 1.0201 [0.922, 1.210] |
| earley-boyer | 1.0063 [0.733, 2.588] | 1.0088 [0.879, 1.303] | 0.9981 [0.545, 1.322] | 1.0003 [0.905, 1.106] |
| regexp | 1.0355 [0.656, 2.105] | 1.0068 [0.822, 1.153] | 0.9904 [0.917, 1.220] | 0.9912 [0.918, 1.140] |
| splay | 0.9506 [0.441, 1.706] | 0.9888 [0.749, 1.190] | 0.9994 [0.913, 1.337] | 1.0000 [0.933, 1.175] |
| navier-stokes | 1.0053 [0.785, 1.375] | 1.0021 [0.828, 1.082] | 0.9976 [0.856, 1.104] | 0.9996 [0.925, 1.077] |
| 기하평균 | 1.0094 [0.847, 1.282] | 0.9948 [0.913, 1.054] | 1.0078 [0.887, 1.072] | 1.0043 [0.916, 1.117] |

| 입력 | 3차 경과 | 3차 CPU | 4차 경과 | 4차 CPU |
|---|---:|---:|---:|---:|
| acorn | 0.9337 [0.663, 2.053] | 0.9332 [0.796, 1.207] | 0.9817 [0.872, 1.371] | 0.9912 [0.886, 1.191] |
| babylon | 0.9677 [0.724, 1.142] | 0.9688 [0.792, 1.107] | 0.9933 [0.791, 1.081] | 0.9960 [0.901, 1.075] |
| esprima | 0.9782 [0.816, 1.426] | 0.9741 [0.839, 1.082] | 1.0182 [0.859, 1.254] | 1.0243 [0.945, 1.160] |
| espree | 1.0035 [0.739, 1.527] | 1.0281 [0.930, 1.103] | 0.9505 [0.819, 1.116] | 0.9634 [0.871, 1.029] |
| source-map | 0.9885 [0.581, 1.558] | 0.9774 [0.872, 1.090] | 1.0030 [0.821, 1.436] | 1.0024 [0.909, 1.129] |
| chai | 0.9622 [0.491, 2.168] | 0.9843 [0.839, 1.118] | 1.0114 [0.849, 1.364] | 1.0121 [0.913, 1.132] |
| postcss | 0.9864 [0.744, 1.506] | 0.9966 [0.871, 1.194] | 0.9765 [0.840, 1.379] | 0.9785 [0.877, 1.184] |
| uglify-js | 1.0154 [0.852, 1.167] | 1.0167 [0.869, 1.184] | 0.9913 [0.894, 1.087] | 0.9934 [0.945, 1.040] |
| 기하평균 | 0.9741 [0.874, 1.173] | 0.9769 [0.932, 1.056] | 0.9934 [0.939, 1.045] | 0.9931 [0.964, 1.038] |

WT 3·4차는 기하평균과 개별 기준을 모두 통과했다. Octane은 3차 RegExp가 경과 시간 1.036, CPU 시간 1.007이었다. 4차는 모든 스위트의 경과 시간비가 1.02 이하였다. 앞에서 기준을 넘은 세 입력만 51쌍씩 다시 보니 RayTrace 1.008 [0.859, 1.829], EarleyBoyer 1.001 [0.742, 1.244], RegExp 1.005 [0.925, 1.203]이었다.

#### 부하 하락 뒤 Octane

1분 부하 평균이 16 안팎으로 내려가면서 전체를 41쌍, 51쌍으로 한 번씩 더 쟀다. 5차 Crypto는 CPU 시간도 1.027이었다. 마지막 열은 1~6차의 경과 시간비 중앙값 여섯 개를 같은 비중으로 집계한 값이다.

| 입력 | 5차 경과 | 6차 경과 | 6개 중앙값의 중앙값 [최소, 최대] |
|---|---:|---:|---:|
| richards | 1.0027 [0.928, 1.125] | 1.0081 [0.931, 1.230] | 1.0030 [0.9677, 1.0089] |
| deltablue | 1.0038 [0.906, 1.143] | 0.9943 [0.846, 1.140] | 0.9954 [0.9728, 1.0165] |
| crypto | 1.0279 [0.935, 1.150] | 1.0091 [0.983, 1.223] | 1.0016 [0.9894, 1.0279] |
| raytrace | 1.0098 [0.898, 1.145] | 1.0141 [0.890, 1.080] | 1.0128 [1.0034, 1.0363] |
| earley-boyer | 1.0172 [0.792, 1.294] | 1.0007 [0.980, 1.075] | 1.0064 [0.9981, 1.0458] |
| regexp | 0.9992 [0.913, 1.043] | 0.9975 [0.933, 1.068] | 0.9984 [0.9879, 1.0355] |
| splay | 0.9956 [0.881, 1.109] | 1.0007 [0.950, 1.044] | 0.9975 [0.9506, 1.0051] |
| navier-stokes | 0.9972 [0.979, 1.015] | 1.0021 [0.974, 1.033] | 1.0027 [0.9972, 1.0108] |
| 기하평균 | 1.0048 [0.979, 1.040] | 1.0033 [0.983, 1.035] | 1.0063 [0.9984, 1.0132] |


Octane 4·6차는 모든 스위트가 1.02 이하였다. 1·2·3·5차는 한 스위트씩 초과했다. 여섯 번의 중앙값 기준으로는 RayTrace가 1.013으로 가장 느려졌고 여섯 번 모두 1보다 컸다. 전체 기하평균 중앙값도 1.006이라서 이 변경의 작은 실행 비용까지 배제할 수 없다.

### 1분 부하 평균 12 미만에서 시작한 교차 재측정

위의 측정 뒤 별도 조건으로 다시 실행했다. 매 입력·차수마다 `uptime`의 1분 부하 평균이 12 미만일 때만 세 경로의 비교를 시작했다. 12 이상이면 120초 뒤 다시 확인했다. 실행 도중 12를 넘은 경우도 결과에 포함했다. `GOMAXPROCS=2`로 제한하고 각 입력에서 세 프로세스를 매번 새로 만들어 세 차례 측정했다. 실행 시간은 매 라운드 순서를 바꿨고, Octane은 목표 60 ms로 12라운드, WT는 6라운드, babylon은 18라운드였다.

표는 각 차수 안에서 짝지은 시간비의 중앙값을 먼저 구한 뒤 세 차수의 중앙값 [최소, 최대]을 나타낸다. 기본은 `eacf0e0` strict, 정책은 같은 커밋의 `QNGG_MIR_O2_ALL=0`, 후보는 `9fb8824`다. 기하평균은 앞선 표와 같이 라운드별로 먼저 계산했다. WT에서는 8개 입력에 공통인 첫 6라운드를 썼다. 비용은 WT 8개와 RayTrace의 합계 비율이다. Marked는 같은 벤치마크를 3x로 세 차례 측정했다.

| Octane | 후보/기본 | 후보/정책 | 기본/정책 |
|---|---:|---:|---:|
| crypto | 0.9918 [0.9743, 1.0194] | 1.0128 [0.9927, 1.0216] | 1.0065 [0.9650, 1.0368] |
| deltablue | 0.9898 [0.9834, 0.9933] | 1.0040 [0.9811, 1.0118] | 1.0077 [1.0020, 1.0185] |
| earley-boyer | 0.9895 [0.9882, 0.9948] | 0.9993 [0.9930, 1.0065] | 1.0057 [1.0050, 1.0331] |
| navier-stokes | 0.9965 [0.9926, 0.9976] | 1.0151 [1.0146, 1.0230] | 1.0191 [1.0152, 1.0239] |
| raytrace | 0.9968 [0.9775, 0.9988] | 0.9472 [0.9423, 0.9477] | 0.9468 [0.9387, 0.9554] |
| regexp | 0.9898 [0.9889, 0.9975] | 1.0064 [0.9964, 1.0156] | 1.0180 [1.0006, 1.0182] |
| richards | 1.0004 [0.9968, 1.0042] | 1.0163 [1.0002, 1.0219] | 1.0161 [1.0013, 1.0222] |
| splay | 1.0137 [0.9909, 1.0151] | 0.9739 [0.9693, 0.9747] | 0.9630 [0.9550, 0.9808] |
| 기하평균 | 0.9987 [0.9922, 1.0085] | 0.9980 [0.9805, 1.0047] | 0.9931 [0.9776, 1.0048] |

| WT | 후보/기본 | 후보/정책 | 기본/정책 |
|---|---:|---:|---:|
| acorn | 1.0152 [0.9807, 1.0319] | 0.9396 [0.9280, 0.9947] | 0.9528 [0.8956, 0.9630] |
| babylon | 0.9949 [0.9733, 1.0292] | 1.0050 [0.9990, 1.0370] | 1.0168 [1.0135, 1.0326] |
| chai | 1.0056 [0.9817, 1.0151] | 0.9940 [0.9851, 1.0049] | 0.9947 [0.9795, 1.0097] |
| espree | 0.9902 [0.9816, 1.0152] | 0.9302 [0.8959, 0.9729] | 0.9253 [0.9128, 0.9592] |
| esprima | 0.9991 [0.9955, 1.0119] | 1.0021 [0.9518, 1.0071] | 1.0019 [0.9673, 1.0055] |
| postcss | 0.9949 [0.9943, 1.0052] | 0.9916 [0.9916, 1.0051] | 0.9915 [0.9816, 1.0154] |
| source-map | 1.0259 [1.0008, 1.0315] | 1.0300 [1.0072, 1.0571] | 1.0211 [1.0040, 1.0248] |
| uglify-js | 0.9829 [0.9704, 0.9950] | 0.9631 [0.9504, 0.9706] | 0.9815 [0.9771, 0.9816] |
| 기하평균 | 1.0061 [0.9968, 1.0139] | 0.9880 [0.9850, 0.9971] | 0.9814 [0.9801, 0.9868] |

| 비용·시작 시간 | 후보/기본 | 후보/정책 | 기본/정책 |
|---|---:|---:|---:|
| Wasm | 1.1608 [1.1589, 1.1809] | 0.8190 [0.8061, 0.8214] | 0.6944 [0.6936, 0.7088] |
| Cranelift | 1.0374 [1.0054, 1.0393] | 0.9296 [0.9274, 0.9346] | 0.8960 [0.8923, 0.9296] |
| Marked | 0.9804 [0.9547, 1.0718] | 0.9926 [0.8259, 1.0338] | 0.9645 [0.8424, 1.0397] |
| 메모리캐시 | 0.9907 [0.9669, 1.0294] | 1.0127 [0.9429, 1.0239] | 0.9946 [0.9751, 1.0222] |

총 78개 비교의 시작 부하 평균은 3.64~11.98이었다. babylon의 정책 대비 중앙값은 1.005로 목표를 만족했다. 세 차례 중 한 번은 1.037이었다. Octane은 세 번 모두 전 스위트가 기본 대비 1.02 이하였다. WT는 라운드별 기하평균의 중앙값이 1.0061로 **기하평균 기준을 넘었다**. 개별 입력 중앙값은 모두 1.03 이하지만 acorn과 source-map은 각각 한 번 1.03을 넘었다. 입력별 중앙값부터 구하고 그 기하평균을 내면 WT 0.9997 [0.9986, 1.0040], Octane 0.9961 [0.9919, 0.9971]이다. 집계 순서에 따라 WT 판정이 달라져 앞선 전체 실행 시간 표를 그대로 유지했다.
### M7 이후 재측정

`2ca37a8`로 리베이스한 `ad9cc0c`(`mir-v20`)를 별도 작업 트리의 `2ca37a8` 기본값과 비교했다. M7부터 strict O2만 존재한다. `rtmod.FastTarget`에 셀 주소와 형식 인자 수를 전달하고, 비동기 `attachO2`는 이미 예약한 셀을 그대로 사용한다. 같은 배치에 호출자가 있는지 다시 집계하던 `directCallTargets`를 제거했다. 동기 모드에는 작은 함수의 선예약과 IC 추가 허용을 적용하지 않는다.

`GOMAXPROCS=3`에서 `go build ./...`, `go vet ./...`, `golangci-lint run`(0 issues), `gofmt -l .`(출력 없음), `go test ./... -count=1`, `go test ./aot/ -count=1` 모두 통과했다. `TestMIRO2FastTargetLimits`와 `TestMIRO2DirectCallRecompile`도 별도로 통과했다. M7에서 제거된 환경변수별 테스트는 반복하지 않았다.

각 입력마다 1분 부하 평균이 12 미만일 때 시작해 별도 프로세스 한 쌍을 세 차례 로드했다. `GOMAXPROCS=2`, `QNGG_MIR_NO_VERIFY=1`에서 동시에 최대 두 입력을 실행했다. 2차 로드 순서를 바꾸고 매 라운드 실행 순서를 교대했다. 두 워밍업의 마지막 실행 시간 중 짧은 값으로 목표 70 ms의 반복 수를 반올림해 최소 1회로 맞췄다. Octane 22쌍, WT 12쌍의 라운드별 후보/기본 비율을 계산하고 차수별 중앙값 세 개의 중앙값 [최소, 최대]을 표시했다. 기하평균도 라운드별로 먼저 구했다. WT 8개와 RayTrace는 워밍업에서 관찰한 모듈을 실행 시간 측정 뒤 같은 엔진에서 세 번씩 다시 컴파일해 모듈별 최솟값을 합했다. Marked는 같은 벤치마크를 각 프로세스에서 3x로 측정했다.

| Octane | 경과 시간비 | CPU 시간비 |
|---|---:|---:|
| crypto | 1.0010 [0.9964, 1.0113] | 1.0004 [0.9958, 1.0207] |
| deltablue | 0.9834 [0.9795, 0.9946] | 0.9809 [0.9795, 0.9940] |
| earley-boyer | 1.0000 [0.9981, 1.0027] | 1.0011 [0.9968, 1.0025] |
| navier-stokes | 1.0010 [0.9995, 1.0020] | 1.0002 [0.9983, 1.0017] |
| raytrace | 1.0108 [1.0061, 1.0210] | 1.0110 [1.0092, 1.0251] |
| regexp | 0.9907 [0.9840, 1.0020] | 0.9932 [0.9846, 1.0004] |
| richards | 1.0068 [0.9963, 1.0119] | 1.0074 [0.9966, 1.0100] |
| splay | 0.9952 [0.9944, 0.9982] | 0.9963 [0.9908, 1.0005] |
| 기하평균 | 1.0008 [0.9992, 1.0009] | 1.0041 [0.9986, 1.0044] |

| WT | 경과 시간비 | CPU 시간비 |
|---|---:|---:|
| acorn | 0.9983 [0.9529, 1.0359] | 0.9924 [0.9495, 1.0549] |
| babylon | 0.9733 [0.9704, 0.9928] | 0.9736 [0.9716, 0.9921] |
| chai | 1.0083 [0.9922, 1.0179] | 1.0092 [0.9935, 1.0162] |
| espree | 0.9904 [0.9543, 1.0015] | 0.9906 [0.9548, 1.0016] |
| esprima | 0.9939 [0.9911, 1.0008] | 0.9975 [0.9956, 1.0002] |
| postcss | 0.9854 [0.9824, 0.9946] | 0.9920 [0.9832, 1.0054] |
| source-map | 1.0021 [0.9741, 1.0105] | 1.0019 [0.9742, 1.0096] |
| uglify-js | 1.0073 [0.9944, 1.0096] | 1.0099 [1.0005, 1.0128] |
| 기하평균 | 0.9929 [0.9843, 0.9958] | 0.9973 [0.9903, 1.0030] |

| 비용 | 후보/기본 |
|---|---:|
| Wasm 바이트 | 1.1663 [1.1655, 1.2316] |
| Cranelift | 1.0525 [0.9947, 1.0551] |
| Marked 캐시 없음 | 0.9893 [0.9745, 1.0008] |
| Marked 메모리 캐시 | 0.9751 [0.9392, 1.0510] |

51개 비교의 시작 부하 평균은 5.77~10.87이었다. 시작 직전 12 이상인 경우 120초 뒤 다시 확인했다. 실행 중 부하가 상승한 결과도 포함했다. 세 차례 모두 babylon과 WT 기하평균이 개선됐다. 스위트별 중앙값도 모두 통과했으나 RayTrace는 한 번 1.0210, acorn은 한 번 1.0359로 개별 기준을 넘었다. 두 입력 모두 나머지 두 번은 기준 이하였다. Cranelift와 크기 증가율은 세 번 모두 한도 이하였다. M7 이전의 정책 모드 시간비는 이 비교에 섞지 않았다.


## M5a — MIR O0와 Tier 1 비교

`a7308d0`에서 출발해 `535d47a`(mir-v12)와 비교했다. 수치는 **O0 시간 / baseline 시간**으로 작을수록 빠르다. 기본 컴파일러와 baseline의 캐시 버전은 그대로다.

### 실행 시간

`TestMIRMeasure`와 같은 입력, 같은 `mirAB`로 speculation을 끄고 두 런타임을 워밍업한 뒤 매 라운드 실행 순서를 바꿨다. 각 칸은 라운드별 비율의 중앙값과 [최소, 최대]다. 스위트 전체는 워크로드별 중앙값의 기하평균이며 범위는 같은 순번 라운드의 기하평균을 사용했다. 공유 머신에서 부하가 크게 변해 5회 측정 뒤 실행만 31회씩 다시 비교했다. 5회 측정 후 숫자 배열 읽기와 length 별칭 관련 안전 조건을 추가했다.

| 워크로드 | 변경 전 5회 | 변경 후 5회 | 변경 전 31회 | 변경 후 31회 |
|---|---:|---:|---:|---:|
| Richards | 0.945 [0.916, 0.987] | 0.934 [0.910, 0.949] | 0.904 [0.626, 1.275] | 0.950 [0.895, 1.128] |
| DeltaBlue | 0.998 [0.922, 1.017] | 1.006 [0.993, 1.101] | 0.997 [0.498, 1.562] | 0.963 [0.561, 1.708] |
| Crypto | 6.402 [4.262, 6.567] | 0.894 [0.860, 0.934] | 6.369 [1.698, 15.523] | 0.939 [0.318, 1.243] |
| RayTrace | 0.919 [0.897, 0.953] | 0.894 [0.472, 1.113] | 0.922 [0.711, 1.247] | 0.904 [0.654, 1.180] |
| EarleyBoyer | 1.004 [0.972, 1.136] | 0.960 [0.783, 1.013] | 0.962 [0.433, 4.276] | 1.007 [0.780, 3.863] |
| RegExp | 0.961 [0.849, 1.015] | 1.035 [0.942, 1.074] | 0.962 [0.859, 1.057] | 1.003 [0.120, 4.871] |
| Splay | 1.123 [1.019, 1.169] | 1.224 [0.993, 1.369] | 0.990 [0.789, 1.141] | 1.043 [0.199, 1.866] |
| NavierStokes | 1.020 [1.018, 1.027] | 1.022 [1.011, 1.035] | 1.011 [0.258, 1.047] | 1.021 [0.668, 12.769] |
| Octane 8개 | 1.254 [1.168, 1.265] | 0.991 [0.877, 1.023] | 1.220 [1.013, 1.433] | 0.978 [0.745, 1.652] |
| Web Tooling 8개 | 0.990 [0.978, 1.032] | 0.973 [0.881, 1.063] | 0.970 [0.818, 1.186] | 0.953 [0.790, 1.307] |

- Splay는 31회에도 1.043으로 1.03을 넘었다. 별도로 501회씩 다섯 번 반복한 중앙값은 변경 전 1.005 [0.991, 1.016], 변경 후 1.000 [0.996, 1.017]이었다. 이 범위는 다섯 묶음의 중앙값 사이의 범위다. 개별 라운드는 변경 후 0.008~217.187까지 흔들렸다.
- `DisableSpeculate`를 켜도 자동 Tier 2는 동작한다. NavierStokes는 변경 후 표본의 약 97%가 Tier 2였다. 나머지 15개 워크로드는 speculation을 끈 프로파일에 Tier 2 표본이 없었다.
- **Tier 2까지 제거한 별도 실험**에서 양쪽의 `prepareBaselineTier2` 호출을 생략하고 NavierStokes만 101회 비교하면 5.109 [0.174, 33.098] → 5.295 [1.181, 21.099]였다. 이 조건에서는 Tier 1 동등성에 미달한다. O0 표본의 82%가 `lin_solve`에 몰렸다. 캡처한 `width`와의 비교 때문에 루프를 버전으로 나누지 못하며, 저장 인덱스와 루프 카운터도 다르다. 두 조건을 완화해 안쪽 루프를 버전으로 나눠 본 실험만으로는 격차를 해소하지 못했다.

### 변경 근거

- Crypto의 O0 표본 중 82.4%가 `am3`였다. 산술과 배열 접근을 특수화해도 약 3.6배 느렸다. 함수별로 적용 범위를 바꿔 보니 `bnpCopyTo`가 빈 배열에 뒤에서부터 쓰면서 후속 루프가 빠른 배열 경로를 쓰지 못했다. 역순 채우기의 범위 검사와 배열 확장을 적용하자 격차가 사라졌다.
- O0는 값이 1,000개 이하이고 역방향 간선이 있는 함수에서 O2의 표현 선택, 루프 버전 분리, 불변식 이동, 범위 검사를 재사용한다. 진입 검사 실패 시 일반 루프로 간다. 반복 중 검사 실패 시 **현재 반복 시작 시점의 phi 값**으로 일반 루프에 진입한다. 쓰기 전에 모든 검사가 끝나는 루프만 허용한다. 전환 시 인터럽트 검사를 한 번 더 할 수 있다. 피드백과 인터프리터 deopt는 쓰지 않는다.
- 숫자 원소 읽기도 범위 검사 뒤에 둔다. 배열을 읽으면서 같은 배열을 역순으로 채우거나, 다른 이름으로 같은 배열의 길이를 읽을 수 있으면 미리 확장하지 않는다.
- 직접 호출이 빌려 쓰는 프레임 인자의 참조 증가는 인자를 소비하는 느린 경로까지 미룬다. 예외 정리 코드는 공용 해제 헬퍼를 쓴다.
- 변경 전 acorn과 uglify-js의 Go 컴파일을 14회 반복한 CPU 프로파일에서 MIR 3.38초 중 빌드 26%, 최적화 11%, RC 삽입 18%, 소유권 검증 14%, 코드 생성 31%였다. 소유권 검증은 이미 테스트·디버그 전용이었다. 최적화 0.38초 중 0.28초를 쓰던 `DropStateValues`를 없애고 O0에서는 처음부터 상태 슬롯에 SSA 값을 기록하지 않는다. 상수 풀도 사용하는 위치에서 읽어 Marked의 큰 초기화 함수가 쓰는 Wasm 로컬을 419개에서 69개로 줄였다.

### 컴파일과 시작 시간

- 16개 워크로드의 Go 컴파일 시간 기하평균은 1.697 → 1.453이었다. Web Tooling 8개에 대해 워크로드별 중앙값을 합하면 Go 1.743 → 1.724, Cranelift 0.544 → 0.502, 합계 0.670 → 0.596, Wasm 크기 0.517 → 0.483이었다.
- Web Tooling 원본 번들 18개의 컴파일 시간을 라운드마다 합산했다. 최종 Go + Cranelift 비율은 0.569, 0.577, 0.652로 중앙값 0.577이다. Go만 보면 1.450, 1.489, 1.952다. 안전 조건을 추가하기 전 세 라운드에서도 합계는 0.630 [0.628, 0.658]이었다.
- `BenchmarkColdStart/Marked`는 각 모드에서 5회 실행한 결과를 한 라운드로 삼아 순서를 바꾸며 5라운드 측정했다. 캐시 없이 1.197 [1.082, 1.261] → 0.816 [0.671, 1.491], 메모리 캐시는 0.985 [0.841, 1.084] → 1.021 [0.879, 1.103]이었다. 중앙값은 1.1 이내이나 단일 라운드의 변동이 크다.

### 남은 범위

16개 실행 워크로드에서 O0가 제안받은 함수는 모두 컴파일했다. QuickJS 테스트, testdata, Octane, Web Tooling 18개를 합친 코퍼스에서는 80,904개 중 80,818개 함수, 명령어 3,843,387개 중 3,801,835개를 처리했다. baseline으로 돌아간 86개 함수(41,552개 명령어)는 CFG 84개, 크기 제한 2개다.

baseline의 사전 선별 없이 빌더에 직접 넣으면 80,991개 중 173개 함수를 거절했다. CFG 84개, 함수 종류 37개, 크기 제한 5개, 미지원 opcode 47개다. 함수마다 처음 만난 미지원 opcode 기준으로 `with_get_var` 24개, `eval` 11개, `using_check` 11개, `with_make_ref` 1개다. 전체 opcode 지원과 기본값 전환은 남아 있다.

### 재현

QuickJS 서브모듈과 `benchmarks/webtooling/dist` 번들 18개를 준비한 뒤 저장소 루트에서 실행한다. 31회 비교도 같은 테스트에서 라운드 수를 바꿔 실행할 수 있다.

```sh
QNGG_MIR_NO_VERIFY=1 QNGG_MIR_MEASURE=1 QNGG_MIR_MEASURE_ROUNDS=5 go test ./aot -run 'TestMIRMeasure$' -v -timeout 0
QNGG_MIR_NO_VERIFY=1 QNGG_MIR_MEASURE=1 go test ./aot -run 'TestMIRMeasureWTCompile$' -v -timeout 0
(cd benchmarks && QNGG_AOT_MIR=o0 go test -run '^$' -bench '^BenchmarkColdStart$/^Marked$/^qngg-aot(-memcache)?$' -benchtime 5x)
```

시작 시간은 `QNGG_AOT_MIR=off`와 `o0`를 번갈아 실행한다.


## M5c — 자동 Tier 2 없이 NavierStokes 실행

`002870e`에 측정 스위치만 추가한 `ab64f32`와 O0 루프를 바꾼 `a875a80`을 비교했다. 수치는 **O0 시간 / Tier 1 시간**이다. 양쪽에서 speculation과 자동 Tier 2를 끄고 한 번씩 워밍업한 뒤 실행 순서를 매 라운드 바꿨다. NavierStokes 101라운드 중앙값 [최소, 최대]는 **5.192 [2.573, 6.163] → 0.913 [0.241, 2.300]**이다. 같은 조건에서 변경 후 101라운드를 한 번 더 측정한 값은 0.910 [0.473, 24.912]다. 공유 머신에서 라운드별 편차가 컸다. 매번 양쪽의 Tier 2 설치 함수 수가 0인지 검사한다. 15번째 프레임의 체크섬 검사도 통과했다.

### 안쪽 루프 비교

- 변경 전 O0 표본의 84.1%가 `lin_solve`였다. Tier 1은 배열 저장소를 루프 밖에서 읽고 숫자를 Wasm `f64`로 계산했다. O0는 두 안쪽 루프 모두 캡처한 `width`와의 비교에서 버전 분리를 거절했다. 저장 인덱스 `currentRow`와 마지막에 증가시키는 카운터 `i`도 달랐다.
- 빠른 버전에서 클로저 읽기를 옮기고 독립적인 인덱스 증가를 허용하자 주 계산 루프의 진입 검사 16개가 모두 통과했다. 인덱스 범위와 증가 시 오버플로 검사까지 루프 밖으로 옮겼지만 시간비는 약 4.8이었다. `OpNumArith`가 연산마다 피연산자 태그를 검사하고 결과를 다시 JSValue로 만들었다.
- O0는 숫자로 확인한 값의 계산과 비교, 다음 반복에 넘기는 `lastX`를 `f64`로 유지한다. 배열에 쓰거나 일반 버전으로 넘어갈 때 NaN을 정규화해 박싱한다. 숫자 배열임을 확인하고 별칭을 통한 쓰기까지 모두 숫자일 때는 덮어쓸 원소를 읽고 해제할 필요가 없다. 생성된 Wasm에서 주 계산 루프의 빠른 경로는 원소 4개를 읽고 하나를 쓴다. 남은 `call` 한 곳은 인터럽트 검사다.
- `advect`에서 좌표를 실수와 비교하거나 `x | 0`에 쓸 때 입력까지 정수로 추측하면 진입 검사가 실패했다. 본문의 비교와 double 입력이 있는 phi에서 정수 추측의 전파를 제한했다. `project`의 두 안쪽 루프는 모두 저장 전에 검사를 마친다. 두 번째 루프의 복합 대입은 배열과 정수 키를 확인한 뒤 키 변환을 생략한다. 앞선 쓰기와 뒤의 읽기가 같은 배열일 수 있으면 진입할 때 서로 다른 배열인지 확인한다. `set_bnd`처럼 같은 배열임이 분명하면 일반 루프를 유지한다. 이 함수의 Wasm 본문은 변경 전과 같았다.
- 반복 중 검사에 실패하면 현재 반복을 시작할 때의 값으로 컴파일된 일반 루프를 실행한다. 일반 루프는 클로저를 다시 읽으므로 getter가 바꾼 값도 관찰한다. 인터프리터 deopt는 없다. `TestMIRO0LoopFallback`과 `TestMIRO0GridLoops`가 두 번째 저장의 범위 실패, 별칭, 캡처 변경, NaN·−0, 예외와 배열 내용까지 인터프리터와 비교한다.

#### 표본 분포

자동 Tier 2와 speculation을 모두 끄고 런타임별로 1초씩 표본을 수집했다. Tier 1은 같은 프로파일 코드를 baseline에 적용한 별도 실행이다. 비율의 분모는 해당 실행의 전체 표본 수다. 예를 들어 `advect`의 표본 비중은 커졌지만 전체 프레임 실행 시간비는 약 6분의 1로 줄었다.

| 함수 | Tier 1 | O0 변경 전 | O0 변경 후 |
|---|---:|---:|---:|
| lin_solve | 68.4% | 82.8% | 70.1% |
| advect | 8.4% | 7.5% | 15.4% |
| project | 12.4% | 5.6% | 5.9% |
| set_bnd | 5.1% | 0.7% | 4.2% |

변경 전 O0 열은 작은 비중의 함수까지 기록하기 위해 표본 출력 기준을 4%에서 0.2%로 낮춘 별도 실행이다.

### 기본 측정

자동 Tier 2를 허용하고 speculation은 끈 `TestMIRMeasure`의 31라운드 측정이다. 각 워크로드는 라운드별 시간비의 중앙값 [최소, 최대]를 썼다. 스위트는 M5a와 같이 워크로드별 중앙값의 기하평균과 같은 순번 라운드끼리 구한 기하평균의 범위다. 표의 집계는 테스트가 소수점 셋째 자리까지 출력한 라운드별 비율을 사용했다.

| 워크로드 | 변경 전 | 변경 후 |
|---|---:|---:|
| Richards | 0.944 [0.845, 1.047] | 1.008 [0.762, 1.400] |
| DeltaBlue | 1.020 [0.888, 1.282] | 0.985 [0.087, 4.669] |
| Crypto | 0.891 [0.250, 1.004] | 0.905 [0.589, 14.772] |
| RayTrace | 0.919 [0.851, 1.041] | 0.901 [0.747, 1.410] |
| EarleyBoyer | 1.009 [0.811, 1.824] | 0.988 [0.514, 1.716] |
| RegExp | 0.964 [0.632, 1.482] | 1.000 [0.427, 4.826] |
| Splay | 1.060 [0.986, 1.242] | 1.006 [0.672, 1.344] |
| NavierStokes | 1.020 [0.408, 4.505] | 1.002 [0.263, 6.652] |
| **Octane 8개** | **0.977 [0.740, 1.067]** | **0.973 [0.672, 1.411]** |
| acorn | 0.927 [0.621, 1.633] | 0.937 [0.577, 1.582] |
| babylon | 0.932 [0.419, 1.886] | 0.931 [0.584, 2.512] |
| esprima | 0.958 [0.474, 1.462] | 0.969 [0.434, 1.871] |
| espree | 0.987 [0.709, 1.264] | 0.925 [0.558, 1.308] |
| source-map | 0.990 [0.612, 1.947] | 0.982 [0.646, 1.326] |
| chai | 1.048 [0.774, 2.506] | 1.056 [0.710, 1.746] |
| postcss | 0.971 [0.820, 1.498] | 1.010 [0.512, 1.810] |
| uglify-js | 0.992 [0.653, 1.381] | 0.994 [0.775, 1.141] |
| **Web Tooling 8개** | **0.975 [0.792, 1.192]** | **0.975 [0.799, 1.159]** |

공유 머신의 부하가 바뀌어 프로파일과 컴파일 시간 측정을 생략하고 같은 `mirAB`로 Octane 실행만 101라운드씩 다시 비교했다. 기하평균은 0.970 [0.590, 1.433] → 0.961 [0.646, 1.368]이었다. `mirSize`에서 생성한 O0 Wasm의 SHA-256은 Richards, DeltaBlue, RayTrace, RegExp, chai에서 변경 전후가 같았다.

31라운드에서 중앙값이 오른 postcss와 chai는 실행만 103라운드씩 재측정했다. postcss는 0.984 [0.870, 1.052] → 0.979 [0.648, 1.751]이었다. chai는 1.030 [0.659, 1.538] → 1.043 [0.634, 1.721]로 여전히 Tier 1보다 느리다. 두 스위트 전체의 기하평균은 유지됐다.

### 재현

저장소 루트에서 실행한다. 두 번째 명령은 자동 Tier 2를 허용하는 기존 측정이며 Web Tooling 번들이 필요하다.

```sh
QNGG_MIR_NO_VERIFY=1 QNGG_MIR_MEASURE=1 QNGG_MIR_MEASURE_NO_TIER2=1 QNGG_MIR_MEASURE_ONLY=NavierStokes QNGG_MIR_MEASURE_ROUNDS=101 go test ./aot -run 'TestMIRMeasure$' -count=1 -v -timeout 0
QNGG_MIR_NO_VERIFY=1 QNGG_MIR_MEASURE=1 QNGG_MIR_MEASURE_ROUNDS=31 go test ./aot -run 'TestMIRMeasure$' -count=1 -v -timeout 0
```


## M5d 기본 컴파일러 전환 측정

`e6cb07f`에서 출발해 O0와 O2 정책 모드를 함께 켰다. 아래 수치는 **기본값 시간 / 기존 baseline 시간**의 중앙값 [최소, 최대]다. 작을수록 빠르다. 각 라운드에 두 모드를 번갈아 먼저 실행했다. 묶음별로 같은 순번 라운드의 시간비를 기하평균한 뒤 중앙값과 범위를 구했다. 각 워크로드의 중앙값을 먼저 구해 기하평균하면 Octane 0.994, Web Tooling 0.966다.

Apple M5 Ultra 공유 머신(darwin/arm64)에서 테스트와 다른 작업이 겹쳤다. 시작 시간과 Tier 2를 측정하면서 기록한 1분 부하는 21.6~76.5였다. 범위는 신뢰 구간이 아니며 작은 차이의 방향은 재현되지 않을 수 있다.

### 실행 시간

`TestMIRDefaultMeasure`에서 양쪽 모두 speculation과 자동 Tier 2를 허용했다. 각 런타임을 마지막 재컴파일 뒤 1초까지(최대 20초) 워밍업하고 같은 횟수로 반복했다. 한 쌍의 한쪽이 약 150 ms가 되게 반복 횟수를 정했다. Web Tooling은 M5a·M5c와 같은 8개다.

| 입력 | 31라운드 |
|---|---:|
| richards | 1.006 [0.518, 2.413] |
| deltablue | 1.037 [0.826, 1.288] |
| crypto | 0.982 [0.830, 1.398] |
| raytrace | 0.967 [0.794, 1.116] |
| earley-boyer | 0.959 [0.849, 1.150] |
| regexp | 0.961 [0.823, 1.057] |
| splay | 1.054 [0.868, 1.399] |
| navier-stokes | 0.990 [0.662, 1.503] |
| wt/acorn | 0.953 [0.402, 1.080] |
| wt/babylon | 0.944 [0.750, 1.206] |
| wt/esprima | 0.952 [0.780, 1.220] |
| wt/espree | 0.942 [0.776, 1.130] |
| wt/source-map | 0.985 [0.816, 1.171] |
| wt/chai | 1.002 [0.951, 1.095] |
| wt/postcss | 0.937 [0.416, 5.133] |
| wt/uglify-js | 1.017 [0.379, 1.732] |
| Octane | 0.994 [0.890, 1.082] |
| Web Tooling | 0.968 [0.817, 1.277] |

처음에 1.03을 넘은 두 입력은 새 프로세스에서 101라운드씩 재측정했다. 위 표와 기하평균에는 첫 측정치를 그대로 썼다.

| 입력 | 101라운드 |
|---|---:|
| deltablue | 1.018 [0.591, 2.033] |
| splay | 1.011 [0.687, 2.326] |

### 컴파일과 시작 시간

`TestMIRMeasureWTCompile`에서 Web Tooling 원본 번들 18개를 대상으로 각 번들마다 컴파일 순서를 바꾸고 라운드별로 시간을 합산했다. 양쪽 모두 IC 기록과 speculation 예산을 켰다. 이미 디코딩한 바이트코드에서 Tier 1 모듈을 생성하고 Cranelift로 컴파일하기까지의 시간이며, 실행 중 재컴파일은 제외한다. 7라운드 Go + Cranelift 시간비는 **0.691 [0.618, 0.763]**다. Go 단계만 보면 2.257 [2.203, 2.303]로 느려졌지만 Cranelift에서 줄어든 시간이 더 컸다. 합계의 라운드별 값은 0.618, 0.763, 0.727, 0.639, 0.640, 0.693, 0.691다.

`BenchmarkColdStart/Marked`는 한 모드당 새 런타임으로 10회 실행했다. 메모리 캐시에서는 매번 적중 여부를 검사했다.

| 입력 | 15라운드 |
|---|---:|
| ColdStart/Marked/qngg-aot | 0.919 [0.770, 2.182] |
| ColdStart/Marked/qngg-aot-memcache | 0.938 [0.704, 1.394] |

### Tier 2

`BenchmarkCompute`와 `BenchmarkSIMDTypedArray`는 `qngg-aot` 변형, `BenchmarkSIMDKernels`는 공유 메모리와 직접 호출을 모두 실행했다. 세 벤치마크는 명시적 Tier 2 API를 사용하므로 자동 승격 여부는 별도로 `TestTier2Auto*`와 Octane NavierStokes로 확인했다.

| 입력 | 15라운드 |
|---|---:|
| Compute/Factorial/qngg-aot | 0.997 [0.862, 4.045] |
| Compute/Sieve100k/qngg-aot | 0.996 [0.687, 3.196] |
| Compute/Fib30/qngg-aot | 1.001 [0.316, 1.419] |
| Compute/FloatMath100k/qngg-aot | 1.127 [0.791, 1.363] |
| Compute/Trig100k/qngg-aot | 0.982 [0.865, 1.414] |
| SIMDTypedArray/F64Saxpy16k/qngg-aot | 0.937 [0.872, 1.658] |
| SIMDTypedArray/F32Add16k/qngg-aot | 0.982 [0.385, 2.370] |
| SIMDTypedArray/I32Add16k/qngg-aot | 0.997 [0.842, 1.719] |
| SIMDTypedArray/I32Sum16k/qngg-aot | 1.011 [0.711, 1.385] |
| SIMDKernels/SharedMemory/F64_SAXPY | 1.030 [0.680, 1.725] |
| SIMDKernels/SharedMemory/F64_Add | 0.983 [0.790, 2.423] |
| SIMDKernels/SharedMemory/F64_Scale | 0.968 [0.697, 1.082] |
| SIMDKernels/DirectAOT/f32_add | 0.936 [0.620, 1.300] |
| SIMDKernels/DirectAOT/f32_saxpy | 0.969 [0.636, 1.056] |
| SIMDKernels/DirectAOT/i32_add | 0.903 [0.667, 1.261] |
| SIMDKernels/DirectAOT/i32_sum | 0.987 [0.442, 1.422] |
| SIMDKernels/DirectAOT/i32_imul_dot | 0.993 [0.673, 1.377] |
| SIMDKernels/DirectAOT/u8_xor | 0.962 [0.339, 1.333] |
| Compute | 0.998 [0.855, 1.818] |
| SIMDTypedArray | 0.991 [0.818, 1.350] |
| SIMDKernels | 1.007 [0.657, 1.228] |

첫 측정에서 가장 느려진 FloatMath100k는 `-bench '^BenchmarkCompute$/^FloatMath100k$/^qngg-aot$' -benchtime 1s`로 31쌍을 더 측정했다. 1.002 [0.797, 1.352]로 차이가 재현되지 않았다.

### 재현

QuickJS 서브모듈과 Web Tooling 번들 18개를 준비한다. 아래 실행 시간 비교와 컴파일 비교는 각각 새 프로세스로 실행한다.

```sh
unset QNGG_AOT_MIR QNGG_MIR_O2_ALL
export QNGG_MIR_NO_VERIFY=1 QNGG_MIR_DEFAULT_MEASURE=1
go test ./aot -run '^TestMIRDefaultMeasure$' -count=1 -v -timeout 0
QNGG_MIR_MEASURE_ONLY=deltablue,splay QNGG_MIR_MEASURE_ROUNDS=101 go test ./aot -run '^TestMIRDefaultMeasure$' -count=1 -v -timeout 0
QNGG_MIR_MEASURE=1 QNGG_MIR_MEASURE_ROUNDS=7 go test ./aot -run '^TestMIRMeasureWTCompile$' -count=1 -v -timeout 0
```

다음 세 명령을 한 묶음으로 기본값과 `QNGG_AOT_MIR=off`에서 15쌍 실행하고 매 라운드 순서를 바꾼다.

```sh
(cd benchmarks && go test -run '^$' -bench '^BenchmarkColdStart$/^Marked$/^qngg-aot(-memcache)?$' -benchtime 10x)
(cd benchmarks && go test -run '^$' -bench '^Benchmark(Compute|SIMDTypedArray)$/.*/^qngg-aot$' -benchtime 350ms)
go test ./aot -run '^$' -bench '^BenchmarkSIMDKernels$' -benchtime 350ms
```


## M5e — MIR O0의 Go 컴파일 시간

`9b1e8a6`과 `5c61c3d`를 별도 worktree에서 비교했다. 두 빌드 모두 O0와 O2 정책 모드를 기본으로 쓴다. 아래에서 legacy는 각 빌드의 기존 Tier 1 컴파일러다. 시간비는 작을수록 빠르다. 변경 후 프로파일과 WT18 첫 두 쌍은 병렬 작업의 함수명 처리와 RC 맵 할당을 최종 정리하기 전 수치다. 최종 코드로 측정한 마지막 세 쌍만 보면 Go 시간비 중앙값은 2.344 → 0.676이다.

### 측정 결과

Apple M5 Ultra 공유 머신(darwin/arm64, Go 1.27.4, GOMAXPROCS 30)에서 변경 전과 후를 번갈아 먼저 실행했다. WT18은 M5d와 같이 IC와 speculation 예산을 켜고 디코딩한 바이트코드부터 측정했다. 라운드마다 새 프로세스에서 18개 번들의 시간을 합했다. 각 worktree 안에서는 한 라운드씩 실행해 legacy가 먼저였다. 아래는 다섯 쌍의 중앙값 [최소, 최대]다. 비율은 라운드 안에서 구한 뒤 중앙값을 냈다.

| WT18 | 변경 전 | 변경 후 |
|---|---:|---:|
| O0 Go (초) | 8.008 [6.591, 8.896] | 2.603 [2.272, 2.992] |
| legacy Go (초) | 3.592 [3.018, 3.653] | 3.601 [3.361, 3.854] |
| O0 / legacy Go | 2.229 [2.184, 2.476] | **0.723 [0.675, 0.776]** |
| O0 Cranelift (초) | 25.388 [18.277, 26.825] | 27.740 [23.971, 29.527] |
| O0 Go + Cranelift (초) | 33.396 [24.868, 35.721] | 30.399 [26.401, 32.130] |
| legacy Go + Cranelift (초) | 51.648 [35.520, 52.139] | 50.648 [48.725, 59.419] |
| O0 / legacy 합계 | 0.692 [0.646, 0.712] | **0.545 [0.512, 0.629]** |

컴파일 시간은 벽시계 기준이다. Go 단계에서 목표인 1.2배 이하를 달성했지만 단일 코어에서 같은 개선을 기대할 수는 없다. WT18 측정 전후의 1분 부하는 3.46~90.81이었다. 처음 세 쌍에서 O0 합계는 29.744 → 31.481초, legacy 합계는 41.771 → 57.230초로 늘어 두 쌍을 더 측정했다. Cranelift에 넣은 Wasm은 같고, 공유 머신에서 다른 테스트도 돌았으므로 작은 차이는 재현되지 않을 수 있다.

별도 `TestMIRMeasure`는 speculation을 끄고 각 입력에서 두 컴파일러의 순서를 바꿔 가며 5회씩 컴파일했다. 각 컴파일러의 중앙값으로 구한 Go 시간비의 기하평균은 Octane 8개 1.460 → 0.721, WT 8개 1.455 → 0.366, 전체 16개 **1.457 → 0.514**였다. 이 16개는 드라이버가 붙은 실행용 입력이라 위의 원본 번들 집계와 다르다.

각 WT18 실행 직후에 캐시 없이 측정한 `BenchmarkColdStart/Marked/qngg-aot`(5회씩 5쌍)는 1,008 [666, 1,061] → 959 [790, 1,401] ms였다. 두 측정 사이에 WT18 전체 컴파일이 들어가므로 시작 시간만 별도로 연달아 측정했다. 5회씩 7쌍을 새 프로세스에서 실행하고 쌍마다 순서를 바꿨다. 중앙값은 **873 [744, 1,108] → 819 [671, 909] ms**, 쌍별 변경 후/전 시간비는 **0.862 [0.718, 1.078]**이었다. 이때 1분 부하는 59.13~72.52였다.

### 어디에 시간이 들었나

`BenchmarkMIRO0Compile`은 디코딩한 파일에서 Wasm 모듈을 만드는 구간만 잰다. 원본 Web Tooling 18개(WT18)는 1회, Octane 9개(base.js 포함)는 80회 반복했다. 두 묶음을 별도 프로세스에서 측정했다. 아래는 변경 전 pprof의 누적 CPU 표본(초)과 할당량 추정치(MiB)다. 최적화 아래 네 행은 파이프라인의 세부 항목이다. 타입 추론은 루프 처리 뒤 다시 실행하는 경우도 합쳤다.

| 단계 | WT18 CPU | WT18 할당 | Octane CPU | Octane 할당 |
|---|---:|---:|---:|---:|
| build.Build | 1.24 | 2,777 | 1.44 | 3,419 |
| 최적화 Pipeline.Run | 0.41 | 583 | 0.50 | 887 |
| 　DCE | 0.03 | 46 | 0.04 | 49 |
| 　InferTypes | 0.03 | 35 | 0.04 | 39 |
| 　Loops | 0.30 | 441 | 0.39 | 709 |
| 　loop-GVN | 0.05 | 52 | 0.03 | 81 |
| rc.Insert | 1.23 | 2,552 | 1.15 | 2,423 |
| codegen.Compile | 1.80 | 4,343 | 2.28 | 4,152 |
| wasmmod.Module.Encode | 0.08 | 3,114 | 0.13 | 3,066 |

- WT18의 MIR 함수 컴파일 4.71초 중 코드 생성이 38%, 빌드와 RC가 각각 26%, 최적화가 9%였다. `newGen` 0.86초(그중 `buildExits` 0.28초), `emit` 0.93초, RC의 `inserter.run` 0.76초, `buildCFG` 0.29초였다. Octane에서는 차례로 1.11초(0.52초), 1.15초, 0.68초, 0.21초였다.
- WT18과 Octane의 `runtime.mallocgc`는 1.39초와 1.20초, `growslice`는 0.80초와 0.84초였다. 둘은 서로 겹친다. 코퍼스 로딩까지 포함한 전체 CPU 표본에서 `runtime.gcDrain`의 비중은 각각 4.5% → 2.9%, 4.3% → 3.1%였다. 프로파일의 누적 CPU 시간은 병렬화 뒤의 경과 시간과 다르다.
- 할당량은 벤치마크 반복 1회 기준 WT18 **14.17 → 10.75 GB**(1억 220만 → 9,393만 건), Octane **183.37 → 141.09 MB**(107.3만 → 99.4만 건)였다. WT18에서 코드 생성은 3,282 MiB, 모듈 인코딩은 1,168 MiB, RC는 2,189 MiB로 줄었다. 할당량은 실행 중 할당한 바이트의 합이다.
- 기본 빌드에서는 `mir.Verify`와 `rc.VerifyOwnership`을 호출하지 않는다. `QNGG_MIR_VERIFY=all`로 켤 수 있다. aot 테스트는 기본적으로 소유권을 검사하므로 시간 측정에서만 `QNGG_MIR_NO_VERIFY=1`로 껐다. 입력 검사와 RC 전제 조건 검사는 유지했다.

### 변경

1. 함수가 64개 이상이면 최대 8개 작업자(`GOMAXPROCS` 이하)가 각자 모듈에 O0 본문을 만든다. 명령어가 2,048개를 넘거나 인자·지역 변수·스택 슬롯의 합이 512를 넘는 함수는 동시 메모리 사용을 줄이기 위해 직렬로 처리한다. 테스트 추적과 deopt stress도 직렬이다. 가져올 런타임 함수와 고정 헬퍼는 ID 순으로 인덱스가 정해지므로 작업자별 사용 목록을 합칠 수 있다. baseline 대체와 최종 export 이름 부여는 원래의 순회 순서를 지킨다.
2. RC 삽입 계획과 예외 출구 번호를 블록·값 ID로 찾는다. RC가 추가하는 명령어는 뒤에 붙으므로 기존 명령어 목록은 길이만 보존한다. 재개도 소유권 검증도 없는 O0에서는 deopt용 참조 목록과 단순 RC 방식의 비교용 집계를 생략한다. 예외 해제 목록은 그대로 만든다.
3. 예외 출구와 그곳에서 읽는 값을 한 번에 모아 로컬 할당과 해제 코드 생성에 쓴다. RC의 생존 분석은 소유자를 추적하고, 코드 생성은 RC가 바꾼 그래프에 예외 해제 피연산자를 포함하므로 두 분석은 별도로 유지했다. WT18에서 지배자 계산은 0.12초였다. 그래프가 바뀌는 패스 사이에 지배자 트리를 캐시하지 않았다.
4. DCE는 블록을 제자리에서 압축한다. 패스별 시간 기록은 요청할 때만, O0 함수별 통계는 테스트에서만 수집한다. Wasm 본문과 코드 섹션의 초기 용량을 추정하고 로컬 선언과 본문을 목적 버퍼에 이어 쓴다. 공용 인코더 변경은 legacy에도 적용했다.

### O2와 출력 검증

`TestMIRO2PolicyCost`에서 RayTrace와 WT 8개를 세 쌍 교차 실행했다. 테스트 종료 시 `MIR O2`가 보고한 단계별 Go 시간의 합을 성공한 O2 컴파일 수로 나눴다. 변경 전 419~431개, 변경 후 416~430개였다. 실행 중 배치 구성이 달라지고 fast ABI 진입점의 생성 시간도 분자에 들어간다. 거절한 함수의 준비 비용이나 설치 비용을 포함한 배치 전체 시간과는 다르다.

| O2 함수당 µs | 변경 전 중앙값 [최소, 최대] | 변경 후 중앙값 [최소, 최대] |
|---|---:|---:|
| 빌드 | 57.4 [49.1, 58.6] | 60.6 [55.3, 73.5] |
| 패스 | 173.8 [150.6, 182.7] | 173.3 [170.4, 176.6] |
| 코드 생성 | 130.2 [110.7, 132.9] | 124.0 [117.3, 128.0] |
| 합계 | 361.4 [310.5, 374.1] | 361.2 [353.7, 364.2] |

O2에서도 패스별 타이머와 예외 출구 중복 순회를 없앴다. 준비 단계에서 이미 만든 그래프와 RC 결과를 배치 코드 생성에 재사용한다. fast ABI 진입점에는 별도 로컬 배치가 필요하고 가드는 deopt 상태를 써야 하므로 O0의 상태 생략은 적용하지 않았다. 정책과 배치 처리는 바꾸지 않았다.

`mirtest.LoadCorpus`의 60개 파일은 IC·배열 빠른 경로와 speculation을 켜고, `mirMeasureWorkloads`의 16개는 `mirSize`와 같이 speculation을 끄고 컴파일했다. 두 worktree의 임시 테스트에서 `baseline.Compile`의 O0 출력 `out.Wasm`을 파일마다 SHA-256으로 비교해 **76개 모두 일치**했다. 코퍼스 순서와 측정 순서로 `HASH <파일명 또는 measure/워크로드명> <소문자 해시>\n`을 이어 붙인 SHA-256은 `3db775defa52d3772f194d6ead0580a646cdb956c10e8b523aac61c574a7fe74`다. `mir-v18`과 `baseline-v2.17`의 지문 테스트가 통과했다.

`QNGG_MIR_VERIFY=all` 코퍼스 검사에서 Tier 1이 처리한 80,819개 함수·3,815,641개 명령어 전부를 O0로 컴파일했다. 두 경로가 모두 거절한 Wasm 크기 초과 함수가 하나 있었다. `TestMIRO0Parallel`은 선별 제외·baseline 대체·헬퍼가 섞인 모듈을 직렬과 병렬로 컴파일해 Wasm과 메타데이터를 대조한다. 레이스 검사로 3회 통과했다. 기본 전체 테스트와 off·o0·o2·o2 ALL·기본값 ALL의 aot 테스트를 통과했다. 전체 테스트를 반복하는 동안 한 번은 부하가 높은 상태에서 `TestInterrupt/EachCallHasItsOwnContext`가 200 ms를 넘겼다. 같은 코드로 단독 3회와 전체 재실행을 통과했다.

### 재현

QuickJS 서브모듈과 `benchmarks/webtooling/dist`의 번들 18개를 준비한다. 변경 전 프로파일에는 새 벤치마크만 옮기고 `enableMIRO0(&abi, &opt)` 대신 `opt.Alt = mirAlt(&abi, opt)`를 쓴다.

```sh
unset QNGG_AOT_MIR QNGG_MIR_O2_ALL QNGG_MIR_VERIFY
export QNGG_MIR_NO_VERIFY=1
go test ./aot -run '^$' -bench 'BenchmarkMIRO0Compile/webtooling' -benchtime 1x -cpuprofile wt.cpu -memprofile wt.mem
go test ./aot -run '^$' -bench 'BenchmarkMIRO0Compile/octane' -benchtime 80x -cpuprofile oct.cpu -memprofile oct.mem
go tool pprof -top -cum wt.cpu
go tool pprof -top -cum -alloc_space wt.mem
QNGG_MIR_MEASURE=1 QNGG_MIR_DEFAULT_MEASURE=1 QNGG_MIR_MEASURE_ROUNDS=1 go test ./aot -run '^TestMIRMeasureWTCompile$' -v -count=1 -timeout 0
QNGG_MIR_MEASURE=1 QNGG_MIR_MEASURE_ROUNDS=5 go test ./aot -run '^TestMIRMeasure$' -v -count=1 -timeout 0
QNGG_MIR_POLICY_AB='' QNGG_MIR_O2_MEASURE=1 go test ./aot -run '^TestMIRO2PolicyCost$' -v -count=1 -timeout 0
(cd benchmarks && go test -run '^$' -bench '^BenchmarkColdStart$/^Marked$/^qngg-aot$' -benchtime 5x)
unset QNGG_MIR_NO_VERIFY
QNGG_MIR_VERIFY=all go test ./aot -run '^TestMIRO0Corpus$' -count=1 -v -timeout 0
go test -race ./aot -run '^TestMIRO0Parallel$' -count=3
```


## M6 — 자동 Tier 2의 배열 커널

### 승격 시점과 적용 범위

- `EvalBaseline`은 스크립트를 설치할 때 `prepareBaselineTier2`를 호출한다. 단순 매개변수의 일반 함수 중 루프가 있거나 FastMath를 켰을 때 대상 수학 연산이 있는 함수를 고른다. 캡처 쓰기는 제외한다. `unit`이 정적 호출과 캡처를 포함해 타입을 추론한다. 루프가 없는 정적 형제 함수도 호출 대상으로 컴파일할 수 있다.
- 숫자 배열 표시와 대체 슬롯이 있는 ABI에서는 Tier 1 위에 가드를 설치한다. plain Array는 원소가 모두 숫자이고 길이와 실제 원소 수가 일치해야 한다. 호출 트리의 모든 접근이 진입 검사로 증명돼야 하며 실패하면 쓰기 전에 Tier 1으로 간다. Float64Array는 버퍼 분리·크기 변경 가능성 등을 검사하고 기존 범위 초과 규칙을 유지한다. 쓰기 뒤 재시작할 수 있는 함수와 배열을 할당하는 함수는 공유 메모리에서 제외한다.
- `WithAOT`의 지연 승격은 호출 횟수 임계치에서 아직 슬롯이 없는 함수의 바이트코드를 처리한다. 이때는 Float64Array 경로만 쓰며 실패하면 인터프리터가 맡는다. 배열 인자와 캡처를 함께 쓰려면 파일에 Float64Array 참조가 있어야 한다.
- 기본값과 `o0`에서는 두 진입점 모두 MIR 커널을 쓴다. IC 기반 O2 정책과 독립적이며 speculation을 꺼도 동작한다. `WithLegacyBaseline`·`off`·`o2` 단독은 기존 IR 특수화와 루프 분석을 쓴다. 이미 특수화한 plain Array의 범위 증명만 같은 MIR 분석기를 공유한다. 공개 API와 배열 인자가 없는 숫자 함수의 본체는 기존 IR 경로에 남는다.

### 커널과 검증

- `TestTier2AutoTypedArraySIMDAndUnroll`은 SAXPY·덧셈과 합계·내적을 길이 131에서 검사한다. SIMD 뒤 남은 원소와 순서가 중요한 축약 연산을 포함한다. 겹치는 뷰와 분리된 버퍼는 `TestTier2AutoGuardMissAndAliasingFallback`이 다룬다. `TestTier2KernelTransitions`는 같은 함수에 배열 두 종류, 구멍, 예외를 던지는 getter, 크기가 바뀐 버퍼를 번갈아 넘긴다. NaN·−0과 쓰기 결과, 실제 진입 3회와 거절 4회를 검사한다.
- `TestArrayVersions`는 두 MIR 뷰, 자연 루프와 원소 접근, 데이터에 의존하는 인덱스의 증명 실패를 확인한다. `TestTier2CompilerVersionMatchesCodegenFingerprint`는 두 경로의 전체 공유 모듈 출력과 기존 SHA-256을 비교한다.
- Octane NavierStokes의 측정용 스크립트(`mirMeasureWorkloads`)에 대해 `bf05ebf`와 M6의 공유 모듈을 비교했다. 익명 함수와 `addFields`는 기본 인덱스, `set_bnd`·`lin_solve`·`lin_solve2`·`advect`·`project`는 plain 전용 인덱스로 내보냈다. 격자 너비·높이 캡처, 중첩 루프의 행 인덱스, 좌표 제한 뒤 `| 0`, 정적 호출을 포함한다. 양쪽 모두 내보낸 가드는 `g0 g1 g9 g10 g11 g12 g13`, Wasm SHA-256은 `779e381d2e3a114f534198fe8c066bbdad55ee5ffe7e4ea9883bba5a66d0b166`이다.
- Compute(팩토리얼·체·피보나치·실수·삼각함수), SIMDTypedArray(내부 할당 F64·F32·I32), SIMDKernels(공유 F64와 직접 호출 F32·I32·U8)는 공개 API로 실행한다. 자동 경로는 NavierStokes와 별도로 `BenchmarkTier2AutoSIMD`의 두 진입점에서 확인했다.

### 측정 방법

Apple M5 Ultra, darwin/arm64. 별도 worktree의 `bf05ebf`와 M6에서 각 모듈을 `go test -c`로 빌드하고 해당 패키지 디렉터리에서 실행했다. 라운드마다 먼저 실행할 브랜치를 바꿨다. 아래는 같은 옵션의 `go test` 명령이다.

```sh
(cd benchmarks && go test -run '^$' -bench '^(BenchmarkCompute|BenchmarkSIMDTypedArray)$' -benchtime=500ms -count=1)
(cd benchmarks && go test -run '^$' -bench '^BenchmarkOctane$/NavierStokes/qngg-aot$' -benchtime=2s)
go test -run '^$' -bench '^BenchmarkSIMDKernels' ./aot
```

개발 중 5라운드 예비 측정에서는 1분 부하가 7.03~92.25였고 Compute 1.066, SIMDTypedArray 1.006, SIMDKernels 1.052, NavierStokes 1.104였다. 동일한 Wasm을 실행한 NavierStokes에서도 0.831~1.444로 흔들렸다. 최종 커밋에서는 각 그룹 직후 상대 브랜치의 같은 그룹을 실행했다. M5d처럼 Compute와 SIMDTypedArray는 `qngg-aot`만 측정하고 SIMDKernels는 공유·직접 호출을 모두 포함했다.

```sh
(cd benchmarks && go test -run '^$' -bench '^(BenchmarkCompute|BenchmarkSIMDTypedArray)$//^qngg-aot$' -benchtime=500ms)
go test -run '^$' -bench '^BenchmarkSIMDKernels' -benchtime=500ms ./aot
(cd benchmarks && go test -run '^$' -bench '^BenchmarkOctane$/NavierStokes/qngg-aot$' -benchtime=2s)
go test -run '^$' -bench '^BenchmarkTier2AutoSIMD$/AutoTier2' -benchtime=500ms ./aot
```

### 최종 측정

`0f3792f`와 `bf05ebf`를 9라운드 교차 측정했다. 1분 부하는 7.15~140.75였다. 각 칸은 중앙값 [최소, 최대]다. 첫 다섯 행은 라운드마다 하위 입력의 실행 시간 기하평균을 구했다. 게이트는 같은 라운드의 M6 시간을 main 시간으로 나눈 비율의 중앙값으로 판정했다. 네 항목 모두 1.020 이내다. 자동 SIMD는 추가 확인용이다.

| 항목 | main (µs) | M6 (µs) | M6 / main |
|---|---:|---:|---:|
| Compute | 819.507 [806.895, 1713.155] | 830.507 [802.687, 1307.164] | 0.994 [0.763, 1.020] |
| SIMDTypedArray | 226.174 [222.701, 373.139] | 223.343 [219.512, 271.342] | 0.982 [0.727, 1.007] |
| SIMDKernels | 122.314 [117.685, 154.820] | 122.372 [117.725, 202.928] | 1.007 [0.975, 1.311] |
| NavierStokes | 2558.273 [2515.779, 6022.327] | 2558.896 [2508.695, 4621.268] | 0.997 [0.767, 1.026] |
| Tier2AutoSIMD | 203.367 [195.603, 305.409] | 205.976 [196.798, 297.619] | 0.998 [0.974, 1.080] |
| Compute/Factorial/qngg-aot | 1425.851 [1404.101, 1941.511] | 1426.260 [1401.522, 2235.979] | 1.003 [0.904, 1.152] |
| Compute/Sieve100k/qngg-aot | 246.861 [238.957, 418.974] | 243.781 [236.558, 515.667] | 1.000 [0.928, 1.231] |
| Compute/Fib30/qngg-aot | 3832.585 [3764.636, 7019.948] | 3821.391 [3769.051, 5492.473] | 1.001 [0.782, 1.126] |
| Compute/FloatMath100k/qngg-aot | 66.413 [64.468, 186.175] | 67.952 [64.184, 94.130] | 1.002 [0.493, 1.154] |
| Compute/Trig100k/qngg-aot | 4263.799 [4175.491, 13880.386] | 4535.203 [4129.059, 6567.008] | 0.984 [0.473, 1.084] |
| SIMDTypedArray/F64Saxpy16k/qngg-aot | 284.473 [268.911, 493.174] | 286.336 [261.671, 373.758] | 0.967 [0.758, 1.041] |
| SIMDTypedArray/F32Add16k/qngg-aot | 110.390 [107.945, 266.598] | 109.254 [105.345, 160.334] | 0.984 [0.601, 1.086] |
| SIMDTypedArray/I32Add16k/qngg-aot | 400.720 [355.316, 630.013] | 396.479 [345.935, 417.833] | 0.988 [0.663, 1.054] |
| SIMDTypedArray/I32Sum16k/qngg-aot | 210.079 [183.802, 234.033] | 209.389 [194.057, 216.496] | 0.997 [0.925, 1.056] |
| SIMDKernels/SharedMemory/F64_SAXPY | 172.560 [168.101, 241.525] | 185.539 [168.795, 233.546] | 0.999 [0.884, 1.255] |
| SIMDKernels/SharedMemory/F64_Add | 213.353 [208.276, 299.737] | 223.739 [208.576, 301.723] | 1.001 [0.861, 1.319] |
| SIMDKernels/SharedMemory/F64_Scale | 147.953 [145.660, 221.515] | 148.108 [144.542, 178.552] | 1.001 [0.737, 1.086] |
| SIMDKernels/DirectAOT/f32_add | 110.761 [99.853, 137.929] | 106.294 [100.130, 132.744] | 1.003 [0.940, 1.107] |
| SIMDKernels/DirectAOT/f32_saxpy | 265.311 [254.582, 318.907] | 271.910 [253.811, 399.372] | 1.037 [0.959, 1.252] |
| SIMDKernels/DirectAOT/i32_add | 105.695 [99.671, 154.356] | 104.600 [99.773, 198.724] | 1.001 [0.908, 1.287] |
| SIMDKernels/DirectAOT/i32_sum | 129.204 [125.121, 137.460] | 127.960 [125.239, 319.111] | 1.002 [0.990, 2.321] |
| SIMDKernels/DirectAOT/i32_imul_dot | 130.791 [127.635, 150.365] | 132.646 [127.380, 348.207] | 1.012 [0.972, 2.556] |
| SIMDKernels/DirectAOT/u8_xor | 21.017 [20.616, 30.230] | 21.080 [20.492, 43.338] | 0.998 [0.779, 1.576] |
| Octane/NavierStokes/qngg-aot | 2558.273 [2515.779, 6022.327] | 2558.896 [2508.695, 4621.268] | 0.997 [0.767, 1.026] |
| Tier2AutoSIMD/EvalBaseline_AutoTier2/F64_SAXPY | 203.042 [198.364, 261.535] | 202.889 [198.599, 306.411] | 1.002 [0.985, 1.172] |
| Tier2AutoSIMD/EvalBaseline_AutoTier2/F64_Add | 211.824 [195.506, 307.107] | 214.207 [199.893, 318.942] | 1.004 [0.970, 1.255] |
| Tier2AutoSIMD/WithAOT_AutoTier2/F64_SAXPY | 204.077 [198.170, 436.230] | 203.325 [199.336, 243.451] | 1.004 [0.558, 1.028] |
| Tier2AutoSIMD/WithAOT_AutoTier2/F64_Add | 192.669 [189.356, 248.309] | 206.937 [188.783, 329.773] | 1.014 [0.937, 1.328] |

개별 입력 중 1.020을 넘은 공개 API의 `SIMDKernels/DirectAOT/f32_saxpy`는 같은 조건에서 해당 입력만 9쌍 더 측정했다. 부하 6.45~6.82에서 main 254.316 [253.405, 256.979] µs, M6 254.389 [253.159, 258.993] µs, 시간비 1.000 [0.989, 1.015]로 차이가 재현되지 않았다.

### 검증

`go build ./...`, `go vet ./...`, `golangci-lint run`(0건), `gofmt -l .`(출력 없음), `go test ./... -count=1`, `go test ./aot/ -count=1`(off·o0·o2·o2 ALL)을 통과했다. 전체 테스트에는 QuickJS 서브모듈과 `benchmarks/webtooling/dist` 번들을 준비했다. 번들이 없는 초기 실행에서는 `TestBuildCorpus`가 전체 함수 커버리지 하한에 미달했다.


## M7 dependency inventory at eacf0e0

A means shared with MIR, B means removable compiler code, C means a legacy
assertion or comparison. Mixed files need a split. The old directory totals
43,303 lines including tests.

### Inside aot/internal/baseline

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

### Consumers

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

#### Direct imports and symbols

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

#### Indirect users through API, selectors, feedback or tests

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

### M7 result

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

#### Wasm comparison against eacf0e0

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


## M7b — generic fast entries and the runtime module boundary

### Inventory at 83b538a

The starting point is 24,500 production lines and 1,540 test lines in
`aot/internal/rtmod` (physical lines including comments and blanks).
A is live infrastructure used by the manager or MIR. B is private to the
old generic emitter. C is test-only. An A/B file requires a split.

| File(s) | Class | Consumer and responsibility |
|---|---|---|
| abi.go | A | Tier 1 cache and binding validation use the manifest and stress hash. |
| compile.go | A/B | Tier 1 filtering, parallel workers, ordered assembly and output metadata. Only the generic body uses funcCompiler, local allocation, control flow and cleanup. |
| cfg.go | A/B | Both tiers use the prefilter. Site inspection, the inline planner and batch preparation need reachable instructions, stack depths, IC order, call pairing and reducibility. Emission needs the structural tree, literal slot map and stack pointer flags. |
| varref.go | A/B | The prefilter counts captured locals up to the spill threshold. The old emitter handles spill loads and stores. |
| verify.go, refcount.go | A/B | Inline eligibility and batch preparation check abstract bytecode ownership, including catch edges. The old emitter alone emits retain/release instructions. |
| speculate.go | A | The manager reads feedback from the IC layout and pairs lookups with calls. MIR uses the same site numbers. |
| inline.go, inline_sites.go | A | O2 admission and batch target collection use monomorphic, polymorphic and nested inline plans. |
| ctor_inline.go, escape.go | A | The manager and planner inspect constructor chains and templates, fresh objects and safe mutations. |
| intrinsics.go | A | The inline planner checks intrinsic arity, ABI support and lookup deferral. |
| speculate_batch.go | A/B | The sync and worker paths register members and companions, reserve indices, retry and assemble. The last pass calls the old emitter for unfilled entries. |
| alt_fast.go, batch_calls.go, epoch_cell.go | A | O2 direct calls use fast layouts, pins, helper dispatch, generation, epoch and live fast cells. |
| direct_abi.go | A/B | Batch planning needs eligibility, signature and the shared lazy frame helper. The generic prologue, body and epilogue belong to the old compiler. |
| call.go, emit.go | A/B | Batch helpers use direct call guards, frame setup, invocation and Wasm opcodes. The old emitter uses borrowed arguments, slow calls and its own module wrapper and opcode aliases. |
| array.go, ic.go | B | Generic element and property access lowering. |
| borrow.go, this_borrow.go | B | Generic expression and receiver borrowing. |
| typeinfo.go, typeops.go | B | Generic type flow, slot representation and coercions. |
| ops.go, ops_arith.go, ops_arith_unboxed.go | B | Generic instruction selection and arithmetic. |
| loopver.go, loopver_bce.go, loopver_emit.go, loopver_ops.go, loopver_range.go, loopver_unbox.go | B | Generic loop selection, range and bounds checks, unboxing and lowering. |
| direct_abi_test.go | C | Eligibility, parameter layout and packed and unpacked Wasm frame validation. |
| escape_test.go, intrinsics_test.go, poly_inline_test.go, speculate_test.go, verify_test.go | C | Constructor templates, intrinsic safety, polymorphism, lookup pairing and malformed CFG rejection. |
| typeinfo_test.go | C | Old local representation choices. |

### Candidate

A reserved helper can be a companion copy or a member whose speculative
fast entry declined. Both use the same O0 builder, passes and ownership
insertion as a Tier 1 export. The input uses the batch signature, borrowed
parameters, IC placement, lazy frame helper and stack reservation. It has
no feedback, recursive speculation, tier-up countdown, deopt stress guards
or fast-cell export. On rejection batch assembly drops the failed member
and rebuilds the indices. The code generator revision is `mir-v21`.
The ABI and module manifest remain `rtmod-v1`. The cache already keys on
both versions and stores only Tier 1 modules.

### Performance gate

On Ultra, the detached 83b538a worktree and the MIR companion prototype
ran alternately, main first, three times each. Both used the same copied
Web Tooling dist. The 1-minute loads at process start were 3.08, 2.71,
2.12, 1.49, 3.84 and 3.51. Each test binary was built with
`go test -c ./aot` and ran from its aot directory with
`QNGG_MIR_NO_VERIFY=1 QNGG_MIR_O2_MEASURE=1 QNGG_MIR_MEASURE_ROUNDS=7`
and `-test.run 'TestMIRO2Measure$' -test.v -test.timeout 0`.
The table gives median [min, max] of three fresh-load medians in ms.
The final two rows aggregate each process's 16 O2 compilation costs
before taking the median. Ratios divide candidate by main.

| Workload | 83b538a | MIR fast | Ratio |
|---|---:|---:|---:|
| richards | 0.3646 [0.3593, 0.3648] | 0.3624 [0.3620, 0.3669] | 0.9941 |
| deltablue | 0.7888 [0.7880, 0.7919] | 0.7987 [0.7975, 0.7996] | 1.0126 |
| crypto | 5.8952 [5.8706, 5.9908] | 5.5693 [5.5495, 5.5897] | 0.9447 |
| raytrace | 5.6755 [5.6677, 5.7396] | 5.7124 [5.6417, 5.7606] | 1.0065 |
| earley-boyer | 23.4625 [23.3782, 25.9969] | 23.5946 [23.2923, 23.6283] | 1.0056 |
| regexp | 14.1866 [14.1392, 14.2391] | 14.1357 [14.0746, 14.2160] | 0.9964 |
| splay | 0.6923 [0.6909, 0.6933] | 0.6867 [0.6855, 0.7021] | 0.9918 |
| navier-stokes | 2.4642 [2.4567, 2.4855] | 2.4839 [2.4742, 2.4857] | 1.0080 |
| acorn | 349.2378 [346.7621, 351.6800] | 348.8987 [340.3182, 350.2791] | 0.9990 |
| babylon | 229.6325 [224.0672, 230.5395] | 228.6590 [227.8539, 231.7015] | 0.9958 |
| esprima | 321.1739 [319.8056, 322.9466] | 324.6073 [320.8723, 325.4729] | 1.0107 |
| espree | 371.7051 [362.9105, 379.4602] | 375.8555 [373.4013, 381.2217] | 1.0112 |
| source-map | 200.9861 [200.5635, 202.8023] | 202.0225 [201.3659, 202.9673] | 1.0052 |
| chai | 135.6455 [135.3554, 136.3147] | 136.9677 [134.8273, 139.0352] | 1.0097 |
| postcss | 220.4876 [215.4046, 223.9087] | 216.9629 [216.7071, 219.8252] | 0.9840 |
| uglify-js | 309.3129 [307.8925, 317.7471] | 309.4048 [307.9630, 311.3073] | 1.0003 |
| Wasm bytes | 18934961 [18860377, 19345680] | 18760414 [18540853, 19253947] | 0.9908 |
| Cranelift | 2448.0512 [2444.4204, 2453.9283] | 2410.5813 [2384.2170, 2503.6393] | 0.9847 |

The WT geometric mean was 1.00194, within the 0.5% noise allowance.
The highest ratios were 1.0126 for Octane and 1.0112 for WT. No load
reported an IC site mismatch. Live O2 scheduling and feedback vary, so
changes in compilation cost include differences in batch membership.

#### Marked

`BenchmarkColdStart/Marked` used 10 iterations per process for each
of `qngg-aot` and `qngg-aot-memcache`. The first five alternating pairs
started with main. Cold time rose from roughly 530 to 575 ms on both
builds, one load apart, putting their medians at 536.604 and 573.471 ms.
Seven additional pairs started with the candidate. All 12 pairs are
included below. The highest 1-minute starting load was 5.78.

| ms/op | 83b538a | MIR fast | Ratio |
|---|---:|---:|---:|
| Cold | 572.859 [526.888, 578.495] | 573.598 [528.829, 579.907] | 1.0013 |
| Memcache | 11.161 [10.433, 11.457] | 11.195 [10.602, 11.363] | 1.0031 |

### Package boundary after cleanup

The timing gate ran before deleting the compiler. The remaining
`rtmod` files are abi.go, compile.go and prefilter.go. Both tiers share
the prefilter, compile options and output metadata. The O2 manager and
workers consume `mir/spec`, which owns the IC and inline analyses,
bytecode ownership checks, batch index allocation and guarded dispatch.
The two fast body generators share the conversion to codegen.FastEntry
in aot/mir_o2_fastabi.go. Only the speculative path installs recursive
call guards and resolves calls with feedback. No C or public API changed.

| Package (direct files only) | Production before | Production after | Tests before | Tests after |
|---|---:|---:|---:|---:|
| aot/internal/rtmod | 24,500 | 345 | 1,540 | 0 |
| aot/internal/mir/spec | 0 | 6,009 | 0 | 1,175 |
| aot | 18,123 | 18,148 | 40,144 | 40,226 |

Other packages have zero net change in line count. Together the two
internal packages shed 18,146 production lines. The old representation
tests went away with typeinfo.go. TestMIRGenericFast checks that a
declined entry leaves a valid private helper at arities 0 through 8
with and without ICs, including an unpacked frame case. Existing
companion, direct-call, recursion, exception, leak and deopt tests
continue to exercise execution.

### O0 byte identity

With the pinned QuickJS tests and copied dist in both worktrees, a
temporary test used mirDeoptMeasureLoad on mirMeasureWorkloads, then
mirtest.LoadCorpus. Each input ran through rtmod.Compile with
enableMIRO0, IC, arrays and tier-up enabled, QNGG_MIR_NO_VERIFY=1.
All 16 measurement modules (15,973 compiled functions) and 60 corpus
modules (80,903) had identical Wasm SHA-256 digests on 83b538a and the
split tree. The SHA-256 of the 76 newline-terminated records
`HASH <name> <compiled count> <lowercase hex digest>` was
`6e93f19e5b894eee2d1d7464325736dc94f41cca3f878e4e781e948dd2314e58`.

### Verification and open issue

Build, native and Windows vet, golangci-lint (zero issues), gofmt,
`go test ./... -count=1`, and a separate `go test ./aot/ -count=1`
passed. Staticcheck U1000 passed for rtmod and mir/spec with and without
tests, and for aot with tests. Running it across ./aot/... also reports
four unused test declarations present on 83b538a (countTerm in mir/opt,
wire.u32 and rawCapture in qjsbc, and unhexNum in unit).

Both `QNGG_MIR_VERIFY=all go test ./aot/... -run Corpus -count=1 -timeout 0`
and `go test ./aot -run DeoptStress -count=1 -timeout 0` passed.
Combining the full verifier with deopt stress in an additional run failed
TestMIRO2EscapeDeoptStress, TestMIRO2InlineDeoptStress and
TestMIRO2LoopsInlinedDeoptStress. Running those three alone with
`QNGG_MIR_VERIFY=all` reproduced the same failure on 83b538a and the
MIR companion prototype. The verifier reports `argc outside the entry block`
after the inline pass, so the expected speculative entries never run.
This remains an independent inliner issue.

The benchmarks module passed vet and the one-iteration smoke run
(`go test -run "^$" -bench . -benchtime=1x`, 167 benchmark rows).
