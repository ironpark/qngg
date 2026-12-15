package aot

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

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
				r0 := o2Rejects()

				assert.Equal(t, interpCase(t, tc.src), runO2Case(t, tc.src))

				r1 := o2Rejects()

				for _, k := range tc.taken {
					assert.Positive(t, r1[k]-r0[k], "%s: %v", k, r1)
				}

				declined := r1["admission: declined"] - r0["admission: declined"]
				assert.GreaterOrEqual(t, declined, tc.declined, "declined: %v", r1)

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
function caller(o, i) { return (i & 1) ? leaf(o, i) : 0; }
function t() { const c = new C(2); let s = 0; for (let i = 0; i < 3000; i++) s += caller(c, i); return s; }
function run() { return t(); }`

	w := mirWorkload{name: "direct-target", file: "direct.js", src: src}

	// The caller reaches its budget before leaf, so promotion collects
	// leaf in the same callback even on slow runners.
	withO2Policy(parseO2Policy(""), func() {
		rejects := o2MeasureLoad(t, w, true).rejects
		assert.Positive(t, rejects["admission: direct call target"], "%v", rejects)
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

// TestMIRO2GenericOnce checks O2 everywhere with admission on a function
// that gains from an inlined call and deopts at a site gone megamorphic:
// with genonce it is compiled again (the site slow) rather than given up
// to Tier 1, without it it is given up (DeltaBlue's Planner functions).
func TestMIRO2GenericOnce(t *testing.T) {
	src := `
function A() { this.x = 1; } function B() { this.y = 0; this.x = 2; }
function C() { this.z = 0; this.x = 3; } function D() { this.w = 0; this.v = 0; this.x = 4; }
function sq(n) { return n * n; }
function get(o, n) { return o.x + sq(n); }
function t() {
  const r = []; let s = 0; const os = [new A(), new B(), new C(), new D()];
  for (let i = 0; i < 40; i++) s += get(os[0], i);
  r.push(s);
  for (let i = 0; i < 400; i++) s += get(os[i & 3], i);
  r.push(s);
  return r.join();
}
t()`

	for _, pol := range []string{"genonce", "nogenonce"} {
		withO2Policy(parseO2Policy(pol), func() {
			before := o2Snapshot()
			assert.Equal(t, interpCase(t, src), runO2Case(t, src))
			after := o2Snapshot()

			// (get is taken for its inlined call: o2Profitable.)
			require.Positive(t, after.Inlined-before.Inlined, "%s: nothing inlined", pol)
			assert.Equal(t, 1, after.Invalidations-before.Invalidations, "%s: invalidations", pol)

			if pol == "genonce" {
				assert.Zero(t, after.Generic-before.Generic, "genonce: given up")
				assert.Equal(t, 1, after.Recompiles-before.Recompiles, "genonce: recompiles")
				assert.Equal(t, 2, after.Compiled-before.Compiled, "genonce: compiles")
			} else {
				assert.Equal(t, 1, after.Generic-before.Generic, "nogenonce: given up as megamorphic")
				assert.Zero(t, after.Recompiles-before.Recompiles, "nogenonce: recompiles")
			}
		})
	}
}

// TestMIRO2GenericInlined checks geninl: the first invalidation from a
// megamorphic site gives up a function whose code inlined no call (taken
// for its removed values here), as without genonce.
func TestMIRO2GenericInlined(t *testing.T) {
	src := `
function A() { this.x = "a"; } function B() { this.y = 0; this.x = "b"; }
function C() { this.z = 0; this.x = "c"; } function D() { this.w = 0; this.v = 0; this.x = "d"; }
function get(o) { return o.x + o.x + o.x + o.x; }
function t() {
  const r = []; let s = 0; const os = [new A(), new B(), new C(), new D()];
  for (let i = 0; i < 40; i++) s += get(os[0]).length;
  r.push(s);
  for (let i = 0; i < 400; i++) s += get(os[i & 3]).length;
  r.push(s);
  return r.join();
}
t()`

	for _, pol := range []string{"genonce", "geninl"} {
		withO2Policy(parseO2Policy(pol), func() {
			before := o2Snapshot()
			assert.Equal(t, interpCase(t, src), runO2Case(t, src))
			after := o2Snapshot()

			require.Equal(t, 1, after.Invalidations-before.Invalidations, "%s: invalidations", pol)

			if pol == "genonce" {
				assert.Equal(t, 1, after.Recompiles-before.Recompiles, "genonce: recompiles")
			} else {
				assert.Equal(t, 1, after.Generic-before.Generic, "geninl: given up")
			}
		})
	}
}

// TestMIRO2CallDiv checks the size scaling of call benefits: a long
// function without loops whose only benefit is one inlined call is taken
// with calldiv 0 and declined with calldiv=20; a short one is taken, and
// so is a long one with a loop.
func TestMIRO2CallDiv(t *testing.T) {
	long := `
function sq(n) { return n * n; }
function big(o, i) {
  let s = i;
  s = (s * 3 + i) & 1023; s = (s * 4 + i) & 1023; s = (s * 5 + i) & 1023; s = (s * 6 + i) & 1023;
  s = (s * 7 + i) & 1023; s = (s * 8 + i) & 1023; s = (s * 9 + i) & 1023; s = (s * 10 + i) & 1023;
  s = (s * 11 + i) & 1023; s = (s * 12 + i) & 1023; s = (s * 13 + i) & 1023; s = (s * 14 + i) & 1023;
  return s + sq(i);
}
function t() { let s = 0; for (let i = 0; i < 300; i++) s += big(null, i); return s; }
t()`
	short := `
function sq(n) { return n * n; }
function small(i) { return i + sq(i); }
function t() { let s = 0; for (let i = 0; i < 300; i++) s += small(i); return s; }
t()`
	// (A function with a loop runs its calls many times per call.)
	looped := `
function sq(n) { return n * n; }
function big(o, i) {
  let s = i;
  s = (s * 3 + i) & 1023; s = (s * 4 + i) & 1023; s = (s * 5 + i) & 1023; s = (s * 6 + i) & 1023;
  s = (s * 7 + i) & 1023; s = (s * 8 + i) & 1023; s = (s * 9 + i) & 1023; s = (s * 10 + i) & 1023;
  for (let k = 0; k < 3; k++) s = (s + sq(k + i)) & 1023;
  return s;
}
function t() { let s = 0; for (let i = 0; i < 300; i++) s += big(null, i); return s; }
t()`

	for _, tc := range []struct {
		src, pol string
		taken    bool
	}{{long, "calldiv=0", true}, {long, "calldiv=20", false}, {short, "calldiv=20", true}, {looped, "calldiv=20", true}} {
		withO2Policy(parseO2Policy(tc.pol), func() {
			before, r0 := o2Snapshot(), o2Rejects()
			assert.Equal(t, interpCase(t, tc.src), runO2Case(t, tc.src))
			after, r1 := o2Snapshot(), o2Rejects()

			inlined := after.Inlined - before.Inlined
			if tc.taken {
				assert.Positive(t, inlined, "%s: the call is not inlined", tc.pol)
			} else {
				assert.Zero(t, inlined, "%s: the call is inlined", tc.pol)
				assert.Positive(t, r1["admission: declined"]-r0["admission: declined"], "%s: not declined", tc.pol)
			}
		})
	}
}

// TestMIRO2NumberHints checks that a guarded numeric field can switch
// from int32 to double. A non-number must still deopt at the get.
func TestMIRO2NumberHints(t *testing.T) {
	const src = `
function get(o) { return o.a + o.b + o.c; }
function t(v) {
  const o = {a: 1, b: 2, c: 3};
  let s = 0;
  for (let i = 0; i < 400; i++) s += get(o);
  o.a = v;
  for (let i = 0; i < 400; i++) s += get(o);
  return s;
}
`
	for _, tc := range []struct {
		pol, call     string
		invalidations int
	}{
		{"", "t(0.5)", 0},
		{"narrowhints", "t(0.5)", 1},
		{"", "t(null)", 1},
	} {
		withO2Policy(parseO2Policy(tc.pol), func() {
			before := o2Snapshot()
			assert.Equal(t, interpCase(t, src+tc.call), runO2Case(t, src+tc.call))
			after := o2Snapshot()

			require.Positive(t, after.Spec.Unboxed-before.Spec.Unboxed)
			assert.Equal(t, tc.invalidations, after.Invalidations-before.Invalidations, "%s %s", tc.pol, tc.call)
		})
	}
}

// TestMIRO2InlineNumberHints checks the guard inside the inlined read.
// Its single get is insufficient to admit read as a standalone function.
func TestMIRO2InlineNumberHints(t *testing.T) {
	const src = `
function read(o) { return o.x + 1; }
function sum(o) {
  let s = 0;
  for (let i = 0; i < 20; i++) s += read(o);
  return s;
}
function t(v) {
  const o = {x: 1};
  let s = 0;
  for (let k = 0; k < 40; k++) s += sum(o);
  o.x = v;
  for (let k = 0; k < 40; k++) s += sum(o);
  return s;
}
`
	for _, tc := range []struct {
		pol, call, op string
		deopt         bool
	}{
		{"", "t(0.5)", "+", false},
		{"", "t(0.5)", "|", true},
		{"narrowhints", "t(0.5)", "+", true},
		{"", "t(null)", "+", true},
	} {
		withO2Policy(parseO2Policy(tc.pol), func() {
			script := strings.Replace(src, "o.x +", "o.x "+tc.op, 1) + tc.call
			before := o2Snapshot()
			got, st := runO2CaseDeopts(t, script)
			after := o2Snapshot()
			assert.Equal(t, interpCase(t, script), got)
			require.Positive(t, after.Inlined-before.Inlined)
			assert.Equal(t, tc.deopt, st["mir_inlined"] > 0, "%s %s %s", tc.pol, tc.op, tc.call)
			assert.Equal(t, tc.deopt, after.Invalidations > before.Invalidations, "%s %s %s", tc.pol, tc.op, tc.call)
		})
	}
}

// TestMIRO2RecompileSize checks the two size caps: recsize allows
// one recompile and norecsize gives up at the first invalidation.
func TestMIRO2RecompileSize(t *testing.T) {
	src := `
function A() { this.a = 1; this.b = 2; this.c = 3; }
function B() { this.z = 0; this.a = 1; this.b = 2; this.c = 3; }
function C() { this.y = 0; this.z = 0; this.a = 1; this.b = 2; this.c = 3; }
function D() { this.x = 0; this.y = 0; this.z = 0; this.a = 1; this.b = 2; this.c = 3; }
function get(o) { return o.a + o.b + o.c + o.a * o.b; }
function t() {
  const r = []; let s = 0;
  for (const o of [new A(), new B(), new C(), new D()]) {
    for (let i = 0; i < 400; i++) s += get(o);
    r.push(s);
  }
  return r.join();
}
t()`

	for _, pol := range []string{"recsize=0", "recsize=5", "norecsize=5"} {
		withO2Policy(parseO2Policy(pol), func() {
			o2PolicyKnob.admit = false

			before := o2Snapshot()
			assert.Equal(t, interpCase(t, src), runO2Case(t, src))
			after := o2Snapshot()

			rec, capped := after.Recompiles-before.Recompiles, after.Capped-before.Capped
			if pol == "norecsize=5" {
				require.Equal(t, 1, after.Invalidations-before.Invalidations)
				assert.Zero(t, rec)
				assert.Equal(t, 1, capped)

				return
			}

			require.Equal(t, 2, after.Invalidations-before.Invalidations, "%s: invalidations", pol)
			assert.Equal(t, 1, rec, "%s: recompiles", pol)

			// (Without recsize the second invalidation, from four shapes,
			// gives get up as megamorphic, not for the cap.)
			if pol == "recsize=5" {
				assert.Equal(t, 1, capped, "%s: given up after one recompile", pol)
			} else {
				assert.Zero(t, capped, "%s: given up after one recompile", pol)
			}
		})
	}
}

func TestMIRO2PolicyDefaults(t *testing.T) {
	p := parseO2Policy("")
	assert.True(t, !p.noCompanions && p.memberDirect && p.genOnce)
	assert.Equal(t, o2InstsPerCall, p.callDiv)
	assert.Equal(t, o2RecompileSize, p.recSize)
	assert.Equal(t, o2NoRecompileSize, p.noRecSize)
	assert.True(t, p.numberHints)

	assert.True(t, parseO2Policy("nocompanions").noCompanions)
	old := parseO2Policy("old")
	assert.False(t, old.noCompanions || old.memberDirect || old.genOnce)
	assert.Zero(t, old.callDiv+old.recSize+old.noRecSize)
	assert.False(t, old.numberHints)
}

// TestMIRO2Companions checks O2 everywhere's direct calls to companions
// (a callee compiled in another batch, of which the caller's batch has a
// Tier 1.5 copy): by default O2 code calls the copy; with nocompanions it
// calls the callee through its slot, and with
// memberdirect a direct call to a function outside the batch is no
// benefit, so a caller with nothing else is declined. A synchronous
// compile's batch is the function and its companions.
func TestMIRO2Companions(t *testing.T) {
	src := `
function C(x) { this.x = x; }
function leaf(o, i) {
  let s = i;
  s = (s * 3 + i) & 1023; s = (s * 4 + i) & 1023; s = (s * 5 + i) & 1023; s = (s * 6 + i) & 1023;
  s = (s * 7 + i) & 1023; s = (s * 8 + i) & 1023; s = (s * 9 + i) & 1023; s = (s * 10 + i) & 1023;
  s = (s * 11 + i) & 1023; s = (s * 12 + i) & 1023; s = (s * 13 + i) & 1023; s = (s * 14 + i) & 1023;
  s = (s * 15 + i) & 1023; s = (s * 16 + i) & 1023; s = (s * 17 + i) & 1023; s = (s * 18 + i) & 1023;
  return s + o.x + o.x;
}
function caller(o) { let s = 0; for (let i = 0; i < 4; i++) s += leaf(o, i); return s; }
function t() { const c = new C(2); let s = 0; for (let i = 0; i < 300; i++) s += caller(c); return s; }
t()`

	for _, pol := range []string{"anydirect", "nocompanions,anydirect", "nocompanions,memberdirect"} {
		withO2Policy(parseO2Policy(pol), func() {
			before, r0 := o2Snapshot(), o2Rejects()
			assert.Equal(t, interpCase(t, src), runO2Case(t, src))
			after, r1 := o2Snapshot(), o2Rejects()

			direct := after.DirectCalls - before.DirectCalls
			declined := r1["admission: declined"] - r0["admission: declined"]

			switch pol {
			case "anydirect":
				assert.Positive(t, direct, "%s: no direct call to the companion", pol)
				assert.Zero(t, declined, "%s: declined", pol)
			case "nocompanions,anydirect":
				assert.Zero(t, direct, "%s: a direct call to the companion", pol)
				assert.Zero(t, declined, "%s: declined", pol)
			default:
				assert.Zero(t, direct, "%s: a direct call to the companion", pol)
				assert.Positive(t, declined, "%s: the caller is not declined", pol)
			}
		})
	}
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

		v, b, err := Eval(ctx, rt, defs+"\n0", EvalConfig{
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

// A proactively promoted target can lack ICs entirely. It has no o2Input
// on which to mark a decline. Its binding still determines eligibility.
func TestMIRO2OnlyMissingInput(t *testing.T) {
	m := &specManager{}
	target := &specEntry{}
	group, items, _, declined := m.o2BatchItems([]specJob{
		{bcPtr: 1, entry: target},
	})
	require.Empty(t, group)
	require.Empty(t, items)
	require.Len(t, declined, 1)
	assert.Same(t, target, declined[0])
}

// Shape changes outside a dense loop should not invalidate its fast
// entry. The local fallback must still observe getters and setters.
func TestMIRO2ArrayFieldMiss(t *testing.T) {
	const src = `
function sum(o) {
  const a = o.data;
  let s = 0;
  for (let i = 0; i < 4; i++) s += a[i];
  o.total = s;
  return s;
}
function t() {
  const a = {data:[1,2,3,4],total:0};
  const b = {extra:0,data:[2,3,4,5],total:0};
  let calls = 0;
  const c = {get data(){calls++;return b.data},set total(x){calls+=x}};
  let s = 0;
  for(let i=0;i<100;i++) s+=sum(a);
  for(let i=0;i<100;i++) s+=sum(b);
  s+=sum(c);
  return [s,a.total,b.total,calls].join();
}
t()`
	withO2Policy(parseO2Policy(""), func() {
		before := o2Snapshot()
		assert.Equal(t, interpCase(t, src), runO2Case(t, src))
		after := o2Snapshot()
		require.Positive(t, after.Loops.Versioned-before.Loops.Versioned)
		assert.Equal(t, before.Invalidations, after.Invalidations)
	})
}

func TestMIRO2RetryInstall(t *testing.T) {
	e := o2EntryState{ready: true}
	assert.True(t, e.retryInstall(), "first speculative load")
	e.recompiles++
	assert.False(t, e.retryInstall(), "shared cap with replacements")

	e = o2EntryState{recompiles: 1}
	assert.False(t, e.retryInstall(), "non-O2 result")
	e.ready = true
	assert.True(t, e.retryInstall())
	assert.False(t, e.retryInstall(), "at most once per function")
}

func TestMIRO2LargeInlineMiss(t *testing.T) {
	const src = `
function read(o) {return o.x + 1}
function f(o, a) {return read(o) + a.p + a.q}
function t() {
 const a = {p:2,q:3}, b={x:3}, c={z:1,x:10};
 let n=0;
 for(let i=0;i<200;i++) n+=f(b,a);
 for(let i=0;i<200;i++) n+=f(c,a);
 return n;
}
t()`
	withO2Policy(parseO2Policy("norecsize=5"), func() {
		before := o2Snapshot()
		assert.Equal(t, interpCase(t, src), runO2Case(t, src))
		after := o2Snapshot()
		require.Positive(t, after.Inlined-before.Inlined)
		assert.Equal(t, 1, after.Recompiles-before.Recompiles)
		assert.Equal(t, 1, after.Invalidations-before.Invalidations)
	})
}

func TestMIRO2LengthLoopMiss(t *testing.T) {
	const src = `
function scan(o) {
  let sum = 0;
  for (let i=0; i<o.text.length; i++) sum += o.text.charCodeAt(i);
  o.total = sum;
  return sum;
}
const a = {text:"ab",total:0}, b = {extra:0,text:"xyz",total:0};
let n = 0;
for (let i=0;i<100;i++) n += scan(a);
for (let i=0;i<100;i++) n += scan(b);
let calls = 0;
const c = {get text(){calls++;return "x"},set total(x){calls+=x}};
[n,scan(c),calls,a.total,b.total].join()`
	withO2Policy(parseO2Policy("norecsize=10"), func() {
		before := o2Snapshot()
		assert.Equal(t, interpCase(t, src), runO2Case(t, src))
		after := o2Snapshot()
		require.Positive(t, after.Intrinsics-before.Intrinsics)
		assert.Equal(t, before.Invalidations, after.Invalidations)
	})
}

func TestMIRO2SpeculateThreshold(t *testing.T) {
	withO2Policy(parseO2Policy(""), func() {
		assert.Equal(t, uint32(1024), speculateThreshold(0, false))
		assert.Equal(t, DefaultSpeculateThreshold, speculateThreshold(0, true))
		assert.Equal(t, uint32(256), speculateThreshold(256, false))

	})
}

// Change an unrelated prototype after the snapshot but before the first
// asynchronous install. The stale code must never become live.
func TestMIRO2FirstInstallEpoch(t *testing.T) {
	const src = `
function recur(n) { return n ? 1 + recur(n-1) : 0 }
function run(n) { let sum=0; for(let i=0;i<n;i++) sum+=recur(3); return sum }
`
	ctx := context.Background()
	rt, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)
	defer func() { require.NoError(t, rt.Close()) }()

	v, b, err := Eval(ctx, rt, src, EvalConfig{NonStrict: true, SpeculateThreshold: 32})
	require.NoError(t, err)
	v.Free()
	defer func() { require.NoError(t, b.Close()) }()

	run := func(js, want string) {
		t.Helper()
		v, err := rt.Eval(ctx, js, qngg.WithNonStrict())
		require.NoError(t, err)
		defer v.Free()
		require.Equal(t, want, v.String())
	}

	var e *specEntry
	for _, entry := range b.specMgr.bySlot {
		if entry.fn().Line == 2 {
			e = entry
			break
		}
	}
	require.NotNil(t, e)

	waitReady := func() {
		t.Helper()
		require.Equal(t, specQueued, e.state)
		select {
		case batch := <-b.specMgr.readyCh:
			b.specMgr.applyBatchResult(batch)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for recursive function")
		}
		require.Equal(t, specReady, e.state)
		require.NotEmpty(t, e.readyChecks)
	}

	// Four recursive entries per iteration. Stop exactly at each budget
	// boundary so the worker cannot win a race to install the result.
	run("run(8)", "24")
	waitReady()
	oldSlot := e.specSlot
	require.NotZero(t, oldSlot)

	run("Object.prototype.extra=1; run(4)", "12")
	require.False(t, e.o2.live)
	require.Equal(t, specIdle, e.state)

	run("run(1024)", "3072")
	waitReady()
	require.NotEqual(t, oldSlot, e.specSlot)
	run("run(4)", "12")
	require.True(t, e.o2.live)
	run("run(8)", "24")
	require.Zero(t, e.o2.recompiles)
}
