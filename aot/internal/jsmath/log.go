// Ported from wasi-libc (wasi-sdk-34) libc-top-half/musl/src/math/log.c
// and log2.c.
//
// Double-precision log(x) and log2(x) functions.
//
// Copyright (c) 2018, Arm Limited.
// SPDX-License-Identifier: MIT

package jsmath

import "math"

const (
	logTableBits = 7
	logN         = 1 << logTableBits
	logOff       = 0x3fe6000000000000
	logNear1Lo   = 0x3fee000000000000 // asuint64(1.0 - 0x1p-4)
	logNear1Hi   = 0x3ff1090000000000 // asuint64(1.0 + 0x1.09p-4)

	log2TableBits = 6
	log2N         = 1 << log2TableBits
	log2Off       = 0x3fe6000000000000
	log2Near1Lo   = 0x3feea4af00000000 // asuint64(1.0 - 0x1.5b51p-5)
	log2Near1Hi   = 0x3ff0b55900000000 // asuint64(1.0 + 0x1.6ab2p-5)

	posInfBits = 0x7ff0000000000000 // asuint64(INFINITY)
	hiMask32   = 0xffffffff00000000 // -1ULL << 32
)

// Log returns the natural logarithm of x, bit-identical to QuickJS-NG's
// Math.log.
func Log(x float64) float64 {
	ix := asuint64(x)
	top := uint32(ix >> 48)

	if ix-logNear1Lo < logNear1Hi-logNear1Lo {
		return logNear1(x)
	}

	if top-0x0010 >= 0x7ff0-0x0010 {
		// x < 0x1p-1022 or inf or nan.
		if ix*2 == 0 {
			return mathDivzero(1)
		}

		if ix == posInfBits { // log(inf) == inf.
			return x
		}

		if top&0x8000 != 0 || top&0x7ff0 == 0x7ff0 {
			return mathInvalid(x)
		}

		// x is subnormal, normalize it.
		ix = asuint64(float64(x * 0x1p52))
		ix -= 52 << 52
	}

	// x = 2^k z; where z is in range [OFF,2*OFF) and exact.
	// The range is split into N subintervals.
	// The ith subinterval contains z and c is near its center.
	tmp := ix - logOff
	i := (tmp >> (52 - logTableBits)) % logN
	k := int64(tmp) >> 52 // arithmetic shift
	iz := ix - (tmp & (0xfff << 52))
	invc := logTab[i].invc
	logc := logTab[i].logc
	z := asdouble(iz)

	// log(x) = log1p(z/c-1) + log(c) + k*Ln2.
	// r ~= z/c - 1, |r| < 1/(2*N).
	// rounding error: 0x1p-55/N + 0x1p-66 (no fast fma).
	r := float64((z - logTab2[i].chi - logTab2[i].clo) * invc)
	kd := float64(k)

	// hi + lo = r + log(c) + k*Ln2.
	w := float64(kd*logLn2hi) + logc
	hi := w + r
	lo := w - hi + r + float64(kd*logLn2lo)

	// log(x) = lo + (log1p(r) - r) + hi.
	r2 := float64(r * r) // rounding error: 0x1p-54/N^2.
	A := &logPoly

	// Worst case error if |y| > 0x1p-5:
	// 0.5 + 4.13/N + abs-poly-error*2^57 ULP (+ 0.002 ULP without fma)
	// Worst case error if |y| > 0x1p-4:
	// 0.5 + 2.06/N + abs-poly-error*2^56 ULP (+ 0.001 ULP without fma).
	return lo + float64(r2*A[0]) +
		float64(float64(r*r2)*(A[1]+float64(r*A[2])+float64(r2*(A[3]+float64(r*A[4]))))) + hi
}

// logNear1 is log for x close to 1.0, handled separately (WANT_ROUNDING is
// 0, so log(1) needs no sign fix).
func logNear1(x float64) float64 {
	B := &logPoly1
	r := x - 1.0
	r2 := float64(r * r)
	r3 := float64(r * r2)
	y := float64(r3 * (B[1] + float64(r*B[2]) + float64(r2*B[3]) +
		float64(r3*(B[4]+float64(r*B[5])+float64(r2*B[6])+
			float64(r3*(B[7]+float64(r*B[8])+float64(r2*B[9])+float64(r3*B[10])))))))

	// Worst-case error is around 0.507 ULP.
	w := float64(r * 0x1p27)
	rhi := r + w - w
	rlo := r - rhi
	w = float64(float64(rhi*rhi) * B[0]) // B[0] == -0.5.
	hi := r + w
	lo := r - hi + w
	lo += float64(float64(B[0]*rlo) * (rhi + r))
	y += lo
	y += hi

	return y
}

// Log2 returns the base 2 logarithm of x, bit-identical to QuickJS-NG's
// Math.log2.
func Log2(x float64) float64 {
	ix := asuint64(x)
	top := uint32(ix >> 48)

	if ix-log2Near1Lo < log2Near1Hi-log2Near1Lo {
		return log2Near1(x)
	}

	if top-0x0010 >= 0x7ff0-0x0010 {
		// x < 0x1p-1022 or inf or nan.
		if ix*2 == 0 {
			return mathDivzero(1)
		}

		if ix == posInfBits { // log(inf) == inf.
			return x
		}

		if top&0x8000 != 0 || top&0x7ff0 == 0x7ff0 {
			return mathInvalid(x)
		}

		// x is subnormal, normalize it.
		ix = asuint64(float64(x * 0x1p52))
		ix -= 52 << 52
	}

	// x = 2^k z; where z is in range [OFF,2*OFF) and exact.
	// The range is split into N subintervals.
	// The ith subinterval contains z and c is near its center.
	tmp := ix - log2Off
	i := (tmp >> (52 - log2TableBits)) % log2N
	k := int64(tmp) >> 52 // arithmetic shift
	iz := ix - (tmp & (0xfff << 52))
	invc := log2Tab[i].invc
	logc := log2Tab[i].logc
	z := asdouble(iz)
	kd := float64(k)

	// log2(x) = log2(z/c) + log2(c) + k.
	// r ~= z/c - 1, |r| < 1/(2*N).
	// rounding error: 0x1p-55/N + 0x1p-65 (no fast fma).
	r := float64((z - log2Tab2[i].chi - log2Tab2[i].clo) * invc)
	rhi := asdouble(asuint64(r) & hiMask32)
	rlo := r - rhi
	t1 := float64(rhi * log2InvLn2hi)
	t2 := float64(rlo*log2InvLn2hi) + float64(r*log2InvLn2lo)

	// hi + lo = r/ln2 + log2(c) + k.
	t3 := kd + logc
	hi := t3 + t1
	lo := t3 - hi + t1 + t2

	// log2(r+1) = r/ln2 + r^2*poly(r).
	// Evaluation is optimized assuming superscalar pipelined execution.
	r2 := float64(r * r) // rounding error: 0x1p-54/N^2.
	r4 := float64(r2 * r2)
	A := &log2Poly

	// Worst-case error if |y| > 0x1p-4: 0.547 ULP (0.550 ULP without fma).
	// ~ 0.5 + 2/N/ln2 + abs-poly-error*0x1p56 ULP (+ 0.003 ULP without fma).
	p := A[0] + float64(r*A[1]) + float64(r2*(A[2]+float64(r*A[3]))) + float64(r4*(A[4]+float64(r*A[5])))

	return lo + float64(r2*p) + hi
}

// log2Near1 is log2 for x close to 1.0, handled separately (WANT_ROUNDING
// is 0, so log2(1) needs no sign fix).
func log2Near1(x float64) float64 {
	B := &log2Poly1
	r := x - 1.0

	// no fast fma
	rhi := asdouble(asuint64(r) & hiMask32)
	rlo := r - rhi
	hi := float64(rhi * log2InvLn2hi)
	lo := float64(rlo*log2InvLn2hi) + float64(r*log2InvLn2lo)

	r2 := float64(r * r) // rounding error: 0x1p-62.
	r4 := float64(r2 * r2)

	// Worst-case error is less than 0.54 ULP (0.55 ULP without fma).
	p := float64(r2 * (B[0] + float64(r*B[1])))
	y := hi + p
	lo += hi - y + p
	lo += float64(r4 * (B[2] + float64(r*B[3]) + float64(r2*(B[4]+float64(r*B[5]))) +
		float64(r4*(B[6]+float64(r*B[7])+float64(r2*(B[8]+float64(r*B[9])))))))
	y += lo

	return y
}

// Ported from wasi-libc (wasi-sdk-34) libc-top-half/musl/src/math/log10.c.
//
// origin: FreeBSD /usr/src/lib/msun/src/e_log10.c:
//
// ====================================================
// Copyright (C) 1993 by Sun Microsystems, Inc. All rights reserved.
//
// Developed at SunSoft, a Sun Microsystems, Inc. business.
// Permission to use, copy, modify, and distribute this
// software is freely granted, provided that this notice
// is preserved.
// ====================================================

const (
	ivln10hi  float64 = 4.34294481878168880939e-01 // 0x3fdbcb7b, 0x15200000
	ivln10lo  float64 = 2.50829467116452752298e-11 // 0x3dbb9438, 0xca9aadd5
	log10_2hi float64 = 3.01029995663611771306e-01 // 0x3FD34413, 0x509F6000
	log10_2lo float64 = 3.69423907715893078616e-13 // 0x3D59FEF3, 0x11F12B36
	lg1       float64 = 6.666666666666735130e-01   // 3FE55555 55555593
	lg2       float64 = 3.999999999940941908e-01   // 3FD99999 9997FA04
	lg3       float64 = 2.857142874366239149e-01   // 3FD24924 94229359
	lg4       float64 = 2.222219843214978396e-01   // 3FCC71C5 1D8E78AF
	lg5       float64 = 1.818357216161805012e-01   // 3FC74664 96CB03DE
	lg6       float64 = 1.531383769920937332e-01   // 3FC39A09 D078C69F
	lg7       float64 = 1.479819860511658591e-01   // 3FC2F112 DF3E5244
)

// Log10 returns the base 10 logarithm of x, bit-identical to QuickJS-NG's
// Math.log10.
//
// It reduces x to 2^k (1+f) and calculates r = log(1+f) - f + f*f/2 as in
// log.c, then combines and scales in extra precision:
//
//	log10(x) = (f - f*f/2 + r)/log(10) + k*log10(2)
func Log10(x float64) float64 {
	u := asuint64(x)
	hx := uint32(u >> 32)
	k := 0

	switch {
	case hx < 0x00100000 || hx>>31 != 0:
		if u<<1 == 0 {
			return -1 / float64(x*x) // log(+-0)=-inf
		}

		if hx>>31 != 0 {
			return math.NaN() // log(-#) = NaN: (x-x)/0.0
		}

		// subnormal number, scale x up
		k -= 54
		x = float64(x * 0x1p54)
		u = asuint64(x)
		hx = uint32(u >> 32)
	case hx >= 0x7ff00000:
		return x
	case hx == 0x3ff00000 && u<<32 == 0:
		return 0
	}

	// reduce x into [sqrt(2)/2, sqrt(2)]
	hx += 0x3ff00000 - 0x3fe6a09e
	k += int(hx>>20) - 0x3ff
	hx = (hx & 0x000fffff) + 0x3fe6a09e
	u = uint64(hx)<<32 | (u & 0xffffffff)
	x = asdouble(u)

	f := x - 1.0
	hfsq := float64(float64(0.5*f) * f)
	s := f / (2.0 + f)
	z := float64(s * s)
	w := float64(z * z)
	t1 := float64(w * (lg2 + float64(w*(lg4+float64(w*lg6)))))
	t2 := float64(z * (lg1 + float64(w*(lg3+float64(w*(lg5+float64(w*lg7)))))))
	R := t2 + t1

	// See log2.c for details.
	// hi+lo = f - hfsq + s*(hfsq+R) ~ log(1+f)
	hi := f - hfsq
	hi = asdouble(asuint64(hi) & hiMask32)
	lo := f - hi - hfsq + float64(s*(hfsq+R))

	// val_hi+val_lo ~ log10(1+f) + k*log10(2)
	valHi := float64(hi * ivln10hi)
	dk := float64(k)
	y := float64(dk * log10_2hi)
	valLo := float64(dk*log10_2lo) + float64((lo+hi)*ivln10lo) + float64(lo*ivln10hi)

	// Extra precision in for adding y is not strictly needed
	// since there is no very large cancellation near x = sqrt(2) or
	// x = 1/sqrt(2), but we do it anyway since it costs little on CPUs
	// with some parallelism and it reduces the error for many args.
	w = y + valHi
	valLo += (y - w) + valHi
	valHi = w

	return valLo + valHi
}
