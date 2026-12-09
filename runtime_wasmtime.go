package qngg

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"os"
	"runtime"
	"sync"
	"weak"

	"github.com/ironpark/qngg/internal/wasmcache"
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
var maxWasmStack = min(threadStackSize()/2, 2<<20)

// defaultMaxStackSize is the QuickJS stack limit used when
// Config.MaxStackSize is not set: 96 KiB with a 2 MiB maxWasmStack. QuickJS
// only measures the C stack in linear memory, but compiled wasm also uses
// native stack for every call: 2-3 times as much in JavaScript calls, and up
// to 17 times as much in the recursive descent of the parser and of
// JSON.parse and JSON.stringify (measured on amd64 and arm64, with epoch
// interruption). A 21st of maxWasmStack keeps all of them below it, so that
// they throw a RangeError instead of trapping.
var defaultMaxStackSize = maxWasmStack / 64 * 3

// moduleKey identifies a compiled QuickJS module: the wasm bytes it was built
// from and whether it was compiled for an engine with epoch interruption.
type moduleKey struct {
	hash          uint64
	interruptible bool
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

var (
	compilationMutex sync.Mutex
	compiledModules  = map[moduleKey]*wasmtime.Module{}
	engines          [2]*wasmtime.Engine
	proxyTypes       [2]*proxyFuncTypes
	embeddedHash     = sync.OnceValue(func() uint64 { return hashBytes(wasmBytes) })
)

func engineIndex(interruptible bool) int {
	if interruptible {
		return 1
	}

	return 0
}

// getEngine returns the shared engine, creating it on first use. Engines that
// support interrupting wasm when a context is canceled are kept separate,
// since epoch interruption adds checks to the generated code.
// Caller must hold compilationMutex.
func getEngine(interruptible bool) *wasmtime.Engine {
	idx := engineIndex(interruptible)
	if engines[idx] == nil {
		config := wasmtime.NewConfig()
		config.SetEpochInterruption(interruptible)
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
func getProxyTypes(interruptible bool) *proxyFuncTypes {
	compilationMutex.Lock()
	defer compilationMutex.Unlock()

	idx := engineIndex(interruptible)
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

// getCompiledModule returns the compiled QuickJS module for the given wasm
// bytes, whose hash is `hash`, reusing an in-memory or on-disk compilation
// when allowed.
func getCompiledModule(
	interruptible bool,
	disableBuildCache bool,
	cache Cache,
	cacheDir string,
	qjsBytes []byte,
	hash uint64,
) (*wasmtime.Engine, *wasmtime.Module, error) {
	compilationMutex.Lock()
	defer compilationMutex.Unlock()

	engine := getEngine(interruptible)

	key := moduleKey{hash: hash, interruptible: interruptible}
	if module, ok := compiledModules[key]; ok && !disableBuildCache {
		return engine, module, nil
	}

	var (
		store    *wasmcache.Dir
		cacheKey wasmcache.Key
	)

	if cache != nil {
		cacheKey = qjsCacheKey(qjsBytes, interruptible)
	} else if cacheDir != "" {
		var err error

		store, err = wasmcache.NewDir(wasmcache.Config{
			Dir:   cacheDir,
			Ext:   ".cwasm",
			Magic: "QQJS1",
		})
		if err != nil {
			return nil, nil, fmt.Errorf("failed to create compilation cache with dir %s: %w", cacheDir, err)
		}

		if err := store.EnsureDir(); err != nil {
			return nil, nil, fmt.Errorf("failed to create compilation cache with dir %s: %w", cacheDir, err)
		}

		cacheKey = qjsCacheKey(qjsBytes, interruptible)
	}

	module, err := loadOrCompileModule(engine, qjsBytes, cache, store, cacheKey)
	if err != nil {
		return nil, nil, err
	}

	compiledModules[key] = module

	return engine, module, nil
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
	r.store = wasmtime.NewStore(r.engine)

	if r.config.strictInterruption() {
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

	r.linker = wasmtime.NewLinker(r.engine)
	if err := r.linker.DefineWasi(); err != nil {
		return fmt.Errorf("failed to instantiate WASI: %w", err)
	}

	if r.config.fs != nil {
		if err := r.defineFilesystem(module); err != nil {
			return fmt.Errorf("failed to setup filesystem: %w", err)
		}
	}

	if err := r.defineProxy(); err != nil {
		return fmt.Errorf("failed to setup host module: %w", err)
	}

	if r.instance, err = r.linker.Instantiate(r.store, module); err != nil {
		return fmt.Errorf("failed to instantiate module: %w", err)
	}

	r.stack = r.findStack()

	return nil
}

// cStack locates the C stack of the QuickJS module in linear memory: the
// mutable __stack_pointer global and the bounds of the stack, which wasm-ld
// exports as immutable globals holding the addresses __stack_low and
// __stack_high. The zero value means the module does not export them.
type cStack struct {
	pointer   *wasmtime.Global
	low, high uint32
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
	if sp := s.sp(r.store); s.low >= s.high || sp < s.low || sp > s.high {
		return cStack{}
	}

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

// defineProxy links the imports through which QuickJS calls Go:
//
//	JSValue jsFunctionProxy(JSContext *ctx, JSValueConst this, int argc, JSValueConst *argv,
//	                        uint32_t id, JSValue *resolvers);
//	void jsReleaseProxy(uint32_t id);
//	int jsHostWait(int timeout_ms);
//	int jsHostPending(void);
//	JSValue jsHostTransform(JSContext *ctx, const char *name, size_t name_len,
//	                        const char *src, size_t src_len);
//	JSValue jsHostLoadModule(JSContext *ctx, const char *name, size_t name_len, int is_json);
func (r *Runtime) defineProxy() error {
	tys := getProxyTypes(r.config.strictInterruption())

	// The handlers live in a process-wide registry until the linker is
	// freed, so they must not keep the runtime alive: a runtime that is
	// dropped without Close is then still collected, and its finalizers
	// free the linker.
	weakRuntime := weak.Make(r)

	call := func(_ *wasmtime.Caller, vals []wasmtime.ValRaw) *wasmtime.Trap {
		rt := weakRuntime.Value()
		if rt == nil {
			return wasmtime.NewTrap("qjs runtime has been released")
		}

		rs, err := rt.callGoFunction(uint64(vals[1].I64()),
			uint32(vals[2].I32()), uint32(vals[3].I32()), uint32(vals[4].I32()), uint32(vals[5].I32()))
		if err != nil {
			return wasmtime.NewTrap(err.Error())
		}

		vals[0] = wasmtime.ValRawI64(int64(rs))

		return nil
	}

	if err := r.linker.FuncNewUnchecked("env", "jsFunctionProxy", tys.call, call); err != nil {
		return fmt.Errorf("failed to define jsFunctionProxy: %w", err)
	}

	release := func(_ *wasmtime.Caller, vals []wasmtime.ValRaw) *wasmtime.Trap {
		if rt := weakRuntime.Value(); rt != nil {
			rt.registry.Unregister(uint32(vals[0].I32()))
		}

		return nil
	}

	if err := r.linker.FuncNewUnchecked("env", "jsReleaseProxy", tys.release, release); err != nil {
		return fmt.Errorf("failed to define jsReleaseProxy: %w", err)
	}

	wait := func(_ *wasmtime.Caller, vals []wasmtime.ValRaw) *wasmtime.Trap {
		rt := weakRuntime.Value()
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

	if err := r.linker.FuncNewUnchecked("env", "jsHostWait", tys.wait, wait); err != nil {
		return fmt.Errorf("failed to define jsHostWait: %w", err)
	}

	pending := func(_ *wasmtime.Caller, vals []wasmtime.ValRaw) *wasmtime.Trap {
		if rt := weakRuntime.Value(); rt != nil {
			vals[0] = wasmtime.ValRawI32(rt.hostPending())
		} else {
			vals[0] = wasmtime.ValRawI32(0)
		}

		return nil
	}

	if err := r.linker.FuncNewUnchecked("env", "jsHostPending", tys.pending, pending); err != nil {
		return fmt.Errorf("failed to define jsHostPending: %w", err)
	}

	if err := r.defineModuleProxy(tys, weakRuntime); err != nil {
		return err
	}

	return r.defineAOTProxy(tys, weakRuntime)
}

func (r *Runtime) defineModuleProxy(tys *proxyFuncTypes, weakRuntime weak.Pointer[Runtime]) error {
	defineFourArg := func(
		name string,
		ty *wasmtime.FuncType,
		call func(rt *Runtime, a, b, c, d uint32) (uint64, error),
	) error {
		handler := func(_ *wasmtime.Caller, vals []wasmtime.ValRaw) *wasmtime.Trap {
			rt := weakRuntime.Value()
			if rt == nil {
				return wasmtime.NewTrap("qjs runtime has been released")
			}

			res, err := call(rt, uint32(vals[1].I32()), uint32(vals[2].I32()),
				uint32(vals[3].I32()), uint32(vals[4].I32()))
			if err != nil {
				return wasmtime.NewTrap(err.Error())
			}

			vals[0] = wasmtime.ValRawI64(int64(res))

			return nil
		}

		if err := r.linker.FuncNewUnchecked("env", name, ty, handler); err != nil {
			return fmt.Errorf("failed to define %s: %w", name, err)
		}

		return nil
	}

	if err := defineFourArg("jsHostTransform", tys.transform, (*Runtime).hostTransform); err != nil {
		return err
	}

	loadModule := func(_ *wasmtime.Caller, vals []wasmtime.ValRaw) *wasmtime.Trap {
		rt := weakRuntime.Value()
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

	if err := r.linker.FuncNewUnchecked("env", "jsHostLoadModule", tys.loadModule, loadModule); err != nil {
		return fmt.Errorf("failed to define jsHostLoadModule: %w", err)
	}

	return defineFourArg("jsHostNormalizeModule", tys.normalizeModule, (*Runtime).hostNormalizeModule)
}

func (r *Runtime) defineAOTProxy(tys *proxyFuncTypes, weakRuntime weak.Pointer[Runtime]) error {
	tierUp := func(caller *wasmtime.Caller, vals []wasmtime.ValRaw) *wasmtime.Trap {
		rt := weakRuntime.Value()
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

	if err := r.linker.FuncNewUnchecked("env", "jsHostTierUp", tys.tierUp, tierUp); err != nil {
		return fmt.Errorf("failed to define jsHostTierUp: %w", err)
	}

	speculate := func(caller *wasmtime.Caller, vals []wasmtime.ValRaw) *wasmtime.Trap {
		rt := weakRuntime.Value()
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

	if err := r.linker.FuncNewUnchecked("env", "jsHostSpeculate", tys.speculate, speculate); err != nil {
		return fmt.Errorf("failed to define jsHostSpeculate: %w", err)
	}

	compileRegExp := func(caller *wasmtime.Caller, vals []wasmtime.ValRaw) *wasmtime.Trap {
		rt := weakRuntime.Value()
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

	if err := r.linker.FuncNewUnchecked("env", "jsHostCompileRegExp", tys.compileRegExp, compileRegExp); err != nil {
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
