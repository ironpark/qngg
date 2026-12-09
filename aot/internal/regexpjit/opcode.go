// Package regexpjit decodes QuickJS-NG libregexp bytecode and compiles eligible
// regular expressions into Core WebAssembly modules linked against qjs.wasm's
// linear memory and runtime helpers.
package regexpjit

import "errors"

// Opcode identifies a QuickJS-NG libregexp bytecode instruction.
// Values must match internal/qjswasm/quickjs/libregexp-opcode.h exactly.
type Opcode uint8

const (
	OpInvalid Opcode = iota
	OpChar
	OpCharI
	OpChar32
	OpChar32I
	OpDot
	OpAny
	OpSpace
	OpNotSpace
	OpLineStart
	OpLineStartM
	OpLineEnd
	OpLineEndM
	OpGoto
	OpSplitGotoFirst
	OpSplitNextFirst
	OpMatch
	OpLookaheadMatch
	OpNegativeLookaheadMatch
	OpSaveStart
	OpSaveEnd
	OpSaveReset
	OpLoop
	OpLoopSplitGotoFirst
	OpLoopSplitNextFirst
	OpLoopCheckAdvSplitGotoFirst
	OpLoopCheckAdvSplitNextFirst
	OpSetI32
	OpWordBoundary
	OpWordBoundaryI
	OpNotWordBoundary
	OpNotWordBoundaryI
	OpBackReference
	OpBackReferenceI
	OpBackwardBackReference
	OpBackwardBackReferenceI
	OpRange
	OpRangeI
	OpRange32
	OpRange32I
	OpLookahead
	OpNegativeLookahead
	OpSetCharPos
	OpCheckAdvance
	OpPrev
	opCount
)

// Flags stores the LRE_FLAG_* bitmask from the libregexp bytecode header.
type Flags uint16

const (
	FlagGlobal      Flags = 1 << 0
	FlagIgnoreCase  Flags = 1 << 1
	FlagMultiline   Flags = 1 << 2
	FlagDotAll      Flags = 1 << 3
	FlagUnicode     Flags = 1 << 4
	FlagSticky      Flags = 1 << 5
	FlagIndices     Flags = 1 << 6
	FlagNamedGroups Flags = 1 << 7
	FlagUnicodeSets Flags = 1 << 8
)

// IsUnicode reports whether full Unicode matching (/u or /v) is active.
func (f Flags) IsUnicode() bool {
	return f&(FlagUnicode|FlagUnicodeSets) != 0
}

// IsIgnoreCase reports whether case-insensitive matching (/i) is active.
func (f Flags) IsIgnoreCase() bool {
	return f&FlagIgnoreCase != 0
}

// IsSticky reports whether sticky matching (/y) is active.
func (f Flags) IsSticky() bool {
	return f&FlagSticky != 0
}

// IsAtomicChar reports whether op consumes exactly one character with no
// control flow or capture side effects.
func (op Opcode) IsAtomicChar() bool {
	switch op {
	case OpChar, OpCharI, OpChar32, OpChar32I,
		OpDot, OpAny, OpSpace, OpNotSpace,
		OpRange, OpRangeI, OpRange32, OpRange32I:
		return true
	default:
		return false
	}
}

// CharRange represents an inclusive Unicode code point interval [Lo, Hi].
type CharRange struct {
	Lo uint32
	Hi uint32
}

// Inst is a single decoded libregexp bytecode instruction with resolved jump
// targets.
type Inst struct {
	Op        Opcode
	PC        int         // byte offset relative to bytecode body start
	Char      uint32      // OpChar, OpCharI, OpChar32, OpChar32I
	TargetPC  int         // raw target byte offset for jump/split/loop/lookahead
	TargetIdx int         // resolved instruction index (-1 if none)
	CapIdx    uint8       // OpSaveStart, OpSaveEnd, OpSaveReset start
	CapEnd    uint8       // OpSaveReset end
	RegIdx    uint8       // OpSetI32, OpLoop*, OpSetCharPos, OpCheckAdvance
	Val       uint32      // OpSetI32 value, OpLoop*Split* limit
	Ranges    []CharRange // OpRange, OpRangeI, OpRange32, OpRange32I
}

// Program is a decoded, validated libregexp bytecode program.
type Program struct {
	Flags        Flags
	CaptureCount int
	RegCount     int
	BytecodeLen  int
	Insts        []Inst
}

// DeclinedError indicates that a valid libregexp bytecode uses a feature or
// size outside the JIT's supported subset and should stay on lre_exec.
type DeclinedError struct {
	Reason string
}

func (e *DeclinedError) Error() string {
	return "regexpjit: declined: " + e.Reason
}

// IsDeclined reports whether err is a DeclinedError.
func IsDeclined(err error) bool {
	var target *DeclinedError

	return errors.As(err, &target)
}

// Compile limits to bound Wasm module size and Cranelift compile latency.
const (
	reHeaderLen     = 8
	maxInsts        = 512
	maxCaptureCount = 64
	maxRegCount     = 32
	maxRangePairs   = 256
	maxTotalRanges  = 1024
	maxStates       = 192
)
