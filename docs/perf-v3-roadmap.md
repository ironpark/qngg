# QNGG 성능 로드맵 v3 (MIR 이후)

- **기준 커밋:** `80bb750`
- **파이프라인:** MIR O0 + strict O2. baseline과 Tier 1.5는 삭제되었다.
- **근거 자료:**
  - [Octane 프로파일](research/perf-v3-octane.md)
  - [Web Tooling 프로파일](research/perf-v3-webtooling.md)
- 삭제된 baseline 기준의 v2 로드맵을 대체한다. v2는 `80bb750` 이전 git 기록에 있다.
- **예상치 읽는 법:**
  - % 수치는 해당 suite/로드의 실행 시간 단축 추정이다.
  - 실측값은 **실측**으로 표시한 것뿐이다. 나머지는 A/B 실험 전 가설이며 서로 겹친다.

## 요약

- **WT의 시간 분포:**
  - 생성 코드(O0 23% + O2 13%)보다 C 쪽이 크다. 도우미·속성 처리 24%, GC·할당 15%다.
  - 그래서 코드 품질만 2배로 올려도 1.22배에 그친다.
  - 큰 개선은 객체·속성·호출 런타임 비용을 줄이거나, 로드별 병리적 경로를 고쳐야 나온다. 병리적 경로의 예는 Prettier 슬롯 소진·RegExp 재컴파일, CoffeeScript slice다.
- **Octane의 상태:**
  - Richards·Crypto는 이미 O2가 지배적이다.
  - 남은 기회는 크게 둘이다.
    - 객체 생성·shape 전이: DeltaBlue, RayTrace
    - O2가 설치되지 않거나 적용되지 못하는 함수:
      - EarleyBoyer: 설치 검증 실패
      - RayTrace: IC 152개로 상한 초과
      - Splay: 무효화 후 O0에 머묾
- **v2 항목 재검증:** `instanceof`와 `string.length`는 이미 인라인되어 해결된 것으로 본다(fallback 0.1–0.5%). 객체 리터럴 fusion과 기본 내장 intrinsic도 이미 존재한다.

## 우선순위

### P0 — 작고 근거가 확실한 것 (완료, `e47db13`)

P0 5개는 모두 병합했다.

- **합친 효과:** 43ca5ad 대비 4쌍 교차 중앙값이다. 측정 때 1분 부하는 9.5–23으로 높았다.

  | 벤치 | 변화 |
  |---|---|
  | Prettier | −39.3% |
  | CoffeeScript | −25.8% |
  | EarleyBoyer | −16.3% |
  | DeltaBlue | −5.8% |
  | Octane geomean | −2.5% |
  | WT geomean | −3.0% |

- **Acorn·Bublé·Chai 재확인:**
  - 높은 부하에서 +7–9%가 보여서 부하 2–7에서 5쌍으로 다시 쟀다.
  - Bublé 0.0%, Chai +2.2%, Acorn +3.3%였다. 쌍마다 ±3% 정도 흔들리는 범위이고, 특정 커밋에 귀속되지 않았다. RegExp 캐시만 넣은 커밋은 Acorn +1.4%, Chai +1.2%였다.
  - P1 측정 때 다시 확인한다.

| 항목 | 결과 | 기록 |
|---|---|---|
| 1 | 기본 상한 32,768. 테이블은 필요한 만큼만 늘어난다. Prettier 누락 함수 584→4, O2 설치 0→75 | [perf-v3-aot-slots](research/perf-v3-p0.md#aot-table-headroom) |
| 2 | 원인은 컴파일 중 `proto_epoch` 변화였다(126→129). 첫 설치 실패 후 임계값의 128배 뒤에 재시도한다 | [perf-v3-earleyboyer](research/perf-v3-p0.md#earleyboyer-first-o2-installation) |
| 3 | 런타임마다 마지막 컴파일 결과 1개를 재사용한다. Prettier 적중률 99.99% | [perf-v3-regexp](research/perf-v3-p0.md#p0-3--regexp-compile-reuse) |
| 4 | 기본 Array species일 때 memcpy로 일괄 복사한다 | [perf-v3-array-copy](research/perf-v3-p0.md#dense-array-slice-and-concat) |
| 5 | `qjs_rt_call_ctor`에서 같은 realm의 원래 `Array`를 0인자로 호출하면 `JS_NewArray`를 쓴다 | [perf-v3-empty-array](research/perf-v3-p0.md#zero-argument-array-construction-in-aot) |

원래 계획은 아래와 같다.

| # | 작업 | 효과 | 공수 | 비고 |
|---|---|---|---|---|
| 1 | **AOT 테이블 슬롯 여유 확보.** Prettier는 16,384슬롯을 소진해 580개 함수가 빠지고 O2가 0이다. 기본값 상향, 또는 번들 크기에 맞춘 자동 산정이 필요하다. | Prettier **−11.3% 실측** (32,768 옵션) | S | 메모리 증가, 정규식 JIT과 테이블 공유 |
| 2 | **EarleyBoyer O2 설치 실패 진단.** 상위 3개 함수(guest 78.5%)는 O2 ready 상태까지 가지만 `installReadyEntry` live 검증에서 떨어진다. 먼저 실패 분기를 계측하고, 그다음 재시도·불안정 대상 제거를 넣는다. | EarleyBoyer 8–16% | M | 정상 동작이 아닐 가능성이 있어 버그 수정 성격이다 |
| 3 | **동일 패턴 RegExp 컴파일 캐시.** Prettier L21662가 같은 패턴으로 매번 `new RegExp`를 만든다(`js_compile_regexp` 포함 25%). | Prettier 8–15% | M | lastIndex·객체 동일성 분리, 캐시 상한 |
| 4 | **dense 배열 `slice`/`concat` 일괄 복사.** CoffeeScript 파서 스택 slice가 포함 기준 42.5%다. | CoffeeScript 10–21% | M | species·hole·예외 정리. C 경로부터 시작 |
| 5 | **0인자 `new Array()` 특화** (O0에서도 적용) | DeltaBlue 3–6% | M | cross-realm·subclass 가드 |

### P1 — 공통 런타임 비용 (완료, `581d7b4`)

P1 4개를 모두 병합했다.

**합친 효과:** v0.13.0 대비 4쌍 교차 측정의 중앙값이다. 1분 부하는 5.6–5.9였다.

| 범위 | 변화 |
|---|---|
| Octane 기하평균 | **−6.5%** |
| Web Tooling 기하평균 | **−6.8%** |

- **크게 줄어든 항목:** RayTrace −16.1%, Acorn −14.4%, Esprima −14.3%, Splay −14.2%, source-map −12.4%, DeltaBlue −10.7%, Richards −7.2%
- **변화가 없는 항목:** Crypto, EarleyBoyer, CoffeeScript는 ±1% 안이다.

| 항목 | 결과 | 단독 측정 |
|---|---|---|
| 6 | 생성자와 리터럴의 짧은 shape를 런타임당 최대 256개까지 GC 전까지 유지해 전이 해시 테이블을 재사용한다. C만 바뀌었다. | RayTrace −14.7%, Esprima −13.4%, Acorn −12.7%, DeltaBlue −8.5% |
| 7 | megamorphic 읽기 사이트에서 남는 IC 세 칸에 shape별 own 데이터를 캐시한다. C만 바뀌었다. | PostCSS −6.1%, Bublé −5.6%, TS −5.5%. babylon은 +1.5%일 수 있다. |
| 8 | O2 호출 arm을 공유하고, frame 재검사를 없애고, 인접 owned Dup을 미룬다. mir-v23. | Richards −7.0%. WT 타깃은 효과가 없다. |
| 9 | 인라인 2속성 객체의 해제를 단축하고, 숫자 배열의 해제 순회를 생략하고, 짧은 Latin-1 연결의 복사를 줄인다. C만 바뀌었다. | Splay −4.3~−6.3%. EarleyBoyer와 RayTrace는 효과가 없다. |

세부 수치는 [perf-v3-p1](research/perf-v3-p1.md)에 있다.

원래 계획은 아래와 같다.

| # | 작업 | 효과 | 공수 |
|---|---|---|---|
| 6 | **객체 생성·초기 shape 전이 캐시와 공간 예약.** 생성자 prefix와 literal의 최종 shape를 재사용한다. Octane #1과 WT #5를 통합한 항목이다. | DeltaBlue 5–9%, RayTrace 4–8%, Acorn·Espree 2–3%, Esprima 2–4% | L |
| 7 | **속성 읽기 IC 실패 분류와 안정 실패 캐시.** 실패를 own/proto/부재/epoch로 나눈다. | Bublé 4–6%, PostCSS·Babel·Prepack 2–3% | M |
| 8 | **호출 비용 축소.** `$call1/2` 전달·참조계수 비용, 안정 2-대상 fast ABI, 중복 frame 설정 제거. Octane #4와 WT #2를 통합한 항목이다. | Richards 5–9%, TS 2–4%, 기타 1–3% | L |
| 9 | **일반 객체 해제와 배열 리터럴 경량화** | Splay 4–7%, EarleyBoyer 1–3% | L |

### P2 — O2 적용 범위 확장과 개별 경로

| # | 작업 | 효과 | 공수 |
|---|---|---|---|
| 10 | IC가 많은 뜨거운 함수에 제한적 O2 시도 (`rayTrace` 152 IC) | RayTrace 2–6% | M |
| 11 | 대형 함수 부분 특수화, 일반 사본에 피드백 전달 (Babylon `processComment` 10.3%, `parseExprAtom`, PostCSS `nextToken`) | 0.6–2% | L |
| 12 | `am3` 배열 확장 시 빠른 루프 유지 | Crypto 5–10% | L |
| 13 | RegExp `exec` 호출·결과 생성 경량화 | Octane RegExp 4–8% | L |
| 14 | 캡처가 적은 클로저 생성·해제 경량화 | Terser·Uglify·TS 1–3% | L |
| 15 | Splay `splay_` 반복 무효화 후 O0 잔류 해소 (#6 후속) | 미산정 | M |

## 진행 원칙

- **각 항목의 첫 단계:** 계측으로 가정을 확인한다. 예: IC 실패 분포, slice 재사용률, 설치 실패 분기.
- **구현 후 A/B 게이트:** 부하 < 12에서 Octane, WT, babylon을 측정한다.
- **동시 진행:** P0의 1–5는 서로 독립이라 병렬로 진행할 수 있다.
