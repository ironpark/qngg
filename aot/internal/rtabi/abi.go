package rtabi

import (
	"errors"
	"math"
)

// ImportModule is the Wasm module name under which qjs.wasm is linked in the
// shared Wasmtime store.
const (
	ImportModule       = "qjs"
	ImportMemory       = "memory"
	ImportStackPointer = "__stack_pointer"
	ImportTable        = "__indirect_function_table"
)

// QuickJS-NG NaN-boxing tag constants (wasm32, JS_NAN_BOXING = 1).
const (
	TagFirst        int32 = -9
	TagBigInt       int32 = -9
	TagSymbol       int32 = -8
	TagString       int32 = -7
	TagStringRope   int32 = -6
	TagModule       int32 = -3
	TagFuncBytecode int32 = -2
	TagObject       int32 = -1

	TagInt           int32 = 0
	TagBool          int32 = 1
	TagNull          int32 = 2
	TagUndefined     int32 = 3
	TagUninitialized int32 = 4
	TagCatchOffset   int32 = 5
	TagException     int32 = 6
	TagShortBigInt   int32 = 7
	TagFloat64       int32 = 8

	// Float64TagAddend is QuickJS-NG's quiet-NaN boxing offset:
	// 0x7ff80000 - JS_TAG_FIRST + 1 = 0x7ff8000a.
	Float64TagAddend uint64 = 0x7ff8000a
)

// Well-known NaN-boxed JSValue constants (64-bit).
const (
	JSFalse         uint64 = uint64(uint32(TagBool)) << 32
	JSTrue          uint64 = uint64(uint32(TagBool))<<32 | 1
	JSNull          uint64 = uint64(uint32(TagNull)) << 32
	JSUndefined     uint64 = uint64(uint32(TagUndefined)) << 32
	JSUninitialized uint64 = uint64(uint32(TagUninitialized)) << 32
	JSException     uint64 = uint64(uint32(TagException)) << 32
	// JSNaN is 0x7ff8000000000000 - (Float64TagAddend << 32) mod 2^64.
	JSNaN uint64 = 0xfffffff600000000
	// JSNegZero is 0x8000000000000000 - (Float64TagAddend << 32).
	JSNegZero uint64 = 0x0007fff600000000

	// RefCountThreshold is the unsigned 64-bit lower bound for refcounted
	// JSValues: JS_VALUE_HAS_REF_COUNT(v) iff uint64(v) >= RefCountThreshold
	// (0xfffffff7_00000000, since JS_TAG_FIRST = -9 = 0xfffffff7).
	RefCountThreshold uint64 = 0xfffffff700000000

	// ObjectTagThreshold is the unsigned 64-bit lower bound for JS_TAG_OBJECT (-1):
	// JS_VALUE_GET_TAG(v) == JS_TAG_OBJECT iff uint64(v) >= ObjectTagThreshold.
	ObjectTagThreshold uint64 = 0xffffffff00000000

	// Float64AddShift and Float64Threshold implement JS_TAG_IS_FLOAT64(v) in
	// two i64 instructions: uint64(v + Float64AddShift) >= Float64Threshold.
	Float64AddShift  uint64 = uint64(uint32(-TagFirst)) << 32
	Float64Threshold uint64 = uint64(uint32(TagFloat64-TagFirst)) << 32
)

// QuickJS predefined atom IDs referenced directly by inline codegen.
const (
	AtomEmptyString uint32 = 48
	AtomLength      uint32 = 51
)

// JSPropWritableMask is JS_PROP_WRITABLE (bit 1 of the 6-bit flags field at
// bits 26..31) inside JSShapeProperty word 0.
const JSPropWritableMask int32 = 2 << 26

// QuickJS OP_throw_error and baseline extended error codes for qjs_rt_throw_error.
const (
	ThrowVarRO              int32 = 0
	ThrowVarRedecl          int32 = 1
	ThrowVarUninit          int32 = 2
	ThrowDeleteSuper        int32 = 3
	ThrowIteratorThrow      int32 = 4
	ThrowUninitLocal        int32 = 5
	ThrowUninitVarRef       int32 = 6
	ThrowThisInitOnce       int32 = 7
	ThrowDerivedCtorReturn  int32 = 8
	ThrowClassCtorNoNew     int32 = 9
	ThrowValueHasNoProperty int32 = 10
	ThrowNotAnObject        int32 = 11
)

// QuickJS OP_special_object kinds.
const (
	SpecialObjectArguments       int32 = 0
	SpecialObjectMappedArguments int32 = 1
	SpecialObjectThisFunc        int32 = 2
	SpecialObjectNewTarget       int32 = 3
	SpecialObjectHomeObject      int32 = 4
	SpecialObjectVarObject       int32 = 5
	SpecialObjectImportMeta      int32 = 6
	SpecialObjectNullProto       int32 = 7
)

// DefaultABI returns a valid wasm32 QuickJS-NG ABI layout for standalone unit
// tests that validate generated Wasm without a live qjs.wasm instance.
func DefaultABI() ABI {
	return ABI{
		Version:                   1,
		SizeofJSValue:             8,
		TagFirst:                  TagFirst,
		TagSymbol:                 TagSymbol,
		TagString:                 TagString,
		TagStringRope:             TagStringRope,
		TagObject:                 TagObject,
		TagInt:                    TagInt,
		TagBool:                   TagBool,
		TagNull:                   TagNull,
		TagUndefined:              TagUndefined,
		TagUninitialized:          TagUninitialized,
		TagCatchOffset:            TagCatchOffset,
		TagException:              TagException,
		TagShortBigInt:            TagShortBigInt,
		TagFloat64:                TagFloat64,
		Float64TagAddend:          uint32(Float64TagAddend),
		OffObjClassID:             10,
		OffObjShape:               12,
		OffObjProp:                16,
		OffObjFastArrayByte:       8,
		MaskObjFastArray:          1 << 4,
		OffObjNumElemsByte:        9,
		MaskObjNumElems:           1 << 2,
		OffObjExtensibleByte:      8,
		MaskObjExtensible:         1 << 1,
		OffObjIsExoticByte:        8,
		MaskObjIsExotic:           1 << 3,
		OffObjIsPrototypeByte:     8,
		MaskObjIsPrototype:        1 << 0,
		OffObjArraySize:           24,
		OffObjArrayValues:         28,
		OffObjArrayPtr:            28,
		OffObjArrayCount:          32,
		OffObjArrayTypedArray:     24,
		OffObjArrayBuffer:         24,
		OffObjFuncBytecode:        24,
		OffObjFuncVarRefs:         28,
		OffObjFuncHomeObject:      32,
		SizeofJSProperty:          8,
		OffPropValue:              0,
		OffShapeProto:             32,
		OffShapeID:                36,
		OffVarRefPValue:           12,
		OffVarRefValue:            16,
		OffFuncBCByteCodeBuf:      12,
		OffFuncBCByteCodeLen:      16,
		OffFuncBCCPool:            48,
		OffFuncBCRealm:            44,
		OffFuncBCVarRefCount:      36,
		OffFuncBCIsStrictByte:     8,
		MaskFuncBCIsStrict:        1 << 0,
		OffFuncBCAOTSlot:          76,
		OffFuncBCAOTFallbackSlot:  88,
		OffFuncBCAOTIC:            80,
		OffFuncBCAOTSpecBudget:    84,
		OffCtxRuntime:             8,
		OffCtxInterruptCounter:    200,
		OffCtxGlobalObj:           160,
		OffCtxGlobalVarObj:        168,
		OffCtxStdArrayProtoByte:   20,
		MaskCtxStdArrayProto:      1,
		OffCtxClassProto:          44,
		OffRTProtoEpoch:           48,
		OffRTCurStackFrame:        40,
		OffRTStackLimit:           16,
		OffRTAOTNewTarget:         100,
		SizeofStackFrame:          48,
		OffStackFramePrevFrame:    0,
		OffStackFrameCurFunc:      8,
		OffStackFrameArgBuf:       16,
		OffStackFrameArgCount:     34,
		OffStackFrameCurPC:        28,
		OffStackFrameIsStrictByte: 36,
		MaskStackFrameIsStrict:    1,
		SizeofPropIC:              64,
		RefcountNegOffset:         4,
		ClassObject:               1,
		ClassArray:                2,
		ClassBytecodeFunction:     12,
		ClassUint8CArray:          20,
		ClassInt8Array:            21,
		ClassUint8Array:           22,
		ClassInt16Array:           23,
		ClassUint16Array:          24,
		ClassInt32Array:           25,
		ClassUint32Array:          26,
		ClassBigInt64Array:        27,
		ClassBigUint64Array:       28,
		ClassFloat16Array:         29,
		ClassFloat32Array:         30,
		ClassFloat64Array:         31,
		OffStrLen:                 0,
		StrLenShift:               0,
		StrLenMask:                0x7fffffff,
		OffStrAtomTypeByte:        7,
		MaskStrAtomType:           0xc0,
		ValStrAtomTypeString:      0x40,
		OffRopeLen:                0,
		OffRopeLeft:               8,
		OffRTAtomArray:            64,
		AtomUndefined:             73,
		AtomBoolean:               75,
		AtomNumber:                74,
		AtomString:                76,
		AtomObject:                77,
		AtomFunction:              27,
		AtomSymbol:                78,
		AtomBigInt:                149,
		OffStrIsWideByte:          3,
		MaskStrIsWide:             0x80,
		OffStrKindByte:            7,
		MaskStrKind:               0x30,
		OffStrBuf8:                16,
	}
}

// ParseABI decodes the raw uint32 slice returned by QJS_GetABIOffsets and
// validates its version and NaN-boxing invariants.
func ParseABI(raw []uint32) (ABI, error) {
	if len(raw) < MinABIFields {
		return ABI{}, errors.New("baseline: QJS_GetABIOffsets payload truncated")
	}

	abi := ABI{
		Version: raw[0],
		Hash:    uint64(raw[2]) | uint64(raw[3])<<32,
	}
	populateABI(&abi, raw)

	if err := abi.Validate(); err != nil {
		return ABI{}, err
	}

	return abi, nil
}

// Validate checks that the ABI constants match the 64-bit NaN-boxing encoding
// the baseline compiler emits.
func (a *ABI) Validate() error {
	if a.SizeofJSValue != 8 {
		return errors.New("baseline: unsupported JSValue size (need 8-byte NaN-boxing)")
	}

	if a.TagFirst != TagFirst || a.TagObject != TagObject || a.TagInt != TagInt ||
		a.TagBool != TagBool || a.TagNull != TagNull || a.TagUndefined != TagUndefined ||
		a.TagUninitialized != TagUninitialized || a.TagException != TagException ||
		a.TagFloat64 != TagFloat64 || uint64(a.Float64TagAddend) != Float64TagAddend {
		return errors.New("baseline: QuickJS NaN-boxing tag constants do not match compiler assumptions")
	}

	if a.SizeofJSProperty == 0 || a.OffObjFuncBytecode == 0 || a.OffFuncBCByteCodeBuf == 0 {
		return errors.New("baseline: required QuickJS struct offsets are zero")
	}

	return nil
}

// BoxInt32 encodes a signed 32-bit integer as a NaN-boxed JSValue.
func BoxInt32(v int32) uint64 {
	return uint64(uint32(v))
}

// BoxShortBigInt encodes a signed 32-bit ShortBigInt as a NaN-boxed JSValue.
func BoxShortBigInt(v int32) uint64 {
	return uint64(uint32(TagShortBigInt))<<32 | uint64(uint32(v))
}

// BoxFloat64 encodes an IEEE-754 float64 using QuickJS-NG's NaN-boxing
// representation (matching __JS_NewFloat64 in quickjs.h).
func BoxFloat64(d float64) uint64 {
	u := math.Float64bits(d)
	if u&0x7fffffffffffffff > 0x7ff0000000000000 {
		return JSNaN
	}

	return u - (Float64TagAddend << 32)
}
