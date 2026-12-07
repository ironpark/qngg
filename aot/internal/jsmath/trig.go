// Ported from wasi-libc (wasi-sdk-34) libc-top-half/musl/src/math/sin.c,
// cos.c, tan.c, __sin.c, __cos.c and __tan.c.
//
// origin: FreeBSD /usr/src/lib/msun/src/s_sin.c, s_cos.c and s_tan.c:
//
// ====================================================
// Copyright (C) 1993 by Sun Microsystems, Inc. All rights reserved.
//
// Developed at SunPro, a Sun Microsystems, Inc. business.
// Permission to use, copy, modify, and distribute this
// software is freely granted, provided that this notice
// is preserved.
// ====================================================
//
// origin: FreeBSD /usr/src/lib/msun/src/k_sin.c and k_cos.c:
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
// origin: FreeBSD /usr/src/lib/msun/src/k_tan.c:
//
// ====================================================
// Copyright 2004 Sun Microsystems, Inc.  All Rights Reserved.
//
// Permission to use, copy, modify, and distribute this
// software is freely granted, provided that this notice
// is preserved.
// ====================================================

package jsmath

// Method (sin, cos, tan).
//
// Let S, C and T denote the sin, cos and tan respectively on [-PI/4, +PI/4].
// Reduce the argument x to y1+y2 = x-k*pi/2 in [-pi/4 , +pi/4], and let
// n = k mod 4. We have
//
//	n        sin(x)      cos(x)        tan(x)
//	----------------------------------------------------------
//	0          S           C             T
//	1          C          -S            -1/T
//	2         -S          -C             T
//	3         -C           S            -1/T
//
// trig(±Inf) and trig(NaN) are NaN.

// Sin returns the sine of x, bit-identical to QuickJS-NG's Math.sin.
func Sin(x float64) float64 {
	ix := highWord(x) & 0x7fffffff

	// |x| ~< pi/4
	if ix <= 0x3fe921fb {
		if ix < 0x3e500000 { // |x| < 2**-26
			return x
		}

		return kernelSin(x, 0.0, 0)
	}

	// sin(Inf or NaN) is NaN
	if ix >= 0x7ff00000 {
		return x - x
	}

	// argument reduction needed
	n, y0, y1 := remPio2(x)

	switch n & 3 {
	case 0:
		return kernelSin(y0, y1, 1)
	case 1:
		return kernelCos(y0, y1)
	case 2:
		return -kernelSin(y0, y1, 1)
	default:
		return -kernelCos(y0, y1)
	}
}

// Cos returns the cosine of x, bit-identical to QuickJS-NG's Math.cos.
func Cos(x float64) float64 {
	ix := highWord(x) & 0x7fffffff

	// |x| ~< pi/4
	if ix <= 0x3fe921fb {
		if ix < 0x3e46a09e { // |x| < 2**-27 * sqrt(2)
			return 1.0
		}

		return kernelCos(x, 0)
	}

	// cos(Inf or NaN) is NaN
	if ix >= 0x7ff00000 {
		return x - x
	}

	// argument reduction
	n, y0, y1 := remPio2(x)

	switch n & 3 {
	case 0:
		return kernelCos(y0, y1)
	case 1:
		return -kernelSin(y0, y1, 1)
	case 2:
		return -kernelCos(y0, y1)
	default:
		return kernelSin(y0, y1, 1)
	}
}

// Tan returns the tangent of x, bit-identical to QuickJS-NG's Math.tan.
func Tan(x float64) float64 {
	ix := highWord(x) & 0x7fffffff

	// |x| ~< pi/4
	if ix <= 0x3fe921fb {
		if ix < 0x3e400000 { // |x| < 2**-27
			return x
		}

		return kernelTan(x, 0.0, 0)
	}

	// tan(Inf or NaN) is NaN
	if ix >= 0x7ff00000 {
		return x - x
	}

	// argument reduction
	n, y0, y1 := remPio2(x)

	return kernelTan(y0, y1, int(n&1))
}

// Coefficients of __sin.
const (
	sinS1 float64 = -1.66666666666666324348e-01 // 0xBFC55555, 0x55555549
	sinS2 float64 = 8.33333333332248946124e-03  // 0x3F811111, 0x1110F8A6
	sinS3 float64 = -1.98412698298579493134e-04 // 0xBF2A01A0, 0x19C161D5
	sinS4 float64 = 2.75573137070700676789e-06  // 0x3EC71DE3, 0x57B1FE7D
	sinS5 float64 = -2.50507602534068634195e-08 // 0xBE5AE5E6, 0x8A2B9CEB
	sinS6 float64 = 1.58969099521155010221e-10  // 0x3DE5D93A, 0x5ACFD57C
)

// kernelSin is __sin(x, y, iy): the sine of x+y on ~[-pi/4, pi/4] (except
// on -0), where y is the tail of x, assumed 0 if iy is 0.
//
// sin(x) is approximated by a polynomial of degree 13 on [0,pi/4]:
//
//	sin(x) ~ x + S1*x^3 + ... + S6*x^13
//
// and sin(x+y) = sin(x) + sin'(x')*y ~ sin(x) + (1-x*x/2)*y. With
// r = x^3*(S2+x^2*(S3+x^2*(S4+x^2*(S5+x^2*S6)))),
// sin(x) = x + (S1*x^3 + (x^2*(r-y/2)+y)).
func kernelSin(x, y float64, iy int) float64 {
	z := float64(x * x)
	w := float64(z * z)
	r := sinS2 + float64(z*(sinS3+float64(z*sinS4))) + float64(float64(z*w)*(sinS5+float64(z*sinS6)))
	v := float64(z * x)

	if iy == 0 {
		return x + float64(v*(sinS1+float64(z*r)))
	}

	return x - ((float64(z*(float64(0.5*y)-float64(v*r))) - y) - float64(v*sinS1))
}

// Coefficients of __cos.
const (
	cosC1 float64 = 4.16666666666666019037e-02  // 0x3FA55555, 0x5555554C
	cosC2 float64 = -1.38888888888741095749e-03 // 0xBF56C16C, 0x16C15177
	cosC3 float64 = 2.48015872894767294178e-05  // 0x3EFA01A0, 0x19CB1590
	cosC4 float64 = -2.75573143513906633035e-07 // 0xBE927E4F, 0x809C52AD
	cosC5 float64 = 2.08757232129817482790e-09  // 0x3E21EE9E, 0xBDB4B1C4
	cosC6 float64 = -1.13596475577881948265e-11 // 0xBDA8FAE9, 0xBE8838D4
)

// kernelCos is __cos(x, y): the cosine of x+y on [-pi/4, pi/4], where y is
// the tail of x.
//
// cos(x) is approximated by a polynomial of degree 14 on [0,pi/4]:
//
//	cos(x) ~ 1 - x*x/2 + C1*x^4 + ... + C6*x^14
//
// With r = C1*x^4 + ... + C6*x^14 and cos(x+y) ~ cos(x) - x*y, it computes
// cos(x+y) ~ w + (tmp + (r-x*y)) where w = 1 - x*x/2 and tmp is the tiny
// correction term 1 - x*x/2 - w.
func kernelCos(x, y float64) float64 {
	z := float64(x * x)
	w := float64(z * z)
	r := float64(z*(cosC1+float64(z*(cosC2+float64(z*cosC3))))) +
		float64(float64(w*w)*(cosC4+float64(z*(cosC5+float64(z*cosC6)))))
	hz := float64(0.5 * z)
	w = 1.0 - hz

	return w + (((1.0 - w) - hz) + (float64(z*r) - float64(x*y)))
}

// Coefficients of __tan.
var tanT = [...]float64{
	3.33333333333334091986e-01,  // 3FD55555, 55555563
	1.33333333333201242699e-01,  // 3FC11111, 1110FE7A
	5.39682539762260521377e-02,  // 3FABA1BA, 1BB341FE
	2.18694882948595424599e-02,  // 3F9664F4, 8406D637
	8.86323982359930005737e-03,  // 3F8226E3, E96E8493
	3.59207910759131235356e-03,  // 3F6D6D22, C9560328
	1.45620945432529025516e-03,  // 3F57DBC8, FEE08315
	5.88041240820264096874e-04,  // 3F4344D8, F2F26501
	2.46463134818469906812e-04,  // 3F3026F7, 1A8D1068
	7.81794442939557092300e-05,  // 3F147E88, A03792A6
	7.14072491382608190305e-05,  // 3F12B80F, 32F0A7E9
	-1.85586374855275456654e-05, // BEF375CB, DB605373
	2.59073051863633712884e-05,  // 3EFB2A70, 74BF7AD4
}

const (
	tanPio4   float64 = 7.85398163397448278999e-01 // 3FE921FB, 54442D18
	tanPio4lo float64 = 3.06161699786838301793e-17 // 3C81A626, 33145C07
)

// kernelTan is __tan(x, y, odd): on ~[-pi/4, pi/4] (except on -0), tan(x+y)
// if odd is 0 and -1/tan(x+y) if odd is 1, where y is the tail of x.
//
// tan(x) is approximated by an odd polynomial of degree 27 on [0,0.67434]:
//
//	tan(x) ~ x + T1*x^3 + ... + T13*x^27
//
// and tan(x+y) ~ tan(x) + (1+x*x)*y. With
// r = x^3*(T2+x^2*(T3+x^2*(...+x^2*(T12+x^2*T13)))),
// tan(x+y) = x + (T1*x^3 + (x^2*(r+y)+y)). For x in [0.67434,pi/4], with
// y = pi/4 - x, tan(x) = (1-tan(y))/(1+tan(y))
// = 1 - 2*(tan(y) - (tan(y)^2)/(1+tan(y))).
func kernelTan(x, y float64, odd int) float64 {
	hx := highWord(x)
	big := hx&0x7fffffff >= 0x3FE59428 // |x| >= 0.6744
	sign := false

	if big {
		sign = hx>>31 != 0
		if sign {
			x = -x
			y = -y
		}

		x = (tanPio4 - x) + (tanPio4lo - y)
		y = 0.0
	}

	z := float64(x * x)
	w := float64(z * z)

	// Break x^5*(T[1]+x^2*T[2]+...) into
	// x^5(T[1]+x^4*T[3]+...+x^20*T[11]) +
	// x^5(x^2*(T[2]+x^4*T[4]+...+x^22*[T12]))
	r := tanT[9] + float64(w*tanT[11])
	r = tanT[7] + float64(w*r)
	r = tanT[5] + float64(w*r)
	r = tanT[3] + float64(w*r)
	r = tanT[1] + float64(w*r)
	v := tanT[10] + float64(w*tanT[12])
	v = tanT[8] + float64(w*v)
	v = tanT[6] + float64(w*v)
	v = tanT[4] + float64(w*v)
	v = float64(z * (tanT[2] + float64(w*v)))
	s := float64(z * x)
	r = y + float64(z*(float64(s*(r+v))+y)) + float64(s*tanT[0])
	w = x + r

	if big {
		s = float64(1 - 2*odd)
		v = s - float64(2.0*(x+(r-float64(w*w)/(w+s))))

		if sign {
			return -v
		}

		return v
	}

	if odd == 0 {
		return w
	}

	// -1.0/(x+r) has up to 2ulp error, so compute it accurately
	w0 := clearLowWord(w)
	v = r - (w0 - x) // w0+v = r+x
	a := -1.0 / w
	a0 := clearLowWord(a)

	return a0 + float64(a*(1.0+float64(a0*w0)+float64(a0*v)))
}
