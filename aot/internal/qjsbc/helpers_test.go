package qjsbc

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ironpark/qngg"
)

// ---- real bytecode -------------------------------------------------------

// replacementChar is U+FFFD, the rendering of a lone surrogate.
const replacementChar = string(utf8.RuneError)

// testModuleSource is what every import resolves to in test runtimes.
const testModuleSource = "export const k = 1, x = 2, z = 3, w = 4; export default 5;"

func newTestRuntime(tb testing.TB) *qngg.Runtime {
	tb.Helper()

	rt, err := qngg.New(qngg.WithModuleLoader(func(context.Context, string) (string, error) { return testModuleSource, nil }))
	if err != nil {
		tb.Fatalf("qngg.New: %v", err)
	}

	tb.Cleanup(func() { _ = rt.Close() })

	return rt
}

func compileScript(tb testing.TB, rt *qngg.Runtime, src string) []byte {
	tb.Helper()

	prog, err := rt.Compile(src, qngg.WithFilename("test.js"))
	if err != nil {
		tb.Fatalf("Compile(%q): %v", src, err)
	}

	return prog.Bytes()
}

func compileModule(tb testing.TB, rt *qngg.Runtime, src string) []byte {
	tb.Helper()

	prog, err := rt.Compile(src, qngg.WithFilename("test.mjs"), qngg.WithModule())
	if err != nil {
		tb.Fatalf("Compile module(%q): %v", src, err)
	}

	return prog.Bytes()
}

// mustDecode decodes data and runs the invariant checker on the result.
func mustDecode(tb testing.TB, data []byte) *File {
	tb.Helper()

	f, err := Decode(data, Limits{})
	if err != nil {
		tb.Fatalf("Decode: %v", err)
	}

	if err := checkFile(f); err != nil {
		tb.Fatalf("invariant violated: %v\n%s", err, dumpFile(f))
	}

	return f
}

// wantKind asserts that err is a *Error of the given kind.
func wantKind(tb testing.TB, err error, kind ErrorKind) *Error {
	tb.Helper()

	if err == nil {
		tb.Fatalf("Decode succeeded, want error kind %d", kind)
	}

	e, ok := err.(*Error) //nolint:errorlint // Decode must return *Error itself
	if !ok {
		tb.Fatalf("error %v has type %T, want *Error", err, err)
	}

	if e.Kind != kind {
		tb.Fatalf("error %v has kind %d, want %d", e, e.Kind, kind)
	}

	return e
}

// funcNamed returns the function of f whose name is name.
func funcNamed(tb testing.TB, f *File, name string) *Func {
	tb.Helper()

	for _, fn := range f.Funcs() {
		if n, ok := f.AtomName(fn.Name); ok && n == name {
			return fn
		}
	}

	tb.Fatalf("no function named %q", name)

	return nil
}

// closureNamed returns the function parent instantiates (fclosure, or
// push_const for class constructors) and then names name with set_name,
// define_method, define_class, define_func or define_field.
func closureNamed(tb testing.TB, f *File, parent *Func, name string) *Func {
	tb.Helper()

	for i, in := range parent.Insts[:max(len(parent.Insts)-1, 0)] {
		if in.Op != OpFclosure && in.Op != OpPushConst || parent.CPool[in.A].Kind != ConstFunc {
			continue
		}

		if n, ok := f.AtomName(parent.Insts[i+1].Atom); ok && n == name {
			return parent.CPool[in.A].Func
		}
	}

	tb.Fatalf("no closure named %q\n%s", name, dumpFile(f))

	return nil
}

// ---- hand-built images -----------------------------------------------------

// seal makes data a header-valid image: version 29 and a recomputed
// checksum. It modifies and returns data, which must be >= 5 bytes.
func seal(data []byte) []byte {
	data[0] = bcVersion
	binary.LittleEndian.PutUint32(data[1:5], bcChecksum(data[5:]))

	return data
}

// wire accumulates wire-format bytes.
type wire []byte

func (w *wire) u8(v ...byte) *wire { *w = append(*w, v...); return w }

func (w *wire) u16(v uint16) *wire { *w = binary.LittleEndian.AppendUint16(*w, v); return w }

func (w *wire) u32(v uint32) *wire { *w = binary.LittleEndian.AppendUint32(*w, v); return w }

func (w *wire) leb(v uint32) *wire {
	for v >= 0x80 {
		*w = append(*w, byte(v)|0x80)
		v >>= 7
	}

	*w = append(*w, byte(v))

	return w
}

// atom writes a bc_put_atom reference to atom index idx (a predefined id
// or FirstLocalAtom+table index).
func (w *wire) atom(idx uint32) *wire { return w.leb(idx << 1) }

// str8 writes an 8-bit (Latin-1) string.
func (w *wire) str8(s []byte) *wire {
	w.leb(uint32(len(s)) << 1)
	*w = append(*w, s...)

	return w
}

// str16 writes a 16-bit string of UTF-16 code units.
func (w *wire) str16(units ...uint16) *wire {
	w.leb(uint32(len(units))<<1 | 1)
	for _, u := range units {
		w.u16(u)
	}

	return w
}

// image assembles header + atom table + root object and seals it.
func image(atomTable, root wire) []byte {
	out := []byte{bcVersion, 0, 0, 0, 0}
	out = append(out, atomTable...)
	out = append(out, root...)

	return seal(out)
}

// noAtoms is an empty atom table.
var noAtoms = wire{0}

type varDefSpec struct {
	name       uint32 // atom index
	level      uint32
	nextPlus1  uint32
	flags      byte
	varRefIdx  uint32
	rawCapture bool
}

type closureVarSpec struct {
	name   uint32
	varIdx uint32
	flags  uint32
}

// fnSpec describes a function bytecode object for encode.
type fnSpec struct {
	flags      uint16
	name       uint32
	args, vars uint32
	defArgs    uint32
	stack      uint32
	varRefs    uint32
	vardefs    []varDefSpec
	closure    []closureVarSpec
	cpool      []wire // encoded values, tag included
	code       wire
	localCount *uint32 // overrides len(vardefs) when set
}

func (s fnSpec) encode() wire {
	var w wire

	w.u8(bcTagFunctionBytecode).u16(s.flags).u8(1).atom(s.name)
	w.leb(s.args).leb(s.vars).leb(s.defArgs).leb(s.stack).leb(s.varRefs)
	w.leb(uint32(len(s.closure))).leb(uint32(len(s.cpool))).leb(uint32(len(s.code)))

	local := uint32(len(s.vardefs))
	if s.localCount != nil {
		local = *s.localCount
	}

	w.leb(local)

	for _, vd := range s.vardefs {
		w.atom(vd.name).leb(vd.level).leb(vd.nextPlus1).u8(vd.flags)
		if vd.flags&varDefCaptured != 0 {
			w.leb(vd.varRefIdx)
		}
	}

	for _, cv := range s.closure {
		w.atom(cv.name).leb(cv.varIdx).leb(cv.flags)
	}

	for _, c := range s.cpool {
		w = append(w, c...)
	}

	return append(w, s.code...)
}

// plainVarDefs returns VarDefs for args arguments followed by vars locals.
func plainVarDefs(args, vars int) []varDefSpec {
	vds := make([]varDefSpec, 0, args+vars)
	for range args {
		vds = append(vds, varDefSpec{nextPlus1: 1})
	}

	for range vars {
		vds = append(vds, varDefSpec{})
	}

	return vds
}

// scriptImage wraps a root function spec in an image with no atoms.
func scriptImage(root fnSpec) []byte { return image(noAtoms, root.encode()) }

// ---- invariant checker ---------------------------------------------------

// shortForms lists, by name, every wire opcode that has a general form and
// must therefore never appear in Func.Insts.
var shortForms = func() map[string]bool {
	m := map[string]bool{
		"push_minus1": true, "push_i8": true, "push_i16": true, "push_const8": true,
		"fclosure8": true, "get_loc8": true, "put_loc8": true, "set_loc8": true,
		"get_loc0_loc1": true, "if_false8": true, "if_true8": true, "goto8": true, "goto16": true,
	}

	for i := range 8 {
		m[fmt.Sprintf("push_%d", i)] = true
	}

	for i := range 4 {
		for _, p := range []string{"get_loc", "put_loc", "set_loc", "get_arg", "put_arg", "set_arg",
			"get_var_ref", "put_var_ref", "set_var_ref", "call"} {
			m[fmt.Sprintf("%s%d", p, i)] = true
		}
	}

	return m
}()

func isLabelFmt(f opFmt) bool {
	switch f {
	case fmtLabel, fmtLabel8, fmtLabel16, fmtLabelU16, fmtAtomLabelU8, fmtAtomLabelU16:
		return true
	default:
		return false
	}
}

func isAtomFmt(f opFmt) bool {
	switch f {
	case fmtAtom, fmtAtomU8, fmtAtomU16, fmtAtomLabelU8, fmtAtomLabelU16:
		return true
	default:
		return false
	}
}

// atomInFile reports whether a is a valid AtomID of f.
func atomInFile(f *File, a AtomID) bool {
	return a&AtomTagInt != 0 || a < FirstLocalAtom || int(a-FirstLocalAtom) < len(f.atoms)
}

// checkFile re-validates every documented guarantee of a decoded File,
// independently of the decoder's own tables where practical.
func checkFile(f *File) error {
	if f.Root == nil || (f.Module != nil) != f.IsModule {
		return errors.New("root/module mismatch")
	}

	if err := checkPreorder(f); err != nil {
		return err
	}

	for i, fn := range f.Funcs() {
		if err := checkFunc(f, fn); err != nil {
			return fmt.Errorf("func %d (%s): %w", i, f.AtomString(fn.Name), err)
		}
	}

	if f.Module != nil {
		if err := checkModule(f); err != nil {
			return err
		}
	}

	return nil
}

func checkPreorder(f *File) error {
	var want []*Func

	var walk func(fn *Func)
	walk = func(fn *Func) {
		want = append(want, fn)
		for _, c := range fn.CPool {
			if c.Kind == ConstFunc {
				walk(c.Func)
			}
		}
	}
	walk(f.Root)

	if !slices.Equal(want, f.Funcs()) {
		return fmt.Errorf("Funcs() has %d functions, pre-order walk %d", len(f.Funcs()), len(want))
	}

	return nil
}

func checkModule(f *File) error {
	m, root := f.Module, f.Root
	for _, e := range m.Exports {
		if e.Type == ExportLocal && e.VarIdx >= len(root.ClosureVars) {
			return fmt.Errorf("export var_idx %d out of range", e.VarIdx)
		}

		if e.Type == ExportIndirect && e.ReqModuleIdx >= len(m.ReqModules) {
			return fmt.Errorf("export req_module_idx %d out of range", e.ReqModuleIdx)
		}
	}

	for _, im := range m.Imports {
		if im.VarIdx >= len(root.ClosureVars) || im.ReqModuleIdx >= len(m.ReqModules) {
			return fmt.Errorf("import %+v out of range", im)
		}
	}

	for _, s := range m.StarExports {
		if s >= len(m.ReqModules) {
			return fmt.Errorf("star export %d out of range", s)
		}
	}

	return nil
}

func checkFunc(f *File, fn *Func) error {
	for _, n := range []int{fn.ArgCount, fn.VarCount, fn.DefinedArgCount, fn.StackSize, fn.VarRefCount, len(fn.ClosureVars)} {
		if n < 0 || n > 0xFFFF {
			return fmt.Errorf("count %d out of range", n)
		}
	}

	if len(fn.VarDefs) != 0 && len(fn.VarDefs) != fn.ArgCount+fn.VarCount {
		return fmt.Errorf("%d VarDefs for %d args + %d vars", len(fn.VarDefs), fn.ArgCount, fn.VarCount)
	}

	if !atomInFile(f, fn.Name) {
		return fmt.Errorf("name atom %d invalid", fn.Name)
	}

	if err := checkVarDefs(f, fn); err != nil {
		return err
	}

	for i := range fn.Insts {
		if err := checkInst(f, fn, i); err != nil {
			return fmt.Errorf("inst %d %+v: %w", i, fn.Insts[i], err)
		}
	}

	return checkAtomNames(f, fn)
}

// checkVarDefs checks the documented VarDef guarantees: ScopeNext is -1 or
// the VarDefs index of a local, arguments belong to no scope chain, and a
// captured variable's VarRefIdx is < VarRefCount.
func checkVarDefs(f *File, fn *Func) error {
	for i, vd := range fn.VarDefs {
		switch {
		case !atomInFile(f, vd.Name):
			return fmt.Errorf("vardef %d name atom %d invalid", i, vd.Name)
		case vd.ScopeLevel < 0:
			return fmt.Errorf("vardef %d scope level %d", i, vd.ScopeLevel)
		case i < fn.ArgCount && (vd.ScopeLevel != 0 || vd.ScopeNext != -1):
			return fmt.Errorf("argument %d in a scope chain: %+v", i, vd)
		case vd.ScopeNext != -1 && (vd.ScopeNext < fn.ArgCount || vd.ScopeNext >= len(fn.VarDefs)):
			return fmt.Errorf("vardef %d scope next %d not a local", i, vd.ScopeNext)
		case vd.Kind >= varKindCount:
			return fmt.Errorf("vardef %d kind %d", i, vd.Kind)
		case vd.IsCaptured && (vd.VarRefIdx < 0 || vd.VarRefIdx >= fn.VarRefCount):
			return fmt.Errorf("vardef %d var_ref_idx %d of %d", i, vd.VarRefIdx, fn.VarRefCount)
		}
	}

	return nil
}

func checkInst(f *File, fn *Func, i int) error {
	in := fn.Insts[i]
	if in.Op == OpInvalid || in.Op >= OpCount {
		return errors.New("invalid opcode")
	}

	info := opTable[in.Op]
	if shortForms[info.name] {
		return errors.New("short form not normalized")
	}

	if i > 0 && in.PC < fn.Insts[i-1].PC || i == 0 && in.PC != 0 {
		return errors.New("PCs not increasing from 0")
	}

	if isLabelFmt(info.fmt) {
		t := in.Target
		if t < 0 || t >= len(fn.Insts) {
			return errors.New("target out of range")
		}

		if t > 0 && fn.Insts[t-1].PC == fn.Insts[t].PC {
			return errors.New("target is the second half of get_loc0_loc1")
		}
	} else if in.Target != -1 {
		return errors.New("non-label instruction has a target")
	}

	if !isAtomFmt(info.fmt) && in.Atom != 0 {
		return errors.New("atom set on a non-atom instruction")
	}

	if !atomInFile(f, in.Atom) {
		return errors.New("unresolvable atom")
	}

	return checkOperands(fn, in)
}

func checkOperands(fn *Func, in Inst) error {
	idx := func(v int32, limit int, what string) error {
		if v < 0 || int(v) >= limit {
			return fmt.Errorf("%s index %d out of range %d", what, v, limit)
		}

		return nil
	}

	switch opTable[in.Op].fmt {
	case fmtLoc, fmtLoc8:
		return idx(in.A, fn.VarCount, "local")
	case fmtArg:
		return idx(in.A, fn.ArgCount, "arg")
	case fmtVarRef:
		return idx(in.A, len(fn.ClosureVars), "var_ref")
	case fmtConst:
		if err := idx(in.A, len(fn.CPool), "const"); err != nil {
			return err
		}

		if in.Op == OpFclosure && fn.CPool[in.A].Kind != ConstFunc {
			return errors.New("fclosure of a non-function")
		}
	default:
	}

	switch in.Op {
	case OpMakeLocRef:
		return idx(in.B, fn.VarCount, "make_loc_ref local")
	case OpMakeArgRef:
		return idx(in.B, fn.ArgCount, "make_arg_ref arg")
	case OpMakeVarRefRef:
		return idx(in.B, len(fn.ClosureVars), "make_var_ref_ref var_ref")
	default:
		return nil
	}
}

// checkAtomNames checks that every public name round-trips through
// LookupAtom to the same AtomID (AtomIDs are canonical).
func checkAtomNames(f *File, fn *Func) error {
	ids := []AtomID{fn.Name}
	for _, in := range fn.Insts {
		ids = append(ids, in.Atom)
	}

	for _, vd := range fn.VarDefs {
		ids = append(ids, vd.Name)
	}

	for _, cv := range fn.ClosureVars {
		ids = append(ids, cv.Name)
	}

	for _, id := range ids {
		name, ok := f.AtomName(id)
		if !ok {
			continue
		}

		if got, ok := f.LookupAtom(name); !ok || got != id {
			return fmt.Errorf("AtomName(%d) = %q but LookupAtom gives %d, %v", id, name, got, ok)
		}
	}

	return nil
}

// dumpFile renders f for failure messages.
func dumpFile(f *File) string {
	var b strings.Builder

	for i, fn := range f.Funcs() {
		fmt.Fprintf(&b, "func %d %q args=%d vars=%d closure=%d cpool=%d\n",
			i, f.AtomString(fn.Name), fn.ArgCount, fn.VarCount, len(fn.ClosureVars), len(fn.CPool))

		for j, in := range fn.Insts {
			fmt.Fprintf(&b, "  %3d pc=%3d %-22s A=%d B=%d atom=%q T=%d\n",
				j, in.PC, opTable[in.Op].name, in.A, in.B, f.AtomString(in.Atom), in.Target)
		}
	}

	return b.String()
}
