# P0 #3 — RegExp compile reuse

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

## A/B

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
