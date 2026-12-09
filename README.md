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
- **Unified CJS/ESM Module Registry**: the optional `registry` package provides a Goja-inspired, concurrency-safe module `Registry` (`io/fs.FS`, custom loaders, native Go modules, Node-style resolution & `package.json` `exports`, and transparent CommonJS `require()` + ES Module `import` interop).
- **Optional TypeScript**: the `typescript` package compiles `.ts`/`.mts` files and imports using the Go port of TypeScript 7.
- **Sandboxed by default**: each runtime runs in its own WebAssembly instance with no filesystem, no environment variables, no network access, and discarded output unless explicitly granted.
- **Interruptible execution**: cancel a `context.Context` or set a deadline to stop runaway scripts — even infinite loops like `for (;;) {}`.
- **Go–JS interoperability**: convert structs, maps, slices, functions, and channels across the boundary, or pass Go values by reference with `ProxyValue`.
- **No cgo**: Wasmtime is loaded at runtime through [purego](https://github.com/ebitengine/purego) via [wasmtime-pure-go](https://github.com/ironpark/wasmtime-pure-go), so builds work with `CGO_ENABLED=0` and cross-compile without a C toolchain.
- **Fast startup & snapshots**: a new runtime starts in well under a millisecond, `Snapshot.New` clones preloaded JavaScript heaps into isolated runtimes in ~0.20 ms, and `Runtime.Restore` resets an existing runtime in place in **~31 µs** (~32,000 isolated resets/sec).
- **Pure-Go AOT & RegExp JIT (`aot` package)**: compiles both general dynamic JS (Tier 1/1.5 + RegExp Wasm JIT, **9.1×** faster than `goja` on Octane 2.0) and numeric/TypedArray kernels (Tier 2 + Wasm SIMD128, bit-identical to QuickJS) directly to Wasmtime native code with `CGO_ENABLED=0` and disk caching.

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
	rt, err := qngg.New(qngg.WithMemoryLimit(32 << 20)) // 32 MiB JavaScript heap
	if err != nil {
		log.Fatal(err)
	}
	defer rt.Close()

	// Go functions become JavaScript functions; returned errors keep their Go cause across JS!
	errUnknownSKU := errors.New("unknown SKU")
	prices := map[string]float64{"apple": 1.25, "pear": 2}
	if err := rt.Set("price", func(sku string) (float64, error) {
		if p, ok := prices[sku]; ok {
			return p, nil
		}
		return 0, fmt.Errorf("%w: %q", errUnknownSKU, sku)
	}); err != nil {
		log.Fatal(err)
	}

	// Every call that runs JavaScript takes a context, so deadlines stop runaway scripts.
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	total, err := rt.EvalAs[float64](ctx, `3 * price("apple") + price("pear")`)
	fmt.Println(total, err) // 5.75 <nil>

	_, err = rt.Eval(ctx, `price("kiwi")`, qngg.WithFilename("rule.js"))
	var jsErr *qngg.Error
	fmt.Println(errors.As(err, &jsErr), errors.Is(err, errUnknownSKU), jsErr.Message)
	// true true unknown SKU: "kiwi"

	_, err = rt.Eval(ctx, `for (;;) {}`)
	fmt.Println(errors.Is(err, qngg.ErrInterrupted)) // true
}
```

## Performance

<p align="center">
  <img src="docs/benchmarks.svg" alt="QNGG Performance Overview (Head-to-Head vs v8go and goja, Octane 2.0, and Wasm SIMD128)" width="960" />
</p>

### Trade-offs

- **QNGG**: no cgo, per-runtime WebAssembly sandboxing, memory limits, filesystem isolation, fast `~31 µs` snapshot resets, and low JS→Go call overhead (`4.6×` faster than `v8go`). Runs Octane 2.0 **~3.2×** faster than `goja` interpreted and **~9.1×** faster with [`aot`](#aot-compilation) (**2.89×** over QuickJS-NG), while Tier 2 AOT + SIMD128 matches or beats V8 on numeric/TypedArray kernels with 0-ULP QuickJS parity.
- **v8go**: V8's optimizing JIT is still **~18× faster** than QNGG `aot` on general dynamic JS (Octane 2.0) and **2.6×–3.3× faster** on `Trig100k` / `FloatMath100k`, at the cost of cgo, prebuilt V8 binaries per platform, slower runtime creation, and higher Go↔V8 call overhead.
- **goja**: pure Go with near-zero startup (**2 µs** vs. 200 µs for QNGG) and direct Go heap interop, at the cost of ~9.1× slower JS execution on Octane 2.0 and no per-script memory limits.

> For full benchmark tables (runtime startup, Go↔JS calls, conversions, Octane 2.0 8-suite breakdown, compute, Tier 2 SIMD128, cold start / `CacheDir`) and reproduction steps, see [benchmarks/README.md](benchmarks/README.md).

### Optimization Tips

1. **Use `Pool`** for concurrent workloads to reuse warm runtimes.
2. **Use `Runtime.Snapshot` + `Runtime.Restore` (or `WithSnapshotReset()`)** when you need strict per-request isolation with preloaded JS libraries (~31 µs per reset, ~117× faster than re-evaluating a 125 KB bundle).
3. **Pre-compile scripts to a reusable `*Program`** with `qngg.Compile` / `rt.Run` for frequently executed code.
4. **Use `ProxyValue`** for large structs or shared Go state to avoid copying across the boundary.
5. **Set `qngg.WithCacheDir(dir)`** so the compiled QuickJS WebAssembly module is reused across process restarts.
6. **Keep default interruption** (zero compute overhead via QuickJS's interrupt handler) unless deadlines must hold even inside long-running C built-ins, as for untrusted code: then use Wasmtime epoch interruption (`qngg.WithInterruption(qngg.InterruptStrict)`).
7. **Accelerate hot JS with the 2-tier [`aot` package](#aot-compilation)**: use `aot.EvalBaseline` (with `CacheDir` for **21×** faster warm loads) or `aot.EnableTierUp` (zero compile cost for cold scripts) for general dynamic JS, and `aot.Load` with `BindConfig{SharedMemory: true, TrustedBindings: true}` (26–28 ns/call, zero-copy `Float64Array`) or direct Go `Func.CallFloat64` calls for numeric/`Float64Array` hotspots (15×–71× faster).

## Contents

- [Core Concepts](#core-concepts) — [Values and Memory](#values-and-memory), [Errors](#errors), [Timeouts and Cancellation](#timeouts-and-cancellation)
- [Go-JS Interoperability](#go-js-interoperability) — [Go Functions](#go-functions), [Calling JavaScript from Go](#calling-javascript-from-go), [Type Conversions](#type-conversions), [ProxyValue](#proxyvalue)
- [Async and Concurrency](#async-and-concurrency) — [Async Operations](#async-operations), [Runtime Pool](#runtime-pool)
- [Modules, TypeScript, and Filesystems](#modules-typescript-and-filesystems) — [ES Modules](#es-modules), [Module Registry (CJS + ESM)](#module-registry-cjs--esm), [TypeScript](#typescript), [Virtual Filesystems](#virtual-filesystems)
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
s := rt.Scope()
defer s.Close() // automatically frees user, name, and tags on return

user := rt.NewObject()
name := rt.NewString("Alice")

if err := user.Set("name", name); err != nil {
	return err
}

tags, err := rt.Eval(ctx, `["admin", "editor"]`)
if err != nil {
	return err
}

if err := user.Set("tags", tags); err != nil {
	return err
}

if err := user.Set("age", 30); err != nil { // Go values are converted
	return err
}

keys, err := user.Keys()       // [name tags age]
out, err := json.Marshal(user) // {"name":"Alice","tags":["admin","editor"],"age":30}
```

Use `rt.Scope()` (with `defer s.Close()` and `s.Keep(v)` to promote values out) or `rt.WithScope` / `rt.WithScopeAs[T]` to free intermediate `*Value` handles automatically without per-value `defer v.Free()`. For one-shot conversions without touching `*Value` at all, use `rt.EvalAs[T]`, `rt.EvalFileAs[T]`, `rt.RunAs[T]`, `rt.GetAs[T]`, `v.GetAs[T]`, `v.IndexAs[T]`, `v.CallAs[T]`, or `v.InvokeAs[T]`. Use `Value.Type()`, `Is*` predicates (`IsRegExp`, `IsProxyValue`, `IsNullOrUndefined`, ...), `Equals`/`StrictEquals`, `InstanceOf`, `Prototype`/`SetPrototype`, `DefineProperty`, `ForOf`, and `Export()` to inspect and manipulate JS values directly. Call `rt.GC()` to run QuickJS garbage collection and `rt.MemoryUsage()` to inspect QuickJS heap statistics.

#### Finding Leaks

Values that are never freed remain in the QuickJS heap until the runtime is closed. Enable leak checking to pinpoint where unfreed values were allocated: `UnfreedValues()` lists live values, and `Close()` returns a `*LeakError` (matching `ErrLeakedValues`).

```go
rt, _ := qngg.New(qngg.WithLeakCheck())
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

Thrown JavaScript exceptions are returned as `*qngg.Error` with `Name`, `Message`, `Stack`, `Cause` (with `Unwrap()`, preserving original Go errors across Go → JS → Go for `errors.Is`/`errors.As`), and `Value` (for thrown non-Error values or custom own enumerable properties on Error objects). Evaluating to an `Error` object without throwing it is not a Go error.

```go
_, err := rt.Eval(ctx, `JSON.parse("{")`, qngg.WithFilename("main.js"))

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

_, err := rt.Eval(ctx, `for (;;) {}`, qngg.WithFilename("untrusted.js"))
fmt.Println(errors.Is(err, qngg.ErrInterrupted))      // true
fmt.Println(errors.Is(err, context.DeadlineExceeded)) // true
```

> [!WARNING]
> After interruption, the runtime's state is undefined. All subsequent calls on it fail until it is closed or reset from a snapshot with `Runtime.Restore`, which recovers it. `Pool` discards interrupted runtimes automatically, or with `WithSnapshotReset()` restores them for reuse.

By default, interruption uses QuickJS's built-in interrupt handler (with zero compute overhead), which stops JavaScript loops, recursion, catastrophic RegExp backtracking, timers, and async Go calls. It cannot stop a built-in function midway, so a call returns late by the rest of the built-in running at the deadline: seconds for `indexOf` or `JSON.stringify` on a string of hundreds of megabytes, or for `indexOf` of a long pattern in a string of a few hundred kilobytes. `WithMemoryLimit` bounds the first case but not the second. Pass `qngg.WithInterruption(qngg.InterruptStrict)` to use Wasmtime epoch interruption instead (adds ~20–30% compute overhead, but also interrupts long-running native C built-ins, within a millisecond); use it when a deadline must hold for untrusted code. Pass `qngg.WithInterruption(qngg.InterruptDisabled)` to check contexts only before a call starts.

> [!NOTE]
> Exceeding `WithMemoryLimit` throws `InternalError: out of memory`, which QuickJS-NG does not let `try`/`catch` catch: the call fails with a `*qngg.Error` named `InternalError`, and the runtime stays usable.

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

result, err := rt.EvalAs[string](ctx, `lookup(String(add(40, 2)))`)
// result == "user:42"
```

Call conversion rules:
- **Parameters**: arguments are converted using the same rules as `Value.As`. Missing arguments become zero values, extra arguments are ignored, and variadic parameters collect the rest. Incompatible arguments (such as `"x"` for an `int`) throw an error in JavaScript.
- **Context**: a leading `context.Context` parameter receives the context of the active call.
- **Returns**: a trailing non-nil `error` is thrown in JavaScript (and preserved in `Error.Cause` for `errors.Is`/`errors.As`). A single non-error result is returned directly; multiple results are returned as an array.

For direct access to `*qngg.Value` arguments or throwing specific JS error types (`NewTypeError`, `NewRangeError`, `NewReferenceError`, `NewSyntaxError`), register a `qngg.Function` with `SetFunc`:

```go
err := rt.SetFunc("describe", func(call *qngg.FunctionCall) (*qngg.Value, error) {
	if len(call.Args()) == 0 {
		return nil, qngg.NewTypeError("describe needs an argument")
	}
	return call.Runtime().NewString(call.Arg(0).Type()), nil
})
// describe([1, 2]) === "Array"; describe() throws a TypeError
```

### Calling JavaScript from Go

Invoke methods directly with `Invoke` (or `Call` for standalone functions), or wrap a JS function as a typed Go function with `As`:

```go
calc, err := rt.Eval(ctx, `({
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

post, err := rt.EvalAs[Post](ctx, `({
	id: 10,
	title: "Hello from " + user.name,
	author: user,
	created: new Date("2026-01-02T03:04:05Z"),
})`)
// post.Author.Name == "Alice", post.Created.Year() == 2026
```

To customize struct field and method names (for example camelCase methods via `qngg.TagFieldNameMapper("json", true)` or `qngg.UncapFieldNameMapper()`), pass `qngg.WithFieldNameMapper(...)` to `qngg.New`. To back a JavaScript object with dynamic Go traps (`get`/`set`/`has`/`delete`/`ownKeys`), implement `qngg.DynamicObject` and call `rt.NewDynamicObject(d)`.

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

result, err := rt.EvalAs[int32](ctx, `bump(counter); bump(counter)`)
// result == 2, counter.hits == 2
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

result, err := rt.EvalAs[string](ctx, `
	const [a, b] = await Promise.all([fetchUser(1), fetchUser(2)]); // runs in parallel
	a.name + " & " + b.name;
`, qngg.WithTopLevelAwait())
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
fn, _ := rt.Eval(ctx, `async (x) => x * 2`)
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
pool, err := qngg.NewPool(8,
	qngg.WithSetup(func(rt *qngg.Runtime) error {
		// Runs once for each newly created runtime.
		v, err := rt.Eval(context.Background(), `globalThis.greet = (name) => "Hello, " + name + "!"`)
		if err != nil {
			return err
		}
		v.Free()
		return nil
	}),
	qngg.WithMaxActive(8),
)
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

Register in-memory modules with `LoadModule` and evaluate module code with `qngg.WithModule()`:

```go
err := rt.LoadModule(ctx, "math.js", `
	export const PI = 3.14159;
	export default function square(x) { return x * x; }
`)
if err != nil {
	return err
}

result, err := rt.EvalAs[float64](ctx, `
	import square, { PI } from "math.js";
	export default square(2) * PI;
`, qngg.WithModule())
// result == 12.56636
```

`EvalFile` and `LoadModuleFile` load files from `WithDir` or `WithFS`. Relative imports resolve against the importing module's path (set with `WithFilename` for in-memory code).

For dynamic or in-memory module resolution without a virtual filesystem, pass `qngg.WithModuleLoader` (returning `fs.ErrNotExist` falls back to `WithFS`/`WithDir`; loaded source is still passed through `WithTransform`):

```go
rt, err := qngg.New(qngg.WithModuleLoader(func(ctx context.Context, name string) (string, error) {
	if name == "virtual:config" {
		return `export const env = "prod";`, nil
	}
	return "", fs.ErrNotExist
}))
```

### Module Registry (CJS + ESM)

For Goja-style reusable module resolution across multiple runtimes or a `Pool`, import the zero-dependency `github.com/ironpark/qngg/registry` package. Configure a `*registry.Registry` once with `WithFS` (`embed.FS`, `os.DirFS`, `fstest.MapFS`), `WithLoader`, `WithGlobalFolders`, `WithTransformer` (such as `typescript.Transform`), and native Go modules via `RegisterNativeModule` — then call `reg.Enable(rt)` on any runtime to enable **both** CommonJS `require()` (`require.cache`, `require.resolve`, circular dependencies, JSON, `package.json` `exports`/`main`) and native QuickJS ES Modules (`import`, dynamic `import()`, and `with { type: "json" }`) sharing the same module graph:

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

// Native Go modules and JS/TS/JSON files work seamlessly from both require() and import:
ns, err := ms.Import(ctx, "./app.ts") // import { version } from "env"; ...
defer ns.Free()
```

All per-runtime module caches live inside the JavaScript heap (zero leaked `*qngg.Value` handles). For `Runtime.Snapshot` + `Runtime.Restore`, call `ms.Detach()` before snapshotting preloaded pure-JS modules and `reg.Enable(restored)` afterward to re-bind host callbacks.

### TypeScript

Import the optional `github.com/ironpark/qngg/typescript` package and pass `qngg.WithTransform(typescript.Transform)` to compile `.ts` and `.mts` sources automatically — whether passed to `Eval`, loaded via `EvalFile`/`LoadModuleFile`, or imported from other modules. Imports follow TypeScript's resolution rules, so both `"./util"` and `"./util.js"` resolve `./util.ts`.

```go
import "github.com/ironpark/qngg/typescript"

rt, err := qngg.New(
	qngg.WithDir("./scripts"),
	qngg.WithTransform(typescript.Transform),
)
if err != nil {
	return err
}
defer rt.Close()

// main.ts: import { area, type Shape } from "./shapes.js"; ...
result, err := rt.EvalFile(ctx, "main.ts", qngg.WithModule())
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
rt, err := qngg.New(qngg.WithWritableFS(qngg.AdaptFS(fsys)))
if err != nil {
	return err
}
defer rt.Close()

result, err := rt.EvalAs[string](ctx, `
	const file = std.open("/output.txt", "w");
	file.puts(std.loadFile("/input.txt").toUpperCase());
	file.close();
	std.loadFile("/output.txt");
`)
// result == "HELLO"; /output.txt is also visible to Go through fsys.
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

Compile scripts once (even without creating a `Runtime`) into a reusable, concurrency-safe `*qngg.Program` and execute it in any runtime, skipping parsing:

```go
prog, err := qngg.Compile(`
	function fib(n) { return n < 2 ? n : fib(n - 1) + fib(n - 2); }
	fib(20);
`, qngg.WithFilename("fib.js"))
if err != nil {
	return err
}

result, err := rt.RunAs[int32](ctx, prog)
// result == 6765
```

Pass `qngg.WithModule()` to `Compile` for ES modules (`Run` reads from the bytecode whether it is a module or uses top-level await), register module programs with `LoadModuleProgram`, or serialize/restore bytecode bytes with `prog.Bytes()` and `qngg.ProgramFromBytes`.

### Runtime Snapshots

When each request needs a fresh, isolated runtime with a preloaded JavaScript library or module graph, capture an in-memory `Snapshot` once and restore it into new runtimes without re-parsing or re-running initialization code:

```go
// Initialize your JS bundle once and take an immutable snapshot.
base, err := qngg.New()
if err != nil {
	return err
}

v, err := base.Eval(ctx, `
	globalThis.count = 0;
	globalThis.greet = (name) => {
		globalThis.count++;
		return prefix() + " " + name + " (#" + globalThis.count + ")";
	};
`, qngg.WithFilename("bundle.js"))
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
rt, err := snap.New(qngg.WithMemoryLimit(16 << 20))
if err != nil {
	return err
}
defer rt.Close()

if err := rt.Set("prefix", func() string { return "[TenantA]" }); err != nil {
	return err
}

msg, err := rt.EvalAs[string](ctx, `greet("Alice")`)
// msg == "[TenantA] Alice (#1)"
```

`Snapshot` also plugs directly into `qngg.WithSnapshot(snap)` for `qngg.New` and `qngg.NewPool`, and `Runtime.Restore(snap)` resets an existing runtime in place without recreating the Wasmtime store. Pass `qngg.WithSnapshotReset()` to `NewPool` to reset reused workers automatically before every `Do` call:

```go
pool, err := qngg.NewPool(8,
	qngg.WithRuntimeOptions(qngg.WithSnapshot(snap)),
	qngg.WithSetup(func(rt *qngg.Runtime) error {
		return rt.Set("prefix", func() string { return "[Worker]" })
	}),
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

- **Tier 1 / 1.5 — General-Purpose Baseline + Loop Versioning + Async Batched Speculation + RegExp JIT (`EvalBaseline`, `EvalBaselineFile`, `EvalBaselineBytecode`, `EnableTierUp`, `EnableRegExpJIT`)**: compiles arbitrary dynamic JS (objects, arrays, TypedArrays, closures, classes, `try`/`catch`, `RegExp`) into Core Wasm sharing `qjs.wasm`'s linear memory and `__indirect_function_table` (~1.2 ns dispatch, hoisted loop-invariant `fast_array`/TypedArray/shape guards & speculative `i32`/`f64` loop unboxing, 4-way polymorphic Shape/Global IC, background Cranelift batched Tier 1.5 speculation with intra-batch direct `call`, 2–4-way polymorphic small-method & fixed-shape constructor inlining, and SIMD128-accelerated RegExp JIT). Use `EnableTierUp` so cold scripts stay on the interpreter and hot functions auto-compile once they cross `Threshold` calls, and set `CacheDir` or `Cache` to reuse compiled native code across restarts (**21×** faster warm load+eval on Octane `richards.js`).
- **Tier 2 — Unboxed Numeric & Wasm SIMD128 TypedArrays (`Compile`, `Load`, `Bind`, `Instance`)**: compiles numeric and TypedArray kernels to unboxed `f64`/`i32` Wasm with automatic `v128` SIMD128 vectorization (`f64x2`, `f32x4`, `i32x4`, `i16x8`, `i8x16`) and bit-identical 0-ULP QuickJS semantics (**15×–71×** faster on scalar compute; **5×–79×** additional SIMD speedup on TypedArray loops). Enable `BindConfig{SharedMemory: true, TrustedBindings: true}` to dispatch directly through `qjs.wasm`'s shared linear memory (~26–28 ns/call, zero-copy `Float64Array`, zero Go proxies — compatible with `Runtime.Snapshot`).

```go
// Tier 1a: Eager Baseline + Shape IC for any dynamic JS script (with on-disk native cache).
val, baseBind, err := aot.EvalBaseline(ctx, rt, dynamicSrc, aot.BaselineConfig{
	Filename: "app.js",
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

out, err := rt.EvalAs[string](ctx, `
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

See [pkg.go.dev](https://pkg.go.dev/github.com/ironpark/qngg) for complete generated API documentation covering `Runtime`, `Scope`, `Value`, `Program`, `Function`, `Error`, `Pool`, `Snapshot`, and the optional `registry`, `aot`, and `typescript` subpackages.

| Option | Purpose |
| --- | --- |
| `WithDir(dir)` / `WithWritableDir(dir)` | Mount a host directory as `"/"` (read-only or writable; mutually exclusive with `WithFS`) |
| `WithFS(fsys)` / `WithWritableFS(fsys)` | Mount a virtual `qngg.FS` as `"/"` (use `AdaptFS` for `afero.Fs`) |
| `WithTransform(fn)` | Rewrite source before compilation (e.g. `typescript.Transform`) |
| `WithModuleLoader(fn)` | Custom ES module resolver (falls back to `WithFS`/`WithDir` on `fs.ErrNotExist`) |
| `WithStdout(w)` / `WithStderr(w)` | Route `console` and `std.out`/`std.err` output (default: discarded) |
| `WithConsoleHandler(fn)` | Structured JS `console.{log,info,warn,error,debug}` callback |
| `WithTimeSource(fn)` / `WithRandSource(fn)` | Deterministic `Date.now()`/`new Date()` and `Math.random()` hooks |
| `WithFieldNameMapper(m)` | Customize Go struct field & method names (`TagFieldNameMapper`, `UncapFieldNameMapper`) |
| `WithMemoryLimit(n)` / `WithGCThreshold(n)` / `WithMaxStackSize(n)` | QuickJS heap, GC, and call stack limits in bytes |
| `WithInterruption(mode)` | `InterruptDefault`, `InterruptStrict` (Wasmtime epochs), or `InterruptDisabled` |
| `WithCacheDir(dir)` / `WithDisableBuildCache()` | On-disk / in-memory compiled QuickJS Wasm module cache control |
| `WithSnapshot(snap)` | Restore initialized JS state from a `Runtime.Snapshot` |
| `WithLeakCheck()` | Record `*Value` allocation sites and report leaks on `Close()` |
| `WithMaxAOTTableSlots(n)` | Cap dynamic `__indirect_function_table` slots for shared-memory AOT (default 16,384) |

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
