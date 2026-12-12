package aot

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/baseline"
	"github.com/ironpark/qngg/aot/internal/rtabi"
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
	// LegacyBaseline restores the pre-MIR Tier 1 and Tier 1.5 compilers.
	//
	// Deprecated: This escape hatch will be removed after one release.
	LegacyBaseline bool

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

	// FastMath opts into fast pure-Wasm approximations (within ~2-4 ULP,
	// preserving ECMAScript NaN/±0/±Inf edge cases) for transcendental Math
	// functions (sin, cos, tan, exp, log, pow) when compiling Tier 2 code.
	// Leave false (the default) for 100% bit-identical 0-ULP QuickJS-NG results.
	FastMath bool

	// DisableSpeculate disables automatic Tier 1 -> Tier 1.5 feedback-guided
	// speculative recompilation (guarded small-method inlining and speculative
	// numeric property unboxing).
	DisableSpeculate bool

	// SpeculateThreshold is the per-function Tier 1 call budget before
	// triggering speculative recompilation. Zero selects
	// DefaultSpeculateThreshold (four times that for asynchronous strict O2).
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

	// SyncRegExpJIT compiles cold RegExp patterns on the Runtime goroutine
	// instead of in the background (see RegExpConfig.SyncCompile).
	SyncRegExpJIT bool

	// Cache, if non-nil, stores and reuses serialized Wasmtime native code for
	// compiled baseline modules and hot RegExp patterns. Takes precedence over
	// CacheDir.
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
	// ConstShapeSites is the total number of monomorphic property get/put
	// sites compiled with a constant shape check and slot offset in front of
	// the inline cache across speculated functions.
	ConstShapeSites int
	// ShapeChecksReused is the number of those sites that test the result
	// of an earlier shape check of the same receiver in the same block
	// instead of loading the shape again.
	ShapeChecksReused int
	// Tier2Functions is the number of numeric/TypedArray functions
	// automatically promoted to shared-memory Tier 2 Wasm (SIMD128 / 4x unroll
	// / FastMath).
	Tier2Functions int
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
	host       aotbridge.Host
	mod        *wasmtime.Module
	slots      []uint32
	tier2Mod   *wasmtime.Module
	tier2Inst  *wasmtime.Instance // for guard counters (tests)
	tier2Slots []uint32
	specMgr    *specManager
	regexpMgr  *regexpManager
	specMods   []*wasmtime.Module
	specSlots  []uint32
	gen        uint64
	stats      BaselineStats
	skips      []BaselineSkip
	closed     bool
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
		allSlots := make([]uint32, 0, len(b.slots)+len(b.tier2Slots)+len(b.specSlots))
		allSlots = append(allSlots, b.slots...)
		allSlots = append(allSlots, b.tier2Slots...)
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

	if b.tier2Mod != nil {
		b.tier2Mod.Close()
		b.tier2Mod = nil
	}

	b.tier2Inst = nil

	for _, sm := range b.specMods {
		sm.Close()
	}

	b.slots = nil
	b.tier2Slots = nil
	b.specSlots = nil
	b.specMods = nil

	return nil
}

func (b *BaselineBinding) addSpecModule(mod *wasmtime.Module, slots []uint32, gen uint64) {
	b.specMods = append(b.specMods, mod)
	b.specSlots = append(b.specSlots, slots...)
	b.gen = gen
}

func (b *BaselineBinding) recordSpecFunc(st specFuncStats) {
	b.stats.SpeculatedFunctions++
	b.stats.InlinedCallSites += st.inlined
	b.stats.SpecUnboxedFields += st.unboxed
	b.stats.ConstShapeSites += st.constShape
	b.stats.ShapeChecksReused += st.shapeReuse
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

	stress := enableDeoptStress(host)
	enableSpec := !cfg.DisableSpeculate && canEnableBaselineSpeculate(abiOffsets) && !stress
	opt := baseline.Options{
		DisableInterrupts:   cfg.DisableInterrupts,
		DisableStackCheck:   cfg.DisableStackCheck,
		EnableArrayFastPath: true,
		EnableICFastPath:    canEnableBaselineIC(abiOffsets),
		EnableSpeculate:     enableSpec,
		DeoptStress:         stress,
	}

	engineProfile := host.Loader().EngineProfile()

	var (
		t2     *tier2Compiled
		t2Bind []tier2CompiledFunc
		t2Hit  bool
	)

	if !stress && !mirNoTier2.Load() { // the deopt stress mode covers Tier 1 only
		t2, t2Bind, t2Hit = prepareBaselineTier2(host, cache, abiOffsets, engineProfile, bcBytes, cfg, &opt)
	}

	parsedABI, specMgr := initBaselineSpeculate(host, abiOffsets, cfg, &opt)
	regexpMgr := initBaselineRegExp(host, cfg, cache)

	mod, meta, hit, err := loadOrCompileBaseline(
		host, cache, abiOffsets, parsedABI, engineProfile, bcBytes, opt, cfg.Limits, false, cfg.LegacyBaseline,
	)
	if err != nil {
		closeBaselineCompileMods(nil, t2)

		return nil, err
	}

	if t2 != nil && t2.meta.TotalFuncs != meta.TotalFuncs {
		t2.mod.Close()
		t2 = nil
		t2Bind = nil
		t2Hit = false
	}

	binding := newBaselineBinding(host, regexpMgr, &meta, hit, len(t2Bind) > 0, t2Hit, mod != nil)

	avail := host.Table().Available()
	if len(t2Bind) > avail {
		t2Bind = t2Bind[:avail]
	}

	toBind := capBaselineFuncs(binding, meta.Funcs, max(0, avail-len(t2Bind)))
	if (len(toBind) == 0 || mod == nil) && len(t2Bind) == 0 {
		closeBaselineCompileMods(mod, t2)

		return binding, nil
	}

	bcPtrs, err := resolveBaselineBytecodeTree(host, loaded, meta.TotalFuncs)
	if err != nil {
		closeBaselineCompileMods(mod, t2)

		_ = binding.Close()

		return nil, err
	}

	gen, err := bindTier2ToBinding(host, binding, t2, t2Bind, bcPtrs)
	if err != nil {
		closeBaselineCompileMods(mod, t2)

		_ = binding.Close()

		return nil, err
	}

	baseGen, icSites, err := bindBaselineToBinding(host, binding, mod, toBind, bcPtrs, specMgr)
	if err != nil {
		if mod != nil {
			mod.Close()
		}

		_ = binding.Close()

		return nil, err
	}

	if len(toBind) > 0 {
		gen = baseGen
	}

	underT2, err := bindTier2OverBaseline(host, abiOffsets, binding, t2Bind, toBind, bcPtrs)
	if err != nil {
		_ = binding.Close()

		return nil, err
	}

	binding.gen = gen
	binding.stats.CompiledFunctions = len(t2Bind) + len(toBind) - len(underT2)
	binding.stats.Tier2Functions = len(t2Bind)
	binding.stats.ICSites = icSites

	if specMgr != nil && len(toBind) > 0 {
		// Tier 1 code under a Tier 2 guard is never speculated on (its
		// budget is 0); keep it out of the speculation manager so other
		// functions do not call it directly as a companion.
		specFuncs, specSlots := toBind, binding.slots

		if len(underT2) > 0 {
			specFuncs, specSlots = nil, nil

			for i, cf := range toBind {
				if !underT2[cf.PreorderIndex] {
					specFuncs = append(specFuncs, cf)
					specSlots = append(specSlots, binding.slots[i])
				}
			}
		}

		syncSpec := shouldUseSyncSpeculate(cfg.SyncSpeculate, cfg.SpeculateThreshold)
		specMgr.register(binding, bcBytes, cfg.Limits, false, opt, specFuncs, specSlots, syncSpec, cfg.LegacyBaseline)
	}

	return binding, nil
}

// bindTier2OverBaseline binds the Tier 2 guards with a Tier 1 fallback
// (tier2CompiledFunc.Fallback): over the function's Tier 1 code when it has
// some (aot_slot = guard, aot_fallback_slot = Tier 1, which keeps its IC
// data; aot_spec_budget = 0 so Tier 1 never speculates), alone otherwise.
// It returns the preorder indexes bound over Tier 1 code.
func bindTier2OverBaseline(
	host aotbridge.Host,
	abiOffsets aotbridge.ABIOffsets,
	binding *BaselineBinding,
	t2Bind []tier2CompiledFunc,
	toBind []baseline.CompiledFunc,
	bcPtrs []uint32,
) (map[int]bool, error) {
	t1Slot := make(map[int]uint32, len(toBind))
	for i, cf := range toBind {
		t1Slot[cf.PreorderIndex] = binding.slots[i]
	}

	var under map[int]bool

	for i, tf := range t2Bind {
		if !tf.Fallback {
			continue
		}

		bc := bcPtrs[tf.PreorderIndex]
		t2Slot := binding.tier2Slots[i]

		t1, ok := t1Slot[tf.PreorderIndex]
		if !ok || t1 == 0 {
			if err := host.Binder().BindBytecodePtr(bc, t2Slot, 0); err != nil {
				return nil, fmt.Errorf("aot: tier2 bind %q (slot %d): %w", tf.Name, t2Slot, err)
			}

			continue
		}

		mem := host.Memory()

		var buf [4]byte

		for _, w := range [...]struct{ off, val uint32 }{
			{abiOffsets.BytecodeAOTSpecBudget, 0},
			{abiOffsets.BytecodeAOTFallbackSlot, t1},
			{abiOffsets.BytecodeAOTSlot, t2Slot},
		} {
			binary.LittleEndian.PutUint32(buf[:], w.val)

			if err := mem.Write(bc+w.off, buf[:]); err != nil {
				return nil, fmt.Errorf("aot: tier2 bind %q over tier 1: %w", tf.Name, err)
			}
		}

		if under == nil {
			under = make(map[int]bool)
		}

		under[tf.PreorderIndex] = true
	}

	return under, nil
}

func prepareBaselineTier2(
	host aotbridge.Host,
	cache Cache,
	abiOffsets aotbridge.ABIOffsets,
	engineProfile string,
	bcBytes []byte,
	cfg BaselineConfig,
	opt *baseline.Options,
) (*tier2Compiled, []tier2CompiledFunc, bool) {
	avail := host.Table().Available()
	if avail == 0 {
		return nil, nil, false
	}

	t2, t2Hit := tryCompileTier2Shared(host, cache, abiOffsets, engineProfile, bcBytes, tier2AutoOptions{
		mirKernels:        !cfg.LegacyBaseline && mirO0Enabled(),
		detached:          false,
		disableInterrupts: cfg.DisableInterrupts || host.Loader().DisableInterruption(),
		disableStackCheck: cfg.DisableStackCheck,
		fastMath:          cfg.FastMath,
		plainArrays:       canEnableTier2PlainArrays(abiOffsets),
		limits:            cfg.Limits,
	})
	if t2 == nil {
		return nil, nil, false
	}

	if len(t2.meta.Funcs) == 0 {
		t2.mod.Close()

		return nil, nil, false
	}

	t2Bind := t2.meta.Funcs
	if len(t2Bind) > avail {
		t2Bind = t2Bind[:avail]
	}

	opt.SkipPreorder = make(map[int]bool, len(t2Bind))
	for _, tf := range t2Bind {
		if !tf.Fallback {
			opt.SkipPreorder[tf.PreorderIndex] = true
		}
	}

	return t2, t2Bind, t2Hit
}

// canEnableTier2PlainArrays reports whether qjs.wasm maintains
// JSObject.aot_num_elems and has JSFunctionBytecode.aot_fallback_slot, which
// plain Array Tier 2 variants and the Tier 1 fallback of their guards need.
func canEnableTier2PlainArrays(a aotbridge.ABIOffsets) bool {
	return a.ObjNumElemsMask != 0 && a.BytecodeAOTFallbackSlot != 0 && a.BytecodeAOTSlot != 0 &&
		a.BytecodeAOTSpecBudget != 0 && a.ObjFuncBytecode != 0 && a.ClassArray != 0 && a.ObjProp != 0
}

func newBaselineBinding(
	host aotbridge.Host,
	regexpMgr *regexpManager,
	meta *baselineCacheMeta,
	baseHit, hasTier2, tier2Hit, hasBaseMod bool,
) *BaselineBinding {
	skips := make([]BaselineSkip, len(meta.Skipped))
	for i, s := range meta.Skipped {
		skips[i] = BaselineSkip{Name: s.Name, PC: s.PC, Reason: s.Reason}
	}

	cacheHit := baseHit

	if hasTier2 {
		if hasBaseMod && len(meta.Funcs) > 0 {
			cacheHit = baseHit && tier2Hit
		} else {
			cacheHit = tier2Hit
		}
	}

	binding := &BaselineBinding{
		host:      host,
		regexpMgr: regexpMgr,
		skips:     skips,
		stats: BaselineStats{
			SkippedFunctions: len(skips),
			CacheHit:         cacheHit,
		},
	}

	if regexpMgr != nil {
		regexpMgr.registerOwner(binding)
	}

	return binding
}

func resolveBaselineBytecodeTree(
	host aotbridge.Host,
	loaded aotbridge.LoadedScript,
	totalFuncs uint32,
) ([]uint32, error) {
	rootBC, err := loaded.RootBytecodePtr()
	if err != nil {
		return nil, fmt.Errorf("aot: baseline root bytecode: %w", err)
	}

	bcPtrs, err := collectBytecodePreorder(host.Binder(), rootBC)
	if err != nil {
		return nil, fmt.Errorf("aot: baseline walk bytecode tree: %w", err)
	}

	if len(bcPtrs) != int(totalFuncs) {
		return nil, &InternalError{
			Stage: baselineStage,
			Cause: fmt.Errorf("bytecode tree has %d functions, decoded image has %d", len(bcPtrs), totalFuncs),
		}
	}

	return bcPtrs, nil
}

func bindTier2ToBinding(
	host aotbridge.Host,
	binding *BaselineBinding,
	t2 *tier2Compiled,
	t2Bind []tier2CompiledFunc,
	bcPtrs []uint32,
) (uint64, error) {
	if len(t2Bind) == 0 {
		if t2 != nil {
			t2.mod.Close()
		}

		return 0, nil
	}

	t2Slots, t2Gen, t2Inst, err := instantiateAndInstallTier2(host, t2, t2Bind)
	if err != nil {
		return 0, err
	}

	for i, tf := range t2Bind {
		if tf.Fallback {
			continue // bindTier2OverBaseline
		}

		if berr := host.Binder().BindBytecodePtr(bcPtrs[tf.PreorderIndex], t2Slots[i], 0); berr != nil {
			_, _ = host.Binder().UnbindSlots(t2Slots[:i])
			host.Table().FreeSlots(t2Slots, t2Gen)

			return 0, fmt.Errorf("aot: tier2 bind %q (slot %d): %w", tf.Name, t2Slots[i], berr)
		}
	}

	binding.tier2Mod = t2.mod
	binding.tier2Inst = t2Inst
	binding.tier2Slots = t2Slots
	binding.gen = t2Gen

	return t2Gen, nil
}

func bindBaselineToBinding(
	host aotbridge.Host,
	binding *BaselineBinding,
	mod *wasmtime.Module,
	toBind []baseline.CompiledFunc,
	bcPtrs []uint32,
	specMgr *specManager,
) (uint64, int, error) {
	if len(toBind) == 0 || mod == nil {
		if mod != nil {
			mod.Close()
		}

		return 0, 0, nil
	}

	slots, baseGen, err := instantiateAndInstallBaseline(host, mod, toBind)
	if err != nil {
		return 0, 0, err
	}

	icSites := 0

	for i, cf := range toBind {
		if berr := host.Binder().BindBytecodePtr(bcPtrs[cf.PreorderIndex], slots[i], cf.ICCount); berr != nil {
			_, _ = host.Binder().UnbindSlots(slots[:i])
			host.Table().FreeSlots(slots, baseGen)

			return 0, 0, fmt.Errorf("aot: baseline bind %q (slot %d): %w", cf.Name, slots[i], berr)
		}

		icSites += int(cf.ICCount)
	}

	binding.mod = mod
	binding.slots = slots
	binding.specMgr = specMgr

	return baseGen, icSites, nil
}

func closeBaselineCompileMods(mod *wasmtime.Module, t2 *tier2Compiled) {
	if mod != nil {
		mod.Close()
	}

	if t2 != nil && t2.mod != nil {
		t2.mod.Close()
	}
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
		abiOffsets.PropICSize == rtabi.PropICSize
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
) (*rtabi.ABI, *specManager) {
	if !opt.EnableSpeculate {
		return nil, nil
	}

	abi, err := rtabi.ParseABI(abiOffsets.Raw)
	if err != nil {
		opt.EnableSpeculate = false

		return nil, nil
	}

	budget := speculateThreshold(cfg.SpeculateThreshold, cfg.SyncSpeculate, cfg.LegacyBaseline)

	mgr, err := getOrCreateSpecManager(host, abi, budget)
	if err != nil {
		opt.EnableSpeculate = false

		return &abi, nil
	}

	return &abi, mgr
}

func initBaselineRegExp(host aotbridge.Host, cfg BaselineConfig, cache Cache) *regexpManager {
	if cfg.DisableRegExpJIT {
		return nil
	}

	mgr, err := getOrCreateRegExpManager(host, regexpManagerConfig{
		threshold: cfg.RegExpThreshold,
		cache:     cache,
		sync:      cfg.SyncRegExpJIT,
	})
	if err != nil {
		return nil
	}

	return mgr
}
