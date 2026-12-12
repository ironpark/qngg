package aot

import (
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/rtmod"
	"github.com/ironpark/qngg/internal/wasmengine"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

func TestPropICABIGating(t *testing.T) {
	t.Parallel()

	ph3 := rtabi.DefaultABI()
	if !ph3.HasPropIC() {
		t.Fatalf("DefaultABI().HasPropIC() = false, want true")
	}

	ph2 := ph3
	ph2.SizeofPropIC = 16

	if ph2.HasPropIC() {
		t.Fatalf("16-byte PropIC ABI reported hasPropIC() = true")
	}

	noShape := ph3
	noShape.OffShapeID = 0

	if noShape.HasPropIC() {
		t.Fatalf("OffShapeID=0 ABI reported hasPropIC() = true")
	}

	noEpoch := ph3
	noEpoch.OffRTProtoEpoch = 0

	if noEpoch.HasPropIC() {
		t.Fatalf("OffRTProtoEpoch=0 ABI reported hasPropIC() = true")
	}

	rt, err := qngg.New()
	if err != nil {
		t.Fatalf("qngg.New: %v", err)
	}
	defer rt.Close()

	src := `
		function rw(o, v) {
			o.x = v;
			return o.x + o.length + o.m();
		}
	`

	bc, err := rt.Compile(src, qngg.WithFilename("ic_gate.js"))
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	file, err := qjsbc.Decode(bc.Bytes(), qjsbc.Limits{})
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}

	eng := wasmengine.NewEngine()
	defer eng.Close()

	// Phase 3 ABI + EnableICFastPath emits inline IC guards (larger Wasm).
	outIC, err := compileO0Test(file, ph3, rtmod.Options{EnableArrayFastPath: true, EnableICFastPath: true})
	if err != nil {
		t.Fatalf("Compile(IC): %v", err)
	}

	if mod, err := wasmtime.NewModule(eng, outIC.Wasm); err != nil {
		t.Fatalf("wasmtime.NewModule(IC): %v", err)
	} else {
		mod.Close()
	}

	// Phase 2 ABI (SizeofPropIC=16) gracefully skips inline IC guards even when EnableICFastPath=true.
	outFallback, err := compileO0Test(file, ph2, rtmod.Options{EnableArrayFastPath: true, EnableICFastPath: true})
	if err != nil {
		t.Fatalf("Compile(fallback): %v", err)
	}

	if mod, err := wasmtime.NewModule(eng, outFallback.Wasm); err != nil {
		t.Fatalf("wasmtime.NewModule(fallback): %v", err)
	} else {
		mod.Close()
	}

	if len(outIC.Wasm) <= len(outFallback.Wasm) {
		t.Fatalf("expected IC-enabled Wasm (%d B) > fallback Wasm (%d B)",
			len(outIC.Wasm), len(outFallback.Wasm))
	}

	if len(outIC.Funcs) < 2 || outIC.Funcs[1].ICCount < 4 {
		t.Fatalf("expected >=4 IC sites in rw(), got %+v", outIC.Funcs)
	}
}

func TestPropICAndEqFastPathsParity(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{
			name: "mono_poly_mega_own_fields_and_custom_length",
			body: `
				function readX(o) { return o.x; }
				function writeX(o, v) { var r = (o.x = v); return r; }
				function readLen(o) { return o.length; }

				const a1 = { x: 10, y: 1, length: 5 };
				const a2 = { x: 20, y: 2, length: 6 };
				const b1 = { y: 3, x: 30, length: 7 };
				const c1 = { z: 4, y: 5, x: 40, length: 8 };
				const d1 = { w: 6, z: 7, y: 8, x: 50, length: 9 };

				let sum = 0;
				for (let i = 0; i < 10; i++) {
					sum += readX(a1) + readX(a2);
					sum += writeX(a1, i + 10);
					sum += readLen(a1) + readLen([1, 2, 3]);
				}
				// 2-way polymorphic
				for (let i = 0; i < 10; i++) {
					sum += readX(a1) + readX(b1);
					sum += writeX(a1, i) + writeX(b1, i + 1);
					sum += readLen(a1) + readLen(b1);
				}
				// 3-way+ megamorphic
				for (let i = 0; i < 10; i++) {
					sum += readX(a1) + readX(b1) + readX(c1) + readX(d1);
					sum += writeX(c1, i + 2) + writeX(d1, i + 3);
					sum += readLen(c1) + readLen(d1) + readLen("hello");
				}
				return JSON.stringify([sum, a1.x, b1.x, c1.x, d1.x]);
			`,
		},
		{
			name: "proto_methods_and_proto_epoch_invalidation",
			body: `
				function Base(v) { this.v = v; }
				Base.prototype.tag = "base";
				Base.prototype.compute = function(k) { return this.v * k + this.delta; };
				Base.prototype.delta = 3;

				function Sub(v) { Base.call(this, v); this.extra = 1; }
				Sub.prototype = Object.create(Base.prototype);
				Sub.prototype.constructor = Sub;

				function run(o, k) {
					return o.tag + ":" + o.compute(k);
				}

				const b = new Base(4);
				const s = new Sub(5);
				const out = [];
				for (let i = 0; i < 4; i++) out.push(run(b, i), run(s, i));

				// Mutate Base.prototype -> bumps proto_epoch.
				Base.prototype.delta = 10;
				Base.prototype.tag = "base2";
				out.push(run(b, 2), run(s, 2));

				// Shadow property on Sub.prototype -> bumps proto_epoch.
				Sub.prototype.tag = "sub";
				out.push(run(b, 2), run(s, 2));

				// Object.setPrototypeOf on mid-chain prototype -> bumps proto_epoch.
				const alt = { tag: "alt", delta: 100, compute: function(k) { return this.v + k + this.delta; } };
				Object.setPrototypeOf(Sub.prototype, alt);
				out.push(run(b, 2), run(s, 2));

				// Shadow directly on instance -> shape transition.
				b.tag = "own";
				out.push(run(b, 2));

				// Delete prototype property -> bumps proto_epoch.
				delete Sub.prototype.tag;
				out.push(run(s, 2));

				return JSON.stringify(out);
			`,
		},
		{
			name: "freeze_readonly_accessor_delete_proxy_invalidation",
			body: `
				function getP(o) { return o.p; }
				function setP(o, v) { "use strict"; o.p = v; return o.p; }
				function setPSloppy(o, v) { o.p = v; return o.p; }

				const out = [];
				const o = { p: 1, q: 2 };
				for (let i = 0; i < 4; i++) { setP(o, i); out.push(getP(o)); }

				// Freeze -> strict put must throw, sloppy put must ignore.
				Object.freeze(o);
				try { setP(o, 99); out.push("no-throw"); } catch (e) { out.push(e.name); }
				out.push(setPSloppy(o, 99), getP(o));

				// Make property non-writable via defineProperty.
				const o2 = { p: 10, q: 20 };
				setP(o2, 11);
				Object.defineProperty(o2, "p", { writable: false });
				try { setP(o2, 12); out.push("no-throw"); } catch (e) { out.push(e.name); }
				out.push(getP(o2));

				// Convert data property to getter/setter.
				const o3 = { p: 100 };
				let backing = 500;
				out.push(getP(o3), setP(o3, 101));
				Object.defineProperty(o3, "p", {
					get() { return backing; },
					set(v) { backing = v * 2; },
					configurable: true,
				});
				out.push(getP(o3), setP(o3, 7), backing);

				// Delete + re-add in different shape order.
				const o4 = { p: 1, q: 2 };
				out.push(getP(o4));
				delete o4.p;
				out.push(getP(o4));
				o4.r = 3;
				o4.p = 42;
				out.push(getP(o4), setP(o4, 43));

				// Proxy trap must never be bypassed by IC.
				let gets = 0, sets = 0;
				const pr = new Proxy({ p: 7 }, {
					get(t, k) { gets++; return t[k] + 1; },
					set(t, k, v) { sets++; t[k] = v; return true; },
				});
				out.push(getP(pr), setP(pr, 8), getP(pr), gets, sets);

				return JSON.stringify(out);
			`,
		},
		{
			name: "borrowed_this_strict_sloppy_and_chained_assign",
			body: `
				function SloppyBox(x) { this.x = x; this.length = x + 1; }
				SloppyBox.prototype.bump = function(v) {
					var a = (this.x = this.x + v);
					return a + this.length;
				};
				function sloppyRead() { return this.x; }
				function sloppyLen() { return this.length; }
				function sloppyWrite(v) { var r = (this.x = v); return r; }
				function strictRead() { "use strict"; return this.x; }
				function strictWrite(v) { "use strict"; var r = (this.x = v); return r; }

				const out = [];
				const box = new SloppyBox(10);
				for (let i = 0; i < 5; i++) out.push(box.bump(i));

				// Primitive and nullish receivers in sloppy mode (materializes via push_this).
				globalThis.__ic_test_x = undefined;
				Number.prototype.x = 77;
				String.prototype.x = 88;
				out.push(sloppyRead.call(5), sloppyRead.call("abc"), sloppyLen.call("abcd"));
				out.push(sloppyWrite.call(5, 123), sloppyRead.call(5));
				delete Number.prototype.x;
				delete String.prototype.x;

				// Null/undefined in sloppy mode binds to globalThis.
				globalThis.x = 321;
				out.push(sloppyRead.call(null), sloppyRead.call(undefined));
				out.push(sloppyWrite.call(undefined, 654), globalThis.x);
				delete globalThis.x;

				// Strict mode on null/undefined throws TypeError; on object succeeds.
				const sobj = { x: 9 };
				out.push(strictRead.call(sobj), strictWrite.call(sobj, 12), sobj.x);
				try { strictRead.call(null); out.push("no-throw"); } catch (e) { out.push(e.name); }
				try { strictWrite.call(undefined, 1); out.push("no-throw"); } catch (e) { out.push(e.name); }

				// Chained local assignment: a = obj.x = expr (OpInsert2 + OpPutField).
				const ch = { x: 0 };
				let acc = 0;
				for (let i = 0; i < 6; i++) {
					const v = (ch.x = { n: i });
					acc += v.n + ch.x.n;
				}
				out.push(acc);

				return JSON.stringify(out);
			`,
		},
		{
			name: "object_and_nullish_equality_and_truthiness_rc",
			body: `
				const o1 = { id: 1 };
				const o2 = { id: 2 };
				const boom = { valueOf() { throw new Error("boom"); } };
				const out = [];

				// Object == / != / === / !==
				out.push(o1 == o1, o1 != o1, o1 === o1, o1 !== o1);
				out.push(o1 == o2, o1 != o2, o1 === o2, o1 !== o2);
				// Temporary RC=1 objects compared to each other and null.
				out.push({ a: 1 } == { a: 1 }, { a: 1 } != null, { a: 1 } === null, { a: 1 } !== undefined);

				// Nullish comparisons across every JS type.
				const vals = [null, undefined, 0, -0, 1, 1.5, NaN, false, true, "", "x", o1, boom, 0n, Symbol("s")];
				for (let i = 0; i < vals.length; i++) {
					const v = vals[i];
					out.push(v == null, v != null, v === null, v !== null);
					out.push(v == undefined, v != undefined, v === undefined, v !== undefined);
					out.push(null == v, undefined == v, null === v, undefined === v);
				}

				// boom == 1 MUST invoke valueOf and throw (not bypassed by fast path).
				try { out.push(boom == 1); } catch (e) { out.push(e.message); }
				try { out.push(1 == boom); } catch (e) { out.push(e.message); }
				// boom === 1 must NOT invoke valueOf.
				out.push(boom === 1, boom !== 1);

				// Object truthiness (if, while, !, &&, ||) including linked-list walk.
				let head = null;
				for (let i = 0; i < 50; i++) head = { v: i, next: head };
				let sum = 0;
				let cur = head;
				while (cur) {
					if (!cur.next) sum += 1000;
					sum += cur.v;
					cur = cur.next;
				}
				out.push(sum, !o1, !!o1, !{}, Boolean({}), (o1 && o2.id), (null || o1.id));

				// Strict comparisons among int/bool/null/undefined.
				out.push(true === true, true === false, false === 0, true === 1, 0 === null, null === undefined);
				out.push(true !== false, false !== 0, null !== undefined, undefined === undefined, null === null);

				return JSON.stringify(out);
			`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertArrayFastPathParity(t, tc.name+".js", tc.body)
		})
	}
}

func TestSkipPreorderAndPhase4ABI(t *testing.T) {
	t.Parallel()

	// Verify ParseABI handles 82-field Phase 4 ABI payload cleanly.
	toU32 := func(v int32) uint32 { return uint32(v) }
	raw := make([]uint32, 82)
	raw[0] = 1
	raw[4] = 8
	raw[5] = toU32(rtabi.TagFirst)
	raw[6] = toU32(rtabi.TagSymbol)
	raw[7] = toU32(rtabi.TagString)
	raw[8] = toU32(rtabi.TagStringRope)
	raw[9] = toU32(rtabi.TagObject)
	raw[10] = toU32(rtabi.TagInt)
	raw[11] = toU32(rtabi.TagBool)
	raw[12] = toU32(rtabi.TagNull)
	raw[13] = toU32(rtabi.TagUndefined)
	raw[14] = toU32(rtabi.TagUninitialized)
	raw[15] = toU32(rtabi.TagCatchOffset)
	raw[16] = toU32(rtabi.TagException)
	raw[17] = toU32(rtabi.TagShortBigInt)
	raw[18] = toU32(rtabi.TagFloat64)
	raw[19] = uint32(rtabi.Float64TagAddend)
	raw[35] = 24
	raw[38] = 8
	raw[44] = 12
	raw[77] = 40
	raw[78] = 20
	raw[79] = 30
	raw[80] = 4
	raw[81] = 28

	abi, err := rtabi.ParseABI(raw)
	if err != nil {
		t.Fatalf("ParseABI(82): %v", err)
	}

	if abi.OffStackFrameIsCtorByte != 30 || abi.MaskStackFrameIsCtor != 4 || abi.OffArrayBufferMaxByteLen != 28 {
		t.Fatalf("Phase 4 ABI fields mismatch: %+v", abi)
	}

	// Verify Options.SkipPreorder skips already-bound functions without reporting them as Skipped.
	rt, err := qngg.New()
	if err != nil {
		t.Fatalf("qngg.New: %v", err)
	}
	defer rt.Close()

	bc, err := rt.Compile(`function a() { return 1; } function b() { return 2; }`, qngg.WithFilename("skip.js"))
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	file, err := qjsbc.Decode(bc.Bytes(), qjsbc.Limits{})
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}

	out, err := compileO0Test(file, rtabi.DefaultABI(), rtmod.Options{
		EnableArrayFastPath: true,
		EnableICFastPath:    true,
		SkipPreorder:        map[int]bool{0: true, 1: true},
	})
	if err != nil {
		t.Fatalf("Compile(SkipPreorder): %v", err)
	}

	if len(out.Funcs) != 1 || out.Funcs[0].PreorderIndex != 2 {
		t.Fatalf("expected only PreorderIndex 2 compiled, got %+v", out.Funcs)
	}

	if len(out.Skipped) != 0 {
		t.Fatalf("SkipPreorder entries should not appear in Skipped, got %+v", out.Skipped)
	}

	// Verify CompilerVersion, RuntimeManifestHash, and deterministic Wasm output.
	if rtmod.CompilerVersion == "" {
		t.Fatalf("CompilerVersion is empty")
	}

	h1 := rtmod.RuntimeManifestHash()
	h2 := rtmod.RuntimeManifestHash()

	if h1 == ([32]byte{}) || h1 != h2 {
		t.Fatalf("RuntimeManifestHash unstable or zero: %x vs %x", h1, h2)
	}

	out1, err := compileO0Test(file, rtabi.DefaultABI(), rtmod.Options{EnableArrayFastPath: true, EnableICFastPath: true})
	if err != nil {
		t.Fatalf("Compile(1): %v", err)
	}

	out2, err := compileO0Test(file, rtabi.DefaultABI(), rtmod.Options{EnableArrayFastPath: true, EnableICFastPath: true})
	if err != nil {
		t.Fatalf("Compile(2): %v", err)
	}

	if string(out1.Wasm) != string(out2.Wasm) {
		t.Fatalf("rtmod.Compile is non-deterministic (%d vs %d bytes)", len(out1.Wasm), len(out2.Wasm))
	}
}
