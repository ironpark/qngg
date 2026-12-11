package baseline

import (
	"fmt"
	"strings"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/internal/wasmengine"
)

// genBigFunc returns the source of function big(h): k variables initialized
// by calls of h, then n statements each assigning one of them the result of
// calling h on another. Without capture, each variable is a Wasm local. With
// capture, big returns a closure over all k variables, so each one is a
// captured variable, kept in a JSVarRef whose pointer big holds in a Wasm
// local only when it has few (see maxVarRefLocals).
func genBigFunc(k, n int, capture bool) string {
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

	if capture {
		b.WriteString("\treturn function () { return v0")

		for i := 1; i < k; i++ {
			fmt.Fprintf(&b, " + v%d", i)
		}

		b.WriteString("; };\n}\n")
	} else {
		b.WriteString("\treturn v0;\n}\n")
	}

	return b.String()
}

// TestCompileSkipsFunctionsTooLargeForCranelift checks that functions whose
// Wasm Cranelift compiles in super-linear time and memory stay on the
// interpreter instead of failing compilation or taking the process down.
// They model functions of prettier's bundle: a module factory with
// thousands of captured variables (6.4 GB to compile, then an abort on an
// allocation over 2 GiB in Cranelift's e-graph pass) and functions with tens
// of thousands of instructions (57 s, and over 37 GB).
func TestCompileSkipsFunctionsTooLargeForCranelift(t *testing.T) {
	rt, err := qngg.New()
	if err != nil {
		t.Fatalf("qngg.New: %v", err)
	}
	defer rt.Close()

	eng := wasmengine.NewEngine()
	defer eng.Close()

	const small = "\nfunction small(a, b) { return a * b + 1; }\n"

	cases := []struct {
		name string
		src  string
		want string // substring of the skip reason of big
	}{
		{
			// 1,028 Wasm locals x 17,520 control constructs.
			name: "locals_x_joins",
			src:  genBigFunc(1000, 1750, false),
			want: "Wasm locals x",
		},
		{
			// 32,818 bytecode instructions, but few locals.
			name: "bytecode_instructions",
			src:  genBigFunc(4, maxBaselineInsts/4+8, false),
			want: "bytecode instructions exceed limit",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := compileAndValidate(t, rt, eng, tc.name+".js", tc.src+small)

			var reason string

			for _, s := range out.Skipped {
				if s.Name == "big" {
					reason = s.Reason
				}
			}

			if !strings.Contains(reason, tc.want) {
				t.Fatalf("big skip reason = %q, want it to contain %q (skipped: %+v)", reason, tc.want, out.Skipped)
			}

			compiled := map[string]bool{}
			for _, f := range out.Funcs {
				compiled[f.Name] = true
			}

			if compiled["big"] || !compiled["small"] {
				t.Fatalf("compiled functions %v, want small and not big", compiled)
			}
		})
	}
}

// TestSSACostBelowLimitCompiles checks that the SSA cost limit leaves
// compiled a function with many variables but few joins, and one with many
// captured variables and many joins, whose JSVarRef pointers are not Wasm
// locals.
func TestSSACostBelowLimitCompiles(t *testing.T) {
	rt, err := qngg.New()
	if err != nil {
		t.Fatalf("qngg.New: %v", err)
	}
	defer rt.Close()

	eng := wasmengine.NewEngine()
	defer eng.Close()

	for _, tc := range []struct {
		name string
		src  string
	}{
		{"locals_few_joins", genBigFunc(1000, 10, false)},
		{"captured_few_joins", genBigFunc(1000, 10, true)},
		{"captured_many_joins", genBigFunc(1000, 1500, true)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := compileAndValidate(t, rt, eng, tc.name+".js", tc.src)

			for _, f := range out.Funcs {
				if f.Name == "big" {
					return
				}
			}

			t.Fatalf("big not compiled; skipped: %+v", out.Skipped)
		})
	}
}
