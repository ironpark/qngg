// Ported from wasi-libc (wasi-sdk-34) libc-top-half/musl/src/math/hypot.c,
// part of musl (MIT license; see NOTICE).

package jsmath

import "math"

// hypotSplit is SPLIT for FLT_EVAL_METHOD 0: 0x1p27 + 1.
const hypotSplit float64 = 0x1p27 + 1

// hypotSq is sq: hi + lo = x*x exactly.
func hypotSq(x float64) (hi, lo float64) {
	xc := float64(x * hypotSplit)
	xh := x - xc + xc
	xl := x - xh
	hi = float64(x * x)
	lo = float64(xh*xh) - hi + float64(float64(2*xh)*xl) + float64(xl*xl)

	return hi, lo
}

// Hypot returns sqrt(a*a + b*b), avoiding unnecessary overflow and
// underflow, bit-identical to QuickJS-NG's Math.hypot(a, b).
func Hypot(a, b float64) float64 {
	// arrange |x| >= |y|
	ux := asuint64(a) & (^uint64(0) >> 1)
	uy := asuint64(b) & (^uint64(0) >> 1)

	if ux < uy {
		ux, uy = uy, ux
	}

	// special cases
	ex := int(ux >> 52)
	ey := int(uy >> 52)
	x := asdouble(ux)
	y := asdouble(uy)

	// note: hypot(inf,nan) == inf
	if ey == 0x7ff {
		return y
	}

	if ex == 0x7ff || uy == 0 {
		return x
	}

	// note: hypot(x,y) ~= x + y*y/x/2 with inexact for small y/x
	// 64 difference is enough for ld80 double_t
	if ex-ey > 64 {
		return x + y
	}

	// precise sqrt argument in nearest rounding mode without overflow
	// xh*xh must not overflow and xl*xl must not underflow in sq
	z := 1.0

	if ex > 0x3ff+510 {
		z = 0x1p700
		x = float64(x * 0x1p-700)
		y = float64(y * 0x1p-700)
	} else if ey < 0x3ff-450 {
		z = 0x1p-700
		x = float64(x * 0x1p700)
		y = float64(y * 0x1p700)
	}

	hx, lx := hypotSq(x)
	hy, ly := hypotSq(y)

	return float64(z * math.Sqrt(ly+lx+hy+hx))
}

// HypotN returns the square root of the sum of squares of its arguments,
// bit-identical to QuickJS-NG's Math.hypot(...xs): +0 for no argument, |x|
// for one, and otherwise the left fold r = Hypot(r, xs[i]) from r = xs[0],
// as QuickJS-NG computes it.
func HypotN(xs ...float64) float64 {
	switch len(xs) {
	case 0:
		return 0
	case 1:
		return math.Abs(xs[0])
	}

	r := xs[0]
	for _, a := range xs[1:] {
		r = Hypot(r, a)
	}

	return r
}
