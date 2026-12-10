package aot

import (
	"container/list"
	"crypto/sha256"
	"sync"

	"github.com/ironpark/qngg/aot/internal/regexpjit"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

// Process-wide bounds of the shared RegExp JIT module cache. Modules still
// installed in some runtime stay alive past eviction until that runtime
// releases them, so these bound what the cache retains for future runtimes,
// not what live runtimes use.
const (
	defaultSharedRegExpModules = 2048
	defaultSharedRegExpBytes   = 64 << 20

	// regexpModuleOverhead is added to every module's size estimate for
	// Wasmtime metadata, trampolines, and page rounding.
	regexpModuleOverhead = 4 << 10

	maxSharedDeclinedRegExps = 8192
)

// regexpModKey identifies the compiled RegExp Wasm module for one libregexp
// bytecode: a SHA-256 over the RegExp compiler version, its ABI options, and
// the bytecode. It depends neither on the Wasmtime engine nor on the host, so
// the same key also names the pattern's persistent cache entry (combined with
// the engine and ABI fingerprint, see regexpPersistKey).
type regexpModKey [sha256.Size]byte

func newRegExpModKey(bc []byte, opts regexpjit.CompileOptions) regexpModKey {
	h := sha256.New()
	h.Write([]byte("qngg-regexpjit-module-v1"))
	hashField(h, []byte(regexpjit.CompilerVersion))
	hashUint(h, uint64(opts.OffCtxInterruptCounter))
	hashField(h, bc)

	var k regexpModKey
	h.Sum(k[:0])

	return k
}

type sharedRegExpKey struct {
	eng *wasmtime.Engine
	key regexpModKey
}

// sharedRegExpModule is one compiled RegExp module shared by every runtime on
// the same Wasmtime engine. Modules are engine-scoped and can be instantiated
// into any number of stores; each runtime that installed the module holds a
// reference until it evicts the pattern or closes, and the module is closed
// once it is neither cached nor referenced.
type sharedRegExpModule struct {
	k    sharedRegExpKey
	mod  *wasmtime.Module
	size int

	// Guarded by regexpModuleCache.mu.
	refs      int
	cached    bool
	elem      *list.Element
	sizeExact bool    // size is the serialized native size, not an estimate
	persisted []Cache // persistent caches known to hold this module
}

// regexpModuleCache is the process-wide, engine-keyed LRU of compiled RegExp
// JIT modules. It is safe for concurrent use by runtimes on any goroutine.
type regexpModuleCache struct {
	mu         sync.Mutex
	byKey      map[sharedRegExpKey]*sharedRegExpModule
	lru        *list.List // front = most recently used; values are *sharedRegExpModule
	bytes      int
	maxEntries int
	maxBytes   int

	// declined holds the keys of bytecodes regexpjit refused to compile so
	// later runtimes skip the code generator for them.
	declined map[regexpModKey]struct{}

	// jobs holds the compilations in progress.
	jobs map[sharedRegExpKey]*regexpJob
}

func newRegExpModuleCache(maxEntries, maxBytes int) *regexpModuleCache {
	return &regexpModuleCache{
		byKey:      make(map[sharedRegExpKey]*sharedRegExpModule),
		lru:        list.New(),
		maxEntries: maxEntries,
		maxBytes:   maxBytes,
		declined:   make(map[regexpModKey]struct{}),
		jobs:       make(map[sharedRegExpKey]*regexpJob),
	}
}

var sharedRegExpModules = newRegExpModuleCache(defaultSharedRegExpModules, defaultSharedRegExpBytes)

// acquire returns the cached module for (eng, key) with a new reference, or
// nil.
func (c *regexpModuleCache) acquire(eng *wasmtime.Engine, key regexpModKey) *sharedRegExpModule {
	c.mu.Lock()
	defer c.mu.Unlock()

	e := c.byKey[sharedRegExpKey{eng: eng, key: key}]
	if e == nil {
		return nil
	}

	e.refs++
	c.lru.MoveToFront(e.elem)

	return e
}

// add caches mod under (eng, key), taking ownership of mod, and returns the
// entry with a new reference. If another runtime cached the same key first,
// mod is closed and the existing entry is returned instead.
func (c *regexpModuleCache) add(
	eng *wasmtime.Engine, key regexpModKey, mod *wasmtime.Module, size int,
) *sharedRegExpModule {
	k := sharedRegExpKey{eng: eng, key: key}

	c.mu.Lock()

	if e := c.byKey[k]; e != nil {
		e.refs++
		c.lru.MoveToFront(e.elem)
		c.mu.Unlock()
		mod.Close()

		return e
	}

	e := &sharedRegExpModule{k: k, mod: mod, size: size + regexpModuleOverhead, refs: 1, cached: true}
	e.elem = c.lru.PushFront(e)
	c.byKey[k] = e
	c.bytes += e.size
	victims := c.evictLocked()

	c.mu.Unlock()

	closeRegExpModules(victims)

	return e
}

// release drops one reference taken by acquire or add.
func (c *regexpModuleCache) release(e *sharedRegExpModule) {
	if e == nil {
		return
	}

	c.mu.Lock()

	e.refs--
	closeNow := e.refs == 0 && !e.cached

	c.mu.Unlock()

	if closeNow {
		e.mod.Close()
	}
}

// evictLocked uncaches least-recently-used entries until the cache is within
// bounds and returns the modules no runtime references any more, which the
// caller closes after unlocking.
func (c *regexpModuleCache) evictLocked() []*wasmtime.Module {
	var victims []*wasmtime.Module

	for c.lru.Len() > 1 && (c.lru.Len() > c.maxEntries || c.bytes > c.maxBytes) {
		back := c.lru.Back()
		e, _ := back.Value.(*sharedRegExpModule)

		c.lru.Remove(back)
		delete(c.byKey, e.k)
		c.bytes -= e.size
		e.cached = false
		e.elem = nil

		if e.refs == 0 {
			victims = append(victims, e.mod)
		}
	}

	return victims
}

func (c *regexpModuleCache) isDeclined(key regexpModKey) bool {
	c.mu.Lock()
	_, ok := c.declined[key]
	c.mu.Unlock()

	return ok
}

func (c *regexpModuleCache) markDeclined(key regexpModKey) {
	c.mu.Lock()
	if len(c.declined) >= maxSharedDeclinedRegExps {
		clear(c.declined)
	}

	c.declined[key] = struct{}{}
	c.mu.Unlock()
}

// setLimits changes the cache bounds, evicting as needed. Used by tests.
func (c *regexpModuleCache) setLimits(maxEntries, maxBytes int) {
	c.mu.Lock()
	c.maxEntries = maxEntries
	c.maxBytes = maxBytes
	victims := c.evictLocked()
	c.mu.Unlock()

	closeRegExpModules(victims)
}

// reset uncaches every entry and forgets declined bytecodes, as a new process
// would start. Referenced modules stay alive until released. Used by tests.
func (c *regexpModuleCache) reset() {
	c.mu.Lock()

	var victims []*wasmtime.Module

	for el := c.lru.Front(); el != nil; el = el.Next() {
		e, _ := el.Value.(*sharedRegExpModule)
		e.cached = false
		e.elem = nil

		if e.refs == 0 {
			victims = append(victims, e.mod)
		}
	}

	c.lru.Init()
	clear(c.byKey)
	clear(c.declined)
	c.bytes = 0

	c.mu.Unlock()

	closeRegExpModules(victims)
}

// stats reports the number of cached modules and their estimated size.
func (c *regexpModuleCache) stats() (entries, bytes int) {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.lru.Len(), c.bytes
}

func closeRegExpModules(mods []*wasmtime.Module) {
	for _, m := range mods {
		m.Close()
	}
}
