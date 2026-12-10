package aot_test

import (
	"context"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// localRepCases cover locals whose Wasm representation the baseline type
// inference picks from flow-sensitive pass-1 types that the representation of
// another local then loses: recast's Lines.guessTabWidth (the lebab workload
// of the Web Tooling Benchmark) copies a boxed array-index local into an
// unboxed f64 local (`result = w`), which read a never-written f64 stack local
// and returned 0 instead of the tab width. Each script defines run(), whose
// JSON result must match the interpreter's on every tier.
var localRepCases = []struct {
	name string
	src  string
	// tier2 marks a numeric TypedArray case: it records no IC feedback for
	// Tier 1.5 to act on, but auto-promotes to Tier 2 when tiered.
	tier2 bool
}{
	{
		name: "GuessTabWidth",
		src: `
			function guessTabWidth(diffs) {
				var counts = [];
				for (var i = 0; i < diffs.length; ++i) counts[diffs[i]] = ~~counts[diffs[i]] + 1;
				var maxCount = -1, result = 2;
				for (var w = 1; w < counts.length; w += 1) {
					if (counts[w] > maxCount) { maxCount = counts[w]; result = w; }
				}
				return result;
			}
			function run() {
				return [guessTabWidth([0, 4, 4, 4]), guessTabWidth([2, 2, 0]), guessTabWidth([]),
					guessTabWidth([0]), guessTabWidth([8, 8, 1, 4, 4, 4])];
			}`,
	},
	{
		name: "ArgmaxOverHoles",
		src: `
			function argmax(fill) {
				var counts = [1, , , , 3];
				if (fill) counts[2] = 9;
				var maxCount = -1, result = 2;
				for (var w = 1; w < counts.length; w += 1) {
					if (counts[w] > maxCount) { maxCount = counts[w]; result = w; }
				}
				return [result, maxCount, w];
			}
			function argmaxDense() {
				var counts = [1, 3];
				var maxCount = -1, result = 2;
				for (var w = 1; w < 2; w += 1) {
					if (counts[w] > maxCount) { maxCount = counts[w]; result = w; }
				}
				return result;
			}
			function run() { return [argmax(false), argmax(true), argmaxDense()]; }`,
	},
	{
		name: "IndexCopiedToNumericLocal",
		src: `
			function lastPositive(a) {
				var best = 0;
				for (var i = 0; i < a.length; i++) {
					if (a[i] > 0) best = i;
				}
				return [best, best * 2 + 0.5, best | 0];
			}
			function firstHoleIndex(a) {
				var at = -1;
				for (var k = 0; k < a.length; k += 1) {
					if (a[k] === undefined) { at = k; break; }
				}
				return at + 1;
			}
			function run() {
				return [lastPositive([1, -1, 2, 0]), lastPositive([]), lastPositive([, 5, , 7]),
					firstHoleIndex([1, , 3]), firstHoleIndex([1, 2])];
			}`,
	},
	{
		name: "FloatLocalCopiedToIntLocal",
		src: `
			function g(c) {
				var x = 7;
				var z = c | 0;
				var y = x;
				x = 0.5;
				if (c) x = 2.5;
				return [y, x, y + x, z];
			}
			function h(n) {
				var x = 3, y = 0;
				for (var i = 0; i < n; i++) { y = x; x = x / 2; }
				return [y, x];
			}
			function run() { return [g(0), g(1), h(0), h(1), h(3)]; }`,
	},
	{
		name: "LengthGrowthThroughIndexedStore",
		src: `
			function grow(n) {
				var a = [];
				for (var i = 0; i < n; i++) a[a.length] = i * 2;
				var b = [];
				b[3] = 'x';
				var c = [];
				for (var j = 0; j < n; j += 2) c[j] = j;
				var last = -1;
				for (var k = 0; k < c.length; k++) if (c[k] !== undefined) last = k;
				return [a.length, a[n - 1], b.length, 0 in b, c.length, last, JSON.stringify(c)];
			}
			function run() { return [grow(0), grow(1), grow(5)]; }`,
	},
	{
		name: "UndefinedComparisonsAndTruncation",
		src: `
			function cmp(a, i) {
				var v = a[i];
				return [v > -1, v < 1, v >= 0, v <= 0, v == null, v === undefined,
					~~v, v | 0, v >>> 0, ~~v + 1, (v | 0) + 1, -v, +v];
			}
			function count(keys) {
				var counts = [];
				for (var i = 0; i < keys.length; i++) {
					counts[keys[i]] = (counts[keys[i]] | 0) + 1;
				}
				var total = 0;
				for (var w = 0; w < counts.length; w++) total += ~~counts[w];
				return [counts.length, total, JSON.stringify(counts)];
			}
			function run() {
				return [cmp([1, , 3], 1), cmp([1, , 3], 0), cmp([1, , 3], 7), cmp([], 0),
					count([3, 3, 0]), count([]), count([5])];
			}`,
	},
	{
		name:  "TypedArrayArgmax",
		tier2: true,
		src: `
			function argmaxTyped(counts, n) {
				var maxCount = -1, result = 2;
				for (var w = 1; w < n; w += 1) {
					if (counts[w] > maxCount) { maxCount = counts[w]; result = w; }
				}
				return result;
			}
			function run() {
				var f = new Float64Array(6);
				f[4] = 3; f[2] = 1;
				var u = new Int32Array(3);
				return [argmaxTyped(f, f.length), argmaxTyped(f, 3), argmaxTyped(u, u.length), argmaxTyped(f, 0)];
			}`,
	},
}

func TestBaselineLocalRepParity(t *testing.T) {
	t.Parallel()

	for _, tc := range localRepCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx := context.Background()
			// Repeated calls let Tier 1.5 recompile run() and its callees.
			script := tc.src + `
				var out = [];
				for (var rep = 0; rep < 24; rep++) out.push(JSON.stringify(run()));
				out.join("\n");`

			rtInterp, err := qngg.New()
			require.NoError(t, err)
			defer rtInterp.Close()

			want, err := rtInterp.EvalAs[string](ctx, script, qngg.WithFilename(tc.name+".js"))
			require.NoError(t, err)

			t.Run("Tier1", func(t *testing.T) {
				got, st := evalBaselineString(t, script, aot.BaselineConfig{
					Filename: tc.name + ".js", NonStrict: true, DisableSpeculate: true,
				})
				assert.Equal(t, want, got)
				assert.Positive(t, st.CompiledFunctions)
			})

			t.Run("Tier1.5", func(t *testing.T) {
				got, st := evalBaselineString(t, script, aot.BaselineConfig{
					Filename: tc.name + ".js", NonStrict: true, SpeculateThreshold: 4, SyncSpeculate: true,
				})
				assert.Equal(t, want, got)

				if !tc.tier2 {
					assert.Positive(t, st.SpeculatedFunctions)
				}
			})

			t.Run("Tiered", func(t *testing.T) {
				rt, err := qngg.New()
				require.NoError(t, err)
				defer rt.Close()

				ctrl, err := aot.EnableTierUp(rt, aot.TieredConfig{
					Threshold: 2, SpeculateThreshold: 4, SyncSpeculate: true,
				})
				require.NoError(t, err)
				defer func() { require.NoError(t, ctrl.Close()) }()

				got, err := rt.EvalAs[string](ctx, script, qngg.WithFilename(tc.name+".js"))
				require.NoError(t, err)
				assert.Equal(t, want, got)
				assert.Positive(t, ctrl.Stats().CompiledFunctions)

				if tc.tier2 {
					assert.Positive(t, ctrl.Stats().Tier2Functions)
				}
			})
		})
	}
}

func evalBaselineString(t *testing.T, script string, cfg aot.BaselineConfig) (string, aot.BaselineStats) {
	t.Helper()

	rt, err := qngg.New()
	require.NoError(t, err)
	defer rt.Close()

	v, b, err := aot.EvalBaseline(context.Background(), rt, script, cfg)
	require.NoError(t, err)
	defer func() { require.NoError(t, b.Close()) }()
	defer v.Free()

	require.True(t, v.IsString())

	return v.String(), b.Stats()
}
