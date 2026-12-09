package regexpjit

import (
	"encoding/binary"
	"fmt"
)

// Decode parses and validates a QuickJS-NG libregexp bytecode buffer.
// Unsupported opcodes or oversized programs return a *DeclinedError so the
// caller can fall back cleanly to lre_exec.
func Decode(bc []byte) (*Program, error) {
	if len(bc) < reHeaderLen {
		return nil, &DeclinedError{Reason: "bytecode shorter than header"}
	}

	flags := Flags(binary.LittleEndian.Uint16(bc[0:2]))
	capCount := int(bc[2])
	regCount := int(bc[3])
	bcLen := int(binary.LittleEndian.Uint32(bc[4:8]))

	if capCount < 1 || capCount > maxCaptureCount {
		return nil, &DeclinedError{Reason: fmt.Sprintf("capture count %d out of range", capCount)}
	}

	if regCount > maxRegCount {
		return nil, &DeclinedError{Reason: fmt.Sprintf("register count %d out of range", regCount)}
	}

	if bcLen <= 0 || reHeaderLen+bcLen > len(bc) {
		return nil, &DeclinedError{Reason: "invalid bytecode length"}
	}

	body := bc[reHeaderLen : reHeaderLen+bcLen]

	insts, pcToIdx, err := decodeInstructions(body, capCount, regCount)
	if err != nil {
		return nil, err
	}

	if err := resolveJumpTargets(insts, pcToIdx); err != nil {
		return nil, err
	}

	return &Program{
		Flags:        flags,
		CaptureCount: capCount,
		RegCount:     regCount,
		BytecodeLen:  bcLen,
		Insts:        insts,
	}, nil
}

func decodeInstructions(body []byte, capCount, regCount int) ([]Inst, map[int]int, error) {
	insts := make([]Inst, 0, min(len(body)/2+4, maxInsts))
	pcToIdx := make(map[int]int, min(len(body)/2+4, maxInsts))
	totalRanges := 0

	for pos := 0; pos < len(body); {
		if len(insts) >= maxInsts {
			return nil, nil, &DeclinedError{Reason: "instruction count exceeds limit"}
		}

		op := Opcode(body[pos])
		if op == OpInvalid || op >= opCount {
			return nil, nil, &DeclinedError{Reason: fmt.Sprintf("invalid opcode %d", op)}
		}

		inst, nextPos, rangeCount, err := decodeOneInst(body, pos, op, capCount, regCount)
		if err != nil {
			return nil, nil, err
		}

		totalRanges += rangeCount
		if totalRanges > maxTotalRanges {
			return nil, nil, &DeclinedError{Reason: "total character range pairs exceed limit"}
		}

		pcToIdx[pos] = len(insts)
		insts = append(insts, inst)
		pos = nextPos
	}

	return insts, pcToIdx, nil
}

func decodeOneInst(body []byte, pos int, op Opcode, capCount, regCount int) (Inst, int, int, error) {
	inst := Inst{Op: op, PC: pos, TargetIdx: -1}

	switch op {
	case OpDot, OpAny, OpSpace, OpNotSpace,
		OpLineStart, OpLineStartM, OpLineEnd, OpLineEndM,
		OpMatch, OpLookaheadMatch, OpNegativeLookaheadMatch,
		OpWordBoundary, OpWordBoundaryI, OpNotWordBoundary, OpNotWordBoundaryI:
		return inst, pos + 1, 0, nil

	case OpChar, OpCharI, OpChar32, OpChar32I:
		return decodeCharInst(body, pos, op)

	case OpGoto, OpSplitGotoFirst, OpSplitNextFirst, OpLookahead, OpNegativeLookahead:
		return decodeJumpInst(body, pos, op)

	case OpSaveStart, OpSaveEnd, OpSaveReset:
		return decodeSaveInst(body, pos, op, capCount)

	case OpSetI32, OpLoop, OpLoopSplitGotoFirst, OpLoopSplitNextFirst,
		OpLoopCheckAdvSplitGotoFirst, OpLoopCheckAdvSplitNextFirst,
		OpSetCharPos, OpCheckAdvance:
		return decodeRegInst(body, pos, op, regCount)

	case OpRange, OpRangeI:
		return decodeRange16(body, pos, op)

	case OpRange32, OpRange32I:
		return decodeRange32(body, pos, op)

	case OpBackReference, OpBackReferenceI, OpBackwardBackReference, OpBackwardBackReferenceI:
		return inst, 0, 0, &DeclinedError{Reason: "backreferences are not JIT-compiled"}

	case OpPrev:
		return inst, 0, 0, &DeclinedError{Reason: "lookbehind is not JIT-compiled"}

	default:
		return inst, 0, 0, &DeclinedError{Reason: fmt.Sprintf("unsupported opcode %d", op)}
	}
}

func decodeCharInst(body []byte, pos int, op Opcode) (Inst, int, int, error) {
	inst := Inst{Op: op, PC: pos, TargetIdx: -1}

	if op == OpChar || op == OpCharI {
		if pos+3 > len(body) {
			return inst, 0, 0, &DeclinedError{Reason: "truncated char opcode"}
		}

		inst.Char = uint32(binary.LittleEndian.Uint16(body[pos+1 : pos+3]))

		return inst, pos + 3, 0, nil
	}

	if pos+5 > len(body) {
		return inst, 0, 0, &DeclinedError{Reason: "truncated char32 opcode"}
	}

	inst.Char = binary.LittleEndian.Uint32(body[pos+1 : pos+5])

	return inst, pos + 5, 0, nil
}

func decodeJumpInst(body []byte, pos int, op Opcode) (Inst, int, int, error) {
	inst := Inst{Op: op, PC: pos, TargetIdx: -1}
	if pos+5 > len(body) {
		return inst, 0, 0, &DeclinedError{Reason: "truncated jump opcode"}
	}

	rel := int(int32(binary.LittleEndian.Uint32(body[pos+1 : pos+5])))
	inst.TargetPC = pos + 5 + rel

	return inst, pos + 5, 0, nil
}

func decodeSaveInst(body []byte, pos int, op Opcode, capCount int) (Inst, int, int, error) {
	inst := Inst{Op: op, PC: pos, TargetIdx: -1}

	if op == OpSaveReset {
		if pos+3 > len(body) {
			return inst, 0, 0, &DeclinedError{Reason: "truncated save_reset opcode"}
		}

		start, end := body[pos+1], body[pos+2]
		if start > end || int(end) >= capCount {
			return inst, 0, 0, &DeclinedError{Reason: "save_reset range out of bounds"}
		}

		inst.CapIdx = start
		inst.CapEnd = end

		return inst, pos + 3, 0, nil
	}

	if pos+2 > len(body) {
		return inst, 0, 0, &DeclinedError{Reason: "truncated save opcode"}
	}

	idx := body[pos+1]
	if int(idx) >= capCount {
		return inst, 0, 0, &DeclinedError{Reason: "capture index out of bounds"}
	}

	inst.CapIdx = idx

	return inst, pos + 2, 0, nil
}

func decodeRegInst(body []byte, pos int, op Opcode, regCount int) (Inst, int, int, error) {
	inst := Inst{Op: op, PC: pos, TargetIdx: -1}

	switch op {
	case OpSetI32:
		if pos+6 > len(body) {
			return inst, 0, 0, &DeclinedError{Reason: "truncated set_i32 opcode"}
		}

		reg := body[pos+1]
		if int(reg) >= regCount {
			return inst, 0, 0, &DeclinedError{Reason: "register index out of bounds"}
		}

		inst.RegIdx = reg
		inst.Val = binary.LittleEndian.Uint32(body[pos+2 : pos+6])

		return inst, pos + 6, 0, nil

	case OpLoop:
		if pos+6 > len(body) {
			return inst, 0, 0, &DeclinedError{Reason: "truncated loop opcode"}
		}

		reg := body[pos+1]
		if int(reg) >= regCount {
			return inst, 0, 0, &DeclinedError{Reason: "loop register out of bounds"}
		}

		rel := int(int32(binary.LittleEndian.Uint32(body[pos+2 : pos+6])))
		inst.RegIdx = reg
		inst.TargetPC = pos + 6 + rel

		return inst, pos + 6, 0, nil

	case OpSetCharPos, OpCheckAdvance:
		if pos+2 > len(body) {
			return inst, 0, 0, &DeclinedError{Reason: "truncated register char_pos opcode"}
		}

		reg := body[pos+1]
		if int(reg) >= regCount {
			return inst, 0, 0, &DeclinedError{Reason: "char_pos register out of bounds"}
		}

		inst.RegIdx = reg

		return inst, pos + 2, 0, nil

	default:
		if pos+10 > len(body) {
			return inst, 0, 0, &DeclinedError{Reason: "truncated loop_split opcode"}
		}

		reg := body[pos+1]
		needReg := int(reg)

		if op == OpLoopCheckAdvSplitGotoFirst || op == OpLoopCheckAdvSplitNextFirst {
			needReg++
		}

		if needReg >= regCount {
			return inst, 0, 0, &DeclinedError{Reason: "loop_split register out of bounds"}
		}

		inst.RegIdx = reg
		inst.Val = binary.LittleEndian.Uint32(body[pos+2 : pos+6])
		rel := int(int32(binary.LittleEndian.Uint32(body[pos+6 : pos+10])))
		inst.TargetPC = pos + 10 + rel

		return inst, pos + 10, 0, nil
	}
}

func decodeRange16(body []byte, pos int, op Opcode) (Inst, int, int, error) {
	inst := Inst{Op: op, PC: pos, TargetIdx: -1}
	if pos+3 > len(body) {
		return inst, 0, 0, &DeclinedError{Reason: "truncated range header"}
	}

	n := int(binary.LittleEndian.Uint16(body[pos+1 : pos+3]))
	if n == 0 || n > maxRangePairs {
		return inst, 0, 0, &DeclinedError{Reason: fmt.Sprintf("range pair count %d out of bounds", n)}
	}

	end := pos + 3 + 4*n
	if end > len(body) {
		return inst, 0, 0, &DeclinedError{Reason: "truncated range body"}
	}

	ranges := make([]CharRange, n)
	for i := range n {
		off := pos + 3 + 4*i
		lo := uint32(binary.LittleEndian.Uint16(body[off : off+2]))
		hi := uint32(binary.LittleEndian.Uint16(body[off+2 : off+4]))
		// libregexp treats 0xffff in the final pair as +infinity.
		if i == n-1 && hi == 0xffff {
			hi = 0xffffffff
		}

		ranges[i] = CharRange{Lo: lo, Hi: hi}
	}

	inst.Ranges = ranges

	return inst, end, n, nil
}

func decodeRange32(body []byte, pos int, op Opcode) (Inst, int, int, error) {
	inst := Inst{Op: op, PC: pos, TargetIdx: -1}
	if pos+3 > len(body) {
		return inst, 0, 0, &DeclinedError{Reason: "truncated range32 header"}
	}

	n := int(binary.LittleEndian.Uint16(body[pos+1 : pos+3]))
	if n == 0 || n > maxRangePairs {
		return inst, 0, 0, &DeclinedError{Reason: fmt.Sprintf("range32 pair count %d out of bounds", n)}
	}

	end := pos + 3 + 8*n
	if end > len(body) {
		return inst, 0, 0, &DeclinedError{Reason: "truncated range32 body"}
	}

	ranges := make([]CharRange, n)
	for i := range n {
		off := pos + 3 + 8*i
		lo := binary.LittleEndian.Uint32(body[off : off+4])
		hi := binary.LittleEndian.Uint32(body[off+4 : off+8])
		ranges[i] = CharRange{Lo: lo, Hi: hi}
	}

	inst.Ranges = ranges

	return inst, end, n, nil
}

func hasJumpTarget(op Opcode) bool {
	switch op {
	case OpGoto, OpSplitGotoFirst, OpSplitNextFirst,
		OpLookahead, OpNegativeLookahead,
		OpLoop, OpLoopSplitGotoFirst, OpLoopSplitNextFirst,
		OpLoopCheckAdvSplitGotoFirst, OpLoopCheckAdvSplitNextFirst:
		return true
	default:
		return false
	}
}

func resolveJumpTargets(insts []Inst, pcToIdx map[int]int) error {
	for i := range insts {
		if !hasJumpTarget(insts[i].Op) {
			continue
		}

		idx, ok := pcToIdx[insts[i].TargetPC]
		if !ok {
			return &DeclinedError{Reason: fmt.Sprintf("unresolved jump target %d", insts[i].TargetPC)}
		}

		insts[i].TargetIdx = idx
	}

	return nil
}
