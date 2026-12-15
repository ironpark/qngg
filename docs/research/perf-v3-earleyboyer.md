# EarleyBoyer first O2 installation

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

## Timing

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
