package aot_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// Tier 1.5 constant-shape property access (baseline/ic_const.go): the
// monomorphic sites compile to a constant shape check and slot offset in
// front of the inline cache, and a later site on the same receiver local in
// the same block may reuse an earlier check.

func TestSpeculateConstShapeGetPutPolymorphicParity(t *testing.T) {
	const script = `
		function P(a, b) { this.a = a; this.b = b; this.s = "x" + a; this.o = { k: a }; }
		P.prototype.get = function () { return this.a; };
		P.prototype.tag = "proto";
		function work(p, q) {
			var s = p.s + q.s + p.tag;
			p.o = q.o;
			return s.length + p.get() + p.o.k + q.b;
		}
		var acc = 0;
		var ps = [];
		for (var i = 0; i < 4; i++) ps.push(new P(i, i * 2));
		for (var i = 0; i < 2000; i++) acc += work(ps[i & 3], ps[(i + 1) & 3]);
		// Every site turns polymorphic after Tier 1.5 compiled it: own
		// properties at other offsets, a proto property shadowed by an own
		// one, a getter, a setter, and a proxy.
		var odd = { o: { k: 7 }, s: "odd", b: 3, tag: "own", get: function () { return 1; } };
		var acc2 = 0;
		for (var i = 0; i < 200; i++) acc2 += work(odd, ps[i & 3]) + work(ps[i & 3], odd);
		var log = [];
		var gs = { get s() { log.push("get s"); return "G"; }, set o(v) { log.push("set o"); },
			get o() { return { k: 2 }; }, b: 1, tag: "t", get: function () { return 0; } };
		acc2 += work(gs, ps[0]);
		var px = new Proxy(new P(9, 9), {
			get: function (t, k, r) { log.push("px get " + String(k)); return Reflect.get(t, k, r); },
			set: function (t, k, v, r) { log.push("px set " + String(k)); return Reflect.set(t, k, v, r); },
		});
		acc2 += work(px, ps[1]) + work(ps[1], px);
		// Back to the original shape: the constant path hits again.
		for (var i = 0; i < 100; i++) acc2 += work(ps[i & 3], ps[(i + 2) & 3]);
		acc + "," + acc2 + "," + log.join(";");
	`
	_, st := evalDiffParity(t, script, "const_shape_poly.js")
	assert.Positive(t, st.SpeculatedFunctions)
	assert.GreaterOrEqual(t, st.ConstShapeSites, 6, "own gets, the proto get and the put")
}

func TestSpeculateConstShapeProtoHitParity(t *testing.T) {
	const script = `
		function A(n) { this.n = "a" + n; }
		A.prototype.kind = "A";
		A.prototype.name = function () { return this.n; };
		function B(n) { this.n = "b" + n; }
		B.prototype.kind = "B";
		function describe(x) {
			var k = x.kind;
			return k + ":" + x.name();
		}
		var out = [];
		var as = [new A(0), new A(1)];
		for (var i = 0; i < 2000; i++) out[i & 7] = describe(as[i & 1]);
		// The prototype changes after Tier 1.5: a new shadowing property on
		// the prototype chain, a prototype swap and a changed proto value.
		A.prototype.kind = "A2";
		out.push(describe(as[0]));
		Object.setPrototypeOf(as[1], Object.assign(Object.create(A.prototype), { kind: "mid" }));
		out.push(describe(as[1]));
		var b = new B(5);
		b.name = A.prototype.name;
		out.push(describe(b));
		delete A.prototype.kind;
		out.push(describe(as[0]));
		out.join(",");
	`
	_, st := evalDiffParity(t, script, "const_shape_proto.js")
	assert.Positive(t, st.SpeculatedFunctions)
	assert.Positive(t, st.ConstShapeSites)
}

// shapeReuseScript builds a test whose hot function reads o.t, runs clobber
// (a statement in the same basic block, which mutates o only once MUT is
// set after Tier 1.5 compiled the function), then reads o.t again and
// through a small method that gets inlined. The clobber takes the object out
// of its shape so that a stale reuse of the first check reads a wrong value:
// the property moves to another slot or to the prototype.
func shapeReuseScript(clobber string) string {
	return strings.ReplaceAll(`
		var MUT = false;
		function T(i) { this.t = "own" + i; this.u = "u"; }
		T.prototype.t = "proto";
		T.prototype.id = function () { return this.u; };
		Object.defineProperty(T.prototype, "w", {
			set: function (v) { if (MUT) { delete this.t; this.t = "moved"; } },
		});
		T.prototype.add = function () { if (MUT) { delete this.t; this.t = "moved"; } };
		function redefine(o) { if (MUT) Object.defineProperty(o, "t", { get: function () { return "getter"; } }); }
		function swap(o) { if (MUT) { delete o.t; Object.setPrototypeOf(o, { t: "swapped", id: T.prototype.id }); } }
		var victim = null;
		var px = new Proxy({}, {
			get: function (tg, k) { if (MUT && victim) { delete victim.t; victim.t = "moved"; } return 1; },
		});
		var vo = { valueOf: function () { if (MUT && victim) { delete victim.t; victim.t = "moved"; } return 1; } };
		var other = { x: 1, t: "other", u: "ou", id: function () { return "oid"; },
			key: "zz", redefine: redefine, swap: swap, px: px, vo: vo };
		function hot(o, p, q) {
			victim = o;
			var a = o.t;
			CLOBBER;
			var b = o.t;
			return a + "|" + b + "|" + o.id();
		}
		var out = [];
		for (var i = 0; i < 3000; i++) { var x = new T(i & 3); out[i & 3] = hot(x, other, x); }
		MUT = true;
		other.key = "t";
		for (var i = 0; i < 4; i++) out.push(hot(new T(i), other, other));
		out.join(",");
	`, "CLOBBER", clobber)
}

func TestSpeculateShapeCheckReuseParity(t *testing.T) {
	// Controls: nothing between the two reads can change a shape, so the
	// second read reuses the first check.
	controls := map[string]string{
		"plain local store": `var c = a`,
		"pure ops":          `var c = typeof a === "string"`,
		"other receiver":    `var c = p.x`,
	}
	for name, clobber := range controls {
		t.Run("control/"+name, func(t *testing.T) {
			_, st := evalDiffParity(t, shapeReuseScript(clobber), "shape_reuse_control.js")
			pendingO2(t, o2DeoptFacts).Positive(st.ShapeChecksReused, "the second o.t must reuse the first check")
		})
	}

	// Each of these mutates o between the reads once MUT is set. A reuse
	// that ignored it would read the deleted slot (undefined) or the getter
	// pair instead of the new value.
	clobbers := map[string]string{
		"setter on the same object":  `o.w = 1`,
		"method call adding a prop":  `o.add()`,
		"delete":                     `delete o[p.key]`,
		"Object.defineProperty":      `p.redefine(o)`,
		"prototype swap":             `p.swap(o)`,
		"proxy trap on another obj":  `var c = p.px.foo`,
		"valueOf of another operand": `var c = p.vo + 1`,
		"receiver local reassigned":  `o = q; var c = 1`,
	}
	for name, clobber := range clobbers {
		t.Run("clobber/"+name, func(t *testing.T) {
			got, st := evalDiffParity(t, shapeReuseScript(clobber), "shape_reuse_clobber.js")
			assert.Positive(t, st.ConstShapeSites)
			assert.NotContains(t, got, "|undefined|")
		})
	}
}

func TestSpeculateConstShapeProtoEpochParity(t *testing.T) {
	// The receiver's shape and the holder's layout stay the same; only an
	// intermediate prototype gains a shadowing property, which only
	// rt->proto_epoch reports.
	const script = `
		function Base() {}
		Base.prototype.kind = "base";
		Base.prototype.self = function () { return this; };
		function Mid() {}
		Mid.prototype = Object.create(Base.prototype);
		function Leaf(i) { this.i = "leaf" + i; }
		Leaf.prototype = Object.create(Mid.prototype);
		function describe(x) {
			var k = x.kind;
			return k + ":" + x.self().i;
		}
		var out = [];
		var ls = [new Leaf(0), new Leaf(1)];
		for (var i = 0; i < 2000; i++) out[i & 7] = describe(ls[i & 1]);
		Mid.prototype.kind = "mid";
		out.push(describe(ls[0]));
		delete Mid.prototype.kind;
		Object.defineProperty(Mid.prototype, "kind", { get: function () { return "getter"; }, configurable: true });
		out.push(describe(ls[1]));
		out.join(",");
	`
	_, st := evalDiffParity(t, script, "const_shape_epoch.js")
	assert.Positive(t, st.SpeculatedFunctions)
	assert.Positive(t, st.ConstShapeSites)
}

func TestSpeculateConstShapePutFrozenParity(t *testing.T) {
	// A put compiled against a writable data property must not write once
	// the receiver is frozen or the property becomes read-only or an
	// accessor (all of which change the shape). Strict, so that the failed
	// writes throw (evalDiffParity's interpreter side always runs strict).
	const script = `
		"use strict";
		function P(i) { this.v = "v" + i; this.w = i; }
		P.prototype.get = function () { return this.w; };
		function set(p, x) {
			p.v = x;
			return p.get() + ":" + p.v;
		}
		var ps = [new P(0), new P(1), new P(2), new P(3)];
		var out = [];
		for (var i = 0; i < 2000; i++) out[i & 3] = set(ps[i & 3], "x" + i);
		Object.freeze(ps[0]);
		Object.defineProperty(ps[1], "v", { writable: false });
		var log = [];
		Object.defineProperty(ps[2], "v", { set: function (x) { log.push("set " + x); }, get: function () { return "acc"; } });
		Object.preventExtensions(ps[3]);
		for (var i = 0; i < 4; i++) {
			try { out.push(set(ps[i], "after" + i)); } catch (e) { out.push(e.name + ":" + ps[i].v); }
		}
		out.join(",") + "|" + log.join(";");
	`
	_, st := evalDiffParity(t, script, "const_shape_frozen.js")
	assert.Positive(t, st.SpeculatedFunctions)
	assert.Positive(t, st.ConstShapeSites)
}

func TestSpeculateConstShapeProtoEpochCell(t *testing.T) {
	// o.k is a prototype hit of a constant-shape site. Unrelated prototype
	// changes after tier-up move rt->proto_epoch; the site's epoch cell
	// revalidates the lookup and keeps the value right, and the shadowing
	// change at the end makes revalidation fail.
	const script = `
		function P() {}
		P.prototype.k = 5;
		P.prototype.get = function () { return this.v; };
		function mk(v) { var o = new P(); o.v = v; return o; }
		function run(o, n) { var s = 0; for (var i = 0; i < n; i++) s += o.k + o.get(); return s; }

		function Q() {}
		var q = new Q();

		var o = mk(3), r = 0;
		for (var k = 0; k < 200; k++) r += run(o, 20);
		Q.prototype.y = 2;
		for (var k = 0; k < 200; k++) r += run(o, 20);
		Object.prototype.z = 3;
		for (var k = 0; k < 200; k++) r += run(o, 20);
		var mid = Object.create(P.prototype);
		mid.k = 7;
		var o2 = Object.create(mid);
		o2.v = 3;
		r += run(o2, 20);
		P.prototype.k = 6;
		r += run(o, 20);
		r + q.y + q.z;
	`

	st := evalEpochCellParity(t, script, "const_shape_epoch_cell.js", true)
	// Two sites (the inlined get and the constant-shape o.k) revalidate
	// once for each of the two unrelated changes.
	assert.GreaterOrEqual(t, st.OK, 4, "the constant-shape site must revalidate through its cell")
}

func TestSpeculateConstShapeProtoLengthParity(t *testing.T) {
	// o.length compiles to get_length, a prototype hit here. get_length
	// feedback is own-only (LengthFields), so the site stays on its IC;
	// unrelated prototype changes and the final change to the holder must
	// not change the result, and nothing but the inlined get revalidates
	// (get_length names no atom for revalidation to read).
	const script = `
		var base = { length: 4 };
		function P() {}
		P.prototype = Object.create(base);
		P.prototype.get = function () { return this.v; };
		function mk(v) { var o = new P(); o.v = v; return o; }
		function run(o, n) { var s = 0; for (var i = 0; i < n; i++) s += o.length + o.get(); return s; }

		function Q() {}
		var q = new Q();

		var o = mk(3), r = 0;
		for (var k = 0; k < 200; k++) r += run(o, 20);
		Q.prototype.y = 2;
		for (var k = 0; k < 200; k++) r += run(o, 20);
		Q.prototype.z = 3;
		for (var k = 0; k < 200; k++) r += run(o, 20);
		base.length = 9;
		r += run(o, 20);
		r + q.y + q.z;
	`

	st := evalEpochCellParity(t, script, "const_shape_proto_length.js", true)
	assert.Zero(t, st.Fail, "only the inlined get revalidates, and it holds")
}
