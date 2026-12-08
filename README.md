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

> Coming from `fastschema/qjs`? See [About This Fork](#about-this-fork) and the [migration guide](docs/migration.md).

## Features

- **ES2023 JavaScript** via QuickJS-NG, including ES modules, `async`/`await`, and top-level `await`.
- **Optional TypeScript**: the `typescript` package compiles `.ts`/`.mts` files and imports using the Go port of TypeScript 7.
- **Sandboxed by default**: each runtime runs in its own WebAssembly instance with no filesystem, no environment variables, no network access, and discarded output unless explicitly granted.
- **Interruptible execution**: cancel a `context.Context` or set a deadline to stop runaway scripts — even infinite loops like `for (;;) {}`.
- **Go–JS interoperability**: convert structs, maps, slices, functions, and channels across the boundary, or pass Go values by reference with `ProxyValue`.
- **No cgo**: Wasmtime is loaded at runtime through [purego](https://github.com/ebitengine/purego) via [wasmtime-pure-go](https://github.com/ironpark/wasmtime-pure-go), so builds work with `CGO_ENABLED=0` and cross-compile without a C toolchain.
- **Fast startup & snapshots**: a new runtime starts in well under a millisecond, `Snapshot.New` clones preloaded JavaScript heaps into isolated runtimes in ~0.22 ms, and `Runtime.Restore` resets an existing runtime in place in **~32 µs** (~31,000 isolated resets/sec).
- **Pure-Go AOT compilation (`aot` package)**: compiles numeric and `Float64Array` JavaScript functions from QuickJS-NG bytecode into Core WebAssembly, which Wasmtime Cranelift runs as native code with results bit-identical to QuickJS (**14×–72× faster** on the bundled compute benchmarks, no external toolchain). Call compiled functions from Go or bind them into a runtime transparently; unsupported functions stay on QuickJS.

QNGG fits plugin systems, user-defined rules and formulas, templating, and running untrusted code.

## Quick Start

Requires **Go 1.27** or later. The Wasmtime shared library is embedded, so nothing else needs to be installed (see [Wasmtime Native Library](#wasmtime-native-library)).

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

## Contents

- [Core Concepts](#core-concepts) — [Values and Memory](#values-and-memory), [Errors](#errors), [Timeouts and Cancellation](#timeouts-and-cancellation)
- [Go-JS Interoperability](#go-js-interoperability) — [Go Functions](#go-functions), [Calling JavaScript from Go](#calling-javascript-from-go), [Type Conversions](#type-conversions), [ProxyValue](#proxyvalue)
- [Async and Concurrency](#async-and-concurrency) — [Async Operations](#async-operations), [Runtime Pool](#runtime-pool)
- [Modules, TypeScript, and Filesystems](#modules-typescript-and-filesystems) — [ES Modules](#es-modules), [TypeScript](#typescript), [Virtual Filesystems](#virtual-filesystems), [Bytecode Compilation](#bytecode-compilation), [Runtime Snapshots](#runtime-snapshots), [AOT Compilation](#aot-compilation)
- [API Reference](#api-reference) — [Core Types](#core-types), [Key Methods](#key-methods), [Configuration](#configuration)
- [Performance](#performance) — [Compared with goja and v8go](#compared-with-goja-and-v8go), [Optimization Tips](#optimization-tips)
- [Architecture and Security](#architecture-and-security) — [Architecture](#architecture), [Security](#security), [Wasmtime Native Library](#wasmtime-native-library), [Verifying the Binaries](#verifying-the-binaries)
- [About This Fork](#about-this-fork)
- [Building from Source](#building-from-source)
- [License](#license) & [Acknowledgments](#acknowledgments)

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
- **Performance**: for a 125 KB bundle defining 2,000 functions (Apple M5 Ultra), fresh `New` + `Eval` takes ~3.8 ms and `EvalBytecode` takes ~0.95 ms, whereas `snap.New` takes **~0.22 ms** (~17× faster) and in-place `rt.Restore(snap)` / `Pool` with `WithSnapshotReset()` takes **~32 µs** (~119× faster than fresh `Eval`, ~30× faster than bytecode).

### AOT Compilation

For CPU-bound JavaScript functions such as math kernels, pricing formulas, scoring rules, and signal or array processing, the `github.com/ironpark/qngg/aot` package compiles the supported subset of functions from QuickJS-NG bytecode into Core WebAssembly in pure Go. Wasmtime's Cranelift compiler then turns that into native code, with no external toolchain (`CGO_ENABLED=0` compatible). Every function outside the subset is reported and stays on QuickJS. You can call compiled functions directly from Go, or bind them into a `Runtime` so that JavaScript calls them transparently.

The examples below use this script:

```go
const src = `
function factorial(n) { return n <= 1 ? 1 : n * factorial(n - 1); }
function normalize(a) {
	let sum = 0;
	for (let i = 0; i < a.length; i++) sum += a[i];
	for (let i = 0; i < a.length; i++) a[i] /= sum;
	return sum;
}
function label(n) { return "n = " + n; } // strings are not compiled: stays on QuickJS
`
```

#### Calling Compiled Functions from Go

```go
// rt only compiles src to bytecode here; nothing is evaluated.
mod, err := aot.Compile(rt, "kernels.js", src, aot.Config{})
if err != nil {
	return err
}
defer mod.Close()

inst, err := mod.Instantiate() // cheap: create one per goroutine
if err != nil {
	return err
}
defer inst.Close()

factorial, err := inst.Func("factorial") // resolve once, call many times
if err != nil {
	return err
}
f10, err := factorial.CallFloat64(ctx, 10) // 3628800, without allocating

w := []float64{1, 2, 5}
res, err := inst.Call(ctx, "normalize", aot.Float64s(w))
if err != nil {
	return err
}
sum, _ := res.Float64() // 8; w is now [0.125 0.25 0.625]

_, err = inst.Func("label") // errors.Is(err, aot.ErrNotCompiled)
```

- **Arguments and results**: `Func.Call` takes one `Arg` per formal parameter: `aot.Num(x)` for a number, `aot.Float64s(slice)` for a `Float64Array`. It returns a `Result` (`Float64()`, `Bool()`, `IsUndefined()`, `Kind()`). A wrong count or kind fails with `ErrSignatureMismatch`. `aot.CompileBytecode` compiles bytecode from `Runtime.Compile` without a runtime.
- **Allocation-free calls**: `CallFloat64` and `CallBool` take `float64` arguments directly. They do not allocate when `ctx` can never be canceled (as with `context.Background()`) or when the module was compiled with `aot.Config{DisableInterruption: true}`. With `InstanceConfig.TrimAboveBytes` set, a function that uses linear memory costs one small allocation per call.
- **Slices**: slices are copied into the instance's memory. Slices that overlap alias inside the call exactly as they do in Go. Results are written back only for parameters the function may mutate, and only when the call succeeds.

#### Accelerating JavaScript Transparently

`aot.Load` compiles a script, evaluates it once, and binds the compiled functions into the runtime:

```go
mod, binding, err := aot.Load(ctx, rt, "kernels.js", src, aot.Config{})
if err != nil {
	return err // nothing is bound, but the script may have run
}
defer mod.Close()
defer binding.Close() // puts the original functions back

// JavaScript keeps calling the functions by name.
out, err := rt.EvalAs[string](ctx, "main.js", `
	const w = new Float64Array([1, 2, 5]);
	[normalize(w), w.join(" "), factorial(10), label(3), normalize([1, 3])].join(", ")
`)
// out == "8, 0.125 0.25 0.625, 3628800, n = 3, 4"

st := binding.Stats() // {NativeCalls:2 GuardDeclines:1 DeoptBailouts:0}: the plain array went to QuickJS
```

Every compiled script-level function declaration is replaced by a guard wrapper. A call whose arguments have the compiled types (numbers and `Float64Array`s) runs native code. Anything else goes to the original function: a string, a plain array, a missing argument, `new`, or a dependency such as `Math.sqrt` that was replaced in the meantime. Resource limits aside (see Semantics below), JavaScript therefore sees what QuickJS would compute. `Binding.Stats()` counts the calls on each path (`NativeCalls`, `GuardDeclines`, `DeoptBailouts`), and `Binding.Close()` restores the original functions.

Prefer `Load`: it captures `Math`, `Number`, and the TypedArray constructors *before* the script runs. If the script itself replaces a builtin that compiled functions depend on, those functions are either left to QuickJS at compile time, or `Load` binds nothing and returns a `*BindError`; either way, they keep running on QuickJS. If you evaluate the script yourself, call `Module.Bind` afterwards. `Bind` takes the builtins as it finds them at that point:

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

A runtime holds one `Binding` at a time; a second `Bind` or `Load` fails with `ErrAlreadyBound`, and `Load` checks this before running the script. One `Module` serves any number of runtimes, so a `Pool` binds it in its setup function:

```go
// base has evaluated src. Snapshot it before any Bind: a bound runtime
// holds Go functions and cannot be snapshotted.
snap, err := base.Snapshot()
if err != nil {
	return err
}

pool, err := qngg.NewPool(8, qngg.Config{Snapshot: snap}, func(rt *qngg.Runtime) error {
	_, err := mod.Bind(rt) // one Binding per runtime, all sharing mod
	return err
}, qngg.WithSnapshotReset()) // with resets, setup (and so Bind) runs again before every Do
if err != nil {
	return err
}
defer pool.Close()
```

A `Binding` dropped without `Close`, like the ones created in this setup function, is released by the garbage collector once its runtime no longer references its wrappers.

**When binding pays off**: calling a trivial bound function from JavaScript costs about 520 ns, against about 29 ns for the same function on plain QuickJS (median per call, `BenchmarkBindCallOverhead`). That floor is the QuickJS↔Go host boundary: a no-op `qngg.Function` already costs about 293 ns, while calling the compiled function directly from Go takes about 82 ns. Bind functions that do more than roughly 0.5–1 µs of work per call, such as loops and array kernels, not one-line helpers. `BindConfig{TrustedBindings: true}` skips the per-call checks that the bound functions, `Math`, `Number`, and the TypedArray builtins are still the originals (about 280 ns for `Math` plus one method). It is your promise that JavaScript never replaces them while the binding is open. The arguments are always checked.

Limits of transparency:
- **Function identity**: the installed wrapper is a different function object. `name`, `length`, the `prototype` object, `new`, `instanceof`, and `this` behave as before, but `toString()` and any other own properties differ.
- **What is installed**: only script-level function declarations are installed. A global `const f = function/arrow` is compiled and runs natively when other compiled functions call it, but it is not installed, because a global lexical binding cannot be replaced.
- **ES modules**: modules cannot be bound (`ErrESModuleBind`). Compile them with `aot.Config{AsModule: true}` and call their exports from Go.
- **Interruption**: a bound call whose context is done hands control back to QuickJS's own interrupt handling.

#### What Gets Compiled

- **Functions**: script-level function declarations, global `const f = function/arrow` bindings, and ES module functions (`aot.Config{AsModule: true}`). Module functions are named by their export names; the others are compiled as internal callees.
- **Types**: parameters are numbers or `Float64Array`s (`[]float64` from Go), and unused parameters accept anything. The result is a number, a boolean, or `undefined`, with one kind per function.
- **Operations**: `number` arithmetic including `%` and `**`, bitwise and shift operators, comparisons, `let`/`const`/`var` locals, `if`/`switch`/loops, recursion and mutual recursion, tail calls (in constant stack), and calls between compiled functions.
- **Builtins**: `Math` methods `abs`, `ceil`, `floor`, `round`, `trunc`, `sign`, `sqrt`, `fround`, `imul`, `clz32`, `min`/`max` (any arity), `sin`, `cos`, `tan`, `asin`, `acos`, `atan`, `atan2`, `exp`, `log`, `log2`, `log10`, `cbrt`, `pow`, and two-argument `hypot`. Also the `Math` and `Number` constants, `Number.isNaN`/`isFinite`, and global `const`s with constant numeric values.
- **Arrays**: elements and `length` of `Float64Array` parameters, plus local typed arrays created with `new T(length)` for `Int8`, `Uint8`, `Uint8Clamped`, `Int16`, `Uint16`, `Int32`, `Uint32`, `Float32`, and `Float64` arrays.
- **Not compiled**: strings, objects and plain arrays, `this` and `arguments`, closures and nested functions, `try`/`catch` and `throw`, `async` functions and generators, default/rest/destructuring parameters, reassignable globals (`let`/`var`), and every function in a file that uses `eval` or `with`. A function that calls one of these is not compiled either.

`mod.Functions()` lists the compiled functions (`FuncInfo`: name, parameter kinds and whether each array parameter is `Mutated`, return kind). `mod.Lookup(name)` returns one of them. `mod.Skipped()` lists every function left to QuickJS with a `SkipCode`, the bytecode offset, and a human-readable detail:

```go
info, ok := mod.Lookup("normalize")
// ok, info.Params[0].Kind == aot.ParamFloat64Array, info.Params[0].Mutated, info.ReturnKind == aot.KindNumber

for _, s := range mod.Skipped() {
	fmt.Println(s.Name, s.Code, s.Detail) // label unsupported opcode ...
}
```

| `SkipCode` | The function... |
| --- | --- |
| `SkipUnsupportedOpcode` | uses something outside the subset (strings, objects, `this`, closures, `try`, ...); `Detail` and `PC` say what and where. |
| `SkipNotNormalFunc` | is `async`, a generator, or a derived class constructor. |
| `SkipNonSimpleParams` | has default, rest, or destructuring parameters. |
| `SkipClosureCapture` | captures a variable of an enclosing scope. |
| `SkipDynamicBinding` | reads a global that is not statically known (a `let`/`var`, a reassigned or conditionally initialized binding, or a global such as `Error`), is declared more than once, or is in a file that uses `eval`/`with`. |
| `SkipTypeConflict` | needs two types for one variable or argument (for example, a `var` used before it is assigned a number). |
| `SkipMixedReturn` | returns different kinds of values on different paths (for example, a number or `undefined`). |
| `SkipCalleeSkipped` | calls a function that is not compiled. |
| `SkipIrreducibleCFG` | has irreducible control flow. |
| `SkipTranscendentalStrict` | uses a transcendental `Math` function under `Config.StrictTranscendentals`. |
| `SkipTooLarge` | exceeds an engine limit on the parameters or locals of one function. |

#### Semantics

- **Exact results**: compiled code computes what QuickJS computes, bit for bit. This covers `NaN`, infinities, `-0`, `%`, `**`, integer conversions, `Math.round`, and typed-array stores. It also covers the transcendental functions (`Math.sin`, `exp`, `pow`, ...), which run the very libm code QuickJS-NG runs: the wasi-libc of `qjs.wasm`, compiled to a small WebAssembly module that compiled code calls directly, at a few nanoseconds per call. `Config.StrictTranscendentals` leaves every function that uses a transcendental to QuickJS (`SkipTranscendentalStrict`); results are identical either way.
- **Exceptions and `undefined`**: compiled code stops where QuickJS would throw. Examples are `new Float64Array(-1)` (`RangeError`) and reading a `let` before its declaration (`ReferenceError`). It also stops where an out-of-bounds read would produce an observable `undefined`, and on a `NaN` index. A direct call then fails with a `*TrapError` whose `Kind` is `TrapRangeError`, `TrapUninitialized`, or `TrapOutOfBounds`. A bound call is run again from the start by QuickJS (counted in `DeoptBailouts`), so JavaScript sees exactly what QuickJS does: its own exception, the `undefined`, or the property a `NaN` index creates. Out-of-bounds reads used as numbers give `NaN`, and out-of-bounds or fractional-index writes are ignored, as in JavaScript.
- **Array write-back**: arrays are written back all-or-nothing, and only for parameters the function may mutate (`ParamInfo.Mutated`). A call that traps, fails, or is interrupted writes nothing, which is what makes the transparent re-run safe. Views that share memory (overlapping Go slices, or `Float64Array`s over one buffer) alias inside the call exactly as outside.
- **Resource limits**: compiled code runs under its own stack (`Config.MaxWasmStackBytes`) and memory (`InstanceConfig.MaxMemoryBytes`) limits rather than QuickJS's, and it runs tail calls in constant stack. A call can therefore complete in compiled code where QuickJS would run out of stack or memory, or the reverse. Over its limits, a direct call fails with `TrapStackOverflow` or `TrapMemoryLimit`, and a bound call is run again by QuickJS under the runtime's limits.

#### Resources, Interruption, and Concurrency

- **Memory**: each `Instance` owns a linear memory that holds the array arguments and everything the call allocates. `InstanceConfig.MaxMemoryBytes` limits it: the default is `aot.DefaultMaxMemoryBytes` (64 MiB), the maximum `aot.MaxAllowedMemoryBytes` (2 GiB), and the minimum 64 KiB. With `InstanceConfig.TrimAboveBytes`, a call that leaves the memory larger than that recreates the instance before the next call; `Func` handles stay valid. For a binding, pass both through `aot.BindConfig{Instance: aot.InstanceConfig{...}}`.
- **Stack**: `Config.MaxWasmStackBytes` limits the stack of compiled code. Zero keeps Wasmtime's default.
- **Interruption**: compiled code checks the call's `context.Context` at loop headers and function entries, using Wasmtime epoch interruption. A call whose context ends while it runs fails with an error that matches `qngg.ErrInterrupted` and wraps the context's cause. A call whose context is already done does not start, and its error wraps the cause. `aot.Config{DisableInterruption: true}` compiles without these checks for peak throughput; contexts are then only checked before and after a call. An `Instance` remains usable after an interruption or a trap.
- **Concurrency**: a `Module` is immutable and safe for concurrent use, so any number of goroutines can instantiate or bind it. An `Instance` runs one call at a time (a concurrent call fails with `ErrConcurrentUse`), so create one per goroutine; instances are cheap and share the native code. A `Binding` belongs to its runtime and must only be used from the goroutine that uses that runtime.
- **Untrusted bytecode**: `CompileBytecode` accepts QuickJS-NG bytecode from untrusted sources. It rejects malformed, corrupted, oversized, or wrong-version input with a `*BytecodeError` instead of panicking, and that input never makes the generated code unsafe. `Config.Limits` (`CompileLimits`) bounds decoding and compilation; zero fields select safe defaults (16 MiB of bytecode, 65,535 functions, 1,000,000 instructions, and so on).

| Error | Meaning |
| --- | --- |
| `*TrapError` | A compiled call stopped. `Kind` is one of `TrapRangeError`, `TrapUninitialized`, `TrapOutOfBounds`, `TrapMemoryLimit`, or `TrapStackOverflow`. |
| `*BytecodeError` | Bytecode was rejected at `Offset`. It unwraps to `ErrBytecodeMalformed`, `ErrBytecodeChecksum`, `ErrBytecodeVersion`, or `ErrBytecodeLimit`. |
| `*BindError` | `Bind` or `Load` refused, and nothing was bound. `Name` is the function, constant, or builtin that is not what the compiled code assumes. |
| `*InternalError` | A compiler invariant was violated. This is a bug; please report it. |
| `ErrNotCompiled`, `ErrSignatureMismatch` | There is no compiled function of that name, or the arguments or result type do not match the call. |
| `ErrConcurrentUse`, `ErrClosed` | The `Instance` is busy with another call, or the object was closed. |
| `ErrAlreadyBound`, `ErrESModuleBind` | The runtime already has a binding, or the module is an ES module, which cannot be bound. |

#### Native-Code Cache

`Config.Cache` stores the native code that Wasmtime generates, so that later processes skip Cranelift compilation:

```go
cache, err := aot.NewDirCache(filepath.Join(userCacheDir, "aot"), // created 0700 if missing
	aot.WithHMACKey(key), // at least 32 secret random bytes; required outside Unix
	aot.WithCacheErrorHandler(func(err error) { log.Print(err) }),
)
if err != nil {
	return err
}

mod, err := aot.Compile(rt, "kernels.js", src, aot.Config{Cache: cache})
// mod.CacheHit() reports whether the native code was loaded from the cache.
```

Native code loaded from a cache runs without the code itself being verified. A cache is therefore a trust boundary, like a directory of shared libraries: never use one that less trusted parties can write to unless every artifact is authenticated. `NewDirCache` checks the following:
- **Key and envelope**: each artifact is stored under a SHA-256 key over the Wasm binary, its ABI manifest, the Wasmtime version, the OS and architecture, and the engine settings. The file's envelope must carry that same key.
- **Ownership and permissions (Unix)**: the directory must be a real directory (not a symbolic link), owned by the effective user, and not writable by group or others. Each file is opened without following symbolic links and must be a regular file that meets the same rules. These checks run before every read and write.
- **HMAC**: with `WithHMACKey`, every artifact is authenticated with HMAC-SHA256, and an artifact without a valid tag is a miss. The key is required on platforms other than Unix, where ownership cannot be checked (`NewDirCache` fails without it). It is recommended wherever the directory may be shared or on network storage.
- **ABI check**: a deserialized module is used only if its imports and exports exactly match the expected layout.
- **Best effort**: cache problems never fail compilation. A rejected, corrupt, or unreadable artifact counts as a miss and is reported to the `WithCacheErrorHandler` function. `NewDirCache` itself fails only for invalid arguments, and an unusable directory makes every lookup miss, so check the error handler or `Module.CacheHit()`.

Custom caches implement the `aot.Cache` interface (`Get`/`Put`) under the same contract.

#### Benchmarks

AOT vs. the QuickJS interpreter (`go test -run '^$' -bench BenchmarkAOTVsInterpreter -benchtime 200ms -count 6 ./aot`, Apple M5 Ultra; median time per call):

| Workload | QuickJS | `aot` (interruptible) | `aot` (`DisableInterruption`) | Speedup |
| --- | --- | --- | --- | --- |
| `Factorial` (100,000 × recursive `factorial(10)`) | 24.8 ms | 1.41 ms | 0.95 ms | **18× – 26×** |
| `Sieve100k` (`Uint8Array` prime sieve) | 6.38 ms | 0.45 ms | 0.29 ms | **14× – 22×** |
| `Fib30` (recursive Fibonacci) | 85.4 ms | 3.84 ms | 3.82 ms | **22×** |
| `FloatMath100k` (`Math.sqrt`/`floor`/`abs` and `%` in a loop) | 7.76 ms | 0.23 ms | 0.11 ms | **34× – 72×** |
| `Trig100k` (`Math.sin`/`cos`/`pow`/`log` in a loop) | 11.0 ms | 4.11 ms | 3.71 ms | **2.7× – 3.0×** |

The interruption checks cost most in tight loops such as `FloatMath100k` and the sieve. In `Trig100k` most of the time is spent in the libm functions themselves, which run as compiled WebAssembly in both cases. Passing two 100,000-element slices to `dot(a, b)` (`DotProduct100k`, `Func.Call`, no interruption checks) takes 93.5 µs per call, copies included.

---

## API Reference

See [pkg.go.dev](https://pkg.go.dev/github.com/ironpark/qngg) for complete generated documentation.

### Core Types

| Type | Description |
| --- | --- |
| `Runtime` | QuickJS runtime and global context in its own Wasm instance. Not safe for concurrent use. |
| `Value` | JavaScript value handle. Free every owned value with `Free()`. |
| `Function` / `FunctionCall` | Go callback callable from JavaScript and its invocation context. |
| `Error` | JavaScript exception returned by calls or thrown from Go callbacks. |
| `Pool` | Concurrency-safe pool of runtimes. |
| `Snapshot` | Immutable, concurrency-safe capture of a runtime's initialized JS state for fast isolated restores. |
| `Config` | Configuration options passed to `qngg.New`, `qngg.NewPool`, and `Snapshot.New`. |

### Key Methods

```go
// Runtime
rt, err := qngg.New(qngg.Config{})             // Create a runtime
rt.Close()                                     // Free runtime and all remaining values
rt.Eval(ctx, name, src, opts...)               // Run a script (or module with AsModule)
rt.EvalAs[T](ctx, name, src, opts...)          // Eval, convert to T, and free the *Value
rt.EvalFile(ctx, path, opts...)                // Run a file from Config.FS or Config.CWD
rt.Compile(name, src, opts...)                 // Compile source to bytecode
rt.CompileFile(path, opts...)                  // Compile a file to bytecode
rt.EvalBytecode(ctx, bytecode, opts...)        // Execute compiled bytecode
rt.LoadModule(ctx, name, src)                  // Register a module for imports
rt.LoadModuleFile(ctx, path)                   // Register a module from Config.FS or Config.CWD
rt.LoadModuleBytecode(ctx, bytecode)           // Register a module from bytecode
rt.Set(name, goValue)                          // Convert and assign a global
rt.Get(name)                                   // Read a global
rt.SetFunc(name, fn), rt.SetAsyncFunc(name, fn)
rt.Set(name, qngg.Async(goFunc))               // Go function running on its own goroutine
rt.NewPromise()                                // Promise + thread-safe Resolver
rt.ToValue(goValue)                            // Convert Go value to JS *Value
rt.NewString(s), rt.NewObject(), rt.NewProxyValue(v), ...
rt.Global()                                    // Global object (owned by the runtime)
rt.GC(), rt.MemoryUsage()                      // Trigger QuickJS GC / inspect heap usage
rt.Snapshot()                                  // Capture initialized JS state as an immutable Snapshot
rt.UnfreedValues()                             // Live unfreed values (when LeakCheck is on)

// Value
v.Get(name), v.Set(name, val), v.Index(i), v.SetIndex(i, val) // val: *Value or Go value
v.Has(name), v.Delete(name), v.Keys(), v.Len()
v.Call(ctx, this, args...), v.Invoke(ctx, method, args...), v.New(ctx, args...)
v.CallAs[T](ctx, this, args...), v.InvokeAs[T](ctx, method, args...)
v.Await(ctx)                                   // Wait for a promise
v.As[T]()                                      // Convert JS value to Go type T
v.String(), v.Int32(), v.Float64(), v.Bool(), v.Time(), v.Bytes(), json.Marshal(v)
v.IsObject(), v.IsArray(), v.IsFunction(), v.Type(), ...
v.Clone()                                      // New owned reference to the same value
v.Free()                                       // Release the value

// Pool & Snapshot
pool, err := qngg.NewPool(size, config, setup, qngg.WithMaxActive(limit), qngg.WithSnapshotReset())
pool.Do(ctx, func(ctx context.Context, rt *qngg.Runtime) error { ... })
out, err := pool.DoAs[T](ctx, func(ctx context.Context, rt *qngg.Runtime) (T, error) { ... })
pool.Close()

snap, err := rt.Snapshot()                     // Capture initialized JS state
restored, err := snap.New(qngg.Config{})       // Restore into a fresh isolated Runtime
err = rt.Restore(snap)                         // Reset an existing Runtime in place (~32 µs)
snap.Size()                                    // Captured linear memory size in bytes
```

### Configuration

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
	StrictInterruption  bool      // Use Wasmtime epoch interruption (~20-30% overhead; also stops native C built-ins)
	CacheDir            string    // On-disk cache directory for the compiled QuickJS Wasm module
	DisableBuildCache   bool      // Recompile the QuickJS module for every runtime
	LeakCheck           bool      // Record value allocation sites and report leaks on Close
	Snapshot            *Snapshot // Restore initialized JS state from a Runtime.Snapshot
}
```

---

## Performance

### Compared with goja and v8go

The [benchmarks](benchmarks) module runs the same workloads across QNGG, [goja](https://github.com/dop251/goja), and [v8go](https://github.com/tommie/v8go) (the maintained fork). Medians of 8 runs on an Apple M5 Ultra (macOS):

| Workload | QNGG | goja | v8go |
| --- | --- | --- | --- |
| New runtime, run `1 + 1`, close | 0.18 ms | **0.002 ms** | 0.49 ms |
| Compute: 100,000 × recursive `factorial(10)` | 25 ms | 65 ms | **1.7 ms** |
| 10,000 calls from JavaScript into a Go function | **2.6 ms** typed, 2.7 ms as a `Function` | 2.7 ms | 12.9 ms |
| Go struct → JavaScript function → Go map | 5.6 µs | **4.1 µs** | 5.1 µs (through JSON) |

Trade-offs:
- **v8go**: JIT-compiled and by far the fastest for heavy JavaScript compute, but requires cgo and prebuilt V8 binaries per platform, with high Go↔V8 call overhead.
- **goja**: pure Go with near-zero startup and interop overhead, but interprets JavaScript ~2× slower than QNGG and allocates on the Go heap (no per-script memory limit).
- **QNGG**: runs JavaScript ~2× faster than goja without cgo, with per-runtime WebAssembly sandboxing, memory limits, filesystem isolation, and interruption. Crossing the Wasm boundary costs ~75 ns, so QNGG serializes entire objects and arrays in a single boundary call rather than per property.

**Cold start & disk caching**: the first runtime in a process compiles `qjs.wasm` to native code (~1.1 s on the machine above); subsequent runtimes reuse it in memory. Setting `Config.CacheDir` caches the compiled module on disk, reducing first-runtime startup in subsequent processes to ~0.6 ms.

To reproduce:

```bash
cd benchmarks && go test -bench . -count 8
# On macOS, add: CGO_CXXFLAGS=-nostdinc++
```

*`v8go` requires cgo and clang 21+. Go benchmark allocation numbers exclude V8's C++ heap and QNGG's WebAssembly linear memory.*

### Optimization Tips

1. **Use `Pool`** for concurrent workloads to reuse warm runtimes.
2. **Use `Runtime.Snapshot` + `Runtime.Restore` (or `WithSnapshotReset()`)** when you need strict per-request isolation with preloaded JS libraries (~32 µs per reset, ~119× faster than re-evaluating a 125 KB bundle).
3. **Pre-compile scripts to bytecode** with `Compile` / `EvalBytecode` for frequently executed code.
4. **Use `ProxyValue`** for large structs or shared Go state to avoid copying across the boundary.
5. **Set `Config.CacheDir`** so the compiled QuickJS WebAssembly module is reused across process restarts.
6. **Keep default interruption** (zero compute overhead via QuickJS's interrupt handler) unless deadlines must hold even inside long-running C built-ins, as for untrusted code: then use Wasmtime epoch interruption (`StrictInterruption: true`).
7. **AOT-compile numeric and `Float64Array` hotspots** with the [`aot` package](#aot-compilation) for 14×–72× faster native execution in the bundled benchmarks, leaving dynamic JS functions on QuickJS. Call them from Go, or bind functions that do at least about 1 µs of work per call: a bound call has a fixed cost of about 0.5 µs.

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
```

Each `Runtime` runs in an isolated WebAssembly instance with its own linear memory, so runtimes share no state and a fault in one cannot affect another. The compiled `qjs.wasm` module is shared across runtimes and can be cached on disk via `Config.CacheDir`.

### Security

- **Memory isolation**: QuickJS executes inside WebAssembly linear memory and cannot access Go memory.
- **Filesystem confinement**: none by default. `CWD` exposes only that host directory as `/` (read-only unless `WritableCWD` is set) using WASI confinement. `FS` mounts a custom backend (read-only unless `WritableFS` is set; see [Virtual Filesystems](#virtual-filesystems) for symlink and path constraints).
- **Environment & output**: no environment variables are exposed; output is discarded unless `Stdout`/`Stderr` are provided.
- **No network access**: no sockets are exposed to JavaScript.
- **Unforgeable Go references**: `ProxyValue`s and Go functions are backed by native objects that JavaScript cannot forge, and underlying Go references are released when JavaScript garbage-collects them.
- **Interruptible execution**: contexts stop running scripts even inside infinite loops.
- **Tenant isolation**: runtimes reused by a `Pool` retain their global state between calls. Use separate runtimes (or reset globals) when isolating different tenants.
- **No cgo**: Wasmtime is loaded dynamically through `purego`.

### Wasmtime Native Library

QNGG runs QuickJS-NG on [Wasmtime](https://wasmtime.dev/) via [wasmtime-pure-go](https://github.com/ironpark/wasmtime-pure-go). The zstd-compressed Wasmtime C API shared library for the target platform (macOS, Linux, and Windows on `amd64`/`arm64`) is embedded in the binary and extracted on first use to `os.UserCacheDir()/wasmtime-pure-go` (falling back to the system temp directory).

- **Custom library path**: set `WASMTIME_PURE_GO_LIB` to load an external Wasmtime C API shared library matching the binding version (currently **Wasmtime v51.0.0**).
- **Smaller binaries**: build with `-tags wasmtime_noembed` to omit the embedded library (~6–7 MB per platform) and supply `WASMTIME_PURE_GO_LIB` at runtime.
- **Linux libc**: the embedded Linux library requires glibc. On musl systems (such as Alpine), provide a musl build of Wasmtime via `WASMTIME_PURE_GO_LIB`.

### Verifying the Binaries

QNGG ships two prebuilt binaries that `go build` does not compile: `qjs.wasm` (QuickJS-NG compiled to WebAssembly) and the Wasmtime shared libraries. CI verifies both on every push, and you can verify them locally:

- **Reproducible `qjs.wasm`**: rebuilding from source with the pinned toolchain on Linux (`amd64` or `arm64`) reproduces the committed `qjs.wasm` byte for byte:

  ```bash
  git submodule update --init
  scripts/install-wasm-toolchain.sh /tmp/toolchain # wasi-sdk 34, binaryen 133 (SHA-256 verified)
  make verify-wasm WASI_SDK=/tmp/toolchain/wasi-sdk WASM_OPT=/tmp/toolchain/binaryen/bin/wasm-opt
  ```

  *macOS packages of wasi-sdk ship differently built libraries, so native macOS builds differ in bytes; use `make build-linux` (Docker) to build the exact Linux artifact.*

- **Official Wasmtime libraries**: the embedded libraries come from `wasmtime-pure-go` (pinned by `go.sum` and the Go checksum database). Run `scripts/verify-wasmtime.sh` (requires `gh` and `zstd`) to download the official Wasmtime release archives for the version in `go.mod`, verify their GitHub-published SHA-256 digests, and compare the libraries byte for byte against the embedded ones.

If you prefer to trust neither prebuilt artifact, build with `-tags wasmtime_noembed` and point `WASMTIME_PURE_GO_LIB` at a Wasmtime library you built or audited yourself.

---

## About This Fork

QNGG is a maintained fork of [fastschema/qjs](https://github.com/fastschema/qjs), which is no longer maintained. Key differences compared to upstream:

- **Wasmtime instead of Wazero**: calls Wasmtime's C API through [wasmtime-pure-go](https://github.com/ironpark/wasmtime-pure-go) (a purego port of `wasmtime-go`), preserving cgo-free builds.
- **Latest QuickJS-NG**: tracks QuickJS-NG master (6ec2310, after v0.18.0) for its memory-safety fixes, built with wasi-sdk 34.
- **Modern Go**: requires Go 1.27 and uses `encoding/json/v2`.
- **Sandboxed by default**: no filesystem, no output, and interruptible execution unless configured otherwise.
- **Redesigned API**: one value ownership rule, `context.Context` on every call that executes JS, explicit errors instead of silent failures or panics, and `Value.As[T]()` for type conversions.
- **Memory safety fixes**: fixes upstream leaks (strings, property names, eval buffers, Go functions, and ProxyValues that were never released), a use-after-free in `JSONStringify`, a double free in `Await`, and heap corruption during object conversion.
- **Lower Wasm boundary overhead**: Go functions are native QuickJS closures, type checks and property lookups take a single call, temporary buffers use a per-runtime scratch area instead of `malloc`, and struct layouts are cached per type.

| `go test -bench .` (Apple M1 Ultra) | fastschema/qjs (Wazero) | QNGG |
| --- | --- | --- |
| `RuntimeNew` | 17 ms | **0.40 ms** |
| `EvalFactorial` | 97 ms | **52 ms** (39 ms with `DisableInterruption`) |
| `GoFunctionCall` | 168 ms | **4.8 ms** |
| `ValueProperties` | 503 µs | **88 µs** |

See the [migration guide](docs/migration.md) for a step-by-step mapping from `fastschema/qjs`.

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

# Build qjs.wasm (QuickJS-NG master 6ec2310). Use verify-wasm to confirm byte-for-byte
# match with the committed module. On macOS, use `make build-linux` (Docker)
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
- **[fastschema/qjs](https://github.com/fastschema/qjs)** — the project QNGG is forked from.
- **[QuickJS](https://bellard.org/quickjs/)** by Fabrice Bellard — the JavaScript engine.
- **[QuickJS-NG](https://github.com/quickjs-ng/quickjs)** — the maintained QuickJS fork.
- **[Wasmtime](https://wasmtime.dev/)** — fast, secure WebAssembly runtime.
- **[wasmtime-go](https://github.com/bytecodealliance/wasmtime-go)** — Go bindings for Wasmtime, ported to purego in [wasmtime-pure-go](https://github.com/ironpark/wasmtime-pure-go).
- **[purego](https://github.com/ebitengine/purego)** — calling C from Go without cgo.
