package aot_test

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	factorialJS = `
function f(n) { return n <= 1 ? 1 : n * f(n - 1); }
function run() { let s = 0; for (let i = 0; i < 100000; i++) s += f(10); return s; }
`
	sieveJS = `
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
	fibJS = `
function fib(n) {
	if (n <= 1) return n;
	return fib(n - 1) + fib(n - 2);
}
`
	floatMathJS = `
function floatLoop(n) {
	let s = 0;
	for (let i = 1; i <= n; i++) {
		s += Math.sqrt(i) + Math.floor(Math.abs(i * 0.75 - 100)) + (i % 7);
	}
	return Math.trunc(s);
}
`
	trigAndPowJS = `
function trigLoop(n) {
	let s = 0;
	for (let i = 1; i <= n; i++) {
		const angle = (i * Math.PI) / 180;
		s += Math.sin(angle) * Math.cos(angle) + Math.log(i + 1) + (2 ** (i % 5));
	}
	return Math.round(s) + Math.sign(s) + Math.imul(12345, 6789) + Math.clz32(n);
}
`
	constGlobalsJS = `
const SCALE = 2.5;
const OFFSET = 10;
function transform(x) {
	return x * SCALE + OFFSET;
}
`
	bitwiseJS = `
function bitMix(n) {
	let h = 2166136261;
	for (let i = 0; i < n; i++) {
		h = (h ^ i) * 16777619;
		h = ((h << 5) | (h >>> 27)) & 0x7fffffff;
		h = (h >> 1) ^ (~i);
	}
	return h;
}
`
	mutualRecJS = `
function isEven(n) { return n === 0 ? 1 : isOdd(n - 1); }
function isOdd(n) { return n === 0 ? 0 : isEven(n - 1); }
`
	typedArraysJS = `
function dotProduct(n) {
	const a = new Float64Array(n);
	const b = new Int32Array(n);
	for (let i = 0; i < a.length; i++) {
		a[i] = i * 0.5 + 1.0;
		b[i] = i * 3 - 5;
	}
	let sum = 0;
	for (let i = 0; i < n; i++) {
		sum += a[i] * b[i];
	}
	return sum;
}
`
	sliceOpsJS = `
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

func TestAOTCorrectness(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	cases := []struct {
		name string
		src  string
		fn   string
		args []float64
		tol  float64
	}{
		{"Factorial", factorialJS, "run", nil, 1e-9},
		{"Sieve", sieveJS, "sieve", []float64{100000}, 1e-9},
		{"Fib20", fibJS, "fib", []float64{20}, 1e-9},
		{"FloatMath", floatMathJS, "floatLoop", []float64{50000}, 1e-9},
		{"TrigAndPow", trigAndPowJS, "trigLoop", []float64{2000}, 1e-6},
		{"ConstGlobals", constGlobalsJS, "transform", []float64{12}, 1e-9},
		{"Bitwise", bitwiseJS, "bitMix", []float64{10000}, 1e-9},
		{"MutualRecEven", mutualRecJS, "isEven", []float64{42}, 1e-9},
		{"MutualRecOdd", mutualRecJS, "isOdd", []float64{42}, 1e-9},
		{"TypedArrays", typedArraysJS, "dotProduct", []float64{1000}, 1e-9},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			rt, err := qngg.New(qngg.Config{})
			require.NoError(t, err)
			defer rt.Close()

			v, err := rt.Eval(ctx, tc.name+".js", tc.src+"\n"+tc.fn)
			require.NoError(t, err)
			defer v.Free()

			anyArgs := make([]any, len(tc.args))
			for i, a := range tc.args {
				anyArgs[i] = a
			}

			want, err := v.CallAs[float64](ctx, nil, anyArgs...)
			require.NoError(t, err)

			mod, err := aot.Compile(rt, tc.name+".js", tc.src, aot.Config{})
			require.NoError(t, err)
			require.Empty(t, mod.SkippedFunctions(), "unexpected skipped functions: %v", mod.SkippedFunctions())
			require.Contains(t, mod.CompiledFunctions(), tc.fn)

			inst, err := mod.Instantiate()
			require.NoError(t, err)
			defer inst.Close()

			got, err := inst.Call(ctx, tc.fn, tc.args...)
			require.NoError(t, err)

			if math.IsNaN(want) {
				assert.True(t, math.IsNaN(got))
			} else {
				assert.InDelta(t, want, got, tc.tol, "AOT result diverged from QuickJS")
			}

			t.Logf("%s: wasm=%d bytes, result=%v", tc.name, len(mod.WasmBytes()), got)
		})
	}
}

func TestAOTESModule(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	src := `
export const SCALE = 2;
export function cube(x) { return x * x * x; }
export function sumCubes(n) {
	let s = 0;
	for (let i = 1; i <= n; i++) s += cube(i);
	return s * SCALE;
}
`

	rt, err := qngg.New(qngg.Config{})
	require.NoError(t, err)
	defer rt.Close()

	mod, err := aot.Compile(rt, "math.mjs", src, aot.Config{AsModule: true})
	require.NoError(t, err)
	require.Empty(t, mod.SkippedFunctions())

	inst, err := mod.Instantiate()
	require.NoError(t, err)
	defer inst.Close()

	got, err := inst.Call(ctx, "sumCubes", 10)
	require.NoError(t, err)
	assert.InDelta(t, 6050.0, got, 1e-9)
}

func TestAOTExternalSlicesAndAttach(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	rt, err := qngg.New(qngg.Config{})
	require.NoError(t, err)
	defer rt.Close()

	mod, err := aot.Compile(rt, "slices.js", sliceOpsJS, aot.Config{})
	require.NoError(t, err)
	require.Empty(t, mod.SkippedFunctions())

	kinds, ok := mod.ParamKinds("dot")
	require.True(t, ok)
	assert.Equal(t, []aot.ParamKind{aot.ParamFloat64Slice, aot.ParamFloat64Slice}, kinds)

	inst, err := mod.Instantiate()
	require.NoError(t, err)
	defer inst.Close()

	a := []float64{1, 2, 3, 4}
	b := []float64{10, 20, 30, 40}

	gotDot, err := inst.CallWith(ctx, "dot", a, b)
	require.NoError(t, err)
	assert.InDelta(t, 300.0, gotDot, 1e-9)

	// In-place mutation must propagate back into the caller's slice.
	vals := []float64{2, 4, 6}
	gotSum, err := inst.CallWith(ctx, "scaleInPlace", vals, 3)
	require.NoError(t, err)
	assert.InDelta(t, 36.0, gotSum, 1e-9)
	assert.Equal(t, []float64{6, 12, 18}, vals)

	// Also verify calling through JS via Attach with Float64Array.
	require.NoError(t, inst.Attach(rt))

	jsRes, err := rt.EvalAs[float64](ctx, "call.js", `
		const x = new Float64Array([1, 2, 3]);
		const y = new Float64Array([4, 5, 6]);
		const d = dot(x, y);
		scaleInPlace(x, 10);
		d + x[0] + x[1] + x[2];
	`)
	require.NoError(t, err)
	assert.InDelta(t, 32.0+60.0, jsRes, 1e-9)
}

func TestAOTInterruption(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	src := `function spin() { let x = 0; for (;;) x++; return x; }`

	rt, err := qngg.New(qngg.Config{})
	require.NoError(t, err)
	defer rt.Close()

	mod, err := aot.Compile(rt, "spin.js", src, aot.Config{})
	require.NoError(t, err)

	// 1. Direct Call interruption.
	inst, err := mod.Instantiate()
	require.NoError(t, err)
	defer inst.Close()

	tctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()

	_, err = inst.Call(tctx, "spin")
	require.ErrorIs(t, err, qngg.ErrInterrupted)
	assert.ErrorIs(t, err, context.DeadlineExceeded)

	// Subsequent calls on an interrupted instance also fail with ErrInterrupted.
	_, err = inst.Call(ctx, "spin")
	require.ErrorIs(t, err, qngg.ErrInterrupted)

	// 2. Interruption propagated through Attach(rt) + rt.Eval.
	inst2, err := mod.Instantiate()
	require.NoError(t, err)
	defer inst2.Close()

	require.NoError(t, inst2.Attach(rt))

	tctx2, cancel2 := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel2()

	_, err = rt.Eval(tctx2, "callspin.js", `spin()`)
	require.ErrorIs(t, err, qngg.ErrInterrupted)
}

func TestAOTCacheDir(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	cacheDir := t.TempDir()

	rt, err := qngg.New(qngg.Config{})
	require.NoError(t, err)
	defer rt.Close()

	mod1, err := aot.Compile(rt, "fib.js", fibJS, aot.Config{CacheDir: cacheDir})
	require.NoError(t, err)

	entries, err := os.ReadDir(cacheDir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, ".cwasm", filepath.Ext(entries[0].Name()))

	// Second compile loads directly from the cached .cwasm file.
	mod2, err := aot.Compile(rt, "fib.js", fibJS, aot.Config{CacheDir: cacheDir})
	require.NoError(t, err)

	inst, err := mod2.Instantiate()
	require.NoError(t, err)
	defer inst.Close()

	got, err := inst.Call(ctx, "fib", 15)
	require.NoError(t, err)
	assert.InDelta(t, 610.0, got, 1e-9)
	_ = mod1
}

func TestAOTHybridFallback(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	src := `
function sumSquares(n) {
	let s = 0;
	for (let i = 1; i <= n; i++) s += i * i;
	return s;
}

function formatReport(label, n) {
	return { label: label.toUpperCase(), total: sumSquares(n) };
}
`

	rt, err := qngg.New(qngg.Config{})
	require.NoError(t, err)
	defer rt.Close()

	v, err := rt.Eval(ctx, "hybrid.js", src)
	require.NoError(t, err)
	v.Free()

	mod, err := aot.Compile(rt, "hybrid.js", src, aot.Config{})
	require.NoError(t, err)

	assert.Equal(t, []string{"sumSquares"}, mod.CompiledFunctions())
	assert.Contains(t, mod.SkippedFunctions(), "formatReport")

	inst, err := mod.Instantiate()
	require.NoError(t, err)
	defer inst.Close()

	require.NoError(t, inst.Attach(rt))

	type report struct {
		Label string `json:"label"`
		Total int64  `json:"total"`
	}

	got, err := rt.EvalAs[report](ctx, "call.js", `formatReport("sales", 100)`)
	require.NoError(t, err)
	assert.Equal(t, report{Label: "SALES", Total: 338350}, got)
}

func BenchmarkAOTVsInterpreter(b *testing.B) {
	ctx := context.Background()

	benchWorkload := func(b *testing.B, name, src, fnName string, args ...float64) {
		b.Run(name, func(b *testing.B) {
			rt, err := qngg.New(qngg.Config{})
			if err != nil {
				b.Fatal(err)
			}
			defer rt.Close()

			fnVal, err := rt.Eval(ctx, name+".js", src+"\n"+fnName)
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

				mod, err := aot.Compile(rt, name+".js", src, aot.Config{DisableInterruption: noInt})
				if err != nil {
					b.Fatal(err)
				}

				inst, err := mod.Instantiate()
				if err != nil {
					b.Fatal(err)
				}

				b.Run(label, func(b *testing.B) {
					for b.Loop() {
						got, err := inst.Call(ctx, fnName, args...)
						if err != nil || got != want {
							b.Fatalf("got %v want %v err %v", got, want, err)
						}
					}
				})

				inst.Close()
			}
		})
	}

	benchWorkload(b, "Factorial", factorialJS, "run")
	benchWorkload(b, "Sieve100k", sieveJS, "sieve", 100000)
	benchWorkload(b, "Fib30", fibJS, "fib", 30)
	benchWorkload(b, "FloatMath100k", floatMathJS, "floatLoop", 100000)

	b.Run("DotProduct100k", func(b *testing.B) {
		const n = 100000

		sa := make([]float64, n)
		sb := make([]float64, n)
		for i := range n {
			sa[i] = float64(i) * 0.5
			sb[i] = float64(i%100) + 1.0
		}

		rt, err := qngg.New(qngg.Config{})
		if err != nil {
			b.Fatal(err)
		}
		defer rt.Close()

		mod, err := aot.Compile(rt, "dot.js", sliceOpsJS, aot.Config{DisableInterruption: true})
		if err != nil {
			b.Fatal(err)
		}

		inst, err := mod.Instantiate()
		if err != nil {
			b.Fatal(err)
		}
		defer inst.Close()

		b.Run("aot-CallWith", func(b *testing.B) {
			for b.Loop() {
				if _, err := inst.CallWith(ctx, "dot", sa, sb); err != nil {
					b.Fatal(err)
				}
			}
		})
	})
}
