package aot

import (
	"container/list"
	"errors"
	"fmt"
	"sync"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/regexpjit"
	"github.com/ironpark/qngg/internal/aotbridge"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

const (
	// DefaultRegExpThreshold is the default number of executions of a RegExp
	// bytecode before it is JIT-compiled to Core WebAssembly.
	DefaultRegExpThreshold uint16 = 2

	// DefaultMaxRegExpSlots is the default per-runtime bound on indirect table
	// slots used by compiled RegExp Wasm functions.
	DefaultMaxRegExpSlots = 512

	maxDeclinedRegExps = 2048
)

// RegExpConfig configures dedicated WebAssembly RegExp JIT compilation.
type RegExpConfig struct {
	// Threshold is the per-pattern execution count before QuickJS triggers
	// synchronous RegExp JIT compilation. Zero selects DefaultRegExpThreshold.
	Threshold uint16

	// MaxSlots bounds the number of __indirect_function_table slots held by
	// compiled RegExp functions in this runtime. Zero selects
	// DefaultMaxRegExpSlots. The runtime's MaxAOTTableSlots cap is always
	// respected.
	MaxSlots int

	// Cache, if non-nil, stores and reuses the serialized native code of
	// compiled RegExp modules across processes. Takes precedence over
	// CacheDir; when both are unset, the runtime's qngg.WithCache is used.
	Cache Cache

	// CacheDir, if non-empty and Cache is nil, opens a private on-disk
	// DirCache at CacheDir (see BaselineConfig.CacheDir).
	CacheDir string
}

// RegExpStats reports compilation and cache activity for the RegExp JIT.
type RegExpStats struct {
	// CompiledPatterns is the total number of distinct RegExp bytecodes whose
	// compiled Wasm was installed in __indirect_function_table, whether this
	// runtime compiled it (NativeCompiles) or reused it (SharedModuleHits).
	CompiledPatterns int
	// DeclinedPatterns is the number of RegExp bytecodes declined (for example
	// backreferences, lookbehind, or oversized patterns) and left on lre_exec.
	DeclinedPatterns int
	// CacheHits is the number of host compilation requests satisfied directly
	// from the per-runtime content-addressed RegExp slot cache.
	CacheHits int
	// NativeCompiles is the number of RegExp modules this runtime compiled to
	// native code with Cranelift. Patterns found in the process-wide module
	// cache are not compiled again.
	NativeCompiles int
	// SharedModuleHits is the number of patterns installed from the
	// process-wide cache of compiled RegExp modules, which runtimes on the same
	// Wasmtime engine share, without compiling them.
	SharedModuleHits int
	// PersistentCacheHits is the number of patterns whose native code was
	// loaded from the persistent Cache (RegExpConfig.Cache, the AOT config's
	// Cache, or qngg.WithCache) instead of being compiled.
	PersistentCacheHits int
	// EvictedPatterns is the number of least-recently-used compiled RegExp
	// slots evicted and recycled to stay within MaxSlots or MaxAOTTableSlots.
	EvictedPatterns int
	// ActiveSlots is the number of compiled RegExp table slots currently live.
	ActiveSlots int
}

// RegExpController manages standalone WebAssembly RegExp JIT compilation on a
// qngg.Runtime.
//
// A RegExpController follows the single-goroutine discipline of its owning
// Runtime. Calling Close disables the RegExp JIT (unless another active owner
// such as a BaselineBinding is using it), unbinds compiled RegExp slots,
// recycles their table slots, and releases the runtime's references to their
// Wasmtime modules. Close is idempotent and safe after Runtime.Close,
// Runtime.Snapshot, or Runtime.Restore.
//
// Compiled RegExp modules are shared process-wide: every runtime on the same
// Wasmtime engine (that is, with the same interruption configuration) reuses a
// pattern's native code once any runtime compiled it, so only instantiation
// and a table slot remain per runtime. The shared cache keeps a bounded
// number of modules in least-recently-used order; modules still installed in
// some runtime stay alive until that runtime evicts them or closes.
type RegExpController struct {
	mgr    *regexpManager
	closed bool
}

// EnableRegExpJIT enables dedicated WebAssembly JIT compilation for hot QuickJS
// RegExp patterns on rt. At most one RegExpConfig may be supplied.
func EnableRegExpJIT(rt *qngg.Runtime, cfg ...RegExpConfig) (*RegExpController, error) {
	if rt == nil {
		return nil, errors.New("aot: nil runtime")
	}

	var c RegExpConfig

	switch len(cfg) {
	case 0:
	case 1:
		c = cfg[0]
	default:
		return nil, errors.New("aot: more than one RegExpConfig")
	}

	host, err := aotbridge.HostFor(rt)
	if err != nil {
		return nil, fmt.Errorf("aot: regexp jit host: %w", err)
	}

	cache, err := resolveBaselineCache(c.Cache, c.CacheDir, host)
	if err != nil {
		return nil, err
	}

	mgr, err := getOrCreateRegExpManager(host, regexpManagerConfig{
		threshold: c.Threshold,
		maxSlots:  c.MaxSlots,
		cache:     cache,
	})
	if err != nil {
		return nil, err
	}

	ctrl := &RegExpController{mgr: mgr}
	mgr.registerOwner(ctrl)

	return ctrl, nil
}

// Stats returns a snapshot of RegExp JIT compilation and cache metrics.
func (c *RegExpController) Stats() RegExpStats {
	if c == nil || c.closed || c.mgr == nil {
		return RegExpStats{}
	}

	return c.mgr.stats
}

// Close releases this controller's hold on the runtime's RegExp JIT. Close is
// idempotent.
func (c *RegExpController) Close() error {
	if c == nil || c.closed {
		return nil
	}

	c.closed = true
	if c.mgr != nil {
		c.mgr.unregisterOwner(c)
		c.mgr = nil
	}

	return nil
}

type regexpEntry struct {
	key    string
	slot   uint32
	shared *sharedRegExpModule
	elem   *list.Element
}

type regexpManager struct {
	host                   aotbridge.Host
	gen                    uint64
	threshold              uint16
	maxSlots               int
	offCtxInterruptCounter uint32
	cache                  Cache
	persistPrefix          []byte // engine and ABI fingerprint of persistent cache keys
	byBytecode             map[string]*regexpEntry
	lru                    *list.List
	declined               map[string]bool
	owners                 map[any]bool
	stats                  RegExpStats
}

var (
	regexpManagersMu sync.Mutex
	regexpManagers   = map[aotbridge.Table]*regexpManager{}
)

// regexpManagerConfig is what one owner (RegExpController, BaselineBinding,
// TieredController) asks of the runtime's shared regexpManager.
type regexpManagerConfig struct {
	threshold uint16
	maxSlots  int
	cache     Cache
}

func getOrCreateRegExpManager(host aotbridge.Host, cfg regexpManagerConfig) (*regexpManager, error) {
	threshold, maxSlots := cfg.threshold, cfg.maxSlots
	if threshold == 0 {
		threshold = DefaultRegExpThreshold
	}

	if maxSlots <= 0 {
		maxSlots = DefaultMaxRegExpSlots
	}

	reLoader, ok := host.Loader().(aotbridge.RegExpLoader)
	if !ok {
		return nil, aotbridge.ErrNotSupported
	}

	tbl := host.Table()
	gen := tbl.Generation()
	created := false

	regexpManagersMu.Lock()

	mgr := regexpManagers[tbl]
	if mgr != nil && mgr.gen != gen {
		mgr.closeModulesOnly()
		delete(regexpManagers, tbl)

		mgr = nil
	}

	if mgr == nil {
		var (
			offCtxInt  uint32
			abiOffsets aotbridge.ABIOffsets
		)

		if abi, err := host.ABIOffsets(); err == nil {
			abiOffsets = abi
			offCtxInt = abi.CtxInterruptCounter
		}

		mgr = &regexpManager{
			host:                   host,
			gen:                    gen,
			threshold:              threshold,
			maxSlots:               maxSlots,
			offCtxInterruptCounter: offCtxInt,
			cache:                  cfg.cache,
			persistPrefix:          regexpPersistPrefix(host.Loader().EngineProfile(), abiOffsets),
			byBytecode:             make(map[string]*regexpEntry),
			lru:                    list.New(),
			declined:               make(map[string]bool),
			owners:                 make(map[any]bool),
		}
		regexpManagers[tbl] = mgr
		created = true
	} else {
		if threshold < mgr.threshold {
			mgr.threshold = threshold
		}

		if maxSlots < mgr.maxSlots {
			mgr.maxSlots = maxSlots
		}

		if mgr.cache == nil {
			mgr.cache = cfg.cache
		}
	}

	regexpManagersMu.Unlock()

	if err := reLoader.SetRegExpJIT(mgr.threshold, mgr.handleCompileRegExp); err != nil {
		if created {
			regexpManagersMu.Lock()
			if regexpManagers[tbl] == mgr && len(mgr.owners) == 0 {
				delete(regexpManagers, tbl)
			}
			regexpManagersMu.Unlock()
		}

		return nil, fmt.Errorf("aot: enable regexp jit: %w", err)
	}

	return mgr, nil
}

func (m *regexpManager) registerOwner(owner any) {
	if m == nil || owner == nil {
		return
	}

	m.owners[owner] = true
}

func (m *regexpManager) unregisterOwner(owner any) {
	if m == nil {
		return
	}

	delete(m.owners, owner)

	if len(m.owners) > 0 {
		return
	}

	if m.host != nil && m.host.Table().Generation() == m.gen {
		if reLoader, ok := m.host.Loader().(aotbridge.RegExpLoader); ok {
			_ = reLoader.SetRegExpJIT(0, nil)
		}

		if len(m.byBytecode) > 0 {
			slots := make([]uint32, 0, len(m.byBytecode))
			for _, e := range m.byBytecode {
				slots = append(slots, e.slot)
			}

			_, _ = m.host.Binder().UnbindSlots(slots)
			m.host.Table().FreeSlots(slots, m.gen)
		}
	}

	m.closeModulesOnly()

	regexpManagersMu.Lock()
	if m.host != nil && regexpManagers[m.host.Table()] == m {
		delete(regexpManagers, m.host.Table())
	}
	regexpManagersMu.Unlock()
}

func (m *regexpManager) closeModulesOnly() {
	for _, e := range m.byBytecode {
		sharedRegExpModules.release(e.shared)
		e.shared = nil
	}

	clear(m.byBytecode)
	m.lru.Init()
	clear(m.declined)
	m.stats.ActiveSlots = 0
}

func (m *regexpManager) evictLRU() *regexpEntry {
	back := m.lru.Back()
	if back == nil {
		return nil
	}

	victim, _ := back.Value.(*regexpEntry)
	m.lru.Remove(back)
	delete(m.byBytecode, victim.key)
	m.stats.ActiveSlots = len(m.byBytecode)

	return victim
}

func (m *regexpManager) handleCompileRegExp(bc []byte) (uint32, uint32) {
	if m == nil || len(bc) == 0 || m.host.Table().Generation() != m.gen {
		return 0, 0
	}

	key := string(bc)

	if entry, ok := m.byBytecode[key]; ok {
		m.lru.MoveToFront(entry.elem)
		m.stats.CacheHits++

		return entry.slot, 0
	}

	if m.declined[key] {
		return 0, 0
	}

	opts := regexpjit.CompileOptions{OffCtxInterruptCounter: m.offCtxInterruptCounter}
	modKey := newRegExpModKey(bc, opts)

	shared := sharedRegExpModules.acquire(m.host.Engine(), modKey)

	switch {
	case shared != nil:
		m.stats.SharedModuleHits++
		m.persist(shared)
	case sharedRegExpModules.isDeclined(modKey):
		m.decline(key)

		return 0, 0
	default:
		if shared = m.loadPersisted(modKey); shared != nil {
			m.stats.PersistentCacheHits++

			break
		}

		wasmBytes, err := regexpjit.CompileWithOptions(bc, opts)
		if err != nil {
			sharedRegExpModules.markDeclined(modKey)
			m.decline(key)

			return 0, 0
		}

		mod, err := m.host.CompileModule(wasmBytes)
		if err != nil {
			return 0, 0
		}

		m.stats.NativeCompiles++
		shared = sharedRegExpModules.add(m.host.Engine(), modKey, mod, estimateRegExpModuleSize(wasmBytes))
		m.persist(shared)
	}

	slot, evictedSlot, ok := m.install(key, shared)
	if !ok {
		sharedRegExpModules.release(shared)
	}

	return slot, evictedSlot
}

func (m *regexpManager) decline(key string) {
	if len(m.declined) < maxDeclinedRegExps {
		m.declined[key] = true
	}

	m.stats.DeclinedPatterns++
}

// install instantiates shared in the runtime's store and installs its exec
// function in a table slot, evicting the least-recently-used pattern when the
// runtime is at MaxSlots or out of table slots. On success the new entry owns
// the caller's reference to shared.
func (m *regexpManager) install(key string, shared *sharedRegExpModule) (slot, evictedSlot uint32, ok bool) {
	inst, err := m.host.Instantiate(shared.mod)
	if err != nil {
		return 0, 0, false
	}

	fn := inst.GetFunc(m.host.Store(), "exec")
	if fn == nil {
		return 0, 0, false
	}

	if len(m.byBytecode) >= m.maxSlots || m.host.Table().Available() == 0 {
		if victim := m.evictLRU(); victim != nil {
			evictedSlot = victim.slot
			m.host.Table().FreeSlots([]uint32{victim.slot}, m.gen)
			sharedRegExpModules.release(victim.shared)
			victim.shared = nil

			m.stats.EvictedPatterns++
		} else if m.host.Table().Available() == 0 {
			return 0, 0, false
		}
	}

	slots, gen, err := m.host.Table().InstallFuncs([]*wasmtime.Func{fn})
	if err != nil {
		return 0, evictedSlot, false
	}

	entry := &regexpEntry{
		key:    key,
		slot:   slots[0],
		shared: shared,
	}
	entry.elem = m.lru.PushFront(entry)
	m.byBytecode[key] = entry
	m.gen = gen
	m.stats.CompiledPatterns++
	m.stats.ActiveSlots = len(m.byBytecode)

	return entry.slot, evictedSlot, true
}

// estimateRegExpModuleSize approximates the native code and metadata size of a
// compiled RegExp module from its Wasm encoding when no serialized form is at
// hand.
func estimateRegExpModuleSize(wasm []byte) int { return 3 * len(wasm) }
