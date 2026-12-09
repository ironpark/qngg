// Package aot is a pure-Go ahead-of-time compiler that translates the
// supported subset of JavaScript functions from QuickJS-NG bytecode (as
// produced by qngg.Runtime.Compile) into Core WebAssembly and runs them as
// native code on Wasmtime (Cranelift), with no external toolchain and no cgo.
//
// Compile and CompileBytecode report every function they could not compile
// in Module.Skipped, with a SkipCode; those keep running on QuickJS. A
// compiled function is used in one of two ways:
//
//   - called directly from Go through an Instance and its Func handles:
//     Func.Call takes Num and Float64s arguments and returns a Result, and
//     Func.CallFloat64 and Func.CallBool can run without allocating;
//   - installed in a qngg.Runtime by Load (recommended) or Module.Bind, so
//     that JavaScript calls it transparently: a guard wrapper runs the
//     compiled code for arguments of the compiled types and the original
//     function for everything else.
//
// # Supported subset
//
// Script-level function declarations, global const-bound function
// expressions and ES module functions whose parameters are numbers or
// Float64Arrays and whose result is a number, a boolean or undefined:
// arithmetic, loops, (mutual and tail) recursion, Math, Number.isNaN and
// isFinite, numeric global constants and locally allocated typed arrays.
//
// # Semantics
//
// Results are bit-identical to QuickJS, the transcendental Math functions
// included: compiled code calls the very libm code QuickJS-NG runs, the
// wasi-libc of qjs.wasm compiled to a small WebAssembly module of its own,
// so Config.StrictTranscendentals, which leaves the functions that use them
// to QuickJS, does not change any result. Where
// QuickJS would throw, or where an out-of-bounds read would produce an
// observable undefined, a direct call fails with a *TrapError and a bound
// call is run again by QuickJS. Array arguments are written back only when
// a call succeeds.
//
// # Resources and concurrency
//
// Every Instance has its own linear memory, limited by
// InstanceConfig.MaxMemoryBytes. A running call is interrupted when its
// context ends, unless the module was compiled with
// Config.DisableInterruption; the context is then only checked before and
// after the call. A Module is immutable and safe for concurrent use. An
// Instance belongs to one goroutine at a time: a second concurrent call
// fails with ErrConcurrentUse. A Binding follows the goroutine discipline
// of its runtime.
//
// # Caching
//
// Config.Cache reuses the native code Wasmtime generates across processes;
// NewDirCache keeps it in a private directory, optionally authenticated
// with WithHMACKey. Native code from a cache is executed without the code
// itself being verified, so a Cache is a trust boundary: see Cache.
package aot

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"sync"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/libm"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/unit"
	"github.com/ironpark/qngg/aot/internal/wasmgen"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

// Linear memory budgets of an Instance.
const (
	// DefaultMaxMemoryBytes is the linear memory limit of an Instance whose
	// InstanceConfig.MaxMemoryBytes is zero: 64 MiB.
	DefaultMaxMemoryBytes int64 = 64 << 20
	// MaxAllowedMemoryBytes is the largest InstanceConfig.MaxMemoryBytes:
	// 2 GiB, the maximum the generated modules declare.
	MaxAllowedMemoryBytes int64 = 2 << 30
)

// CompileLimits bounds the resources spent decoding and compiling untrusted
// bytecode. A zero field selects the safe default.
type CompileLimits struct {
	MaxBytecodeBytes int // default 16 MiB
	MaxAtoms         int // default 1_000_000
	MaxObjects       int // default 100_000
	MaxFunctions     int // default 65_535
	MaxInstructions  int // default 1_000_000, summed over the whole file
	MaxNesting       int // default 128 (object, array and function nesting)
}

// Config configures compilation.
type Config struct {
	// AsModule makes Compile compile the source as an ES module
	// (qngg.AsModule). CompileBytecode ignores it: the bytecode itself says
	// whether it is a module.
	AsModule bool

	// DisableInterruption compiles the code without interruption checks at
	// loop headers and function entries. Contexts are then only checked
	// before a call starts and when it returns.
	DisableInterruption bool

	// StrictTranscendentals skips every function that uses a transcendental
	// Math function (sin, cos, tan, asin, acos, atan, atan2, exp, log, log2,
	// log10, cbrt, hypot, and pow with an exponent other than a constant 0,
	// 1 or 2), leaving them to QuickJS. Compiled code runs these with the
	// libm code QuickJS-NG itself runs, so results are identical either way;
	// the option remains for callers who want them run by QuickJS.
	StrictTranscendentals bool

	// FastMath enables opt-in pure-Wasm fast approximations (within ~2-4 ULP,
	// preserving ECMAScript NaN/±0/±Inf edge cases) for Math.sin, cos, tan,
	// exp, log, and pow instead of exact 0-ULP libm.wasm calls. Leave false
	// (the default) for 100% bit-identical QuickJS-NG results.
	FastMath bool

	// MaxWasmStackBytes is the maximum stack compiled code may use, in
	// bytes. Zero keeps the Wasmtime default. Deeper recursion stops with a
	// *TrapError of kind TrapStackOverflow.
	MaxWasmStackBytes int

	// Cache, if not nil, stores and looks up the native code Wasmtime
	// generates. See Cache for the trust it requires.
	Cache Cache

	// Limits bounds the bytecode decoder and the compiler.
	Limits CompileLimits
}

// ValueKind is the kind of value a compiled function returns.
type ValueKind uint8

// Value kinds.
const (
	KindUndefined ValueKind = iota
	KindBool
	KindNumber
)

// String returns the JavaScript typeof name of the kind.
func (k ValueKind) String() string {
	switch k {
	case KindUndefined:
		return "undefined"
	case KindBool:
		return "boolean"
	case KindNumber:
		return "number"
	default:
		return "ValueKind(" + strconv.Itoa(int(k)) + ")"
	}
}

// ParamKind is the inferred kind of a parameter of a compiled function.
type ParamKind uint8

// Parameter kinds.
const (
	ParamNumber       ParamKind = iota // a JavaScript number
	ParamFloat64Array                  // a Float64Array
	ParamIgnored                       // never read by the function: any argument is accepted
)

// ParamInfo describes one parameter of a compiled function.
type ParamInfo struct {
	Kind ParamKind
	// Mutated reports that the function, directly, through a local alias or
	// through any function it calls, may store into the elements of this
	// array parameter.
	Mutated bool
}

// FuncInfo describes a compiled function.
type FuncInfo struct {
	Name            string      // global binding name, or ES module export name
	DefinedArgCount int         // Function.prototype.length of the JavaScript function
	Params          []ParamInfo // one per formal parameter
	ReturnKind      ValueKind   // the single kind of value the function returns
	UsesMemory      bool        // the function or a callee uses linear memory
}

// SkipCode says why a function was not compiled.
type SkipCode uint8

// Skip codes.
const (
	SkipUnsupportedOpcode    SkipCode = iota + 1
	SkipNotNormalFunc                 // async, generator, async generator, derived class constructor
	SkipNonSimpleParams               // destructuring, rest or default parameters
	SkipClosureCapture                // captures variables of an enclosing function
	SkipDynamicBinding                // depends on a reassignable global, or the file uses eval/with
	SkipTypeConflict                  // a variable or a control-flow merge would need two types
	SkipMixedReturn                   // returns values of different kinds on different paths
	SkipCalleeSkipped                 // calls a function that is not compiled
	SkipIrreducibleCFG                // irreducible control flow
	SkipTranscendentalStrict          // uses a transcendental under Config.StrictTranscendentals
	SkipTooLarge                      // exceeds an engine limit on the parameters or locals of one function
)

// String returns a short description of the code.
func (c SkipCode) String() string {
	switch c {
	case SkipUnsupportedOpcode:
		return "unsupported opcode"
	case SkipNotNormalFunc:
		return "not a normal function"
	case SkipNonSimpleParams:
		return "non-simple parameters"
	case SkipClosureCapture:
		return "closure capture"
	case SkipDynamicBinding:
		return "dynamic binding"
	case SkipTypeConflict:
		return "type conflict"
	case SkipMixedReturn:
		return "mixed return kinds"
	case SkipCalleeSkipped:
		return "callee skipped"
	case SkipIrreducibleCFG:
		return "irreducible control flow"
	case SkipTranscendentalStrict:
		return "transcendental function in strict mode"
	case SkipTooLarge:
		return "function too large"
	default:
		return "SkipCode(" + strconv.Itoa(int(c)) + ")"
	}
}

// Skip records one function that was not compiled.
type Skip struct {
	Name   string
	Code   SkipCode
	PC     int // bytecode offset of the offending instruction, -1 for a whole-function reason
	Detail string
}

// funcMeta is everything the runtime keeps about one compiled function,
// public or internal. It holds no reference to the decoded bytecode or the
// IR.
type funcMeta struct {
	info      FuncInfo         // Name is "" for an internal function
	debugName string           // never empty
	index     int              // function index: the export is wasmgen.FuncExportName(index)
	binding   unit.BindingKind // how JavaScript reaches the function
	deps      unit.Deps        // the mutable bindings the code was compiled against
	sig       wasmgen.FuncSig  // the Wasm signature, from the manifest
	numeric   bool             // every parameter is a number or ignored
	numbers   int              // number of ParamNumber parameters
	arrays    int              // number of ParamFloat64Array parameters
	mutates   bool             // some array parameter is Mutated
}

// Module is an immutable, compiled AOT module.
//
// A Module is safe for concurrent use: any number of goroutines may call
// Instantiate, Bind and the accessors at once. After Close, Instantiate and
// Bind fail with ErrClosed; instances created earlier stay valid until they
// are closed themselves.
type Module struct {
	eng           *engineEntry // nil when nothing was compiled
	wasm          []byte
	manifest      wasmgen.Manifest
	funcs         []funcMeta     // indexed by function index
	public        []int          // indexes into funcs of the public functions, in source order
	byName        map[string]int // public name → index into funcs
	skips         []Skip
	esModule      bool
	cacheHit      bool
	interruptible bool
	strictTrans   bool
	fastMath      bool
	limits        CompileLimits

	mu       sync.Mutex
	closed   bool
	refs     int              // the Module itself plus every open Instance
	native   *wasmtime.Module // closed when refs drops to zero
	bytecode []byte           // compact QuickJS bytecode for on-demand SharedMemory bind; cleared on Close
}

// Compile compiles src with rt.Compile and translates every supported
// function of the resulting bytecode. It does not evaluate src: rt is only
// used as a compiler.
func Compile(rt *qngg.Runtime, name, src string, cfg Config) (*Module, error) {
	if rt == nil {
		return nil, errors.New("aot: nil runtime")
	}

	var opts []qngg.EvalOption
	if name != "" {
		opts = append(opts, qngg.WithFilename(name))
	}

	if cfg.AsModule {
		opts = append(opts, qngg.WithModule())
	}

	prog, err := rt.Compile(src, opts...)
	if err != nil {
		return nil, fmt.Errorf("aot: quickjs compile: %w", err)
	}

	if cfg.Cache == nil {
		cfg.Cache = runtimeCache(rt)
	}

	return CompileBytecode(prog.Bytes(), cfg)
}

// CompileBytecode translates every supported function of a QuickJS-NG
// bytecode image, as returned by qngg.Runtime.Compile.
//
// The bytecode may come from an untrusted source: a malformed, corrupted or
// oversized image is rejected with a *BytecodeError and never makes the
// compiler panic or the generated code unsafe.
func CompileBytecode(bytecode []byte, cfg Config) (*Module, error) {
	if cfg.MaxWasmStackBytes < 0 {
		return nil, fmt.Errorf("aot: negative MaxWasmStackBytes %d", cfg.MaxWasmStackBytes)
	}

	file, err := qjsbc.Decode(bytecode, qjsbc.Limits(cfg.Limits))
	if err != nil {
		return nil, decodeError(err)
	}

	res, err := unit.Compile(file, unit.Options{StrictTranscendentals: cfg.StrictTranscendentals})
	if err != nil {
		return nil, &InternalError{Stage: "unit", Cause: err}
	}

	m := &Module{
		skips:         convertSkips(res.Skipped),
		esModule:      file.IsModule,
		interruptible: !cfg.DisableInterruption,
		byName:        map[string]int{},
		refs:          1,
	}

	if res.Module == nil || len(res.Module.Funcs) == 0 {
		return m, nil
	}

	out, err := wasmgen.EmitWithOptions(res.Module, wasmgen.EmitOptions{FastMath: cfg.FastMath})
	if err != nil {
		return nil, &InternalError{Stage: "wasmgen", Cause: err}
	}

	if err := m.setFuncs(res.Funcs, &out.Manifest); err != nil {
		return nil, err
	}

	eng, err := engineFor(engineKey{interruptible: m.interruptible, maxWasmStack: cfg.MaxWasmStackBytes})
	if err != nil {
		return nil, err
	}

	profile := eng.profile
	if cfg.FastMath {
		profile += ";fast-math"
	}

	native, hit, err := loadModule(eng.engine, cfg.Cache, profile, out.Wasm, &out.Manifest)
	if err != nil {
		return nil, err
	}

	m.eng = eng
	m.wasm = out.Wasm
	m.manifest = out.Manifest
	m.cacheHit = hit
	m.native = native
	m.bytecode = slices.Clone(bytecode)
	m.strictTrans = cfg.StrictTranscendentals
	m.fastMath = cfg.FastMath
	m.limits = cfg.Limits

	return m, nil
}

// convertFunc maps the middle end's description of a function to the
// runtime's.
func convertFunc(fm *unit.FuncMeta) (funcMeta, error) {
	out := funcMeta{
		info: FuncInfo{
			DefinedArgCount: fm.DefinedArgCount,
			Params:          make([]ParamInfo, len(fm.Params)),
			UsesMemory:      fm.UsesMemory,
		},
		debugName: fm.DebugName,
		index:     fm.Index,
		binding:   fm.Binding,
		deps:      cloneDeps(fm.Deps),
		numeric:   true,
	}

	if fm.Binding != unit.BindInternal {
		out.info.Name = fm.Name
	}

	switch fm.Result {
	case ir.KindNumber:
		out.info.ReturnKind = KindNumber
	case ir.KindBool:
		out.info.ReturnKind = KindBool
	case ir.KindUndef:
		out.info.ReturnKind = KindUndefined
	default:
		return funcMeta{}, fmt.Errorf("unexpected result kind %v", fm.Result)
	}

	for i, p := range fm.Params {
		switch p.Kind {
		case unit.ParamNumber:
			out.info.Params[i] = ParamInfo{Kind: ParamNumber}
			out.numbers++
		case unit.ParamFloat64Array:
			out.info.Params[i] = ParamInfo{Kind: ParamFloat64Array, Mutated: p.Mutated}
			out.arrays++
			out.numeric = false
			out.mutates = out.mutates || p.Mutated
		case unit.ParamIgnored:
			out.info.Params[i] = ParamInfo{Kind: ParamIgnored}
		default:
			return funcMeta{}, fmt.Errorf("unexpected kind %d of parameter %d", p.Kind, i)
		}
	}

	return out, nil
}

func cloneDeps(d unit.Deps) unit.Deps {
	return unit.Deps{
		Funcs:       slices.Clone(d.Funcs),
		Globals:     slices.Clone(d.Globals),
		MathProps:   slices.Clone(d.MathProps),
		NumberProps: slices.Clone(d.NumberProps),
		Consts:      slices.Clone(d.Consts),
	}
}

// wasmSignature is the Wasm signature the function ABI of wasmgen assigns
// to a function with the given parameter and result kinds.
func wasmSignature(info *FuncInfo) wasmgen.FuncSig {
	var sig wasmgen.FuncSig

	for _, p := range info.Params {
		switch p.Kind {
		case ParamNumber:
			sig.Params = append(sig.Params, wasmgen.F64)
		case ParamFloat64Array:
			sig.Params = append(sig.Params, wasmgen.I32, wasmgen.I32)
		case ParamIgnored:
		}
	}

	switch info.ReturnKind {
	case KindNumber:
		sig.Results = []wasmgen.ValType{wasmgen.F64}
	case KindBool:
		sig.Results = []wasmgen.ValType{wasmgen.I32}
	case KindUndefined:
	}

	return sig
}

func convertSkips(skips []unit.Skip) []Skip {
	if len(skips) == 0 {
		return nil
	}

	out := make([]Skip, len(skips))
	for i, s := range skips {
		out[i] = Skip{Name: s.Name, Code: convertSkipCode(s.Code), PC: s.PC, Detail: s.Detail}
	}

	return out
}

// convertSkipCode maps the middle end's skip code to the public one. The
// two enumerations are kept equal one to one; a test pins that.
func convertSkipCode(c unit.SkipCode) SkipCode {
	switch c {
	case unit.SkipUnsupportedOpcode:
		return SkipUnsupportedOpcode
	case unit.SkipNotNormalFunc:
		return SkipNotNormalFunc
	case unit.SkipNonSimpleParams:
		return SkipNonSimpleParams
	case unit.SkipClosureCapture:
		return SkipClosureCapture
	case unit.SkipDynamicBinding:
		return SkipDynamicBinding
	case unit.SkipTypeConflict:
		return SkipTypeConflict
	case unit.SkipMixedReturn:
		return SkipMixedReturn
	case unit.SkipCalleeSkipped:
		return SkipCalleeSkipped
	case unit.SkipIrreducibleCFG:
		return SkipIrreducibleCFG
	case unit.SkipTranscendentalStrict:
		return SkipTranscendentalStrict
	case unit.SkipTooLarge:
		return SkipTooLarge
	default:
		return SkipCode(c)
	}
}

// Close releases the compiled code. It is idempotent. Instances created
// before Close keep working until they are closed; Instantiate and Bind
// fail with ErrClosed afterwards.
func (m *Module) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.closed {
		return nil
	}

	m.closed = true
	m.bytecode = nil
	m.releaseLocked()

	return nil
}

// IsESModule reports whether the module was compiled from an ES module. Its
// functions are then named by their export names, and it cannot be bound to
// a runtime's global scope.
func (m *Module) IsESModule() bool { return m.esModule }

// CacheHit reports whether the native code came from Config.Cache instead
// of being compiled.
func (m *Module) CacheHit() bool { return m.cacheHit }

// WasmBytes returns a copy of the generated WebAssembly binary, or nil if
// no function was compiled.
func (m *Module) WasmBytes() []byte { return slices.Clone(m.wasm) }

// Functions returns the compiled public functions in source order.
func (m *Module) Functions() []FuncInfo {
	out := make([]FuncInfo, len(m.public))
	for i, idx := range m.public {
		out[i] = cloneInfo(&m.funcs[idx].info)
	}

	return out
}

// Lookup returns the description of the compiled public function name.
func (m *Module) Lookup(name string) (FuncInfo, bool) {
	idx, ok := m.byName[name]
	if !ok {
		return FuncInfo{}, false
	}

	return cloneInfo(&m.funcs[idx].info), true
}

// Skipped returns every top-level function that was not compiled, in source
// order, with the reason.
func (m *Module) Skipped() []Skip { return slices.Clone(m.skips) }

// setFuncs builds the function table from the middle end's metadata and
// checks it against the manifest of the generated module: the raw calls an
// Instance makes rely on every signature being exactly the one derived from
// the parameter and result kinds.
func (m *Module) setFuncs(metas []unit.FuncMeta, manifest *wasmgen.Manifest) error {
	if len(metas) != len(manifest.Funcs) {
		return &InternalError{Stage: abiStage, Cause: fmt.Errorf(
			"%d compiled functions, manifest has %d", len(metas), len(manifest.Funcs))}
	}

	m.funcs = make([]funcMeta, len(metas))

	for i := range metas {
		fm, err := convertFunc(&metas[i])
		if err == nil && (metas[i].Index != i || manifest.Funcs[i].Index != i ||
			manifest.Funcs[i].Name != wasmgen.FuncExportName(i)) {
			err = fmt.Errorf("function index %d, manifest index %d (%q) at position %d",
				metas[i].Index, manifest.Funcs[i].Index, manifest.Funcs[i].Name, i)
		}

		if err == nil {
			fm.sig = manifest.Funcs[i].Sig

			if want := wasmSignature(&fm.info); !slices.Equal(want.Params, fm.sig.Params) ||
				!slices.Equal(want.Results, fm.sig.Results) {
				err = fmt.Errorf("manifest signature %v does not match the inferred kinds", fm.sig)
			}
		}

		if err != nil {
			return &InternalError{Func: metas[i].DebugName, Stage: abiStage, Cause: err}
		}

		m.funcs[i] = fm

		if fm.info.Name == "" {
			continue
		}

		if _, dup := m.byName[fm.info.Name]; dup {
			return &InternalError{Func: fm.info.Name, Stage: abiStage, Cause: errors.New("duplicate public name")}
		}

		m.byName[fm.info.Name] = i
		m.public = append(m.public, i)
	}

	return nil
}

// acquire takes a reference on the compiled code for a new Instance.
func (m *Module) acquire() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.closed {
		return ErrClosed
	}

	m.refs++

	return nil
}

// release drops the reference taken by acquire.
func (m *Module) release() {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.releaseLocked()
}

func (m *Module) releaseLocked() {
	m.refs--

	if m.refs == 0 && m.native != nil {
		m.native.Close()
		m.native = nil
	}
}

func cloneInfo(info *FuncInfo) FuncInfo {
	out := *info
	out.Params = slices.Clone(info.Params)

	return out
}

// engineKey identifies an engine profile: the settings that change the
// code an engine generates or the limits it runs it under.
type engineKey struct {
	interruptible bool
	maxWasmStack  int
}

// engineEntry is one engine of the pool with libm.wasm compiled for it,
// which provides every function generated code may import.
type engineEntry struct {
	engine  *wasmtime.Engine
	libm    *wasmtime.Module
	profile string // identifies the engine configuration in cache keys
	bump    func() // engine.IncrementEpoch
}

// Engines are created on first use and live for the rest of the process:
// modules and instances of every Module with the same profile share one.
var (
	engineMu sync.Mutex
	engines  = map[engineKey]*engineEntry{}
)

func engineFor(key engineKey) (*engineEntry, error) {
	if err := wasmtime.LoadError(); err != nil {
		return nil, fmt.Errorf("aot: load wasmtime: %w", err)
	}

	engineMu.Lock()
	defer engineMu.Unlock()

	if e, ok := engines[key]; ok {
		return e, nil
	}

	cfg := wasmtime.NewConfig()
	cfg.SetEpochInterruption(key.interruptible)
	cfg.SetWasmBulkMemory(true)
	cfg.SetWasmTailCall(true)
	cfg.SetWasmSIMD(true)

	if key.maxWasmStack > 0 {
		cfg.SetMaxWasmStack(key.maxWasmStack)
	}

	engine := wasmtime.NewEngineWithConfig(cfg)

	lm, err := compileLibm(engine)
	if err != nil {
		engine.Close()

		return nil, err
	}

	e := &engineEntry{
		engine: engine,
		libm:   lm,
		profile: "epoch=" + strconv.FormatBool(key.interruptible) +
			";stack=" + strconv.Itoa(key.maxWasmStack) + ";bulk-memory;tail-call;simd",
		bump: engine.IncrementEpoch,
	}
	engines[key] = e

	return e, nil
}

var (
	sharedLibmMu sync.Mutex
	sharedLibm   = map[*wasmtime.Engine]*wasmtime.Module{}
)

// libmForEngine compiles and caches libm.wasm once per Wasmtime engine so
// shared-memory Tier 2 bindings can link "libm" into qngg.Runtime's store.
func libmForEngine(engine *wasmtime.Engine) (*wasmtime.Module, error) {
	sharedLibmMu.Lock()
	defer sharedLibmMu.Unlock()

	if lm, ok := sharedLibm[engine]; ok {
		return lm, nil
	}

	lm, err := compileLibm(engine)
	if err != nil {
		return nil, err
	}

	sharedLibm[engine] = lm

	return lm, nil
}

var errLibmExport = errors.New("libm.wasm does not export it with its signature")

// compileLibm compiles libm.wasm for engine and checks that it exports
// every function of wasmgen.Hosts with its signature.
func compileLibm(engine *wasmtime.Engine) (*wasmtime.Module, error) {
	lm, err := wasmtime.NewModule(engine, libm.Wasm)
	if err != nil {
		return nil, &InternalError{Stage: "link", Cause: fmt.Errorf("compile libm.wasm: %w", err)}
	}

	exports := map[string]*wasmtime.FuncType{}

	for _, ex := range lm.Exports() {
		if ft := ex.Type().FuncType(); ft != nil {
			exports[ex.Name()] = ft
		}
	}

	for _, h := range wasmgen.Hosts {
		ft, ok := exports[h.Name]
		if !ok || !sameSig(ft, h.Sig) {
			lm.Close()

			return nil, &InternalError{Func: h.Name, Stage: "link", Cause: errLibmExport}
		}
	}

	return lm, nil
}

func sameSig(ft *wasmtime.FuncType, sig wasmgen.FuncSig) bool {
	same := func(got []*wasmtime.ValType, want []wasmgen.ValType) bool {
		if len(got) != len(want) {
			return false
		}

		for i, t := range want {
			k, ok := wasmValKind(t)
			if !ok || got[i].Kind() != k {
				return false
			}
		}

		return true
	}

	return same(ft.Params(), sig.Params) && same(ft.Results(), sig.Results)
}

func rawF64(x float64) wasmtime.ValRaw { return wasmtime.ValRawI64(int64(math.Float64bits(x))) }

func rawToF64(v wasmtime.ValRaw) float64 { return math.Float64frombits(uint64(v.I64())) }
