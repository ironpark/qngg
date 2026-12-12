package aot

import (
	"context"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tier2PlainPrelude defines NavierStokes-style kernels: closures over
// captured grid dimensions taking plain number-only Arrays, some calling
// each other (lin_solve -> set_bnd, project -> lin_solve) through captured
// static closures.
const tier2PlainPrelude = `
function Field(w, h) {
	var width = w, height = h, rowSize = w + 2, size = (w + 2) * (h + 2);
	var iterations = 3;

	function addFields(x, s, dt) {
		for (var i = 0; i < size; i++) x[i] += dt * s[i];
	}

	function set_bnd(b, x) {
		if (b === 1) {
			for (var i = 1; i <= width; i++) {
				x[i] = x[i + rowSize];
				x[i + (height + 1) * rowSize] = x[i + height * rowSize];
			}
			for (var j = 1; j <= height; j++) {
				x[j * rowSize] = -x[1 + j * rowSize];
				x[(width + 1) + j * rowSize] = -x[width + j * rowSize];
			}
		} else if (b === 2) {
			for (var i = 1; i <= width; i++) {
				x[i] = -x[i + rowSize];
				x[i + (height + 1) * rowSize] = -x[i + height * rowSize];
			}
			for (var j = 1; j <= height; j++) {
				x[j * rowSize] = x[1 + j * rowSize];
				x[(width + 1) + j * rowSize] = x[width + j * rowSize];
			}
		} else {
			for (var i = 1; i <= width; i++) {
				x[i] = x[i + rowSize];
				x[i + (height + 1) * rowSize] = x[i + height * rowSize];
			}
			for (var j = 1; j <= height; j++) {
				x[j * rowSize] = x[1 + j * rowSize];
				x[(width + 1) + j * rowSize] = x[width + j * rowSize];
			}
		}
		var maxEdge = (height + 1) * rowSize;
		x[0] = 0.5 * (x[1] + x[rowSize]);
		x[maxEdge] = 0.5 * (x[1 + maxEdge] + x[height * rowSize]);
		x[(width + 1)] = 0.5 * (x[width] + x[(width + 1) + rowSize]);
		x[(width + 1) + maxEdge] = 0.5 * (x[width + maxEdge] + x[(width + 1) + height * rowSize]);
	}

	function lin_solve(b, x, x0, a, c) {
		if (a === 0 && c === 1) {
			for (var j = 1; j <= height; j++) {
				var currentRow = j * rowSize;
				++currentRow;
				for (var i = 0; i < width; i++) {
					x[currentRow] = x0[currentRow];
					++currentRow;
				}
			}
			set_bnd(b, x);
		} else {
			var invC = 1 / c;
			for (var k = 0; k < iterations; k++) {
				for (var j = 1; j <= height; j++) {
					var lastRow = (j - 1) * rowSize;
					var currentRow = j * rowSize;
					var nextRow = (j + 1) * rowSize;
					var lastX = x[currentRow];
					++currentRow;
					for (var i = 1; i <= width; i++)
						lastX = x[currentRow] = (x0[currentRow] + a * (lastX + x[++currentRow] + x[++lastRow] + x[++nextRow])) * invC;
				}
				set_bnd(b, x);
			}
		}
	}

	function project(u, v, p, div) {
		var h = -0.5 / Math.sqrt(width * height);
		for (var j = 1; j <= height; j++) {
			var row = j * rowSize;
			var previousRow = (j - 1) * rowSize;
			var prevValue = row - 1;
			var currentRow = row;
			var nextValue = row + 1;
			var nextRow = (j + 1) * rowSize;
			for (var i = 1; i <= width; i++) {
				div[++currentRow] = h * (u[++nextValue] - u[++prevValue] + v[++nextRow] - v[++previousRow]);
				p[currentRow] = 0;
			}
		}
		set_bnd(0, div);
		set_bnd(0, p);
		lin_solve(0, p, div, 1, 4);
		var wScale = 0.5 * width;
		var hScale = 0.5 * height;
		for (var j = 1; j <= height; j++) {
			var prevPos = j * rowSize - 1;
			var currentPos = j * rowSize;
			var nextPos = j * rowSize + 1;
			var prevRow = (j - 1) * rowSize;
			var nextRow = (j + 1) * rowSize;
			for (var i = 1; i <= width; i++) {
				u[++currentPos] -= wScale * (p[++nextPos] - p[++prevPos]);
				v[currentPos] -= hScale * (p[++nextRow] - p[++prevRow]);
			}
		}
		set_bnd(1, u);
		set_bnd(2, v);
		return h;
	}

	function advect(b, d, d0, u, v, dt) {
		var Wdt0 = dt * width;
		var Hdt0 = dt * height;
		var Wp5 = width + 0.5;
		var Hp5 = height + 0.5;
		for (var j = 1; j <= height; j++) {
			var pos = j * rowSize;
			for (var i = 1; i <= width; i++) {
				var x = i - Wdt0 * u[++pos];
				var y = j - Hdt0 * v[pos];
				if (x < 0.5)
					x = 0.5;
				else if (x > Wp5)
					x = Wp5;
				var i0 = x | 0;
				var i1 = i0 + 1;
				if (y < 0.5)
					y = 0.5;
				else if (y > Hp5)
					y = Hp5;
				var j0 = y | 0;
				var j1 = j0 + 1;
				var s1 = x - i0;
				var s0 = 1 - s1;
				var t1 = y - j0;
				var t0 = 1 - t1;
				var row1 = j0 * rowSize;
				var row2 = j1 * rowSize;
				d[pos] = s0 * (t0 * d0[i0 + row1] + t1 * d0[i0 + row2]) + s1 * (t0 * d0[i1 + row1] + t1 * d0[i1 + row2]);
			}
		}
		set_bnd(b, d);
	}

	// Like advect, but clamped one cell too far: i1 can index past the row.
	function advectWide(d, d0, u, dt) {
		var Wdt0 = dt * width;
		var Wp5 = width + 1.5;
		for (var j = 1; j <= height; j++) {
			var pos = j * rowSize;
			for (var i = 1; i <= width; i++) {
				var x = i - Wdt0 * u[++pos];
				if (x < 0.5) x = 0.5;
				else if (x > Wp5) x = Wp5;
				var i0 = x | 0;
				d[pos] = d0[i0 + 1 + (height + 1) * rowSize];
			}
		}
	}

	return {
		advect: advect,
		advectWide: advectWide,
		addFields: addFields,
		set_bnd: set_bnd,
		lin_solve: lin_solve,
		project: project,
		resize: function (w2, h2) {
			width = w2; height = h2; rowSize = w2 + 2; size = (w2 + 2) * (h2 + 2);
		},
		setIterations: function (n) { iterations = n; },
		size: function () { return size; },
	};
}

function scale(x, k) {
	for (var i = 0; i < x.length; i++) x[i] *= k;
	return x.length;
}

function nums(n, seed) {
	var a = [];
	for (var i = 0; i < n; i++) a.push(((i * 7919 + seed * 104729) % 1000) / 37 - 13);
	return a;
}

function dump(a) {
	var out = [];
	for (var i = 0; i < a.length; i++) {
		var v = a[i];
		out.push(typeof v === 'number' && Object.is(v, -0) ? '-0' : String(v));
	}
	return out.join(',');
}

function step(f, u, v, p, div, dens) {
	f.addFields(u, p, 0.25);
	f.lin_solve(1, u, p, 0.5, 3);
	f.lin_solve(0, dens, u, 0, 1);
	var h = f.project(u, v, p, div);
	f.advect(1, p, u, u, v, 0.1);
	f.advect(0, dens, p, u, v, 0.25);
	return h;
}
`

type tier2PlainCase struct {
	name string
	body string
	// native/declines: the guard counters must be > 0 (true) or == 0.
	native, declines bool
	// anyDeclines skips the declines check.
	anyDeclines bool
}

var tier2PlainCases = []tier2PlainCase{
	{name: "Plain", native: true, body: `
		var f = Field(6, 5), n = f.size();
		var u = nums(n, 1), v = nums(n, 2), p = nums(n, 3), div = nums(n, 4), dens = nums(n, 5);
		var hs = [];
		for (var it = 0; it < 4; it++) hs.push(step(f, u, v, p, div, dens));
		[hs.join(','), dump(u), dump(v), dump(p), dump(div), dump(dens)].join('|');
	`},
	{name: "IntegerElements", native: true, body: `
		var f = Field(3, 3), n = f.size();
		var u = [], s = [];
		for (var i = 0; i < n; i++) { u.push(i); s.push(n - i); }
		f.addFields(u, s, 2);
		f.lin_solve(0, s, u, 0, 1);
		var m = new Map();
		m.set(u[3], 'k');
		[dump(u), dump(s), m.get(3 + 2 * (n - 3)), u.indexOf(u[4]), u.includes(s[5])].join('|');
	`},
	// Only addFields has a Float64Array variant: the others can store out of
	// bounds after a store (their plain variants are entry range guarded).
	{name: "Float64Array", native: true, anyDeclines: true, body: `
		var f = Field(5, 4), n = f.size();
		var u = Float64Array.from(nums(n, 1)), v = Float64Array.from(nums(n, 2));
		var p = Float64Array.from(nums(n, 3)), div = Float64Array.from(nums(n, 4)), dens = Float64Array.from(nums(n, 5));
		var h = step(f, u, v, p, div, dens);
		[h, dump(u), dump(v), dump(p), dump(div), dump(dens)].join('|');
	`},
	{name: "SpecialValues", native: true, body: `
		var f = Field(4, 4), n = f.size();
		var u = nums(n, 1), s = nums(n, 2);
		u[7] = NaN; u[8] = -0; u[9] = Infinity; u[10] = 2147483648; u[11] = -2147483649; u[12] = 1e300;
		s[7] = -0; s[8] = -0; s[13] = -Infinity; s[14] = 0.1;
		f.addFields(u, s, -1);
		f.set_bnd(2, s);
		[dump(u), dump(s)].join('|');
	`},
	{name: "Aliased", native: true, body: `
		var f = Field(5, 5), n = f.size();
		var u = nums(n, 1), v = nums(n, 2);
		f.lin_solve(2, u, u, 0.25, 2);
		f.addFields(v, v, 0.5);
		var h = f.project(u, u, v, v);
		[h, dump(u), dump(v)].join('|');
	`},
	{name: "Subclass", native: true, body: `
		class MyArray extends Array {}
		var f = Field(4, 3), n = f.size();
		var u = MyArray.from(nums(n, 1)), s = MyArray.from(nums(n, 2));
		Object.preventExtensions(s);
		f.addFields(u, s, 3);
		f.lin_solve(1, s, u, 1, 5);
		scale(u, 0.5);
		[u instanceof MyArray, Object.isExtensible(s), dump(u), dump(s)].join('|');
	`},
	{name: "NonNumberElements", declines: true, body: `
		var f = Field(4, 4), n = f.size();
		var u = nums(n, 1), s = nums(n, 2), t = nums(n, 3), w = nums(n, 4);
		s[5] = '7'; t[6] = undefined; w[7] = { valueOf: function () { return 42; } };
		f.addFields(u, s, 2);
		f.addFields(u, t, 2);
		f.addFields(u, w, 2);
		s[5] = 7; // the array stays marked as not number-only
		f.addFields(u, s, 1);
		[dump(u), typeof s[5], dump(s)].join('|');
	`},
	{name: "ThrowingElement", declines: true, body: `
		var f = Field(3, 3), n = f.size();
		var u = nums(n, 1), s = nums(n, 2);
		s[4] = { valueOf: function () { throw new Error('boom'); } };
		var msg;
		try { f.addFields(u, s, 2); } catch (e) { msg = e.message; }
		[msg, dump(u)].join('|');
	`},
	{name: "Holes", declines: true, body: `
		var f = Field(3, 3), n = f.size();
		var u = nums(n, 1), s = nums(n, 2), t = nums(n, 3), w = new Array(n);
		s.length = n + 4;          // length != element count
		delete t[3];               // not a fast array any more
		for (var i = 0; i < n - 1; i++) w[i] = i; // last element missing
		f.addFields(u, s, 1);
		f.addFields(u, t, 1);
		f.addFields(u, w, 1);
		var r = [scale(s, 2), scale(t, 3), scale(w, 4)];
		[dump(u), s.length, 3 in t, dump(w), dump(s), dump(t), r].join('|');
	`},
	{name: "Frozen", declines: true, body: `
		var f = Field(3, 3), n = f.size();
		var u = Object.freeze(nums(n, 1)), s = nums(n, 2);
		f.addFields(u, s, 1);
		f.lin_solve(0, u, s, 0, 1);
		[dump(u), Object.isFrozen(u)].join('|');
	`},
	{name: "OutOfBounds", declines: true, body: `
		var f = Field(4, 4), n = f.size();
		var u = nums(n, 1), s = nums(n, 2);
		f.addFields(u, s, 1);
		f.resize(5, 4);            // the arrays are now too short
		f.addFields(u, s, 1);
		f.lin_solve(0, u, s, 0, 1);
		var short = nums(n - 1, 3);
		f.resize(4, 4);
		f.lin_solve(2, short, s, 0.5, 3);
		[u.length, dump(u), short.length, dump(short)].join('|');
	`},
	{name: "AdvectSpecialVelocities", native: true, body: `
		var f = Field(6, 5), n = f.size();
		var u = nums(n, 1), v = nums(n, 2), d = nums(n, 3), d0 = nums(n, 4);
		u[9] = NaN; v[9] = -Infinity; u[10] = 1e300; v[11] = -1e300; u[12] = 2147483648; v[13] = -0;
		u[17] = Infinity; v[17] = NaN; u[20] = -2147483649; v[20] = 4294967296.5;
		f.advect(0, d, d0, u, v, 0.7);
		f.advect(2, d0, d, v, u, -3.5);
		[dump(d), dump(d0)].join('|');
	`},
	{name: "AdvectTooWide", declines: true, body: `
		var f = Field(5, 4), n = f.size();
		var u = nums(n, 1), d = nums(n, 3), d0 = nums(n, 4);
		for (var i = 0; i < n; i++) u[i] = -100; // every x clamps to width + 1.5
		f.advectWide(d, d0, u, 1);
		[dump(d), d.length, d0.length].join('|');
	`},
	{name: "NegativeIndex", declines: true, body: `
		var f = Field(4, 4), n = f.size();
		var u = nums(n, 1), s = nums(n, 2);
		f.resize(-3, 2);           // rowSize -1: negative indexes
		f.lin_solve(0, u, s, 0.5, 2);
		f.set_bnd(1, s);
		[dump(u), dump(s), u[-1], s[-3], Object.keys(s).length].join('|');
	`},
	{name: "NonIntegerCapture", declines: true, body: `
		var f = Field(4, 4), n = f.size();
		var u = nums(n, 1), s = nums(n, 2);
		f.resize(3.5, 2);
		f.addFields(u, s, 1);
		f.lin_solve(0, u, s, 0, 1);
		f.resize(4, 4);
		f.addFields(u, s, 1);
		[dump(u)].join('|');
	`},
	{name: "ResizeBetweenCalls", native: true, body: `
		var f = Field(4, 4), out = [];
		for (var r = 0; r < 3; r++) {
			f.resize(3 + r, 2 + r);
			var n = f.size(), u = nums(n, r), v = nums(n, r + 1), p = nums(n, r + 2), div = nums(n, r + 3), dens = nums(n, r + 4);
			f.setIterations(r + 1);
			out.push(step(f, u, v, p, div, dens), dump(u), dump(dens));
		}
		out.join('|');
	`},
	{name: "WrongArguments", declines: true, body: `
		var f = Field(3, 3), n = f.size();
		var u = nums(n, 1), s = nums(n, 2);
		f.addFields(u, s, '2');
		f.addFields(u, s);
		f.addFields(u, new Proxy(s, {}), 1);
		f.addFields(u, Float64Array.from(s), 1);
		[dump(u)].join('|');
	`},
}

func runTier2PlainParity(t *testing.T, src, filename string, cfg BaselineConfig) (string, BaselineStats, uint64, uint64) {
	t.Helper()

	ctx := context.Background()

	rtInterp, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)

	vi, err := rtInterp.Eval(ctx, src, qngg.WithFilename(filename), qngg.WithNonStrict())
	require.NoError(t, err)

	want := vi.String()
	vi.Free()
	require.NoError(t, rtInterp.Close())

	rt, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)

	cfg.Filename = filename
	cfg.NonStrict = true

	va, b, err := EvalBaseline(ctx, rt, src, cfg)
	require.NoError(t, err)

	got := va.String()
	va.Free()

	st := b.Stats()
	native, declines, _ := b.tier2Counters()

	require.NoError(t, b.Close())
	require.NoError(t, rt.Close())
	assert.Equal(t, want, got, "plain Array Tier 2 must match the interpreter")

	return got, st, native, declines
}

func TestTier2PlainArrays(t *testing.T) {
	t.Parallel()

	for _, tc := range tier2PlainCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			for _, spec := range []bool{false, true} {
				cfg := BaselineConfig{DisableSpeculate: !spec}
				if spec {
					cfg.SpeculateThreshold = 2
					cfg.SyncSpeculate = true
				}

				_, st, native, declines := runTier2PlainParity(t, tier2PlainPrelude+tc.body, "plain_"+tc.name+".js", cfg)
				assert.GreaterOrEqual(t, st.Tier2Functions, 4, "kernels on Tier 2")

				if tc.native {
					assert.Positive(t, native, "plain Array calls must run on Tier 2")
				}

				switch {
				case tc.anyDeclines:
				case tc.declines:
					assert.Positive(t, declines, "guard must decline")
				default:
					assert.Zero(t, declines, "guard must not decline")
				}
			}
		})
	}
}

// tier2ERGKernels exercise the entry range guard's loop shapes. Each takes
// an array and sizes; tier2ERGCases call each with arrays of exactly the
// size it needs (Tier 2 runs) and one element short (the guard declines,
// Tier 1 runs and grows the array or reads undefined).
const tier2ERGKernels = `
function up(x, n) { for (var i = 0; i < n; i++) x[i] = x[i] * 2 + 1; }
function upLe(x, n) { for (var i = 1; i <= n; i++) x[i - 1] += i; }
function down(x, n) { for (var i = n - 1; i >= 0; i--) x[i] = -x[i]; }
function downGt(x, n) { for (var i = n; i > 0; i--) x[i - 1] *= 3; }
function stride(x, n) { for (var i = 0; i < n; i += 3) x[i] += 0.5; }
function derived(x, off, n) { for (var i = 0, k = off; i < n; i++, k++) x[k] = i; }
function derivedDown(x, n) { var k = n; for (var i = 0; i < n; i++) { k--; x[k] += i; } }
function grid(x, w, h) {
	for (var j = 0; j < h; j++)
		for (var i = 0; i < w; i++) x[j * w + i] += j - i;
}
function merge(x, n, flag) {
	var idx = flag > 0 ? 0 : n - 1;
	for (var i = 0; i < 2; i++) x[idx] += i;
}
function inner(x, off, n) { for (var i = 0; i < n; i++) x[off + i] -= 1; }
function outer(x, n) { inner(x, 0, n); inner(x, 1, n - 1); return x.length; }
function swap(x, y, n) { for (var i = 0; i < n; i++) { var t = x[i]; x[i] = y[n - 1 - i]; y[n - 1 - i] = t; } }

function gatherElse(d, d0, u, n) {
	for (var i = 0; i < n; i++) {
		var x = u[i];
		if (x < 0) d[i] = -1;
		else if (x >= n) d[i] = -2;
		else d[i] = d0[x | 0];
	}
}
// NaN passes both tests and x | 0 is then 0: index -3.
function gatherNaN(d, d0, u, n) {
	for (var i = 0; i < n; i++) {
		var x = u[i];
		if (x < 3) d[i] = -1;
		else if (x >= n) d[i] = -2;
		else d[i] = d0[(x | 0) - 3];
	}
}
function gatherThen(d, d0, u, n) {
	for (var i = 0; i < n; i++) {
		var x = u[i];
		d[i] = 0;
		if (x >= 0 && x < n) d[i] = d0[x | 0];
	}
}

function arr(n) { var a = []; for (var i = 0; i < n; i++) a.push(i * 1.25 - 3); return a; }
function show(a) { return a.length + ':' + a.join(','); }
`

func TestTier2PlainEntryRangeGuard(t *testing.T) {
	t.Parallel()

	// Indexes bounded by branch conditions (x | 0 of a clamped x): the
	// guard needs d0.length > n (x < n bounds x | 0 by n), and must decline
	// a one-element d0.
	for _, kernel := range []string{"gatherElse", "gatherThen", "gatherNaN"} {
		for _, d0Len := range []string{"n + 1", "n", "1"} {
			t.Run(kernel+"/"+d0Len, func(t *testing.T) {
				t.Parallel()

				src := tier2ERGKernels + `
					var n = 12, d = arr(n), d0 = arr(` + d0Len + `), u = arr(n);
					u[0] = NaN; u[1] = -0.5; u[2] = 11.999; u[3] = 12; u[4] = -1e300; u[5] = Infinity; u[6] = 0.25;
					u[7] = 2147483648; u[8] = -2147483649; u[9] = 5.5;
					` + kernel + `(d, d0, u, n);
					show(d);
				`

				_, _, native, declines := runTier2PlainParity(t, src, "erg_"+kernel+".js", BaselineConfig{})
				if kernel == "gatherNaN" {
					assert.Positive(t, declines, "index -3 for NaN")

					return
				}

				if d0Len == "n + 1" {
					assert.Positive(t, native)
					assert.Zero(t, declines)
				} else {
					assert.Positive(t, declines)
				}
			})
		}
	}

	cases := []struct{ name, call string }{
		{"Up", "up(a, n)"},
		{"UpLe", "upLe(a, n)"},
		{"Down", "down(a, n)"},
		{"DownGt", "downGt(a, n)"},
		{"Stride", "stride(a, n)"},
		{"Derived", "derived(a, 2, n - 2)"},
		{"DerivedDown", "derivedDown(a, n)"},
		{"Grid", "grid(a, 3, n / 3)"},
		{"MergeLow", "merge(a, n, 0)"},
		{"Outer", "outer(a, n)"},
		{"Swap", "swap(a, b, n)"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			for _, short := range []bool{false, true} {
				// n = 12 elements needed; short arrays have 11.
				size := "12"
				if short {
					size = "11"
				}

				src := tier2ERGKernels + `
					var n = 12, a = arr(` + size + `), b = arr(` + size + `);
					var r = ` + tc.call + `;
					[r, show(a), show(b)].join('|');
				`

				_, _, native, declines := runTier2PlainParity(t, src, "erg_"+tc.name+".js", BaselineConfig{})
				if short {
					assert.Positive(t, declines, "short array: the guard must decline")
				} else {
					assert.Positive(t, native, "exact array: Tier 2 must run")
					assert.Zero(t, declines, "exact array: the guard must not decline")
				}
			}
		})
	}
}

// TestTier2KernelTransitions alternates both versions of one function.
// A stale entry proof, or restarting a partially executed loop, changes the
// visible writes before the getter throws.
func TestTier2KernelTransitions(t *testing.T) {
	t.Parallel()

	const src = `
 function scale(x,k) {
   for (let i=0; i<x.length; i++) x[i] *= k;
   return x.length;
 }
 const log = [];
 function save(x) {
   log.push(Array.from(x, v => Object.is(v,-0) ? "-0" : String(v)).join(","));
 }
 const a = [0, -0, NaN, Infinity, 2];
 const b = Float64Array.from(a);
 scale(a,-1); save(a);
 scale(b,-1); save(b);
 delete a[2];
 scale(a,2); save(a);
 let reads = 0;
 Object.defineProperty(a,3,{get(){ reads++; throw "stop"; }});
 try { scale(a,3); } catch(e) { log.push(e, reads, a[4]); }
 const buf = new ArrayBuffer(40,{maxByteLength:80});
 const view = new Float64Array(buf);
 view.set([1,2,3,4,5]);
 scale(view,2); buf.resize(16); scale(view,3); save(view);
 scale(b,2); save(b);
 log.join("|");
 `
	for _, legacy := range []bool{false, true} {
		_, _, native, declines := runTier2PlainParity(t, src, "transitions.js", BaselineConfig{LegacyBaseline: legacy})
		assert.Equal(t, uint64(3), native)
		assert.Equal(t, uint64(4), declines)
	}
}
