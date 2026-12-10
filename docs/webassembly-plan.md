# QNGG WebAssembly JS API Design (`github.com/ironpark/qngg/webassembly`)

> Status: Reviewed (`carbon` design review incorporated)
> Target: Standard browser/Node-compatible `globalThis.WebAssembly` API for QNGG runtimes, backed natively by QNGG's embedded `wasmtime-pure-go@v0.51.0` (Cranelift JIT) with `CGO_ENABLED=0`.

---

## 1. Goals & Non-Goals

### Goals
1. **Standard `globalThis.WebAssembly` JS API**: Let scripts running inside QNGG load, validate, compile, instantiate, and call `.wasm` binaries using the same API as browsers and Node.js:
   - `WebAssembly.validate(bytes)`
   - `WebAssembly.Module` (`exports`, `imports`, `customSections`)
   - `WebAssembly.Instance` (`exports`)
   - `WebAssembly.Memory` (`buffer`, `grow`)
   - `WebAssembly.Table` (`length`, `get`, `set`, `grow`)
   - `WebAssembly.Global` (`value`, `valueOf`)
   - `WebAssembly.compile(bytes)` and `WebAssembly.instantiate(bytesOrModule, importObject?)`
   - `WebAssembly.CompileError`, `WebAssembly.LinkError`, `WebAssembly.RuntimeError`
2. **Zero New Native Dependencies & `CGO_ENABLED=0`**: Reuse QNGG's existing `github.com/ironpark/wasmtime-pure-go` (Wasmtime v51) and Cranelift JIT directly.
3. **Zero Core Overhead When Unused**: Ship as an opt-in subpackage `github.com/ironpark/qngg/webassembly` installed via `qngg.WithExtension` (`webassembly.WithWebAssembly(...)`), matching `aot.WithAOT()` and `registry.WithRegistry(reg)`. Automatically inherits `qngg.WithCache` in Phase 1 via `internal/aotbridge.CacheProvider`.
4. **Strict QNGG Sandbox Invariants**:
   - Hard limits on guest Wasm memory, table size, instance count, module byte size, and compiled module count via `wasmtime.Store.Limiter` and `Env` caps.
   - Reliable `context.Context` cancellation/timeout interruption even inside infinite loops in guest Wasm (`(loop (br 0))`), **uncatchable by JS `try {} catch {}` under both `InterruptDefault` and `InterruptStrict`**.
   - No WASI / host FS / network / env access unless explicitly opted in (Phase 2).
   - Zero long-lived `*qngg.Value`s in Go, zero Go↔JS GC cycles, zero leaks under `qngg.WithLeakCheck()`, deterministic cleanup on `rt.Close()` and automatic re-attach on `rt.Restore()` / `Pool` reset.
5. **Minimal Core Surface**: Zero C / `qjs.wasm` changes for Phase 1; optionally one 1-line hardening fix in `runtime.go:864` (`checkInterrupted` under `InterruptStrict`).

### Non-Goals (Phase 1)
- `WebAssembly.compileStreaming` / `WebAssembly.instantiateStreaming` (QNGG has no built-in `fetch`/`Response`; deferred to Phase 2).
- `SharedArrayBuffer` / Wasm threads (`Memory({ shared: true })` rejected with `TypeError` in Phase 1).
- `Runtime.Snapshot()` serialization of live `WebAssembly.Module`/`Instance`/`Memory` handles (matches QNGG's existing pure-JS-heap snapshot boundary).
- Zero-copy shared linear memory between QuickJS and guest Wasm (impossible across distinct Wasmtime `Memory` instances; see Section 5 for the lazy-sync protocol).
- WASI Preview 1/2 host bindings for guest Wasm (deferred to Phase 2 as opt-in).
- Wasm GC / Exception Handling / Component Model JS proposals.

---

## 2. Public Go API

Package path: `github.com/ironpark/qngg/webassembly`

```go
package webassembly

// WithWebAssembly returns a qngg.Option that installs globalThis.WebAssembly
// on the runtime, inherits qngg.WithCache if configured, cleans up its
// Wasmtime Store on Close(), and re-attaches cleanly after Restore() / Pool resets.
func WithWebAssembly(opts ...Option) qngg.Option

// Enable imperatively installs globalThis.WebAssembly on an existing runtime.
// The returned Env must be closed before rt.Close() (or use WithWebAssembly).
func Enable(rt *qngg.Runtime, opts ...Option) (*Env, error)

type Env struct { ... }
func (e *Env) Close() error
func (e *Env) Stats() Stats // compiled modules, live instances, memory bytes, syncs
```

### Configuration Options

```go
type Option func(*config)

func WithMaxMemory(bytes int64) Option          // default: 16 MiB (total Wasmtime linear memory per Runtime)
func WithMaxModuleBytes(bytes int) Option       // default: 4 MiB (max raw .wasm input size)
func WithMaxCompiledModules(n int) Option       // default: 64 (max live compiled modules per Env)
func WithMaxInstances(n int64) Option           // default: 64
func WithMaxTables(n int64) Option              // default: 16
func WithMaxTableElements(n int64) Option       // default: 10_000
func WithMaxMemories(n int64) Option            // default: 16
func WithCache(c qngg.Cache) Option             // optional override; inherits qngg.WithCache by default
```

> **Dual Memory Accounting Note**: Whenever JS accesses `memory.buffer`, QuickJS allocates a shadow `ArrayBuffer` of equal size inside the QuickJS heap. Callers configuring `qngg.WithMemoryLimit(...)` alongside `webassembly.WithMaxMemory(...)` should budget `qngg.WithMemoryLimit >= webassembly.WithMaxMemory + JS headroom`.

### Declarative Usage Example

```go
rt, err := qngg.New(
    qngg.WithMemoryLimit(48<<20),
    qngg.WithCache(qngg.NewMemoryCache()),
    webassembly.WithWebAssembly(
        webassembly.WithMaxMemory(16<<20),
    ),
)
defer rt.Close()

sum, err := rt.EvalAs[int32](ctx, `
    const mod = new WebAssembly.Module(wasmBytes);
    const inst = new WebAssembly.Instance(mod, { env: { bias: 10 } });
    inst.exports.add(2, 3);
`)
```

---

## 3. Architecture & Runtime Isolation

### 3.1 Dedicated Shared `wasmtime.Engine` for Guest Wasm

QNGG's QuickJS `qjs.wasm` engines (`wasm.go:126`) configure `SetMemoryMayMove(false)` and only enable `SetEpochInterruption(true)` under `InterruptStrict`. Guest Wasm has different requirements:

- Guest Wasm modules routinely grow linear memory (`memory.grow`), so `SetMemoryMayMove(true)` (Wasmtime default) is kept.
- Guest Wasm **must always be interruptible** by `context.Context` regardless of whether the outer QuickJS runtime uses `InterruptDefault` or `InterruptStrict`.
- Single-threaded compilation (`SetParallelCompilation(false)`) prevents untrusted guest modules from saturating host Rayon thread pools during `wasmtime.NewModule` (which cannot be epoch-interrupted).

Therefore, `webassembly` maintains a single process-wide lazy `sync.OnceValue` `*wasmtime.Engine`:

```go
cfg := wasmtime.NewConfig()
cfg.SetEpochInterruption(true)
cfg.SetParallelCompilation(false)
cfg.SetMaxWasmStack(min(hoststack.ThreadStackSize()/2, 2<<20))
cfg.SetWasmBulkMemory(true)
cfg.SetWasmMultiValue(true)
cfg.SetWasmReferenceTypes(true)
cfg.SetWasmSIMD(true)
cfg.SetWasmTailCall(true)
cfg.SetWasmThreads(false)
```

### 3.2 Per-Runtime Isolated `*wasmtime.Store`, `Store.Limiter`, and `Caller` Stack

Each `Env` attached to a `*qngg.Runtime` creates its own `*wasmtime.Store`:

1. **Isolation**: Instances, memories, tables, globals, and exported functions created by one `Env` cannot be passed into another `Env` (`handle.env == env` checked on every import/method call, preventing cross-`Store` Wasmtime panics).
2. **Resource Caps**: Immediately upon creation, apply:
   ```go
   store.Limiter(cfg.maxMemory, cfg.maxTableElements, cfg.maxInstances, cfg.maxTables, cfg.maxMemories)
   ```
   When guest Wasm exceeds `maxMemory` during instantiation or `memory.grow`, Wasmtime refuses allocation cleanly instead of OOM-killing the Go process.
3. **Re-entrant `Storelike` (`Caller`) Stack**:
   - `Env` maintains `storeStack []wasmtime.Storelike` (with base element `env.store`).
   - Inside every Wasmtime host import callback (`func(caller *wasmtime.Caller, ...)`), `Env` pushes `caller` onto `storeStack` and pops on `defer`.
   - Every Wasmtime call (`Func.Call`, `Func.CallUnchecked`, `Memory.UnsafeData/Grow`, `Table.Get/Set/Grow`, `Global.Get/Set`, `NewInstance`) uses `env.activeStore()` (`storeStack[len(storeStack)-1]`), matching QNGG's `aot_bridge.go:78-88` pattern for safe re-entrancy.
4. **Deterministic Teardown**: `Env.Close()` (invoked automatically by `qngg.WithExtension` on `rt.Close()` and before `rt.Restore()`) marks `env.closed = true`, closes all live `*wasmtime.Module`s tracked via `weak.Pointer[wasmtime.Module]`, and calls `store.Close()`.

### 3.3 Interruption & Uncatchable Cancellation Plumbing

1. **Single Permanent `SetEpochDeadlineCallback` Registration**:
   - `store.SetEpochDeadlineCallback` is registered **exactly once** at `Store` creation (never swapped per call — avoids Rust `Box` FFI reallocs and eliminates nil-callback panics on nested re-entrancy):
     ```go
     store.SetEpochDeadlineCallback(func() (uint64, error) {
         if env.activeCtx != nil {
             if err := env.activeCtx.Err(); err != nil {
                 env.interrupted = true
                 return 0, err
             }
         }
         // Spurious wake-up from another concurrent Runtime incrementing guestEngine's epoch:
         return 1, nil
     })
     ```
2. **Depth-Counted Arm/Disarm**:
   - Honor `InterruptDisabled` by querying `host.Loader().DisableInterruption()` via `internal/aotbridge.HostFor(rt)`.
   - When interruption is enabled and `env.guestCallDepth == 0` entering a guest Wasm call (`NewInstance` or exported func call):
     1. Check `if err := ctx.Err(); err != nil` immediately before entering Wasm.
     2. Set `env.activeCtx = ctx`, `env.interrupted = false`, `env.activeStore().SetEpochDeadline(1)`, and `stop := context.AfterFunc(ctx, guestEngine.IncrementEpoch)`.
     3. Increment `env.guestCallDepth++`; on `defer`: decrement `guestCallDepth`, and when back to `0`, call `stop()` and clear `env.activeCtx = nil`.
3. **Uncatchable Cancellation Under Both `InterruptDefault` and `InterruptStrict`**:
   - Under `InterruptDefault`, returning from a Go callback triggers `r.checkInterrupted()` (`objects.go:128` → `runtime.go:859-871`), which traps `qjs.wasm` immediately so `try { inst.exports.spin(); } catch (e) {}` cannot swallow cancellation.
   - Under `InterruptStrict`, `runtime.go:864` skips `ctx.Err()` (`!r.config.strictInterruption()`) and relies on `r.engine.IncrementEpoch` racing with `guestEngine.IncrementEpoch`. To eliminate that race completely:
     - When `env.interrupted || ctx.Err() != nil` is detected on guest Wasm return, immediately call `host.Engine().IncrementEpoch()` (via `aotbridge.HostFor(rt)`) so `qjs.wasm` traps on its very next instruction, **and** update `runtime.go:864` to check `ctx.Err()` under `InterruptStrict` as well!
4. **Strict Error Priority on `NewInstance` / `Func.Call`**:
   - Note that `epochDeadlineCallback` returning an error surfaces from Wasmtime as `*wasmtime.Error` (not `*wasmtime.Trap`).
   - Always classify errors in this exact order:
     1. `env.interrupted || (ctx != nil && ctx.Err() != nil)` → trigger uncatchable interruption (`qngg.ErrInterrupted`).
     2. `*wasmtime.Trap`: if message carries stashed JS exception tag `"__qngg_js_ex:<exID>"` → re-throw original JS value; else → `WebAssembly.RuntimeError`.
     3. `*wasmtime.Error` on `NewInstance` → `WebAssembly.LinkError` (or `RangeError` if limiter exceeded memory/table); on `Func.Call` → `WebAssembly.RuntimeError`.

---

## 4. Object Model, GC & `WithLeakCheck()` Safety

### 4.1 Zero Long-Lived `*qngg.Value`s in Go (No Cross-Heap Cycles, No `Scope` Hazards)

To prevent uncollectable Go↔JS reference cycles (e.g., a JS import closure capturing its own `WebAssembly.Instance`), avoid premature freeing inside `rt.WithScope(...)`, and guarantee zero leaks under `qngg.WithLeakCheck()` even if an imperative `Enable(rt)` caller forgets `env.Close()`:

- **Go `Env` holds ZERO long-lived `*qngg.Value`s (`0` total).**
- **Bootstrap Execution**: `bootstrap.js` is compiled once per process via `qngg.Compile` into an immutable `*qngg.Program` and executed via `rt.Run` (bypassing user `qngg.WithTransform` hooks and minimizing `Restore()`/`Pool` cost). The bootstrap IIFE receives a private temporary bridge object (never attached to `globalThis`), installs `globalThis.WebAssembly`, and discards the temporary object.
- **Borrowed Per-Call Bridge Frame**: Whenever JS invokes a Go bridge entry that may execute guest Wasm (`instantiate`, `callExport` or `callExportDirect`), JS passes its internal `hostHook` function (memory sync in modes 0/1, import dispatch in mode 2) as an ordinary argument on that call. Go stores that borrowed `*qngg.Value` only in a stack-scoped `activeCallFrame` for the duration of the Go callback (popped on `defer`), requiring zero `.Free()` calls and zero long-lived roots! Go invokes the memory sync modes only while a `Memory.buffer` may be exposed (`memReadAll` sets the flag; the hook reports when none remain), so calls without exposed memory make no Go→JS round trip.
- **Direct `ProxyValue` Ownership**: Each JS wrapper (`Module`, `Instance`, `Memory`, `Table`, `Global`, exported `Func`) holds an unforgeable `qngg.NewProxyValue(handlePtr)` in a private JS field/WeakMap. Go `Env` does **not** keep strong maps of handles for the cold paths; when QuickJS GCs a wrapper, `jsReleaseProxy` drops the Go reference naturally. The exceptions are the hot bridges (`callExport`, `callExportDirect`, memory sync), which take the numeric entity ID and resolve it through per-`Env` `funcHandles` / `memHandles` slices: like the entity ID maps, these hold only plain Go structs (no `*qngg.Value`) for entities the `Store` keeps alive anyway, and are dropped by `Env.Close()`. Only `*wasmtime.Module` handles are tracked via `[]weak.Pointer[wasmtime.Module]` so `Env.Close()` can release them deterministically.
- **Same-Entity Identity Caching**: Because `wasmtime.Func`, `wasmtime.Memory`, `wasmtime.Table`, and `wasmtime.Global` are comparable Go structs (`ffi.go:138-165`), `Env` maps each Wasmtime handle to a monotonic `uint32` entity ID, and JS keeps a `Map<entityID, WeakRef<JSWrapper>>` so:
  - `inst.exports.mem === importedMem` is `true`,
  - `inst.exports.f1 === inst.exports.f2` (aliased exports) and `table.get(i) === inst.exports.f1` are `true`,
  - unused wrappers remain garbage-collectible via `WeakRef`!

### 4.2 `externref` Lifecycle (Preventing `gExternrefMap` & JS Table Leaks)

In `wasmtime-pure-go@v0.51.0` (`val_feat_gc.go:89-99`), `ValExternref(val)` inserts `val` into a process-global `gExternrefMap` until Wasmtime GC finalizes it, and `Func.Call` does not eagerly unroot parameter values. To prevent unbounded leaks of both `gExternrefMap` and JS `externMap`:

1. **JS-side `externMap`**: Stores `Map<uint32, any>` mapping slot IDs to JS values (`undefined` gets a real slot so `undefined !== null`, whereas `null` maps directly to `ValExternref(nil)`).
2. **`*externToken` + `runtime.AddCleanup`**: Go passes `wasmtime.ValExternref(&externToken{slotID})` instead of a bare `uint32`, attaching `runtime.AddCleanup(tok, enqueueFreedSlot, envAndID)`. When Wasmtime GCs the externref and releases `tok`, Go enqueues `slotID` into `env.freedExternSlots` (mutex-protected).
3. **Drain + Periodic `store.GC()`**: At bridge entry points, JS drains `freedExternSlots` and calls `externMap.delete(id)`. Whenever `env.externAllocCount` crosses a threshold (e.g., every 256 allocations), `Env` calls `env.store.GC()` at a safe top-level boundary (`guestCallDepth == 0`) so Wasmtime reclaims dead externrefs promptly.

---

## 5. `WebAssembly.Memory.buffer` Synchronization Protocol

Because QuickJS's heap lives inside `qjs.wasm`'s linear memory and guest Wasm lives in Wasmtime's separate linear memory, `Memory.prototype.buffer` maintains a shadow JS `ArrayBuffer` (`#buf`) paired with an internal `Uint8Array` view (`#view = new Uint8Array(#buf)`).

### 5.1 `Env`-Wide `WeakRef`-Backed `exposedMemories` (Handling `call_indirect` & Direct Links)

Tracking memories only per `Instance` fails when Instance A invokes Instance B via a shared `WebAssembly.Table` (`call_indirect`) or via direct Wasm→Wasm `*wasmtime.Func` import linking (where Instance A does not import/export Instance B's memory `M2`).

Because QuickJS-NG natively supports `WeakRef` (`quickjs.c:2958, 63471`):

- Each `Env`'s JS bootstrap maintains `exposedBuffers = new Map()` (memory entity ID → `{ WeakRef<ArrayBuffer>, WeakRef<view>, byteLen }`) **only for memories whose `.buffer` getter has actually been accessed**. Entries track the shadow buffer itself, not the `Memory` wrapper: syncing continues as long as JS can reach the buffer (or any view over it), even after the `Memory` object and the instance exports are collected. The `Memory` wrapper keeps `#buf` and `#view` alive strongly; the registry holds neither strongly (syncs reuse the wrapper's `#view` while it lives, else create a fresh `Uint8Array`), so an entry is pruned once both are unreachable. A wrapper re-created for the same memory adopts a still-live exposed buffer.
- **Zero-cost fast path**: Unexposed memories are never in `exposedMemories` → `0` bytes copied across calls.
- **Full consistency**: Every JS↔Wasm boundary syncs every live entry in `exposedMemories` (pruning dereferenced `undefined` entries on the fly), guaranteeing sequential consistency across `call_indirect`, direct Wasm→Wasm imports, multi-memory modules, and arbitrary re-entrancy!

### 5.2 Sync Matrix Across All Boundaries

For every live `M` in `exposedMemories` (`#buf !== null`):

| Boundary | Direction | Action |
| --- | --- | --- |
| **1. JS calls Wasm export / `NewInstance` (entry, AFTER arg coercion!)** | JS → Wasm | If `#buf` is not detached (`!#buf.detached`), copy `#view` into `mem.UnsafeData(store)` via `view.ReadTypedArrayBytes(dst)`. |
| **2. Wasm calls JS import (entry)** | Wasm → JS | Check `curLen := len(mem.UnsafeData(caller))`. If `curLen != bufByteLen` (Wasm grew memory internally!), lazily detach old `#buf` (`#buf.transfer(0)`) and reset `#buf = null, #view = null` (removing from `exposedMemories` until `.buffer` is accessed again!); else copy `UnsafeData` into `#view` via `view.WriteTypedArrayBytes(src)`. |
| **3. JS import returns to Wasm (normal OR throw)** | JS → Wasm | For every live `M` in `exposedMemories` (including any newly accessed `.buffer` during the import!), if `!#buf.detached`, copy `#view` into `mem.UnsafeData(caller)`. |
| **4. Wasm export / `NewInstance` returns to JS (normal OR trap — in `defer`)** | Wasm → JS | Check `curLen != bufByteLen` (lazily detach + reset if grown), else `view.WriteTypedArrayBytes(mem.UnsafeData(store))`. **Runs in `defer` so partial writes before a trap remain visible to JS.** |
| **5. `memory.grow(delta)` from JS** | JS → Wasm → Detach | 1) Validate `[EnforceRange] unsigned long` `delta`; 2) if `#buf != null && !#buf.detached`, sync JS → Wasm first; 3) `oldPages, err := mem.Grow(store, delta)` (on error → `RangeError`); 4) if `#buf != null`, detach via `#buf.transfer(0)` and clear `#buf = null, #view = null` (remove from `exposedMemories`); 5) return `oldPages`. |

> **Known Minor Spec Divergence**: QuickJS-NG does not expose `[[ArrayBufferDetachKey]]` to JS, so user code explicitly calling `memory.buffer.transfer()` will detach the shadow buffer instead of throwing `TypeError`. Sync skips detached views cleanly and recreates `#buf` on the next `.buffer` read.

---

## 6. WebAssembly JS API Spec Mapping

### 6.1 `BufferSource` Brand Check & Validation

At `bootstrap.js` init, capture pristine intrinsic references before user code runs:
- `ArrayBufferIsView = ArrayBuffer.isView`
- `abByteLength = Object.getOwnPropertyDescriptor(ArrayBuffer.prototype, "byteLength").get`
- `abDetached = Object.getOwnPropertyDescriptor(ArrayBuffer.prototype, "detached")?.get`
- `dvBuffer/dvByteOffset/dvByteLength = DataView.prototype` getters
- `taBuffer/taByteOffset/taByteLength = Object.getPrototypeOf(Uint8Array.prototype)` getters

On every `BufferSource` input (`validate`, `new Module`, `compile`, `instantiate`):
1. Reject non-objects / `null` / plain objects `{ buffer, byteOffset, byteLength }` with `TypeError` (prevents `jsTypedArrayToGo` spoofing and malicious `DataView` property getters).
2. Brand-check as either `ArrayBuffer` (via `abByteLength.call(x)`) or `ArrayBufferView` (`ArrayBufferIsView(x)`).
3. If detached (`abDetached`), throw **`TypeError`** (matching WebIDL / WPT and QuickJS `JS_GetArrayBuffer`).
4. Normalize `DataView` via `new Uint8Array(dvBuffer.call(x), dvByteOffset.call(x), dvByteLength.call(x))` and read bytes via Go's safe internal-slot `ReadTypedArrayBytes` (or `v.Bytes()` on brand-checked `ArrayBuffer`).
5. Enforce `len(bytes) <= cfg.maxModuleBytes` (else throw `WebAssembly.CompileError`).

### 6.2 `WebAssembly.Module`, Cache & Custom Sections

- `new WebAssembly.Module(bytes)`:
  - Enforce `cfg.maxModuleBytes` and `cfg.maxCompiledModules` (counting live modules via `weak.Pointer` sweep).
  - Resolve cache: explicit `webassembly.WithCache(c)` if set, else inherit `qngg.WithCache` via `aotbridge.HostFor(rt).(aotbridge.CacheProvider)`.
  - Cache key: `sha256("qngg-webassembly-cache-v1\x00" + wasmtime.Version + engineFlags + bytes)`. Deserialize with `wasmtime.NewModuleDeserialize(guestEngine, cached)`; on miss, compile with `wasmtime.NewModule(guestEngine, bytes)` and store `mod.Serialize()` (falls back cleanly on serialize/deserialize error).
  - Compilation error → `WebAssembly.CompileError`.
- `WebAssembly.validate(bytes)`:
  - Non-`BufferSource` / detached → `TypeError`.
  - `len(bytes) > cfg.maxModuleBytes` → `false`.
  - Returns `wasmtime.ModuleValidate(guestEngine, bytes) == nil` (never throws `CompileError`).
- `WebAssembly.Module.exports(mod)` / `WebAssembly.Module.imports(mod)`:
  - Iterates `mod.Exports()` / `mod.Imports()`, mapping `ExternType` to `"function" | "table" | "memory" | "global"` (reject non-`Module` with `TypeError`).
- `WebAssembly.Module.customSections(mod, sectionName)`:
  - If `arguments.length < 2` → `TypeError`; coerce `sectionName = String(sectionName)`.
  - At `new Module(bytes)` time, scan Wasm section ID `0` (pure Go, ~50 LOC), copying **only** each custom section's name and payload slice (never retaining the raw `.wasm` buffer!) with a section-count cap (`maxCustomSections = 1024`) to prevent memory amplification DoS.
  - Returns a fresh `ArrayBuffer` copy for each matching section in order.

### 6.3 `WebAssembly.Instance`, `importObject` & Exported Functions

- `new WebAssembly.Instance(mod, importObject?)`:
  - `mod` must be `WebAssembly.Module` (same `Env`), else `TypeError`.
  - If `importObject !== undefined && (importObject === null || (typeof importObject !== "object" && typeof importObject !== "function"))` → **`TypeError`** (even when `mod.Imports()` is empty, per spec!).
  - If `len(mod.Imports()) > 0 && importObject === undefined` → `TypeError`.
  - Iterate `imp` in `mod.Imports()` in exact declaration order (do **not** cache `importObject[imp.Module()]` across entries so getter side effects match spec order):
    1. `m = importObject[imp.Module()]` (must be object/function, non-null → else `TypeError`).
    2. `v = m[imp.Name()]`.
    3. Match `imp.Type()`:
       - **Func**: `typeof v === "function"` (else `LinkError`).
         - Fast path: if `v` is an exported Wasm function from the **same `Env`**, pass its `*wasmtime.Func` directly!
         - **`v128` safety**: If `funcType` contains any `v128` parameter or result, do **not** use `wasmtime.NewFunc` (whose `goTrampolineNew` panics on `v128` in `mkVal`). Instead create the import via `Linker.FuncNewUnchecked` + `Linker.Get`, returning a trap mapped to JS `TypeError` if invoked!
         - General path: `wasmtime.NewFunc(activeStore, funcType, trampoline)` pushing `caller` onto `storeStack`, syncing `exposedMemories` Wasm→JS, converting params → JS, calling `v(...jsArgs)`, converting result(s) → Wasm, syncing JS→Wasm, and stashing thrown JS exceptions as `"__qngg_js_ex:<exID>"`.
       - **Memory**: must be `WebAssembly.Memory` from same `Env` (else `LinkError`).
       - **Table**: must be `WebAssembly.Table` from same `Env` (else `LinkError`).
       - **Global**:
         - If `WebAssembly.Global` from same `Env`, pass its `*wasmtime.Global`.
         - If immutable (`!gt.Mutable()`):
           - `i32`/`f32`/`f64`: require `typeof v === "number"` (else **`LinkError`**, NOT `TypeError` — strings like `"1"` must fail with `LinkError`!).
           - `i64`: require `typeof v === "bigint"` (else **`LinkError`**!).
           - `externref`: any JS value allowed (auto-wrap).
           - `funcref` / `v128`: non-`Global` value → **`LinkError`** (unless `funcref` is `null` or same-`Env` exported Wasm func, auto-wrapped per spec).
         - Mutable global with non-`Global` value → `LinkError`.
  - Sync `exposedMemories` JS→Wasm before `wasmtime.NewInstance` (since `start` may read imported memory), run `NewInstance` with epoch armed, and sync Wasm→JS in `defer`!
  - Build `exports = Object.create(null)`:
    - Exported functions: created as **arrow functions** (`(...args) => ...`, so `new inst.exports.f()` throws `TypeError` — no `[[Construct]]`), with `Object.defineProperty(fn, "length", { value: len(params) })` and `Object.defineProperty(fn, "name", { value: String(wasmFuncIndex) })` per spec §4.6! Cached by `wasmtime.Func` entity ID in JS so aliases and `table.get()` preserve `===` identity.
    - Pure-numeric exports (`i32`/`i64`/`f32`/`f64` only) execute via zero-allocation `fn.CallUnchecked(activeStore, rawArgs...)`; reference-typed exports execute via `fn.Call(activeStore, vals...)` (handling arity-dependent return: `0` → `nil`, `1` → unboxed Go val, `2+` → `[]wasmtime.Val`).
    - Exported `Memory` / `Table` / `Global` reuse existing JS wrapper identity if already wrapped (e.g. imported), else create and cache in entity `WeakRef` map.
    - `Object.freeze(exports)`.

### 6.4 Value Conversion, Argument Order, Descriptors & Error Classes

1. **Exported Function Call Order** (strictly per WebAssembly JS API spec):
   1. If signature contains `v128` (param or result) → throw `TypeError` immediately (before evaluating argument `valueOf`!).
   2. Coerce all parameters `0..len(params)-1` via `ToWebAssemblyValue` in order (`valueOf` side effects may mutate/grow `memory.buffer`!).
   3. Sync `exposedMemories` JS → Wasm.
   4. Invoke Wasmtime with epoch armed; sync Wasm → JS in `defer`.
   5. Convert results: `0` → `undefined`, `1` → single JS value, `>=2` → JS `Array`.

2. **Type Conversion Table**:

| Wasm Type | `ToWebAssemblyValue(v)` | `ToJSValue(v)` | Default (omitted arg in `Table`/`Global`) |
| --- | --- | --- | --- |
| `i32` | `v \| 0` (`ToInt32`) | `int32` (Number) | `0` |
| `i64` | `BigInt.asIntN(64, v)` (`ToBigInt64` — accepts BigInt, `"123"`, `true`, `{ valueOf: () => 1n }`; throws `TypeError` on Number) | JS `BigInt` (signed 64-bit) | `0n` |
| `f32` | `Math.fround(Number(v))` (`undefined` → `NaN`) | `float64(v.F32())` | `+0` |
| `f64` | `Number(v)` (`undefined` → `NaN`) | `v.F64()` | `+0` |
| `v128` | `TypeError` | `TypeError` | `TypeError` |
| `funcref` | `null` → `ValFuncref(nil)`; same-`Env` exported Wasm func → `ValFuncref(f)`; **`undefined` or anything else → `TypeError`** | `nil` → `null`; else cached JS arrow wrapper | `null` |
| `externref` | `null` → `ValExternref(nil)`; any other JS value (including `undefined`!) → `externMap` slot + `ValExternref(&externToken{id})` | `nil` → `null`; else `externMap.get(tok.slotID)` | `null` |

> **Important `wasmtime-pure-go` Guardrails**:
> - **Never** call `ValType.String()` / `ValKind.String()` (panics on `v128`); switch on raw `ValKind` enum (`KindI32`, `KindI64`, `KindF32`, `KindF64`, `KindFuncref`, `KindExternref`; default = unsupported/`v128`).
> - Always check `GlobalType.Content().Kind()` **before** calling `Global.Get` so `v128` globals throw `TypeError` instead of panicking in `mkVal`.
> - Always validate `Memory` `initial <= 65536` and `maximum <= 65536` (and `maximum >= initial`) **before** calling `wasmtime.NewMemoryType` (which panics on `> 65536`).

3. **Descriptors & Error Classes**:
   - `Memory({ initial, maximum?, shared? })`: `[EnforceRange] unsigned long` (negative / `NaN` / `>= 2^32` → `TypeError`; `> 65536` or `maximum < initial` → `RangeError`; `shared: true` → `TypeError`).
   - `Table({ element, initial, maximum? }, value?)`: accept both `"anyfunc"` and `"funcref"` plus `"externref"` (else `TypeError`); `[EnforceRange] unsigned long` on `initial`, `maximum`, `grow(delta)`, `get(idx)`, `set(idx)` (`maximum < initial` or OOB → `RangeError`).
   - `Global({ value, mutable? }, value?)`: accept `"i32" | "i64" | "f32" | "f64" | "funcref" | "externref"` (else `TypeError`); setting `.value` on immutable global throws `TypeError`; `valueOf()` returns `.value`.
   - `CompileError`, `LinkError`, `RuntimeError`: callable both with and without `new` (`WebAssembly.CompileError("msg")` and `new WebAssembly.CompileError("msg")`), with `Object.getPrototypeOf(E) === Error` and `new E() instanceof Error === true`.

4. **Async APIs (`compile` & `instantiate`)**:
   - Always return a `Promise` (even on invalid inputs — synchronous validation errors become rejected Promises).
   - Phase 1 settles synchronously inside `Promise` constructor; Phase 2 can optionally offload `wasmtime.NewModule` onto a background goroutine via `rt.NewPromise()`.

---

## 7. File & Package Layout

```text
webassembly/
├── doc.go              # Package docs, dual-memory guidance & sandbox contract
├── options.go          # Config, Option, WithWebAssembly, Enable, Env, Stats
├── engine.go           # Shared interruptible non-parallel guest Engine & cache
├── store.go            # Per-Runtime Store, Limiter, Caller stack, epoch hook
├── handles.go          # ProxyValue handles, entity IDs, externToken + AddCleanup
├── convert.go          # JS <-> wasmtime Val/ValRaw conversion + v128 guards
├── sections.go         # Pure-Go Wasm custom-section & func-index metadata scanner
├── bridge.go           # Go host callbacks + exposedMemories sync + exception bridge
├── bootstrap.js        # //go:embed JS WebAssembly namespace (compiled via qngg.Compile)
└── webassembly_test.go # Spec conformance, memory sync, re-entrancy, limits, cancel, leak-check
```

---

## 8. Phase 2 Roadmap (Future Extensions)

1. **`registry` `.wasm` ESM Integration**: `import { add } from "./math.wasm"` via `registry` `io/fs.FS`.
2. **Background Async `WebAssembly.compile` / `instantiate`**: Offload `wasmtime.NewModule` onto a worker goroutine via `rt.NewPromise()` for parallel `Promise.all` compilation.
3. **Opt-in WASI for Guest Wasm**: `webassembly.WithWASI(...)` exposing sandboxed `wasi_snapshot_preview1` wired to QNGG's `WithFS` / `WithStdout` / `WithStderr`.
4. **Optional Streaming APIs**: `compileStreaming` / `instantiateStreaming` when paired with a host `Response`-like stream adapter.

---

## 9. Verification & Test Plan

1. **Spec Conformance (WPT-aligned)**:
   - `BufferSource`: `ArrayBuffer`, `TypedArray` (subarray `byteOffset`/`byteLength`), `DataView` (including hostile custom getter rejection), plain object `{ buffer }` rejection (`TypeError`), detached buffer (`TypeError`), empty/truncated/invalid bytes (`validate === false`, `new Module` → `CompileError`).
   - `Module`: `exports`, `imports`, `customSections` (duplicate names, UTF-8, `< 2` args `TypeError`, raw bytes not retained).
   - All value types: `i32` wrap, `i64` `ToBigInt64` (`"123"`, `true`, `{ valueOf }`, Number `TypeError`, signed 64-bit boundaries), `f32`/`f64` (`NaN`, `-0`, `±Inf`, default `+0`), `v128` (no host panic on `Global.Get`, `ValType`, or `v128` JS import; `TypeError` on call/access), `funcref` (`null` vs `undefined` `TypeError` vs omitted default `null` vs JS func `TypeError`), `externref` (`null` vs `undefined` round-trip, GC reclamation via `store.GC()` + `AddCleanup`), multi-value returns (`[]`).
   - Exported functions: non-constructible (`new fn()` → `TypeError`), `.name === String(funcIndex)`, `.length === len(params)`, identity `===` across export aliases and `table.get()`, arg `valueOf()` mutating/growing memory before Wasm call.
   - `Memory`: `.buffer` identity, JS↔Wasm sync, `memory.grow` detach, Wasm-internal `memory.grow` lazy detach, partial writes preserved on trap, `> 65536` pages → `RangeError` (no panic), `shared: true` → `TypeError`.
   - `Table` (`"anyfunc"` & `"funcref"` & `"externref"`, `get`/`set`/`grow`, OOB `RangeError`) and `Global` (immutable numeric import strict `typeof` → `LinkError`, `valueOf`, immutable set `TypeError`).
   - `CompileError`/`LinkError`/`RuntimeError` with and without `new`, `Object.getPrototypeOf(E) === Error`.
   - `compile` / `instantiate` Promises (all errors reject, never throw sync).
2. **Cross-Instance Sync, Re-entrancy & Exception Fidelity**:
   - Instance A calling Instance B via shared `WebAssembly.Table` (`call_indirect`) AND direct Wasm→Wasm import link while mutating/growing Instance B's memory `M2`!
   - `JS → Wasm → JS import → Wasm` nested re-entrancy using active `*wasmtime.Caller` stack with memory mutations at every level.
   - Throwing custom JS `Error` or primitive from JS import inside Wasm unwinds and re-throws the exact JS value (`===`).
3. **Sandbox, Interruption & DoS**:
   - Infinite loop `(loop (br 0))` in export AND in Wasm `start` function interrupted by `context.WithTimeout` under BOTH `InterruptDefault` and `InterruptStrict`, uncatchable inside `try { ... } catch (e) {}`, returning `qngg.ErrInterrupted`.
   - Concurrent runtimes: timing out Runtime A does NOT interrupt Runtime B running guest Wasm.
   - `WithMaxMemory`, `WithMaxInstances`, `WithMaxTableElements`, `WithMaxModuleBytes`, `WithMaxCompiledModules`, cross-`Env` handle rejection.
4. **Lifecycle, Cache & Leak Safety**:
   - All tests pass with `qngg.WithLeakCheck()` and `-race`.
   - `rt.WithScope(...)` around `Enable(rt)` does not prematurely free anything; forgetting `env.Close()` before `rt.Close()` still passes `WithLeakCheck()`.
   - Cross-heap cycle stress test (JS import closure capturing `instance` + `memory.buffer`) → zero leaks.
   - Shared `qngg.WithCache` auto-inheritance hit/miss verification.
   - `Pool` / `Restore` reset cleanly tears down old `Store` and re-installs `WebAssembly`.
   - `CGO_ENABLED=0` and Windows cross-build pass.
