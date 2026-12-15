# QNGG — Sandboxed JavaScript for Go (QuickJS-NG + Wasmtime)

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

QNGG is a cgo-free, WebAssembly-sandboxed ES2023 JavaScript (and optional TypeScript) runtime for Go powered by [QuickJS-NG](https://github.com/quickjs-ng/quickjs) and [Wasmtime](https://wasmtime.dev/). It pairs `~48 µs` startup, `~31 µs` snapshot resets, strict context interruption, and pure-Go AOT compilation with a modern Go API.

> Coming from `fastschema/qjs`? See [FORK.md](docs/FORK.md).

## Why QNGG?

| Capability | **QNGG** | [v8go](https://github.com/tommie/v8go) | [goja](https://github.com/dop251/goja) |
| --- | :---: | :---: | :---: |
| `CGO_ENABLED=0` & cross-compile | ✅ | ❌ (cgo + V8 lib) | ✅ |
| ES2023, ESM, `async`/`await`, TLA | ✅ | ✅ | ES5.1 / partial ES6 |
| Unified CJS + ESM module registry | ✅ (`registry`) | DIY | `goja_nodejs` (CJS) |
| Built-in TypeScript support | ✅ (`typescript`) | ❌ (external transpile) | ❌ (external transpile) |
| `WebAssembly` JS API & `.wasm` modules | ✅ (`webassembly`, opt-in WASI) | ✅ (V8 built-in) | ❌ |
| Per-runtime memory & stack limits | ✅ (Wasm isolation) | ✅ | ❌ |
| Interrupt `for (;;) {}` via `context.Context` | ✅ | Manual `Terminate` | Manual `Interrupt` |
| Isolated heap snapshot reset | ✅ (**~31 µs**) | ❌ | ❌ |
| Dynamic JS speed (Octane 2.0, vs. `goja`) | `3.2×` (**`20.0×`** with `aot`) | **`~154×`** (V8 JIT) | `1×` (baseline) |
| Startup latency | ~48 µs (`~31 µs` restore) | ~510 µs | **~1.3 µs** |
| Minimum Go version | Go 1.27+ | Go 1.19+ | Go 1.26+ |

QNGG is built for **plugin systems, multi-tenant user scripts, rule/formula engines, and untrusted code** where you want modern JS + sandboxing without shipping cgo/V8.

## Quick Start

Requires **Go 1.27+**. Wasmtime is embedded via [wasmtime-pure-go](https://github.com/ironpark/wasmtime-pure-go) — no C toolchain or external libraries needed (or omit it with `-tags wasmtime_noembed`; see [docs/wasmtime-library.md](docs/wasmtime-library.md)).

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
var scriptsFS embed.FS // any io/fs.FS works (embed.FS, fstest.MapFS, os.DirFS)

func main() {
	reg := registry.New(
		registry.WithFS(scriptsFS),
		registry.WithTransformer(typescript.Transform), // optional TypeScript support
	)

	rt, err := qngg.New(
		qngg.WithMemoryLimit(32<<20),          // 32 MiB JS heap
		qngg.WithCache(qngg.NewMemoryCache()), // shared across qjs.wasm & AOT
		aot.WithAOT(),                         // auto-compile hot functions
		registry.WithRegistry(reg),            // mount embed.FS for ESM/CJS imports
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

## Performance

<p align="center">
  <img src="docs/benchmarks.svg" alt="QNGG Performance Overview (Head-to-Head vs v8go and goja, Octane 2.0, and Wasm SIMD128)" width="960" />
</p>

### Trade-offs

- **QNGG**: no cgo, per-runtime Wasm isolation, memory limits, `~48 µs` startup / `~31 µs` snapshot resets, and low JS→Go call overhead (`12×` faster than `v8go`). Runs Octane 2.0 **~3.2×** faster than `goja` interpreted and **~20.0×** faster with [`aot`](#precompiled-programs-and-aot) (**6.17×** over QuickJS-NG), while Tier 2 AOT + 4× unrolling + SIMD128 matches or beats V8 on numeric/TypedArray kernels with 0-ULP QuickJS parity (and beats V8 `2.3×` on `Trig100k` with opt-in `aot.WithFastMath()`).
- **v8go**: V8's optimizing JIT is still **~8× faster** than QNGG `aot` on general dynamic JS (Octane 2.0) and **~2.5× faster** on exact 0-ULP `Trig100k`, at the cost of cgo, prebuilt V8 binaries per platform, slower startup (`~510 µs`), and higher Go↔V8 call overhead.
- **goja**: pure Go with near-zero startup (**1.3 µs** vs. 48 µs) and direct Go heap interop, at the cost of ~20× slower Octane 2.0 execution and no per-script memory limits.

> Full benchmark tables and reproduction steps: [benchmarks/README.md](benchmarks/README.md).

## Documentation Map

- **Contents below**: [Values & `Scope`](#values-and-scope) · [Errors & Interruption](#errors-and-interruption) · [Go↔JS Interop & `DynamicObject`](#gojs-interop) · [Deterministic Sandbox Hooks](#deterministic-sandbox-hooks) · [Async, `Pool` & `Snapshot`](#async-pool-and-snapshots) · [Modules, `registry`, TypeScript & FS](#modules-typescript-and-filesystems) · [`Program` & `aot` Compilation](#precompiled-programs-and-aot) · [Options Reference](#options-reference) · [Architecture & Security](#architecture-and-security)
- **Deep dives**: [AOT Reference](docs/aot-reference.md) · [AOT Compiler Architecture](docs/aot.md) · [Benchmarks](benchmarks/README.md) · [Building & Binary Verification](docs/building.md) · [Fork Notes (`fastschema/qjs`)](docs/FORK.md) · [pkg.go.dev](https://pkg.go.dev/github.com/ironpark/qngg)

---

## Values and `Scope`

Every `*Value` lives in QuickJS's heap rather than Go's. You can manage lifetimes either with **`rt.Scope()`** (recommended for multi-value blocks) or manual `defer v.Free()` / one-shot generic helpers (`EvalAs`, `EvalFileAs`, `RunAs`, `GetAs`, `IndexAs`, `CallAs`, `InvokeAs`).

```go
s := rt.Scope()
defer s.Close() // frees every owned *Value created in this block automatically

user := rt.NewObject()
_ = user.Set("name", "Alice")
tags, _ := rt.NewArrayOf("admin", "editor")
_ = user.Set("tags", tags)

firstTag, _ := tags.IndexAs[string](0) // "admin"
data, _ := user.Export()               // map[string]any{"name":"Alice", "tags":[]any{...}}

// Call s.Keep(v) to promote a *Value out to an outer Scope (or manual ownership).
```

- **Borrowed values** (`rt.Global()`, `FunctionCall` args/`this`) have a no-op `Free()`; call `Clone()` to retain them.
- **Leak detection**: pass `qngg.WithLeakCheck()` or run tests with `QNGG_LEAKCHECK=1 go test ./...` to report every unfreed `*Value` with its creation stack on `rt.Close()` (`ErrLeakedValues`).
- **Inspection & JS primitives**: `IsRegExp`, `IsProxyValue`, `IsNullOrUndefined`, `Equals`, `StrictEquals`, `InstanceOf`, `Prototype`/`SetPrototype`, `DefineProperty`, `ForOf`, `json.Marshal(val)`, `rt.GC()`, `rt.MemoryUsage()`.

## Errors and Interruption

JavaScript exceptions return `*qngg.Error` with:
- `Name`, `Message`, `Stack` — standard JS error details (use `WithFilename("app.js")` to name stack frames).
- `Cause` + `Unwrap()` — preserves the original Go error across Go → JS → Go so `errors.Is` and `errors.As` work even after JS catches and rethrows it.
- `Value` — converted Go value for non-Error throws (`throw { code: 404 }`) or custom own enumerable properties attached to an `Error`.
- Typed constructors for Go callbacks: `qngg.NewTypeError`, `NewRangeError`, `NewReferenceError`, `NewSyntaxError`.

**Sentinel errors** (`errors.Is`): `ErrInterrupted`, `ErrWasmTrap`, `ErrRuntimeClosed`, `ErrPoolClosed`, `ErrFreed`, `ErrLeakedValues`.

**Interruption modes** (`WithInterruption`):
- `InterruptDefault` (default): QuickJS bytecode interrupt handler — zero compute overhead; stops loops, recursion, RegExp backtracking, timers, and async Go calls.
- `InterruptStrict`: Wasmtime epoch interruption (~20–30% overhead) — also interrupts long-running native C built-ins (huge `JSON.stringify`, `indexOf`) within ~1 ms; recommended for untrusted code.
- `InterruptDisabled`: checks `ctx` only before calls start.

> [!WARNING]
> After `ErrInterrupted` or `ErrWasmTrap`, the runtime cannot be used until closed or reset via `Runtime.Restore(snap)` (which `Pool` with `WithSnapshotReset()` handles automatically). Exceeding `WithMemoryLimit` throws an uncatchable `InternalError`, leaving the runtime usable once values are freed.

## Go↔JS Interop

`rt.Set` and `rt.ToValue` convert primitives, slices/arrays, maps, structs, `time.Time`, `[]byte` (`ArrayBuffer`), `*big.Int`, functions, errors, and channels automatically. Pass `qngg.WithFieldNameMapper` to map Go struct field/method names (e.g. `TagFieldNameMapper("json", true)` or `UncapFieldNameMapper()`).

```go
type User struct {
	FirstName string `json:"firstName"`
}
func (u User) Greet(prefix string) string { return prefix + " " + u.FirstName }

rt, _ := qngg.New(qngg.WithFieldNameMapper(qngg.TagFieldNameMapper("json", true)))
defer rt.Close()

_ = rt.Set("user", User{FirstName: "Alice"})
msg, _ := rt.EvalAs[string](ctx, `user.greet("Hello")`) // "Hello Alice"

// Convert a JS function into a typed Go function (optional leading context.Context):
fnVal, _ := rt.Eval(ctx, `(a, b) => a + b`)
defer fnVal.Free()
add, _ := fnVal.As[func(context.Context, int, int) (int, error)]()
sum, _ := add(ctx, 40, 2) // 42
```

- **Low-level callbacks**: `rt.SetFunc("name", func(call *qngg.FunctionCall) (*qngg.Value, error) { ... })` avoids reflection and lets you return typed JS errors directly.
- **By-reference Go values**: `rt.NewProxyValue(ptr)` passes opaque Go handles through JS without copying (automatically released when JS GCs them).
- **Dynamic Proxy objects & property descriptors**: implement `qngg.DynamicObject` (`Get`/`Set`/`Has`/`Delete`/`Keys`) with `rt.NewDynamicObject(d)` to back a JS `Proxy` from Go, or call `obj.DefineProperty("x", qngg.PropertyDescriptor{Getter: ..., Enumerable: true})`.

## Deterministic Sandbox Hooks

Intercept `console` or pin `Date` / `Math.random` for deterministic execution, policy sandboxes, and reproducible tests. All hooks automatically re-install after `Runtime.Restore(snap)` and add zero overhead when unset.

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

## Async, `Pool`, and Snapshots

`Eval` automatically drives the event loop (microtasks, timers, async Go calls) and awaits returned Promises. Use `qngg.WithTopLevelAwait()` for top-level `await` in scripts, `qngg.WithNonStrict()` for sloppy mode, `qngg.Async(fn)` to run Go callbacks concurrently on goroutines returning a JS Promise, `rt.NewPromise()` for manual `Resolver` control, and `promise.Await(ctx)` to await JS promises from Go.

```go
rt.Set("fetchUser", qngg.Async(func(ctx context.Context, id int) (User, error) {
	return db.LoadUser(ctx, id) // runs on its own goroutine
}))

out, _ := rt.EvalAs[string](ctx, `
	const [a, b] = await Promise.all([fetchUser(1), fetchUser(2)]);
	a.firstName + " & " + b.firstName;
`, qngg.WithTopLevelAwait())
```

### Runtime Pool + `~31 µs` Snapshot Isolation

A `Runtime` belongs to one goroutine at a time. Capture an immutable `Snapshot` once after loading your JS libraries, then hand it to `Pool` with `WithSnapshotReset()` to give every concurrent request a clean, isolated heap in **~31 µs** (while reusing Wasmtime stores and recovering interrupted runtimes automatically):

```go
// 1. Preload pure JS libraries once and capture an immutable Snapshot.
base, _ := qngg.New()
v, _ := base.Eval(ctx, `globalThis.render = (name) => prefix() + " " + name;`)
v.Free()
snap, _ := base.Snapshot()
base.Close()

// 2. Serve concurrent requests with isolated ~31 µs snapshot resets.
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
> `Snapshot()` captures pure JS heap state only (no live Go functions or `ProxyValue`s); bind Go callbacks inside `WithSetup` or after `snap.New(...)`. Values created inside `pool.Do` must be freed before the callback returns (use `rt.Scope()`).

## Modules, TypeScript, and Filesystems

- **Built-in ES Modules**: register modules via `rt.LoadModule(ctx, "math.js", src)` or `qngg.WithModuleLoader(fn)`, evaluate with `qngg.WithModule()` (and `WithFilename` for relative imports), or read files from `WithDir` / `WithFS` via `EvalFile` / `EvalFileAs` / `LoadModuleFile`.
- **Unified CJS + ESM Registry (`github.com/ironpark/qngg/registry`)**: Goja-style reusable `Registry` supporting `io/fs.FS`, custom loaders, Node-style resolution (`node_modules`, `package.json` `exports`/`main`), native Go modules, and transparent interop between CommonJS `require()` and native QuickJS ES `import` (with zero leaked `*Value`s; call `ms.Detach()` before `Snapshot()`).
- **Optional TypeScript (`github.com/ironpark/qngg/typescript`)**: powered by the Go port of TypeScript 7 ([exits](https://github.com/ironpark/exits)) with an LRU cache. Pass `qngg.WithTransform(typescript.Transform)` (or `registry.WithTransformer(typescript.Transform)`). Transpile/type-stripping only; adds ~19 MB only if imported.
  - `typescript.Transform` emits an inline source map. JavaScript stacks and Go's `qngg.Error.Stack` report the original file, line and column, including QuickJS syntax errors. `typescript.Transpile` still returns plain JavaScript.
  - QNGG applies single-source v3 maps while compiling, so functions with the same filename keep their own positions through `Program.Bytes`, snapshots and pool reuse. The final line must be a `//# sourceMappingURL=data:application/json;base64,...` comment. The runtime keeps the supplied filename, ignores external URLs and falls back to generated positions for invalid or oversized maps (4 MiB each for the Base64 payload and decoded table).
- **Optional WebAssembly JS API (`github.com/ironpark/qngg/webassembly`)**: exposes browser/Node-compatible `globalThis.WebAssembly` (`Module`, `Instance`, `Memory`, `Table`, `Global`, `validate`, parallel async `compile`/`instantiate`, `compileStreaming`/`instantiateStreaming`) backed by QNGG's embedded Wasmtime JIT with isolated per-runtime `Store` resource caps, uncatchable `context.Context` interruption, opt-in sandboxed WASI (`WithWASI`), and `.wasm` ESM/CJS imports (`Transform` / `ChainTransform`). Attach via `webassembly.WithWebAssembly(...)`.
- **Virtual Filesystems (`WithFS` / `WithWritableFS`)**: mount any `qngg.FS` at `/` (wrap [afero](https://github.com/spf13/afero) backends via `qngg.AdaptFS(afero.NewMemMapFs())`). Read-only by default; symlinks are rejected.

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
ns, _ := ms.Import(ctx, "./app.ts") // supports both import and require()
defer ns.Free()

// Or attach declaratively via qngg.New (auto re-attaches after Restore / Pool reset):
rt, _ := qngg.New(registry.WithRegistry(reg))
defer rt.Close()
```

### TypeScript declarations for Go bindings

Use `github.com/ironpark/qngg/typescript/dts` to describe the values passed to `rt.Set` and the exports of native registry modules. Include the generated file in your TypeScript project for autocomplete and type checking with `tsc`.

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

Reuse the runtime's field mapper in `b.FieldNameMapper` if configured. Pass `qngg.Async(fn)` to emit a Promise-returning signature. The builder does not register values or run module loaders.

## Precompiled Programs and AOT

### Precompiled `*Program` (Skip Parsing)

Compile scripts or modules once without creating a `Runtime` and run the immutable `*Program` across any runtime or `Pool` (serialize with `prog.Bytes()` / `qngg.ProgramFromBytes`):

```go
prog, _ := qngg.Compile(`function fib(n) { return n < 2 ? n : fib(n-1) + fib(n-2); } fib(20)`)
n, _ := rt.RunAs[int32](ctx, prog) // 6765
```

### Pure-Go 2-Tier AOT (`github.com/ironpark/qngg/aot`)

Compiles QuickJS-NG bytecode directly to native code on Wasmtime Cranelift with `CGO_ENABLED=0` and bit-identical QuickJS semantics:

- **MIR O0 + O2 — General dynamic JS** (`aot.WithAOT`, `aot.Eval`, `aot.EnableTierUp`, `aot.EnableRegExpJIT`): accelerates arbitrary JS (objects, closures, classes, arrays, RegExp) ~6.2× over QuickJS-NG (**20.0×** over `goja` on Octane 2.0) and automatically promotes eligible numeric/TypedArray loops to Tier 2 SIMD128. Pass `aot.WithAOT()` directly to `qngg.New` (or `qngg.WithRuntimeOptions` in a `Pool`) — zero separate `Close()`, automatic re-attach after `Restore`, and automatic inheritance of `qngg.WithCache`.
- **Tier 2 — Numeric & TypedArray kernels** (`aot.Load`, `aot.Compile`): unboxed `f64`/`i32` + automatic Wasm SIMD128 (`v128`) vectorization — **15×–71×** scalar speedup and up to **79×** extra SIMD speedup on TypedArray loops, with zero-copy shared-memory JS dispatch or direct allocation-free Go `Func.CallFloat64` calls.

```go
// Tier 1: declarative one-liner — inherits WithCache and cleans up with rt.Close()!
cache := qngg.NewMemoryCache() // or qngg.NewDirCache("/var/cache/qngg")
rt, _ := qngg.New(
	qngg.WithCache(cache),
	aot.WithAOT(), // optional: aot.WithThreshold(50), aot.WithCache(...)
)
defer rt.Close()

// Tier 2: zero-copy shared-memory AOT for numeric / Float64Array kernels
mod, binding, _ := aot.Load(ctx, rt, "kernels.js", kernelSrc, aot.Config{}, aot.BindConfig{
	TrustedBindings: true,
	SharedMemory:    true,
})
defer mod.Close()
defer binding.Close()
```

> See [docs/aot-reference.md](docs/aot-reference.md) and [docs/aot.md](docs/aot.md) for the full AOT guide and cache trust model.

## Options Reference

Pass any combination of `qngg.Option` to `qngg.New(opts...)`, `snap.New(opts...)`, or `qngg.WithRuntimeOptions(opts...)`:

| Option | Purpose |
| --- | --- |
| `WithDir(dir)` / `WithWritableDir(dir)` | Mount host directory as `"/"` (read-only / writable; mutually exclusive with `WithFS`) |
| `WithFS(fsys)` / `WithWritableFS(fsys)` | Mount virtual `qngg.FS` as `"/"` (use `AdaptFS` for `afero.Fs`) |
| `WithTransform(fn)` | Rewrite source before compile (e.g. `typescript.Transform`) |
| `WithSourceMaps(enabled)` | Use inline source maps when compiling (default `true`). Pass `false` for generated positions. Existing bytecode keeps its positions. |
| `WithModuleLoader(fn)` | Custom ES module resolver (falls back to `WithFS`/`WithDir` on `fs.ErrNotExist`) |
| `WithStdout(w)` / `WithStderr(w)` | Route `console` and `std.out`/`std.err` (default: discarded) |
| `WithConsoleHandler(fn)` | Structured JS `console.{log,info,warn,error,debug}` callback |
| `WithTimeSource(fn)` / `WithRandSource(fn)` | Deterministic `Date.now()`/`new Date()` and `Math.random()` hooks |
| `WithFieldNameMapper(m)` | Map Go struct field & method names (`TagFieldNameMapper`, `UncapFieldNameMapper`) |
| `WithMemoryLimit(n)` / `WithGCThreshold(n)` / `WithMaxStackSize(n)` | QuickJS heap, GC, and call stack limits in bytes |
| `WithInterruption(mode)` | `InterruptDefault`, `InterruptStrict` (Wasmtime epochs), or `InterruptDisabled` |
| `WithCache(c)` | Unified `qngg.Cache` (`NewMemoryCache()`, `NewDirCache(dir)`, or custom) shared across `qjs.wasm` and `aot` |
| `WithCacheDir(dir)` / `WithDisableBuildCache()` | Shorthand on-disk / in-memory QuickJS Wasm module cache control |
| `WithSnapshot(snap)` | Restore initialized JS state from a `Runtime.Snapshot` |
| `WithExtension(fn)` | Compose lifecycle extensions (`aot.WithAOT()`, `registry.WithRegistry(reg)`, `webassembly.WithWebAssembly()`, or custom) with auto-cleanup & `Restore` re-attach |
| `WithLeakCheck()` | Track `*Value` allocation stacks and report leaks on `Close()` |
| `WithMaxAOTTableSlots(n)` | Cap dynamic `__indirect_function_table` slots for shared-memory AOT (default 32,768) |

## Architecture and Security

Each `Runtime` runs QuickJS-NG (`qjs.wasm`) in its own isolated Wasmtime instance with separate linear memory, no network access, no environment variables, no filesystem unless granted, and discarded stdio by default. The compiled `qjs.wasm` module is shared across runtimes and can be cached across restarts via `WithCacheDir`.

- **Using Wasmtime without the embedded library** (`-tags wasmtime_noembed`, `WASMTIME_PURE_GO_LIB`, musl/Alpine): see [docs/wasmtime-library.md](docs/wasmtime-library.md).
- **Reproducible `qjs.wasm`/`libm.wasm` verification and building from source**: see [docs/building.md](docs/building.md).

## License & Acknowledgments

MIT License — see [LICENSE](LICENSE). Built on [QuickJS-NG](https://github.com/quickjs-ng/quickjs) (MIT), [Wasmtime](https://wasmtime.dev/) / [wasmtime-go](https://github.com/bytecodealliance/wasmtime-go) (Apache-2.0, ported via [wasmtime-pure-go](https://github.com/ironpark/wasmtime-pure-go) and [purego](https://github.com/ebitengine/purego)), and forked from [fastschema/qjs](https://github.com/fastschema/qjs) ([FORK.md](docs/FORK.md)).
