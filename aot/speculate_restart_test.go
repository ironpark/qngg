package aot

import (
	"context"
	"encoding/binary"
	"strings"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/internal/aotbridge"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Tier 1.5's unboxed field loads deopt by running the whole call again on
// Tier 1 (analyzePurePrefix), which is sound only while nothing the call
// did before the guard can be seen running twice. Each case below puts an
// instruction that runs JavaScript (eff) before a field load whose guard
// eff then breaks (it deletes and re-adds v.a, which changes v's shape),
// and returns eff's run count n, which must be 1.
//
// f's first reads of o.a and o.b stay unboxed (they are before anything
// impure), so f still has the restart path: restartCase checks that f was speculated
// with an unboxed field, that the effectful call did not deopt, and that a
// call whose first guard fails does deopt and restart.
var restartCases = []struct {
	name string
	op   string // computes s from w; JavaScript in it runs eff
	warm string // w while warming up (i is the loop counter)
	eff  string // the w that runs eff
}{
	// ToPrimitive of an object operand: valueOf / toString.
	{"add", "const s = x + w;", "i", valueOfW},
	{"sub", "const s = w - x;", "i", valueOfW},
	{"mul", "const s = w * 2;", "i", valueOfW},
	{"mod", "const s = w % 7;", "i", valueOfW},
	{"shl", "const s = w << 1;", "i", valueOfW},
	{"bitor", "const s = w | 0;", "i", valueOfW},
	{"neg", "const s = -w;", "i", valueOfW},
	{"plus", "const s = +w;", "i", valueOfW},
	{"bitnot", "const s = ~w;", "i", valueOfW},
	{"lt", "const s = w < 5 ? 1 : 2;", "i", valueOfW},
	{"gte", "const s = 5 >= w ? 1 : 2;", "i", valueOfW},
	{"loose-eq", "const s = w == 5 ? 1 : 2;", "i", valueOfW},
	{"loose-neq", "const s = w != 5 ? 1 : 2;", "i", valueOfW},
	{"postinc", "let t = w; t++; const s = t;", "i", valueOfW},
	{"preinc", "let t = w; ++t; const s = t;", "i", valueOfW},
	{"inc-arg", "w++; const s = w;", "i", valueOfW},
	{"add-assign", "let t = 1; t += w; const s = t;", "i", valueOfW},
	{"concat", `const s = ("x" + w).length;`, "i", toStringW},
	{"template", "const s = `a${w}`.length;", "i", toStringW},
	{"symbol-toprimitive", "const s = x + w;", "i", toPrimitiveW},

	// Property reads that run a getter or a Proxy trap.
	{"getter-poly", "const s = w.p | 0;", "(i & 1 ? { p: i } : { z: 1, p: i })", `({ get p() { eff(); return 1; } })`},
	{"getter-string", `const s = w.p === "1" ? 1 : 0;`, `({ p: "s" + i })`, `({ get p() { eff(); return "1"; } })`},
	{"getter-proto", "const s = w.q | 0;", "new W1()", "new W2()"},
	{"proxy-get", `const s = w.p === "1" ? 1 : 0;`, `({ p: "s" + i })`, `new Proxy({}, { get() { eff(); return "1"; } })`},
	{"getter-length", "const s = w.length | 0;", "[i]", `({ get length() { eff(); return 1; } })`},
	{"getter-index", "const s = w[0] | 0;", "[i]", `({ get 0() { eff(); return 1; } })`},
	{"proxy-index", "const s = w[0] | 0;", "[i]", `new Proxy([], { get() { eff(); return 1; } })`},
	{"key-tostring", "const s = o[w] | 0;", `"b"`, `({ toString() { eff(); return "b"; } })`},
	{"global-getter", "const s = gg | 0;", "i", "0"},
}

const (
	valueOfW     = `({ valueOf() { eff(); return 1; } })`
	toStringW    = `({ toString() { eff(); return "1"; } })`
	toPrimitiveW = `({ [Symbol.toPrimitive]() { eff(); return 1; } })`
)

func restartCaseSrc(op, warm, eff string) (setup, call string) {
	return `
var n = 0, armed = false;
function V() { this.a = 1; this.b = 2; }
const v = new V();
function eff() { n++; delete v.a; v.c = 0; v.a = 100; }
function W1() {} W1.prototype.q = 7;
function W2() {} Object.defineProperty(W2.prototype, "q", { get() { eff(); return 1; } });
var ggv = 3;
Object.defineProperty(globalThis, "gg", { get() { if (armed) eff(); return ggv; }, configurable: true });
function f(o, w) { const x = o.a + o.b; ` + op + ` return x + s + o.a + o.b; }
function g(o, w) { return f(o, w) * 2; }
let r = 0;
for (let i = 0; i < 40; i++) r += f(v, ` + warm + `);
armed = true;
`, `[r, f(v, ` + eff + `), n].join()`
}

// otherShape fails the guard of f's first o.a.
const otherShape = `f({ z: 0, a: 10, b: 20 }, 1)`

// TestTier15RestartAfterEffect runs every restart case on Tier 1.5 and on
// the interpreter.
func TestTier15RestartAfterEffect(t *testing.T) {
	mirOverride.Store(-1)
	defer mirOverride.Store(0)

	for _, c := range restartCases {
		t.Run(c.name, func(t *testing.T) {
			setup, call := restartCaseSrc(c.op, c.warm, c.eff)
			restartCase(t, setup, call, otherShape)
		})
	}

	// The same through a compiled (Tier 1) caller, whose call returns the
	// deopt to it.
	for _, c := range restartCases[:3] {
		t.Run(c.name+"/caller", func(t *testing.T) {
			setup, _ := restartCaseSrc(c.op, c.warm, c.eff)
			restartCase(t, setup, `[r, g(v, `+c.eff+`), n].join()`, `g({ z: 0, a: 10, b: 20 }, 1)`)
		})
	}
}

// TestTier15PurePrefixRestartsCleanly checks the restart itself: a guard
// failing after only restartable instructions ran (local and argument
// writes, arithmetic and concatenation of primitives, typeof, strict
// equality, copies and overwrites of an object argument) deopts and gives
// the interpreter's result.
func TestTier15PurePrefixRestartsCleanly(t *testing.T) {
	mirOverride.Store(-1)
	defer mirOverride.Store(0)

	setup := `
function V() { this.a = 1; this.b = 2; }
const v = new V();
function f(o, w) {
  const k = typeof w === "number" && w !== 3 ? 1 : 0;
  const keep = w;
  let t = o.a + 1; w = t * 2; let u = "s"; u += t; t += u === "s2" ? 1 : 0;
  return t + w + k + o.b + u + typeof keep + (keep === null ? "" : keep.x);
}
let r = 0;
for (let i = 0; i < 40; i++) r += f(v, i);
`
	// v2 has v's shape, so the guard of o.a passes and that of o.b, after
	// everything else, fails on its tag; the restart must still see the
	// object argument the first run read, copied and overwrote.
	restartCase(t, setup, `r`, `(() => { const v2 = new V(); v2.b = "x"; return f(v2, { x: "o" }); })()`)
}

// restartCase evaluates setup on the interpreter and on Tier 1.5 with
// synchronous speculation, then the expressions calls one by one, and
// compares their results. It checks that f was speculated with an unboxed
// field, that no call but the last deopted f, and that the last call, which
// fails f's first guard, did.
func restartCase(t *testing.T, setup string, calls ...string) {
	t.Helper()

	ctx := context.Background()
	want := interpCase(t, setup+"["+strings.Join(calls, ", ")+`].join(" | ")`)

	rt, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)

	v, b, err := EvalBaseline(ctx, rt, setup, BaselineConfig{
		NonStrict: true, SpeculateThreshold: 8, SyncSpeculate: true,
	})
	require.NoError(t, err)
	v.Free()

	st := b.Stats()
	assert.Positive(t, st.SpeculatedFunctions, "f must be speculated")
	assert.GreaterOrEqual(t, st.SpecUnboxedFields, 2, "f's first o.a and o.b must be unboxed")
	assert.NotZero(t, fallbackSlot(t, rt, "f"), "f must run Tier 1.5 code")

	got := make([]string, len(calls))

	for i, call := range calls {
		r, err := rt.Eval(ctx, call, qngg.WithNonStrict())
		require.NoError(t, err)

		got[i] = r.String()
		r.Free()

		if i < len(calls)-1 {
			assert.NotZero(t, fallbackSlot(t, rt, "f"), "%s must not deopt f", call)
		}
	}

	assert.Equal(t, want, strings.Join(got, " | "))
	assert.Zero(t, fallbackSlot(t, rt, "f"), "the last call must deopt f")

	require.NoError(t, b.Close())
	require.NoError(t, rt.Close())
}

// fallbackSlot returns the Tier 1 slot the bytecode of global function
// name keeps while it runs Tier 1.5 code; qjs_rt_deopt clears it.
func fallbackSlot(t *testing.T, rt *qngg.Runtime, name string) uint32 {
	t.Helper()

	host, err := aotbridge.HostFor(rt)
	require.NoError(t, err)

	offs, err := host.ABIOffsets()
	require.NoError(t, err)
	require.NotZero(t, offs.BytecodeAOTFallbackSlot)

	fn, err := rt.Get(name)
	require.NoError(t, err)

	defer fn.Free()

	bc, err := host.Binder().FunctionBytecodePtr(fn)
	require.NoError(t, err)
	require.NotZero(t, bc)

	raw, err := host.Memory().Read(bc+offs.BytecodeAOTFallbackSlot, 4)
	require.NoError(t, err)

	return binary.LittleEndian.Uint32(raw)
}

// TestTier15InlineAbortAfterEffect covers the other way Tier 1.5 runs code
// again: an inlined body that meets what its guards do not expect aborts
// to a regular call of the callee, which runs the body from its start.
// The body's arithmetic and property reads must abort before running any
// JavaScript (the operand's valueOf, a getter), so eff runs once.
func TestTier15InlineAbortAfterEffect(t *testing.T) {
	mirOverride.Store(-1)
	defer mirOverride.Store(0)

	cases := []struct{ name, op, warm, eff string }{
		{"add", "var s = w + 1;", "i", valueOfW},
		{"mul", "var s = w * 2;", "i", valueOfW},
		{"bitor", "var s = w | 0;", "i", valueOfW},
		{"lt", "var s = w < 5 ? 1 : 2;", "i", valueOfW},
		{"loose-eq", "var s = w == 5 ? 1 : 2;", "i", valueOfW},
		{"inc", "var t = w; t++; var s = t;", "i", valueOfW},
		{"getter", "var s = w.p | 0;", "({ p: i })", `({ get p() { eff(); return 1; } })`},
		{"getter-length", "var s = w.length | 0;", "[i]", `({ get length() { eff(); return 1; } })`},
		{"getter-index", "var s = w[0] | 0;", "[i]", `({ get 0() { eff(); return 1; } })`},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			src := `
var n = 0;
function V() { this.a = 1; this.b = 2; }
V.prototype.m = function (w) { ` + c.op + ` return s + this.a + this.b; };
const v = new V();
function eff() { n++; delete v.a; v.c = 0; v.a = 100; }
function f(o, w) { return o.m(w) + 1; }
let r = 0;
for (let i = 0; i < 40; i++) r += f(v, ` + c.warm + `);
`
			call := `[r, f(v, ` + c.eff + `), n].join()`
			want := interpCase(t, src+call)

			ctx := context.Background()

			rt, err := qngg.New(qngg.WithLeakCheck())
			require.NoError(t, err)

			v, b, err := EvalBaseline(ctx, rt, src, BaselineConfig{
				NonStrict: true, SpeculateThreshold: 8, SyncSpeculate: true,
			})
			require.NoError(t, err)
			v.Free()

			assert.Positive(t, b.Stats().InlinedCallSites, "f must inline V.prototype.m")

			got, err := rt.Eval(ctx, call, qngg.WithNonStrict())
			require.NoError(t, err)
			assert.Equal(t, want, got.String())
			got.Free()

			require.NoError(t, b.Close())
			require.NoError(t, rt.Close())
		})
	}
}
