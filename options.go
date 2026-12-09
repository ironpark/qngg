package qngg

import (
	"context"
	"io"
	"math"
	"time"
)

// InterruptionMode controls how context cancellation stops running JavaScript.
type InterruptionMode uint8

const (
	// InterruptDefault uses QuickJS's built-in interrupt handler, which stops
	// JavaScript at the next bytecode branch, call, or loop backedge with
	// minimal runtime overhead.
	InterruptDefault InterruptionMode = iota
	// InterruptStrict uses Wasmtime epoch interruption instead of QuickJS's
	// built-in interrupt handler. This adds ~20-30% overhead to compute-heavy
	// JavaScript, but can also interrupt long-running native C built-ins (such
	// as huge JSON or sort calls) in addition to JavaScript loops, recursion,
	// RegExp, timers, and async Go calls.
	InterruptStrict
	// InterruptDisabled disables interruption while JavaScript is running.
	// Contexts passed to calls are only checked before the call starts, so a
	// runaway script cannot be stopped.
	InterruptDisabled
)

// Option configures a Runtime created by New or Snapshot.New.
type Option func(*runtimeConfig)

type runtimeConfig struct {
	cwd               string
	writableCWD       bool
	fs                FS
	writableFS        bool
	transform         func(name, src string) (string, error)
	moduleLoader      func(ctx context.Context, name string) (string, error)
	stdout            io.Writer
	stderr            io.Writer
	memoryLimit       int
	gcThreshold       int
	maxStackSize      int
	interruption      InterruptionMode
	cache             Cache
	cacheDir          string
	disableBuildCache bool
	leakCheck         bool
	snapshot          *Snapshot
	maxAOTTableSlots  int
	fieldNameMapper   FieldNameMapper
	consoleHandler    ConsoleHandler
	timeSource        func() time.Time
	randSource        func() float64
	extensions        []func(rt *Runtime) (func() error, error)
	quickJSWasm       []byte // replaces embedded QuickJS build, for tests
}

func applyOptions(opts []Option) runtimeConfig {
	var cfg runtimeConfig

	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	return cfg
}

func (c *runtimeConfig) disableInterruption() bool {
	return c.interruption == InterruptDisabled
}

func (c *runtimeConfig) strictInterruption() bool {
	return c.interruption == InterruptStrict
}

// stackSizeArg returns maxStackSize as the size_t argument of New_QJS and
// QJS_Configure: 0 when unset, and saturated to 32 bits, since the C side
// clamps it to the stack that exists.
func (c *runtimeConfig) stackSizeArg() uint64 {
	if c.maxStackSize <= 0 {
		return 0
	}

	return min(uint64(c.maxStackSize), math.MaxUint32)
}

// WithDir exposes a host directory to JavaScript as "/" in read-only mode for
// module loading, EvalFile, and the qjs:std/qjs:os file APIs. Mutually
// exclusive with WithFS and WithWritableFS.
func WithDir(dir string) Option {
	return func(c *runtimeConfig) {
		c.cwd = dir
		c.writableCWD = false
	}
}

// WithWritableDir exposes a host directory to JavaScript as "/" with write
// access (create, modify, delete files under dir). Mutually exclusive with
// WithFS and WithWritableFS.
func WithWritableDir(dir string) Option {
	return func(c *runtimeConfig) {
		c.cwd = dir
		c.writableCWD = true
	}
}

// WithFS exposes a virtual filesystem to JavaScript as "/" in read-only mode.
// Mutually exclusive with WithDir and WithWritableDir. Use AdaptFS to wrap a
// backend such as afero.Fs.
func WithFS(fsys FS) Option {
	return func(c *runtimeConfig) {
		c.fs = fsys
		c.writableFS = false
	}
}

// WithWritableFS exposes a virtual filesystem to JavaScript as "/" with write
// access (the backend's own permissions still apply). Mutually exclusive with
// WithDir and WithWritableDir.
func WithWritableFS(fsys FS) Option {
	return func(c *runtimeConfig) {
		c.fs = fsys
		c.writableFS = true
	}
}

// WithTransform installs a source transform called before compilation for
// Eval, Compile, LoadModule, EvalFile, CompileFile, LoadModuleFile, and
// imported modules (except JSON modules and imports with a type attribute).
// Returning src unchanged keeps the original source. Returned errors are thrown
// into JavaScript. The callback runs on the runtime's goroutine and must not
// use the runtime.
func WithTransform(fn func(name, src string) (string, error)) Option {
	return func(c *runtimeConfig) { c.transform = fn }
}

// WithModuleLoader resolves JavaScript module imports before falling back to
// WithFS or WithDir. Returning an error matching fs.ErrNotExist falls back to
// the configured filesystem; any other error is thrown into JavaScript. The
// callback runs on the runtime's goroutine and must not use the runtime.
func WithModuleLoader(fn func(ctx context.Context, name string) (string, error)) Option {
	return func(c *runtimeConfig) { c.moduleLoader = fn }
}

// WithStdout routes console.log and std.out output to w. Nil discards output.
func WithStdout(w io.Writer) Option {
	return func(c *runtimeConfig) { c.stdout = w }
}

// WithStderr routes console.error and std.err output to w. Nil discards output.
func WithStderr(w io.Writer) Option {
	return func(c *runtimeConfig) { c.stderr = w }
}

// WithMemoryLimit sets the QuickJS heap limit in bytes. Zero keeps the QuickJS
// default (no heap limit beyond WebAssembly's 4 GiB).
func WithMemoryLimit(bytes int) Option {
	return func(c *runtimeConfig) { c.memoryLimit = bytes }
}

// WithGCThreshold sets the QuickJS garbage collection trigger threshold in
// bytes. Zero keeps the QuickJS default.
func WithGCThreshold(bytes int) Option {
	return func(c *runtimeConfig) { c.gcThreshold = bytes }
}

// WithMaxStackSize sets the QuickJS call stack limit in bytes. Zero or less
// selects the safe default derived from the OS thread stack size.
func WithMaxStackSize(bytes int) Option {
	return func(c *runtimeConfig) { c.maxStackSize = bytes }
}

// WithInterruption configures how context cancellation stops running
// JavaScript. The default is InterruptDefault.
func WithInterruption(mode InterruptionMode) Option {
	return func(c *runtimeConfig) { c.interruption = mode }
}

// WithCache configures a shared Cache for compiled WebAssembly native code.
// It is used for the QuickJS Wasm module and is automatically inherited by aot
// compilation (aot.EnableTierUp, aot.EvalBaseline, aot.Load) on this runtime
// unless overridden in the aot config. Takes precedence over WithCacheDir.
// Use NewMemoryCache for an in-memory LRU cache or NewDirCache for on-disk
// persistence.
func WithCache(cache Cache) Option {
	return func(c *runtimeConfig) { c.cache = cache }
}

// WithCacheDir caches the compiled QuickJS WebAssembly module across processes
// in dir. Empty disables the on-disk cache. For a shared Cache covering both
// QuickJS and AOT compilation, prefer WithCache(NewDirCache(dir)).
func WithCacheDir(dir string) Option {
	return func(c *runtimeConfig) { c.cacheDir = dir }
}

// WithDisableBuildCache recompiles the QuickJS WebAssembly module instead of
// reusing the in-memory compilation cached from earlier runtimes.
func WithDisableBuildCache() Option {
	return func(c *runtimeConfig) { c.disableBuildCache = true }
}

// WithLeakCheck records where each Value is created so that values never freed
// can be inspected via Runtime.UnfreedValues and reported by Runtime.Close as a
// *LeakError. Setting the QNGG_LEAKCHECK environment variable also enables it.
func WithLeakCheck() Option {
	return func(c *runtimeConfig) { c.leakCheck = true }
}

// WithSnapshot restores the new runtime from a previously captured Snapshot
// instead of initializing a fresh JavaScript context.
func WithSnapshot(snap *Snapshot) Option {
	return func(c *runtimeConfig) { c.snapshot = snap }
}

// WithMaxAOTTableSlots limits the number of dynamic __indirect_function_table
// slots that shared-memory AOT modules may allocate in this runtime. Zero
// selects the default (16,384 slots); negative values fail New.
func WithMaxAOTTableSlots(slots int) Option {
	return func(c *runtimeConfig) { c.maxAOTTableSlots = slots }
}

// WithFieldNameMapper configures how Go struct fields and methods are named
// when converted to and from JavaScript objects.
func WithFieldNameMapper(mapper FieldNameMapper) Option {
	return func(c *runtimeConfig) { c.fieldNameMapper = mapper }
}

// WithConsoleHandler intercepts JavaScript console methods (log, info, warn,
// error, debug) with structured level and argument values.
func WithConsoleHandler(fn ConsoleHandler) Option {
	return func(c *runtimeConfig) { c.consoleHandler = fn }
}

// WithTimeSource replaces JavaScript's Date.now() and zero-argument new Date()
// clock with fn for deterministic execution and testing.
func WithTimeSource(fn func() time.Time) Option {
	return func(c *runtimeConfig) { c.timeSource = fn }
}

// WithRandSource replaces JavaScript's Math.random() with fn for deterministic
// execution and testing. Values should be in [0, 1).
func WithRandSource(fn func() float64) Option {
	return func(c *runtimeConfig) { c.randSource = fn }
}

// WithExtension registers a lifecycle extension that runs setup after the
// Runtime is initialized and again after every Runtime.Restore. The optional
// cleanup function returned by setup is called in reverse registration order
// before Runtime.Restore and Runtime.Close.
//
// Subpackages such as aot (aot.WithAOT) and registry (registry.WithRegistry)
// use WithExtension so they compose directly inside qngg.New and qngg.NewPool
// with automatic cleanup and snapshot-restore re-attachment.
func WithExtension(setup func(rt *Runtime) (cleanup func() error, err error)) Option {
	return func(c *runtimeConfig) {
		if setup != nil {
			c.extensions = append(c.extensions, setup)
		}
	}
}

// withQuickJSWasm replaces the embedded QuickJS build, for tests.
func withQuickJSWasm(wasm []byte) Option {
	return func(c *runtimeConfig) { c.quickJSWasm = wasm }
}
