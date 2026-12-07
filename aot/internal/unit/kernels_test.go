package unit

import (
	"testing"
)

// kernel is one realistic numeric routine; entry names the function whose
// compilation counts for the yield.
type kernel struct {
	entry string
	src   string
}

// kernels is the coverage corpus: loops, recursion, mutual recursion,
// typed-array algorithms and Math-heavy code, written the way such code is
// usually written (var hoisting, compound assignment, early exits, helper
// functions, arrow consts).
var kernels = []kernel{
	{entry: "dot", src: `function dot(a, b) { let s = 0; for (let i = 0; i < a.length; i++) s += a[i] * b[i]; return s }`},
	{entry: "sum", src: `function sum(a) { var s = 0, i; for (i = 0; i < a.length; i++) { s += a[i]; } return s }`},
	{entry: "mean", src: `function total(a) { let s = 0; for (let i = 0; i < a.length; i++) s += a[i]; return s }
	          function mean(a) { return a.length === 0 ? 0 : total(a) / a.length }`},
	{entry: "variance", src: `function variance(a) {
	    const n = a.length; if (n < 2) return 0;
	    let m = 0; for (let i = 0; i < n; i++) m += a[i]; m /= n;
	    let v = 0; for (let i = 0; i < n; i++) { const d = a[i] - m; v += d * d }
	    return v / (n - 1) }`},
	{entry: "norm2", src: `function norm2(a) { let s = 0; for (let i = 0; i < a.length; i++) s += a[i] * a[i]; return Math.sqrt(s) }`},
	{entry: "maxOf", src: `function maxOf(a) { let m = -Infinity; for (let i = 0; i < a.length; i++) if (a[i] > m) m = a[i]; return m }`},
	{entry: "argmin", src: `function argmin(a) {
	    var best = -1, bv = Infinity, i;
	    for (i = 0; i < a.length; i++) { if (a[i] < bv) { bv = a[i]; best = i } }
	    return best }`},
	{entry: "saxpy", src: `function saxpy(k, x, y) { for (let i = 0; i < x.length; i++) y[i] = k * x[i] + y[i] }`},
	{entry: "scale", src: `const scale = (a, k) => { for (let i = 0; i < a.length; i++) a[i] *= k; return a.length };`},
	{entry: "reverse", src: `function reverse(a) {
	    for (let i = 0, j = a.length - 1; i < j; i++, j--) { const t = a[i]; a[i] = a[j]; a[j] = t } }`},
	{entry: "prefixSum", src: `function prefixSum(a) { for (let i = 1; i < a.length; i++) a[i] += a[i - 1]; return a.length }`},
	{entry: "bubbleSort", src: `function bubbleSort(a) {
	    var n = a.length, i, j, t, swapped;
	    do { swapped = false;
	      for (i = 1; i < n; i++) { if (a[i - 1] > a[i]) { t = a[i - 1]; a[i - 1] = a[i]; a[i] = t; swapped = true } }
	      n--;
	    } while (swapped);
	  }`},
	{entry: "insertionSort", src: `function insertionSort(a) {
	    for (let i = 1; i < a.length; i++) {
	      const x = a[i]; let j = i - 1;
	      while (j >= 0 && a[j] > x) { a[j + 1] = a[j]; j-- }
	      a[j + 1] = x;
	    } }`},
	{entry: "binarySearch", src: `function binarySearch(a, x) {
	    let lo = 0, hi = a.length - 1;
	    while (lo <= hi) { const mid = (lo + hi) >>> 1; const v = a[mid];
	      if (v === x) return mid; if (v < x) lo = mid + 1; else hi = mid - 1 }
	    return -1 }`},
	{entry: "horner", src: `function horner(c, x) { let r = 0; for (let i = c.length - 1; i >= 0; i--) r = r * x + c[i]; return r }`},
	{entry: "fact", src: `function fact(n) { return n <= 1 ? 1 : n * fact(n - 1) }`},
	{entry: "fib", src: `function fib(n) { if (n < 2) return n; return fib(n - 1) + fib(n - 2) }`},
	{entry: "fibIter", src: `function fibIter(n) { let a = 0, b = 1; for (let i = 0; i < n; i++) { const t = a + b; a = b; b = t } return a }`},
	{entry: "gcd", src: `function gcd(a, b) { while (b !== 0) { const t = a % b; a = b; b = t } return a }`},
	{entry: "gcdRec", src: `function gcdRec(a, b) { return b === 0 ? a : gcdRec(b, a % b) }`},
	{entry: "isEven", src: `function isEven(n) { return n === 0 ? true : isOdd(n - 1) }
	            function isOdd(n) { return n === 0 ? false : isEven(n - 1) }`},
	{entry: "collatz", src: `function collatz(n) { let steps = 0; while (n > 1 && steps < 500) { n = n % 2 === 0 ? n / 2 : 3 * n + 1; steps++ } return steps }`},
	{entry: "isPrime", src: `function isPrime(n) {
	    if (n < 2) return false; if (n % 2 === 0) return n === 2;
	    for (let d = 3; d * d <= n; d += 2) if (n % d === 0) return false;
	    return true }`},
	{entry: "sieve", src: `function sieve(n) {
	    if (!(n >= 2 && n < 5000)) return 0;
	    const f = new Uint8Array(n + 1); let count = 0;
	    for (let i = 2; i <= n; i++) { if (f[i] === 0) { count++; for (let j = i * i; j <= n; j += i) f[j] = 1 } }
	    return count }`},
	{entry: "powInt", src: `function powInt(x, n) { let r = 1; n = n | 0; if (n < 0 || n > 64) return 0; while (n > 0) { if (n & 1) r *= x; x *= x; n >>= 1 } return r }`},
	{entry: "sqrtNewton", src: `function sqrtNewton(x) { if (!(x > 0)) return 0; let g = x; for (let i = 0; i < 30; i++) g = 0.5 * (g + x / g); return g }`},
	{entry: "clamp", src: `const clamp = (x, lo, hi) => Math.min(Math.max(x, lo), hi);`},
	{entry: "lerp", src: `const lerp = (a, b, t) => a + (b - a) * t;
	          function smooth(a, b, t) { const u = Math.min(1, Math.max(0, t)); return lerp(a, b, u * u * (3 - 2 * u)) }`},
	{entry: "hypot3", src: `function hypot3(x, y, z) { return Math.sqrt(x * x + y * y + z * z) }`},
	{entry: "deg", src: `const RAD = 57.29577951308232; function deg(x) { return x * RAD } function rad(x) { return x / RAD }`},
	{entry: "gauss", src: `function gauss(x, mu, sigma) { const d = (x - mu) / sigma; return Math.exp(-0.5 * d * d) / (sigma * 2.5066282746310002) }`},
	{entry: "sigmoid", src: `function sigmoid(x) { return 1 / (1 + Math.exp(-x)) }`},
	{entry: "softplus", src: `function softplus(x) { return x > 30 ? x : Math.log(1 + Math.exp(x)) }`},
	{entry: "dist", src: `function dist(x1, y1, x2, y2) { const dx = x2 - x1, dy = y2 - y1; return Math.hypot(dx, dy) }`},
	{entry: "polar", src: `function angle(x, y) { return Math.atan2(y, x) } function polar(x, y) { return angle(x, y) * 180 / Math.PI }`},
	{entry: "wave", src: `function wave(t, f) { return Math.sin(2 * Math.PI * f * t) * Math.cos(t) }`},
	{entry: "xorshift", src: `function xorshift(s) { s |= 0; s ^= s << 13; s ^= s >> 17; s ^= s << 5; return s >>> 0 }`},
	{entry: "popcount", src: `function popcount(x) { x = x >>> 0; let c = 0; while (x) { c += x & 1; x >>>= 1 } return c }`},
	{entry: "hash", src: `function hash(a) { let h = 2166136261; for (let i = 0; i < a.length; i++) { h ^= a[i] & 255; h = Math.imul(h, 16777619) } return h >>> 0 }`},
	{entry: "matmul2", src: `function matmul2(a, b, c) {
	    if (a.length < 4 || b.length < 4 || c.length < 4) return 0;
	    c[0] = a[0] * b[0] + a[1] * b[2]; c[1] = a[0] * b[1] + a[1] * b[3];
	    c[2] = a[2] * b[0] + a[3] * b[2]; c[3] = a[2] * b[1] + a[3] * b[3];
	    return 1 }`},
	{entry: "matvec", src: `function matvec(m, v, out, n) {
	    if (!(n >= 0 && n <= 8)) return;
	    for (let i = 0; i < n; i++) { let s = 0; for (let j = 0; j < n; j++) s += m[i * n + j] * v[j]; out[i] = s } }`},
	{entry: "trace", src: `function trace(m, n) { var s = 0; for (var i = 0; i < n && i < 64; i++) s += m[i * n + i]; return s }`},
	{entry: "convolve", src: `function convolve(x, k, out) {
	    for (let i = 0; i < out.length; i++) { let s = 0;
	      for (let j = 0; j < k.length; j++) { const idx = i - j; if (idx >= 0 && idx < x.length) s += x[idx] * k[j] }
	      out[i] = s } }`},
	{entry: "movingAvg", src: `function movingAvg(a, w, out) {
	    if (!(w >= 1)) return 0; let s = 0, n = 0;
	    for (let i = 0; i < a.length && i < out.length; i++) { s += a[i]; if (i >= w) s -= a[i - w]; else n++; out[i] = s / n }
	    return n }`},
	{entry: "trapezoid", src: `function f(x) { return x * x + 1 }
	               function trapezoid(a, b, n) { if (!(n >= 1 && n <= 200)) return 0; const h = (b - a) / n; let s = 0.5 * (f(a) + f(b));
	                 for (let i = 1; i < n; i++) s += f(a + i * h); return s * h }`},
	{entry: "bisect", src: `function g(x) { return x * x * x - x - 2 }
	            function bisect(lo, hi) { if (!(lo < hi)) return NaN;
	              for (let i = 0; i < 60; i++) { const mid = (lo + hi) / 2; if (g(mid) > 0) hi = mid; else lo = mid } return (lo + hi) / 2 }`},
	{entry: "mandel", src: `function mandel(cr, ci) { let x = 0, y = 0, i = 0;
	    for (; i < 50 && x * x + y * y <= 4; i++) { const t = x * x - y * y + cr; y = 2 * x * y + ci; x = t } return i }`},
	{entry: "histogram", src: `function histogram(a, bins) { for (let i = 0; i < a.length; i++) { const k = Math.floor(a[i]); if (k >= 0 && k < bins.length) bins[k]++ } return bins.length }`},
	{entry: "countIf", src: `function countIf(a, lo, hi) { let c = 0; for (let i = 0; i < a.length; i++) { const v = a[i]; if (v >= lo && v <= hi) c++ } return c }`},
	{entry: "allFinite", src: `function allFinite(a) { for (let i = 0; i < a.length; i++) if (!Number.isFinite(a[i])) return false; return true }`},
	{entry: "anyNaN", src: `function anyNaN(a) { for (let i = 0; i < a.length; i++) { if (Number.isNaN(a[i])) return true } return false }`},
	{entry: "equalArrays", src: `function equalArrays(a, b) { if (a.length !== b.length) return false;
	    for (let i = 0; i < a.length; i++) if (a[i] !== b[i]) return false; return true }`},
	{entry: "fillRamp", src: `function fillRamp(a, start, step) { let v = start; for (let i = 0; i < a.length; i++) { a[i] = v; v += step } }`},
	{entry: "copyScaled", src: `function copyScaled(src, dst, k) { const n = Math.min(src.length, dst.length); for (let i = 0; i < n; i++) dst[i] = src[i] * k; return n }`},
	{entry: "cumMax", src: `function cumMax(a) { if (a.length === 0) return 0; let m = a[0]; for (let i = 1; i < a.length; i++) { m = Math.max(m, a[i]); a[i] = m } return m }`},
	{entry: "round2", src: `function round2(x) { return Math.round(x * 100) / 100 }`},
	{entry: "sign3", src: `function sign3(x) { if (x > 0) return 1; if (x < 0) return -1; return 0 }`},
	{entry: "ackermann", src: `function ack(m, n) { if (!(m >= 0 && m <= 2 && n >= 0 && n <= 5)) return -1;
	    if (m === 0) return n + 1; if (n === 0) return ack(m - 1, 1); return ack(m - 1, ack(m, n - 1)) }
	    function ackermann(m, n) { return ack(m, n) }`},
	{entry: "sumTo", src: `function sumTo(n, acc) { if (!(n > 0)) return acc; return sumTo(n - 1, acc + n) }`},
	{entry: "scratch", src: `function scratch(n) { if (!(n >= 1 && n <= 64)) return 0; const t = new Float64Array(n);
	    for (let i = 0; i < n; i++) t[i] = i * i; let s = 0; for (let i = 0; i < n; i++) s += t[n - 1 - i]; return s }`},
	{entry: "lowpass", src: `function lowpass(x, alpha) { let y = 0; for (let i = 0; i < x.length; i++) { y += alpha * (x[i] - y); x[i] = y } return y }`},
	{entry: "wrapAngle", src: `function wrapAngle(a) { if (!Number.isFinite(a)) return a; a = a % 360; if (a < 0) a += 360; return a }`},
	// Kernels below use features outside the compiled subset; they are in
	// the corpus so the yield is measured on real code, not a curated list.
	{entry: "accumulateVar", src: `function accumulateVar(a) { var s; for (var i = 0; i < a.length; i++) s = (s || 0) + a[i]; return s }`},
	{entry: "firstIndex", src: `function firstIndex(a, x) { for (let i = 0; i < a.length; i++) if (a[i] === x) return i }`},
	{entry: "randomWalk", src: `function randomWalk(n) { let x = 0; for (let i = 0; i < n; i++) x += Math.random() - 0.5; return x }`},
}

// TestKernelYield compiles the corpus, requires at least 90% of the entry
// functions to compile, and runs the differential comparison on every
// compiled function.
func TestKernelYield(t *testing.T) {
	t.Parallel()

	if len(kernels) < 40 {
		t.Fatalf("corpus has %d kernels, want at least 40", len(kernels))
	}

	compiledEntries := make(chan bool, len(kernels))

	t.Run("kernels", func(t *testing.T) {
		t.Parallel()

		for _, k := range kernels {
			t.Run(k.entry, func(t *testing.T) {
				t.Parallel()

				p := compileJS(t, k.src, false, Options{})

				_, ok := p.meta(k.entry)
				compiledEntries <- ok

				if !ok {
					s, _ := p.skipOf(k.entry)
					t.Logf("not compiled: code %d at pc %d: %s", s.Code, s.PC, s.Detail)
				}

				stats := p.diffAll()
				if ok && stats.compared+stats.bails == 0 {
					t.Errorf("the differential run checked nothing")
				}

				if t.Failed() {
					t.Logf("source:\n%s\nIR:\n%s", k.src, p.irText())
				}
			})
		}
	})

	t.Cleanup(func() {
		close(compiledEntries)

		n, reported := 0, 0

		for ok := range compiledEntries {
			reported++

			if ok {
				n++
			}
		}

		yield := float64(n) / float64(len(kernels))
		t.Logf("yield: %d of %d kernels compiled (%.1f%%)", n, len(kernels), 100*yield)

		if reported < len(kernels) {
			return // a -run filter selected some kernels only
		}

		if yield < 0.9 {
			t.Errorf("yield %.1f%% is below 90%%", 100*yield)
		}
	})
}
