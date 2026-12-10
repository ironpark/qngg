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
