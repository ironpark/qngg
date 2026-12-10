package webassembly

import (
	"crypto/sha256"
	"fmt"
	"runtime"
	"sync"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/internal/hoststack"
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
		cfg := wasmtime.NewConfig()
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
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(wasmBytes)

	var key qngg.CacheKey
	h.Sum(key[:0])

	return key
}

func (e *Env) compileModule(wasmBytes []byte) (*wasmtime.Module, error) {
	var (
		cacheKey qngg.CacheKey
		hasCache = e.cfg.cache != nil
	)

	if hasCache {
		cacheKey = moduleCacheKey(wasmBytes)
		if encoded, ok := e.cfg.cache.Get(cacheKey); ok && len(encoded) > 0 {
			mod, err := wasmtime.NewModuleDeserialize(e.engine, encoded)
			if err == nil {
				e.stats.CacheHits++
				e.stats.CompiledModules++

				return mod, nil
			}
		}
	}

	mod, err := wasmtime.NewModule(e.engine, wasmBytes)
	if err != nil {
		return nil, fmt.Errorf("%w", err)
	}

	e.stats.CompiledModules++

	if hasCache {
		if encoded, err := mod.Serialize(); err == nil && len(encoded) > 0 {
			e.cfg.cache.Put(cacheKey, encoded)
		}
	}

	return mod, nil
}
