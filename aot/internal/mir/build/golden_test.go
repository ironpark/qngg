package build

import (
	"flag"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

var update = flag.Bool("update", false, "rewrite the golden files")

// goldenSources are small functions covering the exception model, finally
// clones, iterators, closures and classes. Each golden file holds the MIR
// of the function named in the case ("derived": the derived class
// constructor, whose bytecode has no name).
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
	{"for_of", "f", `function f(a) {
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
		let c = 0;
		function inc() { c += n; return c; }
		return inc;
	}`},
	{"derived_ctor", "derived", `class A { constructor(x) { this.x = x; } }
		class B extends A { constructor(x) { super(x); this.y = x + 1; } }`},
	{"loop", "f", `function f(a) {
		let s = 0;
		for (let i = 0; i < a.length; i++) s += a[i];
		return s;
	}`},
}

func compileSource(t *testing.T, src string) *qjsbc.File {
	t.Helper()

	rt, err := qngg.New()
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	prog, err := rt.Compile(src, qngg.WithNonStrict())
	if err != nil {
		t.Fatal(err)
	}

	file, err := qjsbc.Decode(prog.Bytes(), corpusLimits)
	if err != nil {
		t.Fatal(err)
	}

	return file
}

func TestGoldenPrinter(t *testing.T) {
	t.Parallel()

	for _, tc := range goldenSources {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			file := compileSource(t, tc.src)

			var got string

			for _, fn := range file.Funcs() {
				if tc.fn == "derived" && !fn.IsDerivedCtor ||
					tc.fn != "derived" && (fn.Name == qjsbc.AtomNull || file.AtomString(fn.Name) != tc.fn) {
					continue
				}

				f, rej := Build(fn, Options{File: file})
				if rej != nil {
					t.Fatalf("Build: %v", rej)
				}

				if err := mir.Verify(f); err != nil {
					t.Fatal(err)
				}

				got = mir.Format(f)
			}

			if got == "" {
				t.Fatalf("no function %s", tc.fn)
			}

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
				t.Errorf("MIR of %s differs from %s:\n%s", tc.fn, path, diffLines(string(want), got))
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
			return "line " + strconv.Itoa(i+1) + ":\n  want " + wl + "\n  got  " + gl
		}
	}

	return ""
}
