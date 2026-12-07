package jsmath_test

import (
	"math"
	"math/big"
	"math/rand/v2"
)

// Input generators for the differential tests.

var (
	nan             = math.NaN()
	inf             = math.Inf(1)
	minSubnormal    = math.Float64frombits(1)
	maxSubnormal    = math.Float64frombits(0x000fffffffffffff)
	minNormal       = math.Float64frombits(0x0010000000000000)
	negZero         = math.Copysign(0, -1)
	piDigits, _     = new(big.Float).SetPrec(1024).SetString(piString)
	halfPiDigits    = new(big.Float).SetPrec(1024).Quo(piDigits, big.NewFloat(2))
	quarterPiDigits = new(big.Float).SetPrec(1024).Quo(piDigits, big.NewFloat(4))
)

const piString = "3.14159265358979323846264338327950288419716939937510582097494459230781640628620899862803482534211706798214808651328230664709384460955058223172535940812848111745028410270193852110555964462294895493038196442881097566593344612847564823378678316527120190914564856692346034861045432664821339360726024914127"

// specials are the special values every function is checked on: zeros,
// infinities, NaN, the subnormal and normal extremes, and small integers
// and halves, with both signs, and some ordinary values.
func specials() []float64 {
	base := []float64{
		0, inf, nan, minSubnormal, maxSubnormal, minNormal, math.MaxFloat64,
		1, 0.5, 2, 3, 10, 0.1, math.Pi, math.Pi / 2, math.Pi / 4, math.E,
		0x1p-54, 0x1p-27, 0x1p-26, 0x1p52, 0x1p53, 0x1p63, 0x1p64, 0x1p1023, 1e-300, 1e300,
	}

	out := make([]float64, 0, 2*len(base))
	for _, v := range base {
		out = append(out, v, -v)
	}

	return out
}

// around returns x and the k floats on either side of it, in bit-pattern
// order within its sign (so below +0 come no negative values).
func around(x float64, k int) []float64 {
	if math.IsNaN(x) {
		return []float64{x}
	}

	out := []float64{x}
	down, up := x, x

	for range k {
		down = math.Nextafter(down, math.Inf(-1))
		up = math.Nextafter(up, math.Inf(1))
		out = append(out, down, up)
	}

	return out
}

// aroundAll returns around(x, k) for each x.
func aroundAll(xs []float64, k int) []float64 {
	var out []float64
	for _, x := range xs {
		out = append(out, around(x, k)...)
	}

	return out
}

// withSigns returns xs followed by their negations.
func withSigns(xs []float64) []float64 {
	out := make([]float64, 0, 2*len(xs))
	for _, x := range xs {
		out = append(out, x, -x)
	}

	return out
}

// nearestMultiple returns the float64 nearest to k*c, computed exactly
// enough with big.Float, for k an integer given as a float64.
func nearestMultiple(k float64, c *big.Float) float64 {
	f, _ := new(big.Float).SetPrec(1024).Mul(new(big.Float).SetPrec(1024).SetFloat64(k), c).Float64()

	return f
}

// highWordInputs returns, for each high word, floats with that high word and
// low words 0, 1, 0x7fffffff, 0x80000000 and 0xffffffff, with the high word
// minus and plus one, and both signs: the boundaries the fdlibm code tests.
func highWordInputs(his []uint32) []float64 {
	var out []float64

	for _, hi := range his {
		for _, h := range []uint32{hi - 1, hi, hi + 1} {
			for _, lo := range []uint32{0, 1, 0x7fffffff, 0x80000000, 0xffffffff} {
				out = append(out, math.Float64frombits(uint64(h)<<32|uint64(lo)))
			}
		}
	}

	return withSigns(out)
}

// newRand returns a deterministic generator for stream.
func newRand(seed uint64, stream string) *rand.Rand {
	var h uint64 = 14695981039346656037
	for i := range len(stream) {
		h = (h ^ uint64(stream[i])) * 1099511628211
	}

	return rand.New(rand.NewPCG(seed, h))
}

// uniformBits returns a float64 with uniformly random bits: any value,
// including NaNs and infinities, with every bit pattern equally likely.
func uniformBits(r *rand.Rand) float64 {
	return math.Float64frombits(r.Uint64())
}

// logUniform returns a finite float64 of random sign whose magnitude is
// log-uniform over all finite floats: a uniformly random exponent field,
// subnormals included, and a uniformly random mantissa.
func logUniform(r *rand.Rand) float64 {
	e := r.Uint64N(0x7ff)
	m := r.Uint64() & (1<<52 - 1)

	return math.Float64frombits(r.Uint64()&(1<<63) | e<<52 | m)
}

// logUniformIn returns a positive float64 with log-uniform magnitude in
// [2^lo, 2^hi).
func logUniformIn(r *rand.Rand, lo, hi float64) float64 {
	return math.Exp2(lo + (hi-lo)*r.Float64())
}

// uniformIn returns a float64 uniformly distributed in [a, b).
func uniformIn(r *rand.Rand, a, b float64) float64 {
	return a + (b-a)*r.Float64()
}

// randomSign returns x with a random sign.
func randomSign(r *rand.Rand, x float64) float64 {
	if r.IntN(2) == 0 {
		return -x
	}

	return x
}

// fill returns n values of gen.
func fill(n int, gen func() float64) []float64 {
	out := make([]float64, n)
	for i := range out {
		out[i] = gen()
	}

	return out
}

// cross returns all pairs (xs[i], ys[j]) as two slices.
func cross(xs, ys []float64) (px, py []float64) {
	for _, x := range xs {
		for _, y := range ys {
			px = append(px, x)
			py = append(py, y)
		}
	}

	return px, py
}
