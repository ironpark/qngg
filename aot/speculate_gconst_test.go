package aot_test

import (
	"context"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	"github.com/stretchr/testify/require"
)

// gconstRun evaluates script (as a strict or sloppy global script) on a plain
// interpreter runtime and on a baseline-AOT runtime with synchronous Tier 1.5
// speculation, calls the global function entry with no arguments rounds
// times on both, and requires the same results. It returns the AOT result.
func gconstRun(t *testing.T, script, entry string, rounds int, strict bool) string {
	t.Helper()

	return gconstRunHooks(t, script, entry, rounds, strict, gconstHooks{})
}

// gconstHooks lets a test touch the runtime from Go: setup runs before the
// script, beforeRound before each call of the entry function.
type gconstHooks struct {
	setup       func(rt *qngg.Runtime)
	beforeRound func(rt *qngg.Runtime, round int)
}

func gconstRunHooks(t *testing.T, script, entry string, rounds int, strict bool, hooks gconstHooks) string {
	t.Helper()

	ctx := context.Background()

	want := gconstEval(t, ctx, script, entry, rounds, strict, false, hooks)
	got := gconstEval(t, ctx, script, entry, rounds, strict, true, hooks)
	require.Equal(t, want, got)

	return got
}

func gconstEval(
	t *testing.T, ctx context.Context, script, entry string, rounds int, strict, useAOT bool, hooks gconstHooks,
) string {
	t.Helper()

	rt, err := qngg.New()
	require.NoError(t, err)

	defer func() { _ = rt.Close() }()

	if hooks.setup != nil {
		hooks.setup(rt)
	}

	if useAOT {
		v, binding, err := aot.EvalBaseline(ctx, rt, script, aot.BaselineConfig{
			Filename:           "gconst.js",
			NonStrict:          !strict,
			SpeculateThreshold: 4,
			SyncSpeculate:      true,
		})
		require.NoError(t, err)
		v.Free()

		defer func() { require.NoError(t, binding.Close()) }()
	} else {
		opts := []qngg.EvalOption{qngg.WithFilename("gconst.js")}
		if !strict {
			opts = append(opts, qngg.WithNonStrict())
		}

		v, err := rt.Eval(ctx, script, opts...)
		require.NoError(t, err)
		v.Free()
	}

	fn, err := rt.Get(entry)
	require.NoError(t, err)

	defer fn.Free()

	var out string

	for round := range rounds {
		if hooks.beforeRound != nil {
			hooks.beforeRound(rt, round)
		}

		res, err := fn.Call(ctx, nil)
		require.NoError(t, err)

		out += res.String() + "\n"
		res.Free()
	}

	return out
}

func TestSpeculateGlobalConstEmbedsVars(t *testing.T) {
	before := aot.SpecGlobalConstSites()

	const script = `
		var STATE_HELD = 4;
		var STATE_SUSPENDED = 2;
		var STATE_NOT_HELD = ~STATE_HELD;
		const LIMIT = 50;
		function Tcb() { this.state = 0; }
		Tcb.prototype.mark = function () { this.state = this.state | STATE_HELD; };
		Tcb.prototype.clear = function () { this.state = this.state & STATE_NOT_HELD; };
		Tcb.prototype.isHeldOrSuspended = function () {
			return (this.state & STATE_HELD) != 0 || (this.state == STATE_SUSPENDED);
		};
		function step(t, i) {
			if ((i & 1) == 0) t.mark(); else t.clear();
			return t.isHeldOrSuspended() ? STATE_HELD : STATE_SUSPENDED;
		}
		function run() {
			var t = new Tcb();
			var acc = 0;
			for (var i = 0; i < LIMIT; i++) acc += step(t, i) + (STATE_HELD | STATE_SUSPENDED);
			return acc;
		}
	`

	gconstRun(t, script, "run", 10, false)
	gconstRun(t, script, "run", 10, true)
	require.Greater(t, aot.SpecGlobalConstSites(), before, "expected global constants in Tier 1.5 code")
}

// gconstScenario is a script whose Tier 1.5 code embeds the global var K
// (and K2); at round 6, iteration 3 of loop, it runs the statements mutate.
// Readers: an inlined method (Box.prototype.getK), a function compiled on
// its own (readDirect), and a typeof read (readTypeof).
func gconstScenario(decl, mutate string) string {
	return decl + `
		var K2 = 10;
		var round = 0;
		var setterLog = 0;
		function Box() { this.v = 0; }
		Box.prototype.getK = function () { return K + this.v; };
		function readDirect() { return K * 3 + K2 + (K2 & K) + 1 / K; }
		function readTypeof() { return typeof K === "undefined" ? -1 : (K === 1 ? 1 : 2); }
		function setK(v) { K = v; }
		function setKStrict(v) { "use strict"; K = v; }
		function setThis(v) { this.K = v; }
		function mutate(i) { ` + mutate + ` }
		function loop(n, mutateAt) {
			var b = new Box();
			var acc = 0;
			for (var i = 0; i < n; i++) {
				try {
					acc += b.getK() + readDirect() + readTypeof();
				} catch (e) {
					acc += "|" + e.name;
				}
				if (i === mutateAt) mutate(i);
			}
			return acc;
		}
		function run() {
			round++;
			var r = loop(10, round === 6 ? 3 : -1);
			var k;
			try { k = String(K); } catch (e) { k = e.name; }
			return r + ":" + k + ":" + setterLog;
		}
	`
}

func TestSpeculateGlobalConstInvalidation(t *testing.T) {
	const evalVar = `(0, eval)("var K = 1");` // a configurable var

	cases := []struct {
		name, decl, mutate string
		sloppyOnly         bool
	}{
		{"put_var_sloppy", "var K = 1;", "setK(2);", false},
		{"put_var_strict", "var K = 1;", "setKStrict(2);", false},
		{"put_var_same_value", "var K = 1;", "setK(1);", false},
		{"put_var_type_change", "var K = 1;", `setK("s");`, false},
		{"put_var_float", "var K = 1;", "setK(1.5);", false},
		{"put_var_negative_zero", "var K = 0;", "setK(-0);", false},
		{"put_var_in_mutate", "var K = 1;", "K = 3;", false},
		{"put_var_in_mutate_strict", "var K = 1;", `"use strict"; K = 3;`, false},
		{"compound_assign", "var K = 1;", "K += i;", false},
		{"increment", "var K = 1;", "K++;", false},
		{"global_this_field", "var K = 1;", "globalThis.K = 4;", false},
		{"this_field_sloppy", "var K = 1;", "setThis(5);", true},
		{"computed_key", "var K = 1;", `var key = "K"; globalThis[key] = 6;`, false},
		{"reflect_set", "var K = 1;", `Reflect.set(globalThis, "K", 7);`, false},
		{"object_assign", "var K = 1;", "Object.assign(globalThis, {K: 8});", false},
		{"define_property_value", "var K = 1;", `Object.defineProperty(globalThis, "K", {value: 9});`, false},
		{"define_property_readonly", "var K = 1;", `Object.defineProperty(globalThis, "K", {writable: false}); K = 9;`, true},
		{"freeze_global", "var K = 1;", "Object.freeze(globalThis); setK(9);", true},
		{"with_global", "var K = 1;", "with (globalThis) { K = 10; }", true},
		{"with_other_object", "var K = 1;", "var o = {}; with (o) { K = 11; }", true},
		{"direct_eval", "var K = 1;", `eval("K = 12");`, false},
		{"indirect_eval", "var K = 1;", `(0, eval)("K = 13");`, false},
		{"eval_var_redeclare", "var K = 1;", `(0, eval)("var K = 14");`, false},
		{"function_redeclare", "var K = 1;", `(0, eval)("function K() { return 0; }");`, false},
		{"proto_chain_receiver", "var K = 1;", "var o = Object.create(globalThis); o.K = 16;", false},
		{"reflect_set_other_receiver", "var K = 1;", `Reflect.set(globalThis, "K", 17, {});`, false},
		{"undefined_then_value", "var K;", "setK(18);", false},
		{"configurable_delete", evalVar, "delete globalThis.K;", false},
		{"configurable_delete_redefine", evalVar, "delete globalThis.K; globalThis.K = 15;", false},
		{"configurable_delete_operator", evalVar, `(0, eval)("delete K");`, true},
		{"configurable_write", evalVar, "setK(19);", false},
		{
			"configurable_getter", evalVar,
			`var n = 20; Object.defineProperty(globalThis, "K", {get: function () { return n++; }, configurable: true});`, false,
		},
		{
			"configurable_setter", evalVar,
			`var store = 30; Object.defineProperty(globalThis, "K", {get: function () { return store; }, ` +
				`set: function (v) { setterLog++; store = v; }, configurable: true}); setK(31);`, false,
		},
	}

	for _, tc := range cases {
		for _, strict := range []bool{false, true} {
			if strict && tc.sloppyOnly {
				continue
			}

			name := tc.name + "/sloppy"
			if strict {
				name = tc.name + "/strict"
			}

			t.Run(name, func(t *testing.T) {
				before := aot.SpecGlobalConstSites()

				gconstRun(t, gconstScenario(tc.decl, tc.mutate), "run", 9, strict)

				if tc.decl != "var K;" {
					require.Greater(t, aot.SpecGlobalConstSites(), before, "expected K to be embedded before the change")
				}
			})
		}
	}
}

// TestSpeculateGlobalConstHostWrites changes an embedded var from Go: between
// calls (Runtime.Set, Value.Set on the global object) and from a Go function
// that compiled code calls in the middle of its loop.
func TestSpeculateGlobalConstHostWrites(t *testing.T) {
	const hostFunc = `
		function hostLoop() {
			var acc = 0;
			for (var i = 0; i < 10; i++) {
				acc += readDirect();
				if (round === 6 && i === 3) hostSetK(i + 40);
			}
			return acc;
		}
	`

	cases := []struct {
		name   string
		script string
		hooks  gconstHooks
	}{
		{
			name:   "runtime_set_between_calls",
			script: gconstScenario("var K = 1;", ""),
			hooks: gconstHooks{beforeRound: func(rt *qngg.Runtime, round int) {
				if round == 5 {
					require.NoError(t, rt.Set("K", 21))
				}
			}},
		},
		{
			name:   "global_value_set_float",
			script: gconstScenario("var K = 1;", ""),
			hooks: gconstHooks{beforeRound: func(rt *qngg.Runtime, round int) {
				if round == 5 {
					require.NoError(t, rt.Global().Set("K", 2.5))
				}
			}},
		},
		{
			name:   "go_function_mid_loop",
			script: gconstScenario("var K = 1;", "hostSetK(i + 30);"),
			hooks: gconstHooks{setup: func(rt *qngg.Runtime) {
				require.NoError(t, rt.SetFunc("hostSetK", func(call *qngg.FunctionCall) (*qngg.Value, error) {
					return nil, rt.Set("K", call.Arg(0).Int64())
				}))
			}},
		},
		{
			name:   "go_function_mid_loop_hot_caller",
			script: gconstScenario("var K = 1;", "") + hostFunc + "function run2() { round++; return hostLoop() + ':' + K; }",
			hooks: gconstHooks{setup: func(rt *qngg.Runtime) {
				require.NoError(t, rt.SetFunc("hostSetK", func(call *qngg.FunctionCall) (*qngg.Value, error) {
					return nil, rt.Global().Set("K", call.Arg(0).Int64())
				}))
			}},
		},
	}

	for _, tc := range cases {
		for _, strict := range []bool{false, true} {
			name := tc.name + "/sloppy"
			if strict {
				name = tc.name + "/strict"
			}

			t.Run(name, func(t *testing.T) {
				entry := "run"
				if tc.name == "go_function_mid_loop_hot_caller" {
					entry = "run2"
				}

				gconstRunHooks(t, tc.script, entry, 9, strict, tc.hooks)
			})
		}
	}
}

// TestSpeculateGlobalConstMidLoopWriter changes an embedded var from a hot
// compiled function in the middle of a hot compiled loop that reads it
// before and after the call.
func TestSpeculateGlobalConstMidLoopWriter(t *testing.T) {
	const script = `
		var MODE = 1;
		var STEP = 2;
		var round = 0;
		function writer(i) {
			// Writes the same value until round 6, then a new one.
			MODE = round === 6 && i === 5 ? 7 : MODE;
		}
		function Acc() { this.v = 0; }
		Acc.prototype.add = function (x) { this.v = this.v + x * MODE + STEP; };
		function loop() {
			var a = new Acc();
			for (var i = 0; i < 12; i++) {
				var before = MODE;
				a.add(i);
				writer(i);
				a.add(MODE + before);
				if (MODE === 7) a.v += STEP * 100;
			}
			return a.v;
		}
		function run() { round++; return loop() + ":" + MODE; }
	`

	for _, strict := range []bool{false, true} {
		before := aot.SpecGlobalConstSites()

		gconstRun(t, script, "run", 10, strict)
		require.Greater(t, aot.SpecGlobalConstSites(), before)
	}
}

// TestSpeculateGlobalConstLexicals covers top-level let/const/class bindings:
// an initialized const is embedded without a guard; let and class bindings
// stay on the IC; reads before initialization still throw.
func TestSpeculateGlobalConstLexicals(t *testing.T) {
	const script = `
		var round = 0;
		function readTDZ() { try { return C1 + C2; } catch (e) { return e.name; } }
		var early = readTDZ() + "," + readTDZ() + "," + readTDZ() + "," + readTDZ() + "," + readTDZ();
		const C1 = 3;
		const C2 = 0.25;
		let L = 5;
		class Klass { static m() { return 1; } }
		const FLAG = true;
		const NUL = null;
		function Box() { this.v = 1; }
		Box.prototype.get = function () { return this.v * C1 + L + (FLAG ? 1 : 0) + (NUL === null ? 2 : 0); };
		function loop() {
			var b = new Box();
			var acc = 0;
			for (var i = 0; i < 10; i++) {
				acc += b.get() + C1 * C2 + Klass.m();
				if (round === 6 && i === 4) { L = 50; Klass = function () {}; Klass.m = function () { return 9; }; }
			}
			return acc;
		}
		function run() { round++; return early + ":" + readTDZ() + ":" + loop() + ":" + L; }
	`

	for _, strict := range []bool{false, true} {
		before := aot.SpecGlobalConstSites()

		gconstRun(t, script, "run", 10, strict)
		require.Greater(t, aot.SpecGlobalConstSites(), before)
	}
}
