package qngg

import (
	"context"
	_ "embed"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"runtime/debug"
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

// Config configures a Runtime. The zero value is a sandboxed runtime: no
// filesystem, no output, no resource limits beyond those of WebAssembly, and
// interruptible calls.
type Config struct {
	// CWD is a host directory exposed to JavaScript as "/", used for module
	// loading, EvalFile and the qjs:std/qjs:os file APIs. Empty means
	// JavaScript has no filesystem access at all. The directory is read-only
	// unless WritableCWD is set.
	CWD string
	// WritableCWD lets JavaScript create, modify and delete files under CWD.
	WritableCWD bool

	// FS exposes a filesystem to JavaScript as "/", including module
	// loading and qjs:std/qjs:os file APIs. FS and CWD are mutually exclusive.
	// Nil leaves filesystem access controlled by CWD. Symbolic links are not
	// supported through FS. The caller owns FS; closing a runtime only closes
	// file handles opened by that runtime.
	// Use AdaptFS to wrap a backend such as afero.Fs.
	FS FS
	// WritableFS allows JavaScript to modify FS. The default is read-only,
	// and the backend's own permissions still apply.
	WritableFS bool

	// Transform, if set, rewrites source code before it is compiled: the
	// code passed to Eval, Compile and LoadModule, the files EvalFile,
	// CompileFile and LoadModuleFile load, and the modules JavaScript
	// imports, except JSON modules and imports with a type attribute. It
	// gets the name of the code, the module name for imports, and returns
	// the JavaScript to compile instead, or src to keep it. A returned
	// error is thrown, as one from a Go function is; return an *Error named
	// "SyntaxError" to throw a SyntaxError. Transform runs on the runtime's
	// goroutine and must not use the runtime.
	//
	// Imports also find modules by TypeScript's rules: "./a" and "./a.js"
	// find ./a.ts when there is no JavaScript file. The typescript package
	// provides a Transform that compiles TypeScript.
	Transform func(name, src string) (string, error)

	// ModuleLoader, if set, resolves JavaScript module imports before falling
	// back to Config.FS or Config.CWD. It receives the active call's context
	// and the imported module specifier, and returns the module's source code
	// (which is still passed through Transform if configured).
	//
	// Returning an error matching fs.ErrNotExist falls back to the filesystem
	// loader when Config.CWD or Config.FS is configured; any other error is
	// thrown into JavaScript. ModuleLoader runs on the runtime's goroutine and
	// must not use the runtime.
	ModuleLoader func(ctx context.Context, name string) (string, error)

	// Stdout and Stderr receive console.log/console.error and std.out/std.err
	// output. Nil discards it.
	Stdout io.Writer
	Stderr io.Writer

	// MemoryLimit and GCThreshold configure the QuickJS heap limit and GC
	// trigger threshold, in bytes. Zero keeps the QuickJS default, which for
	// MemoryLimit is no heap limit: the 4 GiB of WebAssembly.
	//
	// An allocation over MemoryLimit throws InternalError "out of memory",
	// which QuickJS-NG does not let try/catch catch: the call fails with an
	// *Error named "InternalError", and the runtime stays usable once the
	// values are freed. (A promise executor still turns it into a
	// rejection, and when even the error cannot be allocated, null is
	// thrown, which JavaScript can catch.) A limit also bounds the data, and
	// so the time, of a single built-in call, which the default interruption
	// cannot stop (see StrictInterruption).
	MemoryLimit int
	GCThreshold int

	// MaxStackSize is the QuickJS stack limit in bytes: recursion deeper
	// than it throws a catchable RangeError ("Maximum call stack size
	// exceeded", or a SyntaxError from the parser). Zero or less selects
	// the default, which is sized from the native stack Wasmtime lets wasm
	// use (half the OS thread stack, at most 2 MiB): 96 KiB, about 290
	// levels of plain JavaScript recursion, with the 8 MiB thread stacks
	// Linux and macOS have by default (ulimit -s), and 48 KiB on Windows.
	// At the default, every recursion QuickJS checks, including deeply
	// nested source code and JSON, throws before it can exhaust the native
	// stack. Values above 224 KiB, the C stack linked into the QuickJS
	// module less a safety margin, are clamped to it. Values above the
	// default allow deeper JavaScript recursion, but then deeply nested
	// source code or JSON can exhaust the native stack first, which fails
	// the call with ErrWasmTrap instead.
	MaxStackSize int

	// DisableInterruption disables context interruption while JavaScript is
	// running. Contexts passed to calls are then only checked before the call
	// starts, so a runaway script can no longer be stopped. Mutually exclusive
	// with StrictInterruption.
	DisableInterruption bool

	// StrictInterruption uses Wasmtime epoch interruption instead of QuickJS's
	// built-in interrupt handler. This adds ~20-30% overhead to compute-heavy
	// JavaScript, but can also interrupt long-running native C built-ins
	// (such as huge JSON or sort calls) in addition to JavaScript loops,
	// recursion, RegExp, timers, and async Go calls. Mutually exclusive with
	// DisableInterruption.
	//
	// The default interruption stops JavaScript at its next bytecode branch
	// or call, so it is late by the rest of the built-in call running when
	// the context is done: seconds for a search in, or JSON.stringify of, a
	// string of hundreds of megabytes, and as long as a quadratic search of
	// a short string takes (MemoryLimit bounds only the former). Set
	// StrictInterruption when a deadline must hold for untrusted code.
	StrictInterruption bool

	// CacheDir is a directory where the compiled QuickJS module is cached
	// across processes. Empty disables the on-disk cache.
	CacheDir string
	// DisableBuildCache recompiles the QuickJS module instead of reusing the
	// in-memory compilation of earlier runtimes.
	DisableBuildCache bool

	// LeakCheck records where each value is created, so that values that
	// are never freed can be found: UnfreedValues lists them, and Close
	// reports them with a *LeakError. It slows down creating values, so it
	// is meant for tests and debugging; setting the QNGG_LEAKCHECK
	// environment variable turns it on for every runtime.
	LeakCheck bool

	// Snapshot, if set, restores the new runtime from a previously captured
	// Runtime.Snapshot instead of initializing a fresh JavaScript context.
	// CWD, FS, Stdout, Stderr, Transform, ModuleLoader, DisableInterruption,
	// LeakCheck, and any non-zero MemoryLimit, MaxStackSize, or GCThreshold
	// apply to the restored runtime independently of the runtime the snapshot
	// was taken from.
	Snapshot *Snapshot

	// MaxAOTTableSlots limits the number of dynamic __indirect_function_table
	// slots that shared-memory AOT modules may allocate in this runtime.
	// Zero selects the default (16,384 slots); negative values fail New.
	MaxAOTTableSlots int

	// quickJSWasm replaces the embedded QuickJS build, for tests.
	quickJSWasm []byte
}

// Runtime is a QuickJS runtime with its JavaScript context, running in its
// own WebAssembly instance. A Runtime is not safe for concurrent use; use a
// Pool to run JavaScript from several goroutines.
type Runtime struct {
	config     Config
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
	registry             *proxyRegistry
	released             *releaseQueue
	async                *asyncQueue
	// contents of strings and values fetched in bulk, reused as stacks
	bulkStrs         []string
	bulkVals         []Value
	builders         []*objectBuilder // released, for reuse
	moduleNormalizer func(ctx context.Context, base, name string) (string, error)
	moduleLoader     func(ctx context.Context, name, attrType string) (string, error)
	leaks            *leakTracker // nil unless leak checking is on
	draining         bool         // freeing the released queue
	closed           bool
}

// New creates a runtime.
func New(config Config) (runtime *Runtime, err error) {
	defer func() {
		if rerr := anyToError(recover()); rerr != nil {
			runtime.release()
			runtime = nil
			err = fmt.Errorf("failed to create QJS runtime: %w", rerr)
		}
	}()

	if config.FS != nil && config.CWD != "" {
		return nil, errors.New("FS and CWD are mutually exclusive")
	}

	if config.DisableInterruption && config.StrictInterruption {
		return nil, errors.New("DisableInterruption and StrictInterruption are mutually exclusive")
	}

	if config.MaxAOTTableSlots < 0 {
		return nil, fmt.Errorf("negative MaxAOTTableSlots %d", config.MaxAOTTableSlots)
	}

	if err := wasmtime.LoadError(); err != nil {
		return nil, fmt.Errorf("failed to load wasmtime: %w", err)
	}

	qjsBytes, hash, err := resolveWasmBytes(config)
	if err != nil {
		return nil, err
	}

	engine, module, err := getCompiledModule(
		config.StrictInterruption,
		config.DisableBuildCache,
		config.CacheDir,
		qjsBytes,
		hash,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create global compiled module: %w", err)
	}

	aotTableCap := config.MaxAOTTableSlots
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

	if config.Snapshot != nil {
		if err := runtime.restoreSnapshot(config.Snapshot, true); err != nil {
			runtime.release()

			return nil, err
		}
	} else {
		runtime.initializeRuntime()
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

	leakErr := r.leakError()

	// Flush any buffered stdio/file output before releasing the wasm store,
	// which reclaims the entire QuickJS linear memory heap at once without
	// walking and freeing individual JS objects.
	if r.qjs != 0 && r.interruptErr() == nil && r.hasOutputOrFS() {
		err = r.flushQJS()
	}

	r.qjs = 0
	r.closed = true
	r.moduleNormalizer = nil
	r.moduleLoader = nil
	r.interrupt.disable()
	r.async.close()
	r.release()
	r.registry.Clear()
	r.mem = nil

	return errors.Join(err, leakErr)
}

// hasOutputOrFS reports whether the runtime has any output stream or
// filesystem that could hold buffered C stdio writes.
func (r *Runtime) hasOutputOrFS() bool {
	return r.config.Stdout != nil || r.config.Stderr != nil || r.config.CWD != "" || r.config.FS != nil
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
		uint64(r.config.MemoryLimit),
		stackSize,
		uint64(r.config.GCThreshold),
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
	if r.config.DisableInterruption || r.config.StrictInterruption ||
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

		if !r.config.DisableInterruption {
			r.interrupt.watch(ctx, r.engine, r.config.StrictInterruption)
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

	if !r.config.DisableInterruption && !r.config.StrictInterruption &&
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

// stackSizeArg returns MaxStackSize as the size_t argument of New_QJS and
// QJS_Configure: 0 when it is not set, and saturated to 32 bits, since the
// C side clamps it to the stack that exists.
func (c *Config) stackSizeArg() uint64 {
	if c.MaxStackSize <= 0 {
		return 0
	}

	return min(uint64(c.MaxStackSize), math.MaxUint32)
}
