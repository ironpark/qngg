package wasmgen

import (
	"math"
	"slices"

	"github.com/ironpark/qngg/aot/internal/ir"
)

// Scalar counted-loop 4x unrolling for innermost loops that are not vectorized
// by SIMD128 (for example, loops with a loop-carried f64 reduction or a
// non-unit stride like the inner loop of the Sieve of Eratosthenes).
//
// Each eligible loop is emitted immediately before its original scalar loop
// inside a `block $skip_unroll ... end`:
//
//  1. Runtime prologue guards verify that the induction variable starts at an
//     exact uint32 in [0, 2^31-1] without sign bit (not -0.0), the step is an
//     exact integer in [1, 2^29-1], the integer upper bound end_u fits in
//     [0, 2^31-1] with at least 4 full iterations before end_u, and every
//     hoisted array access a[iv + off] stays strictly within [0, a.length).
//     Any guard failure branches to $skip_unroll with zero modified state and
//     falls straight through to the unmodified scalar loop.
//  2. The unrolled loop runs 4 full iterations per Wasm loop backedge,
//     executing all side effects and floating-point operations in exact
//     sequential iteration order (0-ULP bit-identical to scalar execution),
//     while cutting epoch-interruption checks and loop-backedge overhead 4x
//     and eliminating redundant per-iteration bounds checks and iv % const
//     guards.
//  3. After the unrolled loop finishes, the updated induction variable is
//     converted back to f64 into its scalar phi local, and control falls
//     through to the original scalar loop for the remaining tail iterations
//     and exit edge.

const (
	scalarUnrollFactor = 4
	maxUnrollOffset    = 1024
	maxUnrollStep      = 0x1FFFFFFF // 4*step <= 0x7FFFFFFC, j3+step < 0x9FFFFFFE < 2^32
	maxUnrollBodyInsts = 32
	maxUnrollBodyCost  = 48
)

// unrollAccess describes an array load or store at a[iv + off] whose bounds
// check is hoisted into the unrolled loop prologue.
type unrollAccess struct {
	array *ir.Value
	off   int32
}

// unrollArrayBound summarizes all hoisted accesses to one loop-invariant array.
type unrollArrayBound struct {
	array  *ir.Value
	minOff int32
	maxOff int32
}

// unrollPlan describes one innermost counted loop eligible for 4x scalar unrolling.
type unrollPlan struct {
	header int
	body   int

	ivPhi    *ir.Value
	ivNext   *ir.Value
	latchPos int

	constStep int32     // > 0 when step is a constant integer in [1, maxUnrollStep]
	stepVal   *ir.Value // non-nil when constStep == 0 (dynamic loop-invariant step)

	limit       *ir.Value
	headerExprs []*ir.Value // loop-invariant pure header instructions (excluding h.Term.Cond)

	safeAccess map[int]unrollAccess // by OpArrayLoad / OpArrayStore Value.ID
	bounds     []unrollArrayBound   // deterministic order by array Value.ID
	fastMod    map[int]uint32       // OpMod(ivPhi, constUint32 >= 1) Value.ID -> divisor
	skipInst   map[int]bool         // body insts not emitted inside the unrolled loop
	ivNeedF64  bool                 // true if e.loc[ivPhi.ID] must be updated each unrolled copy
}

// analyzeUnrollLoops finds innermost canonical 2-block counted loops in f that
// are not vectorized and do not reset the arena, returning a map keyed by loop
// header block ID.
func analyzeUnrollLoops(
	f *ir.Func,
	forest *ir.LoopForest,
	vecPlans map[int]*ir.VecPlan,
	reset []bool,
	live []bool,
) map[int]*unrollPlan {
	if f == nil || forest == nil || len(forest.Loops) == 0 {
		return nil
	}

	hasInner := make(map[*ir.Loop]bool)

	for _, l := range forest.Loops {
		if l.Parent != nil {
			hasInner[l.Parent] = true
		}
	}

	var plans map[int]*unrollPlan

	for _, l := range forest.Loops {
		if hasInner[l] || vecPlans[l.Header] != nil || reset[l.Header] {
			continue
		}

		p := analyzeUnrollLoop(f, l, live)
		if p == nil {
			continue
		}

		if plans == nil {
			plans = make(map[int]*unrollPlan)
		}

		plans[l.Header] = p
	}

	return plans
}

func analyzeUnrollLoop(f *ir.Func, l *ir.Loop, live []bool) *unrollPlan {
	if len(l.Blocks) != 2 || len(l.Latches) != 1 {
		return nil
	}

	hID := l.Header
	bID := l.Latches[0]

	if bID == hID {
		return nil
	}

	h := f.Blocks[hID]
	b := f.Blocks[bID]

	if len(b.Preds) != 1 || b.Preds[0].ID != hID || len(b.Phis) != 0 {
		return nil
	}

	if b.Term.Kind != ir.TermJump || len(b.Succs) != 1 || b.Succs[0].ID != hID {
		return nil
	}

	if h.Term.Kind != ir.TermBranch || len(h.Succs) != 2 {
		return nil
	}

	var bodyArm int

	switch {
	case h.Succs[0].ID == bID && h.Succs[1].ID != hID && h.Succs[1].ID != bID:
		bodyArm = 0
	case h.Succs[1].ID == bID && h.Succs[0].ID != hID && h.Succs[0].ID != bID:
		bodyArm = 1
	default:
		return nil
	}

	latchPos := slices.Index(h.Preds, b)
	if latchPos < 0 {
		return nil
	}

	cond := h.Term.Cond
	if cond == nil || cond.Block.ID != hID {
		return nil
	}

	// Verify header instructions are pure and loop-invariant (other than cond),
	// and cond itself is used only by h.Term.
	headerExprs, ok := checkUnrollHeader(f, h, bID, cond)
	if !ok {
		return nil
	}

	// Match induction variable and upper bound from cond.
	ivPhi, limit, ok := matchUnrollCond(cond, bodyArm, h, bID)
	if !ok {
		return nil
	}

	// Match IV update: ivNext = ivPhi + step (where step is positive int const
	// or loop-invariant number value).
	ivNext := ivPhi.Args[latchPos]
	constStep, stepVal, ok := matchUnrollStep(ivNext, ivPhi, hID, bID)

	if !ok {
		return nil
	}

	// Skip loops whose constant upper bound is too small for even one 4x unrolled
	// iteration (for any non-negative IV start).
	if limit.Op == ir.OpConstNum {
		minEnd := float64(scalarUnrollFactor - 1)
		if constStep > 0 {
			minEnd = float64((scalarUnrollFactor - 1) * constStep)
		}

		if math.IsNaN(limit.Num) || limit.Num <= minEnd {
			return nil
		}
	}

	return buildUnrollPlan(h, b, latchPos, ivPhi, ivNext, constStep, stepVal, limit, headerExprs, live)
}

func checkUnrollHeader(f *ir.Func, h *ir.Block, bID int, cond *ir.Value) ([]*ir.Value, bool) {
	inHeader := make(map[int]bool, len(h.Insts))

	var exprs []*ir.Value

	for _, v := range h.Insts {
		if effectful(v) {
			return nil, false
		}

		if v == cond {
			continue
		}

		if !isHeaderExprInvariant(v, h.ID, bID, inHeader) {
			return nil, false
		}

		inHeader[v.ID] = true
		exprs = append(exprs, v)
	}

	if condUsedOutsideHeader(f, h.ID, cond) {
		return nil, false
	}

	return exprs, true
}

func isHeaderExprInvariant(v *ir.Value, hID, bID int, inHeader map[int]bool) bool {
	for _, a := range v.Args {
		if a == nil {
			continue
		}

		if a.Block.ID == bID || (a.Block.ID == hID && !inHeader[a.ID]) {
			return false
		}
	}

	return true
}

func condUsedOutsideHeader(f *ir.Func, hID int, cond *ir.Value) bool {
	for _, blk := range f.Blocks {
		for _, p := range blk.Phis {
			if slices.Contains(p.Args, cond) {
				return true
			}
		}

		for _, v := range blk.Insts {
			if slices.Contains(v.Args, cond) {
				return true
			}
		}

		if blk.ID != hID {
			t := &blk.Term
			if t.Cond == cond || t.Value == cond || slices.Contains(t.Args, cond) {
				return true
			}
		}
	}

	return false
}

func matchUnrollCond(cond *ir.Value, bodyArm int, h *ir.Block, bID int) (ivPhi, limit *ir.Value, ok bool) {
	if len(cond.Args) != 2 {
		return nil, nil, false
	}

	// Determine whether (left, right) corresponds to iv < limit or iv <= limit
	// when entering the body arm.
	a, b := cond.Args[0], cond.Args[1]

	var lhs, rhs *ir.Value

	if bodyArm == 0 {
		switch cond.Op {
		case ir.OpLt, ir.OpLe:
			lhs, rhs = a, b
		case ir.OpGt, ir.OpGe:
			lhs, rhs = b, a
		default:
			return nil, nil, false
		}
	} else {
		switch cond.Op {
		case ir.OpGe, ir.OpGt:
			lhs, rhs = a, b
		case ir.OpLe, ir.OpLt:
			lhs, rhs = b, a
		default:
			return nil, nil, false
		}
	}

	if lhs.Op != ir.OpPhi || lhs.Block.ID != h.ID || lhs.Type.Kind != ir.KindNumber {
		return nil, nil, false
	}

	// limit must be loop-invariant (not a phi of h and not defined in b).
	if rhs.Block.ID == bID || (rhs.Block.ID == h.ID && rhs.Op == ir.OpPhi) {
		return nil, nil, false
	}

	return lhs, rhs, true
}

func matchUnrollStep(ivNext, ivPhi *ir.Value, hID, bID int) (constStep int32, stepVal *ir.Value, ok bool) {
	if ivNext == nil || ivNext.Block.ID != bID || ivNext.Op != ir.OpAdd {
		return 0, nil, false
	}

	var step *ir.Value

	switch {
	case ivNext.Args[0] == ivPhi:
		step = ivNext.Args[1]
	case ivNext.Args[1] == ivPhi:
		step = ivNext.Args[0]
	default:
		return 0, nil, false
	}

	if step.Op == ir.OpConstNum {
		if !isExactIntRange(step.Num, 1, maxUnrollStep) {
			return 0, nil, false
		}

		return int32(step.Num), nil, true
	}

	// Dynamic step must be a loop-invariant number defined outside {h, b}
	// (or a loop-invariant header expression, i.e., not a phi of h).
	if step.Type.Kind != ir.KindNumber || step.Block.ID == bID || (step.Block.ID == hID && step.Op == ir.OpPhi) {
		return 0, nil, false
	}

	return 0, step, true
}

func isExactIntRange(x float64, lo, hi int64) bool {
	if math.IsNaN(x) || math.IsInf(x, 0) || x != math.Trunc(x) {
		return false
	}

	return x >= float64(lo) && x <= float64(hi)
}

func matchIVIndex(idx, ivPhi *ir.Value, bID int) (int32, bool) {
	if idx == ivPhi {
		return 0, true
	}

	if idx.Block.ID != bID {
		return 0, false
	}

	switch idx.Op {
	case ir.OpAdd:
		if idx.Args[0] == ivPhi && idx.Args[1].Op == ir.OpConstNum &&
			isExactIntRange(idx.Args[1].Num, -maxUnrollOffset, maxUnrollOffset) {
			return int32(idx.Args[1].Num), true
		}

		if idx.Args[1] == ivPhi && idx.Args[0].Op == ir.OpConstNum &&
			isExactIntRange(idx.Args[0].Num, -maxUnrollOffset, maxUnrollOffset) {
			return int32(idx.Args[0].Num), true
		}
	case ir.OpSub:
		if idx.Args[0] == ivPhi && idx.Args[1].Op == ir.OpConstNum &&
			isExactIntRange(idx.Args[1].Num, -maxUnrollOffset, maxUnrollOffset) {
			return -int32(idx.Args[1].Num), true
		}
	}

	return 0, false
}

type unrollBodyScan struct {
	safeAccess  map[int]unrollAccess
	fastMod     map[int]uint32
	boundByArr  map[int]*unrollArrayBound
	idxExprUses map[int]int
	safeIdxUses map[int]int
}

func scanUnrollBody(h, b *ir.Block, latchPos int, ivPhi *ir.Value, live []bool) (*unrollBodyScan, bool) {
	hID, bID := h.ID, b.ID
	sc := &unrollBodyScan{
		safeAccess:  make(map[int]unrollAccess),
		fastMod:     make(map[int]uint32),
		boundByArr:  make(map[int]*unrollArrayBound),
		idxExprUses: make(map[int]int),
		safeIdxUses: make(map[int]int),
	}

	for _, v := range b.Insts {
		if !live[v.ID] {
			continue
		}

		if !sc.visitInst(v, ivPhi, hID, bID) {
			return nil, false
		}
	}

	for _, p := range h.Phis {
		if p == ivPhi {
			continue
		}

		if a := p.Args[latchPos]; a != nil && a.Block.ID == bID {
			sc.idxExprUses[a.ID]++
		}
	}

	return sc, true
}

func (sc *unrollBodyScan) visitInst(v, ivPhi *ir.Value, hID, bID int) bool {
	if v.Op == ir.OpNewArray {
		return false
	}

	if v.Op == ir.OpMod {
		a, d := v.Args[0], v.Args[1]
		if a.Op != ir.OpConstNum || d.Op != ir.OpConstNum {
			if a != ivPhi || d.Op != ir.OpConstNum || !isUint32(d.Num) || d.Num < 1 {
				// Avoid 4x duplicating the large inline fmod loop.
				return false
			}

			sc.fastMod[v.ID] = uint32(d.Num)
		}
	}

	if v.Op == ir.OpArrayLoad || v.Op == ir.OpArrayStore {
		sc.recordArrayAccess(v, ivPhi, hID, bID)
	}

	for _, a := range v.Args {
		if a != nil && a.Block.ID == bID {
			sc.idxExprUses[a.ID]++
		}
	}

	return true
}

func (sc *unrollBodyScan) recordArrayAccess(v, ivPhi *ir.Value, hID, bID int) {
	arr, idx := v.Args[0], v.Args[1]
	if arr.Block.ID == hID || arr.Block.ID == bID {
		return
	}

	off, ok := matchIVIndex(idx, ivPhi, bID)
	if !ok {
		return
	}

	sc.safeAccess[v.ID] = unrollAccess{array: arr, off: off}

	if idx != ivPhi {
		sc.safeIdxUses[idx.ID]++
	}

	if ab, exists := sc.boundByArr[arr.ID]; exists {
		ab.minOff = min(ab.minOff, off)
		ab.maxOff = max(ab.maxOff, off)
	} else {
		sc.boundByArr[arr.ID] = &unrollArrayBound{array: arr, minOff: off, maxOff: off}
	}
}

func buildUnrollPlan(
	h, b *ir.Block,
	latchPos int,
	ivPhi, ivNext *ir.Value,
	constStep int32,
	stepVal, limit *ir.Value,
	headerExprs []*ir.Value,
	live []bool,
) *unrollPlan {
	sc, ok := scanUnrollBody(h, b, latchPos, ivPhi, live)
	if !ok {
		return nil
	}

	// Determine which body instructions can be skipped inside the unrolled loop:
	// ivNext (when only used by ivPhi's latch) and index expressions iv ± const
	// used solely as safeAccess indices.
	skipInst := make(map[int]bool)

	if sc.idxExprUses[ivNext.ID] == 0 {
		skipInst[ivNext.ID] = true
	}

	for id, safeCount := range sc.safeIdxUses {
		if safeCount == sc.idxExprUses[id] {
			skipInst[id] = true
		}
	}

	// Compute body cost and whether ivPhi is needed as an f64 value.
	instCount, bodyCost := 0, 0
	ivNeedF64 := false

	for _, v := range b.Insts {
		if !live[v.ID] || skipInst[v.ID] {
			continue
		}

		switch v.Op {
		case ir.OpParam, ir.OpConstNum, ir.OpConstBool, ir.OpUndef, ir.OpUninit:
			continue
		}

		instCount++
		bodyCost += unrollInstCost(v, sc.safeAccess, sc.fastMod)

		if instCount > maxUnrollBodyInsts || bodyCost > maxUnrollBodyCost {
			return nil
		}

		if instUsesIVAsF64(v, ivPhi, sc.safeAccess, sc.fastMod) {
			ivNeedF64 = true
		}
	}

	if instCount == 0 {
		return nil
	}

	for _, p := range h.Phis {
		if p != ivPhi && p.Args[latchPos] == ivPhi {
			ivNeedF64 = true
		}
	}

	bounds := make([]unrollArrayBound, 0, len(sc.boundByArr))
	for _, ab := range sc.boundByArr {
		bounds = append(bounds, *ab)
	}

	slices.SortFunc(bounds, func(x, y unrollArrayBound) int {
		return x.array.ID - y.array.ID
	})

	return &unrollPlan{
		header:      h.ID,
		body:        b.ID,
		ivPhi:       ivPhi,
		ivNext:      ivNext,
		latchPos:    latchPos,
		constStep:   constStep,
		stepVal:     stepVal,
		limit:       limit,
		headerExprs: headerExprs,
		safeAccess:  sc.safeAccess,
		bounds:      bounds,
		fastMod:     sc.fastMod,
		skipInst:    skipInst,
		ivNeedF64:   ivNeedF64,
	}
}

func unrollInstCost(v *ir.Value, safeAccess map[int]unrollAccess, fastMod map[int]uint32) int {
	switch v.Op {
	case ir.OpCall, ir.OpPow:
		return 3
	case ir.OpMath:
		if mathHostByFunc[ir.MathFn(v.Aux)] >= 0 {
			return 3
		}

		return 1
	case ir.OpArrayLoad, ir.OpArrayStore:
		if _, ok := safeAccess[v.ID]; ok {
			return 1
		}

		return 3
	case ir.OpMod:
		if _, ok := fastMod[v.ID]; ok {
			return 1
		}

		return 3
	default:
		return 1
	}
}

func instUsesIVAsF64(v, ivPhi *ir.Value, safeAccess map[int]unrollAccess, fastMod map[int]uint32) bool {
	if _, ok := safeAccess[v.ID]; ok {
		// Index arg v.Args[1] uses the integer IV directly; only a store value
		// v.Args[2] referencing ivPhi needs f64.
		return v.Op == ir.OpArrayStore && v.Args[2] == ivPhi
	}

	if _, ok := fastMod[v.ID]; ok {
		return false
	}

	return slices.Contains(v.Args, ivPhi)
}

// prepareUnrollLocals filters candidate unrollPlans for liveness and
// LocalBound budget, reusing SIMD i32 locals when available or allocating 2-3
// new i32 locals otherwise.
func (e *funcEmitter) prepareUnrollLocals(curLocals uint32, hasMod, hasVecI bool) uint32 {
	if len(e.cfg.unrollPlans) == 0 {
		return 0
	}

	needStep := false

	for h, plan := range e.cfg.unrollPlans {
		if e.cfg.loopHP[h] != noLocal || !e.unrollPlanLocalsValid(plan) {
			delete(e.cfg.unrollPlans, h)

			continue
		}

		if plan.constStep == 0 {
			needStep = true
		}
	}

	if len(e.cfg.unrollPlans) == 0 {
		return 0
	}

	if hasVecI {
		// SIMD128 and scalar unrolling are mutually exclusive per innermost
		// loop, so they safely share the three i32 loop locals.
		e.unrollI = e.vecStart
		e.unrollEnd = e.vecEnd
		e.unrollStep = e.vecI

		return 0
	}

	need := uint32(2)
	if needStep {
		need = 3
	}

	limit := min(uint32(LocalBound(e.f)), uint32(maxFuncLocals))
	if hasMod {
		if curLocals+3 > limit {
			e.cfg.unrollPlans = nil

			return 0
		}

		limit -= 3
	}

	if curLocals+need > limit {
		e.cfg.unrollPlans = nil

		return 0
	}

	e.unrollI = curLocals
	e.unrollEnd = curLocals + 1

	if needStep {
		e.unrollStep = curLocals + 2
	}

	return need
}

func (e *funcEmitter) unrollPlanLocalsValid(plan *unrollPlan) bool {
	if e.loc[plan.ivPhi.ID] == noLocal {
		return false
	}

	if plan.limit.Op == ir.OpArrayLen {
		if e.loc[plan.limit.Args[0].ID] == noLocal {
			return false
		}
	} else if plan.limit.Op != ir.OpConstNum && e.loc[plan.limit.ID] == noLocal {
		return false
	}

	if plan.constStep == 0 && e.loc[plan.stepVal.ID] == noLocal {
		return false
	}

	for _, ab := range plan.bounds {
		if e.loc[ab.array.ID] == noLocal {
			return false
		}
	}

	return true
}

// emitUnrollLoop emits the guarded 4x scalar unrolled loop immediately before
// its original scalar loop header. On guard failure or after all 4x iterations,
// control falls through to the original scalar loop.
func (e *funcEmitter) emitUnrollLoop(plan *unrollPlan) error {
	c := e.c
	ivLoc := e.loc[plan.ivPhi.ID]

	c.structured(opBlock, tVoid)

	// 1. Guard: start = ivPhi is an exact integer in [0, 2^31 - 1] with sign
	// bit clear (rejects -0.0, NaN, ±Inf, negative, fractional, >= 2^31).
	c.localGet(ivLoc)
	c.fc(fcI32TruncSatF64U)
	c.localTee(e.unrollI)
	c.op(opF64ConvertI32U)
	c.localGet(ivLoc)
	c.op(opF64Ne)
	c.brIf(0)

	c.localGet(e.unrollI)
	c.i32Const(0)
	c.op(opI32LtS)
	c.brIf(0)

	c.localGet(ivLoc)
	c.op(opI64ReinterpretF64)
	c.i64Const(0)
	c.op(opI64LtS)
	c.brIf(0)

	// 2. Evaluate loop-invariant header expressions and compute safe integer
	// upper bound end_u into unrollEnd, guarding 0 <= end_u <= 0x7FFFFFFF.
	for _, hv := range plan.headerExprs {
		if e.live[hv.ID] {
			if err := e.inst(hv); err != nil {
				return err
			}
		}
	}

	if plan.limit.Op == ir.OpArrayLen {
		e.length(plan.limit.Args[0])
	} else {
		e.get(plan.limit)
		c.fc(fcI32TruncSatF64U)
	}

	c.localTee(e.unrollEnd)
	c.i32Const(0)
	c.op(opI32LtS)
	c.brIf(0)

	// Early exit when start >= end_u (handles empty/short inner loops like
	// Sieve i*i > n before doing step or bounds guards).
	c.localGet(e.unrollI)
	c.localGet(e.unrollEnd)
	c.op(opI32GeU)
	c.brIf(0)

	// 3. Guard dynamic step in [1, maxUnrollStep].
	if plan.constStep == 0 {
		stepLoc := e.loc[plan.stepVal.ID]
		c.localGet(stepLoc)
		c.fc(fcI32TruncSatF64U)
		c.localTee(e.unrollStep)
		c.op(opF64ConvertI32U)
		c.localGet(stepLoc)
		c.op(opF64Ne)
		c.brIf(0)

		c.localGet(e.unrollStep)
		c.op(opI32Eqz)
		c.brIf(0)

		c.localGet(e.unrollStep)
		c.i32Const(maxUnrollStep)
		c.op(opI32GtU)
		c.brIf(0)
	}

	// 4. Guard hoisted array bounds for all accesses in [start + minOff, end_u + maxOff).
	for _, ab := range plan.bounds {
		e.emitUnrollBoundsGuard(ab)
	}

	// 5. Compute unrollLimit = end_u - 3*step; guard end_u > 3*step and start < unrollLimit.
	if plan.constStep > 0 {
		threeStep := int32(scalarUnrollFactor-1) * plan.constStep

		c.localGet(e.unrollEnd)
		c.i32Const(threeStep)
		c.op(opI32LeU)
		c.brIf(0)

		c.localGet(e.unrollEnd)
		c.i32Const(threeStep)
		c.op(opI32Sub)
		c.localTee(e.unrollEnd)
	} else {
		// 3*step = (step << 1) + step (fits in positive i32 since step <= 0x1FFFFFFF).
		c.localGet(e.unrollStep)
		c.i32Const(1)
		c.op(opI32Shl)
		c.localGet(e.unrollStep)
		c.op(opI32Add)
		c.localTee(e.scratchI0)

		c.localGet(e.unrollEnd)
		c.op(opI32GeU) // 3*step >= end_u => fewer than 4 iterations
		c.brIf(0)

		c.localGet(e.unrollEnd)
		c.localGet(e.scratchI0)
		c.op(opI32Sub)
		c.localTee(e.unrollEnd)
	}

	c.localGet(e.unrollI)
	c.op(opI32LeU) // unrollEnd <= start => start >= unrollEnd
	c.brIf(0)

	// Build latch parallel-copy moves for all non-IV header phis.
	latchMoves := e.unrollLatchMoves(plan)

	// 6. Unrolled loop: 4 scalar iterations per backedge.
	c.structured(opLoop, tVoid)

	if e.m.shared && !e.m.disableInterrupts {
		e.emitSharedInterruptCheck()
	}

	for k := range scalarUnrollFactor {
		if err := e.emitUnrollCopy(plan, k, latchMoves); err != nil {
			return err
		}
	}

	if plan.constStep == 1 {
		c.localGet(e.unrollI)
		c.i32Const(scalarUnrollFactor)
		c.op(opI32Add)
		c.localTee(e.unrollI)
	} else {
		c.localGet(e.unrollI)
	}

	c.localGet(e.unrollEnd)
	c.op(opI32LtU)
	c.brIf(0)
	c.end()

	// 7. Write updated IV back to scalar phi local; fall through to scalar epilogue.
	c.localGet(e.unrollI)
	c.op(opF64ConvertI32U)
	c.localSet(ivLoc)

	c.end()

	return nil
}

// emitUnrollBoundsGuard branches to $skip_unroll (depth 0) if any element
// access in [unrollI + minOff, unrollEnd + maxOff) could fall outside [0, len).
func (e *funcEmitter) emitUnrollBoundsGuard(ab unrollArrayBound) {
	e.emitRangeBoundsGuard(ab.array, e.unrollI, e.unrollEnd, ab.minOff, ab.maxOff)
}

func (e *funcEmitter) unrollLatchMoves(plan *unrollPlan) moves {
	var mv moves

	h := e.f.Blocks[plan.header]
	for _, p := range h.Phis {
		if p == plan.ivPhi {
			continue
		}

		if l := e.loc[p.ID]; l != noLocal {
			mv.add(e, l, p.Type, p.Args[plan.latchPos])
		}
	}

	return mv
}

func (e *funcEmitter) emitUnrollIVU32(plan *unrollPlan, k int) {
	c := e.c
	c.localGet(e.unrollI)

	if plan.constStep == 1 && k > 0 {
		c.i32Const(int32(k))
		c.op(opI32Add)
	}
}

func (e *funcEmitter) emitUnrollCopy(plan *unrollPlan, k int, latchMoves moves) error {
	c := e.c

	if plan.ivNeedF64 {
		e.emitUnrollIVU32(plan, k)
		c.op(opF64ConvertI32U)
		c.localSet(e.loc[plan.ivPhi.ID])
	}

	b := e.f.Blocks[plan.body]

	for _, v := range b.Insts {
		if !e.live[v.ID] || plan.skipInst[v.ID] {
			continue
		}

		if acc, ok := plan.safeAccess[v.ID]; ok {
			e.emitUnrollSafeAccess(plan, v, acc, k)

			continue
		}

		if div, ok := plan.fastMod[v.ID]; ok {
			e.emitUnrollIVU32(plan, k)
			c.i32Const(int32(div))
			c.op(opI32RemU, opF64ConvertI32U)
			e.set(v)

			continue
		}

		if err := e.inst(v); err != nil {
			return err
		}
	}

	e.copies(latchMoves)

	// For non-unit step, advance unrollI after each copy so each step uses
	// unrollI directly (unit step uses static offset k and adds 4 once).
	if plan.constStep != 1 {
		c.localGet(e.unrollI)

		if plan.constStep > 0 {
			c.i32Const(plan.constStep)
		} else {
			c.localGet(e.unrollStep)
		}

		c.op(opI32Add)
		c.localSet(e.unrollI)
	}

	return nil
}

func (e *funcEmitter) emitUnrollSafeAccess(plan *unrollPlan, v *ir.Value, acc unrollAccess, k int) {
	c := e.c
	a := acc.array
	sh := a.Type.Elem.Shift()
	spec := elemSpecs[a.Type.Elem]

	totalOff := acc.off
	if plan.constStep == 1 {
		totalOff += int32(k)
	}

	e.ptr(a)
	c.localGet(e.unrollI)

	var memOff uint32

	switch {
	case totalOff < 0:
		c.i32Const(-totalOff)
		c.op(opI32Sub)
	case totalOff > 0:
		memOff = uint32(totalOff) << sh
	}

	if sh > 0 {
		c.i32Const(int32(sh))
		c.op(opI32Shl)
	}

	c.op(opI32Add)

	if a.Type.Elem == ir.ElemValue {
		if v.Op == ir.OpArrayLoad {
			c.memOff(opI64Load, sh, memOff)
			e.decodeValue()
			e.set(v)

			return
		}

		e.encodeValue(v.Args[2])
		c.memOff(opI64Store, sh, memOff)

		return
	}

	if v.Op == ir.OpArrayLoad {
		c.memOff(spec.load, sh, memOff)

		if spec.loadCvt != 0 {
			c.op(spec.loadCvt)
		}

		e.set(v)

		return
	}

	x := v.Args[2]

	switch spec.conv {
	case convFloat64:
		e.get(x)
	case convFloat32:
		e.get(x)
		c.op(opF32DemoteF64)
	case convClamp:
		e.emitClampU8(x)
	case convInt:
		e.toInt32(x)
	}

	c.memOff(spec.store, sh, memOff)
}
