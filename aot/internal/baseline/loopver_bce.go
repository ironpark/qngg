package baseline

import (
	"slices"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmmod"
)

// Loop-Entry Range Check Elimination (BCE) and Countdown-Fill Dense Array
// Pre-Extension for simple 2-block specUnbox loops.

const maxCountdownPreExtendLen = 4096

type loopVarKind uint8

const (
	lvNone loopVarKind = iota
	lvLoc
	lvArg
)

type loopVarRef struct {
	kind loopVarKind
	idx  int
}

type bceBoundKind uint8

const (
	boundConstI32 bceBoundKind = iota
	boundArrLen
	boundNumSrc
	boundInvLoc
)

type bceBound struct {
	kind   bceBoundKind
	val    int32
	refIdx int
}

type bceTripKind uint8

const (
	tripPreDecGte bceTripKind = iota // while (--v >= bound): iters = max(0, v0 - bound)
	tripPreDecGt                     // while (--v > bound):  iters = max(0, v0 - bound - 1)
	tripUpLt                         // for (; v < bound; ++v):  iters = max(0, bound - v0)
	tripUpLte                        // for (; v <= bound; ++v): iters = max(0, bound - v0 + 1)
	tripDownGte                      // for (; v >= bound; --v): iters = max(0, v0 - bound + 1)
	tripDownGt                       // for (; v > bound; --v):  iters = max(0, v0 - bound)
)

type bceTripSpec struct {
	kind  bceTripKind
	v     loopVarRef
	bound bceBound
}

type bceArrayRange struct {
	arrIdx int
	v      loopVarRef
	step   int32
	minOff int32
	maxOff int32
}

type bceIVCheck struct {
	v      loopVarRef
	step   int32
	minOff int32
	maxOff int32
}

type loopBCEPlan struct {
	trip            bceTripSpec
	ranges          []bceArrayRange
	noOvfIVs        []bceIVCheck
	bceInsts        map[int]bool
	noOvfStepInsts  map[int]bool
	countdownDstArr int // hoisted array index for countdown-to-0 dense pre-extend, or -1
	itersLocal      uint32
	preGrowIdxLocal uint32
	prescanIdxLocal uint32
	prescanEndLocal uint32
}

func (lp *versionedLoop) isBCEInst(instIdx int) bool {
	return lp != nil && lp.bce != nil && lp.bce.bceInsts[instIdx]
}

func (lp *versionedLoop) isNoBailGetInst(instIdx int) bool {
	return lp != nil && lp.noBailGetInst != nil && lp.noBailGetInst[instIdx]
}

func (lp *versionedLoop) hasPrescanArr() bool {
	for _, p := range lp.prescanArrs {
		if p {
			return true
		}
	}

	return false
}

func (lp *versionedLoop) isNoOvfStepInst(instIdx int) bool {
	return lp != nil && lp.bce != nil && lp.bce.noOvfStepInsts[instIdx]
}

type ivInfo struct {
	step      int32
	minOff    int32
	maxOff    int32
	stepInsts []int
	isI32     bool
}

type symIV struct {
	valid bool
	v     loopVarRef
	off   int32
}

func (fc *funcCompiler) analyzeLoopBCE(lp *versionedLoop) *loopBCEPlan {
	hBlk, bBlk, ok := fc.matchSimple2BlockLoop(lp)
	if !ok {
		return nil
	}

	ivs := fc.collectLinearIVs(lp, hBlk, bBlk)
	if len(ivs) == 0 {
		return nil
	}

	trip, ok := fc.matchBCETripSpec(lp, hBlk, ivs)
	if !ok {
		return nil
	}

	// Symbolically trace header + body to collect array accesses indexed by linear i32 IVs.
	bceInsts, rangeMap := fc.traceBCEArrayAccesses(lp, hBlk, bBlk, ivs)
	if len(bceInsts) == 0 {
		return nil
	}

	ranges := make([]bceArrayRange, 0, len(rangeMap))
	for _, rg := range rangeMap {
		ranges = append(ranges, rg)
	}

	// Sort ranges deterministically by (arrIdx, v.kind, v.idx).
	slices.SortFunc(ranges, func(a, b bceArrayRange) int {
		if a.arrIdx != b.arrIdx {
			return a.arrIdx - b.arrIdx
		}

		if a.v.kind != b.v.kind {
			return int(a.v.kind) - int(b.v.kind)
		}

		return a.v.idx - b.v.idx
	})

	// Collect i32 IVs whose step overflow guards can be hoisted to loop entry.
	noOvfIVs := make([]bceIVCheck, 0, len(ivs))
	noOvfStepInsts := make(map[int]bool)

	for v, info := range ivs {
		if !info.isI32 || len(info.stepInsts) == 0 {
			continue
		}

		noOvfIVs = append(noOvfIVs, bceIVCheck{
			v:      v,
			step:   info.step,
			minOff: info.minOff,
			maxOff: info.maxOff,
		})

		for _, instIdx := range info.stepInsts {
			noOvfStepInsts[instIdx] = true
		}
	}

	slices.SortFunc(noOvfIVs, func(a, b bceIVCheck) int {
		if a.v.kind != b.v.kind {
			return int(a.v.kind) - int(b.v.kind)
		}

		return a.v.idx - b.v.idx
	})

	plan := &loopBCEPlan{
		trip:            trip,
		ranges:          ranges,
		noOvfIVs:        noOvfIVs,
		bceInsts:        bceInsts,
		noOvfStepInsts:  noOvfStepInsts,
		countdownDstArr: -1,
	}

	plan.countdownDstArr = fc.detectCountdownFillDst(lp, bBlk, plan)

	return plan
}

// collectLinearIVs identifies every loop variable (promoted or repI32/repF64)
// whose only writes in hBlk+bBlk are +/-1 steps.
func (fc *funcCompiler) collectLinearIVs(lp *versionedLoop, hBlk, bBlk *cfgBlock) map[loopVarRef]*ivInfo {
	disqualified := make(map[loopVarRef]bool)
	ivs := make(map[loopVarRef]*ivInfo)

	for _, b := range []*cfgBlock{hBlk, bBlk} {
		for i := b.start; i < b.end; i++ {
			fc.scanLinearIVInst(lp, b, i, ivs, disqualified)
		}
	}

	for v := range disqualified {
		delete(ivs, v)
	}

	return ivs
}

func (fc *funcCompiler) isEligibleLinearIV(lp *versionedLoop, v loopVarRef) (isI32, ok bool) {
	if v.kind == lvArg {
		pIdx, exists := lp.promotedArgMap[v.idx]
		if !exists {
			return false, false
		}

		return lp.promoted[pIdx].isI32, true
	}

	if pIdx, exists := lp.promotedLocMap[v.idx]; exists {
		return lp.promoted[pIdx].isI32, true
	}

	switch fc.varRepOf(v.idx) {
	case repI32:
		return true, true
	case repF64:
		return false, true
	default:
		return false, false
	}
}

func (fc *funcCompiler) recordLinearIVStep(
	lp *versionedLoop,
	v loopVarRef,
	delta int32,
	stepInst int,
	ivs map[loopVarRef]*ivInfo,
	disqualified map[loopVarRef]bool,
) {
	if disqualified[v] {
		return
	}

	isI32, ok := fc.isEligibleLinearIV(lp, v)
	if !ok {
		disqualified[v] = true

		return
	}

	info, exists := ivs[v]
	if !exists {
		info = &ivInfo{isI32: isI32}
		ivs[v] = info
	}

	info.step += delta
	if info.step < info.minOff {
		info.minOff = info.step
	}

	if info.step > info.maxOff {
		info.maxOff = info.step
	}

	info.stepInsts = append(info.stepInsts, stepInst)
}

func (fc *funcCompiler) scanLinearIVInst(
	lp *versionedLoop,
	b *cfgBlock,
	i int,
	ivs map[loopVarRef]*ivInfo,
	disqualified map[loopVarRef]bool,
) {
	in := fc.cfg.insts[i].inst
	idx := int(in.A)

	switch in.Op {
	case qjsbc.OpIncLoc:
		fc.recordLinearIVStep(lp, loopVarRef{kind: lvLoc, idx: idx}, 1, i, ivs, disqualified)
	case qjsbc.OpDecLoc:
		fc.recordLinearIVStep(lp, loopVarRef{kind: lvLoc, idx: idx}, -1, i, ivs, disqualified)
	case qjsbc.OpSetLoc, qjsbc.OpPutLoc, qjsbc.OpPutLocCheck:
		v := loopVarRef{kind: lvLoc, idx: idx}
		if delta, stepInst, ok := fc.matchInlineStepWrite(b, i, v); ok {
			fc.recordLinearIVStep(lp, v, delta, stepInst, ivs, disqualified)
		} else {
			disqualified[v] = true
		}
	case qjsbc.OpSetArg, qjsbc.OpPutArg:
		v := loopVarRef{kind: lvArg, idx: idx}
		if delta, stepInst, ok := fc.matchInlineStepWrite(b, i, v); ok {
			fc.recordLinearIVStep(lp, v, delta, stepInst, ivs, disqualified)
		} else {
			disqualified[v] = true
		}
	case qjsbc.OpPutLocCheckInit, qjsbc.OpSetLocUninitialized, qjsbc.OpAddLoc:
		disqualified[loopVarRef{kind: lvLoc, idx: idx}] = true
	}
}

func (fc *funcCompiler) matchInlineStepWrite(
	b *cfgBlock,
	writeIdx int,
	v loopVarRef,
) (delta int32, stepInst int, ok bool) {
	stepIdx := writeIdx - 1
	if stepIdx >= b.start+2 && fc.cfg.insts[stepIdx].inst.Op == qjsbc.OpDup {
		stepIdx--
	}

	if stepIdx < b.start+1 {
		return 0, -1, false
	}

	prev := fc.cfg.insts[stepIdx].inst
	prev2 := fc.cfg.insts[stepIdx-1].inst

	if v.kind == lvArg {
		if prev2.Op != qjsbc.OpGetArg || int(prev2.A) != v.idx {
			return 0, -1, false
		}
	} else if (prev2.Op != qjsbc.OpGetLoc && prev2.Op != qjsbc.OpGetLocCheck) || int(prev2.A) != v.idx {
		return 0, -1, false
	}

	switch prev.Op {
	case qjsbc.OpInc, qjsbc.OpPostInc:
		return 1, stepIdx, true
	case qjsbc.OpDec, qjsbc.OpPostDec:
		return -1, stepIdx, true
	default:
		return 0, -1, false
	}
}

func (fc *funcCompiler) matchBCETripSpec(
	lp *versionedLoop,
	hBlk *cfgBlock,
	ivs map[loopVarRef]*ivInfo,
) (bceTripSpec, bool) {
	n := hBlk.end - hBlk.start
	if n < 4 || n > 6 {
		return bceTripSpec{}, false
	}

	brCI := &fc.cfg.insts[hBlk.end-1]
	cmpCI := &fc.cfg.insts[hBlk.end-2]

	if brCI.inst.Op != qjsbc.OpIfFalse {
		return bceTripSpec{}, false
	}

	// Form A: while (--v >= bound) or while (--v > bound) -> 6 insts:
	//   get_loc/arg v; dec; set_loc/arg v; <bound>; gte/gt; if_false
	if n == 6 {
		i0 := fc.cfg.insts[hBlk.start].inst
		i1 := fc.cfg.insts[hBlk.start+1].inst
		i2 := fc.cfg.insts[hBlk.start+2].inst

		v, ok := matchGetAndSetSameVar(i0, i2)
		if !ok || i1.Op != qjsbc.OpDec {
			return bceTripSpec{}, false
		}

		info, isIV := ivs[v]
		if !isIV || info.step != -1 || len(info.stepInsts) != 1 {
			return bceTripSpec{}, false
		}

		bound, ok := fc.matchSingleInstBound(lp, hBlk.start+3)
		if !ok {
			return bceTripSpec{}, false
		}

		switch cmpCI.inst.Op {
		case qjsbc.OpGte:
			return bceTripSpec{kind: tripPreDecGte, v: v, bound: bound}, true
		case qjsbc.OpGt:
			return bceTripSpec{kind: tripPreDecGt, v: v, bound: bound}, true
		default:
			return bceTripSpec{}, false
		}
	}

	// Form B: for (; v <cmp> bound; ++v/--v) -> 4 insts (single-inst bound) or 5 insts (arr.length).
	i0 := fc.cfg.insts[hBlk.start].inst

	var v loopVarRef

	switch i0.Op {
	case qjsbc.OpGetLoc, qjsbc.OpGetLocCheck:
		v = loopVarRef{kind: lvLoc, idx: int(i0.A)}
	case qjsbc.OpGetArg:
		v = loopVarRef{kind: lvArg, idx: int(i0.A)}
	default:
		return bceTripSpec{}, false
	}

	info, isIV := ivs[v]
	if !isIV || len(info.stepInsts) != 1 {
		return bceTripSpec{}, false
	}

	var (
		bound bceBound
		ok    bool
	)

	switch n {
	case 4:
		bound, ok = fc.matchSingleInstBound(lp, hBlk.start+1)
	case 5:
		if arrIdx, isLen := lp.arrayInsts[hBlk.start+2]; isLen && fc.cfg.insts[hBlk.start+2].inst.Op == qjsbc.OpGetLength {
			bound = bceBound{kind: boundArrLen, refIdx: arrIdx}
			ok = true
		}
	}

	if !ok {
		return bceTripSpec{}, false
	}

	switch {
	case info.step == 1 && cmpCI.inst.Op == qjsbc.OpLt:
		return bceTripSpec{kind: tripUpLt, v: v, bound: bound}, true
	case info.step == 1 && cmpCI.inst.Op == qjsbc.OpLte:
		return bceTripSpec{kind: tripUpLte, v: v, bound: bound}, true
	case info.step == -1 && cmpCI.inst.Op == qjsbc.OpGte:
		return bceTripSpec{kind: tripDownGte, v: v, bound: bound}, true
	case info.step == -1 && cmpCI.inst.Op == qjsbc.OpGt:
		return bceTripSpec{kind: tripDownGt, v: v, bound: bound}, true
	default:
		return bceTripSpec{}, false
	}
}

func matchGetAndSetSameVar(getIn, setIn qjsbc.Inst) (loopVarRef, bool) {
	if (getIn.Op == qjsbc.OpGetLoc || getIn.Op == qjsbc.OpGetLocCheck) &&
		setIn.Op == qjsbc.OpSetLoc && getIn.A == setIn.A {
		return loopVarRef{kind: lvLoc, idx: int(getIn.A)}, true
	}

	if getIn.Op == qjsbc.OpGetArg && setIn.Op == qjsbc.OpSetArg && getIn.A == setIn.A {
		return loopVarRef{kind: lvArg, idx: int(getIn.A)}, true
	}

	return loopVarRef{}, false
}

func (fc *funcCompiler) matchSingleInstBound(lp *versionedLoop, instIdx int) (bceBound, bool) {
	in := fc.cfg.insts[instIdx].inst
	if in.Op == qjsbc.OpPushI32 {
		return bceBound{kind: boundConstI32, val: in.A}, true
	}

	if nsIdx, ok := lp.numSourceInst[instIdx]; ok {
		return bceBound{kind: boundNumSrc, refIdx: nsIdx}, true
	}

	if in.Op == qjsbc.OpGetLoc {
		idx := int(in.A)
		if idx >= 0 && idx < fc.fn.VarCount && fc.varRepOf(idx) == repI32 {
			if _, isProm := lp.promotedLocMap[idx]; !isProm {
				return bceBound{kind: boundInvLoc, refIdx: idx}, true
			}
		}
	}

	return bceBound{}, false
}

type bceRangeKey struct {
	arrIdx int
	v      loopVarRef
}

func (fc *funcCompiler) traceBCEArrayAccesses(
	lp *versionedLoop,
	hBlk, bBlk *cfgBlock,
	ivs map[loopVarRef]*ivInfo,
) (map[int]bool, map[bceRangeKey]bceArrayRange) {
	curOff := make(map[loopVarRef]int32, len(ivs))
	s := make([]symIV, fc.cfg.maxStack+4)
	bceInsts := make(map[int]bool)
	rangeMap := make(map[bceRangeKey]bceArrayRange)

	recordAccess := func(instIdx, arrIdx, keySlot int) {
		k := s[keySlot]
		if !k.valid {
			return
		}

		info, ok := ivs[k.v]
		if !ok || !info.isI32 {
			return
		}

		if lp.types.instIn[instIdx][keySlot] != vtInt32 {
			return
		}

		bceInsts[instIdx] = true

		rk := bceRangeKey{arrIdx: arrIdx, v: k.v}
		if rg, exists := rangeMap[rk]; exists {
			if k.off < rg.minOff {
				rg.minOff = k.off
			}

			if k.off > rg.maxOff {
				rg.maxOff = k.off
			}

			rangeMap[rk] = rg
		} else {
			rangeMap[rk] = bceArrayRange{
				arrIdx: arrIdx,
				v:      k.v,
				step:   info.step,
				minOff: k.off,
				maxOff: k.off,
			}
		}
	}

	for _, b := range []*cfgBlock{hBlk, bBlk} {
		clear(s)

		for i := b.start; i < b.end; i++ {
			ci := &fc.cfg.insts[i]
			in := ci.inst
			d := ci.depth

			if arrIdx, ok := lp.arrayInsts[i]; ok {
				switch in.Op {
				case qjsbc.OpGetArrayEl, qjsbc.OpGetArrayEl2:
					recordAccess(i, arrIdx, d-1)
				case qjsbc.OpPutArrayEl:
					recordAccess(i, arrIdx, d-2)
				}
			}

			stepSymIV(ci, s, ivs, curOff)
		}
	}

	return bceInsts, rangeMap
}

func stepSymIV(ci *cfgInst, s []symIV, ivs map[loopVarRef]*ivInfo, curOff map[loopVarRef]int32) {
	if !stepSymIVVarOp(ci, s, ivs, curOff) && !stepSymIVStepOp(ci, s) {
		in := ci.inst
		d := ci.depth

		if in.Op != qjsbc.OpToPropkey2 && !stepStackPermSymIV(in.Op, d, s) {
			pop, _, _ := opStackDelta(in, d, ci.catches)
			base := d - pop

			for k := base; k < ci.afterDepth; k++ {
				s[k] = symIV{}
			}
		}
	}

	for k := ci.afterDepth; k < len(s); k++ {
		s[k] = symIV{}
	}
}

func stepSymIVVarOp(ci *cfgInst, s []symIV, ivs map[loopVarRef]*ivInfo, curOff map[loopVarRef]int32) bool {
	in := ci.inst
	d := ci.depth

	switch in.Op {
	case qjsbc.OpGetLoc, qjsbc.OpGetLocCheck:
		v := loopVarRef{kind: lvLoc, idx: int(in.A)}
		if _, ok := ivs[v]; ok {
			s[d] = symIV{valid: true, v: v, off: curOff[v]}
		} else {
			s[d] = symIV{}
		}

		return true
	case qjsbc.OpGetArg:
		v := loopVarRef{kind: lvArg, idx: int(in.A)}
		if _, ok := ivs[v]; ok {
			s[d] = symIV{valid: true, v: v, off: curOff[v]}
		} else {
			s[d] = symIV{}
		}

		return true
	case qjsbc.OpSetLoc, qjsbc.OpPutLoc, qjsbc.OpPutLocCheck:
		v := loopVarRef{kind: lvLoc, idx: int(in.A)}
		if _, ok := ivs[v]; ok && s[d-1].valid && s[d-1].v == v {
			curOff[v] = s[d-1].off
		}

		return true
	case qjsbc.OpSetArg, qjsbc.OpPutArg:
		v := loopVarRef{kind: lvArg, idx: int(in.A)}
		if _, ok := ivs[v]; ok && s[d-1].valid && s[d-1].v == v {
			curOff[v] = s[d-1].off
		}

		return true
	case qjsbc.OpIncLoc:
		v := loopVarRef{kind: lvLoc, idx: int(in.A)}
		if _, ok := ivs[v]; ok {
			curOff[v]++
		}

		return true
	case qjsbc.OpDecLoc:
		v := loopVarRef{kind: lvLoc, idx: int(in.A)}
		if _, ok := ivs[v]; ok {
			curOff[v]--
		}

		return true
	default:
		return false
	}
}

func stepSymIVStepOp(ci *cfgInst, s []symIV) bool {
	d := ci.depth

	switch ci.inst.Op {
	case qjsbc.OpInc:
		if s[d-1].valid {
			s[d-1].off++
		}

		return true
	case qjsbc.OpDec:
		if s[d-1].valid {
			s[d-1].off--
		}

		return true
	case qjsbc.OpPostInc:
		if s[d-1].valid {
			s[d] = symIV{valid: true, v: s[d-1].v, off: s[d-1].off + 1}
		} else {
			s[d] = symIV{}
		}

		return true
	case qjsbc.OpPostDec:
		if s[d-1].valid {
			s[d] = symIV{valid: true, v: s[d-1].v, off: s[d-1].off - 1}
		} else {
			s[d] = symIV{}
		}

		return true
	default:
		return false
	}
}

func stepStackPermSymIV(op qjsbc.Op, d int, s []symIV) bool {
	return stepStackPerm(op, d, s)
}

// detectCountdownFillDst checks whether lp is a countdown-to-0 loop writing
// every index 0..iters-1 of a single hoisted dense array (e.g. `while (--i >= 0) r[i] = 0`
// or `for (var i = t-1; i >= 0; --i) r[i] = a[i]`). Pre-extending dst in ascending
// order preserves QuickJS's fast_array representation instead of converting dst to sparse.
func (fc *funcCompiler) detectCountdownFillDst(lp *versionedLoop, bBlk *cfgBlock, plan *loopBCEPlan) int {
	if plan.trip.bound.kind != boundConstI32 || plan.trip.bound.val != 0 {
		return -1
	}

	var wantOff int32

	switch plan.trip.kind {
	case tripPreDecGte:
		wantOff = -1
	case tripDownGte:
		wantOff = 0
	default:
		return -1
	}

	dstArr := -1
	putCount := 0

	for i := bBlk.start; i < bBlk.end; i++ {
		in := fc.cfg.insts[i].inst
		switch in.Op {
		case qjsbc.OpPutArrayEl:
			putCount++

			if !plan.bceInsts[i] {
				return -1
			}

			dstArr = lp.arrayInsts[i]
		case qjsbc.OpGetArrayEl, qjsbc.OpGetArrayEl2:
			if !plan.bceInsts[i] {
				return -1
			}
		case qjsbc.OpReturn, qjsbc.OpReturnUndef:
			return -1
		}
	}

	if putCount != 1 || dstArr < 0 {
		return -1
	}

	// dstArr must not also be read in the loop, and its BCE range must cover exactly 0..iters-1.
	if lp.arrays[dstArr].hasGet {
		return -1
	}

	matchedDstRange := false

	for _, rg := range plan.ranges {
		if rg.arrIdx != dstArr {
			continue
		}

		if rg.v != plan.trip.v || rg.step != -1 || rg.minOff != wantOff || rg.maxOff != wantOff {
			return -1
		}

		matchedDstRange = true
	}

	if !matchedDstRange {
		return -1
	}

	return dstArr
}

func (fc *funcCompiler) emitLoadLoopVarI64(lp *versionedLoop, v loopVarRef, dstI64 uint32, bailDepth uint32) {
	if v.kind == lvArg {
		pv := &lp.promoted[lp.promotedArgMap[v.idx]]
		if pv.isI32 {
			fc.c.LocalGet(pv.i32Local)
			fc.c.Op(opI64ExtendI32S)
			fc.c.LocalSet(dstI64)

			return
		}

		fc.emitUnboxExactF64ToI64(pv.f64Local, dstI64, bailDepth)

		return
	}

	if pIdx, ok := lp.promotedLocMap[v.idx]; ok {
		pv := &lp.promoted[pIdx]
		if pv.isI32 {
			fc.c.LocalGet(pv.i32Local)
			fc.c.Op(opI64ExtendI32S)
			fc.c.LocalSet(dstI64)

			return
		}

		fc.emitUnboxExactF64ToI64(pv.f64Local, dstI64, bailDepth)

		return
	}

	if fc.varRepOf(v.idx) == repI32 {
		fc.c.LocalGet(fc.varI32[v.idx])
		fc.c.Op(opI64ExtendI32S)
		fc.c.LocalSet(dstI64)

		return
	}

	fc.emitUnboxExactF64ToI64(fc.varF64[v.idx], dstI64, bailDepth)
}

func (fc *funcCompiler) emitUnboxExactF64ToI64(srcF64, dstI64 uint32, bailDepth uint32) {
	fc.c.LocalGet(srcF64)
	fc.c.FC(fcI32TruncSatF64S)
	fc.c.LocalTee(fc.tmpI0)
	fc.c.Op(opF64ConvertI32S)
	fc.c.LocalGet(srcF64)
	fc.c.Op(opF64Ne)
	fc.c.BrIf(bailDepth)

	fc.c.LocalGet(fc.tmpI0)
	fc.c.Op(opI64ExtendI32S)
	fc.c.LocalSet(dstI64)
}

func (fc *funcCompiler) emitLoadBCEBoundI64(lp *versionedLoop, b bceBound, dstI64 uint32, bailDepth uint32) {
	switch b.kind {
	case boundConstI32:
		fc.c.I64Const(int64(b.val))
		fc.c.LocalSet(dstI64)
	case boundArrLen:
		fc.c.LocalGet(lp.arrays[b.refIdx].lenI32Local)
		fc.c.Op(opI64ExtendI32S)
		fc.c.LocalSet(dstI64)
	case boundNumSrc:
		ns := &lp.numSources[b.refIdx]
		if ns.isI32 {
			fc.c.LocalGet(ns.i32Local)
			fc.c.Op(opI64ExtendI32S)
			fc.c.LocalSet(dstI64)
		} else {
			fc.emitUnboxExactF64ToI64(ns.f64Local, dstI64, bailDepth)
		}
	case boundInvLoc:
		fc.c.LocalGet(fc.varI32[b.refIdx])
		fc.c.Op(opI64ExtendI32S)
		fc.c.LocalSet(dstI64)
	}
}

func (fc *funcCompiler) emitLoopBCEGuards(lp *versionedLoop, kind loopVerKind) {
	plan := lp.bce
	bailDepth := fc.frameDepth(ctrlLoopBail, lp.header)

	// Load trip start v0 into tmpA and bound into tmpB.
	fc.emitLoadLoopVarI64(lp, plan.trip.v, fc.tmpA, bailDepth)
	fc.emitLoadBCEBoundI64(lp, plan.trip.bound, fc.tmpB, bailDepth)

	// Compute raw iteration count diff into tmpRes.
	switch plan.trip.kind {
	case tripPreDecGte, tripDownGt:
		fc.c.LocalGet(fc.tmpA)
		fc.c.LocalGet(fc.tmpB)
		fc.c.Op(opI64Sub)
	case tripPreDecGt:
		fc.c.LocalGet(fc.tmpA)
		fc.c.LocalGet(fc.tmpB)
		fc.c.Op(opI64Sub)
		fc.c.I64Const(1)
		fc.c.Op(opI64Sub)
	case tripUpLt:
		fc.c.LocalGet(fc.tmpB)
		fc.c.LocalGet(fc.tmpA)
		fc.c.Op(opI64Sub)
	case tripUpLte:
		fc.c.LocalGet(fc.tmpB)
		fc.c.LocalGet(fc.tmpA)
		fc.c.Op(opI64Sub)
		fc.c.I64Const(1)
		fc.c.Op(opI64Add)
	case tripDownGte:
		fc.c.LocalGet(fc.tmpA)
		fc.c.LocalGet(fc.tmpB)
		fc.c.Op(opI64Sub)
		fc.c.I64Const(1)
		fc.c.Op(opI64Add)
	}

	fc.c.LocalTee(fc.tmpRes)
	fc.c.I64Const(0)
	fc.c.LocalGet(fc.tmpRes)
	fc.c.I64Const(0)
	fc.c.Op(opI64GtS)
	fc.c.Op(opSelect)
	fc.c.LocalSet(plan.itersLocal)

	// For pre-decrement header (--v >= bound), the exiting --v runs even on 0 iterations.
	if plan.trip.kind == tripPreDecGte || plan.trip.kind == tripPreDecGt {
		fc.c.LocalGet(fc.tmpA)
		fc.c.LocalGet(plan.itersLocal)
		fc.c.Op(opI64Sub)
		fc.c.I64Const(1)
		fc.c.Op(opI64Sub)
		fc.c.I64Const(-0x80000000)
		fc.c.Op(opI64LtS)
		fc.c.BrIf(bailDepth)
	}

	// Range and IV overflow checks only apply when iters > 0.
	fc.c.LocalGet(plan.itersLocal)
	fc.c.I64Const(0)
	fc.c.Op(opI64GtS)
	fc.c.If(tVoid)
	fc.pushFrame(ctrlIf, -1)

	innerBail := fc.frameDepth(ctrlLoopBail, lp.header)

	for _, iv := range plan.noOvfIVs {
		fc.emitBCEIVOverflowGuard(lp, iv, innerBail)
	}

	// Guard all non-countdownFill array ranges BEFORE any countdown pre-extension.
	for _, rg := range plan.ranges {
		if kind == loopVerDense && rg.arrIdx == plan.countdownDstArr {
			continue
		}

		fc.emitBCEArrayRangeGuard(lp, rg, innerBail)
	}

	if kind == loopVerDense && lp.hasPrescanArr() {
		for _, rg := range plan.ranges {
			if rg.arrIdx < len(lp.prescanArrs) && lp.prescanArrs[rg.arrIdx] {
				fc.emitDenseArrayNumericPrescan(lp, rg)
			}
		}
	}

	if kind == loopVerDense && plan.countdownDstArr >= 0 {
		fc.emitCountdownPreExtend(lp, plan.countdownDstArr)

		for _, rg := range plan.ranges {
			if rg.arrIdx == plan.countdownDstArr {
				fc.emitBCEArrayRangeGuard(lp, rg, innerBail)
			}
		}
	}

	fc.popFrame()
	fc.c.End()
}

// emitBCEInterval computes [lo (tmpB), hi (tmpRes)] across k in [0, iters-1]
// for an IV with initial i64 value in tmpA, per-iter step, and [minOff, maxOff].
func (fc *funcCompiler) emitBCEInterval(itersLocal uint32, step, minOff, maxOff int32) {
	// tmpRes = (iters - 1) * step
	fc.c.LocalGet(itersLocal)
	fc.c.I64Const(1)
	fc.c.Op(opI64Sub)

	if step != 1 {
		fc.c.I64Const(int64(step))
		fc.c.Op(opI64Mul)
	}

	fc.c.LocalSet(fc.tmpRes)

	if step >= 0 {
		// lo = v0 + minOff; hi = v0 + (iters-1)*step + maxOff
		fc.c.LocalGet(fc.tmpA)

		if minOff != 0 {
			fc.c.I64Const(int64(minOff))
			fc.c.Op(opI64Add)
		}

		fc.c.LocalSet(fc.tmpB)

		fc.c.LocalGet(fc.tmpA)
		fc.c.LocalGet(fc.tmpRes)
		fc.c.Op(opI64Add)

		if maxOff != 0 {
			fc.c.I64Const(int64(maxOff))
			fc.c.Op(opI64Add)
		}

		fc.c.LocalSet(fc.tmpRes)
	} else {
		// lo = v0 + (iters-1)*step + minOff; hi = v0 + maxOff
		fc.c.LocalGet(fc.tmpA)
		fc.c.LocalGet(fc.tmpRes)
		fc.c.Op(opI64Add)

		if minOff != 0 {
			fc.c.I64Const(int64(minOff))
			fc.c.Op(opI64Add)
		}

		fc.c.LocalSet(fc.tmpB)

		fc.c.LocalGet(fc.tmpA)

		if maxOff != 0 {
			fc.c.I64Const(int64(maxOff))
			fc.c.Op(opI64Add)
		}

		fc.c.LocalSet(fc.tmpRes)
	}
}

func (fc *funcCompiler) emitBCEIVOverflowGuard(lp *versionedLoop, iv bceIVCheck, bailDepth uint32) {
	fc.emitLoadLoopVarI64(lp, iv.v, fc.tmpA, bailDepth)
	fc.emitBCEInterval(lp.bce.itersLocal, iv.step, iv.minOff, iv.maxOff)

	fc.c.LocalGet(fc.tmpB)
	fc.c.I64Const(-0x80000000)
	fc.c.Op(opI64LtS)
	fc.c.LocalGet(fc.tmpRes)
	fc.c.I64Const(0x7fffffff)
	fc.c.Op(opI64GtS)
	fc.c.Op(opI32Or)
	fc.c.BrIf(bailDepth)
}

func (fc *funcCompiler) emitBCEArrayRangeGuard(lp *versionedLoop, rg bceArrayRange, bailDepth uint32) {
	fc.emitLoadLoopVarI64(lp, rg.v, fc.tmpA, bailDepth)
	fc.emitBCEInterval(lp.bce.itersLocal, rg.step, rg.minOff, rg.maxOff)

	fc.c.LocalGet(fc.tmpB)
	fc.c.I64Const(0)
	fc.c.Op(opI64LtS)
	fc.c.LocalGet(fc.tmpRes)
	fc.c.LocalGet(lp.arrays[rg.arrIdx].cntLocal)
	fc.c.Op(opI64ExtendI32U)
	fc.c.Op(opI64GeS)
	fc.c.Op(opI32Or)
	fc.c.BrIf(bailDepth)
}

// emitCountdownPreExtend grows dstArr in ascending index order (count..iters-1)
// when dstArr is a dense JS_CLASS_ARRAY shorter than iters, preventing QuickJS
// from converting dstArr into a sparse hash-table object on reverse-order writes.
func (fc *funcCompiler) emitCountdownPreExtend(lp *versionedLoop, dstIdx int) {
	a := &lp.arrays[dstIdx]
	plan := lp.bce

	fc.c.LocalGet(plan.itersLocal)
	fc.c.LocalGet(a.cntLocal)
	fc.c.Op(opI64ExtendI32U)
	fc.c.Op(opI64GtS)
	fc.c.If(tVoid)
	fc.pushFrame(ctrlIf, -1)

	bailDepth := fc.frameDepth(ctrlLoopBail, lp.header)

	// Bound pre-extension length to avoid large allocations before loop execution.
	fc.c.LocalGet(plan.itersLocal)
	fc.c.I64Const(maxCountdownPreExtendLen)
	fc.c.Op(opI64GtS)
	fc.c.BrIf(bailDepth)

	// Require extensible array, standard Array.prototype, own Array.prototype, int32 length.
	fc.c.LocalGet(a.objPtrLocal)
	fc.c.Mem(opI32Load8U, 0, fc.abi.OffObjExtensibleByte)
	fc.c.I32Const(int32(fc.abi.MaskObjExtensible))
	fc.c.Op(opI32And)
	fc.c.Op(opI32Eqz)
	fc.c.BrIf(bailDepth)

	fc.c.LocalGet(paramCtx)
	fc.c.Mem(opI32Load8U, 0, fc.abi.OffCtxStdArrayProtoByte)
	fc.c.I32Const(int32(fc.abi.MaskCtxStdArrayProto))
	fc.c.Op(opI32And)
	fc.c.Op(opI32Eqz)
	fc.c.BrIf(bailDepth)

	fc.c.LocalGet(a.objPtrLocal)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjShape)
	fc.c.Mem(opI32Load, 2, fc.abi.OffShapeProto)
	fc.c.LocalGet(paramCtx)
	fc.c.Mem(opI32Load, 2, fc.abi.OffCtxClassProto)
	fc.c.Mem(opI32Load, 2, fc.abi.ClassArray*8)
	fc.c.Op(opI32Ne)
	fc.c.BrIf(bailDepth)

	fc.c.LocalGet(a.objPtrLocal)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjProp)
	fc.c.Mem(opI64Load, 3, fc.abi.OffPropValue)
	fc.c.U64Const(1 << 32)
	fc.c.Op(opI64GeU)
	fc.c.BrIf(bailDepth)

	// Require enough interrupt budget so no interrupt can observe pre-filled slots mid-loop.
	if !fc.opt.DisableInterrupts {
		fc.c.LocalGet(paramCtx)
		fc.c.Mem(opI32Load, 2, fc.abi.OffCtxInterruptCounter)
		fc.c.LocalGet(plan.itersLocal)
		fc.c.Op(opI32WrapI64)
		fc.c.Op(opI32LeS)
		fc.c.BrIf(bailDepth)
	}

	// Grow in ascending order k = a.cntLocal .. iters-1 using $arr_append + rtPutArrayEl on realloc.
	fc.mod.UseHelper(wasmmod.HelperArrAppend, func() wasmmod.Func { return wasmmod.BuildArrAppend(fc.abi) })
	fc.mod.UseRT(rtabi.PutArrayEl)

	fc.c.LocalGet(a.cntLocal)
	fc.c.LocalSet(plan.preGrowIdxLocal)

	fc.c.Loop(tVoid)
	fc.pushFrame(ctrlLoop, -1)

	fc.c.LocalGet(paramCtx)
	fc.c.LocalGet(a.objPtrLocal)
	fc.c.LocalGet(plan.preGrowIdxLocal)
	fc.c.I64Const(0) // BoxInt32(0)
	fc.c.CallHelper(wasmmod.HelperArrAppend)
	fc.c.Op(opI32Eqz)
	fc.c.If(tVoid)
	fc.pushFrame(ctrlIf, -1)

	// Capacity full: call qjs_rt_put_array_el(ctx, dup(dst), k, 0) to realloc while keeping fast_array.
	fc.c.LocalGet(a.objPtrLocal)
	fc.c.Op(opI64ExtendI32U)
	fc.c.U64Const(rtabi.ObjectTagThreshold)
	fc.c.Op(opI64Or)
	fc.c.LocalSet(fc.tmpA)
	fc.emitDupIfRC(fc.tmpA)

	fc.curPC = fc.cfg.insts[fc.cfg.blocks[lp.header].start].inst.PC
	fc.emitUpdateCurPC()
	fc.c.LocalGet(paramCtx)
	fc.c.LocalGet(fc.tmpA)
	fc.c.LocalGet(plan.preGrowIdxLocal)
	fc.c.Op(opI64ExtendI32U)
	fc.c.I64Const(0)
	fc.c.CallRT(rtabi.PutArrayEl)
	fc.emitCheckStatus(0, nil)

	fc.popFrame()
	fc.c.End()

	fc.c.LocalGet(plan.preGrowIdxLocal)
	fc.c.I32Const(1)
	fc.c.Op(opI32Add)
	fc.c.LocalTee(plan.preGrowIdxLocal)
	fc.c.LocalGet(plan.itersLocal)
	fc.c.Op(opI32WrapI64)
	fc.c.Op(opI32LtU)
	fc.c.BrIf(0)

	fc.popFrame()
	fc.c.End()

	// Re-verify fast_array and reload count/valuesPtr/length after growth.
	fc.c.LocalGet(a.objPtrLocal)
	fc.c.Mem(opI32Load8U, 0, fc.abi.OffObjFastArrayByte)
	fc.c.I32Const(int32(fc.abi.MaskObjFastArray))
	fc.c.Op(opI32And)
	fc.c.Op(opI32Eqz)
	fc.c.BrIf(bailDepth)

	fc.c.LocalGet(a.objPtrLocal)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjArrayCount)
	fc.c.LocalSet(a.cntLocal)
	fc.c.LocalGet(a.objPtrLocal)
	fc.c.Mem(opI32Load, 2, fc.abi.OffObjArrayValues)
	fc.c.LocalSet(a.ptrLocal)

	if a.hasLen {
		fc.c.LocalGet(a.objPtrLocal)
		fc.c.Mem(opI32Load, 2, fc.abi.OffObjProp)
		fc.c.Mem(opI64Load, 3, fc.abi.OffPropValue)
		fc.c.LocalSet(a.lenLocal)
		fc.c.LocalGet(a.lenLocal)
		fc.c.U64Const(1 << 32)
		fc.c.Op(opI64GeU)
		fc.c.BrIf(bailDepth)
		fc.c.LocalGet(a.lenLocal)
		fc.c.Op(opI32WrapI64)
		fc.c.LocalSet(a.lenI32Local)
	}

	fc.popFrame()
	fc.c.End()
}

// Multi-Array No-Alias BCE & Post-Mutation Bailout-Free Verification.

// emitDenseArrayNumericPrescan scans a dense array's BCE-proven [lo, hi] index
// range at loop entry, bailing to ctrlLoopBail if any element is non-numeric
// (or non-int32 for specI32). Caller has already verified 0 <= lo <= hi < cnt.
func (fc *funcCompiler) emitDenseArrayNumericPrescan(lp *versionedLoop, rg bceArrayRange) {
	plan := lp.bce
	a := &lp.arrays[rg.arrIdx]

	// A number-only array (aot_num_elems) needs no scan unless the loop
	// speculates int32 elements.
	if !lp.specI32 {
		fc.c.LocalGet(a.objPtrLocal)
		fc.c.Mem(opI32Load8U, 0, fc.abi.OffObjNumElemsByte)
		fc.c.I32Const(int32(fc.abi.MaskObjNumElems))
		fc.c.Op(opI32And)
		fc.c.Op(opI32Eqz)
		fc.c.If(tVoid)
		fc.pushFrame(ctrlIf, -1)

		defer func() {
			fc.popFrame()
			fc.c.End()
		}()
	}

	bailDepth := fc.frameDepth(ctrlLoopBail, lp.header)

	fc.emitLoadLoopVarI64(lp, rg.v, fc.tmpA, bailDepth)
	fc.emitBCEInterval(plan.itersLocal, rg.step, rg.minOff, rg.maxOff)

	fc.c.LocalGet(fc.tmpB)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalSet(plan.prescanIdxLocal)

	fc.c.LocalGet(fc.tmpRes)
	fc.c.Op(opI32WrapI64)
	fc.c.LocalSet(plan.prescanEndLocal)

	fc.c.Loop(tVoid)
	fc.pushFrame(ctrlLoop, -1)

	loopBail := fc.frameDepth(ctrlLoopBail, lp.header)

	fc.c.LocalGet(a.ptrLocal)
	fc.c.LocalGet(plan.prescanIdxLocal)
	fc.c.I32Const(3)
	fc.c.Op(opI32Shl)
	fc.c.Op(opI32Add)
	fc.c.Mem(opI64Load, 3, 0)
	fc.c.LocalSet(fc.tmpA)

	if lp.specI32 {
		fc.c.LocalGet(fc.tmpA)
		fc.c.U64Const(1 << 32)
		fc.c.Op(opI64GeU)
		fc.c.BrIf(loopBail)
	} else {
		fc.emitIsNumber(fc.tmpA)
		fc.c.Op(opI32Eqz)
		fc.c.BrIf(loopBail)
	}

	fc.c.LocalGet(plan.prescanIdxLocal)
	fc.c.LocalGet(plan.prescanEndLocal)
	fc.c.Op(opI32LtU)
	fc.c.If(tVoid)
	fc.c.LocalGet(plan.prescanIdxLocal)
	fc.c.I32Const(1)
	fc.c.Op(opI32Add)
	fc.c.LocalSet(plan.prescanIdxLocal)
	fc.c.Br(1) // continue $scan
	fc.c.End()

	fc.popFrame()
	fc.c.End()
}

type sameIdxReadKey struct {
	arrIdx int
	v      loopVarRef
}

// findSameIndexNonAliasedReads detects post-mutation OpGetArrayEl instructions
// inside a simple 2-block loop body that re-read the exact same read-only array
// and unmodified loop variable key as an earlier pre-mutation OpGetArrayEl.
func (fc *funcCompiler) findSameIndexNonAliasedReads(lp *versionedLoop, bBlk *cfgBlock) map[int]int {
	seenPre := make(map[sameIdxReadKey]bool)
	matched := make(map[int]int) // instIdx -> arrIdx
	keyVar := make([]loopVarRef, fc.cfg.maxStack+4)

	for i := bBlk.start; i < bBlk.end; i++ {
		ci := &fc.cfg.insts[i]
		in := ci.inst
		d := ci.depth

		if in.Op == qjsbc.OpGetArrayEl {
			if arrIdx, ok := lp.arrayInsts[i]; ok && !lp.arrays[arrIdx].hasPut {
				kv := keyVar[d-1]
				if kv.kind != lvNone && lp.types.instIn[i][d-1] == vtInt32 {
					rk := sameIdxReadKey{arrIdx: arrIdx, v: kv}
					if !lp.mutBefore[i] {
						seenPre[rk] = true
					} else if seenPre[rk] {
						matched[i] = arrIdx
					}
				}
			}
		}

		// Invalidate any seenPre entries whose key variable is mutated here.
		if mutV := writtenLoopVarOfInst(in); mutV.kind != lvNone {
			for rk := range seenPre {
				if rk.v == mutV {
					delete(seenPre, rk)
				}
			}
		}

		stepKeyVarStack(ci, keyVar)
	}

	return matched
}

func writtenLoopVarOfInst(in qjsbc.Inst) loopVarRef {
	switch in.Op {
	case qjsbc.OpPutLoc, qjsbc.OpSetLoc, qjsbc.OpPutLocCheck,
		qjsbc.OpPutLocCheckInit, qjsbc.OpSetLocUninitialized,
		qjsbc.OpIncLoc, qjsbc.OpDecLoc, qjsbc.OpAddLoc:
		return loopVarRef{kind: lvLoc, idx: int(in.A)}
	case qjsbc.OpPutArg, qjsbc.OpSetArg:
		return loopVarRef{kind: lvArg, idx: int(in.A)}
	default:
		return loopVarRef{}
	}
}

func stepKeyVarStack(ci *cfgInst, s []loopVarRef) {
	in := ci.inst
	d := ci.depth

	switch in.Op {
	case qjsbc.OpGetLoc, qjsbc.OpGetLocCheck:
		s[d] = loopVarRef{kind: lvLoc, idx: int(in.A)}
	case qjsbc.OpGetArg:
		s[d] = loopVarRef{kind: lvArg, idx: int(in.A)}
	default:
		if !stepStackPerm(in.Op, d, s) {
			pop, _, _ := opStackDelta(in, d, ci.catches)
			base := d - pop

			for k := base; k < ci.afterDepth; k++ {
				s[k] = loopVarRef{}
			}
		}
	}

	for k := ci.afterDepth; k < len(s); k++ {
		s[k] = loopVarRef{}
	}
}

func addUniqueAliasPair(pairs []arrayAliasPair, a, b int) []arrayAliasPair {
	if a == b {
		return pairs
	}

	if a > b {
		a, b = b, a
	}

	for _, p := range pairs {
		if p.a == a && p.b == b {
			return pairs
		}
	}

	return append(pairs, arrayAliasPair{a: a, b: b})
}

// verifyAndBuildPostMutPlan verifies that every instruction executing after an
// OpPutArrayEl in lp is 100% bailout-free (backed by BCE, loop-entry dense
// numeric pre-scans, non-aliasing guards, and/or specI32 range proofs).
func (fc *funcCompiler) verifyAndBuildPostMutPlan(lp *versionedLoop) bool {
	_, bBlk, ok := fc.matchSimple2BlockLoop(lp)
	if !ok {
		return false
	}

	sameIdxReads := fc.findSameIndexNonAliasedReads(lp, bBlk)
	prescanArrs := make([]bool, len(lp.arrays))
	noBailGet := make(map[int]bool)

	var aliasPairs []arrayAliasPair

	hasPostMutPut := false
	needAllPutsCompatible := false

	for _, bID := range lp.bodyBlocks {
		b := fc.cfg.blocks[bID]
		for i := b.start; i < b.end; i++ {
			if !lp.mutBefore[i] {
				continue
			}

			if !fc.verifyOnePostMutInst(
				lp, i, &fc.cfg.insts[i], sameIdxReads,
				prescanArrs, noBailGet, &aliasPairs,
				&hasPostMutPut, &needAllPutsCompatible,
			) {
				return false
			}
		}
	}

	if needAllPutsCompatible && !fc.allLoopArrayPutsNumeric(lp) {
		return false
	}

	lp.hasPostMutOps = true
	lp.hasPostMutPut = hasPostMutPut
	lp.aliasPairs = aliasPairs
	lp.prescanArrs = prescanArrs
	lp.noBailGetInst = noBailGet

	if lp.bce != nil {
		lp.bce.countdownDstArr = -1
	}

	return true
}

func (fc *funcCompiler) allLoopArrayPutsNumeric(lp *versionedLoop) bool {
	for _, bID := range lp.bodyBlocks {
		b := fc.cfg.blocks[bID]
		for i := b.start; i < b.end; i++ {
			ci := &fc.cfg.insts[i]
			if ci.inst.Op != qjsbc.OpPutArrayEl {
				continue
			}

			valT := lp.types.instIn[i][ci.depth-1]
			if lp.specI32 {
				if valT != vtInt32 {
					return false
				}
			} else if !valT.isNum() {
				return false
			}
		}
	}

	return true
}

func (fc *funcCompiler) verifyOnePostMutInst(
	lp *versionedLoop,
	i int,
	ci *cfgInst,
	sameIdxReads map[int]int,
	prescanArrs []bool,
	noBailGet map[int]bool,
	aliasPairs *[]arrayAliasPair,
	hasPostMutPut, needAllPutsCompatible *bool,
) bool {
	in := ci.inst
	d := ci.depth

	switch in.Op {
	case qjsbc.OpPutArrayEl:
		if !lp.isBCEInst(i) {
			return false
		}

		valT := lp.types.instIn[i][d-1]
		if (lp.specI32 && valT != vtInt32) || (!lp.specI32 && !valT.isNum()) {
			return false
		}

		*hasPostMutPut = true

		return true

	case qjsbc.OpGetArrayEl, qjsbc.OpGetArrayEl2:
		return verifyPostMutArrayGet(
			lp, i, sameIdxReads, prescanArrs, noBailGet, aliasPairs, needAllPutsCompatible,
		)

	case qjsbc.OpToPropkey2:
		return lp.types.instIn[i][d-1] == vtInt32

	case qjsbc.OpGetField, qjsbc.OpGetField2:
		_, isSunk := lp.sunkFieldInsts[i]

		return isSunk

	default:
		return fc.verifyPostMutArithInst(lp, i, ci)
	}
}

func verifyPostMutArrayGet(
	lp *versionedLoop,
	i int,
	sameIdxReads map[int]int,
	prescanArrs []bool,
	noBailGet map[int]bool,
	aliasPairs *[]arrayAliasPair,
	needAllPutsCompatible *bool,
) bool {
	if arrIdx, ok := sameIdxReads[i]; ok {
		noBailGet[i] = true

		for wIdx := range lp.arrays {
			if lp.arrays[wIdx].hasPut {
				*aliasPairs = addUniqueAliasPair(*aliasPairs, wIdx, arrIdx)
			}
		}

		return true
	}

	if !lp.isBCEInst(i) {
		return false
	}

	arrIdx := lp.arrayInsts[i]
	prescanArrs[arrIdx] = true
	noBailGet[i] = true
	*needAllPutsCompatible = true

	for wIdx := range lp.arrays {
		if lp.arrays[wIdx].hasPut && wIdx != arrIdx {
			*aliasPairs = addUniqueAliasPair(*aliasPairs, wIdx, arrIdx)
		}
	}

	return true
}

func (fc *funcCompiler) verifyPostMutArithInst(lp *versionedLoop, i int, ci *cfgInst) bool {
	in := ci.inst
	d := ci.depth

	switch in.Op {
	case qjsbc.OpInc, qjsbc.OpDec, qjsbc.OpPostInc, qjsbc.OpPostDec:
		return lp.types.instOut[i][d-1] != vtInt32 ||
			lp.isNoOvfStepInst(i) || lp.hasI32Proof(i, i32ProofNoOvf)

	case qjsbc.OpIncLoc, qjsbc.OpDecLoc:
		idx := int(in.A)

		isI32 := fc.varRepOf(idx) == repI32
		if pIdx, ok := lp.promotedLocMap[idx]; ok {
			isI32 = lp.promoted[pIdx].isI32
		}

		return !isI32 || lp.isSafeNoOvfLoc(idx) || lp.isNoOvfStepInst(i) || lp.hasI32Proof(i, i32ProofNoOvf)

	case qjsbc.OpAdd, qjsbc.OpSub:
		return lp.types.instOut[i][d-2] != vtInt32 || lp.hasI32Proof(i, i32ProofNoOvf)

	case qjsbc.OpAddLoc:
		idx := int(in.A)
		pIdx, ok := lp.promotedLocMap[idx]

		return !ok || !lp.promoted[pIdx].isI32 || lp.hasI32Proof(i, i32ProofNoOvf)

	case qjsbc.OpMul:
		return lp.types.instOut[i][d-2] != vtInt32 || lp.hasI32Proof(i, i32ProofNoOvf|i32ProofNoNegZero)

	case qjsbc.OpNeg:
		return lp.types.instOut[i][d-1] != vtInt32 || lp.hasI32Proof(i, i32ProofNoOvf|i32ProofNoNegZero)

	case qjsbc.OpShr:
		return lp.types.instOut[i][d-2] != vtInt32 || lp.hasI32Proof(i, i32ProofShrNonNeg)

	default:
		return true
	}
}
