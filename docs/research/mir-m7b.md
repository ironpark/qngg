# M7b — generic fast entries and the runtime module boundary

## Inventory at 83b538a

The starting point is 24,500 production lines and 1,540 test lines in
`aot/internal/rtmod` (physical lines including comments and blanks).
A is live infrastructure used by the manager or MIR. B is private to the
old generic emitter. C is test-only. An A/B file requires a split.

| File(s) | Class | Consumer and responsibility |
|---|---|---|
| abi.go | A | Tier 1 cache and binding validation use the manifest and stress hash. |
| compile.go | A/B | Tier 1 filtering, parallel workers, ordered assembly and output metadata. Only the generic body uses funcCompiler, local allocation, control flow and cleanup. |
| cfg.go | A/B | Both tiers use the prefilter. Site inspection, the inline planner and batch preparation need reachable instructions, stack depths, IC order, call pairing and reducibility. Emission needs the structural tree, literal slot map and stack pointer flags. |
| varref.go | A/B | The prefilter counts captured locals up to the spill threshold. The old emitter handles spill loads and stores. |
| verify.go, refcount.go | A/B | Inline eligibility and batch preparation check abstract bytecode ownership, including catch edges. The old emitter alone emits retain/release instructions. |
| speculate.go | A | The manager reads feedback from the IC layout and pairs lookups with calls. MIR uses the same site numbers. |
| inline.go, inline_sites.go | A | O2 admission and batch target collection use monomorphic, polymorphic and nested inline plans. |
| ctor_inline.go, escape.go | A | The manager and planner inspect constructor chains and templates, fresh objects and safe mutations. |
| intrinsics.go | A | The inline planner checks intrinsic arity, ABI support and lookup deferral. |
| speculate_batch.go | A/B | The sync and worker paths register members and companions, reserve indices, retry and assemble. The last pass calls the old emitter for unfilled entries. |
| alt_fast.go, batch_calls.go, epoch_cell.go | A | O2 direct calls use fast layouts, pins, helper dispatch, generation, epoch and live fast cells. |
| direct_abi.go | A/B | Batch planning needs eligibility, signature and the shared lazy frame helper. The generic prologue, body and epilogue belong to the old compiler. |
| call.go, emit.go | A/B | Batch helpers use direct call guards, frame setup, invocation and Wasm opcodes. The old emitter uses borrowed arguments, slow calls and its own module wrapper and opcode aliases. |
| array.go, ic.go | B | Generic element and property access lowering. |
| borrow.go, this_borrow.go | B | Generic expression and receiver borrowing. |
| typeinfo.go, typeops.go | B | Generic type flow, slot representation and coercions. |
| ops.go, ops_arith.go, ops_arith_unboxed.go | B | Generic instruction selection and arithmetic. |
| loopver.go, loopver_bce.go, loopver_emit.go, loopver_ops.go, loopver_range.go, loopver_unbox.go | B | Generic loop selection, range and bounds checks, unboxing and lowering. |
| direct_abi_test.go | C | Eligibility, parameter layout and packed and unpacked Wasm frame validation. |
| escape_test.go, intrinsics_test.go, poly_inline_test.go, speculate_test.go, verify_test.go | C | Constructor templates, intrinsic safety, polymorphism, lookup pairing and malformed CFG rejection. |
| typeinfo_test.go | C | Old local representation choices. |

## Candidate

A reserved helper can be a companion copy or a member whose speculative
fast entry declined. Both use the same O0 builder, passes and ownership
insertion as a Tier 1 export. The input uses the batch signature, borrowed
parameters, IC placement, lazy frame helper and stack reservation. It has
no feedback, recursive speculation, tier-up countdown, deopt stress guards
or fast-cell export. On rejection batch assembly drops the failed member
and rebuilds the indices. The code generator revision is `mir-v21`.
The ABI and module manifest remain `rtmod-v1`. The cache already keys on
both versions and stores only Tier 1 modules.

## Performance gate

On Ultra, the detached 83b538a worktree and the MIR companion prototype
ran alternately, main first, three times each. Both used the same copied
Web Tooling dist. The 1-minute loads at process start were 3.08, 2.71,
2.12, 1.49, 3.84 and 3.51. Each test binary was built with
`go test -c ./aot` and ran from its aot directory with
`QNGG_MIR_NO_VERIFY=1 QNGG_MIR_O2_MEASURE=1 QNGG_MIR_MEASURE_ROUNDS=7`
and `-test.run 'TestMIRO2Measure$' -test.v -test.timeout 0`.
The table gives median [min, max] of three fresh-load medians in ms.
The final two rows aggregate each process's 16 O2 compilation costs
before taking the median. Ratios divide candidate by main.

| Workload | 83b538a | MIR fast | Ratio |
|---|---:|---:|---:|
| richards | 0.3646 [0.3593, 0.3648] | 0.3624 [0.3620, 0.3669] | 0.9941 |
| deltablue | 0.7888 [0.7880, 0.7919] | 0.7987 [0.7975, 0.7996] | 1.0126 |
| crypto | 5.8952 [5.8706, 5.9908] | 5.5693 [5.5495, 5.5897] | 0.9447 |
| raytrace | 5.6755 [5.6677, 5.7396] | 5.7124 [5.6417, 5.7606] | 1.0065 |
| earley-boyer | 23.4625 [23.3782, 25.9969] | 23.5946 [23.2923, 23.6283] | 1.0056 |
| regexp | 14.1866 [14.1392, 14.2391] | 14.1357 [14.0746, 14.2160] | 0.9964 |
| splay | 0.6923 [0.6909, 0.6933] | 0.6867 [0.6855, 0.7021] | 0.9918 |
| navier-stokes | 2.4642 [2.4567, 2.4855] | 2.4839 [2.4742, 2.4857] | 1.0080 |
| acorn | 349.2378 [346.7621, 351.6800] | 348.8987 [340.3182, 350.2791] | 0.9990 |
| babylon | 229.6325 [224.0672, 230.5395] | 228.6590 [227.8539, 231.7015] | 0.9958 |
| esprima | 321.1739 [319.8056, 322.9466] | 324.6073 [320.8723, 325.4729] | 1.0107 |
| espree | 371.7051 [362.9105, 379.4602] | 375.8555 [373.4013, 381.2217] | 1.0112 |
| source-map | 200.9861 [200.5635, 202.8023] | 202.0225 [201.3659, 202.9673] | 1.0052 |
| chai | 135.6455 [135.3554, 136.3147] | 136.9677 [134.8273, 139.0352] | 1.0097 |
| postcss | 220.4876 [215.4046, 223.9087] | 216.9629 [216.7071, 219.8252] | 0.9840 |
| uglify-js | 309.3129 [307.8925, 317.7471] | 309.4048 [307.9630, 311.3073] | 1.0003 |
| Wasm bytes | 18934961 [18860377, 19345680] | 18760414 [18540853, 19253947] | 0.9908 |
| Cranelift | 2448.0512 [2444.4204, 2453.9283] | 2410.5813 [2384.2170, 2503.6393] | 0.9847 |

The WT geometric mean was 1.00194, within the 0.5% noise allowance.
The highest ratios were 1.0126 for Octane and 1.0112 for WT. No load
reported an IC site mismatch. Live O2 scheduling and feedback vary, so
changes in compilation cost include differences in batch membership.
