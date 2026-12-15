# QNGG 차세대 성능 최적화 로드맵 (v2 — `fable` · `carbon` · `astra` 종합)

> **대체됨:** 삭제된 baseline 컴파일러 기준 문서다. 현재 로드맵은 [perf-v3-roadmap.md](../perf-v3-roadmap.md)를 본다.

- **기준 커밋**: `88f0b22` (`main`, 9개 1차 최적화 Wave 완료 직후)
- **검토 참여 모델**:
  - **`fable`** (`claude:fable`, `claude-fable-5-2`, high) — 연산별 단가 마이크로벤치(1M회 min-of-9 vs V8) 및 2건의 실제 A/B 실측
  - **`carbon`** (`agy:carbon`, `gemini-4-carbon`, medium) — 컴파일러 파이프라인·미완성 배선·아키텍처 전수 분석
  - **`astra`** (`codex:reviewer`, `gpt-6.2-astra`, high) — `aot.EvalBaseline` 동적 연산 계수, P0 정확성 회귀 검증, `wasmtime-pure-go`/`purego` 의존성 심볼 검증
- **교차 검증**: 핵심 코드 라인(`inline_ops.go:705-718`, `inline.go:795-815`, `aot_rt.c:2585`, `aot/tiered.go:36`, `aot/speculate_poly.go:380-442`)은 `HEAD 88f0b22`에서 직접 재확인 완료.

---

## 0. 현재 성능 베이스라인 & 실측 병목 프로파일 (`88f0b22`)

1차 9개 최적화 Wave 이후 Apple M5 Ultra(`darwin/arm64`) 기준:
- **Octane 2.0 기하평균**: QuickJS-NG 대비 **4.22×**, `goja` 대비 **13.7×**, V8 대비 **10.3× 느림**
  - `DeltaBlue` `1.18 ms` (V8 대비 **39.0×**) · `RayTrace` `7.19 ms` (**25.5×**) · `EarleyBoyer` `39.8 ms` (**23.8×**, QuickJS 대비 1.97×)
  - `Richards` `532 µs` (**9.5×**) · `Splay` `882 µs` (**8.3×**, QuickJS 대비 1.44×) · `Crypto` `8.09 ms` (**7.8×**) · `RegExp` `15.1 ms` (**4.4×**) · `NavierStokes` `3.67 ms` (**2.0×**)
- **기동 / 브릿지 / 수치**: `NewRuntime` `44.2 µs` (V8 `478 µs` 대비 10.8× 빠름), `InPlaceRestore` `30.5 µs`, `Convert` `4.36 µs` (`goja`·`v8go` 추월), `GoCall(10k)` `2.67 ms`, `FloatMath100k` `70.8 µs` (V8 동률), `Trig100k` `4.05 ms` (`WithFastMath()` `0.67 ms`, V8 대비 2.3× 빠름).

### 연산별 실측 단가 (`fable` 1M회 루프 측정, 루프 오버헤드 ~3.2 ns 차감)

| 연산 (Tier 1/1.5) | QNGG-aot | V8 (Node 22) | QuickJS 인터프리터 대비 |
| --- | ---: | ---: | ---: |
| `x instanceof C` | **26 ns** | ~0.3 ns | 1.3× |
| `new P(a, b)` (escape / non-escape) | **25 / 28 ns** | 1 / 0 ns | 4× |
| `{a, b, c}` / 5-field 객체 리터럴 | **94 / 208 ns** | ~1 ns | 1.0× |
| Closure 생성 | **164 ns** | ~0 ns | 1.0× |
| `Math.floor` / `Math.sqrt` / `charCodeAt` / `push` | **15 / 15 / 23 / 18 ns** | <1 ns | 1.2–1.4× |
| `f.call` / `f.apply(this, arguments)` / `arguments` | **42 / 130 / 71 ns** | <1 ns | 1.2× |
| Non-inlined method call / Inlined call | **9–12 ns / 1.3 ns** | ~0.3 ns | — |
| `typeof x === "number"` / string `===` | **15 / 8 ns** | <1 ns | 1.4× |
| Loop backedge (interrupt ON / OFF) | **3.3 / 1.2 ns** | 0.6 ns | — |

### Octane 2.0 1회 실행당 핵심 동적 계수 (`astra` · `fable` 교차 실측)

| 스위트 | 지배적 동적 연산 (1 iteration) | 핵심 병목 요약 |
| --- | --- | --- |
| **EarleyBoyer** | `instanceof sc_Pair` **496,588회**, `new sc_Pair` **265,307회**, closure ~4,000개 | `instanceof`만 ~12.9 ms(전체의 32%), `InlinedCallSites: 0` |
| **RayTrace** | `new` **66,596회** (Vector 26,298 / Color 25,042, 전부 `Class.create` `initialize.apply`), method call **148k회** | `escape.go` 미배선으로 non-escape 생성자도 28 ns 할당 |
| **DeltaBlue** | method call **100,958회** (`size`/`at`/`output`/`input`/`constraintAt` ~80%), `push`/`pop` **3,568회**, `c.execute()` **12,160회** | Cold-IC 인라인 기각, C builtin 미지원, 다형 direct call 부재 |
| **Richards** | method call **40,465회** (할당 없음, 532 µs ÷ 40k ≈ 13 ns/call) | 4-way `this.task.run(p)` generic `$callN` 폴백 |
| **Splay** | 객체 리터럴 **5,040개**, 일반 속성 정의 **10,080회** | `OpObject`(`prop_size=0`)가 `QJS_INLINE_PROP_MAX=8` 우회 + 필드별 `qjs_rt_define_field` |
| **RegExp** | `Exec` **84,875회** (성공 34,200회), `substring.length` **105,110회** | `string.length` slow path + unanchored timeout C 호출 + alternation 백트래킹 |
| **Crypto** | `am3` 약 **74.4만 limb** 반복 | `specI32` 곱셈·덧셈의 `i64` overflow/`-0` 검사 + 비별칭/필드 승격 여지 |

> **핵심 결론**: 남은 V8 대비 격차의 대부분은 Wasm 명령 생성 자체가 아니라 **"여전히 C 헬퍼로 빠지는 연산(`instanceof`, 객체 리터럴, builtin, 생성자)과 인라이닝/직접호출에서 탈락하는 호출"**에 집중되어 있습니다.

---

## 1. P0 즉시 수정: 확인된 정확성 회귀 (성능 작업 전 필수)

### P0-1. `emitInlineGetLength`의 논리 배열 길이 오류 (`astra` 발견 · 직접 검증 완료)
- **위치**: `aot/internal/baseline/inline_ops.go:705–718`
- **원인**: `emitInlineGetLength`가 `OffObjArrayCount`(실제 원소 저장 개수)를 반환합니다. 그러나 QuickJS의 `set_array_length`(`internal/qjswasm/quickjs/quickjs.c:10565–10574`)는 `a.length = 7`처럼 길이를 늘릴 때 `count`를 유지하고 `prop[0]`의 논리 길이만 갱신합니다.
- **재현**: `const a = [1]; a.length = 7;` 이후 `size(a) { return a.length }` 반복 시 Tier 1은 `7, 7`을 반환하지만 Tier 1.5(`SpeculateThreshold=8`, 1 site 인라이닝)는 `7 → 1`로 오답을 반환합니다.
- **수정**: Tier 1의 `emitGetLengthFast`(`aot/internal/baseline/array.go:440–443`)와 동일하게 `prop[0]`의 boxed `length`를 읽어 hole 및 `>= 2^31` 길이를 보존해야 합니다.

---

## 2. 3개 모델 합의 매트릭스 (Consensus Matrix)

| 순위 | 항목 | `fable` | `carbon` | `astra` | 합의도 | 공수 | 주요 타깃 & 기대 효과 |
| :---: | --- | :---: | :---: | :---: | :---: | :---: | --- |
| **1** | **`OpInstanceof` Inline IC + Inliner 허용** | #1 (실측 1.41×) | #3 | #1 | **3/3 만장일치** | `S–M` | **EarleyBoyer 1.4–2.0×** |
| **2** | **`SpecCtorTarget` 런타임 피드백 배선 → Escape Analysis 실가동** | #2 | #1 | #3 | **3/3 만장일치** | `S–M` | **RayTrace 1.4–2.5×+** (코드 이미 존재) |
| **3** | **Object Literal Fused 단일 블록 할당 (`qjs_rt_new_shape_obj`)** | #4 (실측 1.21×) | #4 | #4 | **3/3 만장일치** | `S–M` | **Splay 1.2–2.0×**, EarleyBoyer 1.15× |
| **4** | **C Builtin Intrinsics (`Math.*`, `Array.{push,pop}`, `Function.call`) + Inliner 허용** | #5 | #2 | #6 | **3/3 만장일치** | `M` | **DeltaBlue 1.3–2.5×**, RayTrace 1.2–1.5×, 일반 JS 대폭 |
| **5** | **Inliner 일반화 (Cold-IC Uncommon Trap · 읽기전용 `ClosureVars`) + 다형 Direct ABI & Call-Site IC** | #3, #7 | #5 | — | **2/3 합의** | `M` | **DeltaBlue·Richards 1.2–1.5×**, **EarleyBoyer 1.4–1.8×** |
| **6** | **Primitive `string.length` 직접 로드** | — | — | #2 | 1/3 (실측 근거) | `S` | **RegExp 1.02–1.09×** (가장 작은 패치) |
| **7** | **Interrupt Poll Coarsening 일반화 (`compile.go`)** | #6 | — | — | 1/3 (실측 근거) | `S` | **전체 2–8%** (tight loop 최대 2.7×) |
| **8** | **Loop Versioning 확장 (`specI32` 구간 증명 · Inlined Call 루프 · No-Alias BCE · 필드 Store-Sinking)** | — | #6 | #5 | **2/3 합의** | `M–L` | **Crypto 1.3–2.0×**, DeltaBlue/NavierStokes 1.15–1.3× |
| **9** | **자동 Tier 1.5 → Tier 2 SIMD128 승격 & `TieredConfig.FastMath` 배선** | — | #7 | — | 1/3 (미완 배선 확인) | `M` | **NavierStokes 1.4–1.9×**, `EvalBaseline` TypedArray 2–15× |
| **10** | **RegExp JIT 인라인 Timeout 체크 + Multi-Literal Teddy SIMD** | — | #8 | — | 1/3 | `S–M` | **RegExp 1.35–1.7×** |
| **11** | **Closure 생성 Fast Path + `var_ref` 제약 해제** | #7 | #5 | — | **2/3 합의** | `M` | 콜백·IIFE 위주 실전 JS/TS 대폭 (closure 164→~55 ns) |
| **12** | **마이크로 Peephole (`typeof x === "lit"`, string `===`, `for..in` enum cache)** | QW | — | — | 1/3 (실측 15/8 ns) | `S` | 일반 동적 JS 전반 |
| **13** | **Escape 객체용 Wasm 인라인 Slab Alloc/Free Fast Path** | #8 | — | — | 1/3 (조건부) | `L` | EarleyBoyer·RayTrace·Splay 1.1–1.25× (**#2 이후 재측정 후 판단**) |
| **14** | **Go↔Wasm 브릿지 (`wasmtime.InstancePre`, `wasmtime-pure-go`/`purego` 무할당 트램펄린)** | 한계 지적 | #8 | #7, #8 | **2/3 (upstream 필요 합의)** | `M–L` | `GoCall` 1.1–2.0× (upstream 수정 필요), `NewRuntime` 1.02–1.10× |

---

## 3. 단계별 상세 실행 로드맵

### Phase A — Quick Wins & P0 수정 (공수 `S`, 즉각 체감 + 이미 작성된 코드 활성화)

#### A-1. [P0] `emitInlineGetLength` 수정
- `aot/internal/baseline/inline_ops.go:705–718`에서 `OffObjArrayCount` 대신 `prop[0]` boxed length를 읽고 `>= 2^31` 또는 비-int32 시 `$inline_abort` 처리. 회귀 테스트 추가.

#### A-2. Primitive `string.length` 직접 로드 (`astra` #2)
- **근거**: `aot/internal/baseline/array.go:401–456`(`emitGetLengthFast`) 및 `inline_ops.go:671`(`emitInlineGetLength`)이 `JS_TAG_STRING` / `JS_TAG_STRING_ROPE`를 slow path로 보냄 (`RegExp`에서 `substring.length` 105,110회/run).
- **설계**: C ABI(`aot_rt.c:557–558`)의 string/rope 태그와 헤더 `len` 오프셋/마스크(`quickjs.c:5274–5279` `string_rope_get_len` 기준)를 노출해 rope flatten 없이 UTF-16 code-unit 길이를 인라인 로드(RC borrow/consume 책임 유지, wrapper 객체·Proxy는 기존 경로).

#### A-3. `OpInstanceof` Inline IC + Inliner 허용 (**3/3 만장일치 #1**)
- **근거**: `ops_arith.go:48–50` → `aot_rt.c:1433 qjs_rt_cmp` → `quickjs.c:9113–9125 JS_IsInstanceOf`가 매 호출마다 `@@hasInstance` 해시 조회 + `JS_CallFree` + `prototype` 해시 조회 수행. `EarleyBoyer` 496,588회 × 26 ns ≈ 12.9 ms(전체의 32%). `fable` A/B 실측에서 `x instanceof sc_Pair` 대체만으로 **40.1 ms → 28.3 ms (1.41×)** 확인.
- **설계**:
  - `cfg.go`에서 `OpInstanceof`에 64B `QJSAOTPropIC` 슬롯 1개 배정 + `borrow.go` 등록(양 피연산자 dup/free 제거).
  - C slow helper(`qjs_rt_instanceof_ic`)가 RHS가 `JS_CLASS_BYTECODE_FUNCTION`이고 자체/체인 `@@hasInstance`가 표준 `js_function_hasInstance`이며 own data `prototype`을 가질 때 `ic = {ctor_shape_id, proto_slot_off, rt->proto_epoch}`를 기록 (autoinit 미해결·bound function·Proxy·사용자 getter 제외).
  - Wasm fast path: ① RHS `shape_id` & `rt->proto_epoch` 가드 (**ES2023 순서상 non-callable RHS `TypeError` 보존을 위해 LHS primitive 단축 평가보다 반드시 선행!**), ② `fn->prop[ic.off]`에서 현재 `prototype`을 매번 로드(writable 속성 변이 안전성 — `fable`·`astra` 공통 지적)해 객체 태그 확인, ③ LHS가 primitive면 즉시 `JSFalse`, 객체면 `p->shape->proto` 체인(1~2 hop 인라인 또는 LHS `shape_id` 캐시) 비교.
  - `inline.go:735–759`(`checkInlineInst`)에 `OpInstanceof` 추가해 `sc_isPair`/`sc_isVector`류 인라이닝 해금.
- **기대 효과**: `EarleyBoyer` **1.4–2.0×**.

#### A-4. `SpecCtorTarget` 런타임 피드백 배선 → Escape Analysis 실가동 (**3/3 만장일치 #2**)
- **근거**: `escape.go`(2,515줄)와 `ctor_inline.go:252–328`의 가상 객체 SROA가 이미 완성되어 있으나:
  1. `aot/speculate_poly.go:380–383`이 `if depth > 0`으로 최상위 caller(`depth == 0`, 예: `Engine.rayTrace`/`testIntersection`)의 ctor 피드백 수집을 차단.
  2. `aot/speculate_poly.go:438–442`(`recordCtorFeedback`)이 `{ExpectedCtor, ProtoEpoch, CtorBC}` 3개만 채우고 `CtorFn`·`CtorShapeID`·`ProtoSlotOffset`·`ExpectedProto`·`ResultShapeID` 및 `Class.create()` 위임 필드(`Delegated`, `InitHolder`, `ExpectedInit`, `ApplySlotOffset` 등)를 비워두어 `escape.go:240–263`(`resolveCtorTemplate`)이 프로덕션에서 항상 `nil` 반환.
- **설계**:
  - `CtorFn`을 `ctorEntry.fn()`(직접 생성자) 또는 `Class.create()` 위임 `initialize` 바이트코드(`aot_rt.c:2631–2734`의 `qjs_ctor_cache` 엔트리를 선형 메모리에서 직접 읽어 re-entry 없이 추출 — `fable`·`astra`·`carbon` 공통 설계)로 매핑.
  - `depth == 0`에서도 `recordCtorFeedback` 활성화, `aot/speculate.go:1064`(`verifyLiveTargets`)에 외부 `CtorBC`와 위임 `init_bc` 모두 등록(`aot_inlined = 1` 마킹 및 GC/prototype 변형 시 `proto_epoch` 무효화).
  - **검증**: `escape_test.go:315`는 synthetic 피드백이므로, 실제 `aot.EvalBaseline` 실행에서 virtualized vs materialized site 카운터와 `FuzzBaselineDifferential` ctor 코퍼스를 추가해 bailout 시 생성자 재실행·중복 RC 해제·interrupt 누락 없음을 확인.
- **기대 효과**: `RayTrace` **1.4–2.5×+** (`7.19 ms` → `~2.8–5.0 ms`), `DeltaBlue`/`Splay` **1.1–1.25×**.

#### A-5. Object Literal Fused 단일 블록 할당 (**3/3 만장일치 #3**)
- **근거**: `OpObject`(`ops.go:148–155`)가 `prop_size == 0` 빈 루트 shape로 객체를 만들어 1차 Wave의 `QJS_INLINE_PROP_MAX=8` 단일 블록 할당을 100% 우회하고, 뒤따르는 `OpDefineField`마다 외부 `p->prop` 2차 `js_malloc` + K회 C 호출/shape 전이 발생 (`{a,b,c}` 94 ns, 5-field 208 ns; `Splay` 5,040개/run). 이미 C에서 `qjs_rt_new_shape_obj`(`aot_rt.c:2585`, `qjswasm.cmake:277`)가 export되어 있으나 Go에서 미사용 상태!
- **설계**: 동일 블록 내 `OpObject (expr; OpDefineField)*` (`1 <= K <= 8`, 중복/정수형 키·`__proto__`·computed·spread·accessor 제외)를 인식해 모든 RHS 값을 기존 평가 순서대로 스택에 계산한 뒤(예외 시 미완성 객체는 관측 불가), site별 final `JSShape*` 캐시와 `qjs_rt_new_shape_obj`/`qjs_new_plain_object_from_shape`로 단일 인라인 블록 1회 할당·소유권 이전.
- **기대 효과**: `Splay` **1.2–1.8×** (`fable` 프로토타입 실측 974 → 804 µs), `EarleyBoyer` **1.15×**.

#### A-6. Interrupt Poll Coarsening 일반화 (`fable` #6) + 마이크로 Peephole (`fable` QW)
- **Interrupt Coarsening**: `compile.go:1675–1693`(`emitInterruptCheck`)의 매 백엣지 `ctx->interrupt_counter` 메모리 load/sub/store(store-forwarding 의존성: 3.3 ns → 1.2 ns)를 `specUnbox` 외 일반 루프에서도 함수-로컬 `i32` 카운트다운(예: 64~256회마다 메모리 카운터 차감 및 poll)으로 일반화. `StrictInterruption`(Wasmtime epoch) 무영향.
- **마이크로 Peephole**:
  - `typeof x === "lit"` 3-op 퓨전(15 ns → ~1 ns 인라인 태그 검사)
  - `string ===` 동일 포인터 즉시 `true` / 양쪽 atom 즉시 `false` 인라인 경로(8 ns 단축)

---

### Phase B — Inliner 해금, C Builtin Intrinsics & 다형 Direct ABI (공수 `M`, `DeltaBlue`·`Richards`·`EarleyBoyer` 집중 돌파)

#### B-1. C Builtin Intrinsics Wasm 인라인 하강 + Inliner 허용 (**3/3 만장일치 #4**)
- **근거**: `call.go:322–328`이 `ClassBytecodeFunction`만 허용하고 `speculate.go:1403–1413`·`inline.go:790`이 C builtin 호출을 거부해 `Math.sqrt/floor`, `Array.push/pop`, `Function.call` 자체가 15–42 ns C 경로를 탈 뿐 아니라 이를 1줄 감싼 `OrderedCollection.add/removeFirst`(DeltaBlue), `Vector.magnitude/normalize`·`Color.brightness`(RayTrace) 전체가 인라이닝 탈락.
- **설계**:
  - `QJS_GetABIOffsets`로 realm별 표준 builtin identity(또는 `JSObject*` 테이블)를 노출하고, `fn == ExpectedCFunc && rt->proto_epoch == ProtoEpoch` 가드 하에 특수화:
    - **`Math.{sqrt,abs,floor,ceil,trunc,min,max,imul}`**: `emit.go:128`에 Wasm `f64.sqrt`/`floor`/`ceil`/`trunc` 추가, numeric 가드 후 단일 Wasm 명령 하강(`-0`/`NaN` ES2023 일치).
    - **`Array.prototype.push(1 arg)` / `pop()`**: `class_id == ClassArray && fast_array == 1 && length == count && writable length && std_array_prototype` 가드 후 `$arr_append` 재사용(`push`) 및 ownership 이전 `values[--count]` + `prop[0]` length 갱신(`pop`).
    - **`Function.prototype.call(thisArg, ...)`**: `thisArg` 시프트 후 Tier 1.5 nested inline 또는 direct Wasm call 직결(`DeltaBlue` `superConstructor.call` 체인 310 ns 병목 완화).
    - **`String.prototype.charCodeAt`** + 범용 `$callN` `JS_CLASS_C_FUNCTION` 직접 `call_indirect` 경로(frame·undefined padding·realm 유지).
- **기대 효과**: `DeltaBlue` **1.5–2.5×**, `RayTrace` 추가 **1.2–1.5×**, 실전 문자열/배열/Math JS 대폭 개선.

#### B-2. Inliner 일반화 + 다형(2–4-way) Fast-ABI Direct Call + 읽기 전용 `ClosureVars` / Call-Site IC (`fable` #3·#7 + `carbon` #5)
- **Cold-IC Uncommon Trap (`fable` 발견 · 직접 검증 완료)**: `inline.go:808–811`(`checkInlineGetField`)이 `!found || f.ShapeID == 0`인 미실행 분기 사이트 때문에 `!mutated` 상태에서도 인라이닝 전체를 기각(`this.d == 1 ? this.v2 : this.v1` 13.1 ms vs 4.5 ms). mutation 이전의 cold IC 사이트는 `coldThrowBlocks`와 동일하게 `br $inline_abort` uncommon trap으로 방출.
- **Inliner 화이트리스트 확장**: string 상수(`inline.go:743–747`), `OpInstanceof`, `OpTypeof`, `OpPutArrayEl`, B-1 intrinsics 허용.
- **2–4-way 다형 Fast-ABI Direct Call**: `speculate_poly.go:173`(`allSameDirect`)의 mono 제한을 풀어 `Richards`의 `this.task.run(p)`(4-way)와 `DeltaBlue`의 `c.execute()`(12,160회)를 2–4-way `ExpectedFunc` 비교 → `fn_fast` 직접 Wasm `call`로 하강(9–12 ns → 3–4 ns).
- **읽기 전용 `ClosureVars` 인라이닝 & Standalone `OpCall` IC (`carbon` #5)**: `fn.VarRefCount == 0 && len(fn.ClosureVars) > 0`인 소형 클로저는 이미 걸린 `ExpectedFunc` 가드를 이용해 `*( *(ExpectedFunc->u.func.var_refs + idx*4)->pvalue )`로 `OpGetVarRef` 직접 로드 허용 + `OpGetVar` 없는 콜백 호출(`proc(l.car)` in `EarleyBoyer`)에도 1–4-way Call-Site IC 부착.
- **기대 효과**: `DeltaBlue`·`Richards` **1.2–1.5×**, `EarleyBoyer` **1.4–1.8×**.

---

### Phase C — Loop Versioning 고도화, Tier 2 자동 승격 & RegExp/Closure (공수 `M–L`)

#### C-1. Loop Versioning(`loopver.go`) 고도화 (`carbon` #6 + `astra` #5)
- **`specI32` 구간 증명(Interval Range Analysis)**: 마스크(`x & 0x3fff` → `[0, 16383]`)에서 출발하는 값 범위를 로컬/스택으로 전파해 `xl * l` 등 overflow/`-0` 불가능이 증명된 연산은 `i64` 확장·overflow·`-0` 검사 없이 순수 `i32.mul`/`i32.add`로 단순화 (`Crypto` `am3` 74.4만 limb 반복 직격).
- **Inlined Call 포함 루프 + 다중 배열 No-Alias BCE + 객체 필드 Store-Sinking**: Tier 1.5에서 loop-free 순수 인라인으로 치환된 루프 허용, `W_objPtr != R_objPtr` 비별칭 가드로 `mutBefore` 제거, 루프 불변 객체의 monomorphic writable 숫자 필드(`this.t` 등) 레지스터 승격 + 종료/bailout 시 store-sink.
- **기대 효과**: `Crypto` **1.3–2.0×**, `DeltaBlue`/`NavierStokes` **1.15–1.3×**.

#### C-2. 자동 Tier 1.5 → Tier 2 (`wasmgen` SIMD128 & 4× Unroll) 승격 + `TieredConfig.FastMath` 배선 (`carbon` #7 · 미배선 확인)
- **근거**: `aot/tiered.go:36`의 `TieredConfig.FastMath`가 현재 선언만 되어 있고 미사용. `aot.EvalBaseline`/`EnableTierUp`은 Tier 1.5에서 멈추며, 이미 완성된 Tier 2 SIMD128(`bind_shared.go` 25 ns 디스패치)은 수동 `aot.Compile`로만 진입 가능.
- **설계**: `specManager.workerLoop`에서 숫자/TypedArray 전용 핫 루프 함수에 `ir.Lower` + `wasmgen.EmitShared`(with `FastMath`)를 비동기 시도하고, 가드 실패 시 `JS_UNINITIALIZED`로 기존 Tier 1/1.5 슬롯에 폴백.
- **기대 효과**: `NavierStokes` **1.4–1.9×** (V8 근접), 일반 `EvalBaseline` TypedArray/DSP 워크로드 **2–15×+**.

#### C-3. RegExp JIT 인라인 인터럽트 + Multi-Literal Teddy SIMD (`carbon` #8)
- `qjs_rt_lre_check_timeout` C import 호출을 `OffCtxInterruptCounter` 메모리 직접 감소로 인라인화 + 유한 alternation(`(a|b|c)`)용 `v128` `i8x16.swizzle` 2-nibble Teddy 프리필터 추가.
- **기대 효과**: `RegExp` **1.35–1.7×** (`15.1 ms` → `~9–11 ms`).

#### C-4. Closure 생성 Fast Path & `var_ref` 제약 해제 (`fable` #7 + `carbon` #5)
- `js_closure`(`quickjs.c:17834–17882`)의 3회 generic property define(`length`/`name`/autoinit `prototype`)을 realm별 final function shape 캐시로 단일 채움(164 ns → ~55 ns), callee가 `sf->var_refs`를 자체 프레임에 확보하면 `VarRefCount > 0` 함수도 direct call 허용.

---

### Phase D — 조건부 심화 / Upstream 항목 (Phase A–C 실측 재평가 후 결정)

1. **Escape 객체용 Wasm 인라인 Slab Alloc/Free (`fable` #8, `L`)**: A-4(Escape Analysis 실가동)로 non-escape 할당을 먼저 제거한 뒤에도 `EarleyBoyer`·`RayTrace`·`Splay`의 escaping `new`(25–32 ns)가 지배적일 때만 `JSArenaState` freelist pop 인라인화 검토(`MemoryLimit`/`LeakCheck`/GC 회계 리스크 높음).
2. **`wasmtime.InstancePre` 재사용 (`astra` #7, `M`)**: `wasmtime-pure-go@v0.51.0`의 `InstancePre`로 `NewRuntime`의 import resolution 일부 절감 (`NewRuntime` 1.02–1.10×; `Store.Close` 37%는 별도).
3. **고정 Signature Host Callback Trampoline (`astra` #8 + `carbon` #8, `L`, upstream)**: `GoCall`(`2.67 ms`/10k)의 남은 3 allocs/call은 `purego@v0.11.2/syscall_unix.go` + `wasmtime-pure-go@v0.51.0/ext.go` 내부이므로 upstream 수정 또는 Go-side batch API로 접근 (`fable`·`astra` 공통 확인).
4. **TypeScript AST Type Hints 시딩 (`docs/backlog.md`, `carbon` QW)**: TS 파일의 `: number` / `: Int32Array` 어노테이션을 Tier 1 초기 `ValHint`로 시딩해 콜드 스타트 루프 가속(Octane은 plain JS라 별도 TS 벤치마크 대상).

---

## 4. 구조적 한계 및 비추천 항목 (3개 모델 공통 Anti-Recommendations)

1. **Moving / Generational (Copying) GC 도입 — 비추천 (구조적 차단)**
   - NaN-boxed `JSValue`의 raw 선형 메모리 포인터가 Wasm `i64` 로컬(호스트 CPU 레지스터/네이티브 스택)에 직접 상주합니다. Wasm 스펙상 호스트나 C 런타임이 실행 중인 Wasm 스택을 스캔해 포인터를 relocate할 수 없으며, 모든 로컬을 선형 메모리 shadow stack으로 스필하면 Wasm 레지스터 성능 이점이 소멸합니다. 할당 비용은 **Escape Analysis(A-4) + Object Literal 단일 블록화(A-5)**로 할당 자체를 줄이는 편이 압도적으로 유리합니다.
2. **Full Tracing JIT / 임의 바이트코드 PC로의 Mid-Function OSR Deopt — 비추천 (ROI 악화)**
   - Wasm은 코드 패칭·비구조적 점프·머신 프레임 접근이 불가능합니다. 모든 가드 지점에 live PC/stack/RC state-map을 두면 Wasm 바이너리와 Cranelift 컴파일 시간이 폭증합니다. 현재의 **Pure-Prefix `JS_UNINITIALIZED` 함수 재실행 + 루프 단위 버저닝(`loopver.go`) + 좁은 범위의 lazy `JSStackFrame`** 모델이 Wasmtime 아키텍처의 최적 균형점입니다.
3. **Deferred Reference Counting (DRC) / ZCT 전면 도입 — 비추천**
   - `borrow.go`·`typeinfo.go`·인라인 non-atomic RC(`~1–2 ns`)가 이미 대부분의 RC 오버헤드를 제거했으며, ZCT 도입은 `js_free_value_rt` 즉시 해제의 L1 캐시 지역성과 `MemoryUsage()`/프록시 수명 결정성을 훼손합니다.
4. **Inliner 크기/깊이 한도(`maxInlineInsts=64`, `depth=2`) 단순 상향 — 비추천**
   - Cranelift 레지스터 스필만 증가합니다. 현재 인라이닝 실패의 진짜 원인은 크기 제한이 아니라 **Cold-IC 기각(B-2), C builtin 거부(B-1), `OpInstanceof` 미지원(A-3), `ClosureVars` 차단(B-2)**입니다.
5. **`NewRuntime`(`44.2 µs`)의 Wasmtime 내부 인스턴스화 우회 — 비추천**
   - 이미 `v8go`(`478 µs`) 대비 **10.8× 빠르며**, 남은 비용의 ~75%는 Wasmtime `Store` 생성·해제 고유 비용입니다. 초저지연 요청 격리는 `Pool` + `WithSnapshotReset`(`InPlaceRestore` `30.5 µs`)이 정석입니다.
6. **Tier 2 수치 커널 / SIMD 추가 투자 — 후순위**
   - `FloatMath100k`는 이미 V8과 동률(`70.8 µs`), `Trig100k`는 `WithFastMath()`로 V8 대비 2.3×, `NavierStokes`는 V8과 2.0× 격차까지 좁혀져 한계효용이 낮습니다.

---

## 5. 권장 착수 순서 및 기대 누적 효과

1. **즉시 (1차 패치)**: `A-1` (P0 length 버그) → `A-2` (`string.length`) → `A-3` (`instanceof` IC) → `A-4` (`SpecCtorTarget` 배선 + Escape Analysis 실가동) → `A-5` (Object literal fused alloc) → `A-6` (Interrupt coarsening + peephole)
2. **2차 패치**: `B-1` (C Builtin Intrinsics) → `B-2` (Cold-IC uncommon trap + 다형 Direct ABI + 읽기 전용 `ClosureVars`/Call-Site IC)
3. **3차 패치**: `C-1` (`loopver` `specI32` 구간 증명·비별칭·필드 승격) → `C-2` (자동 Tier 2 SIMD128 승격 & `TieredConfig.FastMath` 배선) → `C-3` (RegExp 인라인 timeout + Teddy SIMD) → `C-4` (Closure 생성 fast path)

**예상 누적 효과 (Phase A–C 완료 시, Octane 2.0 `qngg-aot` 추정)**:
- `EarleyBoyer`: `39.8 ms` → `~16–22 ms` (**1.8–2.5×**)
- `RayTrace`: `7.19 ms` → `~2.5–4.5 ms` (**1.6–2.8×**)
- `DeltaBlue`: `1.18 ms` → `~400–650 µs` (**1.8–3.0×**)
- `Richards`: `532 µs` → `~350–430 µs` (**1.25–1.5×**)
- `Splay`: `882 µs` → `~450–650 µs` (**1.35–1.95×**)
- `Crypto`: `8.09 ms` → `~4.0–5.8 ms` (**1.4–2.0×**)
- `RegExp`: `15.1 ms` → `~9–11 ms` (**1.35–1.65×**)
- `NavierStokes`: `3.67 ms` → `~2.0–2.6 ms` (**1.4–1.8×**)
- **Octane 2.0 기하평균**: `goja` 대비 `13.7×` → **`~22–28×`**, V8 대비 격차 `10.3×` → **`~5–6.5×`**대 진입 기대.
