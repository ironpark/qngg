package regexpjit

import "encoding/binary"

// Core WebAssembly binary constants.
const (
	valI32  byte = 0x7f
	valI64  byte = 0x7e
	valV128 byte = 0x7b

	blockVoid byte = 0x40
	blockI32  byte = 0x7f

	secType     byte = 1
	secImport   byte = 2
	secFunction byte = 3
	secExport   byte = 7
	secCode     byte = 10

	impFunc byte = 0x00
	impMem  byte = 0x02

	expFunc byte = 0x00
)

// Core Wasm opcodes used by the RegExp JIT compiler.
const (
	wUnreachable byte = 0x00
	wBlock       byte = 0x02
	wLoop        byte = 0x03
	wIf          byte = 0x04
	wElse        byte = 0x05
	wEnd         byte = 0x0b
	wBr          byte = 0x0c
	wBrIf        byte = 0x0d
	wBrTable     byte = 0x0e
	wReturn      byte = 0x0f
	wCall        byte = 0x10
	wDrop        byte = 0x1a
	wSelect      byte = 0x1b

	wLocalGet byte = 0x20
	wLocalSet byte = 0x21
	wLocalTee byte = 0x22

	wI32Load    byte = 0x28
	wI32Load8U  byte = 0x2d
	wI32Load16U byte = 0x2f
	wI32Store   byte = 0x36
	wI64Store   byte = 0x37

	wI32Const byte = 0x41
	wI64Const byte = 0x42

	wI32Eqz byte = 0x45
	wI32Eq  byte = 0x46
	wI32Ne  byte = 0x47
	wI32LtS byte = 0x48
	wI32LtU byte = 0x49
	wI32GtS byte = 0x4a
	wI32GtU byte = 0x4b
	wI32LeS byte = 0x4c
	wI32LeU byte = 0x4d
	wI32GeS byte = 0x4e
	wI32GeU byte = 0x4f

	wI32Ctz  byte = 0x68
	wI32Add  byte = 0x6a
	wI32Sub  byte = 0x6b
	wI32Mul  byte = 0x6c
	wI32And  byte = 0x71
	wI32Or   byte = 0x72
	wI32Xor  byte = 0x73
	wI32Shl  byte = 0x74
	wI32ShrU byte = 0x76

	wI64And  byte = 0x83
	wI64ShrU byte = 0x88

	wI32WrapI64    byte = 0xa7
	wI64ExtendI32U byte = 0xad

	wSIMDPrefix byte = 0xfd
)

// SIMD128 sub-opcodes (ULEB128 after 0xfd prefix).
const (
	simdV128Load     uint32 = 0x00
	simdV128Const    uint32 = 0x0c
	simdI8x16Swizzle uint32 = 0x0e
	simdI8x16Splat   uint32 = 0x0f
	simdI16x8Splat   uint32 = 0x10
	simdI8x16Eq      uint32 = 0x23
	simdI8x16Ne      uint32 = 0x24
	simdI8x16LeU     uint32 = 0x2a
	simdI8x16GeU     uint32 = 0x2c
	simdI16x8Eq      uint32 = 0x2d
	simdI16x8Ne      uint32 = 0x2e
	simdI16x8LeU     uint32 = 0x34
	simdV128Not      uint32 = 0x4d
	simdV128And      uint32 = 0x4e
	simdV128Or       uint32 = 0x50
	simdI8x16Bitmask uint32 = 0x64
	simdI8x16ShrU    uint32 = 0x6d
	simdI8x16Sub     uint32 = 0x71
	simdI16x8Bitmask uint32 = 0x84
	simdI16x8Sub     uint32 = 0x91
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
	out = append(out, 0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00)

	// Type section.
	if len(m.types) > 0 {
		var sec []byte

		sec = appendULEB(sec, uint32(len(m.types)))
		for _, t := range m.types {
			sec = append(sec, 0x60)
			sec = appendULEB(sec, uint32(len(t.params)))
			sec = append(sec, t.params...)
			sec = appendULEB(sec, uint32(len(t.results)))
			sec = append(sec, t.results...)
		}

		out = appendSection(out, secType, sec)
	}

	// Import section (memory + functions).
	{
		var sec []byte

		totalImps := uint32(len(m.imports))
		if m.memMod != "" {
			totalImps++
		}

		sec = appendULEB(sec, totalImps)
		if m.memMod != "" {
			sec = appendString(sec, m.memMod)
			sec = appendString(sec, m.memName)
			sec = append(sec, impMem, 0x00, 0x00) // limits: min=0, no max
		}

		for _, imp := range m.imports {
			sec = appendString(sec, imp.mod)
			sec = appendString(sec, imp.name)
			sec = append(sec, impFunc)
			sec = appendULEB(sec, imp.typeIdx)
		}

		out = appendSection(out, secImport, sec)
	}

	// Function section.
	if len(m.funcs) > 0 {
		var sec []byte

		sec = appendULEB(sec, uint32(len(m.funcs)))
		for _, fn := range m.funcs {
			sec = appendULEB(sec, fn.typeIdx)
		}

		out = appendSection(out, secFunction, sec)
	}

	// Export section.
	if len(m.exports) > 0 {
		var sec []byte

		sec = appendULEB(sec, uint32(len(m.exports)))
		for _, exp := range m.exports {
			sec = appendString(sec, exp.name)
			sec = append(sec, expFunc)
			sec = appendULEB(sec, exp.funcIdx)
		}

		out = appendSection(out, secExport, sec)
	}

	// Code section.
	if len(m.funcs) > 0 {
		var sec []byte

		sec = appendULEB(sec, uint32(len(m.funcs)))
		for _, fn := range m.funcs {
			var fb []byte

			fb = appendULEB(fb, uint32(len(fn.locals)))
			for _, ld := range fn.locals {
				fb = appendULEB(fb, ld.count)
				fb = append(fb, ld.typ)
			}

			fb = append(fb, fn.body...)
			fb = append(fb, wEnd)
			sec = appendULEB(sec, uint32(len(fb)))
			sec = append(sec, fb...)
		}

		out = appendSection(out, secCode, sec)
	}

	return out
}

func appendSection(dst []byte, id byte, payload []byte) []byte {
	dst = append(dst, id)
	dst = appendULEB(dst, uint32(len(payload)))

	return append(dst, payload...)
}

func appendString(dst []byte, s string) []byte {
	dst = appendULEB(dst, uint32(len(s)))

	return append(dst, s...)
}

func appendULEB(dst []byte, v uint32) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7

		if v != 0 {
			b |= 0x80
		}

		dst = append(dst, b)
		if v == 0 {
			return dst
		}
	}
}

func appendSLEB32(dst []byte, v int32) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		done := (v == 0 && b&0x40 == 0) || (v == -1 && b&0x40 != 0)

		if !done {
			b |= 0x80
		}

		dst = append(dst, b)
		if done {
			return dst
		}
	}
}

func appendSLEB64(dst []byte, v int64) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		done := (v == 0 && b&0x40 == 0) || (v == -1 && b&0x40 != 0)

		if !done {
			b |= 0x80
		}

		dst = append(dst, b)
		if done {
			return dst
		}
	}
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
