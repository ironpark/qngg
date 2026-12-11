package rtabi

// Capability predicates: each reports whether the QuickJS-NG layout in a
// provides the offsets a code generator needs for one inline fast path.

// HasContiguousTypedArrays reports whether the typed array class IDs are
// consecutive from JS_CLASS_UINT8C_ARRAY to JS_CLASS_FLOAT64_ARRAY.
func (a *ABI) HasContiguousTypedArrays() bool {
	base := a.ClassUint8CArray

	return base != 0 &&
		a.ClassInt8Array == base+1 &&
		a.ClassUint8Array == base+2 &&
		a.ClassInt16Array == base+3 &&
		a.ClassUint16Array == base+4 &&
		a.ClassInt32Array == base+5 &&
		a.ClassUint32Array == base+6 &&
		a.ClassBigInt64Array == base+7 &&
		a.ClassBigUint64Array == base+8 &&
		a.ClassFloat16Array == base+9 &&
		a.ClassFloat32Array == base+10 &&
		a.ClassFloat64Array == base+11
}

// HasInlineStackCheck reports whether the stack limit can be checked inline.
func (a *ABI) HasInlineStackCheck() bool {
	return a.OffCtxRuntime != 0 && a.OffRTStackLimit != 0
}

// HasDirectCall reports whether the layout supports direct AOT->AOT calls
// through call_indirect with an inline JSStackFrame.
func (a *ABI) HasDirectCall() bool {
	return a.OffRTCurStackFrame != 0 &&
		a.OffRTStackLimit != 0 &&
		a.OffRTAOTNewTarget != 0 &&
		a.OffObjFuncBytecode != 0 &&
		a.OffFuncBCAOTSlot != 0 &&
		a.OffFuncBCAOTIC != 0 &&
		a.OffFuncBCRealm != 0 &&
		a.OffFuncBCVarRefCount != 0 &&
		a.OffFuncBCByteCodeBuf != 0 &&
		a.MaskFuncBCIsStrict != 0 &&
		a.SizeofStackFrame >= 32 &&
		a.OffStackFrameCurFunc != 0 &&
		a.OffStackFrameArgBuf != 0 &&
		a.OffStackFrameArgCount != 0 &&
		a.OffStackFrameCurPC != 0 &&
		a.MaskStackFrameIsStrict != 0 &&
		a.ClassBytecodeFunction != 0
}

// HasPackedStackFrameLayout reports whether abi's JSStackFrame fields sit at
// standard aligned non-overlapping positions within 8-byte words so we can
// initialize the entire struct with one i64.store per 8-byte word (zero
// overlapping partial writes and zero branches).
func (a *ABI) HasPackedStackFrameLayout() bool {
	if a.SizeofStackFrame == 0 || a.SizeofStackFrame%8 != 0 {
		return false
	}

	inRange := func(off, size uint32) bool {
		return off+size <= a.SizeofStackFrame && (off/8) == ((off+size-1)/8)
	}

	if !inRange(a.OffStackFramePrevFrame, 4) ||
		!inRange(a.OffStackFrameCurFunc, 8) ||
		a.OffStackFrameCurFunc%8 != 0 ||
		!inRange(a.OffStackFrameArgBuf, 4) ||
		!inRange(a.OffStackFrameCurPC, 4) ||
		!inRange(a.OffStackFrameArgCount, 2) ||
		!inRange(a.OffStackFrameIsStrictByte, 1) {
		return false
	}

	// Verify none of the fields overlap each other.
	type span struct{ off, size uint32 }

	spans := []span{
		{a.OffStackFramePrevFrame, 4},
		{a.OffStackFrameCurFunc, 8},
		{a.OffStackFrameArgBuf, 4},
		{a.OffStackFrameCurPC, 4},
		{a.OffStackFrameArgCount, 2},
		{a.OffStackFrameIsStrictByte, 1},
	}

	for i := range spans {
		for j := i + 1; j < len(spans); j++ {
			a0, a1 := spans[i].off, spans[i].off+spans[i].size
			b0, b1 := spans[j].off, spans[j].off+spans[j].size

			if a0 < b1 && b0 < a1 {
				return false
			}
		}
	}

	return true
}

// HasPropIC reports whether the layout supports inline property IC guards
// on the 64-byte QJSAOTPropIC entries.
func (a *ABI) HasPropIC() bool {
	return a.SizeofPropIC == PropICSize &&
		a.OffShapeID != 0 &&
		a.OffRTProtoEpoch != 0
}

// HasGlobalIC reports whether the layout supports inline global variable IC
// guards.
func (a *ABI) HasGlobalIC() bool {
	return a.HasPropIC() &&
		a.OffCtxGlobalObj != 0 &&
		a.OffCtxGlobalVarObj != 0
}

// HasIntrinsicGuards reports whether the layout supports the guards of the
// inlined builtin intrinsics.
func (a *ABI) HasIntrinsicGuards() bool {
	return a.ClassBytecodeFunction > 0 &&
		a.OffObjClassID != 0 &&
		a.OffObjFuncBytecode != 0 &&
		a.OffRTProtoEpoch != 0
}

// HasFastArrayIntrinsic reports whether the layout supports the inline
// Array.prototype.push/pop intrinsics.
func (a *ABI) HasFastArrayIntrinsic() bool {
	return a.HasIntrinsicGuards() &&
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

// HasStringCharCodeAtIntrinsic reports whether the layout supports the
// inline String.prototype.charCodeAt intrinsic.
func (a *ABI) HasStringCharCodeAtIntrinsic() bool {
	return a.HasIntrinsicGuards() &&
		a.StrLenMask != 0 &&
		a.MaskStrIsWide != 0 &&
		a.MaskStrKind != 0 &&
		a.OffStrBuf8 != 0
}

// HasSpeculate reports whether the layout supports the Tier 1.5 speculation
// budget countdown.
func (a *ABI) HasSpeculate() bool {
	return a.OffFuncBCAOTSpecBudget != 0 && a.OffObjFuncBytecode != 0
}
