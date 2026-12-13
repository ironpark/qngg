package rtmod

import (
	"errors"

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
// variable MIR O2 code treats as a constant.
type SpecGlobalConst struct {
	// Value is the NaN-boxed value the site reads. It is never refcounted.
	Value uint64
	// CellAddr is the address of the valid word of the variable's guard cell
	// in JSRuntime.aot_gconst: the site uses Value while it is non-zero and
	// runs its global variable IC otherwise. 0 means the variable can never
	// change (an initialized global lexical const) and needs no guard.
	CellAddr uint32
}

// SpecFeedback supplies live runtime IC observations for speculative MIR O2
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
	PC          int   // bytecode offset of the instruction
}

// FuncSiteMap summarizes a function's IC sites and call pairings so the
// runtime speculative controller can inspect live b->aot_ic without duplicating
// CFG analysis.
type FuncSiteMap struct {
	ICCount int
	Sites   []FuncSite
}

// InspectFuncSites builds the CFG for fn and returns its IC site map.
func InspectFuncSites(fn *qjsbc.Func) (*FuncSiteMap, error) {
	if reason, _ := UnsupportedReason(fn); reason != "" {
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
		PC:          ci.inst.PC,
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

		if isCallPairingBarrier(ck.inst.Op) {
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

		if isCallPairingBarrier(ck.inst.Op) {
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

func isWriteToLocal(in qjsbc.Inst, idx int) bool {
	if int(in.A) != idx {
		return false
	}

	switch in.Op {
	case qjsbc.OpPutLoc, qjsbc.OpSetLoc, qjsbc.OpPutLocCheck, qjsbc.OpPutLocCheckInit,
		qjsbc.OpIncLoc, qjsbc.OpDecLoc, qjsbc.OpAddLoc, qjsbc.OpSetLocUninitialized:
		return true
	default:
		return false
	}
}

func isCallPairingBarrier(op qjsbc.Op) bool {
	switch op {
	case qjsbc.OpCatch, qjsbc.OpNipCatch, qjsbc.OpForOfStart, qjsbc.OpForOfNext,
		qjsbc.OpIteratorClose, qjsbc.OpIteratorNext, qjsbc.OpIteratorCall,
		qjsbc.OpCopyDataProperties, qjsbc.OpGoto, qjsbc.OpIfFalse, qjsbc.OpIfTrue:
		return true
	default:
		return isTerminatorOp(op)
	}
}
