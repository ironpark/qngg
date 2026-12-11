package aot

import (
	"context"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestTier2StaticClosureCalls covers Tier 2 calls between sibling function
// declarations: outer calls inner directly and reads inner's captured
// variables through inner's own var_refs (outer does not capture them).
func TestTier2StaticClosureCalls(t *testing.T) {
	t.Parallel()

	const src = `
		function make(n) {
			var scale = 2, bias = n;
			function inner(x, i) { return x[i] * scale + bias; }
			function outer(x) {
				var s = 0;
				for (var i = 0; i < x.length; i++) s += inner(x, i);
				return s;
			}
			function swapped(x) {
				var s = 0;
				for (var i = 0; i < x.length; i++) s += other(x, i);
				return s;
			}
			function other(x, i) { return x[i]; }
			function setOther() { other = function (x, i) { return -x[i]; }; }
			return { outer: outer, swapped: swapped, setOther: setOther, setScale: function (v) { scale = v; } };
		}
		var k = make(3), x = new Float64Array([1, 2, 3, 4.5]);
		var r = [k.outer(x), k.swapped(x)];
		k.setScale(5);
		k.setOther();
		r.push(k.outer(x), k.swapped(x));
		r.join(',');
	`

	ctx := context.Background()

	rtInterp, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)

	vi, err := rtInterp.Eval(ctx, src, qngg.WithFilename("static_closures.js"), qngg.WithNonStrict())
	require.NoError(t, err)

	want := vi.String()
	vi.Free()
	require.NoError(t, rtInterp.Close())
	require.Equal(t, "33,10.5,64.5,-10.5", want)

	rt, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)

	va, b, err := EvalBaseline(ctx, rt, src, BaselineConfig{Filename: "static_closures.js", NonStrict: true})
	require.NoError(t, err)

	got := va.String()
	va.Free()

	native, _, _ := b.tier2Counters()
	st := b.Stats()

	require.NoError(t, b.Close())
	require.NoError(t, rt.Close())

	assert.Equal(t, want, got)
	// outer (and swapped, whose call is not static) on Tier 2.
	assert.GreaterOrEqual(t, st.Tier2Functions, 1)
	assert.GreaterOrEqual(t, native, uint64(2), "outer must run on Tier 2 with live captured values")
}
