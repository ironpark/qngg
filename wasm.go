package qngg

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"math"
	"os"
	"reflect"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"weak"

	"github.com/ironpark/qngg/internal/hoststack"
	"github.com/ironpark/qngg/internal/wasmcache"
	"github.com/ironpark/qngg/internal/wasmengine"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

// Wasmtime integration: engines, compiled module caching and instantiation.

// maxWasmStack is the native stack, in bytes, that compiled wasm may use
// before Wasmtime traps. Wasm runs on the stack of the OS thread that calls
// it, which must also hold the host frames below and between wasm frames, so
// wasm gets half of it, as Wasmtime's own 512 KiB default does for the 1 MiB
// stacks it assumes; a thread stack that wasm overflows kills the process.
// Wasmtime allows at most 2 MiB (its async stack size), which is what the
// usual 8 MiB thread stacks of Linux and macOS give; Windows gets 1 MiB.
var maxWasmStack = min(hoststack.ThreadStackSize()/2, 2<<20)

// defaultMaxStackSize is the QuickJS stack limit used when
// Config.MaxStackSize is not set: 96 KiB with a 2 MiB maxWasmStack. QuickJS
// only measures the C stack in linear memory, but compiled wasm also uses
// native stack for every call: 2-3 times as much in JavaScript calls, and up
// to 17 times as much in the recursive descent of the parser and of
// JSON.parse and JSON.stringify (measured on amd64 and arm64, with epoch
// interruption). A 21st of maxWasmStack keeps all of them below it, so that
// they throw a RangeError instead of trapping.
var defaultMaxStackSize = maxWasmStack / 64 * 3

// engineKind identifies the configuration of a shared engine.
type engineKind uint8

const (
	// engineEpoch enables Wasmtime epoch interruption, which adds checks to
	// the generated code (strict interruption and profiling).
	engineEpoch engineKind = 1 << iota
	// enginePerfMap writes a perf map of the compiled code (WithPerfMap). It
	// does not change the generated code.
	enginePerfMap

	numEngineKinds = 4
)

// interruptible reports whether engines of kind k use epoch interruption.
func (k engineKind) interruptible() bool { return k&engineEpoch != 0 }

// moduleKey identifies a compiled QuickJS module: the wasm bytes it was built
// from and the kind of engine it was compiled for.
type moduleKey struct {
	hash   uint64
	engine engineKind
}

type proxyFuncTypes struct {
	call            *wasmtime.FuncType
	release         *wasmtime.FuncType
	wait            *wasmtime.FuncType
	pending         *wasmtime.FuncType
	transform       *wasmtime.FuncType
	loadModule      *wasmtime.FuncType
	normalizeModule *wasmtime.FuncType
	tierUp          *wasmtime.FuncType
	speculate       *wasmtime.FuncType
	compileRegExp   *wasmtime.FuncType
}

type exportMeta struct {
	slots     int
	hasResult bool
	result32  bool
	found     bool
}

type cStackInfo struct {
	valid     bool
	low, high uint32
	initialSP uint32
}

type freshMemImage struct {
	pages uint64
	data  []byte
}

// moduleMeta caches immutable metadata derived from a compiled QuickJS module
// so every Runtime instance skips redundant Wasmtime FFI queries.
type moduleMeta struct {
	exports [numExports]exportMeta

	stackOnce sync.Once
	stack     cStackInfo

	fresh atomic.Pointer[freshMemImage]
}

type compiledModule struct {
	module *wasmtime.Module
	meta   *moduleMeta
}

var (
	compilationMutex sync.Mutex
	compiledModules  = map[moduleKey]compiledModule{}
	engines          [numEngineKinds]*wasmtime.Engine
	proxyTypes       [numEngineKinds]*proxyFuncTypes
	sharedLinkers    [numEngineKinds]atomic.Pointer[wasmtime.Linker]
	embeddedHash     = sync.OnceValue(func() uint64 { return hashBytes(wasmBytes) })
	exportIndexByStr = sync.OnceValue(func() map[string]export {
		m := make(map[string]export, numExports)
		for i, name := range exportNames {
			m[name] = export(i)
		}

		return m
	})
)

// getEngine returns the shared engine of the given kind, creating it on first
// use. Engines that support interrupting wasm when a context is canceled are
// kept separate, since epoch interruption adds checks to the generated code,
// and so are engines writing a perf map, so that the code of other runtimes
// stays out of it and pays nothing for it.
// Caller must hold compilationMutex.
func getEngine(kind engineKind) *wasmtime.Engine {
	idx := kind
	if engines[idx] == nil {
		config := wasmengine.NewConfig()
		config.SetEpochInterruption(kind.interruptible())

		if kind&enginePerfMap != 0 {
			config.SetProfiler(wasmtime.ProfilingStrategyPerfMap)
		}
		// Keep linear memory at a fixed address so Mem can cache its view.
		config.SetMemoryMayMove(false)
		config.SetMaxWasmStack(maxWasmStack)
		// Shared-memory AOT modules compile on this engine and may use bulk
		// memory, tail calls, and SIMD128.
		config.SetWasmBulkMemory(true)
		config.SetWasmTailCall(true)
		config.SetWasmSIMD(true)
		engines[idx] = wasmtime.NewEngineWithConfig(config)
	}

	return engines[idx]
}

// getProxyTypes returns the cached FuncTypes for the given engine.
// Wasmtime binds FuncTypes to the engine they are first registered with,
// so each engine keeps its own set.
func getProxyTypes(kind engineKind) *proxyFuncTypes {
	compilationMutex.Lock()
	defer compilationMutex.Unlock()

	return getProxyTypesLocked(kind)
}

// getProxyTypesLocked returns the cached FuncTypes for the given engine.
// Caller must hold compilationMutex.
func getProxyTypesLocked(kind engineKind) *proxyFuncTypes {
	idx := kind
	if proxyTypes[idx] == nil {
		i32 := wasmtime.NewValType(wasmtime.KindI32)
		i64 := wasmtime.NewValType(wasmtime.KindI64)

		proxyTypes[idx] = &proxyFuncTypes{
			call:            wasmtime.NewFuncType([]*wasmtime.ValType{i32, i64, i32, i32, i32, i32}, []*wasmtime.ValType{i64}),
			release:         wasmtime.NewFuncType([]*wasmtime.ValType{i32}, nil),
			wait:            wasmtime.NewFuncType([]*wasmtime.ValType{i32}, []*wasmtime.ValType{i32}),
			pending:         wasmtime.NewFuncType(nil, []*wasmtime.ValType{i32}),
			transform:       wasmtime.NewFuncType([]*wasmtime.ValType{i32, i32, i32, i32, i32}, []*wasmtime.ValType{i64}),
			loadModule:      wasmtime.NewFuncType([]*wasmtime.ValType{i32, i32, i32, i32}, []*wasmtime.ValType{i64}),
			normalizeModule: wasmtime.NewFuncType([]*wasmtime.ValType{i32, i32, i32, i32, i32}, []*wasmtime.ValType{i64}),
			tierUp:          wasmtime.NewFuncType([]*wasmtime.ValType{i32, i32, i32, i32, i32}, []*wasmtime.ValType{i32}),
			speculate:       wasmtime.NewFuncType([]*wasmtime.ValType{i32, i32, i32, i32}, []*wasmtime.ValType{i32}),
			compileRegExp:   wasmtime.NewFuncType([]*wasmtime.ValType{i32, i32, i32}, []*wasmtime.ValType{i32}),
		}
	}

	return proxyTypes[idx]
}

// getSharedLinker returns a process-wide Linker for the given engine with WASI
// and all QuickJS host proxy imports defined once. Host callbacks locate the
// calling Runtime via the weak.Pointer[Runtime] stored in each Store's data,
// allowing concurrent instantiation across independent stores without
// rebuilding or closing a Linker on every New() call.
func getSharedLinker(kind engineKind) (*wasmtime.Linker, error) {
	idx := kind
	if linker := sharedLinkers[idx].Load(); linker != nil {
		return linker, nil
	}

	compilationMutex.Lock()
	defer compilationMutex.Unlock()

	if linker := sharedLinkers[idx].Load(); linker != nil {
		return linker, nil
	}

	linker := wasmtime.NewLinker(getEngine(kind))
	if err := linker.DefineWasi(); err != nil {
		linker.Close()

		return nil, fmt.Errorf("failed to instantiate WASI: %w", err)
	}

	if err := defineProxyFuncs(linker, getProxyTypesLocked(kind)); err != nil {
		linker.Close()

		return nil, fmt.Errorf("failed to setup host module: %w", err)
	}

	sharedLinkers[idx].Store(linker)

	return linker, nil
}

// buildModuleMeta inspects a compiled module's exported function signatures
// once so per-runtime export lookups avoid querying Wasmtime FuncTypes.
func buildModuleMeta(module *wasmtime.Module) *moduleMeta {
	meta := &moduleMeta{}
	indices := exportIndexByStr()

	for _, exp := range module.Exports() {
		idx, ok := indices[exp.Name()]
		if !ok {
			continue
		}

		ft := exp.Type().FuncType()
		if ft == nil {
			continue
		}

		params, results := ft.Params(), ft.Results()
		em := exportMeta{
			slots:     max(len(params), len(results)),
			hasResult: len(results) > 0,
			found:     true,
		}

		if len(results) == 1 {
			kind := results[0].Kind()
			em.result32 = kind == wasmtime.KindI32 || kind == wasmtime.KindF32
		}

		meta.exports[idx] = em
	}

	return meta
}

// captureFreshMem records the initial linear memory image of a freshly
// instantiated module before QuickJS initialization writes to it.
func (m *moduleMeta) captureFreshMem(instance *wasmtime.Instance, store *wasmtime.Store) {
	if m == nil || m.fresh.Load() != nil {
		return
	}

	ext := instance.GetExport(store, "memory")
	if ext == nil {
		return
	}

	mem := ext.Memory()
	pages := mem.Size(store)

	raw := mem.UnsafeData(store)
	if uint64(len(raw)) != pages*wasmPageSize || len(raw) == 0 {
		return
	}

	m.fresh.CompareAndSwap(nil, &freshMemImage{
		pages: pages,
		data:  slices.Clone(raw),
	})
}

// getCompiledModule returns the compiled QuickJS module and its cached
// metadata for the given wasm bytes, whose hash is `hash`, reusing an
// in-memory or on-disk compilation when allowed.
func getCompiledModule(
	kind engineKind,
	disableBuildCache bool,
	cache Cache,
	cacheDir string,
	qjsBytes []byte,
	hash uint64,
) (*wasmtime.Engine, *wasmtime.Module, *moduleMeta, error) {
	compilationMutex.Lock()
	defer compilationMutex.Unlock()

	engine := getEngine(kind)

	key := moduleKey{hash: hash, engine: kind}
	if entry, ok := compiledModules[key]; ok && !disableBuildCache {
		return engine, entry.module, entry.meta, nil
	}

	var (
		store    *wasmcache.Dir
		cacheKey wasmcache.Key
	)

	if cache != nil {
		cacheKey = qjsCacheKey(qjsBytes, kind.interruptible())
	} else if cacheDir != "" {
		var err error

		store, err = wasmcache.NewDir(wasmcache.Config{
			Dir:   cacheDir,
			Ext:   ".cwasm",
			Magic: "QQJS1",
		})
		if err != nil {
			return nil, nil, nil, fmt.Errorf("failed to create compilation cache with dir %s: %w", cacheDir, err)
		}

		if err := store.EnsureDir(); err != nil {
			return nil, nil, nil, fmt.Errorf("failed to create compilation cache with dir %s: %w", cacheDir, err)
		}

		cacheKey = qjsCacheKey(qjsBytes, kind.interruptible())
	}

	module, err := loadOrCompileModule(engine, qjsBytes, cache, store, cacheKey)
	if err != nil {
		return nil, nil, nil, err
	}

	meta := buildModuleMeta(module)
	compiledModules[key] = compiledModule{module: module, meta: meta}

	return engine, module, meta, nil
}

// qjsCacheKey derives a domain-separated SHA-256 key over the Wasmtime
// version, host OS/architecture, engine flags, and QuickJS wasm bytes.
func qjsCacheKey(qjsBytes []byte, interruptible bool) wasmcache.Key {
	h := sha256.New()
	writeField := func(b []byte) {
		var n [8]byte
		binary.LittleEndian.PutUint64(n[:], uint64(len(b)))
		h.Write(n[:])
		h.Write(b)
	}

	h.Write([]byte("qngg-qjs-cache-v2"))
	writeField([]byte(wasmtime.Version))
	writeField([]byte(runtime.GOOS))
	writeField([]byte(runtime.GOARCH))
	writeField([]byte(wasmengine.Profile))

	var flags [9]byte
	if interruptible {
		flags[0] = 1
	}

	binary.LittleEndian.PutUint64(flags[1:], uint64(maxWasmStack))
	writeField(flags[:])
	writeField(qjsBytes)

	var key wasmcache.Key
	h.Sum(key[:0])

	return key
}

// loadOrCompileModule deserializes the module from cache or store when
// possible, otherwise compiles it and populates the configured cache.
func loadOrCompileModule(
	engine *wasmtime.Engine, qjsBytes []byte, cache Cache, store *wasmcache.Dir, cacheKey wasmcache.Key,
) (*wasmtime.Module, error) {
	if cache != nil {
		if payload, ok := cache.Get(CacheKey(cacheKey)); ok {
			if module, err := wasmtime.NewModuleDeserialize(engine, payload); err == nil {
				return module, nil
			}
		}
	} else if store != nil {
		// A missing, stale, tampered, or incompatible file is recompiled below.
		if payload, err := store.Get(cacheKey); err == nil {
			if module, err := wasmtime.NewModuleDeserialize(engine, payload); err == nil {
				return module, nil
			}
		}
	}

	module, err := wasmtime.NewModule(engine, qjsBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to compile qjs module: %w", err)
	}

	if cache != nil {
		if serialized, err := module.Serialize(); err == nil {
			cache.Put(CacheKey(cacheKey), serialized)
		}
	} else if store != nil {
		serialized, err := module.Serialize()
		if err != nil {
			return nil, fmt.Errorf("failed to serialize module: %w", err)
		}

		if err := store.Put(cacheKey, serialized); err != nil {
			return nil, fmt.Errorf("failed to write compilation cache %s: %w", store.Path(cacheKey), err)
		}
	}

	return module, nil
}

// instantiate creates the store, links WASI and the JS function proxy, and
// instantiates the QuickJS module.
func (r *Runtime) instantiate(module *wasmtime.Module) error {
	// Store a weak reference to r in the store's data so shared Linker
	// callbacks can locate r without keeping an unclosed Runtime alive.
	r.store = wasmtime.NewStoreWithData(r.engine, weak.Make(r))

	switch {
	case r.config.profiling:
		// The engine epoch is also bumped by profiles; see onEpoch.
		r.store.SetEpochDeadline(1)
		r.store.SetEpochDeadlineCallback(r.onEpoch)
	case r.config.strictInterruption():
		// Wasm reaches its epoch deadline whenever the shared engine epoch is
		// bumped, which happens when the context of a call in any runtime is
		// done. The interrupter then stops this store only if its own call's
		// context is done, and otherwise lets it run until the next bump.
		r.store.SetEpochDeadline(1)
		r.store.SetEpochDeadlineCallback(r.interrupt.check)
	}

	wasi, err := r.newWasiConfig()
	if err != nil {
		return err
	}

	r.store.SetWasi(wasi)

	var linker *wasmtime.Linker
	if r.config.fs != nil {
		linker = wasmtime.NewLinker(r.engine)
		r.linker = linker

		if err := linker.DefineWasi(); err != nil {
			return fmt.Errorf("failed to instantiate WASI: %w", err)
		}

		if err := r.defineFilesystem(module); err != nil {
			return fmt.Errorf("failed to setup filesystem: %w", err)
		}

		if err := defineProxyFuncs(linker, getProxyTypes(r.config.engineKind())); err != nil {
			return fmt.Errorf("failed to setup host module: %w", err)
		}
	} else {
		linker, err = getSharedLinker(r.config.engineKind())
		if err != nil {
			return err
		}
	}

	if r.instance, err = linker.Instantiate(r.store, module); err != nil {
		return fmt.Errorf("failed to instantiate module: %w", err)
	}

	r.profiles.add(module, "qjs")

	r.stack = r.resolveStack()

	return nil
}

// cStack locates the C stack of the QuickJS module in linear memory: the
// mutable __stack_pointer global (resolved lazily on first use) and the bounds
// of the stack, which wasm-ld exports as immutable globals holding the
// addresses __stack_low and __stack_high. valid is false when the module does
// not export them.
type cStack struct {
	pointer   *wasmtime.Global
	low, high uint32
	initialSP uint32
	valid     bool
}

func (r *Runtime) resolveStack() cStack {
	if r.meta == nil {
		return r.findStack()
	}

	var firstPtr *wasmtime.Global

	r.meta.stackOnce.Do(func() {
		s := r.findStack()
		firstPtr = s.pointer
		r.meta.stack = cStackInfo{
			valid:     s.valid,
			low:       s.low,
			high:      s.high,
			initialSP: s.initialSP,
		}
	})

	info := r.meta.stack
	if !info.valid {
		return cStack{}
	}

	return cStack{
		pointer:   firstPtr,
		low:       info.low,
		high:      info.high,
		initialSP: info.initialSP,
		valid:     true,
	}
}

// stackPointer lazily resolves and caches the instance's __stack_pointer global.
func (r *Runtime) stackPointer() *wasmtime.Global {
	if !r.stack.valid {
		return nil
	}

	if r.stack.pointer == nil {
		if ext := r.instance.GetExport(r.store, "__stack_pointer"); ext != nil {
			r.stack.pointer = ext.Global()
		}
	}

	return r.stack.pointer
}

func (r *Runtime) findStack() cStack {
	global := func(name string) *wasmtime.Global {
		if ext := r.instance.GetExport(r.store, name); ext != nil {
			return ext.Global()
		}

		return nil
	}

	pointer, low, high := global("__stack_pointer"), global("__stack_low"), global("__stack_high")
	if pointer == nil || low == nil || high == nil {
		return cStack{}
	}

	s := cStack{
		pointer: pointer,
		low:     uint32(low.Get(r.store).I32()),
		high:    uint32(high.Get(r.store).I32()),
	}

	sp := s.sp(r.store)
	if s.low >= s.high || sp < s.low || sp > s.high {
		return cStack{}
	}

	s.initialSP = sp
	s.valid = true

	return s
}

// sp returns the stack pointer: between calls into wasm, the top of the
// stack, with everything from low to it unused.
func (s cStack) sp(store *wasmtime.Store) uint32 {
	return uint32(s.pointer.Get(store).I32())
}

// newWasiConfig grants the capabilities configured in the options: the CWD
// mount and stdout/stderr. Anything not granted here is unavailable to wasm.
func (r *Runtime) newWasiConfig() (wasi *wasmtime.WasiConfig, err error) {
	wasi = wasmtime.NewWasiConfig()

	defer func() {
		if err != nil {
			wasi.Close()
		}
	}()

	if cwd := r.config.cwd; cwd != "" {
		if err := wasi.PreopenDir(cwd, "/", r.config.writableCWD); err != nil {
			return nil, fmt.Errorf("failed to mount %s: %w", cwd, err)
		}
	}

	switch out := r.config.stdout; out {
	case nil:
	case os.Stdout:
		wasi.InheritStdout()
	default:
		if err := wasi.SetStdoutWriter(out); err != nil {
			return nil, fmt.Errorf("failed to set stdout: %w", err)
		}
	}

	switch out := r.config.stderr; out {
	case nil:
	case os.Stderr:
		wasi.InheritStderr()
	default:
		if err := wasi.SetStderrWriter(out); err != nil {
			return nil, fmt.Errorf("failed to set stderr: %w", err)
		}
	}

	return wasi, nil
}

// Fast lock-free Runtime dispatch for Go functions registered on a shared
// Linker. Instead of querying Wasmtime's Caller.Data() (two FFI calls plus a
// global mutex) on every jsFunctionProxy / jsReleaseProxy callback, a Runtime
// lazily claims a 1-based slot on its first registerFunction call and packs
// (slot, localID) into the uint32 opaque ID passed to QJS_NewGoFunction:
//
//	bit 31      : packedFuncTag (1 = packed function ID, 0 = raw ID)
//	bits 16..30 : 15-bit slot index (1..maxRuntimeSlots-1)
//	bits 0..15  : 16-bit local proxyRegistry ID (1..packedFuncIDMask)
//
// If a Runtime has more than packedFuncIDMask functions or all slots are in
// use, packFuncID returns the raw ID and callbacks fall back to Caller.Data().
const (
	packedFuncTag    = uint32(1) << 31
	packedFuncIDBits = 16
	packedFuncIDMask = (uint32(1) << packedFuncIDBits) - 1
	packedSlotBits   = 12
	packedSlotMask   = (uint32(1) << packedSlotBits) - 1
	maxRuntimeSlots  = 1 << packedSlotBits // 4096 slots (1..4095)
)

var (
	runtimeSlots   [maxRuntimeSlots]atomic.Pointer[weak.Pointer[Runtime]]
	runtimeSlotMu  sync.Mutex
	runtimeSlotTop uint32
	runtimeSlotFre []uint32
)

func (r *Runtime) ensureFuncSlot() uint32 {
	if r.funcSlot != 0 {
		return r.funcSlot
	}

	runtimeSlotMu.Lock()

	var slot uint32
	if n := len(runtimeSlotFre); n > 0 {
		slot = runtimeSlotFre[n-1]
		runtimeSlotFre = runtimeSlotFre[:n-1]
	} else if runtimeSlotTop+1 < maxRuntimeSlots {
		runtimeSlotTop++
		slot = runtimeSlotTop
	}

	runtimeSlotMu.Unlock()

	if slot == 0 {
		return 0
	}

	wp := weak.Make(r)
	runtimeSlots[slot].Store(&wp)
	r.funcSlot = slot
	r.slotClean = runtime.AddCleanup(r, releaseRuntimeSlot, slot)

	return slot
}

func releaseRuntimeSlot(slot uint32) {
	if slot == 0 || slot >= maxRuntimeSlots {
		return
	}

	runtimeSlots[slot].Store(nil)

	runtimeSlotMu.Lock()
	defer runtimeSlotMu.Unlock()

	runtimeSlotFre = append(runtimeSlotFre, slot)
}

func lookupRuntimeSlot(slot uint32) *Runtime {
	if slot == 0 || slot >= maxRuntimeSlots {
		return nil
	}

	if wp := runtimeSlots[slot].Load(); wp != nil {
		return wp.Value()
	}

	return nil
}

func (r *Runtime) packFuncID(id uint32) uint32 {
	if id == 0 || id > packedFuncIDMask {
		return id
	}

	slot := r.ensureFuncSlot()
	if slot == 0 {
		return id
	}

	return packedFuncTag | (slot << packedFuncIDBits) | id
}

// runtimeFromCaller extracts the *Runtime from the calling Store's weak data.
func runtimeFromCaller(caller *wasmtime.Caller) *Runtime {
	if wp, ok := caller.Data().(weak.Pointer[Runtime]); ok {
		return wp.Value()
	}

	return nil
}

// defineProxyFuncs links the imports through which QuickJS calls Go:
//
//	JSValue jsFunctionProxy(JSContext *ctx, JSValueConst this, int argc, JSValueConst *argv,
//	                        uint32_t id, JSValue *resolvers);
//	void jsReleaseProxy(uint32_t id);
//	int jsHostWait(int timeout_ms);
//	int jsHostPending(void);
//	JSValue jsHostTransform(void **map, const char *name, size_t name_len,
//	                        const char *src, size_t src_len);
//	JSValue jsHostLoadModule(JSContext *ctx, const char *name, size_t name_len, int is_json);
func defineProxyFuncs(linker *wasmtime.Linker, tys *proxyFuncTypes) error {
	call := func(caller *wasmtime.Caller, vals []wasmtime.ValRaw) *wasmtime.Trap {
		rawID := uint32(vals[4].I32())

		var (
			rt *Runtime
			id uint32
		)

		if rawID&packedFuncTag != 0 {
			rt = lookupRuntimeSlot((rawID >> packedFuncIDBits) & packedSlotMask)
			id = rawID & packedFuncIDMask
		} else {
			rt = runtimeFromCaller(caller)
			id = rawID
		}

		if rt == nil {
			return wasmtime.NewTrap("qjs runtime has been released")
		}

		rs, err := rt.callGoFunction(uint64(vals[1].I64()),
			uint32(vals[2].I32()), uint32(vals[3].I32()), id, uint32(vals[5].I32()))
		if err != nil {
			return wasmtime.NewTrap(err.Error())
		}

		vals[0] = wasmtime.ValRawI64(int64(rs))

		return nil
	}

	if err := linker.FuncNewUnchecked("env", "jsFunctionProxy", tys.call, call); err != nil {
		return fmt.Errorf("failed to define jsFunctionProxy: %w", err)
	}

	release := func(caller *wasmtime.Caller, vals []wasmtime.ValRaw) *wasmtime.Trap {
		rawID := uint32(vals[0].I32())
		if rawID&packedFuncTag != 0 {
			if rt := lookupRuntimeSlot((rawID >> packedFuncIDBits) & packedSlotMask); rt != nil {
				rt.registry.Unregister(rawID & packedFuncIDMask)
			}

			return nil
		}

		if rt := runtimeFromCaller(caller); rt != nil {
			rt.registry.Unregister(rawID)
		}

		return nil
	}

	if err := linker.FuncNewUnchecked("env", "jsReleaseProxy", tys.release, release); err != nil {
		return fmt.Errorf("failed to define jsReleaseProxy: %w", err)
	}

	wait := func(caller *wasmtime.Caller, vals []wasmtime.ValRaw) *wasmtime.Trap {
		rt := runtimeFromCaller(caller)
		if rt == nil {
			return wasmtime.NewTrap("qjs runtime has been released")
		}

		n, err := rt.hostWait(vals[0].I32())
		if err != nil {
			return wasmtime.NewTrap(err.Error())
		}

		vals[0] = wasmtime.ValRawI32(n)

		return nil
	}

	if err := linker.FuncNewUnchecked("env", "jsHostWait", tys.wait, wait); err != nil {
		return fmt.Errorf("failed to define jsHostWait: %w", err)
	}

	pending := func(caller *wasmtime.Caller, vals []wasmtime.ValRaw) *wasmtime.Trap {
		if rt := runtimeFromCaller(caller); rt != nil {
			vals[0] = wasmtime.ValRawI32(rt.hostPending())
		} else {
			vals[0] = wasmtime.ValRawI32(0)
		}

		return nil
	}

	if err := linker.FuncNewUnchecked("env", "jsHostPending", tys.pending, pending); err != nil {
		return fmt.Errorf("failed to define jsHostPending: %w", err)
	}

	if err := defineModuleProxyFuncs(linker, tys); err != nil {
		return err
	}

	return defineAOTProxyFuncs(linker, tys)
}

func defineModuleProxyFuncs(linker *wasmtime.Linker, tys *proxyFuncTypes) error {
	defineFiveArg := func(
		name string,
		ty *wasmtime.FuncType,
		call func(rt *Runtime, arg, a, b, c, d uint32) (uint64, error),
	) error {
		handler := func(caller *wasmtime.Caller, vals []wasmtime.ValRaw) *wasmtime.Trap {
			rt := runtimeFromCaller(caller)
			if rt == nil {
				return wasmtime.NewTrap("qjs runtime has been released")
			}

			res, err := call(rt, uint32(vals[0].I32()), uint32(vals[1].I32()), uint32(vals[2].I32()),
				uint32(vals[3].I32()), uint32(vals[4].I32()))
			if err != nil {
				return wasmtime.NewTrap(err.Error())
			}

			vals[0] = wasmtime.ValRawI64(int64(res))

			return nil
		}

		if err := linker.FuncNewUnchecked("env", name, ty, handler); err != nil {
			return fmt.Errorf("failed to define %s: %w", name, err)
		}

		return nil
	}

	if err := defineFiveArg("jsHostTransform", tys.transform, (*Runtime).hostTransform); err != nil {
		return err
	}

	loadModule := func(caller *wasmtime.Caller, vals []wasmtime.ValRaw) *wasmtime.Trap {
		rt := runtimeFromCaller(caller)
		if rt == nil {
			return wasmtime.NewTrap("qjs runtime has been released")
		}

		code, err := rt.hostLoadModule(uint32(vals[1].I32()), uint32(vals[2].I32()), vals[3].I32() != 0)
		if err != nil {
			return wasmtime.NewTrap(err.Error())
		}

		vals[0] = wasmtime.ValRawI64(int64(code))

		return nil
	}

	if err := linker.FuncNewUnchecked("env", "jsHostLoadModule", tys.loadModule, loadModule); err != nil {
		return fmt.Errorf("failed to define jsHostLoadModule: %w", err)
	}

	return defineFiveArg("jsHostNormalizeModule", tys.normalizeModule, (*Runtime).hostNormalizeModule)
}

func defineAOTProxyFuncs(linker *wasmtime.Linker, tys *proxyFuncTypes) error {
	tierUp := func(caller *wasmtime.Caller, vals []wasmtime.ValRaw) *wasmtime.Trap {
		rt := runtimeFromCaller(caller)
		if rt == nil {
			vals[0] = wasmtime.ValRawI32(0)

			return nil
		}

		n := rt.handleTierUp(
			caller,
			uint32(vals[0].I32()), uint32(vals[1].I32()),
			uint32(vals[2].I32()), uint32(vals[3].I32()),
			uint32(vals[4].I32()),
		)
		vals[0] = wasmtime.ValRawI32(n)

		return nil
	}

	if err := linker.FuncNewUnchecked("env", "jsHostTierUp", tys.tierUp, tierUp); err != nil {
		return fmt.Errorf("failed to define jsHostTierUp: %w", err)
	}

	speculate := func(caller *wasmtime.Caller, vals []wasmtime.ValRaw) *wasmtime.Trap {
		rt := runtimeFromCaller(caller)
		if rt == nil {
			vals[0] = wasmtime.ValRawI32(0)

			return nil
		}

		slot := rt.handleSpeculate(
			caller,
			uint32(vals[0].I32()), uint32(vals[1].I32()),
			uint32(vals[2].I32()), uint32(vals[3].I32()),
		)
		vals[0] = wasmtime.ValRawI32(int32(slot))

		return nil
	}

	if err := linker.FuncNewUnchecked("env", "jsHostSpeculate", tys.speculate, speculate); err != nil {
		return fmt.Errorf("failed to define jsHostSpeculate: %w", err)
	}

	compileRegExp := func(caller *wasmtime.Caller, vals []wasmtime.ValRaw) *wasmtime.Trap {
		rt := runtimeFromCaller(caller)
		if rt == nil {
			vals[0] = wasmtime.ValRawI32(0)

			return nil
		}

		slot := rt.handleCompileRegExp(
			caller,
			uint32(vals[0].I32()), uint32(vals[1].I32()), uint32(vals[2].I32()),
		)
		vals[0] = wasmtime.ValRawI32(int32(slot))

		return nil
	}

	if err := linker.FuncNewUnchecked("env", "jsHostCompileRegExp", tys.compileRegExp, compileRegExp); err != nil {
		return fmt.Errorf("failed to define jsHostCompileRegExp: %w", err)
	}

	return nil
}

// release frees the wasm store and everything it owns without calling into
// wasm, so it is safe on a partially constructed runtime.
func (r *Runtime) release() {
	if r == nil {
		return
	}

	if r.filesystem != nil {
		r.filesystem.Close()
		r.filesystem = nil
	}

	if r.aotLinker != nil {
		r.aotLinker.Close()
		r.aotLinker = nil
	}

	if r.store != nil {
		r.store.Close()
		r.store = nil
	}

	// Release the function slot only after r.store.Close(), so no wasm call
	// from this instance can still observe or recycle this slot.
	if r.funcSlot != 0 {
		r.slotClean.Stop()
		releaseRuntimeSlot(r.funcSlot)
		r.funcSlot = 0
	}

	if r.linker != nil {
		r.linker.Close()
		r.linker = nil
	}

	r.aot.clearOnRelease()
	r.instance = nil
	r.funcs = [numExports]*wasmFunc{}
}

// hashBytes computes a simple hash of the byte slice.
func hashBytes(data []byte) uint64 {
	h := fnv.New64a()
	h.Write(data)

	return h.Sum64()
}

// export identifies a function exported by the QuickJS module. Exports are
// looked up on first use and cached in Runtime.funcs.
type export uint8

const (
	xMalloc export = iota
	xFree
	xStdAwait

	xNewQJS
	xConfigure
	xPrepareSnapshot
	xGetInterruptFlag
	xGetInterruptCounter
	xFlush
	xQJSFree
	xGetContext
	xFreeValue
	xCloneValue

	xGetGlobalObject
	xGetException
	xHasException
	xThrow

	xFreeAtom
	xAtomToValue
	xFreeCString
	xGetProperty
	xToBool

	xEval
	xEvalModuleNS
	xLoad
	xCompile

	xToStringBuf
	xAtomToStringBuf
	xJSONStringifyBuf
	xGetArrayBuffer
	xGetTypedArrayBytes
	xGetTypedArrayInfo
	xGetOwnPropertyAtoms
	xFreeAtoms
	xGetOwnKeysBuf
	xGetErrorInfoBuf
	xGetOwnEntries
	xGetArrayItems
	xFreeValues
	xNewObjectFrom
	xJSFree
	xRunGC
	xMemoryUsage

	xGetPropertyLen
	xSetPropertyLen
	xHasPropertyLen
	xDeletePropertyLen
	xGetPropertyValue
	xSetPropertyValue
	xGetPropertyUint32
	xSetPropertyUint32

	xToInt64
	xToInt32
	xToUint32
	xToFloat64
	xToEpochTime

	xNewStringLen
	xNewObject
	xNewArray
	xNewDate
	xNewError
	xNewBigInt64
	xNewBigUint64
	xNewBigIntDecimal
	xNewArrayBufferCopy
	xParseJSON

	xCall
	xCallConstructor
	xInvokeLen
	xNewGlobal

	xNewGoFunction
	xNewPromiseCapability
	xNewProxyValue
	xGetProxyID
	xGetKind

	xGetABIOffsets
	xBindAOTSlot
	xUnbindAOT
	xUnbindAllAOT
	xUnbindAOTSlots
	xCountActiveAOT
	xDeoptStressState
	xGetFunctionBytecode
	xBindAOTByPtr
	xGetBytecodeCpoolCount
	xGetBytecodeCpool
	xWriteBytecode
	xEvalFunction
	xEvalLoaded
	xSetTierUpThreshold
	xGetTierUpThreshold
	xSetSpeculateThreshold
	xGetSpeculateThreshold
	xSetRegExpThreshold
	xGetRegExpThreshold

	numExports
)

var exportNames = [numExports]string{
	xMalloc:   "malloc",
	xFree:     "free",
	xStdAwait: "qjs_std_await",

	xNewQJS:              "New_QJS",
	xConfigure:           "QJS_Configure",
	xPrepareSnapshot:     "QJS_PrepareSnapshot",
	xGetInterruptFlag:    "QJS_GetInterruptFlag",
	xGetInterruptCounter: "QJS_GetInterruptCounter",
	xFlush:               "QJS_Flush",
	xQJSFree:             "QJS_Free",
	xGetContext:          "QJS_GetContext",
	xFreeValue:           "QJS_FreeValue",
	xCloneValue:          "QJS_CloneValue",

	xGetGlobalObject: "JS_GetGlobalObject",
	xGetException:    "JS_GetException",
	xHasException:    "JS_HasException",
	xThrow:           "JS_Throw",

	xFreeAtom:    "JS_FreeAtom",
	xAtomToValue: "JS_AtomToValue",
	xFreeCString: "JS_FreeCString",
	xGetProperty: "JS_GetProperty",
	xToBool:      "JS_ToBool",

	xEval:         "QJS_Eval",
	xEvalModuleNS: "QJS_EvalModuleNS",
	xLoad:         "QJS_Load",
	xCompile:      "QJS_Compile",

	xToStringBuf:         "QJS_ToStringBuf",
	xAtomToStringBuf:     "QJS_AtomToStringBuf",
	xJSONStringifyBuf:    "QJS_JSONStringifyBuf",
	xGetArrayBuffer:      "QJS_GetArrayBuffer",
	xGetTypedArrayBytes:  "QJS_GetTypedArrayBytes",
	xGetTypedArrayInfo:   "QJS_GetTypedArrayInfo",
	xGetOwnPropertyAtoms: "QJS_GetOwnPropertyAtoms",
	xFreeAtoms:           "QJS_FreeAtoms",
	xGetOwnKeysBuf:       "QJS_GetOwnKeysBuf",
	xGetErrorInfoBuf:     "QJS_GetErrorInfoBuf",
	xGetOwnEntries:       "QJS_GetOwnEntries",
	xGetArrayItems:       "QJS_GetArrayItems",
	xFreeValues:          "QJS_FreeValues",
	xNewObjectFrom:       "QJS_NewObjectFrom",
	xJSFree:              "js_free",
	xRunGC:               "QJS_RunGC",
	xMemoryUsage:         "QJS_MemoryUsage",

	xGetPropertyLen:    "QJS_GetPropertyLen",
	xSetPropertyLen:    "QJS_SetPropertyLen",
	xHasPropertyLen:    "QJS_HasPropertyLen",
	xDeletePropertyLen: "QJS_DeletePropertyLen",
	xGetPropertyValue:  "QJS_GetPropertyValue",
	xSetPropertyValue:  "QJS_SetPropertyValue",
	xGetPropertyUint32: "JS_GetPropertyUint32",
	xSetPropertyUint32: "QJS_SetPropertyUint32",

	xToInt64:     "QJS_ToInt64",
	xToInt32:     "QJS_ToInt32",
	xToUint32:    "QJS_ToUint32",
	xToFloat64:   "QJS_ToFloat64",
	xToEpochTime: "QJS_ToEpochTime",

	xNewStringLen:       "JS_NewStringLen",
	xNewObject:          "JS_NewObject",
	xNewArray:           "JS_NewArray",
	xNewDate:            "JS_NewDate",
	xNewError:           "JS_NewError",
	xNewBigInt64:        "JS_NewBigInt64",
	xNewBigUint64:       "JS_NewBigUint64",
	xNewBigIntDecimal:   "QJS_NewBigIntDecimal",
	xNewArrayBufferCopy: "JS_NewArrayBufferCopy",
	xParseJSON:          "QJS_ParseJSON",

	xCall:            "JS_Call",
	xCallConstructor: "JS_CallConstructor",
	xInvokeLen:       "QJS_InvokeLen",
	xNewGlobal:       "QJS_NewGlobal",

	xNewGoFunction:        "QJS_NewGoFunction",
	xNewPromiseCapability: "JS_NewPromiseCapability",
	xNewProxyValue:        "QJS_NewProxyValue",
	xGetProxyID:           "QJS_GetProxyID",
	xGetKind:              "QJS_GetKind",

	xGetABIOffsets:         "QJS_GetABIOffsets",
	xBindAOTSlot:           "QJS_BindAOTSlot",
	xUnbindAOT:             "QJS_UnbindAOT",
	xUnbindAllAOT:          "QJS_UnbindAllAOT",
	xUnbindAOTSlots:        "QJS_UnbindSlots",
	xCountActiveAOT:        "QJS_CountActiveAOT",
	xDeoptStressState:      "QJS_DeoptStressState",
	xGetFunctionBytecode:   "QJS_GetFunctionBytecode",
	xBindAOTByPtr:          "QJS_BindAOTByPtr",
	xGetBytecodeCpoolCount: "QJS_GetBytecodeCpoolCount",
	xGetBytecodeCpool:      "QJS_GetBytecodeCpool",
	xWriteBytecode:         "QJS_WriteBytecode",
	xEvalFunction:          "JS_EvalFunction",
	xEvalLoaded:            "QJS_EvalLoaded",
	xSetTierUpThreshold:    "QJS_SetTierUpThreshold",
	xGetTierUpThreshold:    "QJS_GetTierUpThreshold",
	xSetSpeculateThreshold: "QJS_SetSpeculateThreshold",
	xGetSpeculateThreshold: "QJS_GetSpeculateThreshold",
	xSetRegExpThreshold:    "QJS_SetRegExpThreshold",
	xGetRegExpThreshold:    "QJS_GetRegExpThreshold",
}

func (x export) String() string { return exportNames[x] }

// wasmFunc is a resolved export of the QuickJS module.
type wasmFunc struct {
	fn *wasmtime.Func
	// size of the args-and-results buffer: max(params, results)
	slots     int
	hasResult bool
	// whether the single result is a 32-bit value that must be zero-extended
	result32 bool
}

// export returns the export x, looking it up on first use.
func (r *Runtime) export(x export) *wasmFunc {
	if f := r.funcs[x]; f != nil {
		return f
	}

	var f *wasmFunc

	if r.meta != nil && r.meta.exports[x].found {
		fn := r.instance.GetFunc(r.store, x.String())
		if fn == nil {
			panic(fmt.Errorf("WASM function %s not found", x))
		}

		em := r.meta.exports[x]
		f = &wasmFunc{
			fn:        fn,
			slots:     em.slots,
			hasResult: em.hasResult,
			result32:  em.result32,
		}
	} else {
		f = r.lookup(x.String())
	}

	r.funcs[x] = f

	return f
}

// lookup resolves the export `name`. It panics if there is none.
func (r *Runtime) lookup(name string) *wasmFunc {
	fn := r.instance.GetFunc(r.store, name)
	if fn == nil {
		panic(fmt.Errorf("WASM function %s not found", name))
	}

	ty := fn.Type(r.store)
	params, results := ty.Params(), ty.Results()
	f := &wasmFunc{
		fn:        fn,
		slots:     max(len(params), len(results)),
		hasResult: len(results) > 0,
	}

	if len(results) == 1 {
		kind := results[0].Kind()
		f.result32 = kind == wasmtime.KindI32 || kind == wasmtime.KindF32
	}

	return f
}

// wasmMemory gives Go access to the linear memory of the QuickJS module.
type wasmMemory struct {
	store *wasmtime.Store
	mem   *wasmtime.Memory
	// data caches a view of the linear memory. The engine is configured so
	// memory never moves, so only the length can become outdated when wasm
	// grows the memory; it is refreshed whenever an access falls outside it.
	data []byte
}

// Size returns the current size of the memory in bytes.
func (m *wasmMemory) Size() uint32 {
	m.data = m.mem.UnsafeData(m.store)

	return uint32(len(m.data))
}

// view returns the `size` bytes of linear memory at `addr`, backed by the
// memory itself, or false if the range is out of bounds.
func (m *wasmMemory) view(addr, size uint32) ([]byte, bool) {
	return m.viewStore(m.store, addr, size)
}

// viewStore is view using store (such as a *wasmtime.Caller during a host
// callback) if the cached linear memory slice needs refreshing after growth.
func (m *wasmMemory) viewStore(store wasmtime.Storelike, addr, size uint32) ([]byte, bool) {
	end := uint64(addr) + uint64(size)
	if end > uint64(len(m.data)) {
		m.data = m.mem.UnsafeData(store)
		if end > uint64(len(m.data)) {
			return nil, false
		}
	}

	return m.data[addr:end:end], true
}

// Temporary buffers for the arguments and results of C calls, such as
// property names and argument arrays, come from a scratch stack in wasm
// memory allocated once per runtime, which saves a malloc and a free call
// per buffer. Calls nest when JavaScript calls back into Go, so buffers must
// be released in the reverse order of their allocation, which deferring the
// release right after the allocation ensures. Buffers that do not fit fall
// back to malloc.

const (
	// scratchSize is the size of the scratch stack.
	scratchSize = 64 << 10
	// outBufSize is the size of the buffers receiving strings and bytes from
	// C helpers; larger results are returned in memory of their own.
	outBufSize = 4 << 10
	// outFailed is the result of a C helper returning a buffer that failed,
	// leaving an exception pending.
	outFailed = math.MaxUint64
)

type scratch struct {
	base uint32 // address of the stack in wasm memory
	top  uint32 // offset of the first free byte
}

// tmp is a temporary buffer from Runtime.alloc.
type tmp struct {
	ptr uint32
	top uint32 // scratch top to restore on drop
	// heap is set for buffers that did not fit and were malloc'd
	heap bool
}

// alloc returns a temporary buffer of n bytes, aligned for 64-bit values.
// The caller releases it with drop.
func (r *Runtime) alloc(n uint32) tmp {
	s := &r.scratch

	start := (s.top + 7) &^ 7
	if uint64(start)+uint64(n) <= scratchSize {
		t := tmp{ptr: s.base + start, top: s.top}
		s.top = start + n

		return t
	}

	return tmp{ptr: uint32(r.malloc(uint64(max(n, 1)))), heap: true}
}

// drop releases a buffer from alloc.
func (r *Runtime) drop(t tmp) {
	if t.heap {
		r.free(uint64(t.ptr))

		return
	}

	r.scratch.top = t.top
}

// view returns the n bytes of wasm memory at ptr. They are only valid until
// the next call into wasm.
func (r *Runtime) view(ptr, n uint32) []byte {
	buf, ok := r.mem.view(ptr, n)
	if !ok {
		panic(fmt.Errorf("%w: %d bytes at %#x", errIndexOutOfRange, n, ptr))
	}

	return buf
}

// push copies b into a temporary buffer, without a NUL terminator.
func (r *Runtime) push[T string | []byte](b T) tmp {
	t := r.alloc(uint32(len(b)))
	copy(r.view(t.ptr, uint32(len(b))), b)

	return t
}

// pushCString copies s into a temporary buffer as a NUL-terminated string.
func (r *Runtime) pushCString(s string) tmp {
	t := r.alloc(uint32(len(s) + 1))
	buf := r.view(t.ptr, uint32(len(s)+1))
	buf[copy(buf, s)] = 0

	return t
}

// pushValues copies JSValues into a temporary array.
func (r *Runtime) pushValues(raws ...uint64) tmp {
	t := r.alloc(uint32(8 * len(raws)))
	buf := r.view(t.ptr, uint32(8*len(raws)))

	for i, raw := range raws {
		binary.LittleEndian.PutUint64(buf[8*i:], raw)
	}

	return t
}

// callOut calls a C helper taking the context and args, and returning
// data in a buffer passed as its last two arguments (see helpers.c). It
// calls fn with the data, which is only valid during the call. release
// frees data that did not fit in the buffer. It reports false if the
// helper failed, leaving an exception pending.
func (r *Runtime) callOut(x export, release func(ptr uint32), fn func([]byte), args ...uint64) bool {
	buf := r.alloc(outBufSize)
	defer r.drop(buf)

	var argv [6]uint64

	argv[0] = r.jsCtx
	n := 1 + copy(argv[1:], args)
	argv[n], argv[n+1] = uint64(buf.ptr), outBufSize

	res := r.call(x, argv[:n+2]...)
	if res == outFailed {
		return false
	}

	ptr, size := uint32(res>>32), uint32(res)
	if ptr == 0 {
		fn(r.view(buf.ptr, size))

		return true
	}

	fn(r.view(ptr, size))
	release(ptr)

	return true
}

// callString is callOut for helpers returning strings from JS_ToCString and
// friends.
func (r *Runtime) callString(x export, arg uint64) (s string, ok bool) {
	ok = r.callOut(x, r.freeCString, func(b []byte) { s = string(b) }, arg)

	return s, ok
}

func (r *Runtime) freeCString(ptr uint32) {
	r.call(xFreeCString, r.jsCtx, uint64(ptr))
}

func (r *Runtime) freePtr(ptr uint32) {
	r.free(uint64(ptr))
}

// Values in bulk. Converting an object or array between Go and JavaScript
// one property at a time takes several calls into wasm per property. The C
// helpers of helpers.c instead fetch or set all of them in one call, through
// buffers of records, and carry strings as UTF-8, so that creating or
// reading a string needs no call of its own.

// notString marks a value record without string contents.
const notString = math.MaxUint32

// bulk holds values fetched in bulk, with the contents of their strings in
// Runtime.bulkStrs from index strs on and their Values in Runtime.bulkVals
// from valStart on. Bulks are freed in the reverse order of their creation,
// as they come from nested conversions.
type bulk struct {
	vals     []Value
	valStart int
	strs     int
}

// bulkValues calls a helper returning value records (see QJS_GetOwnEntries
// in helpers.c), perCount records per unit of the count they start with,
// and returns their values. The values are borrowed: the caller frees them
// with freeBulk. Strings come with their contents, so that String does not
// call into wasm, and objects come with their objectKind pre-populated.
func (r *Runtime) bulkValues(perCount int, x export, args ...uint64) (bulk, error) {
	b := bulk{valStart: len(r.bulkVals), strs: len(r.bulkStrs)}

	ok := r.callOut(x, r.freePtr, func(data []byte) {
		count := int(binary.LittleEndian.Uint32(data[0:4]))
		strOffset := int(binary.LittleEndian.Uint32(data[4:8]))
		total := perCount * count

		r.bulkVals = slices.Grow(r.bulkVals, total)
		r.bulkVals = r.bulkVals[:b.valStart+total]
		b.vals = r.bulkVals[b.valStart : b.valStart+total]

		// Copy only the contiguous UTF-8 string pool (no binary headers).
		var all string
		if strOffset < len(data) {
			all = string(data[strOffset:])
		}

		recPos := 8
		strPos := 0

		for i := range b.vals {
			ref := binary.LittleEndian.Uint64(data[recPos:])
			size := binary.LittleEndian.Uint32(data[recPos+8:])
			kind := binary.LittleEndian.Uint32(data[recPos+12:])
			recPos += 16

			v := Value{rt: r, ref: ref, borrowed: true}
			if kind != 0 {
				v.kindPlus1 = uint8(kind) + 1
			}

			if size != notString {
				r.bulkStrs = append(r.bulkStrs, all[strPos:strPos+int(size)])
				v.bulkStr = uint32(len(r.bulkStrs))
				strPos += int(size)
			}

			b.vals[i] = v
		}
	}, args...)
	if !ok {
		return bulk{}, r.takeException()
	}

	return b, nil
}

// freeBulk frees the values from bulkValues.
func (r *Runtime) freeBulk(b bulk) {
	r.freeRefs(len(b.vals), func(i int) uint64 { return b.vals[i].ref })

	clear(r.bulkStrs[b.strs:])
	r.bulkStrs = r.bulkStrs[:b.strs]

	clear(r.bulkVals[b.valStart:])
	r.bulkVals = r.bulkVals[:b.valStart]
}

// freeRefs frees the n JSValues ref returns in one call into wasm. Like
// freeValue, it is a no-op once the runtime is closed or interrupted.
func (r *Runtime) freeRefs(n int, ref func(i int) uint64) {
	if r.closed || r.interruptErr() != nil {
		return
	}

	count := 0

	for i := range n {
		if hasRefCount(ref(i)) {
			count++
		}
	}

	if count == 0 {
		return
	}

	buf := r.alloc(uint32(8 * count))
	defer r.drop(buf)

	view := r.view(buf.ptr, uint32(8*count))
	count = 0

	for i := range n {
		if raw := ref(i); hasRefCount(raw) {
			binary.LittleEndian.PutUint64(view[8*count:], raw)
			count++
		}
	}

	r.call(xFreeValues, r.jsCtx, uint64(buf.ptr), uint64(count))
}

// Kinds of value in the records of QJS_NewObjectFrom.
const (
	recordValue  = 0 // a JSValue, taken over
	recordString = 1 // UTF-8 of a string to create
)

// objectBuilder collects the properties of an object, or the elements of an
// array, to create it with one call into wasm (see QJS_NewObjectFrom).
type objectBuilder struct {
	rt   *Runtime
	data []byte
	n    int
	refs []uint64 // values taken, freed if the object is not built
}

// newObjectBuilder returns a builder, reusing one released earlier.
func (r *Runtime) newObjectBuilder() *objectBuilder {
	if n := len(r.builders); n > 0 {
		b := r.builders[n-1]
		r.builders = r.builders[:n-1]

		return b
	}

	return &objectBuilder{rt: r}
}

// release frees the values of an object not built and makes the builder
// available again.
func (b *objectBuilder) release() {
	b.rt.freeRefs(len(b.refs), func(i int) uint64 { return b.refs[i] })
	b.data, b.n, b.refs = b.data[:0], 0, b.refs[:0]
	b.rt.builders = append(b.rt.builders, b)
}

// key adds the name of the next property.
func (b *objectBuilder) key(name string) {
	b.data = binary.LittleEndian.AppendUint32(b.data, uint32(len(name)))
	b.data = append(b.data, name...)
}

// value adds the next property value, or element, converted to JavaScript
// with tracker. Strings, booleans and numbers of the basic types are added
// without creating a Value.
func (b *objectBuilder) value(tracker *convTracker, rv reflect.Value) error {
	if rv.Kind() == reflect.Interface {
		rv = rv.Elem()
	}

	var raw uint64

	switch rv.Kind() {
	case reflect.String:
		if rv.Type() != stringType {
			return b.convert(tracker, rv)
		}

		s := rv.String()

		b.data = append(b.data, recordString)
		b.data = binary.LittleEndian.AppendUint32(b.data, uint32(len(s)))
		b.data = append(b.data, s...)
		b.n++

		return nil
	case reflect.Bool:
		raw = uint64(tagBool) << 32
		if rv.Bool() {
			raw |= 1
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		raw = int64Raw(rv.Int())
	case reflect.Uint8, reflect.Uint16, reflect.Uint32:
		raw = int64Raw(int64(rv.Uint()))
	case reflect.Float32, reflect.Float64:
		raw = float64Raw(rv.Float())
	default:
		return b.convert(tracker, rv)
	}

	// Named types may convert differently, such as through methods.
	if rv.Type().PkgPath() != "" {
		return b.convert(tracker, rv)
	}

	b.addRaw(raw)

	return nil
}

// convert adds a value converted by toJsValue.
func (b *objectBuilder) convert(tracker *convTracker, rv reflect.Value) error {
	var v any
	if rv.IsValid() && rv.CanInterface() {
		v = rv.Interface()
	}

	jsVal, err := tracker.toJsValue(b.rt, v)
	if err != nil {
		return err
	}

	raw := jsVal.take()
	b.refs = append(b.refs, raw)
	b.addRaw(raw)

	return nil
}

// addValue adds a Value, which it takes over.
func (b *objectBuilder) addValue(v *Value) {
	raw := v.take()
	b.refs = append(b.refs, raw)
	b.addRaw(raw)
}

func (b *objectBuilder) addRaw(raw uint64) {
	b.data = append(b.data, recordValue)
	b.data = binary.LittleEndian.AppendUint64(b.data, raw)
	b.n++
}

// build creates the object, or the array if array is set, and releases the
// builder.
func (b *objectBuilder) build(array bool) (_ *Value, err error) {
	r := b.rt
	defer b.release()
	defer recoverInterrupt(r, &err)

	data := r.push(b.data)
	defer r.drop(data)

	raw := r.call(xNewObjectFrom, r.jsCtx, boolArg(array), uint64(data.ptr), uint64(b.n))

	// The values belong to the object now, or were freed.
	b.refs = b.refs[:0]

	return r.result(raw)
}
