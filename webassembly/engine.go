package webassembly

import (
	"crypto/sha256"
	"fmt"
	"runtime"
	"sync"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/internal/hoststack"
	"github.com/ironpark/qngg/internal/wasmengine"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

const (
	cacheKeyDomain  = "qngg-webassembly-cache-v1"
	guestEngineSpec = "epoch=1;parallel=0;bulk=1;mv=1;ref=1;simd=1;tail=1;threads=0"
)

var (
	guestEngineOnce sync.Once
	guestEngine     *wasmtime.Engine

	bootstrapProgOnce sync.Once
	bootstrapProg     *qngg.Program
	errBootstrapProg  error
)

// getGuestEngine returns the shared interruptible, non-parallel Wasmtime Engine
// dedicated to guest WebAssembly modules.
func getGuestEngine() *wasmtime.Engine {
	guestEngineOnce.Do(func() {
		cfg := wasmengine.NewConfig()
		cfg.SetEpochInterruption(true)
		cfg.SetParallelCompilation(false)
		cfg.SetMaxWasmStack(min(hoststack.ThreadStackSize()/2, 2<<20))
		cfg.SetWasmBulkMemory(true)
		cfg.SetWasmMultiValue(true)
		cfg.SetWasmReferenceTypes(true)
		cfg.SetWasmSIMD(true)
		cfg.SetWasmTailCall(true)
		cfg.SetWasmThreads(false)
		guestEngine = wasmtime.NewEngineWithConfig(cfg)
	})

	return guestEngine
}

func getBootstrapProgram() (*qngg.Program, error) {
	bootstrapProgOnce.Do(func() {
		var err error

		bootstrapProg, err = qngg.Compile(bootstrapJS, qngg.WithFilename("<qngg:webassembly>"))
		if err != nil {
			errBootstrapProg = fmt.Errorf("compile bootstrap: %w", err)
		}
	})

	return bootstrapProg, errBootstrapProg
}

func moduleCacheKey(wasmBytes []byte) qngg.CacheKey {
	h := sha256.New()
	_, _ = h.Write([]byte(cacheKeyDomain))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(wasmtime.Version))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(runtime.GOOS))
	_, _ = h.Write([]byte{'/'})
	_, _ = h.Write([]byte(runtime.GOARCH))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(guestEngineSpec))
	_, _ = h.Write([]byte{';'})
	_, _ = h.Write([]byte(wasmengine.Profile))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(wasmBytes)

	var key qngg.CacheKey
	h.Sum(key[:0])

	return key
}

// compileModuleDetached compiles wasmBytes on engine (with optional cache) and
// scans section metadata without touching any Runtime or Env state, so it is
// safe to invoke concurrently from background goroutines.
func compileModuleDetached(
	engine *wasmtime.Engine,
	cache qngg.Cache,
	wasmBytes []byte,
) (*wasmtime.Module, moduleMeta, bool, error) {
	var (
		cacheKey qngg.CacheKey
		hasCache = cache != nil
	)

	if hasCache {
		cacheKey = moduleCacheKey(wasmBytes)
		if encoded, ok := cache.Get(cacheKey); ok && len(encoded) > 0 {
			mod, err := wasmtime.NewModuleDeserialize(engine, encoded)
			if err == nil {
				return mod, scanModuleMeta(wasmBytes), true, nil
			}
		}
	}

	mod, err := wasmtime.NewModule(engine, wasmBytes)
	if err != nil {
		return nil, moduleMeta{}, false, fmt.Errorf("%w", err)
	}

	if hasCache {
		if encoded, err := mod.Serialize(); err == nil && len(encoded) > 0 {
			cache.Put(cacheKey, encoded)
		}
	}

	return mod, scanModuleMeta(wasmBytes), false, nil
}

func (e *Env) compileModule(wasmBytes []byte) (*wasmtime.Module, moduleMeta, error) {
	mod, meta, cacheHit, err := compileModuleDetached(e.engine, e.cfg.cache, wasmBytes)
	if err != nil {
		return nil, moduleMeta{}, err
	}

	e.stats.CompiledModules++
	if cacheHit {
		e.stats.CacheHits++
	}

	return mod, meta, nil
}

func (e *Env) storePendingModule(mod *wasmtime.Module, meta moduleMeta, cacheHit bool) (uint32, bool) {
	e.pendingMu.Lock()
	defer e.pendingMu.Unlock()

	if e.pendingClosed {
		return 0, false
	}

	e.nextPendingID++
	id := e.nextPendingID
	e.pendingMods[id] = &pendingModule{
		mod:      mod,
		meta:     meta,
		cacheHit: cacheHit,
	}

	return id, true
}

func (e *Env) popPendingModule(id uint32) (*pendingModule, bool) {
	e.pendingMu.Lock()
	defer e.pendingMu.Unlock()

	pm, ok := e.pendingMods[id]
	if ok {
		delete(e.pendingMods, id)
	}

	return pm, ok
}
