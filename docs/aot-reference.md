# AOT Reference

This is the reference for the `github.com/ironpark/qngg/aot` package, beyond the overview in the [README](../README.md#pure-go-2-tier-aot-githubcomironparkqnggaot). For the compiler's internals, see [aot.md](aot.md). The examples use the script `src` (`factorial`, `normalize`, `label`) and runtime `rt` from the README's AOT overview.

## General JavaScript

`WithAOT` and `EnableTierUp` compile hot functions with MIR O0. `Eval` and its file, bytecode and program variants compile eligible functions eagerly. MIR O2 uses inline cache feedback to specialize hot functions. A declined specialization leaves O0 installed.

`qngg.WithMaxAOTTableSlots(n)` sets the per-runtime limit on dynamic function table slots shared by eager AOT, tier-up, O2 and the RegExp JIT. The table grows on demand. Omitting the option or passing zero now allows 32,768 slots. Pass `16384` to keep the previous limit. Positive values set an exact cap and negative values fail runtime creation. When the table fills, additional functions can stay interpreted and existing O0 code can keep running without O2. The RegExp JIT also has its own limit (512 slots by default).

**Migrating from v0.11:** remove `WithLegacyBaseline()` from option lists and `LegacyBaseline` from `TieredConfig` and `EvalConfig` literals. The compiler ignores `QNGG_AOT_MIR` and `QNGG_MIR_O2_ALL`. Use `aot.WithAOT(aot.WithDisableSpeculate())` or set `DisableSpeculate: true` in either config for O0 without O2. Automatic Tier 2 remains independent. The first run populates a new native-code cache namespace.

**Renamed after v0.12.0:** the eager API no longer carries the removed baseline compiler's name. The old names remain as deprecated aliases.

| Old name | New name |
| --- | --- |
| `EvalBaseline` | `Eval` |
| `EvalBaselineFile` | `EvalFile` |
| `EvalBaselineBytecode` | `EvalBytecode` |
| `EvalBaselineProgram` | `EvalProgram` |
| `BaselineConfig` | `EvalConfig` |
| `BaselineBinding` | `EvalBinding` |
| `BaselineStats` | `EvalStats` |
| `BaselineSkip` | `EvalSkip` |

## Calling Compiled Functions from Go

- **Arguments and results**: `Func.Call` takes one `Arg` per formal parameter: `aot.Num(x)` for a number, `aot.Float64s(slice)` for a `Float64Array`. It returns a `Result` (`Float64()`, `Bool()`, `IsUndefined()`, `Kind()`). A wrong count or kind fails with `ErrSignatureMismatch`. `aot.CompileBytecode` compiles bytecode from `Runtime.Compile` without a runtime.
- **Allocation-free calls**: `CallFloat64` and `CallBool` take `float64` arguments directly. They do not allocate when `ctx` can never be canceled (as with `context.Background()`) or when the module was compiled with `aot.Config{DisableInterruption: true}`. With `InstanceConfig.TrimAboveBytes` set, a function that uses linear memory costs one small allocation per call.
- **Slices**: slices are copied into the instance's memory. Slices that overlap alias inside the call exactly as they do in Go. Results are written back only for parameters the function may mutate, and only when the call succeeds.

## Binding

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

## What Gets Compiled

- **Functions**: script-level function declarations, global `const f = function/arrow` bindings, and ES module functions (`aot.Config{AsModule: true}`). Module functions are named by their export names; the others are compiled as internal callees.
- **Types**: parameters are numbers or `Float64Array`s (`[]float64` from Go), and unused parameters accept anything. The result is a number, a boolean, or `undefined`, with one kind per function.
- **Operations**: `number` arithmetic including `%` and `**`, bitwise and shift operators, comparisons, `let`/`const`/`var` locals, `if`/`switch`/loops, recursion and mutual recursion, tail calls (in constant stack), and calls between compiled functions.
- **Builtins**: `Math` methods `abs`, `ceil`, `floor`, `round`, `trunc`, `sign`, `sqrt`, `fround`, `imul`, `clz32`, `min`/`max` (any arity), `sin`, `cos`, `tan`, `asin`, `acos`, `atan`, `atan2`, `exp`, `log`, `log2`, `log10`, `cbrt`, `pow`, and two-argument `hypot`. Also the `Math` and `Number` constants, `Number.isNaN`/`isFinite`, and global `const`s with constant numeric values.
- **Arrays**: elements and `length` of `Float64Array` parameters, plus local typed arrays created with `new T(length)` for `Int8`, `Uint8`, `Uint8Clamped`, `Int16`, `Uint16`, `Int32`, `Uint32`, `Float32`, and `Float64` arrays.
- **SIMD128 auto-vectorization**: canonical unit-stride elementwise TypedArray loops (`f64x2`, `f32x4`, `i32x4`, `i16x8`, `i8x16`) and associative integer reductions (`| 0`, `>>> 0`, `&`, `|`, `^`) are automatically lowered to WebAssembly `v128` SIMD instructions with runtime bounds and 64-bit aliasing guards and a scalar tail loop, preserving bit-identical 0-ULP IEEE-754 parity (floating-point reductions stay scalar to avoid reassociation drift).
- **Not compiled**: strings, objects and plain arrays, `this` and `arguments`, closures and nested functions, `try`/`catch` and `throw`, `async` functions and generators, default/rest/destructuring parameters, reassignable globals (`let`/`var`), and every function in a file that uses `eval` or `with`. A function that calls one of these is not compiled either.

## Compiled Functions and Skip Codes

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

## Semantics

- **Exact results**: compiled code computes what QuickJS computes, bit for bit. This covers `NaN`, infinities, `-0`, `%`, `**`, integer conversions, `Math.round`, and typed-array stores. It also covers the transcendental functions (`Math.sin`, `exp`, `pow`, ...), which run the very libm code QuickJS-NG runs: the wasi-libc of `qjs.wasm`, compiled to a small WebAssembly module that compiled code calls directly, at a few nanoseconds per call. `Config.StrictTranscendentals` leaves every function that uses a transcendental to QuickJS (`SkipTranscendentalStrict`); results are identical either way.
- **Exceptions and `undefined`**: compiled code stops where QuickJS would throw. Examples are `new Float64Array(-1)` (`RangeError`) and reading a `let` before its declaration (`ReferenceError`). It also stops where an out-of-bounds read would produce an observable `undefined`, and on a `NaN` index. A direct call then fails with a `*TrapError` whose `Kind` is `TrapRangeError`, `TrapUninitialized`, or `TrapOutOfBounds`. A bound call is run again from the start by QuickJS (counted in `DeoptBailouts`), so JavaScript sees exactly what QuickJS does: its own exception, the `undefined`, or the property a `NaN` index creates. Out-of-bounds reads used as numbers give `NaN`, and out-of-bounds or fractional-index writes are ignored, as in JavaScript.
- **Array write-back**: arrays are written back all-or-nothing, and only for parameters the function may mutate (`ParamInfo.Mutated`). A call that traps, fails, or is interrupted writes nothing, which is what makes the transparent re-run safe. Views that share memory (overlapping Go slices, or `Float64Array`s over one buffer) alias inside the call exactly as outside.
- **Resource limits**: compiled code runs under its own stack (`Config.MaxWasmStackBytes`) and memory (`InstanceConfig.MaxMemoryBytes`) limits rather than QuickJS's, and it runs tail calls in constant stack. A call can therefore complete in compiled code where QuickJS would run out of stack or memory, or the reverse. Over its limits, a direct call fails with `TrapStackOverflow` or `TrapMemoryLimit`, and a bound call is run again by QuickJS under the runtime's limits.

## Resources, Interruption, and Concurrency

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

## Native-Code Cache

QNGG removes the inline source map emitted by `typescript.Transform` before compiling JavaScript. QuickJS records the mapped positions in its bytecode, then releases the map. Repeated compilation of the same input can reuse cached code. Changing source positions or switching `qngg.WithSourceMaps` can change the bytecode and cause a miss in caches keyed on bytecode. Native frames without QuickJS locations remain unchanged.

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
