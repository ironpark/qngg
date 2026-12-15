# QNGG — Go용 샌드박스 JavaScript 런타임 (QuickJS-NG + Wasmtime)

<p align="center">
  <a href="https://pkg.go.dev/github.com/ironpark/qngg#section-readme" target="_blank" rel="noopener">
    <img src="https://img.shields.io/badge/go.dev-reference-blue?logo=go&logoColor=white" alt="Go.Dev reference" />
  </a>
  <a href="https://goreportcard.com/report/github.com/ironpark/qngg" target="_blank" rel="noopener">
    <img src="https://goreportcard.com/badge/github.com/ironpark/qngg" alt="go report card" />
  </a>
  <a href="https://github.com/ironpark/qngg/actions" target="_blank" rel="noopener">
    <img src="https://github.com/ironpark/qngg/actions/workflows/ci.yml/badge.svg" alt="test status" />
  </a>
  <a href="https://opensource.org/licenses/MIT" target="_blank" rel="noopener">
    <img src="https://img.shields.io/badge/license-MIT-brightgreen.svg" alt="MIT license" />
  </a>
</p>

<p align="center">
  <a href="README.md">English</a> | <strong>한국어</strong>
</p>

QNGG는 [QuickJS-NG](https://github.com/quickjs-ng/quickjs)와 [Wasmtime](https://wasmtime.dev/) 기반의 cgo 없는(cgo-free) WebAssembly 샌드박스 ES2023 JavaScript(및 선택적 TypeScript) 런타임입니다. `~48 µs`의 빠른 기동, `~31 µs` 스냅샷 격리 리셋, `context.Context` 기반 강제 중단, 순수 Go AOT 컴파일을 간결한 Go API로 제공합니다.

> `fastschema/qjs`에서 마이그레이션 중이신가요? [FORK.md](docs/FORK.md)(영문)를 참고하세요.

## 왜 QNGG인가요?

| 항목 | **QNGG** | [v8go](https://github.com/tommie/v8go) | [goja](https://github.com/dop251/goja) |
| --- | :---: | :---: | :---: |
| `CGO_ENABLED=0` & 크로스 컴파일 | ✅ | ❌ (cgo + V8 바이너리) | ✅ |
| ES2023, ESM, `async`/`await`, TLA | ✅ | ✅ | ES5.1 / 일부 ES6 |
| 통합 CJS + ESM 모듈 레지스트리 | ✅ (`registry`) | 직접 구현 | `goja_nodejs` (CJS) |
| 내장 TypeScript 지원 | ✅ (`typescript`) | ❌ (외부 트랜스파일) | ❌ (외부 트랜스파일) |
| `WebAssembly` JS API 및 `.wasm` 모듈 | ✅ (`webassembly`, 선택 WASI) | ✅ (V8 내장) | ❌ |
| 런타임별 메모리·스택 상한 | ✅ (Wasm 격리) | ✅ | ❌ |
| `context.Context`로 `for (;;) {}` 중단 | ✅ | 수동 `Terminate` | 수동 `Interrupt` |
| 격리 힙 스냅샷 리셋 | ✅ (**~31 µs**) | ❌ | ❌ |
| 동적 JS 속도 (Octane 2.0, `goja` 기준) | `3.3×` (`aot` 적용 시 **`21.8×`**) | **`~153×`** (V8 JIT) | `1×` (기준) |
| 기동 지연 | ~48 µs (`~31 µs` 복원) | ~510 µs | **~1.3 µs** |
| 최소 Go 버전 | Go 1.27+ | Go 1.19+ | Go 1.26+ |

**플러그인 시스템, 멀티테넌트 사용자 스크립트, 규칙·수식 엔진, 신뢰할 수 없는 코드 실행**처럼 cgo/V8 배포 부담 없이 최신 JS와 격리 보안을 함께 얻고 싶을 때 적합합니다.

## 빠른 시작

**Go 1.27+** 가 필요합니다. Wasmtime은 [wasmtime-pure-go](https://github.com/ironpark/wasmtime-pure-go)에 내장되어 있어 별도 C 툴체인이나 외부 라이브러리 설치가 필요 없습니다(`-tags wasmtime_noembed`로 제외하고 외부 라이브러리를 사용하는 방법은 [docs/wasmtime-library.ko.md](docs/wasmtime-library.ko.md) 참고).

```bash
go get github.com/ironpark/qngg
```

```ts
// scripts/checkout.ts
export type Item = { name: string; price: number; qty: number };

export function checkout(items: Item[]): number {
	return items.reduce((sum, it) => sum + it.price * it.qty, 0);
}
```

```go
package main

import (
	"context"
	"embed"
	"fmt"
	"log"
	"time"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	"github.com/ironpark/qngg/registry"
	"github.com/ironpark/qngg/typescript"
)

//go:embed scripts/*.ts
var scriptsFS embed.FS // embed.FS, fstest.MapFS, os.DirFS 등 모든 io/fs.FS 지원

func main() {
	reg := registry.New(
		registry.WithFS(scriptsFS),
		registry.WithTransformer(typescript.Transform), // 선택적 TypeScript 지원
	)

	rt, err := qngg.New(
		qngg.WithMemoryLimit(32<<20),          // JavaScript 힙 32 MiB
		qngg.WithCache(qngg.NewMemoryCache()), // qjs.wasm과 AOT가 함께 공유
		aot.WithAOT(),                         // 핫 함수 자동 AOT 컴파일
		registry.WithRegistry(reg),            // embed.FS를 ESM/CJS 모듈로 마운트
	)
	if err != nil {
		log.Fatal(err)
	}
	defer rt.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	total, err := rt.EvalAs[float64](ctx, `
		import { checkout } from "./scripts/checkout.ts";
		export default checkout([
			{ name: "apple", price: 1.25, qty: 3 },
			{ name: "pear",  price: 2.00, qty: 1 },
		]);
	`, qngg.WithModule())
	fmt.Println(total, err) // 5.75 <nil>
}
```

## 성능

<p align="center">
  <img src="docs/benchmarks.svg" alt="QNGG 성능 비교 (v8go/goja 정면 비교, Octane 2.0, Wasm SIMD128)" width="960" />
</p>

### 트레이드오프

- **QNGG**: cgo 없이 런타임별 Wasm 격리·메모리 상한·`~48 µs` 기동/`~31 µs` 스냅샷 리셋·빠른 JS→Go 호출(`v8go` 대비 `12×`)을 제공합니다. Octane 2.0 기준 인터프리터로 `goja`보다 **약 3.3배**, [`aot`](#사전-컴파일-program과-aot) 적용 시 **약 21.8배**(QuickJS-NG 대비 **6.55배**) 빠르며, Tier 2 AOT + 4× 언롤링 + SIMD128은 0-ULP QuickJS 동등성을 유지하며 수치·TypedArray 커널에서 V8과 대등하거나 앞섭니다(`aot.WithFastMath()` 사용 시 `Trig100k`도 V8 대비 `2.3×`).
- **v8go**: V8 최적화 JIT 덕분에 범용 동적 JS(Octane 2.0)에서는 QNGG `aot`보다 여전히 **약 7배**, 정확 0-ULP `Trig100k`에서는 **약 2.5배** 빠르지만, cgo·플랫폼별 V8 바이너리·느린 기동(`~510 µs`)·높은 Go↔V8 호출 비용이 따릅니다.
- **goja**: 순수 Go로 기동 속도(**1.3 µs** vs 48 µs)와 Go 힙 직접 연동이 가장 가볍지만, Octane 2.0 실행이 약 22배 느리고 스크립트별 메모리 상한이 없습니다.

> 상세 벤치마크 수치와 재현 방법: [benchmarks/README.md](benchmarks/README.md)

## 문서 안내

- **아래 목차**: [값과 `Scope`](#값과-scope) · [에러와 실행 중단](#에러와-실행-중단) · [Go↔JS 상호운용](#gojs-상호운용) · [결정적 샌드박스 훅](#결정적-샌드박스-훅) · [비동기, `Pool` & 스냅샷](#비동기-pool-스냅샷) · [모듈, `registry`, TypeScript & FS](#모듈-typescript-파일시스템) · [`Program` & `aot`](#사전-컴파일-program과-aot) · [옵션 레퍼런스](#옵션-레퍼런스) · [아키텍처와 보안](#아키텍처와-보안)
- **상세 문서**: [AOT 레퍼런스](docs/aot-reference.ko.md) · [AOT 컴파일러 아키텍처 (영문)](docs/aot.md) · [벤치마크 (영문)](benchmarks/README.md) · [소스 빌드 & 바이너리 검증 (영문)](docs/building.md) · [포크 변경점 (`fastschema/qjs`)](docs/FORK.md) · [pkg.go.dev](https://pkg.go.dev/github.com/ironpark/qngg)

---

## 값과 `Scope`

`*Value`는 Go 힙이 아닌 QuickJS 힙에 존재합니다. 여러 값을 다루는 블록에서는 **`rt.Scope()`**로 자동 해제(권장)하거나, 수동 `defer v.Free()` 및 원샷 제네릭 헬퍼(`EvalAs`, `EvalFileAs`, `RunAs`, `GetAs`, `IndexAs`, `CallAs`, `InvokeAs`)를 사용할 수 있습니다.

```go
s := rt.Scope()
defer s.Close() // 이 블록에서 생성된 모든 소유 *Value를 자동 해제

user := rt.NewObject()
_ = user.Set("name", "Alice")
tags, _ := rt.NewArrayOf("admin", "editor")
_ = user.Set("tags", tags)

firstTag, _ := tags.IndexAs[string](0) // "admin"
data, _ := user.Export()               // map[string]any{"name":"Alice", "tags":[]any{...}}

// s.Keep(v)를 호출하면 값을 바깥 Scope(또는 호출자 소유)로 승격합니다.
```

- **빌려온(borrowed) 값** (`rt.Global()`, `FunctionCall` 인자/`this`)은 `Free()`가 no-op이며, 콜백 밖에서 보관하려면 `Clone()`을 호출합니다.
- **메모리 누수 탐지**: `qngg.WithLeakCheck()` 또는 `QNGG_LEAKCHECK=1 go test ./...`로 실행하면 `rt.Close()` 시 미해제 `*Value`와 생성 스택을 보고합니다(`ErrLeakedValues`).
- **값 검사·조작**: `IsRegExp`, `IsProxyValue`, `IsNullOrUndefined`, `Equals`, `StrictEquals`, `InstanceOf`, `Prototype`/`SetPrototype`, `DefineProperty`, `ForOf`, `json.Marshal(val)`, `rt.GC()`, `rt.MemoryUsage()`.

## 에러와 실행 중단

JavaScript 예외는 `*qngg.Error`로 반환됩니다:
- `Name`, `Message`, `Stack` — 표준 JS 에러 정보 (`WithFilename("app.js")`로 스택 파일명 지정 가능).
- `Cause` + `Unwrap()` — Go → JS → Go 경계를 넘어도 원본 Go 에러를 유지하므로, JS가 `try/catch`로 잡았다가 다시 throw해도 `errors.Is`/`errors.As`가 동작합니다.
- `Value` — 비-Error 값(`throw { code: 404 }`)이나 Error 객체에 추가된 커스텀 열거 가능 프로퍼티를 Go 값으로 보존합니다.
- Go 콜백용 타입 생성자: `qngg.NewTypeError`, `NewRangeError`, `NewReferenceError`, `NewSyntaxError`.

**센티넬 에러** (`errors.Is`): `ErrInterrupted`, `ErrWasmTrap`, `ErrRuntimeClosed`, `ErrPoolClosed`, `ErrFreed`, `ErrLeakedValues`.

**인터럽션 모드** (`WithInterruption`):
- `InterruptDefault` (기본값): QuickJS 바이트코드 인터럽트 핸들러 — 연산 오버헤드 0%, JS 루프·재귀·정규식 역추적·타이머·비동기 Go 호출 중단.
- `InterruptStrict`: Wasmtime epoch 인터럽션(연산 오버헤드 ~20–30%) — 거대한 `JSON.stringify`/`indexOf` 같은 C 내장 함수 내부까지 ~1 ms 이내 강제 중단(신뢰할 수 없는 코드 권장).
- `InterruptDisabled`: 호출 시작 전에만 `ctx`를 검사.

> [!WARNING]
> `ErrInterrupted` 또는 `ErrWasmTrap` 이후의 런타임은 닫거나 `Runtime.Restore(snap)`으로 리셋하기 전까지 재사용할 수 없습니다(`WithSnapshotReset()`이 켜진 `Pool`은 자동 복구). `WithMemoryLimit` 초과는 잡을 수 없는 `InternalError`를 발생시키며, 값 해제 후 런타임은 계속 사용할 수 있습니다.

## Go↔JS 상호운용

`rt.Set`과 `rt.ToValue`는 기본형, 슬라이스/배열, 맵, 구조체, `time.Time`, `[]byte`(`ArrayBuffer`), `*big.Int`, 함수, 에러, 채널을 자동 변환합니다. `qngg.WithFieldNameMapper`로 구조체 필드·메서드 이름을 매핑할 수 있습니다(`TagFieldNameMapper("json", true)`, `UncapFieldNameMapper()` 등).

```go
type User struct {
	FirstName string `json:"firstName"`
}
func (u User) Greet(prefix string) string { return prefix + " " + u.FirstName }

rt, _ := qngg.New(qngg.WithFieldNameMapper(qngg.TagFieldNameMapper("json", true)))
defer rt.Close()

_ = rt.Set("user", User{FirstName: "Alice"})
msg, _ := rt.EvalAs[string](ctx, `user.greet("Hello")`) // "Hello Alice"

// JS 함수를 타입 지정 Go 함수로 변환 (선택적 선두 context.Context 지원):
fnVal, _ := rt.Eval(ctx, `(a, b) => a + b`)
defer fnVal.Free()
add, _ := fnVal.As[func(context.Context, int, int) (int, error)]()
sum, _ := add(ctx, 40, 2) // 42
```

- **저수준 콜백**: `rt.SetFunc("name", func(call *qngg.FunctionCall) (*qngg.Value, error) { ... })`로 리플렉션 없이 `*Value`에 직접 접근하고 타입 지정 JS 에러를 반환할 수 있습니다.
- **참조 전달**: `rt.NewProxyValue(ptr)`는 Go 값을 복사 없이 불투명 객체로 JS에 전달하며, JS GC 시 자동 해제됩니다.
- **동적 Proxy & 프로퍼티 디스크립터**: `qngg.DynamicObject`(`Get`/`Set`/`Has`/`Delete`/`Keys`)를 구현해 `rt.NewDynamicObject(d)`로 Go 기반 JS `Proxy`를 만들거나, `obj.DefineProperty("x", qngg.PropertyDescriptor{Getter: ..., Enumerable: true})`로 getter/setter·읽기 전용 속성을 정의할 수 있습니다.

## 결정적 샌드박스 훅

`console` 출력을 구조화해 수집하거나 `Date` / `Math.random`을 고정해 결정적 실행·정책 샌드박스·재현 가능한 테스트를 구성할 수 있습니다. 모든 훅은 `Runtime.Restore(snap)` 이후에도 자동 재설치되며, 미설정 시 오버헤드가 전혀 없습니다.

```go
rt, _ := qngg.New(
	qngg.WithConsoleHandler(func(msg qngg.ConsoleMessage) {
		log.Printf("[JS %s] %s", msg.Level, msg.Text())
	}),
	qngg.WithTimeSource(func() time.Time { return fixedTime }),
	qngg.WithRandSource(rng.Float64),
)
defer rt.Close()
```

## 비동기, `Pool`, 스냅샷

`Eval`은 이벤트 루프(마이크로태스크, 타이머, 비동기 Go 호출)를 자동 구동하고 반환된 Promise를 await합니다. 스크립트 최상위 `await`에는 `qngg.WithTopLevelAwait()`, 비엄격 모드에는 `qngg.WithNonStrict()`, 별도 고루틴에서 동시 실행되는 Promise 반환 함수에는 `qngg.Async(fn)`, 수동 제어에는 `rt.NewPromise()`, Go 측 대기에는 `promise.Await(ctx)`를 사용하세요.

```go
rt.Set("fetchUser", qngg.Async(func(ctx context.Context, id int) (User, error) {
	return db.LoadUser(ctx, id) // 별도 고루틴에서 병렬 실행
}))

out, _ := rt.EvalAs[string](ctx, `
	const [a, b] = await Promise.all([fetchUser(1), fetchUser(2)]);
	a.firstName + " & " + b.firstName;
`, qngg.WithTopLevelAwait())
```

### 런타임 풀 + `~31 µs` 스냅샷 격리

단일 `Runtime`은 한 고루틴에서만 사용합니다. JS 라이브러리를 한 번 로드해 불변 `Snapshot`을 캡처한 뒤 `WithSnapshotReset()`과 함께 `Pool`에 넘기면, 모든 동시 요청에 **~31 µs** 만에 깨끗하게 격리된 힙을 제공합니다(Wasmtime 스토어 재사용 + 중단된 런타임 자동 복구 포함):

```go
// 1. 순수 JS 라이브러리를 한 번 로드하고 불변 Snapshot 캡처
base, _ := qngg.New()
v, _ := base.Eval(ctx, `globalThis.render = (name) => prefix() + " " + name;`)
v.Free()
snap, _ := base.Snapshot()
base.Close()

// 2. 요청마다 ~31 µs 만에 격리 리셋되는 동시성 풀 생성
pool, _ := qngg.NewPool(8,
	qngg.WithRuntimeOptions(qngg.WithSnapshot(snap), qngg.WithMemoryLimit(16<<20)),
	qngg.WithSetup(func(rt *qngg.Runtime) error {
		return rt.Set("prefix", func() string { return "[Tenant]" })
	}),
	qngg.WithMaxActive(8),
	qngg.WithSnapshotReset(),
)
defer pool.Close()

msg, _ := pool.DoAs[string](ctx, func(ctx context.Context, rt *qngg.Runtime) (string, error) {
	return rt.EvalAs[string](ctx, `render("Alice")`)
})
```

> [!NOTE]
> `Snapshot()`은 순수 JS 힙 상태만 캡처합니다(활성 Go 함수/`ProxyValue` 제외). Go 바인딩은 `WithSetup` 또는 `snap.New(...)` 이후에 등록하고, `pool.Do` 안에서 만든 `*Value`는 반환 전 해제하세요(`rt.Scope()` 활용).

## 모듈, TypeScript, 파일시스템

- **내장 ES 모듈**: `rt.LoadModule(ctx, "math.js", src)` 또는 `qngg.WithModuleLoader(fn)`로 모듈을 제공하고 `qngg.WithModule()`(상대 경로는 `WithFilename`)로 평가합니다. 파일 실행은 `WithDir`/`WithFS` 기반 `EvalFile`/`EvalFileAs`/`LoadModuleFile`을 사용하세요.
- **통합 CJS + ESM 레지스트리 (`github.com/ironpark/qngg/registry`)**: `io/fs.FS`, 커스텀 로더, Node 스타일 경로 해석(`node_modules`, `package.json` `exports`/`main`), 네이티브 Go 모듈을 지원하며 CommonJS `require()`와 네이티브 QuickJS ES `import`가 같은 모듈 그래프를 공유합니다(누수 0; `Snapshot()` 전 `ms.Detach()` 호출).
- **선택적 TypeScript (`github.com/ironpark/qngg/typescript`)**: TypeScript 7의 Go 포트([exits](https://github.com/ironpark/exits)) + LRU 캐시. `qngg.WithTransform(typescript.Transform)`(또는 `registry.WithTransformer`)로 연결합니다. 타입 제거 전용이며 import할 때만 바이너리가 ~19 MB 증가합니다.
  - `typescript.Transform`은 인라인 소스 맵을 생성합니다. JavaScript 스택과 Go의 `qngg.Error.Stack`에는 QuickJS 구문 오류를 포함해 원본 파일명과 행·열이 표시됩니다. `typescript.Transpile`은 기존처럼 JavaScript 코드만 반환합니다.
  - QNGG는 컴파일할 때 단일 원본 v3 맵을 적용합니다. 파일명이 같아도 함수별 위치가 `Program.Bytes`, 스냅샷, 풀 재사용 시 유지됩니다. 마지막 줄의 `//# sourceMappingURL=data:application/json;base64,...` 주석을 읽고 호출자가 지정한 파일명을 사용합니다. 외부 URL은 읽지 않으며 맵이 잘못됐거나 크기 제한(Base64 데이터와 디코딩한 표 각각 4 MiB)을 넘으면 생성된 코드의 위치를 표시합니다.
- **선택적 WebAssembly JS API (`github.com/ironpark/qngg/webassembly`)**: 브라우저·Node와 호환되는 `globalThis.WebAssembly`(`Module`, `Instance`, `Memory`, `Table`, `Global`, `validate`, 병렬 비동기 `compile`/`instantiate`, `compileStreaming`/`instantiateStreaming`)를 내장 Wasmtime JIT로 제공합니다. 런타임별 격리 `Store` 리소스 상한, `try/catch`로 가로챌 수 없는 `context.Context` 인터럽트, 선택적 샌드박스 WASI(`WithWASI`), `.wasm` ESM/CJS `import`(`Transform`/`ChainTransform`)를 지원하며 `webassembly.WithWebAssembly(...)`로 연결합니다.
- **가상 파일시스템 (`WithFS` / `WithWritableFS`)**: 임의의 `qngg.FS`를 `/`에 마운트합니다([afero](https://github.com/spf13/afero) 백엔드는 `qngg.AdaptFS(afero.NewMemMapFs())`로 래핑). 기본 읽기 전용이며 심볼릭 링크는 거부됩니다.

```go
reg := registry.New(
	registry.WithFS(appFS),
	registry.WithGlobalFolders("/node_modules"),
	registry.WithTransformer(typescript.Transform),
)
reg.RegisterNativeModule("env", func(rt *qngg.Runtime, module *qngg.Value) error {
	exports, _ := module.Get("exports")
	defer exports.Free()
	return exports.Set("version", "1.0.0")
})

ms, _ := reg.Enable(rt)
ns, _ := ms.Import(ctx, "./app.ts") // import와 require() 모두 지원
defer ns.Free()

// 또는 qngg.New에 선언적으로 연결 (Restore / Pool 리셋 후에도 자동 재연결):
rt, _ := qngg.New(registry.WithRegistry(reg))
defer rt.Close()
```

### Go 바인딩의 TypeScript 선언 생성

`github.com/ironpark/qngg/typescript/dts`로 `rt.Set`에 전달한 값과 네이티브 모듈의 내보내기 항목을 선언합니다. 생성한 파일을 TypeScript 프로젝트에 포함하면 에디터 자동 완성과 `tsc` 타입 검사를 사용할 수 있습니다.

```go
var b dts.Builder
b.Global("greet", func(name string) string { return "Hello " + name })
b.Module("env", map[string]any{"version": "1.0.0"})
src, err := b.Render()
if err != nil {
    return err
}
return os.WriteFile("host.d.ts", []byte(src), 0o644)
```

런타임에서 필드 이름 매퍼를 설정했다면 `b.FieldNameMapper`에도 같은 매퍼를 지정하세요. `qngg.Async(fn)`을 넘기면 Promise를 반환하는 함수로 선언됩니다. 빌더는 런타임에 값을 등록하거나 모듈 로더를 실행하지 않습니다.

## 사전 컴파일 `*Program`과 AOT

### 사전 컴파일 `*Program` (파싱 생략)

`Runtime` 생성 없이 스크립트·모듈을 한 번 컴파일해 불변 `*Program`으로 보관하고 여러 런타임이나 `Pool`에서 실행할 수 있습니다(`prog.Bytes()` / `qngg.ProgramFromBytes`로 직렬화 가능):

```go
prog, _ := qngg.Compile(`function fib(n) { return n < 2 ? n : fib(n-1) + fib(n-2); } fib(20)`)
n, _ := rt.RunAs[int32](ctx, prog) // 6765
```

### 순수 Go 2단계 AOT (`github.com/ironpark/qngg/aot`)

QuickJS-NG 바이트코드를 `CGO_ENABLED=0` 환경에서 Wasmtime Cranelift 네이티브 코드로 직접 컴파일하며 QuickJS와 비트 일치하는 결과를 보장합니다:

- **MIR O0 + O2 — 범용 동적 JS** (`aot.WithAOT`, `aot.Eval`, `aot.EnableTierUp`, `aot.EnableRegExpJIT`): 객체·클로저·클래스·배열·정규식을 포함한 일반 JS를 QuickJS-NG 대비 ~6.6배(Octane 2.0 기준 `goja` 대비 **21.8배**) 가속하며 적격 수치·TypedArray 루프는 Tier 2 SIMD128로 자동 승격합니다. `qngg.New`나 `Pool`의 `WithRuntimeOptions`에 `aot.WithAOT()`만 넘기면 별도 `Close()` 없이 `rt.Close()` 시 자동 정리되고 `Restore` 후 자동 재연결되며 `qngg.WithCache`를 자동 상속합니다.
- **Tier 2 — 수치·TypedArray 커널** (`aot.Load`, `aot.Compile`): 언박싱 `f64`/`i32` + 자동 Wasm SIMD128(`v128`) 벡터화로 스칼라 **15배~71배**, TypedArray 루프 최대 **79배** 추가 SIMD 가속을 제공합니다(공유 메모리 제로카피 JS 디스패치 또는 무할당 Go `Func.CallFloat64` 직접 호출).

```go
// Tier 1: 선언적 한 줄 — WithCache 자동 상속 & rt.Close() 시 자동 정리!
cache := qngg.NewMemoryCache() // 또는 qngg.NewDirCache("/var/cache/qngg")
rt, _ := qngg.New(
	qngg.WithCache(cache),
	aot.WithAOT(), // 선택: aot.WithThreshold(50), aot.WithCache(...)
)
defer rt.Close()

// Tier 2: 수치·Float64Array 커널용 공유 메모리 제로카피 AOT
mod, binding, _ := aot.Load(ctx, rt, "kernels.js", kernelSrc, aot.Config{}, aot.BindConfig{
	TrustedBindings: true,
	SharedMemory:    true,
})
defer mod.Close()
defer binding.Close()
```

> 상세 가이드와 캐시 신뢰 경계는 [docs/aot-reference.ko.md](docs/aot-reference.ko.md) 및 [docs/aot.md](docs/aot.md)(영문)를 참고하세요.

## 옵션 레퍼런스

`qngg.New(opts...)`, `snap.New(opts...)`, `qngg.WithRuntimeOptions(opts...)`에 원하는 `qngg.Option`을 조합해 전달합니다:

| 옵션 | 설명 |
| --- | --- |
| `WithDir(dir)` / `WithWritableDir(dir)` | 호스트 디렉터리를 `"/"`로 마운트 (읽기 전용 / 쓰기 허용; `WithFS`와 상호 배타) |
| `WithFS(fsys)` / `WithWritableFS(fsys)` | 가상 `qngg.FS`를 `"/"`로 마운트 (`afero.Fs`는 `AdaptFS`로 감싸기) |
| `WithTransform(fn)` | 컴파일 전 소스 변환 (예: `typescript.Transform`) |
| `WithSourceMaps(enabled)` | 컴파일할 때 인라인 소스 맵 적용(기본값 `true`). `false`이면 생성된 코드의 위치를 사용합니다. 기존 바이트코드의 위치는 유지됩니다. |
| `WithModuleLoader(fn)` | 커스텀 ES 모듈 로더 (`fs.ErrNotExist` 시 `WithFS`/`WithDir`로 폴백) |
| `WithStdout(w)` / `WithStderr(w)` | `console` 및 `std.out`/`std.err` 출력 대상 지정 (기본값: 버림) |
| `WithConsoleHandler(fn)` | 구조화된 JS `console.{log,info,warn,error,debug}` 콜백 |
| `WithTimeSource(fn)` / `WithRandSource(fn)` | 결정적 `Date.now()`/`new Date()` 및 `Math.random()` 훅 |
| `WithFieldNameMapper(m)` | Go 구조체 필드·메서드 이름 매핑 (`TagFieldNameMapper`, `UncapFieldNameMapper`) |
| `WithMemoryLimit(n)` / `WithGCThreshold(n)` / `WithMaxStackSize(n)` | QuickJS 힙·GC·호출 스택 상한(바이트) |
| `WithInterruption(mode)` | `InterruptDefault`, `InterruptStrict`(Wasmtime epoch), `InterruptDisabled` |
| `WithCache(c)` | `qjs.wasm`과 `aot`가 함께 공유하는 통합 `qngg.Cache` (`NewMemoryCache()`, `NewDirCache(dir)`, 커스텀 구현) |
| `WithCacheDir(dir)` / `WithDisableBuildCache()` | QuickJS Wasm 모듈 전용 디스크·인메모리 캐시 제어 |
| `WithSnapshot(snap)` | `Runtime.Snapshot`에서 초기화된 JS 상태 복원 |
| `WithExtension(fn)` | 라이프사이클 확장 조립 (`aot.WithAOT()`, `registry.WithRegistry(reg)`, `webassembly.WithWebAssembly()`, 커스텀 확장 — 자동 정리·`Restore` 재연결) |
| `WithLeakCheck()` | `*Value` 생성 스택을 기록해 `Close()` 시 누수 보고 |
| `WithMaxAOTTableSlots(n)` | 공유 메모리 AOT용 동적 `__indirect_function_table` 슬롯 상한 (기본 32,768) |

## 아키텍처와 보안

각 `Runtime`은 독립된 Wasmtime 인스턴스와 선형 메모리 안에서 QuickJS-NG(`qjs.wasm`)를 실행합니다. 기본적으로 네트워크·환경 변수·파일시스템 접근이 모두 차단되고 stdio 출력도 버려집니다. 컴파일된 `qjs.wasm` 모듈은 런타임 간 공유되며 `WithCacheDir`로 프로세스 재시작 간 캐싱할 수 있습니다.

- **내장 라이브러리 없이 Wasmtime 사용하기** (`-tags wasmtime_noembed`, `WASMTIME_PURE_GO_LIB`, musl/Alpine): [docs/wasmtime-library.ko.md](docs/wasmtime-library.ko.md)를 참고하세요.
- **재현 가능한 `qjs.wasm`/`libm.wasm` 바이너리 검증 및 소스 빌드 방법**: [docs/building.md](docs/building.md)(영문)를 참고하세요.

## 라이선스 및 감사의 말

MIT License — [LICENSE](LICENSE). [QuickJS-NG](https://github.com/quickjs-ng/quickjs)(MIT), [Wasmtime](https://wasmtime.dev/) / [wasmtime-go](https://github.com/bytecodealliance/wasmtime-go)(Apache-2.0, [wasmtime-pure-go](https://github.com/ironpark/wasmtime-pure-go) 및 [purego](https://github.com/ebitengine/purego)로 포팅) 위에 만들어졌으며 [fastschema/qjs](https://github.com/fastschema/qjs)에서 포크되었습니다([FORK.md](docs/FORK.md)).
