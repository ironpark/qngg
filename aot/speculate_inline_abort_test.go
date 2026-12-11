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
