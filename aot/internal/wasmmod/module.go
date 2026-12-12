package wasmmod

import (
	"slices"

	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmenc"
)

// Func is one compiled function or internal helper in a module.
type Func struct {
	Name   string
	Debug  string        // names an internal helper in the names Encode returns; not encoded
	Sig    rtabi.FuncSig // non-empty only for internal helpers; exported funcs use AOTFuncSig
	Locals []byte
	Body   *Code
}

// Type indices of the C function signatures called through
// __indirect_function_table when code calls a JS_CFUNC_f_f or JS_CFUNC_f_f_f
// builtin directly. Encode interns them right after AOTFuncSig (index 0)
// whenever Module.NeedCFuncTypes is set.
const (
	CFuncTypeFF  = 1 // (f64) -> f64, JS_CFUNC_f_f
	CFuncTypeFFF = 2 // (f64, f64) -> f64, JS_CFUNC_f_f_f
)

// Module assembles a complete shared-memory Wasm binary that imports its
// memory, stack pointer, function table and runtime helpers from qjs.wasm and
// exports one JSAOTFunc per compiled function.
type Module struct {
	NeedMemory     bool // import qjs memory
	NeedSP         bool // import qjs __stack_pointer (global 0)
	NeedTable      bool // import qjs __indirect_function_table (table 0)
	NeedCFuncTypes bool // intern the CFuncTypeFF / CFuncTypeFFF types
	rtUsed         [rtabi.ImportCount]bool
	helperUsed     [helperCount]bool
	helperFuncs    [helperCount]Func
	// ExtraHelpers are internal functions placed after the HelperID helpers,
	// called with Code.CallExtraHelper(index).
	ExtraHelpers []Func
	// Funcs are the exported JSAOTFunc functions, called with
	// Code.CallModuleFunc(index).
	Funcs []Func
	// ExtraExports export extra helpers, after Funcs (fast-ABI entries
	// that other modules call through the function table).
	ExtraExports []ExtraExport
	// IndirectSigs are the signatures of IndirectType, interned after the
	// C function types.
	IndirectSigs []rtabi.FuncSig
}

// ExtraExport exports ExtraHelpers[Extra] as Name.
type ExtraExport struct {
	Name  string
	Extra uint32
}

// indirectTypeBase is the type index of IndirectSigs[0]: after AOTFuncSig
// and the C function types, which a module with IndirectSigs interns.
const indirectTypeBase = CFuncTypeFFF + 1

// IndirectType returns the type index of sig for call_indirect (sig is
// neither AOTFuncSig nor a C function type).
func (m *Module) IndirectType(sig rtabi.FuncSig) uint32 {
	m.NeedTable = true

	for i, t := range m.IndirectSigs {
		if slices.Equal(t.Params, sig.Params) && slices.Equal(t.Results, sig.Results) {
			return indirectTypeBase + uint32(i)
		}
	}

	m.IndirectSigs = append(m.IndirectSigs, sig)

	return indirectTypeBase + uint32(len(m.IndirectSigs)-1)
}

// UseRT imports the runtime helper rt.
func (m *Module) UseRT(rt rtabi.Import) {
	m.rtUsed[rt] = true
}

// UseHelper adds the internal helper h, built by build the first time it is
// used.
func (m *Module) UseHelper(h HelperID, build func() Func) {
	if m.helperUsed[h] {
		return
	}

	m.helperUsed[h] = true
	m.helperFuncs[h] = build()
}

// MergeRequirements collects independently emitted Tier 1 bodies' imports
// and fixed helpers. Encode assigns both sets of indices in ID order.
func (m *Module) MergeRequirements(src *Module) {
	if len(src.ExtraHelpers)+len(src.ExtraExports)+len(src.IndirectSigs)+len(src.Funcs) != 0 {
		panic("wasmmod: cannot merge module-local indices")
	}

	m.NeedMemory = m.NeedMemory || src.NeedMemory
	m.NeedSP = m.NeedSP || src.NeedSP
	m.NeedTable = m.NeedTable || src.NeedTable
	m.NeedCFuncTypes = m.NeedCFuncTypes || src.NeedCFuncTypes

	for i, used := range src.rtUsed {
		if used {
			m.rtUsed[i] = true
		}
	}

	for i, used := range src.helperUsed {
		if used && !m.helperUsed[i] {
			m.helperUsed[i] = true
			m.helperFuncs[i] = src.helperFuncs[i]
		}
	}
}

// AddExtraHelper appends wf to ExtraHelpers and returns its index.
func (m *Module) AddExtraHelper(wf Func) uint32 {
	idx := uint32(len(m.ExtraHelpers))
	m.ExtraHelpers = append(m.ExtraHelpers, wf)

	return idx
}

// Encode emits the complete Core WebAssembly binary, the ordered list of
// imported qjs_rt_* helper names (for manifest / cache keying), and the names
// of the functions the module defines, in function index order after the
// imports.
func (m *Module) Encode() ([]byte, []string, []string) {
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

	if m.NeedCFuncTypes || len(m.IndirectSigs) > 0 {
		// Fixed indices referenced by call_indirect in emitCallCFuncF64.
		_ = internType(rtabi.FuncSig{Params: []rtabi.ValType{rtabi.F64}, Results: []rtabi.ValType{rtabi.F64}})
		_ = internType(rtabi.FuncSig{Params: []rtabi.ValType{rtabi.F64, rtabi.F64}, Results: []rtabi.ValType{rtabi.F64}})
	}

	for _, sig := range m.IndirectSigs {
		_ = internType(sig) // indirectTypeBase + i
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

	allFuncs := make([]Func, 0, len(m.Funcs)+int(helperCount)+len(m.ExtraHelpers))
	funcTypeIdxs := make([]uint32, 0, len(m.Funcs)+int(helperCount)+len(m.ExtraHelpers))
	funcBase := uint32(len(funcImports))

	for _, f := range m.Funcs {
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
		funcTypeIdxs = append(funcTypeIdxs, internType(hf.Sig))
	}

	extraBase := uint32(len(funcImports) + len(allFuncs))
	for _, ef := range m.ExtraHelpers {
		allFuncs = append(allFuncs, ef)
		funcTypeIdxs = append(funcTypeIdxs, internType(ef.Sig))
	}

	out := wasmenc.AppendHeader(nil)
	out = wasmenc.AppendSection(out, wasmenc.SecType, encodeTypes(types))

	importCount := len(funcImports)
	if m.NeedMemory {
		importCount++
	}

	if m.NeedSP {
		importCount++
	}

	if m.NeedTable {
		importCount++
	}

	if importCount > 0 {
		out = wasmenc.AppendSection(out, wasmenc.SecImport, m.encodeImports(funcImports, importTypes, importCount))
	}

	out = wasmenc.AppendSection(out, wasmenc.SecFunction, wasmenc.AppendFuncTypeIndices(nil, funcTypeIdxs))
	out = wasmenc.AppendSection(out, wasmenc.SecExport, m.encodeExports(funcBase, extraBase))
	out = wasmenc.AppendSection(out, wasmenc.SecCode, encodeCodeList(allFuncs, rtIndex, helperIndex, funcBase, extraBase))

	names := make([]string, len(allFuncs))

	for i, f := range allFuncs {
		switch {
		case i < len(m.Funcs):
			names[i] = f.Name
		case f.Debug != "":
			names[i] = f.Debug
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

func (m *Module) encodeImports(funcImports []rtabi.Import, importTypes []uint32, total int) []byte {
	sec := wasmenc.AppendULEB(nil, uint64(total))

	if m.NeedMemory {
		sec = wasmenc.AppendName(sec, rtabi.ImportModule)
		sec = wasmenc.AppendName(sec, rtabi.ImportMemory)
		sec = append(sec, wasmenc.ExternMemory, 0x00) // limits: min only, no max
		sec = wasmenc.AppendULEB(sec, 1)
	}

	if m.NeedSP {
		sec = wasmenc.AppendName(sec, rtabi.ImportModule)
		sec = wasmenc.AppendName(sec, rtabi.ImportStackPointer)
		sec = append(sec, wasmenc.ExternGlobal, wasmenc.TypeI32, 0x01) // mutable i32
	}

	if m.NeedTable {
		sec = wasmenc.AppendName(sec, rtabi.ImportModule)
		sec = wasmenc.AppendName(sec, rtabi.ImportTable)
		sec = append(sec, wasmenc.ExternTable, wasmenc.TypeFuncRef, 0x00, 0x00) // funcref, min 0, no max
	}

	for i, rt := range funcImports {
		sec = wasmenc.AppendName(sec, rtabi.ImportModule)
		sec = wasmenc.AppendName(sec, rt.Name())
		sec = append(sec, wasmenc.ExternFunc)
		sec = wasmenc.AppendULEB(sec, uint64(importTypes[i]))
	}

	return sec
}

func (m *Module) encodeExports(nFuncImports, extraBase uint32) []byte {
	sec := wasmenc.AppendULEB(nil, uint64(len(m.Funcs)+len(m.ExtraExports)))

	for i, f := range m.Funcs {
		sec = wasmenc.AppendName(sec, f.Name)
		sec = append(sec, wasmenc.ExternFunc)
		sec = wasmenc.AppendULEB(sec, uint64(nFuncImports+uint32(i)))
	}

	for _, e := range m.ExtraExports {
		sec = wasmenc.AppendName(sec, e.Name)
		sec = append(sec, wasmenc.ExternFunc)
		sec = wasmenc.AppendULEB(sec, uint64(extraBase+e.Extra))
	}

	return sec
}

func encodeCodeList(funcs []Func, rtIndex, helperIndex []uint32, funcBase, extraBase uint32) []byte {
	// Reserve room for call indices (usually one byte), local runs
	// and body lengths so large code sections rarely have to move.
	size := 5
	for _, f := range funcs {
		size += f.Body.Len() + 2*len(f.Body.fixups) + 2*len(f.Locals) + 10
	}

	sec := wasmenc.AppendULEB(make([]byte, 0, size), uint64(len(funcs)))

	for _, f := range funcs {
		sec = wasmenc.AppendFuncBody(
			sec,
			wasmenc.CompressLocals(f.Locals),
			f.Body.resolve(rtIndex, helperIndex, funcBase, extraBase),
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
		return wasmenc.TypeI32
	case rtabi.I64:
		return wasmenc.TypeI64
	case rtabi.F32:
		return wasmenc.TypeF32
	default:
		return wasmenc.TypeF64
	}
}
