package wasmgen

import (
	"encoding/binary"
	"math"
	"slices"
)

// Core WebAssembly binary encoding: the handful of section, type and opcode
// constants this package needs, a module writer and an instruction buffer
// whose function references are resolved only when the module is
// assembled (the import count is known only after every body is lowered).

// Value and block types.
const (
	tI32  byte = 0x7f
	tI64  byte = 0x7e
	tF32  byte = 0x7d
	tF64  byte = 0x7c
	tV128 byte = 0x7b
	tVoid byte = 0x40
)

// Sections and external kinds.
const (
	secType     byte = 1
	secImport   byte = 2
	secFunction byte = 3
	secMemory   byte = 5
	secGlobal   byte = 6
	secExport   byte = 7
	secCode     byte = 10

	externFunc   byte = 0x00
	externMemory byte = 0x02
	externGlobal byte = 0x03
)

// Opcodes.
const (
	opUnreachable byte = 0x00
	opBlock       byte = 0x02
	opLoop        byte = 0x03
	opIf          byte = 0x04
	opElse        byte = 0x05
	opEnd         byte = 0x0b
	opBr          byte = 0x0c
	opBrIf        byte = 0x0d
	opReturn      byte = 0x0f
	opCall        byte = 0x10
	opReturnCall  byte = 0x12
	opDrop        byte = 0x1a
	opSelect      byte = 0x1b

	opLocalGet  byte = 0x20
	opLocalSet  byte = 0x21
	opLocalTee  byte = 0x22
	opGlobalGet byte = 0x23
	opGlobalSet byte = 0x24

	opI32Load    byte = 0x28
	opI64Load    byte = 0x29
	opF32Load    byte = 0x2a
	opF64Load    byte = 0x2b
	opI32Load8S  byte = 0x2c
	opI32Load8U  byte = 0x2d
	opI32Load16S byte = 0x2e
	opI32Load16U byte = 0x2f
	opI32Store   byte = 0x36
	opF32Store   byte = 0x38
	opF64Store   byte = 0x39
	opI32Store8  byte = 0x3a
	opI32Store16 byte = 0x3b
	opMemorySize byte = 0x3f
	opMemoryGrow byte = 0x40

	opI32Const byte = 0x41
	opI64Const byte = 0x42
	opF64Const byte = 0x44

	opI32Eqz byte = 0x45
	opI32Eq  byte = 0x46
	opI32Ne  byte = 0x47
	opI32LtS byte = 0x48
	opI32LtU byte = 0x49
	opI32GtS byte = 0x4a
	opI32GtU byte = 0x4b
	opI32LeU byte = 0x4d
	opI32GeS byte = 0x4e
	opI32GeU byte = 0x4f
	opI64Eqz byte = 0x50
	opI64Eq  byte = 0x51
	opI64Ne  byte = 0x52
	opI64LtS byte = 0x53
	opI64LtU byte = 0x54
	opI64GtU byte = 0x56
	opI64LeU byte = 0x58
	opI64GeS byte = 0x59
	opI64GeU byte = 0x5a

	opF64Eq byte = 0x61
	opF64Ne byte = 0x62
	opF64Lt byte = 0x63
	opF64Gt byte = 0x64
	opF64Le byte = 0x65
	opF64Ge byte = 0x66

	opI32Clz  byte = 0x67
	opI32Add  byte = 0x6a
	opI32Sub  byte = 0x6b
	opI32Mul  byte = 0x6c
	opI32RemU byte = 0x70
	opI32And  byte = 0x71
	opI32Or   byte = 0x72
	opI32Xor  byte = 0x73
	opI32Shl  byte = 0x74
	opI32ShrS byte = 0x75
	opI32ShrU byte = 0x76

	opI64Clz  byte = 0x79
	opI64Add  byte = 0x7c
	opI64Sub  byte = 0x7d
	opI64And  byte = 0x83
	opI64Or   byte = 0x84
	opI64Shl  byte = 0x86
	opI64ShrU byte = 0x88

	opF64Abs      byte = 0x99
	opF64Neg      byte = 0x9a
	opF64Ceil     byte = 0x9b
	opF64Floor    byte = 0x9c
	opF64Trunc    byte = 0x9d
	opF64Nearest  byte = 0x9e
	opF64Sqrt     byte = 0x9f
	opF64Add      byte = 0xa0
	opF64Sub      byte = 0xa1
	opF64Mul      byte = 0xa2
	opF64Div      byte = 0xa3
	opF64Min      byte = 0xa4
	opF64Max      byte = 0xa5
	opF64Copysign byte = 0xa6

	opI32WrapI64        byte = 0xa7
	opI64ExtendI32U     byte = 0xad
	opF32DemoteF64      byte = 0xb6
	opF64ConvertI32S    byte = 0xb7
	opF64ConvertI32U    byte = 0xb8
	opF64PromoteF32     byte = 0xbb
	opI64ReinterpretF64 byte = 0xbd
	opF64ReinterpretI64 byte = 0xbf

	opPrefixFC byte = 0xfc
	opPrefixFD byte = 0xfd
)

// 0xfc-prefixed sub-opcodes.
const (
	fcI32TruncSatF64S uint32 = 2
	fcI32TruncSatF64U uint32 = 3
	fcI64TruncSatF64S uint32 = 6
	fcI64TruncSatF64U uint32 = 7
	fcMemoryFill      uint32 = 11
)

// 0xfd-prefixed WebAssembly SIMD128 sub-opcodes (ULEB128-encoded after 0xfd).
const (
	fdV128Load      uint32 = 0
	fdV128Load16x4S uint32 = 3
	fdV128Load16x4U uint32 = 4
	fdV128Store     uint32 = 11
	fdV128Const     uint32 = 12

	fdI8x16Splat uint32 = 15
	fdI16x8Splat uint32 = 16
	fdI32x4Splat uint32 = 17
	fdF32x4Splat uint32 = 19
	fdF64x2Splat uint32 = 20

	fdI32x4ExtractLane uint32 = 27
	fdI32x4ReplaceLane uint32 = 28
	fdF64x2ReplaceLane uint32 = 34

	fdV128Not uint32 = 77
	fdV128And uint32 = 78
	fdV128Or  uint32 = 80
	fdV128Xor uint32 = 81

	fdV128Store64Lane      uint32 = 91
	fdV128Load32Zero       uint32 = 92
	fdV128Load64Zero       uint32 = 93
	fdF32x4DemoteF64x2Zero uint32 = 94
	fdF64x2PromoteLowF32x4 uint32 = 95

	fdI8x16Neg     uint32 = 97
	fdF32x4Ceil    uint32 = 103
	fdF32x4Floor   uint32 = 104
	fdF32x4Trunc   uint32 = 105
	fdI8x16Shl     uint32 = 107
	fdI8x16ShrS    uint32 = 108
	fdI8x16ShrU    uint32 = 109
	fdI8x16Add     uint32 = 110
	fdI8x16AddSatU uint32 = 112
	fdI8x16Sub     uint32 = 113
	fdI8x16SubSatU uint32 = 115

	fdF64x2Ceil  uint32 = 116
	fdF64x2Floor uint32 = 117
	fdF64x2Trunc uint32 = 122

	fdI16x8Neg             uint32 = 129
	fdI16x8ExtendLowI8x16S uint32 = 135
	fdI16x8ExtendLowI8x16U uint32 = 137
	fdI16x8Shl             uint32 = 139
	fdI16x8ShrS            uint32 = 140
	fdI16x8ShrU            uint32 = 141
	fdI16x8Add             uint32 = 142
	fdI16x8Sub             uint32 = 145
	fdI16x8Mul             uint32 = 149

	fdI32x4Abs             uint32 = 160
	fdI32x4Neg             uint32 = 161
	fdI32x4ExtendLowI16x8S uint32 = 167
	fdI32x4ExtendLowI16x8U uint32 = 169
	fdI32x4Shl             uint32 = 171
	fdI32x4ShrS            uint32 = 172
	fdI32x4ShrU            uint32 = 173
	fdI32x4Add             uint32 = 174
	fdI32x4Sub             uint32 = 177
	fdI32x4Mul             uint32 = 181

	fdF32x4Abs  uint32 = 224
	fdF32x4Neg  uint32 = 225
	fdF32x4Sqrt uint32 = 227
	fdF32x4Add  uint32 = 228
	fdF32x4Sub  uint32 = 229
	fdF32x4Mul  uint32 = 230
	fdF32x4Div  uint32 = 231
	fdF32x4Min  uint32 = 232
	fdF32x4Max  uint32 = 233

	fdF64x2Abs  uint32 = 236
	fdF64x2Neg  uint32 = 237
	fdF64x2Sqrt uint32 = 239
	fdF64x2Add  uint32 = 240
	fdF64x2Sub  uint32 = 241
	fdF64x2Mul  uint32 = 242
	fdF64x2Div  uint32 = 243
	fdF64x2Min  uint32 = 244
	fdF64x2Max  uint32 = 245

	fdF64x2ConvertLowI32x4S uint32 = 254
	fdF64x2ConvertLowI32x4U uint32 = 255
)

// Global indices: the module defines exactly these two globals.
const (
	globalHeap uint32 = 0
	globalBail uint32 = 1
)

// Engine limits enforced by Wasmtime's validator (wasmparser). Emit
// reports a function that would exceed them instead of producing a module
// that does not validate.
const (
	maxFuncParams = MaxParams
	maxFuncLocals = MaxLocals // parameters included
)

// funcRef names a function before the module's index space is fixed.
type funcRef struct {
	kind  refKind
	index int // Hosts index for refHost, ir.Func.Index for refFunc
}

type refKind uint8

const (
	refHost     refKind = iota + 1 // an imported Host
	refFunc                        // a compiled ir.Func
	refAlloc                       // the internal arena allocator
	refPollInt                     // "qjs"."qjs_rt_poll_interrupt" in shared mode
	refFastMath                    // internal fast-math helper (fastMathKind index)
)

// fixup is a function index still to be encoded at offset at of a body.
type fixup struct {
	at  int
	ref funcRef
}

// code is an instruction sequence under construction.
type code struct {
	b      []byte
	fixups []fixup // ascending offsets
}

func (c *code) op(o ...byte) { c.b = append(c.b, o...) }
func (c *code) u32(v uint32) { c.b = appendULEB(c.b, uint64(v)) }

func (c *code) fc(sub uint32) {
	c.op(opPrefixFC)
	c.u32(sub)
}

func (c *code) fd(sub uint32) {
	c.op(opPrefixFD)
	c.u32(sub)
}

func (c *code) fdMem(sub, align, off uint32) {
	c.fd(sub)
	c.u32(align)
	c.u32(off)
}

func (c *code) fdMemLane(sub, align, off uint32, lane byte) {
	c.fd(sub)
	c.u32(align)
	c.u32(off)
	c.op(lane)
}

func (c *code) fdLane(sub uint32, lane byte) {
	c.fd(sub)
	c.op(lane)
}

func (c *code) v128ConstF64(lo, hi float64) {
	c.fd(fdV128Const)
	c.b = binary.LittleEndian.AppendUint64(c.b, math.Float64bits(lo))
	c.b = binary.LittleEndian.AppendUint64(c.b, math.Float64bits(hi))
}

func (c *code) v128ConstF32(l0, l1, l2, l3 float32) {
	c.fd(fdV128Const)
	c.b = binary.LittleEndian.AppendUint32(c.b, math.Float32bits(l0))
	c.b = binary.LittleEndian.AppendUint32(c.b, math.Float32bits(l1))
	c.b = binary.LittleEndian.AppendUint32(c.b, math.Float32bits(l2))
	c.b = binary.LittleEndian.AppendUint32(c.b, math.Float32bits(l3))
}

func (c *code) v128ConstI32(l0, l1, l2, l3 int32) {
	c.fd(fdV128Const)
	c.b = binary.LittleEndian.AppendUint32(c.b, uint32(l0))
	c.b = binary.LittleEndian.AppendUint32(c.b, uint32(l1))
	c.b = binary.LittleEndian.AppendUint32(c.b, uint32(l2))
	c.b = binary.LittleEndian.AppendUint32(c.b, uint32(l3))
}

func (c *code) v128ConstI16(lanes [8]int16) {
	c.fd(fdV128Const)

	for _, l := range lanes {
		c.b = binary.LittleEndian.AppendUint16(c.b, uint16(l))
	}
}

func (c *code) v128ConstI8(lanes [16]int8) {
	c.fd(fdV128Const)

	for _, l := range lanes {
		c.b = append(c.b, byte(l))
	}
}

func (c *code) i32Const(v int32) {
	c.op(opI32Const)
	c.b = appendSLEB(c.b, int64(v))
}

func (c *code) i64Const(v int64) {
	c.op(opI64Const)
	c.b = appendSLEB(c.b, v)
}

func (c *code) u64Const(v uint64) { c.i64Const(int64(v)) }

func (c *code) f64Const(v float64) {
	c.op(opF64Const)
	c.b = binary.LittleEndian.AppendUint64(c.b, math.Float64bits(v))
}

func (c *code) localGet(i uint32) { c.op(opLocalGet); c.u32(i) }
func (c *code) localSet(i uint32) { c.op(opLocalSet); c.u32(i) }
func (c *code) localTee(i uint32) { c.op(opLocalTee); c.u32(i) }

func (c *code) globalGet(i uint32) { c.op(opGlobalGet); c.u32(i) }
func (c *code) globalSet(i uint32) { c.op(opGlobalSet); c.u32(i) }

// structured opens a block, loop or if with block type bt.
func (c *code) structured(o, bt byte) { c.op(o, bt) }
func (c *code) end()                  { c.op(opEnd) }
func (c *code) br(depth uint32)       { c.op(opBr); c.u32(depth) }
func (c *code) brIf(depth uint32)     { c.op(opBrIf); c.u32(depth) }

// mem emits a load or store with natural alignment 2^align and offset 0.
func (c *code) mem(o byte, align uint32) {
	c.op(o)
	c.u32(align)
	c.u32(0)
}

// memOff emits a load or store with alignment 2^align and byte offset off.
func (c *code) memOff(o byte, align, off uint32) {
	c.op(o)
	c.u32(align)
	c.u32(off)
}

// call emits op (call or return_call) to ref.
func (c *code) call(o byte, ref funcRef) {
	c.op(o)
	c.fixups = append(c.fixups, fixup{at: len(c.b), ref: ref})
}

// bail stores code into $bail and traps.
func (c *code) bail(code int32) {
	c.i32Const(code)
	c.globalSet(globalBail)
	c.op(opUnreachable)
}

// resolve returns the body bytes with every function reference encoded.
func (c *code) resolve(index func(funcRef) uint32) []byte {
	out := make([]byte, 0, len(c.b)+3*len(c.fixups))
	prev := 0

	for _, fx := range c.fixups {
		out = append(out, c.b[prev:fx.at]...)
		out = appendULEB(out, uint64(index(fx.ref)))
		prev = fx.at
	}

	return append(out, c.b[prev:]...)
}

// sigType returns the Wasm value type byte of t.
func sigType(t ValType) byte {
	switch t {
	case I32:
		return tI32
	case I64:
		return tI64
	case F32:
		return tF32
	default:
		return tF64
	}
}

// localRun is one entry of a function's local declarations.
type localRun struct {
	count uint32
	typ   byte
}

// runs compresses a list of local types into declaration runs.
func runs(types []byte) []localRun {
	var out []localRun

	for _, t := range types {
		if n := len(out); n > 0 && out[n-1].typ == t {
			out[n-1].count++

			continue
		}

		out = append(out, localRun{count: 1, typ: t})
	}

	return out
}

// moduleFunc is one defined function of the module.
type moduleFunc struct {
	sig    FuncSig
	locals []byte // declared local types, after the parameters
	body   *code  // without the final end
}

// moduleWriter assembles the binary.
type moduleWriter struct {
	types   []FuncSig
	imports []Import
	funcs   []moduleFunc
	exports []FuncExport // function exports; memory and globals are implicit
}

func (w *moduleWriter) typeIndex(sig FuncSig) uint32 {
	for i, t := range w.types {
		if slices.Equal(t.Params, sig.Params) && slices.Equal(t.Results, sig.Results) {
			return uint32(i)
		}
	}

	w.types = append(w.types, sig)

	return uint32(len(w.types) - 1)
}

// bytes encodes the module. index resolves function references; the
// exports name defined functions by their position in w.funcs. enter is
// the function index of $enter.
func (w *moduleWriter) bytes(index func(funcRef) uint32, exportIndex func(FuncExport) uint32, enter uint32) []byte {
	// Register every signature first so the type section is complete.
	importTypes := make([]uint32, len(w.imports))
	for i, im := range w.imports {
		importTypes[i] = w.typeIndex(im.Sig)
	}

	funcTypes := make([]uint32, len(w.funcs))
	for i, f := range w.funcs {
		funcTypes[i] = w.typeIndex(f.sig)
	}

	out := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	out = appendSection(out, secType, w.typeSection())

	if len(w.imports) > 0 {
		out = appendSection(out, secImport, w.importSection(importTypes))
	}

	out = appendSection(out, secFunction, vector(funcTypes, func(dst []byte, t uint32) []byte {
		return appendULEB(dst, uint64(t))
	}))

	// One memory {min 1, max MaxPages}.
	mem := appendULEB(nil, 1)
	mem = append(mem, 0x01)
	mem = appendULEB(mem, 1)
	mem = appendULEB(mem, MaxPages)
	out = appendSection(out, secMemory, mem)

	// $heap (mut i32 = HeapBase) and $bail (mut i32 = 0).
	glob := appendULEB(nil, 2)
	glob = append(glob, tI32, 0x01, opI32Const)
	glob = appendSLEB(glob, HeapBase)
	glob = append(glob, opEnd, tI32, 0x01, opI32Const)
	glob = appendSLEB(glob, 0)
	glob = append(glob, opEnd)
	out = appendSection(out, secGlobal, glob)

	out = appendSection(out, secExport, w.exportSection(exportIndex, enter))

	return appendSection(out, secCode, w.codeSection(index))
}

func (w *moduleWriter) typeSection() []byte { return encodeTypeSection(w.types) }

func encodeTypeSection(types []FuncSig) []byte {
	return vector(types, func(dst []byte, t FuncSig) []byte {
		dst = append(dst, 0x60)
		dst = vector2(dst, t.Params, func(d []byte, v ValType) []byte { return append(d, sigType(v)) })

		return vector2(dst, t.Results, func(d []byte, v ValType) []byte { return append(d, sigType(v)) })
	})
}

func (w *moduleWriter) importSection(types []uint32) []byte {
	sec := appendULEB(nil, uint64(len(w.imports)))

	for i, im := range w.imports {
		sec = appendName(sec, ImportModule)
		sec = appendName(sec, im.Name)
		sec = append(sec, externFunc)
		sec = appendULEB(sec, uint64(types[i]))
	}

	return sec
}

func (w *moduleWriter) exportSection(exportIndex func(FuncExport) uint32, enter uint32) []byte {
	sec := appendULEB(nil, uint64(4+len(w.exports)))
	sec = appendName(sec, ExportMemory)
	sec = append(sec, externMemory, 0)
	sec = appendName(sec, ExportHeap)
	sec = append(sec, externGlobal)
	sec = appendULEB(sec, uint64(globalHeap))
	sec = appendName(sec, ExportBail)
	sec = append(sec, externGlobal)
	sec = appendULEB(sec, uint64(globalBail))
	sec = appendName(sec, ExportEnter)
	sec = append(sec, externFunc)
	sec = appendULEB(sec, uint64(enter))

	for _, ex := range w.exports {
		sec = appendName(sec, ex.Name)
		sec = append(sec, externFunc)
		sec = appendULEB(sec, uint64(exportIndex(ex)))
	}

	return sec
}

func (w *moduleWriter) codeSection(index func(funcRef) uint32) []byte {
	return encodeCodeSection(w.funcs, index)
}

func encodeCodeSection(funcs []moduleFunc, index func(funcRef) uint32) []byte {
	sec := appendULEB(nil, uint64(len(funcs)))

	for _, f := range funcs {
		decls := runs(f.locals)
		body := appendULEB(nil, uint64(len(decls)))

		for _, r := range decls {
			body = appendULEB(body, uint64(r.count))
			body = append(body, r.typ)
		}

		body = append(body, f.body.resolve(index)...)
		body = append(body, opEnd)
		sec = appendULEB(sec, uint64(len(body)))
		sec = append(sec, body...)
	}

	return sec
}

func vector[T any](items []T, enc func([]byte, T) []byte) []byte {
	return vector2(nil, items, enc)
}

func vector2[T any](dst []byte, items []T, enc func([]byte, T) []byte) []byte {
	dst = appendULEB(dst, uint64(len(items)))
	for _, it := range items {
		dst = enc(dst, it)
	}

	return dst
}

func appendName(dst []byte, s string) []byte {
	dst = appendULEB(dst, uint64(len(s)))

	return append(dst, s...)
}

func appendSection(dst []byte, id byte, payload []byte) []byte {
	dst = append(dst, id)
	dst = appendULEB(dst, uint64(len(payload)))

	return append(dst, payload...)
}

func appendULEB(dst []byte, v uint64) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7

		if v == 0 {
			return append(dst, b)
		}

		dst = append(dst, b|0x80)
	}
}

func appendSLEB(dst []byte, v int64) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7

		if (v == 0 && b&0x40 == 0) || (v == -1 && b&0x40 != 0) {
			return append(dst, b)
		}

		dst = append(dst, b|0x80)
	}
}
