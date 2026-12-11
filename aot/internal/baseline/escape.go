package baseline

import (
	"slices"
	"sync/atomic"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
)

const (
	maxVirtualFields = 8
	maxVirtualObjs   = 16
)

var escapeVirtualizedCount atomic.Int64

// VirtualizedObjectCount returns the cumulative number of virtual objects
// scalar-replaced by Tier 1.5 escape analysis across compiled functions.
func VirtualizedObjectCount() int64 {
	return escapeVirtualizedCount.Load()
}

// AnalyzeCtorTemplate statically verifies whether fn is a fixed-shape
// constructor whose body only initializes distinct own properties on `this`
// from constants or formal arguments (with optional falsy-default patterns)
// and returns `this` (via OpReturnUndef or returning `this`).
func AnalyzeCtorTemplate(fn *qjsbc.Func) (*CtorTemplate, bool) {
	if fn == nil || fn.Kind != qjsbc.FuncNormal || fn.IsDerivedCtor {
		return nil, false
	}

	if fn.VarRefCount != 0 || len(fn.ClosureVars) != 0 || len(fn.Insts) == 0 || len(fn.Insts) > maxInlineInsts {
		return nil, false
	}

	insts := fn.Insts
	idx := 0
	thisLoc := -1

	if len(insts) >= 2 && insts[0].Op == qjsbc.OpPushThis && insts[1].Op == qjsbc.OpPutLoc {
		thisLoc = int(insts[1].A)
		idx = 2
	}

	// Optional prefix: `if (!arg_j) arg_j = const_c;`
	var (
		argHasDef [maxVirtualFields]bool
		argDef    [maxVirtualFields]uint64
		ok        bool
	)

	idx, ok = parseCtorDefaultArgPrefix(fn, insts, idx, &argHasDef, &argDef)
	if !ok {
		return nil, false
	}

	var (
		fields []CtorFieldSpec
		putPCs []int
	)

	seenAtom := make(map[qjsbc.AtomID]bool, maxVirtualFields)

	for idx < len(insts) {
		if isCtorReturnTail(insts, idx, thisLoc) {
			break
		}

		if len(fields) >= maxVirtualFields {
			return nil, false
		}

		if !isCtorThisPush(insts[idx], thisLoc) {
			return nil, false
		}

		idx++
		if idx >= len(insts) {
			return nil, false
		}

		spec, nextIdx, ok := parseCtorFieldInit(fn, insts, idx, &argHasDef, &argDef)
		if !ok {
			return nil, false
		}

		if spec.Atom == qjsbc.AtomNull || spec.Atom&qjsbc.AtomTagInt != 0 || seenAtom[spec.Atom] {
			return nil, false
		}

		seenAtom[spec.Atom] = true
		fields = append(fields, spec)
		putPCs = append(putPCs, insts[nextIdx-1].PC)
		idx = nextIdx
	}

	if len(fields) == 0 || !isCtorReturnTail(insts, idx, thisLoc) {
		return nil, false
	}

	return &CtorTemplate{Fields: fields, PutPCs: putPCs}, true
}

func isCtorThisPush(in qjsbc.Inst, thisLoc int) bool {
	if thisLoc >= 0 {
		return in.Op == qjsbc.OpGetLoc && int(in.A) == thisLoc
	}

	return in.Op == qjsbc.OpPushThis
}

func isCtorReturnTail(insts []qjsbc.Inst, idx, thisLoc int) bool {
	if idx == len(insts)-1 && insts[idx].Op == qjsbc.OpReturnUndef {
		return true
	}

	if idx == len(insts)-2 && isCtorThisPush(insts[idx], thisLoc) && insts[idx+1].Op == qjsbc.OpReturn {
		return true
	}

	return false
}

func decodeNonRCConstInst(fn *qjsbc.Func, in qjsbc.Inst) (uint64, bool) {
	switch in.Op {
	case qjsbc.OpPushI32:
		return rtabi.BoxInt32(in.A), true
	case qjsbc.OpUndefined:
		return rtabi.JSUndefined, true
	case qjsbc.OpNull:
		return rtabi.JSNull, true
	case qjsbc.OpPushFalse:
		return rtabi.JSFalse, true
	case qjsbc.OpPushTrue:
		return rtabi.JSTrue, true
	case qjsbc.OpPushConst:
		if int(in.A) < 0 || int(in.A) >= len(fn.CPool) {
			return 0, false
		}

		c := fn.CPool[in.A]
		switch c.Kind {
		case qjsbc.ConstInt32:
			return rtabi.BoxInt32(c.Int), true
		case qjsbc.ConstFloat64:
			return rtabi.BoxFloat64(c.Num), true
		case qjsbc.ConstBool:
			if c.Bool {
				return rtabi.JSTrue, true
			}

			return rtabi.JSFalse, true
		case qjsbc.ConstNull:
			return rtabi.JSNull, true
		case qjsbc.ConstUndefined:
			return rtabi.JSUndefined, true
		default:
			return 0, false
		}
	default:
		return 0, false
	}
}

func parseCtorFieldInit(
	fn *qjsbc.Func,
	insts []qjsbc.Inst,
	idx int,
	argHasDef *[maxVirtualFields]bool,
	argDef *[maxVirtualFields]uint64,
) (CtorFieldSpec, int, bool) {
	if cval, ok := decodeNonRCConstInst(fn, insts[idx]); ok {
		if idx+1 >= len(insts) || insts[idx+1].Op != qjsbc.OpPutField {
			return CtorFieldSpec{}, 0, false
		}

		return CtorFieldSpec{
			Atom:     insts[idx+1].Atom,
			SrcKind:  CtorFieldConst,
			ConstVal: cval,
		}, idx + 2, true
	}

	if insts[idx].Op != qjsbc.OpGetArg {
		return CtorFieldSpec{}, 0, false
	}

	argIdx := int(insts[idx].A)
	if argIdx < 0 || argIdx >= maxVirtualFields || idx+1 >= len(insts) {
		return CtorFieldSpec{}, 0, false
	}

	next := insts[idx+1]

	// Form 1: `this.p = a;` (with optional prefix `if (!a) a = const_c;`)
	if next.Op == qjsbc.OpPutField {
		if argHasDef[argIdx] {
			return CtorFieldSpec{
				Atom:     next.Atom,
				SrcKind:  CtorFieldArgOrConst,
				ArgIdx:   argIdx,
				ConstVal: argDef[argIdx],
			}, idx + 2, true
		}

		return CtorFieldSpec{
			Atom:    next.Atom,
			SrcKind: CtorFieldArg,
			ArgIdx:  argIdx,
		}, idx + 2, true
	}

	if argHasDef[argIdx] {
		return CtorFieldSpec{}, 0, false
	}

	// Form 2: `this.p = a ? a : const_c;`
	if next.Op == qjsbc.OpIfFalse && idx+5 < len(insts) &&
		next.Target == idx+4 &&
		insts[idx+2].Op == qjsbc.OpGetArg && int(insts[idx+2].A) == argIdx &&
		insts[idx+3].Op == qjsbc.OpGoto && insts[idx+3].Target == idx+5 &&
		insts[idx+5].Op == qjsbc.OpPutField {
		if cval, ok := decodeNonRCConstInst(fn, insts[idx+4]); ok {
			return CtorFieldSpec{
				Atom:     insts[idx+5].Atom,
				SrcKind:  CtorFieldArgOrConst,
				ArgIdx:   argIdx,
				ConstVal: cval,
			}, idx + 6, true
		}
	}

	// Form 3: `this.p = a || const_c;`
	if next.Op == qjsbc.OpDup && idx+5 < len(insts) &&
		insts[idx+2].Op == qjsbc.OpIfTrue && insts[idx+2].Target == idx+5 &&
		insts[idx+3].Op == qjsbc.OpDrop &&
		insts[idx+5].Op == qjsbc.OpPutField {
		if cval, ok := decodeNonRCConstInst(fn, insts[idx+4]); ok {
			return CtorFieldSpec{
				Atom:     insts[idx+5].Atom,
				SrcKind:  CtorFieldArgOrConst,
				ArgIdx:   argIdx,
				ConstVal: cval,
			}, idx + 6, true
		}
	}

	return CtorFieldSpec{}, 0, false
}

// resolveCtorTemplate returns ct's verified CtorTemplate, extracting it from
// ct.CtorFn if ct.Template is nil.
func resolveCtorTemplate(ct *SpecCtorTarget) *CtorTemplate {
	if ct == nil {
		return nil
	}

	if ct.Template != nil {
		if len(ct.Template.Fields) > 0 && len(ct.Template.Fields) <= maxVirtualFields {
			return ct.Template
		}

		return nil
	}

	if ct.CtorFn == nil {
		return nil
	}

	tmpl, ok := AnalyzeCtorTemplate(ct.CtorFn)
	if !ok {
		return nil
	}

	return tmpl
}

// inlineFreshObjInfo tracks a private newly-constructed local object inside an
// inlined callee (e.g. Color.add: `var result = new Color(0,0,0); result.red = ...; return result;`).
// Because the object does not escape until OpReturn, writes to its own fields
// do not mutate any pre-existing heap state and abort cleanly if a later guard
// fails before OpReturn.
type inlineFreshObjInfo struct {
	ctorInstIdx int
	locIdx      int
	shapeID     uint32
	putInsts    map[int]uint32 // OpPutField instIdx -> SlotOffset
	getInsts    map[int]uint32 // OpGetField instIdx -> SlotOffset
	nestedCalls map[int]bool   // nested inline call instIdx whose receiver is locIdx
}

// detectInlineFreshObj checks whether prep.cfg allocates one private object
// via OpCallConstructor in block 0, stores it into a write-once local locIdx,
// mutates/reads only its own properties (or calls a this-only nested method on
// it), and returns it without letting it escape before OpReturn.
func detectInlineFreshObj(prep *preparedInline, fb *SpecFeedback, depth int) *inlineFreshObjInfo {
	if depth != 0 || fb == nil || len(fb.Ctors) != 1 || len(prep.cfg.blocks) == 0 {
		return nil
	}

	cfg := prep.cfg
	b0 := cfg.blocks[0]

	var ctorIdx int

	found := false

	for idx := range fb.Ctors {
		ctorIdx = idx
		found = true
	}

	if !found || ctorIdx < b0.start || ctorIdx+1 >= b0.end {
		return nil
	}

	if cfg.insts[ctorIdx].inst.Op != qjsbc.OpCallConstructor || int(cfg.insts[ctorIdx].inst.A) > maxInlineArgs {
		return nil
	}

	ct := fb.Ctors[ctorIdx]
	if ct.ExpectedCtor == 0 || ct.CtorBC == 0 {
		return nil
	}

	putLoc := cfg.insts[ctorIdx+1].inst
	if putLoc.Op != qjsbc.OpPutLoc && putLoc.Op != qjsbc.OpSetLoc {
		return nil
	}

	locIdx := int(putLoc.A)
	if locIdx == prep.thisLoc {
		return nil
	}

	// QuickJS-NG peephole-optimizes `var r = new Ctor(...); r.f = ...;` into
	// `OpCallConstructor; OpSetLoc r`. Expand `OpSetLoc r` on this private CFG
	// copy into the semantically equivalent `OpPutLoc r; OpGetLoc r` so borrow
	// tracking and virtual-object scalar replacement see uniform OpGetLoc uses.
	if putLoc.Op == qjsbc.OpSetLoc {
		if len(cfg.insts) >= maxInlineInsts {
			return nil
		}

		expandFreshSetLoc(prep, ctorIdx+1)
	}

	info := &inlineFreshObjInfo{
		ctorInstIdx: ctorIdx,
		locIdx:      locIdx,
		putInsts:    make(map[int]uint32),
		getInsts:    make(map[int]uint32),
		nestedCalls: make(map[int]bool),
	}

	if !verifyFreshObjUses(prep, fb, info) || info.shapeID == 0 || len(info.putInsts) == 0 {
		return nil
	}

	return info
}

// expandFreshSetLoc rewrites `OpSetLoc k` at setIdx in prep's private CFG into
// `OpPutLoc k; OpGetLoc k`, shifting subsequent instruction indices in blocks,
// branch targets, blockAt, and nested inline maps by +1.
func expandFreshSetLoc(prep *preparedInline, setIdx int) {
	cfg := prep.cfg
	orig := cfg.insts[setIdx]

	putCI := cfgInst{
		inst: qjsbc.Inst{
			Op:     qjsbc.OpPutLoc,
			PC:     orig.inst.PC,
			A:      orig.inst.A,
			Target: -1,
		},
		depth:      orig.depth,
		afterDepth: orig.depth - 1,
		icIndex:    -1,
	}
	getCI := cfgInst{
		inst: qjsbc.Inst{
			Op:     qjsbc.OpGetLoc,
			PC:     orig.inst.PC,
			A:      orig.inst.A,
			Target: -1,
		},
		depth:      orig.depth - 1,
		afterDepth: orig.afterDepth,
		icIndex:    -1,
	}

	newInsts := make([]cfgInst, 0, len(cfg.insts)+1)
	newInsts = append(newInsts, cfg.insts[:setIdx]...)
	newInsts = append(newInsts, putCI, getCI)
	newInsts = append(newInsts, cfg.insts[setIdx+1:]...)

	for i := range newInsts {
		if newInsts[i].inst.Target > setIdx {
			newInsts[i].inst.Target++
		}
	}

	cfg.insts = newInsts

	if len(cfg.blockAt) > setIdx {
		newBlockAt := make([]int, 0, len(cfg.blockAt)+1)
		newBlockAt = append(newBlockAt, cfg.blockAt[:setIdx+1]...)
		newBlockAt = append(newBlockAt, -1)
		newBlockAt = append(newBlockAt, cfg.blockAt[setIdx+1:]...)
		cfg.blockAt = newBlockAt
	}

	for _, b := range cfg.blocks {
		if b.start > setIdx {
			b.start++
		}

		if b.end > setIdx {
			b.end++
		}
	}

	if len(prep.nestedInlines) > 0 {
		shifted := make(map[int]*preparedInline, len(prep.nestedInlines))
		for k, nPrep := range prep.nestedInlines {
			nk := k
			if nk > setIdx {
				nk++
			}

			if nPrep.target.CallInstIdx > setIdx {
				nPrep.target.CallInstIdx++
			}

			if nPrep.target.LookupInstIdx > setIdx {
				nPrep.target.LookupInstIdx++
			}

			shifted[nk] = nPrep
		}

		prep.nestedInlines = shifted
	}

	if len(prep.nestedSkipLkup) > 0 {
		shifted := make(map[int]bool, len(prep.nestedSkipLkup))
		for k, v := range prep.nestedSkipLkup {
			if k > setIdx {
				shifted[k+1] = v
			} else {
				shifted[k] = v
			}
		}

		prep.nestedSkipLkup = shifted
	}
}

func verifyFreshObjUses(prep *preparedInline, fb *SpecFeedback, info *inlineFreshObjInfo) bool {
	cfg := prep.cfg

	for _, b := range cfg.blocks {
		for i := b.start; i < b.end; i++ {
			if i == info.ctorInstIdx+1 {
				continue
			}

			in := cfg.insts[i].inst
			if isWriteToLocal(in, false, info.locIdx) {
				return false
			}

			if in.Op != qjsbc.OpGetLoc || int(in.A) != info.locIdx {
				continue
			}

			if !classifyFreshObjGetLoc(prep, fb, b, i, info) {
				return false
			}
		}
	}

	return true
}

func parseCtorDefaultArgPrefix(
	fn *qjsbc.Func,
	insts []qjsbc.Inst,
	idx int,
	argHasDef *[maxVirtualFields]bool,
	argDef *[maxVirtualFields]uint64,
) (int, bool) {
	for idx+3 < len(insts) {
		in0 := insts[idx]
		in1 := insts[idx+1]

		if in0.Op != qjsbc.OpGetArg || in1.Op != qjsbc.OpIfTrue {
			break
		}

		argIdx := int(in0.A)
		if argIdx < 0 || argIdx >= maxVirtualFields || argHasDef[argIdx] {
			return 0, false
		}

		cval, ok := decodeNonRCConstInst(fn, insts[idx+2])
		if !ok {
			return 0, false
		}

		in3 := insts[idx+3]
		if in3.Op != qjsbc.OpPutArg || int(in3.A) != argIdx || in1.Target != idx+4 {
			return 0, false
		}

		argHasDef[argIdx] = true
		argDef[argIdx] = cval
		idx += 4
	}

	return idx, true
}

func recordFreshObjShape(info *inlineFreshObjInfo, shapeID uint32) bool {
	if shapeID == 0 || shapeID == 0xFFFFFFFF {
		return false
	}

	if info.shapeID == 0 {
		info.shapeID = shapeID

		return true
	}

	return info.shapeID == shapeID
}

func recordFreshObjField(
	fb *SpecFeedback,
	ck *cfgInst,
	k int,
	info *inlineFreshObjInfo,
	dst map[int]uint32,
) bool {
	f, ok := fb.Fields[ck.icIndex]
	if !ok || f.HolderPtr != 0 || !recordFreshObjShape(info, f.ShapeID) {
		return false
	}

	dst[k] = f.SlotOffset

	return true
}

func classifyFreshObjGetLoc(
	prep *preparedInline,
	fb *SpecFeedback,
	b *cfgBlock,
	getIdx int,
	info *inlineFreshObjInfo,
) bool {
	cfg := prep.cfg
	slotD := cfg.insts[getIdx].depth

	// Direct `get_loc r; return` at block exit.
	if getIdx+1 < b.end && cfg.insts[getIdx+1].inst.Op == qjsbc.OpReturn && cfg.insts[getIdx+1].depth == slotD+1 {
		return true
	}

	for k := getIdx + 1; k < b.end; k++ {
		if prep.nestedSkipLkup[k] {
			continue
		}

		ck := &cfg.insts[k]

		if nPrep, ok := prep.nestedInlines[k]; ok {
			return matchFreshObjNestedCall(ck, k, slotD, nPrep, info)
		}

		if ck.inst.Op == qjsbc.OpGetField && ck.depth-1 == slotD {
			return recordFreshObjField(fb, ck, k, info, info.getInsts)
		}

		if ck.inst.Op == qjsbc.OpPutField && ck.depth-2 == slotD {
			return recordFreshObjField(fb, ck, k, info, info.putInsts)
		}

		pop, _, err := opStackDelta(ck.inst, ck.depth, ck.catches)
		if err != nil || ck.depth-pop <= slotD {
			return false
		}
	}

	return false
}

func matchFreshObjNestedCall(
	ck *cfgInst,
	k, slotD int,
	nPrep *preparedInline,
	info *inlineFreshObjInfo,
) bool {
	argc := int(ck.inst.A)
	if (ck.inst.Op != qjsbc.OpCallMethod && ck.inst.Op != qjsbc.OpTailCallMethod) ||
		ck.depth-argc-2 != slotD || len(nPrep.polyArms) != 0 ||
		nPrep.target.Kind != InlineProtoMethod || !nPrep.mutatesOnlyThis {
		return false
	}

	if !recordFreshObjShape(info, nPrep.target.ShapeID) {
		return false
	}

	info.nestedCalls[k] = true

	return true
}

type postMutSlotKind uint8

const (
	pmSlotUnknown postMutSlotKind = iota
	pmSlotThis
	pmSlotNumOrBool
)

// analyzePostMutSafeNumeric checks whether a method whose only heap mutations
// are own-property PutFields on pre-guarded `this` (like Color.prototype.limit)
// can safely execute comparisons/branches/arithmetic after its first PutField
// by pre-validating at entry that all read `this` property slots hold numbers.
func analyzePostMutSafeNumeric(prep *preparedInline, target *SpecInlineTarget) ([]uint32, bool) {
	if target.Kind != InlineProtoMethod && target.Kind != InlineOwnMethod {
		return nil, false
	}

	fb := target.CalleeFeedback
	if fb == nil {
		return nil, false
	}

	cfg := prep.cfg
	numSlots := make(map[uint32]bool)
	hasPut := false

	// Propagate abstract stack slot states across the acyclic DAG so ternary
	// expressions like `this.red = (this.red > 0) ? ... : 0` preserve `this`
	// receiver identity and numeric value guarantees across merge blocks.
	nBlocks := len(cfg.blocks)
	entrySet := make([]bool, nBlocks)
	entryState := make([][]postMutSlotKind, nBlocks)
	entryState[0] = make([]postMutSlotKind, cfg.maxStack+1)
	entrySet[0] = true

	for bIdx, b := range cfg.blocks {
		if !entrySet[bIdx] {
			continue
		}

		st := make([]postMutSlotKind, cfg.maxStack+1)
		copy(st, entryState[bIdx])

		for i := b.start; i < b.end; i++ {
			if prep.nestedSkipLkup[i] || prep.nestedInlines[i] != nil {
				return nil, false
			}

			if !stepPostMutInst(prep, target, fb, b, i, st, numSlots, &hasPut) {
				return nil, false
			}
		}

		for _, succ := range b.succs {
			mergePostMutState(entrySet, entryState, succ.id, st)
		}
	}

	if !hasPut || len(numSlots) == 0 {
		return nil, false
	}

	out := make([]uint32, 0, len(numSlots))
	for off := range numSlots {
		out = append(out, off)
	}

	slices.Sort(out)

	return out, true
}

func mergePostMutState(entrySet []bool, entryState [][]postMutSlotKind, succID int, state []postMutSlotKind) {
	if !entrySet[succID] {
		cp := make([]postMutSlotKind, len(state))
		copy(cp, state)
		entryState[succID] = cp
		entrySet[succID] = true

		return
	}

	dst := entryState[succID]
	for k := range dst {
		if dst[k] != state[k] {
			dst[k] = pmSlotUnknown
		}
	}
}

func stepPostMutInst(
	prep *preparedInline,
	target *SpecInlineTarget,
	fb *SpecFeedback,
	b *cfgBlock,
	i int,
	st []postMutSlotKind,
	numSlots map[uint32]bool,
	hasPut *bool,
) bool {
	cfg := prep.cfg
	ci := &cfg.insts[i]
	in := ci.inst
	d := ci.depth

	switch in.Op {
	case qjsbc.OpPushThis:
		st[d] = pmSlotThis
	case qjsbc.OpGetLoc:
		if int(in.A) != prep.thisLoc {
			return false
		}

		st[d] = pmSlotThis
	case qjsbc.OpPutLoc:
		if i != b.start+1 || b.id != 0 || int(in.A) != prep.thisLoc {
			return false
		}

		st[d-1] = pmSlotUnknown
	case qjsbc.OpPushI32, qjsbc.OpPushFalse, qjsbc.OpPushTrue:
		st[d] = pmSlotNumOrBool
	case qjsbc.OpPushConst:
		k := cfg.fn.CPool[in.A].Kind
		if k != qjsbc.ConstInt32 && k != qjsbc.ConstFloat64 && k != qjsbc.ConstBool {
			return false
		}

		st[d] = pmSlotNumOrBool
	case qjsbc.OpGetField, qjsbc.OpPutField:
		return stepPostMutFieldOp(prep, target, fb, ci, i, st, numSlots, hasPut)
	case qjsbc.OpLt, qjsbc.OpLte, qjsbc.OpGt, qjsbc.OpGte,
		qjsbc.OpAdd, qjsbc.OpSub, qjsbc.OpMul, qjsbc.OpDiv:
		if st[d-2] != pmSlotNumOrBool || st[d-1] != pmSlotNumOrBool {
			return false
		}

		st[d-2] = pmSlotNumOrBool
		st[d-1] = pmSlotUnknown
	case qjsbc.OpNeg, qjsbc.OpPlus, qjsbc.OpLnot, qjsbc.OpReturn:
		if st[d-1] != pmSlotNumOrBool {
			return false
		}
	case qjsbc.OpIfTrue, qjsbc.OpIfFalse:
		if st[d-1] != pmSlotNumOrBool {
			return false
		}

		st[d-1] = pmSlotUnknown
	case qjsbc.OpDrop:
		st[d-1] = pmSlotUnknown
	case qjsbc.OpGoto, qjsbc.OpReturnUndef, qjsbc.OpNop:
	default:
		return false
	}

	return true
}

func stepPostMutFieldOp(
	prep *preparedInline,
	target *SpecInlineTarget,
	fb *SpecFeedback,
	ci *cfgInst,
	i int,
	st []postMutSlotKind,
	numSlots map[uint32]bool,
	hasPut *bool,
) bool {
	d := ci.depth

	f, ok := fb.Fields[ci.icIndex]
	if !ok || f.HolderPtr != 0 || f.ShapeID != target.ShapeID {
		return false
	}

	if ci.inst.Op == qjsbc.OpGetField {
		if st[d-1] != pmSlotThis {
			return false
		}

		numSlots[f.SlotOffset] = true
		st[d-1] = pmSlotNumOrBool

		return true
	}

	if st[d-2] != pmSlotThis || st[d-1] != pmSlotNumOrBool {
		return false
	}

	prep.putPreGuarded[i] = true
	st[d-2] = pmSlotUnknown
	st[d-1] = pmSlotUnknown
	*hasPut = true

	return true
}

// hoistBlock0ArgGuards scans block 0 of prep.cfg and pre-guards any read-only
// formal argument that is unconditionally accessed via an own-property GetField
// or PutField with a single consistent ShapeID. This allows entry-time guarding
// and a single arg->prop pointer load reused across all property accesses.
func hoistBlock0ArgGuards(prep *preparedInline) {
	if len(prep.cfg.blocks) == 0 || prep.target.CalleeFeedback == nil {
		return
	}

	cfg := prep.cfg
	fb := prep.target.CalleeFeedback
	b0 := cfg.blocks[0]

	argShape := make(map[int]uint32)
	argConflict := make(map[int]bool)

	for i := b0.start; i < b0.end; i++ {
		if prep.nestedSkipLkup[i] || prep.nestedInlines[i] != nil {
			continue
		}

		ci := &cfg.insts[i]
		if ci.inst.Op != qjsbc.OpGetField && ci.inst.Op != qjsbc.OpPutField {
			continue
		}

		if ci.icIndex < 0 {
			continue
		}

		f, ok := fb.Fields[ci.icIndex]
		if !ok || f.HolderPtr != 0 || f.ShapeID == 0 || f.ShapeID == 0xFFFFFFFF {
			continue
		}

		recvIdx := i - 1
		if ci.inst.Op == qjsbc.OpPutField {
			recvIdx = findPutFieldReceiverInst(cfg, b0, i)
		}

		if recvIdx < b0.start || cfg.insts[recvIdx].inst.Op != qjsbc.OpGetArg {
			continue
		}

		argIdx := int(cfg.insts[recvIdx].inst.A)
		if !isInlineArgReadOnly(cfg, argIdx) {
			continue
		}

		if prev, exists := argShape[argIdx]; exists && prev != f.ShapeID {
			argConflict[argIdx] = true

			continue
		}

		argShape[argIdx] = f.ShapeID
	}

	for argIdx, sid := range argShape {
		if argConflict[argIdx] {
			continue
		}

		if prev, exists := prep.preGuardArg[argIdx]; !exists || prev == sid {
			prep.preGuardArg[argIdx] = sid
		}
	}
}

// ============================================================================
// Virtual Object Escape Analysis & Scalar Replacement
// ============================================================================

type virtualProducerKind uint8

const (
	vprodNone virtualProducerKind = iota
	vprodDirectCtor
	vprodCtorWithPuts
)

// virtualProducer summarizes an inlined callee that returns a newly allocated
// fixed-shape object suitable for scalar replacement into per-field Wasm locals.
type virtualProducer struct {
	kind          virtualProducerKind
	ctorInstIdx   int
	ctorTarget    SpecCtorTarget
	template      *CtorTemplate
	resultShapeID uint32
	freshLoc      int         // >= 0 for vprodCtorWithPuts
	putToField    map[int]int // callee OpPutField instIdx -> template field index
	getToField    map[int]int // callee OpGetField instIdx -> template field index
	allFieldsNum  bool        // true if every produced field is statically guaranteed non-RC
}

// analyzeVirtualProducer checks whether prep returns a freshly constructed
// object backed by a verified CtorTemplate.
func analyzeVirtualProducer(prep *preparedInline) *virtualProducer {
	if prep == nil || len(prep.polyArms) > 0 || !prep.hasCtorCall || prep.target.CalleeFeedback == nil {
		return nil
	}

	fb := prep.target.CalleeFeedback
	if len(fb.Ctors) != 1 {
		return nil
	}

	var (
		ctorIdx int
		ct      SpecCtorTarget
	)

	for idx, c := range fb.Ctors {
		ctorIdx = idx
		ct = c
	}

	tmpl := resolveCtorTemplate(&ct)
	if tmpl == nil {
		return nil
	}

	cfg := prep.cfg

	// Case 1: direct `OpCallConstructor; OpReturn` (e.g. Vector.add/subtract/multiplyScalar/cross).
	if ctorIdx+1 < len(cfg.insts) && cfg.insts[ctorIdx+1].inst.Op == qjsbc.OpReturn &&
		countReturns(cfg) == 1 && countReturnUndefs(cfg) == 0 {
		allNum := checkCtorArgsGuaranteedNumeric(cfg, ctorIdx, tmpl)

		return &virtualProducer{
			kind:          vprodDirectCtor,
			ctorInstIdx:   ctorIdx,
			ctorTarget:    ct,
			template:      tmpl,
			resultShapeID: ct.ResultShapeID,
			freshLoc:      -1,
			allFieldsNum:  allNum,
		}
	}

	// Case 2: `var r = new Ctor(...); r.f0 = ...; return r;` (e.g. Color.add/multiply/multiplyScalar).
	if prep.freshObj != nil && prep.freshObj.ctorInstIdx == ctorIdx &&
		len(prep.freshObj.nestedCalls) == 0 && countReturnUndefs(cfg) == 0 {
		putToField := make(map[int]int, len(prep.freshObj.putInsts))
		getToField := make(map[int]int, len(prep.freshObj.getInsts))

		for idx, off := range prep.freshObj.putInsts {
			fIdx := int(off / 8)
			if off%8 != 0 || fIdx < 0 || fIdx >= len(tmpl.Fields) {
				return nil
			}

			putToField[idx] = fIdx
		}

		for idx, off := range prep.freshObj.getInsts {
			fIdx := int(off / 8)
			if off%8 != 0 || fIdx < 0 || fIdx >= len(tmpl.Fields) {
				return nil
			}

			getToField[idx] = fIdx
		}

		resShape := ct.ResultShapeID
		if resShape == 0 {
			resShape = prep.freshObj.shapeID
		}

		return &virtualProducer{
			kind:          vprodCtorWithPuts,
			ctorInstIdx:   ctorIdx,
			ctorTarget:    ct,
			template:      tmpl,
			resultShapeID: resShape,
			freshLoc:      prep.freshObj.locIdx,
			putToField:    putToField,
			getToField:    getToField,
			allFieldsNum:  checkFreshPutsGuaranteedNumeric(cfg, ctorIdx, tmpl, putToField),
		}
	}

	return nil
}

func countReturns(cfg *funcCFG) int {
	n := 0

	for i := range cfg.insts {
		if cfg.insts[i].inst.Op == qjsbc.OpReturn {
			n++
		}
	}

	return n
}

func countReturnUndefs(cfg *funcCFG) int {
	n := 0

	for i := range cfg.insts {
		if cfg.insts[i].inst.Op == qjsbc.OpReturnUndef {
			n++
		}
	}

	return n
}

func checkCtorArgsGuaranteedNumeric(cfg *funcCFG, ctorIdx int, tmpl *CtorTemplate) bool {
	ci := &cfg.insts[ctorIdx]
	argc := int(ci.inst.A)
	argBase := ci.depth - argc

	// Find the producing instruction for each constructor argument slot.
	argIsNum := make([]bool, argc)

	for a := range argc {
		slot := argBase + a

		for k := ctorIdx - 1; k >= 0; k-- {
			ck := &cfg.insts[k]
			if ck.afterDepth == slot+1 {
				argIsNum[a] = isGuaranteedNumericResultOp(cfg.fn, ck.inst)

				break
			}

			if ck.afterDepth <= slot {
				break
			}
		}
	}

	for _, f := range tmpl.Fields {
		switch f.SrcKind {
		case CtorFieldConst:
			if f.ConstVal >= rtabi.RefCountThreshold {
				return false
			}
		case CtorFieldArg, CtorFieldArgOrConst:
			if f.ArgIdx >= argc {
				continue // JSUndefined or non-RC ConstVal -> non-RC
			}

			if !argIsNum[f.ArgIdx] {
				return false
			}
		}
	}

	return true
}

func checkFreshPutsGuaranteedNumeric(
	cfg *funcCFG,
	ctorIdx int,
	tmpl *CtorTemplate,
	putToField map[int]int,
) bool {
	if !checkCtorArgsGuaranteedNumeric(cfg, ctorIdx, tmpl) {
		return false
	}

	for putIdx := range putToField {
		if putIdx == 0 || !isGuaranteedNumericResultOp(cfg.fn, cfg.insts[putIdx-1].inst) {
			return false
		}
	}

	return true
}

func isGuaranteedNumericResultOp(fn *qjsbc.Func, in qjsbc.Inst) bool {
	switch in.Op {
	case qjsbc.OpPushI32, qjsbc.OpUndefined, qjsbc.OpNull, qjsbc.OpPushFalse, qjsbc.OpPushTrue,
		qjsbc.OpAdd, qjsbc.OpSub, qjsbc.OpMul, qjsbc.OpDiv, qjsbc.OpMod,
		qjsbc.OpShl, qjsbc.OpSar, qjsbc.OpShr, qjsbc.OpAnd, qjsbc.OpXor, qjsbc.OpOr,
		qjsbc.OpNeg, qjsbc.OpPlus, qjsbc.OpNot, qjsbc.OpLnot,
		qjsbc.OpInc, qjsbc.OpDec,
		qjsbc.OpLt, qjsbc.OpLte, qjsbc.OpGt, qjsbc.OpGte,
		qjsbc.OpEq, qjsbc.OpNeq, qjsbc.OpStrictEq, qjsbc.OpStrictNeq,
		qjsbc.OpIsUndefined, qjsbc.OpIsNull, qjsbc.OpIsUndefinedOrNull:
		return true
	case qjsbc.OpPushConst:
		_, ok := decodeNonRCConstInst(fn, in)

		return ok
	default:
		return false
	}
}
