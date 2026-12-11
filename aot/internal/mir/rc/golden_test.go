package rc

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/mir/build"
	"github.com/ironpark/qngg/aot/internal/mir/mirtest"
)

var update = flag.Bool("update", false, "rewrite the golden files")

// goldenSources are small functions covering exceptions (try, catch,
// finally clones, for-of frames), loops with phis, closures (heap
// borrows) and a derived constructor. Each golden file holds the MIR after
// Insert and its exit annotations.
var goldenSources = []struct {
	name, fn, src string
}{
	{"try_catch_finally", "f", `function f(o) {
		let r = 0;
		try { r = o.x; } catch (e) { r = e; } finally { o.done = r; }
		return r;
	}`},
	{"finally_return", "f", `function f(o) {
		try { return o.x; } finally { o.y = 1; }
	}`},
	{"for_of_break", "f", `function f(a) {
		let s = 0;
		for (const x of a) { if (x < 0) break; s += x; }
		return s;
	}`},
	{"for_of_in_try", "f", `function f(a) {
		try { for (const x of a) g(x); } catch (e) { return e; }
	}`},
	{"closure", "f", `function f(n) {
		let c = 0;
		const inc = () => { c += n; return c; };
		inc();
		return c;
	}`},
	{"closure_inner", "inc", `function f(n) {
		let c = "";
		function inc(x) { c += x; g(c, x); return c; }
		return inc;
	}`},
	{"loop_phis", "f", `function f(a, b) {
		let s = "", t = a;
		for (let i = 0; i < a.length; i++) { s += a[i]; if (s.length > b) t = s; }
		return t + s;
	}`},
	{"derived_ctor", "derived", `class A { constructor(x) { this.x = x; } }
		class B extends A { constructor(x) { super(x); this.y = x + 1; } }`},
	{"tail_call", "f", `function f(o, x) { const y = o.m; return g(y, x, y); }`},
}

// formatResult prints f and the exit annotations of r.
func formatResult(f *mir.Func, r *Result) string {
	var b strings.Builder

	b.WriteString(mir.Format(f))

	list := func(vs []*mir.Value) string {
		s := make([]string, len(vs))
		for i, v := range vs {
			s[i] = v.String()
		}

		return "[" + strings.Join(s, " ") + "]"
	}

	for _, blk := range f.Blocks {
		for _, v := range blk.Insts {
			if s := r.UnwindSet(v); s != nil || MayThrow(v) {
				fmt.Fprintf(&b, "unwind %v %v: %s\n", v, v.Op, list(s))
			}
		}

		if s := r.TermUnwindSet(blk); s != nil {
			fmt.Fprintf(&b, "unwind %v %v: %s\n", blk, blk.Term.Kind, list(s))
		}
	}

	return b.String()
}

func TestGolden(t *testing.T) {
	t.Parallel()

	for _, tc := range goldenSources {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			file := mirtest.CompileSource(t, tc.src)

			fn := mirtest.FindFunc(file, tc.fn)
			if fn == nil {
				t.Fatalf("no function %s", tc.fn)
			}

			f, rej := build.Build(fn, build.Options{File: file})
			if rej != nil {
				t.Fatalf("Build: %v", rej)
			}

			r, err := Insert(f)
			if err != nil {
				t.Fatal(err)
			}

			if err := VerifyOwnership(f, r); err != nil {
				t.Fatal(err)
			}

			if err := mir.Verify(f); err != nil {
				t.Fatal(err)
			}

			got := formatResult(f, r)
			path := filepath.Join("testdata", tc.name+".golden")

			if *update {
				if err := os.MkdirAll("testdata", 0o755); err != nil {
					t.Fatal(err)
				}

				if err := os.WriteFile(path, []byte(got), 0o600); err != nil {
					t.Fatal(err)
				}

				return
			}

			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("%v (run with -update)", err)
			}

			if got != string(want) {
				t.Errorf("%s differs from %s:\n%s", tc.name, path, diffLines(string(want), got))
			}
		})
	}
}

// diffLines shows the first differing line.
func diffLines(want, got string) string {
	w, g := strings.Split(want, "\n"), strings.Split(got, "\n")

	for i := range max(len(w), len(g)) {
		var wl, gl string
		if i < len(w) {
			wl = w[i]
		}

		if i < len(g) {
			gl = g[i]
		}

		if wl != gl {
			return "line " + itoa(i+1) + ":\n  want " + wl + "\n  got  " + gl
		}
	}

	return ""
}
