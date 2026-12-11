package aot_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// Tier 1.5 constant-shape property access (baseline/ic_const.go): the
// monomorphic sites compile to a constant shape check and slot offset in
// front of the inline cache.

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
