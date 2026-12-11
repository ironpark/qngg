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

## 남은 실험

E1(상한), E4(컴파일 시간 분해), E6(인터프리터 대 Tier 1 속도비), E7(exit 인코딩 비교). 벽시계 측정이므로 다른 작업 없이 하나씩 돌린다.
