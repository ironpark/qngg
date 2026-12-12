// Package wasmenc provides shared Core WebAssembly and SIMD128 binary encoding
// constants and low-level section/LEB128/body writers used by the baseline,
// Tier 2 (wasmgen), and RegExp JIT compilers.
package wasmenc

// Value, reference, composite, and block type bytes.
const (
	TypeI32     byte = 0x7f
	TypeI64     byte = 0x7e
	TypeF32     byte = 0x7d
	TypeF64     byte = 0x7c
	TypeV128    byte = 0x7b
	TypeFuncRef byte = 0x70
	TypeFunc    byte = 0x60
	TypeVoid    byte = 0x40
)

// Binary section IDs.
const (
	SecType     byte = 1
	SecImport   byte = 2
	SecFunction byte = 3
	SecMemory   byte = 5
	SecGlobal   byte = 6
	SecExport   byte = 7
	SecCode     byte = 10
)

// Import and export external kind bytes.
const (
	ExternFunc   byte = 0x00
	ExternTable  byte = 0x01
	ExternMemory byte = 0x02
	ExternGlobal byte = 0x03
)

// Core WebAssembly instruction opcodes.
const (
	OpUnreachable  byte = 0x00
	OpBlock        byte = 0x02
	OpLoop         byte = 0x03
	OpIf           byte = 0x04
	OpElse         byte = 0x05
	OpEnd          byte = 0x0b
	OpBr           byte = 0x0c
	OpBrIf         byte = 0x0d
	OpBrTable      byte = 0x0e
	OpReturn       byte = 0x0f
	OpCall         byte = 0x10
	OpCallIndirect byte = 0x11
	OpReturnCall   byte = 0x12
	OpDrop         byte = 0x1a
	OpSelect       byte = 0x1b

	OpLocalGet  byte = 0x20
	OpLocalSet  byte = 0x21
	OpLocalTee  byte = 0x22
	OpGlobalGet byte = 0x23
	OpGlobalSet byte = 0x24

	OpI32Load    byte = 0x28
	OpI64Load    byte = 0x29
	OpF32Load    byte = 0x2a
	OpF64Load    byte = 0x2b
	OpI32Load8S  byte = 0x2c
	OpI32Load8U  byte = 0x2d
	OpI32Load16S byte = 0x2e
	OpI32Load16U byte = 0x2f
	OpI32Store   byte = 0x36
	OpI64Store   byte = 0x37
	OpF32Store   byte = 0x38
	OpF64Store   byte = 0x39
	OpI32Store8  byte = 0x3a
	OpI32Store16 byte = 0x3b
	OpMemorySize byte = 0x3f
	OpMemoryGrow byte = 0x40

	OpI32Const byte = 0x41
	OpI64Const byte = 0x42
	OpF64Const byte = 0x44

	OpI32Eqz byte = 0x45
	OpI32Eq  byte = 0x46
	OpI32Ne  byte = 0x47
	OpI32LtS byte = 0x48
	OpI32LtU byte = 0x49
	OpI32GtS byte = 0x4a
	OpI32GtU byte = 0x4b
	OpI32LeS byte = 0x4c
	OpI32LeU byte = 0x4d
	OpI32GeS byte = 0x4e
	OpI32GeU byte = 0x4f

	OpI64Eqz byte = 0x50
	OpI64Eq  byte = 0x51
	OpI64Ne  byte = 0x52
	OpI64LtS byte = 0x53
	OpI64LtU byte = 0x54
	OpI64GtS byte = 0x55
	OpI64GtU byte = 0x56
	OpI64LeS byte = 0x57
	OpI64LeU byte = 0x58
	OpI64GeS byte = 0x59
	OpI64GeU byte = 0x5a

	OpF64Eq byte = 0x61
	OpF64Ne byte = 0x62
	OpF64Lt byte = 0x63
	OpF64Gt byte = 0x64
	OpF64Le byte = 0x65
	OpF64Ge byte = 0x66

	OpI32Clz  byte = 0x67
	OpI32Ctz  byte = 0x68
	OpI32Add  byte = 0x6a
	OpI32Sub  byte = 0x6b
	OpI32Mul  byte = 0x6c
	OpI32RemS byte = 0x6f
	OpI32RemU byte = 0x70
	OpI32And  byte = 0x71
	OpI32Or   byte = 0x72
	OpI32Xor  byte = 0x73
	OpI32Shl  byte = 0x74
	OpI32ShrS byte = 0x75
	OpI32ShrU byte = 0x76

	OpI64Clz  byte = 0x79
	OpI64Add  byte = 0x7c
	OpI64Sub  byte = 0x7d
	OpI64Mul  byte = 0x7e
	OpI64And  byte = 0x83
	OpI64Or   byte = 0x84
	OpI64Xor  byte = 0x85
	OpI64Shl  byte = 0x86
	OpI64ShrS byte = 0x87
	OpI64ShrU byte = 0x88

	OpF64Abs      byte = 0x99
	OpF64Neg      byte = 0x9a
	OpF64Ceil     byte = 0x9b
	OpF64Floor    byte = 0x9c
	OpF64Trunc    byte = 0x9d
	OpF64Nearest  byte = 0x9e
	OpF64Sqrt     byte = 0x9f
	OpF64Add      byte = 0xa0
	OpF64Sub      byte = 0xa1
	OpF64Mul      byte = 0xa2
	OpF64Div      byte = 0xa3
	OpF64Min      byte = 0xa4
	OpF64Max      byte = 0xa5
	OpF64Copysign byte = 0xa6

	OpI32WrapI64        byte = 0xa7
	OpI64ExtendI32S     byte = 0xac
	OpI64ExtendI32U     byte = 0xad
	OpF32DemoteF64      byte = 0xb6
	OpF64ConvertI32S    byte = 0xb7
	OpF64ConvertI32U    byte = 0xb8
	OpF64ConvertI64S    byte = 0xb9
	OpF64PromoteF32     byte = 0xbb
	OpI64ReinterpretF64 byte = 0xbd
	OpF64ReinterpretI64 byte = 0xbf

	OpPrefixFC byte = 0xfc
	OpPrefixFD byte = 0xfd
)

// 0xfc-prefixed sub-opcodes (ULEB128-encoded after OpPrefixFC).
const (
	FCI32TruncSatF64S uint32 = 2
	FCI32TruncSatF64U uint32 = 3
	FCI64TruncSatF64S uint32 = 6
	FCI64TruncSatF64U uint32 = 7
	FCMemoryFill      uint32 = 11
)

// 0xfd-prefixed WebAssembly SIMD128 sub-opcodes (ULEB128-encoded after OpPrefixFD).
const (
	FDV128Load      uint32 = 0
	FDV128Load16x4S uint32 = 3
	FDV128Load16x4U uint32 = 4
	FDV128Store     uint32 = 11
	FDV128Const     uint32 = 12

	FDI8x16Swizzle uint32 = 14
	FDI8x16Splat   uint32 = 15
	FDI16x8Splat   uint32 = 16
	FDI32x4Splat   uint32 = 17
	FDF32x4Splat   uint32 = 19
	FDF64x2Splat   uint32 = 20

	FDI32x4ExtractLane uint32 = 27
	FDI32x4ReplaceLane uint32 = 28
	FDF64x2ReplaceLane uint32 = 34

	FDI8x16Eq  uint32 = 35
	FDI8x16Ne  uint32 = 36
	FDI8x16LeU uint32 = 42
	FDI8x16GeU uint32 = 44
	FDI16x8Eq  uint32 = 45
	FDI16x8Ne  uint32 = 46
	FDI16x8LeU uint32 = 52

	FDV128Not uint32 = 77
	FDV128And uint32 = 78
	FDV128Or  uint32 = 80
	FDV128Xor uint32 = 81

	FDV128Store64Lane      uint32 = 91
	FDV128Load32Zero       uint32 = 92
	FDV128Load64Zero       uint32 = 93
	FDF32x4DemoteF64x2Zero uint32 = 94
	FDF64x2PromoteLowF32x4 uint32 = 95

	FDI8x16Neg     uint32 = 97
	FDI8x16Bitmask uint32 = 100
	FDF32x4Ceil    uint32 = 103
	FDF32x4Floor   uint32 = 104
	FDF32x4Trunc   uint32 = 105
	FDI8x16Shl     uint32 = 107
	FDI8x16ShrS    uint32 = 108
	FDI8x16ShrU    uint32 = 109
	FDI8x16Add     uint32 = 110
	FDI8x16AddSatU uint32 = 112
	FDI8x16Sub     uint32 = 113
	FDI8x16SubSatU uint32 = 115

	FDF64x2Ceil  uint32 = 116
	FDF64x2Floor uint32 = 117
	FDF64x2Trunc uint32 = 122

	FDI16x8Neg             uint32 = 129
	FDI16x8Bitmask         uint32 = 132
	FDI16x8ExtendLowI8x16S uint32 = 135
	FDI16x8ExtendLowI8x16U uint32 = 137
	FDI16x8Shl             uint32 = 139
	FDI16x8ShrS            uint32 = 140
	FDI16x8ShrU            uint32 = 141
	FDI16x8Add             uint32 = 142
	FDI16x8Sub             uint32 = 145
	FDI16x8Mul             uint32 = 149

	FDI32x4Abs             uint32 = 160
	FDI32x4Neg             uint32 = 161
	FDI32x4ExtendLowI16x8S uint32 = 167
	FDI32x4ExtendLowI16x8U uint32 = 169
	FDI32x4Shl             uint32 = 171
	FDI32x4ShrS            uint32 = 172
	FDI32x4ShrU            uint32 = 173
	FDI32x4Add             uint32 = 174
	FDI32x4Sub             uint32 = 177
	FDI32x4Mul             uint32 = 181

	FDF32x4Abs  uint32 = 224
	FDF32x4Neg  uint32 = 225
	FDF32x4Sqrt uint32 = 227
	FDF32x4Add  uint32 = 228
	FDF32x4Sub  uint32 = 229
	FDF32x4Mul  uint32 = 230
	FDF32x4Div  uint32 = 231
	FDF32x4Min  uint32 = 232
	FDF32x4Max  uint32 = 233

	FDF64x2Abs  uint32 = 236
	FDF64x2Neg  uint32 = 237
	FDF64x2Sqrt uint32 = 239
	FDF64x2Add  uint32 = 240
	FDF64x2Sub  uint32 = 241
	FDF64x2Mul  uint32 = 242
	FDF64x2Div  uint32 = 243
	FDF64x2Min  uint32 = 244
	FDF64x2Max  uint32 = 245

	FDF64x2ConvertLowI32x4S uint32 = 254
	FDF64x2ConvertLowI32x4U uint32 = 255
)

// LocalRun is a run-length encoded entry of a function's local declarations.
type LocalRun struct {
	Count uint32
	Type  byte
}

// AppendHeader appends the 8-byte WebAssembly binary magic and version 1 header.
func AppendHeader(dst []byte) []byte {
	return append(dst, 0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00)
}

// AppendULEB appends an unsigned LEB128 integer to dst.
func AppendULEB(dst []byte, v uint64) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7

		if v == 0 {
			return append(dst, b)
		}

		dst = append(dst, b|0x80)
	}
}

// AppendSLEB appends a signed LEB128 integer to dst.
func AppendSLEB(dst []byte, v int64) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7

		if (v == 0 && b&0x40 == 0) || (v == -1 && b&0x40 != 0) {
			return append(dst, b)
		}

		dst = append(dst, b|0x80)
	}
}

// AppendName appends a length-prefixed UTF-8 WebAssembly name to dst.
func AppendName(dst []byte, s string) []byte {
	dst = AppendULEB(dst, uint64(len(s)))

	return append(dst, s...)
}

// AppendSection appends a WebAssembly section with id and length-prefixed payload.
func AppendSection(dst []byte, id byte, payload []byte) []byte {
	dst = append(dst, id)
	dst = AppendULEB(dst, uint64(len(payload)))

	return append(dst, payload...)
}

// AppendVector appends a count-prefixed vector of encoded items to dst.
func AppendVector[T any](dst []byte, items []T, enc func([]byte, T) []byte) []byte {
	dst = AppendULEB(dst, uint64(len(items)))
	for _, it := range items {
		dst = enc(dst, it)
	}

	return dst
}

// AppendFuncType appends a 0x60 function type entry with parameter and result value types.
func AppendFuncType(dst []byte, params, results []byte) []byte {
	dst = append(dst, TypeFunc)
	dst = AppendULEB(dst, uint64(len(params)))
	dst = append(dst, params...)
	dst = AppendULEB(dst, uint64(len(results)))

	return append(dst, results...)
}

// AppendFuncTypeIndices encodes a WebAssembly function section payload from type indices.
func AppendFuncTypeIndices(dst []byte, typeIdxs []uint32) []byte {
	return AppendVector(dst, typeIdxs, func(d []byte, idx uint32) []byte {
		return AppendULEB(d, uint64(idx))
	})
}

// CompressLocals run-length encodes a flat slice of local value type bytes.
func CompressLocals(types []byte) []LocalRun {
	var out []LocalRun

	for _, t := range types {
		if n := len(out); n > 0 && out[n-1].Type == t {
			out[n-1].Count++

			continue
		}

		out = append(out, LocalRun{Count: 1, Type: t})
	}

	return out
}

// AppendFuncBody appends a single size-prefixed code section function entry
// (local runs, instruction bytes, and trailing OpEnd) to dst.
func AppendFuncBody(dst []byte, locals []LocalRun, body []byte) []byte {
	var header [32]byte

	fb := header[:0]

	fb = AppendULEB(fb, uint64(len(locals)))
	for _, r := range locals {
		fb = AppendULEB(fb, uint64(r.Count))
		fb = append(fb, r.Type)
	}

	dst = AppendULEB(dst, uint64(len(fb)+len(body)+1))
	dst = append(dst, fb...)
	dst = append(dst, body...)

	return append(dst, OpEnd)
}
