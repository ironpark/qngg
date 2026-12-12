package aot_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/ironpark/qngg/aot"
	"github.com/ironpark/qngg/aot/internal/baseline"
)

// evalInlinePathParity runs script like evalDiffParity and checks that
// Tier 1.5 compiled inline path p for it.
func evalInlinePathParity(t *testing.T, script, filename string, p baseline.InlinePath) aot.BaselineStats {
	t.Helper()

	before := baseline.InlinePathSites(p)
	_, st := evalDiffParity(t, script, filename)

	// O2 takes every function it inlines as much as Tier 1.5 in that mode
	// (tail calls included since M4d): Tier 1.5's paths may not run.
	if aot.MIRO2Enabled() && aot.MIRO2All() {
		t.Logf("MIR O2 (all): Tier 1.5 inline path %v not checked", p)

		return st
	}

	assert.Positive(t, baseline.InlinePathSites(p)-before, "the inlined body must compile the path instead of aborting")

	return st
}

// An inlined method reading this.length of a plain object (esprima's
// Scanner.eof) used to abort the inlined body on every call: get_length's
// inline paths only knew arrays and strings.
func TestSpecInlineOwnLengthParity(t *testing.T) {
	const script = `
		function Scanner(src) { this.source = src; this.index = 0; this.length = src.length; }
		Scanner.prototype.eof = function () { return this.index >= this.length; };
		function scan(s) { var n = 0; while (!s.eof()) { s.index++; n++; } return n; }
		function lenOf(o) { return o.len(); }
		function Box(v) { this.length = v; }
		Box.prototype.len = function () { return this.length; };

		var t = 0, u = [];
		for (var k = 0; k < 300; k++) t += scan(new Scanner("abcdefghij".slice(k % 7)));
		for (var k = 0; k < 300; k++) u.push(lenOf(new Box(k % 3 ? k : "s" + k)));
		// Other receivers reaching the inlined body: arrays, strings, an
		// object of another shape, and a getter.
		var odd = [[1, 2, 3], "abcd", { length: 9, x: 1 }, { get length() { return 42; } }];
		for (var k = 0; k < odd.length; k++) u.push(Box.prototype.len.call(odd[k]), lenOf({ len: Box.prototype.len, length: k }));
		t + ":" + u.join(",");
	`

	st := evalInlinePathParity(t, script, "inline_own_length.js", baseline.InlinePathOwnLength)

	assert.Positive(t, st.InlinedCallSites)
}

// babel's Buffer.hasContent returns `... || !!this._last`, where _last is a
// one-character string: the inlined to-boolean aborted on every string.
func TestSpecInlineStringTruthinessParity(t *testing.T) {
	const script = `
		function Buf() { this._queue = []; this._last = ""; }
		Buf.prototype.hasContent = function () { return this._queue.length > 0 || !!this._last; };
		Buf.prototype.empty = function () { return !this._last; };
		function check(b) { return b.hasContent() ? 1 : 0; }
		function check2(b) { return b.empty() ? 1 : 0; }

		var b = new Buf(), n = 0, m = 0;
		var vals = ["", "x", "abc".slice(1), "a" + "b".repeat(3), Symbol("s"), 0, 1, null, {}, 0.5, NaN, -0];
		for (var i = 0; i < 2000; i++) {
			b._last = vals[i % vals.length];
			n += check(b);
			m += check2(b);
		}
		b._last = 10n;
		n + ":" + m + ":" + check(b) + check2(b);
	`

	st := evalInlinePathParity(t, script, "inline_string_truthy.js", baseline.InlinePathStringTruthy)

	assert.Positive(t, st.InlinedCallSites)
}

// DeltaBlue's OrderedCollection.add pushes onto an array that grows: the
// inlined push intrinsic used to abort whenever the array was full.
func TestSpecInlinePushGrowParity(t *testing.T) {
	const script = `
		function Coll() { this.elms = new Array(); }
		Coll.prototype.add = function (e) { this.elms.push(e); };
		function fill(c, n) { for (var i = 0; i < n; i++) c.add(i * 2); return c.elms.length; }

		var r = [];
		for (var k = 0; k < 300; k++) {
			var c = new Coll();
			r.push(fill(c, k % 40));
			if (k % 50 === 0) r.push(c.elms.join("|"));
		}
		// A frozen array and a non-array receiver take the generic push.
		var f = new Coll(); fill(f, 3); Object.freeze(f.elms);
		try { f.add(1); } catch (e) { r.push(e instanceof TypeError); }
		var g = new Coll(); g.elms = { length: 0, push: Array.prototype.push }; fill(g, 5);
		r.push(g.elms.length, g.elms[4]);
		r.join(",");
	`

	st := evalInlinePathParity(t, script, "inline_push_grow.js", baseline.InlinePathPushGrow)

	assert.Positive(t, st.InlinedCallSites)
}

// babel's Scope.getOwnBinding returns this.bindings[name], a string-keyed
// read of a dictionary object: the inlined get_array_el only knew int keys.
func TestSpecInlineStringKeyGetParity(t *testing.T) {
	const script = `
		function Scope(parent) { this.bindings = Object.create(null); this.parent = parent; }
		Scope.prototype.getOwnBinding = function (name) { return this.bindings[name]; };
		function lookup(s, name) { var b = s.getOwnBinding(name); return b === undefined ? "-" : b; }

		var root = new Scope(null), out = [];
		var names = ["a", "b", "longer_name", "7", "0", "4294967295", "xé", "中", "toString", "__proto__", "missing" + 1];
		for (var i = 0; i < names.length; i++) if (i % 3) root.bindings[names[i]] = i * 10;
		root.bindings["k" + "ey"] = { v: 1 };
		for (var r = 0; r < 200; r++) {
			for (var i = 0; i < names.length; i++) out.push(lookup(root, names[i]));
			out.push(lookup(root, "key").v, lookup(root, "nope" + r));
		}
		// Receivers the helper declines: inherited getters, proxies, arrays,
		// string objects; and non-string keys.
		var proto = { get g() { return "getter"; } };
		var withProto = new Scope(null); withProto.bindings = Object.create(proto);
		var tail = [lookup(withProto, "g"), lookup(withProto, "h")];
		var px = new Scope(null); px.bindings = new Proxy({}, { get: function (t, k) { return "px:" + String(k); } });
		tail.push(lookup(px, "q"));
		var arr = new Scope(null); arr.bindings = [5, 6, 7];
		tail.push(lookup(arr, "1"), lookup(arr, "length"), lookup(arr, 2));
		var so = new Scope(null); so.bindings = new String("hey");
		tail.push(lookup(so, "1"), lookup(so, "length"));
		var obj = new Scope(null); obj.bindings = { 1.5: "f", true: "t" };
		tail.push(lookup(obj, 1.5), lookup(obj, true), lookup(obj, Symbol.iterator));
		out.length + ":" + out.slice(0, 13).join(",") + ":" + tail.join(",");
	`

	st := evalInlinePathParity(t, script, "inline_string_key_get.js", baseline.InlinePathStringKeyGet)

	assert.Positive(t, st.InlinedCallSites)
}

// esprima's Parser.match reads this.lookahead.type of tokens built by
// different scanner functions (different shapes): the inlined field load had
// no feedback for a polymorphic IC and aborted on every call.
func TestSpecInlinePolyOwnFieldParity(t *testing.T) {
	const script = `
		function P() { this.lookahead = null; }
		P.prototype.match = function (v) { return this.lookahead.type === 7 && this.lookahead.value === v; };
		P.prototype.kind = function () { return this.lookahead.type * 100 + this.lookahead.flag; };
		function check(p, v) { return p.match(v) ? 1 : 0; }
		function kind(p) { return p.kind(); }

		function tokA(i) { return { type: 7, value: "(", start: i }; }
		function tokB(i) { return { type: 3, value: "id" + i, start: i, end: i + 2 }; }
		function tokC(i) { return { value: ")", octal: false, type: 7 }; }
		function tokF(i) { return { start: i, value: "(", type: 7 }; }
		var makers = [tokA, tokB, tokC, tokF], toks = [];
		for (var i = 0; i < 400; i++) toks.push(makers[i % 4](i));

		// type and flag sit at different slots in different shapes, between
		// other numbers: a load from the wrong slot gives a wrong number.
		function numA(i) { return { type: 1, flag: 2, start: i }; }
		function numB(i) { return { flag: 3, type: 4, start: i, end: i }; }
		function numC(i) { return { start: i, end: i, type: 5, flag: 6 }; }
		function numD(i) { return { end: i, flag: 7, start: i, type: 8 }; }
		var nmakers = [numA, numB, numC, numD], nums = [];
		for (var i = 0; i < 400; i++) nums.push(nmakers[i % 4](i));

		var p = new P(), q = new P(), n = 0, s = 0;
		for (var i = 0; i < 4000; i++) {
			p.lookahead = toks[i % 400];
			q.lookahead = nums[i % 400];
			n += check(p, "(") + check(p, ")");
			s += kind(q);
		}
		// Shapes not seen in training, an inherited field and a getter.
		var tail = [];
		var extra = [
			function (i) { return { start: i, type: 7, value: "(", flag: 9 }; },
			function () { var o = Object.create({ type: 7 }); o.value = "("; o.flag = 8; return o; },
			function () { return { get type() { return 7; }, value: "(", flag: 7 }; },
		];
		for (var i = 0; i < extra.length; i++) { p.lookahead = extra[i](i); tail.push(check(p, "("), check(p, "x"), kind(p)); }
		n + ":" + s + ":" + tail.join(",");
	`

	before := baseline.InlinePathSites(baseline.InlinePathPolyOwnFieldSlots)
	st := evalInlinePathParity(t, script, "inline_poly_field.js", baseline.InlinePathPolyOwnField)

	// As in evalInlinePathParity: O2 inlines kind's call in that mode.
	if !aot.MIRO2Enabled() || !aot.MIRO2All() {
		assert.Positive(t, baseline.InlinePathSites(baseline.InlinePathPolyOwnFieldSlots)-before,
			"type and flag sit at different slots in different shapes")
	}

	assert.Positive(t, st.InlinedCallSites)
}

// RayTrace's Material.wrapUp takes t % 2.0 of a float: the inlined % handled
// only two non-negative int32s and aborted the body on every call.
func TestSpecInlineFloatModParity(t *testing.T) {
	const script = `
		var M = { wrapUp: function (t) { t = t % 2.0; if (t < -1) t += 2.0; if (t >= 1) t -= 2.0; return t; } };
		function mod(a, b) { return a % b; }
		var O = { mod: mod };
		function f(m, t) { return m.wrapUp(t); }
		function g(a, b) { return O.mod(a, b); }

		var s = 0;
		for (var i = 0; i < 4000; i++) { s += f(M, i * 0.37 - 700) + g(i, 7) + g(i * 1.5, 2.25); }
		var cases = [[5.5, 2], [-5.5, 2], [-4, 2], [4, -3], [-2147483648, -1], [1, 0], [0, 5], [-0, 5],
			[Infinity, 2], [2, Infinity], [NaN, 1], [1e300, 3.7], [7, 2], [-7, 2], ["8", 3]];
		var out = [];
		for (var i = 0; i < cases.length; i++) {
			var r = g(cases[i][0], cases[i][1]);
			out.push(Object.is(r, -0) ? "-0" : String(r));
		}
		s.toFixed(6) + ":" + out.join(",");
	`

	st := evalInlinePathParity(t, script, "inline_float_mod.js", baseline.InlinePathFloatMod)

	assert.Positive(t, st.InlinedCallSites)
}

// esprima's Parser.match compares the value of a scanned punctuator (a
// fresh string) with a literal of the same length: the inlined === settled
// only identical strings, different lengths and two atoms, and aborted the
// body for every other pair.
func TestSpecInlineStringEqualityParity(t *testing.T) {
	const script = `
		function P(src) { this.src = src; this.tok = null; }
		P.prototype.match = function (v) { return this.tok.type === 7 && this.tok.value === v; };
		P.prototype.differs = function (v) { return this.tok.value != v; };
		function m(p, v) { return p.match(v); }
		function d(p, v) { return p.differs(v); }

		var src = "(){}[];,<>+-*/%&|^!~?:=.";
		var p = new P(src), n = 0, k = 0;
		for (var i = 0; i < 6000; i++) {
			var j = i % src.length;
			p.tok = { type: 7, value: src.slice(j, j + 1) + (i % 5 == 0 ? "=" : "") };
			if (m(p, "(")) n++;
			if (m(p, ")")) n++;
			if (m(p, "+=")) n++;
			if (d(p, "é")) k++;
			if (d(p, "-=")) k++;
		}
		p.tok = { type: 7, value: "Ā" };
		n + ":" + k + ":" + m(p, "Ā") + d(p, "ā") + m(p, 7);
	`

	st := evalInlinePathParity(t, script, "inline_string_eq.js", baseline.InlinePathStringEq)

	assert.Positive(t, st.InlinedCallSites)
}

// buble's Chunk.toString returns this.intro + this.content + this.outro:
// the inlined + handled only numbers and aborted the body for strings.
func TestSpecInlineStringConcatParity(t *testing.T) {
	const script = `
		function Chunk(i) { this.intro = i % 3 ? "" : "/*" + i + "*/"; this.content = "x" + i; this.outro = i % 2 ? ";" : ""; }
		Chunk.prototype.toString = function () { return this.intro + this.content + this.outro; };
		Chunk.prototype.append = function (s) { this.outro = this.outro + s; };
		function str(c) { return c.toString(); }
		function app(c, s) { c.append(s); }

		var out = 0, last = "";
		var chunks = [];
		for (var i = 0; i < 300; i++) chunks.push(new Chunk(i));
		for (var k = 0; k < 40; k++) {
			for (var i = 0; i < chunks.length; i++) { last = str(chunks[i]); out += last.length; }
		}
		var big = new Chunk(1);
		for (var i = 0; i < 400; i++) app(big, "abcdefghijklmnopqrstuvwxyz0123456789"); // grows into a rope
		var odd = new Chunk(2);
		odd.content = 42; // number + string goes through the generic path
		var wide = new Chunk(3);
		wide.content = "é中";
		out + ":" + last + ":" + str(big).length + ":" + str(odd) + ":" + str(wide) + ":" + str(big).slice(-40);
	`

	st := evalInlinePathParity(t, script, "inline_string_concat.js", baseline.InlinePathStringConcat)

	assert.Positive(t, st.InlinedCallSites)
}
