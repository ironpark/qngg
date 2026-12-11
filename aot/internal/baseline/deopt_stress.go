package baseline

import (
	"crypto/sha256"
	"encoding/binary"
	"maps"
	"slices"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

// Deopt stress mode (Options.DeoptStress).
//
// A test-only mode for the M0 experiment of docs/mir-plan.md: it validates
// qjs_rt_deopt_resume, the runtime helper an optimizing tier will deopt
// through, on the whole test corpus before such a tier exists. At each
// instruction boundary the compiled function asks qjs_rt_deopt_stress_check
// (a deterministic pseudo-random choice the host seeds) whether to deopt. If
// so it spills its frame state in the interpreter's representation into a
// buffer on the shadow stack, transferring ownership of every value to it,
// and returns what qjs_rt_deopt_resume returns: the interpreter resumes the
// call at that instruction.
//
// The spill moves owned values (it does not free them: the exit skips the
// epilogue's frees), dups borrowed ones (read-only arguments alias the
// caller's argv), boxes unboxed i32/f64 locals and stack slots, writes each
// try block's catch offset with its handler's pc (compiled code leaves 0
// there) and each finally block's return address (compiled code pushes a
// placeholder 0 since it clones finally blocks, see eliminateGosub), and
// leaves a placeholder in the slots of captured variables, whose values the
// helper takes from the compiled frame's var_refs.
//
// A compiled function's state at a boundary is the interpreter's only where
// no optimization spans the boundary, so the mode turns off those that do:
// borrowed operands (borrow.go, which leave JS_UNDEFINED in a stack slot
// until the consumer), the borrowed `this` local (this_borrow.go), loop
// versioning, the fused object literal (cfg.go) and the fused typeof
// comparison. The fused compare and branch stays: there is no boundary
// between the two instructions (deoptStressExclFusedBranch).

// Site flags passed to qjs_rt_deopt_resume (QJS_DEOPT_F_* in
// internal/qjswasm/aot_rt_deopt.c).
const (
	deoptFlagFastABI      = 1 << 0
	deoptFlagGosub        = 1 << 1
	deoptFlagCatchHandler = 1 << 2
	deoptFlagDispatcher   = 1 << 3
	deoptFlagMappedArgs   = 1 << 4
	deoptFlagGoto         = 1 << 5
)

// Reasons a reachable instruction boundary has no stress site.
const (
	// DeoptStressExclFusedBranch is the boundary between a comparison and
	// the conditional branch fused with it (emitFusedCmpBranch), which is
	// never materialized.
	DeoptStressExclFusedBranch = "fused compare+branch"
	// DeoptStressExclSplitInst is the second instruction of a split
	// get_loc0_loc1, which has the pc of the first: resuming there would
	// execute both again.
	DeoptStressExclSplitInst = "split get_loc0_loc1"
	// DeoptStressExclDeadHandler is an instruction of a catch handler whose
	// try body cannot throw: it is emitted as unreachable.
	DeoptStressExclDeadHandler = "dead catch handler"
	// DeoptStressExclDispatcher is a boundary of a function with
	// irreducible control flow, compiled in dispatcher mode. JavaScript
	// source does not produce those (only hand-made or mutated bytecode
	// does), so the mode leaves them alone rather than ship untested sites.
	DeoptStressExclDispatcher = "dispatcher mode"
	// DeoptStressExclGosubMismatch is a boundary where the finally return
	// stack the gosub cloner recorded does not fit the operand stack.
	DeoptStressExclGosubMismatch = "finally return stack mismatch"
)

// DeoptStressReport describes the stress sites of a compiled module, for the
// E3 measurements of docs/mir-plan.md (sizes only).
type DeoptStressReport struct {
	// Funcs counts the function bodies compiled with stress sites: a
	// function with a fast-ABI variant has two (FastABIFuncs counts those
	// variants), and the counts below include both.
	Funcs int
	// FastABIFuncs counts the fast-ABI bodies among Funcs.
	FastABIFuncs int
	// DispatcherFuncs counts the bodies with irreducible control flow
	// (dispatcher mode) among Funcs.
	DispatcherFuncs int
	// Boundaries counts the instruction boundaries (instructions) of the
	// reachable blocks of those functions, gosub clones included.
	Boundaries int
	// Sites counts the boundaries that got a stress site.
	Sites int
	// Excluded counts the boundaries without one, by reason
	// (DeoptStressExcl*).
	Excluded map[string]int
	// States counts the distinct resume states of each body, summed:
	// (pc, finally return stack) pairs. Sites at gosub clones of one
	// instruction with different return stacks are distinct states.
	States int
	// LiveSlots[i] and LiveSlotsLiveness[i] are the values site i spills:
	// arguments, non-captured variables and operand stack slots, before and
	// after removing the arguments and variables dead at the boundary
	// (bytecode liveness).
	LiveSlots         []int
	LiveSlotsLiveness []int
	// CapturedSlots[i] are the captured variables of site i's function,
	// whose values the helper moves from var_refs.
	CapturedSlots []int
	// CheckBytes, SpillBytes and ExitBytes are the code bytes of the
	// per-site checks (call and branch), of the per-site spill sequences,
	// and of the per-function shared exits.
	CheckBytes int
	SpillBytes int
	ExitBytes  int
}

// snapshot returns a copy of r to restore if the function being compiled is
// dropped (nil if r is nil).
func (r *DeoptStressReport) snapshot() *DeoptStressReport {
	if r == nil {
		return nil
	}

	s := *r
	s.Excluded = make(map[string]int, len(r.Excluded))

	maps.Copy(s.Excluded, r.Excluded)

	return &s
}

// restore resets r to snapshot s, dropping what was recorded since.
func (r *DeoptStressReport) restore(s *DeoptStressReport) {
	if r == nil || s == nil {
		return
	}

	*r = *s
	r.LiveSlots = r.LiveSlots[:len(s.LiveSlots):len(s.LiveSlots)]
	r.LiveSlotsLiveness = r.LiveSlotsLiveness[:len(s.LiveSlotsLiveness):len(s.LiveSlotsLiveness)]
	r.CapturedSlots = r.CapturedSlots[:len(s.CapturedSlots):len(s.CapturedSlots)]
}

func (r *DeoptStressReport) exclude(reason string) {
	if r.Excluded == nil {
		r.Excluded = make(map[string]int)
	}

	r.Excluded[reason]++
}

// DeoptStressManifestHash covers the names and signatures of the imports
// only the deopt stress mode uses, for cache keys of code compiled with it.
func DeoptStressManifestHash() [sha256.Size]byte {
	h := sha256.New()

	for _, spec := range rtSpecs[rtFirstStressImport:] {
		var n [8]byte

		binary.LittleEndian.PutUint64(n[:], uint64(len(spec.name)))
		h.Write(n[:])
		h.Write([]byte(spec.name))

		for _, p := range spec.sig.Params {
			h.Write([]byte{byte(p)})
		}

		h.Write([]byte{0xff})

		for _, r := range spec.sig.Results {
			h.Write([]byte{byte(r)})
		}
	}

	var sum [sha256.Size]byte
	h.Sum(sum[:0])

	return sum
}

// deoptStressState is the per-function state of the stress mode.
type deoptStressState struct {
	report    *DeoptStressReport
	buf       uint32 // i32 local: spill buffer
	savedSP   uint32 // i32 local: __stack_pointer before the buffer
	pc        uint32 // i32 local: resume pc
	sp        uint32 // i32 local: operand stack depth
	flags     uint32 // i32 local: QJS_DEOPT_F_*
	bufBytes  int32
	fnFlags   int32
	inHandler []bool   // per block: dominated by a catch handler entry
	liveVars  [][]bool // per instruction: live args then vars before it (nil if unknown)
	states    map[string]bool
	usedExit  bool
}

func (fc *funcCompiler) deoptStressOn() bool {
	return fc.opt.DeoptStress
}

// deoptStressSupported reports whether the ABI has what the stress sites
// read: the runtime's current frame and new_target.
func (fc *funcCompiler) deoptStressSupported() bool {
	return fc.opt.DeoptStress && fc.abi.OffRTCurStackFrame != 0 && fc.abi.OffRTAOTNewTarget != 0 &&
		fc.abi.OffCtxRuntime != 0
}

// analyzeDeoptStressNeeds runs from analyzePrologueNeeds.
func (fc *funcCompiler) analyzeDeoptStressNeeds() {
	if !fc.deoptStressSupported() {
		return
	}

	fc.needRT = true
	fc.mod.needSP = true
	fc.mod.needMemory = true
}

// assignDeoptStressLocals runs from assignLocals.
func (fc *funcCompiler) assignDeoptStressLocals() {
	if !fc.deoptStressSupported() {
		return
	}

	ds := &fc.stress
	ds.report = fc.mod.stressReport

	if ds.report == nil {
		ds.report = &DeoptStressReport{}
	}

	ds.report.Funcs++
	ds.buf = fc.allocLocal(tI32)
	ds.savedSP = fc.allocLocal(tI32)
	ds.pc = fc.allocLocal(tI32)
	ds.sp = fc.allocLocal(tI32)
	ds.flags = fc.allocLocal(tI32)

	slots := fc.fn.ArgCount + fc.fn.VarCount + fc.cfg.maxStack
	ds.bufBytes = int32((max(slots, 1)*8 + 15) &^ 15)

	if fc.fastABI != nil {
		ds.fnFlags |= deoptFlagFastABI
	}

	if !fc.cfg.reducible {
		ds.fnFlags |= deoptFlagDispatcher
	}

	for i := range fc.cfg.insts {
		in := fc.cfg.insts[i].inst
		if in.Op == qjsbc.OpSpecialObject && in.A == SpecialObjectMappedArguments {
			ds.fnFlags |= deoptFlagMappedArgs
		}
	}

	ds.inHandler = deoptHandlerBlocks(fc.cfg)
	ds.liveVars = deoptLiveVars(fc.cfg)
	ds.states = make(map[string]bool)
}

// deoptHandlerBlocks reports, per block, whether a catch handler entry
// dominates it.
func deoptHandlerBlocks(cfg *funcCFG) []bool {
	in := make([]bool, len(cfg.blocks))

	for _, b := range cfg.blocks {
		for x := b.id; ; {
			if cfg.blocks[x].isCatchEntry {
				in[b.id] = true

				break
			}

			if x == 0 || cfg.blocks[x].idom == x || cfg.blocks[x].idom < 0 {
				break
			}

			x = cfg.blocks[x].idom
		}
	}

	return in
}

// excludeDeoptStress records n boundaries without a stress site.
func (fc *funcCompiler) excludeDeoptStress(n int, reason string) {
	if !fc.deoptStressSupported() {
		return
	}

	r := fc.stress.report
	r.Boundaries += n

	for range n {
		r.exclude(reason)
	}
}

// emitDeoptStressSite emits the stress check before instruction i of block b.
func (fc *funcCompiler) emitDeoptStressSite(b *cfgBlock, i int) {
	if !fc.deoptStressSupported() {
		return
	}

	ds := &fc.stress
	r := ds.report
	ci := &fc.cfg.insts[i]

	r.Boundaries++

	if !fc.cfg.reducible {
		r.exclude(DeoptStressExclDispatcher)

		return
	}

	if i > 0 && ci.inst.Op != qjsbc.OpGoto {
		prev := fc.cfg.insts[i-1].inst
		if prev.PC == ci.inst.PC && prev.Op == qjsbc.OpGetLoc && ci.inst.Op == qjsbc.OpGetLoc {
			r.exclude(DeoptStressExclSplitInst)

			return
		}
	}

	// A goto has no effect: resume at its target, whose state it is. This
	// also maps the gotos the gosub cloner adds after a pushed return
	// address or a popped one to the right pc.
	resumeIdx := i
	flags := ds.fnFlags

	if ci.inst.Op == qjsbc.OpGoto {
		resumeIdx = ci.inst.Target
		flags |= deoptFlagGoto
	}

	pc := fc.cfg.insts[resumeIdx].inst.PC
	depth := ci.depth
	types := fc.curTypes().instIn[i]

	var rets []gosubRet
	if fc.cfg.gosubRets != nil {
		rets = fc.cfg.gosubRets[resumeIdx]
	}

	for _, rt := range rets {
		if rt.slot < 0 || rt.slot >= depth {
			r.exclude(DeoptStressExclGosubMismatch)

			return
		}
	}

	if len(rets) > 0 {
		flags |= deoptFlagGosub
	}

	if ds.inHandler[b.id] {
		flags |= deoptFlagCatchHandler
	}

	fc.recordDeoptStressSite(i, pc, depth, rets)

	start := len(fc.c.b)

	fc.mod.useRT(rtDeoptStressCheck)
	fc.c.localGet(paramCtx)
	fc.c.i32Const(int32(ci.inst.PC))
	fc.c.callRT(rtDeoptStressCheck)
	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)

	checkEnd := len(fc.c.b)

	fc.emitDeoptSpill(ci, types, rets, int32(pc), flags)
	fc.c.br(fc.frameDepth(ctrlDeoptStress, -1))

	spillEnd := len(fc.c.b)

	fc.popFrame()
	fc.c.end()

	r.CheckBytes += checkEnd - start + len(fc.c.b) - spillEnd // the call, if and end
	r.SpillBytes += spillEnd - checkEnd
	ds.usedExit = true
}

// recordDeoptStressSite adds the site before instruction i to the report.
func (fc *funcCompiler) recordDeoptStressSite(i, pc, depth int, rets []gosubRet) {
	ds := &fc.stress
	r := ds.report
	r.Sites++

	key := make([]int, 0, 1+2*len(rets))
	key = append(key, pc)

	for _, rt := range rets {
		key = append(key, rt.slot, rt.retPC)
	}

	ds.states[string(binary.LittleEndian.AppendUint64(nil, uint64(len(key))))+intsKey(key)] = true

	captured := len(fc.argVarRef) + len(fc.locVarRef)
	live := fc.fn.ArgCount + fc.fn.VarCount - captured + depth
	liveL := live

	if lv := ds.liveVars; lv != nil && lv[i] != nil {
		liveL = depth

		for k, isLive := range lv[i] {
			if !isLive {
				continue
			}

			if k < fc.fn.ArgCount {
				if _, isCap := fc.argVarRef[k]; isCap {
					continue
				}
			} else if _, isCap := fc.locVarRef[k-fc.fn.ArgCount]; isCap {
				continue
			}

			liveL++
		}
	}

	r.LiveSlots = append(r.LiveSlots, live)
	r.LiveSlotsLiveness = append(r.LiveSlotsLiveness, liveL)
	r.CapturedSlots = append(r.CapturedSlots, captured)
}

func intsKey(v []int) string {
	b := make([]byte, 0, len(v)*8)
	for _, x := range v {
		b = binary.LittleEndian.AppendUint64(b, uint64(x))
	}

	return string(b)
}

// emitDeoptSpill moves the frame state before ci into a new spill buffer and
// sets the exit's locals.
func (fc *funcCompiler) emitDeoptSpill(ci *cfgInst, types []valType, rets []gosubRet, pc, flags int32) {
	ds := &fc.stress
	fn := fc.fn

	fc.c.globalGet(0)
	fc.c.localTee(ds.savedSP)
	fc.c.i32Const(ds.bufBytes)
	fc.c.op(opI32Sub)
	fc.c.localTee(ds.buf)
	fc.c.globalSet(0)

	store := func(slot int, push func()) {
		fc.c.localGet(ds.buf)
		push()
		fc.c.mem(opI64Store, 3, uint32(slot)*8)
	}

	for a := range fn.ArgCount {
		if _, isCap := fc.argVarRef[a]; isCap {
			store(a, func() { fc.c.u64Const(JSUndefined) })

			continue
		}

		if fc.argReadOnly[a] {
			// Borrowed from the caller's argv: the buffer takes its own reference.
			fc.emitDupIfRC(fc.argLocal[a])
		}

		store(a, func() { fc.c.localGet(fc.argLocal[a]) })
	}

	for v := range fn.VarCount {
		slot := fn.ArgCount + v

		if _, isCap := fc.locVarRef[v]; isCap {
			store(slot, func() { fc.c.u64Const(JSUndefined) })

			continue
		}

		switch fc.varRepOf(v) {
		case repI32:
			store(slot, func() {
				fc.c.localGet(fc.varI32[v])
				fc.c.op(opI64ExtendI32U)
			})
		case repF64:
			store(slot, func() { fc.emitBoxNumberF64(fc.varF64[v]) })
		default:
			store(slot, func() { fc.c.localGet(fc.varLocal[v]) })
		}
	}

	base := fn.ArgCount + fn.VarCount

	for k := range ci.depth {
		slot := base + k

		if cf, ok := catchFrameAt(ci.catches, k); ok && !cf.isIter {
			handlerPC := fc.cfg.insts[cf.targetInst].inst.PC

			store(slot, func() { fc.c.u64Const(uint64(uint32(TagCatchOffset))<<32 | uint64(uint32(handlerPC))) })

			continue
		}

		if idx := slices.IndexFunc(rets, func(r gosubRet) bool { return r.slot == k }); idx >= 0 {
			retPC := rets[idx].retPC

			store(slot, func() { fc.c.u64Const(BoxInt32(int32(retPC))) })

			continue
		}

		t := vtAny
		if k < len(types) {
			t = types[k]
		}

		store(slot, func() { fc.emitPushStackBoxed(k, t) })
	}

	fc.c.i32Const(pc)
	fc.c.localSet(ds.pc)
	fc.c.i32Const(int32(ci.depth))
	fc.c.localSet(ds.sp)
	fc.c.i32Const(flags)
	fc.c.localSet(ds.flags)
}

func catchFrameAt(catches []catchFrame, slot int) (catchFrame, bool) {
	for _, cf := range catches {
		if cf.slot == slot {
			return cf, true
		}
	}

	return catchFrame{}, false
}

// emitDeoptStressExit emits the shared exit the stress sites branch to: it
// resumes the call in the interpreter and returns its result. Every owned
// value of the frame has moved to the buffer, so the exit frees nothing.
func (fc *funcCompiler) emitDeoptStressExit() {
	ds := &fc.stress
	start := len(fc.c.b)

	fc.mod.useRT(rtDeoptResume)
	fc.c.localGet(paramCtx)
	fc.c.localGet(paramFuncObj)
	fc.c.localGet(paramThisVal)

	if fc.fastABI != nil {
		// Fast-ABI bodies are never constructors, and use neither argc nor
		// argv: hand the interpreter the spilled arguments.
		fc.c.u64Const(JSUndefined)
		fc.c.i32Const(int32(fc.fn.ArgCount))
		fc.c.localGet(ds.buf)
	} else {
		// The function's own new_target: callers keep it in the runtime for
		// the duration of the call (qjs_aot_dispatch, the direct call helpers).
		fc.c.localGet(fc.fnRT)
		fc.c.mem(opI64Load, 3, fc.abi.OffRTAOTNewTarget)
		fc.c.localGet(paramArgc)
		fc.c.localGet(paramArgv)
	}

	fc.c.localGet(ds.buf)
	fc.c.localGet(ds.pc)
	fc.c.localGet(ds.sp)

	switch {
	case fc.fastABI == nil:
		// The function's frame is the current one at every boundary.
		fc.c.localGet(fc.fnRT)
		fc.c.mem(opI32Load, 2, fc.abi.OffRTCurStackFrame)
	case fc.needStackFrame && (fc.lazyFrame || fc.eagerFastFrame):
		fc.c.localGet(fc.fnStackFrame) // 0 until a lazy frame is entered
	default:
		fc.c.i32Const(0)
	}

	fc.c.localGet(ds.flags)
	fc.c.callRT(rtDeoptResume)
	fc.c.localSet(fc.retVal)

	fc.c.localGet(ds.savedSP)
	fc.c.globalSet(0)

	if fc.fastABI != nil && (fc.lazyFrame || fc.eagerFastFrame || fc.lazyReserveSP) {
		fc.c.localGet(fc.retVal)
		fc.c.u64Const(JSException)
		fc.c.op(opI64Eq)
		fc.c.ifOpen(tVoid)
		fc.emitLazyFrameEpilogue(true)
		fc.c.elseOp()
		fc.emitLazyFrameEpilogue(false)
		fc.c.end()
	}

	fc.emitReleaseVarRefSpill()
	fc.c.localGet(fc.retVal)
	fc.c.op(opReturn)

	ds.report.ExitBytes += len(fc.c.b) - start
	ds.report.States += len(ds.states)

	if fc.fastABI != nil {
		ds.report.FastABIFuncs++
	}

	if !fc.cfg.reducible {
		ds.report.DispatcherFuncs++
	}
}

// deoptLiveVars computes, per instruction, which arguments and variables
// (indexed args first) the rest of the function may read before writing
// them, for DeoptStressReport.LiveSlotsLiveness. It returns nil when it does
// not model the function (a direct `arguments` object or rest parameter
// reads the arguments implicitly; those functions count every slot).
func deoptLiveVars(cfg *funcCFG) [][]bool {
	for i := range cfg.insts {
		if cfg.insts[i].depth < 0 {
			continue
		}

		switch cfg.insts[i].inst.Op {
		case qjsbc.OpSpecialObject, qjsbc.OpRest:
			return nil
		}
	}

	lv := &liveVars{cfg: cfg, n: cfg.fn.ArgCount + cfg.fn.VarCount}
	lv.solve()

	res := make([][]bool, len(cfg.insts))

	for _, b := range cfg.blocks {
		catchLive := lv.catchLive(b)

		lv.transfer(b, lv.out(b), func(i int, live []bool) {
			v := slices.Clone(live)
			orInto(v, catchLive)
			res[i] = v
		})
	}

	return res
}

// liveVars is the backward dataflow of deoptLiveVars.
type liveVars struct {
	cfg *funcCFG
	n   int
	in  [][]bool // per block
}

func orInto(dst, src []bool) {
	for k, l := range src {
		dst[k] = dst[k] || l
	}
}

// useDef returns the argument or variable in reads (use) and the one it
// overwrites (def), -1 if none.
func (lv *liveVars) useDef(in qjsbc.Inst) (use, def int) {
	nargs := lv.cfg.fn.ArgCount
	use, def = -1, -1

	switch in.Op {
	case qjsbc.OpGetArg:
		use = int(in.A)
	case qjsbc.OpPutArg, qjsbc.OpSetArg:
		def = int(in.A)
	case qjsbc.OpMakeArgRef:
		use = int(in.B)
	case qjsbc.OpGetLoc, qjsbc.OpGetLocCheck, qjsbc.OpIncLoc, qjsbc.OpDecLoc, qjsbc.OpAddLoc,
		qjsbc.OpPutLocCheck, qjsbc.OpPutLocCheckInit, qjsbc.OpCloseLoc:
		use = nargs + int(in.A)
	case qjsbc.OpMakeLocRef:
		use = nargs + int(in.B)
	case qjsbc.OpPutLoc, qjsbc.OpSetLoc, qjsbc.OpSetLocUninitialized:
		def = nargs + int(in.A)
	}

	if use >= lv.n {
		use = -1
	}

	if def >= lv.n {
		def = -1
	}

	return use, def
}

// transfer runs b backwards from its live-out set, calling each (if non-nil)
// with the set live before each instruction, and returns the live-in set.
func (lv *liveVars) transfer(b *cfgBlock, out []bool, each func(i int, live []bool)) []bool {
	live := slices.Clone(out)

	for i := b.end - 1; i >= b.start; i-- {
		use, def := lv.useDef(lv.cfg.insts[i].inst)
		if def >= 0 {
			live[def] = false
		}

		if use >= 0 {
			live[use] = true
		}

		if each != nil {
			each(i, live)
		}
	}

	return live
}

// catchLive is what b's catch handlers read: an exception can leave b
// anywhere, so it is live throughout b.
func (lv *liveVars) catchLive(b *cfgBlock) []bool {
	live := make([]bool, lv.n)

	for _, s := range b.catchSuccs {
		orInto(live, lv.in[s.id])
	}

	return live
}

func (lv *liveVars) out(b *cfgBlock) []bool {
	out := lv.catchLive(b)

	for _, s := range b.allSuccs {
		orInto(out, lv.in[s.id])
	}

	return out
}

func (lv *liveVars) solve() {
	lv.in = make([][]bool, len(lv.cfg.blocks))
	for i := range lv.in {
		lv.in[i] = make([]bool, lv.n)
	}

	for changed := true; changed; {
		changed = false

		for bi := len(lv.cfg.blocks) - 1; bi >= 0; bi-- {
			b := lv.cfg.blocks[bi]
			in := lv.transfer(b, lv.out(b), nil)
			orInto(in, lv.catchLive(b))

			if !slices.Equal(in, lv.in[bi]) {
				lv.in[bi] = in
				changed = true
			}
		}
	}
}
