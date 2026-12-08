# About This Fork

QNGG is a maintained fork of [fastschema/qjs](https://github.com/fastschema/qjs), which is no longer maintained. This document summarizes how QNGG differs from upstream and how to migrate existing code.

## Key Differences from fastschema/qjs

- **Wasmtime instead of Wazero**: calls Wasmtime's C API through [wasmtime-pure-go](https://github.com/ironpark/wasmtime-pure-go) (a purego port of `wasmtime-go`), preserving cgo-free builds.
- **Latest QuickJS-NG**: tracks QuickJS-NG master (6ec2310, after v0.18.0) for its memory-safety fixes, built with wasi-sdk 34.
- **Modern Go**: requires Go 1.27 and uses `encoding/json/v2`.
- **Sandboxed by default**: no filesystem, no output, and interruptible execution unless configured otherwise.
- **Redesigned API**: one value ownership rule, `context.Context` on every call that executes JS, explicit errors instead of silent failures or panics, and `Value.As[T]()` for type conversions.
- **Memory safety fixes**: fixes upstream leaks (strings, property names, eval buffers, Go functions, and ProxyValues that were never released), a use-after-free in `JSONStringify`, a double free in `Await`, and heap corruption during object conversion.
- **Lower Wasm boundary overhead**: Go functions are native QuickJS closures, type checks and property lookups take a single call, temporary buffers use a per-runtime scratch area instead of `malloc`, and struct layouts are cached per type.

| Benchmark (Apple M5 Ultra, median of 6) | fastschema/qjs (Wazero) | QNGG | Speedup |
| --- | --- | --- | --- |
| `RuntimeNew`: create and close a runtime | 1.40 ms | **0.18 ms** | 7.9× |
| `EvalFactorial`: 100,000 × recursive `factorial(10)` | 59.2 ms | **23.2 ms** | 2.6× |
| `GoFunctionCall`: 10,000 calls of a Go function from JS | 82.7 ms | **2.86 ms** | 29× |
| `ValueProperties`: 100 × set and get a string property from Go | 414 µs | **56.7 µs** | 7.3× |

Measured with QNGG's benchmarks of these names (`-benchtime 2s -count 6`) and the same workloads written against fastschema/qjs at its latest commit, 461716f.

---

## Migrating from fastschema/qjs

QNGG's API was redesigned around one ownership rule for values and a `context.Context` on every call that runs JavaScript, so most code needs changes. This guide lists them.

### Module Path

Replace the module and package name:

```bash
go get github.com/ironpark/qngg
```

```go
import "github.com/ironpark/qngg" // was "github.com/fastschema/qjs"
```

QNGG requires Go 1.27 or later.

### Before and After

```go
// fastschema/qjs
rt, err := qjs.New()
if err != nil {
	log.Fatal(err)
}
defer rt.Close()
ctx := rt.Context()

ctx.SetFunc("greet", func(this *qjs.This) (*qjs.Value, error) {
	return this.Context().NewString("Hello, " + this.Args()[0].String()), nil
})

result, err := ctx.Eval("main.js", qjs.Code(`({ message: greet("Alice") })`))
if err != nil {
	log.Fatal(err)
}
defer result.Free()
log.Println(result.GetPropertyStr("message").String())
```

```go
// QNGG
rt, err := qngg.New(qngg.Config{})
if err != nil {
	log.Fatal(err)
}
defer rt.Close()

err = rt.SetFunc("greet", func(call *qngg.FunctionCall) (*qngg.Value, error) {
	return call.Runtime().NewString("Hello, " + call.Arg(0).String()), nil
})
if err != nil {
	log.Fatal(err)
}

result, err := rt.Eval(context.Background(), "main.js", `({ message: greet("Alice") })`)
if err != nil {
	log.Fatal(err)
}
defer result.Free()

message, err := result.Get("message") // a new value: free it too
if err != nil {
	log.Fatal(err)
}
defer message.Free()
log.Println(message.String())
```

### API Changes

These changes break the build, so the compiler points them out:

| fastschema/qjs | QNGG |
| --- | --- |
| `qjs.New(qjs.Option{...})` | `qngg.New(qngg.Config{...})` |
| `rt.Context().X(...)` | `rt.X(...)`: `Context` was merged into `Runtime` |
| `rt.Eval(name, qjs.Code(src), qjs.TypeModule())` | `rt.Eval(ctx, name, src, qngg.AsModule())` |
| `rt.Eval(name)` / `qjs.Bytecode(b)` | `rt.EvalFile(ctx, path)` / `rt.EvalBytecode(ctx, b)` |
| `rt.Load(name, ...)` | `rt.LoadModule`, `LoadModuleFile`, `LoadModuleBytecode` |
| `qjs.FlagAsync()` | `qngg.TopLevelAwait()` |
| `Option.Context`, `CloseOnContextDone`, `MaxExecutionTime` | the `ctx` of each call: cancel it or give it a deadline |
| `v.GetPropertyStr(n)`, `SetPropertyStr`, `GetPropertyIndex`, ... | `v.Get(n)`, `Set`, `Index`, `SetIndex`, `GetKey`, `SetKey`, `Has`, `Delete`, `Keys`: all return errors |
| `v.InvokeJS(name, args...)`, `rt.Invoke(fn, this, args...)` | `v.Invoke(ctx, name, args...)`, `fn.Call(ctx, this, args...)` |
| `v.CallConstructor(args...)` | `v.New(ctx, args...)` |
| `v.JSONStringify()` | `json.Marshal(v)`: `Value` implements `json.Marshaler` |
| `v.DateTime()`, `v.ToByteArray()` | `v.Time()`, `v.Bytes()` |
| `qjs.ToJsValue(ctx, x)`, `qjs.ToGoValue[T](v)`, `qjs.JsFuncToGo[F](v)` | `rt.ToValue(x)`, `v.As[T]()`, `v.As[F]()` |
| `func(this *qjs.This) (*qjs.Value, error)` | `func(call *qngg.FunctionCall) (*qngg.Value, error)` |
| `SetAsyncFunc(name, func(this *qjs.This) { this.Promise().Resolve(v) })` | `SetAsyncFunc(name, fn)`: the promise settles with `fn`'s result or error |
| `rt.ThrowTypeError(...)` | `return nil, &qngg.Error{Name: "TypeError", Message: ...}` |
| `pool.Get()` / `pool.Put(rt)` | `pool.Do(ctx, func(ctx context.Context, rt *qngg.Runtime) error { ... })` |
| `Array`, `Map`, `Set` wrappers | plain `*Value`s: `Index`, `Invoke(ctx, "get", k)`, `Keys`, ... |

### Behavior Changes

These compile but behave differently:

- **Ownership**: passing a value to a method no longer takes it over. Free what you create even after `Set`ting it on an object.
- **Sandbox**: JavaScript gets no filesystem unless `Config.CWD` or `Config.FS` is set, read-only unless `WritableCWD` or `WritableFS` is set, and its output is discarded unless `Stdout`/`Stderr` are set.
- **Errors as values**: evaluating to an `Error` object returns the object, not a Go error. Only thrown exceptions are errors, as `*qngg.Error`.
- **`Type()`**: plain objects report `"Object"` instead of `"unknown"`, and RegExps, typed arrays and DataViews report `"RegExp"`, `"TypedArray"` and `"DataView"`.
- **BigInt**: `ToValue` converts `*big.Int` and `big.Int` to BigInts instead of plain objects, and `As` converts BigInts to integer types when they fit and to `*big.Int` for `any`.
- **No hidden properties**: `ToValue` no longer adds `__go_type`/`__registry_id` to objects, so `As` converts them structurally. Use `NewProxyValue` to pass a Go value through JavaScript unchanged.
