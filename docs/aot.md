# AOT Compiler Architecture and Internals

This document describes the internal architecture, invariants, ABI contracts, and security boundaries of the `github.com/ironpark/qngg/aot` package. For user-facing API examples, see [AOT Compilation](../README.md#aot-compilation) and [Performance](../README.md#performance) in the main README; for every option, error, and limit, see [aot-reference.md](aot-reference.md).

---

## 1. Design Goals and Core Invariants

`aot` is a 2-tier, pure-Go bytecode-to-WebAssembly compiler that accelerates both **general dynamic JavaScript** (Tier 1 MIR O0 + Shape IC) and **statically typed numeric / `Float64Array` kernels** (Tier 2 Unboxed) directly from QuickJS-NG bytecode (`BC_VERSION 29`), executed as native machine code by Wasmtime's Cranelift backend (`CGO_ENABLED=0`, no external toolchain).

- **Tier 1 and speculative recompilation** use shared Wasm memory and QuickJS's indirect function table. MIR O0 compiles eligible functions and records inline cache (IC) feedback. The speculation manager compiles every function it speculates on with MIR O2 (strict O2); functions O2 declines or gives up on keep their Tier 1 code. Baseline Tier 1.5 is used only by the policy mode (`QNGG_MIR_O2_ALL=0`, an explicit `QNGG_AOT_MIR` mode) and the legacy compilers.
- **Tier 2 — Unboxed Numeric & `Float64Array` (`aot/internal/unit`, `ir`, `wasmgen`, `aot.Compile`/`Load`/`Bind`)**: compiles pure numeric and `Float64Array` functions to unboxed `f64`/`i32` Wasm with no boxing or refcounting, callable directly from Go (`aot.Instance`) or transparently from JS via either isolated staging wrappers or in-place shared-memory `JSAOTFunc` guard shims (`BindConfig.SharedMemory`).

### Current compiler selection

The same defaults apply to eager `aot.EvalBaseline*` calls and automatic tier-up via `aot.WithAOT()` or `aot.EnableTierUp`. Set environment variables before starting the process.

| `QNGG_AOT_MIR` | Tier 1 | Speculation |
|---|---|---|
| Unset (default) | MIR O0 | Strict MIR O2 (no Tier 1.5) |
| `off` or `baseline` | Baseline | Tier 1.5 |
| `o0` | MIR O0 | Tier 1.5 |
| `o2` | Baseline | MIR O2 policy with Tier 1.5 fallback |

`QNGG_MIR_O2_ALL` selects how O2 speculates. With `QNGG_AOT_MIR` unset the default is strict O2: O2 is the only speculative compiler. `QNGG_MIR_O2_ALL=0` restores the policy mode, where O2 takes the functions its policy predicts a benefit for and Tier 1.5 the rest; an explicit `QNGG_AOT_MIR` mode uses the policy mode unless `QNGG_MIR_O2_ALL=1`. Declines, unsupported functions, emission failures and exhausted recompile budgets leave the original Tier 1 code in place. O2 can admit callers even when it inlines only some sites. Set `QNGG_MIR_O2_ALL_INLINES=0` to require coverage of the sites Tier 1.5 would inline. Internal fast-call helpers can still use generic baseline bodies without speculative feedback. The `t15decl` and `t15giveup` switches are limited to measurement tests.

Strict O2 is the default since M4o ([measurements](research/mir-m4n.md): Octane and Web Tooling geomeans 1–2.5% faster than the policy mode, Cranelift time −6–9%, code size −30%; babylon is 4–6% slower). In functions with a loop poll and indexed accesses, some property guard misses use the local inline cache so the compiled loop can keep running. When an inlined call deopts, its replacement leaves that call uninlined. Even large callers with inlines can recompile once. If the replacement fails installation checks, a still-hot function can make one more attempt with fresh feedback. See the [M4l measurements](research/mir-m4l.md) for the runtime and compilation tradeoffs.

`WithDisableSpeculate()` disables speculative recompilation. Automatic Tier 2, the explicit numeric API and the RegExp JIT keep their own selection rules.

To restore the previous compilers for one controller, use `aot.WithAOT(aot.WithLegacyBaseline())`. For direct calls, set `LegacyBaseline: true` in `aot.TieredConfig` or `aot.BaselineConfig`. These deprecated settings override the environment for that controller or binding and will be removed after one release.

### Invariants

The numeric compiler follows four invariants:

1. **Bit-identical QuickJS semantics**: compiled code produces the exact IEEE-754 bit patterns QuickJS-NG computes (modulo unobserved `NaN` payloads). This includes `-0`, `ToInt32`/`ToUint32`, `Math.round`, `%`, `**`, typed-array conversions, and transcendental `Math` functions (which execute QuickJS-NG's own `wasi-libc` `libm` compiled to WebAssembly).
2. **Soundness over partial compilation**: values in the compiler IR have a single static representation (`f64`, `i32` boolean, `(ptr, len)` typed-array view, or `undefined`). There are no boxed values or runtime type tags in generated code. Any function that requires dynamic typing, closures, objects, exceptions, or irreducible control flow is skipped at compile time with an explicit `SkipCode` and left to QuickJS.
3. **Zero observable side effects before commit**: compiled functions run inside an isolated WebAssembly linear memory. Input arrays are copied in before execution, and mutated slices or `Float64Array` buffers are written back all-or-nothing only after the call succeeds and its `context.Context` is still live. If compiled code traps (for example on `RangeError`, stack overflow, TDZ read, or an observable out-of-bounds `undefined`), no caller memory has been touched, allowing bound JavaScript calls to re-run transparently on QuickJS from the start.
4. **Hardened trust boundaries**:
   - `CompileBytecode` treats bytecode bytes as untrusted input: wire lengths, recursion depth, checksums, indices, and jump targets are verified under strict `CompileLimits` budgets without panicking.
   - `Config.Cache` treats serialized native machine code as a code-execution trust boundary protected by domain-separated SHA-256 keys, the `QAOT1` envelope, TOCTOU-free single-descriptor reads, Unix file ownership/permission checks, optional/mandatory HMAC-SHA256 authentication, and post-deserialization ABI verification.

---

## 2. Pipeline and Package Layout

```mermaid
flowchart LR
    JS["JS / ESM Source"] -->|"rt.Compile"| BC["QuickJS Bytecode\n(BC_VERSION 29)"]
    BC --> QJSBC["internal/qjsbc\nDecode & Normalize"]
    QJSBC --> UNIT["internal/unit\nBindings + SCC Solver"]
    UNIT <--> IR["internal/ir\nTyped SSA + Verify"]
    IR --> WASMGEN["internal/wasmgen\nStructured Wasm + Manifest"]
    WASMGEN --> CACHE["aot (abi.go / cache.go)\nCache + ABI Check"]
    LIBM["internal/libm\nlibm.wasm (wasi-libc)"] --> INST
    CACHE --> MOD["aot.Module\nImmutable Native Code"]
    MOD --> INST["aot.Instance / aot.Func\nDirect Go Execution"]
    MOD --> BIND["aot.Binding\nJS Guard + Deopt Fallback"]
```

```text
internal/aotbridge/       # Internal Go bridge to qngg.Runtime's store, __indirect_function_table, QJS_GetABIOffsets, QJS_BindAOTSlot, env.jsHostTierUp, env.jsHostSpeculate
aot/
  aot.go                  # Public Config, Module, Compile/CompileBytecode, engine pool, per-engine libm cache
  abi.go                  # Tier 2 Manifest-to-Wasmtime ABI verification and SHA-256 CacheKey derivation
  instance.go             # Tier 2 Instance, Func, arena lifecycle, interval coalescing, epoch interruption
  bind.go                 # Tier 2 Load, Module.Bind, JS guard wrappers, TypedArray staging, deopt fallback
  bind_shared.go          # Tier 2 BindConfig.SharedMemory in-place JSAOTFunc dispatch + hybrid fallback
  baseline.go             # Tier 1 EvalBaseline / EvalBaselineFile / EvalBaselineBytecode + BaselineBinding
  speculate.go            # Tier 1.5 feedback-guided speculative recompilation controller (specManager)
  tiered.go               # Automatic hot-function Baseline AOT tier-up (EnableTierUp, TieredController)
  cache.go                # Cache interface, DirCache (QAOT1 via internal/wasmcache), Baseline QBL1 framing & ABI check
  errors.go               # Sentinels and typed errors (TrapError, BytecodeError, BindError, InternalError)
  internal/
    qjsbc/                # Hardened BC_VERSION 29 container decoder (Decode + DecodeFunction) and opcode normalizer
    mir/                  # O0 and O2 SSA builder, optimization, ownership and Wasm emission
    baseline/             # Shared module assembly and legacy Tier 1/1.5 shared-memory Baseline compiler: CFG/refcount verifier, unboxed locals, fast_array/TypedArray, 4-way JSShape IC, guarded inlining & speculative unboxing
    unit/                 # Tier 2 root binding resolver, SSA builder driver, call-graph SCC fixed-point solver
    ir/                   # Tier 2 monomorphic SSA IR, dominators/loop forest, parallel-move sequencer, ir.Verify
    irinterp/             # Pure-Go reference interpreter for ir.Module (differential test oracle)
    wasmgen/              # Tier 2 Core WebAssembly emitter (Emit + EmitShared in-place guard bridge)
    libm/                 # Embedded libm.wasm built from internal/qjswasm/libm.c with wasi-sdk 34
    jsmath/               # Pure-Go, FMA-disabled port of wasi-libc (musl/msun/ARM) math routines
    seamtest/             # Cross-stage differential pipeline tests (QuickJS <-> irinterp <-> Wasmtime)
```

Each internal compiler stage defines a frozen contract file (`qjsbc/qjsbc.go`, `ir/ir.go`, `unit/contract.go`, `wasmgen/contract.go`) separating data representations and normative semantics from pass implementations. Bytecode ASTs (`*qjsbc.File`) and SSA graphs (`*ir.Module`) are dropped as soon as `CompileBytecode` finishes so a retained `*aot.Module` holds only compact function metadata, its ABI `Manifest`, and the compiled `*wasmtime.Module`.

---

## 3. Stage 1: Hardened Bytecode Decoder (`aot/internal/qjsbc`)

`qjsbc.Decode` parses raw QuickJS-NG `BC_VERSION 29` images into an immutable `*qjsbc.File`. Because `aot.CompileBytecode` is a public entry point accepting raw `[]byte`, the decoder enforces strict structural and resource invariants:

- **Header, checksum, and exact consumption**: verifies the version byte (`29`), recomputes QuickJS's `bc_csum` over the payload (with no bypass sentinel), and rejects trailing bytes after the root object.
- **Pre-allocation budget gating**: every count read from the stream is checked against both the remaining unread wire bytes and `CompileLimits` (`MaxBytecodeBytes`, `MaxAtoms`, `MaxObjects`, `MaxFunctions`, `MaxInstructions`, `MaxNesting`) before allocating Go slices. Header slot counts without immediate wire payloads (`ArgCount`, `VarCount`, `DefinedArgCount`, `StackSize`, `VarRefCount`) are capped at QuickJS's `uint16` limit (`65,535`), and `VarDefs` must have length `0` or `ArgCount + VarCount`.
- **Wire-format fidelity**:
  - `uleb32` rejects 5th-byte overflows (`>= 0x10`) instead of truncating beyond 32 bits.
  - `BC_TAG_INT32` values are decoded as ZigZag ULEB128 (`int32(u>>1) ^ -int32(u&1)`), matching `quickjs.c`.
  - Narrow (8-bit) strings are decoded from Latin-1 (ISO-8859-1) to UTF-8; wide (16-bit) strings are decoded from UTF-16LE while tracking whether lone surrogates occurred.
  - **Injective `AtomID` identity**: all binding and variable comparisons in the compiler operate on `AtomID` (`uint32`) rather than decoded UTF-8 strings, preventing distinct JS identifiers containing different lone UTF-16 surrogates from colliding after `U+FFFD` replacement. Functions whose public names contain lone surrogates are kept internal.
  - `BC_TAG_TEMPLATE_OBJECT` consumes its trailing `raw` array object so tagged templates anywhere in a script do not desynchronize the object stream.
  - `BC_TAG_MODULE` decodes local/indirect `Exports`, `Imports`, `StarExports`, and `HasTLA`, cross-checking closure-variable indices against `Root`.
- **Instruction normalization and bounds checking**: short opcodes (`get_loc0..3`, `push_minus1..7`, `call0..3`, `goto8/16`, `if_false8`, etc.) are rewritten into canonical `Inst` opcodes (`OpGetLoc`, `OpPushI32`, `OpCall`, `OpGoto`, `OpIfFalse`, ...), with `get_loc0_loc1` expanded into two `OpGetLoc` instructions preserving the original bytecode `PC`. Local, argument, closure-variable, atom, and constant-pool indices are bounds-checked at decode time, and every branch target byte offset is resolved to an exact instruction index.

---

## 4. Stage 2: Binding Resolution and SCC Type/Effect Inference (`aot/internal/unit`)

The middle end (`unit.Compile`) analyzes the decoded `*qjsbc.File` as a whole compilation unit before emitting IR.

### 4.1 Top-Level Binding Lattice

Rather than scanning constant pools heuristically, `unit` abstractly interprets the `Root` function's control flow and scans all nested functions for mutations, classifying each top-level identifier in a monotone lattice:

$$\text{Unseen} \longrightarrow \text{Unique}(\text{StaticFunc} \mid \text{StaticConst}) \longrightarrow \text{Dynamic}$$

- **Global invalidation**: if any function in the file contains `eval`, `apply_eval`, or `with` opcodes, script-level globals cannot be statically trusted and degrade to `Dynamic`.
- **Redeclaration and mutation**: defining a name more than once, or writing to it via `put_var` / `put_var_ref` anywhere in the file, permanently promotes it to `Dynamic` (preventing `let x = 5` mutated by another function from being folded as a constant).
- **Binding categories (`BindingKind`)**:
  - `BindGlobalFunc`: script-level `function f() {}` declarations (`define_func`). Publicly callable from Go and replaceable in `Runtime` by `Module.Bind`.
  - `BindGlobalLexical`: script-level `const f = (...) => ...` lexical function bindings (`DEFINE_GLOBAL_LEX_VAR` without `JS_PROP_WRITABLE`). Publicly callable from Go by the binding name `f` (never leaking an internal function-expression name) and callable natively by other compiled functions, though `Module.Bind` cannot overwrite non-configurable lexical bindings.
  - `BindModuleExport`: ES module functions exported via `ExportLocal`, exposed under their external `export` name (e.g., `export { a as b }` exposes `"b"`).
  - `BindInternal`: non-exported module-level helper functions compiled solely as direct callees of other compiled functions.
- **Constant extraction**: only non-writable global lexical `const` bindings (in scripts) or `ScopeLevel == 0` non-import `const` bindings (in ES modules) initialized unconditionally on the entry-dominating path to a numeric constant expression are folded as `StaticConst`.
- **Candidate filtering**: generators, `async` functions, derived constructors, functions needing a home object, functions with non-simple parameter lists (defaults, rest, destructuring), and functions capturing enclosing closure variables (`VarRefCount > 0`) are skipped immediately with `SkipNotNormalFunc`, `SkipNonSimpleParams`, or `SkipClosureCapture`.

### 4.2 Interprocedural SCC Solver

Candidate functions form a call graph that may contain recursion and mutual recursion. `unit` decomposes the call graph into strongly connected components (SCCs) in reverse topological order and solves four analyses to a fixed point:

1. **Constraint-based parameter inference**: parameter usage inside SSA (`OpArrayLen`, `OpArrayLoad`, `OpArrayStore`, numeric arithmetic, and forwarding into callee parameters) induces constraints over the lattice $\bot (\text{ParamIgnored}) \to \{\text{ParamNumber}, \text{ParamFloat64Array}\} \to \top (\text{SkipTypeConflict})$. Unused parameters stay `ParamIgnored` and accept any JS value without overhead.
2. **Monomorphic return inference**: all `TermReturn` and `TermTailCall` paths in a function (and across mutually recursive callees) must agree on a single `ir.Kind` (`KindNumber`, `KindBool`, or `KindUndef`); mixed paths yield `SkipMixedReturn`.
3. **Alias-aware `Mutated` propagation**: for every `OpArrayStore` and every call to a callee whose corresponding parameter is `Mutated`, `paramOrigins` walks backward through `OpPhi` nodes to mark every formal array parameter that may alias the target (`ParamInfo.Mutated`). Only `Mutated` parameters are copied back after a call.
4. **Transitive dependency summaries (`unit.Deps`)**: each function accumulates the union of global functions (`BindGlobalFunc`), builtin globals (`Math`, `Number`, TypedArray constructors), `Math`/`Number` properties, and folded global `const` values that it or its callees rely on. `Module.Bind` uses `Deps` to verify that JavaScript has not monkey-patched any assumed binding.

If any callee of a function is skipped, the caller is skipped with `SkipCalleeSkipped`. Functions exceeding Wasmtime's per-function parameter (`1,000`) or local (`50,000`) limits are skipped with `SkipTooLarge`.

---

## 5. Stage 3: Monomorphic SSA IR and Verifier (`aot/internal/ir`)

Each candidate function's reachable basic blocks are ordered in reverse postorder (RPO); unreachable dead bytecode blocks are discarded. The SSA builder (`unit/builder.go`) constructs SSA directly using Braun et al.'s on-the-fly algorithm.

### 5.1 Representation and Zero-Cost Stack Shuffles

Every `ir.Value` carries one static `ir.Type`:

| `ir.Kind` | JS Domain | Wasm Representation |
| --- | --- | --- |
| `KindNumber` | `number` (IEEE-754 binary64) | `f64` |
| `KindBool` | `boolean` | `i32` (`0` or `1`) |
| `KindArray` | `Int8`/`Uint8`/`Uint8Clamped`/`Int16`/`Uint16`/`Int32`/`Uint32`/`Float32`/`Float64` TypedArray | `(ptr: i32, len: i32)` |
| `KindUndef` | `undefined` | *(zero Wasm slots)* |
| `KindUninit` | Temporal Dead Zone (TDZ) marker | *(never materialized; reading emits `TermBail(BailTDZ)`)* |
| `KindIgnored` | Unread formal parameter | *(omitted from Wasm signature)* |

The QuickJS operand stack and local variable slots exist **only** inside the builder's abstract state (`[]*ir.Value`):
- Stack manipulation opcodes (`dup`, `dup1`, `dup2`, `swap`, `nip`, `drop`) permute `*ir.Value` pointers at compile time and emit **zero** IR instructions.
- Local/argument writes (`put_loc`, `set_loc`, `put_arg`, `set_arg`) update the current SSA pointer in that slot without affecting earlier reads (so `g(a, (a = b))` or reusing a local slot across disjoint lifetimes with different types works naturally).
- **Strict `OpPhi` homogeneity**: at control-flow joins, every non-trivial `OpPhi` requires all incoming operands to have the exact same `ir.Type` (and `Elem` for arrays). Merging an uninitialized `var` (`KindUndef`) with a number (`KindNumber`) at a loop header therefore produces a type conflict and cleanly skips the function (`SkipTypeConflict`) rather than guessing `0` or `NaN`.
- **Cross-type equality folding**: `===`/`!==` on identical static types lowers to typed comparison (`OpEq`/`OpBoolEq`); on statically disjoint primitive types (such as `(a > 0) === 1` or `undefined === 0`) it folds to `OpConstBool(false/true)` at compile time.

### 5.2 Context-Sensitive Out-of-Bounds Array Loads (`OOBNaN` vs. `OOBBail`)

In JavaScript, reading an out-of-bounds TypedArray index yields `undefined`. Arithmetic and boolean coercions turn `undefined` into `NaN` or `false` (indistinguishable from `NaN`), whereas returning the value, comparing it with `===`, or passing it to another function makes `undefined` observable:

- **`OOBNaN`**: selected when every SSA consumer of an `OpArrayLoad` coerces its input via `ToNumber` or `ToBoolean` (arithmetic, bitwise ops, relational comparisons, `OpToBool`, `OpArrayStore` value). Out-of-bounds indices produce `NaN` inline with no trap.
- **`OOBBail`**: selected when any consumer could distinguish `undefined` from `NaN` (`TermReturn`, `OpEq`/`OpNe`, `OpCall`, `TermTailCall`, or an uncoerced `OpPhi`). Out-of-bounds indices store `BailOutOfBounds` in `$bail` and trap—producing `*TrapError{Kind: TrapOutOfBounds}` on direct Go calls and a zero-side-effect re-execution on QuickJS for bound calls.
- **`NaN` indices always bail**: on QuickJS-NG, `ta[NaN]` accesses the ordinary object property `"NaN"` rather than an integer-indexed exotic slot. Both `OpArrayLoad` and `OpArrayStore` bail with `BailOutOfBounds` whenever the index is `NaN`.

### 5.3 The `ir.Verify` Firewall

Every constructed `*ir.Func` must pass `ir.Verify` before `unit` hands it to `wasmgen` (and `wasmgen.Emit` runs `ir.Verify` again defensively). `ir.Verify` checks RPO entry invariants, predecessor/successor symmetry, `OpPhi` arity and type homogeneity, operand types for every opcode, SSA dominance (every use is dominated by its definition), non-escape of `KindArray` values, `OOBMode` completeness, and terminator validity. Any violation stops compilation with `*InternalError` so a compiler bug can never emit malformed WebAssembly.

---

## 6. Stage 4: WebAssembly Codegen and Exact Math (`aot/internal/wasmgen`, `libm`, `jsmath`)

### 6.1 Generated Module ABI and `Manifest`

User function names never appear inside the generated WebAssembly binary, eliminating export collisions with `"memory"` or arbitrary Unicode identifiers. Every module emitted by `wasmgen.Emit` conforms to a fixed ABI recorded in `wasmgen.Manifest`:

- **Imports (`"env"`)**: a subset of `wasmgen.Hosts` containing only the math/conversion helpers actually referenced by the module, in canonical `Hosts` order.
- **Memory (`"$mem"`)**: 32-bit unshared linear memory with explicit limits `{min: 1, max: 32768}` (`64 KiB` initial, `2 GiB` hard ceiling so byte offsets never cross the signed `i32` boundary).
- **Globals**:
  - `"$heap"` (`mut i32`, initial `16`): bump-arena pointer (`0` is never a valid array address).
  - `"$bail"` (`mut i32`, initial `0`): `ir.BailCode` written immediately before an intentional `unreachable` trap.
- **Exports**:
  - `"$enter"` (`(param i32)`): sets `$heap = param0` and `$bail = 0` in one raw call without Go heap allocations.
  - `"f0"`, `"f1"`, ...: compiled functions indexed by `ir.Func.Index`. `ParamNumber` maps to `(param f64)`, `ParamFloat64Array` to `(param i32 i32)` (`ptr, elemLen`), and `ParamIgnored` to zero Wasm parameters. Results map to `(result f64)`, `(result i32)`, or empty.

### 6.2 Structured Control Flow, Phi Elimination, and Tail Calls

- **Beyond Relooper structuring**: `wasmgen/structure.go` computes the dominator tree and natural loop forest (`ir.FindLoops`, rejecting irreducible graphs with `SkipIrreducibleCFG`) and lowers RPO blocks directly to nested `loop` / `block` / `if` / `br` constructs following Norman Ramsey's *Beyond Relooper* (ICFP 2022) algorithm—with no `pc` state-machine dispatcher.
- **Critical-edge parallel moves**: each SSA value gets dedicated Wasm local(s). `OpPhi` nodes are lowered by emitting parallel copies along each incoming edge (inside the taken `if`/`else` arm when splitting critical edges), serialized by `ir.SequenceMoves` using a single typed scratch local to break permutation cycles (`a <-> b`).
- **Constant-stack tail calls**: self tail calls (`TermTailCall` targeting the current function) lower to parallel parameter assignment followed by `br` to a function-wrapping `loop`. Cross-function tail calls from functions that do not allocate arena memory lower to the WebAssembly tail-call instruction `return_call` (`0x12`).

### 6.3 Bump Arena (`$alloc`) and Loop-Scoped Reclamation

Local typed arrays (`new Float64Array(n)`, `new Uint8Array(n)`, etc., across all 9 supported TypedArray element types) are allocated by a single per-module internal Wasm helper `$alloc(lenF64: f64, shift: i32) -> (ptr: i32, len: i32)`:

1. Validates `lenF64` against ECMAScript `ToIndex` and QuickJS's `2^31 - 1` byte `ArrayBuffer` limit (`Elem.MaxElems()`), bailing with `BailRangeError` on negative, infinite, or oversized lengths (`NaN` maps to `0`).
2. Computes `bytes64 = len64 << shift` and 8-byte-aligned `end64 = (ptr64 + bytes64 + 7) & ^7` in **64-bit integer arithmetic** so 32-bit shifts cannot wrap around.
3. Checks `end64 <= 2 GiB` and, when `end64` exceeds `memory.size << 16`, executes `memory.grow`, bailing with `BailMemoryLimit` if `memory.grow` returns `-1` (including when blocked by Wasmtime's per-instance `Store.Limiter`).
4. Commits `$heap` only after growth succeeds and zeroes the slice with `memory.fill`.

**Loop and self-tail reclamation (`wasmgen/arena.go`)**: if a natural loop (or self-tail-recursive body) allocates local typed arrays and dataflow analysis proves none of those fresh arrays flow into the loop header's `OpPhi`s or instructions outside the loop, `wasmgen` saves `$heap` in a local before entering the loop and restores `$heap` at the start of every iteration—bounding loop memory footprint to a single iteration.

### 6.4 0-ULP Numeric and Transcendental Semantics

- **Inline Wasm fast paths**:
  - `Math.round(x)`: pure inline Wasm handling `NaN`/`±Inf`/`|x| >= 2^52`, preserving `±0`, mapping `[-0.5, -0]` to `-0.0`, and computing `floor(x) + ((x - floor(x)) >= 0.5 ? 1 : 0)` where `x - floor(x)` is exact.
  - `ToInt32` / `ToUint32`: inline `i32.wrap_i64(i64.trunc_sat_f64_s(x))` for `|x| < 2^63`, calling `env.to_int32_slow` only for `NaN`, `±Inf`, and `|x| >= 2^63`.
  - `%` (`OpMod`): inline `i32.rem_u` fast path for non-negative `uint32` dividends (`+0`..`2^32-1`) and positive `uint32` divisors, paired with a complete inline Wasm port of musl's IEEE-754 `fmod` (emitting the cold `fmod` branch first so Cranelift keeps hot loop values in registers across epoch checks).
  - Variadic `Math.min` / `Math.max`: left-folded inline `f64.min` / `f64.max` (which match ECMAScript `NaN` propagation and `-0 < +0` ordering).
  - Canonical TypedArray indexing: checks `f64.convert_i32_u(i32.trunc_sat_f64_u(idx)) == idx && idx <u len` (accepting `-0.0` as `0`, rejecting fractional, negative, infinite, and `>= 2^32` indices) and applies exact element conversions (`Uint8Clamped` round-half-to-even clamping, `Float32` demote/promote, `ToInt32` width truncation).
- **`libm.wasm` and `jsmath`**:
  - Host `math` libraries differ by 1–2 ULP across OSes and CPU architectures. To achieve platform-independent 0-ULP parity with `qjs.wasm`, `internal/qjswasm/libm.c` compiles the transcendental functions (`sin`, `cos`, `tan`, `asin`, `acos`, `atan`, `atan2`, `exp`, `log`, `log2`, `log10`, `cbrt`, `hypot`), `pow` (with ECMAScript's `|a| == 1 && !isfinite(b) -> NaN` rule), `fmod`, and `to_int32_slow` against the **exact same `wasi-sdk 34` `wasi-libc`** as `qjs.wasm`, producing the embedded 1-page `aot/internal/libm/libm.wasm`.
  - At instantiation time, `libm.wasm` is instantiated in the same `wasmtime.Store` and linked directly to the AOT module's imports. Calls are direct Wasm-to-Wasm calls costing a few nanoseconds (versus ~200 ns to cross into Go).
  - `aot/internal/jsmath` is a line-by-line pure-Go port of those same `wasi-libc` routines (musl, FreeBSD `msun`, and ARM `optimized-routines`) with explicit `float64(a*b)` rounding barriers to prevent hardware FMA fusion. It powers `irinterp` and constant folding, and serves as the bit-exact test reference for `libm.wasm`.

---

## 7. Runtime Execution, Memory Budgets, and Interruption (`aot/instance.go`)

- **Shared Engine Pool**: Wasmtime engines are pooled process-wide by `engineKey{interruptible bool, maxWasmStack int}` with bulk-memory and tail-call enabled, each precompiling `libm.wasm` once. `*aot.Module` reference-counts its `*wasmtime.Module` so `Module.Close()` is idempotent while keeping already-created `Instance`s valid until they close.
- **Per-Instance Isolation and Memory Trimming**: each `Instance` owns one `wasmtime.Store` bounded by `store.Limiter(MaxMemoryBytes, ...)` (`64 MiB` default, up to `2 GiB`), guarded by an `atomic.Bool` (`ErrConcurrentUse` on concurrent entry). When `InstanceConfig.TrimAboveBytes > 0` and a memory-using call grows linear memory past that threshold, the store is transparently rebuilt before the next call while keeping existing `*Func` handles valid.
- **Zero-Allocation Numeric Fast Path**: `Func.CallFloat64` and `Func.CallBool` write `float64` bit patterns into a preallocated `[]wasmtime.ValRaw` buffer on `Func` and invoke `CallUnchecked`. Pure numeric functions that cannot dirty `$heap` or `$bail` skip `$enter` resets completely; with `context.Background()` (or `DisableInterruption: true`), calls make zero Go heap allocations.
- **Call-Scoped Epoch Interruption**: unless `DisableInterruption` is set, generated code checks Wasmtime's epoch counter at function entries and loop headers. During a call with a cancelable `ctx`, `context.AfterFunc(ctx, engine.IncrementEpoch)` arms interruption strictly for the duration of that call and disarms it on exit. Cancellations of already-completed contexts never increment the engine epoch, and concurrent instances sharing the engine whose own contexts are still live simply extend their epoch deadline by `1` in `onEpoch` and continue. After any interruption or trap, `$enter` resets `$heap` and `$bail` so the `Instance` remains immediately reusable.
- **Half-Open Interval Coalescing**: when multiple slice arguments alias or overlap in memory (e.g., `f(Float64s(x), Float64s(x))` or `f(Float64s(x[:4]), Float64s(x[2:6]))`), `coalescer` merges overlapping `[addr, addr+byteLen)` intervals into connected spans, copies each span into the Wasm arena once (checking `ctx.Err()` every `16 MiB`), passes interior `(spanPtr + offset, len)` pairs to Wasm, and writes back only spans touched by a `Mutated` parameter once upon success.

---

## 8. Transparent QuickJS Binding (`aot/bind.go` and `internal/qjswasm`)

`aot.Load` (and `Module.Bind`) accelerates script-level global function declarations inside a `qngg.Runtime` without changing observable JavaScript semantics.

1. **Zero-Getter TypedArray Introspection (`QJS_GetTypedArrayInfo`)**: `internal/qjswasm/helpers.c` exports a small C helper that inspects QuickJS internal slots (`JS_GetTypedArrayType`, `JS_GetTypedArrayBuffer`, `JS_GetArrayBuffer`, `JS_IsImmutableArrayBuffer`) without invoking JavaScript getters or prototype lookups. Go receives `qngg.TypedArrayInfo{Kind, Addr, ByteLen, Immutable}` and copies bytes in bulk via `ReadTypedArrayBytes` / `WriteTypedArrayBytes`.
2. **Pre-Evaluation Builtin Capture and Atomic Installation**:
   - `aot.Load` snapshots `Math`, `Number`, their methods/constants, and the TypedArray constructors *before* evaluating the user script, then compiles, evaluates the script once, and binds. If the script itself monkey-patches a builtin that a compiled function depends on, pre-flight verification detects the mismatch and refuses to bind (`*BindError`) before installing anything.
   - Pre-flight verification checks every target global with `Object.getOwnPropertyDescriptor` (must be a writable/configurable data property holding a function) and verifies every folded `StaticConst` with `Object.is`.
   - Active bindings are tracked per `*qngg.Runtime` in a weak map (`weak.Pointer[qngg.Runtime] -> weak.Pointer[Binding]`) cleaned up via `runtime.AddCleanup`, enforcing at most one active `Binding` per runtime (`ErrAlreadyBound`) without preventing GC. `Binding` records `rt.Global()` at bind time so it detects `Runtime.Restore` snapshots (`stale()`) and avoids touching invalidated JS handles.
3. **Two-Layer Guard Wrapper and Deopt Fallback**:
   - **JavaScript guard wrapper**: preserves `Function.prototype.length`, `name`, `this`, `arguments`, and constructor semantics (`if (new.target !== undefined) return Reflect.construct(orig, arguments, new.target)`). Before crossing into Go, it checks `state.live`, verifies `typeof arg === "number"` for numeric parameters (allowing `NaN` and `±Infinity`, declining strings, objects, or missing `undefined` arguments), and—unless `BindConfig.TrustedBindings` is set—verifies that all transitive `Deps` still hold their original data-property values. Failed checks increment `GuardDeclines` and call `orig.apply(this, arguments)` purely in JS.
   - **Go native callback & deopt re-execution**: validates `Float64Array` arguments via `TypedArrayInfo` (declining plain `Array`s, other TypedArray kinds, detached/immutable buffers, or misaligned overlapping views via a private `Symbol("aot.bail")`), coalesces overlapping views over the same `ArrayBuffer`, and runs Wasm. If Wasm traps with any `*TrapError` (`TrapRangeError`, `TrapOutOfBounds`, `TrapUninitialized`, `TrapStackOverflow`, `TrapMemoryLimit`), **no bytes have been written back to QuickJS**, so the callback increments `DeoptBailouts` and returns the private bail symbol; the JS wrapper then invokes `orig.apply(this, arguments)` so QuickJS produces its native exception, property access, or `undefined`. Context interruptions (`qngg.ErrInterrupted`) are never re-run and propagate immediately.

---

## 9. Native Code Cache Security Model (`aot/cache.go`, `aot/abi.go`)

Deserializing precompiled Cranelift machine code (`wasmtime.NewModuleDeserialize`) executes host code without re-verifying instruction semantics, making `aot.Cache` a privilege boundary equivalent to `dlopen`:

1. **Domain-separated `CacheKey`**: SHA-256 over `"qngg-aot-cache-v1"` followed by length-prefixed fields: `wasmtime.Version`, `runtime.GOOS`, `runtime.GOARCH`, the engine profile string (`epoch`, `stack`, Wasm features), a canonical `"qngg-aot-manifest-v2"` SHA-256 digest, and the generated Wasm bytes.
2. **`QAOT1` Envelope and TOCTOU Elimination**:
   - File format: `"QAOT1" (5B) || flags (1B) || key (32B) || hmac_sha256 (32B) || payload`.
   - `DirCache` checks that the cache directory is a real directory (via `os.Lstat`, rejecting symlinks) owned by the effective UID with mode `Perm() & 0o022 == 0` on Unix.
   - Artifacts are opened once with `O_RDONLY | O_NOFOLLOW`, `f.Stat()`-checked on the open file descriptor (regular file, private ownership/mode, size `<= 256 MiB + header`), read into memory with a `+1` byte concurrent-modification sentinel, envelope- and HMAC-verified in memory, and passed directly to `wasmtime.NewModuleDeserialize(eng, payload)`—never `NewModuleDeserializeFile`.
   - `WithHMACKey` (>= 32 random secret bytes) authenticates `"QAOT1-mac" || key || u64le(len) || payload` in constant time. It is required on non-Unix platforms (where POSIX UID ownership checks are unavailable) and recommended on shared or network filesystems.
3. **Full ABI Verification (`checkModuleABI`)**: before any `CallUnchecked` handle is constructed—both after cache deserialization and after fresh Cranelift compilation—`checkModuleABI` verifies that every Wasm import and export (`$mem` limits `{1, 32768}`, mutable `i32` `$heap`/`$bail`, `$enter`, and `f0..fN` parameter/result types) matches `wasmgen.Manifest` one-to-one. Any mismatch closes the native module immediately and falls back to fresh compilation.
4. **Best-Effort Atomic Writes**: `DirCache.Put` writes files with mode `0o600` via `internal/atomicfile.Write` (temp file + rename). Any I/O, permission, or verification failure is reported to `WithCacheErrorHandler` and treated as a cache miss without failing `Compile`.

---

## 10. Multi-Tier Verification and Differential Fuzzing

Rather than relying on approximate floating-point assertions, `aot` validates compiler correctness across three independent execution engines:

1. **QuickJS-NG (`qjs.wasm`)**: the ground-truth JavaScript specification oracle.
2. **IR Reference Interpreter (`aot/internal/irinterp`)**: a bounded, pure-Go SSA interpreter implementing the normative semantics of `ir/ir.go` on top of `aot/internal/jsmath`, with zero knowledge of WebAssembly lowering.
3. **Wasmtime + `libm.wasm`**: the lowered WebAssembly binary running on Cranelift, exercised both via direct `Func.Call` and via bound `aot.Load` wrappers.

Key test and fuzz harnesses:
- **Seam and Oracle Suites (`aot/internal/seamtest`, `aot/oracle_test.go`, `aot/regression_test.go`)**: compare `Observation` snapshots—return `ValueKind`, canonicalized `NaN` + exact `math.Float64bits` (`+0` vs `-0` distinguished via `SameValue`), post-call byte snapshots of all array arguments, and thrown JS error classes—across QuickJS, `irinterp`, direct calls, and bound calls.
- **Decoder & Mutation Fuzzing (`qjsbc` fuzz tests, `FuzzCompileMutated`)**: fuzzes raw wire bytes as well as structurally mutated `BC_VERSION 29` images with recomputed `bc_csum` headers to ensure untrusted bytecode never triggers panics, unbounded allocations, `*InternalError`, or Wasmtime validation failures.
- **Grammar-Guided Differential Fuzzing (`aot/fuzz_test.go`, `aot/fuzzgen_test.go`)**: synthesizes typed and edge-case JS programs (nested loops, labeled breaks, ternary array merges, `g(a, (a = b))`, overlapping `Float64Array.subarray` views, loop-local allocations, boundary floats `±0`, `NaN`, `±Inf`, `0.49999999999999994`, `2^52 + 1`, `2^63`, `1e22`, and deliberate type mismatches/OOB accesses) and asserts bit-for-bit agreement across QuickJS, direct calls, and bound calls while enforcing a minimum AOT compilation yield so the fuzzer cannot degenerate into trivial skips.
- **Baseline + Shape IC Differential Fuzzing (`aot/fuzz_baseline_test.go`)**: `FuzzBaselineDifferential` synthesizes dynamic JS across 12 adversarial scenarios—monomorphic/polymorphic/megamorphic shapes, prototype mutations (`Object.create`, `setPrototypeOf`, `proto_epoch`), `defineProperty` accessors/non-writable/frozen/sealed objects, `delete`, `Proxy`, dense/holey/sparse arrays, TypedArrays (`DataView` NaN aliasing, detached/immutable/resizable buffers), closures (`JSVarRef`), `try`/`catch`/`finally`, classes/`super`/`#private`, and `Error.stack` `line:col` parity—comparing plain QuickJS against `EvalBaseline` and `EnableTierUp` while asserting zero refcount/object/string leaks after `rt.GC()`.

---

## 11. Shared-Memory AOT, Shape IC, Auto Tier-Up, and Tier 2 Bridge (AOT v2)

AOT v2 links compiled WebAssembly modules directly into the owning `qngg.Runtime`'s `wasmtime.Store` (`Linker.DefineInstance(store, "qjs", rt.instance)`), sharing `qjs.wasm`'s linear memory and exported growable `__indirect_function_table`:

1. **Dynamic ABI Contract (`QJS_GetABIOffsets`)**: `internal/qjswasm/aot_rt.c` exports a 99-field layout table (probing bitfields at runtime, covering `JSValue` NaN-boxing constants, `JSObject`/`JSShape`/`JSProperty`/`JSVarRef`/`JSFunctionBytecode`/`JSContext`/`JSRuntime`/`JSStackFrame`/`JSTypedArray`/`JSArrayBuffer` offsets, `PropICSize = 64`, `aot_spec_budget`, and class IDs) with a deterministic 64-bit FNV-1a layout hash. Go binds compiled `JSAOTFunc` slots into `__indirect_function_table` under `qngg.Config.MaxAOTTableSlots` (default `16,384`), and `Runtime.Snapshot` / `Runtime.Restore` cleanly unbind slots (`QJS_PrepareSnapshot`) and bump the table generation so restored runtimes never see stale funcrefs.
2. **Tier 1 compilation**. The shared module builder offers each eligible bytecode function to MIR O0. The builder constructs SSA, optimizes loops, inserts reference-count operations and emits Wasm. If MIR declines a function, the baseline emitter can still try it. Both emitters use the same IC numbering. The following implementation details describe the **legacy baseline compiler (`aot/internal/baseline`)**:
   - Lowers normal JS bytecode functions (including nested closures, methods, constructors, ES modules, and top-level `await`) into a single Core Wasm module using `i64` NaN-boxed locals, inline `int32`/`float64` arithmetic and comparisons, inline stack-limit prologue checks (`__stack_pointer < rt->stack_limit`), read-only non-captured formal argument borrowing (zero entry `dup` / exit `free`), a static `verifyRefcount` pass guaranteeing balanced `JS_DupValue`/`JS_FreeValue` ownership across every CFG join and exception unwind edge, and exact `sf->cur_pc` updates for `Error.stack` parity.
   - **Local Type Inference, Unboxed `i32`/`f64` Locals & Expanded Borrowed Operands (`typeinfo.go`, `typeops.go`, `borrow.go`, `ops_arith_unboxed.go`)**: a two-pass ES2023/BigInt-sound forward dataflow analysis promotes non-captured numeric/non-RC locals to native Wasm `i32` (`repI32`), `f64` (`repF64`), or non-RC `i64` (`repNonRC`) and keeps intermediate stack expressions unboxed (`stackI32`/`stackF64`) across loops, arithmetic, bitwise ops, comparisons, branches, and array index guards (with automatic edge/catch widening coercions). For remaining `vtAny` non-captured locals/args, intra-block borrowed-operand analysis eliminates `dup`/`free` RMWs across property/array receivers & keys, arithmetic, bitwise, comparisons, unary ops, conditional branches, nullish checks, and direct call callees/args (`<= 8`).
   - **Direct AOT → AOT `call_indirect` Dispatch (`call.go`)**: imports `"qjs"."__indirect_function_table"` and dispatches JS function/method calls (`OpCall`, `OpCallMethod`, `OpTailCall`, `OpTailCallMethod`) directly via shared module-internal `$call0..$call3` and `$callN` helpers with a minimal linear-memory `JSStackFrame` (preserving `Error.stack` and `rt->aot_cur_new_target`), fused borrowed-receiver `OpGetField2 + OpCallMethod`, and borrowed call arguments (`argc <= 3`), falling back cleanly to `qjs_rt_call*` for C builtins, interpreter functions, closures with captured `var_refs`, cross-realm calls, or Tier 2 declines.
   - **Inline Array & TypedArray Fast Paths (`array.go`)**: inlines dense `JS_CLASS_ARRAY` (`fast_array == 1`) and TypedArray loads/stores with inline `ref_count` fast paths (`ref_count > 1` decrement without C calls), falling back to `qjs_rt_*` on holes, sparse arrays, frozen/immutable buffers, or prototype setters.
   - **4-Way Polymorphic `JSShape` & Global Variable Inline Caches (`ic.go`) + GC-Resilient `shape_id` Cache (`aot_rt.c`)**: each property access allocates a 64-byte (1 cache line) 4-entry `QJSAOTPropIC` keyed by ABA-safe `JSShape.shape_id` and `JSRuntime.proto_epoch`, accelerating own data reads/writes and prototype method lookups (`get_field`, `put_field`, `get_field2`) with monomorphic early-exit before falling back on megamorphic sites; global variable loads/stores (`get_var`, `get_var_undef`, `put_var`) reuse `QJSAOTPropIC` to cache own slots in `ctx->global_var_obj` / `ctx->global_obj` while guarding both global `shape_id`s and lexical TDZ (`JS_UNINITIALIZED`). A fixed-size 2-way 256-entry `shape_id` cache in `aot_rt.c` preserves canonical `shape_id`s for recreated class shapes across GC cycles (invalidated immediately on prototype or atom destruction so strict ABA safety holds with zero GC retention).
   - **Per-Function Compile Limits (`cfg.go`)**: Wasmtime compiles each Wasm function in one piece and Cranelift's time and memory grow faster than linearly with function size, so functions over 32,768 bytecode instructions, or whose emitted Wasm locals times structured control constructs exceed 2^24 (Cranelift's SSA construction adds a block parameter per local per join), stay on the QuickJS interpreter and are reported in `BaselineBinding.Skipped()`. These are module factories and generated tables that run once: in the Web Tooling Benchmark, a minified prettier parser factory took 6.4 GB to compile (and aborted the process on a 2 GiB allocation in Cranelift's e-graph pass), and coffeescript's Jison parser tables 40 s.
3. **Speculative recompilation**. MIR O2 specializes bytecode using live IC feedback. It can inline calls, remove redundant guards and resume in the interpreter at the failing instruction using saved frame state. Repeated failures invalidate the specialization and can trigger recompilation. The original Tier 1 slot remains available. The policy defers some functions, including selected direct call targets with versioned loops, to **Tier 1.5 (`aot/speculate.go`, `aot/internal/baseline/speculate.go`, `inline.go`, `inline_ops.go`)**:
   - **Warmup & Trigger**: each Tier 1 function with IC sites counts down `b->aot_spec_budget` (default `256`, or `1024` for asynchronous strict O2, configurable via `SpeculateThreshold` or disabled via `DisableSpeculate: true`), plus a zero-fast-path-cost tick on the cold interrupt poll path so single-call loop dispatchers upgrade on their next invocation. When budget hits zero, `qjs_rt_speculate` calls `env.jsHostSpeculate` synchronously; Go inspects live `b->aot_ic` in linear memory (including observed own-property value-tag bitmasks in `proto_epoch`) and considers O2. The legacy path compiles a Tier 1.5 specialization when guarded inlining or `>= 2` speculative numeric unboxings apply.
   - **Cross-batch calls in strict O2**. In strict O2, the asynchronous worker collects more feedback before the first compilation. Explicit nonzero budgets still apply and a manager shared by several bindings uses the lowest requested budget. A caller first tries a local batch member or companion. For a missing target with a known fast cell, O2 can call the current fast entry through the Wasm table. The caller checks the function identity, epoch, realm and live slot. The cell must name that slot and a nonzero fast entry. An empty or stale cell takes the existing fallback, so installation and replacement can enable the fast path without rebuilding the caller. Targets without cells still depend on batch membership. See [M4n](research/mir-m4n.md).
   - **Guarded Small-Method Inlining (Depth 2)**: inlines small acyclic prototype methods, static/own methods (`Strength.stronger`), and global helpers (`<= 48` insts, no closures) under `(shape_id, proto_epoch, expected_func)` guards with deferred lookup when arguments are pure, sloppy-mode `thisLoc` (`push_this; put_loc`) folding, intra-block borrowed `this`/arg peepholes (eliminating redundant RC traffic and redundant receiver shape checks), exact-sized inline local pools, and a strict No-Throw-After-Mutation rule. Any guard miss or slow-path bailout unwinds inline slots cleanly and falls back to the real Tier 1 call preserving exact `Error.stack`. Freeing the bytecode of an inlined or cached callee bumps `rt->proto_epoch`, and so does freeing a function object that Tier 1.5 code or a call IC compares by address (every closure of a Tier 1.5 callee's bytecode, and the function a Tier 1 call IC recorded, `JSObject.aot_pinned`), preventing GC/ABA aliasing. Other closures are freed without a bump: a call site whose recorded closure was freed (a closure created per call) goes megamorphic instead of pinning each new one, so closure churn does not invalidate every prototype IC of the runtime.
   - **Pure-Prefix Speculative Numeric Unboxing & Deopt**: monomorphic own numeric `OpGetField` sites in the function's side-effect-free prefix unbox directly into `stackI32` / `stackF64` (feeding into `typeinfo.go` local unboxing), deoptimizing via `qjs_rt_deopt` (which permanently reverts `b->aot_slot` to `b->aot_fallback_slot` to prevent deopt thrashing) and returning `JS_UNINITIALIZED` so the caller re-runs cleanly on Tier 1 with zero double side effects.
   - **Global Constants (`aot/speculate_gconst.go`, `aot_rt_ops.c`)**: a monomorphic `get_var` / `get_var_undef` site whose variable holds an int32, float64 or boolean compiles to that value. An initialized global lexical `const` never changes and needs no guard. A script's global `var` is created *watched* by `JS_DefineGlobalVar` (it carries `JS_PROP_LENGTH`, which every fast path that overwrites a data property already leaves to `JS_SetPropertyInternal2` / `JS_DefineProperty`, as for Array `length`), and its embedded value is guarded by a cell of `JSRuntime.aot_gconst`: one `i32.load` of a constant address and a branch to the ordinary global IC (or, inside an inlined callee, to the real call) once the cell is cleared. The write barrier in those two functions and in `delete_property` clears the var's cells on any change of value, `Object.defineProperty` or `delete`, and stops watching the var; the first store into a var still holding `undefined` (`var x = 1` is `define_var` then `put_var`) keeps it watched when nothing embedded it. ICs never cache a watched var for writing, so a var that changes value pays one slow write before its IC fills. Go allocates cells (reusing a valid one per global object and atom) while it reads feedback in the speculation callback; C only clears them, so a cleared cell stays cleared and the code that embedded it keeps working on its slow path. Freeing a context clears its global object's cells.
4. **Automatic Hot-Function Tier-Up (`aot/tiered.go`)**: `aot.EnableTierUp(rt, cfg)` configures `JSRuntime.aot_tierup_threshold` (default `50`). Cold code stays on the QuickJS interpreter with zero compile cost; when a `JSFunctionBytecode.call_count` reaches threshold, `JS_CallInternal` invokes `env.jsHostTierUp` synchronously, Go decodes the detached bytecode subtree (`qjsbc.DecodeFunction`), compiles unbound functions (`SkipPreorder`), installs slots using `*wasmtime.Caller` without re-entering `qjs.wasm`, and immediately dispatches compiled Wasm (which subsequently qualifies for speculative recompilation). Once `MaxAOTTableSlots` is reached, callbacks short-circuit before decoding/compiling.
5. **Tier 2 Shared-Memory Guard Bridge (`aot/bind_shared.go`, `wasmgen.EmitShared`)**: enabling `BindConfig{SharedMemory: true}` compiles eligible Tier 2 functions with in-place `JSAOTFunc` guard shims linked against `"qjs"."memory"` and same-store `"libm"`. The Wasm guard validates `!sf->is_constructor`, `argc`, NaN-box tags, and `Float64Array` backing buffers (`fast_array`, `!detached`, non-resizable `max_byte_length < 0`, `!immutable`), passing zero-copy `(ptr, count)` pointers straight into Tier 2 unboxed code and returning `JS_UNINITIALIZED` on guard decline or recoverable deopt bail so `JS_CallInternal` falls directly into the interpreter. Ineligible or untrusted-with-deps functions seamlessly stay on isolated `Instance` wrappers.
   - **Automatic Tier 2 under `EvalBaseline` (`aot/tier2_auto.go`, `aot/tier2_closures.go`)**: `EvalBaseline` also compiles the script's numeric loop kernels (and FastMath kernels when enabled) to shared-memory Tier 2. Nested function declarations that read their parent's variables qualify: a captured variable is read from the live closure's `var_refs` on every call (compiled code cannot run JavaScript, so it cannot change during the call), and a call to a sibling declaration (`fclosure k; put_loc L` in the parent's prologue, `L` never written otherwise, no `eval`/`with` in the script) is a direct call, the callee's captured variables reached through the sibling's own `var_refs` when the caller does not capture them itself.
   - **Automatic array specialization** runs when MIR O0 is enabled. `mir/kernel` imports the numeric SSA inferred by `unit`, checks array parameters at entry and computes dominators and natural loops. `wasmgen.EmitKernels` lowers these graphs to numeric IR for the same SIMD128 and scalar unroll passes used by the explicit API. The legacy path supplies already-specialized IR to `EmitShared`. Both paths use the same range proof for plain arrays.
   - **Plain `Array` kernels**: every kernel with array parameters gets a second variant for plain JS `Array`s of numbers (`ir.ElemValue`): it reads the elements as NaN-boxed `JSValue`s in place (an `int32` or a `float64`, decoded without a branch) and stores `float64` `JSValue`s (canonical NaN), so the array keeps holding only numbers. The guard picks the variant from the class of the first array argument and requires, for a plain `Array`, `JS_CLASS_ARRAY`, `fast_array`, `JSObject.aot_num_elems` (below), `length == count` and 8-aligned element storage. Element accesses of the plain variant have no bounds checks: an *entry range guard* (analysis in `mir/kernel/range.go`, emission in `wasmgen/erg.go`) proves before the call that every index the function (and every compiled function it calls) can compute is in `[0, count)`. It gives each index an interval whose ends are expressions over the entry values (number parameters and captured variables, which must be integers of magnitude at most `2^51`, array lengths and constants, combined by `+ - *`, `min` and `max`), from loop tests (`i <= n` in the body), for variables stepped alongside a counted one (`++row`) the trip count, and for other values the comparisons on the paths to them, through `x | 0` (NavierStokes' `advect` clamps a coordinate computed from element values with `if (x < 0.5) x = 0.5; else if (x > width + 0.5) ...` before indexing with `x | 0`; a NaN passes such tests and gives index 0, which the guard accounts for); a function whose indexes it cannot bound gets no plain variant. A call whose entry values fail the check declines before doing anything.
   - **Tier 1 fallback**: these guards decline (and bail, before any side effect) into the function's Tier 1 code instead of the interpreter: the function is compiled by Tier 1 too, and its bytecode holds the guard in `aot_slot` and the Tier 1 code in `aot_fallback_slot` (with a zero speculation budget), which the guard calls through `"qjs"."__indirect_function_table"`. Such Tier 1 code is never speculated on. Without `aot_num_elems` in `qjs.wasm`, `EvalBaseline` keeps the earlier behavior (Float64Array variants only, declines to the interpreter).
   - **`JSObject.aot_num_elems`**: a bit of every fast `JS_CLASS_ARRAY` object, set when every element in `[0, count)` is a number. QuickJS sets it when it creates an array (empty, or from a list of values: array literals and the builtins built on `JS_NewArrayFrom` / `js_create_array`, and `with`, `toSorted`, `toSpliced` and `toReversed`, which rescan their result), and clears it on any store of a non-number into the element storage (`OP_put_array_el`, `push`, `JS_DefineProperty`, appends, Tier 1's inline element stores and `push` intrinsic) and when an array leaves fast mode; it is never set again by a later store, so an array that once held a non-number stays unmarked. Tier 1's dense-array loop prescan is skipped for marked arrays.
6. **Baseline Native-Code Caching (`aot/cache.go`)**: `BaselineConfig.{Cache, CacheDir}` and `TieredConfig.{Cache, CacheDir}` cache serialized Wasmtime native modules framed with binding metadata (`QBL1`) through `internal/wasmcache` (`QAOT1` envelope + optional HMAC-SHA256). Cache keys hash `wasmtime.Version`, `GOOS`/`GOARCH`, runtime `EngineProfile` (`StrictInterruption` epoch mode, stack limit), `QJS_GetABIOffsets` hash, `baseline.CompilerVersion`, `baseline.RuntimeManifestHash()`, compile options (`EnableSpeculate`, `SkipPreorder`, limits), and bytecode SHA-256. When O0 participates, the key also includes `mir/codegen.Version` (`mir-v16`). This separates those modules from legacy `baseline-v2.17` artifacts while preserving old keys. The baseline version still matters for mixed modules. Speculative batches use live runtime feedback and are never persisted, so changing O2 policy alone can reuse identical Tier 1 modules. Cache hits bypass `qjsbc.Decode`, `baseline.Compile`, and Cranelift entirely while enforcing full post-deserialization `checkBaselineModuleABI` verification.
