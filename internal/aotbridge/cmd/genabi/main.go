// Command genabi generates the C enum header and Go struct/parser definitions
// for the QJS_GetABIOffsets dynamic ABI layout from a single authoritative
// field schema.
//
// Run via: go generate ./internal/aotbridge
package main

import (
	"bytes"
	"fmt"
	"go/format"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	abiVersion         = 1
	minABIHeaderFields = 4
	typeU32            = "uint32"
	typeI32            = "int32"
)

type abiField struct {
	c      string // C enum name in aot_abi_enum.h
	br     string // field name on aotbridge.ABIOffsets
	bl     string // field name on rtabi.ABI
	signed bool   // true -> int32, false -> uint32
	grp    int    // optional trailing group (0 = base 77 fields)
	sec    string // optional section header comment
}

func (f abiField) goType() string {
	if f.signed {
		return typeI32
	}

	return typeU32
}

var abiFields = []abiField{
	// NaN-boxing / JSValue constants (indices 4..19).
	{c: "QJS_ABI_SIZEOF_JSVALUE", br: "JSValueSize", bl: "SizeofJSValue", sec: "NaN-boxing / JSValue constants"},
	{c: "QJS_ABI_TAG_FIRST", br: "TagFirst", bl: "TagFirst", signed: true},
	{c: "QJS_ABI_TAG_SYMBOL", br: "TagSymbol", bl: "TagSymbol", signed: true},
	{c: "QJS_ABI_TAG_STRING", br: "TagString", bl: "TagString", signed: true},
	{c: "QJS_ABI_TAG_STRING_ROPE", br: "TagStringRope", bl: "TagStringRope", signed: true},
	{c: "QJS_ABI_TAG_OBJECT", br: "TagObject", bl: "TagObject", signed: true},
	{c: "QJS_ABI_TAG_INT", br: "TagInt", bl: "TagInt", signed: true},
	{c: "QJS_ABI_TAG_BOOL", br: "TagBool", bl: "TagBool", signed: true},
	{c: "QJS_ABI_TAG_NULL", br: "TagNull", bl: "TagNull", signed: true},
	{c: "QJS_ABI_TAG_UNDEFINED", br: "TagUndefined", bl: "TagUndefined", signed: true},
	{c: "QJS_ABI_TAG_UNINITIALIZED", br: "TagUninitialized", bl: "TagUninitialized", signed: true},
	{c: "QJS_ABI_TAG_CATCH_OFFSET", br: "TagCatchOffset", bl: "TagCatchOffset", signed: true},
	{c: "QJS_ABI_TAG_EXCEPTION", br: "TagException", bl: "TagException", signed: true},
	{c: "QJS_ABI_TAG_SHORT_BIG_INT", br: "TagShortBigInt", bl: "TagShortBigInt", signed: true},
	{c: "QJS_ABI_TAG_FLOAT64", br: "TagFloat64", bl: "TagFloat64", signed: true},
	{c: "QJS_ABI_FLOAT64_TAG_ADDEND", br: "Float64TagAddend", bl: "Float64TagAddend"},

	// JSObject layout (indices 20..37).
	{c: "QJS_ABI_OBJ_OFF_CLASS_ID", br: "ObjClassID", bl: "OffObjClassID", sec: "JSObject layout"},
	{c: "QJS_ABI_OBJ_OFF_SHAPE", br: "ObjShape", bl: "OffObjShape"},
	{c: "QJS_ABI_OBJ_OFF_PROP", br: "ObjProp", bl: "OffObjProp"},
	{c: "QJS_ABI_OBJ_FAST_ARRAY_OFF", br: "ObjFastArrayOff", bl: "OffObjFastArrayByte"},
	{c: "QJS_ABI_OBJ_FAST_ARRAY_MASK", br: "ObjFastArrayMask", bl: "MaskObjFastArray"},
	{c: "QJS_ABI_OBJ_EXTENSIBLE_OFF", br: "ObjExtensibleOff", bl: "OffObjExtensibleByte"},
	{c: "QJS_ABI_OBJ_EXTENSIBLE_MASK", br: "ObjExtensibleMask", bl: "MaskObjExtensible"},
	{c: "QJS_ABI_OBJ_IS_EXOTIC_OFF", br: "ObjIsExoticOff", bl: "OffObjIsExoticByte"},
	{c: "QJS_ABI_OBJ_IS_EXOTIC_MASK", br: "ObjIsExoticMask", bl: "MaskObjIsExotic"},
	{c: "QJS_ABI_OBJ_OFF_ARRAY_SIZE", br: "ObjArraySize", bl: "OffObjArraySize"},
	{c: "QJS_ABI_OBJ_OFF_ARRAY_VALUES", br: "ObjArrayValues", bl: "OffObjArrayValues"},
	{c: "QJS_ABI_OBJ_OFF_ARRAY_PTR", br: "ObjArrayPtr", bl: "OffObjArrayPtr"},
	{c: "QJS_ABI_OBJ_OFF_ARRAY_COUNT", br: "ObjArrayCount", bl: "OffObjArrayCount"},
	{c: "QJS_ABI_OBJ_OFF_ARRAY_TA", br: "ObjTypedArray", bl: "OffObjArrayTypedArray"},
	{c: "QJS_ABI_OBJ_OFF_ARRAY_BUFFER", br: "ObjArrayBuffer", bl: "OffObjArrayBuffer"},
	{c: "QJS_ABI_OBJ_OFF_FUNC_BC", br: "ObjFuncBytecode", bl: "OffObjFuncBytecode"},
	{c: "QJS_ABI_OBJ_OFF_FUNC_VAR_REFS", br: "ObjFuncVarRefs", bl: "OffObjFuncVarRefs"},
	{c: "QJS_ABI_OBJ_OFF_FUNC_HOME_OBJ", br: "ObjFuncHomeObject", bl: "OffObjFuncHomeObject"},

	// JSProperty / JSShape / JSVarRef / JSFunctionBytecode / JSContext / JSRuntime / TA / AB / RC (indices 38..61).
	{
		c: "QJS_ABI_SIZEOF_JSPROPERTY", br: "PropertySize", bl: "SizeofJSProperty",
		sec: "JSProperty / JSShape / JSVarRef / JSFunctionBytecode / JSContext / JSRuntime / TA / AB / RC",
	},
	{c: "QJS_ABI_PROP_OFF_VALUE", br: "PropertyValue", bl: "OffPropValue"},
	{c: "QJS_ABI_SHAPE_OFF_PROTO", br: "ShapeProto", bl: "OffShapeProto"},
	{c: "QJS_ABI_SHAPE_OFF_SHAPE_ID", br: "ShapeID", bl: "OffShapeID"},
	{c: "QJS_ABI_VARREF_OFF_PVALUE", br: "VarRefPValue", bl: "OffVarRefPValue"},
	{c: "QJS_ABI_VARREF_OFF_VALUE", br: "VarRefValue", bl: "OffVarRefValue"},
	{c: "QJS_ABI_BC_OFF_BYTECODE_BUF", br: "BytecodeBuf", bl: "OffFuncBCByteCodeBuf"},
	{c: "QJS_ABI_BC_OFF_BYTECODE_LEN", br: "BytecodeLen", bl: "OffFuncBCByteCodeLen"},
	{c: "QJS_ABI_BC_OFF_CPOOL", br: "BytecodeCPool", bl: "OffFuncBCCPool"},
	{c: "QJS_ABI_BC_OFF_AOT_SLOT", br: "BytecodeAOTSlot", bl: "OffFuncBCAOTSlot"},
	{c: "QJS_ABI_BC_OFF_AOT_IC", br: "BytecodeAOTIC", bl: "OffFuncBCAOTIC"},
	{c: "QJS_ABI_CTX_OFF_RT", br: "CtxRuntime", bl: "OffCtxRuntime"},
	{c: "QJS_ABI_CTX_OFF_INT_COUNTER", br: "CtxInterruptCounter", bl: "OffCtxInterruptCounter"},
	{c: "QJS_ABI_CTX_OFF_GLOBAL_OBJ", br: "CtxGlobalObj", bl: "OffCtxGlobalObj"},
	{c: "QJS_ABI_CTX_STD_ARR_PROTO_OFF", br: "CtxStdArrayProtoOff", bl: "OffCtxStdArrayProtoByte"},
	{c: "QJS_ABI_CTX_STD_ARR_PROTO_MASK", br: "CtxStdArrayProtoMask", bl: "MaskCtxStdArrayProto"},
	{c: "QJS_ABI_CTX_OFF_CLASS_PROTO", br: "CtxClassProto", bl: "OffCtxClassProto"},
	{c: "QJS_ABI_RT_OFF_PROTO_EPOCH", br: "RuntimeProtoEpoch", bl: "OffRTProtoEpoch"},
	{c: "QJS_ABI_RT_OFF_CUR_EXCEPTION", br: "RuntimeCurrentException", bl: "OffRTCurrentException"},
	{c: "QJS_ABI_TA_OFF_BUFFER", br: "TypedArrayBuffer", bl: "OffTypedArrayBuffer"},
	{c: "QJS_ABI_AB_OFF_DETACHED", br: "ArrayBufferDetached", bl: "OffArrayBufferDetached"},
	{c: "QJS_ABI_AB_OFF_IMMUTABLE", br: "ArrayBufferImmutable", bl: "OffArrayBufferImmutable"},
	{c: "QJS_ABI_SIZEOF_AOT_PROP_IC", br: "PropICSize", bl: "SizeofPropIC"},
	{c: "QJS_ABI_REFCOUNT_NEG_OFFSET", br: "RefcountNegOffset", bl: "RefcountNegOffset"},

	// JSClassID constants (indices 62..76).
	{c: "QJS_ABI_CLASS_OBJECT", br: "ClassObject", bl: "ClassObject", sec: "JSClassID constants"},
	{c: "QJS_ABI_CLASS_ARRAY", br: "ClassArray", bl: "ClassArray"},
	{c: "QJS_ABI_CLASS_BYTECODE_FUNC", br: "ClassBytecodeFunction", bl: "ClassBytecodeFunction"},
	{c: "QJS_ABI_CLASS_UINT8C_ARRAY", br: "ClassUint8CArray", bl: "ClassUint8CArray"},
	{c: "QJS_ABI_CLASS_INT8_ARRAY", br: "ClassInt8Array", bl: "ClassInt8Array"},
	{c: "QJS_ABI_CLASS_UINT8_ARRAY", br: "ClassUint8Array", bl: "ClassUint8Array"},
	{c: "QJS_ABI_CLASS_INT16_ARRAY", br: "ClassInt16Array", bl: "ClassInt16Array"},
	{c: "QJS_ABI_CLASS_UINT16_ARRAY", br: "ClassUint16Array", bl: "ClassUint16Array"},
	{c: "QJS_ABI_CLASS_INT32_ARRAY", br: "ClassInt32Array", bl: "ClassInt32Array"},
	{c: "QJS_ABI_CLASS_UINT32_ARRAY", br: "ClassUint32Array", bl: "ClassUint32Array"},
	{c: "QJS_ABI_CLASS_BIGINT64_ARRAY", br: "ClassBigInt64Array", bl: "ClassBigInt64Array"},
	{c: "QJS_ABI_CLASS_BIGUINT64_ARRAY", br: "ClassBigUint64Array", bl: "ClassBigUint64Array"},
	{c: "QJS_ABI_CLASS_FLOAT16_ARRAY", br: "ClassFloat16Array", bl: "ClassFloat16Array"},
	{c: "QJS_ABI_CLASS_FLOAT32_ARRAY", br: "ClassFloat32Array", bl: "ClassFloat32Array"},
	{c: "QJS_ABI_CLASS_FLOAT64_ARRAY", br: "ClassFloat64Array", bl: "ClassFloat64Array"},

	// Group 1: Phase 1 stack-frame PC tracking (indices 77..78).
	{
		c: "QJS_ABI_RT_OFF_CUR_STACK_FRAME", br: "RuntimeCurStackFrame", bl: "OffRTCurStackFrame", grp: 1,
		sec: "Phase 1 stack-frame PC tracking for exact Error.stack line:col",
	},
	{c: "QJS_ABI_SF_OFF_CUR_PC", br: "StackFrameCurPC", bl: "OffStackFrameCurPC", grp: 1},

	// Group 2: Phase 4 Tier 2 shared-memory guard fields (indices 79..81).
	{
		c: "QJS_ABI_SF_IS_CTOR_OFF", br: "StackFrameIsCtorOff", bl: "OffStackFrameIsCtorByte", grp: 2,
		sec: "Phase 4 Tier 2 shared-memory guard fields",
	},
	{c: "QJS_ABI_SF_IS_CTOR_MASK", br: "StackFrameIsCtorMask", bl: "MaskStackFrameIsCtor", grp: 2},
	{c: "QJS_ABI_AB_OFF_MAX_BYTE_LEN", br: "ArrayBufferMaxByteLen", bl: "OffArrayBufferMaxByteLen", grp: 2},

	// Group 3: Direct AOT->AOT call, Global IC, and Shape Transition IC fields (indices 82..97).
	{
		c: "QJS_ABI_OBJ_IS_PROTO_OFF", br: "ObjIsPrototypeOff", bl: "OffObjIsPrototypeByte", grp: 3,
		sec: "Direct AOT->AOT call, Global IC, and Shape Transition IC fields",
	},
	{c: "QJS_ABI_OBJ_IS_PROTO_MASK", br: "ObjIsPrototypeMask", bl: "MaskObjIsPrototype", grp: 3},
	{c: "QJS_ABI_CTX_OFF_GLOBAL_VAR_OBJ", br: "CtxGlobalVarObj", bl: "OffCtxGlobalVarObj", grp: 3},
	{c: "QJS_ABI_RT_OFF_STACK_LIMIT", br: "RuntimeStackLimit", bl: "OffRTStackLimit", grp: 3},
	{c: "QJS_ABI_RT_OFF_AOT_NEW_TARGET", br: "RuntimeAOTNewTarget", bl: "OffRTAOTNewTarget", grp: 3},
	{c: "QJS_ABI_BC_OFF_REALM", br: "BytecodeRealm", bl: "OffFuncBCRealm", grp: 3},
	{c: "QJS_ABI_BC_OFF_VAR_REF_COUNT", br: "BytecodeVarRefCount", bl: "OffFuncBCVarRefCount", grp: 3},
	{c: "QJS_ABI_BC_IS_STRICT_OFF", br: "BytecodeIsStrictOff", bl: "OffFuncBCIsStrictByte", grp: 3},
	{c: "QJS_ABI_BC_IS_STRICT_MASK", br: "BytecodeIsStrictMask", bl: "MaskFuncBCIsStrict", grp: 3},
	{c: "QJS_ABI_SIZEOF_STACK_FRAME", br: "StackFrameSize", bl: "SizeofStackFrame", grp: 3},
	{c: "QJS_ABI_SF_OFF_PREV_FRAME", br: "StackFramePrevFrame", bl: "OffStackFramePrevFrame", grp: 3},
	{c: "QJS_ABI_SF_OFF_CUR_FUNC", br: "StackFrameCurFunc", bl: "OffStackFrameCurFunc", grp: 3},
	{c: "QJS_ABI_SF_OFF_ARG_BUF", br: "StackFrameArgBuf", bl: "OffStackFrameArgBuf", grp: 3},
	{c: "QJS_ABI_SF_OFF_ARG_COUNT", br: "StackFrameArgCount", bl: "OffStackFrameArgCount", grp: 3},
	{c: "QJS_ABI_SF_IS_STRICT_OFF", br: "StackFrameIsStrictOff", bl: "OffStackFrameIsStrictByte", grp: 3},
	{c: "QJS_ABI_SF_IS_STRICT_MASK", br: "StackFrameIsStrictMask", bl: "MaskStackFrameIsStrict", grp: 3},

	// Group 4: Speculative Tier 1.5 recompilation budget field (index 98).
	{
		c: "QJS_ABI_BC_OFF_AOT_SPEC_BUDGET", br: "BytecodeAOTSpecBudget", bl: "OffFuncBCAOTSpecBudget", grp: 4,
		sec: "Speculative Tier 1.5 recompilation budget field",
	},

	// Group 5: Primitive string length, atom_type, and atom_array fields (indices 99..106).
	{
		c: "QJS_ABI_STR_OFF_LEN", br: "StrLen", bl: "OffStrLen", grp: 5,
		sec: "Primitive string length, atom_type, and typeof inline fast-path fields",
	},
	{c: "QJS_ABI_STR_LEN_SHIFT", br: "StrLenShift", bl: "StrLenShift", grp: 5},
	{c: "QJS_ABI_STR_LEN_MASK", br: "StrLenMask", bl: "StrLenMask", grp: 5},
	{c: "QJS_ABI_STR_ATOM_TYPE_OFF", br: "StrAtomTypeOff", bl: "OffStrAtomTypeByte", grp: 5},
	{c: "QJS_ABI_STR_ATOM_TYPE_MASK", br: "StrAtomTypeMask", bl: "MaskStrAtomType", grp: 5},
	{c: "QJS_ABI_STR_ATOM_TYPE_STRING", br: "StrAtomTypeString", bl: "ValStrAtomTypeString", grp: 5},
	{c: "QJS_ABI_ROPE_OFF_LEN", br: "RopeLen", bl: "OffRopeLen", grp: 5},
	{c: "QJS_ABI_RT_OFF_ATOM_ARRAY", br: "RuntimeAtomArray", bl: "OffRTAtomArray", grp: 5},

	// Group 6: Predefined typeof atom IDs (indices 107..114).
	{c: "QJS_ABI_ATOM_UNDEFINED", br: "AtomUndefined", bl: "AtomUndefined", grp: 6},
	{c: "QJS_ABI_ATOM_BOOLEAN", br: "AtomBoolean", bl: "AtomBoolean", grp: 6},
	{c: "QJS_ABI_ATOM_NUMBER", br: "AtomNumber", bl: "AtomNumber", grp: 6},
	{c: "QJS_ABI_ATOM_STRING", br: "AtomString", bl: "AtomString", grp: 6},
	{c: "QJS_ABI_ATOM_OBJECT", br: "AtomObject", bl: "AtomObject", grp: 6},
	{c: "QJS_ABI_ATOM_FUNCTION", br: "AtomFunction", bl: "AtomFunction", grp: 6},
	{c: "QJS_ABI_ATOM_SYMBOL", br: "AtomSymbol", bl: "AtomSymbol", grp: 6},
	{c: "QJS_ABI_ATOM_BIGINT", br: "AtomBigInt", bl: "AtomBigInt", grp: 6},

	// Group 7: JSString character buffer layout for charCodeAt intrinsic (indices 115..119).
	{
		c: "QJS_ABI_STR_IS_WIDE_OFF", br: "StrIsWideOff", bl: "OffStrIsWideByte", grp: 7,
		sec: "JSString character buffer layout for String.prototype.charCodeAt intrinsic",
	},
	{c: "QJS_ABI_STR_IS_WIDE_MASK", br: "StrIsWideMask", bl: "MaskStrIsWide", grp: 7},
	{c: "QJS_ABI_STR_KIND_OFF", br: "StrKindOff", bl: "OffStrKindByte", grp: 7},
	{c: "QJS_ABI_STR_KIND_MASK", br: "StrKindMask", bl: "MaskStrKind", grp: 7},
	{c: "QJS_ABI_STR_OFF_BUF8", br: "StrBuf8", bl: "OffStrBuf8", grp: 7},

	// Group 8: Tier 1.5 global constant guard cells (index 120).
	{
		c: "QJS_ABI_RT_OFF_AOT_GCONST", br: "RuntimeAOTGConst", bl: "OffRTAOTGConst", grp: 8,
		sec: "Tier 1.5 global constant guard cell table (JSRuntime.aot_gconst)",
	},

	// Group 9: element kind of fast arrays and the Tier 1 slot behind a Tier 2 guard (indices 121..123).
	{
		c: "QJS_ABI_OBJ_NUM_ELEMS_OFF", br: "ObjNumElemsOff", bl: "OffObjNumElemsByte", grp: 9,
		sec: "Fast array element kind (JSObject.aot_num_elems) and JSFunctionBytecode.aot_fallback_slot",
	},
	{c: "QJS_ABI_OBJ_NUM_ELEMS_MASK", br: "ObjNumElemsMask", bl: "MaskObjNumElems", grp: 9},
	{c: "QJS_ABI_BC_OFF_AOT_FALLBACK_SLOT", br: "BytecodeAOTFallbackSlot", bl: "OffFuncBCAOTFallbackSlot", grp: 9},

	// Group 10: a linearized rope caches its entire string on the left.
	{
		c: "QJS_ABI_ROPE_OFF_LEFT", br: "RopeLeft", bl: "OffRopeLeft", grp: 10,
		sec: "JSStringRope left child (cached string after linearization)",
	},
}

func main() {
	root, err := findRepoRoot()
	if err != nil {
		log.Fatalf("genabi: %v", err)
	}

	if err := writeFile(filepath.Join(root, "internal/qjswasm/aot_abi_enum.h"), genCHeader()); err != nil {
		log.Fatalf("genabi: write C header: %v", err)
	}

	if err := writeGoFile(filepath.Join(root, "internal/aotbridge/abi_offsets_gen.go"), genBridgeGo()); err != nil {
		log.Fatalf("genabi: write bridge go: %v", err)
	}

	if err := writeGoFile(filepath.Join(root, "aot/internal/rtabi/abi_gen.go"), genRTABIGo()); err != nil {
		log.Fatalf("genabi: write rtabi go: %v", err)
	}
}

func findRepoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("getwd: %w", err)
	}

	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("go.mod not found above %s", dir)
		}

		dir = parent
	}
}

func baseFieldCount() int {
	n := minABIHeaderFields

	for _, f := range abiFields {
		if f.grp == 0 {
			n++
		}
	}

	return n
}

func genCHeader() []byte {
	var b bytes.Buffer

	b.WriteString("/* Code generated by internal/aotbridge/cmd/genabi; DO NOT EDIT. */\n\n")
	fmt.Fprintf(&b, "#define QJS_ABI_CURRENT_VERSION %du\n\n", abiVersion)
	b.WriteString("enum {\n")
	b.WriteString("    QJS_ABI_VERSION                = 0,\n")
	b.WriteString("    QJS_ABI_FIELD_COUNT            = 1,\n")
	b.WriteString("    QJS_ABI_HASH_LO                = 2,\n")
	b.WriteString("    QJS_ABI_HASH_HI                = 3,\n")

	for i, f := range abiFields {
		if f.sec != "" {
			fmt.Fprintf(&b, "\n    /* %s */\n", f.sec)
		}

		idx := minABIHeaderFields + i
		pad := max(1, 31-len(f.c))
		fmt.Fprintf(&b, "    %s%s= %d,\n", f.c, strings.Repeat(" ", pad), idx)
	}

	total := minABIHeaderFields + len(abiFields)
	fmt.Fprintf(&b, "\n    QJS_ABI_NUM_FIELDS             = %d\n", total)
	b.WriteString("};\n")

	return b.Bytes()
}

func genBridgeGo() []byte {
	var b bytes.Buffer

	b.WriteString("// Code generated by internal/aotbridge/cmd/genabi; DO NOT EDIT.\n\n")
	b.WriteString("package aotbridge\n\n")

	b.WriteString("// ABIOffsets holds the dynamic QuickJS-NG C struct offsets, NaN-boxing\n")
	b.WriteString("// constants, class IDs, and deterministic layout hash reported by\n")
	b.WriteString("// QJS_GetABIOffsets at runtime startup.\n")
	b.WriteString("type ABIOffsets struct {\n")
	b.WriteString("\tVersion    uint32\n")
	b.WriteString("\tFieldCount uint32\n")
	b.WriteString("\tHash       uint64\n")
	b.WriteString("\tRaw        []uint32\n")

	for _, f := range abiFields {
		if f.sec != "" {
			fmt.Fprintf(&b, "\n\t// %s.\n", f.sec)
		}

		fmt.Fprintf(&b, "\t%s %s\n", f.br, f.goType())
	}

	b.WriteString("}\n\n")

	b.WriteString("const (\n")
	fmt.Fprintf(&b, "\tabiFieldCount = %d\n\n", baseFieldCount())

	for i, f := range abiFields {
		fmt.Fprintf(&b, "\tabi%s = %d\n", f.br, minABIHeaderFields+i)
	}

	b.WriteString(")\n\n")

	b.WriteString("func populateABIOffsets(out *ABIOffsets, raw []uint32) {\n")
	writeGroupAssignments(&b, "out", true)
	b.WriteString("}\n")

	return b.Bytes()
}

func genRTABIGo() []byte {
	var b bytes.Buffer

	b.WriteString("// Code generated by internal/aotbridge/cmd/genabi; DO NOT EDIT.\n\n")
	b.WriteString("package rtabi\n\n")

	fmt.Fprintf(&b, "// MinABIFields is the minimum number of uint32 entries returned by\n")
	fmt.Fprintf(&b, "// QJS_GetABIOffsets for ABI version %d.\n", abiVersion)
	fmt.Fprintf(&b, "const MinABIFields = %d\n\n", baseFieldCount())

	b.WriteString("// ABI holds the QuickJS-NG C struct layout and tag constants discovered\n")
	b.WriteString("// dynamically from qjs.wasm via QJS_GetABIOffsets.\n")
	b.WriteString("type ABI struct {\n")
	b.WriteString("\tVersion uint32\n")
	b.WriteString("\tHash    uint64\n")

	for _, f := range abiFields {
		if f.sec != "" {
			fmt.Fprintf(&b, "\n\t// %s.\n", f.sec)
		}

		fmt.Fprintf(&b, "\t%s %s\n", f.bl, f.goType())
	}

	b.WriteString("}\n\n")

	b.WriteString("func populateABI(abi *ABI, raw []uint32) {\n")
	writeGroupAssignments(&b, "abi", false)
	b.WriteString("}\n")

	return b.Bytes()
}

func writeGroupAssignments(b *bytes.Buffer, dst string, isBridge bool) {
	maxGroup := 0

	for _, f := range abiFields {
		if f.grp > maxGroup {
			maxGroup = f.grp
		}
	}

	for g := 0; g <= maxGroup; g++ {
		lastIdx := -1

		for i, f := range abiFields {
			if f.grp == g {
				lastIdx = minABIHeaderFields + i
			}
		}

		if lastIdx < 0 {
			continue
		}

		indent := "\t"

		if g > 0 {
			fmt.Fprintf(b, "\n\tif len(raw) > %d {\n", lastIdx)

			indent = "\t\t"
		}

		for i, f := range abiFields {
			if f.grp != g {
				continue
			}

			name := f.bl
			idxExpr := strconv.Itoa(minABIHeaderFields + i)

			if isBridge {
				name = f.br
				idxExpr = "abi" + f.br
			}

			valExpr := fmt.Sprintf("raw[%s]", idxExpr)
			if f.signed {
				valExpr = fmt.Sprintf("int32(%s)", valExpr)
			}

			fmt.Fprintf(b, "%s%s.%s = %s\n", indent, dst, name, valExpr)
		}

		if g > 0 {
			b.WriteString("\t}\n")
		}
	}
}

func writeGoFile(path string, src []byte) error {
	formatted, err := format.Source(src)
	if err != nil {
		return fmt.Errorf("format %s: %w\n%s", path, err, src)
	}

	return writeFile(path, formatted)
}

func writeFile(path string, data []byte) error {
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}

	return nil
}
