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

Medians of `-count 3 -benchmem` on an **Apple M5 Ultra** (`darwin/arm64`, Go 1.27.4, load average 3–20 from other jobs; run-to-run spread mostly within ±5%; `aot` rows re-measured for v0.11.0 at load 3–9). `aot` rows use the default compiler (MIR, see [docs/aot.md](../docs/aot.md)).

Steady-state scenarios (time per op; ratios < 1 mean faster than `qngg`):

| Scenario | `qngg` | `qngg-aot` | `qngg-aot-tierup` | goja | v8go | aot / qngg | goja / qngg | qngg / v8go |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| `JSONRoundTrip` | 7.54 ms | 6.53 ms | 6.68 ms | 7.36 ms | **1.17 ms** | 0.87 | 0.98 | 6.4× slower |
| `Template` | 3.23 ms | 2.65 ms | 2.62 ms | 5.61 ms | **0.34 ms** | 0.82 | 1.74 | 9.5× slower |
| `Markdown` | 16.9 ms | 12.2 ms | 12.3 ms | 52.1 ms | **0.99 ms** | 0.72 | 3.08 | 17× slower |
| `RequestHandler` (per request) | 12.2 µs | 11.5 µs | 11.5 µs | 17.9 µs | **7.66 µs** | 0.94 | 1.47 | 1.59× slower |
| `TypeScript/transpile` (35 KB) | 3.41 ms | — | — | — | — | — | — | — |

Go heap per op (`-benchmem`; excludes Wasm linear memory and V8's heap): QNGG stays at 3–14 allocs (the result string plus conversions) where goja allocates 108k–392k objects and 7.8–205 MB per op.

Cold start (time to first result, everything created and closed per op):

| Variant | `Marked` | `Small` |
| --- | --- | --- |
| `qngg` | 6.84 ms | 69.6 µs |
| `qngg-program` | 3.82 ms | 61.6 µs |
| `qngg-snapshot` | 1.41 ms | 61.9 µs |
| `qngg-pool-reset` (reuse) | **1.37 ms** | 11.1 µs |
| `qngg-aot` (no cache) | 545 ms | 1.65 ms |
| `qngg-aot-memcache` | 10.3 ms | 198 µs |
| `qngg-aot-memcache-norejit` | 10.2 ms | 200 µs |
| `qngg-process` | 10.8 ms | 1.37 ms |
| `qngg-aot-process` | 12.5 ms | 1.52 ms |
| `goja` | 10.6 ms | 10.1 µs |
| `goja-program` | 7.42 ms | **5.54 µs** |
| `v8go` | 12.7 ms | 492 µs |
| `v8go-codecache` | 11.7 ms | 497 µs |

Takeaways:

- **Host-call/conversion-heavy work** (`RequestHandler`) is where QNGG is closest to V8 (1.6×) and 1.5× faster than goja; `aot` barely matters because the time is in Go↔JS crossings and conversions, not JS code.
- **Builtin-heavy work** (`JSONRoundTrip`) runs in QuickJS's C `JSON` code, so `aot` barely helps (13%); QNGG runs at goja's speed, V8 is 6.4× faster.
- **Template rendering**: QNGG is 1.7× faster than goja. `aot` gains ~18%: Handlebars' compiled templates are created with `new Function` after `EvalBaseline` ran, and tier-up compiles them without a large win.
- **Markdown** is regex-bound: interpreted QNGG is 3× faster than goja, and `aot`'s RegExp JIT takes another 32% off. `^`-anchored regexps without the `m` flag only try position 0, so marked's lexer, which re-tests anchored rules against the remaining source, is linear in document size.
- **Cold start of a mid-size library**: interpreted QNGG gets the first result 1.5× sooner than goja and 1.8× sooner than V8; a `Snapshot` (1.41 ms) or `Pool` with `WithSnapshotReset` (1.37 ms) makes it 5× faster still. For tiny scripts goja's 10 µs beats QNGG's 70 µs (V8: 492 µs), and `Pool` reuse brings QNGG to 11 µs.
- **`aot` with a warm cache starts almost like the interpreter**: compiling marked takes 545 ms, while a warm `qngg.Cache` cuts that to 10.3 ms (1.5× the interpreter) and a new process with a warm `NewDirCache` to 12.5 ms. Compiled RegExp JIT modules are shared across runtimes and stored in the cache, and cold patterns compile in the background, so the RegExp JIT no longer adds to cold starts (`-norejit` is within noise). Without a cache, prefer the interpreter or snapshots for short-lived runtimes.

## Latest Results

Medians (`-benchtime=500ms -count=3`; Octane `-benchtime=2s`) on an **Apple M5 Ultra** (macOS, `darwin/arm64`, Go 1.27.4, Apple clang 21.0.0). For `QNGG (aot)`, each cell shows `interruptible (DisableInterruption)` for direct `Func.CallFloat64` calls:

| Workload | QNGG | QNGG (`aot`) | goja | v8go |
| --- | --- | --- | --- | --- |
| New runtime, run `1 + 1`, close | 48.2 µs | — | **1.3 µs** | 510 µs |
| 10,000 calls from JavaScript into a Go function | **1.07 ms** typed, 1.22 ms `Function` | — | 2.75 ms | 12.6 ms |
| Go struct → JavaScript function → Go map | 4.40 µs | — | **4.15 µs** | 4.84 µs (through JSON) |
| Compute: `Factorial` (100,000 × recursive `factorial(10)`) | 24.1 ms | **1.40 ms** (**0.94 ms**) | 64.8 ms | 1.71 ms |
| Compute: `Sieve100k` (`Uint8Array` prime sieve) | 6.19 ms | **0.24 ms** (**0.22 ms**) | 16.6 ms | 0.29–1.47 ms¹ |
| Compute: `Fib30` (recursive Fibonacci) | 84.5 ms | **3.76 ms** (3.77 ms) | 163 ms | 4.09 ms |
| Compute: `FloatMath100k` (`Math.sqrt`/`floor`/`abs` and `%`) | 8.10 ms | **0.065 ms** (**0.065 ms**) | 25.8 ms | 0.072 ms |
| Compute: `Trig100k` (`Math.sin`/`cos`/`pow`/`log`, 0-ULP `libm`) | 11.6 ms | 4.16 ms (3.73 ms) | 40.3 ms | **1.62 ms** |
| Compute: `Trig100k` (`aot.WithFastMath()`, ≤ 2–4 ULP) | — | **0.70 ms** (**0.68 ms**) | — | 1.62 ms |

¹ V8 runs `Sieve100k` either in ~0.3 ms or in ~1.4 ms depending on how a process tiers it up.

### Octane 2.0 (Core 8, Dynamic JS)

Official unmodified [Octane 2.0](https://github.com/chromium/octane) core suites (objects, closures, GC, RegExp, dynamic dispatch), comparing QuickJS-NG with inline-property slab allocator, closure fast-shape, & C-level RegExp fast paths (`qngg`), the default `aot` compiler (MIR: O0 for every function, O2 with shape/type speculation, inlining, loop versioning and deopt for every hot one, plus the Teddy SIMD128 RegExp JIT; `qngg-aot` via `aot.EvalBaseline`), `goja`, and `v8go` on an **Apple M5 Ultra** (`darwin/arm64`, `-count=3` medians, `aot` `-count=6`, load average 3–9, `ms` or `µs` per full suite iteration):

| Suite | QNGG | QNGG (`aot`) | goja | v8go | `aot` vs. QNGG | `aot` vs. goja |
| --- | --- | --- | --- | --- | --- | --- |
| `Richards` | 2.58 ms | **369 µs** | 6.92 ms | **53.3 µs** | **6.98×** | **18.7×** |
| `DeltaBlue` | 4.82 ms | **828 µs** | 10.6 ms | **29.2 µs** | **5.82×** | **12.8×** |
| `Crypto` | 76.6 ms | **6.15 ms** | 364 ms | **978 µs** | **12.45×** | **59.2×** |
| `RayTrace` | 29 ms | **5.87 ms** | 98.4 ms | **280 µs** | **4.95×** | **16.8×** |
| `EarleyBoyer` | 82.7 ms | **24 ms** | 226 ms | **1.57 ms** | **3.45×** | **9.4×** |
| `RegExp` | 95.2 ms | **15 ms** | 227 ms | **3.45 ms** | **6.35×** | **15.1×** |
| `Splay` | 1.39 ms | **730 µs** | 3.67 ms | **101 µs** | **1.90×** | **5.0×** |
| `NavierStokes` | 35.6 ms | **2.51 ms** | 260 ms | **1.77 ms** | **14.21×** | **103.8×** |

Geometric mean across all 8 Octane 2.0 suites: **QNGG `aot` is 5.91× faster than QuickJS-NG and 19.1× faster than `goja`** (interpreter-only QNGG is `3.23×` faster than `goja`; V8 is `~8×` faster than QNGG `aot`). Against the legacy compiler (`aot.WithLegacyBaseline()`, `QNGG_AOT_MIR=off`) in the same session, the default is 1.2% faster (geomean 0.988; RayTrace 0.92, EarleyBoyer 0.96).

### Web Tooling Benchmark

The 18 [V8 Web Tooling Benchmark](https://github.com/v8/web-tooling-benchmark) workloads (parsers, transpilers, minifiers, formatters and linters run on real libraries; `BenchmarkWebTooling`) on an **Apple M5 Ultra** (`darwin/arm64`, default `-benchtime`, `-count=3` medians per run of the workload after one warm-up run, load average 3–20):

| Workload | QNGG | QNGG (`aot`) | goja | v8go | `aot` vs. QNGG | QNGG vs. goja |
| --- | --- | --- | --- | --- | --- | --- |
| `acorn` | 724 ms | **362 ms** | 2.05 s | **17.4 ms** | **2.00×** | 2.84× |
| `babel` | 320 ms | **194 ms** | 1.01 s | **20.5 ms** | **1.65×** | 3.17× |
| `babel-minify` | 251 ms | **176 ms** | 635 ms | **15.5 ms** | **1.43×** | 2.53× |
| `babylon` | 541 ms | **256 ms** | 1.44 s | **15.4 ms** | **2.11×** | 2.67× |
| `buble` | 268 ms | **198 ms** | 630 ms | **28.3 ms** | **1.35×** | 2.35× |
| `chai` | 202 ms | **139 ms** | 531 ms | **12.3 ms** | **1.46×** | 2.62× |
| `coffeescript` | 415 ms | **351 ms** | 3.53 s | **22.6 ms** | **1.18×** | 8.51× |
| `espree` | 780 ms | **374 ms** | 2.19 s | **16.5 ms** | **2.09×** | 2.80× |
| `esprima` | 690 ms | **330 ms** | 1.67 s | **19 ms** | **2.09×** | 2.42× |
| `jshint` | 264 ms | **203 ms** | 958 ms | **14.8 ms** | **1.30×** | 3.63× |
| `lebab` | 334 ms | **223 ms** | 781 ms | **15.8 ms** | **1.50×** | 2.34× |
| `postcss` | 317 ms | **226 ms** | 1.24 s | **30.7 ms** | **1.40×** | 3.90× |
| `prepack` | 283 ms | **196 ms** | 754 ms | **20.7 ms** | **1.45×** | 2.66× |
| `prettier` | 454 ms | **394 ms** | 1.11 s | **19.5 ms** | **1.15×** | 2.43× |
| `source-map` | 346 ms | **207 ms** | 872 ms | **18.8 ms** | **1.67×** | 2.52× |
| `terser` | 113 ms | **81.6 ms** | 246 ms | **7.26 ms** | **1.38×** | 2.18× |
| `typescript` | 228 ms | **146 ms** | 596 ms | **16.3 ms** | **1.56×** | 2.61× |
| `uglify-js` | 414 ms | **318 ms** | 849 ms | **28.5 ms** | **1.30×** | 2.05× |

Geometric means: interpreter-only QNGG is **2.83× faster than `goja`** (V8 is ~19× faster than QNGG), and QNGG `aot` is **1.53× faster than QuickJS-NG** on all 18 workloads (V8 is ~13× faster than QNGG `aot`). Against the legacy compiler in the same session, the default is 4.7% faster (geomean 0.953; espree 0.84, acorn 0.90; babylon 1.02 is the only workload over 1.02).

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
| `compile` (first process compiling `qjs.wasm`) | 37.7 ms |
| `cachedir` (subsequent process loading from `Config.CacheDir`) | 1.08 ms |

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
