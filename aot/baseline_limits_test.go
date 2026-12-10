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

// TestBaselineLeavesHugeFunctionsToInterpreter evaluates a script whose
// module-factory-like function is too large for Cranelift to compile in
// reasonable time and memory (thousands of captured variables over
// thousands of joins, the shape of a minified parser in prettier whose
// compilation took 6.4 GB and then aborted the process). Baseline AOT must
// leave that function on the interpreter, compile the rest, and produce the
// same result.
func TestBaselineLeavesHugeFunctionsToInterpreter(t *testing.T) {
	t.Parallel()

	const k, n = 1000, 1500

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

	b.WriteString("\treturn function () { return v0")

	for i := 1; i < k; i++ {
		fmt.Fprintf(&b, " + v%d", i)
	}

	b.WriteString("; };\n}\n")
	b.WriteString("function h(x) { return (x * 31 + 7) % 1009; }\n")
	b.WriteString("big(h)();\n")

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

	rt, err := qngg.New()
	require.NoError(t, err)
	defer rt.Close()

	val, binding, err := aot.EvalBaseline(context.Background(), rt, b.String(), aot.BaselineConfig{Filename: "huge.js"})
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

	assert.Contains(t, reason, "function too large", "skipped: %+v", binding.Skipped())
	assert.Positive(t, binding.Stats().CompiledFunctions, "h and the closure must still be compiled")
}
