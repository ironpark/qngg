package webassembly_test

import (
	"context"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/webassembly"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWebAssemblyExposedBufferOutlivesMemory checks that an exposed
// Memory.buffer keeps syncing in both directions after JS drops the Memory
// object and the instance exports, keeping only the buffer (and a view of
// it), and that tracking ends once the buffer is unreachable too. The Env is
// deliberately never closed: WithLeakCheck must still pass on rt.Close.
func TestWebAssemblyExposedBufferOutlivesMemory(t *testing.T) {
	t.Parallel()

	rt, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	env, err := webassembly.Enable(rt)
	require.NoError(t, err)

	ctx := context.Background()
	eval := func(code string) {
		t.Helper()

		v, err := rt.Eval(ctx, code)
		require.NoError(t, err)
		v.Free()
	}

	wasm := watToBytes(t, `
		(module
			(memory (export "mem") 1)
			(func (export "store") (param i32 i32) local.get 0 local.get 1 i32.store)
			(func (export "load") (param i32) (result i32) local.get 0 i32.load)
			(func (export "grow") (param i32) (result i32) local.get 0 memory.grow)
		)
	`)
	require.NoError(t, rt.Set("orphanWasm", wasm))

	eval(`
		(() => {
			const inst = new WebAssembly.Instance(new WebAssembly.Module(orphanWasm));
			const e = inst.exports;
			globalThis.memRef = new WeakRef(e.mem);
			globalThis.orphanView = new Int32Array(e.mem.buffer);
			globalThis.store = e.store;
			globalThis.load = e.load;
			globalThis.grow = e.grow;
		})();
	`)

	rt.GC()

	res, err := rt.EvalAs[string](ctx, `
		(() => {
			const out = ["memGone=" + (memRef.deref() === undefined)];
			// Wasm -> JS.
			store(0, 77);
			out.push("fromWasm=" + orphanView[0]);
			// JS -> Wasm.
			orphanView[1] = 55;
			out.push("toWasm=" + load(4));
			return out.join("|");
		})()
	`)
	require.NoError(t, err)
	assert.Equal(t, "memGone=true|fromWasm=77|toWasm=55", res)

	// Growing from Wasm still detaches the orphaned buffer.
	res, err = rt.EvalAs[string](ctx, `
		(() => {
			const buf = orphanView.buffer;
			const old = grow(1);
			return old + "," + buf.detached;
		})()
	`)
	require.NoError(t, err)
	assert.Equal(t, "1,true", res)

	// Expose a fresh buffer of a second instance, then drop it: tracking ends.
	eval(`
		(() => {
			const e = new WebAssembly.Instance(new WebAssembly.Module(orphanWasm)).exports;
			globalThis.orphanView = new Int32Array(e.mem.buffer);
			globalThis.store = e.store;
			globalThis.load = e.load;
		})();
	`)

	rt.GC()

	before := env.Stats().MemorySyncs
	eval(`store(8, 1); orphanView[3] = 9; load(12);`)
	assert.Equal(t, uint64(4), env.Stats().MemorySyncs-before, "buffer alive: one sync per direction per call")

	eval(`globalThis.orphanView = undefined;`)
	rt.GC()

	// The first call after the buffer dies may prune its entry; after that
	// no sync work happens at all.
	eval(`store(8, 2);`)

	before = env.Stats().MemorySyncs
	eval(`store(8, 3); load(8);`)
	assert.Equal(t, uint64(0), env.Stats().MemorySyncs-before, "buffer unreachable: no syncs")
}

// TestWebAssemblyNumericCoercionTypeChecks checks ToWebAssemblyValue on every
// path: f32/f64 use ToNumber and i32 uses ToInt32, so a BigInt (or an object
// whose valueOf returns one) throws TypeError, while i64 uses ToBigInt64, so
// a Number throws TypeError. valueOf must run exactly once per argument.
func TestWebAssemblyNumericCoercionTypeChecks(t *testing.T) {
	t.Parallel()

	rt := newTestRuntime(t)
	ctx := context.Background()

	wasm := watToBytes(t, `
		(module
			(import "env" "retF64" (func $retF64 (result f64)))
			(import "env" "retF32" (func $retF32 (result f32)))
			(import "env" "retI32" (func $retI32 (result i32)))
			(import "env" "retI64" (func $retI64 (result i64)))
			(func (export "i32id") (param i32) (result i32) local.get 0)
			(func (export "i64id") (param i64) (result i64) local.get 0)
			(func (export "f32id") (param f32) (result f32) local.get 0)
			(func (export "f64id") (param f64) (result f64) local.get 0)
			(func (export "f64x5") (param f64 f64 f64 f64 f64) (result f64)
				local.get 0 local.get 1 f64.add local.get 2 f64.add
				local.get 3 f64.add local.get 4 f64.add)
			(func (export "f64ext") (param f64 externref) (result f64) local.get 0)
			(func (export "callF64") (result f64) call $retF64)
			(func (export "callF32") (result f32) call $retF32)
			(func (export "callI32") (result i32) call $retI32)
			(func (export "callI64") (result i64) call $retI64)
		)
	`)
	require.NoError(t, rt.Set("coerceWasm", wasm))

	res, err := rt.EvalAs[string](ctx, `
		(() => {
			const rets = {};
			const e = new WebAssembly.Instance(new WebAssembly.Module(coerceWasm), {
				env: {
					retF64: () => rets.v,
					retF32: () => rets.v,
					retI32: () => rets.v,
					retI64: () => rets.v,
				},
			}).exports;
			const err = (f) => {
				try { f(); return "ok"; } catch (x) { return x instanceof TypeError ? "TypeError" : String(x); }
			};
			const big = { valueOf() { return 2n; } };
			const out = [];

			// Direct fast path (pure numeric, arity <= 4).
			out.push("direct=" + [
				err(() => e.f64id(1n)), err(() => e.f32id(1n)), err(() => e.i32id(1n)),
				err(() => e.f64id(big)), err(() => e.f32id(big)), err(() => e.i32id(big)),
				err(() => e.i64id(1)), err(() => e.i64id(1.5)),
			].join(","));

			// General path (arity > 4, and non-numeric signatures).
			out.push("general=" + [
				err(() => e.f64x5(1, 2, 3, 4, 5n)), err(() => e.f64x5(big, 2, 3, 4, 5)),
				err(() => e.f64ext(1n, null)),
			].join(","));

			// Import return values.
			const viaImport = (fn, v) => { rets.v = v; return err(fn); };
			out.push("import=" + [
				viaImport(e.callF64, 1n), viaImport(e.callF32, 1n), viaImport(e.callI32, 1n),
				viaImport(e.callF64, big), viaImport(e.callI64, 1),
			].join(","));

			// WebAssembly.Global constructor and value setter.
			out.push("global=" + [
				err(() => new WebAssembly.Global({ value: "f64" }, 1n)),
				err(() => new WebAssembly.Global({ value: "f32" }, 1n)),
				err(() => new WebAssembly.Global({ value: "i32" }, 1n)),
				err(() => new WebAssembly.Global({ value: "i64" }, 1)),
				err(() => { new WebAssembly.Global({ value: "f64", mutable: true }, 0).value = 1n; }),
				err(() => { new WebAssembly.Global({ value: "i64", mutable: true }, 0n).value = 1; }),
			].join(","));

			// [EnforceRange] unsigned long arguments use ToNumber too.
			const mem = new WebAssembly.Memory({ initial: 1 });
			const tbl = new WebAssembly.Table({ element: "externref", initial: 1 });
			out.push("range=" + [
				err(() => new WebAssembly.Memory({ initial: 1n })),
				err(() => mem.grow(1n)),
				err(() => tbl.get(0n)),
				err(() => new WebAssembly.Table({ element: "funcref", initial: 1n })),
			].join(","));

			// Valid values still convert, with valueOf run exactly once.
			let calls = 0;
			const num = (v) => ({ valueOf() { calls++; return v; } });
			const vals = [
				e.f64id(num(1.5)), e.f32id(num(0.5)), e.i32id(num(7)), e.i64id(num(3n)),
				e.f64x5(num(1), num(2), num(3), num(4), num(5)), e.f64id("2.5"), e.i64id("9"),
				e.f64ext(num(4), null),
			];
			out.push("valid=" + vals.join(",") + ",calls=" + calls);
			return out.join("|");
		})()
	`)
	require.NoError(t, err)
	assert.Equal(t, "direct=TypeError,TypeError,TypeError,TypeError,TypeError,TypeError,TypeError,TypeError"+
		"|general=TypeError,TypeError,TypeError"+
		"|import=TypeError,TypeError,TypeError,TypeError,TypeError"+
		"|global=TypeError,TypeError,TypeError,TypeError,TypeError,TypeError"+
		"|range=TypeError,TypeError,TypeError,TypeError"+
		"|valid=1.5,0.5,7,3,15,2.5,9,4,calls=10", res)
}
