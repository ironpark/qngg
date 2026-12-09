package qjsbc

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"runtime/metrics"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/qngg"
)

// fuzzSeedSources are compiled to seed FuzzDecode, in addition to corpus.
var fuzzSeedSources = []string{
	`var a = -1, b = -2147483648, c = 2147483647, d = -0.5, e = 1e-300, f = -Infinity;`,
	`function café(é) { return é + "ÿ"; } var 𝑓 = "𝑓😀";`,
	"function t(s) { return s; } t`x${1}y${2}z`; t`\\unicode`; function g() { return 1; }",
	`var r = [/x+/g, /é/u, /(?<n>a)\k<n>/], big = [1n, -1n, 18446744073709551616n, -(2n ** 200n)];`,
	`function o(a) { return function i(b) { return function j(c) { return [a, [b, [c, {a, b, c}]]]; }; }; }`,
	`var s = {"\uD800": 1, "􏿿": 2}; for (const k in s) for (const v of [k]) s[v]++;`,
}

func FuzzDecode(f *testing.F) {
	rt := newTestRuntime(f)

	for _, c := range corpus {
		if c.module {
			f.Add(compileModule(f, rt, c.src))
		} else {
			f.Add(compileScript(f, rt, c.src))
		}
	}

	for _, src := range fuzzSeedSources {
		f.Add(compileScript(f, rt, src))
	}

	good := compileScript(f, rt, `function f(a, b) { return a + b; }`)

	ffff := bytes.Clone(good)
	copy(ffff[1:5], []byte{0xFF, 0xFF, 0xFF, 0xFF})

	f.Add(ffff)
	f.Add(good[:5])
	f.Add([]byte{})
	f.Add([]byte{28, 0, 0, 0, 0, 0})
	f.Add(image(wire{0xFF, 0xFF, 0xFF, 0xFF, 0x0F}, nil))
	f.Add(image(wire{0x80, 0x80, 0x80, 0x80, 0x10}, nil))
	f.Add(image(wire{0xFF, 0xFF, 0xFF, 0xFF, 0x8F, 0x00}, nil))
	f.Add(scriptImage(fnSpec{cpool: []wire{nestedArrays(300)}}))
	f.Add(atomTableImage([]wire{constAtom(1), strAtom(atomTypeString, "a"), wideAtom(atomTypeSymbol, 0xD800)}))
	f.Add(nestedImage(noAtoms, normalizationSpec(wire{byte(OpGetLoc0Loc1), byte(OpGoto8), 0xFE, byte(OpReturnUndef)})))

	f.Fuzz(func(t *testing.T, data []byte) {
		fuzzDecodeOne(t, data)

		// Mutations rarely keep a valid checksum: also decode the input
		// with its header repaired so the payload parser gets exercised.
		if len(data) >= 5 {
			fuzzDecodeOne(t, seal(bytes.Clone(data)))
		}
	})
}

// fuzzDecodeOne checks the FuzzDecode invariants: Decode does not panic,
// fails only with a well-formed *Error, allocates at most linearly in the
// input, and every success satisfies the documented guarantees.
func fuzzDecodeOne(t *testing.T, data []byte) {
	t.Helper()

	before := heapAllocBytes()
	f, err := Decode(data, Limits{})

	// The cheap reading also counts other goroutines' allocations (the
	// fuzzing worker's own I/O), so confirm an excess with precise
	// stop-the-world measurements before reporting it.
	limit := 1<<20 + 256*uint64(len(data))
	if heapAllocBytes()-before > limit {
		if alloc := bytesPerDecode(data, Limits{}); alloc > limit {
			t.Errorf("Decode allocated %d bytes for %d input bytes", alloc, len(data))
		}
	}

	if err != nil {
		e, ok := err.(*Error) //nolint:errorlint // Decode must return *Error itself
		if !ok {
			t.Fatalf("error %v has type %T", err, err)
		}

		if e.Kind < ErrMalformed || e.Kind > ErrLimit || e.Offset < 0 || e.Offset > len(data) || e.Detail == "" {
			t.Fatalf("bad *Error %+v for %d input bytes", e, len(data))
		}

		return
	}

	if err := checkFile(f); err != nil {
		t.Fatalf("invariant violated: %v\n%s", err, dumpFile(f))
	}
}

// heapAllocBytes returns the bytes allocated so far by the process. Unlike
// runtime.ReadMemStats it does not stop the world, at the price of
// counting small allocations a span at a time, hence the slack above.
func heapAllocBytes() uint64 {
	sample := []metrics.Sample{{Name: "/gc/heap/allocs:bytes"}}
	metrics.Read(sample)

	return sample[0].Value.Uint64()
}

// ---- FuzzDecodeCompiled ----------------------------------------------------

// jsGen derives a JavaScript program from fuzz bytes. Its top level holds
// only function declarations, so evaluating the program runs no generated
// code; the interesting grammar lives inside the bodies.
type jsGen struct {
	data  []byte
	pos   int
	b     strings.Builder
	depth int
	kind  int // 0 normal, 1 generator, 2 async, 3 async generator
	vars  []string
	nvar  int
}

func (g *jsGen) next() int {
	if g.pos >= len(g.data) {
		g.pos++ // run out: keep choosing the first alternatives

		return 0
	}

	v := int(g.data[g.pos])
	g.pos++

	return v
}

func (g *jsGen) choose(n int) int { return g.next() % n }

func (g *jsGen) w(s ...string) {
	for _, x := range s {
		g.b.WriteString(x)
	}
}

// identStems mixes ASCII, Latin-1, BMP and non-BMP identifier characters.
var identStems = []string{"f", "café", "ƒn", "𝑓", "中文", "$x", "_y", "naïve", "Ωmega", "ÿ", "aµ", "π"}

func (g *jsGen) freshVar() string {
	g.nvar++
	name := identStems[g.choose(len(identStems))] + "v" + strconv.Itoa(g.nvar)
	g.vars = append(g.vars, name)

	return name
}

func (g *jsGen) ref() string {
	if len(g.vars) == 0 || g.choose(5) == 0 {
		return []string{"Math", "undefined", "globalThis", "this", "x"}[g.choose(5)]
	}

	return g.vars[g.choose(len(g.vars))]
}

var literals = []string{
	"0", "1", "-1", "-2147483648", "2147483647", "2147483648", "-0", "0.5", "-1.5", "1e300", "-1e-300",
	"0x7fffffff", "NaN", "Infinity", `"abc"`, `"é"`, `"𝑓"`, `"\uD800"`, `"\uDC00x"`, `""`,
	"null", "true", "false", "123n", "-18446744073709551616n", "/a+b/g", "/é(?:x|y)*/u", "`t${1}`",
}

func (g *jsGen) expr() {
	if g.depth > 4 {
		g.w(literals[g.choose(len(literals))])

		return
	}

	g.depth++
	defer func() { g.depth-- }()

	switch g.choose(16) {
	case 0, 1:
		g.w(literals[g.choose(len(literals))])
	case 2, 3:
		g.w(g.ref())
	case 4:
		g.w("((")
		g.expr()
		g.w(")", []string{" + ", " - ", " * ", " / ", " % ", " ** ", " & ", " | ", " ^ ", " << ", " >> ", " >>> ",
			" && ", " || ", " ?? ", " === ", " != ", " < ", " >= ", " in ", " instanceof "}[g.choose(21)], "(")
		g.expr()
		g.w("))")
	case 5:
		g.w([]string{"-", "!", "~", "typeof ", "void ", "+"}[g.choose(6)], "(")
		g.expr()
		g.w(")")
	case 6:
		g.w("[")
		g.expr()
		g.w(", ")
		g.expr()
		g.w("]")
	case 7:
		g.w(`({a: `)
		g.expr()
		g.w(`, "b-c": `)
		g.expr()
		g.w(", [")
		g.expr()
		g.w("]: 1, m() { return ")
		restore := g.plainKind()
		g.expr()
		restore()
		g.w("; }})")
	case 8:
		g.w(g.ref(), "(")
		g.expr()
		g.w(")")
	case 9:
		g.w(g.ref(), []string{".x", "?.y", ".length", "[0]"}[g.choose(4)])
	case 10:
		g.w(g.ref(), "`a${")
		g.expr()
		g.w("}\\u00e9`")
	case 11:
		defer g.plainKind()()
		g.w("((", g.freshVar(), ") => ")
		g.expr()
		g.w(")")
	case 12:
		defer g.plainKind()()
		g.w("(function (")
		g.params()
		g.w(") {")
		g.stmts(2)
		g.w("})")
	case 13:
		defer g.plainKind()()
		g.w("(class { static s = ")
		g.expr()
		g.w("; m(a) { return a + ")
		g.expr()
		g.w("; } })")
	case 14:
		switch g.kind {
		case 1, 3:
			g.w("(yield ")
			g.expr()
			g.w(")")
		case 2:
			g.w("(await ")
			g.expr()
			g.w(")")
		default:
			g.w("new Array(")
			g.expr()
			g.w(")")
		}
	default:
		g.expr()
		g.w(" ? ")
		g.expr()
		g.w(" : ")
		g.expr()
	}
}

// plainKind makes the code generated until the returned restore function
// runs belong to a plain function, where yield and await are invalid.
func (g *jsGen) plainKind() func() {
	k := g.kind
	g.kind = 0

	return func() { g.kind = k }
}

func (g *jsGen) stmts(n int) {
	for range 1 + g.choose(n) {
		g.stmt()
	}
}

func (g *jsGen) stmt() {
	if g.depth > 3 {
		g.w("void 0;")

		return
	}

	g.depth++
	defer func() { g.depth-- }()

	switch g.choose(11) {
	case 0, 1:
		g.w([]string{"var ", "let ", "const "}[g.choose(3)], g.freshVar(), " = ")
		g.expr()
		g.w(";")
	case 2:
		g.w("if (")
		g.expr()
		g.w(") {")
		g.stmts(2)
		g.w("} else {")
		g.stmts(2)
		g.w("}")
	case 3:
		i := g.freshVar()
		g.w("for (let ", i, " = 0; ", i, " < ")
		g.expr()
		g.w("; ", i, "++) {")
		g.stmts(2)
		g.w("}")
	case 4:
		g.w("lbl: while (")
		g.expr()
		g.w(") { if (")
		g.expr()
		g.w(") continue lbl; break lbl; }")
	case 5:
		g.w("return ")
		g.expr()
		g.w(";")
	case 6:
		defer g.plainKind()()
		g.w("function ", g.freshVar(), "(")
		g.params()
		g.w(") {")
		g.stmts(2)
		g.w("}")
	case 7:
		g.w("try {")
		g.stmts(2)
		g.w("} catch (", g.freshVar(), ") {")
		g.stmts(1)
		g.w("} finally { }")
	case 8:
		g.w("switch (")
		g.expr()
		g.w(") { case 1: ")
		g.stmt()
		g.w(" break; case -1: ")
		g.stmt()
		g.w(" default: }")
	case 9:
		g.w("for (const ", g.freshVar(), " of [")
		g.expr()
		g.w("]) {")
		g.stmts(1)
		g.w("}")
	default:
		g.expr()
		g.w(";")
	}
}

// params writes a parameter list mixing simple, default, destructuring
// and rest parameters; fn.length counts those before the first default
// or rest parameter.
func (g *jsGen) params() {
	defer g.plainKind()() // yield/await are not allowed in parameters
	n := g.choose(6)

	for i := range n {
		if i > 0 {
			g.w(", ")
		}

		switch g.choose(6) {
		case 0, 1, 2:
			g.w(g.freshVar())
		case 3:
			g.w(g.freshVar(), " = ")
			g.expr()
		case 4:
			g.w("{a: ", g.freshVar(), "}")
		default:
			if i == n-1 {
				g.w("...", g.freshVar())
			} else {
				g.w("[", g.freshVar(), "]")
			}
		}
	}
}

// program returns the source and its top-level function names.
func (g *jsGen) program() (string, []string) {
	var names []string

	for i := range 1 + g.choose(4) {
		g.kind = g.choose(4)
		g.vars = g.vars[:0]
		name := identStems[g.choose(len(identStems))] + "_top" + strconv.Itoa(i)
		names = append(names, name)

		g.w([]string{"function ", "function* ", "async function ", "async function* "}[g.kind], name, "(")
		g.params()
		g.w(") {")
		g.stmts(4)
		g.w("}\n")
	}

	return g.b.String(), names
}

// fuzzRT is the runtime of one fuzzing worker process, renewed now and
// then so that its heap stays small.
var (
	fuzzRT   *qngg.Runtime
	fuzzRuns int
)

func fuzzRuntime(t *testing.T) *qngg.Runtime {
	t.Helper()

	if fuzzRT != nil && fuzzRuns%1000 == 999 {
		_ = fuzzRT.Close()
		fuzzRT = nil
	}

	fuzzRuns++

	if fuzzRT == nil {
		rt, err := qngg.New()
		if err != nil {
			t.Fatalf("qngg.New: %v", err)
		}

		fuzzRT = rt
	}

	return fuzzRT
}

func FuzzDecodeCompiled(f *testing.F) {
	for _, seed := range []string{"", "\x00", "\x01\x02\x03\x04\x05\x06\x07\x08", "\xff\xfe\xfd\xfc\xfb\xfa\xf9",
		"\x03\x07\x0b\x05\x0e\x04\x0c\x02\x09\x06\x0a\x0d\x08\x01", strings.Repeat("\x05\x0c\x06\x03", 40),
		strings.Repeat("\x0a\x0e\x0b", 30)} {
		f.Add([]byte(seed))
	}

	f.Fuzz(func(t *testing.T, data []byte) { fuzzCompiledOne(t, data) })
}

// fuzzCompiledOne compiles the program generated from data, decodes it and
// compares it with QuickJS. It reports whether the program compiled.
func fuzzCompiledOne(t *testing.T, data []byte) bool {
	t.Helper()

	g := &jsGen{data: data}
	src, names := g.program()
	rt := fuzzRuntime(t)

	prog, err := rt.Compile(src, qngg.WithFilename("gen.js"))
	if err != nil {
		return false // the generator may produce invalid programs
	}

	file, err := Decode(prog.Bytes(), Limits{})
	if err != nil {
		t.Fatalf("Decode of compiled program failed: %v\n%s", err, src)
	}

	if err := checkFile(file); err != nil {
		t.Fatalf("invariant violated: %v\n%s", err, src)
	}

	checkAgainstQuickJS(t, rt, prog, file, names, src)

	return true
}

// TestGeneratedPrograms runs the FuzzDecodeCompiled check on pseudo-random
// inputs, so a plain test run exercises the oracle, and makes sure the
// generator keeps producing programs QuickJS accepts.
func TestGeneratedPrograms(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	compiled := 0

	const n = 300

	for range n {
		data := make([]byte, r.IntN(400))
		for i := range data {
			data[i] = byte(r.Uint32())
		}

		if fuzzCompiledOne(t, data) {
			compiled++
		}
	}

	if compiled < n*95/100 {
		t.Errorf("only %d of %d generated programs compiled", compiled, n)
	}
}

// checkAgainstQuickJS compares each top-level function's decoded name and
// DefinedArgCount with fn.name and fn.length as QuickJS reports them.
func checkAgainstQuickJS(t *testing.T, rt *qngg.Runtime, prog *qngg.Program, file *File, names []string, src string) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	v, err := rt.Run(ctx, prog)
	if err != nil {
		fuzzRT = nil // possibly interrupted: start afresh next time

		t.Fatalf("EvalBytecode: %v\n%s", err, src)
	}

	v.Free()

	expr := "JSON.stringify([" + strings.Join(names, ",") + "].map(f => [f.name, f.length]))"

	res, err := rt.Eval(ctx, expr, qngg.WithFilename("oracle.js"))
	if err != nil {
		t.Fatalf("oracle: %v\n%s", err, src)
	}
	defer res.Free()

	var want [][2]any
	if err := json.Unmarshal([]byte(res.String()), &want); err != nil {
		t.Fatalf("oracle result %q: %v", res.String(), err)
	}

	for i, name := range names {
		fn := topLevelFunc(file, name)
		if fn == nil {
			t.Fatalf("no decoded top-level function %q\n%s", name, src)
		}

		decoded, ok := file.AtomName(fn.Name)
		if !ok {
			t.Fatalf("function %q: name atom %s is not a name\n%s", name, file.AtomString(fn.Name), src)
		}

		got := [2]any{decoded, float64(fn.DefinedArgCount)}
		if fmt.Sprint(got) != fmt.Sprint(want[i]) {
			t.Fatalf("function %q: decoded (name, length) %v, QuickJS %v\n%s", name, got, want[i], src)
		}
	}
}

// topLevelFunc finds the declaration of name among the root's constants.
func topLevelFunc(file *File, name string) *Func {
	id, ok := file.LookupAtom(name)
	if !ok {
		return nil
	}

	var found *Func

	for _, c := range file.Root.CPool {
		if c.Kind == ConstFunc && c.Func.Name == id {
			found = c.Func // a later declaration of the same name wins
		}
	}

	return found
}
