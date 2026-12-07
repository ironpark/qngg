// Package aot is a pure-Go Ahead-Of-Time compiler that translates supported
// JavaScript functions from QuickJS-NG bytecode (via qngg.Runtime.Compile)
// directly into Core WebAssembly and executes them at native speed via
// Wasmtime's Cranelift compiler — with zero external toolchains, context
// interruption, on-disk module caching, and automatic fallback to QuickJS
// for unsupported functions.
package aot

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/internal/atomicfile"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

const (
	wasmPageBytes  = 64 << 10
	initialHeapPtr = 16
)

var (
	engineMu sync.Mutex
	engines  [2]*wasmtime.Engine // 0: non-interruptible, 1: interruptible
)

func getEngine(interruptible bool) (*wasmtime.Engine, error) {
	if err := wasmtime.LoadError(); err != nil {
		return nil, fmt.Errorf("load wasmtime: %w", err)
	}

	idx := 0
	if interruptible {
		idx = 1
	}

	engineMu.Lock()
	defer engineMu.Unlock()

	if engines[idx] == nil {
		cfg := wasmtime.NewConfig()
		cfg.SetEpochInterruption(interruptible)
		cfg.SetWasmBulkMemory(true)
		engines[idx] = wasmtime.NewEngineWithConfig(cfg)
	}

	return engines[idx], nil
}

// Config configures AOT compilation and execution.
type Config struct {
	// DisableInterruption compiles generated Wasm without Wasmtime epoch
	// interruption checks. Contexts are then checked only before a call starts.
	DisableInterruption bool

	// CacheDir, if non-empty, caches the compiled Wasmtime module on disk so
	// subsequent processes deserialize it without recompiling.
	CacheDir string

	// AsModule compiles source code as an ES module (qngg.AsModule) when using
	// Compile. Ignored by CompileBytecode.
	AsModule bool
}

// Module holds the AOT-compiled Wasmtime module for all supported functions
// extracted from a JavaScript script or ES module.
type Module struct {
	config      Config
	engine      *wasmtime.Engine
	module      *wasmtime.Module
	wasmBytes   []byte
	funcs       map[string]compiledFuncMeta
	order       []string
	skipped     map[string]string
	mathImports []string
	usesMemory  bool
}

// Compile compiles src using rt.Compile to obtain QuickJS-NG bytecode, then
// translates every supported function into Core WebAssembly compiled by
// Wasmtime Cranelift. Unsupported functions are listed in SkippedFunctions and
// continue running on QuickJS.
func Compile(rt *qngg.Runtime, name, src string, cfg Config) (*Module, error) {
	var opts []qngg.EvalOption
	if cfg.AsModule {
		opts = append(opts, qngg.AsModule())
	}

	bc, err := rt.Compile(name, src, opts...)
	if err != nil {
		return nil, fmt.Errorf("quickjs compile: %w", err)
	}

	return CompileBytecode(bc, cfg)
}

// CompileBytecode translates a QuickJS-NG bytecode blob from Runtime.Compile
// into an AOT-compiled Module.
func CompileBytecode(bytecode []byte, cfg Config) (*Module, error) {
	bf, err := ParseBytecode(bytecode)
	if err != nil {
		return nil, fmt.Errorf("parse quickjs bytecode: %w", err)
	}

	res, err := compileBytecode(bf)
	if err != nil {
		return nil, fmt.Errorf("compile to wasm: %w", err)
	}

	funcs := make(map[string]compiledFuncMeta, len(res.compiled))
	order := make([]string, 0, len(res.compiled))

	for _, meta := range res.compiled {
		funcs[meta.name] = meta
		order = append(order, meta.name)
	}

	m := &Module{
		config:      cfg,
		wasmBytes:   res.wasmBytes,
		funcs:       funcs,
		order:       order,
		skipped:     res.skipped,
		mathImports: res.mathImports,
		usesMemory:  res.usesMemory,
	}

	if len(res.wasmBytes) == 0 {
		return m, nil
	}

	eng, err := getEngine(!cfg.DisableInterruption)
	if err != nil {
		return nil, err
	}

	mod, err := loadOrCompileWasm(eng, res.wasmBytes, cfg.CacheDir, !cfg.DisableInterruption)
	if err != nil {
		return nil, err
	}

	m.engine = eng
	m.module = mod

	return m, nil
}

func loadOrCompileWasm(
	eng *wasmtime.Engine, wasm []byte, cacheDir string, interruptible bool,
) (*wasmtime.Module, error) {
	var cacheFile string

	if cacheDir != "" {
		if err := os.MkdirAll(cacheDir, 0o755); err != nil {
			return nil, fmt.Errorf("create aot cache dir %s: %w", cacheDir, err)
		}

		h := fnv.New64a()
		_, _ = h.Write(wasm)
		cacheFile = filepath.Join(cacheDir, fmt.Sprintf(
			"qngg-aot-%s-%016x-%t.cwasm", wasmtime.Version, h.Sum64(), interruptible,
		))

		if mod, err := wasmtime.NewModuleDeserializeFile(eng, cacheFile); err == nil {
			return mod, nil
		}
	}

	mod, err := wasmtime.NewModule(eng, wasm)
	if err != nil {
		return nil, fmt.Errorf("wasmtime compile generated wasm: %w", err)
	}

	if cacheFile != "" {
		serialized, serErr := mod.Serialize()
		if serErr != nil {
			return nil, fmt.Errorf("serialize aot module: %w", serErr)
		}

		writeErr := atomicfile.Write(cacheFile, 0o644, func(w io.Writer) error {
			_, err := bytes.NewReader(serialized).WriteTo(w)

			return err //nolint:wrapcheck // wrapped below
		})
		if writeErr != nil {
			return nil, fmt.Errorf("write aot cache file %s: %w", cacheFile, writeErr)
		}
	}

	return mod, nil
}

// CompiledFunctions returns the names of JavaScript functions compiled to Wasm.
func (m *Module) CompiledFunctions() []string {
	return append([]string(nil), m.order...)
}

// SkippedFunctions returns a map of function names that fell back to QuickJS
// along with the reason each function was not AOT-compiled.
func (m *Module) SkippedFunctions() map[string]string {
	return maps.Clone(m.skipped)
}

// ParamKinds returns the inferred parameter kinds of a compiled function.
func (m *Module) ParamKinds(name string) ([]ParamKind, bool) {
	meta, ok := m.funcs[name]
	if !ok {
		return nil, false
	}

	return append([]ParamKind(nil), meta.params...), true
}

// WasmBytes returns the generated Core WebAssembly binary (nil if no functions
// were compiled).
func (m *Module) WasmBytes() []byte {
	return append([]byte(nil), m.wasmBytes...)
}

// Instantiate creates a new Wasmtime instance of m ready to invoke compiled
// functions directly or attach them to a qngg.Runtime. An Instance is not safe
// for concurrent use; instantiate one per goroutine or guard access.
func (m *Module) Instantiate() (*Instance, error) {
	if m.module == nil {
		return &Instance{mod: m, exports: map[string]*aotExport{}}, nil
	}

	store := wasmtime.NewStore(m.engine)
	intr := &aotInterrupter{}

	if !m.config.DisableInterruption {
		store.SetEpochDeadline(1)
		store.SetEpochDeadlineCallback(intr.check)
	}

	linker := wasmtime.NewLinker(m.engine)
	if err := linkMathImports(linker, m.mathImports); err != nil {
		linker.Close()
		store.Close()

		return nil, err
	}

	inst, err := linker.Instantiate(store, m.module)
	if err != nil {
		linker.Close()
		store.Close()

		return nil, fmt.Errorf("instantiate aot wasm: %w", err)
	}

	exports, err := resolveExports(store, inst, m.funcs)
	if err != nil {
		linker.Close()
		store.Close()

		return nil, err
	}

	var (
		mem  *wasmtime.Memory
		heap *wasmtime.Global
	)

	if m.usesMemory {
		if ex := inst.GetExport(store, "memory"); ex != nil {
			mem = ex.Memory()
		}

		if ex := inst.GetExport(store, "__heap"); ex != nil {
			heap = ex.Global()
		}
	}

	return &Instance{
		mod:       m,
		store:     store,
		linker:    linker,
		instance:  inst,
		memory:    mem,
		heap:      heap,
		exports:   exports,
		interrupt: intr,
	}, nil
}

func resolveExports(
	store *wasmtime.Store, inst *wasmtime.Instance, funcs map[string]compiledFuncMeta,
) (map[string]*aotExport, error) {
	exports := make(map[string]*aotExport, len(funcs))

	for name, meta := range funcs {
		fn := inst.GetFunc(store, name)
		if fn == nil {
			return nil, fmt.Errorf("missing wasm export %q", name)
		}

		wasmSlots := 0

		for _, k := range meta.params {
			if k == ParamFloat64Slice {
				wasmSlots += 2
			} else {
				wasmSlots++
			}
		}

		exports[name] = &aotExport{
			fn:        fn,
			params:    meta.params,
			writesMem: meta.writesMem,
			vals:      make([]wasmtime.ValRaw, max(wasmSlots, 1)),
		}
	}

	return exports, nil
}

func linkMathImports(linker *wasmtime.Linker, names []string) error {
	for _, name := range names {
		var err error

		switch name {
		case "sin":
			err = linker.FuncWrap("env", "math_sin", math.Sin)
		case "cos":
			err = linker.FuncWrap("env", "math_cos", math.Cos)
		case "tan":
			err = linker.FuncWrap("env", "math_tan", math.Tan)
		case "asin":
			err = linker.FuncWrap("env", "math_asin", math.Asin)
		case "acos":
			err = linker.FuncWrap("env", "math_acos", math.Acos)
		case "atan":
			err = linker.FuncWrap("env", "math_atan", math.Atan)
		case "atan2":
			err = linker.FuncWrap("env", "math_atan2", math.Atan2)
		case "exp":
			err = linker.FuncWrap("env", "math_exp", math.Exp)
		case "log":
			err = linker.FuncWrap("env", "math_log", math.Log)
		case "log2":
			err = linker.FuncWrap("env", "math_log2", math.Log2)
		case "log10":
			err = linker.FuncWrap("env", "math_log10", math.Log10)
		case "pow":
			err = linker.FuncWrap("env", "math_pow", math.Pow)
		case "hypot":
			err = linker.FuncWrap("env", "math_hypot", math.Hypot)
		case "cbrt":
			err = linker.FuncWrap("env", "math_cbrt", math.Cbrt)
		case "round":
			err = linker.FuncWrap("env", "math_round", jsMathRound)
		case "sign":
			err = linker.FuncWrap("env", "math_sign", jsMathSign)
		default:
			return fmt.Errorf("unknown math import %q", name)
		}

		if err != nil {
			return fmt.Errorf("define env.math_%s: %w", name, err)
		}
	}

	return nil
}

// jsMathRound implements ECMAScript Math.round (ties toward +Infinity).
func jsMathRound(x float64) float64 {
	if math.IsNaN(x) || math.IsInf(x, 0) || x == 0 {
		return x
	}

	if x >= -0.5 && x < 0 {
		return math.Copysign(0, -1)
	}

	return math.Floor(x + 0.5)
}

func jsMathSign(x float64) float64 {
	if math.IsNaN(x) || x == 0 {
		return x
	}

	if x < 0 {
		return -1
	}

	return 1
}

type aotInterrupter struct {
	ctx         context.Context
	err         error
	watched     context.Context
	stopWatched func() bool
}

func (in *aotInterrupter) check() (uint64, error) {
	if in.ctx != nil && in.ctx.Err() != nil {
		in.err = fmt.Errorf("%w: %w", qngg.ErrInterrupted, context.Cause(in.ctx))

		return 0, in.err
	}

	return 1, nil
}

func (in *aotInterrupter) watch(ctx context.Context, engine *wasmtime.Engine) {
	if ctx == in.watched || ctx.Done() == nil {
		return
	}

	in.unwatch()
	in.watched = ctx
	in.stopWatched = context.AfterFunc(ctx, engine.IncrementEpoch)
}

func (in *aotInterrupter) unwatch() {
	if in.stopWatched != nil {
		in.stopWatched()
	}

	in.watched, in.stopWatched = nil, nil
}

type aotExport struct {
	fn        *wasmtime.Func
	params    []ParamKind
	writesMem bool
	vals      []wasmtime.ValRaw
}

// Instance is a live Wasmtime instance of an AOT-compiled Module.
type Instance struct {
	mod       *Module
	store     *wasmtime.Store
	linker    *wasmtime.Linker
	instance  *wasmtime.Instance
	memory    *wasmtime.Memory
	heap      *wasmtime.Global
	exports   map[string]*aotExport
	interrupt *aotInterrupter
}

// Close releases the underlying Wasmtime store and linker.
func (in *Instance) Close() {
	if in == nil {
		return
	}

	if in.interrupt != nil {
		in.interrupt.unwatch()
	}

	if in.store != nil {
		in.store.Close()
		in.store = nil
	}

	if in.linker != nil {
		in.linker.Close()
		in.linker = nil
	}

	in.instance = nil
	in.memory = nil
	in.heap = nil
}

// Call invokes a purely numeric AOT-compiled JavaScript function directly on
// Wasmtime without crossing into QuickJS.
func (in *Instance) Call(ctx context.Context, name string, args ...float64) (float64, error) {
	ex, err := in.prepareCall(ctx, name)
	if err != nil {
		return 0, err
	}

	if len(args) != len(ex.params) {
		return 0, fmt.Errorf("function %q expects %d arguments, got %d", name, len(ex.params), len(args))
	}

	for i, k := range ex.params {
		if k != ParamNumber {
			return 0, fmt.Errorf("function %q parameter %d requires a slice; use CallWith", name, i)
		}

		ex.vals[i] = wasmtime.ValRawI64(int64(math.Float64bits(args[i])))
	}

	return in.execRaw(ctx, ex, name)
}

// CallWith invokes an AOT-compiled function accepting numeric (float64/int/int64)
// and/or []float64 slice arguments. Slices mutated by JavaScript are copied back
// into the caller's Go slices when the call returns.
func (in *Instance) CallWith(ctx context.Context, name string, args ...any) (float64, error) {
	ex, err := in.prepareCall(ctx, name)
	if err != nil {
		return 0, err
	}

	if len(args) != len(ex.params) {
		return 0, fmt.Errorf("function %q expects %d arguments, got %d", name, len(ex.params), len(args))
	}

	type sliceBinding struct {
		dst []float64
		ptr uint32
	}

	var bindings []sliceBinding

	heapCursor := uint32(initialHeapPtr)
	slot := 0

	for i, k := range ex.params {
		if k == ParamNumber {
			v, err := toFloat64Arg(args[i])
			if err != nil {
				return 0, fmt.Errorf("function %q arg %d: %w", name, i, err)
			}

			ex.vals[slot] = wasmtime.ValRawI64(int64(math.Float64bits(v)))
			slot++

			continue
		}

		sl, ok := args[i].([]float64)
		if !ok {
			return 0, fmt.Errorf("function %q arg %d: expected []float64, got %T", name, i, args[i])
		}

		ptr, nextCursor, err := in.writeFloat64Slice(heapCursor, sl)
		if err != nil {
			return 0, err
		}

		bindings = append(bindings, sliceBinding{dst: sl, ptr: ptr})
		ex.vals[slot] = wasmtime.ValRawI32(int32(ptr))
		ex.vals[slot+1] = wasmtime.ValRawI32(int32(len(sl)))
		slot += 2
		heapCursor = nextCursor
	}

	if in.heap != nil && len(bindings) > 0 {
		if err := in.heap.Set(in.store, wasmtime.ValI32(int32(heapCursor))); err != nil {
			return 0, fmt.Errorf("set aot heap pointer: %w", err)
		}

		defer func() {
			if in.store != nil && (in.interrupt == nil || in.interrupt.err == nil) {
				_ = in.heap.Set(in.store, wasmtime.ValI32(initialHeapPtr))
			}
		}()
	}

	res, err := in.execRaw(ctx, ex, name)
	if err != nil {
		return 0, err
	}

	if ex.writesMem && len(bindings) > 0 {
		memData := in.memory.UnsafeData(in.store)

		for _, b := range bindings {
			readFloat64Slice(memData, b.ptr, b.dst)
		}
	}

	return res, nil
}

// Attach replaces every AOT-compiled function in rt's global scope with a
// native host binding that invokes the compiled Wasm function, propagating the
// active call's context for interruption while leaving skipped functions
// running on QuickJS.
func (in *Instance) Attach(rt *qngg.Runtime) error {
	for _, name := range in.mod.order {
		ex := in.exports[name]
		fnName := name

		if slices.Contains(ex.params, ParamFloat64Slice) {
			if err := rt.SetFunc(name, in.makeSliceHostFunc(ex, fnName)); err != nil {
				return fmt.Errorf("attach %q: %w", name, err)
			}

			continue
		}

		hostFn := in.makeNumericHostFunc(ex, fnName)
		if err := rt.Set(name, hostFn); err != nil {
			return fmt.Errorf("attach %q: %w", name, err)
		}
	}

	return nil
}

func (in *Instance) writeFloat64Slice(cursor uint32, sl []float64) (ptr, nextCursor uint32, err error) {
	byteLen := uint64(len(sl)) * 8
	end := uint64(cursor) + byteLen

	if err := in.ensureMemoryBytes(end); err != nil {
		return 0, 0, err
	}

	memData := in.memory.UnsafeData(in.store)

	for i, v := range sl {
		binary.LittleEndian.PutUint64(memData[cursor+uint32(i*8):], math.Float64bits(v))
	}

	return cursor, uint32(end), nil
}

func readFloat64Slice(memData []byte, ptr uint32, dst []float64) {
	for i := range dst {
		dst[i] = math.Float64frombits(binary.LittleEndian.Uint64(memData[ptr+uint32(i*8):]))
	}
}

func (in *Instance) ensureMemoryBytes(need uint64) error {
	if in.memory == nil {
		return errors.New("aot module has no linear memory")
	}

	curPages := in.memory.Size(in.store)
	if need <= curPages*wasmPageBytes {
		return nil
	}

	wantPages := (need + wasmPageBytes - 1) / wasmPageBytes
	if _, err := in.memory.Grow(in.store, wantPages-curPages); err != nil {
		return fmt.Errorf("grow aot memory: %w", err)
	}

	return nil
}

func (in *Instance) prepareCall(ctx context.Context, name string) (*aotExport, error) {
	if in == nil || in.store == nil {
		return nil, errors.New("aot instance is closed")
	}

	if in.interrupt != nil && in.interrupt.err != nil {
		return nil, in.interrupt.err
	}

	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("context done before aot call: %w", context.Cause(ctx))
	}

	ex, ok := in.exports[name]
	if !ok {
		return nil, fmt.Errorf("function %q was not AOT-compiled", name)
	}

	return ex, nil
}

func (in *Instance) execRaw(ctx context.Context, ex *aotExport, name string) (float64, error) {
	if !in.mod.config.DisableInterruption {
		in.interrupt.ctx = ctx
		in.interrupt.watch(ctx, in.mod.engine)

		defer func() { in.interrupt.ctx = nil }()
	}

	if err := ex.fn.CallUnchecked(in.store, ex.vals); err != nil {
		if in.interrupt != nil && in.interrupt.err != nil {
			return 0, in.interrupt.err
		}

		return 0, fmt.Errorf("aot call %q failed: %w", name, err)
	}

	return math.Float64frombits(uint64(ex.vals[0].I64())), nil
}

func (in *Instance) makeNumericHostFunc(ex *aotExport, fnName string) any {
	switch len(ex.params) {
	case 0:
		return func(ctx context.Context) (float64, error) {
			return in.Call(ctx, fnName)
		}
	case 1:
		return func(ctx context.Context, a float64) (float64, error) {
			return in.Call(ctx, fnName, a)
		}
	case 2:
		return func(ctx context.Context, a, b float64) (float64, error) {
			return in.Call(ctx, fnName, a, b)
		}
	case 3:
		return func(ctx context.Context, a, b, c float64) (float64, error) {
			return in.Call(ctx, fnName, a, b, c)
		}
	default:
		return func(ctx context.Context, args ...float64) (float64, error) {
			return in.Call(ctx, fnName, args...)
		}
	}
}

func (in *Instance) makeSliceHostFunc(ex *aotExport, fnName string) qngg.Function {
	return func(call *qngg.FunctionCall) (*qngg.Value, error) {
		jsArgs := call.Args()
		if len(jsArgs) != len(ex.params) {
			return nil, &qngg.Error{
				Name:    "TypeError",
				Message: fmt.Sprintf("%s expects %d arguments, got %d", fnName, len(ex.params), len(jsArgs)),
			}
		}

		goArgs := make([]any, len(ex.params))
		sliceArgs := make([][]float64, len(ex.params))

		for i, k := range ex.params {
			if k == ParamNumber {
				goArgs[i] = jsArgs[i].Float64()

				continue
			}

			sl, err := jsValToFloat64Slice(jsArgs[i])
			if err != nil {
				return nil, err
			}

			sliceArgs[i] = sl
			goArgs[i] = sl
		}

		res, err := in.CallWith(call.Context(), fnName, goArgs...)
		if err != nil {
			return nil, err
		}

		if ex.writesMem {
			for i, k := range ex.params {
				if k != ParamFloat64Slice {
					continue
				}

				if err := writeBackJSArray(jsArgs[i], sliceArgs[i]); err != nil {
					return nil, err
				}
			}
		}

		return call.Runtime().NewFloat64(res), nil
	}
}

func isFloat64Array(v *qngg.Value) bool {
	if v.Type() != "TypedArray" {
		return false
	}

	ctor, err := v.Get("constructor")
	if err != nil {
		return false
	}
	defer ctor.Free()

	name, err := ctor.Get("name")
	if err != nil {
		return false
	}
	defer name.Free()

	return name.String() == "Float64Array"
}

func jsValToFloat64Slice(v *qngg.Value) ([]float64, error) {
	if isFloat64Array(v) {
		raw, err := v.Bytes()
		if err == nil && len(raw)%8 == 0 {
			out := make([]float64, len(raw)/8)
			for i := range out {
				out[i] = math.Float64frombits(binary.LittleEndian.Uint64(raw[i*8:]))
			}

			return out, nil
		}
	}

	sl, err := v.As[[]float64]()
	if err != nil {
		return nil, fmt.Errorf("convert slice argument: %w", err)
	}

	return sl, nil
}

func writeBackJSArray(v *qngg.Value, sl []float64) error {
	for i, val := range sl {
		if err := v.SetIndex(uint32(i), val); err != nil {
			return fmt.Errorf("write back array index %d: %w", i, err)
		}
	}

	return nil
}

func toFloat64Arg(v any) (float64, error) {
	switch x := v.(type) {
	case float64:
		return x, nil
	case float32:
		return float64(x), nil
	case int:
		return float64(x), nil
	case int32:
		return float64(x), nil
	case int64:
		return float64(x), nil
	case uint:
		return float64(x), nil
	case uint32:
		return float64(x), nil
	case uint64:
		return float64(x), nil
	default:
		return 0, fmt.Errorf("expected numeric argument, got %T", v)
	}
}
