package aot_test

import (
	"context"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// evalEpochCellParity runs script on the interpreter and on MIR O2, like
// evalDiffParity, and also returns the runtime's epoch cell counters, read
// before the runtime closes.
func evalEpochCellParity(t *testing.T, script, filename string, requireInline bool) aot.EpochCellStats {
	t.Helper()

	ctx := context.Background()

	rtInterp, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)

	vi, err := rtInterp.Eval(ctx, script, qngg.WithFilename(filename))
	require.NoError(t, err)

	want := vi.String()
	vi.Free()
	require.NoError(t, rtInterp.Close(), "interpreter leak check")

	rtAOT, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)

	va, binding, err := aot.EvalBaseline(ctx, rtAOT, script, aot.BaselineConfig{
		Filename:           filename,
		NonStrict:          true,
		SpeculateThreshold: 8,
	})
	require.NoError(t, err)

	got := va.String()
	va.Free()

	st, err := aot.SpecEpochCellStats(rtAOT)
	require.NoError(t, err)

	if requireInline {
		assert.Positive(t, binding.Stats().InlinedCallSites)
	} else {
		assert.Positive(t, binding.Stats().CompiledFunctions)
	}
	require.NoError(t, binding.Close())
	require.NoError(t, rtAOT.Close(), "MIR O2 AOT leak check must report zero leaks")
	assert.Equal(t, want, got, "MIR O2 AOT must match QuickJS interpreter bit-for-bit")
	t.Logf("epoch cells: %+v", st)

	return st
}

// An unrelated prototype change after MIR O2 compiled an inlined method
// call must not fail the call site for good: its epoch cell revalidates
// once and the site keeps its fast path.
func TestSpecEpochCellRefreshAfterUnrelatedProtoChange(t *testing.T) {
	const script = `
		function P() {}
		P.prototype.get = function () { return this.v; };
		function mk(v) { var o = new P(); o.v = v; return o; }
		function run(o, n) { var s = 0; for (var i = 0; i < n; i++) s += o.get(); return s; }

		function Q() {}
		var q = new Q();

		var o = mk(3), r = 0;
		for (var k = 0; k < 200; k++) r += run(o, 50);
		Q.prototype.y = 2; // bumps proto_epoch
		for (var k = 0; k < 200; k++) r += run(o, 50);
		Q.prototype.z = 3;
		for (var k = 0; k < 200; k++) r += run(o, 50);
		r + q.y + q.z;
	`

	st := evalEpochCellParity(t, script, "epoch_refresh.js", true)

	assert.Positive(t, st.Cells)
	assert.Positive(t, st.OK, "the stale cell must revalidate")
	assert.Zero(t, st.Fail)
	assert.Positive(t, st.Current, "a revalidated cell holds the current epoch")
	// Each site revalidates once per epoch change, not once per call.
	assert.Less(t, st.OK+st.Fail+st.Skip, 20)
}

// Many unrelated prototype changes (more than the cell's re-pin budget)
// must keep revalidating: the budget limits re-pinning a callee, not
// refreshing a cell whose callee is still pinned.
func TestSpecEpochCellManyRefreshes(t *testing.T) {
	const script = `
		function P() {}
		P.prototype.get = function () { return this.v; };
		function run(o, n) { var s = 0; for (var i = 0; i < n; i++) s += o.get(); return s; }

		function Q() {}
		var q = new Q(); // makes Q.prototype a prototype: its changes bump proto_epoch
		var o = new P(), r = 0;
		o.v = 3;
		for (var k = 0; k < 3000; k++) r += run(o, 50); // compiled and installed before the changes
		for (var e = 0; e < 60; e++) {
			Q.prototype["p" + e] = e; // bumps proto_epoch
			for (var k = 0; k < 20; k++) r += run(o, 50);
		}
		r + q.p59;
	`

	st := evalEpochCellParity(t, script, "epoch_many.js", true)

	assert.Zero(t, st.Fail)
	assert.Zero(t, st.Skip)
	assert.GreaterOrEqual(t, st.OK, 60, "every epoch change revalidates once")
	assert.Positive(t, st.Current)
}

// A prototype change that breaks what an inlined body assumed (a property it
// reads from a prototype gets shadowed nearer the receiver) must fail
// revalidation, and the body must read the new property.
func TestSpecEpochCellShadowedProtoField(t *testing.T) {
	const script = `
		function A() {}
		A.prototype.k = 10;
		function B() {}
		B.prototype = Object.create(A.prototype);
		B.prototype.get = function () { return this.k; };
		function run(o, n) { var s = 0; for (var i = 0; i < n; i++) s += o.get(); return s; }

		var o = new B(), out = [];
		for (var k = 0; k < 200; k++) out.push(run(o, 20));
		B.prototype.k = 1000; // shadows A.prototype.k for o
		for (var k = 0; k < 200; k++) out.push(run(o, 20));
		out.join(",").length + ":" + out[0] + ":" + out[out.length - 1];
	`

	st := evalEpochCellParity(t, script, "epoch_shadow.js", true)

	assert.Positive(t, st.Fail, "revalidation must see the shadowing property")
}

// A function whose inlined body MIR O2 compiled dies, and a function of
// another bytecode is allocated at its address: the call site compares the
// callee with the address it was compiled against, so revalidation must
// compare bytecode identity, not only the address.
func TestSpecEpochCellFunctionABA(t *testing.T) {
	const script = `
		function makeA() { return (x) => x + 1; }
		function makeB() { return (x) => x * 100 + 7; }
		function call(f, x) { return f(x); }
		function callB(f, x) { return f(x); }

		// Inlining a closure of makeB elsewhere marks its bytecode as a
		// MIR O2 target too, so only bytecode identity tells them apart.
		var b0 = makeB(), a = makeA(), s = 0;
		for (var i = 0; i < 3000; i++) s += call(a, i) + callB(b0, i);
		a = null; // frees the function the site was compiled against

		var out = [];
		for (var j = 0; j < 300; j++) {
			var b = makeB();
			out.push(call(b, j));
		}
		var bad = 0;
		for (var j = 0; j < out.length; j++) if (out[j] !== j * 100 + 7) bad++;
		s + ":" + bad;
	`

	st := evalEpochCellParity(t, script, "epoch_func_aba.js", true)

	assert.Positive(t, st.Fail, "a function of another bytecode at the old address must fail revalidation")
}

// A new closure of the same bytecode at the address of a dead one could
// pass revalidation: the inlined body reads the captured variables through
// the callee it was given. (Here the bytecode is marked churning once its
// pinned closure dies, so revalidation declines to pin the new one; the
// result must be right either way.)
func TestSpecEpochCellSameBytecodeClosure(t *testing.T) {
	const script = `
		function makeA(k) { return (x) => x + k; }
		function call(f, x) { return f(x); }

		var a = makeA(1), s = 0;
		for (var i = 0; i < 3000; i++) s += call(a, i);
		a = null;

		var out = [];
		for (var j = 0; j < 300; j++) {
			var b = makeA(j);
			out.push(call(b, j));
		}
		var bad = 0;
		for (var j = 0; j < out.length; j++) if (out[j] !== 2 * j) bad++;
		s + ":" + bad;
	`

	evalEpochCellParity(t, script, "epoch_func_closure.js", false)
}
