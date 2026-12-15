# Dense Array slice and concat

QuickJS-ng `6ec2310` already read dense slice elements directly, then defined
each result property. With `ef90925`, the intrinsic Array species path copies
a dense range with `memcpy` and retains references while updating the AOT
numeric-element flag. Slice allocates the exact backing size. Concat grows
per spread operand to preserve observable lookup order. Custom constructors,
holes in the range and proxies retain the existing behavior. Splice is unchanged.

## Measurements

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
