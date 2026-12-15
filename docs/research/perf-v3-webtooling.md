# MIR 이후 Web Tooling 성능과 다음 실험

기준은 `80bb750`, darwin/arm64 Ultra, WT `4a12828c`다. [벤치마크 기준표](../../benchmarks/README.md)의 QuickJS 대비 1.53배, v8go와 약 13배 차이를 설명하기 위해 **AOT 쪽**을 측정했다. 아래 평균은 18개 로드별 비율의 산술평균이다.

- **O0 23.02%, O2 모듈 12.56%, 인터프리터 본체 추정 1.15%**. 15개 번들은 정적 누락이 없다. README에서 2배 이상 빨라진 Acorn·Espree·Esprima·Babylon은 O0+O2 자기 시간이 50–62%다. 1.15–1.18배인 Prettier·CoffeeScript는 9–14%다. O2 모듈에도 일반 사본과 호출 도우미가 있다. 단순히 더 많이 컴파일해도 C 경로는 남는다.
- C AOT 도우미와 속성 처리가 **23.91%**, GC·참조계수와 할당이 **15.39%**다. 생성 코드 안에서도 `$call*`이 **6.35%**다. 여러 로드에 공통인 기회는 속성 읽기와 호출 비용이다. 개별 로드에서는 CoffeeScript의 배열 복사와 Prettier의 정규식 재컴파일이 더 크다.
- 생성된 O0·O2 코드만 두 배 빨라지는 모델은 **1.22배**, 그 비용을 전부 없애도 **1.55배**다. 반대로 GC·할당·정규식·문자열·JSON만 고정하면 평균 고정비 26.13%로 **3.83배**가 상한이다. Prettier는 2.00배, Babylon은 6.94배다. 모두 `1/(1−절감률)`로 계산한 가정이며 실제로는 할당과 C 호출 자체를 줄일 수 있다. 이 상한의 기준은 현재 AOT다. 인터프리터와 V8을 함께 샘플링하지 않아 1.53배 차이의 항목별 기여도까지 역산할 수 없다.

## 1. 실행 중 자기 시간 (%)

macOS `sample`에서 Wasm 프레임이 있는 활성 표본 N개 중 최하위 프레임의 비율이다. I와 D의 합은 호출·인터프리터 혼합 구간이다. H는 C `qjs_*` 도우미, P는 속성·shape, G는 GC·참조계수, A는 할당기, R은 정규식 C+JIT, S는 문자열·atom과 `js_string_*`, B는 그 외 내장·C 호출·클로저, J는 JSON이다. 기타에는 호스트(평균 2.37%)·libc·나머지 런타임이 들어간다. 별도 수치 Tier 2와 shared의 자기 표본은 0이다. **마지막 두 열은 합계에서 제외**한다. 백그라운드 Wasm 컴파일(C)은 전체 비유휴 스레드 표본 기준이며 F는 G+A+R+S+J다.

| 로드 | N | O0 | O2 | I≈ | D≈ | H | P | G | A | R | S | B | J | 기타 | C | F |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| acorn | 2865 | 25.1 | 25.0 | 0.0 | 3.5 | 12.5 | 7.5 | 5.5 | 7.8 | 4.0 | 3.4 | 2.3 | 0.0 | 3.5 | 0.2 | 20.7 |
| babel-minify | 2784 | 33.5 | 5.7 | 0.0 | 4.1 | 15.9 | 11.7 | 5.7 | 7.4 | 0.1 | 7.1 | 4.6 | 0.0 | 4.1 | 5.2 | 20.3 |
| babel | 2901 | 23.7 | 26.6 | 0.0 | 5.5 | 11.3 | 10.1 | 3.5 | 3.6 | 0.7 | 9.1 | 3.2 | 0.0 | 2.7 | 2.5 | 16.9 |
| babylon | 2906 | 28.3 | 33.4 | 0.0 | 1.6 | 11.9 | 5.7 | 2.6 | 6.7 | 0.7 | 4.5 | 2.1 | 0.0 | 2.5 | 5.5 | 14.4 |
| buble | 2864 | 22.7 | 4.5 | 0.0 | 3.2 | 23.5 | 11.5 | 12.7 | 6.6 | 2.7 | 6.2 | 2.7 | 0.0 | 3.7 | 0.7 | 28.2 |
| chai | 2907 | 5.7 | 17.8 | 0.0 | 8.5 | 7.3 | 11.0 | 12.4 | 8.7 | 1.2 | 12.8 | 7.3 | 0.1 | 7.3 | 0.4 | 35.2 |
| coffeescript | 2840 | 7.0 | 2.1 | 0.0 | 2.5 | 6.4 | 50.3 | 5.1 | 6.2 | 1.3 | 9.1 | 4.6 | 0.0 | 5.4 | 4.3 | 21.7 |
| espree | 2892 | 21.2 | 30.9 | 0.0 | 2.2 | 12.3 | 7.3 | 5.7 | 8.6 | 4.0 | 2.1 | 2.2 | 0.0 | 3.4 | 0.5 | 20.5 |
| esprima | 2848 | 22.1 | 30.7 | 0.0 | 1.5 | 9.4 | 8.7 | 5.0 | 9.4 | 0.3 | 7.2 | 1.3 | 0.0 | 4.4 | 6.9 | 21.9 |
| jshint | 2843 | 23.3 | 4.0 | 0.0 | 5.6 | 10.4 | 12.1 | 7.7 | 8.3 | 1.7 | 12.8 | 5.8 | 0.0 | 8.4 | 1.7 | 30.5 |
| lebab | 2859 | 27.0 | 5.4 | 0.0 | 4.9 | 9.0 | 18.7 | 6.6 | 8.6 | 0.2 | 8.6 | 6.2 | 0.0 | 4.7 | 6.5 | 24.1 |
| postcss | 2874 | 25.5 | 2.9 | 0.1 | 4.1 | 14.7 | 11.7 | 9.1 | 9.3 | 1.8 | 10.4 | 4.9 | 0.0 | 5.4 | 1.4 | 30.6 |
| prepack | 2842 | 28.3 | 11.6 | 0.0 | 2.9 | 14.4 | 10.9 | 9.6 | 5.9 | 0.1 | 7.9 | 3.9 | 0.0 | 4.6 | 2.8 | 23.5 |
| prettier | 2900 | 14.1 | 0.0 | 15.2 | 3.5 | 4.6 | 3.8 | 3.1 | 13.8 | 27.8 | 5.4 | 4.4 | 0.0 | 4.4 | 0.0 | 50.0 |
| source-map | 2983 | 21.8 | 9.9 | 0.0 | 5.8 | 7.9 | 13.6 | 5.3 | 8.5 | 4.0 | 10.5 | 5.8 | 0.3 | 6.6 | 0.0 | 28.6 |
| terser | 2813 | 22.6 | 6.3 | 3.1 | 3.8 | 10.3 | 8.1 | 13.2 | 7.9 | 3.7 | 8.5 | 5.4 | 0.1 | 6.8 | 1.9 | 33.5 |
| typescript | 2776 | 45.4 | 6.2 | 0.0 | 3.0 | 14.5 | 5.5 | 8.7 | 5.8 | 0.1 | 3.1 | 3.8 | 0.0 | 3.9 | 0.9 | 17.8 |
| uglify-js | 2966 | 17.0 | 3.1 | 2.3 | 3.5 | 15.2 | 10.7 | 13.9 | 8.3 | 2.1 | 7.5 | 4.8 | 0.1 | 11.7 | 1.1 | 31.9 |
| mean | - | 23.02 | 12.56 | 1.15 | 3.87 | 11.75 | 12.16 | 7.53 | 7.86 | 3.14 | 7.56 | 4.18 | 0.04 | 5.19 | 2.36 | 26.13 |

**I의 오차**. `JS_CallInternal`은 컴파일된 함수도 호출한다. 이 빌드에서 qjs의 함수 284(34 imports + symbol 250, 크기 0xcce0)의 leaf PC를 시작 주소 기준 256바이트 단위로 나눴다. 호출 진입·반환 표본이 몰린 0–8, 204번 구간과 다른 호출 래퍼를 D로, 9–203을 인터프리터 본체 I로 추정했다. Prettier에서 슬롯을 늘리면 이 구간은 441/2900에서 0/2964로 사라진다. 명령별 경계를 검증한 값은 아니다. I+D(평균 5.02%)가 보수적인 본체 상한이고, 표본 0도 실행 0을 보장하지 않는다. 내부에서 부른 C 함수는 각 C 열에 남는다. 미컴파일과 deopt 재개는 같은 루프를 쓰므로 아래 별도 카운터로 구분했다.

## 2. 컴파일과 탈최적화

각 열은 독립 실행이다. 정적은 `CompiledFunctions/SkippedFunctions`, 설치는 벤치마크와 같은 1회 워밍업 직후 → 두 번째 호출 직후 누적 `SpeculatedFunctions`, 작업은 **두 번째 호출 중** 완료된 투기 모듈 수/Cranelift 누적 ms다. 프로필은 native 측정 종료 시 누적 설치다. 재설치가 포함되고 비동기 순서가 달라 열 사이 차이는 증분이 아니다.

별도 로드에서 새 모듈 없이 1초(최대 20초)까지 돌렸다. 무효/재/한도는 O2 invalidation/recompile/capped, deopt는 그때까지의 사이트 합과 이후 3회 증가분, 추가는 그 3회 동안 완료된 모듈 수다.

| 로드 | 정적 | 설치 | 작업 수/ms | 프로필 | 무효/재/한도 | deopt +3회 | 추가 |
|---|---:|---:|---:|---:|---:|---:|---:|
| acorn | 1592/0 | 71 → 92 | 16/109.6 | 125 | 39/35/4 | 341 +0 | 0 |
| babel-minify | 6437/0 | 17 → 40 | 8/60.7 | 197 | 31/31/0 | 336 +0 | 0 |
| babel | 6903/0 | 119 → 134 | 8/72.9 | 178 | 64/59/5 | 634 +0 | 1 |
| babylon | 1794/0 | 83 → 120 | 5/72.4 | 117 | 29/27/2 | 247 +0 | 0 |
| buble | 2269/0 | 13 → 65 | 8/53.4 | 121 | 55/49/5 | 1155 +141 | 0 |
| chai | 949/0 | 3 → 6 | 3/5.8 | 11 | 2/2/0 | 24 +0 | 0 |
| coffeescript | 2044/2 | 18 → 37 | 10/88.4 | 130 | 37/28/9 | 400 +9 | 2 |
| espree | 1596/0 | 93 → 109 | 4/14.9 | 133 | 13/12/1 | 112 +0 | 0 |
| esprima | 1646/0 | 58 → 65 | 4/53.7 | 79 | 7/7/0 | 98 +0 | 4 |
| jshint | 2420/0 | 24 → 29 | 5/29.3 | 40 | 10/7/3 | 80 +0 | 0 |
| lebab | 4746/0 | 25 → 66 | 8/37.6 | 234 | 13/12/1 | 160 +24 | 4 |
| postcss | 3657/0 | 39 → 43 | 4/30.1 | 71 | 15/15/0 | 623 +168 | 0 |
| prepack | 7886/0 | 24 → 53 | 6/99.5 | 211 | 46/44/2 | 488 +1 | 3 |
| prettier | 16384/584 | 0 → 0 | 0/0.0 | 0 | 0/0/0 | 0 +0 | 0 |
| source-map | 1339/0 | 22 → 23 | 0/0.0 | 22 | 5/4/1 | 42 +0 | 0 |
| terser | 2539/0 | 21 → 27 | 3/21.9 | 56 | 11/9/2 | 88 +0 | 0 |
| typescript | 12747/1 | 30 → 30 | 1/198.8 | 145 | 25/18/7 | 224 +0 | 0 |
| uglify-js | 2363/0 | 36 → 52 | 10/93.1 | 68 | 27/23/4 | 232 +0 | 2 |

- 79,311개 바인딩, 587개 누락. **Prettier**는 16,384슬롯을 소진해 뒤쪽 580개(`run`, `createHash`, `tearDown` 등)가 빠지고 `startSpeculate`도 즉시 끝난다. 나머지는 #4113·#4911(88,166·39,416 명령 > 32,768), #12893(2,360 locals × 최소 8,768 exit blocks), #14153(`with_get_var` PC 12)이다. **CoffeeScript**는 #30(`with_get_var` PC 63), #144(38,404 명령), **TypeScript**는 #12378(`with_get_var` PC 12)이다. 번호는 익명 함수 preorder다. generator/async, eval, try/finally 명목의 정적 거절은 0이다.
- 동적 코드는 이 분모 밖이다. Terser와 Uglify-JS 모두 L15766·15856에서 `new Function`으로 predicate와 생성자를 만든다. 정적 누락과 3회 추가 deopt가 모두 0이어도 I가 3.1·2.3%인 유력한 경로다. PC로 개별 생성 함수까지 식별할 수는 없다.
- O2는 512명령·96 IC(비동기 직접 대상 128 IC) 제한 후 수익성을 검사한다. 단순 속성 가드만으로는 보통 O0 IC보다 이득이 작다. 전체 테스트 종료 카운터에서 최초 수익성 거절 2,935건, 직접 대상으로 재채택 442건, mapped arguments 빌드 거절 22건이다. 인라인 차단은 throw 가능 callmethod 2,489, loadclosure 1,724, getfield IC 1,194, try 종결 6건이다. 재시도 포함 이벤트이며 함수 수와 다르다.
- 기본 재컴파일 상한은 3회이며 크기·불안정성으로 일찍 포기할 수도 있다. 독립 4회 추적에서 PostCSS `prefixed` L38141 PC30은 +224, Bublé `appendRight` L10723 PC56은 +184다. CoffeeScript L1319·9372는 +8·2, TypeScript `checkTruncationLength` +8이다. Lebab은 이 추적에서 재현되지 않았다. `qjs_rt_deopt_resume` 자체의 자기 표본은 0이고 재개 이후 비용은 다른 열에 있다.
- 16/18에서 두 번째 호출 중 컴파일이 끝났다. 작업자 시간이 호출 이전부터 누적될 수 있다(TypeScript 198.8ms). 벽시계에 더할 수 없다. C 열은 Go 측 MIR 준비를 모두 포착하지 않는다. [coldstart](../../benchmarks/coldstart_test.go)의 Marked 무캐시 545ms는 별도 기동 지표다. WT는 번들 평가와 초기 O0 빌드를 제외하므로 이 표로 기동 개선을 예측하지 않는다.

## 3. 생성 코드가 지불하는 비용과 v2 재검토

전체 N 대비 자기 시간 %다. `$`는 Wasm `$call*`, call은 C `qjs_rt_call*`(생성자 포함)·tail_call·apply, Cfn은 `js_call_c*`다. 읽기는 get(`qjs_rt_get_field_ic`)+`qjs_get_ic_fill`+`JS_GetPropertyInternal`, 쓰기·shape는 put(`qjs_rt_put_field_ic`)+`add_shape_property`+`qjs_lookup_cached_shape_id`다. get·put은 각각 왼쪽 열에 포함된다. shape 조회는 읽기에도 쓰이고 내장 함수도 속성 API를 부른다. 이 수치는 IC 실패율이 아니다.

| 로드 | N | `$` | call | Cfn | 읽기 | get | 쓰기·shape | put | instanceof | literal | closure | 내장 일부 |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| acorn | 2865 | 6.1 | 3.0 | 1.6 | 1.8 | 0.5 | 7.3 | 3.0 | 0.0 | 0.3 | 0.0 | 0.6 |
| babel-minify | 2784 | 9.7 | 1.3 | 1.5 | 11.1 | 6.5 | 4.8 | 1.2 | 0.0 | 0.5 | 0.2 | 0.2 |
| babel | 2901 | 8.3 | 0.9 | 0.9 | 9.3 | 5.2 | 2.0 | 0.5 | 0.0 | 0.4 | 0.6 | 0.1 |
| babylon | 2906 | 6.7 | 2.8 | 0.9 | 4.1 | 3.0 | 4.5 | 2.8 | 0.0 | 0.2 | 0.0 | 0.8 |
| buble | 2864 | 3.8 | 1.0 | 1.3 | 19.5 | 13.0 | 5.3 | 2.7 | 0.0 | 0.1 | 0.0 | 0.4 |
| chai | 2907 | 2.9 | 3.5 | 4.9 | 4.9 | 0.8 | 1.0 | 0.0 | 0.0 | 0.0 | 0.1 | 0.0 |
| coffeescript | 2840 | 1.4 | 0.7 | 1.7 | 9.2 | 1.2 | 1.5 | 0.7 | 0.1 | 0.3 | 0.5 | 0.2 |
| espree | 2892 | 6.2 | 2.5 | 1.2 | 1.7 | 1.3 | 7.2 | 3.6 | 0.0 | 0.0 | 0.1 | 0.5 |
| esprima | 2848 | 7.0 | 0.8 | 1.0 | 1.5 | 0.8 | 5.1 | 1.3 | 0.0 | 1.5 | 0.0 | 0.4 |
| jshint | 2843 | 4.7 | 1.3 | 2.5 | 5.6 | 2.8 | 3.7 | 0.8 | 0.0 | 0.4 | 0.8 | 0.1 |
| lebab | 2859 | 7.5 | 1.8 | 3.1 | 6.3 | 2.2 | 1.9 | 0.5 | 0.0 | 0.4 | 0.4 | 0.7 |
| postcss | 2874 | 6.5 | 1.5 | 1.7 | 11.7 | 7.2 | 2.1 | 0.9 | 0.0 | 0.3 | 0.4 | 1.0 |
| prepack | 2842 | 8.8 | 1.1 | 1.6 | 9.9 | 5.9 | 4.9 | 1.8 | 0.4 | 0.3 | 0.3 | 0.1 |
| prettier | 2900 | 2.4 | 0.7 | 2.0 | 3.1 | 1.9 | 0.4 | 0.0 | 0.0 | 0.2 | 0.1 | 0.6 |
| source-map | 2983 | 9.4 | 1.6 | 3.5 | 2.6 | 0.2 | 4.2 | 0.6 | 0.0 | 0.7 | 0.0 | 0.2 |
| terser | 2813 | 6.7 | 1.7 | 1.8 | 5.3 | 3.3 | 2.9 | 0.5 | 0.7 | 0.2 | 1.7 | 0.3 |
| typescript | 2776 | 12.5 | 1.4 | 1.8 | 8.6 | 6.4 | 4.4 | 1.9 | 0.0 | 0.1 | 0.7 | 0.9 |
| uglify-js | 2966 | 3.5 | 1.9 | 2.2 | 7.5 | 5.8 | 3.6 | 0.6 | 0.4 | 1.2 | 1.6 | 0.0 |
| mean | - | 6.35 | 1.65 | 1.96 | 6.87 | 3.77 | 3.72 | 1.29 | 0.09 | 0.40 | 0.43 | 0.40 |

- **다형 직접 호출**. `wasmmod/helpers_call.go`의 일반 AOT 호출도 이미 `JS_CallInternal`을 우회한다. TypeScript는 O0 `$call1` 하나가 6.9%다. 단형·다형·내장 대상을 분리해 봐야 한다. `$` 전체가 다형 실패라는 근거는 없다.
- **객체 리터럴**. `mir/codegen/fast_ic.go`가 필드를 모아 `qjs_rt_new_lit_obj`를 호출한다. literal은 이 함수와 define_field·new_object·object·new_shape_obj 계열이다. Esprima의 해당 fused helper는 자기 1.5%, 하위 호출 포함 14.5%다. 최종 shape 재사용 여부가 관건이다.
- **클로저**. `js_closure*`+`qjs_rt_fclosure`는 평균 0.43%지만 Uglify-JS·Terser는 1.6·1.7%다. TypeScript `js_closure`는 하위 포함 9.1%다. 참조 생성과 해제까지 따로 확인할 가치가 있다.
- **C 내장**. `mir/spec/intrinsics.go`에 이미 Math 일부, push/pop, charCodeAt이 있다. 대응 C 이름(`js_math_*`, `js_array_push/pop*`, `js_string_charCodeAt*`)은 평균 0.40%다. 배열 slice처럼 하위 비용이 큰 내장을 먼저 본다.
- **instanceof·string.length**. `fastInstanceof`는 최대 8단계를 걷고 C 이름에 instanceof가 남은 비율은 평균 0.09%다. `fast_array.go:lengthFast`는 primitive·rope 길이를 직접 읽는다. 공용 get helper에 섞인 길이 실패만 따로 셀 수 없다. 둘 다 인라인된 명령의 비용은 이 표에 잡히지 않는다.

## 4. 무거운 다섯 로드와 Babylon

선정 순서는 동시 부하 영향을 피하려고 README의 AOT ms를 썼다. 아래 JS 귀속은 `JSFuncs.Self`(가장 안쪽에 보이는 컴파일된 JS와 그 아래 런타임 비용)다. 인라인·미컴파일 함수는 호출자에 섞인다. C의 **포함**은 스택 어디든 등장한 비율로 서로 더하지 않는다. L은 dist 번들 행이다.

| 로드 | JS 귀속과 O2 상태 | 지배 경로 |
|---|---|---|
| Prettier 394 | L21662 ANSI 정규식 생성 27.0%, getStringWidth 16.7%. 슬롯 확보 전 O2 0. `printDocToString$2`는 791명령/114 IC, genericPrintNoParens 7,776/1,426 | L21662가 매번 같은 패턴으로 new RegExp를 만든다. js_compile_regexp 포함 25.2%, cr_op 자기 5.9%, js_realloc_rt 6.1%. 실행 lre_exec 자기 16.9%는 별도다 |
| Espree 374 | Node L3073 4.6%, SourceLocation L522 3.2%, esprimaFinishNode 2.3%에서 수익성 거절 관측. DestructuringErrors는 재컴파일 3회 뒤 포기 | call_ctor 포함 28.1%, put_field_ic 포함 17.7%, 자기 3.6%. G+A 14.3% |
| Acorn 362 | Node L3041 6.5%, SourceLocation L490 2.5% 수익성 거절. Node가 type/start/end 이후 옵션에 따라 loc/range를 추가 | call_ctor 포함 23.7%, put_field_ic 포함 15.3%. 쓰기·shape 자기 7.3%, G+A 13.3% |
| CoffeeScript 351 | parse L2863 20.5%는 596/103, L1170 4.0%는 857/89. compileComments L4087 7.7%는 O2 포기 | L2984–86에서 stack/vstack/lstack을 연속 slice. js_array_slice 포함 42.5%, concat 10.4%, JS_CopySubArray 23.0%. JS_DefineProperty·JS_CreateProperty 자기 10.6·6.8% |
| Esprima 330 | getNextToken L22303 O0 귀속 15.9%, 다른 로드에선 O2 설치. parsePrimaryExpression L17967 2.1%는 403/108로 일반 IC 제한 초과 | new_lit_obj 포함 14.5%, add_shape_property 포함 8.8%, G+A 14.4%. O2 설치 시점에 민감 |
| Babylon 256 | processComment L16334 470/163은 자체 승격 불가지만 spec fast ABI 사본으로 10.3%(코드 자기 4.9%). parseExprAtom L18897 605/168 O0 2.4% | Node L17970 7.8% 수익성 거절. getTokenFromCode L17089 505/106은 직접 대상 예외로 O2 설치. readWord1도 설치됨 |

[Babylon M4p](mir-milestones.md#m4p--strict-o2에서-첫-호출자와-다른-배치의-fast-entry)의 일반 사본과 크기 제한은 여전히 중요하다. standalone IC epoch 불일치는 이번 PC 표본으로 재확인할 수 없다. 재사용 전에 대상·epoch를 다시 검증해야 한다. 그 밖에 Babel `isType` L27972 13.3%, PostCSS `each` L24749 15.9%에서 수익성 거절을 봤다. PostCSS `nextToken` 12.6%(822/53), TypeScript `scan` 7.0%(1,479/105), JSHint L8641 6.1%(450/132)는 크기 제한 밖이다. Bublé `addUneditedChunk` L10566 8.4%, Uglify-JS `next`·`token` 각 4.3%는 무효화 후 포기했다.

### 슬롯만 늘린 Prettier 확인 실험

기존 `qngg.WithMaxAOTTableSlots(32768)` 옵션만 바꿨다. 별도 native 프로필에서 정적 16,964/4, 누적 설치 125, O0 19.6%, O2 2.4%, `JS_CallInternal` 18.7→2.6%, R 약 32%였다. L21662 귀속도 31.5%로 남는다. 슬롯 증설은 동적 테이블을 공유하는 정규식 JIT에도 영향을 준다.

시간은 프로파일러 없이 매번 새 프로세스에서 8회 워밍업, 8회 평균을 정수 ms로 내리고 검증했다. 프로세스 시작·측정 직전·직후 1분 부하가 모두 12 미만인 실행만 채택했다(7.56–11.32, 12.27 관측분 제외). 기본/증설 순서 AB·AB·BA의 쌍은 390/347, 392/346, 390/344ms다. 중앙값 **390→346ms, 11.3% 단축**이다. 3쌍뿐이고 냉기동·메모리 비용은 측정하지 않았다.

## 5. 우선순위

18개를 같은 비중으로 보고 효과 범위와 근거의 확실성을 함께 고려했다. 아래 %는 **해당 로드의 실행 시간 단축**이다. 4번 외에는 실험 설계용 추정이며 서로 겹친다. S는 1–3일, M은 1–2주, L은 3–6주로 테스트 포함 대략적인 한 사람 공수다. 경로의 MIR은 `aot/internal/mir/`, C는 `internal/qjswasm/`이다.

| 순위 | 작업과 추정 근거 | 예상 단축 | 공수·파일 | 위험 |
|---|---|---|---|---|
| 1 | 반복되는 필드 읽기 실패를 own/proto/부재/epoch별로 세고 안정된 실패만 캐시. 읽기 묶음의 20–30% 절감 가정 | Bublé 4–6%, PostCSS·Babel 계열·Prepack 2–3%, TS 1–2% | M, MIR `codegen/fast_ic.go`, C `aot_rt_ops.c`, `aot_rt_abi.c` | 높음. getter·proxy·프로토타입 변경, 이미 있는 4-way·메가모픽 캐시와 중복 |
| 2 | `$call1/2` 전달·참조계수 비용을 줄이고 안정된 2개 대상만 fast ABI로 분기. `$` 자기 시간의 15–30% | TS 2–4%, Babel·source-map·Prepack 1–3%, Acorn·Espree 1–2% | L, `aot/internal/wasmmod/helpers_call.go`, `aot/speculate_feedback.go`, MIR `codegen/spec_call_fast.go` | 높음. epoch·realm·함수 동일성·인자 소유권, 코드 크기 |
| 3 | dense 배열 slice에 일괄 복사·참조 증가 경로. 포함 시간 42.5% 중 1/4–1/2 제거 가정 | CoffeeScript 10–21%, 다른 로드는 미산정 | M, C `patches/quickjs.patch`, MIR `spec/intrinsics.go`, `codegen/spec_call_intr.go` | 높음. species·hole·상속 인덱스·예외 시 정리. 우선 C 경로로 검증 |
| 4 | 큰 신뢰 번들에 슬롯 여유 확보. 우선 호스트 옵션으로 검증하고 명시적 상한 유지 | Prettier **11.3% 실측**, 나머지 17개는 정적 cap 손실 0 | S, `options.go`, `runtime.go`, `internal/aotbridge/bridge.go`, `aot/eval.go` | 낮음(옵션), 기본값 변경은 메모리·자원 제한 위험 |
| 5 | AST 생성자의 초기 필드 전이와 literal 최종 shape 재사용. 쓰기·shape의 25–40% 또는 literal 포함의 15–30% | Acorn·Espree 2–3%, Esprima 2–4%, Babylon 1–2% | L, C `aot_rt_ctor.c`, `aot_rt_ops.c`, MIR `spec/ctor_inline.go`, `codegen/fast_ic.go` | 높음. setter·쓰기 순서·열거 순서, shape 수명 |
| 6 | 동일 패턴·flags의 RegExp 컴파일 결과를 런타임별 제한 캐시에 보관. 현 JIT bytecode 캐시보다 앞에서 컴파일 포함 시간의 30–60% 제거 가정 | Prettier 8–15%. L21662 재사용률 확인 필요 | M, C `patches/quickjs.patch`, `aot_rt_regexp.c`, `aot/regexp.go` | 중상. lastIndex·객체 동일성 분리, 키와 메모리 상한 |
| 7 | 뜨거운 대형 함수만 예산 내 부분 특수화. 일반 사본에 안전한 피드백 전달. 귀속 시간의 5–15% 절감 가정 | Babylon processComment·parseExprAtom 합계 0.6–2%, PostCSS 0.6–2%, TS 0.4–1% | L, `aot/speculate.go`, `speculate_worker.go`, `mir_o2_policy.go`, `mir_o2.go` | 높음. 컴파일 시간·재무효화 증가. 일괄 상한 증설은 별도 검증 필요 |
| 8 | 캡처가 적은 클로저의 생성·해제 비용 절감. 포함 시간 5–9%의 15–30% | Terser·Uglify-JS·TS 1–3% | L, C `aot_rt_ops.c`, `patches/quickjs.patch`, MIR `codegen/lower.go` | 높음. var_ref 생존 기간·순환 GC·예외 |

## 재현과 한계

```sh
scripts/fetch-web-tooling.sh
cd benchmarks
go run ./cmd/profile-report -set webtooling -no-guest -no-overhead \
  -warmup 200ms -native-duration 4s -top 100 -out /tmp/wt-profile
```

- 같은 스크립트로 만든 기존 dist를 복사하고 VERSION을 확인했다. `WarmUp`은 모듈 수 3회 연속 안정까지 기다린다. 모든 로드의 tearDown이 통과했다. Esprima는 첫 perf map 저장 경고 뒤 정상 재수집한 값만 썼다. 최종 51,663표본이다. 동시 실행 중이라 절대 시간 순위 대신 비율을 사용했다.
- `*.native.json`의 Funcs.Self를 [기본 분류](../../profile/categories.go)로 합산한 뒤 JSON 이름, 문자열 내장, C 호출·클로저를 위처럼 옮겼다. `js_compile_regexp` 자체는 B에 남는다. C는 Background의 wasm compilation / (Total − Idle)이다. native stack 해석과 Wasm 함수 병합, 비동기 설치 시점, 수 표본 차이가 작은 항목에 영향을 준다.
- 추가 카운터는 임시 Go test overlay로 수집했다. `QNGG_MIR_NO_VERIFY=1`에서 `aot/mir_measure_test.go`의 WT 목록을 18개로 확장하고 `o2MeasureLoad`의 EvalBinding을 보관했다. `Skipped()`, `specMgr.bySlot`의 fn.Line·명령 수·icCount·withinSpecLimits·o2.off/live, `o2AdmitHook`, `o2Snapshot`, `specCompiles.snapshot`, `deoptSiteCounts`를 읽었다. 반복 deopt는 bytecode 주소·PC별 차이를 현재 슬롯으로 역조회했다. 행 번호로 독립 실행을 연결해 동일 행의 여러 함수나 다른 설치 순서를 완전히 구분하지 못한다. 위 명령은 native 표를 재수집하며 임시 overlay와 A/B는 포함하지 않는다.
