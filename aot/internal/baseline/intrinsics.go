package baseline

import (
	"math"
	"slices"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmmod"
)

// jsPropWritableShift is the bit offset of JS_PROP_WRITABLE (bit 1 of the
// 6-bit flags field at bits 26..31) inside JSShapeProperty word 0.
const jsPropWritableMask int32 = 2 << 26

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
// fallback to the deferred lookup + Tier 1 call path on any guard miss.
func (fc *funcCompiler) emitGuardedIntrinsicCall(
	prep *preparedIntrinsic,
	funcSlot, thisSlot uint32,
	hasThis bool,
	argc, argStackBase int,
	argSlots []uint32,
	unwindDepth int,
	catches []catchFrame,
) {
	info := fc.activeCallBorrow
	fc.mod.NeedMemory = true

	fc.c.Block(tVoid) // $intr_done (label 1 inside $intr_bailout)
	fc.pushFrame(ctrlBlock, -1)

	fc.c.Block(tVoid) // $intr_bailout (label 0)
	fc.pushFrame(ctrlBlock, -1)

	// Guard callee identity (and receiver/holder shape when lookup was deferred).
	fc.emitIntrinsicCalleeGuard(&prep.target, prep.deferLookup, thisSlot, hasThis, funcSlot, &info, 0)

	switch {
	case prep.target.Kind.isMathUnary():
		fc.emitOuterMathUnaryIntrinsic(prep, funcSlot, thisSlot, hasThis, argStackBase, argSlots, &info)
	case prep.target.Kind.isMathBinary():
		fc.emitOuterMathBinaryIntrinsic(prep, funcSlot, thisSlot, hasThis, argStackBase, argSlots, &info)
	case prep.target.Kind.isCFuncF64():
		fc.emitOuterCFuncF64Intrinsic(prep, funcSlot, thisSlot, hasThis, argStackBase, argSlots, &info)
	case prep.target.Kind == IntrinsicArrayPush:
		fc.emitOuterArrayPushIntrinsic(prep, funcSlot, thisSlot, hasThis, argStackBase, argSlots, &info)
	case prep.target.Kind == IntrinsicArrayPop:
		fc.emitOuterArrayPopIntrinsic(prep, funcSlot, thisSlot, hasThis, argStackBase, &info)
	case prep.target.Kind == IntrinsicFuncCall:
		fc.emitOuterFuncCallIntrinsic(
			prep, funcSlot, thisSlot, hasThis, argc, argStackBase, argSlots, &info, unwindDepth, catches,
		)
	case prep.target.Kind == IntrinsicStringCharCodeAt:
		fc.emitOuterStringCharCodeAtIntrinsic(prep, funcSlot, thisSlot, hasThis, argStackBase, argSlots, &info)
	}

	fc.popFrame()
	fc.c.End() // $intr_bailout

	if prep.deferLookup {
		fc.emitDeferredLookupByTarget(
			prep.target.LookupKind, prep.target.LookupInstIdx, prep.target.CallInstIdx,
			thisSlot, funcSlot, &info, catches,
		)
	}

	fc.emitCallHelper(funcSlot, thisSlot, hasThis, argc, argStackBase, argSlots, unwindDepth, catches)

	fc.popFrame()
	fc.c.End() // $intr_done
}

// emitVerifyCFuncIdentity checks that fnLocal == expectedFunc and verifies
// class_id == JS_CLASS_C_FUNCTION plus the 8-byte u.cfunc signature against ABA
// reuse without needing rt->proto_epoch on non-prototype objects like Math.
func (fc *funcCompiler) emitVerifyCFuncIdentity(fnLocal uint32, expectedFunc, expectedCFunc uint64, bailDepth uint32) {
	fc.c.LocalGet(fnLocal)
	fc.c.U64Const(expectedFunc)
	fc.c.Op(opI64Ne)
	fc.c.BrIf(bailDepth)

	ptr := int32(uint32(expectedFunc))

	fc.c.I32Const(ptr)
	fc.c.Mem(opI32Load16U, 1, fc.abi.OffObjClassID)
	fc.c.I32Const(int32(fc.abi.ClassBytecodeFunction - 1))
	fc.c.Op(opI32Ne)
	fc.c.BrIf(bailDepth)

	fc.c.I32Const(ptr)
	fc.c.Mem(opI64Load, 2, fc.abi.OffObjFuncBytecode+4)
	fc.c.U64Const(expectedCFunc)
	fc.c.Op(opI64Ne)
	fc.c.BrIf(bailDepth)
}

func (fc *funcCompiler) emitIntrinsicCalleeGuard(
	t *SpecIntrinsicTarget,
	deferLookup bool,
	thisSlot uint32,
	hasThis bool,
	funcSlot uint32,
	info *borrowedCallInfo,
	bailDepth uint32,
) {
	if !deferLookup {
		if info != nil && info.hasFunc {
			fc.c.LocalGet(info.funcReg)
		} else {
			fc.c.LocalGet(funcSlot)
		}

		fc.c.LocalSet(fc.tmpA)
		fc.emitVerifyCFuncIdentity(fc.tmpA, t.ExpectedFunc, t.ExpectedCFunc, bailDepth)

		return
	}

	switch t.LookupKind {
	case InlineProtoMethod:
		fc.emitPushThisBorrowed(thisSlot, hasThis, info)
		fc.c.LocalTee(fc.tmpB)

		if t.ShapeID == rtabi.StringICShapeID {
			fc.c.I64Const(32)
			fc.c.Op(opI64ShrU)
			fc.c.Op(opI32WrapI64)
			fc.c.I32Const(rtabi.TagString)
			fc.c.Op(opI32Ne)
			fc.c.BrIf(bailDepth)
		} else {
			fc.c.U64Const(rtabi.ObjectTagThreshold)
			fc.c.Op(opI64LtU)
			fc.c.BrIf(bailDepth)

			fc.c.LocalGet(fc.tmpB)
			fc.c.Op(opI32WrapI64)
			fc.c.Mem(opI32Load, 2, fc.abi.OffObjShape)
			fc.c.Mem(opI32Load, 2, fc.abi.OffShapeID)
			fc.c.I32Const(int32(t.ShapeID))
			fc.c.Op(opI32Ne)
			fc.c.BrIf(bailDepth)
		}

		fc.c.LocalGet(fc.fnRT)
		fc.c.Mem(opI32Load, 2, fc.abi.OffRTProtoEpoch)
		fc.c.I32Const(int32(t.ProtoEpoch))
		fc.c.Op(opI32Ne)
		fc.c.BrIf(bailDepth)

		fc.c.I32Const(int32(t.HolderPtr))
		fc.c.Mem(opI32Load, 2, fc.abi.OffObjProp)
		fc.c.Mem(opI64Load, 3, t.SlotOffset+fc.abi.OffPropValue)
		fc.c.LocalSet(fc.tmpA)
		fc.emitVerifyCFuncIdentity(fc.tmpA, t.ExpectedFunc, t.ExpectedCFunc, bailDepth)

	case InlineOwnMethod:
		fc.emitPushThisBorrowed(thisSlot, hasThis, info)
		fc.c.LocalTee(fc.tmpB)
		fc.c.U64Const(rtabi.ObjectTagThreshold)
		fc.c.Op(opI64LtU)
		fc.c.BrIf(bailDepth)

		fc.c.LocalGet(fc.tmpB)
		fc.c.Op(opI32WrapI64)
		fc.c.LocalTee(fc.tmpPtr)
		fc.c.Mem(opI32Load, 2, fc.abi.OffObjShape)
		fc.c.Mem(opI32Load, 2, fc.abi.OffShapeID)
		fc.c.I32Const(int32(t.ShapeID))
		fc.c.Op(opI32Ne)
		fc.c.BrIf(bailDepth)

		fc.c.LocalGet(fc.tmpPtr)
		fc.c.Mem(opI32Load, 2, fc.abi.OffObjProp)
		fc.c.Mem(opI64Load, 3, t.SlotOffset+fc.abi.OffPropValue)
		fc.c.LocalSet(fc.tmpA)
		fc.emitVerifyCFuncIdentity(fc.tmpA, t.ExpectedFunc, t.ExpectedCFunc, bailDepth)

	case InlineGlobalFunc:
		fc.emitIntrinsicGlobalGuard(t, bailDepth)
	}
}

func (fc *funcCompiler) emitIntrinsicGlobalGuard(t *SpecIntrinsicTarget, bailDepth uint32) {
	fc.c.LocalGet(paramCtx)
	fc.c.Mem(opI32Load, 2, fc.abi.OffCtxGlobalVarObj)
	fc.c.LocalTee(fc.tmpPtr)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjShape)
	fc.c.Mem(opI32Load, 2, fc.abi.OffShapeID)
	fc.c.I32Const(int32(t.ShapeID))
	fc.c.Op(opI32Ne)
	fc.c.BrIf(bailDepth)

	if t.HolderPtr == 0 {
		fc.c.LocalGet(paramCtx)
		fc.c.Mem(opI32Load, 2, fc.abi.OffCtxGlobalObj)
		fc.c.LocalTee(fc.tmpPtr)
		fc.c.Mem(opI32Load, 2, fc.abi.OffObjShape)
		fc.c.Mem(opI32Load, 2, fc.abi.OffShapeID)
		fc.c.I32Const(int32(t.GlobalObjShape))
		fc.c.Op(opI32Ne)
		fc.c.BrIf(bailDepth)
	}

	fc.c.LocalGet(fc.tmpPtr)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjProp)
	fc.c.Mem(opI64Load, 3, t.SlotOffset+fc.abi.OffPropValue)
	fc.c.LocalSet(fc.tmpA)
	fc.emitVerifyCFuncIdentity(fc.tmpA, t.ExpectedFunc, t.ExpectedCFunc, bailDepth)
}

func (fc *funcCompiler) callArgReg(idx int, argSlots []uint32, info *borrowedCallInfo) uint32 {
	if idx < maxBorrowedCallArgs && info.argValid[idx] {
		return info.argSrc[idx].localReg
	}

	return argSlots[idx]
}

// emitOuterIntrinsicFuncAndThisCleanup frees owned non-borrowed funcSlot and
// thisSlot after a fast-path intrinsic succeeds (arguments are handled by caller).
func (fc *funcCompiler) emitOuterIntrinsicFuncAndThisCleanup(
	funcSlot, thisSlot uint32,
	hasThis, deferLookup bool,
	argStackBase int,
	info *borrowedCallInfo,
) {
	if !deferLookup && !info.hasFunc {
		fc.emitFreeKnownRC(funcSlot, 0, false)
	}

	if hasThis {
		if !info.hasThis {
			if fc.inType(argStackBase-2) == vtAny {
				fc.emitFreeIfRC(thisSlot)
			}
		} else if info.thisSrc.isThis && !fc.fn.Strict {
			fc.emitFreeIfRC(thisSlot)
		}
	}
}

func (fc *funcCompiler) emitMathUnaryF64Op(kind SpecIntrinsicKind) {
	switch kind {
	case IntrinsicMathSqrt:
		fc.c.Op(opF64Sqrt)
	case IntrinsicMathAbs:
		fc.c.Op(opF64Abs)
	case IntrinsicMathFloor:
		fc.c.Op(opF64Floor)
	case IntrinsicMathCeil:
		fc.c.Op(opF64Ceil)
	case IntrinsicMathTrunc:
		fc.c.Op(opF64Trunc)
	}
}

func (fc *funcCompiler) emitOuterMathUnaryIntrinsic(
	prep *preparedIntrinsic,
	funcSlot, thisSlot uint32,
	hasThis bool,
	argStackBase int,
	argSlots []uint32,
	info *borrowedCallInfo,
) {
	arg0 := fc.callArgReg(0, argSlots, info)
	fc.emitUnboxNumberToF64OrSlow(arg0, fc.tmpF0, 0)
	fc.c.LocalGet(fc.tmpF0)
	fc.emitMathUnaryF64Op(prep.target.Kind)
	fc.c.LocalSet(fc.tmpF0)
	fc.emitBoxNumberF64(fc.tmpF0)
	fc.c.LocalSet(fc.tmpRes)

	fc.emitOuterIntrinsicFuncAndThisCleanup(funcSlot, thisSlot, hasThis, prep.deferLookup, argStackBase, info)
	fc.c.Br(1) // -> $intr_done
}

func (fc *funcCompiler) emitOuterMathBinaryIntrinsic(
	prep *preparedIntrinsic,
	funcSlot, thisSlot uint32,
	hasThis bool,
	argStackBase int,
	argSlots []uint32,
	info *borrowedCallInfo,
) {
	arg0 := fc.callArgReg(0, argSlots, info)
	arg1 := fc.callArgReg(1, argSlots, info)

	if prep.target.Kind == IntrinsicMathImul {
		fc.emitToInt32NumericOrSlow(arg0, fc.tmpI0, 0)
		fc.emitToInt32NumericOrSlow(arg1, fc.tmpI1, 0)
		fc.c.LocalGet(fc.tmpI0)
		fc.c.LocalGet(fc.tmpI1)
		fc.c.Op(opI32Mul)
		fc.c.Op(opI64ExtendI32U)
		fc.c.LocalSet(fc.tmpRes)
	} else {
		fc.emitMathMinMaxValue(arg0, arg1, prep.target.Kind == IntrinsicMathMax, 0)
		fc.c.LocalSet(fc.tmpRes)
	}

	fc.emitOuterIntrinsicFuncAndThisCleanup(funcSlot, thisSlot, hasThis, prep.deferLookup, argStackBase, info)
	fc.c.Br(1) // -> $intr_done
}

// emitCallCFuncF64 calls the guarded JS_CFUNC_f_f / JS_CFUNC_f_f_f C function
// of t directly through __indirect_function_table, consuming its float64
// arguments from the Wasm stack and leaving the float64 result. The caller
// has verified the callee object and its u.cfunc signature, so the table
// index is a compile-time constant. This is what js_call_c_function does for
// numeric arguments (no ToNumber side effects, cannot throw) minus the
// JS_CallInternal frame setup.
func (fc *funcCompiler) emitCallCFuncF64(t *SpecIntrinsicTarget) {
	fc.mod.NeedTable = true
	fc.mod.NeedCFuncTypes = true

	typeIdx := uint32(wasmmod.CFuncTypeFF)
	if t.Kind == IntrinsicCFuncFFF {
		typeIdx = wasmmod.CFuncTypeFFF
	}

	fc.c.I32Const(int32(CFuncSigFunc(t.ExpectedCFunc)))
	fc.c.CallIndirect(typeIdx, 0)
}

// emitOuterCFuncF64Intrinsic lowers Math.pow(a, b), Math.sin(x), ... at
// depth 0: numeric (int32 / float64) arguments call the C function directly,
// anything else bails to the regular call so ToNumber runs exactly once.
func (fc *funcCompiler) emitOuterCFuncF64Intrinsic(
	prep *preparedIntrinsic,
	funcSlot, thisSlot uint32,
	hasThis bool,
	argStackBase int,
	argSlots []uint32,
	info *borrowedCallInfo,
) {
	arg0 := fc.callArgReg(0, argSlots, info)
	fc.emitUnboxNumberToF64OrSlow(arg0, fc.tmpF0, 0)

	if prep.target.Kind == IntrinsicCFuncFFF {
		arg1 := fc.callArgReg(1, argSlots, info)
		fc.emitUnboxNumberToF64OrSlow(arg1, fc.tmpF1, 0)
	}

	fc.c.LocalGet(fc.tmpF0)

	if prep.target.Kind == IntrinsicCFuncFFF {
		fc.c.LocalGet(fc.tmpF1)
	}

	fc.emitCallCFuncF64(&prep.target)
	fc.c.LocalSet(fc.tmpF0)
	fc.emitBoxNumberF64(fc.tmpF0)
	fc.c.LocalSet(fc.tmpRes)

	fc.emitOuterIntrinsicFuncAndThisCleanup(funcSlot, thisSlot, hasThis, prep.deferLookup, argStackBase, info)
	fc.c.Br(1) // -> $intr_done
}

// emitMathMinMaxValue computes Math.min(a, b) or Math.max(a, b) for numeric
// (int32/float64) JSValues, branching to slowDepth on any non-numeric operand.
// Leaves the boxed JSValue on the Wasm stack.
func (fc *funcCompiler) emitMathMinMaxValue(aReg, bReg uint32, isMax bool, slowDepth uint32) {
	fc.emitBothIntCheck(aReg, bReg)
	fc.c.If(tI64)
	fc.c.LocalGet(aReg)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalTee(fc.tmpI0)
	fc.c.LocalGet(bReg)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalTee(fc.tmpI1)
	fc.c.LocalGet(fc.tmpI0)
	fc.c.LocalGet(fc.tmpI1)

	if isMax {
		fc.c.Op(opI32GtS)
	} else {
		fc.c.Op(opI32LtS)
	}

	fc.c.Op(opSelect)
	fc.c.Op(opI64ExtendI32U)
	fc.c.Else()
	fc.emitUnboxNumberToF64OrSlow(aReg, fc.tmpF0, slowDepth+1)
	fc.emitUnboxNumberToF64OrSlow(bReg, fc.tmpF1, slowDepth+1)
	fc.c.LocalGet(fc.tmpF0)
	fc.c.LocalGet(fc.tmpF1)

	if isMax {
		fc.c.Op(opF64Max)
	} else {
		fc.c.Op(opF64Min)
	}

	fc.c.LocalSet(fc.tmpF0)
	fc.emitBoxNumberF64(fc.tmpF0)
	fc.c.End()
}

// emitToInt32NumericOrSlow converts a numeric JSValue (int32 or bounded
// float64) into dstI32 using JS ToInt32 semantics, branching to slowDepth on
// non-numeric, NaN, ±Inf, or |d| >= bitFastF64Limit.
func (fc *funcCompiler) emitToInt32NumericOrSlow(valReg, dstI32, slowDepth uint32) {
	fc.emitIsInt(valReg)
	fc.c.If(tI32)
	fc.c.LocalGet(valReg)
	fc.c.Op(opI32WrapI64)
	fc.c.Else()
	fc.emitIsFloat64(valReg)
	fc.c.Op(opI32Eqz)
	fc.c.BrIf(slowDepth + 1)
	fc.c.LocalGet(valReg)
	fc.c.U64Const(rtabi.Float64TagAddend << 32)
	fc.c.Op(opI64Add)
	fc.c.Op(opF64ReinterpretI64)
	fc.c.LocalTee(fc.tmpF0)
	fc.c.Op(opF64Abs)
	fc.c.F64Const(bitFastF64Limit)
	fc.c.Op(opF64Lt)
	fc.c.Op(opI32Eqz)
	fc.c.BrIf(slowDepth + 1)
	fc.c.LocalGet(fc.tmpF0)
	fc.c.FC(fcI64TruncSatF64S)
	fc.c.Op(opI32WrapI64)
	fc.c.End()
	fc.c.LocalSet(dstI32)
}

func (fc *funcCompiler) emitOuterArrayPushIntrinsic(
	prep *preparedIntrinsic,
	funcSlot, thisSlot uint32,
	hasThis bool,
	argStackBase int,
	argSlots []uint32,
	info *borrowedCallInfo,
) {
	fc.mod.UseHelper(wasmmod.HelperIntrArrPush, func() wasmmod.Func { return buildIntrArrPushHelper(fc.abi) })

	arg0 := fc.callArgReg(0, argSlots, info)

	fc.c.LocalGet(paramCtx)
	fc.emitPushThisBorrowed(thisSlot, hasThis, info)
	fc.c.LocalGet(arg0)
	fc.c.CallHelper(wasmmod.HelperIntrArrPush)
	fc.c.LocalTee(fc.tmpRes)
	fc.c.U64Const(rtabi.JSUninitialized)
	fc.c.Op(opI64Eq)
	fc.c.BrIf(0) // -> $intr_bailout (array unmodified)

	// Fast push stored arg0 into values[count]: dup if borrowed, else transfer ownership.
	if info.argValid[0] {
		fc.emitDupIfRC(arg0)
	}

	fc.emitOuterIntrinsicFuncAndThisCleanup(funcSlot, thisSlot, hasThis, prep.deferLookup, argStackBase, info)
	fc.c.Br(1) // -> $intr_done
}

func (fc *funcCompiler) emitOuterArrayPopIntrinsic(
	prep *preparedIntrinsic,
	funcSlot, thisSlot uint32,
	hasThis bool,
	argStackBase int,
	info *borrowedCallInfo,
) {
	fc.mod.UseHelper(wasmmod.HelperIntrArrPop, func() wasmmod.Func { return buildIntrArrPopHelper(fc.abi) })

	fc.c.LocalGet(paramCtx)
	fc.emitPushThisBorrowed(thisSlot, hasThis, info)
	fc.c.CallHelper(wasmmod.HelperIntrArrPop)
	fc.c.LocalTee(fc.tmpRes)
	fc.c.U64Const(rtabi.JSUninitialized)
	fc.c.Op(opI64Eq)
	fc.c.BrIf(0) // -> $intr_bailout

	fc.emitOuterIntrinsicFuncAndThisCleanup(funcSlot, thisSlot, hasThis, prep.deferLookup, argStackBase, info)
	fc.c.Br(1) // -> $intr_done
}

func (fc *funcCompiler) emitOuterFuncCallIntrinsic(
	prep *preparedIntrinsic,
	funcSlot, thisSlot uint32,
	hasThis bool,
	argc, argStackBase int,
	argSlots []uint32,
	info *borrowedCallInfo,
	unwindDepth int,
	catches []catchFrame,
) {
	newArgc := max(0, argc-1)
	hid := directCallHelperID(newArgc)

	if newArgc <= 3 {
		fc.mod.UseHelper(hid, func() wasmmod.Func { return fc.buildDirectCallFixedHelper(newArgc) })
	} else {
		fc.mod.UseHelper(hid, fc.buildDirectCallVarHelper)
	}

	pushNewThis := func() {
		if argc >= 1 {
			fc.c.LocalGet(fc.callArgReg(0, argSlots, info))
		} else {
			fc.c.U64Const(rtabi.JSUndefined)
		}
	}

	fc.emitUpdateCurPC()

	if newArgc <= 3 {
		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(fc.fnStackFrame)
		fc.c.LocalGet(fc.fnRT)
		fc.emitPushThisBorrowed(thisSlot, hasThis, info) // target function
		pushNewThis()

		for i := range newArgc {
			fc.c.LocalGet(fc.callArgReg(i+1, argSlots, info))
		}

		fc.c.CallHelper(hid)
		fc.c.LocalTee(fc.tmpRes)
	} else {
		fc.emitAllocTempSP(newArgc)

		for i := range newArgc {
			fc.c.LocalGet(fc.tmpPtr)
			fc.c.LocalGet(fc.callArgReg(i+1, argSlots, info))
			fc.c.Mem(opI64Store, 3, uint32(i)*8)
		}

		fc.c.LocalGet(paramCtx)
		fc.c.LocalGet(fc.fnStackFrame)
		fc.c.LocalGet(fc.fnRT)
		fc.emitPushThisBorrowed(thisSlot, hasThis, info) // target function
		pushNewThis()
		fc.c.I32Const(int32(newArgc))
		fc.c.LocalGet(fc.tmpPtr)
		fc.c.CallHelper(hid)
		fc.c.LocalSet(fc.tmpRes)
		fc.emitRestoreTempSP()
		fc.c.LocalGet(fc.tmpRes)
	}

	fc.c.U64Const(rtabi.JSUninitialized)
	fc.c.Op(opI64Eq)
	fc.c.BrIf(0) // -> $intr_bailout (non-callable, C function, var_refs, stack overflow)

	fc.emitInlineCallerCleanup(funcSlot, thisSlot, hasThis, prep.deferLookup, argc, argStackBase, argSlots, info)
	fc.emitCheckException(fc.tmpRes, unwindDepth, catches)
	fc.c.Br(1) // -> $intr_done
}

// buildIntrArrPushHelper emits shared helper $intr_arr_push(ctx i32, thisVal i64, val i64) -> i64.
// Returns BoxInt32(newLen) on fast-path dense append (caller handles RC ownership of val),
// or JSUninitialized on any guard miss (including full capacity) with zero side effects.
func buildIntrArrPushHelper(abi *rtabi.ABI) wasmmod.Func {
	const (
		pCtx   uint32 = 0
		pThis  uint32 = 1
		pVal   uint32 = 2
		lPtr   uint32 = 3 // i32
		lShape uint32 = 4 // i32
		lCount uint32 = 5 // i32
		lProp  uint32 = 6 // i32
		lLen   uint32 = 7 // i64
	)

	c := &wasmmod.Code{}
	c.Block(tVoid) // $miss

	emitFastArrayCommonGuards(c, abi, pCtx, pThis, lPtr, lShape, lCount, lProp, lLen, true)

	// Guard count < maxFastArrayAppendIdx && count < u.array.u1.size.
	c.LocalGet(lCount)
	c.I32Const(maxFastArrayAppendIdx)
	c.Op(opI32GeU)
	c.LocalGet(lCount)
	c.LocalGet(lPtr)
	c.Mem(opI32Load, 2, abi.OffObjArraySize)
	c.Op(opI32GeU)
	c.Op(opI32Or)
	c.BrIf(0)

	// Store val into values[count], bump count and logical prop[0].u.value.
	emitClearNumElemsUnlessNumber(c, abi, lPtr, pVal)

	c.LocalGet(lPtr)
	c.Mem(opI32Load, 2, abi.OffObjArrayValues)
	c.LocalGet(lCount)
	c.I32Const(3)
	c.Op(opI32Shl)
	c.Op(opI32Add)
	c.LocalGet(pVal)
	c.Mem(opI64Store, 3, 0)

	c.LocalGet(lCount)
	c.I32Const(1)
	c.Op(opI32Add)
	c.LocalSet(lCount)

	c.LocalGet(lPtr)
	c.LocalGet(lCount)
	c.Mem(opI32Store, 2, abi.OffObjArrayCount)

	c.LocalGet(lProp)
	c.LocalGet(lCount)
	c.Op(opI64ExtendI32U)
	c.Mem(opI64Store, 3, abi.OffPropValue)

	c.LocalGet(lCount)
	c.Op(opI64ExtendI32U)
	c.Op(opReturn)

	c.End() // $miss
	c.U64Const(rtabi.JSUninitialized)

	return wasmmod.Func{
		Sig:    rtabi.FuncSig{Params: []rtabi.ValType{rtabi.I32, rtabi.I64, rtabi.I64}, Results: []rtabi.ValType{rtabi.I64}},
		Locals: []byte{tI32, tI32, tI32, tI32, tI64},
		Body:   c,
	}
}

// buildIntrArrPopHelper emits shared helper $intr_arr_pop(ctx i32, thisVal i64) -> i64.
// Returns the popped element (with transferred RC ownership) or JSUndefined when empty,
// or JSUninitialized on any guard miss with zero side effects.
func buildIntrArrPopHelper(abi *rtabi.ABI) wasmmod.Func {
	const (
		pCtx   uint32 = 0
		pThis  uint32 = 1
		lPtr   uint32 = 2 // i32
		lShape uint32 = 3 // i32
		lCount uint32 = 4 // i32
		lProp  uint32 = 5 // i32
		lLen   uint32 = 6 // i64
	)

	c := &wasmmod.Code{}
	c.Block(tVoid) // $miss

	emitFastArrayCommonGuards(c, abi, pCtx, pThis, lPtr, lShape, lCount, lProp, lLen, false)

	// Empty fast array with writable length & std_array_prototype -> JSUndefined.
	c.LocalGet(lCount)
	c.Op(opI32Eqz)
	c.If(tVoid)
	c.U64Const(rtabi.JSUndefined)
	c.Op(opReturn)
	c.End()

	// Non-empty dense array: decrement count, update prop[0], transfer values[count-1].
	c.LocalGet(lCount)
	c.I32Const(1)
	c.Op(opI32Sub)
	c.LocalSet(lCount)

	c.LocalGet(lPtr)
	c.LocalGet(lCount)
	c.Mem(opI32Store, 2, abi.OffObjArrayCount)

	c.LocalGet(lProp)
	c.LocalGet(lCount)
	c.Op(opI64ExtendI32U)
	c.Mem(opI64Store, 3, abi.OffPropValue)

	c.LocalGet(lPtr)
	c.Mem(opI32Load, 2, abi.OffObjArrayValues)
	c.LocalGet(lCount)
	c.I32Const(3)
	c.Op(opI32Shl)
	c.Op(opI32Add)
	c.Mem(opI64Load, 3, 0)
	c.Op(opReturn)

	c.End() // $miss
	c.U64Const(rtabi.JSUninitialized)

	return wasmmod.Func{
		Sig:    rtabi.FuncSig{Params: []rtabi.ValType{rtabi.I32, rtabi.I64}, Results: []rtabi.ValType{rtabi.I64}},
		Locals: []byte{tI32, tI32, tI32, tI32, tI64},
		Body:   c,
	}
}

// emitFastArrayCommonGuards validates that pThis is a dense fast JS_CLASS_ARRAY
// with standard Array.prototype, writable `length`, and boxed int32 `length == count`,
// branching to label 0 ($miss) otherwise.
func emitFastArrayCommonGuards(
	c *wasmmod.Code,
	abi *rtabi.ABI,
	pCtx, pThis, lPtr, lShape, lCount, lProp, lLen uint32,
	requireExtensible bool,
) {
	// 1. JS_TAG_OBJECT.
	c.LocalGet(pThis)
	c.U64Const(rtabi.ObjectTagThreshold)
	c.Op(opI64LtU)
	c.BrIf(0)

	// 2. class_id == JS_CLASS_ARRAY.
	c.LocalGet(pThis)
	c.Op(opI32WrapI64)
	c.LocalTee(lPtr)
	c.Mem(opI32Load16U, 1, abi.OffObjClassID)
	c.I32Const(int32(abi.ClassArray))
	c.Op(opI32Ne)
	c.BrIf(0)

	// 3. fast_array == 1 (and extensible == 1 for push).
	c.LocalGet(lPtr)
	c.Mem(opI32Load8U, 0, abi.OffObjFastArrayByte)
	c.I32Const(int32(abi.MaskObjFastArray))
	c.Op(opI32And)
	c.Op(opI32Eqz)
	c.BrIf(0)

	if requireExtensible {
		c.LocalGet(lPtr)
		c.Mem(opI32Load8U, 0, abi.OffObjExtensibleByte)
		c.I32Const(int32(abi.MaskObjExtensible))
		c.Op(opI32And)
		c.Op(opI32Eqz)
		c.BrIf(0)
	}

	// 4. ctx->std_array_prototype == 1.
	c.LocalGet(pCtx)
	c.Mem(opI32Load8U, 0, abi.OffCtxStdArrayProtoByte)
	c.I32Const(int32(abi.MaskCtxStdArrayProto))
	c.Op(opI32And)
	c.Op(opI32Eqz)
	c.BrIf(0)

	// 5. shape->proto == JS_VALUE_GET_OBJ(ctx->class_proto[JS_CLASS_ARRAY]).
	c.LocalGet(lPtr)
	c.Mem(opI32Load, 2, abi.OffObjShape)
	c.LocalTee(lShape)
	c.Mem(opI32Load, 2, abi.OffShapeProto)
	c.LocalGet(pCtx)
	c.Mem(opI32Load, 2, abi.OffCtxClassProto)
	c.Mem(opI32Load, 2, abi.ClassArray*8)
	c.Op(opI32Ne)
	c.BrIf(0)

	// 6. get_shape_prop(shape)[0].flags & JS_PROP_WRITABLE (writable `length`).
	c.LocalGet(lShape)
	c.LocalGet(lShape)
	c.Mem(opI32Load, 2, abi.OffShapeProto-20) // prop_hash_mask
	c.I32Const(1)
	c.Op(opI32Add)
	c.I32Const(2)
	c.Op(opI32Shl)
	c.Op(opI32Add)
	c.Mem(opI32Load, 2, abi.OffShapeID+4) // prop[0] word 0 (hash_next:26 | flags:6)
	c.I32Const(jsPropWritableMask)
	c.Op(opI32And)
	c.Op(opI32Eqz)
	c.BrIf(0)

	// 7. prop[0].u.value is JS_TAG_INT and equals u.array.count (no holes / extended length).
	c.LocalGet(lPtr)
	c.Mem(opI32Load, 2, abi.OffObjProp)
	c.LocalTee(lProp)
	c.Mem(opI64Load, 3, abi.OffPropValue)
	c.LocalTee(lLen)
	c.U64Const(1 << 32)
	c.Op(opI64GeU)
	c.BrIf(0)

	c.LocalGet(lPtr)
	c.Mem(opI32Load, 2, abi.OffObjArrayCount)
	c.LocalTee(lCount)
	c.LocalGet(lLen)
	c.Op(opI32WrapI64)
	c.Op(opI32Ne)
	c.BrIf(0)
}

// emitDeferredLookupByTarget materializes a skipped OpGetField2 or OpGetVar
// lookup on bailout for either an inlined JS callee or a C builtin intrinsic.
func (fc *funcCompiler) emitDeferredLookupByTarget(
	kind SpecInlineKind,
	lookupInstIdx, callInstIdx int,
	thisSlot, funcSlot uint32,
	info *borrowedCallInfo,
	catches []catchFrame,
) {
	lkCI := &fc.cfg.insts[lookupInstIdx]
	savedPC := fc.curPC
	savedUnwind := fc.curUnwindTypes
	fc.curPC = lkCI.inst.PC
	fc.curUnwindTypes = fc.curInTypes

	d := fc.cfg.insts[callInstIdx].depth

	switch kind {
	case InlineProtoMethod, InlineOwnMethod:
		fc.emitUpdateCurPC()
		fc.mod.UseRT(rtabi.GetFieldIC)

		if info.hasThis {
			if !info.thisSrc.isThis || fc.fn.Strict {
				fc.c.LocalGet(paramCtx)
				fc.c.LocalGet(info.thisSrc.localReg)
			} else {
				fc.mod.UseRT(rtabi.PushThis)
				fc.c.LocalGet(paramThisVal)
				fc.c.U64Const(rtabi.ObjectTagThreshold)
				fc.c.Op(opI64LtU)
				fc.c.If(tVoid)
				fc.pushFrame(ctrlIf, -1)
				fc.c.LocalGet(paramCtx)
				fc.c.LocalGet(paramThisVal)
				fc.c.CallRT(rtabi.PushThis)
				fc.c.LocalTee(fc.tmpRes)
				fc.c.LocalSet(thisSlot)
				fc.emitCheckException(fc.tmpRes, d, catches)
				fc.popFrame()
				fc.c.End()

				fc.c.LocalGet(paramCtx)
				fc.c.LocalGet(paramThisVal)
				fc.c.LocalGet(thisSlot)
				fc.c.LocalGet(paramThisVal)
				fc.c.U64Const(rtabi.ObjectTagThreshold)
				fc.c.Op(opI64GeU)
				fc.c.Op(opSelect)
			}
		} else {
			fc.c.LocalGet(paramCtx)
			fc.c.LocalGet(thisSlot)
		}

		fc.emitLoadAtom(lkCI)
		fc.emitICPtr(lkCI)
		fc.c.CallRT(rtabi.GetFieldIC)
		fc.c.LocalTee(fc.tmpRes)
		fc.c.LocalSet(funcSlot)
		fc.emitCheckException(fc.tmpRes, d, catches)

	case InlineGlobalFunc:
		fc.emitUpdateCurPC()
		fc.mod.UseRT(rtabi.GetVarIC)
		fc.c.LocalGet(paramCtx)
		fc.emitLoadAtom(lkCI)

		if lkCI.inst.Op == qjsbc.OpGetVarUndef {
			fc.c.I32Const(1)
		} else {
			fc.c.I32Const(0)
		}

		fc.emitICPtr(lkCI)
		fc.c.CallRT(rtabi.GetVarIC)
		fc.c.LocalTee(fc.tmpRes)
		fc.c.LocalSet(funcSlot)
		fc.emitCheckException(fc.tmpRes, d, catches)
	}

	fc.curPC = savedPC
	fc.curUnwindTypes = savedUnwind
}

// prepareInlineIntrinsics validates verified Math.* and Array.{push,pop}
// intrinsic calls inside an inlined callee, marking deferrable lookups in
// prep.nestedSkipLkup.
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
// guard or precondition failure.
func (em *inlineEmitter) emitInlineIntrinsic(ci *cfgInst, pIntr *preparedIntrinsic) {
	d := ci.depth
	argc := int(ci.inst.A)
	t := &pIntr.target
	hasThis := t.LookupKind == InlineProtoMethod || t.LookupKind == InlineOwnMethod

	base := d - argc - 1
	argBase := base + 1

	if hasThis {
		base = d - argc - 2
		argBase = base + 2
	}

	if hasThis {
		em.ensureSlotBoxed(base)
	}

	if !pIntr.deferLookup {
		funcIdx := base
		if hasThis {
			funcIdx = base + 1
		}

		em.ensureSlotBoxed(funcIdx)
	}

	abort := em.frameDepth(ctrlInlineAbort, -1)
	em.emitInlineIntrinsicGuard(t, pIntr.deferLookup, base, hasThis, abort)

	switch {
	case t.Kind.isMathUnary():
		em.emitInlineMathUnaryIntrinsic(ci, t, base, argBase, d)
	case t.Kind.isMathBinary():
		em.emitInlineMathBinaryIntrinsic(ci, t, base, argBase, d, abort)
	case t.Kind.isCFuncF64():
		em.emitInlineCFuncF64Intrinsic(ci, t, base, argBase, d)
	case t.Kind == IntrinsicArrayPush:
		em.emitInlineArrayPushIntrinsic(ci, base, argBase, d, abort)
	case t.Kind == IntrinsicArrayPop:
		em.emitInlineArrayPopIntrinsic(ci, base, d, abort)
	case t.Kind == IntrinsicStringCharCodeAt:
		em.emitInlineStringCharCodeAtIntrinsic(ci, base, argBase, d, abort)
	}
}

func (em *inlineEmitter) emitInlineIntrinsicGuard(
	t *SpecIntrinsicTarget,
	deferLookup bool,
	base int,
	hasThis bool,
	abort uint32,
) {
	fc := em.fc
	s := em.stack

	if !deferLookup {
		funcIdx := base
		if hasThis {
			funcIdx = base + 1
		}

		fc.emitVerifyCFuncIdentity(s[funcIdx], t.ExpectedFunc, t.ExpectedCFunc, abort)

		return
	}

	switch t.LookupKind {
	case InlineProtoMethod:
		if t.ShapeID == rtabi.StringICShapeID {
			fc.c.LocalGet(s[base])
			fc.c.I64Const(32)
			fc.c.Op(opI64ShrU)
			fc.c.Op(opI32WrapI64)
			fc.c.I32Const(rtabi.TagString)
			fc.c.Op(opI32Ne)
			fc.c.BrIf(abort)
		} else {
			em.emitNestedObjShapeGuard(s[base], fc.tmpPtr, t.ShapeID, abort)
		}

		fc.c.LocalGet(fc.fnRT)
		fc.c.Mem(opI32Load, 2, fc.abi.OffRTProtoEpoch)
		fc.c.I32Const(int32(t.ProtoEpoch))
		fc.c.Op(opI32Ne)
		fc.c.BrIf(abort)

		fc.c.I32Const(int32(t.HolderPtr))
		fc.c.Mem(opI32Load, 2, fc.abi.OffObjProp)
		fc.c.Mem(opI64Load, 3, t.SlotOffset+fc.abi.OffPropValue)
		fc.c.LocalSet(fc.tmpA)
		fc.emitVerifyCFuncIdentity(fc.tmpA, t.ExpectedFunc, t.ExpectedCFunc, abort)

	case InlineOwnMethod:
		em.emitNestedObjShapeGuard(s[base], fc.tmpPtr, t.ShapeID, abort)

		fc.c.LocalGet(fc.tmpPtr)
		fc.c.Mem(opI32Load, 2, fc.abi.OffObjProp)
		fc.c.Mem(opI64Load, 3, t.SlotOffset+fc.abi.OffPropValue)
		fc.c.LocalSet(fc.tmpA)
		fc.emitVerifyCFuncIdentity(fc.tmpA, t.ExpectedFunc, t.ExpectedCFunc, abort)

	case InlineGlobalFunc:
		fc.emitIntrinsicGlobalGuard(t, abort)
	}
}

func (em *inlineEmitter) emitFinishInlineIntrinsicCall(ci *cfgInst, base, d int) {
	fc := em.fc
	s := em.stack

	for k := base; k < d; k++ {
		if k < len(em.slotIsF64) {
			em.slotIsF64[k] = false
		}

		fc.emitFreeIfRC(s[k])
		em.clearSlot(s[k])
	}

	if ci.inst.Op == qjsbc.OpTailCall || ci.inst.Op == qjsbc.OpTailCallMethod {
		for k := range base {
			fc.emitFreeIfRC(s[k])
			em.clearSlot(s[k])
		}

		em.emitFreeVars()
		fc.c.Br(em.frameDepth(ctrlInlineExit, -1))

		return
	}

	fc.c.LocalGet(fc.tmpRes)
	fc.c.LocalSet(s[base])
}

func (em *inlineEmitter) emitInlineMathUnaryIntrinsic(
	ci *cfgInst,
	t *SpecIntrinsicTarget,
	base, argBase, d int,
) {
	fc := em.fc
	s := em.stack

	em.emitPushSlotAsF64(argBase)
	fc.emitMathUnaryF64Op(t.Kind)
	fc.c.LocalSet(fc.tmpF0)

	isTail := ci.inst.Op == qjsbc.OpTailCall || ci.inst.Op == qjsbc.OpTailCallMethod
	if !isTail && len(em.stackF64) > base && em.inlineSlotFeedsFloatOp(base) {
		for k := base; k < d; k++ {
			if k < len(em.slotIsF64) {
				em.slotIsF64[k] = false
			}

			fc.emitFreeIfRC(s[k])
			em.clearSlot(s[k])
		}

		fc.c.LocalGet(fc.tmpF0)
		fc.c.LocalSet(em.stackF64[base])
		em.slotIsF64[base] = true

		return
	}

	fc.emitBoxNumberF64(fc.tmpF0)
	fc.c.LocalSet(fc.tmpRes)
	em.emitFinishInlineIntrinsicCall(ci, base, d)
}

// emitInlineCFuncF64Intrinsic lowers a guarded f_f / f_f_f C function call
// (Math.pow, Math.sin, ...) inside an inlined callee; non-numeric arguments
// abort before any side effect.
func (em *inlineEmitter) emitInlineCFuncF64Intrinsic(
	ci *cfgInst,
	t *SpecIntrinsicTarget,
	base, argBase, d int,
) {
	fc := em.fc
	s := em.stack

	em.emitPushSlotAsF64(argBase)
	fc.c.LocalSet(fc.tmpF0)

	if t.Kind == IntrinsicCFuncFFF {
		em.emitPushSlotAsF64(argBase + 1)
		fc.c.LocalSet(fc.tmpF1)
	}

	fc.c.LocalGet(fc.tmpF0)

	if t.Kind == IntrinsicCFuncFFF {
		fc.c.LocalGet(fc.tmpF1)
	}

	fc.emitCallCFuncF64(t)
	fc.c.LocalSet(fc.tmpF0)

	isTail := ci.inst.Op == qjsbc.OpTailCall || ci.inst.Op == qjsbc.OpTailCallMethod
	if !isTail && len(em.stackF64) > base && em.inlineSlotFeedsFloatOp(base) {
		for k := base; k < d; k++ {
			if k < len(em.slotIsF64) {
				em.slotIsF64[k] = false
			}

			fc.emitFreeIfRC(s[k])
			em.clearSlot(s[k])
		}

		fc.c.LocalGet(fc.tmpF0)
		fc.c.LocalSet(em.stackF64[base])
		em.slotIsF64[base] = true

		return
	}

	fc.emitBoxNumberF64(fc.tmpF0)
	fc.c.LocalSet(fc.tmpRes)
	em.emitFinishInlineIntrinsicCall(ci, base, d)
}

func (em *inlineEmitter) emitInlineMathBinaryIntrinsic(
	ci *cfgInst,
	t *SpecIntrinsicTarget,
	base, argBase, d int,
	abort uint32,
) {
	fc := em.fc
	s := em.stack

	switch {
	case t.Kind == IntrinsicMathImul:
		em.ensureSlotBoxed(argBase)
		em.ensureSlotBoxed(argBase + 1)
		fc.emitToInt32NumericOrSlow(s[argBase], fc.tmpI0, abort)
		fc.emitToInt32NumericOrSlow(s[argBase+1], fc.tmpI1, abort)
		fc.c.LocalGet(fc.tmpI0)
		fc.c.LocalGet(fc.tmpI1)
		fc.c.Op(opI32Mul)
		fc.c.Op(opI64ExtendI32U)
		fc.c.LocalSet(fc.tmpRes)
	case em.slotIsF64[argBase] || em.slotIsF64[argBase+1]:
		em.emitPushSlotAsF64(argBase)
		fc.c.LocalSet(fc.tmpF0)
		em.emitPushSlotAsF64(argBase + 1)
		fc.c.LocalSet(fc.tmpF1)
		fc.c.LocalGet(fc.tmpF0)
		fc.c.LocalGet(fc.tmpF1)

		if t.Kind == IntrinsicMathMax {
			fc.c.Op(opF64Max)
		} else {
			fc.c.Op(opF64Min)
		}

		fc.c.LocalSet(fc.tmpF0)
		fc.emitBoxNumberF64(fc.tmpF0)
		fc.c.LocalSet(fc.tmpRes)
	default:
		fc.emitMathMinMaxValue(s[argBase], s[argBase+1], t.Kind == IntrinsicMathMax, abort)
		fc.c.LocalSet(fc.tmpRes)
	}

	em.emitFinishInlineIntrinsicCall(ci, base, d)
}

func (em *inlineEmitter) emitInlineArrayPushIntrinsic(
	ci *cfgInst,
	base, argBase, d int,
	abort uint32,
) {
	fc := em.fc
	s := em.stack

	em.ensureSlotBoxed(argBase)
	fc.mod.UseHelper(wasmmod.HelperIntrArrPush, func() wasmmod.Func { return buildIntrArrPushHelper(fc.abi) })

	fc.c.LocalGet(paramCtx)
	fc.c.LocalGet(s[base])
	fc.c.LocalGet(s[argBase])
	fc.c.CallHelper(wasmmod.HelperIntrArrPush)
	fc.c.LocalTee(fc.tmpRes)
	fc.c.U64Const(rtabi.JSUninitialized)
	fc.c.Op(opI64Eq)
	fc.c.BrIf(abort)

	// Ownership of s[argBase] was transferred directly into values[count].
	em.clearSlot(s[argBase])
	em.emitFinishInlineIntrinsicCall(ci, base, d)
}

func (em *inlineEmitter) emitInlineArrayPopIntrinsic(
	ci *cfgInst,
	base, d int,
	abort uint32,
) {
	fc := em.fc
	s := em.stack

	fc.mod.UseHelper(wasmmod.HelperIntrArrPop, func() wasmmod.Func { return buildIntrArrPopHelper(fc.abi) })

	fc.c.LocalGet(paramCtx)
	fc.c.LocalGet(s[base])
	fc.c.CallHelper(wasmmod.HelperIntrArrPop)
	fc.c.LocalTee(fc.tmpRes)
	fc.c.U64Const(rtabi.JSUninitialized)
	fc.c.Op(opI64Eq)
	fc.c.BrIf(abort)

	em.emitFinishInlineIntrinsicCall(ci, base, d)
}

// emitStringCharCodeAtCore lowers String.prototype.charCodeAt(idx) inline for
// flat JS_STRING_KIND_NORMAL strings (both 8-bit Latin-1 and 16-bit UTF-16) and
// int32 indices. Non-string receivers, ropes, slices, indirects, and non-int32
// indices branch cleanly to bailDepth; out-of-bounds int32 indices return NaN.
// Leaves the boxed result in fc.tmpRes.
func (fc *funcCompiler) emitStringCharCodeAtCore(thisReg, argReg, bailDepth uint32) {
	// Verify flat JS_TAG_STRING (ropes bail cleanly to js_string_charCodeAt).
	fc.c.LocalGet(thisReg)
	fc.c.I64Const(32)
	fc.c.Op(opI64ShrU)
	fc.c.Op(opI32WrapI64)
	fc.c.I32Const(rtabi.TagString)
	fc.c.Op(opI32Ne)
	fc.c.BrIf(bailDepth)

	// Verify arg0 is int32 (preserves ToIntegerOrInfinity / valueOf on non-int32).
	fc.c.LocalGet(argReg)
	fc.c.U64Const(1 << 32)
	fc.c.Op(opI64GeU)
	fc.c.BrIf(bailDepth)

	// Verify JS_STRING_KIND_NORMAL (kind == 0; slices/indirects bail to C).
	fc.c.LocalGet(thisReg)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalTee(fc.tmpPtr)
	fc.c.Mem(opI32Load8U, 0, fc.abi.OffStrKindByte)
	fc.c.I32Const(int32(fc.abi.MaskStrKind))
	fc.c.Op(opI32And)
	fc.c.BrIf(bailDepth)

	// Load string length into tmpI1.
	fc.c.LocalGet(fc.tmpPtr)
	fc.c.Mem(opI32Load, 2, fc.abi.OffStrLen)

	if fc.abi.StrLenShift != 0 {
		fc.c.I32Const(int32(fc.abi.StrLenShift))
		fc.c.Op(opI32ShrU)
	}

	if fc.abi.StrLenMask != 0xffffffff {
		fc.c.I32Const(int32(fc.abi.StrLenMask))
		fc.c.Op(opI32And)
	}

	fc.c.LocalSet(fc.tmpI1)

	// Bounds check: unsigned(idx) >= len catches both idx < 0 and idx >= len.
	fc.c.LocalGet(argReg)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalTee(fc.tmpI0)
	fc.c.LocalGet(fc.tmpI1)
	fc.c.Op(opI32GeU)
	fc.c.If(tI64)

	// Out-of-bounds -> NaN (NaN-boxed float64).
	fc.c.F64Const(math.NaN())
	fc.c.LocalSet(fc.tmpF0)
	fc.emitBoxF64ToJSValue(fc.tmpF0)

	fc.c.Else()

	// Check is_wide_char bit: 0 -> 8-bit load8_u, != 0 -> 16-bit load16_u.
	fc.c.LocalGet(fc.tmpPtr)
	fc.c.Mem(opI32Load8U, 0, fc.abi.OffStrIsWideByte)
	fc.c.I32Const(int32(fc.abi.MaskStrIsWide))
	fc.c.Op(opI32And)
	fc.c.If(tI32)

	// 16-bit UTF-16 code unit at tmpPtr + OffStrBuf8 + (idx << 1).
	fc.c.LocalGet(fc.tmpPtr)
	fc.c.LocalGet(fc.tmpI0)
	fc.c.I32Const(1)
	fc.c.Op(opI32Shl)
	fc.c.Op(opI32Add)
	fc.c.Mem(opI32Load16U, 1, fc.abi.OffStrBuf8)

	fc.c.Else()

	// 8-bit Latin-1 byte at tmpPtr + OffStrBuf8 + idx.
	fc.c.LocalGet(fc.tmpPtr)
	fc.c.LocalGet(fc.tmpI0)
	fc.c.Op(opI32Add)
	fc.c.Mem(opI32Load8U, 0, fc.abi.OffStrBuf8)

	fc.c.End()

	fc.c.Op(opI64ExtendI32U)

	fc.c.End()
	fc.c.LocalSet(fc.tmpRes)
}

func (fc *funcCompiler) emitOuterStringCharCodeAtIntrinsic(
	prep *preparedIntrinsic,
	funcSlot, thisSlot uint32,
	hasThis bool,
	argStackBase int,
	argSlots []uint32,
	info *borrowedCallInfo,
) {
	if !hasThis {
		fc.c.Br(0) // -> $intr_bailout

		return
	}

	fc.emitPushThisBorrowed(thisSlot, hasThis, info)
	fc.c.LocalSet(fc.tmpB)

	argReg := fc.callArgReg(0, argSlots, info)
	fc.emitStringCharCodeAtCore(fc.tmpB, argReg, 0)

	fc.emitOuterIntrinsicFuncAndThisCleanup(funcSlot, thisSlot, hasThis, prep.deferLookup, argStackBase, info)
	fc.c.Br(1) // -> $intr_done
}

func (em *inlineEmitter) emitInlineStringCharCodeAtIntrinsic(
	ci *cfgInst,
	base, argBase, d int,
	abort uint32,
) {
	fc := em.fc
	s := em.stack

	em.ensureSlotBoxed(argBase)
	fc.emitStringCharCodeAtCore(s[base], s[argBase], abort)
	em.emitFinishInlineIntrinsicCall(ci, base, d)
}
