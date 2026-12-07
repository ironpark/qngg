// Ported from wasi-libc (wasi-sdk-34) libc-top-half/musl/src/math/exp.c.
//
// Double-precision e^x function.
//
// Copyright (c) 2018, Arm Limited.
// SPDX-License-Identifier: MIT

package jsmath

const (
	expTableBits = 7
	expN         = 1 << expTableBits
)

// Exp returns e**x, bit-identical to QuickJS-NG's Math.exp.
func Exp(x float64) float64 {
	abstop := top12(x) & 0x7ff
	if abstop-top12Tiny >= top12_512-top12Tiny {
		if abstop-top12Tiny >= 0x80000000 {
			// Avoid spurious underflow for tiny x.
			// Note: 0 is common input. (WANT_ROUNDING is 0.)
			return 1.0
		}

		if abstop >= top12Big {
			if asuint64(x) == 0xfff0000000000000 { // -INFINITY
				return 0.0
			}

			if abstop >= top12Inf {
				return 1.0 + x
			}

			if asuint64(x)>>63 != 0 {
				return mathUflow(0)
			}

			return mathOflow(0)
		}

		// Large x is special cased below.
		abstop = 0
	}

	// exp(x) = 2^(k/N) * exp(r), with exp(r) in [2^(-1/2N),2^(1/2N)].
	// x = ln2/N*k + r, with int k and r in [-ln2/2N, ln2/2N].
	z := float64(expInvLn2N * x)

	// z - kd is in [-1, 1] in non-nearest rounding modes.
	kd := z + expShift
	ki := asuint64(kd)
	kd -= expShift
	r := x + float64(kd*expNegLn2hiN) + float64(kd*expNegLn2loN)

	// 2^(k/N) ~= scale * (1 + tail).
	idx := 2 * (ki % expN)
	top := ki << (52 - expTableBits)
	tail := asdouble(expTab[idx])

	// This is only a valid scale when -1023*N < k < 1024*N.
	sbits := expTab[idx+1] + top

	// exp(x) = 2^(k/N) * exp(r) ~= scale + scale * (tail + exp(r) - 1).
	// Evaluation is optimized assuming superscalar pipelined execution.
	r2 := float64(r * r)

	// Without fma the worst case error is 0.25/N ulp larger.
	// Worst case error is less than 0.5+1.11/N+(abs poly error * 2^53) ulp.
	tmp := tail + r + float64(r2*(expC2+float64(r*expC3))) + float64(float64(r2*r2)*(expC4+float64(r*expC5)))
	if abstop == 0 {
		return expSpecialCase(tmp, sbits, ki)
	}

	scale := asdouble(sbits)

	// Note: tmp == 0 or |tmp| > 2^-200 and scale > 2^-739, so there
	// is no spurious underflow here even without fma.
	return scale + float64(scale*tmp)
}

// expSpecialCase is exp.c's specialcase: it handles cases that may overflow
// or underflow when computing the result that is scale*(1+TMP) without
// intermediate rounding. The bit representation of scale is in sbits,
// however it has a computed exponent that may have overflown into the sign
// bit so that needs to be adjusted before using it as a double. (int32_t)ki
// is the k used in the argument reduction and exponent adjustment of scale,
// positive k here means the result may overflow and negative k means the
// result may underflow.
func expSpecialCase(tmp float64, sbits, ki uint64) float64 {
	if ki&0x80000000 == 0 {
		// k > 0, the exponent of scale might have overflowed by <= 460.
		sbits -= 1009 << 52
		scale := asdouble(sbits)

		return float64(0x1p1009 * (scale + float64(scale*tmp)))
	}

	// k < 0, need special care in the subnormal range.
	sbits += 1022 << 52
	scale := asdouble(sbits)

	y := scale + float64(scale*tmp)
	if y < 1.0 {
		// Round y to the right precision before scaling it into the subnormal
		// range to avoid double rounding that can cause 0.5+E/2 ulp error where
		// E is the worst-case ulp error outside the subnormal range. So this
		// is only useful if the goal is better than 1 ulp worst-case error.
		lo := scale - y + float64(scale*tmp)
		hi := 1.0 + y
		lo = 1.0 - hi + y + lo
		y = (hi + lo) - 1.0
		// WANT_ROUNDING is 0: no fix of the sign of 0.
	}

	return float64(0x1p-1022 * y)
}
