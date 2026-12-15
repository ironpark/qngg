# Performance v3 P1

## 6. Object creation and initial shape transitions

### Before implementation

At 29d7338, temporary C counters in qjs_rt_put_field_ic and
qjs_rt_new_lit_obj counted one fresh runtime per qngg-aot workload, including
setup, 10 iterations and teardown (Apple M5 Ultra, one-minute load 5.96 at
launch). Inline own overwrites bypass this helper. A hit means the existing
find_hashed_shape_prop found the next layout. Growth counts both hits and
misses whose destination needs more property storage.

| Workload | Put calls | Existing writable | Eligible | Hit | Missing layout | Growth | Sole owner of old shape | Fused literal hits / calls |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| DeltaBlue |42936|41|42867|14390|28477|18223|42859|0 / 2|
| RayTrace |342428|25|342385|2770|339615|116539|342383|0 / 36|
| Acorn |21305211|1848227|19450284|3055963|16394321|7724374|18488316|58379 / 1317881|
| Espree |27423550|1609868|25806063|7092575|18713488|10064788|24960247|53441 / 60481|
| Esprima |6120841|233|6119236|1906022|4213214|4209424|6117467|7640256 / 9941037|

| Rejection before lookup | DeltaBlue | RayTrace | Acorn | Espree | Esprima |
|---|---:|---:|---:|---:|---:|
| Receiver or atom rejected at entry |0|0|1714|1268|1268|
| Other own descriptor |14|16|4912|6277|30|
| Unhashed or deleted |13|1|73|73|73|
| Prototype chain |1|1|1|1|1|
| Extensibility, exotic, prototype receiver or tagged index after entry |0|0|0|0|0|

Almost every RayTrace transition has a unique source shape owner. QuickJS
can mutate that shape in place, so intermediate layouts disappear even
though the freed-layout cache recovers their IDs. A weak pointer alone
would rarely be useful. Try bounded retention of the layouts between GCs,
including the fused literal and constructor helpers that already look up
final shapes. Both MIR tiers share these helpers.

### Decision

Keep up to 256 hashed shapes per runtime in a direct-mapped array in the
existing layout-ID cache (1 KiB of pointers on wasm32). Keep the empty
source at an eligible first store, newly added prefixes through eight
properties, and final shapes on constructor-template and fused-literal
misses. Skip symbol layouts and skip retention when the runtime cache is
unavailable. Each entry takes a shape reference. QuickJS's existing
copy-on-write logic preserves the layout when the object grows. Replacing
an entry releases its old reference. JS_RunGC drops all entries before
cycle detection, including on runtime destruction.

The regular shape table still checks the full layout and every store
still runs its existing descriptor and prototype checks. No new store
feedback, MIR output, O2 admission policy or storage representation was
needed. Splay's O2 invalidations remain a separate investigation.

Costs include a possible extra clone on a cold append, hash collisions
and keeping prototype graphs reachable until eviction or GC. The number
of entries bounds the retained layouts. Prototype graphs can be arbitrarily large.
Allocation failure still goes through QuickJS's existing clone and growth
error paths. Tests exercise both baseline and tiered execution, mutation
after warmup, locked receivers, proxy traps, typed arrays, enumeration,
prototype cycles observed via WeakRef, and recovery after heap exhaustion.

The original protodrop deoptimization stress test returned correct results
but lost its virtual-object hits (4 on the original wasm, 0 with retention).
Its premise was that only Pt.prototype still held the prototype at the end
of warmup. Run GC immediately after that warmup to release the retained
layouts before replacing Pt.prototype. With the same four seeds the test
now observes two virtual materializations. The assertion is unchanged.

### Paired timings

Built A from 29d7338 and B from 6f06a86 with make build-linux. Used go test -c in
benchmarks and launched a fresh binary per group and side, GOMAXPROCS=4,
-test.run=^$ and -test.bench matching only qngg-aot. Order AB BA AB BA AB.
The two Octane targets and three Web Tooling targets used 2s each, the
remaining workloads 500ms each for a regression screen. Web Tooling dist
version 4a12828c6a1eed02a70c011bd080445dd319a05f. Report the median of five
ns/op results per side, and the geometric mean of B/A across all workloads
in each suite. Negative time changes are faster.

One-minute load sampled every second ranged from 2.82 to 6.56 (2.95 to
6.44 for the five targets). Excluded runs reaching 8. After repeated load
spikes during Web Tooling compilation, reran the entire 15-workload
non-target group with RAYON_NUM_THREADS=3 on both sides. All retained
processes passed teardown. The regression screen mixes timing windows
and compilation concurrency across groups, with identical settings within
each comparison.

| Suite | Workload | A ns/op | B ns/op | Time change | Paired time changes (%) |
|---|---|---:|---:|---:|---|
| Octane | DeltaBlue | 758,150 | 693,530 | -8.52% | -9.6, -8.5, -9.5, -7.9, -9.9 |
| Octane | RayTrace | 5,761,110 | 4,915,162 | -14.68% | -14.0, -13.0, -17.0, -13.2, -18.3 |
| Octane | Richards | 381,145 | 374,086 | -1.85% | -0.8, -0.6, -0.8, -2.5, -2.4 |
| Octane | Crypto | 5,752,839 | 5,801,802 | +0.85% | -0.8, +1.2, +0.9, +3.8, +0.9 |
| Octane | EarleyBoyer | 21,007,844 | 21,014,426 | +0.03% | -0.3, -1.2, +1.0, +1.2, -1.6 |
| Octane | RegExp | 14,799,079 | 14,890,556 | +0.62% | +0.3, +0.2, +0.5, -0.2, +3.1 |
| Octane | Splay | 721,918 | 660,132 | -8.56% | -9.2, -7.4, -8.7, -9.0, -4.3 |
| Octane | NavierStokes | 2,502,161 | 2,509,803 | +0.31% | +0.6, +0.5, +0.3, -1.7, +0.4 |
| WebTooling | babel | 189,413,208 | 177,386,708 | -6.35% | -4.9, -7.9, -2.2, -5.6, -5.5 |
| WebTooling | babel-minify | 175,619,597 | 157,863,760 | -10.11% | -11.1, -14.7, -9.3, -9.5, -5.1 |
| WebTooling | babylon | 288,067,520 | 274,250,084 | -4.80% | -6.3, -4.4, -2.0, -3.3, -8.5 |
| WebTooling | buble | 201,846,125 | 192,382,111 | -4.69% | -2.6, -5.8, -1.4, -0.1, -7.9 |
| WebTooling | chai | 144,639,917 | 133,957,760 | -7.39% | -6.8, -7.6, -6.4, -6.5, -8.0 |
| WebTooling | coffeescript | 262,771,792 | 254,153,500 | -3.28% | -3.0, -5.5, -1.6, -2.1, -3.8 |
| WebTooling | jshint | 195,193,167 | 191,265,500 | -2.01% | -5.4, -7.3, -4.2, +0.3, -1.6 |
| WebTooling | lebab | 226,020,445 | 215,167,042 | -4.80% | -3.8, -4.2, -3.7, -3.7, -6.1 |
| WebTooling | postcss | 225,587,028 | 212,428,472 | -5.83% | -7.8, -9.4, -0.5, -2.8, -1.4 |
| WebTooling | prepack | 199,424,361 | 185,049,250 | -7.21% | -5.7, -11.2, -3.2, -1.2, -8.2 |
| WebTooling | prettier | 238,837,347 | 241,785,930 | +1.23% | -0.7, -3.1, +1.5, +1.2, +2.9 |
| WebTooling | source-map | 205,248,333 | 177,730,125 | -13.41% | -13.2, -15.1, -13.4, -13.2, -9.6 |
| WebTooling | terser | 80,579,018 | 78,895,857 | -2.09% | -5.6, -11.3, -2.3, +0.8, +0.4 |
| WebTooling | typescript | 141,516,604 | 134,385,250 | -5.04% | -4.2, -7.8, -7.3, +0.9, +3.1 |
| WebTooling | uglify-js | 304,677,146 | 302,032,020 | -0.87% | -3.7, -3.0, -5.6, +4.6, +2.1 |
| WebTooling | acorn | 367,544,958 | 321,034,131 | -12.65% | -12.7, -9.9, -12.9, -10.0, -16.8 |
| WebTooling | espree | 376,117,215 | 335,481,262 | -10.80% | -10.8, -9.4, -9.5, -12.8, -4.8 |
| WebTooling | esprima | 331,653,464 | 287,075,922 | -13.44% | -13.4, -14.3, -13.4, -13.8, -15.2 |

The full Octane time geomean fell 4.14% across eight workloads and Web
Tooling fell 6.40% across eighteen. All five targets improved in all five
pairs. Acorn's 12.65% reduction more than offsets the reported 2–3%
v0.13.0 regression in magnitude. This comparison does not isolate the
earlier install retry or slot-limit changes. Splay improved 8.56% without
changing invalidation policy. Prettier was the largest slowdown (+1.23%,
three of five pairs slower). The short regression runs and mixed pair
directions leave that small difference uncertain.

The Linux build, Go build, Windows vet, benchmark vet, formatting,
golangci-lint (zero issues) and uncached full Go tests passed. Also ran
the initial-shape, baseline shape, slab allocation, MIR O2 escape and
inline verification tests under QNGG_MIR_VERIFY=all.

## P1 #7. Property reads after IC saturation

### Before implementation

At ae66003 a temporary MIR and C probe counted reads by IC address in
one fresh qngg-aot process per workload (5x, including setup and teardown,
GOMAXPROCS=2, RAYON_NUM_THREADS=2, load 6.22–7.95). The probe tagged
inline successes and counted the actual branches in qjs_rt_get_field_ic.
This covers the general field and length IC paths. Specialized O2 loads,
computed element operations and interpreter reads bypassing them are out
of scope. Addresses can be reused and null ICs share one bucket. Probing
can affect asynchronous compilation timing. No probe timings are used.

| Load | Sites | Inline length | First way | Ways 2–4 | Mega absent | Mega getter | Mega data | Real misses |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| buble | 4970 | 7131871 | 20358751 | 13182128 | 355805 | 962 | 2409493 | 17329824 |
| postcss | 4548 | 10650277 | 29021279 | 3842763 | 2243308 | 5488 | 2513050 | 21711940 |
| babel | 10991 | 58538934 | 90584092 | 5587745 | 3428027 | 87632 | 16438 | 15728812 |
| prepack | 12254 | 9775807 | 25940912 | 7956985 | 1258394 | 238550 | 545842 | 6315252 |
| typescript | 12073 | 5547456 | 16914877 | 649275 | 1077694 | 10783 | 584506 | 9062631 |

Real misses split by lookup outcome. Fallback includes exotic receivers
and special descriptors passed to JS_GetPropertyInternal. One site for
atom 51 accounts for 2,407,652 such calls on every load.

| Load | Own data | Prototype data | Absent | Accessor | Primitive | Fallback |
|---|---:|---:|---:|---:|---:|---:|
| buble | 14234776 | 532640 | 151203 | 39 | 353 | 2410813 |
| postcss | 19274941 | 16102 | 2216 | 69 | 574 | 2418038 |
| babel | 8424156 | 3946 | 13626 | 4874091 | 2114 | 2410879 |
| prepack | 3120536 | 9433 | 16094 | 666868 | 93189 | 2409132 |
| typescript | 6626155 | 2022 | 17247 | 154 | 5978 | 2411075 |

Overlapping diagnostics on C entries, including mega hits. Stale means
a matching local shape with an expired holder epoch. Change and repeat
compare successive C entries at that address. Repeat requires both the
same shape and epoch. Primitives share a synthetic ID for this comparison.
Changes include normal polymorphism and cannot distinguish invalidations
from different receivers.

| Load | C entries | Saturated | Stale | Shape changed | Repeat | Array length/index |
|---|---:|---:|---:|---:|---:|---:|
| buble | 20096084 | 17481034 | 2369 | 5230696 | 14858370 | 23 |
| postcss | 26473786 | 23141085 | 1958 | 8883628 | 17583406 | 150897 |
| babel | 19260909 | 8807058 | 5524 | 4215523 | 15028706 | 138 |
| prepack | 8358038 | 3733087 | 8271 | 1768353 | 6565667 | 0 |
| typescript | 10735614 | 7718744 | 3227 | 3869263 | 6848150 | 0 |

Own data dominates real misses across the five loads. Two Bublé sites
each had 401,878 own misses and 401,868 repeats. Two PostCSS sites each
had 2,345,128 own misses and 1,325,915 repeats. After the fifth shape
all four ways become permanent sentinels, even when one shape dominates
the next phase. Try retaining local data hits after saturation. Keep the
first sentinel for O2 feedback. Leave getters, absent results, primitives
and epoch policy alone.
