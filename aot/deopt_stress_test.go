package aot_test

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Tests of the deopt stress mode and of qjs_rt_deopt_resume
// (internal/qjswasm/aot_rt_deopt.c), the M0 experiment of docs/mir-plan.md.
//
// A sweep runs a script once per stress check K of its baseline run, with a
// deopt at exactly check K: every instruction boundary the run reaches
// resumes in the interpreter once. Each run must match the interpreter's
// result exactly, and leak nothing.

const deoptTestFile = "deopt.js"

// deoptStressRun evaluates script with baseline code in a new leak-checked
// runtime with the given stress configuration and returns its result (or
// error text) and stress counters. The counters include the QuickJS heap's
// after the run and a GC (heap_*), to compare between runs: a reference
// count leaked by a resume keeps its object alive, or its var_ref, string or
// other allocation.
func deoptStressRun(
	t *testing.T,
	script string,
	cfg aot.BaselineConfig,
	seed uint64,
	rate float64,
	fireAt uint64,
	knobs uint32,
	cleanup ...string,
) (string, map[string]uint64) {
	t.Helper()

	ctx := context.Background()

	rt, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)

	require.NoError(t, aot.ConfigureDeoptStress(rt, seed, rate, fireAt, knobs))

	cfg.Filename = deoptTestFile

	var got string

	val, binding, err := aot.EvalBaseline(ctx, rt, script, cfg)
	if err != nil {
		got = "error: " + strings.TrimPrefix(err.Error(), "aot: baseline eval: ")
	} else {
		got = val.String()
		val.Free()
	}

	stats, serr := aot.DeoptStressStats(rt)
	require.NoError(t, serr)

	for _, c := range cleanup {
		v, err := rt.Eval(ctx, c, qngg.WithNonStrict())
		require.NoError(t, err)
		v.Free()
	}

	rt.GC()
	mu := rt.MemoryUsage()
	stats["heap_objects"] = uint64(mu.ObjectCount)
	stats["heap_strings"] = uint64(mu.StringCount)
	stats["heap_atoms"] = uint64(mu.AtomCount)
	stats["heap_mallocs"] = uint64(mu.MallocCount)
	stats["heap_bytes"] = uint64(mu.MallocSize)

	if binding != nil {
		assert.Zero(t, binding.Stats().Tier2Functions, "deopt stress mode compiles no Tier 2 code")
		require.NoError(t, binding.Close())
	}

	require.NoError(t, rt.Close(), "leak check (fire at %d, seed %d)", fireAt, seed)

	return got, stats
}

var deoptHeapStats = []string{"heap_objects", "heap_strings", "heap_atoms", "heap_mallocs", "heap_bytes"}

// assertDeoptHeap checks a run left the heap as the run without deopts did.
// With MIR O0 the byte total is not compared: after a function catches a
// new Error it does not use and then runs a for-of loop, MIR code leaves
// 236 bytes less than the interpreter and baseline, with the same counts,
// and keeping the error in a variable until the end removes the
// difference. The table is rt->shape_hash (M4d, pinned): MIR frees the
// caught object at its last use (the RC pass), the interpreter keeps it in
// its catch variable until the call returns, so while the for-of makes
// its array and iterator the interpreter has one hashed shape more alive,
// which crosses js_new_shape's doubling threshold (2 * (count + 1) >
// size) where MIR's run does not: the table never shrinks, 64 -> 128
// pointers here (JS_ComputeMemoryUsage's memory_used_size differs by
// exactly 256 = 64 * 4). With one more shape kept alive before the call
// both runs cross it (no difference); with 32 more both are below the
// next doubling but only the interpreter crosses it (512 bytes). A run
// resumed in the interpreter then differs from the MIR run without deopts
// in bytes only (TestDeoptStressFinally).
func assertDeoptHeap(t *testing.T, want, got map[string]uint64, what string) bool {
	t.Helper()

	stats := deoptHeapStats
	if aot.MIRO0Enabled() {
		stats = stats[:4]
	}

	for _, k := range stats {
		if !assert.Equal(t, want[k], got[k], "%s: %s differs from the run without deopts", what, k) {
			return false
		}
	}

	return true
}

// deoptInterpRun evaluates script on the interpreter.
func deoptInterpRun(t *testing.T, script string, cfg aot.BaselineConfig) string {
	t.Helper()

	rt, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)

	opts := []qngg.EvalOption{qngg.WithFilename(deoptTestFile)}
	if cfg.AsModule {
		opts = append(opts, qngg.WithModule())
	}

	if cfg.NonStrict {
		opts = append(opts, qngg.WithNonStrict())
	}

	var got string

	val, err := rt.Eval(context.Background(), script, opts...)
	if err != nil {
		got = "error: " + err.Error()
	} else {
		got = val.String()
		val.Free()
	}

	require.NoError(t, rt.Close(), "interpreter leak check")

	return got
}

func addDeoptStats(dst, src map[string]uint64) {
	for k, v := range src {
		dst[k] += v
	}
}

// deoptSweep checks script with a deopt at each of its stress checks (at
// most maxRuns of them, evenly spread) and returns the summed counters.
func deoptSweep(t *testing.T, script string, cfg aot.BaselineConfig, maxRuns int) map[string]uint64 {
	t.Helper()

	want := deoptInterpRun(t, script, cfg)

	got0, stats0 := deoptStressRun(t, script, cfg, 0, 0, 0, 0)
	require.Equal(t, want, got0, "baseline run without deopts")
	require.Zero(t, stats0["resumes"])

	n := stats0["checks"]
	require.NotZero(t, n, "script ran no compiled code")

	step := uint64(1)
	if maxRuns > 0 && n > uint64(maxRuns) {
		step = (n + uint64(maxRuns) - 1) / uint64(maxRuns)
	}

	total := map[string]uint64{}

	for k := uint64(1); k <= n; k += step {
		got, stats := deoptStressRun(t, script, cfg, 0, 0, k, 0)
		if !assert.Equal(t, want, got, "deopt at check %d of %d", k, n) {
			return total
		}

		require.Equal(t, uint64(1), stats["resumes"], "deopt at check %d", k)

		if !assertDeoptHeap(t, stats0, stats, fmt.Sprintf("deopt at check %d", k)) {
			return total
		}

		addDeoptStats(total, stats)
	}

	t.Logf("%d checks, %d runs: %v", n, (n+step-1)/step, total)

	return total
}

// deoptRandom checks script under random deopts for each seed and returns
// the summed counters.
func deoptRandom(t *testing.T, script string, cfg aot.BaselineConfig, seeds int, rate float64) map[string]uint64 {
	t.Helper()

	want := deoptInterpRun(t, script, cfg)
	_, stats0 := deoptStressRun(t, script, cfg, 0, 0, 0, 0)
	total := map[string]uint64{}

	for seed := 1; seed <= seeds; seed++ {
		got, stats := deoptStressRun(t, script, cfg, uint64(seed), rate, 0, 0)
		if !assert.Equal(t, want, got, "seed %d", seed) ||
			!assertDeoptHeap(t, stats0, stats, fmt.Sprintf("seed %d", seed)) {
			return total
		}

		addDeoptStats(total, stats)
	}

	t.Logf("%d seeds at rate %g: %v", seeds, rate, total)

	return total
}

var sloppy = aot.BaselineConfig{NonStrict: true}

func TestDeoptStressCapturedVars(t *testing.T) {
	t.Parallel()

	script := `
function counter(start) {
	let n = start;
	const inc = () => ++n;
	inc();
	const v = inc() + n;
	return [v, inc(), n].join("/");
}
function loopClosures() {
	const fs = [];
	for (let i = 0; i < 3; i++) {
		let j = i * 2;
		fs.push(() => i + j);
		j++;
	}
	return fs.map(f => f()).join(",");
}
function argCapture(a, b) {
	const get = () => a + b;
	a = a * 10;
	return get() + ":" + a;
}
function mapped(a, b) {
	arguments[0] = 7;
	b = 9;
	return a + "," + arguments[1] + "," + arguments.length;
}
function uncaptured(a) {
	let x = a + 1;
	let y = x * 2;
	return x + y;
}
[counter(1), loopClosures(), argCapture(1, 2), mapped(1, 2, 3), uncaptured(4)].join(";")
`
	st := deoptSweep(t, script, sloppy, 0)
	assert.NotZero(t, st["varrefs"])
	assert.NotZero(t, st["varref_shared"])
	assert.NotZero(t, st["mapped_args"])
}

func TestDeoptStressFinally(t *testing.T) {
	t.Parallel()

	script := `
const log = [];
function f(x) {
	try {
		if (x > 1) return "early" + x;
		log.push("body" + x);
	} finally {
		log.push("finally" + x);
	}
	return "late" + x;
}
function nested(x) {
	let s = "";
	for (let i = 0; i < 2; i++) {
		try {
			try {
				if (i === x) continue;
				s += "a" + i;
			} finally {
				s += "b" + i;
			}
		} finally {
			s += "c" + i;
		}
	}
	return s;
}
function throwing() {
	try {
		try {
			throw new Error("boom");
		} finally {
			log.push("inner");
		}
	} catch (e) {
		return e.message + "|" + e.stack;
	} finally {
		log.push("outer");
	}
}
function nip(x) {
	try {
		try {
			if (x) return "ret" + x;
			throw new Error("t");
		} catch (e) {
			return "caught" + e.message;
		}
	} finally {
		for (const v of [1, 2]) {
			try { log.push("f" + v); } finally { log.push("g" + v); }
		}
	}
}
function retInFinally(a) {
	try {
		return "body";
	} finally {
		for (const v of a) { if (v > 1) { log.push("r" + v); break; } }
		try { if (a.length > 2) throw 1; } catch (e) { log.push("c"); }
	}
}
[f(1), f(2), nested(0), nested(5), throwing(), nip(0), nip(3), retInFinally([1, 2, 3]), log.join(",")].join(";")
`
	st := deoptSweep(t, script, sloppy, 0)
	assert.NotZero(t, st["gosub"])
	assert.NotZero(t, st["try"])
	assert.NotZero(t, st["catch_handler"])
}

func TestDeoptStressDerivedCtor(t *testing.T) {
	t.Parallel()

	script := `
class A {
	constructor(x) { this.x = x; this.nt = new.target.name; }
	get dbl() { return this.x * 2; }
	m() { return "A.m" + this.x; }
}
class B extends A {
	constructor(x) {
		const t = x + 1;
		super(t);
		this.y = t + this.x;
	}
	m() { return "B." + super.m() + super.dbl; }
}
class C extends B {
	constructor() { super(5); return { replaced: this.y }; }
}
class D extends A {
	constructor() { try { this.z = 1; } catch (e) { super(3); } }
}
class E extends A {}
function Plain(v) { this.v = v; }
const b = new B(2);
[b.x, b.y, b.nt, b.m(), JSON.stringify(new C()), new D().x, new E(4).x, new Plain(8).v].join(";")
`
	st := deoptSweep(t, script, aot.BaselineConfig{}, 0)
	assert.NotZero(t, st["ctor_before_super"])
	assert.NotZero(t, st["ctor_after_super"])
	assert.NotZero(t, st["ctor"])
}

func TestDeoptStressIterators(t *testing.T) {
	t.Parallel()

	script := `
const closed = [];
function* gen(n) { try { for (let i = 0; i < n; i++) yield i; } finally { closed.push(n); } }
function forOf() {
	let s = 0;
	for (const v of [1, 2, 3]) s += v;
	for (const v of gen(4)) { if (v === 2) break; s += v * 10; }
	try { for (const v of gen(3)) { if (v === 1) throw new Error("x" + v); } } catch (e) { s += e.message; }
	return s;
}
function forIn(o) {
	const ks = [];
	for (const k in o) { if (k === "c") break; ks.push(k + o[k]); }
	for (const k in o) ks.push(k);
	return ks.join("");
}
[forOf(), forIn({a: 1, b: 2, c: 3, d: 4}), closed.join(",")].join(";")
`
	st := deoptSweep(t, script, sloppy, 0)
	assert.NotZero(t, st["for_of"])
	assert.NotZero(t, st["for_in"])
}

func TestDeoptStressExceptions(t *testing.T) {
	t.Parallel()

	script := `
function thrower(x) {
	const a = x + 1;
	if (a > 2) throw new TypeError("bad " + a);
	return a;
}
function middle(x) { const r = thrower(x); return r * 2; }
function catcher(x) {
	try {
		return middle(x);
	} catch (e) {
		const where = e.stack;
		return e.name + ":" + e.message + "\n" + where;
	}
}
function uncaughtStack() {
	let s;
	try { null.x; } catch (e) { s = e.stack; }
	return s;
}
[catcher(0), catcher(5), uncaughtStack()].join("\n--\n")
`
	st := deoptSweep(t, script, sloppy, 0)
	assert.NotZero(t, st["exception"])

	// The stack of an error the resumed frame throws names the function once.
	want := deoptInterpRun(t, script, sloppy)
	assert.Contains(t, want, "at thrower (deopt.js:")
	assert.Equal(t, 1, strings.Count(want, "at thrower"))
}

func TestDeoptStressUncaught(t *testing.T) {
	t.Parallel()

	script := `
function inner(x) { const y = x * 2; throw new RangeError("r" + y); }
function outer(x) { return inner(x + 1) + 1; }
outer(1)
`
	st := deoptSweep(t, script, sloppy, 0)
	assert.NotZero(t, st["exception"])
}

func TestDeoptStressThisArgsSuper(t *testing.T) {
	t.Parallel()

	sloppyScript := `
var gx = "global";
function sloppyThis() { return typeof this + ":" + (this === globalThis) + ":" + this.gx; }
function prim() { return typeof this + ":" + this.valueOf(); }
function rest(a, ...r) { return a + "|" + r.join(",") + "|" + r.length; }
function args() { return arguments.length + ":" + Array.prototype.join.call(arguments, ","); }
function few(a, b, c) { return [a, b, c].join(","); }
const obj = {
	base() { return "base"; },
};
const sub = {
	__proto__: obj,
	base() { return "sub>" + super.base(); },
	arrow() { const f = () => this.base(); return f(); },
};
[sloppyThis(), prim.call(5), rest(1, 2, 3), rest(1), args(1, 2, 3, 4), few(1), few(1, 2, 3, 4), sub.base(), sub.arrow()].join(";")
`
	deoptSweep(t, sloppyScript, sloppy, 0)

	strictScript := `
function strictThis() { return String(this); }
function nt() { return new.target === undefined ? "call" : "new"; }
function Ctor(a) { this.a = a; this.k = nt(); }
[strictThis(), strictThis.call(3), nt(), new Ctor(2).a, new Ctor(2).k].join(";")
`
	deoptSweep(t, strictScript, aot.BaselineConfig{}, 0)
}

func TestDeoptStressFastABI(t *testing.T) {
	t.Parallel()

	script := `
function add(a, b) { const s = a + b; return s * 2; }
function leaf3(a, b, c) { return a * b + c; }
function caller(n) {
	let t = 0;
	for (let i = 0; i < n; i++) t += add(i, 1) + leaf3(i, 2, 3);
	return t;
}
function fib(n) { return n < 2 ? n : fib(n - 1) + fib(n - 2); }
[caller(3), fib(6)].join(";")
`
	st := deoptSweep(t, script, sloppy, 0)

	if !aot.MIRO0Enabled() { // MIR compiles no fast-ABI bodies
		assert.NotZero(t, st["fast_abi"])
	}
}

func TestDeoptStressNested(t *testing.T) {
	t.Parallel()

	script := `
function rec(n) {
	if (n === 0) return "z";
	const a = "<" + n;
	const b = rec(n - 1);
	return a + b + ">";
}
function closureRec(n) {
	let acc = n;
	const step = (k) => { acc += k; return k > 0 ? step(k - 1) : acc; };
	return step(n);
}
const r = [];
for (let i = 0; i < 4; i++) r.push(rec(i), closureRec(i));
r.join(",")
`
	st := deoptRandom(t, script, sloppy, 40, 0.15)
	assert.NotZero(t, st["nested"])
	assert.NotZero(t, st["varref_shared"])
}

func TestDeoptStressEntryInterrupt(t *testing.T) {
	t.Parallel()

	script := `
function f(a) {
	let x = a;
	const g = () => x;
	for (const v of [1, 2]) x += v;
	try { x += 1; } finally { x += 2; }
	return g() + a;
}
f(1)
`
	// Run with a deopt at each check, the resume polling an interrupt
	// before it enters the frame: the call fails with the interrupt's
	// exception, and the frame's values (a var_ref shared with a closure,
	// an iterator, a finally return address) must all be released.
	// Running the script again to completion, then dropping f, leaves the
	// heap as after a run without interrupt: the same objects, strings,
	// atoms and allocations. (Their sizes can differ: an interrupt in some
	// phases leaves a larger, unrelated allocation.)
	cleanup := []string{script, "f = undefined"}

	_, stats0 := deoptStressRun(t, script, sloppy, 0, 0, 0, 0, cleanup...)
	n := stats0["checks"]
	require.NotZero(t, n)

	for k := uint64(1); k <= n; k++ {
		got, stats := deoptStressRun(t, script, sloppy, 0, 0, k, aot.DeoptStressKnobEntryInterrupt, cleanup...)
		require.Contains(t, got, "interrupted", "deopt at check %d", k)
		require.Equal(t, uint64(1), stats["entry_interrupt"], "deopt at check %d", k)

		for _, c := range deoptHeapStats[:4] {
			require.Equal(t, stats0[c], stats[c], "interrupt at check %d: %s", k, c)
		}
	}
}

// TestDeoptStressInterruptAfterResume checks a context cancelled while
// resumed frames run: the interrupt unwinds through interpreter frames
// resumed from compiled ones, resumed directly (by the JS_CallInternal that
// called the compiled code) or nested (by qjs_rt_deopt_resume).
func TestDeoptStressInterruptAfterResume(t *testing.T) {
	t.Parallel()

	for _, knobs := range []uint32{0, aot.DeoptStressKnobNested} {
		before := deoptInterruptAfterResume(t, knobs)
		assert.NotZero(t, before["resumes"])

		if knobs == 0 {
			assert.NotZero(t, before["direct"])
		} else {
			assert.Zero(t, before["direct"])
			assert.NotZero(t, before["nested"])
		}
	}
}

func deoptInterruptAfterResume(t *testing.T, knobs uint32) map[string]uint64 {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	rt, err := qngg.New()
	require.NoError(t, err)

	defer rt.Close()

	require.NoError(t, aot.ConfigureDeoptStress(rt, 7, 0.05, 1, knobs))

	var before map[string]uint64

	require.NoError(t, rt.Set("cancelNow", func() {
		before, err = aot.DeoptStressStats(rt)
		cancel()
	}))

	script := `
function spin(n) { let s = 0; for (let i = 0; i < n; i++) { s += i; if (i === 5000) globalThis.cancelNow(); } return s; }
function loop() { const o = { v: 0 }; const f = () => o.v++; for (;;) { try { f(); spin(1e9); } finally { o.v--; } } }
loop()
`
	_, _, evalErr := aot.EvalBaseline(ctx, rt, script, sloppy)
	require.Error(t, evalErr)
	assert.Contains(t, evalErr.Error(), "interrupted")
	require.NoError(t, err)
	require.NotNil(t, before)

	return before
}

// TestDeoptStressStackOverflow recurses until the stack overflows with
// deopts at most boundaries: the overflow is a RangeError as in the
// interpreter, whichever check (compiled prologue, JS_CallInternal before
// dispatch or for a direct resume, qjs_rt_deopt_resume) catches it, and the
// frames unwind without leaks. The second script's frames are large, so
// that the check of a direct resume's frame (which is larger than what
// dispatch checked) fails at some depth.
func TestDeoptStressStackOverflow(t *testing.T) {
	t.Parallel()

	locals := make([]string, 120)
	for i := range locals {
		locals[i] = fmt.Sprintf("v%d = n + %d", i, i)
	}

	scripts := []string{`
function r(n, a) { if (n === 0) return 0; const b = [a, n]; return r(n - 1, b) + b.length; }
function s(n) { try { return r(n, 0); } catch (e) { return e instanceof RangeError ? e.message : "other " + e; } }
[s(10), s(1e6), s(10)].join(";")
`, `
function r(n) { if (n === 0) return 0; let ` + strings.Join(locals, ", ") + `; return r(n - 1) + v7 - v3; }
function s(n) { try { return r(n); } catch (e) { return e instanceof RangeError ? e.message : "other " + e; } }
[s(10), s(1e6), s(10)].join(";")
`}

	for _, knobs := range []uint32{0, aot.DeoptStressKnobNested} {
		total := map[string]uint64{}

		for _, script := range scripts {
			want := deoptInterpRun(t, script, sloppy)

			for seed := uint64(1); seed <= 8; seed++ {
				got, stats := deoptStressRun(t, script, sloppy, seed, 0.5+float64(seed)/20, 0, knobs)
				require.Equal(t, want, got, "seed %d", seed)
				addDeoptStats(total, stats)
			}
		}

		t.Logf("knobs %d: %v", knobs, total)
		assert.NotZero(t, total["stack_overflow"], "knobs %d", knobs)
	}
}

// TestDeoptStressRecursionDepth measures how deep a recursive function gets
// before the stack overflows (default stack size): in the interpreter, in
// Tier 1 code, and with every frame resumed in the interpreter (each call
// deopts at its first boundary), directly and nested. A direct resume costs
// one interpreter frame, so it must reach the interpreter's depth (M0 E2'
// measured 200 against 500 for the nested resume, which keeps the compiled
// frame, dispatch and the helper on the stack).
func TestDeoptStressRecursionDepth(t *testing.T) {
	t.Parallel()

	script := `
let max = 0;
function r(n, a, b) { max = n; const c = a + b; return r(n + 1, c, a) + c; }
try { r(0, 1, 2); } catch (e) { if (!(e instanceof RangeError)) throw e; }
max`
	interp := deoptInterpRun(t, script, sloppy)
	tier1, _ := deoptStressRun(t, script, sloppy, 0, 0, 0, 0)
	direct, st := deoptStressRun(t, script, sloppy, 1, 1, 0, 0)
	require.NotZero(t, st["direct"])
	nested, st := deoptStressRun(t, script, sloppy, 1, 1, 0, aot.DeoptStressKnobNested)
	require.NotZero(t, st["resumes"])
	require.Zero(t, st["direct"])

	t.Logf("recursion depth: interpreter %s, Tier 1 %s, every frame resumed: direct %s, nested %s",
		interp, tier1, direct, nested)

	depth := func(s string) int {
		n, err := strconv.Atoi(s)
		require.NoError(t, err, s)

		return n
	}

	assert.GreaterOrEqual(t, depth(direct), depth(interp)*9/10, "direct resumes cost about one interpreter frame")
	assert.Greater(t, depth(direct), depth(nested))
}

// TestDeoptSiteCounts checks the per-site deopt counts: with every stress
// check firing, each call of f deopts at its first guard, so one pc of f
// counts every call, and the counts of freed functions go.
func TestDeoptSiteCounts(t *testing.T) {
	t.Parallel()

	rt, err := qngg.New()
	require.NoError(t, err)

	defer func() { _ = rt.Close() }()

	require.NoError(t, aot.ConfigureDeoptStress(rt, 1, 1, 0, 0))

	const calls = 50

	script := `function f(x) { return x + 1; }
let s = 0;
for (let i = 0; i < ` + strconv.Itoa(calls) + `; i++) s = f(s);
s`

	val, b, err := aot.EvalBaseline(context.Background(), rt, script, aot.BaselineConfig{NonStrict: true, Filename: deoptTestFile})
	require.NoError(t, err)
	assert.Equal(t, strconv.Itoa(calls), val.String())
	val.Free()

	defer func() { _ = b.Close() }()

	sites, err := aot.DeoptSiteCounts(rt)
	require.NoError(t, err)
	t.Logf("sites: %+v", sites)

	st, err := aot.DeoptStressStats(rt)
	require.NoError(t, err)

	var total, top uint32

	for _, s := range sites {
		total += s.Count
		top = max(top, s.Count)
	}

	// The script's top-level code deopted once too, but its bytecode was
	// freed after the eval, and its counts with it.
	assert.EqualValues(t, st["resumes"]-1, total, "every resume of a live function is counted at its site")
	assert.Len(t, sites, 1)
	assert.EqualValues(t, calls, top, "f deopts at the same pc on every call")
}
