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

### Web Tooling Benchmark

`BenchmarkWebTooling` runs the 18 workloads of the [V8 Web Tooling Benchmark](https://github.com/v8/web-tooling-benchmark) (acorn, babel, babel-minify, babylon, buble, chai, coffeescript, espree, esprima, jshint, lebab, postcss, prepack, prettier, source-map, terser, typescript, uglify-js). Its webpack bundles total ~80 MB, so they are not committed: build them once (needs `curl`, Node.js and npm; takes well under a minute) into the gitignored `webtooling/dist/`:

```bash
scripts/fetch-web-tooling.sh   # from the repository root
```

The script downloads the pinned upstream commit, checks its SHA-256, runs `npm ci --ignore-scripts` from the upstream lockfile, bundles one standalone script per workload with [webtooling/build/webpack.config.js](webtooling/build/webpack.config.js), verifies every bundle under Node.js against [webtooling/expected.json](webtooling/expected.json), and copies the bundled packages' license files to `webtooling/dist/licenses/` (see [webtooling/THIRD_PARTY_NOTICES.md](webtooling/THIRD_PARTY_NOTICES.md)). Without the bundles, `BenchmarkWebTooling` and `TestWebTooling` skip. Then:

```bash
cd benchmarks
CGO_CXXFLAGS=-nostdinc++ go test -run '^$' -bench '^BenchmarkWebTooling$' -count 3
CGO_CXXFLAGS=-nostdinc++ go test -run '^$' -bench '^BenchmarkWebTooling/acorn/' -count 3
CGO_CXXFLAGS=-nostdinc++ go test -run '^TestWebTooling$' -v   # correctness only: 2 runs per workload and engine
```

`qngg-aot` compiles each multi-megabyte bundle before timing starts, which takes seconds to over a minute per workload; a full `-count 3` run takes about 20 minutes. Package [`webtooling`](webtooling) (`webtooling.Script(name)`, `webtooling.Workloads`) exposes the bundles with their driver for other tools.

### Regenerating `docs/benchmarks.svg`

The animated chart embedded in the root README ([docs/benchmarks.svg](../docs/benchmarks.svg)) is generated automatically by [`benchmarks/cmd/gen-svg`](cmd/gen-svg/main.go) from standard `go test -bench` output:

```bash
# 1. Run benchmarks and regenerate docs/benchmarks.svg in one step (from repo root):
make bench-svg

# 2. Or generate from previously saved go test -bench output (supports multiple -in files):
go -C benchmarks run ./cmd/gen-svg -in results.txt -out ../docs/benchmarks.svg

# 3. Or pipe directly from go test -bench:
CGO_CXXFLAGS=-nostdinc++ go -C benchmarks test -bench . -count 3 | \
  go -C benchmarks run ./cmd/gen-svg -out ../docs/benchmarks.svg
```

## Workloads

All benchmarks live in [bench_test.go](bench_test.go), [octane_test.go](octane_test.go), [webtooling_test.go](webtooling_test.go), and [simd_bench_test.go](simd_bench_test.go):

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
| `BenchmarkOctane/*` | Official [Octane 2.0](https://github.com/chromium/octane) core 8 suites (`Richards`, `DeltaBlue`, `Crypto`, `RayTrace`, `EarleyBoyer`, `RegExp`, `Splay`, `NavierStokes`) | `qngg`, `qngg-aot` (Tier 1/1.5 + RegExp JIT), `goja`, `v8go` |
| `BenchmarkSIMD/*` | 16,384-element × 64-rep TypedArray numeric kernels (`F64Saxpy16k`, `F32Add16k`, `I32Add16k`, `I32Sum16k`) | `qngg`, `qngg-aot` (Tier 2 SIMD128), `qngg-aot-nointerrupt`, `goja`, `v8go` |
| `BenchmarkWebTooling/*` | [V8 Web Tooling Benchmark](https://github.com/v8/web-tooling-benchmark) workloads (`acorn`, `babel`, `prettier`, `typescript`, ... 18 in total; bundles built by `scripts/fetch-web-tooling.sh`) | `qngg`, `qngg-aot`, `goja`, `v8go` |

## Latest Results

Medians (`-benchtime=500ms -count=3`; `DeltaBlue`/`RayTrace` `-benchtime=1s`) on an **Apple M5 Ultra** (macOS, `darwin/arm64`, Go 1.27.4, Apple clang 21.0.0). For `QNGG (aot)`, each cell shows `interruptible (DisableInterruption)` for direct `Func.CallFloat64` calls:

| Workload | QNGG | QNGG (`aot`) | goja | v8go |
| --- | --- | --- | --- | --- |
| New runtime, run `1 + 1`, close | 47.9 µs | — | **1.5 µs** | 542 µs |
| 10,000 calls from JavaScript into a Go function | 2.84 ms typed, 2.86 ms `Function` | — | **2.80 ms** | 13.3 ms |
| Go struct → JavaScript function → Go map | **4.31 µs** | — | 4.52 µs | 5.12 µs (through JSON) |
| Compute: `Factorial` (100,000 × recursive `factorial(10)`) | 25.7 ms | **1.42 ms** (**0.95 ms**) | 68.6 ms | 1.79 ms |
| Compute: `Sieve100k` (`Uint8Array` prime sieve) | 6.19 ms | **0.25 ms** (**0.22 ms**) | 17.5 ms | 0.30 ms |
| Compute: `Fib30` (recursive Fibonacci) | 85.4 ms | **3.80 ms** (3.75 ms) | 164 ms | 4.79 ms |
| Compute: `FloatMath100k` (`Math.sqrt`/`floor`/`abs` and `%`) | 7.89 ms | **0.069 ms** (**0.068 ms**) | 25.8 ms | 0.071 ms |
| Compute: `Trig100k` (`Math.sin`/`cos`/`pow`/`log`, 0-ULP `libm`) | 11.6 ms | 4.10 ms (3.94 ms) | 41.9 ms | **1.54 ms** |
| Compute: `Trig100k` (`aot.WithFastMath()`, ≤ 2–4 ULP) | — | **0.70 ms** (**0.68 ms**) | — | 1.54 ms |

### Octane 2.0 (Core 8, Dynamic JS)

Official unmodified [Octane 2.0](https://github.com/chromium/octane) core suites (objects, closures, GC, RegExp, dynamic dispatch), comparing QuickJS-NG with inline-property slab allocator, closure fast-shape, & C-level RegExp fast paths (`qngg`), Tier 1/1.5 shared-memory Baseline AOT with `specI32` interval range proofs + no-alias BCE + field store-sinking + `instanceof` IC + fused object literals + escape analysis/scalar replacement + C builtin intrinsics + 2–4-way poly direct Wasm call ABI + Teddy SIMD128 RegExp JIT (`qngg-aot` via `aot.EvalBaseline`), `goja`, and `v8go` on an **Apple M5 Ultra** (`darwin/arm64`, `-count=3` medians, `ms` or `µs` per full suite iteration):

| Suite | QNGG | QNGG (`aot` Baseline) | goja | v8go | `aot` vs. QNGG | `aot` vs. goja |
| --- | --- | --- | --- | --- | --- | --- |
| `Richards` | 2.60 ms | **548 µs** | 6.77 ms | **56.0 µs** | **4.75×** | **12.4×** |
| `DeltaBlue` | 4.76 ms | **1.16 ms** | 12.2 ms | **30.4 µs** | **4.09×** | **10.5×** |
| `Crypto` | 75.9 ms | **6.97 ms** | 365 ms | **1.04 ms** | **10.89×** | **52.3×** |
| `RayTrace` | 28.4 ms | **7.49 ms** | 114 ms | **292 µs** | **3.80×** | **15.2×** |
| `EarleyBoyer` | 83.0 ms | **27.5 ms** | 220 ms | **1.75 ms** | **3.02×** | **8.0×** |
| `RegExp` | 90.7 ms | **16.6 ms** | 193 ms | **3.48 ms** | **5.45×** | **11.6×** |
| `Splay` | 1.33 ms | **742 µs** | 3.54 ms | **106 µs** | **1.79×** | **4.8×** |
| `NavierStokes` | 35.1 ms | **3.33 ms** | 256 ms | **1.82 ms** | **10.53×** | **76.9×** |

Geometric mean across all 8 Octane 2.0 suites: **QNGG (`aot` Baseline + Tier 1.5 + RegExp JIT) is 4.73× faster than QuickJS-NG and 15.6× faster than `goja`** (interpreter-only QNGG is `3.30×` faster than `goja`; V8 is `~9.4×` faster than QNGG `aot`).

### Web Tooling Benchmark

The 18 [V8 Web Tooling Benchmark](https://github.com/v8/web-tooling-benchmark) workloads (parsers, transpilers, minifiers, formatters and linters run on real libraries; `BenchmarkWebTooling`) on an **Apple M5 Ultra** (`darwin/arm64`, default `-benchtime`, `-count=3` medians per run of the workload after one warm-up run, measured while other jobs kept the load average at ~20–35). `skip` marks a `qngg-aot` baseline compiler bug (see `webToolingSkip` in [webtooling_test.go](webtooling_test.go)):

| Workload | QNGG | QNGG (`aot` Baseline) | goja | v8go | `aot` vs. QNGG | QNGG vs. goja |
| --- | --- | --- | --- | --- | --- | --- |
| `acorn` | 868 ms | **475 ms** | 2.22 s | **19.8 ms** | **1.83×** | 2.56× |
| `babel` | 342 ms | skip | 1.11 s | **24.4 ms** | — | 3.24× |
| `babel-minify` | **265 ms** | 289 ms | 706 ms | **22.4 ms** | 0.92× | 2.66× |
| `babylon` | 570 ms | **383 ms** | 1.53 s | **19.3 ms** | **1.49×** | 2.69× |
| `buble` | **291 ms** | 337 ms | 704 ms | **33.5 ms** | 0.86× | 2.42× |
| `chai` | 203 ms | **158 ms** | 606 ms | **14.3 ms** | **1.28×** | 2.98× |
| `coffeescript` | 6.25 s | **721 ms** | 3.81 s | **26.8 ms** | **8.67×** | 0.61× |
| `espree` | 1.11 s | **536 ms** | 2.34 s | **18.0 ms** | **2.06×** | 2.12× |
| `esprima` | 696 ms | **464 ms** | 1.83 s | **20.2 ms** | **1.50×** | 2.63× |
| `jshint` | 275 ms | skip | 1.06 s | **16.2 ms** | — | 3.86× |
| `lebab` | 352 ms | skip | 844 ms | **18.9 ms** | — | 2.40× |
| `postcss` | 347 ms | **274 ms** | 1.31 s | **33.9 ms** | **1.26×** | 3.79× |
| `prepack` | 297 ms | skip | 848 ms | **25.2 ms** | — | 2.85× |
| `prettier` | 492 ms | skip | 1.24 s | **25.8 ms** | — | 2.51× |
| `source-map` | 378 ms | **233 ms** | 1.02 s | **26.3 ms** | **1.62×** | 2.71× |
| `terser` | 131 ms | skip | 270 ms | **8.8 ms** | — | 2.06× |
| `typescript` | 241 ms | skip | 645 ms | **18.3 ms** | — | 2.68× |
| `uglify-js` | 426 ms | skip | 913 ms | **31.7 ms** | — | 2.14× |

Geometric means: interpreter-only QNGG is **2.47× faster than `goja`** across all 18 workloads (V8 is ~20× faster than QNGG). On the 10 workloads `aot` compiles correctly, QNGG `aot` is **1.65× faster than QuickJS-NG** (V8 is ~15.7× faster than QNGG `aot`).

### Tier 2 Wasm SIMD128 Auto-Vectorization (`v128`)

Tier 2 automatically vectorizes unit-stride TypedArray elementwise loops (`f64x2`, `f32x4`, `i32x4`, `i16x8`, `i8x16`) and associative integer reductions while preserving **0-ULP bit-identical IEEE-754 parity** with QuickJS-NG (also promoted automatically under `aot.WithAOT()` / `aot.EvalBaseline`; Apple M5 Ultra, `n = 16,384 × 64` reps, `-benchtime=500ms`):

| Kernel (`go test -run '^$' -bench '^BenchmarkSIMDKernels' ./aot`) | Tier 2 SIMD128 | Throughput | Speedup vs. Scalar Tier 2 |
| --- | --- | --- | --- |
| `SharedMemory/F64_SAXPY` (`f64x2`) | **170.6 µs** | 49.2 GB/s | **5.3×** |
| `SharedMemory/F64_Add` (`f64x2`) | **208.5 µs** | 40.2 GB/s | **4.8×** |
| `SharedMemory/F64_Scale` (`f64x2`) | **148.2 µs** | 56.6 GB/s | **5.1×** |
| `DirectAOT/f32_add` (`f32x4`) | **106.0 µs** | 39.6 GB/s | **9.3×** |
| `DirectAOT/i32_add` (`i32x4`) | **106.4 µs** | 39.4 GB/s | **12.2×** |
| `DirectAOT/i32_sum` (`i32x4` reduction) | **130.9 µs** | 32.1 GB/s | **28.9×** |
| `DirectAOT/i32_imul_dot` (`i32x4` reduction) | **134.3 µs** | 31.2 GB/s | **31.4×** |
| `DirectAOT/u8_xor` (`i8x16`) | **20.6 µs** | 51.0 GB/s | **81.2×** |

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
- **Web Tooling Benchmark**: one op is one call of the unmodified upstream workload's `fn` (one Benchmark.js "run"), driven by [webtooling/driver.js](webtooling/driver.js) instead of Benchmark.js, after one untimed warm-up run (the first run fills inline caches and triggers `qngg-aot` speculative recompilation, which made it several times slower than later runs). The bundles are loaded the same way as Octane (sloppy mode; indirect `globalThis.eval` for `qngg`, `aot.EvalBaseline` with `NonStrict` and raised `CompileLimits` for `qngg-aot`) with a 256 KiB QuickJS stack, since esprima's parser overflows the 96 KiB default. `tearDown` verifies a summary of the first result (token/AST node counts, hashes of the generated code) against the Node.js reference and that the last result matches it. `babel` (`@babel/standalone` 7.0.0-beta.32) re-inserts its cached helpers on each run, so its output and run time grow slowly (~0.3% per run) as in upstream; only its first result is verified.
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

# Tier 2 Wasm SIMD128 TypedArray kernels (Float64/Float32/Int32/Uint8)
go test -run '^$' -bench '^BenchmarkSIMD' -benchtime 500ms ./aot

# TypeScript transpilation and EvalFile
go test -run '^$' -bench . -count 6 ./typescript
```
