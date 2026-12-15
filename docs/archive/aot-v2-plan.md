# AOT v2 Design Plan: Shared-Memory Baseline + Shape IC Compiler

> **Status**: Implemented (Phases 0–5 complete on `aot-remediation`)
> **Target**: General-purpose JavaScript acceleration across all normal JS functions (objects, arrays, closures, strings, `try`/`catch`) via same-store Wasm↔Wasm linking with `qjs.wasm`, coexisting with the existing unboxed numeric/`Float64Array` `aot` compiler as a 2-tier system.
> **Measured Highlights (Apple M5 Ultra, `darwin/arm64`)**:
> - `call_indirect` dispatch overhead: **1.23 ns/call** (0 allocs/op).
> - Octane 2.0 Core 8 Baseline + Array + 2-Way Shape IC (`EvalBaseline`): beats QuickJS-NG on all 8 suites (**1.91×** `Richards`, **1.81×** `NavierStokes`, **1.57×** `Crypto`, **1.30×** `DeltaBlue`, **1.38×** 8-suite geomean vs QuickJS-NG / **4.28×** geomean vs `goja`).
> - Tier 2 Shared-Memory (`BindConfig{SharedMemory: true, TrustedBindings: true}`): **26.2–28.1 ns/call** (**19×–55×** lower call overhead than isolated Go-boundary `Trusted`, faster than QuickJS even on 1-instruction calls) and **9.78 µs** on 10k-element `Float64Array` (**34.1×** faster than QuickJS, **3.95×** faster than staging-copy Tier 2).
> - Baseline native-code cache (`internal/wasmcache`, `QBL1`): `richards.js` load+eval drops from **23.5 ms** cold to **1.37 ms** warm (**17.2×** faster).
> - Differential fuzzing (`FuzzBaselineDifferential`): 2,683+ adversarial executions across shapes, prototypes, arrays, TypedArrays, closures, `try`/`catch`, `Proxy`, `defineProperty`, and `Error.stack` with 0 mismatches and 0 refcount leaks.

---

## 1. Motivation and Current Bottlenecks

The current `github.com/ironpark/qngg/aot` package compiles a statically typed numeric and `Float64Array` subset to Core WebAssembly and matches or beats V8 (`v8go`) on pure numeric kernels (`Factorial`, `Fib30`, `Sieve100k` — 15×–71× faster than QuickJS-NG). However, general dynamic JavaScript (such as the Octane 2.0 core 8 suites: `Richards`, `DeltaBlue`, `Crypto`, `RayTrace`, `EarleyBoyer`, `RegExp`, `Splay`, `NavierStokes`) remains entirely on QuickJS-NG's bytecode interpreter for three structural reasons:

1. **Separate `wasmtime.Store` and linear memory**: `aot.Instance` cannot read QuickJS heap objects (`JSObject`, `JSString`, plain `Array`) directly. Bound calls must cross the `qjs.wasm` ↔ Go ↔ `aot.wasm` boundary (~520 ns floor per call) and copy arguments.
2. **Interpreter dispatch & missing Inline Cache (IC)**: QuickJS-NG's `JS_CallInternal` decodes bytecodes in a C switch loop and performs hash-table property lookups on every `get_field` / `put_field` / method call.
3. **Heap lifetime coupling**: Object allocation, property transitions, closures, strings, and exceptions depend directly on `JSContext`, reference counting (`JS_DupValue` / `JS_FreeValue`), and QuickJS's cycle collector.

### Why Path 2 Fits QNGG Uniquely Well

Two existing facts in this repository make a shared-memory Wasm↔Wasm compiler unusually clean:

1. **QuickJS-NG on `wasm32-wasip1` uses 64-bit NaN-boxing (`JS_NAN_BOXING = 1`)** (`internal/qjswasm/quickjs/quickjs.h:175, 253`):
   - Every `JSValue` is a single `uint64_t` → **one Wasm `i64` local / register**.
   - Upper 32 bits are the signed `int32` tag (`JS_VALUE_GET_TAG(v) = int32(v >> 32)`).
   - Reference-counted values are **exactly** those with `tag < 0` (`JS_TAG_FIRST = -9` through `JS_TAG_OBJECT = -1`), testable in **1 Wasm instruction** (`i64.lt_s(v, 0)`).
   - `JS_TAG_INT = 0`: checking that both `a` and `b` are `int32` takes **3 Wasm instructions** (`i64.eqz(i64.shr_u(i64.or(a, b), 32))`).
   - `JS_TAG_FLOAT64` (`(uint32)(tag - (-9)) >= 17`): unboxing a `double` is `f64.reinterpret_i64(v + (JS_FLOAT64_TAG_ADDEND << 32))` (**2 Wasm instructions**).
   - `JS_EXCEPTION` is the constant `0x00000006_00000000` (`JS_MKVAL(6, 0)`).
2. **`wasmtime-pure-go` natively supports same-store cross-module linking and growable `funcref` tables**:
   - `Linker.DefineInstance(rt.store, "qjs", rt.instance)` lets compiled Wasm modules import `qjs.wasm`'s linear `memory` and C slow-path exports directly (just as `aot` already links `libm.wasm` in the same `Store` for ~2 ns calls).
   - Compiling `qjs.wasm` with `-Wl,--export-table -Wl,--growable-table` exposes its `__indirect_function_table`. Go grows the table (`Table.Grow` / `Table.Set`) to install compiled Wasm function references, and `qjs.wasm` invokes them directly via standard C function-pointer `call_indirect` (**~2 ns, zero Go crossings**).

---

## 2. Target 2-Tier Architecture

```mermaid
flowchart TB
    CALL["qjs.wasm :: JS_CallInternal(b)"]
    CALL -->|"b->aot_slot == 0"| INTERP["QuickJS-NG Interpreter\n(cold code, eval, async/generators)"]
    CALL -->|"Tier 1: call_indirect (~2 ns)"| T1["Baseline + Shape IC Wasm\n(all normal JS functions:\nobjects, arrays, closures, try/catch)"]
    CALL -->|"Tier 2: call_indirect (~2 ns)"| T2["Unboxed Numeric/TypedArray Wasm\n(existing aot SSA compiler;\ninline Wasm guard eliminates 520 ns Go floor)"]
    T1 <-->|"shared linear memory +\ndirect Wasm->Wasm qjs_rt.* calls"| QJS["qjs.wasm\n(memory, JSObject/JSShape,\nC slow-paths, GC/refcount)"]
    T2 <-->|"shared linear memory\n(zero-copy Float64Array views)"| QJS
```

- **Tier 1 (New — General-Purpose Baseline + Shape IC)**: compiles any normal JS function (including methods, closures, constructors, objects, plain `Array`s, strings, RegExp calls, `try`/`catch`) into Wasm sharing `qjs.wasm`'s `Store` and `memory`.
- **Tier 2 (Existing `aot` SSA compiler)**: stays intact for unboxed `f64`/`Float64Array` kernels (and can optionally attach via a tiny Wasm guard shim in the same `Store` to drop bound call overhead from ~520 ns to ~5 ns and eliminate `Float64Array` copies).

---

## 3. ABI Contract Between `qjs.wasm` and Compiled Wasm

### 3.1 Function Dispatch Signature (`JSAOTFunc`)

Every Tier 1 compiled Wasm function uses a single uniform signature matching `JS_CallInternal`:

```c
typedef JSValue (*JSAOTFunc)(
    JSContext *ctx,        // i32
    JSValueConst func_obj, // i64
    JSValueConst this_val, // i64
    int32_t argc,          // i32
    JSValueConst *argv,    // i32 (pointer into qjs.wasm linear memory)
    void *ic_data          // i32 (per-JSFunctionBytecode IC array, or 0)
);
// Wasm signature: (param i32 i64 i64 i32 i32 i32) (result i64)
```

In `internal/qjswasm/quickjs/quickjs.c` (via `internal/qjswasm/patches/quickjs.patch`), the upstream patch stays minimal (~15 lines total):
1. Add `uint32_t aot_slot; void *aot_ic;` (and `uint16_t call_count;` in Phase 4) to `JSFunctionBytecode`, initialized to `0` and freeing `aot_ic` in `free_bytecode_atoms` / `JS_FreeFunctionBytecode`.
2. Add `uint32_t shape_id;` to `JSShape` (assigned from a monotonic `uint32_t` counter on `JSRuntime` in `js_new_shape2`) plus a `uint32_t proto_epoch;` counter on `JSRuntime` incremented on prototype mutations (`JS_SetPrototypeInternal`, modifying prototype properties).
3. Add a 3-line fast hook at the start of `JS_CallInternal`:
   ```c
   if (unlikely(b->aot_slot != 0)) {
       return ((JSAOTFunc)(uintptr_t)b->aot_slot)(
           ctx, func_obj, this_obj, argc, argv, b->aot_ic);
   }
   ```

### 3.2 Dynamic Layout Discovery (`QJS_GetABIOffsets`)

Compiled Wasm never hardcodes QuickJS-NG C struct offsets. At runtime startup, `qjs.wasm` exports `QJS_GetABIOffsets(uint32_t *out)` returning exact `offsetof`/`sizeof` values plus a deterministic ABI layout hash mixed into cache keys:

- `JSObject`: `offsetof(shape)`, `offsetof(prop)`, `offsetof(class_id)`, flags bitfield byte offset & `fast_array`/`extensible` bit masks, `offsetof(u.array.u1.size)`, `offsetof(u.array.u.values)`, `offsetof(u.array.u.ptr)`, `offsetof(u.func.var_refs)`
- `JSProperty`: `sizeof(JSProperty)` (8 bytes on Wasm32)
- `JSShape`: `offsetof(shape_id)`, `offsetof(proto)`
- `JSVarRef`: `offsetof(pvalue)`
- `JSContext`: `offsetof(interrupt_counter)`, `offsetof(rt)`
- `JSRuntime`: `offsetof(proto_epoch)`
- `JS_CLASS_ARRAY`, `JS_CLASS_UINT8C_ARRAY`..`JS_CLASS_FLOAT64_ARRAY`

### 3.3 Runtime Helper Exports (`internal/qjswasm/aot_rt.c`)

All slow-path C helpers live in a standalone file `internal/qjswasm/aot_rt.c` (keeping `quickjs.patch` tiny) exported under `"qjs"` for direct Wasm→Wasm import:

| Category | Exports (`qjs_rt_*`) |
| --- | --- |
| Refcount & GC | `dup_value`, `free_value` (called only when `i64.lt_s(v, 0)`) |
| Arithmetic & Coercion | `add`, `sub`, `mul`, `div`, `mod`, `pow`, `neg`, `inc`, `dec`, `bit_op`, `to_number`, `to_bool`, `to_int32` |
| Comparisons | `lt`, `lte`, `gt`, `gte`, `eq`, `strict_eq`, `in`, `instanceof`, `typeof` |
| Properties & IC | `get_field_ic`, `put_field_ic`, `get_field2_ic`, `get_array_el`, `put_array_el`, `delete_prop`, `define_field` |
| Calls & Objects | `call`, `call_method`, `call_ctor`, `new_object`, `new_array`, `new_closure`, `get_var`, `put_var`, `get_var_ref`, `put_var_ref` |
| Control & Errors | `poll_interrupt`, `check_stack`, `throw`, `throw_ref_err`, `catch_exception`, `for_in_start`, `for_in_next` |

---

## 4. Safety Invariants: Refcount, GC, Exceptions, Interruption, Snapshots

### 4.1 Refcount & Cycle Collector Safety (No Shadow Stack Required)

QuickJS-NG's primary memory management is reference counting; its cycle collector (`JS_RunGC`) scans `JSRuntime.gc_obj_list` using heap refcounts and **does not scan the C stack**. Consequently, storing `JSValue`s in Wasm `i64` locals (hardware registers) is 100% GC-safe as long as the compiled Wasm strictly obeys QuickJS ownership rules:

- Every local variable slot (`var[0..var_count)`), argument slot (`arg[0..arg_count)`), and live operand-stack slot holds an **owned** `JSValue` (initialized to `JS_UNDEFINED`).
- Copying a slot to the stack calls `qjs_rt_dup_value` only if `i64.lt_s(v, 0)`.
- Overwriting a local slot frees its previous value (`if (i64.lt_s(old, 0)) call qjs_rt_free_value`).
- Consuming operations (`qjs_rt_add`, `qjs_rt_put_field_ic`, etc.) either borrow or take ownership according to a fixed per-helper convention checked statically by a **`verifyRefcount` compiler pass** before Wasm emission.

### 4.2 Exception Unwinding

- Any fallible helper returns `JS_EXCEPTION` (`0x00000006_00000000`).
- Inside a `try` block, `JS_EXCEPTION` branches to the catch block after freeing operand-stack temporaries above the catch stack depth.
- Outside a `try` block, `JS_EXCEPTION` branches to the function's `unwind` epilogue, which frees every live refcounted local/arg/stack slot (`if (i64.lt_s(v, 0)) call qjs_rt_free_value`) and returns `JS_EXCEPTION` to `JS_CallInternal`.

### 4.3 Interruption and Stack Limits

- **Default interruption (zero compute overhead)**: loop backedges decrement `*ctx->interrupt_counter` directly in shared linear memory (`i32.load` / `i32.sub 1` / `i32.store`) and call `qjs_rt_poll_interrupt(ctx)` only when `<= 0`.
- **Strict interruption (`Config.StrictInterruption`)**: compiled modules share `rt.engine` (with epoch interruption enabled) and `rt.store`, so Wasmtime epoch ticks stop compiled loops and C built-ins uniformly.
- **Stack safety**: function prologue checks `qjs_rt_check_stack(ctx)` so deep recursion throws a catchable JS `RangeError` rather than trapping the native Wasm stack.

### 4.4 `Snapshot` and `Restore` Compatibility

- Linear memory snapshots must never contain dangling `__indirect_function_table` indices.
- `QJS_PrepareSnapshot` zeroes `aot_slot` and frees `aot_ic` (or rejects snapshotting when active Tier 1/2 bindings exist, matching existing Go-function snapshot rules). Restored runtimes re-bind compiled modules into their own table in microseconds.

---

## 5. Inline Cache (IC) Design and ABA Prevention

Each `get_field` / `put_field` / `get_field2` bytecode site in a compiled function owns one 16-byte IC slot in `b->aot_ic` (allocated in `qjs.wasm` linear memory):

```c
typedef struct QJSAOTPropIC {
    uint32_t shape_id;    // monotonic JSShape.shape_id (0 = uninitialized, 0xFFFFFFFF = megamorphic)
    uint32_t slot_offset; // byte offset into obj->prop (prop_idx * sizeof(JSProperty))
    uint32_t proto_epoch; // JSRuntime.proto_epoch at cache fill (for prototype lookups)
    uint32_t holder_ptr;  // 0 for own data property; JSObject* of prototype holder for method lookup
} QJSAOTPropIC;
```

### Fast-Path Inlining in Wasm

- **Own data property read (`obj.x`)**:
  ```wat
  ;; Verify obj is JS_TAG_OBJECT, load shape_id, compare with ic.shape_id
  ;; On hit: load val = *(obj->prop + ic.slot_offset); if val < 0 dup_value(val);
  ;; On miss: call qjs_rt_get_field_ic(ctx, obj, atom, ic_ptr)
  ```
- **Prototype method lookup (`this.run()`)**:
  - Checks `obj->shape->shape_id == ic.shape_id && rt->proto_epoch == ic.proto_epoch`, then loads directly from `ic.holder_ptr->prop + ic.slot_offset` (2–3 memory loads, zero hash probes).
- **Own writable data property write (`obj.x = v`)**:
  - Checks `obj->shape->shape_id == ic.shape_id && ic.holder_ptr == 0` (slow path only populates IC for writable, non-accessor `JS_PROP_NORMAL` own slots), frees old slot value if `< 0`, stores `v`.
- **ABA & GC Safety**:
  - Comparing monotonic `shape_id` instead of `JSShape*` pointers prevents ABA bugs if a freed `JSShape` address is later reused for a different shape.
  - If `shape_id` approaches `2^32 - 2`, the runtime invalidates all IC arrays (or disables IC fills).
  - For prototype hits, `holder_ptr` is only dereferenced when `rt->proto_epoch == ic.proto_epoch` AND `obj->shape->shape_id == ic.shape_id` (which guarantees `obj`'s prototype chain still holds a live reference to `holder_ptr`).

---

## 6. Phased Implementation Roadmap

### Phase 0 — Shared Memory & `call_indirect` PoC
- **Files**: `internal/qjswasm/qjswasm.cmake`, `internal/qjswasm/patches/quickjs.patch`, `internal/qjswasm/aot_rt.c`, `runtime_wasmtime.go`, `exports.go`
- **Deliverables**:
  - Export `__indirect_function_table` (growable) and `memory` from `qjs.wasm`.
  - Add `JSFunctionBytecode.{aot_slot, aot_ic}` and the 3-line `JS_CallInternal` dispatch hook.
  - Implement `QJS_GetABIOffsets`, `QJS_BindAOTSlot`, and initial `qjs_rt_*` exports.
  - Wire `Linker.DefineInstance(r.store, "qjs", r.instance)` and table growth in Go.
- **Exit Criteria**:
  - Hand-emitted Wasm function called 1M times from JS via `call_indirect` measures **< 5 ns/call** overhead.
  - `make verify-wasm` reproduces `internal/qjswasm/qjs.wasm` and `aot/internal/libm/libm.wasm` byte-for-byte.
  - All existing `qngg`, `aot`, `tests/afero` tests pass under `-race` and `CGO_ENABLED=0`.

### Phase 1 — General-Purpose Baseline Compiler (`aot/internal/baseline`)
- **Files**: `aot/internal/baseline/{compile.go,emit.go,ops.go,refcount.go,verify.go}`
- **Deliverables**:
  - Reuse `aot/internal/qjsbc` decoder and `wasmgen` low-level encoder.
  - Lower all normal JS bytecode instructions to Wasm `i64` locals + `qjs_rt_*` calls, with inline `int32` / `float64` arithmetic & comparison fast paths and full `try`/`catch`/exception unwinding.
  - Static `verifyRefcount` pass ensuring balanced ownership on every control-flow and unwind path.
- **Exit Criteria**:
  - 100% pass on QuickJS-NG `test_language.js`, `test_builtin.js`, `test_closure.js`, `tests/testdata`, and Octane 2.0 core 8 with zero refcount leaks under `JS_RunGC` stress.
  - **Expected Octane 2.0 gain**: **2× – 3.5×** faster than QuickJS-NG (~6× – 12× faster than `goja`).

### Phase 2 — Inline `fast_array` and TypedArray Access
- **Files**: `aot/internal/baseline/array.go`, `internal/qjswasm/aot_rt.c`
- **Deliverables**:
  - Inline Wasm fast paths for `op_get_array_el` / `op_put_array_el` on dense `JS_CLASS_ARRAY` (`fast_array == 1`) and TypedArrays (`Int8`..`Float64`), falling back to `qjs_rt_get_array_el` / `put_array_el` on OOB, sparse arrays, non-int indices, or frozen objects.
- **Exit Criteria**:
  - Pass hole/sparse/frozen/prototype-setter/detached-buffer edge-case tests.
  - **Expected gain**: Octane `NavierStokes` and `Crypto` **4× – 8×** faster than QuickJS-NG.

### Phase 3 — `JSShape` Inline Cache (Monomorphic + 2-Way Polymorphic)
- **Files**: `internal/qjswasm/patches/quickjs.patch` (`shape_id`, `proto_epoch`), `internal/qjswasm/aot_rt.c` (`*_ic`), `aot/internal/baseline/ic.go`
- **Deliverables**:
  - Per-site `QJSAOTPropIC` allocation and inline Wasm guards for `get_field`, `put_field`, `get_field2` (prototype method cache), plus 2-way polymorphic inline slots before megamorphic fallback.
- **Exit Criteria**:
  - Pass prototype mutation, `Object.defineProperty` (accessor/non-writable), `delete`, `Proxy`, and massive shape-churn + GC stress tests.
  - **Expected Octane 2.0 gain**: `Richards`, `DeltaBlue`, `RayTrace`, `Splay` **5× – 15×** faster than QuickJS-NG (Octane 8-suite geomean **5× – 10×** over QuickJS, **15× – 30×** over `goja`).

### Phase 4 — Automatic Tier-Up & Tier 2 Integration
- **Files**: `aot/tiered.go`, `aot/bind.go`, `internal/qjswasm/aot_rt.c`
- **Deliverables**:
  - Optional automatic hot-function tier-up via `JSFunctionBytecode.call_count` (compile script/function groups on demand without penalizing cold one-shot `Eval`).
  - Optional shared-memory bridge for existing Tier 2 unboxed numeric `aot` functions: tiny Wasm guard checks NaN-box tags in-place and calls Tier 2 directly, eliminating the ~520 ns JS↔Go guard overhead and copying of `Float64Array` buffers.

### Phase 5 — Native-Code Caching & Differential Fuzzing
- **Files**: `aot/cache.go` (`internal/wasmcache`), `aot/fuzz_baseline_test.go`
- **Deliverables**:
  - Cache compiled baseline Wasm modules through `internal/wasmcache` with a key incorporating the `QJS_GetABIOffsets()` layout hash and `qjs_rt` import manifest.
  - Differential fuzzer comparing QuickJS interpreter vs. Baseline + IC on generated dynamic JS (objects, prototypes, arrays, closures, `try`/`catch`, `delete`, `defineProperty`) with `JS_RunGC()` and refcount assertions after every run.

---

## 7. Key Risks and Mitigations

| Risk | Mitigation |
| --- | --- |
| **Upstream QuickJS-NG patch drift** | Keep `quickjs.patch` to ~15 lines (struct fields + 3-line hook); isolate all runtime helpers in `internal/qjswasm/aot_rt.c`; derive all struct offsets dynamically via `QJS_GetABIOffsets()`. |
| **Cranelift compile latency on many small functions** | Compile at script/module granularity into one Wasm module (not one module per function) and reuse serialized native code via `internal/wasmcache`. |
| **Unbounded `__indirect_function_table` growth** | Enforce a configurable per-runtime table slot cap (e.g., 16,384 slots) so dynamic `eval` loops fall back to the interpreter cleanly once capped. |
| **Refcount leaks or IC ABA corruption** | Static `verifyRefcount` pass + monotonic `shape_id` / `proto_epoch` checks + differential fuzzing with forced `JS_RunGC()` and leak assertions. |
| **Native stack exhaustion on deep JS recursion** | Keep `qjs_rt_check_stack` on function entry and measure native-to-JS stack multiplier on amd64/arm64 (updating `defaultMaxStackSize` if baseline frames use more native stack than `JS_CallInternal`). |
