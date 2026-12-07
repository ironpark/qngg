package qjsbc

import (
	"encoding/binary"
	"math"
)

// operandClass says which table an index operand refers to.
type operandClass uint8

const (
	opdNone   operandClass = iota
	opdLoc                 // < Func.VarCount
	opdArg                 // < Func.ArgCount
	opdVarRef              // < len(Func.ClosureVars)
	opdConst               // < len(Func.CPool)
)

// normEntry describes how one wire opcode is normalized.
type normEntry struct {
	canon    Op           // canonical opcode emitted
	imm      int32        // implicit operand A of operand-less short forms
	aClass   operandClass // index table A refers to
	bClass   operandClass // index table B refers to
	needFunc bool         // the constant A must be a ConstFunc
}

var norm = newNormTable()

func newNormTable() *[OpCount]normEntry {
	var norm [OpCount]normEntry

	for op := range OpCount {
		norm[op] = normEntry{canon: op, aClass: fmtClass(opTable[op].fmt)}
	}

	// Operand-less short forms: A is implied by the opcode.
	shortRange := func(first, last, canon Op, imm int32) {
		for op := first; op <= last; op++ {
			norm[op].canon = canon
			norm[op].imm = imm + int32(op-first)
		}
	}
	shortRange(OpPushMinus1, OpPush7, OpPushI32, -1)
	shortRange(OpGetLoc0, OpGetLoc3, OpGetLoc, 0)
	shortRange(OpPutLoc0, OpPutLoc3, OpPutLoc, 0)
	shortRange(OpSetLoc0, OpSetLoc3, OpSetLoc, 0)
	shortRange(OpGetArg0, OpGetArg3, OpGetArg, 0)
	shortRange(OpPutArg0, OpPutArg3, OpPutArg, 0)
	shortRange(OpSetArg0, OpSetArg3, OpSetArg, 0)
	shortRange(OpGetVarRef0, OpGetVarRef3, OpGetVarRef, 0)
	shortRange(OpPutVarRef0, OpPutVarRef3, OpPutVarRef, 0)
	shortRange(OpSetVarRef0, OpSetVarRef3, OpSetVarRef, 0)
	shortRange(OpCall0, OpCall3, OpCall, 0)

	// Short forms with a narrower explicit operand.
	for short, canon := range map[Op]Op{
		OpPushI8:     OpPushI32,
		OpPushI16:    OpPushI32,
		OpPushConst8: OpPushConst,
		OpFclosure8:  OpFclosure,
		OpGetLoc8:    OpGetLoc,
		OpPutLoc8:    OpPutLoc,
		OpSetLoc8:    OpSetLoc,
		OpIfFalse8:   OpIfFalse,
		OpIfTrue8:    OpIfTrue,
		OpGoto8:      OpGoto,
		OpGoto16:     OpGoto,
	} {
		norm[short].canon = canon
	}

	norm[OpFclosure].needFunc = true
	norm[OpFclosure8].needFunc = true

	// The u16 of make_*_ref is a variable index.
	norm[OpMakeLocRef].bClass = opdLoc
	norm[OpMakeArgRef].bClass = opdArg
	norm[OpMakeVarRefRef].bClass = opdVarRef

	return &norm
}

func fmtClass(f opFmt) operandClass {
	switch f {
	case fmtLoc, fmtLoc8, fmtNoneLoc:
		return opdLoc
	case fmtArg, fmtNoneArg:
		return opdArg
	case fmtVarRef, fmtNoneVarRef:
		return opdVarRef
	case fmtConst, fmtConst8:
		return opdConst
	default:
		return opdNone
	}
}

// instDecoder decodes the bytecode of one function.
type instDecoder struct {
	r       *reader
	f       *Func
	code    []byte
	base    int     // input offset of code[0], for error offsets
	pcIndex []int32 // Insts index of the instruction starting at each PC, -1 inside one
}

// decodeInsts validates and normalizes the bytecode of f (see Inst).
func (r *reader) decodeInsts(f *Func, code []byte, base int) ([]Inst, error) {
	d := &instDecoder{r: r, f: f, code: code, base: base}

	n, err := d.scan()
	if err != nil {
		return nil, err
	}

	insts := make([]Inst, 0, n)

	for pc := 0; pc < len(code); pc += int(opTable[code[pc]].size) {
		op := Op(code[pc])

		if op == OpGetLoc0Loc1 {
			if f.VarCount < 2 {
				return nil, d.errAt(pc, "get_loc0_loc1 needs 2 locals, function has %d", f.VarCount)
			}

			insts = append(insts,
				Inst{Op: OpGetLoc, PC: pc, A: 0, Target: -1},
				Inst{Op: OpGetLoc, PC: pc, A: 1, Target: -1})

			continue
		}

		in, err := d.decode(pc, op)
		if err != nil {
			return nil, err
		}

		insts = append(insts, in)
	}

	return insts, nil
}

func (d *instDecoder) errAt(pc int, format string, args ...any) *Error {
	return d.r.errAt(d.base+pc, ErrMalformed, format, args...)
}

// scan checks every opcode and instruction length, maps instruction starts
// to their index in Insts, charges the instructions to MaxInstructions and
// returns their count.
func (d *instDecoder) scan() (int, error) {
	code := d.code
	d.pcIndex = make([]int32, len(code))

	for i := range d.pcIndex {
		d.pcIndex[i] = -1
	}

	budget := min(d.r.lim.MaxInstructions-d.r.ninsts, math.MaxInt32)
	n := 0

	for pc := 0; pc < len(code); {
		op := Op(code[pc])
		if op == OpInvalid || op >= OpCount {
			return 0, d.errAt(pc, "invalid opcode %d", op)
		}

		size := int(opTable[op].size)
		if size > len(code)-pc {
			return 0, d.errAt(pc, "truncated %s instruction", opTable[op].name)
		}

		d.pcIndex[pc] = int32(n)

		n++
		if op == OpGetLoc0Loc1 {
			n++
		}

		if n > budget {
			return 0, d.r.errAt(d.base+pc, ErrLimit, "instruction count exceeds the limit of %d", d.r.lim.MaxInstructions)
		}

		pc += size
	}

	d.r.ninsts += n

	return n, nil
}

// rawOperands are the operands of one instruction as encoded.
type rawOperands struct {
	a, b      int32
	atom      uint32
	hasAtom   bool
	target    int // PC; valid if hasTarget
	hasTarget bool
}

func (d *instDecoder) decode(pc int, op Op) (Inst, error) {
	e := &norm[op]
	o := readOperands(opTable[op].fmt, d.code, pc)

	o.a += e.imm // nonzero only for operand-less short forms

	in := Inst{Op: e.canon, PC: pc, A: o.a, B: o.b, Target: -1}

	if o.hasAtom {
		id, err := d.r.atomFromIndex(d.base+pc+1, o.atom)
		if err != nil {
			return in, err
		}

		in.Atom = id
	}

	if err := d.checkIndex(pc, e.aClass, o.a, e.needFunc); err != nil {
		return in, err
	}

	if err := d.checkIndex(pc, e.bClass, o.b, false); err != nil {
		return in, err
	}

	if o.hasTarget {
		if o.target < 0 || o.target >= len(d.code) || d.pcIndex[o.target] < 0 {
			return in, d.errAt(pc, "%s branch target %d is not an instruction start", opTable[op].name, o.target)
		}

		in.Target = int(d.pcIndex[o.target])
	}

	return in, nil
}

// checkIndex range-checks an index operand v of the given class.
func (d *instDecoder) checkIndex(pc int, class operandClass, v int32, needFunc bool) error {
	var limit int

	switch class {
	case opdNone:
		return nil
	case opdLoc:
		limit = d.f.VarCount
	case opdArg:
		limit = d.f.ArgCount
	case opdVarRef:
		limit = len(d.f.ClosureVars)
	case opdConst:
		limit = len(d.f.CPool)
	}

	// Indexes are unsigned on the wire; a u32 constant index >= 2^31 is a
	// negative int32 here and must fail too.
	if uint64(uint32(v)) >= uint64(limit) {
		return d.errAt(pc, "%s index %d out of range (%d)", opTable[d.code[pc]].name, uint32(v), limit)
	}

	if needFunc && d.f.CPool[v].Kind != ConstFunc {
		return d.errAt(pc, "fclosure constant %d is not a function", v)
	}

	return nil
}

// readOperands extracts the operands of the instruction at code[pc]; the
// caller has checked that the whole instruction is in bounds.
func readOperands(f opFmt, code []byte, pc int) rawOperands {
	var o rawOperands

	p := pc + 1
	u16 := func(i int) int32 { return int32(binary.LittleEndian.Uint16(code[i:])) }
	u32 := func(i int) uint32 { return binary.LittleEndian.Uint32(code[i:]) }
	label := func(at int, off int32) {
		o.target, o.hasTarget = at+int(off), true
	}

	switch f {
	case fmtNone, fmtNoneInt, fmtNoneLoc, fmtNoneArg, fmtNoneVarRef, fmtNpopx:
	case fmtU8, fmtLoc8, fmtConst8:
		o.a = int32(code[p])
	case fmtI8:
		o.a = int32(int8(code[p]))
	case fmtU16, fmtNpop, fmtLoc, fmtArg, fmtVarRef:
		o.a = u16(p)
	case fmtI16:
		o.a = int32(int16(binary.LittleEndian.Uint16(code[p:])))
	case fmtNpopU16:
		o.a, o.b = u16(p), u16(p+2)
	case fmtU32, fmtConst, fmtI32:
		o.a = int32(u32(p))
	case fmtU32x2:
		o.a, o.b = int32(u32(p)), int32(u32(p+4))
	case fmtLabel8:
		label(p, int32(int8(code[p])))
	case fmtLabel16:
		label(p, int32(int16(binary.LittleEndian.Uint16(code[p:]))))
	case fmtLabel:
		label(p, int32(u32(p)))
	case fmtLabelU16:
		label(p, int32(u32(p)))
		o.b = u16(p + 4)
	case fmtAtom, fmtAtomU8, fmtAtomU16, fmtAtomLabelU8, fmtAtomLabelU16:
		o.atom, o.hasAtom = u32(p), true
		readAtomOperands(f, code, p+4, &o)
	}

	return o
}

// readAtomOperands extracts what follows the atom of an atom_* format; p
// is the offset just past the atom.
func readAtomOperands(f opFmt, code []byte, p int, o *rawOperands) {
	switch f {
	case fmtAtomU8:
		o.b = int32(code[p])
	case fmtAtomU16:
		o.b = int32(binary.LittleEndian.Uint16(code[p:]))
	case fmtAtomLabelU8:
		o.target, o.hasTarget = p+int(int32(binary.LittleEndian.Uint32(code[p:]))), true
		o.b = int32(code[p+4])
	case fmtAtomLabelU16:
		o.target, o.hasTarget = p+int(int32(binary.LittleEndian.Uint32(code[p:]))), true
		o.b = int32(binary.LittleEndian.Uint16(code[p+4:]))
	default:
	}
}
