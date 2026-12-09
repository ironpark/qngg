package wasmgen

import (
	"math"

	"github.com/ironpark/qngg/aot/internal/ir"
)

// Pure-Wasm fast approximations for transcendental Math functions, enabled
// only when EmitOptions.FastMath (or SharedConfig.FastMath) is true.
//
// Each helper runs entirely inside the generated Wasm module (zero host or
// cross-module call overhead on the hot path) while maintaining <= ~2-4 ULP
// accuracy and ECMAScript-compliant handling of NaN, ±0, ±Inf, negative
// arguments, subnormals, and large angles. Default (FastMath == false) code
// generation does not emit or reference any of these helpers and stays 100%
// bit-identical 0-ULP via libm.wasm.

type fastMathKind uint8

const (
	fastMathSin fastMathKind = iota
	fastMathCos
	fastMathTan
	fastMathExp
	fastMathLog
	fastMathPow
	numFastMath
)

// useFastMath marks helper k as used and returns its unresolved funcRef.
func (m *moduleEmitter) useFastMath(k fastMathKind) funcRef {
	if !m.fastMathUsed[k] {
		m.fastMathUsed[k] = true

		// Register any cold-path libm fallback imports up front so the module's
		// import section includes them before module assembly.
		switch k {
		case fastMathSin:
			m.useHost(mathHostByFunc[ir.MathSin])
		case fastMathCos:
			m.useHost(mathHostByFunc[ir.MathCos])
		case fastMathTan:
			m.useHost(mathHostByFunc[ir.MathTan])
		case fastMathPow:
			m.useHost(hostPow)
		}
	}

	return funcRef{kind: refFastMath, index: int(k)}
}

// buildFastMathFunc constructs the internal Wasm function for helper k.
func buildFastMathFunc(m *moduleEmitter, k fastMathKind) moduleFunc {
	switch k {
	case fastMathSin:
		return fastSinCosFunc(m, false)
	case fastMathCos:
		return fastSinCosFunc(m, true)
	case fastMathTan:
		return fastTanFunc(m)
	case fastMathExp:
		return fastExpFunc()
	case fastMathLog:
		return fastLogFunc()
	default: // fastMathPow
		return fastPowFunc(m)
	}
}

// mathFastKind maps MathFn to its fast-math helper, or -1 if none.
func mathFastKind(fn ir.MathFn) (fastMathKind, bool) {
	switch fn {
	case ir.MathSin:
		return fastMathSin, true
	case ir.MathCos:
		return fastMathCos, true
	case ir.MathTan:
		return fastMathTan, true
	case ir.MathExp:
		return fastMathExp, true
	case ir.MathLog:
		return fastMathLog, true
	default:
		return 0, false
	}
}

// Constants for Cody-Waite range reduction and minimax polynomials (fdlibm/musl
// coefficients, accurate to < 2^-58 on their reduced intervals).
const (
	fmTrigFastLimit = 1048576.0 // 2^20: |k| < 2^20 => k*pio2_1 and k*pio2_2 are exact
	fmInvPio2       = 6.36619772367581382433e-01
	fmInvLn2        = 1.44269504088896340736e+00
	fmExpUnderflow  = -745.1332191019412
)

var (
	// Smallest float64 x for which exp(x) overflows to +Inf (nextafter(ln(MaxFloat64), +Inf)).
	fmExpOverflow = math.Float64frombits(0x40862e42fefa39f0)

	fmPio2_1 = math.Float64frombits(0x3ff921fb54400000) // 33 bits, 20 trailing zeros
	fmPio2_2 = math.Float64frombits(0x3dd0b4611a600000) // 33 bits, 20 trailing zeros
	fmPio2_3 = math.Float64frombits(0x3ba3198a2e037073) // remaining 53 bits

	fmS1 = math.Float64frombits(0xbfc5555555555549)
	fmS2 = math.Float64frombits(0x3f8111111110f8a6)
	fmS3 = math.Float64frombits(0xbf2a01a019c161d5)
	fmS4 = math.Float64frombits(0x3ec71de357b1fe7d)
	fmS5 = math.Float64frombits(0xbe5ae5e68a2b9ceb)
	fmS6 = math.Float64frombits(0x3de5d93a5acfd57c)

	fmC1 = math.Float64frombits(0x3fa555555555554c)
	fmC2 = math.Float64frombits(0xbf56c16c16c15177)
	fmC3 = math.Float64frombits(0x3efa01a019cb1590)
	fmC4 = math.Float64frombits(0xbe927e4f809c52ad)
	fmC5 = math.Float64frombits(0x3e21ee9ebdb4b1c4)
	fmC6 = math.Float64frombits(0xbda8fae9be8838d4)

	fmLn2Hi = math.Float64frombits(0x3fe62e42fee00000) // 32 bits, 21 trailing zeros
	fmLn2Lo = math.Float64frombits(0x3dea39ef35793c76)

	fmExpP1 = math.Float64frombits(0x3fc555555555553e)
	fmExpP2 = math.Float64frombits(0xbf66c16c16bebd93)
	fmExpP3 = math.Float64frombits(0x3f11566aaf25de2c)
	fmExpP4 = math.Float64frombits(0xbebbbd41c5d26bf1)
	fmExpP5 = math.Float64frombits(0x3e66376972bea4d0)

	fmLg1 = math.Float64frombits(0x3fe5555555555593)
	fmLg2 = math.Float64frombits(0x3fd999999997fa04)
	fmLg3 = math.Float64frombits(0x3fd2492494229359)
	fmLg4 = math.Float64frombits(0x3fcc71c51d8e78af)
	fmLg5 = math.Float64frombits(0x3fc7466496cb03de)
	fmLg6 = math.Float64frombits(0x3fc39a09d078c69f)
	fmLg7 = math.Float64frombits(0x3fc2f112df3e5244)

	fmIvLn2Hi = math.Float64frombits(0x3ff7154760000000) // top 26 bits of 1/ln(2)
	fmIvLn2Lo = math.Float64frombits(0x3e54ae0bf85ddf44) // 1/ln(2) - fmIvLn2Hi
)

// emitFastPow lowers ir.OpPow in FastMath mode: common constant exponents are
// inlined directly as 1-3 native instructions; general exponents call $fast_pow.
func (e *funcEmitter) emitFastPow(base, exp *ir.Value) {
	if exp.Op == ir.OpConstNum {
		switch exp.Num {
		case 0.5:
			// Math.pow(±0, 0.5) = +0, Math.pow(-Inf, 0.5) = +Inf, else sqrt(x).
			x := e.operand(base, e.scratchF0)
			e.c.localGet(x)
			e.c.f64Const(0)
			e.c.op(opF64Eq)
			e.c.structured(opIf, tF64)
			e.c.f64Const(0)
			e.c.op(opElse)
			e.c.localGet(x)
			e.c.f64Const(math.Inf(-1))
			e.c.op(opF64Eq)
			e.c.structured(opIf, tF64)
			e.c.f64Const(math.Inf(1))
			e.c.op(opElse)
			e.c.localGet(x)
			e.c.op(opF64Sqrt)
			e.c.end()
			e.c.end()

			return

		case 1.5:
			// Math.pow(-Inf, 1.5) = +Inf; for all other inputs x*sqrt(x) matches
			// ECMAScript (including -0 * sqrt(-0) = +0, negative finite -> NaN,
			// +Inf -> +Inf, NaN -> NaN) to <= 1 ULP.
			x := e.operand(base, e.scratchF0)
			e.c.localGet(x)
			e.c.f64Const(math.Inf(-1))
			e.c.op(opF64Eq)
			e.c.structured(opIf, tF64)
			e.c.f64Const(math.Inf(1))
			e.c.op(opElse)
			e.c.localGet(x)
			e.c.localGet(x)
			e.c.op(opF64Sqrt, opF64Mul)
			e.c.end()

			return

		case -0.5:
			// Math.pow(±0, -0.5) = +Inf, Math.pow(-Inf, -0.5) = +0, else 1/sqrt(x).
			x := e.operand(base, e.scratchF0)
			e.c.localGet(x)
			e.c.f64Const(0)
			e.c.op(opF64Eq)
			e.c.structured(opIf, tF64)
			e.c.f64Const(math.Inf(1))
			e.c.op(opElse)
			e.c.localGet(x)
			e.c.f64Const(math.Inf(-1))
			e.c.op(opF64Eq)
			e.c.structured(opIf, tF64)
			e.c.f64Const(0)
			e.c.op(opElse)
			e.c.f64Const(1)
			e.c.localGet(x)
			e.c.op(opF64Sqrt, opF64Div)
			e.c.end()
			e.c.end()

			return

		case -1.0:
			e.c.f64Const(1)
			e.get(base)
			e.c.op(opF64Div)

			return

		case 2.0:
			x := e.operand(base, e.scratchF0)
			e.c.localGet(x)
			e.c.localGet(x)
			e.c.op(opF64Mul)

			return

		case 3.0:
			x := e.operand(base, e.scratchF0)
			e.c.localGet(x)
			e.c.localGet(x)
			e.c.op(opF64Mul)
			e.c.localGet(x)
			e.c.op(opF64Mul)

			return

		case 4.0:
			x := e.operand(base, e.scratchF0)
			e.c.localGet(x)
			e.c.localGet(x)
			e.c.op(opF64Mul)
			e.c.localTee(e.scratchF1)
			e.c.localGet(e.scratchF1)
			e.c.op(opF64Mul)

			return
		}
	}

	e.get(base)
	e.get(exp)
	e.c.call(opCall, e.m.useFastMath(fastMathPow))
}

// emitPoly6Estrin emits ((c1 + z*c2) + z2*(c3 + z*c4)) + (z2*z2)*(c5 + z*c6).
func emitPoly6Estrin(c *code, z, z2 uint32, k1, k2, k3, k4, k5, k6 float64) {
	// c1 + z*c2
	c.f64Const(k1)
	c.localGet(z)
	c.f64Const(k2)
	c.op(opF64Mul, opF64Add)

	// + z2*(c3 + z*c4)
	c.localGet(z2)
	c.f64Const(k3)
	c.localGet(z)
	c.f64Const(k4)
	c.op(opF64Mul, opF64Add, opF64Mul, opF64Add)

	// + (z2*z2)*(c5 + z*c6)
	c.localGet(z2)
	c.localGet(z2)
	c.op(opF64Mul)
	c.f64Const(k5)
	c.localGet(z)
	c.f64Const(k6)
	c.op(opF64Mul, opF64Add, opF64Mul, opF64Add)
}

// fastSinCosFunc builds $fast_sin or $fast_cos: (f64) -> f64.
// Uses 3-part Cody-Waite range reduction + degree-13/14 Estrin minimax
// polynomials for |x| < 2^20 (<= 2 ULP), falling back to libm for huge angles,
// NaN, and ±Inf.
func fastSinCosFunc(m *moduleEmitter, isCos bool) moduleFunc {
	const (
		locX   uint32 = 0 // param f64
		locKF  uint32 = 1 // f64
		locR   uint32 = 2 // f64
		locZ   uint32 = 3 // f64
		locZ2  uint32 = 4 // f64
		locRes uint32 = 5 // f64
		locQ   uint32 = 6 // i32
	)

	c := &code{}

	host := mathHostByFunc[ir.MathSin]
	if isCos {
		host = mathHostByFunc[ir.MathCos]
	}

	// Cold fallback when !(|x| < 2^20) (catches NaN, ±Inf, and huge angles).
	c.localGet(locX)
	c.op(opF64Abs)
	c.f64Const(fmTrigFastLimit)
	c.op(opF64Lt, opI32Eqz)
	c.structured(opIf, tVoid)
	c.localGet(locX)
	c.call(opCall, m.useHost(host))
	c.op(opReturn)
	c.end()

	if !isCos {
		// Preserve sin(±0) = ±0 without IEEE (-0) - (-0) = +0 sign loss.
		c.localGet(locX)
		c.f64Const(0)
		c.op(opF64Eq)
		c.structured(opIf, tVoid)
		c.localGet(locX)
		c.op(opReturn)
		c.end()
	}

	// kf = nearest(x * (2/pi))
	c.localGet(locX)
	c.f64Const(fmInvPio2)
	c.op(opF64Mul, opF64Nearest)
	c.localTee(locKF)

	// q = int32(kf) (+ 1 for cos)
	c.fc(fcI32TruncSatF64S)

	if isCos {
		c.i32Const(1)
		c.op(opI32Add)
	}

	c.localSet(locQ)

	// r = ((x - kf*pio2_1) - kf*pio2_2) - kf*pio2_3
	c.localGet(locX)
	c.localGet(locKF)
	c.f64Const(fmPio2_1)
	c.op(opF64Mul, opF64Sub)
	c.localGet(locKF)
	c.f64Const(fmPio2_2)
	c.op(opF64Mul, opF64Sub)
	c.localGet(locKF)
	c.f64Const(fmPio2_3)
	c.op(opF64Mul, opF64Sub)
	c.localTee(locR)

	// z = r*r, z2 = z*z
	c.localGet(locR)
	c.op(opF64Mul)
	c.localTee(locZ)
	c.localGet(locZ)
	c.op(opF64Mul)
	c.localSet(locZ2)

	// Quadrant parity: (q & 1) == 0 -> sin(r), else cos(r).
	c.localGet(locQ)
	c.i32Const(1)
	c.op(opI32And, opI32Eqz)
	c.structured(opIf, tF64)

	// sin(r) = copysign(r + (r*z)*P_sin(z), r) (preserves sin(-0.0) = -0.0)
	c.localGet(locR)
	c.localGet(locR)
	c.localGet(locZ)
	c.op(opF64Mul)
	emitPoly6Estrin(c, locZ, locZ2, fmS1, fmS2, fmS3, fmS4, fmS5, fmS6)
	c.op(opF64Mul, opF64Add)
	c.localGet(locR)
	c.op(opF64Copysign)

	c.op(opElse)

	// cos(r) = (1.0 - 0.5*z) + z2*P_cos(z)
	c.f64Const(1.0)
	c.f64Const(0.5)
	c.localGet(locZ)
	c.op(opF64Mul, opF64Sub)
	c.localGet(locZ2)
	emitPoly6Estrin(c, locZ, locZ2, fmC1, fmC2, fmC3, fmC4, fmC5, fmC6)
	c.op(opF64Mul, opF64Add)

	c.end()
	c.localSet(locRes)

	// Negate if (q & 2) != 0.
	c.localGet(locRes)
	c.op(opF64Neg)
	c.localGet(locRes)
	c.localGet(locQ)
	c.i32Const(2)
	c.op(opI32And, opSelect)

	return moduleFunc{
		sig:    sigF1,
		locals: []byte{tF64, tF64, tF64, tF64, tF64, tI32},
		body:   c,
	}
}

// fastTanFunc builds $fast_tan: (f64) -> f64.
func fastTanFunc(m *moduleEmitter) moduleFunc {
	const (
		locX  uint32 = 0 // param f64
		locKF uint32 = 1 // f64
		locT  uint32 = 2 // f64
		locW  uint32 = 3 // f64
		locR1 uint32 = 4 // f64
		locR  uint32 = 5 // f64
		locC  uint32 = 6 // f64
		locZ  uint32 = 7 // f64
		locZ2 uint32 = 8 // f64
		locSV uint32 = 9 // f64
		locCV uint32 = 10
		locQ  uint32 = 11 // i32
	)

	c := &code{}

	// Cold fallback when !(|x| < 2^20).
	c.localGet(locX)
	c.op(opF64Abs)
	c.f64Const(fmTrigFastLimit)
	c.op(opF64Lt, opI32Eqz)
	c.structured(opIf, tVoid)
	c.localGet(locX)
	c.call(opCall, m.useHost(mathHostByFunc[ir.MathTan]))
	c.op(opReturn)
	c.end()

	// Preserve tan(±0) = ±0 without IEEE (-0) - (-0) = +0 sign loss.
	c.localGet(locX)
	c.f64Const(0)
	c.op(opF64Eq)
	c.structured(opIf, tVoid)
	c.localGet(locX)
	c.op(opReturn)
	c.end()

	// kf = nearest(x * (2/pi)), q = int32(kf)
	c.localGet(locX)
	c.f64Const(fmInvPio2)
	c.op(opF64Mul, opF64Nearest)
	c.localTee(locKF)
	c.fc(fcI32TruncSatF64S)
	c.localSet(locQ)

	// t = x - kf*pio2_1; w = kf*pio2_2; r1 = t - w; r = r1 - kf*pio2_3
	c.localGet(locX)
	c.localGet(locKF)
	c.f64Const(fmPio2_1)
	c.op(opF64Mul, opF64Sub)
	c.localTee(locT)

	c.localGet(locKF)
	c.f64Const(fmPio2_2)
	c.op(opF64Mul)
	c.localTee(locW)

	c.op(opF64Sub)
	c.localTee(locR1)

	c.localGet(locKF)
	c.f64Const(fmPio2_3)
	c.op(opF64Mul, opF64Sub)
	c.localSet(locR)

	// c = ((t - r1) - w) + ((r1 - r) - kf*pio2_3)
	c.localGet(locT)
	c.localGet(locR1)
	c.op(opF64Sub)
	c.localGet(locW)
	c.op(opF64Sub)
	c.localGet(locR1)
	c.localGet(locR)
	c.op(opF64Sub)
	c.localGet(locKF)
	c.f64Const(fmPio2_3)
	c.op(opF64Mul, opF64Sub, opF64Add)
	c.localSet(locC)

	// z = r*r, z2 = z*z
	c.localGet(locR)
	c.localGet(locR)
	c.op(opF64Mul)
	c.localTee(locZ)
	c.localGet(locZ)
	c.op(opF64Mul)
	c.localSet(locZ2)

	// sv = copysign(r + ((r*z)*P_sin(z) + c*(1.0 - 0.5*z)), r)
	c.localGet(locR)
	c.localGet(locR)
	c.localGet(locZ)
	c.op(opF64Mul)
	emitPoly6Estrin(c, locZ, locZ2, fmS1, fmS2, fmS3, fmS4, fmS5, fmS6)
	c.op(opF64Mul)
	c.localGet(locC)
	c.f64Const(1.0)
	c.f64Const(0.5)
	c.localGet(locZ)
	c.op(opF64Mul, opF64Sub, opF64Mul, opF64Add, opF64Add)
	c.localGet(locR)
	c.op(opF64Copysign)
	c.localSet(locSV)

	// cv = (1.0 - 0.5*z) + (z2*P_cos(z) - r*c)
	c.f64Const(1.0)
	c.f64Const(0.5)
	c.localGet(locZ)
	c.op(opF64Mul, opF64Sub)
	c.localGet(locZ2)
	emitPoly6Estrin(c, locZ, locZ2, fmC1, fmC2, fmC3, fmC4, fmC5, fmC6)
	c.op(opF64Mul)
	c.localGet(locR)
	c.localGet(locC)
	c.op(opF64Mul, opF64Sub, opF64Add)
	c.localSet(locCV)

	// (q & 1) == 0 ? sv/cv : (-cv)/sv
	c.localGet(locQ)
	c.i32Const(1)
	c.op(opI32And, opI32Eqz)
	c.structured(opIf, tF64)
	c.localGet(locSV)
	c.localGet(locCV)
	c.op(opF64Div, opElse)
	c.localGet(locCV)
	c.op(opF64Neg)
	c.localGet(locSV)
	c.op(opF64Div)
	c.end()

	return moduleFunc{
		sig:    sigF1,
		locals: []byte{tF64, tF64, tF64, tF64, tF64, tF64, tF64, tF64, tF64, tF64, tI32},
		body:   c,
	}
}

// emitExpKernel emits exp(r) * 2^k, leaving the f64 result on the stack.
// Expects r in locR (|r| <= ln(2)/2) and k in locK ([-1075, 1024]), using
// locT, locT2, locY as f64 scratch.
func emitExpKernel(c *code, locR, locT, locT2, locY, locK uint32) {
	// t = r*r, t2 = t*t
	c.localGet(locR)
	c.localGet(locR)
	c.op(opF64Mul)
	c.localTee(locT)
	c.localGet(locT)
	c.op(opF64Mul)
	c.localSet(locT2)

	// c = r - t*((P1 + t*P2) + t2*((P3 + t*P4) + t2*P5))  (stored in locT)
	c.localGet(locR)
	c.localGet(locT)
	c.f64Const(fmExpP1)
	c.localGet(locT)
	c.f64Const(fmExpP2)
	c.op(opF64Mul, opF64Add)
	c.localGet(locT2)
	c.f64Const(fmExpP3)
	c.localGet(locT)
	c.f64Const(fmExpP4)
	c.op(opF64Mul, opF64Add)
	c.localGet(locT2)
	c.f64Const(fmExpP5)
	c.op(opF64Mul, opF64Add, opF64Mul, opF64Add, opF64Mul, opF64Sub)
	c.localSet(locT)

	// y = 1.0 - ((r*c)/(c - 2.0) - r)
	c.f64Const(1.0)
	c.localGet(locR)
	c.localGet(locT)
	c.op(opF64Mul)
	c.localGet(locT)
	c.f64Const(2.0)
	c.op(opF64Sub, opF64Div)
	c.localGet(locR)
	c.op(opF64Sub, opF64Sub)
	c.localSet(locY)

	// Scale by 2^k: fast path when k in [-1022, 1023] (k+1022 <=u 2045).
	c.localGet(locK)
	c.i32Const(1022)
	c.op(opI32Add)
	c.i32Const(2045)
	c.op(opI32LeU)
	c.structured(opIf, tF64)
	c.localGet(locY)
	c.localGet(locK)
	c.i32Const(1023)
	c.op(opI32Add, opI64ExtendI32U)
	c.i64Const(52)
	c.op(opI64Shl, opF64ReinterpretI64, opF64Mul)
	c.op(opElse)
	c.localGet(locK)
	c.i32Const(1023)
	c.op(opI32GtS)
	c.structured(opIf, tF64)
	// Overflow-border: k == 1024 -> (y * 2^(k-512)) * 2^512
	c.localGet(locY)
	c.localGet(locK)
	c.i32Const(1023 - 512)
	c.op(opI32Add, opI64ExtendI32U)
	c.i64Const(52)
	c.op(opI64Shl, opF64ReinterpretI64, opF64Mul)
	c.f64Const(0x1p512)
	c.op(opF64Mul)
	c.op(opElse)
	// Subnormal: k < -1022 -> (y * 2^(k+512)) * 2^-512
	c.localGet(locY)
	c.localGet(locK)
	c.i32Const(1023 + 512)
	c.op(opI32Add, opI64ExtendI32U)
	c.i64Const(52)
	c.op(opI64Shl, opF64ReinterpretI64, opF64Mul)
	c.f64Const(0x1p-512)
	c.op(opF64Mul)
	c.end()
	c.end()
}

// fastExpFunc builds $fast_exp: (f64) -> f64 (100% pure Wasm, <= 1 ULP).
func fastExpFunc() moduleFunc {
	const (
		locX  uint32 = 0 // param f64
		locKF uint32 = 1 // f64
		locR  uint32 = 2 // f64
		locT  uint32 = 3 // f64
		locT2 uint32 = 4 // f64
		locY  uint32 = 5 // f64
		locK  uint32 = 6 // i32
	)

	c := &code{}

	// !(x < 709.782712893384): NaN -> x, +Inf or overflow -> +Inf.
	c.localGet(locX)
	c.f64Const(fmExpOverflow)
	c.op(opF64Lt, opI32Eqz)
	c.structured(opIf, tVoid)
	c.localGet(locX)
	c.localGet(locX)
	c.op(opF64Ne)
	c.structured(opIf, tVoid)
	c.localGet(locX)
	c.op(opReturn)
	c.end()
	c.f64Const(math.Inf(1))
	c.op(opReturn)
	c.end()

	// x <= -745.1332191019412: underflow or -Inf -> +0.0.
	c.localGet(locX)
	c.f64Const(fmExpUnderflow)
	c.op(opF64Le)
	c.structured(opIf, tVoid)
	c.f64Const(0)
	c.op(opReturn)
	c.end()

	// kf = nearest(x * invLn2); k = int32(kf)
	c.localGet(locX)
	c.f64Const(fmInvLn2)
	c.op(opF64Mul, opF64Nearest)
	c.localTee(locKF)
	c.fc(fcI32TruncSatF64S)
	c.localSet(locK)

	// r = (x - kf*ln2Hi) - kf*ln2Lo
	c.localGet(locX)
	c.localGet(locKF)
	c.f64Const(fmLn2Hi)
	c.op(opF64Mul, opF64Sub)
	c.localGet(locKF)
	c.f64Const(fmLn2Lo)
	c.op(opF64Mul, opF64Sub)
	c.localSet(locR)

	emitExpKernel(c, locR, locT, locT2, locY, locK)

	return moduleFunc{
		sig:    sigF1,
		locals: []byte{tF64, tF64, tF64, tF64, tF64, tI32},
		body:   c,
	}
}

// emitLogDecompose decomposes positive finite x (in locX) into:
//
//	k (i32 in locK): integer base-2 exponent
//	f (f64 in locF): m - 1.0 with m in [sqrt(2)/2, sqrt(2))
//	s (f64 in locS): f / (2.0 + f)
//	R (f64 in locR): t1 + t2 minimax series in s^2
func emitLogDecompose(c *code, locX, locF, locS, locZ, locW, locR, locK, locEBias, locBits, locFrac uint32) {
	c.localGet(locX)
	c.op(opI64ReinterpretF64)
	c.localSet(locBits)
	c.i32Const(1023)
	c.localSet(locEBias)

	// Subnormal check: bits < 0x0010000000000000
	c.localGet(locBits)
	c.i64Const(0x0010000000000000)
	c.op(opI64LtU)
	c.structured(opIf, tVoid)
	c.localGet(locX)
	c.f64Const(0x1p54)
	c.op(opF64Mul, opI64ReinterpretF64)
	c.localSet(locBits)
	c.i32Const(1023 + 54)
	c.localSet(locEBias)
	c.end()

	// k = int32(bits >> 52) - ebias
	c.localGet(locBits)
	c.i64Const(52)
	c.op(opI64ShrU, opI32WrapI64)
	c.localGet(locEBias)
	c.op(opI32Sub)
	c.localSet(locK)

	// frac = bits & 0x000fffffffffffff
	c.localGet(locBits)
	c.i64Const(0x000fffffffffffff)
	c.op(opI64And)
	c.localTee(locFrac)

	// Center m in [sqrt(2)/2, sqrt(2))
	c.i64Const(0x0006a09e667f3bcd)
	c.op(opI64GeU)
	c.structured(opIf, tF64)
	c.localGet(locK)
	c.i32Const(1)
	c.op(opI32Add)
	c.localSet(locK)
	c.localGet(locFrac)
	c.i64Const(0x3fe0000000000000)
	c.op(opI64Or, opF64ReinterpretI64)
	c.op(opElse)
	c.localGet(locFrac)
	c.i64Const(0x3ff0000000000000)
	c.op(opI64Or, opF64ReinterpretI64)
	c.end()

	// f = m - 1.0
	c.f64Const(1.0)
	c.op(opF64Sub)
	c.localTee(locF)

	// s = f / (2.0 + f)
	c.f64Const(2.0)
	c.localGet(locF)
	c.op(opF64Add, opF64Div)
	c.localTee(locS)

	// z = s*s, w = z*z
	c.localGet(locS)
	c.op(opF64Mul)
	c.localTee(locZ)
	c.localGet(locZ)
	c.op(opF64Mul)
	c.localSet(locW)

	// R = w*(Lg2 + w*(Lg4 + w*Lg6)) + z*(Lg1 + w*(Lg3 + w*(Lg5 + w*Lg7)))
	c.localGet(locW)
	c.f64Const(fmLg2)
	c.localGet(locW)
	c.f64Const(fmLg4)
	c.localGet(locW)
	c.f64Const(fmLg6)
	c.op(opF64Mul, opF64Add, opF64Mul, opF64Add, opF64Mul)

	c.localGet(locZ)
	c.f64Const(fmLg1)
	c.localGet(locW)
	c.f64Const(fmLg3)
	c.localGet(locW)
	c.f64Const(fmLg5)
	c.localGet(locW)
	c.f64Const(fmLg7)
	c.op(opF64Mul, opF64Add, opF64Mul, opF64Add, opF64Mul, opF64Add, opF64Mul, opF64Add)
	c.localSet(locR)
}

// fastLogFunc builds $fast_log: (f64) -> f64 (100% pure Wasm, <= 1 ULP).
func fastLogFunc() moduleFunc {
	const (
		locX     uint32 = 0 // param f64
		locF     uint32 = 1 // f64
		locS     uint32 = 2 // f64
		locZ     uint32 = 3 // f64
		locW     uint32 = 4 // f64
		locR     uint32 = 5 // f64
		locHfsq  uint32 = 6 // f64
		locKF    uint32 = 7 // f64
		locK     uint32 = 8 // i32
		locEBias uint32 = 9 // i32
		locBits  uint32 = 10
		locFrac  uint32 = 11
	)

	c := &code{}

	// !(x > 0.0): x == 0 -> -Inf, else (negative or NaN) -> NaN.
	c.localGet(locX)
	c.f64Const(0)
	c.op(opF64Gt, opI32Eqz)
	c.structured(opIf, tVoid)
	c.localGet(locX)
	c.f64Const(0)
	c.op(opF64Eq)
	c.structured(opIf, tVoid)
	c.f64Const(math.Inf(-1))
	c.op(opReturn)
	c.end()
	c.f64Const(math.NaN())
	c.op(opReturn)
	c.end()

	// x == +Inf -> +Inf.
	c.localGet(locX)
	c.f64Const(math.Inf(1))
	c.op(opF64Eq)
	c.structured(opIf, tVoid)
	c.localGet(locX)
	c.op(opReturn)
	c.end()

	emitLogDecompose(c, locX, locF, locS, locZ, locW, locR, locK, locEBias, locBits, locFrac)

	// hfsq = 0.5 * f * f; kf = f64(k)
	c.f64Const(0.5)
	c.localGet(locF)
	c.op(opF64Mul)
	c.localGet(locF)
	c.op(opF64Mul)
	c.localSet(locHfsq)

	c.localGet(locK)
	c.op(opF64ConvertI32S)
	c.localSet(locKF)

	// kf*ln2Hi + ((f - hfsq + s*(hfsq + R)) + kf*ln2Lo)
	c.localGet(locKF)
	c.f64Const(fmLn2Hi)
	c.op(opF64Mul)

	c.localGet(locF)
	c.localGet(locHfsq)
	c.op(opF64Sub)
	c.localGet(locS)
	c.localGet(locHfsq)
	c.localGet(locR)
	c.op(opF64Add, opF64Mul, opF64Add)

	c.localGet(locKF)
	c.f64Const(fmLn2Lo)
	c.op(opF64Mul, opF64Add, opF64Add)

	return moduleFunc{
		sig:    sigF1,
		locals: []byte{tF64, tF64, tF64, tF64, tF64, tF64, tF64, tI32, tI32, tI64, tI64},
		body:   c,
	}
}

// emitMask26 pushes x with its low 27 significand bits cleared (leaving <= 26 bits).
func emitMask26(c *code, loc uint32) {
	c.localGet(loc)
	c.op(opI64ReinterpretF64)
	c.i64Const(^int64(0x7ffffff))
	c.op(opI64And, opF64ReinterpretI64)
}

// emitPowLog2HiLo computes double-double log2(x) = locLHi + locLLo from the
// decomposed log terms (locF, locS, locR, locK), using locZ, locW, locFHi,
// locHfsqHi, locHfsqLo, locUHi, locULo, locLMHi as scratch.
func emitPowLog2HiLo(
	c *code,
	locF, locS, locZ, locW, locR, locFHi, locHfsqHi, locHfsqLo, locUHi, locULo, locLMHi, locLHi, locLLo, locK uint32,
) {
	// Exact Dekker square of f: fHi = mask26(f); hfsqHi = 0.5*fHi*fHi; hfsqLo = 0.5*(f - fHi)*(f + fHi)
	emitMask26(c, locF)
	c.localSet(locFHi)

	c.f64Const(0.5)
	c.localGet(locFHi)
	c.op(opF64Mul)
	c.localGet(locFHi)
	c.op(opF64Mul)
	c.localSet(locHfsqHi)

	c.f64Const(0.5)
	c.localGet(locF)
	c.localGet(locFHi)
	c.op(opF64Sub, opF64Mul)
	c.localGet(locF)
	c.localGet(locFHi)
	c.op(opF64Add, opF64Mul)
	c.localSet(locHfsqLo)

	// u = f - (hfsqHi + hfsqLo); uHi = mask26(u)
	c.localGet(locF)
	c.localGet(locHfsqHi)
	c.localGet(locHfsqLo)
	c.op(opF64Add)
	c.localTee(locZ) // reuse locZ for hfsq
	c.op(opF64Sub)
	c.localSet(locW) // reuse locW for u
	emitMask26(c, locW)
	c.localSet(locUHi)

	// uLo = (((f - uHi) - hfsqHi) - hfsqLo) + s*(hfsq + R)
	c.localGet(locF)
	c.localGet(locUHi)
	c.op(opF64Sub)
	c.localGet(locHfsqHi)
	c.op(opF64Sub)
	c.localGet(locHfsqLo)
	c.op(opF64Sub)
	c.localGet(locS)
	c.localGet(locZ) // hfsq
	c.localGet(locR)
	c.op(opF64Add, opF64Mul, opF64Add)
	c.localSet(locULo)

	// lmHi = uHi * ivLn2Hi; lmLo = uLo*ivLn2Hi + (uHi + uLo)*ivLn2Lo (in locW)
	c.localGet(locUHi)
	c.f64Const(fmIvLn2Hi)
	c.op(opF64Mul)
	c.localSet(locLMHi)

	c.localGet(locULo)
	c.f64Const(fmIvLn2Hi)
	c.op(opF64Mul)
	c.localGet(locUHi)
	c.localGet(locULo)
	c.op(opF64Add)
	c.f64Const(fmIvLn2Lo)
	c.op(opF64Mul, opF64Add)
	c.localSet(locW) // lmLo

	// kf = f64(k) (in locZ); lSum = kf + lmHi (in locS); lHi = mask26(lSum)
	c.localGet(locK)
	c.op(opF64ConvertI32S)
	c.localTee(locZ) // kf
	c.localGet(locLMHi)
	c.op(opF64Add)
	c.localSet(locS)
	emitMask26(c, locS)
	c.localSet(locLHi)

	// lLo = ((kf - lHi) + lmHi) + lmLo
	c.localGet(locZ) // kf
	c.localGet(locLHi)
	c.op(opF64Sub)
	c.localGet(locLMHi)
	c.op(opF64Add)
	c.localGet(locW) // lmLo
	c.op(opF64Add)
	c.localSet(locLLo)
}

// fastPowFunc builds $fast_pow: (f64, f64) -> f64.
// Uses double-double log2(x) * y + expKernel for positive finite x and finite y
// (<= 2 ULP), falling back to libm.pow for non-positive, infinite, or NaN inputs.
func fastPowFunc(m *moduleEmitter) moduleFunc {
	const (
		locX      uint32 = 0 // param f64
		locY      uint32 = 1 // param f64
		locF      uint32 = 2
		locS      uint32 = 3
		locZ      uint32 = 4
		locW      uint32 = 5
		locR      uint32 = 6
		locFHi    uint32 = 7
		locHfsqHi uint32 = 8
		locHfsqLo uint32 = 9
		locUHi    uint32 = 10
		locULo    uint32 = 11
		locLMHi   uint32 = 12
		locLHi    uint32 = 13
		locLLo    uint32 = 14
		locYHi    uint32 = 15
		locPHi    uint32 = 16
		locPLo    uint32 = 17
		locP      uint32 = 18
		locNF     uint32 = 19
		locK      uint32 = 20 // i32
		locEBias  uint32 = 21 // i32
		locBits   uint32 = 22 // i64
		locFrac   uint32 = 23 // i64
	)

	c := &code{}

	// Cold fallback when !(x > 0 && x < +Inf && |y| < +Inf).
	c.localGet(locX)
	c.f64Const(0)
	c.op(opF64Gt)
	c.localGet(locX)
	c.f64Const(math.Inf(1))
	c.op(opF64Lt, opI32And)
	c.localGet(locY)
	c.op(opF64Abs)
	c.f64Const(math.Inf(1))
	c.op(opF64Lt, opI32And, opI32Eqz)
	c.structured(opIf, tVoid)
	c.localGet(locX)
	c.localGet(locY)
	c.call(opCall, m.useHost(hostPow))
	c.op(opReturn)
	c.end()

	emitLogDecompose(c, locX, locF, locS, locZ, locW, locR, locK, locEBias, locBits, locFrac)
	emitPowLog2HiLo(
		c, locF, locS, locZ, locW, locR, locFHi,
		locHfsqHi, locHfsqLo, locUHi, locULo, locLMHi, locLHi, locLLo, locK,
	)

	// yHi = mask26(y); pHi = yHi * lHi; pLo = (y - yHi)*lHi + y*lLo
	emitMask26(c, locY)
	c.localTee(locYHi)
	c.localGet(locLHi)
	c.op(opF64Mul)
	c.localSet(locPHi)

	c.localGet(locY)
	c.localGet(locYHi)
	c.op(opF64Sub)
	c.localGet(locLHi)
	c.op(opF64Mul)
	c.localGet(locY)
	c.localGet(locLLo)
	c.op(opF64Mul, opF64Add)
	c.localSet(locPLo)

	// p = pHi + pLo
	c.localGet(locPHi)
	c.localGet(locPLo)
	c.op(opF64Add)
	c.localTee(locP)

	// Overflow/underflow check: p >= 1024 -> +Inf, p <= -1075 -> +0.0.
	c.f64Const(1024.0)
	c.op(opF64Ge)
	c.structured(opIf, tVoid)
	c.f64Const(math.Inf(1))
	c.op(opReturn)
	c.end()

	c.localGet(locP)
	c.f64Const(-1075.0)
	c.op(opF64Le)
	c.structured(opIf, tVoid)
	c.f64Const(0)
	c.op(opReturn)
	c.end()

	// nf = nearest(p); k = int32(nf); d = (pHi - nf) + pLo; r = d*ln2Hi + d*ln2Lo
	c.localGet(locP)
	c.op(opF64Nearest)
	c.localTee(locNF)
	c.fc(fcI32TruncSatF64S)
	c.localSet(locK)

	c.localGet(locPHi)
	c.localGet(locNF)
	c.op(opF64Sub)
	c.localGet(locPLo)
	c.op(opF64Add)
	c.localTee(locZ) // d
	c.f64Const(fmLn2Hi)
	c.op(opF64Mul)
	c.localGet(locZ)
	c.f64Const(fmLn2Lo)
	c.op(opF64Mul, opF64Add)
	c.localSet(locR)

	emitExpKernel(c, locR, locZ, locW, locS, locK)

	return moduleFunc{
		sig: sigF2,
		locals: []byte{
			tF64, tF64, tF64, tF64, tF64, tF64, tF64, tF64, tF64,
			tF64, tF64, tF64, tF64, tF64, tF64, tF64, tF64, tF64,
			tI32, tI32, tI64, tI64,
		},
		body: c,
	}
}
