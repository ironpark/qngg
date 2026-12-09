package aot

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/baseline"
	"github.com/ironpark/qngg/internal/aotbridge"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

const (
	baselineStage    = "baseline"
	instantiateStage = "instantiate"
	wasmtimeStage    = "wasmtime"
)

// BaselineConfig configures general-purpose shared-memory Baseline AOT
// compilation and evaluation (Tier 1).
type BaselineConfig struct {
	// Filename sets the source filename used for stack traces and relative
	// imports in EvalBaseline. When empty, scripts default to "<eval>" and
	// modules default to "<module>".
	Filename string

	// AsModule compiles and evaluates the script as an ES module
	// (qngg.WithModule). Ignored by EvalBaselineBytecode, where the bytecode
	// image itself records whether it is a module.
	AsModule bool

	// NonStrict compiles and evaluates a global script in classic non-strict
	// ("sloppy") mode instead of QNGG's default strict mode. Ignored when
	// AsModule is true (ES modules are always strict).
	NonStrict bool

	// TopLevelAwait allows top-level `await` in global scripts
	// (qngg.TopLevelAwait).
	TopLevelAwait bool

	// DisableInterrupts omits loop-backedge interrupt_counter checks in
	// compiled Wasm code.
	DisableInterrupts bool

	// DisableStackCheck omits the prologue qjs_rt_check_stack check in
	// compiled Wasm code.
	DisableStackCheck bool

	// DisableSpeculate disables automatic Tier 1 -> Tier 1.5 feedback-guided
	// speculative recompilation (guarded small-method inlining and speculative
	// numeric property unboxing).
	DisableSpeculate bool

	// SpeculateThreshold is the per-function Tier 1 call budget before
	// triggering automatic Tier 1.5 speculative recompilation. Zero selects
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

// BaselineSkip describes one function in a script or module that Baseline AOT
// left on the QuickJS bytecode interpreter.
type BaselineSkip struct {
	Name   string
	PC     int
	Reason string
}

// BaselineStats reports what Baseline AOT compiled and installed for a script
// or module.
type BaselineStats struct {
	// CompiledFunctions is the number of JSFunctionBytecode objects compiled
	// to Wasm and bound to __indirect_function_table slots.
	CompiledFunctions int
	// SkippedFunctions is the number of functions left on the QuickJS
	// interpreter (either unsupported forms or because the runtime's table
	// slot cap was reached).
	SkippedFunctions int
	// ICSites is the total number of inline cache slots allocated across all
	// bound functions.
	ICSites int
	// CacheHit reports whether the native Wasmtime module was deserialized
	// from BaselineConfig.Cache.
	CacheHit bool
	// SpeculatedFunctions is the number of hot functions upgraded to Tier 1.5
	// speculative code using live IC feedback.
	SpeculatedFunctions int
	// InlinedCallSites is the total number of guarded small-method call sites
	// inlined across speculated functions.
	InlinedCallSites int
	// SpecUnboxedFields is the total number of pure-prefix numeric property
	// loads speculatively unboxed across speculated functions.
	SpecUnboxedFields int
}

// BaselineBinding owns the __indirect_function_table slots and QuickJS
// bytecode bindings installed by EvalBaseline, EvalBaselineFile, or
// EvalBaselineBytecode.
//
// A BaselineBinding follows the single-goroutine discipline of its owning
// Runtime. Calling Close safely unbinds all still-live functions of this
// script (reverting them to the QuickJS interpreter) and recycles their table
// slots. Close is idempotent and safe after Runtime.Close, Runtime.Snapshot,
// or Runtime.Restore.
type BaselineBinding struct {
	host      aotbridge.Host
	mod       *wasmtime.Module
	slots     []uint32
	specMgr   *specManager
	regexpMgr *regexpManager
	specMods  []*wasmtime.Module
	specSlots []uint32
	gen       uint64
	stats     BaselineStats
	skips     []BaselineSkip
	closed    bool
}

// EvalBaseline compiles src with QuickJS, translates all eligible functions in
// the script or module (including nested functions, closures, methods, and
// constructors) into a single shared-memory WebAssembly module linked against
// qjs.wasm, binds their __indirect_function_table slots, and evaluates the
// script in rt. At most one BaselineConfig may be supplied.
//
// Unlike Load (Tier 2), EvalBaseline accelerates arbitrary dynamic JavaScript
// transparently without JavaScript wrapper functions. Unsupported functions
// (such as generators, async functions, direct eval, or with) and functions
// beyond the runtime's MaxAOTTableSlots cap seamlessly stay on the QuickJS
// interpreter.
func EvalBaseline(
	ctx context.Context,
	rt *qngg.Runtime,
	src string,
	cfg ...BaselineConfig,
) (*qngg.Value, *BaselineBinding, error) {
	if rt == nil {
		return nil, nil, errors.New("aot: nil runtime")
	}

	c, err := oneBaselineConfig(cfg)
	if err != nil {
		return nil, nil, err
	}

	name := c.Filename
	if name == "" {
		if c.AsModule {
			name = "<module>"
		} else {
			name = "<eval>"
		}
	}

	host, err := aotbridge.HostFor(rt)
	if err != nil {
		return nil, nil, fmt.Errorf("aot: baseline host: %w", err)
	}

	loaded, err := host.Loader().CompileAndLoad(ctx, name, src, baselineScriptFlags(c))
	if err != nil {
		return nil, nil, fmt.Errorf("aot: baseline compile %s: %w", name, err)
	}

	return evalLoadedBaseline(ctx, host, loaded, nil, c)
}

// EvalBaselineFile is like EvalBaseline for the file at path (in WithFS or
// relative to WithDir). At most one BaselineConfig may be supplied.
func EvalBaselineFile(
	ctx context.Context,
	rt *qngg.Runtime,
	path string,
	cfg ...BaselineConfig,
) (*qngg.Value, *BaselineBinding, error) {
	if rt == nil {
		return nil, nil, errors.New("aot: nil runtime")
	}

	c, err := oneBaselineConfig(cfg)
	if err != nil {
		return nil, nil, err
	}

	host, err := aotbridge.HostFor(rt)
	if err != nil {
		return nil, nil, fmt.Errorf("aot: baseline host: %w", err)
	}

	loaded, err := host.Loader().CompileAndLoadFile(ctx, path, baselineScriptFlags(c))
	if err != nil {
		return nil, nil, fmt.Errorf("aot: baseline compile file %s: %w", path, err)
	}

	return evalLoadedBaseline(ctx, host, loaded, nil, c)
}

// EvalBaselineBytecode is like EvalBaseline for serialized QuickJS bytecode
// produced by Program.Bytes. At most one BaselineConfig may be supplied.
func EvalBaselineBytecode(
	ctx context.Context,
	rt *qngg.Runtime,
	bytecode []byte,
	cfg ...BaselineConfig,
) (*qngg.Value, *BaselineBinding, error) {
	if rt == nil {
		return nil, nil, errors.New("aot: nil runtime")
	}

	c, err := oneBaselineConfig(cfg)
	if err != nil {
		return nil, nil, err
	}

	host, err := aotbridge.HostFor(rt)
	if err != nil {
		return nil, nil, fmt.Errorf("aot: baseline host: %w", err)
	}

	loaded, err := host.Loader().LoadBytecode(ctx, bytecode)
	if err != nil {
		return nil, nil, fmt.Errorf("aot: baseline load bytecode: %w", err)
	}

	return evalLoadedBaseline(ctx, host, loaded, bytecode, c)
}

// EvalBaselineProgram is like EvalBaseline for a precompiled *qngg.Program.
// At most one BaselineConfig may be supplied.
func EvalBaselineProgram(
	ctx context.Context,
	rt *qngg.Runtime,
	prog *qngg.Program,
	cfg ...BaselineConfig,
) (*qngg.Value, *BaselineBinding, error) {
	if prog == nil {
		return nil, nil, errors.New("aot: nil program")
	}

	return EvalBaselineBytecode(ctx, rt, prog.Bytes(), cfg...)
}

func oneBaselineConfig(cfg []BaselineConfig) (BaselineConfig, error) {
	switch len(cfg) {
	case 0:
		return BaselineConfig{}, nil
	case 1:
		return cfg[0], nil
	default:
		return BaselineConfig{}, errors.New("aot: more than one BaselineConfig")
	}
}

// Stats returns compilation and binding counts for this binding.
func (b *BaselineBinding) Stats() BaselineStats {
	if b == nil {
		return BaselineStats{}
	}

	return b.stats
}

// Skipped returns every function of the script or module that stayed on the
// QuickJS interpreter.
func (b *BaselineBinding) Skipped() []BaselineSkip {
	if b == nil {
		return nil
	}

	return slices.Clone(b.skips)
}

// Close unbinds all still-live functions installed by this binding, recycles
// their __indirect_function_table slots, and releases the compiled Wasmtime
// module. Close is idempotent.
func (b *BaselineBinding) Close() error {
	if b == nil || b.closed {
		return nil
	}

	b.closed = true

	if b.specMgr != nil {
		b.specMgr.unregisterOwner(b)
		b.specMgr = nil
	}

	if b.regexpMgr != nil {
		b.regexpMgr.unregisterOwner(b)
		b.regexpMgr = nil
	}

	if b.host != nil && b.host.Table().Generation() == b.gen {
		allSlots := make([]uint32, 0, len(b.slots)+len(b.specSlots))
		allSlots = append(allSlots, b.slots...)
		allSlots = append(allSlots, b.specSlots...)

		if len(allSlots) > 0 {
			_, _ = b.host.Binder().UnbindSlots(allSlots)
			b.host.Table().FreeSlots(allSlots, b.gen)
		}
	}

	if b.mod != nil {
		b.mod.Close()
		b.mod = nil
	}

	for _, sm := range b.specMods {
		sm.Close()
	}

	b.slots = nil
	b.specSlots = nil
	b.specMods = nil

	return nil
}

func (b *BaselineBinding) addSpecModule(mod *wasmtime.Module, slots []uint32, gen uint64) {
	b.specMods = append(b.specMods, mod)
	b.specSlots = append(b.specSlots, slots...)
	b.gen = gen
}

func (b *BaselineBinding) recordSpecFunc(inlined, unboxed int) {
	b.stats.SpeculatedFunctions++
	b.stats.InlinedCallSites += inlined
	b.stats.SpecUnboxedFields += unboxed
}

func (b *BaselineBinding) isClosed() bool { return b == nil || b.closed }

func baselineScriptFlags(cfg BaselineConfig) aotbridge.ScriptFlags {
	if cfg.AsModule {
		return aotbridge.ScriptModule
	}

	var flags aotbridge.ScriptFlags
	if !cfg.NonStrict {
		flags |= aotbridge.ScriptStrict
	}

	if cfg.TopLevelAwait {
		flags |= aotbridge.ScriptTopLevelAwait
	}

	return flags
}

func evalLoadedBaseline(
	ctx context.Context,
	host aotbridge.Host,
	loaded aotbridge.LoadedScript,
	preEncodedBC []byte,
	cfg BaselineConfig,
) (*qngg.Value, *BaselineBinding, error) {
	defer loaded.Free()

	bcBytes := preEncodedBC
	if bcBytes == nil {
		var err error

		bcBytes, err = loaded.Bytecode()
		if err != nil {
			return nil, nil, fmt.Errorf("aot: baseline serialize bytecode: %w", err)
		}
	}

	binding, err := compileAndBindBaseline(host, loaded, bcBytes, cfg)
	if err != nil {
		return nil, nil, err
	}

	valAny, err := loaded.Eval(ctx)
	if err != nil {
		_ = binding.Close()

		return nil, nil, fmt.Errorf("aot: baseline eval: %w", err)
	}

	val, _ := valAny.(*qngg.Value)

	return val, binding, nil
}

func compileAndBindBaseline(
	host aotbridge.Host,
	loaded aotbridge.LoadedScript,
	bcBytes []byte,
	cfg BaselineConfig,
) (*BaselineBinding, error) {
	cache, err := resolveBaselineCache(cfg.Cache, cfg.CacheDir, host)
	if err != nil {
		return nil, err
	}

	abiOffsets, err := host.ABIOffsets()
	if err != nil {
		return nil, fmt.Errorf("aot: baseline ABI offsets: %w", err)
	}

	enableSpec := !cfg.DisableSpeculate && canEnableBaselineSpeculate(abiOffsets)
	opt := baseline.Options{
		DisableInterrupts:   cfg.DisableInterrupts,
		DisableStackCheck:   cfg.DisableStackCheck,
		EnableArrayFastPath: true,
		EnableICFastPath:    canEnableBaselineIC(abiOffsets),
		EnableSpeculate:     enableSpec,
	}

	parsedABI, specMgr := initBaselineSpeculate(host, abiOffsets, cfg, &opt)
	regexpMgr := initBaselineRegExp(host, cfg)

	mod, meta, hit, err := loadOrCompileBaseline(
		host, cache, abiOffsets, parsedABI, host.Loader().EngineProfile(), bcBytes, opt, cfg.Limits, false,
	)
	if err != nil {
		return nil, err
	}

	skips := make([]BaselineSkip, len(meta.Skipped))
	for i, s := range meta.Skipped {
		skips[i] = BaselineSkip{Name: s.Name, PC: s.PC, Reason: s.Reason}
	}

	binding := &BaselineBinding{
		host:      host,
		regexpMgr: regexpMgr,
		skips:     skips,
		stats: BaselineStats{
			SkippedFunctions: len(skips),
			CacheHit:         hit,
		},
	}

	if regexpMgr != nil {
		regexpMgr.registerOwner(binding)
	}

	if len(meta.Funcs) == 0 || mod == nil {
		return binding, nil
	}

	toBind := capBaselineFuncs(binding, meta.Funcs, host.Table().Available())
	if len(toBind) == 0 {
		mod.Close()

		return binding, nil
	}

	rootBC, err := loaded.RootBytecodePtr()
	if err != nil {
		mod.Close()
		_ = binding.Close()

		return nil, fmt.Errorf("aot: baseline root bytecode: %w", err)
	}

	bcPtrs, err := collectBytecodePreorder(host.Binder(), rootBC)
	if err != nil {
		mod.Close()
		_ = binding.Close()

		return nil, fmt.Errorf("aot: baseline walk bytecode tree: %w", err)
	}

	if len(bcPtrs) != int(meta.TotalFuncs) {
		mod.Close()
		_ = binding.Close()

		return nil, &InternalError{
			Stage: baselineStage,
			Cause: fmt.Errorf("bytecode tree has %d functions, decoded image has %d", len(bcPtrs), meta.TotalFuncs),
		}
	}

	slots, gen, err := instantiateAndInstallBaseline(host, mod, toBind)
	if err != nil {
		mod.Close()
		_ = binding.Close()

		return nil, err
	}

	icSites := 0

	for i, cf := range toBind {
		if err := host.Binder().BindBytecodePtr(bcPtrs[cf.PreorderIndex], slots[i], cf.ICCount); err != nil {
			_, _ = host.Binder().UnbindSlots(slots[:i])
			host.Table().FreeSlots(slots, gen)
			mod.Close()
			_ = binding.Close()

			return nil, fmt.Errorf("aot: baseline bind %q (slot %d): %w", cf.Name, slots[i], err)
		}

		icSites += int(cf.ICCount)
	}

	binding.mod = mod
	binding.slots = slots
	binding.specMgr = specMgr
	binding.gen = gen
	binding.stats.CompiledFunctions = len(toBind)
	binding.stats.ICSites = icSites

	if specMgr != nil {
		syncSpec := shouldUseSyncSpeculate(cfg.SyncSpeculate, cfg.SpeculateThreshold)
		specMgr.register(binding, bcBytes, cfg.Limits, false, opt, toBind, slots, syncSpec)
	}

	return binding, nil
}

func instantiateAndInstallBaseline(
	host aotbridge.Host,
	mod *wasmtime.Module,
	toBind []baseline.CompiledFunc,
) ([]uint32, uint64, error) {
	inst, err := host.Instantiate(mod)
	if err != nil {
		return nil, 0, &InternalError{Stage: instantiateStage, Cause: err}
	}

	wasmFuncs := make([]*wasmtime.Func, len(toBind))
	for i, cf := range toBind {
		fn := inst.GetFunc(host.Store(), cf.ExportName)
		if fn == nil {
			return nil, 0, &InternalError{
				Func:  cf.Name,
				Stage: instantiateStage,
				Cause: fmt.Errorf("missing exported baseline function %q", cf.ExportName),
			}
		}

		wasmFuncs[i] = fn
	}

	slots, gen, err := host.Table().InstallFuncs(wasmFuncs)
	if err != nil {
		return nil, 0, fmt.Errorf("aot: baseline install table slots: %w", err)
	}

	return slots, gen, nil
}

func capBaselineFuncs(binding *BaselineBinding, funcs []baseline.CompiledFunc, avail int) []baseline.CompiledFunc {
	if len(funcs) <= avail {
		return funcs
	}

	for _, cf := range funcs[avail:] {
		binding.skips = append(binding.skips, BaselineSkip{
			Name:   cf.Name,
			PC:     -1,
			Reason: "table slot cap reached",
		})
	}

	binding.stats.SkippedFunctions = len(binding.skips)

	return funcs[:avail]
}

// collectBytecodePreorder walks rootBC and all nested JSFunctionBytecode
// entries in cpool in exact pre-order DFS, matching qjsbc.File.Funcs().
func collectBytecodePreorder(binder aotbridge.Binder, rootBC uint32) ([]uint32, error) {
	if rootBC == 0 {
		return nil, errors.New("root bytecode pointer is null")
	}

	var ptrs []uint32

	var walk func(bcPtr uint32) error

	walk = func(bcPtr uint32) error {
		ptrs = append(ptrs, bcPtr)

		count, err := binder.BytecodeCpoolCount(bcPtr)
		if err != nil {
			return fmt.Errorf("cpool count at %#x: %w", bcPtr, err)
		}

		for i := range count {
			entry, err := binder.BytecodeCpool(bcPtr, i)
			if err != nil {
				return fmt.Errorf("cpool[%d] at %#x: %w", i, bcPtr, err)
			}

			child, err := binder.RawBytecodePtr(entry)
			if err != nil {
				return fmt.Errorf("unwrap cpool[%d] at %#x: %w", i, bcPtr, err)
			}

			if child != 0 {
				if err := walk(child); err != nil {
					return err
				}
			}
		}

		return nil
	}

	if err := walk(rootBC); err != nil {
		return nil, err
	}

	return ptrs, nil
}

func canEnableBaselineIC(abiOffsets aotbridge.ABIOffsets) bool {
	return abiOffsets.ShapeID != 0 &&
		abiOffsets.RuntimeProtoEpoch != 0 &&
		abiOffsets.PropICSize == baseline.PropICSize
}

func canEnableBaselineSpeculate(abiOffsets aotbridge.ABIOffsets) bool {
	return canEnableBaselineIC(abiOffsets) &&
		abiOffsets.BytecodeAOTSpecBudget != 0 &&
		abiOffsets.CtxGlobalVarObj != 0
}

func initBaselineSpeculate(
	host aotbridge.Host,
	abiOffsets aotbridge.ABIOffsets,
	cfg BaselineConfig,
	opt *baseline.Options,
) (*baseline.ABI, *specManager) {
	if !opt.EnableSpeculate {
		return nil, nil
	}

	abi, err := baseline.ParseABI(abiOffsets.Raw)
	if err != nil {
		opt.EnableSpeculate = false

		return nil, nil
	}

	mgr, err := getOrCreateSpecManager(host, abi, cfg.SpeculateThreshold)
	if err != nil {
		opt.EnableSpeculate = false

		return &abi, nil
	}

	return &abi, mgr
}

func initBaselineRegExp(host aotbridge.Host, cfg BaselineConfig) *regexpManager {
	if cfg.DisableRegExpJIT {
		return nil
	}

	mgr, err := getOrCreateRegExpManager(host, cfg.RegExpThreshold, 0)
	if err != nil {
		return nil
	}

	return mgr
}
