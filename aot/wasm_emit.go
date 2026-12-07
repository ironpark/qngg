package aot

import (
	"bytes"
	"encoding/binary"
	"math"
)

// Core WebAssembly 1.0 value types and opcodes.
const (
	wasmI32 byte = 0x7f
	wasmF64 byte = 0x7c

	wasmVoid byte = 0x40

	wasmSecType     byte = 1
	wasmSecImport   byte = 2
	wasmSecFunction byte = 3
	wasmSecMemory   byte = 5
	wasmSecGlobal   byte = 6
	wasmSecExport   byte = 7
	wasmSecCode     byte = 10

	wasmImportFunc   byte = 0x00
	wasmExportFunc   byte = 0x00
	wasmExportMemory byte = 0x02
	wasmExportGlobal byte = 0x03

	// Control.
	wBlock   byte = 0x02
	wLoop    byte = 0x03
	wIf      byte = 0x04
	wElse    byte = 0x05
	wEnd     byte = 0x0b
	wBr      byte = 0x0c
	wBrIf    byte = 0x0d
	wBrTable byte = 0x0e
	wReturn  byte = 0x0f
	wCall    byte = 0x10
	wDrop    byte = 0x1a

	// Variables.
	wLocalGet  byte = 0x20
	wLocalSet  byte = 0x21
	wLocalTee  byte = 0x22
	wGlobalGet byte = 0x23
	wGlobalSet byte = 0x24

	// Memory.
	wI32Load    byte = 0x28
	wF64Load    byte = 0x2b
	wI32Load8U  byte = 0x2d
	wI32Store   byte = 0x36
	wF64Store   byte = 0x39
	wI32Store8  byte = 0x3a
	wMemorySize byte = 0x3f
	wMemoryGrow byte = 0x40
	wMiscPrefix byte = 0xfc
	wMemoryFill byte = 0x0b // 0xfc 0x0b 0x00

	// Constants.
	wI32Const byte = 0x41
	wF64Const byte = 0x44

	// i32 ops.
	wI32Eqz  byte = 0x45
	wI32LtU  byte = 0x49
	wI32GtU  byte = 0x4b
	wI32Clz  byte = 0x67
	wI32Add  byte = 0x6a
	wI32Sub  byte = 0x6b
	wI32Mul  byte = 0x6c
	wI32And  byte = 0x71
	wI32Or   byte = 0x72
	wI32Xor  byte = 0x73
	wI32Shl  byte = 0x74
	wI32ShrS byte = 0x75
	wI32ShrU byte = 0x76

	// f64 comparisons.
	wF64Eq byte = 0x61
	wF64Ne byte = 0x62
	wF64Lt byte = 0x63
	wF64Gt byte = 0x64
	wF64Le byte = 0x65
	wF64Ge byte = 0x66

	// f64 arithmetic.
	wF64Abs   byte = 0x99
	wF64Neg   byte = 0x9a
	wF64Ceil  byte = 0x9b
	wF64Floor byte = 0x9c
	wF64Trunc byte = 0x9d
	wF64Sqrt  byte = 0x9f
	wF64Add   byte = 0xa0
	wF64Sub   byte = 0xa1
	wF64Mul   byte = 0xa2
	wF64Div   byte = 0xa3
	wF64Min   byte = 0xa4
	wF64Max   byte = 0xa5

	// Conversions (nontrapping trunc_sat: 0xfc 0x02 / 0x03 / 0x06).
	wI32TruncSatF64S byte = 0x02
	wI32TruncSatF64U byte = 0x03
	wI64TruncSatF64S byte = 0x06
	wI32WrapI64      byte = 0xa7
	wF64ConvertI32S  byte = 0xb7
	wF64ConvertI32U  byte = 0xb8
)

type wasmFuncType struct {
	params  []byte
	results []byte
}

type wasmImport struct {
	module  string
	name    string
	typeIdx uint32
}

type wasmLocalDecl struct {
	count uint32
	typ   byte
}

type wasmFuncBody struct {
	typeIdx uint32
	locals  []wasmLocalDecl
	code    []byte
}

type wasmExport struct {
	name string
	kind byte
	idx  uint32
}

type wasmModuleBuilder struct {
	types      []wasmFuncType
	imports    []wasmImport
	funcs      []wasmFuncBody
	exports    []wasmExport
	useMemory  bool
	initPages  uint32
	hasHeapPtr bool
}

func (m *wasmModuleBuilder) addType(params, results []byte) uint32 {
	for i, t := range m.types {
		if bytes.Equal(t.params, params) && bytes.Equal(t.results, results) {
			return uint32(i)
		}
	}

	idx := uint32(len(m.types))
	m.types = append(m.types, wasmFuncType{
		params:  append([]byte(nil), params...),
		results: append([]byte(nil), results...),
	})

	return idx
}

func (m *wasmModuleBuilder) addFuncImport(module, name string, typeIdx uint32) uint32 {
	idx := uint32(len(m.imports))
	m.imports = append(m.imports, wasmImport{
		module:  module,
		name:    name,
		typeIdx: typeIdx,
	})

	return idx
}

// addFunc appends a defined function and returns its Wasm function index
// (accounting for imported functions occupying indices 0..len(imports)-1).
func (m *wasmModuleBuilder) addFunc(typeIdx uint32, locals []wasmLocalDecl, code []byte) uint32 {
	idx := uint32(len(m.imports) + len(m.funcs))
	m.funcs = append(m.funcs, wasmFuncBody{
		typeIdx: typeIdx,
		locals:  locals,
		code:    code,
	})

	return idx
}

func (m *wasmModuleBuilder) addExport(name string, kind byte, idx uint32) {
	m.exports = append(m.exports, wasmExport{name: name, kind: kind, idx: idx})
}

func (m *wasmModuleBuilder) build() []byte {
	var out []byte
	out = append(out, 0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00)

	if len(m.types) > 0 {
		out = appendSection(out, wasmSecType, m.encodeTypes())
	}

	if len(m.imports) > 0 {
		out = appendSection(out, wasmSecImport, m.encodeImports())
	}

	if len(m.funcs) > 0 {
		var sec []byte
		sec = appendULEB(sec, uint32(len(m.funcs)))

		for _, f := range m.funcs {
			sec = appendULEB(sec, f.typeIdx)
		}

		out = appendSection(out, wasmSecFunction, sec)
	}

	if m.useMemory {
		var sec []byte
		sec = appendULEB(sec, 1)
		sec = append(sec, 0x00)
		sec = appendULEB(sec, max(m.initPages, 1))
		out = appendSection(out, wasmSecMemory, sec)
	}

	if m.hasHeapPtr {
		var sec []byte
		sec = appendULEB(sec, 1)
		sec = append(sec, wasmI32, 0x01) // mut i32
		sec = append(sec, wI32Const)
		sec = appendSLEB(sec, 16)
		sec = append(sec, wEnd)
		out = appendSection(out, wasmSecGlobal, sec)
	}

	if len(m.exports) > 0 {
		out = appendSection(out, wasmSecExport, m.encodeExports())
	}

	if len(m.funcs) > 0 {
		out = appendSection(out, wasmSecCode, m.encodeCode())
	}

	return out
}

func (m *wasmModuleBuilder) encodeTypes() []byte {
	var sec []byte
	sec = appendULEB(sec, uint32(len(m.types)))

	for _, t := range m.types {
		sec = append(sec, 0x60)
		sec = appendULEB(sec, uint32(len(t.params)))
		sec = append(sec, t.params...)
		sec = appendULEB(sec, uint32(len(t.results)))
		sec = append(sec, t.results...)
	}

	return sec
}

func (m *wasmModuleBuilder) encodeImports() []byte {
	var sec []byte
	sec = appendULEB(sec, uint32(len(m.imports)))

	for _, im := range m.imports {
		sec = appendULEB(sec, uint32(len(im.module)))
		sec = append(sec, im.module...)
		sec = appendULEB(sec, uint32(len(im.name)))
		sec = append(sec, im.name...)
		sec = append(sec, wasmImportFunc)
		sec = appendULEB(sec, im.typeIdx)
	}

	return sec
}

func (m *wasmModuleBuilder) encodeExports() []byte {
	var sec []byte
	sec = appendULEB(sec, uint32(len(m.exports)))

	for _, ex := range m.exports {
		sec = appendULEB(sec, uint32(len(ex.name)))
		sec = append(sec, ex.name...)
		sec = append(sec, ex.kind)
		sec = appendULEB(sec, ex.idx)
	}

	return sec
}

func (m *wasmModuleBuilder) encodeCode() []byte {
	var sec []byte
	sec = appendULEB(sec, uint32(len(m.funcs)))

	for _, f := range m.funcs {
		var body []byte
		body = appendULEB(body, uint32(len(f.locals)))

		for _, l := range f.locals {
			body = appendULEB(body, l.count)
			body = append(body, l.typ)
		}

		body = append(body, f.code...)
		body = append(body, wEnd)

		sec = appendULEB(sec, uint32(len(body)))
		sec = append(sec, body...)
	}

	return sec
}

func appendSection(dst []byte, id byte, payload []byte) []byte {
	dst = append(dst, id)
	dst = appendULEB(dst, uint32(len(payload)))
	dst = append(dst, payload...)

	return dst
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

func appendSLEB(dst []byte, v int32) []byte {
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

func appendF64(dst []byte, v float64) []byte {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], math.Float64bits(v))

	return append(dst, b[:]...)
}

// codeBuf is a lightweight builder for WebAssembly bytecode instructions.
type codeBuf struct {
	b []byte
}

func (c *codeBuf) op(o byte)           { c.b = append(c.b, o) }
func (c *codeBuf) u32(v uint32)        { c.b = appendULEB(c.b, v) }
func (c *codeBuf) i32(v int32)         { c.b = appendSLEB(c.b, v) }
func (c *codeBuf) i32Const(v int32)    { c.op(wI32Const); c.i32(v) }
func (c *codeBuf) f64Const(v float64)  { c.op(wF64Const); c.b = appendF64(c.b, v) }
func (c *codeBuf) localGet(idx uint32) { c.op(wLocalGet); c.u32(idx) }
func (c *codeBuf) localSet(idx uint32) { c.op(wLocalSet); c.u32(idx) }
func (c *codeBuf) localTee(idx uint32) { c.op(wLocalTee); c.u32(idx) }
func (c *codeBuf) globalGet(idx uint32) {
	c.op(wGlobalGet)
	c.u32(idx)
}
func (c *codeBuf) globalSet(idx uint32) {
	c.op(wGlobalSet)
	c.u32(idx)
}
func (c *codeBuf) block()            { c.op(wBlock); c.op(wasmVoid) }
func (c *codeBuf) loop()             { c.op(wLoop); c.op(wasmVoid) }
func (c *codeBuf) ifVoid()           { c.op(wIf); c.op(wasmVoid) }
func (c *codeBuf) ifF64()            { c.op(wIf); c.op(wasmF64) }
func (c *codeBuf) elseOp()           { c.op(wElse) }
func (c *codeBuf) end()              { c.op(wEnd) }
func (c *codeBuf) br(depth uint32)   { c.op(wBr); c.u32(depth) }
func (c *codeBuf) brIf(depth uint32) { c.op(wBrIf); c.u32(depth) }
func (c *codeBuf) call(fnIdx uint32) { c.op(wCall); c.u32(fnIdx) }
func (c *codeBuf) truncSatF64S()     { c.op(wMiscPrefix); c.u32(uint32(wI32TruncSatF64S)) }
func (c *codeBuf) truncSatF64U()     { c.op(wMiscPrefix); c.u32(uint32(wI32TruncSatF64U)) }
func (c *codeBuf) truncSatI64F64S()  { c.op(wMiscPrefix); c.u32(uint32(wI64TruncSatF64S)) }
func (c *codeBuf) memoryFill()       { c.op(wMiscPrefix); c.u32(uint32(wMemoryFill)); c.op(0x00) }
func (c *codeBuf) memLoad(op byte, align, off uint32) {
	c.op(op)
	c.u32(align)
	c.u32(off)
}
func (c *codeBuf) memStore(op byte, align, off uint32) {
	c.op(op)
	c.u32(align)
	c.u32(off)
}
