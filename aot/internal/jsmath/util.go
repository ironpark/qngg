package jsmath

import "math"

// Bit access, as musl's asuint64, asdouble and the word macros of libm.h.

func asuint64(x float64) uint64 { return math.Float64bits(x) }

func asdouble(i uint64) float64 { return math.Float64frombits(i) }

// highWord is GET_HIGH_WORD: the upper 32 bits of x.
func highWord(x float64) uint32 { return uint32(math.Float64bits(x) >> 32) }

// lowWord is GET_LOW_WORD: the lower 32 bits of x.
func lowWord(x float64) uint32 { return uint32(math.Float64bits(x)) }

// clearLowWord is SET_LOW_WORD(x, 0).
func clearLowWord(x float64) float64 {
	return math.Float64frombits(math.Float64bits(x) &^ 0xffffffff)
}

// top12 is the sign and exponent bits of x.
func top12(x float64) uint32 { return uint32(math.Float64bits(x) >> 52) }

// Values of top12 for the constants the ARM routines compare with.
const (
	top12Tiny = 0x3c9 // top12(0x1p-54)
	top12_512 = 0x408 // top12(512.0)
	top12Big  = 0x409 // top12(1024.0)
	top12Inf  = 0x7ff // top12(INFINITY)
)

// The error handlers of musl's math (__math_oflow and friends). Their
// results do not depend on the floating-point environment WebAssembly lacks,
// so they are returned directly: fp_barrier(±0x1p769) * 0x1p769 is ±Inf and
// fp_barrier(±0x1p-767) * 0x1p-767 is ±0.

// mathOflow is __math_oflow: +Inf, or -Inf if sign is not 0.
func mathOflow(sign uint32) float64 {
	if sign != 0 {
		return math.Inf(-1)
	}

	return math.Inf(1)
}

// mathUflow is __math_uflow: +0, or -0 if sign is not 0.
func mathUflow(sign uint32) float64 {
	if sign != 0 {
		return math.Copysign(0, -1)
	}

	return 0
}

// mathDivzero is __math_divzero: ±1/0.
func mathDivzero(sign uint32) float64 {
	if sign != 0 {
		return math.Inf(-1)
	}

	return math.Inf(1)
}

// mathInvalid is __math_invalid: (x - x) / (x - x), a NaN.
func mathInvalid(x float64) float64 {
	return (x - x) / (x - x)
}

// scalbn is musl's scalbn: x * 2^n with a single rounding.
//
// origin: musl src/math/scalbn.c.
func scalbn(x float64, n int) float64 {
	y := x

	if n > 1023 {
		y = float64(y * 0x1p1023)
		n -= 1023

		if n > 1023 {
			y = float64(y * 0x1p1023)
			n -= 1023

			if n > 1023 {
				n = 1023
			}
		}
	} else if n < -1022 {
		// make sure final n < -53 to avoid double
		// rounding in the subnormal range
		y = float64(y * (0x1p-1022 * 0x1p53))
		n += 1022 - 53

		if n < -1022 {
			y = float64(y * (0x1p-1022 * 0x1p53))
			n += 1022 - 53

			if n < -1022 {
				n = -1022
			}
		}
	}

	return float64(y * math.Float64frombits(uint64(0x3ff+n)<<52))
}
