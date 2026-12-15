# AOT table headroom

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

## Measurements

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
