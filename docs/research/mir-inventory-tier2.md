# MIR background inventory: tier2

Snapshot of the code at f0453ec, gathered for docs/mir-plan.md. Line references may drift; verify before relying on them.

## Tier 2 IR as a foundation for a general MIR

**Bottom line:** the Tier 2 stack is a good skeleton for a MIR. Its value model and its side-exit model are not. The parts worth keeping are the SSA data structure, the verifier, the CFG utilities, the SSA builder algorithm, the Wasm structuring code and the test oracles. The parts that would need replacing are everything that assumes values are static, unboxed and free of refcounts, that compiled code never runs JS, and that a bail always restarts the whole function. Section 7 rates each gap.

---

### 1. IR data model (`aot/internal/ir`)

**Contract.** `ir/ir.go` is marked "CONTRACT FILE … frozen" (ir.go:5-10). Each op's comment is its normative semantics. Every value has one static type and there are no runtime tags (ir.go:14-16).

**Kinds** (ir.go:25-35):
- `KindNumber` is an f64. `KindBool` is an i32 holding 0/1. `KindArray` is a (ptr i32, len i32) pair.
- `KindUndef` and `KindUninit` have no Wasm representation. `KindIgnored` is only for parameters.
- **There is no int32 kind.** Every number is an f64.

**Elem** (ir.go:40-59): the typed-array element kinds, plus `ElemValue`. `ElemValue` is a plain JS Array of numbers: elements are NaN-boxed JSValues read with i64 loads, and **no bounds checks** are emitted. It is legal only in EmitShared and is never allocated.

**Type** = `{Kind, Elem}` (ir.go:112).

**Ops** (ir.go:134-252) are a dense `uint8` enum of 37 ops:
- param and constants
- phi
- f64 arithmetic
- ToInt32 bitwise ops
- comparisons
- bool ops
- `OpToBool` / `OpBoolToNum`
- `OpMath` with a `MathFn` in Aux (ir.go:258-298)
- `OpNewArray` / `OpArrayLen` / `OpArrayLoad` / `OpArrayStore`
- `OpCall`

Per-op metadata lives in arrays indexed by op number: `Ops` (ir.go:444), `opSigs` (verify_tables.go:43) and `numericOperands` (verify_tables.go:85).

**Value** (ir.go:365-376): `ID, Op, Type, Args []*Value, Block, Num, Aux int64, OOB, PC`.
- There are no use lists or def-use chains.
- `Aux` is overloaded: parameter index, bool constant, MathFn, or callee index.
- `OOBMode` (ir.go:343-349) picks how an out-of-bounds load behaves: `OOBNaN` (allowed only when every use coerces with ToNumber/ToBoolean, checked at verify_tables.go:85-118) or `OOBBail`.

**Terminators** (ir.go:381-407): `TermJump`, `TermBranch`, `TermReturn`, `TermTailCall` (callee plus args), and `TermBail` carrying a `BailCode`. The codes are RangeError, MemoryLimit, OutOfBounds and TDZ (ir.go:354-362). **A bail carries nothing but that code**: no PC state and no live values.

**Block** (ir.go:410-417): separate `Phis` and `Insts` lists, `Term`, `Preds`, `Succs`. Phi arguments line up with `Preds` by position.

**Func** (ir.go:420-430): blocks in reverse postorder, `NumValues`, and a signature restricted to:
- parameters: Number, Array or Ignored
- result: Number, Bool or Undef (verify.go:98-117)

**Effects and memory are not modelled.** There is no effect field, memory token or alias class. Effectfulness is hard-coded twice: `effectful` (wasmgen/func.go:107-122) and `hasEffect` (unit/post.go:79-89). The order of `Insts` is the execution order, and wasmgen emits in that order.

**Calls.** `OpCall` with Aux = `Module.Funcs` index (ir.go:246-249). A nil argument means the callee ignores that parameter. There are no indirect or runtime calls. The only imports are the pure math functions in `Hosts` (wasmgen/contract.go:133-150).

**SSA construction** (unit/builder.go:103-110) uses Braun et al.:
- Variables are numbered args, then locals, then operand-stack slots at block boundaries (builder.go:233-235).
- Within a block the operand stack is a Go slice of `*ir.Value`. The 18 stack-shuffle opcodes are permutation tables and emit no IR (ops.go:41-76).
- Compile-time "symbols" (functions, `Math`, `Number`, typed-array constructors, `null`, string literals) are pseudo-values that never reach the IR (builder.go:43-69).
- Loop-header phis are completed after sealing (builder.go:898-947), then trivial phis are removed (builder.go:949-1022).
- A merge of different types is a skip (`SkipTypeConflict`, builder.go:768-785). Only Number, Bool and Array can be phi'd (builder.go:712). An Undef value is never a legal operand (verify.go:430, verify_tables.go:120-130).
- Captured variables are read-only. Under `CaptureReads` each one becomes a trailing Number parameter (builder.go:832-857). Any write to one is `SkipDynamicBinding` (ops_mem.go:41-50).
- Closure creation (`fclosure`) is only scanned in the root body (bindings.go:392). Inside a function it has no handler, so it is `SkipUnsupportedOpcode` (builder.go:418-422).

**Analyses and utilities:**
- `Finalize` (finalize.go:9-41): canonical reverse postorder, dense IDs, pruning of unreachable blocks.
- `ComputeDominators`, Cooper-Harvey-Kennedy (dom.go:14-23).
- `FindLoops`: natural loop forest; returns `ErrIrreducible` for irreducible CFGs (loops.go:24-32).
- `SequentializeMoves`: optimal parallel-copy sequencer using one temporary per cycle (moves.go:7-28).
- `CloneFunc(f, retype)` (clone.go:6).
- `Format` (format.go).
- `irtest.Builder`, a test-side IR builder (ir/irtest/irtest.go).

**`ir.Verify`** (verify.go:8-75) checks, in a fixed order:
- the signature
- terminators against `Succs`
- that `Preds` lists exactly the incoming edges
- that the order is a valid reverse postorder (verify.go:236-302)
- dense unique IDs
- per-value arity, operand and result types, and SSA dominance (verify.go:369-376)
- that phi arguments match the phi's type
- at most one `OpUndef` / `OpUninit`, and only in the entry block
- `OpParam` only in the entry block
- call signatures
- OOB legality

It does **not** check the `ElemValue` "proven in bounds" precondition.

### 2. Passes and where they live

There is **no IR-to-IR optimization pipeline and no pass manager.** These are the only IR-to-IR transforms:
- Construction-time folding in the builder: a branch on a constant becomes a jump (builder.go:550-571); `typeof`, equality and nullish tests fold (ops.go:330-480); `Math`/`Number` constants fold (ops_mem.go:203-227).
- `unit/post.go:13-46`: remove trivial phis, force bail on "observed" loads, DCE (post.go:121-170), choose OOB modes (post.go:187-211).
- `Finalize`.
- `CloneFunc` retyping from Float64 to `ElemValue` (aot/tier2_auto.go:522-590).

**No CSE/GVN, LICM, inlining, constant-propagation pass, or IR-level BCE was found.**

**Optimization happens during emission, in wasmgen:**
- Liveness-based dead-value removal (func.go:127-173). Constants are rematerialized at each use (func.go:313-327).
- SIMD128 vectorization. The analysis is in `ir/vec.go` (`AnalyzeVectorLoops`, vec.go:159, about 1,600 lines); the emission is in `wasmgen/simd.go` (header at 10-26). It works on canonical two-block innermost loops, puts runtime guards (bounds, aliasing, int-exactness) in a prologue, and falls through to the scalar loop.
- 4× scalar unrolling with hoisted bounds guards (wasmgen/unroll.go:10-33).
- Entry range guards (wasmgen/erg.go:10-31). Symbolic interval analysis builds hash-consed expressions over entry values (parameters, lengths, constants, `+ - * min max trunc`) using loop tests and trip counts. It emits a per-function `$erg` checker that runs before the body, which then uses `ElemValue` without checks. Commit 148ebb2 added NaN/fraction flags on ranges and ToInt32 mapping (erg.go:67-84, 241).
- Arena reset per loop iteration (arena.go:5-23).
- Bail and eligibility analysis (shared.go:681-731). `computeBlockProofs` (shared.go:1141) derives facts from dominating conditions, but they are used **only for eligibility**, not to drop checks. Scalar typed-array accesses are always checked (array.go:81-111).
- FastMath approximations (fastmath.go).

Dominators and loops are recomputed separately by each consumer (structure.go:58, shared.go:944, erg).

### 3. `unit`: bindings, solver, contract, rejection

**Contract** (unit/contract.go):
- `Options`: `StrictTranscendentals`, `CaptureReads`, `StaticClosures`, `CaptureKeys` (17-47).
- `Compile` returns `Result{Module, Funcs []FuncMeta, Skipped}` (160-174).
- `FuncMeta` (135-158) carries parameter kinds (`ParamNumber`, `ParamFloat64Array`, `ParamIgnored`), `Mutated` per parameter, `Result`, `UsesMemory`, `Deps` (global function names, globals, `Math`/`Number` properties, folded constants), `Captures` and `CapturePaths`.
- `Compile` never panics: there is a `recover` at compile.go:21-25.

**Binding lattice** (bindings.go:18-62): Unseen → Unique → Dynamic, per global name or module variable.
- An abstract interpretation of the root body (`scanRoot`, bindings.go:362) records definition events.
- A file-wide write scan demotes bindings, deny-by-default per atom-carrying opcode (bindings.go:489-552).
- `eval` or `with` anywhere makes every binding dynamic.
- Each candidate is one top-level function bound to a name (bindings.go:101-129).

**SCC solver** (infer.go:106-300):
- Tarjan SCCs over the reference graph, callees first.
- Each SCC goes through repeated "probe" builds. A build is restarted (`errRestart`) when a parameter kind is refined. Parameter kinds use union-find (infer.go:66-104). Return kinds go to a least fixed point; a call to a callee with no known return kind becomes a provisional `deadEnd` bail (builder.go:581).
- Then a final build per function, then transitive summaries: deps, `usesMemory`, and per-parameter mutation through phis and callees (compile.go:95-213).
- **Typing is purely static and flow-insensitive per parameter. No IC feedback is used.**

**Skip codes** (contract.go:53-65): UnsupportedOpcode, NotNormalFunc, NonSimpleParams, ClosureCapture, DynamicBinding, TypeConflict, MixedReturn, CalleeSkipped, IrreducibleCFG, TranscendentalStrict, TooLarge. `classify` is at bindings.go:684-718. About 94 opcodes have handlers (ops.go, ops_mem.go, calls.go, ops.go:484-495), out of a 252-entry opcode enum.

**Recent commits:**
- **128bfc9**: adds `ir.ElemValue`.
- **019126e**: in EmitShared, `SharedFuncSpec.HasPlain/PlainIndex` (shared.go:91-111). The guard dispatches on the class of the first array argument and checks `JS_CLASS_ARRAY`, `fast_array`, `aot_num_elems`, `length == count` and alignment (shared.go:1604). Also adds `erg.go` (905 lines), `CapturePaths` (var_refs chains through static closures, emitted at shared.go:1574), and `Fallback`: on decline or a pre-side-effect bail, the guard `call_indirect`s the function's Tier 1 code via `aot_fallback_slot` (shared.go:1453-1475, 1791).
- **afab408**: sibling function declarations. `tier2ClosureInfo` (aot/tier2_closures.go:24, `prologueClosures` at 170) finds locals assigned once by `fclosure; put_loc` in the parent's prologue and never written otherwise. unit then lowers calls through them to direct `OpCall`, appending the callee's captures as extra arguments (calls.go:84-95; `closeCaptures` at bindings.go:245-309). Loop-free static callees are compiled for their callers.
- **b8b2dc0**: under `EvalBaseline`, auto Tier 2 adds plain-Array variants of every non-allocating kernel via `CloneFunc` (tier2_auto.go:522-590). Their guards fall back to Tier 1 instead of the interpreter. Artifact tag `tier2-shared-v3`.
- **148ebb2**: ERG bounds clamped indexes (see section 2).

### 4. wasmgen

**Control flow** uses Ramsey's "Beyond Relooper" over the dominator tree (structure.go:10-31, `doTree`/`nodeWithin` at 221-318):
- A loop header becomes `loop`. Merge-node dominator children become nested `block`s.
- Each edge carries its own parallel copy (`ir.SequentializeMoves`, structure.go:565-570), which splits critical edges.
- **The CFG must be reducible**. There is no node splitting: `FindLoops` fails and unit skips the function (post.go:37-44, builder.go:383, 529).
- A self tail call becomes a loop over the body. Other tail calls become `return_call`, or `call` + `return` if the callee allocates (structure.go:459-505).

**Locals:** there is no register allocation. Each stored SSA value gets its own local(s), partitioned into f64, i32 (bools and ptr/len pairs), i64 scratch and v128 (func.go:183-288). Constants and parameters take no local of their own. The function is skipped if it exceeds `LocalBound` (contract.go:210) or `MaxLocals` = 50k. Coalescing is left to Cranelift.

**Value representation:** Number → f64, Bool → i32, Array → (i32, i32), Undef → nothing (contract.go:27-29). There are **no JSValues in function bodies**. The exceptions are `ElemValue` decode/encode (array.go:409-435) and the guard box/unbox code (shared.go:1660-1856), which uses the NaN-boxing constants at shared.go:141-151.

**Two output modes:**
- **`Emit`** (frozen contract, contract.go:7-29): an isolated module with its own memory, `$heap` bump arena (`allocFunc`, array.go:278), `$bail` and `$enter`. A bail stores `$bail` and executes `unreachable`; the runtime reads the global. Interrupts use Wasmtime epochs.
- **`EmitShared`** (shared.go:193-334): imports `qjs.memory`, `libm.*`, optionally `qjs_rt_poll_interrupt` and `__indirect_function_table`. It emits a `JSAOTFunc` guard per spec, with signature `(ctx, funcObj, this, argc, argv, icData) -> i64` (shared.go:169-183). The guard (shared.go:1365-1493):
  - rejects `new`
  - checks argc
  - unboxes numbers in place
  - loads captures from var_refs; the comment at 1417 says "compiled code cannot run JavaScript"
  - unboxes Float64Arrays or plain Arrays
  - runs the ERG
  - calls the body and boxes the result

**Bails in shared mode:** set the `$bail` global and return a zero result (shared.go:591-602). Callers re-check after every call to a callee that can bail (func.go:470-483, shared.go:613). The guard then (shared.go:1765-1799):
- on an interrupt (-1): polls and returns `JS_EXCEPTION`
- otherwise: counts a deopt and returns `JS_UNINITIALIZED` (the interpreter re-runs the call) or jumps to the Tier 1 fallback.

**Soundness rests on eligibility:** no arena allocation, and no deopt reachable after any store (shared.go:719-728). Interrupt checks sit at loop headers and recursive entries, with a `$rec_depth` limit of 2048 (structure.go:239, shared.go:637-657).

**Math:** transcendentals and `pow` are imports from libm.wasm, bit-exact against `jsmath`. `%` and ToInt32 are inline, with a `to_int32_slow` import for the rare cases (numeric.go:11-30).

`wasmenc` is a 393-line encoder of byte constants and LEB128/section writers, shared with baseline and regexpjit.

### 5. irinterp

A pure-Go reference interpreter, 868 lines (irinterp.go:1-27). It implements the normative op semantics with step, depth and arena limits, and never panics. Arguments can only be numbers or `[]float64` Float64Arrays (irinterp.go:38-50); `ElemValue` is treated like Float64 (irinterp/array.go:22). It is the oracle for:
- the builder, against QuickJS (unit/harness_test.go)
- the code generator, against Wasmtime (wasmgen/harness_test.go)
- seamtest

### 6. Reusable test infrastructure

- `ir/irtest` builder; verifier, CFG, dominator, move-sequencer and finalize tests.
- `wasmgen/gen_test.go`: a random generator of Verify-clean modules, in structured mode and in random-CFG mode (which includes irreducible CFGs). Used by `FuzzEmit` and `TestRandomPrograms` (fuzz_test.go:137, 160).
- `irinterp/random_test.go:220`: random programs that must never panic.
- `unit/random_test.go:390`: random numeric JS generator; `unit/mutate_test.go:106`: bytecode mutation; `review_test.go`: reproduction cases.
- `unit/harness_test.go`: QuickJS vs irinterp, with a Proxy witness for out-of-bounds reads.
- `qjsbc` `FuzzDecode` / `FuzzDecodeCompiled`.
- aot-level:
  - `FuzzDifferential`, grammar-guided, with a yield floor enforced by `TestGeneratorYield` (aot/fuzz_test.go:930, 947)
  - `FuzzCompileMutated` (571)
  - `FuzzNumericFastPath` (242)
  - `oracle_test.go` Observation snapshots
  - `seamtest/seam_test.go`
  - `tier2_plain_test.go` (425, 511) and `wasmgen/shared_test.go` (237, 493)
- **Most relevant for a general MIR:** `FuzzBaselineDifferential` (aot/fuzz_baseline_test.go:1001). It covers dynamic JS in 12 scenarios (shapes, Proxy, try/finally, classes, closures) and checks for refcount, object and string leaks.

### 7. Gaps for general JS

| Gap | Current state | How invasive |
|---|---|---|
| **Boxed JSValue kind** | None. `Kind` is a closed enum switched on in about 48 places in ir, 133 in unit, 65 in wasmgen and 17 in irinterp (non-test). | **Medium, mechanical.** Add `KindValue` (i64), an i64 local partition (func.go:183-288), box/unbox/guard ops, and the signature/ABI functions (`WasmParams`, `funcSig`, `validParamType`). Box/unbox code already exists in shared.go and array.go and can be reused. Unhandled ops fail closed with `errUnsupported` (func.go:417). |
| **int32 representation** | Every number is f64. Integer reasoning exists only locally in SIMD, unroll and ERG. | Medium: new kind plus overflow-checked ops, which need bails with resume state. |
| **Objects / property access** | `get_field` only on compile-time symbols (ops_mem.go:242); no ICs. | **High.** Needs runtime-helper ops with an effect class. Baseline's IC machinery (baseline/ic.go) is a separate codebase. |
| **Strings** | Only compile-time `symStr` for `typeof`. | High: needs boxed values, refcounts and helpers. |
| **Exceptions / try-catch** | None. `TermBail` is the only abnormal exit. | **High.** Needs exceptional successors (invoke-style calls) in `Term`, plus changes to `Finalize`, `Verify` (edge rules) and structuring (try regions, unwind with refcount release, as in baseline compile.go:1936). |
| **Refcounting** | None. All values are unmanaged, and DCE freely drops pure values (post.go:121, func.go:127). | **High.** Needs a dup/free insertion pass and an ownership verifier (baseline has refcount.go and verify.go for this). The DCE and liveness assumptions change. |
| **Effects / aliasing** | Not modelled. Hard-coded in func.go:107 and post.go:79. SIMD and unroll matchers whitelist ops, so unknown ops make them bail out conservatively (vec.go:672). | Medium to add effect flags to `OpInfo`. **High for the analyses that assume no JS runs:** capture invariance (shared.go:1417), ERG entry proofs (array lengths could change mid-call), `Mutated` summaries, `aot_num_elems`. |
| **Side exits with resume state** | **Not found.** `TermBail` has only a code. Deopt means "restart from the beginning in the interpreter or Tier 1", which is only sound before any side effect (shared.go:719-728, 1791). No "resume", frame-state or OSR machinery exists anywhere in `aot`. | **Highest.** Needs per-guard frame states (bytecode PC, locals, stack; the builder has this data at every instruction boundary), plus a QuickJS-side entry point to resume an interpreter frame mid-function, which would mean a `quickjs.patch` change. It also affects wasmgen's "return zero on bail" protocol. |
| **Calls into the runtime that may run JS** | Only pure math host imports. `OpCall` targets only module functions. | High: new call kind, exceptions, effects, GC safety of live values. |
| **Closure creation / var_refs writes** | Not supported: reads only, writes are `SkipDynamicBinding`. | Medium-high: ops for closure creation and variable cells, and refcounting. |
| **Generators / async, non-simple params, `arguments`, `this`, constructors, irreducible CFGs** | Skipped (contract.go:55-62; guard rejects `new` at shared.go:1374). | Generators and async need frame states. Irreducible CFGs need node splitting before `structure`. |
| **Speculation from feedback** | Tier 2 is static-only (union-find kinds). | Requires deopt first. |

### 8. Size and code quality

**Non-test line counts:**

| Package | Lines | Notes |
|---|---|---|
| qjsbc | 3,091 | |
| unit | 4,307 | |
| ir | 4,356 | vec.go alone is 1,620 |
| wasmgen | 9,545 | shared.go 1,982, erg.go 1,149, simd.go 1,079, fastmath.go 1,095, unroll.go 1,037 |
| irinterp | 868 | |
| wasmenc | 393 | |
| baseline | 35,990 | for comparison |

Test code is roughly 0.6–1.5× the size of the code in each package.

**Good:**
- `ir` contains no knowledge of the QuickJS runtime.
- Contract files with normative semantics.
- A strict, deterministic verifier.
- Canonical form via `Finalize`.
- A never-panic discipline.
- A bit-exact oracle chain (QuickJS, irinterp, Wasmtime).
- Op tables indexed by op number, so adding ops is cheap.
- The structurer and move sequencer are general.

**Weak:**
- JS semantics leak into `ir`: `MathFn` names, OOB undefined rules, `ElemValue` NaN-boxing documented at ir.go:51-58. The `vec.go` analysis also lives in `ir`.
- There are no use lists, no rewrite helpers and no pass manager.
- Analyses are recomputed ad hoc.
- Effect classification is duplicated (func.go:107, post.go:79, shared.go:937).
- Layering is inverted: unit imports wasmgen for engine limits (infer.go:9, 456-468).
- `ElemValue` safety is enforced only by ERG inside EmitShared. Neither Verify nor plain `Emit` checks it (array.go:392).
- shared.go mixes guard ABI, eligibility analysis and module writing in one file.
- unit's entry point is file-scoped binding resolution, so auto Tier 2 has to build a synthetic root file (tier2_auto.go:345-390) to compile individual functions.
- The frozen-contract governance (ir.go, wasmgen `Manifest`/cache ABI) suggests a general MIR would be better as a new package or a versioned contract than as edits in place.