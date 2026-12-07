// Ported from wasi-libc (wasi-sdk-34) libc-top-half/musl/src/math/asin.c,
// acos.c, atan.c and atan2.c.
//
// origin: FreeBSD /usr/src/lib/msun/src/e_asin.c, e_acos.c and e_atan2.c:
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
// origin: FreeBSD /usr/src/lib/msun/src/s_atan.c:
//
// ====================================================
// Copyright (C) 1993 by Sun Microsystems, Inc. All rights reserved.
//
// Developed at SunPro, a Sun Microsystems, Inc. business.
// Permission to use, copy, modify, and distribute this
// software is freely granted, provided that this notice
// is preserved.
// ====================================================

package jsmath

import "math"

const (
	pio2Hi float64 = 1.57079632679489655800e+00 // 0x3FF921FB, 0x54442D18
	pio2Lo float64 = 6.12323399573676603587e-17 // 0x3C91A626, 0x33145C07
)

// Coefficients for R(x^2) of asin and acos.
const (
	asinPS0 float64 = 1.66666666666666657415e-01  // 0x3FC55555, 0x55555555
	asinPS1 float64 = -3.25565818622400915405e-01 // 0xBFD4D612, 0x03EB6F7D
	asinPS2 float64 = 2.01212532134862925881e-01  // 0x3FC9C155, 0x0E884455
	asinPS3 float64 = -4.00555345006794114027e-02 // 0xBFA48228, 0xB5688F3B
	asinPS4 float64 = 7.91534994289814532176e-04  // 0x3F49EFE0, 0x7501B288
	asinPS5 float64 = 3.47933107596021167570e-05  // 0x3F023DE1, 0x0DFDF709
	asinQS1 float64 = -2.40339491173441421878e+00 // 0xC0033A27, 0x1C8A2D4B
	asinQS2 float64 = 2.02094576023350569471e+00  // 0x40002AE5, 0x9C598AC8
	asinQS3 float64 = -6.88283971605453293030e-01 // 0xBFE6066C, 0x1B8D0159
	asinQS4 float64 = 7.70381505559019352791e-02  // 0x3FB3B8C5, 0xB12E9282
)

// asinR is R(z) of asin.c and acos.c, which define it identically.
func asinR(z float64) float64 {
	p := asinPS4 + float64(z*asinPS5)
	p = asinPS3 + float64(z*p)
	p = asinPS2 + float64(z*p)
	p = asinPS1 + float64(z*p)
	p = float64(z * (asinPS0 + float64(z*p)))
	q := asinQS3 + float64(z*asinQS4)
	q = asinQS2 + float64(z*q)
	q = asinQS1 + float64(z*q)
	q = 1.0 + float64(z*q)

	return p / q
}

// Asin returns the arcsine of x, bit-identical to QuickJS-NG's Math.asin.
func Asin(x float64) float64 {
	hx := highWord(x)
	ix := hx & 0x7fffffff

	// |x| >= 1 or nan
	if ix >= 0x3ff00000 {
		lx := lowWord(x)
		if (ix-0x3ff00000)|lx == 0 {
			// asin(1) = +-pi/2 with inexact
			return float64(x*pio2Hi) + 0x1p-120
		}

		return 0 / (x - x)
	}

	// |x| < 0.5
	if ix < 0x3fe00000 {
		// if 0x1p-1022 <= |x| < 0x1p-26, avoid raising underflow
		if ix < 0x3e500000 && ix >= 0x00100000 {
			return x
		}

		return x + float64(x*asinR(float64(x*x)))
	}

	// 1 > |x| >= 0.5
	z := float64((1 - math.Abs(x)) * 0.5)
	s := math.Sqrt(z)
	r := asinR(z)

	if ix >= 0x3fef3333 { // if |x| > 0.975
		x = pio2Hi - (float64(2*(s+float64(s*r))) - pio2Lo)
	} else {
		// f+c = sqrt(z)
		f := clearLowWord(s)
		c := (z - float64(f*f)) / (s + f)
		x = float64(0.5*pio2Hi) - (float64(float64(2*s)*r) - (pio2Lo - float64(2*c)) - (float64(0.5*pio2Hi) - float64(2*f)))
	}

	if hx>>31 != 0 {
		return -x
	}

	return x
}

// Acos returns the arccosine of x, bit-identical to QuickJS-NG's Math.acos.
func Acos(x float64) float64 {
	hx := highWord(x)
	ix := hx & 0x7fffffff

	// |x| >= 1 or nan
	if ix >= 0x3ff00000 {
		lx := lowWord(x)
		if (ix-0x3ff00000)|lx == 0 {
			// acos(1)=0, acos(-1)=pi
			if hx>>31 != 0 {
				return float64(2*pio2Hi) + 0x1p-120
			}

			return 0
		}

		return 0 / (x - x)
	}

	// |x| < 0.5
	if ix < 0x3fe00000 {
		if ix <= 0x3c600000 { // |x| < 2**-57
			return pio2Hi + 0x1p-120
		}

		return pio2Hi - (x - (pio2Lo - float64(x*asinR(float64(x*x)))))
	}

	// x < -0.5
	if hx>>31 != 0 {
		z := float64((1.0 + x) * 0.5)
		s := math.Sqrt(z)
		w := float64(asinR(z)*s) - pio2Lo

		return float64(2 * (pio2Hi - (s + w)))
	}

	// x > 0.5
	z := float64((1.0 - x) * 0.5)
	s := math.Sqrt(z)
	df := clearLowWord(s)
	c := (z - float64(df*df)) / (s + df)
	w := float64(asinR(z)*s) + c

	return float64(2 * (df + w))
}

var atanHi = [...]float64{
	4.63647609000806093515e-01, // atan(0.5)hi 0x3FDDAC67, 0x0561BB4F
	7.85398163397448278999e-01, // atan(1.0)hi 0x3FE921FB, 0x54442D18
	9.82793723247329054082e-01, // atan(1.5)hi 0x3FEF730B, 0xD281F69B
	1.57079632679489655800e+00, // atan(inf)hi 0x3FF921FB, 0x54442D18
}

var atanLo = [...]float64{
	2.26987774529616870924e-17, // atan(0.5)lo 0x3C7A2B7F, 0x222F65E2
	3.06161699786838301793e-17, // atan(1.0)lo 0x3C81A626, 0x33145C07
	1.39033110312309984516e-17, // atan(1.5)lo 0x3C700788, 0x7AF0CBBD
	6.12323399573676603587e-17, // atan(inf)lo 0x3C91A626, 0x33145C07
}

var atanT = [...]float64{
	3.33333333333329318027e-01,  // 0x3FD55555, 0x5555550D
	-1.99999999998764832476e-01, // 0xBFC99999, 0x9998EBC4
	1.42857142725034663711e-01,  // 0x3FC24924, 0x920083FF
	-1.11111104054623557880e-01, // 0xBFBC71C6, 0xFE231671
	9.09088713343650656196e-02,  // 0x3FB745CD, 0xC54C206E
	-7.69187620504482999495e-02, // 0xBFB3B0F2, 0xAF749A6D
	6.66107313738753120669e-02,  // 0x3FB10D66, 0xA0D03D51
	-5.83357013379057348645e-02, // 0xBFADDE2D, 0x52DEFD9A
	4.97687799461593236017e-02,  // 0x3FA97B4B, 0x24760DEB
	-3.65315727442169155270e-02, // 0xBFA2B444, 0x2C6A6C2F
	1.62858201153657823623e-02,  // 0x3F90AD3A, 0xE322DA11
}

// Atan returns the arctangent of x, bit-identical to QuickJS-NG's
// Math.atan.
func Atan(x float64) float64 {
	ix := highWord(x)
	sign := ix >> 31
	ix &= 0x7fffffff

	if ix >= 0x44100000 { // if |x| >= 2^66
		if math.IsNaN(x) {
			return x
		}

		z := atanHi[3] + 0x1p-120
		if sign != 0 {
			return -z
		}

		return z
	}

	var id int

	if ix < 0x3fdc0000 { // |x| < 0.4375
		if ix < 0x3e400000 { // |x| < 2^-27
			return x
		}

		id = -1
	} else {
		x = math.Abs(x)

		switch {
		case ix < 0x3fe60000: //  7/16 <= |x| < 11/16
			id = 0
			x = (float64(2.0*x) - 1.0) / (2.0 + x)
		case ix < 0x3ff30000: // 11/16 <= |x| < 19/16
			id = 1
			x = (x - 1.0) / (x + 1.0)
		case ix < 0x40038000: // |x| < 2.4375
			id = 2
			x = (x - 1.5) / (1.0 + float64(1.5*x))
		default: // 2.4375 <= |x| < 2^66
			id = 3
			x = -1.0 / x
		}
	}

	// end of argument reduction
	z := float64(x * x)
	w := float64(z * z)

	// break sum from i=0 to 10 aT[i]z**(i+1) into odd and even poly
	s1 := atanT[8] + float64(w*atanT[10])
	s1 = atanT[6] + float64(w*s1)
	s1 = atanT[4] + float64(w*s1)
	s1 = atanT[2] + float64(w*s1)
	s1 = float64(z * (atanT[0] + float64(w*s1)))
	s2 := atanT[7] + float64(w*atanT[9])
	s2 = atanT[5] + float64(w*s2)
	s2 = atanT[3] + float64(w*s2)
	s2 = float64(w * (atanT[1] + float64(w*s2)))

	if id < 0 {
		return x - float64(x*(s1+s2))
	}

	z = atanHi[id] - ((float64(x*(s1+s2)) - atanLo[id]) - x)
	if sign != 0 {
		return -z
	}

	return z
}

const (
	atan2Pi   float64 = 3.1415926535897931160e+00 // 0x400921FB, 0x54442D18
	atan2PiLo float64 = 1.2246467991473531772e-16 // 0x3CA1A626, 0x33145C07
)

// Atan2 returns the arctangent of y/x, using the signs of both to determine
// the quadrant, bit-identical to QuickJS-NG's Math.atan2(y, x).
func Atan2(y, x float64) float64 {
	if math.IsNaN(x) || math.IsNaN(y) {
		return x + y
	}

	ix, lx := highWord(x), lowWord(x)
	iy, ly := highWord(y), lowWord(y)

	if (ix-0x3ff00000)|lx == 0 { // x = 1.0
		return Atan(y)
	}

	m := ((iy >> 31) & 1) | ((ix >> 30) & 2) // 2*sign(x)+sign(y)
	ix &= 0x7fffffff
	iy &= 0x7fffffff

	// when y = 0
	if iy|ly == 0 {
		switch m {
		case 0, 1:
			return y // atan(+-0,+anything)=+-0
		case 2:
			return atan2Pi // atan(+0,-anything) = pi
		default:
			return -atan2Pi // atan(-0,-anything) =-pi
		}
	}

	// when x = 0
	if ix|lx == 0 {
		if m&1 != 0 {
			return -atan2Pi / 2
		}

		return atan2Pi / 2
	}

	// when x is INF
	if ix == 0x7ff00000 {
		return atan2InfX(m, iy == 0x7ff00000)
	}

	// |y/x| > 0x1p64
	if ix+(64<<20) < iy || iy == 0x7ff00000 {
		if m&1 != 0 {
			return -atan2Pi / 2
		}

		return atan2Pi / 2
	}

	// z = atan(|y/x|) without spurious underflow
	var z float64
	if m&2 != 0 && iy+(64<<20) < ix { // |y/x| < 0x1p-64, x<0
		z = 0
	} else {
		z = Atan(math.Abs(y / x))
	}

	switch m {
	case 0:
		return z // atan(+,+)
	case 1:
		return -z // atan(-,+)
	case 2:
		return atan2Pi - (z - atan2PiLo) // atan(+,-)
	default: // case 3
		return (z - atan2PiLo) - atan2Pi // atan(-,-)
	}
}

// atan2InfX is atan2 for x = ±Inf, quadrant m = 2*sign(x)+sign(y), and y
// infinite or finite.
func atan2InfX(m uint32, infY bool) float64 {
	if infY {
		switch m {
		case 0:
			return atan2Pi / 4 // atan(+INF,+INF)
		case 1:
			return -atan2Pi / 4 // atan(-INF,+INF)
		case 2:
			return 3 * atan2Pi / 4 // atan(+INF,-INF)
		default:
			return -3 * atan2Pi / 4 // atan(-INF,-INF)
		}
	}

	switch m {
	case 0:
		return 0.0 // atan(+...,+INF)
	case 1:
		return math.Copysign(0, -1) // atan(-...,+INF)
	case 2:
		return atan2Pi // atan(+...,-INF)
	default:
		return -atan2Pi // atan(-...,-INF)
	}
}
