package aot

import (
	"context"
	"encoding/binary"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/internal/aotbridge"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// o2EscapeCases are programs whose hot functions allocate objects of
// constructor templates that O2 scalar-replaces (M4d). Each warms up in a
// loop "for (var k = 0; k < 30; k++)" and o2EscapeReruns calls it again.
var o2EscapeCases = map[string]string{
	// Fields read and written, the objects dead at the end.
	"local": `
function Point(x, y) { this.x = x; this.y = y; }
function t(n) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		var p = new Point(i, i + 1);
		var q = new Point(p.y, p.x);
		p.x = p.x + q.y;
		s += p.x * q.x;
	}
	return s;
}
var r = [];
for (var k = 0; k < 30; k++) r[0] = t(20);
r.join()`,

	// A prototype method inlined on the virtual receiver.
	"method": `
function Vec(x, y, z) { this.x = x; this.y = y; this.z = z; }
Vec.prototype.dot = function (o) { return this.x * o.x + this.y * o.y + this.z * o.z; };
function t(n) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		var a = new Vec(i, 1, 2);
		var b = new Vec(2, i, 1);
		s += a.dot(b);
	}
	return s;
}
var r = [];
for (var k = 0; k < 30; k++) r[0] = t(20);
r.join()`,

	// Class.create's delegated constructors, defaults (a ? a : c) and an
	// inlined method allocating a result.
	"delegated": `
var Class = { create: function () { return function () { this.initialize.apply(this, arguments); }; } };
var V = Class.create();
V.prototype = {
	initialize: function (x, y) { this.x = (x ? x : 0); this.y = (y ? y : 0); },
	add: function (o) { return new V(this.x + o.x, this.y + o.y); },
	len2: function () { return this.x * this.x + this.y * this.y; }
};
function t(n) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		var a = new V(i, 0);
		var b = new V(1, i);
		s += a.add(b).len2();
	}
	return s;
}
var r = [];
for (var k = 0; k < 30; k++) r[0] = t(20);
r.join()`,

	// Objects nested in a virtual object.
	"nested": `
function P(x, y) { this.x = x; this.y = y; }
function L(a, b) { this.a = a; this.b = b; }
function g(v) { return v + 1; }
function t(n) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		var l = new L(new P(i, 1), new P(2, i));
		s += g(l.a.x) * l.b.y + g(l.a.y);
	}
	return s;
}
var r = [];
for (var k = 0; k < 30; k++) r[0] = t(20);
r.join()`,

	// Fields holding references: a fresh object and a string.
	"refs": `
function B(o, s) { this.o = o; this.s = s; }
function f(x) { return x * 2; }
function t(n) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		var b = new B({ v: i }, "k" + i);
		s += f(b.o.v);
		s += f(b.s.length);
	}
	return s;
}
var r = [];
for (var k = 0; k < 30; k++) r[0] = t(20);
r.join()`,

	// A virtual object live across calls (frame states name it) and the
	// same object in two slots.
	"live": `
function P(x, y) { this.x = x; this.y = y; }
function g(v) { return v + 1; }
function t(n) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		var p = new P(i, 2);
		var q = p;
		s += g(p.x) + q.y;
	}
	return s;
}
var r = [];
for (var k = 0; k < 30; k++) r[0] = t(20);
r.join()`,

	// An exception while a virtual object with refcounted fields lives:
	// thrown by a call, caught in the function, or thrown by an inlined
	// callee (a deopt, whose resumed frames throw) to the caller.
	"throws": `
function P(x, y) { this.x = x; this.y = y; }
function chk(j) { if (j < 0) throw new RangeError("neg " + j); return j; }
function t(n, j) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		var p = new P([i], "s" + i);
		s += chk(j) + p.x[0] + p.y.length;
	}
	return s;
}
function u(n, j) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		var p = new P([i], { v: 3 });
		try { s += JSON.parse(j) + p.x[0]; } catch (e) { s += p.y.v; }
	}
	return s;
}
var r = [];
for (var k = 0; k < 30; k++) r[0] = t(20, 1) + u(20, "1");
r.join()`,

	// The prototype is dropped (only Pt.prototype held it) and its memory
	// reused while an object made with it is virtual, in a call neither
	// tier inlines; every third time the call throws then.
	"protodrop": `
function Pt(x, y) { this.x = x; this.y = y; }
Pt.prototype.probe = function (o) { return o.w + this.x * 10 + this.y * 1000; };
var hooks = [function () { return 0; }, function () { return 1; }];
function t(n, o) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		var p = new Pt(i, 2);
		s += hooks[i & 1]();
		s += p.probe(o);
	}
	return s;
}
var r = [];
for (var k = 0; k < 30; k++) r[0] = t(20, { w: 1 });
r.join()`,

	// Identity: one object in two slots and in a field of another, and
	// as an inlined method's this; written through one, read through the
	// others after any deopt.
	"identity": `
function P(x, y) { this.x = x; this.y = y; }
function L(a, b) { this.a = a; this.b = b; }
P.prototype.bump = function (d) { this.x = this.x + d; return this.y; };
function g(v) { return v * 3; }
function t(n) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		var p = new P(i, 1);
		var q = p;
		var l = new L(p, new P(2, i));
		s += g(i);
		q.x = q.x + 10;
		s += p.x + l.a.x;
		l.a.y = 7;
		s += q.y + p.bump(5) + l.a.x + l.b.y;
		s += g(q.x) + p.y;
	}
	return s;
}
var r = [];
for (var k = 0; k < 30; k++) r[0] = t(20);
r.join()`,

	// The prototype changes while an object is virtual, in calls neither
	// tier inlines (polymorphic): reassigned, a setter defined for a
	// field, the old one dropped. Objects made before keep their
	// prototype and own fields.
	"proto": `
function Pt(x, y) { this.x = x; this.y = y; }
Pt.prototype.probe = function (o) { return o.w + this.x * 10 + this.y * 1000; };
var NEWP = { probe: function (o) { return -5; } };
var hooks = [function () { return 0; }, function () { return 1; }];
function t(n, o) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		var p = new Pt(i, 2);
		s += hooks[i & 1]();
		s += p.probe(o);
	}
	return s;
}
var r = [];
for (var k = 0; k < 30; k++) r[0] = t(20, { w: 1 });
r.join()`,
}

var o2EscapeReruns = map[string]string{
	"local":     "for (var k = 0; k < 40; k++) r[k] = t(k % 7); r.join()",
	"method":    "for (var k = 0; k < 40; k++) r[k] = t(k % 7); r.join()",
	"delegated": "for (var k = 0; k < 40; k++) r[k] = t(k % 7); r.join()",
	"nested":    "for (var k = 0; k < 40; k++) r[k] = t(k % 7); r.join()",
	"refs":      "for (var k = 0; k < 40; k++) r[k] = t(k % 7); r.join()",
	"live":      "for (var k = 0; k < 40; k++) r[k] = t(k % 7); r.join()",
	"identity":  "for (var k = 0; k < 40; k++) r[k] = t(k % 7); r.join()",
	"proto": "for (var k = 0; k < 20; k++) r[k] = t(k % 7, { w: k }); " +
		"hooks = [function () { Object.defineProperty(Pt.prototype, 'x', " +
		"{ set: function (v) { r.push('set'); }, get: function () { return 99; }, configurable: true }); return 2; }, " +
		"function () { Pt.prototype = NEWP; return 3; }]; " +
		"for (var k = 0; k < 20; k++) r.push(t(k % 5, { w: k })); r.push(new Pt(1, 2).x); r.join()",
	"throws": "for (var k = 0; k < 60; k++) { try { r[k] = u(k % 5, k % 2 ? '?' : '2') + t(k % 7 + 1, k % 3 ? 1 : -k); } " +
		"catch (e) { r[k] = e.name + e.message; } } r.join()",
	"protodrop": "var junk = [], drops = 0; hooks[1] = function () { " +
		"Pt.prototype = { probe: function (o) { return -7 - o.w; } }; " +
		"for (var j = 0; j < 300; j++) junk.push({ a: j, b: j + 1 }); " +
		"if (++drops % 3 == 0) throw new Error('d' + drops); return 3; }; " +
		"for (var k = 0; k < 20; k++) { try { r.push(t(k % 5 + 2, { w: k })); } catch (e) { r.push(e.message); } } " +
		"r.push(junk.length); r.join()",
}

// o2EscapeStressNeeds are the deopt counters each case's stress runs
// (all seeds) must count.
var o2EscapeStressNeeds = map[string][]string{
	"method":    {"mir_virtual", "mir_inlined"},
	"delegated": {"mir_virtual"},
	"nested":    {"mir_virtual"},
	"refs":      {"mir_virtual"},
	"live":      {"mir_virtual"},
	"throws":    {"mir_virtual", "mir_exception"},
	"protodrop": {"mir_virtual"},
	"identity":  {"mir_virtual", "mir_inlined"},
	"proto":     {"mir_virtual"},
}

func o2EscapeStats() (virtual, ctors int) {
	o2Counters.mu.Lock()
	defer o2Counters.mu.Unlock()

	return o2Counters.Escape.Virtual, o2Counters.Ctors
}

// TestMIRO2Escape checks that O2 allocates the objects of constructor
// templates and scalar-replaces those that do not escape, with the
// interpreter's results and no leak.
func TestMIRO2Escape(t *testing.T) {
	withO2(func() {
		for _, name := range slices.Sorted(maps.Keys(o2EscapeCases)) {
			src := o2EscapeCases[name] + ";\n" + o2EscapeReruns[name]
			want := interpCase(t, src)

			v0, c0 := o2EscapeStats()
			got := runO2Case(t, src)
			v1, c1 := o2EscapeStats()

			assert.Equal(t, want, got, name)
			assert.Positive(t, c1-c0, "%s: no constructor template", name)
			assert.Positive(t, v1-v0, "%s: no virtual object", name)
		}
	})
}

// warmOnly returns the case's source up to its warm-up loop's line.
func warmOnly(t *testing.T, src string) string {
	t.Helper()

	warm := strings.Index(src, "for (var k = 0; k < 30; k++)")
	require.Positive(t, warm)

	return src[:warm+strings.Index(src[warm:], "\n")]
}

// runEscapeStress warms the case up, then runs its rerun with deopt stress
// guards firing at random (seed) and the stress knobs, and returns the
// result and the deopt counters. With leakCheck the runtime must free
// everything.
func runEscapeStress(t *testing.T, name string, seed, fireAt uint64, knobs uint32, leakCheck bool) (string, map[string]uint64, error) {
	t.Helper()

	ctx := context.Background()
	src := warmOnly(t, o2EscapeCases[name])

	var opts []qngg.Option
	if leakCheck {
		opts = append(opts, qngg.WithLeakCheck())
	}

	rt, err := qngg.New(opts...)
	require.NoError(t, err)

	v, b, err := Eval(ctx, rt, src, EvalConfig{NonStrict: true, SpeculateThreshold: 8, SyncSpeculate: true})
	require.NoError(t, err)
	v.Free()

	// Drop shapes retained during warmup so replacing Pt.prototype can
	// still release the original prototype while the object is virtual.
	if name == "protodrop" {
		rt.GC()
	}

	host, err := aotbridge.HostFor(rt)
	require.NoError(t, err)

	// Rarely, so that the deopts happen at every point of the loops.
	addr := deoptStressStateAddr(host)
	require.NotZero(t, addr)

	var cfg [deoptStateOffDepth]byte

	if fireAt != 0 {
		// Once only, at the fireAt-th check from here.
		st, err := DeoptStressStats(rt)
		require.NoError(t, err)
		binary.LittleEndian.PutUint64(cfg[deoptStateOffFireAt:], st["checks"]+fireAt)
	} else {
		binary.LittleEndian.PutUint64(cfg[deoptStateOffPRNG:], deoptStressPRNGSeed(seed+1))
		binary.LittleEndian.PutUint64(cfg[deoptStateOffThreshold:], uint64(1<<32)/40)
	}
	binary.LittleEndian.PutUint32(cfg[deoptStateOffFlags:], deoptStressKnobEnabled)
	require.NoError(t, host.Memory().Write(addr, cfg[:]))

	if knobs != 0 {
		flags, err := host.Memory().Read(addr+deoptStateOffFlags, 4)
		require.NoError(t, err)

		var buf [4]byte
		binary.LittleEndian.PutUint32(buf[:], binary.LittleEndian.Uint32(flags)|knobs)
		require.NoError(t, host.Memory().Write(addr+deoptStateOffFlags, buf[:]))
	}

	got, err := rt.Eval(ctx, o2EscapeReruns[name], qngg.WithNonStrict())

	var res string
	if err == nil {
		res = got.String()
		got.Free()
	}

	st, serr := DeoptStressStats(rt)
	require.NoError(t, serr)

	require.NoError(t, b.Close())

	if cerr := rt.Close(); err == nil {
		err = cerr
	}

	return res, st, err
}

// TestMIRO2EscapeDeoptStress deopts O2 code at random points of every
// state, virtual objects included: they are materialized (nested ones,
// ones in inlined frames, one named by several slots), the results match
// the interpreter's and nothing leaks.
func TestMIRO2EscapeDeoptStress(t *testing.T) {
	withO2(func() {
		o2StressGuards = true
		defer func() { o2StressGuards = false }()

		total := map[string]uint64{}

		for _, name := range slices.Sorted(maps.Keys(o2EscapeCases)) {
			want := interpCase(t, warmOnly(t, o2EscapeCases[name])+";\n"+o2EscapeReruns[name])
			sum := map[string]uint64{}

			for seed := range uint64(4) {
				got, st, err := runEscapeStress(t, name, seed, 0, 0, true)
				require.NoError(t, err, "%s seed %d", name, seed)
				assert.Equal(t, want, got, "%s seed %d", name, seed)

				for k, n := range st {
					sum[k] += n
					total[k] += n
				}
			}

			for _, k := range o2EscapeStressNeeds[name] {
				assert.Positive(t, sum[k], "%s: %s", name, k)
			}

			t.Logf("%-9s virtual %d objects %d inlined %d", name, sum["mir_virtual"], sum["mir_virtual_objects"], sum["mir_inlined"])

			if name == "nested" || name == "identity" {
				// Containers with their nested objects.
				assert.Greater(t, sum["mir_virtual_objects"], sum["mir_virtual"], "%s: one object at a time", name)
			}
		}

		t.Logf("virtual %d objects %d inlined %d exceptions %d", total["mir_virtual"], total["mir_virtual_objects"],
			total["mir_inlined"], total["mir_exception"])
		assert.Positive(t, total["mir_virtual"], "no deopt materialized an object")
		assert.Greater(t, total["mir_virtual_objects"], total["mir_virtual"], "no deopt materialized two objects")
	})
}

// TestMIRO2EscapeDeoptSweep deopts once at each of the first checks of
// the reruns, so that every state of their first iterations
// materializes its objects once.
func TestMIRO2EscapeDeoptSweep(t *testing.T) {
	if testing.Short() {
		t.Skip("one runtime per check")
	}

	withO2(func() {
		o2StressGuards = true
		defer func() { o2StressGuards = false }()

		for _, name := range []string{"live", "nested", "identity", "protodrop", "throws"} {
			want := interpCase(t, warmOnly(t, o2EscapeCases[name])+";\n"+o2EscapeReruns[name])
			virtual := uint64(0)

			for at := uint64(1); at <= 60; at++ {
				got, st, err := runEscapeStress(t, name, 0, at, 0, true)
				require.NoError(t, err, "%s at %d", name, at)
				require.Equal(t, want, got, "%s at %d", name, at)

				virtual += st["mir_virtual"]
			}

			t.Logf("%-9s virtual %d", name, virtual)
			assert.Positive(t, virtual, name)
		}
	})
}

// TestMIRO2EscapeMutations checks that the stress tests see a broken
// materialization: fields paired with the wrong atoms change results, and
// fields taken without their references (a dup skipped) break the
// runtime. The latter corrupts the heap, which may hang it: it runs in a
// child process (TestMIRO2EscapeMutationChild), with a deadline.
func TestMIRO2EscapeMutations(t *testing.T) {
	withO2(func() {
		o2StressGuards = true
		defer func() { o2StressGuards = false }()

		name := "method"
		want := interpCase(t, warmOnly(t, o2EscapeCases[name])+";\n"+o2EscapeReruns[name])

		got, st, err := runEscapeStress(t, name, 0, 0, 0, true)
		require.NoError(t, err)
		require.Equal(t, want, got)
		require.Positive(t, st["mir_virtual"])

		got, _, err = runEscapeStress(t, name, 0, 0, deoptStressKnobVirtReorder, true)
		assert.True(t, err != nil || got != want, "materializing fields in the wrong order went unnoticed")
	})

	if testing.Short() {
		return
	}

	child := func(knob string) error {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMIRO2EscapeMutationChild$", "-test.count=1")
		cmd.Env = append(os.Environ(), "QNGG_ESCAPE_MUTATION="+knob)
		out, err := cmd.CombinedOutput()
		t.Logf("child %s: %v\n%s", knob, err, lastLines(string(out), 5))

		return err
	}

	require.NoError(t, child("none"), "the child must pass without the mutation")
	assert.Error(t, child("nodup"), "materializing fields without their references went unnoticed")
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")

	return strings.Join(lines[max(0, len(lines)-n):], "\n")
}

// TestMIRO2EscapeMutationChild is TestMIRO2EscapeMutations's child: it
// runs the "refs" case under deopt stress with the mutation
// QNGG_ESCAPE_MUTATION names ("none" or "nodup").
func TestMIRO2EscapeMutationChild(t *testing.T) {
	knob := os.Getenv("QNGG_ESCAPE_MUTATION")
	if knob == "" {
		t.Skip("run by TestMIRO2EscapeMutations")
	}

	var knobs uint32
	if knob == "nodup" {
		knobs = deoptStressKnobVirtNoDup
	}

	withO2(func() {
		o2StressGuards = true
		defer func() { o2StressGuards = false }()

		name := "refs"
		want := interpCase(t, warmOnly(t, o2EscapeCases[name])+";\n"+o2EscapeReruns[name])

		var virtual uint64

		for seed := range uint64(4) {
			got, st, err := runEscapeStress(t, name, seed, 0, knobs, true)
			require.NoError(t, err)
			require.Equal(t, want, got)

			virtual += st["mir_virtual"]
		}

		require.Positive(t, virtual)
	})
}
