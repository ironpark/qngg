package aot_test

import (
	"context"
	"errors"
	"fmt"
	"log"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
)

// Compile a script, then call its functions straight from Go.
func ExampleCompile() {
	ctx := context.Background()

	rt, err := qngg.New()
	if err != nil {
		log.Fatal(err)
	}
	defer rt.Close()

	const src = `
		function factorial(n) { return n <= 1 ? 1 : n * factorial(n - 1); }
		function isEven(n) { return n % 2 === 0; }
		function normalize(a) {
			let sum = 0;
			for (let i = 0; i < a.length; i++) sum += a[i];
			for (let i = 0; i < a.length; i++) a[i] /= sum;
			return sum;
		}
		function describe(n) { return "factorial(" + n + ") = " + factorial(n); }
	`

	// The runtime only serves as the compiler; src is not evaluated.
	mod, err := aot.Compile(rt, "app.js", src, aot.Config{})
	if err != nil {
		log.Fatal(err)
	}
	defer mod.Close()

	for _, f := range mod.Functions() {
		fmt.Printf("compiled %s: %d parameter(s), returns %s\n", f.Name, len(f.Params), f.ReturnKind)
	}

	// Functions outside the supported subset stay on QuickJS.
	for _, s := range mod.Skipped() {
		fmt.Printf("skipped %s: %s\n", s.Name, s.Code)
	}

	inst, err := mod.Instantiate()
	if err != nil {
		log.Fatal(err)
	}
	defer inst.Close()

	// Numeric functions have an allocation-free fast path.
	factorial, err := inst.Func("factorial")
	if err != nil {
		log.Fatal(err)
	}

	f10, err := factorial.CallFloat64(ctx, 10)
	if err != nil {
		log.Fatal(err)
	}

	fmt.Println("factorial(10) =", f10)

	isEven, err := inst.Func("isEven")
	if err != nil {
		log.Fatal(err)
	}

	even, err := isEven.CallBool(ctx, 10)
	if err != nil {
		log.Fatal(err)
	}

	fmt.Println("isEven(10) =", even)

	// A Go slice is passed as a Float64Array; the function's writes land
	// in the slice when the call returns.
	weights := []float64{1, 2, 5}

	res, err := inst.Call(ctx, "normalize", aot.Float64s(weights))
	if err != nil {
		log.Fatal(err)
	}

	sum, _ := res.Float64()
	fmt.Println("normalize ->", sum, weights)

	_, err = inst.Func("describe")
	fmt.Println("describe:", errors.Is(err, aot.ErrNotCompiled))

	// Output:
	// compiled factorial: 1 parameter(s), returns number
	// compiled isEven: 1 parameter(s), returns boolean
	// compiled normalize: 1 parameter(s), returns number
	// skipped describe: unsupported opcode
	// factorial(10) = 3.6288e+06
	// isEven(10) = true
	// normalize -> 8 [0.125 0.25 0.625]
	// describe: true
}

// A compiled function that would throw in JavaScript stops with a
// *TrapError and leaves its arguments untouched.
func ExampleTrapError() {
	rt, err := qngg.New()
	if err != nil {
		log.Fatal(err)
	}
	defer rt.Close()

	mod, err := aot.Compile(rt, "trap.js", `
		function zeros(a, n) { a[0] = 1; const t = new Float64Array(n); return t.length; }
	`, aot.Config{})
	if err != nil {
		log.Fatal(err)
	}
	defer mod.Close()

	inst, err := mod.Instantiate()
	if err != nil {
		log.Fatal(err)
	}
	defer inst.Close()

	a := []float64{42}

	// new Float64Array(-1) throws a RangeError in JavaScript.
	_, err = inst.Call(context.Background(), "zeros", aot.Float64s(a), aot.Num(-1))

	if trap, ok := errors.AsType[*aot.TrapError](err); ok {
		fmt.Println(trap.Func, "trapped:", trap.Kind, a)
	}

	// Output:
	// zeros trapped: range error [42]
}

// Load compiles a script, evaluates it and installs the compiled functions
// in the runtime: JavaScript keeps calling them by name and cannot tell the
// difference, except by speed.
func ExampleLoad() {
	ctx := context.Background()

	rt, err := qngg.New()
	if err != nil {
		log.Fatal(err)
	}
	defer rt.Close()

	mod, binding, err := aot.Load(ctx, rt, "app.js", `
		function dot(a, b) {
			let s = 0;
			for (let i = 0; i < a.length; i++) s += a[i] * b[i];
			return s;
		}
		function norm(a) { return Math.sqrt(dot(a, a)); }
		function label(a) { return "|a| = " + norm(a); }
	`, aot.Config{})
	if err != nil {
		log.Fatal(err)
	}
	defer mod.Close()
	defer binding.Close()

	fmt.Println("bound:", binding.BoundFunctions())

	// label is not compiled; the norm it calls is.
	out, err := rt.EvalAs[string](ctx, `label(new Float64Array([3, 4]))`, qngg.WithFilename("main.js"))
	if err != nil {
		log.Fatal(err)
	}

	fmt.Println(out)

	// Anything the compiled code was not compiled for runs on QuickJS, with
	// the result QuickJS gives: a plain Array is not a Float64Array, neither
	// for norm nor for the dot it then calls.
	out, err = rt.EvalAs[string](ctx, `String(norm([3, 4]))`, qngg.WithFilename("main.js"))
	if err != nil {
		log.Fatal(err)
	}

	fmt.Println(out)

	stats := binding.Stats()
	fmt.Println("compiled calls:", stats.NativeCalls, "left to QuickJS:", stats.GuardDeclines)

	// Output:
	// bound: [dot norm]
	// |a| = 5
	// 5
	// compiled calls: 1 left to QuickJS: 2
}

// A Module is shared by the runtimes of a pool; each runtime gets a Binding
// of its own from the pool's setup function.
func ExampleModule_Bind() {
	ctx := context.Background()

	const src = `function mean(a) { let s = 0; for (let i = 0; i < a.length; i++) s += a[i]; return s / a.length; }`

	// The base runtime evaluates the script once. Its snapshot is taken
	// before any Bind: a bound runtime holds Go functions and cannot be
	// snapshotted.
	base, err := qngg.New()
	if err != nil {
		log.Fatal(err)
	}
	defer base.Close()

	mod, err := aot.Compile(base, "stats.js", src, aot.Config{})
	if err != nil {
		log.Fatal(err)
	}
	defer mod.Close()

	v, err := base.Eval(ctx, src, qngg.WithFilename("stats.js"))
	if err != nil {
		log.Fatal(err)
	}
	v.Free()

	snap, err := base.Snapshot()
	if err != nil {
		log.Fatal(err)
	}

	pool, err := qngg.NewPool(4, qngg.WithRuntimeOptions(qngg.WithSnapshot(snap)), qngg.WithSetup(func(rt *qngg.Runtime) error {
		// The Binding lives as long as the runtime uses it.
		_, err := mod.Bind(rt)

		return err
	}))
	if err != nil {
		log.Fatal(err)
	}
	defer pool.Close()

	mean, err := pool.DoAs[float64](ctx, func(ctx context.Context, rt *qngg.Runtime) (float64, error) {
		return rt.EvalAs[float64](ctx, `mean(new Float64Array([1, 2, 6]))`, qngg.WithFilename("main.js"))
	})
	if err != nil {
		log.Fatal(err)
	}

	fmt.Println(mean)

	// Output:
	// 3
}
