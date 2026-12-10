package baseline

import (
	"math"
	"math/bits"
	"slices"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

// Interval Range Proof for specI32 loops.
//
// Propagates sound [lo, hi] int64 value intervals from preheader blocks and
// loop-body bitwise/shift/constant producers into specI32 arithmetic ops so
// provably overflow-free additions/subtractions/multiplications, -0-free
// multiplications/negations, and non-negative unsigned right shifts emit bare
// i32 Wasm instructions without i64 promotion or bailout guards.

type i32RangeState struct {
	vars  []i32Interval
	args  []i32Interval
	sunk  []i32Interval
	stack []i32Interval
}

func (s *i32RangeState) clone() i32RangeState {
	return i32RangeState{
		vars:  slices.Clone(s.vars),
		args:  slices.Clone(s.args),
		sunk:  slices.Clone(s.sunk),
		stack: slices.Clone(s.stack),
	}
}

func joinI32Interval(a, b i32Interval) i32Interval {
	if !a.valid {
		return b
	}

	if !b.valid {
		return a
	}

	return i32Interval{valid: true, lo: min(a.lo, b.lo), hi: max(a.hi, b.hi)}
}

func widenI32Interval(old, cur i32Interval) i32Interval {
	if !old.valid {
		return cur
	}

	if !cur.valid {
		return old
	}

	lo := old.lo
	if cur.lo < old.lo {
		lo = math.MinInt32
	}

	hi := old.hi
	if cur.hi > old.hi {
		hi = math.MaxInt32
	}

	return i32Interval{valid: true, lo: lo, hi: hi}
}

// meetPreLoopInterval meets two pre-loop intervals where !valid means "unknown
// JSValue (not proven int32)" (top).
func meetPreLoopInterval(old, cur i32Interval, widen bool) i32Interval {
	if !old.valid || !cur.valid {
		return i32Interval{}
	}

	if widen {
		return widenI32Interval(old, cur)
	}

	return i32Interval{valid: true, lo: min(old.lo, cur.lo), hi: max(old.hi, cur.hi)}
}

func i32BitMaskUpper(v int64) int64 {
	if v <= 0 {
		return 0
	}

	n := bits.Len64(uint64(v))
	if n >= 31 {
		return math.MaxInt32
	}

	return (int64(1) << n) - 1
}

func clampI32Range(lo, hi int64) i32Interval {
	if lo < math.MinInt32 {
		lo = math.MinInt32
	}

	if hi > math.MaxInt32 {
		hi = math.MaxInt32
	}

	if lo > hi {
		return i32RangeTop()
	}

	return i32Interval{valid: true, lo: lo, hi: hi}
}

func (fc *funcCompiler) analyzeLoopI32Ranges(lp *versionedLoop) {
	if lp == nil || !lp.specI32 {
		return
	}

	preLoc, preArg := fc.computePreLoopI32Ranges(lp)
	lp.i32Proof = fc.solveLoopI32Ranges(lp, preLoc, preArg)
}

func (fc *funcCompiler) computePreLoopI32Ranges(lp *versionedLoop) (preLoc, preArg []i32Interval) {
	cfg := fc.cfg
	varCount := fc.fn.VarCount
	argCount := fc.fn.ArgCount

	preLoc = make([]i32Interval, varCount)
	preArg = make([]i32Interval, argCount)

	if lp.header == 0 {
		return preLoc, preArg
	}

	stackCap := cfg.maxStack + 4
	entry := make([]*i32RangeState, len(cfg.blocks))
	entry[0] = &i32RangeState{
		vars:  make([]i32Interval, varCount),
		args:  make([]i32Interval, argCount),
		stack: make([]i32Interval, stackCap),
	}

	inQueue := make([]bool, len(cfg.blocks))
	work := []int{0}
	inQueue[0] = true

	emptyState := i32RangeState{
		vars:  make([]i32Interval, varCount),
		args:  make([]i32Interval, argCount),
		stack: make([]i32Interval, stackCap),
	}
	headerSeen := false

	for len(work) > 0 {
		bID := work[0]
		work = work[1:]
		inQueue[bID] = false

		b := cfg.blocks[bID]
		cur := entry[bID].clone()

		if b.isCatchEntry {
			clear(cur.vars)
			clear(cur.args)
			clear(cur.stack)
		}

		for i := b.start; i < b.end; i++ {
			fc.stepI32RangeInst(lp, i, &cfg.insts[i], &cur, false)
		}

		for _, cs := range b.catchSuccs {
			if !lp.bodySet[cs.id] &&
				mergePreLoopBlockState(entry, cs.id, &emptyState, cs.entryDepth, cs.id <= bID, stackCap) &&
				!inQueue[cs.id] {
				work = append(work, cs.id)
				inQueue[cs.id] = true
			}
		}

		if b.end == b.start {
			continue
		}

		afterDepth := cfg.insts[b.end-1].afterDepth
		for _, succ := range b.succs {
			if succ.id == lp.header {
				mergePreLoopHeaderVars(preLoc, preArg, &cur, &headerSeen)

				continue
			}

			if !lp.bodySet[succ.id] &&
				mergePreLoopBlockState(entry, succ.id, &cur, afterDepth, succ.id <= bID, stackCap) &&
				!inQueue[succ.id] {
				work = append(work, succ.id)
				inQueue[succ.id] = true
			}
		}
	}

	return preLoc, preArg
}

func mergePreLoopHeaderVars(preLoc, preArg []i32Interval, cur *i32RangeState, headerSeen *bool) {
	if !*headerSeen {
		copy(preLoc, cur.vars)
		copy(preArg, cur.args)

		*headerSeen = true

		return
	}

	for k := range preLoc {
		preLoc[k] = meetPreLoopInterval(preLoc[k], cur.vars[k], false)
	}

	for k := range preArg {
		preArg[k] = meetPreLoopInterval(preArg[k], cur.args[k], false)
	}
}

func mergePreLoopBlockState(
	entry []*i32RangeState,
	target int,
	src *i32RangeState,
	depth int,
	widen bool,
	stackCap int,
) bool {
	if entry[target] == nil {
		st := &i32RangeState{
			vars:  slices.Clone(src.vars),
			args:  slices.Clone(src.args),
			stack: make([]i32Interval, stackCap),
		}
		copy(st.stack[:depth], src.stack[:depth])
		entry[target] = st

		return true
	}

	dst := entry[target]
	changed := false

	for k := range dst.vars {
		if m := meetPreLoopInterval(dst.vars[k], src.vars[k], widen); m != dst.vars[k] {
			dst.vars[k] = m
			changed = true
		}
	}

	for k := range dst.args {
		if m := meetPreLoopInterval(dst.args[k], src.args[k], widen); m != dst.args[k] {
			dst.args[k] = m
			changed = true
		}
	}

	for k := range depth {
		if m := meetPreLoopInterval(dst.stack[k], src.stack[k], widen); m != dst.stack[k] {
			dst.stack[k] = m
			changed = true
		}
	}

	return changed
}

func (fc *funcCompiler) solveLoopI32Ranges(
	lp *versionedLoop,
	preLoc, preArg []i32Interval,
) map[int]i32OpProof {
	cfg := fc.cfg
	entry := make([]*i32RangeState, len(cfg.blocks))
	entry[lp.header] = fc.initLoopRangeEntry(lp, preLoc, preArg)

	inQueue := make([]bool, len(cfg.blocks))
	work := []int{lp.header}
	inQueue[lp.header] = true

	for len(work) > 0 {
		bID := work[0]
		work = work[1:]
		inQueue[bID] = false

		b := cfg.blocks[bID]
		cur := entry[bID].clone()

		for i := b.start; i < b.end; i++ {
			fc.stepI32RangeInst(lp, i, &cfg.insts[i], &cur, true)
		}

		if b.end == b.start {
			continue
		}

		afterDepth := cfg.insts[b.end-1].afterDepth
		for _, succ := range b.succs {
			if lp.bodySet[succ.id] &&
				mergeLoopRangeState(entry, succ.id, &cur, afterDepth, succ.id <= bID, cfg.maxStack+4) &&
				!inQueue[succ.id] {
				work = append(work, succ.id)
				inQueue[succ.id] = true
			}
		}
	}

	return fc.collectLoopI32Proofs(lp, entry)
}

func (fc *funcCompiler) initLoopRangeEntry(
	lp *versionedLoop,
	preLoc, preArg []i32Interval,
) *i32RangeState {
	initVars := make([]i32Interval, fc.fn.VarCount)
	for i := range initVars {
		if preLoc[i].valid {
			initVars[i] = preLoc[i]
		} else {
			initVars[i] = i32RangeTop()
		}
	}

	initArgs := make([]i32Interval, fc.fn.ArgCount)
	for i := range initArgs {
		if preArg[i].valid {
			initArgs[i] = preArg[i]
		} else {
			initArgs[i] = i32RangeTop()
		}
	}

	initSunk := make([]i32Interval, len(lp.sunkFields))
	for i := range initSunk {
		initSunk[i] = i32RangeTop()
	}

	return &i32RangeState{
		vars:  initVars,
		args:  initArgs,
		sunk:  initSunk,
		stack: make([]i32Interval, fc.cfg.maxStack+4),
	}
}

func (fc *funcCompiler) collectLoopI32Proofs(
	lp *versionedLoop,
	entry []*i32RangeState,
) map[int]i32OpProof {
	var proofs map[int]i32OpProof

	for _, bID := range lp.bodyBlocks {
		st := entry[bID]
		if st == nil {
			continue
		}

		b := fc.cfg.blocks[bID]
		cur := st.clone()

		for i := b.start; i < b.end; i++ {
			if p := fc.stepI32RangeInst(lp, i, &fc.cfg.insts[i], &cur, true); p != i32ProofNone {
				if proofs == nil {
					proofs = make(map[int]i32OpProof)
				}

				proofs[i] = p
			}
		}
	}

	return proofs
}

func mergeLoopRangeState(
	entry []*i32RangeState,
	target int,
	src *i32RangeState,
	depth int,
	widen bool,
	stackCap int,
) bool {
	if entry[target] == nil {
		st := &i32RangeState{
			vars:  slices.Clone(src.vars),
			args:  slices.Clone(src.args),
			sunk:  slices.Clone(src.sunk),
			stack: make([]i32Interval, stackCap),
		}
		copy(st.stack[:depth], src.stack[:depth])
		entry[target] = st

		return true
	}

	dst := entry[target]
	changed := false

	merge := joinI32Interval
	if widen {
		merge = widenI32Interval
	}

	for k := range dst.vars {
		m := merge(dst.vars[k], src.vars[k])
		if m != dst.vars[k] {
			dst.vars[k] = m
			changed = true
		}
	}

	for k := range dst.args {
		m := merge(dst.args[k], src.args[k])
		if m != dst.args[k] {
			dst.args[k] = m
			changed = true
		}
	}

	for k := range dst.sunk {
		m := merge(dst.sunk[k], src.sunk[k])
		if m != dst.sunk[k] {
			dst.sunk[k] = m
			changed = true
		}
	}

	for k := range depth {
		m := merge(dst.stack[k], src.stack[k])
		if m != dst.stack[k] {
			dst.stack[k] = m
			changed = true
		}
	}

	return changed
}

func (fc *funcCompiler) stepI32RangeInst(
	lp *versionedLoop,
	instIdx int,
	ci *cfgInst,
	cur *i32RangeState,
	inLoop bool,
) i32OpProof {
	in := ci.inst
	d := ci.depth
	proof := i32ProofNone

	if p, handled := fc.stepI32RangeVarOrMemInst(lp, instIdx, in, d, cur, inLoop); handled {
		proof = p
	} else {
		switch in.Op {
		case qjsbc.OpPushI32:
			cur.stack[d] = i32RangeConst(in.A)
		case qjsbc.OpPushConst:
			if c := fc.fn.CPool[in.A]; c.Kind == qjsbc.ConstInt32 {
				cur.stack[d] = i32RangeConst(c.Int)
			} else {
				cur.stack[d] = i32Interval{}
			}
		case qjsbc.OpToPropkey2:
			// Preserves stack[d-2] and stack[d-1].
		case qjsbc.OpAnd, qjsbc.OpOr, qjsbc.OpXor, qjsbc.OpShl, qjsbc.OpSar, qjsbc.OpShr,
			qjsbc.OpAdd, qjsbc.OpSub, qjsbc.OpMul:
			cur.stack[d-2], proof = evalI32BinOp(in.Op, cur.stack[d-2], cur.stack[d-1], inLoop)
		case qjsbc.OpNot:
			a := cur.stack[d-1]
			if a.valid {
				cur.stack[d-1] = i32Interval{valid: true, lo: -a.hi - 1, hi: -a.lo - 1}
			} else {
				cur.stack[d-1] = i32RangeTop()
			}
		case qjsbc.OpNeg:
			cur.stack[d-1], proof = evalI32Neg(cur.stack[d-1], inLoop)
		case qjsbc.OpInc, qjsbc.OpDec:
			if inLoop {
				cur.stack[d-1], proof = evalI32Step(cur.stack[d-1], in.Op == qjsbc.OpInc)
			} else {
				cur.stack[d-1] = i32Interval{}
			}
		case qjsbc.OpPostInc, qjsbc.OpPostDec:
			if inLoop {
				cur.stack[d], proof = evalI32Step(cur.stack[d-1], in.Op == qjsbc.OpPostInc)
			} else {
				cur.stack[d] = i32Interval{}
			}
		default:
			if !stepStackPerm(in.Op, d, cur.stack) {
				pop, _, _ := opStackDelta(in, d, ci.catches)
				base := d - pop

				for k := base; k < ci.afterDepth; k++ {
					cur.stack[k] = i32Interval{}
				}
			}
		}
	}

	for k := ci.afterDepth; k < len(cur.stack); k++ {
		cur.stack[k] = i32Interval{}
	}

	return proof
}

func (fc *funcCompiler) stepI32RangeVarOrMemInst(
	lp *versionedLoop,
	instIdx int,
	in qjsbc.Inst,
	d int,
	cur *i32RangeState,
	inLoop bool,
) (i32OpProof, bool) {
	if p, ok := fc.stepI32RangeVarInst(in, d, cur, inLoop); ok {
		return p, true
	}

	return i32ProofNone, fc.stepI32RangeMemInst(lp, instIdx, in, d, cur, inLoop)
}

func i32DefaultInterval(inLoop bool) i32Interval {
	if inLoop {
		return i32RangeTop()
	}

	return i32Interval{}
}

func i32StoredInterval(v i32Interval, inLoop bool) i32Interval {
	if !v.valid && inLoop {
		return i32RangeTop()
	}

	return v
}

func (fc *funcCompiler) isTrackedRangeLoc(idx int, vars []i32Interval) bool {
	_, isCap := fc.locVarRef[idx]

	return !isCap && idx >= 0 && idx < len(vars)
}

func (fc *funcCompiler) isTrackedRangeArg(idx int, args []i32Interval) bool {
	_, isCap := fc.argVarRef[idx]

	return !isCap && idx >= 0 && idx < len(args)
}

func (fc *funcCompiler) stepI32RangeVarInst(
	in qjsbc.Inst,
	d int,
	cur *i32RangeState,
	inLoop bool,
) (i32OpProof, bool) {
	idx := int(in.A)
	proof := i32ProofNone

	switch in.Op {
	case qjsbc.OpGetLoc, qjsbc.OpGetLocCheck:
		if fc.isTrackedRangeLoc(idx, cur.vars) {
			cur.stack[d] = cur.vars[idx]
		} else {
			cur.stack[d] = i32DefaultInterval(inLoop)
		}
	case qjsbc.OpPutLoc, qjsbc.OpSetLoc, qjsbc.OpPutLocCheck:
		if fc.isTrackedRangeLoc(idx, cur.vars) {
			cur.vars[idx] = i32StoredInterval(cur.stack[d-1], inLoop)
		}
	case qjsbc.OpPutLocCheckInit, qjsbc.OpSetLocUninitialized:
		if idx >= 0 && idx < len(cur.vars) {
			cur.vars[idx] = i32Interval{}
		}
	case qjsbc.OpIncLoc, qjsbc.OpDecLoc:
		if !fc.isTrackedRangeLoc(idx, cur.vars) {
			return i32ProofNone, true
		}

		if inLoop {
			cur.vars[idx], proof = evalI32Step(cur.vars[idx], in.Op == qjsbc.OpIncLoc)
		} else {
			cur.vars[idx] = i32Interval{}
		}
	case qjsbc.OpAddLoc:
		if !fc.isTrackedRangeLoc(idx, cur.vars) {
			return i32ProofNone, true
		}

		if inLoop {
			cur.vars[idx], proof = evalI32BinOp(qjsbc.OpAdd, cur.vars[idx], cur.stack[d-1], true)
		} else {
			cur.vars[idx] = i32Interval{}
		}
	case qjsbc.OpGetArg:
		if fc.isTrackedRangeArg(idx, cur.args) {
			cur.stack[d] = cur.args[idx]
		} else {
			cur.stack[d] = i32DefaultInterval(inLoop)
		}
	case qjsbc.OpPutArg, qjsbc.OpSetArg:
		if fc.isTrackedRangeArg(idx, cur.args) {
			cur.args[idx] = i32StoredInterval(cur.stack[d-1], inLoop)
		}
	case qjsbc.OpGetVarRef:
		cur.stack[d] = i32DefaultInterval(inLoop)
	default:
		return i32ProofNone, false
	}

	return proof, true
}

func (fc *funcCompiler) stepI32RangeMemInst(
	lp *versionedLoop,
	instIdx int,
	in qjsbc.Inst,
	d int,
	cur *i32RangeState,
	inLoop bool,
) bool {
	def := i32DefaultInterval(inLoop)

	switch in.Op {
	case qjsbc.OpGetLength:
		if _, ok := lp.arrayInsts[instIdx]; inLoop && ok {
			cur.stack[d-1] = i32Interval{valid: true, lo: 0, hi: math.MaxInt32}
		} else {
			cur.stack[d-1] = def
		}
	case qjsbc.OpGetArrayEl:
		cur.stack[d-2] = def
	case qjsbc.OpGetArrayEl2:
		cur.stack[d-1] = def
	case qjsbc.OpGetField:
		if sfIdx, ok := lp.sunkFieldInsts[instIdx]; inLoop && ok && sfIdx < len(cur.sunk) {
			cur.stack[d-1] = cur.sunk[sfIdx]
		} else {
			cur.stack[d-1] = def
		}
	case qjsbc.OpGetField2:
		if sfIdx, ok := lp.sunkFieldInsts[instIdx]; inLoop && ok && sfIdx < len(cur.sunk) {
			cur.stack[d] = cur.sunk[sfIdx]
		} else {
			cur.stack[d] = def
		}
	case qjsbc.OpPutField:
		if sfIdx, ok := lp.sunkFieldInsts[instIdx]; inLoop && ok && sfIdx < len(cur.sunk) {
			cur.sunk[sfIdx] = i32StoredInterval(cur.stack[d-1], true)
		}
	default:
		return false
	}

	return true
}

func evalI32BinOp(op qjsbc.Op, a, b i32Interval, inLoop bool) (i32Interval, i32OpProof) {
	switch op {
	case qjsbc.OpAnd:
		return evalI32And(a, b), i32ProofNone
	case qjsbc.OpOr, qjsbc.OpXor:
		if a.valid && b.valid && a.lo >= 0 && b.lo >= 0 {
			return i32Interval{valid: true, lo: 0, hi: i32BitMaskUpper(a.hi | b.hi)}, i32ProofNone
		}

		return i32RangeTop(), i32ProofNone
	case qjsbc.OpSar:
		return evalI32Sar(a, b), i32ProofNone
	case qjsbc.OpShr:
		return evalI32Shr(a, b, inLoop)
	case qjsbc.OpShl:
		if a.valid && b.valid && b.lo == b.hi {
			s := uint(uint32(b.lo) & 31)
			lo, hi := a.lo<<s, a.hi<<s

			if lo >= math.MinInt32 && hi <= math.MaxInt32 {
				return i32Interval{valid: true, lo: lo, hi: hi}, i32ProofNone
			}
		}

		return i32RangeTop(), i32ProofNone
	case qjsbc.OpAdd:
		return evalI32AddSub(a, b, true, inLoop)
	case qjsbc.OpSub:
		return evalI32AddSub(a, b, false, inLoop)
	case qjsbc.OpMul:
		return evalI32Mul(a, b, inLoop)
	default:
		return i32Interval{}, i32ProofNone
	}
}

func evalI32And(a, b i32Interval) i32Interval {
	aNonNeg := a.valid && a.lo >= 0
	bNonNeg := b.valid && b.lo >= 0

	switch {
	case aNonNeg && bNonNeg:
		return i32Interval{valid: true, lo: 0, hi: min(a.hi, b.hi)}
	case aNonNeg:
		return i32Interval{valid: true, lo: 0, hi: a.hi}
	case bNonNeg:
		return i32Interval{valid: true, lo: 0, hi: b.hi}
	default:
		return i32RangeTop()
	}
}

func evalI32Sar(a, b i32Interval) i32Interval {
	src := a
	if !src.valid {
		src = i32RangeTop()
	}

	if b.valid && b.lo == b.hi {
		s := uint(uint32(b.lo) & 31)

		return i32Interval{valid: true, lo: src.lo >> s, hi: src.hi >> s}
	}

	if b.valid && b.lo >= 0 && b.hi <= 31 {
		lo := src.lo >> uint(b.hi)
		if src.lo < 0 {
			lo = src.lo >> uint(b.lo)
		}

		hi := src.hi >> uint(b.lo)
		if src.hi < 0 {
			hi = src.hi >> uint(b.hi)
		}

		return i32Interval{valid: true, lo: lo, hi: hi}
	}

	return i32RangeTop()
}

func evalI32Shr(a, b i32Interval, inLoop bool) (i32Interval, i32OpProof) {
	if b.valid && b.lo == b.hi {
		s := uint(uint32(b.lo) & 31)
		if s >= 1 {
			if a.valid && a.lo >= 0 {
				return i32Interval{valid: true, lo: a.lo >> s, hi: a.hi >> s}, i32ProofShrNonNeg
			}

			if a.valid && a.hi < 0 {
				lo := int64(uint32(int32(a.lo)) >> s)
				hi := int64(uint32(int32(a.hi)) >> s)

				return i32Interval{valid: true, lo: lo, hi: hi}, i32ProofShrNonNeg
			}

			return i32Interval{valid: true, lo: 0, hi: (int64(1) << (32 - s)) - 1}, i32ProofShrNonNeg
		}

		if a.valid && a.lo >= 0 {
			return a, i32ProofShrNonNeg
		}

		if inLoop {
			return i32Interval{valid: true, lo: 0, hi: math.MaxInt32}, i32ProofNone
		}

		return i32Interval{}, i32ProofNone
	}

	if b.valid && b.lo >= 1 && b.hi <= 31 {
		return i32Interval{valid: true, lo: 0, hi: (int64(1) << (32 - uint(b.lo))) - 1}, i32ProofShrNonNeg
	}

	if inLoop {
		return i32Interval{valid: true, lo: 0, hi: math.MaxInt32}, i32ProofNone
	}

	return i32Interval{}, i32ProofNone
}

func evalI32AddSub(a, b i32Interval, isAdd, inLoop bool) (i32Interval, i32OpProof) {
	if !a.valid || !b.valid {
		if !inLoop {
			return i32Interval{}, i32ProofNone
		}

		if !a.valid {
			a = i32RangeTop()
		}

		if !b.valid {
			b = i32RangeTop()
		}
	}

	var lo, hi int64
	if isAdd {
		lo, hi = a.lo+b.lo, a.hi+b.hi
	} else {
		lo, hi = a.lo-b.hi, a.hi-b.lo
	}

	if lo >= math.MinInt32 && hi <= math.MaxInt32 {
		return i32Interval{valid: true, lo: lo, hi: hi}, i32ProofNoOvf
	}

	if !inLoop {
		return i32Interval{}, i32ProofNone
	}

	return clampI32Range(lo, hi), i32ProofNone
}

func evalI32Mul(a, b i32Interval, inLoop bool) (i32Interval, i32OpProof) {
	if !a.valid || !b.valid {
		if !inLoop {
			return i32Interval{}, i32ProofNone
		}

		if !a.valid {
			a = i32RangeTop()
		}

		if !b.valid {
			b = i32RangeTop()
		}
	}

	p1, p2 := a.lo*b.lo, a.lo*b.hi
	p3, p4 := a.hi*b.lo, a.hi*b.hi
	lo := min(min(p1, p2), min(p3, p4))
	hi := max(max(p1, p2), max(p3, p4))

	noOvf := lo >= math.MinInt32 && hi <= math.MaxInt32
	aZero, aNeg := a.lo <= 0 && a.hi >= 0, a.lo < 0
	bZero, bNeg := b.lo <= 0 && b.hi >= 0, b.lo < 0
	canBeNegZero := (aZero && bNeg) || (bZero && aNeg)
	noNegZero := !canBeNegZero

	proof := i32ProofNone
	if noOvf {
		proof |= i32ProofNoOvf
	}

	switch {
	case noNegZero:
		proof |= i32ProofNoNegZero
	case a.lo >= 0:
		proof |= i32ProofMulANonNeg
	case b.lo >= 0:
		proof |= i32ProofMulBNonNeg
	}

	if !inLoop {
		if noOvf && noNegZero {
			return i32Interval{valid: true, lo: lo, hi: hi}, proof
		}

		return i32Interval{}, i32ProofNone
	}

	return clampI32Range(lo, hi), proof
}

func evalI32Neg(a i32Interval, inLoop bool) (i32Interval, i32OpProof) {
	if !a.valid {
		if !inLoop {
			return i32Interval{}, i32ProofNone
		}

		a = i32RangeTop()
	}

	noOvf := a.lo > math.MinInt32
	noNegZero := a.lo > 0 || a.hi < 0

	proof := i32ProofNone
	if noOvf {
		proof |= i32ProofNoOvf
	}

	if noNegZero {
		proof |= i32ProofNoNegZero
	}

	if !inLoop {
		if noOvf && noNegZero {
			return i32Interval{valid: true, lo: -a.hi, hi: -a.lo}, proof
		}

		return i32Interval{}, i32ProofNone
	}

	return clampI32Range(-a.hi, -a.lo), proof
}

func evalI32Step(a i32Interval, isInc bool) (i32Interval, i32OpProof) {
	if !a.valid {
		a = i32RangeTop()
	}

	if isInc {
		if a.hi < math.MaxInt32 {
			return i32Interval{valid: true, lo: a.lo + 1, hi: a.hi + 1}, i32ProofNoOvf
		}

		return clampI32Range(a.lo+1, a.hi+1), i32ProofNone
	}

	if a.lo > math.MinInt32 {
		return i32Interval{valid: true, lo: a.lo - 1, hi: a.hi - 1}, i32ProofNoOvf
	}

	return clampI32Range(a.lo-1, a.hi-1), i32ProofNone
}
