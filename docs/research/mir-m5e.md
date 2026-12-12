# M5e — MIR O0의 Go 컴파일 시간

`9b1e8a6`과 `5c61c3d`를 별도 worktree에서 비교했다. 두 빌드 모두 O0와 O2 정책 모드를 기본으로 쓴다. 아래에서 legacy는 각 빌드의 기존 Tier 1 컴파일러다. 시간비는 작을수록 빠르다. 변경 후 프로파일과 WT18 첫 두 쌍은 병렬 작업의 함수명 처리와 RC 맵 할당을 최종 정리하기 전 수치다. 최종 코드로 측정한 마지막 세 쌍만 보면 Go 시간비 중앙값은 2.344 → 0.676이다.

## 측정 결과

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

## 어디에 시간이 들었나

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

## 변경

1. 함수가 64개 이상이면 최대 8개 작업자(`GOMAXPROCS` 이하)가 각자 모듈에 O0 본문을 만든다. 명령어가 2,048개를 넘거나 인자·지역 변수·스택 슬롯의 합이 512를 넘는 함수는 동시 메모리 사용을 줄이기 위해 직렬로 처리한다. 테스트 추적과 deopt stress도 직렬이다. 가져올 런타임 함수와 고정 헬퍼는 ID 순으로 인덱스가 정해지므로 작업자별 사용 목록을 합칠 수 있다. baseline 대체와 최종 export 이름 부여는 원래의 순회 순서를 지킨다.
2. RC 삽입 계획과 예외 출구 번호를 블록·값 ID로 찾는다. RC가 추가하는 명령어는 뒤에 붙으므로 기존 명령어 목록은 길이만 보존한다. 재개도 소유권 검증도 없는 O0에서는 deopt용 참조 목록과 단순 RC 방식의 비교용 집계를 생략한다. 예외 해제 목록은 그대로 만든다.
3. 예외 출구와 그곳에서 읽는 값을 한 번에 모아 로컬 할당과 해제 코드 생성에 쓴다. RC의 생존 분석은 소유자를 추적하고, 코드 생성은 RC가 바꾼 그래프에 예외 해제 피연산자를 포함하므로 두 분석은 별도로 유지했다. WT18에서 지배자 계산은 0.12초였다. 그래프가 바뀌는 패스 사이에 지배자 트리를 캐시하지 않았다.
4. DCE는 블록을 제자리에서 압축한다. 패스별 시간 기록은 요청할 때만, O0 함수별 통계는 테스트에서만 수집한다. Wasm 본문과 코드 섹션의 초기 용량을 추정하고 로컬 선언과 본문을 목적 버퍼에 이어 쓴다. 공용 인코더 변경은 legacy에도 적용했다.

## O2와 출력 검증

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

## 재현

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
