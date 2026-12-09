// Package benchmarks compares QNGG with other JavaScript engines for Go on
// the same workloads. It is a module of its own so that QNGG does not
// depend on them: v8go in particular needs cgo and clang 21 or later.
//
//	go test -bench . -count 8 | tee new.txt && benchstat new.txt
//
// On macOS, v8go's own libc++ headers clash with the SDK's unless the
// compiler is told not to add the latter:
//
//	CGO_CXXFLAGS=-nostdinc++ go test -bench . -count 8
package benchmarks

import (
	"context"
	"encoding/json"
	"math"
	"testing"

	"github.com/dop251/goja"
	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	v8 "github.com/tommie/v8go"
)

// Workloads, written once for every engine.
const (
	// computeJS defines run, a CPU-bound function: 100,000 calls of a
	// recursive factorial.
	computeJS = `function f(n) { return n <= 1 ? 1 : n * f(n - 1) }
function run() { let s = 0; for (let i = 0; i < 100000; i++) s += f(10); return s }`

	sieveJS = `function sieve(n) {
	const a = new Uint8Array(n + 1);
	let count = 0;
	for (let i = 2; i <= n; i++) {
		if (a[i] === 0) {
			count++;
			for (let j = i * i; j <= n; j += i) a[j] = 1;
		}
	}
	return count;
}`

	fibJS = `function fib(n) {
	if (n <= 1) return n;
	return fib(n - 1) + fib(n - 2);
}`

	floatMathJS = `function floatLoop(n) {
	let s = 0;
	for (let i = 1; i <= n; i++) {
		s += Math.sqrt(i) + Math.floor(Math.abs(i * 0.75 - 100)) + (i % 7);
	}
	return Math.trunc(s);
}`

	trigJS = `function trig(n) {
	let s = 0;
	for (let i = 1; i <= n; i++) {
		s += Math.sin(i * 0.001) * Math.cos(i * 0.002) + Math.pow(i * 0.001, 1.5) + Math.log(i);
	}
	return s;
}`

	// goCallJS defines run, which calls the Go function add 10,000 times.
	goCallJS = `function run() { let s = 0; for (let i = 0; i < 10000; i++) s = add(s, 1); return s }`

	// convertJS defines run, which takes an order object from Go and
	// returns a new object derived from it to Go.
	convertJS = `function run(o) {
	return { id: o.id, customer: o.customer.toUpperCase(), total: o.items.reduce((s, i) => s + i.price * i.qty, 0),
		skus: o.items.map(i => i.sku), paid: !o.pending }
}`
)

type item struct {
	SKU   string  `json:"sku"`
	Price float64 `json:"price"`
	Qty   int     `json:"qty"`
}

type order struct {
	ID       int    `json:"id"`
	Customer string `json:"customer"`
	Pending  bool   `json:"pending"`
	Items    []item `json:"items"`
}

var sampleOrder = order{
	ID: 42, Customer: "alice", Pending: true,
	Items: []item{{"A-1", 9.5, 2}, {"B-2", 20, 1}, {"C-3", 1.25, 8}, {"D-4", 3, 3}},
}

const goCallResult = 10000

func check(b *testing.B, got, want int64) {
	b.Helper()

	if got != want {
		b.Fatalf("got %d, want %d", got, want)
	}
}

// checkOrder checks the converted result of convertJS, whose total is a
// whole number that engines may convert to an integer or a float64.
func checkOrder(b *testing.B, out map[string]any) {
	b.Helper()

	switch total := out["total"].(type) {
	case int64:
		if total == 58 {
			return
		}
	case float64:
		if total == 58 {
			return
		}
	}

	b.Fatalf("got total %v (%T), want 58", out["total"], out["total"])
}

// New runtime: create a runtime, run a trivial script and close it, the
// cost of a fresh sandbox per request.

func BenchmarkNewRuntime(b *testing.B) {
	ctx := context.Background()

	b.Run("qngg", func(b *testing.B) {
		// The first runtime of a process compiles the QuickJS module, which
		// BenchmarkQNGGFirstRuntime measures; later ones reuse it.
		warm, err := qngg.New()
		if err != nil {
			b.Fatal(err)
		}

		warm.Close()

		for b.Loop() {
			rt, err := qngg.New()
			if err != nil {
				b.Fatal(err)
			}

			v, err := rt.Eval(ctx, `1 + 1`, qngg.WithFilename("new.js"))
			if err != nil {
				b.Fatal(err)
			}

			v.Free()
			rt.Close()
		}
	})

	b.Run("goja", func(b *testing.B) {
		for b.Loop() {
			vm := goja.New()
			if _, err := vm.RunString(`1 + 1`); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("v8go", func(b *testing.B) {
		for b.Loop() {
			iso := v8.NewIsolate()
			v8ctx := v8.NewContext(iso)

			v, err := v8ctx.RunScript(`1 + 1`, "new.js")
			if err != nil {
				b.Fatal(err)
			}

			v.Release()
			v8ctx.Close()
			iso.Dispose()
		}
	})
}

// BenchmarkQNGGFirstRuntime measures the first runtime of a process, which
// compiles the QuickJS module to native code, or loads the compilation an
// earlier process stored in Config.CacheDir.
func BenchmarkQNGGFirstRuntime(b *testing.B) {
	first := func(b *testing.B, opts ...qngg.Option) {
		all := append([]qngg.Option{qngg.WithDisableBuildCache()}, opts...) // as in a new process

		for b.Loop() {
			rt, err := qngg.New(all...)
			if err != nil {
				b.Fatal(err)
			}

			rt.Close()
		}
	}

	b.Run("compile", func(b *testing.B) { first(b) })

	b.Run("cachedir", func(b *testing.B) {
		dir := b.TempDir()

		rt, err := qngg.New(qngg.WithCacheDir(dir), qngg.WithDisableBuildCache())
		if err != nil {
			b.Fatal(err)
		}

		rt.Close()
		first(b, qngg.WithCacheDir(dir))
	})
}

// Compute: CPU-bound JavaScript, with the runtime already set up.

type computeWorkload struct {
	name   string
	src    string
	fnName string
	args   []float64
	approx bool // true when engines' libm transcendentals may differ in the last ULPs
}

var computeWorkloads = []computeWorkload{
	{name: "Factorial", src: computeJS, fnName: "run"},
	{name: "Sieve100k", src: sieveJS, fnName: "sieve", args: []float64{100000}},
	{name: "Fib30", src: fibJS, fnName: "fib", args: []float64{30}},
	{name: "FloatMath100k", src: floatMathJS, fnName: "floatLoop", args: []float64{100000}},
	{name: "Trig100k", src: trigJS, fnName: "trig", args: []float64{100000}, approx: true},
}

func checkFloat(b *testing.B, got, want float64, approx bool) {
	b.Helper()

	if approx {
		if math.IsNaN(got) || math.Abs(got-want) > 1e-6 {
			b.Fatalf("got %v, want %v", got, want)
		}

		return
	}

	if got != want {
		b.Fatalf("got %v, want %v", got, want)
	}
}

func BenchmarkCompute(b *testing.B) {
	ctx := context.Background()

	for _, w := range computeWorkloads {
		b.Run(w.name, func(b *testing.B) {
			anyArgs := make([]any, len(w.args))
			for i, a := range w.args {
				anyArgs[i] = a
			}

			// Compute the QuickJS reference result once; AOT must match it bit-for-bit.
			refRT, refFn := qnggFuncNamed(b, nil, nil, w.src, w.fnName)
			want, err := refFn.CallAs[float64](ctx, nil, anyArgs...)
			if err != nil {
				b.Fatal(err)
			}

			b.Run("qngg", func(b *testing.B) {
				for b.Loop() {
					got, err := refFn.CallAs[float64](ctx, nil, anyArgs...)
					if err != nil {
						b.Fatal(err)
					}

					checkFloat(b, got, want, false)
				}
			})

			b.Run("qngg-nointerrupt", func(b *testing.B) {
				_, fn := qnggFuncNamed(b, []qngg.Option{qngg.WithInterruption(qngg.InterruptDisabled)}, nil, w.src, w.fnName)

				for b.Loop() {
					got, err := fn.CallAs[float64](ctx, nil, anyArgs...)
					if err != nil {
						b.Fatal(err)
					}

					checkFloat(b, got, want, false)
				}
			})

			for _, noInt := range []bool{false, true} {
				label := "qngg-aot"
				if noInt {
					label = "qngg-aot-nointerrupt"
				}

				b.Run(label, func(b *testing.B) {
					mod, err := aot.Compile(refRT, w.name+".js", w.src, aot.Config{DisableInterruption: noInt})
					if err != nil {
						b.Fatal(err)
					}
					b.Cleanup(func() { _ = mod.Close() })

					in, err := mod.Instantiate()
					if err != nil {
						b.Fatal(err)
					}
					b.Cleanup(func() { _ = in.Close() })

					fn, err := in.Func(w.fnName)
					if err != nil {
						b.Fatal(err)
					}

					for b.Loop() {
						got, err := fn.CallFloat64(ctx, w.args...)
						if err != nil {
							b.Fatal(err)
						}

						checkFloat(b, got, want, false)
					}
				})
			}

			b.Run("goja", func(b *testing.B) {
				vm := goja.New()
				fn := gojaFuncNamed(b, vm, w.src, w.fnName)

				gojaArgs := make([]goja.Value, len(w.args))
				for i, a := range w.args {
					gojaArgs[i] = vm.ToValue(a)
				}

				for b.Loop() {
					v, err := fn(goja.Undefined(), gojaArgs...)
					if err != nil {
						b.Fatal(err)
					}

					checkFloat(b, v.ToFloat(), want, w.approx)
				}
			})

			b.Run("v8go", func(b *testing.B) {
				v8ctx, fn := v8FuncNamed(b, nil, w.src, w.fnName)
				iso := v8ctx.Isolate()

				v8Args := make([]v8.Valuer, len(w.args))
				for i, a := range w.args {
					v, err := v8.NewValue(iso, a)
					if err != nil {
						b.Fatal(err)
					}
					b.Cleanup(v.Release)
					v8Args[i] = v
				}

				for b.Loop() {
					v, err := fn.Call(v8ctx.Global(), v8Args...)
					if err != nil {
						b.Fatal(err)
					}

					checkFloat(b, v.Number(), want, w.approx)
					v.Release()
				}
			})
		})
	}
}

// Go calls: JavaScript calling a Go function in a loop, the cost of
// crossing from JavaScript into Go and converting arguments and results.

func BenchmarkGoCall(b *testing.B) {
	ctx := context.Background()

	b.Run("qngg", func(b *testing.B) {
		_, run := qnggFunc(b, nil, func(rt *qngg.Runtime) error {
			return rt.Set("add", func(a, b int) int { return a + b })
		}, goCallJS)

		for b.Loop() {
			v, err := run.Call(ctx, nil)
			if err != nil {
				b.Fatal(err)
			}

			check(b, v.Int64(), goCallResult)
			v.Free()
		}
	})

	// A Function reads its arguments directly, like the v8go callback,
	// instead of converting them by reflection.
	b.Run("qngg-function", func(b *testing.B) {
		_, run := qnggFunc(b, nil, func(rt *qngg.Runtime) error {
			return rt.SetFunc("add", func(call *qngg.FunctionCall) (*qngg.Value, error) {
				return call.Runtime().NewInt32(call.Arg(0).Int32() + call.Arg(1).Int32()), nil
			})
		}, goCallJS)

		for b.Loop() {
			v, err := run.Call(ctx, nil)
			if err != nil {
				b.Fatal(err)
			}

			check(b, v.Int64(), goCallResult)
			v.Free()
		}
	})

	b.Run("goja", func(b *testing.B) {
		vm := goja.New()
		if err := vm.Set("add", func(a, b int) int { return a + b }); err != nil {
			b.Fatal(err)
		}

		run := gojaFunc(b, vm, goCallJS)

		for b.Loop() {
			v, err := run(goja.Undefined())
			if err != nil {
				b.Fatal(err)
			}

			check(b, v.ToInteger(), goCallResult)
		}
	})

	b.Run("v8go", func(b *testing.B) {
		v8ctx, run := v8Func(b, func(iso *v8.Isolate, global *v8.ObjectTemplate) error {
			add := v8.NewFunctionTemplate(iso, func(info *v8.FunctionCallbackInfo) *v8.Value {
				args := info.Args()
				v, _ := v8.NewValue(iso, int32(args[0].Int32()+args[1].Int32()))

				return v
			})

			return global.Set("add", add)
		}, goCallJS)

		for b.Loop() {
			v, err := run.Call(v8ctx.Global())
			if err != nil {
				b.Fatal(err)
			}

			check(b, v.Integer(), goCallResult)
			v.Release()
		}
	})
}

// Convert: pass a Go struct to JavaScript and get the object it returns
// back as a Go map, each engine its idiomatic way. v8go has no conversion
// of Go values, so they go through JSON, as v8go users do.

func BenchmarkConvert(b *testing.B) {
	ctx := context.Background()

	b.Run("qngg", func(b *testing.B) {
		_, run := qnggFunc(b, nil, nil, convertJS)

		for b.Loop() {
			v, err := run.Call(ctx, nil, sampleOrder)
			if err != nil {
				b.Fatal(err)
			}

			out, err := v.As[map[string]any]()
			if err != nil {
				b.Fatal(err)
			}

			v.Free()
			checkOrder(b, out)
		}
	})

	b.Run("goja", func(b *testing.B) {
		vm := goja.New()
		vm.SetFieldNameMapper(goja.TagFieldNameMapper("json", true))
		run := gojaFunc(b, vm, convertJS)

		for b.Loop() {
			v, err := run(goja.Undefined(), vm.ToValue(sampleOrder))
			if err != nil {
				b.Fatal(err)
			}

			out, _ := v.Export().(map[string]any)
			checkOrder(b, out)
		}
	})

	b.Run("v8go", func(b *testing.B) {
		v8ctx, run := v8Func(b, nil, convertJS)

		for b.Loop() {
			in, err := json.Marshal(sampleOrder)
			if err != nil {
				b.Fatal(err)
			}

			arg, err := v8.JSONParse(v8ctx, string(in))
			if err != nil {
				b.Fatal(err)
			}

			v, err := run.Call(v8ctx.Global(), arg)
			if err != nil {
				b.Fatal(err)
			}

			s, err := v8.JSONStringify(v8ctx, v)
			if err != nil {
				b.Fatal(err)
			}

			var out map[string]any
			if err := json.Unmarshal([]byte(s), &out); err != nil {
				b.Fatal(err)
			}

			arg.Release()
			v.Release()
			checkOrder(b, out)
		}
	})
}

// qnggFunc returns the function run that src defines in a new runtime,
// after calling setup on it.
func qnggFunc(b *testing.B, opts []qngg.Option, setup func(*qngg.Runtime) error, src string) (*qngg.Runtime, *qngg.Value) {
	b.Helper()

	return qnggFuncNamed(b, opts, setup, src, "run")
}

func qnggFuncNamed(
	b *testing.B, opts []qngg.Option, setup func(*qngg.Runtime) error, src, fnName string,
) (*qngg.Runtime, *qngg.Value) {
	b.Helper()

	rt, err := qngg.New(opts...)
	if err != nil {
		b.Fatal(err)
	}

	b.Cleanup(func() { rt.Close() })

	if setup != nil {
		if err := setup(rt); err != nil {
			b.Fatal(err)
		}
	}

	run, err := rt.Eval(context.Background(), src+"\n"+fnName, qngg.WithFilename("bench.js"))
	if err != nil {
		b.Fatal(err)
	}

	b.Cleanup(run.Free)

	return rt, run
}

// gojaFunc returns the function run that src defines in vm.
func gojaFunc(b *testing.B, vm *goja.Runtime, src string) goja.Callable {
	b.Helper()

	return gojaFuncNamed(b, vm, src, "run")
}

func gojaFuncNamed(b *testing.B, vm *goja.Runtime, src, fnName string) goja.Callable {
	b.Helper()

	v, err := vm.RunString(src + "\n" + fnName)
	if err != nil {
		b.Fatal(err)
	}

	run, ok := goja.AssertFunction(v)
	if !ok {
		b.Fatalf("%s is not a function", fnName)
	}

	return run
}

// v8Func returns a new context, set up with setup, and the function run
// that src defines in it.
func v8Func(
	b *testing.B, setup func(*v8.Isolate, *v8.ObjectTemplate) error, src string,
) (*v8.Context, *v8.Function) {
	b.Helper()

	return v8FuncNamed(b, setup, src, "run")
}

func v8FuncNamed(
	b *testing.B, setup func(*v8.Isolate, *v8.ObjectTemplate) error, src, fnName string,
) (*v8.Context, *v8.Function) {
	b.Helper()

	iso := v8.NewIsolate()
	global := v8.NewObjectTemplate(iso)

	if setup != nil {
		if err := setup(iso, global); err != nil {
			b.Fatal(err)
		}
	}

	v8ctx := v8.NewContext(iso, global)
	b.Cleanup(func() {
		v8ctx.Close()
		iso.Dispose()
	})

	v, err := v8ctx.RunScript(src+"\n"+fnName, "bench.js")
	if err != nil {
		b.Fatal(err)
	}

	run, err := v.AsFunction()
	if err != nil {
		b.Fatal(err)
	}

	return v8ctx, run
}
