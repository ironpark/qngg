package aot

import (
	"context"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mirFastCases exercise the edges of MIR O0's inline fast paths and the
// instructions it translates beyond M2b; each returns a string the
// interpreter must reproduce. Every function runs often enough for the
// inline caches to be filled and hit.
var mirFastCases = map[string]string{
	"int-overflow": `
function add(a, b) { return a + b; } function sub(a, b) { return a - b; } function mul(a, b) { return a * b; }
function t() {
  const r = [];
  for (let i = 0; i < 3; i++) {
    r.push(add(2147483647, 1), add(-2147483648, -1), sub(-2147483648, 1), sub(2147483647, -1),
      mul(65536, 65536), mul(-65536, 32768), mul(46341, 46341), mul(3, 7));
  }
  return r.join();
}
t()`,
	"neg-zero": `
function mul(a, b) { return a * b; } function div(a, b) { return a / b; } function neg(a) { return -a; }
function mod(a, b) { return a % b; } function sub(a, b) { return a - b; }
function s(x) { return Object.is(x, -0) ? "-0" : String(x); }
function t() {
  const r = [];
  for (let i = 0; i < 3; i++) {
    r.push(s(mul(0, -1)), s(mul(-5, 0)), s(mul(0, 0)), s(div(0, -3)), s(div(-6, 3)), s(div(7, 2)),
      s(div(1, 0)), s(div(-1, 0)), s(div(0, 0)), s(neg(0)), s(neg(-2147483648)), s(neg(0.0)), s(mod(-4, 2)),
      s(mod(4, -3)), s(mod(-7, 3)), s(mod(7, 0)), s(mod(7.5, 2)), s(sub(0, 0)), s(sub(-0, 0)));
  }
  return r.join();
}
t()`,
	"incdec": `
function t() {
  const r = [];
  for (let k = 0; k < 3; k++) {
    let a = 2147483647; a++; let b = -2147483648; b--; let c = 2147483647; const c0 = c++;
    let d = -2147483648; const d0 = d--; let e = 1.5; e++; let f = "7"; f++; let g = null; g--;
    let h = 10n; h++; let u; u++;
    let i = 0; for (let j = 0; j < 100; j++) i++;
    r.push(a, b, c, c0, d, d0, e, f, g, String(h), u, i);
  }
  return r.join();
}
t()`,
	"bitops": `
function bits(a, b) { return [a & b, a | b, a ^ b, a << b, a >> b, a >>> b, ~a].join(":"); }
function t() {
  const r = [];
  const vs = [0, -1, 5, 2147483647, -2147483648, 4294967295, 1.9, -1.9, 2 ** 53, 2 ** 53 + 2, 1e20, -1e20,
    Infinity, -Infinity, NaN, -0, "12", true, null, undefined];
  for (let k = 0; k < 2; k++) for (const a of vs) r.push(bits(a, 3), bits(7, a));
  return r.join();
}
t()`,
	"bigint-mixed": `
function add(a, b) { return a + b; } function and(a, b) { return a & b; } function neg(a) { return -a; }
function lt(a, b) { return a < b; }
function t() {
  const r = [];
  const o = { valueOf() { return 5n; } };
  for (let k = 0; k < 3; k++) {
    r.push(String(add(1n, 2n)), String(add(o, 1n)), String(and(o, 3n)), String(neg(o)), lt(1n, 2), lt(o, 6));
    try { add(o, 1); } catch (e) { r.push(e.constructor.name); }
    try { and(1n, 1); } catch (e) { r.push(e.constructor.name); }
    let x = o; x++; r.push(String(x));
  }
  return r.join();
}
t()`,
	"strings-numbers": `
function add(a, b) { return a + b; } function lt(a, b) { return a < b; } function eq(a, b) { return a == b; }
function seq(a, b) { return a === b; }
function t() {
  const r = [];
  const o = { toString() { return "o"; } }, p = { valueOf() { return 4; } };
  for (let k = 0; k < 3; k++) {
    r.push(add("a", 1), add(1, "a"), add(1.5, "x"), add("x", null), add(o, 1), add(p, 1), add(p, "s"),
      add(true, 1), add(undefined, 1), lt("10", "9"), lt("10", 9), lt(NaN, 1), lt(1, NaN), lt(null, 1),
      eq(null, undefined), eq(0, "0"), eq(o, "o"), eq(NaN, NaN), seq(-0, 0), seq(NaN, NaN), seq("ab", "a" + "b"),
      seq(o, o), eq(1, 1.0), seq(1, 1.0), eq(null, 0), eq(undefined, null), seq(null, undefined));
  }
  return r.join();
}
t()`,
	"truthiness": `
function b(x) { return x ? 1 : 0; } function n(x) { return !x; }
function t() {
  const r = [];
  const vs = [0, -0, 1, -1, NaN, 0.5, "", "0", " ", null, undefined, true, false, {}, [], 0n, 1n, Symbol()];
  for (let k = 0; k < 3; k++) for (const v of vs) r.push(b(v), n(v), v == null, v === undefined);
  return r.join("");
}
t()`,
	"array-elements": `
function get(a, i) { return a[i]; } function put(a, i, v) { a[i] = v; }
function t() {
  const r = [];
  for (let k = 0; k < 3; k++) {
    const a = [1, 2, 3];
    put(a, 3, 4); put(a, 1, "x"); put(a, 7, 8); put(a, -1, 9); put(a, 1.5, 10); put(a, "2", 11);
    r.push(a.join("/"), get(a, 0), get(a, 5), get(a, -1), get(a, 1.5), get(a, "2"), get(a, 100), a.length);
    const h = [1, , 3]; Array.prototype[1] = "proto"; r.push(get(h, 1)); delete Array.prototype[1];
    const f = Object.freeze([1, 2]); put(f, 0, 5); put(f, 2, 6); r.push(f.join(), f.length);
    const n = [1, 2]; Object.preventExtensions(n); put(n, 2, 3); r.push(n.length);
    const s = "abc"; r.push(get(s, 1), get(s, 5));
    const o = { 0: "z", length: 1 }; put(o, 1, "y"); r.push(get(o, 0), get(o, 1));
    const big = []; for (let i = 0; i < 100; i++) put(big, i, i * 2); r.push(big.length, get(big, 99));
    const nums = [3, 1, 2]; put(nums, 1, "9"); r.push(Math.max(...nums), nums.indexOf("9"), nums.includes(1));
  }
  let log = [];
  Object.defineProperty(Array.prototype, "5", { set(v) { log.push(v); }, get() { return "g"; }, configurable: true });
  const a = [0, 1, 2, 3, 4]; put(a, 5, "s"); r.push(log.join(), a.length, get(a, 5));
  delete Array.prototype[5];
  const strict = (function() { "use strict"; return function(a, i, v) { a[i] = v; }; })();
  try { strict(Object.freeze([1]), 0, 2); } catch (e) { r.push(e.constructor.name); }
  return r.join();
}
t()`,
	"typed-arrays": `
function get(a, i) { return a[i]; } function put(a, i, v) { a[i] = v; }
function t() {
  const r = [];
  for (let k = 0; k < 3; k++) {
    const c = new Uint8ClampedArray(4), u = new Uint8Array(4), i32 = new Int32Array(4), f32 = new Float32Array(2);
    const f64 = new Float64Array(2), u32 = new Uint32Array(2);
    put(c, 0, 300); put(c, 1, -5); put(c, 2, 1.5); put(c, 3, "7");
    put(u, 0, 257); put(u, 1, -1); put(u, 9, 4); put(i32, 0, 2 ** 31); put(i32, 1, -0.5);
    put(f32, 0, 0.1); put(f64, 0, -0); put(f64, 1, NaN); put(u32, 0, -1); put(u32, 1, 2 ** 32 + 3);
    r.push([...c].join("/"), [...u].join("/"), [...i32].join("/"), get(f32, 0), Object.is(get(f64, 0), -0),
      get(f64, 1), get(u32, 0), get(u32, 1), get(u, 9), get(u, -1), u.length, c.length);
  }
  return r.join();
}
t()`,
	"property-ics": `
function getx(o) { return o.x; } function setx(o, v) { o.x = v; } function len(o) { return o.length; }
function t() {
  const r = [];
  const shapes = [{ x: 1 }, { a: 0, x: 2 }, { b: 0, x: 3 }, { c: 0, x: 4 }, { d: 0, x: 5 }, { e: 0, x: 6 }];
  for (let k = 0; k < 4; k++) for (const o of shapes) { r.push(getx(o)); setx(o, getx(o) + 1); }
  const proto = { x: "p" }; const child = Object.create(proto);
  for (let k = 0; k < 3; k++) r.push(getx(child));
  proto.x = "q"; r.push(getx(child)); child.x = "own"; r.push(getx(child), proto.x);
  let calls = 0;
  const gp = { get x() { calls++; return "getter"; }, set x(v) { calls += v; } };
  const gc = Object.create(gp);
  for (let k = 0; k < 3; k++) { r.push(getx(gc)); setx(gc, 10); }
  r.push(calls, Object.keys(gc).length);
  const fz = Object.freeze({ x: 1 }); for (let k = 0; k < 3; k++) { setx(fz, 2); r.push(getx(fz)); }
  const px = new Proxy({}, { get(t, k) { return "proxy:" + String(k); }, set(t, k, v) { r.push("set:" + v); return true; } });
  for (let k = 0; k < 2; k++) { r.push(getx(px)); setx(px, k); }
  const d = { x: 1, y: 2 }; for (let k = 0; k < 3; k++) { r.push(getx(d)); if (k === 1) delete d.x; }
  for (let k = 0; k < 2; k++) r.push(getx("str"), len("héllo"), len([1, 2, 3]), len([1, , 3]), len({ length: "L" }),
    len(function(a, b) {}), len(new Uint8Array(5)), len("a" + "bc".repeat(k + 1)));
  try { getx(null); } catch (e) { r.push(e.constructor.name); }
  try { setx(undefined, 1); } catch (e) { r.push(e.constructor.name); }
  r.push(getx(5), getx(true));
  Number.prototype.x = "num"; r.push(getx(5)); delete Number.prototype.x;
  String.prototype.x = "sp"; r.push(getx("s")); delete String.prototype.x; r.push(getx("s"));
  return r.join();
}
t()`,
	"object-literals": `
function mk(x) {
  return [
    { a: x, b: [x], c: { d: x, e: { f: x } } },
    { r: 0.5, g: 0, b: 1, m: function() { return this.r; }, a1: 1, a2: 2, a3: 3, a4: 4, a5: 5, a6: 6 },
    { a: 1, a: x, b: 2 }, { 0: x, 1: "y", z: 2 }, { ["k" + x]: x, s: 1 }, { __proto__: { p: "proto" }, q: x },
    { get g() { return x; }, h: 2 }, { a: x, ...{ b: 2 }, c: 3 }, { a: (() => { if (x > 100) throw x; return x; })(), b: 2 },
  ];
}
function t() {
  const r = [];
  for (let k = 0; k < 4; k++) {
    const o = mk(k);
    r.push(JSON.stringify(o), o[1].m(), o[5].p, o[6].g, Object.keys(o[3]).join("/"));
  }
  try { mk(1000); } catch (e) { r.push("threw " + e); }
  return r.join();
}
t()`,
	"instanceof": `
function A() {} function B() {} B.prototype = Object.create(A.prototype);
function io(a, b) { return a instanceof b; }
function t() {
  const r = [];
  let deep = new B(); for (let i = 0; i < 12; i++) deep = Object.create(deep);
  const px = new Proxy(new B(), {});
  const bound = A.bind(null);
  class C extends B {} class H { static [Symbol.hasInstance](x) { return x === 1; } }
  for (let k = 0; k < 4; k++) {
    r.push(io(new A(), A), io(new B(), A), io(new A(), B), io(1, A), io("s", String), io(null, A), io(deep, A),
      io(px, B), io(new B(), bound), io(new C(), A), io(1, H), io(Object.create(null), A), io([], Array), io(io, Function));
    if (k === 2) A.prototype = {};
  }
  try { io({}, {}); } catch (e) { r.push(e.constructor.name); }
  try { io({}, () => {}); } catch (e) { r.push(e.constructor.name); }
  return r.join();
}
t()`,
	"globals": `
var gv = 1;
function readg() { return gv; } function writeg(v) { gv = v; } function readl() { return gl; }
function readu() { return typeof undef1; }
function t() {
  const r = [];
  for (let k = 0; k < 3; k++) { writeg(k); r.push(readg()); }
  try { readl(); } catch (e) { r.push(e.constructor.name); }
  r.push(readu());
  globalThis.undef1 = 3; r.push(readu());
  Object.defineProperty(globalThis, "gv2", { get() { return "getter"; }, configurable: true });
  function readg2() { return gv2; }
  for (let k = 0; k < 3; k++) r.push(readg2());
  delete globalThis.gv2; try { readg2(); } catch (e) { r.push(e.constructor.name); }
  return r.join();
}
const res = t();
let gl = 5;
res + "," + readl()`,
	"mapped-arguments": `
function m1(a, b) { arguments[0] = 10; return a + b; }
function m2(a) { a = 7; return arguments[0]; }
function m3(a, b) { arguments[1] = 3; return [b, arguments.length].join("/"); }
function m4(a) { return arguments[1] + arguments.length; }
function m5(a) { const f = () => a; arguments[0] = "c"; return f(); }
function m6(a) { delete arguments[0]; a = 2; return arguments[0]; }
function t() {
  const r = [];
  for (let k = 0; k < 3; k++) r.push(m1(1, 2), m2(1), m3(1), m3(1, 2), m4(1, 5), m5("x"), m6(1), m2());
  return r.join();
}
t()`,
	"copy-data-properties": `
function t() {
  const r = [];
  for (let k = 0; k < 3; k++) {
    const src = { a: 1, b: 2, c: 3, [Symbol.for("s")]: 4 };
    const { a, ...rest } = src;
    const spread = { ...src, b: 9, ...null, ...undefined, ..."hi" };
    let n = 0; const g = { get x() { n++; return n; } };
    const sp = { ...g, ...g };
    r.push(a, JSON.stringify(rest), JSON.stringify(spread), sp.x, n, Object.getOwnPropertySymbols(rest).length);
  }
  return r.join();
}
t()`,
	"super-value": `
class A { get v() { return "A" + this.n; } set v(x) { this.n = x; } m(k) { return k; } }
class B extends A {
  constructor() { super(); this.n = 1; }
  get(k) { return super[k]; } put(k, v) { super[k] = v; } call(k) { return super[k]("c"); }
  plain() { super.q = 5; return this.q; }
}
function t() {
  const r = []; const b = new B();
  for (let k = 0; k < 3; k++) { r.push(b.get("v"), b.call("m")); b.put("v", k); r.push(b.n, b.plain()); }
  return r.join();
}
t()`,
}

// TestMIRFastPaths checks each case against the interpreter with leak
// checking, and that MIR O0 compiled every function of it.
func TestMIRFastPaths(t *testing.T) {
	mirOverride.Store(1)
	defer mirOverride.Store(0)

	ctx := context.Background()

	for name, src := range mirFastCases {
		t.Run(name, func(t *testing.T) {
			want := func() string {
				rt, err := qngg.New()
				require.NoError(t, err)

				defer func() { require.NoError(t, rt.Close()) }()

				v, err := rt.Eval(ctx, src, qngg.WithNonStrict())
				require.NoError(t, err)

				defer v.Free()

				return v.String()
			}()

			for _, spec := range []bool{false, true} {
				rt, err := qngg.New(qngg.WithLeakCheck())
				require.NoError(t, err)

				mirCounters.mu.Lock()
				before, rejBefore := mirCounters.MIRFuncs, mirCounters.Funcs-mirCounters.MIRFuncs
				mirCounters.mu.Unlock()

				v, b, err := EvalBaseline(ctx, rt, src, BaselineConfig{NonStrict: true, DisableSpeculate: !spec})
				require.NoError(t, err)

				got := v.String()
				v.Free()
				require.NoError(t, b.Close())
				require.NoError(t, rt.Close())

				assert.Equal(t, want, got, "speculation %v", spec)

				mirCounters.mu.Lock()
				errs := mirCounters.Errors
				mirCounters.Errors = nil
				compiled := mirCounters.MIRFuncs - before
				rejected := mirCounters.Funcs - mirCounters.MIRFuncs - rejBefore
				rejects := mirCounters.Rejects
				mirCounters.mu.Unlock()

				assert.Empty(t, errs)
				assert.Positive(t, compiled)
				assert.Zero(t, rejected, "rejects: %v", rejects)
			}
		})
	}
}
