# M5d 기본 컴파일러 전환 측정

`e6cb07f`에서 출발해 O0와 O2 정책 모드를 함께 켰다. 아래 수치는 **기본값 시간 / 기존 baseline 시간**의 중앙값 [최소, 최대]다. 작을수록 빠르다. 각 라운드에 두 모드를 번갈아 먼저 실행했다. 묶음별로 같은 순번 라운드의 시간비를 기하평균한 뒤 중앙값과 범위를 구했다. 각 워크로드의 중앙값을 먼저 구해 기하평균하면 Octane 0.994, Web Tooling 0.966다.

Apple M5 Ultra 공유 머신(darwin/arm64)에서 테스트와 다른 작업이 겹쳤다. 시작 시간과 Tier 2를 측정하면서 기록한 1분 부하는 21.6~76.5였다. 범위는 신뢰 구간이 아니며 작은 차이의 방향은 재현되지 않을 수 있다.

## 실행 시간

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

## 컴파일과 시작 시간

`TestMIRMeasureWTCompile`에서 Web Tooling 원본 번들 18개를 대상으로 각 번들마다 컴파일 순서를 바꾸고 라운드별로 시간을 합산했다. 양쪽 모두 IC 기록과 speculation 예산을 켰다. 이미 디코딩한 바이트코드에서 Tier 1 모듈을 생성하고 Cranelift로 컴파일하기까지의 시간이며, 실행 중 재컴파일은 제외한다. 7라운드 Go + Cranelift 시간비는 **0.691 [0.618, 0.763]**다. Go 단계만 보면 2.257 [2.203, 2.303]로 느려졌지만 Cranelift에서 줄어든 시간이 더 컸다. 합계의 라운드별 값은 0.618, 0.763, 0.727, 0.639, 0.640, 0.693, 0.691다.

`BenchmarkColdStart/Marked`는 한 모드당 새 런타임으로 10회 실행했다. 메모리 캐시에서는 매번 적중 여부를 검사했다.

| 입력 | 15라운드 |
|---|---:|
| ColdStart/Marked/qngg-aot | 0.919 [0.770, 2.182] |
| ColdStart/Marked/qngg-aot-memcache | 0.938 [0.704, 1.394] |

## Tier 2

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

## 재현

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
