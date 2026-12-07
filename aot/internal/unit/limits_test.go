package unit

import (
	"strconv"
	"strings"
	"testing"

	"github.com/ironpark/qngg/aot/internal/ir"
)

// TestEngineLimits: functions that would exceed Wasmtime's per-function
// parameter or local limits are skipped with SkipTooLarge (and their callers
// with SkipCalleeSkipped) instead of failing the whole module in the back
// end.
func TestEngineLimits(t *testing.T) {
	t.Parallel()

	params := func(n int) string {
		ps := make([]string, n)
		for i := range ps {
			ps[i] = "p" + strconv.Itoa(i)
		}

		return strings.Join(ps, ", ")
	}

	// 1001 used Number parameters: 1001 Wasm parameters.
	wide := "function wide(" + params(1001) + ") { return " + strings.ReplaceAll(params(1001), ",", " +") + " }\n" +
		"function callsWide(x) { return wide(x) }\n"

	// 600 used Number parameters fit.
	fits := "function fits(" + params(600) + ") { return " + strings.ReplaceAll(params(600), ",", " +") + " }\n"

	// A straight-line body of 30000 additions needs more than 50000 locals.
	var long strings.Builder

	long.WriteString("function long(x) { let s = x;\n")

	for i := range 30000 {
		long.WriteString("s = s * 1.0000001 + " + strconv.Itoa(i%7) + ";\n")
	}

	long.WriteString("return s }\nfunction callsLong(x) { return long(x) + 1 }\nfunction ok(x) { return x + 1 }\n")

	runCases(t, []progCase{
		{
			name: "too many Wasm parameters",
			src:  wide + fits,
			want: map[string]want{
				"wide": skipped(SkipTooLarge), "callsWide": skipped(SkipCalleeSkipped),
				"fits": compiled(strings.Repeat("N", 600), ir.KindNumber),
			},
		},
		{
			name: "too many Wasm locals",
			src:  long.String(),
			want: map[string]want{
				"long": skipped(SkipTooLarge), "callsLong": skipped(SkipCalleeSkipped),
				"ok": compiled("N", ir.KindNumber),
			},
		},
	})
}
