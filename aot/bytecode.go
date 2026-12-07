package aot

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strconv"
	"unicode/utf16"
)

// QuickJS-NG bytecode object tags (BC_TAG_*).
const (
	bcTagNull             = 1
	bcTagUndefined        = 2
	bcTagBoolFalse        = 3
	bcTagBoolTrue         = 4
	bcTagInt32            = 5
	bcTagFloat64          = 6
	bcTagString           = 7
	bcTagObject           = 8
	bcTagArray            = 9
	bcTagBigInt           = 10
	bcTagTemplateObject   = 11
	bcTagFunctionBytecode = 12
	bcTagModule           = 13
	bcTagRegExp           = 17
)

// BytecodeFile holds a parsed QuickJS-NG bytecode image produced by Runtime.Compile.
type BytecodeFile struct {
	Atoms    []string
	IsModule bool
	Root     *FuncBytecode
}

// VarDef describes a local or argument variable definition in QuickJS-NG bytecode.
type VarDef struct {
	Name    string
	IsConst bool
}

// ClosureVar describes a variable captured from an enclosing scope.
type ClosureVar struct {
	Name    string
	VarIdx  int
	IsConst bool
}

// FuncBytecode represents a parsed QuickJS-NG function bytecode object.
type FuncBytecode struct {
	Name            string
	Strict          bool
	ArgCount        int
	VarCount        int
	DefinedArgCount int
	StackSize       int
	VarRefCount     int
	ClosureVarCount int
	VarDefs         []VarDef
	ClosureVars     []ClosureVar
	CPool           []any // int32, float64, string, bool, nil, *FuncBytecode, or unsupportedConst
	Code            []byte
	Insts           []Inst
}

type unsupportedConst struct{ tag byte }

type moduleObj struct {
	root *FuncBytecode
}

// Inst is a single decoded QuickJS-NG bytecode instruction.
type Inst struct {
	PC    int    // byte offset in FuncBytecode.Code
	Size  int    // byte length of this instruction
	Op    opcode // opcode enum
	Imm   int64  // numeric/index immediate (or jump target PC for label formats)
	Atom  string // resolved atom name for atom formats
	Extra uint32 // second immediate (e.g., u8/u16 in atom_u8, npop_u16)
}

type bcReader struct {
	buf   []byte
	pos   int
	atoms []string
}

// ParseBytecode parses a QuickJS-NG BC_VERSION 29 bytecode blob from Runtime.Compile
// (supporting both scripts and ES modules compiled with qngg.AsModule).
func ParseBytecode(data []byte) (*BytecodeFile, error) {
	if len(data) < 6 {
		return nil, errors.New("bytecode too short")
	}

	if data[0] != bcVersion {
		return nil, fmt.Errorf("unsupported QuickJS bytecode version %d (want %d)", data[0], bcVersion)
	}

	r := &bcReader{buf: data, pos: 5} // skip version(1) + checksum(4)

	if err := r.readAtomTable(); err != nil {
		return nil, err
	}

	rootObj, err := r.readObject()
	if err != nil {
		return nil, fmt.Errorf("read root object: %w", err)
	}

	switch root := rootObj.(type) {
	case *FuncBytecode:
		return &BytecodeFile{Atoms: r.atoms, Root: root}, nil
	case *moduleObj:
		return &BytecodeFile{Atoms: r.atoms, IsModule: true, Root: root.root}, nil
	default:
		return nil, fmt.Errorf("root bytecode object is %T, expected function or module", rootObj)
	}
}

func (r *bcReader) readAtomTable() error {
	atomCount, err := r.uleb128()
	if err != nil {
		return fmt.Errorf("read atom count: %w", err)
	}

	r.atoms = make([]string, atomCount)

	for i := range atomCount {
		b, err := r.u8()
		if err != nil {
			return fmt.Errorf("read atom %d header: %w", i, err)
		}

		if b&0x80 != 0 {
			idx, err := r.readConstAtomIdx(b)
			if err != nil {
				return fmt.Errorf("read const atom %d: %w", i, err)
			}

			r.atoms[i] = r.resolveAtomIdx(idx)

			continue
		}

		s, err := r.readString()
		if err != nil {
			return fmt.Errorf("read atom %d string: %w", i, err)
		}

		r.atoms[i] = s
	}

	return nil
}

func (r *bcReader) readConstAtomIdx(first byte) (uint32, error) {
	if first&0x40 == 0 {
		return uint32(first & 0x3f), nil
	}

	hi, err := r.uleb128()
	if err != nil {
		return 0, err
	}

	return uint32(first&0x3f) | (hi << 6), nil
}

func (r *bcReader) resolveAtomIdx(idx uint32) string {
	if idx&(1<<31) != 0 {
		return strconv.FormatUint(uint64(idx&^(uint32(1)<<31)), 10)
	}

	if idx < jsAtomEnd {
		return builtinAtoms[idx]
	}

	local := int(idx - jsAtomEnd)
	if local >= 0 && local < len(r.atoms) {
		return r.atoms[local]
	}

	return fmt.Sprintf("<atom:%d>", idx)
}

func (r *bcReader) u8() (byte, error) {
	if r.pos >= len(r.buf) {
		return 0, errors.New("unexpected EOF")
	}

	b := r.buf[r.pos]
	r.pos++

	return b, nil
}

func (r *bcReader) u16() (uint16, error) {
	if r.pos+2 > len(r.buf) {
		return 0, errors.New("unexpected EOF")
	}

	v := binary.LittleEndian.Uint16(r.buf[r.pos:])
	r.pos += 2

	return v, nil
}

func (r *bcReader) u64() (uint64, error) {
	if r.pos+8 > len(r.buf) {
		return 0, errors.New("unexpected EOF")
	}

	v := binary.LittleEndian.Uint64(r.buf[r.pos:])
	r.pos += 8

	return v, nil
}

func (r *bcReader) slice(n int) ([]byte, error) {
	if n < 0 || r.pos+n > len(r.buf) {
		return nil, errors.New("unexpected EOF")
	}

	out := r.buf[r.pos : r.pos+n]
	r.pos += n

	return out, nil
}

func (r *bcReader) uleb128() (uint32, error) {
	var (
		res   uint32
		shift uint
	)

	for {
		b, err := r.u8()
		if err != nil {
			return 0, err
		}

		res |= uint32(b&0x7f) << shift
		if b&0x80 == 0 {
			return res, nil
		}

		shift += 7
		if shift >= 35 {
			return 0, errors.New("uleb128 overflow")
		}
	}
}

func (r *bcReader) sleb128() (int32, error) {
	var (
		res   uint32
		shift uint
		b     byte
		err   error
	)

	for {
		b, err = r.u8()
		if err != nil {
			return 0, err
		}

		res |= uint32(b&0x7f) << shift
		shift += 7

		if b&0x80 == 0 {
			break
		}

		if shift >= 35 {
			return 0, errors.New("sleb128 overflow")
		}
	}

	if shift < 32 && b&0x40 != 0 {
		res |= ^uint32(0) << shift
	}

	return int32(res), nil
}

func (r *bcReader) readAtom() (string, error) {
	v, err := r.uleb128()
	if err != nil {
		return "", err
	}

	if v&1 != 0 {
		return strconv.FormatUint(uint64(v>>1), 10), nil
	}

	return r.resolveAtomIdx(v >> 1), nil
}

func (r *bcReader) readString() (string, error) {
	v, err := r.uleb128()
	if err != nil {
		return "", err
	}

	isWide := (v & 1) != 0
	charLen := int(v >> 1)

	if !isWide {
		raw, err := r.slice(charLen)
		if err != nil {
			return "", err
		}

		return string(raw), nil
	}

	raw, err := r.slice(charLen * 2)
	if err != nil {
		return "", err
	}

	u16s := make([]uint16, charLen)
	for i := range charLen {
		u16s[i] = binary.LittleEndian.Uint16(raw[2*i:])
	}

	return string(utf16.Decode(u16s)), nil
}

func (r *bcReader) readObject() (any, error) {
	tag, err := r.u8()
	if err != nil {
		return nil, err
	}

	switch tag {
	case bcTagNull, bcTagUndefined:
		return nil, nil
	case bcTagBoolFalse:
		return false, nil
	case bcTagBoolTrue:
		return true, nil
	case bcTagInt32:
		return r.sleb128()
	case bcTagFloat64:
		bits, err := r.u64()
		if err != nil {
			return nil, err
		}

		return math.Float64frombits(bits), nil
	case bcTagString:
		return r.readString()
	case bcTagFunctionBytecode:
		return r.readFunction()
	case bcTagModule:
		return r.readModule()
	default:
		return r.skipUnsupportedObject(tag)
	}
}

func (r *bcReader) skipUnsupportedObject(tag byte) (any, error) {
	switch tag {
	case bcTagBigInt:
		n, err := r.uleb128()
		if err != nil {
			return nil, err
		}

		if _, err := r.slice(int(n)); err != nil {
			return nil, err
		}

		return unsupportedConst{tag: tag}, nil
	case bcTagArray, bcTagTemplateObject:
		return r.skipArray(tag)
	case bcTagObject:
		return r.skipObjectLit(tag)
	case bcTagRegExp:
		if _, err := r.readString(); err != nil {
			return nil, err
		}

		if _, err := r.readString(); err != nil {
			return nil, err
		}

		return unsupportedConst{tag: tag}, nil
	default:
		return nil, fmt.Errorf("unsupported bytecode object tag %d", tag)
	}
}

func (r *bcReader) skipArray(tag byte) (any, error) {
	n, err := r.uleb128()
	if err != nil {
		return nil, err
	}

	for range n {
		if _, err := r.readObject(); err != nil {
			return nil, err
		}
	}

	return unsupportedConst{tag: tag}, nil
}

func (r *bcReader) skipObjectLit(tag byte) (any, error) {
	n, err := r.uleb128()
	if err != nil {
		return nil, err
	}

	for range n {
		if _, err := r.readAtom(); err != nil {
			return nil, err
		}

		if _, err := r.readObject(); err != nil {
			return nil, err
		}
	}

	return unsupportedConst{tag: tag}, nil
}

func (r *bcReader) readModule() (*moduleObj, error) {
	if _, err := r.readAtom(); err != nil { // module_name
		return nil, err
	}

	reqCount, err := r.uleb128()
	if err != nil {
		return nil, err
	}

	for range reqCount {
		if _, err := r.readAtom(); err != nil {
			return nil, err
		}
	}

	if err := r.skipModuleExportsAndImports(); err != nil {
		return nil, err
	}

	if _, err := r.u8(); err != nil { // has_tla
		return nil, err
	}

	obj, err := r.readObject()
	if err != nil {
		return nil, err
	}

	fn, ok := obj.(*FuncBytecode)
	if !ok {
		return nil, fmt.Errorf("module func_obj is %T, expected function bytecode", obj)
	}

	return &moduleObj{root: fn}, nil
}

func (r *bcReader) skipModuleExportsAndImports() error {
	if err := r.skipModuleExports(); err != nil {
		return err
	}

	return r.skipModuleImports()
}

func (r *bcReader) skipModuleExports() error {
	exportCount, err := r.uleb128()
	if err != nil {
		return err
	}

	for range exportCount {
		expType, err := r.u8()
		if err != nil {
			return err
		}

		if expType == 0 { // JS_EXPORT_TYPE_LOCAL
			if _, err := r.uleb128(); err != nil {
				return err
			}
		} else {
			if _, err := r.uleb128(); err != nil {
				return err
			}

			if _, err := r.readAtom(); err != nil {
				return err
			}
		}

		if _, err := r.readAtom(); err != nil { // export_name
			return err
		}
	}

	starCount, err := r.uleb128()
	if err != nil {
		return err
	}

	for range starCount {
		if _, err := r.uleb128(); err != nil {
			return err
		}
	}

	return nil
}

func (r *bcReader) skipModuleImports() error {
	importCount, err := r.uleb128()
	if err != nil {
		return err
	}

	for range importCount {
		if _, err := r.uleb128(); err != nil { // var_idx
			return err
		}

		if _, err := r.readAtom(); err != nil { // import_name
			return err
		}

		if _, err := r.uleb128(); err != nil { // req_module_idx
			return err
		}
	}

	return nil
}

func (r *bcReader) readFunction() (*FuncBytecode, error) {
	flags, err := r.u16()
	if err != nil {
		return nil, err
	}

	hasDebug := (flags>>11)&1 != 0

	strict, err := r.u8()
	if err != nil {
		return nil, err
	}

	name, err := r.readAtom()
	if err != nil {
		return nil, err
	}

	var nums [8]uint32
	for i := range nums {
		nums[i], err = r.uleb128()
		if err != nil {
			return nil, err
		}
	}

	fn := &FuncBytecode{
		Name:            name,
		Strict:          strict != 0,
		ArgCount:        int(nums[0]),
		VarCount:        int(nums[1]),
		DefinedArgCount: int(nums[2]),
		StackSize:       int(nums[3]),
		VarRefCount:     int(nums[4]),
		ClosureVarCount: int(nums[5]),
		CPool:           make([]any, nums[6]),
	}

	if err := r.readFunctionVars(fn); err != nil {
		return nil, err
	}

	for i := range fn.CPool {
		val, err := r.readObject()
		if err != nil {
			return nil, fmt.Errorf("cpool[%d] of %q: %w", i, fn.Name, err)
		}

		fn.CPool[i] = val
	}

	code, err := r.slice(int(nums[7]))
	if err != nil {
		return nil, err
	}

	fn.Code = append([]byte(nil), code...)

	if hasDebug {
		if err := r.skipFunctionDebug(); err != nil {
			return nil, err
		}
	}

	insts, err := r.decodeInsts(fn.Code)
	if err != nil {
		return nil, fmt.Errorf("decode instructions of %q: %w", fn.Name, err)
	}

	fn.Insts = insts

	return fn, nil
}

func (r *bcReader) readFunctionVars(fn *FuncBytecode) error {
	vardefCount, err := r.uleb128()
	if err != nil {
		return err
	}

	if vardefCount > 0 {
		fn.VarDefs = make([]VarDef, vardefCount)
	}

	for i := range vardefCount {
		name, err := r.readAtom()
		if err != nil {
			return err
		}

		if _, err := r.uleb128(); err != nil {
			return err
		}

		if _, err := r.uleb128(); err != nil {
			return err
		}

		vflags, err := r.u8()
		if err != nil {
			return err
		}

		if (vflags>>6)&1 != 0 {
			if _, err := r.uleb128(); err != nil {
				return err
			}
		}

		fn.VarDefs[i] = VarDef{
			Name:    name,
			IsConst: (vflags>>4)&1 != 0,
		}
	}

	if fn.ClosureVarCount > 0 {
		fn.ClosureVars = make([]ClosureVar, fn.ClosureVarCount)
	}

	for i := range fn.ClosureVarCount {
		name, err := r.readAtom()
		if err != nil {
			return err
		}

		varIdx, err := r.uleb128()
		if err != nil {
			return err
		}

		cflags, err := r.uleb128()
		if err != nil {
			return err
		}

		fn.ClosureVars[i] = ClosureVar{
			Name:    name,
			VarIdx:  int(varIdx),
			IsConst: (cflags>>3)&1 != 0,
		}
	}

	return nil
}

func (r *bcReader) skipFunctionDebug() error {
	if _, err := r.readAtom(); err != nil { // filename
		return err
	}

	if _, err := r.uleb128(); err != nil { // line_num
		return err
	}

	if _, err := r.uleb128(); err != nil { // col_num
		return err
	}

	pc2lineLen, err := r.uleb128()
	if err != nil {
		return err
	}

	if _, err := r.slice(int(pc2lineLen)); err != nil {
		return err
	}

	sourceLen, err := r.uleb128()
	if err != nil {
		return err
	}

	_, err = r.slice(int(sourceLen))

	return err
}

func (r *bcReader) decodeInsts(code []byte) ([]Inst, error) {
	var insts []Inst

	pos := 0
	for pos < len(code) {
		op := opcode(code[pos])
		if op >= op_COUNT {
			return nil, fmt.Errorf("invalid opcode %d at pc=%d", op, pos)
		}

		info := opTable[op]
		size := int(info.size)

		if pos+size > len(code) {
			return nil, fmt.Errorf("truncated opcode %s at pc=%d", info.name, pos)
		}

		inst := r.decodeOne(code, pos, op, info)
		insts = append(insts, inst)
		pos += size
	}

	return insts, nil
}

func (r *bcReader) decodeOne(code []byte, pos int, op opcode, info opInfo) Inst {
	inst := Inst{PC: pos, Size: int(info.size), Op: op}
	immBase := pos + 1

	switch info.fmt {
	case fmt_none, fmt_none_int, fmt_none_loc, fmt_none_arg, fmt_none_var_ref, fmt_npopx:
	case fmt_u8, fmt_loc8, fmt_const8:
		inst.Imm = int64(code[immBase])
	case fmt_i8:
		inst.Imm = int64(int8(code[immBase]))
	case fmt_label8:
		inst.Imm = int64(immBase) + int64(int8(code[immBase]))
	case fmt_u16, fmt_loc, fmt_arg, fmt_var_ref, fmt_npop:
		inst.Imm = int64(binary.LittleEndian.Uint16(code[immBase:]))
	case fmt_i16:
		inst.Imm = int64(int16(binary.LittleEndian.Uint16(code[immBase:])))
	case fmt_label16:
		inst.Imm = int64(immBase) + int64(int16(binary.LittleEndian.Uint16(code[immBase:])))
	case fmt_npop_u16:
		inst.Imm = int64(binary.LittleEndian.Uint16(code[immBase:]))
		inst.Extra = uint32(binary.LittleEndian.Uint16(code[immBase+2:]))
	case fmt_u32, fmt_const:
		inst.Imm = int64(binary.LittleEndian.Uint32(code[immBase:]))
	case fmt_i32:
		inst.Imm = int64(int32(binary.LittleEndian.Uint32(code[immBase:])))
	case fmt_label:
		inst.Imm = int64(immBase) + int64(int32(binary.LittleEndian.Uint32(code[immBase:])))
	case fmt_atom:
		inst.Atom = r.resolveAtomIdx(binary.LittleEndian.Uint32(code[immBase:]))
	case fmt_atom_u8:
		inst.Atom = r.resolveAtomIdx(binary.LittleEndian.Uint32(code[immBase:]))
		inst.Extra = uint32(code[immBase+4])
	case fmt_atom_u16:
		inst.Atom = r.resolveAtomIdx(binary.LittleEndian.Uint32(code[immBase:]))
		inst.Extra = uint32(binary.LittleEndian.Uint16(code[immBase+4:]))
	case fmt_atom_label_u8:
		inst.Atom = r.resolveAtomIdx(binary.LittleEndian.Uint32(code[immBase:]))
		inst.Imm = int64(immBase+4) + int64(int32(binary.LittleEndian.Uint32(code[immBase+4:])))
		inst.Extra = uint32(code[immBase+8])
	case fmt_atom_label_u16:
		inst.Atom = r.resolveAtomIdx(binary.LittleEndian.Uint32(code[immBase:]))
		inst.Imm = int64(immBase+4) + int64(int32(binary.LittleEndian.Uint32(code[immBase+4:])))
		inst.Extra = uint32(binary.LittleEndian.Uint16(code[immBase+8:]))
	case fmt_label_u16:
		inst.Imm = int64(immBase) + int64(int32(binary.LittleEndian.Uint32(code[immBase:])))
		inst.Extra = uint32(binary.LittleEndian.Uint16(code[immBase+4:]))
	case fmt_u32x2:
		inst.Imm = int64(binary.LittleEndian.Uint32(code[immBase:]))
		inst.Extra = binary.LittleEndian.Uint32(code[immBase+4:])
	}

	return inst
}
