# Profiling qngg

This page covers how to find out where a workload running under qngg spends
its time, and how to read the results. Performance reports should be produced
by `scripts/profile-report.sh`, not assembled by hand, so that every report is
measured, symbolized and categorized the same way.

## Quick start

```bash
scripts/profile-report.sh                       # all 8 Octane suites, ~1 minute each
scripts/profile-report.sh '^(Richards|Splay)$'  # a regexp selects workloads
scripts/profile-report.sh -no-native DeltaBlue  # guest profile and overhead only
scripts/profile-report.sh -set webtooling       # the 18 Web Tooling Benchmark workloads
scripts/profile-report.sh -h                    # all flags
```

Flags go before the regexp. The script builds
[`benchmarks/cmd/profile-report`](../benchmarks/cmd/profile-report) and writes
`profile-reports/<date>-<time>/report.md` (git-ignored). The raw artifacts sit
next to the report:

| file | contents |
|---|---|
| `report.md` | the report |
| `<w>.native.txt`, `<w>.native.json` | native samples, categorized (text tables and `profile.NativeReport`) |
| `<w>.sample.txt` / `<w>.perf.txt`, `<w>.perf.data` | raw sampler output (macOS `sample` / Linux `perf script`, `perf record`) |
| `<w>.perf.map` | Wasmtime's perf map of the sampled process |
| `<w>.native-run.json` | iterations of the sampled run and the runtime's modules (`qngg.ProfileModule`) |
| `<w>.guest.json` | guest profile in the Firefox Profiler format, symbolized: open it at <https://profiler.firefox.com> |
| `<w>.guest.txt`, `<w>.guest-run.json` | guest profile, categorized |
| `<w>.overhead.json` | ms per iteration for each configuration |

Requirements for native sampling:

- **macOS**: `/usr/bin/sample`, which ships with the OS.
- **Linux**: `perf` (the `linux-tools` or `linux-perf` package). Sampling another
  process needs `sysctl kernel.perf_event_paranoid=1` or lower (or root).

If the sampler is missing, `profile-report` stops before running anything and
says so. Pass `-no-native` to skip native sampling. Other platforms are not
supported for native sampling.

## What the tool runs

Every phase of every workload runs in a fresh child process.

1. **Native sampling (primary).** The workload warms up on a runtime created
   with `qngg.WithPerfMap()`. Warm-up ends when the store's module count has not
   changed for 3 iterations, which means tier-up and speculation have settled.
   The workload then runs in a loop while `sample` or `perf record -g` records
   the whole process for `-native-duration`. Each sampled address is resolved
   with the process's perf map, bound to the runtime's modules
   (`Runtime.ProfileModules`), and named with qjs.symbols and the AOT
   compiler's function labels. The result is categorized with
   `profile.DefaultRules`.
2. **Guest profile (secondary).** The workload warms up the same way on a runtime
   created with `qngg.WithProfiling()`. Wasmtime's guest profiler then samples
   its wasm call stack every `-interval` for `-guest-duration`.
3. **Overhead.** The time per iteration is measured on a plain runtime, with
   `WithPerfMap`, with `WithProfiling`, and with `WithProfiling` while sampling.
   Each configuration gets its own warmed-up runtime.

## Reading the report

- **Machine.** Note the load average at the start and end. A loaded machine
  makes ms/iter and overhead numbers noisy, but percentages less so.
- **Summary.** One row per workload with its native self time per category
  group: compiled JS (all AOT tiers), regexp, AOT runtime helpers, property
  access, GC/refcounting, allocator, strings, builtins, calls/closures/interpreter, and host.
  The calls category includes dispatch to compiled functions and C builtins.
  Its self time alone cannot identify time interpreting bytecode.
  It also shows the top native function and the share of busy samples on
  threads without wasm.
- **Overhead.** The cost of `WithPerfMap` should be zero; it only writes the
  perf map when code is compiled. `WithProfiling` costs the epoch checks it
  compiles into the code, a few percent. Sampling adds the stack walks.
- **Per workload:**
  - **Categories.** Native and guest self/total % side by side, sorted by native
    self.
  - **Top native self functions.** Where the CPU is, including qjs C functions,
    compiled JS functions (`name file.js:line`, with `[fast ABI]` for the
    fast-call body of a function), compiler helpers (`$...`), and host
    functions.
  - **Top JS functions.** Each sample goes to the innermost compiled JavaScript
    function on the stack. That includes the helpers, builtins, allocator and
    GC work it calls, but not other compiled JS functions. The table is sorted
    by the guest view, with the native share next to it. Module names such as
    `spec#1` are numbered per process, so the two runs can number them
    differently.
  - **Background.** Busy samples of threads without wasm: Cranelift compiling
    tier-up code, the Go GC, and other work.

**self%** counts samples whose innermost frame is the row. **total%** counts
samples with the row anywhere on the stack; recursion counts once. Native
percentages are of the samples with wasm on the stack, which means the
JavaScript thread while it is busy.

### Host frames

Native samples include the code below wasm: Wasmtime builtins such as
`wasmtime_builtin_memory_copy`, trampolines (`array_to_wasm_trampoline`,
`wasm_to_array_trampoline`), Go host functions, the Go runtime, and libc
(`_platform_memmove`). When the innermost frame of a sample with wasm on the
stack is such a function, it appears as a frame of module `host` in category
"host (Go, Wasmtime runtime)". The guest profiler cannot see these frames.

## The guest profiler's bias

Wasmtime's guest profiler can only sample when the code reaches an epoch
check, and Cranelift places those at function entries and loop headers. A
sample requested by the timer lands at the next check after it. So the time of
a function without loops is credited to whichever check comes next: a loop
header in its caller, or the entry of the next function it calls. This has
three effects:

- Leaf functions without loops are underweighted, and their callers' loops are
  overweighted. In a controlled test, a leaf doing over 99% of the work got
  349 samples, and the loop calling it got 1725.
- Leaf frames show up at one or two addresses per function: the checks.
- Host time is invisible: Go callbacks, Wasmtime builtins (memory copies, table
  growth) and trampolines are credited to the wasm around them.

Use guest profiles for the JavaScript-level view and for flame graphs of who
calls whom. Use native samples for where the CPU actually goes. When the two
disagree about self time, trust the native numbers.

## Perf maps

`qngg.WithPerfMap()` runs a runtime on an engine with Wasmtime's perf-map
profiling strategy. Every function the engine compiles is appended to
`/tmp/perf-<pid>.map` as `address size name`. `perf` and samply read this file
on their own; for macOS `sample`, package `profile` resolves the addresses.

- Runtimes with the option get engines of their own, so other runtimes are
  unaffected and their code stays out of the file. The generated code is the
  same as without the option.
- QuickJS and AOT modules have no name section, so Wasmtime calls their
  functions `wasm[0]::function[N]`. N counts imported functions, and every
  module is `wasm[0]`. `profile.ParsePerfMap` splits the file into modules.
  `PerfMap.Bind` matches each one, by function and import counts in compile
  order, to the modules `Runtime.ProfileModules` lists.
- A module compiled in the background but not instantiated yet is in the file
  but not in the store, so it stays unbound; the report counts these. When a
  freed module's addresses are reused by a later module, the later module
  wins.
- qngg never removes the file. `profile-report` copies it into the output
  directory and deletes the original.

## Dumping AOT modules

Set `QNGG_AOT_DUMP` to an existing directory to keep every module the AOT
pipeline compiles (MIR O0, shared, MIR O2 and Tier 2). Each
module is written as `<pid>-<seq>.wasm` (the emitted Wasm),
`<pid>-<seq>.cwasm` (Wasmtime's compiled form) and `<pid>-<seq>.txt` (module
kind, the number of imported functions, and one line per function with its
`wasm[0]::function[N]` name, internal name and source label, such as
`item1.fast	loopInline bench.js:18 [fast ABI]`). `seq` counts modules in
compile order; the `.txt` file is written when the module is instantiated.

```bash
mkdir /tmp/aot
QNGG_AOT_DUMP=/tmp/aot go run ./benchmarks/cmd/profile-report -h   # any qngg program
wasm-tools print --print-offsets /tmp/aot/123-3.wasm > m.wat
wasmtime objdump --addresses --addrmap --funcs all /tmp/aot/123-3.cwasm > m.s
```

`objdump --addrmap` tags each machine instruction with the Wasm offset it was
compiled from, which matches the offsets `--print-offsets` prints. With a perf
map (above), native samples then resolve to Wasm instructions. Dumping is a
debugging aid: it is best effort, ignores write errors and costs one extra
serialization per module.

## Using the APIs directly

```go
rt, _ := qngg.New(qngg.WithProfiling())
// ... warm up ...
p, _ := rt.StartProfile(time.Millisecond)
// ... run the workload ...
data, _ := p.Stop()                       // Firefox Profiler JSON
syms, _ := profile.LoadSymbols("internal/qjswasm/qjs.symbols")
opts := profile.Options{QJSSymbols: syms}
rep, _ := profile.Analyze(data, p.Modules(), opts)
_ = rep.WriteText(os.Stdout, 20)
```

For native samples, use `profile.ParseMacSample` or `profile.ParsePerfScript`,
then `profile.ParsePerfMap`, `PerfMap.Bind(rt.ProfileModules())` and
`profile.AnalyzeNative`.

## Adding workloads

`profile-report -set <name>` selects a set from `workload.Sets` in
[`benchmarks/internal/workload`](../benchmarks/internal/workload). A set is a
function returning `[]workload.Workload`. Each workload has a `Start` function
that creates a runtime with the given options and returns a `Session`, which
runs one iteration at a time (`Iterate`), checks its results (`Verify`) and
cleans up (`Close`). Two sets exist: `octane` (`octane.go`, the default) and
`webtooling` (`webtooling.go`, the V8 Web Tooling Benchmark; build its bundles
first with `scripts/fetch-web-tooling.sh`). Other workloads, such as the
scenario benchmarks, plug in the same way.
