package aot_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestSpeculateMathPowCFuncIntrinsic checks Math.pow and the other
// JS_CFUNC_f_f / JS_CFUNC_f_f_f builtins (direct __indirect_function_table
// calls) bit-for-bit against the interpreter, both in hot callers and inside
// inlined methods, including the ECMAScript edge cases of Number::exponentiate,
// non-numeric arguments with valueOf side effects, wrong arities and
// monkeypatched / swapped builtins.
func TestSpeculateMathPowCFuncIntrinsic(t *testing.T) {
	const script = `
	(function() {
		const f64 = new Float64Array(1);
		const u32 = new Uint32Array(f64.buffer);
		function bits(v) {
			if (typeof v !== "number") return typeof v + ":" + String(v);
			if (Object.is(v, -0)) return "-0";
			f64[0] = v;
			return u32[1].toString(16) + "." + u32[0].toString(16);
		}

		function pow(a, b) { return Math.pow(a, b); }
		function powHalf(x) { return Math.pow(x, 0.5); }
		function powTen(x) { return Math.pow(10, x); }
		function powSq(x) { return Math.pow(x, 2); }
		function atan2(y, x) { return Math.atan2(y, x); }
		function unary(x) {
			return [Math.sin(x), Math.cos(x), Math.exp(x), Math.log(x), Math.round(x),
				Math.sign(x), Math.cbrt(x), Math.fround(x), Math.log2(x), Math.expm1(x)];
		}
		function pow1(a) { return Math.pow(a); }
		function pow3(a, b, c) { return Math.pow(a, b, c); }

		function Material(gloss, transparency) {
			this.gloss = gloss;
			this.transparency = transparency;
		}
		Material.prototype.shininess = function() {
			return Math.pow(10, this.gloss + 1);
		};
		Material.prototype.shade = function(x) {
			return 0.5 * Math.pow(this.transparency, 0.5) + Math.sin(x);
		};
		function shadeAll(m, x) {
			return m.shininess() + m.shade(x);
		}

		const out = [];
		let warm = 0;
		const mat = new Material(2, 0.25);
		for (let i = 0; i < 64; i++) {
			warm += pow(i * 0.37, 1.7) + powHalf(i + 0.5) + powTen(i % 7) + powSq(i * 1.1);
			warm += atan2(i, 3.5) + unary(i * 0.25 + 0.1)[0];
			warm += shadeAll(mat, i * 0.1);
		}
		out.push("warm=" + bits(warm));

		const vals = [0, -0, 1, -1, 0.5, -0.5, 2, -2, 3, -3, 10, 1e-310, -1e-310,
			1e308, -1e308, Infinity, -Infinity, NaN, 0.1, 1.0000000000000002,
			0.9999999999999999, 2147483647, -2147483648, 4294967296, 1 / 3, Math.PI];
		const exps = [0, -0, 1, -1, 0.5, -0.5, 2, -2, 3, 1 / 3, 0.1, 1e10, -1e10,
			Infinity, -Infinity, NaN, 1023, 1024, -1074, -1075, 2.5, 31, 32, 53];
		const rows = [];
		for (const a of vals) {
			const r = [];
			for (const b of exps) r.push(bits(pow(a, b)));
			r.push(bits(powHalf(a)), bits(powTen(a)), bits(powSq(a)), bits(atan2(a, 0.75)), bits(atan2(-0, a)));
			r.push(unary(a).map(bits).join(","));
			rows.push(r.join(" "));
		}
		out.push(rows.join("\n"));

		// The specific cases spelled out by ECMAScript Number::exponentiate.
		out.push("spec=" + [
			pow(-0, 0.5), powHalf(-0), powHalf(-Infinity), Math.sqrt(-Infinity),
			pow(1, Infinity), pow(-1, Infinity), pow(1, -Infinity), pow(-1, -Infinity), pow(1, NaN),
			pow(NaN, 0), pow(NaN, -0), pow(-8, 1 / 3), pow(-2, 0.5), pow(-0, -1), pow(-0, -2),
			pow(-0, 3), pow(-Infinity, 3), pow(-Infinity, -3), pow(-Infinity, 2), pow(0, -Infinity),
		].map(bits).join(","));

		// int32 results come back as numbers usable by integer code.
		out.push("int=" + (powSq(3) | 0) + "," + (pow(2, 10) + 1) + "," + typeof pow(2, 31));

		// Non-numeric arguments: ToNumber with side effects runs exactly once.
		let calls = 0;
		const vo = { valueOf() { calls++; return 3; } };
		out.push("vo=" + bits(pow(vo, 2)) + "/" + bits(pow(2, vo)) + "/" + bits(atan2(vo, vo)) + ":" + calls);
		out.push("conv=" + [pow("2", "3"), pow(true, 2), pow(null, 0), pow(undefined, 1), pow([4], [0.5]),
			unary("1")[2], unary(null)[0], unary(undefined)[1]].map(bits).join(","));
		out.push("big=" + (function() { try { return pow(2n, 2); } catch (e) { return e.constructor.name; } })());
		out.push("sym=" + (function() { try { return pow(Symbol(), 2); } catch (e) { return e.constructor.name; } })());
		out.push("arity=" + [pow1(2), pow1(-0), pow3(2, 3, 4)].map(bits).join(","));
		out.push("inline=" + bits(shadeAll(mat, 0.3)) + "," + bits(shadeAll(new Material(-1, -0), -0)) + "," +
			bits(shadeAll(new Material(Infinity, NaN), 1)));
		out.push("inlineVo=" + bits(shadeAll(new Material(vo, vo), 0)) + ":" + calls);

		// Monkeypatching and swapping builtins takes effect immediately.
		const origPow = Math.pow;
		const origAtan2 = Math.atan2;
		const origSin = Math.sin;
		Math.pow = function(a, b) { return "patched:" + a + "^" + b; };
		out.push("patched=" + pow(2, 3) + "|" + powHalf(4) + "|" + shadeAll(mat, 0));
		Math.pow = origAtan2;
		Math.atan2 = origPow;
		out.push("swapped=" + bits(pow(1, 2)) + "," + bits(atan2(2, 10)) + "," + bits(powTen(3)));
		Math.pow = origPow;
		Math.atan2 = origAtan2;
		Math.sin = Math.cos;
		out.push("sinCos=" + bits(unary(0)[0]) + "," + bits(shadeAll(mat, 0)));
		Math.sin = origSin;
		delete Math.pow;
		out.push("deleted=" + (function() { try { return pow(2, 2); } catch (e) { return e.constructor.name; } })());
		Math.pow = origPow;
		out.push("restored=" + bits(pow(2, 0.5)) + "," + bits(powHalf(2)) + "," + bits(shadeAll(mat, 0.3)));

		return out.join(";");
	})()
	`

	want := evalInterpString(t, script)
	got, st := evalAOTSpecString(t, "math_pow_cfunc.js", script)
	assert.Equal(t, want, got)
	assert.Positive(t, st.SpeculatedFunctions, "expected Math.pow callers to upgrade to Tier 1.5")
	pendingO2(t, o2Inlining).Positive(st.InlinedCallSites, "expected Material methods to inline")
}
