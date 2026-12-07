package unit

import (
	"testing"

	"github.com/ironpark/qngg/aot/internal/ir"
)

// TestReviewReproductions turns every reproduction of the design review
// (docs/aot-design-review.md) that concerns the middle end into a case with
// its exact compile outcome and, when compiled, a differential run.
func TestReviewReproductions(t *testing.T) {
	t.Parallel()

	runCases(t, []progCase{
		// ---- P0-1: JS types and calling convention ----
		{
			name: "P0-1/boolean result keeps its type",
			src:  `function isPos(x) { return x > 0 }`,
			want: map[string]want{"isPos": compiledAs(BindGlobalFunc, "N", ir.KindBool)},
		},
		{
			name: "P0-1/number or undefined is a mixed return",
			src:  `function f(x) { if (x > 0) return 1 }`,
			want: map[string]want{"f": skipped(SkipMixedReturn)},
		},
		{
			name: "P0-1/all paths undefined",
			src:  `function f(a, x) { if (x > 0) { a[0] = x; return } a[1] = x }`,
			want: map[string]want{"f": compiled("MN", ir.KindUndef)},
		},
		{
			name: "P0-1/add keeps two number parameters",
			src:  `function add(a, b) { return a + b }`,
			want: map[string]want{"add": compiled("NN", ir.KindNumber)},
		},
		{
			name: "P0-1/boolean never strictly equals a number",
			src: `function f(x) { return (x > 0) === 1 }
			      function g(x) { return (x > 0) !== 1 }
			      function h(x) { return (x > 0) == 1 }
			      function k(x) { return (x > 0) + 1 }
			      function b(x, y) { return (x > 0) === (y > 0) }`,
			want: map[string]want{
				"f": compiled("N", ir.KindBool), "g": compiled("N", ir.KindBool),
				"h": compiled("N", ir.KindBool), "k": compiled("N", ir.KindNumber),
				"b": compiled("NN", ir.KindBool),
			},
		},
		{
			name: "P0-1/missing argument in an internal call",
			src: `function add(a, b) { return a + b }
			      function one(x) { return add(x) }
			      function extra(x) { return add(x, 2, x * 3) }
			      function unused(a, b) { return a }
			      function callsUnused(x) { return unused(x) }`,
			want: map[string]want{
				"add": compiled("NN", ir.KindNumber), "one": skipped(SkipTypeConflict),
				"extra": compiled("N", ir.KindNumber), "unused": compiled("NI", ir.KindNumber),
				"callsUnused": compiled("N", ir.KindNumber),
			},
		},

		// ---- P0-2: typed-array identity at a merge ----
		{
			name: "P0-2/pick merges two arrays",
			src: `function pick(a, b, flag) {
			        const n = a.length + b.length; const c = flag ? a : b; return c[0];
			      }`,
			want: map[string]want{"pick": compiled("AAN", ir.KindNumber)},
		},

		// ---- P0-3: temporaries and argument evaluation order ----
		{
			name: "P0-3/two allocations as arguments",
			src: `function len2(a, b) { return a.length * 100 + b.length }
			      function t() { return len2(new Float64Array(3), new Float64Array(5)) }`,
			want: map[string]want{"len2": compiled("AA", ir.KindNumber), "t": compiled("", ir.KindNumber)},
		},
		{
			name: "P0-3/argument reassigned while evaluating the next one",
			src: `function g(a, b) { return a.length * 100 + b.length }
			      function f(a, b) { return g(a, (a = b)) }
			      function n(a, b) { return g2(a, (a = b)) }
			      function g2(x, y) { return x * 100 + y }`,
			want: map[string]want{
				"g": compiled("AA", ir.KindNumber), "f": compiled("AA", ir.KindNumber),
				"n": compiled("NN", ir.KindNumber), "g2": compiled("NN", ir.KindNumber),
			},
		},

		// ---- P0-4: a slot that changes type ----
		{
			name: "P0-4/number then array in one local",
			src: `function conf(n) {
			        let x = n; let z = 100;
			        if (x + 1 > 50) return 7;
			        x = new Float64Array(2);
			        return x.length;
			      }`,
			want: map[string]want{"conf": compiled("N", ir.KindNumber)},
		},
		{
			name: "P0-4/assignment to a parameter in an expression",
			src: `function sa(a, x) { return (a = x) + 1 }
			      function sb(a, x) { var n = a.length; return (a = x) + n }
			      function sc(a, x) { var n = a.length; a = x; return a + n }`,
			want: map[string]want{
				"sa": compiled("IN", ir.KindNumber), "sb": compiled("AN", ir.KindNumber),
				"sc": compiled("AN", ir.KindNumber),
			},
		},
		{
			name: "P0-4/number and array merge in one variable",
			src: `function m(a, c) { var x = 1; if (c) x = a; return x.length }
			      function ok(a, b, c) { var x = a; if (c) x = b; return x.length }`,
			want: map[string]want{"m": skipped(SkipTypeConflict), "ok": compiled("AAN", ir.KindNumber)},
		},

		// ---- P0-5: mixed-type stack shuffles ----
		{
			name: "P0-5/element updates shuffle arrays and numbers",
			src: `function postInc(a, i) { return a[i]++ }
			      function preDec(a, i) { return --a[i] }
			      function compound(a, i, x) { a[i] += x; a[i] *= 2; return a[i] }
			      function chain(a, i, v) { a[i + 1] = a[i] = v; return a[i] + a[i + 1] }
			      function assignValue(a, v) { return a[0] = v }
			      function swap(a, i, j) { const t = a[i]; a[i] = a[j]; a[j] = t }
			      function nested(a, i) { return a[a[i]] = a[i] + (a[i + 1] = i) }`,
			want: map[string]want{
				"postInc": compiled("MN", ir.KindNumber), "preDec": compiled("MN", ir.KindNumber),
				"compound": compiled("MNN", ir.KindNumber), "chain": compiled("MNN", ir.KindNumber),
				"assignValue": compiled("MN", ir.KindNumber), "swap": compiled("MNN", ir.KindUndef),
				"nested": compiled("MN", ir.KindNumber),
			},
		},

		// ---- P0-7: aliases and interprocedural writes ----
		{
			name: "P0-7/local alias, callee write, aliased arguments",
			src: `function g(a) { const b = a; b[0] = 9; return a.length }
			      function fill(a, v) { for (let i = 0; i < a.length; i++) a[i] = v }
			      function fillTwice(a) { fill(a, 1); return a.length }
			      function f(a, b) { a[0] = 7; return b[0] }
			      function ro(a) { return a.length }
			      function viaPhi(a, b, c) { const t = c ? a : b; t[0] = 1; return ro(a) }
			      function onlyFirst(a, b) { fill(a, 2); return ro(b) }
			      function local(n) { const t = new Float64Array(4); t[0] = n; return t[0] }`,
			want: map[string]want{
				"g": compiled("M", ir.KindNumber), "fill": compiled("MN", ir.KindUndef),
				"fillTwice": compiled("M", ir.KindNumber), "f": compiled("MA", ir.KindNumber),
				"ro": compiled("A", ir.KindNumber), "viaPhi": compiled("MMN", ir.KindNumber),
				"onlyFirst": compiled("MA", ir.KindNumber), "local": compiled("N", ir.KindNumber),
			},
		},

		// ---- P1-3: names that used to collide, and duplicates ----
		{
			name: "P1-3/memory and __heap are ordinary names",
			src: `function memory(x) { return x + 1 }
			      function __heap(x) { return memory(x) * 2 }`,
			want: map[string]want{"memory": compiled("N", ir.KindNumber), "__heap": compiled("N", ir.KindNumber)},
		},
		{
			name: "P1-3/triple declaration next to a healthy function",
			src: `function dup(a) { return 1 }
			      function healthy(x) { return x * 2 }
			      function dup(a) { return 2 }
			      function dup(a) { return 3 }
			      function user(x) { return dup(x) + 1 }`,
			want: map[string]want{
				"dup": skipped(SkipDynamicBinding), "healthy": compiled("N", ir.KindNumber),
				"user": skipped(SkipDynamicBinding),
			},
		},

		// ---- P2-5: uninitialized var, TDZ, undefined ----
		{
			name: "P2-5/uninitialized var accumulator",
			src:  `function f(n) { var s; for (var i = 0; i < n; i++) s += i; return s }`,
			want: map[string]want{"f": skipped(SkipTypeConflict)},
		},
		{
			name: "P2-5/conditionally assigned var",
			src: `function f(c) { var x; if (c) x = 1; return x }
			      function never() { var x; if (0) x = 1; return x }
			      function init(c) { var x = 2; if (c) x = 1; return x }`,
			want: map[string]want{
				"f": skipped(SkipTypeConflict), "never": compiled("", ir.KindUndef),
				"init": compiled("N", ir.KindNumber),
			},
		},
		{
			name: "P2-5/var declared first and assigned in nested loops",
			src: `function f(a, n) {
			        var i, j, t, s = 0;
			        for (i = 0; i < n; i++) { for (j = 0; j < n; j++) { t = a[j] * i; s += t } }
			        return s
			      }`,
			want: map[string]want{"f": compiled("AN", ir.KindNumber)},
		},
		{
			name: "P2-5/TDZ read throws ReferenceError",
			src: `function tdz() { const q = z; let z = 1; return q }
			      function tdzWrite() { z = 2; let z = 1; return z }
			      function fine(x) { let z = x; return z }`,
			want: map[string]want{
				"tdz": compiled("", ir.KindNumber), "tdzWrite": compiled("", ir.KindNumber),
				"fine": compiled("N", ir.KindNumber),
			},
		},
		{
			name: "P2-5/undefined comparisons",
			src: `function uu() { return undefined === undefined }
			      function un(x) { return x === undefined }
			      function vu(x) { return void 0 === x }
			      function nn(x) { return x == null }
			      function ne(x) { return x != undefined }
			      function ty(x) { return typeof x === "number" }
			      function tu(x) { return typeof x === "undefined" }
			      function ub(x) { return (x > 1) === undefined }
			      function nb(x) { var u; return u == null }
			      function ua(x) { var u; return u + x }`,
			want: map[string]want{
				"uu": compiled("", ir.KindBool), "un": compiled("N", ir.KindBool),
				"vu": compiled("N", ir.KindBool), "nn": compiled("N", ir.KindBool),
				"ne": compiled("N", ir.KindBool), "ty": compiled("N", ir.KindBool),
				"tu": compiled("N", ir.KindBool), "ub": compiled("N", ir.KindBool),
				"nb": compiled("I", ir.KindBool), "ua": compiled("N", ir.KindNumber),
			},
		},

		// ---- P2-6 / NEW-1: typed-array indexes and out-of-bounds reads ----
		{
			name: "P2-6/non-integer and negative indexes",
			src: `function rd(a, i) { return a[i] + 1 }
			      function wr(a, i, v) { a[i] = v; return a.length }
			      function rdNaN(a) { return a[NaN] + a[-0.5] + a[1.5] }
			      function neg(n) { return new Float64Array(n).length }
			      function negLit() { return new Float64Array(-1).length }`,
			want: map[string]want{
				"rd": compiled("AN", ir.KindNumber), "wr": compiled("MNN", ir.KindNumber),
				"rdNaN": compiled("A", ir.KindNumber), "neg": compiled("N", ir.KindNumber),
				"negLit": compiled("", ir.KindNumber),
			},
		},
		{
			name: "NEW-1/out-of-bounds read is undefined, not NaN",
			src: `function ret(a) { return a[5] }
			      function eq(a) { return a[5] === undefined }
			      function plus(a) { return a[5] + 1 }
			      function loose(a, i) { return a[i] == null }
			      function ty(a, i) { return typeof a[i] === "undefined" }
			      function coalesce(a, i) { return a[i] ?? 7 }
			      function viaLoop(a, n) { let x = a[5]; for (let i = 0; i < n; i++) {} return x === undefined }
			      function viaPhi(a, c) { let x = a[5]; if (c) x = 1; return x === undefined }
			      function isNaNOf(a, i) { return Number.isNaN(a[i]) }
			      function cond(a, i) { return a[i] ? 1 : 2 }
			      function store(a, b, i) { b[0] = a[i]; return b[0] }
			      function passed(a, i) { return id(a[i]) }
			      function id(x) { return x }`,
			want: map[string]want{
				"ret": compiled("A", ir.KindNumber), "eq": compiled("A", ir.KindBool),
				"plus": compiled("A", ir.KindNumber), "loose": compiled("AN", ir.KindBool),
				"ty": compiled("AN", ir.KindBool), "coalesce": compiled("AN", ir.KindNumber),
				"viaLoop": compiled("AN", ir.KindBool), "viaPhi": compiled("AN", ir.KindBool),
				"isNaNOf": compiled("AN", ir.KindBool), "cond": compiled("AN", ir.KindNumber),
				"store": compiled("AMN", ir.KindNumber), "passed": compiled("AN", ir.KindNumber),
				"id": compiled("N", ir.KindNumber),
			},
		},

		// ---- P3-1: inference reach and supported surface ----
		{
			name: "P3-1/parameter kinds beyond fixed windows",
			src: `function next(a, i) { return a[i + 1] }
			      function last(a, n) { return a[n - 1] }
			      function alias(a) { const b = a; return b[0] }
			      function sum(a) { let s = 0; for (let i = 0; i < a.length; i++) s += a[i]; return s }
			      function wrapper(a) { return sum(a) }
			      function wrapper2(a, k) { return wrapper(a) * k }
			      const arrow = (a, i) => a[i] * 2;
			      const anon = function (x) { return x + 1 };`,
			want: map[string]want{
				"next": compiled("AN", ir.KindNumber), "last": compiled("AN", ir.KindNumber),
				"alias": compiled("A", ir.KindNumber), "sum": compiled("A", ir.KindNumber),
				"wrapper": compiled("A", ir.KindNumber), "wrapper2": compiled("AN", ir.KindNumber),
				"arrow": compiledAs(BindGlobalLexical, "AN", ir.KindNumber),
				"anon":  compiledAs(BindGlobalLexical, "N", ir.KindNumber),
			},
		},
		{
			name: "P3-1/extended builtins",
			src: `function mm(x, y, z) { return Math.min(x, y, z) + Math.max(x, y, z, 1) }
			      function one(x) { return Math.min(x) + Math.max() }
			      function nan(x) { return Number.isNaN(x) }
			      function fin(x) { return Number.isFinite(x) ? 1 : 0 }
			      function rnd(x) { return Math.round(x) + Math.trunc(x) + Math.sign(x) + Math.fround(x) }
			      function bits(x, y) { return Math.imul(x, y) + Math.clz32(x) + (x | 0) + (y >>> 0) + (~x >> 1) }
			      function mod(x, y) { return x % y }
			      function consts(x) { return x * Math.PI + Number.EPSILON + Number.MAX_SAFE_INTEGER }
			      function sq(x) { return x ** 2 + Math.sqrt(Math.abs(x)) + Math.floor(x) + Math.ceil(x) }`,
			want: map[string]want{
				"mm": compiled("NNN", ir.KindNumber), "one": compiled("N", ir.KindNumber),
				"nan": compiled("N", ir.KindBool), "fin": compiled("N", ir.KindNumber),
				"rnd": compiled("N", ir.KindNumber), "bits": compiled("NN", ir.KindNumber),
				"mod": compiled("NN", ir.KindNumber), "consts": compiled("N", ir.KindNumber),
				"sq": compiled("N", ir.KindNumber),
			},
		},
		{
			name: "P3-1/all nine typed-array kinds",
			src: `function i8(x) { const a = new Int8Array(2); a[0] = x; return a[0] }
			      function u8(x) { const a = new Uint8Array(2); a[0] = x; return a[0] }
			      function c8(x) { const a = new Uint8ClampedArray(2); a[0] = x; return a[0] }
			      function i16(x) { const a = new Int16Array(2); a[0] = x; return a[0] }
			      function u16(x) { const a = new Uint16Array(2); a[0] = x; return a[0] }
			      function i32(x) { const a = new Int32Array(2); a[0] = x; return a[0] }
			      function u32(x) { const a = new Uint32Array(2); a[0] = x; return a[0] }
			      function f32(x) { const a = new Float32Array(2); a[0] = x; return a[0] }
			      function f64(x) { const a = new Float64Array(2); a[0] = x; return a[0] + a.length }
			      function empty() { return new Float64Array().length }`,
			want: map[string]want{
				"i8": compiled("N", ir.KindNumber), "u8": compiled("N", ir.KindNumber),
				"c8": compiled("N", ir.KindNumber), "i16": compiled("N", ir.KindNumber),
				"u16": compiled("N", ir.KindNumber), "i32": compiled("N", ir.KindNumber),
				"u32": compiled("N", ir.KindNumber), "f32": compiled("N", ir.KindNumber),
				"f64": compiled("N", ir.KindNumber), "empty": compiled("", ir.KindNumber),
			},
		},
		{
			name: "P3-1/transcendentals within 2 ULP",
			src: `function tr(x) { return Math.sin(x) + Math.exp(x) + Math.tan(x) + Math.pow(x, 1.5) }
			      function lg(x, y) { return Math.log(x) + Math.atan2(x, y) + Math.hypot(x, y) + Math.cbrt(y) }`,
			want: map[string]want{"tr": compiled("N", ir.KindNumber), "lg": compiled("NN", ir.KindNumber)},
		},
		{
			name: "P3-1/general power",
			src:  `function pw(x, y) { return x ** y }`,
			want: map[string]want{"pw": compiled("NN", ir.KindNumber)},
		},
		{
			name: "P3-1/strict transcendentals skip only inexact math",
			opts: Options{StrictTranscendentals: true},
			src: `function tr(x) { return Math.sin(x) }
			      function caller(x) { return tr(x) + 1 }
			      function pw(x, y) { return x ** y }
			      function sq(x) { return x ** 2 + Math.pow(x, 1) + x ** 0 }
			      function exact(x) { return Math.sqrt(x) + Math.round(x) }`,
			want: map[string]want{
				"tr": skipped(SkipTranscendentalStrict), "caller": skipped(SkipCalleeSkipped),
				"pw": skipped(SkipTranscendentalStrict), "sq": compiled("N", ir.KindNumber),
				"exact": compiled("N", ir.KindNumber),
			},
		},
	})
}
