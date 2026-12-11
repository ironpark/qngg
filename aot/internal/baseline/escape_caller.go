package baseline

import (
	"slices"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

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

	// nested lists depth-1+ inlined calls inside the consumer that receive this
	// same virtual object as their `this` or a formal argument (for example
	// `normalize()` calling `this.magnitude()`). Each binding is attached to
	// the nested preparedInline only once the enclosing binding is committed.
	nested []nestedVirtualBind
}

// nestedVirtualBind binds a virtual object onto parameter pSlot (`-1` for
// `this`) of the nested inlined call at consumer instruction callIdx.
type nestedVirtualBind struct {
	callIdx int
	pSlot   int
	bind    *virtualArgBinding
}

// maxNestedVirtualDepth bounds how many nested inline levels below a caller
// consumer may keep receiving the same virtual object.
const maxNestedVirtualDepth = 3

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
	return checkCalleeParamVirtualSafeAt(callerCfg, consumer, pSlot, prod, 0)
}

// checkCalleeParamVirtualSafeAt is checkCalleeParamVirtualSafe for a consumer
// nested depth levels below the caller. Nested inlined calls that receive the
// virtual object are verified recursively (up to maxNestedVirtualDepth) and
// recorded in the returned binding's nested list.
func checkCalleeParamVirtualSafeAt(
	callerCfg *funcCFG,
	consumer *preparedInline,
	pSlot int,
	prod *virtualProducer,
	depth int,
) (*virtualArgBinding, bool) {
	if consumer == nil || len(consumer.polyArms) > 0 || consumer.cfg == nil || prod == nil || prod.template == nil {
		return nil, false
	}

	if pSlot == -1 {
		// preGuardThisNumSlots re-reads `this` own slots through thisProp,
		// which a virtual receiver never initializes.
		if len(consumer.preGuardThisNumSlots) > 0 || !verifyVirtualThisConsumer(callerCfg, consumer, prod) {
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

		if !scanBlockCalleeParamUses(consumer, b, pSlot, prod, depth, fb, bind) {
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
	prod *virtualProducer,
	depth int,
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

		if !classifyCalleeParamUse(consumer, b, i, ci.depth, prod, depth, fb, bind) {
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
	prod *virtualProducer,
	depth int,
	fb *SpecFeedback,
	bind *virtualArgBinding,
) bool {
	cfg := consumer.cfg

	for k := pushIdx + 1; k < b.end; k++ {
		ck := &cfg.insts[k]

		switch {
		case consumer.nestedSkipLkup[k]:
			// Deferred method lookup on the virtual object itself: the paired
			// nested inline call must take it as `this`.
			if ck.inst.Op == qjsbc.OpGetField2 && ck.depth-1 == slotD {
				return classifyNestedVirtualReceiver(consumer, b, k, slotD, prod, depth, bind)
			}
		case consumer.nestedInlines[k] != nil:
			if done, ok := classifyNestedVirtualArg(consumer, k, slotD, prod, depth, bind); done {
				return ok
			}
		case consumer.intrinsics[k] != nil:
			// Intrinsics never consume a virtual object; the depth check below
			// rejects any intrinsic call whose operands include slotD.
		default:
			done, ok := classifyCalleeParamUseAt(ck, k, slotD, prod.template, prod.resultShapeID, fb, bind)
			if done {
				return ok
			}
		}

		pop, _, err := opStackDelta(ck.inst, ck.depth, ck.catches)
		if err != nil || ck.depth-pop <= slotD {
			return false
		}
	}

	return false
}

// classifyNestedVirtualReceiver handles `this.m(...)` inside a consumer whose
// value at slotD is virtual: the nested inlined call paired with the deferred
// lookup at lkIdx must itself only read/write known fields of its `this`,
// verified recursively.
func classifyNestedVirtualReceiver(
	consumer *preparedInline,
	b *cfgBlock,
	lkIdx, slotD int,
	prod *virtualProducer,
	depth int,
	bind *virtualArgBinding,
) bool {
	if depth+1 > maxNestedVirtualDepth {
		return false
	}

	cfg := consumer.cfg
	callIdx := -1

	for c, nPrep := range consumer.nestedInlines {
		if nPrep != nil && nPrep.target.LookupInstIdx == lkIdx {
			callIdx = c

			break
		}
	}

	if callIdx <= lkIdx || callIdx >= b.end {
		return false
	}

	cc := &cfg.insts[callIdx]
	if cc.inst.Op != qjsbc.OpCallMethod && cc.inst.Op != qjsbc.OpTailCallMethod {
		return false
	}

	if cc.depth-int(cc.inst.A)-2 != slotD {
		return false
	}

	// Arguments evaluated between the lookup and the call must leave both the
	// receiver (slotD) and the looked-up method (slotD+1) untouched.
	for m := lkIdx + 1; m < callIdx; m++ {
		if consumer.nestedSkipLkup[m] || consumer.nestedInlines[m] != nil || consumer.intrinsics[m] != nil {
			return false
		}

		cm := &cfg.insts[m]

		pop, _, err := opStackDelta(cm.inst, cm.depth, cm.catches)
		if err != nil || cm.depth-pop <= slotD+1 {
			return false
		}
	}

	nb, ok := checkCalleeParamVirtualSafeAt(cfg, consumer.nestedInlines[callIdx], -1, prod, depth+1)
	if !ok {
		return false
	}

	bind.nested = append(bind.nested, nestedVirtualBind{callIdx: callIdx, pSlot: -1, bind: nb})
	bind.mutatesObj = bind.mutatesObj || nb.mutatesObj

	return true
}

// classifyNestedVirtualArg handles a virtual object at slotD passed as a formal
// argument to the nested inlined call at callIdx. It reports done=false when
// slotD is not one of that call's arguments.
func classifyNestedVirtualArg(
	consumer *preparedInline,
	callIdx, slotD int,
	prod *virtualProducer,
	depth int,
	bind *virtualArgBinding,
) (done, ok bool) {
	cc := &consumer.cfg.insts[callIdx]
	argBase := cc.depth - int(cc.inst.A)

	if slotD < argBase || slotD >= cc.depth {
		return false, false
	}

	if depth+1 > maxNestedVirtualDepth {
		return true, false
	}

	pSlot := slotD - argBase

	nb, safe := checkCalleeParamVirtualSafeAt(consumer.cfg, consumer.nestedInlines[callIdx], pSlot, prod, depth+1)
	if !safe {
		return true, false
	}

	bind.nested = append(bind.nested, nestedVirtualBind{callIdx: callIdx, pSlot: pSlot, bind: nb})
	bind.mutatesObj = bind.mutatesObj || nb.mutatesObj

	return true, true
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
			// If pure-prefix specFieldType didn't unbox it (or it is after a call, which
			// analyzePurePrefix never counts as restartable), stackSlot[prodSlot] is vtAny —
			// always true because OpCallMethod is a side-effecting op!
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

// canDirectCtorArgMaterialize reports whether a virtual object can be
// materialized exactly as `new Ctor(field_0, ..., field_n-1)`: every field i
// must be stored verbatim from formal argument i (`this.f_i = a_i`).
//
// Fields with a falsy default (CtorFieldArgOrConst: `a ? a : c`, `a || c`,
// `if (!a) a = c`) are deliberately excluded: an inlined consumer may have
// overwritten such a field with a falsy value other than c (NaN, -0, 0 when
// c != 0, false, null, undefined, "", 0n), which re-running the constructor
// would silently replace with c. Those objects are materialized by
// emitMaterializeVirtualObjPatch instead.
func canDirectCtorArgMaterialize(prod *virtualProducer) bool {
	if prod == nil || prod.template == nil {
		return false
	}

	for i, f := range prod.template.Fields {
		if f.SrcKind != CtorFieldArg || f.ArgIdx != i {
			return false
		}
	}

	return true
}

// canPatchShapeMaterialize reports whether a virtual object can be
// materialized by a zero-argument constructor call followed by storing every
// current virtual field value into its own property (in place when the
// instance has the expected resultShapeID, else via qjs_rt_put_field_ic by
// live atom).
func canPatchShapeMaterialize(prod *virtualProducer) bool {
	if prod == nil || prod.template == nil {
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

	// Commit nested consumer bindings. They are never the final use: the
	// outermost consumer releases the virtual fields after its whole body.
	for _, nb := range bind.nested {
		nPrep := consPrep.nestedInlines[nb.callIdx]
		if nPrep == nil {
			continue
		}

		nb.bind.vobjID = bind.vobjID
		nb.bind.vobj = bind.vobj
		nb.bind.isLastUse = false
		attachConsumerBinding(nPrep, nb.pSlot, nb.bind)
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
