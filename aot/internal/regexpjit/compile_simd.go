package regexpjit

import "math/bits"

// emitSIMDAdvanceToChar advances ptrLocal in 16-byte SIMD128 chunks (16 bytes
// for 8-bit strings, 8 code units for 16-bit strings) until a lane matches
// target (stopping at the exact matching address) or fewer than 16 bytes
// remain before limitLocal (inclusive).
//
// Precondition: limitLocal + step <= cbufEnd, so ptrLocal + 16 <= cbufEnd
// whenever ptrLocal <= limitLocal and limitLocal - ptrLocal >= 16 - step.
func emitSIMDAdvanceToChar(
	w *wasmBuf,
	ptrLocal, limitLocal, maskLocal uint32,
	target uint32,
	icaseASCII, isWide bool,
	pollTimeout func(),
) {
	minRem := int32(15)
	if isWide {
		minRem = 14
	}

	simdDone := w.block(blockVoid)
	simdLoop := w.loop(blockVoid)

	w.localGet(ptrLocal)
	w.localGet(limitLocal)
	w.op(wI32GtU)
	w.brIf(simdDone)

	w.localGet(limitLocal)
	w.localGet(ptrLocal)
	w.op(wI32Sub)
	w.i32Const(minRem)
	w.op(wI32LtU)
	w.brIf(simdDone)

	emitSIMDLoadMatchChar(w, ptrLocal, 0, target, icaseASCII, isWide)

	if isWide {
		w.simdOp(simdI16x8Bitmask)
	} else {
		w.simdOp(simdI8x16Bitmask)
	}

	w.localTee(maskLocal)
	w.ifStart(blockVoid)
	w.localGet(ptrLocal)
	w.localGet(maskLocal)
	w.op(wI32Ctz)

	if isWide {
		w.i32Const(1)
		w.op(wI32Shl)
	}

	w.op(wI32Add)
	w.localSet(ptrLocal)
	w.br(simdDone)
	w.end()

	w.localGet(ptrLocal)
	w.i32Const(16)
	w.op(wI32Add)
	w.localSet(ptrLocal)
	pollTimeout()
	w.br(simdLoop)

	w.end() // simdLoop
	w.end() // simdDone
}

// emitSIMDLoadMatchChar loads a 16-byte vector at ptrLocal + byteOff and pushes
// a lane comparison mask (0xff/0xffff per matching lane) against target.
func emitSIMDLoadMatchChar(
	w *wasmBuf,
	ptrLocal, byteOff, target uint32,
	icaseASCII, isWide bool,
) {
	w.localGet(ptrLocal)
	w.v128Load(byteOff)

	cmpTarget := target

	if icaseASCII {
		if isWide {
			w.v128ConstU16(0x20)
		} else {
			w.v128ConstByte(0x20)
		}

		w.simdOp(simdV128Or)

		cmpTarget = target | 0x20
	}

	if isWide {
		w.v128ConstU16(uint16(cmpTarget))
		w.simdOp(simdI16x8Eq)
	} else {
		w.v128ConstByte(byte(cmpTarget))
		w.simdOp(simdI8x16Eq)
	}
}

// emitSIMDAdvanceToLiteral advances ptrLocal in 16-byte SIMD128 chunks to the
// next candidate start of chars. For multi-character literals, it uses a
// dual-offset SIMD128 filter matching the two rarest distinct character
// positions simultaneously, cutting false-positive stops dramatically.
//
// Precondition: limitLocal == cbufEnd - len(chars)*step.
func emitSIMDAdvanceToLiteral(
	w *wasmBuf,
	ptrLocal, limitLocal, maskLocal uint32,
	chars []LiteralChar,
	isWide bool,
	pollTimeout func(),
) {
	if len(chars) == 1 {
		first := chars[0]
		emitSIMDAdvanceToChar(w, ptrLocal, limitLocal, maskLocal, first.Char, isASCIIICaseLetter(first), isWide, pollTimeout)

		return
	}

	idxA, idxB := pickLiteralPair(chars)
	step := uint32(1)
	minRem := int32(15)

	if isWide {
		step = 2
		minRem = 14
	}

	chA, chB := chars[idxA], chars[idxB]
	offA, offB := uint32(idxA)*step, uint32(idxB)*step
	icaseA, icaseB := isASCIIICaseLetter(chA), isASCIIICaseLetter(chB)

	simdDone := w.block(blockVoid)
	simdLoop := w.loop(blockVoid)

	w.localGet(ptrLocal)
	w.localGet(limitLocal)
	w.op(wI32GtU)
	w.brIf(simdDone)

	w.localGet(limitLocal)
	w.localGet(ptrLocal)
	w.op(wI32Sub)
	w.i32Const(minRem)
	w.op(wI32LtU)
	w.brIf(simdDone)

	emitSIMDLoadMatchChar(w, ptrLocal, offA, chA.Char, icaseA, isWide)
	emitSIMDLoadMatchChar(w, ptrLocal, offB, chB.Char, icaseB, isWide)
	w.simdOp(simdV128And)

	if isWide {
		w.simdOp(simdI16x8Bitmask)
	} else {
		w.simdOp(simdI8x16Bitmask)
	}

	w.localTee(maskLocal)
	w.ifStart(blockVoid)
	w.localGet(ptrLocal)
	w.localGet(maskLocal)
	w.op(wI32Ctz)

	if isWide {
		w.i32Const(1)
		w.op(wI32Shl)
	}

	w.op(wI32Add)
	w.localSet(ptrLocal)
	w.br(simdDone)
	w.end()

	w.localGet(ptrLocal)
	w.i32Const(16)
	w.op(wI32Add)
	w.localSet(ptrLocal)
	pollTimeout()
	w.br(simdLoop)

	w.end() // simdLoop
	w.end() // simdDone
}

func literalRarity(lc LiteralChar) int {
	c := lc.Char
	if lc.IgnoreCase && c >= 'A' && c <= 'Z' {
		c += 32
	}

	switch {
	case c == ' ' || c == '"' || c == '/' || c == '.' || c == ',' || c == '=' ||
		c == 'a' || c == 'e' || c == 'i' || c == 'n' || c == 'o' || c == 'r' || c == 's' || c == 't':
		return 1
	case (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9'):
		return 2
	case c >= 'A' && c <= 'Z':
		return 3
	default:
		return 4
	}
}

func pickLiteralPair(chars []LiteralChar) (int, int) {
	if len(chars) <= 2 {
		return 0, len(chars) - 1
	}

	idxA := 0
	bestA := literalRarity(chars[0])

	for i := 1; i < len(chars); i++ {
		if r := literalRarity(chars[i]); r > bestA {
			bestA = r
			idxA = i
		}
	}

	idxB := -1
	bestB := -1
	bestDist := -1
	normA := chars[idxA].Char

	if isASCIIICaseLetter(chars[idxA]) {
		normA |= 0x20
	}

	for i := range chars {
		if i == idxA {
			continue
		}

		normI := chars[i].Char
		if isASCIIICaseLetter(chars[i]) {
			normI |= 0x20
		}

		score := literalRarity(chars[i])
		if normI != normA {
			score += 10
		}

		dist := i - idxA
		if dist < 0 {
			dist = -dist
		}

		if score > bestB || (score == bestB && dist > bestDist) {
			bestB = score
			bestDist = dist
			idxB = i
		}
	}

	if idxB < 0 {
		return 0, len(chars) - 1
	}

	return idxA, idxB
}

// emitSIMDAdvanceToFilter advances ptrLocal in 16-byte SIMD128 chunks to the
// first code unit accepted by f (or stops with < 16 bytes remaining before
// cbufEndLocal). Safe for all buffer lengths (zero OOB reads).
// Returns true if vecLocal was referenced.
func emitSIMDAdvanceToFilter(
	w *wasmBuf,
	ptrLocal, cbufEndLocal, maskLocal, vecLocal uint32,
	f *CharFilter,
	isWide bool,
	pollTimeout func(),
) bool {
	if isWide {
		return emitSIMDAdvanceToFilter16(w, ptrLocal, cbufEndLocal, maskLocal, vecLocal, f, pollTimeout)
	}

	simdDone := w.block(blockVoid)
	simdLoop := w.loop(blockVoid)

	w.localGet(ptrLocal)
	w.localGet(cbufEndLocal)
	w.op(wI32GeU)
	w.brIf(simdDone)

	w.localGet(cbufEndLocal)
	w.localGet(ptrLocal)
	w.op(wI32Sub)
	w.i32Const(16)
	w.op(wI32LtU)
	w.brIf(simdDone)

	w.localGet(ptrLocal)
	w.v128Load(0)
	w.localSet(vecLocal)

	emitSIMDByteSetMask8(w, vecLocal, f.ASCIILo, f.ASCIIHi, f.Latin1Lo, f.Latin1Hi)
	w.simdOp(simdI8x16Bitmask)
	w.localTee(maskLocal)
	w.ifStart(blockVoid)
	w.localGet(ptrLocal)
	w.localGet(maskLocal)
	w.op(wI32Ctz)
	w.op(wI32Add)
	w.localSet(ptrLocal)
	w.br(simdDone)
	w.end()

	w.localGet(ptrLocal)
	w.i32Const(16)
	w.op(wI32Add)
	w.localSet(ptrLocal)
	pollTimeout()
	w.br(simdLoop)

	w.end() // simdLoop
	w.end() // simdDone

	return true
}

func emitSIMDAdvanceToFilter16(
	w *wasmBuf,
	ptrLocal, cbufEndLocal, maskLocal, vecLocal uint32,
	f *CharFilter,
	pollTimeout func(),
) bool {
	if f.MatchNonLatin1 {
		return false
	}

	var small []byte

	if f.SingleByte < 0 && f.CaseFoldASCII < 0 {
		small = extractSmallByteSet(f.ASCIILo, f.ASCIIHi, f.Latin1Lo, f.Latin1Hi, 4)
		if len(small) == 0 {
			return false
		}
	}

	usedVec := false

	simdDone := w.block(blockVoid)
	simdLoop := w.loop(blockVoid)

	w.localGet(ptrLocal)
	w.localGet(cbufEndLocal)
	w.op(wI32GeU)
	w.brIf(simdDone)

	w.localGet(cbufEndLocal)
	w.localGet(ptrLocal)
	w.op(wI32Sub)
	w.i32Const(16)
	w.op(wI32LtU)
	w.brIf(simdDone)

	switch {
	case f.SingleByte >= 0:
		emitSIMDLoadMatchChar(w, ptrLocal, 0, uint32(f.SingleByte), false, true)
	case f.CaseFoldASCII >= 0:
		emitSIMDLoadMatchChar(w, ptrLocal, 0, uint32(f.CaseFoldASCII), true, true)
	default:
		usedVec = true

		w.localGet(ptrLocal)
		w.v128Load(0)
		w.localSet(vecLocal)

		for i, b := range small {
			w.localGet(vecLocal)
			w.v128ConstU16(uint16(b))
			w.simdOp(simdI16x8Eq)

			if i > 0 {
				w.simdOp(simdV128Or)
			}
		}
	}

	w.simdOp(simdI16x8Bitmask)
	w.localTee(maskLocal)
	w.ifStart(blockVoid)
	w.localGet(ptrLocal)
	w.localGet(maskLocal)
	w.op(wI32Ctz)
	w.i32Const(1)
	w.op(wI32Shl)
	w.op(wI32Add)
	w.localSet(ptrLocal)
	w.br(simdDone)
	w.end()

	w.localGet(ptrLocal)
	w.i32Const(16)
	w.op(wI32Add)
	w.localSet(ptrLocal)
	pollTimeout()
	w.br(simdLoop)

	w.end() // simdLoop
	w.end() // simdDone

	return usedVec
}

// emitSIMDFusedQuant8 advances cptrLocal in 16-byte SIMD128 chunks while bytes
// are accepted by the quantifier (i.e., until a byte in the stop set
// (stopB0..stopB3) is encountered or < 16 bytes remain before cbufEndLocal).
// When a stop byte is found, cptrLocal is positioned at it and execution
// branches directly to qDoneBlk, skipping the scalar tail loop.
// Returns true if vecLocal was referenced.
func emitSIMDFusedQuant8(
	w *wasmBuf,
	cptrLocal, cbufEndLocal, maskLocal, vecLocal uint32,
	stopB0, stopB1, stopB2, stopB3 uint64,
	qDoneBlk int,
) bool {
	// If stop set is empty (e.g. OpAny in 8-bit), jump straight to cbufEnd.
	if stopB0|stopB1|stopB2|stopB3 == 0 {
		w.localGet(cbufEndLocal)
		w.localSet(cptrLocal)
		w.br(qDoneBlk)

		return false
	}

	simdDone := w.block(blockVoid)
	simdLoop := w.loop(blockVoid)

	w.localGet(cptrLocal)
	w.localGet(cbufEndLocal)
	w.op(wI32GeU)
	w.brIf(simdDone)

	w.localGet(cbufEndLocal)
	w.localGet(cptrLocal)
	w.op(wI32Sub)
	w.i32Const(16)
	w.op(wI32LtU)
	w.brIf(simdDone)

	w.localGet(cptrLocal)
	w.v128Load(0)
	w.localSet(vecLocal)

	emitSIMDByteSetMask8(w, vecLocal, stopB0, stopB1, stopB2, stopB3)
	w.simdOp(simdI8x16Bitmask)
	w.localTee(maskLocal)
	w.ifStart(blockVoid)
	w.localGet(cptrLocal)
	w.localGet(maskLocal)
	w.op(wI32Ctz)
	w.op(wI32Add)
	w.localSet(cptrLocal)
	w.br(qDoneBlk)
	w.end()

	w.localGet(cptrLocal)
	w.i32Const(16)
	w.op(wI32Add)
	w.localSet(cptrLocal)
	w.br(simdLoop)

	w.end() // simdLoop
	w.end() // simdDone

	return true
}

// emitSIMDByteSetMask8 pushes a v128 whose lanes have bit 7 set iff the
// corresponding byte in vecLocal belongs to the 256-bit set (b0, b1, b2, b3).
// The result is intended to feed directly into i8x16.bitmask.
func emitSIMDByteSetMask8(w *wasmBuf, vecLocal uint32, b0, b1, b2, b3 uint64) {
	if emitSIMDByteSetDirect8(w, vecLocal, b0, b1, b2, b3) {
		return
	}

	// Check if the complement is simple (e.g. \S, \W, [^0-9], [^a-zA-Z]).
	if emitSIMDByteSetDirect8(w, vecLocal, ^b0, ^b1, ^b2, ^b3) {
		w.simdOp(simdV128Not)

		return
	}

	emitSIMDByteSetSwizzle8(w, vecLocal, b0, b1, b2, b3)
}

const asciiLettersMaskHi uint64 = 0x07fffffe07fffffe // 'A'..'Z' and 'a'..'z'

// emitSIMDByteSetDirect8 emits an exact 0xff/0x00 lane mask for compact byte
// sets (single byte, ASCII fold pair, <= 4 bytes, [A-Za-z], \w, or <= 3 ranges).
// Returns false if the set is better handled by complement or nibble swizzle.
func emitSIMDByteSetDirect8(w *wasmBuf, vecLocal uint32, b0, b1, b2, b3 uint64) bool {
	if b0|b1|b2|b3 == 0 {
		w.v128ConstByte(0)

		return true
	}

	if b0&b1&b2&b3 == ^uint64(0) {
		w.v128ConstByte(0xff)

		return true
	}

	// ASCII case-fold letter pair {A..Z, a..z}.
	if b0 == 0 && b2 == 0 && b3 == 0 && bits.OnesCount64(b1) == 2 {
		lo := bits.TrailingZeros64(b1)
		hi := bits.TrailingZeros64(b1 &^ (1 << lo))
		c1, c2 := 64+lo, 64+hi

		if c1 >= 'A' && c1 <= 'Z' && c2 == c1+32 {
			w.localGet(vecLocal)
			w.v128ConstByte(0x20)
			w.simdOp(simdV128Or)
			w.v128ConstByte(byte(c2))
			w.simdOp(simdI8x16Eq)

			return true
		}
	}

	// Small discrete set of 1..4 bytes.
	if small := extractSmallByteSet(b0, b1, b2, b3, 4); len(small) > 0 {
		for i, b := range small {
			w.localGet(vecLocal)
			w.v128ConstByte(b)
			w.simdOp(simdI8x16Eq)

			if i > 0 {
				w.simdOp(simdV128Or)
			}
		}

		return true
	}

	// [A-Za-z] in 3 SIMD ops.
	if b0 == 0 && b1 == asciiLettersMaskHi && b2 == 0 && b3 == 0 {
		emitSIMDASCIILetters8(w, vecLocal)

		return true
	}

	// \w = [0-9A-Za-z_] in 7 SIMD ops.
	if b0 == wordMaskLo && b1 == wordMaskHi && b2 == 0 && b3 == 0 {
		emitSIMDASCIILetters8(w, vecLocal)
		emitSIMDByteRange8(w, vecLocal, '0', '9')
		w.simdOp(simdV128Or)
		w.localGet(vecLocal)
		w.v128ConstByte('_')
		w.simdOp(simdI8x16Eq)
		w.simdOp(simdV128Or)

		return true
	}

	// Up to 3 contiguous byte runs (covers [0-9], [a-z], \s={9..13,32,160}, etc.).
	if runs, ok := extractByteRuns(b0, b1, b2, b3, 3); ok {
		for i, r := range runs {
			emitSIMDByteRange8(w, vecLocal, r.lo, r.hi)

			if i > 0 {
				w.simdOp(simdV128Or)
			}
		}

		return true
	}

	return false
}

func emitSIMDASCIILetters8(w *wasmBuf, vecLocal uint32) {
	w.localGet(vecLocal)
	w.v128ConstByte(0x20)
	w.simdOp(simdV128Or)
	w.v128ConstByte('a')
	w.simdOp(simdI8x16Sub)
	w.v128ConstByte(25)
	w.simdOp(simdI8x16LeU)
}

func emitSIMDByteRange8(w *wasmBuf, vecLocal uint32, lo, hi byte) {
	w.localGet(vecLocal)

	switch {
	case lo == hi:
		w.v128ConstByte(lo)
		w.simdOp(simdI8x16Eq)
	case lo == 0:
		w.v128ConstByte(hi)
		w.simdOp(simdI8x16LeU)
	case hi == 255:
		w.v128ConstByte(lo)
		w.simdOp(simdI8x16GeU)
	default:
		w.v128ConstByte(lo)
		w.simdOp(simdI8x16Sub)
		w.v128ConstByte(hi - lo)
		w.simdOp(simdI8x16LeU)
	}
}

// emitSIMDByteSetSwizzle8 uses i8x16.swizzle nibble lookup tables to test an
// arbitrary 256-bit byte set across 16 bytes in constant time.
func emitSIMDByteSetSwizzle8(w *wasmBuf, vecLocal uint32, b0, b1, b2, b3 uint64) {
	var loASCII [16]byte

	for c := range 128 {
		if testBit256(b0, b1, 0, 0, c) {
			loASCII[c&0x0f] |= 1 << (c >> 4)
		}
	}

	hiTblLo := [16]byte{1, 2, 4, 8, 16, 32, 64, 128, 0, 0, 0, 0, 0, 0, 0, 0}

	emitNibbleLookup := func(loTbl, hiTbl [16]byte) {
		w.v128Const(loTbl)
		w.localGet(vecLocal)
		w.v128ConstByte(0x0f)
		w.simdOp(simdV128And)
		w.simdOp(simdI8x16Swizzle)

		w.v128Const(hiTbl)
		w.localGet(vecLocal)
		w.i32Const(4)
		w.simdOp(simdI8x16ShrU)
		w.simdOp(simdI8x16Swizzle)

		w.simdOp(simdV128And)
	}

	switch {
	case b2 == 0 && b3 == 0:
		emitNibbleLookup(loASCII, hiTblLo)
		w.v128ConstByte(0)
		w.simdOp(simdI8x16Ne)

	case b2 == ^uint64(0) && b3 == ^uint64(0):
		emitNibbleLookup(loASCII, hiTblLo)
		w.v128ConstByte(0)
		w.simdOp(simdI8x16Ne)
		// Bit 7 of vecLocal is already 1 for all bytes >= 128.
		w.localGet(vecLocal)
		w.simdOp(simdV128Or)

	default:
		var loLatin [16]byte

		for c := 128; c < 256; c++ {
			if testBit256(0, 0, b2, b3, c) {
				loLatin[c&0x0f] |= 1 << ((c - 128) >> 4)
			}
		}

		hiTblHi := [16]byte{0, 0, 0, 0, 0, 0, 0, 0, 1, 2, 4, 8, 16, 32, 64, 128}

		emitNibbleLookup(loASCII, hiTblLo)
		emitNibbleLookup(loLatin, hiTblHi)
		w.simdOp(simdV128Or)
		w.v128ConstByte(0)
		w.simdOp(simdI8x16Ne)
	}
}

type byteRun struct {
	lo, hi byte
}

func testBit256(b0, b1, b2, b3 uint64, idx int) bool {
	switch {
	case idx < 64:
		return (b0>>uint(idx))&1 != 0
	case idx < 128:
		return (b1>>uint(idx-64))&1 != 0
	case idx < 192:
		return (b2>>uint(idx-128))&1 != 0
	default:
		return (b3>>uint(idx-192))&1 != 0
	}
}

func extractSmallByteSet(b0, b1, b2, b3 uint64, maxBytes int) []byte {
	total := bits.OnesCount64(b0) + bits.OnesCount64(b1) + bits.OnesCount64(b2) + bits.OnesCount64(b3)
	if total == 0 || total > maxBytes {
		return nil
	}

	out := make([]byte, 0, total)
	words := [4]uint64{b0, b1, b2, b3}

	for wi, m := range words {
		for m != 0 {
			tz := bits.TrailingZeros64(m)
			out = append(out, byte(wi*64+tz))
			m &= m - 1
		}
	}

	return out
}

func extractByteRuns(b0, b1, b2, b3 uint64, maxRuns int) ([]byteRun, bool) {
	runs := make([]byteRun, 0, maxRuns)
	inRun := false
	runLo := byte(0)

	for c := range 256 {
		set := testBit256(b0, b1, b2, b3, c)
		if set && !inRun {
			if len(runs) >= maxRuns {
				return nil, false
			}

			inRun = true
			runLo = byte(c)
		} else if !set && inRun {
			runs = append(runs, byteRun{lo: runLo, hi: byte(c - 1)})
			inRun = false
		}
	}

	if inRun {
		runs = append(runs, byteRun{lo: runLo, hi: 255})
	}

	return runs, true
}

// atomicByteSet8 returns the exact 256-bit acceptance mask for an atomic char
// instruction on 8-bit strings, or ok=false if runtime canonicalization is needed.
func atomicByteSet8(inst Inst) (b0, b1, b2, b3 uint64, ok bool) {
	var f CharFilter

	switch inst.Op {
	case OpAny:
		return ^uint64(0), ^uint64(0), ^uint64(0), ^uint64(0), true
	case OpDot:
		f.addDot()

		return f.ASCIILo, f.ASCIIHi, f.Latin1Lo, f.Latin1Hi, true
	case OpSpace:
		f.addSpace()

		return f.ASCIILo, f.ASCIIHi, f.Latin1Lo, f.Latin1Hi, true
	case OpNotSpace:
		f.addNotSpace()

		return f.ASCIILo, f.ASCIIHi, f.Latin1Lo, f.Latin1Hi, true
	case OpChar, OpChar32:
		if inst.Char < 256 {
			f.addByte(inst.Char)
		}

		return f.ASCIILo, f.ASCIIHi, f.Latin1Lo, f.Latin1Hi, true
	case OpCharI, OpChar32I:
		if inst.Char >= 128 {
			return 0, 0, 0, 0, false
		}

		f.addCharICase(inst.Char, false)

		return f.ASCIILo, f.ASCIIHi, f.Latin1Lo, f.Latin1Hi, true
	case OpRange, OpRange32:
		f.addRanges(inst.Ranges, false, false)

		return f.ASCIILo, f.ASCIIHi, f.Latin1Lo, f.Latin1Hi, true
	case OpRangeI, OpRange32I:
		for _, r := range inst.Ranges {
			if r.Hi >= 128 {
				return 0, 0, 0, 0, false
			}
		}

		f.addRanges(inst.Ranges, true, false)

		return f.ASCIILo, f.ASCIIHi, f.Latin1Lo, f.Latin1Hi, true
	default:
		return 0, 0, 0, 0, false
	}
}
