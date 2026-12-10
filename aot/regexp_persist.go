package aot

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"slices"

	"github.com/ironpark/qngg/internal/aotbridge"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

// Persistent (cross-process) caching of compiled RegExp JIT modules in a
// Cache, next to the baseline and Tier 2 artifacts of the same runtime.

const (
	regexpCacheKeyDomain   = "qngg-aot-regexp-cache-v1"
	regexpArtifactMagic    = "QRX1"
	regexpDeclinedArtifact = "QRX0" // regexpjit declined the bytecode
	regexpExecExport       = "exec"
	regexpExecParamCount   = 8
	maxRegExpPersistCaches = 4
)

// regexpPersistPrefix fingerprints everything besides the pattern that a
// serialized RegExp module depends on: the Wasmtime build and target, the
// engine settings, and the QuickJS AOT ABI it links against.
func regexpPersistPrefix(engineProfile string, abi aotbridge.ABIOffsets) []byte {
	h := sha256.New()
	h.Write([]byte(regexpCacheKeyDomain))
	hashField(h, []byte(wasmtime.Version))
	hashField(h, []byte(runtime.GOOS))
	hashField(h, []byte(runtime.GOARCH))
	hashField(h, []byte(engineProfile))
	hashUint(h, uint64(abi.Version))
	hashUint(h, uint64(abi.FieldCount))
	hashUint(h, abi.Hash)

	return h.Sum(nil)
}

// regexpPersistKey is the Cache key of the module for modKey (which covers
// regexpjit.CompilerVersion, the compile options, and the bytecode).
func regexpPersistKey(prefix []byte, modKey regexpModKey) CacheKey {
	h := sha256.New()
	hashField(h, prefix)
	hashField(h, modKey[:])

	var key CacheKey
	h.Sum(key[:0])

	return key
}

// load deserializes the job's module from the persistent cache of the runtime
// that started it and adds it to the process-wide module cache. It reports
// whether the cache settled the job: with a module (j.loaded) or a stored
// decline (j.declined). Rejected artifacts are reported and recompiled.
func (c *regexpModuleCache) load(j *regexpJob) bool {
	if j.cache == nil {
		return false
	}

	mod, size, err := loadRegExpArtifact(j.k.eng, j.cache, regexpPersistKey(j.prefix, j.k.key))
	if err != nil {
		switch {
		case errors.Is(err, errRegExpDeclined):
			c.markDeclined(j.k.key)

			j.declined = true

			return true
		case !errors.Is(err, errCacheMiss):
			reportCacheError(j.cache, err)
		}

		return false
	}

	e := c.add(j.k.eng, j.k.key, mod, size)
	c.markPersisted(e, j.cache, size)
	c.release(e)

	j.loaded = true

	return true
}

// persist stores e's native code in the runtime's Cache unless it was already
// stored there or loaded from it.
func (m *regexpManager) persist(e *sharedRegExpModule) {
	persistRegExpModule(m.cache, m.persistPrefix, e)
}

// persistRegExpModule stores e's native code in cache (if non-nil) unless it
// was already stored there or loaded from it. It may run on any goroutine.
func persistRegExpModule(cache Cache, prefix []byte, e *sharedRegExpModule) {
	if cache == nil || !sharedRegExpModules.needsPersist(e, cache) {
		return
	}

	native, err := e.mod.Serialize()
	if err != nil {
		reportCacheError(cache, fmt.Errorf("aot: regexp cache: serialize: %w", err))

		return
	}

	cache.Put(regexpPersistKey(prefix, e.k.key), encodeRegExpArtifact(native))
	sharedRegExpModules.markPersisted(e, cache, len(native))
}

// errRegExpDeclined reports a cached decline of the bytecode by regexpjit.
var errRegExpDeclined = errors.New("aot: regexp declined")

// persistRegExpDecline records in cache (if non-nil) that regexpjit declines
// the bytecode of modKey, so later processes skip it without compiling.
func persistRegExpDecline(cache Cache, prefix []byte, modKey regexpModKey) {
	if cache != nil {
		cache.Put(regexpPersistKey(prefix, modKey), []byte(regexpDeclinedArtifact))
	}
}

func encodeRegExpArtifact(native []byte) []byte {
	buf := make([]byte, 0, len(regexpArtifactMagic)+len(native))
	buf = append(buf, regexpArtifactMagic...)

	return append(buf, native...)
}

func loadRegExpArtifact(eng *wasmtime.Engine, cache Cache, key CacheKey) (*wasmtime.Module, int, error) {
	payload, ok := cache.Get(key)
	if !ok {
		return nil, 0, errCacheMiss
	}

	if string(payload) == regexpDeclinedArtifact {
		return nil, 0, errRegExpDeclined
	}

	if len(payload) <= len(regexpArtifactMagic) || string(payload[:len(regexpArtifactMagic)]) != regexpArtifactMagic {
		return nil, 0, fmt.Errorf("%w: bad regexp artifact magic", errCacheArtifact)
	}

	native := payload[len(regexpArtifactMagic):]

	mod, err := wasmtime.NewModuleDeserialize(eng, native)
	if err != nil {
		return nil, 0, fmt.Errorf("%w: deserialize regexp: %w", errCacheArtifact, err)
	}

	if err := checkRegExpModuleABI(mod); err != nil {
		mod.Close()

		return nil, 0, fmt.Errorf("%w: %w", errCacheArtifact, err)
	}

	return mod, len(native), nil
}

// checkRegExpModuleABI verifies that a deserialized RegExp module imports
// only qjs.wasm's memory and the libregexp helpers regexpjit may call, and
// exports exactly the exec function C calls through the indirect table.
func checkRegExpModuleABI(mod *wasmtime.Module) error {
	allowed := map[string]abiExportKind{
		"memory":                        abiExportMemory,
		"qjs_rt_lre_check_timeout":      abiExportFunc,
		"qjs_rt_lre_canonicalize":       abiExportFunc,
		"qjs_rt_lre_is_space_non_ascii": abiExportFunc,
	}

	for _, imp := range mod.Imports() {
		namePtr := imp.Name()
		if imp.Module() != aotbridge.QJSImportModule || namePtr == nil {
			return fmt.Errorf("%w: unexpected regexp import module %q", errABIMismatch, imp.Module())
		}

		kind, ok := allowed[*namePtr]
		if !ok {
			return fmt.Errorf("%w: unexpected regexp import %q", errABIMismatch, *namePtr)
		}

		delete(allowed, *namePtr)

		if err := checkBaselineImportKind(imp, *namePtr, kind); err != nil {
			return err
		}
	}

	exports := mod.Exports()
	if len(exports) != 1 || exports[0].Name() != regexpExecExport {
		return fmt.Errorf("%w: regexp module must export only %q", errABIMismatch, regexpExecExport)
	}

	ft := exports[0].Type().FuncType()
	if ft == nil || len(ft.Params()) != regexpExecParamCount || len(ft.Results()) != 1 {
		return fmt.Errorf("%w: regexp export %q has unexpected signature", errABIMismatch, regexpExecExport)
	}

	for _, p := range append(ft.Params(), ft.Results()...) {
		if p.Kind() != wasmtime.KindI32 {
			return fmt.Errorf("%w: regexp export %q has unexpected signature", errABIMismatch, regexpExecExport)
		}
	}

	return nil
}

// needsPersist reports whether e's native code has not been stored in, or
// loaded from, cache yet. Caches whose dynamic type is not comparable cannot
// be tracked and are only written when a pattern is compiled.
func (c *regexpModuleCache) needsPersist(e *sharedRegExpModule, cache Cache) bool {
	if !reflect.TypeOf(cache).Comparable() {
		return false
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	return !slices.Contains(e.persisted, cache) && len(e.persisted) < maxRegExpPersistCaches
}

// markPersisted records that cache holds e's native code and, the first time
// its serialized size is known, replaces e's size estimate with it.
func (c *regexpModuleCache) markPersisted(e *sharedRegExpModule, cache Cache, nativeSize int) {
	trackable := reflect.TypeOf(cache).Comparable()

	c.mu.Lock()
	defer c.mu.Unlock()

	if trackable && len(e.persisted) < maxRegExpPersistCaches {
		e.persisted = append(e.persisted, cache)
	}

	if !e.sizeExact {
		newSize := nativeSize + regexpModuleOverhead
		if e.cached {
			c.bytes += newSize - e.size
		}

		e.size = newSize
		e.sizeExact = true
	}
}
