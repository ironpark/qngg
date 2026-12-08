package qjsbc

import (
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// asm assembles a function body for hand-built images, recording the
// normalized instructions it expects Decode to produce. Jump operands are
// patched once every label is placed; expected Targets are filled in then.
type asm struct {
	code    wire
	want    []Inst
	labels  map[string]int // label -> PC
	fixups  []fixup
	targets map[int]string // index in want -> label
}

type fixup struct {
	at, size, base int // operand offset, width (1, 2, 4), PC the offset is relative to
	label          string
}

func newAsm() *asm { return &asm{labels: map[string]int{}, targets: map[int]string{}} }

func (a *asm) label(name string) { a.labels[name] = len(a.code) }

// op emits op with operand bytes and the instructions it should decode to.
func (a *asm) op(op Op, operand []byte, want ...Inst) {
	pc := len(a.code)
	a.code = append(a.code, byte(op))
	a.code = append(a.code, operand...)

	for _, in := range want {
		in.PC = pc
		if in.Target == 0 {
			in.Target = -1
		}

		a.want = append(a.want, in)
	}
}

// jump emits a branch whose offset field (size bytes at operand offset
// fieldOff, relative to pc+1+relOff) points at label.
func (a *asm) jump(op Op, canon Op, size int, label string, extra []byte, want Inst) {
	pc := len(a.code)
	operand := make([]byte, size)
	operand = append(operand, extra...)

	a.fixups = append(a.fixups, fixup{at: pc + 1, size: size, base: pc + 1, label: label})
	want.Op = canon
	a.op(op, operand, want)
	a.targets[len(a.want)-1] = label
}

func (a *asm) finish(tb testing.TB) (wire, []Inst) {
	tb.Helper()

	for _, f := range a.fixups {
		off := a.labels[f.label] - f.base

		switch f.size {
		case 1:
			a.code[f.at] = byte(int8(off))
		case 2:
			binary.LittleEndian.PutUint16(a.code[f.at:], uint16(int16(off)))
		case 4:
			binary.LittleEndian.PutUint32(a.code[f.at:], uint32(int32(off)))
		}
	}

	for i, l := range a.targets {
		a.want[i].Target = -1

		for j, in := range a.want {
			if in.PC == a.labels[l] {
				a.want[i].Target = j

				break
			}
		}
	}

	return a.code, a.want
}

func u16le(v uint16) []byte { return binary.LittleEndian.AppendUint16(nil, v) }

func u32le(v uint32) []byte { return binary.LittleEndian.AppendUint32(nil, v) }

// nestedImage builds a script whose root (9 locals) holds fn as cpool[0];
// fn may capture root locals through ClosureLocal closure variables.
func nestedImage(atoms wire, fn fnSpec) []byte {
	root := fnSpec{vars: 9, stack: 1, cpool: []wire{fn.encode()}, code: wire{byte(OpFclosure8), 0, byte(OpReturn)}}

	return image(atoms, root.encode())
}

// normalizationSpec is a function with 4 arguments, 9 locals, 4 closure
// variables and a cpool of [function, string] for operand-rich code.
func normalizationSpec(code wire) fnSpec {
	closure := make([]closureVarSpec, 4)
	for i := range closure {
		closure[i] = closureVarSpec{varIdx: uint32(i)} // ClosureLocal i of the root
	}

	var str wire
	str.u8(bcTagString).str8([]byte("s"))

	inner := fnSpec{code: wire{byte(OpReturnUndef)}}

	return fnSpec{args: 4, vars: 9, stack: 8, closure: closure, cpool: []wire{inner.encode(), str}, code: code}
}

func TestShortFormNormalization(t *testing.T) {
	a := newAsm()

	a.label("start")
	a.op(OpPushMinus1, nil, Inst{Op: OpPushI32, A: -1})

	for i := range 8 {
		a.op(OpPush0+Op(i), nil, Inst{Op: OpPushI32, A: int32(i)})
	}

	a.op(OpPushI8, []byte{0x80}, Inst{Op: OpPushI32, A: -128})
	a.op(OpPushI16, u16le(0x8000), Inst{Op: OpPushI32, A: -32768})
	a.op(OpPushI32, u32le(0xFFFFFFFB), Inst{Op: OpPushI32, A: -5})
	a.op(OpPushConst8, []byte{1}, Inst{Op: OpPushConst, A: 1})
	a.op(OpFclosure8, []byte{0}, Inst{Op: OpFclosure, A: 0})
	a.op(OpGetLoc8, []byte{8}, Inst{Op: OpGetLoc, A: 8})
	a.op(OpPutLoc8, []byte{7}, Inst{Op: OpPutLoc, A: 7})
	a.op(OpSetLoc8, []byte{6}, Inst{Op: OpSetLoc, A: 6})
	a.op(OpIncLoc, []byte{5}, Inst{Op: OpIncLoc, A: 5})
	a.label("pair")
	a.op(OpGetLoc0Loc1, nil, Inst{Op: OpGetLoc, A: 0}, Inst{Op: OpGetLoc, A: 1})

	for _, g := range []struct{ first, canon Op }{
		{OpGetLoc0, OpGetLoc}, {OpPutLoc0, OpPutLoc}, {OpSetLoc0, OpSetLoc},
		{OpGetArg0, OpGetArg}, {OpPutArg0, OpPutArg}, {OpSetArg0, OpSetArg},
		{OpGetVarRef0, OpGetVarRef}, {OpPutVarRef0, OpPutVarRef}, {OpSetVarRef0, OpSetVarRef},
		{OpCall0, OpCall},
	} {
		for i := range 4 {
			a.op(g.first+Op(i), nil, Inst{Op: g.canon, A: int32(i)})
		}
	}

	a.op(OpMakeLocRef, append(u32le(uint32(predefined.strings["length"])), u16le(8)...),
		Inst{Op: OpMakeLocRef, Atom: predefined.strings["length"], B: 8})
	a.jump(OpIfFalse8, OpIfFalse, 1, "pair", nil, Inst{})
	a.jump(OpIfTrue8, OpIfTrue, 1, "end", nil, Inst{})
	a.jump(OpGoto8, OpGoto, 1, "end", nil, Inst{})
	a.jump(OpGoto16, OpGoto, 2, "start", nil, Inst{})
	a.jump(OpGoto, OpGoto, 4, "end", nil, Inst{})
	a.jump(OpCatch, OpCatch, 4, "pair", nil, Inst{})
	// with_get_var: atom, then a label relative to pc+5, then a u8.
	a.fixups = append(a.fixups, fixup{at: len(a.code) + 5, size: 4, base: len(a.code) + 5, label: "end"})
	a.op(OpWithGetVar, append(append(u32le(uint32(predefined.strings["length"])), 0, 0, 0, 0), 1),
		Inst{Op: OpWithGetVar, Atom: predefined.strings["length"], B: 1})
	a.targets[len(a.want)-1] = "end"
	a.label("end")
	a.op(OpReturnUndef, nil, Inst{Op: OpReturnUndef})

	code, want := a.finish(t)
	f := mustDecode(t, nestedImage(noAtoms, normalizationSpec(code)))
	got := f.Root.CPool[0].Func.Insts

	if len(got) != len(want) {
		t.Fatalf("decoded %d instructions, want %d\n%s", len(got), len(want), dumpFile(f))
	}

	for i := range want {
		if got[i] != want[i] {
			t.Errorf("inst %d (%s): got %+v, want %+v", i, opTable[code[want[i].PC]].name, got[i], want[i])
		}
	}
}

func TestBranchTargetValidation(t *testing.T) {
	// goto (5 bytes) at 0, get_loc0_loc1 at 5, return_undef at 6.
	mk := func(off int32) []byte {
		code := append(wire{byte(OpGoto)}, u32le(uint32(off))...)
		code = append(code, byte(OpGetLoc0Loc1), byte(OpReturnUndef))

		return scriptImage(fnSpec{vars: 2, stack: 2, code: code})
	}

	f := mustDecode(t, mk(4)) // 1+4 = 5: get_loc0_loc1
	if in := f.Root.Insts[0]; in.Target != 1 || f.Root.Insts[2].PC != 5 {
		t.Errorf("goto to get_loc0_loc1: %+v", f.Root.Insts)
	}

	f = mustDecode(t, mk(-1)) // 0: the goto itself
	if in := f.Root.Insts[0]; in.Target != 0 {
		t.Errorf("self loop: %+v", in)
	}

	// Inside the goto, len(code) (1+6 = 7), before PC 0.
	for _, off := range []int32{1, 3, 6, -2, math32Min()} {
		e := wantKind(t, decodeErr(mk(off)), ErrMalformed)
		if !strings.Contains(e.Detail, "branch target") {
			t.Errorf("offset %d: %v", off, e)
		}
	}
}

func math32Min() int32 { return -1 << 31 }

func TestOperandValidation(t *testing.T) {
	bad := map[string]wire{
		"opcode 0":              {0},
		"opcode >= OpCount":     {byte(OpCount)},
		"opcode 255":            {255},
		"truncated push_i32":    {byte(OpPushI32), 1, 2},
		"get_loc range":         append(wire{byte(OpGetLoc)}, u16le(9)...),
		"get_loc8 range":        {byte(OpGetLoc8), 9},
		"inc_loc range":         {byte(OpIncLoc), 9},
		"get_arg range":         append(wire{byte(OpGetArg)}, u16le(4)...),
		"get_var_ref range":     append(wire{byte(OpGetVarRef)}, u16le(4)...),
		"push_const range":      append(wire{byte(OpPushConst)}, u32le(2)...),
		"push_const negative":   append(wire{byte(OpPushConst)}, u32le(0x80000000)...),
		"push_const8 range":     {byte(OpPushConst8), 2},
		"fclosure non-function": append(wire{byte(OpFclosure)}, u32le(1)...),
		"fclosure8 non-func":    {byte(OpFclosure8), 1},
		"make_loc_ref B":        append(append(wire{byte(OpMakeLocRef)}, u32le(1)...), u16le(9)...),
		"make_arg_ref B":        append(append(wire{byte(OpMakeArgRef)}, u32le(1)...), u16le(4)...),
		"make_var_ref_ref B":    append(append(wire{byte(OpMakeVarRefRef)}, u32le(1)...), u16le(4)...),
		"atom outside table":    append(wire{byte(OpGetVar)}, u32le(uint32(FirstLocalAtom))...),
	}

	for name, code := range bad {
		code = append(code, byte(OpReturnUndef))
		e := wantKind(t, decodeErr(nestedImage(noAtoms, normalizationSpec(code))), ErrMalformed)
		t.Logf("%s: %v", name, e)
	}

	wantKind(t, decodeErr(scriptImage(fnSpec{vars: 1, code: wire{byte(OpGetLoc0Loc1)}})), ErrMalformed)

	// The same shapes in range decode.
	ok := wire{byte(OpGetLoc8), 8, byte(OpGetArg3), byte(OpGetVarRef3), byte(OpPushConst8), 1, byte(OpReturnUndef)}
	mustDecode(t, nestedImage(noAtoms, normalizationSpec(ok)))
}

// atomTableImage is an image whose root pushes every atom-table entry.
func atomTableImage(entries []wire) []byte {
	var tbl wire
	tbl.leb(uint32(len(entries)))

	var code wire

	for i, e := range entries {
		tbl = append(tbl, e...)
		code = append(code, byte(OpPushAtomValue))
		code = append(code, u32le(uint32(FirstLocalAtom)+uint32(i))...)
	}

	code = append(code, byte(OpReturnUndef))

	return image(tbl, fnSpec{stack: uint32(len(entries)), code: code}.encode())
}

func constAtom(id AtomID) wire {
	if id < 64 {
		return wire{0x80 | byte(id)}
	}

	var w wire
	w.u8(0xC0 | byte(id&0x3F)).leb(uint32(id >> 6))

	return w
}

func strAtom(typ byte, s string) wire {
	var w wire
	w.u8(typ).str8([]byte(s))

	return w
}

func wideAtom(typ byte, units ...uint16) wire {
	var w wire
	w.u8(typ).str16(units...)

	return w
}

// AtomIDs are canonical: aliases and duplicates of one key share an ID;
// distinct keys (including symbols with equal descriptions) do not.
func TestAtomCanonicalization(t *testing.T) {
	length := predefined.strings["length"]
	null := predefined.strings["null"]

	f := mustDecode(t, atomTableImage([]wire{
		constAtom(null),                               // 0
		constAtom(length),                             // 1
		strAtom(atomTypeString, "foo"),                // 2
		wideAtom(atomTypeString, 'f', 'o', 'o'),       // 3: same key as 2
		strAtom(atomTypeString, "length"),             // 4: predefined
		strAtom(atomTypeSymbol, "foo"),                // 5
		strAtom(atomTypeSymbol, "foo"),                // 6: a different symbol
		strAtom(atomTypeGlobalSymbol, "foo"),          // 7
		wideAtom(atomTypeGlobalSymbol, 'f', 'o', 'o'), // 8: same as 7
		strAtom(atomTypeString, "\xe9t\xe9"),          // 9: Latin-1 "été"
		wideAtom(atomTypeString, 0xE9, 't', 0xE9),     // 10: same as 9
		wideAtom(atomTypeString, 0xD800),              // 11
		wideAtom(atomTypeString, 0xDFFF),              // 12
	}))

	at := func(i int) AtomID { return f.Root.Insts[i].Atom }
	local := func(i int) AtomID { return FirstLocalAtom + AtomID(i) }

	for i, want := range map[int]AtomID{
		0: null, 1: length, 2: local(2), 3: local(2), 4: length, 5: local(5), 6: local(6),
		7: local(7), 8: local(7), 9: local(9), 10: local(9), 11: local(11), 12: local(12),
	} {
		if at(i) != want {
			t.Errorf("entry %d resolved to %d, want %d", i, at(i), want)
		}
	}

	names := map[AtomID]string{null: "null", length: "length", local(2): "foo", local(9): "été"}
	for id, want := range names {
		if got, ok := f.AtomName(id); !ok || got != want {
			t.Errorf("AtomName(%d) = %q, %v; want %q", id, got, ok, want)
		}

		if got, ok := f.LookupAtom(want); !ok || got != id {
			t.Errorf("LookupAtom(%q) = %d, %v; want %d", want, got, ok, id)
		}
	}

	notNames := []AtomID{AtomNull, AtomTagInt | 5, local(5), local(6), local(7), local(11), local(12),
		predefined.privateBrand, predefined.firstSymbol, jsAtomEnd - 1, local(13), 1<<31 - 1}
	for _, id := range notNames {
		if got, ok := f.AtomName(id); ok {
			t.Errorf("AtomName(%d) = %q, true", id, got)
		}
	}

	// "<brand>" is also a predefined string atom, distinct from the private
	// brand symbol, so it is found.
	if id, ok := f.LookupAtom(privateBrandName); !ok || id == predefined.privateBrand {
		t.Errorf("LookupAtom(<brand>) = %d, %v", id, ok)
	}

	for _, s := range []string{"Symbol.iterator", "nope", "Symbol(foo)", replacementChar} {
		if id, ok := f.LookupAtom(s); ok {
			t.Errorf("LookupAtom(%q) = %d, true", s, id)
		}
	}

	for id, want := range map[AtomID]string{
		AtomNull: "<null atom>", AtomTagInt | 5: "5", local(5): "Symbol(foo)", local(7): "Symbol.for(foo)",
		local(11): "\uFFFD", predefined.firstSymbol: "Symbol.toPrimitive", local(13): "<invalid atom 254>",
	} {
		if got := f.AtomString(id); got != want {
			t.Errorf("AtomString(%d) = %q, want %q", id, got, want)
		}
	}
}

func TestAtomTableRejections(t *testing.T) {
	for name, e := range map[string]wire{
		"type 0":        {0, 0},
		"private":       strAtom(atomTypePrivate, "x"),
		"type 5":        strAtom(5, "x"),
		"type 0x7f":     strAtom(0x7F, "x"),
		"const 0":       {0x80},
		"const end":     constAtom(jsAtomEnd),
		"const wraps":   append(wire{0xC1}, 0x80, 0x80, 0x80, 0x80, 0x01), // (2^28<<6)|1 wraps in uint32
		"truncated str": {atomTypeString, 0x08, 'a'},
		"huge str":      {atomTypeString, 0xFF, 0xFF, 0xFF, 0xFF, 0x0F},
	} {
		wantKind(t, decodeErr(atomTableImage([]wire{e})), ErrMalformed)
		_ = name
	}
}

func TestStructuralRejections(t *testing.T) {
	str := func(s string) wire { var w wire; w.u8(bcTagString).str8([]byte(s)); return w }
	nested := fnSpec{code: wire{byte(OpReturnUndef)}}.encode()

	var arrWithFunc wire
	arrWithFunc.u8(bcTagArray).leb(1)
	arrWithFunc = append(arrWithFunc, nested...)

	var template wire
	template.u8(bcTagTemplateObject).leb(1)
	template = append(template, str("a")...) // raw object missing

	var wideRE wire
	wideRE.u8(bcTagRegExp).str8([]byte("a")).str16(1, 2, 3, 4, 5, 6, 7, 8)

	var shortRE wire
	shortRE.u8(bcTagRegExp).str8([]byte("a")).str8([]byte{1, 2, 3})

	var badLenRE wire
	badLenRE.u8(bcTagRegExp).str8([]byte("a")).str8([]byte{0, 0, 0, 0, 1, 0, 0, 0})

	var bigBigInt wire
	bigBigInt.u8(bcTagBigInt).leb(maxBigIntBytes + 1)

	cpoolCases := map[string]wire{
		"function in array": arrWithFunc,
		"module in cpool":   {bcTagModule},
		"tag 0":             {0},
		"date":              {bcTagDate, bcTagFloat64, 0, 0, 0, 0, 0, 0, 0, 0},
		"symbol":            {bcTagSymbol, 0},
		"object reference":  {bcTagObjectReference, 0},
		"typed array":       {bcTagTypedArray, 0, 0, 0},
		"array buffer":      {bcTagArrayBuffer, 0, 0},
		"map":               {bcTagMap, 0},
		"tag 24":            {24},
		"template w/o raw":  template,
		"wide regexp bc":    wideRE,
		"short regexp bc":   shortRE,
		"regexp bc length":  badLenRE,
		"huge BigInt":       bigBigInt,
	}

	for name, c := range cpoolCases {
		img := scriptImage(fnSpec{cpool: []wire{c}, code: wire{byte(OpReturnUndef)}})
		e := wantKind(t, decodeErr(img), ErrMalformed)
		t.Logf("%s: %v", name, e)
	}

	// Root object kinds.
	wantKind(t, decodeErr(image(noAtoms, wire{bcTagNull})), ErrMalformed)
	wantKind(t, decodeErr(image(noAtoms, wire{bcTagArray, 0})), ErrMalformed)
	wantKind(t, decodeErr(image(noAtoms, nil)), ErrMalformed)

	// A good template object (cooked "a", raw object undefined) decodes.
	var good wire
	good.u8(bcTagTemplateObject).leb(1)
	good = append(append(good, str("a")...), bcTagUndefined)
	mustDecode(t, scriptImage(fnSpec{cpool: []wire{good}, code: wire{byte(OpReturnUndef)}}))
}

func TestFunctionHeaderRejections(t *testing.T) {
	two := uint32(2)
	one := uint32(1)

	cases := map[string]fnSpec{
		"unknown flag":        {flags: 1 << 12},
		"local_count 1 of 2":  {args: 1, vars: 1, vardefs: plainVarDefs(1, 0), localCount: &one},
		"local_count 2 of 1":  {args: 1, vardefs: plainVarDefs(1, 1), localCount: &two},
		"vardef flag bit 7":   {vars: 1, vardefs: []varDefSpec{{flags: 0x80}}},
		"var kind 12":         {vars: 1, vardefs: []varDefSpec{{flags: 12}}},
		"var_ref_idx range":   {vars: 1, varRefs: 1, vardefs: []varDefSpec{{flags: varDefCaptured, varRefIdx: 1}}},
		"local scope_next":    {vars: 1, vardefs: []varDefSpec{{nextPlus1: 2}}},
		"local scope_next<-2": {vars: 1, vardefs: []varDefSpec{{nextPlus1: 0xFFFFFFFE}}},
		"arg scope_next":      {args: 1, vardefs: []varDefSpec{{nextPlus1: 0}}},
		"arg scope_level":     {args: 1, vardefs: []varDefSpec{{level: 1, nextPlus1: 1}}},
		"negative level":      {vars: 1, vardefs: []varDefSpec{{level: 0xFFFFFFFF}}},
		"script closure var":  {closure: []closureVarSpec{{flags: uint32(ClosureGlobal)}}},
	}

	for name, spec := range cases {
		spec.code = wire{byte(OpReturnUndef)}
		e := wantKind(t, decodeErr(scriptImage(spec)), ErrMalformed)
		t.Logf("%s: %v", name, e)
	}

	// A header field above 65535.
	var w wire
	w.u8(bcTagFunctionBytecode).u16(0).u8(0).atom(0).leb(0x10000)
	wantKind(t, decodeErr(image(noAtoms, w)), ErrMalformed)

	w = wire{}
	w.u8(bcTagFunctionBytecode).u16(0).u8(2) // strict flag 2
	wantKind(t, decodeErr(image(noAtoms, w)), ErrMalformed)

	// ARG_SCOPE_END and a captured local decode. ScopeNext indexes
	// VarDefs (local 0 is VarDefs[1]) and every chain end reads -1.
	f := mustDecode(t, scriptImage(fnSpec{args: 1, vars: 2, varRefs: 1, code: wire{byte(OpReturnUndef)},
		vardefs: []varDefSpec{{nextPlus1: 1}, {nextPlus1: 0xFFFFFFFF}, {nextPlus1: 1, flags: varDefCaptured | varDefConst | varDefLexical | byte(VarCatch)}}}))
	if vd := f.Root.VarDefs; vd[0].ScopeNext != -1 || vd[1].ScopeNext != -1 || vd[2].ScopeNext != 1 ||
		!vd[2].IsCaptured || vd[2].Kind != VarCatch || !vd[2].IsConst {
		t.Errorf("vardefs %+v", vd)
	}

	f = mustDecode(t, scriptImage(fnSpec{vars: 1, code: wire{byte(OpReturnUndef)}, vardefs: []varDefSpec{{nextPlus1: 0}}}))
	if vd := f.Root.VarDefs[0]; vd.ScopeNext != -1 {
		t.Errorf("end of chain: %+v", vd)
	}
}

func TestClosureVarValidation(t *testing.T) {
	mk := func(cv closureVarSpec) []byte {
		return nestedImage(noAtoms, fnSpec{closure: []closureVarSpec{cv}, code: wire{byte(OpReturnUndef)}})
	}

	// The root has 0 args, 9 locals and no closure variables.
	mustDecode(t, mk(closureVarSpec{varIdx: 8, flags: uint32(ClosureLocal) | closureConst | closureLexical | uint32(VarCatch)<<closureKindShift}))

	for name, cv := range map[string]closureVarSpec{
		"local range":   {varIdx: 9},
		"arg range":     {flags: uint32(ClosureArg)},
		"ref range":     {flags: uint32(ClosureRef)},
		"global ref":    {flags: uint32(ClosureGlobalRef)},
		"global decl":   {flags: uint32(ClosureGlobalDecl)},
		"module decl":   {flags: uint32(ClosureModuleDecl)},
		"unknown flags": {flags: 1 << 9},
		"var kind 12":   {flags: 12 << closureKindShift},
		"var_idx 65536": {varIdx: 0x10000},
	} {
		e := wantKind(t, decodeErr(mk(cv)), ErrMalformed)
		t.Logf("%s: %v", name, e)
	}
}

// moduleImage builds a module header followed by a module body.
func moduleImage(header wire, body fnSpec) []byte {
	w := append(wire{bcTagModule}, header...)

	return image(noAtoms, append(w, body.encode()...))
}

func TestModuleRejections(t *testing.T) {
	// name, 1 req module, 1 local export of var 0, 0 star, 1 import of var 0, has_tla.
	header := func(exportType, exportVar, reqIdx, importVar, tla byte) wire {
		var w wire
		w.atom(0).leb(1).atom(1)
		w.leb(1).u8(exportType)

		if exportType == 0 {
			w.leb(uint32(exportVar))
		} else {
			w.leb(uint32(reqIdx)).atom(1)
		}

		w.atom(2).leb(0)
		w.leb(1).leb(uint32(importVar)).atom(3).leb(uint32(reqIdx))

		return append(w, tla)
	}
	body := fnSpec{closure: []closureVarSpec{{flags: uint32(ClosureModuleDecl)}}, code: wire{byte(OpReturnUndef)}}

	f := mustDecode(t, moduleImage(header(0, 0, 0, 0, 1), body))
	if !f.IsModule || !f.Module.HasTLA || len(f.Module.Exports) != 1 || len(f.Module.Imports) != 1 {
		t.Fatalf("module %+v", f.Module)
	}

	mustDecode(t, moduleImage(header(1, 0, 0, 0, 0), body))

	for name, img := range map[string][]byte{
		"export type 2":    moduleImage(header(2, 0, 0, 0, 0), body),
		"export var_idx":   moduleImage(header(0, 1, 0, 0, 0), body),
		"import var_idx":   moduleImage(header(0, 0, 0, 1, 0), body),
		"req_module_idx":   moduleImage(header(1, 0, 1, 0, 0), body),
		"has_tla 2":        moduleImage(header(0, 0, 0, 0, 2), body),
		"local closure":    moduleImage(header(0, 0, 0, 0, 0), fnSpec{closure: []closureVarSpec{{}}}),
		"body not a func":  image(noAtoms, append(append(wire{bcTagModule}, header(0, 0, 0, 0, 0)...), bcTagNull)),
		"module in module": image(noAtoms, append(append(wire{bcTagModule}, header(0, 0, 0, 0, 0)...), bcTagModule)),
	} {
		e := wantKind(t, decodeErr(img), ErrMalformed)
		t.Logf("%s: %v", name, e)
	}
}

// bytesPerDecode measures the average bytes Decode allocates on data.
// bytesPerDecode returns the fewest bytes one Decode of data allocated
// over a few runs. Taking the minimum discards allocations made meanwhile
// by other goroutines, which the process-wide counter also sees.
func bytesPerDecode(data []byte, lim Limits) uint64 {
	least := uint64(math.MaxUint64)

	for range 5 {
		var before, after runtime.MemStats

		runtime.ReadMemStats(&before)
		_, _ = Decode(data, lim)
		runtime.ReadMemStats(&after)
		least = min(least, after.TotalAlloc-before.TotalAlloc)
	}

	return least
}

// Tiny inputs that claim huge counts must fail before allocating for them.
func TestBudgetsFailFast(t *testing.T) {
	huge := wire{0xFF, 0xFF, 0xFF, 0xFF, 0x0F}

	fnWith := func(counts ...[]byte) []byte {
		w := wire{bcTagFunctionBytecode, 0, 0, 1, 0}
		for _, c := range counts {
			w = append(w, c...)
		}

		return image(noAtoms, w)
	}
	leb := func(v uint32) []byte { var w wire; return *w.leb(v) }
	zero := []byte{0}
	ff := leb(0xFFFF)

	var arr, obj, bigint, debugLen wire
	arr.u8(bcTagArray).leb(0x7FFFFFFF)
	obj.u8(bcTagObject).leb(90_000)
	bigint.u8(bcTagBigInt).leb(maxBigIntBytes)
	debugLen.u8(bcTagFunctionBytecode).u16(funcHasDebug).u8(0).atom(0)

	for range 9 { // arg_count ... local_count
		debugLen.leb(0)
	}

	debugLen.atom(0).leb(0).leb(0).leb(0x7FFFFFFF)

	var modReq, modExp wire
	modReq.u8(bcTagModule).atom(0).leb(99_999)
	modExp.u8(bcTagModule).atom(0).leb(0).leb(0xFFFFFFF)

	cases := []struct {
		name string
		data []byte
		kind ErrorKind
	}{
		{"atom count 2^32-1", image(huge, nil), ErrLimit},
		{"atom count 10^6", image(wire{0xC0, 0x84, 0x3D}, nil), ErrMalformed},
		{"atom string 2^29", image(append(wire{1, atomTypeString}, leb(1<<30)...), nil), ErrMalformed},
		{"cpool_count 2^32-1", fnWith(zero, zero, zero, zero, zero, zero, huge), ErrLimit},
		{"cpool_count 99999", fnWith(zero, zero, zero, zero, zero, zero, leb(99_999)), ErrMalformed},
		{"local_count 131070", fnWith(ff, ff, zero, zero, zero, zero, zero, zero, leb(0x1FFFE)), ErrMalformed},
		{"closure_var_count 65535", fnWith(zero, zero, zero, zero, zero, ff, zero, zero, zero), ErrMalformed},
		{"byte_code_len 2^32-1", fnWith(zero, zero, zero, zero, zero, zero, zero, huge), ErrMalformed},
		{"array 2^31-1", scriptImage(fnSpec{cpool: []wire{arr}}), ErrLimit},
		{"object 90000", scriptImage(fnSpec{cpool: []wire{obj}}), ErrMalformed},
		{"BigInt 128 KiB", scriptImage(fnSpec{cpool: []wire{bigint}}), ErrMalformed},
		{"pc2line 2^31-1", image(noAtoms, debugLen), ErrMalformed},
		{"module requests", image(noAtoms, modReq), ErrMalformed},
		{"module exports", image(noAtoms, modExp), ErrLimit},
	}

	for _, c := range cases {
		e := wantKind(t, decodeErr(c.data), c.kind)

		if n := bytesPerDecode(c.data, Limits{}); n > 16<<10 {
			t.Errorf("%s: Decode allocated %d bytes for a %d-byte input (%v)", c.name, n, len(c.data), e)
		}
	}
}

func TestLimitsOnRealImages(t *testing.T) {
	rt := newTestRuntime(t)
	bc := compileScript(t, rt, `function a(x) { return [x, [x]]; } function b() { return a(1) + a(2); } var s = "x" + "y";`)
	f := mustDecode(t, bc)

	insts := 0
	for _, fn := range f.Funcs() {
		insts += len(fn.Insts)
	}

	cases := map[string]Limits{
		"MaxFunctions":     {MaxFunctions: len(f.Funcs()) - 1},
		"MaxInstructions":  {MaxInstructions: insts - 1},
		"MaxObjects":       {MaxObjects: 1},
		"MaxAtoms":         {MaxAtoms: len(f.atoms) - 1},
		"MaxNesting":       {MaxNesting: 1},
		"MaxBytecodeBytes": {MaxBytecodeBytes: len(bc) - 1},
	}

	for name, lim := range cases {
		_, err := Decode(bc, lim)
		e := wantKind(t, err, ErrLimit)
		t.Logf("%s: %v", name, e)
	}

	exact := Limits{MaxFunctions: len(f.Funcs()), MaxInstructions: insts, MaxAtoms: len(f.atoms), MaxNesting: 2}
	if _, err := Decode(bc, exact); err != nil {
		t.Errorf("exact limits: %v", err)
	}

	if got := (Limits{MaxNesting: -1}).WithDefaults(); got.MaxNesting != -1 || got.MaxAtoms != defaultMaxAtoms {
		t.Errorf("WithDefaults = %+v", got)
	}
}

func nestedArrays(depth int) wire {
	w := make(wire, 0, 2*depth+1)
	for range depth {
		w = append(w, bcTagArray, 1)
	}

	return append(w, bcTagNull)
}

func TestNestingLimit(t *testing.T) {
	// root function (1) + arrays + the innermost null.
	lim := Limits{MaxNesting: 10}
	if _, err := Decode(scriptImage(fnSpec{cpool: []wire{nestedArrays(8)}}), lim); err != nil {
		t.Errorf("depth 10: %v", err)
	}

	_, err := Decode(scriptImage(fnSpec{cpool: []wire{nestedArrays(9)}}), lim)
	wantKind(t, err, ErrLimit)

	// A million levels fail fast instead of overflowing the stack.
	deep := scriptImage(fnSpec{cpool: []wire{nestedArrays(1_000_000)}})
	wantKind(t, decodeErr(deep), ErrLimit)

	// Nested functions count too. (Much deeper nesting crashes QuickJS's
	// own compiler inside the wasm runtime, so stay shallow.)
	rt := newTestRuntime(t)
	src := strings.Repeat("(function(){ return ", 30) + "1" + strings.Repeat("})()", 30)
	bc := compileScript(t, rt, src)

	_, err = Decode(bc, Limits{MaxNesting: 30})
	wantKind(t, err, ErrLimit)

	f, err := Decode(bc, Limits{MaxNesting: 31})
	if err != nil || len(f.Funcs()) != 31 {
		t.Errorf("MaxNesting 31: %v", err)
	}
}

// The opcode and atom tables must match the vendored QuickJS headers.
func TestTablesMatchQuickJS(t *testing.T) {
	const dir = "../../../internal/qjswasm/quickjs/"

	src, err := os.ReadFile(dir + "quickjs-opcode.h")
	if err != nil {
		t.Skipf("QuickJS sources not available: %v", err)
	}

	defRE := regexp.MustCompile(`(?m)^DEF\(\s*(\w+),\s*(\d+),\s*(\d+),\s*(\d+),\s*(\w+)\)`)
	fmts := map[string]opFmt{}

	for i, m := range regexp.MustCompile(`(?m)^FMT\((\w+)\)`).FindAllStringSubmatch(string(src), -1) {
		fmts[m[1]] = opFmt(i)
	}

	defs := defRE.FindAllStringSubmatch(string(src), -1)
	if len(defs) != int(OpCount) {
		t.Fatalf("quickjs-opcode.h has %d DEF opcodes, table has %d", len(defs), OpCount)
	}

	for i, d := range defs {
		info := opTable[i]
		size, _ := strconv.Atoi(d[2])
		npop, _ := strconv.Atoi(d[3])
		npush, _ := strconv.Atoi(d[4])

		got := fmt.Sprint(info.name, info.size, info.npop, info.npush, info.fmt)
		want := fmt.Sprint(d[1], size, npop, npush, fmts[d[5]])

		if got != want {
			t.Errorf("opcode %d: table %s, header %s", i, got, want)
		}
	}

	atoms, err := os.ReadFile(dir + "quickjs-atom.h")
	if err != nil {
		t.Fatal(err)
	}

	names := regexp.MustCompile(`(?m)^DEF\(\w+, "([^"]*)"\)`).FindAllStringSubmatch(string(atoms), -1)
	if len(names) != int(jsAtomEnd)-1 {
		t.Fatalf("quickjs-atom.h has %d atoms, want %d", len(names), jsAtomEnd-1)
	}

	for i, m := range names {
		if builtinAtoms[i+1] != m[1] {
			t.Errorf("atom %d: table %q, header %q", i+1, builtinAtoms[i+1], m[1])
		}
	}
}

// TestPredefinedAtomBoundaries guards the generated builtinAtoms table: the
// private brand and the first well-known symbol delimit the predefined string
// atoms, and newPredefinedAtoms degrades to "no predefined names" without them.
func TestPredefinedAtomBoundaries(t *testing.T) {
	if predefined.privateBrand == 0 || predefined.firstSymbol <= predefined.privateBrand {
		t.Fatalf("builtinAtoms lacks %q before %q: privateBrand=%d firstSymbol=%d",
			privateBrandName, firstSymbolName, predefined.privateBrand, predefined.firstSymbol)
	}

	if len(predefined.strings) != int(predefined.privateBrand)-1 {
		t.Fatalf("predefined strings = %d, want %d", len(predefined.strings), predefined.privateBrand-1)
	}
}

func TestOpString(t *testing.T) {
	for _, c := range []struct {
		op   Op
		want string
	}{{OpPushI32, "push_i32"}, {OpFclosure, "fclosure"}, {OpCount, "op(" + strconv.Itoa(int(OpCount)) + ")"}} {
		if got := c.op.String(); got != c.want {
			t.Errorf("Op(%d).String() = %q, want %q", c.op, got, c.want)
		}
	}

	for op := range OpCount {
		if op.String() == "" {
			t.Errorf("Op(%d) has no name", op)
		}
	}
}
