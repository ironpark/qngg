package baseline

import (
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
)

// borrowedUnaryInfo describes a borrowed non-captured local/arg operand for a
// unary consumer (OpIfTrue, OpIfFalse, OpLnot, OpIsUndefined, OpIsNull,
// OpIsUndefinedOrNull).
type borrowedUnaryInfo struct {
	valid bool
	reg   uint32
}

// borrowedBinaryInfo describes independently borrowed non-captured local/arg
// operands for binary arithmetic, bitwise, comparison, or array-index ops.
// For OpGetArrayEl / OpPutArrayEl, B holds the borrowed index key while
// borrowedObjs holds the borrowed receiver object.
type borrowedBinaryInfo struct {
	hasA bool
	regA uint32
	hasB bool
	regB uint32
}

// blockBorrowPlan holds all intra-block borrowed-operand matches for one basic
// block so OpGetLoc/OpGetArg/OpPushThis loads skip redundant dup/free RMWs.
type blockBorrowPlan struct {
	skipPush      map[int]bool
	borrowedObjs  map[int]borrowedSource
	borrowedCalls map[int]borrowedCallInfo
	borrowedUnary map[int]borrowedUnaryInfo
	borrowedBin   map[int]borrowedBinaryInfo
}

func (p *blockBorrowPlan) ensure() {
	if p.skipPush == nil {
		p.skipPush = make(map[int]bool)
		p.borrowedObjs = make(map[int]borrowedSource)
		p.borrowedCalls = make(map[int]borrowedCallInfo)
		p.borrowedUnary = make(map[int]borrowedUnaryInfo)
		p.borrowedBin = make(map[int]borrowedBinaryInfo)
	}
}

func (fc *funcCompiler) findBorrowedUnaryOrBin(
	b *cfgBlock,
	start, slotD int,
	isArg bool,
	idx int,
) (consumer int, kind uint8, ok bool) {
	// kind: 1 = unary, 2 = binary A (LHS), 3 = binary B (RHS / array key).
	for k := start + 1; k < b.end; k++ {
		ck := &fc.cfg.insts[k]
		delta := ck.depth - slotD

		if cKind, matched := fc.matchUnaryOrBinConsumer(ck, delta); matched {
			return k, cKind, true
		}

		if isWriteToLocal(ck.inst, isArg, idx) || isUnsafeBorrowBarrier(ck.inst.Op) {
			return -1, 0, false
		}

		pop, _, err := opStackDelta(ck.inst, ck.depth, ck.catches)
		if err != nil || ck.depth-pop <= slotD {
			return -1, 0, false
		}
	}

	return -1, 0, false
}

func (fc *funcCompiler) matchUnaryOrBinConsumer(ck *cfgInst, delta int) (uint8, bool) {
	switch ck.inst.Op {
	case qjsbc.OpIfTrue, qjsbc.OpIfFalse, qjsbc.OpLnot,
		qjsbc.OpIsUndefined, qjsbc.OpIsNull, qjsbc.OpIsUndefinedOrNull,
		qjsbc.OpInc, qjsbc.OpDec, qjsbc.OpPostInc, qjsbc.OpPostDec,
		qjsbc.OpNeg, qjsbc.OpPlus, qjsbc.OpNot:
		if delta == 1 {
			return 1, true
		}
	case qjsbc.OpAdd, qjsbc.OpSub, qjsbc.OpMul, qjsbc.OpDiv, qjsbc.OpMod,
		qjsbc.OpShl, qjsbc.OpSar, qjsbc.OpShr, qjsbc.OpAnd, qjsbc.OpXor, qjsbc.OpOr,
		qjsbc.OpLt, qjsbc.OpLte, qjsbc.OpGt, qjsbc.OpGte,
		qjsbc.OpEq, qjsbc.OpNeq, qjsbc.OpStrictEq, qjsbc.OpStrictNeq:
		if delta == 2 {
			return 2, true
		}

		if delta == 1 {
			return 3, true
		}
	case qjsbc.OpInstanceof:
		if fc.icFastEnabled(ck) {
			if delta == 2 {
				return 2, true
			}

			if delta == 1 {
				return 3, true
			}
		}
	case qjsbc.OpGetArrayEl:
		if delta == 1 && fc.opt.EnableArrayFastPath {
			return 3, true
		}
	case qjsbc.OpPutArrayEl:
		if delta == 2 && fc.opt.EnableArrayFastPath {
			return 3, true
		}
	}

	return 0, false
}

// findBorrowedCallFunc matches a non-captured OpGetLoc/OpGetArg pushed at start
// (slotD) consumed as the callee function of a direct OpCall/OpTailCall.
func (fc *funcCompiler) findBorrowedCallFunc(
	b *cfgBlock,
	start, slotD int,
	isArg bool,
	idx int,
) (int, bool) {
	if !fc.directCallEnabled() {
		return -1, false
	}

	for k := start + 1; k < b.end; k++ {
		ck := &fc.cfg.insts[k]
		if ck.inst.Op == qjsbc.OpCall || ck.inst.Op == qjsbc.OpTailCall {
			argc := int(ck.inst.A)
			if ck.depth-argc-1 == slotD {
				return k, true
			}
		}

		if isWriteToLocal(ck.inst, isArg, idx) || isUnsafeBorrowBarrier(ck.inst.Op) {
			return -1, false
		}

		pop, _, err := opStackDelta(ck.inst, ck.depth, ck.catches)
		if err != nil || ck.depth-pop <= slotD {
			return -1, false
		}
	}

	return -1, false
}

// emitMaterializeBorrowedSlot copies reg into stackSlot[slot] and increments
// its refcount if needed before calling a consuming C runtime helper.
func (fc *funcCompiler) emitMaterializeBorrowedSlot(slot int, reg uint32) {
	fc.c.localGet(reg)
	fc.c.localSet(fc.stackSlot[slot])
	fc.emitDupIfRC(fc.stackSlot[slot])
}

// emitToBoolBorrowed converts a borrowed JSValue in valLocal to i32 (0 or 1)
// on the Wasm stack without freeing valLocal (duping only on the rare C slow path).
func (fc *funcCompiler) emitToBoolBorrowed(valLocal uint32) {
	// Fast path 1: int / bool / null / undefined (tag <= JS_TAG_UNDEFINED -> u64 < 4<<32).
	fc.c.localGet(valLocal)
	fc.c.u64Const(4 << 32)
	fc.c.op(opI64LtU)
	fc.c.ifOpen(tI32)
	fc.c.localGet(valLocal)
	fc.c.op(opI32WrapI64)
	fc.c.i32Const(0)
	fc.c.op(opI32Ne)
	fc.c.elseOp()
	// Fast path 2: JS_TAG_OBJECT is always truthy (zero refcount traffic!).
	fc.c.localGet(valLocal)
	fc.c.u64Const(rtabi.ObjectTagThreshold)
	fc.c.op(opI64GeU)
	fc.c.ifOpen(tI32)
	fc.c.i32Const(1)
	fc.c.elseOp()
	// Fast path 3: float64 (truthy iff d == d && d != 0.0).
	fc.emitIsFloat64(valLocal)
	fc.c.ifOpen(tI32)
	fc.c.localGet(valLocal)
	fc.c.u64Const(rtabi.Float64TagAddend << 32)
	fc.c.op(opI64Add)
	fc.c.op(opF64ReinterpretI64)
	fc.c.localTee(fc.tmpF0)
	fc.c.localGet(fc.tmpF0)
	fc.c.op(opF64Eq)
	fc.c.localGet(fc.tmpF0)
	fc.c.f64Const(0)
	fc.c.op(opF64Ne)
	fc.c.op(opI32And)
	fc.c.elseOp()
	// Slow path (string/symbol/bigint): dup before qjs_rt_to_bool consumes it.
	fc.c.localGet(valLocal)
	fc.c.localSet(fc.tmpA)
	fc.emitDupIfRC(fc.tmpA)
	fc.mod.useRT(rtabi.ToBool)
	fc.c.localGet(paramCtx)
	fc.c.localGet(fc.tmpA)
	fc.c.callRT(rtabi.ToBool)
	fc.c.end()
	fc.c.end()
	fc.c.end()
}
