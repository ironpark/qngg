package aot_test

import (
	"context"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	"github.com/stretchr/testify/require"
)

func TestPayloadRelease(t *testing.T) {
	t.Parallel()
	for name, opts := range map[string][]qngg.Option{
		"interpreter": nil,
		"baseline":    {aot.WithAOT(aot.WithThreshold(1), aot.WithDisableSpeculate())},
		"tiered":      {aot.WithAOT(aot.WithThreshold(1), aot.WithSpeculateThreshold(2), aot.WithSyncSpeculate())},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rt, err := qngg.New(append(opts, qngg.WithLeakCheck())...)
			require.NoError(t, err)
			defer func() { require.NoError(t, rt.Close()) }()

			require.Equal(t, "true", evalAllocString(t, rt, `
				globalThis.seen = [];
				globalThis.registry = new FinalizationRegistry(x => seen.push(x));
				globalThis.map = new WeakMap();
				function watch(o, id) {
					registry.register(o, id);
					return new WeakRef(o);
				}
				function build() {
					const tail = {a: 1, b: 2};
					map.set(tail, {a: 3, b: 4});
					globalThis.tailRef = watch(tail, "tail");
					let head = {left: tail, right: tail};
					for (let i = 0; i < 100000; ++i)
						head = {left: head, right: i};
					globalThis.root = head;
					const cycle = {a: null, b: head};
					cycle.a = cycle;
					globalThis.cycleRef = watch(cycle, "cycle");
					const a = [0,1,2,3,4,5,6,7,8,9];
					a[3] = {a: 1, b: 2};
					globalThis.elementRef = watch(a[3], "element");
					globalThis.mixed = [0, a, tail, "mixed"];
					return map.get(tail).b === 4;
				}
				build()`))
			rt.GC()
			require.Equal(t, "true", evalAllocString(t, rt, `
				cycleRef.deref() === undefined && root.right === 99999 &&
				tailRef.deref() === mixed[2] && elementRef.deref() === mixed[1][3]`))
			evalAllocString(t, rt, "root = mixed = null")
			rt.GC()
			require.Equal(t, "true", evalAllocString(t, rt, `
				tailRef.deref() === undefined && elementRef.deref() === undefined`))
			require.Equal(t, "cycle,element,tail", evalAllocString(t, rt, "seen.sort().join()"))

			require.Equal(t, "true", evalAllocString(t, rt, `
				function concat(x, y) { return x + y; }
				for (let n = 0; n <= 50; n++) {
					const s = "abcdefghijklmnopqrstuvwxyz".repeat(2).slice(0,n);
					const t = "0123456789".repeat(5).slice(0,50-n);
					const u = concat(s, t);
					if (u.length !== 50 || u.slice(0,n) !== s || u.slice(n) !== t)
						throw Error("bad copy at " + n);
				}
				true`))
		})
	}
}

func TestPayloadReleaseOOM(t *testing.T) {
	t.Parallel()
	rt, err := qngg.New(qngg.WithMemoryLimit(2<<20), aot.WithAOT(aot.WithThreshold(1)))
	require.NoError(t, err)
	defer func() { require.NoError(t, rt.Close()) }()
	_, err = rt.Eval(context.Background(), `
		function fill() {
			let head = null;
			for (let i=0; i<100000; i++)
				head = {next:head, data:[i, i+1, i+2, {x:i, y:i}]};
			return head;
		}
		fill()`)
	require.Error(t, err)
	require.NotErrorIs(t, err, qngg.ErrWasmTrap)
	rt.GC()
	require.Equal(t, "42", evalAllocString(t, rt, "[0, 1, 42][2]"))
}
