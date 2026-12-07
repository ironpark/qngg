package unit

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
)

// jsGen generates random numeric JavaScript functions: straight-line
// arithmetic, mixed number/boolean/undefined expressions, branches, bounded
// loops, typed-array reads and writes (often out of bounds or with
// fractional indexes), local allocations and calls to earlier functions.
// Every loop is bounded by a small constant or an array length, so both
// QuickJS and the reference interpreter terminate on any argument.
type jsGen struct {
	rng    *rand.Rand
	sb     strings.Builder
	nums   []string // number variables in scope
	arrs   []string // array variables in scope
	funcs  []genFunc
	nextID int
	depth  int
	loops  int

	readOnly map[string]bool // consts and loop counters
}

type genFunc struct {
	name        string
	nums, arrs  int
	returnsBool bool
}

func (g *jsGen) pick(xs ...string) string { return xs[g.rng.IntN(len(xs))] }

func (g *jsGen) chance(p float64) bool { return g.rng.Float64() < p }

func (g *jsGen) fresh(prefix string) string {
	g.nextID++

	return fmt.Sprintf("%s%d", prefix, g.nextID)
}

func (g *jsGen) literal() string {
	return g.pick("0", "1", "2", "3", "7", "-1", "0.5", "-0", "1.5", "255", "65536", "4294967296",
		"1e21", "NaN", "Infinity", "-Infinity", "0.1", "2147483647", "-2147483648", "1e-7")
}

func (g *jsGen) numVar() string {
	if len(g.nums) == 0 {
		return g.literal()
	}

	return g.nums[g.rng.IntN(len(g.nums))]
}

func (g *jsGen) arr() string { return g.arrs[g.rng.IntN(len(g.arrs))] }

// index generates an index expression: mostly small integers and loop
// counters, sometimes arbitrary numbers.
func (g *jsGen) index() string {
	switch g.rng.IntN(8) {
	case 0:
		return g.num()
	case 1:
		return g.numVar() + " + 1"
	case 2:
		return g.numVar() + " - 1"
	case 3, 4:
		return g.pick("0", "1", "2", "5", "-1", "0.5", "8")
	default:
		return g.numVar()
	}
}

// num generates an expression that evaluates to a number.
func (g *jsGen) num() string {
	g.depth++
	defer func() { g.depth-- }()

	if g.depth > 4 {
		return g.pick(g.numVar(), g.literal())
	}

	switch g.rng.IntN(20) {
	case 0, 1, 2:
		return g.numVar()
	case 3:
		return g.literal()
	case 4, 5, 6:
		return "(" + g.num() + " " + g.pick("+", "-", "*", "/", "%") + " " + g.num() + ")"
	case 7:
		return "(" + g.num() + " " + g.pick("&", "|", "^", "<<", ">>", ">>>") + " " + g.num() + ")"
	case 8:
		return g.pick("-", "~", "+") + "(" + g.num() + ")"
	case 9:
		return "Math." + g.pick("sqrt", "floor", "ceil", "trunc", "abs", "round", "sign", "fround", "clz32") +
			"(" + g.num() + ")"
	case 10:
		return "Math." + g.pick("min", "max", "imul") + "(" + g.num() + ", " + g.num() + ")"
	case 11:
		return "(" + g.cond() + " ? " + g.num() + " : " + g.num() + ")"
	case 12:
		return "(" + g.num() + " " + g.pick("||", "&&", "??") + " " + g.num() + ")"
	case 13:
		return "((" + g.cond() + ") " + g.pick("+", "*", "-", "|") + " " + g.num() + ")"
	case 14, 15:
		if len(g.arrs) > 0 {
			return g.arr() + "[" + g.index() + "]"
		}
	case 16:
		if len(g.arrs) > 0 {
			return g.arr() + ".length"
		}
	case 17:
		if call := g.call(false); call != "" {
			return call
		}
	}

	return g.numVar()
}

// cond generates an expression used as a condition (mostly booleans).
func (g *jsGen) cond() string {
	g.depth++
	defer func() { g.depth-- }()

	if g.depth > 4 {
		return g.numVar() + " < " + g.literal()
	}

	switch g.rng.IntN(14) {
	case 0, 1, 2, 3:
		return g.num() + " " + g.pick("<", "<=", ">", ">=") + " " + g.num()
	case 4, 5:
		return g.num() + " " + g.pick("===", "!==", "==", "!=") + " " + g.num()
	case 6:
		return "!(" + g.cond() + ")"
	case 7:
		return "(" + g.cond() + " " + g.pick("&&", "||") + " " + g.cond() + ")"
	case 8:
		return "Number." + g.pick("isNaN", "isFinite") + "(" + g.num() + ")"
	case 9:
		return g.num() // truthiness
	case 10:
		return g.num() + " " + g.pick("===", "!==", "==", "!=") + " " + g.pick("undefined", "null", "void 0")
	case 11:
		return "typeof " + g.numVar() + " " + g.pick("===", "!==") + " " + g.pick(`"number"`, `"undefined"`)
	case 12:
		return "(" + g.cond() + ") " + g.pick("===", "!==", "==") + " (" + g.cond() + ")"
	default:
		if call := g.call(true); call != "" {
			return call
		}

		return g.numVar() + " > 0"
	}
}

// call generates a call to an earlier function of the wanted result kind.
func (g *jsGen) call(wantBool bool) string {
	var fits []genFunc

	for _, f := range g.funcs {
		if f.returnsBool == wantBool && (f.arrs == 0 || len(g.arrs) > 0) {
			fits = append(fits, f)
		}
	}

	if len(fits) == 0 {
		return ""
	}

	f := fits[g.rng.IntN(len(fits))]

	var args []string
	for range f.arrs {
		args = append(args, g.arr())
	}

	for range f.nums {
		args = append(args, g.num())
	}

	return f.name + "(" + strings.Join(args, ", ") + ")"
}

func (g *jsGen) line(indent int, format string, args ...any) {
	g.sb.WriteString(strings.Repeat("  ", indent))
	fmt.Fprintf(&g.sb, format, args...)
	g.sb.WriteByte('\n')
}

// block generates n statements in a new scope.
func (g *jsGen) block(indent, n int) {
	nums, arrs := len(g.nums), len(g.arrs)

	for range n {
		g.stmt(indent)
	}

	g.nums, g.arrs = g.nums[:nums], g.arrs[:arrs]
}

func (g *jsGen) stmt(indent int) {
	switch g.rng.IntN(16) {
	case 0, 1, 2:
		v, kw := g.fresh("v"), g.pick("let", "let", "var", "const")
		g.line(indent, "%s %s = %s;", kw, v, g.num())
		g.readOnly[v] = kw == "const"
		g.nums = append(g.nums, v)
	case 3, 4:
		if v := g.assignable(); v != "" {
			g.line(indent, "%s %s %s;", v, g.pick("=", "+=", "-=", "*=", "|=", ">>>="), g.num())
		}
	case 5:
		if v := g.assignable(); v != "" {
			g.line(indent, "%s%s;", v, g.pick("++", "--"))
		}
	case 6, 7:
		if len(g.arrs) > 0 {
			g.line(indent, "%s[%s] %s %s;", g.arr(), g.index(), g.pick("=", "=", "+=", "*="), g.num())
		}
	case 8:
		if len(g.arrs) > 0 {
			g.line(indent, "%s[%s]%s;", g.arr(), g.index(), g.pick("++", "--"))
		}
	case 9, 10:
		g.line(indent, "if (%s) {", g.cond())
		g.block(indent+1, 1+g.rng.IntN(2))

		if g.chance(0.5) {
			g.line(indent, "} else {")
			g.block(indent+1, 1+g.rng.IntN(2))
		}

		g.line(indent, "}")
	case 11, 12:
		g.loop(indent)
	case 13:
		if g.loops == 0 { // allocate outside loops only
			a := g.fresh("t")
			g.line(indent, "const %s = new %s(%s);", a,
				g.pick("Float64Array", "Float64Array", "Int32Array", "Uint8Array", "Uint8ClampedArray",
					"Float32Array", "Int16Array", "Uint32Array", "Int8Array", "Uint16Array"),
				g.pick("0", "1", "3", "8"))
			g.arrs = append(g.arrs, a)
		}
	case 14:
		if call := g.call(g.chance(0.3)); call != "" {
			g.line(indent, "%s;", call)
		}
	default:
		v := g.fresh("u")
		g.line(indent, "var %s;", v)

		if g.chance(0.8) {
			g.line(indent, "%s = %s;", v, g.num())
		}

		g.nums = append(g.nums, v)
	}
}

// assignable returns a variable that may be assigned, or "".
func (g *jsGen) assignable() string {
	for range 4 {
		if v := g.numVar(); !g.readOnly[v] && strings.IndexAny(v[:1], "vxuc") == 0 {
			return v
		}
	}

	return ""
}

func (g *jsGen) loop(indent int) {
	if g.loops >= 2 {
		return
	}

	bound := g.pick("2", "3", "5")
	if len(g.arrs) > 0 && g.chance(0.5) {
		bound = g.arr() + ".length"
	}

	g.loops++
	i := g.fresh("i")

	nums := len(g.nums)

	switch g.rng.IntN(3) {
	case 0:
		g.line(indent, "for (let %s = 0; %s < %s; %s++) {", i, i, bound, i)
		g.nums = append(g.nums, i)
		g.loopBody(indent + 1)
		g.line(indent, "}")
	case 1:
		g.line(indent, "var %s = 0;", i)
		g.line(indent, "while (%s < %s) {", i, bound)
		g.nums = append(g.nums, i)
		g.line(indent+1, "%s++;", i)
		g.loopBody(indent + 1)
		g.line(indent, "}")
	default:
		g.line(indent, "let %s = 0;", i)
		g.line(indent, "do {")
		g.nums = append(g.nums, i)
		g.line(indent+1, "%s++;", i)
		g.loopBody(indent + 1)
		g.line(indent, "} while (%s < %s);", i, bound)
	}

	g.nums = g.nums[:nums]
	g.loops--
}

// loopBody generates statements that never assign the loop counter (the
// most recently declared number), so the loop stays bounded.
func (g *jsGen) loopBody(indent int) {
	g.readOnly[g.nums[len(g.nums)-1]] = true

	if g.chance(0.2) {
		g.line(indent, "if (%s) %s;", g.cond(), g.pick("continue", "break"))
	}

	g.block(indent, 1+g.rng.IntN(3))
}

// function generates one function and registers it for later calls.
func (g *jsGen) function(name string) {
	f := genFunc{name: name, nums: g.rng.IntN(3), arrs: g.rng.IntN(3), returnsBool: g.chance(0.25)}
	if f.nums+f.arrs == 0 {
		f.nums = 1
	}

	g.nums, g.arrs = g.nums[:0], g.arrs[:0]

	var params []string

	for i := range f.arrs {
		p := fmt.Sprintf("a%d", i)
		params = append(params, p)
		g.arrs = append(g.arrs, p)
	}

	for i := range f.nums {
		p := fmt.Sprintf("x%d", i)
		params = append(params, p)
		g.nums = append(g.nums, p)
	}

	g.line(0, "function %s(%s) {", name, strings.Join(params, ", "))

	for range 1 + g.rng.IntN(5) {
		g.stmt(1)

		if g.chance(0.08) {
			g.line(1, "if (%s) return %s;", g.cond(), g.result(f))
		}
	}

	g.line(1, "return %s;", g.result(f))
	g.line(0, "}")

	g.funcs = append(g.funcs, f)
}

func (g *jsGen) result(f genFunc) string {
	if f.returnsBool {
		return g.cond()
	}

	return g.num()
}

func genProgram(seed uint64) string {
	g := &jsGen{rng: rand.New(rand.NewPCG(seed, 0xda3e39cb94b95bdb)), readOnly: make(map[string]bool)}

	for i := range 1 + g.rng.IntN(3) {
		g.function(fmt.Sprintf("f%d", i))
	}

	return g.sb.String()
}

// TestRandomPrograms is the differential fuzz of the builder: random
// programs must either be skipped or behave exactly like QuickJS.
func TestRandomPrograms(t *testing.T) {
	t.Parallel()

	programs := 400
	if testing.Short() {
		programs = 60
	}

	var compiledFuncs, skippedFuncs, checked int

	for seed := range uint64(programs) {
		src := genProgram(seed)
		p := compileJS(t, src, false, Options{})
		stats := p.diffAll()

		compiledFuncs += len(p.res.Funcs)
		skippedFuncs += len(p.res.Skipped)
		checked += stats.compared + stats.bails

		_ = p.rt.Close()

		if t.Failed() {
			t.Fatalf("seed %d\nsource:\n%s\nIR:\n%s", seed, src, p.irText())
		}
	}

	t.Logf("%d functions compiled, %d skipped, %d calls checked", compiledFuncs, skippedFuncs, checked)

	if compiledFuncs < programs/2 {
		t.Errorf("only %d functions compiled out of %d programs: the generator no longer exercises the builder",
			compiledFuncs, programs)
	}
}
