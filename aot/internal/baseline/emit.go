package baseline

import (
	"encoding/binary"
	"math"
	"slices"
)

// Core WebAssembly binary value and block types.
const (
	tI32  byte = 0x7f
	tI64  byte = 0x7e
	tF32  byte = 0x7d
	tF64  byte = 0x7c
	tVoid byte = 0x40
)

// WebAssembly binary sections and external kinds.
const (
	secType     byte = 1
	secImport   byte = 2
	secFunction byte = 3
	secExport   byte = 7
	secCode     byte = 10

	externFunc   byte = 0x00
	externTable  byte = 0x01
	externMemory byte = 0x02
	externGlobal byte = 0x03

	elemFuncRef byte = 0x70
)

// Core WebAssembly opcodes used by the baseline compiler.
const (
	opUnreachable  byte = 0x00
	opBlock        byte = 0x02
	opLoop         byte = 0x03
	opIf           byte = 0x04
	opElse         byte = 0x05
	opEnd          byte = 0x0b
	opBr           byte = 0x0c
	opBrIf         byte = 0x0d
	opBrTable      byte = 0x0e
	opReturn       byte = 0x0f
	opCall         byte = 0x10
	opCallIndirect byte = 0x11
	opDrop         byte = 0x1a
	opSelect       byte = 0x1b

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
	opI64Store   byte = 0x37
	opF32Store   byte = 0x38
	opF64Store   byte = 0x39
	opI32Store8  byte = 0x3a
	opI32Store16 byte = 0x3b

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
	opI32LeS byte = 0x4c
	opI32LeU byte = 0x4d
	opI32GeS byte = 0x4e
	opI32GeU byte = 0x4f

	opI64Eqz byte = 0x50
	opI64Eq  byte = 0x51
	opI64Ne  byte = 0x52
	opI64LtS byte = 0x53
	opI64LtU byte = 0x54
	opI64GtS byte = 0x55
	opI64GtU byte = 0x56
	opI64LeS byte = 0x57
	opI64LeU byte = 0x58
	opI64GeS byte = 0x59
	opI64GeU byte = 0x5a

	opF64Eq byte = 0x61
	opF64Ne byte = 0x62
	opF64Lt byte = 0x63
	opF64Gt byte = 0x64
	opF64Le byte = 0x65
	opF64Ge byte = 0x66

	opI32Add  byte = 0x6a
	opI32Sub  byte = 0x6b
	opI32Mul  byte = 0x6c
	opI32RemS byte = 0x6f
	opI32And  byte = 0x71
	opI32Or   byte = 0x72
	opI32Xor  byte = 0x73
	opI32Shl  byte = 0x74
	opI32ShrS byte = 0x75
	opI32ShrU byte = 0x76

	opI64Add  byte = 0x7c
	opI64Sub  byte = 0x7d
	opI64Mul  byte = 0x7e
	opI64And  byte = 0x83
	opI64Or   byte = 0x84
	opI64Xor  byte = 0x85
	opI64Shl  byte = 0x86
	opI64ShrS byte = 0x87
	opI64ShrU byte = 0x88

	opF64Abs   byte = 0x99
	opF64Neg   byte = 0x9a
	opF64Ceil  byte = 0x9b
	opF64Floor byte = 0x9c
	opF64Trunc byte = 0x9d
	opF64Sqrt  byte = 0x9f
	opF64Add   byte = 0xa0
	opF64Sub   byte = 0xa1
	opF64Mul   byte = 0xa2
	opF64Div   byte = 0xa3
	opF64Min   byte = 0xa4
	opF64Max   byte = 0xa5

	opI32WrapI64        byte = 0xa7
	opI64ExtendI32S     byte = 0xac
	opI64ExtendI32U     byte = 0xad
	opF32DemoteF64      byte = 0xb6
	opF64ConvertI32S    byte = 0xb7
	opF64ConvertI32U    byte = 0xb8
	opF64ConvertI64S    byte = 0xb9
	opF64PromoteF32     byte = 0xbb
	opI64ReinterpretF64 byte = 0xbd
	opF64ReinterpretI64 byte = 0xbf

	opPrefixFC byte = 0xfc
)

// 0xfc-prefixed non-trapping float-to-int sub-opcodes.
const (
	fcI32TruncSatF64S uint32 = 2
	fcI32TruncSatF64U uint32 = 3
	fcI64TruncSatF64S uint32 = 6
)

// helperID identifies an internal non-exported Wasm helper function emitted
// once per compiled module (shared by all functions in the module).
type helperID uint8

const (
	helperTAGet helperID = iota
	helperTAPut
	helperArrAppend
	helperCall0
	helperCall1
	helperCall2
	helperCall3
	helperCallN
	helperIntrArrPush
	helperIntrArrPop
	helperCount
)

type callFixupKind uint8

const (
	fixupRT callFixupKind = iota
	fixupHelper
	fixupModuleFunc
	fixupExtraHelper
)

// callFixup records a deferred rtImport, internal helper, or intra-module
// function call index in a wasmCode buffer.
type callFixup struct {
	at   int
	kind callFixupKind
	idx  uint32
}

// wasmCode is a function body instruction stream under construction.
type wasmCode struct {
	b      []byte
	fixups []callFixup
}

func (c *wasmCode) op(o ...byte) { c.b = append(c.b, o...) }

func (c *wasmCode) u32(v uint32) { c.b = appendULEB(c.b, uint64(v)) }

func (c *wasmCode) fc(sub uint32) {
	c.op(opPrefixFC)
	c.u32(sub)
}

func (c *wasmCode) i32Const(v int32) {
	c.op(opI32Const)
	c.b = appendSLEB(c.b, int64(v))
}

func (c *wasmCode) i64Const(v int64) {
	c.op(opI64Const)
	c.b = appendSLEB(c.b, v)
}

func (c *wasmCode) u64Const(v uint64) {
	c.i64Const(int64(v))
}

func (c *wasmCode) f64Const(v float64) {
	c.op(opF64Const)
	c.b = binary.LittleEndian.AppendUint64(c.b, math.Float64bits(v))
}

func (c *wasmCode) localGet(i uint32) { c.op(opLocalGet); c.u32(i) }
func (c *wasmCode) localSet(i uint32) { c.op(opLocalSet); c.u32(i) }
func (c *wasmCode) localTee(i uint32) { c.op(opLocalTee); c.u32(i) }

func (c *wasmCode) globalGet(i uint32) { c.op(opGlobalGet); c.u32(i) }
func (c *wasmCode) globalSet(i uint32) { c.op(opGlobalSet); c.u32(i) }

func (c *wasmCode) block(bt byte)  { c.op(opBlock, bt) }
func (c *wasmCode) loop(bt byte)   { c.op(opLoop, bt) }
func (c *wasmCode) ifOpen(bt byte) { c.op(opIf, bt) }
func (c *wasmCode) elseOp()        { c.op(opElse) }
func (c *wasmCode) end()           { c.op(opEnd) }

func (c *wasmCode) br(depth uint32)   { c.op(opBr); c.u32(depth) }
func (c *wasmCode) brIf(depth uint32) { c.op(opBrIf); c.u32(depth) }

func (c *wasmCode) brTable(targets []uint32, def uint32) {
	c.op(opBrTable)
	c.u32(uint32(len(targets)))

	for _, t := range targets {
		c.u32(t)
	}

	c.u32(def)
}

func (c *wasmCode) mem(o byte, align, offset uint32) {
	c.op(o)
	c.u32(align)
	c.u32(offset)
}

func (c *wasmCode) callRT(rt rtImport) {
	c.op(opCall)
	c.fixups = append(c.fixups, callFixup{at: len(c.b), kind: fixupRT, idx: uint32(rt)})
}

func (c *wasmCode) callHelper(h helperID) {
	c.op(opCall)
	c.fixups = append(c.fixups, callFixup{at: len(c.b), kind: fixupHelper, idx: uint32(h)})
}

func (c *wasmCode) callModuleFunc(funcIdx uint32) {
	c.op(opCall)
	c.fixups = append(c.fixups, callFixup{at: len(c.b), kind: fixupModuleFunc, idx: funcIdx})
}

func (c *wasmCode) callExtraHelper(extraIdx uint32) {
	c.op(opCall)
	c.fixups = append(c.fixups, callFixup{at: len(c.b), kind: fixupExtraHelper, idx: extraIdx})
}

func (c *wasmCode) callIndirect(typeIdx, tableIdx uint32) {
	c.op(opCallIndirect)
	c.u32(typeIdx)
	c.u32(tableIdx)
}

func (c *wasmCode) resolve(rtIndex, helperIndex []uint32, funcBase, extraBase uint32) []byte {
	out := make([]byte, 0, len(c.b)+3*len(c.fixups))
	prev := 0

	for _, fx := range c.fixups {
		out = append(out, c.b[prev:fx.at]...)

		switch fx.kind {
		case fixupRT:
			out = appendULEB(out, uint64(rtIndex[fx.idx]))
		case fixupHelper:
			out = appendULEB(out, uint64(helperIndex[fx.idx]))
		case fixupModuleFunc:
			out = appendULEB(out, uint64(funcBase+fx.idx))
		case fixupExtraHelper:
			out = appendULEB(out, uint64(extraBase+fx.idx))
		}

		prev = fx.at
	}

	return append(out, c.b[prev:]...)
}

// wasmFunc is one compiled baseline function or internal helper in a module.
type wasmFunc struct {
	name   string
	sig    FuncSig // non-empty only for internal helpers; exported funcs use AOTFuncSig
	locals []byte
	body   *wasmCode
}

// wasmModule assembles a complete shared-memory baseline Wasm binary.
type wasmModule struct {
	needMemory   bool
	needSP       bool
	needTable    bool
	rtUsed       [rtImportCount]bool
	helperUsed   [helperCount]bool
	helperFuncs  [helperCount]wasmFunc
	extraHelpers []wasmFunc
	funcs        []wasmFunc
}

func (m *wasmModule) useRT(rt rtImport) {
	m.rtUsed[rt] = true
}

func (m *wasmModule) useHelper(h helperID, build func() wasmFunc) {
	if m.helperUsed[h] {
		return
	}

	m.helperUsed[h] = true
	m.helperFuncs[h] = build()
}

func (m *wasmModule) addExtraHelper(wf wasmFunc) uint32 {
	idx := uint32(len(m.extraHelpers))
	m.extraHelpers = append(m.extraHelpers, wf)

	return idx
}

// encode emits the complete Core WebAssembly binary and the ordered list of
// imported qjs_rt_* helper names (for manifest / cache keying).
func (m *wasmModule) encode() ([]byte, []string) {
	var (
		types       []FuncSig
		funcImports []rtImport
		rtIndex     = make([]uint32, rtImportCount)
		helperIndex = make([]uint32, helperCount)
	)

	internType := func(sig FuncSig) uint32 {
		for i, t := range types {
			if slices.Equal(t.Params, sig.Params) && slices.Equal(t.Results, sig.Results) {
				return uint32(i)
			}
		}

		types = append(types, sig)

		return uint32(len(types) - 1)
	}

	aotTypeIdx := internType(AOTFuncSig())

	var (
		importTypes []uint32
		importNames []string
	)

	for rt := range rtImportCount {
		if !m.rtUsed[rt] {
			continue
		}

		rtIndex[rt] = uint32(len(funcImports))
		funcImports = append(funcImports, rt)
		importTypes = append(importTypes, internType(rtSpecs[rt].sig))
		importNames = append(importNames, rtSpecs[rt].name)
	}

	allFuncs := make([]wasmFunc, 0, len(m.funcs)+int(helperCount)+len(m.extraHelpers))
	funcTypeIdxs := make([]uint32, 0, len(m.funcs)+int(helperCount)+len(m.extraHelpers))
	funcBase := uint32(len(funcImports))

	for _, f := range m.funcs {
		allFuncs = append(allFuncs, f)
		funcTypeIdxs = append(funcTypeIdxs, aotTypeIdx)
	}

	for h := range helperCount {
		if !m.helperUsed[h] {
			continue
		}

		helperIndex[h] = uint32(len(funcImports) + len(allFuncs))
		hf := m.helperFuncs[h]
		allFuncs = append(allFuncs, hf)
		funcTypeIdxs = append(funcTypeIdxs, internType(hf.sig))
	}

	extraBase := uint32(len(funcImports) + len(allFuncs))
	for _, ef := range m.extraHelpers {
		allFuncs = append(allFuncs, ef)
		funcTypeIdxs = append(funcTypeIdxs, internType(ef.sig))
	}

	out := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	out = appendSection(out, secType, encodeTypes(types))

	importCount := len(funcImports)
	if m.needMemory {
		importCount++
	}

	if m.needSP {
		importCount++
	}

	if m.needTable {
		importCount++
	}

	if importCount > 0 {
		out = appendSection(out, secImport, m.encodeImports(funcImports, importTypes, importCount))
	}

	out = appendSection(out, secFunction, encodeFuncTypeList(funcTypeIdxs))
	out = appendSection(out, secExport, m.encodeExports(funcBase))
	out = appendSection(out, secCode, encodeCodeList(allFuncs, rtIndex, helperIndex, funcBase, extraBase))

	return out, importNames
}

func (m *wasmModule) encodeImports(funcImports []rtImport, importTypes []uint32, total int) []byte {
	sec := appendULEB(nil, uint64(total))

	if m.needMemory {
		sec = appendName(sec, ImportModule)
		sec = appendName(sec, ImportMemory)
		sec = append(sec, externMemory, 0x00) // limits: min only, no max
		sec = appendULEB(sec, 1)
	}

	if m.needSP {
		sec = appendName(sec, ImportModule)
		sec = appendName(sec, ImportStackPointer)
		sec = append(sec, externGlobal, tI32, 0x01) // mutable i32
	}

	if m.needTable {
		sec = appendName(sec, ImportModule)
		sec = appendName(sec, ImportTable)
		sec = append(sec, externTable, elemFuncRef, 0x00, 0x00) // funcref, min 0, no max
	}

	for i, rt := range funcImports {
		sec = appendName(sec, ImportModule)
		sec = appendName(sec, rtSpecs[rt].name)
		sec = append(sec, externFunc)
		sec = appendULEB(sec, uint64(importTypes[i]))
	}

	return sec
}

func (m *wasmModule) encodeExports(nFuncImports uint32) []byte {
	sec := appendULEB(nil, uint64(len(m.funcs)))

	for i, f := range m.funcs {
		sec = appendName(sec, f.name)
		sec = append(sec, externFunc)
		sec = appendULEB(sec, uint64(nFuncImports+uint32(i)))
	}

	return sec
}

func encodeCodeList(funcs []wasmFunc, rtIndex, helperIndex []uint32, funcBase, extraBase uint32) []byte {
	sec := appendULEB(nil, uint64(len(funcs)))

	for _, f := range funcs {
		decls := compressLocals(f.locals)
		body := appendULEB(nil, uint64(len(decls)))

		for _, r := range decls {
			body = appendULEB(body, uint64(r.count))
			body = append(body, r.typ)
		}

		body = append(body, f.body.resolve(rtIndex, helperIndex, funcBase, extraBase)...)
		body = append(body, opEnd)

		sec = appendULEB(sec, uint64(len(body)))
		sec = append(sec, body...)
	}

	return sec
}

type localRun struct {
	count uint32
	typ   byte
}

func compressLocals(types []byte) []localRun {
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

func encodeTypes(types []FuncSig) []byte {
	sec := appendULEB(nil, uint64(len(types)))

	for _, t := range types {
		sec = append(sec, 0x60)
		sec = appendULEB(sec, uint64(len(t.Params)))

		for _, p := range t.Params {
			sec = append(sec, valTypeByte(p))
		}

		sec = appendULEB(sec, uint64(len(t.Results)))

		for _, r := range t.Results {
			sec = append(sec, valTypeByte(r))
		}
	}

	return sec
}

func encodeFuncTypeList(typeIdxs []uint32) []byte {
	sec := appendULEB(nil, uint64(len(typeIdxs)))

	for _, idx := range typeIdxs {
		sec = appendULEB(sec, uint64(idx))
	}

	return sec
}

func valTypeByte(t ValType) byte {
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
