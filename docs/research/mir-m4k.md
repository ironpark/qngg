# M4k — Tier 1.5 없는 O2-all

## 어떤 함수가 Tier 1.5로 갔나

`bf05ebf`에서 `QNGG_AOT_MIR=o2 QNGG_MIR_O2_ALL=1`로 `mirMeasureWorkloads`의 각 입력을 `o2MeasureLoad`로 한 번씩 워밍업했다. 동기 경로는 수익성 검사 뒤, 비동기 경로는 최종 배치의 `Items`에서 `Alt == false`인 항목을 세고 준비 단계에서 거절한 이유를 붙였다. 설치 전의 컴파일 기준이며 재컴파일도 별개로 센다. 작업 큐가 어떤 함수를 함께 묶느냐에 따라 목록이 달라진다.

[RayTrace 다섯 함수](mir-m4j.md)는 모두 `coversInlines`에서 탈락했다. 총 인라인 수가 더 많아도 Tier 1.5가 인라인할 최상위 호출 하나가 빠지면 거절했다. `TestMIRO2InlineGaps`로 본 원인은 다음과 같다.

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

## 변경

O2-all에서 인라인이 일부만 가능해도 다른 최적화 이득으로 admission을 결정한다. O2 준비가 실패하면 동기 경로와 비동기 배치에서 모두 기존 Tier 1 슬롯을 유지한다. 배치에서 Wasm 생성이 뒤늦게 실패해도 그 항목을 빼고 함수 인덱스를 다시 만든다. 무효화 후 포기한 함수는 완료 상태로 남긴다. 직접 호출용 보조 진입(companion)은 별도의 특수화 슬롯이 없으므로 피드백을 빼고 일반 fast ABI 본문을 쓴다. 바인딩마다 모드를 구분해 같은 런타임에서 legacy와 함께 사용할 수 있다.

## 컴파일 비용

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

## 실행 시간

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

## 판단

마지막 교차 측정은 전체 테스트가 끝난 뒤 진행했다. 시작·중간·종료 시 1분 부하는 13.2, 7.3, 6.6이었다. 라운드별 기하평균의 중앙값은 Octane 1.002, Web Tooling 1.013이고 워크로드별 중앙값의 기하평균도 각각 1.004, 1.011이었다. Octane에서 DeltaBlue와 Crypto가 개별 한도도 넘었다. 따라서 **기본값은 M5d 그대로 둔다**.

두 입력은 런타임을 새로 만들어 네 모드를 32라운드 교차 측정했다. 매번 실행 순서를 순환하고 네 라운드마다 방향을 뒤집었다. 마지막 열에서는 `QNGG_MIR_O2_ALL_INLINES=0`을 설정해 인라인 커버리지가 부족한 호출자를 O0에 남겼다. 아래 비율의 분모는 모두 `bf05ebf` 기본값이다.

| 입력 | 기존 ALL | M4k ALL | M4k 부분 인라인 거절 |
|---|---:|---:|---:|
| DeltaBlue | 0.998 [0.934–1.063] | 1.011 [0.887–1.152] | 1.012 [0.842–1.047] |
| Crypto | 1.053 [0.890–1.344] | 1.045 [0.878–1.278] | 1.061 [0.865–1.314] |

DeltaBlue의 초과 폭은 재현되지 않았다. Crypto는 기존 ALL에서도 느렸고 부분 인라인을 거절해도 회복되지 않았다. Crypto의 첫 로드에서는 `am3`(L499)와 `bnpMultiplyTo`(L806)가 재컴파일 1회 뒤, `bnpSquareTo`(L822)는 첫 무효화 때 포기됐다. 이 함수들의 재컴파일과 직접 호출 비용을 분리해서 볼 필요가 있다. Web Tooling은 esprima, babylon, chai에서 마지막 측정의 전 라운드가 느렸다.

## 재현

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
