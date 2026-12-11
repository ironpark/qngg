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

// o2LoopInlineCases put an inlined call (M4b) next to a versioned loop
// (M4c) in one function: the inlined body's states hold the loop's
// values (int32 phis included) in their callers' frames. Each deopts in
// the inlined body after the fast version, and after the generic one (a
// typed array fails the entry check).
var o2LoopInlineCases = map[string]string{
	"inline-after-loop": `
function P(x) { this.x = x; }
P.prototype.get = function (s) { return this.x.k + s; };
function f(a, o) {
  let s = 0;
  for (let i = 0; i < a.length; i++) s = (s + a[i]) | 0;
  const v = o.get(s); // not a tail call: O2 inlines it
  return v;
}
function t() {
  const r = [], a = [1, 2, 3, 4], p = new P({ k: 1 });
  for (let k = 0; k < 40; k++) r[0] = f(a, p);
  r.push(f(a, new P({ j: 0, k: 2.5 })));
  r.push(f(new Int32Array([5, 6, 7]), new P({ j: 0, k: "s" })));
  r.push(f([2147483647, 1], p), f(a, p));
  return r.join();
}
t()`,

	"inline-before-loop": `
function P(x) { this.x = x; }
P.prototype.get = function (s) { return this.x.k + s; };
function f(a, o) {
  const b = o.get(1);
  let s = 0;
  for (let i = 0; i < a.length; i++) s = (s + a[i] * 2) | 0;
  return [b, s].join("/");
}
function t() {
  const r = [], a = [1, 2, 3, 4], p = new P({ k: 1 });
  for (let k = 0; k < 40; k++) r[0] = f(a, p);
  r.push(f(a, new P({ j: 0, k: 0.5 })));
  r.push(f(new Float64Array([0.5, -0]), new P({ j: 0, k: null })));
  return r.join();
}
t()`,

	"inline-in-other-loop": `
function P(x) { this.x = x; }
P.prototype.get = function (s) { return this.x.k * s; };
function f(a, o) {
  let s = 0;
  for (let i = 0; i < a.length; i++) s = (s + a[i]) | 0;
  for (let i = 0; i < 3; i++) s += o.get(i);
  return s;
}
function t() {
  const r = [], a = [1, 2, 3, 4], p = new P({ k: 3 });
  for (let k = 0; k < 40; k++) r[0] = f(a, p);
  r.push(f(a, new P({ j: 0, k: 1.5 })));
  r.push(f(new Int8Array([1, -1]), new P({ j: 0, k: "x" })));
  return r.join();
}
t()`,
}

// TestMIRO2LoopsInlined checks each case against the interpreter, and
// that O2 both inlined and versioned a loop in it.
func TestMIRO2LoopsInlined(t *testing.T) {
	withO2(func() {
		for _, name := range slices.Sorted(maps.Keys(o2LoopInlineCases)) {
			src := o2LoopInlineCases[name]
			t.Run(name, func(t *testing.T) {
				before := o2Snapshot()
				got, st := runO2CaseDeopts(t, src)
				assert.Equal(t, interpCase(t, src), got)

				after := o2Snapshot()
				assert.Positive(t, after.Inlined-before.Inlined, "nothing inlined")
				assert.Positive(t, after.Loops.Versioned-before.Loops.Versioned, "no loop versioned")
				assert.Positive(t, st["mir_inlined"], "no deopt in an inlined body")
			})
		}
	})
}

// TestMIRO2LoopsInlinedDeoptStress runs the cases with stress deopts
// firing at random, in inlined bodies and versioned loops.
func TestMIRO2LoopsInlinedDeoptStress(t *testing.T) {
	ctx := context.Background()

	withO2(func() {
		o2StressGuards = true
		defer func() { o2StressGuards = false }()

		rejected := specCompiles.snapshot().Rejected

		var fired, inlined uint64

		for _, name := range slices.Sorted(maps.Keys(o2LoopInlineCases)) {
			src := o2LoopInlineCases[name]
			defs := strings.TrimSuffix(strings.TrimSpace(src), "t()")
			want := interpCase(t, src)

			for seed := range uint64(3) {
				rt, err := qngg.New()
				require.NoError(t, err)

				v, b, err := EvalBaseline(ctx, rt, defs+"\n0", BaselineConfig{
					NonStrict: true, SpeculateThreshold: 8, SyncSpeculate: true,
				})
				require.NoError(t, err)
				v.Free()

				host, err := aotbridge.HostFor(rt)
				require.NoError(t, err)

				enableO2Stress(t, host, seed)

				got, err := rt.Eval(ctx, "t()", qngg.WithNonStrict())
				require.NoError(t, err, name)
				assert.Equal(t, want, got.String(), "%s seed %d", name, seed)
				got.Free()

				fired += deoptStressFired(t, host)

				st, err := DeoptStressStats(rt)
				require.NoError(t, err)

				inlined += st["mir_inlined"]

				require.NoError(t, b.Close())
				require.NoError(t, rt.Close())
			}
		}

		assert.Positive(t, fired, "no stress deopt from MIR code")
		assert.Positive(t, inlined, "no deopt in an inlined body")
		assert.Equal(t, rejected, specCompiles.snapshot().Rejected, "Wasmtime rejected a speculative module")
	})
}
