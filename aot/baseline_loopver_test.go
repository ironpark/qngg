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
