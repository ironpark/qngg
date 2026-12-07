// Ported from wasi-libc (wasi-sdk-34) libc-top-half/musl/src/math/pow.c.
//
// Double-precision x^y function.
//
// Copyright (c) 2018, Arm Limited.
// SPDX-License-Identifier: MIT

package jsmath

import "math"

// Worst-case error: 0.54 ULP (~= ulperr_exp + 1024*Ln2*relerr_log*2^53)
// relerr_log: 1.3 * 2^-68 (Relative error of log, 1.5 * 2^-68 without fma)
// ulperr_exp: 0.509 ULP (ULP error of exp, 0.511 ULP without fma)

const (
	powLogTableBits = 7
	powN            = 1 << powLogTableBits
	powOff          = 0x3fe6955500000000
	powSignBias     = 0x800 << expTableBits // SIGN_BIAS
	oneBits         = 0x3ff0000000000000    // asuint64(1.0)
	hiMask37        = 0xfffffffff8000000    // -1ULL << 27
)

// Pow returns a**b, bit-identical to QuickJS-NG's Math.pow(a, b) and a ** b:
// NaN if b is not finite and |a| is 1, as JavaScript requires, and C's
// pow(a, b) otherwise.
func Pow(a, b float64) float64 {
	if (math.IsInf(b, 0) || math.IsNaN(b)) && math.Abs(a) == 1 {
		// not compatible with IEEE 754
		return math.NaN()
	}

	return pow(a, b)
}

// pow is musl's pow.
func pow(x, y float64) float64 {
	var signBias uint32

	ix := asuint64(x)
	iy := asuint64(y)
	topx := top12(x)
	topy := top12(y)

	if topx-0x001 >= 0x7ff-0x001 || (topy&0x7ff)-0x3be >= 0x43e-0x3be {
		// Note: if |y| > 1075 * ln2 * 2^53 ~= 0x1.749p62 then pow(x,y) = inf/0
		// and if |y| < 2^-54 / 1075 ~= 0x1.e7b6p-65 then pow(x,y) = +-1.
		// Special cases: (x < 0x1p-126 or inf or nan) or
		// (|y| < 0x1p-65 or |y| >= 0x1p63 or nan).
		if zeroinfnan(iy) {
			return powSpecialY(x, y, ix, iy)
		}

		if zeroinfnan(ix) {
			return powSpecialX(x, ix, iy)
		}

		// Here x and y are non-zero finite.
		if ix>>63 != 0 {
			// Finite x < 0.
			yint := checkint(iy)
			if yint == 0 {
				return mathInvalid(x)
			}

			if yint == 1 {
				signBias = powSignBias
			}

			ix &= 0x7fffffffffffffff
			topx &= 0x7ff
		}

		if (topy&0x7ff)-0x3be >= 0x43e-0x3be {
			// Note: sign_bias == 0 here because y is not odd.
			if ix == oneBits {
				return 1.0
			}

			if (topy & 0x7ff) < 0x3be {
				// |y| < 2^-65, x^y ~= 1 + y*log(x). (WANT_ROUNDING is 0.)
				return 1.0
			}

			if (ix > oneBits) == (topy < 0x800) {
				return mathOflow(0)
			}

			return mathUflow(0)
		}

		if topx == 0 {
			// Normalize subnormal x so exponent becomes negative.
			ix = asuint64(float64(x * 0x1p52))
			ix &= 0x7fffffffffffffff
			ix -= 52 << 52
		}
	}

	hi, lo := powLog(ix)

	// no fast fma
	yhi := asdouble(iy & hiMask37)
	ylo := y - yhi
	lhi := asdouble(asuint64(hi) & hiMask37)
	llo := hi - lhi + lo
	ehi := float64(yhi * lhi)
	elo := float64(ylo*lhi) + float64(y*llo) // |elo| < |ehi| * 2^-25.

	return powExp(ehi, elo, signBias)
}

// powSpecialY is pow for y zero, infinite or NaN.
func powSpecialY(x, y float64, ix, iy uint64) float64 {
	if 2*iy == 0 {
		return 1.0 // issignaling_inline is 0: WANT_SNAN is 0.
	}

	if ix == oneBits {
		return 1.0
	}

	if 2*ix > 2*posInfBits || 2*iy > 2*posInfBits {
		return x + y
	}

	if 2*ix == 2*oneBits {
		return 1.0
	}

	if (2*ix < 2*oneBits) == (iy>>63 == 0) {
		return 0.0 // |x|<1 && y==inf or |x|>1 && y==-inf.
	}

	return float64(y * y)
}

// powSpecialX is pow for x zero, infinite or NaN, and y finite and not 0.
func powSpecialX(x float64, ix, iy uint64) float64 {
	x2 := float64(x * x)
	if ix>>63 != 0 && checkint(iy) == 1 {
		x2 = -x2
	}

	// Without the barrier some versions of clang hoist the 1/x2 and
	// thus division by zero exception can be signaled spuriously.
	if iy>>63 != 0 {
		return 1 / x2
	}

	return x2
}

// checkint returns 0 if iy is not the bit representation of an integer, 1
// if of an odd integer, and 2 if of an even one; iy is the bit
// representation of a non-zero finite floating-point value.
func checkint(iy uint64) int {
	e := int((iy >> 52) & 0x7ff)
	if e < 0x3ff {
		return 0
	}

	if e > 0x3ff+52 {
		return 2
	}

	if iy&((uint64(1)<<uint(0x3ff+52-e))-1) != 0 {
		return 0
	}

	if iy&(uint64(1)<<uint(0x3ff+52-e)) != 0 {
		return 1
	}

	return 2
}

// zeroinfnan reports whether i is the bit representation of 0, infinity or
// nan.
func zeroinfnan(i uint64) bool {
	return 2*i-1 >= 2*posInfBits-1
}

// powLog is log_inline: it returns y and tail with y+tail = log(x), where y
// is the rounded result and tail has about additional 15 bits precision.
// ix is the bit representation of x, but normalized in the subnormal range
// using the sign bit for the exponent.
func powLog(ix uint64) (y, tail float64) {
	// x = 2^k z; where z is in range [OFF,2*OFF) and exact.
	// The range is split into N subintervals.
	// The ith subinterval contains z and c is near its center.
	tmp := ix - powOff
	i := (tmp >> (52 - powLogTableBits)) % powN
	k := int64(tmp) >> 52 // arithmetic shift
	iz := ix - (tmp & (0xfff << 52))
	z := asdouble(iz)
	kd := float64(k)

	// log(x) = k*Ln2 + log(c) + log1p(z/c-1).
	invc := powTab[i].invc
	logc := powTab[i].logc
	logctail := powTab[i].logctail

	// Note: 1/c is j/N or j/N/2 where j is an integer in [N,2N) and
	// |z/c - 1| < 1/N, so r = z/c - 1 is exactly representible.
	// Split z such that rhi, rlo and rhi*rhi are exact and |rlo| <= |r|.
	zhi := asdouble((iz + (1 << 31)) & hiMask32)
	zlo := z - zhi
	rhi := float64(zhi*invc) - 1.0
	rlo := float64(zlo * invc)
	r := rhi + rlo

	// k*Ln2 + log(c) + r.
	t1 := float64(kd*powLn2hi) + logc
	t2 := t1 + r
	lo1 := float64(kd*powLn2lo) + logctail
	lo2 := t1 - t2 + r

	// Evaluation is optimized assuming superscalar pipelined execution.
	A := &powPoly
	ar := float64(A[0] * r) // A[0] = -0.5.
	ar2 := float64(r * ar)
	ar3 := float64(r * ar2)

	// k*Ln2 + log(c) + r + A[0]*r*r.
	arhi := float64(A[0] * rhi)
	arhi2 := float64(rhi * arhi)
	hi := t2 + arhi2
	lo3 := float64(rlo * (ar + arhi))
	lo4 := t2 - hi + arhi2

	// p = log1p(r) - r - A[0]*r*r.
	p := float64(ar3 * (A[1] + float64(r*A[2]) + float64(ar2*(A[3]+float64(r*A[4])+float64(ar2*(A[5]+float64(r*A[6])))))))
	lo := lo1 + lo2 + lo3 + lo4 + p
	y = hi + lo
	tail = hi - y + lo

	return y, tail
}

// powExp is exp_inline: it computes sign*exp(x+xtail) where
// |xtail| < 2^-8/N and |xtail| <= |x|. signBias is SIGN_BIAS or 0 and sets
// the sign to -1 or 1.
func powExp(x, xtail float64, signBias uint32) float64 {
	abstop := top12(x) & 0x7ff
	if abstop-top12Tiny >= top12_512-top12Tiny {
		if abstop-top12Tiny >= 0x80000000 {
			// Avoid spurious underflow for tiny x.
			// Note: 0 is common input. (WANT_ROUNDING is 0.)
			if signBias != 0 {
				return -1.0
			}

			return 1.0
		}

		if abstop >= top12Big {
			// Note: inf and nan are already handled.
			if asuint64(x)>>63 != 0 {
				return mathUflow(signBias)
			}

			return mathOflow(signBias)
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

	// The code assumes 2^-200 < |xtail| < 2^-8/N.
	r += xtail

	// 2^(k/N) ~= scale * (1 + tail).
	idx := 2 * (ki % expN)
	top := (ki + uint64(signBias)) << (52 - expTableBits)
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
		return powSpecialCase(tmp, sbits, ki)
	}

	scale := asdouble(sbits)

	// Note: tmp == 0 or |tmp| > 2^-200 and scale > 2^-739, so there
	// is no spurious underflow here even without fma.
	return scale + float64(scale*tmp)
}

// powSpecialCase is pow.c's specialcase, which unlike exp.c's handles a
// negative scale: see expSpecialCase.
func powSpecialCase(tmp float64, sbits, ki uint64) float64 {
	if ki&0x80000000 == 0 {
		// k > 0, the exponent of scale might have overflowed by <= 460.
		sbits -= 1009 << 52
		scale := asdouble(sbits)

		return float64(0x1p1009 * (scale + float64(scale*tmp)))
	}

	// k < 0, need special care in the subnormal range.
	sbits += 1022 << 52
	// Note: sbits is signed scale.
	scale := asdouble(sbits)

	y := scale + float64(scale*tmp)
	if math.Abs(y) < 1.0 {
		// Round y to the right precision before scaling it into the subnormal
		// range to avoid double rounding that can cause 0.5+E/2 ulp error where
		// E is the worst-case ulp error outside the subnormal range. So this
		// is only useful if the goal is better than 1 ulp worst-case error.
		one := 1.0
		if y < 0.0 {
			one = -1.0
		}

		lo := scale - y + float64(scale*tmp)
		hi := one + y
		lo = one - hi + y + lo
		y = (hi + lo) - one

		// Fix the sign of 0.
		if y == 0.0 {
			y = asdouble(sbits & 0x8000000000000000)
		}
	}

	return float64(0x1p-1022 * y)
}
