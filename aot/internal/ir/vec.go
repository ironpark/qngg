package ir

import (
	"math"
	"math/bits"
)

// VecKind selects the WebAssembly SIMD128 lane type and width of a vectorized loop.
type VecKind uint8

const (
	VecNone  VecKind = iota
	VecF64x2         // 2 x f64 lanes (also handles Float32Array via exact f64 promote/demote)
	VecF32x4         // 4 x f32 lanes (only when mathematically 0-ULP identical to JS f64->f32)
	VecI32x4         // 4 x i32 lanes (elementwise Int32/Uint32 and exact i32 reductions)
	VecI16x8         // 8 x i16 lanes (elementwise Int16/Uint16)
	VecI8x16         // 16 x i8 lanes (elementwise Int8/Uint8, or Uint8Clamped copy/fill/sat)
)

// Lanes returns the number of elements processed per 128-bit vector iteration.
func (k VecKind) Lanes() int {
	switch k {
	case VecF64x2:
		return 2
	case VecF32x4, VecI32x4:
		return 4
	case VecI16x8:
		return 8
	case VecI8x16:
		return 16
	default:
		return 0
	}
}

// String returns a human-readable name for k.
func (k VecKind) String() string {
	switch k {
	case VecF64x2:
		return "f64x2"
	case VecF32x4:
		return "f32x4"
	case VecI32x4:
		return "i32x4"
	case VecI16x8:
		return "i16x8"
	case VecI8x16:
		return "i8x16"
	default:
		return "none"
	}
}

// VecRedOp is an exact, associative 32-bit integer reduction operator.
type VecRedOp uint8

const (
	VecRedNone VecRedOp = iota
	VecRedAdd           // acc = (acc + x) | 0  or  (acc + x) >>> 0
	VecRedSub           // acc = (acc - x) | 0  or  (acc - x) >>> 0
	VecRedAnd           // acc = acc & x
	VecRedOr            // acc = acc | x
	VecRedXor           // acc = acc ^ x
)

// VecReduction describes one exact integer reduction phi of a vectorized loop.
type VecReduction struct {
	Phi          *Value   // header OpPhi carrying the accumulator
	Next         *Value   // latch value feeding Phi
	Op           VecRedOp // reduction operator
	Operand      *Value   // per-lane expression combined with Phi
	Unsigned     bool     // true for >>> 0 (final scalar conversion is f64.convert_i32_u)
	NeedIntGuard bool     // true for Add/Sub (initial accumulator must be an exact int32/uint32)
}

// VecAccess describes one array load or store inside a vectorized loop body.
type VecAccess struct {
	Inst    *Value // OpArrayLoad or OpArrayStore
	Array   *Value // loop-invariant KindArray value
	Offset  int32  // constant element offset relative to IV (e.g. -1, 0, +1)
	IsStore bool
}

// VecArrayBound summarizes all accesses to one distinct loop-invariant array
// value inside the loop, for runtime bounds and aliasing guards.
type VecArrayBound struct {
	Array    *Value
	MinOff   int32
	MaxOff   int32
	HasLoad  bool
	HasStore bool
	SameOff  bool // true iff every access to Array uses the exact same Offset
}

// VecScalarGuard names a loop-invariant scalar Value that must be checked at
// runtime to hold an exact int32 (or uint32 when Unsigned is true) before
// entering the vectorized loop.
type VecScalarGuard struct {
	Value    *Value
	Unsigned bool
}

// VecAliasCheck requires that stored array A and accessed array B have no
// loop-carried memory overlap.
type VecAliasCheck struct {
	A          *Value // stored array
	B          *Value // other array (read or written)
	AllowEqual bool   // true iff ptr(A) == ptr(B) is safe (same Elem, both SameOff, same Offset)
}

// VecPlan describes a vectorizable natural loop in a Func.
type VecPlan struct {
	Loop   *Loop
	Header int
	Body   int
	Exit   int

	Kind VecKind

	IVPhi     *Value
	IVNext    *Value
	IVAsValue bool // IVPhi is used as a data value (not only index/bound/IVNext)

	Limit       *Value
	Strict      bool     // true: iv < limit; false: iv <= limit
	HeaderExprs []*Value // subset of Header.Insts needed to evaluate Limit, in order

	Accesses    []VecAccess
	AccessByID  map[int]VecAccess // by OpArrayLoad / OpArrayStore Value.ID
	Arrays      []VecArrayBound
	Reductions  []VecReduction
	IntGuards   []VecScalarGuard
	AliasChecks []VecAliasCheck

	// ClampedSat marks OpAdd / OpSub values in a Uint8ClampedArray loop that
	// lower to i8x16.add_sat_u / i8x16.sub_sat_u.
	ClampedSat map[int]bool

	// SkipInst marks Body instructions that should not be emitted as vector
	// compute nodes (constants, index-only arithmetic, IVNext, and reduction
	// wrapper ops).
	SkipInst map[int]bool
}

const (
	// maxVecOffset caps constant index offsets (e.g. a[i-1], a[i+1]) so
	// offset arithmetic never approaches int32 limits.
	maxVecOffset = 1024
	// maxVecExactBits is the conservative bit-width ceiling for integer SIMD
	// expressions so every intermediate JS f64 value is an exact integer
	// (|v| <= 2^52 < 2^53).
	maxVecExactBits = 52
)

// AnalyzeVectorLoops analyzes every innermost natural loop in f and returns a
// map from loop header block ID to its VecPlan. Only loops whose SIMD128
// execution is guaranteed 0-ULP bit-identical to scalar QuickJS-NG semantics
// are returned.
func AnalyzeVectorLoops(f *Func, _ *DomTree, forest *LoopForest) map[int]*VecPlan {
	if f == nil || forest == nil || len(forest.Loops) == 0 {
		return nil
	}

	// Mark loops that enclose another loop; only innermost loops vectorize.
	hasInner := make(map[*Loop]bool)

	for _, l := range forest.Loops {
		if l.Parent != nil {
			hasInner[l.Parent] = true
		}
	}

	var plans map[int]*VecPlan

	for _, l := range forest.Loops {
		if hasInner[l] {
			continue
		}

		p := analyzeVectorLoop(f, l)
		if p == nil {
			continue
		}

		if plans == nil {
			plans = make(map[int]*VecPlan)
		}

		plans[l.Header] = p
	}

	return plans
}

type loopShape struct {
	h        *Block
	b        *Block
	exitID   int
	bodyArm  int
	latchPos int
}

// matchCanonicalLoop checks that l is a 2-block loop: Header -> Body -> Header, Header -> Exit.
func matchCanonicalLoop(f *Func, l *Loop) (loopShape, bool) {
	if len(l.Blocks) != 2 || len(l.Latches) != 1 {
		return loopShape{}, false
	}

	hID := l.Header
	bID := l.Latches[0]

	if bID == hID {
		return loopShape{}, false
	}

	h := f.Blocks[hID]
	b := f.Blocks[bID]

	if len(b.Preds) != 1 || b.Preds[0].ID != hID || len(b.Phis) != 0 {
		return loopShape{}, false
	}

	if b.Term.Kind != TermJump || len(b.Succs) != 1 || b.Succs[0].ID != hID {
		return loopShape{}, false
	}

	if h.Term.Kind != TermBranch || len(h.Succs) != 2 {
		return loopShape{}, false
	}

	var bodyArm, exitID int

	switch {
	case h.Succs[0].ID == bID && h.Succs[1].ID != hID && h.Succs[1].ID != bID:
		bodyArm = 0
		exitID = h.Succs[1].ID
	case h.Succs[1].ID == bID && h.Succs[0].ID != hID && h.Succs[0].ID != bID:
		bodyArm = 1
		exitID = h.Succs[0].ID
	default:
		return loopShape{}, false
	}

	latchPos := -1

	for i, pred := range h.Preds {
		if pred.ID == bID {
			latchPos = i

			break
		}
	}

	if latchPos < 0 {
		return loopShape{}, false
	}

	return loopShape{h: h, b: b, exitID: exitID, bodyArm: bodyArm, latchPos: latchPos}, true
}

func analyzeVectorLoop(f *Func, l *Loop) *VecPlan {
	sh, ok := matchCanonicalLoop(f, l)
	if !ok {
		return nil
	}

	h, b := sh.h, sh.b
	inLoop := func(v *Value) bool {
		return v != nil && (v.Block.ID == h.ID || v.Block.ID == b.ID)
	}

	ivPhi, limit, strict, ok := matchLoopCond(h, sh.bodyArm)
	if !ok {
		return nil
	}

	headerExprs, ok := checkHeaderInvariant(h, limit, inLoop)
	if !ok {
		return nil
	}

	ivNext := ivPhi.Args[sh.latchPos]
	if !isUnitInc(ivNext, ivPhi, b) {
		return nil
	}

	usesInHeader, usesInBody := collectLoopUses(h, b)

	skipInst := make(map[int]bool)

	reductions, ok := collectReductions(h, b, ivPhi, sh.latchPos, usesInHeader, usesInBody, skipInst)
	if !ok {
		return nil
	}

	accInfo, ok := collectArrayAccesses(b, ivPhi, inLoop, skipInst)
	if !ok {
		return nil
	}

	if !accInfo.hasStore && len(reductions) == 0 {
		return nil
	}

	markIndexOnlySkips(b, ivPhi, ivNext, usesInHeader, usesInBody, accInfo.indexUsers, skipInst)

	plan := &VecPlan{
		Loop:        l,
		Header:      h.ID,
		Body:        b.ID,
		Exit:        sh.exitID,
		IVPhi:       ivPhi,
		IVNext:      ivNext,
		IVAsValue:   checkIVAsValue(ivPhi, usesInBody, reductions, skipInst),
		Limit:       limit,
		Strict:      strict,
		HeaderExprs: headerExprs,
		Accesses:    accInfo.accesses,
		AccessByID:  accInfo.accessByID,
		Arrays:      accInfo.arrays,
		Reductions:  reductions,
		SkipInst:    skipInst,
	}

	if !selectVecKind(plan, b, inLoop) {
		return nil
	}

	plan.AliasChecks = buildAliasChecks(accInfo.arrays)

	return plan
}

func collectLoopUses(h, b *Block) (usesInHeader, usesInBody map[int][]*Value) {
	usesInHeader = make(map[int][]*Value)
	usesInBody = make(map[int][]*Value)

	addArgs := func(m map[int][]*Value, v *Value) {
		for _, a := range v.Args {
			if a != nil {
				m[a.ID] = append(m[a.ID], v)
			}
		}
	}

	for _, v := range h.Insts {
		addArgs(usesInHeader, v)
	}

	for _, p := range h.Phis {
		addArgs(usesInHeader, p)
	}

	for _, v := range b.Insts {
		addArgs(usesInBody, v)
	}

	return usesInHeader, usesInBody
}

func collectReductions(
	h, b *Block,
	ivPhi *Value,
	latchPos int,
	usesInHeader, usesInBody map[int][]*Value,
	skipInst map[int]bool,
) ([]VecReduction, bool) {
	var reductions []VecReduction

	isRedPhi := make(map[int]bool)

	for _, p := range h.Phis {
		if p == ivPhi {
			continue
		}

		if p.Type.Kind != KindNumber {
			return nil, false
		}

		red, consumed, ok := matchReduction(p, p.Args[latchPos], b, usesInHeader, usesInBody)
		if !ok {
			return nil, false
		}

		reductions = append(reductions, red)
		isRedPhi[p.ID] = true

		for _, id := range consumed {
			skipInst[id] = true
		}
	}

	if len(reductions) > 0 && usesAnyRedPhi(b, reductions, isRedPhi, skipInst) {
		return nil, false
	}

	return reductions, true
}

type arrayAccessInfo struct {
	accesses   []VecAccess
	accessByID map[int]VecAccess
	arrays     []VecArrayBound
	indexUsers map[int]int
	hasStore   bool
}

func collectArrayAccesses(
	b *Block,
	ivPhi *Value,
	inLoop func(*Value) bool,
	skipInst map[int]bool,
) (arrayAccessInfo, bool) {
	info := arrayAccessInfo{
		accessByID: make(map[int]VecAccess),
		indexUsers: make(map[int]int),
	}
	arrayIdx := make(map[int]int)

	for _, v := range b.Insts {
		switch v.Op {
		case OpConstNum, OpConstBool:
			skipInst[v.ID] = true
		case OpArrayLoad, OpArrayStore:
			arr := v.Args[0]
			if inLoop(arr) {
				return arrayAccessInfo{}, false
			}

			off, ok := matchIVOffset(v.Args[1], ivPhi, b)
			if !ok {
				return arrayAccessInfo{}, false
			}

			if v.Args[1] != ivPhi {
				info.indexUsers[v.Args[1].ID]++
			}

			isStore := v.Op == OpArrayStore
			info.hasStore = info.hasStore || isStore

			acc := VecAccess{Inst: v, Array: arr, Offset: off, IsStore: isStore}
			info.accesses = append(info.accesses, acc)
			info.accessByID[v.ID] = acc

			recordArrayBound(&info.arrays, arrayIdx, arr, off, isStore)
		case OpCall, OpNewArray, OpPow, OpMod,
			OpLt, OpLe, OpGt, OpGe, OpEq, OpNe,
			OpBoolEq, OpBoolNe, OpNot, OpToBool, OpBoolToNum:
			return arrayAccessInfo{}, false
		}
	}

	// Reject static self-aliasing: an array both stored and accessed at another offset.
	for _, ab := range info.arrays {
		if ab.HasStore && !ab.SameOff {
			return arrayAccessInfo{}, false
		}
	}

	return info, true
}

func recordArrayBound(arrays *[]VecArrayBound, arrayIdx map[int]int, arr *Value, off int32, isStore bool) {
	if idx, exists := arrayIdx[arr.ID]; exists {
		ab := &(*arrays)[idx]
		if off < ab.MinOff {
			ab.MinOff = off
			ab.SameOff = false
		}

		if off > ab.MaxOff {
			ab.MaxOff = off
			ab.SameOff = false
		}

		ab.HasLoad = ab.HasLoad || !isStore
		ab.HasStore = ab.HasStore || isStore

		return
	}

	arrayIdx[arr.ID] = len(*arrays)
	*arrays = append(*arrays, VecArrayBound{
		Array:    arr,
		MinOff:   off,
		MaxOff:   off,
		HasLoad:  !isStore,
		HasStore: isStore,
		SameOff:  true,
	})
}

func markIndexOnlySkips(
	b *Block,
	ivPhi, ivNext *Value,
	usesInHeader, usesInBody map[int][]*Value,
	indexUsers map[int]int,
	skipInst map[int]bool,
) {
	for _, v := range b.Insts {
		if skipInst[v.ID] {
			continue
		}

		if v == ivNext {
			if len(usesInBody[v.ID]) == indexUsers[v.ID] {
				skipInst[v.ID] = true
			}

			continue
		}

		if _, ok := matchIVOffset(v, ivPhi, b); ok && v != ivPhi {
			if len(usesInBody[v.ID]) == indexUsers[v.ID] && len(usesInHeader[v.ID]) == 0 {
				skipInst[v.ID] = true
			}
		}
	}
}

func checkIVAsValue(
	ivPhi *Value,
	usesInBody map[int][]*Value,
	reductions []VecReduction,
	skipInst map[int]bool,
) bool {
	for _, u := range usesInBody[ivPhi.ID] {
		if skipInst[u.ID] {
			continue
		}

		if u.Op == OpArrayLoad && u.Args[1] == ivPhi {
			continue
		}

		if u.Op == OpArrayStore && u.Args[1] == ivPhi && u.Args[2] != ivPhi {
			continue
		}

		return true
	}

	for _, red := range reductions {
		if red.Operand == ivPhi {
			return true
		}
	}

	return false
}

// matchLoopCond extracts (ivPhi, limit, strict, ok) from Header's branch condition.
func matchLoopCond(h *Block, bodyArm int) (ivPhi, limit *Value, strict, ok bool) {
	cond := h.Term.Cond
	if cond == nil || cond.Block != h {
		return nil, nil, false, false
	}

	if bodyArm == 1 {
		// Only unwrap explicit boolean negation to preserve exact NaN semantics.
		if cond.Op != OpNot || cond.Args[0].Block != h {
			return nil, nil, false, false
		}

		cond = cond.Args[0]
	}

	isHeaderPhi := func(v *Value) bool {
		return v != nil && v.Op == OpPhi && v.Block == h && v.Type.Kind == KindNumber
	}

	switch cond.Op {
	case OpLt:
		if isHeaderPhi(cond.Args[0]) {
			return cond.Args[0], cond.Args[1], true, true
		}
	case OpLe:
		if isHeaderPhi(cond.Args[0]) {
			return cond.Args[0], cond.Args[1], false, true
		}
	case OpGt:
		if isHeaderPhi(cond.Args[1]) {
			return cond.Args[1], cond.Args[0], true, true
		}
	case OpGe:
		if isHeaderPhi(cond.Args[1]) {
			return cond.Args[1], cond.Args[0], false, true
		}
	}

	return nil, nil, false, false
}

// checkHeaderInvariant verifies that every instruction in Header is either the
// branch condition (or its OpNot wrapper) or a pure loop-invariant expression,
// and returns the ordered Header instructions needed to compute limit.
func checkHeaderInvariant(h *Block, limit *Value, inLoop func(*Value) bool) ([]*Value, bool) {
	if limit == nil || (limit.Op == OpPhi && inLoop(limit)) {
		return nil, false
	}

	cond := h.Term.Cond
	condInner := cond

	if cond.Op == OpNot {
		condInner = cond.Args[0]
	}

	inv := make(map[int]bool, len(h.Insts))

	for _, v := range h.Insts {
		if v == cond || v == condInner {
			continue
		}

		if !isPureHeaderOp(v) {
			return nil, false
		}

		for _, a := range v.Args {
			if a != nil && inLoop(a) && !inv[a.ID] {
				return nil, false
			}
		}

		inv[v.ID] = true
	}

	if inLoop(limit) && !inv[limit.ID] {
		return nil, false
	}

	if !inLoop(limit) {
		return nil, true
	}

	return collectHeaderSlice(h, limit), true
}

func collectHeaderSlice(h *Block, limit *Value) []*Value {
	need := make(map[int]bool)

	var mark func(*Value)

	mark = func(v *Value) {
		if v == nil || v.Block != h || need[v.ID] {
			return
		}

		need[v.ID] = true

		for _, a := range v.Args {
			mark(a)
		}
	}

	mark(limit)

	var exprs []*Value

	for _, v := range h.Insts {
		if need[v.ID] {
			exprs = append(exprs, v)
		}
	}

	return exprs
}

func isPureHeaderOp(v *Value) bool {
	switch v.Op {
	case OpConstNum, OpConstBool, OpArrayLen,
		OpAdd, OpSub, OpMul, OpDiv, OpNeg,
		OpAnd, OpOr, OpXor, OpShl, OpSar, OpShr, OpBitNot:
		return true
	case OpMath:
		fn := MathFn(v.Aux)

		return !MathFns[fn].Transcendental && !MathFns[fn].ReturnsBool
	default:
		return false
	}
}

func isUnitInc(v, ivPhi *Value, b *Block) bool {
	if v == nil || v.Block != b || v.Op != OpAdd {
		return false
	}

	return (v.Args[0] == ivPhi && isConstIntValue(v.Args[1], 1)) ||
		(v.Args[1] == ivPhi && isConstIntValue(v.Args[0], 1))
}

func isConstIntValue(v *Value, want int64) bool {
	return v != nil && v.Op == OpConstNum && v.Num == float64(want) && !math.Signbit(v.Num)
}

func constInt32(v *Value) (int32, bool) {
	if v == nil || v.Op != OpConstNum {
		return 0, false
	}

	x := v.Num
	if math.IsNaN(x) || math.IsInf(x, 0) || x != math.Trunc(x) {
		return 0, false
	}

	if x < math.MinInt32 || x > math.MaxInt32 {
		return 0, false
	}

	return int32(x), true
}

func constToInt32(x float64) int32 {
	if math.IsNaN(x) || math.IsInf(x, 0) {
		return 0
	}

	m := math.Mod(math.Trunc(x), 1<<32)
	if m < 0 {
		m += 1 << 32
	}

	return int32(uint32(m))
}

func matchIVOffset(v, ivPhi *Value, b *Block) (int32, bool) {
	if v == ivPhi {
		return 0, true
	}

	if v == nil || v.Block != b {
		return 0, false
	}

	switch v.Op {
	case OpAdd:
		if v.Args[0] == ivPhi {
			if c, ok := constInt32(v.Args[1]); ok && c >= -maxVecOffset && c <= maxVecOffset {
				return c, true
			}
		}

		if v.Args[1] == ivPhi {
			if c, ok := constInt32(v.Args[0]); ok && c >= -maxVecOffset && c <= maxVecOffset {
				return c, true
			}
		}
	case OpSub:
		if v.Args[0] == ivPhi {
			if c, ok := constInt32(v.Args[1]); ok && c >= -maxVecOffset && c <= maxVecOffset {
				return -c, true
			}
		}
	}

	return 0, false
}

// matchReduction recognizes exact associative 32-bit integer reductions on phi p.
func matchReduction(
	p, next *Value,
	b *Block,
	usesInHeader, usesInBody map[int][]*Value,
) (VecReduction, []int, bool) {
	if next == nil || next.Block != b {
		return VecReduction{}, nil, false
	}

	if len(usesInHeader[p.ID]) != 0 || len(usesInBody[p.ID]) != 1 {
		return VecReduction{}, nil, false
	}

	if len(usesInBody[next.ID]) != 0 {
		return VecReduction{}, nil, false
	}

	if op := bitwiseRedOp(next.Op); op != VecRedNone {
		if operand, ok := otherBinaryArg(next, p); ok {
			return VecReduction{
				Phi:     p,
				Next:    next,
				Op:      op,
				Operand: operand,
			}, []int{next.ID}, true
		}
	}

	inner, unsigned, ok := unwrapInt32Wrap(next)
	if !ok || inner.Block != b || len(usesInBody[inner.ID]) != 1 || len(usesInHeader[inner.ID]) != 0 {
		return VecReduction{}, nil, false
	}

	switch inner.Op {
	case OpAdd:
		if operand, ok := otherBinaryArg(inner, p); ok {
			return VecReduction{
				Phi:          p,
				Next:         next,
				Op:           VecRedAdd,
				Operand:      operand,
				Unsigned:     unsigned,
				NeedIntGuard: true,
			}, []int{inner.ID, next.ID}, true
		}
	case OpSub:
		if inner.Args[0] == p && inner.Args[1] != p {
			return VecReduction{
				Phi:          p,
				Next:         next,
				Op:           VecRedSub,
				Operand:      inner.Args[1],
				Unsigned:     unsigned,
				NeedIntGuard: true,
			}, []int{inner.ID, next.ID}, true
		}
	}

	return VecReduction{}, nil, false
}

func bitwiseRedOp(op Op) VecRedOp {
	switch op {
	case OpAnd:
		return VecRedAnd
	case OpOr:
		return VecRedOr
	case OpXor:
		return VecRedXor
	default:
		return VecRedNone
	}
}

func otherBinaryArg(v, target *Value) (*Value, bool) {
	if v.Args[0] == target && v.Args[1] != target {
		return v.Args[1], true
	}

	if v.Args[1] == target && v.Args[0] != target {
		return v.Args[0], true
	}

	return nil, false
}

// unwrapInt32Wrap recognizes no-op 32-bit coercion wrappers:
// x | 0, 0 | x, x & -1, -1 & x, x << 0, x >> 0 (signed) and x >>> 0 (unsigned).
func unwrapInt32Wrap(v *Value) (inner *Value, unsigned, ok bool) {
	switch v.Op {
	case OpOr:
		if isConstZero(v.Args[1]) {
			return v.Args[0], false, true
		}

		if isConstZero(v.Args[0]) {
			return v.Args[1], false, true
		}
	case OpAnd:
		if c, ok := constInt32(v.Args[1]); ok && c == -1 {
			return v.Args[0], false, true
		}

		if c, ok := constInt32(v.Args[0]); ok && c == -1 {
			return v.Args[1], false, true
		}
	case OpShl, OpSar:
		if isConstZero(v.Args[1]) {
			return v.Args[0], false, true
		}
	case OpShr:
		if isConstZero(v.Args[1]) {
			return v.Args[0], true, true
		}
	}

	return nil, false, false
}

func isConstZero(v *Value) bool {
	return v != nil && v.Op == OpConstNum && v.Num == 0
}

func usesAnyRedPhi(b *Block, reds []VecReduction, isRedPhi, skipInst map[int]bool) bool {
	for _, v := range b.Insts {
		if skipInst[v.ID] {
			continue
		}

		for _, a := range v.Args {
			if a != nil && isRedPhi[a.ID] {
				return true
			}
		}
	}

	for _, r := range reds {
		if isRedPhi[r.Operand.ID] {
			return true
		}
	}

	return false
}

// selectVecKind chooses the widest strictly 0-ULP bit-identical VecKind for plan.
func selectVecKind(plan *VecPlan, b *Block, inLoop func(*Value) bool) bool {
	for _, ab := range plan.Arrays {
		if ab.Array.Type.Elem == ElemValue {
			return false // JSValue elements: no lane layout
		}
	}

	if len(plan.Reductions) > 0 {
		return tryVecInt(plan, b, inLoop, VecI32x4)
	}

	allElems := func(pred func(Elem) bool) bool {
		if len(plan.Arrays) == 0 {
			return false
		}

		for _, ab := range plan.Arrays {
			if !pred(ab.Array.Type.Elem) {
				return false
			}
		}

		return true
	}

	switch {
	case allElems(func(e Elem) bool { return e == ElemInt8 || e == ElemUint8 || e == ElemUint8Clamped }):
		return tryVecI8x16(plan, b, inLoop)
	case allElems(func(e Elem) bool { return e == ElemInt16 || e == ElemUint16 }):
		return tryVecInt(plan, b, inLoop, VecI16x8)
	case allElems(func(e Elem) bool { return e == ElemFloat32 }):
		if tryVecF32x4(plan, b, inLoop) {
			return true
		}

		return tryVecF64x2(plan, b, inLoop)
	case allElems(func(e Elem) bool { return elemBits(e) <= 32 && e != ElemFloat32 }):
		return tryVecInt(plan, b, inLoop, VecI32x4)
	default:
		return tryVecF64x2(plan, b, inLoop)
	}
}

// tryVecF64x2 validates a 2-lane f64x2 loop (exact IEEE-754 binary64 arithmetic).
func tryVecF64x2(plan *VecPlan, b *Block, inLoop func(*Value) bool) bool {
	for _, ab := range plan.Arrays {
		e := ab.Array.Type.Elem
		if ab.HasStore && e != ElemFloat64 && e != ElemFloat32 {
			return false
		}

		if ab.HasLoad && e != ElemFloat64 && e != ElemFloat32 && e != ElemInt32 && e != ElemUint32 {
			return false
		}
	}

	valid := make(map[int]bool)

	for _, v := range b.Insts {
		if plan.SkipInst[v.ID] {
			continue
		}

		if !validateF64Inst(v, plan.IVPhi, inLoop, valid) {
			return false
		}
	}

	plan.Kind = VecF64x2

	return true
}

func validateF64Inst(v, ivPhi *Value, inLoop func(*Value) bool, valid map[int]bool) bool {
	okArg := func(a *Value) bool {
		return a != nil && a.Type.Kind == KindNumber &&
			(a.Op == OpConstNum || !inLoop(a) || a == ivPhi || valid[a.ID])
	}

	switch v.Op {
	case OpArrayLoad:
		valid[v.ID] = true

		return true
	case OpArrayStore:
		return okArg(v.Args[2])
	case OpAdd, OpSub, OpMul, OpDiv:
		if !okArg(v.Args[0]) || !okArg(v.Args[1]) {
			return false
		}

		valid[v.ID] = true

		return true
	case OpNeg:
		if !okArg(v.Args[0]) {
			return false
		}

		valid[v.ID] = true

		return true
	case OpMath:
		switch MathFn(v.Aux) {
		case MathAbs, MathSqrt, MathFloor, MathCeil, MathTrunc, MathFround, MathMin, MathMax:
			for _, a := range v.Args {
				if !okArg(a) {
					return false
				}
			}

			valid[v.ID] = true

			return true
		}
	}

	return false
}

// isExactF32Const reports whether x is NaN or round-trips through float32 bit-for-bit.
func isExactF32Const(x float64) bool {
	if math.IsNaN(x) {
		return true
	}

	f := float64(float32(x))

	return math.Float64bits(f) == math.Float64bits(x)
}

// tryVecF32x4 validates a 4-lane f32x4 loop ONLY when every operation is
// mathematically 0-ULP bit-identical to JS f64 intermediate arithmetic + f32 store.
func tryVecF32x4(plan *VecPlan, b *Block, inLoop func(*Value) bool) bool {
	if plan.IVAsValue {
		return false
	}

	for _, ab := range plan.Arrays {
		if ab.Array.Type.Elem != ElemFloat32 {
			return false
		}
	}

	exactF32 := make(map[int]bool)
	singleRound := make(map[int]bool)

	for _, v := range b.Insts {
		if plan.SkipInst[v.ID] {
			continue
		}

		if !validateF32Inst(v, inLoop, exactF32, singleRound) {
			return false
		}
	}

	plan.Kind = VecF32x4

	return true
}

func validateF32Inst(v *Value, inLoop func(*Value) bool, exactF32, singleRound map[int]bool) bool {
	isExact := func(a *Value) bool {
		if a == nil || a.Type.Kind != KindNumber {
			return false
		}

		if a.Op == OpConstNum {
			return isExactF32Const(a.Num)
		}

		return exactF32[a.ID]
	}

	switch v.Op {
	case OpArrayLoad:
		exactF32[v.ID] = true

		return true
	case OpArrayStore:
		val := v.Args[2]

		return val.Op == OpConstNum || !inLoop(val) || exactF32[val.ID] || singleRound[val.ID]
	case OpNeg:
		if !isExact(v.Args[0]) {
			return false
		}

		exactF32[v.ID] = true

		return true
	case OpAdd, OpSub, OpMul, OpDiv:
		if !isExact(v.Args[0]) || !isExact(v.Args[1]) {
			return false
		}

		singleRound[v.ID] = true

		return true
	case OpMath:
		return validateF32Math(v, inLoop, isExact, exactF32, singleRound)
	default:
		return false
	}
}

func validateF32Math(
	v *Value,
	inLoop func(*Value) bool,
	isExact func(*Value) bool,
	exactF32, singleRound map[int]bool,
) bool {
	switch MathFn(v.Aux) {
	case MathAbs, MathFloor, MathCeil, MathTrunc, MathMin, MathMax:
		for _, a := range v.Args {
			if !isExact(a) {
				return false
			}
		}

		exactF32[v.ID] = true

		return true
	case MathSqrt:
		if !isExact(v.Args[0]) {
			return false
		}

		singleRound[v.ID] = true

		return true
	case MathFround:
		a := v.Args[0]
		if a.Op == OpConstNum || !inLoop(a) || exactF32[a.ID] || singleRound[a.ID] {
			exactF32[v.ID] = true

			return true
		}
	}

	return false
}

func elemBits(e Elem) int {
	switch e {
	case ElemInt8, ElemUint8, ElemUint8Clamped:
		return 8
	case ElemInt16, ElemUint16:
		return 16
	case ElemInt32, ElemUint32:
		return 32
	default:
		return 64
	}
}

func isSignedIntElem(e Elem) bool {
	return e == ElemInt8 || e == ElemInt16 || e == ElemInt32
}

// constIntBits returns the bit width needed to bound |x| <= 2^k for an exact
// integer constant fitting in int32/uint32.
func constIntBits(x float64) (int, bool) {
	if math.IsNaN(x) || math.IsInf(x, 0) || x != math.Trunc(x) {
		return 0, false
	}

	if x < math.MinInt32 || x > math.MaxUint32 {
		return 0, false
	}

	var u uint64
	if x < 0 {
		u = uint64(-int64(x))
	} else {
		u = uint64(x)
	}

	if u == 0 {
		return 1, true
	}

	return bits.Len64(u), true
}

// intVecValidator validates integer SIMD loops across VecI32x4, VecI16x8, and VecI8x16
// while enforcing maxBits <= 52 so JS f64 intermediates never lose integer precision.
type intVecValidator struct {
	kind      VecKind
	laneBits  uint32 // 32, 16, or 8
	plan      *VecPlan
	inLoop    func(*Value) bool
	maxBits   map[int]int
	guardSeen map[int]bool
	intGuards []VecScalarGuard
}

func newIntVecValidator(plan *VecPlan, inLoop func(*Value) bool, kind VecKind) *intVecValidator {
	laneBits := uint32(32)

	switch kind {
	case VecI16x8:
		laneBits = 16
	case VecI8x16:
		laneBits = 8
	}

	return &intVecValidator{
		kind:      kind,
		laneBits:  laneBits,
		plan:      plan,
		inLoop:    inLoop,
		maxBits:   make(map[int]int),
		guardSeen: make(map[int]bool),
	}
}

func (iv *intVecValidator) addGuard(v *Value) {
	if iv.guardSeen[v.ID] {
		return
	}

	iv.guardSeen[v.ID] = true
	iv.intGuards = append(iv.intGuards, VecScalarGuard{Value: v})
}

func (iv *intVecValidator) argBits(a *Value, wrapping bool) (int, bool) {
	if a == nil || a.Type.Kind != KindNumber {
		return 0, false
	}

	if a == iv.plan.IVPhi {
		return 31, true
	}

	if a.Op == OpConstNum {
		if wrapping {
			return 32, true
		}

		return constIntBits(a.Num)
	}

	if !iv.inLoop(a) {
		if wrapping {
			return 32, true
		}

		iv.addGuard(a)

		return 32, true
	}

	kb, ok := iv.maxBits[a.ID]

	return kb, ok
}

func (iv *intVecValidator) checkInst(v *Value) bool {
	switch v.Op {
	case OpArrayLoad:
		iv.maxBits[v.ID] = elemBits(v.Args[0].Type.Elem)

		return true
	case OpArrayStore:
		_, ok := iv.argBits(v.Args[2], true)

		return ok
	case OpAdd, OpSub:
		return iv.checkAddSub(v)
	case OpNeg:
		b0, ok := iv.argBits(v.Args[0], false)
		if !ok || b0 > maxVecExactBits {
			return false
		}

		iv.maxBits[v.ID] = b0

		return true
	case OpMul:
		return iv.checkMul(v)
	case OpAnd, OpOr, OpXor:
		_, ok0 := iv.argBits(v.Args[0], true)
		_, ok1 := iv.argBits(v.Args[1], true)

		if !ok0 || !ok1 {
			return false
		}

		iv.maxBits[v.ID] = 32

		return true
	case OpBitNot:
		if _, ok := iv.argBits(v.Args[0], true); !ok {
			return false
		}

		iv.maxBits[v.ID] = 32

		return true
	case OpShl, OpSar, OpShr:
		return iv.checkShift(v)
	case OpMath:
		return iv.checkMath(v)
	default:
		return false
	}
}

func (iv *intVecValidator) checkAddSub(v *Value) bool {
	b0, ok0 := iv.argBits(v.Args[0], false)
	b1, ok1 := iv.argBits(v.Args[1], false)

	if !ok0 || !ok1 || max(b0, b1)+1 > maxVecExactBits {
		return false
	}

	iv.maxBits[v.ID] = max(b0, b1) + 1

	return true
}

func (iv *intVecValidator) checkMul(v *Value) bool {
	// Wasm SIMD128 has no i8x16.mul.
	if iv.kind == VecI8x16 {
		return false
	}

	if (!iv.inLoop(v.Args[0]) && v.Args[0].Op != OpConstNum) ||
		(!iv.inLoop(v.Args[1]) && v.Args[1].Op != OpConstNum) {
		return false
	}

	b0, ok0 := iv.argBits(v.Args[0], false)
	b1, ok1 := iv.argBits(v.Args[1], false)

	if !ok0 || !ok1 || b0+b1 > maxVecExactBits {
		return false
	}

	iv.maxBits[v.ID] = b0 + b1

	return true
}

func (iv *intVecValidator) checkShift(v *Value) bool {
	if iv.kind == VecI32x4 {
		if iv.inLoop(v.Args[1]) && v.Args[1].Op != OpConstNum {
			return false
		}

		if _, ok := iv.argBits(v.Args[0], true); !ok {
			return false
		}

		iv.maxBits[v.ID] = 32

		return true
	}

	// Narrow widths (i16x8, i8x16) wrap Wasm shift counts mod 16/8, so only
	// constant shifts < laneBits are exact, and right shifts require a direct
	// load of matching signedness so upper bits are known.
	if v.Args[1].Op != OpConstNum {
		return false
	}

	sh := uint32(constToInt32(v.Args[1].Num)) & 31
	if sh >= iv.laneBits {
		return false
	}

	if v.Op == OpShl {
		if _, ok := iv.argBits(v.Args[0], true); !ok {
			return false
		}

		iv.maxBits[v.ID] = 32

		return true
	}

	src := v.Args[0]
	if src.Op != OpArrayLoad || !iv.inLoop(src) {
		return false
	}

	elem := src.Args[0].Type.Elem
	if v.Op == OpSar && !isSignedIntElem(elem) {
		return false
	}

	if v.Op == OpShr && isSignedIntElem(elem) {
		return false
	}

	iv.maxBits[v.ID] = int(iv.laneBits)

	return true
}

func (iv *intVecValidator) checkMath(v *Value) bool {
	switch MathFn(v.Aux) {
	case MathImul:
		if iv.kind == VecI8x16 {
			return false
		}

		_, ok0 := iv.argBits(v.Args[0], true)
		_, ok1 := iv.argBits(v.Args[1], true)

		if !ok0 || !ok1 {
			return false
		}

		iv.maxBits[v.ID] = 32

		return true
	case MathAbs:
		if iv.kind != VecI32x4 {
			return false
		}

		src := v.Args[0]
		if src.Op != OpArrayLoad || !isSignedIntElem(src.Args[0].Type.Elem) || !iv.inLoop(src) {
			return false
		}

		iv.maxBits[v.ID] = 32

		return true
	default:
		return false
	}
}

func tryVecInt(plan *VecPlan, b *Block, inLoop func(*Value) bool, kind VecKind) bool {
	if kind == VecI32x4 {
		for _, ab := range plan.Arrays {
			e := ab.Array.Type.Elem
			if ab.HasStore && e != ElemInt32 && e != ElemUint32 {
				return false
			}

			if ab.HasLoad && elemBits(e) > 32 {
				return false
			}
		}
	}

	iv := newIntVecValidator(plan, inLoop, kind)

	for _, v := range b.Insts {
		if plan.SkipInst[v.ID] {
			continue
		}

		if !iv.checkInst(v) {
			return false
		}
	}

	for _, r := range plan.Reductions {
		wrapping := r.Op != VecRedAdd && r.Op != VecRedSub

		kb, ok := iv.argBits(r.Operand, wrapping)
		if !ok {
			return false
		}

		if !wrapping && max(32, kb)+1 > maxVecExactBits {
			return false
		}
	}

	plan.Kind = kind
	plan.IntGuards = iv.intGuards

	return true
}

// tryVecI8x16 validates a 16-lane i8x16 elementwise loop over Int8/Uint8/Uint8Clamped.
func tryVecI8x16(plan *VecPlan, b *Block, inLoop func(*Value) bool) bool {
	hasClampedStore := false
	hasWrapStore := false

	for _, ab := range plan.Arrays {
		if !ab.HasStore {
			continue
		}

		if ab.Array.Type.Elem == ElemUint8Clamped {
			hasClampedStore = true
		} else {
			hasWrapStore = true
		}
	}

	if hasClampedStore && hasWrapStore {
		return false
	}

	if hasClampedStore {
		return tryVecU8Clamped(plan, b, inLoop)
	}

	return tryVecInt(plan, b, inLoop, VecI8x16)
}

// tryVecU8Clamped validates copy, fill, and saturating add/sub on Uint8ClampedArray.
func tryVecU8Clamped(plan *VecPlan, b *Block, inLoop func(*Value) bool) bool {
	if plan.IVAsValue {
		return false
	}

	u8Load := make(map[int]bool)
	satOp := make(map[int]bool)

	for _, v := range b.Insts {
		if plan.SkipInst[v.ID] {
			continue
		}

		switch v.Op {
		case OpArrayLoad:
			e := v.Args[0].Type.Elem
			if e != ElemUint8 && e != ElemUint8Clamped {
				return false
			}

			u8Load[v.ID] = true
		case OpAdd, OpSub:
			if !u8Load[v.Args[0].ID] || !u8Load[v.Args[1].ID] {
				return false
			}

			satOp[v.ID] = true
		case OpArrayStore:
			val := v.Args[2]
			if val.Op == OpConstNum || !inLoop(val) || u8Load[val.ID] || satOp[val.ID] {
				continue
			}

			return false
		default:
			return false
		}
	}

	plan.Kind = VecI8x16
	if len(satOp) > 0 {
		plan.ClampedSat = satOp
	}

	return true
}

// buildAliasChecks computes the minimal set of runtime memory-overlap checks
// required between every stored array and every other accessed array.
func buildAliasChecks(arrays []VecArrayBound) []VecAliasCheck {
	var checks []VecAliasCheck

	staticallyDisjoint := func(a, b *Value) bool {
		if a == b {
			return false
		}

		if a.Op == OpNewArray && (b.Op == OpNewArray || b.Op == OpParam) {
			return true
		}

		if b.Op == OpNewArray && a.Op == OpParam {
			return true
		}

		return false
	}

	for i := range arrays {
		if !arrays[i].HasStore {
			continue
		}

		for j := range arrays {
			if i == j {
				continue
			}

			if arrays[j].HasStore && j < i {
				continue
			}

			if staticallyDisjoint(arrays[i].Array, arrays[j].Array) {
				continue
			}

			allowEqual := arrays[i].Array.Type.Elem == arrays[j].Array.Type.Elem &&
				arrays[i].SameOff && arrays[j].SameOff &&
				arrays[i].MinOff == arrays[j].MinOff

			checks = append(checks, VecAliasCheck{
				A:          arrays[i].Array,
				B:          arrays[j].Array,
				AllowEqual: allowEqual,
			})
		}
	}

	return checks
}
