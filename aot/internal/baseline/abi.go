// Package baseline compiles QuickJS-NG bytecode functions into Core WebAssembly
// modules that share linear memory and runtime helpers with qjs.wasm.
//
// Every compiled function uses the uniform JSAOTFunc signature:
//
//	(param ctx i32, funcObj i64, thisVal i64, argc i32, argv i32, icData i32) (result i64)
//
// All normal JavaScript values live in Wasm i64 locals using QuickJS-NG's
// 64-bit NaN-boxing layout. Before emitting Wasm for any function, the compiler
// runs a static reference-count verification pass (VerifyRefcount) proving
// balanced ownership across every control-flow, catch, and unwind path.
package baseline

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"math"
	"sync"
)

// CompilerVersion identifies the baseline Wasm code generator revision for
// native-code cache keys. Bump whenever emitted Wasm semantics or ABI
// assumptions change (enforced by TestCompilerVersionMatchesCodegenFingerprint).
const CompilerVersion = "baseline-v2.7"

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

// ABI holds the QuickJS-NG C struct layout offsets and constants discovered
// dynamically from qjs.wasm via QJS_GetABIOffsets.
type ABI struct {
	Version uint32
	Hash    uint64

	// NaN-boxing verification constants.
	SizeofJSValue    uint32
	TagFirst         int32
	TagSymbol        int32
	TagString        int32
	TagStringRope    int32
	TagObject        int32
	TagInt           int32
	TagBool          int32
	TagNull          int32
	TagUndefined     int32
	TagUninitialized int32
	TagCatchOffset   int32
	TagException     int32
	TagShortBigInt   int32
	TagFloat64       int32
	Float64TagAddend uint32

	// JSObject field offsets & bitfield masks.
	OffObjClassID         uint32
	OffObjShape           uint32
	OffObjProp            uint32
	OffObjFastArrayByte   uint32
	MaskObjFastArray      uint32
	OffObjExtensibleByte  uint32
	MaskObjExtensible     uint32
	OffObjIsExoticByte    uint32
	MaskObjIsExotic       uint32
	OffObjIsPrototypeByte uint32
	MaskObjIsPrototype    uint32
	OffObjArraySize       uint32
	OffObjArrayValues     uint32
	OffObjArrayPtr        uint32
	OffObjArrayCount      uint32
	OffObjArrayTypedArray uint32
	OffObjArrayBuffer     uint32
	OffObjFuncBytecode    uint32
	OffObjFuncVarRefs     uint32
	OffObjFuncHomeObject  uint32

	// Property, shape, var_ref, bytecode, context, runtime, typed array offsets.
	SizeofJSProperty          uint32
	OffPropValue              uint32
	OffShapeProto             uint32
	OffShapeID                uint32
	OffVarRefPValue           uint32
	OffVarRefValue            uint32
	OffFuncBCByteCodeBuf      uint32
	OffFuncBCByteCodeLen      uint32
	OffFuncBCCPool            uint32
	OffFuncBCRealm            uint32
	OffFuncBCVarRefCount      uint32
	OffFuncBCIsStrictByte     uint32
	MaskFuncBCIsStrict        uint32
	OffFuncBCAOTSlot          uint32
	OffFuncBCAOTIC            uint32
	OffFuncBCAOTSpecBudget    uint32
	OffCtxRuntime             uint32
	OffCtxInterruptCounter    uint32
	OffCtxGlobalObj           uint32
	OffCtxGlobalVarObj        uint32
	OffCtxStdArrayProtoByte   uint32
	MaskCtxStdArrayProto      uint32
	OffCtxClassProto          uint32
	OffRTProtoEpoch           uint32
	OffRTCurrentException     uint32
	OffRTCurStackFrame        uint32
	OffRTStackLimit           uint32
	OffRTAOTNewTarget         uint32
	SizeofStackFrame          uint32
	OffStackFramePrevFrame    uint32
	OffStackFrameCurFunc      uint32
	OffStackFrameArgBuf       uint32
	OffStackFrameArgCount     uint32
	OffStackFrameCurPC        uint32
	OffStackFrameIsStrictByte uint32
	MaskStackFrameIsStrict    uint32
	OffStackFrameIsCtorByte   uint32
	MaskStackFrameIsCtor      uint32
	OffTypedArrayBuffer       uint32
	OffArrayBufferDetached    uint32
	OffArrayBufferImmutable   uint32
	OffArrayBufferMaxByteLen  uint32
	SizeofPropIC              uint32
	RefcountNegOffset         uint32

	// QuickJS class IDs (for Phase 2 array / TypedArray fast paths).
	ClassObject           uint32
	ClassArray            uint32
	ClassBytecodeFunction uint32
	ClassUint8CArray      uint32
	ClassInt8Array        uint32
	ClassUint8Array       uint32
	ClassInt16Array       uint32
	ClassUint16Array      uint32
	ClassInt32Array       uint32
	ClassUint32Array      uint32
	ClassBigInt64Array    uint32
	ClassBigUint64Array   uint32
	ClassFloat16Array     uint32
	ClassFloat32Array     uint32
	ClassFloat64Array     uint32

	// Primitive string / rope header & predefined typeof atom fields.
	OffStrLen            uint32
	StrLenShift          uint32
	StrLenMask           uint32
	OffStrAtomTypeByte   uint32
	MaskStrAtomType      uint32
	ValStrAtomTypeString uint32
	OffRopeLen           uint32
	OffRTAtomArray       uint32
	AtomUndefined        uint32
	AtomBoolean          uint32
	AtomNumber           uint32
	AtomString           uint32
	AtomObject           uint32
	AtomFunction         uint32
	AtomSymbol           uint32
	AtomBigInt           uint32
}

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
		OffRTAtomArray:            64,
		AtomUndefined:             73,
		AtomBoolean:               75,
		AtomNumber:                74,
		AtomString:                76,
		AtomObject:                77,
		AtomFunction:              27,
		AtomSymbol:                78,
		AtomBigInt:                149,
	}
}

// MinABIFields is the minimum number of uint32 words expected from
// QJS_GetABIOffsets for ABI version 1.
const MinABIFields = 77

// ParseABI decodes the raw uint32 slice returned by QJS_GetABIOffsets and
// validates its version and NaN-boxing invariants.
func ParseABI(raw []uint32) (ABI, error) {
	if len(raw) < MinABIFields {
		return ABI{}, errors.New("baseline: QJS_GetABIOffsets payload truncated")
	}

	abi := ABI{
		Version:                 raw[0],
		Hash:                    uint64(raw[2]) | uint64(raw[3])<<32,
		SizeofJSValue:           raw[4],
		TagFirst:                int32(raw[5]),
		TagSymbol:               int32(raw[6]),
		TagString:               int32(raw[7]),
		TagStringRope:           int32(raw[8]),
		TagObject:               int32(raw[9]),
		TagInt:                  int32(raw[10]),
		TagBool:                 int32(raw[11]),
		TagNull:                 int32(raw[12]),
		TagUndefined:            int32(raw[13]),
		TagUninitialized:        int32(raw[14]),
		TagCatchOffset:          int32(raw[15]),
		TagException:            int32(raw[16]),
		TagShortBigInt:          int32(raw[17]),
		TagFloat64:              int32(raw[18]),
		Float64TagAddend:        raw[19],
		OffObjClassID:           raw[20],
		OffObjShape:             raw[21],
		OffObjProp:              raw[22],
		OffObjFastArrayByte:     raw[23],
		MaskObjFastArray:        raw[24],
		OffObjExtensibleByte:    raw[25],
		MaskObjExtensible:       raw[26],
		OffObjIsExoticByte:      raw[27],
		MaskObjIsExotic:         raw[28],
		OffObjArraySize:         raw[29],
		OffObjArrayValues:       raw[30],
		OffObjArrayPtr:          raw[31],
		OffObjArrayCount:        raw[32],
		OffObjArrayTypedArray:   raw[33],
		OffObjArrayBuffer:       raw[34],
		OffObjFuncBytecode:      raw[35],
		OffObjFuncVarRefs:       raw[36],
		OffObjFuncHomeObject:    raw[37],
		SizeofJSProperty:        raw[38],
		OffPropValue:            raw[39],
		OffShapeProto:           raw[40],
		OffShapeID:              raw[41],
		OffVarRefPValue:         raw[42],
		OffVarRefValue:          raw[43],
		OffFuncBCByteCodeBuf:    raw[44],
		OffFuncBCByteCodeLen:    raw[45],
		OffFuncBCCPool:          raw[46],
		OffFuncBCAOTSlot:        raw[47],
		OffFuncBCAOTIC:          raw[48],
		OffCtxRuntime:           raw[49],
		OffCtxInterruptCounter:  raw[50],
		OffCtxGlobalObj:         raw[51],
		OffCtxStdArrayProtoByte: raw[52],
		MaskCtxStdArrayProto:    raw[53],
		OffCtxClassProto:        raw[54],
		OffRTProtoEpoch:         raw[55],
		OffRTCurrentException:   raw[56],
		OffTypedArrayBuffer:     raw[57],
		OffArrayBufferDetached:  raw[58],
		OffArrayBufferImmutable: raw[59],
		SizeofPropIC:            raw[60],
		RefcountNegOffset:       raw[61],
		ClassObject:             raw[62],
		ClassArray:              raw[63],
		ClassBytecodeFunction:   raw[64],
		ClassUint8CArray:        raw[65],
		ClassInt8Array:          raw[66],
		ClassUint8Array:         raw[67],
		ClassInt16Array:         raw[68],
		ClassUint16Array:        raw[69],
		ClassInt32Array:         raw[70],
		ClassUint32Array:        raw[71],
		ClassBigInt64Array:      raw[72],
		ClassBigUint64Array:     raw[73],
		ClassFloat16Array:       raw[74],
		ClassFloat32Array:       raw[75],
		ClassFloat64Array:       raw[76],
	}

	if len(raw) >= 79 {
		abi.OffRTCurStackFrame = raw[77]
		abi.OffStackFrameCurPC = raw[78]
	}

	if len(raw) >= 82 {
		abi.OffStackFrameIsCtorByte = raw[79]
		abi.MaskStackFrameIsCtor = raw[80]
		abi.OffArrayBufferMaxByteLen = raw[81]
	}

	if len(raw) >= 98 {
		abi.OffObjIsPrototypeByte = raw[82]
		abi.MaskObjIsPrototype = raw[83]
		abi.OffCtxGlobalVarObj = raw[84]
		abi.OffRTStackLimit = raw[85]
		abi.OffRTAOTNewTarget = raw[86]
		abi.OffFuncBCRealm = raw[87]
		abi.OffFuncBCVarRefCount = raw[88]
		abi.OffFuncBCIsStrictByte = raw[89]
		abi.MaskFuncBCIsStrict = raw[90]
		abi.SizeofStackFrame = raw[91]
		abi.OffStackFramePrevFrame = raw[92]
		abi.OffStackFrameCurFunc = raw[93]
		abi.OffStackFrameArgBuf = raw[94]
		abi.OffStackFrameArgCount = raw[95]
		abi.OffStackFrameIsStrictByte = raw[96]
		abi.MaskStackFrameIsStrict = raw[97]
	}

	if len(raw) > 98 {
		abi.OffFuncBCAOTSpecBudget = raw[98]
	}

	if len(raw) >= 107 {
		abi.OffStrLen = raw[99]
		abi.StrLenShift = raw[100]
		abi.StrLenMask = raw[101]
		abi.OffStrAtomTypeByte = raw[102]
		abi.MaskStrAtomType = raw[103]
		abi.ValStrAtomTypeString = raw[104]
		abi.OffRopeLen = raw[105]
		abi.OffRTAtomArray = raw[106]
	}

	if len(raw) >= 115 {
		abi.AtomUndefined = raw[107]
		abi.AtomBoolean = raw[108]
		abi.AtomNumber = raw[109]
		abi.AtomString = raw[110]
		abi.AtomObject = raw[111]
		abi.AtomFunction = raw[112]
		abi.AtomSymbol = raw[113]
		abi.AtomBigInt = raw[114]
	}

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

// ValType is a WebAssembly value type.
type ValType uint8

const (
	I32 ValType = iota + 1
	I64
	F32
	F64
)

// FuncSig describes a WebAssembly function signature.
type FuncSig struct {
	Params  []ValType
	Results []ValType
}

// AOTFuncSig returns the uniform JSAOTFunc Wasm signature:
// (ctx i32, funcObj i64, thisVal i64, argc i32, argv i32, icData i32) -> i64.
func AOTFuncSig() FuncSig {
	return FuncSig{
		Params:  []ValType{I32, I64, I64, I32, I32, I32},
		Results: []ValType{I64},
	}
}

// rtImport identifies one imported C runtime helper exported by qjs.wasm.
type rtImport uint16

const (
	// Refcount, stack, interrupts, exceptions.
	rtDupValue rtImport = iota
	rtFreeValue
	rtCheckStack
	rtPollInterrupt
	rtThrow
	rtThrowError
	rtCatchException

	// Arithmetic, bitwise, comparisons, coercions (all consume JSValue inputs).
	rtAdd
	rtBinaryArith
	rtBinaryBit
	rtUnary
	rtPostInc
	rtCmp
	rtInstanceofIC
	rtToBool
	rtTypeof
	rtTypeofIs
	rtToObject
	rtToPropkey

	// Properties, fields, globals, arrays, objects, classes.
	rtGetFieldIC
	rtPutFieldIC
	rtGetArrayEl
	rtPutArrayEl
	rtDefineField
	rtDefineArrayEl
	rtDelete
	rtDeleteVar
	rtGetVar
	rtGetVarIC
	rtPutVar
	rtPutVarIC
	rtDefineVar
	rtDefineFunc
	rtGetRefValue
	rtPutRefValue
	rtMakeVarRef
	rtMakeLocalRef
	rtNewObject
	rtNewLitObj
	rtNewArray
	rtArrayFrom
	rtAtomToValue
	rtPrivateSymbol
	rtPushThis
	rtSpecialObject
	rtRest
	rtRegexp
	rtSetName
	rtSetNameComputed
	rtSetProto
	rtSetHomeObject
	rtDefineMethod
	rtDefineMethodComputed
	rtAppend
	rtCopyDataProperties
	rtDefineClass
	rtGetSuper
	rtGetSuperValue
	rtPutSuperValue
	rtGetPrivateField
	rtPutPrivateField
	rtDefinePrivateField
	rtCheckBrand
	rtAddBrand
	rtInitCtor
	rtGetNewTarget

	// Closures and captured locals.
	rtFclosure
	rtNewVarRef
	rtCloseLoc

	// Calls.
	rtOnCallException
	rtCall
	rtCall0
	rtCall1
	rtCall2
	rtCall3
	rtCallCtor
	rtApply

	// Loops and iterators.
	rtForInStart
	rtForInNext
	rtForOfStart
	rtForOfNext
	rtIteratorGetValueDone
	rtIteratorClose
	rtIteratorCall

	// Speculative Tier 1.5 recompilation & deopt.
	rtSpeculate
	rtDeopt

	rtImportCount
)

// rtFuncSpec defines the export name and Wasm signature of one qjs_rt_* helper.
type rtFuncSpec struct {
	name string
	sig  FuncSig
}

var (
	sigVoidI     = FuncSig{Params: []ValType{I32}}
	sigVoidII    = FuncSig{Params: []ValType{I32, I32}}
	sigVoidL     = FuncSig{Params: []ValType{I64}}
	sigVoidIL    = FuncSig{Params: []ValType{I32, I64}}
	sigVoidILL   = FuncSig{Params: []ValType{I32, I64, I64}}
	sigIntI      = FuncSig{Params: []ValType{I32}, Results: []ValType{I32}}
	sigIntIL     = FuncSig{Params: []ValType{I32, I64}, Results: []ValType{I32}}
	sigIntILI    = FuncSig{Params: []ValType{I32, I64, I32}, Results: []ValType{I32}}
	sigIntILIL   = FuncSig{Params: []ValType{I32, I64, I32, I64}, Results: []ValType{I32}}
	sigIntILILI  = FuncSig{Params: []ValType{I32, I64, I32, I64, I32}, Results: []ValType{I32}}
	sigIntILL    = FuncSig{Params: []ValType{I32, I64, I64}, Results: []ValType{I32}}
	sigIntILLL   = FuncSig{Params: []ValType{I32, I64, I64, I64}, Results: []ValType{I32}}
	sigIntILLLI  = FuncSig{Params: []ValType{I32, I64, I64, I64, I32}, Results: []ValType{I32}}
	sigIntILLLL  = FuncSig{Params: []ValType{I32, I64, I64, I64, I64}, Results: []ValType{I32}}
	sigIntII     = FuncSig{Params: []ValType{I32, I32}, Results: []ValType{I32}}
	sigIntIIL    = FuncSig{Params: []ValType{I32, I32, I64}, Results: []ValType{I32}}
	sigIntIILI   = FuncSig{Params: []ValType{I32, I32, I64, I32}, Results: []ValType{I32}}
	sigIntIILII  = FuncSig{Params: []ValType{I32, I32, I64, I32, I32}, Results: []ValType{I32}}
	sigIntIIII   = FuncSig{Params: []ValType{I32, I32, I32, I32}, Results: []ValType{I32}}
	sigIntIIIII  = FuncSig{Params: []ValType{I32, I32, I32, I32, I32}, Results: []ValType{I32}}
	sigValI      = FuncSig{Params: []ValType{I32}, Results: []ValType{I64}}
	sigValII     = FuncSig{Params: []ValType{I32, I32}, Results: []ValType{I64}}
	sigValIII    = FuncSig{Params: []ValType{I32, I32, I32}, Results: []ValType{I64}}
	sigValIIII   = FuncSig{Params: []ValType{I32, I32, I32, I32}, Results: []ValType{I64}}
	sigValIIIII  = FuncSig{Params: []ValType{I32, I32, I32, I32, I32}, Results: []ValType{I64}}
	sigValIL     = FuncSig{Params: []ValType{I32, I64}, Results: []ValType{I64}}
	sigValILI    = FuncSig{Params: []ValType{I32, I64, I32}, Results: []ValType{I64}}
	sigValILII   = FuncSig{Params: []ValType{I32, I64, I32, I32}, Results: []ValType{I64}}
	sigValILL    = FuncSig{Params: []ValType{I32, I64, I64}, Results: []ValType{I64}}
	sigValILLI   = FuncSig{Params: []ValType{I32, I64, I64, I32}, Results: []ValType{I64}}
	sigValILLII  = FuncSig{Params: []ValType{I32, I64, I64, I32, I32}, Results: []ValType{I64}}
	sigValILLL   = FuncSig{Params: []ValType{I32, I64, I64, I64}, Results: []ValType{I64}}
	sigValILLLI  = FuncSig{Params: []ValType{I32, I64, I64, I64, I32}, Results: []ValType{I64}}
	sigValILLLL  = FuncSig{Params: []ValType{I32, I64, I64, I64, I64}, Results: []ValType{I64}}
	sigValILLLLL = FuncSig{Params: []ValType{I32, I64, I64, I64, I64, I64}, Results: []ValType{I64}}
	sigValIIL    = FuncSig{Params: []ValType{I32, I32, I64}, Results: []ValType{I64}}
	sigValIILI   = FuncSig{Params: []ValType{I32, I32, I64, I32}, Results: []ValType{I64}}
	sigValIILL   = FuncSig{Params: []ValType{I32, I32, I64, I64}, Results: []ValType{I64}}
)

var rtSpecs = [rtImportCount]rtFuncSpec{
	rtDupValue:             {name: "qjs_rt_dup_value", sig: sigVoidL},
	rtFreeValue:            {name: "qjs_rt_free_value", sig: sigVoidIL},
	rtCheckStack:           {name: "qjs_rt_check_stack", sig: sigIntI},
	rtPollInterrupt:        {name: "qjs_rt_poll_interrupt", sig: sigIntI},
	rtThrow:                {name: "qjs_rt_throw", sig: sigValIL},
	rtThrowError:           {name: "qjs_rt_throw_error", sig: sigValIII},
	rtCatchException:       {name: "qjs_rt_catch_exception", sig: sigValI},
	rtAdd:                  {name: "qjs_rt_add", sig: sigValILL},
	rtBinaryArith:          {name: "qjs_rt_binary_arith", sig: sigValIILL},
	rtBinaryBit:            {name: "qjs_rt_binary_bit", sig: sigValIILL},
	rtUnary:                {name: "qjs_rt_unary", sig: sigValIIL},
	rtPostInc:              {name: "qjs_rt_post_inc", sig: sigValIILI},
	rtCmp:                  {name: "qjs_rt_cmp", sig: sigValIILL},
	rtInstanceofIC:         {name: "qjs_rt_instanceof_ic", sig: sigValILLI},
	rtToBool:               {name: "qjs_rt_to_bool", sig: sigIntIL},
	rtTypeof:               {name: "qjs_rt_typeof", sig: sigValIL},
	rtTypeofIs:             {name: "qjs_rt_typeof_is", sig: sigValILI},
	rtToObject:             {name: "qjs_rt_to_object", sig: sigValIL},
	rtToPropkey:            {name: "qjs_rt_to_propkey", sig: sigValIL},
	rtGetFieldIC:           {name: "qjs_rt_get_field_ic", sig: sigValILII},
	rtPutFieldIC:           {name: "qjs_rt_put_field_ic", sig: sigIntILILI},
	rtGetArrayEl:           {name: "qjs_rt_get_array_el", sig: sigValILL},
	rtPutArrayEl:           {name: "qjs_rt_put_array_el", sig: sigIntILLL},
	rtDefineField:          {name: "qjs_rt_define_field", sig: sigIntILIL},
	rtDefineArrayEl:        {name: "qjs_rt_define_array_el", sig: sigIntILLL},
	rtDelete:               {name: "qjs_rt_delete", sig: sigValILL},
	rtDeleteVar:            {name: "qjs_rt_delete_var", sig: sigValII},
	rtGetVar:               {name: "qjs_rt_get_var", sig: sigValIII},
	rtGetVarIC:             {name: "qjs_rt_get_var_ic", sig: sigValIIII},
	rtPutVar:               {name: "qjs_rt_put_var", sig: sigIntIILI},
	rtPutVarIC:             {name: "qjs_rt_put_var_ic", sig: sigIntIILII},
	rtDefineVar:            {name: "qjs_rt_define_var", sig: sigIntIIII},
	rtDefineFunc:           {name: "qjs_rt_define_func", sig: sigIntIILI},
	rtGetRefValue:          {name: "qjs_rt_get_ref_value", sig: sigValILL},
	rtPutRefValue:          {name: "qjs_rt_put_ref_value", sig: sigIntILLL},
	rtMakeVarRef:           {name: "qjs_rt_make_var_ref", sig: sigValIII},
	rtMakeLocalRef:         {name: "qjs_rt_make_local_ref", sig: sigValIIIII},
	rtNewObject:            {name: "qjs_rt_new_object", sig: sigValI},
	rtNewLitObj:            {name: "qjs_rt_new_lit_obj", sig: sigValIIII},
	rtNewArray:             {name: "qjs_rt_new_array", sig: sigValI},
	rtArrayFrom:            {name: "qjs_rt_array_from", sig: sigValIII},
	rtAtomToValue:          {name: "qjs_rt_atom_to_value", sig: sigValII},
	rtPrivateSymbol:        {name: "qjs_rt_private_symbol", sig: sigValII},
	rtPushThis:             {name: "qjs_rt_push_this", sig: sigValIL},
	rtSpecialObject:        {name: "qjs_rt_special_object", sig: sigValIIII},
	rtRest:                 {name: "qjs_rt_rest", sig: sigValIIII},
	rtRegexp:               {name: "qjs_rt_regexp", sig: sigValILL},
	rtSetName:              {name: "qjs_rt_set_name", sig: sigIntILI},
	rtSetNameComputed:      {name: "qjs_rt_set_name_computed", sig: sigIntILL},
	rtSetProto:             {name: "qjs_rt_set_proto", sig: sigIntILL},
	rtSetHomeObject:        {name: "qjs_rt_set_home_object", sig: sigVoidILL},
	rtDefineMethod:         {name: "qjs_rt_define_method", sig: sigIntILILI},
	rtDefineMethodComputed: {name: "qjs_rt_define_method_computed", sig: sigIntILLLI},
	rtAppend:               {name: "qjs_rt_append", sig: sigIntII},
	rtCopyDataProperties:   {name: "qjs_rt_copy_data_properties", sig: sigIntILLL},
	rtDefineClass:          {name: "qjs_rt_define_class", sig: sigIntIIIII},
	rtGetSuper:             {name: "qjs_rt_get_super", sig: sigValIL},
	rtGetSuperValue:        {name: "qjs_rt_get_super_value", sig: sigValILLL},
	rtPutSuperValue:        {name: "qjs_rt_put_super_value", sig: sigIntILLLL},
	rtGetPrivateField:      {name: "qjs_rt_get_private_field", sig: sigValILL},
	rtPutPrivateField:      {name: "qjs_rt_put_private_field", sig: sigIntILLL},
	rtDefinePrivateField:   {name: "qjs_rt_define_private_field", sig: sigIntILLL},
	rtCheckBrand:           {name: "qjs_rt_check_brand", sig: sigIntILL},
	rtAddBrand:             {name: "qjs_rt_add_brand", sig: sigIntILL},
	rtInitCtor:             {name: "qjs_rt_init_ctor", sig: sigValILII},
	rtGetNewTarget:         {name: "qjs_rt_get_new_target", sig: sigValI},
	rtFclosure:             {name: "qjs_rt_fclosure", sig: sigValII},
	rtNewVarRef:            {name: "qjs_rt_new_var_ref", sig: sigIntIIL},
	rtCloseLoc:             {name: "qjs_rt_close_loc", sig: sigIntII},
	rtOnCallException:      {name: "qjs_rt_on_call_exception", sig: sigVoidI},
	rtCall:                 {name: "qjs_rt_call", sig: sigValILLII},
	rtCall0:                {name: "qjs_rt_call0", sig: sigValILL},
	rtCall1:                {name: "qjs_rt_call1", sig: sigValILLL},
	rtCall2:                {name: "qjs_rt_call2", sig: sigValILLLL},
	rtCall3:                {name: "qjs_rt_call3", sig: sigValILLLLL},
	rtCallCtor:             {name: "qjs_rt_call_ctor", sig: sigValILLII},
	rtApply:                {name: "qjs_rt_apply", sig: sigValILLLI},
	rtForInStart:           {name: "qjs_rt_for_in_start", sig: sigValIL},
	rtForInNext:            {name: "qjs_rt_for_in_next", sig: sigValILI},
	rtForOfStart:           {name: "qjs_rt_for_of_start", sig: sigValILI},
	rtForOfNext:            {name: "qjs_rt_for_of_next", sig: sigValIII},
	rtIteratorGetValueDone: {name: "qjs_rt_iterator_get_value_done", sig: sigValILI},
	rtIteratorClose:        {name: "qjs_rt_iterator_close", sig: sigIntILI},
	rtIteratorCall:         {name: "qjs_rt_iterator_call", sig: sigValILLII},
	rtSpeculate:            {name: "qjs_rt_speculate", sig: sigVoidII},
	rtDeopt:                {name: "qjs_rt_deopt", sig: sigVoidIL},
}

var runtimeManifestHashOnce = sync.OnceValue(func() [sha256.Size]byte {
	h := sha256.New()
	writeBytes := func(b []byte) {
		var lenBuf [8]byte
		binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(b)))
		h.Write(lenBuf[:])
		h.Write(b)
	}
	writeSig := func(sig FuncSig) {
		var lenBuf [8]byte
		binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(sig.Params)))
		h.Write(lenBuf[:])

		for _, p := range sig.Params {
			h.Write([]byte{byte(p)})
		}

		binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(sig.Results)))
		h.Write(lenBuf[:])

		for _, r := range sig.Results {
			h.Write([]byte{byte(r)})
		}
	}

	writeBytes([]byte("qngg-baseline-manifest-v1"))
	writeBytes([]byte(CompilerVersion))
	writeBytes([]byte(ImportModule))
	writeBytes([]byte(ImportMemory))
	writeBytes([]byte(ImportStackPointer))
	writeBytes([]byte(ImportTable))
	writeSig(AOTFuncSig())

	var countBuf [8]byte
	binary.LittleEndian.PutUint64(countBuf[:], uint64(len(rtSpecs)))
	h.Write(countBuf[:])

	for _, spec := range rtSpecs {
		writeBytes([]byte(spec.name))
		writeSig(spec.sig)
	}

	var sum [sha256.Size]byte
	h.Sum(sum[:0])

	return sum
})

// RuntimeManifestHash returns a deterministic SHA-256 digest covering
// CompilerVersion, the qjs import module/memory/stack-pointer names,
// AOTFuncSig, and every ordered qjs_rt_* import name and Wasm signature.
func RuntimeManifestHash() [sha256.Size]byte {
	return runtimeManifestHashOnce()
}
