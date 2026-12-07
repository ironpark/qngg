package unit

import (
	"slices"
	"testing"

	"github.com/ironpark/qngg/aot/internal/ir"
)

// TestBindingResolver covers the binding lattice: what is a static
// function or constant, and everything that must not be (P0-6, P1-3, P2-8).
func TestBindingResolver(t *testing.T) {
	t.Parallel()

	runCases(t, []progCase{
		{
			name: "script/true global consts fold",
			src: `const K = 3; const NEG = -2.5; const BIG = 1e300; const Z = -0; const INF = -Infinity;
			      function f(x) { return x * K + NEG }
			      function g(x) { return x / Z + BIG + INF }`,
			want: map[string]want{"f": compiled("N", ir.KindNumber), "g": compiled("N", ir.KindNumber)},
		},
		{
			name: "P0-6/let reassigned in another function",
			src: `let X = 5;
			      function setX() { X = 9 }
			      function getX() { return X }
			      function pure(x) { return x + 1 }`,
			want: map[string]want{
				"setX": skipped(SkipDynamicBinding), "getX": skipped(SkipDynamicBinding),
				"pure": compiled("N", ir.KindNumber),
			},
		},
		{
			name: "P0-6/let is never a constant, even unassigned",
			src: `let X = 5; var V = 7;
			      function getX() { return X }
			      function getV() { return V }`,
			want: map[string]want{"getX": skipped(SkipDynamicBinding), "getV": skipped(SkipDynamicBinding)},
		},
		{
			name: "P0-6/const initialized through a branch",
			src: `let c = 1;
			      const T = c ? 1 : 2;
			      const O = c || 5;
			      const A = c && 5;
			      const N = c ?? 5;
			      const E = c + 1;
			      function t() { return T }
			      function o() { return O }
			      function a() { return A }
			      function n() { return N }
			      function e() { return E }`,
			want: map[string]want{
				"t": skipped(SkipDynamicBinding), "o": skipped(SkipDynamicBinding),
				"a": skipped(SkipDynamicBinding), "n": skipped(SkipDynamicBinding),
				"e": skipped(SkipDynamicBinding),
			},
		},
		{
			name: "P0-6/block-scoped const is not a global",
			src: `let flag = 1;
			      if (flag) { const K = 1; }
			      { const J = 2; var viaVar = function () { return J } }
			      function k() { return K }
			      function ok(x) { return x }`,
			want: map[string]want{
				"k": skipped(SkipDynamicBinding), "viaVar": skipped(SkipClosureCapture),
				"ok": compiled("N", ir.KindNumber),
			},
		},
		{
			name: "P0-6/non-numeric consts are not folded",
			src: `const S = "s"; const B = true; const U = undefined; const O = {};
			      function s() { return S }
			      function b() { return B }
			      function u() { return U }
			      function o() { return O }`,
			want: map[string]want{
				"s": skipped(SkipDynamicBinding), "b": skipped(SkipDynamicBinding),
				"u": skipped(SkipDynamicBinding), "o": skipped(SkipDynamicBinding),
			},
		},
		{
			name: "P2-8/function reassigned elsewhere",
			src: `function f(x) { return x + 1 }
			      function g(x) { return f(x) * 2 }
			      function h(x) { return x }
			      function swap() { f = h }`,
			want: map[string]want{
				"f": skipped(SkipDynamicBinding), "g": skipped(SkipDynamicBinding),
				"h": compiled("N", ir.KindNumber), "swap": skipped(SkipDynamicBinding),
			},
		},
		{
			name: "P2-8/reassigned through compound and update forms",
			src: `function a(x) { return x }
			      function b(x) { return x }
			      function c(x) { return x }
			      function d(x) { return x }
			      function e(x) { return x }
			      function w() { a += 1; b++; --c; [d] = [1]; ({ e } = { e: 1 }) }`,
			want: map[string]want{
				"a": skipped(SkipDynamicBinding), "b": skipped(SkipDynamicBinding),
				"c": skipped(SkipDynamicBinding), "d": skipped(SkipDynamicBinding),
				"e": skipped(SkipDynamicBinding), "w": skipped(SkipDynamicBinding),
			},
		},
		{
			name: "P2-8/function also declared as a var or assigned at top level",
			src: `function a(x) { return x }
			      var a;
			      function b(x) { return x }
			      b = null;
			      var c = function (x) { return x };
			      let d = function (x) { return x };
			      function keep(x) { return x }`,
			want: map[string]want{
				"a": skipped(SkipDynamicBinding),
				"b": skipped(SkipDynamicBinding), "c": skipped(SkipDynamicBinding),
				"d": skipped(SkipDynamicBinding), "keep": compiled("N", ir.KindNumber),
			},
			noDiff: true, // b is null when the script has run
		},
		{
			name: "P2-8/function expression name is not exposed",
			src: `const h = function inner(x) { return x + 1 };
			      const viaH = (x) => h(x) * 2;`,
			want: map[string]want{
				"h":    compiledAs(BindGlobalLexical, "N", ir.KindNumber),
				"viaH": compiledAs(BindGlobalLexical, "N", ir.KindNumber),
			},
		},
		{
			name: "P2-8/async, generators and non-simple parameters",
			src: `async function af(x) { return x }
			      function* gf(x) { yield x }
			      async function* agf(x) { yield x }
			      const aa = async (x) => x;
			      function rest(...xs) { return 1 }
			      function def(x, y = 2) { return x + y }
			      function destr({ a }) { return a }
			      function plain(x) { return x }
			      function callsAsync(x) { return af(x) }`,
			want: map[string]want{
				"af": skipped(SkipNotNormalFunc), "gf": skipped(SkipNotNormalFunc),
				"agf": skipped(SkipNotNormalFunc), "aa": skipped(SkipNotNormalFunc),
				"rest": skipped(SkipNonSimpleParams), "def": skipped(SkipNonSimpleParams),
				"destr": skipped(SkipNonSimpleParams), "plain": compiled("N", ir.KindNumber),
				"callsAsync": skipped(SkipCalleeSkipped),
			},
		},
		{
			name: "eval makes every binding dynamic",
			src: `function a(x) { return x + 1 }
			      function b(s) { return eval(s) }`,
			want: map[string]want{"a": skipped(SkipDynamicBinding), "b": skipped(SkipDynamicBinding)},
		},
		{
			name: "shadowed and reassigned builtins",
			src: `function Math2(x) { return Math.sqrt(x) }
			      function u(x) { return x === undefined }`,
			want: map[string]want{"Math2": compiled("N", ir.KindNumber), "u": compiled("N", ir.KindBool)},
		},
		{
			name: "Math reassigned in the file",
			src: `function f(x) { return Math.sqrt(x) }
			      function g(x) { return Number.isNaN(x) }
			      function evil() { Math = { sqrt: () => 1 } }`,
			want: map[string]want{
				"f": skipped(SkipDynamicBinding), "g": compiled("N", ir.KindBool),
				"evil": skipped(SkipUnsupportedOpcode),
			},
		},
		{
			name: "Float64Array declared by the file",
			src: `var Float64Array;
			      function f(n) { return new Float64Array(n).length }
			      function g(n) { return new Int8Array(n).length }`,
			want: map[string]want{"f": skipped(SkipDynamicBinding), "g": compiled("N", ir.KindNumber)},
		},
		{
			name: "unknown globals and unsupported builtins",
			src: `function a(x) { return other(x) }
			      function b(x) { return isNaN(x) }
			      function c(x) { return Math.random() + x }
			      function d(x) { return this.y + x }
			      function e(x) { return [x].length }
			      function f(x) { return "s" + x }
			      function g(x) { globalCounter = x; return x }
			      function h(x) { return (function () { return x })() }
			      function i(x) { try { return x } catch (err) { return 0 } }`,
			want: map[string]want{
				"a": skipped(SkipDynamicBinding), "b": skipped(SkipDynamicBinding),
				"c": skipped(SkipUnsupportedOpcode), "d": skipped(SkipUnsupportedOpcode),
				"e": skipped(SkipUnsupportedOpcode), "f": skipped(SkipUnsupportedOpcode),
				"g": skipped(SkipDynamicBinding), "h": skipped(SkipUnsupportedOpcode),
				"i": skipped(SkipUnsupportedOpcode),
			},
		},
		{
			name: "callee-skipped propagates through chains and cycles",
			src: `function bad(x) { return "s" + x }
			      function c1(x) { return bad(x) }
			      function c2(x) { return c1(x) + 1 }
			      function even(n) { return n === 0 ? true : odd(n - 1) }
			      function odd(n) { return n === 0 ? false : even(n - 1) || bad(n) }
			      function good(x) { return x }`,
			want: map[string]want{
				"bad": skipped(SkipUnsupportedOpcode), "c1": skipped(SkipCalleeSkipped),
				"c2": skipped(SkipCalleeSkipped), "even": skipped(SkipCalleeSkipped),
				"odd": skipped(SkipCalleeSkipped), "good": compiled("N", ir.KindNumber),
			},
		},

		// ---- ES modules ----
		{
			name:   "esm/export names, aliases and internal helpers",
			module: true,
			src: `const K = 3;
			      function helper(x) { return x * K }
			      export function pub(x) { return helper(x) + 1 }
			      const arrow = (x) => pub(x) + 2;
			      export { arrow as renamed };
			      export default function (x) { return x + 10 }
			      export const E = (x) => x - 1;`,
			want: map[string]want{
				"helper":  compiledAs(BindInternal, "N", ir.KindNumber),
				"pub":     compiledAs(BindModuleExport, "N", ir.KindNumber),
				"renamed": compiledAs(BindModuleExport, "N", ir.KindNumber),
				"default": compiledAs(BindModuleExport, "N", ir.KindNumber),
				"E":       compiledAs(BindModuleExport, "N", ir.KindNumber),
			},
		},
		{
			name:   "esm/module let and reassigned bindings are dynamic",
			module: true,
			src: `let L = 5; const K = 2; let C = 1;
			      export function readL(x) { return x + L }
			      export function readC(x) { return x + C }
			      export function readK(x) { return x + K }
			      export function setL(x) { L = x }
			      function h(x) { return x }
			      export function callsH(x) { return h(x) }
			      export function replaceH() { h = null }
			      function nested() { return function () { C = 3 } }
			      export let fn = function (x) { return x };`,
			want: map[string]want{
				"readL": skipped(SkipDynamicBinding), "readC": skipped(SkipDynamicBinding),
				"readK": compiled("N", ir.KindNumber), "setL": skipped(SkipDynamicBinding),
				"h": skipped(SkipDynamicBinding), "callsH": skipped(SkipDynamicBinding),
				"replaceH": skipped(SkipDynamicBinding), "fn": skipped(SkipDynamicBinding),
				"nested": skipped(SkipUnsupportedOpcode),
			},
		},
		{
			name:   "esm/imports, async and block scope",
			module: true,
			src: `import { k, ext } from "dep";
			      export function usesImport(x) { return x + k }
			      export function callsImport(x) { return ext(x) }
			      export async function af(x) { return x }
			      export function ok(x) { return Math.abs(x) }
			      { const B = 1; var cap = function () { return B } }
			      export { cap };`,
			want: map[string]want{
				"usesImport": skipped(SkipDynamicBinding), "callsImport": skipped(SkipDynamicBinding),
				"af": skipped(SkipNotNormalFunc), "ok": compiledAs(BindModuleExport, "N", ir.KindNumber),
				"cap": skipped(SkipClosureCapture),
			},
		},
		{
			name:   "esm/recursion and arrays through internal helpers",
			module: true,
			src: `function fib(n) { return n < 2 ? n : fib(n - 1) + fib(n - 2) }
			      function fill(a, v) { for (let i = 0; i < a.length; i++) a[i] = v; }
			      export function run(a, n) { fill(a, fib(n)); return a.length }
			      export { fib };`,
			want: map[string]want{
				"fib":  compiledAs(BindModuleExport, "N", ir.KindNumber),
				"fill": compiledAs(BindInternal, "MN", ir.KindUndef),
				"run":  compiledAs(BindModuleExport, "MN", ir.KindNumber),
			},
		},
	})
}

// TestSkippedOrderAndNames checks that every candidate that is not compiled
// is reported once, in source order, and that functions that are not
// top-level candidates are not reported at all.
func TestSkippedOrderAndNames(t *testing.T) {
	t.Parallel()

	p := compileJS(t, `
		function first(x) { return "a" + x }
		const second = async (x) => x;
		function good(x) { return x }
		function dup(x) { return 1 }
		function dup(x) { return 2 }
		function dup(x) { return 3 }
		let third = function named(x) { return x };
		function outer(x) { return [1].map(function cb(y) { return y }) }
		(function iife() { return 1 })();
		class C { m(x) { return x } }
	`, false, Options{})

	var names []string
	for _, s := range p.res.Skipped {
		names = append(names, s.Name)
	}

	if want := []string{"first", "second", "dup", "third", "outer"}; !slices.Equal(names, want) {
		t.Errorf("Skipped = %v, want %v", names, want)
	}

	if len(p.res.Funcs) != 1 || p.res.Funcs[0].Name != "good" {
		t.Errorf("compiled functions = %+v, want only good", p.res.Funcs)
	}

	for _, s := range p.res.Skipped {
		if s.Detail == "" {
			t.Errorf("skip %s has no detail", s.Name)
		}

		if s.Name == "first" && (s.Code != SkipUnsupportedOpcode || s.PC < 0) {
			t.Errorf("first: code %d pc %d, want an unsupported opcode with its pc", s.Code, s.PC)
		}

		if s.Name == "dup" && (s.Code != SkipDynamicBinding || s.PC != -1) {
			t.Errorf("dup: code %d pc %d, want a whole-function dynamic binding", s.Code, s.PC)
		}
	}
}

// TestDeps checks the transitive dependency summaries, memory use and the
// bytecode-derived metadata.
func TestDeps(t *testing.T) {
	t.Parallel()

	p := compileJS(t, `
		const K = 3, J = -1;
		function leaf(x) { return Math.sqrt(x) * K + Math.PI }
		function mid(x) { return leaf(x) + (Number.isFinite(x) ? Number.EPSILON : J) }
		function top(x, unused, y) { return mid(x) + y }
		function rec(n) { return n <= 0 ? 0 : rec(n - 1) + 1 }
		function ping(n) { return n <= 0 ? 0 : pong(n - 1) }
		function pong(n) { return n <= 0 ? 1 : ping(n - 1) }
		function alloc(n) { return new Int16Array(n).length }
		function usesAlloc(n) { return alloc(n) + 1 }
		function arr(a) { return a.length }
		const lex = (x) => leaf(x) + 1;
		function viaLex(x) { return lex(x) }
		function pure(x) { return x + 1 }
	`, false, Options{})

	type deps struct {
		funcs, globals, math, number []string
		consts                       []ConstDep
		mem                          bool
		arity                        int
	}

	wants := map[string]deps{
		"leaf": {globals: []string{"Math"}, math: []string{"PI", "sqrt"}, consts: []ConstDep{{"K", 3}}, arity: 1},
		"mid": {
			funcs: []string{"leaf"}, globals: []string{"Math", "Number"}, math: []string{"PI", "sqrt"},
			number: []string{"EPSILON", "isFinite"}, consts: []ConstDep{{"J", -1}, {"K", 3}}, arity: 1,
		},
		"top": {
			funcs: []string{"leaf", "mid"}, globals: []string{"Math", "Number"}, math: []string{"PI", "sqrt"},
			number: []string{"EPSILON", "isFinite"}, consts: []ConstDep{{"J", -1}, {"K", 3}}, arity: 3,
		},
		"rec":       {funcs: []string{"rec"}, arity: 1},
		"ping":      {funcs: []string{"ping", "pong"}, arity: 1},
		"pong":      {funcs: []string{"ping", "pong"}, arity: 1},
		"alloc":     {globals: []string{"Int16Array"}, mem: true, arity: 1},
		"usesAlloc": {funcs: []string{"alloc"}, globals: []string{"Int16Array"}, mem: true, arity: 1},
		"arr":       {mem: true, arity: 1},
		"lex": {
			funcs: []string{"leaf"}, globals: []string{"Math"}, math: []string{"PI", "sqrt"},
			consts: []ConstDep{{"K", 3}}, arity: 1,
		},
		// lex is a global lexical binding: calling it is not a Funcs dependency.
		"viaLex": {
			funcs: []string{"leaf"}, globals: []string{"Math"}, math: []string{"PI", "sqrt"},
			consts: []ConstDep{{"K", 3}}, arity: 1,
		},
		"pure": {arity: 1},
	}

	if len(p.res.Funcs) != len(wants) {
		t.Fatalf("%d functions compiled, want %d\n%s", len(p.res.Funcs), len(wants), p.irText())
	}

	for name, w := range wants {
		m, ok := p.meta(name)
		if !ok {
			t.Errorf("%s: not compiled", name)

			continue
		}

		d := m.Deps
		if !slices.Equal(d.Funcs, w.funcs) || !slices.Equal(d.Globals, w.globals) ||
			!slices.Equal(d.MathProps, w.math) || !slices.Equal(d.NumberProps, w.number) ||
			!slices.Equal(d.Consts, w.consts) {
			t.Errorf("%s: deps %+v, want %+v", name, d, w)
		}

		if m.UsesMemory != w.mem {
			t.Errorf("%s: UsesMemory = %v, want %v", name, m.UsesMemory, w.mem)
		}

		if m.DefinedArgCount != w.arity || len(m.Params) != w.arity {
			t.Errorf("%s: DefinedArgCount %d, %d params, want %d", name, m.DefinedArgCount, len(m.Params), w.arity)
		}

		if m.DebugName == "" {
			t.Errorf("%s: empty DebugName", name)
		}
	}

	if m, _ := p.meta("top"); paramString(m.Params) != "NIN" {
		t.Errorf("top: params %s, want NIN", paramString(m.Params))
	}

	p.diffAll()
}
