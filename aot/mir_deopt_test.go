package aot

import (
	"context"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMIRCheckTagTypes checks the type test of CheckTag's exit: f compares
// its argument first, so a CheckTag of it guards each call, and the calls
// whose argument's type is not in the guard's set deopt (counted per site),
// the others do not.
func TestMIRCheckTagTypes(t *testing.T) {
	// Not parallel: mirGuards and mirOverride apply to every compile.
	defer mirOverride.Store(0)
	defer mirGuards.Store(nil)

	mirOverride.Store(1)

	const script = `
function f(x) { return x === 1 ? 1 : 0; }
const args = [1, 2, -3, 1 << 30, 7, 1.5, -0, NaN, "s", {}, [], null, undefined, true, Symbol("y"), 10n, 2n ** 70n];
let n = 0;
for (const a of args) n += f(a);
n`

	// The non-int32 arguments: 1.5, -0 and NaN are float64s.
	cases := []struct {
		types mir.TypeSet
		want  uint32
	}{
		{mir.TInt32, 12},
		{mir.TInt32 | mir.TDouble, 9},
		{mir.TNumber, 9},
		{mir.TString | mir.TObject, 14},
		{mir.TNull | mir.TUndefined | mir.TBool, 14},
		{mir.TSymbol | mir.TBigInt, 14},
		{mir.TAny, 0},
	}

	for _, tc := range cases {
		mirGuards.Store(&mir.DeoptStressOptions{CheckTag: tc.types})

		rt, err := qngg.New()
		require.NoError(t, err)

		v, b, err := EvalBaseline(context.Background(), rt, script, BaselineConfig{NonStrict: true, Filename: "checktag.js"})
		require.NoError(t, err)
		assert.Equal(t, "1", v.String())
		v.Free()

		sites, err := DeoptSiteCounts(rt)
		require.NoError(t, err)

		// The script's own sites go with its bytecode after the eval; f's
		// guard is its only one.
		var got uint32
		for _, s := range sites {
			got += s.Count
		}

		assert.Equal(t, tc.want, got, "types %v: deopts of f (sites %+v)", tc.types, sites)
		assert.LessOrEqual(t, len(sites), 1, "types %v", tc.types)

		require.NoError(t, b.Close())
		require.NoError(t, rt.Close())
	}
}
