package webassembly_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWebAssemblyExportCallFastPath covers the pure-numeric direct call path
// (arity 0-4), the general path, and the lazily skipped memory sync hook.
func TestWebAssemblyExportCallFastPath(t *testing.T) {
	t.Parallel()

	rt := newTestRuntime(t)
	ctx := context.Background()

	wasm := watToBytes(t, `
		(module
			(import "env" "cb" (func $cb (param i32) (result i32)))
			(memory (export "mem") 1)
			(global $calls (mut i32) (i32.const 0))
			(func (export "calls") (result i32) global.get $calls)
			(func (export "nop")
				global.get $calls i32.const 1 i32.add global.set $calls)
			(func (export "id32") (param i32) (result i32)
				global.get $calls i32.const 1 i32.add global.set $calls
				local.get 0)
			(func (export "mix") (param i32 i64 f32 f64) (result f64)
				local.get 0 f64.convert_i32_s
				local.get 1 f64.convert_i64_s f64.add
				local.get 2 f64.promote_f32 f64.add
				local.get 3 f64.add)
			(func (export "f32id") (param f32) (result f32) local.get 0)
			(func (export "f64id") (param f64) (result f64) local.get 0)
			(func (export "i64id") (param i64) (result i64) local.get 0)
			(func (export "swap3") (param i32 f64 i64) (result i64 f64 i32)
				local.get 2 local.get 1 local.get 0)
			(func (export "sum6") (param i32 i32 i32 i32 i32 i32) (result i32)
				local.get 0 local.get 1 i32.add local.get 2 i32.add
				local.get 3 i32.add local.get 4 i32.add local.get 5 i32.add)
			(func (export "trap") (param i32 i32) (result i32) unreachable)
			;; outer(a, b) = a + cb(b): cb re-enters inner exports.
			(func (export "outer") (param i32 i32) (result i32)
				local.get 0 local.get 1 call $cb i32.add)
			(func (export "inner") (param i32 i32) (result i32)
				local.get 0 local.get 1 i32.mul)
			;; store 11 at [0], call cb, then return [4] and store 33 at [8].
			(func (export "memDance") (result i32)
				i32.const 0 i32.const 11 i32.store
				i32.const 0 call $cb drop
				i32.const 8 i32.const 33 i32.store
				i32.const 4 i32.load)
			(func (export "load") (param i32) (result i32) local.get 0 i32.load)
		)
	`)
	require.NoError(t, rt.Set("fastWasm", wasm))

	res, err := rt.EvalAs[string](ctx, `
		const out = [];
		let cbMode = "reenter";
		let inst;
		inst = new WebAssembly.Instance(new WebAssembly.Module(fastWasm), {
			env: {
				cb(x) {
					if (cbMode === "reenter") {
						// Nested direct calls must not clobber the outer call's buffers.
						return inst.exports.inner(x, 3) + inst.exports.id32(1) + inst.exports.mix(1, 2n, 3, 4);
					}
					// First exposure of the memory happens inside the import.
					const v = new Int32Array(inst.exports.mem.buffer);
					out.push("cbSaw=" + v[0]);
					v[1] = 22;
					return 0;
				},
			},
		});
		const e = inst.exports;

		// length / name.
		out.push("len=" + [e.nop, e.id32, e.mix, e.swap3, e.sum6].map((f) => f.length + ":" + typeof f.name).join(","));
		let ctorThrows = false;
		try { new e.id32(1); } catch (err) { ctorThrows = err instanceof TypeError; }
		out.push("ctor=" + ctorThrows);

		// Coercion results.
		out.push("i32=" + e.id32(2 ** 32 + 5) + "," + e.id32(-1.9) + "," + e.id32("7") + "," + e.id32() + "," + e.id32(null));
		out.push("f32=" + (e.f32id(0.1) === Math.fround(0.1)) + "," + Object.is(e.f32id(-0), -0));
		out.push("f64=" + e.f64id("1.5") + "," + Number.isNaN(e.f64id()) + "," + Object.is(e.f64id(-0), -0) + "," + e.f64id(true));
		out.push("i64=" + e.i64id(2n ** 64n + 5n) + "," + e.i64id(-(2n ** 63n)) + "," + e.i64id(2n ** 63n));
		let i64Err = "";
		try { e.i64id(1); } catch (err) { i64Err = err.name; }
		out.push("i64num=" + i64Err);
		out.push("mix=" + e.mix(1.9, 2n, 0.5, 0.25));

		// Coercion order and side effects run left to right before the call;
		// a throwing coercion propagates as-is and Wasm never runs.
		const log = [];
		const arg = (name, v) => ({ valueOf() { log.push(name); return v; } });
		e.mix(arg("a", 1), 2n, arg("c", 3), arg("d", 4));
		out.push("order=" + log.join(""));
		const boom = new Error("boom");
		const before = e.calls();
		let caught = null;
		try { e.id32({ valueOf() { throw boom; } }); } catch (err) { caught = err; }
		out.push("throw=" + (caught === boom) + "," + (e.calls() === before));

		// Multi-value results are fresh arrays.
		const r1 = e.swap3(1, 2.5, 3n);
		const r2 = e.swap3(1, 2.5, 3n);
		out.push("multi=" + r1.join(",") + "," + Array.isArray(r1) + "," + (r1 !== r2) + "," + typeof r1[0]);

		// General path (arity > 4).
		out.push("sum6=" + e.sum6(1, 2, 3, 4, 5, 6) + "," + e.sum6(1));

		// Traps.
		let trapName = "";
		try { e.trap(1, 2); } catch (err) { trapName = err.name + ":" + (err instanceof WebAssembly.RuntimeError); }
		out.push("trap=" + trapName);

		// Re-entrancy through an import into direct calls: 5 + (4*3 + 1 + 10).
		out.push("reenter=" + e.outer(5, 4));

		// No memory exposed at entry; the import exposes it, so the JS write
		// must reach Wasm and Wasm's later write must reach JS.
		cbMode = "mem";
		out.push("dance=" + e.memDance() + "," + new Int32Array(e.mem.buffer)[2]);

		// memory.grow detaches the exposed buffer; calls keep working, and a
		// fresh exposure syncs again in both directions.
		const old = e.mem.buffer;
		e.mem.grow(1);
		e.nop();
		const fresh = new Int32Array(e.mem.buffer);
		fresh[100] = 4242;
		out.push("regrow=" + old.detached + "," + e.load(400));

		out.join("|");
	`)
	require.NoError(t, err)
	assert.Equal(t, "len=0:string,1:string,4:string,3:string,6:string|ctor=true"+
		"|i32=5,-1,7,0,0|f32=true,true|f64=1.5,true,true,1"+
		"|i64=5,-9223372036854775808,-9223372036854775808|i64num=TypeError|mix=3.75"+
		"|order=acd|throw=true,true|multi=3,2.5,1,true,true,bigint|sum6=21,1"+
		"|trap=RuntimeError:true|reenter=28"+
		"|cbSaw=11|dance=22,33|regrow=true,4242", res)
}
