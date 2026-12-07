// Ported from wasi-libc (wasi-sdk-34) libc-top-half/musl/src/math/__rem_pio2.c
// and __rem_pio2_large.c.
//
// origin: FreeBSD /usr/src/lib/msun/src/e_rem_pio2.c and k_rem_pio2.c:
//
// ====================================================
// Copyright (C) 1993 by Sun Microsystems, Inc. All rights reserved.
//
// Developed at SunSoft, a Sun Microsystems, Inc. business.
// Permission to use, copy, modify, and distribute this
// software is freely granted, provided that this notice
// is preserved.
// ====================================================
//
// Optimized by Bruce D. Evans.

package jsmath

import "math"

// Constants of __rem_pio2:
//
//	invpio2:  53 bits of 2/pi
//	pio2_1:   first  33 bit of pi/2
//	pio2_1t:  pi/2 - pio2_1
//	pio2_2:   second 33 bit of pi/2
//	pio2_2t:  pi/2 - (pio2_1+pio2_2)
//	pio2_3:   third  33 bit of pi/2
//	pio2_3t:  pi/2 - (pio2_1+pio2_2+pio2_3)
//
// pio4, used only with directed rounding, is not compiled for WebAssembly.
const (
	remToint   float64 = 1.5 / 0x1p-52              // 1.5/DBL_EPSILON (FLT_EVAL_METHOD 0)
	remInvpio2 float64 = 6.36619772367581382433e-01 // 0x3FE45F30, 0x6DC9C883
	remPio21   float64 = 1.57079632673412561417e+00 // 0x3FF921FB, 0x54400000
	remPio21t  float64 = 6.07710050650619224932e-11 // 0x3DD0B461, 0x1A626331
	remPio22   float64 = 6.07710050630396597660e-11 // 0x3DD0B461, 0x1A600000
	remPio22t  float64 = 2.02226624879595063154e-21 // 0x3BA3198A, 0x2E037073
	remPio23   float64 = 2.02226624871116645580e-21 // 0x3BA3198A, 0x2E000000
	remPio23t  float64 = 8.47842766036889956997e-32 // 0x397B839A, 0x252049C1
)

// remPio2 is __rem_pio2: it returns n and y0+y1 = x - n*pi/2 with
// |y0+y1| ~<= pi/4, for |x| ~> pi/4 (the caller handles smaller |x|).
func remPio2(x float64) (n int32, y0, y1 float64) {
	u := asuint64(x)
	sign := u>>63 != 0
	ix := uint32(u>>32) & 0x7fffffff

	switch {
	case ix <= 0x400f6a7a: // |x| ~<= 5pi/4
		if ix&0xfffff == 0x921fb { // |x| ~= pi/2 or 2pi/2
			break // cancellation -- use medium case
		}

		if ix <= 0x4002d97c { // |x| ~<= 3pi/4
			return remPio2Small(x, sign, 1)
		}

		return remPio2Small(x, sign, 2)
	case ix <= 0x401c463b: // |x| ~<= 9pi/4
		if ix <= 0x4015fdbc { // |x| ~<= 7pi/4
			if ix == 0x4012d97c { // |x| ~= 3pi/2
				break
			}

			return remPio2Small(x, sign, 3)
		}

		if ix == 0x401921fb { // |x| ~= 4pi/2
			break
		}

		return remPio2Small(x, sign, 4)
	case ix >= 0x413921fb: // all other (large) arguments
		return remPio2Big(x, sign, ix)
	}

	// |x| ~< 2^20*(pi/2), medium size
	return remPio2Medium(x, ix)
}

// remPio2Small is the reduction of __rem_pio2 for |x| ~<= 9pi/4, by k*pi/2
// where k is 1, 2, 3 or 4: C folds k*pio2_1 and k*pio2_1t, each rounded once,
// as float64(float64(k) * ...) does here.
func remPio2Small(x float64, sign bool, k int32) (n int32, y0, y1 float64) {
	kd := float64(k)
	kpio21 := float64(kd * remPio21)
	kpio21t := float64(kd * remPio21t)

	if !sign {
		z := x - kpio21 // one round good to 85 bits
		y0 = z - kpio21t
		y1 = (z - y0) - kpio21t

		return k, y0, y1
	}

	z := x + kpio21
	y0 = z + kpio21t
	y1 = (z - y0) + kpio21t

	return -k, y0, y1
}

// remPio2Medium is the medium case of __rem_pio2, for |x| ~< 2^20*(pi/2).
// The correction for directed rounding is not compiled for WebAssembly.
func remPio2Medium(x float64, ix uint32) (n int32, y0, y1 float64) {
	// rint(x/(pi/2))
	fn := float64(x*remInvpio2) + remToint - remToint
	n = int32(fn)
	r := x - float64(fn*remPio21)
	w := float64(fn * remPio21t) // 1st round, good to 85 bits
	y0 = r - w
	ey := int(asuint64(y0) >> 52 & 0x7ff)
	ex := int(ix >> 20)

	if ex-ey > 16 { // 2nd round, good to 118 bits
		t := r
		w = float64(fn * remPio22)
		r = t - w
		w = float64(fn*remPio22t) - ((t - r) - w)
		y0 = r - w
		ey = int(asuint64(y0) >> 52 & 0x7ff)

		if ex-ey > 49 { // 3rd round, good to 151 bits, covers all cases
			t = r
			w = float64(fn * remPio23)
			r = t - w
			w = float64(fn*remPio23t) - ((t - r) - w)
			y0 = r - w
		}
	}

	y1 = (r - y0) - w

	return n, y0, y1
}

// remPio2Big is the large case of __rem_pio2, for |x| ~>= 2^20*(pi/2), Inf
// and NaN.
func remPio2Big(x float64, sign bool, ix uint32) (n int32, y0, y1 float64) {
	if ix >= 0x7ff00000 { // x is inf or NaN
		y0 = x - x

		return 0, y0, y0
	}

	// set z = scalbn(|x|,-ilogb(x)+23)
	u := asuint64(x)
	u &= ^uint64(0) >> 12
	u |= uint64(0x3ff+23) << 52
	z := asdouble(u)

	var tx [3]float64

	i := 0
	for ; i < 2; i++ {
		tx[i] = float64(int32(z))
		z = float64((z - tx[i]) * 0x1p24)
	}

	tx[i] = z

	// skip zero terms, first term is non-zero
	for tx[i] == 0.0 {
		i--
	}

	n, ty0, ty1 := remPio2Large(&tx, int(ix>>20)-(0x3ff+23), i+1)
	if sign {
		return -n, -ty0, -ty1
	}

	return n, ty0, ty1
}

// remPio2Large is __rem_pio2_large(x, y, e0, nx, prec) for prec 1, the only
// precision __rem_pio2 uses (double, jk = init_jk[1] = 4): it returns the
// last three bits of N and y0+y1 = x - N*pi/2 with |y| < pi/2, where x is
// sum(x[i] * 2^(e0-24*i)) for i < nx, each x[i] an integer in [0, 2^24).
//
// The method is to compute the integer (mod 8) and fraction parts of
// (2/pi)*x without doing the full multiplication: in general only the
// chunks of 2/pi (ipio2) that matter are multiplied, as described in the
// original source.
func remPio2Large(x *[3]float64, e0, nx int) (n int32, y0, y1 float64) {
	const jk = 4 // init_jk[prec]: 3 + 1 for double

	var (
		iq   [20]int32
		f, q [20]float64
	)

	// determine jx,jv,q0, note that 3>q0
	jx := nx - 1

	jv := max((e0-3)/24, 0)

	q0 := e0 - 24*(jv+1)

	// set up f[0] to f[jx+jk] where f[jx+jk] = ipio2[jv+jk]
	for i, j := 0, jv-jx; i <= jx+jk; i, j = i+1, j+1 {
		if j < 0 {
			f[i] = 0.0
		} else {
			f[i] = float64(ipio2[j])
		}
	}

	// compute q[0],q[1],...q[jk]
	for i := 0; i <= jk; i++ {
		q[i] = remPio2Dot(x, &f, jx, i)
	}

	jz := jk

	var (
		z  float64
		ih int32
	)

	for { // recompute
		// distill q[] into iq[] reversingly
		z = q[jz]
		for i, j := 0, jz; j > 0; i, j = i+1, j-1 {
			fw := float64(int32(float64(0x1p-24 * z)))
			iq[i] = int32(z - float64(0x1p24*fw))
			z = q[j-1] + fw
		}

		// compute n
		z = scalbn(z, q0)                                // actual value of z
		z -= float64(8.0 * math.Floor(float64(z*0.125))) // trim off integer >= 8
		n = int32(z)
		z -= float64(n)
		ih = 0

		switch {
		case q0 > 0: // need iq[jz-1] to determine n
			i := iq[jz-1] >> (24 - q0)
			n += i
			iq[jz-1] -= i << (24 - q0)
			ih = iq[jz-1] >> (23 - q0)
		case q0 == 0:
			ih = iq[jz-1] >> 23
		case z >= 0.5:
			ih = 2
		}

		if ih > 0 { // q > 0.5
			n++
			carry := remPio2Complement(&iq, jz, q0)

			if ih == 2 {
				z = 1.0 - z
				if carry != 0 {
					z -= scalbn(1.0, q0)
				}
			}
		}

		// check if recomputation is needed
		if z != 0.0 {
			break
		}

		j := int32(0)
		for i := jz - 1; i >= jk; i-- {
			j |= iq[i]
		}

		if j != 0 {
			break
		}

		// need recomputation
		k := 1
		for iq[jk-k] == 0 { // k = no. of terms needed
			k++
		}

		for i := jz + 1; i <= jz+k; i++ { // add q[jz+1] to q[jz+k]
			f[jx+i] = float64(ipio2[jv+i])
			q[i] = remPio2Dot(x, &f, jx, i)
		}

		jz += k
	}

	y0, y1 = remPio2LargeTail(&iq, jz, q0, z, ih)

	return n & 7, y0, y1
}

// remPio2LargeTail is the end of remPio2Large (__rem_pio2_large from "chop
// off zero terms" on): from the 24-bit chunks iq[0..jz] of the fraction of
// (2/pi)*x, the exponent q0 of the last chunk, the remaining fraction z and
// ih, it returns y0+y1 = the fraction times pi/2, negated if ih is not 0.
func remPio2LargeTail(iq *[20]int32, jz, q0 int, z float64, ih int32) (y0, y1 float64) {
	const jp = 4 // jk for prec 1

	var fq, q [20]float64

	// chop off zero terms
	if z == 0.0 {
		jz--
		q0 -= 24

		for iq[jz] == 0 {
			jz--
			q0 -= 24
		}
	} else { // break z into 24-bit if necessary
		z = scalbn(z, -q0)
		if z >= 0x1p24 {
			fw := float64(int32(float64(0x1p-24 * z)))
			iq[jz] = int32(z - float64(0x1p24*fw))
			jz++
			q0 += 24
			iq[jz] = int32(fw)
		} else {
			iq[jz] = int32(z)
		}
	}

	// convert integer "bit" chunk to floating-point value
	fw := scalbn(1.0, q0)
	for i := jz; i >= 0; i-- {
		q[i] = float64(fw * float64(iq[i]))
		fw = float64(fw * 0x1p-24)
	}

	// compute PIo2[0,...,jp]*q[jz,...,0]
	for i := jz; i >= 0; i-- {
		fw = 0.0
		for k := 0; k <= jp && k <= jz-i; k++ {
			fw += float64(pio2Parts[k] * q[i+k])
		}

		fq[jz-i] = fw
	}

	// compress fq[] into y[] (prec 1)
	fw = 0.0
	for i := jz; i >= 0; i-- {
		fw += fq[i]
	}

	y0 = fw
	if ih != 0 {
		y0 = -fw
	}

	fw = fq[0] - fw
	for i := 1; i <= jz; i++ {
		fw += fq[i]
	}

	y1 = fw
	if ih != 0 {
		y1 = -fw
	}

	return y0, y1
}

// remPio2Dot is fw = sum of x[j]*f[jx+i-j] for j from 0 to jx, accumulated
// in that order, as __rem_pio2_large computes q[i].
func remPio2Dot(x *[3]float64, f *[20]float64, jx, i int) float64 {
	fw := 0.0
	for j := 0; j <= jx; j++ {
		fw += float64(x[j] * f[jx+i-j])
	}

	return fw
}

// remPio2Complement is the "compute 1-q" step of __rem_pio2_large: it
// replaces the 24-bit chunks iq[0..jz-1] of the fraction q by those of 1-q
// and returns the carry, 1 unless all chunks were 0.
func remPio2Complement(iq *[20]int32, jz, q0 int) int32 {
	carry := int32(0)

	for i := range jz {
		j := iq[i]
		if carry == 0 {
			if j != 0 {
				carry = 1
				iq[i] = 0x1000000 - j
			}
		} else {
			iq[i] = 0xffffff - j
		}
	}

	switch q0 { // rare case: chance is 1 in 12
	case 1:
		iq[jz-1] &= 0x7fffff
	case 2:
		iq[jz-1] &= 0x3fffff
	}

	return carry
}
