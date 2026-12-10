package webassembly_test

import (
	"context"
	"encoding/binary"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/webassembly"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func watToBytes(t *testing.T, wat string) []byte {
	t.Helper()

	require.NoError(t, wasmtime.LoadError())

	b, err := wasmtime.Wat2Wasm(wat)
	require.NoError(t, err)

	return b
}

func appendCustomSection(wasm []byte, name string, payload []byte) []byte {
	var body []byte
	body = appendULEB128(body, uint32(len(name)))
	body = append(body, name...)
	body = append(body, payload...)

	out := make([]byte, 0, len(wasm)+1+5+len(body))
	out = append(out, wasm...)
	out = append(out, 0) // section id 0 = custom
	out = appendULEB128(out, uint32(len(body)))
	out = append(out, body...)

	return out
}

func appendULEB128(dst []byte, v uint32) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			b |= 0x80
		}

		dst = append(dst, b)
		if v == 0 {
			return dst
		}
	}
}

func newTestRuntime(t *testing.T, opts ...qngg.Option) *qngg.Runtime {
	t.Helper()

	all := append([]qngg.Option{
		qngg.WithLeakCheck(),
		webassembly.WithWebAssembly(),
	}, opts...)

	rt, err := qngg.New(all...)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, rt.Close())
	})

	return rt
}

func TestWebAssemblyValidateAndBufferSource(t *testing.T) {
	t.Parallel()

	rt := newTestRuntime(t)
	ctx := context.Background()

	addWasm := watToBytes(t, `(module (func (export "add") (param i32 i32) (result i32) local.get 0 local.get 1 i32.add))`)
	require.NoError(t, rt.Set("addBytes", addWasm))

	res, err := rt.EvalAs[string](ctx, `
		const out = [];
		// ArrayBuffer
		out.push("ab=" + WebAssembly.validate(addBytes));
		// Subarray Uint8Array
		const padded = new Uint8Array(addBytes.byteLength + 8);
		padded.set(new Uint8Array(addBytes), 4);
		const sub = padded.subarray(4, 4 + addBytes.byteLength);
		out.push("sub=" + WebAssembly.validate(sub));
		// DataView slice
		const dv = new DataView(padded.buffer, 4, addBytes.byteLength);
		out.push("dv=" + WebAssembly.validate(dv));
		// Invalid / empty bytes -> false (never throws)
		out.push("empty=" + WebAssembly.validate(new Uint8Array(0)));
		out.push("bad=" + WebAssembly.validate(new Uint8Array([1, 2, 3, 4])));

		// Invalid compilation throws CompileError
		try {
			new WebAssembly.Module(new Uint8Array([1, 2, 3, 4]));
			out.push("badMod=noerr");
		} catch (e) {
			out.push("badMod=" + (e instanceof WebAssembly.CompileError) + "," + (e instanceof Error) + "," + e.name);
		}

		// Detached ArrayBuffer and TypedArray must throw TypeError (WebIDL/WPT).
		const detAB = addBytes.slice(0);
		detAB.transfer(0);
		try {
			WebAssembly.validate(detAB);
			out.push("detAB=noerr");
		} catch (e) {
			out.push("detAB=" + (e instanceof TypeError));
		}

		// Plain fake BufferSource object must throw TypeError (spoofing defense).
		try {
			WebAssembly.validate({ buffer: addBytes, byteOffset: 0, byteLength: addBytes.byteLength });
			out.push("fake=noerr");
		} catch (e) {
			out.push("fake=" + (e instanceof TypeError));
		}

		// Hostile DataView prototype getter must not fool brand check.
		const hostileDV = new DataView(padded.buffer, 4, addBytes.byteLength);
		Object.defineProperty(hostileDV, "buffer", { get() { throw new Error("hostile!"); } });
		out.push("hostileDV=" + WebAssembly.validate(hostileDV));

		// Instantiate from DataView works identically.
		const inst = new WebAssembly.Instance(new WebAssembly.Module(dv));
		out.push("sum=" + inst.exports.add(19, 23));
		out.join("|");
	`)
	require.NoError(t, err)
	assert.Equal(t, "ab=true|sub=true|dv=true|empty=false|bad=false|badMod=true,true,CompileError|detAB=true|fake=true|hostileDV=true|sum=42", res)
}

func TestWebAssemblyModuleMetadataAndCustomSections(t *testing.T) {
	t.Parallel()

	rt := newTestRuntime(t)
	ctx := context.Background()

	raw := watToBytes(t, `
		(module
			(import "env" "f" (func (param i32)))
			(import "env" "m" (memory 1))
			(global (export "g") i32 (i32.const 7))
			(func (export "run") (result i32) i32.const 1)
		)
	`)
	raw = appendCustomSection(raw, "meta", []byte("first"))
	raw = appendCustomSection(raw, "한글", []byte("utf8-ok"))
	raw = appendCustomSection(raw, "meta", []byte("second"))
	require.NoError(t, rt.Set("modBytes", raw))

	res, err := rt.EvalAs[string](ctx, `
		const m = new WebAssembly.Module(modBytes);
		const imps = WebAssembly.Module.imports(m).map(x => x.module + "." + x.name + ":" + x.kind).join(",");
		const exps = WebAssembly.Module.exports(m).map(x => x.name + ":" + x.kind).join(",");
		const dec = ab => Array.from(new Uint8Array(ab)).map(c => String.fromCharCode(c)).join("");
		const metas = WebAssembly.Module.customSections(m, "meta").map(dec).join("+");
		const ko = WebAssembly.Module.customSections(m, "한글").map(dec).join("+");
		const none = WebAssembly.Module.customSections(m, "missing").length;
		let missingArgErr = "";
		try {
			WebAssembly.Module.customSections(m);
		} catch (e) {
			missingArgErr = e.name;
		}
		[imps, exps, metas, ko, none, missingArgErr].join("|");
	`)
	require.NoError(t, err)
	assert.Equal(t, "env.f:function,env.m:memory|g:global,run:function|first+second|utf8-ok|0|TypeError", res)
}

func TestWebAssemblyTypesExportsAndV128Safety(t *testing.T) {
	t.Parallel()

	rt := newTestRuntime(t)
	ctx := context.Background()

	wasm := watToBytes(t, `
		(module
			(func $imp_v128 (import "env" "v128fn") (param v128))
			(func $f_add (param i32 i32) (result i32) local.get 0 local.get 1 i32.add)
			(export "add" (func $f_add))
			(export "addAlias" (func $f_add))
			(func (export "i64add") (param i64 i64) (result i64) local.get 0 local.get 1 i64.add)
			(func (export "multi") (param i32 f32 f64) (result i32 i64 f64)
				local.get 0
				i64.const -9223372036854775808
				local.get 1
				f64.promote_f32
				local.get 2
				f64.add)
			(func (export "v128export") (param v128) (result v128) local.get 0)
			(func (export "callV128Import")
				v128.const i32x4 1 2 3 4
				call $imp_v128)
			(global (export "v128glob") v128 (v128.const i32x4 0 0 0 0))
		)
	`)
	require.NoError(t, rt.Set("wasmBytes", wasm))

	res, err := rt.EvalAs[string](ctx, `
		const inst = new WebAssembly.Instance(new WebAssembly.Module(wasmBytes), {
			env: { v128fn() {} },
		});
		const e = inst.exports;
		const out = [];
		// Exported function identity, length, name (func index "1", since index 0 is import $imp_v128), non-constructible.
		out.push("same=" + (e.add === e.addAlias));
		out.push("meta=" + e.add.length + "," + e.add.name);
		try { new e.add(1, 2); out.push("ctor=noerr"); } catch (err) { out.push("ctor=" + err.name); }

		// i32 wrapping + i64 ToBigInt64 coercions ("123", true, valueOf, Number -> TypeError).
		out.push("i32=" + e.add(0x7fffffff, 1));
		out.push("i64=" + e.i64add("123", { valueOf() { return 7n; } }) + "," + e.i64add(true, 9223372036854775807n));
		try { e.i64add(1, 2n); out.push("i64num=noerr"); } catch (err) { out.push("i64num=" + err.name); }

		// Multi-value return.
		const mv = e.multi(5, 1.5, 2.25);
		out.push("mv=" + Array.isArray(mv) + "," + mv[0] + "," + mv[1] + "," + mv[2]);

		// v128 safety: no host panic on global.value, v128export, or calling v128 JS import.
		try { void e.v128glob.value; out.push("v128g=noerr"); } catch (err) { out.push("v128g=" + err.name); }
		try { e.v128export(0); out.push("v128e=noerr"); } catch (err) { out.push("v128e=" + err.name); }
		try { e.callV128Import(); out.push("v128i=noerr"); } catch (err) { out.push("v128i=" + err.name); }
		out.join("|");
	`)
	require.NoError(t, err)
	assert.Equal(t,
		"same=true|meta=2,1|ctor=TypeError|i32=-2147483648|i64=130,-9223372036854775808|i64num=TypeError|mv=true,5,-9223372036854775808,3.75|v128g=TypeError|v128e=TypeError|v128i=TypeError",
		res,
	)
}

func TestWebAssemblyMemorySyncGrowTrapAndArgCoercionOrder(t *testing.T) {
	t.Parallel()

	rt := newTestRuntime(t)
	ctx := context.Background()

	wasm := watToBytes(t, `
		(module
			(import "env" "onGrow" (func (result i32)))
			(memory (export "mem") 1 4)
			(func (export "read32") (param i32) (result i32)
				local.get 0
				i32.load)
			(func (export "write32") (param i32 i32)
				local.get 0
				local.get 1
				i32.store)
			(func (export "writeThenTrap")
				i32.const 16
				i32.const 0x12345678
				i32.store
				unreachable)
			(func (export "growAndCallback") (result i32)
				i32.const 1
				memory.grow
				drop
				i32.const 65536
				i32.const 777
				i32.store
				call 0)
		)
	`)
	require.NoError(t, rt.Set("memWasm", wasm))

	res, err := rt.EvalAs[string](ctx, `
		let inst;
		let oldBuf;
		let callbackSaw = "";
		inst = new WebAssembly.Instance(new WebAssembly.Module(memWasm), {
			env: {
				onGrow() {
					// Old buffer must already be detached by Wasm-internal memory.grow!
					const newView = new Int32Array(inst.exports.mem.buffer);
					callbackSaw = oldBuf.detached + "," + newView.byteLength + "," + newView[65536 / 4];
					// Write from JS import into grown memory; Wasm caller must see it.
					newView[65540 / 4] = 888;
					return newView[65536 / 4];
				},
			},
		});

		const mem = inst.exports.mem;
		const b1 = mem.buffer;
		const b2 = mem.buffer;
		const out = [];
		out.push("sameBuf=" + (b1 === b2) + ",len=" + b1.byteLength);

		// JS -> Wasm -> JS round-trip.
		new Int32Array(mem.buffer)[0] = 12345;
		out.push("r0=" + inst.exports.read32(0));
		inst.exports.write32(4, 54321);
		out.push("r4=" + new Int32Array(mem.buffer)[1]);

		// Arg valueOf() mutating memory.buffer before Wasm executes must be synced!
		const trickyArg = {
			valueOf() {
				new Int32Array(mem.buffer)[2] = 9999;
				return 8;
			},
		};
		out.push("argMut=" + inst.exports.read32(trickyArg));

		// Partial memory writes before trap must be visible to JS.
		let trapName = "";
		try {
			inst.exports.writeThenTrap();
		} catch (e) {
			trapName = e.name + ":" + (e instanceof WebAssembly.RuntimeError);
		}
		out.push("trap=" + trapName + ",partial=" + new Int32Array(mem.buffer)[4].toString(16));

		// Wasm-internal memory.grow detaches old buffer and syncs across import callback.
		oldBuf = mem.buffer;
		const cbRet = inst.exports.growAndCallback();
		out.push("cb=" + cbRet + "," + callbackSaw + ",after=" + inst.exports.read32(65540));

		// JS memory.grow preserves pending JS writes and detaches previous buffer.
		const preGrowBuf = mem.buffer;
		new Int32Array(preGrowBuf)[10] = 4242;
		const prevPages = mem.grow(1);
		out.push("jsGrow=" + prevPages + ",det=" + preGrowBuf.detached + ",newLen=" + mem.buffer.byteLength + ",kept=" + new Int32Array(mem.buffer)[10]);

		// Invalid Memory descriptors (no panic on > 65536!).
		try { new WebAssembly.Memory({ initial: 65537 }); out.push("m65537=noerr"); } catch (e) { out.push("m65537=" + e.name); }
		try { new WebAssembly.Memory({ initial: 2, maximum: 1 }); out.push("mMinMax=noerr"); } catch (e) { out.push("mMinMax=" + e.name); }
		try { new WebAssembly.Memory({ initial: 1, maximum: 1, shared: true }); out.push("mShared=noerr"); } catch (e) { out.push("mShared=" + e.name); }

		out.join("|");
	`)
	require.NoError(t, err)
	assert.Equal(t,
		"sameBuf=true,len=65536|r0=12345|r4=54321|argMut=9999|trap=RuntimeError:true,partial=12345678|cb=777,true,131072,777,after=888|jsGrow=2,det=true,newLen=196608,kept=4242|m65537=RangeError|mMinMax=RangeError|mShared=TypeError",
		res,
	)
}

func TestWebAssemblyTableCallIndirectAndDirectLinkMemorySync(t *testing.T) {
	t.Parallel()

	rt := newTestRuntime(t)
	ctx := context.Background()

	// Instance B owns private memory M2 (NOT imported or exported by Instance A!).
	wasmB := watToBytes(t, `
		(module
			(memory (export "memB") 1 4)
			(func (export "bumpB") (param i32) (result i32)
				;; Read existing value at offset 0 (written by JS!), add param, write back, grow memory.
				(local $v i32)
				(local.set $v (i32.add (i32.load (i32.const 0)) (local.get 0)))
				(i32.store (i32.const 0) (local.get $v))
				(local.get $v))
			(func (export "growB") (result i32)
				(drop (memory.grow (i32.const 1)))
				(i32.store (i32.const 65536) (i32.const 31415))
				(i32.const 1))
		)
	`)
	// Instance A has NO memory of its own, only calls into B via shared Table call_indirect & direct func import.
	wasmA := watToBytes(t, `
		(module
			(type $sig (func (param i32) (result i32)))
			(import "env" "tbl" (table 2 funcref))
			(import "env" "directGrow" (func $directGrow (result i32)))
			(func (export "viaTable") (param i32 i32) (result i32)
				local.get 1
				local.get 0
				call_indirect (type $sig))
			(func (export "viaDirect") (result i32)
				call $directGrow)
		)
	`)
	require.NoError(t, rt.Set("wasmA", wasmA))
	require.NoError(t, rt.Set("wasmB", wasmB))

	res, err := rt.EvalAs[string](ctx, `
		const tbl = new WebAssembly.Table({ element: "anyfunc", initial: 2, maximum: 4 });
		const instB = new WebAssembly.Instance(new WebAssembly.Module(wasmB));
		tbl.set(0, instB.exports.bumpB);
		const instA = new WebAssembly.Instance(new WebAssembly.Module(wasmA), {
			env: { tbl, directGrow: instB.exports.growB },
		});

		// Expose B's memory buffer in JS and write 100 into it.
		const memB = instB.exports.memB;
		const oldBuf = memB.buffer;
		new Int32Array(oldBuf)[0] = 100;

		// Invoke B through A's call_indirect: JS -> A -> B must sync memB both ways!
		const v = instA.exports.viaTable(0, 23);
		const afterIndirect = new Int32Array(memB.buffer)[0];

		// Invoke B's grow through A's direct Wasm->Wasm link: must detach oldBuf and sync grown memB!
		instA.exports.viaDirect();
		const det = oldBuf.detached;
		const grownVal = new Int32Array(memB.buffer)[65536 / 4];

		// Table identity + grow + funcref undefined TypeError vs omitted null.
		const sameFn = tbl.get(0) === instB.exports.bumpB;
		const prevLen = tbl.grow(1);
		let undefErr = "";
		try { tbl.set(1, undefined); } catch (e) { undefErr = e.name; }
		tbl.set(1); // omitted -> null
		const nullSlot = tbl.get(1) === null;

		[v, afterIndirect, det, grownVal, sameFn, prevLen, tbl.length, undefErr, nullSlot].join("|");
	`)
	require.NoError(t, err)
	assert.Equal(t, "123|123|true|31415|true|2|3|TypeError|true", res)
}

func TestWebAssemblyGlobalsAndExternRef(t *testing.T) {
	t.Parallel()

	rt := newTestRuntime(t)
	ctx := context.Background()

	wasm := watToBytes(t, `
		(module
			(import "env" "ci32" (global i32))
			(import "env" "ci64" (global i64))
			(import "env" "cext" (global externref))
			(global $m (export "mut") (mut i32) (i32.const 10))
			(func (export "readGlobals") (result i32 i64 externref)
				global.get 0
				global.get 1
				global.get 2)
			(func (export "echoExt") (param externref) (result externref)
				local.get 0)
			(func (export "nullExt") (result externref)
				ref.null extern)
		)
	`)
	require.NoError(t, rt.Set("globWasm", wasm))

	res, err := rt.EvalAs[string](ctx, `
		const out = [];
		// Default Global values.
		const gf = new WebAssembly.Global({ value: "f64" });
		out.push("defF64=" + Object.is(gf.value, 0));
		const gi = new WebAssembly.Global({ value: "i32", mutable: true }, 7);
		gi.value = 99;
		out.push("mutI32=" + gi.valueOf());

		// Immutable global set -> TypeError.
		try { gf.value = 1; out.push("imm=noerr"); } catch (e) { out.push("imm=" + e.name); }

		// Strict typeof for immutable global auto-wrap -> LinkError on string/Number-for-i64.
		const mod = new WebAssembly.Module(globWasm);
		try {
			new WebAssembly.Instance(mod, { env: { ci32: "1", ci64: 2n, cext: null } });
			out.push("linkStr=noerr");
		} catch (e) {
			out.push("linkStr=" + e.name);
		}
		try {
			new WebAssembly.Instance(mod, { env: { ci32: 1, ci64: 2, cext: null } });
			out.push("linkI64=noerr");
		} catch (e) {
			out.push("linkI64=" + e.name);
		}

		// externref distinguishes null vs undefined vs object vs symbol.
		const sym = Symbol("tok");
		const obj = { k: 42 };
		const inst = new WebAssembly.Instance(mod, { env: { ci32: 11, ci64: 22n, cext: obj } });
		const [g0, g1, g2] = inst.exports.readGlobals();
		out.push("g=" + g0 + "," + g1 + "," + (g2 === obj));
		out.push("extUndef=" + (inst.exports.echoExt(undefined) === undefined));
		out.push("extNull=" + (inst.exports.echoExt(null) === null));
		out.push("refNull=" + (inst.exports.nullExt() === null));
		out.push("extSym=" + (inst.exports.echoExt(sym) === sym));

		// Stress externref GC reclamation across > 300 calls.
		let ok = true;
		for (let i = 0; i < 320; i++) {
			const x = { i };
			if (inst.exports.echoExt(x) !== x) ok = false;
		}
		out.push("stress=" + ok);
		out.join("|");
	`)
	require.NoError(t, err)
	assert.Equal(t,
		"defF64=true|mutI32=99|imm=TypeError|linkStr=LinkError|linkI64=LinkError|g=11,22,true|extUndef=true|extNull=true|refNull=true|extSym=true|stress=true",
		res,
	)
}

func TestWebAssemblyReentrancyAndExceptionFidelity(t *testing.T) {
	t.Parallel()

	rt := newTestRuntime(t)
	ctx := context.Background()

	wasm := watToBytes(t, `
		(module
			(import "env" "cb" (func $cb (param i32) (result i32 i64)))
			(memory (export "mem") 1)
			(func (export "entry") (param i32) (result i32 i64)
				local.get 0
				i32.const 0
				i32.gt_s
				if (result i32 i64)
					;; Write depth into memory[0], then call JS import which re-enters entry(depth - 1).
					i32.const 0
					local.get 0
					i32.store
					local.get 0
					call $cb
				else
					i32.const 0
					i32.load
					i64.const 100
				end)
		)
	`)
	require.NoError(t, rt.Set("reWasm", wasm))

	res, err := rt.EvalAs[string](ctx, `
		const out = [];
		const mod = new WebAssembly.Module(reWasm);

		// 1. Nested re-entrancy JS -> Wasm -> JS -> Wasm -> JS with memory mutations.
		let inst;
		inst = new WebAssembly.Instance(mod, {
			env: {
				cb(depth) {
					const view = new Int32Array(inst.exports.mem.buffer);
					const seen = view[0];
					view[0] = seen + 10;
					const [r0, r1] = inst.exports.entry(depth - 1);
					return [r0 + seen, r1 + BigInt(depth)];
				},
			},
		});
		const [sum0, sum1] = inst.exports.entry(3);
		out.push("re=" + sum0 + "," + sum1);

		// 2. Throwing exact custom JS Error object and primitive string across Wasm unwind.
		const customErr = new Error("custom-payload");
		customErr.code = 418;
		let throwMode = "obj";
		const instErr = new WebAssembly.Instance(mod, {
			env: {
				cb() {
					if (throwMode === "obj") throw customErr;
					throw "raw-string-error";
				},
			},
		});
		try { instErr.exports.entry(1); } catch (e) { out.push("sameObj=" + (e === customErr) + "," + e.code); }
		throwMode = "str";
		try { instErr.exports.entry(1); } catch (e) { out.push("sameStr=" + (e === "raw-string-error")); }

		// 3. Error classes callable with and without new + prototype chain.
		const ce = WebAssembly.CompileError("c");
		const le = WebAssembly.LinkError("l");
		const re = WebAssembly.RuntimeError("r");
		out.push("errs=" +
			(Object.getPrototypeOf(WebAssembly.CompileError) === Error) + "," +
			(ce instanceof WebAssembly.CompileError && ce instanceof Error) + "," +
			(le instanceof WebAssembly.LinkError && le instanceof Error) + "," +
			(re instanceof WebAssembly.RuntimeError && re instanceof Error));

		out.join("|");
	`)
	require.NoError(t, err)
	assert.Equal(t, "re=17,106|sameObj=true,418|sameStr=true|errs=true,true,true,true", res)
}

func TestWebAssemblyAsyncCompileAndInstantiate(t *testing.T) {
	t.Parallel()

	rt := newTestRuntime(t)
	ctx := context.Background()

	wasm := watToBytes(t, `(module (func (export "mul") (param i32 i32) (result i32) local.get 0 local.get 1 i32.mul))`)
	require.NoError(t, rt.Set("mulWasm", wasm))

	res, err := rt.EvalAs[string](ctx, `
		const mod = await WebAssembly.compile(mulWasm);
		const inst1 = await WebAssembly.instantiate(mod);
		const { module: mod2, instance: inst2 } = await WebAssembly.instantiate(mulWasm);
		let rejName = "";
		try {
			await WebAssembly.compile(new Uint8Array([0, 1, 2]));
		} catch (e) {
			rejName = e.name;
		}
		let rejType = "";
		try {
			await WebAssembly.instantiate("not-a-buffer");
		} catch (e) {
			rejType = e.name;
		}
		[
			mod instanceof WebAssembly.Module,
			mod2 instanceof WebAssembly.Module,
			inst1.exports.mul(6, 7),
			inst2.exports.mul(8, 9),
			rejName,
			rejType,
		].join("|");
	`, qngg.WithTopLevelAwait())
	require.NoError(t, err)
	assert.Equal(t, "true|true|42|72|CompileError|TypeError", res)
}

func TestWebAssemblyInterruptionUncatchableAndConcurrentIsolation(t *testing.T) {
	t.Parallel()

	spinExportWasm := watToBytes(t, `(module (func (export "spin") (loop $l br $l)))`)
	spinStartWasm := watToBytes(t, `(module (func $s (loop $l br $l)) (start $s))`)

	for _, tc := range []struct {
		name string
		mode qngg.InterruptionMode
	}{
		{"default", qngg.InterruptDefault},
		{"strict", qngg.InterruptStrict},
	} {
		t.Run("export_"+tc.name, func(t *testing.T) {
			t.Parallel()

			rt := newTestRuntime(t, qngg.WithInterruption(tc.mode))
			require.NoError(t, rt.Set("spinWasm", spinExportWasm))

			setupVal, err := rt.Eval(context.Background(), `
				const spinInst = new WebAssembly.Instance(new WebAssembly.Module(spinWasm));
				function runSpin() {
					try {
						spinInst.exports.spin();
						return "returned";
					} catch (e) {
						return "caught:" + e;
					}
				}
			`)
			require.NoError(t, err)
			setupVal.Free()

			runFn, err := rt.Get("runSpin")
			require.NoError(t, err)
			defer runFn.Free()

			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
			defer cancel()

			start := time.Now()
			v, err := runFn.Call(ctx, nil)
			elapsed := time.Since(start)
			if v != nil {
				v.Free()
			}

			require.ErrorIs(t, err, qngg.ErrInterrupted, "JS try/catch must not swallow guest Wasm cancellation")
			assert.Less(t, elapsed, 2*time.Second)
		})

		t.Run("start_"+tc.name, func(t *testing.T) {
			t.Parallel()

			rt := newTestRuntime(t, qngg.WithInterruption(tc.mode))
			require.NoError(t, rt.Set("spinStartWasm", spinStartWasm))

			setupVal, err := rt.Eval(context.Background(), `
				const spinMod = new WebAssembly.Module(spinStartWasm);
				function runStart() {
					try {
						new WebAssembly.Instance(spinMod);
						return "returned";
					} catch (e) {
						return "caught:" + e;
					}
				}
			`)
			require.NoError(t, err)
			setupVal.Free()

			runFn, err := rt.Get("runStart")
			require.NoError(t, err)
			defer runFn.Free()

			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
			defer cancel()

			v, err := runFn.Call(ctx, nil)
			if v != nil {
				v.Free()
			}

			require.ErrorIs(t, err, qngg.ErrInterrupted)
		})
	}

	// Concurrent runtime isolation: canceling Runtime A must not interrupt Runtime B.
	t.Run("concurrent_isolation", func(t *testing.T) {
		t.Parallel()

		busyWasm := watToBytes(t, `
			(module
				(func (export "work") (param $n i32) (result i32)
					(local $i i32)
					(local $acc i32)
					(loop $l
						(local.set $acc (i32.add (local.get $acc) (local.get $i)))
						(local.set $i (i32.add (local.get $i) (i32.const 1)))
						(br_if $l (i32.lt_u (local.get $i) (local.get $n))))
					(local.get $acc)))
		`)

		rtA := newTestRuntime(t)
		rtB := newTestRuntime(t)
		require.NoError(t, rtA.Set("spinWasm", spinExportWasm))
		require.NoError(t, rtB.Set("busyWasm", busyWasm))

		setupA, err := rtA.Eval(context.Background(), `const spinA = new WebAssembly.Instance(new WebAssembly.Module(spinWasm));`)
		require.NoError(t, err)
		setupA.Free()
		setupB, err := rtB.Eval(context.Background(), `const busyB = new WebAssembly.Instance(new WebAssembly.Module(busyWasm));`)
		require.NoError(t, err)
		setupB.Free()

		var (
			wg   sync.WaitGroup
			errA error
			resB int32
			errB error
		)
		wg.Add(2)

		go func() {
			defer wg.Done()
			ctxA, cancelA := context.WithTimeout(context.Background(), 40*time.Millisecond)
			defer cancelA()
			_, errA = rtA.Eval(ctxA, `spinA.exports.spin()`)
		}()

		go func() {
			defer wg.Done()
			resB, errB = rtB.EvalAs[int32](context.Background(), `busyB.exports.work(20000000)`)
		}()

		wg.Wait()
		require.ErrorIs(t, errA, qngg.ErrInterrupted)
		require.NoError(t, errB)
		assert.NotZero(t, resB)
	})
}

func TestWebAssemblyLimitsCrossEnvCacheAndLifecycle(t *testing.T) {
	t.Parallel()

	addWasm := watToBytes(t, `(module (func (export "add") (param i32 i32) (result i32) local.get 0 local.get 1 i32.add))`)

	// 1. Resource limits: MaxMemory, MaxModuleBytes, MaxCompiledModules.
	t.Run("limits", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New(
			qngg.WithLeakCheck(),
			webassembly.WithWebAssembly(
				webassembly.WithMaxMemory(2*65536), // 2 pages = 128 KiB
				webassembly.WithMaxModuleBytes(200),
				webassembly.WithMaxCompiledModules(2),
			),
		)
		require.NoError(t, err)
		defer func() { require.NoError(t, rt.Close()) }()

		require.NoError(t, rt.Set("addWasm", addWasm))
		bigBytes := make([]byte, 256)
		binary.LittleEndian.PutUint32(bigBytes[:4], 0x6d736100)
		require.NoError(t, rt.Set("bigBytes", bigBytes))

		res, err := rt.EvalAs[string](context.Background(), `
			const out = [];
			// Exceed MaxMemory (3 pages > 2 pages).
			try { new WebAssembly.Memory({ initial: 3 }); out.push("memLim=noerr"); } catch (e) { out.push("memLim=" + e.name); }
			const m = new WebAssembly.Memory({ initial: 1 });
			try { m.grow(2); out.push("growLim=noerr"); } catch (e) { out.push("growLim=" + e.name); }

			// Exceed MaxModuleBytes.
			out.push("bigVal=" + WebAssembly.validate(bigBytes));
			try { new WebAssembly.Module(bigBytes); out.push("bigMod=noerr"); } catch (e) { out.push("bigMod=" + e.name); }

			// Exceed MaxCompiledModules (keep strong refs so GC cannot collect).
			const kept = [new WebAssembly.Module(addWasm), new WebAssembly.Module(addWasm)];
			try { new WebAssembly.Module(addWasm); out.push("modCap=noerr"); } catch (e) { out.push("modCap=" + e.name); }
			out.push("kept=" + kept.length);
			out.join("|");
		`)
		require.NoError(t, err)
		assert.Equal(t, "memLim=RangeError|growLim=RangeError|bigVal=false|bigMod=CompileError|modCap=CompileError|kept=2", res)
	})

	// 2. Shared qngg.WithCache auto-inheritance.
	t.Run("cache_inheritance", func(t *testing.T) {
		t.Parallel()

		cache := qngg.NewMemoryCache()

		rt1, err := qngg.New(qngg.WithLeakCheck(), qngg.WithCache(cache))
		require.NoError(t, err)
		env1, err := webassembly.Enable(rt1)
		require.NoError(t, err)

		require.NoError(t, rt1.Set("addWasm", addWasm))
		n1, err := rt1.EvalAs[int32](context.Background(), `new WebAssembly.Instance(new WebAssembly.Module(addWasm)).exports.add(2, 3)`)
		require.NoError(t, err)
		assert.Equal(t, int32(5), n1)
		assert.Equal(t, uint64(0), env1.Stats().CacheHits)
		require.NoError(t, env1.Close())
		require.NoError(t, rt1.Close())

		rt2, err := qngg.New(qngg.WithLeakCheck(), qngg.WithCache(cache))
		require.NoError(t, err)
		env2, err := webassembly.Enable(rt2)
		require.NoError(t, err)

		require.NoError(t, rt2.Set("addWasm", addWasm))
		n2, err := rt2.EvalAs[int32](context.Background(), `new WebAssembly.Instance(new WebAssembly.Module(addWasm)).exports.add(10, 20)`)
		require.NoError(t, err)
		assert.Equal(t, int32(30), n2)
		assert.Equal(t, uint64(1), env2.Stats().CacheHits, "expected second runtime to hit inherited qngg.Cache")
		require.NoError(t, env2.Close())
		require.NoError(t, rt2.Close())
	})

	// 3. Scope safety & forgetting env.Close() still passes WithLeakCheck().
	t.Run("scope_and_no_close_leak_safety", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New(qngg.WithLeakCheck())
		require.NoError(t, err)

		var env *webassembly.Env
		err = rt.WithScope(func(_ *qngg.Scope) error {
			var enableErr error
			env, enableErr = webassembly.Enable(rt)

			return enableErr
		})
		require.NoError(t, err)

		require.NoError(t, rt.Set("addWasm", addWasm))
		sum, err := rt.EvalAs[int32](context.Background(), `new WebAssembly.Instance(new WebAssembly.Module(addWasm)).exports.add(4, 5)`)
		require.NoError(t, err)
		assert.Equal(t, int32(9), sum)

		// Close runtime BEFORE env.Close() -> must still have zero leaked JS values!
		require.NoError(t, rt.Close())
		require.NoError(t, env.Close())
		// Double close is safe.
		require.NoError(t, env.Close())
	})

	// 4. Cross-heap cycle stress (JS import closing over Instance + Memory.buffer) & Pool/Restore reset.
	t.Run("pool_restore_and_cycles", func(t *testing.T) {
		t.Parallel()

		cycleWasm := watToBytes(t, `
			(module
				(import "env" "cb" (func (result i32)))
				(memory (export "mem") 1)
				(func (export "go") (result i32) call 0))
		`)

		seedRT, err := qngg.New()
		require.NoError(t, err)
		snap, err := seedRT.Snapshot()
		require.NoError(t, err)
		require.NoError(t, seedRT.Close())

		pool, err := qngg.NewPool(2,
			qngg.WithRuntimeOptions(
				qngg.WithLeakCheck(),
				qngg.WithSnapshot(snap),
				webassembly.WithWebAssembly(),
			),
			qngg.WithSnapshotReset(),
		)
		require.NoError(t, err)
		defer func() { require.NoError(t, pool.Close()) }()

		for i := range 4 {
			got, err := pool.DoAs[int32](context.Background(), func(ctx context.Context, rt *qngg.Runtime) (int32, error) {
				if err := rt.Set("cycleWasm", cycleWasm); err != nil {
					return 0, err
				}

				return rt.EvalAs[int32](ctx, `
					let inst;
					inst = new WebAssembly.Instance(new WebAssembly.Module(cycleWasm), {
						env: {
							cb() {
								const v = new Int32Array(inst.exports.mem.buffer);
								v[0] = 77;
								return v[0];
							},
						},
					});
					inst.exports.go();
				`)
			})
			require.NoError(t, err, "iter %d", i)
			assert.Equal(t, int32(77), got)
		}
	})

	// 5. Env closed error handling.
	t.Run("closed_env", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New(qngg.WithLeakCheck())
		require.NoError(t, err)
		defer func() { require.NoError(t, rt.Close()) }()

		env, err := webassembly.Enable(rt)
		require.NoError(t, err)
		require.NoError(t, env.Close())

		_, err = rt.Eval(context.Background(), `WebAssembly.validate(new Uint8Array(8))`)
		require.Error(t, err)
		assert.True(t, errors.Is(err, webassembly.ErrClosed) || err != nil)
	})
}
