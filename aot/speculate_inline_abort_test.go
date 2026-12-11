package aot_test

import (
	"testing"

	"github.com/ironpark/qngg/aot/internal/baseline"
	"github.com/stretchr/testify/assert"
)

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

	before := baseline.InlineOwnLengthSites()
	_, st := evalDiffParity(t, script, "inline_own_length.js")

	assert.Positive(t, st.InlinedCallSites)
	assert.Positive(t, baseline.InlineOwnLengthSites()-before, "the inlined get_length must have an own-property path")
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

	_, st := evalDiffParity(t, script, "inline_string_truthy.js")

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

	_, st := evalDiffParity(t, script, "inline_push_grow.js")

	assert.Positive(t, st.InlinedCallSites)
}
