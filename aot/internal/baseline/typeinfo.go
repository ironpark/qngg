package baseline

import (
	"slices"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

// valType is the abstract type lattice for intra-procedural baseline type
// inference. It tracks provable representation invariants with 100% ES2023 +
// BigInt soundness:
//
//	      vtAny
//	        |
//	     vtNonRC
//	      /   \
//	vtUninit  vtNum
//	          /   \
//	     vtInt32 vtFloat
//	          \   /
//	          vtBot
//
// Stack slots with type vtInt32 live exclusively in Wasm i32 locals
// (stackI32[s]); vtFloat and vtNum live exclusively in Wasm f64 locals
// (stackF64[s]); vtNonRC and vtAny live in NaN-boxed i64 locals (stackSlot[s]).
type valType uint8

const (
	vtBot    valType = iota // unreachable
	vtInt32                 // guaranteed JS_TAG_INT (signed 32-bit int; never -0.0, never RC)
	vtFloat                 // guaranteed JS_TAG_FLOAT64 (never RC)
	vtNum                   // guaranteed JS_TAG_INT or JS_TAG_FLOAT64 (never BigInt, never RC)
	vtUninit                // uninitialized local (JS_UNDEFINED at function entry; never RC)
	vtNonRC                 // guaranteed non-refcounted (int/float/bool/null/undefined/catch)
	vtAny                   // arbitrary JSValue (may be RC or BigInt)
)

// isUnboxedI32 reports whether a stack slot of type t is stored in stackI32.
func (t valType) isUnboxedI32() bool { return t == vtInt32 }

// isUnboxedF64 reports whether a stack slot of type t is stored in stackF64.
func (t valType) isUnboxedF64() bool { return t == vtFloat || t == vtNum }

// isNum reports whether t is guaranteed to be a JS Number (int32 or float64).
func (t valType) isNum() bool { return t == vtInt32 || t == vtFloat || t == vtNum }

// isNonRC reports whether t is guaranteed not to be refcounted or BigInt.
func (t valType) isNonRC() bool { return t != vtAny }

// isBoxed reports whether a stack slot of type t lives in stackSlot (i64).
func (t valType) isBoxed() bool { return !t.isUnboxedI32() && !t.isUnboxedF64() }

func joinValType(a, b valType) valType {
	if a == vtBot {
		return b
	}

	if b == vtBot || a == b {
		return a
	}

	if a == vtAny || b == vtAny {
		return vtAny
	}

	if a.isNum() && b.isNum() {
		return vtNum
	}

	return vtNonRC
}

// localRep describes the chosen Wasm storage representation for one
// non-captured JS local variable (var[0..VarCount-1]).
type localRep uint8

const (
	repAny   localRep = iota // boxed i64 in varLocal[i] with refcount management
	repNonRC                 // boxed i64 in varLocal[i], guaranteed non-RC (zero dup/free)
	repF64                   // unboxed Wasm f64 in varF64[i] (zero box/unbox/dup/free)
	repI32                   // unboxed Wasm i32 in varI32[i] (zero box/unbox/dup/free)
)

// funcTypeInfo holds the converged type inference results for one function.
type funcTypeInfo struct {
	varRep      []localRep  // len == fn.VarCount (repAny for captured vars)
	blockEntry  [][]valType // per block: entry stack types [0..entryDepth)
	instIn      [][]valType // per inst: stack types before inst [0..depth)
	instOut     [][]valType // per inst: stack types after inst [0..afterDepth)
	instVarIn   []valType   // per inst (GetLoc/PutLoc/SetLoc/IncLoc/DecLoc/AddLoc): local type before inst
	needI32Slot []bool      // len == cfg.maxStack: true iff stackI32[s] is used
	needF64Slot []bool      // len == cfg.maxStack: true iff stackF64[s] is used
}

type typeState struct {
	vars  []valType
	stack []valType
}

func (s *typeState) clone() typeState {
	return typeState{
		vars:  slices.Clone(s.vars),
		stack: slices.Clone(s.stack),
	}
}

func (s *typeState) joinFrom(other *typeState) bool {
	changed := false

	for i := range s.vars {
		if j := joinValType(s.vars[i], other.vars[i]); j != s.vars[i] {
			s.vars[i] = j
			changed = true
		}
	}

	for i := range s.stack {
		if j := joinValType(s.stack[i], other.stack[i]); j != s.stack[i] {
			s.stack[i] = j
			changed = true
		}
	}

	return changed
}

// analyzeFuncTypes runs a two-pass forward dataflow analysis over cfg:
//  1. Infer flow-sensitive local types to promote non-captured numeric/non-RC
//     locals to repI32, repF64, or repNonRC.
//  2. Finalize per-block and per-instruction stack types consistent with varRep
//     so loop headers never oscillate between i32 and f64 representations.
func analyzeFuncTypes(cfg *funcCFG, locVarRef map[int]int, specFieldType []valType) *funcTypeInfo {
	fn := cfg.fn
	varCount := fn.VarCount

	// Pass 1: discover local write/read types and promote varRep.
	p1 := runTypeDataflow(cfg, locVarRef, nil, specFieldType)
	varRep := chooseLocalReps(cfg, locVarRef, p1)

	// Pass 2: compute finalized stack and local types using chosen varRep.
	// Pass 1 types are representation-agnostic, but pass 2 types are what
	// the emitter sees: reading a boxed (repNonRC/repAny) local yields at best
	// vtNonRC (a numeric value loses its vtNum-ness), and reading a repF64
	// local yields vtNum even where pass 1 proved vtInt32. A store into a
	// repI32/repF64 local must find its value in the matching unboxed stack
	// slot (emitPutOrSetLocTyped, emitAddLoc), so demote any local whose
	// pass-2 stores do not fit its rep and re-run pass 2 until none does.
	// Demotion only coarsens reads, so this terminates (each local demotes
	// at most twice: repI32 -> repF64 -> repNonRC).
	p2 := runTypeDataflow(cfg, locVarRef, varRep, specFieldType)
	for demoteMismatchedStores(cfg, locVarRef, varRep, p1.obs, p2, specFieldType) {
		p2 = runTypeDataflow(cfg, locVarRef, varRep, specFieldType)
	}

	info := &funcTypeInfo{
		varRep:      varRep,
		blockEntry:  make([][]valType, len(cfg.blocks)),
		instIn:      make([][]valType, len(cfg.insts)),
		instOut:     make([][]valType, len(cfg.insts)),
		instVarIn:   make([]valType, len(cfg.insts)),
		needI32Slot: make([]bool, cfg.maxStack),
		needF64Slot: make([]bool, cfg.maxStack),
	}

	for bIdx, b := range cfg.blocks {
		st := p2.entry[bIdx]
		if st == nil {
			continue
		}

		info.blockEntry[bIdx] = slices.Clone(st.stack)
		markSlotNeeds(info, st.stack)

		cur := st.clone()

		for i := b.start; i < b.end; i++ {
			ci := &cfg.insts[i]
			info.instIn[i] = slices.Clone(cur.stack[:ci.depth])
			markSlotNeeds(info, info.instIn[i])

			if idx := localOpIndex(ci.inst); idx >= 0 && idx < varCount {
				info.instVarIn[i] = cur.vars[idx]
			}

			stepTypeInst(fn, i, ci, &cur, locVarRef, varRep, nil, specFieldType)
			info.instOut[i] = slices.Clone(cur.stack[:ci.afterDepth])
			markSlotNeeds(info, info.instOut[i])
		}
	}

	return info
}

func markSlotNeeds(info *funcTypeInfo, slots []valType) {
	for s, t := range slots {
		if t.isUnboxedI32() {
			info.needI32Slot[s] = true
		} else if t.isUnboxedF64() {
			info.needF64Slot[s] = true
		}
	}
}

type dataflowResult struct {
	entry []*typeState
	obs   *localObservations
}

type localObservations struct {
	writeJoin      []valType
	readNonI32     []bool
	readNonNum     []bool
	hasTDZ         []bool
	usedInIncDec   []bool
	usedAsArrayKey []bool
	everRead       []bool
	everWritten    []bool
}

func newLocalObservations(varCount int) *localObservations {
	return &localObservations{
		writeJoin:      make([]valType, varCount),
		readNonI32:     make([]bool, varCount),
		readNonNum:     make([]bool, varCount),
		hasTDZ:         make([]bool, varCount),
		usedInIncDec:   make([]bool, varCount),
		usedAsArrayKey: make([]bool, varCount),
		everRead:       make([]bool, varCount),
		everWritten:    make([]bool, varCount),
	}
}

func runTypeDataflow(
	cfg *funcCFG,
	locVarRef map[int]int,
	varRep []localRep,
	specFieldType []valType,
) dataflowResult {
	fn := cfg.fn
	entry := make([]*typeState, len(cfg.blocks))

	var obs *localObservations
	if varRep == nil {
		obs = newLocalObservations(fn.VarCount)
	}

	initVars := make([]valType, fn.VarCount)
	for i := range fn.VarCount {
		if _, isCap := locVarRef[i]; isCap {
			initVars[i] = vtAny
		} else {
			initVars[i] = vtUninit
		}
	}

	entry[0] = &typeState{vars: initVars, stack: make([]valType, 0)}

	inQueue := make([]bool, len(cfg.blocks))
	work := []int{0}
	inQueue[0] = true

	propagate := func(target int, vars, stack []valType) {
		if mergeTypeState(entry, target, vars, stack) && !inQueue[target] {
			work = append(work, target)
			inQueue[target] = true
		}
	}

	for len(work) > 0 {
		bIdx := work[0]
		work = work[1:]
		inQueue[bIdx] = false

		processTypeBlock(cfg, bIdx, entry[bIdx], locVarRef, varRep, obs, specFieldType, propagate)
	}

	if obs != nil {
		obs = collectConvergedObs(cfg, locVarRef, entry, specFieldType)
	}

	return dataflowResult{entry: entry, obs: obs}
}

func mergeTypeState(entry []*typeState, target int, vars, stack []valType) bool {
	if entry[target] == nil {
		entry[target] = &typeState{
			vars:  slices.Clone(vars),
			stack: slices.Clone(stack),
		}

		return true
	}

	tmp := typeState{vars: vars, stack: stack}

	return entry[target].joinFrom(&tmp)
}

func processTypeBlock(
	cfg *funcCFG,
	bIdx int,
	entryState *typeState,
	locVarRef map[int]int,
	varRep []localRep,
	obs *localObservations,
	specFieldType []valType,
	propagate func(target int, vars, stack []valType),
) {
	b := cfg.blocks[bIdx]
	cur := entryState.clone()

	propagateCatch := func(catches []catchFrame, vars, stack []valType) {
		for _, fr := range slices.Backward(catches) {
			if fr.isIter {
				continue
			}

			catchStack := make([]valType, fr.slot+1)
			copy(catchStack, stack[:fr.slot])
			catchStack[fr.slot] = vtAny
			propagate(fr.targetBlk, vars, catchStack)

			return
		}
	}

	for i := b.start; i < b.end; i++ {
		ci := &cfg.insts[i]
		if len(ci.catches) > 0 && opRCContract(ci).canThrow {
			propagateCatch(ci.catches, cur.vars, cur.stack)
		}

		stepTypeInst(cfg.fn, i, ci, &cur, locVarRef, varRep, obs, specFieldType)
	}

	if b.end == b.start {
		return
	}

	last := &cfg.insts[b.end-1]
	for _, succ := range b.succs {
		if succ.id <= b.id && len(last.catches) > 0 {
			propagateCatch(last.catches, cur.vars, cur.stack[:last.afterDepth])
		}

		propagate(succ.id, cur.vars, cur.stack[:last.afterDepth])
	}
}

func collectConvergedObs(
	cfg *funcCFG,
	locVarRef map[int]int,
	entry []*typeState,
	specFieldType []valType,
) *localObservations {
	fn := cfg.fn
	obs := newLocalObservations(fn.VarCount)

	for bIdx, b := range cfg.blocks {
		st := entry[bIdx]
		if st == nil {
			continue
		}

		cur := st.clone()

		for i := b.start; i < b.end; i++ {
			ci := &cfg.insts[i]
			markArrayKeyLocal(cfg, b, i, obs)
			stepTypeInst(fn, i, ci, &cur, locVarRef, nil, obs, specFieldType)
		}
	}

	return obs
}

// markArrayKeyLocal detects non-captured OpGetLoc loads immediately consumed
// as array indices (e.g. `arr[currentRow]`, `arr[++pos]`) so integer-domain
// index locals stay in GPRs (repNonRC) rather than paying FP<->int conversions
// in repF64.
func markArrayKeyLocal(cfg *funcCFG, b *cfgBlock, i int, obs *localObservations) {
	ci := &cfg.insts[i]
	if ci.inst.Op != qjsbc.OpGetLoc {
		return
	}

	idx := int(ci.inst.A)
	if idx < 0 || idx >= len(obs.usedAsArrayKey) {
		return
	}

	slotD := ci.depth

	for k := i + 1; k < b.end; k++ {
		ck := &cfg.insts[k]
		if (ck.inst.Op == qjsbc.OpGetArrayEl && ck.depth-slotD == 1) ||
			(ck.inst.Op == qjsbc.OpPutArrayEl && ck.depth-slotD == 2) {
			obs.usedAsArrayKey[idx] = true

			return
		}

		if (ck.inst.Op == qjsbc.OpInc || ck.inst.Op == qjsbc.OpDec ||
			ck.inst.Op == qjsbc.OpPostInc || ck.inst.Op == qjsbc.OpPostDec) &&
			ck.depth-slotD == 1 {
			continue
		}

		if (ck.inst.Op == qjsbc.OpSetLoc || ck.inst.Op == qjsbc.OpPutLoc) &&
			int(ck.inst.A) == idx && ck.depth-slotD >= 1 {
			continue
		}

		pop, _, err := opStackDelta(ck.inst, ck.depth, ck.catches)
		if err != nil || ck.depth-pop <= slotD {
			return
		}
	}
}

func chooseLocalReps(cfg *funcCFG, locVarRef map[int]int, res dataflowResult) []localRep {
	n := cfg.fn.VarCount
	reps := make([]localRep, n)
	obs := res.obs

	for i := range n {
		if _, isCap := locVarRef[i]; isCap {
			reps[i] = repAny

			continue
		}

		if obs.hasTDZ[i] {
			if obs.writeJoin[i] != vtAny {
				reps[i] = repNonRC
			} else {
				reps[i] = repAny
			}

			continue
		}

		if !obs.everWritten[i] {
			reps[i] = repNonRC

			continue
		}

		wj := obs.writeJoin[i]

		switch {
		case wj == vtInt32 && !obs.readNonI32[i] && !obs.usedInIncDec[i]:
			reps[i] = repI32
		case wj.isNum() && !obs.readNonNum[i] && !obs.usedAsArrayKey[i]:
			reps[i] = repF64
		case wj.isNonRC():
			reps[i] = repNonRC
		default:
			reps[i] = repAny
		}
	}

	return reps
}

// demoteMismatchedStores walks the converged pass-2 states of p2 and demotes
// every non-captured repI32 local that some write (see localStoreType) stores
// a value not typed vtInt32, and every repF64 local stored a value not typed
// as a number. A demoted repI32 local becomes repF64 when all its pass-2
// stores are numbers and pass 1 allows repF64 (see chooseLocalReps); anything
// else becomes repNonRC, which pass 1 proved sound (its write join is
// numeric). It reports whether any local was demoted.
func demoteMismatchedStores(
	cfg *funcCFG,
	locVarRef map[int]int,
	varRep []localRep,
	p1Obs *localObservations,
	p2 dataflowResult,
	specFieldType []valType,
) bool {
	fn := cfg.fn
	mismatch := make([]bool, fn.VarCount)
	storeJoin := make([]valType, fn.VarCount)

	for bIdx, b := range cfg.blocks {
		st := p2.entry[bIdx]
		if st == nil {
			continue
		}

		cur := st.clone()

		for i := b.start; i < b.end; i++ {
			ci := &cfg.insts[i]
			if idx, valT, ok := localStoreType(ci, &cur, locVarRef); ok {
				storeJoin[idx] = joinValType(storeJoin[idx], valT)

				switch varRep[idx] {
				case repI32:
					mismatch[idx] = mismatch[idx] || valT != vtInt32
				case repF64:
					mismatch[idx] = mismatch[idx] || !valT.isNum()
				}
			}

			stepTypeInst(fn, i, ci, &cur, locVarRef, varRep, nil, specFieldType)
		}
	}

	demoted := false

	for idx, bad := range mismatch {
		if !bad {
			continue
		}

		demoted = true

		if varRep[idx] == repI32 && storeJoin[idx].isNum() &&
			!p1Obs.readNonNum[idx] && !p1Obs.usedAsArrayKey[idx] {
			varRep[idx] = repF64
		} else {
			varRep[idx] = repNonRC
		}
	}

	return demoted
}

// localStoreType reports the non-captured local ci writes and the pass-2 type
// of the value the emitter stores there given state cur before ci: the stored
// stack value for OpPutLoc/OpSetLoc, vtNum for OpIncLoc/OpDecLoc (whose only
// unboxed form is the repF64 f64.add), and for OpAddLoc vtNum when the
// right-hand side is a number (emitAddLoc's repF64 fast path) or vtAny when
// it takes the boxed path.
func localStoreType(ci *cfgInst, cur *typeState, locVarRef map[int]int) (int, valType, bool) {
	idx := int(ci.inst.A)
	if _, isCap := locVarRef[idx]; isCap || idx < 0 || idx >= len(cur.vars) {
		return 0, vtBot, false
	}

	switch ci.inst.Op {
	case qjsbc.OpPutLoc, qjsbc.OpSetLoc:
		return idx, cur.stack[ci.depth-1], true
	case qjsbc.OpIncLoc, qjsbc.OpDecLoc:
		return idx, vtNum, true
	case qjsbc.OpAddLoc:
		if cur.stack[ci.depth-1].isNum() {
			return idx, vtNum, true
		}

		return idx, vtAny, true
	default:
		return 0, vtBot, false
	}
}

func localOpIndex(in qjsbc.Inst) int {
	switch in.Op {
	case qjsbc.OpGetLoc, qjsbc.OpPutLoc, qjsbc.OpSetLoc,
		qjsbc.OpSetLocUninitialized, qjsbc.OpGetLocCheck,
		qjsbc.OpPutLocCheck, qjsbc.OpPutLocCheckInit,
		qjsbc.OpIncLoc, qjsbc.OpDecLoc, qjsbc.OpAddLoc:
		return int(in.A)
	default:
		return -1
	}
}

// stepTypeInst advances abstract type state cur across ci.
func stepTypeInst(
	fn *qjsbc.Func,
	instIdx int,
	ci *cfgInst,
	cur *typeState,
	locVarRef map[int]int,
	varRep []localRep,
	obs *localObservations,
	specFieldType []valType,
) {
	in := ci.inst
	d := ci.depth

	ensureStack := func(n int) {
		if len(cur.stack) < n {
			cur.stack = append(cur.stack, make([]valType, n-len(cur.stack))...)
		}
	}

	ensureStack(ci.afterDepth)

	if stepLocalType(ci, cur, locVarRef, varRep, obs) {
		cur.stack = cur.stack[:ci.afterDepth]

		return
	}

	if stepStackPermType(ci, cur) {
		cur.stack = cur.stack[:ci.afterDepth]

		return
	}

	if stepConstOrArithType(fn, ci, cur) {
		cur.stack = cur.stack[:ci.afterDepth]

		return
	}

	// Default conservative transfer for all remaining opcodes: preserve slots
	// below d - pop and mark newly pushed slots as vtAny.
	pop, _, _ := opStackDelta(in, d, ci.catches)
	base := d - pop

	switch in.Op {
	case qjsbc.OpNipCatch:
		// Keeps top value at ci.nipSlot.
		cur.stack[ci.nipSlot] = cur.stack[d-1]
	case qjsbc.OpDelete, qjsbc.OpDeleteVar, qjsbc.OpIn, qjsbc.OpPrivateIn, qjsbc.OpInstanceof,
		qjsbc.OpTypeofIsUndefined, qjsbc.OpTypeofIsFunction,
		qjsbc.OpIsUndefined, qjsbc.OpIsNull, qjsbc.OpIsUndefinedOrNull:
		cur.stack[base] = vtNonRC
	case qjsbc.OpCatch:
		cur.stack[d] = vtNonRC
	case qjsbc.OpForOfStart:
		cur.stack[d-1] = vtAny
		cur.stack[d] = vtAny
		cur.stack[d+1] = vtNonRC
	case qjsbc.OpCheckCtorReturn:
		cur.stack[d-1] = vtAny
		cur.stack[d] = vtNonRC
	default:
		for s := base; s < ci.afterDepth; s++ {
			cur.stack[s] = vtAny
		}

		if in.Op == qjsbc.OpGetField && instIdx < len(specFieldType) && specFieldType[instIdx] != vtBot {
			cur.stack[base] = specFieldType[instIdx]
		}
	}

	cur.stack = cur.stack[:ci.afterDepth]
}

func stepLocalType(
	ci *cfgInst,
	cur *typeState,
	locVarRef map[int]int,
	varRep []localRep,
	obs *localObservations,
) bool {
	in := ci.inst
	d := ci.depth
	idx := int(in.A)

	switch in.Op {
	case qjsbc.OpGetLoc:
		cur.stack[d] = evalGetLocType(idx, cur.vars[idx], locVarRef, varRep, obs)

		return true
	case qjsbc.OpPutLoc, qjsbc.OpSetLoc:
		stepPutLocType(idx, cur.stack[d-1], cur, locVarRef, varRep, obs)

		return true
	case qjsbc.OpSetLocUninitialized, qjsbc.OpGetLocCheck, qjsbc.OpPutLocCheck, qjsbc.OpPutLocCheckInit:
		stepTDZLocalType(in.Op, idx, d, cur, locVarRef, varRep, obs)

		return true
	case qjsbc.OpIncLoc, qjsbc.OpDecLoc, qjsbc.OpAddLoc:
		stepMutLocalType(in.Op, idx, d, cur, locVarRef, varRep, obs)

		return true
	default:
		return false
	}
}

func stepPutLocType(
	idx int,
	valT valType,
	cur *typeState,
	locVarRef map[int]int,
	varRep []localRep,
	obs *localObservations,
) {
	if _, isCap := locVarRef[idx]; isCap {
		return
	}

	if obs != nil {
		obs.everWritten[idx] = true
		obs.writeJoin[idx] = joinValType(obs.writeJoin[idx], valT)
	}

	cur.vars[idx] = storedLocalType(idx, valT, varRep)
}

func stepTDZLocalType(
	op qjsbc.Op,
	idx, d int,
	cur *typeState,
	locVarRef map[int]int,
	varRep []localRep,
	obs *localObservations,
) {
	_, isCap := locVarRef[idx]

	switch op {
	case qjsbc.OpSetLocUninitialized:
		if isCap {
			return
		}

		if obs != nil {
			obs.hasTDZ[idx] = true
		}

		cur.vars[idx] = vtNonRC
	case qjsbc.OpGetLocCheck:
		if isCap {
			cur.stack[d] = vtAny

			return
		}

		if obs != nil {
			obs.hasTDZ[idx] = true
			obs.everRead[idx] = true
		}

		if varRep != nil && varRep[idx] == repNonRC {
			cur.stack[d] = vtNonRC
		} else {
			cur.stack[d] = vtAny
		}
	default:
		valT := cur.stack[d-1]

		if isCap {
			return
		}

		if obs != nil {
			obs.hasTDZ[idx] = true
			obs.everWritten[idx] = true
			obs.writeJoin[idx] = joinValType(obs.writeJoin[idx], valT)
		}

		if varRep != nil && varRep[idx] == repNonRC {
			cur.vars[idx] = vtNonRC
		} else {
			cur.vars[idx] = vtAny
		}
	}
}

func stepMutLocalType(
	op qjsbc.Op,
	idx, d int,
	cur *typeState,
	locVarRef map[int]int,
	varRep []localRep,
	obs *localObservations,
) {
	if _, isCap := locVarRef[idx]; isCap {
		return
	}

	vt := cur.vars[idx]
	if obs != nil {
		obs.everRead[idx] = true
		obs.everWritten[idx] = true

		if op != qjsbc.OpAddLoc {
			obs.usedInIncDec[idx] = true
		}

		if vt != vtInt32 {
			obs.readNonI32[idx] = true
		}

		if !vt.isNum() {
			obs.readNonNum[idx] = true
		}
	}

	resT := vtAny

	if op == qjsbc.OpAddLoc {
		if vt.isNum() && cur.stack[d-1].isNum() {
			resT = vtNum
		}
	} else if vt.isNonRC() {
		resT = vtNum
	}

	if obs != nil {
		obs.writeJoin[idx] = joinValType(obs.writeJoin[idx], resT)
	}

	cur.vars[idx] = storedLocalType(idx, resT, varRep)
}

func evalGetLocType(
	idx int,
	vt valType,
	locVarRef map[int]int,
	varRep []localRep,
	obs *localObservations,
) valType {
	if _, isCap := locVarRef[idx]; isCap {
		return vtAny
	}

	if obs != nil {
		obs.everRead[idx] = true
		if vt != vtInt32 {
			obs.readNonI32[idx] = true
		}

		if !vt.isNum() {
			obs.readNonNum[idx] = true
		}
	}

	if varRep == nil {
		if vt == vtUninit {
			return vtNonRC
		}

		return vt
	}

	switch varRep[idx] {
	case repI32:
		return vtInt32
	case repF64:
		return vtNum
	case repNonRC:
		if vt == vtInt32 {
			return vtInt32
		}

		return vtNonRC
	default:
		// repAny stored in varLocal[idx]: allow flow-sensitive unwrap of vtInt32
		// (1-instruction i32.wrap_i64) and skip dup on vtNonRC.
		if vt == vtInt32 {
			return vtInt32
		}

		if vt.isNonRC() {
			return vtNonRC
		}

		return vtAny
	}
}

func storedLocalType(idx int, valT valType, varRep []localRep) valType {
	if varRep == nil {
		return valT
	}

	switch varRep[idx] {
	case repI32:
		return vtInt32
	case repF64:
		return vtNum
	case repNonRC:
		if valT == vtInt32 {
			return vtInt32
		}

		return vtNonRC
	default:
		return valT
	}
}

func stepStackPermType(ci *cfgInst, cur *typeState) bool {
	d := ci.depth
	s := cur.stack

	switch ci.inst.Op {
	case qjsbc.OpDrop:
		return true
	case qjsbc.OpNip:
		s[d-2] = s[d-1]

		return true
	case qjsbc.OpNip1:
		s[d-3] = s[d-2]
		s[d-2] = s[d-1]

		return true
	case qjsbc.OpDup:
		s[d] = s[d-1]

		return true
	case qjsbc.OpDup1:
		s[d] = s[d-1]
		s[d-1] = s[d-2]

		return true
	case qjsbc.OpDup2:
		s[d] = s[d-2]
		s[d+1] = s[d-1]

		return true
	case qjsbc.OpDup3:
		s[d] = s[d-3]
		s[d+1] = s[d-2]
		s[d+2] = s[d-1]

		return true
	case qjsbc.OpInsert2:
		s[d] = s[d-1]
		s[d-1] = s[d-2]
		s[d-2] = s[d]

		return true
	case qjsbc.OpInsert3:
		s[d] = s[d-1]
		s[d-1] = s[d-2]
		s[d-2] = s[d-3]
		s[d-3] = s[d]

		return true
	case qjsbc.OpInsert4:
		s[d] = s[d-1]
		s[d-1] = s[d-2]
		s[d-2] = s[d-3]
		s[d-3] = s[d-4]
		s[d-4] = s[d]

		return true
	case qjsbc.OpSwap:
		s[d-2], s[d-1] = s[d-1], s[d-2]

		return true
	case qjsbc.OpSwap2:
		s[d-4], s[d-3], s[d-2], s[d-1] = s[d-2], s[d-1], s[d-4], s[d-3]

		return true
	case qjsbc.OpPerm3:
		s[d-3], s[d-2] = s[d-2], s[d-3]

		return true
	case qjsbc.OpPerm4:
		t := s[d-2]
		s[d-2] = s[d-3]
		s[d-3] = s[d-4]
		s[d-4] = t

		return true
	case qjsbc.OpPerm5:
		t := s[d-2]
		s[d-2] = s[d-3]
		s[d-3] = s[d-4]
		s[d-4] = s[d-5]
		s[d-5] = t

		return true
	case qjsbc.OpRot3l:
		t := s[d-3]
		s[d-3] = s[d-2]
		s[d-2] = s[d-1]
		s[d-1] = t

		return true
	case qjsbc.OpRot3r:
		t := s[d-1]
		s[d-1] = s[d-2]
		s[d-2] = s[d-3]
		s[d-3] = t

		return true
	case qjsbc.OpRot4l:
		t := s[d-4]
		s[d-4] = s[d-3]
		s[d-3] = s[d-2]
		s[d-2] = s[d-1]
		s[d-1] = t

		return true
	case qjsbc.OpRot5l:
		t := s[d-5]
		s[d-5] = s[d-4]
		s[d-4] = s[d-3]
		s[d-3] = s[d-2]
		s[d-2] = s[d-1]
		s[d-1] = t

		return true
	default:
		return false
	}
}

func stepConstOrArithType(fn *qjsbc.Func, ci *cfgInst, cur *typeState) bool {
	in := ci.inst
	d := ci.depth
	s := cur.stack

	switch in.Op {
	case qjsbc.OpPushI32:
		s[d] = vtInt32

		return true
	case qjsbc.OpPushConst:
		switch fn.CPool[in.A].Kind {
		case qjsbc.ConstInt32:
			s[d] = vtInt32
		case qjsbc.ConstFloat64:
			s[d] = vtFloat
		case qjsbc.ConstBool, qjsbc.ConstNull, qjsbc.ConstUndefined:
			s[d] = vtNonRC
		default:
			s[d] = vtAny
		}

		return true
	case qjsbc.OpUndefined, qjsbc.OpNull, qjsbc.OpPushFalse, qjsbc.OpPushTrue:
		s[d] = vtNonRC

		return true
	case qjsbc.OpAdd:
		if s[d-2].isNum() && s[d-1].isNum() {
			s[d-2] = vtNum
		} else {
			s[d-2] = vtAny
		}

		return true
	case qjsbc.OpShr:
		// Unsigned right shift throws TypeError on BigInt and always produces uint32 (vtNum).
		s[d-2] = vtNum

		return true
	case qjsbc.OpSub, qjsbc.OpMul, qjsbc.OpDiv, qjsbc.OpMod, qjsbc.OpPow:
		// In ES2023, mixing BigInt with any non-BigInt (<= vtNonRC) throws TypeError,
		// so normal completion guarantees a Number (vtNum).
		if s[d-2].isNonRC() || s[d-1].isNonRC() {
			s[d-2] = vtNum
		} else {
			s[d-2] = vtAny
		}

		return true
	case qjsbc.OpShl, qjsbc.OpSar, qjsbc.OpAnd, qjsbc.OpXor, qjsbc.OpOr:
		// Bitwise ops with at least one non-BigInt operand always produce int32.
		if s[d-2].isNonRC() || s[d-1].isNonRC() {
			s[d-2] = vtInt32
		} else {
			s[d-2] = vtAny
		}

		return true
	case qjsbc.OpPlus:
		// Unary + throws TypeError on BigInt/Symbol and always produces Number.
		s[d-1] = vtNum

		return true
	case qjsbc.OpNeg, qjsbc.OpInc, qjsbc.OpDec:
		if s[d-1].isNum() {
			s[d-1] = vtNum
		} else {
			s[d-1] = vtAny
		}

		return true
	case qjsbc.OpPostInc, qjsbc.OpPostDec:
		if s[d-1].isNum() {
			s[d-1] = vtNum
			s[d] = vtNum
		} else {
			s[d-1] = vtAny
			s[d] = vtAny
		}

		return true
	case qjsbc.OpNot:
		if s[d-1].isNonRC() {
			s[d-1] = vtInt32
		} else {
			s[d-1] = vtAny
		}

		return true
	case qjsbc.OpLnot, qjsbc.OpLt, qjsbc.OpLte, qjsbc.OpGt, qjsbc.OpGte,
		qjsbc.OpEq, qjsbc.OpNeq, qjsbc.OpStrictEq, qjsbc.OpStrictNeq:
		if in.Op == qjsbc.OpLnot {
			s[d-1] = vtNonRC
		} else {
			s[d-2] = vtNonRC
		}

		return true
	default:
		return false
	}
}
