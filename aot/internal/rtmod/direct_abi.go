package rtmod

import (
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmmod"
)

const (
	// maxFastABIArgs is the maximum formal parameter count eligible for the
	// lightweight direct Wasm call ABI (arguments passed directly as Wasm i64
	// parameters instead of spilling through linear-memory arg_buf).
	maxFastABIArgs = 8
)

// fastABISpec describes the lightweight direct-ABI Wasm entrypoint metadata
// for one eligible function inside a compiled module.
type fastABISpec struct {
	eligible    bool
	argCount    int
	usesIC      bool                   // cfg.icCount > 0
	isLeaf      bool                   // contains no JS call / ctor / apply / iterator-call ops
	extraIdx    uint32                 // index in wasmmod.Module.ExtraHelpers for fn_fast
	bcPtr       uint32                 // live JSFunctionBytecode* (non-zero in MIR O2 batch, 0 in Tier 1)
	paramCount  uint32                 // total Wasm parameter count of fn_fast
	argParamIdx [maxFastABIArgs]uint32 // Wasm local index of formal parameter i
	icInParam5  bool                   // true iff param 5 is icData (argCount >= 3 && usesIC)
}

// lazyFrameHelperCache tracks the single shared $lazy_frame_enter extra helper
// emitted per wasmmod.Module on demand.
type lazyFrameHelperCache struct {
	created  bool
	extraIdx uint32
}

// analyzeFastABI checks whether cfg can be compiled with a lightweight direct
// Wasm call ABI entrypoint alongside its standard JSAOTFunc export.
func analyzeFastABI(cfg *funcCFG, abi *rtabi.ABI, bcPtr uint32) fastABISpec {
	if cfg == nil || cfg.fn == nil || abi == nil || !abi.HasDirectCall() {
		return fastABISpec{}
	}

	fn := cfg.fn
	if fn.Kind != qjsbc.FuncNormal || fn.VarRefCount != 0 {
		return fastABISpec{}
	}

	if fn.ArgCount < 0 || fn.ArgCount > maxFastABIArgs {
		return fastABISpec{}
	}

	isLeaf := true

	for i := range cfg.insts {
		ci := &cfg.insts[i]
		if ci.depth < 0 {
			continue
		}

		op := ci.inst.Op
		if isFastABIDisallowedOp(op, ci.inst.A) {
			return fastABISpec{}
		}

		if isFastABICallOp(op) {
			isLeaf = false
		}
	}

	spec := fastABISpec{
		eligible: true,
		argCount: fn.ArgCount,
		usesIC:   cfg.icCount > 0,
		isLeaf:   isLeaf,
		bcPtr:    bcPtr,
	}

	spec.initParamLayout()

	return spec
}

func isFastABIDisallowedOp(op qjsbc.Op, argA int32) bool {
	switch op {
	case qjsbc.OpRest,
		qjsbc.OpInitCtor,
		qjsbc.OpCheckCtor,
		qjsbc.OpMakeArgRef,
		qjsbc.OpMakeLocRef,
		qjsbc.OpMakeVarRef,
		qjsbc.OpFclosure,
		qjsbc.OpDefineClass,
		qjsbc.OpDefineClassComputed:
		return true
	case qjsbc.OpSpecialObject:
		// SpecialObjectThisFunc reads paramFuncObj directly; all other kinds
		// (arguments, new.target, home_object, etc.) inspect argc/argv or sf.
		return argA != rtabi.SpecialObjectThisFunc
	default:
		return false
	}
}

func isFastABICallOp(op qjsbc.Op) bool {
	switch op {
	case qjsbc.OpCall, qjsbc.OpTailCall,
		qjsbc.OpCallMethod, qjsbc.OpTailCallMethod,
		qjsbc.OpCallConstructor, qjsbc.OpApply, qjsbc.OpIteratorCall:
		return true
	default:
		return false
	}
}

// With three or more arguments and an IC, parameter 5 holds icData.
func (s *fastABISpec) initParamLayout() {
	if s.argCount >= 3 && s.usesIC {
		s.icInParam5 = true
		s.argParamIdx[0] = 3
		s.argParamIdx[1] = 4

		for i := 2; i < s.argCount; i++ {
			s.argParamIdx[i] = uint32(4 + i) // arg2 -> 6, arg3 -> 7, ...
		}

		s.paramCount = uint32(4 + s.argCount) // 3 fixed + 1 icData + argCount

		return
	}

	for i := range s.argCount {
		s.argParamIdx[i] = uint32(3 + i)
	}

	s.paramCount = uint32(3 + s.argCount)
}

func (s *fastABISpec) wasmSig() rtabi.FuncSig {
	params := make([]rtabi.ValType, 0, s.paramCount)
	params = append(params, rtabi.I32, rtabi.I64, rtabi.I64) // ctx, funcObj, thisVal

	if s.icInParam5 {
		params = append(params, rtabi.I64, rtabi.I64, rtabi.I32) // arg0, arg1, icData
		for i := 2; i < s.argCount; i++ {
			params = append(params, rtabi.I64)
		}
	} else {
		for range s.argCount {
			params = append(params, rtabi.I64)
		}
	}

	return rtabi.FuncSig{Params: params, Results: []rtabi.ValType{rtabi.I64}}
}

func (bc *BatchCalls) getOrCreateLazyFrameHelper() uint32 {
	helper := func() wasmmod.Func {
		wf := wasmmod.BuildLazyFrameEnter(bc.mod, bc.abi)
		wf.Debug = "$lazy_frame_enter"

		return wf
	}

	cache := &bc.batchCtx.lazyFrameHelper
	if !cache.created {
		cache.extraIdx = bc.mod.AddExtraHelper(helper())
		cache.created = true
	}

	return cache.extraIdx
}
