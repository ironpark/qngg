package aot

import (
	"context"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/rtmod"
	"github.com/ironpark/qngg/internal/aotbridge"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

func collectPreorderBCPtrs(t *testing.T, binder aotbridge.Binder, rootPtr uint32) []uint32 {
	t.Helper()

	var ptrs []uint32

	var walk func(bcPtr uint32)

	walk = func(bcPtr uint32) {
		ptrs = append(ptrs, bcPtr)

		n, err := binder.BytecodeCpoolCount(bcPtr)
		if err != nil {
			t.Fatalf("BytecodeCpoolCount(%#x): %v", bcPtr, err)
		}

		for i := range n {
			raw, err := binder.BytecodeCpool(bcPtr, i)
			if err != nil {
				t.Fatalf("BytecodeCpool(%#x, %d): %v", bcPtr, i, err)
			}

			child, err := binder.RawBytecodePtr(raw)
			if err != nil {
				t.Fatalf("RawBytecodePtr(%#x): %v", raw, err)
			}

			if child != 0 {
				walk(child)
			}
		}
	}

	walk(rootPtr)

	return ptrs
}

func assertArrayFastPathParity(t *testing.T, name, fnBody string) {
	t.Helper()

	runOnce := func(useAOT bool) string {
		rt, err := qngg.New()
		if err != nil {
			t.Fatalf("qngg.New: %v", err)
		}
		defer func() {
			if err := rt.Close(); err != nil {
				t.Fatalf("%s (aot=%v): rt.Close failed: %v", name, useAOT, err)
			}
		}()

		ctx := context.Background()
		exprSrc := "(function __entry__() {\n" + fnBody + "\n})"

		fnVal, err := rt.Eval(ctx, exprSrc, qngg.WithFilename(name))
		if err != nil {
			t.Fatalf("%s (aot=%v): Eval: %v", name, useAOT, err)
		}
		defer fnVal.Free()

		if useAOT {
			slots, gen, host := bindBaselineEntry(t, rt, name, exprSrc, fnVal)
			defer func() {
				_, _ = host.Binder().UnbindAll()
				host.Table().FreeSlots(slots, gen)
			}()
		}

		res, err := fnVal.Call(ctx, nil)
		if err != nil {
			return "ERR:" + err.Error()
		}
		defer res.Free()

		return res.String()
	}

	interp := runOnce(false)
	aot := runOnce(true)

	if interp != aot {
		t.Fatalf("%s parity mismatch:\n  interp: %s\n  aot:    %s", name, interp, aot)
	}
}

func bindBaselineEntry(
	t *testing.T,
	rt *qngg.Runtime,
	name, exprSrc string,
	fnVal *qngg.Value,
) ([]uint32, uint64, aotbridge.Host) {
	t.Helper()

	bc, err := rt.Compile(exprSrc, qngg.WithFilename(name))
	if err != nil {
		t.Fatalf("%s: Compile: %v", name, err)
	}

	file, err := qjsbc.Decode(bc.Bytes(), qjsbc.Limits{})
	if err != nil {
		t.Fatalf("%s: Decode: %v", name, err)
	}

	host, err := aotbridge.HostFor(rt)
	if err != nil {
		t.Fatalf("%s: HostFor: %v", name, err)
	}

	abiRaw, err := host.ABIOffsets()
	if err != nil {
		t.Fatalf("%s: ABIOffsets: %v", name, err)
	}

	abi, err := rtabi.ParseABI(abiRaw.Raw)
	if err != nil {
		t.Fatalf("%s: ParseABI: %v", name, err)
	}

	out, err := compileO0Test(file, abi, rtmod.Options{
		EnableArrayFastPath: true,
		EnableICFastPath:    true,
	})
	if err != nil {
		t.Fatalf("%s: rtmod.Compile: %v", name, err)
	}

	rootPtr, err := host.Binder().FunctionBytecodePtr(fnVal)
	if err != nil || rootPtr == 0 {
		t.Fatalf("%s: FunctionBytecodePtr: ptr=%#x err=%v", name, rootPtr, err)
	}

	bcPtrs := collectPreorderBCPtrs(t, host.Binder(), rootPtr)

	mod, err := host.CompileModule(out.Wasm)
	if err != nil {
		t.Fatalf("%s: CompileModule: %v", name, err)
	}
	defer mod.Close()

	inst, err := host.Instantiate(mod)
	if err != nil {
		t.Fatalf("%s: Instantiate: %v", name, err)
	}

	var (
		funcs    []*wasmtime.Func
		targets  []uint32
		icCounts []uint32
	)

	for _, cf := range out.Funcs {
		if cf.PreorderIndex == 0 {
			continue
		}

		funcs = append(funcs, inst.GetExport(host.Store(), cf.ExportName).Func())
		targets = append(targets, bcPtrs[cf.PreorderIndex-1])
		icCounts = append(icCounts, cf.ICCount)
	}

	slots, gen, err := host.Table().InstallFuncs(funcs)
	if err != nil {
		t.Fatalf("%s: InstallFuncs: %v", name, err)
	}

	for i, p := range targets {
		if err := host.Binder().BindBytecodePtr(p, slots[i], icCounts[i]); err != nil {
			t.Fatalf("%s: BindBytecodePtr: %v", name, err)
		}
	}

	return slots, gen, host
}

func TestArrayAndTypedArrayFastPathsParity(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{
			name: "dense_array_read_write_append_length_rc",
			body: `
				const a = new Array(32);
				for (let i = 0; i < 32; i++) a[i] = i * 1.5;
				const b = [];
				for (let i = 0; i < 64; i++) b[i] = { v: i, s: "s" + i };
				let sum = 0;
				for (let i = 0; i < a.length; i++) {
					a[i] = a[i] + b[i].v;
					sum += a[i];
				}
				const fns = [function() { return this.length; }, function(k) { return this[0]() + k; }];
				return JSON.stringify([sum, a.length, b.length, b[63].s, fns[1](7), a[-1], a[999]]);
			`,
		},
		{
			name: "holes_sparse_frozen_sealed_proto_setter",
			body: `
				const res = [];
				const h = [1, , 3];
				res.push(0 in h, 1 in h, h[1], h.length);
				delete h[0];
				res.push(0 in h, h[0], h[2]);
				const sp = [];
				sp[500] = 42;
				res.push(sp[0], sp[500], sp.length);
				const fr = Object.freeze([10, 20, 30]);
				let frErr = "";
				try { fr[1] = 99; } catch (e) { frErr = e.name; }
				res.push(fr[1], frErr);
				const sl = Object.seal([1, 2]);
				sl[0] = 7;
				let slErr = "";
				try { sl[2] = 9; } catch (e) { slErr = e.name; }
				res.push(sl[0], sl.length, slErr);
				const ne = Object.preventExtensions([5, 6]);
				ne[1] = 8;
				let neErr = "";
				try { ne[2] = 9; } catch (e) { neErr = e.name; }
				res.push(ne[1], ne.length, neErr);
				const setterHits = [];
				Object.defineProperty(Array.prototype, 2, {
					configurable: true,
					set(v) { setterHits.push(v); },
					get() { return 777; }
				});
				try {
					const pa = [10, 20];
					pa[2] = 30;
					res.push(pa[2], setterHits);
				} finally {
					delete Array.prototype[2];
				}
				return JSON.stringify(res);
			`,
		},
		{
			name: "all_typed_arrays_subarray_nan_aliasing",
			body: `
				const out = [];
				const u8c = new Uint8ClampedArray(5);
				u8c[0] = -10; u8c[1] = 0; u8c[2] = 128; u8c[3] = 300; u8c[4] = 2.5;
				out.push(Array.from(u8c));

				const i8 = new Int8Array(3);
				i8[0] = -128; i8[1] = 127; i8[2] = 256;
				out.push(Array.from(i8));

				const u8 = new Uint8Array(3);
				u8[0] = -1; u8[1] = 255; u8[2] = 257;
				out.push(Array.from(u8));

				const i16 = new Int16Array(2);
				i16[0] = -32768; i16[1] = 32768;
				out.push(Array.from(i16));

				const u16 = new Uint16Array(2);
				u16[0] = -1; u16[1] = 40000;
				out.push(Array.from(u16));

				const i32 = new Int32Array(2);
				i32[0] = -2147483648; i32[1] = 2147483647;
				out.push(Array.from(i32));

				const u32 = new Uint32Array(3);
				u32[0] = 0; u32[1] = -1; u32[2] = 2147483648;
				out.push(u32[0], u32[1], u32[2]);

				const f32 = new Float32Array(3);
				f32[0] = 1.5; f32[1] = -2; f32[2] = NaN;
				out.push(f32[0], f32[1], Number.isNaN(f32[2]));

				const ab = new ArrayBuffer(32);
				const f64 = new Float64Array(ab);
				f64[0] = 3.25; f64[1] = -0; f64[2] = 42;
				const sub = f64.subarray(1, 3);
				sub[1] = 99.5;
				out.push(Object.is(sub[0], -0), sub[1], f64[2], sub[-1], sub[2]);

				// Alias non-canonical NaN bits (matching JS_TAG_OBJECT upper word) through DataView.
				const dv = new DataView(ab);
				dv.setUint32(0, 0x12345678, true);
				dv.setUint32(4, 0xffffffff, true);
				out.push(Number.isNaN(f64[0]), typeof f64[0]);

				const bi = new BigInt64Array(2);
				bi[0] = 123n; bi[1] = -456n;
				out.push(bi[0].toString(), bi[1].toString());
				return JSON.stringify(out);
			`,
		},
		{
			name: "detached_resizable_immutable_buffers",
			body: `
				const out = [];
				const ab = new ArrayBuffer(16);
				const ta = new Int32Array(ab);
				ta[0] = 11; ta[1] = 22;
				out.push(ta[0], ta[1]);
				// Evil valueOf detaching buffer during store.
				ta[0] = { valueOf() { ab.transfer(); return 99; } };
				out.push(ta[0], ta[1], ta.length);

				// Resizable ArrayBuffer shrink/grow.
				const rab = new ArrayBuffer(16, { maxByteLength: 32 });
				const rta = new Int32Array(rab);
				rta[0] = 1; rta[3] = 4;
				out.push(rta[0], rta[3]);
				rab.resize(8);
				out.push(rta[0], rta[3]);
				rab.resize(24);
				rta[5] = 6;
				out.push(rta[5], rta.length);

				// Immutable ArrayBuffer (if supported by runtime).
				if (typeof ArrayBuffer.prototype.transferToImmutable === "function") {
					const ab2 = new ArrayBuffer(16);
					const t2 = new Int32Array(ab2);
					t2[0] = 55;
					const imm = ab2.transferToImmutable();
					const it = new Int32Array(imm);
					let immErr = "";
					try { it[0] = 66; } catch (e) { immErr = e.name; }
					out.push(it[0], immErr);
				}
				return JSON.stringify(out);
			`,
		},
		{
			name: "float64_bitwise_toint32_edge_cases",
			body: `
				const vals = [0.0, -0.0, 0.5, 127.9, -127.9, 2147483648.0, 4294967295.0,
					4294967296.0, 4294967297.9, -4294967297.9, NaN, Infinity, -Infinity, 1e20, -1e20];
				const out = [];
				for (let i = 0; i < vals.length; i++) {
					const x = vals[i];
					out.push(x | 0, ~x, x >> 1, x >>> 0, x & 0xffff, x ^ 0x5555);
				}
				out.push(Object.is((-0.0) | 0, 0));
				return JSON.stringify(out);
			`,
		},
		{
			name: "inline_refcount_stress_no_leaks",
			body: `
				let total = 0;
				const arr = [];
				for (let i = 0; i < 500; i++) {
					const obj = { a: "str_" + i, b: [i, i + 1] };
					arr[i] = obj;
				}
				for (let i = 0; i < arr.length; i++) {
					const cur = arr[i];
					total += cur.b[0] + cur.b[1];
					arr[i] = { replaced: cur.a };
				}
				return JSON.stringify([total, arr.length, arr[499].replaced]);
			`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertArrayFastPathParity(t, tc.name+".js", tc.body)
		})
	}
}
