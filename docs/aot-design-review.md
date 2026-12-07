# `aot` 패키지 아키텍처 및 설계 심층 리뷰 보고서

- **검토 대상**: `github.com/ironpark/qngg/aot` (`aot/aot.go`, `aot/analyze.go`, `aot/bytecode.go`, `aot/codegen.go`, `aot/wasm_emit.go`, `aot/opcodes_gen.go`, `aot/aot_test.go`)
- **기준 커밋**: `a0600a8` (`Add pure-Go JavaScript bytecode to WebAssembly AOT compiler package`)
- **검토 방법**: 3개 독립 리뷰 결과를 교차 검증·중복 제거하여 병합
  - **AGY (`gemini-4-neon`)**: 소스 전수 정적 설계·보안·시맨틱 검토
  - **Fable (`claude-fable-5-2`)**: `go test -overlay`로 실제 QuickJS 인터프리터 vs AOT 런타임 재현 검증
  - **Astra (`gpt-6.2-astra`)**: 번들 `qjs.wasm` 메모리 실행 바이트코드 대조 + `qjswasm/quickjs/quickjs.c` / Wasmtime 바인딩 대조

---

## 요약 및 판정

> **종합 판정**: 현재 상태의 `aot` 패키지는 **프로덕션 환경에서 `Attach`를 투명한 QuickJS 대체 경로로 사용하기에 이릅니다.**  
> 정상적인 JavaScript 코드에서도 조건식 배열 선택, 가변 전역 변수, 배열 별칭/호출 경계 write-back, boolean/`undefined`/`NaN` 경계 처리, `%`·`|0`·`**`·`Math.round` 등에서 인터프리터와 **조용히 다른 결과(silent wrong result)** 가 발생합니다. 또한 공개 API인 `ParseBytecode`/`CompileBytecode`의 입력 검증 부재와 `CacheDir`의 네이티브 코드 역직렬화 신뢰 경계는 배포 전 반드시 해소해야 합니다.
>
> 반면 **통제된 순수 수치 커널에 대한 `Call`/`CallWith` 직접 호출**은 아키텍처 기반(구조화 CFG + Wasmtime Cranelift)이 견고하므로, 아래 P0·P1 결함을 해소하면 실전 투입이 가능합니다.

### 심각도별 항목 요약

| 등급 | 범위 | 항목 수 | 핵심 리스크 |
| --- | --- | ---: | --- |
| **P0** | 정확성(Soundness) 및 신뢰 경계 | 10 | 정상 JS에서 잘못된 계산 결과, 선형 메모리 OOB 덮어쓰기, 신뢰되지 않은 `.cwasm` RCE 경계 |
| **P1** | 입력 검증, 메모리 상한, 리소스·수명주기 | 8 | 악성 바이트코드로 OOM/스택 오버플로/Go 패닉, 무제한 메모리 증가, 트랩 후 힙 누수, 인터럽트/Attach 수명주기 결함 |
| **P2** | QuickJS-NG 대비 JS 시맨틱 불일치 | 9 | `%`·`|0`·`**`·`Math.round` 반례, 미초기화 `var`/TDZ, TypedArray 비정수 인덱스, 일반 Array/바인딩 정체성 |
| **P3** | 성능, 커버리지, API 인체공학, 테스트 공백 | 4 | 고정 창 파라미터 추론 한계, `Attach` 원소별 `SetIndex` 병목, API 상태 구분 미흡, 차등 퍼징 부재 |

*표기: `[재현]` = 실제 실행으로 확인, `[소스 대조]` = QuickJS-NG C 소스/`qjs.wasm` 바이트코드 대조 확인, `[정적]` = 코드 정적 분석.*

---

## P0 — 정확성(Soundness) 및 신뢰 경계 결함

### P0-1. `Attach`가 JS 타입과 호출 규약을 지워 의미가 바뀜 `[재현]`
- **발견**: AGY, Fable, Astra
- **위치**: `aot/aot.go:592-612, 695-768`, `aot/codegen.go:382-387, 944-949`, `aot/analyze.go:724-728, 774-775`
- **현상**: 모든 AOT 함수의 인자·반환값이 `float64` 하나로 평탄화되어 다음 정상 JS 코드가 인터프리터와 다르게 동작합니다.

| JS 예제 | QuickJS 인터프리터 | `Attach` 후 |
| --- | --- | --- |
| `function isPos(x){return x>0}; isPos(1) === true` | `true` | `false` (`number 1` 반환) |
| `function f(x){ if (x>0) return 1 }; f(-1)` | `undefined` | `NaN` |
| `function f(a,b){return a+b}; f(1)` | `NaN` | `1` (누락 인자를 `0`으로 채움) |
| `add("1", 2)` | `"12"` | `3` |
| `f(NaN)`, `f(Infinity)` | 정상 계산 | `Error: cannot convert JS NaN to Go` 예외 (`functojs.go` 변환 거부) |
| `(a > 0) === 1` (함수 내부) | `false` | `true` |
| 초과 인자 `f(1, 2, 3)` (4+ 숫자 또는 슬라이스 경로) | 무시 | `TypeError` |

- **수정 방향**:
  1. 분석 단계에서 함수별 반환 타입 종류(`number` / `boolean` / `undefined`)를 추론해 혼합이면 스킵하고, 경계에서 원래 JS 타입으로 복원합니다.
  2. `Attach`는 원본 JS 함수를 보관하는 **가드 래퍼**로 교체하여, 인자 개수·값 타입(`typeof === "number"`, 지원 `Float64Array` 등)이 AOT 전제에 맞을 때만 Wasm을 호출하고, 아니면 원본 JS 함수로 폴백합니다.
  3. 숫자 인자는 `functojs.go`의 `func(float64)` 대신 `*qngg.Value` 기반 raw 바인딩으로 받아 `NaN`/`Infinity`가 예외 없이 통과하게 합니다.

### P0-2. CFG 합류점에서 TypedArray 정체성(`taSlot`/`taIsArg`) 소실 `[재현]`
- **발견**: Fable, Astra
- **위치**: `aot/analyze.go:683-709`, `aot/codegen.go:293-308, 748-753`
- **현상**: `symStacksCompat`가 `kind`/`ta`/`name`만 비교하고 `taSlot`/`taIsArg`를 비교하지 않습니다. 합류 블록은 먼저 방문한 선행 블록의 슬롯만 고정 사용합니다.
  - 예: `function pick(a, b, flag) { const n = a.length + b.length; const c = flag ? a : b; return c[0]; }` → 인터프리터 `1, 2`, AOT `2, 2`.
- **수정 방향**: 합류 시 출처가 다른 TypedArray를 스택 깊이별 `(ptr, len)` Wasm 로컬에 실체화(materialize)하거나, `taSlot`/`taIsArg`가 불일치하면 해당 함수를 스킵합니다.

### P0-3. 임시 TypedArray 슬롯 공유 및 인자 평가 중 별칭 덮어쓰기 `[재현]`
- **발견**: Fable, Astra
- **위치**: `aot/codegen.go:101-105, 293-305, 757-761, 883-894`
- **현상**:
  1. 함수당 임시 TypedArray 로컬 쌍(`tempTAPtr`, `tempTALen`)이 하나뿐입니다. `len2(new Float64Array(3), new Float64Array(5))` 호출 시 두 번째 생성자가 첫 번째 인자의 `(ptr, len)`을 덮어써 `305` 대신 `505`를 반환합니다.
  2. 지역 변수 참조를 값(`ptr, len`)이 아닌 슬롯 번호(`taSlot`)로 스택에 보관하므로 `g(a, (a = b))`처럼 두 번째 인자 평가 중 `a`가 재대입되면 첫 번째 인자까지 `b`로 바뀝니다.
- **수정 방향**: 피연산자 스택 깊이별로 `(ptr, len)` Wasm 로컬을 할당해, TypedArray를 스택에 push하는 시점에 `(ptr, len)` 값을 직접 복사합니다.

### P0-4. 로컬 변수 타입(`varTA`)의 소급 적용 및 `set_arg`/`set_loc` 타입 혼합 미검증 `[재현]`
- **발견**: AGY, Fable, Astra
- **위치**: `aot/analyze.go:857-875, 899-942`, `aot/codegen.go:493-496, 560-569`
- **현상**:
  1. `simPutLoc`이 숫자 저장을 기록하지 않아 `number → TypedArray` 재대입을 허용하고, `emitGetLoc`은 시뮬레이션 완료 후 최종 `plan.varTA`를 모든 읽기에 소급 적용합니다.
     - 예: `let x = n; let z = 100; if (x + 1 > 50) return 7; x = new Float64Array(2); return x.length;` → `x`가 `varTA`에 등록되어 앞쪽 `x + 1`이 엉뚱한 이전 스택 슬롯(`100`)을 읽어 `conf(1)`이 `2` 대신 `7`을 반환합니다.
     - 유사 패턴에서는 잘못된 Wasm이 생성되어 **모듈 전체 `Compile`이 실패**합니다.
  2. `op_set_arg`와 `op_set_loc`은 `ParamFloat64Slice`/`varTA` 여부를 검사하지 않아 `return (a = x) + 1`에서 i32 포인터 로컬에 f64를 써 모듈 전체 Wasm 검증이 실패합니다.
- **수정 방향**: 모든 로컬·인자의 타입 상태를 블록별 고정점(fixpoint)까지 계산하고, `put_*`/`set_*` 모두 동일한 타입 일관성 규칙을 적용하며(혼합 시 스킵), emitter는 시뮬레이션이 확정한 명령어별 스택 타입을 그대로 소비해야 합니다.

### P0-5. 혼합 타입 스택의 `swap`에서 숫자 슬롯 미이동 `[소스 대조]`
- **발견**: Astra
- **위치**: `aot/analyze.go:824-831`, `aot/codegen.go:447-459`
- **현상**: 분석기는 `[vkNum, vkTA/vkFuncRef]` 조합의 `op_swap`을 허용하지만, emitter는 `stk[n-2].kind == vkNum && stk[n-1].kind == vkNum`일 때만 Wasm 로컬을 교환합니다. 한쪽만 `vkNum`이면 심볼릭 스택 위치는 바뀌지만 실제 `f64` 값이 목적지 `stkLocal`로 복사되지 않아 이전 쓰레기 값을 읽게 됩니다.
- **수정 방향**: 양쪽 중 한쪽만 `vkNum`이어도 새 스택 슬롯으로 `local.get`/`local.set` 복사(또는 P0-3과 함께 모든 스택 슬롯에 일관된 물리 로컬 매핑 적용)해야 합니다.

### P0-6. 전역/모듈 상수 추출(`extractConstGlobals`) 오동작 `[재현]`
- **발견**: AGY, Fable, Astra
- **위치**: `aot/analyze.go:358-438`, `aot/codegen.go:806-810`
- **현상**:
  1. 스크립트의 `let X = 5`도 `op_put_var_init`을 생성합니다. `root.Insts`에만 `op_put_var`가 없으면 상수로 오인하므로, 다른 함수 안에서 `X = 9`로 변경해도 AOT 함수가 영원히 `5`를 반환합니다.
  2. 초기화 값을 `root.Insts[i-1]`(직전 1개 명령어)로만 판정하므로 `const X = cond ? 1 : 2` (`cond == true`)나 `const X = a || 5` (`a = 7`)에서 분기 합류를 무시하고 마지막 분기 상수(`2`, `5`)를 박아버립니다.
  3. 조건부 블록 스코프 `if (flag) { const K = 1; }`도 `VarDefs.IsConst`가 참일 수 있어 전역 상수로 오인됩니다.
- **수정 방향**: `define_var` 플래그(`DEFINE_GLOBAL_LEX_VAR` / `JS_PROP_WRITABLE`) 및 모듈 최상위 스코프(`scope_level == 0`)로 진짜 `const` 바인딩만 식별하고, 모든 도달 경로가 단일 상수로 귀결되는 기본 블록 초기화(합류·조건 분기 없음)만 인라인해야 합니다.

### P0-7. 외부 슬라이스 Write-back 누락 및 동일/중복 배열 별칭 파괴 `[재현]`
- **발견**: AGY, Fable, Astra
- **위치**: `aot/analyze.go:280-285, 876-882, 1063-1065`, `aot/aot.go:527-583, 733-764`
- **현상**:
  1. **로컬 별칭 누락**: `function g(a) { const b = a; b[0] = 9; return a.length; }`에서 `simPutLoc`이 `taIsArg`를 전파하지 않아 `writesArg == false`가 되고, 호출자 배열에 쓰기가 반영되지 않습니다.
  2. **호출 간 전파 누락**: `function fillTwice(a) { fill(a, 1); return a.length; }`에서 `fillTwice` 자체에 `put_array_el`이 없어 `writesArg == false`가 되고 write-back이 누락됩니다.
  3. **동일/겹치는 배열 중복 전달**: `function f(a, b) { a[0] = 7; return b[0]; }`에 같은 배열 `x`를 `f(x, x)`로 넘기면 `CallWith`/`Attach`가 선형 메모리에 별도 복사본을 두 개 만들어 `b[0]`이 이전 값을 읽고, write-back 시 뒤쪽 복사본이 앞쪽 쓰기를 덮어씁니다.
- **수정 방향**:
  - 로컬 별칭 및 호출 그래프(call graph) 전체로 인자별 쓰기 효과(`writesParam[i]`)를 고정점 전파합니다.
  - `CallWith`/`Attach`에서 동일 backing slice(포인터 범위 겹침 검사)가 두 인자로 들어오면 단일 선형 메모리 영역을 공유하거나(Go `[]float64` 슬라이스 헤더 주소 비교), 겹치는 JS TypedArray 뷰는 원본 JS로 폴백합니다.

### P0-8. `new TypedArray(n)` 32비트 오버플로 및 `memory.grow` 실패 무시 `[재현]`
- **발견**: AGY, Fable, Astra
- **위치**: `aot/codegen.go:971-1020, 1029-1037, 1062-1070`, `aot/aot.go:614-628`
- **현상**:
  1. `emitAllocTypedArray`에서 `len << shift`, `ptr + byteLen + 7`, `(end + 65535) >> 16`이 모두 `i32`로 계산됩니다. `new Float64Array(536870913)`에서 `<< 3`이 오버플로해 `byteLen = 8`이 되지만 `tempTALen`에는 원래 길이(`536870913`)가 남아 경계 검사를 통과하고, **같은 Wasm 인스턴스의 다른 배열이나 `CallWith` 호출자 슬라이스를 임의로 읽고 덮어씁니다.**
  2. `memory.grow` 반환값(`-1` = 실패)을 `wDrop`으로 버리고 `__heap`을 먼저 갱신합니다.
  3. Go 측 `writeFloat64Slice`도 `end == 1<<32` (정확히 4 GiB)일 때 `uint32(end)`가 `0`으로 좁혀집니다.
- **수정 방향**: 길이·바이트 크기·끝 주소를 `i64`/`uint64`로 검사(음수·비유한·상한 초과 시 트랩/RangeError)하고, `memory.grow` 결과가 `-1`이면 `unreachable`로 즉시 트랩하며 grow 성공 후에만 `__heap`을 갱신합니다.

### P0-9. `BC_VERSION 29` 포맷 디코딩 오류 (ZigZag, Latin-1, Tagged Template) `[재현 / 소스 대조]`
- **발견**: Fable (Latin-1, template 재현), Astra (ZigZag, Latin-1, template 소스 대조)
- **위치**: `aot/bytecode.go:255-285, 307-329, 345-346, 378-379, 397-409`, `qjswasm/quickjs/quickjs.c:8040-8044, 38787-38796, 39020-39025`
- **현상**:
  1. **`BC_TAG_INT32` ZigZag 오해독**: QuickJS-NG는 `BC_TAG_INT32`를 ZigZag-encoded ULEB128(`(v >> 1) ^ -(v & 1)`)로 저장하는데 `bytecode.go`는 표준 SLEB128로 읽습니다. 상수 풀의 `-1`이 `+1`로 잘못 디코딩됩니다.
  2. **좁은 문자열 Latin-1 미변환**: QuickJS의 8비트 문자열은 UTF-8이 아니라 **Latin-1(ISO-8859-1)** 입니다. 이를 그대로 Go `string`으로 쓰면 `function café(){}` 같은 식별자가 잘못된 UTF-8이 되어 Wasm 모듈 검증이 실패합니다.
  3. **`BC_TAG_TEMPLATE_OBJECT` `raw` 객체 누락**: QuickJS `JS_ReadArray`는 `BC_TAG_TEMPLATE_OBJECT`일 때 원소들 뒤에 `raw` 객체를 하나 더 읽습니다. 파일 어딘가에 tagged template(`` tag`a` ``)이 있으면 파싱 스트림이 어긋나 **같은 파일의 정상 함수까지 컴파일 전체가 실패**합니다.
- **수정 방향**: `BC_TAG_INT32`에 ZigZag 디코더를 적용하고, 좁은 문자열을 Latin-1 → UTF-8로 변환하며, `BC_TAG_TEMPLATE_OBJECT`에서 후행 `raw` 객체를 소비하도록 `quickjs.c` writer와 1:1 대칭으로 맞춥니다.

### P0-10. `CacheDir` 네이티브 코드 역직렬화의 신뢰 경계 및 무결성 부재 `[재현]`
- **발견**: AGY, Fable, Astra
- **위치**: `aot/aot.go:165-177, 192-198, 304-325, 684`
- **현상**:
  - `wasmtime.NewModuleDeserializeFile`은 신뢰되지 않은 파일 로드 시 **호스트 네이티브 임의 코드 실행(RCE)** 위험이 있는 unsafe 신뢰 경계입니다.
  - 현재 캐시 키가 충돌 생성이 쉬운 64비트 비암호화 해시(`fnv64a`)이고 OS/Arch·엔진 설정 구분이 약하며, `0o755` 공유 가능 디렉터리의 권한/소유자/심링크 검사가 없습니다.
  - 실제로 모듈 B의 `.cwasm`을 모듈 A 파일명으로 덮어쓰면 A의 메타데이터로 B의 코드를 `CallUnchecked`(시그니처 미검증!)로 실행해 호스트 메모리 안전성까지 깨질 수 있습니다.
- **수정 방향**:
  1. 캐시 키를 `SHA-256(wasmBytes + compiler/engine flags + wasmtime.Version + GOOS + GOARCH)`로 교체합니다.
  2. 캐시 디렉터리 생성 권한을 `0o700`으로 제한하고, 역직렬화 직후 모든 export의 Wasm 타입 시그니처(`FuncType`)와 `memory`/`__heap` 존재 여부를 `m.funcs` 메타데이터와 대조 검증합니다.
  3. API 문서에 `CacheDir`은 반드시 신뢰된 전용 디렉터리여야 함을 명시합니다.

---

## P1 — 입력 검증, 메모리 상한, 리소스 및 수명주기

### P1-1. `ParseBytecode`/`CompileBytecode` 악성·손상 입력 취약점 `[재현]`
- **발견**: Fable, Astra
- **위치**: `aot/bytecode.go:96-185, 231-250, 332-429, 562-664, 721-738`
- **현상**:
  - `atomCount`, `cpool`, `vardefs`, `closureVars`, `ArgCount`를 남은 바이트 수 확인 없이 그대로 `make`에 넘겨 **9바이트 입력으로 1 GiB(최대 64 GiB) 메모리 할당**을 유발할 수 있습니다.
  - `readObject` → `skipArray`/`skipObjectLit`/`readFunction`에 재귀 깊이 제한이 없어 중첩 입력으로 **`fatal error: stack overflow` (recover 불가 프로세스 종료)** 가 발생합니다.
  - 헤더 체크섬을 건너뛰고, root 뒤 잉여 바이트, 잘못된 atom 인덱스, opcode 0(`invalid`), ULEB 폭 초과를 오류 없이 통과시킵니다.
- **수정 방향**: 모든 count/크기 필드를 남은 입력 길이 및 전체 예산(객체·명령어·깊이 한도)으로 제한하고, 체크섬·완전 소비·atom/opcode 유효성을 검증하며 `FuzzParseBytecode`를 추가합니다.

### P1-2. 불완전한 Bytecode Verifier 및 Dead Code 방출 패닉 `[재현]`
- **발견**: AGY, Fable, Astra
- **위치**: `aot/analyze.go:634-694, 849-855`, `aot/codegen.go:62-70, 86-93, 235-243, 262, 286, 307-322, 410-415, 482`
- **현상**:
  - `simulateCFG`는 block 0에서 도달 가능한 블록만 검사하지만, 두 emitter(`emitRange`, `emitDispatcher`)는 미방문(dead) 블록까지 모두 방출해 `stk[:n-1]` 슬라이스 패닉이나 미지원 opcode 방출이 발생합니다.
  - `get_arg`/`get_loc` 인덱스 범위와 실제 최대 스택 깊이가 `fn.StackSize`를 넘지 않는지 검증하지 않아 `argLocal[idx]` out-of-range 패닉이나 scratch 로컬 침범이 가능합니다.
  - 마지막 블록의 fall-through 종료를 차단하지 않아 structured 경로는 `NaN`, dispatcher는 무한 루프 위험이 있으며, `emitBranchTo`/`emitCondBranchTo`는 내부 오류 시 error 반환 대신 `panic`을 호출합니다.
- **수정 방향**: 도달 가능한 블록만 압축(compact)해 방출하고, 모든 피연산자 인덱스·스택 상한·종료 엣지를 분석기에서 검증하며, `emitFunction`은 `panic` 대신 `error`를 반환하도록 바꿉니다.

### P1-3. 단일 함수 문제로 모듈 전체 `Compile`이 실패 `[재현]`
- **발견**: Fable, Astra
- **위치**: `aot/analyze.go:160-170, 272-311`, `aot/wasm_emit.go:189-190`
- **현상**: README의 "unsupported functions are skipped cleanly" 계약과 달리 다음 경우 모듈 전체가 실패합니다.
  - 사용자 함수 이름이 `memory` 또는 `__heap`이면 내부 Wasm export와 충돌합니다.
  - 같은 이름 함수가 3번 선언되면 2번째에서 `active`에서만 지우고 3번째에서 `order`에 다시 넣어 중복 Wasm export 오류가 납니다.
- **수정 방향**: Wasm export 이름을 `f$0`, `f$1` 같은 내부 네임스페이스로 분리해 Go 메타데이터 맵으로 연결하고, 중복 함수명은 `seen` 집합으로 일관되게 처리하며, 필요 시 함수 단위로 검증해 실패한 함수만 `SkippedFunctions()`로 격리합니다.

### P1-4. AOT 선형 메모리 상한 부재 및 루프 내 단명 배열 미회수 `[재현]`
- **발견**: AGY, Fable, Astra
- **위치**: `aot/aot.go:63-74, 240-245`, `aot/wasm_emit.go:216-221`, `aot/codegen.go:57-60, 142-146, 1013-1019`
- **현상**:
  - Wasm 메모리 섹션에 `maxPages`가 없고 Store limiter도 없어 `qngg.Config.MemoryLimit`을 우회해 인스턴스당 최대 4 GiB까지 증가할 수 있습니다.
  - 루프 본문 안의 `new Uint8Array(...)`가 함수 종료 전까지 회수되지 않습니다 (`loopAlloc(20000)` × 8 KiB → 156 MiB 누적). 한 번 커진 선형 메모리는 `Instance.Close()`까지 줄어들지 않습니다.
- **수정 방향**: `aot.Config.MaxMemoryBytes`(또는 `MaxMemoryPages`)를 추가해 Wasm 메모리 최대 페이지 및 `CallWith` 마샬링 예산을 제한하고, 루프 밖으로 탈출하지 않는 로컬 배열은 루프 스코프에서 힙 포인터를 복원(또는 루프 내 할당은 스킵)합니다.

### P1-5. 일반 Wasm 트랩 후 `__heap` 포인터 영구 누수 `[재현]`
- **발견**: AGY, Fable, Astra
- **위치**: `aot/codegen.go:142-147`, `aot/aot.go:504, 560-574, 684-689`
- **현상**: 재귀 스택 오버플로 등 일반 트랩 발생 시 Wasm `emitEpilogue`가 실행되지 않습니다. `Call` 경로에는 `__heap` 복구가 없어 트랩이 반복될 때마다 `__heap`이 영구 증가합니다(재현: `16 → 349,392 → 698,768 → 1,048,144`, 페이지 `4 → 16`).
- **수정 방향**: `execRaw` 진입/종료(`defer`)에서 최상위 호출의 `__heap`을 항상 `initialHeapPtr`로 복원(또는 복구 불가능 트랩 시 인스턴스 폐기 정책 일관화)합니다.

### P1-6. Epoch Interrupter 수명주기 및 컨텍스트 비교 패닉 `[재현 / 정적]`
- **발견**: AGY, Fable, Astra
- **위치**: `aot/aot.go:34-60, 405-438, 630-662`
- **현상**:
  1. `execRaw` 종료 시 `in.interrupt.unwatch()`를 호출하지 않아, 정상 완료된 요청의 `defer cancel()`이 나중에 실행될 때마다 프로세스 전역 `engines[1].IncrementEpoch()`를 불필요하게 호출해 동시 실행 중인 모든 AOT 인스턴스를 깨웁니다.
  2. `if ctx == in.watched` 비교는 비비교 가능(uncomparable) 동적 타입(예: 슬라이스/맵 필드를 가진 커스텀 `context.Context`)을 재사용할 때 **Go 런타임 패닉**을 일으킵니다.
  3. 대형 슬라이스 복사 및 JS write-back 루프 중에는 `ctx.Err()` 확인이 없습니다.
  4. 한 번 인터럽트된 `Instance`는 `in.interrupt.err`가 영구 고정되어 재사용 불가하지만, 직접 호출 경로에서는 `__heap` 리셋 후 재사용 가능하게 하거나 영구 폐기 계약을 문서화해야 합니다.
- **수정 방향**: `execRaw`에 `defer in.interrupt.unwatch()`를 묶어 호출 수명과 감시 수명을 일치시키고, `ctx == in.watched` 비교를 제거하며, 대형 복사 루프는 청크 단위로 `ctx.Err()`를 확인합니다.

### P1-7. `Attach` 부분 설치, 원복 불가, 다중 Runtime 경합 `[정적]`
- **발견**: Fable, Astra
- **위치**: `aot/aot.go:232-235, 459-481, 592-611`
- **현상**:
  - `Attach` 도중 N번째 전역 설정이 실패하면 앞쪽 0..N-1 함수만 교체된 반쪽 상태로 남습니다.
  - `Instance.Close()` 후에도 Runtime에 설치된 JS 함수가 닫힌 Instance를 계속 참조해 호출 시 실패합니다.
  - 같은 `Instance`를 여러 `Runtime`에 `Attach`하는 것을 막지 않아, 서로 다른 고루틴에서 호출하면 공유 Store·`ex.vals` 버퍼·`__heap`에 데이터 레이스가 발생합니다.
- **수정 방향**: `Attach` 전 대상 전역 검증 + 실패 시 롤백, 원본 함수를 복원하는 `Detach` 핸들(또는 `Close` 시 자동 정리/소유권 고정), 단일 `Runtime` 바인딩 가드를 추가합니다.

### P1-8. `Module.Close()` 부재, 캐시 I/O 실패 처리, 메타데이터 장기 보유 `[재현 / 정적]`
- **발견**: AGY, Fable, Astra
- **위치**: `aot/aot.go:79-89, 122-137, 166-200`, `aot/analyze.go:61-67`
- **현상**:
  1. `Module`에 `Close()`가 없어 네이티브 Cranelift 코드 메모리 해제를 GC finalizer에만 의존합니다. 캐시 직렬화/쓰기 실패 시에도 방금 만든 `wasmtime.Module`을 닫지 않고 버립니다.
  2. 읽기 전용 `CacheDir` 등 캐시 I/O 실패 시 컴파일 전체가 실패합니다(캐시는 best-effort여야 함).
  3. `Module.funcs`의 `compiledFuncMeta`가 컴파일 이후 전혀 쓰지 않는 `*FuncBytecode`와 `Insts` 배열을 계속 참조해 메모리를 점유합니다.
- **수정 방향**: 멱등 `Module.Close()` 추가, `compiledFuncMeta`에서 `fn *FuncBytecode` 제거, `CacheDir` 읽기/쓰기 오류는 컴파일 실패 대신 무시(또는 옵션으로 경고)하도록 완화합니다.

---

## P2 — QuickJS-NG 대비 JS 시맨틱 불일치

| # | 영역 | 위치 | 재현 / 반례 | QuickJS | AOT | 수정 방향 |
| --- | --- | --- | --- | --- | --- | --- |
| **P2-1** | `%` (`op_mod`) `[재현]` | `aot/codegen.go:654-666` | `5.5 % Infinity`<br>`-4 % 2`, `-0 % 5`<br>`1e22 % 7` | `5.5`<br>`-0`<br>`4` | `NaN`<br>`+0`<br>`0` | `math.Mod` 호스트 임포트(또는 int32 fast-path + `fmod` 폴백) |
| **P2-2** | `ToInt32`/`ToUint32` 포화 `[재현]` | `aot/codegen.go:966-969, 822-833, 1073-1079` | `Infinity \| 0`<br>`1e20 \| 0`<br>`2**63 >>> 0`<br>`u8[0] = Infinity` | `0`<br>`1661992960`<br>`0`<br>`0` | `-1`<br>`-1`<br>`4294967295`<br>`255` | `\|x\| < 2^63` 범위 확인 후 그 밖(NaN/Inf/초대형 수)은 `0` 또는 `fmod(x, 2^32)` 처리 |
| **P2-3** | `**` / `Math.pow` `[재현]` | `aot/aot.go:359`, `aot/codegen.go:650-653` | `1 ** NaN`<br>`(-1) ** Infinity`<br>`1 ** Infinity` | `NaN`<br>`NaN`<br>`NaN` | `1`<br>`1`<br>`1` | QuickJS `js_pow` 특례(`math.Abs(a) == 1 && (math.IsInf(b, 0) \|\| math.IsNaN(b))` → `NaN`) 래퍼 적용 |
| **P2-4** | `Math.round` `[재현]` | `aot/aot.go:381-391` | `Math.round(0.49999999999999994)`<br>`Math.round(2**52 + 1)` | `0`<br>`4503599627370497` | `1`<br>`4503599627370498` | `f := math.Floor(x); if x - f >= 0.5 { f++ }` (또는 비트 기반 정수 구간 조기 반환) |
| **P2-5** | 미초기화 `var`/TDZ/`undefined` `[재현]` | `aot/analyze.go:721, 739`, `aot/codegen.go:86-94, 386` | `var s; for(...) s+=i; return s`<br>`var x; if(0) x=1; return x`<br>TDZ 전 `let` 읽기<br>`undefined === undefined` | `NaN`<br>`undefined`<br>`ReferenceError`<br>`true` | `3`<br>`0`<br>`0`<br>`false` | 프롤로그에서 미초기화 `var`를 `NaN`으로 초기화; definite init 미증명·TDZ(`get_loc_check`)·`undefined` 비교는 스킵 |
| **P2-6** | `TypedArray` 인덱스·음수 길이 `[재현]` | `aot/codegen.go:971-979, 1022-1085` | `a[NaN]`, `a[-0.5]`, `a[1.5]`<br>`new Float64Array(-1)` | `undefined` (쓰기 무시)<br>`RangeError` | `a[0]`, `a[1]` 읽기/쓰기<br>길이 `0` | `idx == f64.trunc(idx) && idx >= 0 && idx < len` 확인; 생성자에 `ToIndex` 검사 적용 |
| **P2-7** | 일반 `Array`·스푸핑·다른 TypedArray `[재현]` | `aot/aot.go:749-819` | 일반 Array `a[a.length] = v`<br>`sum([1, "2", 3])`<br>`Uint8Array` 전달<br>`constructor.name` 변조 | 길이 확장(`3`)<br>`"123"`<br>`44`<br>원본 타입 유지 | 길이 고정(`2`)<br>`6`<br>변환 오류 throw<br>바이트 오해석 | `Attach` 슬라이스 경로는 내부 brand가 검증된 순수 `Float64Array`만 허용하고 일반 `Array`/접근자/타 TypedArray는 원본 JS로 폴백 |
| **P2-8** | 정적 바인딩 고정·이름 누출·`async`·ESM `[재현 / 소스 대조]` | `aot/analyze.go:337-353, 519-526, 1086-1111`, `aot/bytecode.go:441-579` | `f` 재대입 후 `g(1)`<br>`Math.sqrt` 교체 후 `f(4)`<br>`const h = function inner(){}` 후 `typeof inner`<br>`async function f(){for(;;){}}`<br>`f.length`, `new F()`<br>ESM `export {a as b}` / `Attach` | 재대입 반영<br>교체 반영<br>`undefined`<br>Promise 반환<br>`2`, object<br>모듈 바인딩 | 과거 본문 호출<br>내장 sqrt 실행<br>`function` 누출<br>동기 무한루프<br>`0`, `TypeError`<br>전역 덮어쓰기 | `readFunction`의 `func_kind` 검사로 `async`/generator 제외; `root.Insts`의 최상위 선언 및 모듈 export 표와 연결; ESM에는 `Attach` 거부 또는 전용 API 제공; 정적 바인딩 가정을 문서화하거나 런타임 가드 추가 |
| **P2-9** | 초월함수 ULP 및 스택 트랩 오류 `[재현]` | `aot/aot.go:336-363, 684-690`, `aot/codegen.go:896-902` | `sin+exp+tan+pow`<br>`rec(20000)` | `…9904`<br>JS `RangeError` | `…9906` (1–2 ULP)<br>Wasm backtrace `Error` | 초월함수 ULP 차이 문서화(또는 libm 통일); 스택 트랩을 타입 있는 오류/`RangeError`로 매핑하고 `SetMaxWasmStack` 옵션 노출 |

---

## P3 — 성능, 커버리지, API 인체공학 및 테스트 공백

1. **파라미터 추론 및 지원 범위 한계** `[재현]`
   - `inferParamKinds`가 고정 오프셋(`i+1`/`i+2`/`i+3`)만 검사해 `a[i + 1]`, `a[n - 1]`, 배열을 하위 함수로 전달만 하는 래퍼가 탈락하고, 우연한 패턴에서 오판 위험이 있습니다 (`aot/analyze.go:409-441`). → 스택 피연산자 기반 데이터플로 제약 추론 + 역호출 그래프 worklist로 교체 권장.
   - `a[i] += x`(`to_propkey2`), 화살표/익명 `const f = () => ...`, 기본 매개변수(`is_undefined`), 3인자 이상 `Math.min/max`, 추가 TypedArray(`Float32Array`, `Int16Array`, `Uint16Array`, `Uint32Array`, `Int8Array`), `Number.isNaN`/`Number.isFinite` 등이 스킵됩니다.
   - 스킵된 함수를 호출하는 함수도 연쇄 스킵됩니다(QuickJS 트램펄린 부재).

2. **성능 병목** `[정적]`
   - `Attach`의 `writeBackJSArray`가 원소마다 `v.SetIndex(i, val)`를 호출해 10만 원소 배열이면 Wasm 경계를 10만 번 왕복합니다 (`aot/aot.go:793-801`). → `Float64Array` 바이트 일괄 쓰기(bulk copy) 필요.
   - `CallWith`가 매 호출 원소별 `binary.LittleEndian` 루프로 전체 슬라이스를 복사합니다 (`aot/aot.go:593-605`). → 리틀엔디안 `copy` 최적화 및 읽기 전용 영속 버퍼 API 검토.
   - `Instantiate`마다 `wasmtime.NewLinker`와 `FuncWrap`을 매번 반복 생성합니다 (`aot/aot.go:248`).
   - `op_tail_call`이 일반 `call` + `return`으로 내려가 깊은 자기 꼬리 재귀에서 Wasm 스택을 소모합니다.

3. **API 인체공학** `[재현 / 정적]`
   - 컴파일된 함수가 0개인 모듈을 `Instantiate`한 뒤 `Call`하면 `"aot instance is closed"`라는 잘못된 오류를 반환합니다 (`aot/aot.go:236-238, 656`). → empty / closed / interrupted 상태 분리 필요.
   - `Call`이 `float64`만 반환해 `undefined`와 `NaN`을 구분할 수 없습니다.
   - `Module` 및 `Attach`된 런타임의 동시성 계약과 `qngg.Pool` 연동 패턴 문서화가 부족합니다.

4. **테스트 공백**
   - 현재 `aot_test.go`는 결과를 먼저 `float64`로 변환해 근사 비교(`InDelta`)하므로 JS 타입(`boolean`/`undefined`), `±0`, 1 ULP 차이를 탐지하지 못합니다.
   - 추가 필요 테스트:
     - QuickJS vs AOT **차등 퍼징(differential fuzzing)** (무작위 수치/분기/루프/배열 식의 타입·비트 단위 대조)
     - `FuzzParseBytecode` (잘린/악성/중첩 바이트코드)
     - 비환원 CFG 강제 dispatcher 경로 vs structured 경로 동등성
     - `Attach`의 `boolean`/`undefined`/`NaN`/`Infinity`/문자열/누락 인자/일반 `Array`
     - 배열 별칭, 호출 간 write-back, 동일 슬라이스 중복 전달, 일반 트랩 후 재사용, 메모리 상한, 캐시 실제 hit 여부 및 변조 거부 검증

---

## 정상 동작으로 확인된 항목 (Fable 런타임 검증)

- **구조화 CFG 및 제어 흐름**: `switch`, 중첩 루프의 labeled `break`/`continue`, `do-while`, `&&` 단락 평가가 정상 QuickJS 출력에서 인터프리터와 일치했습니다.
- **스택 오버플로 트랩 안전성**: AOT 내부의 무한/깊은 재귀 트랩이 Go 프로세스를 죽이지 않고 오류로 반환됩니다(단, P1-5 `__heap` 누수는 수정 필요).
- **손상된 캐시 파일 복구**: 깨진 `.cwasm` 파일은 역직렬화 실패 후 자동으로 재컴파일됩니다.
- **`Float64Array.subarray`**: 부분 뷰 읽기·쓰기가 정상 동작했습니다.
- **객체/클래스 메서드 비오추출**: 객체 리터럴 메서드와 클래스 `static` 메서드는 최상위 함수로 잘못 추출되지 않았습니다.
- **Opcode 테이블 무결성**: `aot/opcodes_gen.go`의 `opTable`에 크기 0인 항목이 없습니다.

---

## 권장 수정 로드맵

### Phase 1 — 신뢰 경계, 입력 검증, 크래시 차단 (P0-8/9/10, P1-1/2/3/4/5/6/8)
1. `bytecode.go`: `BC_TAG_INT32` ZigZag 디코딩, Latin-1 → UTF-8 변환, `BC_TAG_TEMPLATE_OBJECT` `raw` 소비, `func_kind` 파싱, 체크섬·완전 소비·남은 바이트 기반 할당 상한·재귀 깊이 제한.
2. `aot.go`: `CacheDir` SHA-256 + OS/Arch 키, `0o700` 디렉터리, 역직렬화 후 export 시그니처 검증, 캐시 I/O best-effort 처리, `Module.Close()`, `execRaw` `defer unwatch()` + `__heap` 리셋 + `ctx == watched` 제거, `Config.MaxMemoryBytes`, empty/closed/interrupted 상태 분리.
3. `codegen.go`: `emitAllocTypedArray` i64 오버플로·상한·`memory.grow == -1` 트랩 검사, 내부 Wasm export 네임스페이스(`f$0` 등), `emitFunction` panic 제거.

### Phase 2 — 분석기·IR 건전성 리팩터링 (P0-2/3/4/5/6/7, P1-2)
1. **시뮬레이션 결과를 IR/메타데이터로 고정해 emitter가 그대로 소비**하도록 구조 변경:
   - 도달 가능한 블록만 압축 방출(dead block 제거) + 모든 인덱스/스택 깊이 검증.
   - 블록별 로컬·인자 타입 고정점 분석 (`put_*`/`set_*` 일관 적용, 혼합 시 스킵).
   - TypedArray를 스택 깊이별 `(ptr, len)` 로컬에 실체화(CFG 합류·다중 생성자·`g(a, (a=b))`·혼합 `swap` 일괄 해결).
2. 데이터플로 기반 `inferParamKinds` + 로컬 별칭·호출 그래프 `writesParam` 전파 + 동일 슬라이스 별칭 처리.
3. `extractTopLevelFunctions` / `extractConstGlobals` 정밀화 (최상위 선언·모듈 export 표·진짜 `const` + 단일 경로 초기화만 허용).

### Phase 3 — JS 시맨틱 정합성 및 `Attach` 가드 래퍼 (P0-1, P1-7, P2-1~9)
1. 함수 반환 종류 추론(`number`/`boolean`/`undefined`) + `Attach` 가드 래퍼(원본 JS 폴백, `NaN`/`Infinity` 허용, 순수 `Float64Array` brand 검증, rollback & `Detach` 핸들, ESM 처리).
2. `%`(`math.Mod`), `ToInt32`(`|x| < 2^63` 가드), `**`(`js_pow` 특례), `Math.round`, 미초기화 `var` `NaN` 초기화, `TypedArray` 정수 인덱스 & `ToIndex` 검증.

### Phase 4 — 성능 최적화 및 차등 퍼징 테스트 (P3)
1. `Float64Array` bulk write-back 및 `CallWith` fast copy, `Linker` 재사용.
2. QuickJS vs AOT 차등 퍼저(`FuzzDifferential`), `FuzzParseBytecode`, 경계값·별칭·트랩·캐시·동시성 회귀 테스트 추가.

---

## 부록: 범위 밖 관찰 사항 (`qngg` 본체)

- Fable 검증 중 기본 `qngg.Config`의 QuickJS 인터프리터에서 `rec(2000)` 재귀를 실행할 때 `QJS_Eval`이 Wasm OOB 메모리 폴트로 Go 패닉을 일으키는 현상이 관찰되었습니다. `aot`와는 무관한 `qngg` 본체(`MaxStackSize` / Wasm 스택 크기 관계) 이슈로 보이며 별도 확인이 필요합니다.
