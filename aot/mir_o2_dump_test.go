package aot

import (
	"fmt"
	"os"
	"testing"

	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/stretchr/testify/require"
)

// TestMIRO2Dump runs the script QNGG_MIR_DUMP names with O2 taking every
// function, as the O2 tests do, and prints the MIR of what O2 compiled,
// the result next to the interpreter's and O2's statistics (a debugging
// aid).
func TestMIRO2Dump(t *testing.T) {
	path := os.Getenv("QNGG_MIR_DUMP")
	if path == "" {
		t.Skip("set QNGG_MIR_DUMP=file.js")
	}

	src, err := os.ReadFile(path) //nolint:gosec // G304: the path the developer named
	require.NoError(t, err)

	withO2(func() {
		mirTrace = func(name string, f *mir.Func) {
			fmt.Fprintf(os.Stderr, "=== %s\n%s\n", name, mir.Format(f))
		}
		defer func() { mirTrace = nil }()

		fmt.Fprintln(os.Stderr, "result:", runO2Case(t, string(src)))
		fmt.Fprintln(os.Stderr, "interp:", interpCase(t, string(src)))
		o2Counters.report(os.Stderr)
	})
}
