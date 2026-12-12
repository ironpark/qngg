package aot

import (
	"context"
	"encoding/binary"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/internal/aotbridge"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// o2LoopCases exercise O2's loop versioning (M4c): int32 loops, fast
// array loops and their entry checks, then what breaks them. Each
// returns a string the interpreter must reproduce; each warms its loops
// up first, so O2 compiles them before the interesting calls.
var o2LoopCases = map[string]string{
	"int-overflow": `
function H(a, k) { this.a = a; this.k = k; }
function sum(h, n) { const k = h.k; let s = 0; for (let i = 0; i < n; i++) s += k; return s; }
function mul(h, n) { const k = h.k; let p = 1; for (let i = 0; i < n; i++) p = p * k; return p; }
function neg(h, n) { const x = h.k; let r = 0; for (let i = 0; i < n; i++) r = -x; return r; }
function t() {
  const r = [];
  for (let i = 0; i < 40; i++) r.push(sum(new H(0, i), 10), mul(new H(0, i & 3), 5), neg(new H(0, i), 3));
  r.push(sum(new H(0, 0x40000000), 5), sum(new H(0, -0x40000000), 4), sum(new H(0, 0x7fffffff), 3));
  r.push(mul(new H(0, 3), 40), mul(new H(0, -0x10000), 3), neg(new H(0, -2147483648), 2), 1 / neg(new H(0, 0), 2));
  r.push(sum(new H(0, 0.5), 3), sum(new H(0, "x"), 2));
  for (let i = 0; i < 20; i++) r.push(sum(new H(0, 0x40000000), 3));
  return r.join();
}
t()`,
	"iv-limits": `
function H(a, k) { this.a = a; this.k = k; }
function up(h, n) { let c = 0, j = 0; for (let i = h.k; i <= n; i++) { c = (c + 1) | 0; j = i; } return c + "/" + j; }
function dn(h, n) { let c = 0, j = 0; for (let i = h.k; i >= n; i--) { c = (c + 1) | 0; j = i; } return c + "/" + j; }
function upc(h) { let c = 0, j = 0; for (let i = h.k; i <= 0x7fffffff; i++) { c = (c + 1) | 0; j = i; } return c + "/" + j; }
function dnw(h, n) { let c = 0; let i = h.k; while (--i >= n) c = (c + 1) | 0; return c + "/" + i; }
function t() {
  const r = [];
  for (let i = 0; i < 40; i++) r.push(up(new H(0, i), 10), dn(new H(0, i), 0), upc(new H(0, 0x7ffffff0 + (i & 7))), dnw(new H(0, i), 0));
  r.push(up(new H(0, 0x7ffffff0), 0x7fffffff), dn(new H(0, -0x7ffffff0), -0x80000000), upc(new H(0, 0x7ffffffe)));
  r.push(dnw(new H(0, -0x7ffffff0), -0x80000000), dnw(new H(0, -0x80000000), -0x80000000), up(new H(0, 2147483647), 2147483647));
  return r.join();
}
t()`,
	"to-int32": `
function H(a, k) { this.a = a; this.k = k; }
function bits(h, n) { const a = h.a, k = h.k; let s = 0; for (let i = 0; i < n; i++) s = (s ^ (a[i] | 0) ^ (a[i] >> 3) ^ ~a[i] ^ (a[i] & k)) | 0; return s; }
function sh(h, n) { const a = h.a; let s = 0; for (let i = 0; i < n; i++) s = (s + ((a[i] * 3) << 1)) | 0; return s; }
function t() {
  const r = []; const ints = new H([1, 2, 3, 4, 5, 6, 7, 8], 255);
  for (let i = 0; i < 40; i++) r.push(bits(ints, 8), sh(ints, 8));
  const odd = [0.5, -0.5, 1.5e9, -2.5e9, 4294967296.5, 2 ** 53 + 2, -(2 ** 60) - 4096, 1e300, NaN, Infinity, -Infinity, -0, 2 ** 31, -(2 ** 31) - 1];
  for (const x of odd) r.push(bits(new H([x, 1, x, 2], 255), 4), sh(new H([x, x], 0), 2), bits(new H([3, x], 0.5), 2));
  r.push(bits(new H([1, 2, "3"], 7), 3), bits(new H([1, 2, 3], 2 ** 40 + 5), 3));
  return r.join();
}
t()`,
	"minus-zero": `
function H(a, k) { this.a = a; this.k = k; }
function z(h, n) { const a = h.a; let r = 0; for (let i = 0; i < n; i++) r = a[i] * -1; return r; }
function m(h, n) { const x = h.k; let r = 1; for (let i = 0; i < n; i++) r = (x & 7) * (i - 1); return r; }
function t() {
  const r = []; const h = new H([1, 2, 3, 0], 0);
  for (let i = 0; i < 40; i++) r.push(z(h, 3), m(new H(0, i), 2));
  r.push(1 / z(h, 4), 1 / m(new H(0, 0), 1), 1 / m(new H(0, 8), 1), Object.is(z(h, 4), -0));
  return r.join();
}
t()`,
	// Crypto's am3 (28-bit digits): its products are exact, so the -0
	// checks go to the entry (x's halves) and its steps need no overflow
	// check; odd x (negative, low half 0, 0, a double) fails the entry
	// and runs the generic version, short and long trip counts, and w
	// grows by appending.
	"digits": `
function B(a) { this.a = a; }
function am3(d, i, x, w, j, c, n) {
  const a = d.a; const xl = x & 0x3fff, xh = x >> 14;
  while (--n >= 0) {
    let l = a[i] & 0x3fff; const h = a[i++] >> 14; const m = xh * l + h * xl;
    l = xl * l + ((m & 0x3fff) << 14) + w[j] + c;
    c = (l >> 28) + (m >> 14) + xh * h;
    w[j++] = l & 0xfffffff;
  }
  return c;
}
function run(x, n, neg) {
  const a = [], w = [];
  for (let k = 0; k < n; k++) { a.push(neg && k % 3 == 0 ? -((k * 7919) & 0xfffffff) : (k * 104729) & 0xfffffff); w.push(k & 0xfffff); }
  const c = am3(new B(a), 0, x, w, 0, 0, n);
  const c2 = am3(new B(a), 1, x, w, w.length - 2, 5, n - 1); // w grows
  return [c, c2, w.length, w[0], w[n >> 1], w[w.length - 1]].join(":");
}
function t() {
  const r = [];
  for (let k = 0; k < 40; k++) r.push(run(0x5a5a5a5 + k, 16, false));
  r.push(run(0xfffffff, 1000, false), run(1 << 14, 8, false), run(0, 8, false), run(-0x123456, 8, false));
  r.push(run(0x1234567, 8, true), run(-(1 << 14), 8, true), run(-1, 8, true), run(1 << 14, 8, true), run(2.5, 4, false));
  r.push(run(0x7ffffff, 0, false), run(0x7ffffff, 1, false), run(0x7ffffff, 2, false), run(0x7ffffff, 3000, true));
  return r.join();
}
t()`,
	// Products whose -0 shows: an invariant factor checked at the entry
	// (k > 0, or k >= 0 times a non-negative), both factors in the loop.
	"product-zero": `
function H(a, k) { this.a = a; this.k = k; }
function pz(h, n) { const a = h.a, k = h.k & 0xff; let p = 1, s = 0; for (let i = 0; i < n; i++) { p = (a[i] >> 4) * k; s = (s + p) | 0; } return 1 / p + "/" + s; }
function pv(h, n) { const a = h.a; let p = 1; for (let i = 0; i < n; i++) p = (a[i] & 0xff) * (a[i] >> 8); return 1 / p; }
function pw(h, n) { const a = h.a, k = h.k >> 4; let p = 1; for (let i = 0; i < n; i++) p = k * (a[i] & 0xff); return Object.is(p, -0) + "/" + p; }
function t() {
  const r = []; const pos = [17, 300, 4096, 255, 1023];
  for (let i = 0; i < 40; i++) r.push(pz(new H(pos, 3 + i), 5), pv(new H(pos, 0), 5), pw(new H(pos, 100 + i), 5));
  const neg = [17, -300, -4096, -256, -16];
  r.push(pz(new H(neg, 0), 5), pz(new H(neg, 256), 4), pz(new H(neg, 7), 5), pv(new H(neg, 0), 4), pv(new H(neg, 0), 5));
  r.push(pw(new H([1, 2, 256], -100), 3), pw(new H([1, 2, 256], 0), 3), pw(new H([1, 2, 255], -100), 3));
  for (let i = 0; i < 20; i++) r.push(pv(new H(neg, 0), 4));
  return r.join();
}
t()`,
	// A second induction variable: one an entry range check covers (its
	// step needs no check) and one nothing bounds, near INT32_MAX.
	"second-iv": `
function H(a, k) { this.a = a; this.k = k; }
function two(h, n) { const a = h.a; let j = h.k, s = 0; for (let i = 0; i < n; i++) { s = (s + a[i]) | 0; j++; } return s + "/" + j; }
function cp(h, b, n) { const a = h.a; let j = h.k; for (let i = 0; i < n; i++) b[j++] = a[i]; return j + "/" + b.length; }
function t() {
  const r = []; const a = [1, 2, 3, 4, 5, 6, 7, 8];
  for (let i = 0; i < 40; i++) r.push(two(new H(a, i), 8), cp(new H(a, i & 3), new Array(16).fill(0), 8));
  r.push(two(new H(a, 0x7ffffffd), 8), two(new H(a, -0x80000000), 4), two(new H(a, 0x7fffffff), 1));
  const b = [0, 0]; r.push(cp(new H(a, 2), b, 8), cp(new H(a, 0x7ffffffe), [], 3), cp(new H(a, -1), [0], 2));
  return r.join();
}
t()`,
	// Integral elements tagged float64 (stored by double arithmetic):
	// after the strict int32 tag check deopts, the recompiled loop
	// normalizes them in place; -0, NaN, fractions and values past int32
	// still fail it.
	"double-ints": `
function H(a, k) { this.a = a; this.k = k; }
function f(h, n) { const a = h.a; let s = 0; for (let i = 0; i < n; i++) s = (s + a[i] * 3 + (a[i] >> 1)) | 0; return s; }
function g(h, n) { const a = h.a; let r = 1; for (let i = 0; i < n; i++) r = a[i] * 1; return 1 / r; }
function mk(n, d) { const a = []; for (let i = 0; i < n; i++) a.push((i * 2.5 + d) * 2 - d * 2); return a; }
function t() {
  const r = []; const ints = [];
  for (let i = 0; i < 16; i++) ints.push(i * 5);
  for (let i = 0; i < 40; i++) r.push(f(new H(ints, 0), 16));
  for (let i = 0; i < 40; i++) r.push(f(new H(mk(16, 0.5), 0), 16), g(new H(ints, 0), 16));
  for (let i = 0; i < 40; i++) r.push(g(new H(mk(16, 0.5), 0), 16));
  const z = [1, -0, 2], zg = [3, -0];
  r.push(f(new H(z, 0), 3), Object.is(z[1], -0), g(new H(zg, 0), 2), Object.is(zg[1], -0));
  r.push(f(new H([1, NaN, 2], 0), 3), f(new H([1, 2.5, 2], 0), 3));
  r.push(f(new H([2147483648, 1], 0), 2), f(new H([-2147483649, 1], 0), 2), f(new H(mk(4, 0.25), 0), 4));
  const m = mk(8, 0.5); r.push(f(new H(m, 0), 8), m.join());
  return r.join();
}
t()`,
	"nan-and-floats": `
function H(a, k) { this.a = a; this.k = k; }
function f(h, n) { const a = h.a; let s = 0; for (let i = 0; i < n; i++) s = (s + (a[i] | 0)) | 0; return s; }
function g(h, n) { const a = h.a; let s = 0; for (let i = 0; i < n; i++) s = s + a[i] * 2; return s; }
function t() {
  const r = []; const ints = new H([1, 2, 3, 4, 5, 6, 7, 8], 0);
  for (let i = 0; i < 40; i++) r.push(f(ints, 8), g(ints, 8));
  r.push(f(new H([1.5, NaN, 2, 3], 0), 4), g(new H([1.5, NaN, 2, 3], 0), 4), g(new H([1, 2, 3, 4.25], 0), 4));
  r.push(f(new H([1, 2, "3", 4], 0), 4));
  return r.join();
}
t()`,
	"holes-and-bounds": `
function H(a, k) { this.a = a; this.k = k; }
function s(h, n) { const a = h.a; let r = 0; for (let i = 0; i < n; i++) r = (r + a[i]) | 0; return r; }
function c(h, b, n) { const a = h.a; for (let i = 0; i < n; i++) b[i] = a[i] & 255; return b.join(); }
function t() {
  const r = []; const a = new H([1, 2, 3, 4, 5, 6, 7, 8], 0), b = [0, 0, 0, 0, 0, 0, 0, 0];
  for (let i = 0; i < 40; i++) r.push(s(a, 8), c(a, b, 8));
  r.push(s(new H([1, , 3, 4], 0), 4), s(a, 10), s(new H([1, 2], 0), 3), c(a, [], 4), c(new H([1, , 3], 0), [9, 9, 9], 3));
  Object.defineProperty(Array.prototype, 9, { get() { return 1000; }, configurable: true });
  r.push(s(a, 10));
  delete Array.prototype[9];
  return r.join();
}
t()`,
	"shrink-grow": `
function H(a, k) { this.a = a; this.k = k; }
function sh(h, n) { const a = h.a; let s = 0; for (let i = 0; i < n; i++) { s = (s + (a[i] | 0)) | 0; if (i == 3) a.length = 2; } return s; }
function gr(h, n) { const a = h.a; let s = 0; for (let i = 0; i < n; i++) { s = (s + a[i]) | 0; a.push(i); } return s + "/" + a.length; }
function w(h, b, n) { const a = h.a; for (let i = 0; i < n; i++) a[i] = b[i] | 0; return a.join(); }
function t() {
  const r = [];
  for (let i = 0; i < 40; i++) r.push(sh(new H([1, 2, 3, 4, 5, 6], 0), 6), gr(new H([1, 2, 3], 0), 3), w(new H([0, 0, 0], 0), [4, 5, 6], 3));
  const x = [1, 2, 3, 4]; r.push(w(new H(x, 0), x, 4), w(new H([0, 0], 0), [1, 2, 3, 4], 4));
  return r.join();
}
t()`,
	"frozen-typed": `
function H(a, k) { this.a = a; this.k = k; }
function st(h, n) { const a = h.a; for (let i = 0; i < n; i++) a[i] = (a[i] | 0) + 1; return Array.prototype.join.call(a); }
function t() {
  const r = [];
  for (let i = 0; i < 40; i++) r.push(st(new H([1, 2, 3], 0), 3));
  r.push(st(new H(Object.freeze([1, 2, 3]), 0), 3), st(new H(Object.seal([4, 5]), 0), 2), st(new H(new Int32Array([7, 8, 9]), 0), 3));
  r.push(st(new H(new Float64Array([0.5, 1.5]), 0), 2), st(new H({ 0: 1, 1: 2, length: 2 }, 0), 2), st(new H("abc", 0), 3));
  return r.join();
}
t()`,
	"turns-polymorphic": `
function H(a, k) { this.a = a; this.k = k; }
function s(h, n) { const a = h.a; let r = 0; for (let i = 0; i < n; i++) r = (r + a[i] * 3) | 0; return r; }
function t() {
  const r = []; const a = []; for (let i = 0; i < 64; i++) a.push(i); const h = new H(a, 0);
  for (let i = 0; i < 40; i++) r.push(s(h, 64));
  a[40] = 1.25; r.push(s(h, 64)); a[41] = "7"; r.push(s(h, 64)); a[42] = { valueOf() { a.length = 3; return 1; } };
  r.push(s(h, 64), a.length);
  for (let i = 0; i < 20; i++) r.push(s(new H([i, i + 1, 2.5], 0), 3));
  return r.join();
}
t()`,
	"number-stores": `
function H(a, k) { this.a = a; this.k = k; }
function g(h, x, n) { const a = h.a; let s = 0; for (let i = 0; i < n; i++) { s = s + a[i] * 2; a[i + 1] = x; } return s; }
function g2(h, b, x, n) { const a = h.a; let s = 0; for (let i = 0; i < n; i++) { s = s + a[i] * 2; b[i + 1] = x; } return s; }
function t() {
  const r = [];
  for (let i = 0; i < 40; i++) r.push(g(new H([1.5, 2.5, 3.5, 4.5, 5.5], 0), 0.25, 4), g2(new H([1.5, 2.5, 3.5, 4.5, 5.5], 0), [0, 0, 0, 0, 0], 0.5, 4));
  r.push(g(new H([1.5, 2.5, 3.5, 4.5, 5.5], 0), "s", 4), g(new H([1.5, 2.5, 3.5, 4.5, 5.5], 0), {}, 4));
  const a = [1.5, 2.5, 3.5, 4.5, 5.5];
  r.push(g2(new H(a, 0), a, "s", 4), g2(new H(a, 0), [0, 0, 0, 0, 0], "s", 4));
  return r.join();
}
t()`,
	"fill-alias": `
function H(a, k) { this.a = a; this.k = k; }
function fill(h, a, n) { const r = h.a; while (--n >= 0) r[n] = a[0]; return r.length + ":" + r[0] + r[n + 1]; }
function fill2(h, a, n) { const r = h.a; let s = 0; while (--n >= 0) { r[n] = 1; s = (s + a[n]) | 0; } return s + ":" + r.length; }
function t() {
  const r = [];
  for (let i = 0; i < 40; i++) r.push(fill(new H([], 0), [7], 5), fill2(new H([], 0), [1, 2, 3, 4, 5], 5));
  const x = [3];
  r.push(fill(new H(x, 0), x, 2000), x.length, x[1999]);
  const y = [1, 2];
  r.push(fill2(new H(y, 0), y, 50), y.length, y[0], y[49]);
  r.push(fill2(new H([], 0), [1, 2], 5));
  return r.join();
}
t()`,
	"append-deopts": `
function H(a, k) { this.a = a; this.k = k; }
function app(h, n) { const a = h.a; for (let i = 0; i < n; i++) a[i] = i * 2; return a.length; }
function t() {
  const r = [];
  for (let i = 0; i < 40; i++) r.push(app(new H([0, 0, 0, 0], 0), 4));
  for (let i = 0; i < 400; i++) r.push(app(new H([0, 0], 0), 4));
  return r.join();
}
t()`,
	"countdown-fill": `
function H(a, k) { this.a = a; this.k = k; }
function fill(h, n) { const r = h.a; while (--n >= 0) r[n] = 0; return r.length; }
function copy(h, r, n) { const a = h.a; for (let i = n - 1; i >= 0; --i) r[i] = a[i]; return r.join(); }
function t() {
  const out = [];
  for (let i = 0; i < 40; i++) { const h = new H([], 0); out.push(fill(h, i & 15), h.a.join(""), copy(new H([1, 2, 3, 4], 0), [], 4)); }
  const big = new H([], 0); out.push(fill(big, 5000), big.a[4999], Object.keys(big.a).length);
  const o = [1, 2, 3]; out.push(fill(new H(o, 0), 2), o.join(), copy(new H(o, 0), o, 3));
  const ne = Object.preventExtensions([]); out.push(fill(new H(ne, 0), 3), ne.length);
  return out.join();
}
t()`,
	"called-once": `
function H(a, k) { this.a = a; this.k = k; }
function hot(h, n) { const a = h.a; let s = 0; for (let i = 0; i < n; i++) a.push(i); for (let i = 0; i < n; i++) s = (s + a[i] * a[i]) | 0; return s; }
function t() { return String(hot(new H([], 0), 200000)); }
t()`,
}

// TestMIRO2Loops checks each loop case against the interpreter and that
// O2 versioned loops in them.
func TestMIRO2Loops(t *testing.T) {
	withO2(func() {
		before := o2Snapshot()

		for _, name := range slices.Sorted(maps.Keys(o2LoopCases)) {
			src := o2LoopCases[name]
			t.Run(name, func(t *testing.T) {
				assert.Equal(t, interpCase(t, src), runO2Case(t, src))
			})
		}

		after := o2Snapshot()
		assert.Greater(t, after.Loops.Versioned, before.Loops.Versioned+5, "O2 versioned few loops")
		assert.Equal(t, before.Capped, after.Capped, "a function was left in Tier 1 after too many recompiles")
		assert.Positive(t, after.Loops.Ranges-before.Loops.Ranges, "no entry range check")
		assert.Positive(t, after.Loops.PreExtends-before.Loops.PreExtends, "no countdown pre-extension")
	})
}

// TestMIRO2LoopsOff checks the cases with loop versioning off, as a
// baseline for the mutation tests.
func TestMIRO2LoopsOff(t *testing.T) {
	withO2(func() {
		o2LoopVersioning = false
		defer func() { o2LoopVersioning = true }()

		for _, name := range []string{"int-overflow", "turns-polymorphic"} {
			src := o2LoopCases[name]
			assert.Equal(t, interpCase(t, src), runO2Case(t, src), name)
		}
	})
}

// TestMIRO2LoopOverflowMutation checks that the cases catch int32
// arithmetic without its overflow check.
func TestMIRO2LoopOverflowMutation(t *testing.T) {
	withO2(func() {
		o2Loops.NoOverflowCheck = true
		defer func() { o2Loops.NoOverflowCheck = false }()

		src := o2LoopCases["int-overflow"]
		assert.NotEqual(t, interpCase(t, src), runO2Case(t, src), "the mutation must change a result")
	})
}

// TestMIRO2LoopZeroMutation checks that the cases catch an exact int32
// product without its -0 check.
func TestMIRO2LoopZeroMutation(t *testing.T) {
	withO2(func() {
		o2Loops.NoZeroCheck = true
		defer func() { o2Loops.NoZeroCheck = false }()

		src := o2LoopCases["product-zero"]
		assert.NotEqual(t, interpCase(t, src), runO2Case(t, src), "the mutation must change a result")
	})
}

// TestMIRO2LoopStepMutation checks that the cases catch the step of an
// induction variable no entry range check covers without its overflow
// check.
func TestMIRO2LoopStepMutation(t *testing.T) {
	withO2(func() {
		o2Loops.StepsUnranged = true
		defer func() { o2Loops.StepsUnranged = false }()

		src := o2LoopCases["second-iv"]
		assert.NotEqual(t, interpCase(t, src), runO2Case(t, src), "the mutation must change a result")
	})
}

// TestMIRO2LoopHoistMutation checks that a test catches a load hoisted
// out of a loop that writes what it reads.
func TestMIRO2LoopHoistMutation(t *testing.T) {
	src := `
function P() { this.x = 1; this.y = 2; }
function f(o, n) { let s = 0; for (let i = 0; i < n; i++) { s = (s + o.x) | 0; o.x = i; } return s; }
function t() {
  const r = [];
  for (let i = 0; i < 40; i++) r.push(f(new P(), 10));
  return r.join();
}
t()`

	withO2(func() {
		want := interpCase(t, src)
		assert.Equal(t, want, runO2Case(t, src))

		o2Loops.HoistClobbered = true
		defer func() { o2Loops.HoistClobbered = false }()

		assert.NotEqual(t, want, runO2Case(t, src), "the mutation must change a result")
	})
}

// TestMIRO2LoopDeoptStress runs the loop cases with stress deopts in O2
// code firing at random, inside versioned loops too.
func TestMIRO2LoopDeoptStress(t *testing.T) {
	ctx := context.Background()

	withO2(func() {
		o2StressGuards = true
		defer func() { o2StressGuards = false }()

		rejected := specCompiles.snapshot().Rejected

		var fired uint64

		for _, name := range slices.Sorted(maps.Keys(o2LoopCases)) {
			src := o2LoopCases[name]
			defs := strings.TrimSuffix(strings.TrimSpace(src), "t()")
			want := interpCase(t, src)

			for seed := range uint64(3) {
				rt, err := qngg.New()
				require.NoError(t, err)

				v, b, err := EvalBaseline(ctx, rt, defs+"\n0", BaselineConfig{
					NonStrict: true, SpeculateThreshold: 8, SyncSpeculate: true,
				})
				require.NoError(t, err)
				v.Free()

				host, err := aotbridge.HostFor(rt)
				require.NoError(t, err)

				enableO2Stress(t, host, seed)

				got, err := rt.Eval(ctx, "t()", qngg.WithNonStrict())
				require.NoError(t, err, name)
				assert.Equal(t, want, got.String(), "%s seed %d", name, seed)
				got.Free()

				fired += deoptStressFired(t, host)
				require.NoError(t, b.Close())
				require.NoError(t, rt.Close())
			}
		}

		assert.Positive(t, fired, "no stress deopt from MIR code")
		assert.Equal(t, rejected, specCompiles.snapshot().Rejected, "Wasmtime rejected a speculative module")
	})
}

// TestMIRO2DeferDirectTarget checks that O2's policy leaves to Tier 1.5 a
// function with a loop baseline versions that Tier 1.5 calls directly in
// the same batch (O2 code has no fast ABI entry), and that O2 taking
// every function it can versions its loop. Batches are the asynchronous
// worker's (attachO2).
func TestMIRO2DeferDirectTarget(t *testing.T) {
	w := mirWorkload{name: "direct-target", file: "direct-target.js", src: `
function M(a) { this.a = a; }
// Five arguments: Tier 1.5 calls sum directly instead of inlining it.
function sum(m, b, c, d, e) { const xs = m.a; let s = b; for (let i = c; i < xs.length; i++) s = (s + xs[i] + d) | 0; return s + e; }
function h(m) { let t = 0; for (let k = 0; k < 4; k++) t = (t + sum(m, k, 0, 1, 2)) | 0; return t; }
const m = new M([1, 2, 3, 4, 5, 6]);
function run() { let r = 0; for (let i = 0; i < 200; i++) r = (r + h(m)) | 0; return r; }`}

	const why = "deferred: direct call target with a versioned loop"

	old := o2DeferToTier15
	defer func() { o2DeferToTier15 = old }()

	o2DeferToTier15 = true
	l := o2MeasureLoad(t, w, mirO2, true)
	assert.Positive(t, l.rejects[why], "policy took a direct call target: %v", l.rejects)

	o2DeferToTier15 = false
	l = o2MeasureLoad(t, w, mirO2, true)
	assert.Zero(t, l.rejects[why], "QNGG_MIR_O2_ALL deferred a direct call target")
	assert.Positive(t, l.o2.Loops.Versioned, "no loop versioned")
}

// TestMIRO2FillLowBudget reproduces the interaction of companion loops
// and countdown fills in Crypto. A nearly exhausted counter used to
// send the fill to the generic loop, whose first write (index 39) made
// the array slow for every subsequent user of it.
func TestMIRO2FillLowBudget(t *testing.T) {
	withO2(func() {
		ctx := context.Background()
		rt, err := qngg.New(qngg.WithLeakCheck())
		require.NoError(t, err)
		defer func() { require.NoError(t, rt.Close()) }()
		const src = `
function fill() {
  const h = {a: []}, a = h.a;
  let n = 40;
  while (--n >= 0) a[n] = 7;
  return a;
}
for(let k=0;k<80;k++) fill();`
		before := o2Snapshot()
		v, b, err := EvalBaseline(ctx, rt, src, BaselineConfig{NonStrict: true, SpeculateThreshold: 8, SyncSpeculate: true})
		require.NoError(t, err)
		v.Free()
		defer func() { require.NoError(t, b.Close()) }()
		require.Positive(t, o2Snapshot().Loops.PreExtends-before.Loops.PreExtends)
		host, err := aotbridge.HostFor(rt)
		require.NoError(t, err)
		abi, err := host.ABIOffsets()
		require.NoError(t, err)
		cp, ok := host.(aotbridge.ContextProvider)
		require.True(t, ok)
		vi, ok := host.Binder().(aotbridge.ValueInspector)
		require.True(t, ok)
		fill, err := rt.Get("fill")
		require.NoError(t, err)
		defer fill.Free()

		require.NoError(t, host.Memory().Write(cp.ContextPtr()+abi.CtxInterruptCounter, binary.LittleEndian.AppendUint32(nil, 16)))
		arr, err := fill.Call(ctx, nil)
		require.NoError(t, err)
		defer arr.Free()
		bits, err := vi.ValueBits(arr)
		require.NoError(t, err)
		flags, err := host.Memory().Read(uint32(bits)+abi.ObjFastArrayOff, 1)
		require.NoError(t, err)
		assert.NotZero(t, uint32(flags[0])&abi.ObjFastArrayMask)
		assert.Equal(t, strings.Repeat("7,", 39)+"7", arr.String())
	})
}
