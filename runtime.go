package qngg

import (
	"context"
	_ "embed"
	"encoding/binary"
	"errors"
	"fmt"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/ironpark/qngg/internal/aotbridge"
	"github.com/ironpark/qngg/internal/wasifs"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

//go:embed internal/qjswasm/qjs.wasm
var wasmBytes []byte

// Runtime is a QuickJS runtime with its JavaScript context, running in its
// own WebAssembly instance. A Runtime is not safe for concurrent use; use a
// Pool to run JavaScript from several goroutines.
type Runtime struct {
	config     runtimeConfig
	store      *wasmtime.Store
	linker     *wasmtime.Linker
	aotLinker  *wasmtime.Linker
	instance   *wasmtime.Instance
	engine     *wasmtime.Engine
	funcs      [numExports]*wasmFunc
	mem        *wasmMemory
	filesystem *wasifs.WASI
	scratch    scratch
	interrupt  *interrupter
	aot        aotState
	// argument buffers for invoke, one per level of nested wasm calls
	callBufs  [][]wasmtime.ValRaw
	callDepth int
	// frames of Go functions called from wasm, one per level of nested calls
	frames               []*callFrame
	qjs                  uint64 // QJSRuntime*
	jsCtx                uint64 // JSContext*
	interruptFlagAddr    uint32 // wasm address of QJSRuntime.interrupt_flag
	interruptCounterAddr uint32 // wasm address of JSContext.interrupt_counter
	stack                cStack // the C stack, if the module exports it
	wasmHash             uint64 // hash of the wasm module bytes
	global               *Value
	errSym               uint64 // lazily created private Symbol for Go error Cause
	registry             *proxyRegistry
	released             *releaseQueue
	async                *asyncQueue
	scopes               []*Scope
	// contents of strings and values fetched in bulk, reused as stacks
	bulkStrs         []string
	bulkVals         []Value
	builders         []*objectBuilder // released, for reuse
	moduleNormalizer func(ctx context.Context, base, name string) (string, error)
	moduleLoader     func(ctx context.Context, name, attrType string) (string, error)
	extCleanups      []func() error
	leaks            *leakTracker // nil unless leak checking is on
	draining         bool         // freeing the released queue
	internalEval     bool         // bypasses user Transform for internal helpers
	closed           bool
}

// New creates a sandboxed JavaScript runtime configured by opts. With no
// options, it has no filesystem access, discards console output, has no heap
// limit beyond WebAssembly, and interrupts running scripts on context
// cancellation.
func New(opts ...Option) (runtime *Runtime, err error) {
	defer func() {
		if rerr := anyToError(recover()); rerr != nil {
			runtime.release()
			runtime = nil
			err = fmt.Errorf("failed to create QJS runtime: %w", rerr)
		}
	}()

	config := applyOptions(opts)

	if config.fs != nil && config.cwd != "" {
		return nil, errors.New("FS and Dir are mutually exclusive")
	}

	if config.maxAOTTableSlots < 0 {
		return nil, fmt.Errorf("negative MaxAOTTableSlots %d", config.maxAOTTableSlots)
	}

	if err := wasmtime.LoadError(); err != nil {
		return nil, fmt.Errorf("failed to load wasmtime: %w", err)
	}

	qjsBytes, hash, err := resolveWasmBytes(config)
	if err != nil {
		return nil, err
	}

	engine, module, err := getCompiledModule(
		config.strictInterruption(),
		config.disableBuildCache,
		config.cache,
		config.cacheDir,
		qjsBytes,
		hash,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create global compiled module: %w", err)
	}

	aotTableCap := config.maxAOTTableSlots
	if aotTableCap == 0 {
		aotTableCap = aotbridge.DefaultMaxTableSlots
	}

	runtime = &Runtime{
		config:    config,
		engine:    engine,
		wasmHash:  hash,
		interrupt: &interrupter{},
		aot:       aotState{cap: aotTableCap, gen: 1},
		registry:  newProxyRegistry(),
		released:  &releaseQueue{},
		async:     newAsyncQueue(),
		leaks:     newLeakTracker(config),
	}

	if err := runtime.instantiate(module); err != nil {
		runtime.release()

		return nil, err
	}

	if config.snapshot != nil {
		if err := runtime.restoreSnapshot(config.snapshot, true); err != nil {
			runtime.release()

			return nil, err
		}
	} else {
		runtime.initializeRuntime()
	}

	if err := runtime.installHooks(); err != nil {
		_ = runtime.Close()

		return nil, err
	}

	if err := runtime.installExtensions(); err != nil {
		_ = runtime.Close()

		return nil, err
	}

	return runtime, nil
}

// String returns a string representation of the runtime.
func (r *Runtime) String() string {
	return fmt.Sprintf("qngg.Runtime(%p)", r)
}

// SetModuleNormalizer sets a host callback that normalizes ES module
// specifiers (resolving `name` relative to `base`) before QuickJS looks up or
// loads the module. Passing nil restores QuickJS's default normalization.
// Returning an error matching fs.ErrNotExist falls back to default
// normalization; any other error is thrown into JavaScript.
func (r *Runtime) SetModuleNormalizer(fn func(ctx context.Context, base, name string) (string, error)) {
	if r == nil || r.closed {
		return
	}

	r.moduleNormalizer = fn
}

// SetModuleLoader sets a dynamic host ES module loader on the runtime,
// overriding Config.ModuleLoader while non-nil. attrType is "" for standard
// code imports and "json" for imports with `{ type: "json" }` (which must
// return raw JSON text and are parsed strictly as JSON). Passing nil restores
// Config.ModuleLoader (or default filesystem loading). Returning an error
// matching fs.ErrNotExist falls back to Config.ModuleLoader and then
// Config.CWD / Config.FS when configured.
func (r *Runtime) SetModuleLoader(fn func(ctx context.Context, name, attrType string) (string, error)) {
	if r == nil || r.closed {
		return
	}

	r.moduleLoader = fn
}

// MemoryUsage reports QuickJS heap statistics from JS_ComputeMemoryUsage.
type MemoryUsage struct {
	MallocSize       int64
	MallocLimit      int64
	MemoryUsedSize   int64
	MallocCount      int64
	MemoryUsedCount  int64
	AtomCount        int64
	StringCount      int64
	ObjectCount      int64
	PropertyCount    int64
	ArrayCount       int64
	BinaryObjectSize int64
}

// GC runs the QuickJS garbage collector. It is a no-op if the runtime is
// closed or was interrupted.
func (r *Runtime) GC() {
	if r == nil || r.interruptErr() != nil {
		return
	}

	r.call(xRunGC, r.jsCtx)
}

// MemoryUsage returns QuickJS memory usage statistics, or a zero MemoryUsage
// if the runtime is closed or was interrupted.
func (r *Runtime) MemoryUsage() MemoryUsage {
	if r == nil || r.interruptErr() != nil {
		return MemoryUsage{}
	}

	const numFields = 11

	buf := r.alloc(numFields * 8)
	defer r.drop(buf)

	r.call(xMemoryUsage, r.jsCtx, uint64(buf.ptr))
	view := r.view(buf.ptr, numFields*8)

	field := func(i int) int64 {
		return int64(binary.LittleEndian.Uint64(view[8*i:]))
	}

	return MemoryUsage{
		MallocSize:       field(0),
		MallocLimit:      field(1),
		MemoryUsedSize:   field(2),
		MallocCount:      field(3),
		MemoryUsedCount:  field(4),
		AtomCount:        field(5),
		StringCount:      field(6),
		ObjectCount:      field(7),
		PropertyCount:    field(8),
		ArrayCount:       field(9),
		BinaryObjectSize: field(10),
	}
}

// Close frees the runtime and everything it owns, including values that were
// not freed. Calling Close more than once is a no-op; using the runtime or
// its values afterwards fails with ErrRuntimeClosed. With leak checking on
// (see Config.LeakCheck), values that were not freed are reported with a
// *LeakError, which matches ErrLeakedValues, after closing the runtime.
func (r *Runtime) Close() (err error) {
	if r == nil || r.closed {
		return nil
	}

	extErr := r.closeExtensions()
	leakErr := r.leakError()

	// Flush any buffered stdio/file output before releasing the wasm store,
	// which reclaims the entire QuickJS linear memory heap at once without
	// walking and freeing individual JS objects.
	if r.qjs != 0 && r.interruptErr() == nil && r.hasOutputOrFS() {
		err = r.flushQJS()
	}

	r.qjs = 0
	r.errSym = 0
	r.scopes = nil
	r.closed = true
	r.moduleNormalizer = nil
	r.moduleLoader = nil
	r.interrupt.disable()
	r.async.close()
	r.release()
	r.registry.Clear()
	r.mem = nil

	return errors.Join(extErr, err, leakErr)
}

func (r *Runtime) installExtensions() error {
	for _, setup := range r.config.extensions {
		cleanup, err := setup(r)
		if err != nil {
			_ = r.closeExtensions()

			return err
		}

		if cleanup != nil {
			r.extCleanups = append(r.extCleanups, cleanup)
		}
	}

	return nil
}

func (r *Runtime) closeExtensions() error {
	cleanups := r.extCleanups
	r.extCleanups = nil

	if len(cleanups) == 0 {
		return nil
	}

	var errs []error

	for _, fn := range slices.Backward(cleanups) {
		if err := fn(); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

// hasOutputOrFS reports whether the runtime has any output stream or
// filesystem that could hold buffered C stdio writes.
func (r *Runtime) hasOutputOrFS() bool {
	return r.config.stdout != nil || r.config.stderr != nil || r.config.cwd != "" || r.config.fs != nil
}

// flushQJS flushes buffered C stdio and file streams in the wasm instance.
func (r *Runtime) flushQJS() (err error) {
	defer func() {
		if rerr := anyToError(recover()); rerr != nil {
			err = fmt.Errorf("failed to flush QJS runtime: %w", rerr)
		}
	}()

	r.call(xFlush)

	return nil
}

// initializeRuntime sets up the runtime components after module instantiation.
func (r *Runtime) initializeRuntime() {
	r.mem = &wasmMemory{store: r.store, mem: r.instance.GetExport(r.store, "memory").Memory()}
	r.scratch.base = uint32(r.malloc(scratchSize))

	stackSize := r.config.stackSizeArg()
	if stackSize == 0 {
		stackSize = uint64(defaultMaxStackSize)
	}

	r.qjs = r.call(
		xNewQJS,
		uint64(r.config.memoryLimit),
		stackSize,
		uint64(r.config.gcThreshold),
	)
	r.jsCtx = r.call(xGetContext, r.qjs)
	r.interruptFlagAddr = uint32(r.call(xGetInterruptFlag, r.qjs))
	r.interruptCounterAddr = uint32(r.call(xGetInterruptCounter, r.qjs))
	r.global = r.borrowValue(r.call(xGetGlobalObject, r.jsCtx))
	r.bindInterruptFlag()
}

// bindInterruptFlag points the interrupter at QJSRuntime.interrupt_flag and
// the JSContext's interrupt counter inside linear memory. Because the engine
// is configured with SetMemoryMayMove(false), the base address remains fixed
// across memory.grow for the store's lifetime.
func (r *Runtime) bindInterruptFlag() {
	if r.config.disableInterruption() || r.config.strictInterruption() ||
		r.interruptFlagAddr == 0 || r.interruptCounterAddr == 0 {
		r.interrupt.setFlag(nil, nil)

		return
	}

	flag := r.view(r.interruptFlagAddr, 4)
	counter := r.view(r.interruptCounterAddr, 4)
	r.interrupt.setFlag(
		(*atomic.Uint32)(unsafe.Pointer(&flag[0])),
		(*atomic.Int32)(unsafe.Pointer(&counter[0])),
	)
}

// interrupter tracks the context of the current call and stops running
// wasm when it is done. It is kept apart from Runtime so the store's epoch
// callback does not keep the runtime alive.
type interrupter struct {
	ctx context.Context // of the outermost call into wasm, nil outside calls
	err error           // why wasm was interrupted; sticky

	mu      sync.Mutex
	flag    *atomic.Uint32 // &QJSRuntime.interrupt_flag in linear memory (fast mode)
	counter *atomic.Int32  // &JSContext.interrupt_counter in linear memory (fast mode)
	active  bool           // whether an outermost wasm call is running

	// watched is the context whose cancellation triggers interruption.
	// It stays registered after the call, since callers tend to reuse a
	// context for several calls; stale callbacks are ignored via watched/active.
	watched     context.Context
	stopWatched func() bool
}

func (in *interrupter) setFlag(flag *atomic.Uint32, counter *atomic.Int32) {
	in.mu.Lock()
	defer in.mu.Unlock()

	in.flag, in.counter = flag, counter

	if flag != nil {
		flag.Store(0)
	}
}

// check runs whenever the engine epoch passes the store's deadline: on any
// watched context being done, in any runtime of the engine.
func (in *interrupter) check() (uint64, error) {
	if in.ctx != nil && in.ctx.Err() != nil {
		in.err = fmt.Errorf("%w: %w", ErrInterrupted, context.Cause(in.ctx))

		return 0, in.err
	}

	return 1, nil
}

// watch makes the cancellation of ctx interrupt wasm.
func (in *interrupter) watch(ctx context.Context, engine *wasmtime.Engine, strict bool) {
	in.mu.Lock()
	defer in.mu.Unlock()

	in.active = true

	if ctx.Done() == nil {
		in.unwatchLocked()

		if in.flag != nil {
			in.flag.Store(0)
		}

		return
	}

	if ctx == in.watched {
		if in.flag != nil {
			in.flag.Store(0)
		}

		return
	}

	in.unwatchLocked()

	if in.flag != nil {
		in.flag.Store(0)
	}

	in.watched = ctx

	if strict {
		in.stopWatched = context.AfterFunc(ctx, engine.IncrementEpoch)

		return
	}

	in.stopWatched = context.AfterFunc(ctx, func() { in.raise(ctx) })
}

// interruptRepeat is how often raise makes QuickJS check the interrupt flag
// again until the interrupted call returns.
const interruptRepeat = time.Millisecond

// raise sets the interrupt flag if the call governed by ctx is running, and
// makes QuickJS's next interrupt check look at it: QuickJS consults its
// interrupt handler only every 10000 checks, which takes long when each
// check is a long built-in call. Wasm decrements the counter without
// atomics, so a store can be lost in a race; raise repeats it until the call
// ends.
func (in *interrupter) raise(ctx context.Context) {
	in.mu.Lock()
	defer in.mu.Unlock()

	if in.flag == nil || in.watched != ctx || !in.active {
		return
	}

	in.flag.Store(1)

	if in.counter != nil {
		in.counter.Store(0)
		time.AfterFunc(interruptRepeat, func() { in.raise(ctx) })
	}
}

func (in *interrupter) endCall() {
	in.mu.Lock()
	defer in.mu.Unlock()

	in.active = false
}

func (in *interrupter) flagTriggered() bool {
	in.mu.Lock()
	defer in.mu.Unlock()

	return in.flag != nil && in.flag.Load() != 0
}

func (in *interrupter) unwatchLocked() {
	if in.stopWatched != nil {
		in.stopWatched()
	}

	in.watched, in.stopWatched = nil, nil
}

// disable detaches the interrupt flag before the wasm store is closed so an
// in-flight AfterFunc callback can never write to freed linear memory.
func (in *interrupter) disable() {
	in.mu.Lock()
	defer in.mu.Unlock()

	in.active = false
	in.unwatchLocked()
	in.flag, in.counter = nil, nil
}

// enter starts a call governed by ctx; the caller must defer exit. Calls
// made while wasm is already running, from Go functions called by
// JavaScript, stay governed by the outer call's context.
func (r *Runtime) enter(ctx context.Context) error {
	if err := r.interruptErr(); err != nil {
		return err
	}

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("context done before the call: %w", context.Cause(ctx))
	}

	if r.callDepth == 0 {
		r.interrupt.ctx = ctx

		if !r.config.disableInterruption() {
			r.interrupt.watch(ctx, r.engine, r.config.strictInterruption())
		}
	}

	return nil
}

// exit ends a call started by enter.
func (r *Runtime) exit() {
	if r.callDepth == 0 {
		r.interrupt.endCall()
		r.interrupt.ctx = nil
	}
}

// checkInterrupted reports whether the runtime is closed, already interrupted,
// or whose active call context was canceled under fast interruption.
func (r *Runtime) checkInterrupted() error {
	if err := r.interruptErr(); err != nil {
		return err
	}

	if !r.config.disableInterruption() && !r.config.strictInterruption() &&
		r.interrupt.ctx != nil && r.interrupt.ctx.Err() != nil {
		r.interrupt.err = fmt.Errorf("%w: %w", ErrInterrupted, context.Cause(r.interrupt.ctx))

		return r.interrupt.err
	}

	return nil
}

// interruptErr reports why the runtime can no longer run wasm: it is closed,
// or a call was interrupted or trapped. It returns nil otherwise.
func (r *Runtime) interruptErr() error {
	if r.closed {
		return ErrRuntimeClosed
	}

	return r.interrupt.err
}

// recoverInterrupt turns the panic of a wasm call that failed because the
// runtime is closed or was interrupted into an error. Other panics
// propagate. It must be deferred directly.
func recoverInterrupt(r *Runtime, err *error) {
	rec := recover()
	if rec == nil {
		return
	}

	if ierr := r.interruptErr(); ierr != nil {
		*err = ierr

		return
	}

	panic(rec)
}

// invoke calls `f` with raw wasm arguments: every value is passed as a
// uint64 holding the little-endian bits of the wasm value. It returns the
// first result encoded the same way.
func (r *Runtime) invoke(f *wasmFunc, args ...uint64) (uint64, error) {
	if err := r.interruptErr(); err != nil {
		return 0, err
	}

	// Values released from other goroutines are freed before the next
	// outermost call, the one point every use of the runtime goes through.
	if r.callDepth == 0 && !r.draining && r.released.pending.Load() {
		r.freeReleased()
	}

	// Calls nest when JavaScript calls back into Go, so each nesting level
	// gets its own reusable buffer.
	if r.callDepth == len(r.callBufs) {
		r.callBufs = append(r.callBufs, nil)
	}

	n := max(f.slots, len(args))
	if len(r.callBufs[r.callDepth]) < n {
		r.callBufs[r.callDepth] = make([]wasmtime.ValRaw, max(n, 8))
	}

	vals := r.callBufs[r.callDepth][:n]
	clear(vals)

	for i, arg := range args {
		vals[i] = wasmtime.ValRawI64(int64(arg))
	}

	r.callDepth++
	defer func() { r.callDepth-- }()

	if err := f.fn.CallUnchecked(r.store, vals); err != nil {
		if ierr := r.interruptErr(); ierr != nil {
			return 0, ierr
		}

		// A trap unwinds wasm without running the C code that keeps the
		// QuickJS heap and the C stack pointer consistent, so no later
		// call may run in this instance.
		r.interrupt.err = fmt.Errorf("%w: %w", ErrWasmTrap, err)

		return 0, r.interrupt.err
	}

	if !f.hasResult {
		return 0, nil
	}

	result := uint64(vals[0].I64())
	if f.result32 {
		result = uint64(uint32(result))
	}

	return result, nil
}

// call invokes the wasm export x. It panics if the call fails, which only
// happens when the runtime is closed, interrupted or trapped, or on a bug.
func (r *Runtime) call(x export, args ...uint64) uint64 {
	result, err := r.invoke(r.export(x), args...)
	if err != nil {
		if errors.Is(err, ErrRuntimeClosed) || errors.Is(err, ErrInterrupted) || errors.Is(err, ErrWasmTrap) {
			panic(err)
		}

		panic(fmt.Errorf("failed to call %s: %w\nstack: %s", x, err, debug.Stack()))
	}

	return result
}

// malloc allocates size bytes of wasm memory.
func (r *Runtime) malloc(size uint64) uint64 {
	return r.call(xMalloc, size)
}

// free releases wasm memory from malloc or a C helper. It is a no-op once
// the runtime is closed or interrupted: the memory goes with it.
func (r *Runtime) free(ptr uint64) {
	if ptr == 0 || r.interruptErr() != nil {
		return
	}

	r.call(xFree, ptr)
}

// freeValue releases a reference to a JS value. Like free, it is a no-op
// once the runtime is closed or interrupted.
func (r *Runtime) freeValue(raw uint64) {
	if !hasRefCount(raw) || r.interruptErr() != nil {
		return
	}

	r.call(xFreeValue, r.jsCtx, raw)
}

// dupValue returns a new reference to a JS value.
func (r *Runtime) dupValue(raw uint64) uint64 {
	if !hasRefCount(raw) {
		return raw
	}

	return r.call(xCloneValue, r.jsCtx, raw)
}

// releaseQueue collects references to JS values whose Go owners were
// garbage collected. Cleanups run on another goroutine, where the runtime
// cannot be used, so the runtime frees them on its next call instead. It
// does not reference the runtime, which can then be collected too.
type releaseQueue struct {
	pending atomic.Bool // refs is not empty; checked without locking

	mu   sync.Mutex
	refs []uint64
}

func (q *releaseQueue) add(raw uint64) {
	q.mu.Lock()
	q.refs = append(q.refs, raw)
	q.pending.Store(true)
	q.mu.Unlock()
}

func (q *releaseQueue) take() []uint64 {
	q.mu.Lock()
	refs := q.refs
	q.refs = nil
	q.pending.Store(false)
	q.mu.Unlock()

	return refs
}

// freeReleased frees the values queued by Value.freeWhenCollected.
func (r *Runtime) freeReleased() {
	r.draining = true
	defer func() { r.draining = false }()

	for _, raw := range r.released.take() {
		r.freeValue(raw)
	}
}

// newValue wraps a JS value the caller owns.
func (r *Runtime) newValue(raw uint64) *Value {
	v := &Value{rt: r, ref: raw}
	if r.leaks != nil {
		r.leaks.track(v)
	}

	r.trackInScope(v)

	return v
}

// borrowValue wraps a JS value owned by someone else, such as the arguments
// of a Go function called from JavaScript.
func (r *Runtime) borrowValue(raw uint64) *Value {
	return &Value{rt: r, ref: raw, borrowed: true}
}

// result turns the result of a C call returning a JS value into a Value, or
// into the pending exception if the call threw.
func (r *Runtime) result(raw uint64) (*Value, error) {
	if tagOf(raw) == tagException {
		return nil, r.takeException()
	}

	return r.newValue(raw), nil
}

// status turns the int result of a C call that returns -1 on exception into
// a bool, or into the pending exception.
func (r *Runtime) status(res uint64) (bool, error) {
	if int32(res) < 0 {
		return false, r.takeException()
	}

	return int32(res) != 0, nil
}

// takeException clears the pending exception and returns it as an error.
func (r *Runtime) takeException() error {
	if r.interrupt.flagTriggered() {
		if err := r.checkInterrupted(); err != nil {
			return err
		}
	}

	exc := r.newValue(r.call(xGetException, r.jsCtx))
	defer exc.Free()

	return exc.toError()
}

// clearException discards a pending exception, if any.
func (r *Runtime) clearException() {
	if uint32(r.call(xHasException, r.jsCtx)) != 0 {
		r.freeValue(r.call(xGetException, r.jsCtx))
	}
}
