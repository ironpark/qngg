package aot

import (
	"context"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/stretchr/testify/require"
)

// TestGlobalVarWatchKeepsGlobalShape checks the IC side of watched global
// vars: a put_var IC never caches a watched var, the first change of value
// stops watching it so the IC fills from then on, and that change leaves the
// global object's shape_id alone, so global ICs and Tier 1.5 guards keyed on
// it stay valid.
func TestGlobalVarWatchKeepsGlobalShape(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	rt, err := qngg.New()
	require.NoError(t, err)

	defer func() { _ = rt.Close() }()

	const script = `
		var X = 5;
		function readX() { return X; }
		function writeX(v) { X = v; }
	`

	v, binding, err := EvalBaseline(ctx, rt, script, BaselineConfig{Filename: "watch.js", NonStrict: true})
	require.NoError(t, err)
	v.Free()

	defer func() { require.NoError(t, binding.Close()) }()

	call := func(name string, args ...any) {
		t.Helper()

		fn, err := rt.Get(name)
		require.NoError(t, err)

		defer fn.Free()

		res, err := fn.Call(ctx, nil, args...)
		require.NoError(t, err)
		res.Free()
	}

	read := firstICSite(t, rt, "readX")
	write := firstICSite(t, rt, "writeX")

	call("readX")

	before := read.entries(t)
	require.Len(t, before, 1)
	require.Zero(t, before[0].holderPtr, "X lives in the global object")

	// Storing the value X already holds keeps it watched: no write IC.
	call("writeX", 5)
	require.Empty(t, write.entries(t), "a watched var must not be cached for writing")

	// The first change stops watching X; the next store fills the IC.
	call("writeX", 6)
	call("writeX", 7)
	require.Len(t, write.entries(t), 1, "an unwatched var is cached for writing")

	read.clear(t)
	call("readX")

	after := read.entries(t)
	require.Len(t, after, 1)
	require.Equal(t, before[0].protoEpoch, after[0].protoEpoch, "the global object's shape_id changed")
}
