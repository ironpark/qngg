package aot

import (
	"errors"
	"fmt"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/baseline"
	"github.com/ironpark/qngg/internal/aotbridge"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

// DefaultTierUpThreshold is the default call count at which a hot JavaScript
// function automatically compiles to shared-memory Baseline AOT when
// TieredConfig.Threshold is zero.
const DefaultTierUpThreshold uint16 = 50

// TieredConfig configures automatic hot-function Baseline AOT tier-up via
// EnableTierUp.
type TieredConfig struct {
	// Threshold is the per-function call count at which QuickJS triggers
	// automatic Baseline AOT compilation. Zero selects DefaultTierUpThreshold.
	// Values above 0xFFFE are clamped to 0xFFFE by QuickJS.
	Threshold uint16

	// DisableInterrupts omits loop-backedge interrupt_counter checks in
	// compiled baseline Wasm code.
	DisableInterrupts bool

	// DisableStackCheck omits the prologue qjs_rt_check_stack check in
	// compiled baseline Wasm code.
	DisableStackCheck bool

	// FastMath opts into fast pure-Wasm approximations for transcendental Math
	// functions (sin, cos, tan, exp, log, pow) when compiling Tier 2 code.
	FastMath bool

	// DisableSpeculate disables automatic Tier 1 -> Tier 1.5 feedback-guided
	// speculative recompilation after hot functions warm up their ICs.
	DisableSpeculate bool

	// SpeculateThreshold is the per-function Tier 1 call budget before
	// triggering Tier 1.5 speculative recompilation. Zero selects
	// DefaultSpeculateThreshold unless DisableSpeculate is true.
	SpeculateThreshold uint32

	// SyncSpeculate forces Tier 1 -> Tier 1.5 speculative recompilation to run
	// synchronously on the Runtime goroutine instead of compiling coalesced
	// batches asynchronously in a background goroutine. Small thresholds
	// (SpeculateThreshold <= 16) also run synchronously for deterministic
	// warmup in short loops.
	SyncSpeculate bool

	// DisableRegExpJIT disables dedicated WebAssembly JIT compilation for hot
	// QuickJS RegExp patterns.
	DisableRegExpJIT bool

	// RegExpThreshold is the per-pattern execution count before compiling a hot
	// RegExp to WebAssembly. Zero selects DefaultRegExpThreshold unless
	// DisableRegExpJIT is true.
	RegExpThreshold uint16

	// Cache, if non-nil, stores and reuses serialized Wasmtime native code for
	// compiled baseline modules. Takes precedence over CacheDir.
	Cache Cache

	// CacheDir, if non-empty and Cache is nil, opens a private on-disk
	// DirCache (backed by internal/wasmcache) at CacheDir to reuse compiled
	// baseline modules across processes. On non-Unix platforms where POSIX
	// ownership checks are unavailable, supply Cache with NewDirCache and
	// WithHMACKey instead.
	CacheDir string

	// Limits bounds QuickJS bytecode decoding (zero fields select defaults).
	Limits CompileLimits
}

// TieredStats reports activity of a TieredController.
type TieredStats struct {
	// TierUpEvents is the number of hot-function tier-up callbacks handled.
	TierUpEvents int
	// CompiledFunctions is the number of JSFunctionBytecode objects compiled
	// to Baseline AOT and bound to __indirect_function_table slots.
	CompiledFunctions int
	// SkippedFunctions is the number of functions left on the QuickJS
	// interpreter (either unsupported forms or because the table slot cap was
	// reached).
	SkippedFunctions int
	// ICSites is the total number of inline cache slots requested across all
	// bound functions.
	ICSites int
	// CapReached is the number of tier-up callbacks short-circuited or
	// truncated because the runtime's MaxAOTTableSlots cap was exhausted.
	CapReached int
	// CacheHits is the number of hot-function tier-up compilations satisfied
	// from Cache or CacheDir without running bytecode decode or Cranelift.
	CacheHits int
	// SpeculatedFunctions is the number of hot Tier 1 functions upgraded to
	// Tier 1.5 speculative code using live IC feedback.
	SpeculatedFunctions int
	// InlinedCallSites is the total number of guarded small-method call sites
	// inlined across speculated functions.
	InlinedCallSites int
	// SpecUnboxedFields is the total number of pure-prefix numeric property
	// loads speculatively unboxed across speculated functions.
	SpecUnboxedFields int
}

// TieredController manages automatic hot-function Baseline AOT tier-up on a
// qngg.Runtime.
//
// While active, ordinary Runtime.Eval / EvalFile / Value.Call executions run
// cold code directly on the QuickJS bytecode interpreter with zero compilation
// cost; once any JSFunctionBytecode reaches Threshold calls, QuickJS invokes
// the host tier-up hook synchronously, compiles the hot function (and any
// unbound nested closures) to Baseline AOT, installs its slots into
// __indirect_function_table, and immediately dispatches the compiled code.
//
// A TieredController follows the single-goroutine discipline of its owning
// Runtime. Close disables automatic tier-up, safely unbinds all functions
// compiled by this controller, recycles their table slots, and releases their
// compiled Wasmtime modules. Close is idempotent and safe after Runtime.Close,
// Runtime.Snapshot, or Runtime.Restore.
type TieredController struct {
	host          aotbridge.Host
	cfg           TieredConfig
	cache         Cache
	abiOffsets    aotbridge.ABIOffsets
	abi           baseline.ABI
	engineProfile string
	enableIC      bool
	enableSpec    bool
	disableInts   bool
	specMgr       *specManager
	regexpMgr     *regexpManager
	gen           uint64
	mods          []*wasmtime.Module
	slots         []uint32
	stats         TieredStats
	closed        bool
}

// EnableTierUp enables automatic hot-function Baseline AOT tier-up on rt. At
// most one TieredConfig may be supplied.
//
// Functions called fewer than Threshold times stay on the QuickJS interpreter
// without incurring Wasm codegen or Cranelift overhead. Once a runtime's
// MaxAOTTableSlots cap is reached, subsequent tier-up callbacks short-circuit
// immediately before decoding or compiling, leaving remaining functions on the
// interpreter.
func EnableTierUp(rt *qngg.Runtime, cfg ...TieredConfig) (*TieredController, error) {
	if rt == nil {
		return nil, errors.New("aot: nil runtime")
	}

	var c TieredConfig

	switch len(cfg) {
	case 0:
	case 1:
		c = cfg[0]
	default:
		return nil, errors.New("aot: more than one TieredConfig")
	}

	host, err := aotbridge.HostFor(rt)
	if err != nil {
		return nil, fmt.Errorf("aot: tier-up host: %w", err)
	}

	cache, err := resolveBaselineCache(c.Cache, c.CacheDir, host)
	if err != nil {
		return nil, err
	}

	abiOffsets, err := host.ABIOffsets()
	if err != nil {
		return nil, fmt.Errorf("aot: tier-up ABI offsets: %w", err)
	}

	abi, err := baseline.ParseABI(abiOffsets.Raw)
	if err != nil {
		return nil, fmt.Errorf("aot: tier-up parse ABI: %w", err)
	}

	threshold := c.Threshold
	if threshold == 0 {
		threshold = DefaultTierUpThreshold
	}

	ctrl := &TieredController{
		host:          host,
		cfg:           c,
		cache:         cache,
		abiOffsets:    abiOffsets,
		abi:           abi,
		engineProfile: host.Loader().EngineProfile(),
		enableIC:      canEnableBaselineIC(abiOffsets),
		enableSpec:    !c.DisableSpeculate && canEnableBaselineSpeculate(abiOffsets),
		disableInts:   c.DisableInterrupts || host.Loader().DisableInterruption(),
	}

	if ctrl.enableSpec {
		if mgr, serr := getOrCreateSpecManager(host, abi, c.SpeculateThreshold); serr == nil {
			ctrl.specMgr = mgr
		} else {
			ctrl.enableSpec = false
		}
	}

	if !c.DisableRegExpJIT {
		if mgr, rerr := getOrCreateRegExpManager(host, c.RegExpThreshold, 0); rerr == nil {
			ctrl.regexpMgr = mgr
			mgr.registerOwner(ctrl)
		}
	}

	if err := host.Loader().SetTierUp(threshold, ctrl.handleTierUp); err != nil {
		if ctrl.specMgr != nil {
			ctrl.specMgr.unregisterOwner(ctrl)
		}

		if ctrl.regexpMgr != nil {
			ctrl.regexpMgr.unregisterOwner(ctrl)
		}

		return nil, fmt.Errorf("aot: enable tier-up: %w", err)
	}

	ctrl.gen = host.Table().Generation()

	return ctrl, nil
}

// Stats returns a snapshot of the controller's tier-up statistics.
func (c *TieredController) Stats() TieredStats {
	if c == nil {
		return TieredStats{}
	}

	return c.stats
}

// Close disables automatic tier-up on the runtime, unbinds all still-live
// functions compiled by this controller, recycles their table slots, and closes
// all compiled Wasmtime modules. Close is idempotent.
func (c *TieredController) Close() error {
	if c == nil || c.closed {
		return nil
	}

	c.closed = true

	if c.specMgr != nil {
		c.specMgr.unregisterOwner(c)
		c.specMgr = nil
	}

	if c.regexpMgr != nil {
		c.regexpMgr.unregisterOwner(c)
		c.regexpMgr = nil
	}

	if c.host != nil && c.host.Table().Generation() == c.gen {
		_ = c.host.Loader().SetTierUp(0, nil)

		if len(c.slots) > 0 {
			_, _ = c.host.Binder().UnbindSlots(c.slots)
			c.host.Table().FreeSlots(c.slots, c.gen)
		}
	}

	for _, mod := range c.mods {
		mod.Close()
	}

	c.mods = nil
	c.slots = nil

	return nil
}

func (c *TieredController) addSpecModule(mod *wasmtime.Module, slots []uint32, gen uint64) {
	c.mods = append(c.mods, mod)
	c.slots = append(c.slots, slots...)
	c.gen = gen
}

func (c *TieredController) recordSpecFunc(inlined, unboxed int) {
	c.stats.SpeculatedFunctions++
	c.stats.InlinedCallSites += inlined
	c.stats.SpecUnboxedFields += unboxed
}

func (c *TieredController) isClosed() bool { return c == nil || c.closed }

// handleTierUp runs synchronously inside env.jsHostTierUp without re-entering
// qjs.wasm. All errors fall back cleanly to QuickJS's bytecode interpreter.
func (c *TieredController) handleTierUp(bcBytes []byte, existingSlots []uint32) ([]uint32, []uint32) {
	if c.closed || len(bcBytes) == 0 || len(existingSlots) == 0 {
		return nil, nil
	}

	c.stats.TierUpEvents++

	avail := c.host.Table().Available()
	if avail == 0 {
		c.stats.CapReached++

		return nil, nil
	}

	skipPreorder := buildSkipPreorder(existingSlots)
	if len(skipPreorder) == len(existingSlots) {
		return nil, nil
	}

	opt := baseline.Options{
		DisableInterrupts:   c.disableInts,
		DisableStackCheck:   c.cfg.DisableStackCheck,
		EnableArrayFastPath: true,
		EnableICFastPath:    c.enableIC,
		EnableSpeculate:     c.enableSpec,
		SkipPreorder:        skipPreorder,
	}

	mod, meta, hit, err := loadOrCompileBaseline(
		c.host, c.cache, c.abiOffsets, &c.abi, c.engineProfile, bcBytes, opt, c.cfg.Limits, true,
	)
	if err != nil {
		return nil, nil
	}

	if hit {
		c.stats.CacheHits++
	}

	if int(meta.TotalFuncs) != len(existingSlots) {
		if mod != nil {
			mod.Close()
		}

		return nil, nil
	}

	c.stats.SkippedFunctions += len(meta.Skipped)
	if len(meta.Funcs) == 0 || mod == nil {
		return nil, nil
	}

	toBind := meta.Funcs
	if len(toBind) > avail {
		c.stats.CapReached++
		c.stats.SkippedFunctions += len(toBind) - avail
		toBind = toBind[:avail]
	}

	inst, err := c.host.Instantiate(mod)
	if err != nil {
		mod.Close()

		return nil, nil
	}

	st := c.host.Store()

	wasmFuncs := make([]*wasmtime.Func, len(toBind))
	for i, cf := range toBind {
		fn := inst.GetFunc(st, cf.ExportName)
		if fn == nil {
			mod.Close()

			return nil, nil
		}

		wasmFuncs[i] = fn
	}

	slots, gen, err := c.host.Table().InstallFuncs(wasmFuncs)
	if err != nil {
		mod.Close()

		if errors.Is(err, aotbridge.ErrTableCapReached) {
			c.stats.CapReached++
		}

		return nil, nil
	}

	c.mods = append(c.mods, mod)
	c.slots = append(c.slots, slots...)
	c.gen = gen

	if c.specMgr != nil {
		syncSpec := shouldUseSyncSpeculate(c.cfg.SyncSpeculate, c.cfg.SpeculateThreshold)
		c.specMgr.register(c, bcBytes, c.cfg.Limits, true, opt, toBind, slots, syncSpec)
	}

	outSlots := make([]uint32, len(existingSlots))
	outIC := make([]uint32, len(existingSlots))

	for i, cf := range toBind {
		outSlots[cf.PreorderIndex] = slots[i]
		outIC[cf.PreorderIndex] = cf.ICCount
		c.stats.ICSites += int(cf.ICCount)
	}

	c.stats.CompiledFunctions += len(toBind)

	return outSlots, outIC
}

func buildSkipPreorder(existingSlots []uint32) map[int]bool {
	var skip map[int]bool

	for i, slot := range existingSlots {
		if slot == 0 {
			continue
		}

		if skip == nil {
			skip = make(map[int]bool)
		}

		skip[i] = true
	}

	return skip
}
