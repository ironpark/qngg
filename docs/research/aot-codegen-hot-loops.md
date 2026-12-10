# AOT code generation in hot loops: Richards and NavierStokes

Status: research note (December 2026), measured at commit `0f73b50`. Nothing
here changes the compiler. The only code that came out of it is the
`QNGG_AOT_DUMP` facility ([profiling.md](../profiling.md#dumping-aot-modules)),
which this note relies on.

## Summary

Both benchmarks spend 98-99.7% of their samples in AOT-compiled code, so the
gap to V8 is the quality of that code, not the time spent in the interpreter
or the runtime.

| | qngg-aot | V8 (node 22, Turbofan) | gap |
|---|---|---|---|
| Richards, ms/iteration | 0.48-0.50 | 0.056 | 8.8x |
| Richards, instructions/iteration | 15.67 M | 1.47 M | 10.7x |
| Richards, cycles/iteration (IPC) | 2.29 M (6.85) | 0.21 M (6.9) | 10.9x |
| NavierStokes, ms/iteration | 3.29 | 1.85-1.91 | 1.7x |
| NavierStokes, instructions/iteration | 98.1 M | 44.9 M | 2.2x |
| NavierStokes, cycles/iteration (IPC) | 14.76 M (6.65) | 8.0 M (5.6) | 1.8x |

IPC is the same as V8's. The gap is the number of instructions executed, not
stalls, so it comes from what the compiler emits.

**Richards** (all hot functions run in Tier 1.5): the program is about 40,000
small method calls and 41,000 reads of global "constants" per iteration.

- A method call that is not inlined costs about 184 instructions more than
  the inlined body (micro-benchmark below). About 21,700 calls per iteration
  are not inlined, so that is roughly 4 M instructions, about 26% of the
  total.
- Each read of a constant global (`STATE_SUSPENDED`, `ID_IDLE`, ...) costs
  about 32 instructions. V8 compiles them to 0. Folding them by hand saves
  8.5% of instructions and 8.7% of wall time.
- Property reads walk the IC entry table (2 to 4 shape comparisons), then check
  `proto_epoch`. Every value copy also does a refcount dup and a free, and
  every number pays a tag check. Even V8 without inlining is 4.7x faster than
  qngg (0.106 ms), so calls alone do not explain the gap.
- Interrupt polls and stack checks are not the problem: removing both saves
  1.8% of instructions and no measurable time.

**NavierStokes**: `lin_solve` (64% of samples) runs in Tier 1.5, its loop
versioned and bounds-checked once in the preheader.

- One inner iteration is 92 arm64 instructions and about 3.2 ns. The C floor
  with JS evaluation order is 2.45 ns, and V8 reaches it.
- NaN-boxing (tag check and decode per load, box plus an old-value refcount
  check per store) costs about 24%. The rest is an f64 loop counter, spills
  and constants reloaded from the stack: 26% of the loop's instructions are
  stack accesses.
- `project` and `set_bnd` stay in Tier 1. `project`'s speculation is rejected
  at install and is never retried. `set_bnd` has no IC sites, so it never gets
  a speculation budget.
- `lin_solve` cannot use Tier 2 because it uses plain `Array`s and mutable
  captured variables.

## Method

- Machine: Apple M5 Ultra, macOS. The load average during runs was 8-20,
  because other agents were building in parallel. Every A/B comparison was
  therefore run interleaved: 7 rounds of 1 s per variant after 3 s of warm-up,
  reporting the median. Instruction counts are much less noisy than time, so
  most conclusions rest on them.
- Instruction and cycle counts come from `/usr/bin/time -l` (instructions
  retired, cycles elapsed). Each count is differential:
  (run with N iterations − run with 0 iterations) / N, after the same warm-up.
  With asynchronous speculation, which batch installs when varies from run to
  run (15.7 M vs 15.8 M per iteration), so per-feature comparisons use
  synchronous speculation (`SyncSpeculate`, 16.44 M, deterministic).
- Native profiles: `xctrace` Time Profiler, the Wasmtime perf map
  (`qngg.WithPerfMap`), modules dumped with `QNGG_AOT_DUMP`,
  `wasmtime objdump --addresses --addrmap` and
  `wasm-tools print --print-offsets`. Each sample maps to a machine
  instruction and, through the address map, to the Wasm instruction it was
  compiled from.
- V8: node 22 with `--cpu-prof` for profiles, and the same `/usr/bin/time -l`
  difference for instruction counts. Lower tiers came from
  `--max-opt=1` (Sparkplug) and `--no-opt --no-sparkplug` (Ignition), and
  `--no-turbo-inlining` turned off inlining. The node build did not honor the
  Maglev-only flags, so no Maglev numbers.
- Experiments that changed the runtime (no interrupt checks, no stack checks,
  epoch interruption, Cranelift opt-level and register allocator, retrying
  speculation) were scratch patches, not committed.

## Which tier runs the hot code

### Richards

Every hot function is in the single Tier 1.5 batch (`SpeculatedFunctions` 19,
`InlinedCallSites` 8-9, `SpecUnboxedFields` 6-7, `Tier2Functions` 1). In the
table, *samples* is the share of all native samples.

| function (richards.js) | Wasm function | ABI | samples |
|---|---|---|---|
| `Scheduler.schedule` | f13 | normal | 27.2% |
| `TaskControlBlock.run` | item1.fast | fast | 16.5% |
| `HandlerTask.run` | item2.fast | fast | 12.7% |
| `Scheduler.queue` | item7.fast | fast | 6.8% |
| `DeviceTask.run` | item4.fast | fast | 5.4% |
| `TaskControlBlock.checkPriorityAdd` | item11.fast | fast | 4.1% |
| `IdleTask.run` | item5.fast | fast | 3.9% |
| `WorkerTask.run` | item3.fast | fast | 3.7% |
| `$lazy_frame_enter` | helper | - | 3.3% |
| `Packet.addTo` | item6.fast | fast | 2.8% |
| `Scheduler.release` | item10.fast | fast | 2.5% |
| `Scheduler.holdCurrent` | item9.fast | fast | 2.0% |

None of these can move to Tier 2. Tier 2 compiles numeric kernels only: it
handles numbers and TypedArrays, not objects, properties or calls. Tier 1.5
is the ceiling for this code, so the fixes have to go into Tier 1.5.
`schedule` calls `TaskControlBlock.run` directly. The call is guarded by the
callee's identity, `proto_epoch` and the `aot_slot` of the callee's bytecode.

### NavierStokes

| function | tier | samples | V8 share |
|---|---|---|---|
| `lin_solve` | Tier 1.5 (loop-versioned) | 63.8% | 0.7% (inlined into `project`) |
| `project` | **Tier 1** | 12.3% | 87.8% incl. inlined `lin_solve` |
| `advect` | Tier 1.5 | 7.3% | 7.0% |
| `set_bnd` | **Tier 1** | 4.6% | 1.0% |
| `addFields` | Tier 1.5 (fast ABI) | 3.0% | 1.3% |

The Tier 2 module compiles only one trivial function. `lin_solve` is out of
reach for two reasons:

- Its arrays are plain `Array`s (`new Array(size)`).
- `width`, `height`, `rowSize` and `iterations` are captured variables that
  `setResolution` assigns, so they are mutable.

`project` and `set_bnd` stay in Tier 1 for different reasons:

- **`project`**: its speculative compile is rejected at install.
  `verifyLiveTargets` fails an intrinsic `checkGlobalChain` check for
  `Math.sqrt`. The global object's shape probably changed between compile and
  install: the harness's sloppy `this.result = 0` adds a global property.
  `installReadyEntry` then sets `specDone`, and a rejection is never retried.
  `prepareFrame` is rejected the same way.
- **`set_bnd`**: it has no IC sites, and the speculation budget is only armed
  when `ic_count > 0`. Its companion is compiled with the batch but never
  installed. `lin_solve` calls it through `$call2`.

Retrying a rejected install (a scratch patch: reset to idle and re-arm the
budget) got `project` into Tier 1.5. It saved nothing: 98.58 M vs 98.14 M
instructions. Moving these functions up a tier is not worth much on its own.
What counts is the quality of the Tier 1.5 code.

## Richards: what a call costs

### Call counts

Counted by instrumenting the source in node, per iteration:

- **40,465 method calls**: `isHeldOrSuspended` 10,671, `TaskControlBlock.run`
  6,573, `DeviceTask.run` 2,777, `HandlerTask.run` 2,328,
  `suspendCurrent`/`markAsSuspended` 2,324, `queue`/`checkPriorityAdd` 2,322,
  `Packet.addTo` 2,008, `markAsRunnable` 1,479, `IdleTask.run` 1,000,
  `release` 999, `markAsNotHeld` 999, `holdCurrent`/`markAsHeld` 928,
  `WorkerTask.run` 468.
- **41,285 global variable reads**: `STATE_SUSPENDED` 12,442, `STATE_HELD`
  11,599, `STATE_SUSPENDED_RUNNABLE` 6,576, `DATA_SIZE` 3,204, ...

That works out to 387 qngg instructions per call against V8's 36. The
functions with their own rows in the profile account for about 21,700 calls
that are not inlined. The rest (`isHeldOrSuspended`, `markAs*`) are inlined.

### Micro-benchmark: one monomorphic call

`callcost.js`, scratch: the loop `s = (s + o.get(i)) | 0` with
`A.prototype.get = function (x) { if (x < 0) {...12 statements...} return this.v + x; }`.
The dead branch keeps `get` over the inliner's limit of 64 instructions. The
variant has the same body written into the loop.

| variant | instructions per loop iteration |
|---|---|
| call (`get` in Tier 1.5, fast ABI) | 303-308 |
| body written inline | 123-124 |
| **cost of the call** | **~184** |

The callee's hottest path is 140 arm64 instructions, for the JS
`return this.v + x`. Trimmed and annotated:

```
; --- Cranelift prologue: frame, stack-limit check, 5 callee-saved pairs (13)
stp x29,x30,[sp,#-16]! ; mov x29,sp ; ldur x16,[x2,#8] ; ldur x16,[x16,#0x18]
add x16,x16,#0xd0 ; cmp sp,x16 ; b.lo trap
stp x27,x28 / x25,x26 / x23,x24 / x21,x22 / x19,x20 ; sub sp,sp,#0x70
; --- memory base from vmctx, ctx->rt, two bytecode constants from memory (9)
ldr x14,[x2,#0x30] ; ldr x19,[x14] ; add x14,x19,w4,uxtw ; ldr w20,[x14,#8]
mov w13,#0x2dac ; movk w13,#0xa,lsl#16 ; ldr w0,[x19,x13] ; stur x0,[sp,#0x60]
ldr w26,[x19,#0xa2e00]                       ; IC table of this bytecode
; --- `this`: object tag check + refcount dup (12)
lsr x14,x6,#32 ; cmp w14,#-1 ; b.eq ... ; cmp x5,#0xffff_fff7_0000_0000
ldr w1,[x19,w0] ; add w1,w1,#1 ; str w1,[x19,w0]
; --- `x < 0` on a NaN-boxed argument: float check, int check, scvtf, fcmp (~20)
mov x0,#0x900000000 ; add x0,x23,x0 ; mov x1,#0x1100000000 ; cmp x0,x1
stur x2,[sp,#0x48] ; stur x1,[sp,#0x50] ; stur x0,[sp,#0x58]   ; spills
b.hs ... ; cmp x23,#1<<32 ; scvtf d0,w23 ; movi v1.2s,#0 ; fcmp d0,d1 ; ...
; --- `this.v`: IC lookup over shape_id with a table walk, then the slot (~22)
ldr w0,[obj+0xc] ; ldr w1,[shape+0x28] ; cbz w1 ; ldr w4,[ic+0x600] ; cmp w1,w4
ldr w2,[entry+0xc] ; cbz w2 ; ldr w0,[obj+0x10] ; ldr w1,[entry+4] ; ldr x5,[props+off]
cmp x5,#0xffff_fff7_0000_0000 ; b.lo ...      ; result dup check
; --- int + int with overflow check (10)
orr x1,x5,x23 ; cmp x1,#1<<32 ; b.lo ; add w0,w5,w23 ; sxtw ; sxtw ; add ; cmp ; b.eq
; --- free `this`: refcount decrement and test (8)
ldur x5,[sp,#0x38] ; sub w0,w5,#4 ; ldr w1,[x19,w0] ; sub w2,w1,#1 ; cmp ; b.gt ; str
; --- epilogue (8)
add sp,sp,#0x70 ; ldp x19..x28 (5) ; ldp x29,x30 ; ret
```

The call site (179 instructions per loop iteration on the caller's hottest
path) adds the following:

- An IC lookup for `o.get`, with a `proto_epoch` load from `ctx+1052` and a
  refcount dup and free of the function value.
- Boxing the f64 loop counter `i` into an argument, about 18 instructions,
  because `i` lives as an f64.
- A `cur_pc` store (`str w0,[x24,#0x1c]`) before the call.
- The guards for a direct call: callee identity, `proto_epoch == 70`, and two
  `aot_slot` words of the bytecode.
- Six argument reloads from the stack, and an exception-tag check on the
  result.
- 56 stack spills or reloads on that path, 31%.

### Fixed cost per call in a real function

`TaskControlBlock.run` (item1.fast) puts 14.6% of its samples (810 of 5,560)
before its first JS operation:

- the Cranelift prologue;
- `ctx->interrupt_counter--` in memory (load, subtract, store) with a poll
  branch;
- shadow stack frame allocation: `global.get __stack_pointer`, −96, a
  `rt->stack_limit` (offset 884) compare and `global.set`;
- loads of the bytecode's constants and IC table pointer
  (`i32.load offset=12/96` from a constant address).

Ablations, in synchronous mode:

| variant | Richards instructions/iteration | vs `sync` |
|---|---|---|
| `sync` | 16.44 M | |
| no interrupt counter (scratch) | 16.37 M | −0.5% |
| no stack-limit check (scratch) | 16.19 M | −1.5% |
| both | 16.14 M | −1.8% |
| epoch interruption (`InterruptStrict`) | 16.98 M | +3.3% |

In wall-clock time, interleaved, with the default configuration, both removed
measured 0.507 ms against 0.495 ms: no gain. Interrupt and stack checks are
cheap. The per-call cost lies elsewhere:

- the refcount dup and free of `this`, arguments and function values: 2
  read-modify-writes per value;
- `$lazy_frame_enter` with its `cur_pc` stores: 3.3% of samples on their own;
- the call-site guards;
- argument marshalling through stack slots;
- callee-saved register saves in callees that are too big for their bodies to
  stay in registers.

### Global constants

`richards-constfold.js` (scratch) replaces every read of the 13 top-level
constants with its literal:

| | instructions/iteration | wall time (median of 7) |
|---|---|---|
| default | 15.66 M | 0.495 ms |
| constants folded | 14.32 M (−8.5%) | 0.452 ms (−8.7%) |
| `sync` | 16.44 M | |
| `sync`, constants folded | 15.14 M (−7.9%) | |

That is about 32 instructions per read: a global-variable IC (check
`global_var_obj`'s shape_id against the IC, load the slot), a TDZ check, a
dup, and a number decode before the comparison. V8 compiles such reads to an
immediate. A global cell that has never been written since its first store is
treated as constant, and a write deoptimizes the dependent code. The Maglev
post says Maglev can "embed stable globals" this way.

### Where the instructions go

Hottest paths, classified by machine instruction. *Constants* counts
`mov`/`movk` immediates, mostly the NaN-boxing constants rebuilt over and
over.

| path | instructions | stack spill/reload | memory load/store | branch | compare/select | constants | prologue/epilogue pairs |
|---|---|---|---|---|---|---|---|
| `TaskControlBlock.run`, entry to return | 342 | 13% | 18% | 16% | 14% | 12% | 4% |
| `get` callee | 140 | 13% | 13% | 14% | 11% | 15% | 9% |
| `loopCall` loop body | 179 | 31% | 10% | 17% | 14% | 8% | - |

### Tiers and inlining

- Speculation pays for itself: without it (`nospec`) Richards takes 0.864 ms
  instead of 0.495 (1.75x).
- V8 without inlining (`--no-turbo-inlining`) takes 0.106 ms, about half its
  normal speed. Sparkplug, a non-optimizing tier, executes 22.0 M instructions
  and takes 0.77 ms, so qngg beats it. The Ignition interpreter takes 1.42 ms.
- So qngg sits between Sparkplug and Turbofan without inlining. Inlining is
  worth 2x to V8, but V8's per-operation code is also 4-5x leaner.

## NavierStokes: the `lin_solve` inner loop

```js
for (var i = 1; i <= width; i++)
    lastX = x[currentRow] = (x0[currentRow] + a*(lastX+x[++lastRow]+x[++nextRow]+x[++currentRow])) * invC;
```

This is the hottest path through the versioned loop, which is in Tier 1.5.
The preheader has already checked bounds and array kinds. It is 92 arm64
instructions, with samples as recorded:

```
2939  sub  w26,w26,#1 ; cmp w26,#0 ; b.le poll    ; interrupt countdown in a register
      ldur q0,[sp,#0x30] ; ldur q1,[sp,#0xb0]    ; i and width as f64, from the stack
      fcmp d1,d0 ; stur q0,[sp,#0x30] ; stur q1,[sp,#0xb0] ; cset ; tst ; b.eq exit
      ; x0[currentRow]: address, load, float check, decode (10)
  16  ldr x0,[sp,#0x190] ; add w1,w0,w25,lsl#3 ; ldr x0,[x19,w1,uxtw]
      mov x1,#0x900000000 ; add x1,x0,x1 ; mov x2,#0x1100000000 ; cmp x1,x2 ; b.hs slow
      add x0,x0,x28 ; fmov d0,x0                 ; x28 = 0x7ff8000000000000
      ; x[++lastRow], x[++nextRow]: same 10 each, the index read from the stack
      ; x[++currentRow]: same, plus an int-tag test (cmp x0,x24 ; scvtf)
      ldr x5,[x19,w13,uxtw]                       ; old value of x[currentRow]
      fadd ; fadd ; fadd ; ldur q2,[sp,#0x40] ; fmul ; fadd ; ldur q1,[sp,#0x60] ; fmul
      ; box the result: NaN canonicalization, the constant reloaded from the stack
      mov x14,v18.d[0] ; sub x14,x14,x28 ; fcmp d18,d18 ; ldr x0,[sp,#0x2b8]
      stur q18,[sp,#0x80]                         ; lastX spilled
      csel x14,x14,x0,eq ; str x14,[x19,w13,uxtw] ; store
2191  ldr x0,[sp,#0x2c8] ; cmp x5,x0 ; b.hs free  ; old value refcounted? constant from stack
      ldr q24,[sp,#0x280] ; fadd d0,d0,d24 ; stur q0,[sp,#0xb0]  ; i += 1.0, 1.0 from stack
      mov x25,x27 ; stur x22,[sp,#0x50] ; stur x21,[sp,#0x70]
 172  ldr x0,[sp,#0x138]
 233  stur x0,[sp,#0xa8] ; stur x0,[sp,#0xc0] ; str x0,[sp,#0x108] ; str x0,[sp,#0x118]
      b loop
```

By kind: 24 stack accesses (26%), 17 integer ALU, 12 compare/select,
12 branches, 8 constant materializations, 8 FP, and 6 loads/stores to the
array. Three causes stand out:

- **Frame-state copies.** The Wasm loop ends by copying several locals
  (`local.get 81 / local.set 85`, `13 -> 86`, `82 -> 87`, `83 -> 88`,
  `80 -> 89`). They keep values alive for the bail-out path. Cranelift turns
  them into the four stores of the same `x0` to four stack slots at the end
  of the loop.
- **Constants reloaded from spill slots.** The canonical NaN
  (`[sp,#0x2b8]`), the refcount threshold `0xfffffff700000000`
  (`[sp,#0x2c8]`) and `1.0` (`[sp,#0x280]`) come back from the stack every
  iteration. Cranelift hoists them out of the loop, then spills them under
  register pressure.
- **The loop counter is an f64.** Each iteration reloads `i` and `width`
  from the stack, does `fadd`/`fcmp`, and stores them back.

### Kernel experiment: what each overhead costs in isolation

Hand-written Wasm versions of the kernel (`zzkernel`, scratch), run on the
same Wasmtime engine, 655,360 iterations per Octane iteration:

| variant | ns/iteration | vs unboxed |
|---|---|---|
| C, clang -O2 `-ffp-contract=off`, JS evaluation order | 2.45 | floor |
| U: unboxed f64 arrays, i32 counter | 2.50 | 1.00 |
| B: NaN-boxed loads, stores and old-value check | 3.11 | +24% |
| BF: B + f64 loop counter | 3.21 | +28% |
| BF + interrupt countdown in a local | 3.22 | +29% |
| BF + interrupt counter in memory | 3.25 | +30% |
| BF + `lastX` spilled to linear memory | 3.44 | +37% |
| U + `lastX` spilled | 3.41 | +36% |
| B + 24 live i64 constants (register pressure) | 5.38 | +115% |
| **qngg's real loop** | **~3.2** | **+28%** |

The loop is bound by FP latency: the `fadd`/`fmul` chain runs through `lastX`.
Extra integer work hides partly behind that chain, which is why boxing costs
24% and not 2x. The same latency makes the loop fragile under register
pressure: 24 live constants cost 2.15x. At 655,360 iterations, qngg spends
2.1 ms against a 1.6 ms floor. That leaves about 0.5 ms to win in `lin_solve`,
of which about 0.4 ms is boxing.

### `project`, `set_bnd` and the rest

- **`project`** (Tier 1): 27% of its samples are in the per-row element
  pre-scan loops that loop versioning inserts. 70% of its samples hit
  sp-relative instructions.
- **`set_bnd`** (Tier 1): 0.15 ms, against 0.02 ms in V8.

| function | qngg ms | V8 ms | gap |
|---|---|---|---|
| `lin_solve` + `project` | 2.50 | 1.68 | 0.82 |
| `advect` | 0.24 | 0.13 | 0.11 |
| `set_bnd` | 0.15 | 0.02 | 0.13 |
| `addFields` | 0.10 | 0.025 | 0.075 |
| total of these | | | ~1.15 of 1.4 |

Other experiments on NavierStokes:

| variant | result |
|---|---|
| no interrupt checks | 98.1 M -> 91.7 M instructions (−6.6%); wall 3.28 vs 3.29 ms (noise) |
| no stack checks | wall 3.38 vs 3.29 ms (noise) |
| `new Array(size)` -> `new Float64Array(size)` in the source | 78.9 M instructions (−20%) but **4.31 ms** (+31%), IPC 4.2 |
| Cranelift `opt_level=none` | 125.0 M (+27%), IPC 5.9 |
| Richards, Cranelift `opt_level=none` | 24.7 M (+50%) |
| Richards, `regalloc_algorithm=single_pass` | 28.7 M (+75%), IPC 3.9 |

What these show:

- **Cranelift's optimizations matter.** Turning them off costs 27-50%.
- **The default backtracking allocator is the right one.** The spills come from
  the shape of the Wasm qngg emits: many locals live across the loop, large
  functions, and frame-state copies. The allocator does not cause them.
- **The Float64Array result is unexplained.** That run executes fewer
  instructions but takes more cycles. It was not profiled. Possible causes are
  the typed-array helpers (`$ta_get`/`$ta_put`), or stores and reloads of the
  same element stalling memory disambiguation. Today, switching kernels to
  typed arrays is not a workaround.

## How V8 and SpiderMonkey compile the same code

- **V8 Sparkplug** compiles bytecode to machine code without an IR. Its frame
  matches the interpreter's and it calls shared builtins for most operations:
  "Sparkplug intentionally creates and maintains a frame layout which matches
  the interpreter's frame". qngg's Tier 1 is close to this design and, measured
  on Richards, already better (0.86 ms without speculation, against 0.77 ms
  for Sparkplug). Source: <https://v8.dev/blog/sparkplug>.
- **V8 Maglev** builds SSA from feedback and emits a shape check followed by a
  direct offset load. It unboxes numbers into raw int32/float64 values,
  including loop phis, and allocates registers in one forward pass with a
  tagged and an untagged spill region. It can embed stable globals and
  deoptimize if they change. It compiles about 10x slower than Sparkplug and
  about 10x faster than Turbofan. Source: <https://v8.dev/blog/maglev>.
- **V8 Turbofan** adds inlining, polymorphic inlining, escape analysis and
  range analysis on top. Richards depends on its inlining: 0.056 ms with it,
  0.106 ms without.
- **V8 elements kinds**: arrays carry a kind (`PACKED_SMI_ELEMENTS`,
  `PACKED_DOUBLE_ELEMENTS`, ...). Kinds only move from specific to general.
  Double arrays have a `FixedDoubleArray` backing store, so a load needs no
  tag check and no decode. That is the 24% qngg pays in `lin_solve`. Source:
  <https://v8.dev/blog/elements-kinds>.
- **SpiderMonkey Baseline and Warp**: the Baseline Interpreter and Baseline
  JIT use inline caches that record CacheIR. Warp transpiles that CacheIR
  into MIR: "WarpBuilder has a transpiler to transpile CacheIR to MIR". Ion
  then optimizes the MIR and allocates registers. Trial inlining specializes
  callees per call site before compiling. Source:
  <https://hacks.mozilla.org/2020/11/warp-improved-js-performance-in-firefox-83/>.

qngg's Tier 1.5 does what Warp does: it bakes IC state into specialized code.
It lacks three things both optimizing tiers have:

1. **Unboxed representations across a whole function.** qngg unboxes inside
   versioned loops and for a few fields, but values cross most operations
   NaN-boxed and refcounted.
2. **Invalidation through dependencies.** V8 embeds a global constant, a
   prototype or a stable map, and deoptimizes on change. qngg instead guards
   at every use: shape_id, `proto_epoch` and the IC table walk on each access.
3. **Inlining as the main way to remove calls.** The fixed cost of a call
   (prologue, shadow frame, refcounted `this`) is paid for every call that
   is not inlined.

## Recommendations, ranked

Ranked by expected gain on Richards and NavierStokes, breadth across
workloads, effort and risk.

### 1. Make calls between compiled functions cheaper (Richards: up to ~20%, broad)

Where: `aot/internal/baseline/direct_abi.go`
(`emitFastABINonLeafInterruptCheck`, `emitFastABINonLeafStackGuard`, frame
setup), `call.go`, `inline.go`.

- Pass `this` and arguments borrowed into fast-ABI callees: the caller keeps
  its reference for the duration of the call. This removes 2 refcount
  read-modify-writes per value per call, about 16-20 instructions plus memory
  traffic.
- Make `$lazy_frame_enter` and the `cur_pc` stores lazier: store a static
  per-call-site PC only on paths that can throw or call out (3.3% of samples).
- Hoist the direct-call guards (callee identity, `proto_epoch`, `aot_slot`)
  to the loop preheader or the function entry when the callee is invariant.
- Raise `maxInlineInsts` from 64 for leaf methods. Check why
  `this.task.run(packet)` in `TaskControlBlock.run` does not use the existing
  2-4-arm polymorphic inlining. V8's own numbers say inlining alone is worth
  2x on Richards.

Expected effect: the micro-benchmark puts the cost of a call at ~184
instructions. Halving it saves about 2 M instructions on Richards (−13%).
Inlining the four `task.run` targets saves about 6,500 more calls.

Risk: medium. Borrowing has to hold on exception paths and when the callee
stores `this`.

### 2. Speculate that global constants are constant (Richards: −8.7% measured, broad)

Where: global-variable IC emission (`aot/internal/baseline/inline_emit.go`,
`inline_ops.go`, `GlobalVarObj`), install-time verification
(`aot/speculate_verify.go`), and a C hook on global var writes.

Approach:

- At batch compile, embed the value of every global var whose IC shows a
  stable number or boolean.
- Guard all of them with one per-context "global constants epoch" that any
  write to such a var bumps. Check that epoch once at function entry, or rely
  on uninstall, the way `proto_epoch` works.

Expected effect: the source experiment shows −1.3 M instructions and −8.7% on
Richards. The pattern (`var STATE_X = 1` at top level) is common in older
benchmarks and in bundled code. Effort: medium.

Prerequisite: a write barrier in the C global-var store path. That is next to
the `proto_epoch` and IC miss code other work is changing right now, so
coordinate.

### 3. Lower register pressure in versioned loops (NavierStokes: 5-10% of `lin_solve`, more in `project`; broad for numeric loops)

Where: `aot/internal/baseline/loopver_emit.go`, `loopver_unbox.go`,
`compile.go`.

- Do not copy frame-state locals on every iteration (`local.set 85..89`).
  Rebuild them on the bail-out edge from the loop-carried values.
- Keep loop counters that start at an int and step by ±1 against an int bound
  as i32. Today `i` is an f64, reloaded and stored every iteration.
- Avoid many long-lived i64 constant locals. Keep the NaN-boxing constants as
  immediates near their use so Cranelift can rematerialize them. The kernel
  experiment shows 24 live constants cost 2.15x.
- Move cold slow paths (boxing, refcount free, polls) out of line, into
  blocks after the loop or helper functions, so their values don't stay live
  in the loop.

Expected effect: the kernel puts spill cost at 7-15% of the loop (the `lastX`
spill is +7%). `project` would gain more, since 70% of its samples hit spill
instructions. Effort: medium. Risk: low; the work is local to loop
versioning.

### 4. Know that plain `Array`s hold only doubles (NavierStokes: ~0.4 ms, ~12%)

Where: the C runtime (fast array flags) plus `loopver_bce.go` and
`loopver_unbox.go`.

- **Quick win:** after the preheader checks, a loop that stores only f64
  values into an array cannot create refcounted elements. When the pre-scan
  proved every element is a number, drop the per-store old-value refcount
  check.
- **Structural:** keep an "all elements are float64-tagged" bit on QuickJS
  fast arrays. Writes clear it in C, the same idea as V8's
  `PACKED_DOUBLE_ELEMENTS`. Versioned loops then check one bit instead of
  running the O(n) per-row pre-scans that take 27% of `project`, and they
  skip the per-load tag check.
- **Further:** a shadow `Float64Array` backing would reach the unboxed kernel
  speed (+0% vs +24%).

Effort: high, because it changes the C array representation, with medium
risk. Investigate the Float64Array regression (above) first. It shows that the
typed-array path is not a ready-made fast path.

### 5. Fix the speculation lifecycle (NavierStokes: small; robustness, broad)

Where: `aot/speculate.go` (`installReadyEntry`, `handleSpeculate`) and
`aot/internal/baseline/compile.go` (budget arming).

- Retry after a rejected install, with backoff, instead of setting `specDone`
  forever. A sloppy-mode global write during warm-up should not leave a
  function in Tier 1 for good.
- Arm the speculation budget for hot functions without IC sites (`set_bnd`),
  or install their companions with the batch that calls them.

Expected effect: this cannot be quantified alone. The retry experiment
installed `project` but saved nothing, because its code quality is the issue
(items 3 and 4). It is a prerequisite for the others reaching every function.
Effort: low. Risk: low.

### Further items

6. **Coarsen interrupt polls in loops that still count in memory.** −6.6% of
   NavierStokes instructions, no measurable time saved. Effort: low.
7. **Extend Tier 2 to plain-`Array` numeric kernels.** Snapshot captured
   variables with guards. This would bring `lin_solve` close to the C floor
   (2.1 -> ~1.6 ms). Structural: it needs item 4's element-kind bit and
   closure-var guards. Effort: high.
8. **Leave these alone:** stack-limit checks (−1.5% instructions, no time
   saved), the register allocator (`single_pass` is much worse) and
   Cranelift settings (`opt_level=none` is much worse).

## Reproducing

```bash
mkdir /tmp/aot && QNGG_AOT_DUMP=/tmp/aot <run the benchmark with qngg.WithPerfMap()>
wasm-tools print --print-offsets /tmp/aot/<pid>-<n>.wasm > m.wat
wasmtime objdump --addresses --addrmap --funcs all /tmp/aot/<pid>-<n>.cwasm > m.s
xcrun xctrace record --template 'Time Profiler' --launch -- <binary>
xcrun xctrace export --input <trace> \
  --xpath '/trace-toc/run[@number="1"]/data/table[@schema="time-profile"]'
```

To map samples back:

1. Find a sample's function through `/tmp/perf-<pid>.map`.
2. Find its machine instruction through the function's start in `m.s`.
3. Find its Wasm instruction through the `@offset` annotation in `m.s`,
   which matches `m.wat`.

The `<pid>-<n>.txt` dump names each `wasm[0]::function[N]`. Instruction
counts come from `/usr/bin/time -l` on a fixed number of iterations, minus a
run with zero iterations.
