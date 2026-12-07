# `aot` 패키지 최종 아키텍처 수정안 (Final Remediation Plan)

- **대상 패키지**: `github.com/ironpark/qngg/aot` (및 `qngg` 본체 TypedArray 안전 뷰 최소 확장)
- **기준 커밋**: `a0600a8` (`Add pure-Go JavaScript bytecode to WebAssembly AOT compiler package`)
- **근거 문서**: `docs/aot-design-review.md` (P0 10건 · P1 8건 · P2 9건 · P3 4건 = 총 31건) 및 3개 독립 설계안(Neon, Astra, Fable) 교차 검증·코드베이스 실증 결과 통합
- **목표**: 31개 리뷰 결함과 추가 발견된 6개 경계 결함을 증상 패치가 아닌 **단일 구조 재설계**로 근원 소멸시키고, 즉시 PR 단위로 착수 가능한 단일 확정 명세를 정의한다.

---

## 0. 적용 엔지니어링 원칙

본 최종안의 모든 트레이드오프 판정은 아래 5대 원칙을 엄격히 따른다.

1. **근본 원인 해결 우선 (Prioritize Root-Cause Fixes)**: 방어적 분기 추가나 사후 복구 대신, 버그 클래스 자체가 표현 불가능해지도록 파이프라인·타입·소유권 구조를 교체한다.
2. **더 우월한 해법을 위한 과감한 Breaking Changes (Embrace Breaking Changes)**: 직전 커밋(`a0600a8`)에서 도입된 초기 API의 어색한 하위 호환에 얽매이지 않고, 타입 소실·인스턴스 경합·공격 표면을 원천 제거하는 API로 전면 개편한다.
3. **관용적 Go 설계 (Follow Idiomatic Patterns)**: `internal/` 캡슐화, 값 객체(`Arg`, `Result`), 인터페이스 기반 신뢰 경계(`Cache`), 리소스 소유 핸들(`*Binding`, `*Func`), 멱등 `Close() error`, 표준 `errors.Is`/`errors.As` 체인을 따른다.
4. **기술 부채 제거 최우선 (Prioritize Technical Debt Reduction)**: 이중 스택 시뮬레이터, 미검증 비환원 CFG 디스패처, 리플렉션 브리지, 고정 오프셋 패턴 매칭, 불필요한 외부 C 빌드 산출물 도입을 모두 배제·삭제한다.
5. **의미 있는 검증과 퍼징 집중 (Focus on Meaningful & Fuzz Testing)**: 커버리지 수치용 형식적 단위 테스트를 배제하고, QuickJS-NG 대비 타입·비트 단위(`Object.is`) 차등 퍼징과 악성 바이트코드/변조 코드 퍼징, 상태 전이 불변식 검증에 집중한다.

---

## 1. 아키텍처 의사결정 매트릭스 (Decision Record)

Neon, Astra, Fable 세 제안서가 분기한 10개 핵심 쟁점에 대해 저장소 실제 코드(`go.mod`, `value.go`, `functojs.go`, `snapshot.go`, `pool.go`, `qjswasm/helpers.c`, `qjswasm/qjswasm.cmake`, `wasmtime-pure-go v0.51.0`)를 대조하여 **단일 최종 결정**을 확정한다.

| # | 핵심 쟁점 | Neon 제안 | Astra 제안 | Fable 제안 | **최종 확정 결정 및 근거** |
| --- | --- | --- | --- | --- | --- |
| **D1** | **패키지 구조 및 `ParseBytecode` 공개 여부** | 단일 `aot` 패키지 유지, `ParseBytecode`에 `ParserLimits`만 추가해 공개 유지 | `ParseBytecode`를 진단 전용 읽기 전용 `*Image`로 교체 | `ParseBytecode` 및 바이트코드 공개 타입 6종 **전면 삭제**, `aot/internal/{qjsbc,ir,unit,wasmgen}` 분리 | **Fable 채택 (`ParseBytecode` 삭제 + `internal/` 분리)**.<br>`FuncBytecode.CPool []any`·`Inst` 공개는 QuickJS 내부 포맷을 API에 고정해 short opcode 정규화를 가로막고 공격 표면(P1-1)만 넓힌다. `CompileBytecode`만 공개 진입점으로 유지하고 디코더 퍼징은 `internal/qjsbc`에서 직접 수행한다. |
| **D2** | **중간 표현(IR) 아키텍처** | 스택 깊이별 물리 로컬(`stkF64[d]`, `stkTAPtr[d]`) 실체화 IR + `irMoveSlot` | 블록 파라미터(`Block.Params`, `Edge.Args`) 기반 SSA IR | **Braun 알고리즘 기반 타입 SSA IR** + 독립 `ir.Verify` 패스 + 임계 간선 분할 병렬 복사 | **Fable/Astra 통합 채택 (명시적 타입 SSA IR + `ir.Verify`)**.<br>스택 실체화 IR(Neon)은 여전히 `dup`/`swap`/`nip`마다 로컬 복사 코드를 내야 하지만, SSA IR에서는 스택 조작이 빌더의 추상 `[]*ir.Value` 포인터 순열일 뿐 **방출 명령어가 0개**다(P0-5 원천 소멸). 또한 로컬 재대입(P0-4), 임시 슬롯 덮어쓰기(P0-3), 분기 합류(P0-2), 별칭 기원 추적(P0-7), 제약 기반 파라미터 추론(P3-1)이 단일 SSA def-use 그래프 위에서 일관되게 해결된다. |
| **D3** | **비환원(Irreducible) CFG 디스패처 유지 vs 삭제** | `emitDispatcher` 유지 (dead block 수정) | `emitDispatcher` 유지 + structured 경로와 3자 차등 테스트 | **`emitDispatcher` 완전 삭제**, 비환원 CFG는 `SkipIrreducibleCFG`로 스킵 | **Fable 채택 (`emitDispatcher` 및 `pcLocal` 완전 삭제)**.<br>JS에는 `goto`가 없으므로 지원 범위(예외·제너레이터 제외) 내 정상 JS 컴파일 결과는 항상 환원 가능하다. 조작된 바이트코드에서만 도달하는 두 번째 백엔드를 유지하는 것은 순수 기술 부채이자 버그 온상(P1-2, P3-4)이다. |
| **D4** | **JS 런타임 결합 API 및 실행 훅 방식** | `(*Instance).Attach(rt)` 유지, Go `qngg.Function` 래퍼 + `QJS_NewGoFunction` C 생성자 확장 | 전역 교체 폐지, `quickjs.c::JS_CallInternal`에 C VM 훅 직접 패치 + `EvaluatedScript` 핸들 | `(*Instance).Attach` 삭제 → **`(*Module).Bind(rt, cfg) (*Binding, error)`** (전용 `Instance` 내부 소유) + **경량 JS 가드 래퍼 + raw Go `qngg.Function` (`BAIL` 폴백)** | **Fable 채택 + Astra의 디스크립터 안전성 보강 (`Module.Bind` + JS 가드 래퍼)**.<br>① `Module.Bind`가 전용 `Instance`를 내부 생성·소유하므로 **다중 Runtime 간 `Instance` 공유 데이터 레이스(P1-7)가 타입 수준에서 불가능**하다.<br>② `quickjs.c` 코어를 패치하는 Astra안은 업스트림 QuickJS-NG 벤더 무결성과 `Snapshot`/`Restore`(`snapshot.go:100`) 경계를 침범한다.<br>③ 시그니처별 소형 JS 래퍼는 C 수정 없이 `new.target`(`Reflect.construct`), `f.length`, `f.name`, `this`/`arguments`를 완벽히 보존하며, 타입 불일치(`add("1",2)`, 누락 인자)를 Wasm 호스트 경계 진입 전에 JS 내부에서 즉시 폴백한다. |
| **D5** | **수치·초월함수 런타임 (`aotrt.wasm` vs Pure-Go 공유 Linker)** | 엔진 단위 `FuncNewUnchecked` 공유 Linker + Go `math.*` / 인라인 Wasm | `Exact`(초월함수 스킵) / `HostMath`(직접 호출 전용) 이중 모드 | `wasi-sdk`로 별도 C 파일 빌드한 `aotrt.wasm` 임베드 + `Linker.DefineInstance` 연결 | **Neon 기반 + Astra 옵션 결합 채택 (Pure-Go 엔진 공유 `FuncNewUnchecked` Linker + 인라인 Wasm 고속 경로 + `Config.StrictTranscendentals` 옵션). `aotrt.wasm` 기각**.<br>*실증 근거*: ① `wasmtime-pure-go`의 `Linker.DefineInstance`는 `Store` 종속 인스턴스를 바인딩하므로 엔진 단위 불변 `Linker` 공유가 깨지고 `Instantiate`마다 추가 Wasm 인스턴스 비용이 든다. ② `Makefile:29-46` 확인 결과 C→Wasm 재현 빌드는 Linux 컨테이너(`wasi-sdk 34`)가 필수이며 `quickjs.c` static 함수 복제는 드리프트 부채를 만든다. ③ `%`(`math.Mod`는 IEEE-754 정의상 반올림 오차가 0이므로 모든 플랫폼에서 비트 일치), `ToInt32`, `Math.round`(순수 인라인 Wasm), `**` 특례는 **Pure-Go/인라인 Wasm만으로 100% 0-ULP 비트 일치**한다. 초월함수 1~2 ULP 차이까지 불허하는 호출자를 위해 `StrictTranscendentals: true`(해당 함수 스킵 후 QuickJS 실행)만 제공하면 외부 C 산출물 없이 두 요구를 모두 충족한다. |
| **D6** | **`qngg` 본체 수정 범위** | `QJS_GetTypedArrayInfo` + `Value.WriteBytes` + `QJS_NewGoFunction` 수정 | `quickjs.c` VM 훅 + `EvalScript` + bulk bridge 대규모 확장 | `qngg.Value`에 TypedArray brand 확인 및 뷰 메서드 1건 추가 | **메모리 안전한 최소 `qngg` 확장 채택 (`TypedArrayKind`, `Value.TypedArrayInfo`, `ReadTypedArrayBytes`, `WriteTypedArrayBytes`)**.<br>`qjswasm/helpers.c`에 20줄 `QJS_GetTypedArrayInfo`(내부 `JS_GetTypedArrayType` + `JS_GetTypedArrayBuffer` 호출, JS getter 실행 0회)와 `qjswasm.cmake` export 1줄만 추가한다. Fable의 `TypedArrayView.Data []byte`처럼 Wasm `UnsafeData` 슬라이스를 외부로 직접 노출하면 `memory.grow` 시 댕글링 포인터 위험이 있으므로, 주소 스팬 메타데이터(`BufferAddr`, `ByteOffset`, `ByteLen`) 조회와 안전한 일괄 `copy` 메서드로 캡슐화한다. |
| **D7** | **미초기화 `var`, TDZ, 혼합 반환, OOB `a[i]` 처리** | 프롤로그 `NaN` 초기화(단순 변수), 합류 충돌 스킵, OOB 탈출 시 `trapDeopt` | 내부 다중 반환 ABI `(i32 tag, i64 bits)`로 런타임 태그 유니온 전면 지원 | **단형(Monomorphic) SSA 타입 격자(`TNumber`/`TBool`/`TUndef`/`TUninit`/`TArray`) + 엄격 `OpPhi` 동질성 + `OOBNaN`/`OOBBail` 이원화** | **Fable 채택 (단형 SSA 격자 + 엄격 `OpPhi` + `OOBNaN`/`OOBBail`)**.<br>① 미초기화 `var s`를 `NaN`으로 초기화하면 `n=0`일 때 `undefined` 대신 `NaN`을 반환해 틀린다. `OpPhi(TUndef, TNumber)`를 `SkipTypeConflict`로 스킵하면 정확성과 커널 단순성을 동시에 얻는다.<br>② `(i32 tag, i64 bits)` 태그 유니온(Astra)은 모든 수치 호출·로컬에 분기 오버헤드를 강제한다.<br>③ `a[i]` OOB 읽기는 모든 소비처가 `ToNumber`/`ToBool` 문맥(`undefined`와 `NaN`의 관찰 결과가 완전히 동일)이면 인라인 `NaN`(`OOBNaN`), 반환·동등비교·인자 전달 등 `undefined`가 관찰 가능한 문맥이면 `OOBBail`로 처리해 `Bind`에서는 무부작용 원본 재실행, 직접 `Func.Call`에서는 `*TrapError{Kind: TrapOutOfBounds}`를 반환한다. |
| **D8** | **Go 직접 호출 API 형태** | `in.Call(ctx, name, ...any) (Result, error)` + `CallFloat64` / `CallBool` | `in.Call(ctx, name, ...Arg) (Result, error)` | 사전 해석 핸들 `in.Func(name) (*Func, error)` + `fn.Call(ctx, ...Arg)` + `fn.CallFloat64` | **Fable + Neon 장점 결합 (`*Func` 핸들 기반 `Call(...Arg)` / 무할당 `CallFloat64` / `CallBool` + 편의 래퍼 `in.Call`)**.<br>`...any` 박싱과 매 호출 문자열 맵 조회를 핫패스에서 완전히 제거한다. 반환 타입명은 `qngg.Value`와의 혼동을 막기 위해 `aot.Result`로 확정한다. |
| **D9** | **네이티브 캐시 신뢰 경계 설계** | `Config.CacheDir string` 유지 + SHA-256 + `0o700`/`Lstat` + ABI 검증 | `NativeCache{Dir, AuthKey [32]byte}` (비밀키 HMAC 강제) + 인메모리 역직렬화 | **`Config.Cache Cache` 인터페이스 + `NewDirCache(dir, opts...)`** (`"QAOT1"` 봉투, 인메모리 `NewModuleDeserialize`, Unix `0o700`/UID/`Lstat`, `WithHMACKey` 옵션, ABI 검증, best-effort) | **Fable 채택 (`Config.Cache` 인터페이스 + `NewDirCache`)**.<br>`CacheDir string` 필드는 암묵적 RCE 신뢰 경계를 숨긴다. 반면 로컬 단일 사용자 Unix 환경에서까지 외부 32바이트 비밀키 관리를 강제(Astra)하면 키를 디스크 옆에 저장하는 형식적 보안이 된다. `Cache` 인터페이스로 신뢰 책임을 명시하고, `DirCache`는 단일 FD 읽기 → 봉투·권한·소유자·(선택/비Unix 필수) HMAC 검증 → 동일 메모리 버퍼 `NewModuleDeserialize`(TOCTOU 제거) → 전체 `Imports`/`Exports` ABI 대조 순서로 방어한다. |
| **D10** | **선형 메모리 상한·아레나 복구·체크섬 `0xFFFFFFFF`** | `Config.MaxMemoryBytes` (Wasm `maxPages` 고정), `defer` 리셋, `0xFFFFFFFF` 거부 | `i64` 커서, `Store.Limiter`, 청크 취소 검사, `0xFFFFFFFF` 거부 | `InstanceConfig.MaxMemoryBytes`(`store.Limiter` 정책 분리) + **호출 진입 시 리셋** + `TrimAboveBytes` + `busy` CAS (`0xFFFFFFFF` 허용) | **통합 채택**: ① Wasm 바이너리 메모리 섹션에는 하드 상한 `maxPages = 32768`(2 GiB, `i32` 부호 경계 원천 차단)을 고정하고 인스턴스별 예산은 `InstanceConfig.MaxMemoryBytes`(기본 `64 MiB`, `store.Limiter`)로 적용해 캐시 파편화를 막는다. ② 아레나 `$heap`과 `$bail`은 **호출 진입 시 + 종료 `defer` 양쪽**에서 리셋한다. ③ 바이트코드 헤더 체크섬 `0xFFFFFFFF` 우회 해치는 공격자가 4바이트로 무결성 검사를 무력화할 수 있으므로 **엄격히 불허**한다. |

---

## 2. 최종 아키텍처 및 공개 API 명세

### 2.1 전체 파이프라인 및 디렉터리 레이아웃

```mermaid
flowchart LR
    BC["QuickJS BC_VERSION 29\n(rt.Compile / raw bytes)"] --> DEC["internal/qjsbc\nDecode()\n(bc_csum, budgets, depth cap,\nZigZag, Latin-1, AtomID,\nshort-op normalization)"]
    DEC --> UNIT["internal/unit\nResolveBindings()\n(root abstract interp,\nconst/func/ESM export table)"]
    UNIT --> SSA["internal/ir\nBuildSSA() + Verify()\n(reachable RPO blocks,\nBraun SSA, strict OpPhi,\nOOBNaN vs OOBBail)"]
    SSA --> INF["internal/unit\nInfer()\n(SCC param constraints,\nreturn kind, alias WritesParams,\ntransitive binding deps)"]
    INF --> GEN["internal/wasmgen\nEmit()\n(critical-edge parallel copy,\nstructured CFG, i64 $alloc,\ninline round/toInt32, Manifest)"]
    GEN --> CACHE["aot/cache.go\nCache / DirCache\n(SHA-256 key, QAOT1 envelope,\nNewModuleDeserialize, ABI check)"]
    CACHE --> MOD["aot.Module\n(immutable, goroutine-safe,\nshared Engine+Unchecked Linker)"]
    MOD --> INST["aot.Instance / aot.Func\n(Store.Limiter, entry+defer reset,\ncoalesced slice copy, AfterFunc)"]
    MOD --> BIND["aot.Binding (Module.Bind)\n(dedicated Instance, JS guard wrapper,\nTypedArrayInfo bulk copy, BAIL deopt)"]
```

```text
aot/
  aot.go              // Config, CompileLimits, Module, Compile, CompileBytecode
  instance.go         // InstanceConfig, Instance, Func, Arg, Result, arena, slice coalescing
  bind.go             // BindConfig, Binding, BindStats, Load, JS 가드 래퍼 생성·설치·원복
  cache.go            // CacheKey, Cache 인터페이스, DirCache, QAOT1 봉투·권한·HMAC·ABI 검증
  errors.go           // 센티널 오류 및 TrapError, BytecodeError, BindError, InternalError
  aot_test.go         // Observation 오라클, 37개 회귀 매트릭스, 수명주기·캐시·동시성 불변식
  aot_fuzz_test.go    // FuzzDifferential, FuzzCompileMutated, FuzzNumericFastPath
  internal/
    qjsbc/            // BC_VERSION 29 파서, opcodes_gen.go, 정규화 테이블, FuzzDecode
    ir/               // SSA 타입·명령·블록, Braun SSA 빌더, ir.Verify, 병렬 복사 순차화기
    unit/             // 루트 바인딩 해석기, 호출 그래프 SCC 제약 추론기(파라미터/반환/별칭/의존성)
    wasmgen/          // Core Wasm 방출기, wasm_emit 빌더, $alloc, 수치 lowering, ABI Manifest
```

### 2.2 공개 Go API 명세 (`package aot`)

```go
package aot

import (
	"context"
	"crypto/sha256"
	"errors"

	"github.com/ironpark/qngg"
)

// ── 상수 및 컴파일 설정 ─────────────────────────────────────────────

const (
	DefaultMaxMemoryBytes int64 = 64 << 20 // 64 MiB (1,024 Wasm pages)
	MaxAllowedMemoryBytes int64 = 2 << 30  // 2 GiB (32,768 Wasm pages; Wasm32 i32 오버플로 원천 차단)
)

// CompileLimits는 신뢰되지 않은 바이트코드 디코딩 및 컴파일 예산을 제어한다.
// 0인 필드는 안전한 기본값으로 대체된다.
type CompileLimits struct {
	MaxBytecodeBytes int // 기본 16 MiB
	MaxAtoms         int // 기본 1_000_000 (QuickJS-NG 상한과 동일)
	MaxObjects       int // 기본 100_000
	MaxFunctions     int // 기본 65_535
	MaxInstructions  int // 기본 1_000_000 (파일 전체 명령어 합계)
	MaxNesting       int // 기본 128 (객체/배열/함수 중첩 깊이)
}

type Config struct {
	// AsModule은 Compile 호출 시 소스를 ES 모듈(qngg.AsModule)로 컴파일한다.
	// CompileBytecode에서는 바이트코드 루트 태그(BC_TAG_MODULE)로 자동 판별한다.
	AsModule bool

	// DisableInterruption은 Wasm 루프 헤더/함수 진입의 epoch 인터럽트 검사를 생략한다.
	DisableInterruption bool

	// StrictTranscendentals가 true이면 플랫폼 libm과 QuickJS 번들 musl libm 사이에
	// 1~2 ULP 차이가 날 수 있는 초월함수(sin, cos, tan, asin, acos, atan, atan2,
	// exp, log, log2, log10, cbrt, hypot 및 비정수 유한 pow) 사용 함수를 스킵하여
	// Bind 경로에서 QuickJS 인터프리터와 비트 단위(0 ULP)로 일치시킨다.
	StrictTranscendentals bool

	// MaxWasmStackBytes는 Wasm 호출 스택 크기 상한(바이트)이다. 0이면 Wasmtime 기본값을 쓴다.
	MaxWasmStackBytes int

	// Cache가 nil이 아니면 직렬화된 Wasmtime 네이티브 아티팩트를 조회·저장한다.
	Cache Cache

	// Limits는 바이트코드 파서와 분석기의 리소스 상한을 지정한다.
	Limits CompileLimits
}

func Compile(rt *qngg.Runtime, name, src string, cfg Config) (*Module, error)
func CompileBytecode(bytecode []byte, cfg Config) (*Module, error)

// ── 모듈 및 정적 분석 리포트 ─────────────────────────────────────────

// Module은 컴파일이 완료된 불변 AOT 모듈이다.
// 동시성 계약: 여러 고루틴에서 동시에 Instantiate, Bind, 메타데이터 조회를 호출해도 안전하다.
// Close 호출 이후 신규 Instantiate/Bind는 ErrClosed를 반환하며, 이미 생성된 Instance는
// 자체 Close 시점까지 유효하다.
type Module struct { /* unexported; *qjsbc.Func 및 IR 참조를 보유하지 않음 */ }

func (m *Module) Close() error // 멱등
func (m *Module) IsESModule() bool
func (m *Module) CacheHit() bool
func (m *Module) WasmBytes() []byte
func (m *Module) Functions() []FuncInfo
func (m *Module) Lookup(name string) (FuncInfo, bool)
func (m *Module) Skipped() []Skip
func (m *Module) Instantiate(cfg ...InstanceConfig) (*Instance, error)
func (m *Module) Bind(rt *qngg.Runtime, cfg ...BindConfig) (*Binding, error)

type ValueKind uint8

const (
	KindUndefined ValueKind = iota
	KindBool
	KindNumber
)

type ParamKind uint8

const (
	ParamNumber ParamKind = iota
	ParamFloat64Array
	ParamIgnored // 본문에서 읽히지 않는 미사용 매개변수
)

type ParamInfo struct {
	Kind    ParamKind
	Mutated bool // 로컬 별칭·하위 호출 그래프를 통틀어 배열 원소를 변경할 수 있으면 true
}

type FuncInfo struct {
	Name            string      // 스크립트 전역 바인딩명 또는 ESM 외부 export 이름
	DefinedArgCount int         // JS Function.prototype.length
	Params          []ParamInfo // 형식 매개변수 추론 결과
	ReturnKind      ValueKind   // 단일 확정 반환 종류
	UsesMemory      bool        // 선형 메모리 사용 여부
}

type SkipCode uint8

const (
	SkipUnsupportedOpcode SkipCode = iota + 1
	SkipNotNormalFunc              // async, generator, async generator, derived ctor
	SkipNonSimpleParams            // destructuring, rest, default params (미지원 형태)
	SkipClosureCapture             // 외부 클로저 변수 캡처
	SkipDynamicBinding             // 재대입 가능한 전역/내장 의존 또는 eval/with 존재
	SkipTypeConflict               // 로컬/인자 재대입 또는 φ 합류 타입 불일치 (var undefined 합류 포함)
	SkipMixedReturn                // 경로별 반환 타입(number/bool/undefined) 혼합
	SkipCalleeSkipped              // 호출 대상 함수가 스킵됨
	SkipIrreducibleCFG             // 비환원 제어 흐름 그래프
	SkipTranscendentalStrict       // StrictTranscendentals 모드에서 초월함수 사용
)

type Skip struct {
	Name   string
	Code   SkipCode
	PC     int // 함수 전체 사유면 -1
	Detail string
}

// ── 인스턴스 및 직접 호출 ────────────────────────────────────────────

type InstanceConfig struct {
	// MaxMemoryBytes는 인스턴스 선형 메모리 상한이다.
	// 0이면 DefaultMaxMemoryBytes(64 MiB), MaxAllowedMemoryBytes(2 GiB) 초과는 오류다.
	MaxMemoryBytes int64

	// TrimAboveBytes가 > 0이면 호출 종료 시 선형 메모리가 이 크기를 초과했을 때
	// 다음 호출 진입 전 Store를 재생성해 피크 메모리를 호스트에 반환한다.
	TrimAboveBytes int64
}

// Instance는 단일 실행 컨텍스트용 AOT 인스턴스다.
// 동시성 계약: 동시 호출에 안전하지 않다(동시 진입 시 ErrConcurrentUse 반환).
type Instance struct { /* unexported */ }

func (in *Instance) Close() error                     // 멱등
func (in *Instance) Func(name string) (*Func, error)  // 미컴파일 함수는 ErrNotCompiled
func (in *Instance) Call(ctx context.Context, name string, args ...Arg) (Result, error)

// Func는 이름 조회와 ABI 바인딩을 마친 고속 함수 핸들이다.
type Func struct { /* unexported */ }

func (f *Func) Info() FuncInfo
func (f *Func) Call(ctx context.Context, args ...Arg) (Result, error)
func (f *Func) CallFloat64(ctx context.Context, args ...float64) (float64, error) // 0-alloc fast path
func (f *Func) CallBool(ctx context.Context, args ...float64) (bool, error)       // 0-alloc fast path

type Arg struct { /* unexported value union: kind, f64, f64Slice */ }

func Num(v float64) Arg         // JS number 인자
func Float64s(s []float64) Arg  // JS Float64Array 인자 (Mutated이면 정상 반환 시 s에 반영)

type Result struct {
	kind ValueKind
	num  float64
	b    bool
}

func UndefinedResult() Result             { return Result{kind: KindUndefined} }
func BoolResult(v bool) Result            { return Result{kind: KindBool, b: v} }
func NumberResult(v float64) Result       { return Result{kind: KindNumber, num: v} }
func (r Result) Kind() ValueKind          { return r.kind }
func (r Result) IsUndefined() bool        { return r.kind == KindUndefined }
func (r Result) Float64() (float64, bool) { return r.num, r.kind == KindNumber }
func (r Result) Bool() (bool, bool)       { return r.b, r.kind == KindBool }

// ── QuickJS Runtime 결합 (Bind & Load) ──────────────────────────────

type BindConfig struct {
	Instance InstanceConfig

	// TrustedBindings가 true이면 호출자가 전역 함수 및 Math 내장 메서드를 런타임 중
	// 재정의하지 않음을 보증하여 매 호출 진입 시의 동적 바인딩 일치 검사를 생략한다.
	TrustedBindings bool
}

type BindStats struct {
	NativeCalls   uint64 // AOT Wasm으로 완료된 호출 수
	GuardDeclines uint64 // 진입 가드(타입/인자 수/바인딩 변조/생성자) 불충족으로 원본 폴백한 수
	DeoptBailouts uint64 // Wasm 실행 중 트랩/OOB 읽기로 무부작용 원본 재실행한 수
}

// Binding은 qngg.Runtime에 설치된 가드 래퍼들과 전용 Instance의 소유권을 관리한다.
// 동시성 계약: 결합된 qngg.Runtime과 동일한 단일 고루틴 규율을 따른다.
type Binding struct { /* unexported */ }

func (b *Binding) BoundFunctions() []string
func (b *Binding) Stats() BindStats
func (b *Binding) Close() error // 원본 전역 함수 복원 + 전용 Instance 종료 (멱등)

// Load는 내장 객체(Math 등) 스냅샷 캡처 → Compile → rt.Eval → mod.Bind 순서를
// 원자적으로 수행하는 권장 고수준 진입점이다.
func Load(
	ctx context.Context,
	rt *qngg.Runtime,
	name, src string,
	cfg Config,
	bindCfg ...BindConfig,
) (*Module, *Binding, error)

// ── 네이티브 캐시 신뢰 인터페이스 ─────────────────────────────────────

type CacheKey [sha256.Size]byte

// Cache는 직렬화된 Wasmtime 네이티브 코드 아티팩트를 저장·조회한다.
//
// 보안 계약: Get이 반환하는 바이트는 Wasmtime에 의해 호스트 네이티브 기계어로
// 역직렬화되어 실행된다. 구현체는 반드시 신뢰된 동일 권한 주체가 Put한 바이트만 반환해야 한다.
type Cache interface {
	Get(key CacheKey) ([]byte, bool)
	Put(key CacheKey, artifact []byte)
}

type DirCacheOption func(*dirCacheConfig)

func WithHMACKey(key []byte) DirCacheOption        // 32바이트 이상 HMAC-SHA256 인증 키 (비Unix/공유 스토리지 필수)
func WithCacheErrorHandler(fn func(error)) DirCacheOption

func NewDirCache(dir string, opts ...DirCacheOption) (Cache, error)

// ── 오류 체계 ───────────────────────────────────────────────────────

var (
	ErrClosed            = errors.New("aot: closed")
	ErrNotCompiled       = errors.New("aot: function was not AOT-compiled")
	ErrSignatureMismatch = errors.New("aot: argument or return signature mismatch")
	ErrConcurrentUse     = errors.New("aot: concurrent use of instance")
	ErrESModuleBind      = errors.New("aot: ES module cannot be bound to global scope")
	ErrAlreadyBound      = errors.New("aot: runtime already has an active AOT binding")

	ErrBytecodeVersion   = errors.New("aot: unsupported QuickJS bytecode version")
	ErrBytecodeChecksum  = errors.New("aot: QuickJS bytecode checksum mismatch")
	ErrBytecodeMalformed = errors.New("aot: malformed QuickJS bytecode")
	ErrBytecodeLimit     = errors.New("aot: QuickJS bytecode exceeds compile limit")
)

type TrapKind uint8

const (
	TrapStackOverflow TrapKind = iota + 1
	TrapMemoryLimit
	TrapRangeError
	TrapOutOfBounds
	TrapUninitialized // TDZ ReferenceError
)

type TrapError struct {
	Func  string
	Kind  TrapKind
	Cause error
}

func (e *TrapError) Error() string
func (e *TrapError) Unwrap() error

type BytecodeError struct {
	Offset int
	Kind   error // ErrBytecodeVersion | ErrBytecodeChecksum | ErrBytecodeMalformed | ErrBytecodeLimit
	Detail string
}

func (e *BytecodeError) Error() string
func (e *BytecodeError) Unwrap() error

type BindError struct {
	Name   string
	Detail string
}

func (e *BindError) Error() string

// InternalError는 컴파일러 불변식 위반(버그)을 나타낸다. 정상/악성 어떤 입력에서도 발생하면 안 된다.
type InternalError struct {
	Func  string
	Stage string
	Cause error
}

func (e *InternalError) Error() string
func (e *InternalError) Unwrap() error
```

### 2.3 `qngg` 본체 최소 확장 API (`package qngg`)

```go
package qngg

// TypedArrayKind는 QuickJS JSTypedArrayEnum과 1:1 대응하는 내부 브랜드 식별자다.
type TypedArrayKind int8

const (
	TypedArrayUint8Clamped TypedArrayKind = iota
	TypedArrayInt8
	TypedArrayUint8
	TypedArrayInt16
	TypedArrayUint16
	TypedArrayInt32
	TypedArrayUint32
	TypedArrayBigInt64
	TypedArrayBigUint64
	TypedArrayFloat16
	TypedArrayFloat32
	TypedArrayFloat64
)

// TypedArrayInfo는 JS getter나 프로토타입 조회 없이 내부 슬롯에서 추출한 TypedArray 뷰 정보다.
// Addr는 현재 QuickJS Wasm 선형 메모리 내 시작 오프셋으로, 동일 호출 프레임 내 별칭(겹침) 판정에 쓰인다.
type TypedArrayInfo struct {
	Kind      TypedArrayKind
	Addr      uint32
	ByteLen   uint32
	Immutable bool
}

func (v *Value) TypedArrayInfo() (TypedArrayInfo, bool)
func (v *Value) ReadTypedArrayBytes(dst []byte) (int, error)
func (v *Value) WriteTypedArrayBytes(src []byte) error
```

### 2.4 의도적 Breaking Changes 목록

1. `ParseBytecode` 및 `BytecodeFile`, `FuncBytecode`, `Inst`, `VarDef`, `ClosureVar` 공개 타입 **전면 삭제** → `aot/internal/qjsbc`로 격리.
2. `(*Instance).Attach(rt)` **삭제** → 전용 `Instance`를 소유하는 `(*Module).Bind(rt, ...)` 및 `aot.Load(...)`로 교체.
3. `(*Instance).Call(...float64) float64` 및 `CallWith(...any) float64` **삭제** → `(*Instance).Func(name)` + `(*Func).Call(ctx, ...Arg) (Result, error)` / `CallFloat64` / `CallBool`로 교체.
4. `Config.CacheDir string` **삭제** → `Config.Cache Cache` 인터페이스 + `NewDirCache`로 교체.
5. `Module.ParamKinds`, `CompiledFunctions`, `SkippedFunctions() map[string]string` **삭제** → `Functions() []FuncInfo`, `Lookup(name)`, `Skipped() []Skip`으로 구조화.
6. `(*Instance).Close()` 시그니처를 `Close() error`로 표준화하고 `(*Module).Close() error`를 신설.
7. 타임아웃/인터럽트 발생 후 `Instance`가 영구 잠금(poisoned)되던 동작을 **호출 단위 자동 복구 및 재사용 가능** 계약으로 변경.

---

## 3. 서브시스템별 최종 상세 설계

### 3.1 Bytecode Container Decoder (`aot/internal/qjsbc`)

**해결 항목**: P0-9, P1-1, P1-2(인덱스/점프 경계), P2-8(`func_kind`·ESM 테이블)

1. **헤더·체크섬·완전 소비 검증**:
   - `len(data) < 6` → `ErrBytecodeMalformed`; `len(data) > lim.MaxBytecodeBytes` → `ErrBytecodeLimit`; `data[0] != 29` → `ErrBytecodeVersion`.
   - `quickjs.c:38717`의 `bc_csum`을 엄격 부등호(`for i := 0; i+4 < n; i += 4`)와 잔여 1~3바이트 처리까지 바이트 단위로 동일하게 구현해 `binary.LittleEndian.Uint32(data[1:5])`와 대조한다. **`0xFFFFFFFF` 우회 해치는 허용하지 않는다** (`ErrBytecodeChecksum`).
   - 루트 객체 파싱 직후 `r.pos != len(r.buf)`이면 후행 쓰레기 바이트를 `ErrBytecodeMalformed`로 거부한다.
2. **예산 게이트 단일화 (`count` & `depth`)**:
   - 신뢰되지 않은 길이를 읽는 유일한 헬퍼 `r.count(minWireBytes, maxCount)`가 `uint64(n)*uint64(minWireBytes) <= uint64(r.remaining())` 및 `n <= maxCount`를 검사한 뒤에만 슬라이스를 할당한다.
   - 와이어 데이터가 뒤따르지 않는 선언 필드(`arg_count`, `var_count`, `defined_arg_count`, `stack_size`, `closure_var_count`)는 QuickJS `u16` 주소 한계인 `65,535`로 상한을 강제하고, `vardef_count`는 반드시 `0` 또는 `arg_count + var_count`와 일치해야 한다(`quickjs.c:38879`).
   - 모든 재귀 진입(`readObject`, `readFunction`, `skipArray`, `skipObject`)에 `r.enterDepth()`(`MaxNesting = 128`)와 누적 `r.objects`(`MaxObjects = 100,000`), 누적 `r.insts`(`MaxInstructions = 1,000,000`) 카운터를 적용해 스택 오버플로와 OOM을 원천 차단한다.
3. **`BC_VERSION 29` 포맷 1:1 정합성**:
   - **엄격 `uleb32()`**: 5번째 바이트(`shift == 28`)에서 `b >= 0x10`이면 즉시 오버플로 오류 반환(기존 35비트 절삭 버그 수정).
   - **`BC_TAG_INT32` ZigZag 디코딩**: `sleb128()`를 삭제하고 `u, err := r.uleb32()` 후 `int32(u>>1) ^ -int32(u&1)`로 해독한다(`quickjs.c:8043, 8076`).
   - **문자열 및 `AtomID` 단사성**:
     - 8비트 문자열(`!isWide`)은 Latin-1 코드포인트를 UTF-8로 변환한다(ASCII fast-path + `>= 0x80` 시 `utf8.AppendRune`).
     - 16비트 문자열은 UTF-16LE를 디코딩하되, 고립 서로게이트가 `U+FFFD`로 병합되어 서로 다른 JS 식별자가 충돌하지 않도록 **이후 모든 바인딩·변수 비교는 문자열이 아니라 `AtomID(uint32)`로만 수행**하고, 고립 서로게이트를 포함한 공개 함수명은 외부 노출에서 제외한다.
     - Atom 헤더 타입(`JS_ATOM_TYPE_STRING/GLOBAL_SYMBOL/SYMBOL` 허용, `PRIVATE` 및 범위 밖 const atom 거부)과 모든 `resolveAtom(idx)` 인덱스를 엄격 검증한다(`"<atom:N>"` 가짜 문자열 폴백 삭제).
   - **`BC_TAG_TEMPLATE_OBJECT`**: 배열 원소 `n`개를 읽은 뒤 후행 `raw` 객체 1개를 추가로 `readObject()`로 소비한다(`quickjs.c:39020`).
   - **`FuncFlags`·`VarDef`·`ModuleInfo` 보존**:
     - `FuncKind = (flags >> 4) & 0x3` (`Normal`, `Generator`, `Async`, `AsyncGenerator`), `HasSimpleParams`, `IsDerivedCtor`, `NeedHomeObject`, `ArgumentsAllowed` 파싱.
     - `VarDef`의 `ScopeLevel`, `ScopeNext`, `VarKind`, `IsConst`, `IsLexical`, `IsCaptured` 보존.
     - `BC_TAG_MODULE`의 `Exports`(`IsLocal`, `LocalVarIdx`, `ExportName`), `Imports`(`VarIdx`, `ImportName`), `HasTLA`를 모두 파싱하고 루트 함수 파싱 직후 `VarIdx < len(root.VarDefs)`를 교차 검증한다.
4. **디코드 시점 명령어 정규화 및 범위 검증**:
   - `op == 0 (invalid)` 및 파서 임시 opcode를 거부한다.
   - `get_loc0..3`/`get_loc8` → `OpGetLoc{A: idx}`, `call0..3` → `OpCall{A: argc}`, `push_minus1..push_7`/`push_i8`/`push_i16` → `OpPushI32{A: val}` 등으로 디코더에서 정규화한다(`get_loc0_loc1`은 2개의 `OpGetLoc`으로 전개).
   - 디코드 시점에 즉시 `0 <= loc < VarCount`, `0 <= arg < ArgCount`, `0 <= varRef < ClosureVarCount`, `0 <= cpoolIdx < len(CPool)` 및 모든 분기 타깃 `Imm`이 코드 범위 내 **정확한 명령어 시작 PC**인지 검증한다.

---

### 3.2 Binding Resolver, Verified SSA IR & Interprocedural Inference (`aot/internal/unit`, `aot/internal/ir`)

**해결 항목**: P0-1~7, P1-2, P1-3, P1-4(루프 탈출), P2-5, P2-6(OOB 분류), P2-8, P3-1

#### (1) 최상위 바인딩 해석기 (`unit.ResolveBindings`)
`root.CPool` 순회와 `Insts[i-1]` 창 매칭을 완전히 폐기하고, 루트 함수의 CFG를 추상 해석한다.

- **단조 바인딩 상태 격자**: `Unseen → Unique(StaticFunc | StaticConst) → Dynamic`.
  - 동일 이름에 정의 이벤트가 2회 이상 발생하면 `Dynamic`으로 영구 흡수된다(3회 중복 선언 시 `order` 재진입 버그 P1-3 원천 소멸).
  - 파일 전체(루트 + 모든 중첩 함수)에 `eval`/`apply_eval`/`with_*`가 있으면 스크립트 전역 전체를 `Dynamic`으로 격하하고, 임의 함수 내부에 `put_var X` 또는 `X`를 가리키는 `put_var_ref`가 하나라도 있으면 `X`를 `Dynamic`으로 격하한다(`let X = 5` 후 타 함수에서 `X = 9` 변경 시 상수 오인 차단, P0-6).
- **함수 추출 규칙**:
  - 스크립트: 진입 지배 경로의 `fclosure(fn) → define_func(name)`(전역 함수) 및 진짜 전역 `const`(`define_var`의 `DEFINE_GLOBAL_LEX_VAR != 0 && JS_PROP_WRITABLE == 0`)에 대한 단일 `fclosure(fn) → put_var_init(name)`을 추출한다.
  - 바인딩 공개 이름은 항상 **선언된 바인딩 `AtomID`** 다. `const h = function inner(){}`에서 공개명은 `h`이며 내부 식 이름 `inner`는 절대 외부로 노출되지 않는다(P2-8 해결 + 화살표/익명 `const` 함수 자동 지원 P3-1).
  - ESM: 모듈 초기화 프렐류드(`push_this; if_false`)와 본문 진입 지배 경로에서 `ScopeLevel == 0` 비-import 바인딩을 수집하고, `ModuleInfo.Exports`의 `IsLocal == true` 항목만 `ExportName`으로 외부 공개한다(`export { a as b }` → 공개명 `"b"`). 비공개 최상위 함수는 내부 호출 전용 헬퍼로만 컴파일한다.
  - 함수 필터: `FuncKind != Normal`(`async`/generator 제외), `!HasSimpleParams`, `IsDerivedCtor`, `NeedHomeObject`, `VarRefCount > 0`(외부 클로저 캡처)은 명시적 `SkipCode`로 스킵한다.
- **전역/모듈 상수 추출 규칙 (P0-6)**:
  - 스크립트는 `DEFINE_GLOBAL_LEX_VAR && !JS_PROP_WRITABLE` 바인딩만, ESM은 `ScopeLevel == 0 && IsConst && !isImport` 바인딩만 후보가 된다(`if (flag) { const K = 1 }`는 `ScopeLevel > 0` 지역 변수이므로 제외).
  - 진입 블록에서 조건 분기·합류 없이 지배하는 단일 초기화 정의의 우변이 상수 식(`Const` 리터럴 및 단항 부호)일 때만 `StaticConst(float64)`로 확정한다(`const X = cond ? 1 : 2`, `const X = a || 5` 자동 탈락).

#### (2) 타입 SSA IR 구축 및 검증 (`ir.BuildSSA` & `ir.Verify`)
- **도달 가능 블록 압축**: 진입 블록(PC 0)에서 도달 가능한 기본 블록만 역후위순(RPO) `0..N-1`로 번호를 매긴다. 도달 불가능한 dead block은 IR에 아예 포함되지 않으며, 도달 가능한 블록이 명시적 종료자(`goto`/`if_*`/`return`/`return_undef`/`tail_call`) 없이 끝나면 즉시 거부한다(P1-2).
- **단형 SSA 값 격자 (`ir.Type`)**:
  - 런타임 타입: `TNumber`(`f64`), `TBool`(`i32` 0/1), `TUndef`(표현 없음), `TUninit`(TDZ, 표현 없음), `TArray(ElemKind)`(`(ptr: i32, len: i32)` 값 쌍).
  - 컴파일 타임 심볼(빌더 추상 스택 전용, 로컬 저장이나 `OpPhi` 유입 시 스킵): `symFuncRef`, `symMathObj`, `symMathFn`, `symNumberObj`, `symNumberFn`, `symTACtor`.
- **Braun SSA 구축 핵심 규칙**:
  - 블록별 `stack []*Value`, `locals []*Value`, `args []*Value`를 추적하며, 스택 깊이 `len(stack) <= fn.StackSize`를 매 push마다 검증한다.
  - 초기 상태: 형식 인자는 `OpParam(i)`, 일반 `var` 로컬은 `OpUndef`, lexical 로컬(`set_loc_uninitialized`)은 `OpUninit(TUninit)`.
  - `get_loc`/`get_arg`는 **그 시점의 도달 `*Value` 포인터**를 추상 스택에 올리고, `put_loc`/`set_loc`/`put_arg`/`set_arg`는 동일한 `writeSlot` 경로로 슬롯의 현재 도달 `*Value`만 교체한다(`g(a, (a = b))`에서 첫 인자는 재대입 전 `*Value`를 그대로 유지, `x`가 `TNumber`였다가 `TArray`로 재대입되어도 앞선 읽기는 `TNumber` 정의를 가리킴 — P0-3, P0-4 원천 소멸).
  - `dup`/`dup1`/`dup2`/`swap`/`nip`/`drop`은 추상 스택 슬라이스의 포인터 재배치만 수행하며 IR 명령을 생성하지 않는다(혼합 타입 `swap` 버그 P0-5 원천 소멸).
  - **엄격 `OpPhi` 동질성**: 합류점(스택 및 로컬)에서 생성된 자명하지 않은 `OpPhi`의 모든 입력 피연산자는 동일한 `ir.Type`(배열이면 동일한 `ElemKind`)이어야 한다. 다르면 `SkipTypeConflict`로 함수를 스킵한다:
    - `flag ? a : b` (둘 다 `Float64Array`) → `OpPhi(TArray[Float64])` 정상 생성(P0-2 해결).
    - `var s; for (...) s += i; return s` → 루프 헤더에서 `OpPhi(TUndef, TNumber)` → `SkipTypeConflict`로 안전하게 스킵(P2-5 해결).
    - `get_loc_check`/`put_loc_check`가 확정 `TUninit`에 도달하면 `TermBail(BailTDZ)` 생성; `OpPhi(TUninit, TNumber)`는 `SkipTypeConflict`로 스킵.
  - **비교 및 진리값 타입 보존**:
    - `<, <=, >, >=, !` 및 `Number.isNaN`/`Number.isFinite`(강제 변환 없음!)의 결과는 `TBool`이다.
    - `===`/`!==`/`==`/`!=`: 피연산자 타입이 동일하면 타입별 비교(`TBool`), 서로 다른 원시 타입(예: `(a > 0) === 1`, `undefined === 0`)이면 ECMAScript 규칙에 따라 컴파일 타임 `OpConstBool(false/true)`로 상수 폴딩(`undefined === undefined` → `true`), 증명 불가능한 조합은 스킵한다(P0-1, P2-5).
  - **`OpArrayLoad` OOB 모드 판정 (P2-6 + OOB `undefined` 경계)**:
    - 각 `OpArrayLoad` 결과의 모든 SSA 소비처가 `ToNumber` 또는 `ToBool` 문맥(산술, 비트, 대소 비교, 분기 조건, `!`, `ArrayStore` 값 — 모두 `undefined`와 `NaN`의 결과가 동일!)이면 `OOBNaN`(범위 밖에서 인라인 `NaN` 생성).
    - 하나라도 `TermReturn`, 동등 비교(`===`/`==`), `OpCall` 인자, 또는 비강제 `OpPhi`로 흐르면 `OOBBail`(범위 밖에서 `$bail = BailOutOfBounds` 트랩 → `Bind`에서 무부작용 원본 JS 재실행으로 정확한 `undefined` 반환).
- **`ir.Verify` 방화벽**:
  - 모든 SSA 명령의 피연산자 개수·타입, 지배 관계(모든 사용이 정의에 의해 지배됨), `OpPhi` 선행 블록 매칭, 배열 값 비탈출(반환 불가), 모든 블록의 유효 종료자를 전수 검증한다. 실패 시 `*InternalError`를 반환해 컴파일러 결함이 조용히 잘못된 Wasm으로 넘어가는 것을 차단한다.

#### (3) 호출 그래프 SCC 고정점 추론 (`unit.Infer`)
1. **제약 기반 파라미터 타입 추론 (P3-1)**:
   - 각 `OpParam`의 사용처를 SSA def-use로 추적해 격자 `⊥(ParamIgnored) → {ParamNumber, ParamFloat64Array} → ⊤(충돌→스킵)` 제약을 수집하고, 호출 지점 `callerActual → calleeParam` 간 양방향 제약을 호출 그래프 SCC 역위상순 워크리스트로 수렴시킨다.
   - `a[i + 1]`, `a[n - 1]`, `const b = a; return b[0]`, 하위 함수에 배열을 전달만 하는 래퍼까지 100% 정확히 추론된다.
2. **단일 반환 타입 추론 (P0-1)**:
   - 함수의 모든 `TermReturn`/`TermTailCall` 반환 타입 합집합이 단일 종류(`KindNumber`, `KindBool`, `KindUndefined`)일 때만 채택하고 혼합이면 `SkipMixedReturn`으로 스킵한다.
3. **별칭 및 호출 간 `Mutated` 효과 전파 (P0-7)**:
   - 모든 `TArray` SSA 값 `v`에 대해 `OpPhi`를 역추적한 형식 인자 기원 비트마스크 `origin(v)`를 계산한다.
   - `OpArrayStore(arr, ...)`는 `writes[fn] |= origin(arr)`를 기록하고, `OpCall(callee, args)`는 `callee`의 `j`번째 인자가 변경 가능할 때 `writes[caller] |= origin(args[j])`를 호출 그래프 고정점까지 전파해 `ParamInfo.Mutated`를 확정한다.
4. **전이적 동적 의존성 요약 (P2-8)**:
   - 함수가 직접 또는 하위 호출을 통해 의존하는 스크립트 전역 함수 집합(`depFuncs`), `Math` 프로퍼티 집합(`depMath`), TypedArray 생성자 집합(`depTACtors`)을 합집합으로 전파해 `Bind` 진입 가드 메타데이터에 기록한다.

---

### 3.3 Mechanical Wasm Codegen, `$alloc` Arena & Numeric Runtime (`aot/internal/wasmgen`)

**해결 항목**: P0-2~5, P0-8, P1-2~4, P2-1~4, P2-6, P2-9, P3-1, P3-2

1. **물리 로컬 매핑 및 임계 간선 분할 φ 소거**:
   - 각 SSA `*ir.Value`에 타입별 Wasm 로컬(`TNumber` → `f64`, `TBool` → `i32`, `TArray` → `i32` 2개 `ptr, len`, `TUndef` → 0개)을 1:1 할당한다.
   - `OpPhi`가 있는 합류 간선은 임계 간선(critical edge)을 분할한 뒤, 선택된 분기 간선에서만 **병렬 복사(parallel move) 순차화 알고리즘**(순환 의존 시 타입별 스크래치 로컬 1개로 절단)으로 로컬 대입을 방출한다.
   - 모든 방출 함수는 `panic` 없이 `error`를 반환한다.
2. **구조화 CFG 방출 및 내부 Export 네임스페이스 (P1-3)**:
   - 지배 트리와 자연 루프(natural loop) 분석으로 환원 가능성을 검증하고(실패 시 `SkipIrreducibleCFG`), 구조화 `block`/`loop`/`br`/`br_if`만 방출한다.
   - Wasm 모듈 내부 export 이름은 함수 `f0`, `f1`, …, 메모리 `$mem`, 힙 커서 `$heap`(`mut i32`, 초기값 `16`), 트랩/디옵트 사유 `$bail`(`mut i32`, 초기값 `0`)만 사용한다. 사용자 함수명(`"memory"`, `"__heap"`, `"café"`)은 Go `Manifest` 매핑에만 존재하므로 충돌이 원천 불가능하다.
   - 비할당(`!fn.Allocs`) 함수의 꼬리 호출(`TermTailCall`, 반환 타입 일치 시)은 Wasm Tail Call `return_call`(`0x12`)로 방출하고, 자기 꼬리 호출(self tail-call)은 인자 병렬 복사 후 진입 루프 `br`로 내려 스택을 O(1)로 유지한다(P3-2).
3. **단일 `$alloc` 내부 함수 및 루프 아레나 회수 (P0-8, P1-4, P2-6)**:
   - Wasm 메모리 섹션은 항상 `flags = 0x01`(최대 페이지 명시), `min = 1`, `max = 32768`(2 GiB)로 방출한다.
   - 모듈당 1개 생성되는 내부 Wasm 함수 `$alloc(lenF64: f64, elemShift: i32) -> (ptr: i32, len: i32)`:
     1. **ECMAScript `ToIndex` 검사**: `lenF64 != lenF64`(NaN)이면 `t = 0.0`, 아니면 `t = f64.trunc(lenF64)`. `!(t >= 0.0 && t <= float64(maxElemsForShift))`이면(`-1`, `-Infinity`, `+Infinity`, `>= 2^28` 등) `global.set $bail, BailRangeError; unreachable`.
     2. **`i64` 무오버플로 크기·정렬 계산**:
        `len64 = i64.trunc_sat_f64_u(t)`
        `bytes64 = len64 << i64(elemShift)`
        `ptr64 = i64.extend_i32_u(global.get $heap)`
        `end64 = (ptr64 + bytes64 + 7) & ^7`
     3. **상한 및 `memory.grow` 성공 확인**:
        `if end64 > 2147483648 (2 GiB)` → `global.set $bail, BailMemoryLimit; unreachable`.
        `curBytes64 = i64.extend_i32_u(memory.size) << 16`.
        `if end64 > curBytes64`: `needPages = i32.wrap_i64((end64 + 65535) >> 16) - memory.size`; **`if memory.grow(needPages) == -1` → `global.set $bail, BailMemoryLimit; unreachable`** (`store.Limiter` 거부 포함!).
     4. **커밋 및 0 초기화**: grow가 성공한 뒤에만 `global.set $heap, i32.wrap_i64(end64)` 갱신 후 `memory.fill(ptr32, 0, bytes32)` 실행, `(ptr32, len32)` 반환.
   - **루프 스코프 아레나 회수**: 자연 루프 `L` 내부에서 생성된 모든 `TArray` SSA 값이 `L`의 헤더 `OpPhi`나 루프 외부 블록에서 사용되지 않으면, 루프 프리헤더에서 `loopHP = global.get $heap`을 저장하고 루프 헤더 진입마다 `global.set $heap, loopHP`를 실행한다(`loopAlloc(20000)` × 8 KiB → 피크 메모리 1페이지 유지).
4. **정규 수치 인덱스 및 확장 TypedArray 테이블 (P2-6, P3-1)**:
   - 유효 인덱스 검사:
     `idxI32 = i32.trunc_sat_f64_u(idxF64)`
     `isValid = (f64.convert_i32_u(idxI32) == idxF64) && (i32.lt_u(idxI32, lenI32))`
     (`NaN`, `±Inf`, `-0.5`, `1.5`, 음수, `>= 2^32`는 모두 `false`; `-0.0`은 IEEE-754상 `+0.0 == -0.0`이므로 인덱스 `0`으로 정확히 통과!).
   - `elemSpec` 테이블 하나로 `Int8Array`, `Uint8Array`, `Uint8ClampedArray`(별도 clamp 변환), `Int16Array`, `Uint16Array`, `Int32Array`, `Uint32Array`, `Float32Array`(`f32.demote_f64`/`f64.promote_f32`), `Float64Array`의 로컬 생성·로드·스토어를 일괄 지원한다. 모든 정수형 TypedArray 스토어는 아래의 단일 `ToInt32` 변환을 공유한다(`u8[0] = Infinity` → `0`).
5. **ECMAScript 0-ULP 수치 시맨틱 (P2-1~4)**:
   - **`Math.round(x)` (순수 인라인 Wasm, 호스트 호출 0회, 전 구간 0-ULP)**:
     - `!(abs(x) < 2^52)`(`NaN`, `±Inf`, `>= 2^52` 이미 정수) 또는 `x == 0`(`±0` 보존)이면 `x` 반환.
     - `x < 0 && x >= -0.5`이면 `-0.0` 반환.
     - 그 외 `f = f64.floor(x); select(f + 1.0, f, (x - f) >= 0.5)` (`|x| < 2^52` 구간에서 `x - f`는 가수 정밀도 손실이 전혀 없어 `0.49999999999999994 → 0`, `2^52 + 1 → 2^52 + 1` 모두 QuickJS `js_math_round`와 비트 일치!).
   - **`ToInt32` / `ToUint32` (인라인 고속 경로 + 공유 슬로우 임포트)**:
     - `f64.abs(x) < 2^63`이면 `i32.wrap_i64(i64.trunc_sat_f64_s(x))` (4명령어 인라인).
     - 그 외(`NaN`, `±Inf`, `|x| >= 2^63`)만 `env.to_int32_slow(x)` 호출(`math.IsNaN || math.IsInf || x == 0 → 0`, 나머지 `math.Mod(math.Trunc(x), 4294967296)` 모듈로 정규화). `ToUint32`(`>>>`)는 동일 `i32` 비트에 `f64.convert_i32_u` 적용.
   - **`%` (`OpMod`)**:
     - 피연산자 둘 다 비음수 `int32` 정수이고 제수가 `> 0`이면 인라인 `i32.rem_u` → `f64.convert_i32_u`.
     - 그 외 모든 경우(`-4 % 2 = -0`, `5.5 % Infinity = 5.5`, `1e22 % 7 = 4`, `x % 0 = NaN`)는 `env.fmod`(`math.Mod`) 호출.
   - **`**` / `Math.pow` (`OpPow`)**:
     - 단일 `env.pow`가 `if math.IsNaN(b) || (math.Abs(a) == 1 && math.IsInf(b, 0)) { return math.NaN() }; return math.Pow(a, b)`를 수행해 `quickjs.c:15045` `js_math_pow`와 특례를 완전히 일치시킨다.
   - **가변 인자 `Math.min` / `Math.max`**: 0인자(`+Infinity` / `-Infinity`), 1인자(`+x`), 2+ 인자(`f64.min`/`f64.max` 좌결합 폴딩; Wasm `f64.min`/`max`는 `NaN` 전파와 `-0 < +0` 처리가 ECMAScript와 비트 단위로 동일함)를 인라인 방출한다.

---

### 3.4 Runtime Lifecycle, Interruption, Cache Trust Boundary & JS `Bind` (`aot/*.go` + `qngg`)

**해결 항목**: P0-1, P0-7(런타임 별칭 병합), P0-10, P1-4~8, P2-7~9, P3-2, P3-3

#### (1) 엔진 프로필 풀 및 불변 `FuncNewUnchecked` 공유 Linker (P2-9, P3-2)
- `engineProfile{interruptible bool, maxWasmStack int}` 키로 프로세스 내 유한 엔진 풀을 관리한다.
- 엔진 설정: `SetEpochInterruption(key.interruptible)`, `SetWasmBulkMemory(true)`, `SetWasmTailCall(true)`, `if key.maxWasmStack > 0 { SetMaxWasmStack(key.maxWasmStack) }`.
- 각 엔진마다 단 하나의 불변 `*wasmtime.Linker`를 생성해 모든 무상태 수치 헬퍼(`env.fmod`, `env.pow`, `env.to_int32_slow`, `env.sin` … `env.cbrt`)를 **`Linker.FuncNewUnchecked`로 1회만 사전 등록**한다. `Module.Instantiate()`에서 `NewLinker`와 리플렉션 `FuncWrap` 호출이 완전히 제거된다.

#### (2) 호출 수명주기, 인터럽트, 아레나 리셋, 별칭 구간 병합 (P0-7, P1-4, P1-5, P1-6, P3-2)
```go
func (f *Func) exec(ctx context.Context, stage func() (commit func(), err error)) (Result, error) {
	in := f.inst
	if !in.busy.CompareAndSwap(false, true) {
		return Result{}, ErrConcurrentUse
	}
	defer in.busy.Store(false)

	if in.closed || in.store == nil {
		return Result{}, ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return Result{}, fmt.Errorf("aot: context done before call: %w", context.Cause(ctx))
	}

	// 1. 이전 트랩/대량 할당 정리 및 진입 아레나 초기화 (P1-4, P1-5)
	if err := in.maybeTrimStore(); err != nil {
		return Result{}, err
	}
	in.resetArenaAndBail()
	defer in.resetArenaAndBail()

	// 2. 입력 슬라이스 별칭 병합 및 청크별 취소 확인 적재 (P0-7, P1-6)
	commit, err := stage()
	if err != nil {
		return Result{}, err
	}

	// 3. 호출 수명과 정확히 일치하는 인터럽트 감시 (P1-6)
	if in.interruptible && ctx.Done() != nil {
		in.intr.arm(ctx)
		stop := context.AfterFunc(ctx, in.engine.IncrementEpoch)
		defer func() {
			stop()
			in.intr.disarm(in.store) // Store epoch deadline 1로 재무장 -> 인스턴스 재사용 가능!
		}()
	}

	// 4. Wasm 실행
	if err := f.wasmFn.CallUnchecked(in.store, f.vals); err != nil {
		return Result{}, in.classifyTrap(f.info.Name, err)
	}

	// 5. 커밋 선형화 지점: 최종 취소 확인 후 원자적 메모리 write-back
	if err := ctx.Err(); err != nil {
		return Result{}, fmt.Errorf("%w: %w", qngg.ErrInterrupted, context.Cause(ctx))
	}
	if commit != nil {
		commit()
	}
	return f.decodeResult(f.vals[0]), nil
}
```
- **호출 스코프 인터럽트**: `watched` 필드와 `ctx == in.watched` 비교를 삭제하여 비비교 가능 커스텀 `context.Context` 패닉과 완료된 호출의 `cancel()`이 전역 `IncrementEpoch()`를 깨우는 문제를 동시에 해결한다. 다른 활성 인스턴스가 같은 엔진에서 epoch 증가를 맞더라도 `in.intr.check()`가 자기 `ctx.Err() == nil`임을 확인하고 `return 1, nil`(deadline 1 연장)로 즉시 복귀한다.
- **트랩 정밀 분류 (`classifyTrap`)**:
  1. `in.intr.err != nil` → `fmt.Errorf("%w: %w", qngg.ErrInterrupted, context.Cause(ctx))`.
  2. `$bail` 전역 값 확인: `BailRangeError` → `&TrapError{Kind: TrapRangeError}`, `BailMemoryLimit` → `&TrapError{Kind: TrapMemoryLimit}`, `BailOutOfBounds` → `&TrapError{Kind: TrapOutOfBounds}`, `BailTDZ` → `&TrapError{Kind: TrapUninitialized}`.
  3. `wasmtime.Trap.Code() == StackOverflow` → `&TrapError{Kind: TrapStackOverflow}` (문자열 파싱 없음).
  4. 그 외 예기치 않은 Wasm 트랩 → `&InternalError{Stage: "exec"}`.
- **반개구간 병합(Interval Coalescing) 및 고속 대량 복사 (P0-7, P3-2)**:
  - Go `[]float64` 인자들은 비어 있지 않은 슬라이스의 `[uintptr(unsafe.SliceData(s)), base + uintptr(len(s))*8)` 반개구간을 시작 주소순으로 정렬해 **겹치거나 동일한 구간(`f(x, x)`, `f(x[:4], x[2:6])`)을 단일 연결 성분(span)으로 병합**한다.
  - JS `Float64Array` 인자들도 `Value.TypedArrayInfo()`가 돌려주는 QuickJS 선형 메모리 내 `[Addr, Addr + ByteLen)` 구간으로 동일하게 병합한다(단, 8바이트 정렬이 어긋난 이종 오프셋 중첩 뷰만 `BAIL`로 원본 JS에 위임).
  - 각 병합 span마다 AOT 아레나에 메모리를 **단 1회** 할당·복사하고, 각 매개변수에는 `span.wasmPtr + uint32(argAddr - span.baseAddr)`와 고유 `len`을 전달한다.
  - 16 MiB 청크마다 `ctx.Err()`를 검사하며 리틀엔디안 호스트에서는 바이트 슬라이스 `copy()`로 한 번에 전송한다.
  - 호출 성공 후 `Mutated == true`인 매개변수가 속한 dirty span만 정확히 **1회** 원본 Go 슬라이스 / QuickJS `WriteTypedArrayBytes`로 커밋한다. 뒤쪽 인자가 앞쪽 쓰기를 덮어쓰는 현상이 구조적으로 불가능하다.

#### (3) `Cache` 인터페이스 및 `DirCache` 보안 검증 파이프라인 (P0-10, P1-8)
1. **도메인 분리 캐시 키**:
   `SHA-256("qngg-aot-cache-v1" || len+wasmtime.Version || GOOS || GOARCH || engineProfileFlags || abiManifestHash || wasmBytes)`.
2. **자기 검증 봉투(`QAOT1`) 및 TOCTOU 제거**:
   - 포맷: `magic[5]("QAOT1") || flags[1](hasHMAC) || key[32] || hmac[32] || payload`.
   - `DirCache.Get`: 디렉터리를 `os.Lstat`으로 검사(심링크 거부, Unix에서 `Uid == Geteuid()` 및 `Perm()&0o022 == 0` 확인) → 파일을 `O_RDONLY | O_NOFOLLOW`로 1회 오픈 후 열린 `f.Stat()`으로 정규 파일·소유자·권한(`0o022 == 0`)·크기 상한을 확인하고 전체 바이트를 메모리에 읽는다.
   - 봉투의 `key == expectedKey` 확인 및 HMAC 키 설정 시 `hmac.Equal(tag, HMAC-SHA256(macKey, "QAOT1-mac" || key || len || payload))` 상수 시간 검증을 통과한 **바로 그 메모리 슬라이스**를 `wasmtime.NewModuleDeserialize(eng, payload)`에 넘긴다(`NewModuleDeserializeFile` 영구 삭제).
3. **전체 `Imports`/`Exports` ABI Manifest 대조**:
   - 역직렬화 직후(그리고 신규 컴파일 직후에도) `mod.Imports()`와 `mod.Exports()`의 개수, 이름, 종류, 모든 `FuncType`의 `Params`/`Results` `ValKind`, `$mem` 메모리 한도, `$heap`/`$bail` 가변 `i32` 전역 타입을 컴파일러가 생성한 `wasmgen.Manifest`와 1:1 대조한다.
   - 불일치 시 즉시 `mod.Close()`를 호출해 네이티브 메모리를 해제하고 캐시 미스로 폴백해 `wasmtime.NewModule(eng, wasmBytes)`로 재컴파일한다. 이 검증이 완료된 뒤에만 `Func.wasmFn.CallUnchecked` 호출 핸들이 생성된다.
4. **Best-Effort 쓰기 및 결정적 해제**:
   - `DirCache` 디렉터리는 `0o700`, 파일은 `internal/atomicfile.Write(..., 0o600, ...)`로 원자적 기록한다. 읽기 전용 파일시스템 등 모든 캐시 I/O 실패는 `WithCacheErrorHandler`로만 통지하고 `Compile`은 성공한다.
   - `Module`은 실행에 필요한 `FuncInfo`와 `Manifest`만 남기고 `*qjsbc.File`·`*ir.Func`를 즉시 GC에 놓아주며, `Module.Close()`가 `wasmtime.Module.Close()`를 멱등하게 호출한다.

#### (4) `Module.Bind` 가드 래퍼 및 `qngg` 본체 확장 상세 (P0-1, P1-7, P2-7~9)
- **`qjswasm/helpers.c` 추가 함수 (~22줄)**:
  ```c
  // out[0]: JSTypedArrayEnum (0..11), out[1]: linear memory offset, out[2]: byte length, out[3]: immutable (0/1)
  // TypedArray가 아니거나 detached 버퍼이면 예외를 남기지 않고 -1을 반환한다.
  int QJS_GetTypedArrayInfo(JSContext *ctx, JSValueConst obj, uint32_t *out) {
      int kind = JS_GetTypedArrayType(obj);
      if (kind < 0)
          return -1;
      size_t byte_offset = 0, byte_len = 0;
      JSValue ab = JS_GetTypedArrayBuffer(ctx, obj, &byte_offset, &byte_len, NULL);
      if (JS_IsException(ab)) {
          JS_FreeValue(ctx, JS_GetException(ctx));
          return -1;
      }
      size_t ab_len = 0;
      uint8_t *data = JS_GetArrayBuffer(ctx, &ab_len, ab);
      int immutable = JS_IsImmutableArrayBuffer(ab) > 0 ? 1 : 0;
      JS_FreeValue(ctx, ab);
      if (!data && (byte_len != 0 || JS_HasException(ctx))) {
          if (JS_HasException(ctx))
              JS_FreeValue(ctx, JS_GetException(ctx));
          return -1;
      }
      if (byte_offset > ab_len || byte_len > ab_len - byte_offset)
          return -1;
      out[0] = (uint32_t)kind;
      out[1] = data ? (uint32_t)(uintptr_t)(data + byte_offset) : 0;
      out[2] = (uint32_t)byte_len;
      out[3] = (uint32_t)immutable;
      return 0;
  }
  ```
  - `qjswasm/qjswasm.cmake`에 `"LINKER:--export=QJS_GetTypedArrayInfo"` 1줄 추가 후 `make build-linux`로 재현 가능 `qjs.wasm` 갱신.
- **`Module.Bind` 원자적 설치·가드·해제 프로토콜**:
  1. `m.IsESModule()`이면 즉시 `ErrESModuleBind` 반환. 해당 `rt`에 이미 활성 `Binding`이 있으면 `ErrAlreadyBound` 반환.
  2. 전용 `inst, err := m.Instantiate(cfg.Instance)` 생성(실패 시 부작용 0).
  3. **사전 검증(Pre-flight)**: 설치 대상 전역 프로퍼티들을 `Object.getOwnPropertyDescriptor(globalThis, name)`로 조회해 모두 쓰기/재구성 가능한 데이터 디스크립터(`value`가 함수이고 `getter`/`setter`가 아님)인지와 전역 `StaticConst` 가정이 `Object.is`로 일치하는지 확인한다. 하나라도 어긋나면 `inst.Close()` 후 `*BindError` 반환(반쪽 설치 0건!).
  4. **JS 가드 래퍼 생성 및 단일 트랜잭션 설치**:
     - 비공개 심벌 `const BAIL = Symbol("aot.bail")`과 `const state = { live: true }`를 클로저로 공유한다.
     - 각 함수마다 원본 `orig`와 동일한 형식 매개변수 개수(`a0, a1, ...`)를 갖는 JS 래퍼를 생성하고 `Object.defineProperty`로 `orig.name`을 복원한다:
       - `new.target !== undefined` → `Reflect.construct(orig, arguments, new.target)` (`new F()` 완벽 지원).
       - `!state.live` → `orig.apply(this, arguments)` (`Binding.Close()` 후 외부에 캡처된 래퍼 참조 호출 시에도 안전 폴백!).
       - 숫자 매개변수는 `typeof a_i === "number"`로 검사(`NaN`, `±Infinity`는 통과하고, 누락 인자 `undefined`·문자열 `"1"`·객체는 즉시 `orig.apply(this, arguments)`로 폴백, 초과 인자는 무시).
       - `!cfg.TrustedBindings`일 때 의존 바인딩(`depFuncs`, `Math`, 사용된 `Math.*`, `TypedArray` 생성자)이 `Bind`(또는 `aot.Load`의 사전 스냅샷) 시점 참조와 동일한지 데이터 프로퍼티 기준으로 검사한다(접근자 프로퍼티로 변조된 경우 getter를 실행하지 않고 즉시 폴백!).
     - Go `native` 콜백(`qngg.Function`):
       - `*qngg.Value`에서 `Float64()`를 직접 추출(`functojs.go` 미경유 → `NaN`/`±Infinity` 예외 없음).
       - 배열 매개변수는 `TypedArrayInfo()`로 `Kind == qngg.TypedArrayFloat64` 및 `Mutated` 시 `!Immutable`을 검증한다(일반 `Array`, `Uint8Array`, `DataView`, `Proxy`, `constructor.name` 스푸핑 객체, detached 버퍼 모두 `BAIL` 반환 → `GuardDeclines++` 후 `orig.apply`).
       - `fn.exec` 실행 중 `*TrapError`(`TrapRangeError`, `TrapStackOverflow`, `TrapOutOfBounds`, `TrapUninitialized`, `TrapMemoryLimit`)가 발생하면 **JS TypedArray에 아무것도 쓰지 않은 상태이므로** `BAIL`을 반환(`DeoptBailouts++`)하여 QuickJS 인터프리터가 정확한 JS 예외(`RangeError`, `ReferenceError`)나 `undefined` 결과를 그대로 내게 한다. 단, `qngg.ErrInterrupted`는 재실행하지 않고 즉시 전파한다.
       - 성공 시 dirty span을 `WriteTypedArrayBytes`로 일괄 반영하고 `ReturnKind`에 맞춰 `rt.NewFloat64` / `rt.NewBool` / `rt.NewUndefined`를 반환한다(`NativeCalls++`).
  5. **`Binding.Close()` 및 `qngg.Pool` 연동**:
     - `state.live = false` 전환 → `globalThis`의 현재 디스크립터 `value === wrapper`인 항목만 `orig`로 복원(사용자가 런타임 중 재대입한 전역은 덮어쓰지 않음) → 보유 `*qngg.Value` 해제 → 전용 `inst.Close()`.
     - **`qngg.Pool` 표준 패턴**: 베이스 `Snapshot`은 `Bind` **이전**(순수 JS 상태, `r.registry.Len() == 0`)에 캡처하고, `Module` 1개를 고루틴 간 공유하며 `NewPool`의 `setup` 콜백(또는 `Pool.Do` 스코프)에서 각 워커 `rt`마다 `mod.Bind(rt)`를 수행한다.

---

## 4. 의미 있는 검증 및 퍼징 전략

형식적인 라인 커버리지 테스트를 배제하고, 기존 `aot_test.go`의 `assert.InDelta(float64)`(타입 소실·`±0`·1 ULP 은폐)를 전면 삭제한 뒤 아래 3층 검증 체계로 교체한다.

### 4.1 타입·비트 단위 차등 오라클 (`Observation`)

모든 정확성 테스트와 차등 퍼저는 단일 호출의 외부 관찰 가능 상태 전체를 비교하는 `Observation` 오라클을 사용한다:

```go
type Observation struct {
	Type      string   // "undefined" | "boolean" | "number" | "string" | "object" | "throw:<ErrorName>"
	Bool      bool     // Type == "boolean"
	NumBits   uint64   // Type == "number": canonical NaN 정규화 후 math.Float64bits (±0 엄격 구분!)
	ArrayBits [][]byte // 호출 종료 후 모든 배열 인자의 전체 바이트 스냅샷
}
```

- **절대 불변식 1 (`Bind` 투명성)**: 모든 입력 프로그램과 모든 인자 조합(타입 위반·스푸핑·OOB·트랩 포함)에서 `ObserveBound == ObserveQuickJS`가 **예외 없이 100% 성립**해야 한다(초월함수는 기본 모드에서 `ulpDiff <= 2`, `StrictTranscendentals: true`에서 `0 ULP` 비트 일치).
- **절대 불변식 2 (직접 호출 정합성)**: 컴파일된 함수의 `Func.Call`이 `*TrapError` 없이 반환하면 `ObserveDirect == ObserveQuickJS`가 비트 단위로 성립해야 하며, `*TrapError`를 반환한 경우 QuickJS 결과는 예외(`RangeError`/`ReferenceError`)이거나 OOB `undefined` 관찰 경로여야 한다.
- **절대 불변식 3 (내부 무결성)**: 어떤 입력에서도 Go `panic`, `*InternalError`, Wasmtime 모듈 검증 실패가 발생하면 즉시 테스트 실패다.

### 4.2 5대 퍼즈 타깃 (`testing.F`)

1. **`internal/qjsbc.FuzzDecode`**:
   - 시드: 실제 `rt.Compile`이 생성한 스크립트/ESM, 음수 `int32`(`-1`, `MinInt32`), Latin-1(`café`), 비-BMP 유니코드, tagged template(`` tag`a` ``), 정규식, BigInt, 중첩 함수/배열 + 손상 헤더/극단 ULEB.
   - 검증 불변식: 패닉/스택 오버플로 0건, 누적 할당 메모리가 입력 크기와 `CompileLimits`에 선형 유계, 성공 시 `pos == len(buf)` 완전 소비.
2. **`internal/qjsbc.FuzzDecodeCompiled`**:
   - 문법 생성기로 만든 유효 JS 소스를 `rt.Compile`로 직렬화한 뒤 `qjsbc.Decode` 실행 → 디코드 실패 0건, 최상위 함수 이름 및 `DefinedArgCount`(`f.length`)가 QuickJS 리플렉션 값과 100% 일치.
3. **`aot.FuzzCompileMutated`**:
   - 유효한 `BC_VERSION 29` 바이트코드의 명령어/테이블 바이트를 무작위 변조한 뒤 **`bcChecksum`을 재계산해 주입**하는 구조 인지 뮤테이터(`CompileBytecode` 공격 시뮬레이션).
   - 검증 불변식: 패닉 0건, `*InternalError` 0건, 컴파일된 모든 함수가 `ir.Verify` 및 `wasmtime.NewModule` 검증을 통과하고 짧은 타임아웃 `ctx`로 실행 시 호스트가 완전히 안전함.
4. **`aot.FuzzDifferential`**:
   - 퍼즈 엔트로피로 타입 인지 JS AST 생성기(산술/비트/`%`/`**`/`Math.*`, `if`/`switch`/중첩 루프/labeled `break`·`continue`, 삼항 배열 선택 `flag ? a : b`, 다중 `new TypedArray`, `g(a, (a=b))`, 로컬 별칭, 상호 호출, 루프 내 단명 할당, 의도적 타입 혼합/미초기화 `var`/OOB 인덱스) + 경계값 인자 풀(`±0`, `NaN`, `±Inf`, `-0.5`, `0.49999999999999994`, `1.5`, `2^31`, `2^32`, `2^52+1`, `2^63`, `1e20`, `1e22`, 동일/중첩 `subarray`, 문자열, 일반 `Array`, 스푸핑 객체)을 조합해 `ObserveQuickJS` vs `ObserveDirect` vs `ObserveBound` 3자 대조.
   - **공허함 방지(`TestGeneratorYield`)**: 고정 시드 1,000개 생성 시 최소 65% 이상이 실제 AOT 컴파일되어 `BindStats.NativeCalls > 0`을 기록함을 단언해, 전부 스킵/폴백되어 퍼저가 공회전하는 현상을 차단한다.
5. **`aot.FuzzNumericFastPath`**:
   - `%`, `ToInt32`/`ToUint32`, `Math.round`의 인라인 Wasm 고속 경로가 선택되는 모든 `float64` 비트 패턴에서 QuickJS 인터프리터 실행 결과와 `0 ULP` 비트 일치를 검증한다.

### 4.3 구조 및 수명주기 행위 불변식 스위트

- **φ 병렬 복사 순차화 속성 테스트**: 순열·순환(`a↔b↔c`)·팬아웃 복사에 대해 순차화된 대입 시퀀스 실행 결과가 동시 병렬 대입과 항상 일치함을 검증.
- **37개 리뷰·경계 재현 회귀표**: 섹션 6의 모든 반례를 단일 테이블 구동 테스트로 고정.
- **리소스·수명주기·보안 불변식**:
  - `rec(20000)` 스택 오버플로 트랩 100회 반복 후 `$heap == 16` 유지 및 차기 정상 호출 성공.
  - 타임아웃 인터럽트 후 동일 `Instance` 재호출 성공; 종료된 호출 1,000개의 지연 `cancel()`이 다른 실행 중 인스턴스의 epoch 콜백을 깨우지 않음; 슬라이스 필드를 가진 비비교 가능 `context.Context` 재사용 무패닉.
  - `go test -race` 하에서 단일 `Module` 다중 고루틴 동시 `Instantiate`/`Bind` 안전성 및 단일 `Instance` 동시 진입 시 `ErrConcurrentUse` 반환.
  - `Bind` 도중 `writable: false` 전역 주입 시 0..k-1 완전 롤백(`===` 보존), `Binding.Close()` 후 원본 복원 및 캡처된 래퍼 호출 시 원본 폴백.
  - `DirCache`: 2회차 `CacheHit() == true`, 타 모듈 아티팩트 파일 바꿔치기·봉투 변조·HMAC 불일치·심링크·느슨한 권한(`0o777`) 거부 후 자동 재컴파일, 읽기 전용 디렉터리에서 `Compile` 성공(`CacheHit() == false`).

---

## 5. 단계별 구현 로드맵 및 기술 부채 삭제 체크리스트

각 Phase는 독립적으로 빌드·테스트·병합 가능하며, 이전 단계의 임시 우회 코드를 남기지 않고 구 파일을 즉시 교체·삭제한다.

### Phase 1 — 차등 오라클 구축, 위험 API 격리, 하드닝 디코더 & 캐시 신뢰 경계
- **대상 결함**: P0-9, P0-10, P1-1, P1-5, P1-6, P1-8, P3-3(오류 분리)
- **구현 작업**:
  1. `aot/errors.go`, `aot/cache.go`(`Cache`, `NewDirCache`, `QAOT1` 봉투, `NewModuleDeserialize`, ABI 검증기) 작성.
  2. `aot/internal/qjsbc` 작성(`bcChecksum`, 예산/깊이 상한, 엄격 `uleb32`, ZigZag, Latin-1, `AtomID`, template `raw`, `FuncFlags`, `ModuleInfo`, 명령어 정규화 및 범위 검증) + `FuzzDecode` / `FuzzDecodeCompiled`.
  3. `Module.Close()`, 호출 진입+`defer` 아레나 리셋, 호출 단위 `context.AfterFunc` + `stop()`, `store.Limiter`, `busy` CAS 적용.
  4. 안전하지 않은 기존 `(*Instance).Attach`, `ParseBytecode`(및 공개 바이트코드 타입 6종), `Config.CacheDir`, `NewModuleDeserializeFile` 즉시 삭제.
- **검증 게이트**: `go test -race ./aot/...`, `FuzzDecode` 30초 무패닉/무누수, 캐시 변조·교체·권한·읽기전용 테스트 전수 통과.

### Phase 2 — `unit` 바인딩/추론기 + `ir` SSA 빌더/검증기 + `wasmgen` 전면 교체
- **대상 결함**: P0-2~8, P1-2~4, P2-1~6, P2-8(정적 분석/ESM), P2-9, P3-1, P3-2(공유 Linker, `return_call`, Go 슬라이스 병합 bulk copy), P3-3(`Func`/`Arg`/`Result`)
- **구현 작업**:
  1. `aot/internal/ir` (Braun SSA 빌더, `OpPhi`, `OOBNaN`/`OOBBail`, `ir.Verify`, 병렬 복사 순차화) 구현.
  2. `aot/internal/unit` (`ResolveBindings` 루트 추상 해석기, `Infer` SCC 파라미터/반환/별칭/의존성 고정점 추론기) 구현.
  3. `aot/internal/wasmgen` (구조화 CFG 방출, 내부 export `f0`/`$mem`/`$heap`/`$bail`, `i64` `$alloc`, 루프 아레나 리셋, 인라인 `Math.round`/`ToInt32`, `elemSpec` 테이블, `return_call`, `Manifest`) 구현.
  4. `aot/instance.go` (`Func`, `Arg`, `Result`, `CallFloat64`/`CallBool`, Go 슬라이스 반개구간 병합 및 리틀엔디안 청크 `copy`, 엔진 공유 `FuncNewUnchecked` Linker) 구현.
  5. 기존 `aot/analyze.go`, `aot/codegen.go`, `aot/bytecode.go`, `aot/wasm_emit.go` **4개 파일 완전 삭제**.
- **검증 게이트**: 직접 호출(`Func.Call`) 기준 리뷰 P0/P1/P2 수치·배열·별칭·메모리·트랩 회귀 케이스 100% 통과 + `FuzzCompileMutated` & `FuzzNumericFastPath` 통과.

### Phase 3 — `qngg` TypedArray 안전 브리지 & `Module.Bind` / `aot.Load`
- **대상 결함**: P0-1, P0-7(JS TypedArray 별칭 병합), P1-7, P2-7, P2-8(런타임 가드/`new F()`/`f.length`), P3-2(JS bulk write-back)
- **구현 작업**:
  1. `qjswasm/helpers.c`(`QJS_GetTypedArrayInfo`), `qjswasm/qjswasm.cmake` export 추가, `make build-linux`로 `qjs.wasm` 갱신, `qngg` `Value.TypedArrayInfo` / `ReadTypedArrayBytes` / `WriteTypedArrayBytes` 및 단위 테스트 추가.
  2. `aot/bind.go` (`Module.Bind`, `Binding.Close`, `aot.Load`, JS 가드 래퍼 생성기, 디스크립터 사전 검증·원자적 롤백, `BAIL` 무부작용 재실행, JS `Float64Array` 구간 병합 bulk copy) 구현.
- **검증 게이트**: `ObserveBound == ObserveQuickJS` 전 항목 통과, `Bind` 원자적 롤백/`Close` 복원/`qngg.Pool`(`WithSnapshotReset`) 통합 테스트 통과.

### Phase 4 — 차등 퍼징 고도화, 확장 커버리지 마무리 및 문서화
- **대상 결함**: P3-1(확장 TypedArray 9종·`to_propkey2`·가변 `min/max`·`Number.isNaN`/`isFinite`), P3-4
- **구현 작업**:
  1. `aot/aot_fuzz_test.go` (`FuzzDifferential` + `TestGeneratorYield` 컴파일 수율 단언) 완성 및 코퍼스 축적.
  2. `aot/example_test.go`, `README.md`, `README.ko.md`를 새 `Compile`/`Func`/`Bind`/`Load`/`DirCache`/`Pool` API와 명확한 보안·ULP·동시성 계약으로 갱신.
- **검증 게이트**: `./test.sh`, `golangci-lint run`, `make verify-wasm` 클린 통과 및 기존 벤치마크(`Factorial`, `Sieve100k`, `Fib30`, `FloatMath100k`) 동급 이상 성능 확인.

### 기술 부채 영구 삭제 체크리스트
- [ ] `aot/analyze.go` 및 `aot/codegen.go`의 이중 심볼릭 스택 시뮬레이터(`simInst` / `emitInst`) 삭제
- [ ] `symVal.taSlot`, `symVal.taIsArg`, `tempTAPtr`, `tempTALen`, 전역 `plan.varTA` 삭제
- [ ] `emitDispatcher`, `pcLocal` 및 코드젠 내부의 모든 `panic(...)` 호출 삭제
- [ ] `ParseBytecode` 및 `BytecodeFile`, `FuncBytecode`(`CPool []any`), `Inst`, `VarDef`, `ClosureVar` 공개 심벌 삭제
- [ ] `resolveAtomIdx`의 `"<atom:N>"` 문자열 폴백 및 `sleb128()` 오구현 삭제
- [ ] `inferParamKinds`의 `i+1/i+2/i+3` 고정 오프셋 창 매칭 및 `extractConstGlobals`의 `Insts[i-1]` 휴리스틱 삭제
- [ ] `compiledFuncMeta.fn *FuncBytecode` 장기 메모리 참조 삭제
- [ ] `Config.CacheDir`, `hash/fnv` 64비트 캐시 키, `wasmtime.NewModuleDeserializeFile` 삭제
- [ ] `Instantiate`마다 반복되던 `wasmtime.NewLinker` + 리플렉션 `FuncWrap` 삭제
- [ ] `(*Instance).Attach`, `makeNumericHostFunc`(리플렉션 `functojs.go` 경유), `isFloat64Array`(`constructor.name` 스푸핑 취약 검사), `writeBackJSArray`(원소별 `SetIndex` 루프) 삭제
- [ ] `aot_test.go`의 `float64` 평탄화 `assert.InDelta` 비교 삭제

---

## 6. 리뷰 지적 사항(31건) + 추가 발견 경계 결함(6건) 전수 매핑표

| ID | 결함 요약 | 최종 해결 구조 | 설계 절 | 검증 수단 |
| --- | --- | --- | --- | --- |
| **P0-1** | `Attach` JS 타입(`bool`/`undefined`)·인자 수·`NaN`/`Inf`·문자열 의미 파괴 | SSA `TNumber`/`TBool`/`TUndef` 격자 + 단일 반환 추론 + `Module.Bind` JS 가드 래퍼 + `*qngg.Value` 직접 추출 + `Result` | 2.2, 3.2, 3.4(4) | `Observation` 타입 경계 회귀표, `FuzzDifferential` |
| **P0-2** | CFG 합류점(`flag ? a : b`) TypedArray 정체성 소실 | 배열을 `(ptr, len)` SSA 값 쌍으로 표현 + `OpPhi` 임계 간선 병렬 복사 | 3.2(2), 3.3(1) | `pick(a,b,flag)` 회귀, φ 병렬 복사 속성 테스트 |
| **P0-3** | 단일 `tempTAPtr` 덮어쓰기 및 `g(a, (a=b))` 인자 평가 별칭 오염 | SSA 정의별 독립 Wasm 로컬 + 추상 스택은 불변 `*ir.Value` 참조만 보관 | 3.2(2), 3.3(1) | `len2(new F64, new F64)`·`g(a,(a=b))` 회귀 |
| **P0-4** | `plan.varTA` 소급 적용 및 `set_arg`/`set_loc` 타입 미검증 | SSA 버전별 값 타입 분리 + 단일 `writeSlot` + 엄격 `OpPhi` 동질성(`SkipTypeConflict`) | 3.2(2) | `conf(1)`·`(a=x)+1` 회귀, `FuzzDifferential` |
| **P0-5** | 혼합 타입 스택 `op_swap`에서 `f64` 값 미이동 | `swap`/`dup`/`nip`은 SSA 빌더 추상 스택 포인터 순열로 처리(방출 명령어 0개) | 3.2(2) | 혼합 스택 조작 회귀 및 `FuzzCompileMutated` |
| **P0-6** | `extractConstGlobals`가 `let`, 분기 `const`, 블록 `const`를 상수로 오인 | `unit.ResolveBindings` 루트 진입 지배 경로 추상 해석 + `DEFINE_GLOBAL_LEX_VAR & !WRITABLE` + `ScopeLevel == 0` + 전 파일 쓰기 스캔 | 3.2(1) | `let X` 변경·삼항/단락 `const`·블록 `const` 회귀 |
| **P0-7** | 로컬 별칭·하위 호출 write-back 누락 및 `f(x,x)` 중복 슬라이스 파괴 | SSA `OpPhi` 기원 집합 + 호출 그래프 SCC `Mutated` 전파 + `[addr, addr+len)` 반개구간 병합 적재/단일 커밋 | 3.2(3), 3.4(2) | 로컬 별칭·`fillTwice`·`f(x,x)`·중첩 `subarray` 회귀 |
| **P0-8** | `new TypedArray(536870913)` i32 오버플로·`memory.grow == -1` 무시·4 GiB 절삭 | 단일 `$alloc` 내부 함수(`i64` 산술, `ToIndex`, 2 GiB 상한, `grow == -1` 트랩 후 `$heap` 갱신) + Go `uint64` 검사 | 3.3(3), 3.4(2) | `536870913`·`-1` 할당 및 상한 초과 회귀 |
| **P0-9** | `BC_TAG_INT32` ZigZag, 8비트 Latin-1, `BC_TAG_TEMPLATE_OBJECT` `raw` 누락 | `internal/qjsbc` ZigZag 디코더, Latin-1→UTF-8 변환, template 후행 `raw` 소비 | 3.1(3) | `-1` 상수풀·`café`·`` tag`a` `` 공존 회귀, `FuzzDecodeCompiled` |
| **P0-10** | `CacheDir` `.cwasm` 역직렬화 신뢰 경계·`fnv64a`·`0o755`·시그니처 미검증 | `Config.Cache` 인터페이스 + `NewDirCache`(`SHA-256`, `QAOT1` 봉투, `0o700`/UID/`Lstat`, `WithHMACKey`, 인메모리 `NewModuleDeserialize`, `Manifest` 전체 ABI 대조) | 2.2, 3.4(3) | 타 모듈 파일 교체·봉투 변조·심링크·권한 거부 테스트 |
| **P1-1** | 악성 바이트코드 과다 할당(OOM)·재귀 스택 오버플로·체크섬/잉여 바이트 미검증 | `bcChecksum`(`0xFFFFFFFF` 불허), `r.count(minWire)` 예산 게이트, `MaxNesting`, 엄격 `uleb32`, EOF 완전 소비 | 3.1(1~3) | `FuzzDecode` (선형 메모리/시간 상한 검증) |
| **P1-2** | 불완전 Verifier, dead block 방출 패닉, 인덱스/종료자 미검증, `emitBranchTo` 패닉 | 디코드 시 인덱스/점프 경계 검증 + 도달 가능 RPO 블록만 SSA 구축 + `ir.Verify` + 무패닉 `error` 반환 | 3.1(4), 3.2(2), 3.3(1) | Dead block·잘못된 인덱스·`FuzzCompileMutated` |
| **P1-3** | `memory`/`__heap` 함수명 충돌 및 3회 중복 선언으로 모듈 전체 컴파일 실패 | 내부 export 네임스페이스(`f0`, `$mem`, `$heap`, `$bail`) + 단조 바인딩 격자(`Unique → Dynamic`) | 3.2(1), 3.3(2) | `function memory(){}`·3회 중복 선언 이웃 함수 생존 테스트 |
| **P1-4** | 선형 메모리 상한 부재 및 루프 내 단명 배열 누적(`loopAlloc(20000)`) | Wasm `maxPages=32768`(2 GiB) + `store.Limiter(MaxMemoryBytes)`(기본 64 MiB) + 비탈출 루프 헤더 `$heap` 복원 + `TrimAboveBytes` | 2.2, 3.3(3), 3.4(2) | `loopAlloc(20000)` 피크 페이지 불변 테스트, 한도 초과 트랩 테스트 |
| **P1-5** | 일반 Wasm 트랩(재귀 스택 오버플로 등) 후 `__heap` 영구 누수 | 최상위 호출 진입 시 + `defer` 양쪽에서 `$heap = 16`, `$bail = 0` 무조건 초기화 | 3.4(2) | `rec(20000)` 트랩 100회 후 `$heap` 및 재호출 검증 |
| **P1-6** | Epoch `unwatch` 누락, 비비교 `Context` 패닉, 복사 중 취소 미확인, 영구 잠금 | 호출 스코프 `AfterFunc` + `defer stop()`, `watched` 삭제, 16 MiB 청크 `ctx.Err()`, `SetEpochDeadline(1)` 재무장 재사용 | 3.4(2) | 지연 `cancel()` 격리, 슬라이스 필드 `Context`, 인터럽트 후 재사용 테스트 |
| **P1-7** | `Attach` 부분 설치, 원복 불가, 닫힌 인스턴스 참조, 다중 Runtime 경합 | `Module.Bind` 전용 `Instance` 소유 + 사전 디스크립터 검증/원자적 롤백 + `Binding.Close`(`state.live=false`) + `busy` CAS | 2.2, 3.4(2,4) | 부분 실패 롤백, `Close` 후 캡처 참조 폴백, `-race` 동시 호출 테스트 |
| **P1-8** | `Module.Close()` 부재, 캐시 I/O 실패 시 컴파일 중단, `*FuncBytecode` 장기 보유 | 멱등 `Module.Close()`, 오류 경로 모듈 즉시 해제, best-effort `Cache`, 런타임 메타데이터 경량화 | 2.2, 3.4(3) | 읽기 전용 `Cache` 성공 테스트, `Module.Close` 수명주기 테스트 |
| **P2-1** | `%` (`5.5 % Infinity`, `-4 % 2`, `-0 % 5`, `1e22 % 7`) 불일치 | 비음수 `int32` 인라인 고속 경로 + 공유 `env.fmod`(`math.Mod`) | 3.3(5) | 반례 전수 회귀 + `FuzzNumericFastPath` |
| **P2-2** | `ToInt32`/`ToUint32` 포화(`Infinity\|0`, `1e20\|0`, `2**63>>>0`, `u8[0]=Inf`) | 인라인 `\|x\| < 2^63` → `i64.trunc_sat_f64_s` + `env.to_int32_slow` 모듈로 변환(비트연산·정수 TA 스토어 공유) | 3.3(4,5) | 반례 전수 회귀 + `FuzzNumericFastPath` |
| **P2-3** | `**` / `Math.pow` (`1 ** NaN`, `(±1) ** Infinity`) `1` 오반환 | `env.pow`에서 `IsNaN(b) \|\| (Abs(a)==1 && IsInf(b,0))` → `NaN` 특례 적용 | 3.3(5) | `1**NaN`, `(-1)**Inf`, `NaN**0` 회귀 |
| **P2-4** | `Math.round` (`0.49999999999999994`, `2**52 + 1`, `-0.5`) 반올림 오차 | 순수 인라인 Wasm(`\|x\| >= 2^52` 조기 반환, `[-0.5, 0) → -0`, `floor(x)` + `x - f >= 0.5`) | 3.3(5) | 전 경계값 0-ULP 회귀 + `FuzzNumericFastPath` |
| **P2-5** | 미초기화 `var` `0` 오인, TDZ 무시, `undefined === undefined` 오동작 | `TUndef`/`TUninit` SSA 초기값 + 엄격 `OpPhi` 동질성 + 이종 `===` 상수 폴딩 + `BailTDZ` | 3.2(2) | `var s` 누적(n=0/n>0), TDZ `ReferenceError`, `undefined===undefined` 회귀 |
| **P2-6** | TypedArray 비정수 인덱스(`a[NaN]`, `a[-0.5]`, `a[1.5]`) 및 음수 길이 생성자 | 정규 정수 인덱스 검사(`f64(u32(idx)) == idx && idx < len`), `$alloc` `ToIndex` 검사(`BailRangeError`) | 3.3(3,4) | 비정수/음수 인덱스 읽기·쓰기 및 `new Float64Array(-1)` 회귀 |
| **P2-7** | 일반 `Array`·`constructor.name` 스푸핑·타 TypedArray 오처리 | `qngg.Value.TypedArrayInfo()` 내부 `JS_GetTypedArrayType` 브랜드 검증 → 비순수 `Float64Array`는 `BAIL` 폴백 | 2.3, 3.4(4) | 일반 `Array`, `Uint8Array`, `DataView`, `Proxy`, 스푸핑 객체 회귀 |
| **P2-8** | 동적 재대입 미반영, `inner` 이름 누출, `async`, `f.length`, `new F()`, ESM `Attach` | `FuncKind == Normal`, 선언 `AtomID` 바인딩, ESM `Exports` 매핑 + `ErrESModuleBind`, JS 가드 래퍼(`depsOk`, `new.target`, `length`) + `aot.Load` | 3.1(3), 3.2(1,3), 3.4(4) | `f`/`Math.sqrt` 교체, `inner`, `async`, `new F()`, ESM alias 회귀 |
| **P2-9** | 초월함수 1~2 ULP 차이 및 재귀 스택 트랩 오류 매핑 부재 | 기본 `<= 2 ULP` 명시 + `Config.StrictTranscendentals` 0-ULP 모드 + `TrapStackOverflow` 매핑(`Bind`에서는 `BAIL`→JS `RangeError`) + `MaxWasmStackBytes` | 2.2, 3.4(1,2,4) | `StrictTranscendentals` 0-ULP 테스트, `rec(20000)` `RangeError` 일치 테스트 |
| **P3-1** | 고정 창 파라미터 추론 한계 및 화살표/확장 TypedArray/`min`/`max`/`isNaN` 미지원 | SCC 제약 기반 `unit.Infer` + `const` 화살표 함수 + 9종 TypedArray `elemSpec` + 가변 `min`/`max` + `Number.isNaN`/`isFinite` + `to_propkey2` | 3.2(1,3), 3.3(4,5) | `a[i+1]`·래퍼 전달·확장 연산 회귀 및 `TestGeneratorYield` |
| **P3-2** | `SetIndex` 원소별 왕복 병목, 슬라이스 루프 복사, 매 호출 `NewLinker`, 꼬리 호출 스택 | `Read/WriteTypedArrayBytes` 단일 `copy`, 리틀엔디안 바이트 `copy`, 엔진 공유 `FuncNewUnchecked` Linker, `return_call` / self-tail loop | 2.3, 3.3(2), 3.4(1,2,4) | 10만 원소 bulk copy 벤치마크, 깊은 꼬리 재귀 O(1) 스택 테스트 |
| **P3-3** | 빈 모듈 `"closed"` 오보, `float64` 단일 반환, 동시성/`qngg.Pool` 계약 부재 | `ErrNotCompiled`/`ErrClosed`/`ErrConcurrentUse` 분리, `Result`/`*Func`, `Pool` + `Snapshot` 표준 패턴 명세 | 2.2, 3.4(4) | 빈 모듈·닫힌 모듈·`Pool`(`WithSnapshotReset`) 테스트 |
| **P3-4** | `InDelta` 근사 비교로 인한 테스트 사각지대 및 퍼저 부재 | `Observation` 타입·비트(`Object.is`) 오라클 + 5대 퍼즈 타깃 + `TestGeneratorYield` | 4.1 ~ 4.3 | `go test -fuzz=...` 및 CI 회귀 스위트 |
| **NEW-1** | 범위 밖 읽기 `return a[5]`가 JS `undefined` 대신 `NaN` 반환 | `OpArrayLoad` SSA 사용처 분석으로 `ToNumber`/`ToBool` 전용(`OOBNaN`)과 관찰 가능 문맥(`OOBBail` → `Bind` 재실행) 분리 | 3.2(2) | `return a[5]`, `a[5] === undefined`, `a[5] + 1` 차등 테스트 |
| **NEW-2** | 고립 UTF-16 서로게이트 식별자가 `U+FFFD` 변환 후 동일 문자열로 충돌 | 컴파일러 전 구간 식별자를 UTF-8 문자열이 아닌 `qjsbc.AtomID`로 비교, 비유효 UTF-16 이름은 공개 제외 | 3.1(3) | 고립 서로게이트 atom 쌍 충돌 방지 테스트 |
| **NEW-3** | 바이트코드 헤더 체크섬 `0xFFFFFFFF` 이스케이프 해치 악용 가능성 | `qjsbc.Decode`에서 `0xFFFFFFFF` 우회를 제거하고 항상 실제 `bcChecksum` 일치 요구 | 3.1(1) | `0xFFFFFFFF` 헤더 변조 바이트코드 거부 테스트 |
| **NEW-4** | `NewModuleDeserializeFile` 파일 경로 재오픈 TOCTOU 레이스 | `O_NOFOLLOW` 단일 FD 읽기 → 메모리 내 봉투/HMAC 검증 → 동일 슬라이스 `NewModuleDeserialize` | 3.4(3) | `DirCache` 인메모리 역직렬화 경로 단위 검증 |
| **NEW-5** | 대량 배열 write-back 도중 취소 시 절반만 반영된(torn) 배열 노출 | 스테이징 단계까지만 청크별 `ctx.Err()` 검사, 최종 취소 확인(커밋 선형화 지점) 이후에는 유한 `memcpy` 원자적 완결 | 3.4(2) | 취소 타이밍 주입 시 원본 배열 불변(all-or-nothing) 테스트 |
| **NEW-6** | `Bind` 호출 전 사용자가 이미 변조한 `Math.sqrt`를 정상 스냅샷으로 오인 | 내장 참조 캡처 → `Compile` → `Eval` → `Bind` 순서를 보장하는 `aot.Load` 제공 및 수동 `Bind` 전제 문서화 | 2.2, 3.4(4) | `Load` 경로 내장 객체 사전 변조 방어 테스트 |
