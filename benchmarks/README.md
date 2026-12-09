# QNGG Benchmarks

This module compares [QNGG](..) (both QuickJS-NG interpretation and [`aot`](../aot) WebAssembly compilation) against [goja](https://github.com/dop251/goja) and [v8go](https://github.com/tommie/v8go) (the maintained fork) on identical JavaScript workloads.

It lives in its own Go module (`benchmarks/go.mod`, pointing at `replace github.com/ironpark/qngg => ../`) so the main `qngg` module stays cgo-free and carries no dependency on `goja` or `v8go`.

## Prerequisites

- **Go 1.27+**
- **CGO and Clang 21+** (required by `v8go`; QNGG and `goja` themselves require no C toolchain)
- Optional: [`benchstat`](https://pkg.go.dev/golang.org/x/perf/cmd/benchstat) for comparing runs (`go install golang.org/x/perf/cmd/benchstat@latest`)

## Running the Benchmarks

From the repository root:

```bash
cd benchmarks
go test -bench . -count 8 | tee results.txt
benchstat results.txt
```

On **macOS**, `v8go`'s bundled `libc++` headers conflict with the Xcode SDK headers unless `-nostdinc++` is passed:

```bash
cd benchmarks
CGO_CXXFLAGS=-nostdinc++ go test -bench . -count 8 | tee results.txt
benchstat results.txt
```

To run a single category or workload (for example, only the compute benchmarks or Octane 2.0):

```bash
CGO_CXXFLAGS=-nostdinc++ go test -bench '^BenchmarkCompute$' -count 8
CGO_CXXFLAGS=-nostdinc++ go test -bench '^BenchmarkCompute/Sieve100k' -count 8
CGO_CXXFLAGS=-nostdinc++ go test -bench '^BenchmarkOctane$' -count 8
```

## Workloads

All benchmarks live in [bench_test.go](bench_test.go) and [octane_test.go](octane_test.go):

| Benchmark | What It Measures | Variants |
| --- | --- | --- |
| `BenchmarkNewRuntime` | Create a fresh runtime, evaluate `1 + 1`, and close it (per-request sandbox cost, warm module cache) | `qngg`, `goja`, `v8go` |
| `BenchmarkQNGGFirstRuntime` | First runtime in a process: compiling `qjs.wasm` from scratch vs. loading from `Config.CacheDir` | `compile`, `cachedir` |
| `BenchmarkCompute/Factorial` | 100,000 × recursive `factorial(10)` | `qngg`, `qngg-nointerrupt`, `qngg-aot`, `qngg-aot-nointerrupt`, `goja`, `v8go` |
| `BenchmarkCompute/Sieve100k` | Prime sieve up to 100,000 using `new Uint8Array(n + 1)` | same 6 variants |
| `BenchmarkCompute/Fib30` | Recursive `fib(30)` | same 6 variants |
| `BenchmarkCompute/FloatMath100k` | 100,000-iteration loop of `Math.sqrt`, `Math.floor`, `Math.abs`, and `%` | same 6 variants |
| `BenchmarkCompute/Trig100k` | 100,000-iteration loop of `Math.sin`, `Math.cos`, `Math.pow`, and `Math.log` | same 6 variants |
| `BenchmarkGoCall` | 10,000 calls from JavaScript into a Go `add(a, b)` callback | `qngg` (typed reflection), `qngg-function` (`qngg.Function`), `goja`, `v8go` |
| `BenchmarkConvert` | Pass a nested Go `order` struct into JavaScript, transform it, and read back a `map[string]any` | `qngg`, `goja`, `v8go` (via JSON) |
| `BenchmarkOctane/*` | Official [Octane 2.0](https://github.com/chromium/octane) core 8 suites (`Richards`, `DeltaBlue`, `Crypto`, `RayTrace`, `EarleyBoyer`, `RegExp`, `Splay`, `NavierStokes`) | `qngg`, `qngg-aot` (Baseline + Shape IC), `goja`, `v8go` |

## Latest Results

Medians of 8 runs (`-count 8`) on an **Apple M5 Ultra** (macOS, `darwin/arm64`, Go 1.27.4, Apple clang 21.0.0). For `QNGG (aot)`, each cell shows `interruptible (DisableInterruption)` for direct `Func.CallFloat64` calls:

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

### Octane 2.0 (Core 8, Dynamic JS)

Official unmodified [Octane 2.0](https://github.com/chromium/octane) core suites (objects, closures, GC, RegExp, dynamic dispatch), comparing QuickJS-NG (`qngg`), shared-memory Baseline AOT with local `i32`/`f64` unboxing + direct AOT→AOT calls + 4-way Shape/Global IC + Tier 1.5 feedback-guided guarded small-method inlining & speculative numeric unboxing (`qngg-aot` via `aot.EvalBaseline`), `goja`, and `v8go` on an **Apple M5 Ultra** (`darwin/arm64`, `-benchtime=500ms -count=3` medians, `ms` or `µs` per full suite iteration):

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

### Tier 2 Shared-Memory Dispatch & Baseline Caching

In the main module (`go test -run '^$' -bench 'BenchmarkBindCallOverhead|BenchmarkBindLargeFloat64Array|BenchmarkBaselineCacheHitVsCold' ./aot`, Apple M5 Ultra):

- **Tier 2 JS→AOT call overhead (`BindConfig{SharedMemory: true, TrustedBindings: true}`)**: drops from **521–1,557 ns/call** (isolated Go-boundary `Trusted`) to **25.6–28.0 ns/call** (**20×–57×** lower overhead, faster than QuickJS even on 1-instruction functions like `add(a, b)` and `first(arr)`).
- **Zero-copy 10,000-element `Float64Array` kernel (`BenchmarkBindLargeFloat64Array`)**: QuickJS `339 µs` | `TrustedCopy` `37.9 µs` | **`SharedZeroCopy` `10.2 µs`** (**3.7×** faster than staging-copy Tier 2, **33.3×** faster than QuickJS).
- **Baseline disk cache (`BenchmarkBaselineCacheHitVsCold`, Octane `richards.js`)**: `ColdCompile` `33.3 ms` → **`WarmDirCache` `1.57 ms`** (**21.3×** faster load & eval).

First-runtime startup (`BenchmarkQNGGFirstRuntime`):

| Mode | Median |
| --- | --- |
| `compile` (first process compiling `qjs.wasm`) | 915 ms |
| `cachedir` (subsequent process loading from `Config.CacheDir`) | 0.61 ms |

## Methodology Notes

- **Exactness checks**: every compute benchmark computes the reference result on QuickJS first. `qngg-aot` is asserted bit-identical (`got == want`) on all five workloads including `Trig100k` (because `aot` calls QuickJS-NG's own `wasi-libc` via `libm.wasm`). `goja` and `v8go` are checked for exact equality on integer/exact workloads and within `1e-6` on `Trig100k`, where V8/Go `libm` implementations differ in the last ULPs.
- **Interruption**: QNGG's default QuickJS interrupt handler adds virtually zero compute overhead (`qngg` vs. `qngg-nointerrupt` are within noise). `aot` uses Wasmtime epoch interruption by default; the parenthesized numbers show `aot.Config{DisableInterruption: true}`, where the biggest difference appears in tight loops (`FloatMath100k`, `Sieve100k`).
- **`v8go` conversions**: `v8go` has no reflection-based Go struct/map converter, so `BenchmarkConvert/v8go` marshals/unmarshals through JSON (`encoding/json` + `v8.JSONParse` / `v8.JSONStringify`), which is the idiomatic `v8go` pattern.
- **Octane 2.0 scripts**: [octane/](octane) contains unmodified upstream scripts from [chromium/octane](https://github.com/chromium/octane) (see [octane/LICENSE](octane/LICENSE)). Each suite runs `BenchmarkSuite.ResetRNG()` and `Setup()` before timing, one full iteration of the suite's benchmark function(s) per `b.Loop()`, and `TearDown()` in cleanup to verify invariants. Because QNGG's `rt.Eval` enforces strict mode while Octane relies on classic sloppy script semantics (implicit globals and legacy octal escapes in `earley-boyer.js`), `BenchmarkOctane/*/qngg` loads the script via indirect `globalThis.eval` so all three engines execute identical non-strict code.
- **Memory metrics**: Go's `-benchmem` counts only Go heap allocations and does not include V8's C++ heap or QNGG/AOT WebAssembly linear memory.

## Other Benchmarks in This Repository

The main module contains additional microbenchmarks that do not require `goja` or `v8go` (and run with `CGO_ENABLED=0`):

```bash
# Runtime lifecycle, Wasm boundary call, struct/value conversions, strict interruption
go test -run '^$' -bench . -count 6 .

# Runtime.Snapshot / Runtime.Restore / Pool WithSnapshotReset
go test -run '^$' -bench BenchmarkSnapshotRestore -count 6 .

# AOT vs. QuickJS interpreter and 100k Float64Array slice transfer (DotProduct100k)
go test -run '^$' -bench BenchmarkAOTVsInterpreter -benchtime 200ms -count 6 ./aot

# Per-call overhead of aot.Load / Module.Bind (Default vs. Trusted vs. SharedMemory) & 10k Float64Array zero-copy
go test -run '^$' -bench 'BenchmarkBindCallOverhead|BenchmarkBindLargeFloat64Array' -count 6 ./aot

# Baseline AOT cold compile vs. warm DirCache load+eval (Octane richards.js)
go test -run '^$' -bench BenchmarkBaselineCacheHitVsCold -count 6 ./aot

# TypeScript transpilation and EvalFile
go test -run '^$' -bench . -count 6 ./typescript
```
