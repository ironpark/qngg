# MIR M0 측정 결과

`docs/mir-plan.md` §10 M0의 실험 결과를 모은다. 세부 자료:
- E2'/E3: `docs/research/mir-m0-e2.md` (병합됨, `0d36caf`)
- E5/E6: 측정 전용 브랜치 `worktree-agent-a14f59e89925c87c3`의 `benchmarks/m0/results/` (병합하지 않음). 요약은 아래.

## E2' — 인터프리터 재개 (go)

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

## E3 — 상태 크기와 코드 크기 (모든 경계에 사이트를 둔 상한값)

| 항목 | 값 |
|---|---|
| Tier 1 모듈 크기 증가 | Octane +253%, Web Tooling +303% |
| 사이트당 크기 | 검사 8.6 B, spill 178 B, 함수당 공용 exit 58 B |
| 사이트당 상태 수 | 0.98 (모든 경계가 사이트이면 pc 공유 효과가 거의 없음) |
| 사이트당 살아 있는 슬롯 | 평균 12.3 (p50 7, p90 18, p99 126) |
| 바이트코드 liveness 적용 시 | 평균 6.2 (p50 4, p90 10, p99 46) |

해석: 모든 경계에서 deopt하면 코드가 3~4배가 된다. O2는 guard가 있는 곳에만 사이트를 두므로 실제 증가분은 guard 밀도에 비례한다. liveness는 슬롯을 절반으로 줄이므로 필수다. 사이트당 spill 178 B가 지배적이라서, exit 인코딩(E7)이 코드 크기를 좌우한다.

## E5 — 예외 빈도 (Octane 600회, Web Tooling 100회 반복, 정상 상태 반복당)

- Octane 8개와 Web Tooling 대부분: throw 0.
- chai: 반복당 478회, 전부 Tier 1에서 catch. `assertThrows` 하나가 448회.
- prepack 9, prettier 5(인터프리터, 함수 테이블 상한 16384에 걸려 584개 함수가 미컴파일), babel 4.
- Tier 1.5 코드에서 잡힌 예외는 prepack의 finally-rethrow 3회뿐이다.
- **finally는 정상 경로에서 뜨겁다:** babel-minify 1.6만 회(Babel이 변환한 for-of), typescript 4천 회(`__generator`), prepack 2.5천 회.
- **결론:** O2는 catch 블록을 baseline/O0의 catch 실행 기록이 있을 때만 컴파일하고, 없으면 deopt로 처리한다. finally 본문은 항상 컴파일한다.

## E6 (빈도) — 정상 상태 guard 실패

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

## E1 — 성능 상한 (건전하지 않은 제거 knob, 같은 라운드 interleaved A/B 5회, A/A 대조 ±0.2%)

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

## E4 — 컴파일 시간 분해 (cold EvalBaseline, Cranelift 병렬)

| | Wasm | Go 코드 생성 | Cranelift(병렬 벽시계) | 미분류(파싱+top-level 실행 추정) |
|---|---|---|---|---|
| Web Tooling 18개 | 482 MB | 3.1 s (7%) | 29.3 s (70%) | 9.4 s (22%) |
| Octane 8개 | 8.1 MB | 0.08 s | 13.4 s (95%) | 0.6 s |

- Cranelift가 지배한다. Go 쪽 코드 생성은 작다. Web Tooling 직렬 Cranelift 합계는 234 s.
- 상한은 총량이 아니라 거대한 단일 함수다(RegExp 스위트 2 MB 모듈에 10.8 s).

## E6 (속도) — deopt 뒤 절벽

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

## E7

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
