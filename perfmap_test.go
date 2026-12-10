package qngg

import (
	"fmt"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWithPerfMap(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("perf maps are written on Unix only")
	}

	path := fmt.Sprintf("/tmp/perf-%d.map", os.Getpid())
	t.Cleanup(func() { _ = os.Remove(path) })

	plain, err := New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = plain.Close() })

	rt, err := New(WithPerfMap())
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })

	require.NotSame(t, plain.engine, rt.engine, "perf map runtimes run on an engine of their own")
	require.Nil(t, plain.ProfileModules())
	require.Equal(t, int32(42), evalInt(t, rt, "6 * 7"))

	_, err = rt.StartProfile(time.Millisecond)
	require.ErrorIs(t, err, ErrProfilingDisabled)

	mods := rt.ProfileModules()
	require.Len(t, mods, 1)
	require.Equal(t, "qjs", mods[0].Name)
	require.NotZero(t, mods[0].FuncImports)
	require.NotZero(t, mods[0].NumFuncs)

	data, err := os.ReadFile(path)
	require.NoError(t, err)

	for _, idx := range []uint32{mods[0].FuncImports, mods[0].FuncImports + mods[0].NumFuncs - 1} {
		require.True(t, strings.Contains(string(data), fmt.Sprintf(" wasm[0]::function[%d]\n", idx)),
			"perf map lacks qjs function %d", idx)
	}

	// Profiling and perf maps combine.
	both, err := New(WithPerfMap(), WithProfiling())
	require.NoError(t, err)
	t.Cleanup(func() { _ = both.Close() })

	require.NotSame(t, rt.engine, both.engine)

	p, err := both.StartProfile(time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, int32(3), evalInt(t, both, "1 + 2"))

	_, err = p.Stop()
	require.NoError(t, err)
}
