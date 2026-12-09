package regexpjit

const (
	wordMaskLo uint64 = 0x03ff000000000000 // '0'..'9'
	wordMaskHi uint64 = 0x07fffffe87fffffe // 'A'..'Z', '_', 'a'..'z'
)

// emitGetChar reads one character at cptrLocal into charLocal and advances
// cptrLocal. Caller must ensure cptrLocal < cbufEndLocal.
func emitGetChar(w *wasmBuf, cptrLocal, cbufEndLocal, charLocal, tmpLocal uint32, isWide, isUnicode bool) {
	if !isWide {
		w.localGet(cptrLocal)
		w.load8U(0)
		w.localSet(charLocal)
		w.localGet(cptrLocal)
		w.i32Const(1)
		w.op(wI32Add)
		w.localSet(cptrLocal)

		return
	}

	w.localGet(cptrLocal)
	w.load16U(0)
	w.localSet(charLocal)
	w.localGet(cptrLocal)
	w.i32Const(2)
	w.op(wI32Add)
	w.localSet(cptrLocal)

	if !isUnicode {
		return
	}

	// If charLocal is a high surrogate (0xd800..0xdbff) and cptrLocal < cbufEndLocal,
	// combine with a following low surrogate (0xdc00..0xdfff).
	w.localGet(charLocal)
	w.u32Const(0xfc00)
	w.op(wI32And)
	w.u32Const(0xd800)
	w.op(wI32Eq)
	w.localGet(cptrLocal)
	w.localGet(cbufEndLocal)
	w.op(wI32LtU)
	w.op(wI32And)
	w.ifStart(blockVoid)
	w.localGet(cptrLocal)
	w.load16U(0)
	w.localTee(tmpLocal)
	w.u32Const(0xfc00)
	w.op(wI32And)
	w.u32Const(0xdc00)
	w.op(wI32Eq)
	w.ifStart(blockVoid)
	// charLocal = 0x10000 + ((charLocal - 0xd800) << 10) + (tmpLocal - 0xdc00)
	w.localGet(charLocal)
	w.u32Const(0xd800)
	w.op(wI32Sub)
	w.i32Const(10)
	w.op(wI32Shl)
	w.localGet(tmpLocal)
	w.u32Const(0xdc00)
	w.op(wI32Sub)
	w.op(wI32Add)
	w.u32Const(0x10000)
	w.op(wI32Add)
	w.localSet(charLocal)
	w.localGet(cptrLocal)
	w.i32Const(2)
	w.op(wI32Add)
	w.localSet(cptrLocal)
	w.end()
	w.end()
}

// emitPeekChar reads one character at cptrLocal into charLocal without moving
// cptrLocal. Caller must ensure cptrLocal < cbufEndLocal.
func emitPeekChar(w *wasmBuf, cptrLocal, cbufEndLocal, charLocal, tmpLocal uint32, isWide, isUnicode bool) {
	if !isWide {
		w.localGet(cptrLocal)
		w.load8U(0)
		w.localSet(charLocal)

		return
	}

	w.localGet(cptrLocal)
	w.load16U(0)
	w.localSet(charLocal)

	if !isUnicode {
		return
	}

	w.localGet(charLocal)
	w.u32Const(0xfc00)
	w.op(wI32And)
	w.u32Const(0xd800)
	w.op(wI32Eq)
	w.localGet(cptrLocal)
	w.i32Const(2)
	w.op(wI32Add)
	w.localGet(cbufEndLocal)
	w.op(wI32LtU)
	w.op(wI32And)
	w.ifStart(blockVoid)
	w.localGet(cptrLocal)
	w.load16U(2)
	w.localTee(tmpLocal)
	w.u32Const(0xfc00)
	w.op(wI32And)
	w.u32Const(0xdc00)
	w.op(wI32Eq)
	w.ifStart(blockVoid)
	w.localGet(charLocal)
	w.u32Const(0xd800)
	w.op(wI32Sub)
	w.i32Const(10)
	w.op(wI32Shl)
	w.localGet(tmpLocal)
	w.u32Const(0xdc00)
	w.op(wI32Sub)
	w.op(wI32Add)
	w.u32Const(0x10000)
	w.op(wI32Add)
	w.localSet(charLocal)
	w.end()
	w.end()
}

// emitPeekPrevChar reads the character immediately before cptrLocal into
// charLocal. Caller must ensure cptrLocal > cbufLocal.
func emitPeekPrevChar(w *wasmBuf, cptrLocal, cbufLocal, charLocal, tmpLocal uint32, isWide, isUnicode bool) {
	if !isWide {
		w.localGet(cptrLocal)
		w.i32Const(1)
		w.op(wI32Sub)
		w.load8U(0)
		w.localSet(charLocal)

		return
	}

	w.localGet(cptrLocal)
	w.i32Const(2)
	w.op(wI32Sub)
	w.load16U(0)
	w.localSet(charLocal)

	if !isUnicode {
		return
	}

	w.localGet(charLocal)
	w.u32Const(0xfc00)
	w.op(wI32And)
	w.u32Const(0xdc00)
	w.op(wI32Eq)
	w.localGet(cptrLocal)
	w.i32Const(2)
	w.op(wI32Sub)
	w.localGet(cbufLocal)
	w.op(wI32GtU)
	w.op(wI32And)
	w.ifStart(blockVoid)
	w.localGet(cptrLocal)
	w.i32Const(4)
	w.op(wI32Sub)
	w.load16U(0)
	w.localTee(tmpLocal)
	w.u32Const(0xfc00)
	w.op(wI32And)
	w.u32Const(0xd800)
	w.op(wI32Eq)
	w.ifStart(blockVoid)
	w.localGet(tmpLocal)
	w.u32Const(0xd800)
	w.op(wI32Sub)
	w.i32Const(10)
	w.op(wI32Shl)
	w.localGet(charLocal)
	w.u32Const(0xdc00)
	w.op(wI32Sub)
	w.op(wI32Add)
	w.u32Const(0x10000)
	w.op(wI32Add)
	w.localSet(charLocal)
	w.end()
	w.end()
}

// emitPrevChar moves ptrLocal backward by one character. Caller must ensure
// ptrLocal > cbufLocal.
func emitPrevChar(w *wasmBuf, ptrLocal, cbufLocal uint32, isWide, isUnicode bool) {
	if !isWide {
		w.localGet(ptrLocal)
		w.i32Const(1)
		w.op(wI32Sub)
		w.localSet(ptrLocal)

		return
	}

	w.localGet(ptrLocal)
	w.i32Const(2)
	w.op(wI32Sub)
	w.localSet(ptrLocal)

	if !isUnicode {
		return
	}

	w.localGet(ptrLocal)
	w.localGet(cbufLocal)
	w.op(wI32GtU)
	w.ifStart(blockVoid)
	w.localGet(ptrLocal)
	w.load16U(0)
	w.u32Const(0xfc00)
	w.op(wI32And)
	w.u32Const(0xdc00)
	w.op(wI32Eq)
	w.ifStart(blockVoid)
	w.localGet(ptrLocal)
	w.i32Const(2)
	w.op(wI32Sub)
	w.load16U(0)
	w.u32Const(0xfc00)
	w.op(wI32And)
	w.u32Const(0xd800)
	w.op(wI32Eq)
	w.ifStart(blockVoid)
	w.localGet(ptrLocal)
	w.i32Const(2)
	w.op(wI32Sub)
	w.localSet(ptrLocal)
	w.end()
	w.end()
	w.end()
}

// emitStepForward advances ptrLocal forward by one character. Caller must
// ensure ptrLocal < cbufEndLocal.
func emitStepForward(w *wasmBuf, ptrLocal, cbufEndLocal uint32, isWide, isUnicode bool) {
	if !isWide {
		w.localGet(ptrLocal)
		w.i32Const(1)
		w.op(wI32Add)
		w.localSet(ptrLocal)

		return
	}

	if !isUnicode {
		w.localGet(ptrLocal)
		w.i32Const(2)
		w.op(wI32Add)
		w.localSet(ptrLocal)

		return
	}

	w.localGet(ptrLocal)
	w.load16U(0)
	w.u32Const(0xfc00)
	w.op(wI32And)
	w.u32Const(0xd800)
	w.op(wI32Eq)
	w.localGet(ptrLocal)
	w.i32Const(2)
	w.op(wI32Add)
	w.localTee(ptrLocal)
	w.localGet(cbufEndLocal)
	w.op(wI32LtU)
	w.op(wI32And)
	w.ifStart(blockVoid)
	w.localGet(ptrLocal)
	w.load16U(0)
	w.u32Const(0xfc00)
	w.op(wI32And)
	w.u32Const(0xdc00)
	w.op(wI32Eq)
	w.ifStart(blockVoid)
	w.localGet(ptrLocal)
	w.i32Const(2)
	w.op(wI32Add)
	w.localSet(ptrLocal)
	w.end()
	w.end()
}

// emitCanonicalize updates charLocal in place to lre_canonicalize(c, isUnicode).
func emitCanonicalize(w *wasmBuf, charLocal uint32, isUnicode bool, fnCanon uint32) {
	w.localGet(charLocal)
	w.i32Const(128)
	w.op(wI32LtU)
	w.ifStart(blockVoid)

	emitASCIIFold(w, charLocal, isUnicode)

	w.elseOp()
	w.localGet(charLocal)

	if isUnicode {
		w.i32Const(1)
	} else {
		w.i32Const(0)
	}

	w.call(fnCanon)
	w.localSet(charLocal)
	w.end()
}

func emitASCIIFold(w *wasmBuf, charLocal uint32, isUnicode bool) {
	if isUnicode {
		w.localGet(charLocal)
		w.i32Const('A')
		w.op(wI32Sub)
		w.i32Const(25)
		w.op(wI32LeU)
		w.ifStart(blockVoid)
		w.localGet(charLocal)
		w.i32Const(32)
		w.op(wI32Add)
		w.localSet(charLocal)
		w.end()

		return
	}

	w.localGet(charLocal)
	w.i32Const('a')
	w.op(wI32Sub)
	w.i32Const(25)
	w.op(wI32LeU)
	w.ifStart(blockVoid)
	w.localGet(charLocal)
	w.i32Const(32)
	w.op(wI32Sub)
	w.localSet(charLocal)
	w.end()
}

// emitIsLineTerminator pushes 1 if charLocal is a JS line terminator, else 0.
func emitIsLineTerminator(w *wasmBuf, charLocal uint32, isWide bool) {
	w.localGet(charLocal)
	w.i32Const('\n')
	w.op(wI32Eq)
	w.localGet(charLocal)
	w.i32Const('\r')
	w.op(wI32Eq)
	w.op(wI32Or)

	if isWide {
		w.localGet(charLocal)
		w.i32Const(0x2028)
		w.op(wI32Sub)
		w.i32Const(1)
		w.op(wI32LeU)
		w.op(wI32Or)
	}
}

// emitIsSpace pushes non-zero if charLocal is a JS whitespace character, else 0.
func emitIsSpace(w *wasmBuf, charLocal uint32, isWide bool, fnIsSpaceNonASCII uint32) {
	emitLatin1Space := func() {
		w.localGet(charLocal)
		w.i32Const(' ')
		w.op(wI32Eq)
		w.localGet(charLocal)
		w.i32Const(9)
		w.op(wI32Sub)
		w.i32Const(4)
		w.op(wI32LeU)
		w.op(wI32Or)
		w.localGet(charLocal)
		w.i32Const(0xa0)
		w.op(wI32Eq)
		w.op(wI32Or)
	}

	if !isWide {
		emitLatin1Space()

		return
	}

	w.localGet(charLocal)
	w.i32Const(256)
	w.op(wI32LtU)
	w.ifStart(blockI32)
	emitLatin1Space()
	w.elseOp()
	w.localGet(charLocal)
	w.call(fnIsSpaceNonASCII)
	w.end()
}

// emitIsWord pushes 1 if charLocal is a RegExp word char, else 0.
func emitIsWord(w *wasmBuf, charLocal uint32, isWide, icase bool) {
	w.localGet(charLocal)
	w.i32Const(64)
	w.op(wI32LtU)
	w.ifStart(blockI32)
	w.i64Const(wordMaskLo)
	w.localGet(charLocal)
	w.op(wI64ExtendI32U)
	w.op(wI64ShrU)
	w.op(wI32WrapI64)
	w.i32Const(1)
	w.op(wI32And)
	w.elseOp()
	w.localGet(charLocal)
	w.i32Const(128)
	w.op(wI32LtU)
	w.ifStart(blockI32)
	w.i64Const(wordMaskHi)
	w.localGet(charLocal)
	w.i32Const(64)
	w.op(wI32Sub)
	w.op(wI64ExtendI32U)
	w.op(wI64ShrU)
	w.op(wI32WrapI64)
	w.i32Const(1)
	w.op(wI32And)
	w.elseOp()

	if isWide && icase {
		w.localGet(charLocal)
		w.i32Const(0x017f)
		w.op(wI32Eq)
		w.localGet(charLocal)
		w.i32Const(0x212a)
		w.op(wI32Eq)
		w.op(wI32Or)
	} else {
		w.i32Const(0)
	}

	w.end()
	w.end()
}

// emitMatchRanges pushes 1 if charLocal falls inside any interval in ranges,
// else 0. Ranges must be sorted and non-overlapping.
func emitMatchRanges(w *wasmBuf, charLocal uint32, ranges []CharRange, isWide bool) {
	filtered := ranges
	if !isWide {
		filtered = filterRanges8(ranges)
	}

	if len(filtered) == 0 {
		w.i32Const(0)

		return
	}

	// Fast O(1) bitmask for ASCII-only range tables with 3+ intervals.
	if len(filtered) >= 3 && filtered[len(filtered)-1].Hi < 128 {
		var loMask, hiMask uint64

		for _, r := range filtered {
			for c := r.Lo; c <= r.Hi; c++ {
				if c < 64 {
					loMask |= 1 << c
				} else {
					hiMask |= 1 << (c - 64)
				}
			}
		}

		emitASCIIMaskTest(w, charLocal, loMask, hiMask, false)

		return
	}

	emitRangeTree(w, charLocal, filtered)
}

func filterRanges8(ranges []CharRange) []CharRange {
	var out []CharRange

	for _, r := range ranges {
		if r.Lo >= 256 {
			break
		}

		hi := min(r.Hi, 255)
		out = append(out, CharRange{Lo: r.Lo, Hi: hi})
	}

	return out
}

func emitRangeTree(w *wasmBuf, charLocal uint32, ranges []CharRange) {
	if len(ranges) == 1 {
		emitSingleRange(w, charLocal, ranges[0])

		return
	}

	if len(ranges) == 2 {
		emitSingleRange(w, charLocal, ranges[0])
		emitSingleRange(w, charLocal, ranges[1])
		w.op(wI32Or)

		return
	}

	mid := len(ranges) / 2

	w.localGet(charLocal)
	w.u32Const(ranges[mid].Lo)
	w.op(wI32LtU)
	w.ifStart(blockI32)
	emitRangeTree(w, charLocal, ranges[:mid])
	w.elseOp()
	emitRangeTree(w, charLocal, ranges[mid:])
	w.end()
}

func emitSingleRange(w *wasmBuf, charLocal uint32, r CharRange) {
	switch {
	case r.Lo == r.Hi:
		w.localGet(charLocal)
		w.u32Const(r.Lo)
		w.op(wI32Eq)
	case r.Lo == 0 && r.Hi == 0xffffffff:
		w.i32Const(1)
	case r.Lo == 0:
		w.localGet(charLocal)
		w.u32Const(r.Hi)
		w.op(wI32LeU)
	case r.Hi == 0xffffffff:
		w.localGet(charLocal)
		w.u32Const(r.Lo)
		w.op(wI32GeU)
	default:
		w.localGet(charLocal)
		w.u32Const(r.Lo)
		w.op(wI32Sub)
		w.u32Const(r.Hi - r.Lo)
		w.op(wI32LeU)
	}
}

// emitASCIIMaskTest pushes 1 if charLocal matches the 128-bit ASCII bitmask
// (or matchAbove127 when charLocal >= 128), else 0.
func emitASCIIMaskTest(w *wasmBuf, charLocal uint32, loMask, hiMask uint64, matchAbove127 bool) {
	w.localGet(charLocal)
	w.i32Const(64)
	w.op(wI32LtU)
	w.ifStart(blockI32)

	if loMask == 0 {
		w.i32Const(0)
	} else {
		w.i64Const(loMask)
		w.localGet(charLocal)
		w.op(wI64ExtendI32U)
		w.op(wI64ShrU)
		w.op(wI32WrapI64)
		w.i32Const(1)
		w.op(wI32And)
	}

	w.elseOp()
	w.localGet(charLocal)
	w.i32Const(128)
	w.op(wI32LtU)
	w.ifStart(blockI32)

	if hiMask == 0 {
		w.i32Const(0)
	} else {
		w.i64Const(hiMask)
		w.localGet(charLocal)
		w.i32Const(64)
		w.op(wI32Sub)
		w.op(wI64ExtendI32U)
		w.op(wI64ShrU)
		w.op(wI32WrapI64)
		w.i32Const(1)
		w.op(wI32And)
	}

	w.elseOp()

	if matchAbove127 {
		w.i32Const(1)
	} else {
		w.i32Const(0)
	}

	w.end()
	w.end()
}

// emitCharFilterMatch pushes 1 if charLocal (in 0..255 for !isWide, or any
// code unit for isWide) is accepted by f, else 0.
func emitCharFilterMatch(w *wasmBuf, charLocal uint32, f *CharFilter, isWide bool) {
	if f.SingleByte >= 0 {
		w.localGet(charLocal)
		w.i32Const(int32(f.SingleByte))
		w.op(wI32Eq)

		return
	}

	if f.CaseFoldASCII >= 0 {
		w.localGet(charLocal)
		w.i32Const(0x20)
		w.op(wI32Or)
		w.i32Const(int32(f.CaseFoldASCII))
		w.op(wI32Eq)

		return
	}

	matchAbove127 := f.Latin1Lo != 0 || f.Latin1Hi != 0 || (isWide && f.MatchNonLatin1)
	if !matchAbove127 {
		emitASCIIMaskTest(w, charLocal, f.ASCIILo, f.ASCIIHi, false)

		return
	}

	// If both Latin1 masks are full (or wide & MatchNonLatin1), accept all >= 128.
	if f.Latin1Lo == ^uint64(0) && f.Latin1Hi == ^uint64(0) && (!isWide || f.MatchNonLatin1) {
		emitASCIIMaskTest(w, charLocal, f.ASCIILo, f.ASCIIHi, true)

		return
	}

	// Full 256-bit Latin-1 + non-Latin-1 test.
	w.localGet(charLocal)
	w.i32Const(128)
	w.op(wI32LtU)
	w.ifStart(blockI32)
	emitASCIIMaskTest(w, charLocal, f.ASCIILo, f.ASCIIHi, false)
	w.elseOp()
	w.localGet(charLocal)
	w.i32Const(256)
	w.op(wI32LtU)
	w.ifStart(blockI32)
	w.localGet(charLocal)
	w.i32Const(192)
	w.op(wI32LtU)
	w.ifStart(blockI32)

	if f.Latin1Lo == 0 {
		w.i32Const(0)
	} else {
		w.i64Const(f.Latin1Lo)
		w.localGet(charLocal)
		w.i32Const(128)
		w.op(wI32Sub)
		w.op(wI64ExtendI32U)
		w.op(wI64ShrU)
		w.op(wI32WrapI64)
		w.i32Const(1)
		w.op(wI32And)
	}

	w.elseOp()

	if f.Latin1Hi == 0 {
		w.i32Const(0)
	} else {
		w.i64Const(f.Latin1Hi)
		w.localGet(charLocal)
		w.i32Const(192)
		w.op(wI32Sub)
		w.op(wI64ExtendI32U)
		w.op(wI64ShrU)
		w.op(wI32WrapI64)
		w.i32Const(1)
		w.op(wI32And)
	}

	w.end()
	w.elseOp()

	if isWide && f.MatchNonLatin1 {
		w.i32Const(1)
	} else {
		w.i32Const(0)
	}

	w.end()
	w.end()
}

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

	w.localGet(ptrLocal)
	w.v128Load(0)

	cmpTarget := target

	if icaseASCII {
		w.i32Const(0x20)

		if isWide {
			w.simdOp(simdI16x8Splat)
		} else {
			w.simdOp(simdI8x16Splat)
		}

		w.simdOp(simdV128Or)

		cmpTarget = target | 0x20
	}

	w.u32Const(cmpTarget)

	if isWide {
		w.simdOp(simdI16x8Splat)
		w.simdOp(simdI16x8Eq)
		w.simdOp(simdI16x8Bitmask)
	} else {
		w.simdOp(simdI8x16Splat)
		w.simdOp(simdI8x16Eq)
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

func isASCIIICaseLetter(lc LiteralChar) bool {
	return lc.IgnoreCase && ((lc.Char >= 'A' && lc.Char <= 'Z') || (lc.Char >= 'a' && lc.Char <= 'z'))
}

// emitLiteralCharCmp pushes 1 if the character on top of stack matches lc
// (which is already ASCII < 128 and safe for direct ASCII comparison).
func emitLiteralCharCmp(w *wasmBuf, charLocal uint32, lc LiteralChar) {
	if isASCIIICaseLetter(lc) {
		w.localGet(charLocal)
		w.i32Const(0x20)
		w.op(wI32Or)
		w.i32Const(int32(lc.Char | 0x20))
		w.op(wI32Eq)

		return
	}

	w.localGet(charLocal)
	w.u32Const(lc.Char)
	w.op(wI32Eq)
}
