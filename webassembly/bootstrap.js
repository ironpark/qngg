(function (bridge) {
  "use strict";

  // Capture pristine intrinsics before any user script can mutate prototypes.
  const ArrayBufferCtor = ArrayBuffer;
  const ArrayBufferIsView = ArrayBuffer.isView;
  const Uint8ArrayCtor = Uint8Array;
  const DataViewProto = DataView.prototype;
  const TypedArrayProto = Object.getPrototypeOf(Uint8Array.prototype);

  const abByteLength = Object.getOwnPropertyDescriptor(ArrayBuffer.prototype, "byteLength").get;
  const abDetachedDesc = Object.getOwnPropertyDescriptor(ArrayBuffer.prototype, "detached");
  const abDetached = abDetachedDesc ? abDetachedDesc.get : null;
  const abTransfer = ArrayBuffer.prototype.transfer;

  const dvBuffer = Object.getOwnPropertyDescriptor(DataViewProto, "buffer").get;
  const dvByteOffset = Object.getOwnPropertyDescriptor(DataViewProto, "byteOffset").get;
  const dvByteLength = Object.getOwnPropertyDescriptor(DataViewProto, "byteLength").get;

  const taBuffer = Object.getOwnPropertyDescriptor(TypedArrayProto, "buffer").get;
  const taByteOffset = Object.getOwnPropertyDescriptor(TypedArrayProto, "byteOffset").get;
  const taByteLength = Object.getOwnPropertyDescriptor(TypedArrayProto, "byteLength").get;

  const ErrorCtor = Error;
  const TypeErrorCtor = TypeError;
  const RangeErrorCtor = RangeError;
  const PromiseCtor = Promise;
  const BigIntCtor = BigInt;
  const BigIntAsIntN = BigInt.asIntN;
  const NumberCtor = Number;
  const NumberIsFinite = Number.isFinite;
  const MathTrunc = Math.trunc;
  const MathFround = Math.fround;
  const StringCtor = String;
  const ObjectCreate = Object.create;
  const ObjectFreeze = Object.freeze;
  const ObjectDefineProperty = Object.defineProperty;
  const ObjectSetPrototypeOf = Object.setPrototypeOf;
  const WeakMapCtor = WeakMap;
  const WeakRefCtor = WeakRef;
  const MapCtor = Map;
  const SetCtor = Set;
  const SymbolToStringTag = Symbol.toStringTag;

  // --- WebAssembly Error classes (callable with and without `new`) ---

  function makeWasmErrorClass(name) {
    function WasmError(message) {
      const msg = message === undefined ? "" : StringCtor(message);
      const err = new ErrorCtor(msg);
      ObjectSetPrototypeOf(err, new.target ? new.target.prototype : WasmError.prototype);
      return err;
    }
    ObjectSetPrototypeOf(WasmError, ErrorCtor);
    WasmError.prototype = ObjectCreate(ErrorCtor.prototype, {
      constructor: { value: WasmError, writable: true, configurable: true },
      name: { value: name, writable: true, configurable: true },
      message: { value: "", writable: true, configurable: true },
    });
    ObjectDefineProperty(WasmError, "name", { value: name, configurable: true });
    return WasmError;
  }

  const CompileError = makeWasmErrorClass("CompileError");
  const LinkError = makeWasmErrorClass("LinkError");
  const RuntimeError = makeWasmErrorClass("RuntimeError");

  // --- Stashed JS exception slots across Wasm unwind boundaries ---

  let nextExID = 0;
  const stashedExceptions = new MapCtor();

  function stashException(ex) {
    const id = ++nextExID;
    stashedExceptions.set(id, ex);
    return id;
  }

  function popException(id) {
    const ex = stashedExceptions.get(id);
    stashedExceptions.delete(id);
    return ex;
  }

  function mapBridgeError(e) {
    const msg = e && typeof e.message === "string" ? e.message : "";
    const prefix = "WASM_ERR:";
    const idx = msg.indexOf(prefix);
    if (idx >= 0) {
      const rest = msg.slice(idx + prefix.length);
      const sep = rest.indexOf(":");
      if (sep > 0) {
        const kind = NumberCtor(rest.slice(0, sep));
        const payload = rest.slice(sep + 1);
        switch (kind) {
          case 1:
            return new TypeErrorCtor(payload);
          case 2:
            return new RangeErrorCtor(payload);
          case 3:
            return new CompileError(payload);
          case 4:
            return new LinkError(payload);
          case 5:
            return new RuntimeError(payload);
          case 6:
            return popException(NumberCtor(payload));
        }
      }
    }
    return e;
  }

  function callBridge(fn) {
    try {
      return fn();
    } catch (e) {
      throw mapBridgeError(e);
    }
  }

  // --- Internal object state maps (JS-owned to avoid Go<->JS GC cycles) ---

  const moduleState = new WeakMapCtor();   // Module -> { handle, imports, exports }
  const instanceState = new WeakMapCtor(); // Instance -> { handle, exports, imports }
  const memoryState = new WeakMapCtor();   // Memory -> { id, handle, buf, view }
  const tableState = new WeakMapCtor();    // Table -> { id, handle, elemKind }
  const globalState = new WeakMapCtor();   // Global -> { id, handle, valKind, mutable }
  const funcState = new WeakMapCtor();     // ExportedFunc -> { id, handle, params, results, hasV128, imports }

  // Entity-ID -> WeakRef<wrapper> caches for spec-required === identity preservation.
  const funcWrappers = new MapCtor();
  const memWrappers = new MapCtor();
  const tableWrappers = new MapCtor();
  const globalWrappers = new MapCtor();

  // Env-wide registry of exposed shadow ArrayBuffers, keyed by memory entity
  // ID: id -> { id, ref: WeakRef<ArrayBuffer>, viewRef: WeakRef<Uint8Array>,
  // byteLen }. Entries track the buffer itself, not the Memory wrapper, so
  // syncing continues as long as JS can reach the buffer (or any view over
  // it), even after the Memory object and the instance exports are gone. A
  // Memory wrapper keeps its buffer and sync view alive through its state's
  // `buf` and `view`, and nothing here holds either strongly, so an entry is
  // pruned once both are unreachable.
  const exposedBuffers = new MapCtor();

  // Externref handle map (slotID -> JS value; undefined gets a real slot, null -> null).
  let nextExternID = 0;
  const externMap = new MapCtor();

  function drainExterns() {
    const freed = bridge.drainFreedExterns();
    if (freed) {
      for (let i = 0; i < freed.length; i++) {
        externMap.delete(freed[i]);
      }
    }
  }

  function encodeExternRef(v) {
    if (v === null) return null;
    drainExterns();
    const id = ++nextExternID;
    externMap.set(id, v);
    return id;
  }

  function decodeExternRef(encoded) {
    if (encoded === null) return null;
    return externMap.get(encoded);
  }

  // JS import trampoline registry (importID -> WeakRef<{ fn, params, results }>).
  let nextImportID = 0;
  const importMap = new MapCtor();

  // --- Validation & coercion helpers ---

  function isBufferDetached(ab) {
    if (abDetached) return abDetached.call(ab);
    return false;
  }

  function normalizeBufferSource(input) {
    if (input === null || (typeof input !== "object" && typeof input !== "function")) {
      throw new TypeErrorCtor("Argument must be an ArrayBuffer or ArrayBufferView");
    }

    // Check ArrayBuffer brand.
    let isAB = false;
    try {
      abByteLength.call(input);
      isAB = true;
    } catch (_) {}

    if (isAB) {
      if (isBufferDetached(input)) {
        throw new TypeErrorCtor("ArrayBuffer is detached");
      }
      return input;
    }

    if (!ArrayBufferIsView(input)) {
      throw new TypeErrorCtor("Argument must be an ArrayBuffer or ArrayBufferView");
    }

    // Check DataView brand first; otherwise TypedArray.
    let buf, off, len;
    try {
      buf = dvBuffer.call(input);
      off = dvByteOffset.call(input);
      len = dvByteLength.call(input);
    } catch (_) {
      buf = taBuffer.call(input);
      off = taByteOffset.call(input);
      len = taByteLength.call(input);
    }

    if (isBufferDetached(buf)) {
      throw new TypeErrorCtor("ArrayBufferView's underlying ArrayBuffer is detached");
    }
    return new Uint8ArrayCtor(buf, off, len);
  }

  // Numeric coercions below use unary `+v` for ToNumber: unlike Number(v), it
  // throws TypeError for a BigInt, as WebIDL and ToWebAssemblyValue require.
  // Like `v | 0` (ToInt32) and BigInt.asIntN (ToBigInt64), it runs valueOf
  // exactly once.

  function toEnforceRangeUint32(v, label) {
    const n = +v;
    if (!NumberIsFinite(n)) {
      throw new TypeErrorCtor(label + " must be a finite unsigned 32-bit integer");
    }
    const t = MathTrunc(n);
    if (t < 0 || t > 0xffffffff) {
      throw new TypeErrorCtor(label + " is out of unsigned 32-bit range");
    }
    return t === 0 ? 0 : t;
  }

  function toWasmEncoded(kind, v) {
    switch (kind) {
      case "i32":
        return v | 0;
      case "i64":
        return BigIntAsIntN(64, v);
      case "f32":
        return MathFround(+v);
      case "f64":
        return +v;
      case "funcref": {
        if (v === null) return null;
        const fs = v && (typeof v === "function" || typeof v === "object") ? funcState.get(v) : null;
        if (!fs) {
          throw new TypeErrorCtor("funcref value must be null or an exported WebAssembly function");
        }
        return fs.handle;
      }
      case "externref":
        return encodeExternRef(v);
      default:
        throw new TypeErrorCtor("cannot convert " + kind + " across JS/WebAssembly boundary");
    }
  }

  function defaultWasmEncoded(kind) {
    switch (kind) {
      case "i32":
        return 0;
      case "i64":
        return 0n;
      case "f32":
      case "f64":
        return 0;
      case "funcref":
      case "externref":
        return null;
      default:
        throw new TypeErrorCtor("unsupported WebAssembly value type: " + kind);
    }
  }

  function fromWasmEncoded(kind, encoded) {
    switch (kind) {
      case "i32":
      case "i64":
      case "f32":
      case "f64":
        return encoded;
      case "funcref":
        if (encoded === null) return null;
        return getOrWrapFunc(encoded, null);
      case "externref":
        return decodeExternRef(encoded);
      default:
        throw new TypeErrorCtor("cannot convert " + kind + " across JS/WebAssembly boundary");
    }
  }

  // --- Memory synchronization hook (invoked by Go at JS<->Wasm boundaries) ---

  // Returns the live, attached buffer exposed for memory `id`, pruning a
  // collected or detached entry; null if there is none.
  function exposedBufferFor(id) {
    const ent = exposedBuffers.get(id);
    if (!ent) return null;
    const buf = ent.ref.deref();
    if (!buf || isBufferDetached(buf)) {
      exposedBuffers.delete(id);
      return null;
    }
    return buf;
  }

  // Detaches the buffer exposed for memory `id` (if still reachable) and stops
  // tracking it.
  function detachExposedBuffer(id) {
    const ent = exposedBuffers.get(id);
    if (!ent) return;
    exposedBuffers.delete(id);
    const buf = ent.ref.deref();
    if (buf && !isBufferDetached(buf) && abTransfer) {
      try {
        abTransfer.call(buf, 0);
      } catch (_) {}
    }
  }

  // Returns the Uint8Array over `buf` that syncs hand to Go: the one a live
  // Memory wrapper keeps, or else (only JS's buffer is left) a fresh one,
  // since caching it here would hold the buffer strongly.
  function syncViewFor(ent, buf) {
    const view = ent.viewRef.deref();
    return view !== undefined ? view : new Uint8ArrayCtor(buf);
  }

  // Returns whether any memory is still exposed, so Go can skip this hook
  // (and its round trips) until Memory.prototype.buffer exposes one again.
  function syncHook(mode) {
    if (exposedBuffers.size === 0) return false;
    for (const ent of exposedBuffers.values()) {
      const buf = ent.ref.deref();
      if (!buf || isBufferDetached(buf)) {
        exposedBuffers.delete(ent.id);
        continue;
      }
      const view = syncViewFor(ent, buf);
      if (mode === 0) {
        bridge.memSyncToWasm(ent.id, view);
      } else if (!bridge.memSyncFromWasm(ent.id, view, ent.byteLen)) {
        // Guest Wasm grew memory internally -> detach old buffer lazily.
        detachExposedBuffer(ent.id);
      }
    }
    return exposedBuffers.size !== 0;
  }

  function importDispatch(importID, encodedArgs) {
    const ref = importMap.get(importID);
    const entry = ref ? ref.deref() : null;
    if (!entry) {
      return { ok: false, exID: stashException(new RuntimeError("imported JS function was garbage collected")) };
    }
    const { fn, params, results } = entry;
    const jsArgs = new Array(params.length);
    for (let i = 0; i < params.length; i++) {
      jsArgs[i] = fromWasmEncoded(params[i], encodedArgs[i]);
    }
    try {
      const ret = fn.apply(undefined, jsArgs);
      if (results.length === 0) {
        return { ok: true, values: [] };
      }
      if (results.length === 1) {
        return { ok: true, values: [toWasmEncoded(results[0], ret)] };
      }
      if (ret === null || (typeof ret !== "object" && typeof ret !== "function")) {
        throw new TypeErrorCtor("multi-value WebAssembly import must return an iterable");
      }
      const iter = ret[Symbol.iterator];
      if (typeof iter !== "function") {
        throw new TypeErrorCtor("multi-value WebAssembly import must return an iterable");
      }
      const collected = [];
      for (const item of ret) {
        collected.push(item);
      }
      if (collected.length !== results.length) {
        throw new TypeErrorCtor("multi-value return length mismatch");
      }
      const out = new Array(results.length);
      for (let i = 0; i < results.length; i++) {
        out[i] = toWasmEncoded(results[i], collected[i]);
      }
      return { ok: true, values: out };
    } catch (ex) {
      return { ok: false, exID: stashException(ex) };
    }
  }

  // Single host hook handed to Go for each guest entry (fewer call arguments):
  // modes 0/1 sync exposed memories, mode 2 dispatches a JS import.
  function hostHook(mode, importID, encodedArgs) {
    if (mode === 2) return importDispatch(importID, encodedArgs);
    return syncHook(mode);
  }

  // --- Exported Wasm Function wrapper (arrow function -> non-constructible) ---

  const bridgeCallExport = bridge.callExport;
  const bridgeCallExportDirect = bridge.callExportDirect;

  const K_I32 = 0;
  const K_I64 = 1;
  const K_F32 = 2;
  const K_F64 = 3;

  function numKindCode(kind) {
    switch (kind) {
      case "i32":
        return K_I32;
      case "i64":
        return K_I64;
      case "f32":
        return K_F32;
      default:
        return K_F64;
    }
  }

  // Same coercions as toWasmEncoded for the numeric kinds.
  function coerceNum(k, v) {
    switch (k) {
      case K_I32:
        return v | 0;
      case K_I64:
        return BigIntAsIntN(64, v);
      case K_F32:
        return MathFround(+v);
      default:
        return +v;
    }
  }

  // Fast wrappers for pure-numeric exports with up to 4 parameters: scalar
  // arguments go straight to Go (no rest array, coerced array or closure), and
  // the encoded result (undefined, a number/BigInt, or a fresh array of them
  // for multi-value) is already the JS result.
  //
  // Coercion matches toWasmEncoded: i32 inline as `v | 0`, f64 numbers pass
  // through unchanged (ToNumber(v) === v), everything else via coerceNum.
  // `v | 0` is ToInt32, which throws TypeError for a BigInt like ToNumber.

  function wrapNumericExport(fid, params) {
    const n = params.length;
    const k0 = n > 0 ? numKindCode(params[0]) : K_I32;
    const k1 = n > 1 ? numKindCode(params[1]) : K_I32;
    const k2 = n > 2 ? numKindCode(params[2]) : K_I32;
    const k3 = n > 3 ? numKindCode(params[3]) : K_I32;
    switch (n) {
      case 0:
        return () => {
          if (externMap.size !== 0) drainExterns();
          try {
            return bridgeCallExportDirect(fid, hostHook);
          } catch (e) {
            throw mapBridgeError(e);
          }
        };
      case 1:
        return (a) => {
          if (externMap.size !== 0) drainExterns();
          const x0 = k0 === K_I32 ? a | 0 : k0 === K_F64 && typeof a === "number" ? a : coerceNum(k0, a);
          try {
            return bridgeCallExportDirect(fid, hostHook, x0);
          } catch (e) {
            throw mapBridgeError(e);
          }
        };
      case 2:
        return (a, b) => {
          if (externMap.size !== 0) drainExterns();
          const x0 = k0 === K_I32 ? a | 0 : k0 === K_F64 && typeof a === "number" ? a : coerceNum(k0, a);
          const x1 = k1 === K_I32 ? b | 0 : k1 === K_F64 && typeof b === "number" ? b : coerceNum(k1, b);
          try {
            return bridgeCallExportDirect(fid, hostHook, x0, x1);
          } catch (e) {
            throw mapBridgeError(e);
          }
        };
      case 3:
        return (a, b, c) => {
          if (externMap.size !== 0) drainExterns();
          const x0 = k0 === K_I32 ? a | 0 : k0 === K_F64 && typeof a === "number" ? a : coerceNum(k0, a);
          const x1 = k1 === K_I32 ? b | 0 : k1 === K_F64 && typeof b === "number" ? b : coerceNum(k1, b);
          const x2 = k2 === K_I32 ? c | 0 : k2 === K_F64 && typeof c === "number" ? c : coerceNum(k2, c);
          try {
            return bridgeCallExportDirect(fid, hostHook, x0, x1, x2);
          } catch (e) {
            throw mapBridgeError(e);
          }
        };
      default:
        return (a, b, c, d) => {
          if (externMap.size !== 0) drainExterns();
          const x0 = k0 === K_I32 ? a | 0 : k0 === K_F64 && typeof a === "number" ? a : coerceNum(k0, a);
          const x1 = k1 === K_I32 ? b | 0 : k1 === K_F64 && typeof b === "number" ? b : coerceNum(k1, b);
          const x2 = k2 === K_I32 ? c | 0 : k2 === K_F64 && typeof c === "number" ? c : coerceNum(k2, c);
          const x3 = k3 === K_I32 ? d | 0 : k3 === K_F64 && typeof d === "number" ? d : coerceNum(k3, d);
          try {
            return bridgeCallExportDirect(fid, hostHook, x0, x1, x2, x3);
          } catch (e) {
            throw mapBridgeError(e);
          }
        };
    }
  }

  function getOrWrapFunc(desc, instImports) {
    const existingRef = funcWrappers.get(desc.id);
    if (existingRef) {
      const existing = existingRef.deref();
      if (existing) {
        if (instImports) {
          const st = funcState.get(existing);
          if (st && !st.imports) st.imports = instImports;
        }
        return existing;
      }
      funcWrappers.delete(desc.id);
    }

    const params = desc.params;
    const results = desc.results;
    const handle = desc.handle;
    const hasV128 = desc.hasV128;
    const fid = desc.id;

    let fn;
    if (hasV128) {
      fn = () => {
        throw new TypeErrorCtor("cannot call WebAssembly function with v128 signature from JS");
      };
    } else if (desc.pureNumeric && params.length <= 4) {
      fn = wrapNumericExport(fid, params);
    } else {
      fn = (...rawArgs) => {
        if (externMap.size !== 0) drainExterns();
        const coerced = new Array(params.length);
        for (let i = 0; i < params.length; i++) {
          coerced[i] = toWasmEncoded(params[i], rawArgs[i]);
        }
        let raw;
        try {
          raw = bridgeCallExport(fid, hostHook, coerced);
        } catch (e) {
          throw mapBridgeError(e);
        }
        if (results.length === 0) return undefined;
        if (results.length === 1) return fromWasmEncoded(results[0], raw);
        const out = new Array(results.length);
        for (let i = 0; i < results.length; i++) {
          out[i] = fromWasmEncoded(results[i], raw[i]);
        }
        return out;
      };
    }

    ObjectDefineProperty(fn, "length", { value: params.length, writable: false, enumerable: false, configurable: true });
    ObjectDefineProperty(fn, "name", { value: desc.name || "", writable: false, enumerable: false, configurable: true });

    funcState.set(fn, { id: desc.id, handle, params, results, hasV128, imports: instImports });
    funcWrappers.set(desc.id, new WeakRefCtor(fn));
    return fn;
  }

  // --- WebAssembly.Memory ---

  const internalToken = {};

  class Memory {
    constructor(descriptor) {
      if (descriptor === internalToken) return;
      if (descriptor === null || (typeof descriptor !== "object" && typeof descriptor !== "function")) {
        throw new TypeErrorCtor("WebAssembly.Memory descriptor must be an object");
      }
      const initial = toEnforceRangeUint32(descriptor.initial, "initial");
      const hasMax = descriptor.maximum !== undefined;
      const maximum = hasMax ? toEnforceRangeUint32(descriptor.maximum, "maximum") : 0;
      if (descriptor.shared) {
        throw new TypeErrorCtor("Shared WebAssembly.Memory is not supported");
      }
      const created = callBridge(() => bridge.newMemory(initial, hasMax, maximum));
      memoryState.set(this, { id: created.id, handle: created.handle, buf: null, view: null });
      memWrappers.set(created.id, new WeakRefCtor(this));
    }

    get buffer() {
      const st = memoryState.get(this);
      if (!st) throw new TypeErrorCtor("WebAssembly.Memory.prototype.buffer called on incompatible receiver");
      if (st.buf && !isBufferDetached(st.buf)) {
        return st.buf;
      }
      // Reuse a buffer still exposed for this memory through an earlier,
      // since collected wrapper: it is kept in sync, and JS may still hold it.
      let ab = exposedBufferFor(st.id);
      if (ab) {
        const ent = exposedBuffers.get(st.id);
        st.view = syncViewFor(ent, ab);
        ent.viewRef = new WeakRefCtor(st.view);
      } else {
        ab = callBridge(() => bridge.memReadAll(st.handle));
        st.view = new Uint8ArrayCtor(ab);
        exposedBuffers.set(st.id, {
          id: st.id,
          ref: new WeakRefCtor(ab),
          viewRef: new WeakRefCtor(st.view),
          byteLen: abByteLength.call(ab),
        });
      }
      st.buf = ab;
      return ab;
    }

    grow(delta) {
      const st = memoryState.get(this);
      if (!st) throw new TypeErrorCtor("WebAssembly.Memory.prototype.grow called on incompatible receiver");
      const pages = toEnforceRangeUint32(delta, "delta");
      const exposed = exposedBufferFor(st.id);
      if (exposed) {
        const view = syncViewFor(exposedBuffers.get(st.id), exposed);
        callBridge(() => bridge.memSyncToWasm(st.id, view));
      }
      const oldPages = callBridge(() => bridge.memGrow(st.handle, pages));
      detachExposedBuffer(st.id);
      st.buf = null;
      st.view = null;
      return oldPages;
    }
  }
  ObjectDefineProperty(Memory.prototype, SymbolToStringTag, { value: "WebAssembly.Memory", configurable: true });

  function getOrWrapMemory(id, handle) {
    const existingRef = memWrappers.get(id);
    if (existingRef) {
      const existing = existingRef.deref();
      if (existing) return existing;
      memWrappers.delete(id);
    }
    const mem = new Memory(internalToken);
    memoryState.set(mem, { id, handle, buf: null, view: null });
    memWrappers.set(id, new WeakRefCtor(mem));
    return mem;
  }

  // --- WebAssembly.Table ---

  class Table {
    constructor(descriptor, value) {
      if (descriptor === internalToken) return;
      if (descriptor === null || (typeof descriptor !== "object" && typeof descriptor !== "function")) {
        throw new TypeErrorCtor("WebAssembly.Table descriptor must be an object");
      }
      const rawElem = descriptor.element;
      let elemKind;
      if (rawElem === "anyfunc" || rawElem === "funcref") {
        elemKind = "funcref";
      } else if (rawElem === "externref") {
        elemKind = "externref";
      } else {
        throw new TypeErrorCtor("WebAssembly.Table element must be 'funcref', 'anyfunc', or 'externref'");
      }
      const initial = toEnforceRangeUint32(descriptor.initial, "initial");
      const hasMax = descriptor.maximum !== undefined;
      const maximum = hasMax ? toEnforceRangeUint32(descriptor.maximum, "maximum") : 0;
      const initEncoded = arguments.length < 2 ? defaultWasmEncoded(elemKind) : toWasmEncoded(elemKind, value);
      const created = callBridge(() => bridge.newTable(elemKind, initial, hasMax, maximum, initEncoded));
      tableState.set(this, { id: created.id, handle: created.handle, elemKind });
      tableWrappers.set(created.id, new WeakRefCtor(this));
    }

    get length() {
      const st = tableState.get(this);
      if (!st) throw new TypeErrorCtor("WebAssembly.Table.prototype.length called on incompatible receiver");
      return callBridge(() => bridge.tableLength(st.handle));
    }

    get(index) {
      const st = tableState.get(this);
      if (!st) throw new TypeErrorCtor("WebAssembly.Table.prototype.get called on incompatible receiver");
      const idx = toEnforceRangeUint32(index, "index");
      const encoded = callBridge(() => bridge.tableGet(st.handle, idx));
      return fromWasmEncoded(st.elemKind, encoded);
    }

    set(index, value) {
      const st = tableState.get(this);
      if (!st) throw new TypeErrorCtor("WebAssembly.Table.prototype.set called on incompatible receiver");
      const idx = toEnforceRangeUint32(index, "index");
      const encoded = arguments.length < 2 ? defaultWasmEncoded(st.elemKind) : toWasmEncoded(st.elemKind, value);
      callBridge(() => bridge.tableSet(st.handle, idx, encoded));
    }

    grow(delta, value) {
      const st = tableState.get(this);
      if (!st) throw new TypeErrorCtor("WebAssembly.Table.prototype.grow called on incompatible receiver");
      const n = toEnforceRangeUint32(delta, "delta");
      const encoded = arguments.length < 2 ? defaultWasmEncoded(st.elemKind) : toWasmEncoded(st.elemKind, value);
      return callBridge(() => bridge.tableGrow(st.handle, n, encoded));
    }
  }
  ObjectDefineProperty(Table.prototype, SymbolToStringTag, { value: "WebAssembly.Table", configurable: true });

  function getOrWrapTable(id, handle, elemKind) {
    const existingRef = tableWrappers.get(id);
    if (existingRef) {
      const existing = existingRef.deref();
      if (existing) return existing;
      tableWrappers.delete(id);
    }
    const tbl = new Table(internalToken);
    tableState.set(tbl, { id, handle, elemKind });
    tableWrappers.set(id, new WeakRefCtor(tbl));
    return tbl;
  }

  // --- WebAssembly.Global ---

  const validGlobalTypes = new SetCtor(["i32", "i64", "f32", "f64", "funcref", "anyfunc", "externref"]);

  class Global {
    constructor(descriptor, value) {
      if (descriptor === internalToken) return;
      if (descriptor === null || (typeof descriptor !== "object" && typeof descriptor !== "function")) {
        throw new TypeErrorCtor("WebAssembly.Global descriptor must be an object");
      }
      const rawVal = descriptor.value;
      if (typeof rawVal !== "string" || !validGlobalTypes.has(rawVal)) {
        throw new TypeErrorCtor("invalid WebAssembly.Global value type");
      }
      const valKind = rawVal === "anyfunc" ? "funcref" : rawVal;
      const mutable = Boolean(descriptor.mutable);
      let initEncoded;
      if (arguments.length < 2 || value === undefined) {
        if (arguments.length >= 2 && valKind === "externref") {
          initEncoded = toWasmEncoded(valKind, undefined);
        } else if (arguments.length >= 2 && valKind === "funcref") {
          throw new TypeErrorCtor("funcref value must be null or an exported WebAssembly function");
        } else {
          initEncoded = defaultWasmEncoded(valKind);
        }
      } else {
        initEncoded = toWasmEncoded(valKind, value);
      }
      const created = callBridge(() => bridge.newGlobal(valKind, mutable, initEncoded));
      globalState.set(this, { id: created.id, handle: created.handle, valKind, mutable });
      globalWrappers.set(created.id, new WeakRefCtor(this));
    }

    get value() {
      const st = globalState.get(this);
      if (!st) throw new TypeErrorCtor("WebAssembly.Global.prototype.value called on incompatible receiver");
      const encoded = callBridge(() => bridge.globalGet(st.handle));
      return fromWasmEncoded(st.valKind, encoded);
    }

    set value(v) {
      const st = globalState.get(this);
      if (!st) throw new TypeErrorCtor("WebAssembly.Global.prototype.value called on incompatible receiver");
      if (!st.mutable) {
        throw new TypeErrorCtor("Cannot set value of immutable WebAssembly.Global");
      }
      const encoded = toWasmEncoded(st.valKind, v);
      callBridge(() => bridge.globalSet(st.handle, encoded));
    }

    valueOf() {
      return this.value;
    }
  }
  ObjectDefineProperty(Global.prototype, SymbolToStringTag, { value: "WebAssembly.Global", configurable: true });

  function getOrWrapGlobal(id, handle, valKind, mutable) {
    const existingRef = globalWrappers.get(id);
    if (existingRef) {
      const existing = existingRef.deref();
      if (existing) return existing;
      globalWrappers.delete(id);
    }
    const g = new Global(internalToken);
    globalState.set(g, { id, handle, valKind, mutable });
    globalWrappers.set(id, new WeakRefCtor(g));
    return g;
  }

  // --- WebAssembly.Module ---

  class Module {
    constructor(bytes, precompiled) {
      if (bytes === internalToken) {
        moduleState.set(this, {
          handle: precompiled.handle,
          imports: precompiled.imports,
          exports: precompiled.exports,
        });
        return;
      }
      const src = normalizeBufferSource(bytes);
      const compiled = callBridge(() => bridge.compileModule(src));
      moduleState.set(this, {
        handle: compiled.handle,
        imports: compiled.imports,
        exports: compiled.exports,
      });
    }

    static exports(mod) {
      const st = mod && typeof mod === "object" ? moduleState.get(mod) : null;
      if (!st) throw new TypeErrorCtor("Argument 0 must be a WebAssembly.Module");
      return st.exports.map((e) => ({ name: e.name, kind: e.kind }));
    }

    static imports(mod) {
      const st = mod && typeof mod === "object" ? moduleState.get(mod) : null;
      if (!st) throw new TypeErrorCtor("Argument 0 must be a WebAssembly.Module");
      return st.imports.map((i) => ({ module: i.module, name: i.name, kind: i.kind }));
    }

    static customSections(mod, sectionName) {
      if (arguments.length < 2) {
        throw new TypeErrorCtor("WebAssembly.Module.customSections requires 2 arguments");
      }
      const st = mod && typeof mod === "object" ? moduleState.get(mod) : null;
      if (!st) throw new TypeErrorCtor("Argument 0 must be a WebAssembly.Module");
      return callBridge(() => bridge.customSections(st.handle, StringCtor(sectionName)));
    }
  }
  ObjectDefineProperty(Module.prototype, SymbolToStringTag, { value: "WebAssembly.Module", configurable: true });

  // --- WebAssembly.Instance ---

  class Instance {
    constructor(mod, importObject) {
      const mst = mod && typeof mod === "object" ? moduleState.get(mod) : null;
      if (!mst) throw new TypeErrorCtor("Argument 0 must be a WebAssembly.Module");

      if (importObject !== undefined && (importObject === null || (typeof importObject !== "object" && typeof importObject !== "function"))) {
        throw new TypeErrorCtor("importObject must be an object");
      }
      const imps = mst.imports;
      const hasNonWasiImport = imps.some((imp) => !(bridge.wasiEnabled && imp.module === "wasi_snapshot_preview1"));
      if (hasNonWasiImport && importObject === undefined) {
        throw new TypeErrorCtor("importObject is required when module has imports");
      }

      const importDescs = new Array(imps.length);
      const keptImportEntries = [];

      for (let i = 0; i < imps.length; i++) {
        const imp = imps[i];
        const canAutoWasi = bridge.wasiEnabled && imp.module === "wasi_snapshot_preview1";
        let modObj = importObject !== undefined ? importObject[imp.module] : undefined;
        if (canAutoWasi && (modObj === undefined || modObj === null || !(imp.name in modObj))) {
          importDescs[i] = { kind: "wasi" };
          continue;
        }
        if (modObj === null || (typeof modObj !== "object" && typeof modObj !== "function")) {
          throw new TypeErrorCtor("import object field '" + imp.module + "' is not an Object");
        }
        const val = modObj[imp.name];

        switch (imp.kind) {
          case "function": {
            if (typeof val !== "function") {
              throw new LinkError("import '" + imp.module + "." + imp.name + "' is not a function");
            }
            const fs = funcState.get(val);
            if (fs) {
              importDescs[i] = { kind: "func_wasm", handle: fs.handle };
            } else {
              const id = ++nextImportID;
              const entry = { fn: val, params: imp.params, results: imp.results };
              keptImportEntries.push(entry);
              importMap.set(id, new WeakRefCtor(entry));
              importDescs[i] = { kind: "func_js", importID: id };
            }
            break;
          }
          case "memory": {
            const ms = val && typeof val === "object" ? memoryState.get(val) : null;
            if (!ms) {
              throw new LinkError("import '" + imp.module + "." + imp.name + "' is not a WebAssembly.Memory");
            }
            importDescs[i] = { kind: "memory", handle: ms.handle };
            break;
          }
          case "table": {
            const ts = val && typeof val === "object" ? tableState.get(val) : null;
            if (!ts) {
              throw new LinkError("import '" + imp.module + "." + imp.name + "' is not a WebAssembly.Table");
            }
            importDescs[i] = { kind: "table", handle: ts.handle };
            break;
          }
          case "global": {
            const gs = val && typeof val === "object" ? globalState.get(val) : null;
            if (gs) {
              importDescs[i] = { kind: "global", handle: gs.handle };
              break;
            }
            if (imp.mutable) {
              throw new LinkError("mutable global import '" + imp.module + "." + imp.name + "' must be a WebAssembly.Global");
            }
            const vk = imp.valKind;
            if (vk === "i32" || vk === "f32" || vk === "f64") {
              if (typeof val !== "number") {
                throw new LinkError("global import '" + imp.module + "." + imp.name + "' must be a number");
              }
              importDescs[i] = { kind: "global_const", value: toWasmEncoded(vk, val) };
            } else if (vk === "i64") {
              if (typeof val !== "bigint") {
                throw new LinkError("i64 global import '" + imp.module + "." + imp.name + "' must be a BigInt");
              }
              importDescs[i] = { kind: "global_const", value: BigIntAsIntN(64, val) };
            } else if (vk === "externref") {
              importDescs[i] = { kind: "global_const", value: encodeExternRef(val) };
            } else if (vk === "funcref") {
              if (val === null) {
                importDescs[i] = { kind: "global_const", value: null };
              } else {
                const fs = val && (typeof val === "function" || typeof val === "object") ? funcState.get(val) : null;
                if (!fs) {
                  throw new LinkError("funcref global import must be null or an exported WebAssembly function");
                }
                importDescs[i] = { kind: "global_const", value: fs.handle };
              }
            } else {
              throw new LinkError("cannot import v128 global from JS value");
            }
            break;
          }
          default:
            throw new LinkError("unsupported import kind: " + imp.kind);
        }
      }

      const instRes = callBridge(() => bridge.instantiate(mst.handle, importDescs, hostHook));

      const exportsObj = ObjectCreate(null);
      const rawExports = instRes.exports;
      for (let i = 0; i < rawExports.length; i++) {
        const exp = rawExports[i];
        switch (exp.kind) {
          case "function":
            exportsObj[exp.name] = getOrWrapFunc(exp.desc, keptImportEntries);
            break;
          case "memory":
            exportsObj[exp.name] = getOrWrapMemory(exp.id, exp.handle);
            break;
          case "table":
            exportsObj[exp.name] = getOrWrapTable(exp.id, exp.handle, exp.elemKind);
            break;
          case "global":
            exportsObj[exp.name] = getOrWrapGlobal(exp.id, exp.handle, exp.valKind, exp.mutable);
            break;
        }
      }
      ObjectFreeze(exportsObj);

      instanceState.set(this, {
        handle: instRes.handle,
        exports: exportsObj,
        imports: keptImportEntries,
      });
    }

    get exports() {
      const st = instanceState.get(this);
      if (!st) throw new TypeErrorCtor("WebAssembly.Instance.prototype.exports called on incompatible receiver");
      return st.exports;
    }
  }
  ObjectDefineProperty(Instance.prototype, SymbolToStringTag, { value: "WebAssembly.Instance", configurable: true });

  // --- Namespace functions ---

  function validate(bytes) {
    const src = normalizeBufferSource(bytes);
    return callBridge(() => bridge.validate(src));
  }

  function compile(bytes) {
    let src;
    try {
      src = normalizeBufferSource(bytes);
    } catch (err) {
      return PromiseCtor.reject(err);
    }

    let pendingPromise;
    try {
      pendingPromise = callBridge(() => bridge.compileAsync(src));
    } catch (err) {
      return PromiseCtor.reject(err);
    }

    return pendingPromise.then(
      (pendingID) => {
        const compiled = callBridge(() => bridge.takeCompiledModule(pendingID));
        return new Module(internalToken, compiled);
      },
      (err) => {
        throw mapBridgeError(err);
      }
    );
  }

  function instantiate(first, importObject) {
    if (first && typeof first === "object" && moduleState.has(first)) {
      return new PromiseCtor((resolve, reject) => {
        try {
          resolve(new Instance(first, importObject));
        } catch (err) {
          reject(err);
        }
      });
    }
    return compile(first).then((mod) => ({
      module: mod,
      instance: new Instance(mod, importObject),
    }));
  }

  function resolveStreamingSource(source) {
    return PromiseCtor.resolve(source).then((resp) => {
      if (resp === null || (typeof resp !== "object" && typeof resp !== "function")) {
        throw new TypeErrorCtor("WebAssembly streaming source must be a Response-like object");
      }
      if (resp.ok === false) {
        throw new TypeErrorCtor("WebAssembly streaming response was not ok (status " + resp.status + ")");
      }
      if (typeof resp.arrayBuffer === "function") {
        return resp.arrayBuffer();
      }
      if (typeof resp.bytes === "function") {
        return resp.bytes();
      }
      throw new TypeErrorCtor("WebAssembly streaming source must implement arrayBuffer() or bytes()");
    });
  }

  function compileStreaming(source) {
    return resolveStreamingSource(source).then((buf) => compile(buf));
  }

  function instantiateStreaming(source, importObject) {
    return resolveStreamingSource(source).then((buf) => instantiate(buf, importObject));
  }

  const WebAssemblyNS = {
    Module,
    Instance,
    Memory,
    Table,
    Global,
    CompileError,
    LinkError,
    RuntimeError,
    validate,
    compile,
    instantiate,
    compileStreaming,
    instantiateStreaming,
  };
  ObjectDefineProperty(WebAssemblyNS, SymbolToStringTag, { value: "WebAssembly", configurable: true });

  ObjectDefineProperty(globalThis, "WebAssembly", {
    value: WebAssemblyNS,
    writable: true,
    enumerable: false,
    configurable: true,
  });
});
