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

> `fastschema/qjs`에서 마이그레이션 중이신가요? 주요 차이점과 마이그레이션 가이드는 [FORK.md](FORK.md)(영문)를 참고하세요.

## 주요 특징

- **ES2023 JavaScript**: QuickJS-NG를 통해 ES 모듈, `async`/`await`, 최상위 `await`(top-level await)을 지원합니다.
- **통합 CJS/ESM 모듈 레지스트리**: 선택 패키지 `registry`는 `goja_nodejs/require`에서 영감을 받은 동시성 안전 `Registry`(`io/fs.FS`, 커스텀 로더, 네이티브 Go 모듈, Node 스타일 경로 해석 및 `package.json` `exports`, CommonJS `require()` + 네이티브 ESM `import` 통합 상호운용)를 제공합니다.
- **선택적 TypeScript 지원**: `typescript` 패키지를 통해 TypeScript 7의 Go 포트로 `.ts`/`.mts` 파일과 import를 자동 컴파일합니다.
- **기본 샌드박스 격리**: 각 런타임은 독립된 WebAssembly 인스턴스에서 실행되며, 명시적으로 허용하지 않는 한 파일시스템·환경 변수·네트워크 접근이 차단되고 출력도 버려집니다.
- **중단 가능한 실행**: `context.Context` 취소나 데드라인으로 `for (;;) {}` 같은 무한 루프를 포함해 폭주하는 스크립트를 즉시 중단할 수 있습니다.
- **Go–JS 상호운용**: 구조체, 맵, 슬라이스, 함수, 채널을 양방향으로 변환하거나, `ProxyValue`로 Go 값을 복사 없이 참조 전달할 수 있습니다.
- **No cgo**: [wasmtime-pure-go](https://github.com/ironpark/wasmtime-pure-go)와 [purego](https://github.com/ebitengine/purego)를 통해 런타임에 Wasmtime을 로드하므로 `CGO_ENABLED=0` 빌드와 C 툴체인 없는 크로스 컴파일을 지원합니다.
- **빠른 기동 속도 및 스냅샷**: 새 런타임 생성이 1ms 미만이며, `Snapshot.New`로 사전 로드된 JS 힙을 ~0.20ms 만에 격리 복원하거나 `Runtime.Restore`로 기존 런타임을 **~31µs** 만에 제자리 리셋(초당 ~32,000회)할 수 있습니다.
- **2단계 순수 Go AOT 컴파일 + RegExp JIT + SIMD128(`aot` 패키지)**:
  - **Tier 1 / 1.5 (Baseline + 루프 버저닝 LICM + 비동기 배치 스페큘레이션 + 2–4-Way 다형·생성자 인라이닝 + RegExp Wasm JIT)**: `aot.EvalBaseline*`, 자동 핫 함수 티어업(`aot.EnableTierUp`), `aot.EnableRegExpJIT`은 객체·배열·TypedArray·클로저·클래스·`try`/`catch`·`RegExp`를 포함한 일반 동적 JS를 `qjs.wasm`의 선형 메모리와 `__indirect_function_table`에 직접 링크되는 Core WebAssembly로 컴파일합니다(루프 불변 가드 호이스팅 및 루프 단위 `i32`/`f64` 언박싱, 백그라운드 Cranelift 배치 컴파일·배치 내 직접 `call`, 2–4-way 다형 메서드·고정 Shape 생성자 인라이닝, SIMD128 가속 RegExp JIT). Octane 2.0 코어 8종 전 항목에서 QuickJS-NG보다 빠릅니다(**기하평균 QuickJS-NG 대비 2.89배, `goja` 대비 9.11배**, `NavierStokes` 최대 **9.05배**).
  - **Tier 2 (언박싱 수치 & Wasm SIMD128 TypedArray)**: `aot.Compile` / `aot.Load`는 수치·TypedArray 커널을 QuickJS와 0-ULP 비트 일치하는 언박싱 + 자동 `v128` SIMD128(`f64x2`, `f32x4`, `i32x4`, `i16x8`, `i8x16`) Wasm으로 컴파일합니다(내장 연산 벤치마크 **15배~71배 가속**, TypedArray 커널 추가 **5배~79배 SIMD 가속**, `BindConfig{SharedMemory: true}` 사용 시 ~26 ns/호출 및 10k `Float64Array` **34배 가속**). 두 계층 모두 `CGO_ENABLED=0`·외부 툴체인 불필요이며 디스크 네이티브 코드 캐싱(`Cache` / `CacheDir`)을 지원합니다.

플러그인 시스템, 사용자 정의 규칙·수식 엔진, 템플릿 처리, 신뢰할 수 없는 코드 실행 등에 적합합니다.

| 필요한 것 | 추천 |
| --- | --- |
| 신뢰할 수 없거나 테넌트가 여럿인 스크립트, 메모리 제한, 실행 중단, no cgo | **QNGG** |
| 가장 빠른 범용·동적 JavaScript 연산 (cgo와 V8 바이너리 배포 가능) | [v8go](https://github.com/tommie/v8go) |
| 신뢰하는 스크립트에서 가장 저렴한 기동과 Go 상호운용 | [goja](https://github.com/dop251/goja) |

측정값은 [성능](#성능) 섹션을 참고하세요.

## 빠른 시작

**Go 1.27** 이상이 필요합니다. Wasmtime 공유 라이브러리가 바이너리에 내장되어 있어 별도 설치가 필요하지 않습니다([Wasmtime 네이티브 라이브러리](#wasmtime-네이티브-라이브러리) 참고).

```bash
go get github.com/ironpark/qngg
```

```go
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/ironpark/qngg"
)

func main() {
	rt, err := qngg.New(qngg.Config{MemoryLimit: 32 << 20}) // JavaScript 힙 32 MiB
	if err != nil {
		log.Fatal(err)
	}
	defer rt.Close()

	// Go 함수는 JavaScript 함수가 되고, 반환한 error는 JavaScript에서 throw됩니다.
	prices := map[string]float64{"apple": 1.25, "pear": 2}
	if err := rt.Set("price", func(sku string) (float64, error) {
		if p, ok := prices[sku]; ok {
			return p, nil
		}
		return 0, fmt.Errorf("unknown SKU %q", sku)
	}); err != nil {
		log.Fatal(err)
	}

	// JavaScript를 실행하는 모든 호출은 context를 받으므로, 데드라인이 폭주하는 코드를 멈춥니다.
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	total, err := rt.EvalAs[float64](ctx, "rule.js", `3 * price("apple") + price("pear")`)
	fmt.Println(total, err) // 5.75 <nil>

	_, err = rt.Eval(ctx, "rule.js", `price("kiwi")`)
	var jsErr *qngg.Error
	fmt.Println(errors.As(err, &jsErr), jsErr.Message) // true unknown SKU "kiwi"

	_, err = rt.Eval(ctx, "rule.js", `for (;;) {}`)
	fmt.Println(errors.Is(err, qngg.ErrInterrupted)) // true
}
```

## 성능

### goja 및 v8go와의 비교

[benchmarks](benchmarks/README.md) 모듈은 QNGG, [`aot`](#aot-컴파일)을 적용한 QNGG, [goja](https://github.com/dop251/goja), [v8go](https://github.com/tommie/v8go)(유지보수 포크)에 동일한 워크로드를 실행합니다. `QNGG (aot)` 열은 `Func.CallFloat64` 직접 호출 기준 `중단 가능 (DisableInterruption)` 값을 함께 표기했습니다. Apple M5 Ultra(macOS) 기준 8회 실행 중앙값:

| 워크로드 | QNGG | QNGG (`aot`) | goja | v8go |
| --- | --- | --- | --- | --- |
| 새 런타임 생성, `1 + 1` 실행, 종료 | 0.20 ms | — | **0.002 ms** | 0.54 ms |
| JavaScript에서 Go 함수 10,000회 호출 | **2.86 ms** (타입 함수), 2.95 ms (`Function`) | — | 2.88 ms | 13.2 ms |
| Go 구조체 → JS 함수 → Go 맵 | 5.3 µs | — | **4.8 µs** | 5.2 µs (JSON 경유) |
| 연산: `Factorial` (재귀 `factorial(10)` 100,000회) | 24.3 ms | **1.41 ms** (**0.94 ms**) | 66.9 ms | 1.78 ms |
| 연산: `Sieve100k` (`Uint8Array` 소수 체) | 6.23 ms | 0.42 ms (**0.30 ms**) | 17.4 ms | 0.32 ms |
| 연산: `Fib30` (재귀 피보나치) | 88.9 ms | **3.80 ms** (3.83 ms) | 167 ms | 4.72 ms |
| 연산: `FloatMath100k` (루프 안의 `Math.sqrt`/`floor`/`abs`와 `%`) | 7.56 ms | 0.23 ms (0.11 ms) | 27.1 ms | **0.07 ms** |
| 연산: `Trig100k` (루프 안의 `Math.sin`/`cos`/`pow`/`log`) | 11.3 ms | 4.18 ms (3.64 ms) | 42.5 ms | **1.58 ms** |

`QNGG (aot)` 참고 사항:
- **QuickJS 대비 속도 향상**: `Factorial`, `Sieve100k`, `Fib30`, `FloatMath100k`에서 **15배~71배**, `Trig100k`에서 **2.7배~3.1배** 빠릅니다(`Trig100k`는 QuickJS와 비트 일치를 위해 `wasi-libc` 기반 `libm.wasm`을 호출하는 시간이 대부분을 차지합니다). 중단 검사 비용은 `FloatMath100k`나 `Sieve100k`처럼 촘촘한 루프에서 가장 큽니다.
- **Go 슬라이스 전달**: 원소 100,000개짜리 Go 슬라이스 두 개를 `dot(a, b)`에 넘기는 호출(`go test -run '^$' -bench BenchmarkAOTVsInterpreter/DotProduct100k ./aot`, `Func.Call`, 중단 검사 없음)은 복사를 포함해 호출당 93.5 µs가 걸립니다.

#### Octane 2.0 (코어 8종, 범용 동적 JS)

객체·클로저·GC·정규식·동적 디스패치가 섞인 범용 JavaScript 성능을 비교하기 위해, `BenchmarkOctane`은 수정 없는 공식 [Octane 2.0](https://github.com/chromium/octane) 코어 8종을 QuickJS-NG(`qngg`), Tier 1/1.5 공유 메모리 Baseline AOT + 루프 버저닝(LICM) + 비동기 배치 스페큘레이션 + 2–4-Way 다형·생성자 인라이닝 + 전용 RegExp Wasm JIT(`qngg-aot`, `aot.EvalBaseline`), `goja`, `v8go`로 실행합니다(Apple M5 Ultra, `-benchtime=500ms -count=3` 중앙값):

| 스위트 | QNGG | QNGG (`aot` Baseline) | goja | v8go | `aot` vs. QNGG | `aot` vs. goja |
| --- | --- | --- | --- | --- | --- | --- |
| `Richards` | 2.66 ms | **599 µs** | 7.29 ms | **52.2 µs** | **4.44배** | **12.2배** |
| `DeltaBlue` | 4.72 ms | **1.24 ms** | 11.6 ms | **29.8 µs** | **3.79배** | **9.3배** |
| `Crypto` | 78.1 ms | **45.5 ms** | 398 ms | **1.03 ms** | **1.72배** | **8.8배** |
| `RayTrace` | 31.6 ms | **8.85 ms** | 128 ms | **296 µs** | **3.57배** | **14.5배** |
| `EarleyBoyer` | 86.7 ms | **44.0 ms** | 233 ms | **1.69 ms** | **1.97배** | **5.3배** |
| `RegExp` | 137 ms | **65.7 ms** | 201 ms | **3.66 ms** | **2.09배** | **3.1배** |
| `Splay` | 1.53 ms | **1.20 ms** | 3.59 ms | **115 µs** | **1.27배** | **3.0배** |
| `NavierStokes` | 37.2 ms | **4.12 ms** | 281 ms | **1.89 ms** | **9.05배** | **68.3배** |

Octane 2.0 8종 기하평균 기준 **QNGG(`aot` Baseline + Tier 1.5 + RegExp JIT)는 QuickJS-NG보다 2.89배, `goja`보다 9.11배 빠릅니다**(인터프리터 단독 QNGG는 `goja`보다 약 3.15배).

트레이드오프:
- **v8go**: JIT 컴파일 덕분에 범용 동적 JavaScript(Octane 2.0)와 초월함수 속도가 압도적으로 빠르지만, cgo와 플랫폼별 사전 빌드 V8 바이너리가 필요하고 Go↔V8 경계 호출 비용이 큽니다.
- **goja**: 순수 Go로 구현되어 런타임 생성과 값 전달 비용이 매우 적지만, Octane 2.0 기준 인터프리팅이 QNGG보다 약 3.15배(QNGG `aot` Baseline 대비 **약 9.1배**) 느리고 Go 힙을 공유해 스크립트별 메모리 제한을 둘 수 없습니다.
- **QNGG**: cgo 없이 Octane 2.0 기준 `goja`보다 인터프리터로 약 3.15배, 공유 메모리 **`aot` Baseline + 루프 버저닝 + 비동기 배치 Tier 1.5 + 다형·생성자 인라이닝 + RegExp Wasm JIT**으로 **약 9.1배** 빠르게 JavaScript를 실행하면서 런타임별 WebAssembly 샌드박스·메모리 제한·파일시스템 격리·실행 중단을 제공합니다. 수치·TypedArray 커널에 **Wasm SIMD128 자동 벡터화**를 포함한 Tier 2 **`aot`**를 적용하면 cgo 없이도 V8과 대등하거나 더 빠르며(`Factorial`, `Fib30`, `DisableInterruption` 시 `Sieve100k`, 0-ULP QuickJS 동등성 유지 하에 TypedArray 커널 **5배~79배 SIMD 가속**), `BindConfig{SharedMemory: true, TrustedBindings: true}`로 JS→AOT 호출 비용을 ~521–1,557 ns에서 **26–28 ns/호출**로 줄이고 제로카피 `Float64Array` 접근(10k 원소 커널 기준 QuickJS 대비 **33배 가속**)을 제공합니다. Go↔Wasm 경계 호출 한 번에 약 100 ns가 들기 때문에(`BenchmarkBoundaryCall`), 객체와 배열은 속성 하나씩이 아니라 한 번의 경계 호출로 일괄 직렬화합니다.

**콜드 스타트와 디스크 캐싱**: 프로세스의 첫 런타임은 `qjs.wasm`을 네이티브 코드로 컴파일하며(위 머신 기준 약 0.9초), 이후 런타임은 메모리에서 이를 재사용합니다. `Config.CacheDir`을 설정하면 컴파일 결과를 디스크에 저장해 다음 프로세스의 첫 런타임 기동 시간을 약 0.6 ms로 줄일 수 있습니다. 재현 방법과 측정 기준은 [benchmarks/README.md](benchmarks/README.md)를 참고하세요(`v8go`는 cgo와 clang 21+ 필요).

### 최적화 팁

1. **동시 워크로드에는 `Pool`을 사용**해 준비된 런타임을 재사용하세요.
2. **사전 로드된 JS 라이브러리와 요청별 완전 격리가 함께 필요하면 `Runtime.Snapshot` + `Runtime.Restore` (또는 `WithSnapshotReset()`)을 사용**하세요(리셋당 ~31 µs, 125 KB 번들 재평가 대비 약 117배 빠름).
3. **자주 실행하는 스크립트는 바이트코드로 사전 컴파일**(`Compile` / `EvalBytecode`)하세요.
4. **큰 구조체나 공유 Go 상태에는 `ProxyValue`를 사용**해 경계 간 복사를 피하세요.
5. **프로세스 재시작 간 재사용을 위해 `Config.CacheDir`을 설정**하세요.
6. **기본 인터럽션(QuickJS 인터럽트 핸들러, 연산 오버헤드 0%)을 유지**하세요. 신뢰할 수 없는 코드처럼 오래 걸리는 C 내장 함수 안에서도 데드라인을 지켜야 할 때만 `StrictInterruption: true`를 사용하세요.
7. **2단계 [`aot` 패키지](#aot-컴파일)로 핫 JS를 가속하세요**: 범용 동적 JS에는 `aot.EvalBaseline`(`CacheDir` 설정 시 웜 로드 **21배 가속**) 또는 `aot.EnableTierUp`(콜드 스크립트 컴파일 비용 0)을 사용하고, 수치·`Float64Array` 핫스팟에는 `BindConfig{SharedMemory: true, TrustedBindings: true}`(26–28 ns/호출, 제로카피 `Float64Array`) 또는 Go `Func.CallFloat64` 직접 호출(15배~71배 가속)을 활용하세요.

## 목차

- [핵심 개념](#핵심-개념) — [값과 메모리](#값과-메모리), [에러 처리](#에러-처리), [타임아웃과 취소](#타임아웃과-취소)
- [Go-JS 상호운용](#go-js-상호운용) — [Go 함수 등록](#go-함수-등록), [Go에서 JavaScript 호출](#go에서-javascript-호출), [타입 변환](#타입-변환), [ProxyValue](#proxyvalue)
- [비동기와 동시성](#비동기와-동시성) — [비동기 작업](#비동기-작업), [런타임 풀](#런타임-풀)
- [모듈, TypeScript, 파일시스템](#모듈-typescript-파일시스템) — [ES 모듈](#es-모듈), [모듈 레지스트리 (CJS + ESM)](#모듈-레지스트리-cjs--esm), [TypeScript](#typescript), [가상 파일시스템](#가상-파일시스템)
- [바이트코드, 스냅샷, AOT](#바이트코드-스냅샷-aot) — [바이트코드 컴파일](#바이트코드-컴파일), [런타임 스냅샷](#런타임-스냅샷), [AOT 컴파일](#aot-컴파일)
- [설정과 API](#설정과-api)
- [아키텍처와 보안](#아키텍처와-보안) — [아키텍처](#아키텍처), [보안](#보안), [Wasmtime 네이티브 라이브러리](#wasmtime-네이티브-라이브러리), [바이너리 검증](#바이너리-검증)
- [소스에서 빌드하기](#소스에서-빌드하기) · [라이선스](#라이선스) · [감사의 말](#감사의-말)

**추가 문서**: [AOT 레퍼런스](docs/aot-reference.ko.md) · [AOT 컴파일러 아키텍처 (영문)](docs/aot.md) · [벤치마크 (영문)](benchmarks/README.md) · [포크 변경점 및 `fastschema/qjs` 마이그레이션 (영문)](FORK.md) · [pkg.go.dev](https://pkg.go.dev/github.com/ironpark/qngg)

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

### 모듈 레지스트리 (CJS + ESM)

여러 런타임이나 `Pool`에서 재사용할 수 있는 Goja 스타일 모듈 레지스트리가 필요하면 외부 의존성이 없는 `github.com/ironpark/qngg/registry` 패키지를 사용하세요. `*registry.Registry`를 한 번 구성(`WithFS`, `WithLoader`, `WithGlobalFolders`, `WithTransformer`, `RegisterNativeModule`)한 뒤 각 런타임에 `reg.Enable(rt)`를 호출하면 **CommonJS `require()`**(`require.cache`, `require.resolve`, 순환 참조, JSON, `package.json` `exports`/`main`)와 **네이티브 QuickJS ES 모듈**(`import`, 동적 `import()`, `with { type: "json" }`)이 동일한 모듈 그래프와 네이티브 Go 모듈을 투명하게 공유합니다:

```go
import (
	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/registry"
	"github.com/ironpark/qngg/typescript"
)

reg := registry.New(
	registry.WithFS(appFS),
	registry.WithGlobalFolders("/node_modules"),
	registry.WithTransformer(typescript.Transform),
)
reg.RegisterNativeModule("env", func(rt *qngg.Runtime, module *qngg.Value) error {
	exports, err := module.Get("exports")
	if err != nil {
		return err
	}
	defer exports.Free()
	return exports.Set("version", "1.0.0")
})

ms, err := reg.Enable(rt)
if err != nil {
	return err
}

// 네이티브 Go 모듈과 JS/TS/JSON 파일 모두 require()와 import 양쪽에서 동작합니다.
ns, err := ms.Import(ctx, "./app.ts") // import { version } from "env"; ...
defer ns.Free()
```

런타임별 모듈 캐시는 모두 JS 힙에 저장되어 Go `*qngg.Value` 누수가 없습니다. `Runtime.Snapshot` + `Runtime.Restore`와 함께 사용할 때는 순수 JS 모듈을 미리 로드한 뒤 `ms.Detach()` 후 스냅샷을 찍고, 복원된 런타임에서 `reg.Enable(restored)`로 호스트 콜백만 다시 연결하면 됩니다.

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

---

## 바이트코드, 스냅샷, AOT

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
- **성능**: 함수 2,000개를 정의하는 125 KB 번들 기준(Apple M5 Ultra), 매번 `New` + `Eval` 시 약 3.6 ms, `EvalBytecode` 시 약 0.93 ms가 걸리는 반면 `snap.New`는 **약 0.20 ms**(약 18배 빠름), 제자리 `rt.Restore(snap)` 및 `WithSnapshotReset()` 풀은 **약 31 µs**(`Eval` 대비 약 117배, 바이트코드 대비 약 30배 빠름)가 소요됩니다.

### AOT 컴파일

`github.com/ironpark/qngg/aot` 패키지는 QuickJS-NG 바이트코드를 순수 Go로 Core WebAssembly로 컴파일해 Wasmtime Cranelift로 실행하는 2단계 AOT 컴파일러를 제공합니다(`CGO_ENABLED=0`, 외부 툴체인 불필요):

- **Tier 1 / 1.5 — 범용 Baseline + 루프 버저닝 + 비동기 배치 스페큘레이션 + RegExp JIT (`EvalBaseline`, `EvalBaselineFile`, `EvalBaselineBytecode`, `EnableTierUp`, `EnableRegExpJIT`)**: 객체·배열·TypedArray·클로저·클래스·`try`/`catch`·`RegExp`를 포함한 일반 동적 JS를 `qjs.wasm`의 선형 메모리와 `__indirect_function_table`에 직접 링크되는 Core Wasm으로 컴파일합니다(~1.2 ns 디스패치, 루프 불변 `fast_array`/TypedArray/Shape 가드 호이스팅 및 `i32`/`f64` 루프 언박싱, 4-way 다형 Shape/전역 IC, 백그라운드 Cranelift 배치 Tier 1.5 및 배치 내 직접 `call`, 2–4-way 다형 소형 메서드·고정 Shape 생성자 인라이닝, SIMD128 가속 RegExp JIT). `EnableTierUp`을 켜면 콜드 스크립트는 인터프리터에 두고 `Threshold` 이상 호출된 핫 함수만 자동 컴파일하며, `CacheDir` 또는 `Cache`로 재시작 간 네이티브 코드를 재사용할 수 있습니다(Octane `richards.js` 웜 로드+실행 **21배 가속**).
- **Tier 2 — 언박싱 수치 & Wasm SIMD128 TypedArray (`Compile`, `Load`, `Bind`, `Instance`)**: 수치·TypedArray 커널을 QuickJS와 0-ULP 비트 일치하는 언박싱 + 자동 `v128` SIMD128(`f64x2`, `f32x4`, `i32x4`, `i16x8`, `i8x16`) Wasm으로 컴파일합니다(스칼라 연산 **15배~71배 가속**, TypedArray 루프 추가 **5배~79배 SIMD 가속**). `BindConfig{SharedMemory: true, TrustedBindings: true}`를 켜면 `qjs.wasm` 공유 메모리로 직접 디스패치(~26–28 ns/호출, 제로카피 `Float64Array`, Go 프록시 없음 — `Runtime.Snapshot` 호환)합니다.

```go
// Tier 1a: 일반 동적 JS 스크립트를 즉시 Baseline + Shape IC로 컴파일·실행 (디스크 캐시 포함)
val, baseBind, err := aot.EvalBaseline(ctx, rt, "app.js", dynamicSrc, aot.BaselineConfig{
	CacheDir: "/path/to/aot-cache",
})
if err != nil {
	return err
}
defer val.Free()
defer baseBind.Close()

// Tier 1b: 또는 일반 rt.Eval 호출에서 핫 함수만 자동 티어업 (콜드 코드 컴파일 비용 0)
tierCtrl, err := aot.EnableTierUp(rt, aot.TieredConfig{
	Threshold: 50,
	CacheDir:  "/path/to/aot-cache",
})
if err != nil {
	return err
}
defer tierCtrl.Close()

// Tier 2: 언박싱 수치·Float64Array 커널 (공유 메모리 제로카피 바인딩 또는 Go 직접 호출)
const src = `
function factorial(n) { return n <= 1 ? 1 : n * factorial(n - 1); }
function normalize(a) {
	let sum = 0;
	for (let i = 0; i < a.length; i++) sum += a[i];
	for (let i = 0; i < a.length; i++) a[i] /= sum;
	return sum;
}
function label(n) { return "n = " + n; } // 문자열은 Tier 2 대상이 아니므로 QuickJS에 남음
`

// 방법 1: 컴파일·1회 평가 후 JavaScript 호출을 공유 메모리로 투명하게 가속
mod, binding, err := aot.Load(ctx, rt, "kernels.js", src, aot.Config{}, aot.BindConfig{
	TrustedBindings: true,
	SharedMemory:    true,
})
if err != nil {
	return err
}
defer mod.Close()
defer binding.Close()

out, err := rt.EvalAs[string](ctx, "main.js", `
	const w = new Float64Array([1, 2, 5]);
	[normalize(w), w.join(" "), factorial(10), label(3), normalize([1, 3])].join(", ")
`)
// out == "8, 0.125 0.25 0.625, 3628800, n = 3, 4"
// binding.Stats() == {NativeCalls:2 GuardDeclines:1 DeoptBailouts:0}: 일반 배열은 QuickJS로 폴백

// 방법 2: Go에서 컴파일된 함수를 직접 호출 (JS 경계 오버헤드 없음)
inst, err := mod.Instantiate() // 생성 비용이 작으므로 고루틴마다 하나씩 생성
if err != nil {
	return err
}
defer inst.Close()

fact, _ := inst.Func("factorial")
f10, err := fact.CallFloat64(ctx, 10) // 3628800, 할당 없음

w := []float64{1, 2, 5}
res, err := inst.Call(ctx, "normalize", aot.Float64s(w)) // sum == 8; w는 이제 [0.125 0.25 0.625]
```

- **QuickJS와 비트 일치 시맨틱**: `NaN`, `-0`, `%`, `**`, TypedArray, `Error.stack`, 초월 `Math` 함수(`wasi-libc` 기반 `libm.wasm` 호출)까지 QuickJS-NG와 비트 단위로 동일한 결과를 계산합니다. 트랩이나 관찰 가능한 범위 밖 `undefined` 읽기 시 직접 호출은 `*TrapError`를 반환하고, 바인딩된 호출은 배열을 수정하지 않은 채 QuickJS로 투명하게 폴백합니다.
- **상세 문서**: Tier 2 상세 레퍼런스는 [docs/aot-reference.ko.md](docs/aot-reference.ko.md)를, 2단계 전체 아키텍처(Baseline + Shape IC, 자동 티어업, Tier 2 공유 메모리 브리지, 네이티브 코드 캐시 보안)는 [docs/aot.md](docs/aot.md)(영문)를 참고하세요.

---

## 설정과 API

`Runtime`, `Value`, `Function`, `Error`, `Pool`, `Snapshot` 및 선택 패키지(`aot`, `typescript`)의 전체 API 문서는 [pkg.go.dev](https://pkg.go.dev/github.com/ironpark/qngg)에서 확인할 수 있습니다.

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
	StrictInterruption  bool      // Wasmtime epoch 인터럽션 사용 (~25% 오버헤드; C 내장 루프까지 중단)
	CacheDir            string    // 컴파일된 QuickJS Wasm 모듈의 디스크 캐시 디렉터리
	DisableBuildCache   bool      // 런타임마다 QuickJS 모듈을 새로 컴파일
	LeakCheck           bool      // 값 생성 위치를 기록해 Close 시 누수 보고
	Snapshot            *Snapshot // Runtime.Snapshot에서 초기화된 JS 상태 복원
	MaxAOTTableSlots    int       // 공유 메모리 AOT용 동적 __indirect_function_table 슬롯 상한 (기본 16,384)
}
```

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

aot 패키지 (선택, 2단계 순수 Go QuickJS 바이트코드 → Core WebAssembly)
  ├─ Tier 1 Baseline + Shape IC 및 Tier 2 SharedMemory:
  │   Runtime의 Store에서 qjs.wasm 메모리·__indirect_function_table에 직접 링크 (~1.2 ns 디스패치)
  └─ Tier 2 격리 모드 (aot.Instance):
      컴파일된 모듈 + libm.wasm — aot.Instance당 독립 Store·Instance (WASI·호스트 호출 없음)
```

각 `Runtime`은 고유한 선형 메모리를 가진 독립 WebAssembly 인스턴스에서 실행되므로 런타임 간 상태를 공유하지 않으며, 하나의 장애가 다른 런타임에 영향을 주지 않습니다. 컴파일된 `qjs.wasm` 모듈은 런타임 간에 공유되며 `Config.CacheDir`로 디스크에 캐싱할 수 있습니다. `aot` 바이트코드→WebAssembly 컴파일러의 내부 아키텍처는 [docs/aot.md](docs/aot.md)를 참고하세요.

### 보안

- **메모리 격리**: QuickJS는 WebAssembly 선형 메모리 안에서만 실행되므로 Go 메모리에 접근할 수 없습니다.
- **파일시스템 제한**: 기본적으로 접근 불가합니다. `CWD` 설정 시 WASI 격리를 통해 해당 호스트 디렉터리만 `/`로 노출됩니다(`WritableCWD`가 없으면 읽기 전용). `FS`는 커스텀 백엔드를 마운트합니다(`WritableFS`가 없으면 읽기 전용; 경로 및 심볼릭 링크 제약은 [가상 파일시스템](#가상-파일시스템) 참고).
- **환경 변수 및 출력**: 환경 변수는 전달되지 않으며, `Stdout`/`Stderr`를 지정하지 않으면 출력이 버려집니다.
- **네트워크 차단**: JavaScript에 어떠한 소켓도 노출되지 않습니다.
- **위조 불가능한 Go 참조**: `ProxyValue`와 Go 함수는 JavaScript에서 위조할 수 없는 네이티브 객체이며, JavaScript에서 가비지 컬렉션되면 Go 측 참조도 해제됩니다.
- **중단 가능한 실행**: 무한 루프 도중에도 컨텍스트로 실행을 중단할 수 있습니다. 다만 거대한 문자열에 대한 `JSON.stringify` 같은 내장 함수는 `StrictInterruption`을 켜지 않으면 끝까지 실행된 뒤 멈춥니다([타임아웃과 취소](#타임아웃과-취소) 참고).
- **테넌트 격리**: `Pool`에서 재사용되는 런타임은 호출 간 전역 상태를 유지합니다. 테넌트를 격리하려면 `WithSnapshotReset()`으로 풀을 만들어 매 `Do` 전에 스냅샷에서 런타임을 복원하거나(약 31 µs), 별도 런타임을 사용하세요.
- **No cgo**: Wasmtime 네이티브 라이브러리는 `purego`를 통해 동적으로 로드됩니다.

### Wasmtime 네이티브 라이브러리

QNGG는 [wasmtime-pure-go](https://github.com/ironpark/wasmtime-pure-go)를 통해 [Wasmtime](https://wasmtime.dev/) 위에서 QuickJS-NG를 실행합니다. 대상 플랫폼(macOS, Linux, Windows의 `amd64`/`arm64`)용 Wasmtime C API 공유 라이브러리가 zstd 압축 형태로 바이너리에 내장되어 있으며, 최초 사용 시 `os.UserCacheDir()/wasmtime-pure-go`(불가 시 시스템 임시 디렉터리)에 압축 해제됩니다.

- **외부 라이브러리 지정**: `WASMTIME_PURE_GO_LIB` 환경 변수에 Wasmtime C API 공유 라이브러리 경로를 지정하면 내장 라이브러리 대신 로드합니다(버전은 바인딩과 일치해야 하며 현재 **Wasmtime v51.0.0**).
- **바이너리 크기 축소**: `-tags wasmtime_noembed`로 빌드하면 내장 라이브러리(플랫폼당 약 6~7 MB)를 제외하고 런타임에 `WASMTIME_PURE_GO_LIB`를 사용할 수 있습니다.
- **Linux libc**: 내장 Linux 라이브러리는 glibc가 필요합니다. Alpine 같은 musl 환경에서는 musl용 Wasmtime 빌드를 `WASMTIME_PURE_GO_LIB`로 제공하세요.

### 바이너리 검증

QNGG는 `go build`가 직접 컴파일하지 않는 사전 빌드 바이너리(`internal/qjswasm/qjs.wasm`, `aot` 패키지용 같은 libm인 `aot/internal/libm/libm.wasm`, Wasmtime 공유 라이브러리)를 포함합니다. CI가 매 푸시마다 모두 자동 검증하며 로컬에서도 직접 검증할 수 있습니다:

- **재현 가능한 WebAssembly 모듈**: 고정된 툴체인으로 Linux(`amd64` 또는 `arm64`)에서 소스부터 다시 빌드하면 커밋된 `qjs.wasm`, `libm.wasm`과 바이트 단위로 완전히 일치합니다:

  ```bash
  git submodule update --init
  scripts/install-wasm-toolchain.sh /tmp/toolchain # wasi-sdk 34, binaryen 133 (SHA-256 검증)
  make verify-wasm WASI_SDK=/tmp/toolchain/wasi-sdk WASM_OPT=/tmp/toolchain/binaryen/bin/wasm-opt
  ```

  *macOS용 wasi-sdk 패키지는 내장 라이브러리 빌드가 달라 바이트가 일치하지 않으므로, macOS에서는 `make build-linux`(Docker)를 사용해 정확한 Linux 아티팩트를 빌드하세요.*

- **공식 Wasmtime 라이브러리**: 내장 라이브러리는 `go.sum`과 Go 체크섬 DB로 고정된 `wasmtime-pure-go` 모듈에서 제공합니다. `scripts/verify-wasmtime.sh`(`gh` CLI와 `zstd` 필요)를 실행하면 `go.mod`가 요구하는 버전의 공식 Wasmtime 릴리즈 아카이브를 다운로드해 GitHub 공식 SHA-256 다이제스트와 대조하고, 내장 라이브러리와 바이트 단위로 비교합니다.

사전 빌드된 Wasmtime 라이브러리를 신뢰하지 않으려면 `-tags wasmtime_noembed`로 빌드하고 직접 빌드·감사한 Wasmtime 라이브러리를 `WASMTIME_PURE_GO_LIB`로 지정하세요.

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

# qjs.wasm(QuickJS-NG master 6ec2310)과 libm.wasm 빌드. 커밋된 모듈과 바이트 일치 확인은 verify-wasm 사용.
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
- **[fastschema/qjs](https://github.com/fastschema/qjs)** — QNGG의 기반이 된 업스트림 프로젝트 ([FORK.md](FORK.md) 참고)
- **[QuickJS](https://bellard.org/quickjs/)** (Fabrice Bellard) — 우아한 경량 JavaScript 엔진
- **[QuickJS-NG](https://github.com/quickjs-ng/quickjs)** — 유지보수되는 QuickJS 포크
- **[Wasmtime](https://wasmtime.dev/)** — 빠르고 안전한 WebAssembly 런타임
- **[wasmtime-go](https://github.com/bytecodealliance/wasmtime-go)** — [wasmtime-pure-go](https://github.com/ironpark/wasmtime-pure-go)로 포팅된 Wasmtime Go 바인딩
- **[purego](https://github.com/ebitengine/purego)** — cgo 없이 Go에서 C 함수 호출
