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

QNGG is a cgo-free, sandboxed JavaScript runtime for Go built on [QuickJS-NG](https://github.com/quickjs-ng/quickjs) (v0.18.0) and [Wasmtime](https://wasmtime.dev/). It runs modern ES2023 JavaScript (and optional TypeScript) inside isolated WebAssembly instances with sub-millisecond startup, context-based interruption, and rich Go–JS interoperability.

> Coming from `fastschema/qjs`? See [About This Fork](#about-this-fork) and the [migration guide](docs/migration.md).

## Features

- **ES2023 JavaScript** via QuickJS-NG, including ES modules, `async`/`await`, and top-level `await`.
- **Optional TypeScript**: the `typescript` package compiles `.ts`/`.mts` files and imports using the Go port of TypeScript 7.
- **Sandboxed by default**: each runtime runs in its own WebAssembly instance with no filesystem, no environment variables, no network access, and discarded output unless explicitly granted.
- **Interruptible execution**: cancel a `context.Context` or set a deadline to stop runaway scripts — even infinite loops like `for (;;) {}`.
- **Go–JS interoperability**: convert structs, maps, slices, functions, and channels across the boundary, or pass Go values by reference with `ProxyValue`.
- **No cgo**: Wasmtime is loaded at runtime through [purego](https://github.com/ebitengine/purego) via [wasmtime-pure-go](https://github.com/ironpark/wasmtime-pure-go), so builds work with `CGO_ENABLED=0` and cross-compile without a C toolchain.
- **Fast startup & snapshots**: a new runtime starts in well under a millisecond, `Snapshot.New` clones preloaded JavaScript heaps into isolated runtimes in ~0.22 ms, and `Runtime.Restore` resets an existing runtime in place in **~32 µs** (~31,000 isolated resets/sec).
- **Pure-Go AOT compilation (`aot` package)**: translates numeric and TypedArray JavaScript functions from QuickJS-NG bytecode directly into Core WebAssembly compiled by Wasmtime Cranelift (**12×–64× faster compute**, zero external toolchains, automatic fallback to QuickJS for unsupported functions).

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
> After interruption, the runtime's state is undefined. All subsequent calls on it fail and it must be closed (`Pool` discards interrupted runtimes automatically).

By default, interruption uses QuickJS's built-in interrupt handler (with zero compute overhead), which stops JavaScript loops, recursion, catastrophic RegExp backtracking, timers, and async Go calls. Set `Config.StrictInterruption: true` to use Wasmtime epoch interruption instead (adds ~25–30% compute overhead, but also interrupts long-running native C built-ins). Set `Config.DisableInterruption: true` to check contexts only before a call starts.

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

A single `Runtime` is not safe for concurrent use. Use `Pool` to serve concurrent goroutines with dedicated, reusable runtimes. Runtimes that are interrupted or panic during `Do` are automatically discarded rather than returned to the pool. Pass `qngg.WithMaxActive(n)` to bound concurrent runtimes and make excess callers wait until a slot opens or their context is done.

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

Pass `qngg.AsModule()` to both `Compile` and `EvalBytecode` for ES modules, or register module bytecode with `LoadModuleBytecode`.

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
- **Concurrency & isolation**: a `Snapshot` is immutable and safe to restore concurrently from multiple goroutines. Each restored runtime gets its own linear memory copy (and `Restore` zeroes any extra grown pages); mutations never leak across runtimes, and the original runtime remains usable after `Snapshot()`.
- **Per-runtime configuration**: `CWD`, `FS`, `Stdout`, `Stderr`, `Transform`, `ModuleLoader`, `DisableInterruption`, `StrictInterruption`, `LeakCheck`, and any non-zero `MemoryLimit`, `MaxStackSize`, or `GCThreshold` apply independently to each restored runtime.
- **Pure JS state only**: `Snapshot()` runs QuickJS GC, flushes buffered stdio, and resets WASI preopen state before capturing memory. It returns an error if JavaScript is currently executing, if async promises are pending, or if Go functions or `ProxyValue`s remain reachable in JavaScript — register Go bindings on each restored runtime instead.
- **Performance**: for a 125 KB bundle defining 2,000 functions (Apple M5 Ultra), fresh `New` + `Eval` takes ~3.8 ms and `EvalBytecode` takes ~0.95 ms, whereas `snap.New` takes **~0.22 ms** (~17× faster) and in-place `rt.Restore(snap)` / `Pool` with `WithSnapshotReset()` takes **~32 µs** (~119× faster than fresh `Eval`, ~30× faster than bytecode).

### AOT Compilation

For CPU-bound JavaScript functions (math kernels, pricing formulas, scoring rules, signal/array processing), the `github.com/ironpark/qngg/aot` package compiles supported functions directly from QuickJS-NG bytecode into Core WebAssembly in pure Go and executes them at native speed via Wasmtime's Cranelift compiler — with zero external toolchains (`CGO_ENABLED=0` compatible). Unsupported functions automatically stay on QuickJS.

```go
import (
	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
)

const src = `
function factorial(n) { return n <= 1 ? 1 : n * factorial(n - 1); }
function dot(a, b) {
	let s = 0;
	for (let i = 0; i < a.length; i++) s += a[i] * b[i];
	return s;
}
function greet(name) { return "hello " + name; } // automatically stays on QuickJS
`

mod, err := aot.Compile(rt, "kernels.js", src, aot.Config{
	CacheDir: cacheDir, // optional on-disk Wasmtime cache
})
if err != nil {
	return err
}

inst, err := mod.Instantiate()
if err != nil {
	return err
}
defer inst.Close()

// Call directly from Go (0 allocations for numeric calls):
f, err := inst.Call(ctx, "factorial", 10)                       // 3628800
d, err := inst.CallWith(ctx, "dot", []float64{1, 2}, []float64{3, 4}) // 11

// Or attach to a Runtime so JS calls run AOT where supported and fall back otherwise:
if v, err := rt.Eval(ctx, "kernels.js", src); err != nil {
	return err
} else {
	v.Free()
}
if err := inst.Attach(rt); err != nil {
	return err
}
```

Supported subset and behavior:
- **Expressions & control flow**: IEEE 754 `number` arithmetic, bitwise ops, comparisons, `**`, `Infinity`/`NaN`, `if`/`else`, `for`/`while`, recursion and mutual recursion, top-level numeric `const` globals, and ES modules (`aot.Config{AsModule: true}`).
- **`Math.*`**: native Wasm ops (`sqrt`, `floor`, `ceil`, `trunc`, `abs`, `min`, `max`, `imul`, `clz32`), host-imported ops (`sin`, `cos`, `tan`, `asin`, `acos`, `atan`, `atan2`, `exp`, `log`, `log2`, `log10`, `pow`, `hypot`, `cbrt`, `round`, `sign`), and `Math` constants (`PI`, `E`, `LN2`, `LN10`, `SQRT2`, `SQRT1_2`, `LOG2E`, `LOG10E`).
- **TypedArrays & slices**: function-local `Uint8Array`, `Int32Array`, `Float64Array` (bump-allocated and reclaimed on return), plus external `[]float64` / `Float64Array` parameters via `CallWith` and `Attach` (in-place mutations are written back to the caller).
- **Interruption & caching**: respects `context.Context` cancellation via Wasmtime epoch interruption (returning `qngg.ErrInterrupted`; disable with `DisableInterruption: true` for peak throughput), and caches compiled native modules on disk with `Config.CacheDir`.
- **Automatic fallback**: inspect `mod.CompiledFunctions()` and `mod.SkippedFunctions()`; unsupported functions (strings, objects, closures over mutable outer state, exceptions, `async`) are skipped cleanly and keep running on QuickJS.

AOT vs. QuickJS interpreter (`go test -bench BenchmarkAOTVsInterpreter ./aot`, Apple M5 Ultra):

| Workload | QNGG (QuickJS) | `aot` (interruptible) | `aot` (`DisableInterruption`) | Speedup |
| --- | --- | --- | --- | --- |
| `Factorial` (1,000 × 1,000 recursive) | 25.5 ms | 1.49 ms | **1.08 ms** | **17× – 24×** |
| `Sieve100k` (`Uint8Array` prime sieve) | 6.56 ms | 0.56 ms | **0.36 ms** | **12× – 18×** |
| `Fib30` (recursive Fibonacci) | 86.9 ms | 4.19 ms | **4.19 ms** | **21×** |
| `FloatMath100k` (`Math.sqrt`/`floor`/`trunc`) | 8.01 ms | 0.32 ms | **0.125 ms** | **25× – 64×** |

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
	MemoryLimit         int       // QuickJS heap limit in bytes
	MaxStackSize        int       // QuickJS stack limit in bytes
	GCThreshold         int       // GC trigger threshold in bytes
	DisableInterruption bool      // Skip interruption checks while JS runs (contexts checked before calls only)
	StrictInterruption  bool      // Use Wasmtime epoch interruption (~25-30% overhead; also stops native C built-ins)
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
6. **Keep default interruption** (zero compute overhead via QuickJS's interrupt handler) unless you specifically need Wasmtime epoch interruption (`StrictInterruption: true`) for long-running C built-ins.
7. **AOT-compile numeric/TypedArray hotspots** with the [`aot` package](#aot-compilation) to reach 12×–64× faster native Wasmtime execution while leaving dynamic JS functions on QuickJS.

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
- **Latest QuickJS-NG**: tracks QuickJS-NG v0.18.0, built with wasi-sdk 34.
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

# Build qjs.wasm (QuickJS-NG v0.18.0). Use verify-wasm to confirm byte-for-byte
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
