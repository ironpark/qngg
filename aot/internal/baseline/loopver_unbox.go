package baseline

import (
	"slices"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

// tryBuildSpecUnbox analyzes whether lp qualifies for loop-wide speculative
// i32/f64 unboxing with iteration-start rollback bailout to the fallback loop.
func (fc *funcCompiler) tryBuildSpecUnbox(
	lp *versionedLoop,
	writtenLoc, writtenArg, tdzLoc []bool,
) {
	if fc.cfg.blocks[lp.header].entryDepth != 0 || lp.hasInlinedCall {
		return
	}

	if fc.hasCapturedMutation(writtenLoc, writtenArg) {
		return
	}

	mutBefore, hasPostMutGuard := analyzeLoopMutation(fc.cfg, lp)
	if hasPostMutGuard {
		if _, _, ok := fc.matchSimple2BlockLoop(lp); !ok {
			return
		}
	}

	lp.mutBefore = mutBefore
	fc.collectLoopNumSources(lp, writtenLoc, writtenArg, tdzLoc)

	liveInLoc, liveInArg := computeLoopLiveIn(fc.cfg, lp)
	readOutside := fc.collectLocalsReadOutside(lp)
	lp.safeNoOvfLocs, lp.safeBoundNumSrc = fc.detectSafeNoOvfStepLocs(lp)

	if fc.shouldTrySpecI32(lp, writtenLoc) {
		if fc.tryCommitSpecUnboxWithPostMut(
			lp, true, hasPostMutGuard, writtenLoc, writtenArg, tdzLoc, liveInLoc, liveInArg, readOutside,
		) {
			return
		}
	}

	fc.tryCommitSpecUnboxWithPostMut(
		lp, false, hasPostMutGuard, writtenLoc, writtenArg, tdzLoc, liveInLoc, liveInArg, readOutside,
	)
}

func (fc *funcCompiler) tryCommitSpecUnboxWithPostMut(
	lp *versionedLoop,
	tryI32, hasPostMutGuard bool,
	writtenLoc, writtenArg, tdzLoc, liveInLoc, liveInArg, readOutside []bool,
) bool {
	if !fc.tryCommitSpecUnbox(
		lp, tryI32, hasPostMutGuard, writtenLoc, writtenArg, tdzLoc, liveInLoc, liveInArg, readOutside,
	) {
		return false
	}

	lp.bce = fc.analyzeLoopBCE(lp)
	if tryI32 {
		fc.analyzeLoopI32Ranges(lp)
	}

	if hasPostMutGuard && !fc.verifyAndBuildPostMutPlan(lp) {
		resetLoopSpecUnbox(lp)

		return false
	}

	return true
}

func resetLoopSpecUnbox(lp *versionedLoop) {
	lp.specUnbox = false
	lp.specI32 = false
	lp.coarsenInt = false
	lp.hasPostMutOps = false
	lp.hasPostMutPut = false
	lp.types = nil
	lp.bce = nil
	lp.i32Proof = nil
	lp.promoted = nil
	clear(lp.promotedLocMap)
	clear(lp.promotedArgMap)
	lp.savedMuts = nil
	lp.aliasPairs = nil
	lp.prescanArrs = nil
	lp.noBailGetInst = nil

	for i := range lp.numSources {
		lp.numSources[i].isI32 = false
	}

	for i := range lp.sunkFields {
		lp.sunkFields[i].isI32 = false
	}
}

func (fc *funcCompiler) shouldTrySpecI32(lp *versionedLoop, writtenLoc []bool) bool {
	for i := range lp.objs {
		for j := range lp.objs[i].sites {
			if lp.objs[i].sites[j].specType == vtNum {
				return false
			}
		}
	}

	hasBitOp := false

	for _, bID := range lp.bodyBlocks {
		b := fc.cfg.blocks[bID]
		for i := b.start; i < b.end; i++ {
			in := fc.cfg.insts[i].inst
			switch in.Op {
			case qjsbc.OpAnd, qjsbc.OpOr, qjsbc.OpXor, qjsbc.OpShl, qjsbc.OpSar, qjsbc.OpShr, qjsbc.OpNot:
				hasBitOp = true
			case qjsbc.OpDiv, qjsbc.OpMod, qjsbc.OpPow:
				return false
			case qjsbc.OpPushConst:
				if fc.fn.CPool[in.A].Kind != qjsbc.ConstInt32 {
					return false
				}
			case qjsbc.OpGetLoc, qjsbc.OpGetLocCheck:
				idx := int(in.A)
				if idx >= 0 && idx < fc.fn.VarCount && !writtenLoc[idx] && fc.varRepOf(idx) == repF64 {
					return false
				}
			}
		}
	}

	return hasBitOp
}

// detectSafeNoOvfStepLocs finds loop-counter locals in simple 2-block loops
// whose single trailing OpIncLoc / OpDecLoc cannot overflow int32 because of
// the header's loop-entry guard (e.g. `i >= 0` before `--i`, or `i < a.length`
// / `i < const` / `i < numSource` before `++i`).
func (fc *funcCompiler) detectSafeNoOvfStepLocs(lp *versionedLoop) (safeLoc, safeNumSrc []bool) {
	safeLoc = make([]bool, fc.fn.VarCount)
	safeNumSrc = make([]bool, len(lp.numSources))

	hBlk, _, ok := fc.matchSimple2BlockLoop(lp)
	if !ok || hBlk.end-hBlk.start < 4 {
		return safeLoc, safeNumSrc
	}

	brCI := &fc.cfg.insts[hBlk.end-1]
	if brCI.inst.Op != qjsbc.OpIfFalse || lp.bodySet[hBlk.succs[0].id] {
		return safeLoc, safeNumSrc
	}

	incCount, decCount, otherWrite := fc.countLoopLocSteps(lp)
	fc.markSafeStepHeaderLoc(lp, hBlk, incCount, decCount, otherWrite, safeLoc, safeNumSrc)

	return safeLoc, safeNumSrc
}

func (fc *funcCompiler) countLoopLocSteps(lp *versionedLoop) (incCount, decCount []int, otherWrite []bool) {
	incCount = make([]int, fc.fn.VarCount)
	decCount = make([]int, fc.fn.VarCount)
	otherWrite = make([]bool, fc.fn.VarCount)

	for _, bID := range lp.bodyBlocks {
		b := fc.cfg.blocks[bID]
		for i := b.start; i < b.end; i++ {
			in := fc.cfg.insts[i].inst
			idx := int(in.A)

			if idx < 0 || idx >= fc.fn.VarCount {
				continue
			}

			switch in.Op {
			case qjsbc.OpIncLoc:
				incCount[idx]++
			case qjsbc.OpDecLoc:
				decCount[idx]++
			case qjsbc.OpPutLoc, qjsbc.OpSetLoc, qjsbc.OpPutLocCheck,
				qjsbc.OpPutLocCheckInit, qjsbc.OpSetLocUninitialized, qjsbc.OpAddLoc:
				otherWrite[idx] = true
			}
		}
	}

	return incCount, decCount, otherWrite
}

func (fc *funcCompiler) markSafeStepHeaderLoc(
	lp *versionedLoop,
	hBlk *cfgBlock,
	incCount, decCount []int,
	otherWrite, safeLoc, safeNumSrc []bool,
) {
	cmpOp := fc.cfg.insts[hBlk.end-2].inst.Op
	i0 := fc.cfg.insts[hBlk.start].inst

	if i0.Op != qjsbc.OpGetLoc {
		return
	}

	idx := int(i0.A)
	if idx < 0 || idx >= fc.fn.VarCount || otherWrite[idx] {
		return
	}

	switch hBlk.end - hBlk.start {
	case 4:
		i1 := fc.cfg.insts[hBlk.start+1].inst
		if (cmpOp == qjsbc.OpGte || cmpOp == qjsbc.OpGt) &&
			decCount[idx] == 1 && incCount[idx] == 0 &&
			i1.Op == qjsbc.OpPushI32 && i1.A >= -0x7fffffff {
			safeLoc[idx] = true
		}

		if cmpOp == qjsbc.OpLt && incCount[idx] == 1 && decCount[idx] == 0 {
			if i1.Op == qjsbc.OpPushI32 {
				safeLoc[idx] = true
			} else if nsIdx, ok := lp.numSourceInst[hBlk.start+1]; ok {
				safeLoc[idx] = true
				safeNumSrc[nsIdx] = true
			}
		}
	case 5:
		i2 := fc.cfg.insts[hBlk.start+2].inst
		if cmpOp == qjsbc.OpLt && i2.Op == qjsbc.OpGetLength && incCount[idx] == 1 && decCount[idx] == 0 {
			if _, ok := lp.arrayInsts[hBlk.start+2]; ok {
				safeLoc[idx] = true
			}
		}
	}
}

// matchSimple2BlockLoop returns (header, body, true) iff lp consists of exactly
// two blocks: header branching out on taken (succs[0]) / into body (succs[1]),
// and body unconditionally jumping back to header.
func (fc *funcCompiler) matchSimple2BlockLoop(lp *versionedLoop) (hBlk, bBlk *cfgBlock, ok bool) {
	if len(lp.bodyBlocks) != 2 {
		return nil, nil, false
	}

	hBlk = fc.cfg.blocks[lp.header]
	if len(hBlk.succs) != 2 || lp.bodySet[hBlk.succs[0].id] || !lp.bodySet[hBlk.succs[1].id] {
		return nil, nil, false
	}

	if hBlk.succs[1].id == lp.header {
		return nil, nil, false
	}

	bBlk = fc.cfg.blocks[hBlk.succs[1].id]
	if len(bBlk.succs) != 1 || bBlk.succs[0].id != lp.header {
		return nil, nil, false
	}

	return hBlk, bBlk, true
}

// isSimpleIncDecLocal reports whether every write to local idx inside lp is a
// +/-1 step (OpIncLoc/OpDecLoc or get_loc+inc/dec/post_inc/post_dec+set/put_loc).
func (fc *funcCompiler) isSimpleIncDecLocal(lp *versionedLoop, idx int, allowPostMut bool) bool {
	sawStep := false
	v := loopVarRef{kind: lvLoc, idx: idx}

	for _, bID := range lp.bodyBlocks {
		b := fc.cfg.blocks[bID]
		for i := b.start; i < b.end; i++ {
			in := fc.cfg.insts[i].inst
			if int(in.A) != idx {
				continue
			}

			switch in.Op {
			case qjsbc.OpIncLoc, qjsbc.OpDecLoc:
				sawStep = true
			case qjsbc.OpSetLoc, qjsbc.OpPutLoc, qjsbc.OpPutLocCheck:
				_, stepIdx, ok := fc.matchInlineStepWrite(b, i, v)
				if !ok || (!allowPostMut && lp.mutBefore[stepIdx]) {
					return false
				}

				sawStep = true
			case qjsbc.OpPutLocCheckInit, qjsbc.OpSetLocUninitialized, qjsbc.OpAddLoc:
				return false
			}
		}
	}

	return sawStep
}

func (lp *versionedLoop) isSafeNoOvfLoc(idx int) bool {
	return idx >= 0 && idx < len(lp.safeNoOvfLocs) && lp.safeNoOvfLocs[idx]
}

func (fc *funcCompiler) tryCommitSpecUnbox(
	lp *versionedLoop,
	tryI32, allowPostMut bool,
	writtenLoc, writtenArg, tdzLoc, liveInLoc, liveInArg, readOutside []bool,
) bool {
	candLoc, candI32, candArg, candArgI32 := fc.initSpecUnboxCandidates(
		lp, tryI32, allowPostMut, writtenLoc, writtenArg, tdzLoc, liveInLoc, readOutside,
	)
	candSunkI32 := fc.initSunkFieldI32Candidates(lp, tryI32, allowPostMut)

	var loopTypes *funcTypeInfo

	for {
		var dropped bool

		loopTypes, dropped = fc.runLoopSpecTypeflow(
			lp, tryI32, allowPostMut, candLoc, candI32, candArg, candArgI32, candSunkI32,
		)
		if !dropped {
			break
		}
	}

	if !fc.allMutatedVarsNonRC(writtenLoc, writtenArg, candLoc, candI32, candArg, candArgI32) {
		return false
	}

	if !fc.allSunkFieldStoresNumeric(lp, loopTypes, candSunkI32) {
		return false
	}

	if !fc.checkLoopFastPathPure(lp, loopTypes) {
		return false
	}

	fc.commitSpecUnboxPlan(
		lp, tryI32, loopTypes, writtenLoc, writtenArg,
		liveInLoc, liveInArg, readOutside,
		candLoc, candI32, candArg, candArgI32, candSunkI32,
	)

	return true
}

func (fc *funcCompiler) initSunkFieldI32Candidates(lp *versionedLoop, tryI32, allowPostMut bool) []bool {
	if len(lp.sunkFields) == 0 {
		return nil
	}

	cand := make([]bool, len(lp.sunkFields))
	for sfIdx := range lp.sunkFields {
		if tryI32 || fc.isSimpleIncDecSunkField(lp, sfIdx, allowPostMut) {
			cand[sfIdx] = true
		}
	}

	return cand
}

func (fc *funcCompiler) isSimpleIncDecSunkField(lp *versionedLoop, sfIdx int, allowPostMut bool) bool {
	sawPut := false

	for _, bID := range lp.bodyBlocks {
		b := fc.cfg.blocks[bID]
		for i := b.start; i < b.end; i++ {
			if fc.cfg.insts[i].inst.Op != qjsbc.OpPutField {
				continue
			}

			if got, ok := lp.sunkFieldInsts[i]; !ok || got != sfIdx {
				continue
			}

			if !fc.matchSunkFieldStepPut(lp, b, i, sfIdx, allowPostMut) {
				return false
			}

			sawPut = true
		}
	}

	return sawPut
}

func (fc *funcCompiler) matchSunkFieldStepPut(
	lp *versionedLoop,
	b *cfgBlock,
	putIdx, sfIdx int,
	allowPostMut bool,
) bool {
	stepIdx := putIdx - 1
	if stepIdx >= b.start+2 {
		op := fc.cfg.insts[stepIdx].inst.Op
		if op == qjsbc.OpPerm3 || op == qjsbc.OpInsert2 || op == qjsbc.OpDup {
			stepIdx--
		}
	}

	if stepIdx < b.start+1 || (!allowPostMut && lp.mutBefore[stepIdx]) {
		return false
	}

	stepOp := fc.cfg.insts[stepIdx].inst.Op
	if stepOp != qjsbc.OpInc && stepOp != qjsbc.OpDec &&
		stepOp != qjsbc.OpPostInc && stepOp != qjsbc.OpPostDec {
		return false
	}

	if fc.cfg.insts[stepIdx-1].inst.Op != qjsbc.OpGetField2 {
		return false
	}

	got, ok := lp.sunkFieldInsts[stepIdx-1]

	return ok && got == sfIdx
}

func (fc *funcCompiler) allSunkFieldStoresNumeric(
	lp *versionedLoop,
	types *funcTypeInfo,
	candSunkI32 []bool,
) bool {
	if len(lp.sunkFields) == 0 {
		return true
	}

	for _, bID := range lp.bodyBlocks {
		b := fc.cfg.blocks[bID]
		for i := b.start; i < b.end; i++ {
			ci := &fc.cfg.insts[i]
			if ci.inst.Op != qjsbc.OpPutField {
				continue
			}

			sfIdx, ok := lp.sunkFieldInsts[i]
			if !ok {
				return false
			}

			valT := types.instIn[i][ci.depth-1]
			if candSunkI32[sfIdx] {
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

func (fc *funcCompiler) hasCapturedMutation(writtenLoc, writtenArg []bool) bool {
	for idx, w := range writtenLoc {
		if w {
			if _, isCap := fc.locVarRef[idx]; isCap {
				return true
			}
		}
	}

	for idx, w := range writtenArg {
		if w {
			if _, isCap := fc.argVarRef[idx]; isCap {
				return true
			}
		}
	}

	return false
}

func (fc *funcCompiler) initSpecUnboxCandidates(
	lp *versionedLoop,
	tryI32, allowPostMut bool,
	writtenLoc, writtenArg, tdzLoc, liveInLoc, readOutside []bool,
) (candLoc, candI32, candArg, candArgI32 []bool) {
	candLoc = make([]bool, fc.fn.VarCount)
	candI32 = make([]bool, fc.fn.VarCount)
	candArg = make([]bool, fc.fn.ArgCount)
	candArgI32 = make([]bool, fc.fn.ArgCount)

	for idx, w := range writtenLoc {
		if !w || tdzLoc[idx] {
			continue
		}

		switch fc.varRepOf(idx) {
		case repAny:
			if liveInLoc[idx] || !readOutside[idx] {
				if tryI32 || (liveInLoc[idx] && fc.isSimpleIncDecLocal(lp, idx, allowPostMut)) {
					candI32[idx] = true
				} else {
					candLoc[idx] = true
				}
			}
		case repNonRC:
			if liveInLoc[idx] || (tryI32 && !readOutside[idx]) {
				candI32[idx] = true
			}
		case repF64:
			if (tryI32 && (liveInLoc[idx] || !readOutside[idx])) ||
				(liveInLoc[idx] && fc.isSimpleIncDecLocal(lp, idx, allowPostMut)) {
				candI32[idx] = true
			}
		}
	}

	if tryI32 {
		copy(candArgI32, writtenArg)
	} else {
		copy(candArg, writtenArg)
	}

	return candLoc, candI32, candArg, candArgI32
}

func (fc *funcCompiler) allMutatedVarsNonRC(
	writtenLoc, writtenArg, candLoc, candI32, candArg, candArgI32 []bool,
) bool {
	for idx, w := range writtenLoc {
		if w && fc.varRepOf(idx) == repAny && !candLoc[idx] && !candI32[idx] {
			return false
		}
	}

	for idx, w := range writtenArg {
		if w && !candArg[idx] && !candArgI32[idx] {
			return false
		}
	}

	return true
}

func (fc *funcCompiler) commitSpecUnboxPlan(
	lp *versionedLoop,
	tryI32 bool,
	loopTypes *funcTypeInfo,
	writtenLoc, writtenArg, liveInLoc, liveInArg, readOutside []bool,
	candLoc, candI32, candArg, candArgI32, candSunkI32 []bool,
) {
	lp.specUnbox = true
	lp.specI32 = tryI32
	lp.coarsenInt = !fc.opt.DisableInterrupts && !hasInnerBackedge(fc.cfg, lp)
	lp.types = loopTypes

	if tryI32 {
		for i := range lp.numSources {
			lp.numSources[i].isI32 = true
		}
	}

	for sfIdx, isI32 := range candSunkI32 {
		lp.sunkFields[sfIdx].isI32 = isI32
	}

	for idx, ok := range candLoc {
		if !ok {
			continue
		}

		lp.promotedLocMap[idx] = len(lp.promoted)
		lp.promoted = append(lp.promoted, promotedVar{idx: idx, liveIn: liveInLoc[idx]})
	}

	for idx, ok := range candI32 {
		if !ok {
			continue
		}

		lp.promotedLocMap[idx] = len(lp.promoted)
		lp.promoted = append(lp.promoted, promotedVar{isI32: true, idx: idx, liveIn: liveInLoc[idx]})
	}

	for idx, ok := range candArg {
		if !ok {
			continue
		}

		lp.promotedArgMap[idx] = len(lp.promoted)
		lp.promoted = append(lp.promoted, promotedVar{isArg: true, idx: idx, liveIn: liveInArg[idx] || true})
	}

	for idx, ok := range candArgI32 {
		if !ok {
			continue
		}

		lp.promotedArgMap[idx] = len(lp.promoted)
		lp.promoted = append(lp.promoted, promotedVar{
			isArg:  true,
			isI32:  true,
			idx:    idx,
			liveIn: liveInArg[idx] || true,
		})
	}

	fc.recordSavedMutVars(lp, writtenLoc, writtenArg, liveInLoc, readOutside)
}

func (fc *funcCompiler) recordSavedMutVars(
	lp *versionedLoop,
	writtenLoc, writtenArg, liveInLoc, readOutside []bool,
) {
	for idx, w := range writtenLoc {
		if !w || (!liveInLoc[idx] && !readOutside[idx]) {
			continue
		}

		pIdx := -1
		rep := fc.varRepOf(idx)

		if p, ok := lp.promotedLocMap[idx]; ok {
			pIdx = p
			if lp.promoted[pIdx].isI32 {
				rep = repI32
			} else {
				rep = repF64
			}
		}

		lp.savedMuts = append(lp.savedMuts, savedMutVar{idx: idx, promoted: pIdx, rep: rep})
	}

	for idx, w := range writtenArg {
		if !w {
			continue
		}

		pIdx := lp.promotedArgMap[idx]
		rep := repF64

		if lp.promoted[pIdx].isI32 {
			rep = repI32
		}

		lp.savedMuts = append(lp.savedMuts, savedMutVar{isArg: true, idx: idx, promoted: pIdx, rep: rep})
	}
}

// analyzeLoopMutation computes per-instruction mutBefore flags (true iff an
// OpPutArrayEl may precede inst in the same iteration along an acyclic path
// from lp.header) and reports whether any OpPutArrayEl or speculative guard
// (OpGetArrayEl/OpGetArrayEl2/OpToPropkey2/non-sunk OpGetField) appears after
// a mutation.
func analyzeLoopMutation(cfg *funcCFG, lp *versionedLoop) (mutBefore []bool, hasPostMutGuard bool) {
	mutEntry := make([]bool, len(cfg.blocks))
	mutExit := make([]bool, len(cfg.blocks))
	mutBefore = make([]bool, len(cfg.insts))

	changed := true
	for changed {
		changed = false

		for _, bID := range lp.bodyBlocks {
			b := cfg.blocks[bID]

			mut, postGuard := stepBlockMutation(cfg, lp, b, mutEntry[bID], mutBefore)
			if postGuard {
				hasPostMutGuard = true
			}

			if mut && !mutExit[bID] {
				mutExit[bID] = true
				changed = true
			}

			if mutExit[bID] && propagateBlockMut(lp, b, mutEntry) {
				changed = true
			}
		}
	}

	return mutBefore, hasPostMutGuard
}

func stepBlockMutation(cfg *funcCFG, lp *versionedLoop, b *cfgBlock, mut bool, mutBefore []bool) (bool, bool) {
	postGuard := false

	for i := b.start; i < b.end; i++ {
		if mut {
			mutBefore[i] = true
		}

		switch cfg.insts[i].inst.Op {
		case qjsbc.OpPutArrayEl:
			if mut {
				postGuard = true
			}

			mut = true
		case qjsbc.OpGetArrayEl, qjsbc.OpGetArrayEl2, qjsbc.OpToPropkey2:
			if mut {
				postGuard = true
			}
		case qjsbc.OpGetField:
			if _, isHoisted := lp.objInsts[i]; isHoisted && mut {
				postGuard = true
			}
		}
	}

	return mut, postGuard
}

func propagateBlockMut(lp *versionedLoop, b *cfgBlock, mutEntry []bool) bool {
	changed := false

	for _, succ := range b.succs {
		if succ.id != lp.header && lp.bodySet[succ.id] && !mutEntry[succ.id] {
			mutEntry[succ.id] = true
			changed = true
		}
	}

	return changed
}

func (fc *funcCompiler) collectLoopNumSources(lp *versionedLoop, writtenLoc, writtenArg, tdzLoc []bool) {
	isObjOrArr := make(map[invSource]bool)
	for _, a := range lp.arrays {
		isObjOrArr[a.src] = true
	}

	for _, o := range lp.objs {
		isObjOrArr[o.src] = true
	}

	for _, bID := range lp.bodyBlocks {
		b := fc.cfg.blocks[bID]
		for i := b.start; i < b.end; i++ {
			in := fc.cfg.insts[i].inst

			var src invSource

			switch in.Op {
			case qjsbc.OpGetArg:
				idx := int(in.A)
				if _, isCap := fc.argVarRef[idx]; !isCap && idx >= 0 && idx < len(writtenArg) && !writtenArg[idx] {
					src = invSource{kind: invArg, idx: idx}
				}
			case qjsbc.OpGetLoc, qjsbc.OpGetLocCheck:
				idx := int(in.A)
				if _, isCap := fc.locVarRef[idx]; !isCap && idx >= 0 && idx < len(writtenLoc) &&
					!writtenLoc[idx] && !tdzLoc[idx] && fc.varRepOf(idx) == repAny {
					src = invSource{kind: invLoc, idx: idx}
				}
			case qjsbc.OpGetVarRef:
				src = invSource{kind: invVarRef, idx: int(in.A)}
			}

			if src.kind == invNone || isObjOrArr[src] {
				continue
			}

			nsIdx, ok := lp.numSourceIdx[src]
			if !ok {
				nsIdx = len(lp.numSources)
				lp.numSources = append(lp.numSources, hoistedNumSource{src: src})
				lp.numSourceIdx[src] = nsIdx
			}

			lp.numSourceInst[i] = nsIdx
		}
	}
}

func (fc *funcCompiler) collectLocalsReadOutside(lp *versionedLoop) []bool {
	readOut := make([]bool, fc.fn.VarCount)

	for bID, b := range fc.cfg.blocks {
		if lp.bodySet[bID] {
			continue
		}

		for i := b.start; i < b.end; i++ {
			in := fc.cfg.insts[i].inst
			idx := int(in.A)

			switch in.Op {
			case qjsbc.OpGetLoc, qjsbc.OpGetLocCheck, qjsbc.OpIncLoc, qjsbc.OpDecLoc, qjsbc.OpAddLoc:
				if idx >= 0 && idx < len(readOut) {
					readOut[idx] = true
				}
			}
		}
	}

	return readOut
}

// computeLoopLiveIn computes whether each local/arg can be read inside bodySet
// along a path from lp.header before being written.
func computeLoopLiveIn(cfg *funcCFG, lp *versionedLoop) (liveLoc, liveArg []bool) {
	nBlocks := len(cfg.blocks)
	liveInLoc := make([][]bool, nBlocks)
	liveInArg := make([][]bool, nBlocks)

	for _, bID := range lp.bodyBlocks {
		liveInLoc[bID] = make([]bool, cfg.fn.VarCount)
		liveInArg[bID] = make([]bool, cfg.fn.ArgCount)
	}

	changed := true
	for changed {
		changed = false

		for _, bID := range slices.Backward(lp.bodyBlocks) {
			if updateBlockLiveIn(cfg, lp, bID, liveInLoc, liveInArg) {
				changed = true
			}
		}
	}

	return liveInLoc[lp.header], liveInArg[lp.header]
}

func updateBlockLiveIn(cfg *funcCFG, lp *versionedLoop, bID int, liveInLoc, liveInArg [][]bool) bool {
	b := cfg.blocks[bID]
	loc := make([]bool, cfg.fn.VarCount)
	arg := make([]bool, cfg.fn.ArgCount)

	for _, s := range b.succs {
		if !lp.bodySet[s.id] {
			continue
		}

		orBoolSlice(loc, liveInLoc[s.id])
		orBoolSlice(arg, liveInArg[s.id])
	}

	for i := b.end - 1; i >= b.start; i-- {
		stepInstLiveIn(cfg.insts[i].inst, loc, arg)
	}

	c1 := orBoolSlice(liveInLoc[bID], loc)
	c2 := orBoolSlice(liveInArg[bID], arg)

	return c1 || c2
}

func stepInstLiveIn(in qjsbc.Inst, loc, arg []bool) {
	idx := int(in.A)

	switch in.Op {
	case qjsbc.OpPutLoc, qjsbc.OpSetLoc, qjsbc.OpPutLocCheck, qjsbc.OpPutLocCheckInit,
		qjsbc.OpSetLocUninitialized:
		if idx >= 0 && idx < len(loc) {
			loc[idx] = false
		}
	case qjsbc.OpGetLoc, qjsbc.OpGetLocCheck, qjsbc.OpIncLoc, qjsbc.OpDecLoc, qjsbc.OpAddLoc:
		if idx >= 0 && idx < len(loc) {
			loc[idx] = true
		}
	case qjsbc.OpPutArg, qjsbc.OpSetArg:
		if idx >= 0 && idx < len(arg) {
			arg[idx] = false
		}
	case qjsbc.OpGetArg:
		if idx >= 0 && idx < len(arg) {
			arg[idx] = true
		}
	}
}

func orBoolSlice(dst, src []bool) bool {
	changed := false

	for k := range dst {
		if src[k] && !dst[k] {
			dst[k] = true
			changed = true
		}
	}

	return changed
}

// runLoopSpecTypeflow runs forward type dataflow over lp.bodySet assuming
// hoisted array reads, lengths, numeric sources, and candLoc/candArg are
// unboxed numeric values. Returns (info, droppedAnyCandidate).
func (fc *funcCompiler) runLoopSpecTypeflow(
	lp *versionedLoop,
	tryI32, allowPostMut bool,
	candLoc, candI32, candArg, candArgI32, candSunkI32 []bool,
) (*funcTypeInfo, bool) {
	varRep := buildLoopVarReps(fc.types.varRep, candLoc, candI32)
	entry := fc.solveLoopTypeEntry(lp, tryI32, allowPostMut, varRep, candArg, candArgI32, candSunkI32)

	return fc.materializeLoopTypeInfo(
		lp, tryI32, allowPostMut, varRep, entry, candLoc, candI32, candArg, candArgI32, candSunkI32,
	)
}

func buildLoopVarReps(base []localRep, candLoc, candI32 []bool) []localRep {
	varRep := slices.Clone(base)

	for idx, ok := range candLoc {
		if ok {
			varRep[idx] = repF64
		}
	}

	for idx, ok := range candI32 {
		if ok {
			varRep[idx] = repI32
		}
	}

	return varRep
}

func (fc *funcCompiler) solveLoopTypeEntry(
	lp *versionedLoop,
	tryI32, allowPostMut bool,
	varRep []localRep,
	candArg, candArgI32, candSunkI32 []bool,
) []*typeState {
	cfg := fc.cfg
	initVars := make([]valType, fc.fn.VarCount)

	for i := range fc.fn.VarCount {
		switch varRep[i] {
		case repI32:
			initVars[i] = vtInt32
		case repF64:
			initVars[i] = vtNum
		case repNonRC:
			initVars[i] = vtNonRC
		default:
			initVars[i] = vtAny
		}
	}

	entry := make([]*typeState, len(cfg.blocks))
	entry[lp.header] = &typeState{vars: initVars, stack: make([]valType, 0)}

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
			fc.stepLoopSpecInst(lp, tryI32, allowPostMut, i, &cfg.insts[i], &cur, varRep, candArg, candArgI32, candSunkI32)
		}

		if b.end == b.start {
			continue
		}

		last := &cfg.insts[b.end-1]
		for _, succ := range b.succs {
			if !lp.bodySet[succ.id] {
				continue
			}

			if mergeTypeState(entry, succ.id, cur.vars, cur.stack[:last.afterDepth]) && !inQueue[succ.id] {
				work = append(work, succ.id)
				inQueue[succ.id] = true
			}
		}
	}

	return entry
}

func (fc *funcCompiler) materializeLoopTypeInfo(
	lp *versionedLoop,
	tryI32, allowPostMut bool,
	varRep []localRep,
	entry []*typeState,
	candLoc, candI32, candArg, candArgI32, candSunkI32 []bool,
) (*funcTypeInfo, bool) {
	cfg := fc.cfg
	info := &funcTypeInfo{
		varRep:      varRep,
		blockEntry:  make([][]valType, len(cfg.blocks)),
		instIn:      make([][]valType, len(cfg.insts)),
		instOut:     make([][]valType, len(cfg.insts)),
		instVarIn:   make([]valType, len(cfg.insts)),
		needI32Slot: make([]bool, cfg.maxStack),
		needF64Slot: make([]bool, cfg.maxStack),
	}

	dropped := false

	for _, bID := range lp.bodyBlocks {
		b := cfg.blocks[bID]

		st := entry[bID]
		if st == nil {
			continue
		}

		info.blockEntry[bID] = slices.Clone(st.stack)
		markSlotNeeds(info, st.stack)

		cur := st.clone()

		for i := b.start; i < b.end; i++ {
			ci := &cfg.insts[i]
			info.instIn[i] = slices.Clone(cur.stack[:ci.depth])
			markSlotNeeds(info, info.instIn[i])

			if idx := localOpIndex(ci.inst); idx >= 0 && idx < fc.fn.VarCount {
				info.instVarIn[i] = cur.vars[idx]
			}

			if checkDroppedCandidate(
				lp, tryI32, allowPostMut, i, ci, cur.stack, candLoc, candI32, candArg, candArgI32, candSunkI32,
			) {
				dropped = true
			}

			fc.stepLoopSpecInst(lp, tryI32, allowPostMut, i, ci, &cur, varRep, candArg, candArgI32, candSunkI32)
			info.instOut[i] = slices.Clone(cur.stack[:ci.afterDepth])
			markSlotNeeds(info, info.instOut[i])
		}
	}

	return info, dropped
}

func checkDroppedCandidate(
	lp *versionedLoop,
	tryI32, allowPostMut bool,
	instIdx int,
	ci *cfgInst,
	stack []valType,
	candLoc, candI32, candArg, candArgI32, candSunkI32 []bool,
) bool {
	in := ci.inst
	d := ci.depth
	idx := int(in.A)

	switch in.Op {
	case qjsbc.OpPutLoc, qjsbc.OpSetLoc, qjsbc.OpPutLocCheck:
		return dropLocCandidate(idx, stack[d-1], candLoc, candI32)
	case qjsbc.OpIncLoc, qjsbc.OpDecLoc:
		if idx >= 0 && idx < len(candI32) && candI32[idx] && lp.mutBefore[instIdx] &&
			!lp.isSafeNoOvfLoc(idx) && !allowPostMut {
			candI32[idx] = false

			return true
		}
	case qjsbc.OpAddLoc:
		return dropAddLocCandidate(lp, tryI32, instIdx, idx, stack[d-1], candLoc, candI32)
	case qjsbc.OpPutArg, qjsbc.OpSetArg:
		return dropLocCandidate(idx, stack[d-1], candArg, candArgI32)
	case qjsbc.OpPutField:
		if sfIdx, ok := lp.sunkFieldInsts[instIdx]; ok && sfIdx < len(candSunkI32) &&
			candSunkI32[sfIdx] && stack[d-1] != vtInt32 {
			candSunkI32[sfIdx] = false

			return true
		}
	}

	return false
}

func dropLocCandidate(idx int, topT valType, candF64, candI32 []bool) bool {
	if idx >= 0 && idx < len(candF64) && candF64[idx] && !topT.isNum() {
		candF64[idx] = false

		return true
	}

	if idx >= 0 && idx < len(candI32) && candI32[idx] && topT != vtInt32 {
		candI32[idx] = false

		return true
	}

	return false
}

func dropAddLocCandidate(
	lp *versionedLoop,
	tryI32 bool,
	instIdx, idx int,
	topT valType,
	candLoc, candI32 []bool,
) bool {
	if idx >= 0 && idx < len(candLoc) && candLoc[idx] && !topT.isNum() {
		candLoc[idx] = false

		return true
	}

	if idx >= 0 && idx < len(candI32) && candI32[idx] &&
		(!tryI32 || topT != vtInt32 || lp.mutBefore[instIdx]) {
		candI32[idx] = false

		return true
	}

	return false
}

func (fc *funcCompiler) stepLoopSpecInst(
	lp *versionedLoop,
	tryI32, allowPostMut bool,
	instIdx int,
	ci *cfgInst,
	cur *typeState,
	varRep []localRep,
	candArg, candArgI32, candSunkI32 []bool,
) {
	in := ci.inst
	d := ci.depth

	var inA, inB valType
	if d >= 2 {
		inA = cur.stack[d-2]
	}

	if d >= 1 {
		inB = cur.stack[d-1]
	}

	stepTypeInst(fc.fn, instIdx, ci, cur, fc.locVarRef, varRep, nil, fc.specFieldType)
	applyLoopSpecOverrides(
		lp, tryI32, allowPostMut, instIdx, in, d, inA, inB, cur, varRep, candArg, candArgI32, candSunkI32,
	)
}

func applyLoopSpecOverrides(
	lp *versionedLoop,
	tryI32, allowPostMut bool,
	instIdx int,
	in qjsbc.Inst,
	d int,
	inA, inB valType,
	cur *typeState,
	varRep []localRep,
	candArg, candArgI32, candSunkI32 []bool,
) {
	if applyLoopSpecVarOverrides(lp, tryI32, allowPostMut, instIdx, in, d, inB, cur, varRep, candArg, candArgI32) {
		return
	}

	if applyLoopSpecFieldOverride(lp, instIdx, in.Op, d, cur, candSunkI32) {
		return
	}

	arrOut := vtNum
	if tryI32 {
		arrOut = vtInt32
	}

	switch in.Op {
	case qjsbc.OpGetArrayEl:
		if _, ok := lp.arrayInsts[instIdx]; ok {
			cur.stack[d-2] = arrOut
		}
	case qjsbc.OpGetArrayEl2:
		if _, ok := lp.arrayInsts[instIdx]; ok {
			cur.stack[d-1] = arrOut
		}
	case qjsbc.OpGetLength:
		if _, ok := lp.arrayInsts[instIdx]; ok {
			cur.stack[d-1] = vtInt32
		}
	case qjsbc.OpToPropkey2:
		if lp.propkeyInst[instIdx] && inB.isNonRC() {
			cur.stack[d-1] = vtInt32
		}
	case qjsbc.OpAdd, qjsbc.OpSub, qjsbc.OpMul, qjsbc.OpShr:
		if tryI32 && inA == vtInt32 && inB == vtInt32 && !lp.mutBefore[instIdx] {
			cur.stack[d-2] = vtInt32
		}
	case qjsbc.OpNeg:
		if tryI32 && inB == vtInt32 && !lp.mutBefore[instIdx] {
			cur.stack[d-1] = vtInt32
		}
	case qjsbc.OpInc, qjsbc.OpDec:
		if inB == vtInt32 && (!lp.mutBefore[instIdx] || allowPostMut) {
			cur.stack[d-1] = vtInt32
		}
	case qjsbc.OpPostInc, qjsbc.OpPostDec:
		if inB == vtInt32 && (!lp.mutBefore[instIdx] || allowPostMut) {
			cur.stack[d-1] = vtInt32
			cur.stack[d] = vtInt32
		}
	}
}

func applyLoopSpecFieldOverride(
	lp *versionedLoop,
	instIdx int,
	op qjsbc.Op,
	d int,
	cur *typeState,
	candSunkI32 []bool,
) bool {
	switch op {
	case qjsbc.OpGetField:
		if sfIdx, ok := lp.sunkFieldInsts[instIdx]; ok {
			if boolSliceAt(candSunkI32, sfIdx) {
				cur.stack[d-1] = vtInt32
			} else {
				cur.stack[d-1] = vtNum
			}
		} else if ref, ok := lp.objInsts[instIdx]; ok {
			if st := lp.objs[ref.objIdx].sites[ref.siteIdx].specType; st != vtBot {
				cur.stack[d-1] = st
			}
		}

		return true
	case qjsbc.OpGetField2:
		if sfIdx, ok := lp.sunkFieldInsts[instIdx]; ok {
			if boolSliceAt(candSunkI32, sfIdx) {
				cur.stack[d] = vtInt32
			} else {
				cur.stack[d] = vtNum
			}
		}

		return true
	default:
		return false
	}
}

func applyLoopSpecVarOverrides(
	lp *versionedLoop,
	tryI32, allowPostMut bool,
	instIdx int,
	in qjsbc.Inst,
	d int,
	inTopT valType,
	cur *typeState,
	varRep []localRep,
	candArg, candArgI32 []bool,
) bool {
	idx := int(in.A)
	nsOut := vtNum

	if tryI32 {
		nsOut = vtInt32
	}

	switch in.Op {
	case qjsbc.OpGetLoc, qjsbc.OpGetLocCheck:
		applyLoopSpecGetLocOverride(lp, instIdx, idx, d, nsOut, cur, varRep)

		return true
	case qjsbc.OpIncLoc, qjsbc.OpDecLoc:
		if idx >= 0 && idx < len(varRep) && varRep[idx] == repI32 &&
			(!lp.mutBefore[instIdx] || lp.isSafeNoOvfLoc(idx) || allowPostMut) {
			cur.vars[idx] = vtInt32
		}

		return true
	case qjsbc.OpAddLoc:
		if tryI32 && idx >= 0 && idx < len(varRep) && varRep[idx] == repI32 &&
			inTopT == vtInt32 && !lp.mutBefore[instIdx] {
			cur.vars[idx] = vtInt32
		}

		return true
	case qjsbc.OpGetArg:
		applyLoopSpecGetArgOverride(lp, instIdx, idx, d, nsOut, cur, candArg, candArgI32)

		return true
	case qjsbc.OpSetArg:
		if boolSliceAt(candArgI32, idx) || boolSliceAt(candArg, idx) {
			cur.stack[d-1] = inTopT
		}

		return true
	case qjsbc.OpGetVarRef:
		if lp.hasNumSourceInst(instIdx) {
			cur.stack[d] = nsOut
		}

		return true
	default:
		return false
	}
}

func boolSliceAt(s []bool, idx int) bool {
	return idx >= 0 && idx < len(s) && s[idx]
}

func applyLoopSpecGetLocOverride(
	lp *versionedLoop,
	instIdx, idx, d int,
	nsOut valType,
	cur *typeState,
	varRep []localRep,
) {
	if idx < 0 || idx >= len(varRep) {
		return
	}

	switch varRep[idx] {
	case repI32:
		cur.stack[d] = vtInt32
	case repF64:
		cur.stack[d] = vtNum
	default:
		if lp.hasNumSourceInst(instIdx) {
			cur.stack[d] = nsOut
		}
	}
}

func applyLoopSpecGetArgOverride(
	lp *versionedLoop,
	instIdx, idx, d int,
	nsOut valType,
	cur *typeState,
	candArg, candArgI32 []bool,
) {
	switch {
	case boolSliceAt(candArgI32, idx):
		cur.stack[d] = vtInt32
	case boolSliceAt(candArg, idx):
		cur.stack[d] = vtNum
	case lp.hasNumSourceInst(instIdx):
		cur.stack[d] = nsOut
	}
}

func (lp *versionedLoop) hasNumSourceInst(instIdx int) bool {
	_, ok := lp.numSourceInst[instIdx]

	return ok
}

// checkLoopFastPathPure verifies that no instruction in lp.bodySet can trigger
// arbitrary JS execution (valueOf/toString/getter/setter) on its fast path.
func (fc *funcCompiler) checkLoopFastPathPure(lp *versionedLoop, types *funcTypeInfo) bool {
	for _, bID := range lp.bodyBlocks {
		b := fc.cfg.blocks[bID]
		for i := b.start; i < b.end; i++ {
			if !isLoopInstFastPathPure(lp, i, &fc.cfg.insts[i], types.instIn[i]) {
				return false
			}
		}
	}

	return true
}

func isLoopInstFastPathPure(lp *versionedLoop, instIdx int, ci *cfgInst, inT []valType) bool {
	d := ci.depth

	switch ci.inst.Op {
	case qjsbc.OpGetVar, qjsbc.OpGetVarUndef, qjsbc.OpGetVarRefCheck:
		return false
	case qjsbc.OpGetArrayEl, qjsbc.OpGetArrayEl2, qjsbc.OpPutArrayEl, qjsbc.OpGetLength:
		_, ok := lp.arrayInsts[instIdx]

		return ok
	case qjsbc.OpGetField:
		if _, ok := lp.objInsts[instIdx]; ok {
			return true
		}

		_, ok := lp.sunkFieldInsts[instIdx]

		return ok
	case qjsbc.OpGetField2, qjsbc.OpPutField:
		_, ok := lp.sunkFieldInsts[instIdx]

		return ok
	case qjsbc.OpToPropkey2:
		return lp.propkeyInst[instIdx] && inT[d-1].isNonRC()
	case qjsbc.OpAdd, qjsbc.OpSub, qjsbc.OpMul, qjsbc.OpDiv, qjsbc.OpMod, qjsbc.OpPow,
		qjsbc.OpShl, qjsbc.OpSar, qjsbc.OpShr, qjsbc.OpAnd, qjsbc.OpXor, qjsbc.OpOr,
		qjsbc.OpLt, qjsbc.OpLte, qjsbc.OpGt, qjsbc.OpGte,
		qjsbc.OpEq, qjsbc.OpNeq, qjsbc.OpStrictEq, qjsbc.OpStrictNeq:
		return inT[d-2].isNonRC() && inT[d-1].isNonRC()
	case qjsbc.OpNeg, qjsbc.OpPlus, qjsbc.OpInc, qjsbc.OpDec,
		qjsbc.OpPostInc, qjsbc.OpPostDec, qjsbc.OpNot, qjsbc.OpLnot,
		qjsbc.OpIfFalse, qjsbc.OpIfTrue, qjsbc.OpAddLoc:
		return inT[d-1].isNonRC()
	default:
		return true
	}
}
