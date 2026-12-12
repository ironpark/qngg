package build

// The bytecode control-flow analysis of baseline's cfg.go (finally
// specialization, static stack depths and catch stacks, basic blocks in
// reverse postorder, IC site numbering), extended in O0 for early returns
// from for-of loops that baseline rejects. On all shared functions,
// MIR's IC site numbers must equal the aot_ic indices baseline's Tier 1
// code records feedback under (docs/mir-plan.md §10 M4, "hidden
// coupling"), and those depend on the finally clone order, the block order
// and the object literal and call pairing rules below.
// TestSiteNumberingMatchesBaseline checks the port against baseline.

import (
	"errors"
	"fmt"
	"slices"

	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
)

// Limits on baseline compilation of a single function. Functions exceeding
// these fall back cleanly to the QuickJS interpreter.
const (
	maxBaselineLocals = 45_000
	maxGosubDepth     = 6
	maxGosubInsts     = 65_536

	// maxBaselineInsts caps the QuickJS bytecode instructions of a function.
	// Wasmtime compiles each function in one piece, and Cranelift's time and
	// memory grow faster than linearly with function size: a 39,416-instruction
	// webpack module factory in prettier took 57 s to compile (mostly in
	// register allocation), coffeescript's 38,404-instruction Jison parser
	// tables 40 s, and an 88,166-instruction function over 37 GB. Such
	// functions are module factories and generated tables that run once, so
	// the interpreter loses nothing on them.
	maxBaselineInsts = 32_768

	// maxVarRefLocals is baseline's varref.go limit, which decides how
	// unsupportedReason counts captured variables.
	maxVarRefLocals = 16
)

// catchFrame describes one active JS_TAG_CATCH_OFFSET marker on the operand
// stack: either a try/catch handler (isIter == false) or a for..of iterator
// cleanup frame (isIter == true, where slot-2 is iter and slot-1 is next).
type catchFrame struct {
	slot       int
	targetInst int  // index into cfg.insts (-1 when isIter)
	targetBlk  int  // RPO block ID (-1 when isIter)
	isIter     bool // true for OpForOfStart's CATCH_OFFSET(0)
}

func catchesEqual(a, b []catchFrame) bool {
	return slices.Equal(a, b)
}

// cfgInst is one instruction in the post-gosub-inlining stream with static
// stack-depth and catch-stack annotations.
type cfgInst struct {
	inst       qjsbc.Inst
	depth      int          // operand stack depth before this instruction
	afterDepth int          // operand stack depth after normal completion
	catches    []catchFrame // active catch/iterator frames before this instruction
	nipSlot    int          // for OpNipCatch: target catchFrame.slot
	icIndex    int          // for IC ops: 0-based index, -1 otherwise
	litFields  []int        // for fused OpObject: indices of its K OpDefineField insts
	litSlotIdx int          // for fused OpDefineField: property slot index 0..K-1, -1 otherwise
	dummyClose bool         // iterator_close after nip_catch has already removed its marker
	icKind     mir.SiteKind // kind of the IC site (icIndex >= 0)
}

// cfgBlock is one reachable basic block of a compiled function.
type cfgBlock struct {
	id           int // reverse-postorder index 0..len(blocks)-1
	start, end   int // instruction range [start, end) in cfg.insts
	entryDepth   int
	entryCatches []catchFrame

	succs        []*cfgBlock // normal control-flow successors ([taken, fallthrough] for branch)
	catchSuccs   []*cfgBlock // catch handler blocks reachable on exception from this block
	allSuccs     []*cfgBlock // deduplicated union of succs and catchSuccs
	preds        []*cfgBlock // predecessors in the full CFG (normal + catch)
	isCatchEntry bool

	header   bool // target of a retreating edge
	fwdPreds int
	idom     int
}

// funcCFG holds the analyzed control-flow graph of one function.
type funcCFG struct {
	fn           *qjsbc.Func
	insts        []cfgInst
	blocks       []*cfgBlock
	blockAt      []int // instruction index -> RPO block ID, -1 if not a block start
	maxStack     int   // static upper bound on operand stack depth
	icCount      int   // number of get_field / get_field2 / put_field / get_length sites
	hasCatches   bool
	hasIterClose bool
	reducible    bool

	// gosubRets[i], when gosubRets is non-nil, lists the finally return
	// addresses on the operand stack before insts[i] (see gosubRet).
	gosubRets [][]gosubRet
	// placeholder[i] marks the push_i32 0 the cloner put in place of the
	// return address an OpGosub pushes.
	placeholder []bool
}

// gosubRet is one finally block return address that the interpreter's
// OpGosub would have pushed: the cloned stream pushes a placeholder 0 in its
// place (see eliminateGosub).
type gosubRet struct {
	push  int // index of the placeholder's push instruction
	slot  int // operand stack slot (the push's depth; -1 if unknown)
	retPC int // bytecode offset the interpreter's OpRet returns to
}

// unsupportedReason reports why fn cannot be compiled by baseline, or "" if
// all opcodes and function flags are supported.
func unsupportedReason(fn *qjsbc.Func) (string, int) {
	if fn.Kind != qjsbc.FuncNormal {
		return fmt.Sprintf("non-normal function kind %d", fn.Kind), -1
	}

	if len(fn.Insts) == 0 {
		return "empty bytecode", -1
	}

	if fn.VarRefCount > 0 && len(fn.VarDefs) != fn.ArgCount+fn.VarCount {
		return "captured var_refs without vardefs metadata", -1
	}

	// Reserve headroom for params (6), internal pointers, and scratch locals.
	estLocals := fn.ArgCount + fn.VarCount + fn.StackSize + 32
	if fn.VarRefCount <= maxVarRefLocals {
		estLocals += fn.VarRefCount
	}

	if estLocals > maxBaselineLocals {
		return fmt.Sprintf("local count %d exceeds limit %d", estLocals, maxBaselineLocals), -1
	}

	if len(fn.Insts) > maxBaselineInsts {
		return fmt.Sprintf("%d bytecode instructions exceed limit %d", len(fn.Insts), maxBaselineInsts), -1
	}

	for _, in := range fn.Insts {
		if !isSupportedOp(in.Op) {
			return fmt.Sprintf("unsupported opcode %s", in.Op), in.PC
		}
	}

	return "", -1
}

// isSupportedOp reports whether op is lowered by the baseline compiler.
func isSupportedOp(op qjsbc.Op) bool {
	switch op {
	case qjsbc.OpInvalid,
		qjsbc.OpEval, qjsbc.OpApplyEval,
		qjsbc.OpImport,
		qjsbc.OpWithGetVar, qjsbc.OpWithPutVar, qjsbc.OpWithDeleteVar,
		qjsbc.OpWithMakeRef, qjsbc.OpWithGetRef, qjsbc.OpWithGetRefUndef,
		qjsbc.OpForAwaitOfStart,
		qjsbc.OpInitialYield, qjsbc.OpYield, qjsbc.OpYieldStar, qjsbc.OpAsyncYieldStar,
		qjsbc.OpAwait, qjsbc.OpReturnAsync,
		qjsbc.OpUsingDisposeInit, qjsbc.OpUsingDispose, qjsbc.OpUsingDisposeAsync,
		qjsbc.OpUsingDisposeMerge, qjsbc.OpUsingDisposeEnd, qjsbc.OpUsingCheck:
		return false
	default:
		return true
	}
}

// buildCFG specializes any OpGosub/OpRet subroutines, builds basic blocks,
// computes static stack depths and active catch stacks, numbers the IC
// sites as baseline does (with its object literal fusion, which MIR does
// not perform but whose aot_ic slot it must leave in place) and finds the
// retreating edges.
func buildCFG(fn *qjsbc.Func, o0 bool) (*funcCFG, error) {
	rawInsts, rets, err := eliminateGosub(fn.Insts)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errGosub, err)
	}

	cfg := &funcCFG{
		fn:      fn,
		insts:   make([]cfgInst, len(rawInsts)),
		blockAt: make([]int, len(rawInsts)+1),
	}

	for i, in := range rawInsts {
		// QuickJS emit_return pops the iterator's marker with nip_catch,
		// rotates the return value below iter/next, then pushes a dummy
		// undefined. Resumable builds retain baseline's CFG restrictions.
		dummy := o0 && in.Op == qjsbc.OpIteratorClose && i >= 3 &&
			rawInsts[i-3].Op == qjsbc.OpNipCatch && rawInsts[i-2].Op == qjsbc.OpRot3r && rawInsts[i-1].Op == qjsbc.OpUndefined
		cfg.insts[i] = cfgInst{
			inst:       in,
			dummyClose: dummy,
			depth:      -1,
			afterDepth: -1,
			nipSlot:    -1,
			icIndex:    -1,
			litSlotIdx: -1,
		}
	}

	for i := range cfg.blockAt {
		cfg.blockAt[i] = -1
	}

	if err := cfg.propagateStates(); err != nil {
		return nil, err
	}

	if rets != nil {
		// The cloner's stack positions are not exact (after OpNipCatch):
		// take each return address's slot from its push's depth.
		cfg.placeholder = make([]bool, len(cfg.insts))

		for _, rs := range rets {
			for k := range rs {
				rs[k].slot = -1
				if p := rs[k].push; p >= 0 && p < len(cfg.insts) && cfg.insts[p].inst.Op == qjsbc.OpPushI32 {
					rs[k].slot = cfg.insts[p].depth
					cfg.placeholder[p] = true
				}
			}
		}

		cfg.gosubRets = rets
	}

	cfg.splitAndOrderBlocks()
	cfg.analyzeObjLiterals()
	cfg.analyzeStandaloneCallSites()
	cfg.analyzeStructure()

	return cfg, nil
}

// gosubKey uniquely identifies a specialized bytecode point: instruction index
// plus the active OpGosub return stack and operand-stack slot of each return PC.
type gosubKey struct {
	idx      int
	gDepth   int
	stackPos int
	ret      [maxGosubDepth]int
	retSlot  [maxGosubDepth]int
	// push is the output index of each return address's push (for
	// funcCFG.gosubRets). The other fields determine it.
	push [maxGosubDepth]int
}

type gosubFixup struct {
	outIdx int
	target gosubKey
}

type gosubCloner struct {
	insts   []qjsbc.Inst
	limit   int
	indexOf map[gosubKey]int
	out     []qjsbc.Inst
	outRets [][]gosubRet // per out instruction: the return stack it was cloned for
	queue   []gosubKey
	fixups  []gosubFixup
}

// eliminateGosub clones OpGosub/OpRet finally subroutines per return stack so
// every resulting instruction has a unique static operand-stack depth. If the
// function uses no OpGosub/OpRet, it returns insts unchanged. It also returns
// for each resulting instruction the finally return addresses on the operand
// stack before it (nil if the function uses no OpGosub/OpRet).
func eliminateGosub(insts []qjsbc.Inst) ([]qjsbc.Inst, [][]gosubRet, error) {
	hasGosub := false

	for _, in := range insts {
		if in.Op == qjsbc.OpGosub || in.Op == qjsbc.OpRet {
			hasGosub = true

			break
		}
	}

	if !hasGosub {
		return insts, nil, nil
	}

	cl := &gosubCloner{
		insts:   insts,
		limit:   min(max(len(insts)*8, 4096), maxGosubInsts),
		indexOf: make(map[gosubKey]int, len(insts)),
		queue:   []gosubKey{{idx: 0}},
	}

	out, err := cl.run()
	if err != nil {
		return nil, nil, err
	}

	for len(cl.outRets) < len(out) {
		cl.outRets = append(cl.outRets, nil)
	}

	return out, cl.outRets, nil
}

// noteRets records the return stack of key k for every instruction appended
// to cl.out since index from.
func (cl *gosubCloner) noteRets(from int, k gosubKey) {
	var rets []gosubRet

	for d := range k.gDepth {
		ret := k.ret[d]
		if ret < 0 || ret >= len(cl.insts) {
			continue
		}

		rets = append(rets, gosubRet{push: k.push[d], retPC: cl.insts[ret].PC})
	}

	for len(cl.outRets) < len(cl.out) {
		if len(cl.outRets) >= from {
			cl.outRets = append(cl.outRets, rets)
		} else {
			cl.outRets = append(cl.outRets, nil)
		}
	}
}

func (cl *gosubCloner) enqueue(k gosubKey) error {
	if _, ok := cl.indexOf[k]; ok {
		return nil
	}

	if len(cl.out) >= cl.limit {
		return fmt.Errorf("finally specialization exceeds %d instructions", cl.limit)
	}

	cl.queue = append(cl.queue, k)

	return nil
}

func (cl *gosubCloner) emitGoto(pc int, tgt gosubKey) error {
	cl.fixups = append(cl.fixups, gosubFixup{outIdx: len(cl.out), target: tgt})
	cl.out = append(cl.out, qjsbc.Inst{Op: qjsbc.OpGoto, PC: pc, Target: -1})

	return cl.enqueue(tgt)
}

func (cl *gosubCloner) run() ([]qjsbc.Inst, error) {
	for len(cl.queue) > 0 {
		cur := cl.queue[0]
		cl.queue = cl.queue[1:]

		if _, seen := cl.indexOf[cur]; seen {
			continue
		}

		if err := cl.traceChunk(cur); err != nil {
			return nil, err
		}
	}

	for _, fx := range cl.fixups {
		resolved, ok := cl.indexOf[fx.target]
		if !ok {
			return nil, fmt.Errorf("unresolved gosub target %d", fx.target.idx)
		}

		cl.out[fx.outIdx].Target = resolved
	}

	return cl.out, nil
}

func (cl *gosubCloner) traceChunk(cur gosubKey) error {
	for cur.idx < len(cl.insts) {
		if _, seen := cl.indexOf[cur]; seen {
			return cl.emitGoto(cl.insts[cur.idx].PC, cur)
		}

		if len(cl.out)+2 > cl.limit {
			return fmt.Errorf("finally specialization exceeds %d instructions", cl.limit)
		}

		cl.indexOf[cur] = len(cl.out)
		in := cl.insts[cur.idx]
		from := len(cl.out)

		done, next, err := cl.stepInst(cur, in)
		if err != nil {
			return err
		}

		cl.noteRets(from, cur)

		if done {
			return nil
		}

		cur = next
	}

	return nil
}

func (cl *gosubCloner) stepInst(cur gosubKey, in qjsbc.Inst) (bool, gosubKey, error) {
	switch in.Op {
	case qjsbc.OpGosub:
		if cur.gDepth >= maxGosubDepth {
			return true, cur, fmt.Errorf("finally nesting exceeds limit %d", maxGosubDepth)
		}

		next := cur
		next.ret[next.gDepth] = cur.idx + 1
		next.retSlot[next.gDepth] = cur.stackPos
		next.push[next.gDepth] = len(cl.out)
		next.gDepth++
		next.stackPos++
		next.idx = in.Target

		cl.out = append(cl.out, qjsbc.Inst{Op: qjsbc.OpPushI32, PC: in.PC, A: 0, Target: -1})

		return true, cur, cl.emitGoto(in.PC, next)
	case qjsbc.OpRet:
		if cur.gDepth == 0 {
			return true, cur, fmt.Errorf("op_ret with empty gosub stack at pc %d", in.PC)
		}

		retKey := cur
		retKey.gDepth--
		retKey.idx = retKey.ret[retKey.gDepth]
		retKey.stackPos = retKey.retSlot[retKey.gDepth]
		retKey.ret[retKey.gDepth] = 0
		retKey.retSlot[retKey.gDepth] = 0
		retKey.push[retKey.gDepth] = 0

		cl.out = append(cl.out, qjsbc.Inst{Op: qjsbc.OpDrop, PC: in.PC, Target: -1})

		return true, cur, cl.emitGoto(in.PC, retKey)
	case qjsbc.OpGoto:
		tgt := cur
		tgt.idx = in.Target

		return true, cur, cl.emitGoto(in.PC, tgt)
	case qjsbc.OpIfFalse, qjsbc.OpIfTrue:
		cur.stackPos--
		tgt := cur
		tgt.idx = in.Target
		cl.fixups = append(cl.fixups, gosubFixup{outIdx: len(cl.out), target: tgt})
		cp := in
		cp.Target = -1
		cl.out = append(cl.out, cp)
		cur.idx++

		return false, cur, cl.enqueue(tgt)
	case qjsbc.OpCatch:
		tgt := cur
		tgt.idx = in.Target
		tgt.stackPos++
		cl.fixups = append(cl.fixups, gosubFixup{outIdx: len(cl.out), target: tgt})
		cp := in
		cp.Target = -1
		cl.out = append(cl.out, cp)
		cur.stackPos++
		cur.idx++

		return false, cur, cl.enqueue(tgt)
	case qjsbc.OpReturn, qjsbc.OpReturnUndef, qjsbc.OpTailCall, qjsbc.OpTailCallMethod,
		qjsbc.OpThrow, qjsbc.OpThrowError:
		cl.out = append(cl.out, in)

		return true, cur, nil
	default:
		cl.out = append(cl.out, in)

		cur = advanceGosubStackPos(cur, in)
		cur.idx++

		return false, cur, nil
	}
}

// advanceGosubStackPos updates cur.stackPos and unwinds cur.gDepth if an
// instruction (such as OpDrop before a break/continue inside finally) pops
// a pushed gosub return PC off the operand stack.
func advanceGosubStackPos(cur gosubKey, in qjsbc.Inst) gosubKey {
	pop, push, err := opStackDelta(in, cur.stackPos, nil)
	if err != nil {
		// OpNipCatch cannot know catch depth without full catch stack; keep stackPos conservative.
		return cur
	}

	if in.Op == qjsbc.OpDrop && cur.gDepth > 0 && cur.stackPos-1 == cur.retSlot[cur.gDepth-1] {
		cur.gDepth--
		cur.ret[cur.gDepth] = 0
		cur.retSlot[cur.gDepth] = 0
		cur.push[cur.gDepth] = 0
	}

	cur.stackPos = cur.stackPos - pop + push

	return cur
}

// propagateStates computes the static operand stack depth and active catch
// stack at every reachable instruction.
func (c *funcCFG) propagateStates() error {
	type state struct {
		idx     int
		depth   int
		catches []catchFrame
	}

	c.insts[0].depth = 0
	work := []state{{idx: 0, depth: 0}}

	visit := func(idx, depth int, catches []catchFrame) error {
		pushed, err := c.visitState(idx, depth, catches)
		if err != nil {
			return err
		}

		if pushed {
			work = append(work, state{idx: idx, depth: depth, catches: c.insts[idx].catches})
		}

		return nil
	}

	for len(work) > 0 {
		cur := work[len(work)-1]
		work = work[:len(work)-1]

		if err := c.propagateOne(cur.idx, cur.depth, cur.catches, visit); err != nil {
			return err
		}
	}

	c.scanReachableFeatures()

	return nil
}

func (c *funcCFG) visitState(idx, depth int, catches []catchFrame) (bool, error) {
	if idx < 0 || idx >= len(c.insts) {
		return false, fmt.Errorf("branch target %d out of range", idx)
	}

	if depth < 0 {
		return false, fmt.Errorf("negative stack depth %d at inst %d", depth, idx)
	}

	ci := &c.insts[idx]
	if ci.depth >= 0 {
		if ci.depth != depth {
			return false, fmt.Errorf("stack depth mismatch at pc %d: got %d, want %d", ci.inst.PC, depth, ci.depth)
		}

		if !catchesEqual(ci.catches, catches) {
			return false, fmt.Errorf("catch stack mismatch at pc %d", ci.inst.PC)
		}

		return false, nil
	}

	ci.depth = depth
	ci.catches = slices.Clone(catches)

	if depth > c.maxStack {
		c.maxStack = depth
	}

	return true, nil
}

func (c *funcCFG) propagateOne(
	idx, depth int,
	catches []catchFrame,
	visit func(int, int, []catchFrame) error,
) error {
	ci := &c.insts[idx]
	in := ci.inst

	afterDepth, afterCatches, nipSlot, err := stepStackState(in, depth, catches, ci.dummyClose)
	if err != nil {
		return fmt.Errorf("at pc %d (%s): %w", in.PC, in.Op, err)
	}

	ci.afterDepth = afterDepth
	ci.nipSlot = nipSlot

	if afterDepth > c.maxStack {
		c.maxStack = afterDepth
	}

	if in.Op == qjsbc.OpCatch {
		c.hasCatches = true

		if err := visit(in.Target, depth+1, catches); err != nil {
			return err
		}
	}

	if in.Op == qjsbc.OpForOfStart {
		c.hasIterClose = true
	}

	switch in.Op {
	case qjsbc.OpGoto:
		return visit(in.Target, afterDepth, afterCatches)
	case qjsbc.OpIfFalse, qjsbc.OpIfTrue:
		if err := visit(in.Target, afterDepth, afterCatches); err != nil {
			return err
		}

		return visit(idx+1, afterDepth, afterCatches)
	case qjsbc.OpReturn, qjsbc.OpReturnUndef, qjsbc.OpTailCall, qjsbc.OpTailCallMethod,
		qjsbc.OpThrow, qjsbc.OpThrowError:
		return nil
	default:
		return visit(idx+1, afterDepth, afterCatches)
	}
}

func (c *funcCFG) scanReachableFeatures() {
	for i := range c.insts {
		ci := &c.insts[i]
		if ci.depth < 0 {
			continue
		}

		switch ci.inst.Op {
		case qjsbc.OpGetField, qjsbc.OpGetField2, qjsbc.OpPutField, qjsbc.OpGetLength,
			qjsbc.OpGetVar, qjsbc.OpGetVarUndef, qjsbc.OpPutVar,
			qjsbc.OpInstanceof:
			ci.icIndex = c.icCount
			ci.icKind = siteKindOf(ci.inst.Op)
			c.icCount++
		}
	}
}

// siteKindOf returns the IC site kind of an IC-bearing opcode.
func siteKindOf(op qjsbc.Op) mir.SiteKind {
	switch op {
	case qjsbc.OpGetField:
		return mir.SiteGetField
	case qjsbc.OpGetField2:
		return mir.SiteGetField2
	case qjsbc.OpPutField:
		return mir.SitePutField
	case qjsbc.OpGetLength:
		return mir.SiteGetLength
	case qjsbc.OpGetVar, qjsbc.OpGetVarUndef:
		return mir.SiteGetVar
	case qjsbc.OpPutVar:
		return mir.SitePutVar
	case qjsbc.OpInstanceof:
		return mir.SiteInstanceof
	case qjsbc.OpCall, qjsbc.OpTailCall:
		return mir.SiteCall
	case qjsbc.OpObject:
		return mir.SiteObjectLiteral
	default:
		return 0
	}
}

// stepStackState advances (depth, catches) across one instruction.
func stepStackState(in qjsbc.Inst, depth int, catches []catchFrame, dummy bool) (int, []catchFrame, int, error) {
	pop, push, err := opStackDelta(in, depth, catches)
	if err != nil {
		return 0, nil, -1, err
	}

	if depth < pop {
		return 0, nil, -1, fmt.Errorf("stack underflow: depth %d < pop %d", depth, pop)
	}

	nextDepth := depth - pop + push
	nextCatches := catches
	nipSlot := -1

	switch in.Op {
	case qjsbc.OpCatch:
		nextCatches = append(slices.Clone(catches), catchFrame{
			slot:       depth,
			targetInst: in.Target,
			targetBlk:  -1,
		})
	case qjsbc.OpForOfStart:
		nextCatches = append(slices.Clone(catches), catchFrame{
			slot:       depth + 1,
			targetInst: -1,
			targetBlk:  -1,
			isIter:     true,
		})
	case qjsbc.OpNipCatch:
		if len(catches) == 0 {
			return 0, nil, -1, errors.New("nip_catch with empty catch stack")
		}

		top := catches[len(catches)-1]
		nipSlot = top.slot
		nextDepth = top.slot + 1
		nextCatches = slices.Clone(catches[:len(catches)-1])
	case qjsbc.OpIteratorClose:
		if dummy {
			if len(catches) > 0 && catches[len(catches)-1].slot >= depth-3 {
				return 0, nil, -1, errors.New("iterator_close pops across an outer catch marker")
			}

			break
		}

		if len(catches) == 0 || !catches[len(catches)-1].isIter || catches[len(catches)-1].slot != depth-1 {
			return 0, nil, -1, errors.New("iterator_close without matching iterator catch marker")
		}

		nextCatches = slices.Clone(catches[:len(catches)-1])
	case qjsbc.OpDrop:
		nextCatches = popCatchIfSlot(catches, depth-1)
	case qjsbc.OpNip:
		nextCatches = popCatchIfSlot(catches, depth-2)
	case qjsbc.OpNip1:
		nextCatches = popCatchIfSlot(catches, depth-3)
	default:
		if len(catches) > 0 && depth-pop <= catches[len(catches)-1].slot && !isTerminatorOp(in.Op) {
			return 0, nil, -1, fmt.Errorf("instruction pops across catch marker at slot %d", catches[len(catches)-1].slot)
		}
	}

	return nextDepth, nextCatches, nipSlot, nil
}

func popCatchIfSlot(catches []catchFrame, slot int) []catchFrame {
	if len(catches) > 0 && catches[len(catches)-1].slot == slot {
		return slices.Clone(catches[:len(catches)-1])
	}

	return catches
}

func isTerminatorOp(op qjsbc.Op) bool {
	switch op {
	case qjsbc.OpReturn, qjsbc.OpReturnUndef, qjsbc.OpTailCall, qjsbc.OpTailCallMethod,
		qjsbc.OpThrow, qjsbc.OpThrowError:
		return true
	default:
		return false
	}
}

type stackDeltaEntry struct {
	set  bool
	pop  int8
	push int8
}

// fixedDeltas stores (pop, push) for every fixed-arity supported opcode.
var fixedDeltas = [qjsbc.OpCount]stackDeltaEntry{
	// 0 -> 0
	qjsbc.OpNop:                 {true, 0, 0},
	qjsbc.OpGoto:                {true, 0, 0},
	qjsbc.OpSetLocUninitialized: {true, 0, 0},
	qjsbc.OpCloseLoc:            {true, 0, 0},
	qjsbc.OpDecLoc:              {true, 0, 0},
	qjsbc.OpIncLoc:              {true, 0, 0},
	qjsbc.OpDefineVar:           {true, 0, 0},
	qjsbc.OpCheckDefineVar:      {true, 0, 0},
	qjsbc.OpCheckCtor:           {true, 0, 0},
	qjsbc.OpReturnUndef:         {true, 0, 0},
	qjsbc.OpThrowError:          {true, 0, 0},

	// 0 -> 1
	qjsbc.OpPushI32:         {true, 0, 1},
	qjsbc.OpPushBigintI32:   {true, 0, 1},
	qjsbc.OpPushConst:       {true, 0, 1},
	qjsbc.OpFclosure:        {true, 0, 1},
	qjsbc.OpPushAtomValue:   {true, 0, 1},
	qjsbc.OpPrivateSymbol:   {true, 0, 1},
	qjsbc.OpPushEmptyString: {true, 0, 1},
	qjsbc.OpUndefined:       {true, 0, 1},
	qjsbc.OpNull:            {true, 0, 1},
	qjsbc.OpPushThis:        {true, 0, 1},
	qjsbc.OpPushFalse:       {true, 0, 1},
	qjsbc.OpPushTrue:        {true, 0, 1},
	qjsbc.OpObject:          {true, 0, 1},
	qjsbc.OpSpecialObject:   {true, 0, 1},
	qjsbc.OpRest:            {true, 0, 1},
	qjsbc.OpInitCtor:        {true, 0, 1},
	qjsbc.OpGetVarUndef:     {true, 0, 1},
	qjsbc.OpGetVar:          {true, 0, 1},
	qjsbc.OpDeleteVar:       {true, 0, 1},
	qjsbc.OpGetLoc:          {true, 0, 1},
	qjsbc.OpGetArg:          {true, 0, 1},
	qjsbc.OpGetVarRef:       {true, 0, 1},
	qjsbc.OpGetLocCheck:     {true, 0, 1},
	qjsbc.OpGetVarRefCheck:  {true, 0, 1},
	qjsbc.OpCatch:           {true, 0, 1},

	// 0 -> 2
	qjsbc.OpMakeLocRef:    {true, 0, 2},
	qjsbc.OpMakeArgRef:    {true, 0, 2},
	qjsbc.OpMakeVarRefRef: {true, 0, 2},
	qjsbc.OpMakeVarRef:    {true, 0, 2},

	// 1 -> 0
	qjsbc.OpDrop:               {true, 1, 0},
	qjsbc.OpReturn:             {true, 1, 0},
	qjsbc.OpThrow:              {true, 1, 0},
	qjsbc.OpPutVar:             {true, 1, 0},
	qjsbc.OpPutVarInit:         {true, 1, 0},
	qjsbc.OpDefineFunc:         {true, 1, 0},
	qjsbc.OpPutLoc:             {true, 1, 0},
	qjsbc.OpPutArg:             {true, 1, 0},
	qjsbc.OpPutVarRef:          {true, 1, 0},
	qjsbc.OpPutLocCheck:        {true, 1, 0},
	qjsbc.OpPutLocCheckInit:    {true, 1, 0},
	qjsbc.OpPutVarRefCheck:     {true, 1, 0},
	qjsbc.OpPutVarRefCheckInit: {true, 1, 0},
	qjsbc.OpAddLoc:             {true, 1, 0},
	qjsbc.OpIfFalse:            {true, 1, 0},
	qjsbc.OpIfTrue:             {true, 1, 0},

	// 1 -> 1
	qjsbc.OpSetLoc:            {true, 1, 1},
	qjsbc.OpSetArg:            {true, 1, 1},
	qjsbc.OpSetVarRef:         {true, 1, 1},
	qjsbc.OpGetField:          {true, 1, 1},
	qjsbc.OpGetLength:         {true, 1, 1},
	qjsbc.OpGetSuper:          {true, 1, 1},
	qjsbc.OpSetName:           {true, 1, 1},
	qjsbc.OpCheckObject:       {true, 1, 1},
	qjsbc.OpToObject:          {true, 1, 1},
	qjsbc.OpToPropkey:         {true, 1, 1},
	qjsbc.OpForInStart:        {true, 1, 1},
	qjsbc.OpNeg:               {true, 1, 1},
	qjsbc.OpPlus:              {true, 1, 1},
	qjsbc.OpDec:               {true, 1, 1},
	qjsbc.OpInc:               {true, 1, 1},
	qjsbc.OpNot:               {true, 1, 1},
	qjsbc.OpLnot:              {true, 1, 1},
	qjsbc.OpTypeof:            {true, 1, 1},
	qjsbc.OpIsUndefinedOrNull: {true, 1, 1},
	qjsbc.OpIsUndefined:       {true, 1, 1},
	qjsbc.OpIsNull:            {true, 1, 1},
	qjsbc.OpTypeofIsUndefined: {true, 1, 1},
	qjsbc.OpTypeofIsFunction:  {true, 1, 1},

	// 1 -> 2, 1 -> 3
	qjsbc.OpDup:                  {true, 1, 2},
	qjsbc.OpCheckCtorReturn:      {true, 1, 2},
	qjsbc.OpGetField2:            {true, 1, 2},
	qjsbc.OpPostDec:              {true, 1, 2},
	qjsbc.OpPostInc:              {true, 1, 2},
	qjsbc.OpIteratorGetValueDone: {true, 1, 2},
	qjsbc.OpForInNext:            {true, 1, 3},
	qjsbc.OpForOfStart:           {true, 1, 3},

	// 2 -> *
	qjsbc.OpPutField:        {true, 2, 0},
	qjsbc.OpAddBrand:        {true, 2, 0},
	qjsbc.OpNip:             {true, 2, 1},
	qjsbc.OpRegexp:          {true, 2, 1},
	qjsbc.OpGetPrivateField: {true, 2, 1},
	qjsbc.OpGetArrayEl:      {true, 2, 1},
	qjsbc.OpDefineField:     {true, 2, 1},
	qjsbc.OpSetProto:        {true, 2, 1},
	qjsbc.OpDefineMethod:    {true, 2, 1},
	qjsbc.OpDelete:          {true, 2, 1},
	qjsbc.OpMul:             {true, 2, 1},
	qjsbc.OpDiv:             {true, 2, 1},
	qjsbc.OpMod:             {true, 2, 1},
	qjsbc.OpAdd:             {true, 2, 1},
	qjsbc.OpSub:             {true, 2, 1},
	qjsbc.OpShl:             {true, 2, 1},
	qjsbc.OpSar:             {true, 2, 1},
	qjsbc.OpShr:             {true, 2, 1},
	qjsbc.OpAnd:             {true, 2, 1},
	qjsbc.OpXor:             {true, 2, 1},
	qjsbc.OpOr:              {true, 2, 1},
	qjsbc.OpPow:             {true, 2, 1},
	qjsbc.OpLt:              {true, 2, 1},
	qjsbc.OpLte:             {true, 2, 1},
	qjsbc.OpGt:              {true, 2, 1},
	qjsbc.OpGte:             {true, 2, 1},
	qjsbc.OpInstanceof:      {true, 2, 1},
	qjsbc.OpIn:              {true, 2, 1},
	qjsbc.OpEq:              {true, 2, 1},
	qjsbc.OpNeq:             {true, 2, 1},
	qjsbc.OpStrictEq:        {true, 2, 1},
	qjsbc.OpStrictNeq:       {true, 2, 1},
	qjsbc.OpPrivateIn:       {true, 2, 1},
	qjsbc.OpSwap:            {true, 2, 2},
	qjsbc.OpCheckBrand:      {true, 2, 2},
	qjsbc.OpGetArrayEl2:     {true, 2, 2},
	qjsbc.OpSetNameComputed: {true, 2, 2},
	qjsbc.OpSetHomeObject:   {true, 2, 2},
	qjsbc.OpDefineClass:     {true, 2, 2},
	qjsbc.OpToPropkey2:      {true, 2, 2},
	qjsbc.OpDup1:            {true, 2, 3},
	qjsbc.OpInsert2:         {true, 2, 3},
	qjsbc.OpGetRefValue:     {true, 2, 3},
	qjsbc.OpDup2:            {true, 2, 4},

	// 3 -> *, 4 -> *, 5 -> *
	qjsbc.OpPutRefValue:          {true, 3, 0},
	qjsbc.OpPutPrivateField:      {true, 3, 0},
	qjsbc.OpPutArrayEl:           {true, 3, 0},
	qjsbc.OpIteratorClose:        {true, 3, 0},
	qjsbc.OpApply:                {true, 3, 1},
	qjsbc.OpDefinePrivateField:   {true, 3, 1},
	qjsbc.OpGetSuperValue:        {true, 3, 1},
	qjsbc.OpDefineMethodComputed: {true, 3, 1},
	qjsbc.OpNip1:                 {true, 3, 2},
	qjsbc.OpDefineArrayEl:        {true, 3, 2},
	qjsbc.OpAppend:               {true, 3, 2},
	qjsbc.OpPerm3:                {true, 3, 3},
	qjsbc.OpRot3l:                {true, 3, 3},
	qjsbc.OpRot3r:                {true, 3, 3},
	qjsbc.OpDefineClassComputed:  {true, 3, 3},
	qjsbc.OpInsert3:              {true, 3, 4},
	qjsbc.OpDup3:                 {true, 3, 6},
	qjsbc.OpPutSuperValue:        {true, 4, 0},
	qjsbc.OpSwap2:                {true, 4, 4},
	qjsbc.OpPerm4:                {true, 4, 4},
	qjsbc.OpRot4l:                {true, 4, 4},
	qjsbc.OpInsert4:              {true, 4, 5},
	qjsbc.OpPerm5:                {true, 5, 5},
	qjsbc.OpRot5l:                {true, 5, 5},
}

// opStackDelta returns (pop, push) for one canonical instruction.
func opStackDelta(in qjsbc.Inst, depth int, catches []catchFrame) (int, int, error) {
	if int(in.Op) < len(fixedDeltas) && fixedDeltas[in.Op].set {
		e := fixedDeltas[in.Op]

		return int(e.pop), int(e.push), nil
	}

	switch in.Op {
	case qjsbc.OpCall:
		return 1 + int(in.A), 1, nil
	case qjsbc.OpTailCall:
		return 1 + int(in.A), 0, nil
	case qjsbc.OpCallMethod:
		return 2 + int(in.A), 1, nil
	case qjsbc.OpTailCallMethod:
		return 2 + int(in.A), 0, nil
	case qjsbc.OpCallConstructor:
		return 2 + int(in.A), 1, nil
	case qjsbc.OpArrayFrom:
		return int(in.A), 1, nil
	case qjsbc.OpForOfNext:
		if need := 3 + int(in.A); depth < need {
			return 0, 0, fmt.Errorf("for_of_next offset %d exceeds depth %d", need, depth)
		}

		return 0, 2, nil
	case qjsbc.OpIteratorNext:
		if depth < 4 {
			return 0, 0, fmt.Errorf("iterator_next requires depth >= 4, got %d", depth)
		}

		return 1, 1, nil
	case qjsbc.OpIteratorCall:
		if depth < 4 {
			return 0, 0, fmt.Errorf("iterator_call requires depth >= 4, got %d", depth)
		}

		return 1, 2, nil
	case qjsbc.OpCopyDataProperties:
		mask := int(in.A)
		maxOff := max(1+(mask&3), max(1+((mask>>2)&7), 1+((mask>>5)&7)))

		if depth < maxOff {
			return 0, 0, fmt.Errorf("copy_data_properties offset %d exceeds depth %d", maxOff, depth)
		}

		return 0, 0, nil
	case qjsbc.OpNipCatch:
		if len(catches) == 0 {
			return 0, 0, errors.New("nip_catch with no active catch")
		}

		return depth - catches[len(catches)-1].slot, 1, nil
	default:
		return 0, 0, fmt.Errorf("unhandled opcode %s in stack delta", in.Op)
	}
}

// splitAndOrderBlocks partitions reachable instructions into basic blocks,
// links normal and catch edges, and numbers reachable blocks in reverse postorder.
func (c *funcCFG) splitAndOrderBlocks() {
	leader, catchTarget := c.findBlockLeaders()
	rawBlocks, rawAt := c.createRawBlocks(leader, catchTarget)
	c.linkBlockEdges(rawBlocks, rawAt)
	c.orderBlocksRPO(rawBlocks, rawAt)
	c.resolveAllCatchBlocks()
}

func (c *funcCFG) findBlockLeaders() (leader, catchTarget []bool) {
	n := len(c.insts)
	leader = make([]bool, n)
	catchTarget = make([]bool, n)
	leader[0] = true

	markNext := func(i int) {
		if i+1 < n && c.insts[i+1].depth >= 0 {
			leader[i+1] = true
		}
	}

	for i := range c.insts {
		if c.insts[i].depth < 0 {
			continue
		}

		in := c.insts[i].inst

		switch in.Op {
		case qjsbc.OpGoto, qjsbc.OpIfFalse, qjsbc.OpIfTrue:
			leader[in.Target] = true

			markNext(i)
		case qjsbc.OpCatch:
			leader[in.Target] = true
			catchTarget[in.Target] = true

			markNext(i)
		case qjsbc.OpReturn, qjsbc.OpReturnUndef, qjsbc.OpTailCall, qjsbc.OpTailCallMethod,
			qjsbc.OpThrow, qjsbc.OpThrowError:
			markNext(i)
		}
	}

	return leader, catchTarget
}

func (c *funcCFG) createRawBlocks(leader, catchTarget []bool) ([]*cfgBlock, []int) {
	n := len(c.insts)
	rawBlocks := make([]*cfgBlock, 0, 16)
	rawAt := make([]int, n)

	for i := range rawAt {
		rawAt[i] = -1
	}

	for i := 0; i < n; {
		if c.insts[i].depth < 0 {
			i++

			continue
		}

		end := i + 1
		for end < n && !leader[end] && c.insts[end].depth >= 0 {
			end++
		}

		b := &cfgBlock{
			id:           -1,
			start:        i,
			end:          end,
			entryDepth:   c.insts[i].depth,
			entryCatches: c.insts[i].catches,
			isCatchEntry: catchTarget[i],
		}
		rawAt[i] = len(rawBlocks)
		rawBlocks = append(rawBlocks, b)
		i = end
	}

	return rawBlocks, rawAt
}

func addUniqueBlock(list []*cfgBlock, t *cfgBlock) []*cfgBlock {
	if slices.Contains(list, t) {
		return list
	}

	return append(list, t)
}

func (c *funcCFG) linkBlockEdges(rawBlocks []*cfgBlock, rawAt []int) {
	n := len(c.insts)

	for _, b := range rawBlocks {
		last := c.insts[b.end-1].inst

		switch last.Op {
		case qjsbc.OpGoto:
			b.succs = []*cfgBlock{rawBlocks[rawAt[last.Target]]}
		case qjsbc.OpIfFalse, qjsbc.OpIfTrue:
			b.succs = []*cfgBlock{rawBlocks[rawAt[last.Target]], rawBlocks[rawAt[b.end]]}
		case qjsbc.OpReturn, qjsbc.OpReturnUndef, qjsbc.OpTailCall, qjsbc.OpTailCallMethod,
			qjsbc.OpThrow, qjsbc.OpThrowError:
		default:
			if b.end < n && rawAt[b.end] >= 0 {
				b.succs = []*cfgBlock{rawBlocks[rawAt[b.end]]}
			}
		}

		for _, s := range b.succs {
			b.allSuccs = addUniqueBlock(b.allSuccs, s)
		}

		c.linkBlockCatchEdges(b, rawBlocks, rawAt)
	}
}

func (c *funcCFG) linkBlockCatchEdges(b *cfgBlock, rawBlocks []*cfgBlock, rawAt []int) {
	for i := b.start; i < b.end; i++ {
		ci := &c.insts[i]
		if ci.inst.Op == qjsbc.OpCatch {
			t := rawBlocks[rawAt[ci.inst.Target]]
			b.catchSuccs = addUniqueBlock(b.catchSuccs, t)
			b.allSuccs = addUniqueBlock(b.allSuccs, t)
		}

		for _, fr := range slices.Backward(ci.catches) {
			if !fr.isIter {
				t := rawBlocks[rawAt[fr.targetInst]]
				b.catchSuccs = addUniqueBlock(b.catchSuccs, t)
				b.allSuccs = addUniqueBlock(b.allSuccs, t)

				break
			}
		}
	}
}

func (c *funcCFG) orderBlocksRPO(rawBlocks []*cfgBlock, rawAt []int) {
	visited := make([]bool, len(rawBlocks))
	post := make([]*cfgBlock, 0, len(rawBlocks))

	var dfs func(idx int)

	dfs = func(idx int) {
		visited[idx] = true
		b := rawBlocks[idx]

		for _, s := range b.succs {
			if sIdx := rawAt[s.start]; !visited[sIdx] {
				dfs(sIdx)
			}
		}

		for _, s := range b.catchSuccs {
			if sIdx := rawAt[s.start]; !visited[sIdx] {
				dfs(sIdx)
			}
		}

		post = append(post, b)
	}

	dfs(0)
	slices.Reverse(post)

	c.blocks = post

	for rpo, b := range c.blocks {
		b.id = rpo
		c.blockAt[b.start] = rpo
	}

	for _, b := range c.blocks {
		for _, s := range b.allSuccs {
			s.preds = append(s.preds, b)
		}
	}
}

func (c *funcCFG) resolveAllCatchBlocks() {
	resolve := func(frames []catchFrame) {
		for i := range frames {
			if !frames[i].isIter {
				frames[i].targetBlk = c.blockAt[frames[i].targetInst]
			}
		}
	}

	for i := range c.insts {
		if c.insts[i].depth >= 0 {
			resolve(c.insts[i].catches)
		}
	}

	for _, b := range c.blocks {
		resolve(b.entryCatches)
	}
}

// analyzeStructure computes dominators, marks the targets of retreating
// edges and checks reducibility.
func (c *funcCFG) analyzeStructure() {
	idom := c.computeDominators()

	for i, b := range c.blocks {
		b.idom = idom[i]
	}

	c.reducible = c.classifyEdges(idom)
}

func (c *funcCFG) computeDominators() []int {
	n := len(c.blocks)
	idom := make([]int, n)

	for i := range idom {
		idom[i] = -1
	}

	idom[0] = 0

	intersect := func(a, b int) int {
		for a != b {
			for a > b {
				a = idom[a]
			}

			for b > a {
				b = idom[b]
			}
		}

		return a
	}

	for changed := true; changed; {
		changed = false

		for i := 1; i < n; i++ {
			if d := intersectPreds(c.blocks[i].preds, idom, intersect); d >= 0 && idom[i] != d {
				idom[i] = d
				changed = true
			}
		}
	}

	return idom
}

func intersectPreds(preds []*cfgBlock, idom []int, intersect func(a, b int) int) int {
	newIDom := -1

	for _, p := range preds {
		if idom[p.id] < 0 {
			continue
		}

		if newIDom < 0 {
			newIDom = p.id
		} else {
			newIDom = intersect(p.id, newIDom)
		}
	}

	return newIDom
}

func (c *funcCFG) classifyEdges(idom []int) bool {
	dominates := func(a, b int) bool {
		for cur := b; cur >= a; cur = idom[cur] {
			if cur == a {
				return true
			}

			if cur == 0 {
				break
			}
		}

		return false
	}

	reducible := true

	for _, b := range c.blocks {
		for _, p := range b.preds {
			if p.id < b.id {
				b.fwdPreds++
			} else {
				if !dominates(b.id, p.id) {
					reducible = false
				}

				b.header = true
			}
		}

		for _, h := range b.catchSuccs {
			if h.id <= b.id {
				reducible = false
			}
		}
	}

	return reducible
}

// maxFusedObjLitProps matches QJS_INLINE_PROP_MAX in internal/qjswasm/patches/quickjs.patch.
const maxFusedObjLitProps = 8

// analyzeObjLiterals identifies same-block OpObject + OpDefineField sequences
// whose object slot is never read, duplicated, or escaped between OpObject and
// its static non-index distinct OpDefineField initializers. Each matched site
// allocates one IC slot on OpObject and tags its fields with their final
// property slot indices 0..K-1.
func (c *funcCFG) analyzeObjLiterals() {
	for _, b := range c.blocks {
		for i := b.start; i < b.end; i++ {
			if c.insts[i].inst.Op != qjsbc.OpObject {
				continue
			}

			fields := c.matchFusedObjLiteral(b, i)
			if len(fields) == 0 {
				continue
			}

			c.insts[i].litFields = fields
			c.insts[i].icIndex = c.icCount
			c.insts[i].icKind = mir.SiteObjectLiteral
			c.icCount++

			for slotIdx, fIdx := range fields {
				c.insts[fIdx].litSlotIdx = slotIdx
			}
		}
	}
}

func (c *funcCFG) matchFusedObjLiteral(b *cfgBlock, start int) []int {
	objCI := &c.insts[start]
	d := objCI.depth

	var (
		fields []int
		seen   [maxFusedObjLitProps]qjsbc.AtomID
	)

	for j := start + 1; j < b.end; j++ {
		cj := &c.insts[j]
		op := cj.inst.Op

		if cj.depth <= d || op == qjsbc.OpCopyDataProperties || op == qjsbc.OpNipCatch ||
			op == qjsbc.OpGoto || op == qjsbc.OpIfFalse || op == qjsbc.OpIfTrue ||
			isTerminatorOp(op) {
			break
		}

		pop, _, err := opStackDelta(cj.inst, cj.depth, cj.catches)
		if err != nil {
			break
		}

		if cj.depth-pop > d {
			continue
		}

		if cj.depth-pop < d || op != qjsbc.OpDefineField || len(fields) >= maxFusedObjLitProps {
			break
		}

		atom := cj.inst.Atom
		if atom == qjsbc.AtomNull || atom&qjsbc.AtomTagInt != 0 || !catchesEqual(cj.catches, objCI.catches) {
			break
		}

		if slices.Contains(seen[:len(fields)], atom) {
			break
		}

		seen[len(fields)] = atom
		fields = append(fields, j)
	}

	return fields
}

// analyzeStandaloneCallSites allocates one QJSAOTPropIC slot on each reachable
// OpCall / OpTailCall instruction that is not already paired with a global
// OpGetVar / OpGetVarUndef or global-chain OpGetField lookup in the same basic
// block, enabling Tier 1 -> Tier 1.5 specialization for dynamic callbacks,
// closures, and local/argument function calls.
func (c *funcCFG) analyzeStandaloneCallSites() {
	for _, b := range c.blocks {
		paired := c.collectPairedBlockCalls(b)

		for i := b.start; i < b.end; i++ {
			ci := &c.insts[i]
			if ci.icIndex >= 0 || paired[i] {
				continue
			}

			if ci.inst.Op == qjsbc.OpCall || ci.inst.Op == qjsbc.OpTailCall {
				ci.icIndex = c.icCount
				ci.icKind = mir.SiteCall
				c.icCount++
			}
		}
	}
}

func (c *funcCFG) collectPairedBlockCalls(b *cfgBlock) map[int]bool {
	var paired map[int]bool

	for i := b.start; i < b.end; i++ {
		callIdx, ok := c.pairedCallForLookup(b, i)
		if !ok {
			continue
		}

		if paired == nil {
			paired = make(map[int]bool)
		}

		paired[callIdx] = true
	}

	return paired
}

func (c *funcCFG) pairedCallForLookup(b *cfgBlock, i int) (int, bool) {
	ci := &c.insts[i]

	switch ci.inst.Op {
	case qjsbc.OpSpecialObject:
		if ci.inst.A != rtabi.SpecialObjectThisFunc {
			return -1, false
		}

		callIdx, _, ok := findPairedGlobalCall(c, b, i)

		return callIdx, ok
	case qjsbc.OpGetVar, qjsbc.OpGetVarUndef:
		if ci.icIndex < 0 {
			return -1, false
		}

		callIdx, _, ok := findPairedGlobalCall(c, b, i)

		return callIdx, ok
	case qjsbc.OpGetField:
		if ci.icIndex < 0 {
			return -1, false
		}

		idx, _, matched := findPairedFieldCall(c, b, i)
		if !matched {
			return -1, false
		}

		if chain := traceGlobalChainBackward(c, b, i-1, ci.depth-1, ci.icIndex); len(chain) >= 2 {
			return idx, true
		}
	}

	return -1, false
}

// The call pairing helpers of baseline's speculate.go, ctor_inline.go and
// compile.go, which decide which calls get a standalone IC site.

func findPairedGlobalCall(cfg *funcCFG, b *cfgBlock, gvIdx int) (int, int, bool) {
	return findPairedCallForSlot(cfg, b, gvIdx, cfg.insts[gvIdx].depth)
}

func findPairedFieldCall(cfg *funcCFG, b *cfgBlock, gfIdx int) (int, int, bool) {
	return findPairedCallForSlot(cfg, b, gfIdx, cfg.insts[gfIdx].depth-1)
}

func findPairedCallForSlot(cfg *funcCFG, b *cfgBlock, lookupIdx, fnSlot int) (int, int, bool) {
	if fnSlot < 0 {
		return -1, 0, false
	}

	for k := lookupIdx + 1; k < b.end; k++ {
		ck := &cfg.insts[k]
		if ck.inst.Op == qjsbc.OpCall || ck.inst.Op == qjsbc.OpTailCall {
			argc := int(ck.inst.A)
			if ck.depth-argc-1 == fnSlot {
				return k, argc, true
			}
		}

		if isUnsafeBorrowBarrier(ck.inst.Op) {
			return -1, 0, false
		}

		pop, _, err := opStackDelta(ck.inst, ck.depth, ck.catches)
		if err != nil || ck.depth-pop <= fnSlot {
			return -1, 0, false
		}
	}

	return -1, 0, false
}

func traceGlobalChainBackward(cfg *funcCFG, b *cfgBlock, startIdx, targetSlot, tailIC int) []int {
	var rev []int
	if tailIC >= 0 {
		rev = append(rev, tailIC)
	}

	for k := startIdx; k >= b.start; k-- {
		ck := &cfg.insts[k]
		if ck.afterDepth != targetSlot+1 {
			return nil
		}

		switch ck.inst.Op {
		case qjsbc.OpGetField:
			if ck.icIndex < 0 || ck.depth != targetSlot+1 {
				return nil
			}

			rev = append(rev, ck.icIndex)
		case qjsbc.OpGetVar, qjsbc.OpGetVarUndef:
			if ck.icIndex < 0 || ck.depth != targetSlot {
				return nil
			}

			rev = append(rev, ck.icIndex)
			slices.Reverse(rev)

			return rev
		default:
			return nil
		}
	}

	return nil
}

func isUnsafeBorrowBarrier(op qjsbc.Op) bool {
	switch op {
	case qjsbc.OpCatch, qjsbc.OpNipCatch, qjsbc.OpForOfStart, qjsbc.OpForOfNext,
		qjsbc.OpIteratorClose, qjsbc.OpIteratorNext, qjsbc.OpIteratorCall,
		qjsbc.OpCopyDataProperties, qjsbc.OpGoto, qjsbc.OpIfFalse, qjsbc.OpIfTrue:
		return true
	default:
		return isTerminatorOp(op)
	}
}
