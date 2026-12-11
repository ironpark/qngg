package baseline

import (
	"encoding/binary"
	"math"
	"slices"

	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmenc"
)

// Core WebAssembly binary value and block types.
const (
	tI32  = wasmenc.TypeI32
	tI64  = wasmenc.TypeI64
	tF32  = wasmenc.TypeF32
	tF64  = wasmenc.TypeF64
	tVoid = wasmenc.TypeVoid
)

// WebAssembly binary sections and external kinds.
const (
	secType     = wasmenc.SecType
	secImport   = wasmenc.SecImport
	secFunction = wasmenc.SecFunction
	secExport   = wasmenc.SecExport
	secCode     = wasmenc.SecCode

	externFunc   = wasmenc.ExternFunc
	externTable  = wasmenc.ExternTable
	externMemory = wasmenc.ExternMemory
	externGlobal = wasmenc.ExternGlobal

	elemFuncRef = wasmenc.TypeFuncRef
)

// Core WebAssembly opcodes used by the baseline compiler.
const (
	opUnreachable  = wasmenc.OpUnreachable
	opBlock        = wasmenc.OpBlock
	opLoop         = wasmenc.OpLoop
	opIf           = wasmenc.OpIf
	opElse         = wasmenc.OpElse
	opEnd          = wasmenc.OpEnd
	opBr           = wasmenc.OpBr
	opBrIf         = wasmenc.OpBrIf
	opBrTable      = wasmenc.OpBrTable
	opReturn       = wasmenc.OpReturn
	opCall         = wasmenc.OpCall
	opCallIndirect = wasmenc.OpCallIndirect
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
	opI32LeS = wasmenc.OpI32LeS
	opI32LeU = wasmenc.OpI32LeU
	opI32GeS = wasmenc.OpI32GeS
	opI32GeU = wasmenc.OpI32GeU

	opI64Eqz = wasmenc.OpI64Eqz
	opI64Eq  = wasmenc.OpI64Eq
	opI64Ne  = wasmenc.OpI64Ne
	opI64LtS = wasmenc.OpI64LtS
	opI64LtU = wasmenc.OpI64LtU
	opI64GtS = wasmenc.OpI64GtS
	opI64GtU = wasmenc.OpI64GtU
	opI64LeS = wasmenc.OpI64LeS
	opI64LeU = wasmenc.OpI64LeU
	opI64GeS = wasmenc.OpI64GeS
	opI64GeU = wasmenc.OpI64GeU

	opF64Eq = wasmenc.OpF64Eq
	opF64Ne = wasmenc.OpF64Ne
	opF64Lt = wasmenc.OpF64Lt
	opF64Gt = wasmenc.OpF64Gt
	opF64Le = wasmenc.OpF64Le
	opF64Ge = wasmenc.OpF64Ge

	opI32Add  = wasmenc.OpI32Add
	opI32Sub  = wasmenc.OpI32Sub
	opI32Mul  = wasmenc.OpI32Mul
	opI32RemS = wasmenc.OpI32RemS
	opI32And  = wasmenc.OpI32And
	opI32Or   = wasmenc.OpI32Or
	opI32Xor  = wasmenc.OpI32Xor
	opI32Shl  = wasmenc.OpI32Shl
	opI32ShrS = wasmenc.OpI32ShrS
	opI32ShrU = wasmenc.OpI32ShrU

	opI64Add  = wasmenc.OpI64Add
	opI64Sub  = wasmenc.OpI64Sub
	opI64Mul  = wasmenc.OpI64Mul
	opI64And  = wasmenc.OpI64And
	opI64Or   = wasmenc.OpI64Or
	opI64Xor  = wasmenc.OpI64Xor
	opI64Shl  = wasmenc.OpI64Shl
	opI64ShrS = wasmenc.OpI64ShrS
	opI64ShrU = wasmenc.OpI64ShrU

	opF64Abs   = wasmenc.OpF64Abs
	opF64Neg   = wasmenc.OpF64Neg
	opF64Ceil  = wasmenc.OpF64Ceil
	opF64Floor = wasmenc.OpF64Floor
	opF64Trunc = wasmenc.OpF64Trunc
	opF64Sqrt  = wasmenc.OpF64Sqrt
	opF64Add   = wasmenc.OpF64Add
	opF64Sub   = wasmenc.OpF64Sub
	opF64Mul   = wasmenc.OpF64Mul
	opF64Div   = wasmenc.OpF64Div
	opF64Min   = wasmenc.OpF64Min
	opF64Max   = wasmenc.OpF64Max

	opI32WrapI64        = wasmenc.OpI32WrapI64
	opI64ExtendI32S     = wasmenc.OpI64ExtendI32S
	opI64ExtendI32U     = wasmenc.OpI64ExtendI32U
	opF32DemoteF64      = wasmenc.OpF32DemoteF64
	opF64ConvertI32S    = wasmenc.OpF64ConvertI32S
	opF64ConvertI32U    = wasmenc.OpF64ConvertI32U
	opF64ConvertI64S    = wasmenc.OpF64ConvertI64S
	opF64PromoteF32     = wasmenc.OpF64PromoteF32
	opI64ReinterpretF64 = wasmenc.OpI64ReinterpretF64
	opF64ReinterpretI64 = wasmenc.OpF64ReinterpretI64

	opPrefixFC = wasmenc.OpPrefixFC
)

// 0xfc-prefixed non-trapping float-to-int sub-opcodes.
const (
	fcI32TruncSatF64S = wasmenc.FCI32TruncSatF64S
	fcI32TruncSatF64U = wasmenc.FCI32TruncSatF64U
	fcI64TruncSatF64S = wasmenc.FCI64TruncSatF64S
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

// helperNames name the internal helpers in Output.FuncNames.
var helperNames = [helperCount]string{
	helperTAGet:       "$ta_get",
	helperTAPut:       "$ta_put",
	helperArrAppend:   "$arr_append",
	helperCall0:       "$call0",
	helperCall1:       "$call1",
	helperCall2:       "$call2",
	helperCall3:       "$call3",
	helperCallN:       "$callN",
	helperIntrArrPush: "$intr_arr_push",
	helperIntrArrPop:  "$intr_arr_pop",
}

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
	// ctrl counts the structured control constructs (block, loop, if)
	// opened, for the per-function compile cost limit (see ssaCost).
	ctrl int
}

func (c *wasmCode) op(o ...byte) { c.b = append(c.b, o...) }

func (c *wasmCode) u32(v uint32) { c.b = wasmenc.AppendULEB(c.b, uint64(v)) }

func (c *wasmCode) fc(sub uint32) {
	c.op(opPrefixFC)
	c.u32(sub)
}

func (c *wasmCode) i32Const(v int32) {
	c.op(opI32Const)
	c.b = wasmenc.AppendSLEB(c.b, int64(v))
}

func (c *wasmCode) i64Const(v int64) {
	c.op(opI64Const)
	c.b = wasmenc.AppendSLEB(c.b, v)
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

func (c *wasmCode) block(bt byte)  { c.ctrl++; c.op(opBlock, bt) }
func (c *wasmCode) loop(bt byte)   { c.ctrl++; c.op(opLoop, bt) }
func (c *wasmCode) ifOpen(bt byte) { c.ctrl++; c.op(opIf, bt) }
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

func (c *wasmCode) callRT(rt rtabi.Import) {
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
			out = wasmenc.AppendULEB(out, uint64(rtIndex[fx.idx]))
		case fixupHelper:
			out = wasmenc.AppendULEB(out, uint64(helperIndex[fx.idx]))
		case fixupModuleFunc:
			out = wasmenc.AppendULEB(out, uint64(funcBase+fx.idx))
		case fixupExtraHelper:
			out = wasmenc.AppendULEB(out, uint64(extraBase+fx.idx))
		}

		prev = fx.at
	}

	return append(out, c.b[prev:]...)
}

// wasmFunc is one compiled baseline function or internal helper in a module.
type wasmFunc struct {
	name   string
	debug  string        // names an internal helper in Output.FuncNames; not encoded
	sig    rtabi.FuncSig // non-empty only for internal helpers; exported funcs use AOTFuncSig
	locals []byte
	body   *wasmCode
}

// Type indices of the C function signatures called through
// __indirect_function_table by emitCallCFuncF64. encode interns them right
// after AOTFuncSig (index 0) whenever wasmModule.needCFuncTypes is set.
const (
	cfuncTypeFF  = 1 // (f64) -> f64, JS_CFUNC_f_f
	cfuncTypeFFF = 2 // (f64, f64) -> f64, JS_CFUNC_f_f_f
)

// wasmModule assembles a complete shared-memory baseline Wasm binary.
type wasmModule struct {
	stressReport   *DeoptStressReport // deopt stress mode (Options.DeoptStress)
	needMemory     bool
	needSP         bool
	needTable      bool
	needCFuncTypes bool
	rtUsed         [rtabi.ImportCount]bool
	helperUsed     [helperCount]bool
	helperFuncs    [helperCount]wasmFunc
	extraHelpers   []wasmFunc
	funcs          []wasmFunc
}

func (m *wasmModule) useRT(rt rtabi.Import) {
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

// encode emits the complete Core WebAssembly binary, the ordered list of
// imported qjs_rt_* helper names (for manifest / cache keying), and the names
// of the functions the module defines (see Output.FuncNames).
func (m *wasmModule) encode() ([]byte, []string, []string) {
	var (
		types       []rtabi.FuncSig
		funcImports []rtabi.Import
		rtIndex     = make([]uint32, rtabi.ImportCount)
		helperIndex = make([]uint32, helperCount)
	)

	internType := func(sig rtabi.FuncSig) uint32 {
		for i, t := range types {
			if slices.Equal(t.Params, sig.Params) && slices.Equal(t.Results, sig.Results) {
				return uint32(i)
			}
		}

		types = append(types, sig)

		return uint32(len(types) - 1)
	}

	aotTypeIdx := internType(rtabi.AOTFuncSig())

	if m.needCFuncTypes {
		// Fixed indices referenced by call_indirect in emitCallCFuncF64.
		_ = internType(rtabi.FuncSig{Params: []rtabi.ValType{rtabi.F64}, Results: []rtabi.ValType{rtabi.F64}})
		_ = internType(rtabi.FuncSig{Params: []rtabi.ValType{rtabi.F64, rtabi.F64}, Results: []rtabi.ValType{rtabi.F64}})
	}

	var (
		importTypes []uint32
		importNames []string
	)

	for rt := range rtabi.ImportCount {
		if !m.rtUsed[rt] {
			continue
		}

		rtIndex[rt] = uint32(len(funcImports))
		funcImports = append(funcImports, rt)
		importTypes = append(importTypes, internType(rt.Sig()))
		importNames = append(importNames, rt.Name())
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

	out := wasmenc.AppendHeader(nil)
	out = wasmenc.AppendSection(out, secType, encodeTypes(types))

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
		out = wasmenc.AppendSection(out, secImport, m.encodeImports(funcImports, importTypes, importCount))
	}

	out = wasmenc.AppendSection(out, secFunction, wasmenc.AppendFuncTypeIndices(nil, funcTypeIdxs))
	out = wasmenc.AppendSection(out, secExport, m.encodeExports(funcBase))
	out = wasmenc.AppendSection(out, secCode, encodeCodeList(allFuncs, rtIndex, helperIndex, funcBase, extraBase))

	names := make([]string, len(allFuncs))

	for i, f := range allFuncs {
		switch {
		case i < len(m.funcs):
			names[i] = f.name
		case f.debug != "":
			names[i] = f.debug
		default:
			names[i] = "$helper"
		}
	}

	for h := range helperCount {
		if m.helperUsed[h] {
			names[helperIndex[h]-funcBase] = helperNames[h]
		}
	}

	return out, importNames, names
}

func (m *wasmModule) encodeImports(funcImports []rtabi.Import, importTypes []uint32, total int) []byte {
	sec := wasmenc.AppendULEB(nil, uint64(total))

	if m.needMemory {
		sec = wasmenc.AppendName(sec, rtabi.ImportModule)
		sec = wasmenc.AppendName(sec, rtabi.ImportMemory)
		sec = append(sec, externMemory, 0x00) // limits: min only, no max
		sec = wasmenc.AppendULEB(sec, 1)
	}

	if m.needSP {
		sec = wasmenc.AppendName(sec, rtabi.ImportModule)
		sec = wasmenc.AppendName(sec, rtabi.ImportStackPointer)
		sec = append(sec, externGlobal, tI32, 0x01) // mutable i32
	}

	if m.needTable {
		sec = wasmenc.AppendName(sec, rtabi.ImportModule)
		sec = wasmenc.AppendName(sec, rtabi.ImportTable)
		sec = append(sec, externTable, elemFuncRef, 0x00, 0x00) // funcref, min 0, no max
	}

	for i, rt := range funcImports {
		sec = wasmenc.AppendName(sec, rtabi.ImportModule)
		sec = wasmenc.AppendName(sec, rt.Name())
		sec = append(sec, externFunc)
		sec = wasmenc.AppendULEB(sec, uint64(importTypes[i]))
	}

	return sec
}

func (m *wasmModule) encodeExports(nFuncImports uint32) []byte {
	sec := wasmenc.AppendULEB(nil, uint64(len(m.funcs)))

	for i, f := range m.funcs {
		sec = wasmenc.AppendName(sec, f.name)
		sec = append(sec, externFunc)
		sec = wasmenc.AppendULEB(sec, uint64(nFuncImports+uint32(i)))
	}

	return sec
}

func encodeCodeList(funcs []wasmFunc, rtIndex, helperIndex []uint32, funcBase, extraBase uint32) []byte {
	sec := wasmenc.AppendULEB(nil, uint64(len(funcs)))

	for _, f := range funcs {
		sec = wasmenc.AppendFuncBody(
			sec,
			wasmenc.CompressLocals(f.locals),
			f.body.resolve(rtIndex, helperIndex, funcBase, extraBase),
		)
	}

	return sec
}

func encodeTypes(types []rtabi.FuncSig) []byte {
	return wasmenc.AppendVector(nil, types, func(dst []byte, t rtabi.FuncSig) []byte {
		dst = append(dst, wasmenc.TypeFunc)
		dst = wasmenc.AppendVector(dst, t.Params, func(d []byte, p rtabi.ValType) []byte {
			return append(d, valTypeByte(p))
		})

		return wasmenc.AppendVector(dst, t.Results, func(d []byte, r rtabi.ValType) []byte {
			return append(d, valTypeByte(r))
		})
	})
}

func valTypeByte(t rtabi.ValType) byte {
	switch t {
	case rtabi.I32:
		return tI32
	case rtabi.I64:
		return tI64
	case rtabi.F32:
		return tF32
	default:
		return tF64
	}
}
