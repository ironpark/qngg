package rtmod

import (
	"slices"

	"github.com/ironpark/qngg/aot/internal/rtabi"
)

// IsMath reports whether k is one of the pure numeric Math.* intrinsics
// (including direct f_f / f_f_f C function calls such as Math.pow).
func (k SpecIntrinsicKind) IsMath() bool {
	return k.isMathUnary() || k.isMathBinary() || k.isCFuncF64()
}

// isCFuncF64 reports whether k calls a JS_CFUNC_f_f / JS_CFUNC_f_f_f C
// function directly through __indirect_function_table.
func (k SpecIntrinsicKind) isCFuncF64() bool {
	return k == IntrinsicCFuncFF || k == IntrinsicCFuncFFF
}

// cfuncF64Arity returns the number of float64 arguments of a direct C call.
func (k SpecIntrinsicKind) cfuncF64Arity() int {
	if k == IntrinsicCFuncFFF {
		return 2
	}

	return 1
}

func (k SpecIntrinsicKind) isMathUnary() bool {
	switch k {
	case IntrinsicMathSqrt, IntrinsicMathAbs, IntrinsicMathFloor,
		IntrinsicMathCeil, IntrinsicMathTrunc:
		return true
	default:
		return false
	}
}

func (k SpecIntrinsicKind) isMathBinary() bool {
	return k == IntrinsicMathMin || k == IntrinsicMathMax || k == IntrinsicMathImul
}

func (k SpecIntrinsicKind) isArrayMut() bool {
	return k == IntrinsicArrayPush || k == IntrinsicArrayPop
}

func (k SpecIntrinsicKind) validArity(argc int) bool {
	switch {
	case k.isMathUnary(), k == IntrinsicArrayPush, k == IntrinsicStringCharCodeAt:
		return argc == 1
	case k.isMathBinary():
		return argc == 2
	case k == IntrinsicArrayPop:
		return argc == 0
	case k == IntrinsicFuncCall:
		return argc >= 0
	case k.isCFuncF64():
		// js_call_c_function pads missing arguments with undefined (NaN);
		// only exact-arity calls take the direct path.
		return argc == k.cfuncF64Arity()
	default:
		return false
	}
}

type preparedIntrinsic struct {
	target      SpecIntrinsicTarget
	deferLookup bool
}

func (p *preparedIntrinsic) isSupportedByABI(abi *rtabi.ABI) bool {
	switch {
	case p.target.Kind.isCFuncF64():
		// call_indirect's (f64[, f64]) -> f64 type must match the guarded cproto.
		want := CProtoFF
		if p.target.Kind == IntrinsicCFuncFFF {
			want = CProtoFFF
		}

		return abi.HasIntrinsicGuards() &&
			CFuncSigProto(p.target.ExpectedCFunc) == want &&
			CFuncSigFunc(p.target.ExpectedCFunc) != 0
	case p.target.Kind.IsMath():
		return abi.HasIntrinsicGuards()
	case p.target.Kind.isArrayMut():
		return abi.HasFastArrayIntrinsic()
	case p.target.Kind == IntrinsicFuncCall:
		return abi.HasIntrinsicGuards() && abi.HasDirectCall()
	case p.target.Kind == IntrinsicStringCharCodeAt:
		return abi.HasStringCharCodeAtIntrinsic()
	default:
		return false
	}
}

// prepareSpecIntrinsics validates SpecIntrinsicTarget entries in fb against
// cfg and abi, recording deferrable lookup indices into *skipLookup.
func prepareSpecIntrinsics(
	cfg *funcCFG,
	fb *SpecFeedback,
	abi *rtabi.ABI,
	inlines map[int]*preparedInline,
	skipLookup *map[int]bool,
) map[int]*preparedIntrinsic {
	if fb == nil || len(fb.Intrinsics) == 0 || !abi.HasIntrinsicGuards() {
		return nil
	}

	callIdxs := make([]int, 0, len(fb.Intrinsics))
	for callIdx := range fb.Intrinsics {
		callIdxs = append(callIdxs, callIdx)
	}

	slices.Sort(callIdxs)

	out := make(map[int]*preparedIntrinsic)

	for _, callIdx := range callIdxs {
		if inlines[callIdx] != nil || callIdx < 0 || callIdx >= len(cfg.insts) {
			continue
		}

		t := fb.Intrinsics[callIdx]
		if t.Kind == IntrinsicNone || t.ExpectedFunc < rtabi.ObjectTagThreshold || t.ExpectedCFunc == 0 {
			continue
		}

		callCI := &cfg.insts[callIdx]
		if !isInlineableCallSiteOp(callCI.inst.Op, t.LookupKind) || !t.Kind.validArity(int(callCI.inst.A)) {
			continue
		}

		prep := &preparedIntrinsic{target: t}
		if !prep.isSupportedByABI(abi) {
			continue
		}

		if canDeferIntrinsicLookup(cfg, &t, callIdx) {
			prep.deferLookup = true

			if *skipLookup == nil {
				*skipLookup = make(map[int]bool)
			}

			(*skipLookup)[t.LookupInstIdx] = true
		}

		out[callIdx] = prep
	}

	if len(out) == 0 {
		return nil
	}

	return out
}

func canDeferIntrinsicLookup(cfg *funcCFG, t *SpecIntrinsicTarget, callIdx int) bool {
	if t.LookupInstIdx < 0 || t.LookupInstIdx >= callIdx || t.ShapeID == 0 {
		return false
	}

	if t.LookupKind == InlineProtoMethod && t.HolderPtr == 0 {
		return false
	}

	return sameBlockPureBetween(cfg, t.LookupInstIdx, callIdx)
}

// emitGuardedIntrinsicCall lowers a verified C builtin call site (Math.*,
// Array.prototype.{push,pop}, Function.prototype.call) at depth 0 with clean
func prepareInlineIntrinsics(prep *preparedInline, fb *SpecFeedback, abi *rtabi.ABI) {
	if fb == nil || len(fb.Intrinsics) == 0 {
		return
	}

	cfg := prep.cfg

	callIdxs := make([]int, 0, len(fb.Intrinsics))
	for callIdx := range fb.Intrinsics {
		callIdxs = append(callIdxs, callIdx)
	}

	slices.Sort(callIdxs)

	for _, callIdx := range callIdxs {
		if prep.nestedInlines[callIdx] != nil || callIdx < 0 || callIdx >= len(cfg.insts) {
			continue
		}

		t := fb.Intrinsics[callIdx]
		if (!t.Kind.IsMath() && !t.Kind.isArrayMut()) ||
			t.ExpectedFunc < rtabi.ObjectTagThreshold || t.ExpectedCFunc == 0 {
			continue
		}

		callCI := &cfg.insts[callIdx]
		if !isInlineableCallSiteOp(callCI.inst.Op, t.LookupKind) || !t.Kind.validArity(int(callCI.inst.A)) {
			continue
		}

		pIntr := &preparedIntrinsic{target: t}
		if abi != nil && !pIntr.isSupportedByABI(abi) {
			continue
		}

		if canDeferIntrinsicLookup(cfg, &t, callIdx) {
			pIntr.deferLookup = true
			prep.nestedSkipLkup[t.LookupInstIdx] = true
		}

		prep.intrinsics[callIdx] = pIntr
		if t.Kind.isArrayMut() {
			prep.hasArrayMutIntr = true
		}
	}
}

// emitInlineIntrinsic lowers a verified Math.* or Array.{push,pop} builtin call
// inside an inlined callee, branching to $inline_abort before any mutation on
