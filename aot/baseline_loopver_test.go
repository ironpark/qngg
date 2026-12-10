package aot_test

import (
	"context"
	"testing"
	"time"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBaselineLoopVerInterruptParity(t *testing.T) {
	t.Parallel()

	src := `
		function spinBitwise(a, n) {
			let acc = 0;
			let idx = 0;
			while (--n >= 0) {
				let v = a[idx & 3] & 0x3fff;
				acc = (acc + v) & 0xfffffff;
				idx = (idx + 1) & 3;
			}
			return acc;
		}
		function spinFloat(a, n) {
			let acc = 0.0;
			for (let i = 0; i < n; i++) {
				acc += a[i & 3];
			}
			return acc;
		}
	`

	for _, fnName := range []string{"spinBitwise", "spinFloat"} {
		t.Run(fnName, func(t *testing.T) {
			t.Parallel()

			rt, err := qngg.New()
			require.NoError(t, err)
			defer func() { require.NoError(t, rt.Close()) }()

			v, b, err := aot.EvalBaseline(context.Background(), rt, src, aot.BaselineConfig{
				Filename: "loopver_interrupt.js",
			})
			require.NoError(t, err)
			v.Free()
			defer func() { require.NoError(t, b.Close()) }()

			arrVal, err := rt.Eval(context.Background(), "[1, 2, 3, 4]")
			require.NoError(t, err)
			defer arrVal.Free()

			fn, err := rt.Get(fnName)
			require.NoError(t, err)
			defer fn.Free()

			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()

			res, err := fn.Call(ctx, nil, arrVal, 2000000000)
			if res != nil {
				res.Free()
			}

			require.Error(t, err, "%s with coarsened interrupts must abort promptly on timeout", fnName)
		})
	}
}

func TestBaselineLoopVerAm3AndCountdownEndToEnd(t *testing.T) {
	t.Parallel()

	evalBaselineParity(t, "am3_countdown_e2e.js", `
		function am3(i, x, w, j, c, n) {
			var this_array = this.array;
			var w_array = w.array;
			var xl = x & 0x3fff, xh = x >> 14;
			while (--n >= 0) {
				var l = this_array[i] & 0x3fff;
				var h = this_array[i++] >> 14;
				var m = xh * l + h * xl;
				l = xl * l + ((m & 0x3fff) << 14) + w_array[j] + c;
				c = (l >> 28) + (m >> 14) + xh * h;
				w_array[j++] = l & 0xfffffff;
			}
			return c;
		}
		function zeroAndMul(a, x, n) {
			var w = { array: [] };
			var i = 2 * n;
			while (--i >= 0) w.array[i] = 0;
			var carry = am3.call(a, 0, x, w, 0, 0, n);
			var dst = { array: [] };
			for (var k = 2 * n - 1; k >= 0; --k) dst.array[k] = w.array[k];
			return [carry, dst.array[0], dst.array[n - 1], dst.array.length];
		}
		const a = { array: [] };
		for (let k = 0; k < 32; k++) a.array[k] = ((k + 1) * 1234567) & 0xfffffff;
		let out = [];
		for (let r = 0; r < 5; r++) {
			out.push(zeroAndMul(a, 9876543 + r, 32));
		}
		JSON.stringify(out);
	`, true)

	assert.True(t, true)
}

func TestBaselineLoopVerPhaseC1EndToEndWithLeakCheck(t *testing.T) {
	t.Parallel()

	src := `
		function am3(i, x, w, j, c, n) {
			var this_array = this.array;
			var w_array = w.array;
			var xl = x & 0x3fff, xh = x >> 14;
			while (--n >= 0) {
				var l = this_array[i] & 0x3fff;
				var h = this_array[i++] >> 14;
				var m = xh * l + h * xl;
				l = xl * l + ((m & 0x3fff) << 14) + w_array[j] + c;
				c = (l >> 28) + (m >> 14) + xh * h;
				w_array[j++] = l & 0xfffffff;
			}
			return c;
		}
		function bnpClamp() {
			var this_array = this.array;
			var c = this.s & 0xfffffff;
			while (this.t > 0 && this_array[this.t - 1] == c) --this.t;
		}
		function clampEarlyReturn(arr) {
			while (this.t > 0) {
				--this.t;
				if (arr[this.t] === 42) return this.t;
			}
			return -1;
		}
		function linSolve2(x, x0, y, y0, a, invC, width) {
			var currentRow = 1, lastRow = 0, nextRow = 2;
			var lastX = x[0], lastY = y[0];
			for (var i = 1; i <= width; i++) {
				lastX = x[currentRow] = (x0[currentRow] + a * (lastX + x[currentRow] + x[lastRow] + x[nextRow])) * invC;
				lastY = y[currentRow] = (y0[currentRow] + a * (lastY + y[++currentRow] + y[++lastRow] + y[++nextRow])) * invC;
			}
			return [lastX, lastY];
		}
		function pureDbl(v) { return v + v; }
		function loopPureCall(a) {
			var s = 0;
			for (var i = 0; i < a.length; i++) {
				var v = a[i];
				s += pureDbl(v);
			}
			return s;
		}

		var out = [];
		// 1. Warm am3 (Tier 1 -> Tier 1.5), then test self-aliasing (this === w), negative x, overflow, -0.
		var a = { array: [123456, 234567, 345678, 456789, 567890, 678901, 789012, 890123] };
		for (var r = 0; r < 40; r++) {
			var w = { array: [0, 0, 0, 0, 0, 0, 0, 0] };
			am3.call(a, 0, 987654 + r, w, 0, 0, 8);
		}
		var selfObj = { array: [123456, 234567, 345678, 456789] };
		out.push(am3.call(selfObj, 0, 987654, selfObj, 0, 0, 4), selfObj.array);
		var negObj = { array: [-1, -16384, 0, -0x7fffffff] };
		var negW = { array: [1, 2, 3, 4] };
		out.push(am3.call(negObj, 0, -16384, negW, 0, 0, 4), negW.array);

		// 2. Warm bnpClamp (Tier 1 -> Tier 1.5), then test mid-loop bailout, non-writable, setter, early return, RC prop.
		for (var r = 0; r < 40; r++) {
			var o = { array: [7, 0, 0, 0, 0], t: 5, s: 0 };
			bnpClamp.call(o);
			if (r === 39) out.push(o.t);
		}
		var midObj = { array: [9, 0, "0", 0, 0], t: 5, s: 0 };
		bnpClamp.call(midObj);
		out.push(midObj.t);

		var accHits = 0;
		var acc = {
			array: [9, 0, 0], s: 0, _t: 3,
			get t() { accHits++; return this._t; },
			set t(v) { accHits += 10; this._t = v; }
		};
		bnpClamp.call(acc);
		out.push(acc._t, accHits);

		var nw = { array: [9, 0, 0], s: 0 };
		Object.defineProperty(nw, "t", { value: 3, writable: false });
		var nwErr = "";
		try { bnpClamp.call(nw); } catch (e) { nwErr = e.name; }
		out.push(nwErr, nw.t);

		var er = { t: 5 };
		var erRet = clampEarlyReturn.call(er, [1, 2, 42, 4, 5]);
		out.push(erRet, er.t);

		var rcStr = { array: [0, 0], t: "2" + "_str", s: 0 };
		bnpClamp.call(rcStr);
		out.push(rcStr.t);

		// 3. Multi-array no-alias BCE: distinct, self-aliased, mid-range RC string bailout.
		for (var r = 0; r < 30; r++) {
			var x = [1, 2, 3, 4, 5, 6], x0 = [1, 1, 1, 1, 1, 1];
			var y = [2, 3, 4, 5, 6, 7], y0 = [2, 2, 2, 2, 2, 2];
			var res = linSolve2(x, x0, y, y0, 0.25, 0.5, 3);
			if (r === 29) out.push(res);
		}
		var ax = [1, 2, 3, 4, 5, 6], ax0 = [1, 1, 1, 1, 1, 1];
		out.push(linSolve2(ax, ax0, ax, ax0, 0.25, 0.5, 3));
		var bx = [1, 2, 3, 4, 5, 6], by = [2, 3, "rc_" + 99, 5, 6, 7];
		out.push(String(linSolve2(bx, ax0, by, ax0, 0.25, 0.5, 3)[1]));

		// 4. Warm pure inlined call inside versioned loop, then trigger guard-miss array shrink!
		for (var r = 0; r < 40; r++) {
			loopPureCall([1, 2, 3, 4]);
		}
		var shrinkArr = [10, 20, 30, 40];
		out.push(loopPureCall(shrinkArr));
		pureDbl = function(v) { shrinkArr.length = 1; return v + 1; };
		out.push(loopPureCall(shrinkArr), shrinkArr.length);

		JSON.stringify(out);
	`

	// Reference result from interpreter (with leak check).
	refRT, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)

	refVal, err := refRT.Eval(context.Background(), src, qngg.WithFilename("phase_c1_e2e.js"))
	require.NoError(t, err)
	expected := refVal.String()
	refVal.Free()
	require.NoError(t, refRT.Close())

	// AOT Baseline with Speculate enabled AND WithLeakCheck().
	aotRT, err := qngg.New(qngg.WithLeakCheck())
	require.NoError(t, err)

	aotVal, b, err := aot.EvalBaseline(context.Background(), aotRT, src, aot.BaselineConfig{
		Filename:           "phase_c1_e2e.js",
		SpeculateThreshold: 8,
		SyncSpeculate:      true,
	})
	require.NoError(t, err)
	got := aotVal.String()
	aotVal.Free()
	require.NoError(t, b.Close())
	require.NoError(t, aotRT.Close())

	assert.Equal(t, expected, got)
}
