package baseline

import (
	"errors"
	"fmt"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
)

// SpecFieldFeedback describes monomorphic runtime IC feedback for one
// OpGetField, OpGetField2, OpPutField, or OpGetVar site.
type SpecFieldFeedback struct {
	ShapeID    uint32 // receiver shape_id (or global_var_obj shape_id for GetVar)
	SlotOffset uint32 // byte offset into holder->prop
	ProtoEpoch uint32 // rt->proto_epoch (proto GetField) or global_obj shape_id (GetVar)
	HolderPtr  uint32 // 0 = own / global_obj, 1 = global_var_obj, >1 = prototype JSObject*
	ValHint    uint8  // own GetField observed tag bitmask (ValHint*)
	// EpochCell is the address of the epoch cell of a prototype GetField
	// (HolderPtr > 1), or 0 to compare with ProtoEpoch (see epoch_cell.go).
	EpochCell uint32
}

// SpecInlineKind distinguishes how a guarded inline call site validates its target.
type SpecInlineKind uint8

const (
	// InlineProtoMethod guards obj->shape->shape_id == ShapeID,
	// rt->proto_epoch == ProtoEpoch, and *(HolderPtr->prop + SlotOffset) == ExpectedFunc.
	InlineProtoMethod SpecInlineKind = iota + 1
	// InlineOwnMethod guards obj->shape->shape_id == ShapeID,
	// *(obj->prop + SlotOffset) == ExpectedFunc, and rt->proto_epoch == ProtoEpoch.
	InlineOwnMethod
	// InlineGlobalFunc guards global_var_obj/global_obj shape_id(s),
	// *(target->prop + SlotOffset) == ExpectedFunc, and rt->proto_epoch == ProtoEpoch.
	InlineGlobalFunc
	// InlineDirectFunc guards rt->proto_epoch == ProtoEpoch and
	// funcSlot == ExpectedFunc directly without deferring the lookup instruction.
	InlineDirectFunc
)

// SpecInlineTarget describes a monomorphic small callee observed at an
// OpGetField2+OpCallMethod or OpGetVar+OpCall site.
type SpecInlineTarget struct {
	Kind           SpecInlineKind
	CallInstIdx    int           // CFG inst index of OpCall* / OpTailCall*
	LookupInstIdx  int           // CFG inst index of OpGetField2 or OpGetVar
	ShapeID        uint32        // expected receiver shape_id (or global_var_obj shape_id)
	SlotOffset     uint32        // byte offset into holder/obj/global->prop
	ProtoEpoch     uint32        // expected rt->proto_epoch
	HolderPtr      uint32        // prototype JSObject* (InlineProtoMethod) or 0/1 (InlineGlobalFunc)
	GlobalObjShape uint32        // expected global_obj shape_id (InlineGlobalFunc when HolderPtr == 0)
	ExpectedFunc   uint64        // expected NaN-boxed JSValue of the callee function object
	CalleeBC       uint32        // live JSFunctionBytecode* (marked aot_inlined = 1 by C)
	Callee         *qjsbc.Func   // decoded callee bytecode
	CalleeFeedback *SpecFeedback // callee's own monomorphic IC feedback (optional)
	EpochCell      uint32        // epoch cell address, or 0 to compare with ProtoEpoch
}

// SpecIntrinsicKind identifies a verified realm-standard C builtin function.
type SpecIntrinsicKind uint8

const (
	IntrinsicNone SpecIntrinsicKind = iota
	IntrinsicMathSqrt
	IntrinsicMathAbs
	IntrinsicMathFloor
	IntrinsicMathCeil
	IntrinsicMathTrunc
	IntrinsicMathMin
	IntrinsicMathMax
	IntrinsicMathImul
	IntrinsicArrayPush
	IntrinsicArrayPop
	IntrinsicFuncCall
	IntrinsicStringCharCodeAt
	// IntrinsicCFuncFF is any C function of cproto JS_CFUNC_f_f (Math.sin,
	// Math.exp, Math.log, Math.round, ...), called directly through
	// __indirect_function_table with an already numeric argument.
	IntrinsicCFuncFF
	// IntrinsicCFuncFFF is any C function of cproto JS_CFUNC_f_f_f
	// (Math.pow, Math.atan2), called directly like IntrinsicCFuncFF.
	IntrinsicCFuncFFF
)

// C function prototypes (JSCFunctionEnum in quickjs.h) whose calls lower to
// IntrinsicCFuncFF / IntrinsicCFuncFFF.
const (
	CProtoFF  uint8 = 6 // JS_CFUNC_f_f
	CProtoFFF uint8 = 7 // JS_CFUNC_f_f_f
)

// CFuncSigProto returns the cproto byte of an 8-byte
// u.cfunc.{c_function, length, cproto, magic} signature.
func CFuncSigProto(sig uint64) uint8 { return uint8(sig >> 40) }

// CFuncSigFunc returns the c_function table index of a u.cfunc signature.
func CFuncSigFunc(sig uint64) uint32 { return uint32(sig) }

// SpecIntrinsicTarget describes a verified canonical C builtin observed at an
// OpGetField2+OpCallMethod / OpTailCallMethod or OpGetVar+OpCall site.
type SpecIntrinsicTarget struct {
	Kind           SpecIntrinsicKind
	CallInstIdx    int            // CFG inst index of OpCall* / OpTailCall*
	LookupInstIdx  int            // CFG inst index of OpGetField2 / OpGetVar, or -1 if non-deferrable
	LookupKind     SpecInlineKind // InlineProtoMethod, InlineOwnMethod, or InlineGlobalFunc
	ShapeID        uint32         // expected receiver shape_id (or global_var_obj shape_id)
	SlotOffset     uint32         // byte offset into holder/obj/global->prop
	ProtoEpoch     uint32         // expected rt->proto_epoch
	HolderPtr      uint32         // prototype JSObject* (InlineProtoMethod) or 0/1 (InlineGlobalFunc)
	GlobalObjShape uint32         // expected global_obj shape_id (InlineGlobalFunc when HolderPtr == 0)
	ExpectedFunc   uint64         // expected NaN-boxed JSValue of canonical C builtin
	ExpectedCFunc  uint64         // 8-byte u.cfunc.{c_function, length, cproto, magic} signature
	EpochCell      uint32         // epoch cell address, or 0 to compare with ProtoEpoch
}

// SpecGlobalConst describes an OpGetVar / OpGetVarUndef site whose global
// variable Tier 1.5 code treats as a constant.
type SpecGlobalConst struct {
	// Value is the NaN-boxed value the site reads. It is never refcounted.
	Value uint64
	// CellAddr is the address of the valid word of the variable's guard cell
	// in JSRuntime.aot_gconst: the site uses Value while it is non-zero and
	// runs its global variable IC otherwise. 0 means the variable can never
	// change (an initialized global lexical const) and needs no guard.
	CellAddr uint32
}

// SpecFeedback supplies live runtime IC observations for speculative Tier 1.5
// compilation of one hot function.
type SpecFeedback struct {
	Fields          map[int]SpecFieldFeedback      // icIndex -> monomorphic field/global/instanceof feedback
	GlobalConsts    map[int]SpecGlobalConst        // icIndex -> global variable read as a constant
	Inlines         map[int][]SpecInlineTarget     // CallInstIdx -> 1..4 guarded inline target arms
	Intrinsics      map[int]SpecIntrinsicTarget    // CallInstIdx -> verified C builtin intrinsic target
	Ctors           map[int]SpecCtorTarget         // OpCallConstructor instIdx -> guarded constructor target
	DirectCalls     map[int]SpecDirectCallTarget   // CallInstIdx -> mono AOT callee for intra-batch direct call
	PolyDirectCalls map[int][]SpecDirectCallTarget // CallInstIdx -> 2..4 AOT callees for poly direct call
	ProtoEpoch      uint32                         // live rt->proto_epoch when feedback was sampled
	MaxDepth        int                            // max nested inline depth (<=0 selects defaultMaxInlineDepth)

	// LengthFields maps the icIndex of an OpGetLength whose IC saw one
	// receiver shape with an own `length` data property (not an array or
	// string) to that shape and slot. Only inlined bodies use it.
	LengthFields map[int]SpecFieldFeedback

	// PolyFields maps the icIndex of an OpGetField or OpGetField2 whose IC
	// saw 2..4 receiver shapes, each holding the property as an own data
	// property, to those shapes and slots. Only inlined bodies use it.
	PolyFields map[int][]SpecFieldFeedback
}

// FuncSite describes one IC site inside a decoded function.
type FuncSite struct {
	ICIndex     int
	InstIdx     int
	Kind        rtabi.SiteKind
	CallInstIdx int   // paired OpCallMethod/OpCall inst index, or -1
	CallArgc    int   // argc of paired call
	ChainICs    []int // for static method chains (OpGetVar -> OpGetField* -> OpGetField2)
}

// specFuncName names the functions of speculative batches in
// CompiledFunc.
const specFuncName = "<spec>"

// FuncSiteMap summarizes a function's IC sites and call pairings so the
// runtime speculative controller can inspect live b->aot_ic without duplicating
// CFG analysis.
type FuncSiteMap struct {
	ICCount int
	Sites   []FuncSite
}

// InspectFuncSites builds the CFG for fn and returns its IC site map.
func InspectFuncSites(fn *qjsbc.Func) (*FuncSiteMap, error) {
	if reason, _ := unsupportedReason(fn); reason != "" {
		return nil, errors.New(reason)
	}

	cfg, err := buildCFG(fn)
	if err != nil {
		return nil, err
	}

	m := &FuncSiteMap{ICCount: cfg.icCount}

	for _, b := range cfg.blocks {
		for i := b.start; i < b.end; i++ {
			if site, ok := buildFuncSite(cfg, b, i); ok {
				m.Sites = append(m.Sites, site)
			}
		}
	}

	return m, nil
}

func buildFuncSite(cfg *funcCFG, b *cfgBlock, i int) (FuncSite, bool) {
	ci := &cfg.insts[i]
	if ci.icIndex < 0 {
		return FuncSite{}, false
	}

	kind, ok := siteKindForOp(ci.inst.Op)
	if !ok {
		return FuncSite{}, false
	}

	site := FuncSite{
		ICIndex:     ci.icIndex,
		InstIdx:     i,
		Kind:        kind,
		CallInstIdx: -1,
	}

	switch kind {
	case rtabi.SiteGetField:
		if callIdx, argc, ok := findPairedFieldCall(cfg, b, i); ok {
			if chain := traceGlobalChainBackward(cfg, b, i-1, ci.depth-1, ci.icIndex); len(chain) >= 2 {
				site.CallInstIdx = callIdx
				site.CallArgc = argc
				site.ChainICs = chain
			}
		}
	case rtabi.SiteGetField2:
		if callIdx, argc, ok := findPairedMethodCall(cfg, b, i); ok {
			site.CallInstIdx = callIdx
			site.CallArgc = argc
			site.ChainICs = traceGlobalReceiverChain(cfg, b, i)
		}
	case rtabi.SiteGetVar:
		if callIdx, argc, ok := findPairedGlobalCall(cfg, b, i); ok {
			site.CallInstIdx = callIdx
			site.CallArgc = argc
		}
	case rtabi.SiteCall:
		site.CallInstIdx = i
		site.CallArgc = int(ci.inst.A)
	}

	return site, true
}

func siteKindForOp(op qjsbc.Op) (rtabi.SiteKind, bool) {
	switch op {
	case qjsbc.OpGetField:
		return rtabi.SiteGetField, true
	case qjsbc.OpGetField2:
		return rtabi.SiteGetField2, true
	case qjsbc.OpPutField:
		return rtabi.SitePutField, true
	case qjsbc.OpGetVar, qjsbc.OpGetVarUndef:
		return rtabi.SiteGetVar, true
	case qjsbc.OpPutVar:
		return rtabi.SitePutVar, true
	case qjsbc.OpInstanceof:
		return rtabi.SiteInstanceof, true
	case qjsbc.OpGetLength:
		return rtabi.SiteGetLength, true
	case qjsbc.OpCall, qjsbc.OpTailCall:
		return rtabi.SiteCall, true
	default:
		return 0, false
	}
}

func findPairedMethodCall(cfg *funcCFG, b *cfgBlock, gf2Idx int) (int, int, bool) {
	gf2 := &cfg.insts[gf2Idx]
	objSlot := gf2.depth - 1

	for k := gf2Idx + 1; k < b.end; k++ {
		ck := &cfg.insts[k]
		if ck.inst.Op == qjsbc.OpCallMethod || ck.inst.Op == qjsbc.OpTailCallMethod {
			argc := int(ck.inst.A)
			if ck.depth-argc-2 == objSlot {
				return k, argc, true
			}
		}

		if isUnsafeBorrowBarrier(ck.inst.Op) {
			return -1, 0, false
		}

		pop, _, err := opStackDelta(ck.inst, ck.depth, ck.catches)
		if err != nil || ck.depth-pop <= objSlot+1 {
			return -1, 0, false
		}
	}

	return -1, 0, false
}

func findPairedGlobalCall(cfg *funcCFG, b *cfgBlock, gvIdx int) (int, int, bool) {
	return findPairedCallForSlot(cfg, b, gvIdx, cfg.insts[gvIdx].depth)
}

func findPairedFieldCall(cfg *funcCFG, b *cfgBlock, gfIdx int) (int, int, bool) {
	return findPairedCallForSlot(cfg, b, gfIdx, cfg.insts[gfIdx].depth-1)
}

func findPairedCallForSlot(cfg *funcCFG, b *cfgBlock, lookupIdx, fnSlot int) (int, int, bool) {
	if fnSlot < 0 {
		return -1, 0, false
	}

	for k := lookupIdx + 1; k < b.end; k++ {
		ck := &cfg.insts[k]
		if ck.inst.Op == qjsbc.OpCall || ck.inst.Op == qjsbc.OpTailCall {
			argc := int(ck.inst.A)
			if ck.depth-argc-1 == fnSlot {
				return k, argc, true
			}
		}

		if isUnsafeBorrowBarrier(ck.inst.Op) {
			return -1, 0, false
		}

		pop, _, err := opStackDelta(ck.inst, ck.depth, ck.catches)
		if err != nil || ck.depth-pop <= fnSlot {
			return -1, 0, false
		}
	}

	return -1, 0, false
}

// traceGlobalReceiverChain walks backward inside block b from an OpGetField2
// to recognize static method receivers rooted at a global variable, such as
// `Strength.stronger(...)` or `Flog.RayTracer.Vector.prototype.add(...)`.
// Returns the ordered IC indices [GetVar, GetField*, GetField2], or nil.
func traceGlobalReceiverChain(cfg *funcCFG, b *cfgBlock, gf2Idx int) []int {
	return traceGlobalChainBackward(cfg, b, gf2Idx-1, cfg.insts[gf2Idx].depth-1, cfg.insts[gf2Idx].icIndex)
}

// SpecOutput extends Output with metrics for one speculatively compiled Tier
// 1.5 function.
type SpecOutput struct {
	Output

	InlinedSites      int
	IntrinsicSites    int
	SpecUnboxedFields int
	SpecMonoSites     int
	ConstShapeSites   int
	ShapeChecksReused int
	InlinedCalleeBCs  []uint32
}

// CompileSpeculative compiles a single hot function fn into a standalone Tier
// 1.5 Wasm module exporting "f0", applying guarded small-method inlining,
// pure-prefix speculative numeric property unboxing, and monomorphic IC
// specialization driven by fb.
func CompileSpeculative(fn *qjsbc.Func, abi rtabi.ABI, opt Options, fb *SpecFeedback) (*SpecOutput, error) {
	if fn == nil {
		return nil, errors.New("baseline: nil function")
	}

	if err := abi.Validate(); err != nil {
		return nil, err //nolint:wrapcheck // rtabi errors already carry the "baseline:" prefix
	}

	if reason, pc := unsupportedReason(fn); reason != "" {
		return nil, fmt.Errorf("baseline: unsupported function at pc %d: %s", pc, reason)
	}

	cfg, err := buildCFG(fn)
	if err != nil {
		return nil, err
	}

	if err := VerifyRefcount(cfg); err != nil {
		return nil, err
	}

	// Tier 1.5 functions never emit the Tier 1 speculation countdown.
	opt.EnableSpeculate = false

	mod := &wasmModule{}

	wf, metrics, err := compileFuncSpec(mod, cfg, &abi, opt, "f0", fb)
	if err != nil {
		return nil, err
	}

	mod.Funcs = append(mod.Funcs, wf)
	wasmBytes, imports, names := mod.Encode()

	out := &SpecOutput{
		InlinedSites:      metrics.inlinedSites,
		IntrinsicSites:    metrics.intrinsicSites,
		SpecUnboxedFields: metrics.specUnboxedFields,
		SpecMonoSites:     metrics.specMonoSites,
		ConstShapeSites:   metrics.constShapeSites,
		ShapeChecksReused: metrics.shapeChecksReused,
		InlinedCalleeBCs:  metrics.inlinedBCs,
	}
	out.Wasm = wasmBytes
	out.Funcs = []CompiledFunc{{
		PreorderIndex: 0,
		ExportName:    "f0",
		Name:          specFuncName,
		ICCount:       uint32(cfg.icCount),
		Reducible:     cfg.reducible,
	}}
	out.Imports = imports
	out.FuncNames = names
	out.NeedMemory = mod.NeedMemory
	out.NeedStackPointer = mod.NeedSP
	out.NeedTable = mod.NeedTable

	return out, nil
}

type specCompileMetrics struct {
	inlinedSites      int
	intrinsicSites    int
	specUnboxedFields int
	specMonoSites     int
	constShapeSites   int
	shapeChecksReused int
	globalConstSites  int
	directBatchCalls  int
	inlinedBCs        []uint32
}

// analyzePurePrefix computes pureBefore[i] == true iff no side-effecting
// instruction can execute on any control-flow path from block 0 to inst i.
// Speculative deoptimization via JS_UNINITIALIZED return is 100% sound at any
// instruction where pureBefore[i] is true (and len(catches) == 0).
func analyzePurePrefix(cfg *funcCFG) []bool {
	dirtyEntry := propagateDirtyBlocks(cfg)
	pureBefore := make([]bool, len(cfg.insts))

	for bIdx, b := range cfg.blocks {
		dirty := dirtyEntry[bIdx]

		for i := b.start; i < b.end; i++ {
			if !dirty && len(cfg.insts[i].catches) == 0 {
				pureBefore[i] = true
			}

			if instHasSideEffect(cfg.insts[i].inst.Op) {
				dirty = true
			}
		}
	}

	return pureBefore
}

func blockHasSideEffect(cfg *funcCFG, b *cfgBlock) bool {
	for i := b.start; i < b.end; i++ {
		if instHasSideEffect(cfg.insts[i].inst.Op) {
			return true
		}
	}

	return false
}

func propagateDirtyBlocks(cfg *funcCFG) []bool {
	nBlocks := len(cfg.blocks)
	dirtyEntry := make([]bool, nBlocks)
	dirtyExit := make([]bool, nBlocks)
	blockDirty := make([]bool, nBlocks)

	for bIdx, b := range cfg.blocks {
		blockDirty[bIdx] = blockHasSideEffect(cfg, b)
	}

	changed := true
	for changed {
		changed = false

		for bIdx, b := range cfg.blocks {
			if (dirtyEntry[bIdx] || blockDirty[bIdx]) && !dirtyExit[bIdx] {
				dirtyExit[bIdx] = true
				changed = true
			}

			if !dirtyExit[bIdx] {
				continue
			}

			for _, succ := range b.allSuccs {
				if !dirtyEntry[succ.id] {
					dirtyEntry[succ.id] = true
					changed = true
				}
			}
		}
	}

	return dirtyEntry
}

// instHasSideEffect conservatively reports whether op can mutate JS heap/global
// state, invoke user code, or throw observable side effects that must not be
// re-executed on a whole-function JS_UNINITIALIZED deopt.
func instHasSideEffect(op qjsbc.Op) bool {
	switch op {
	case qjsbc.OpPushI32, qjsbc.OpPushConst, qjsbc.OpPushEmptyString,
		qjsbc.OpUndefined, qjsbc.OpNull, qjsbc.OpPushFalse, qjsbc.OpPushTrue,
		qjsbc.OpPushThis, qjsbc.OpPushBigintI32,
		qjsbc.OpDrop, qjsbc.OpNip, qjsbc.OpNip1, qjsbc.OpDup, qjsbc.OpDup1,
		qjsbc.OpDup2, qjsbc.OpDup3, qjsbc.OpInsert2, qjsbc.OpInsert3, qjsbc.OpInsert4,
		qjsbc.OpPerm3, qjsbc.OpPerm4, qjsbc.OpPerm5, qjsbc.OpSwap, qjsbc.OpSwap2,
		qjsbc.OpRot3l, qjsbc.OpRot3r, qjsbc.OpRot4l, qjsbc.OpRot5l,
		qjsbc.OpGetLoc, qjsbc.OpPutLoc, qjsbc.OpSetLoc,
		qjsbc.OpSetLocUninitialized, qjsbc.OpGetLocCheck,
		qjsbc.OpPutLocCheck, qjsbc.OpPutLocCheckInit,
		qjsbc.OpIncLoc, qjsbc.OpDecLoc, qjsbc.OpAddLoc,
		qjsbc.OpGetArg, qjsbc.OpPutArg, qjsbc.OpSetArg,
		qjsbc.OpGetVarRef, qjsbc.OpGetVarRefCheck,
		qjsbc.OpGetField, qjsbc.OpGetField2, qjsbc.OpGetLength,
		qjsbc.OpGetVar, qjsbc.OpGetVarUndef,
		qjsbc.OpGetArrayEl, qjsbc.OpGetArrayEl2,
		qjsbc.OpAdd, qjsbc.OpSub, qjsbc.OpMul, qjsbc.OpDiv, qjsbc.OpMod, qjsbc.OpPow,
		qjsbc.OpShl, qjsbc.OpSar, qjsbc.OpShr, qjsbc.OpAnd, qjsbc.OpXor, qjsbc.OpOr,
		qjsbc.OpNeg, qjsbc.OpPlus, qjsbc.OpNot, qjsbc.OpLnot,
		qjsbc.OpInc, qjsbc.OpDec, qjsbc.OpPostInc, qjsbc.OpPostDec,
		qjsbc.OpLt, qjsbc.OpLte, qjsbc.OpGt, qjsbc.OpGte,
		qjsbc.OpEq, qjsbc.OpNeq, qjsbc.OpStrictEq, qjsbc.OpStrictNeq,
		qjsbc.OpTypeof, qjsbc.OpTypeofIsUndefined, qjsbc.OpTypeofIsFunction,
		qjsbc.OpIsUndefined, qjsbc.OpIsNull, qjsbc.OpIsUndefinedOrNull,
		qjsbc.OpGoto, qjsbc.OpIfFalse, qjsbc.OpIfTrue,
		qjsbc.OpReturn, qjsbc.OpReturnUndef, qjsbc.OpNop:
		return false
	default:
		return true
	}
}

// computeSpecFieldTypes selects pure-prefix monomorphic own numeric OpGetField
// sites whose result can be speculatively unboxed directly into stackI32 or
// stackF64 with JS_UNINITIALIZED deopt on shape/tag guard failure.
func computeSpecFieldTypes(cfg *funcCFG, pureBefore []bool, fb *SpecFeedback) ([]valType, int) {
	if fb == nil || len(fb.Fields) == 0 {
		return nil, 0
	}

	out := make([]valType, len(cfg.insts))
	count := 0

	for i := range cfg.insts {
		ci := &cfg.insts[i]
		if ci.inst.Op != qjsbc.OpGetField || ci.icIndex < 0 || !pureBefore[i] {
			continue
		}

		// Don't speculate if the next instruction immediately drops the result.
		if i+1 < len(cfg.insts) && cfg.insts[i+1].inst.Op == qjsbc.OpDrop {
			continue
		}

		f, ok := fb.Fields[ci.icIndex]
		if !ok || f.HolderPtr != 0 || f.ShapeID == 0 || f.ShapeID == 0xFFFFFFFF {
			continue
		}

		switch f.ValHint {
		case rtabi.ValHintInt:
			out[i] = vtInt32
			count++
		case rtabi.ValHintFloat64, rtabi.ValHintInt | rtabi.ValHintFloat64:
			out[i] = vtNum
			count++
		}
	}

	if count == 0 {
		return nil, 0
	}

	return out, count
}

// emitSpecBudgetCheck emits the Tier 1 prologue countdown that triggers
// qjs_rt_speculate(ctx, fnBytecode) once b->aot_spec_budget reaches zero.
func (fc *funcCompiler) emitSpecBudgetCheck() {
	if !fc.opt.EnableSpeculate || fc.spec != nil || fc.cfg.icCount == 0 || !fc.abi.HasSpeculate() {
		return
	}

	fc.mod.NeedMemory = true
	fc.mod.UseRT(rtabi.Speculate)

	fc.c.LocalGet(fc.fnBytecode)
	fc.c.Mem(opI32Load, 2, fc.abi.OffFuncBCAOTSpecBudget)
	fc.c.LocalTee(fc.tmpI0)
	fc.c.If(tVoid)

	fc.c.LocalGet(fc.fnBytecode)
	fc.c.LocalGet(fc.tmpI0)
	fc.c.I32Const(1)
	fc.c.Op(opI32Sub)
	fc.c.LocalTee(fc.tmpI0)
	fc.c.Mem(opI32Store, 2, fc.abi.OffFuncBCAOTSpecBudget)

	fc.c.LocalGet(fc.tmpI0)
	fc.c.Op(opI32Eqz)
	fc.c.If(tVoid)
	fc.c.LocalGet(paramCtx)
	fc.c.LocalGet(fc.fnBytecode)
	fc.c.CallRT(rtabi.Speculate)
	fc.c.End()

	fc.c.End()
}

// emitDeoptJump clears unboxed slots below unwindDepth and branches to the
// function's shared $deopt epilogue (which reverts b->aot_slot to Tier 1,
// frees live owned values, and returns JS_UNINITIALIZED).
func (fc *funcCompiler) emitDeoptJump(unwindDepth int) {
	fc.emitClearUnboxedStackSlots(unwindDepth, fc.curInTypes)
	fc.c.I32Const(int32(unwindDepth))
	fc.c.LocalSet(fc.errDepth)
	fc.c.Br(fc.frameDepth(ctrlDeopt, -1))
}

// emitGetFieldSpecUnboxed lowers a pure-prefix speculatively unboxed numeric
// OpGetField directly into stackI32[d-1] (vtInt32) or stackF64[d-1] (vtNum),
// deoptimizing cleanly to Tier 1 on shape or tag mismatch.
func (fc *funcCompiler) emitGetFieldSpecUnboxed(ci *cfgInst, fb SpecFieldFeedback, wantT valType) {
	stackObjSlot := fc.stackSlot[ci.depth-1]
	borrowed := fc.hasBorrowedObj

	objReadSlot := stackObjSlot
	if borrowed {
		objReadSlot = fc.borrowedObj
	}

	fc.mod.NeedMemory = true

	// Guard: obj is JS_TAG_OBJECT && obj->shape->shape_id == fb.ShapeID.
	fc.c.LocalGet(objReadSlot)
	fc.c.U64Const(rtabi.ObjectTagThreshold)
	fc.c.Op(opI64LtU)
	fc.c.If(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.emitDeoptJump(ci.depth)
	fc.popFrame()
	fc.c.End()

	fc.c.LocalGet(objReadSlot)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalTee(fc.tmpPtr)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjShape)
	fc.c.Mem(opI32Load, 2, fc.abi.OffShapeID)
	fc.c.I32Const(int32(fb.ShapeID))
	fc.c.Op(opI32Ne)
	fc.c.If(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.emitDeoptJump(ci.depth)
	fc.popFrame()
	fc.c.End()

	// Load *(objPtr->prop + fb.SlotOffset) directly using constant offset.
	fc.c.LocalGet(fc.tmpPtr)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjProp)
	fc.c.Mem(opI64Load, 3, fb.SlotOffset+fc.abi.OffPropValue)
	fc.c.LocalSet(fc.tmpRes)

	if wantT == vtInt32 {
		// Guard: JS_TAG_INT (uint64(v) < 1<<32).
		fc.c.LocalGet(fc.tmpRes)
		fc.c.U64Const(1 << 32)
		fc.c.Op(opI64GeU)
		fc.c.If(tVoid)
		fc.pushFrame(ctrlIf, -1)
		fc.emitDeoptJump(ci.depth)
		fc.popFrame()
		fc.c.End()

		if !borrowed {
			fc.emitFreeKnownObj(stackObjSlot, fc.tmpPtr)
		}

		fc.c.LocalGet(fc.tmpRes)
		fc.c.Op(opI32WrapI64)
		fc.c.LocalSet(fc.stackI32[ci.depth-1])

		return
	}

	// wantT == vtNum: accept JS_TAG_INT or JS_TAG_FLOAT64, deopt otherwise.
	fc.c.LocalGet(fc.tmpRes)
	fc.c.U64Const(1 << 32)
	fc.c.Op(opI64LtU)
	fc.c.If(tF64)
	fc.pushFrame(ctrlIf, -1)
	fc.c.LocalGet(fc.tmpRes)
	fc.c.Op(opI32WrapI64)
	fc.c.Op(opF64ConvertI32S)
	fc.c.Else()
	fc.emitIsFloat64(fc.tmpRes)
	fc.c.If(tF64)
	fc.pushFrame(ctrlIf, -1)
	fc.c.LocalGet(fc.tmpRes)
	fc.c.U64Const(rtabi.Float64TagAddend << 32)
	fc.c.Op(opI64Add)
	fc.c.Op(opF64ReinterpretI64)
	fc.c.Else()
	fc.emitDeoptJump(ci.depth)
	fc.c.F64Const(0)
	fc.popFrame()
	fc.c.End()
	fc.popFrame()
	fc.c.End()
	fc.c.LocalSet(fc.stackF64[ci.depth-1])

	if !borrowed {
		fc.emitFreeKnownObj(stackObjSlot, fc.tmpPtr)
	}
}
