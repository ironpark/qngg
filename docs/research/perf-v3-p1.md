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

### Decision and guards

In 2a203da the first entry stays megamorphic, so speculation still
classifies the whole site as megamorphic. The existing generated lookup
continues comparing the other three shape IDs. On subsequent cacheable
object data reads, fill way 1 + (shape ID modulo 3). A stale prototype
entry is refreshed in the same way. Collisions evict another shape, and
unpredictable reads may pay for extra stores without getting hits.

The slot holds an offset. Each hit loads the current value from the
receiver or the prototype holder. The existing epoch check precedes any
holder dereference. The change adds no roots or allocation, and leaves
shape and epoch resets, getter calls, proxy fallback, primitive lookup,
negative caching and put sites unchanged. The MIR output and ABI are
unchanged (mir-v22). The Linux build added 68 bytes to qjs.wasm and
produced the same qjs.symbols.

TestMegamorphicReadWays checks the sentinel and the populated own and
prototype entries. RepeatedReadsAfterSaturation compares both compilation
settings against the interpreter across GC, prototype replacement,
descriptor changes, deletion, absent-to-present transitions, shadowing,
accessors, a proxy in the chain and changes to String.prototype.

### Paired timings

A is ae66003 and B is 2a203da. Ran go test -c binaries from benchmarks
on Apple M5 Ultra with the same Web Tooling revision as #6. Each side
ran in a fresh process with GOMAXPROCS=3 and RAYON_NUM_THREADS=2,
-test.run=^$ and qngg-aot only. Order was AB BA AB BA AB per workload
(Octane ran as a group). The five targets used 2s and the remaining
workloads 500ms. Time change is B median divided by A median minus one.
Suite results use the geometric mean of those ratios. The load filter
rejected runs reaching 8 at any one-second sample.

Retained one-minute load ranges were 3.29–7.10 for the five targets,
3.78–7.67 for Octane and 2.81–7.57 for the other Web Tooling loads.
All 190 retained processes passed, yielding 260 results.

| Workload | A ns/op | B ns/op | Time change | Paired time changes (%) |
|---|---:|---:|---:|---|
| babel | 183,532,531 | 189,676,958 | +3.35% | +6.6, +4.1, -8.9, +16.1, -12.9 |
| buble | 194,072,073 | 183,307,354 | -5.55% | -4.6, -7.9, -13.4, -9.8, -8.9 |
| postcss | 226,167,167 | 212,463,854 | -6.06% | -3.1, -6.9, -6.0, -18.3, -6.0 |
| prepack | 188,699,778 | 186,074,392 | -1.39% | -11.3, -1.1, -5.5, -3.5, +9.8 |
| typescript | 142,292,686 | 134,540,794 | -5.45% | +0.3, -2.9, -4.6, -5.4, -6.0 |
| Richards | 383,255 | 387,945 | +1.22% | -0.7, +1.8, -0.4, -0.0, +2.7 |
| DeltaBlue | 828,383 | 848,767 | +2.46% | -2.6, +5.2, -0.2, +2.2, +3.7 |
| Crypto | 5,768,085 | 5,820,235 | +0.90% | -3.1, +5.3, +0.3, +1.5, +0.5 |
| RayTrace | 5,213,980 | 5,194,231 | -0.38% | -3.4, +4.6, -1.0, +4.4, -17.7 |
| EarleyBoyer | 21,105,071 | 21,556,484 | +2.14% | -1.1, +5.5, -1.0, -2.4, +4.1 |
| RegExp | 15,152,058 | 15,044,231 | -0.71% | +7.0, +6.8, -9.4, -0.8, -3.9 |
| Splay | 677,049 | 669,284 | -1.15% | -1.0, +2.3, -20.0, +3.5, -7.4 |
| NavierStokes | 2,526,717 | 2,512,365 | -0.57% | +0.0, -0.2, -52.3, -0.4, -3.3 |
| acorn | 347,192,167 | 348,084,521 | +0.26% | -0.2, +2.6, +0.3, -3.7, -1.0 |
| babel-minify | 168,363,097 | 162,704,531 | -3.36% | -6.0, -4.2, +5.6, -1.1, -7.5 |
| babylon | 282,588,354 | 290,910,125 | +2.94% | +1.5, -1.3, +1.5, +24.3, +6.8 |
| chai | 137,173,781 | 138,589,354 | +1.03% | +2.1, +1.6, -0.5, -1.0, +2.1 |
| coffeescript | 264,159,084 | 263,507,604 | -0.25% | -2.6, -1.7, -0.2, +0.5, -1.5 |
| espree | 355,740,000 | 357,861,792 | +0.60% | -4.2, +3.6, +1.0, -0.5, +1.4 |
| esprima | 302,290,104 | 302,752,542 | +0.15% | -0.1, +1.1, -1.4, +0.8, +0.2 |
| jshint | 193,449,208 | 196,044,000 | +1.34% | +1.3, +4.7, -0.4, +1.3, -7.3 |
| lebab | 218,991,292 | 220,020,833 | +0.47% | +1.7, -0.4, -6.1, +1.0, +0.4 |
| prettier | 235,426,222 | 240,512,708 | +2.16% | +2.5, -14.8, -1.4, +1.5, +0.8 |
| source-map | 187,417,486 | 188,157,306 | +0.39% | -3.2, +2.6, +1.1, -1.0, +3.3 |
| terser | 83,462,589 | 81,523,054 | -2.32% | -0.4, -12.4, -31.8, +0.5, -3.4 |
| uglify-js | 320,152,520 | 322,506,375 | +0.74% | +5.6, +1.4, -3.0, +3.3, -3.0 |

The five targets took 3.08% less time by geometric mean. Bublé and
PostCSS improved in all five pairs. TypeScript and Prepack improved
in four, with a smaller median gain for Prepack. Babel was 3.35% slower
by medians with large swings in both directions. The full Web Tooling
geomean fell 0.65% and Octane rose 0.48%. Babylon was slower in four
pairs and merits watching. Even with the load filter there were large
outliers, including a 52% paired change on NavierStokes. Five pairs and
short regression windows give limited precision. Keep the small change
for the repeatable target gains and stop here. Neither suite shows a
clear overall improvement.

The Linux rebuild, Go build, Windows vet, benchmark vet, formatting,
golangci-lint (zero issues) and uncached full Go tests passed. Also ran
the new tests, baseline megamorphic cache and property IC parity, O2
generic megamorphic and shape ID rebuild tests with QNGG_MIR_VERIFY=all.

## P1 #8. Compiled calls

### Before implementation

At 1d629e4 a temporary Go overlay added Wasm counters to MIR callN,
the generic helpers, batch arms and fast entries. Each fresh runtime
warmed up for 3,000 Richards iterations or five Web Tooling iterations,
cleared counters and ran one more iteration, then verified tearDown.
These are dynamic work counts. They cannot divide native cycles among
overlapping operations. Instrumentation affects asynchronous installation.
The earlier native samples put Richards direct and lazy helpers at 15.0%
and 3.8%, and TypeScript and babel-minify generic helpers at 12.5% and 9.7%.

Each generated call site kept two distinct bytecode function object
addresses and marked a third as 3+. Counts include separate compiled
copies, exclude inlines and may merge recycled addresses. Other includes
builtins and all other non-bytecode objects, counted per invocation.
The first three columns give sites / invocations.

| Workload | One | Two | 3+ | Other | Calls with 1 / 2 args |
|---|---:|---:|---:|---:|---:|
| Richards | 23 / 13241 | 0 / 0 | 1 / 6573 | 0 | 10903 / 2322 |
| typescript | 3891 / 2084723 | 1869 / 448659 | 241 / 176030 | 651849 | 1924450 / 611391 |
| babel-minify | 2203 / 1950637 | 9 / 801 | 51 / 122938 | 315711 | 1168512 / 403053 |
| source-map | 121 / 2377208 | 6 / 886452 | 6 / 10272 | 1154138 | 1907563 / 1693667 |

| Workload | O2 arm checks / fast hits | Generic checks / linked frames | Fixed argv stores | Lazy links | Fast interrupt debits / polls | Spec budget checks / callbacks | Declines to C |
|---|---:|---:|---:|---:|---:|---:|---:|
| Richards | 28826 / 19804 | 10 / 10 | 12 | 12389 | 17796 / 1 | 13 / 0 | 0 |
| typescript | 0 / 0 | 3361261 / 2664649 | 2730102 | 0 | 0 / 0 | 1917751 / 111 | 696612 |
| babel-minify | 701535 / 638774 | 1751313 / 1376269 | 1306237 | 607730 | 581970 / 59 | 1141060 / 78 | 375044 |
| source-map | 67373 / 67373 | 4360697 / 3098189 | 5839542 | 67373 | 67373 / 5 | 969089 / 141 | 1262508 |

Each generic success sets up a packed frame, saves new.target, checks
the exception sentinel on return (zero taken), restores the frame and SP.
The caller tests for decline and releases owned operands on success.
No batch standard-ABI arm hit. Interrupt counts cover fast entry only.
Richards ran 19,815 curPC frame checks and 19,817 entryFrame checks.
callN immediately follows a frame-observing operation or tail PC update.
The 9,022 extra arm checks each transfer control to another helper.

| Workload | Successful argument slots | Already borrowed | RC-valued slots left to release | Adjacent owned Dups / RC-valued |
|---|---:|---:|---:|---:|
| Richards | 15594 | 2578 | 7756 | 8 / 8 |
| typescript | 2862819 | 1021718 | 798236 | 367032 / 249138 |
| babel-minify | 2076157 | 656398 | 1093712 | 471646 / 461378 |
| source-map | 6282872 | 1194574 | 2417401 | 2327555 / 1557946 |

Last column counts potential pairs across all paths including function
and receiver, before knowing whether the helper succeeds. Try deferring
these copies until decline, combining O2 arms in one helper and dropping
the redundant frame test. Two-target coverage varies sharply and existing
O2 already supports four arms. Leave target checks and budgets intact.

### Changes and checks

460ad6a emits a single O2 helper per site. Each arm branches to the
next on a miss. All existing identity, epoch, generation, slot, realm
and fast-cell tests run in their original order. After the last miss,
the ordinary helper still handles the call. Both prep (frame-observing
call op) and tailCall set curPC before callN, so it can use the frame
directly. Lazy linking, interrupt and stack checks are unchanged.

The O0 and O2 call lowering now also defers a single-use Dup of an
owned value in the adjacent run of copies. The owner survives until
after the borrowing helper returns, even if it is another operand of
the call. On decline, make all deferred copies before the consuming
runtime call. Heap borrows, including captured variables that a
re-entrant call can overwrite, remain excluded. The optimization relies
on the RC pass maintaining that ownership and the direct helper keeping
its borrowing contract. No C or ABI change. Cache version mir-v23.

The new O0 case covers aliasing, arguments, Object.is fallback and a
throw after overwriting a captured slot. The fast-entry suite now also
alternates recursive callees, checks exception stack depth and caller,
then replaces one target. The same case runs with forced deopts. The
interrupt test exercises both recursion and a warmed dispatch site.
QNGG_MIR_VERIFY=all passed on those tests, direct calls, recompile,
the codegen fingerprint and the four-seed deopt stress corpus.
Go build, Windows vet, benchmark vet, golangci-lint (zero issues),
gofmt and uncached full Go tests passed.

### Paired elapsed time

A is 1d629e4 and B is the code in 460ad6a. Apple M5 Ultra, Web Tooling
4a12828c6a1eed02a70c011bd080445dd319a05f. Fresh benchmark test processes
from benchmarks, qngg-aot, GOMAXPROCS=3 and RAYON_NUM_THREADS=3,
AB BA AB BA AB. The four targets used 2s, the other workloads 500ms.
The seven other Octane cases ran together. Rejected any process reaching
one-minute load 8 at launch, one-second samples or exit. Some early
Web Tooling runs overlapped limited-parallelism verification. Times are
medians, change is B/A minus one, suite changes use geometric means of
the ratios. Five pairs and short regression runs limit precision.

Retained one-minute loads were 3.97–4.34 for Richards, 3.97–7.87
for the three Web Tooling targets, 1.78–5.75 for the other Octane
cases and 2.09–7.34 for the other Web Tooling cases.

| Workload | A ns/op | B ns/op | Time change | Paired time changes (%) |
|---|---:|---:|---:|---|
| Richards | 370,466 | 345,595 | -6.71% | -6.8, -9.2, -5.8, -5.5, -6.7 |
| babel-minify | 169,405,576 | 168,571,417 | -0.49% | +5.0, -3.4, -0.7, +3.6, +2.5 |
| source-map | 179,474,901 | 179,483,827 | +0.00% | -1.7, -2.7, +1.7, +2.5, +0.8 |
| typescript | 142,160,072 | 140,353,158 | -1.27% | +0.1, -3.5, -1.1, -0.5, -1.9 |
| DeltaBlue | 775,288 | 784,093 | +1.14% | -1.7, +3.8, +1.1, -0.9, -1.8 |
| Crypto | 5,640,060 | 5,663,937 | +0.42% | -2.2, -0.5, +0.3, +0.4, +1.4 |
| RayTrace | 4,919,935 | 4,844,562 | -1.53% | -12.9, +4.6, -0.7, +8.9, -2.4 |
| EarleyBoyer | 20,589,398 | 20,624,127 | +0.17% | -1.3, +0.1, -1.6, +2.3, +1.2 |
| RegExp | 14,466,224 | 14,840,868 | +2.59% | +1.0, +6.7, -0.1, -0.4, +2.7 |
| Splay | 618,129 | 663,491 | +7.34% | -6.2, +7.3, +3.3, -4.9, +13.6 |
| NavierStokes | 2,457,628 | 2,484,352 | +1.09% | +0.1, +3.3, +1.2, +0.2, +0.6 |
| acorn | 329,482,750 | 331,744,250 | +0.69% | +5.2, -3.5, -0.8, +1.4, -0.6 |
| babel | 181,831,250 | 175,815,583 | -3.31% | +2.5, -3.9, -1.3, -2.5, -4.0 |
| babylon | 271,449,646 | 271,590,771 | +0.05% | -0.4, -1.0, -4.8, +0.5, +0.7 |
| buble | 185,361,792 | 188,702,986 | +1.80% | +0.9, -1.1, +7.4, +1.3, +3.9 |
| chai | 135,600,083 | 136,550,344 | +0.70% | -0.3, +1.4, -0.5, +0.6, +0.7 |
| coffeescript | 256,712,438 | 259,241,896 | +0.99% | -0.8, -0.9, -1.5, +0.7, +2.2 |
| espree | 356,442,833 | 365,221,042 | +2.46% | +1.9, +3.0, +1.0, +11.0, -2.1 |
| esprima | 282,291,458 | 286,819,104 | +1.60% | +7.3, +0.7, -0.8, +4.8, -1.0 |
| jshint | 187,803,139 | 187,625,083 | -0.09% | -0.3, +0.2, +0.1, -3.3, +3.5 |
| lebab | 216,804,111 | 217,605,125 | +0.37% | -0.5, +1.6, -1.2, +1.9, -2.1 |
| postcss | 212,532,028 | 207,338,819 | -2.44% | +1.9, -2.9, -2.0, -2.4, -2.7 |
| prepack | 181,985,292 | 184,741,681 | +1.51% | -1.3, +4.2, +0.0, +0.2, +2.8 |
| prettier | 240,626,180 | 233,217,042 | -3.08% | +0.9, -4.3, -0.9, -1.1, -4.6 |
| terser | 80,245,625 | 80,843,054 | +0.74% | +0.5, +1.3, -0.1, +4.1, -3.5 |
| uglify-js | 313,639,354 | 309,940,250 | -1.18% | -0.1, -2.1, -1.6, +0.6, -3.1 |

Richards improved in all five pairs. TypeScript improved in four,
but the effect was small. The three Web Tooling targets together took
0.59% less time by geometric mean. Differences on babel-minify and
source-map were smaller than the run-to-run variation. The full
Web Tooling geomean fell 0.07% and Octane rose 0.49%. Espree was
slower in four pairs. Splay had the largest median regression, with
large swings both ways. NavierStokes slowed in all five short pairs.

Separate 2s checks with the same order and load 5.47–6.62, excluded
from the suite means, put NavierStokes at 2,556,406 → 2,557,342 ns/op
(+0.04%). Splay was 697,333 → 713,307 (+2.29%). Four pairs slowed
by 2.9–5.1% and one sped up by 36.4%. Treat Splay as a possible
regression even with that outlier.

### Compilation cost

A separate overlay timed wasmtime.NewModule in the AOT host and
asynchronous O2 worker and counted the input Wasm bytes. Same process
order and thread limits, one-minute loads 3.62–7.39. Each process
evaluated once, ran 3,001 Richards or six Web Tooling iterations and
checked tearDown. Each cell is the median of five per-process totals
for A → B. Host includes initial compilation and any other modules
using that path. Worker totals vary with asynchronous batch membership
and how many compilations finish. Durations measure elapsed compilation
time and can overlap execution.

| Workload | Host bytes | Host ms | O2 worker bytes | O2 worker ms |
|---|---:|---:|---:|---:|
| Richards | 276566 → 275929 | 41.78 → 41.54 | 182737 → 181891 | 29.52 → 29.34 |
| typescript | 61013864 → 60542030 | 9505.98 → 9397.76 | 1656675 → 1636450 | 352.96 → 351.80 |
| babel-minify | 27435825 → 27314204 | 4355.85 → 4388.86 | 2843563 → 2591154 | 550.67 → 505.58 |
| source-map | 5560815 → 5522103 | 945.64 → 911.71 | 425523 → 413884 | 111.32 → 110.67 |

Keep the change for the consistent Richards result. These paired
measurements cover the combined change and cannot isolate the effect
of borrowing alone. Neither suite shows a clear overall speedup.
Stop here given the small Web Tooling effect.

## P1 #9. Object release and array literals

### Before implementation

At 5f63109, temporary C counters in free_object and at copy sites,
qngg-aot, one 10x benchmark runtime per target including setup and
tearDown, GOMAXPROCS=3, RAYON_NUM_THREADS=3, launch load 3.81.
An overlay called QJS_Free at Close to print counters at entry to
JS_FreeRuntime, before runtime destruction. Exclude unrelated runtimes.
Other classes in each row include one C function, one promise and one
each of its resolving and rejecting functions.

| Workload | Object | Array | Bytecode function | Mapped arguments | Other |
|---|---:|---:|---:|---:|---|
| Splay | 583199 | 281601 | 4 | 0 | 4 |
| EarleyBoyer | 2651054 | 1892 | 40796 | 58412 | 4 + 10 boxed strings |
| RayTrace | 655799 | 30 | 3 | 1 | 4 + 12 for-in iterators |

Plain objects by storage, property count and number of refcounted
values. All had normal descriptors. Only EarleyBoyer freed plain
objects during cycle removal (77,688).

| Workload | Storage | Properties | Objects by RC count (0, 1, 2, ...) |
|---|---|---:|---|
| Splay | inline | 1 | 0, 1 |
| Splay | inline | 2 | 0, 0, 554400 |
| Splay | separate | 4 | 3, 3466, 21897, 3432 |
| EarleyBoyer | inline | 0 | 2 |
| EarleyBoyer | inline | 1 | 0, 7 |
| EarleyBoyer | inline | 2 | 356, 1143738, 1506951 |
| RayTrace | inline | 1 | 0, 22334 |
| RayTrace | inline | 2 | 0, 9070, 33280 |
| RayTrace | inline | 3 | 503221, 0, 47 |
| RayTrace | inline | 5 | 0, 19 |
| RayTrace | separate | 3 | 2, 24240, 53703, 1 |
| RayTrace | separate | 4 | 0, 0, 0, 0, 10 |
| RayTrace | separate | 5 | 0, 1, 0, 0, 0, 20 |
| RayTrace | separate | 6 | 0, 0, 0, 1, 780 |
| RayTrace | separate | 7 | 0, 0, 10, 0, 9040 |
| RayTrace | separate | 9+ | 0, 0, 20 |

In a separate 5s native Splay profile (3,520 Wasm samples), resolving
the closest QuickJS caller with ParseMacSample and the perf map gave
156 _platform_memmove and 65 wasmtime_builtin_memory_copy self samples
(6.28% combined). JS_ConcatString2 accounted for 123 + 48 and
JS_NewArrayFrom for 26 + 15. The remaining nine were in js_realloc_rt,
JS_ToStringInternal and qjs_rt_put_field_ic. The temporary probe counted 563,200
copies of each operand in JS_ConcatString1 (22,399,872 bytes combined)
and 281,602 copies in JS_NewArrayFrom (22,528,024 bytes). Each leaf
concatenates twice and creates a ten-number array. These variable-size
copies lower to Wasm memory.copy within the guest heap. Sample counts
and source counts cannot apportion the entire earlier 6.1 points.
Try specializing the existing plain release branch for two data slots,
using the numeric array invariant at release and avoiding short bulk
copies on construction and concatenation.

### Changes and risks

431c986 specializes the existing plain-object branch for exactly two
inline normal properties, including refs to the same child. It keeps
the existing prototype, pin, weak-link and GC-phase exclusions, unlinks
the object and sets free_mark as before. Both slots go through
JS_FreeValueRT in order, so the iterative zero-refcount list still
handles nested destruction. Shape release is unchanged, including the
extra references from #6. No change to cycle removal, descriptor
fallback, allocator accounting or object layout.

Fast array release skips the element walk when aot_num_elems proves
all elements are numbers. This relies on the same store invariant as
generated numeric element writes. A missed transition could leak a
reference. JS_NewArrayFrom copies and classifies up to 16 elements in
one pass after successful allocation. It still consumes the arguments
on failure. Flat Latin-1 concatenation into fresh storage uses fixed
8- or 16-byte copies for operands of 8–48 bytes. End stores may overlap
within the destination but never read or write past either range.
Other lengths use memcpy as before.

Tests cover a 100,000-link chain, aliased children, a cycle, WeakMap,
WeakRef and FinalizationRegistry observation, numeric-to-object array
stores, mixed literals, short string boundaries and recovery after
heap exhaustion. The Linux build adds 686 bytes to qjs.wasm and leaves
qjs.symbols byte-identical. No MIR output or ABI change (mir-v23).

A second 5s native Splay profile found 12 copy samples among 3,552
Wasm samples (0.34%), none under the two targeted callers. This
checks the attribution only. The second profile ran during verification
with two Go and Rayon threads each, so compare elapsed time using the
paired runs below.

### Paired elapsed time

A is 5f63109 and B is the runtime in 431c986. Apple M5 Ultra, Web
Tooling 4a12828c6a1eed02a70c011bd080445dd319a05f. Ran go test -c
binaries from benchmarks with GOMAXPROCS=3 and RAYON_NUM_THREADS=3.
Each side ran in a fresh process in order AB BA AB BA AB per group.
The target group used 2s per workload separately for qngg-aot and
qngg. The other five Octane cases ran as one group at 500ms each.
Web Tooling used 500ms per workload, one workload per process with
up to two different workloads running concurrently. Some non-target
Octane runs overlapped verification and profiling. Rejected any process
reaching one-minute load 8 at launch, one-second samples or exit.
Times are medians. Changes are B/A minus one, with geometric means
of workload ratios for the full AOT suites.

Retained one-minute loads were 3.46–4.74 on AOT targets, 2.97–3.68
on interpreter targets, 3.33–7.80 on remaining Octane workloads and
4.26–7.67 on Web Tooling. Four processes were discarded and repeated.

| Engine | Workload | A ns/op | B ns/op | Change | Paired changes (%) |
|---|---|---:|---:|---:|---|
| qngg-aot | RayTrace | 4,812,583 | 4,855,905 | +0.90% | -0.3, +2.2, +0.0, +3.1, +1.3 |
| qngg-aot | EarleyBoyer | 19,823,932 | 20,043,992 | +1.11% | +0.9, -1.2, +1.5, -1.4, +2.6 |
| qngg-aot | Splay | 632,386 | 592,462 | -6.31% | -6.3, -7.8, -7.7, -4.5, -3.9 |
| qngg | RayTrace | 29,122,753 | 28,847,140 | -0.95% | +0.6, +0.0, -0.5, -1.3, -0.3 |
| qngg | EarleyBoyer | 82,243,586 | 82,964,647 | +0.88% | +2.3, +0.9, -0.8, -0.7, +0.4 |
| qngg | Splay | 1,448,780 | 1,429,273 | -1.35% | +3.7, -2.0, -0.9, -2.1, -5.5 |
| qngg-aot | Richards | 354,146 | 362,348 | +2.32% | +0.8, +2.8, +4.2, -2.0, +1.6 |
| qngg-aot | DeltaBlue | 843,770 | 814,064 | -3.52% | -3.7, -0.3, -1.9, -2.3, -0.8 |
| qngg-aot | Crypto | 5,788,558 | 5,860,798 | +1.25% | +3.4, +1.7, +17.2, +0.2, -3.3 |
| qngg-aot | RegExp | 15,440,015 | 15,659,713 | +1.42% | -1.2, +4.8, +2.5, -3.2, +0.9 |
| qngg-aot | NavierStokes | 2,547,568 | 2,540,037 | -0.30% | -1.3, +2.0, -0.2, -1.0, -0.7 |
| qngg-aot | acorn | 339,645,792 | 344,559,146 | +1.45% | +5.2, -0.4, +6.0, -5.9, +2.0 |
| qngg-aot | babel-minify | 162,861,344 | 168,438,180 | +3.42% | +7.9, +2.8, -2.3, -1.6, +2.2 |
| qngg-aot | babel | 179,783,292 | 178,393,167 | -0.77% | +5.6, -3.8, -0.2, +3.7, -3.2 |
| qngg-aot | babylon | 279,470,000 | 279,368,417 | -0.04% | -2.8, -0.2, +1.4, -0.5, -0.2 |
| qngg-aot | buble | 190,230,347 | 196,598,417 | +3.35% | +0.8, +3.0, +7.0, -0.1, +6.2 |
| qngg-aot | chai | 140,716,375 | 138,292,792 | -1.72% | -1.2, -2.3, -7.7, -0.8, -1.5 |
| qngg-aot | coffeescript | 265,799,688 | 268,708,562 | +1.09% | +1.1, +2.2, +2.5, -1.8, -3.0 |
| qngg-aot | espree | 362,611,896 | 367,418,334 | +1.33% | -0.7, +3.1, -1.1, +1.1, +6.2 |
| qngg-aot | esprima | 291,598,042 | 292,555,020 | +0.33% | -1.1, -1.1, +0.3, -0.3, -1.9 |
| qngg-aot | jshint | 198,517,556 | 196,931,903 | -0.80% | +3.1, -1.1, -2.5, -1.2, -0.2 |
| qngg-aot | lebab | 221,452,695 | 218,941,972 | -1.13% | -0.1, -2.3, -1.9, -0.4, -2.7 |
| qngg-aot | postcss | 213,276,208 | 211,299,931 | -0.93% | -0.8, -0.8, +1.2, -2.6, -8.0 |
| qngg-aot | prepack | 183,440,958 | 181,371,389 | -1.13% | +2.4, -2.9, +2.9, -1.0, -4.8 |
| qngg-aot | prettier | 238,211,153 | 242,906,139 | +1.97% | -2.2, +2.5, -2.9, +3.2, +3.8 |
| qngg-aot | source-map | 188,734,264 | 184,465,444 | -2.26% | -1.3, -3.3, -0.2, +0.3, +0.8 |
| qngg-aot | terser | 81,829,137 | 82,101,643 | +0.33% | -0.8, -2.1, +0.1, -1.3, +1.9 |
| qngg-aot | typescript | 135,097,062 | 137,931,792 | +2.10% | +0.5, +3.0, +2.8, -3.7, -1.0 |
| qngg-aot | uglify-js | 318,129,062 | 314,003,771 | -1.30% | -0.7, -3.3, -0.9, +1.4, -5.9 |

Splay improved in all five AOT pairs (6.31% by medians) and four
interpreter pairs (1.35%). The smaller interpreter result is uncertain.
EarleyBoyer and RayTrace showed no convincing gain. The combined
change cannot isolate pair release from the string and array work.
The full AOT time geomean decreased 0.43% on Octane and increased
0.28% on Web Tooling. Richards and Bublé slowed in four pairs each.
The largest median slowdown was babel-minify (+3.42%, three slower
pairs). Short regression windows, load changes and concurrent runs
limit precision. Keep the repeatable Splay win and stop here.

Go build, Windows vet, benchmark vet, golangci-lint (zero issues),
gofmt and uncached full tests passed. QNGG_MIR_VERIFY=all passed
the payload tests, array numeric bit, slab allocation, initial shapes,
baseline array and object literal GC stress and refcounted escape parity.
