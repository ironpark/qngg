package aot

import (
	"context"
	"math"
	"testing"

	"github.com/ironpark/qngg"
)

const (
	benchFactorialJS = `
function f(n) { return n <= 1 ? 1 : n * f(n - 1); }
function run() { let s = 0; for (let i = 0; i < 100000; i++) s += f(10); return s; }
`
	benchSieveJS = `
function sieve(n) {
	const a = new Uint8Array(n + 1);
	let count = 0;
	for (let i = 2; i <= n; i++) {
		if (a[i] === 0) {
			count++;
			for (let j = i * i; j <= n; j += i) a[j] = 1;
		}
	}
	return count;
}
`
	benchFibJS = `
function fib(n) {
	if (n <= 1) return n;
	return fib(n - 1) + fib(n - 2);
}
`
	benchFloatMathJS = `
function floatLoop(n) {
	let s = 0;
	for (let i = 1; i <= n; i++) {
		s += Math.sqrt(i) + Math.floor(Math.abs(i * 0.75 - 100)) + (i % 7);
	}
	return Math.trunc(s);
}
`
	benchTrigJS = `
function trig(n) {
	let s = 0;
	for (let i = 1; i <= n; i++) {
		s += Math.sin(i * 0.001) * Math.cos(i * 0.002) + Math.pow(i * 0.001, 1.5) + Math.log(i);
	}
	return s;
}
`
	benchDotJS = `
function dot(a, b) {
	let s = 0;
	for (let i = 0; i < a.length; i++) s += a[i] * b[i];
	return s;
}
function scaleInPlace(a, factor) {
	let sum = 0;
	for (let i = 0; i < a.length; i++) {
		a[i] = a[i] * factor;
		sum += a[i];
	}
	return sum;
}
`
)

// BenchmarkAOTVsInterpreter runs each workload on the QuickJS interpreter
// and as compiled code, with and without interruption checks.
func BenchmarkAOTVsInterpreter(b *testing.B) {
	ctx := context.Background()

	benchWorkload := func(b *testing.B, name, src, fnName string, args ...float64) {
		b.Helper()

		b.Run(name, func(b *testing.B) {
			rt, err := qngg.New()
			if err != nil {
				b.Fatal(err)
			}
			defer rt.Close()

			fnVal, err := rt.Eval(ctx, src+"\n"+fnName, qngg.WithFilename(name+".js"))
			if err != nil {
				b.Fatal(err)
			}
			defer fnVal.Free()

			anyArgs := make([]any, len(args))
			for i, a := range args {
				anyArgs[i] = a
			}

			want, err := fnVal.CallAs[float64](ctx, nil, anyArgs...)
			if err != nil {
				b.Fatal(err)
			}

			b.Run("qngg", func(b *testing.B) {
				for b.Loop() {
					got, err := fnVal.CallAs[float64](ctx, nil, anyArgs...)
					if err != nil || got != want {
						b.Fatalf("got %v want %v err %v", got, want, err)
					}
				}
			})

			for _, noInt := range []bool{false, true} {
				label := "aot"
				if noInt {
					label = "aot-nointerrupt"
				}

				mod, err := Compile(rt, name+".js", src, Config{DisableInterruption: noInt})
				if err != nil {
					b.Fatal(err)
				}

				in, err := mod.Instantiate()
				if err != nil {
					b.Fatal(err)
				}

				fn, err := in.Func(fnName)
				if err != nil {
					b.Fatal(err)
				}

				b.Run(label, func(b *testing.B) {
					b.ReportAllocs()

					for b.Loop() {
						got, err := fn.CallFloat64(ctx, args...)
						if err != nil || got != want {
							b.Fatalf("got %v want %v err %v", got, want, err)
						}
					}
				})

				_ = in.Close()
				_ = mod.Close()
			}
		})
	}

	benchWorkload(b, "Factorial", benchFactorialJS, "run")
	benchWorkload(b, "Sieve100k", benchSieveJS, "sieve", 100000)
	benchWorkload(b, "Fib30", benchFibJS, "fib", 30)
	benchWorkload(b, "FloatMath100k", benchFloatMathJS, "floatLoop", 100000)
	benchWorkload(b, "Trig100k", benchTrigJS, "trig", 100000)

	b.Run("DotProduct100k", func(b *testing.B) {
		const n = 100000

		sa := make([]float64, n)
		sb := make([]float64, n)

		for i := range n {
			sa[i] = float64(i) * 0.5
			sb[i] = float64(i%100) + 1.0
		}

		mod := compileSource(b, benchDotJS, Config{DisableInterruption: true})
		in := instantiate(b, mod)

		dot := mustFunc(b, in, "dot")
		scale := mustFunc(b, in, "scaleInPlace")

		// Two read-only slices: one bulk copy in per slice, none out.
		b.Run("aot-Call", func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(2 * n * 8)

			for b.Loop() {
				if _, err := dot.Call(ctx, Float64s(sa), Float64s(sb)); err != nil {
					b.Fatal(err)
				}
			}
		})

		// The same slice twice is staged once.
		b.Run("aot-Call-aliased", func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(n * 8)

			for b.Loop() {
				if _, err := dot.Call(ctx, Float64s(sa), Float64s(sa)); err != nil {
					b.Fatal(err)
				}
			}
		})

		// A mutated slice: one bulk copy in and one out.
		b.Run("aot-Call-writeback", func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(2 * n * 8)

			for b.Loop() {
				if _, err := scale.Call(ctx, Float64s(sb), Num(1)); err != nil {
					b.Fatal(err)
				}
			}
		})
	})
}

// BenchmarkFastMath compares exact 0-ULP libm.wasm against opt-in pure-Wasm
// FastMath on Trig100k.
func BenchmarkFastMath(b *testing.B) {
	ctx := context.Background()

	rt, err := qngg.New()
	if err != nil {
		b.Fatal(err)
	}
	defer rt.Close()

	fnVal, err := rt.Eval(ctx, benchTrigJS+"\ntrig", qngg.WithFilename("trig.js"))
	if err != nil {
		b.Fatal(err)
	}
	defer fnVal.Free()

	want, err := fnVal.CallAs[float64](ctx, nil, float64(100000))
	if err != nil {
		b.Fatal(err)
	}

	cases := []struct {
		name  string
		cfg   Config
		exact bool
	}{
		{"libm", Config{}, true},
		{"libm-nointerrupt", Config{DisableInterruption: true}, true},
		{"fastmath", Config{FastMath: true}, false},
		{"fastmath-nointerrupt", Config{FastMath: true, DisableInterruption: true}, false},
	}

	for _, tc := range cases {
		mod, err := Compile(rt, "trig.js", benchTrigJS, tc.cfg)
		if err != nil {
			b.Fatal(err)
		}

		in, err := mod.Instantiate()
		if err != nil {
			b.Fatal(err)
		}

		fn, err := in.Func("trig")
		if err != nil {
			b.Fatal(err)
		}

		b.Run("Trig100k/"+tc.name, func(b *testing.B) {
			b.ReportAllocs()

			for b.Loop() {
				got, err := fn.CallFloat64(ctx, 100000)
				if err != nil {
					b.Fatal(err)
				}

				if tc.exact {
					if got != want {
						b.Fatalf("got %.17g want %.17g", got, want)
					}
				} else if math.IsNaN(got) || math.Abs(got-want) > 1e-6 {
					b.Fatalf("got %.17g want %.17g (diff %.3e)", got, want, math.Abs(got-want))
				}
			}
		})

		_ = in.Close()
		_ = mod.Close()
	}
}
