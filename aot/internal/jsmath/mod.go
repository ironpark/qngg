// Ported from wasi-libc (wasi-sdk-34) libc-top-half/musl/src/math/fmod.c,
// part of musl (MIT license; see NOTICE).

package jsmath

import "math"

// Mod returns the floating-point remainder of a/b, whose sign is that of
// a, bit-identical to QuickJS-NG's a % b on numbers (C's fmod). The
// remainder is exact, so it equals Go's math.Mod; it is computed here, as
// musl does, with integer operations only.
func Mod(a, b float64) float64 {
	uxi := asuint64(a)
	uyi := asuint64(b)
	ex := int((uxi >> 52) & 0x7ff)
	ey := int((uyi >> 52) & 0x7ff)
	sx := uxi >> 63

	if uyi<<1 == 0 || math.IsNaN(b) || ex == 0x7ff {
		return float64(a*b) / float64(a*b)
	}

	if uxi<<1 <= uyi<<1 {
		if uxi<<1 == uyi<<1 {
			return math.Copysign(0, a) // 0*x
		}

		return a
	}

	// normalize x and y
	if ex == 0 {
		for i := uxi << 12; i>>63 == 0; i <<= 1 {
			ex--
		}

		uxi <<= uint(-ex + 1)
	} else {
		uxi &= ^uint64(0) >> 12
		uxi |= 1 << 52
	}

	if ey == 0 {
		for i := uyi << 12; i>>63 == 0; i <<= 1 {
			ey--
		}

		uyi <<= uint(-ey + 1)
	} else {
		uyi &= ^uint64(0) >> 12
		uyi |= 1 << 52
	}

	// x mod y
	for ; ex > ey; ex-- {
		i := uxi - uyi
		if i>>63 == 0 {
			if i == 0 {
				return math.Copysign(0, a)
			}

			uxi = i
		}

		uxi <<= 1
	}

	i := uxi - uyi
	if i>>63 == 0 {
		if i == 0 {
			return math.Copysign(0, a)
		}

		uxi = i
	}

	for uxi>>52 == 0 {
		uxi <<= 1
		ex--
	}

	// scale result
	if ex > 0 {
		uxi -= 1 << 52
		uxi |= uint64(ex) << 52
	} else {
		uxi >>= uint(-ex + 1)
	}

	uxi |= sx << 63

	return asdouble(uxi)
}
