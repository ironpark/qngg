package jsmath

import (
	"math"
	"math/rand/v2"
	"testing"
)

// TestScalbn checks musl's scalbn, which the public functions only call with
// moderate exponents, against math.Ldexp over the whole range: both compute
// x * 2^n with a single rounding.
func TestScalbn(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))

	for i := range 200_000 {
		x := math.Float64frombits(r.Uint64()&^(0x7ff<<52) | r.Uint64N(0x7ff)<<52)
		n := r.IntN(8800) - 4400

		if i < 8800 {
			n = i - 4400
		}

		got, want := scalbn(x, n), math.Ldexp(x, n)
		if math.Float64bits(got) != math.Float64bits(want) {
			t.Fatalf("scalbn(%v, %d) = %v, math.Ldexp %v", x, n, got, want)
		}
	}
}
