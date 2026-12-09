package aot

import (
	"fmt"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

// regCall is one call of a regression case.
type regCall struct {
	// args builds fresh arguments; it runs once per observer, so that both
	// see the same values and the same aliasing between slices.
	args func() []Arg
	// trap, when set, is the trap the direct call must stop with; qjs is
	// then the Type QuickJS must observe ("" for any). Without a trap the
	// two observations must be equal.
	trap TrapKind
	qjs  string
	// num, when set, pins the number both sides must return.
	num *float64
}

// regCase is one row of the regression table covering soundness, resource,
// and QuickJS semantic edge cases (see docs/aot.md).
type regCase struct {
	id   string
	name string
	src  string
	cfg  Config
	mod  bool   // compile as an ES module
	fn   string // public name of the function under test
	expr string // expression naming it for QuickJS; defaults to fn
	// skip, when set, is the reason fn must not be compiled.
	skip SkipCode
	// noOracle marks a call QuickJS cannot serve as an oracle for.
	noOracle bool
	calls    []regCall
}

func nums(xs ...float64) func() []Arg {
	return func() []Arg {
		out := make([]Arg, len(xs))
		for i, x := range xs {
			out[i] = Num(x)
		}

		return out
	}
}

func numCalls(sets ...[]float64) []regCall {
	out := make([]regCall, len(sets))
	for i, s := range sets {
		out[i] = regCall{args: nums(s...)}
	}

	return out
}

var (
	inf     = math.Inf(1)
	nan     = math.NaN()
	negZero = math.Copysign(0, -1)
)

const (
	srcReturnKinds = `
function isPos(x) { return x > 0; }
function maybe(x) { if (x > 0) return 1; }
function nothing(a) { if (a > 0) return; }
function cmp(a) { return (a > 0) === 1; }
function add(a, b) { return a + b; }`
	srcPick  = `function pick(a, b, flag) { const n = a.length + b.length; const c = flag ? a : b; return c[0]; }`
	srcTemps = `
function len2(a, b) { return a.length * 100 + b.length; }
function t3() { return len2(new Float64Array(3), new Float64Array(5)); }
function g(x, y) { return x[0] * 10 + y[0]; }
function h(a, b) { return g(a, (a = b)); }`
	srcRetype = `
function conf(n) { let x = n; let z = 100; if (x + 1 > 50) return 7; x = new Float64Array(2); return x.length; }
function sa(a, x) { const n = a.length; return (a = x) + 1 + n; }
function nb(x) { return x + 1; }`
	srcStackOps = `
function inc(a, i) { a[i]++; return a[i]; }
function post(a, i) { return a[i]++ + a.length; }
function addTo(a, i, x) { a[i] += x; return a[i]; }`
	srcConsts = `
let X = 5; function setX() { X = 9; } function getX() { return X; }
const c = true; const X2 = c ? 1 : 2; function getX2() { return X2; }
var a7 = 7; const X3 = a7 || 5; function getX3() { return X3; }
if (c) { const K = 1; } function getK() { return K; }
const OK = 2.5; function getOK() { return OK * 2; }`
	srcWriteBack = `
function alias(a) { const b = a; b[0] = 9; return a.length; }
function fill(a, v) { for (let i = 0; i < a.length; i++) a[i] = v; }
function fillTwice(a) { fill(a, 1); return a.length; }
function two(a, b) { a[0] = 7; return b[0]; }
function ro(a) { let s = 0; for (let i = 0; i < a.length; i++) s += a[i]; return s; }`
	srcAlloc = `function big(n) { const a = new Float64Array(n); return a.length; }`
	srcDead  = `
function dead(x) { return x; x = x + 1; return x * 2; }
function dead2(x) { for (;;) { if (x > 3) return x; x++; } return -1; }`
	srcNames = `
function memory() { return 1; } function __heap() { return 2; } function $mem() { return 3; } function f0() { return 4; }
function d(x) { return 1; } function d(x) { return 2; } function d(x) { return 3; }
function nb(x) { return x + 1; }`
	srcLoopAlloc = `
function loopAlloc(n) {
	let s = 0;
	for (let k = 0; k < n; k++) { const t = new Uint8Array(8192); t[k & 8191] = 1; s += t[k & 8191]; }
	return s;
}`
	srcNumeric = `
function mod(a, b) { return a % b; }
function toInt(a) { return a | 0; }
function toU(a) { return a >>> 0; }
function u8(x) { const a = new Uint8Array(1); a[0] = x; return a[0]; }
function pw(a, b) { return a ** b; }
function mpow(a, b) { return Math.pow(a, b); }
function rnd(x) { return Math.round(x); }`
	srcUndef = `
function accum(n) { var s; for (var i = 0; i < n; i++) s += i; return s; }
function ux() { var x; if (0) x = 1; return x; }
function tdz(a) { if (a > 0) { return x + 1; } let x = a; return x; }
function uu() { var a; var b; return a === b; }`
	srcIndex = `
function rdn(a, i) { return a[i] + 1; }
function wr(a, i, v) { a[i] = v; return a[0] + a[1]; }
function neg(n) { const a = new Float64Array(n); return a.length; }
function nanw(a) { a[NaN] = 5; return a[0]; }`
	srcTrans = `
function tr(x) { return Math.sin(x) + Math.exp(x) + Math.tan(x) + Math.pow(x, 1.5); }
function plain(x) { return Math.sqrt(x) + Math.pow(x, 2); }`
	srcPow      = `function pw(x, y) { return x ** y; }`
	srcRec      = `function rec(n) { return n <= 0 ? 0 : 1 + rec(n - 1); }`
	srcCoverage = `
function nxt(a, i) { return a[i + 1] + a[a.length - 1]; }
function sumArr(a) { let s = 0; for (let i = 0; i < a.length; i++) s += a[i]; return s; }
function w(a) { return sumArr(a); }
const sq = (x) => x * x;
function useSq(x) { return sq(x) + 1; }
function mm(a, b, c) { return Math.max(a, b, c) - Math.min(a, b, c) + Math.min(); }
function isn(x) { return Number.isNaN(x); }
function isf(x) { return Number.isFinite(x); }
function kinds(x) {
	const h = new Float32Array(2), d = new Int16Array(2), e = new Uint16Array(2), g = new Uint32Array(2), a = new Int8Array(2);
	const c = new Uint8ClampedArray(2), i = new Int32Array(2);
	h[0] = x; d[0] = x; e[0] = x; g[0] = x; a[0] = x; c[0] = x; i[0] = x;
	return h[0] + d[0] * 3 + e[0] * 5 + g[0] * 7 + a[0] * 11 + c[0] * 13 + i[0] * 17;
}`
	srcTail = `function count(n, acc) { if (n <= 0) return acc; return count(n - 1, acc + 1); }`
	srcOOB  = `
function r5(a) { return a[5]; }
function e5(a) { return a[5] === undefined; }
function p5(a) { return a[5] + 1; }`
	srcESM = `
function sq(x) { return x * x; }
export function sumSq(a, b) { return sq(a) + sq(b); }
function tri(n) { let s = 0; for (let i = 1; i <= n; i++) s += i; return s; }
export { tri as triangle };`
	srcBindings = `
const hh = function inner(x) { return x * 2; };
async function later(x) { return x; }
function* gen(x) { yield x; }
function plainFn(x) { return x - 1; }`
)

func slices1(xs ...float64) func() []Arg {
	return func() []Arg { return []Arg{Float64s(append([]float64(nil), xs...))} }
}

var regressionTable = []regCase{
	// P0-1: return kinds survive the boundary.
	{id: "P0-1", name: "boolean result", src: srcReturnKinds, fn: "isPos", calls: numCalls([]float64{1}, []float64{-1}, []float64{nan})},
	{id: "P0-1", name: "undefined result", src: srcReturnKinds, fn: "nothing", calls: numCalls([]float64{1}, []float64{-1})},
	{id: "P0-1", name: "mixed number/undefined return is skipped", src: srcReturnKinds, fn: "maybe", skip: SkipMixedReturn},
	{id: "P0-1", name: "boolean never equals a number", src: srcReturnKinds, fn: "cmp", calls: numCalls([]float64{5}, []float64{-5})},
	{id: "P0-1", name: "NaN, infinities and -0 pass through", src: srcReturnKinds, fn: "add",
		calls: numCalls([]float64{nan, 1}, []float64{inf, 1}, []float64{inf, -inf}, []float64{negZero, negZero}, []float64{negZero, 0})},

	// P0-2: array identity across a control-flow merge.
	{id: "P0-2", name: "ternary array selection", src: srcPick, fn: "pick", calls: []regCall{
		{args: func() []Arg { return []Arg{Float64s([]float64{1}), Float64s([]float64{2}), Num(1)} }, num: new(float64(1))},
		{args: func() []Arg { return []Arg{Float64s([]float64{1}), Float64s([]float64{2}), Num(0)} }, num: new(float64(2))},
	}},

	// P0-3: temporaries and argument evaluation order.
	{id: "P0-3", name: "two allocations as arguments", src: srcTemps, fn: "t3", calls: []regCall{{args: nums(), num: new(float64(305))}}},
	{id: "P0-3", name: "argument reassigned while evaluating the next", src: srcTemps, fn: "h", calls: []regCall{
		{args: func() []Arg { return []Arg{Float64s([]float64{1}), Float64s([]float64{2})} }, num: new(float64(12))},
	}},

	// P0-4: a variable changing type.
	{id: "P0-4", name: "number then array in one local", src: srcRetype, fn: "conf",
		calls: []regCall{{args: nums(1), num: new(float64(2))}, {args: nums(60), num: new(float64(7))}}},
	{id: "P0-4", name: "array parameter reassigned to a number", src: srcRetype, fn: "sa", calls: []regCall{
		{args: func() []Arg { return []Arg{Float64s([]float64{1, 2, 3}), Num(4)} }, num: new(float64(8))},
	}},
	{id: "P0-4", name: "neighbour of retyped functions", src: srcRetype, fn: "nb", calls: numCalls([]float64{1})},

	// P0-5: mixed-type operand stack shuffles (a[i]++, a[i] += x).
	{id: "P0-5", name: "prefix update of an element", src: srcStackOps, fn: "inc", calls: []regCall{
		{args: func() []Arg { return []Arg{Float64s([]float64{1.5, 2.5}), Num(1)} }, num: new(3.5)},
	}},
	{id: "P0-5", name: "postfix update of an element", src: srcStackOps, fn: "post", calls: []regCall{
		{args: func() []Arg { return []Arg{Float64s([]float64{1.5, 2.5}), Num(0)} }, num: new(3.5)},
	}},
	{id: "P0-5", name: "compound assignment to an element", src: srcStackOps, fn: "addTo", calls: []regCall{
		{args: func() []Arg { return []Arg{Float64s([]float64{1.5, 2.5}), Num(1), Num(10)} }, num: new(12.5)},
	}},

	// P0-6: only real, unconditional constants are folded.
	{id: "P0-6", name: "let reassigned elsewhere", src: srcConsts, fn: "getX", skip: SkipDynamicBinding},
	{id: "P0-6", name: "const with a conditional initializer", src: srcConsts, fn: "getX2", skip: SkipDynamicBinding},
	{id: "P0-6", name: "const with a short-circuit initializer", src: srcConsts, fn: "getX3", skip: SkipDynamicBinding},
	{id: "P0-6", name: "block-scoped const is not a global", src: srcConsts, fn: "getK", skip: SkipDynamicBinding},
	{id: "P0-6", name: "plain const is folded", src: srcConsts, fn: "getOK", calls: []regCall{{args: nums(), num: new(float64(5))}}},

	// P0-7: write-back through aliases and callees; aliasing arguments.
	{id: "P0-7", name: "write through a local alias", src: srcWriteBack, fn: "alias", calls: []regCall{{args: slices1(1, 2, 3)}}},
	{id: "P0-7", name: "write through a callee", src: srcWriteBack, fn: "fillTwice", calls: []regCall{{args: slices1(4, 5, 6)}}},
	{id: "P0-7", name: "same slice passed twice", src: srcWriteBack, fn: "two", calls: []regCall{
		{args: func() []Arg { x := []float64{1, 2, 3}; return []Arg{Float64s(x), Float64s(x)} }, num: new(float64(7))},
	}},
	{id: "P0-7", name: "overlapping subslices", src: srcWriteBack, fn: "two", calls: []regCall{
		{args: func() []Arg { x := []float64{1, 2, 3, 4, 5, 6}; return []Arg{Float64s(x[2:6]), Float64s(x[:4])} }, num: new(float64(1))},
		{args: func() []Arg { x := []float64{1, 2, 3, 4, 5, 6}; return []Arg{Float64s(x[:4]), Float64s(x[:2])} }, num: new(float64(7))},
	}},
	{id: "P0-7", name: "distinct slices stay distinct", src: srcWriteBack, fn: "two", calls: []regCall{
		{args: func() []Arg { return []Arg{Float64s([]float64{1, 2}), Float64s([]float64{3, 4})} }, num: new(float64(3))},
		{args: func() []Arg { x := []float64{1, 2, 3, 4}; return []Arg{Float64s(x[:2]), Float64s(x[2:])} }, num: new(float64(3))},
	}},
	{id: "P0-7", name: "read-only parameter", src: srcWriteBack, fn: "ro", calls: []regCall{{args: slices1(1, 2, 3.5)}}},

	// P0-8: allocation sizes.
	{id: "P0-8", name: "length whose byte size overflows 32 bits", src: srcAlloc, fn: "big",
		calls: []regCall{{args: nums(536870913), trap: TrapRangeError, qjs: "throw:RangeError"}}},
	{id: "P0-8", name: "negative length", src: srcAlloc, fn: "big",
		calls: []regCall{{args: nums(-1), trap: TrapRangeError, qjs: "throw:RangeError"}}},
	{id: "P0-8", name: "fractional, NaN and huge lengths", src: srcAlloc, fn: "big", calls: []regCall{
		{args: nums(1.5), num: new(float64(1))},
		{args: nums(inf), trap: TrapRangeError, qjs: "throw:RangeError"},
		{args: nums(1e300), trap: TrapRangeError, qjs: "throw:RangeError"},
		{args: nums(nan), num: new(float64(0))},
		{args: nums(1000), num: new(float64(1000))},
	}},

	// P1-2: unreachable code.
	{id: "P1-2", name: "code after return", src: srcDead, fn: "dead", calls: numCalls([]float64{3})},
	{id: "P1-2", name: "unreachable loop exit", src: srcDead, fn: "dead2", calls: numCalls([]float64{1}, []float64{9})},

	// P1-3: names that used to break the whole module.
	{id: "P1-3", name: "function named memory", src: srcNames, fn: "memory", calls: []regCall{{args: nums(), num: new(float64(1))}}},
	{id: "P1-3", name: "function named __heap", src: srcNames, fn: "__heap", calls: []regCall{{args: nums(), num: new(float64(2))}}},
	{id: "P1-3", name: "function named $mem", src: srcNames, fn: "$mem", calls: []regCall{{args: nums(), num: new(float64(3))}}},
	{id: "P1-3", name: "function named f0", src: srcNames, fn: "f0", calls: []regCall{{args: nums(), num: new(float64(4))}}},
	{id: "P1-3", name: "function declared three times is skipped", src: srcNames, fn: "d", skip: SkipDynamicBinding},
	{id: "P1-3", name: "its neighbour survives", src: srcNames, fn: "nb", calls: numCalls([]float64{1})},

	// P1-4: memory budget.
	{id: "P1-4", name: "short-lived arrays in a loop", src: srcLoopAlloc, fn: "loopAlloc", calls: []regCall{{args: nums(20000), num: new(float64(20000))}}},
	{id: "P1-4", name: "allocation above the instance limit", src: srcAlloc, fn: "big",
		calls: []regCall{{args: nums(16 << 20), trap: TrapMemoryLimit}}},

	// P2-1: remainder.
	{id: "P2-1", name: "remainder", src: srcNumeric, fn: "mod", calls: numCalls(
		[]float64{5.5, inf}, []float64{-4, 2}, []float64{negZero, 5}, []float64{1e22, 7}, []float64{5, 0},
		[]float64{7, 3}, []float64{-7, 3}, []float64{7, -3}, []float64{inf, 3}, []float64{nan, 3}, []float64{5.5, 2},
		[]float64{2147483647, 2}, []float64{4294967296, 3}, []float64{0, 5})},

	// P2-2: ToInt32 / ToUint32.
	{id: "P2-2", name: "ToInt32", src: srcNumeric, fn: "toInt", calls: numCalls(
		[]float64{inf}, []float64{-inf}, []float64{nan}, []float64{1e20}, []float64{negZero}, []float64{2147483648},
		[]float64{4294967296}, []float64{-2147483649}, []float64{9223372036854775808}, []float64{-9223372036854775808},
		[]float64{1e22}, []float64{3.99}, []float64{-3.99})},
	{id: "P2-2", name: "ToUint32", src: srcNumeric, fn: "toU", calls: numCalls(
		[]float64{9223372036854775808}, []float64{-1}, []float64{inf}, []float64{nan}, []float64{4294967295}, []float64{4294967296.5}, []float64{1e20})},
	{id: "P2-2", name: "integer typed-array store", src: srcNumeric, fn: "u8", calls: numCalls(
		[]float64{inf}, []float64{-inf}, []float64{nan}, []float64{257}, []float64{-1}, []float64{1e20}, []float64{255.9})},

	// P2-3: exponentiation special cases (exact, not transcendental results).
	{id: "P2-3", name: "exponentiation operator", src: srcNumeric, fn: "pw", calls: numCalls(
		[]float64{1, nan}, []float64{-1, inf}, []float64{1, inf}, []float64{-1, -inf}, []float64{nan, 0}, []float64{2, 10},
		[]float64{0, -1}, []float64{negZero, -1}, []float64{-8, 3})},
	{id: "P2-3", name: "Math.pow", src: srcNumeric, fn: "mpow", calls: numCalls(
		[]float64{1, nan}, []float64{-1, inf}, []float64{1, inf}, []float64{nan, 0}, []float64{2, 0.5})},

	// P2-4: Math.round.
	{id: "P2-4", name: "Math.round", src: srcNumeric, fn: "rnd", calls: numCalls(
		[]float64{0.49999999999999994}, []float64{4503599627370497}, []float64{-0.5}, []float64{2.5}, []float64{-2.5},
		[]float64{negZero}, []float64{0.5}, []float64{1.5}, []float64{-0.49999999999999994}, []float64{-1.5},
		[]float64{nan}, []float64{inf}, []float64{-inf}, []float64{9007199254740991}, []float64{-0.2})},

	// P2-5: uninitialized variables, TDZ, undefined.
	{id: "P2-5", name: "uninitialized var merged with a number is skipped", src: srcUndef, fn: "accum", skip: SkipTypeConflict},
	{id: "P2-5", name: "uninitialized var returned", src: srcUndef, fn: "ux", calls: []regCall{{args: nums()}}},
	{id: "P2-5", name: "TDZ read", src: srcUndef, fn: "tdz", calls: []regCall{
		{args: nums(1), trap: TrapUninitialized, qjs: "throw:ReferenceError"},
		{args: nums(-1), num: new(float64(-1))},
	}},
	{id: "P2-5", name: "undefined === undefined", src: srcUndef, fn: "uu", calls: []regCall{{args: nums()}}},

	// P2-6: non-integer indexes and negative lengths.
	{id: "P2-6", name: "non-integer index read", src: srcIndex, fn: "rdn", calls: []regCall{
		{args: func() []Arg { return []Arg{Float64s([]float64{1, 2}), Num(1.5)} }},
		{args: func() []Arg { return []Arg{Float64s([]float64{1, 2}), Num(-0.5)} }},
		{args: func() []Arg { return []Arg{Float64s([]float64{1, 2}), Num(-1)} }},
		{args: func() []Arg { return []Arg{Float64s([]float64{1, 2}), Num(2)} }},
		{args: func() []Arg { return []Arg{Float64s([]float64{1, 2}), Num(negZero)} }, num: new(float64(2))},
		{args: func() []Arg { return []Arg{Float64s([]float64{1, 2}), Num(1)} }, num: new(float64(3))},
		{args: func() []Arg { return []Arg{Float64s([]float64{1, 2}), Num(4294967296)} }},
	}},
	{id: "P2-6", name: "non-integer index write is ignored", src: srcIndex, fn: "wr", calls: []regCall{
		{args: func() []Arg { return []Arg{Float64s([]float64{1, 2}), Num(1.5), Num(9)} }, num: new(float64(3))},
		{args: func() []Arg { return []Arg{Float64s([]float64{1, 2}), Num(-0.5), Num(9)} }, num: new(float64(3))},
		{args: func() []Arg { return []Arg{Float64s([]float64{1, 2}), Num(2), Num(9)} }, num: new(float64(3))},
		{args: func() []Arg { return []Arg{Float64s([]float64{1, 2}), Num(1), Num(9)} }, num: new(float64(10))},
	}},
	{id: "P2-6", name: "NaN index bails out", src: srcIndex, fn: "nanw", calls: []regCall{
		// QuickJS-NG stores a["NaN"] as an ordinary property; compiled
		// code cannot, so it bails and leaves the slice untouched.
		{args: slices1(1, 2), trap: TrapOutOfBounds, qjs: "number"},
	}},
	{id: "P2-6", name: "NaN index read bails out", src: srcIndex, fn: "rdn", calls: []regCall{
		{args: func() []Arg { return []Arg{Float64s([]float64{1, 2}), Num(nan)} }, trap: TrapOutOfBounds, qjs: "number"},
	}},
	{id: "P2-6", name: "negative length", src: srcIndex, fn: "neg", calls: []regCall{
		{args: nums(-1), trap: TrapRangeError, qjs: "throw:RangeError"},
		{args: nums(-0.5), num: new(float64(0))},
		{args: nums(3), num: new(float64(3))},
	}},

	// P2-9: transcendentals and stack overflow.
	{id: "P2-9", name: "transcendentals are bit-exact", src: srcTrans, fn: "tr",
		calls: numCalls([]float64{0.5}, []float64{1}, []float64{2.25}, []float64{10}, []float64{0}, []float64{nan},
			[]float64{math.Pi}, []float64{2 * math.Pi}, []float64{1 << 63}, []float64{1e22}, []float64{-0.75})},
	{id: "P2-9", name: "general power is bit-exact", src: srcPow, fn: "pw",
		calls: numCalls([]float64{1 << 63, 0.49999999999999994}, []float64{2, 0.5}, []float64{-8, 1.0 / 3},
			[]float64{1.0000001, 1e9}, []float64{1, math.Inf(1)}, []float64{-1, math.Inf(-1)}, []float64{0.5, -1074})},
	{id: "P2-9", name: "strict mode skips transcendentals", src: srcTrans, cfg: Config{StrictTranscendentals: true},
		fn: "tr", skip: SkipTranscendentalStrict},
	{id: "P2-9", name: "strict mode keeps exact math", src: srcTrans, cfg: Config{StrictTranscendentals: true},
		fn: "plain", calls: numCalls([]float64{2}, []float64{10.5})},
	{id: "P2-9", name: "stack overflow is a typed trap", src: srcRec, cfg: Config{MaxWasmStackBytes: 256 << 10}, fn: "rec", calls: []regCall{
		{args: nums(20000), trap: TrapStackOverflow},
		{args: nums(100), num: new(float64(100))},
	}},

	// P3-1: inference and coverage.
	{id: "P3-1", name: "computed indexes", src: srcCoverage, fn: "nxt", calls: []regCall{
		{args: func() []Arg { return []Arg{Float64s([]float64{1, 2, 4}), Num(0)} }, num: new(float64(6))},
	}},
	{id: "P3-1", name: "array forwarded to a callee", src: srcCoverage, fn: "w", calls: []regCall{{args: slices1(1, 2, 4), num: new(float64(7))}}},
	{id: "P3-1", name: "const arrow function", src: srcCoverage, fn: "sq", calls: numCalls([]float64{3}, []float64{negZero})},
	{id: "P3-1", name: "call of a const arrow function", src: srcCoverage, fn: "useSq", calls: numCalls([]float64{3})},
	{id: "P3-1", name: "variadic min/max", src: srcCoverage, fn: "mm",
		calls: numCalls([]float64{1, 2, 3}, []float64{negZero, 0, negZero}, []float64{nan, 1, 2}, []float64{3, -inf, 2})},
	{id: "P3-1", name: "Number.isNaN", src: srcCoverage, fn: "isn", calls: numCalls([]float64{nan}, []float64{1})},
	{id: "P3-1", name: "Number.isFinite", src: srcCoverage, fn: "isf", calls: numCalls([]float64{inf}, []float64{1}, []float64{nan})},
	{id: "P3-1", name: "typed array kinds", src: srcCoverage, fn: "kinds", calls: numCalls(
		[]float64{3.7}, []float64{-1}, []float64{300}, []float64{70000}, []float64{1e10}, []float64{-3.5}, []float64{0.5},
		[]float64{1.5}, []float64{2.5}, []float64{nan}, []float64{inf}, []float64{0.1})},

	// P3-2: tail calls run in constant stack (QuickJS has no tail calls,
	// so it cannot be the oracle at this depth).
	{id: "P3-2", name: "deep self tail recursion", src: srcTail, fn: "count", noOracle: true,
		calls: []regCall{{args: nums(1e6, 0), num: new(1e6)}}},
	{id: "P3-2", name: "shallow tail recursion", src: srcTail, fn: "count", calls: numCalls([]float64{50, 1})},

	// NEW-1: out-of-bounds reads.
	{id: "NEW-1", name: "returned out-of-bounds read bails out", src: srcOOB, fn: "r5", calls: []regCall{
		{args: slices1(1, 2), trap: TrapOutOfBounds, qjs: "undefined"},
		{args: slices1(1, 2, 3, 4, 5, 6), num: new(float64(6))},
	}},
	{id: "NEW-1", name: "out-of-bounds read compared with undefined", src: srcOOB, fn: "e5", calls: []regCall{
		{args: slices1(1, 2), trap: TrapOutOfBounds, qjs: "boolean"},
		{args: slices1(1, 2, 3, 4, 5, 6)},
	}},
	{id: "NEW-1", name: "out-of-bounds read used as a number", src: srcOOB, fn: "p5", calls: []regCall{
		{args: slices1(1, 2)},
		{args: slices1(1, 2, 3, 4, 5, 6), num: new(float64(7))},
	}},

	// P2-8 (the part that does not need Bind): what is compiled, and under
	// which name.
	{id: "P2-8", name: "ES module export", src: srcESM, mod: true, fn: "sumSq", calls: numCalls([]float64{3, 4})},
	{id: "P2-8", name: "ES module export alias", src: srcESM, mod: true, fn: "triangle", expr: "tri", calls: numCalls([]float64{10})},
	{id: "P2-8", name: "function expression name does not leak", src: srcBindings, fn: "inner", skip: skipAbsent},
	{id: "P2-8", name: "const-bound function expression", src: srcBindings, fn: "hh", calls: numCalls([]float64{21})},
	{id: "P2-8", name: "async function is skipped", src: srcBindings, fn: "later", skip: SkipNotNormalFunc},
	{id: "P2-8", name: "generator is skipped", src: srcBindings, fn: "gen", skip: SkipNotNormalFunc},
	{id: "P2-8", name: "neighbour of async functions", src: srcBindings, fn: "plainFn", calls: numCalls([]float64{1})},
}

// skipAbsent expects the name to be neither compiled nor reported skipped.
const skipAbsent SkipCode = 255

func TestRegressionTable(t *testing.T) {
	for _, c := range regressionTable {
		t.Run(c.id+"/"+c.name, func(t *testing.T) {
			cfg := c.cfg
			cfg.AsModule = c.mod

			mod := compileSource(t, c.src, cfg)
			require.Equal(t, c.mod, mod.IsESModule())

			if c.skip != 0 {
				requireSkipped(t, mod, c.fn, c.skip)

				return
			}

			in := instantiate(t, mod)
			f := mustFunc(t, in, c.fn)

			expr := c.expr
			if expr == "" {
				expr = c.fn
			}

			for i, call := range c.calls {
				runRegressionCall(t, f, oracleSource{src: c.src, module: c.mod, expr: expr}, c, call, fmt.Sprintf("call %d", i))
			}
		})
	}
}

func requireSkipped(t *testing.T, mod *Module, name string, code SkipCode) {
	t.Helper()

	_, compiled := mod.Lookup(name)
	require.False(t, compiled, "%s must not be compiled", name)

	in := instantiate(t, mod)

	_, err := in.Func(name)
	require.ErrorIs(t, err, ErrNotCompiled)

	var got []SkipCode

	for _, s := range mod.Skipped() {
		if s.Name == name {
			got = append(got, s.Code)
		}
	}

	if code == skipAbsent {
		require.Empty(t, got, "%s must not be listed at all", name)

		return
	}

	require.Contains(t, got, code, "skips: %+v", mod.Skipped())
}

func runRegressionCall(t *testing.T, f *Func, prog oracleSource, c regCase, call regCall, label string) {
	t.Helper()

	before := ObserveInputs(call.args())
	direct := ObserveDirect(t, f, call.args())

	// Whatever the function did, the arena and the bail code are reset.
	requireCleanArena(t, f.inst)

	if call.trap != 0 {
		require.Equal(t, "trap:"+call.trap.String(), direct.Type, label)
		// A trapped call writes nothing back.
		require.Equal(t, before, direct.ArrayBits, "%s: a trapped call modified its arguments", label)

		if call.qjs != "" {
			require.Equal(t, call.qjs, ObserveQuickJS(t, prog, call.args()).Type, "%s: QuickJS", label)
		}

		return
	}

	if call.num != nil {
		require.Equal(t, "number", direct.Type, label)
		require.Equal(t, numBits(*call.num), direct.NumBits, "%s: got %v, want %v", label, math.Float64frombits(direct.NumBits), *call.num)
	}

	if c.noOracle {
		return
	}

	requireSameObservation(t, ObserveQuickJS(t, prog, call.args()), direct, label)
}

// ObserveInputs is the image of every slice argument before a call.
func ObserveInputs(args []Arg) [][]byte {
	var out [][]byte

	for _, a := range args {
		if a.slice {
			out = append(out, floatsToBytes(a.s))
		}
	}

	return out
}
