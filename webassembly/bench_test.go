package webassembly_test

import (
	"context"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/webassembly"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

const benchCallsPerRun = 1000

const benchCallExportWAT = `(module
	(memory (export "mem") 1)
	(func (export "nop"))
	(func (export "add") (param i32 i32) (result i32)
		local.get 0 local.get 1 i32.add)
	(func (export "sum4") (param f64 f64 f64 f64) (result f64)
		local.get 0 local.get 1 f64.add local.get 2 f64.add local.get 3 f64.add)
	(func (export "add64") (param i64 i64) (result i64)
		local.get 0 local.get 1 i64.add)
	(func (export "sum6") (param i32 i32 i32 i32 i32 i32) (result i32)
		local.get 0 local.get 1 i32.add local.get 2 i32.add
		local.get 3 i32.add local.get 4 i32.add local.get 5 i32.add))`

// BenchmarkCallExport measures the JS -> exported Wasm function call boundary.
// Each iteration performs benchCallsPerRun calls from a JS loop; ns/call is
// reported as a custom metric.
func BenchmarkCallExport(b *testing.B) {
	cases := []struct {
		name string
		loop string
	}{
		{"nop_arity0", `for (let i = 0; i < n; i++) nop(); return 0;`},
		{"i32_add_arity2", `let s = 0; for (let i = 0; i < n; i++) s = add(s, 1); return s;`},
		{"f64_sum_arity4", `let s = 0; for (let i = 0; i < n; i++) s = sum4(s, 0.5, 0.25, 0.25); return s;`},
		{"i64_add_arity2", `let s = 0n; for (let i = 0; i < n; i++) s = add64(s, 1n); return 0;`},
		{"i32_sum_arity6", `let s = 0; for (let i = 0; i < n; i++) s = sum6(s, 1, 0, 0, 0, 0); return s;`},
	}

	for _, exposed := range []bool{false, true} {
		suffix := "/no_memory"
		if exposed {
			suffix = "/exposed_memory"
		}

		for _, tc := range cases {
			b.Run(tc.name+suffix, func(b *testing.B) {
				benchCallExport(b, tc.loop, exposed)
			})
		}
	}
}

func benchCallExport(b *testing.B, loop string, exposeMemory bool) {
	b.Helper()

	ctx := context.Background()

	if err := wasmtime.LoadError(); err != nil {
		b.Skip(err)
	}

	wasm, err := wasmtime.Wat2Wasm(benchCallExportWAT)
	if err != nil {
		b.Fatal(err)
	}

	rt, err := qngg.New()
	if err != nil {
		b.Fatal(err)
	}
	defer rt.Close()

	env, err := webassembly.Enable(rt)
	if err != nil {
		b.Fatal(err)
	}
	defer env.Close()

	if err := rt.Set("wasmBytes", wasm); err != nil {
		b.Fatal(err)
	}

	expose := "false"
	if exposeMemory {
		expose = "true"
	}

	run, err := rt.Eval(ctx, `(() => {
		const inst = new WebAssembly.Instance(new WebAssembly.Module(wasmBytes), {});
		const { nop, add, sum4, add64, sum6, mem } = inst.exports;
		if (`+expose+`) { globalThis.__keepMem = mem; globalThis.__keepBuf = mem.buffer; }
		return function run(n) { `+loop+` };
	})()`)
	if err != nil {
		b.Fatal(err)
	}
	defer run.Free()

	for b.Loop() {
		v, err := run.Call(ctx, nil, benchCallsPerRun)
		if err != nil {
			b.Fatal(err)
		}

		v.Free()
	}

	if syncs := env.Stats().MemorySyncs; exposeMemory != (syncs > 0) {
		b.Fatalf("exposeMemory=%v but MemorySyncs=%d", exposeMemory, syncs)
	}

	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*benchCallsPerRun), "ns/call")
}
