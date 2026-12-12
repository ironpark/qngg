# M6 — 자동 Tier 2의 배열 커널

## 승격 시점과 적용 범위

- `EvalBaseline`은 스크립트를 설치할 때 `prepareBaselineTier2`를 호출한다. 단순 매개변수의 일반 함수 중 루프가 있거나 FastMath를 켰을 때 대상 수학 연산이 있는 함수를 고른다. 캡처 쓰기는 제외한다. `unit`이 정적 호출과 캡처를 포함해 타입을 추론한다. 루프가 없는 정적 형제 함수도 호출 대상으로 컴파일할 수 있다.
- 숫자 배열 표시와 대체 슬롯이 있는 ABI에서는 Tier 1 위에 가드를 설치한다. plain Array는 원소가 모두 숫자이고 길이와 실제 원소 수가 일치해야 한다. 호출 트리의 모든 접근이 진입 검사로 증명돼야 하며 실패하면 쓰기 전에 Tier 1으로 간다. Float64Array는 버퍼 분리·크기 변경 가능성 등을 검사하고 기존 범위 초과 규칙을 유지한다. 쓰기 뒤 재시작할 수 있는 함수와 배열을 할당하는 함수는 공유 메모리에서 제외한다.
- `WithAOT`의 지연 승격은 호출 횟수 임계치에서 아직 슬롯이 없는 함수의 바이트코드를 처리한다. 이때는 Float64Array 경로만 쓰며 실패하면 인터프리터가 맡는다. 배열 인자와 캡처를 함께 쓰려면 파일에 Float64Array 참조가 있어야 한다.
- 기본값과 `o0`에서는 두 진입점 모두 MIR 커널을 쓴다. IC 기반 O2 정책과 독립적이며 speculation을 꺼도 동작한다. `WithLegacyBaseline`·`off`·`o2` 단독은 기존 IR 특수화와 루프 분석을 쓴다. 이미 특수화한 plain Array의 범위 증명만 같은 MIR 분석기를 공유한다. 공개 API와 배열 인자가 없는 숫자 함수의 본체는 기존 IR 경로에 남는다.

## 커널과 검증

- `TestTier2AutoTypedArraySIMDAndUnroll`은 SAXPY·덧셈과 합계·내적을 길이 131에서 검사한다. SIMD 뒤 남은 원소와 순서가 중요한 축약 연산을 포함한다. 겹치는 뷰와 분리된 버퍼는 `TestTier2AutoGuardMissAndAliasingFallback`이 다룬다. `TestTier2KernelTransitions`는 같은 함수에 배열 두 종류, 구멍, 예외를 던지는 getter, 크기가 바뀐 버퍼를 번갈아 넘긴다. NaN·−0과 쓰기 결과, 실제 진입 3회와 거절 4회를 검사한다.
- `TestArrayVersions`는 두 MIR 뷰, 자연 루프와 원소 접근, 데이터에 의존하는 인덱스의 증명 실패를 확인한다. `TestTier2CompilerVersionMatchesCodegenFingerprint`는 두 경로의 전체 공유 모듈 출력과 기존 SHA-256을 비교한다.
- Octane NavierStokes의 측정용 스크립트(`mirMeasureWorkloads`)에 대해 `bf05ebf`와 M6의 공유 모듈을 비교했다. 익명 함수와 `addFields`는 기본 인덱스, `set_bnd`·`lin_solve`·`lin_solve2`·`advect`·`project`는 plain 전용 인덱스로 내보냈다. 격자 너비·높이 캡처, 중첩 루프의 행 인덱스, 좌표 제한 뒤 `| 0`, 정적 호출을 포함한다. 양쪽 모두 내보낸 가드는 `g0 g1 g9 g10 g11 g12 g13`, Wasm SHA-256은 `779e381d2e3a114f534198fe8c066bbdad55ee5ffe7e4ea9883bba5a66d0b166`이다.
- Compute(팩토리얼·체·피보나치·실수·삼각함수), SIMDTypedArray(내부 할당 F64·F32·I32), SIMDKernels(공유 F64와 직접 호출 F32·I32·U8)는 공개 API로 실행한다. 자동 경로는 NavierStokes와 별도로 `BenchmarkTier2AutoSIMD`의 두 진입점에서 확인했다.

## 측정 방법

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

## 최종 측정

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

## 검증

`go build ./...`, `go vet ./...`, `golangci-lint run`(0건), `gofmt -l .`(출력 없음), `go test ./... -count=1`, `go test ./aot/ -count=1`(off·o0·o2·o2 ALL)을 통과했다. 전체 테스트에는 QuickJS 서브모듈과 `benchmarks/webtooling/dist` 번들을 준비했다. 번들이 없는 초기 실행에서는 `TestBuildCorpus`가 전체 함수 커버리지 하한에 미달했다.
