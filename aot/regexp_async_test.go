package aot

import (
	"context"
	"testing"
	"time"

	"github.com/ironpark/qngg"
	"github.com/stretchr/testify/require"
)

// runUntilCompiled calls run() on rt until ctrl reports want compiled
// patterns, checking every result against wantResult.
func runUntilCompiled(t *testing.T, rt *qngg.Runtime, ctrl *RegExpController, want int, wantResult string) {
	t.Helper()

	deadline := time.Now().Add(30 * time.Second)

	for ctrl.Stats().CompiledPatterns < want {
		require.Equal(t, wantResult, evalString(t, rt, "run()"))

		if time.Now().After(deadline) {
			t.Fatalf("background RegExp compilation did not finish: %+v", ctrl.Stats())
		}

		time.Sleep(time.Millisecond)
	}
}

func TestRegExpJITBackgroundCompileInstalls(t *testing.T) {
	const patterns = 6

	src := regexpSharedScript("bg_"+t.Name(), patterns)
	want := regexpInterpreterResult(t, src)

	sharedRegExpModules.reset()

	// Hold the whole compile pool so every pattern stays pending.
	for range cap(regexpCompileWorkers) {
		regexpCompileWorkers <- struct{}{}
	}

	released := false
	release := func() {
		if !released {
			released = true

			for range cap(regexpCompileWorkers) {
				<-regexpCompileWorkers
			}
		}
	}
	defer release()

	rt, ctrl := newRegExpTestRuntime(t, RegExpConfig{Threshold: 1})
	evalRegExpScript(t, rt, src)

	// Every pattern runs through its stand-in on lre_exec, polling often,
	// and results must be correct.
	for range 3 {
		require.Equal(t, want, evalString(t, rt, "run()"))
	}

	st := ctrl.Stats()
	require.Equal(t, patterns, st.NativeCompiles, "stats %+v", st)
	require.Equal(t, patterns, st.PendingCompiles, "stats %+v", st)
	require.Equal(t, patterns, st.ActiveSlots, "stats %+v", st)
	require.Zero(t, st.CompiledPatterns, "stats %+v", st)

	release()
	runUntilCompiled(t, rt, ctrl, patterns, want)

	// Results are identical with the compiled code in place.
	require.Equal(t, want, evalString(t, rt, "run()"))

	st = ctrl.Stats()
	require.Zero(t, st.PendingCompiles, "stats %+v", st)
	require.Equal(t, patterns, st.NativeCompiles, "stats %+v", st)

	// A later runtime installs the shared modules synchronously.
	rt2, ctrl2 := newRegExpTestRuntime(t, RegExpConfig{Threshold: 1})
	evalRegExpScript(t, rt2, src)
	require.Equal(t, want, evalString(t, rt2, "run()"))

	st2 := ctrl2.Stats()
	require.Equal(t, patterns, st2.CompiledPatterns, "stats %+v", st2)
	require.Equal(t, patterns, st2.SharedModuleHits, "stats %+v", st2)
	require.Zero(t, st2.NativeCompiles+st2.PendingCompiles, "stats %+v", st2)

	closeRegExpTestRuntime(t, rt2, ctrl2)
	closeRegExpTestRuntime(t, rt, ctrl)
}

func TestRegExpJITBackgroundCompileDeclined(t *testing.T) {
	// Backreferences are declined by regexpjit; in the background the
	// stand-in is replaced by the fallback and results stay identical.
	src := `
var reBack = /(a+)b\1_` + "decl" + `/g;
var reOK = /x(\d+)y_decl/g;
function run() {
	var out = [];
	for (var i = 0; i < 4; i++) {
		reBack.lastIndex = 0; reOK.lastIndex = 0;
		out.push(String(reBack.exec("zaabaa_decl aab_decl")), String(reOK.exec("x12y_decl x3y_decl")));
	}
	return out.join("|");
}
`
	want := regexpInterpreterResult(t, src)

	sharedRegExpModules.reset()

	rt, ctrl := newRegExpTestRuntime(t, RegExpConfig{Threshold: 1})
	evalRegExpScript(t, rt, src)

	deadline := time.Now().Add(30 * time.Second)

	for {
		require.Equal(t, want, evalString(t, rt, "run()"))

		st := ctrl.Stats()
		if st.CompiledPatterns == 1 && st.DeclinedPatterns == 1 && st.PendingCompiles == 0 {
			break
		}

		if time.Now().After(deadline) {
			t.Fatalf("background RegExp compilation did not settle: %+v", st)
		}

		time.Sleep(time.Millisecond)
	}

	closeRegExpTestRuntime(t, rt, ctrl)

	// The decline is remembered process-wide: no stand-in, no compile.
	rt2, ctrl2 := newRegExpTestRuntime(t, RegExpConfig{Threshold: 1})
	evalRegExpScript(t, rt2, src)
	require.Equal(t, want, evalString(t, rt2, "run()"))

	st2 := ctrl2.Stats()
	require.Equal(t, 1, st2.DeclinedPatterns, "stats %+v", st2)
	require.Equal(t, 1, st2.ActiveSlots, "stats %+v", st2)
	require.Zero(t, st2.NativeCompiles, "stats %+v", st2)
	closeRegExpTestRuntime(t, rt2, ctrl2)
}

func TestRegExpJITBackgroundCompileEvictionAndClose(t *testing.T) {
	const patterns = 8

	src := regexpSharedScript("bgevict_"+t.Name(), patterns)
	want := regexpInterpreterResult(t, src)

	sharedRegExpModules.reset()

	// Pending stand-ins compete for 3 slots with compiled patterns.
	rt, ctrl := newRegExpTestRuntime(t, RegExpConfig{Threshold: 1, MaxSlots: 3})
	evalRegExpScript(t, rt, src)

	for range 20 {
		require.Equal(t, want, evalString(t, rt, "run()"))
		require.LessOrEqual(t, ctrl.Stats().ActiveSlots, 3)
		time.Sleep(time.Millisecond)
	}

	require.Positive(t, ctrl.Stats().EvictedPatterns)

	// Closing with compilations possibly still running must not leak or
	// break the shared modules they produce.
	closeRegExpTestRuntime(t, rt, ctrl)

	rt2, ctrl2 := newRegExpTestRuntime(t, RegExpConfig{Threshold: 1, MaxSlots: 3})
	evalRegExpScript(t, rt2, src)

	for range 5 {
		require.Equal(t, want, evalString(t, rt2, "run()"))
	}

	closeRegExpTestRuntime(t, rt2, ctrl2)
}

func TestRegExpJITBackgroundCompileSnapshotRestore(t *testing.T) {
	const patterns = 4

	src := regexpSharedScript("bgsnap_"+t.Name(), patterns)
	want := regexpInterpreterResult(t, src)

	sharedRegExpModules.reset()

	rt, err := qngg.New(qngg.WithLeakCheck(), WithAOT(WithRegExpThreshold(1)))
	require.NoError(t, err)

	defer func() { _ = rt.Close() }()

	evalRegExpScript(t, rt, src)
	require.Equal(t, want, evalString(t, rt, "run()"))

	// Snapshot and Restore while compilations may still be pending.
	snap, err := rt.Snapshot()
	require.NoError(t, err)
	require.Equal(t, want, evalString(t, rt, "run()"))
	require.NoError(t, rt.Restore(snap))

	for range 50 {
		require.Equal(t, want, evalString(t, rt, "run()"))
		time.Sleep(time.Millisecond)
	}
}

func TestRegExpJITBackgroundCompileTimeout(t *testing.T) {
	sharedRegExpModules.reset()

	rt, ctrl := newRegExpTestRuntime(t, RegExpConfig{Threshold: 1})

	defer closeRegExpTestRuntime(t, rt, ctrl)

	evalRegExpScript(t, rt, `var evil = /(a+)+b_bgtimeout/; function run() { return String(evil.test("aab_bgtimeout")); }`)
	runUntilCompiled(t, rt, ctrl, 1, "true")

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	_, err := rt.Eval(ctx, `evil.test("a".repeat(40) + "X")`, qngg.WithFilename("timeout.js"))
	require.Error(t, err, "catastrophic backtracking in JIT code must honor the context")
}
