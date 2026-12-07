package qngg

import (
	"bytes"
	"errors"
	"fmt"
)

const wasmPageSize = 64 << 10

var (
	errSnapshotEmpty     = errors.New("snapshot is empty")
	errSnapshotExecuting = errors.New("cannot snapshot runtime while JavaScript is executing")
	errSnapshotPending   = errors.New("cannot snapshot runtime with pending async promises")
	errSnapshotProxies   = errors.New("cannot snapshot runtime with registered Go functions or proxy values")
	errSnapshotMismatch  = errors.New("snapshot does not match QuickJS wasm module")
	errRestoreExecuting  = errors.New("cannot restore snapshot while JavaScript is executing")
)

// Snapshot is an immutable, concurrency-safe capture of a Runtime's
// initialized JavaScript state, including globals, loaded modules, compiled
// functions, and heap objects. Restoring a Snapshot creates a fresh, isolated
// Runtime (via Snapshot.New or Config.Snapshot) or resets an existing Runtime
// in place (via Runtime.Restore) without re-parsing or re-running
// initialization code.
//
// Pass a Snapshot to Snapshot.New, Config.Snapshot, or NewPool (optionally
// with WithSnapshotReset) to spin up or reset isolated runtimes from the same
// preloaded JavaScript state. A Snapshot does not capture Go host state (Go
// functions, ProxyValues, open host files, or pending async promises); register
// Go bindings on each restored runtime instead.
type Snapshot struct {
	wasmHash             uint64
	wasmBytes            []byte // nil when captured from the embedded qjs.wasm
	memory               []byte // immutable copy of linear memory
	pages                uint64
	scratchBase          uint32
	qjs                  uint64 // QJSRuntime*
	jsCtx                uint64 // JSContext*
	interruptFlagAddr    uint32 // wasm address of QJSRuntime.interrupt_flag
	interruptCounterAddr uint32 // wasm address of JSContext.interrupt_counter
	globalRef            uint64 // unowned JSValue of the global object
}

// New creates a fresh, isolated Runtime restored from the snapshot with
// config. It is equivalent to calling qngg.New with config.Snapshot set to s.
func (s *Snapshot) New(config Config) (*Runtime, error) {
	if s == nil {
		return nil, errSnapshotEmpty
	}

	config.Snapshot = s

	return New(config)
}

// Size returns the size in bytes of the captured WebAssembly linear memory
// image, or 0 for a nil or empty snapshot.
func (s *Snapshot) Size() int {
	if s == nil {
		return 0
	}

	return len(s.memory)
}

// Snapshot captures the runtime's current JavaScript state into an immutable
// Snapshot that can be restored concurrently into new isolated runtimes.
//
// Before capturing memory, Snapshot runs QuickJS garbage collection, flushes
// buffered stdout/stderr output, and resets WASI preopened directory state so
// restored runtimes bind cleanly to their own Config.CWD or Config.FS. The
// original runtime remains valid and usable after Snapshot returns.
//
// Snapshot fails if the runtime is closed or interrupted, if JavaScript is
// currently executing (for example inside a Go callback), if async promises
// are pending, or if any Go functions or ProxyValues are still reachable in
// JavaScript after garbage collection.
func (r *Runtime) Snapshot() (*Snapshot, error) {
	if r == nil || r.closed {
		return nil, ErrRuntimeClosed
	}

	if err := r.interruptErr(); err != nil {
		return nil, err
	}

	if r.callDepth > 0 {
		return nil, errSnapshotExecuting
	}

	if r.async.pending > 0 {
		return nil, errSnapshotPending
	}

	// Free queued Go-side values, then run GC so unreachable Go functions
	// and ProxyValues are finalized before checking the proxy registry.
	r.freeReleased()
	r.call(xPrepareSnapshot, r.qjs)

	if r.registry.Len() > 0 {
		return nil, errSnapshotProxies
	}

	pages := r.mem.mem.Size(r.store)
	raw := r.mem.mem.UnsafeData(r.store)

	if uint64(len(raw)) != pages*wasmPageSize || len(raw) == 0 {
		return nil, fmt.Errorf("unexpected linear memory size %d for %d pages", len(raw), pages)
	}

	var customWasm []byte

	wasmHash := embeddedHash()

	if len(r.config.quickJSWasm) > 0 {
		customWasm = bytes.Clone(r.config.quickJSWasm)
		wasmHash = hashBytes(customWasm)
	}

	return &Snapshot{
		wasmHash:             wasmHash,
		wasmBytes:            customWasm,
		memory:               bytes.Clone(raw),
		pages:                pages,
		scratchBase:          r.scratch.base,
		qjs:                  r.qjs,
		jsCtx:                r.jsCtx,
		interruptFlagAddr:    r.interruptFlagAddr,
		interruptCounterAddr: r.interruptCounterAddr,
		globalRef:            r.global.ref,
	}, nil
}

// Restore resets the runtime in place to the JavaScript state captured in snap,
// reusing the existing WebAssembly store and instance. This avoids creating a
// new Wasmtime store and linker on every request while still providing full
// JavaScript heap isolation between uses.
//
// All previous JavaScript values, globals, registered Go functions,
// ProxyValues, pending async promises, and open Config.FS handles are
// discarded; do not use any *Value obtained before Restore. Any non-zero
// MemoryLimit, MaxStackSize, or GCThreshold from the runtime's Config is
// reapplied. Restore fails if the runtime is closed, interrupted, or currently
// executing JavaScript, or if snap is empty or from a different wasm build.
func (r *Runtime) Restore(snap *Snapshot) error {
	if r == nil || r.closed {
		return ErrRuntimeClosed
	}

	if err := r.interruptErr(); err != nil {
		return err
	}

	if r.callDepth > 0 {
		return errRestoreExecuting
	}

	if snap == nil || len(snap.memory) == 0 || snap.pages == 0 || snap.qjs == 0 || snap.jsCtx == 0 {
		return errSnapshotEmpty
	}

	if snap.wasmHash != r.wasmHash {
		return errSnapshotMismatch
	}

	if r.hasOutputOrFS() {
		if err := r.flushQJS(); err != nil {
			return err
		}
	}

	r.interrupt.disable()
	r.async.close()
	r.async = newAsyncQueue()
	r.registry.Clear()
	r.released.take()
	r.leaks = newLeakTracker(r.config)
	r.bulkStrs = r.bulkStrs[:0]
	r.bulkVals = r.bulkVals[:0]
	r.builders = r.builders[:0]

	if r.filesystem != nil {
		r.filesystem.reset()
	}

	return r.restoreSnapshot(snap)
}

// resolveWasmBytes returns the QuickJS wasm bytes and hash for config,
// validating compatibility with config.Snapshot when set.
func resolveWasmBytes(config Config) ([]byte, uint64, error) {
	if snap := config.Snapshot; snap != nil {
		if len(snap.memory) == 0 || snap.pages == 0 || snap.qjs == 0 || snap.jsCtx == 0 {
			return nil, 0, errSnapshotEmpty
		}

		if len(config.quickJSWasm) > 0 {
			hash := hashBytes(config.quickJSWasm)
			if hash != snap.wasmHash {
				return nil, 0, errSnapshotMismatch
			}

			return config.quickJSWasm, hash, nil
		}

		if len(snap.wasmBytes) > 0 {
			return snap.wasmBytes, snap.wasmHash, nil
		}

		if snap.wasmHash != embeddedHash() {
			return nil, 0, errSnapshotMismatch
		}

		return wasmBytes, embeddedHash(), nil
	}

	if len(config.quickJSWasm) > 0 {
		return config.quickJSWasm, hashBytes(config.quickJSWasm), nil
	}

	return wasmBytes, embeddedHash(), nil
}

// restoreSnapshot populates a wasm instance's linear memory and runtime
// handles from snap, skipping QuickJS initialization. It works both for a
// freshly instantiated runtime and for an existing runtime reset via Restore.
func (r *Runtime) restoreSnapshot(snap *Snapshot) error {
	mem := r.instance.GetExport(r.store, "memory").Memory()

	curPages := mem.Size(r.store)
	if snap.pages > curPages {
		if _, err := mem.Grow(r.store, snap.pages-curPages); err != nil {
			return fmt.Errorf("failed to grow memory for snapshot (%d -> %d pages): %w", curPages, snap.pages, err)
		}
	}

	dst := mem.UnsafeData(r.store)
	if len(dst) < len(snap.memory) {
		return fmt.Errorf("restored memory size %d is smaller than snapshot size %d", len(dst), len(snap.memory))
	}

	copy(dst, snap.memory)

	// Zero any extra pages grown by a previous workload so no data leaks across Restore.
	if len(dst) > len(snap.memory) {
		clear(dst[len(snap.memory):])
	}

	r.mem = &wasmMemory{store: r.store, mem: mem, data: dst}
	r.scratch = scratch{base: snap.scratchBase}
	r.qjs = snap.qjs
	r.jsCtx = snap.jsCtx
	r.interruptFlagAddr = snap.interruptFlagAddr
	r.interruptCounterAddr = snap.interruptCounterAddr
	r.global = r.borrowValue(snap.globalRef)
	r.bindInterruptFlag()

	if r.config.MemoryLimit > 0 || r.config.MaxStackSize > 0 || r.config.GCThreshold > 0 {
		r.call(
			xConfigure,
			r.qjs,
			uint64(r.config.MemoryLimit),
			uint64(r.config.MaxStackSize),
			uint64(r.config.GCThreshold),
		)
	}

	return nil
}
