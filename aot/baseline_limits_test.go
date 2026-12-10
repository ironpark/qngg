package aot_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// hugeFuncSource returns a script whose function big has k variables, each
// initialized by a call of h, then n statements each assigning one of them
// h of another, and the script's value: the sum of all k. With captured,
// big returns a closure computing the sum, so every variable is captured.
func hugeFuncSource(k, n int, captured bool) string {
	var b strings.Builder

	b.WriteString("function big(h) {\n\tvar ")

	for i := range k {
		if i > 0 {
			b.WriteString(", ")
		}

		fmt.Fprintf(&b, "v%d = h(%d)", i, i)
	}

	b.WriteString(";\n")

	for i := range n {
		fmt.Fprintf(&b, "\tv%d = h(v%d);\n", i%k, (i*7+3)%k)
	}

	if captured {
		b.WriteString("\treturn function () { return v0")
	} else {
		b.WriteString("\treturn (v0")
	}

	for i := 1; i < k; i++ {
		fmt.Fprintf(&b, " + v%d", i)
	}

	if captured {
		b.WriteString("; };\n}\nfunction h(x) { return (x * 31 + 7) % 1009; }\nbig(h)();\n")
	} else {
		b.WriteString(");\n}\nfunction h(x) { return (x * 31 + 7) % 1009; }\nbig(h);\n")
	}

	return b.String()
}

// TestBaselineLeavesHugeFunctionsToInterpreter evaluates a script whose
// module-factory-like function is too large for Cranelift to compile in
// reasonable time and memory (a thousand variables live over thousands of
// joins, one Wasm local each). Baseline AOT must leave that function on the
// interpreter, compile the rest, and produce the same result.
//
// The same function with every variable captured by an inner closure (the
// shape of a minified parser in prettier whose compilation took 6.4 GB and
// then aborted the process when each captured variable had a Wasm local)
// keeps the JSVarRef pointers in memory instead, so it must be compiled and
// produce the same result.
func TestBaselineLeavesHugeFunctionsToInterpreter(t *testing.T) {
	t.Parallel()

	const k, n = 1000, 1500

	h := func(x int64) int64 { return (x*31 + 7) % 1009 }
	v := make([]int64, k)

	for i := range v {
		v[i] = h(int64(i))
	}

	for i := range n {
		v[i%k] = h(v[(i*7+3)%k])
	}

	var want int64
	for _, x := range v {
		want += x
	}

	for _, captured := range []bool{false, true} {
		t.Run(fmt.Sprintf("captured=%t", captured), func(t *testing.T) {
			t.Parallel()

			rt, err := qngg.New()
			require.NoError(t, err)
			defer rt.Close()

			src := hugeFuncSource(k, n, captured)

			val, binding, err := aot.EvalBaseline(context.Background(), rt, src, aot.BaselineConfig{Filename: "huge.js"})
			require.NoError(t, err)
			defer func() { require.NoError(t, binding.Close()) }()
			assert.Equal(t, want, val.Int64())
			val.Free()

			var reason string

			for _, s := range binding.Skipped() {
				if s.Name == "big" {
					reason = s.Reason
				}
			}

			if captured {
				assert.Empty(t, reason, "big must be compiled")
			} else {
				assert.Contains(t, reason, "function too large", "skipped: %+v", binding.Skipped())
			}

			assert.Positive(t, binding.Stats().CompiledFunctions, "h must still be compiled")
		})
	}
}
