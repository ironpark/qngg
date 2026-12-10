package webassembly

import (
	"errors"
	"slices"
)

type customSection struct {
	name string
	data []byte
}

type funcSigMeta struct {
	params      []valKind
	results     []valKind
	hasV128     bool
	pureNumeric bool
}

type importMeta struct {
	module   string
	name     string
	kind     string // "function" | "table" | "memory" | "global"
	sig      funcSigMeta
	valKind  valKind
	mutable  bool
	elemKind valKind
}

type exportMeta struct {
	name      string
	kind      string // "function" | "table" | "memory" | "global"
	index     uint32
	sig       funcSigMeta
	valKind   valKind
	mutable   bool
	elemKind  valKind
	hasFuncIx bool
}

type moduleMeta struct {
	customSections []customSection
	imports        []importMeta
	exports        []exportMeta
	exportsByName  map[string]exportMeta
}

// scanModuleMeta parses already-validated Wasm binary bytes in pure Go to
// extract custom sections AND full import/export type metadata (including v128
// detection) without ever calling libwasmtime's wasm_valtype_kind (which aborts
// the process with SIGABRT on v128 types).
func scanModuleMeta(wasmBytes []byte) moduleMeta {
	meta := moduleMeta{
		exportsByName: make(map[string]exportMeta),
	}

	if len(wasmBytes) < 8 {
		return meta
	}

	var (
		types       []funcSigMeta
		funcTypes   []uint32 // type index for every func (imports first, then defined)
		tableElems  []valKind
		globalTypes []globalTypeMeta
	)

	pos := 8 // skip \0asm + version
	for pos < len(wasmBytes) {
		secID := wasmBytes[pos]
		pos++

		secLen, next, err := readVarU32(wasmBytes, pos)
		if err != nil || int(secLen) > len(wasmBytes)-next {
			break
		}

		secEnd := next + int(secLen)
		payload := wasmBytes[next:secEnd]

		switch secID {
		case 0: // custom section
			if len(meta.customSections) < maxCustomSecs {
				if name, dataStart, err := readWasmName(payload, 0); err == nil {
					meta.customSections = append(meta.customSections, customSection{
						name: name,
						data: slices.Clone(payload[dataStart:]),
					})
				}
			}
		case 1: // type section
			types = parseTypeSection(payload)
		case 2: // import section
			parseImportSection(payload, types, &meta.imports, &funcTypes, &tableElems, &globalTypes)
		case 3: // function section
			parseFunctionSection(payload, &funcTypes)
		case 4: // table section
			parseTableSection(payload, &tableElems)
		case 6: // global section
			parseGlobalSection(payload, &globalTypes)
		case 7: // export section
			parseExportSection(payload, types, funcTypes, tableElems, globalTypes, &meta)
		}

		pos = secEnd
	}

	return meta
}

type globalTypeMeta struct {
	valKind valKind
	mutable bool
}

func decodeWasmValType(b byte) valKind {
	switch b {
	case 0x7f:
		return vkI32
	case 0x7e:
		return vkI64
	case 0x7d:
		return vkF32
	case 0x7c:
		return vkF64
	case 0x7b:
		return vkUnsupported // v128
	case 0x70:
		return vkFuncRef
	case 0x6f:
		return vkExternRef
	default:
		return vkUnsupported
	}
}

func readValTypeSlice(b []byte, pos int) ([]valKind, int, error) {
	n, pos, err := readVarU32(b, pos)
	if err != nil || int(n) > len(b)-pos {
		return nil, pos, errors.New("truncated valtype vec")
	}

	out := make([]valKind, n)
	for i := range n {
		out[i] = decodeWasmValType(b[pos])
		pos++
	}

	return out, pos, nil
}

func makeFuncSigMeta(params, results []valKind) funcSigMeta {
	sig := funcSigMeta{
		params:      params,
		results:     results,
		pureNumeric: true,
	}

	for _, k := range params {
		if k == vkUnsupported {
			sig.hasV128 = true
			sig.pureNumeric = false
		} else if !k.isNumeric() {
			sig.pureNumeric = false
		}
	}

	for _, k := range results {
		if k == vkUnsupported {
			sig.hasV128 = true
			sig.pureNumeric = false
		} else if !k.isNumeric() {
			sig.pureNumeric = false
		}
	}

	return sig
}

func parseTypeSection(b []byte) []funcSigMeta {
	count, pos, err := readVarU32(b, 0)
	if err != nil {
		return nil
	}

	out := make([]funcSigMeta, 0, min(count, 4096))

	for range count {
		if pos >= len(b) || b[pos] != 0x60 {
			return out
		}

		pos++

		params, next, err := readValTypeSlice(b, pos)
		if err != nil {
			return out
		}

		results, next2, err := readValTypeSlice(b, next)
		if err != nil {
			return out
		}

		out = append(out, makeFuncSigMeta(params, results))
		pos = next2
	}

	return out
}

func skipLimits(b []byte, pos int) (int, error) {
	if pos >= len(b) {
		return pos, errors.New("truncated limits")
	}

	flags := b[pos]
	pos++

	_, pos, err := readVarU64(b, pos)
	if err != nil {
		return pos, err
	}

	if flags&0x01 != 0 { // has max
		_, pos, err = readVarU64(b, pos)
		if err != nil {
			return pos, err
		}
	}

	return pos, nil
}

func parseImportSection(
	b []byte,
	types []funcSigMeta,
	outImports *[]importMeta,
	funcTypes *[]uint32,
	tableElems *[]valKind,
	globalTypes *[]globalTypeMeta,
) {
	count, pos, err := readVarU32(b, 0)
	if err != nil {
		return
	}

	for range count {
		modName, next, err := readWasmName(b, pos)
		if err != nil {
			return
		}

		fieldName, next, err := readWasmName(b, next)
		if err != nil || next >= len(b) {
			return
		}

		kindByte := b[next]
		next++

		switch kindByte {
		case 0x00: // func import
			typeIdx, n2, err := readVarU32(b, next)
			if err != nil {
				return
			}

			var sig funcSigMeta
			if int(typeIdx) < len(types) {
				sig = types[typeIdx]
			}

			*funcTypes = append(*funcTypes, typeIdx)
			*outImports = append(*outImports, importMeta{
				module: modName,
				name:   fieldName,
				kind:   kindFunction,
				sig:    sig,
			})
			pos = n2

		case 0x01: // table import
			if next >= len(b) {
				return
			}

			elemKind := decodeWasmValType(b[next])
			next++

			n2, err := skipLimits(b, next)
			if err != nil {
				return
			}

			*tableElems = append(*tableElems, elemKind)
			*outImports = append(*outImports, importMeta{
				module:   modName,
				name:     fieldName,
				kind:     kindTable,
				elemKind: elemKind,
			})
			pos = n2

		case 0x02: // memory import
			n2, err := skipLimits(b, next)
			if err != nil {
				return
			}

			*outImports = append(*outImports, importMeta{
				module: modName,
				name:   fieldName,
				kind:   kindMemory,
			})
			pos = n2

		case 0x03: // global import
			if next+2 > len(b) {
				return
			}

			vk := decodeWasmValType(b[next])
			mut := b[next+1] != 0
			*globalTypes = append(*globalTypes, globalTypeMeta{valKind: vk, mutable: mut})
			*outImports = append(*outImports, importMeta{
				module:  modName,
				name:    fieldName,
				kind:    kindGlobal,
				valKind: vk,
				mutable: mut,
			})
			pos = next + 2

		default:
			return
		}
	}
}

func parseFunctionSection(b []byte, funcTypes *[]uint32) {
	count, pos, err := readVarU32(b, 0)
	if err != nil {
		return
	}

	for range count {
		typeIdx, next, err := readVarU32(b, pos)
		if err != nil {
			return
		}

		*funcTypes = append(*funcTypes, typeIdx)
		pos = next
	}
}

func parseTableSection(b []byte, tableElems *[]valKind) {
	count, pos, err := readVarU32(b, 0)
	if err != nil {
		return
	}

	for range count {
		if pos >= len(b) {
			return
		}

		// Skip optional Wasm GC / typed-function-references table init prefix (0x40 0x00).
		if b[pos] == 0x40 {
			return
		}

		elemKind := decodeWasmValType(b[pos])
		pos++

		next, err := skipLimits(b, pos)
		if err != nil {
			return
		}

		*tableElems = append(*tableElems, elemKind)
		pos = next
	}
}

func parseGlobalSection(b []byte, globalTypes *[]globalTypeMeta) {
	count, pos, err := readVarU32(b, 0)
	if err != nil {
		return
	}

	for range count {
		if pos+2 > len(b) {
			return
		}

		vk := decodeWasmValType(b[pos])
		mut := b[pos+1] != 0
		pos += 2

		next, err := skipConstExpr(b, pos)
		if err != nil {
			return
		}

		*globalTypes = append(*globalTypes, globalTypeMeta{valKind: vk, mutable: mut})
		pos = next
	}
}

// skipConstExpr skips a Wasm constant expression ending at opcode 0x0b (end).
func skipConstExpr(b []byte, pos int) (int, error) {
	for pos < len(b) {
		op := b[pos]
		pos++

		switch op {
		case 0x0b: // end
			return pos, nil
		case 0x23, 0x41, 0xd0, 0xd2: // global.get, i32.const, ref.null, ref.func
			var err error

			_, pos, err = readVarU32(b, pos)
			if err != nil {
				return pos, err
			}
		case 0x42: // i64.const (signed LEB128 up to 10 bytes)
			var err error

			_, pos, err = readVarU64(b, pos)
			if err != nil {
				return pos, err
			}
		case 0x43: // f32.const
			pos += 4
		case 0x44: // f64.const
			pos += 8
		case 0x6a, 0x6b, 0x6c, 0x7c, 0x7d, 0x7e: // extended const i32/i64 add/sub/mul
		case 0xfd: // SIMD prefix: v128.const (sub-opcode 0x0c + 16 immediate bytes)
			sub, next, err := readVarU32(b, pos)
			if err != nil {
				return pos, err
			}

			pos = next
			if sub == 12 {
				pos += 16
			}
		default:
			return pos, errors.New("unsupported const expr opcode")
		}
	}

	return pos, errors.New("unterminated const expr")
}

func parseExportSection(
	b []byte,
	types []funcSigMeta,
	funcTypes []uint32,
	tableElems []valKind,
	globalTypes []globalTypeMeta,
	meta *moduleMeta,
) {
	count, pos, err := readVarU32(b, 0)
	if err != nil {
		return
	}

	for range count {
		name, next, err := readWasmName(b, pos)
		if err != nil || next >= len(b) {
			return
		}

		kindByte := b[next]
		next++

		idx, next2, err := readVarU32(b, next)
		if err != nil {
			return
		}

		em := exportMeta{name: name, index: idx}

		switch kindByte {
		case 0x00:
			em.kind = kindFunction
			em.hasFuncIx = true

			if int(idx) < len(funcTypes) {
				if tIdx := funcTypes[idx]; int(tIdx) < len(types) {
					em.sig = types[tIdx]
				}
			}
		case 0x01:
			em.kind = kindTable
			if int(idx) < len(tableElems) {
				em.elemKind = tableElems[idx]
			}
		case 0x02:
			em.kind = kindMemory
		case 0x03:
			em.kind = kindGlobal
			if int(idx) < len(globalTypes) {
				em.valKind = globalTypes[idx].valKind
				em.mutable = globalTypes[idx].mutable
			}
		}

		meta.exports = append(meta.exports, em)
		meta.exportsByName[name] = em
		pos = next2
	}
}

func readWasmName(b []byte, pos int) (string, int, error) {
	n, next, err := readVarU32(b, pos)
	if err != nil || int(n) > len(b)-next {
		return "", 0, errors.New("truncated wasm name")
	}

	return string(b[next : next+int(n)]), next + int(n), nil
}

func readVarU32(b []byte, pos int) (uint32, int, error) {
	var (
		res   uint32
		shift uint
	)

	for range 5 {
		if pos >= len(b) {
			return 0, 0, errors.New("truncated leb128")
		}

		c := b[pos]
		pos++
		res |= uint32(c&0x7f) << shift

		if c&0x80 == 0 {
			return res, pos, nil
		}

		shift += 7
	}

	return 0, 0, errors.New("leb128 overflow")
}

func readVarU64(b []byte, pos int) (uint64, int, error) {
	var (
		res   uint64
		shift uint
	)

	for range 10 {
		if pos >= len(b) {
			return 0, 0, errors.New("truncated leb128")
		}

		c := b[pos]
		pos++
		res |= uint64(c&0x7f) << shift

		if c&0x80 == 0 {
			return res, pos, nil
		}

		shift += 7
	}

	return 0, 0, errors.New("leb128 overflow")
}
