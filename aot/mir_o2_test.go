package aot

import (
	"context"
	"encoding/binary"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/mir/opt"
	"github.com/ironpark/qngg/internal/aotbridge"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// o2Cases exercise MIR O2's speculation: each warms its functions up on
// one set of shapes, then breaks what the feedback said (new shapes,
// prototype changes, getters, deletes, writes to watched globals) and
// returns a string the interpreter must reproduce.
var o2Cases = map[string]string{
	"own-poly": `
function P(x, y) { this.x = x; this.y = y; }
function Q(y, x) { this.y = y; this.x = x; }
function sum(o) { return o.x + o.y + o.x; }
function set(o, v) { o.x = v; return o.x; }
function t() {
  const r = []; const p = new P(1, 2), q = new Q(3, 4);
  for (let i = 0; i < 40; i++) { r.push(sum(p), sum(q), set(p, i), set(q, -i)); }
  r.push(sum({ x: "a", y: "b" }), set({ y: 1 }, 7), sum({ get x() { return 9; }, y: 1 }));
  const fz = Object.freeze(new P(5, 6)); r.push(set(fz, 1), fz.x);
  delete p.x; r.push(sum(p), set(p, 3), sum(p));
  return r.join();
}
t()`,
	"proto": `
function A() { this.k = 1; }
A.prototype.m = 10; A.prototype.f = function () { return this.k + this.m; };
function B() { this.k = 2; }
B.prototype = Object.create(A.prototype);
function get(o) { return o.m + o.f(); }
function t() {
  const r = []; const a = new A(), b = new B();
  for (let i = 0; i < 40; i++) r.push(get(a), get(b));
  A.prototype.m = 20; r.push(get(a), get(b));
  B.prototype.m = 30; r.push(get(a), get(b));
  a.m = 5; r.push(get(a), get(b));
  Object.defineProperty(A.prototype, "m", { get() { return 99; } }); r.push(get(new A()), get(b));
  Object.setPrototypeOf(b, { m: 1, f() { return 2; } }); r.push(get(b));
  return r.join();
}
t()`,
	"gconst": `
var K = 3; const C = 4.5; let L = true;
function k() { return K + C + (L ? 1 : 0); }
function t() {
  const r = [];
  for (let i = 0; i < 40; i++) r.push(k());
  K = 7; r.push(k()); L = false; r.push(k());
  globalThis.K = "s"; r.push(k()); delete globalThis.K; try { r.push(k()); } catch (e) { r.push(e.name); }
  return r.join();
}
t()`,
	"clobber": `
function C0() { this.x = 1; this.y = 2; }
function move(o) { delete o.x; o.z = 3; o.x = 4; }
function rd(o, g) { const a = o.x; g(o); return a + o.x + o.y; }
function t() {
  // Five callees: rd's call is megamorphic, inlined by neither tier.
  const r = []; const n = [() => {}, () => 0, () => 1, () => 2, () => 3];
  for (let i = 0; i < 40; i++) r.push(rd(new C0(), n[i % 5]));
  for (let i = 0; i < 3; i++) r.push(rd(new C0(), move));
  return r.join();
}
t()`,
	"valueof": `
function V() { this.a = 1; this.b = 2; }
function f(o, w) { const x = o.a; const s = x + w; return s + o.a + o.b; }
function t() {
  const r = []; const v = new V();
  for (let i = 0; i < 40; i++) r.push(f(v, i));
  const w = { valueOf() { delete v.a; v.c = 0; v.a = 100; return 1; } };
  r.push(f(v, w), f(v, 1));
  return r.join();
}
t()`,
	"held-across-deopt": `
function H(s) { this.x = s; }
function P() { this.y = 1; }
function f(o, p) { var a = typeof o.x; var b = p.y; return o.x + a + b; }
function t() {
  const r = []; const o = new H(["he", "ld"].join("")), q = new P();
  for (let i = 0; i < 40; i++) r.push(f(o, q));
  for (let i = 0; i < 3; i++) r.push(f(o, { z: i, y: 2 }), f(new H([i, "x"].join("")), q));
  return r.join();
}
t()`,
	"loop": `
function Acc() { this.n = 0; this.s = 0; }
function run(a, xs) { for (let i = 0; i < xs.length; i++) { a.s += xs[i]; a.n++; } return a.s / a.n; }
function t() {
  const r = []; const xs = [1, 2, 3, 4, 5, 6, 7, 8];
  for (let i = 0; i < 40; i++) r.push(run(new Acc(), xs));
  const odd = new Acc(); odd.extra = 1; r.push(run(odd, xs), run({ n: 0, s: "" }, xs));
  return r.join();
}
t()`,
}

// runO2Case evaluates src with MIR O2 speculating synchronously after a
// few calls and returns its result, with leak checking.
func runO2Case(t *testing.T, src string) string {
	t.Helper()

	ctx := context.Background()
	rejected := specCompiles.snapshot().Rejected

	rt, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)

	v, b, err := EvalBaseline(ctx, rt, src, BaselineConfig{
		NonStrict: true, SpeculateThreshold: 8, SyncSpeculate: true,
	})
	require.NoError(t, err)

	got := v.String()
	v.Free()
	require.NoError(t, b.Close())
	require.NoError(t, rt.Close())
	require.Equal(t, rejected, specCompiles.snapshot().Rejected, "Wasmtime rejected a speculative module")

	return got
}

func interpCase(t *testing.T, src string) string {
	t.Helper()

	rt, err := qngg.New()
	require.NoError(t, err)

	defer func() { require.NoError(t, rt.Close()) }()

	v, err := rt.Eval(context.Background(), src, qngg.WithNonStrict())
	require.NoError(t, err)

	defer v.Free()

	return v.String()
}

func o2Compiled() int {
	o2Counters.mu.Lock()
	defer o2Counters.mu.Unlock()

	return o2Counters.Compiled
}

// withO2 runs f with MIR O2 on (and no other test of this package may
// run in parallel with it: the mode, the poison and the GVN options are
// globals).
func withO2(f func()) {
	mirOverride.Store(mirO2)
	defer mirOverride.Store(0)

	// The tests are about O2's code: it takes every function it can.
	old, oldPolicy := o2DeferToTier15, o2PolicyKnob
	o2DeferToTier15, o2PolicyKnob.admit = false, false

	defer func() { o2DeferToTier15, o2PolicyKnob = old, oldPolicy }()

	f()
}

// TestMIRO2Defer checks that O2's policy leaves to Tier 1.5 a function
// with a loop baseline versions and O2 does not (a remainder), and ones
// where Tier 1.5 inlines a call (o2CallsLeft).
func TestMIRO2Defer(t *testing.T) {
	withO2(func() {
		o2DeferToTier15 = true

		rejects := func() map[string]int {
			o2Counters.mu.Lock()
			defer o2Counters.mu.Unlock()

			return maps.Clone(o2Counters.Rejects)
		}

		before, sBefore := rejects(), o2Snapshot()
		src := o2Cases["loop"] + `
function M(a) { this.a = a; }
function rem(m) { const xs = m.a; let s = 0; for (let i = 0; i < xs.length; i++) s += xs[i] % 3; return s; }
for (let i = 0; i < 40; i++) rem(new M([1, 2, 3, 4, 5]));
function V(x) { this.x = x; } V.prototype.get = function () { return this.x; };
V.prototype.kind = function () { return typeof this.x; };
function g(v) { return v.get() + v.x; }
function k(v) { return v.kind() + v.x; }
function m(v) { return Math.sqrt(v.x) + v.x; }
for (let i = 0; i < 40; i++) { g(new V(i)); k(new V(i)); m(new V(i)); }
`
		assert.Equal(t, interpCase(t, src), runO2Case(t, src))

		after, sAfter := rejects(), o2Snapshot()
		for _, why := range []string{"versioned loop", "tier 1.5 inlines"} {
			assert.Positive(t, after["deferred: "+why]-before["deferred: "+why], why)
		}

		assert.Zero(t, sAfter.Inlined-sBefore.Inlined, "O2 inlined by policy")
	})
}

// TestMIRO2Parity checks each case against the interpreter, and that O2
// compiled some of its functions.
func TestMIRO2Parity(t *testing.T) {
	withO2(func() {
		for _, name := range slices.Sorted(maps.Keys(o2Cases)) {
			src := o2Cases[name]
			t.Run(name, func(t *testing.T) {
				want := interpCase(t, src)
				before := o2Compiled()
				assert.Equal(t, want, runO2Case(t, src))
				assert.Positive(t, o2Compiled()-before, "O2 compiled nothing")
			})
		}
	})
}

// poisonFeedback perturbs what O2's guards check: it drops, reorders and
// renames ways (a shape id no object has), changes site states and value
// hints and drops constants. It never invents a slot, a holder or a
// constant, which O2 trusts once a shape matches.
func poisonFeedback(rng *rand.Rand, fb *opt.Feedback) {
	for i := range fb.Sites {
		sf := &fb.Sites[i]

		switch rng.IntN(8) {
		case 0:
			sf.State, sf.Ways = opt.SiteMega, nil
		case 1:
			sf.State, sf.Ways = opt.SiteEmpty, nil
		case 2:
			if len(sf.Ways) > 0 {
				sf.Ways = sf.Ways[:rng.IntN(len(sf.Ways))]
			}
		case 3:
			rng.Shuffle(len(sf.Ways), func(a, b int) { sf.Ways[a], sf.Ways[b] = sf.Ways[b], sf.Ways[a] })
		case 4:
			for k := range sf.Ways {
				if rng.IntN(2) == 0 {
					sf.Ways[k].Shape = 0x7ff00000 + rng.Uint32N(1<<16)
				}
			}
		case 5:
			for k := range sf.Ways {
				sf.Ways[k].ValHint = uint8(rng.IntN(8))
			}
		case 6:
			sf.GConst = nil
		default:
		}
	}
}

// TestMIRO2FeedbackPoisoning runs the cases with poisoned feedback: the
// guards must keep every result the interpreter's.
func TestMIRO2FeedbackPoisoning(t *testing.T) {
	withO2(func() {
		defer func() { o2Poison = nil }()

		for seed := range uint64(6) {
			rng := rand.New(rand.NewPCG(seed, 7))
			o2Poison = func(fb *opt.Feedback) { poisonFeedback(rng, fb) }

			for _, name := range slices.Sorted(maps.Keys(o2Cases)) {
				src := o2Cases[name]
				assert.Equal(t, interpCase(t, src), runO2Case(t, src), "%s, seed %d", name, seed)
			}
		}
	})
}

// TestMIRO2GVNMutation checks that the cases catch a GVN that ignores
// MayRunJS: a call that moves a property must not let a shape load (and
// the slot load it guards) be reused past it.
func TestMIRO2GVNMutation(t *testing.T) {
	withO2(func() {
		o2GVN.IgnoreRunJS = true
		defer func() { o2GVN.IgnoreRunJS = false }()

		src := o2Cases["clobber"]
		assert.NotEqual(t, interpCase(t, src), runO2Case(t, src), "the mutation must change a result")
	})
}

// o2Snapshot returns a copy of the O2 counters.
func o2Snapshot() o2Stats {
	s := o2Counters
	s.mu.Lock()
	defer s.mu.Unlock()

	loops := s.Loops
	loops.Rejects = maps.Clone(s.Loops.Rejects)
	esc := s.Escape
	esc.Escapes = maps.Clone(s.Escape.Escapes)

	return o2Stats{
		Funcs: s.Funcs, Compiled: s.Compiled, Spec: s.Spec,
		Invalidations: s.Invalidations, Recompiles: s.Recompiles, NoSpec: s.NoSpec, Capped: s.Capped, Generic: s.Generic,
		DirectCalls: s.DirectCalls, Installed: s.Installed, Unverified: s.Unverified,
		Inlined: s.Inlined, InlinedValues: s.InlinedValues, Intrinsics: s.Intrinsics, M4aCallDefers: s.M4aCallDefers,
		FastEntries: s.FastEntries, Build: s.Build, Passes: s.Passes, Codegen: s.Codegen, WasmBytes: s.WasmBytes,
		Loops: loops, Rejects: maps.Clone(s.Rejects),
		Ctors: s.Ctors, Escape: esc, ThrowDeopts: s.ThrowDeopts,
	}
}

// TestMIRO2Invalidation checks the policy: a function whose guards keep
// failing is reverted to Tier 1, recompiled with the failing instruction
// with a slow-path guard, and then stays put; results match the interpreter throughout.
func TestMIRO2Invalidation(t *testing.T) {
	src := `
function A() { this.x = 1; } function B() { this.y = 0; this.x = 2; }
function get(o) { return o.x + 1; }
function t() {
  const r = []; let s = 0; const a = new A(), b = new B();
  for (let i = 0; i < 40; i++) s += get(a);
  r.push(s);
  for (let i = 0; i < 400; i++) s += get(i & 1 ? a : b);
  r.push(s);
  return r.join();
}
t()`

	withO2(func() {
		before := o2Snapshot()
		assert.Equal(t, interpCase(t, src), runO2Case(t, src))
		after := o2Snapshot()

		assert.Positive(t, after.Spec.Deopting-before.Spec.Deopting, "no deopting guard")
		assert.Equal(t, 1, after.Invalidations-before.Invalidations, "invalidations")
		assert.Equal(t, 1, after.Recompiles-before.Recompiles, "recompiles")
		assert.Positive(t, after.NoSpec-before.NoSpec, "the failing get must get a slow guard")
	})
}

// TestMIRO2DeoptFreeMutation checks that an O2 deopt releases what the
// compiled code held and the interpreter's frame does not: dropping those
// releases (the Frees of the deopt blocks) must leak objects.
func TestMIRO2DeoptFreeMutation(t *testing.T) {
	// f reuses o.x past the guard of p.y; each deopt there holds a new
	// object the frame does not.
	const src = `
function H(s) { this.x = s; }
function P() { this.y = 1; }
function f(o, p) { var a = typeof o.x; var b = p.y; return o.x.k + a + b; }
const q = new P(), h = new H({ k: 0 });
for (let i = 0; i < 40; i++) f(h, q);
for (let i = 0; i < 20; i++) f(new H({ k: i }), { z: i, y: 2 });
"done"`

	objects := func() int64 {
		rt, err := qngg.New()
		require.NoError(t, err)

		defer func() { require.NoError(t, rt.Close()) }()

		v, b, err := EvalBaseline(context.Background(), rt, src, BaselineConfig{
			NonStrict: true, SpeculateThreshold: 8, SyncSpeculate: true,
		})
		require.NoError(t, err)
		require.Equal(t, "done", v.String())
		v.Free()
		require.NoError(t, b.Close())

		rt.GC()

		return rt.MemoryUsage().ObjectCount
	}

	withO2(func() {
		clean := objects()

		o2DropDeoptFree = true
		defer func() { o2DropDeoptFree = false }()

		before := o2DroppedDeoptFree.Load()
		mutated := objects()

		require.Positive(t, o2DroppedDeoptFree.Load()-before, "no deopt had a value to free")
		assert.GreaterOrEqual(t, mutated-clean, int64(4), "dropping a deopt's frees must leak (%d vs %d objects)",
			mutated, clean)
	})
}

// TestMIRO2DeoptStress runs the cases with the deopt stress mode's guards
// in O2 code firing at random: every resume from O2 code must keep the
// interpreter's results. The stress state is configured once the
// functions are compiled to Tier 1 (with it on, Tier 1 would not
// speculate).
func TestMIRO2DeoptStress(t *testing.T) {
	ctx := context.Background()

	withO2(func() {
		o2StressGuards = true
		defer func() { o2StressGuards = false }()

		for _, name := range slices.Sorted(maps.Keys(o2Cases)) {
			src := o2Cases[name]
			defs := strings.TrimSuffix(strings.TrimSpace(src), "t()")
			want := interpCase(t, src)

			for seed := range uint64(4) {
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

				fired := deoptStressFired(t, host)
				require.NoError(t, b.Close())
				require.NoError(t, rt.Close())
				assert.Positive(t, fired, "%s: no stress deopt from MIR code", name)
			}
		}
	})
}

// enableO2Stress seeds host's deopt stress state to fire a fifth of the
// stress checks.
func enableO2Stress(t *testing.T, host aotbridge.Host, seed uint64) {
	t.Helper()

	addr := deoptStressStateAddr(host)
	require.NotZero(t, addr)

	var buf [deoptStateOffDepth]byte

	binary.LittleEndian.PutUint64(buf[deoptStateOffPRNG:], deoptStressPRNGSeed(seed+1))
	binary.LittleEndian.PutUint64(buf[deoptStateOffThreshold:], uint64(1<<32)/5)
	binary.LittleEndian.PutUint32(buf[deoptStateOffFlags:], deoptStressKnobEnabled)
	require.NoError(t, host.Memory().Write(addr, buf[:]))
}

// deoptStressFired returns the resumes from MIR code host's stress state
// counted.
func deoptStressFired(t *testing.T, host aotbridge.Host) uint64 {
	t.Helper()

	addr := deoptStressStateAddr(host)
	k := uint32(deoptStressNumStats + 1) // mir_resumes

	raw, err := host.Memory().Read(addr+deoptStateOffStats+8*k, 8)
	require.NoError(t, err)

	return binary.LittleEndian.Uint64(raw)
}

// TestTier15PurePrefixValueOf is the Tier 1.5 bug the O2 cases found: its
// pure-prefix field unboxing deopts by running the call again from the
// start (analyzePurePrefix), and it used to count an add, a get and other
// ops that may run JavaScript (valueOf, getters) as free of side effects,
// so a valueOf that ran before the guard failed ran twice (940,203).
// speculate_restart_test.go has the other cases.
func TestTier15PurePrefixValueOf(t *testing.T) {
	src := `
function V() { this.a = 1; this.b = 2; }
function f(o, w) { const x = o.a; const s = x + w; return s + o.a + o.b; }
const v = new V(); let r = 0;
for (let i = 0; i < 40; i++) r += f(v, i);
const w = { valueOf() { delete v.a; v.c = 0; v.a = 100; return 1; } };
[r, f(v, w)].join()`

	mirOverride.Store(-1)
	defer mirOverride.Store(0)

	assert.Equal(t, interpCase(t, src), runO2Case(t, src))
}

// TestMIRO2RecompileCap checks that a function whose O2 code is
// invalidated more than o2MaxRecompiles times stays in Tier 1. The
// mixed-tier control exercises the old Tier 1.5 handoff (M4b).
func TestMIRO2RecompileCap(t *testing.T) {
	src := `
const K1 = 1, K2 = 2;
function A() { this.x = 1; } function B() { this.y = 0; this.x = 2; }
function get(a, b, c, d) { return a.x + b.x + c.x + d.x + K1 + K2; }
function t() {
  const r = []; const a = new A(), b = new B();
  let s = 0;
  for (let i = 0; i < 40; i++) s += get(a, a, a, a);
  r.push(s);
  for (let k = 0; k < 4; k++) {
    for (let i = 0; i < 400; i++) {
      const o = i & 1 ? a : b;
      s += get(k == 0 ? o : a, k == 1 ? o : a, k == 2 ? o : a, k == 3 ? o : a);
    }
    r.push(s);
  }
  return r.join();
}
t()`

	for _, mixed := range []bool{false, true} {
		withO2(func() {
			o2PolicyKnob.t15GiveUp = mixed
			before, sBefore := o2Snapshot(), specCompiles.snapshot()
			assert.Equal(t, interpCase(t, src), runO2Case(t, src))
			after, sAfter := o2Snapshot(), specCompiles.snapshot()

			assert.Equal(t, o2MaxRecompiles+1, after.Invalidations-before.Invalidations, "invalidations")
			assert.Equal(t, o2MaxRecompiles, after.Recompiles-before.Recompiles, "recompiles")
			assert.Equal(t, 1, after.Capped-before.Capped, "capped")

			base := (sAfter.Funcs - sAfter.AltFuncs) - (sBefore.Funcs - sBefore.AltFuncs)
			if mixed {
				assert.Positive(t, base, "Tier 1.5 must compile the function O2 gave up")
			} else {
				assert.Zero(t, base, "O2 give-up must stay in Tier 1")
			}
		})
	}
}

// TestMIRO2DirectCalls checks that O2 code calls the functions of its
// batch directly (Tier 1.5's direct call targets: a callee with a loop,
// which Tier 1.5 does not inline, and self recursion), with the
// interpreter's results.
func TestMIRO2DirectCalls(t *testing.T) {
	src := `
function sum(n, k) { let s = 0; for (let i = 0; i < n; i++) s += i * k; return s; }
function fib(n) { return n < 2 ? n : fib(n - 1) + fib(n - 2); }
function t() {
  let s = 0;
  for (let i = 0; i < 300; i++) s += sum(i & 7, 3);
  return s + ":" + fib(18);
}
t()`

	withO2(func() {
		before := o2Snapshot()
		assert.Equal(t, interpCase(t, src), runO2Case(t, src))
		after := o2Snapshot()
		assert.Positive(t, after.DirectCalls-before.DirectCalls, "no direct call from O2 code")
		assert.Positive(t, after.Installed-before.Installed, "no O2 code installed")
		assert.Zero(t, after.Unverified-before.Unverified, "O2 code failed its live checks")
	})
}

// TestMIRO2DirectCallRecompile checks that a direct call of O2 code calls
// the callee's latest code. drive and get are compiled in one batch
// (asynchronously: the test calls drive, and so get, from Go, so the two
// get hot together), drive calling get directly; get then deopts on a new
// shape, is invalidated and compiled again, and drive, whose module still
// has get's first code, must not call that code: it would deopt on every
// call with the new shape and invalidate get once more. It calls get's
// new code through get's fast cell. get takes 5 arguments, more than Tier
// 1.5 inlines and than the fixed call helpers take. drive is O2 code, or
// Tier 1.5 code (O2 limited to get, whose source starts at line 3).
func TestMIRO2DirectCallRecompile(t *testing.T) {
	for _, tc := range []struct {
		name  string
		lines map[int]bool
		split bool
	}{{"O2 caller", nil, false}, {"Tier 1.5 caller", map[int]bool{3: true}, false}, {"later O2 caller", nil, true}} {
		t.Run(tc.name, func(t *testing.T) {
			old := o2OnlyLines
			o2OnlyLines = tc.lines

			defer func() { o2OnlyLines = old }()

			testMIRO2DirectCallRecompile(t, tc.lines == nil, tc.split)
		})
	}
}

func testMIRO2DirectCallRecompile(t *testing.T, o2Caller, split bool) {
	t.Helper()

	src := `
function A() { this.x = 1; } function B() { this.y = 0; this.x = 2; }
function get(o, n, p, q, r) { return o.x * o.x + o.x * n + p + q + r; }
function drive(o, j) { return get(o, 3, j, 1, 2) + j; }
var a = new A(), b = new B(), total = 0, j = 0;
`

	if split {
		// Calling another function excludes get from companion copies. Prime
		// gets hot first and promotes get. Start drive only after installation
		// to force a different module regardless of worker timing.
		src = strings.Replace(src, " + p + q + r;", " + sum(p,q,r);", 1) + `
function sum(p,q,r) { return p+q+r; }
function prime(o,j) { return j & 1 ? get(o, 3, j, 1, 2) + j : 0; }
`
	}
	// O2 installs get (and drive, when O2 compiles it) once, then get again.
	first, direct := 1, 0
	if o2Caller {
		first, direct = 2, 1
	}

	withO2(func() {
		// Stress guards, which fire once the test enables the stress mode.
		o2StressGuards = true
		defer func() { o2StressGuards = false }()

		ctx := context.Background()

		rt, err := qngg.New(qngg.WithLeakCheck())
		require.NoError(t, err)

		defer func() { require.NoError(t, rt.Close()) }()

		v, bind, err := EvalBaseline(ctx, rt, src, BaselineConfig{NonStrict: true, SpeculateThreshold: 64})
		require.NoError(t, err)
		v.Free()

		defer func() { require.NoError(t, bind.Close()) }()

		var calls strings.Builder

		run := func(k int) {
			call := fmt.Sprintf("total += drive(%s, j++);\n", map[bool]string{true: "a", false: "j & 1 ? a : b"}[k == 0])
			if k < 0 {
				call = "total += prime(a, j++);\n"
			}
			calls.WriteString(call)

			v, err := rt.Eval(ctx, call, qngg.WithNonStrict())
			require.NoError(t, err)
			v.Free()
		}

		before := o2Snapshot()
		until := func(what string, k int, done func(d *o2Stats) bool) {
			for range 1000 {
				run(k)

				s := o2Snapshot()
				if done(&o2Stats{
					DirectCalls: s.DirectCalls - before.DirectCalls, Installed: s.Installed - before.Installed,
					Invalidations: s.Invalidations - before.Invalidations, Recompiles: s.Recompiles - before.Recompiles,
				}) {
					return
				}

				time.Sleep(5 * time.Millisecond)
			}

			t.Fatalf("timed out waiting for %s", what)
		}

		if split {
			until("prime and get", -1, func(d *o2Stats) bool { return d.Installed >= 2 && d.DirectCalls >= 1 })
			_, fast, _ := o2FastCellAt(t, rt, 3)
			require.NotZero(t, fast)
			before = o2Snapshot()
			first = 1
		}
		until("get (and drive) in O2, drive calling get directly", 0, func(d *o2Stats) bool {
			return d.DirectCalls >= direct && d.Installed >= first
		})
		until("get recompiled", 1, func(d *o2Stats) bool { return d.Recompiles > 0 && d.Installed >= first+1 })

		host, err := aotbridge.HostFor(rt)
		require.NoError(t, err)

		deopts := func() (n int) {
			counts, err := deoptSiteCounts(host, deoptStressStateAddr(host))
			require.NoError(t, err)

			for _, c := range counts {
				n += int(c.Count)
			}

			return n
		}

		d0 := deopts()

		for range 50 {
			run(1)
		}

		after := o2Snapshot()
		assert.Equal(t, 1, after.Invalidations-before.Invalidations, "invalidations")
		assert.Zero(t, deopts()-d0, "deopts after get's recompile (old code called)")

		// drive's module calls get's new code through get's fast cell:
		// its stress deopts come from a fast-ABI entry.
		slot, fast, live := o2FastCellAt(t, rt, 3)
		assert.NotZero(t, fast, "get's fast cell has no fast-ABI entry")
		assert.Equal(t, live, slot, "get's fast cell is not its live code's")

		enableO2Stress(t, host, 1)

		f0 := mirDeoptStat(t, host, "fast_abi")

		for range 30 {
			run(1)
		}

		assert.Positive(t, mirDeoptStat(t, host, "fast_abi")-f0, "drive did not call get's new fast-ABI entry")

		got, err := rt.Eval(ctx, "total", qngg.WithNonStrict())
		require.NoError(t, err)
		assert.Equal(t, interpCase(t, src+calls.String()+"total"), got.String())
		got.Free()
	})
}
