# QNGG Benchmarks

This module compares [QNGG](..) (both QuickJS-NG interpretation and [`aot`](../aot) WebAssembly compilation) against [goja](https://github.com/dop251/goja) and [v8go](https://github.com/tommie/v8go) (the maintained fork) on identical JavaScript workloads.

It lives in its own Go module (`benchmarks/go.mod`, pointing at `replace github.com/ironpark/qngg => ../`) so the main `qngg` module stays cgo-free and carries no dependency on `goja` or `v8go`.

## Prerequisites

- **Go 1.27+**
- For the `v8go` rows only: **CGO and Clang 21+** (QNGG and `goja` themselves require no C toolchain)
- Optional: [`benchstat`](https://pkg.go.dev/golang.org/x/perf/cmd/benchstat) for comparing runs (`go install golang.org/x/perf/cmd/benchstat@latest`)

## Running the Benchmarks

From the repository root:

```bash
cd benchmarks
go test -bench . -count 8 | tee results.txt
benchstat results.txt
```

This runs every engine except `v8go`. **The `v8go` rows only build with the `v8go` tag, and run in a test binary of their own.** Linking `v8go` changes how everything else in the process performs: V8's allocator (PartitionAlloc) takes over `malloc` for the whole process, and Wasmtime's parallel Cranelift compilation then contends on its locks. In a binary with `v8go` linked, compiling `qjs.wasm` took 950 ms of wall time and 24 s of CPU instead of 47 ms and 0.8 s, so QNGG's cold-start and `aot` compilation numbers measured next to `v8go` are many times too slow. Run the `v8go` rows separately, selecting them per benchmark (`-bench` matches each `/`-separated level of the name):

```bash
go test -tags v8go -run '^$' -bench '^(BenchmarkNewRuntime|BenchmarkGoCall|BenchmarkConvert)$/^v8go$' -count 8
go test -tags v8go -run '^$' -bench '^(BenchmarkCompute|BenchmarkOctane|BenchmarkSIMDTypedArray|BenchmarkWebTooling|BenchmarkScenario|BenchmarkColdStart)$/./^v8go' -count 8
```

On **macOS**, `v8go`'s bundled `libc++` headers conflict with the Xcode SDK headers unless `-nostdinc++` is passed: prefix the `-tags v8go` commands with `CGO_CXXFLAGS=-nostdinc++`.

To run a single category or workload (for example, only the compute benchmarks or Octane 2.0):

```bash
go test -bench '^BenchmarkCompute$' -count 8
go test -bench '^BenchmarkCompute/Sieve100k' -count 8
go test -bench '^BenchmarkOctane$' -count 8
```

### Web Tooling Benchmark

`BenchmarkWebTooling` runs the 18 workloads of the [V8 Web Tooling Benchmark](https://github.com/v8/web-tooling-benchmark) (acorn, babel, babel-minify, babylon, buble, chai, coffeescript, espree, esprima, jshint, lebab, postcss, prepack, prettier, source-map, terser, typescript, uglify-js). Its webpack bundles total ~80 MB, so they are not committed: build them once (needs `curl`, Node.js and npm; takes well under a minute) into the gitignored `webtooling/dist/`:

```bash
scripts/fetch-web-tooling.sh   # from the repository root
```

The script downloads the pinned upstream commit, checks its SHA-256, runs `npm ci --ignore-scripts` from the upstream lockfile, bundles one standalone script per workload with [webtooling/build/webpack.config.js](webtooling/build/webpack.config.js), verifies every bundle under Node.js against [webtooling/expected.json](webtooling/expected.json), and copies the bundled packages' license files to `webtooling/dist/licenses/` (see [webtooling/THIRD_PARTY_NOTICES.md](webtooling/THIRD_PARTY_NOTICES.md)). Without the bundles, `BenchmarkWebTooling` and `TestWebTooling` skip. Then:

```bash
cd benchmarks
go test -run '^$' -bench '^BenchmarkWebTooling$' -count 3
go test -run '^$' -bench '^BenchmarkWebTooling/acorn/' -count 3
go test -run '^TestWebTooling$' -v   # correctness only: 2 runs per workload and engine
CGO_CXXFLAGS=-nostdinc++ go test -tags v8go -run '^TestWebTooling$/./^v8go$' -v   # the same for v8go
```

`qngg-aot` compiles each multi-megabyte bundle before timing starts, which takes seconds to over a minute per workload; a full `-count 3` run takes about 20 minutes. Package [`webtooling`](webtooling) (`webtooling.Script(name)`, `webtooling.Workloads`) exposes the bundles with their driver for other tools.

### Regenerating `docs/benchmarks.svg`

The animated chart embedded in the root README ([docs/benchmarks.svg](../docs/benchmarks.svg)) is generated automatically by [`benchmarks/cmd/gen-svg`](cmd/gen-svg/main.go) from standard `go test -bench` output:

```bash
# 1. Run benchmarks and regenerate docs/benchmarks.svg in one step (from repo root):
make bench-svg

# 2. Or generate from previously saved go test -bench output (supports multiple -in files):
go -C benchmarks run ./cmd/gen-svg -in results.txt -out ../docs/benchmarks.svg

# 3. Or pipe directly from go test -bench (without the v8go rows):
go -C benchmarks test -bench . -count 3 | \
  go -C benchmarks run ./cmd/gen-svg -out ../docs/benchmarks.svg
```

## Profiling

To see where the time of the Octane suites goes under AOT, run the report generator from the repository root:

```bash
scripts/profile-report.sh                       # all suites
scripts/profile-report.sh '^(Richards|Splay)$'  # selected suites
```

It writes `profile-reports/<date>-<time>/report.md`, with native samples (macOS `sample` or Linux `perf`, resolved through Wasmtime's perf map), guest profiles, and the overhead of profiling, plus the raw artifacts. [docs/profiling.md](../docs/profiling.md) explains how to run it, how to read the report, and why guest profiles are biased. [`cmd/octane-profile`](cmd/octane-profile) takes guest profiles only.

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

## Embedding Scenarios and Cold Start

[scenario_test.go](scenario_test.go) and [coldstart_test.go](coldstart_test.go) measure what Go programs embed a JavaScript engine for, with real libraries, rather than micro-kernels. Inputs are generated deterministically ([scenario_data_test.go](scenario_data_test.go)); every benchmark computes its output on the QuickJS interpreter first and fails if any other engine or mode returns something different (full string or response comparison during warmup, then a length/status check per op).

```bash
go test -run '^$' -bench '^(BenchmarkScenario|BenchmarkColdStart)$' -count 3 -benchmem
```

Vendored libraries ([scenarios/](scenarios)), unmodified from their npm packages, with their licenses next to them:

| File | Package | License | Size |
| --- | --- | --- | --- |
| [scenarios/marked/marked.umd.js](scenarios/marked/marked.umd.js) | `marked@18.4.1` (`lib/marked.umd.js`) | MIT ([LICENSE](scenarios/marked/LICENSE)) | 59.7 KB |
| [scenarios/handlebars/handlebars.js](scenarios/handlebars/handlebars.js) | `handlebars@4.7.10` (`dist/handlebars.js`) | MIT ([LICENSE](scenarios/handlebars/LICENSE)) | 215.9 KB |

**`BenchmarkScenario/*`** — steady-state throughput: the code is loaded once, warmed up (≥ 300 ms or 2,000 calls, so V8's JIT and `aot` tier-up settle), and each op is one call from Go. QNGG variants: `qngg` (interpreter), `qngg-aot` (whole script through `aot.EvalBaseline`), `qngg-aot-tierup` (`aot.WithAOT()` hot-function tier-up, which also covers functions created at run time such as Handlebars' compiled templates). Arguments are converted the idiomatic way per engine: directly for QNGG (`Value.CallAs`) and goja (`vm.ToValue`/`ExportTo`), through JSON for v8go.

| Scenario | What one op does |
| --- | --- |
| `JSONRoundTrip` | Go passes a 535 KB JSON string (600 users with nested addresses/orders/items); JS `JSON.parse`s it, filters, aggregates per city, maps and sorts users, and returns a 95 KB `JSON.stringify` report |
| `Template` | Handlebars renders a 50 KB product page (layout, partial with hash args, `each`/`if`/`unless`/`with`, `@index`, `../`, custom helpers, escaping of `<>&"'`, triple-stash) from a Go `map[string]any`; the template is compiled once at load |
| `Markdown` | marked renders a 39 KB GFM document (headings, inline markup, nested lists, fenced code, tables, block quotes) to 52 KB of HTML |
| `RequestHandler` | Go calls `handle(req)` with a request struct; JS routes it with regexps, rate-limits via Go `checkRate`, looks up a user via Go `lookupUser` (struct → object), parses and validates a JSON body (regex SKU/email checks), logs via Go `log`, and returns a response struct to Go. Ops cycle through 8 requests (200/201/400/401/404/422 paths) |
| `TypeScript/transpile` | `typescript.Transpile` of a 35 KB TypeScript script (enums, generics, abstract classes, parameter properties, `#private`, type guards, optional chaining). QNGG-only: the transpiler is the native-Go TypeScript 7 port and does not run inside any JS engine, so its cost would be identical in front of goja or v8go, and those have no built-in TypeScript support (running `typescript.js` in them is impractical). The output is checked to run with the same result on QuickJS and V8 |

**`BenchmarkColdStart/*`** — first-result latency of a short-lived embedding. Every op creates a runtime, loads the script, calls `run(input)` from Go, converts the result and closes everything (RSS stays flat over thousands of ops). `Marked` = the marked library + one render of 2.7 KB of Markdown; `Small` = a 4-line function. QNGG's QuickJS module is compiled once per process and reused, except in the `*-process` variants.

| Variant | Cold path per op |
| --- | --- |
| `qngg` | `qngg.New` → `Eval` → call → `Close` |
| `qngg-program` | as `qngg` but runs a `qngg.Compile`d `*Program` (no parsing) |
| `qngg-snapshot` | `Snapshot.New` from a snapshot taken after loading the script → call → `Close` |
| `qngg-pool-reset` | `Pool` of 1 with `WithSnapshotReset`: reuses the runtime but restores its heap per `Do` (isolation without a new runtime) |
| `qngg-aot` | `aot.EvalBaseline` with no cache: native compilation in every op |
| `qngg-aot-memcache` | `aot.EvalBaseline` with a warm shared `qngg.NewMemoryCache()` (asserted cache hit) |
| `qngg-aot-memcache-norejit` | same with `BaselineConfig.DisableRegExpJIT` |
| `qngg-process`, `qngg-aot-process` | a new process each op: `WithDisableBuildCache` + a freshly opened warm `qngg.NewDirCache` for QuickJS (and the script's `aot` code) |
| `goja`, `goja-program` | `goja.New` + `RunString`, or `RunProgram` of a `goja.Compile`d program |
| `v8go`, `v8go-codecache` | new isolate + context + `RunScript`, or `CompileUnboundScript` with a V8 code cache |

### Results

Medians of `-count 3 -benchmem` on an **Apple M5 Ultra** (`darwin/arm64`, Go 1.27.4). The machine was shared with other benchmark jobs (load average 14 → 23 during the run), so absolute numbers are noisier than the tables above; run-to-run spread was mostly within ±5%.

Steady-state scenarios (time per op; ratios < 1 mean faster than `qngg`):

| Scenario | `qngg` | `qngg-aot` | `qngg-aot-tierup` | goja | v8go | aot / qngg | goja / qngg | qngg / v8go |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| `JSONRoundTrip` | 7.06 ms | 7.10 ms | 7.19 ms | 9.32 ms | **1.24 ms** | 1.01 | 1.32 | 5.7× slower |
| `Template` | 3.76 ms | 3.40 ms | 3.48 ms | 7.33 ms | **0.37 ms** | 0.90 | 1.95 | 10.3× slower |
| `Markdown` | 165 ms | 60.8 ms | 65.3 ms | 82.6 ms | **1.15 ms** | 0.37 | 0.50 | 144× slower |
| `RequestHandler` (per request) | 13.6 µs | 12.8 µs | 13.0 µs | 43.0 µs | **10.2 µs** | 0.94 | 3.16 | 1.33× slower |
| `TypeScript/transpile` (35 KB) | 5.22 ms | — | — | — | — | — | — | — |

Go heap per op (`-benchmem`; excludes Wasm linear memory and V8's heap): QNGG stays at 3–14 allocs (the result string plus conversions) where goja allocates 108k–392k objects and 7.8–205 MB per op.

Cold start (time to first result, everything created and closed per op):

| Variant | `Marked` | `Small` |
| --- | --- | --- |
| `qngg` | 9.28 ms | 62.6 µs |
| `qngg-program` | 5.53 ms | 58.3 µs |
| `qngg-snapshot` | 2.66 ms | 64.0 µs |
| `qngg-pool-reset` (reuse) | **2.52 ms** | **10.2 µs** |
| `qngg-aot` (no cache) | 2.17 s | 10.7 ms |
| `qngg-aot-memcache` | 215 ms | 238 µs |
| `qngg-aot-memcache-norejit` | 13.9 ms | 206 µs |
| `qngg-process` | 11.6 ms | 1.65 ms |
| `qngg-aot-process` | 217 ms | 2.09 ms |
| `goja` | 14.6 ms | 15.6 µs |
| `goja-program` | 9.60 ms | 10.1 µs |
| `v8go` | 14.6 ms | 562 µs |
| `v8go-codecache` | 13.7 ms | 595 µs |

Takeaways:

- **Host-call/conversion-heavy work** (`RequestHandler`) is where QNGG is closest to V8 (1.3×) and 3.2× faster than goja; `aot` barely matters because the time is in Go↔JS crossings and conversions, not JS code.
- **Builtin-heavy work** (`JSONRoundTrip`) runs in QuickJS's C `JSON` code, so `aot` cannot help; QNGG beats goja by 1.3×, V8 is 5.7× faster.
- **Template rendering**: QNGG is 2× faster than goja. `aot` gains only ~10%: Handlebars' compiled templates are created with `new Function` after `EvalBaseline` ran, and tier-up compiles them without a large win.
- **Markdown** is regex-bound: interpreted QNGG is 2× slower than goja (see the anchored-regex note below), while `aot`'s RegExp JIT makes it 2.7× faster than the interpreter and 1.36× faster than goja.
- **Cold start of a mid-size library**: interpreted QNGG gets the first result 1.6× sooner than goja and V8; a `Snapshot` (2.7 ms) or `Pool` with `WithSnapshotReset` (2.5 ms) makes it 3.5× faster still. For tiny scripts goja's 16 µs beats QNGG's 63 µs (V8: 562 µs), and `Pool` reuse brings QNGG to 10 µs.
- **`aot` is a poor fit for short-lived runtimes today**: compiling marked takes 2.2 s; a warm cache cuts that to 215 ms, which is still 23× the interpreter because the RegExp JIT recompiles the library's hot patterns (threshold 2 executions, synchronously) in every new runtime and its code is not stored in `qngg.Cache`. With `DisableRegExpJIT` a warm-cache cold start is 13.9 ms (1.5× the interpreter). Use `aot` for long-lived runtimes or pools, and prefer snapshots for cold starts.
- **Anchored regexps are O(length) on failure in QuickJS**: `re.exec(s)` with `/^ {0,3}(?:#|>)/` on a 76 KB string scans the whole string when it does not match at 0, so marked's lexer (which re-tests `^`-anchored rules against the remaining source) is quadratic in document size on the interpreter (6 KB: 7 ms, 39 KB: 165 ms, 77 KB: 600 ms; goja: 8 / 74 / 197 ms). Repro: `let s = "x".repeat(76000), n = 0; const re = /^ {0,3}(?:#|>)/; while (s.length) { re.exec(s); s = s.substring(20); n++ }` takes ~690 ms in QNGG vs ~1 ms when the pattern matches.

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
