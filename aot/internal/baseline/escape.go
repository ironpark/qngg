package baseline

import (
	"slices"
	"sync/atomic"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

const (
	maxVirtualFields = 8
	maxVirtualObjs   = 8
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
		return BoxInt32(in.A), true
	case qjsbc.OpUndefined:
		return JSUndefined, true
	case qjsbc.OpNull:
		return JSNull, true
	case qjsbc.OpPushFalse:
		return JSFalse, true
	case qjsbc.OpPushTrue:
		return JSTrue, true
	case qjsbc.OpPushConst:
		if int(in.A) < 0 || int(in.A) >= len(fn.CPool) {
			return 0, false
		}

		c := fn.CPool[in.A]
		switch c.Kind {
		case qjsbc.ConstInt32:
			return BoxInt32(c.Int), true
		case qjsbc.ConstFloat64:
			return BoxFloat64(c.Num), true
		case qjsbc.ConstBool:
			if c.Bool {
				return JSTrue, true
			}

			return JSFalse, true
		case qjsbc.ConstNull:
			return JSNull, true
		case qjsbc.ConstUndefined:
			return JSUndefined, true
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
			if f.ConstVal >= RefCountThreshold {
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

// virtualArgBinding describes how one parameter (`this` or formal argIdx) of a
// consumer inlined callee maps onto a caller-level virtual object.
type virtualArgBinding struct {
	vobjID      int
	vobj        *virtualObjSpec
	instToField map[int]int  // callee instIdx (GetField/PutField) -> field index
	truthyInsts map[int]bool // callee instIdx (IfTrue/IfFalse/Lnot) consuming virtual obj
	isNullInsts map[int]bool // callee instIdx (IsNull/IsUndefined/IsUndefinedOrNull)
	mutatesObj  bool         // true if callee executes PutField on this virtual obj
	isLastUse   bool
}

type virtualConsumerPlan struct {
	thisBind *virtualArgBinding
	argBinds map[int]*virtualArgBinding
	allVObjs []*virtualObjSpec
}

// fusedVirtualReturnTail describes a pure scalar tail in the caller basic block
// immediately following a virtual producer call and ending at OpReturn, e.g.:
//
//	var d = v1.subtract(v2);
//	return d.x * d.x + d.y * d.y + d.z * d.z;
type fusedVirtualReturnTail struct {
	startIdx    int         // prodCallIdx + 1
	retIdx      int         // OpReturn inst index
	localIdx    int         // >= 0 if stored via PutLoc at prodCallIdx+1, else -1
	fieldGets   map[int]int // caller OpGetField instIdx -> field index
	fieldPuts   map[int]int // caller OpPutField instIdx -> field index
	skipGetLoc  map[int]bool
	mutatesVObj bool
}

// fusedVirtualGetField describes an immediate `call().prop` field read right
// after a virtual producer call (stack-only).
type fusedVirtualGetField struct {
	getFieldIdx int
	fieldIdx    int
}

// virtualObjSpec describes one caller-level non-escaping virtual object
// replaced by per-field Wasm locals.
type virtualObjSpec struct {
	id             int
	prodCallIdx    int
	prod           *virtualProducer
	localIdx       int // >= 0 if held in a caller local, else -1 (stack-only)
	lastUseCallIdx int
	isDeadDrop     bool
	fusedGet       *fusedVirtualGetField
	fusedRet       *fusedVirtualReturnTail
}

// matchTemplateField resolves a property access (Atom + SlotOffset + ShapeID)
// against a virtual object's CtorTemplate and expected ResultShapeID.
func matchTemplateField(
	tmpl *CtorTemplate,
	resultShapeID uint32,
	atom qjsbc.AtomID,
	fb SpecFieldFeedback,
	hasFB bool,
) (int, bool) {
	if hasFB {
		fIdx, ok, reject := matchTemplateFieldByFB(tmpl, resultShapeID, atom, fb)
		if ok {
			return fIdx, true
		}

		if reject {
			return -1, false
		}
	}

	if atom == qjsbc.AtomNull || (tmpl.CrossFile && atom >= qjsbc.FirstLocalAtom) {
		return -1, false
	}

	for i, f := range tmpl.Fields {
		if f.Atom == atom {
			return i, true
		}
	}

	return -1, false
}

func matchTemplateFieldByFB(
	tmpl *CtorTemplate,
	resultShapeID uint32,
	atom qjsbc.AtomID,
	fb SpecFieldFeedback,
) (int, bool, bool) {
	if fb.HolderPtr != 0 || fb.ShapeID == 0 || fb.ShapeID == 0xFFFFFFFF {
		return -1, false, true
	}

	if resultShapeID != 0 && fb.ShapeID != resultShapeID {
		return -1, false, true
	}

	if fb.SlotOffset%8 != 0 {
		return -1, false, false
	}

	fIdx := int(fb.SlotOffset / 8)
	if fIdx < 0 || fIdx >= len(tmpl.Fields) {
		return -1, false, false
	}

	if !tmpl.CrossFile {
		if atom == qjsbc.AtomNull || tmpl.Fields[fIdx].Atom == atom {
			return fIdx, true, false
		}

		return -1, false, false
	}

	if resultShapeID != 0 || (atom != qjsbc.AtomNull && atom < qjsbc.FirstLocalAtom && tmpl.Fields[fIdx].Atom == atom) {
		return fIdx, true, false
	}

	return -1, false, false
}

// checkCalleeParamVirtualSafe proves that consumer never lets parameter pSlot
// (`-1` for `this`, `>= 0` for formal arg pSlot) escape and maps every property
// access on it to its CtorTemplate field index.
func checkCalleeParamVirtualSafe(
	callerCfg *funcCFG,
	consumer *preparedInline,
	pSlot int,
	prod *virtualProducer,
) (*virtualArgBinding, bool) {
	if consumer == nil || len(consumer.polyArms) > 0 || consumer.cfg == nil || prod == nil || prod.template == nil {
		return nil, false
	}

	tmpl := prod.template
	resultShapeID := prod.resultShapeID

	if pSlot == -1 {
		if !verifyVirtualThisConsumer(callerCfg, consumer, prod) {
			return nil, false
		}
	} else {
		if pSlot >= consumer.cfg.fn.ArgCount {
			// Extra argument ignored by callee -> trivially safe and unused!
			return &virtualArgBinding{
				instToField: make(map[int]int),
				truthyInsts: make(map[int]bool),
				isNullInsts: make(map[int]bool),
			}, true
		}

		if !isInlineArgReadOnly(consumer.cfg, pSlot) {
			return nil, false
		}
	}

	cfg := consumer.cfg
	fb := consumer.target.CalleeFeedback

	bind := &virtualArgBinding{
		instToField: make(map[int]int),
		truthyInsts: make(map[int]bool),
		isNullInsts: make(map[int]bool),
	}

	for _, b := range cfg.blocks {
		// Cold throw leaf blocks emit `br $inline_abort` directly without
		// executing their instructions, triggering materialization first.
		if consumer.coldThrowBlocks[b.id] {
			continue
		}

		if !scanBlockCalleeParamUses(consumer, b, pSlot, tmpl, resultShapeID, fb, bind) {
			return nil, false
		}
	}

	return bind, true
}

func verifyVirtualThisConsumer(callerCfg *funcCFG, consumer *preparedInline, prod *virtualProducer) bool {
	if consumer.target.Kind != InlineProtoMethod || !consumer.deferLookup {
		return false
	}

	if prod.resultShapeID != 0 {
		return consumer.target.ShapeID == prod.resultShapeID
	}

	// Without an explicit ResultShapeID, prove directly that the method lives
	// on the constructor's own ExpectedProto and is not shadowed by any own
	// field written by the constructor template.
	if prod.ctorTarget.ExpectedProto == 0 ||
		uint32(prod.ctorTarget.ExpectedProto) != consumer.target.HolderPtr {
		return false
	}

	if prod.template.CrossFile {
		return false
	}

	lkIdx := consumer.target.LookupInstIdx
	if callerCfg == nil || lkIdx < 0 || lkIdx >= len(callerCfg.insts) {
		return false
	}

	methodAtom := callerCfg.insts[lkIdx].inst.Atom
	if methodAtom == qjsbc.AtomNull {
		return false
	}

	for _, f := range prod.template.Fields {
		if f.Atom == methodAtom {
			return false
		}
	}

	return true
}

func scanBlockCalleeParamUses(
	consumer *preparedInline,
	b *cfgBlock,
	pSlot int,
	tmpl *CtorTemplate,
	resultShapeID uint32,
	fb *SpecFeedback,
	bind *virtualArgBinding,
) bool {
	cfg := consumer.cfg
	start := b.start

	if b.id == 0 && consumer.thisLoc >= 0 {
		start += 2
	}

	for i := start; i < b.end; i++ {
		if consumer.nestedSkipLkup[i] || consumer.nestedInlines[i] != nil {
			continue
		}

		ci := &cfg.insts[i]

		var isMatch bool
		if pSlot == -1 {
			isMatch = isInlineThisPush(consumer, ci.inst)
		} else {
			isMatch = ci.inst.Op == qjsbc.OpGetArg && int(ci.inst.A) == pSlot
		}

		if !isMatch {
			continue
		}

		if !classifyCalleeParamUse(consumer, b, i, ci.depth, tmpl, resultShapeID, fb, bind) {
			return false
		}
	}

	return true
}

func matchCalleeParamField(
	ck *cfgInst,
	tmpl *CtorTemplate,
	resultShapeID uint32,
	fb *SpecFeedback,
) (int, bool) {
	var (
		f     SpecFieldFeedback
		hasFB bool
	)

	if fb != nil && ck.icIndex >= 0 {
		f, hasFB = fb.Fields[ck.icIndex]
	}

	return matchTemplateField(tmpl, resultShapeID, ck.inst.Atom, f, hasFB)
}

func classifyCalleeParamUse(
	consumer *preparedInline,
	b *cfgBlock,
	pushIdx, slotD int,
	tmpl *CtorTemplate,
	resultShapeID uint32,
	fb *SpecFeedback,
	bind *virtualArgBinding,
) bool {
	cfg := consumer.cfg

	for k := pushIdx + 1; k < b.end; k++ {
		if consumer.nestedSkipLkup[k] || consumer.nestedInlines[k] != nil {
			return false
		}

		ck := &cfg.insts[k]

		done, ok := classifyCalleeParamUseAt(ck, k, slotD, tmpl, resultShapeID, fb, bind)
		if done {
			return ok
		}

		pop, _, err := opStackDelta(ck.inst, ck.depth, ck.catches)
		if err != nil || ck.depth-pop <= slotD {
			return false
		}
	}

	return false
}

func classifyCalleeParamUseAt(
	ck *cfgInst,
	k, slotD int,
	tmpl *CtorTemplate,
	resultShapeID uint32,
	fb *SpecFeedback,
	bind *virtualArgBinding,
) (done, ok bool) {
	switch ck.inst.Op {
	case qjsbc.OpGetField:
		if ck.depth-1 == slotD {
			fIdx, matched := matchCalleeParamField(ck, tmpl, resultShapeID, fb)
			if !matched {
				return true, false
			}

			bind.instToField[k] = fIdx

			return true, true
		}
	case qjsbc.OpPutField:
		if ck.depth-2 == slotD {
			fIdx, matched := matchCalleeParamField(ck, tmpl, resultShapeID, fb)
			if !matched {
				return true, false
			}

			bind.instToField[k] = fIdx
			bind.mutatesObj = true

			return true, true
		}
	case qjsbc.OpIfTrue, qjsbc.OpIfFalse, qjsbc.OpLnot:
		if ck.depth-1 == slotD {
			bind.truthyInsts[k] = true

			return true, true
		}
	case qjsbc.OpIsUndefined, qjsbc.OpIsNull, qjsbc.OpIsUndefinedOrNull:
		if ck.depth-1 == slotD {
			bind.isNullInsts[k] = true

			return true, true
		}
	case qjsbc.OpDrop:
		if ck.depth-1 == slotD {
			return true, true
		}
	}

	return false, false
}

// analyzeCallerEscape runs caller-level escape analysis over all validated
// inlined call sites in byCall, identifying non-escaping virtual objects across
// chained inlined calls, local-held multi-use variables, dead drops, immediate
// GetField accesses, and fused scalar return tails.
func analyzeCallerEscape(
	cfg *funcCFG,
	byCall map[int]*preparedInline,
	skipLookup map[int]bool,
	fb *SpecFeedback,
) []*virtualObjSpec {
	if len(byCall) == 0 {
		return nil
	}

	callIdxs := make([]int, 0, len(byCall))
	for idx := range byCall {
		callIdxs = append(callIdxs, idx)
	}

	slices.Sort(callIdxs)

	// Map instruction index -> enclosing basic block for fast lookup.
	instBlock := make([]*cfgBlock, len(cfg.insts))
	for _, b := range cfg.blocks {
		for i := b.start; i < b.end; i++ {
			instBlock[i] = b
		}
	}

	capturedLoc := make(map[int]bool)

	if len(cfg.fn.VarDefs) == cfg.fn.ArgCount+cfg.fn.VarCount && cfg.fn.VarRefCount > 0 {
		for i := range cfg.fn.VarCount {
			if cfg.fn.VarDefs[cfg.fn.ArgCount+i].IsCaptured {
				capturedLoc[i] = true
			}
		}
	}

	var vobjs []*virtualObjSpec

	usedLocal := make(map[int]bool)

	for _, prodCallIdx := range callIdxs {
		if len(vobjs) >= maxVirtualObjs {
			break
		}

		prodPrep := byCall[prodCallIdx]
		if prodPrep == nil || prodPrep.vprod == nil || len(prodPrep.polyArms) > 0 {
			continue
		}

		b := instBlock[prodCallIdx]
		if b == nil || len(cfg.insts[prodCallIdx].catches) > 0 {
			continue
		}

		vobj := tryEliminateProducer(
			cfg, b, prodCallIdx, prodPrep, byCall, skipLookup, fb, capturedLoc, usedLocal, len(vobjs),
		)
		if vobj != nil {
			prodPrep.vobjOut = vobj
			vobjs = append(vobjs, vobj)
		}
	}

	if len(vobjs) > 0 {
		escapeVirtualizedCount.Add(int64(len(vobjs)))
	}

	return vobjs
}

func tryEliminateProducer(
	cfg *funcCFG,
	b *cfgBlock,
	prodCallIdx int,
	prodPrep *preparedInline,
	byCall map[int]*preparedInline,
	skipLookup map[int]bool,
	fb *SpecFeedback,
	capturedLoc map[int]bool,
	usedLocal map[int]bool,
	nextID int,
) *virtualObjSpec {
	callCI := &cfg.insts[prodCallIdx]
	if callCI.inst.Op == qjsbc.OpTailCall || callCI.inst.Op == qjsbc.OpTailCallMethod {
		return nil
	}

	argc := int(callCI.inst.A)
	hasThis := callCI.inst.Op == qjsbc.OpCallMethod
	prodSlot := callCI.depth - argc - 1

	if hasThis {
		prodSlot = callCI.depth - argc - 2
	}

	// Case 1: Immediately dropped (`OpDrop`) -> dead allocation!
	if prodCallIdx+1 < b.end && cfg.insts[prodCallIdx+1].inst.Op == qjsbc.OpDrop &&
		cfg.insts[prodCallIdx+1].depth-1 == prodSlot {
		return &virtualObjSpec{
			id:             nextID,
			prodCallIdx:    prodCallIdx,
			prod:           prodPrep.vprod,
			localIdx:       -1,
			lastUseCallIdx: prodCallIdx,
			isDeadDrop:     true,
		}
	}

	// Case 2: Immediately read via `OpGetField` (`a.add(b).x`).
	if prodCallIdx+1 < b.end && cfg.insts[prodCallIdx+1].inst.Op == qjsbc.OpGetField &&
		cfg.insts[prodCallIdx+1].depth-1 == prodSlot &&
		cfg.insts[prodCallIdx+1].depth < cfg.maxStack &&
		prodCallIdx+1 < b.end-1 {
		gfCI := &cfg.insts[prodCallIdx+1]

		var (
			f     SpecFieldFeedback
			hasFB bool
		)

		if fb != nil && gfCI.icIndex >= 0 {
			f, hasFB = fb.Fields[gfCI.icIndex]
		}

		fIdx, ok := matchTemplateField(
			prodPrep.vprod.template, prodPrep.vprod.resultShapeID, gfCI.inst.Atom, f, hasFB,
		)
		if ok {
			// Ensure no unboxed specFieldType conflicts on gfCI (which compile.go would expect in stackF64/I32).
			// If pure-prefix specFieldType didn't unbox it (or it's after a call, which has side effects in instHasSideEffect),
			// stackSlot[prodSlot] is vtAny — always true because OpCallMethod is a side-effecting op!
			skipLookup[prodCallIdx+1] = true

			return &virtualObjSpec{
				id:             nextID,
				prodCallIdx:    prodCallIdx,
				prod:           prodPrep.vprod,
				localIdx:       -1,
				lastUseCallIdx: prodCallIdx,
				fusedGet: &fusedVirtualGetField{
					getFieldIdx: prodCallIdx + 1,
					fieldIdx:    fIdx,
				},
			}
		}
	}

	// Case 3: Stored into a non-captured caller local (`OpPutLoc locIdx` or
	// peephole-optimized `OpSetLoc locIdx` which leaves the value on stack).
	if prodCallIdx+1 < b.end &&
		(cfg.insts[prodCallIdx+1].inst.Op == qjsbc.OpPutLoc ||
			cfg.insts[prodCallIdx+1].inst.Op == qjsbc.OpSetLoc) &&
		cfg.insts[prodCallIdx+1].depth-1 == prodSlot {
		locIdx := int(cfg.insts[prodCallIdx+1].inst.A)
		isSetLoc := cfg.insts[prodCallIdx+1].inst.Op == qjsbc.OpSetLoc

		if !capturedLoc[locIdx] && !usedLocal[locIdx] {
			if vobj := tryLocalVirtualObj(
				cfg, b, prodCallIdx, prodSlot, isSetLoc, prodPrep, locIdx, byCall, skipLookup, fb, nextID,
			); vobj != nil {
				usedLocal[locIdx] = true

				return vobj
			}
		}

		return nil
	}

	// Case 4: Direct stack-chained consumer inlined call (`a.add(b).dot(c)`).
	return tryStackChainVirtualObj(cfg, b, prodCallIdx, prodSlot, prodPrep, byCall, skipLookup, nextID)
}

func canDirectCtorArgMaterialize(prod *virtualProducer) bool {
	if prod == nil || prod.template == nil {
		return false
	}

	tmpl := prod.template

	if prod.kind == vprodCtorWithPuts {
		// For `var r = new Ctor(...); r.f_i = ...;`, materialization via
		// `new Ctor(fields...)` is exact only when each field i maps to arg i
		// without falsy coercion.
		for i, f := range tmpl.Fields {
			if f.SrcKind != CtorFieldArg || f.ArgIdx != i {
				return false
			}
		}

		return true
	}

	for i, f := range tmpl.Fields {
		switch f.SrcKind {
		case CtorFieldArg:
			if f.ArgIdx != i {
				return false
			}
		case CtorFieldArgOrConst:
			if f.ArgIdx != i {
				return false
			}
		default:
			return false
		}
	}

	return true
}

func canPatchShapeMaterialize(prod *virtualProducer) bool {
	if prod == nil || prod.kind != vprodCtorWithPuts || prod.resultShapeID == 0 || prod.template == nil {
		return false
	}

	if len(prod.template.LiveAtoms) != len(prod.template.Fields) {
		return false
	}

	return !slices.Contains(prod.template.LiveAtoms, 0)
}

func canMaterializeViaCtorArgs(prod *virtualProducer) bool {
	return canDirectCtorArgMaterialize(prod) || canPatchShapeMaterialize(prod)
}

func tryStackChainVirtualObj(
	cfg *funcCFG,
	b *cfgBlock,
	prodCallIdx, prodSlot int,
	prodPrep *preparedInline,
	byCall map[int]*preparedInline,
	skipLookup map[int]bool,
	nextID int,
) *virtualObjSpec {
	if !canMaterializeViaCtorArgs(prodPrep.vprod) {
		return nil
	}

	for k := prodCallIdx + 1; k < b.end; k++ {
		ck := &cfg.insts[k]

		// Check if k is an inlined call consuming prodSlot as `this` or an argument.
		if consPrep, ok := byCall[k]; ok && len(consPrep.polyArms) == 0 {
			argc := int(ck.inst.A)
			hasThis := ck.inst.Op == qjsbc.OpCallMethod || ck.inst.Op == qjsbc.OpTailCallMethod

			argBase := ck.depth - argc
			pSlot := -2

			if hasThis && ck.depth-argc-2 == prodSlot {
				pSlot = -1
			} else if prodSlot >= argBase && prodSlot < ck.depth {
				pSlot = prodSlot - argBase
			}

			if pSlot >= -1 {
				bind, safe := checkCalleeParamVirtualSafe(cfg, consPrep, pSlot, prodPrep.vprod)
				if !safe {
					return nil
				}

				if !rangeSafeForVirtualObj(cfg, prodCallIdx+1, k, prodPrep.vprod.allFieldsNum, skipLookup) {
					return nil
				}

				vobj := &virtualObjSpec{
					id:             nextID,
					prodCallIdx:    prodCallIdx,
					prod:           prodPrep.vprod,
					localIdx:       -1,
					lastUseCallIdx: k,
				}
				bind.vobjID = nextID
				bind.vobj = vobj
				bind.isLastUse = true
				attachConsumerBinding(consPrep, pSlot, bind)

				return vobj
			}
		}

		// Skip lookup instructions whose push is deferred to the paired call.
		if ck.inst.Op == qjsbc.OpGetField2 && ck.depth-1 == prodSlot {
			// `prodSlot` is the receiver of a method call whose lookup is at k.
			// Verify the paired call is in byCall; if so, keep scanning until that call.
			continue
		}

		pop, _, err := opStackDelta(ck.inst, ck.depth, ck.catches)
		if err != nil || ck.depth-pop <= prodSlot {
			return nil
		}
	}

	return nil
}

func tryLocalVirtualObj(
	cfg *funcCFG,
	b *cfgBlock,
	prodCallIdx, prodSlot int,
	isSetLoc bool,
	prodPrep *preparedInline,
	locIdx int,
	byCall map[int]*preparedInline,
	skipLookup map[int]bool,
	fb *SpecFeedback,
	nextID int,
) *virtualObjSpec {
	// Ensure locIdx is NEVER read in any other basic block or before prodCallIdx in b.
	for _, ob := range cfg.blocks {
		for i := ob.start; i < ob.end; i++ {
			if ob == b && i >= prodCallIdx+1 {
				continue
			}

			in := cfg.insts[i].inst
			if (in.Op == qjsbc.OpGetLoc || in.Op == qjsbc.OpGetLocCheck) && int(in.A) == locIdx {
				return nil
			}
		}
	}

	// Scan forward in block b from prodCallIdx+2 until end of block or overwrite of locIdx.
	// First attempt: all uses are non-escaping inlined calls (`dst.dot(dir); dst.dot(dst)`).
	vobj := tryLocalInlinedCallsVirtualObj(
		cfg, b, prodCallIdx, prodSlot, isSetLoc, prodPrep, locIdx, byCall, skipLookup, nextID,
	)
	if vobj != nil {
		return vobj
	}

	// Second attempt: fused scalar return tail (`var d = sub(a, b); return d.x*d.x + d.y*d.y + d.z*d.z;`).
	return tryFusedReturnTailVirtualObj(cfg, b, prodCallIdx, isSetLoc, prodPrep, locIdx, fb, nextID)
}

func tryLocalInlinedCallsVirtualObj(
	cfg *funcCFG,
	b *cfgBlock,
	prodCallIdx, prodSlot int,
	isSetLoc bool,
	prodPrep *preparedInline,
	locIdx int,
	byCall map[int]*preparedInline,
	skipLookup map[int]bool,
	nextID int,
) *virtualObjSpec {
	if !canMaterializeViaCtorArgs(prodPrep.vprod) {
		return nil
	}

	type pendingBind struct {
		callIdx  int
		consPrep *preparedInline
		pSlot    int
		bind     *virtualArgBinding
	}

	var (
		binds       []pendingBind
		lastCallIdx = -1
		endScan     = b.end
	)

	for i := prodCallIdx + 2; i < b.end; i++ {
		in := cfg.insts[i].inst
		if isWriteToLocal(in, false, locIdx) {
			endScan = i

			break
		}
	}

	// When prodCallIdx+1 is OpSetLoc, the value also remains on stack slot
	// prodSlot and must be consumed by an inlined call before endScan.
	if isSetLoc {
		callIdx, pSlot, ok := findInlinedCallConsumer(cfg, b, prodCallIdx+1, prodSlot, byCall)
		if !ok || callIdx >= endScan {
			return nil
		}

		consPrep := byCall[callIdx]

		bind, safe := checkCalleeParamVirtualSafe(cfg, consPrep, pSlot, prodPrep.vprod)
		if !safe {
			return nil
		}

		binds = append(binds, pendingBind{
			callIdx:  callIdx,
			consPrep: consPrep,
			pSlot:    pSlot,
			bind:     bind,
		})
		lastCallIdx = callIdx
	}

	// Verify locIdx is not read after endScan either (in case endScan overwrote it, that's fine).
	for i := prodCallIdx + 2; i < endScan; i++ {
		ci := &cfg.insts[i]
		in := ci.inst

		if in.Op == qjsbc.OpGetLocCheck && int(in.A) == locIdx {
			return nil
		}

		if in.Op != qjsbc.OpGetLoc || int(in.A) != locIdx {
			continue
		}

		callIdx, pSlot, ok := findInlinedCallConsumer(cfg, b, i, ci.depth, byCall)
		if !ok || callIdx >= endScan {
			return nil
		}

		consPrep := byCall[callIdx]

		bind, safe := checkCalleeParamVirtualSafe(cfg, consPrep, pSlot, prodPrep.vprod)
		if !safe {
			return nil
		}

		binds = append(binds, pendingBind{
			callIdx:  callIdx,
			consPrep: consPrep,
			pSlot:    pSlot,
			bind:     bind,
		})

		if callIdx > lastCallIdx {
			lastCallIdx = callIdx
		}
	}

	if len(binds) == 0 {
		return nil
	}

	if !rangeSafeForVirtualObj(cfg, prodCallIdx+2, lastCallIdx, prodPrep.vprod.allFieldsNum, skipLookup) {
		return nil
	}

	vobj := &virtualObjSpec{
		id:             nextID,
		prodCallIdx:    prodCallIdx,
		prod:           prodPrep.vprod,
		localIdx:       locIdx,
		lastUseCallIdx: lastCallIdx,
	}

	for _, pb := range binds {
		pb.bind.vobjID = nextID
		pb.bind.vobj = vobj
		pb.bind.isLastUse = pb.callIdx == lastCallIdx
		attachConsumerBinding(pb.consPrep, pb.pSlot, pb.bind)
	}

	return vobj
}

func findInlinedCallConsumer(
	cfg *funcCFG,
	b *cfgBlock,
	getIdx, slotD int,
	byCall map[int]*preparedInline,
) (int, int, bool) {
	for k := getIdx + 1; k < b.end; k++ {
		ck := &cfg.insts[k]

		if consPrep, ok := byCall[k]; ok && len(consPrep.polyArms) == 0 {
			argc := int(ck.inst.A)
			hasThis := ck.inst.Op == qjsbc.OpCallMethod || ck.inst.Op == qjsbc.OpTailCallMethod
			argBase := ck.depth - argc

			if hasThis && ck.depth-argc-2 == slotD {
				return k, -1, true
			}

			if slotD >= argBase && slotD < ck.depth {
				return k, slotD - argBase, true
			}
		}

		if ck.inst.Op == qjsbc.OpGetField2 && ck.depth-1 == slotD {
			continue
		}

		pop, _, err := opStackDelta(ck.inst, ck.depth, ck.catches)
		if err != nil || ck.depth-pop <= slotD {
			return -1, -2, false
		}
	}

	return -1, -2, false
}

// tryFusedReturnTailVirtualObj recognizes a pure scalar tail immediately
// following `var d = prod();` up to `OpReturn` at the end of block b, where
// `d` is only accessed via known own OpGetField / OpPutField instructions.
func tryFusedReturnTailVirtualObj(
	cfg *funcCFG,
	b *cfgBlock,
	prodCallIdx int,
	isSetLoc bool,
	prodPrep *preparedInline,
	locIdx int,
	fb *SpecFeedback,
	nextID int,
) *virtualObjSpec {
	if b.end-1 <= prodCallIdx+2 || cfg.insts[b.end-1].inst.Op != qjsbc.OpReturn {
		return nil
	}

	retIdx := b.end - 1
	if cfg.insts[retIdx].depth != 1 {
		return nil
	}

	// Only fuse when caller stack depth right after PutLoc is 0 (or 1 for
	// SetLoc, where slot 0 holds the virtual object) and no catch handlers are active.
	wantAfterDepth := 0
	if isSetLoc {
		wantAfterDepth = 1
	}

	if cfg.insts[prodCallIdx+1].afterDepth != wantAfterDepth || len(cfg.insts[retIdx].catches) > 0 {
		return nil
	}

	tail := &fusedVirtualReturnTail{
		startIdx:   prodCallIdx + 1,
		retIdx:     retIdx,
		localIdx:   locIdx,
		fieldGets:  make(map[int]int),
		fieldPuts:  make(map[int]int),
		skipGetLoc: make(map[int]bool),
	}

	// Track which stack slots hold the virtual local reference.
	slotIsVObj := make([]bool, cfg.maxStack+1)
	if isSetLoc {
		slotIsVObj[0] = true
	}

	anyVObjAccess := false

	for i := prodCallIdx + 2; i < retIdx; i++ {
		if !stepFusedReturnTailInst(cfg, prodPrep, locIdx, fb, tail, slotIsVObj, i, &anyVObjAccess) {
			return nil
		}
	}

	if !anyVObjAccess || slotIsVObj[0] {
		return nil
	}

	return &virtualObjSpec{
		id:             nextID,
		prodCallIdx:    prodCallIdx,
		prod:           prodPrep.vprod,
		localIdx:       locIdx,
		lastUseCallIdx: prodCallIdx,
		fusedRet:       tail,
	}
}

func stepFusedReturnTailInst(
	cfg *funcCFG,
	prodPrep *preparedInline,
	locIdx int,
	fb *SpecFeedback,
	tail *fusedVirtualReturnTail,
	slotIsVObj []bool,
	i int,
	anyVObjAccess *bool,
) bool {
	ci := &cfg.insts[i]
	in := ci.inst
	d := ci.depth

	switch in.Op {
	case qjsbc.OpGetLoc:
		idx := int(in.A)
		if idx == locIdx {
			slotIsVObj[d] = true
			tail.skipGetLoc[i] = true

			return true
		}

		if isCapturedCallerLoc(cfg.fn, idx) {
			return false
		}

		slotIsVObj[d] = false
	case qjsbc.OpGetArg:
		if isCapturedCallerArg(cfg.fn, int(in.A)) {
			return false
		}

		slotIsVObj[d] = false
	case qjsbc.OpPushI32, qjsbc.OpUndefined, qjsbc.OpNull, qjsbc.OpPushFalse, qjsbc.OpPushTrue:
		slotIsVObj[d] = false
	case qjsbc.OpPushConst:
		if _, ok := decodeNonRCConstInst(cfg.fn, in); !ok {
			return false
		}

		slotIsVObj[d] = false
	case qjsbc.OpGetField:
		if !slotIsVObj[d-1] {
			return false
		}

		fIdx, ok := matchCalleeParamField(ci, prodPrep.vprod.template, prodPrep.vprod.resultShapeID, fb)
		if !ok {
			return false
		}

		tail.fieldGets[i] = fIdx
		slotIsVObj[d-1] = false
		*anyVObjAccess = true
	case qjsbc.OpPutField:
		if !slotIsVObj[d-2] || slotIsVObj[d-1] {
			return false
		}

		fIdx, ok := matchCalleeParamField(ci, prodPrep.vprod.template, prodPrep.vprod.resultShapeID, fb)
		if !ok {
			return false
		}

		tail.fieldPuts[i] = fIdx
		tail.mutatesVObj = true
		slotIsVObj[d-2] = false
		slotIsVObj[d-1] = false
		*anyVObjAccess = true
	case qjsbc.OpAdd, qjsbc.OpSub, qjsbc.OpMul, qjsbc.OpDiv,
		qjsbc.OpLt, qjsbc.OpLte, qjsbc.OpGt, qjsbc.OpGte:
		if slotIsVObj[d-2] || slotIsVObj[d-1] {
			return false
		}

		slotIsVObj[d-2] = false
		slotIsVObj[d-1] = false
	case qjsbc.OpNeg, qjsbc.OpPlus, qjsbc.OpInc, qjsbc.OpDec, qjsbc.OpNot:
		if slotIsVObj[d-1] {
			return false
		}
	case qjsbc.OpDrop:
		slotIsVObj[d-1] = false
	case qjsbc.OpNop:
	default:
		return false
	}

	return true
}

func isCapturedCallerLoc(fn *qjsbc.Func, idx int) bool {
	return fn.VarRefCount > 0 && len(fn.VarDefs) == fn.ArgCount+fn.VarCount && fn.VarDefs[fn.ArgCount+idx].IsCaptured
}

func isCapturedCallerArg(fn *qjsbc.Func, idx int) bool {
	return fn.VarRefCount > 0 && len(fn.VarDefs) == fn.ArgCount+fn.VarCount && fn.VarDefs[idx].IsCaptured
}

func attachConsumerBinding(consPrep *preparedInline, pSlot int, bind *virtualArgBinding) {
	if consPrep.vobjCons == nil {
		consPrep.vobjCons = &virtualConsumerPlan{
			argBinds: make(map[int]*virtualArgBinding),
		}
	}

	if pSlot == -1 {
		consPrep.vobjCons.thisBind = bind
	} else {
		consPrep.vobjCons.argBinds[pSlot] = bind
	}

	if !slices.Contains(consPrep.vobjCons.allVObjs, bind.vobj) {
		consPrep.vobjCons.allVObjs = append(consPrep.vobjCons.allVObjs, bind.vobj)
	}
}

func rangeSafeForVirtualObj(
	cfg *funcCFG,
	startIdx, endIdx int,
	allFieldsNum bool,
	skipLookup map[int]bool,
) bool {
	if allFieldsNum {
		// Non-RC fields cannot leak even if an intervening instruction throws.
		return true
	}

	for i := startIdx; i < endIdx; i++ {
		if skipLookup[i] {
			continue
		}

		if !isPureArgExprOp(cfg.insts[i].inst.Op) &&
			cfg.insts[i].inst.Op != qjsbc.OpPutLoc &&
			cfg.insts[i].inst.Op != qjsbc.OpSetLoc {
			return false
		}
	}

	return true
}

// ============================================================================
// Virtual Object Codegen (Emitter Helpers)
// ============================================================================

// emitVirtualCallCtor initializes the virtual object's per-field Wasm locals
// directly from the constructor template without invoking qjs_rt_call_ctor.
func (em *inlineEmitter) emitVirtualCallCtor(
	ci *cfgInst,
	ct SpecCtorTarget,
	base, argc int,
	abort uint32,
) {
	fc := em.fc
	s := em.stack
	d := ci.depth
	vobj := em.vobjOut
	tmpl := vobj.prod.template
	fields := fc.inlinePool.vobjFields[vobj.id]

	// 1. Run full constructor + proto_epoch + prototype + delegated guards BEFORE
	// modifying any virtual field locals so any guard miss aborts cleanly.
	fc.emitInlineCtorGuards(ct, s[base], s[base+1], abort, true)

	// 2. Pre-check truthiness of any CtorFieldArgOrConst arguments BEFORE
	// consuming stack slots, so bailout on string/symbol/BigInt is leak-free.
	for _, f := range tmpl.Fields {
		if f.SrcKind == CtorFieldArgOrConst && f.ArgIdx < argc {
			em.emitToBoolInline(s[base+2+f.ArgIdx])
			fc.c.op(opDrop)
		}
	}

	// 3. Populate virtual fields from template.
	argTotalUses := make([]int, argc)
	for _, f := range tmpl.Fields {
		if (f.SrcKind == CtorFieldArg || f.SrcKind == CtorFieldArgOrConst) && f.ArgIdx < argc {
			argTotalUses[f.ArgIdx]++
		}
	}

	argConsumed := make([]bool, argc)

	for fi, f := range tmpl.Fields {
		em.emitVirtualCtorFieldInit(f, fields[fi], base, argc, argTotalUses, argConsumed)
	}

	// 4. Free ctor, new.target, and any non-consumed constructor arguments; clear s[base..d).
	fc.emitFreeIfRC(s[base])
	fc.emitFreeIfRC(s[base+1])

	for i := range argc {
		if !argConsumed[i] {
			fc.emitFreeIfRC(s[base+2+i])
		}
	}

	for k := base; k < d; k++ {
		em.clearSlot(s[k])
	}

	// Mark the virtual object slot with non-RC JSUndefined (value lives in vobjFields).
	fc.c.u64Const(JSUndefined)
	fc.c.localSet(s[base])
}

func (em *inlineEmitter) emitVirtualCtorFieldInit(
	f CtorFieldSpec,
	fieldLocal uint32,
	base, argc int,
	argTotalUses []int,
	argConsumed []bool,
) {
	fc := em.fc
	s := em.stack

	switch f.SrcKind {
	case CtorFieldConst:
		fc.c.u64Const(f.ConstVal)
		fc.c.localSet(fieldLocal)
	case CtorFieldArg:
		if f.ArgIdx >= argc {
			fc.c.u64Const(JSUndefined)
			fc.c.localSet(fieldLocal)

			return
		}

		argSlot := s[base+2+f.ArgIdx]
		fc.c.localGet(argSlot)
		fc.c.localSet(fieldLocal)

		if argTotalUses[f.ArgIdx] == 1 {
			argConsumed[f.ArgIdx] = true
		} else {
			fc.emitDupIfRC(fieldLocal)
		}
	case CtorFieldArgOrConst:
		if f.ArgIdx >= argc {
			fc.c.u64Const(f.ConstVal)
			fc.c.localSet(fieldLocal)

			return
		}

		argSlot := s[base+2+f.ArgIdx]
		em.emitToBoolInline(argSlot)
		fc.c.ifOpen(tI64)
		fc.c.localGet(argSlot)

		if argTotalUses[f.ArgIdx] > 1 {
			fc.c.localTee(fc.tmpA)
			fc.emitDupIfRC(fc.tmpA)
			fc.c.localGet(fc.tmpA)
		}

		fc.c.elseOp()

		if argTotalUses[f.ArgIdx] == 1 {
			fc.emitFreeIfRC(argSlot)
		}

		fc.c.u64Const(f.ConstVal)
		fc.c.end()
		fc.c.localSet(fieldLocal)

		if argTotalUses[f.ArgIdx] == 1 {
			argConsumed[f.ArgIdx] = true
		}
	}
}

// emitFreeVirtualObjFields frees all refcounted values held in vobjID's field
// locals and resets them to JSUndefined plus vobjLive[vobjID] = 0.
func (fc *funcCompiler) emitFreeVirtualObjFields(vobj *virtualObjSpec) {
	fields := fc.inlinePool.vobjFields[vobj.id]

	if !vobj.prod.allFieldsNum {
		for i := range len(vobj.prod.template.Fields) {
			fc.emitFreeIfRC(fields[i])
			fc.c.u64Const(JSUndefined)
			fc.c.localSet(fields[i])
		}
	}

	fc.c.i32Const(0)
	fc.c.localSet(fc.inlinePool.vobjLive[vobj.id])
}

// emitMaterializeVirtualObj constructs a real heap JSObject from vobj's live
// virtual fields via qjs_rt_call_ctor (on cold bailout paths only), leaving
// the owned JSObject in fc.tmpRes and resetting vobjLive[vobj.id] = 0.
func (fc *funcCompiler) emitMaterializeVirtualObj(
	vobj *virtualObjSpec,
	unwindDepth int,
	catches []catchFrame,
) {
	if !canDirectCtorArgMaterialize(vobj.prod) {
		fc.emitMaterializeVirtualObjPatch(vobj, unwindDepth, catches)

		return
	}

	ct := vobj.prod.ctorTarget
	tmpl := vobj.prod.template
	fields := fc.inlinePool.vobjFields[vobj.id]
	argc := len(tmpl.Fields)

	fc.emitUpdateCurPC()
	fc.mod.useRT(rtCallCtor)

	// Pass ExpectedCtor as owned (dup) + new.target as owned (dup) + fields as owned args.
	fc.c.u64Const(ct.ExpectedCtor)
	fc.c.localSet(fc.tmpA)
	fc.emitDupIfRC(fc.tmpA)
	fc.emitDupIfRC(fc.tmpA)

	if argc == 0 {
		fc.c.localGet(paramCtx)
		fc.c.localGet(fc.tmpA)
		fc.c.localGet(fc.tmpA)
		fc.c.i32Const(0)
		fc.c.i32Const(0)
		fc.c.callRT(rtCallCtor)
		fc.c.localSet(fc.tmpRes)
	} else {
		fc.emitAllocTempSP(argc)

		for i := range argc {
			fc.c.localGet(fc.tmpPtr)
			fc.c.localGet(fields[i])
			fc.c.mem(opI64Store, 3, uint32(i)*8)
			fc.c.u64Const(JSUndefined)
			fc.c.localSet(fields[i])
		}

		fc.c.localGet(paramCtx)
		fc.c.localGet(fc.tmpA)
		fc.c.localGet(fc.tmpA)
		fc.c.i32Const(int32(argc))
		fc.c.localGet(fc.tmpPtr)
		fc.c.callRT(rtCallCtor)
		fc.c.localSet(fc.tmpRes)
		fc.emitRestoreTempSP()
	}

	fc.c.i32Const(0)
	fc.c.localSet(fc.inlinePool.vobjLive[vobj.id])

	fc.emitCheckException(fc.tmpRes, unwindDepth, catches)
}

// emitMaterializeVirtualObjPatch materializes a vprodCtorWithPuts virtual
// object whose constructor applies falsy defaults (such as Color.initialize) by
// allocating a fresh instance via zero-arg qjs_rt_call_ctor and writing the
// exact field values directly into its own property slots (or via
// qjs_rt_put_field_ic if the constructor's shape changed before bailout).
func (fc *funcCompiler) emitMaterializeVirtualObjPatch(
	vobj *virtualObjSpec,
	unwindDepth int,
	catches []catchFrame,
) {
	ct := vobj.prod.ctorTarget
	tmpl := vobj.prod.template
	fields := fc.inlinePool.vobjFields[vobj.id]
	nFields := len(tmpl.Fields)

	fc.emitUpdateCurPC()
	fc.mod.useRT(rtCallCtor)
	fc.mod.useRT(rtPutFieldIC)
	fc.mod.needMemory = true

	fc.c.u64Const(ct.ExpectedCtor)
	fc.c.localSet(fc.tmpA)
	fc.emitDupIfRC(fc.tmpA)
	fc.emitDupIfRC(fc.tmpA)

	fc.c.localGet(paramCtx)
	fc.c.localGet(fc.tmpA)
	fc.c.localGet(fc.tmpA)
	fc.c.i32Const(0)
	fc.c.i32Const(0)
	fc.c.callRT(rtCallCtor)
	fc.c.localSet(fc.tmpRes)

	// On OOM/exception from zero-arg ctor, free remaining virtual fields first.
	fc.c.localGet(fc.tmpRes)
	fc.c.u64Const(JSException)
	fc.c.op(opI64Eq)
	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)
	fc.emitFreeVirtualObjFields(vobj)
	fc.emitOnException(unwindDepth, catches)
	fc.popFrame()
	fc.c.end()

	fc.c.i32Const(0)
	fc.c.localSet(fc.inlinePool.vobjLive[vobj.id])

	// Fast path: returned object has exact expected ResultShapeID -> overwrite
	// prop[0..nFields-1] in place, preserving -0.0 / NaN / arbitrary values.
	fc.c.localGet(fc.tmpRes)
	fc.c.u64Const(ObjectTagThreshold)
	fc.c.op(opI64GeU)
	fc.c.ifOpen(tI32)
	fc.c.localGet(fc.tmpRes)
	fc.c.op(opI32WrapI64)
	fc.c.localTee(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjShape)
	fc.c.mem(opI32Load, 2, fc.abi.OffShapeID)
	fc.c.i32Const(int32(vobj.prod.resultShapeID))
	fc.c.op(opI32Eq)
	fc.c.elseOp()
	fc.c.i32Const(0)
	fc.c.end()

	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)

	fc.c.localGet(fc.tmpPtr)
	fc.c.mem(opI32Load, 2, fc.abi.OffObjProp)
	fc.c.localSet(fc.tmpPtr)

	for i := range nFields {
		off := uint32(i)*8 + fc.abi.OffPropValue
		fc.c.localGet(fc.tmpPtr)
		fc.c.mem(opI64Load, 3, off)
		fc.c.localSet(fc.tmpOld)

		fc.c.localGet(fc.tmpPtr)
		fc.c.localGet(fields[i])
		fc.c.mem(opI64Store, 3, off)
		fc.c.u64Const(JSUndefined)
		fc.c.localSet(fields[i])

		fc.emitFreeIfRC(fc.tmpOld)
	}

	fc.c.elseOp()

	// Cold fallback: shape differed (ctor/proto mutated between producer and
	// bailout) -> assign each field through qjs_rt_put_field_ic with ic = 0.
	for i := range nFields {
		fc.emitDupIfRC(fc.tmpRes)
		fc.c.localGet(paramCtx)
		fc.c.localGet(fc.tmpRes)
		fc.c.i32Const(int32(tmpl.LiveAtoms[i]))
		fc.c.localGet(fields[i])
		fc.c.i32Const(0)
		fc.c.callRT(rtPutFieldIC)
		fc.c.localSet(fc.tmpI0)

		fc.c.u64Const(JSUndefined)
		fc.c.localSet(fields[i])

		fc.c.localGet(fc.tmpI0)
		fc.c.i32Const(0)
		fc.c.op(opI32LtS)
		fc.c.ifOpen(tVoid)
		fc.pushFrame(ctrlIf, -1)

		if !vobj.prod.allFieldsNum {
			for j := i + 1; j < nFields; j++ {
				fc.emitFreeIfRC(fields[j])
				fc.c.u64Const(JSUndefined)
				fc.c.localSet(fields[j])
			}
		}

		fc.emitFreeIfRC(fc.tmpRes)
		fc.c.u64Const(JSException)
		fc.c.localSet(fc.tmpRes)
		fc.emitOnException(unwindDepth, catches)
		fc.popFrame()
		fc.c.end()
	}

	fc.popFrame()
	fc.c.end()
}

// emitVirtualConsumerBailMaterialize materializes any live virtual objects
// consumed by prep before entering the normal Tier 1 fallback call.
func (fc *funcCompiler) emitVirtualConsumerBailMaterialize(
	prep *preparedInline,
	thisSlot uint32,
	hasThis bool,
	argc int,
	argSlots []uint32,
	info *borrowedCallInfo,
	unwindDepth int,
	catches []catchFrame,
) {
	if prep.vobjCons == nil {
		return
	}

	for _, vobj := range prep.vobjCons.allVObjs {
		fc.c.localGet(fc.inlinePool.vobjLive[vobj.id])
		fc.c.ifOpen(tVoid)
		fc.pushFrame(ctrlIf, -1)

		fc.emitMaterializeVirtualObj(vobj, unwindDepth, catches)

		// Store materialized JSObject into the caller local or operand slots that reference vobj.
		if vobj.localIdx >= 0 {
			// Replace caller's varLocal[localIdx] (which currently holds JSUndefined).
			fc.c.localGet(fc.tmpRes)
			fc.c.localSet(fc.varLocal[vobj.localIdx])

			// If thisSlot or any argSlot wasn't borrowed from varLocal[localIdx], populate it too.
			if hasThis && prep.vobjCons.thisBind != nil && prep.vobjCons.thisBind.vobj == vobj && !info.hasThis {
				fc.c.localGet(fc.tmpRes)
				fc.c.localSet(thisSlot)
				fc.emitDupIfRC(thisSlot)
			}

			for aIdx, ab := range prep.vobjCons.argBinds {
				if ab.vobj == vobj && aIdx < argc && (aIdx >= maxBorrowedCallArgs || !info.argValid[aIdx]) {
					fc.c.localGet(fc.tmpRes)
					fc.c.localSet(argSlots[aIdx])
					fc.emitDupIfRC(argSlots[aIdx])
				}
			}
		} else {
			// Stack-chained virtual object: place directly into thisSlot or argSlots[aIdx].
			if hasThis && prep.vobjCons.thisBind != nil && prep.vobjCons.thisBind.vobj == vobj {
				fc.c.localGet(fc.tmpRes)
				fc.c.localSet(thisSlot)
			}

			for aIdx, ab := range prep.vobjCons.argBinds {
				if ab.vobj == vobj && aIdx < argc {
					fc.c.localGet(fc.tmpRes)
					fc.c.localSet(argSlots[aIdx])
				}
			}
		}

		fc.popFrame()
		fc.c.end()
	}
}

// emitVirtualFusedReturnTail emits the fast-path scalar tail for a caller-level
// `var d = prod(); return <expr using d.x, d.y, ...>;` directly on the virtual
// object's Wasm locals, branching straight to ctrlReturn on success or to
// bailDepth on any non-number/unexpected bailout.
func (fc *funcCompiler) emitVirtualFusedReturnTail(
	vobj *virtualObjSpec,
	funcSlot, thisSlot uint32,
	hasThis, deferLookup bool,
	argc, argStackBase int,
	argSlots []uint32,
	info *borrowedCallInfo,
	bailDepth uint32,
) {
	tail := vobj.fusedRet
	fields := fc.inlinePool.vobjFields[vobj.id]
	s := fc.inlinePool.stack[0]
	f64s := fc.inlinePool.stackF64[0]

	// Use an inlineEmitter helper on the caller's tail instructions so we reuse
	// the exact same f64 unboxing, arithmetic, and cleanup logic cleanly!
	// All values on s[] start as JSUndefined (non-RC).
	tailMaxStack := 0
	for i := tail.startIdx + 1; i <= tail.retIdx; i++ {
		tailMaxStack = max(tailMaxStack, fc.cfg.insts[i].depth+1, fc.cfg.insts[i].afterDepth+1)
	}

	// Ensure inlinePool.stack[0] is large enough (guaranteed by ensureInlinePool).
	for k := range tailMaxStack {
		fc.c.u64Const(JSUndefined)
		fc.c.localSet(s[k])
	}

	fc.c.block(tVoid) // $tail_abort
	fc.pushFrame(ctrlInlineAbort, -1)

	slotF64 := make([]bool, tailMaxStack)

	for i := tail.startIdx + 1; i < tail.retIdx; i++ {
		if tail.skipGetLoc[i] {
			continue
		}

		fc.emitFusedTailInst(tail, fields, s, f64s, slotF64, i)
	}

	// Normal return from fused tail: box result into fc.retVal, free virtual fields
	// and caller call operands, and jump directly to ctrlReturn!
	fc.emitFusedTailBoxSlot(s, f64s, slotF64, 0)
	fc.c.localGet(s[0])
	fc.c.localSet(fc.retVal)
	fc.emitFreeVirtualObjFields(vobj)
	fc.emitInlineCallerCleanup(funcSlot, thisSlot, hasThis, deferLookup, argc, argStackBase, argSlots, info)
	fc.c.i32Const(0)
	fc.c.localSet(fc.errDepth)
	fc.c.br(fc.frameDepth(ctrlReturn, -1))

	fc.popFrame()
	fc.c.end() // $tail_abort

	// Abort cleanup: free dirty tail stack slots + virtual object fields and fall back to Tier 1!
	for k := range tailMaxStack {
		fc.emitFreeIfRC(s[k])
	}

	fc.emitFreeVirtualObjFields(vobj)
	fc.c.br(bailDepth)
}

func (fc *funcCompiler) emitFusedTailBoxSlot(s, f64s []uint32, slotF64 []bool, slot int) {
	if slotF64[slot] {
		fc.emitBoxNumberF64(f64s[slot])
		fc.c.localSet(s[slot])
		slotF64[slot] = false
	}
}

func (fc *funcCompiler) emitFusedTailUnboxF64(s, f64s []uint32, slotF64 []bool, slot int) {
	if slotF64[slot] {
		fc.c.localGet(f64s[slot])

		return
	}

	abort := fc.frameDepth(ctrlInlineAbort, -1)

	fc.c.localGet(s[slot])
	fc.c.u64Const(1 << 32)
	fc.c.op(opI64LtU)
	fc.c.ifOpen(tF64)
	fc.c.localGet(s[slot])
	fc.c.op(opI32WrapI64)
	fc.c.op(opF64ConvertI32S)
	fc.c.elseOp()
	fc.emitIsFloat64(s[slot])
	fc.c.ifOpen(tF64)
	fc.c.localGet(s[slot])
	fc.c.u64Const(Float64TagAddend << 32)
	fc.c.op(opI64Add)
	fc.c.op(opF64ReinterpretI64)
	fc.c.elseOp()
	fc.c.br(abort + 2)
	fc.c.f64Const(0)
	fc.c.end()
	fc.c.end()
}

func (fc *funcCompiler) emitFusedTailInst(
	tail *fusedVirtualReturnTail,
	fields, s, f64s []uint32,
	slotF64 []bool,
	i int,
) {
	ci := &fc.cfg.insts[i]
	in := ci.inst
	d := ci.depth

	if fIdx, isGet := tail.fieldGets[i]; isGet {
		fc.c.localGet(fields[fIdx])
		fc.c.localSet(s[d-1])
		fc.emitDupIfRC(s[d-1])
		slotF64[d-1] = false

		return
	}

	if fIdx, isPut := tail.fieldPuts[i]; isPut {
		fc.emitFusedTailBoxSlot(s, f64s, slotF64, d-1)
		fc.emitFreeIfRC(fields[fIdx])
		fc.c.localGet(s[d-1])
		fc.c.localSet(fields[fIdx])
		fc.c.u64Const(JSUndefined)
		fc.c.localSet(s[d-1])

		return
	}

	switch in.Op {
	case qjsbc.OpGetLoc:
		fc.emitFusedTailGetLoc(s, f64s, slotF64, d, int(in.A))
	case qjsbc.OpGetArg:
		fc.c.localGet(fc.argLocal[int(in.A)])
		fc.c.localSet(s[d])
		fc.emitDupIfRC(s[d])
		slotF64[d] = false
	case qjsbc.OpPushI32:
		fc.c.u64Const(BoxInt32(in.A))
		fc.c.localSet(s[d])
		slotF64[d] = false
	case qjsbc.OpUndefined:
		fc.c.u64Const(JSUndefined)
		fc.c.localSet(s[d])
		slotF64[d] = false
	case qjsbc.OpNull:
		fc.c.u64Const(JSNull)
		fc.c.localSet(s[d])
		slotF64[d] = false
	case qjsbc.OpPushFalse:
		fc.c.u64Const(JSFalse)
		fc.c.localSet(s[d])
		slotF64[d] = false
	case qjsbc.OpPushTrue:
		fc.c.u64Const(JSTrue)
		fc.c.localSet(s[d])
		slotF64[d] = false
	case qjsbc.OpPushConst:
		cval, _ := decodeNonRCConstInst(fc.fn, in)
		fc.c.u64Const(cval)
		fc.c.localSet(s[d])
		slotF64[d] = false
	case qjsbc.OpAdd, qjsbc.OpSub, qjsbc.OpMul, qjsbc.OpDiv:
		fc.emitFusedTailBinaryArith(s, f64s, slotF64, d, in.Op)
	case qjsbc.OpNeg, qjsbc.OpPlus, qjsbc.OpInc, qjsbc.OpDec:
		fc.emitFusedTailUnaryArith(s, f64s, slotF64, d, in.Op)
	case qjsbc.OpLt, qjsbc.OpLte, qjsbc.OpGt, qjsbc.OpGte:
		fc.emitFusedTailCmp(s, f64s, slotF64, d, in.Op)
	case qjsbc.OpNot:
		fc.emitFusedTailBoxSlot(s, f64s, slotF64, d-1)

		abort := fc.frameDepth(ctrlInlineAbort, -1)
		fc.c.localGet(s[d-1])
		fc.c.u64Const(1 << 32)
		fc.c.op(opI64GeU)
		fc.c.brIf(abort)
		fc.c.localGet(s[d-1])
		fc.c.op(opI32WrapI64)
		fc.c.i32Const(-1)
		fc.c.op(opI32Xor)
		fc.c.op(opI64ExtendI32U)
		fc.c.localSet(s[d-1])
	case qjsbc.OpDrop:
		if !slotF64[d-1] {
			fc.emitFreeIfRC(s[d-1])
			fc.c.u64Const(JSUndefined)
			fc.c.localSet(s[d-1])
		}

		slotF64[d-1] = false
	}
}

func (fc *funcCompiler) emitFusedTailGetLoc(s, f64s []uint32, slotF64 []bool, d, idx int) {
	switch fc.varRepOf(idx) {
	case repI32:
		fc.c.localGet(fc.varI32[idx])
		fc.c.op(opI64ExtendI32U)
		fc.c.localSet(s[d])
		slotF64[d] = false
	case repF64:
		fc.c.localGet(fc.varF64[idx])
		fc.c.localSet(f64s[d])
		slotF64[d] = true
	default:
		fc.c.localGet(fc.varLocal[idx])
		fc.c.localSet(s[d])
		fc.emitDupIfRC(s[d])
		slotF64[d] = false
	}
}

func (fc *funcCompiler) emitFusedTailBinaryArith(
	s, f64s []uint32,
	slotF64 []bool,
	d int,
	op qjsbc.Op,
) {
	fc.emitFusedTailUnboxF64(s, f64s, slotF64, d-2)
	fc.c.localSet(fc.tmpF0)
	fc.emitFusedTailUnboxF64(s, f64s, slotF64, d-1)
	fc.c.localSet(fc.tmpF1)
	fc.c.localGet(fc.tmpF0)
	fc.c.localGet(fc.tmpF1)

	switch op {
	case qjsbc.OpAdd:
		fc.c.op(opF64Add)
	case qjsbc.OpSub:
		fc.c.op(opF64Sub)
	case qjsbc.OpMul:
		fc.c.op(opF64Mul)
	case qjsbc.OpDiv:
		fc.c.op(opF64Div)
	}

	fc.c.localSet(f64s[d-2])
	slotF64[d-2] = true
	slotF64[d-1] = false

	fc.c.u64Const(JSUndefined)
	fc.c.localSet(s[d-2])
	fc.c.u64Const(JSUndefined)
	fc.c.localSet(s[d-1])
}

func (fc *funcCompiler) emitFusedTailUnaryArith(
	s, f64s []uint32,
	slotF64 []bool,
	d int,
	op qjsbc.Op,
) {
	fc.emitFusedTailUnboxF64(s, f64s, slotF64, d-1)

	switch op {
	case qjsbc.OpNeg:
		fc.c.op(opF64Neg)
	case qjsbc.OpInc:
		fc.c.f64Const(1)
		fc.c.op(opF64Add)
	case qjsbc.OpDec:
		fc.c.f64Const(1)
		fc.c.op(opF64Sub)
	}

	fc.c.localSet(f64s[d-1])
	slotF64[d-1] = true

	fc.c.u64Const(JSUndefined)
	fc.c.localSet(s[d-1])
}

func (fc *funcCompiler) emitFusedTailCmp(
	s, f64s []uint32,
	slotF64 []bool,
	d int,
	op qjsbc.Op,
) {
	fc.emitFusedTailUnboxF64(s, f64s, slotF64, d-2)
	fc.c.localSet(fc.tmpF0)
	fc.emitFusedTailUnboxF64(s, f64s, slotF64, d-1)
	fc.c.localSet(fc.tmpF1)
	fc.c.localGet(fc.tmpF0)
	fc.c.localGet(fc.tmpF1)

	switch op {
	case qjsbc.OpLt:
		fc.c.op(opF64Lt)
	case qjsbc.OpLte:
		fc.c.op(opF64Le)
	case qjsbc.OpGt:
		fc.c.op(opF64Gt)
	case qjsbc.OpGte:
		fc.c.op(opF64Ge)
	}

	fc.emitBoxBool()
	fc.c.localSet(s[d-2])
	slotF64[d-2] = false
	slotF64[d-1] = false

	fc.c.u64Const(JSUndefined)
	fc.c.localSet(s[d-1])
}
