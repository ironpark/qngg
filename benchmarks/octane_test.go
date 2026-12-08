package benchmarks

import (
	"context"
	_ "embed"
	"testing"

	"github.com/dop251/goja"
	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
)

// Official Octane 2.0 core benchmark scripts from https://github.com/chromium/octane
// (see benchmarks/octane/LICENSE).
var (
	//go:embed octane/base.js
	octaneBaseJS string
	//go:embed octane/richards.js
	octaneRichardsJS string
	//go:embed octane/deltablue.js
	octaneDeltaBlueJS string
	//go:embed octane/crypto.js
	octaneCryptoJS string
	//go:embed octane/raytrace.js
	octaneRayTraceJS string
	//go:embed octane/earley-boyer.js
	octaneEarleyBoyerJS string
	//go:embed octane/regexp.js
	octaneRegExpJS string
	//go:embed octane/splay.js
	octaneSplayJS string
	//go:embed octane/navier-stokes.js
	octaneNavierStokesJS string
)

type octaneSuite struct {
	name string
	src  string
}

var octaneSuites = []octaneSuite{
	{name: "Richards", src: octaneRichardsJS},
	{name: "DeltaBlue", src: octaneDeltaBlueJS},
	{name: "Crypto", src: octaneCryptoJS},
	{name: "RayTrace", src: octaneRayTraceJS},
	{name: "EarleyBoyer", src: octaneEarleyBoyerJS},
	{name: "RegExp", src: octaneRegExpJS},
	{name: "Splay", src: octaneSplayJS},
	{name: "NavierStokes", src: octaneNavierStokesJS},
}

// octaneDriverJS initializes the single registered Octane BenchmarkSuite with
// its deterministic PRNG and Setup hooks, and exposes run() (one iteration of
// every benchmark in the suite) and tearDown() (invariant verification).
const octaneDriverJS = `
const __suite = BenchmarkSuite.suites[BenchmarkSuite.suites.length - 1];
BenchmarkSuite.ResetRNG();
for (let i = 0; i < __suite.benchmarks.length; i++) {
	__suite.benchmarks[i].Setup();
}
function run() {
	for (let i = 0; i < __suite.benchmarks.length; i++) {
		__suite.benchmarks[i].run();
	}
}
function tearDown() {
	for (let i = 0; i < __suite.benchmarks.length; i++) {
		__suite.benchmarks[i].TearDown();
	}
}
`

// BenchmarkOctane runs the Octane 2.0 core 8 suites across QNGG, goja, and
// v8go. Each op executes one full iteration of the suite's benchmark(s) after
// Setup, and TearDown runs in cleanup to verify suite invariants.
func BenchmarkOctane(b *testing.B) {
	ctx := context.Background()

	for _, suite := range octaneSuites {
		src := octaneBaseJS + "\n" + suite.src + "\n" + octaneDriverJS

		b.Run(suite.name, func(b *testing.B) {
			b.Run("qngg", func(b *testing.B) {
				rt, err := qngg.New(qngg.Config{})
				if err != nil {
					b.Fatal(err)
				}
				b.Cleanup(func() { rt.Close() })

				// QNGG's rt.Eval enforces strict mode, whereas Octane 2.0
				// relies on classic non-strict script semantics (implicit
				// globals such as alert and legacy octal escapes in
				// earley-boyer.js). Calling globalThis.eval indirectly runs
				// the unmodified upstream scripts in standard sloppy mode,
				// matching goja.RunString and v8ctx.RunScript.
				evalFn, err := rt.Get("eval")
				if err != nil {
					b.Fatal(err)
				}
				defer evalFn.Free()

				v, err := evalFn.Call(ctx, nil, src)
				if err != nil {
					b.Fatal(err)
				}
				v.Free()

				run, err := rt.Get("run")
				if err != nil {
					b.Fatal(err)
				}
				b.Cleanup(run.Free)

				tearDown, err := rt.Get("tearDown")
				if err != nil {
					b.Fatal(err)
				}
				b.Cleanup(func() {
					v, err := tearDown.Call(ctx, nil)
					if err != nil {
						b.Errorf("tearDown: %v", err)
					} else {
						v.Free()
					}
					tearDown.Free()
				})

				for b.Loop() {
					v, err := run.Call(ctx, nil)
					if err != nil {
						b.Fatal(err)
					}
					v.Free()
				}
			})

			b.Run("qngg-aot", func(b *testing.B) {
				rt, err := qngg.New(qngg.Config{})
				if err != nil {
					b.Fatal(err)
				}
				b.Cleanup(func() { rt.Close() })

				v, binding, err := aot.EvalBaseline(ctx, rt, suite.name+".js", src, aot.BaselineConfig{
					NonStrict: true,
				})
				if err != nil {
					b.Fatal(err)
				}
				v.Free()
				b.Cleanup(func() { _ = binding.Close() })

				run, err := rt.Get("run")
				if err != nil {
					b.Fatal(err)
				}
				b.Cleanup(run.Free)

				tearDown, err := rt.Get("tearDown")
				if err != nil {
					b.Fatal(err)
				}
				b.Cleanup(func() {
					v, err := tearDown.Call(ctx, nil)
					if err != nil {
						b.Errorf("tearDown: %v", err)
					} else {
						v.Free()
					}
					tearDown.Free()
				})

				for b.Loop() {
					v, err := run.Call(ctx, nil)
					if err != nil {
						b.Fatal(err)
					}
					v.Free()
				}
			})

			b.Run("goja", func(b *testing.B) {
				vm := goja.New()
				run := gojaFunc(b, vm, src)
				tearDown, ok := goja.AssertFunction(vm.Get("tearDown"))
				if !ok {
					b.Fatal("tearDown is not a function")
				}
				b.Cleanup(func() {
					if _, err := tearDown(goja.Undefined()); err != nil {
						b.Errorf("tearDown: %v", err)
					}
				})

				for b.Loop() {
					if _, err := run(goja.Undefined()); err != nil {
						b.Fatal(err)
					}
				}
			})

			b.Run("v8go", func(b *testing.B) {
				v8ctx, run := v8Func(b, nil, src)
				tdVal, err := v8ctx.Global().Get("tearDown")
				if err != nil {
					b.Fatal(err)
				}
				tearDown, err := tdVal.AsFunction()
				if err != nil {
					b.Fatal(err)
				}
				b.Cleanup(func() {
					v, err := tearDown.Call(v8ctx.Global())
					if err != nil {
						b.Errorf("tearDown: %v", err)
					} else {
						v.Release()
					}
					tdVal.Release()
				})

				for b.Loop() {
					v, err := run.Call(v8ctx.Global())
					if err != nil {
						b.Fatal(err)
					}
					v.Release()
				}
			})
		})
	}
}
