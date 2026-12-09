package qngg

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"

	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

const (
	wasmPageSize = 64 << 10

	// minBootSnapMemoryLimit is the minimum non-zero MemoryLimit that uses
	// the cached default boot snapshot. Smaller limits fall back to fresh
	// QuickJS initialization so limits too small to boot fail identically.
	minBootSnapMemoryLimit = 1 << 20

	// freshSpanChunkSize is the page granularity used to diff snapshot linear
	// memory against a freshly instantiated wasm module's initial memory.
	// 4 KiB aligns with both 4 KiB (x86_64/Linux/Windows) and 16 KiB (macOS
	// arm64) OS pages, skipping clean COW and zero pages without faulting them.
	freshSpanChunkSize = 4 << 10
)

var defaultBootSnapshot atomic.Pointer[Snapshot]

// memSpan is a contiguous slice of snapshot linear memory that differs from a
// freshly instantiated module's initial linear memory.
type memSpan struct {
	offset uint32
	data   []byte // sub-slice of Snapshot.memory
}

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
	wasmBytes            []byte    // nil when captured from the embedded qjs.wasm
	memory               []byte    // immutable copy of linear memory, less [holeLow, holeHigh)
	freshSpans           []memSpan // dirty spans vs fresh instance memory, nil if not computed
	freshPages           uint64    // expected initial page count of a fresh instance for freshSpans
	pages                uint64
	holeLow, holeHigh    uint32 // the unused C stack, which memory leaves out
	stackPointer         uint32 // __stack_pointer at capture; 0 if not exported
	scratchBase          uint32
	qjs                  uint64 // QJSRuntime*
	jsCtx                uint64 // JSContext*
	interruptFlagAddr    uint32 // wasm address of QJSRuntime.interrupt_flag
	interruptCounterAddr uint32 // wasm address of JSContext.interrupt_counter
	randomStateAddr      uint32 // non-zero on cached boot snapshots: re-seed JSContext.random_state on restore
	globalRef            uint64 // unowned JSValue of the global object
}

// New creates a fresh, isolated Runtime restored from the snapshot with opts.
// It is equivalent to calling qngg.New with WithSnapshot(s) appended.
func (s *Snapshot) New(opts ...Option) (*Runtime, error) {
	if s == nil {
		return nil, errSnapshotEmpty
	}

	all := make([]Option, 0, len(opts)+1)
	all = append(all, opts...)
	all = append(all, WithSnapshot(s))

	return New(all...)
}

// Size returns the size in bytes of the captured image of WebAssembly linear
// memory, which leaves out the unused part of the C stack, or 0 for a nil or
// empty snapshot.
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

	snap, err := r.captureRawSnapshot()
	if err != nil {
		return nil, err
	}

	snap.populateFreshSpans(r.meta)

	return snap, nil
}

// captureRawSnapshot prepares the runtime for snapshotting and copies its
// linear memory image without computing sparse fresh-instance spans.
func (r *Runtime) captureRawSnapshot() (*Snapshot, error) {
	// Free queued Go-side values, then run GC and unbind all AOT slots in C
	// before checking the proxy registry or capturing linear memory.
	r.freeReleased()
	r.call(xPrepareSnapshot, r.qjs)
	r.resetAOTSlots()

	if r.registry.Len() > 0 {
		return nil, errSnapshotProxies
	}

	pages := r.mem.mem.Size(r.store)
	raw := r.mem.mem.UnsafeData(r.store)

	if uint64(len(raw)) != pages*wasmPageSize || len(raw) == 0 {
		return nil, fmt.Errorf("unexpected linear memory size %d for %d pages", len(raw), pages)
	}

	// Between calls the whole C stack below the stack pointer is unused:
	// leave it out, and zero it when restoring.
	var holeLow, holeHigh, sp uint32
	if ptr := r.stackPointer(); ptr != nil {
		sp = r.stack.sp(r.store)
		if sp >= r.stack.low && uint64(sp) <= uint64(len(raw)) {
			holeLow, holeHigh = r.stack.low, sp
		}
	}

	memory := make([]byte, 0, len(raw)-int(holeHigh-holeLow))
	memory = append(append(memory, raw[:holeLow]...), raw[holeHigh:]...)

	var customWasm []byte

	wasmHash := embeddedHash()

	if len(r.config.quickJSWasm) > 0 {
		customWasm = bytes.Clone(r.config.quickJSWasm)
		wasmHash = hashBytes(customWasm)
	}

	return &Snapshot{
		wasmHash:             wasmHash,
		wasmBytes:            customWasm,
		memory:               memory,
		pages:                pages,
		holeLow:              holeLow,
		holeHigh:             holeHigh,
		stackPointer:         sp,
		scratchBase:          r.scratch.base,
		qjs:                  r.qjs,
		jsCtx:                r.jsCtx,
		interruptFlagAddr:    r.interruptFlagAddr,
		interruptCounterAddr: r.interruptCounterAddr,
		globalRef:            r.global.ref,
	}, nil
}

// canUseBootSnapshot reports whether a Runtime configured by config can be
// initialized by restoring the process-wide default boot snapshot instead of
// running QuickJS's full JS_NewRuntime / JS_NewContext bootstrap.
func canUseBootSnapshot(config runtimeConfig) bool {
	if len(config.quickJSWasm) > 0 {
		return false
	}

	if config.memoryLimit < 0 || (config.memoryLimit > 0 && config.memoryLimit < minBootSnapMemoryLimit) {
		return false
	}

	if config.gcThreshold < 0 {
		return false
	}

	return true
}

// initFromBootSnapshot initializes a fresh Runtime from the cached process-wide
// default boot snapshot, capturing and caching it on the first call.
func (r *Runtime) initFromBootSnapshot() error {
	if bootSnap := defaultBootSnapshot.Load(); bootSnap != nil {
		return r.restoreSnapshot(bootSnap, true)
	}

	// Capture the module's pristine initial linear memory before QuickJS
	// writes to it so fresh restores can skip unmodified COW and zero pages.
	r.meta.captureFreshMem(r.instance, r.store)

	// Initialize with default limits so the captured boot snapshot is reusable
	// by every subsequent New() call regardless of this caller's limits.
	r.initializeRuntimeWithLimits(0, uint64(defaultMaxStackSize), 0)

	if bootSnap, err := r.captureBootSnapshot(); err == nil {
		defaultBootSnapshot.CompareAndSwap(nil, bootSnap)
	}

	r.applyRuntimeLimits()

	return nil
}

// captureBootSnapshot captures an immutable default boot snapshot from a
// freshly initialized Runtime, zeroing JSContext.time_origin (so
// performance.now() starts non-negative on every restored store) and recording
// JSContext.random_state's address so each restored Runtime receives a fresh
// PRNG seed.
func (r *Runtime) captureBootSnapshot() (*Snapshot, error) {
	// In QuickJS's wasm32 struct JSContext layout:
	//   double   time_origin;       // interruptCounterAddr - 16
	//   uint64_t random_state;      // interruptCounterAddr - 8
	//   int      interrupt_counter; // interruptCounterAddr
	icAddr := r.interruptCounterAddr
	if icAddr < 16 || uint64(icAddr) <= r.jsCtx || uint64(icAddr)-r.jsCtx >= 1024 {
		return nil, errors.New("unexpected JSContext interrupt counter layout")
	}

	snap, err := r.captureRawSnapshot()
	if err != nil {
		return nil, err
	}

	timeOriginAddr := icAddr - 16
	randomStateAddr := icAddr - 8

	memSize := uint32(snap.pages * wasmPageSize)
	if timeOriginAddr < snap.holeHigh || icAddr > memSize {
		return nil, errors.New("JSContext state falls outside snapshot heap")
	}

	holeSize := snap.holeHigh - snap.holeLow
	randOff := randomStateAddr - holeSize
	timeOff := timeOriginAddr - holeSize

	// Sanity check: QuickJS guarantees JSContext.random_state is non-zero.
	if binary.LittleEndian.Uint64(snap.memory[randOff:randOff+8]) == 0 {
		return nil, errors.New("unexpected zero JSContext.random_state")
	}

	// Reset time_origin to 0.0 so performance.now() in every restored store
	// (whose WASI monotonic clock starts at 0) is always >= 0.
	clear(snap.memory[timeOff : timeOff+8])
	snap.randomStateAddr = randomStateAddr
	snap.populateFreshSpans(r.meta)

	return snap, nil
}

// populateFreshSpans computes the sparse dirty spans of snap.memory relative
// to a freshly instantiated module's initial linear memory image.
func (s *Snapshot) populateFreshSpans(meta *moduleMeta) {
	if meta == nil {
		return
	}

	fresh := meta.fresh.Load()
	if fresh == nil || len(fresh.data) == 0 {
		return
	}

	size := uint32(s.pages * wasmPageSize)
	holeSize := s.holeHigh - s.holeLow

	var spans []memSpan

	appendRange := func(rangeStart, rangeEnd, memBase uint32) {
		var (
			inSpan    bool
			spanStart uint32
			memStart  uint32
		)

		flush := func(endMem uint32) {
			if !inSpan {
				return
			}

			spans = append(spans, memSpan{
				offset: spanStart,
				data:   s.memory[memStart:endMem],
			})
			inSpan = false
		}

		for off := rangeStart; off < rangeEnd; {
			chunkEnd := min((off&^uint32(freshSpanChunkSize-1))+freshSpanChunkSize, rangeEnd)
			chunkLen := chunkEnd - off
			memIdx := memBase + (off - rangeStart)
			chunk := s.memory[memIdx : memIdx+chunkLen]

			if chunkMatchesFresh(chunk, off, fresh.data) {
				flush(memIdx)
			} else if !inSpan {
				inSpan = true
				spanStart = off
				memStart = memIdx
			}

			off = chunkEnd
		}

		flush(memBase + (rangeEnd - rangeStart))
	}

	if s.holeLow > 0 {
		appendRange(0, s.holeLow, 0)
	}

	if s.holeHigh < size {
		appendRange(s.holeHigh, size, s.holeHigh-holeSize)
	}

	s.freshSpans = spans
	s.freshPages = fresh.pages
}

// chunkMatchesFresh reports whether chunk at linear memory offset `off` is
// identical to a fresh instance's initial memory (freshData for offsets below
// len(freshData), and zeros for grown pages beyond len(freshData)).
func chunkMatchesFresh(chunk []byte, off uint32, freshData []byte) bool {
	freshLen := uint32(len(freshData))
	if off >= freshLen {
		return isAllZero(chunk)
	}

	end := off + uint32(len(chunk))
	if end <= freshLen {
		return bytes.Equal(chunk, freshData[off:end])
	}

	split := freshLen - off

	return bytes.Equal(chunk[:split], freshData[off:]) && isAllZero(chunk[split:])
}

func isAllZero(b []byte) bool {
	for len(b) >= 8 {
		if binary.LittleEndian.Uint64(b) != 0 {
			return false
		}

		b = b[8:]
	}

	for _, v := range b {
		if v != 0 {
			return false
		}
	}

	return true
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
// reapplied. Restore fails if the runtime is closed or currently executing
// JavaScript, or if snap is empty or from a different wasm build.
//
// Restore also recovers a runtime that was interrupted (ErrInterrupted) or
// trapped (ErrWasmTrap): the snapshot replaces all of its memory, and the
// stack pointer is reset. Output it had buffered but not written is lost.
// If Restore fails, such a runtime stays unusable.
func (r *Runtime) Restore(snap *Snapshot) error {
	if r == nil || r.closed {
		return ErrRuntimeClosed
	}

	// A runtime that stopped mid-call can only run again once its memory
	// and stack pointer are those of the snapshot.
	dead := r.interrupt.err != nil
	if dead && (!r.stack.valid || snap == nil || snap.stackPointer == 0) {
		return r.interrupt.err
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

	if !dead && r.hasOutputOrFS() {
		if err := r.flushQJS(); err != nil {
			return err
		}
	}

	_ = r.closeExtensions()

	r.interrupt.disable()
	r.async.close()
	r.async = newAsyncQueue()
	r.registry.Clear()
	r.errSym = 0
	r.scopes = nil
	r.moduleNormalizer = nil
	r.moduleLoader = nil
	r.released.take()
	r.leaks = newLeakTracker(r.config)
	r.bulkStrs = r.bulkStrs[:0]
	r.bulkVals = r.bulkVals[:0]
	r.builders = r.builders[:0]
	r.resetAOTSlots()

	if r.filesystem != nil {
		r.filesystem.Reset()
	}

	if err := r.restoreSnapshot(snap, false); err != nil {
		return err
	}

	if err := r.installHooks(); err != nil {
		return err
	}

	return r.installExtensions()
}

// recoverable reports whether Restore can recover the runtime after an
// interruption or a trap.
func (r *Runtime) recoverable() bool {
	return !r.closed && r.stack.valid
}

// resolveWasmBytes returns the QuickJS wasm bytes and hash for config,
// validating compatibility with config.snapshot when set.
func resolveWasmBytes(config runtimeConfig) ([]byte, uint64, error) {
	if snap := config.snapshot; snap != nil {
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
// freshly instantiated runtime and for an existing runtime reset via Restore,
// which may have been interrupted or trapped mid-call.
func (r *Runtime) restoreSnapshot(snap *Snapshot, fresh bool) error {
	var mem *wasmtime.Memory
	if !fresh && r.mem != nil && r.mem.mem != nil {
		mem = r.mem.mem
	} else {
		mem = r.instance.GetExport(r.store, "memory").Memory()
	}

	curPages := mem.Size(r.store)
	if snap.pages > curPages {
		if _, err := mem.Grow(r.store, snap.pages-curPages); err != nil {
			return fmt.Errorf("failed to grow memory for snapshot (%d -> %d pages): %w", curPages, snap.pages, err)
		}
	}

	dst := mem.UnsafeData(r.store)

	size := int(snap.pages * wasmPageSize)
	if len(dst) < size {
		return fmt.Errorf("restored memory size %d is smaller than snapshot size %d", len(dst), size)
	}

	restoreSnapshotMemory(dst, snap, curPages, size, fresh)

	if err := r.resetRestoredStackPointer(snap, fresh); err != nil {
		return err
	}

	// The memory and stack pointer are now those of a runtime between
	// calls: one that was interrupted or trapped can run again.
	r.interrupt.err = nil
	if r.config.strictInterruption() {
		r.store.SetEpochDeadline(1)
	}

	r.mem = &wasmMemory{store: r.store, mem: mem, data: dst}
	r.scratch = scratch{base: snap.scratchBase}
	r.qjs = snap.qjs
	r.jsCtx = snap.jsCtx
	r.interruptFlagAddr = snap.interruptFlagAddr
	r.interruptCounterAddr = snap.interruptCounterAddr
	r.global = r.borrowValue(snap.globalRef)
	r.bindInterruptFlag()
	r.applyRuntimeLimits()

	return nil
}

func restoreSnapshotMemory(dst []byte, snap *Snapshot, curPages uint64, size int, fresh bool) {
	if fresh && len(snap.freshSpans) > 0 && curPages == snap.freshPages {
		for _, span := range snap.freshSpans {
			copy(dst[span.offset:], span.data)
		}
	} else {
		low, high := int(snap.holeLow), int(snap.holeHigh)
		copy(dst[:low], snap.memory[:low])
		copy(dst[high:size], snap.memory[low:])

		// Zero the unused stack, which a fresh instance has not used yet, and
		// any extra pages grown by a previous workload, so no data leaks
		// across Restore.
		if !fresh {
			clear(dst[low:high])
		}
	}

	if len(dst) > size {
		clear(dst[size:])
	}

	if snap.randomStateAddr != 0 {
		seed := rand.Uint64() //nolint:gosec // QuickJS Math.random() is a non-cryptographic xorshift64* PRNG
		if seed == 0 {
			seed = 1
		}

		binary.LittleEndian.PutUint64(dst[snap.randomStateAddr:snap.randomStateAddr+8], seed)
	}
}

func (r *Runtime) resetRestoredStackPointer(snap *Snapshot, fresh bool) error {
	if !r.stack.valid || snap.stackPointer == 0 {
		return nil
	}

	if fresh && snap.stackPointer == r.stack.initialSP {
		return nil
	}

	ptr := r.stackPointer()
	if ptr == nil {
		return nil
	}

	if err := ptr.Set(r.store, wasmtime.ValI32(int32(snap.stackPointer))); err != nil {
		return fmt.Errorf("failed to reset the stack pointer: %w", err)
	}

	return nil
}

// PoolOption configures a Pool.
type PoolOption func(*poolConfig)

type poolConfig struct {
	runtimeOpts   []Option
	setup         func(*Runtime) error
	maxActive     int
	snapshotReset bool
}

// WithRuntimeOptions passes Option values to every Runtime created by the Pool.
func WithRuntimeOptions(opts ...Option) PoolOption {
	return func(c *poolConfig) { c.runtimeOpts = append(c.runtimeOpts, opts...) }
}

// WithSetup configures a callback run on each newly created Runtime (and after
// each Restore when WithSnapshotReset is enabled), for example to register
// host globals or module systems.
func WithSetup(fn func(*Runtime) error) PoolOption {
	return func(c *poolConfig) { c.setup = fn }
}

// WithMaxActive limits how many runtimes a Pool may run concurrently. When
// the limit is reached, Do waits until a runtime is returned, its context is
// done, or the pool is closed. Zero or negative disables the limit.
func WithMaxActive(n int) PoolOption {
	return func(c *poolConfig) { c.maxActive = n }
}

// WithSnapshotReset resets each reused runtime in place from the Snapshot
// configured via WithRuntimeOptions(WithSnapshot(snap)) (and re-runs setup, if
// provided) before handing it to Do. This gives every Do call a clean, isolated
// JavaScript heap while still reusing Wasmtime stores and instances, including
// those of runtimes that were interrupted or trapped, which Runtime.Restore
// recovers. Requires WithSnapshot to be set in WithRuntimeOptions.
func WithSnapshotReset() PoolOption {
	return func(c *poolConfig) { c.snapshotReset = true }
}

// Pool runs JavaScript from several goroutines by handing each one a
// runtime of its own. Runtimes are created on demand and reused; up to size
// idle runtimes are kept.
type Pool struct {
	runtimeOpts   []Option
	snapshot      *Snapshot
	setup         func(*Runtime) error
	snapshotReset bool
	sem           chan struct{} // nil unless WithMaxActive was set
	done          chan struct{} // closed on Close

	mu     sync.Mutex
	idle   []*Runtime
	size   int
	closed bool
}

// NewPool returns a pool keeping up to size idle runtimes configured by opts.
func NewPool(size int, opts ...PoolOption) (*Pool, error) {
	if size <= 0 {
		return nil, fmt.Errorf("pool size must be positive, got %d", size)
	}

	var cfg poolConfig

	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	resolved := applyOptions(cfg.runtimeOpts)

	if cfg.snapshotReset && resolved.snapshot == nil {
		return nil, errors.New("WithSnapshotReset requires WithSnapshot to be set")
	}

	var sem chan struct{}
	if cfg.maxActive > 0 {
		sem = make(chan struct{}, cfg.maxActive)
	}

	return &Pool{
		runtimeOpts:   cfg.runtimeOpts,
		snapshot:      resolved.snapshot,
		setup:         cfg.setup,
		snapshotReset: cfg.snapshotReset,
		sem:           sem,
		done:          make(chan struct{}),
		size:          size,
	}, nil
}

// Do runs fn with ctx and a runtime that no other goroutine uses until fn
// returns. Values created in fn must not be used after it returns. The
// runtime is returned to the pool unless fn panics or the runtime was
// closed, or was interrupted or trapped in a pool without
// WithSnapshotReset, in which case it is discarded. Globals fn defines
// stay in the runtime for later calls of Do: only what setup defines is
// guaranteed to be there.
func (p *Pool) Do(ctx context.Context, fn func(ctx context.Context, rt *Runtime) error) (err error) {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("context done before the call: %w", context.Cause(ctx))
	}

	if p.sem != nil {
		if err := p.acquire(ctx); err != nil {
			return err
		}
		defer func() { <-p.sem }()
	}

	rt, err := p.get()
	if err != nil {
		return err
	}

	reuse := false
	defer func() { p.put(rt, reuse) }()

	err = fn(ctx, rt)
	reuse = true

	return err
}

// DoAs is like Do, returning a value of type T produced by fn.
func (p *Pool) DoAs[T any](ctx context.Context, fn func(ctx context.Context, rt *Runtime) (T, error)) (T, error) {
	var out T

	err := p.Do(ctx, func(ctx context.Context, rt *Runtime) error {
		var fnErr error

		out, fnErr = fn(ctx, rt)

		return fnErr
	})

	return out, err
}

// Close closes the idle runtimes. Runtimes in use are closed when their Do
// returns.
func (p *Pool) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()

		return nil
	}

	idle := p.idle
	p.idle, p.closed = nil, true
	close(p.done)
	p.mu.Unlock()

	errs := make([]error, 0, len(idle))
	for _, rt := range idle {
		errs = append(errs, rt.Close())
	}

	return errors.Join(errs...)
}

func (p *Pool) acquire(ctx context.Context) error {
	// Fast check: don't block if already closed.
	select {
	case <-p.done:
		return ErrPoolClosed
	default:
	}

	select {
	case p.sem <- struct{}{}:
		return nil
	case <-p.done:
		return ErrPoolClosed
	case <-ctx.Done():
		return fmt.Errorf("context done waiting for pool: %w", context.Cause(ctx))
	}
}

func (p *Pool) get() (*Runtime, error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()

		return nil, ErrPoolClosed
	}

	if n := len(p.idle); n > 0 {
		rt := p.idle[n-1]
		p.idle = p.idle[:n-1]
		p.mu.Unlock()

		if p.snapshotReset {
			if err := p.resetRuntime(rt); err != nil {
				_ = rt.Close()

				return nil, err
			}
		}

		return rt, nil
	}
	p.mu.Unlock()

	rt, err := New(p.runtimeOpts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create runtime: %w", err)
	}

	if p.setup != nil {
		if err := p.setup(rt); err != nil {
			_ = rt.Close()

			return nil, fmt.Errorf("pool setup failed: %w", err)
		}
	}

	return rt, nil
}

func (p *Pool) resetRuntime(rt *Runtime) error {
	if err := rt.Restore(p.snapshot); err != nil {
		return fmt.Errorf("failed to reset runtime from snapshot: %w", err)
	}

	if p.setup != nil {
		if err := p.setup(rt); err != nil {
			return fmt.Errorf("pool setup failed: %w", err)
		}
	}

	return nil
}

func (p *Pool) put(rt *Runtime, reuse bool) {
	if reuse && (rt.interruptErr() == nil || p.snapshotReset && rt.recoverable()) {
		p.mu.Lock()
		if !p.closed && len(p.idle) < p.size {
			p.idle = append(p.idle, rt)
			p.mu.Unlock()

			return
		}
		p.mu.Unlock()
	}

	_ = rt.Close()
}
