package aot

import (
	"context"
	"testing"

	"github.com/ironpark/qngg"
)

const bindBenchJS = `
function add(a, b) { return a + b; }
function hyp(a, b) { return Math.sqrt(a * a + b * b); }
function first(a) { return a[0]; }
function sum3(a, b, c) { return add(a, b) + add(b, c); }
`

// bindBenchLoops are the call sites: each runs n calls of a tiny function,
// so that the time per call is the cost of the call itself.
var bindBenchLoops = []struct{ name, expr string }{
	{"Numbers", `add(i, 1)`},
	{"MathDeps", `hyp(i, 1)`},
	{"FuncDeps", `sum3(i, 1, 2)`},
	{"Array", `first(arr)`},
}

// BenchmarkBindCallOverhead measures what one call of a bound function
// costs from JavaScript, per call, against the same call on plain QuickJS:
// the guard wrapper, the host call and (Array) the copy of an 8-element
// Float64Array. Default checks every dependency on every call;
// TrustedBindings skips that.
func BenchmarkBindCallOverhead(b *testing.B) {
	const calls = 10000

	modes := []struct {
		name string
		bind bool
		cfg  BindConfig
	}{
		{"QuickJS", false, BindConfig{}},
		{"Default", true, BindConfig{}},
		{"Trusted", true, BindConfig{TrustedBindings: true}},
		{"Shared", true, BindConfig{TrustedBindings: true, SharedMemory: true}},
	}

	for _, loop := range bindBenchLoops {
		for _, mode := range modes {
			b.Run(loop.name+"/"+mode.name, func(b *testing.B) {
				ctx := context.Background()

				rt, err := qngg.New(qngg.WithMaxStackSize(oracleStackBytes))
				if err != nil {
					b.Fatal(err)
				}
				defer rt.Close()

				// The driver is evaluated on its own: it is the JavaScript
				// caller and must stay on QuickJS.
				driver := `
const arr = new Float64Array(8);
function run(n) { let s = 0; for (let i = 0; i < n; i++) s += ` + loop.expr + `; return s; }
`

				if mode.bind {
					mod, binding, err := Load(ctx, rt, "bench.js", bindBenchJS, Config{}, mode.cfg)
					if err != nil {
						b.Fatal(err)
					}
					defer mod.Close()
					defer binding.Close()

					defer func() {
						if st := binding.Stats(); st.NativeCalls == 0 || st.GuardDeclines != 0 || st.DeoptBailouts != 0 {
							b.Fatalf("calls did not run compiled: %+v", st)
						}
					}()
				} else {
					v, err := rt.Eval(ctx, bindBenchJS, qngg.WithFilename("bench.js"))
					if err != nil {
						b.Fatal(err)
					}

					v.Free()
				}

				v, err := rt.Eval(ctx, driver, qngg.WithFilename("driver.js"))
				if err != nil {
					b.Fatal(err)
				}

				v.Free()

				run, err := rt.Get("run")
				if err != nil {
					b.Fatal(err)
				}
				defer run.Free()

				b.ResetTimer()

				for range b.N {
					v, err := run.Call(ctx, nil, calls)
					if err != nil {
						b.Fatal(err)
					}

					v.Free()
				}

				b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/calls, "ns/call")
			})
		}
	}
}

// BenchmarkBindLargeFloat64Array compares zero-copy SharedMemory dispatch
// against staging-buffer Trusted dispatch and plain QuickJS on a 10,000-element
// Float64Array read/write kernel.
func BenchmarkBindLargeFloat64Array(b *testing.B) {
	const kernelJS = `
function scaleAdd(k, a, b) {
	const n = a.length < b.length ? a.length : b.length;
	let s = 0;
	for (let i = 0; i < n; i++) {
		const v = k * a[i] + b[i];
		b[i] = v;
		s += v;
	}
	return s;
}
`

	modes := []struct {
		name string
		bind bool
		cfg  BindConfig
	}{
		{"QuickJS", false, BindConfig{}},
		{"TrustedCopy", true, BindConfig{TrustedBindings: true}},
		{"SharedZeroCopy", true, BindConfig{TrustedBindings: true, SharedMemory: true}},
	}

	for _, mode := range modes {
		b.Run(mode.name, func(b *testing.B) {
			ctx := context.Background()

			rt, err := qngg.New(qngg.WithMaxStackSize(oracleStackBytes))
			if err != nil {
				b.Fatal(err)
			}
			defer rt.Close()

			if mode.bind {
				mod, binding, err := Load(ctx, rt, "kernel.js", kernelJS, Config{}, mode.cfg)
				if err != nil {
					b.Fatal(err)
				}
				defer mod.Close()
				defer binding.Close()
			} else {
				v, err := rt.Eval(ctx, kernelJS, qngg.WithFilename("kernel.js"))
				if err != nil {
					b.Fatal(err)
				}

				v.Free()
			}

			v, err := rt.Eval(ctx, `
				const a = new Float64Array(10000);
				const out = new Float64Array(10000);
				for (let i = 0; i < a.length; i++) a[i] = 1.0001;
				function run() { return scaleAdd(1.0, a, out); }
			`, qngg.WithFilename("setup.js"),
			)
			if err != nil {
				b.Fatal(err)
			}

			v.Free()

			run, err := rt.Get("run")
			if err != nil {
				b.Fatal(err)
			}
			defer run.Free()

			b.ResetTimer()

			for range b.N {
				v, err := run.Call(ctx, nil)
				if err != nil {
					b.Fatal(err)
				}

				v.Free()
			}
		})
	}
}
