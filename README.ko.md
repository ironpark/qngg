# QNGG - QuickJS-NG와 Wasmtime 기반 Go용 JavaScript 런타임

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

QNGG는 [QuickJS-NG](https://github.com/quickjs-ng/quickjs)(v0.18.0 이후 master)와 [Wasmtime](https://wasmtime.dev/)을 기반으로 만든 cgo 없는(cgo-free) 샌드박스 JavaScript 런타임입니다. 격리된 WebAssembly 인스턴스 안에서 최신 ES2023 JavaScript(및 선택적 TypeScript)를 실행하며, 1ms 미만의 빠른 시작 속도, `context.Context` 기반 실행 중단, 풍부한 Go–JS 상호운용을 제공합니다.

> `fastschema/qjs`에서 마이그레이션 중이신가요? [포크 소개](#포크-소개)와 [마이그레이션 가이드](docs/migration.md)를 참고하세요.

## 주요 특징

- **ES2023 JavaScript**: QuickJS-NG를 통해 ES 모듈, `async`/`await`, 최상위 `await`(top-level await)을 지원합니다.
- **선택적 TypeScript 지원**: `typescript` 패키지를 통해 TypeScript 7의 Go 포트로 `.ts`/`.mts` 파일과 import를 자동 컴파일합니다.
- **기본 샌드박스 격리**: 각 런타임은 독립된 WebAssembly 인스턴스에서 실행되며, 명시적으로 허용하지 않는 한 파일시스템·환경 변수·네트워크 접근이 차단되고 출력도 버려집니다.
- **중단 가능한 실행**: `context.Context` 취소나 데드라인으로 `for (;;) {}` 같은 무한 루프를 포함해 폭주하는 스크립트를 즉시 중단할 수 있습니다.
- **Go–JS 상호운용**: 구조체, 맵, 슬라이스, 함수, 채널을 양방향으로 변환하거나, `ProxyValue`로 Go 값을 복사 없이 참조 전달할 수 있습니다.
- **No cgo**: [wasmtime-pure-go](https://github.com/ironpark/wasmtime-pure-go)와 [purego](https://github.com/ebitengine/purego)를 통해 런타임에 Wasmtime을 로드하므로 `CGO_ENABLED=0` 빌드와 C 툴체인 없는 크로스 컴파일을 지원합니다.
- **빠른 기동 속도 및 스냅샷**: 새 런타임 생성이 1ms 미만이며, `Snapshot.New`로 사전 로드된 JS 힙을 ~0.22ms 만에 격리 복원하거나 `Runtime.Restore`로 기존 런타임을 **~32µs** 만에 제자리 리셋(초당 ~31,000회)할 수 있습니다.
- **순수 Go AOT 컴파일(`aot` 패키지)**: 수치·`Float64Array` 연산 JavaScript 함수를 QuickJS-NG 바이트코드에서 Core WebAssembly로 컴파일하고, Wasmtime Cranelift가 QuickJS와 비트 단위로 같은 결과를 내는 네이티브 코드로 실행합니다(내장 연산 벤치마크 기준 **14배~72배 가속**, 외부 툴체인 불필요). 컴파일된 함수는 Go에서 호출하거나 런타임에 투명하게 바인딩할 수 있으며, 미지원 함수는 QuickJS에 남습니다.

플러그인 시스템, 사용자 정의 규칙·수식 엔진, 템플릿 처리, 신뢰할 수 없는 코드 실행 등에 적합합니다.

## 빠른 시작

**Go 1.27** 이상이 필요합니다. Wasmtime 공유 라이브러리가 바이너리에 내장되어 있어 별도 설치가 필요하지 않습니다([Wasmtime 네이티브 라이브러리](#wasmtime-네이티브-라이브러리) 참고).

```bash
go get github.com/ironpark/qngg
```

```go
package main

import (
	"context"
	"fmt"
	"log"

	"github.com/ironpark/qngg"
)

func main() {
	rt, err := qngg.New(qngg.Config{})
	if err != nil {
		log.Fatal(err)
	}
	defer rt.Close()

	result, err := rt.Eval(context.Background(), "main.js", `
		const person = { name: "Alice", age: 30, city: "New York" };
		Object.entries(person).map(([k, v]) => k + ": " + v).join(", ");
	`)
	if err != nil {
		log.Fatal(err)
	}
	defer result.Free()

	fmt.Println(result.String()) // name: Alice, age: 30, city: New York
}
```

## 목차

- [핵심 개념](#핵심-개념) — [값과 메모리](#값과-메모리), [에러 처리](#에러-처리), [타임아웃과 취소](#타임아웃과-취소)
- [Go-JS 상호운용](#go-js-상호운용) — [Go 함수 등록](#go-함수-등록), [Go에서 JavaScript 호출](#go에서-javascript-호출), [타입 변환](#타입-변환), [ProxyValue](#proxyvalue)
- [비동기와 동시성](#비동기와-동시성) — [비동기 작업](#비동기-작업), [런타임 풀](#런타임-풀)
- [모듈, TypeScript, 파일시스템](#모듈-typescript-파일시스템) — [ES 모듈](#es-모듈), [TypeScript](#typescript), [가상 파일시스템](#가상-파일시스템), [바이트코드 컴파일](#바이트코드-컴파일), [런타임 스냅샷](#런타임-스냅샷), [AOT 컴파일](#aot-컴파일)
- [API 레퍼런스](#api-레퍼런스) — [핵심 타입](#핵심-타입), [주요 메서드](#주요-메서드), [설정 옵션](#설정-옵션)
- [성능](#성능) — [goja 및 v8go와의 비교](#goja-및-v8go와의-비교), [최적화 팁](#최적화-팁)
- [아키텍처와 보안](#아키텍처와-보안) — [아키텍처](#아키텍처), [보안](#보안), [Wasmtime 네이티브 라이브러리](#wasmtime-네이티브-라이브러리), [바이너리 검증](#바이너리-검증)
- [포크 소개](#포크-소개)
- [소스에서 빌드하기](#소스에서-빌드하기)
- [라이선스](#라이선스) & [감사의 말](#감사의-말)

---

*아래 코드 예제는 이미 생성된 런타임 `rt`와 컨텍스트 `ctx`가 있고, 감싸는 함수가 에러를 반환한다고 가정합니다.*

## 핵심 개념

### 값과 메모리

JavaScript 값은 Go 힙이 아니라 QuickJS 힙에 존재하므로 Go 가비지 컬렉터가 해제할 수 없습니다. 모든 메서드는 단 하나의 소유권 규칙을 따릅니다:

- **반환받은 모든 `*Value`는 호출자의 소유입니다** — 사용 후 `Free()`를 호출하세요.
- **메서드에 값을 전달해도 소유권은 넘어가지 않습니다** — 전달한 뒤에도 호출자가 `Free()`해야 합니다.
- **빌려온(borrowed) 값은 `Free()`가 no-op입니다**: `Runtime.Global()`, 그리고 `Function` 콜백의 인자와 `this`가 이에 해당합니다(콜백 반환 시까지만 유효하며, 더 오래 보관하려면 `Clone()`하세요).
- **`Function`에서 반환한 값**은 JavaScript로 소유권이 넘어갑니다.
- **`rt.Close()`**는 남은 모든 값을 해제하며, 이후 런타임이나 그 값에 접근하면 `ErrRuntimeClosed`로 실패합니다. 이미 해제된 값을 사용하면 `ErrFreed`가 반환됩니다.

```go
user := rt.NewObject()
defer user.Free()

name := rt.NewString("Alice")
defer name.Free()

if err := user.Set("name", name); err != nil { // name의 소유권은 여전히 호출자에게 있음
	return err
}

tags, err := rt.Eval(ctx, "tags.js", `["admin", "editor"]`)
if err != nil {
	return err
}
defer tags.Free()

if err := user.Set("tags", tags); err != nil {
	return err
}

if err := user.Set("age", 30); err != nil { // Go 값은 자동 변환됨
	return err
}

keys, err := user.Keys()       // [name tags age]
out, err := json.Marshal(user) // {"name":"Alice","tags":["admin","editor"],"age":30}
```

`Value.Type()`은 타입 이름(`"String"`, `"Array"`, `"Map"`, `"Object"` 등)을 반환하고, `Is*` 메서드로 타입을 판별할 수 있습니다. `String()`, `Int32()`, `Float64()` 등은 JavaScript 규칙대로 형변환하며, 에러를 반환하는 엄격한 변환이 필요하면 `Value.As[T]()`를 사용하세요. 중간 `*Value`를 직접 해제하지 않고 바로 Go 타입으로 변환하려면 `rt.EvalAs[T]`, `v.CallAs[T]`, `v.InvokeAs[T]`를 사용할 수 있습니다. `rt.GC()`로 QuickJS 가비지 컬렉션을 수동 실행하고, `rt.MemoryUsage()`로 QuickJS 힙 통계를 조회할 수 있습니다.

#### 메모리 누수 찾기

해제되지 않은 값은 런타임이 닫힐 때까지 QuickJS 힙에 남습니다. 누수 추적을 켜면 각 값의 생성 위치를 기록하며, `UnfreedValues()`로 미해제 값을 조회하고 `Close()` 시 `*LeakError`(`ErrLeakedValues`와 일치)로 누수 지점을 보고합니다.

```go
rt, _ := qngg.New(qngg.Config{LeakCheck: true})
name := rt.NewString("Alice") // 해제되지 않음

err := rt.Close()
// 1 value was not freed
//	1 × String created at main.run (/src/app/main.go:42)
```

코드 수정 없이 환경 변수 `QNGG_LEAKCHECK=1`로 모든 런타임에 누수 추적을 켤 수도 있습니다:

```bash
QNGG_LEAKCHECK=1 go test ./...
```

> [!NOTE]
> 스택 트레이스 기록은 값 생성에 오버헤드를 추가하므로 프로덕션에서는 꺼 두세요.

### 에러 처리

JavaScript에서 throw된 예외는 `Name`, `Message`, `Stack`을 담은 `*qngg.Error`로 반환됩니다. `Error` 객체를 throw하지 않고 그냥 평가 결과로 반환한 경우에는 Go 에러가 아닙니다.

```go
_, err := rt.Eval(ctx, "main.js", `JSON.parse("{")`)

var jsErr *qngg.Error
if errors.As(err, &jsErr) {
	fmt.Println(jsErr.Name)    // SyntaxError
	fmt.Println(jsErr.Message) // Expected property name or '}' in JSON at position 1 ...
	fmt.Println(jsErr.Stack)   // "at <eval> (main.js:1:5)"로 끝나는 JS 스택 트레이스
}
```

센티넬 에러는 `errors.Is`로 판별할 수 있습니다:

| 센티넬 | 의미 |
| --- | --- |
| `ErrInterrupted` | 호출의 `context.Context`가 취소되거나 데드라인을 초과함 |
| `ErrWasmTrap` | QuickJS Wasm 모듈이 트랩됨 (예: 기본값보다 큰 `MaxStackSize`에서 깊게 중첩된 코드가 네이티브 스택을 소진함). `ErrInterrupted`처럼 런타임을 닫거나 `Restore`로 리셋해야 함 |
| `ErrRuntimeClosed` | `Close()` 이후 런타임 또는 그 값에 접근함 |
| `ErrPoolClosed` | `Close()` 이후 `Pool`을 사용함 |
| `ErrFreed` | `Free()` 이후 `*Value`를 사용함 |
| `ErrLeakedValues` | `LeakCheck` 활성화 상태에서 `Close()` 시 미해제 값이 존재함 |

`Int32()`처럼 에러 반환값이 없는 메서드는 이 센티넬들로 패닉하며, 예외적으로 `String()`은 `<invalid qngg.Value>`를 반환합니다.

### 타임아웃과 취소

JavaScript를 실행하는 모든 호출은 `context.Context`를 받습니다. 컨텍스트가 취소되거나 데드라인이 지나면 무한 루프, 타이머 대기, 비동기 Go 함수 대기를 포함해 실행 중인 위치와 무관하게 즉시 중단되며 `ErrInterrupted`와 일치하는 에러를 반환합니다.

```go
ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
defer cancel()

_, err := rt.Eval(ctx, "untrusted.js", `for (;;) {}`)
fmt.Println(errors.Is(err, qngg.ErrInterrupted))      // true
fmt.Println(errors.Is(err, context.DeadlineExceeded)) // true
```

> [!WARNING]
> 중단(interruption)된 런타임의 내부 상태는 정의되지 않습니다. `Close()`로 정리하거나 `Runtime.Restore`로 스냅샷에서 리셋해 복구하기 전까지 이후 모든 호출은 실패합니다. `Pool`은 중단된 런타임을 자동으로 폐기하며, `WithSnapshotReset()`을 쓰면 복원해 재사용합니다.

기본 인터럽션은 QuickJS 내장 인터럽트 핸들러를 사용해 연산 오버헤드 없이 JS 루프·재귀·정규식 ReDoS·타이머·비동기 Go 호출을 중단합니다. 다만 실행 중인 내장 함수를 중간에 멈추지는 못하므로, 데드라인 시점에 실행 중이던 내장 함수가 끝날 때까지 호출이 늦게 반환됩니다. 수백 MB 문자열에 대한 `indexOf`나 `JSON.stringify`, 수백 KB 문자열에서 긴 패턴을 찾는 `indexOf`는 몇 초가 걸릴 수 있습니다. `Config.MemoryLimit`은 앞의 경우만 제한하고 뒤의 경우는 제한하지 못합니다. 순수 C 내장 함수 내부까지 Wasmtime epoch으로 1 ms 이내에 강제 중단하려면 `Config.StrictInterruption: true`를 설정하세요(연산 오버헤드 ~20–30%). 신뢰할 수 없는 코드에서 데드라인을 반드시 지켜야 할 때 사용합니다. 실행 중 중단을 완전히 끄고 호출 전 컨텍스트만 확인하려면 `Config.DisableInterruption: true`를 사용합니다.

> [!NOTE]
> `Config.MemoryLimit`을 넘으면 `InternalError: out of memory`가 발생하며, QuickJS-NG는 이 오류를 `try`/`catch`로 잡을 수 없게 합니다. 호출은 이름이 `InternalError`인 `*qngg.Error`로 실패하고, 런타임은 계속 사용할 수 있습니다.

---

## Go-JS 상호운용

### Go 함수 등록

`rt.Set`은 함수를 포함한 Go 값을 변환해 전역 변수에 바인딩합니다:

```go
if err := rt.Set("add", func(a, b int) int { return a + b }); err != nil {
	return err
}

err := rt.Set("lookup", func(ctx context.Context, id string) (string, error) {
	if id == "" {
		return "", errors.New("id is required")
	}
	return "user:" + id, nil
})
if err != nil {
	return err
}

result, err := rt.Eval(ctx, "main.js", `lookup(String(add(40, 2)))`)
if err != nil {
	return err
}
defer result.Free()
// result.String() == "user:42"
```

호출 변환 규칙:
- **매개변수**: `Value.As`와 동일한 규칙으로 변환됩니다. 누락된 인자는 제로 값이 되고, 남는 인자는 무시되며, 가변 인자(`...T`)는 나머지를 모아서 받습니다. 변환할 수 없는 인자(예: `int` 자리에 `"x"`)가 들어오면 JavaScript 예외가 발생합니다.
- **컨텍스트**: 첫 번째 매개변수가 `context.Context`이면 현재 스크립트 호출의 컨텍스트가 전달됩니다.
- **반환값**: 마지막 반환값인 `error`가 nil이 아니면 JavaScript 예외로 throw됩니다. 나머지 반환값이 하나면 그대로, 여러 개면 배열로 반환됩니다.

`*qngg.Value`에 직접 접근하거나 특정 JS 에러 타입을 throw하려면 `SetFunc`로 `qngg.Function`을 등록하세요:

```go
err := rt.SetFunc("describe", func(call *qngg.FunctionCall) (*qngg.Value, error) {
	if len(call.Args()) == 0 {
		return nil, &qngg.Error{Name: "TypeError", Message: "describe needs an argument"}
	}
	return call.Runtime().NewString(call.Arg(0).Type()), nil
})
// describe([1, 2]) === "Array"; describe() 호출 시 TypeError 발생
```

### Go에서 JavaScript 호출

`Invoke`(메서드 호출)나 `Call`(일반 함수 호출)로 직접 실행하거나, `As`로 JS 함수를 타입이 지정된 Go 함수로 변환할 수 있습니다:

```go
calc, err := rt.Eval(ctx, "calc.js", `({
	add: (a, b) => a + b,
	fail: () => { throw new RangeError("out of range") },
})`)
if err != nil {
	return err
}
defer calc.Free()

sum, err := calc.Invoke(ctx, "add", 1, 2) // Go 인자는 자동 변환됨
if err != nil {
	return err
}
defer sum.Free()
fmt.Println(sum.Int32()) // 3

_, err = calc.Invoke(ctx, "fail")
var jsErr *qngg.Error
if errors.As(err, &jsErr) {
	fmt.Println(jsErr.Name, jsErr.Message) // RangeError out of range
}

// JS 함수를 타입 지정 Go 함수로 변환 (선택적 선두 context.Context로 취소/타임아웃 전파)
addFn, _ := calc.Get("add")
defer addFn.Free()
add, err := addFn.As[func(context.Context, int, int) (int, error)]()
n, err := add(ctx, 40, 2) // 42
```

중간 `*Value`를 직접 `Free()`하지 않고 바로 Go 타입 결과를 얻으려면 `rt.EvalAs[T]`, `v.CallAs[T]`, `v.InvokeAs[T]`를 사용하세요.

### 타입 변환

`Runtime.ToValue`(및 `Set`)는 Go 값을 JavaScript로 변환하고, `Value.As[T]()`는 JavaScript 값을 원하는 Go 타입으로 변환합니다:

| Go | JavaScript |
| --- | --- |
| `bool`, 숫자, `string` | boolean, number, string |
| `nil`, nil 포인터·맵·슬라이스·채널 | `null` |
| `time.Time` | `Date` |
| `*big.Int` | `BigInt` (`As`는 범위가 맞는 Go 정수 타입으로도 변환 지원) |
| `[]byte` | `ArrayBuffer` (`As`는 TypedArray 및 `DataView`도 지원) |
| 슬라이스 및 배열 | `Array` (`As`는 `Set`도 지원) |
| 맵 | 객체 (`As`는 `Map`도 지원) |
| 구조체 | `json` 태그 이름을 따르는 공개 필드와 메서드를 가진 객체 |
| 함수 | 함수 ([Go 함수 등록](#go-함수-등록), [Go에서 JavaScript 호출](#go에서-javascript-호출) 참고) |
| 채널 (Go → JS) | 논블로킹 `send`, `receive`, `close`, `length`, `capacity` 메서드를 가진 객체 |
| `error` | `Error` |
| `*Value` | 해당 값 자체 (복제됨) |
| `NewProxyValue`로 감싼 값 | 불투명(opaque) 객체 ([ProxyValue](#proxyvalue) 참고) |

`As[any]()`는 적절한 Go 타입을 자동으로 선택합니다: 객체는 `map[string]any`, 배열은 `[]any`, 숫자는 `int` 또는 `float64`, BigInt는 `*big.Int`가 됩니다.

```go
type User struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

type Post struct {
	ID      int       `json:"id"`
	Title   string    `json:"title"`
	Author  User      `json:"author"`
	Created time.Time `json:"created"`
}

if err := rt.Set("user", User{ID: 1, Name: "Alice"}); err != nil {
	return err
}

result, err := rt.Eval(ctx, "main.js", `({
	id: 10,
	title: "Hello from " + user.name,
	author: user,
	created: new Date("2026-01-02T03:04:05Z"),
})`)
if err != nil {
	return err
}
defer result.Free()

post, err := result.As[Post]()
// post.Author.Name == "Alice", post.Created.Year() == 2026
```

### ProxyValue

`ToValue`는 값을 복사해서 전달하므로, 변환된 구조체를 Go 함수로 다시 받으면 원본이 아닌 새 복사본이 됩니다. `context.Context`, DB 커넥션, 큰 구조체처럼 Go 값을 JavaScript를 거쳐 **참조로 전달**하려면 `NewProxyValue`로 감싸세요. JavaScript에서는 내부를 들여다보거나 위조할 수 없는 불투명 객체로 보이며, Go 함수나 `As`에서 원본 Go 값을 그대로 되찾습니다.

```go
type Counter struct{ hits int }

counter := &Counter{}
if err := rt.Set("bump", func(c *Counter) int { c.hits++; return c.hits }); err != nil {
	return err
}

proxy := rt.NewProxyValue(counter)
defer proxy.Free()
if err := rt.Global().Set("counter", proxy); err != nil {
	return err
}

result, err := rt.Eval(ctx, "main.js", `bump(counter); bump(counter)`)
if err != nil {
	return err
}
defer result.Free()
// result.Int32() == 2, counter.hits == 2
```

---

## 비동기와 동시성

### 비동기 작업

`Eval`은 이벤트 루프(마이크로태스크, 타이머, 비동기 Go 호출)를 자동으로 실행하고 스크립트가 반환한 프로미스를 await합니다.

#### 동시 실행 Go 함수 (`qngg.Async`)

Go 함수를 `qngg.Async`로 감싸면 JavaScript에서 호출할 때마다 `Promise`를 반환하고 별도의 고루틴에서 실행됩니다. 여러 호출과 타이머, JavaScript 코드가 동시에 실행되며, 함수의 반환값으로 resolve되거나 에러·패닉 시 reject됩니다.

```go
rt.Set("fetchUser", qngg.Async(func(ctx context.Context, id int) (User, error) {
	return db.LoadUser(ctx, id) // 별도 고루틴에서 실행
}))

result, err := rt.Eval(ctx, "main.js", `
	const [a, b] = await Promise.all([fetchUser(1), fetchUser(2)]); // 병렬 실행
	a.name + " & " + b.name;
`, qngg.TopLevelAwait())
```

인자 변환은 고루틴 시작 전에, 결과 변환은 완료 후에 런타임의 고루틴에서 수행됩니다. 감싼 Go 함수 내부에서는 런타임이나 `*Value`에 직접 접근해서는 안 됩니다. 첫 번째 매개변수가 `context.Context`이면 호출의 컨텍스트를 받으며 호출과 함께 취소됩니다.

#### 수동 프로미스 (`NewPromise` / `Resolver`)

고루틴이나 콜백 흐름을 직접 제어해야 할 때는 `NewPromise`로 JS 프로미스와 스레드 안전한 `Resolver`를 생성할 수 있습니다:

```go
rt.SetFunc("download", func(call *qngg.FunctionCall) (*qngg.Value, error) {
	url := call.Arg(0).String() // 인자는 런타임 고루틴에서 읽기
	promise, res := call.Runtime().NewPromise()

	go func() {
		body, err := fetch(url)
		if err != nil {
			res.Reject(err)
			return
		}
		res.Resolve(body) // 런타임 고루틴에서 ToValue로 변환됨
	}()

	return promise, nil
})
```

- `Eval`과 `Await`은 컨텍스트가 종료될 때까지 대기 중인 모든 `Async` 호출과 `NewPromise` 프로미스를 기다립니다. 생성한 프로미스는 반드시 완료(settle)해야 하며, 미완료 상태로 가비지 컬렉션된 `Resolver`는 프로미스를 자동으로 reject합니다.
- 더 이상 완료될 수 있는 작업이 남아 있지 않은 프로미스를 await하면 멈추지 않고 즉시 에러를 반환합니다.
- `SetAsyncFunc`는 JavaScript에서 `async` 함수로 보이지만 런타임 고루틴에서 동기 실행되어 이미 완료된 프로미스를 반환하는 `Function`을 등록합니다.

#### Go에서 프로미스 대기

Go에서 비동기 JavaScript 함수를 호출한 뒤 결과를 기다리려면 `Value.Await`을 사용합니다:

```go
fn, _ := rt.Eval(ctx, "main.js", `async (x) => x * 2`)
defer fn.Free()

promise, _ := fn.Call(ctx, nil, 21)
defer promise.Free()

doubled, err := promise.Await(ctx)
if err != nil {
	return err
}
defer doubled.Free()
// doubled.Int32() == 42
```

### 런타임 풀

단일 `Runtime`은 동시 사용에 안전하지 않습니다. 여러 고루틴에서 JavaScript를 실행하려면 `Pool`을 사용해 각 호출에 전용 런타임을 할당하고 재사용하세요. `Do` 도중 패닉이 발생했거나, `WithSnapshotReset()` 없는 풀에서 중단된 런타임은 풀로 반환되지 않고 자동 폐기됩니다. `qngg.WithMaxActive(n)`을 전달하면 동시 실행 런타임 수를 제한해 초과 요청이 빈 슬롯을 기다리거나 컨텍스트 취소에 응답하도록 할 수 있습니다.

```go
pool, err := qngg.NewPool(8, qngg.Config{}, func(rt *qngg.Runtime) error {
	// 새 런타임이 생성될 때 한 번 실행됨
	v, err := rt.Eval(context.Background(), "setup.js",
		`globalThis.greet = (name) => "Hello, " + name + "!"`)
	if err != nil {
		return err
	}
	v.Free()
	return nil
}, qngg.WithMaxActive(8))
if err != nil {
	log.Fatal(err)
}
defer pool.Close()

http.HandleFunc("/hello", func(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), time.Second)
	defer cancel()

	msg, err := pool.DoAs[string](ctx, func(ctx context.Context, rt *qngg.Runtime) (string, error) {
		greet, err := rt.Get("greet")
		if err != nil {
			return "", err
		}
		defer greet.Free()

		return greet.CallAs[string](ctx, nil, r.URL.Query().Get("name"))
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	_, _ = io.WriteString(w, msg)
})
```

> [!IMPORTANT]
> `pool.Do` / `pool.DoAs` 콜백 안에서 생성한 값은 콜백이 반환되기 전에 모두 `Free()`해야 하며, 반환 후에는 사용할 수 없습니다.

---

## 모듈, TypeScript, 파일시스템

### ES 모듈

`LoadModule`로 메모리 내 모듈을 등록하고 `qngg.AsModule()` 옵션으로 모듈 코드를 평가합니다:

```go
err := rt.LoadModule(ctx, "math.js", `
	export const PI = 3.14159;
	export default function square(x) { return x * x; }
`)
if err != nil {
	return err
}

result, err := rt.Eval(ctx, "main.js", `
	import square, { PI } from "math.js";
	export default square(2) * PI;
`, qngg.AsModule())
// result.Float64() == 12.56636
```

`EvalFile`과 `LoadModuleFile`은 `Config.CWD` 또는 `Config.FS`에서 파일을 로드하며, 상대 경로 import는 import하는 모듈 경로 기준으로 해석됩니다.

가상 파일시스템을 구현하지 않고 동적·메모리 모듈 해석이 필요하다면 `Config.ModuleLoader`를 설정하세요(`fs.ErrNotExist`를 반환하면 `Config.FS`/`Config.CWD`로 폴백되며, 로드된 소스는 `Config.Transform`도 거칩니다):

```go
rt, err := qngg.New(qngg.Config{
	ModuleLoader: func(ctx context.Context, name string) (string, error) {
		if name == "virtual:config" {
			return `export const env = "prod";`, nil
		}
		return "", fs.ErrNotExist
	},
})
```

### TypeScript

선택 패키지 `github.com/ironpark/qngg/typescript`를 import하고 `Config.Transform: typescript.Transform`을 설정하면 `Eval`, `EvalFile`/`LoadModuleFile`, 모듈 import 시 `.ts`/`.mts` 소스를 자동으로 JavaScript로 컴파일합니다. import 해석은 TypeScript 규칙을 따르므로 `"./util"`과 `"./util.js"` 모두 `./util.ts`를 찾습니다.

```go
import "github.com/ironpark/qngg/typescript"

rt, err := qngg.New(qngg.Config{
	CWD:       "./scripts",
	Transform: typescript.Transform,
})
if err != nil {
	return err
}
defer rt.Close()

// main.ts: import { area, type Shape } from "./shapes.js"; ...
result, err := rt.EvalFile(ctx, "main.ts", qngg.AsModule())
```

참고 사항:
- **타입 제거(transpile) 전용**: [exits](https://github.com/ironpark/exits)를 통해 TypeScript 7의 Go 포트를 사용합니다. `tsc --isolatedModules`처럼 각 파일을 독립적으로 컴파일하며 타입 검사는 수행하지 않습니다(타입 검사는 `tsc --noEmit` 사용). 문법 오류는 `SyntaxError`로 throw됩니다.
- **ES2023 다운레벨링**: 데코레이터 등 QuickJS-NG가 직접 지원하지 않는 문법은 ES2023으로 변환됩니다.
- **내장 캐시**: 작은 파일은 1ms 미만으로 컴파일되며, `Transform`은 최근 256개 파일의 컴파일 결과를 캐싱해 `Pool`의 여러 런타임이 같은 코드를 한 번만 컴파일하도록 합니다.
- **줄 번호 및 바이너리 크기**: 에러 스택 트레이스의 줄 번호는 컴파일된 JavaScript 기준이므로 TypeScript 원본과 다를 수 있습니다. `qngg/typescript`를 import하면 바이너리 크기가 약 19 MB 증가하며, import하지 않는 프로젝트에는 영향이 없습니다.

`Config.Transform`은 일반 `func(name, src string) (string, error)` 시그니처를 받으므로 다른 언어 변환기나 소스 전처리기도 같은 방식으로 연결할 수 있습니다.

### 가상 파일시스템

`Config.FS`에 `qngg.FS`를 설정하면 모듈 로딩과 `qjs:std`/`qjs:os` 파일 API가 커스텀 파일시스템을 사용합니다. [afero](https://github.com/spf13/afero) 백엔드를 사용하려면(QNGG 자체는 afero에 의존하지 않음) `qngg.AdaptFS`로 감싸면 됩니다:

```go
fsys := afero.NewMemMapFs()
if err := afero.WriteFile(fsys, "/input.txt", []byte("hello"), 0o644); err != nil {
	return err
}
rt, err := qngg.New(qngg.Config{FS: qngg.AdaptFS(fsys), WritableFS: true})
if err != nil {
	return err
}
defer rt.Close()

result, err := rt.Eval(ctx, "main.js", `
	const file = std.open("/output.txt", "w");
	file.puts(std.loadFile("/input.txt").toUpperCase());
	file.close();
	std.loadFile("/output.txt");
`)
if err != nil {
	return err
}
defer result.Free()
// result.String() == "HELLO"; /output.txt는 Go의 fsys에서도 바로 읽을 수 있음
```

`AdaptFS`는 모든 `qngg.FSBackend[F]`를 수용하며, 파일 타입이 이미 `qngg.File`인 백엔드는 `qngg.FS`를 직접 구현할 수 있습니다.

제약 사항 및 동작:
- **마운트 및 권한**: `FS`는 `/`에 마운트되며 `WritableFS`가 true가 아니면 읽기 전용입니다. `afero.NewReadOnlyFs` 등 백엔드 자체 권한 제한도 그대로 적용됩니다. `FS`와 `CWD`는 동시에 설정할 수 없으며, 하위 디렉터리만 노출하려면 `afero.NewBasePathFs`를 사용하세요.
- **심볼릭 링크**: 심볼릭 링크는 지원하지 않으며 백엔드가 감지할 수 있을 때 거부됩니다. OS 기반 파일시스템에서는 경로 구성 요소가 동시에 심볼릭 링크로 교체되지 않도록 주의해야 하며, OS 수준의 엄격한 격리가 필요하면 `CWD`를 사용하세요.
- **메타데이터 및 폴링**: 일반 파일은 준비 상태(readiness) 핸들러에서 항상 준비됨으로 보고되며, 세 가지 WASI 타임스탬프 모두 수정 시각(mtime)을 반환합니다.
- **소유권 및 동시성**: `rt.Close()`는 해당 런타임이 연 파일 핸들만 닫고 파일시스템과 출력 writer는 호출자에게 남깁니다. `Pool`에서 공유하는 파일시스템은 동시 접근에 안전해야 합니다(`afero.MemMapFs`는 안전함).

### 바이트코드 컴파일

스크립트를 한 번 컴파일해 두고 파싱 단계를 건너뛰어 다른 런타임에서 실행할 수 있습니다:

```go
bytecode, err := rt.Compile("fib.js", `
	function fib(n) { return n < 2 ? n : fib(n - 1) + fib(n - 2); }
	fib(20);
`)
if err != nil {
	return err
}

result, err := other.EvalBytecode(ctx, bytecode)
// result.Int32() == 6765
```

ES 모듈은 `Compile`에 `qngg.AsModule()`을 전달하거나(`EvalBytecode`는 모듈인지, top-level await를 쓰는지를 바이트코드에서 읽습니다), `LoadModuleBytecode`로 모듈 바이트코드를 등록하세요.

### 런타임 스냅샷

요청마다 큰 JavaScript 라이브러리나 모듈 그래프가 미리 로드된 **완전 격리 런타임**이 필요할 때, 초기화된 상태를 인메모리 `Snapshot`으로 한 번 캡처해 두고 파싱·초기화 없이 새 런타임으로 즉시 복원할 수 있습니다:

```go
// JS 번들을 한 번 초기화하고 불변 스냅샷을 캡처합니다.
base, err := qngg.New(qngg.Config{})
if err != nil {
	return err
}

v, err := base.Eval(ctx, "bundle.js", `
	globalThis.count = 0;
	globalThis.greet = (name) => {
		globalThis.count++;
		return prefix() + " " + name + " (#" + globalThis.count + ")";
	};
`)
if err != nil {
	return err
}
v.Free()

snap, err := base.Snapshot()
if err != nil {
	return err
}
base.Close()

// 요청마다 격리된 런타임을 복원하고 요청별 Go 바인딩을 등록합니다.
rt, err := snap.New(qngg.Config{MemoryLimit: 16 << 20})
if err != nil {
	return err
}
defer rt.Close()

if err := rt.Set("prefix", func() string { return "[TenantA]" }); err != nil {
	return err
}

msg, err := rt.EvalAs[string](ctx, "req.js", `greet("Alice")`)
// msg == "[TenantA] Alice (#1)"
```

`Snapshot`은 `qngg.New`와 `qngg.NewPool`의 `Config.Snapshot`에 그대로 전달할 수 있고, `Runtime.Restore(snap)`으로 Wasmtime 스토어를 재생성하지 않고 기존 런타임을 제자리에서 리셋할 수도 있습니다. `NewPool`에 `qngg.WithSnapshotReset()`을 함께 전달하면 매 `Do` 호출마다 유휴 워커를 자동으로 스냅샷 상태로 초기화합니다:

```go
pool, err := qngg.NewPool(
	8,
	qngg.Config{Snapshot: snap},
	func(rt *qngg.Runtime) error {
		return rt.Set("prefix", func() string { return "[Worker]" })
	},
	qngg.WithSnapshotReset(),
)
```

동작 및 제약 사항:
- **동시성 및 격리**: `Snapshot`은 불변이며 여러 고루틴에서 동시에 복원해도 안전합니다. 복원된 각 런타임은 독립된 선형 메모리 복사본을 가지며(`Restore` 시 스냅샷이 저장하지 않는 미사용 C 스택과 확장된 여유 페이지도 0으로 초기화), 상태 변경이 서로 격리되고 원본 런타임도 `Snapshot()` 이후 계속 사용할 수 있습니다. `Restore`는 중단되거나 트랩된 런타임도 복구합니다.
- **런타임별 독립 설정**: `CWD`, `FS`, `Stdout`, `Stderr`, `Transform`, `ModuleLoader`, `DisableInterruption`, `StrictInterruption`, `LeakCheck`와 0이 아닌 `MemoryLimit`, `MaxStackSize`, `GCThreshold`는 복원된 각 런타임에 독립적으로 적용됩니다.
- **순수 JS 상태만 캡처**: `Snapshot()`은 메모리 캡처 전 QuickJS GC 실행, 버퍼링된 stdio 플러시, WASI preopen 상태 리셋을 수행합니다. JavaScript 실행 중이거나, 대기 중인 비동기 프로미스가 있거나, GC 후에도 도달 가능한 Go 함수/`ProxyValue`가 남아 있으면 에러를 반환합니다. Go 바인딩은 복원된 각 런타임에 등록하세요.
- **성능**: 함수 2,000개를 정의하는 125 KB 번들 기준(Apple M5 Ultra), 매번 `New` + `Eval` 시 약 3.8 ms, `EvalBytecode` 시 약 0.95 ms가 걸리는 반면 `snap.New`는 **약 0.22 ms**(약 17배 빠름), 제자리 `rt.Restore(snap)` 및 `WithSnapshotReset()` 풀은 **약 32 µs**(`Eval` 대비 약 119배, 바이트코드 대비 약 30배 빠름)가 소요됩니다.

### AOT 컴파일

수학 커널, 가격·수식 엔진, 스코어링 규칙, 신호·배열 처리처럼 CPU를 많이 쓰는 JavaScript 함수는 `github.com/ironpark/qngg/aot` 패키지로 컴파일할 수 있습니다. 이 패키지는 지원 범위에 속하는 함수를 QuickJS-NG 바이트코드에서 Core WebAssembly로 순수 Go로 컴파일하고, Wasmtime의 Cranelift 컴파일러가 이를 네이티브 코드로 변환합니다. 외부 툴체인은 필요 없습니다(`CGO_ENABLED=0` 호환). 지원 범위 밖의 함수는 모두 보고되며 QuickJS에서 그대로 실행됩니다. 컴파일된 함수는 Go에서 직접 호출하거나, `Runtime`에 바인딩해 JavaScript가 투명하게 호출하도록 할 수 있습니다.

아래 예제는 다음 스크립트를 사용합니다:

```go
const src = `
function factorial(n) { return n <= 1 ? 1 : n * factorial(n - 1); }
function normalize(a) {
	let sum = 0;
	for (let i = 0; i < a.length; i++) sum += a[i];
	for (let i = 0; i < a.length; i++) a[i] /= sum;
	return sum;
}
function label(n) { return "n = " + n; } // 문자열은 컴파일되지 않으므로 QuickJS에 남음
`
```

#### Go에서 컴파일된 함수 호출

```go
// 여기서 rt는 src를 바이트코드로 컴파일하는 데만 쓰이며, 아무것도 평가하지 않습니다.
mod, err := aot.Compile(rt, "kernels.js", src, aot.Config{})
if err != nil {
	return err
}
defer mod.Close()

inst, err := mod.Instantiate() // 생성 비용이 작으므로 고루틴마다 하나씩 생성
if err != nil {
	return err
}
defer inst.Close()

factorial, err := inst.Func("factorial") // 한 번 조회해 두고 여러 번 호출
if err != nil {
	return err
}
f10, err := factorial.CallFloat64(ctx, 10) // 3628800, 할당 없음

w := []float64{1, 2, 5}
res, err := inst.Call(ctx, "normalize", aot.Float64s(w))
if err != nil {
	return err
}
sum, _ := res.Float64() // 8; w는 이제 [0.125 0.25 0.625]

_, err = inst.Func("label") // errors.Is(err, aot.ErrNotCompiled)
```

- **인자와 결과**: `Func.Call`은 형식 매개변수마다 `Arg`를 하나씩 받습니다. 숫자는 `aot.Num(x)`, `Float64Array`는 `aot.Float64s(slice)`입니다. 반환값은 `Result`(`Float64()`, `Bool()`, `IsUndefined()`, `Kind()`)입니다. 인자 개수나 종류가 틀리면 `ErrSignatureMismatch`로 실패합니다. `aot.CompileBytecode`는 `Runtime.Compile`이 만든 바이트코드를 런타임 없이 컴파일합니다.
- **할당 없는 호출**: `CallFloat64`와 `CallBool`은 `float64` 인자를 그대로 받습니다. `ctx`가 취소될 수 없는 경우(`context.Background()` 등)나 모듈을 `aot.Config{DisableInterruption: true}`로 컴파일한 경우에는 할당하지 않습니다. `InstanceConfig.TrimAboveBytes`를 설정하면 선형 메모리를 쓰는 함수는 호출마다 작은 할당이 한 번 생깁니다.
- **슬라이스**: 슬라이스는 인스턴스 메모리로 복사됩니다. 메모리가 겹치는 슬라이스는 호출 안에서도 Go에서와 똑같이 별칭 관계를 유지합니다. 함수가 수정한 내용은 수정할 수 있는 매개변수에 대해서만, 호출이 성공했을 때만 슬라이스에 반영됩니다.

#### JavaScript 투명 가속

`aot.Load`는 스크립트를 컴파일하고 한 번 평가한 뒤, 컴파일된 함수를 런타임에 바인딩합니다:

```go
mod, binding, err := aot.Load(ctx, rt, "kernels.js", src, aot.Config{})
if err != nil {
	return err // 바인딩된 것은 없지만 스크립트는 이미 실행됐을 수 있음
}
defer mod.Close()
defer binding.Close() // 원래 함수를 되돌려 놓음

// JavaScript는 함수를 계속 이름으로 호출합니다.
out, err := rt.EvalAs[string](ctx, "main.js", `
	const w = new Float64Array([1, 2, 5]);
	[normalize(w), w.join(" "), factorial(10), label(3), normalize([1, 3])].join(", ")
`)
// out == "8, 0.125 0.25 0.625, 3628800, n = 3, 4"

st := binding.Stats() // {NativeCalls:2 GuardDeclines:1 DeoptBailouts:0}: 일반 배열은 QuickJS로 넘어감
```

컴파일된 스크립트 최상위 함수 선언은 모두 가드 래퍼로 교체됩니다. 인자가 컴파일된 타입(숫자와 `Float64Array`)이면 네이티브 코드가 실행됩니다. 그 밖의 호출은 원래 함수로 넘어갑니다. 문자열, 일반 배열, 누락된 인자, `new` 호출, 그리고 그사이 `Math.sqrt` 같은 의존 대상이 교체된 경우가 여기에 해당합니다. 따라서 리소스 한도 문제를 제외하면(아래 시맨틱 참고) JavaScript는 QuickJS가 계산했을 결과를 봅니다. `Binding.Stats()`는 경로별 호출 수(`NativeCalls`, `GuardDeclines`, `DeoptBailouts`)를 세고, `Binding.Close()`는 원래 함수를 복원합니다.

`Load` 사용을 권장합니다. `Load`는 스크립트가 실행되기 *전에* `Math`, `Number`, TypedArray 생성자를 캡처합니다. 스크립트 자신이 컴파일된 함수가 의존하는 내장 객체를 교체하면, 해당 함수는 컴파일 단계에서 QuickJS에 남겨지거나 `Load`가 아무것도 바인딩하지 않고 `*BindError`를 반환합니다. 어느 경우든 그 함수들은 계속 QuickJS에서 실행됩니다. 스크립트를 직접 평가한다면 그 뒤에 `Module.Bind`를 호출하세요. `Bind`는 그 시점의 내장 객체를 그대로 신뢰합니다:

```go
mod, err := aot.Compile(rt, "kernels.js", src, aot.Config{})
if err != nil {
	return err
}
defer mod.Close()

v, err := rt.Eval(ctx, "kernels.js", src)
if err != nil {
	return err
}
v.Free()

binding, err := mod.Bind(rt)
if err != nil {
	return err
}
defer binding.Close()
```

런타임은 한 번에 `Binding` 하나만 가질 수 있습니다. 두 번째 `Bind`나 `Load`는 `ErrAlreadyBound`로 실패하며, `Load`는 스크립트를 실행하기 전에 이를 확인합니다. `Module` 하나는 여러 런타임이 함께 쓸 수 있으므로, `Pool`에서는 setup 함수에서 바인딩합니다:

```go
// base는 src를 평가해 둔 런타임입니다. Bind 전에 스냅샷을 찍으세요.
// 바인딩된 런타임은 Go 함수를 갖고 있어 스냅샷을 찍을 수 없습니다.
snap, err := base.Snapshot()
if err != nil {
	return err
}

pool, err := qngg.NewPool(8, qngg.Config{Snapshot: snap}, func(rt *qngg.Runtime) error {
	_, err := mod.Bind(rt) // 런타임마다 Binding 하나, 모두 mod를 공유
	return err
}, qngg.WithSnapshotReset()) // 리셋을 쓰면 매 Do 전에 setup(즉 Bind)이 다시 실행됨
if err != nil {
	return err
}
defer pool.Close()
```

이 setup 함수에서처럼 `Close` 없이 버려진 `Binding`은 런타임이 더 이상 래퍼를 참조하지 않게 되면 가비지 컬렉터가 해제합니다.

**바인딩이 이득인 경우**: 간단한 바인딩된 함수를 JavaScript에서 호출하면 약 520 ns가 들고, 같은 함수를 일반 QuickJS에서 호출하면 약 29 ns입니다(호출당 중앙값, `BenchmarkBindCallOverhead`). 이 하한은 QuickJS↔Go 호스트 경계 비용입니다. 아무 일도 하지 않는 `qngg.Function`만으로 약 293 ns가 들고, 컴파일된 함수를 Go에서 직접 호출하면 약 82 ns입니다. 그러므로 한 줄짜리 헬퍼가 아니라, 루프나 배열 커널처럼 호출당 대략 0.5~1 µs 이상 일하는 함수를 바인딩하세요. `BindConfig{TrustedBindings: true}`는 바인딩된 함수, `Math`, `Number`, TypedArray 내장 객체가 원래 것 그대로인지 확인하는 호출별 검사를 건너뜁니다(`Math`와 메서드 하나 기준 약 280 ns). 이는 바인딩이 열려 있는 동안 JavaScript가 이들을 교체하지 않는다는 호출자의 약속입니다. 인자 검사는 항상 수행됩니다.

투명성의 한계:
- **함수 정체성**: 설치된 래퍼는 다른 함수 객체입니다. `name`, `length`, `prototype` 객체, `new`, `instanceof`, `this`는 그대로 동작하지만, `toString()`과 그 밖의 자체 속성은 다릅니다.
- **설치 대상**: 스크립트 최상위 함수 선언만 설치됩니다. 전역 `const f = function/arrow`는 컴파일되며 다른 컴파일된 함수가 호출할 때 네이티브로 실행되지만, 전역 렉시컬 바인딩은 교체할 수 없으므로 설치되지 않습니다.
- **ES 모듈**: 모듈은 바인딩할 수 없습니다(`ErrESModuleBind`). `aot.Config{AsModule: true}`로 컴파일해 export된 함수를 Go에서 호출하세요.
- **중단**: 컨텍스트가 끝난 상태의 바인딩된 호출은 QuickJS 자체의 인터럽트 처리에 제어를 넘깁니다.

#### 컴파일 대상

- **함수**: 스크립트 최상위 함수 선언, 전역 `const f = function/arrow` 바인딩, ES 모듈 함수(`aot.Config{AsModule: true}`)입니다. 모듈 함수는 export 이름으로 불리며, export되지 않은 함수는 내부 피호출 함수로 컴파일됩니다.
- **타입**: 매개변수는 숫자 또는 `Float64Array`(Go에서는 `[]float64`)이며, 사용하지 않는 매개변수는 어떤 값이든 받습니다. 결과는 숫자, 불리언, `undefined` 중 함수마다 한 종류입니다.
- **연산**: `%`와 `**`를 포함한 `number` 산술, 비트·시프트 연산, 비교, `let`/`const`/`var` 지역 변수, `if`/`switch`/반복문, 재귀와 상호 재귀, 꼬리 호출(상수 스택), 컴파일된 함수 간 호출을 지원합니다.
- **내장 객체**: `Math` 메서드 `abs`, `ceil`, `floor`, `round`, `trunc`, `sign`, `sqrt`, `fround`, `imul`, `clz32`, `min`/`max`(인자 수 무관), `sin`, `cos`, `tan`, `asin`, `acos`, `atan`, `atan2`, `exp`, `log`, `log2`, `log10`, `cbrt`, `pow`, 인자 두 개의 `hypot`을 지원합니다. 또한 `Math`·`Number` 상수, `Number.isNaN`/`isFinite`, 상수 숫자 값을 가진 전역 `const`를 지원합니다.
- **배열**: `Float64Array` 매개변수의 원소와 `length`, 그리고 `Int8`, `Uint8`, `Uint8Clamped`, `Int16`, `Uint16`, `Int32`, `Uint32`, `Float32`, `Float64` 배열을 `new T(length)`로 만든 지역 TypedArray를 지원합니다.
- **컴파일되지 않는 것**: 문자열, 객체와 일반 배열, `this`와 `arguments`, 클로저와 중첩 함수, `try`/`catch`와 `throw`, `async` 함수와 제너레이터, 기본값·나머지·구조 분해 매개변수, 재할당 가능한 전역(`let`/`var`), 그리고 `eval`이나 `with`를 쓰는 파일의 모든 함수. 이런 함수를 호출하는 함수도 컴파일되지 않습니다.

`mod.Functions()`는 컴파일된 함수 목록(`FuncInfo`: 이름, 매개변수 종류와 각 배열 매개변수의 `Mutated` 여부, 반환 종류)을 반환합니다. `mod.Lookup(name)`은 그중 하나를 반환합니다. `mod.Skipped()`는 QuickJS에 남은 모든 함수를 `SkipCode`, 바이트코드 오프셋, 사람이 읽을 수 있는 설명과 함께 반환합니다:

```go
info, ok := mod.Lookup("normalize")
// ok, info.Params[0].Kind == aot.ParamFloat64Array, info.Params[0].Mutated, info.ReturnKind == aot.KindNumber

for _, s := range mod.Skipped() {
	fmt.Println(s.Name, s.Code, s.Detail) // label unsupported opcode ...
}
```

| `SkipCode` | 의미 |
| --- | --- |
| `SkipUnsupportedOpcode` | 지원 범위 밖의 기능(문자열, 객체, `this`, 클로저, `try` 등)을 사용합니다. `Detail`과 `PC`가 무엇이 어디에 있는지 알려 줍니다. |
| `SkipNotNormalFunc` | `async` 함수, 제너레이터, 파생 클래스 생성자입니다. |
| `SkipNonSimpleParams` | 기본값·나머지·구조 분해 매개변수가 있습니다. |
| `SkipClosureCapture` | 바깥 스코프의 변수를 캡처합니다. |
| `SkipDynamicBinding` | 정적으로 알 수 없는 전역(`let`/`var`, 재할당되거나 조건부로 초기화되는 바인딩, `Error` 같은 전역)을 읽거나, 여러 번 선언되었거나, `eval`/`with`를 쓰는 파일에 있습니다. |
| `SkipTypeConflict` | 한 변수나 인자에 두 가지 타입이 필요합니다(예: 숫자가 대입되기 전에 사용되는 `var`). |
| `SkipMixedReturn` | 경로마다 다른 종류의 값을 반환합니다(예: 숫자 또는 `undefined`). |
| `SkipCalleeSkipped` | 컴파일되지 않은 함수를 호출합니다. |
| `SkipIrreducibleCFG` | 환원 불가능한(irreducible) 제어 흐름이 있습니다. |
| `SkipTranscendentalStrict` | `Config.StrictTranscendentals` 설정에서 초월 `Math` 함수를 사용합니다. |
| `SkipTooLarge` | 한 함수의 매개변수나 지역 변수가 엔진 한도를 넘습니다. |

#### 시맨틱

- **정확한 결과**: 컴파일된 코드는 QuickJS와 비트 단위로 같은 결과를 계산합니다. `NaN`, 무한대, `-0`, `%`, `**`, 정수 변환, `Math.round`, TypedArray 저장이 모두 해당합니다. 초월 함수(`Math.sin`, `exp`, `pow` 등)도 마찬가지인데, QuickJS-NG가 실행하는 것과 같은 libm 코드, 즉 `qjs.wasm`의 wasi-libc를 별도의 작은 WebAssembly 모듈로 컴파일해 컴파일된 코드가 직접 호출하기 때문입니다(호출당 수 ns). `Config.StrictTranscendentals`를 켜면 초월 함수를 쓰는 함수는 모두 QuickJS에 남습니다(`SkipTranscendentalStrict`). 결과는 어느 쪽이든 같습니다.
- **예외와 `undefined`**: 컴파일된 코드는 QuickJS가 예외를 던질 지점에서 멈춥니다. `new Float64Array(-1)`(`RangeError`)과 선언 전에 `let`을 읽는 경우(`ReferenceError`)가 그 예입니다. 범위를 벗어난 읽기가 관찰 가능한 `undefined`를 만드는 경우와 `NaN` 인덱스에서도 멈춥니다. 직접 호출은 이때 `Kind`가 `TrapRangeError`, `TrapUninitialized`, `TrapOutOfBounds`인 `*TrapError`로 실패합니다. 바인딩된 호출은 QuickJS가 처음부터 다시 실행하므로(`DeoptBailouts`로 집계) JavaScript는 QuickJS 자신의 예외, `undefined`, `NaN` 인덱스로 생기는 속성까지 QuickJS와 똑같은 동작을 봅니다. 숫자로 쓰이는 범위 밖 읽기는 `NaN`이 되고, 범위 밖이나 소수 인덱스에 대한 쓰기는 JavaScript와 마찬가지로 무시됩니다.
- **배열 반영**: 배열의 변경 내용은 전부 아니면 전무 방식으로, 함수가 수정할 수 있는 매개변수(`ParamInfo.Mutated`)에 대해서만 반영됩니다. 트랩, 실패, 중단된 호출은 아무것도 쓰지 않으며, 그래서 투명한 재실행이 안전합니다. 메모리를 공유하는 뷰(겹치는 Go 슬라이스, 한 버퍼 위의 `Float64Array`들)는 호출 안에서도 바깥과 똑같이 별칭 관계를 유지합니다.
- **리소스 한도**: 컴파일된 코드는 QuickJS의 한도가 아니라 자체 스택(`Config.MaxWasmStackBytes`)과 메모리(`InstanceConfig.MaxMemoryBytes`) 한도 아래에서 실행되며, 꼬리 호출은 상수 스택으로 실행합니다. 따라서 QuickJS라면 스택이나 메모리가 부족했을 호출을 컴파일된 코드가 끝낼 수도 있고, 그 반대일 수도 있습니다. 한도를 넘으면 직접 호출은 `TrapStackOverflow` 또는 `TrapMemoryLimit`으로 실패하고, 바인딩된 호출은 런타임의 한도 아래에서 QuickJS가 다시 실행합니다.

#### 리소스, 중단, 동시성

- **메모리**: 각 `Instance`는 배열 인자와 호출이 할당하는 모든 것을 담는 선형 메모리를 소유합니다. `InstanceConfig.MaxMemoryBytes`가 이를 제한합니다. 기본값은 `aot.DefaultMaxMemoryBytes`(64 MiB), 최댓값은 `aot.MaxAllowedMemoryBytes`(2 GiB), 최솟값은 64 KiB입니다. `InstanceConfig.TrimAboveBytes`를 설정하면, 호출 후 메모리가 그보다 커진 인스턴스는 다음 호출 전에 다시 생성됩니다. `Func` 핸들은 계속 유효합니다. 바인딩에는 `aot.BindConfig{Instance: aot.InstanceConfig{...}}`로 두 값을 전달합니다.
- **스택**: `Config.MaxWasmStackBytes`는 컴파일된 코드의 스택을 제한합니다. 0이면 Wasmtime 기본값을 유지합니다.
- **중단**: 컴파일된 코드는 루프 헤더와 함수 진입점에서 Wasmtime epoch 인터럽션으로 호출의 `context.Context`를 확인합니다. 실행 중에 컨텍스트가 끝난 호출은 `qngg.ErrInterrupted`와 일치하고 컨텍스트의 원인을 감싼 에러로 실패합니다. 컨텍스트가 이미 끝난 호출은 시작되지 않으며, 그 에러는 원인을 감쌉니다. `aot.Config{DisableInterruption: true}`는 최고 처리량을 위해 이 검사 없이 컴파일하며, 이때 컨텍스트는 호출 전후에만 확인됩니다. `Instance`는 중단이나 트랩 뒤에도 계속 사용할 수 있습니다.
- **동시성**: `Module`은 불변이며 동시에 사용해도 안전하므로, 여러 고루틴이 함께 인스턴스를 만들거나 바인딩할 수 있습니다. `Instance`는 한 번에 호출 하나만 실행하므로(동시 호출은 `ErrConcurrentUse`로 실패) 고루틴마다 하나씩 만드세요. 인스턴스는 생성 비용이 작고 네이티브 코드를 공유합니다. `Binding`은 자신의 런타임에 속하며, 그 런타임을 사용하는 고루틴에서만 사용해야 합니다.
- **신뢰할 수 없는 바이트코드**: `CompileBytecode`는 신뢰할 수 없는 출처의 QuickJS-NG 바이트코드도 받습니다. 형식이 잘못되었거나, 손상되었거나, 너무 크거나, 버전이 다른 입력은 패닉 없이 `*BytecodeError`로 거부하며, 그런 입력이 생성 코드를 위험하게 만드는 일은 없습니다. `Config.Limits`(`CompileLimits`)는 디코딩과 컴파일에 드는 자원을 제한하며, 0인 필드는 안전한 기본값(바이트코드 16 MiB, 함수 65,535개, 명령어 1,000,000개 등)을 뜻합니다.

| 에러 | 의미 |
| --- | --- |
| `*TrapError` | 컴파일된 호출이 멈췄습니다. `Kind`는 `TrapRangeError`, `TrapUninitialized`, `TrapOutOfBounds`, `TrapMemoryLimit`, `TrapStackOverflow` 중 하나입니다. |
| `*BytecodeError` | 바이트코드가 `Offset` 위치에서 거부되었습니다. `ErrBytecodeMalformed`, `ErrBytecodeChecksum`, `ErrBytecodeVersion`, `ErrBytecodeLimit` 중 하나로 언랩됩니다. |
| `*BindError` | `Bind`나 `Load`가 거부했으며 아무것도 바인딩되지 않았습니다. `Name`은 컴파일된 코드의 가정과 다른 함수, 상수, 내장 객체입니다. |
| `*InternalError` | 컴파일러 불변식이 깨졌습니다. 버그이므로 제보해 주세요. |
| `ErrNotCompiled`, `ErrSignatureMismatch` | 그 이름의 컴파일된 함수가 없거나, 인자 또는 결과 타입이 호출과 맞지 않습니다. |
| `ErrConcurrentUse`, `ErrClosed` | `Instance`가 다른 호출을 실행 중이거나, 객체가 이미 닫혔습니다. |
| `ErrAlreadyBound`, `ErrESModuleBind` | 런타임에 이미 바인딩이 있거나, 바인딩할 수 없는 ES 모듈입니다. |

#### 네이티브 코드 캐시

`Config.Cache`는 Wasmtime이 생성한 네이티브 코드를 저장해, 이후 프로세스가 Cranelift 컴파일을 건너뛰게 합니다:

```go
cache, err := aot.NewDirCache(filepath.Join(userCacheDir, "aot"), // 없으면 0700으로 생성
	aot.WithHMACKey(key), // 32바이트 이상의 비밀 난수, Unix 외 플랫폼에서는 필수
	aot.WithCacheErrorHandler(func(err error) { log.Print(err) }),
)
if err != nil {
	return err
}

mod, err := aot.Compile(rt, "kernels.js", src, aot.Config{Cache: cache})
// mod.CacheHit()는 네이티브 코드를 캐시에서 불러왔는지 알려 줍니다.
```

캐시에서 불러온 네이티브 코드는 코드 자체를 검증하지 않고 실행됩니다. 따라서 캐시는 공유 라이브러리 디렉터리와 같은 신뢰 경계입니다. 모든 아티팩트를 인증하지 않는 한, 덜 신뢰하는 주체가 쓸 수 있는 캐시는 절대 사용하지 마세요. `NewDirCache`는 다음을 확인합니다:
- **키와 봉투**: 각 아티팩트는 Wasm 바이너리, ABI 매니페스트, Wasmtime 버전, OS와 아키텍처, 엔진 설정에 대한 SHA-256 키로 저장되며, 파일의 봉투(envelope)에도 같은 키가 들어 있어야 합니다.
- **소유권과 권한(Unix)**: 디렉터리는 심볼릭 링크가 아닌 실제 디렉터리여야 하고, 유효 사용자 소유여야 하며, 그룹이나 다른 사용자가 쓸 수 없어야 합니다. 각 파일은 심볼릭 링크를 따라가지 않고 열며, 같은 규칙을 만족하는 일반 파일이어야 합니다. 이 검사는 모든 읽기와 쓰기 전에 수행됩니다.
- **HMAC**: `WithHMACKey`를 쓰면 모든 아티팩트를 HMAC-SHA256으로 인증하고, 유효한 태그가 없는 아티팩트는 캐시 미스로 처리합니다. 소유권을 확인할 수 없는 Unix 외 플랫폼에서는 키가 필수입니다(없으면 `NewDirCache`가 실패). 디렉터리를 공유하거나 네트워크 스토리지에 둘 때도 사용을 권장합니다.
- **ABI 검사**: 역직렬화한 모듈은 import와 export가 예상 레이아웃과 정확히 일치할 때만 사용합니다.
- **최선 노력(best effort)**: 캐시 문제로 컴파일이 실패하는 일은 없습니다. 거부되었거나, 손상되었거나, 읽을 수 없는 아티팩트는 캐시 미스로 처리하고 `WithCacheErrorHandler` 함수에 보고합니다. `NewDirCache` 자체는 잘못된 인자에서만 실패하고, 사용할 수 없는 디렉터리에서는 모든 조회가 미스가 되므로 에러 핸들러나 `Module.CacheHit()`를 확인하세요.

직접 만든 캐시는 같은 계약 아래에서 `aot.Cache` 인터페이스(`Get`/`Put`)를 구현하면 됩니다.

#### 벤치마크

AOT vs. QuickJS 인터프리터(`go test -run '^$' -bench BenchmarkAOTVsInterpreter -benchtime 200ms -count 6 ./aot`, Apple M5 Ultra, 호출당 시간 중앙값):

| 워크로드 | QuickJS | `aot` (중단 가능) | `aot` (`DisableInterruption`) | 속도 향상 |
| --- | --- | --- | --- | --- |
| `Factorial` (재귀 `factorial(10)` 100,000회) | 24.8 ms | 1.41 ms | 0.95 ms | **18배 – 26배** |
| `Sieve100k` (`Uint8Array` 소수 체) | 6.38 ms | 0.45 ms | 0.29 ms | **14배 – 22배** |
| `Fib30` (재귀 피보나치) | 85.4 ms | 3.84 ms | 3.82 ms | **22배** |
| `FloatMath100k` (루프 안의 `Math.sqrt`/`floor`/`abs`와 `%`) | 7.76 ms | 0.23 ms | 0.11 ms | **34배 – 72배** |
| `Trig100k` (루프 안의 `Math.sin`/`cos`/`pow`/`log`) | 11.0 ms | 4.11 ms | 3.71 ms | **2.7배 – 3.0배** |

중단 검사 비용은 `FloatMath100k`나 소수 체처럼 촘촘한 루프에서 가장 큽니다. `Trig100k`는 대부분의 시간을 libm 함수 자체에서 쓰며, 이 함수들은 양쪽 모두 컴파일된 WebAssembly로 실행됩니다. 원소 100,000개짜리 슬라이스 두 개를 `dot(a, b)`에 넘기는 호출(`DotProduct100k`, `Func.Call`, 중단 검사 없음)은 복사를 포함해 호출당 93.5 µs가 걸립니다.

---

## API 레퍼런스

전체 문서는 [pkg.go.dev](https://pkg.go.dev/github.com/ironpark/qngg)에서 확인할 수 있습니다.

### 핵심 타입

| 타입 | 설명 |
| --- | --- |
| `Runtime` | 독립 WebAssembly 인스턴스 위의 QuickJS 런타임과 전역 컨텍스트. 동시 사용 불가. |
| `Value` | JavaScript 값 핸들. 소유한 모든 값은 `Free()`로 해제해야 함. |
| `Function` / `FunctionCall` | JavaScript에서 호출 가능한 Go 콜백과 호출 컨텍스트. |
| `Error` | JavaScript 예외. 호출 결과로 반환되거나 Go 콜백에서 throw할 수 있음. |
| `Pool` | 동시 사용이 안전한 런타임 풀. |
| `Snapshot` | 초기화된 JS 상태를 불변으로 캡처해 빠른 격리 복원을 지원하는 동시성 안전 스냅샷. |
| `Config` | `qngg.New`, `qngg.NewPool`, `Snapshot.New`에 전달하는 설정 구조체. |

### 주요 메서드

```go
// Runtime
rt, err := qngg.New(qngg.Config{})             // 런타임 생성
rt.Close()                                     // 런타임과 남은 모든 값 해제
rt.Eval(ctx, name, src, opts...)               // 스크립트 실행 (AsModule로 모듈 실행)
rt.EvalAs[T](ctx, name, src, opts...)          // 평가 후 T로 변환하고 중간 *Value 자동 해제
rt.EvalFile(ctx, path, opts...)                // Config.FS 또는 Config.CWD에서 파일 실행
rt.Compile(name, src, opts...)                 // 소스를 바이트코드로 컴파일
rt.CompileFile(path, opts...)                  // 파일을 바이트코드로 컴파일
rt.EvalBytecode(ctx, bytecode, opts...)        // 컴파일된 바이트코드 실행
rt.LoadModule(ctx, name, src)                  // import용 모듈 등록
rt.LoadModuleFile(ctx, path)                   // Config.FS 또는 Config.CWD에서 모듈 등록
rt.LoadModuleBytecode(ctx, bytecode)           // 바이트코드로 모듈 등록
rt.Set(name, goValue)                          // Go 값을 변환해 전역 변수에 할당
rt.Get(name)                                   // 전역 변수 읽기
rt.SetFunc(name, fn), rt.SetAsyncFunc(name, fn)
rt.Set(name, qngg.Async(goFunc))               // 별도 고루틴에서 실행되는 비동기 Go 함수
rt.NewPromise()                                // 프로미스 + 스레드 안전한 Resolver
rt.ToValue(goValue)                            // Go 값을 JS *Value로 변환
rt.NewString(s), rt.NewObject(), rt.NewProxyValue(v), ...
rt.Global()                                    // 전역 객체 (런타임 소유)
rt.GC(), rt.MemoryUsage()                      // QuickJS GC 수동 실행 / 힙 통계 조회
rt.Snapshot()                                  // 초기화된 JS 상태를 불변 Snapshot으로 캡처
rt.UnfreedValues()                             // 미해제 값 목록 (LeakCheck 활성화 시)

// Value
v.Get(name), v.Set(name, val), v.Index(i), v.SetIndex(i, val) // val: *Value 또는 Go 값
v.Has(name), v.Delete(name), v.Keys(), v.Len()
v.Call(ctx, this, args...), v.Invoke(ctx, method, args...), v.New(ctx, args...)
v.CallAs[T](ctx, this, args...), v.InvokeAs[T](ctx, method, args...)
v.Await(ctx)                                   // 프로미스 대기
v.As[T]()                                      // JS 값을 Go 타입 T로 변환
v.String(), v.Int32(), v.Float64(), v.Bool(), v.Time(), v.Bytes(), json.Marshal(v)
v.IsObject(), v.IsArray(), v.IsFunction(), v.Type(), ...
v.Clone()                                      // 같은 값에 대한 새 소유 참조 생성
v.Free()                                       // 값 해제

// Pool & Snapshot
pool, err := qngg.NewPool(size, config, setup, qngg.WithMaxActive(limit), qngg.WithSnapshotReset())
pool.Do(ctx, func(ctx context.Context, rt *qngg.Runtime) error { ... })
out, err := pool.DoAs[T](ctx, func(ctx context.Context, rt *qngg.Runtime) (T, error) { ... })
pool.Close()

snap, err := rt.Snapshot()                     // 초기화된 JS 상태 캡처
restored, err := snap.New(qngg.Config{})       // 격리된 새 Runtime으로 복원
err = rt.Restore(snap)                         // 기존 Runtime을 제자리에서 리셋 (~32 µs)
snap.Size()                                    // 캡처된 선형 메모리 크기 (바이트)
```

### 설정 옵션

```go
type Config struct {
	CWD                 string    // "/"로 마운트할 호스트 디렉터리 (기본값: 파일시스템 없음)
	WritableCWD         bool      // CWD 아래 쓰기 허용 (기본값: 읽기 전용)
	FS                  qngg.FS   // "/"로 마운트할 가상 파일시스템 (CWD와 동시 사용 불가)
	WritableFS          bool      // FS 쓰기 허용 (기본값: 읽기 전용)
	Transform           func(name, src string) (string, error) // 컴파일 전 소스 변환 (예: typescript.Transform)
	ModuleLoader        func(ctx context.Context, name string) (string, error) // 커스텀 모듈 로더 (FS/CWD보다 우선)
	Stdout, Stderr      io.Writer // console.log 등의 출력 대상 (기본값: 버림)
	MemoryLimit         int       // QuickJS 힙 상한 (바이트, 초과 시 잡을 수 없는 InternalError 발생)
	MaxStackSize        int       // QuickJS 스택 상한 (바이트, 8 MiB 스레드 스택에서 기본 96 KiB, 최대 224 KiB)
	GCThreshold         int       // GC 트리거 임계값 (바이트)
	DisableInterruption bool      // JS 실행 중 중단 체크 생략 (호출 시작 전 컨텍스트만 확인)
	StrictInterruption  bool      // Wasmtime epoch 인터럽션 사용 (~20–30% 오버헤드; C 내장 루프까지 중단)
	CacheDir            string    // 컴파일된 QuickJS Wasm 모듈의 디스크 캐시 디렉터리
	DisableBuildCache   bool      // 런타임마다 QuickJS 모듈을 새로 컴파일
	LeakCheck           bool      // 값 생성 위치를 기록해 Close 시 누수 보고
	Snapshot            *Snapshot // Runtime.Snapshot에서 초기화된 JS 상태 복원
}
```

---

## 성능

### goja 및 v8go와의 비교

[benchmarks](benchmarks) 모듈은 QNGG, [goja](https://github.com/dop251/goja), [v8go](https://github.com/tommie/v8go)(유지보수 포크)에 동일한 워크로드를 실행합니다. Apple M5 Ultra(macOS) 기준 8회 실행 중앙값:

| 워크로드 | QNGG | goja | v8go |
| --- | --- | --- | --- |
| 새 런타임 생성, `1 + 1` 실행, 종료 | 0.18 ms | **0.002 ms** | 0.49 ms |
| 연산: 재귀 `factorial(10)` × 100,000회 | 25 ms | 65 ms | **1.7 ms** |
| JavaScript에서 Go 함수 10,000회 호출 | **2.6 ms** (타입 함수), 2.7 ms (`Function`) | 2.7 ms | 12.9 ms |
| Go 구조체 → JS 함수 → Go 맵 | 5.6 µs | **4.1 µs** | 5.1 µs (JSON 경유) |

트레이드오프:
- **v8go**: JIT 컴파일 덕분에 순수 연산 속도가 압도적으로 빠르지만, cgo와 플랫폼별 사전 빌드 V8 바이너리가 필요하고 Go↔V8 경계 호출 비용이 큽니다.
- **goja**: 순수 Go로 구현되어 런타임 생성과 값 전달 비용이 매우 적지만, JavaScript 인터프리팅이 QNGG보다 약 2배 느리고 Go 힙을 공유해 스크립트별 메모리 제한을 둘 수 없습니다.
- **QNGG**: cgo 없이 goja보다 약 2배 빠르게 JavaScript를 실행하면서, 런타임별 WebAssembly 샌드박스·메모리 제한·파일시스템 격리·실행 중단을 제공합니다. Wasm 경계 호출은 약 75 ns가 들기 때문에, 객체와 배열은 속성 하나씩이 아니라 한 번의 경계 호출로 일괄 직렬화합니다.

**콜드 스타트와 디스크 캐싱**: 프로세스의 첫 런타임은 `qjs.wasm`을 네이티브 코드로 컴파일하며(위 머신 기준 약 1.1초), 이후 런타임은 메모리에서 이를 재사용합니다. `Config.CacheDir`을 설정하면 컴파일 결과를 디스크에 저장해 다음 프로세스의 첫 런타임 기동 시간을 약 0.6 ms로 줄일 수 있습니다.

재현 방법:

```bash
cd benchmarks && go test -bench . -count 8
# macOS에서는 CGO_CXXFLAGS=-nostdinc++ 추가
```

*`v8go`는 cgo와 clang 21+가 필요합니다. Go 벤치마크의 메모리 할당량에는 V8의 C++ 힙과 QNGG의 WebAssembly 선형 메모리가 포함되지 않습니다.*

### 최적화 팁

1. **동시 워크로드에는 `Pool`을 사용**해 준비된 런타임을 재사용하세요.
2. **사전 로드된 JS 라이브러리와 요청별 완전 격리가 함께 필요하면 `Runtime.Snapshot` + `Runtime.Restore` (또는 `WithSnapshotReset()`)을 사용**하세요(리셋당 ~32 µs, 125 KB 번들 재평가 대비 약 119배 빠름).
3. **자주 실행하는 스크립트는 바이트코드로 사전 컴파일**(`Compile` / `EvalBytecode`)하세요.
4. **큰 구조체나 공유 Go 상태에는 `ProxyValue`를 사용**해 경계 간 복사를 피하세요.
5. **프로세스 재시작 간 재사용을 위해 `Config.CacheDir`을 설정**하세요.
6. **기본 인터럽션(QuickJS 인터럽트 핸들러, 연산 오버헤드 0%)을 유지**하세요. 신뢰할 수 없는 코드처럼 오래 걸리는 C 내장 함수 안에서도 데드라인을 지켜야 할 때만 `StrictInterruption: true`를 사용하세요.
7. **수치·`Float64Array` 연산 핫스팟은 [`aot` 패키지](#aot-컴파일)로 AOT 컴파일**하면 동적 JS 함수는 QuickJS에 유지하면서 내장 벤치마크 기준 14배~72배 빠른 네이티브 실행을 얻을 수 있습니다. Go에서 직접 호출하거나, 호출당 약 1 µs 이상 일하는 함수를 바인딩하세요. 바인딩된 호출에는 약 0.5 µs의 고정 비용이 있습니다.

---

## 아키텍처와 보안

### 아키텍처

```text
Go 애플리케이션
  │  qngg API: Runtime, Value, Pool
  ▼
Wasmtime C API — purego로 런타임 로드 (no cgo)
  │  Runtime당 독립 Store 및 Instance
  ▼
qjs.wasm — wasi-sdk로 컴파일된 QuickJS-NG
  │  WASI: 선택적 CWD/FS 마운트, stdout/stderr, clocks
  └─ Go 함수 호출 및 참조 해제를 위한 Go 콜백
```

각 `Runtime`은 고유한 선형 메모리를 가진 독립 WebAssembly 인스턴스에서 실행되므로 런타임 간 상태를 공유하지 않으며, 하나의 장애가 다른 런타임에 영향을 주지 않습니다. 컴파일된 `qjs.wasm` 모듈은 런타임 간에 공유되며 `Config.CacheDir`로 디스크에 캐싱할 수 있습니다.

### 보안

- **메모리 격리**: QuickJS는 WebAssembly 선형 메모리 안에서만 실행되므로 Go 메모리에 접근할 수 없습니다.
- **파일시스템 제한**: 기본적으로 접근 불가합니다. `CWD` 설정 시 WASI 격리를 통해 해당 호스트 디렉터리만 `/`로 노출됩니다(`WritableCWD`가 없으면 읽기 전용). `FS`는 커스텀 백엔드를 마운트합니다(`WritableFS`가 없으면 읽기 전용; 경로 및 심볼릭 링크 제약은 [가상 파일시스템](#가상-파일시스템) 참고).
- **환경 변수 및 출력**: 환경 변수는 전달되지 않으며, `Stdout`/`Stderr`를 지정하지 않으면 출력이 버려집니다.
- **네트워크 차단**: JavaScript에 어떠한 소켓도 노출되지 않습니다.
- **위조 불가능한 Go 참조**: `ProxyValue`와 Go 함수는 JavaScript에서 위조할 수 없는 네이티브 객체이며, JavaScript에서 가비지 컬렉션되면 Go 측 참조도 해제됩니다.
- **중단 가능한 실행**: 무한 루프 도중에도 컨텍스트로 실행을 중단할 수 있습니다.
- **테넌트 격리**: `Pool`에서 재사용되는 런타임은 호출 간 전역 상태를 유지합니다. 서로 다른 테넌트 코드를 격리하려면 별도 런타임을 사용하거나 전역 상태를 초기화하세요.
- **No cgo**: Wasmtime 네이티브 라이브러리는 `purego`를 통해 동적으로 로드됩니다.

### Wasmtime 네이티브 라이브러리

QNGG는 [wasmtime-pure-go](https://github.com/ironpark/wasmtime-pure-go)를 통해 [Wasmtime](https://wasmtime.dev/) 위에서 QuickJS-NG를 실행합니다. 대상 플랫폼(macOS, Linux, Windows의 `amd64`/`arm64`)용 Wasmtime C API 공유 라이브러리가 zstd 압축 형태로 바이너리에 내장되어 있으며, 최초 사용 시 `os.UserCacheDir()/wasmtime-pure-go`(불가 시 시스템 임시 디렉터리)에 압축 해제됩니다.

- **외부 라이브러리 지정**: `WASMTIME_PURE_GO_LIB` 환경 변수에 Wasmtime C API 공유 라이브러리 경로를 지정하면 내장 라이브러리 대신 로드합니다(버전은 바인딩과 일치해야 하며 현재 **Wasmtime v51.0.0**).
- **바이너리 크기 축소**: `-tags wasmtime_noembed`로 빌드하면 내장 라이브러리(플랫폼당 약 6~7 MB)를 제외하고 런타임에 `WASMTIME_PURE_GO_LIB`를 사용할 수 있습니다.
- **Linux libc**: 내장 Linux 라이브러리는 glibc가 필요합니다. Alpine 같은 musl 환경에서는 musl용 Wasmtime 빌드를 `WASMTIME_PURE_GO_LIB`로 제공하세요.

### 바이너리 검증

QNGG는 `go build`가 직접 컴파일하지 않는 두 가지 바이너리(`qjs.wasm`과 Wasmtime 공유 라이브러리)를 포함합니다. 두 바이너리 모두 CI가 매 푸시마다 자동 검증하며 로컬에서도 직접 검증할 수 있습니다:

- **재현 가능한 `qjs.wasm`**: 고정된 툴체인으로 Linux(`amd64` 또는 `arm64`)에서 소스부터 다시 빌드하면 커밋된 `qjs.wasm`과 바이트 단위로 완전히 일치합니다:

  ```bash
  git submodule update --init
  scripts/install-wasm-toolchain.sh /tmp/toolchain # wasi-sdk 34, binaryen 133 (SHA-256 검증)
  make verify-wasm WASI_SDK=/tmp/toolchain/wasi-sdk WASM_OPT=/tmp/toolchain/binaryen/bin/wasm-opt
  ```

  *macOS용 wasi-sdk 패키지는 내장 라이브러리 빌드가 달라 바이트가 일치하지 않으므로, macOS에서는 `make build-linux`(Docker)를 사용해 정확한 Linux 아티팩트를 빌드하세요.*

- **공식 Wasmtime 라이브러리**: 내장 라이브러리는 `go.sum`과 Go 체크섬 DB로 고정된 `wasmtime-pure-go` 모듈에서 제공합니다. `scripts/verify-wasmtime.sh`(`gh` CLI와 `zstd` 필요)를 실행하면 `go.mod`가 요구하는 버전의 공식 Wasmtime 릴리즈 아카이브를 다운로드해 GitHub 공식 SHA-256 다이제스트와 대조하고, 내장 라이브러리와 바이트 단위로 비교합니다.

두 사전 빌드 아티팩트 모두 신뢰하지 않으려면 `-tags wasmtime_noembed`로 빌드하고 직접 빌드·감사한 Wasmtime 라이브러리를 `WASMTIME_PURE_GO_LIB`로 지정하세요.

---

## 포크 소개

QNGG는 더 이상 유지보수되지 않는 [fastschema/qjs](https://github.com/fastschema/qjs)의 유지보수 포크입니다. 업스트림 대비 주요 차이점:

- **Wazero 대신 Wasmtime**: [wasmtime-pure-go](https://github.com/ironpark/wasmtime-pure-go)(`wasmtime-go`의 purego 포트)를 통해 Wasmtime C API를 호출하며 cgo 없는 빌드를 유지합니다.
- **최신 QuickJS-NG**: 메모리 안전성 수정을 위해 QuickJS-NG master(6ec2310, v0.18.0 이후)를 추적하며 wasi-sdk 34로 빌드합니다.
- **최신 Go**: Go 1.27과 `encoding/json/v2`를 사용합니다.
- **기본 샌드박스**: 별도 설정 없이는 파일시스템·출력이 차단되고 실행 중단이 활성화됩니다.
- **재설계된 API**: 단일 값 소유권 규칙, JavaScript를 실행하는 모든 호출의 `context.Context` 필수화, 묵시적 실패·패닉 대신 명시적 에러 반환, `Value.As[T]()` 변환 API.
- **메모리 안전성 수정**: 업스트림의 문자열·속성명·eval 버퍼 누수, 해제되지 않던 Go 함수·ProxyValue, `JSONStringify`의 use-after-free, `Await`의 double free, 객체 변환 시 힙 손상 등을 수정했습니다.
- **Wasm 경계 오버헤드 절감**: Go 함수를 네이티브 QuickJS 클로저로 구현하고, 타입 판별·속성 접근을 단일 호출로 통합했으며, `malloc` 대신 런타임별 스크래치 영역과 구조체 레이아웃 캐시를 사용합니다.

| `go test -bench .` (Apple M1 Ultra) | fastschema/qjs (Wazero) | QNGG |
| --- | --- | --- |
| `RuntimeNew` | 17 ms | **0.40 ms** |
| `EvalFactorial` | 97 ms | **52 ms** (`DisableInterruption` 시 39 ms) |
| `GoFunctionCall` | 168 ms | **4.8 ms** |
| `ValueProperties` | 503 µs | **88 µs** |

`fastschema/qjs`에서의 단계별 이전 방법은 [마이그레이션 가이드](docs/migration.md)를 참고하세요.

---

## 소스에서 빌드하기

### 사전 요구 사항

- Go 1.27+
- wasi-sdk 34 및 binaryen 133 (`scripts/install-wasm-toolchain.sh`로 설치)
- CMake 3.16+
- Make

### 빌드 및 테스트

```bash
# 서브모듈을 포함해 클론
git clone --recursive https://github.com/ironpark/qngg.git
cd qngg

# wasi-sdk 34와 binaryen 133 설치 (고정 SHA-256 다이제스트 검증)
scripts/install-wasm-toolchain.sh "$HOME/.local/qngg-toolchain"

# qjs.wasm 빌드 (QuickJS-NG master 6ec2310). 커밋된 모듈과 바이트 일치 확인은 verify-wasm 사용.
# macOS에서 C 소스를 수정해 커밋할 때는 CI와 일치하도록 `make build-linux`(Docker)를 사용하세요.
make build \
  WASI_SDK="$HOME/.local/qngg-toolchain/wasi-sdk" \
  WASM_OPT="$HOME/.local/qngg-toolchain/binaryen/bin/wasm-opt"

# 테스트 실행
go test ./...
go -C tests/afero test -race ./... # 선택: afero 백엔드 통합 테스트
```

---

## 라이선스

MIT License — [LICENSE](LICENSE) 파일을 참고하세요.

포함된 서드파티 구성 요소는 각자의 라이선스를 따릅니다:
- `qjs.wasm`에 컴파일된 [QuickJS-NG](https://github.com/quickjs-ng/quickjs) — MIT ([LICENSE](https://github.com/quickjs-ng/quickjs/blob/master/LICENSE))
- [wasmtime-pure-go](https://github.com/ironpark/wasmtime-pure-go)를 경유한 [wasmtime-go](https://github.com/bytecodealliance/wasmtime-go) — Apache-2.0
- `wasmtime-pure-go`에 내장된 [Wasmtime](https://github.com/bytecodealliance/wasmtime) 공유 라이브러리 — Apache-2.0 WITH LLVM-exception

## 감사의 말

다음 오픈소스 프로젝트 위에 세워졌습니다:
- **[fastschema/qjs](https://github.com/fastschema/qjs)** — QNGG의 기반이 된 업스트림 프로젝트
- **[QuickJS](https://bellard.org/quickjs/)** (Fabrice Bellard) — 우아한 경량 JavaScript 엔진
- **[QuickJS-NG](https://github.com/quickjs-ng/quickjs)** — 유지보수되는 QuickJS 포크
- **[Wasmtime](https://wasmtime.dev/)** — 빠르고 안전한 WebAssembly 런타임
- **[wasmtime-go](https://github.com/bytecodealliance/wasmtime-go)** — [wasmtime-pure-go](https://github.com/ironpark/wasmtime-pure-go)로 포팅된 Wasmtime Go 바인딩
- **[purego](https://github.com/ebitengine/purego)** — cgo 없이 Go에서 C 함수 호출
