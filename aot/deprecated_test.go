package aot_test

import (
	"context"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	"github.com/stretchr/testify/require"
)

// TestDeprecatedBaselineNames checks that the pre-v0.12 names still work.
func TestDeprecatedBaselineNames(t *testing.T) {
	rt, err := qngg.New()
	require.NoError(t, err)

	defer rt.Close()

	var cfg aot.BaselineConfig //nolint:staticcheck // the deprecated alias is what this tests.

	v, b, err := aot.EvalBaseline(context.Background(), rt, "function f(x) { return x + 1 }; f(41)", cfg) //nolint:staticcheck // as above.
	require.NoError(t, err)

	defer b.Close()
	defer v.Free()

	require.Equal(t, "42", v.String())

	var st aot.BaselineStats = b.Stats() //nolint:staticcheck // as above.
	require.Positive(t, st.CompiledFunctions)
}
