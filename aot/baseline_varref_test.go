package aot_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// varRefCases read and write variables that inner closures capture, from the
// function that owns them and from the closures. /*PAD*/ marks each function
// owning captured variables; the test runs every case as written and with
// enough extra captured variables there to make baseline keep the JSVarRef
// pointers in a linear-memory array instead of one Wasm local each.
var varRefCases = []struct {
	name string
	src  string // run() returns a JSON string of results
}{
	{
		name: "letConstTDZ",
		src: `
function f(c) {
  /*PAD*/
  var out = [];
  const g = () => x;
  const h = (v) => { x = v; };
  try { out.push(g()); } catch (e) { out.push(e.name); }
  try { out.push(x); } catch (e) { out.push(e.name); }
  try { x = 1; } catch (e) { out.push(e.name); }
  let x = c;
  out.push(g(), x);
  h(c * 2);
  out.push(x, g());
  x = x + 1;
  out.push(g());
  const k = c + 1;
  const gk = () => k;
  out.push(gk(), k);
  return out;
}
function run() {
  var out = [];
  for (var i = 0; i < 40; i++) out.push(f(i));
  return JSON.stringify(out);
}`,
	},
	{
		name: "varAndArgs",
		src: `
function f(a, b, s) {
  /*PAD*/
  var n = 0;
  var get = function () { return [a, b, n, s]; };
  var set = function (v) { a = v; n++; s = s + "!"; };
  a = a * 2;
  b++;
  b--;
  b += 3;
  n += a;
  set(a + 1);
  s += "?";
  var r = get();
  r.push(a, b, n, s);
  return r;
}
function run() {
  var out = [];
  for (var i = 0; i < 40; i++) out.push(f(i, i + 0.5, "s" + i));
  return JSON.stringify(out);
}`,
	},
	{
		name: "arithmeticOverflowAndFloats",
		src: `
function f(start) {
  /*PAD*/
  let s = start;
  let t = 0.25;
  const get = () => [s, t];
  for (let i = 0; i < 8; i++) {
    s += i;
    s++;
    t += s;
    t--;
  }
  s = 2147483646;
  s++;
  s++;
  let u = -2147483647;
  const gu = () => u;
  u--;
  u--;
  u += -1;
  return get().concat([gu(), u]);
}
function run() {
  var out = [];
  for (var i = 0; i < 40; i++) out.push(f(i * 1.5));
  return JSON.stringify(out);
}`,
	},
	{
		name: "nestedClosures",
		src: `
function f(x) {
  /*PAD*/
  var a = x, log = [];
  function mid(y) {
    /*PAD*/
    var b = y;
    function inner(z) {
      /*PAD*/
      var c = z;
      var bump = function () { a++; b += 2; c *= 3; return a + b + c; };
      log.push(bump(), bump());
      return c;
    }
    log.push(inner(b), b);
    return function () { return a * b; };
  }
  var m = mid(a + 1);
  log.push(m(), a);
  a = 100;
  log.push(m());
  return log;
}
function run() {
  var out = [];
  for (var i = 0; i < 40; i++) out.push(f(i));
  return JSON.stringify(out);
}`,
	},
	{
		name: "closuresCreatedInLoops",
		src: `
function f(n) {
  /*PAD*/
  var fns = [];
  for (let i = 0; i < n; i++) {
    let j = i * 2;
    fns.push(() => i + j);
    i++;
    j += 100;
  }
  for (const k of [1, 2, 3]) fns.push(() => k * n);
  var acc = 0;
  for (var m = 0; m < 3; m++) {
    let w = m;
    fns.push(() => w + acc);
    w = w * 10;
    acc += w;
  }
  return fns.map((g) => g());
}
function run() {
  var out = [];
  for (var i = 0; i < 40; i++) out.push(f(i % 7));
  return JSON.stringify(out);
}`,
	},
	{
		name: "writesAfterReturn",
		src: `
function counter(start, name) {
  /*PAD*/
  var count = start;
  let label = name;
  const obj = { v: start };
  return {
    inc: function () { count++; obj.v += count; return count; },
    rename: function (s) { label = label + s; return label; },
    get: function () { return [count, label, obj.v]; },
  };
}
function run() {
  var cs = [];
  for (var i = 0; i < 6; i++) cs.push(counter(i, "c" + i));
  var out = [];
  for (var r = 0; r < 20; r++) {
    for (var j = 0; j < cs.length; j++) {
      out.push(cs[j].inc());
      if (r % 5 === 0) out.push(cs[j].rename("" + r));
    }
  }
  for (var j = 0; j < cs.length; j++) out.push(cs[j].get());
  return JSON.stringify(out);
}`,
	},
	{
		name: "exceptionsAndCatch",
		src: `
function f(n) {
  /*PAD*/
  let state = "init";
  const get = () => state;
  var out = [];
  for (let i = 0; i < n; i++) {
    let local = "l" + i;
    out.push(() => local + state);
    try {
      if (i % 2) throw new Error("e" + i);
      state = local;
    } catch (e) {
      let caught = e.message;
      out.push(() => caught);
      state = caught;
    } finally {
      local += "f";
    }
  }
  return out.map((g) => g()).concat([get()]);
}
function run() {
  var out = [];
  for (var i = 0; i < 40; i++) out.push(f(i % 5));
  return JSON.stringify(out);
}`,
	},
	{
		// Many returns and throws, through each epilogue of a function
		// whose JSVarRef pointers live on the C stack.
		name: "manyCallsAndThrows",
		src: `
function f(i) {
  /*PAD*/
  let x = i;
  const g = () => x;
  if (i % 3 === 0) throw new Error("t");
  x++;
  return g();
}
function run() {
  var s = 0;
  for (var i = 0; i < 20000; i++) {
    try { s += f(i); } catch (e) { s -= 1; }
  }
  return JSON.stringify(s);
}`,
	},
	{
		name: "generatorCapturesOwner",
		src: `
function f(limit) {
  /*PAD*/
  let n = 0;
  let seen = [];
  function* gen() {
    while (n < limit) { seen.push(n); yield n++; }
  }
  var vals = [...gen()];
  n = 0;
  var again = [];
  for (const v of gen()) { again.push(v); n++; }
  return [vals, again, seen, n];
}
function run() {
  var out = [];
  for (var i = 0; i < 40; i++) out.push(f(i % 6));
  return JSON.stringify(out);
}`,
	},
}

// varRefPad returns declarations of n captured variables and one closure
// capturing all of them.
func varRefPad(n int) string {
	if n == 0 {
		return ""
	}

	var b strings.Builder

	b.WriteString("var ")

	for i := range n {
		if i > 0 {
			b.WriteString(", ")
		}

		fmt.Fprintf(&b, "pad%d = %d", i, i)
	}

	b.WriteString("; var keepPad = function () { return pad0")

	for i := 1; i < n; i++ {
		fmt.Fprintf(&b, " + pad%d", i)
	}

	b.WriteString("; };")

	return b.String()
}

// TestBaselineCapturedVarRefs checks reads and writes of captured variables
// against the interpreter, with their JSVarRef pointers in Wasm locals and
// (padded with many more captured variables) in a linear-memory array.
func TestBaselineCapturedVarRefs(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	configs := []struct {
		name string
		cfg  aot.BaselineConfig
	}{
		{"tier1", aot.BaselineConfig{NonStrict: true, DisableSpeculate: true}},
		{"tier1.5", aot.BaselineConfig{NonStrict: true, SpeculateThreshold: 4, SyncSpeculate: true}},
	}

	for _, tc := range varRefCases {
		for _, pad := range []int{0, 40} {
			src := strings.ReplaceAll(tc.src, "/*PAD*/", varRefPad(pad))

			t.Run(fmt.Sprintf("%s/pad%d", tc.name, pad), func(t *testing.T) {
				t.Parallel()

				rtRef, err := qngg.New()
				require.NoError(t, err)
				defer func() { require.NoError(t, rtRef.Close()) }()

				v, err := rtRef.Eval(ctx, src, qngg.WithFilename("ref.js"), qngg.WithNonStrict())
				require.NoError(t, err)
				v.Free()

				want, err := rtRef.EvalAs[string](ctx, `run()`)
				require.NoError(t, err)

				for _, c := range configs {
					t.Run(c.name, func(t *testing.T) {
						rt, err := qngg.New(qngg.WithLeakCheck())
						require.NoError(t, err)
						defer func() { require.NoError(t, rt.Close()) }()

						cfg := c.cfg
						cfg.Filename = tc.name + ".js"

						v, binding, err := aot.EvalBaseline(ctx, rt, src, cfg)
						require.NoError(t, err)
						v.Free()
						defer func() { require.NoError(t, binding.Close()) }()

						assert.Positive(t, binding.Stats().CompiledFunctions)

						for _, s := range binding.Skipped() {
							assert.NotContains(t, s.Reason, "too large", "skipped %s", s.Name)
						}

						got, err := rt.EvalAs[string](ctx, `run()`)
						require.NoError(t, err)
						assert.Equal(t, want, got)
					})
				}
			})
		}
	}
}
