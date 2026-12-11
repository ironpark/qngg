package wasmgen

import (
	"encoding/binary"
	"math"
	"slices"

	"github.com/ironpark/qngg/aot/internal/wasmenc"
)

// Core WebAssembly binary encoding: the handful of section, type and opcode
// constants this package needs, a module writer and an instruction buffer
// whose function references are resolved only when the module is
// assembled (the import count is known only after every body is lowered).

// Value and block types.
const (
	tI32  = wasmenc.TypeI32
	tI64  = wasmenc.TypeI64
	tF32  = wasmenc.TypeF32
	tF64  = wasmenc.TypeF64
	tV128 = wasmenc.TypeV128
	tVoid = wasmenc.TypeVoid
)

// Sections and external kinds.
const (
	secType     = wasmenc.SecType
	secImport   = wasmenc.SecImport
	secFunction = wasmenc.SecFunction
	secMemory   = wasmenc.SecMemory
	secGlobal   = wasmenc.SecGlobal
	secExport   = wasmenc.SecExport
	secCode     = wasmenc.SecCode

	externFunc   = wasmenc.ExternFunc
	externMemory = wasmenc.ExternMemory
	externGlobal = wasmenc.ExternGlobal
)

// Opcodes.
const (
	opUnreachable  = wasmenc.OpUnreachable
	opBlock        = wasmenc.OpBlock
	opLoop         = wasmenc.OpLoop
	opIf           = wasmenc.OpIf
	opElse         = wasmenc.OpElse
	opEnd          = wasmenc.OpEnd
	opBr           = wasmenc.OpBr
	opBrIf         = wasmenc.OpBrIf
	opReturn       = wasmenc.OpReturn
	opCallIndirect = wasmenc.OpCallIndirect
	opCall         = wasmenc.OpCall
	opReturnCall   = wasmenc.OpReturnCall
	opDrop         = wasmenc.OpDrop
	opSelect       = wasmenc.OpSelect

	opLocalGet  = wasmenc.OpLocalGet
	opLocalSet  = wasmenc.OpLocalSet
	opLocalTee  = wasmenc.OpLocalTee
	opGlobalGet = wasmenc.OpGlobalGet
	opGlobalSet = wasmenc.OpGlobalSet

	opI32Load    = wasmenc.OpI32Load
	opI64Load    = wasmenc.OpI64Load
	opF32Load    = wasmenc.OpF32Load
	opF64Load    = wasmenc.OpF64Load
	opI32Load8S  = wasmenc.OpI32Load8S
	opI32Load8U  = wasmenc.OpI32Load8U
	opI32Load16S = wasmenc.OpI32Load16S
	opI32Load16U = wasmenc.OpI32Load16U
	opI32Store   = wasmenc.OpI32Store
	opI64Store   = wasmenc.OpI64Store
	opF32Store   = wasmenc.OpF32Store
	opF64Store   = wasmenc.OpF64Store
	opI32Store8  = wasmenc.OpI32Store8
	opI32Store16 = wasmenc.OpI32Store16
	opMemorySize = wasmenc.OpMemorySize
	opMemoryGrow = wasmenc.OpMemoryGrow

	opI32Const = wasmenc.OpI32Const
	opI64Const = wasmenc.OpI64Const
	opF64Const = wasmenc.OpF64Const

	opI32Eqz = wasmenc.OpI32Eqz
	opI32Eq  = wasmenc.OpI32Eq
	opI32Ne  = wasmenc.OpI32Ne
	opI32LtS = wasmenc.OpI32LtS
	opI32LtU = wasmenc.OpI32LtU
	opI32GtS = wasmenc.OpI32GtS
	opI32GtU = wasmenc.OpI32GtU
	opI32LeU = wasmenc.OpI32LeU
	opI32GeS = wasmenc.OpI32GeS
	opI32GeU = wasmenc.OpI32GeU
	opI64Eqz = wasmenc.OpI64Eqz
	opI64Eq  = wasmenc.OpI64Eq
	opI64Ne  = wasmenc.OpI64Ne
	opI64LtS = wasmenc.OpI64LtS
	opI64LtU = wasmenc.OpI64LtU
	opI64GtU = wasmenc.OpI64GtU
	opI64LeU = wasmenc.OpI64LeU
	opI64GeS = wasmenc.OpI64GeS
	opI64GeU = wasmenc.OpI64GeU

	opF64Eq = wasmenc.OpF64Eq
	opF64Ne = wasmenc.OpF64Ne
	opF64Lt = wasmenc.OpF64Lt
	opF64Gt = wasmenc.OpF64Gt
	opF64Le = wasmenc.OpF64Le
	opF64Ge = wasmenc.OpF64Ge

	opI32Clz  = wasmenc.OpI32Clz
	opI32Add  = wasmenc.OpI32Add
	opI32Sub  = wasmenc.OpI32Sub
	opI32Mul  = wasmenc.OpI32Mul
	opI32RemU = wasmenc.OpI32RemU
	opI32And  = wasmenc.OpI32And
	opI32Or   = wasmenc.OpI32Or
	opI32Xor  = wasmenc.OpI32Xor
	opI32Shl  = wasmenc.OpI32Shl
	opI32ShrS = wasmenc.OpI32ShrS
	opI32ShrU = wasmenc.OpI32ShrU

	opI64Clz  = wasmenc.OpI64Clz
	opI64Add  = wasmenc.OpI64Add
	opI64Sub  = wasmenc.OpI64Sub
	opI64And  = wasmenc.OpI64And
	opI64Or   = wasmenc.OpI64Or
	opI64Shl  = wasmenc.OpI64Shl
	opI64ShrU = wasmenc.OpI64ShrU

	opF64Abs      = wasmenc.OpF64Abs
	opF64Neg      = wasmenc.OpF64Neg
	opF64Ceil     = wasmenc.OpF64Ceil
	opF64Floor    = wasmenc.OpF64Floor
	opF64Trunc    = wasmenc.OpF64Trunc
	opF64Nearest  = wasmenc.OpF64Nearest
	opF64Sqrt     = wasmenc.OpF64Sqrt
	opF64Add      = wasmenc.OpF64Add
	opF64Sub      = wasmenc.OpF64Sub
	opF64Mul      = wasmenc.OpF64Mul
	opF64Div      = wasmenc.OpF64Div
	opF64Min      = wasmenc.OpF64Min
	opF64Max      = wasmenc.OpF64Max
	opF64Copysign = wasmenc.OpF64Copysign

	opI32WrapI64        = wasmenc.OpI32WrapI64
	opI64ExtendI32U     = wasmenc.OpI64ExtendI32U
	opF32DemoteF64      = wasmenc.OpF32DemoteF64
	opF64ConvertI32S    = wasmenc.OpF64ConvertI32S
	opF64ConvertI32U    = wasmenc.OpF64ConvertI32U
	opF64PromoteF32     = wasmenc.OpF64PromoteF32
	opI64ReinterpretF64 = wasmenc.OpI64ReinterpretF64
	opF64ReinterpretI64 = wasmenc.OpF64ReinterpretI64

	opPrefixFC = wasmenc.OpPrefixFC
	opPrefixFD = wasmenc.OpPrefixFD
)

// 0xfc-prefixed sub-opcodes.
const (
	fcI32TruncSatF64S = wasmenc.FCI32TruncSatF64S
	fcI32TruncSatF64U = wasmenc.FCI32TruncSatF64U
	fcI64TruncSatF64S = wasmenc.FCI64TruncSatF64S
	fcI64TruncSatF64U = wasmenc.FCI64TruncSatF64U
	fcMemoryFill      = wasmenc.FCMemoryFill
)

// 0xfd-prefixed WebAssembly SIMD128 sub-opcodes (ULEB128-encoded after 0xfd).
const (
	fdV128Load      = wasmenc.FDV128Load
	fdV128Load16x4S = wasmenc.FDV128Load16x4S
	fdV128Load16x4U = wasmenc.FDV128Load16x4U
	fdV128Store     = wasmenc.FDV128Store
	fdV128Const     = wasmenc.FDV128Const

	fdI8x16Splat = wasmenc.FDI8x16Splat
	fdI16x8Splat = wasmenc.FDI16x8Splat
	fdI32x4Splat = wasmenc.FDI32x4Splat
	fdF32x4Splat = wasmenc.FDF32x4Splat
	fdF64x2Splat = wasmenc.FDF64x2Splat

	fdI32x4ExtractLane = wasmenc.FDI32x4ExtractLane
	fdI32x4ReplaceLane = wasmenc.FDI32x4ReplaceLane
	fdF64x2ReplaceLane = wasmenc.FDF64x2ReplaceLane

	fdV128Not = wasmenc.FDV128Not
	fdV128And = wasmenc.FDV128And
	fdV128Or  = wasmenc.FDV128Or
	fdV128Xor = wasmenc.FDV128Xor

	fdV128Store64Lane      = wasmenc.FDV128Store64Lane
	fdV128Load32Zero       = wasmenc.FDV128Load32Zero
	fdV128Load64Zero       = wasmenc.FDV128Load64Zero
	fdF32x4DemoteF64x2Zero = wasmenc.FDF32x4DemoteF64x2Zero
	fdF64x2PromoteLowF32x4 = wasmenc.FDF64x2PromoteLowF32x4

	fdI8x16Neg     = wasmenc.FDI8x16Neg
	fdF32x4Ceil    = wasmenc.FDF32x4Ceil
	fdF32x4Floor   = wasmenc.FDF32x4Floor
	fdF32x4Trunc   = wasmenc.FDF32x4Trunc
	fdI8x16Shl     = wasmenc.FDI8x16Shl
	fdI8x16ShrS    = wasmenc.FDI8x16ShrS
	fdI8x16ShrU    = wasmenc.FDI8x16ShrU
	fdI8x16Add     = wasmenc.FDI8x16Add
	fdI8x16AddSatU = wasmenc.FDI8x16AddSatU
	fdI8x16Sub     = wasmenc.FDI8x16Sub
	fdI8x16SubSatU = wasmenc.FDI8x16SubSatU

	fdF64x2Ceil  = wasmenc.FDF64x2Ceil
	fdF64x2Floor = wasmenc.FDF64x2Floor
	fdF64x2Trunc = wasmenc.FDF64x2Trunc

	fdI16x8Neg             = wasmenc.FDI16x8Neg
	fdI16x8ExtendLowI8x16S = wasmenc.FDI16x8ExtendLowI8x16S
	fdI16x8ExtendLowI8x16U = wasmenc.FDI16x8ExtendLowI8x16U
	fdI16x8Shl             = wasmenc.FDI16x8Shl
	fdI16x8ShrS            = wasmenc.FDI16x8ShrS
	fdI16x8ShrU            = wasmenc.FDI16x8ShrU
	fdI16x8Add             = wasmenc.FDI16x8Add
	fdI16x8Sub             = wasmenc.FDI16x8Sub
	fdI16x8Mul             = wasmenc.FDI16x8Mul

	fdI32x4Abs             = wasmenc.FDI32x4Abs
	fdI32x4Neg             = wasmenc.FDI32x4Neg
	fdI32x4ExtendLowI16x8S = wasmenc.FDI32x4ExtendLowI16x8S
	fdI32x4ExtendLowI16x8U = wasmenc.FDI32x4ExtendLowI16x8U
	fdI32x4Shl             = wasmenc.FDI32x4Shl
	fdI32x4ShrS            = wasmenc.FDI32x4ShrS
	fdI32x4ShrU            = wasmenc.FDI32x4ShrU
	fdI32x4Add             = wasmenc.FDI32x4Add
	fdI32x4Sub             = wasmenc.FDI32x4Sub
	fdI32x4Mul             = wasmenc.FDI32x4Mul

	fdF32x4Abs  = wasmenc.FDF32x4Abs
	fdF32x4Neg  = wasmenc.FDF32x4Neg
	fdF32x4Sqrt = wasmenc.FDF32x4Sqrt
	fdF32x4Add  = wasmenc.FDF32x4Add
	fdF32x4Sub  = wasmenc.FDF32x4Sub
	fdF32x4Mul  = wasmenc.FDF32x4Mul
	fdF32x4Div  = wasmenc.FDF32x4Div
	fdF32x4Min  = wasmenc.FDF32x4Min
	fdF32x4Max  = wasmenc.FDF32x4Max

	fdF64x2Abs  = wasmenc.FDF64x2Abs
	fdF64x2Neg  = wasmenc.FDF64x2Neg
	fdF64x2Sqrt = wasmenc.FDF64x2Sqrt
	fdF64x2Add  = wasmenc.FDF64x2Add
	fdF64x2Sub  = wasmenc.FDF64x2Sub
	fdF64x2Mul  = wasmenc.FDF64x2Mul
	fdF64x2Div  = wasmenc.FDF64x2Div
	fdF64x2Min  = wasmenc.FDF64x2Min
	fdF64x2Max  = wasmenc.FDF64x2Max

	fdF64x2ConvertLowI32x4S = wasmenc.FDF64x2ConvertLowI32x4S
	fdF64x2ConvertLowI32x4U = wasmenc.FDF64x2ConvertLowI32x4U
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
	refHost        refKind = iota + 1 // an imported Host
	refFunc                           // a compiled ir.Func
	refAlloc                          // the internal arena allocator
	refPollInt                        // "qjs"."qjs_rt_poll_interrupt" in shared mode
	refFastMath                       // internal fast-math helper (fastMathKind index)
	refERG                            // shared mode: $erg of ir.Func index (erg.go)
	refTypeAOTFunc                    // shared mode: the type index of a JSAOTFunc (call_indirect)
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
func (c *code) u32(v uint32) { c.b = wasmenc.AppendULEB(c.b, uint64(v)) }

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
	c.b = wasmenc.AppendSLEB(c.b, int64(v))
}

func (c *code) i64Const(v int64) {
	c.op(opI64Const)
	c.b = wasmenc.AppendSLEB(c.b, v)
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
		out = wasmenc.AppendULEB(out, uint64(index(fx.ref)))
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

	out := wasmenc.AppendHeader(nil)
	out = wasmenc.AppendSection(out, secType, w.typeSection())

	if len(w.imports) > 0 {
		out = wasmenc.AppendSection(out, secImport, w.importSection(importTypes))
	}

	out = wasmenc.AppendSection(out, secFunction, wasmenc.AppendFuncTypeIndices(nil, funcTypes))

	// One memory {min 1, max MaxPages}.
	mem := wasmenc.AppendULEB(nil, 1)
	mem = append(mem, 0x01)
	mem = wasmenc.AppendULEB(mem, 1)
	mem = wasmenc.AppendULEB(mem, MaxPages)
	out = wasmenc.AppendSection(out, secMemory, mem)

	// $heap (mut i32 = HeapBase) and $bail (mut i32 = 0).
	glob := wasmenc.AppendULEB(nil, 2)
	glob = append(glob, tI32, 0x01, opI32Const)
	glob = wasmenc.AppendSLEB(glob, HeapBase)
	glob = append(glob, opEnd, tI32, 0x01, opI32Const)
	glob = wasmenc.AppendSLEB(glob, 0)
	glob = append(glob, opEnd)
	out = wasmenc.AppendSection(out, secGlobal, glob)

	out = wasmenc.AppendSection(out, secExport, w.exportSection(exportIndex, enter))

	return wasmenc.AppendSection(out, secCode, w.codeSection(index))
}

func (w *moduleWriter) typeSection() []byte { return encodeTypeSection(w.types) }

func encodeTypeSection(types []FuncSig) []byte {
	return wasmenc.AppendVector(nil, types, func(dst []byte, t FuncSig) []byte {
		dst = append(dst, wasmenc.TypeFunc)
		dst = wasmenc.AppendVector(dst, t.Params, func(d []byte, v ValType) []byte { return append(d, sigType(v)) })

		return wasmenc.AppendVector(dst, t.Results, func(d []byte, v ValType) []byte { return append(d, sigType(v)) })
	})
}

func (w *moduleWriter) importSection(types []uint32) []byte {
	sec := wasmenc.AppendULEB(nil, uint64(len(w.imports)))

	for i, im := range w.imports {
		sec = wasmenc.AppendName(sec, ImportModule)
		sec = wasmenc.AppendName(sec, im.Name)
		sec = append(sec, externFunc)
		sec = wasmenc.AppendULEB(sec, uint64(types[i]))
	}

	return sec
}

func (w *moduleWriter) exportSection(exportIndex func(FuncExport) uint32, enter uint32) []byte {
	sec := wasmenc.AppendULEB(nil, uint64(4+len(w.exports)))
	sec = wasmenc.AppendName(sec, ExportMemory)
	sec = append(sec, externMemory, 0)
	sec = wasmenc.AppendName(sec, ExportHeap)
	sec = append(sec, externGlobal)
	sec = wasmenc.AppendULEB(sec, uint64(globalHeap))
	sec = wasmenc.AppendName(sec, ExportBail)
	sec = append(sec, externGlobal)
	sec = wasmenc.AppendULEB(sec, uint64(globalBail))
	sec = wasmenc.AppendName(sec, ExportEnter)
	sec = append(sec, externFunc)
	sec = wasmenc.AppendULEB(sec, uint64(enter))

	for _, ex := range w.exports {
		sec = wasmenc.AppendName(sec, ex.Name)
		sec = append(sec, externFunc)
		sec = wasmenc.AppendULEB(sec, uint64(exportIndex(ex)))
	}

	return sec
}

func (w *moduleWriter) codeSection(index func(funcRef) uint32) []byte {
	return encodeCodeSection(w.funcs, index)
}

func encodeCodeSection(funcs []moduleFunc, index func(funcRef) uint32) []byte {
	sec := wasmenc.AppendULEB(nil, uint64(len(funcs)))

	for _, f := range funcs {
		sec = wasmenc.AppendFuncBody(sec, wasmenc.CompressLocals(f.locals), f.body.resolve(index))
	}

	return sec
}
