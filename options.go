package qngg

import (
	"bytes"
	"cmp"
	"container/list"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"
	"weak"

	"github.com/ironpark/qngg/internal/wasifs"
	"github.com/ironpark/qngg/internal/wasmcache"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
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
	disableSourceMaps bool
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
	profiling         bool
	perfMap           bool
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

// epochInterruption reports whether the runtime runs on the engine with
// Wasmtime epoch interruption, which strict interruption and profiling need.
func (c *runtimeConfig) epochInterruption() bool {
	return c.strictInterruption() || c.profiling
}

// recordsModules reports whether the runtime records the modules instantiated
// in its store, which profiles and perf maps are resolved with.
func (c *runtimeConfig) recordsModules() bool { return c.profiling || c.perfMap }

// engineKind returns the kind of shared engine the runtime runs on.
func (c *runtimeConfig) engineKind() engineKind {
	var k engineKind
	if c.epochInterruption() {
		k |= engineEpoch
	}

	if c.perfMap {
		k |= enginePerfMap
	}

	return k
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

// WithSourceMaps controls whether the compiler uses single-source inline
// v3 maps for error locations. The default is true. Already compiled
// functions, including Programs and snapshots, keep their recorded locations.
func WithSourceMaps(enabled bool) Option {
	return func(c *runtimeConfig) { c.disableSourceMaps = !enabled }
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
// compilation (aot.EnableTierUp, aot.Eval, aot.Load) on this runtime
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

// WithProfiling lets Runtime.StartProfile take sampling profiles of the
// runtime's WebAssembly. It runs the runtime on the engine with Wasmtime epoch
// interruption (as WithInterruption(InterruptStrict) does), which makes
// compiled code somewhat slower, and records every module instantiated in the
// runtime's store. It does not change how context cancellation interrupts
// JavaScript.
func WithProfiling() Option {
	return func(c *runtimeConfig) { c.profiling = true }
}

// WithPerfMap runs the runtime on an engine that appends the address, size and
// name of every function it compiles (QuickJS, AOT code and its companion
// modules) to /tmp/perf-<pid>.map, the file native sampling profilers such as
// Linux perf and samply read to name JIT code (Unix only). Compiled code is
// unchanged, and runtimes without the option are unaffected: they run on
// engines of their own, which keep their code out of the file.
//
// QuickJS and AOT modules have no name section, so Wasmtime names their
// functions "wasm[0]::function[N]", N counting imported functions. To name
// them, Runtime.ProfileModules lists the modules of the runtime's store with
// the names of their functions to resolve the perf map with. qngg never
// removes the file.
func WithPerfMap() Option {
	return func(c *runtimeConfig) { c.perfMap = true }
}

// WithSnapshot restores the new runtime from a previously captured Snapshot
// instead of initializing a fresh JavaScript context.
func WithSnapshot(snap *Snapshot) Option {
	return func(c *runtimeConfig) { c.snapshot = snap }
}

// WithMaxAOTTableSlots limits the number of dynamic __indirect_function_table
// slots shared by AOT code and the RegExp JIT in this runtime. Zero
// selects the default (32,768 slots); negative values fail New.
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

// ConsoleLevel identifies the console method invoked by JavaScript.
type ConsoleLevel string

const (
	ConsoleLog   ConsoleLevel = "log"
	ConsoleInfo  ConsoleLevel = "info"
	ConsoleWarn  ConsoleLevel = "warn"
	ConsoleError ConsoleLevel = "error"
	ConsoleDebug ConsoleLevel = "debug"
)

// ConsoleMessage is passed to a ConsoleHandler configured with
// WithConsoleHandler. Args are borrowed JavaScript values valid only during the
// handler call; Clone them or convert them with As/String inside the handler.
type ConsoleMessage struct {
	Level ConsoleLevel
	Args  []*Value
}

// Text formats Args separated by single spaces using JavaScript String()
// semantics, matching console.log output.
func (m ConsoleMessage) Text() string {
	if len(m.Args) == 0 {
		return ""
	}

	parts := make([]string, len(m.Args))
	for i, arg := range m.Args {
		parts[i] = arg.String()
	}

	return strings.Join(parts, " ")
}

// ConsoleHandler handles structured console output from JavaScript.
type ConsoleHandler func(msg ConsoleMessage)

func (r *Runtime) installHooks() error {
	if r.config.consoleHandler != nil {
		if err := r.installConsoleHook(); err != nil {
			return fmt.Errorf("failed to install console handler: %w", err)
		}
	}

	if r.config.timeSource != nil {
		if err := r.installTimeHook(); err != nil {
			return fmt.Errorf("failed to install time source: %w", err)
		}
	}

	if r.config.randSource != nil {
		if err := r.installRandHook(); err != nil {
			return fmt.Errorf("failed to install rand source: %w", err)
		}
	}

	return nil
}

func (r *Runtime) evalInternal(name, src string) (*Value, error) {
	prev := r.internalEval

	r.internalEval = true
	defer func() { r.internalEval = prev }()

	return r.Eval(context.Background(), src, WithFilename(name))
}

func (r *Runtime) installConsoleHook() error {
	handler := r.config.consoleHandler

	dispatch := r.NewFunction(func(call *FunctionCall) (*Value, error) {
		args := call.Args()
		if len(args) == 0 {
			return nil, nil
		}

		handler(ConsoleMessage{
			Level: ConsoleLevel(args[0].String()),
			Args:  args[1:],
		})

		return nil, nil
	})
	defer dispatch.Free()

	installer, err := r.evalInternal("<qngg:console>", `(dispatch) => {
		const c = globalThis.console || (globalThis.console = {});
		for (const level of ["log", "info", "warn", "error", "debug"]) {
			c[level] = (...args) => dispatch(level, ...args);
		}
	}`)
	if err != nil {
		return err
	}
	defer installer.Free()

	res, err := installer.Call(context.Background(), nil, dispatch)
	if err != nil {
		return err
	}

	res.Free()

	return nil
}

func (r *Runtime) installTimeHook() error {
	source := r.config.timeSource

	nowFn := r.NewFunction(func(call *FunctionCall) (*Value, error) {
		t := source()
		ms := float64(t.UnixNano()) / nanosToMillis

		return call.Runtime().NewFloat64(ms), nil
	})
	defer nowFn.Free()

	installer, err := r.evalInternal("<qngg:time>", `(nowMs) => {
		const OrigDate = globalThis.Date;
		function MockDate(...args) {
			if (!new.target) {
				return new OrigDate(nowMs()).toString();
			}
			if (args.length === 0) {
				return Reflect.construct(OrigDate, [nowMs()], new.target);
			}
			return Reflect.construct(OrigDate, args, new.target);
		}
		MockDate.prototype = OrigDate.prototype;
		Object.setPrototypeOf(MockDate, OrigDate);
		MockDate.now = () => Math.trunc(nowMs());
		MockDate.parse = OrigDate.parse.bind(OrigDate);
		MockDate.UTC = OrigDate.UTC.bind(OrigDate);
		globalThis.Date = MockDate;
	}`)
	if err != nil {
		return err
	}
	defer installer.Free()

	res, err := installer.Call(context.Background(), nil, nowFn)
	if err != nil {
		return err
	}

	res.Free()

	return nil
}

func (r *Runtime) installRandHook() error {
	source := r.config.randSource

	randFn := r.NewFunction(func(call *FunctionCall) (*Value, error) {
		return call.Runtime().NewFloat64(source()), nil
	})
	defer randFn.Free()

	mathObj, err := r.Get("Math")
	if err != nil {
		return err
	}
	defer mathObj.Free()

	return mathObj.Set("random", randFn)
}

// DefaultMemoryCacheEntries is the default entry cap used by NewMemoryCache
// when no limit is specified.
const DefaultMemoryCacheEntries = 256

// CacheKey identifies a compiled WebAssembly native-code artifact (either the
// embedded QuickJS module or an AOT-compiled script/function module).
type CacheKey [sha256.Size]byte

// Cache stores and retrieves serialized Wasmtime native-code artifacts across
// runtimes, Pool workers, or process restarts. The same Cache instance can be
// passed to qngg.WithCache (covering both qjs.wasm and any aot compilation on
// that runtime) as well as directly to aot.Config / aot.EvalConfig /
// aot.TieredConfig.
//
// Security contract: the bytes Get returns are deserialized by Wasmtime into
// host machine code and executed without further verification of the code
// itself. A Cache is therefore a trust boundary equivalent to loading a shared
// library: only return bytes previously passed to Put by a trusted principal
// for the same key (or authenticate every artifact with WithHMACKey).
//
// Implementations must be safe for concurrent use. Get must not modify the
// returned slice afterwards; Put must not modify artifact. Caching is best
// effort: Get reports a miss and Put silently drops the artifact on failure,
// and neither may panic.
type Cache interface {
	Get(key CacheKey) ([]byte, bool)
	Put(key CacheKey, artifact []byte)
}

// NewMemoryCache returns a concurrency-safe in-memory LRU Cache suitable for
// sharing compiled modules across runtimes or Pool workers without touching
// disk. Pass an optional maxEntries cap (default DefaultMemoryCacheEntries;
// a negative value disables eviction).
func NewMemoryCache(maxEntries ...int) Cache {
	limit := DefaultMemoryCacheEntries
	if len(maxEntries) > 0 {
		limit = maxEntries[0]
	}

	return &memoryCache{
		maxEntries: limit,
		entries:    make(map[CacheKey]*list.Element),
		lru:        list.New(),
	}
}

type memoryCacheEntry struct {
	key  CacheKey
	data []byte
}

type memoryCache struct {
	mu         sync.Mutex
	maxEntries int
	entries    map[CacheKey]*list.Element
	lru        *list.List
}

func (c *memoryCache) Get(key CacheKey) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	elem, ok := c.entries[key]
	if !ok {
		return nil, false
	}

	c.lru.MoveToFront(elem)
	entry := elem.Value.(*memoryCacheEntry) //nolint:forcetypeassert // only *memoryCacheEntry is stored

	return entry.data, true
}

func (c *memoryCache) Put(key CacheKey, artifact []byte) {
	if len(artifact) == 0 {
		return
	}

	// Copy once on Put so the stored slice is immutable and safe to return
	// directly from Get without per-read copying.
	cloned := bytes.Clone(artifact)

	c.mu.Lock()
	defer c.mu.Unlock()

	if elem, ok := c.entries[key]; ok {
		c.lru.MoveToFront(elem)
		elem.Value.(*memoryCacheEntry).data = cloned //nolint:forcetypeassert // only *memoryCacheEntry is stored

		return
	}

	if c.maxEntries == 0 {
		return
	}

	elem := c.lru.PushFront(&memoryCacheEntry{key: key, data: cloned})
	c.entries[key] = elem

	if c.maxEntries > 0 {
		for c.lru.Len() > c.maxEntries {
			oldest := c.lru.Back()
			if oldest == nil {
				break
			}

			c.lru.Remove(oldest)
			delete(c.entries, oldest.Value.(*memoryCacheEntry).key) //nolint:forcetypeassert // only *memoryCacheEntry is stored
		}
	}
}

// DirCacheOption configures NewDirCache.
type DirCacheOption func(*dirCacheConfig)

type dirCacheConfig struct {
	hmacKey    []byte
	hmacKeySet bool
	onError    func(error)
}

// WithHMACKey authenticates every on-disk artifact with HMAC-SHA256 under key,
// which must be at least 32 bytes of secret random data. Required on platforms
// without POSIX file ownership checks (Windows) and recommended on shared
// storage. The key is copied.
func WithHMACKey(key []byte) DirCacheOption {
	key = bytes.Clone(key)

	return func(c *dirCacheConfig) {
		c.hmacKey = key
		c.hmacKeySet = true
	}
}

// WithCacheErrorHandler sets a callback that receives every error encountered
// by a DirCache (I/O failures, corrupt/forged artifacts, unsafe permissions).
// Missing entries are normal misses and are not reported. fn may be called
// concurrently.
func WithCacheErrorHandler(fn func(error)) DirCacheOption {
	return func(c *dirCacheConfig) { c.onError = fn }
}

// NewDirCache returns a Cache that stores compiled artifacts as files in dir,
// creating dir with mode 0o700 if it does not exist. The returned Cache can be
// passed to WithCache (sharing one directory for both qjs.wasm and AOT modules)
// or directly to aot configs.
func NewDirCache(dir string, opts ...DirCacheOption) (Cache, error) {
	if dir == "" {
		return nil, errors.New("qngg: cache directory is empty")
	}

	var cfg dirCacheConfig

	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	if cfg.hmacKeySet && len(cfg.hmacKey) < wasmcache.MinHMACKeyBytes {
		return nil, fmt.Errorf("qngg: cache HMAC key is %d bytes, need at least %d",
			len(cfg.hmacKey), wasmcache.MinHMACKeyBytes)
	}

	if wasmcache.RequireHMAC && !cfg.hmacKeySet {
		return nil, fmt.Errorf("qngg: NewDirCache requires WithHMACKey on %s", runtime.GOOS)
	}

	onError := cfg.onError
	if onError == nil {
		onError = func(error) {}
	}

	store, err := wasmcache.NewDir(wasmcache.Config{
		Dir:       dir,
		Ext:       ".qcache",
		Magic:     "QNGG1",
		MACDomain: "QNGG1-mac",
		HMACKey:   cfg.hmacKey,
	})
	if err != nil {
		return nil, fmt.Errorf("qngg: %w", err)
	}

	c := &dirCache{store: store, onError: onError}
	if err := store.EnsureDir(); err != nil {
		onError(fmt.Errorf("qngg: %w", err))
	}

	return c, nil
}

type dirCache struct {
	store   *wasmcache.Dir
	onError func(error)
}

func (c *dirCache) Get(key CacheKey) ([]byte, bool) {
	payload, err := c.store.Get(wasmcache.Key(key))
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			c.onError(fmt.Errorf("qngg: cache: %w", err))
		}

		return nil, false
	}

	return payload, true
}

func (c *dirCache) Put(key CacheKey, artifact []byte) {
	if err := c.store.Put(wasmcache.Key(key), artifact); err != nil {
		c.onError(fmt.Errorf("qngg: cache: %w", err))
	}
}

// File is an open file in a filesystem. It has the same method set as
// afero.File, using only standard-library types.
type File interface { //nolint:interfacebloat // preserve the complete file method set for backend compatibility
	io.Closer
	io.Reader
	io.ReaderAt
	io.Seeker
	io.Writer
	io.WriterAt

	Name() string
	Readdir(count int) ([]os.FileInfo, error)
	Readdirnames(n int) ([]string, error)
	Stat() (os.FileInfo, error)
	Sync() error
	Truncate(size int64) error
	WriteString(s string) (int, error)
}

// FS is a filesystem exposed through Config.FS. Paths use the host's path
// separators, with the filesystem root addressed as "/" ("\\" on Windows).
// Implementations shared by several runtimes must support concurrent use.
type FS interface {
	FSBackend[File]
}

// FSBackend describes a filesystem whose open methods return F. Its method
// set matches afero.Fs; AdaptFS bridges the differing file return types.
type FSBackend[F File] interface { //nolint:interfacebloat // preserve the complete filesystem method set for delegation
	Create(name string) (F, error)
	Mkdir(name string, perm os.FileMode) error
	MkdirAll(path string, perm os.FileMode) error
	Open(name string) (F, error)
	OpenFile(name string, flag int, perm os.FileMode) (F, error)
	Remove(name string) error
	RemoveAll(path string) error
	Rename(oldname, newname string) error
	Stat(name string) (os.FileInfo, error)
	Name() string
	Chmod(name string, mode os.FileMode) error
	Chown(name string, uid, gid int) error
	Chtimes(name string, atime, mtime time.Time) error
}

// Lstater optionally exposes symbolic-link metadata. The boolean reports
// whether lstat was supported; false means Stat was used instead. Backends
// that support symbolic links should implement this or Lstat(string).
type Lstater interface {
	LstatIfPossible(name string) (os.FileInfo, bool, error)
}

// AdaptFS adapts a backend such as afero.Fs without requiring an afero
// dependency in qngg. Every operation is delegated to the original backend;
// returned files are the original handles, and optional lstat support is
// preserved. The caller retains ownership of the backend.
//
//	qngg.Config{FS: qngg.AdaptFS(afero.NewMemMapFs()), WritableFS: true}
func AdaptFS[F File](backend FSBackend[F]) FS {
	if backend == nil {
		return nil
	}

	return &fsAdapter[F]{FSBackend: backend}
}

type fsAdapter[F File] struct {
	FSBackend[F]
}

func (s *fsAdapter[F]) Create(name string) (File, error) {
	return asFile(s.FSBackend.Create(name))
}

func (s *fsAdapter[F]) Open(name string) (File, error) {
	return asFile(s.FSBackend.Open(name))
}

func (s *fsAdapter[F]) OpenFile(name string, flag int, perm os.FileMode) (File, error) {
	return asFile(s.FSBackend.OpenFile(name, flag, perm))
}

// asFile converts a backend file to File, returning a nil interface rather
// than a typed nil on error.
func asFile[F File](f F, err error) (File, error) {
	if err != nil {
		return nil, err
	}

	return f, nil
}

func (s *fsAdapter[F]) LstatIfPossible(name string) (os.FileInfo, bool, error) {
	return lstatIfPossible(s.FSBackend, name)
}

func lstatIfPossible(backend interface {
	Stat(name string) (os.FileInfo, error)
}, name string) (os.FileInfo, bool, error) {
	if lstater, ok := backend.(Lstater); ok {
		return lstater.LstatIfPossible(name) //nolint:wrapcheck // preserve backend errors
	}

	if lstater, ok := backend.(interface {
		Lstat(name string) (os.FileInfo, error)
	}); ok {
		info, err := lstater.Lstat(name)

		return info, true, err //nolint:wrapcheck // preserve backend errors
	}

	info, err := backend.Stat(name)

	return info, false, err //nolint:wrapcheck // preserve backend errors
}

// defineFilesystem replaces filesystem and polling imports. Clocks share
// the polling time base. Native WASI must never receive a virtual fd.
func (r *Runtime) defineFilesystem(module *wasmtime.Module) error {
	var err error

	r.filesystem, err = wasifs.New(r.config.fs, r.config.writableFS,
		cmp.Or[io.Writer](r.config.stdout, io.Discard), cmp.Or[io.Writer](r.config.stderr, io.Discard))
	if err != nil {
		return err //nolint:wrapcheck // wrapped by caller
	}

	r.linker.AllowShadowing(true)
	defer r.linker.AllowShadowing(false)

	weakRuntime := weak.Make(r)

	for _, imp := range module.Imports() {
		namePtr := imp.Name()
		if namePtr == nil || !wasifs.IsHookedImport(imp.Module(), *namePtr) {
			continue
		}

		name := *namePtr
		ty := imp.Type().FuncType()
		params := ty.Params()

		err = r.linker.FuncNewUnchecked(imp.Module(), name, ty,
			func(caller *wasmtime.Caller, vals []wasmtime.ValRaw) *wasmtime.Trap {
				rt := weakRuntime.Value()
				if rt == nil {
					return wasmtime.NewTrap("qjs runtime has been released")
				}

				var done <-chan struct{}
				if rt.interrupt.ctx != nil {
					done = rt.interrupt.ctx.Done()
				}

				interrupted := rt.filesystem.Call(caller, vals, params, name, done)

				// Trap now: the epoch bump that would stop wasm runs asynchronously,
				// so wasm could otherwise finish before observing the interruption.
				var trap *wasmtime.Trap

				if interrupted && !rt.config.disableInterruption() {
					if _, err := rt.interrupt.check(); err != nil {
						trap = wasmtime.NewTrap(err.Error())
					}
				}

				runtime.KeepAlive(rt)

				return trap
			})
		if err != nil {
			return fmt.Errorf("link %s: %w", name, err)
		}
	}

	return nil
}
