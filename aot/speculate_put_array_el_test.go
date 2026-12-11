package aot_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestSpeculateInlinedPutArrayEl checks one-line array-store helpers inlined
// into hot callers against the interpreter. After warm-up every case runs
// through the speculated callers, so the inlined fast path must either store
// exactly like put_array_el or abort to the Tier 1 call before writing:
// in-bounds overwrites, appends, holes, growth past length, TypedArrays,
// frozen, sealed and non-extensible arrays, non-writable length, setters on
// Array.prototype indices and own indices, Proxies, plain objects, non-index
// keys, primitives and exceptions thrown by the store.
func TestSpeculateInlinedPutArrayEl(t *testing.T) {
	for _, strict := range []bool{false, true} {
		name := "sloppy"
		prologue := ""

		if strict {
			name = "strict"
			prologue = `"use strict";`
		}

		t.Run(name, func(t *testing.T) {
			script := `(function() {` + prologue + putArrayElScript + `})()`

			want := evalInterpString(t, script)
			got, st := evalAOTSpecString(t, "inlined_put_array_el.js", script)
			assert.Equal(t, want, got)
			pendingO2(t, o2Inlining).GreaterOrEqual(st.InlinedCallSites, 2, "expected Store.set and Store.setRet to inline")
		})
	}
}

const putArrayElScript = `
	function Store(arr) {
		this.arr = arr;
	}
	Store.prototype.set = function(i, v) {
		this.arr[i] = v;
	};
	Store.prototype.setRet = function(i, v) {
		this.arr[i] = v;
		return i + 1;
	};
	function put(a, i, v) {
		a[i] = v;
	}

	function doSet(s, i, v) {
		s.set(i, v);
		return s;
	}
	function doSetRet(s, i, v) {
		return s.setRet(i, v);
	}
	function doPut(a, i, v) {
		put(a, i, v);
		return a;
	}

	function fmt(a) {
		const parts = [];
		for (let i = 0; i < a.length; i++) {
			const v = a[i];
			parts.push(i in a ? (typeof v === "object" && v !== null ? "o" + v.k : String(v)) : "_");
		}
		return a.length + ":" + parts.join(",");
	}

	function attempt(fn) {
		try {
			return "ok:" + fn();
		} catch (e) {
			return e.constructor.name;
		}
	}

	const out = [];
	let acc = 0;
	for (let r = 0; r < 40; r++) {
		const s = new Store([]);
		for (let i = 0; i < 6; i++) {
			doSet(s, i, i * 2);
			acc += doSetRet(s, i, { k: i });
			doPut(s.arr, i, "s" + i);
			doPut(s.arr, i, 1.5 * i);
		}
		out.length = 0;
		out.push("warm=" + acc + ":" + fmt(s.arr));
	}

	// In-bounds overwrite of objects releases the old value; append transfers.
	const objs = new Store([{ k: 1 }, { k: 2 }]);
	doSet(objs, 0, { k: 3 });
	doSetRet(objs, 2, { k: 4 });
	out.push("objs=" + fmt(objs.arr));

	// Out-of-bounds growth leaves holes.
	const grow = new Store([1, 2]);
	doSet(grow, 5, 9);
	doPut(grow.arr, 7, 10);
	doSet(grow, 4294967294, 1);
	out.push("grow=" + fmt({ length: 9, __proto__: grow.arr }) + "|" + grow.arr.length);

	// Writing into holes of a sparse array and past an extended length.
	const holes = new Store([1, , 3]);
	doSet(holes, 1, 2);
	doSet(holes, 4, 5);
	const ext = [1, 2];
	ext.length = 5;
	doPut(ext, 2, 3);
	doPut(ext, 5, 6);
	out.push("holes=" + fmt(holes.arr) + "|" + fmt(ext));

	// Typed arrays: numeric fast path, conversions and out-of-bounds writes.
	const f64 = new Float64Array(4);
	const ta = new Store(f64);
	doSet(ta, 0, 1.5);
	doSet(ta, 1, 7);
	doSet(ta, 2, "3.25");
	doSet(ta, 3, { valueOf() { return 8; } });
	doSet(ta, 9, 4);
	doSet(ta, -1, 4);
	const u8 = new Uint8ClampedArray(2);
	doPut(u8, 0, 300);
	doPut(u8, 1, -5);
	const i32 = new Int32Array(2);
	doPut(i32, 0, 2 ** 32 + 5);
	doPut(i32, 1, -0.5);
	const big = new BigInt64Array(1);
	out.push("bigNum=" + attempt(() => doPut(big, 0, 1)));
	doPut(big, 0, 5n);
	out.push("ta=" + Array.from(f64).join(",") + "|" + Array.from(u8).join(",") + "|" +
		Array.from(i32).join(",") + "|" + big[0] + "|" + f64.length);

	// Frozen / sealed / non-extensible arrays and non-writable length.
	const frozen = new Store(Object.freeze([1, 2, 3]));
	out.push("frozen=" + attempt(() => fmt(doSet(frozen, 0, 9).arr)) + ":" + fmt(frozen.arr));
	const sealed = new Store(Object.seal([1, 2]));
	out.push("sealed=" + attempt(() => fmt(doSet(sealed, 0, 9).arr)) + "/" +
		attempt(() => fmt(doSet(sealed, 2, 9).arr)) + ":" + fmt(sealed.arr));
	const noext = new Store(Object.preventExtensions([1, 2]));
	out.push("noext=" + attempt(() => fmt(doSet(noext, 1, 5).arr)) + "/" +
		attempt(() => fmt(doSet(noext, 2, 5).arr)) + ":" + fmt(noext.arr));
	const fixedLen = [1, 2];
	Object.defineProperty(fixedLen, "length", { writable: false });
	out.push("fixedlen=" + attempt(() => fmt(doPut(fixedLen, 0, 7))) + "/" +
		attempt(() => fmt(doPut(fixedLen, 2, 7))) + ":" + fmt(fixedLen));
	const frozenTA = new Store(Object.freeze(new Uint8Array(0)));
	out.push("frozenTA=" + attempt(() => doSet(frozenTA, 0, 1).arr.length));

	// A setter on an Array.prototype index must run for appends and holes.
	let setterCalls = 0;
	Object.defineProperty(Array.prototype, "3", {
		configurable: true,
		set(v) { setterCalls += v; },
		get() { return "proto"; },
	});
	const viaProto = new Store([0, 1, 2]);
	doSet(viaProto, 3, 99);
	doSet(viaProto, 1, 11);
	doPut(viaProto.arr, 3, 100);
	out.push("protoSetter=" + setterCalls + ":" + fmt(viaProto.arr));
	delete Array.prototype[3];

	// A setter on Object.prototype is also reached through the chain.
	let objSetter = 0;
	Object.defineProperty(Object.prototype, "2", {
		configurable: true,
		set(v) { objSetter += v; },
	});
	const viaObj = new Store([0, 1]);
	doSet(viaObj, 2, 5);
	out.push("objSetter=" + objSetter + ":" + fmt(viaObj.arr));
	delete Object.prototype[2];

	// Own accessor on an array index, and a setter that throws.
	let ownCalls = 0;
	const own = [0, 1];
	Object.defineProperty(own, "1", { set(v) { ownCalls += v; }, get() { return "own"; } });
	doSet(new Store(own), 1, 5);
	out.push("ownSetter=" + ownCalls + ":" + fmt(own));
	const throwing = [];
	Object.defineProperty(throwing, "0", { set(v) { throw new RangeError("x"); } });
	out.push("throwSetter=" + attempt(() => doSet(new Store(throwing), 0, 1)) + "/" +
		attempt(() => doSetRet(new Store(throwing), 0, 1)));

	// Subclassed arrays and arrays with a swapped prototype.
	class MyArr extends Array {}
	const sub = MyArr.from([1, 2]);
	doSet(new Store(sub), 2, 3);
	const swapped = [1];
	let swappedCalls = 0;
	Object.setPrototypeOf(swapped, { set 1(v) { swappedCalls++; } });
	doPut(swapped, 1, 2);
	out.push("sub=" + fmt(sub) + "|swapped=" + swappedCalls + ":" + swapped.length);

	// Proxies, plain objects, non-index keys, primitives.
	const log = [];
	const prox = new Proxy([], { set(t, k, v) { log.push(String(k)); t[k] = v; return true; } });
	doSet(new Store(prox), 0, 1);
	doPut(prox, 1, 2);
	out.push("proxy=" + log.join(",") + ":" + prox.length);
	const obj = {};
	const so = new Store(obj);
	doSet(so, 0, "a");
	doSet(so, "k", "b");
	doSet(so, -1, "c");
	doSet(so, 1.5, "d");
	doSet(so, 2 ** 32, "e");
	doSet(so, -0, "z");
	out.push("obj=" + JSON.stringify(obj));
	const arrKeys = new Store([0]);
	doSet(arrKeys, "length", 3);
	doSet(arrKeys, -1, "neg");
	doSet(arrKeys, 0.5, "half");
	doSet(arrKeys, 1.0, "one");
	out.push("arrKeys=" + fmt(arrKeys.arr) + "|" + arrKeys.arr[-1] + "|" + arrKeys.arr[0.5]);
	out.push("prim=" + attempt(() => doSet(new Store("abc"), 0, "z").arr) + "/" +
		attempt(() => doSet(new Store(1), 0, "z").arr) + "/" +
		attempt(() => doSet(new Store(undefined), 0, 1)) + "/" +
		attempt(() => doPut(null, 0, 1)));
	let keyCalls = 0;
	const keyObj = { toString() { keyCalls++; return "1"; } };
	const keyed = new Store([0, 0]);
	doSet(keyed, keyObj, 7);
	out.push("keyObj=" + keyCalls + ":" + fmt(keyed.arr));

	// Re-run the hot callers afterwards to make sure the fast path still works.
	const again = new Store([]);
	for (let i = 0; i < 5; i++) {
		doSet(again, i, i);
		acc += doSetRet(again, i, { k: i });
		doPut(again.arr, i, i * 3);
	}
	out.push("again=" + acc + ":" + fmt(again.arr));

	return out.join(";");
`
