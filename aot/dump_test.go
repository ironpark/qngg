package aot_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
)

// TestDumpEnv checks that QNGG_AOT_DUMP writes each compiled module's Wasm,
// its compiled form and a description naming its functions.
func TestDumpEnv(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(aot.DumpEnv, dir)

	rt, err := qngg.New()
	require.NoError(t, err)

	defer rt.Close()

	v, binding, err := aot.EvalBaseline(context.Background(), rt, `
		function add(a, b) { return a + b; }
		add(1, 2);
	`, aot.BaselineConfig{Filename: "dump.js", DisableSpeculate: true, DisableRegExpJIT: true})
	require.NoError(t, err)
	v.Free()

	defer binding.Close()

	txts, err := filepath.Glob(filepath.Join(dir, "*.txt"))
	require.NoError(t, err)
	require.NotEmpty(t, txts)

	var found bool

	for _, txt := range txts {
		desc, err := os.ReadFile(txt)
		require.NoError(t, err)

		if !bytes.HasPrefix(desc, []byte("kind aot\n")) {
			continue
		}

		found = true

		require.Contains(t, string(desc), "add dump.js:2")
		require.Regexp(t, `\twasm\[0\]::function\[\d+\]\t`, string(desc))

		prefix := strings.TrimSuffix(txt, ".txt")

		wasm, err := os.ReadFile(prefix + ".wasm")
		require.NoError(t, err)
		require.True(t, bytes.HasPrefix(wasm, []byte("\x00asm")), "dump is not a Wasm module")

		native, err := os.Stat(prefix + ".cwasm")
		require.NoError(t, err)
		require.Positive(t, native.Size())
	}

	require.True(t, found, "no baseline module dumped")
}
