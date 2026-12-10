package webassembly

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"weak"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/internal/aotbridge"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

const (
	defaultMaxMemory          int64 = 16 << 20 // 16 MiB total guest linear memory per Runtime
	defaultMaxModuleBytes     int   = 4 << 20  // 4 MiB max raw .wasm binary size
	defaultMaxCompiledModules int   = 64       // max live compiled modules per Env
	defaultMaxInstances       int64 = 64
	defaultMaxTables          int64 = 16
	defaultMaxTableElements   int64 = 10_000
	defaultMaxMemories        int64 = 16

	wasmPageSize    uint64 = 65536
	maxWasm32Pages  uint64 = 65536 // 4 GiB Wasm32 architectural max (wasmtime panics above this)
	maxCustomSecs   int    = 1024
	externGCTrigger uint64 = 256
	rawScratchSlots int    = 8 // ValRaw slots per pooled export-call buffer
)

// ErrClosed is returned when a WebAssembly operation is invoked after Env.Close.
var ErrClosed = errors.New("webassembly: environment is closed")

// Option configures a WebAssembly environment created by WithWebAssembly or Enable.
type Option func(*config)

type config struct {
	maxMemory          int64
	maxModuleBytes     int
	maxCompiledModules int
	maxInstances       int64
	maxTables          int64
	maxTableElements   int64
	maxMemories        int64
	cache              qngg.Cache
	cacheSet           bool
	wasi               wasiConfig
}

func defaultConfig() config {
	return config{
		maxMemory:          defaultMaxMemory,
		maxModuleBytes:     defaultMaxModuleBytes,
		maxCompiledModules: defaultMaxCompiledModules,
		maxInstances:       defaultMaxInstances,
		maxTables:          defaultMaxTables,
		maxTableElements:   defaultMaxTableElements,
		maxMemories:        defaultMaxMemories,
	}
}

func applyOptions(opts []Option) config {
	cfg := defaultConfig()

	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	return cfg
}

// WithMaxMemory sets the maximum total guest Wasm linear memory (in bytes)
// permitted in one Runtime's Store. Non-positive values keep the 16 MiB default.
func WithMaxMemory(bytes int64) Option {
	return func(c *config) {
		if bytes > 0 {
			c.maxMemory = bytes
		}
	}
}

// WithMaxModuleBytes sets the maximum raw .wasm byte length accepted by
// WebAssembly.Module / compile / instantiate / validate. Non-positive values
// keep the 4 MiB default.
func WithMaxModuleBytes(bytes int) Option {
	return func(c *config) {
		if bytes > 0 {
			c.maxModuleBytes = bytes
		}
	}
}

// WithMaxCompiledModules sets the maximum number of live compiled
// WebAssembly.Module handles permitted simultaneously in one Env. Non-positive
// values keep the default (64).
func WithMaxCompiledModules(n int) Option {
	return func(c *config) {
		if n > 0 {
			c.maxCompiledModules = n
		}
	}
}

// WithMaxInstances sets the maximum number of Wasmtime instances permitted in
// one Runtime's Store. Non-positive values keep the default (64).
func WithMaxInstances(n int64) Option {
	return func(c *config) {
		if n > 0 {
			c.maxInstances = n
		}
	}
}

// WithMaxTables sets the maximum number of Wasmtime tables permitted in one
// Runtime's Store. Non-positive values keep the default (16).
func WithMaxTables(n int64) Option {
	return func(c *config) {
		if n > 0 {
			c.maxTables = n
		}
	}
}

// WithMaxTableElements sets the maximum number of elements per Wasmtime table.
// Non-positive values keep the default (10,000).
func WithMaxTableElements(n int64) Option {
	return func(c *config) {
		if n > 0 {
			c.maxTableElements = n
		}
	}
}

// WithMaxMemories sets the maximum number of Wasmtime linear memories permitted
// in one Runtime's Store. Non-positive values keep the default (16).
func WithMaxMemories(n int64) Option {
	return func(c *config) {
		if n > 0 {
			c.maxMemories = n
		}
	}
}

// WithCache sets an explicit compiled-module cache for guest Wasm modules.
// Passing nil disables caching even if the Runtime has qngg.WithCache set.
// When omitted, Env automatically inherits the Runtime's qngg.WithCache.
func WithCache(c qngg.Cache) Option {
	return func(cfg *config) {
		cfg.cache = c
		cfg.cacheSet = true
	}
}

// Stats reports cumulative counters for an Env.
type Stats struct {
	CompiledModules uint64
	CacheHits       uint64
	Instances       uint64
	MemorySyncs     uint64
}

// WithWebAssembly returns a qngg.Option that installs globalThis.WebAssembly on
// the Runtime, automatically cleans up its Wasmtime Store on Close(), and
// re-attaches cleanly after Restore() or Pool resets.
func WithWebAssembly(opts ...Option) qngg.Option {
	cloned := append([]Option(nil), opts...)

	return qngg.WithExtension(func(rt *qngg.Runtime) (func() error, error) {
		env, err := Enable(rt, cloned...)
		if err != nil {
			return nil, err
		}

		return env.Close, nil
	})
}

// Env owns the isolated Wasmtime Store and native bridges backing
// globalThis.WebAssembly on one qngg.Runtime.
type Env struct {
	rt         *qngg.Runtime
	cfg        config
	engine     *wasmtime.Engine
	store      *wasmtime.Store
	wasiLinker *wasmtime.Linker

	// Optional qngg host integration (cache inheritance + interruption sync).
	hostEngine          *wasmtime.Engine
	disableInterruption bool

	// Re-entrancy stacks (JS goroutine only, never accessed concurrently).
	storeStack     []wasmtime.Storelike
	callFrames     []activeCallFrame
	guestCallDepth int
	activeCtx      context.Context
	interrupted    bool

	// rawScratch holds one argument/result buffer per level of nested export
	// calls, so pure-numeric calls do not allocate (CallUnchecked retains the
	// slice, which would force a stack array onto the heap anyway).
	rawScratch []*[rawScratchSlots]wasmtime.ValRaw
	rawDepth   int

	// memExposed reports whether JS may hold an exposed Memory.buffer that
	// must be synced around guest calls. memReadAll sets it; the sync hook
	// clears it once bootstrap.js has no exposed memory left. While it is
	// false, the per-call JS sync hook round trips are skipped.
	memExposed bool

	// Entity identity tables (keyed by comparable Wasmtime handles within store).
	nextEntityID uint32
	funcIDs      map[wasmtime.Func]uint32
	memIDs       map[wasmtime.Memory]uint32
	tableIDs     map[wasmtime.Table]uint32
	globalIDs    map[wasmtime.Global]uint32

	// Entity ID -> handle, so the hot bridges (callExport, memory sync) take a
	// small integer instead of unwrapping a proxy handle. Like funcIDs and
	// memIDs, they live as long as the Store, which keeps every entity alive.
	funcHandles []*funcHandle
	memHandles  []*memoryHandle

	// Weak tracking of live compiled modules for deterministic Close & cap enforcement.
	modules []weak.Pointer[wasmtime.Module]

	// Pending async compiled modules awaiting hand-off on the JS goroutine.
	pendingMu     sync.Mutex
	pendingClosed bool
	nextPendingID uint32
	pendingMods   map[uint32]*pendingModule

	// Externref slot reclamation queue populated by runtime.AddCleanup.
	freedExternMu    sync.Mutex
	freedExternSlots []uint32
	externAllocCount uint64

	// Counters & lifecycle.
	stats  Stats
	closed bool
}

type pendingModule struct {
	mod      *wasmtime.Module
	meta     moduleMeta
	cacheHit bool
}

type activeCallFrame struct {
	// hook is bootstrap.js hostHook, borrowed for the duration of the Go host
	// call: hook(0|1) syncs exposed memories, hook(2, importID, args)
	// dispatches a JS import.
	hook *qngg.Value
}

// Enable installs globalThis.WebAssembly onto rt. Prefer WithWebAssembly so
// lifecycle cleanup and Restore() re-attachment happen automatically.
func Enable(rt *qngg.Runtime, opts ...Option) (*Env, error) {
	if rt == nil {
		return nil, errors.New("webassembly: runtime is nil")
	}

	if err := wasmtime.LoadError(); err != nil {
		return nil, fmt.Errorf("webassembly: load wasmtime: %w", err)
	}

	cfg := applyOptions(opts)

	var (
		hostEngine          *wasmtime.Engine
		disableInterruption bool
	)

	if host, err := aotbridge.HostFor(rt); err == nil && host != nil {
		hostEngine = host.Engine()
		if loader := host.Loader(); loader != nil {
			disableInterruption = loader.DisableInterruption()
		}

		if !cfg.cacheSet {
			if cp, ok := host.(aotbridge.CacheProvider); ok {
				if c, ok := cp.Cache().(qngg.Cache); ok {
					cfg.cache = c
				}
			}
		}
	}

	eng := getGuestEngine()
	env := &Env{
		rt:                  rt,
		cfg:                 cfg,
		engine:              eng,
		hostEngine:          hostEngine,
		disableInterruption: disableInterruption,
		funcIDs:             make(map[wasmtime.Func]uint32),
		memIDs:              make(map[wasmtime.Memory]uint32),
		tableIDs:            make(map[wasmtime.Table]uint32),
		globalIDs:           make(map[wasmtime.Global]uint32),
		pendingMods:         make(map[uint32]*pendingModule),
	}
	env.initStore()

	if err := env.initWASI(); err != nil {
		_ = env.Close()

		return nil, err
	}

	if err := env.installJS(); err != nil {
		_ = env.Close()

		return nil, err
	}

	return env, nil
}

// Stats returns cumulative counters for this WebAssembly environment.
func (e *Env) Stats() Stats {
	if e == nil {
		return Stats{}
	}

	return e.stats
}

// Close releases all Wasmtime Modules and the isolated Store owned by this Env.
// It is safe to call Close multiple times.
func (e *Env) Close() error {
	if e == nil || e.closed {
		return nil
	}

	e.closed = true

	e.pendingMu.Lock()

	e.pendingClosed = true
	for id, pm := range e.pendingMods {
		if pm != nil && pm.mod != nil {
			pm.mod.Close()
		}

		delete(e.pendingMods, id)
	}
	e.pendingMu.Unlock()

	for _, wp := range e.modules {
		if m := wp.Value(); m != nil {
			m.Close()
		}
	}

	e.modules = nil
	e.funcIDs = nil
	e.funcHandles = nil
	e.memHandles = nil
	e.memIDs = nil
	e.tableIDs = nil
	e.globalIDs = nil
	e.storeStack = nil
	e.callFrames = nil

	if e.wasiLinker != nil {
		e.wasiLinker.Close()
		e.wasiLinker = nil
	}

	if e.store != nil {
		e.store.Close()
		e.store = nil
	}

	return nil
}
