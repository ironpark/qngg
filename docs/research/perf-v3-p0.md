# Perf v3 P0 results

Measurements for the five P0 items of the [v3 roadmap](../perf-v3-roadmap.md), merged from the former per-item notes.


## AOT table headroom

`aotTable.InstallFuncs` already reuses freed slots and calls Wasmtime's
`Table.Grow` only for the shortfall. Raise the default ceiling from 16,384 to
32,768 and keep that allocator. A per-bundle estimate would have to account
for multiple bindings, O2 fast entries and the RegExp JIT in the same runtime.
No slots are reserved for any one consumer. An explicit positive
`WithMaxAOTTableSlots` still bounds them all.

A separate Prettier check after 11 calls and tearDown read `EvalBinding.Stats`,
`RegExpController.Stats` and `Table.Allocated`. Bound functions rose from 16,384
to 16,964, skips fell from 584 to 4, O2 installs rose from 0 to 75 and live
RegExp slots rose from 0 to 31 (own default limit 512). Total live slots
rose from 16,384 to 17,263. Async installation counts vary across runs.

### Measurements

Apple M5 Ultra, Go 1.27.4, darwin/arm64, base 43ca5ad. From `benchmarks`,
fresh `go test -c` binaries with the old and new defaults, three interleaved
pairs per group, `GOMAXPROCS=5 RAYON_NUM_THREADS=5`, `-test.run=^$`,
`-test.benchmem`. A temporary test overlay checked the one-minute load before
each timed loop and waited for <14. One Prettier pair with a load spike was
replaced. Times are medians per operation. Web Tooling dist 4a12828, one
warm-up, all 18 tearDown checks passed.

| Benchmark | benchtime | Load | Old ms | New ms | Change |
|---|---|---|---:|---:|---:|
| WebTooling/prettier/qngg-aot | 10x | 4.92–13.49 | 410.47 | 383.97 | −6.46% |
| WebTooling/*/qngg-aot, sum of 18 medians | 2x | 5.33–13.72 | 4476.46 | 4432.81 | −0.98% |
| Octane/Richards/qngg-aot | 1s | 4.78–7.51 | 0.379 | 0.371 | −2.13% |
| Octane/RegExp/qngg-aot | 1s | 4.78–7.51 | 14.325 | 14.271 | −0.38% |
| ColdStart/Marked/qngg | 500ms | 4.74–5.51 | 6.594 | 6.518 | −1.15% |
| ColdStart/Marked/qngg-aot | 500ms | 4.74–5.51 | 650.47 | 634.86 | −2.40% |
| ColdStart/Small/qngg | 500ms | 4.74–5.51 | 0.0601 | 0.0587 | −2.31% |
| ColdStart/Small/qngg-aot | 500ms | 4.74–5.51 | 1.296 | 1.300 | +0.33% |

Prettier improved in each dedicated pair (old → new ms, in run order:
470.6 → 394.2, 410.5 → 384.0, 392.5 → 349.1). Median paired change
was −11.1%. The quick suite gave 388.94 → 355.73 ms for Prettier (−8.54%)
and −0.74% across all workloads by geometric mean. Other quick results
ranged from −12.2% (babel-minify) to +6.2% (typescript). Two iterations
include async compilation and shared-machine noise. No broad speedup inferred.

Median Go bytes/op for Marked were 10,319 → 10,320 plain and 53,451,784 →
53,476,960 AOT. Small used 6,719 → 6,672 plain and 160,076 → 160,077 AOT.
Prettier's 10 timed calls now include background compilation work (977 →
7,004,280 Go bytes/op). These are allocations, not retained bytes. Median
process peak RSS (`/usr/bin/time -l`) was 8,039 → 7,989 MiB for Prettier
and 645 → 657 MiB for the combined cold runs. Peak ranges overlap. Large
workloads can retain more compiled code until runtime close.


## EarleyBoyer first O2 installation

On `43ca5ad` a temporary Go overlay logged the first rejecting branch
of `verifyLiveTargets`, source line, snapshot and live prototype epochs,
and successful installs. L3995, L4026 and L4021 all failed at epoch 126 → 129,
before target identity or inlinee coverage could be checked. These are
real epoch changes. The trace does not identify the individual writes or
frees that advanced the epoch.

The existing replacement retry at 32× the call threshold still hit 129 → 133.
At 64× L4026 installed in only 5/10 diagnostic processes. At 128× all three
installed at epoch 133 in 8/8 processes (ten calls to the suite driver each).
The candidate shares one retry across initial and replacement installs,
leaves replacement backoff unchanged and allows normal batch promotion.
A fresh snapshot drops stale standalone call ICs and megamorphic closures.
All live checks still apply. Persistent churn can exhaust the retry and
each rejected module costs compilation time and table slots.

### Timing

Darwin/arm64 M5 Ultra, `benchmarks`, fresh `go test -c` binaries for
`43ca5ad` (A) and `7a31373` (B), `qngg-aot` only. Three pairs per
row, median ms/op per build. Load is the one-minute average at process
launch. Changes are candidate/baseline − 1, so negative is faster.

* EarleyBoyer 80×, AB BA AB, load 12.76–13.79. 26.122 → 22.288 ms
  (−14.7%). Pair changes were −9.7%, −36.8% and −14.7%.
* Quick 8×, BA AB BA, load 11.23–13.72. Web Tooling Babylon 270.937 →
  255.604 (−5.7%), Acorn 421.716 → 393.730 (−6.6%), Esprima 362.189 →
  343.108 (−5.3%). Octane geomean +0.8%, including DeltaBlue +11.7% and
  RayTrace +10.5%. Individual pairs varied widely on the shared host.

Full Octane 150×, AB BA AB, load 11.73–13.72. Geomean of median
time ratios −3.5%. EarleyBoyer improved in all three pairs (−23.3%,
−19.6%, −8.3%).

| Suite | A | B | Change |
|---|---:|---:|---:|
| Richards | 0.475 | 0.466 | −2.0% |
| DeltaBlue | 1.175 | 1.197 | +1.9% |
| Crypto | 7.135 | 5.882 | −17.6% |
| RayTrace | 6.152 | 6.116 | −0.6% |
| EarleyBoyer | 26.588 | 21.380 | −19.6% |
| RegExp | 14.647 | 15.460 | +5.6% |
| Splay | 0.714 | 0.752 | +5.4% |
| NavierStokes | 2.520 | 2.593 | +2.9% |

Splay slowed in all three long pairs. A separate 40-iteration diagnostic
run saw no failed installs in Splay, RegExp or DeltaBlue. NavierStokes
had one at L485. The checks cannot establish causality for the slower
suites or the variable Crypto gain. Recheck those on an idle machine.


## P0 #3 — RegExp compile reuse

Before changing the runtime I logged the encoded bytes and validated flags at
each call to `lre_compile` in a temporary native QuickJS build (6ec2310).
Using the pinned Web Tooling Prettier bundle and driver, the second `run()`
made 33,089 requests for just two keys. The ANSI pattern at L21662 accounted
for 33,080. Within that run 33,084 requests matched the immediately preceding
key. Temporary hit counters in a native debug build with the cache confirmed
33,085 hits (99.99%) including the key carried over from warm-up. The driver
and QuickJS leak check passed.

The runtime retains one encoded source of at most 256 bytes and a reference
to bytecode with both length and allocation capped at 4 KiB. Alternating
keys can miss every time. The JIT can now count executions across fresh
objects while the bytecode remains cached. Each constructor still allocates
its own object and lastIndex.

### A/B

Baseline 43ca5ad and the rebuilt Wasm, default qngg-aot settings. From
`benchmarks`, build each test binary with `go test -c` and run each workload
in a fresh process with `-test.run='^$' -test.benchtime=2s` and e.g.
`-test.bench='^BenchmarkWebTooling/prettier$/^qngg-aot$'`. Three pairs
(AB, BA, AB), one-minute load sampled before each process. Lower is better.

| Workload | Baseline median ms | 2191bf8 median ms | Change | Load range |
|---|---:|---:|---:|---:|
| Web Tooling Prettier | 413.331 | 304.586 | −26.31% | 12.76–13.79 |
| Octane RegExp | 15.774 | 15.849 | +0.48% | 10.20–13.72 |
| Web Tooling Acorn | 408.020 | 409.061 | +0.25% | 12.55–13.47 |
| Web Tooling PostCSS | 258.990 | 256.916 | −0.80% | 12.06–13.49 |

Prettier improved by 26.49%, 26.59% and 22.49% in the respective pairs.
The other three medians moved less than 1% with mixed pair directions.
All 24 runs passed on a shared Apple M5 Ultra. These results isolate the
cache change on the original slot budget. They do not predict a combined
gain with a larger AOT table.


## Dense Array slice and concat

QuickJS-ng `6ec2310` already read dense slice elements directly, then defined
each result property. With `ef90925`, the intrinsic Array species path copies
a dense range with `memcpy` and retains references while updating the AOT
numeric-element flag. Slice allocates the exact backing size. Concat grows
per spread operand to preserve observable lookup order. Custom constructors,
holes in the range and proxies retain the existing behavior. Splice is unchanged.

### Measurements

Apple M5 Ultra, darwin/arm64, WT `4a12828c`. A is `43ca5ad`, B is `ef90925`
built with `make build-linux`. From `benchmarks`, compile each revision with
`go test -c -o /tmp/A .` (use /tmp/B for B). Run the binaries in fresh processes
in AB, BA, AB order with these arguments.

```sh
-test.run '^$' -test.bench '^(BenchmarkOctane|BenchmarkWebTooling)$/(Richards|RayTrace|acorn|coffeescript|esprima)$/^qngg-aot$' -test.benchtime 1s
```

Median ms/op across three runs per revision. Change is B/A − 1. The one-minute
load sampled every second was 10.20–13.01. Runs reaching 14 were discarded
and retried.

| Workload | A | B | Change |
|---|---:|---:|---:|
| WT CoffeeScript | 417.786 | 276.404 | −33.84% |
| WT Acorn | 387.721 | 399.743 | +3.10% |
| WT Esprima | 378.022 | 355.181 | −6.04% |
| Octane Richards | 0.4116 | 0.3847 | −6.55% |
| Octane RayTrace | 6.4149 | 6.4183 | +0.05% |

CoffeeScript used 31–41% less time in all three pairs. The quick checks are
noisy on this shared host. Acorn ranged from 3.4% faster to 10.4% slower.

A second AB, BA, AB series restricted to `(acorn|coffeescript)` with
`-test.benchtime 10x` reduced the spread at load 11.55–12.81. CoffeeScript
fell from **374.413 to 277.231 ms/op (−25.96%)**, with paired reductions of
24.49%, 25.96% and 26.22%. This is the more stable estimate. Acorn went
from 384.873 to 380.230 ms/op (−1.21%). Its initial slowdown did not repeat.


## Zero-argument Array construction in AOT

Both MIR tiers use `qjs_rt_call_ctor`. With zero arguments and both operands
equal to `ctx->array_ctor`, it polls interrupts and calls `JS_NewArray`.
The intrinsic has a non-writable, non-configurable prototype property.
Mutations to that prototype remain visible. Direct-fill-only calls retain
their existing borrowing and bailout rules. Generated MIR code is unchanged.

### Measurements

Apple M5 Ultra, darwin/arm64, baseline `43ca5ad` vs the rebuilt runtime.
From `benchmarks`, run separate Go test binaries with `-test.run=^$` and
the `qngg-aot` subbenchmarks. Each process started below 14 one-minute
load. Changes compare median ns/op (negative is faster). Suite aggregates
are geometric means of workload median ratios.

| Run | Pairs | Start load | Baseline µs/op | Patched µs/op | Change |
|---|---|---|---:|---:|---:|
| DeltaBlue, 1500x | ABBA × 3 | 12.76–13.50 | 917.8 | 859.5 | −6.4% |
| DeltaBlue, 3500x | BAAB × 3 | 11.73–12.81 | 881.0 | 836.9 | −5.0% |

One 1500x pair slowed by 49.6%. The other five improved. All six longer
pairs improved (1.7–7.4%). Use the longer run for the DeltaBlue estimate.

Quick checks used three pairs (AB, BA, AB) each. All eight Octane suites
at 400ms (load 10.20–13.19) averaged −5.3%. Richards −2.4%, DeltaBlue
−25.0%, Crypto −0.5%, RayTrace +1.9%, EarleyBoyer −0.2%, RegExp −1.4%,
Splay −11.4%, NavierStokes −0.1%. Short runs were noisy, especially
DeltaBlue and Splay. RayTrace ranged from −10.8% to +12.6% across pairs.

Web Tooling `4a12828c` at 500ms (load 12.16–13.47) averaged +4.3%
across Acorn +0.9%, Esprima −3.0% and PostCSS +15.9%. These short
runs measured two or three iterations per process on PostCSS.
A 15x PostCSS repeat (BAABBA then ABBAAB, load 10.67–13.72) measured
236.7 → 241.3 ms/op (+1.9%). Three pairs improved and three slowed,
so a small regression remains possible.
