package benchmarks

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/dop251/goja"
	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	"github.com/ironpark/qngg/benchmarks/webtooling"
	v8 "github.com/tommie/v8go"
)

// webToolingSkip lists workload/engine combinations that cannot run, with the
// reason. Keys are "<workload>/<engine>". goja and the QuickJS interpreter run
// all 18 workloads.
//
// TODO(aot): remove these once the baseline compiler bugs are fixed.
var webToolingSkip = map[string]string{
	// Baseline AOT emits invalid Wasm ("type mismatch: expected f64, found
	// i32"); in jshint the culprit is lodash's composeArgsRight.
	"babel/qngg-aot":      "aot: invalid Wasm (type mismatch: expected f64, found i32)",
	"jshint/qngg-aot":     "aot: invalid Wasm (type mismatch: expected f64, found i32)",
	"prepack/qngg-aot":    "aot: invalid Wasm (type mismatch: expected f64, found i32)",
	"terser/qngg-aot":     "aot: invalid Wasm (type mismatch: expected f64, found i32)",
	"typescript/qngg-aot": "aot: invalid Wasm (type mismatch: expected f64, found i32)",
	"uglify-js/qngg-aot":  "aot: invalid Wasm (type mismatch: expected f64, found i32)",
	// Wrong result: recast's Lines.guessTabWidth (a sparse-array argmax
	// loop) returns 0 instead of the tab width, so the output is
	// over-indented.
	"lebab/qngg-aot": "aot: miscompiles recast's guessTabWidth (wrong output)",
	// prettier also hits the invalid Wasm above (5 functions). Its huge
	// module factories, whose compilation used to abort the process
	// (SIGTRAP), now stay on the interpreter; with the invalid functions
	// left out as well it passes.
	"prettier/qngg-aot": "aot: invalid Wasm (type mismatch: expected f64, found i32)",
}

// webToolingEngines runs one Web Tooling Benchmark workload script (bundle +
// driver, see package webtooling) on each engine. Each returns run and
// tearDown callers; setup cost (evaluating the multi-megabyte bundle, and AOT
// compilation for qngg-aot) is excluded from timing by the caller.
var webToolingEngines = []struct {
	name string
	load func(tb testing.TB, name, src string) (run, tearDown func() error)
}{
	{"qngg", func(tb testing.TB, _, src string) (func() error, func() error) {
		// Like BenchmarkOctane, load through indirect globalThis.eval so the
		// classic (sloppy-mode) webpack bundle runs unmodified, matching
		// goja.RunString and v8ctx.RunScript (rt.Eval enforces strict mode).
		rt := newQNGGRuntime(tb)
		evalFn, err := rt.Get("eval")
		if err != nil {
			tb.Fatal(err)
		}
		defer evalFn.Free()
		v, err := evalFn.Call(context.Background(), nil, src)
		if err != nil {
			tb.Fatal(err)
		}
		v.Free()
		return qnggGlobalFuncs(tb, rt)
	}},
	{"qngg-aot", func(tb testing.TB, name, src string) (func() error, func() error) {
		rt := newQNGGRuntime(tb)
		v, binding, err := func() (v *qngg.Value, binding *aot.BaselineBinding, err error) {
			// Report compiler panics as a failure of this sub-benchmark
			// instead of crashing the whole benchmark binary.
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf("aot.EvalBaseline panicked: %v", r)
				}
			}()
			return aot.EvalBaseline(context.Background(), rt, src, aot.BaselineConfig{
				Filename:  name + ".js",
				NonStrict: true,
				Limits:    webToolingAOTLimits,
			})
		}()
		if err != nil {
			tb.Fatal(err)
		}
		v.Free()
		tb.Cleanup(func() { _ = binding.Close() })
		return qnggGlobalFuncs(tb, rt)
	}},
	{"goja", func(tb testing.TB, _, src string) (func() error, func() error) {
		vm := goja.New()
		if _, err := vm.RunString(src); err != nil {
			tb.Fatal(err)
		}
		fn := func(name string) func() error {
			f, ok := goja.AssertFunction(vm.Get(name))
			if !ok {
				tb.Fatalf("%s is not a function", name)
			}
			return func() error { _, err := f(goja.Undefined()); return err }
		}
		return fn("run"), fn("tearDown")
	}},
	{"v8go", func(tb testing.TB, _, src string) (func() error, func() error) {
		iso := v8.NewIsolate()
		v8ctx := v8.NewContext(iso)
		tb.Cleanup(func() {
			v8ctx.Close()
			iso.Dispose()
		})
		v, err := v8ctx.RunScript(src, "webtooling.js")
		if err != nil {
			tb.Fatal(err)
		}
		v.Release()
		fn := func(name string) func() error {
			fv, err := v8ctx.Global().Get(name)
			if err != nil {
				tb.Fatal(err)
			}
			f, err := fv.AsFunction()
			if err != nil {
				tb.Fatal(err)
			}
			return func() error {
				v, err := f.Call(v8ctx.Global())
				if err == nil {
					v.Release()
				}
				return err
			}
		}
		return fn("run"), fn("tearDown")
	}},
}

// webToolingStackSize is the QuickJS stack limit for the Web Tooling
// workloads: esprima's recursive-descent parser overflows the 96 KiB default
// (RangeError: Maximum call stack size exceeded on jquery/mootools) and needs
// more than 96 KiB; V8 and goja have far larger default stacks.
const webToolingStackSize = 256 << 10

// webToolingAOTLimits raises the aot decoding limits, which are sized for
// untrusted bytecode, for the trusted multi-megabyte bundles: babel, prepack,
// prettier and typescript compile to more than the default 16 MiB of
// QuickJS bytecode.
var webToolingAOTLimits = aot.CompileLimits{
	MaxBytecodeBytes: 256 << 20,
	MaxAtoms:         8_000_000,
	MaxObjects:       1_000_000,
	MaxInstructions:  32_000_000,
}

func newQNGGRuntime(tb testing.TB) *qngg.Runtime {
	rt, err := qngg.New(qngg.WithMaxStackSize(webToolingStackSize))
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { rt.Close() })
	return rt
}

func qnggGlobalFuncs(tb testing.TB, rt *qngg.Runtime) (run, tearDown func() error) {
	fn := func(name string) func() error {
		f, err := rt.Get(name)
		if err != nil {
			tb.Fatal(err)
		}
		tb.Cleanup(f.Free)
		return func() error {
			v, err := f.Call(context.Background(), nil)
			if err == nil {
				v.Free()
			}
			return err
		}
	}
	return fn("run"), fn("tearDown")
}

func webToolingScript(tb testing.TB, name string) string {
	src, err := webtooling.Script(name)
	if errors.Is(err, webtooling.ErrBundleMissing) {
		tb.Skipf("%v (see benchmarks/README.md)", err)
	}
	if err != nil {
		tb.Fatal(err)
	}
	return src
}

// BenchmarkWebTooling runs the V8 Web Tooling Benchmark workloads (acorn,
// babel, prettier, typescript, ...) across QNGG, QNGG AOT, goja, and v8go.
// Each op is one run of the workload (one call of the upstream benchmark's
// fn), after one untimed warm-up run (like Benchmark.js, which also warms up
// before sampling): the first run fills inline caches and, for qngg-aot,
// triggers speculative recompilation, which made it several times slower than
// later runs. tearDown in cleanup verifies the first and last results against the
// Node.js reference summary. The bundles are built by
// scripts/fetch-web-tooling.sh; without them every sub-benchmark is skipped.
func BenchmarkWebTooling(b *testing.B) {
	for _, name := range webtooling.Workloads {
		b.Run(name, func(b *testing.B) {
			src := webToolingScript(b, name)
			for _, eng := range webToolingEngines {
				b.Run(eng.name, func(b *testing.B) {
					if why, ok := webToolingSkip[name+"/"+eng.name]; ok {
						b.Skip(why)
					}
					run, tearDown := eng.load(b, name, src)
					b.Cleanup(func() {
						if err := tearDown(); err != nil {
							b.Errorf("tearDown: %v", err)
						}
					})
					if err := run(); err != nil { // warm-up
						b.Fatal(err)
					}
					for b.Loop() {
						if err := run(); err != nil {
							b.Fatal(err)
						}
					}
				})
			}
		})
	}
}

// TestWebTooling runs every Web Tooling Benchmark workload twice on each
// engine and verifies the result. It is skipped in -short mode and when the
// bundles have not been built.
func TestWebTooling(t *testing.T) {
	if testing.Short() {
		t.Skip("slow: loads ~80 MB of bundles on four engines")
	}
	for _, name := range webtooling.Workloads {
		t.Run(name, func(t *testing.T) {
			src := webToolingScript(t, name)
			for _, eng := range webToolingEngines {
				t.Run(eng.name, func(t *testing.T) {
					if why, ok := webToolingSkip[name+"/"+eng.name]; ok {
						t.Skip(why)
					}
					run, tearDown := eng.load(t, name, src)
					for range 2 {
						if err := run(); err != nil {
							t.Fatal(err)
						}
					}
					if err := tearDown(); err != nil {
						t.Fatal(err)
					}
				})
			}
		})
	}
}
