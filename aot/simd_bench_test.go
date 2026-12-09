package aot

import (
	"context"
	"testing"

	"github.com/ironpark/qngg"
)

const simdBenchJS = `
function f64_saxpy(k, x, y, reps) {
	const n = x.length;
	for (let r = 0; r < reps; r++) {
		for (let i = 0; i < n; i++) y[i] = k * x[i] + y[i];
	}
	return y[n - 1];
}

function f64_add(a, b, c, reps) {
	const n = a.length;
	for (let r = 0; r < reps; r++) {
		for (let i = 0; i < n; i++) c[i] = a[i] + b[i];
	}
	return c[n - 1];
}

function f64_scale(a, k, reps) {
	const n = a.length;
	for (let r = 0; r < reps; r++) {
		for (let i = 0; i < n; i++) a[i] = a[i] * k;
	}
	return a[n - 1];
}

function f32_add(n, reps) {
	const a = new Float32Array(n);
	const b = new Float32Array(n);
	const c = new Float32Array(n);
	for (let i = 0; i < n; i++) { a[i] = 1.5; b[i] = 2.25; }
	for (let r = 0; r < reps; r++) {
		for (let i = 0; i < n; i++) c[i] = a[i] + b[i];
	}
	return c[n - 1];
}

function f32_saxpy(n, k, reps) {
	const a = new Float32Array(n);
	const b = new Float32Array(n);
	const c = new Float32Array(n);
	for (let i = 0; i < n; i++) { a[i] = 1.5; b[i] = 2.25; }
	for (let r = 0; r < reps; r++) {
		for (let i = 0; i < n; i++) c[i] = a[i] * k + b[i];
	}
	return c[n - 1];
}

function i32_add(n, reps) {
	const a = new Int32Array(n);
	const b = new Int32Array(n);
	const c = new Int32Array(n);
	for (let i = 0; i < n; i++) { a[i] = i; b[i] = i + 1; }
	for (let r = 0; r < reps; r++) {
		for (let i = 0; i < n; i++) c[i] = a[i] + b[i];
	}
	return c[n - 1];
}

function i32_sum(n, reps) {
	const a = new Int32Array(n);
	for (let i = 0; i < n; i++) a[i] = i + 1;
	let total = 0;
	for (let r = 0; r < reps; r++) {
		let s = 0;
		for (let i = 0; i < n; i++) s = (s + a[i]) | 0;
		total = (total + s) | 0;
	}
	return total;
}

function i32_imul_dot(n, reps) {
	const a = new Int32Array(n);
	const b = new Int32Array(n);
	for (let i = 0; i < n; i++) { a[i] = i + 1; b[i] = (i & 15) + 1; }
	let total = 0;
	for (let r = 0; r < reps; r++) {
		let s = 0;
		for (let i = 0; i < n; i++) s = (s + Math.imul(a[i], b[i])) | 0;
		total = (total + s) | 0;
	}
	return total;
}

function u8_xor(n, reps) {
	const a = new Uint8Array(n);
	const b = new Uint8Array(n);
	const c = new Uint8Array(n);
	for (let i = 0; i < n; i++) { a[i] = i; b[i] = i ^ 0x5a; }
	for (let r = 0; r < reps; r++) {
		for (let i = 0; i < n; i++) c[i] = a[i] ^ b[i];
	}
	return c[n - 1];
}
`

func BenchmarkSIMDKernels(b *testing.B) {
	ctx := context.Background()

	const (
		n    = 16384
		reps = 64
	)

	// Shared-memory Float64Array kernels (zero-copy direct execution in QuickJS memory).
	b.Run("SharedMemory", func(b *testing.B) {
		rt, err := qngg.New(qngg.WithInterruption(qngg.InterruptDisabled))
		if err != nil {
			b.Fatal(err)
		}
		defer rt.Close()

		mod, binding, err := Load(ctx, rt, "simd_bench.js", simdBenchJS, Config{DisableInterruption: true})
		if err != nil {
			b.Fatal(err)
		}
		defer func() { _ = binding.Close(); _ = mod.Close() }()

		setup := `
			globalThis.__x = new Float64Array(16384);
			globalThis.__y = new Float64Array(16384);
			globalThis.__z = new Float64Array(16384);
			for (let i = 0; i < 16384; i++) { __x[i] = 1.0001; __y[i] = 0.5; __z[i] = 0; }
		`
		v, err := rt.Eval(ctx, setup, qngg.WithFilename("setup.js"))
		if err != nil {
			b.Fatal(err)
		}
		v.Free()

		runJS := func(b *testing.B, name, call string) {
			b.Helper()
			fn, err := rt.Eval(ctx, "() => "+call, qngg.WithFilename(name+".js"))
			if err != nil {
				b.Fatal(err)
			}
			defer fn.Free()

			b.Run(name, func(b *testing.B) {
				b.SetBytes(int64(n * reps * 8))

				for b.Loop() {
					res, err := fn.Call(ctx, nil)
					if err != nil {
						b.Fatal(err)
					}
					res.Free()
				}
			})
		}

		runJS(b, "F64_SAXPY", "f64_saxpy(1.00001, __x, __y, 64)")
		runJS(b, "F64_Add", "f64_add(__x, __y, __z, 64)")
		runJS(b, "F64_Scale", "f64_scale(__x, 1.0, 64)")
	})

	// Direct isolated AOT kernels for Float32 / Int32 / Uint8 (local TypedArrays in arena).
	b.Run("DirectAOT", func(b *testing.B) {
		mod := compileSource(b, simdBenchJS, Config{DisableInterruption: true})
		in := instantiate(b, mod)

		benchNum := func(name string, elemBytes int, args ...float64) {
			fn := mustFunc(b, in, name)
			b.Run(name, func(b *testing.B) {
				b.SetBytes(int64(n * reps * elemBytes))

				for b.Loop() {
					if _, err := fn.CallFloat64(ctx, args...); err != nil {
						b.Fatal(err)
					}
				}
			})
		}

		benchNum("f32_add", 4, n, reps)
		benchNum("f32_saxpy", 4, n, 0.3, reps)
		benchNum("i32_add", 4, n, reps)
		benchNum("i32_sum", 4, n, reps)
		benchNum("i32_imul_dot", 4, n, reps)
		benchNum("u8_xor", 1, n, reps)
	})
}
