package webassembly_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/registry"
	"github.com/ironpark/qngg/typescript"
	"github.com/ironpark/qngg/webassembly"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWebAssemblyParallelAsyncCompileAndStreaming(t *testing.T) {
	t.Parallel()

	cache := qngg.NewMemoryCache()
	rt, err := qngg.New(
		qngg.WithLeakCheck(),
		qngg.WithCache(cache),
		webassembly.WithWebAssembly(),
	)
	require.NoError(t, err)
	defer func() { require.NoError(t, rt.Close()) }()

	m1 := watToBytes(t, `(module (func (export "f") (param i32) (result i32) local.get 0 i32.const 1 i32.add))`)
	m2 := watToBytes(t, `(module (func (export "f") (param i32) (result i32) local.get 0 i32.const 2 i32.mul))`)
	m3 := watToBytes(t, `(module (import "env" "k" (global i32)) (func (export "f") (param i32) (result i32) local.get 0 global.get 0 i32.add))`)

	require.NoError(t, rt.Set("m1", m1))
	require.NoError(t, rt.Set("m2", m2))
	require.NoError(t, rt.Set("m3", m3))

	res, err := rt.EvalAs[string](context.Background(), `
		// Parallel background Cranelift compilation via Promise.all.
		const [mod1, mod2, mod3] = await Promise.all([
			WebAssembly.compile(m1),
			WebAssembly.compile(m2),
			WebAssembly.compile(m3),
		]);
		const [i1, i2, i3] = await Promise.all([
			WebAssembly.instantiate(mod1),
			WebAssembly.instantiate(mod2),
			WebAssembly.instantiate(mod3, { env: { k: 100 } }),
		]);

		// compileStreaming with Promise<Response-like> using arrayBuffer().
		const sMod = await WebAssembly.compileStreaming(Promise.resolve({
			ok: true,
			status: 200,
			async arrayBuffer() { return m1; },
		}));
		const sInst1 = await WebAssembly.instantiate(sMod);

		// instantiateStreaming with Response-like using bytes().
		const { instance: sInst2 } = await WebAssembly.instantiateStreaming({
			ok: true,
			status: 200,
			async bytes() { return new Uint8Array(m3); },
		}, { env: { k: 50 } });

		// Streaming error cases must reject cleanly.
		let errNotOk = "";
		try {
			await WebAssembly.compileStreaming({ ok: false, status: 404, async arrayBuffer() { return m1; } });
		} catch (e) { errNotOk = e.name; }

		let errNoMethod = "";
		try {
			await WebAssembly.instantiateStreaming({ ok: true });
		} catch (e) { errNoMethod = e.name; }

		let errBadWasm = "";
		try {
			await WebAssembly.compileStreaming({ ok: true, async arrayBuffer() { return new Uint8Array([9, 9, 9]).buffer; } });
		} catch (e) { errBadWasm = e.name; }

		[
			i1.exports.f(10),
			i2.exports.f(10),
			i3.exports.f(10),
			sInst1.exports.f(41),
			sInst2.exports.f(7),
			errNotOk,
			errNoMethod,
			errBadWasm,
		].join("|");
	`, qngg.WithTopLevelAwait())
	require.NoError(t, err)
	assert.Equal(t, "11|20|110|42|57|TypeError|TypeError|CompileError", res)
}

func TestWebAssemblyOptInWASI(t *testing.T) {
	t.Parallel()

	// Real WASI module using fd_write(stdout), args_sizes_get, and environ_sizes_get.
	wasiWasm := watToBytes(t, `
		(module
			(import "wasi_snapshot_preview1" "fd_write"
				(func $fd_write (param i32 i32 i32 i32) (result i32)))
			(import "wasi_snapshot_preview1" "args_sizes_get"
				(func $args_sizes_get (param i32 i32) (result i32)))
			(import "wasi_snapshot_preview1" "environ_sizes_get"
				(func $environ_sizes_get (param i32 i32) (result i32)))
			(memory (export "memory") 1)
			(data (i32.const 64) "hello wasi\n")
			(func (export "greet") (result i32)
				;; iov = { buf: 64, len: 11 } at addr 0
				(i32.store (i32.const 0) (i32.const 64))
				(i32.store (i32.const 4) (i32.const 11))
				;; fd_write(1, 0, 1, 16) -> nwritten at addr 16
				(drop (call $fd_write (i32.const 1) (i32.const 0) (i32.const 1) (i32.const 16)))
				(i32.load (i32.const 16)))
			(func (export "counts") (result i32)
				;; args_sizes_get(32, 36), environ_sizes_get(40, 44) -> argc*100 + envc
				(drop (call $args_sizes_get (i32.const 32) (i32.const 36)))
				(drop (call $environ_sizes_get (i32.const 40) (i32.const 44)))
				(i32.add
					(i32.mul (i32.load (i32.const 32)) (i32.const 100))
					(i32.load (i32.const 40))))
		)
	`)

	// 1. Without WithWASI, wasi_snapshot_preview1 is NOT exposed (strict default sandbox).
	t.Run("disabled_by_default", func(t *testing.T) {
		t.Parallel()

		rt := newTestRuntime(t)
		require.NoError(t, rt.Set("wasiWasm", wasiWasm))

		errName, err := rt.EvalAs[string](context.Background(), `
			try {
				new WebAssembly.Instance(new WebAssembly.Module(wasiWasm));
				"noerr";
			} catch (e) {
				e.name;
			}
		`)
		require.NoError(t, err)
		assert.Equal(t, "TypeError", errName)
	})

	// 2. With WithWASI, fd_write/args/env work and explicit JS overrides still take precedence.
	t.Run("enabled_with_sandboxed_caps", func(t *testing.T) {
		t.Parallel()

		var stdout bytes.Buffer
		tmpDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "note.txt"), []byte("ok"), 0o600))

		rt, err := qngg.New(
			qngg.WithLeakCheck(),
			webassembly.WithWebAssembly(
				webassembly.WithWASI(
					webassembly.WithWASIStdout(&stdout),
					webassembly.WithWASIArgs("guest.wasm", "--mode=fast"),
					webassembly.WithWASIEnv("APP_ENV", "prod"),
					webassembly.WithWASIEnv("LANG", "ko"),
					webassembly.WithWASIDir(tmpDir, "/data", false),
				),
			),
		)
		require.NoError(t, err)
		defer func() { require.NoError(t, rt.Close()) }()

		require.NoError(t, rt.Set("wasiWasm", wasiWasm))

		res, err := rt.EvalAs[string](context.Background(), `
			const mod = new WebAssembly.Module(wasiWasm);
			const inst = new WebAssembly.Instance(mod);
			const written = inst.exports.greet();
			const counts = inst.exports.counts();

			// Explicit JS override for fd_write takes precedence over auto-WASI.
			let overridden = 0;
			const instMock = new WebAssembly.Instance(mod, {
				wasi_snapshot_preview1: {
					fd_write(fd, iovs, iovsLen, nwrittenPtr) {
						overridden = fd;
						new Int32Array(instMock.exports.memory.buffer)[nwrittenPtr / 4] = 99;
						return 0;
					},
				},
			});
			const mockWritten = instMock.exports.greet();
			[written, counts, overridden, mockWritten].join("|");
		`)
		require.NoError(t, err)
		assert.Equal(t, "11|202|1|99", res)
		assert.Equal(t, "hello wasi\n", stdout.String())
	})
}

func TestWebAssemblyESMRegistryAndTransform(t *testing.T) {
	t.Parallel()

	mathWasm := watToBytes(t, `
		(module
			(memory (export "memory") 1)
			(func (export "add") (param i32 i32) (result i32)
				local.get 0
				local.get 1
				i32.add)
			(func (export "add-two") (param i32) (result i32)
				local.get 0
				i32.const 2
				i32.add)
		)
	`)

	// Wasm module importing from a TypeScript module ("./bias.ts")!
	calcWasm := watToBytes(t, `
		(module
			(import "./bias.ts" "bias" (global $bias i32))
			(import "./bias.ts" "scale" (func $scale (param i32) (result i32)))
			(func (export "compute") (param i32) (result i32)
				local.get 0
				call $scale
				global.get $bias
				i32.add)
		)
	`)

	wasiGreetWasm := watToBytes(t, `
		(module
			(import "wasi_snapshot_preview1" "fd_write"
				(func $fd_write (param i32 i32 i32 i32) (result i32)))
			(memory (export "memory") 1)
			(data (i32.const 32) "esm-wasi!")
			(func (export "ping") (result i32)
				(i32.store (i32.const 0) (i32.const 32))
				(i32.store (i32.const 4) (i32.const 9))
				(drop (call $fd_write (i32.const 1) (i32.const 0) (i32.const 1) (i32.const 16)))
				(i32.load (i32.const 16)))
		)
	`)

	fsys := fstest.MapFS{
		"math.wasm": &fstest.MapFile{Data: mathWasm},
		"calc.wasm": &fstest.MapFile{Data: calcWasm},
		"wasi.wasm": &fstest.MapFile{Data: wasiGreetWasm},
		"bias.ts": &fstest.MapFile{Data: []byte(`
			export const bias: number = 10;
			export function scale(x: number): number { return x * 3; }
		`)},
		"app.ts": &fstest.MapFile{Data: []byte(`
			import { add, memory, "add-two" as addTwo } from "./math.wasm";
			import { compute } from "./calc.wasm";
			import { ping } from "./wasi.wasm";

			export function run(): string {
				const sum: number = add(20, 22);
				const plus2: number = addTwo(40);
				const computed: number = compute(5); // 5*3 + 10 = 25
				const wrote: number = ping();
				return [sum, plus2, computed, memory.buffer.byteLength, wrote].join("|");
			}
		`)},
		"cjs.js": &fstest.MapFile{Data: []byte(`
			const math = require("./math.wasm");
			module.exports = math.add(7, 8) + math["add-two"](10);
		`)},
	}

	// 1. Unified registry with ChainTransform(typescript.Transform) + WithWebAssembly(WithWASI).
	t.Run("registry_esm_ts_and_cjs", func(t *testing.T) {
		t.Parallel()

		var stdout bytes.Buffer

		reg := registry.New(
			registry.WithFS(fsys),
			registry.WithTransformer(webassembly.ChainTransform(typescript.Transform)),
		)

		rt, err := qngg.New(
			qngg.WithLeakCheck(),
			webassembly.WithWebAssembly(
				webassembly.WithWASI(webassembly.WithWASIStdout(&stdout)),
			),
			registry.WithRegistry(reg),
		)
		require.NoError(t, err)
		defer func() { require.NoError(t, rt.Close()) }()

		esmRes, err := rt.EvalAs[string](context.Background(), `
			import { run } from "./app.ts";
			export default run();
		`, qngg.WithModule())
		require.NoError(t, err)
		assert.Equal(t, "42|42|25|65536|9", esmRes)
		assert.Equal(t, "esm-wasi!", stdout.String())

		cjsRes, err := rt.EvalAs[int32](context.Background(), `require("./cjs.js")`)
		require.NoError(t, err)
		assert.Equal(t, int32(27), cjsRes)
	})

	// 2. Standalone qngg.WithDir + qngg.WithTransform(webassembly.Transform) without registry.
	t.Run("standalone_qngg_transform", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "math.wasm"), mathWasm, 0o600))

		rt, err := qngg.New(
			qngg.WithLeakCheck(),
			qngg.WithDir(dir),
			qngg.WithTransform(webassembly.Transform),
			webassembly.WithWebAssembly(),
		)
		require.NoError(t, err)
		defer func() { require.NoError(t, rt.Close()) }()

		sum, err := rt.EvalAs[int32](context.Background(), `
			import { add } from "/math.wasm";
			export default add(100, 23);
		`, qngg.WithModule())
		require.NoError(t, err)
		assert.Equal(t, int32(123), sum)
	})

	// 3. Invalid .wasm file returns clear validation error from Transform.
	t.Run("invalid_wasm_transform_error", func(t *testing.T) {
		t.Parallel()

		_, err := webassembly.Transform("broken.wasm", "\x00\x01\x02")
		require.Error(t, err)
		assert.True(t, webassembly.IsWasm("FOO.WASM"))
		assert.False(t, webassembly.IsWasm("foo.js"))
	})
}
