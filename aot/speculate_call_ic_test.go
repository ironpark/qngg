package aot_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSpeculateStringCharCodeAtIntrinsic(t *testing.T) {
	t.Parallel()

	const script = `
	(function() {
		function codeAt(s, i) {
			return s.charCodeAt(i);
		}
		function sumCodes(s) {
			let sum = 0;
			for (let i = 0; i < s.length; i++) {
				sum += s.charCodeAt(i);
			}
			return sum;
		}
		function sliceMethod(s, a, b) {
			return s.slice(a, b);
		}

		// Warm up both 8-bit ASCII and 16-bit UTF-16 flat strings.
		const ascii = "Hello, QuickJS!";
		const utf16 = "한글😀A";
		let warm = 0;
		for (let i = 0; i < 60; i++) {
			warm += codeAt(ascii, i % ascii.length);
			warm += codeAt(utf16, i % utf16.length);
		}
		for (let i = 0; i < 40; i++) {
			warm += sumCodes(ascii) + sumCodes(utf16);
		}

		const out = [];
		out.push("warm=" + warm);

		// In-bounds 8-bit and 16-bit (including surrogate pair code units).
		out.push("ascii0=" + codeAt(ascii, 0) + "," + codeAt(ascii, ascii.length - 1));
		out.push("utf16=" + codeAt(utf16, 0) + "," + codeAt(utf16, 1) + "," +
			codeAt(utf16, 2) + "," + codeAt(utf16, 3) + "," + codeAt(utf16, 4));

		// Out-of-bounds negative and >= length -> NaN.
		out.push("oob=" + Number.isNaN(codeAt(ascii, -1)) + "," +
			Number.isNaN(codeAt(ascii, ascii.length)) + "," +
			Number.isNaN(codeAt(utf16, 99)));

		// Rope string (concatenation of long non-empty parts).
		const partA = "abcdefghijklmnopqrstuvwxyz0123456789";
		const partB = "ABCDEFGHIJKLMNOPQRSTUVWXYZ9876543210";
		const rope = partA + partB;
		out.push("rope=" + codeAt(rope, 0) + "," + codeAt(rope, 36) + "," + codeAt(rope, 71));

		// Sliced string (JS_STRING_KIND_SLICE).
		const sliced = (partA + partB + partA).slice(5, 45);
		out.push("slice=" + codeAt(sliced, 0) + "," + codeAt(sliced, 31) + "," + codeAt(sliced, 39));

		// Non-int32 index: float, NaN, undefined, object with valueOf side effect.
		let calls = 0;
		const idxObj = { valueOf() { calls++; return 2; } };
		out.push("nonint=" + codeAt(ascii, 1.9) + "," + codeAt(ascii, NaN) + "," +
			codeAt(ascii, undefined) + "," + codeAt(ascii, idxObj) + ",calls=" + calls);

		// Boxed String object receiver (must fall back cleanly).
		const boxed = new String("XYZ");
		out.push("boxed=" + codeAt(boxed, 1));

		// Non-intrinsic primitive string method IC.
		let sl = "";
		for (let i = 0; i < 40; i++) {
			sl = sliceMethod(ascii, 0, 5);
		}
		out.push("strIC=" + sl);

		// Monkey-patch String.prototype.charCodeAt after Tier 1.5 install.
		const orig = String.prototype.charCodeAt;
		String.prototype.charCodeAt = function(i) { return 9000 + i; };
		out.push("patched=" + codeAt(ascii, 3));
		String.prototype.charCodeAt = orig;

		return out.join("|");
	})()
	`

	want := evalInterpString(t, script)
	got, st := evalAOTSpecString(t, "string_charcodeat.js", script)
	assert.Equal(t, want, got)
	assert.Positive(t, st.SpeculatedFunctions, "expected charCodeAt callers to upgrade to Tier 1.5")
}

func TestSpeculateStandaloneCallSiteIC(t *testing.T) {
	t.Parallel()

	const script = `
	(function() {
		// 1. Monomorphic local/arg callback (inline-eligible).
		function applyMono(fn, x) {
			return fn(x) + 1;
		}
		function dbl(v) { return v * 2; }

		// 2. 3-way polymorphic callback (inline-eligible + 4th/5th bailout).
		function applyPoly(fn, a, b) {
			return fn(a, b);
		}
		function add(a, b) { return a + b; }
		function sub(a, b) { return a - b; }
		function mul(a, b) { return a * b; }
		function div(a, b) { return (a / b) | 0; }

		// 3. Closure callback (captures outer var) passed via arg.
		let factor = 3;
		const scaled = function(v) { return v * factor; };
		function applyClosure(fn, x) {
			return fn(x);
		}

		// 4. Larger non-inlineable callback (contains a loop -> DirectCalls / PolyDirectCalls).
		function bigSumA(n) {
			let s = 0;
			for (let i = 0; i < n; i++) s += i;
			return s;
		}
		function bigSumB(n) {
			let s = 1;
			for (let i = 1; i <= n; i++) s += i * 2;
			return s;
		}
		function dispatchBig(fn, n) {
			return fn(n) + 7;
		}

		let mSum = 0;
		for (let i = 0; i < 60; i++) {
			mSum += applyMono(dbl, i);
		}

		const polyFns = [add, sub, mul];
		let pSum = 0;
		for (let i = 0; i < 90; i++) {
			pSum += applyPoly(polyFns[i % 3], i + 10, 3);
		}
		// Unseen 4th function after Tier 1.5 install must bail cleanly.
		const bailRes = applyPoly(div, 21, 4);

		let cSum = 0;
		for (let i = 0; i < 60; i++) {
			cSum += applyClosure(scaled, i);
		}
		factor = 5;
		const cAfter = applyClosure(scaled, 7);

		let bSum = 0;
		for (let i = 0; i < 60; i++) {
			bSum += dispatchBig((i & 1) === 0 ? bigSumA : bigSumB, 8);
		}

		// 5. Ephemeral closure GC / epoch invalidation safety.
		function runEphemeral(fn, x) {
			return fn(x);
		}
		function makeAdder(k) {
			return function(v) { return v + k; };
		}
		let eph = makeAdder(10);
		let eSum = 0;
		for (let i = 0; i < 50; i++) {
			eSum += runEphemeral(eph, i);
		}
		// Replace closure and allocate garbage so old closure can be freed.
		eph = makeAdder(200);
		const tmp = [];
		for (let i = 0; i < 200; i++) tmp.push({ a: i, b: i + 1 });
		const eAfter = runEphemeral(eph, 5);

		return [mSum, pSum, bailRes, cSum, cAfter, bSum, eSum, eAfter].join("|");
	})()
	`

	want := evalInterpString(t, script)
	got, st := evalAOTSpecString(t, "standalone_call_ic.js", script)
	assert.Equal(t, want, got)
	assert.Positive(t, st.SpeculatedFunctions, "expected standalone call-site callers to speculate")
	pendingO2(t, o2Inlining).Positive(st.InlinedCallSites, "expected standalone callback sites to inline")
}

func TestSpeculateInlineTypeofPredicate(t *testing.T) {
	t.Parallel()

	const script = `
	(function() {
		function isStr(x) {
			return typeof x === "string";
		}
		function isNum(x) {
			return typeof x === "number";
		}
		function typeTag(x) {
			const t = typeof x;
			if (t === "string") return 1;
			if (t === "number") return 2;
			if (t === "object") return 3;
			if (t === "function") return 4;
			if (t === "boolean") return 5;
			if (t === "undefined") return 6;
			return 0;
		}
		function classify(x) {
			return (isStr(x) ? 10 : 0) + (isNum(x) ? 20 : 0) + typeTag(x);
		}

		const samples = [
			"abc",
			"",
			42,
			3.5,
			null,
			{ a: 1 },
			[1, 2],
			function() {},
			Math.abs,
			true,
			undefined,
			Symbol("s"),
			10n,
		];

		let acc = 0;
		for (let round = 0; round < 30; round++) {
			for (let i = 0; i < samples.length; i++) {
				acc += classify(samples[i]);
			}
		}

		return acc + "|" + samples.map(classify).join(",");
	})()
	`

	want := evalInterpString(t, script)
	got, st := evalAOTSpecString(t, "inline_typeof.js", script)
	assert.Equal(t, want, got)
	pendingO2(t, o2Inlining).Positive(st.InlinedCallSites, "expected typeof helper functions to inline")
}
