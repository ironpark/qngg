package jsmath_test

import (
	"flag"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"strconv"
	"testing"

	"github.com/ironpark/qngg/aot/internal/jsmath"
)

// Every test compares the package with QuickJS-NG, bit for bit, on inputs
// chosen to reach every code path of the ported sources. The random tests
// draw randomCount inputs per function from each distribution: 50,000 by
// default, 5,000 with -short, and JSMATH_RANDOM when set (the acceptance run
// uses JSMATH_RANDOM=1000000). JSMATH_SEED changes their seed.

func TestMain(m *testing.M) {
	flag.Parse()

	code := m.Run()

	if s := summary(); s != "" && (testing.Verbose() || os.Getenv("JSMATH_SUMMARY") != "") {
		fmt.Print("inputs compared with QuickJS-NG, per operation:\n" + s)
	}

	os.Exit(code)
}

func randomCount() int {
	if s := os.Getenv("JSMATH_RANDOM"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 {
			panic("JSMATH_RANDOM must be a positive integer, got " + s)
		}

		return n
	}

	if testing.Short() {
		return 5_000
	}

	return 50_000
}

func randomSeed() uint64 {
	if s := os.Getenv("JSMATH_SEED"); s != "" {
		n, err := strconv.ParseUint(s, 0, 64)
		if err != nil {
			panic("JSMATH_SEED must be an unsigned integer, got " + s)
		}

		return n
	}

	return 1
}

func TestSpecialValues(t *testing.T) {
	sp := specials()

	unaryIn := aroundAll(sp, 3)
	for _, o := range unaryOps {
		requireNoMismatch(t, "special values", o, unaryIn, nil, nil)
	}

	px, py := cross(aroundAll(sp, 1), aroundAll(sp, 1))
	for _, o := range binaryOps {
		requireNoMismatch(t, "special pairs", o, px, py, nil)
	}

	small := []float64{0, negZero, inf, -inf, nan, 1, -1, minSubnormal, -maxSubnormal, math.MaxFloat64, 3, -4, 0x1p-600, 0x1p600}

	var tx, ty, tz []float64

	for _, x := range small {
		for _, y := range small {
			for _, z := range small {
				tx, ty, tz = append(tx, x), append(ty, y), append(tz, z)
			}
		}
	}

	for _, o := range hypotNOps {
		requireNoMismatch(t, "special triples", o, tx, ty, tz)
	}
}

func TestTrigReduction(t *testing.T) {
	r := newRand(randomSeed(), "trig")

	var xs []float64

	// Near multiples of pi/2 and pi/4: k*pi/2 for small k, sampled k up to
	// 1e6, and huge k up to the largest floats.
	for k := -2000; k <= 2000; k++ {
		xs = append(xs, around(nearestMultiple(float64(k), halfPiDigits), 3)...)
		xs = append(xs, around(nearestMultiple(float64(k), quarterPiDigits), 2)...)
	}

	// The acceptance run (randomCount() >= 1e6) takes every k up to 1e6,
	// the cancellation points of the medium reduction; other runs a
	// log-uniform sample of them.
	if randomCount() >= 1_000_000 {
		for k := 2001.0; k <= 1e6; k++ {
			xs = append(xs, around(randomSign(r, nearestMultiple(k, halfPiDigits)), 2)...)
			xs = append(xs, around(randomSign(r, nearestMultiple(k, quarterPiDigits)), 2)...)
		}
	} else {
		for range 20_000 {
			k := math.Round(logUniformIn(r, 0, math.Log2(1e6)))
			xs = append(xs, around(randomSign(r, nearestMultiple(k, halfPiDigits)), 2)...)
		}
	}

	for e := 20; e < 1024; e++ {
		for range 8 {
			k := math.Floor(math.Ldexp(1+r.Float64(), e))
			if x := nearestMultiple(k, halfPiDigits); !math.IsInf(x, 0) {
				xs = append(xs, around(randomSign(r, x), 2)...)
			}
		}
	}

	// The boundaries tested by sin, cos, tan, __tan and __rem_pio2.
	xs = append(xs, highWordInputs([]uint32{
		0x3fe921fb, 0x3e500000, 0x3e46a09e, 0x3e400000, 0x3fe59428,
		0x400f6a7a, 0x4002d97c, 0x401c463b, 0x4015fdbc, 0x4012d97c, 0x401921fb,
		0x400921fb, 0x3ff921fb, 0x413921fb, 0x7fefffff, 0x7fe00000,
	})...)

	// |x| around 2^20*pi/2, where the medium reduction ends, and known
	// hard cases: 6381956970095103*2^797 is the float closest to a multiple
	// of pi/2.
	xs = append(xs, aroundAll(withSigns([]float64{nearestMultiple(0x1p20, halfPiDigits)}), 64)...)
	xs = append(xs, aroundAll(withSigns([]float64{
		6381956970095103 * 0x1p797, 1e22, 0x1p120, 1e300, math.MaxFloat64, 0x1p1023, 0x1p1000,
		5.319372648326541e+255, 1.5707963267948966, 3.141592653589793,
	}), 16)...)

	// Medium-size arguments, where the second and third reduction rounds
	// apply near multiples of pi/2.
	xs = append(xs, fill(20_000, func() float64 { return randomSign(r, logUniformIn(r, -2, 21)) })...)

	for _, o := range unaryOps[:3] {
		requireNoMismatch(t, "trig reduction", o, xs, nil, nil)
	}
}

func TestInverseTrig(t *testing.T) {
	xs := highWordInputs([]uint32{
		0x3ff00000, 0x3fe00000, 0x3e500000, 0x00100000, 0x3fef3333, 0x3c600000,
		0x44100000, 0x3fdc0000, 0x3e400000, 0x3ff30000, 0x3fe60000, 0x40038000,
	})
	xs = append(xs, aroundAll(withSigns([]float64{1, 0.5, 0.975, 0.4375, 11.0 / 16, 19.0 / 16, 2.4375, 0x1p66, 0x1p-27, 0x1p-57}), 20)...)

	for _, o := range unaryOps[3:6] {
		requireNoMismatch(t, "inverse trig boundaries", o, xs, nil, nil)
	}
}

func TestAtan2Quadrants(t *testing.T) {
	q := withSigns([]float64{
		0, minSubnormal, minNormal, 0x1p-64, 0.5, 1, 1.5, 2, math.Pi, 0x1p64, 0x1p65, math.MaxFloat64, inf,
	})
	q = append(q, nan)
	px, py := cross(q, q)

	// The |y/x| > 2^64 and, for x < 0, |y/x| < 2^-64 thresholds, tested on
	// the high words: iy against ix + (64<<20) and back.
	for _, x := range []float64{1, 1.5, 3, 1e-300, 1e300, 0x1p-1000} {
		hx := math.Float64bits(x) >> 32
		for _, d := range []int64{-1, 0, 1} {
			for _, lo := range []uint64{0, 0xffffffff} {
				for _, sx := range []float64{1, -1} {
					for _, sy := range []float64{1, -1} {
						big := math.Float64frombits(uint64(int64(hx)+64<<20+d)<<32 | lo)
						tiny := math.Float64frombits(uint64(int64(hx)-64<<20+d)<<32 | lo)
						px = append(px, sy*big, sy*tiny)
						py = append(py, sx*x, sx*x)
					}
				}
			}
		}
	}

	requireNoMismatch(t, "atan2 quadrants", atan2Op, px, py, nil)
}

func TestExpLogThresholds(t *testing.T) {
	r := newRand(randomSeed(), "explog")

	// exp: overflow (709.78), smallest normal result (-708.40), underflow to
	// 0 (-745.13), the top12 tests at 2^-54, 512 and 1024, and both arms of
	// specialcase.
	expIn := aroundAll(withSigns([]float64{
		709.782712893384, 708.3964185322641, 745.1332191019411, 744.4400719213812, 708.39641853226408,
		512, 1024, 0x1p-54, 1, 0.5, 700, 708, 709, 710, 740, 745, 746, 1e-10, minNormal, 0x1p-1022,
	}), 32)
	expIn = append(expIn, fill(20_000, func() float64 { return uniformIn(r, -746, -700) })...)
	expIn = append(expIn, fill(20_000, func() float64 { return uniformIn(r, 700, 710) })...)
	requireNoMismatch(t, "exp thresholds", unaryOps[6], expIn, nil, nil)

	// log, log2, log10: 1 and the near-1 intervals, the normal-subnormal
	// boundary, every power of 2 and of 10, log10's reduction boundary at
	// sqrt(2)/2, and subnormals.
	logIn := around(1, 2000)
	logIn = append(logIn, aroundAll([]float64{
		1 - 0x1p-4, 1 + 0x1.09p-4, 1 - 0x1.5b51p-5, 1 + 0x1.6ab2p-5, minNormal, math.Sqrt2 / 2, math.Sqrt2,
		math.Float64frombits(0x3fe6a09e00000000), math.Float64frombits(0x3fe6a09f00000000),
	}, 64)...)

	for e := -1074; e <= 1023; e++ {
		logIn = append(logIn, around(math.Ldexp(1, e), 2)...)
	}

	for e := -323; e <= 308; e++ {
		logIn = append(logIn, around(math.Pow(10, float64(e)), 2)...)
	}

	logIn = append(logIn, fill(20_000, func() float64 { return 1 + uniformIn(r, -0.07, 0.07) })...)
	logIn = append(logIn, fill(20_000, func() float64 { return logUniformIn(r, -1074, -1022) })...)

	for _, o := range unaryOps[7:10] {
		requireNoMismatch(t, "log thresholds", o, logIn, nil, nil)
	}

	cbrtIn := aroundAll(withSigns([]float64{minNormal, maxSubnormal, minSubnormal, 1, 8, 27, 0x1p-1022, 0x1p1023}), 16)
	requireNoMismatch(t, "cbrt boundaries", unaryOps[10], cbrtIn, nil, nil)
}

func TestPowEdgeCases(t *testing.T) {
	r := newRand(randomSeed(), "pow")

	xs := withSigns([]float64{
		0, inf, 1, 0.5, 2, 3, 10, 0.9999, 1.0001, minSubnormal, maxSubnormal, minNormal, math.MaxFloat64,
		0x1p63, 0x1p-1000, 1e-300, 1e300, math.E,
	})
	xs = append(append(xs, nan), aroundAll([]float64{1, -1}, 4)...)

	ys := withSigns([]float64{
		0, inf, 0.5, 1, 2, 3, 7, 1.0 / 3, 0.49999999999999994, 0.1, 1e10, 1075, 1024, 1074, 1022,
		0x1p52, 0x1p52 + 1, 0x1p53, 0x1p53 - 1, 0x1p53 + 2, 0x1p63, 0x1p64, 1e300,
		0x1p-65, 0x1.749p62, 0x1.e7b6p-65,
	})
	ys = append(append(ys, nan), aroundAll(withSigns([]float64{0x1p-65, 0x1p63, 0x1p52, 0x1p53}), 2)...)

	px, py := cross(xs, ys)

	// The case Go's math.Pow gets wrong in the task statement.
	px, py = append(px, 0x1p63), append(py, 0.49999999999999994)

	// Results near overflow and underflow, with both signs: y*log2|x| near
	// 1024, -1022 (subnormal results) and -1075 (underflow to 0), and odd
	// integer y for negative x.
	for _, target := range []float64{1024, -1022, -1074, -1075, 1023.5, -1060} {
		for range 4000 {
			x := logUniformIn(r, -40, 40)
			t := target + uniformIn(r, -2, 2)
			px, py = append(px, x), append(py, t/math.Log2(x))

			y := 2*math.Floor(t/math.Log2(x)/2) + 1
			px, py = append(px, -x), append(py, y)
		}
	}

	// Subnormal x, x near 1 with huge y, and negative x with non-integer y.
	for range 4000 {
		px, py = append(px, logUniformIn(r, -1074, -1022)), append(py, uniformIn(r, -2, 2))
		px, py = append(px, 1+uniformIn(r, -1e-12, 1e-12)), append(py, randomSign(r, logUniformIn(r, 30, 70)))
		px, py = append(px, -logUniformIn(r, -10, 10)), append(py, uniformIn(r, -10, 10))
	}

	for _, o := range powOps {
		requireNoMismatch(t, "pow edge cases", o, px, py, nil)
	}
}

func TestModAndHypotEdgeCases(t *testing.T) {
	r := newRand(randomSeed(), "modhypot")

	sp := specials()
	px, py := cross(sp, sp)

	// Equal magnitudes, subnormal operands, and exponent gaps around 64
	// for hypot (and its 2^700 scalings) and across the range for fmod.
	for range 20_000 {
		x := logUniform(r)
		px, py = append(px, x), append(py, randomSign(r, math.Abs(x)))
		px, py = append(px, logUniformIn(r, -1074, -1022)), append(py, logUniformIn(r, -1074, -1022))
		px, py = append(px, x), append(py, x*math.Exp2(uniformIn(r, -70, 70)))
		px, py = append(px, randomSign(r, logUniformIn(r, 500, 1024))), append(py, logUniformIn(r, -1074, 1024))
	}

	requireNoMismatch(t, "mod edge cases", modOp, px, py, nil)
	requireNoMismatch(t, "hypot edge cases", hypotOp, px, py, nil)
}

// domains are, per operation, distributions over the inputs on which the
// function does real work, which uniform bit patterns rarely produce (most
// random pow pairs overflow, underflow or round to 1, for example).
var domains = map[string]func(r *rand.Rand) (x, y float64){
	"sin": trigDomain, "cos": trigDomain, "tan": trigDomain,
	"asin":  func(r *rand.Rand) (float64, float64) { return uniformIn(r, -1, 1), 0 },
	"acos":  func(r *rand.Rand) (float64, float64) { return uniformIn(r, -1, 1), 0 },
	"atan":  func(r *rand.Rand) (float64, float64) { return randomSign(r, logUniformIn(r, -30, 70)), 0 },
	"exp":   func(r *rand.Rand) (float64, float64) { return uniformIn(r, -746, 710), 0 },
	"log":   logDomain,
	"log2":  logDomain,
	"log10": logDomain,
	"cbrt":  func(r *rand.Rand) (float64, float64) { return randomSign(r, logUniformIn(r, -1074, 1024)), 0 },
	"atan2": func(r *rand.Rand) (float64, float64) {
		x := randomSign(r, logUniformIn(r, -1000, 1000))

		return x * randomSign(r, math.Exp2(uniformIn(r, -70, 70))), x
	},
	"pow": powDomain, "**": powDomain,
	"%": func(r *rand.Rand) (float64, float64) {
		x := randomSign(r, logUniformIn(r, -1074, 1024))

		return x, randomSign(r, x*math.Exp2(uniformIn(r, -60, 5)))
	},
	"hypot": func(r *rand.Rand) (float64, float64) {
		x := randomSign(r, logUniformIn(r, -1074, 1024))

		return x, randomSign(r, x*math.Exp2(uniformIn(r, -70, 70)))
	},
}

func trigDomain(r *rand.Rand) (float64, float64) {
	switch r.IntN(3) {
	case 0:
		return uniformIn(r, -8*math.Pi, 8*math.Pi), 0
	case 1:
		return randomSign(r, logUniformIn(r, -30, 21)), 0
	default:
		return randomSign(r, logUniformIn(r, 20, 1024)), 0
	}
}

func logDomain(r *rand.Rand) (float64, float64) {
	if r.IntN(2) == 0 {
		return 1 + uniformIn(r, -0.1, 0.1), 0
	}

	return logUniformIn(r, -1074, 1024), 0
}

// powDomain draws x and y with y*log2|x| in [-1100, 1100], negative x with
// integer y included, so that the result is mostly finite and nonzero.
func powDomain(r *rand.Rand) (float64, float64) {
	x := logUniformIn(r, -1074, 1024)
	if r.IntN(8) == 0 {
		x = 1 + uniformIn(r, -0.01, 0.01)
	}

	y := uniformIn(r, -1100, 1100) / math.Log2(x)
	if math.IsInf(y, 0) || math.IsNaN(y) {
		y = uniformIn(r, -1e6, 1e6)
	}

	if r.IntN(4) == 0 {
		y = math.Round(y)
		x = -x
	}

	return x, y
}

func TestRandom(t *testing.T) {
	n := randomCount()
	seed := randomSeed()

	for _, o := range append(append([]op(nil), unaryOps...), binaryOps...) {
		r := newRand(seed, o.name)
		dom := domains[o.name]

		for _, dist := range []struct {
			name string
			gen  func() (float64, float64)
		}{
			{"uniform bits", func() (float64, float64) { return uniformBits(r), uniformBits(r) }},
			{"log-uniform", func() (float64, float64) { return logUniform(r), logUniform(r) }},
			{"domain", func() (float64, float64) { return dom(r) }},
		} {
			xs, ys := make([]float64, n), make([]float64, n)
			for i := range xs {
				xs[i], ys[i] = dist.gen()
			}

			requireNoMismatch(t, "random "+dist.name, o, xs, ys, nil)
		}
	}

	r := newRand(seed, "hypotN")
	m := max(n/4, 1000)

	for _, gen := range []func() float64{func() float64 { return uniformBits(r) }, func() float64 { return logUniform(r) }} {
		xs, ys, zs := fill(m, gen), fill(m, gen), fill(m, gen)
		for _, o := range hypotNOps {
			requireNoMismatch(t, "random", o, xs, ys, zs)
		}
	}
}

// TestModIsMathMod checks that Mod, a port of musl's fmod, equals Go's
// math.Mod, as fmod is exact: Mod is documented as such.
func TestModIsMathMod(t *testing.T) {
	r := newRand(randomSeed(), "modismathmod")
	sp := specials()
	px, py := cross(aroundAll(sp, 2), aroundAll(sp, 2))

	for range randomCount() {
		x, y := domains["%"](r)
		px, py = append(px, x, logUniform(r), uniformBits(r)), append(py, y, logUniform(r), uniformBits(r))
	}

	bad := 0

	for i, x := range px {
		if got, want := jsmath.Mod(x, py[i]), math.Mod(x, py[i]); !sameBits(got, want) {
			if bad++; bad <= 10 {
				t.Errorf("Mod(%v, %v) = %v, math.Mod %v", x, py[i], got, want)
			}
		}
	}

	t.Logf("Mod and math.Mod agree on %d of %d inputs", len(px)-bad, len(px))
}

// FuzzJSMath compares every function with QuickJS-NG on the fuzzer's
// inputs: x, y and z are the arguments of the unary, binary and variadic
// operations, in that order.
func FuzzJSMath(f *testing.F) {
	sp := specials()
	for i, x := range sp {
		f.Add(x, sp[(i*7+3)%len(sp)], sp[(i*13+5)%len(sp)])
	}

	f.Add(math.Pi, 0x1p63, 0.49999999999999994)
	f.Add(0x1p63, 0.49999999999999994, 1.0)
	f.Add(6381956970095103*0x1p797, 709.782712893384, -745.1332191019411)

	f.Fuzz(func(t *testing.T, x, y, z float64) {
		js, err := getOracle(t).evalAll(x, y, z)
		if err != nil {
			t.Fatal(err)
		}

		for k, o := range allOps {
			if got := o.f(x, y, z); !sameBits(got, js[k]) {
				t.Errorf("%v", mismatch{opName: o.name, x: x, y: y, z: z, got: got, js: js[k]})
			}
		}
	})
}
