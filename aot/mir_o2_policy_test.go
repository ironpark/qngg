package aot

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/mir/codegen"
	"github.com/ironpark/qngg/internal/aotbridge"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// withO2Policy runs f with MIR O2 everywhere under policy p.
func withO2Policy(p o2Policy, f func()) {
	withO2(func() {
		old := o2PolicyKnob
		o2PolicyKnob = p

		defer func() { o2PolicyKnob = old }()

		f()
	})
}

// TestMIRO2Admission checks O2 everywhere's admission: a function with a
// single speculated get stays in Tier 1 (neither O2 nor Tier 1.5 compiles
// it), one where GVN removes the repeated guards and loads is taken, and
// a declined function its admitted caller calls directly is taken too.
func TestMIRO2Admission(t *testing.T) {
	cases := []struct {
		name, src string
		taken     []string // admission reasons expected
		declined  int      // functions declined, at least
	}{{
		name: "one get",
		src: `
function C(x) { this.x = x; }
function one(o) { return o.x + 1; }
function t() { const c = new C(2); let s = 0; for (let i = 0; i < 200; i++) s += one(c); return s; }
t()`,
		declined: 1,
	}, {
		name: "removed values",
		src: `
function C(x) { this.x = "a" + x; this.y = "b"; }
function many(o) { return o.x + o.y + o.x + o.y + o.x; }
function t() { const c = new C(2); let s = 0; for (let i = 0; i < 200; i++) s += many(c).length; return s; }
t()`,
		taken: []string{"admission: removed values"},
	}}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withO2Policy(parseO2Policy(""), func() {
				r0, s0 := o2Rejects(), specCompiles.snapshot()

				assert.Equal(t, interpCase(t, tc.src), runO2Case(t, tc.src))

				r1, s1 := o2Rejects(), specCompiles.snapshot()

				for _, k := range tc.taken {
					assert.Positive(t, r1[k]-r0[k], "%s: %v", k, r1)
				}

				declined := r1["admission: declined"] - r0["admission: declined"]
				assert.GreaterOrEqual(t, declined, tc.declined, "declined: %v", r1)

				// Nothing went to Tier 1.5.
				assert.Equal(t, s1.Funcs-s0.Funcs, s1.AltFuncs-s0.AltFuncs, "Tier 1.5 compiled a function")
			})
		})
	}
}

// TestMIRO2AdmissionDirectTarget checks the batch rule of O2 everywhere:
// leaf, which it declines alone (one get), is taken when a function of
// its batch calls it directly (leaf is too long for Tier 1.5 and O2 to
// inline; asynchronous batches only).
func TestMIRO2AdmissionDirectTarget(t *testing.T) {
	src := `
function C(x) { this.x = x; }
function leaf(o, i) {
  let s = i;
  s = (s * 3 + i) & 1023; s = (s * 4 + i) & 1023; s = (s * 5 + i) & 1023; s = (s * 6 + i) & 1023;
  s = (s * 7 + i) & 1023; s = (s * 8 + i) & 1023; s = (s * 9 + i) & 1023; s = (s * 10 + i) & 1023;
  s = (s * 11 + i) & 1023; s = (s * 12 + i) & 1023; s = (s * 13 + i) & 1023; s = (s * 14 + i) & 1023;
  s = (s * 15 + i) & 1023; s = (s * 16 + i) & 1023; s = (s * 17 + i) & 1023; s = (s * 18 + i) & 1023;
  return s + o.x;
}
function caller(o) { let s = 0; for (let i = 0; i < 4; i++) s += leaf(o, i); return s; }
function t() { const c = new C(2); let s = 0; for (let i = 0; i < 3000; i++) s += caller(c); return s; }
function run() { return t(); }`

	w := mirWorkload{name: "direct-target", file: "direct.js", src: src}

	withO2Policy(parseO2Policy(""), func() {
		l := o2MeasureLoad(t, w, mirO2, true)

		assert.Positive(t, l.rejects["admission: direct call target"], "leaf not taken: %v", l.rejects)
	})
}

// TestMIRO2RecompileBackoff checks the budget an invalidation re-arms.
func TestMIRO2RecompileBackoff(t *testing.T) {
	p := parseO2Policy("")
	assert.Equal(t, uint32(512), p.o2Rearm(256, 0))
	assert.Equal(t, uint32(1024), p.o2Rearm(256, 1))
	assert.Equal(t, uint32(256<<o2MaxRearmShift), p.o2Rearm(256, 10))
	assert.Equal(t, uint32(256), parseO2Policy("nobackoff").o2Rearm(256, 2))

	old := parseO2Policy("old")
	assert.False(t, old.admit || old.backoff || old.prune || old.generic)

	pol := parseO2Policy("noadmit,remmin=3,remdiv=20")
	assert.False(t, pol.admit)
	assert.True(t, pol.backoff)
	assert.Equal(t, 3, pol.remMin)
	assert.Equal(t, 20, pol.remDiv)
	assert.Zero(t, parseO2Policy("noremoved").remDiv)
}

// TestMIRO2GenericMegamorphic checks that a function whose deopts come
// from a property site that went megamorphic is given up rather than
// compiled again, and that two shapes (TestMIRO2Invalidation) are not.
func TestMIRO2GenericMegamorphic(t *testing.T) {
	src := `
function A() { this.x = 1; } function B() { this.y = 0; this.x = 2; }
function C() { this.z = 0; this.x = 3; } function D() { this.w = 0; this.v = 0; this.x = 4; }
function get(o) { return o.x + 1; }
function t() {
  const r = []; let s = 0; const os = [new A(), new B(), new C(), new D()];
  for (let i = 0; i < 40; i++) s += get(os[0]);
  r.push(s);
  for (let i = 0; i < 400; i++) s += get(os[i & 3]);
  r.push(s);
  return r.join();
}
t()`

	withO2Policy(parseO2Policy(""), func() {
		withNoAdmission := o2PolicyKnob
		withNoAdmission.admit = false
		o2PolicyKnob = withNoAdmission

		before := o2Snapshot()
		assert.Equal(t, interpCase(t, src), runO2Case(t, src))
		after := o2Snapshot()

		assert.Equal(t, 1, after.Invalidations-before.Invalidations, "invalidations")
		assert.Equal(t, 1, after.Generic-before.Generic, "given up as megamorphic")
		assert.Zero(t, after.Recompiles-before.Recompiles, "recompiles")
	})
}

// TestMIRO2RecompilePrunes checks that a recompile prunes the calls that
// never ran (and only those: the deopting get gets a slow guard).
func TestMIRO2RecompilePrunes(t *testing.T) {
	src := `
function A() { this.x = 1; } function B() { this.y = 0; this.x = 2; }
function never() { return 7; }
// (A call of a global function has no call site of its own: g's has.)
function get(o, f, g) { let s = o.x + 1; if (f) s += g(); return s; }
function t() {
  const r = []; let s = 0; const a = new A(), b = new B();
  for (let i = 0; i < 40; i++) s += get(a, false, never);
  r.push(s);
  for (let i = 0; i < 400; i++) s += get(i & 1 ? a : b, false, never);
  r.push(s, get(a, true, never));
  return r.join();
}
t()`

	for _, pol := range []string{"", "noprune"} {
		withO2Policy(parseO2Policy(pol), func() {
			o2PolicyKnob.admit = false

			before := o2Snapshot()
			assert.Equal(t, interpCase(t, src), runO2Case(t, src))
			after := o2Snapshot()

			require.Equal(t, 1, after.Recompiles-before.Recompiles, "%q: recompiles", pol)

			pruned := after.Spec.Pruned - before.Spec.Pruned
			if pol == "" {
				assert.Equal(t, 2, pruned, "the recompile prunes the call again")
			} else {
				assert.Equal(t, 1, pruned, "noprune: only the first compile prunes")
			}
		})
	}
}

// TestMIRO2DeoptStubs runs the deopt stress cases with the stress guards
// firing at random and checks that exits share stubs (deopt_stub.go) and
// resume right, and that a stub spilling two values into each other's
// slots (codegen.MutateDeoptStubSlots) changes some result.
func TestMIRO2DeoptStubs(t *testing.T) {
	ctx := context.Background()

	run := func(src string, seed uint64) (string, uint64) {
		defs := strings.TrimSuffix(strings.TrimSpace(src), "t()")

		rt, err := qngg.New()
		require.NoError(t, err)

		defer func() { require.NoError(t, rt.Close()) }()

		v, b, err := EvalBaseline(ctx, rt, defs+"\n0", BaselineConfig{
			NonStrict: true, SpeculateThreshold: 8, SyncSpeculate: true,
		})
		require.NoError(t, err)
		v.Free()

		defer func() { require.NoError(t, b.Close()) }()

		host, err := aotbridge.HostFor(rt)
		require.NoError(t, err)

		enableO2Stress(t, host, seed)

		got, err := rt.Eval(ctx, "t()", qngg.WithNonStrict())
		if err != nil {
			return "error: " + err.Error(), deoptStressFired(t, host)
		}

		defer got.Free()

		return got.String(), deoptStressFired(t, host)
	}

	withO2(func() {
		o2StressGuards = true
		defer func() { o2StressGuards = false }()

		ex := &codegen.MeasureDeoptExits
		shared0 := ex.Shared.Load()
		names := slices.Sorted(maps.Keys(o2Cases))
		wants := map[string]string{}

		for _, name := range names {
			wants[name] = interpCase(t, o2Cases[name])

			for seed := range uint64(2) {
				got, fired := run(o2Cases[name], seed)
				assert.Equal(t, wants[name], got, "%s seed %d", name, seed)
				assert.Positive(t, fired, "%s: no stress deopt", name)
			}
		}

		assert.Positive(t, ex.Shared.Load()-shared0, "no exit branched to a shared stub")

		codegen.MutateDeoptStubSlots.Store(true)
		defer codegen.MutateDeoptStubSlots.Store(false)

		mutated0, wrong := ex.Mutated.Load(), 0

		for _, name := range names {
			for seed := range uint64(2) {
				if got, _ := run(o2Cases[name], seed); got != wants[name] {
					wrong++
				}
			}
		}

		require.Positive(t, ex.Mutated.Load()-mutated0, "the mutation changed no stub")
		assert.Positive(t, wrong, "swapping two slots of the shared stubs changed no result")
	})
}
