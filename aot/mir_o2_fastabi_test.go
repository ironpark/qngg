package aot

import (
	"context"
	"encoding/binary"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/internal/aotbridge"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// o2FastCases call O2 code directly, from O2 code, through the fast-ABI
// entries of O2 functions (mir_o2_fastabi.go): self-recursion, methods
// with 0 to 7 arguments (icData a parameter from 3 on), sloppy functions
// whose this is not an object, exceptions through the entries (their
// backtrace), stack overflow.
var o2FastCases = map[string]string{
	"fib": `
function fib(n) { return n < 2 ? n : fib(n - 1) + fib(n - 2); }
function t() { let s = 0; for (let i = 0; i < 30; i++) s += fib(i % 15); return s; }
t()`,
	"methods": `
function P(x) { this.x = x; this.y = x + 1; }
P.prototype.m0 = function () { return this.x > 0 ? this.x : this.m0(); };
P.prototype.m1 = function (a) { return a > 0 ? this.m1(a - 1) + this.x : 0; };
P.prototype.m2 = function (a, b) { return a > 0 ? this.m2(a - 1, b) + b + this.y : this.x; };
P.prototype.m3 = function (a, b, c) { return b > 0 ? this.m3(a, b - 1, c) + a.x * c : this.x; };
P.prototype.m5 = function (a, b, c, d, e) { return b > 0 ? this.m5(a, b - 1, c, d, e) + a.x + c + d.y + e : this.y; };
P.prototype.m7 = function (a, b, c, d, e, f, g) {
  return a > 0 ? this.m7(a - 1, b, c, d, e, f) + b + c + d + e + f + (g === undefined ? 100 : g) : 0;
};
function t() {
  let s = 0, p = new P(2), q = new P(5);
  for (let i = 0; i < 300; i++) {
    let k = i & 3;
    s += p.m0() + p.m1(k) + p.m2(k, 3) + p.m3(q, k, 2) + p.m5(q, k, 1, p, 2) + p.m7(k, 2, 3, 4, 5, 6) + q.m7(k, 2, 3, 4, 5, 6, 7);
  }
  return s;
}
t()`,
	"sloppy-this": `
function kind(n) { return (n > 0 ? kind(n - 1) : "") + typeof this + (this === globalThis ? "!" : ""); }
function w(n) { return n & 1 ? kind(2) : kind.call(n, 2); }
function t() { let s = ""; for (let i = 0; i < 100; i++) s += w(i); return s.length + s.slice(0, 40); }
t()`,
	"throw": `
function deep(n, k) { if (n === 0 && k) throw new Error("boom"); return n === 0 ? 0 : deep(n - 1, k) + 1; }
function t() {
  let r = 0, st = "";
  for (let i = 0; i < 200; i++) {
    try { r += deep(3, i % 7 === 6); } catch (e) { st = String(e.stack); r += 7; }
  }
  return r + ":" + (st.split("deep").length - 1);
}
t()`,
	"unlinked": `
function P(y) { this.y = y; }
function peek(o, n) { return n > 0 ? peek(o, n - 1) : o.y + 1; }
function after(o, k) {
  const v = peek(o, 2);
  if (k) throw new Error("e" + v);
  return v;
}
function t() {
  let r = 0, st = "", o = new P(3);
  for (let i = 0; i < 200; i++) {
    try { r += after(o, i % 9 === 8); } catch (e) { st = String(e.stack); }
  }
  return r + ":" + (st.indexOf("peek") >= 0) + ":" + (st.indexOf("after") >= 0);
}
t()`,
	"overflow": `
function inf(n) { return inf(n + 1) + 1; }
function w(k) { return k > 0 ? w(k - 1) + 1 : 0; }
function t() {
  let r = 0;
  for (let i = 0; i < 40; i++) r += w(i & 15);
  let ovf = "none";
  try { inf(0); } catch (e) { ovf = e.name; }
  return r + ":" + ovf;
}
t()`,
}

// TestMIRO2FastEntry runs o2FastCases in O2 against the interpreter and
// checks that O2 code got fast-ABI entries.
func TestMIRO2FastEntry(t *testing.T) {
	withO2(func() {
		for _, name := range slices.Sorted(maps.Keys(o2FastCases)) {
			src := o2FastCases[name]
			want := interpCase(t, src)

			before := o2Snapshot()
			got := runO2Case(t, src)
			after := o2Snapshot()

			assert.Equal(t, want, got, name)
			assert.Positive(t, after.FastEntries-before.FastEntries, "%s: no fast-ABI entry of O2 code", name)
			assert.Zero(t, after.Unverified-before.Unverified, "%s: O2 code failed its live checks", name)
		}
	})
}

// TestMIRO2FastEntryTier15Callers runs o2FastCases with O2 limited to
// the callees (the functions at the given source lines), so that Tier
// 1.5 code calls their fast-ABI entries, which unlink their frames
// themselves: Tier 1.5's direct calls leave rt->current_stack_frame to
// the callee.
func TestMIRO2FastEntryTier15Callers(t *testing.T) {
	withO2(func() {
		for name, line := range map[string]int{"unlinked": 3, "throw": 2, "methods": 3} {
			old := o2OnlyLines
			o2OnlyLines = map[int]bool{line: true}

			src := o2FastCases[name]
			before := o2Snapshot()
			got := runO2Case(t, src)
			after := o2Snapshot()

			o2OnlyLines = old

			assert.Equal(t, interpCase(t, src), got, name)
			assert.Positive(t, after.FastEntries-before.FastEntries, "%s: no fast-ABI entry of O2 code", name)
		}
	})
}

// TestMIRO2FastEntryDeoptStress reruns o2FastCases with the deopt stress
// mode on: deopts from fast-ABI entries of O2 code resume nested.
func TestMIRO2FastEntryDeoptStress(t *testing.T) {
	ctx := context.Background()

	withO2(func() {
		o2StressGuards = true
		defer func() { o2StressGuards = false }()

		for _, name := range slices.Sorted(maps.Keys(o2FastCases)) {
			src := o2FastCases[name]
			defs, call := splitLastLine(src)
			want := interpCase(t, src)

			var fast uint64

			for seed := range uint64(3) {
				rt, err := qngg.New(qngg.WithLeakCheck())
				require.NoError(t, err)

				v, b, err := EvalBaseline(ctx, rt, defs+"\n"+call+";0", BaselineConfig{
					NonStrict: true, SpeculateThreshold: 8, SyncSpeculate: true,
				})
				require.NoError(t, err)
				v.Free()

				host, err := aotbridge.HostFor(rt)
				require.NoError(t, err)

				enableO2Stress(t, host, seed)

				got, err := rt.Eval(ctx, call, qngg.WithNonStrict())
				require.NoError(t, err, name)
				assert.Equal(t, want, got.String(), "%s seed %d", name, seed)
				got.Free()

				fast += mirDeoptStat(t, host, "fast_abi")
				require.NoError(t, b.Close())
				require.NoError(t, rt.Close())
			}

			// unlinked checks frames, not deopts: its stress deopts
			// were not from a fast-ABI entry in these seeds.
			if name != "unlinked" {
				assert.Positive(t, fast, "%s: no deopt from a fast-ABI entry of O2 code", name)
			}
		}
	})
}

// splitLastLine splits a case into its definitions and its last line.
func splitLastLine(src string) (string, string) {
	src = strings.TrimSpace(src)
	i := strings.LastIndexByte(src, '\n')

	return src[:i], src[i+1:]
}

// mirDeoptStat returns host's stress counter name for resumes from MIR
// code.
func mirDeoptStat(t *testing.T, host aotbridge.Host, name string) uint64 {
	t.Helper()

	k := slices.Index(deoptStressStatNames, "mir_"+name)
	require.GreaterOrEqual(t, k, 0)

	raw, err := host.Memory().Read(deoptStressStateAddr(host)+deoptStateOffStats+8*uint32(k), 8)
	require.NoError(t, err)

	return binary.LittleEndian.Uint64(raw)
}

// TestMIRO2FastEntryInterrupt checks that recursion through the fast-ABI
// entry of O2 code polls interrupts: no loop, no call through
// JS_CallInternal.
func TestMIRO2FastEntryInterrupt(t *testing.T) {
	withO2(func() {
		rt, err := qngg.New()
		require.NoError(t, err)

		defer func() { require.NoError(t, rt.Close()) }()

		before := o2Snapshot()

		v, b, err := EvalBaseline(context.Background(), rt, `
function slowFib(n) { return n <= 1 ? n : slowFib(n - 1) + slowFib(n - 2); }
for (let i = 0; i < 20; i++) slowFib(12);`, BaselineConfig{
			NonStrict: true, SpeculateThreshold: 8, SyncSpeculate: true,
		})
		require.NoError(t, err)
		v.Free()

		defer func() { require.NoError(t, b.Close()) }()

		after := o2Snapshot()
		require.Positive(t, after.FastEntries-before.FastEntries, "no fast-ABI entry of O2 code")

		fn, err := rt.Get("slowFib")
		require.NoError(t, err)

		defer fn.Free()

		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()

		start := time.Now()
		_, err = fn.Call(ctx, nil, 45)
		require.ErrorIs(t, err, qngg.ErrInterrupted)
		assert.Less(t, time.Since(start), time.Second, "recursive O2 code must interrupt promptly")
	})
}

// o2FastCellAt returns the fast cell of rt's O2 function at source line
// line (the table slots of the export and of the fast-ABI entry) and the
// function's live speculative slot.
func o2FastCellAt(t *testing.T, rt *qngg.Runtime, line int) (slot, fast, live uint32) {
	t.Helper()

	host, err := aotbridge.HostFor(rt)
	require.NoError(t, err)

	specManagersMu.Lock()
	m := specManagers[host.Table()]
	specManagersMu.Unlock()
	require.NotNil(t, m)

	for _, e := range m.bySlot {
		if e.fn() == nil || e.fn().Line != line || e.o2.fast == 0 {
			continue
		}

		slot, ok := m.readU32(e.o2.fast)
		require.True(t, ok)
		fast, ok = m.readU32(e.o2.fast + 4)
		require.True(t, ok)

		return slot, fast, e.specSlot
	}

	t.Fatalf("no O2 function with a fast cell at line %d", line)

	return 0, 0, 0
}
