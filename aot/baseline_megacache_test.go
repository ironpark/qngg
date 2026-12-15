package aot_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	"github.com/stretchr/testify/require"
)

// stepParity evaluates src, which defines step(i) returning a string, in the
// interpreter and under AOT with cfg, calls step(0..n-1) in both and requires
// the same result from every call. gcEvery > 0 runs the GC in both runtimes
// after every gcEvery-th call.
func stepParity(t *testing.T, src string, n, gcEvery int, cfg aot.EvalConfig) {
	t.Helper()

	ctx := context.Background()

	run := func(useAOT bool) []string {
		rt, err := qngg.New()
		require.NoError(t, err)
		defer rt.Close()

		if useAOT {
			v, b, err := aot.Eval(ctx, rt, src, cfg)
			require.NoError(t, err)
			v.Free()

			defer func() { require.NoError(t, b.Close()) }()
		} else if !cfg.NonStrict {
			v, err := rt.Eval(ctx, src, qngg.WithFilename(cfg.Filename))
			require.NoError(t, err)
			v.Free()
		} else {
			evalFn, err := rt.Get("eval")
			require.NoError(t, err)
			v, err := evalFn.Call(ctx, nil, src)
			evalFn.Free()
			require.NoError(t, err)
			v.Free()
		}

		step, err := rt.Get("step")
		require.NoError(t, err)
		defer step.Free()

		out := make([]string, n)

		for i := range n {
			r, err := step.Call(ctx, nil, i)
			if err != nil {
				out[i] = "error: " + err.Error()
			} else {
				out[i] = r.String()
				r.Free()
			}

			if gcEvery > 0 && i%gcEvery == gcEvery-1 {
				rt.GC()
			}
		}

		return out
	}

	want := run(false)
	got := run(true)

	for i := range n {
		require.Equal(t, want[i], got[i], "step(%d)", i)
	}
}

// TestBaselineMegamorphicPropertyCache checks megamorphic property sites
// (more than 4 receiver shapes) against the interpreter on Tier 1 and Tier
// 1.5 while the objects, their prototypes and their properties change under
// them: own and prototype hits, shadowing, deletion and dictionary-mode
// objects, prototype mutation, getters, absent properties, non-writable
// properties, and more (shape, property) pairs than the megamorphic cache
// has entries.
func TestBaselineMegamorphicPropertyCache(t *testing.T) {
	t.Parallel()

	var collisionRead, collisionWrite strings.Builder

	for j := range 40 {
		fmt.Fprintf(&collisionRead, "o.p%d + ", j)
	}

	for _, j := range []int{0, 13, 27, 39} {
		fmt.Fprintf(&collisionWrite, "o.p%d = v + %d; ", j, j)
	}

	cases := []struct {
		name   string
		n, gc  int
		src    string
		strict bool
	}{
		{
			name: "RepeatedReadsAfterSaturation",
			n:    24,
			gc:   2,
			src: `
				function read(o) { return o.x; }
				const warm = Array.from({length: 8}, (_, i) => ({["p" + i]: i, x: i}));
				function step(i) {
					const out = warm.map(read);
					let calls = 0;
					function repeat(o) {
						for (let k = 0; k < 8; k++) out.push(read(o));
					}
					const base = {x: i};
					const mid = Object.create(base);
					const o = Object.create(mid);
					o.y = i + 1;
					repeat(o);
					base.x = "new" + i;
					repeat(o);
					Object.defineProperty(mid, "x", {
						configurable: true,
						get() { return this.y + ++calls; },
						set(v) { this.y = v; }
					});
					o.x = 42;
					repeat(o);
					delete mid.x;
					repeat(o);
					delete base.x;
					repeat(o);
					base.x = 17;
					repeat(o);
					o.x = 23;
					repeat(o);
					delete o.x;
					repeat(o);
					Object.setPrototypeOf(mid, new Proxy(base, {
						get(target, key, receiver) { return receiver.y + ++calls; }
					}));
					repeat(o);
					Object.setPrototypeOf(o, {x: 91});
					repeat(o);
					String.prototype.x = i;
					repeat("abc");
					Object.defineProperty(String.prototype, "x", {
						configurable: true, get() { return this.length + ++calls; }
					});
					repeat("abc");
					delete String.prototype.x;
					repeat("abc");
					return JSON.stringify([out, calls]);
				}
			`,
		},
		{
			name: "OwnHitsAndWrites",
			n:    40,
			src: `
				function mk(k) { const o = {}; for (let j = 0; j < k; j++) o["p" + j] = j; o.x = k; o.y = -k; return o; }
				const objs = [];
				for (let k = 0; k < 10; k++) objs.push(mk(k));
				objs.push({ x: 1, y: 2 }, { y: 3, x: 4 }, { a: 1, x: 5, y: 6 }, [7, 8]);
				objs[objs.length - 1].x = 9; objs[objs.length - 1].y = 10;
				function rd(o) { return o.x * 2 + o.y; }
				function wr(o, v) { o.x = v; return o.x; }
				function step(i) {
					let s = 0;
					for (let j = 0; j < objs.length; j++) { s += rd(objs[j]); s += wr(objs[j], i + j); }
					return JSON.stringify([s, objs.map(o => o.x)]);
				}
			`,
		},
		{
			name: "PrototypeHitsShadowingAndChainMutation",
			n:    80,
			src: `
				class A { m() { return "A" + this.v; } get g() { return "gA" + this.v; } }
				A.prototype.k = 1;
				class B extends A {}
				class C extends B { m() { return "C" + this.v; } }
				class D extends C {}
				class E extends D {}
				class F extends E {}
				const ctors = [A, B, C, D, E, F];
				function make(i) { const o = new ctors[i % 6](); o.v = i; if (i % 4 === 0) o["extra" + (i % 3)] = i; return o; }
				const objs = [];
				for (let i = 0; i < 24; i++) objs.push(make(i));
				function call(o) { return o.m(); }
				function rk(o) { return o.k; }
				function rg(o) { return o.g; }
				function rz(o) { return o.zz; }
				function step(i) {
					if (i === 20) C.prototype.k = 30;
					if (i === 25) objs[5].k = "own";
					if (i === 30) A.prototype.k = 2;
					if (i === 35) delete C.prototype.k;
					if (i === 40) Object.prototype.zz = "zz";
					if (i === 45) delete Object.prototype.zz;
					if (i === 50) Object.setPrototypeOf(D.prototype, A.prototype);
					if (i === 55) Object.defineProperty(A.prototype, "g", { get() { return "g2" + this.v; }, configurable: true });
					if (i === 60) B.prototype.m = function () { return "B" + this.v; };
					if (i === 65) Object.setPrototypeOf(objs[7], C.prototype);
					if (i === 70) { A.prototype.zz = "a-zz"; objs[9].zz = "own-zz"; }
					const r = [];
					for (const o of objs) r.push(call(o), rk(o), rg(o), rz(o));
					return JSON.stringify(r);
				}
			`,
		},
		{
			name: "GettersOwnAndInheritedAndChainChangingGetter",
			n:    60,
			src: `
				let hits = 0;
				function P() {}
				Object.defineProperty(P.prototype, "acc", {
					get() { hits++; if (hits === 50) P.prototype.acc2 = "late"; return this.base + hits; },
					configurable: true,
				});
				function mk(i) {
					const o = Object.create(P.prototype);
					o.base = i;
					for (let j = 0; j < i % 6; j++) o["q" + j] = j;
					if (i % 5 === 0) Object.defineProperty(o, "acc", { get() { return "own" + this.base; }, configurable: true });
					return o;
				}
				const objs = Array.from({ length: 12 }, (_, i) => mk(i));
				function ra(o) { return o.acc; }
				function ra2(o) { return o.acc2; }
				function step(i) {
					if (i === 30) Object.defineProperty(objs[3], "acc", { value: "data", writable: true, configurable: true });
					if (i === 40) Object.defineProperty(P.prototype, "acc", { get: undefined, configurable: true });
					if (i === 45) Object.defineProperty(P.prototype, "acc", { get() { return "again" + this.base; }, configurable: true });
					const r = [];
					for (const o of objs) r.push(ra(o), ra2(o));
					return JSON.stringify([r, hits]);
				}
			`,
		},
		{
			name:   "DeletionDictionaryModeAndNonWritable",
			n:      50,
			strict: true,
			src: `
				"use strict";
				function mk(i) { const o = { a: i, b: i + 1, c: i + 2, d: i + 3 }; for (let j = 0; j < i % 5; j++) o["e" + j] = j; return o; }
				const objs = Array.from({ length: 12 }, (_, i) => mk(i));
				const proto = { b: "protoB", c: "protoC" };
				function rb(o) { return o.b; }
				function rc(o) { return o.c; }
				function wc(o, v) { o.c = v; return o.c; }
				function step(i) {
					if (i === 10) { delete objs[1].b; delete objs[2].a; }
					if (i === 15) Object.setPrototypeOf(objs[1], proto);
					if (i === 20) { delete objs[4].c; objs[4].c = "readded"; }
					if (i === 25) Object.defineProperty(objs[6], "c", { writable: false });
					if (i === 30) Object.freeze(objs[7]);
					if (i === 35) { for (let j = 0; j < 30; j++) objs[9]["z" + j] = j; for (let j = 0; j < 30; j++) delete objs[9]["z" + j]; }
					if (i === 40) { delete objs[10].c; Object.setPrototypeOf(objs[10], proto); }
					const r = [];
					for (const o of objs) {
						let w;
						try { w = wc(o, i); } catch (e) { w = e.name; }
						r.push(rb(o), rc(o), w);
					}
					return JSON.stringify(r);
				}
			`,
		},
		{
			name: "MoreShapePropertyPairsThanCacheEntries",
			n:    12,
			src: `
				const objs = [];
				for (let k = 0; k < 200; k++) {
					const o = {};
					o["s" + k] = k;
					for (let j = 0; j < 40; j++) o["p" + j] = k * 100 + j;
					objs.push(o);
				}
				function rall(o) { return ` + collisionRead.String() + ` 0; }
				function wsome(o, v) { ` + collisionWrite.String() + ` }
				function rabsent(o) { return o.nope === undefined ? 1 : 0; }
				function step(i) {
					let s = 0;
					for (const o of objs) { s += rall(o) + rabsent(o); if (i % 3 === 0) wsome(o, i); }
					return String(s);
				}
			`,
		},
		{
			name: "RebuiltLayoutsAndFreshPrototypesAcrossGC",
			n:    40,
			gc:   1,
			src: `
				function callM(o) { return o.m(); }
				function rtag(o) { return o.tag; }
				function rxy(o) { return o.x + o.y; }
				function step(i) {
					function K(v) { this.v = v; this.w = v * 2; }
					K.prototype.m = (i % 2) ? function () { return this.v; } : function () { return -this.w; };
					K.prototype.tag = "t" + i;
					const ks = [];
					for (let j = 0; j < 6; j++) ks.push(new K(j));
					const pts = [];
					for (let j = 0; j < 6; j++) { const p = {}; p.x = j; p.y = j + i; if (j % 2) p.z = j; pts.push(p); }
					return JSON.stringify([ks.map(callM), ks.map(rtag), pts.map(rxy)]);
				}
			`,
		},
	}

	tiers := []struct {
		name string
		cfg  aot.EvalConfig
	}{
		{"Tier1", aot.EvalConfig{DisableSpeculate: true}},
		{"Tier1.5", aot.EvalConfig{SpeculateThreshold: 4}},
	}

	for _, tc := range cases {
		for _, tier := range tiers {
			t.Run(tc.name+"/"+tier.name, func(t *testing.T) {
				t.Parallel()

				cfg := tier.cfg
				cfg.Filename = tc.name + ".js"
				cfg.NonStrict = !tc.strict
				stepParity(t, tc.src, tc.n, tc.gc, cfg)
			})
		}
	}
}
