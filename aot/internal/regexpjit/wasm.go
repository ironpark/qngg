package regexpjit

import (
	"encoding/binary"

	"github.com/ironpark/qngg/aot/internal/wasmenc"
)

// Core WebAssembly binary constants.
const (
	valI32  = wasmenc.TypeI32
	valI64  = wasmenc.TypeI64
	valV128 = wasmenc.TypeV128

	blockVoid = wasmenc.TypeVoid
	blockI32  = wasmenc.TypeI32

	secType     = wasmenc.SecType
	secImport   = wasmenc.SecImport
	secFunction = wasmenc.SecFunction
	secExport   = wasmenc.SecExport
	secCode     = wasmenc.SecCode

	impFunc = wasmenc.ExternFunc
	impMem  = wasmenc.ExternMemory

	expFunc = wasmenc.ExternFunc
)

// Core Wasm opcodes used by the RegExp JIT compiler.
const (
	wUnreachable = wasmenc.OpUnreachable
	wBlock       = wasmenc.OpBlock
	wLoop        = wasmenc.OpLoop
	wIf          = wasmenc.OpIf
	wElse        = wasmenc.OpElse
	wEnd         = wasmenc.OpEnd
	wBr          = wasmenc.OpBr
	wBrIf        = wasmenc.OpBrIf
	wBrTable     = wasmenc.OpBrTable
	wReturn      = wasmenc.OpReturn
	wCall        = wasmenc.OpCall
	wDrop        = wasmenc.OpDrop
	wSelect      = wasmenc.OpSelect

	wLocalGet = wasmenc.OpLocalGet
	wLocalSet = wasmenc.OpLocalSet
	wLocalTee = wasmenc.OpLocalTee

	wI32Load    = wasmenc.OpI32Load
	wI32Load8U  = wasmenc.OpI32Load8U
	wI32Load16U = wasmenc.OpI32Load16U
	wI32Store   = wasmenc.OpI32Store
	wI64Store   = wasmenc.OpI64Store

	wI32Const = wasmenc.OpI32Const
	wI64Const = wasmenc.OpI64Const

	wI32Eqz = wasmenc.OpI32Eqz
	wI32Eq  = wasmenc.OpI32Eq
	wI32Ne  = wasmenc.OpI32Ne
	wI32LtS = wasmenc.OpI32LtS
	wI32LtU = wasmenc.OpI32LtU
	wI32GtS = wasmenc.OpI32GtS
	wI32GtU = wasmenc.OpI32GtU
	wI32LeS = wasmenc.OpI32LeS
	wI32LeU = wasmenc.OpI32LeU
	wI32GeS = wasmenc.OpI32GeS
	wI32GeU = wasmenc.OpI32GeU

	wI32Ctz  = wasmenc.OpI32Ctz
	wI32Add  = wasmenc.OpI32Add
	wI32Sub  = wasmenc.OpI32Sub
	wI32Mul  = wasmenc.OpI32Mul
	wI32And  = wasmenc.OpI32And
	wI32Or   = wasmenc.OpI32Or
	wI32Xor  = wasmenc.OpI32Xor
	wI32Shl  = wasmenc.OpI32Shl
	wI32ShrU = wasmenc.OpI32ShrU

	wI64And  = wasmenc.OpI64And
	wI64ShrU = wasmenc.OpI64ShrU

	wI32WrapI64    = wasmenc.OpI32WrapI64
	wI64ExtendI32U = wasmenc.OpI64ExtendI32U

	wSIMDPrefix = wasmenc.OpPrefixFD
)

// SIMD128 sub-opcodes (ULEB128 after 0xfd prefix).
const (
	simdV128Load     = wasmenc.FDV128Load
	simdV128Const    = wasmenc.FDV128Const
	simdI8x16Swizzle = wasmenc.FDI8x16Swizzle
	simdI8x16Splat   = wasmenc.FDI8x16Splat
	simdI16x8Splat   = wasmenc.FDI16x8Splat
	simdI8x16Eq      = wasmenc.FDI8x16Eq
	simdI8x16Ne      = wasmenc.FDI8x16Ne
	simdI8x16LeU     = wasmenc.FDI8x16LeU
	simdI8x16GeU     = wasmenc.FDI8x16GeU
	simdI16x8Eq      = wasmenc.FDI16x8Eq
	simdI16x8Ne      = wasmenc.FDI16x8Ne
	simdI16x8LeU     = wasmenc.FDI16x8LeU
	simdV128Not      = wasmenc.FDV128Not
	simdV128And      = wasmenc.FDV128And
	simdV128Or       = wasmenc.FDV128Or
	simdI8x16Bitmask = wasmenc.FDI8x16Bitmask
	simdI8x16ShrU    = wasmenc.FDI8x16ShrU
	simdI8x16Sub     = wasmenc.FDI8x16Sub
	simdI16x8Bitmask = wasmenc.FDI16x8Bitmask
	simdI16x8Sub     = wasmenc.FDI16x8Sub
)

type funcType struct {
	params  []byte
	results []byte
}

type funcImport struct {
	mod     string
	name    string
	typeIdx uint32
}

type localDecl struct {
	count uint32
	typ   byte
}

type wasmFuncDef struct {
	typeIdx uint32
	locals  []localDecl
	body    []byte
}

type wasmExport struct {
	name    string
	funcIdx uint32
}

type wasmModule struct {
	types      []funcType
	memMod     string
	memName    string
	imports    []funcImport
	funcs      []wasmFuncDef
	exports    []wasmExport
	numImports uint32
}

func (m *wasmModule) addType(params, results []byte) uint32 {
	idx := uint32(len(m.types))
	m.types = append(m.types, funcType{params: params, results: results})

	return idx
}

func (m *wasmModule) addFuncImport(mod, name string, typeIdx uint32) uint32 {
	idx := m.numImports
	m.imports = append(m.imports, funcImport{mod: mod, name: name, typeIdx: typeIdx})
	m.numImports++

	return idx
}

func (m *wasmModule) addFunc(typeIdx uint32, locals []localDecl, body []byte) uint32 {
	idx := m.numImports + uint32(len(m.funcs))
	m.funcs = append(m.funcs, wasmFuncDef{typeIdx: typeIdx, locals: locals, body: body})

	return idx
}

func (m *wasmModule) addExport(name string, funcIdx uint32) {
	m.exports = append(m.exports, wasmExport{name: name, funcIdx: funcIdx})
}

func (m *wasmModule) encode() []byte {
	out := make([]byte, 0, 1024)
	out = wasmenc.AppendHeader(out)

	// Type section.
	if len(m.types) > 0 {
		sec := wasmenc.AppendULEB(nil, uint64(len(m.types)))
		for _, t := range m.types {
			sec = wasmenc.AppendFuncType(sec, t.params, t.results)
		}

		out = wasmenc.AppendSection(out, secType, sec)
	}

	// Import section (memory + functions).
	{
		totalImps := uint64(len(m.imports))
		if m.memMod != "" {
			totalImps++
		}

		sec := wasmenc.AppendULEB(nil, totalImps)
		if m.memMod != "" {
			sec = wasmenc.AppendName(sec, m.memMod)
			sec = wasmenc.AppendName(sec, m.memName)
			sec = append(sec, impMem, 0x00, 0x00) // limits: min=0, no max
		}

		for _, imp := range m.imports {
			sec = wasmenc.AppendName(sec, imp.mod)
			sec = wasmenc.AppendName(sec, imp.name)
			sec = append(sec, impFunc)
			sec = wasmenc.AppendULEB(sec, uint64(imp.typeIdx))
		}

		out = wasmenc.AppendSection(out, secImport, sec)
	}

	// Function section.
	if len(m.funcs) > 0 {
		sec := wasmenc.AppendULEB(nil, uint64(len(m.funcs)))
		for _, fn := range m.funcs {
			sec = wasmenc.AppendULEB(sec, uint64(fn.typeIdx))
		}

		out = wasmenc.AppendSection(out, secFunction, sec)
	}

	// Export section.
	if len(m.exports) > 0 {
		sec := wasmenc.AppendULEB(nil, uint64(len(m.exports)))
		for _, exp := range m.exports {
			sec = wasmenc.AppendName(sec, exp.name)
			sec = append(sec, expFunc)
			sec = wasmenc.AppendULEB(sec, uint64(exp.funcIdx))
		}

		out = wasmenc.AppendSection(out, secExport, sec)
	}

	// Code section.
	if len(m.funcs) > 0 {
		sec := wasmenc.AppendULEB(nil, uint64(len(m.funcs)))
		for _, fn := range m.funcs {
			runs := make([]wasmenc.LocalRun, len(fn.locals))
			for i, ld := range fn.locals {
				runs[i] = wasmenc.LocalRun{Count: ld.count, Type: ld.typ}
			}

			sec = wasmenc.AppendFuncBody(sec, runs, fn.body)
		}

		out = wasmenc.AppendSection(out, secCode, sec)
	}

	return out
}

func appendULEB(dst []byte, v uint32) []byte {
	return wasmenc.AppendULEB(dst, uint64(v))
}

func appendSLEB32(dst []byte, v int32) []byte {
	return wasmenc.AppendSLEB(dst, int64(v))
}

func appendSLEB64(dst []byte, v int64) []byte {
	return wasmenc.AppendSLEB(dst, v)
}

// wasmBuf builds a WebAssembly function body while tracking structured block
// nesting depth so branch targets are always exact.
type wasmBuf struct {
	b     []byte
	depth int
}

func (w *wasmBuf) op(code byte) { w.b = append(w.b, code) }

func (w *wasmBuf) block(bt byte) int {
	w.b = append(w.b, wBlock, bt)
	w.depth++

	return w.depth
}

func (w *wasmBuf) loop(bt byte) int {
	w.b = append(w.b, wLoop, bt)
	w.depth++

	return w.depth
}

func (w *wasmBuf) ifStart(bt byte) int {
	w.b = append(w.b, wIf, bt)
	w.depth++

	return w.depth
}

func (w *wasmBuf) elseOp() { w.b = append(w.b, wElse) }

func (w *wasmBuf) end() {
	w.b = append(w.b, wEnd)
	w.depth--
}

func (w *wasmBuf) br(targetDepth int) {
	w.b = append(w.b, wBr)
	w.b = appendULEB(w.b, uint32(w.depth-targetDepth))
}

func (w *wasmBuf) brIf(targetDepth int) {
	w.b = append(w.b, wBrIf)
	w.b = appendULEB(w.b, uint32(w.depth-targetDepth))
}

func (w *wasmBuf) brTable(relDepths []uint32, defDepth uint32) {
	w.b = append(w.b, wBrTable)
	w.b = appendULEB(w.b, uint32(len(relDepths)))

	for _, d := range relDepths {
		w.b = appendULEB(w.b, d)
	}

	w.b = appendULEB(w.b, defDepth)
}

func (w *wasmBuf) simdOp(sub uint32) {
	w.b = append(w.b, wSIMDPrefix)
	w.b = appendULEB(w.b, sub)
}

func (w *wasmBuf) v128Load(offset uint32) {
	w.simdOp(simdV128Load)
	w.b = append(w.b, 0) // align = 1 byte (unaligned safe)
	w.b = appendULEB(w.b, offset)
}

func (w *wasmBuf) v128Const(lanes [16]byte) {
	w.simdOp(simdV128Const)
	w.b = append(w.b, lanes[:]...)
}

func (w *wasmBuf) v128ConstByte(b byte) {
	var lanes [16]byte
	for i := range lanes {
		lanes[i] = b
	}

	w.v128Const(lanes)
}

func (w *wasmBuf) v128ConstU16(v uint16) {
	var lanes [16]byte
	for i := 0; i < 16; i += 2 {
		binary.LittleEndian.PutUint16(lanes[i:i+2], v)
	}

	w.v128Const(lanes)
}

func (w *wasmBuf) call(fnIdx uint32) {
	w.b = append(w.b, wCall)
	w.b = appendULEB(w.b, fnIdx)
}

func (w *wasmBuf) localGet(idx uint32) {
	w.b = append(w.b, wLocalGet)
	w.b = appendULEB(w.b, idx)
}

func (w *wasmBuf) localSet(idx uint32) {
	w.b = append(w.b, wLocalSet)
	w.b = appendULEB(w.b, idx)
}

func (w *wasmBuf) localTee(idx uint32) {
	w.b = append(w.b, wLocalTee)
	w.b = appendULEB(w.b, idx)
}

func (w *wasmBuf) i32Const(v int32) {
	w.b = append(w.b, wI32Const)
	w.b = appendSLEB32(w.b, v)
}

func (w *wasmBuf) u32Const(v uint32) {
	w.i32Const(int32(v))
}

func (w *wasmBuf) i64Const(v uint64) {
	w.b = append(w.b, wI64Const)
	w.b = appendSLEB64(w.b, int64(v))
}

func (w *wasmBuf) load32(offset uint32) {
	w.b = append(w.b, wI32Load, 2)
	w.b = appendULEB(w.b, offset)
}

func (w *wasmBuf) load8U(offset uint32) {
	w.b = append(w.b, wI32Load8U, 0)
	w.b = appendULEB(w.b, offset)
}

func (w *wasmBuf) load16U(offset uint32) {
	w.b = append(w.b, wI32Load16U, 1)
	w.b = appendULEB(w.b, offset)
}

func (w *wasmBuf) store32(offset uint32) {
	w.b = append(w.b, wI32Store, 2)
	w.b = appendULEB(w.b, offset)
}

func (w *wasmBuf) store64(offset uint32) {
	w.b = append(w.b, wI64Store, 3)
	w.b = appendULEB(w.b, offset)
}

// Keep binary imported if needed in other helpers without unused import warning.
var _ = binary.LittleEndian
