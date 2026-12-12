package wasmgen

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"

	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/mir/kernel"
	"github.com/ironpark/qngg/aot/internal/wasmenc"
)

// Shared-memory Tier 2 module names and exports.
const (
	// SharedQJSModule is the import module name for qjs.wasm memory and helpers.
	SharedQJSModule = "qjs"
	// SharedLibmModule is the import module name for libm.wasm math helpers.
	SharedLibmModule = "libm"
	// SharedMemoryName is the imported linear memory name on SharedQJSModule.
	SharedMemoryName = "memory"
	// SharedTableName is the imported function table on SharedQJSModule,
	// used by guards with SharedFuncSpec.Fallback.
	SharedTableName = "__indirect_function_table"

	// SharedExportNativeCalls, SharedExportGuardDeclines, and
	// SharedExportDeoptBailouts name the exported mutable i64 counters.
	SharedExportNativeCalls   = "$native_calls"
	SharedExportGuardDeclines = "$guard_declines"
	SharedExportDeoptBailouts = "$deopt_bailouts"
	// SharedExportSetIntFlag sets the QJSRuntime.interrupt_flag address (0 = off).
	SharedExportSetIntFlag = "$set_int_flag"
)

// SharedFuncExportName returns the export name of the JSAOTFunc guard for
// ir.Func index.
func SharedFuncExportName(index int) string { return "g" + strconv.Itoa(index) }

// SharedABI supplies the QuickJS-NG wasm32 struct offsets used by the in-place
// Tier 2 JSAOTFunc guard wrappers (populated from QJS_GetABIOffsets).
type SharedABI struct {
	OffCtxRuntime            uint32
	OffRTCurStackFrame       uint32
	OffStackFrameIsCtorByte  uint32
	MaskStackFrameIsCtor     uint32
	OffObjClassID            uint32
	OffObjFastArrayByte      uint32
	MaskObjFastArray         uint32
	OffObjArrayPtr           uint32
	OffObjArrayCount         uint32
	OffObjArrayTypedArray    uint32
	OffObjArrayBuffer        uint32
	OffTypedArrayBuffer      uint32
	OffArrayBufferDetached   uint32
	OffArrayBufferImmutable  uint32
	OffArrayBufferMaxByteLen uint32
	ClassFloat64Array        uint32
	// OffObjFuncVarRefs (JSObject.u.func.var_refs) and OffVarRefPValue
	// (JSVarRef.pvalue) are required only by specs with Captures.
	OffObjFuncVarRefs uint32
	OffVarRefPValue   uint32
	// ClassArray, OffObjProp (JSObject.prop) and the aot_num_elems bit are
	// required only by specs with a plain Array variant (HasPlain).
	ClassArray         uint32
	OffObjProp         uint32
	OffObjNumElemsByte uint32
	MaskObjNumElems    uint32
	// OffObjFuncBytecode (JSObject.u.func.function_bytecode) and
	// OffFuncBCAOTFallbackSlot are required only by specs with Fallback.
	OffObjFuncBytecode       uint32
	OffFuncBCAOTFallbackSlot uint32
	// ClassBytecodeFunction is checked on every intermediate object of a
	// CapturePaths chain.
	ClassBytecodeFunction uint32
}

// SharedFuncSpec names one public ir.Func to expose via a JSAOTFunc guard.
type SharedFuncSpec struct {
	FuncIndex int    // index into ir.Module.Funcs
	Mutated   []bool // optional per-param mutability (len == len(f.Params))
	// Captures, if non-empty, makes the last len(Captures) parameters of the
	// function closure-variable reads instead of JS arguments: parameter
	// len(f.Params)-len(Captures)+k is loaded on every entry from
	// funcObj->u.func.var_refs[Captures[k]]->pvalue and must be a number
	// (the guard declines otherwise). Those parameters must be KindNumber.
	Captures []int
	// CapturePaths, if non-nil, replaces Captures with var_refs chains (see
	// unit.FuncMeta.CapturePaths): every element but the last loads a
	// function object whose var_refs the next one indexes.
	CapturePaths [][]int

	// HasPlain adds a variant of the function for plain number-only Arrays:
	// Module.Funcs[PlainIndex] has the same parameters with ir.ElemValue
	// arrays. The guard calls it when every array argument is a fast,
	// number-only JS Array whose length is its element count, and the
	// entry range guard of the variant (erg.go) holds. FuncIndex is then the
	// Float64Array variant.
	HasPlain   bool
	PlainIndex int

	// Fallback makes the guard call the function's Tier 1 code
	// (JSFunctionBytecode.aot_fallback_slot, when non-zero) through
	// "qjs"."__indirect_function_table" instead of returning
	// JS_UNINITIALIZED when it declines or the Tier 2 code bails before any
	// side effect.
	Fallback bool
}

// SharedConfig configures EmitShared.
type SharedConfig struct {
	// DisableInterrupts omits loop-header and recursive-entry interrupt checks.
	DisableInterrupts bool
	// DisableStackCheck omits the $rec_depth guard on recursive functions.
	DisableStackCheck bool
	// FastMath emits pure-Wasm fast approximations for Math.sin/cos/tan/exp/log/pow.
	FastMath bool
	// Funcs lists the public functions requested for shared-memory dispatch.
	Funcs []SharedFuncSpec
}

// SharedFunc describes one exported JSAOTFunc guard wrapper in SharedOutput.
type SharedFunc struct {
	FuncIndex  int    // index into ir.Module.Funcs
	ExportName string // SharedFuncExportName(FuncIndex)
}

// SharedOutput is the result of EmitShared.
type SharedOutput struct {
	Wasm        []byte       // nil when no requested function is eligible
	Funcs       []SharedFunc // exported JSAOTFunc guards for eligible functions
	Skipped     []int        // FuncIndex values ineligible for shared-memory dispatch
	LibmImports []string     // ordered function names imported from SharedLibmModule
	NeedPollInt bool         // true if "qjs"."qjs_rt_poll_interrupt" is imported
	NeedTable   bool         // true if "qjs"."__indirect_function_table" is imported
}

// QuickJS-NG wasm32 NaN-boxing constants (64-bit, JS_NAN_BOXING = 1).
const (
	sharedFloat64TagAddend   uint64 = 0x7ff8000a
	sharedFloat64AddShift    uint64 = 9 << 32
	sharedFloat64Threshold   uint64 = 17 << 32
	sharedObjectTagThreshold uint64 = 0xffffffff00000000
	sharedJSFalse            uint64 = 1 << 32
	sharedJSUndefined        uint64 = 3 << 32
	sharedJSUninitialized    uint64 = 4 << 32
	sharedJSException        uint64 = 6 << 32
	sharedJSNaN              uint64 = 0xfffffff600000000
)

// Shared-module global indices.
const (
	sharedGlobalBail          uint32 = 0 // mut i32: 0=ok, -1=interrupted, >0=deopt bail
	sharedGlobalIntFlag       uint32 = 1 // mut i32: addr of QJSRuntime.interrupt_flag (0=off)
	sharedGlobalRecDepth      uint32 = 2 // mut i32: active recursive call depth
	sharedGlobalNativeCalls   uint32 = 3 // mut i64: exported $native_calls
	sharedGlobalGuardDeclines uint32 = 4 // mut i64: exported $guard_declines
	sharedGlobalDeoptBailouts uint32 = 5 // mut i64: exported $deopt_bailouts

	sharedBailInterrupted   int32 = -1
	sharedBailStackOverflow int32 = 100
	sharedMaxRecDepth       int32 = 2048
)

// JSAOTFunc fixed parameter indices:
// (ctx i32, funcObj i64, thisVal i64, argc i32, argv i32, icData i32) -> i64.
const (
	guardParamCtx     uint32 = 0
	guardParamFuncObj uint32 = 1
	guardParamThisVal uint32 = 2
	guardParamArgc    uint32 = 3
	guardParamArgv    uint32 = 4
	guardParamICData  uint32 = 5
	guardNumParams    uint32 = 6
)

var (
	sigJSAOTFunc = FuncSig{
		Params:  []ValType{I32, I64, I64, I32, I32, I32},
		Results: []ValType{I64},
	}
	sigPollInt    = FuncSig{Params: []ValType{I32}, Results: []ValType{I32}}
	sigSetIntFlag = FuncSig{Params: []ValType{I32}}
)

// EmitShared compiles the eligible subset of cfg.Funcs into a single
// shared-memory Core WebAssembly module linked against "qjs"."memory" and
// "libm".* with in-place JSAOTFunc guard wrappers. Functions that allocate
// local arena arrays (OpNewArray) or that may bail after mutating a
// Float64Array are listed in SharedOutput.Skipped so the caller can keep them
// on the isolated staging-buffer Instance path.
//
// EmitShared leaves wasmgen's frozen Emit contract untouched.
func EmitShared(mod *ir.Module, abi SharedABI, cfg SharedConfig) (*SharedOutput, error) {
	return emitShared(mod, abi, cfg, nil)
}

// PlainArrayIndices reserves a variant for each allocation-free call tree,
// including scalar callees. Both versions must have identical call topology.
func PlainArrayIndices(src *ir.Module) []int {
	next := len(src.Funcs)

	idx := make([]int, next)
	for i, alloc := range allocatingFuncs(src) {
		idx[i] = -1
		if !alloc {
			idx[i] = next
			next++
		}
	}

	return idx
}

// EmitKernels specializes verified unit output for automatic promotion.
// plainIdx maps each allocation-free function to its plain variant, or
// is nil for detached compilation. Keep proof inputs paired with the
// module they describe; callers cannot supply proofs for arbitrary IR.
func EmitKernels(src *ir.Module, plainIdx []int, abi SharedABI, cfg SharedConfig) (*SharedOutput, error) {
	mod := &ir.Module{Funcs: slices.Clone(src.Funcs)}
	graphs := make(map[int]*kernel.Graph)

	eligible := plainIdx
	if eligible == nil {
		eligible = PlainArrayIndices(src)
	}

	for i, f := range src.Funcs {
		if eligible[i] < 0 {
			continue
		}

		if slices.ContainsFunc(f.Params, func(t ir.Type) bool { return t.Kind == ir.KindArray }) {
			graphs[i] = kernel.Build(f, nil)
			mod.Funcs[i] = graphs[i].Lower()
		}

		if plainIdx != nil {
			g := kernel.Build(f, plainIdx)
			graphs[plainIdx[i]] = g
			mod.Funcs = append(mod.Funcs, g.Lower())
		}
	}

	return emitShared(mod, abi, cfg, graphs)
}

func emitShared(mod *ir.Module, abi SharedABI, cfg SharedConfig, graphs map[int]*kernel.Graph) (*SharedOutput, error) {
	if mod == nil {
		return nil, errors.New("wasmgen: nil module")
	}

	if err := validateSharedInputs(mod, cfg); err != nil {
		return nil, err
	}

	an := analyzeSharedModule(mod, cfg, graphs)

	out := &SharedOutput{}

	eligible := selectEligible(an, cfg.Funcs, out)
	if len(eligible) == 0 {
		return out, nil
	}

	if err := validateSharedArrayABI(mod, abi, eligible); err != nil {
		return nil, err
	}

	if err := validateSharedCaptureABI(abi, eligible); err != nil {
		return nil, err
	}

	needed := reachableFuncs(mod, eligible)

	m := &moduleEmitter{
		mod:               mod,
		allocs:            an.allocs,
		kernels:           graphs,
		hostUsed:          make([]bool, len(Hosts)),
		fastMath:          cfg.FastMath,
		shared:            true,
		disableInterrupts: cfg.DisableInterrupts,
		disableStackCheck: cfg.DisableStackCheck,
		recursive:         an.recursive,
		funcCanBail:       an.funcCanBail,
	}

	internalFuncs, funcMap, err := lowerSharedInternalFuncs(m, mod, needed)
	if err != nil {
		return nil, err
	}

	internalFuncs, ergIdx := appendERGFuncs(mod, an, eligible, internalFuncs)

	sw := &sharedModuleWriter{
		needPollInt: m.needPollInt,
	}

	for _, spec := range eligible {
		sw.needTable = sw.needTable || spec.Fallback
	}

	hostIndex := make([]uint32, len(Hosts))

	for h, used := range m.hostUsed {
		if used {
			hostIndex[h] = uint32(len(sw.libmImports))
			sw.libmImports = append(sw.libmImports, Import{Name: Hosts[h].Name, Sig: Hosts[h].Sig})
			out.LibmImports = append(out.LibmImports, Hosts[h].Name)
		}
	}

	out.NeedPollInt = m.needPollInt
	out.NeedTable = sw.needTable

	sw.funcs = append(sw.funcs, internalFuncs...)

	var fastMathLocalIdx [numFastMath]uint32
	for k := range numFastMath {
		if m.fastMathUsed[k] {
			fastMathLocalIdx[k] = uint32(len(sw.funcs))
			sw.funcs = append(sw.funcs, buildFastMathFunc(m, k))
		}
	}

	setIntFlagLocalIdx := uint32(len(sw.funcs))
	sw.funcs = append(sw.funcs, sharedSetIntFlagFunc())

	for _, spec := range eligible {
		g := guardPlan{abi: abi, spec: spec, needPollInt: m.needPollInt, needRecDepth: m.needRecDepth}

		key := spec.FuncIndex
		if key < 0 {
			key = spec.PlainIndex
		}

		if spec.FuncIndex >= 0 {
			g.f64 = mod.Funcs[spec.FuncIndex]
			g.f64MayBail = m.funcCanBail[spec.FuncIndex]
			g.mutated = effectiveMutated(g.f64, spec.Mutated, an.funcStores[spec.FuncIndex])
		}

		if spec.HasPlain {
			g.plain = mod.Funcs[spec.PlainIndex]
			g.plainMayBail = m.funcCanBail[spec.PlainIndex]
			g.plainERG = an.needsERG[spec.PlainIndex]
		}

		guardLocalIdx := uint32(len(sw.funcs))
		sw.funcs = append(sw.funcs, buildSharedGuard(&g))
		name := SharedFuncExportName(key)
		sw.guardExports = append(sw.guardExports, sharedExport{name: name, localFuncIdx: guardLocalIdx})
		out.Funcs = append(out.Funcs, SharedFunc{FuncIndex: key, ExportName: name})
	}

	nFuncImports := uint32(len(sw.libmImports))
	pollIntIdx := uint32(0)

	if sw.needPollInt {
		pollIntIdx = 0
		nFuncImports++
	}

	resolveRef := func(r funcRef) uint32 {
		switch r.kind {
		case refPollInt:
			return pollIntIdx
		case refHost:
			if sw.needPollInt {
				return 1 + hostIndex[r.index]
			}

			return hostIndex[r.index]
		case refFastMath:
			return nFuncImports + fastMathLocalIdx[r.index]
		case refERG:
			return nFuncImports + ergIdx[r.index]
		case refTypeAOTFunc:
			// Already in the type section: it is every guard's type.
			return sw.typeIndex(sigJSAOTFunc)
		default: // refFunc
			return nFuncImports + funcMap[r.index]
		}
	}

	out.Wasm = sw.bytes(resolveRef, nFuncImports, setIntFlagLocalIdx)

	return out, nil
}

func validateSharedInputs(mod *ir.Module, cfg SharedConfig) error {
	for i, f := range mod.Funcs {
		if f == nil {
			return fmt.Errorf("wasmgen: Module.Funcs[%d] is nil", i)
		}

		if f.Index != i {
			return fmt.Errorf("wasmgen: Module.Funcs[%d] has Index %d", i, f.Index)
		}

		if err := ir.Verify(f, mod); err != nil {
			return fmt.Errorf("wasmgen: %w", err)
		}
	}

	seen := make(map[int]bool, len(cfg.Funcs))

	for _, spec := range cfg.Funcs {
		if spec.FuncIndex < 0 || spec.FuncIndex >= len(mod.Funcs) {
			return fmt.Errorf("wasmgen: shared func index %d out of range [0, %d)",
				spec.FuncIndex, len(mod.Funcs))
		}

		if seen[spec.FuncIndex] {
			return fmt.Errorf("wasmgen: duplicate shared func index %d", spec.FuncIndex)
		}

		seen[spec.FuncIndex] = true

		if spec.HasPlain {
			if spec.PlainIndex < 0 || spec.PlainIndex >= len(mod.Funcs) || seen[spec.PlainIndex] {
				return fmt.Errorf("wasmgen: f%d plain variant index %d out of range or duplicate",
					spec.FuncIndex, spec.PlainIndex)
			}

			seen[spec.PlainIndex] = true
		}

		if err := validateSharedSpec(mod, &spec); err != nil {
			return err
		}
	}

	return nil
}

func validateSharedSpec(mod *ir.Module, spec *SharedFuncSpec) error {
	f := mod.Funcs[spec.FuncIndex]
	if len(spec.Mutated) > 0 && len(spec.Mutated) != len(f.Params) {
		return fmt.Errorf("wasmgen: f%d Mutated length %d != param count %d",
			spec.FuncIndex, len(spec.Mutated), len(f.Params))
	}

	if err := validateSharedCaptures(f, spec.Captures); err != nil {
		return err
	}

	if spec.CapturePaths != nil && len(spec.CapturePaths) != len(spec.Captures) {
		return fmt.Errorf("wasmgen: f%d has %d capture paths for %d captures",
			spec.FuncIndex, len(spec.CapturePaths), len(spec.Captures))
	}

	for k, path := range spec.CapturePaths {
		if len(path) == 0 || path[0] != spec.Captures[k] || slices.ContainsFunc(path, func(i int) bool {
			return i < 0 || i > math.MaxUint16
		}) {
			return fmt.Errorf("wasmgen: f%d capture %d has an invalid path %v", spec.FuncIndex, k, path)
		}
	}

	if spec.HasPlain {
		return samePlainParams(f, mod.Funcs[spec.PlainIndex])
	}

	return nil
}

// samePlainParams checks that plain is f with plain Array parameters.
func samePlainParams(f, plain *ir.Func) error {
	if len(f.Params) != len(plain.Params) || f.Result != plain.Result {
		return fmt.Errorf("wasmgen: f%d and its plain variant f%d differ", f.Index, plain.Index)
	}

	for i, p := range f.Params {
		q := plain.Params[i]
		if p.Kind != q.Kind || (p.Kind == ir.KindArray && (p.Elem != ir.ElemFloat64 || q.Elem != ir.ElemValue)) {
			return fmt.Errorf("wasmgen: f%d parameter %d: plain variant f%d has %v", f.Index, i, plain.Index, q)
		}
	}

	return nil
}

func validateSharedCaptures(f *ir.Func, captures []int) error {
	if len(captures) > len(f.Params) {
		return fmt.Errorf("wasmgen: f%d has %d captures but %d params",
			f.Index, len(captures), len(f.Params))
	}

	first := len(f.Params) - len(captures)

	for k, idx := range captures {
		if idx < 0 || idx > math.MaxUint16 {
			return fmt.Errorf("wasmgen: f%d capture %d has invalid var_ref index %d", f.Index, k, idx)
		}

		if f.Params[first+k].Kind != ir.KindNumber {
			return fmt.Errorf("wasmgen: f%d capture param %d is %v, want number",
				f.Index, first+k, f.Params[first+k].Kind)
		}
	}

	return nil
}

func validateSharedArrayABI(mod *ir.Module, abi SharedABI, eligible []SharedFuncSpec) error {
	needArrays := false

	for _, spec := range eligible {
		if spec.HasPlain && (abi.ClassArray == 0 || abi.OffObjProp == 0 || abi.MaskObjNumElems == 0 ||
			abi.OffObjArrayPtr == 0 || abi.OffObjArrayCount == 0 || abi.MaskObjFastArray == 0) {
			return errors.New("wasmgen: SharedABI missing required plain Array offsets")
		}

		if spec.Fallback && (abi.OffObjFuncBytecode == 0 || abi.OffFuncBCAOTFallbackSlot == 0) {
			return errors.New("wasmgen: SharedABI missing required fallback offsets")
		}

		if spec.FuncIndex < 0 {
			continue
		}

		for _, p := range mod.Funcs[spec.FuncIndex].Params {
			if p.Kind == ir.KindArray {
				needArrays = true

				break
			}
		}
	}

	if !needArrays {
		return nil
	}

	if abi.OffObjClassID == 0 || abi.ClassFloat64Array == 0 ||
		abi.OffObjArrayPtr == 0 || abi.OffObjArrayCount == 0 ||
		abi.OffObjArrayTypedArray == 0 || abi.OffObjArrayBuffer == 0 ||
		abi.OffTypedArrayBuffer == 0 || abi.MaskObjFastArray == 0 {
		return errors.New("wasmgen: SharedABI missing required TypedArray offsets")
	}

	return nil
}

func validateSharedCaptureABI(abi SharedABI, eligible []SharedFuncSpec) error {
	for _, spec := range eligible {
		if len(spec.Captures) > 0 && (abi.OffObjFuncVarRefs == 0 || abi.OffVarRefPValue == 0) {
			return errors.New("wasmgen: SharedABI missing required closure var_ref offsets")
		}

		for _, path := range spec.CapturePaths {
			if len(path) > 1 && abi.ClassBytecodeFunction == 0 {
				return errors.New("wasmgen: SharedABI missing ClassBytecodeFunction for capture paths")
			}
		}
	}

	return nil
}

func effectiveMutated(f *ir.Func, specMut []bool, funcStores bool) []bool {
	if len(specMut) == len(f.Params) {
		return specMut
	}

	out := make([]bool, len(f.Params))
	for i, p := range f.Params {
		out[i] = p.Kind == ir.KindArray && funcStores
	}

	return out
}

func reachableFuncs(mod *ir.Module, specs []SharedFuncSpec) []int {
	visited := make([]bool, len(mod.Funcs))
	queue := make([]int, 0, len(specs))

	for _, s := range specs {
		if s.FuncIndex >= 0 && !visited[s.FuncIndex] {
			visited[s.FuncIndex] = true
			queue = append(queue, s.FuncIndex)
		}

		if s.HasPlain && !visited[s.PlainIndex] {
			visited[s.PlainIndex] = true
			queue = append(queue, s.PlainIndex)
		}
	}

	for head := 0; head < len(queue); head++ {
		f := mod.Funcs[queue[head]]
		for _, b := range f.Blocks {
			for _, v := range b.Insts {
				if v.Op == ir.OpCall && !visited[v.Aux] {
					visited[v.Aux] = true
					queue = append(queue, int(v.Aux))
				}
			}

			if b.Term.Kind == ir.TermTailCall && !visited[b.Term.Callee] {
				visited[b.Term.Callee] = true
				queue = append(queue, b.Term.Callee)
			}
		}
	}

	out := make([]int, 0, len(queue))

	for i, ok := range visited {
		if ok {
			out = append(out, i)
		}
	}

	return out
}

func lowerSharedInternalFuncs(
	m *moduleEmitter,
	mod *ir.Module,
	needed []int,
) ([]moduleFunc, map[int]uint32, error) {
	funcs := make([]moduleFunc, 0, len(needed))
	funcMap := make(map[int]uint32, len(needed))

	for _, idx := range needed {
		f := mod.Funcs[idx]

		mf, err := lowerFunc(m, f)
		if err != nil {
			return nil, nil, fmt.Errorf("wasmgen: shared f%d (%s): %w", f.Index, f.Name, err)
		}

		funcMap[idx] = uint32(len(funcs))
		funcs = append(funcs, mf)
	}

	return funcs, funcMap, nil
}

// ─────────────────────────────────────────────────────────────────────────
// Shared-mode hooks invoked by lowerFunc / array.go / structure.go / func.go
// ─────────────────────────────────────────────────────────────────────────

func (e *funcEmitter) emitBail(code int32) {
	if !e.m.shared {
		e.c.bail(code)

		return
	}

	e.c.i32Const(code)
	e.c.globalSet(sharedGlobalBail)
	e.emitZeroResult()
	e.c.op(opReturn)
}

func (e *funcEmitter) emitZeroResult() {
	switch e.f.Result.Kind {
	case ir.KindNumber:
		e.c.f64Const(0)
	case ir.KindBool:
		e.c.i32Const(0)
	}
}

func (e *funcEmitter) emitSharedBailCheck() {
	e.c.globalGet(sharedGlobalBail)
	e.c.structured(opIf, tVoid)
	e.emitZeroResult()
	e.c.op(opReturn)
	e.c.end()
}

func (e *funcEmitter) emitSharedInterruptCheck() {
	e.m.needPollInt = true
	e.c.globalGet(sharedGlobalIntFlag)
	e.c.localTee(e.scratchI0)
	e.c.structured(opIf, tVoid)
	e.c.localGet(e.scratchI0)
	e.c.mem(opI32Load, 2)
	e.c.structured(opIf, tVoid)
	e.c.i32Const(sharedBailInterrupted)
	e.c.globalSet(sharedGlobalBail)
	e.emitZeroResult()
	e.c.op(opReturn)
	e.c.end()
	e.c.end()
}

func (e *funcEmitter) emitSharedRecursionPrologue() {
	if !e.m.disableInterrupts {
		e.emitSharedInterruptCheck()
	}

	if e.m.disableStackCheck {
		return
	}

	e.m.needRecDepth = true
	e.c.globalGet(sharedGlobalRecDepth)
	e.c.i32Const(1)
	e.c.op(opI32Add)
	e.c.globalSet(sharedGlobalRecDepth)
	e.c.globalGet(sharedGlobalRecDepth)
	e.c.i32Const(sharedMaxRecDepth)
	e.c.op(opI32GtU)
	e.c.structured(opIf, tVoid)
	e.emitBail(sharedBailStackOverflow)
	e.c.end()
}

func (e *funcEmitter) emitSharedRecursionDec() {
	e.c.globalGet(sharedGlobalRecDepth)
	e.c.i32Const(1)
	e.c.op(opI32Sub)
	e.c.globalSet(sharedGlobalRecDepth)
}

// ─────────────────────────────────────────────────────────────────────────
// Eligibility, recursion, and rollback safety analysis
// ─────────────────────────────────────────────────────────────────────────

type sharedAnalysis struct {
	allocs       []bool
	recursive    []bool
	funcStores   []bool
	funcCanDeopt []bool // recoverable JS deopt (must not follow an OpArrayStore)
	funcCanBail  []bool // funcCanDeopt || fast interrupt check (sets $bail != 0)
	eligible     []bool
	needsERG     []bool          // accesses plain Arrays, directly or through callees
	ergs         []*kernel.Guard // for needsERG functions
}

func analyzeSharedModule(mod *ir.Module, cfg SharedConfig, graphs map[int]*kernel.Graph) *sharedAnalysis {
	n := len(mod.Funcs)
	an := &sharedAnalysis{
		allocs:       allocatingFuncs(mod),
		recursive:    findRecursiveFuncs(mod),
		funcStores:   make([]bool, n),
		funcCanDeopt: make([]bool, n),
		funcCanBail:  make([]bool, n),
		eligible:     make([]bool, n),
	}

	facts := make([]*funcSafetyFacts, n)
	for i, f := range mod.Funcs {
		facts[i] = analyzeFuncSafety(f)
		an.funcStores[i] = facts[i].directStore
		an.funcCanDeopt[i] = facts[i].directBail ||
			an.allocs[i] ||
			(an.recursive[i] && !cfg.DisableStackCheck)
		an.funcCanBail[i] = an.funcCanDeopt[i] ||
			(!cfg.DisableInterrupts && (facts[i].hasLoop || an.recursive[i] || facts[i].hasNonSelfTailCall))
	}

	// Propagate funcStores, funcCanDeopt, and funcCanBail across the call graph.
	propagateFlag(facts, an.funcStores)
	propagateFlag(facts, an.funcCanDeopt)
	propagateFlag(facts, an.funcCanBail)

	// A function is eligible iff it never allocates arena memory (!allocs) and
	// no recoverable deopt bail is reachable after any array store. (Interrupts
	// abort execution without re-running the function, so they cannot double-mutate.)
	canDeoptAfterStore := make([]bool, n)

	for i, f := range mod.Funcs {
		if an.funcStores[i] {
			canDeoptAfterStore[i] = funcCanBailAfterStore(f, facts[i], an.funcStores, an.funcCanDeopt)
		}
	}

	propagateFlag(facts, canDeoptAfterStore)

	an.analyzeERGs(mod, facts, graphs)

	for i := range mod.Funcs {
		an.eligible[i] = !an.allocs[i] && !canDeoptAfterStore[i] &&
			(!an.needsERG[i] || (an.ergs[i] != nil && an.ergs[i].OK))
	}

	return an
}

// selectEligible returns the specs with at least one eligible variant,
// FuncIndex -1 when only the plain variant is, recording the others in
// out.Skipped.
func selectEligible(an *sharedAnalysis, specs []SharedFuncSpec, out *SharedOutput) []SharedFuncSpec {
	var eligible []SharedFuncSpec

	for _, spec := range specs {
		f64OK := an.eligible[spec.FuncIndex]
		plainOK := spec.HasPlain && an.eligible[spec.PlainIndex]

		if !f64OK && !plainOK {
			out.Skipped = append(out.Skipped, spec.FuncIndex)

			continue
		}

		if !f64OK {
			spec.FuncIndex = -1
		}

		spec.HasPlain = plainOK
		eligible = append(eligible, spec)
	}

	return eligible
}

// appendERGFuncs appends the $erg functions the plain variants of eligible
// need to funcs, returning their local indexes by ir.Func index.
func appendERGFuncs(
	mod *ir.Module, an *sharedAnalysis, eligible []SharedFuncSpec, funcs []moduleFunc,
) ([]moduleFunc, map[int]uint32) {
	ergIdx := make(map[int]uint32)

	for _, spec := range eligible {
		if spec.HasPlain {
			collectERGFuncs(an, spec.PlainIndex, func(i int) {
				if _, ok := ergIdx[i]; !ok {
					ergIdx[i] = uint32(len(funcs))
					funcs = append(funcs, buildERGFunc(mod, mod.Funcs[i], an.ergs[i]))
				}
			})
		}
	}

	return funcs, ergIdx
}

// analyzeERGs computes the entry range guards of the functions that access
// plain Arrays (directly or through callees), callees first. Recursive ones
// have none.
func (an *sharedAnalysis) analyzeERGs(mod *ir.Module, facts []*funcSafetyFacts, graphs map[int]*kernel.Graph) {
	n := len(mod.Funcs)
	an.needsERG = make([]bool, n)
	an.ergs = make([]*kernel.Guard, n)

	for i, f := range mod.Funcs {
		an.needsERG[i] = usesValueElems(f)
	}

	propagateFlag(facts, an.needsERG)

	state := make([]uint8, n) // 0 new, 1 visiting, 2 done

	var visit func(i int)

	visit = func(i int) {
		if state[i] != 0 {
			return
		}

		state[i] = 1

		for _, c := range facts[i].callees {
			visit(c)
		}

		if an.needsERG[i] && !an.recursive[i] {
			g := graphs[i]
			if g == nil {
				// Legacy callers supplied already-specialized IR.
				g = kernel.Build(mod.Funcs[i], nil)
			}

			an.ergs[i] = kernel.Analyze(g, an.ergs, an.needsERG)
		}

		state[i] = 2
	}

	for i := range n {
		if an.needsERG[i] {
			visit(i)
		}
	}
}

// collectERGFuncs calls add for root and every function whose ERG the ERG
// of root calls.
func collectERGFuncs(an *sharedAnalysis, root int, add func(int)) {
	seen := map[int]bool{}

	var walk func(i int)

	walk = func(i int) {
		if seen[i] || !an.needsERG[i] {
			return
		}

		seen[i] = true

		add(i)

		for _, c := range an.ergs[i].Calls {
			walk(c.Callee)
		}
	}

	walk(root)
}

func propagateFlag(facts []*funcSafetyFacts, flag []bool) {
	for changed := true; changed; {
		changed = false

		for i, f := range facts {
			if flag[i] {
				continue
			}

			for _, callee := range f.callees {
				if flag[callee] {
					flag[i] = true
					changed = true

					break
				}
			}
		}
	}
}

// findRecursiveFuncs reports which functions lie on a call cycle (excluding
// pure self-tail calls, which lower to a loop without growing the Wasm stack).
func findRecursiveFuncs(mod *ir.Module) []bool {
	n := len(mod.Funcs)
	edges := make([][]int, n)

	for i, f := range mod.Funcs {
		for _, b := range f.Blocks {
			for _, v := range b.Insts {
				if v.Op == ir.OpCall {
					edges[i] = append(edges[i], int(v.Aux))
				}
			}

			if b.Term.Kind == ir.TermTailCall && b.Term.Callee != i {
				edges[i] = append(edges[i], b.Term.Callee)
			}
		}
	}

	rec := make([]bool, n)

	for start := range n {
		seen := make([]bool, n)

		stack := append([]int(nil), edges[start]...)

		for len(stack) > 0 {
			u := stack[len(stack)-1]
			stack = stack[:len(stack)-1]

			if u == start {
				rec[start] = true

				break
			}

			if seen[u] {
				continue
			}

			seen[u] = true
			stack = append(stack, edges[u]...)
		}
	}

	return rec
}

type funcSafetyFacts struct {
	directStore        bool
	directBail         bool
	hasLoop            bool
	hasNonSelfTailCall bool
	callees            []int
	// Per-block instruction bail flags (by value ID) for direct operations.
	instBails []bool
	termBails []bool
}

type blockProofs struct {
	nonNaN   map[int]bool // value IDs proven non-NaN in this block
	inBounds map[inBoundsKey]bool
}

type inBoundsKey struct {
	arrID int
	idxID int
}

func analyzeFuncSafety(f *ir.Func) *funcSafetyFacts {
	facts := &funcSafetyFacts{
		instBails: make([]bool, f.NumValues),
		termBails: make([]bool, len(f.Blocks)),
	}

	dom := ir.ComputeDominators(f)
	nonNegInt := computeNonNegInts(f)
	proofs := computeBlockProofs(f, dom, nonNegInt)
	calleeSet := make(map[int]bool)

	for _, b := range f.Blocks {
		for _, s := range b.Succs {
			if s.ID <= b.ID {
				facts.hasLoop = true
			}
		}

		bp := proofs[b.ID]

		for _, v := range b.Insts {
			switch v.Op {
			case ir.OpArrayStore:
				facts.directStore = true

				if arrayStoreCanBail(v, bp) {
					facts.instBails[v.ID] = true
					facts.directBail = true
				}
			case ir.OpArrayLoad:
				if arrayLoadCanBail(v, bp) {
					facts.instBails[v.ID] = true
					facts.directBail = true
				}
			case ir.OpCall:
				calleeSet[int(v.Aux)] = true
			}
		}

		switch b.Term.Kind {
		case ir.TermBail:
			facts.termBails[b.ID] = true
			facts.directBail = true
		case ir.TermTailCall:
			if b.Term.Callee == f.Index {
				facts.hasLoop = true
			} else {
				facts.hasNonSelfTailCall = true
				calleeSet[b.Term.Callee] = true
			}
		}
	}

	for c := range calleeSet {
		facts.callees = append(facts.callees, c)
	}

	return facts
}

func arrayLoadCanBail(v *ir.Value, bp blockProofs) bool {
	arr, idx := v.Args[0], v.Args[1]
	if arr.Type.Elem == ir.ElemValue {
		return false // in bounds by the entry range guard
	}

	if idx.Op == ir.OpConstNum {
		if idx.Num != idx.Num {
			return true
		}

		if v.OOB == ir.OOBNaN {
			return false
		}

		return true // constant index with OOBBail can still be >= arr.length
	}

	if v.OOB == ir.OOBBail {
		return !bp.inBounds[inBoundsKey{arrID: arr.ID, idxID: idx.ID}]
	}

	return !bp.nonNaN[idx.ID]
}

func arrayStoreCanBail(v *ir.Value, bp blockProofs) bool {
	idx := v.Args[1]
	if v.Args[0].Type.Elem == ir.ElemValue {
		return false
	}

	if idx.Op == ir.OpConstNum {
		return idx.Num != idx.Num
	}

	return !bp.nonNaN[idx.ID]
}

// computeNonNegInts identifies values guaranteed to be non-negative exact
// integers in [0, 2^31]: constants, OpArrayLen, OpShr (uint32), and counted
// loop induction phis initialized to a non-negative integer and stepped by +k
// while guarded by phi < arr.length.
func computeNonNegInts(f *ir.Func) []bool {
	ok := make([]bool, f.NumValues)

	for _, b := range f.Blocks {
		for _, v := range b.Insts {
			switch v.Op {
			case ir.OpConstNum:
				if v.Num == math.Trunc(v.Num) && v.Num >= 0 && v.Num < two32 {
					ok[v.ID] = true
				}
			case ir.OpArrayLen, ir.OpShr:
				ok[v.ID] = true
			}
		}
	}

	for changed := true; changed; {
		changed = false

		for _, b := range f.Blocks {
			for _, p := range b.Phis {
				if ok[p.ID] || p.Type.Kind != ir.KindNumber {
					continue
				}

				if isCountedLoopPhi(b, p, ok) {
					ok[p.ID] = true
					changed = true
				}
			}
		}
	}

	return ok
}

func isCountedLoopPhi(hdr *ir.Block, phi *ir.Value, nonNegInt []bool) bool {
	if len(hdr.Preds) < 2 {
		return false
	}

	// Must have an upper bound phi < arr.length at hdr so adding a small
	// non-negative step never loses float64 integer exactness.
	if !isLoopBoundedByLen(hdr, phi) {
		return false
	}

	hasInit := false

	for k, pred := range hdr.Preds {
		arg := phi.Args[k]
		if pred.ID < hdr.ID {
			if !nonNegInt[arg.ID] {
				return false
			}

			hasInit = true

			continue
		}

		if !isSmallPositiveStep(arg, phi) {
			return false
		}
	}

	return hasInit
}

func isLoopBoundedByLen(hdr *ir.Block, phi *ir.Value) bool {
	if hdr.Term.Kind != ir.TermBranch || hdr.Term.Cond == nil {
		return false
	}

	c := hdr.Term.Cond
	if c.Op != ir.OpLt || len(c.Args) != 2 {
		return false
	}

	return c.Args[0] == phi && c.Args[1].Op == ir.OpArrayLen
}

func isSmallPositiveStep(v, phi *ir.Value) bool {
	if v.Op != ir.OpAdd || len(v.Args) != 2 {
		return false
	}

	a, b := v.Args[0], v.Args[1]
	if b == phi {
		a, b = b, a
	}

	if a != phi || b.Op != ir.OpConstNum {
		return false
	}

	return b.Num == math.Trunc(b.Num) && b.Num >= 0 && b.Num <= 1024
}

// computeBlockProofs collects dominating branch predicates proven true at each
// block: any IEEE 754 ordered comparison (Lt/Le/Gt/Ge/Eq) proves both operands
// are non-NaN; Lt(idx, OpArrayLen(arr)) with nonNegInt[idx] proves in-bounds.
func computeBlockProofs(f *ir.Func, dom *ir.DomTree, nonNegInt []bool) []blockProofs {
	n := len(f.Blocks)
	proofs := make([]blockProofs, n)

	for bID := range n {
		bp := blockProofs{
			nonNaN:   make(map[int]bool),
			inBounds: make(map[inBoundsKey]bool),
		}

		// Walk up the dominator chain from bID to entry 0.
		for cur := bID; cur > 0; {
			parent := dom.Idom[cur]
			if parent < 0 {
				break
			}

			pb := f.Blocks[parent]
			if pb.Term.Kind == ir.TermBranch && pb.Term.Cond != nil &&
				len(pb.Succs) == 2 && pb.Succs[0].ID == cur && len(pb.Succs[0].Preds) == 1 {
				recordTrueCond(pb.Term.Cond, nonNegInt, &bp)
			}

			cur = parent
		}

		proofs[bID] = bp
	}

	return proofs
}

func recordTrueCond(c *ir.Value, nonNegInt []bool, bp *blockProofs) {
	switch c.Op {
	case ir.OpLt, ir.OpLe, ir.OpGt, ir.OpGe, ir.OpEq:
		if len(c.Args) != 2 {
			return
		}

		a, b := c.Args[0], c.Args[1]
		bp.nonNaN[a.ID] = true
		bp.nonNaN[b.ID] = true

		if c.Op == ir.OpLt && b.Op == ir.OpArrayLen && nonNegInt[a.ID] {
			bp.inBounds[inBoundsKey{arrID: b.Args[0].ID, idxID: a.ID}] = true
		}

		if c.Op == ir.OpGt && a.Op == ir.OpArrayLen && nonNegInt[b.ID] {
			bp.inBounds[inBoundsKey{arrID: a.Args[0].ID, idxID: b.ID}] = true
		}
	}
}

func funcCanBailAfterStore(
	f *ir.Func,
	facts *funcSafetyFacts,
	funcStores, funcCanBail []bool,
) bool {
	bailReachable := computeBailReachable(f, facts, funcCanBail)

	for _, b := range f.Blocks {
		if blockHasBailAfterStore(b, facts, funcStores, funcCanBail, bailReachable) {
			return true
		}
	}

	return false
}

func computeBailReachable(f *ir.Func, facts *funcSafetyFacts, funcCanBail []bool) []bool {
	reachable := make([]bool, len(f.Blocks))

	for _, b := range f.Blocks {
		if blockCanBailDirect(b, facts, funcCanBail) {
			reachable[b.ID] = true
		}
	}

	for changed := true; changed; {
		changed = false

		for _, b := range f.Blocks {
			if reachable[b.ID] {
				continue
			}

			for _, s := range b.Succs {
				if reachable[s.ID] {
					reachable[b.ID] = true
					changed = true

					break
				}
			}
		}
	}

	return reachable
}

func blockCanBailDirect(b *ir.Block, facts *funcSafetyFacts, funcCanBail []bool) bool {
	if facts.termBails[b.ID] || (b.Term.Kind == ir.TermTailCall && funcCanBail[b.Term.Callee]) {
		return true
	}

	for _, v := range b.Insts {
		if facts.instBails[v.ID] || (v.Op == ir.OpCall && funcCanBail[v.Aux]) {
			return true
		}
	}

	return false
}

func blockHasBailAfterStore(
	b *ir.Block,
	facts *funcSafetyFacts,
	funcStores, funcCanBail, bailReachable []bool,
) bool {
	seenStore := false

	for _, v := range b.Insts {
		if seenStore && (facts.instBails[v.ID] || (v.Op == ir.OpCall && funcCanBail[v.Aux])) {
			return true
		}

		// For OpArrayStore itself, bailIfNaN runs BEFORE the memory store.
		if v.Op == ir.OpArrayStore || (v.Op == ir.OpCall && funcStores[v.Aux]) {
			seenStore = true
		}
	}

	if !seenStore {
		return false
	}

	if facts.termBails[b.ID] || (b.Term.Kind == ir.TermTailCall && funcCanBail[b.Term.Callee]) {
		return true
	}

	for _, s := range b.Succs {
		if bailReachable[s.ID] {
			return true
		}
	}

	return false
}

// ─────────────────────────────────────────────────────────────────────────
// JSAOTFunc Guard Wrapper Codegen
// ─────────────────────────────────────────────────────────────────────────

func sharedSetIntFlagFunc() moduleFunc {
	c := &code{}
	c.localGet(0)
	c.globalSet(sharedGlobalIntFlag)

	return moduleFunc{sig: sigSetIntFlag, body: c}
}

type guardLocals struct {
	argLocal []uint32 // first local for each non-ignored param
	resLocal uint32
	tmpVal   uint32 // i64
	tmpPtr   uint32 // i32
	tmpI0    uint32 // i32
	locals   []byte
}

func allocGuardLocals(f *ir.Func) guardLocals {
	gl := guardLocals{argLocal: make([]uint32, len(f.Params))}
	alloc := func(t byte) uint32 {
		idx := guardNumParams + uint32(len(gl.locals))
		gl.locals = append(gl.locals, t)

		return idx
	}

	for i, p := range f.Params {
		switch p.Kind {
		case ir.KindNumber:
			gl.argLocal[i] = alloc(tF64)
		case ir.KindArray:
			gl.argLocal[i] = alloc(tI32)
			_ = alloc(tI32)
		}
	}

	switch f.Result.Kind {
	case ir.KindNumber:
		gl.resLocal = alloc(tF64)
	case ir.KindBool:
		gl.resLocal = alloc(tI32)
	}

	gl.tmpVal = alloc(tI64)
	gl.tmpPtr = alloc(tI32)
	gl.tmpI0 = alloc(tI32)

	return gl
}

// guardPlan describes one JSAOTFunc guard: a Float64Array variant, a plain
// Array variant, or both (the class of the first array argument picks).
type guardPlan struct {
	abi                      SharedABI
	spec                     SharedFuncSpec
	f64, plain               *ir.Func
	mutated                  []bool
	f64MayBail, plainMayBail bool
	plainERG                 bool
	needPollInt              bool
	needRecDepth             bool
}

func (g *guardPlan) fn() *ir.Func {
	if g.f64 != nil {
		return g.f64
	}

	return g.plain
}

func buildSharedGuard(g *guardPlan) moduleFunc {
	f := g.fn()
	abi := g.abi
	gl := allocGuardLocals(f)
	c := &code{}
	captures := g.spec.Captures
	numArgs := len(f.Params) - len(captures)

	c.structured(opBlock, tVoid) // $decline (depth 0)

	// 1. Reject constructor calls (`new fn(...)`).
	if abi.OffRTCurStackFrame != 0 && abi.MaskStackFrameIsCtor != 0 {
		c.localGet(guardParamCtx)
		c.memOff(opI32Load, 2, abi.OffCtxRuntime)
		c.memOff(opI32Load, 2, abi.OffRTCurStackFrame)
		c.memOff(opI32Load8U, 0, abi.OffStackFrameIsCtorByte)
		c.i32Const(int32(abi.MaskStackFrameIsCtor))
		c.op(opI32And)
		c.brIf(0) // -> $decline
	}

	// 2. Require argc >= last non-ignored parameter index + 1.
	minArgs := 0

	for i, p := range f.Params[:numArgs] {
		if p.Kind != ir.KindIgnored {
			minArgs = i + 1
		}
	}

	if minArgs > 0 {
		c.localGet(guardParamArgc)
		c.i32Const(int32(minArgs))
		c.op(opI32LtS)
		c.brIf(0) // -> $decline
	}

	// 3. Guard and unbox each number parameter in-place.
	firstArray := -1

	for i, p := range f.Params[:numArgs] {
		switch p.Kind {
		case ir.KindNumber:
			emitGuardUnboxNumber(c, uint32(i)*8, gl.argLocal[i], gl.tmpVal, 0)
		case ir.KindArray:
			if firstArray < 0 {
				firstArray = i
			}
		}
	}

	// 3b. Load each captured closure variable from the live closure's
	// var_refs: compiled code cannot run JavaScript, so the values are
	// invariant for the whole call and are reloaded on every entry.
	if len(captures) > 0 {
		paths := g.spec.CapturePaths

		for k, idx := range captures {
			path := []int{idx}
			if paths != nil {
				path = paths[k]
			}

			emitGuardLoadCapture(c, abi, path, gl.tmpVal)
			emitGuardUnboxNumberTOS(c, gl.argLocal[numArgs+k], gl.tmpVal, 0)
		}
	}

	switch {
	case g.plain != nil && g.f64 != nil && firstArray >= 0:
		c.structured(opBlock, tVoid) // $notPlain (depth 0, $decline 1)
		c.localGet(guardParamArgv)
		c.memOff(opI64Load, 3, uint32(firstArray)*8)
		c.localTee(gl.tmpVal)
		c.u64Const(sharedObjectTagThreshold)
		c.op(opI64LtU)
		c.brIf(1)
		c.localGet(gl.tmpVal)
		c.op(opI32WrapI64)
		c.memOff(opI32Load16U, 1, abi.OffObjClassID)
		c.i32Const(int32(abi.ClassArray))
		c.op(opI32Ne)
		c.brIf(0)
		g.emitVariant(c, &gl, g.plain, true, 1)
		c.end() // $notPlain
		g.emitVariant(c, &gl, g.f64, false, 0)
	case g.plain != nil:
		g.emitVariant(c, &gl, g.plain, true, 0)
	default:
		g.emitVariant(c, &gl, g.f64, false, 0)
	}

	c.end() // $decline

	c.globalGet(sharedGlobalGuardDeclines)
	c.i64Const(1)
	c.op(opI64Add)
	c.globalSet(sharedGlobalGuardDeclines)

	if g.spec.Fallback {
		// Tier 1 code installed under this guard, if any.
		c.localGet(guardParamFuncObj)
		c.op(opI32WrapI64)
		c.memOff(opI32Load, 2, abi.OffObjFuncBytecode)
		c.memOff(opI32Load, 2, abi.OffFuncBCAOTFallbackSlot)
		c.localTee(gl.tmpI0)
		c.structured(opIf, tI64)
		c.localGet(guardParamCtx)
		c.localGet(guardParamFuncObj)
		c.localGet(guardParamThisVal)
		c.localGet(guardParamArgc)
		c.localGet(guardParamArgv)
		c.localGet(guardParamICData)
		c.localGet(gl.tmpI0)
		c.call(opCallIndirect, funcRef{kind: refTypeAOTFunc})
		c.op(0) // table 0
		c.op(opElse)
		c.u64Const(sharedJSUninitialized)
		c.end()

		return moduleFunc{sig: sigJSAOTFunc, locals: gl.locals, body: c}
	}

	c.u64Const(sharedJSUninitialized)

	return moduleFunc{sig: sigJSAOTFunc, locals: gl.locals, body: c}
}

// emitVariant unboxes the array arguments for f (plain Arrays or
// Float64Arrays), calls it and returns its boxed result. decline is the
// depth of $decline.
func (g *guardPlan) emitVariant(c *code, gl *guardLocals, f *ir.Func, plain bool, decline uint32) {
	abi := g.abi
	numArgs := len(f.Params) - len(g.spec.Captures)

	for i, p := range f.Params[:numArgs] {
		if p.Kind != ir.KindArray {
			continue
		}

		if plain {
			emitGuardUnboxPlainArray(c, abi, uint32(i)*8, gl.argLocal[i], gl.tmpVal, gl.tmpPtr, decline)
		} else {
			emitGuardUnboxFloat64Array(c, abi, uint32(i)*8, g.mutated[i],
				gl.argLocal[i], gl.tmpVal, gl.tmpPtr, gl.tmpI0, decline)
		}
	}

	pushArgs := func() {
		for i, p := range f.Params {
			switch p.Kind {
			case ir.KindNumber:
				c.localGet(gl.argLocal[i])
			case ir.KindArray:
				c.localGet(gl.argLocal[i])
				c.localGet(gl.argLocal[i] + 1)
			}
		}
	}

	// The entry range guard: every plain Array access in bounds.
	if plain && g.plainERG {
		pushArgs()
		c.call(opCall, funcRef{kind: refERG, index: f.Index})
		c.op(opI32Eqz)
		c.brIf(decline)
	}

	mayBail := g.f64MayBail
	if plain {
		mayBail = g.plainMayBail
	}

	// Reset per-call state and call the unboxed Tier 2 function directly.
	if mayBail {
		c.i32Const(0)
		c.globalSet(sharedGlobalBail)
	}

	if g.needRecDepth {
		c.i32Const(0)
		c.globalSet(sharedGlobalRecDepth)
	}

	pushArgs()
	c.call(opCall, funcRef{kind: refFunc, index: f.Index})

	if f.Result.Kind == ir.KindNumber || f.Result.Kind == ir.KindBool {
		c.localSet(gl.resLocal)
	}

	// Handle deopt bail or fast interruption without trapping.
	if mayBail {
		emitGuardBailCheck(c, g.needPollInt, g.spec.Fallback, decline)
	}

	// Success: increment $native_calls and return NaN-boxed JSValue.
	c.globalGet(sharedGlobalNativeCalls)
	c.i64Const(1)
	c.op(opI64Add)
	c.globalSet(sharedGlobalNativeCalls)

	emitGuardBoxResult(c, f.Result.Kind, gl.resLocal, gl.tmpI0)
	c.op(opReturn)
}

// emitGuardLoadCapture pushes the JSValue of the closure variable at the
// end of path (see SharedFuncSpec.CapturePaths), declining (depth 0) when
// an intermediate value is not an object.
func emitGuardLoadCapture(c *code, abi SharedABI, path []int, tmpVal uint32) {
	c.localGet(guardParamFuncObj)

	for k, idx := range path {
		if k > 0 {
			// The previous variable holds a static closure: a function object.
			c.localTee(tmpVal)
			c.u64Const(sharedObjectTagThreshold)
			c.op(opI64LtU)
			c.brIf(0)
			c.localGet(tmpVal)
			c.op(opI32WrapI64)
			c.memOff(opI32Load16U, 1, abi.OffObjClassID)
			c.i32Const(int32(abi.ClassBytecodeFunction))
			c.op(opI32Ne)
			c.brIf(0)
			c.localGet(tmpVal)
		}

		c.op(opI32WrapI64)
		c.memOff(opI32Load, 2, abi.OffObjFuncVarRefs)
		c.memOff(opI32Load, 2, uint32(idx)*4)
		c.memOff(opI32Load, 2, abi.OffVarRefPValue)
		c.memOff(opI64Load, 3, 0)
	}
}

// emitGuardUnboxPlainArray checks that argument argvOff is a fast JS Array
// holding only numbers (aot_num_elems) whose length is its element count,
// and loads its (values, count), branching to depth decline otherwise.
func emitGuardUnboxPlainArray(c *code, abi SharedABI, argvOff, dstPtr, tmpVal, tmpPtr, decline uint32) {
	dstLen := dstPtr + 1

	c.localGet(guardParamArgv)
	c.memOff(opI64Load, 3, argvOff)
	c.localTee(tmpVal)
	c.u64Const(sharedObjectTagThreshold)
	c.op(opI64LtU)
	c.brIf(decline)

	c.localGet(tmpVal)
	c.op(opI32WrapI64)
	c.localTee(tmpPtr)
	c.memOff(opI32Load16U, 1, abi.OffObjClassID)
	c.i32Const(int32(abi.ClassArray))
	c.op(opI32Ne)
	c.brIf(decline)

	c.localGet(tmpPtr)
	c.memOff(opI32Load8U, 0, abi.OffObjFastArrayByte)
	c.i32Const(int32(abi.MaskObjFastArray))
	c.op(opI32And, opI32Eqz)
	c.brIf(decline)

	c.localGet(tmpPtr)
	c.memOff(opI32Load8U, 0, abi.OffObjNumElemsByte)
	c.i32Const(int32(abi.MaskObjNumElems))
	c.op(opI32And, opI32Eqz)
	c.brIf(decline)

	c.localGet(tmpPtr)
	c.memOff(opI32Load, 2, abi.OffObjArrayPtr)
	c.localTee(dstPtr)
	c.i32Const(7)
	c.op(opI32And)
	c.brIf(decline)

	c.localGet(tmpPtr)
	c.memOff(opI32Load, 2, abi.OffObjArrayCount)
	c.localTee(dstLen)
	c.i32Const(0)
	c.op(opI32Ne)
	c.localGet(dstPtr)
	c.op(opI32Eqz, opI32And)
	c.brIf(decline)

	// length (prop[0], a JS_TAG_INT) == count: no holes past the end.
	c.localGet(tmpPtr)
	c.memOff(opI32Load, 2, abi.OffObjProp)
	c.memOff(opI64Load, 3, 0)
	c.localGet(dstLen)
	c.op(opI64ExtendI32U)
	c.op(opI64Ne)
	c.brIf(decline)
}

func emitGuardUnboxNumber(c *code, argvOff, dstF64, tmpVal, decline uint32) {
	c.localGet(guardParamArgv)
	c.memOff(opI64Load, 3, argvOff)
	emitGuardUnboxNumberTOS(c, dstF64, tmpVal, decline)
}

// emitGuardUnboxNumberTOS unboxes the JSValue (i64) on top of the Wasm stack
// into dstF64, branching to $decline (at depth decline) on any non-number.
func emitGuardUnboxNumberTOS(c *code, dstF64, tmpVal, decline uint32) {
	c.localTee(tmpVal)
	c.u64Const(1 << 32)
	c.op(opI64LtU)
	c.structured(opIf, tF64)
	// JS_TAG_INT (tag == 0): sign-extend low 32 bits to f64.
	c.localGet(tmpVal)
	c.op(opI32WrapI64, opF64ConvertI32S)
	c.op(opElse)
	// JS_TAG_FLOAT64: (v + Float64AddShift) >= Float64Threshold.
	c.localGet(tmpVal)
	c.u64Const(sharedFloat64AddShift)
	c.op(opI64Add)
	c.u64Const(sharedFloat64Threshold)
	c.op(opI64LtU)
	c.brIf(decline + 1) // inside else
	c.localGet(tmpVal)
	c.u64Const(sharedFloat64TagAddend << 32)
	c.op(opI64Add, opF64ReinterpretI64)
	c.end()
	c.localSet(dstF64)
}

func emitGuardUnboxFloat64Array(
	c *code,
	abi SharedABI,
	argvOff uint32,
	mutated bool,
	dstPtr, tmpVal, tmpPtr, tmpI0, decline uint32,
) {
	dstLen := dstPtr + 1

	// Must be JS_TAG_OBJECT (u64 >= ObjectTagThreshold).
	c.localGet(guardParamArgv)
	c.memOff(opI64Load, 3, argvOff)
	c.localTee(tmpVal)
	c.u64Const(sharedObjectTagThreshold)
	c.op(opI64LtU)
	c.brIf(decline) // -> $decline

	// Check class_id == JS_CLASS_FLOAT64_ARRAY and fast_array == 1.
	c.localGet(tmpVal)
	c.op(opI32WrapI64)
	c.localTee(tmpPtr)
	c.memOff(opI32Load16U, 1, abi.OffObjClassID)
	c.i32Const(int32(abi.ClassFloat64Array))
	c.op(opI32Ne)
	c.brIf(decline)

	c.localGet(tmpPtr)
	c.memOff(opI32Load8U, 0, abi.OffObjFastArrayByte)
	c.i32Const(int32(abi.MaskObjFastArray))
	c.op(opI32And, opI32Eqz)
	c.brIf(decline)

	// Load JSArrayBuffer* via ta->buffer (JSObject*) -> u.array_buffer (JSArrayBuffer*):
	// check detached == 0, non-resizable (max_byte_length < 0), and if mutated, immutable == 0.
	c.localGet(tmpPtr)
	c.memOff(opI32Load, 2, abi.OffObjArrayTypedArray)
	c.memOff(opI32Load, 2, abi.OffTypedArrayBuffer)
	c.memOff(opI32Load, 2, abi.OffObjArrayBuffer)
	c.localTee(tmpI0)
	c.memOff(opI32Load8U, 0, abi.OffArrayBufferDetached)
	c.brIf(decline)

	if abi.OffArrayBufferMaxByteLen != 0 {
		c.localGet(tmpI0)
		c.memOff(opI32Load, 2, abi.OffArrayBufferMaxByteLen)
		c.i32Const(0)
		c.op(opI32GeS)
		c.brIf(decline) // resizable buffer -> decline to QuickJS
	}

	if mutated {
		c.localGet(tmpI0)
		c.memOff(opI32Load8U, 0, abi.OffArrayBufferImmutable)
		c.brIf(decline)
	}

	// Read (ptr, count) directly in shared linear memory (zero copy).
	c.localGet(tmpPtr)
	c.memOff(opI32Load, 2, abi.OffObjArrayPtr)
	c.localTee(dstPtr)
	c.i32Const(7)
	c.op(opI32And)
	c.brIf(decline) // defensive 8-byte alignment check

	c.localGet(tmpPtr)
	c.memOff(opI32Load, 2, abi.OffObjArrayCount)
	c.localTee(dstLen)
	c.i32Const(0)
	c.op(opI32Ne)
	c.localGet(dstPtr)
	c.op(opI32Eqz, opI32And)
	c.brIf(decline) // non-empty array with null backing pointer -> decline
}

func emitGuardBailCheck(c *code, needPollInt, fallback bool, decline uint32) {
	c.globalGet(sharedGlobalBail)
	c.structured(opIf, tVoid)

	if needPollInt {
		c.globalGet(sharedGlobalBail)
		c.i32Const(sharedBailInterrupted)
		c.op(opI32Eq)
		c.structured(opIf, tVoid)
		c.localGet(guardParamCtx)
		c.call(opCall, funcRef{kind: refPollInt})
		c.structured(opIf, tVoid)
		c.u64Const(sharedJSException)
		c.op(opReturn)
		c.end()
		c.u64Const(sharedJSUninitialized)
		c.op(opReturn)
		c.end()
	}

	c.globalGet(sharedGlobalDeoptBailouts)
	c.i64Const(1)
	c.op(opI64Add)
	c.globalSet(sharedGlobalDeoptBailouts)

	if fallback {
		// A deopt bail comes before any side effect: run Tier 1 instead.
		c.br(decline + 1)
	} else {
		c.u64Const(sharedJSUninitialized)
		c.op(opReturn)
	}

	c.end()
}

func emitGuardBoxResult(c *code, kind ir.Kind, resLocal, tmpI0 uint32) {
	switch kind {
	case ir.KindNumber:
		// Exact non-negative-zero int32 -> JS_TAG_INT, otherwise canonical JS_TAG_FLOAT64.
		c.localGet(resLocal)
		c.fc(fcI32TruncSatF64S)
		c.localTee(tmpI0)
		c.op(opF64ConvertI32S)
		c.localGet(resLocal)
		c.op(opF64Eq)
		c.localGet(resLocal)
		c.op(opI64ReinterpretF64)
		c.u64Const(0x8000000000000000)
		c.op(opI64Ne, opI32And)
		c.structured(opIf, tI64)
		c.localGet(tmpI0)
		c.op(opI64ExtendI32U)
		c.op(opElse)
		c.localGet(resLocal)
		c.op(opI64ReinterpretF64)
		c.u64Const(sharedFloat64TagAddend << 32)
		c.op(opI64Sub)
		c.u64Const(sharedJSNaN)
		c.localGet(resLocal)
		c.localGet(resLocal)
		c.op(opF64Eq, opSelect)
		c.end()
	case ir.KindBool:
		c.localGet(resLocal)
		c.op(opI64ExtendI32U)
		c.u64Const(sharedJSFalse)
		c.op(opI64Or)
	default:
		c.u64Const(sharedJSUndefined)
	}
}

// ─────────────────────────────────────────────────────────────────────────
// Shared-Memory Wasm Binary Writer
// ─────────────────────────────────────────────────────────────────────────

type sharedExport struct {
	name         string
	localFuncIdx uint32
}

type sharedModuleWriter struct {
	types        []FuncSig
	needPollInt  bool
	needTable    bool // "qjs"."__indirect_function_table" (SharedFuncSpec.Fallback)
	libmImports  []Import
	funcs        []moduleFunc
	guardExports []sharedExport
}

func (w *sharedModuleWriter) typeIndex(sig FuncSig) uint32 {
	for i, t := range w.types {
		if slices.Equal(t.Params, sig.Params) && slices.Equal(t.Results, sig.Results) {
			return uint32(i)
		}
	}

	w.types = append(w.types, sig)

	return uint32(len(w.types) - 1)
}

func (w *sharedModuleWriter) bytes(
	index func(funcRef) uint32,
	nFuncImports, setIntFlagLocalIdx uint32,
) []byte {
	var pollIntType uint32
	if w.needPollInt {
		pollIntType = w.typeIndex(sigPollInt)
	}

	libmTypes := make([]uint32, len(w.libmImports))
	for i, im := range w.libmImports {
		libmTypes[i] = w.typeIndex(im.Sig)
	}

	funcTypes := make([]uint32, len(w.funcs))
	for i, f := range w.funcs {
		funcTypes[i] = w.typeIndex(f.sig)
	}

	out := wasmenc.AppendHeader(nil)
	out = wasmenc.AppendSection(out, secType, encodeTypeSection(w.types))
	out = wasmenc.AppendSection(out, secImport, w.importSection(pollIntType, libmTypes))
	out = wasmenc.AppendSection(out, secFunction, wasmenc.AppendFuncTypeIndices(nil, funcTypes))
	out = wasmenc.AppendSection(out, secGlobal, w.globalSection())
	out = wasmenc.AppendSection(out, secExport, w.exportSection(nFuncImports, setIntFlagLocalIdx))

	return wasmenc.AppendSection(out, secCode, encodeCodeSection(w.funcs, index))
}

func (w *sharedModuleWriter) importSection(pollIntType uint32, libmTypes []uint32) []byte {
	total := 1 + len(w.libmImports)
	if w.needPollInt {
		total++
	}

	if w.needTable {
		total++
	}

	sec := wasmenc.AppendULEB(nil, uint64(total))

	// Import 0 (memory 0): "qjs"."memory" {min: 1} (unbounded max to match qjs.wasm).
	sec = wasmenc.AppendName(sec, SharedQJSModule)
	sec = wasmenc.AppendName(sec, SharedMemoryName)
	sec = append(sec, externMemory, 0x00)
	sec = wasmenc.AppendULEB(sec, 1)

	if w.needTable {
		// Table 0: funcref, min 0, no max (qjs.wasm's function table).
		sec = wasmenc.AppendName(sec, SharedQJSModule)
		sec = wasmenc.AppendName(sec, SharedTableName)
		sec = append(sec, wasmenc.ExternTable, wasmenc.TypeFuncRef, 0x00, 0x00)
	}

	if w.needPollInt {
		sec = wasmenc.AppendName(sec, SharedQJSModule)
		sec = wasmenc.AppendName(sec, "qjs_rt_poll_interrupt")
		sec = append(sec, externFunc)
		sec = wasmenc.AppendULEB(sec, uint64(pollIntType))
	}

	for i, im := range w.libmImports {
		sec = wasmenc.AppendName(sec, SharedLibmModule)
		sec = wasmenc.AppendName(sec, im.Name)
		sec = append(sec, externFunc)
		sec = wasmenc.AppendULEB(sec, uint64(libmTypes[i]))
	}

	return sec
}

func (w *sharedModuleWriter) globalSection() []byte {
	sec := wasmenc.AppendULEB(nil, 6)
	// 0: $bail (mut i32 = 0)
	// 1: $int_flag (mut i32 = 0)
	// 2: $rec_depth (mut i32 = 0)
	for range 3 {
		sec = append(sec, tI32, 0x01, opI32Const, 0, opEnd)
	}

	// 3: $native_calls (mut i64 = 0)
	// 4: $guard_declines (mut i64 = 0)
	// 5: $deopt_bailouts (mut i64 = 0)
	for range 3 {
		sec = append(sec, tI64, 0x01, opI64Const, 0, opEnd)
	}

	return sec
}

func (w *sharedModuleWriter) exportSection(nFuncImports, setIntFlagLocalIdx uint32) []byte {
	sec := wasmenc.AppendULEB(nil, uint64(4+len(w.guardExports)))

	exportGlobal := func(name string, idx uint32) {
		sec = wasmenc.AppendName(sec, name)
		sec = append(sec, externGlobal)
		sec = wasmenc.AppendULEB(sec, uint64(idx))
	}

	exportGlobal(SharedExportNativeCalls, sharedGlobalNativeCalls)
	exportGlobal(SharedExportGuardDeclines, sharedGlobalGuardDeclines)
	exportGlobal(SharedExportDeoptBailouts, sharedGlobalDeoptBailouts)

	sec = wasmenc.AppendName(sec, SharedExportSetIntFlag)
	sec = append(sec, externFunc)
	sec = wasmenc.AppendULEB(sec, uint64(nFuncImports+setIntFlagLocalIdx))

	for _, ex := range w.guardExports {
		sec = wasmenc.AppendName(sec, ex.name)
		sec = append(sec, externFunc)
		sec = wasmenc.AppendULEB(sec, uint64(nFuncImports+ex.localFuncIdx))
	}

	return sec
}
