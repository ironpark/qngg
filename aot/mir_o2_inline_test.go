package aot

import (
	"context"
	"testing"

	"github.com/ironpark/qngg"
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

	"other-function": `
const o = { f: function (x) { return x + 1; } };
function t(n) { let s = 0; for (let i = 0; i < n; i++) s += o.f(i); return s; }
const r = [];
for (let k = 0; k < 30; k++) r[0] = t(20);
o.f = function (x) { return x - 1; };
r.push(t(30));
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

				t.Logf("inlined %d, rejects %v", after.Inlined-before.Inlined, o2Counters.Rejects)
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
