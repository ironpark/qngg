package benchmarks

import (
	"context"
	"testing"

	"github.com/dop251/goja"
	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	v8 "github.com/tommie/v8go"
)

const (
	simdF64SaxpyJS = `function f64Saxpy(n) {
	const x = new Float64Array(n);
	const y = new Float64Array(n);
	for (let i = 0; i < n; i++) { x[i] = 1.25; y[i] = 0.5; }
	for (let r = 0; r < 64; r++) {
		for (let i = 0; i < n; i++) y[i] = 1.0001 * x[i] + y[i];
	}
	return y[n - 1];
}`

	simdF32AddJS = `function f32Add(n) {
	const a = new Float32Array(n);
	const b = new Float32Array(n);
	const c = new Float32Array(n);
	for (let i = 0; i < n; i++) { a[i] = 1.5; b[i] = 2.25; }
	for (let r = 0; r < 64; r++) {
		for (let i = 0; i < n; i++) c[i] = a[i] + b[i];
	}
	return c[n - 1];
}`

	simdI32AddJS = `function i32Add(n) {
	const a = new Int32Array(n);
	const b = new Int32Array(n);
	const c = new Int32Array(n);
	for (let i = 0; i < n; i++) { a[i] = i; b[i] = i + 1; }
	for (let r = 0; r < 64; r++) {
		for (let i = 0; i < n; i++) c[i] = a[i] + b[i];
	}
	return c[n - 1];
}`

	simdI32SumJS = `function i32Sum(n) {
	const a = new Int32Array(n);
	for (let i = 0; i < n; i++) a[i] = i + 1;
	let total = 0;
	for (let r = 0; r < 64; r++) {
		let s = 0;
		for (let i = 0; i < n; i++) s = (s + a[i]) | 0;
		total = (total + s) | 0;
	}
	return total;
}`
)

var simdWorkloads = []computeWorkload{
	{name: "F64Saxpy16k", src: simdF64SaxpyJS, fnName: "f64Saxpy", args: []float64{16384}},
	{name: "F32Add16k", src: simdF32AddJS, fnName: "f32Add", args: []float64{16384}},
	{name: "I32Add16k", src: simdI32AddJS, fnName: "i32Add", args: []float64{16384}},
	{name: "I32Sum16k", src: simdI32SumJS, fnName: "i32Sum", args: []float64{16384}},
}

func BenchmarkSIMDTypedArray(b *testing.B) {
	ctx := context.Background()

	for _, w := range simdWorkloads {
		b.Run(w.name, func(b *testing.B) {
			anyArgs := make([]any, len(w.args))
			for i, a := range w.args {
				anyArgs[i] = a
			}

			refRT, refFn := qnggFuncNamed(b, qngg.Config{}, nil, w.src, w.fnName)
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

					checkFloat(b, v.ToFloat(), want, false)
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

					checkFloat(b, v.Number(), want, false)
					v.Release()
				}
			})
		})
	}
}
