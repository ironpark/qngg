# QNGG - JavaScript in Go with QuickJS-NG and Wasmtime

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
  <strong>English</strong> | <a href="README.ko.md">한국어</a>
</p>

QNGG is a cgo-free, sandboxed JavaScript runtime for Go built on [QuickJS-NG](https://github.com/quickjs-ng/quickjs) (master after v0.18.0) and [Wasmtime](https://wasmtime.dev/). It runs modern ES2023 JavaScript (and optional TypeScript) inside isolated WebAssembly instances with sub-millisecond startup, context-based interruption, and rich Go–JS interoperability.

> Coming from `fastschema/qjs`? See [FORK.md](FORK.md) for key differences and the migration guide.

## Features

- **ES2023 JavaScript** via QuickJS-NG, including ES modules, `async`/`await`, and top-level `await`.
- **Optional TypeScript**: the `typescript` package compiles `.ts`/`.mts` files and imports using the Go port of TypeScript 7.
- **Sandboxed by default**: each runtime runs in its own WebAssembly instance with no filesystem, no environment variables, no network access, and discarded output unless explicitly granted.
- **Interruptible execution**: cancel a `context.Context` or set a deadline to stop runaway scripts — even infinite loops like `for (;;) {}`.
- **Go–JS interoperability**: convert structs, maps, slices, functions, and channels across the boundary, or pass Go values by reference with `ProxyValue`.
- **No cgo**: Wasmtime is loaded at runtime through [purego](https://github.com/ebitengine/purego) via [wasmtime-pure-go](https://github.com/ironpark/wasmtime-pure-go), so builds work with `CGO_ENABLED=0` and cross-compile without a C toolchain.
- **Fast startup & snapshots**: a new runtime starts in well under a millisecond, `Snapshot.New` clones preloaded JavaScript heaps into isolated runtimes in ~0.20 ms, and `Runtime.Restore` resets an existing runtime in place in **~31 µs** (~32,000 isolated resets/sec).
- **2-tier pure-Go AOT compilation (`aot` package)**:
  - **Tier 1 / 1.5 (Baseline + Unboxed Locals + 4-Way Shape/Global IC + Direct Calls + Speculative Guarded Inlining)**: `aot.EvalBaseline*` and automatic hot-function tier-up (`aot.EnableTierUp`) compile arbitrary dynamic JS (objects, arrays, TypedArrays, closures, classes, `try`/`catch`) into Core WebAssembly sharing `qjs.wasm`'s linear memory and `__indirect_function_table` (local `i32`/`f64` unboxing, direct AOT→AOT `call_indirect`, feedback-guided guarded small-method inlining & speculative numeric property unboxing, zero Go crossings), beating QuickJS-NG on all 8 Octane 2.0 suites (**1.72×** geomean vs. QuickJS-NG, **5.24×** geomean vs. `goja`).
  - **Tier 2 (Unboxed Numeric / `Float64Array`)**: `aot.Compile` / `aot.Load` compiles numeric and `Float64Array` kernels to unboxed Wasm bit-identical to QuickJS (**15×–71× faster** on bundled compute benchmarks; **34×** faster on zero-copy 10k `Float64Array` kernels via `BindConfig{SharedMemory: true}` at ~26 ns/call). Both tiers run with `CGO_ENABLED=0`, require no external toolchain, and support persistent native-code caching (`Cache` / `CacheDir`).

QNGG fits plugin systems, user-defined rules and formulas, templating, and running untrusted code.

| If you need... | Consider |
| --- | --- |
| Untrusted or multi-tenant scripts, memory limits, interruption, no cgo | **QNGG** |
| The fastest general/dynamic JavaScript compute and can ship cgo and V8 binaries | [v8go](https://github.com/tommie/v8go) |
| The cheapest startup and Go interop, for trusted scripts | [goja](https://github.com/dop251/goja) |

See [Performance](#performance) for measurements.

## Quick Start

Requires **Go 1.27** or later. The Wasmtime shared library is embedded, so nothing else needs to be installed (see [Wasmtime Native Library](#wasmtime-native-library)).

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
	rt, err := qngg.New(qngg.Config{MemoryLimit: 32 << 20}) // 32 MiB JavaScript heap
	if err != nil {
		log.Fatal(err)
	}
	defer rt.Close()

	// Go functions become JavaScript functions; a returned error is thrown in JS.
	prices := map[string]float64{"apple": 1.25, "pear": 2}
	if err := rt.Set("price", func(sku string) (float64, error) {
		if p, ok := prices[sku]; ok {
			return p, nil
		}
		return 0, fmt.Errorf("unknown SKU %q", sku)
	}); err != nil {
		log.Fatal(err)
	}

	// Every call that runs JavaScript takes a context, so deadlines stop runaway scripts.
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

## Performance

### Compared with goja and v8go

The [benchmarks](benchmarks/README.md) module runs the same workloads across QNGG, QNGG with [`aot`](#aot-compilation), [goja](https://github.com/dop251/goja), and [v8go](https://github.com/tommie/v8go) (the maintained fork). For `QNGG (aot)`, each cell shows `interruptible (DisableInterruption)` for direct `Func.CallFloat64` calls. Medians of 8 runs on an Apple M5 Ultra (macOS):

| Workload | QNGG | QNGG (`aot`) | goja | v8go |
| --- | --- | --- | --- | --- |
| New runtime, run `1 + 1`, close | 0.20 ms | — | **0.002 ms** | 0.54 ms |
| 10,000 calls from JavaScript into a Go function | **2.86 ms** typed, 2.95 ms `Function` | — | 2.88 ms | 13.2 ms |
| Go struct → JavaScript function → Go map | 5.3 µs | — | **4.8 µs** | 5.2 µs (through JSON) |
| Compute: `Factorial` (100,000 × recursive `factorial(10)`) | 24.3 ms | **1.41 ms** (**0.94 ms**) | 66.9 ms | 1.78 ms |
| Compute: `Sieve100k` (`Uint8Array` prime sieve) | 6.23 ms | 0.42 ms (**0.30 ms**) | 17.4 ms | 0.32 ms |
| Compute: `Fib30` (recursive Fibonacci) | 88.9 ms | **3.80 ms** (3.83 ms) | 167 ms | 4.72 ms |
| Compute: `FloatMath100k` (`Math.sqrt`/`floor`/`abs` and `%`) | 7.56 ms | 0.23 ms (0.11 ms) | 27.1 ms | **0.07 ms** |
| Compute: `Trig100k` (`Math.sin`/`cos`/`pow`/`log`) | 11.3 ms | 4.18 ms (3.64 ms) | 42.5 ms | **1.58 ms** |

Notes on `QNGG (aot)`:
- **Speedup vs. QuickJS**: **15×–71×** faster on `Factorial`, `Sieve100k`, `Fib30`, and `FloatMath100k`, and **2.7×–3.1×** faster on `Trig100k` (where most time is spent inside `libm.wasm`, running QuickJS-NG's own `wasi-libc` for bit-identical results). Interruption checks cost most in tight loops such as `FloatMath100k` and `Sieve100k`.
- **Go slice interop**: passing two 100,000-element Go slices to `dot(a, b)` (`go test -run '^$' -bench BenchmarkAOTVsInterpreter/DotProduct100k ./aot`, `Func.Call`, no interruption checks) takes 93.5 µs per call, copies included.

#### Octane 2.0 (Core 8, Dynamic JS)

For general dynamic JavaScript (objects, closures, GC, RegExp, dynamic dispatch), `BenchmarkOctane` runs the unmodified [Octane 2.0](https://github.com/chromium/octane) core 8 suites comparing QuickJS-NG (`qngg`), Tier 1/1.5 shared-memory Baseline AOT with local `i32`/`f64` unboxing + direct AOT→AOT calls + 4-way Shape/Global IC + feedback-guided guarded small-method inlining & speculative numeric unboxing (`qngg-aot` via `aot.EvalBaseline`), `goja`, and `v8go` (Apple M5 Ultra, `-benchtime=500ms -count=3` medians):

| Suite | QNGG | QNGG (`aot` Baseline) | goja | v8go | `aot` vs. QNGG | `aot` vs. goja |
| --- | --- | --- | --- | --- | --- | --- |
| `Richards` | 2.67 ms | **690 µs** | 7.11 ms | **52.2 µs** | **3.87×** | **10.3×** |
| `DeltaBlue` | 4.85 ms | **1.66 ms** | 10.9 ms | **29.8 µs** | **2.92×** | **6.6×** |
| `Crypto` | 78.1 ms | **45.4 ms** | 390 ms | **1.03 ms** | **1.72×** | **8.6×** |
| `RayTrace` | 31.4 ms | **27.0 ms** | 122 ms | **296 µs** | **1.17×** | **4.5×** |
| `EarleyBoyer` | 85.2 ms | **67.1 ms** | 223 ms | **1.69 ms** | **1.27×** | **3.3×** |
| `RegExp` | 143 ms | **134 ms** | 195 ms | **3.66 ms** | **1.06×** | **1.5×** |
| `Splay` | 1.55 ms | **1.26 ms** | 3.58 ms | **115 µs** | **1.23×** | **2.8×** |
| `NavierStokes` | 37.2 ms | **18.6 ms** | 293 ms | **1.89 ms** | **2.01×** | **15.8×** |

Geometric mean across all 8 Octane 2.0 suites: **QNGG (`aot` Baseline) is 1.72× faster than QuickJS-NG and 5.24× faster than `goja`** (interpreter-only QNGG is 3.05× faster than `goja`).

Trade-offs:
- **v8go**: JIT-compiled and by far the fastest for general dynamic JavaScript (Octane 2.0) and transcendental math, but requires cgo and prebuilt V8 binaries per platform, with high Go↔V8 call overhead.
- **goja**: pure Go with near-zero startup and interop overhead, but interprets JavaScript ~3.1× slower than QNGG (~5.2× slower than QNGG `aot` Baseline) on Octane 2.0 and allocates on the Go heap (no per-script memory limit).
- **QNGG**: runs general JavaScript ~3.1× faster than goja interpreted — and **~5.2× faster** with shared-memory **`aot` Baseline + Unboxed Locals + Direct Calls + 4-Way Shape/Global IC + Speculative Guarded Inlining** — without cgo, with per-runtime WebAssembly sandboxing, memory limits, filesystem isolation, and interruption. For numeric and `Float64Array` kernels, Tier 2 **`aot`** matches or beats V8 without cgo (`Factorial`, `Fib30`, and `Sieve100k` with `DisableInterruption`), and `BindConfig{SharedMemory: true, TrustedBindings: true}` cuts JS→AOT call overhead from ~521–1,557 ns to **26–28 ns/call** with zero-copy `Float64Array` access (**33×** faster than QuickJS on 10k-element kernels). One call across the Go↔Wasm boundary costs ~100 ns (`BenchmarkBoundaryCall`), so QNGG serializes entire objects and arrays in a single boundary call rather than per property.

**Cold start & disk caching**: the first runtime in a process compiles `qjs.wasm` to native code (~0.9 s on the machine above); subsequent runtimes reuse it in memory. Setting `Config.CacheDir` caches the compiled module on disk, reducing first-runtime startup in subsequent processes to ~0.6 ms. See [benchmarks/README.md](benchmarks/README.md) for reproduction commands and methodology (`v8go` requires cgo and clang 21+).

### Optimization Tips

1. **Use `Pool`** for concurrent workloads to reuse warm runtimes.
2. **Use `Runtime.Snapshot` + `Runtime.Restore` (or `WithSnapshotReset()`)** when you need strict per-request isolation with preloaded JS libraries (~31 µs per reset, ~117× faster than re-evaluating a 125 KB bundle).
3. **Pre-compile scripts to bytecode** with `Compile` / `EvalBytecode` for frequently executed code.
4. **Use `ProxyValue`** for large structs or shared Go state to avoid copying across the boundary.
5. **Set `Config.CacheDir`** so the compiled QuickJS WebAssembly module is reused across process restarts.
6. **Keep default interruption** (zero compute overhead via QuickJS's interrupt handler) unless deadlines must hold even inside long-running C built-ins, as for untrusted code: then use Wasmtime epoch interruption (`StrictInterruption: true`).
7. **Accelerate hot JS with the 2-tier [`aot` package](#aot-compilation)**: use `aot.EvalBaseline` (with `CacheDir` for **21×** faster warm loads) or `aot.EnableTierUp` (zero compile cost for cold scripts) for general dynamic JS, and `aot.Load` with `BindConfig{SharedMemory: true, TrustedBindings: true}` (26–28 ns/call, zero-copy `Float64Array`) or direct Go `Func.CallFloat64` calls for numeric/`Float64Array` hotspots (15×–71× faster).

## Contents

- [Core Concepts](#core-concepts) — [Values and Memory](#values-and-memory), [Errors](#errors), [Timeouts and Cancellation](#timeouts-and-cancellation)
- [Go-JS Interoperability](#go-js-interoperability) — [Go Functions](#go-functions), [Calling JavaScript from Go](#calling-javascript-from-go), [Type Conversions](#type-conversions), [ProxyValue](#proxyvalue)
- [Async and Concurrency](#async-and-concurrency) — [Async Operations](#async-operations), [Runtime Pool](#runtime-pool)
- [Modules, TypeScript, and Filesystems](#modules-typescript-and-filesystems) — [ES Modules](#es-modules), [TypeScript](#typescript), [Virtual Filesystems](#virtual-filesystems)
- [Bytecode, Snapshots, and AOT](#bytecode-snapshots-and-aot) — [Bytecode Compilation](#bytecode-compilation), [Runtime Snapshots](#runtime-snapshots), [AOT Compilation](#aot-compilation)
- [Configuration and API](#configuration-and-api)
- [Architecture and Security](#architecture-and-security) — [Architecture](#architecture), [Security](#security), [Wasmtime Native Library](#wasmtime-native-library), [Verifying the Binaries](#verifying-the-binaries)
- [Building from Source](#building-from-source) · [License](#license) · [Acknowledgments](#acknowledgments)

**More documentation**: [AOT Reference](docs/aot-reference.md) · [AOT Compiler Architecture](docs/aot.md) · [Benchmarks](benchmarks/README.md) · [Fork Notes & Migration from `fastschema/qjs`](FORK.md) · [pkg.go.dev](https://pkg.go.dev/github.com/ironpark/qngg)

---

*The code snippets below assume an existing runtime `rt` and context `ctx`, and return errors from an enclosing function.*

## Core Concepts

### Values and Memory

JavaScript values live in the QuickJS heap rather than Go's, so the Go garbage collector cannot free them. Ownership follows one consistent rule:

- **Every `*Value` returned to you is yours** — call `Free()` when done.
- **Passing a value to a method never transfers ownership** — you still call `Free()`.
- **Borrowed values have a no-op `Free()`**: `Runtime.Global()`, plus the arguments and `this` of a `Function` (valid only until the callback returns; call `Clone()` to keep them longer).
- **Values returned from a `Function`** are handed to JavaScript.
- **`rt.Close()`** frees all remaining values and causes subsequent runtime or value operations to fail with `ErrRuntimeClosed`. Using a freed value fails with `ErrFreed`.

```go
user := rt.NewObject()
defer user.Free()

name := rt.NewString("Alice")
defer name.Free()

if err := user.Set("name", name); err != nil { // name is still yours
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

if err := user.Set("age", 30); err != nil { // Go values are converted
	return err
}

keys, err := user.Keys()       // [name tags age]
out, err := json.Marshal(user) // {"name":"Alice","tags":["admin","editor"],"age":30}
```

Use `Value.Type()` to get a type name (`"String"`, `"Array"`, `"Map"`, `"Object"`, ...) and the `Is*` methods to inspect values. Coercing getters like `String()`, `Int32()`, and `Float64()` convert like JavaScript; use `Value.As[T]()` for strict conversions that return errors. For one-shot conversions without managing the intermediate `*Value`, use `rt.EvalAs[T]`, `v.CallAs[T]`, or `v.InvokeAs[T]`. Call `rt.GC()` to run QuickJS garbage collection and `rt.MemoryUsage()` to inspect QuickJS heap statistics.

#### Finding Leaks

Values that are never freed remain in the QuickJS heap until the runtime is closed. Enable leak checking to pinpoint where unfreed values were allocated: `UnfreedValues()` lists live values, and `Close()` returns a `*LeakError` (matching `ErrLeakedValues`).

```go
rt, _ := qngg.New(qngg.Config{LeakCheck: true})
name := rt.NewString("Alice") // never freed

err := rt.Close()
// 1 value was not freed
//	1 × String created at main.run (/src/app/main.go:42)
```

You can also enable leak checking globally without code changes via `QNGG_LEAKCHECK=1`:

```bash
QNGG_LEAKCHECK=1 go test ./...
```

> [!NOTE]
> Capturing stack traces adds overhead to value allocation, so keep leak checking disabled in production.

### Errors

Thrown JavaScript exceptions are returned as `*qngg.Error` with `Name`, `Message`, and `Stack`. Evaluating to an `Error` object without throwing it is not a Go error.

```go
_, err := rt.Eval(ctx, "main.js", `JSON.parse("{")`)

var jsErr *qngg.Error
if errors.As(err, &jsErr) {
	fmt.Println(jsErr.Name)    // SyntaxError
	fmt.Println(jsErr.Message) // Expected property name or '}' in JSON at position 1 ...
	fmt.Println(jsErr.Stack)   // JS stack trace ending "at <eval> (main.js:1:5)"
}
```

Sentinel errors can be tested with `errors.Is`:

| Sentinel | Meaning |
| --- | --- |
| `ErrInterrupted` | The call's `context.Context` was canceled or its deadline passed. |
| `ErrWasmTrap` | The QuickJS Wasm module trapped, e.g. deeply nested code exhausted the native stack with a `MaxStackSize` above the default. Like `ErrInterrupted`, the runtime must be closed or reset with `Restore`. |
| `ErrRuntimeClosed` | A runtime or one of its values was used after `Close()`. |
| `ErrPoolClosed` | A `Pool` was used after `Close()`. |
| `ErrFreed` | A `*Value` was used after `Free()`. |
| `ErrLeakedValues` | `Close()` found unfreed values when `LeakCheck` is enabled. |

Methods without an error return (such as `Int32()`) panic with these sentinels instead, except `String()`, which returns `<invalid qngg.Value>`.

### Timeouts and Cancellation

Every call that runs JavaScript takes a `context.Context`. When canceled or expired, execution stops wherever it is — including tight loops, timers, and pending async Go calls — and returns an error matching `ErrInterrupted`.

```go
ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
defer cancel()

_, err := rt.Eval(ctx, "untrusted.js", `for (;;) {}`)
fmt.Println(errors.Is(err, qngg.ErrInterrupted))      // true
fmt.Println(errors.Is(err, context.DeadlineExceeded)) // true
```

> [!WARNING]
> After interruption, the runtime's state is undefined. All subsequent calls on it fail until it is closed or reset from a snapshot with `Runtime.Restore`, which recovers it. `Pool` discards interrupted runtimes automatically, or with `WithSnapshotReset()` restores them for reuse.

By default, interruption uses QuickJS's built-in interrupt handler (with zero compute overhead), which stops JavaScript loops, recursion, catastrophic RegExp backtracking, timers, and async Go calls. It cannot stop a built-in function midway, so a call returns late by the rest of the built-in running at the deadline: seconds for `indexOf` or `JSON.stringify` on a string of hundreds of megabytes, or for `indexOf` of a long pattern in a string of a few hundred kilobytes. `Config.MemoryLimit` bounds the first case but not the second. Set `Config.StrictInterruption: true` to use Wasmtime epoch interruption instead (adds ~20–30% compute overhead, but also interrupts long-running native C built-ins, within a millisecond); use it when a deadline must hold for untrusted code. Set `Config.DisableInterruption: true` to check contexts only before a call starts.

> [!NOTE]
> Exceeding `Config.MemoryLimit` throws `InternalError: out of memory`, which QuickJS-NG does not let `try`/`catch` catch: the call fails with a `*qngg.Error` named `InternalError`, and the runtime stays usable.

---

## Go-JS Interoperability

### Go Functions

`rt.Set` converts Go values — including functions — and assigns them to globals:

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

Call conversion rules:
- **Parameters**: arguments are converted using the same rules as `Value.As`. Missing arguments become zero values, extra arguments are ignored, and variadic parameters collect the rest. Incompatible arguments (such as `"x"` for an `int`) throw an error in JavaScript.
- **Context**: a leading `context.Context` parameter receives the context of the active call.
- **Returns**: a trailing non-nil `error` is thrown in JavaScript. A single non-error result is returned directly; multiple results are returned as an array.

For direct access to `*qngg.Value` arguments or throwing specific JS error types, register a `qngg.Function` with `SetFunc`:

```go
err := rt.SetFunc("describe", func(call *qngg.FunctionCall) (*qngg.Value, error) {
	if len(call.Args()) == 0 {
		return nil, &qngg.Error{Name: "TypeError", Message: "describe needs an argument"}
	}
	return call.Runtime().NewString(call.Arg(0).Type()), nil
})
// describe([1, 2]) === "Array"; describe() throws a TypeError
```

### Calling JavaScript from Go

Invoke methods directly with `Invoke` (or `Call` for standalone functions), or wrap a JS function as a typed Go function with `As`:

```go
calc, err := rt.Eval(ctx, "calc.js", `({
	add: (a, b) => a + b,
	fail: () => { throw new RangeError("out of range") },
})`)
if err != nil {
	return err
}
defer calc.Free()

sum, err := calc.Invoke(ctx, "add", 1, 2) // Go arguments are converted automatically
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

// Convert a JS function into a typed Go function (an optional leading
// context.Context propagates cancellation and timeouts).
addFn, _ := calc.Get("add")
defer addFn.Free()
add, err := addFn.As[func(context.Context, int, int) (int, error)]()
n, err := add(ctx, 40, 2) // 42
```

For one-shot typed results without manually freeing the intermediate `*Value`, use `rt.EvalAs[T]`, `v.CallAs[T]`, or `v.InvokeAs[T]`.

### Type Conversions

`Runtime.ToValue` (and `Set`) converts Go values to JavaScript, and `Value.As[T]()` converts JavaScript values to the requested Go type:

| Go | JavaScript |
| --- | --- |
| `bool`, numbers, `string` | boolean, number, string |
| `nil`, nil pointers, maps, slices, channels | `null` |
| `time.Time` | `Date` |
| `*big.Int` | `BigInt` (`As` also converts `BigInt` to integer types that fit) |
| `[]byte` | `ArrayBuffer` (`As` also reads typed arrays and `DataView`) |
| slices and arrays | `Array` (`As` also reads `Set`) |
| maps | object (`As` also reads `Map`) |
| structs | object with exported fields (named by `json` tags) and methods |
| functions | function (see [Go Functions](#go-functions) and [Calling JavaScript from Go](#calling-javascript-from-go)) |
| channels (Go → JS) | object with non-blocking `send`, `receive`, `close`, `length`, and `capacity` methods |
| `error` | `Error` |
| `*Value` | the value itself (cloned) |
| value wrapped by `NewProxyValue` | opaque object (see [ProxyValue](#proxyvalue)) |

`As[any]()` chooses Go types automatically: objects become `map[string]any`, arrays `[]any`, numbers `int` or `float64`, and BigInts `*big.Int`.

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

`ToValue` converts by copying: a Go function receiving a converted struct gets a fresh copy. To pass a Go value through JavaScript **by reference** — such as a `context.Context`, database handle, or large struct — wrap it with `NewProxyValue`. JavaScript sees an opaque object it cannot inspect or forge, and Go functions or `As` retrieve the original Go value.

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

## Async and Concurrency

### Async Operations

`Eval` automatically runs the event loop (microtasks, timers, and async Go calls) and awaits any promise returned by the script.

#### Concurrent Go Functions (`qngg.Async`)

Wrap a Go function with `qngg.Async` so each call from JavaScript returns a `Promise` and runs on its own goroutine. Multiple calls, timers, and JavaScript code run concurrently; the promise resolves to the return value(s) or rejects on error or panic.

```go
rt.Set("fetchUser", qngg.Async(func(ctx context.Context, id int) (User, error) {
	return db.LoadUser(ctx, id) // runs on its own goroutine
}))

result, err := rt.Eval(ctx, "main.js", `
	const [a, b] = await Promise.all([fetchUser(1), fetchUser(2)]); // runs in parallel
	a.name + " & " + b.name;
`, qngg.TopLevelAwait())
```

Arguments are converted on the runtime's goroutine before spawning, and results are converted back on the runtime's goroutine after completion. The wrapped Go function must not access the runtime or its `*Value`s directly. A leading `context.Context` parameter receives the call's context and is canceled with it.

#### Manual Promises (`NewPromise` / `Resolver`)

For custom goroutine or callback workflows, `NewPromise` returns a JS promise and a thread-safe `Resolver`:

```go
rt.SetFunc("download", func(call *qngg.FunctionCall) (*qngg.Value, error) {
	url := call.Arg(0).String() // read arguments on the runtime's goroutine
	promise, res := call.Runtime().NewPromise()

	go func() {
		body, err := fetch(url)
		if err != nil {
			res.Reject(err)
			return
		}
		res.Resolve(body) // converted with ToValue on the runtime's goroutine
	}()

	return promise, nil
})
```

- `Eval` and `Await` wait for all pending `Async` calls and `NewPromise` promises until their context is done. Always settle promises you create; an unsettled `Resolver` that is garbage-collected automatically rejects its promise.
- Awaiting a promise with no remaining pending work fails immediately rather than hanging.
- `SetAsyncFunc` registers a `Function` exposed as `async` to JavaScript, but executed synchronously on the runtime's goroutine, returning an immediately settled promise.

#### Awaiting Promises from Go

Use `Value.Await` when calling an async JavaScript function from Go:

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

### Runtime Pool

A single `Runtime` is not safe for concurrent use. Use `Pool` to serve concurrent goroutines with dedicated, reusable runtimes. Runtimes that panic during `Do`, or are interrupted in a pool without `WithSnapshotReset()`, are automatically discarded rather than returned to the pool. Pass `qngg.WithMaxActive(n)` to bound concurrent runtimes and make excess callers wait until a slot opens or their context is done.

```go
pool, err := qngg.NewPool(8, qngg.Config{}, func(rt *qngg.Runtime) error {
	// Runs once for each newly created runtime.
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
> Values created inside `pool.Do` / `pool.DoAs` must be freed before the callback returns and must not be used afterward.

---

## Modules, TypeScript, and Filesystems

### ES Modules

Register in-memory modules with `LoadModule` and evaluate module code with `qngg.AsModule()`:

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

`EvalFile` and `LoadModuleFile` load files from `Config.CWD` or `Config.FS`. Relative imports resolve against the importing module's path.

For dynamic or in-memory module resolution without a virtual filesystem, set `Config.ModuleLoader` (returning `fs.ErrNotExist` falls back to `Config.FS`/`Config.CWD`; loaded source is still passed through `Config.Transform`):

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

Import the optional `github.com/ironpark/qngg/typescript` package and set `Config.Transform: typescript.Transform` to compile `.ts` and `.mts` sources automatically — whether passed to `Eval`, loaded via `EvalFile`/`LoadModuleFile`, or imported from other modules. Imports follow TypeScript's resolution rules, so both `"./util"` and `"./util.js"` resolve `./util.ts`.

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

Details to keep in mind:
- **Type stripping only**: powered by the Go port of TypeScript 7 via [exits](https://github.com/ironpark/exits). Like `tsc --isolatedModules`, each file is compiled independently without type checking (run `tsc --noEmit` to check types). Syntax errors throw a `SyntaxError`.
- **ES2023 lowering**: syntax not natively supported by QuickJS-NG (such as decorators) is lowered to ES2023.
- **Built-in caching**: small files compile in well under a millisecond, and `Transform` caches the last 256 compiled files so runtimes in a `Pool` compile shared code once.
- **Line numbers & binary size**: error stack traces refer to compiled JavaScript line numbers, which may differ from the TypeScript source. Importing `qngg/typescript` adds ~19 MB to the binary; projects that do not import it are unaffected.

Because `Config.Transform` accepts any `func(name, src string) (string, error)`, you can plug in custom preprocessors or other transpilers the same way.

### Virtual Filesystems

Set `Config.FS` to a `qngg.FS` to back module loading and the `qjs:std`/`qjs:os` file APIs with a custom filesystem. To use an [afero](https://github.com/spf13/afero) backend (without adding an afero dependency to QNGG), wrap it with `qngg.AdaptFS`:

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
// result.String() == "HELLO"; /output.txt is also visible to Go through fsys.
```

`AdaptFS` accepts any `qngg.FSBackend[F]`; backends whose files already implement `qngg.File` can implement `qngg.FS` directly.

Constraints and behavior:
- **Mount & permissions**: `FS` is mounted at `/` and is read-only unless `WritableFS` is true. Backend restrictions (such as `afero.NewReadOnlyFs`) still apply. `FS` and `CWD` are mutually exclusive; use `afero.NewBasePathFs` to expose a subtree.
- **Symbolic links**: symlinks are unsupported and rejected when detectable. OS-backed filesystems must not have path components concurrently swapped for symlinks; use `CWD` when OS-enforced confinement is required.
- **Metadata & polling**: regular files are always reported ready for readiness handlers, and modification time is reported for all three WASI timestamps.
- **Ownership & concurrency**: `rt.Close()` closes open file handles created by that runtime but leaves the filesystem and output writers open for the caller. A filesystem shared across a `Pool` must be safe for concurrent access (as `afero.MemMapFs` is).

---

## Bytecode, Snapshots, and AOT

### Bytecode Compilation

Compile scripts once and execute the bytecode in any runtime, skipping parsing:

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

Pass `qngg.AsModule()` to `Compile` for ES modules (`EvalBytecode` reads from the bytecode whether it is a module or uses top-level await), or register module bytecode with `LoadModuleBytecode`.

### Runtime Snapshots

When each request needs a fresh, isolated runtime with a preloaded JavaScript library or module graph, capture an in-memory `Snapshot` once and restore it into new runtimes without re-parsing or re-running initialization code:

```go
// Initialize your JS bundle once and take an immutable snapshot.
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

// Restore an isolated runtime per request and attach request-specific Go bindings.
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

`Snapshot` also plugs directly into `Config.Snapshot` for `qngg.New` and `qngg.NewPool`, and `Runtime.Restore(snap)` resets an existing runtime in place without recreating the Wasmtime store. Pass `qngg.WithSnapshotReset()` to `NewPool` to reset reused workers automatically before every `Do` call:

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

Behavior and constraints:
- **Concurrency & isolation**: a `Snapshot` is immutable and safe to restore concurrently from multiple goroutines. Each restored runtime gets its own linear memory copy (and `Restore` zeroes the unused C stack, which snapshots leave out, and any extra grown pages); mutations never leak across runtimes, and the original runtime remains usable after `Snapshot()`. `Restore` also recovers a runtime that was interrupted or trapped.
- **Per-runtime configuration**: `CWD`, `FS`, `Stdout`, `Stderr`, `Transform`, `ModuleLoader`, `DisableInterruption`, `StrictInterruption`, `LeakCheck`, and any non-zero `MemoryLimit`, `MaxStackSize`, or `GCThreshold` apply independently to each restored runtime.
- **Pure JS state only**: `Snapshot()` runs QuickJS GC, flushes buffered stdio, and resets WASI preopen state before capturing memory. It returns an error if JavaScript is currently executing, if async promises are pending, or if Go functions or `ProxyValue`s remain reachable in JavaScript — register Go bindings on each restored runtime instead.
- **Performance**: for a 125 KB bundle defining 2,000 functions (Apple M5 Ultra), fresh `New` + `Eval` takes ~3.6 ms and `EvalBytecode` takes ~0.93 ms, whereas `snap.New` takes **~0.20 ms** (~18× faster) and in-place `rt.Restore(snap)` / `Pool` with `WithSnapshotReset()` takes **~31 µs** (~117× faster than fresh `Eval`, ~30× faster than bytecode).

### AOT Compilation

`github.com/ironpark/qngg/aot` provides a 2-tier pure-Go QuickJS-NG bytecode-to-WebAssembly compiler executed as native code via Wasmtime Cranelift (`CGO_ENABLED=0`, no external toolchain):

- **Tier 1 — General-Purpose Baseline + Shape IC (`EvalBaseline`, `EvalBaselineFile`, `EvalBaselineBytecode`, `EnableTierUp`)**: compiles arbitrary dynamic JS (objects, arrays, TypedArrays, closures, classes, `try`/`catch`) into a single Wasm module sharing `qjs.wasm`'s linear memory and `__indirect_function_table` (~1.2 ns dispatch, inline `fast_array`/TypedArray fast paths, and 2-way polymorphic `JSShape` inline caches). Use `EnableTierUp` so cold scripts stay on the interpreter and hot functions auto-compile once they cross `Threshold` calls, and set `CacheDir` or `Cache` to reuse compiled native code across restarts (**17×** faster load+eval on Octane `richards.js`).
- **Tier 2 — Unboxed Numeric & `Float64Array` (`Compile`, `Load`, `Bind`, `Instance`)**: compiles numeric and `Float64Array` kernels to unboxed `f64`/`i32` Wasm with bit-identical QuickJS semantics (**15×–71×** faster). Enable `BindConfig{SharedMemory: true, TrustedBindings: true}` to dispatch directly through `qjs.wasm`'s shared linear memory (~26–28 ns/call, zero-copy `Float64Array`, zero Go proxies — compatible with `Runtime.Snapshot`).

```go
// Tier 1a: Eager Baseline + Shape IC for any dynamic JS script (with on-disk native cache).
val, baseBind, err := aot.EvalBaseline(ctx, rt, "app.js", dynamicSrc, aot.BaselineConfig{
	CacheDir: "/path/to/aot-cache",
})
if err != nil {
	return err
}
defer val.Free()
defer baseBind.Close()

// Tier 1b: Or enable automatic hot-function tier-up on ordinary rt.Eval calls (0 compile cost for cold code).
tierCtrl, err := aot.EnableTierUp(rt, aot.TieredConfig{
	Threshold: 50,
	CacheDir:  "/path/to/aot-cache",
})
if err != nil {
	return err
}
defer tierCtrl.Close()

// Tier 2: Unboxed numeric & Float64Array kernels (zero-copy shared-memory dispatch or direct Go calls).
const src = `
function factorial(n) { return n <= 1 ? 1 : n * factorial(n - 1); }
function normalize(a) {
	let sum = 0;
	for (let i = 0; i < a.length; i++) sum += a[i];
	for (let i = 0; i < a.length; i++) a[i] /= sum;
	return sum;
}
function label(n) { return "n = " + n; } // strings are not Tier 2: stays on QuickJS
`

// Option 1: Compile, evaluate once, and transparently accelerate JavaScript calls (in-place shared memory).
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
// binding.Stats() == {NativeCalls:2 GuardDeclines:1 DeoptBailouts:0}: plain array fell back to QuickJS

// Option 2: Call compiled functions directly from Go (no JS boundary overhead).
inst, err := mod.Instantiate() // cheap: create one per goroutine
if err != nil {
	return err
}
defer inst.Close()

fact, _ := inst.Func("factorial")
f10, err := fact.CallFloat64(ctx, 10) // 3628800, allocation-free

w := []float64{1, 2, 5}
res, err := inst.Call(ctx, "normalize", aot.Float64s(w)) // sum == 8; w is now [0.125 0.25 0.625]
```

- **Exact QuickJS semantics**: bit-identical to QuickJS-NG—including `NaN`, `-0`, `%`, `**`, typed arrays, `Error.stack`, and transcendental `Math` functions (which call QuickJS-NG's own `wasi-libc` compiled to `libm.wasm`). On traps or observable out-of-bounds `undefined`, direct calls return `*TrapError` and bound calls fall back transparently to QuickJS without mutating arrays.
- **Full details**: see [docs/aot-reference.md](docs/aot-reference.md) for the Tier 2 reference and [docs/aot.md](docs/aot.md) for the full 2-tier architecture (Baseline + Shape IC, auto tier-up, Tier 2 shared-memory bridge, and native-code cache security).

---

## Configuration and API

See [pkg.go.dev](https://pkg.go.dev/github.com/ironpark/qngg) for complete generated API documentation covering `Runtime`, `Value`, `Function`, `Error`, `Pool`, `Snapshot`, and the optional `aot` and `typescript` subpackages.

```go
type Config struct {
	CWD                 string    // Host directory mounted as "/" (default: no filesystem)
	WritableCWD         bool      // Allow JS writes under CWD (default: read-only)
	FS                  qngg.FS   // Virtual filesystem mounted as "/"; mutually exclusive with CWD
	WritableFS          bool      // Allow JS writes to FS (default: read-only)
	Transform           func(name, src string) (string, error) // Rewrites code before compile (e.g. typescript.Transform)
	ModuleLoader        func(ctx context.Context, name string) (string, error) // Custom module resolver (before FS/CWD)
	Stdout, Stderr      io.Writer // Output for console.log and friends (default: discarded)
	MemoryLimit         int       // QuickJS heap limit in bytes (exceeding it throws an uncatchable InternalError)
	MaxStackSize        int       // QuickJS stack limit in bytes (default 96 KiB with 8 MiB thread stacks, at most 224 KiB)
	GCThreshold         int       // GC trigger threshold in bytes
	DisableInterruption bool      // Skip interruption checks while JS runs (contexts checked before calls only)
	StrictInterruption  bool      // Use Wasmtime epoch interruption (~25% overhead; also stops native C built-ins)
	CacheDir            string    // On-disk cache directory for the compiled QuickJS Wasm module
	DisableBuildCache   bool      // Recompile the QuickJS module for every runtime
	LeakCheck           bool      // Record value allocation sites and report leaks on Close
	Snapshot            *Snapshot // Restore initialized JS state from a Runtime.Snapshot
	MaxAOTTableSlots    int       // Max dynamic __indirect_function_table slots for shared-memory AOT (default 16,384)
}
```

---

## Architecture and Security

### Architecture

```text
Go application
  │  qngg API: Runtime, Value, Pool
  ▼
Wasmtime C API, loaded at runtime via purego (no cgo)
  │  one Store and Instance per Runtime
  ▼
qjs.wasm: QuickJS-NG compiled with wasi-sdk
  │  WASI: optional CWD/FS mount, stdout/stderr, clocks
  └─ callbacks into Go for Go functions and reference release

aot package (optional, 2-tier pure-Go QuickJS bytecode → Core WebAssembly)
  ├─ Tier 1 Baseline + Shape IC & Tier 2 SharedMemory:
  │   linked into Runtime's Store against qjs.wasm memory & __indirect_function_table (~1.2 ns dispatch)
  └─ Tier 2 Isolated (aot.Instance):
      compiled module + libm.wasm, one Store and Instance per aot.Instance (no WASI, no host calls)
```

Each `Runtime` runs in an isolated WebAssembly instance with its own linear memory, so runtimes share no state and a fault in one cannot affect another. The compiled `qjs.wasm` module is shared across runtimes and can be cached on disk via `Config.CacheDir`. See [docs/aot.md](docs/aot.md) for the internal architecture of the `aot` bytecode-to-WebAssembly compiler.

### Security

- **Memory isolation**: QuickJS executes inside WebAssembly linear memory and cannot access Go memory.
- **Filesystem confinement**: none by default. `CWD` exposes only that host directory as `/` (read-only unless `WritableCWD` is set) using WASI confinement. `FS` mounts a custom backend (read-only unless `WritableFS` is set; see [Virtual Filesystems](#virtual-filesystems) for symlink and path constraints).
- **Environment & output**: no environment variables are exposed; output is discarded unless `Stdout`/`Stderr` are provided.
- **No network access**: no sockets are exposed to JavaScript.
- **Unforgeable Go references**: `ProxyValue`s and Go functions are backed by native objects that JavaScript cannot forge, and underlying Go references are released when JavaScript garbage-collects them.
- **Interruptible execution**: contexts stop running scripts even inside infinite loops. A built-in function such as `JSON.stringify` on a huge string runs to completion first unless `StrictInterruption` is set (see [Timeouts and Cancellation](#timeouts-and-cancellation)).
- **Tenant isolation**: runtimes reused by a `Pool` retain their global state between calls. To isolate tenants, create the pool with `WithSnapshotReset()`, which restores every runtime from a snapshot before each `Do` (about 31 µs), or use separate runtimes.
- **No cgo**: Wasmtime is loaded dynamically through `purego`.

### Wasmtime Native Library

QNGG runs QuickJS-NG on [Wasmtime](https://wasmtime.dev/) via [wasmtime-pure-go](https://github.com/ironpark/wasmtime-pure-go). The zstd-compressed Wasmtime C API shared library for the target platform (macOS, Linux, and Windows on `amd64`/`arm64`) is embedded in the binary and extracted on first use to `os.UserCacheDir()/wasmtime-pure-go` (falling back to the system temp directory).

- **Custom library path**: set `WASMTIME_PURE_GO_LIB` to load an external Wasmtime C API shared library matching the binding version (currently **Wasmtime v51.0.0**).
- **Smaller binaries**: build with `-tags wasmtime_noembed` to omit the embedded library (~6–7 MB per platform) and supply `WASMTIME_PURE_GO_LIB` at runtime.
- **Linux libc**: the embedded Linux library requires glibc. On musl systems (such as Alpine), provide a musl build of Wasmtime via `WASMTIME_PURE_GO_LIB`.

### Verifying the Binaries

QNGG ships prebuilt binaries that `go build` does not compile: `internal/qjswasm/qjs.wasm` (QuickJS-NG compiled to WebAssembly), `aot/internal/libm/libm.wasm` (the same libm, for the `aot` package), and the Wasmtime shared libraries. CI verifies them on every push, and you can verify them locally:

- **Reproducible WebAssembly modules**: rebuilding from source with the pinned toolchain on Linux (`amd64` or `arm64`) reproduces the committed `qjs.wasm` and `libm.wasm` byte for byte:

  ```bash
  git submodule update --init
  scripts/install-wasm-toolchain.sh /tmp/toolchain # wasi-sdk 34, binaryen 133 (SHA-256 verified)
  make verify-wasm WASI_SDK=/tmp/toolchain/wasi-sdk WASM_OPT=/tmp/toolchain/binaryen/bin/wasm-opt
  ```

  *macOS packages of wasi-sdk ship differently built libraries, so native macOS builds differ in bytes; use `make build-linux` (Docker) to build the exact Linux artifact.*

- **Official Wasmtime libraries**: the embedded libraries come from `wasmtime-pure-go` (pinned by `go.sum` and the Go checksum database). Run `scripts/verify-wasmtime.sh` (requires `gh` and `zstd`) to download the official Wasmtime release archives for the version in `go.mod`, verify their GitHub-published SHA-256 digests, and compare the libraries byte for byte against the embedded ones.

If you prefer not to trust the prebuilt Wasmtime library, build with `-tags wasmtime_noembed` and point `WASMTIME_PURE_GO_LIB` at a Wasmtime library you built or audited yourself.

---

## Building from Source

### Prerequisites

- Go 1.27+
- wasi-sdk 34 and binaryen 133 (installed via `scripts/install-wasm-toolchain.sh`)
- CMake 3.16+
- Make

### Build and Test

```bash
# Clone with submodules
git clone --recursive https://github.com/ironpark/qngg.git
cd qngg

# Install wasi-sdk 34 and binaryen 133 (verified against pinned SHA-256 digests)
scripts/install-wasm-toolchain.sh "$HOME/.local/qngg-toolchain"

# Build qjs.wasm (QuickJS-NG master 6ec2310) and libm.wasm. Use verify-wasm to confirm byte-for-byte
# match with the committed modules. On macOS, use `make build-linux` (Docker)
# before committing C changes so the build matches CI.
make build \
  WASI_SDK="$HOME/.local/qngg-toolchain/wasi-sdk" \
  WASM_OPT="$HOME/.local/qngg-toolchain/binaryen/bin/wasm-opt"

# Run tests
go test ./...
go -C tests/afero test -race ./... # Optional afero backend integration tests
```

---

## License

MIT License — see [LICENSE](LICENSE).

Third-party components retain their own licenses:
- [QuickJS-NG](https://github.com/quickjs-ng/quickjs), compiled into `qjs.wasm` — MIT ([LICENSE](https://github.com/quickjs-ng/quickjs/blob/master/LICENSE))
- [wasmtime-go](https://github.com/bytecodealliance/wasmtime-go), via [wasmtime-pure-go](https://github.com/ironpark/wasmtime-pure-go) — Apache-2.0
- [Wasmtime](https://github.com/bytecodealliance/wasmtime) shared libraries, embedded by `wasmtime-pure-go` — Apache-2.0 WITH LLVM-exception

## Acknowledgments

Built on the shoulders of giants:
- **[fastschema/qjs](https://github.com/fastschema/qjs)** — the project QNGG is forked from (see [FORK.md](FORK.md)).
- **[QuickJS](https://bellard.org/quickjs/)** by Fabrice Bellard — the JavaScript engine.
- **[QuickJS-NG](https://github.com/quickjs-ng/quickjs)** — the maintained QuickJS fork.
- **[Wasmtime](https://wasmtime.dev/)** — fast, secure WebAssembly runtime.
- **[wasmtime-go](https://github.com/bytecodealliance/wasmtime-go)** — Go bindings for Wasmtime, ported to purego in [wasmtime-pure-go](https://github.com/ironpark/wasmtime-pure-go).
- **[purego](https://github.com/ebitengine/purego)** — calling C from Go without cgo.
