package qjsbc

import (
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ironpark/qngg"
)

// corpus is a set of sources whose bytecode must decode and satisfy every
// documented invariant.
var corpus = []struct {
	src    string
	module bool
}{
	{src: `{ using r = { [Symbol.dispose]() {} }; } async function au() { await using q = null; }`},
	{src: `var g = 1; let h = 2; const k = 3; function add(a, b) { return a + b * -1.5 + g + h + k; }`},
	{src: `function café(naïve, ÿ) { return naïve + "é" + ÿ; } var 𝑓 = 1, 中文 = "中文";`},
	{src: "function tag(s, ...v) { return s.raw[0]; } tag`a${1}b\\u00e9`; function after(n) { return n * 2; }"},
	{src: `var neg = [-1, -2147483648, 2147483647, -0, 1e300, -1.5, 0x7fffffff + 1];`},
	{src: `const big = 123456789012345678901234567890n, small = -5n; const re = /a+(b)é[\uD800-\uDFFF]/giu;`},
	{src: `var o = {"\uD800": 1, "\uDC00": 2, "𐀀": 3, a: [1, [2, [3]]], "b-c": {d: null}};`},
	{src: `function f(a, b = () => a, ...r) { var c = 1; { let d = 2; } return eval("c") + arguments.length; }`},
	{src: `function mk() { let cnt = 0; return function inc(k) { cnt += k; return cnt; }; } mk()(1);`},
	{src: `class P extends Object { #p = 1; static s = -7; constructor() { super(); } get p() { return this.#p; } m() { return super.toString(); } }`},
	{src: `function* gen() { yield 1; yield* [2]; } async function af() { await 1; } async function* ag() { for await (const x of []) yield x; }`},
	{src: `label: for (let i = 0; i < 10; i++) { switch (i) { case 1: continue label; case 2: break label; default: try { throw i; } catch (e) { } finally { } } }`},
	{src: `var x = typeof y === "undefined" ? null : y?.z ?? 0; delete x.q; x &&= 1; x ||= 2; x **= 3;`},
	{src: `function many(a0,a1,a2,a3,a4,a5,a6,a7,a8,a9) { var l0,l1,l2,l3,l4,l5,l6,l7,l8,l9; l9 = a9; return l9 + a0 + l0; }`},
	{
		src: `import { x as y, z } from "./m.js"; import * as ns from "./n.js"; export * from "./s.js";
export { w as ww } from "./t.js"; let a = 1; export { a as b }; export function f() { return a + y + z + ns.k; }
export default 42; export const c = 2; await 0;`,
		module: true,
	},
	{src: `export const café = 1; export function ƒ(p, q = 2) { return p; }`, module: true},
}

func TestCorpusDecodes(t *testing.T) {
	rt := newTestRuntime(t)

	for _, c := range corpus {
		var bc []byte

		if c.module {
			bc = compileModule(t, rt, c.src)
		} else {
			bc = compileScript(t, rt, c.src)
		}

		f := mustDecode(t, bc)
		if f.IsModule != c.module {
			t.Errorf("%q: IsModule = %v", c.src, f.IsModule)
		}

		for i, s := range f.atoms {
			if !utf8.ValidString(s) {
				t.Errorf("%q: atom %d %q is not valid UTF-8", c.src, i, s)
			}
		}
	}

	// The extra FuzzDecode seeds must decode too, or the fuzzer would
	// start from rejected inputs without noticing.
	for _, src := range fuzzSeedSources {
		mustDecode(t, compileScript(t, rt, src))
	}
}

// P0-9 (1): BC_TAG_INT32 is ZigZag. The compiler never routes an int32 to
// the constant pool (number literals that fit use push_i32, and delete/super
// property names become strings), so the image is built by hand and QuickJS
// itself is the oracle for the value.
func TestInt32ConstantsAreZigZag(t *testing.T) {
	rt := newTestRuntime(t)

	for _, v := range []int32{-1, 1, 0, -64, 64, -65, math.MinInt32, math.MaxInt32} {
		u := uint32(v)<<1 ^ uint32(v>>31)

		var c wire
		c.u8(bcTagInt32).leb(u)

		code := wire{byte(OpPushConst), 0, 0, 0, 0, byte(OpReturn)}
		img := scriptImage(fnSpec{stack: 1, cpool: []wire{c}, code: code})

		f := mustDecode(t, img)
		if got := f.Root.CPool[0]; got.Kind != ConstInt32 || got.Int != v {
			t.Errorf("int32 %d: decoded %+v", v, got)
		}

		prog, err := qngg.ProgramFromBytes(img)
		if err != nil {
			t.Fatalf("ProgramFromBytes(int32 %d): %v", v, err)
		}

		res, err := rt.Run(context.Background(), prog)
		if err != nil {
			t.Fatalf("EvalBytecode(int32 %d): %v", v, err)
		}

		if got := res.Int32(); got != v {
			t.Errorf("QuickJS reads ZigZag %#x as %d, want %d", u, got, v)
		}

		res.Free()
	}
}

// P0-9 (2): 8-bit strings are Latin-1.
func TestLatin1Strings(t *testing.T) {
	rt := newTestRuntime(t)
	f := mustDecode(t, compileScript(t, rt, `function café(naïve) { return naïve + "ÿ" + /é+/.source; }`))

	fn := funcNamed(t, f, "café")
	if fn.ArgCount != 1 || fn.VarDefs[0].Name == AtomNull {
		t.Fatalf("café: %+v", fn)
	}

	if name, ok := f.AtomName(fn.VarDefs[0].Name); !ok || name != "naïve" {
		t.Errorf("parameter name = %q, %v", name, ok)
	}

	if id, ok := f.LookupAtom("café"); !ok || id != fn.Name {
		t.Errorf("LookupAtom(café) = %d, %v; want %d", id, ok, fn.Name)
	}

	// String literals become atoms (push_atom_value); a regexp source is
	// a constant-pool string.
	if _, ok := f.LookupAtom("ÿ"); !ok {
		t.Error("no atom \"ÿ\"")
	}

	found := false

	for _, c := range fn.CPool {
		found = found || c.Kind == ConstString && c.Str == "é+"
	}

	if !found {
		t.Errorf("no ConstString \"é+\" in %+v", fn.CPool)
	}
}

// P0-9 (3): a tagged template consumes its raw object, so later functions
// of the same file still decode.
func TestTaggedTemplateThenFunctions(t *testing.T) {
	rt := newTestRuntime(t)
	src := "function tag(s) { return s.raw[0]; } tag`a${1}b`; tag`\\u00e9${tag`x`}`; " +
		"function after(n, m) { return n * m; }"
	f := mustDecode(t, compileScript(t, rt, src))

	other := 0

	for _, c := range f.Root.CPool {
		if c.Kind == ConstOther {
			other++
		}
	}

	if other != 3 {
		t.Errorf("root has %d ConstOther template objects, want 3", other)
	}

	after := funcNamed(t, f, "after")
	if after.ArgCount != 2 || len(after.Insts) == 0 {
		t.Errorf("after: %+v", after)
	}
}

// NEW-2: identifiers holding different lone surrogates render identically
// but must keep distinct AtomIDs and must not be exposed as names.
func TestLoneSurrogateAtoms(t *testing.T) {
	rt := newTestRuntime(t)
	f := mustDecode(t, compileScript(t, rt, `var o = {"\uD800": 1, "\uDC00": 2, "𐀀": 3, "\uDBFF": 4};`))

	var ids []AtomID

	for _, in := range f.Root.Insts {
		if in.Op == OpDefineField {
			ids = append(ids, in.Atom)
		}
	}

	if len(ids) != 4 {
		t.Fatalf("got %d define_field atoms, want 4:\n%s", len(ids), dumpFile(f))
	}

	seen := map[AtomID]bool{}
	for _, id := range ids {
		if seen[id] {
			t.Errorf("AtomID %d shared by two distinct keys", id)
		}

		seen[id] = true
	}

	for _, i := range []int{0, 1, 3} {
		if name, ok := f.AtomName(ids[i]); ok {
			t.Errorf("AtomName(lone surrogate atom %d) = %q, true", i, name)
		}

		if s := f.AtomString(ids[i]); s != replacementChar {
			t.Errorf("AtomString(lone surrogate atom %d) = %q", i, s)
		}
	}

	if name, ok := f.AtomName(ids[2]); !ok || name != "\U00010000" {
		t.Errorf("AtomName(surrogate pair) = %q, %v", name, ok)
	}

	if _, ok := f.LookupAtom(replacementChar); ok {
		t.Error("LookupAtom found a lone-surrogate atom")
	}
}

// NEW-3 and the header checks.
func TestHeader(t *testing.T) {
	rt := newTestRuntime(t)
	good := compileScript(t, rt, `function f(a) { return a; }`)
	mustDecode(t, good)

	mod := func(fn func(b []byte) []byte) []byte { return fn(bytes.Clone(good)) }

	skip := mod(func(b []byte) []byte { binary.LittleEndian.PutUint32(b[1:5], 0xFFFFFFFF); return b })
	if e := wantKind(t, decodeErr(skip), ErrChecksum); e.Offset != 1 {
		t.Errorf("checksum error offset %d", e.Offset)
	}

	wantKind(t, decodeErr(mod(func(b []byte) []byte { b[len(b)-1] ^= 1; return b })), ErrChecksum)
	wantKind(t, decodeErr(mod(func(b []byte) []byte { b[0] = 28; return b })), ErrVersion)

	for n := range 6 {
		wantKind(t, decodeErr(good[:n]), ErrMalformed)
	}

	_, err := Decode(good, Limits{MaxBytecodeBytes: len(good) - 1})
	wantKind(t, err, ErrLimit)

	if _, err := Decode(good, Limits{MaxBytecodeBytes: len(good)}); err != nil {
		t.Errorf("MaxBytecodeBytes = len: %v", err)
	}
}

func decodeErr(b []byte) error {
	_, err := Decode(b, Limits{})

	return err
}

// bc_csum ignores the last 4 bytes when the payload length is a non-zero
// multiple of 4 and folds in 1 to 3 trailing bytes otherwise.
func TestChecksumTail(t *testing.T) {
	p := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	q := []byte{1, 2, 3, 4, 9, 9, 9, 9}

	if bcChecksum(p) != bcChecksum(q) {
		t.Error("the last 4 bytes of an 8-byte payload changed the checksum")
	}

	for n := 1; n <= 3; n++ {
		a := append(bytes.Clone(p), make([]byte, n)...)
		b := bytes.Clone(a)
		b[len(b)-1] = 0xAA

		if bcChecksum(a) == bcChecksum(b) {
			t.Errorf("trailing byte of a %d-byte tail ignored", n)
		}
	}

	if bcChecksum(nil) != 0 {
		t.Errorf("bcChecksum(nil) = %#x", bcChecksum(nil))
	}
}

func TestStrictULEB32(t *testing.T) {
	cases := []struct {
		in   []byte
		want uint32
		ok   bool
	}{
		{[]byte{0x00}, 0, true},
		{[]byte{0x7f}, 0x7f, true},
		{[]byte{0x80, 0x01}, 0x80, true},
		{[]byte{0x80, 0x00}, 0, true}, // over-long but in range, as QuickJS
		{[]byte{0xff, 0xff, 0xff, 0xff, 0x0f}, 0xFFFFFFFF, true},
		{[]byte{0x80, 0x80, 0x80, 0x80, 0x10}, 0, false}, // bit 32 set
		{[]byte{0xff, 0xff, 0xff, 0xff, 0x7f}, 0, false},
		{[]byte{0xff, 0xff, 0xff, 0xff, 0x8f, 0x00}, 0, false}, // 6 bytes
		{[]byte{0x80}, 0, false},
		{nil, 0, false},
	}

	for _, c := range cases {
		r := &reader{buf: c.in}

		got, err := r.uleb32("test")
		if (err == nil) != c.ok || err == nil && got != c.want {
			t.Errorf("uleb32(% x) = %#x, %v; want %#x, ok=%v", c.in, got, err, c.want, c.ok)
		}
	}

	// In an image: an atom count whose fifth byte overflows.
	img := image(wire{0x80, 0x80, 0x80, 0x80, 0x10}, nil)
	if e := wantKind(t, decodeErr(img), ErrMalformed); e.Offset != 5 {
		t.Errorf("offset %d, want 5", e.Offset)
	}
}

func TestTrailingGarbage(t *testing.T) {
	rt := newTestRuntime(t)
	good := compileScript(t, rt, `var x = 1;`)

	for _, extra := range [][]byte{{0}, {bcTagNull}, {1, 2, 3, 4}} {
		bad := seal(append(bytes.Clone(good), extra...))
		if e := wantKind(t, decodeErr(bad), ErrMalformed); e.Offset != len(good) {
			t.Errorf("trailing %v: offset %d, want %d", extra, e.Offset, len(good))
		}
	}
}

// TestESMTables checks the module header, including that export and import
// var_idx index the module body's closure variables.
func TestESMTables(t *testing.T) {
	rt := newTestRuntime(t)
	src := `import { x as y } from "./m.js"; import * as ns from "./n.js"; export * from "./s.js";
export { w as ww } from "./t.js"; let a = 1; export { a as b }; export const c = y + ns.k; await 0;`
	f := mustDecode(t, compileModule(t, rt, src))
	m := f.Module

	name := func(id AtomID) string {
		s, ok := f.AtomName(id)
		if !ok {
			t.Fatalf("AtomName(%d) not ok", id)
		}

		return s
	}

	if name(m.Name) != "test.mjs" || !m.HasTLA {
		t.Errorf("module name %q, has_tla %v", f.AtomString(m.Name), m.HasTLA)
	}

	var reqs []string
	for _, r := range m.ReqModules {
		reqs = append(reqs, name(r))
	}

	if strings.Join(reqs, ",") != "./m.js,./n.js,./s.js,./t.js" {
		t.Errorf("ReqModules = %v", reqs)
	}

	exports := map[string]Export{}
	for _, e := range m.Exports {
		exports[name(e.Name)] = e
	}

	if b := exports["b"]; b.Type != ExportLocal || name(f.Root.ClosureVars[b.VarIdx].Name) != "a" {
		t.Errorf("export b = %+v", b)
	}

	if ww := exports["ww"]; ww.Type != ExportIndirect || name(ww.LocalName) != "w" || reqs[ww.ReqModuleIdx] != "./t.js" {
		t.Errorf("export ww = %+v", ww)
	}

	if c := exports["c"]; c.Type != ExportLocal || name(f.Root.ClosureVars[c.VarIdx].Name) != "c" {
		t.Errorf("export c = %+v", c)
	}

	if len(m.StarExports) != 1 || reqs[m.StarExports[0]] != "./s.js" {
		t.Errorf("StarExports = %v", m.StarExports)
	}

	if len(m.Imports) != 2 {
		t.Fatalf("Imports = %+v", m.Imports)
	}

	for _, im := range m.Imports {
		cv := f.Root.ClosureVars[im.VarIdx]
		switch name(cv.Name) {
		case "y":
			if name(im.Name) != "x" || reqs[im.ReqModuleIdx] != "./m.js" || cv.Type != ClosureModuleImport {
				t.Errorf("import y = %+v, %+v", im, cv)
			}
		case "ns":
			if name(im.Name) != "*" || reqs[im.ReqModuleIdx] != "./n.js" || cv.Type != ClosureModuleDecl {
				t.Errorf("import ns = %+v, %+v", im, cv)
			}
		default:
			t.Errorf("unexpected import binding %q", name(cv.Name))
		}
	}
}

func TestFuncFlagsAndVars(t *testing.T) {
	rt := newTestRuntime(t)
	src := `function* g() {} async function a() {} async function* ag() {} var arrow = () => 1;
class B {} class D extends B { constructor() { super(); } m() { return super.m; } }
function p(x, y = () => x, ...r) { const k = 1; let l; { let inner = () => l; } return k; }`
	f := mustDecode(t, compileScript(t, rt, src))

	kinds := map[string]FuncKind{"g": FuncGenerator, "a": FuncAsync, "ag": FuncAsyncGenerator, "p": FuncNormal}
	for n, k := range kinds {
		if got := funcNamed(t, f, n).Kind; got != k {
			t.Errorf("%s kind = %d, want %d", n, got, k)
		}
	}

	if fn := closureNamed(t, f, f.Root, "arrow"); fn.HasPrototype {
		t.Errorf("arrow flags: %+v", fn)
	}

	if fn := closureNamed(t, f, f.Root, "D"); !fn.IsDerivedCtor || !fn.SuperCallAllowed {
		t.Errorf("D flags: %+v", fn)
	}

	if fn := closureNamed(t, f, f.Root, "m"); !fn.NeedHomeObject || !fn.SuperAllowed {
		t.Errorf("m flags: %+v", fn)
	}

	p := funcNamed(t, f, "p")
	if p.ArgCount != 3 || p.DefinedArgCount != 1 || p.HasSimpleParams || !p.Strict {
		t.Errorf("p: %+v", p)
	}

	var sawChain, sawConst, sawCaptured bool

	for _, vd := range p.VarDefs[p.ArgCount:] {
		name, _ := f.AtomName(vd.Name)
		sawChain = sawChain || vd.ScopeNext >= p.ArgCount
		sawConst = sawConst || name == "k" && vd.IsConst && vd.IsLexical
		sawCaptured = sawCaptured || name == "l" && vd.IsCaptured && vd.VarRefIdx < p.VarRefCount
	}

	if !sawChain || !sawConst || !sawCaptured {
		t.Errorf("p vardefs: chain=%v const=%v captured=%v", sawChain, sawConst, sawCaptured)
	}

	inner := closureNamed(t, f, p, "inner")
	if len(inner.ClosureVars) != 1 || inner.ClosureVars[0].Type != ClosureLocal ||
		p.VarDefs[p.ArgCount+inner.ClosureVars[0].VarIdx].Name != inner.ClosureVars[0].Name {
		t.Errorf("inner closure vars %+v", inner.ClosureVars)
	}
}
