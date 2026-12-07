package aot_test

import (
	"context"
	"fmt"
	"log"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
)

func ExampleCompile() {
	ctx := context.Background()

	rt, err := qngg.New(qngg.Config{})
	if err != nil {
		log.Fatal(err)
	}
	defer rt.Close()

	src := `
		function factorial(n) { return n <= 1 ? 1 : n * factorial(n - 1); }
		function describe(n) { return "factorial(" + n + ") = " + factorial(n); }
	`

	v, err := rt.Eval(ctx, "app.js", src)
	if err != nil {
		log.Fatal(err)
	}
	v.Free()

	// Compile supported functions to native Wasm via Wasmtime Cranelift;
	// unsupported functions (describe) remain on QuickJS automatically.
	mod, err := aot.Compile(rt, "app.js", src, aot.Config{})
	if err != nil {
		log.Fatal(err)
	}

	inst, err := mod.Instantiate()
	if err != nil {
		log.Fatal(err)
	}
	defer inst.Close()

	// 1. Call AOT function directly from Go.
	direct, err := inst.Call(ctx, "factorial", 10)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(int64(direct))

	// 2. Attach AOT functions into QuickJS for hybrid execution.
	if err := inst.Attach(rt); err != nil {
		log.Fatal(err)
	}

	msg, err := rt.EvalAs[string](ctx, "run.js", `describe(10)`)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(msg)

	// Output:
	// 3628800
	// factorial(10) = 3628800
}
