package aot_test

import (
	"context"
	"testing"
	"time"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// callABICase is a script defining run(), which returns a string. Every case
// runs on the interpreter (reference), on Tier 1, on synchronous single-function
// Tier 1.5, and on asynchronously coalesced Tier 1.5 batches, whose intra-batch
// calls use the fast direct Wasm ABI.
type callABICase struct {
	name      string
	nonStrict bool
	src       string
}

// runCallABICase checks result parity on every tier across repeated run()
// calls, and that repeated calls do not grow the object or string count
// (a refcount leak) or crash (an over-free).
func runCallABICase(t *testing.T, tc callABICase) {
	t.Helper()

	// An over-free corrupts the heap and can hang instead of crashing.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	refRT, err := qngg.New()
	require.NoError(t, err)
	defer func() { require.NoError(t, refRT.Close()) }()

	var evalOpts []qngg.EvalOption
	if tc.nonStrict {
		evalOpts = append(evalOpts, qngg.WithNonStrict())
	}

	v, err := refRT.Eval(ctx, tc.src, append([]qngg.EvalOption{qngg.WithFilename(tc.name + ".js")}, evalOpts...)...)
	require.NoError(t, err)
	v.Free()

	// Call run the way the tiers below do, so Error.stack has the same frames.
	refRun, err := refRT.Get("run")
	require.NoError(t, err)

	wantV, err := refRun.Call(ctx, nil)
	require.NoError(t, err)

	want := wantV.String()
	wantV.Free()
	refRun.Free()

	configs := []struct {
		name  string
		cfg   aot.BaselineConfig
		async bool
	}{
		{"tier1", aot.BaselineConfig{DisableSpeculate: true}, false},
		{"tier1.5-sync", aot.BaselineConfig{SpeculateThreshold: 4, SyncSpeculate: true}, false},
		{"tier1.5-batch", aot.BaselineConfig{SpeculateThreshold: 20}, true},
	}

	for _, c := range configs {
		t.Run(c.name, func(t *testing.T) {
			rt, err := qngg.New(qngg.WithLeakCheck())
			require.NoError(t, err)
			defer func() { require.NoError(t, rt.Close()) }()

			cfg := c.cfg
			cfg.Filename = tc.name + ".js"
			cfg.NonStrict = tc.nonStrict

			v, binding, err := aot.EvalBaseline(ctx, rt, tc.src, cfg)
			require.NoError(t, err)
			v.Free()
			defer func() { require.NoError(t, binding.Close()) }()

			run, err := rt.Get("run")
			require.NoError(t, err)
			defer run.Free()

			call := func() {
				t.Helper()

				res, err := run.Call(ctx, nil)
				require.NoError(t, err)
				assert.Equal(t, want, res.String())
				res.Free()
			}

			for range 8 {
				call()
			}

			if c.async {
				deadline := time.Now().Add(3 * time.Second)
				for binding.Stats().SpeculatedFunctions == 0 && time.Now().Before(deadline) {
					time.Sleep(5 * time.Millisecond)
					call()
				}

				require.Positive(t, binding.Stats().SpeculatedFunctions, "expected a Tier 1.5 batch to install")
			}

			// Steady state on the final tier, then a leak check.
			for range 4 {
				call()
			}

			rt.GC()
			before := rt.MemoryUsage()

			for range 8 {
				call()
			}

			rt.GC()
			after := rt.MemoryUsage()

			assert.LessOrEqual(t, after.ObjectCount-before.ObjectCount, int64(4),
				"object leak: before=%d after=%d", before.ObjectCount, after.ObjectCount)
			assert.LessOrEqual(t, after.StringCount-before.StringCount, int64(4),
				"string leak: before=%d after=%d", before.StringCount, after.StringCount)
		})
	}
}

// Callees contain a loop so the small-method inliner rejects them and calls
// stay real calls (fast direct ABI inside a Tier 1.5 batch).
var borrowedThisCases = []callABICase{
	{
		name:      "this_stored_returned_captured",
		nonStrict: true,
		src: `
var kept = [];
function C(v) { this.v = v; }
C.prototype.keep = function () {
  var s = 0;
  for (var i = 0; i < 2; i++) s += this.v;
  kept.push(this);           // store this
  return s;
};
C.prototype.self = function () {
  for (var i = 0; i < 2; i++) this.v++;
  return this;               // return this
};
C.prototype.closure = function () {
  var t = this;
  for (var i = 0; i < 2; i++) t.v += i;
  return function () { return t.v; }; // capture an alias of this
};
C.prototype.arrow = function () {
  for (var i = 0; i < 2; i++) this.v += i;
  return () => this.v;       // captured this (var ref)
};
function run() {
  kept.length = 0;
  var out = 0;
  for (var i = 0; i < 30; i++) {
    out += new C(i).keep();                // temporary receiver owned only by the caller
    out += new C(i).self().v;
    out += new C(i).closure()();
    out += new C(i).arrow()();
  }
  var k = 0;
  for (var j = 0; j < kept.length; j++) k += kept[j].v;
  kept.length = 0;
  return out + ":" + k;
}`,
	},
	{
		name:      "sloppy_primitive_receivers",
		nonStrict: true,
		src: `
String.prototype.lenx = function () {
  var n = 0;
  for (var i = 0; i < 2; i++) n += this.length;
  return n + typeof this;
};
Number.prototype.twice = function () {
  var n = 0;
  for (var i = 0; i < 2; i++) n += this * 1;
  return n + typeof this;
};
String.prototype.nonLeaf = function () {
  var a = [];
  for (var i = 0; i < 2; i++) a.push(this.length + i);
  return a.join("-") + typeof this;
};
Number.prototype.nonLeafThrows = function (n) {
  var a = [];
  for (var i = 0; i < 2; i++) a.push(this + i);
  if (n % 4 == 1) throw new Error("nl" + a.join("/"));
  return a.join("+");
};
var g = this;
function plain() {
  var r = 0;
  for (var i = 0; i < 2; i++) r += (this === g) ? 1 : 0;
  return r;
}
function plainNonLeaf(n) {
  var a = [];
  for (var i = 0; i < 2; i++) a.push(n + i);
  return (this === g) + a.join("~");   // this: undefined boxed to the global object
}
function boxedKeep() {
  var r = [];
  for (var i = 0; i < 2; i++) r.push(this);
  return r[0] === r[1];
}
function run() {
  var out = [];
  for (var i = 0; i < 25; i++) {
    out.push(("ab" + i).lenx(), (i + 0.5).twice(), plain(), plain.call(null),
      plain.call(undefined), boxedKeep.call("s" + i), boxedKeep.call(i), boxedKeep.call(null),
      ("q" + i).nonLeaf(), plainNonLeaf(i));
    try { out.push((i + 0.25).nonLeafThrows(i)); } catch (e) { out.push(e.message); }
  }
  return out.join(",");
}`,
	},
	{
		name: "strict_primitive_and_string_receivers",
		src: `
"use strict";
function who() {
  var r = "";
  for (var i = 0; i < 2; i++) r = typeof this + ":" + String(this);
  return r;
}
function keepThis() {
  var a = [];
  for (var i = 0; i < 2; i++) a.push(this);
  return a;
}
function run() {
  var out = [];
  for (var i = 0; i < 25; i++) {
    var s = "str" + i;
    out.push(who.call(s), who.call(i), who.call(undefined), who.call(null), keepThis.call(s)[1]);
  }
  return out.join(",");
}`,
	},
	{
		name:      "this_survives_exceptions",
		nonStrict: true,
		src: `
function C(v) { this.v = v; }
C.prototype.boom = function (n) {
  var s = 0;
  for (var i = 0; i < 2; i++) s += this.v;
  if (n % 3 == 0) throw new Error("boom" + this.v);
  return s;
};
C.prototype.boomCaught = function (n) {
  try {
    for (var i = 0; i < 2; i++) this.v++;
    return this.boom(n);
  } catch (e) {
    return e.message + this.v;
  }
};
String.prototype.boomStr = function (n) {
  for (var i = 0; i < 2; i++) n++;
  if (n % 2) throw this + n;
  return this.length;
};
function run() {
  var out = [];
  for (var i = 0; i < 30; i++) {
    try { out.push(new C(i).boom(i)); } catch (e) { out.push(e.message); }
    out.push(new C(i).boomCaught(i));
    try { out.push(("x" + i).boomStr(i)); } catch (e) { out.push(e); }
  }
  return out.join(",");
}`,
	},
	{
		name:      "receiver_dropped_by_callee",
		nonStrict: true,
		src: `
var holder = {};
function C(v) { this.v = v; this.buf = [v, v + 1]; }
C.prototype.drop = function () {
  var s = 0;
  holder.obj = null;               // the caller's get_field reference is now the only one
  for (var i = 0; i < 2; i++) s += this.buf[i] + this.v;
  this.buf = null;
  return s;
};
C.prototype.recurse = function (n) {
  var s = this.v;
  for (var i = 0; i < 1; i++) s += i;
  if (n > 0) {
    holder.obj = new C(n);
    s += holder.obj.recurse(n - 1);    // re-entrant call on a fresh receiver
  }
  return s;
};
function run() {
  var out = 0;
  for (var i = 0; i < 30; i++) {
    holder.obj = new C(i);
    out += holder.obj.drop();
    holder.obj = new C(i);
    out += holder.obj.recurse(3);
  }
  return String(out);
}`,
	},
}

func TestCallABIBorrowedThis(t *testing.T) {
	t.Parallel()

	for _, tc := range borrowedThisCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			runCallABICase(t, tc)
		})
	}
}

// Fast-ABI callees materialize their JSStackFrame eagerly in the prologue when
// a non-inlined call post-dominates the entry, and lazily otherwise. Both must
// keep Error.stack (frames, lines and columns) identical to the interpreter.
var frameCases = []callABICase{
	{
		name:      "eager_and_lazy_frames_stack_parity",
		nonStrict: true,
		src: `
function C(n) { this.n = n; }
C.prototype.leaf = function (x) {
  for (var i = 0; i < 1; i++) x += 0;
  if (x % 5 == 0) throw new Error("bad" + x);
  return x + this.n;
};
C.prototype.allPathsCall = function (x) {
  if (x & 1) {
    return this.leaf(x) + 1;
  } else {
    var r = this.leaf(x + 1);
    return r * 2;
  }
};
C.prototype.somePathsCall = function (x) {
  if (x > 1000) return 0;
  return this.allPathsCall(x) + this.leaf(x + 2);
};
C.prototype.throwsWithoutCall = function (x) {
  if (x % 7 == 3) throw "plain" + x;
  return this.allPathsCall(x);
};
function attempt(out, c, m, i) {
  try {
    out.push(c[m](i));
  } catch (e) {
    out.push(typeof e === "string" ? e : e.stack.split("\\n").slice(0, 5).join("|"));
  }
}
function run() {
  var out = [];
  var c = new C(3);
  for (var i = 0; i < 40; i++) {
    attempt(out, c, "allPathsCall", i);
    attempt(out, c, "somePathsCall", i);
    attempt(out, c, "throwsWithoutCall", i);
  }
  return out.join(",");
}`,
	},
}

func TestCallABIFrameMaterialization(t *testing.T) {
	t.Parallel()

	for _, tc := range frameCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			runCallABICase(t, tc)
		})
	}
}
