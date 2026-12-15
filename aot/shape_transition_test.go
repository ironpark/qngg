package aot_test

import (
	"context"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	"github.com/stretchr/testify/require"
)

func TestInitialShapeTransitions(t *testing.T) {
	t.Parallel()
	for name, tier := range map[string]aot.Option{
		"baseline": aot.WithDisableSpeculate(),
		"tiered":   aot.WithSyncSpeculate(),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rt, err := qngg.New(qngg.WithLeakCheck(), aot.WithAOT(
				aot.WithThreshold(1), aot.WithSpeculateThreshold(2), tier))
			require.NoError(t, err)
			defer func() { require.NoError(t, rt.Close()) }()

			const src = `
			function write(o, x) { "use strict"; o.x = x; }
			function Node(i) { this.z = i; this.a = i+1; write(this, i+2); }
			function literal(i) { return {z:i, a:i+1, x:i+2}; }
			function check(ok) { if (!ok) throw Error("unexpected transition"); }
			function rejects(o) {
				try { write(o, 42); } catch (e) {
					check(e instanceof TypeError && !Object.hasOwn(o, "x"));
					return;
				}
				throw Error("write succeeded");
			}
			function exercise() {
				const base = {};
				Node.prototype = Object.create(base);
				for (let i=0; i<100; i++) {
					const n = new Node(i), l = literal(i);
					check(n.x === i+2 && l.x === n.x);
					check(Object.keys(n).join() === "z,a,x" && Object.keys(l).join() === "z,a,x");
					delete l.a; l.a = 0;
					check(Object.keys(l).join() === "z,x,a");
				}
				let receiver, value;
				Object.defineProperty(base, "x", {set(v){receiver=this; value=v}, configurable:true});
				const n = new Node(7);
				check(receiver === n && value === 9 && !Object.hasOwn(n,"x"));
				Object.defineProperty(base, "x", {value:3, writable:false, configurable:true});
				rejects(n);
				delete base.x;
				write(n, 11);
				check(n.x === 11);
				for (const lock of [Object.freeze, Object.seal, Object.preventExtensions]) {
					const o = Object.create(Node.prototype);
					o.z = 1; o.a = 2;
					rejects(lock(o));
				}
				const handler = {set(t,k,v,r){receiver=r; value=v; return true}};
				for (const o of [new Proxy({},handler), Object.create(new Proxy({},handler))]) {
					write(o, 17);
					check(receiver === o && value === 17 && !Object.hasOwn(o,"x"));
				}
				const typed = new Uint8Array(2);
				write(typed, 8);
				check(typed.x === 8 && typed.length === 2);
				return n;
			}
			globalThis.live = exercise();
			function churn() {
				let proto;
				for (let i=0; i<1024; i++) {
					proto = {};
					proto.self = proto;
					write(Object.create(proto), i);
				}
				return new WeakRef(proto);
			}
			globalThis.weak = churn();
			live.x`
			require.Equal(t, "11", evalAllocString(t, rt, src))
			rt.GC()
			require.Equal(t, "true", evalAllocString(t, rt, `
				weak.deref() === undefined && live.x === 11 && exercise().x === 11`))
		})
	}
}

func TestInitialShapeTransitionOOM(t *testing.T) {
	t.Parallel()
	rt, err := qngg.New(qngg.WithMemoryLimit(2<<20), aot.WithAOT(aot.WithThreshold(1)))
	require.NoError(t, err)
	defer func() { require.NoError(t, rt.Close()) }()
	_, err = rt.Eval(context.Background(), `
		function fill() {
			const keep = [];
			for (let i=0; i<100000; i++) {
				const o = {};
				o.z = i; o.a = i; o.x = i; o.y = i;
				keep.push(o);
			}
		}
		fill()`)
	// QuickJS can throw null when the heap cannot hold the error object.
	require.Error(t, err)
	require.NotErrorIs(t, err, qngg.ErrWasmTrap)
	rt.GC()
	require.Equal(t, "7", evalAllocString(t, rt, "const fresh = {}; fresh.x = 7; fresh.x"))
}
