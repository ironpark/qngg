package regexpjit

import "math/bits"

// LiteralChar is one character in a literal match sequence.
type LiteralChar struct {
	Char       uint32
	IgnoreCase bool
}

// PureLiteralPlan describes a fast-path zero-backtrack ASCII literal pattern.
type PureLiteralPlan struct {
	LeadLineStart     bool
	LeadWordBoundary  bool
	LeadWordBoundaryI bool
	TrailWordBoundary bool
	TrailWordBoundI   bool
	TrailLineEnd      bool
	Chars             []LiteralChar
}

// FusedQuant describes a greedy `*` or `+` loop over a single-character atomic
// instruction (`split_next_first exit; <atomic>; goto loop` for `*`, or
// `<atomic>; split_goto_first loop` for `+`).
type FusedQuant struct {
	Matcher     Inst
	ExitIdx     int
	Span        int  // number of bytecode instructions consumed (3 for *, 2 for +)
	MinOne      bool // true for greedy +, false for greedy *
	NoBacktrack bool
}

// SplitGuardKind classifies a cheap zero-side-effect guard that can skip
// pushing a backtrack frame when a split's first-tried branch cannot match.
type SplitGuardKind uint8

const (
	GuardNone SplitGuardKind = iota
	GuardLineStart
	GuardLineEnd
	GuardAtomicChar
)

// SplitGuard describes a speculative guard checked before pushing a split frame.
type SplitGuard struct {
	Kind        SplitGuardKind
	Matcher     Inst
	NoBacktrack bool // true if branch 1 is guaranteed to match once the guard succeeds
}

// CharFilter records the set of first characters that can start a match when
// `cptr > cbuf` in an unanchored search loop.
type CharFilter struct {
	ASCIILo           uint64 // code points 0..63
	ASCIIHi           uint64 // code points 64..127
	Latin1Lo          uint64 // code points 128..191
	Latin1Hi          uint64 // code points 192..255
	MatchNonLatin1    bool   // code points >= 256
	CanMatchEmptyMid  bool   // can match empty at cptr < cbuf_end
	CanMatchOnlyAtEnd bool   // can match empty at cptr == cbuf_end
	Usable            bool   // selective enough to emit outer fast-scan
	SingleByte        int    // >= 0 if only one byte (0..255) and !MatchNonLatin1
	CaseFoldASCII     int    // >= 0 (lowercase 'a'..'z') if only {c, c^0x20} and !MatchNonLatin1
}

// ReqLiteral describes a required ASCII literal substring that must occur at
// character offset [MinOff, MaxOff] from any match start.
type ReqLiteral struct {
	MinOff int
	MaxOff int
	Chars  []LiteralChar
}

// TeddyPlan describes a 2-byte, 2-nibble SIMD128 (i8x16.swizzle) multi-literal
// prefix prefilter for finite alternation patterns where every branch (for
// cptr > cbuf) starts with at least two safe ASCII literal bytes.
type TeddyPlan struct {
	ValidAtStart bool // true if no leading ^ branch was pruned
	MinLen       int  // minimum guaranteed ASCII literal prefix length (>= 2)
	ArmCount     int  // number of distinct 2-byte prefix pairs (2..maxTeddyPrefixes)
	FirstByte    CharFilter
	Lo0          [16]byte
	Hi0          [16]byte
	Lo1          [16]byte
	Hi1          [16]byte
}

// ReqTeddy describes a required multi-literal alternation that must occur at
// character offset >= MinOff from any match start (e.g.
// `/\?[\w\W]*(sevraqvq|punaaryvq|tebhcvq)=/i` or `/.+(?:ei|vg|en|vr)/`).
type ReqTeddy struct {
	MinOff int
	Plan   *TeddyPlan
}

// EndQuantPlan describes an unanchored pattern whose only matches after cbuf
// (or after a start-anchored prefix arm fails) are a greedy single-char
// quantifier anchored to the end of input: `<atomic>*$` or `<atomic>+$`.
type EndQuantPlan struct {
	HasLeadArm bool // true for `^...|<atomic>[*+]$`, false for `<atomic>[*+]$`
	Matcher    Inst // atomic char matcher of trailing `<atomic>[*+]$`
	MinOne     bool // true for `+`, false for `*`
}

// Analysis holds static optimization metadata derived from a decoded Program.
type Analysis struct {
	Unanchored         bool
	BodyStart          int
	StartAnchored      bool
	StartOnly          bool // unanchored pattern guaranteed to match at the initial position
	PureLiteral        *PureLiteralPlan
	EndQuant           *EndQuantPlan
	FusedQuants        map[int]FusedQuant
	SplitGuards        map[int]SplitGuard
	GuaranteedMatch    []bool // GuaranteedMatch[i] is true if reaching i always reaches OpMatch
	FirstAtStart       CharFilter
	FirstAfterStart    CharFilter
	RequiredLiteral    *ReqLiteral
	Teddy              *TeddyPlan
	RequiredTeddy      *ReqTeddy
	NeedsTimeout       bool
	NeedsCanonicalize  bool
	NeedsSpaceNonASCII bool
	HasLookahead       bool
	HasRegisters       bool
	HasBacktrack       bool
}

// Analyze inspects prog and produces optimization metadata for Wasm codegen.
func Analyze(prog *Program) *Analysis {
	a := &Analysis{
		FusedQuants:  make(map[int]FusedQuant),
		SplitGuards:  make(map[int]SplitGuard),
		HasRegisters: prog.RegCount > 0,
	}

	detectUnanchored(prog, a)

	if a.Unanchored {
		a.StartAnchored = isStartAnchored(prog, a.BodyStart)
		if !a.StartAnchored {
			a.StartOnly = isGuaranteedToMatch(prog.Insts, a.BodyStart)
		}
	}

	a.PureLiteral = detectPureLiteral(prog, a)
	if a.PureLiteral != nil {
		return a
	}

	detectFusedQuants(prog, a)
	a.EndQuant = detectEndQuant(prog, a)
	detectImports(prog, a)
	detectSplitGuards(prog, a)
	detectBacktrack(prog, a)

	if a.HasBacktrack && !a.HasLookahead {
		a.GuaranteedMatch = computeGuaranteedMatch(prog.Insts)
	}

	if a.Unanchored && !a.StartAnchored && !a.StartOnly && a.EndQuant == nil {
		a.FirstAfterStart = computeFirstFilter(prog, a.BodyStart, false)
		if !a.FirstAfterStart.CanMatchEmptyMid {
			a.Teddy = findLeadingTeddy(prog, a.BodyStart)
			if a.Teddy == nil {
				rl := findRequiredLiteral(prog, a.BodyStart)
				if shouldUseRequiredLiteral(rl, &a.FirstAfterStart) {
					a.RequiredLiteral = rl
				} else {
					a.RequiredTeddy = findRequiredTeddy(prog, a)
				}
			}
		}
	} else if !a.Unanchored || a.StartAnchored || a.StartOnly {
		a.FirstAtStart = computeFirstFilter(prog, a.BodyStart, true)
	}

	return a
}

func detectUnanchored(prog *Program, a *Analysis) {
	if prog.Flags.IsSticky() || len(prog.Insts) < 4 {
		return
	}

	if prog.Insts[0].Op != OpSplitGotoFirst || prog.Insts[0].TargetIdx != 3 ||
		prog.Insts[1].Op != OpAny ||
		prog.Insts[2].Op != OpGoto || prog.Insts[2].TargetIdx != 0 {
		return
	}

	for i := 3; i < len(prog.Insts); i++ {
		if hasJumpTarget(prog.Insts[i].Op) && prog.Insts[i].TargetIdx < 3 {
			return
		}
	}

	a.Unanchored = true
	a.BodyStart = 3
}

func detectImports(prog *Program, a *Analysis) {
	if a.Unanchored && !a.StartAnchored && !a.StartOnly {
		a.NeedsTimeout = true
	}

	forwardSplits := 0

	for i := a.BodyStart; i < len(prog.Insts); i++ {
		if fq, ok := a.FusedQuants[i]; ok {
			if !fq.NoBacktrack {
				a.NeedsTimeout = true
			}

			switch fq.Matcher.Op {
			case OpCharI, OpChar32I, OpRangeI, OpRange32I:
				a.NeedsCanonicalize = true
			case OpSpace, OpNotSpace:
				a.NeedsSpaceNonASCII = true
			}

			i += fq.Span - 1

			continue
		}

		inst := prog.Insts[i]
		switch inst.Op {
		case OpGoto:
			if inst.TargetIdx <= i {
				a.NeedsTimeout = true
			}
		case OpSplitGotoFirst, OpSplitNextFirst:
			forwardSplits++
			if inst.TargetIdx <= i || forwardSplits > 4 {
				a.NeedsTimeout = true
			}
		case OpLoop, OpLoopSplitGotoFirst, OpLoopSplitNextFirst,
			OpLoopCheckAdvSplitGotoFirst, OpLoopCheckAdvSplitNextFirst:
			a.NeedsTimeout = true
		case OpLookahead, OpNegativeLookahead, OpLookaheadMatch, OpNegativeLookaheadMatch:
			a.HasLookahead = true
			a.NeedsTimeout = true
		case OpCharI, OpChar32I, OpRangeI, OpRange32I:
			a.NeedsCanonicalize = true
		case OpSpace, OpNotSpace:
			a.NeedsSpaceNonASCII = true
		}
	}
}

func isStartAnchored(prog *Program, start int) bool {
	visited := make([]bool, len(prog.Insts))

	var walk func(idx int) bool

	walk = func(idx int) bool {
		for idx >= 0 && idx < len(prog.Insts) {
			if visited[idx] {
				return false
			}

			visited[idx] = true
			inst := prog.Insts[idx]

			switch inst.Op {
			case OpLineStart:
				return true
			case OpSaveStart, OpSaveEnd, OpSaveReset, OpSetI32, OpSetCharPos:
				idx++
			case OpGoto:
				idx = inst.TargetIdx
			case OpSplitGotoFirst, OpSplitNextFirst:
				return walk(idx+1) && walk(inst.TargetIdx)
			default:
				return false
			}
		}

		return false
	}

	return walk(start)
}

func isSafeASCIILiteralChar(c uint32, icase, isUnicode bool) bool {
	if c >= 128 {
		return false
	}

	// In /iu mode, U+017F ('ſ') folds to 's' and U+212A ('K') folds to 'k'.
	// Let the general JIT handle /iu patterns containing k/s so 16-bit strings
	// match non-ASCII case fold partners with 100% parity.
	if icase && isUnicode {
		lc := c | 0x20
		if lc == 'k' || lc == 's' {
			return false
		}
	}

	return true
}

func detectPureLiteral(prog *Program, a *Analysis) *PureLiteralPlan {
	if prog.CaptureCount != 1 || prog.RegCount != 0 {
		return nil
	}

	idx := a.BodyStart
	insts := prog.Insts

	if idx >= len(insts) || insts[idx].Op != OpSaveStart || insts[idx].CapIdx != 0 {
		return nil
	}

	idx++

	var plan PureLiteralPlan

	// Optional single leading anchor.
	if idx < len(insts) {
		switch insts[idx].Op {
		case OpLineStart:
			plan.LeadLineStart = true
			idx++
		case OpWordBoundary:
			plan.LeadWordBoundary = true
			idx++
		case OpWordBoundaryI:
			plan.LeadWordBoundary = true
			plan.LeadWordBoundaryI = true
			idx++
		}
	}

	isUnicode := prog.Flags.IsUnicode()

	for idx < len(insts) {
		inst := insts[idx]
		if inst.Op == OpChar || inst.Op == OpChar32 {
			if !isSafeASCIILiteralChar(inst.Char, false, isUnicode) {
				return nil
			}

			plan.Chars = append(plan.Chars, LiteralChar{Char: inst.Char})
			idx++

			continue
		}

		if inst.Op == OpCharI || inst.Op == OpChar32I {
			if !isSafeASCIILiteralChar(inst.Char, true, isUnicode) {
				return nil
			}

			plan.Chars = append(plan.Chars, LiteralChar{Char: inst.Char, IgnoreCase: true})
			idx++

			continue
		}

		break
	}

	if len(plan.Chars) == 0 || len(plan.Chars) > 64 {
		return nil
	}

	// Optional single trailing anchor.
	if idx < len(insts) {
		switch insts[idx].Op {
		case OpWordBoundary:
			plan.TrailWordBoundary = true
			idx++
		case OpWordBoundaryI:
			plan.TrailWordBoundary = true
			plan.TrailWordBoundI = true
			idx++
		case OpLineEnd:
			plan.TrailLineEnd = true
			idx++
		}
	}

	if idx+1 >= len(insts) ||
		insts[idx].Op != OpSaveEnd || insts[idx].CapIdx != 0 ||
		insts[idx+1].Op != OpMatch {
		return nil
	}

	return &plan
}

func detectFusedQuants(prog *Program, a *Analysis) {
	insts := prog.Insts
	refCount := make([]int, len(insts))

	for i := a.BodyStart; i < len(insts); i++ {
		if hasJumpTarget(insts[i].Op) {
			refCount[insts[i].TargetIdx]++
		}
	}

	for i := a.BodyStart; i < len(insts); i++ {
		// Greedy `*`: split_next_first exit; <atomic>; goto loop
		if i+2 < len(insts) &&
			insts[i].Op == OpSplitNextFirst && insts[i].TargetIdx == i+3 &&
			insts[i+1].Op.IsAtomicChar() &&
			insts[i+2].Op == OpGoto && insts[i+2].TargetIdx == i &&
			refCount[i+1] == 0 && refCount[i+2] == 0 {
			fq := FusedQuant{
				Matcher: insts[i+1],
				ExitIdx: i + 3,
				Span:    3,
				MinOne:  false,
			}
			fq.NoBacktrack = isGuaranteedNoBacktrack(prog, fq)
			a.FusedQuants[i] = fq
			i += 2

			continue
		}

		// Greedy `+`: <atomic>; split_goto_first loop
		if i+1 < len(insts) &&
			insts[i].Op.IsAtomicChar() &&
			insts[i+1].Op == OpSplitGotoFirst && insts[i+1].TargetIdx == i &&
			refCount[i+1] == 0 {
			fq := FusedQuant{
				Matcher: insts[i],
				ExitIdx: i + 2,
				Span:    2,
				MinOne:  true,
			}
			fq.NoBacktrack = isGuaranteedNoBacktrack(prog, fq)
			a.FusedQuants[i] = fq
			i++
		}
	}
}

func isGuaranteedNoBacktrack(prog *Program, fq FusedQuant) bool {
	insts := prog.Insts
	isUnicode := prog.Flags.IsUnicode()

	if isGuaranteedToMatch(insts, fq.ExitIdx) {
		return true
	}

	// Check linear suffix after optional saves/resets/gotos.
	seenLineEnd := false
	idx := fq.ExitIdx

	for steps := 0; idx >= 0 && idx < len(insts) && steps < 32; steps++ {
		inst := insts[idx]
		switch inst.Op {
		case OpMatch:
			return true
		case OpSaveStart, OpSaveEnd, OpSaveReset:
			idx++
		case OpGoto:
			idx = inst.TargetIdx
		case OpLineEnd:
			if seenLineEnd {
				return false
			}

			seenLineEnd = true
			idx++
		case OpWordBoundary:
			if !seenLineEnd && fq.MinOne && isStrictASCIIWordMatcher(fq.Matcher, isUnicode) {
				return true
			}

			return false
		default:
			if !seenLineEnd && inst.Op.IsAtomicChar() && areAtomicCharsDisjoint(fq.Matcher, inst, isUnicode) {
				return true
			}

			// General disjoint-first-set proof across branches (e.g. `\S*` before `(\s+\S+)*\s*$`).
			if !seenLineEnd {
				return isExitFirstDisjoint(prog, fq.Matcher, fq.ExitIdx)
			}

			return false
		}
	}

	return false
}

func isExitFirstDisjoint(prog *Program, matcher Inst, exitIdx int) bool {
	isUnicode := prog.Flags.IsUnicode()

	if matcher.Op == OpNotSpace && allFirstOpsMatchKind(prog, exitIdx, OpSpace) {
		return true
	}

	if matcher.Op == OpSpace && allFirstOpsMatchKind(prog, exitIdx, OpNotSpace) {
		return true
	}

	ef := computeFirstFilter(prog, exitIdx, true)
	if ef.CanMatchEmptyMid {
		return false
	}

	fa := atomicCharFilter(matcher, isUnicode)
	if fa.MatchNonLatin1 && ef.MatchNonLatin1 {
		return false
	}

	return (fa.ASCIILo&ef.ASCIILo) == 0 &&
		(fa.ASCIIHi&ef.ASCIIHi) == 0 &&
		(fa.Latin1Lo&ef.Latin1Lo) == 0 &&
		(fa.Latin1Hi&ef.Latin1Hi) == 0
}

// allFirstOpsMatchKind returns true if every reachable execution path from
// start either hits OpLineEnd or first consumes an instruction with op == wantOp.
func allFirstOpsMatchKind(prog *Program, start int, wantOp Opcode) bool {
	visited := make([]bool, len(prog.Insts))

	var walk func(idx int) bool

	walk = func(idx int) bool {
		for idx >= 0 && idx < len(prog.Insts) {
			if visited[idx] {
				return true
			}

			visited[idx] = true
			inst := prog.Insts[idx]

			switch inst.Op {
			case wantOp, OpLineEnd:
				return true
			case OpSaveStart, OpSaveEnd, OpSaveReset, OpSetI32, OpSetCharPos, OpCheckAdvance:
				idx++
			case OpGoto, OpLookahead, OpNegativeLookahead:
				idx = inst.TargetIdx
			case OpSplitNextFirst, OpSplitGotoFirst:
				return walk(idx+1) && walk(inst.TargetIdx)
			default:
				return false
			}
		}

		return false
	}

	return walk(start)
}

func isGuaranteedToMatch(insts []Inst, start int) bool {
	visited := make([]bool, len(insts))

	var walk func(idx int) bool

	walk = func(idx int) bool {
		for idx >= 0 && idx < len(insts) {
			if visited[idx] {
				return false
			}

			visited[idx] = true
			inst := insts[idx]

			switch inst.Op {
			case OpMatch:
				return true
			case OpSaveStart, OpSaveEnd, OpSaveReset:
				idx++
			case OpGoto:
				idx = inst.TargetIdx
			case OpSplitNextFirst, OpSplitGotoFirst:
				return walk(idx+1) || walk(inst.TargetIdx)
			default:
				return false
			}
		}

		return false
	}

	return walk(start)
}

func atomicCharFilter(inst Inst, isUnicode bool) CharFilter {
	var f CharFilter

	switch inst.Op {
	case OpChar, OpChar32:
		f.addByte(inst.Char)
	case OpCharI, OpChar32I:
		f.addCharICase(inst.Char, isUnicode)
	case OpDot:
		f.addDot()
	case OpAny:
		f.addAny()
	case OpSpace:
		f.addSpace()
	case OpNotSpace:
		f.addNotSpace()
	case OpRange, OpRange32:
		f.addRanges(inst.Ranges, false, isUnicode)
	case OpRangeI, OpRange32I:
		f.addRanges(inst.Ranges, true, isUnicode)
	default:
		f.addAny()
	}

	return f
}

func areAtomicCharsDisjoint(a, b Inst, isUnicode bool) bool {
	if (a.Op == OpSpace && b.Op == OpNotSpace) || (a.Op == OpNotSpace && b.Op == OpSpace) {
		return true
	}

	fa := atomicCharFilter(a, isUnicode)
	fb := atomicCharFilter(b, isUnicode)

	if fa.MatchNonLatin1 && fb.MatchNonLatin1 {
		return false
	}

	return (fa.ASCIILo&fb.ASCIILo) == 0 &&
		(fa.ASCIIHi&fb.ASCIIHi) == 0 &&
		(fa.Latin1Lo&fb.Latin1Lo) == 0 &&
		(fa.Latin1Hi&fb.Latin1Hi) == 0
}

func isStrictASCIIWordMatcher(inst Inst, isUnicode bool) bool {
	f := atomicCharFilter(inst, isUnicode)

	return !f.MatchNonLatin1 &&
		f.Latin1Lo == 0 &&
		f.Latin1Hi == 0 &&
		(f.ASCIILo&^wordMaskLo) == 0 &&
		(f.ASCIIHi&^wordMaskHi) == 0
}

func detectSplitGuards(prog *Program, a *Analysis) {
	insts := prog.Insts

	for i := a.BodyStart; i < len(insts); i++ {
		if fq, ok := a.FusedQuants[i]; ok {
			i += fq.Span - 1

			continue
		}

		inst := insts[i]
		if inst.Op != OpSplitNextFirst && inst.Op != OpSplitGotoFirst {
			continue
		}

		firstIdx := i + 1
		if inst.Op == OpSplitGotoFirst {
			firstIdx = inst.TargetIdx
		}

		if guard := findLeadingGuard(insts, firstIdx); guard.Kind != GuardNone {
			a.SplitGuards[i] = guard
		}
	}
}

func computeGuaranteedMatch(insts []Inst) []bool {
	res := make([]bool, len(insts))

	for i := range insts {
		if insts[i].Op == OpSaveStart || insts[i].Op == OpSaveEnd || insts[i].Op == OpSaveReset {
			res[i] = isGuaranteedToMatch(insts, i)
		}
	}

	return res
}

func findLeadingGuard(insts []Inst, start int) SplitGuard {
	idx := start

	for steps := 0; idx >= 0 && idx < len(insts) && steps < 16; steps++ {
		inst := insts[idx]
		switch inst.Op {
		case OpSaveStart, OpSaveEnd, OpSaveReset:
			idx++
		case OpLineStart:
			return SplitGuard{Kind: GuardLineStart, NoBacktrack: isGuaranteedToMatch(insts, idx+1)}
		case OpLineEnd:
			return SplitGuard{Kind: GuardLineEnd, NoBacktrack: isGuaranteedToMatch(insts, idx+1)}
		case OpChar, OpChar32, OpSpace, OpNotSpace, OpDot, OpAny, OpRange, OpRange32:
			return SplitGuard{
				Kind:        GuardAtomicChar,
				Matcher:     inst,
				NoBacktrack: isGuaranteedToMatch(insts, idx+1),
			}
		default:
			return SplitGuard{}
		}
	}

	return SplitGuard{}
}

func detectBacktrack(prog *Program, a *Analysis) {
	insts := prog.Insts

	for i := a.BodyStart; i < len(insts); i++ {
		if fq, ok := a.FusedQuants[i]; ok {
			if !fq.NoBacktrack {
				a.HasBacktrack = true
			}

			i += fq.Span - 1

			continue
		}

		switch insts[i].Op {
		case OpSplitGotoFirst, OpSplitNextFirst:
			if guard, ok := a.SplitGuards[i]; ok && guard.NoBacktrack {
				continue
			}

			a.HasBacktrack = true
		case OpLoopSplitGotoFirst, OpLoopSplitNextFirst,
			OpLoopCheckAdvSplitGotoFirst, OpLoopCheckAdvSplitNextFirst,
			OpLookahead, OpNegativeLookahead:
			a.HasBacktrack = true
		}
	}
}

func (f *CharFilter) addByte(b uint32) {
	switch {
	case b < 64:
		f.ASCIILo |= 1 << b
	case b < 128:
		f.ASCIIHi |= 1 << (b - 64)
	case b < 192:
		f.Latin1Lo |= 1 << (b - 128)
	case b < 256:
		f.Latin1Hi |= 1 << (b - 192)
	default:
		f.MatchNonLatin1 = true
	}
}

func (f *CharFilter) addCharICase(c uint32, isUnicode bool) {
	if c < 128 {
		f.addByte(c)

		if c >= 'A' && c <= 'Z' {
			f.addByte(c + 32)
		} else if c >= 'a' && c <= 'z' {
			f.addByte(c - 32)
		}

		if isUnicode {
			lc := c | 0x20
			if lc == 'k' || lc == 's' {
				f.MatchNonLatin1 = true
			}
		}

		return
	}

	// Non-ASCII canonicalized targets can match other non-ASCII bytes or >255,
	// never ASCII 0..127.
	f.Latin1Lo = ^uint64(0)
	f.Latin1Hi = ^uint64(0)
	f.MatchNonLatin1 = true
}

func (f *CharFilter) addSpace() {
	for _, b := range []uint32{9, 10, 11, 12, 13, 32, 160} {
		f.addByte(b)
	}

	f.MatchNonLatin1 = true
}

func (f *CharFilter) addNotSpace() {
	var sp CharFilter
	sp.addSpace()
	f.ASCIILo |= ^sp.ASCIILo
	f.ASCIIHi |= ^sp.ASCIIHi
	f.Latin1Lo |= ^sp.Latin1Lo
	f.Latin1Hi |= ^sp.Latin1Hi
	f.MatchNonLatin1 = true
}

func (f *CharFilter) addRanges(ranges []CharRange, icase, isUnicode bool) {
	if !icase {
		for _, r := range ranges {
			hi := r.Hi
			if hi >= 256 {
				f.MatchNonLatin1 = true
				hi = 255
			}

			for c := r.Lo; c <= hi; c++ {
				f.addByte(c)
			}
		}

		return
	}

	for _, r := range ranges {
		if r.Hi >= 128 {
			f.Latin1Lo = ^uint64(0)
			f.Latin1Hi = ^uint64(0)
			f.MatchNonLatin1 = true
		}

		hi := min(r.Hi, 127)
		for c := r.Lo; c <= hi; c++ {
			f.addCharICase(c, isUnicode)
		}
	}
}

func (f *CharFilter) addDot() {
	f.ASCIILo |= ^((uint64(1) << '\n') | (uint64(1) << '\r'))
	f.ASCIIHi = ^uint64(0)
	f.Latin1Lo = ^uint64(0)
	f.Latin1Hi = ^uint64(0)
	f.MatchNonLatin1 = true
}

func (f *CharFilter) addAny() {
	f.ASCIILo = ^uint64(0)
	f.ASCIIHi = ^uint64(0)
	f.Latin1Lo = ^uint64(0)
	f.Latin1Hi = ^uint64(0)
	f.MatchNonLatin1 = true
}

func computeFirstFilter(prog *Program, start int, allowLineStart bool) CharFilter {
	f := CharFilter{SingleByte: -1, CaseFoldASCII: -1}
	visited := make([]bool, len(prog.Insts))
	isUnicode := prog.Flags.IsUnicode()

	var walk func(idx int)

	walk = func(idx int) {
		for idx >= 0 && idx < len(prog.Insts) {
			if visited[idx] {
				return
			}

			visited[idx] = true
			inst := prog.Insts[idx]

			next, cont := stepFirstFilter(&f, inst, isUnicode, allowLineStart, walk)
			if !cont {
				return
			}

			if next >= 0 {
				idx = next
			} else {
				idx++
			}
		}
	}

	walk(start)

	if f.CanMatchEmptyMid {
		return f
	}

	asciiCount := bits.OnesCount64(f.ASCIILo) + bits.OnesCount64(f.ASCIIHi)
	latinCount := bits.OnesCount64(f.Latin1Lo) + bits.OnesCount64(f.Latin1Hi)

	// Selective if at least ~25% of ASCII bytes are rejected.
	if asciiCount < 96 {
		f.Usable = true
	}

	if !f.MatchNonLatin1 && asciiCount+latinCount == 1 {
		f.SingleByte = findOnlyByte(&f)
	} else if !f.MatchNonLatin1 && latinCount == 0 && asciiCount == 2 {
		f.CaseFoldASCII = findASCIIFoldPair(&f)
	}

	return f
}

func stepFirstFilter(f *CharFilter, inst Inst, isUnicode, allowLineStart bool, walk func(int)) (int, bool) {
	switch inst.Op {
	case OpLineStart:
		if allowLineStart {
			return -1, true
		}

		return 0, false
	case OpLineEnd:
		f.CanMatchOnlyAtEnd = true

		return 0, false
	case OpLineEndM:
		f.addByte('\n')
		f.addByte('\r')
		f.MatchNonLatin1 = true
		f.CanMatchOnlyAtEnd = true

		return 0, false
	case OpMatch:
		f.CanMatchEmptyMid = true

		return 0, false
	case OpSaveStart, OpSaveEnd, OpSaveReset, OpSetI32, OpSetCharPos,
		OpCheckAdvance, OpLineStartM,
		OpWordBoundary, OpWordBoundaryI, OpNotWordBoundary, OpNotWordBoundaryI:
		return -1, true
	case OpGoto, OpLookahead, OpNegativeLookahead:
		return inst.TargetIdx, true
	case OpSplitGotoFirst, OpSplitNextFirst:
		walk(inst.TargetIdx)

		return -1, true
	case OpChar, OpChar32:
		f.addByte(inst.Char)

		return 0, false
	case OpCharI, OpChar32I:
		f.addCharICase(inst.Char, isUnicode)

		return 0, false
	case OpDot:
		f.addDot()

		return 0, false
	case OpAny:
		f.addAny()

		return 0, false
	case OpSpace:
		f.addSpace()

		return 0, false
	case OpNotSpace:
		f.addNotSpace()

		return 0, false
	case OpRange, OpRange32:
		f.addRanges(inst.Ranges, false, isUnicode)

		return 0, false
	case OpRangeI, OpRange32I:
		f.addRanges(inst.Ranges, true, isUnicode)

		return 0, false
	default:
		f.CanMatchEmptyMid = true

		return 0, false
	}
}

func findOnlyByte(f *CharFilter) int {
	switch {
	case f.ASCIILo != 0:
		return bits.TrailingZeros64(f.ASCIILo)
	case f.ASCIIHi != 0:
		return 64 + bits.TrailingZeros64(f.ASCIIHi)
	case f.Latin1Lo != 0:
		return 128 + bits.TrailingZeros64(f.Latin1Lo)
	case f.Latin1Hi != 0:
		return 192 + bits.TrailingZeros64(f.Latin1Hi)
	default:
		return -1
	}
}

func findASCIIFoldPair(f *CharFilter) int {
	if f.ASCIILo != 0 {
		return -1
	}

	lo := bits.TrailingZeros64(f.ASCIIHi)
	rem := f.ASCIIHi &^ (1 << lo)
	hi := bits.TrailingZeros64(rem)
	c1, c2 := 64+lo, 64+hi

	if c1 >= 'A' && c1 <= 'Z' && c2 == c1+32 {
		return c2
	}

	return -1
}

// findRequiredLiteral looks for an ASCII literal of length >= 2 (or a single
// required ASCII char at offset >= 1) that must appear at a small bounded
// character offset [minOff, maxOff] from match start (for example
// `/(^|[^\\])"\/Qngr\(/` or `/[^+>~] [^+>~]/`).
func findRequiredLiteral(prog *Program, start int) *ReqLiteral {
	insts := prog.Insts
	isUnicode := prog.Flags.IsUnicode()

	idx := start
	minOff, maxOff := 0, 0

	var singleFallback *ReqLiteral

	for steps := 0; steps < 32 && idx < len(insts); steps++ {
		// Prefer a literal of length >= 2.
		if lit := extractASCIILiteralAt(insts, idx, isUnicode); len(lit) >= 2 {
			return &ReqLiteral{MinOff: minOff, MaxOff: maxOff, Chars: lit}
		} else if len(lit) == 1 && minOff >= 1 && singleFallback == nil {
			singleFallback = &ReqLiteral{MinOff: minOff, MaxOff: maxOff, Chars: lit}
		}

		inst := insts[idx]
		switch {
		case inst.Op == OpSaveStart || inst.Op == OpSaveEnd || inst.Op == OpSaveReset ||
			inst.Op == OpLineStart || inst.Op == OpLineStartM ||
			inst.Op == OpWordBoundary || inst.Op == OpWordBoundaryI ||
			inst.Op == OpNotWordBoundary || inst.Op == OpNotWordBoundaryI:
			idx++
		case inst.Op == OpGoto:
			idx = inst.TargetIdx
		case inst.Op.IsAtomicChar():
			minOff++
			maxOff++
			idx++
		case inst.Op == OpSplitNextFirst || inst.Op == OpSplitGotoFirst:
			joinIdx, bMin, bMax, ok := measureSimpleSplit(insts, idx)
			if !ok {
				return nil
			}

			minOff += bMin
			maxOff += bMax
			idx = joinIdx
		default:
			return nil
		}

		if maxOff > 4 {
			return singleFallback
		}
	}

	return singleFallback
}

func isZeroWidthAnchorOrSave(op Opcode) bool {
	switch op {
	case OpSaveStart, OpSaveEnd, OpSaveReset,
		OpLineStart, OpLineStartM, OpLineEnd, OpLineEndM,
		OpWordBoundary, OpWordBoundaryI, OpNotWordBoundary, OpNotWordBoundaryI:
		return true
	default:
		return false
	}
}

func countLinearChars(insts []Inst, from, to int) (int, bool) {
	chars := 0

	for i := from; i < to; i++ {
		op := insts[i].Op
		switch {
		case isZeroWidthAnchorOrSave(op):
		case op.IsAtomicChar():
			chars++
		default:
			return 0, false
		}
	}

	return chars, true
}

// measureSimpleSplit checks for a diamond alternation `(A|B)` that reconverges
// at a single join instruction without nested splits or loops.
func measureSimpleSplit(insts []Inst, splitIdx int) (joinIdx, minChars, maxChars int, ok bool) {
	b2Start := insts[splitIdx].TargetIdx
	if b2Start <= splitIdx+1 || b2Start >= len(insts) {
		return 0, 0, 0, false
	}

	gotoIdx := b2Start - 1
	if insts[gotoIdx].Op != OpGoto {
		return 0, 0, 0, false
	}

	join := insts[gotoIdx].TargetIdx
	if join < b2Start || join >= len(insts) {
		return 0, 0, 0, false
	}

	b1Chars, ok1 := countLinearChars(insts, splitIdx+1, gotoIdx)
	if !ok1 {
		return 0, 0, 0, false
	}

	b2Chars, ok2 := countLinearChars(insts, b2Start, join)
	if !ok2 {
		return 0, 0, 0, false
	}

	return join, min(b1Chars, b2Chars), max(b1Chars, b2Chars), true
}

func extractASCIILiteralAt(insts []Inst, idx int, isUnicode bool) []LiteralChar {
	var chars []LiteralChar

	for idx < len(insts) && len(chars) < 16 {
		inst := insts[idx]
		if inst.Op == OpChar || inst.Op == OpChar32 {
			if !isSafeASCIILiteralChar(inst.Char, false, isUnicode) {
				break
			}

			chars = append(chars, LiteralChar{Char: inst.Char})
			idx++

			continue
		}

		if inst.Op == OpCharI || inst.Op == OpChar32I {
			if !isSafeASCIILiteralChar(inst.Char, true, isUnicode) {
				break
			}

			chars = append(chars, LiteralChar{Char: inst.Char, IgnoreCase: true})
			idx++

			continue
		}

		break
	}

	return chars
}

func shouldUseRequiredLiteral(rl *ReqLiteral, first *CharFilter) bool {
	if rl == nil {
		return false
	}

	if !first.Usable {
		return true
	}

	// Exact-start multi-byte literal (e.g. /Fnsnev\/(\d+\.\d+)/) beats 1-byte
	// FirstAfterStart because dual-offset SIMD filters on two distinct positions.
	if len(rl.Chars) >= 2 && rl.MinOff == 0 && rl.MaxOff == 0 {
		return true
	}

	// A bounded-offset literal of length >= 3 (e.g. /(^|\s)lhv-h(\s|$)/) beats
	// a broad multi-byte FirstAfterStart filter such as \s.
	if len(rl.Chars) >= 3 && rl.MaxOff <= 2 && first.SingleByte < 0 && first.CaseFoldASCII < 0 {
		return true
	}

	return false
}

const (
	maxTeddyPrefixes = 16
	maxTeddyVisits   = 128
)

type teddyPair struct {
	c0, c1 LiteralChar
}

type teddyPairKey struct {
	b0, b1 byte
	i0, i1 bool
}

func makeTeddyPairKey(c0, c1 LiteralChar) teddyPairKey {
	k := teddyPairKey{
		b0: byte(c0.Char),
		b1: byte(c1.Char),
		i0: isASCIIICaseLetter(c0),
		i1: isASCIIICaseLetter(c1),
	}
	if k.i0 {
		k.b0 |= 0x20
	}

	if k.i1 {
		k.b1 |= 0x20
	}

	return k
}

type teddyCollector struct {
	insts        []Inst
	isUnicode    bool
	seenPairs    map[teddyPairKey]struct{}
	pairs        []teddyPair
	active0      []bool
	active1      []bool
	sawLineStart bool
	minLen       int
	visits       int
}

func (tc *teddyCollector) recordPair(c0, c1 LiteralChar, nextIdx int) bool {
	key := makeTeddyPairKey(c0, c1)
	if _, exists := tc.seenPairs[key]; !exists {
		if len(tc.pairs) >= maxTeddyPrefixes {
			return false
		}

		tc.seenPairs[key] = struct{}{}
		tc.pairs = append(tc.pairs, teddyPair{c0: c0, c1: c1})
	}

	armLen := 2 + countExtraASCIILiterals(tc.insts, nextIdx, tc.isUnicode)
	if armLen < tc.minLen {
		tc.minLen = armLen
	}

	return true
}

func (tc *teddyCollector) walk(idx int, hasC0 bool, c0 LiteralChar) bool {
	if idx < 0 || idx >= len(tc.insts) {
		return false
	}

	tc.visits++
	if tc.visits > maxTeddyVisits {
		return false
	}

	active := tc.active0
	if hasC0 {
		active = tc.active1
	}

	if active[idx] {
		return false
	}

	active[idx] = true
	defer func() { active[idx] = false }()

	inst := tc.insts[idx]
	switch inst.Op {
	case OpLineStart:
		if !hasC0 {
			tc.sawLineStart = true
		}

		return true

	case OpSaveStart, OpSaveEnd, OpSaveReset, OpSetI32, OpSetCharPos,
		OpCheckAdvance, OpLineStartM,
		OpWordBoundary, OpWordBoundaryI, OpNotWordBoundary, OpNotWordBoundaryI:
		return tc.walk(idx+1, hasC0, c0)

	case OpGoto, OpLookahead, OpNegativeLookahead:
		return tc.walk(inst.TargetIdx, hasC0, c0)

	case OpSplitGotoFirst, OpSplitNextFirst:
		return tc.walk(idx+1, hasC0, c0) && tc.walk(inst.TargetIdx, hasC0, c0)

	case OpChar, OpChar32, OpCharI, OpChar32I:
		icase := inst.Op == OpCharI || inst.Op == OpChar32I
		if !isSafeASCIILiteralChar(inst.Char, icase, tc.isUnicode) {
			return false
		}

		lc := LiteralChar{Char: inst.Char, IgnoreCase: icase}
		if !hasC0 {
			return tc.walk(idx+1, true, lc)
		}

		return tc.recordPair(c0, lc, idx+1)

	default:
		return false
	}
}

// findLeadingTeddy extracts a 2-byte Teddy SIMD128 (i8x16.swizzle) prefix
// prefilter when every non-`^` branch of prog starts with >= 2 safe ASCII
// literal bytes and there are 2..maxTeddyPrefixes distinct 2-byte prefixes.
func findLeadingTeddy(prog *Program, start int) *TeddyPlan {
	tc := teddyCollector{
		insts:     prog.Insts,
		isUnicode: prog.Flags.IsUnicode(),
		seenPairs: make(map[teddyPairKey]struct{}),
		pairs:     make([]teddyPair, 0, maxTeddyPrefixes),
		active0:   make([]bool, len(prog.Insts)),
		active1:   make([]bool, len(prog.Insts)),
		minLen:    64,
	}

	if !tc.walk(start, false, LiteralChar{}) || len(tc.pairs) < 2 || tc.minLen < 2 {
		return nil
	}

	return buildTeddyPlan(tc.pairs, tc.minLen, !tc.sawLineStart)
}

func buildTeddyPlan(pairs []teddyPair, minLen int, validAtStart bool) *TeddyPlan {
	plan := &TeddyPlan{
		ValidAtStart: validAtStart,
		MinLen:       minLen,
		ArmCount:     len(pairs),
		FirstByte:    CharFilter{SingleByte: -1, CaseFoldASCII: -1},
	}

	addByte := func(loTbl, hiTbl *[16]byte, lc LiteralChar, bit byte) {
		if isASCIIICaseLetter(lc) {
			lo := byte(lc.Char | 0x20)
			up := byte(lc.Char &^ 0x20)
			loTbl[lo&0x0f] |= bit
			hiTbl[lo>>4] |= bit
			hiTbl[up>>4] |= bit

			return
		}

		b := byte(lc.Char)
		loTbl[b&0x0f] |= bit
		hiTbl[b>>4] |= bit
	}

	for i, p := range pairs {
		bit := byte(1 << (uint(i) % 8))
		addByte(&plan.Lo0, &plan.Hi0, p.c0, bit)
		addByte(&plan.Lo1, &plan.Hi1, p.c1, bit)

		if isASCIIICaseLetter(p.c0) {
			plan.FirstByte.addByte(p.c0.Char | 0x20)
			plan.FirstByte.addByte(p.c0.Char &^ 0x20)
		} else {
			plan.FirstByte.addByte(p.c0.Char)
		}
	}

	asciiCount := bits.OnesCount64(plan.FirstByte.ASCIILo) + bits.OnesCount64(plan.FirstByte.ASCIIHi)
	if asciiCount < 96 {
		plan.FirstByte.Usable = true
	}

	switch asciiCount {
	case 1:
		plan.FirstByte.SingleByte = findOnlyByte(&plan.FirstByte)
	case 2:
		plan.FirstByte.CaseFoldASCII = findASCIIFoldPair(&plan.FirstByte)
	}

	return plan
}

// findRequiredTeddy searches past straight-line prefixes and fused quantifiers
// for a required finite multi-literal alternation (e.g.
// `/\?[\w\W]*(sevraqvq|punaaryvq|tebhcvq)=/i` or `/.+(?:ei|vg|en|vr)/`).
func findRequiredTeddy(prog *Program, a *Analysis) *ReqTeddy {
	insts := prog.Insts
	idx := a.BodyStart
	minOff := 0

	for steps := 0; steps < 32 && idx >= 0 && idx < len(insts); steps++ {
		if fq, ok := a.FusedQuants[idx]; ok {
			if fq.MinOne {
				minOff++
			}

			idx = fq.ExitIdx

			continue
		}

		inst := insts[idx]
		switch {
		case inst.Op == OpSaveStart || inst.Op == OpSaveEnd || inst.Op == OpSaveReset ||
			inst.Op == OpLineStart || inst.Op == OpLineStartM ||
			inst.Op == OpWordBoundary || inst.Op == OpWordBoundaryI ||
			inst.Op == OpNotWordBoundary || inst.Op == OpNotWordBoundaryI ||
			inst.Op == OpSetI32 || inst.Op == OpSetCharPos || inst.Op == OpCheckAdvance:
			idx++
		case inst.Op == OpGoto:
			idx = inst.TargetIdx
		case inst.Op.IsAtomicChar():
			minOff++
			idx++
		case inst.Op == OpSplitNextFirst || inst.Op == OpSplitGotoFirst:
			if teddy := findLeadingTeddy(prog, idx); teddy != nil && teddy.ValidAtStart {
				return &ReqTeddy{MinOff: minOff, Plan: teddy}
			}

			joinIdx, bMin, _, ok := measureSimpleSplit(insts, idx)
			if !ok {
				return nil
			}

			minOff += bMin
			idx = joinIdx
		default:
			return nil
		}
	}

	return nil
}

func countExtraASCIILiterals(insts []Inst, idx int, isUnicode bool) int {
	extra := 0

	for steps := 0; steps < 16 && extra < 14 && idx >= 0 && idx < len(insts); steps++ {
		inst := insts[idx]
		switch inst.Op {
		case OpSaveStart, OpSaveEnd, OpSaveReset:
			idx++
		case OpGoto:
			idx = inst.TargetIdx
		case OpChar, OpChar32:
			if !isSafeASCIILiteralChar(inst.Char, false, isUnicode) {
				return extra
			}

			extra++
			idx++
		case OpCharI, OpChar32I:
			if !isSafeASCIILiteralChar(inst.Char, true, isUnicode) {
				return extra
			}

			extra++
			idx++
		default:
			return extra
		}
	}

	return extra
}

// detectEndQuant recognizes unanchored patterns whose only matches after cbuf
// (or after a leading `^` arm fails) are a greedy single-char quantifier
// anchored to `$`: `<atomic>[*+]$` or `^<lead>|<atomic>[*+]$` (e.g.
// `/^\s*|\s*$/g`, `/^[\s\xa0]+|[\s\xa0]+$/g`, `/^\s+|\s+$/g`).
func detectEndQuant(prog *Program, a *Analysis) *EndQuantPlan {
	if !a.Unanchored || a.StartAnchored || a.StartOnly || prog.CaptureCount != 1 || prog.RegCount != 0 {
		return nil
	}

	insts := prog.Insts
	if a.BodyStart+1 >= len(insts) || insts[a.BodyStart].Op != OpSaveStart || insts[a.BodyStart].CapIdx != 0 {
		return nil
	}

	followGoto := func(idx int) int {
		for steps := 0; steps < 8 && idx >= 0 && idx < len(insts) && insts[idx].Op == OpGoto; steps++ {
			idx = insts[idx].TargetIdx
		}

		return idx
	}

	matchTrailingQuant := func(startIdx int) (FusedQuant, bool) {
		idx := followGoto(startIdx)

		fq, ok := a.FusedQuants[idx]
		if !ok {
			return FusedQuant{}, false
		}

		idx = followGoto(fq.ExitIdx)
		if idx < 0 || idx >= len(insts) || insts[idx].Op != OpLineEnd {
			return FusedQuant{}, false
		}

		idx = followGoto(idx + 1)
		if idx < 0 || idx >= len(insts) || insts[idx].Op != OpSaveEnd || insts[idx].CapIdx != 0 {
			return FusedQuant{}, false
		}

		idx = followGoto(idx + 1)
		if idx < 0 || idx >= len(insts) || insts[idx].Op != OpMatch {
			return FusedQuant{}, false
		}

		return fq, true
	}

	idx := a.BodyStart + 1
	if fq, ok := matchTrailingQuant(idx); ok {
		return &EndQuantPlan{
			HasLeadArm: false,
			Matcher:    fq.Matcher,
			MinOne:     fq.MinOne,
		}
	}

	inst := insts[idx]
	if inst.Op != OpSplitNextFirst && inst.Op != OpSplitGotoFirst {
		return nil
	}

	arm1, arm2 := idx+1, inst.TargetIdx
	if inst.Op == OpSplitGotoFirst {
		arm1, arm2 = inst.TargetIdx, idx+1
	}

	if !isStartAnchored(prog, arm1) {
		return nil
	}

	fq, ok := matchTrailingQuant(arm2)
	if !ok {
		return nil
	}

	return &EndQuantPlan{
		HasLeadArm: true,
		Matcher:    fq.Matcher,
		MinOne:     fq.MinOne,
	}
}
