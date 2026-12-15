# Zero-argument Array construction in AOT

Both MIR tiers use `qjs_rt_call_ctor`. With zero arguments and both operands
equal to `ctx->array_ctor`, it polls interrupts and calls `JS_NewArray`.
The intrinsic has a non-writable, non-configurable prototype property.
Mutations to that prototype remain visible. Direct-fill-only calls retain
their existing borrowing and bailout rules. Generated MIR code is unchanged.

## Measurements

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
