package baseline

import "github.com/ironpark/qngg/aot/internal/rtabi"

// Typed stack and unboxed local codegen helpers used by compile.go, ops.go,
// ops_arith.go, array.go, ic.go, and call.go.

func (fc *funcCompiler) inType(slot int) valType {
	if slot >= 0 && slot < len(fc.curInTypes) {
		return fc.curInTypes[slot]
	}

	return vtAny
}

func (fc *funcCompiler) outType(slot int) valType {
	if slot >= 0 && slot < len(fc.curOutTypes) {
		return fc.curOutTypes[slot]
	}

	return vtAny
}

func (fc *funcCompiler) varRepOf(idx int) localRep {
	if fc.types != nil && idx >= 0 && idx < len(fc.types.varRep) {
		return fc.types.varRep[idx]
	}

	return repAny
}

// emitPushStackF64 pushes the unboxed Wasm f64 value of stack slot onto the
// Wasm stack. Caller guarantees typ.isNum().
func (fc *funcCompiler) emitPushStackF64(slot int, typ valType) {
	if typ.isUnboxedI32() {
		fc.c.localGet(fc.stackI32[slot])
		fc.c.op(opF64ConvertI32S)

		return
	}

	fc.c.localGet(fc.stackF64[slot])
}

// emitPushStackBoxed pushes the NaN-boxed i64 JSValue of stack slot onto the
// Wasm stack without mutating stackSlot[slot].
func (fc *funcCompiler) emitPushStackBoxed(slot int, typ valType) {
	switch {
	case typ.isUnboxedI32():
		fc.c.localGet(fc.stackI32[slot])
		fc.c.op(opI64ExtendI32U)
	case typ.isUnboxedF64():
		fc.emitBoxNumberF64(fc.stackF64[slot])
	default:
		fc.c.localGet(fc.stackSlot[slot])
	}
}

// emitEnsureStackBoxed materializes an unboxed stack slot into stackSlot[slot]
// as a NaN-boxed i64 JSValue. No-op if typ is already boxed.
func (fc *funcCompiler) emitEnsureStackBoxed(slot int, typ valType) {
	if typ.isBoxed() {
		return
	}

	fc.emitPushStackBoxed(slot, typ)
	fc.c.localSet(fc.stackSlot[slot])
}

// emitEnsureRangeBoxed ensures stack slots [from..to) are materialized in stackSlot.
func (fc *funcCompiler) emitEnsureRangeBoxed(from, to int) {
	for s := from; s < to; s++ {
		fc.emitEnsureStackBoxed(s, fc.inType(s))
	}
}

// emitUnboxKnownNumberToF64 unboxes a guaranteed-numeric JSValue (JS_TAG_INT or
// JS_TAG_FLOAT64) in srcI64 into dstF64.
func (fc *funcCompiler) emitUnboxKnownNumberToF64(srcI64, dstF64 uint32) {
	fc.emitIsInt(srcI64)
	fc.c.ifOpen(tF64)
	fc.c.localGet(srcI64)
	fc.c.op(opI32WrapI64)
	fc.c.op(opF64ConvertI32S)
	fc.c.elseOp()
	fc.c.localGet(srcI64)
	fc.c.u64Const(rtabi.Float64TagAddend << 32)
	fc.c.op(opI64Add)
	fc.c.op(opF64ReinterpretI64)
	fc.c.end()
	fc.c.localSet(dstF64)
}

// needsStackCoercion reports whether transitioning stack slots from fromTypes
// to toTypes requires any representation conversion.
func needsStackCoercion(fromTypes, toTypes []valType) bool {
	n := min(len(fromTypes), len(toTypes))
	for s := range n {
		if slotNeedsCoercion(fromTypes[s], toTypes[s]) {
			return true
		}
	}

	return false
}

func slotNeedsCoercion(from, to valType) bool {
	if from == to || from == vtBot || to == vtBot {
		return false
	}

	if from.isUnboxedF64() && to.isUnboxedF64() {
		return false
	}

	if from.isBoxed() && to.isBoxed() {
		return false
	}

	return true
}

// emitCoerceStack widens live stack slots from fromTypes to toTypes across a
// CFG or exception-catch edge.
func (fc *funcCompiler) emitCoerceStack(fromTypes, toTypes []valType) {
	n := min(len(fromTypes), len(toTypes))
	for s := range n {
		f, t := fromTypes[s], toTypes[s]
		if !slotNeedsCoercion(f, t) {
			continue
		}

		switch {
		case f.isUnboxedI32() && t.isUnboxedF64():
			fc.c.localGet(fc.stackI32[s])
			fc.c.op(opF64ConvertI32S)
			fc.c.localSet(fc.stackF64[s])
		case f.isUnboxedI32() && t.isBoxed():
			fc.c.localGet(fc.stackI32[s])
			fc.c.op(opI64ExtendI32U)
			fc.c.localSet(fc.stackSlot[s])
		case f.isUnboxedF64() && t.isBoxed():
			fc.emitBoxNumberF64(fc.stackF64[s])
			fc.c.localSet(fc.stackSlot[s])
		}
	}
}

// emitClearUnboxedStackSlots overwrites stackSlot[s] with JSUndefined for any
// live unboxed slot s < depth right before branching to $unwind_fn or
// $return_epilogue so emitStackWaterfall never sees a stale pointer in stackSlot.
func (fc *funcCompiler) emitClearUnboxedStackSlots(depth int, slotTypes []valType) {
	n := min(depth, len(slotTypes))
	for s := range n {
		if !slotTypes[s].isBoxed() {
			fc.c.u64Const(rtabi.JSUndefined)
			fc.c.localSet(fc.stackSlot[s])
		}
	}
}

// emitCopyStackSlot copies stack slot src to dst according to typ.
func (fc *funcCompiler) emitCopyStackSlot(src, dst int, typ valType) {
	switch {
	case typ.isUnboxedI32():
		fc.c.localGet(fc.stackI32[src])
		fc.c.localSet(fc.stackI32[dst])
	case typ.isUnboxedF64():
		fc.c.localGet(fc.stackF64[src])
		fc.c.localSet(fc.stackF64[dst])
	default:
		fc.c.localGet(fc.stackSlot[src])
		fc.c.localSet(fc.stackSlot[dst])
	}
}

// emitDupStackSlot copies stack slot src to dst and increments refcount iff typ == vtAny.
func (fc *funcCompiler) emitDupStackSlot(src, dst int, typ valType) {
	fc.emitCopyStackSlot(src, dst, typ)

	if typ == vtAny {
		fc.emitDupIfRC(fc.stackSlot[dst])
	}
}

// emitFreeStackSlot frees stack slot iff typ == vtAny.
func (fc *funcCompiler) emitFreeStackSlot(slot int, typ valType) {
	if typ == vtAny {
		fc.emitFreeIfRC(fc.stackSlot[slot])
	}
}

func (fc *funcCompiler) emitSaveStackToTmp(slot int, typ valType, tmpIdx int) {
	switch {
	case typ.isUnboxedI32():
		fc.c.localGet(fc.stackI32[slot])

		if tmpIdx == 0 {
			fc.c.localSet(fc.tmpI0)
		} else {
			fc.c.localSet(fc.tmpI1)
		}
	case typ.isUnboxedF64():
		fc.c.localGet(fc.stackF64[slot])

		if tmpIdx == 0 {
			fc.c.localSet(fc.tmpF0)
		} else {
			fc.c.localSet(fc.tmpF1)
		}
	default:
		fc.c.localGet(fc.stackSlot[slot])

		if tmpIdx == 0 {
			fc.c.localSet(fc.tmpA)
		} else {
			fc.c.localSet(fc.tmpB)
		}
	}
}

func (fc *funcCompiler) emitLoadTmpToStack(dst int, typ valType, tmpIdx int) {
	switch {
	case typ.isUnboxedI32():
		if tmpIdx == 0 {
			fc.c.localGet(fc.tmpI0)
		} else {
			fc.c.localGet(fc.tmpI1)
		}

		fc.c.localSet(fc.stackI32[dst])
	case typ.isUnboxedF64():
		if tmpIdx == 0 {
			fc.c.localGet(fc.tmpF0)
		} else {
			fc.c.localGet(fc.tmpF1)
		}

		fc.c.localSet(fc.stackF64[dst])
	default:
		if tmpIdx == 0 {
			fc.c.localGet(fc.tmpA)
		} else {
			fc.c.localGet(fc.tmpB)
		}

		fc.c.localSet(fc.stackSlot[dst])
	}
}
