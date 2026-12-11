package baseline

import (
	"math"
	"slices"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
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

func (a *ABI) hasIntrinsicGuards() bool {
	return a.ClassBytecodeFunction > 0 &&
		a.OffObjClassID != 0 &&
		a.OffObjFuncBytecode != 0 &&
		a.OffRTProtoEpoch != 0
}

func (a *ABI) hasFastArrayIntrinsic() bool {
	return a.hasIntrinsicGuards() &&
		a.OffShapeProto >= 20 &&
		a.OffShapeID == a.OffShapeProto+4 &&
		a.OffObjFastArrayByte != 0 &&
		a.OffObjExtensibleByte != 0 &&
		a.OffCtxStdArrayProtoByte != 0 &&
		a.OffCtxClassProto != 0 &&
		a.OffObjArraySize != 0 &&
		a.OffObjArrayValues != 0 &&
		a.OffObjArrayCount != 0
}

func (a *ABI) hasStringCharCodeAtIntrinsic() bool {
	return a.hasIntrinsicGuards() &&
		a.StrLenMask != 0 &&
		a.MaskStrIsWide != 0 &&
		a.MaskStrKind != 0 &&
		a.OffStrBuf8 != 0
}

type preparedIntrinsic struct {
	target      SpecIntrinsicTarget
	deferLookup bool
}

func (p *preparedIntrinsic) isSupportedByABI(abi *ABI) bool {
	switch {
	case p.target.Kind.isCFuncF64():
		// call_indirect's (f64[, f64]) -> f64 type must match the guarded cproto.
		want := CProtoFF
		if p.target.Kind == IntrinsicCFuncFFF {
			want = CProtoFFF
		}

		return abi.hasIntrinsicGuards() &&
			CFuncSigProto(p.target.ExpectedCFunc) == want &&
			CFuncSigFunc(p.target.ExpectedCFunc) != 0
	case p.target.Kind.IsMath():
		return abi.hasIntrinsicGuards()
	case p.target.Kind.isArrayMut():
		return abi.hasFastArrayIntrinsic()
	case p.target.Kind == IntrinsicFuncCall:
		return abi.hasIntrinsicGuards() && abi.hasDirectCall()
	case p.target.Kind == IntrinsicStringCharCodeAt:
		return abi.hasStringCharCodeAtIntrinsic()
	default:
		return false
	}
}

// prepareSpecIntrinsics validates SpecIntrinsicTarget entries in fb against
// cfg and abi, recording deferrable lookup indices into *skipLookup.
func prepareSpecIntrinsics(
	cfg *funcCFG,
	fb *SpecFeedback,
	abi *ABI,
	inlines map[int]*preparedInline,
	skipLookup *map[int]bool,
) map[int]*preparedIntrinsic {
	if fb == nil || len(fb.Intrinsics) == 0 || !abi.hasIntrinsicGuards() {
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
		if t.Kind == IntrinsicNone || t.ExpectedFunc < ObjectTagThreshold || t.ExpectedCFunc == 0 {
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
	fc.mod.needMemory = true

	fc.c.block(tVoid) // $intr_done (label 1 inside $intr_bailout)
	fc.pushFrame(ctrlBlock, -1)

	fc.c.block(tVoid) // $intr_bailout (label 0)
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
	fc.c.end() // $intr_bailout

	if prep.deferLookup {
		fc.emitDeferredLookupByTarget(
			prep.target.LookupKind, prep.target.LookupInstIdx, prep.target.CallInstIdx,
			thisSlot, funcSlot, &info, catches,
		)
	}

	fc.emitCallHelper(funcSlot, thisSlot, hasThis, argc, argStackBase, argSlots, unwindDepth, catches)

	fc.popFrame()
	fc.c.end() // $intr_done
}

// emitVerifyCFuncIdentity checks that fnLocal == expectedFunc and verifies
// class_id == JS_CLASS_C_FUNCTION plus the 8-byte u.cfunc signature against ABA
// reuse without needing rt->proto_epoch on non-prototype objects like Math.
func (fc *funcCompiler) emitVerifyCFuncIdentity(fnLocal uint32, expectedFunc, expectedCFunc uint64, bailDepth uint32) {
	fc.c.localGet(fnLocal)
	fc.c.u64Const(expectedFunc)
	fc.c.op(opI64Ne)
	fc.c.brIf(bailDepth)

	ptr := int32(uint32(expectedFunc))

	fc.c.i32Const(ptr)
	fc.c.mem(opI32Load16U, 1, fc.abi.OffObjClassID)
	fc.c.i32Const(int32(fc.abi.ClassBytecodeFunction - 1))
	fc.c.op(opI32Ne)
	fc.c.brIf(bailDepth)

	fc.c.i32Const(ptr)
	fc.c.mem(opI64Load, 2, fc.abi.OffObjFuncBytecode+4)
	fc.c.u64Const(expectedCFunc)
	fc.c.op(opI64Ne)
	fc.c.brIf(bailDepth)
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
			fc.c.localGet(info.funcReg)
		} else {
			fc.c.localGet(funcSlot)
		}

		fc.c.localSet(fc.tmpA)
		fc.emitVerifyCFuncIdentity(fc.tmpA, t.ExpectedFunc, t.ExpectedCFunc, bailDepth)

		return
	}

	switch t.LookupKind {
	case InlineProtoMethod:
		fc.emitPushThisBorrowed(thisSlot, hasThis, info)
		fc.c.localTee(fc.tmpB)

		if t.ShapeID == StringICShapeID {
			fc.c.i64Const(32)
			fc.c.op(opI64ShrU)
			fc.c.op(opI32WrapI64)
			fc.c.i32Const(TagString)
			fc.c.op(opI32Ne)
			fc.c.brIf(bailDepth)
		} else {
			fc.c.u64Const(ObjectTagThreshold)
			fc.c.op(opI64LtU)
			fc.c.brIf(bailDepth)

			fc.c.localGet(fc.tmpB)
			fc.c.op(opI32WrapI64)
			fc.c.mem(opI32Load, 2, fc.abi.OffObjShape)
			fc.c.mem(opI32Load, 2, fc.abi.OffShapeID)
			fc.c.i32Const(int32(t.ShapeID))
			fc.c.op(opI32Ne)
			fc.c.brIf(bailDepth)
		}

		fc.c.localGet(fc.fnRT)
		fc.c.mem(opI32Load, 2, fc.abi.OffRTProtoEpoch)
		fc.c.i32Const(int32(t.ProtoEpoch))
		fc.c.op(opI32Ne)
		fc.c.brIf(bailDepth)

		fc.c.i32Const(int32(t.HolderPtr))
		fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
		fc.c.mem(opI64Load, 3, t.SlotOffset+fc.abi.OffPropValue)
		fc.c.localSet(fc.tmpA)
		fc.emitVerifyCFuncIdentity(fc.tmpA, t.ExpectedFunc, t.ExpectedCFunc, bailDepth)

	case InlineOwnMethod:
		fc.emitPushThisBorrowed(thisSlot, hasThis, info)
		fc.c.localTee(fc.tmpB)
		fc.c.u64Const(ObjectTagThreshold)
		fc.c.op(opI64LtU)
		fc.c.brIf(bailDepth)

		fc.c.localGet(fc.tmpB)
		fc.c.op(opI32WrapI64)
		fc.c.localTee(fc.tmpPtr)
		fc.c.mem(opI32Load, 2, fc.abi.OffObjShape)
		fc.c.mem(opI32Load, 2, fc.abi.OffShapeID)
		fc.c.i32Const(int32(t.ShapeID))
		fc.c.op(opI32Ne)
		fc.c.brIf(bailDepth)

		fc.c.localGet(fc.tmpPtr)
		fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
		fc.c.mem(opI64Load, 3, t.SlotOffset+fc.abi.OffPropValue)
		fc.c.localSet(fc.tmpA)
		fc.emitVerifyCFuncIdentity(fc.tmpA, t.ExpectedFunc, t.ExpectedCFunc, bailDepth)

	case InlineGlobalFunc:
		fc.emitIntrinsicGlobalGuard(t, bailDepth)
	}
}

func (fc *funcCompiler) emitIntrinsicGlobalGuard(t *SpecIntrinsicTarget, bailDepth uint32) {
	fc.c.localGet(paramCtx)
	fc.c.mem(opI32Load, 2, fc.abi.OffCtxGlobalVarObj)
	fc.c.localTee(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjShape)
	fc.c.mem(opI32Load, 2, fc.abi.OffShapeID)
	fc.c.i32Const(int32(t.ShapeID))
	fc.c.op(opI32Ne)
	fc.c.brIf(bailDepth)

	if t.HolderPtr == 0 {
		fc.c.localGet(paramCtx)
		fc.c.mem(opI32Load, 2, fc.abi.OffCtxGlobalObj)
		fc.c.localTee(fc.tmpPtr)
		fc.c.mem(opI32Load, 2, fc.abi.OffObjShape)
		fc.c.mem(opI32Load, 2, fc.abi.OffShapeID)
		fc.c.i32Const(int32(t.GlobalObjShape))
		fc.c.op(opI32Ne)
		fc.c.brIf(bailDepth)
	}

	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
	fc.c.mem(opI64Load, 3, t.SlotOffset+fc.abi.OffPropValue)
	fc.c.localSet(fc.tmpA)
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
		fc.c.op(opF64Sqrt)
	case IntrinsicMathAbs:
		fc.c.op(opF64Abs)
	case IntrinsicMathFloor:
		fc.c.op(opF64Floor)
	case IntrinsicMathCeil:
		fc.c.op(opF64Ceil)
	case IntrinsicMathTrunc:
		fc.c.op(opF64Trunc)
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
	fc.c.localGet(fc.tmpF0)
	fc.emitMathUnaryF64Op(prep.target.Kind)
	fc.c.localSet(fc.tmpF0)
	fc.emitBoxNumberF64(fc.tmpF0)
	fc.c.localSet(fc.tmpRes)

	fc.emitOuterIntrinsicFuncAndThisCleanup(funcSlot, thisSlot, hasThis, prep.deferLookup, argStackBase, info)
	fc.c.br(1) // -> $intr_done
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
		fc.c.localGet(fc.tmpI0)
		fc.c.localGet(fc.tmpI1)
		fc.c.op(opI32Mul)
		fc.c.op(opI64ExtendI32U)
		fc.c.localSet(fc.tmpRes)
	} else {
		fc.emitMathMinMaxValue(arg0, arg1, prep.target.Kind == IntrinsicMathMax, 0)
		fc.c.localSet(fc.tmpRes)
	}

	fc.emitOuterIntrinsicFuncAndThisCleanup(funcSlot, thisSlot, hasThis, prep.deferLookup, argStackBase, info)
	fc.c.br(1) // -> $intr_done
}

// emitCallCFuncF64 calls the guarded JS_CFUNC_f_f / JS_CFUNC_f_f_f C function
// of t directly through __indirect_function_table, consuming its float64
// arguments from the Wasm stack and leaving the float64 result. The caller
// has verified the callee object and its u.cfunc signature, so the table
// index is a compile-time constant. This is what js_call_c_function does for
// numeric arguments (no ToNumber side effects, cannot throw) minus the
// JS_CallInternal frame setup.
func (fc *funcCompiler) emitCallCFuncF64(t *SpecIntrinsicTarget) {
	fc.mod.needTable = true
	fc.mod.needCFuncTypes = true

	typeIdx := uint32(cfuncTypeFF)
	if t.Kind == IntrinsicCFuncFFF {
		typeIdx = cfuncTypeFFF
	}

	fc.c.i32Const(int32(CFuncSigFunc(t.ExpectedCFunc)))
	fc.c.callIndirect(typeIdx, 0)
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

	fc.c.localGet(fc.tmpF0)

	if prep.target.Kind == IntrinsicCFuncFFF {
		fc.c.localGet(fc.tmpF1)
	}

	fc.emitCallCFuncF64(&prep.target)
	fc.c.localSet(fc.tmpF0)
	fc.emitBoxNumberF64(fc.tmpF0)
	fc.c.localSet(fc.tmpRes)

	fc.emitOuterIntrinsicFuncAndThisCleanup(funcSlot, thisSlot, hasThis, prep.deferLookup, argStackBase, info)
	fc.c.br(1) // -> $intr_done
}

// emitMathMinMaxValue computes Math.min(a, b) or Math.max(a, b) for numeric
// (int32/float64) JSValues, branching to slowDepth on any non-numeric operand.
// Leaves the boxed JSValue on the Wasm stack.
func (fc *funcCompiler) emitMathMinMaxValue(aReg, bReg uint32, isMax bool, slowDepth uint32) {
	fc.emitBothIntCheck(aReg, bReg)
	fc.c.ifOpen(tI64)
	fc.c.localGet(aReg)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(fc.tmpI0)
	fc.c.localGet(bReg)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(fc.tmpI1)
	fc.c.localGet(fc.tmpI0)
	fc.c.localGet(fc.tmpI1)

	if isMax {
		fc.c.op(opI32GtS)
	} else {
		fc.c.op(opI32LtS)
	}

	fc.c.op(opSelect)
	fc.c.op(opI64ExtendI32U)
	fc.c.elseOp()
	fc.emitUnboxNumberToF64OrSlow(aReg, fc.tmpF0, slowDepth+1)
	fc.emitUnboxNumberToF64OrSlow(bReg, fc.tmpF1, slowDepth+1)
	fc.c.localGet(fc.tmpF0)
	fc.c.localGet(fc.tmpF1)

	if isMax {
		fc.c.op(opF64Max)
	} else {
		fc.c.op(opF64Min)
	}

	fc.c.localSet(fc.tmpF0)
	fc.emitBoxNumberF64(fc.tmpF0)
	fc.c.end()
}

// emitToInt32NumericOrSlow converts a numeric JSValue (int32 or bounded
// float64) into dstI32 using JS ToInt32 semantics, branching to slowDepth on
// non-numeric, NaN, ±Inf, or |d| >= bitFastF64Limit.
func (fc *funcCompiler) emitToInt32NumericOrSlow(valReg, dstI32, slowDepth uint32) {
	fc.emitIsInt(valReg)
	fc.c.ifOpen(tI32)
	fc.c.localGet(valReg)
	fc.c.op(opI32WrapI64)
	fc.c.elseOp()
	fc.emitIsFloat64(valReg)
	fc.c.op(opI32Eqz)
	fc.c.brIf(slowDepth + 1)
	fc.c.localGet(valReg)
	fc.c.u64Const(Float64TagAddend << 32)
	fc.c.op(opI64Add)
	fc.c.op(opF64ReinterpretI64)
	fc.c.localTee(fc.tmpF0)
	fc.c.op(opF64Abs)
	fc.c.f64Const(bitFastF64Limit)
	fc.c.op(opF64Lt)
	fc.c.op(opI32Eqz)
	fc.c.brIf(slowDepth + 1)
	fc.c.localGet(fc.tmpF0)
	fc.c.fc(fcI64TruncSatF64S)
	fc.c.op(opI32WrapI64)
	fc.c.end()
	fc.c.localSet(dstI32)
}

func (fc *funcCompiler) emitOuterArrayPushIntrinsic(
	prep *preparedIntrinsic,
	funcSlot, thisSlot uint32,
	hasThis bool,
	argStackBase int,
	argSlots []uint32,
	info *borrowedCallInfo,
) {
	fc.mod.useHelper(helperIntrArrPush, func() wasmFunc { return buildIntrArrPushHelper(fc.abi) })

	arg0 := fc.callArgReg(0, argSlots, info)

	fc.c.localGet(paramCtx)
	fc.emitPushThisBorrowed(thisSlot, hasThis, info)
	fc.c.localGet(arg0)
	fc.c.callHelper(helperIntrArrPush)
	fc.c.localTee(fc.tmpRes)
	fc.c.u64Const(JSUninitialized)
	fc.c.op(opI64Eq)
	fc.c.brIf(0) // -> $intr_bailout (array unmodified)

	// Fast push stored arg0 into values[count]: dup if borrowed, else transfer ownership.
	if info.argValid[0] {
		fc.emitDupIfRC(arg0)
	}

	fc.emitOuterIntrinsicFuncAndThisCleanup(funcSlot, thisSlot, hasThis, prep.deferLookup, argStackBase, info)
	fc.c.br(1) // -> $intr_done
}

func (fc *funcCompiler) emitOuterArrayPopIntrinsic(
	prep *preparedIntrinsic,
	funcSlot, thisSlot uint32,
	hasThis bool,
	argStackBase int,
	info *borrowedCallInfo,
) {
	fc.mod.useHelper(helperIntrArrPop, func() wasmFunc { return buildIntrArrPopHelper(fc.abi) })

	fc.c.localGet(paramCtx)
	fc.emitPushThisBorrowed(thisSlot, hasThis, info)
	fc.c.callHelper(helperIntrArrPop)
	fc.c.localTee(fc.tmpRes)
	fc.c.u64Const(JSUninitialized)
	fc.c.op(opI64Eq)
	fc.c.brIf(0) // -> $intr_bailout

	fc.emitOuterIntrinsicFuncAndThisCleanup(funcSlot, thisSlot, hasThis, prep.deferLookup, argStackBase, info)
	fc.c.br(1) // -> $intr_done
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
		fc.mod.useHelper(hid, func() wasmFunc { return fc.buildDirectCallFixedHelper(newArgc) })
	} else {
		fc.mod.useHelper(hid, fc.buildDirectCallVarHelper)
	}

	pushNewThis := func() {
		if argc >= 1 {
			fc.c.localGet(fc.callArgReg(0, argSlots, info))
		} else {
			fc.c.u64Const(JSUndefined)
		}
	}

	fc.emitUpdateCurPC()

	if newArgc <= 3 {
		fc.c.localGet(paramCtx)
		fc.c.localGet(fc.fnStackFrame)
		fc.c.localGet(fc.fnRT)
		fc.emitPushThisBorrowed(thisSlot, hasThis, info) // target function
		pushNewThis()

		for i := range newArgc {
			fc.c.localGet(fc.callArgReg(i+1, argSlots, info))
		}

		fc.c.callHelper(hid)
		fc.c.localTee(fc.tmpRes)
	} else {
		fc.emitAllocTempSP(newArgc)

		for i := range newArgc {
			fc.c.localGet(fc.tmpPtr)
			fc.c.localGet(fc.callArgReg(i+1, argSlots, info))
			fc.c.mem(opI64Store, 3, uint32(i)*8)
		}

		fc.c.localGet(paramCtx)
		fc.c.localGet(fc.fnStackFrame)
		fc.c.localGet(fc.fnRT)
		fc.emitPushThisBorrowed(thisSlot, hasThis, info) // target function
		pushNewThis()
		fc.c.i32Const(int32(newArgc))
		fc.c.localGet(fc.tmpPtr)
		fc.c.callHelper(hid)
		fc.c.localSet(fc.tmpRes)
		fc.emitRestoreTempSP()
		fc.c.localGet(fc.tmpRes)
	}

	fc.c.u64Const(JSUninitialized)
	fc.c.op(opI64Eq)
	fc.c.brIf(0) // -> $intr_bailout (non-callable, C function, var_refs, stack overflow)

	fc.emitInlineCallerCleanup(funcSlot, thisSlot, hasThis, prep.deferLookup, argc, argStackBase, argSlots, info)
	fc.emitCheckException(fc.tmpRes, unwindDepth, catches)
	fc.c.br(1) // -> $intr_done
}

// buildIntrArrPushHelper emits shared helper $intr_arr_push(ctx i32, thisVal i64, val i64) -> i64.
// Returns BoxInt32(newLen) on fast-path dense append (caller handles RC ownership of val),
// or JSUninitialized on any guard miss (including full capacity) with zero side effects.
func buildIntrArrPushHelper(abi *ABI) wasmFunc {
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

	c := &wasmCode{}
	c.block(tVoid) // $miss

	emitFastArrayCommonGuards(c, abi, pCtx, pThis, lPtr, lShape, lCount, lProp, lLen, true)

	// Guard count < maxFastArrayAppendIdx && count < u.array.u1.size.
	c.localGet(lCount)
	c.i32Const(maxFastArrayAppendIdx)
	c.op(opI32GeU)
	c.localGet(lCount)
	c.localGet(lPtr)
	c.mem(opI32Load, 2, abi.OffObjArraySize)
	c.op(opI32GeU)
	c.op(opI32Or)
	c.brIf(0)

	// Store val into values[count], bump count and logical prop[0].u.value.
	emitClearNumElemsUnlessNumber(c, abi, lPtr, pVal)

	c.localGet(lPtr)
	c.mem(opI32Load, 2, abi.OffObjArrayValues)
	c.localGet(lCount)
	c.i32Const(3)
	c.op(opI32Shl)
	c.op(opI32Add)
	c.localGet(pVal)
	c.mem(opI64Store, 3, 0)

	c.localGet(lCount)
	c.i32Const(1)
	c.op(opI32Add)
	c.localSet(lCount)

	c.localGet(lPtr)
	c.localGet(lCount)
	c.mem(opI32Store, 2, abi.OffObjArrayCount)

	c.localGet(lProp)
	c.localGet(lCount)
	c.op(opI64ExtendI32U)
	c.mem(opI64Store, 3, abi.OffPropValue)

	c.localGet(lCount)
	c.op(opI64ExtendI32U)
	c.op(opReturn)

	c.end() // $miss
	c.u64Const(JSUninitialized)

	return wasmFunc{
		sig:    FuncSig{Params: []ValType{I32, I64, I64}, Results: []ValType{I64}},
		locals: []byte{tI32, tI32, tI32, tI32, tI64},
		body:   c,
	}
}

// buildIntrArrPopHelper emits shared helper $intr_arr_pop(ctx i32, thisVal i64) -> i64.
// Returns the popped element (with transferred RC ownership) or JSUndefined when empty,
// or JSUninitialized on any guard miss with zero side effects.
func buildIntrArrPopHelper(abi *ABI) wasmFunc {
	const (
		pCtx   uint32 = 0
		pThis  uint32 = 1
		lPtr   uint32 = 2 // i32
		lShape uint32 = 3 // i32
		lCount uint32 = 4 // i32
		lProp  uint32 = 5 // i32
		lLen   uint32 = 6 // i64
	)

	c := &wasmCode{}
	c.block(tVoid) // $miss

	emitFastArrayCommonGuards(c, abi, pCtx, pThis, lPtr, lShape, lCount, lProp, lLen, false)

	// Empty fast array with writable length & std_array_prototype -> JSUndefined.
	c.localGet(lCount)
	c.op(opI32Eqz)
	c.ifOpen(tVoid)
	c.u64Const(JSUndefined)
	c.op(opReturn)
	c.end()

	// Non-empty dense array: decrement count, update prop[0], transfer values[count-1].
	c.localGet(lCount)
	c.i32Const(1)
	c.op(opI32Sub)
	c.localSet(lCount)

	c.localGet(lPtr)
	c.localGet(lCount)
	c.mem(opI32Store, 2, abi.OffObjArrayCount)

	c.localGet(lProp)
	c.localGet(lCount)
	c.op(opI64ExtendI32U)
	c.mem(opI64Store, 3, abi.OffPropValue)

	c.localGet(lPtr)
	c.mem(opI32Load, 2, abi.OffObjArrayValues)
	c.localGet(lCount)
	c.i32Const(3)
	c.op(opI32Shl)
	c.op(opI32Add)
	c.mem(opI64Load, 3, 0)
	c.op(opReturn)

	c.end() // $miss
	c.u64Const(JSUninitialized)

	return wasmFunc{
		sig:    FuncSig{Params: []ValType{I32, I64}, Results: []ValType{I64}},
		locals: []byte{tI32, tI32, tI32, tI32, tI64},
		body:   c,
	}
}

// emitFastArrayCommonGuards validates that pThis is a dense fast JS_CLASS_ARRAY
// with standard Array.prototype, writable `length`, and boxed int32 `length == count`,
// branching to label 0 ($miss) otherwise.
func emitFastArrayCommonGuards(
	c *wasmCode,
	abi *ABI,
	pCtx, pThis, lPtr, lShape, lCount, lProp, lLen uint32,
	requireExtensible bool,
) {
	// 1. JS_TAG_OBJECT.
	c.localGet(pThis)
	c.u64Const(ObjectTagThreshold)
	c.op(opI64LtU)
	c.brIf(0)

	// 2. class_id == JS_CLASS_ARRAY.
	c.localGet(pThis)
	c.op(opI32WrapI64)
	c.localTee(lPtr)
	c.mem(opI32Load16U, 1, abi.OffObjClassID)
	c.i32Const(int32(abi.ClassArray))
	c.op(opI32Ne)
	c.brIf(0)

	// 3. fast_array == 1 (and extensible == 1 for push).
	c.localGet(lPtr)
	c.mem(opI32Load8U, 0, abi.OffObjFastArrayByte)
	c.i32Const(int32(abi.MaskObjFastArray))
	c.op(opI32And)
	c.op(opI32Eqz)
	c.brIf(0)

	if requireExtensible {
		c.localGet(lPtr)
		c.mem(opI32Load8U, 0, abi.OffObjExtensibleByte)
		c.i32Const(int32(abi.MaskObjExtensible))
		c.op(opI32And)
		c.op(opI32Eqz)
		c.brIf(0)
	}

	// 4. ctx->std_array_prototype == 1.
	c.localGet(pCtx)
	c.mem(opI32Load8U, 0, abi.OffCtxStdArrayProtoByte)
	c.i32Const(int32(abi.MaskCtxStdArrayProto))
	c.op(opI32And)
	c.op(opI32Eqz)
	c.brIf(0)

	// 5. shape->proto == JS_VALUE_GET_OBJ(ctx->class_proto[JS_CLASS_ARRAY]).
	c.localGet(lPtr)
	c.mem(opI32Load, 2, abi.OffObjShape)
	c.localTee(lShape)
	c.mem(opI32Load, 2, abi.OffShapeProto)
	c.localGet(pCtx)
	c.mem(opI32Load, 2, abi.OffCtxClassProto)
	c.mem(opI32Load, 2, abi.ClassArray*8)
	c.op(opI32Ne)
	c.brIf(0)

	// 6. get_shape_prop(shape)[0].flags & JS_PROP_WRITABLE (writable `length`).
	c.localGet(lShape)
	c.localGet(lShape)
	c.mem(opI32Load, 2, abi.OffShapeProto-20) // prop_hash_mask
	c.i32Const(1)
	c.op(opI32Add)
	c.i32Const(2)
	c.op(opI32Shl)
	c.op(opI32Add)
	c.mem(opI32Load, 2, abi.OffShapeID+4) // prop[0] word 0 (hash_next:26 | flags:6)
	c.i32Const(jsPropWritableMask)
	c.op(opI32And)
	c.op(opI32Eqz)
	c.brIf(0)

	// 7. prop[0].u.value is JS_TAG_INT and equals u.array.count (no holes / extended length).
	c.localGet(lPtr)
	c.mem(opI32Load, 2, abi.OffObjProp)
	c.localTee(lProp)
	c.mem(opI64Load, 3, abi.OffPropValue)
	c.localTee(lLen)
	c.u64Const(1 << 32)
	c.op(opI64GeU)
	c.brIf(0)

	c.localGet(lPtr)
	c.mem(opI32Load, 2, abi.OffObjArrayCount)
	c.localTee(lCount)
	c.localGet(lLen)
	c.op(opI32WrapI64)
	c.op(opI32Ne)
	c.brIf(0)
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
		fc.mod.useRT(rtGetFieldIC)

		if info.hasThis {
			if !info.thisSrc.isThis || fc.fn.Strict {
				fc.c.localGet(paramCtx)
				fc.c.localGet(info.thisSrc.localReg)
			} else {
				fc.mod.useRT(rtPushThis)
				fc.c.localGet(paramThisVal)
				fc.c.u64Const(ObjectTagThreshold)
				fc.c.op(opI64LtU)
				fc.c.ifOpen(tVoid)
				fc.pushFrame(ctrlIf, -1)
				fc.c.localGet(paramCtx)
				fc.c.localGet(paramThisVal)
				fc.c.callRT(rtPushThis)
				fc.c.localTee(fc.tmpRes)
				fc.c.localSet(thisSlot)
				fc.emitCheckException(fc.tmpRes, d, catches)
				fc.popFrame()
				fc.c.end()

				fc.c.localGet(paramCtx)
				fc.c.localGet(paramThisVal)
				fc.c.localGet(thisSlot)
				fc.c.localGet(paramThisVal)
				fc.c.u64Const(ObjectTagThreshold)
				fc.c.op(opI64GeU)
				fc.c.op(opSelect)
			}
		} else {
			fc.c.localGet(paramCtx)
			fc.c.localGet(thisSlot)
		}

		fc.emitLoadAtom(lkCI)
		fc.emitICPtr(lkCI)
		fc.c.callRT(rtGetFieldIC)
		fc.c.localTee(fc.tmpRes)
		fc.c.localSet(funcSlot)
		fc.emitCheckException(fc.tmpRes, d, catches)

	case InlineGlobalFunc:
		fc.emitUpdateCurPC()
		fc.mod.useRT(rtGetVarIC)
		fc.c.localGet(paramCtx)
		fc.emitLoadAtom(lkCI)

		if lkCI.inst.Op == qjsbc.OpGetVarUndef {
			fc.c.i32Const(1)
		} else {
			fc.c.i32Const(0)
		}

		fc.emitICPtr(lkCI)
		fc.c.callRT(rtGetVarIC)
		fc.c.localTee(fc.tmpRes)
		fc.c.localSet(funcSlot)
		fc.emitCheckException(fc.tmpRes, d, catches)
	}

	fc.curPC = savedPC
	fc.curUnwindTypes = savedUnwind
}

// prepareInlineIntrinsics validates verified Math.* and Array.{push,pop}
// intrinsic calls inside an inlined callee, marking deferrable lookups in
// prep.nestedSkipLkup.
func prepareInlineIntrinsics(prep *preparedInline, fb *SpecFeedback, abi *ABI) {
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
			t.ExpectedFunc < ObjectTagThreshold || t.ExpectedCFunc == 0 {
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
		if t.ShapeID == StringICShapeID {
			fc.c.localGet(s[base])
			fc.c.i64Const(32)
			fc.c.op(opI64ShrU)
			fc.c.op(opI32WrapI64)
			fc.c.i32Const(TagString)
			fc.c.op(opI32Ne)
			fc.c.brIf(abort)
		} else {
			em.emitNestedObjShapeGuard(s[base], fc.tmpPtr, t.ShapeID, abort)
		}

		fc.c.localGet(fc.fnRT)
		fc.c.mem(opI32Load, 2, fc.abi.OffRTProtoEpoch)
		fc.c.i32Const(int32(t.ProtoEpoch))
		fc.c.op(opI32Ne)
		fc.c.brIf(abort)

		fc.c.i32Const(int32(t.HolderPtr))
		fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
		fc.c.mem(opI64Load, 3, t.SlotOffset+fc.abi.OffPropValue)
		fc.c.localSet(fc.tmpA)
		fc.emitVerifyCFuncIdentity(fc.tmpA, t.ExpectedFunc, t.ExpectedCFunc, abort)

	case InlineOwnMethod:
		em.emitNestedObjShapeGuard(s[base], fc.tmpPtr, t.ShapeID, abort)

		fc.c.localGet(fc.tmpPtr)
		fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
		fc.c.mem(opI64Load, 3, t.SlotOffset+fc.abi.OffPropValue)
		fc.c.localSet(fc.tmpA)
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
		fc.c.br(em.frameDepth(ctrlInlineExit, -1))

		return
	}

	fc.c.localGet(fc.tmpRes)
	fc.c.localSet(s[base])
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
	fc.c.localSet(fc.tmpF0)

	isTail := ci.inst.Op == qjsbc.OpTailCall || ci.inst.Op == qjsbc.OpTailCallMethod
	if !isTail && len(em.stackF64) > base && em.inlineSlotFeedsFloatOp(base) {
		for k := base; k < d; k++ {
			if k < len(em.slotIsF64) {
				em.slotIsF64[k] = false
			}

			fc.emitFreeIfRC(s[k])
			em.clearSlot(s[k])
		}

		fc.c.localGet(fc.tmpF0)
		fc.c.localSet(em.stackF64[base])
		em.slotIsF64[base] = true

		return
	}

	fc.emitBoxNumberF64(fc.tmpF0)
	fc.c.localSet(fc.tmpRes)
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
	fc.c.localSet(fc.tmpF0)

	if t.Kind == IntrinsicCFuncFFF {
		em.emitPushSlotAsF64(argBase + 1)
		fc.c.localSet(fc.tmpF1)
	}

	fc.c.localGet(fc.tmpF0)

	if t.Kind == IntrinsicCFuncFFF {
		fc.c.localGet(fc.tmpF1)
	}

	fc.emitCallCFuncF64(t)
	fc.c.localSet(fc.tmpF0)

	isTail := ci.inst.Op == qjsbc.OpTailCall || ci.inst.Op == qjsbc.OpTailCallMethod
	if !isTail && len(em.stackF64) > base && em.inlineSlotFeedsFloatOp(base) {
		for k := base; k < d; k++ {
			if k < len(em.slotIsF64) {
				em.slotIsF64[k] = false
			}

			fc.emitFreeIfRC(s[k])
			em.clearSlot(s[k])
		}

		fc.c.localGet(fc.tmpF0)
		fc.c.localSet(em.stackF64[base])
		em.slotIsF64[base] = true

		return
	}

	fc.emitBoxNumberF64(fc.tmpF0)
	fc.c.localSet(fc.tmpRes)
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
		fc.c.localGet(fc.tmpI0)
		fc.c.localGet(fc.tmpI1)
		fc.c.op(opI32Mul)
		fc.c.op(opI64ExtendI32U)
		fc.c.localSet(fc.tmpRes)
	case em.slotIsF64[argBase] || em.slotIsF64[argBase+1]:
		em.emitPushSlotAsF64(argBase)
		fc.c.localSet(fc.tmpF0)
		em.emitPushSlotAsF64(argBase + 1)
		fc.c.localSet(fc.tmpF1)
		fc.c.localGet(fc.tmpF0)
		fc.c.localGet(fc.tmpF1)

		if t.Kind == IntrinsicMathMax {
			fc.c.op(opF64Max)
		} else {
			fc.c.op(opF64Min)
		}

		fc.c.localSet(fc.tmpF0)
		fc.emitBoxNumberF64(fc.tmpF0)
		fc.c.localSet(fc.tmpRes)
	default:
		fc.emitMathMinMaxValue(s[argBase], s[argBase+1], t.Kind == IntrinsicMathMax, abort)
		fc.c.localSet(fc.tmpRes)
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
	fc.mod.useHelper(helperIntrArrPush, func() wasmFunc { return buildIntrArrPushHelper(fc.abi) })

	fc.c.localGet(paramCtx)
	fc.c.localGet(s[base])
	fc.c.localGet(s[argBase])
	fc.c.callHelper(helperIntrArrPush)
	fc.c.localTee(fc.tmpRes)
	fc.c.u64Const(JSUninitialized)
	fc.c.op(opI64Eq)
	fc.c.brIf(abort)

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

	fc.mod.useHelper(helperIntrArrPop, func() wasmFunc { return buildIntrArrPopHelper(fc.abi) })

	fc.c.localGet(paramCtx)
	fc.c.localGet(s[base])
	fc.c.callHelper(helperIntrArrPop)
	fc.c.localTee(fc.tmpRes)
	fc.c.u64Const(JSUninitialized)
	fc.c.op(opI64Eq)
	fc.c.brIf(abort)

	em.emitFinishInlineIntrinsicCall(ci, base, d)
}

// emitStringCharCodeAtCore lowers String.prototype.charCodeAt(idx) inline for
// flat JS_STRING_KIND_NORMAL strings (both 8-bit Latin-1 and 16-bit UTF-16) and
// int32 indices. Non-string receivers, ropes, slices, indirects, and non-int32
// indices branch cleanly to bailDepth; out-of-bounds int32 indices return NaN.
// Leaves the boxed result in fc.tmpRes.
func (fc *funcCompiler) emitStringCharCodeAtCore(thisReg, argReg, bailDepth uint32) {
	// Verify flat JS_TAG_STRING (ropes bail cleanly to js_string_charCodeAt).
	fc.c.localGet(thisReg)
	fc.c.i64Const(32)
	fc.c.op(opI64ShrU)
	fc.c.op(opI32WrapI64)
	fc.c.i32Const(TagString)
	fc.c.op(opI32Ne)
	fc.c.brIf(bailDepth)

	// Verify arg0 is int32 (preserves ToIntegerOrInfinity / valueOf on non-int32).
	fc.c.localGet(argReg)
	fc.c.u64Const(1 << 32)
	fc.c.op(opI64GeU)
	fc.c.brIf(bailDepth)

	// Verify JS_STRING_KIND_NORMAL (kind == 0; slices/indirects bail to C).
	fc.c.localGet(thisReg)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(fc.tmpPtr)
	fc.c.mem(opI32Load8U, 0, fc.abi.OffStrKindByte)
	fc.c.i32Const(int32(fc.abi.MaskStrKind))
	fc.c.op(opI32And)
	fc.c.brIf(bailDepth)

	// Load string length into tmpI1.
	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffStrLen)

	if fc.abi.StrLenShift != 0 {
		fc.c.i32Const(int32(fc.abi.StrLenShift))
		fc.c.op(opI32ShrU)
	}

	if fc.abi.StrLenMask != 0xffffffff {
		fc.c.i32Const(int32(fc.abi.StrLenMask))
		fc.c.op(opI32And)
	}

	fc.c.localSet(fc.tmpI1)

	// Bounds check: unsigned(idx) >= len catches both idx < 0 and idx >= len.
	fc.c.localGet(argReg)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(fc.tmpI0)
	fc.c.localGet(fc.tmpI1)
	fc.c.op(opI32GeU)
	fc.c.ifOpen(tI64)

	// Out-of-bounds -> NaN (NaN-boxed float64).
	fc.c.f64Const(math.NaN())
	fc.c.localSet(fc.tmpF0)
	fc.emitBoxF64ToJSValue(fc.tmpF0)

	fc.c.elseOp()

	// Check is_wide_char bit: 0 -> 8-bit load8_u, != 0 -> 16-bit load16_u.
	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI32Load8U, 0, fc.abi.OffStrIsWideByte)
	fc.c.i32Const(int32(fc.abi.MaskStrIsWide))
	fc.c.op(opI32And)
	fc.c.ifOpen(tI32)

	// 16-bit UTF-16 code unit at tmpPtr + OffStrBuf8 + (idx << 1).
	fc.c.localGet(fc.tmpPtr)
	fc.c.localGet(fc.tmpI0)
	fc.c.i32Const(1)
	fc.c.op(opI32Shl)
	fc.c.op(opI32Add)
	fc.c.mem(opI32Load16U, 1, fc.abi.OffStrBuf8)

	fc.c.elseOp()

	// 8-bit Latin-1 byte at tmpPtr + OffStrBuf8 + idx.
	fc.c.localGet(fc.tmpPtr)
	fc.c.localGet(fc.tmpI0)
	fc.c.op(opI32Add)
	fc.c.mem(opI32Load8U, 0, fc.abi.OffStrBuf8)

	fc.c.end()

	fc.c.op(opI64ExtendI32U)

	fc.c.end()
	fc.c.localSet(fc.tmpRes)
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
		fc.c.br(0) // -> $intr_bailout

		return
	}

	fc.emitPushThisBorrowed(thisSlot, hasThis, info)
	fc.c.localSet(fc.tmpB)

	argReg := fc.callArgReg(0, argSlots, info)
	fc.emitStringCharCodeAtCore(fc.tmpB, argReg, 0)

	fc.emitOuterIntrinsicFuncAndThisCleanup(funcSlot, thisSlot, hasThis, prep.deferLookup, argStackBase, info)
	fc.c.br(1) // -> $intr_done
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
