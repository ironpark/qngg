package aot

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/internal/aotbridge"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// o2InlineCases exercise MIR O2's inlining (opt.Inline): each warms a
// caller up on one kind of callee and receiver, then breaks what the
// inlined body speculated (a new receiver shape, a non-number operand, a
// different function), deopting inside the inlined body, and returns a
// string the interpreter must reproduce.
var o2InlineCases = map[string]string{
	"method": `
function P(x) { this.x = x; }
function Q(x) { this.y = 0; this.x = x; }
const h = { read(o) { return o.x; } };
function t(o, n) { let s = 0; for (let i = 0; i < n; i++) s += h.read(o); return s; }
const r = [], p = new P(3);
for (let k = 0; k < 30; k++) r[0] = t(p, 20);
r.push(t(new Q(5), 50));
r.join()`,

	"arith": `
function add(a, b) { return a * 2 + b; }
function t(n, x) { let s = 0; for (let i = 0; i < n; i++) s = add(s, x) % 1000; return s; }
const r = [];
for (let k = 0; k < 30; k++) r[0] = t(30, k);
r.push(t(20, "z"));
r.join()`,

	"nested": `
function V(x) { this.v = x; }
V.prototype.val = function () { return this.v.k; };
V.prototype.twice = function () { return this.val() * 2 + 1; };
function t(o, n) { let s = 0; for (let i = 0; i < n; i++) s += o.twice(); return s; }
const r = [], v = new V({ k: 2 });
for (let k = 0; k < 30; k++) r[0] = t(v, 20);
r.push(t(new V({ j: 0, k: 7 }), 40));
r.join()`,

	"try-finally": `
let log = [];
function A(x) { this.x = x; }
function B(x) { this.z = 0; this.x = x; }
const h = { get(o) { return o.x + 1; } };
function t(o, n) {
  let s = 0;
  for (let i = 0; i < n; i++) {
    try { s += h.get(o); } finally { log.push(i & 3); }
  }
  return s;
}
const r = [], a = new A(1);
for (let k = 0; k < 30; k++) r[0] = t(a, 10);
r.push(t(new B("q"), 30));
r.push(log.length);
r.join()`,

	"effect-before-deopt": `
function P(x) { this.x = x; }
function Q(x) { this.y = 0; this.x = x; }
const h = { n: 0, bump(o) { this.n = this.n + 1; return o.x; } };
function t(o, m) { let s = 0; for (let i = 0; i < m; i++) s += h.bump(o); return s; }
const r = [], p = new P(3);
for (let k = 0; k < 30; k++) r[0] = t(p, 20);
r.push(t(new Q(5), 50));
r.push(h.n);
r.join()`,

	"nested-effects": `
function V(x) { this.v = x; this.c = 0; this.m = 0; }
V.prototype.val = function () { this.m = this.m + 1; return this.v.k; };
V.prototype.twice = function () { this.c = this.c + 1; return this.val() * 2 + 1; };
function t(o, n) { let s = 0; for (let i = 0; i < n; i++) s += o.twice(); return s; }
const r = [], v = new V({ k: 2 });
for (let k = 0; k < 30; k++) r[0] = t(v, 20);
const w = new V({ j: 0, k: 7 });
r.push(t(w, 40), w.c, w.m, v.c, v.m);
r.join()`,

	"argc": `
function P(x) { this.x = x; }
function Q(x) { this.y = 0; this.x = x; }
const h = {
  f(o, a) { return o.x + 1 + (a == null ? 0 : 5); },
  g(o) { return o.x * 2; },
};
function t(o, n) { let s = 0; for (let i = 0; i < n; i++) s += h.f(o) + h.g(o, i, 9); return s; }
const r = [], p = new P(3);
for (let k = 0; k < 30; k++) r[0] = t(p, 20);
r.push(t(new Q(5), 30));
r.join()`,

	"throw-nested": `
function V(x) { this.v = x; }
V.prototype.val = function () { return this.v.k.m; };
V.prototype.twice = function () { return this.val() * 2 + 1; };
function t(o, n) {
  let s = 0;
  try {
    for (let i = 0; i < n; i++) s += o.twice();
  } catch (e) {
    s = -s - 1000 + (e instanceof TypeError ? 1 : 0);
  } finally {
    s += 0.5;
  }
  return s;
}
const r = [], v = new V({ k: { m: 2 } });
for (let k = 0; k < 30; k++) r[0] = t(v, 20);
r.push(t(new V({ j: 0, k: null }), 5));
r.join()`,

	// get is inlined at val's tail call in val's inlined body: after a
	// deopt in get, val's frame returns get's value, not resuming.
	"tail-nested": `
function V(x) { this.v = x; }
V.prototype.get = function () { return this.v.k + 1; };
V.prototype.val = function () { return this.get(); };
function t(o, n) { let s = 0; for (let i = 0; i < n; i++) s += o.val() * 2; return s; }
const r = [], v = new V({ k: 2 });
for (let k = 0; k < 30; k++) r[0] = t(v, 20);
r.push(t(new V({ j: 0, k: "s" }), 5));
r.join()`,

	// f's throw is a deopt (opt.DeoptThrows): the interpreter throws
	// from f's frame, which the backtrace shows.
	"throws": `
const h = { f(a) { if (a > 1e9) throw new Error("big " + a); return a + 1; } };
function t(n, m) { let s = 0; for (let i = 0; i < n; i++) s += h.f(i * m); return s; }
const r = [];
for (let k = 0; k < 30; k++) r[0] = t(20, 1);
try { t(5, 1e10); } catch (e) { r.push(e.message, e.stack.includes("at f ")); }
r.join()`,

	// get is inlined at t's own tail call (M4d): after a deopt in get,
	// t returns get's value. A closure capturing u's variable keeps u's
	// tail call a call.
	"tail-top": `
function V(x) { this.v = x; }
V.prototype.get = function () { return this.v.k + 1; };
function t(o) { return o.get(); }
function u(o) { let c = 0; const inc = () => c++; inc(); return o.get(); }
const r = [], v = new V({ k: 2 });
for (let k = 0; k < 30; k++) for (let i = 0; i < 20; i++) r[0] = t(v) + u(v);
// Deopts enough for a recompile, which leaves t's tail call a call.
for (let i = 0; i < 40; i++) r.push(t(new V({ j: i, k: "s" })), u(new V({ j: 0, k: "w" })));
for (let k = 0; k < 30; k++) r[1] = t(v) + u(v);
r.join()`,

	"global-object": `
var cfg = { k: 3 };
const h = { f(o) { return o.x + cfg.k; } };
function t(o, n) { let s = 0; for (let i = 0; i < n; i++) s += h.f(o); return s; }
const r = [], p = { x: 1 };
for (let k = 0; k < 30; k++) r[0] = t(p, 20);
cfg = { j: 0, k: 10 };
r.push(t(p, 20));
r.join()`,

	"other-function": `
const o = { f: function (x) { return x + 1; } };
function t(n) { let s = 0; for (let i = 0; i < n; i++) s += o.f(i); return s; }
const r = [];
for (let k = 0; k < 30; k++) r[0] = t(20);
o.f = function (x) { return x - 1; };
r.push(t(30));
r.join()`,

	// Lengths and elements of fast arrays in inlined bodies
	// (opt.InlineBodyOps): an array-like object, a string and an index out
	// of bounds deopt at the op.
	"array-ops": `
function C(a) { this.a = a; }
C.prototype.size = function () { return this.a.length; };
C.prototype.at = function (i) { return this.a[i]; };
function t(c, n) { let s = 0; for (let i = 0; i < n; i++) s += c.size() + c.at(i % 3); return s; }
const r = [], c = new C([1, 2, 3]);
for (let k = 0; k < 30; k++) r[0] = t(c, 20);
r.push(t(new C({ length: 3, 0: 4, 1: 5, 2: 6 }), 10), t(new C([7]), 4), t(new C("xyz"), 5));
r.join()`,

	// Array.prototype.push and pop in inlined bodies: arrays that are not
	// plain fast arrays (frozen, a read-only length, a subclass, a proxy)
	// deopt at the call before the array changes, and the interpreter
	// pushes, or throws.
	"push-pop": `
function S() { this.e = []; }
S.prototype.add = function (x) { this.e.push(x); };
S.prototype.take = function () { return this.e.pop(); };
function t(s, n) {
  for (let i = 0; i < n; i++) s.add(i);
  let q = 0;
  for (let i = 0; i < n + 2; i++) { const v = s.take(); q += v === undefined ? 100 : v; }
  return q;
}
const r = [];
for (let k = 0; k < 30; k++) r[0] = t(new S(), 20);
const f = new S(); f.e = Object.freeze([1, 2]);
try { t(f, 3); } catch (e) { r.push(e.name, f.e.length); }
const g = new S(); g.e = [1, 2, 3]; Object.defineProperty(g.e, "length", { writable: false });
try { t(g, 2); } catch (e) { r.push(e.name, g.e.length); }
class Arr extends Array {}
const u = new S(); u.e = new Arr(); r.push(t(u, 4));
const p = new S(); p.e = new Proxy([], {}); r.push(t(p, 4));
r.join()`,

	// A polymorphic call inlines each callee behind a check of the
	// function: one of none of them deopts at the call, one breaking an
	// arm's speculation inside its body.
	"polymorphic": `
function A(x) { this.x = x; } A.prototype.v = function () { return this.x + 1; };
function B(x) { this.y = x; } B.prototype.v = function () { return this.y * 2; };
function C(x) { this.z = x; } C.prototype.v = function () { return this.z - 3; };
function D(x) { this.w = x; } D.prototype.v = function () { return -this.w; };
function t(a, n) { let s = 0; for (let i = 0; i < n; i++) s += a[i % a.length].v(); return s; }
const r = [], xs = [new A(1), new B(2), new C(3)];
for (let k = 0; k < 30; k++) r[0] = t(xs, 21);
r.push(t([new A(1), new D(5)], 10), t([new C(1), new B("s"), new A({})], 6));
r.join()`,

	// == and != in inlined bodies compare numbers, or objects and nullish
	// values, behind guards: a string, an object with valueOf and a
	// number where an object was deopt.
	"equality": `
function N(m) { this.m = m; this.d = null; }
N.prototype.is = function (k) { return this.m == k; };
N.prototype.free = function (o) { return this.d != o; };
function t(ns, k, o, n) {
  let s = 0;
  for (let i = 0; i < n; i++) { const x = ns[i % ns.length]; if (x.is(k)) s++; if (x.free(o)) s += 10; }
  return s;
}
const r = [], o = {}, ns = [new N(1), new N(2)]; ns[1].d = o;
for (let k = 0; k < 30; k++) r[0] = t(ns, 1, o, 20);
r.push(t(ns, "1", o, 4), t(ns, 1, 5, 4));
const w = new N({ valueOf() { r.push("vo"); return 1; } });
r.push(t([w], 1, o, 2));
r.join()`,

	"throw-after-deopt": `
function P(x) { this.x = x; }
P.prototype.get = function () { return this.x.y.z; };
function t(o, n) { let s = 0; for (let i = 0; i < n; i++) s += o.get(); return s; }
const r = [], p = new P({ y: { z: 2 } });
for (let k = 0; k < 30; k++) r[0] = t(p, 10);
try { t(new P({ y: null }), 1); } catch (e) { r.push(e.name + ":" + String(e.stack).includes("get")); }
r.join()`,
}

// o2InlineDeopts names the counters each case must make non-zero: every
// case deopts inside an inlined body but other-function, whose identity
// guard deopts at the call.
var o2InlineDeopts = map[string][]string{
	"method":              {"mir_inlined"},
	"arith":               {"mir_inlined"},
	"nested":              {"mir_inlined", "mir_inlined_nested"},
	"effect-before-deopt": {"mir_inlined"},
	"nested-effects":      {"mir_inlined", "mir_inlined_nested"},
	"try-finally":         {"mir_inlined", "mir_try"},
	"throw-after-deopt":   {"mir_inlined", "mir_exception"},
	"argc":                {"mir_inlined"},
	"global-object":       {"mir_inlined"},
	"throw-nested":        {"mir_inlined", "mir_inlined_nested", "mir_exception"},
	"tail-nested":         {"mir_inlined", "mir_inlined_nested"},
	"tail-top":            {"mir_inlined"},
	"throws":              {"mir_inlined"},
	"array-ops":           {"mir_inlined"},
	"push-pop":            {"mir_inlined"},
	"polymorphic":         {"mir_inlined"},
	"equality":            {"mir_inlined"},
}

func TestMIRO2Inline(t *testing.T) {
	withO2(func() {
		for name, src := range o2InlineCases {
			t.Run(name, func(t *testing.T) {
				before := o2Snapshot()
				got, st := runO2CaseDeopts(t, src)
				assert.Equal(t, interpCase(t, src), got)
				after := o2Snapshot()
				assert.Positive(t, after.Inlined-before.Inlined, "nothing inlined")

				for _, k := range o2InlineDeopts[name] {
					assert.Positive(t, st[k], "%s", k)
				}

				// A deopt in an inlined body marks the call slow: the
				// recompile inlines it once more, the next not (no
				// recompile loop).
				assert.LessOrEqual(t, after.Invalidations-before.Invalidations, 3, "invalidations")
				t.Logf("inlined %d, invalidations %d, recompiles %d", after.Inlined-before.Inlined,
					after.Invalidations-before.Invalidations, after.Recompiles-before.Recompiles)
			})
		}
	})
}

// runO2CaseDeopts is runO2Case, also returning the runtime's deopt
// counters.
func runO2CaseDeopts(t *testing.T, src string) (string, map[string]uint64) {
	t.Helper()

	ctx := context.Background()

	rt, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)

	v, b, err := EvalBaseline(ctx, rt, src, BaselineConfig{NonStrict: true, SpeculateThreshold: 8, SyncSpeculate: true})
	require.NoError(t, err)

	got := v.String()
	v.Free()

	st, err := DeoptStressStats(rt)
	require.NoError(t, err)
	require.NoError(t, b.Close())
	require.NoError(t, rt.Close())

	return got, st
}

// o2InlineReruns are calls each o2InlineCases case's code runs again with
// the deopt stress mode on (TestMIRO2InlineDeoptStress).
var o2InlineReruns = map[string]string{
	"method":              "t(p, 20)",
	"arith":               "t(30, 7)",
	"nested":              "t(v, 20)",
	"try-finally":         "t(a, 10) + ':' + log.length",
	"effect-before-deopt": "t(p, 20) + ':' + h.n",
	"nested-effects":      "t(v, 20) + ':' + v.c + ':' + v.m",
	"argc":                "t(p, 20)",
	"global-object":       "t(p, 20)",
	"throw-nested":        "t(v, 20)",
	"tail-nested":         "t(v, 20)",
	"tail-top":            "t(v) + u(v)",
	"throws":              "t(20, 1)",
	"other-function":      "t(20)",
	"throw-after-deopt":   "t(p, 10)",
	"array-ops":           "t(c, 20)",
	"push-pop":            "t(new S(), 20)",
	"polymorphic":         "t(xs, 21)",
	"equality":            "t(ns, 1, o, 20)",
}

// TestMIRO2InlineDeoptStress warms each inline case up, then calls its
// functions again with the deopt stress mode's guards firing at random,
// inlined bodies' included: every resume, through rebuilt inlined frames
// or not, must keep the interpreter's results.
func TestMIRO2InlineDeoptStress(t *testing.T) {
	ctx := context.Background()

	withO2(func() {
		o2StressGuards = true
		defer func() { o2StressGuards = false }()

		var inlined uint64

		for _, name := range slices.Sorted(maps.Keys(o2InlineCases)) {
			// The case's warm-up only: what follows breaks the
			// speculation, and a recompile may not inline.
			src, rerun := o2InlineCases[name], o2InlineReruns[name]
			require.NotEmpty(t, rerun, name)

			warm := strings.Index(src, "for (let k = 0; k < 30; k++)")
			require.Positive(t, warm, name)
			src = src[:warm+strings.Index(src[warm:], "\n")]

			want := interpCase(t, src+";\n"+rerun)

			for seed := range uint64(3) {
				rt, err := qngg.New()
				require.NoError(t, err)

				v, b, err := EvalBaseline(ctx, rt, src, BaselineConfig{
					NonStrict: true, SpeculateThreshold: 8, SyncSpeculate: true,
				})
				require.NoError(t, err)
				v.Free()

				host, err := aotbridge.HostFor(rt)
				require.NoError(t, err)

				enableO2Stress(t, host, seed)

				got, err := rt.Eval(ctx, rerun, qngg.WithNonStrict())
				require.NoError(t, err, name)
				assert.Equal(t, want, got.String(), "%s seed %d", name, seed)
				got.Free()

				st, err := DeoptStressStats(rt)
				require.NoError(t, err)

				inlined += st["mir_inlined"]

				require.NoError(t, b.Close())
				require.NoError(t, rt.Close())
			}
		}

		t.Logf("inlined %d", inlined)
		assert.Positive(t, inlined, "no stress deopt in an inlined body")
	})
}

// TestMIRO2InlineVerifyAll runs the inline and escape stress tests with a
// verify after every pass. An inlined callee's unused argument count was
// copied into the caller as a parameter op outside the entry block, so the
// verifier rejected every inlining caller and nothing was inlined.
func TestMIRO2InlineVerifyAll(t *testing.T) {
	t.Setenv("QNGG_MIR_VERIFY", "all")

	t.Run("inline", TestMIRO2InlineDeoptStress)
	t.Run("escape", TestMIRO2EscapeDeoptStress)
	t.Run("loops", TestMIRO2LoopsInlinedDeoptStress)
}

// o2InlineRejects are callers whose callees O2 must not inline, and whose
// results must still match the interpreter's: callees using arguments
// (mapped and unmapped) and constructors. (A throwing callee is inlined,
// its throw a deopt: the "throws" case of o2InlineCases.)
var o2InlineRejects = map[string]string{
	"mapped-arguments": `
const h = { f(a) { return a + arguments.length; } };
function t(n) { let s = 0; for (let i = 0; i < n; i++) s += h.f(i, 1); return s; }
const r = [];
for (let k = 0; k < 30; k++) r[0] = t(20);
r.join()`,

	"strict-arguments": `
const h = { f(a) { "use strict"; return a + arguments.length; } };
function t(n) { let s = 0; for (let i = 0; i < n; i++) s += h.f(i, 1); return s; }
const r = [];
for (let k = 0; k < 30; k++) r[0] = t(20);
r.join()`,

	"constructor": `
function P(x) { this.x = x; }
function t(n) { let s = 0; for (let i = 0; i < n; i++) s += new P(i).x; return s; }
const r = [];
for (let k = 0; k < 30; k++) r[0] = t(20);
r.join()`,
}

func TestMIRO2InlineRejects(t *testing.T) {
	withO2(func() {
		for _, name := range slices.Sorted(maps.Keys(o2InlineRejects)) {
			src := o2InlineRejects[name]
			t.Run(name, func(t *testing.T) {
				before := o2Snapshot()
				assert.Equal(t, interpCase(t, src), runO2Case(t, src))
				assert.Zero(t, o2Snapshot().Inlined-before.Inlined, "inlined")
			})
		}
	})
}

// o2IntrinsicCases call builtins O2 makes intrinsic calls of,
// then break the speculation: a non-number operand, a replaced builtin.
var o2IntrinsicCases = map[string]string{
	"char-code-at": `
function at(s, i) { return s.charCodeAt(i); }
let sum = 0;
for (let i = 0; i < 200; i++) sum += at(i & 1 ? "éA" : "😄", i & 1);
let calls = 0;
const r = [sum, at("é", 0), at("😄", 0), at("😄", 1), at("", 0), at("a", -1), at("a", 1)];
r.push(at("ab", {valueOf() { calls++; return 1.5; }}), calls);
const orig = String.prototype.charCodeAt;
String.prototype.charCodeAt = function(i) { return 900 + i; };
r.push(at("x", 3));
String.prototype.charCodeAt = orig;
r.join()`,

	"function-call": `
function call(fn, self, x) {
  try { return fn.call(self, x, 1, 2, 3); } catch (e) { return e.name; }
}
function add(x, a, b, c) { if (x < 0) throw new RangeError(); return this.n + x + a + b + c; }
const self = {n: 8};
let sum = 0;
for (let k = 0; k < 200; k++) sum += call(add, self, k);
const r = [sum, call(add, self, -1), call(Math.abs, self, -5)];
r.push(call({call: Function.prototype.call}, self, 7));
add.call = function(o, x) { return x; };
r.push(call(add, self, 19));
r.join()`,

	"function-call-empty": `
function invoke(fn) { return fn.call(); }
function strict() { "use strict"; return this === undefined; }
let n = 0;
for (let k = 0; k < 200; k++) n += invoke(strict);
String(n)`,

	"math": `
function t(a, b) {
  return Math.sqrt(a) + Math.abs(b) + Math.floor(a / 3) + Math.ceil(b / 7) + Math.trunc(-a / 5) +
    Math.min(a, b) + Math.max(a, -b);
}
const r = [];
let s = 0;
for (let k = 0; k < 200; k++) s += t(k, k - 50.5);
r.push(s);
r.push(t(-0, NaN), 1 / Math.min(0, -0), 1 / Math.max(-0, 0), t("9", 4), t({ valueOf() { return 16; } }, -2));
r.join()`,

	"cfunc": `
function t(x, y) { return Math.pow(x, y) + Math.sin(x) + Math.atan2(y, x) + Math.log(x + 1); }
const r = [];
let s = 0;
for (let k = 0; k < 200; k++) s += t(k / 10, 2);
r.push(s.toFixed(6));
const pow = Math.pow;
Math.pow = (a, b) => a * 1000 + b;
r.push(t(1, 2).toFixed(6));
Math.pow = pow;
r.push(t(2, "3").toFixed(6));
r.join()`,

	// t's tail call is made an intrinsic call: its guards resume t at the
	// tail call.
	"tail": `
function t(a) { return Math.sqrt(a); }
const r = [];
let s = 0;
for (let k = 0; k < 200; k++) s += t(k);
r.push(s.toFixed(6), t("16"), t({ valueOf() { return 25; } }), t(-1));
r.join()`,

	// The callee reads Math, a global: an IC site, which an inlined body
	// cannot have yet. The results must match all the same.
	"callee": `
function len(x, y) { return Math.sqrt(x * x + y * y); }
function t(n) { let s = 0; for (let i = 0; i < n; i++) s += len(i, i + 1); return s; }
const r = [];
for (let k = 0; k < 30; k++) r[0] = t(20).toFixed(6);
r.push(len("3", 4), t(5).toFixed(6));
r.join()`,
}

func TestMIRO2Intrinsics(t *testing.T) {
	withO2(func() {
		for _, name := range slices.Sorted(maps.Keys(o2IntrinsicCases)) {
			src := o2IntrinsicCases[name]
			t.Run(name, func(t *testing.T) {
				before := o2Snapshot()
				assert.Equal(t, interpCase(t, src), runO2Case(t, src))
				after := o2Snapshot()
				if name != "callee" {
					assert.Positive(t, after.Intrinsics-before.Intrinsics, "no intrinsic call")
				}

				t.Logf("compiled %d, inlined %d, intrinsics %d, rejects %v", after.Compiled-before.Compiled,
					after.Inlined-before.Inlined, after.Intrinsics-before.Intrinsics, o2Counters.Rejects)
			})
		}
	})
}

// TestMIRO2CharCodeAtRope checks both states of a concatenation. A
// primitive call linearizes the rope and caches the whole string in
// its left child. Before that, using the left child alone would return
// NaN for an index in the right child.
func TestMIRO2CharCodeAtRope(t *testing.T) {
	const src = `
function at(s, i) { return s.charCodeAt(i); }
const a = "a".repeat(1024), b = "한".repeat(1024);
const rope = a + b;
rope.charCodeAt(0);
let sum = 0;
for (let i = 0; i < 400; i++) sum += at(rope, i & 1 ? 1024 : 1023);
const fresh = a + b;
[sum, at(rope, 2048), at(fresh, 1033), at(fresh, 0)].join()`

	withO2(func() {
		before := o2Snapshot()
		assert.Equal(t, interpCase(t, src), runO2Case(t, src))
		after := o2Snapshot()
		require.Positive(t, after.Intrinsics-before.Intrinsics)
		assert.Equal(t, before.Invalidations, after.Invalidations, "cached rope repeatedly deopted")
	})
}

// TestMIRO2IntrinsicTailDeoptStress warms up a function whose tail call O2
// makes intrinsic, then calls it with the deopt stress mode's guards
// firing at random: each resumes it at its tail call.
func TestMIRO2IntrinsicTailDeoptStress(t *testing.T) {
	ctx := context.Background()

	const (
		src   = "function t(a) { return Math.sqrt(a); }\nfor (let k = 0; k < 200; k++) t(k);"
		rerun = "let q = 0; for (let k = 0; k < 50; k++) q += t(k); q.toFixed(6) + ':' + t('9')"
	)

	withO2(func() {
		o2StressGuards = true
		defer func() { o2StressGuards = false }()

		want := interpCase(t, src+"\n"+rerun)

		for seed := range uint64(3) {
			before := o2Snapshot()

			rt, err := qngg.New()
			require.NoError(t, err)

			v, b, err := EvalBaseline(ctx, rt, src, BaselineConfig{
				NonStrict: true, SpeculateThreshold: 8, SyncSpeculate: true,
			})
			require.NoError(t, err)
			v.Free()
			assert.Positive(t, o2Snapshot().Intrinsics-before.Intrinsics, "no intrinsic call")

			host, err := aotbridge.HostFor(rt)
			require.NoError(t, err)

			enableO2Stress(t, host, seed)

			got, err := rt.Eval(ctx, rerun, qngg.WithNonStrict())
			require.NoError(t, err)
			assert.Equal(t, want, got.String(), "seed %d", seed)
			got.Free()

			st, err := DeoptStressStats(rt)
			require.NoError(t, err)
			assert.Positive(t, st["direct"], "seed %d: no stress deopt resumed", seed)

			require.NoError(t, b.Close())
			require.NoError(t, rt.Close())
		}
	})
}

// The conditional separates the lookup from its call. The function is
// evaluated before all three operands, including any side effects.
func TestMIRO2MinMaxThree(t *testing.T) {
	for _, name := range []string{"min", "max"} {
		t.Run(name, func(t *testing.T) {
			src := strings.ReplaceAll(`
function f(a,b,c) { const x = Math.OP(a,b,c ? c : -0); return x; }
let sum = 0;
for (let i=0;i<200;i++) sum += f(i, 3, 5);
const results = [sum, 1/f(0,0,0), f(1,NaN,2), f(-Infinity,3,Infinity)];
let order = "";
function value(x) {return {valueOf(){order += x; return x}}}
results.push(f(value(1),value(2),value(3)),order);
Math.OP = (a,b,c) => a+b+c;
results.push(f(2,3,4));
results.join()`, "OP", name)
			withO2(func() {
				before := o2Snapshot()
				assert.Equal(t, interpCase(t, src), runO2Case(t, src))
				require.Positive(t, o2Snapshot().Intrinsics-before.Intrinsics)
			})
		})
	}
}
