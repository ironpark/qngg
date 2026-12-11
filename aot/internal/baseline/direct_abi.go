package baseline

import (
	"fmt"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

const (
	// maxFastABIArgs is the maximum formal parameter count eligible for the
	// lightweight direct Wasm call ABI (arguments passed directly as Wasm i64
	// parameters instead of spilling through linear-memory arg_buf).
	maxFastABIArgs = 8

	// fastABIStackStep is the minimum __stack_pointer reservation (bytes,
	// 16-byte aligned) held by a non-leaf fast-ABI function. It enforces
	// QuickJS's rt->stack_limit recursion guard while pre-reserving space for
	// lazy JSStackFrame materialization without a second SP adjustment.
	fastABIStackStep uint32 = 96

	// fastABILeafFrameBytes is the minimum 16-byte aligned __stack_pointer
	// allocation used when a leaf fast-ABI function lazily materializes a
	// JSStackFrame on a cold throwing/slow path.
	fastABILeafFrameBytes uint32 = 64
)

// fastABISpec describes the lightweight direct-ABI Wasm entrypoint metadata
// for one eligible function inside a compiled module.
type fastABISpec struct {
	eligible    bool
	argCount    int
	usesIC      bool                   // cfg.icCount > 0 (body references paramICData = local 5)
	isLeaf      bool                   // contains no JS call / ctor / apply / iterator-call ops
	canThrow    bool                   // body may throw, call JS, poll interrupts, or box sloppy `this`
	strict      bool                   // fn.Strict
	extraIdx    uint32                 // index in wasmModule.extraHelpers for fn_fast
	bcPtr       uint32                 // live JSFunctionBytecode* (non-zero in Tier 1.5 batch, 0 in Tier 1)
	paramCount  uint32                 // total Wasm parameter count of fn_fast
	argParamIdx [maxFastABIArgs]uint32 // Wasm local index of formal parameter i
	icInParam5  bool                   // true iff param 5 is icData (argCount >= 3 && usesIC)
}

// lazyFrameHelperCache tracks the single shared $lazy_frame_enter extra helper
// emitted per wasmModule on demand.
type lazyFrameHelperCache struct {
	created  bool
	extraIdx uint32
}

// analyzeFastABI checks whether cfg can be compiled with a lightweight direct
// Wasm call ABI entrypoint alongside its standard JSAOTFunc export.
func analyzeFastABI(cfg *funcCFG, abi *ABI, bcPtr uint32) fastABISpec {
	if cfg == nil || cfg.fn == nil || abi == nil || !abi.hasDirectCall() {
		return fastABISpec{}
	}

	fn := cfg.fn
	if fn.Kind != qjsbc.FuncNormal || fn.VarRefCount != 0 {
		return fastABISpec{}
	}

	if fn.ArgCount < 0 || fn.ArgCount > maxFastABIArgs {
		return fastABISpec{}
	}

	isLeaf := true
	canThrow := false

	for i := range cfg.insts {
		ci := &cfg.insts[i]
		if ci.depth < 0 {
			continue
		}

		op := ci.inst.Op
		if isFastABIDisallowedOp(op, ci.inst.A) {
			return fastABISpec{}
		}

		if isFastABICallOp(op) {
			isLeaf = false
			canThrow = true
		}

		if opRCContract(ci).canThrow {
			canThrow = true
		}

		if !fn.Strict && op == qjsbc.OpPushThis {
			canThrow = true
		}
	}

	// Any loop backedge may poll ctx->interrupt_counter and throw ErrInterrupted.
	if !canThrow && cfgHasBackedge(cfg) {
		canThrow = true
	}

	spec := fastABISpec{
		eligible: true,
		argCount: fn.ArgCount,
		usesIC:   cfg.icCount > 0,
		isLeaf:   isLeaf,
		canThrow: canThrow,
		strict:   fn.Strict,
		bcPtr:    bcPtr,
	}

	spec.initParamLayout()

	return spec
}

func isFastABIDisallowedOp(op qjsbc.Op, argA int32) bool {
	switch op {
	case qjsbc.OpRest,
		qjsbc.OpInitCtor,
		qjsbc.OpCheckCtor,
		qjsbc.OpMakeArgRef,
		qjsbc.OpMakeLocRef,
		qjsbc.OpMakeVarRef,
		qjsbc.OpFclosure,
		qjsbc.OpDefineClass,
		qjsbc.OpDefineClassComputed:
		return true
	case qjsbc.OpSpecialObject:
		// SpecialObjectThisFunc reads paramFuncObj directly; all other kinds
		// (arguments, new.target, home_object, etc.) inspect argc/argv or sf.
		return argA != SpecialObjectThisFunc
	default:
		return false
	}
}

func isFastABICallOp(op qjsbc.Op) bool {
	switch op {
	case qjsbc.OpCall, qjsbc.OpTailCall,
		qjsbc.OpCallMethod, qjsbc.OpTailCallMethod,
		qjsbc.OpCallConstructor, qjsbc.OpApply, qjsbc.OpIteratorCall:
		return true
	default:
		return false
	}
}

func cfgHasBackedge(cfg *funcCFG) bool {
	for _, b := range cfg.blocks {
		for _, succ := range b.succs {
			if succ.id <= b.id {
				return true
			}
		}
	}

	return false
}

// initParamLayout computes the exact Wasm parameter indices for fn_fast while
// preserving the compiler-wide local invariants:
//
//   - local 0 = paramCtx (i32)
//   - local 1 = paramFuncObj (i64)
//   - local 2 = paramThisVal (i64)
//   - local 5 = paramICData (i32) whenever usesIC is true
//
// For argCount <= 2, params are (ctx, funcObj, thisVal, arg0..arg{K-1}) (3..5
// params total, fitting entirely in hardware argument registers) and local 5 is
// declared as a regular local initialized in the prologue when usesIC is true.
// For argCount >= 3 with usesIC, icData occupies parameter 5 so arg2+ sit at 6+.
func (s *fastABISpec) initParamLayout() {
	if s.argCount >= 3 && s.usesIC {
		s.icInParam5 = true
		s.argParamIdx[0] = 3
		s.argParamIdx[1] = 4

		for i := 2; i < s.argCount; i++ {
			s.argParamIdx[i] = uint32(4 + i) // arg2 -> 6, arg3 -> 7, ...
		}

		s.paramCount = uint32(4 + s.argCount) // 3 fixed + 1 icData + argCount

		return
	}

	for i := range s.argCount {
		s.argParamIdx[i] = uint32(3 + i)
	}

	s.paramCount = uint32(3 + s.argCount)
}

func (s *fastABISpec) wasmSig() FuncSig {
	params := make([]ValType, 0, s.paramCount)
	params = append(params, I32, I64, I64) // ctx, funcObj, thisVal

	if s.icInParam5 {
		params = append(params, I64, I64, I32) // arg0, arg1, icData
		for i := 2; i < s.argCount; i++ {
			params = append(params, I64)
		}
	} else {
		for range s.argCount {
			params = append(params, I64)
		}
	}

	return FuncSig{Params: params, Results: []ValType{I64}}
}

func fastABIStackStepSize(abi *ABI) uint32 {
	return max((abi.SizeofStackFrame+15)&^15, fastABIStackStep)
}

func fastABILeafFrameSize(abi *ABI) uint32 {
	return max((abi.SizeofStackFrame+15)&^15, fastABILeafFrameBytes)
}

func (fc *funcCompiler) getOrCreateLazyFrameHelper() uint32 {
	helper := func() wasmFunc {
		wf := buildLazyFrameEnterHelper(fc.mod, fc.abi)
		wf.debug = "$lazy_frame_enter"

		return wf
	}

	cache := fc.lazyFrameHelper
	if cache == nil {
		// Defensive fallback if no shared cache was attached.
		return fc.mod.addExtraHelper(helper())
	}

	if !cache.created {
		cache.extraIdx = fc.mod.addExtraHelper(helper())
		cache.created = true
	}

	return cache.extraIdx
}

// hasPackedStackFrameLayout reports whether abi's JSStackFrame fields sit at
// standard aligned non-overlapping positions within 8-byte words so we can
// initialize the entire struct with one i64.store per 8-byte word (zero
// overlapping partial writes and zero branches).
func (a *ABI) hasPackedStackFrameLayout() bool {
	if a.SizeofStackFrame == 0 || a.SizeofStackFrame%8 != 0 {
		return false
	}

	inRange := func(off, size uint32) bool {
		return off+size <= a.SizeofStackFrame && (off/8) == ((off+size-1)/8)
	}

	if !inRange(a.OffStackFramePrevFrame, 4) ||
		!inRange(a.OffStackFrameCurFunc, 8) ||
		a.OffStackFrameCurFunc%8 != 0 ||
		!inRange(a.OffStackFrameArgBuf, 4) ||
		!inRange(a.OffStackFrameCurPC, 4) ||
		!inRange(a.OffStackFrameArgCount, 2) ||
		!inRange(a.OffStackFrameIsStrictByte, 1) {
		return false
	}

	// Verify none of the fields overlap each other.
	type span struct{ off, size uint32 }

	spans := []span{
		{a.OffStackFramePrevFrame, 4},
		{a.OffStackFrameCurFunc, 8},
		{a.OffStackFrameArgBuf, 4},
		{a.OffStackFrameCurPC, 4},
		{a.OffStackFrameArgCount, 2},
		{a.OffStackFrameIsStrictByte, 1},
	}

	for i := range spans {
		for j := i + 1; j < len(spans); j++ {
			a0, a1 := spans[i].off, spans[i].off+spans[i].size
			b0, b1 := spans[j].off, spans[j].off+spans[j].size

			if a0 < b1 && b0 < a1 {
				return false
			}
		}
	}

	return true
}

// packedSFSource supplies the field emitters for emitPackedStackFrame.
// Each non-nil push* callback pushes an i64 (already zero-extended / masked to
// its field width) onto the Wasm stack.
type packedSFSource struct {
	pushPrevFrame func() // u32 zero-extended to i64
	pushCurFunc   func() // u64 JSValue
	pushArgBuf    func() // u32 zero-extended to i64 (nil -> 0)
	pushCurPC     func() // u32 zero-extended to i64 (nil -> 0)
	pushArgCount  func() // u16 zero-extended to i64 (nil -> 0)
	pushStrict    func() // u8 (0 or MaskStackFrameIsStrict) zero-extended to i64 (nil -> 0)
}

// blockHasNonInlinedCall reports whether b executes a JS call that is neither
// inlined nor lowered to a non-call intrinsic. A block only branches at its
// end, so such a call runs whenever b is entered (or b throws before it).
func (fc *funcCompiler) blockHasNonInlinedCall(b *cfgBlock) bool {
	for i := b.start; i < b.end; i++ {
		if !isFastABICallOp(fc.cfg.insts[i].inst.Op) {
			continue
		}

		if _, inlined := fc.specInlines[i]; inlined {
			continue
		}

		if intr, ok := fc.specIntrinsics[i]; ok && intr.target.Kind != IntrinsicFuncCall {
			continue
		}

		return true
	}

	return false
}

// nonInlinedCallPostDominatesEntry reports whether every path from the entry
// to a return (throws are cold and do not count) passes through a block that makes a non-inlined JS call, so the
// JSStackFrame is materialized on every normally completing call and eager
// packed initialization in the prologue is strictly cheaper than lazy
// materialization through $lazy_frame_enter at the first call site.
func (fc *funcCompiler) nonInlinedCallPostDominatesEntry() bool {
	blocks := fc.cfg.blocks
	if len(blocks) == 0 {
		return false
	}

	seen := make([]bool, len(blocks))
	work := []*cfgBlock{blocks[0]}
	seen[0] = true

	for len(work) > 0 {
		b := work[len(work)-1]
		work = work[:len(work)-1]

		if fc.blockHasNonInlinedCall(b) {
			continue
		}

		if len(b.allSuccs) == 0 {
			if b.end > b.start {
				switch fc.cfg.insts[b.end-1].inst.Op {
				case qjsbc.OpThrow, qjsbc.OpThrowError:
					// Cold exit: lazy materialization would happen there anyway.
					continue
				}
			}

			// Reached a return without a call on the way.
			return false
		}

		for _, succ := range b.allSuccs {
			if !seen[succ.id] {
				seen[succ.id] = true
				work = append(work, succ)
			}
		}
	}

	return true
}

// emitPackedStackFrame writes every 8-byte word of JSStackFrame at baseLocal
// exactly once with zero overlapping stores and zero branches.
func emitPackedStackFrame(c *wasmCode, abi *ABI, baseLocal uint32, src packedSFSource) {
	type fieldSpec struct {
		off  uint32
		push func()
	}

	fields := []fieldSpec{
		{abi.OffStackFramePrevFrame, src.pushPrevFrame},
		{abi.OffStackFrameArgBuf, src.pushArgBuf},
		{abi.OffStackFrameCurPC, src.pushCurPC},
		{abi.OffStackFrameArgCount, src.pushArgCount},
		{abi.OffStackFrameIsStrictByte, src.pushStrict},
	}

	for off := uint32(0); off < abi.SizeofStackFrame; off += 8 {
		c.localGet(baseLocal)

		if off == abi.OffStackFrameCurFunc && src.pushCurFunc != nil {
			src.pushCurFunc()
			c.mem(opI64Store, 3, off)

			continue
		}

		pushed := false

		for _, f := range fields {
			if f.push == nil || f.off < off || f.off >= off+8 {
				continue
			}

			f.push()

			if shift := (f.off - off) * 8; shift != 0 {
				c.i64Const(int64(shift))
				c.op(opI64Shl)
			}

			if pushed {
				c.op(opI64Or)
			}

			pushed = true
		}

		if !pushed {
			c.i64Const(0)
		}

		c.mem(opI64Store, 3, off)
	}
}

// buildLazyFrameEnterHelper emits the shared per-module helper invoked once on
// the first slow path or JS call inside a fast-ABI function to lazily allocate
// (for leaf functions) and link a JSStackFrame into rt->current_stack_frame:
//
//	(rt i32, funcObj i64, bcBuf i32, pcOff i32, strict i32, preallocSF i32) -> (sf i32)
func buildLazyFrameEnterHelper(mod *wasmModule, abi *ABI) wasmFunc {
	mod.needMemory = true
	mod.needSP = true

	const (
		pRT         uint32 = 0
		pFuncObj    uint32 = 1
		pBCBuf      uint32 = 2
		pPCOff      uint32 = 3
		pStrict     uint32 = 4
		pPreallocSF uint32 = 5

		lSF uint32 = 6
	)

	c := &wasmCode{}
	leafBytes := fastABILeafFrameSize(abi)

	// If preallocSF == 0 (leaf fast-ABI), reserve leafBytes on __stack_pointer;
	// otherwise use the stack slot already reserved by the non-leaf prologue.
	c.localGet(pPreallocSF)
	c.ifOpen(tI32)
	c.localGet(pPreallocSF)
	c.elseOp()
	c.globalGet(0)
	c.i32Const(int32(leafBytes))
	c.op(opI32Sub)
	c.localTee(lSF)
	c.globalSet(0)
	c.localGet(lSF)
	c.end()
	c.localSet(lSF)

	if abi.hasPackedStackFrameLayout() {
		emitPackedStackFrame(c, abi, lSF, packedSFSource{
			pushPrevFrame: func() {
				c.localGet(pRT)
				c.mem(opI32Load, 2, abi.OffRTCurStackFrame)
				c.op(opI64ExtendI32U)
			},
			pushCurFunc: func() {
				c.localGet(pFuncObj)
			},
			pushCurPC: func() {
				// select(bcBuf + pcOff, 0, bcBuf)
				c.localGet(pBCBuf)
				c.localGet(pPCOff)
				c.op(opI32Add)
				c.i32Const(0)
				c.localGet(pBCBuf)
				c.op(opSelect)
				c.op(opI64ExtendI32U)
			},
			pushStrict: func() {
				// select(MaskStackFrameIsStrict, 0, strict)
				c.i64Const(int64(abi.MaskStackFrameIsStrict))
				c.i64Const(0)
				c.localGet(pStrict)
				c.op(opSelect)
			},
		})
	} else {
		var off uint32
		for ; off+8 <= abi.SizeofStackFrame; off += 8 {
			if off == abi.OffStackFrameCurFunc {
				continue
			}

			c.localGet(lSF)
			c.i64Const(0)
			c.mem(opI64Store, 3, off)
		}

		if off+4 <= abi.SizeofStackFrame {
			c.localGet(lSF)
			c.i32Const(0)
			c.mem(opI32Store, 2, off)
		}

		c.localGet(lSF)
		c.localGet(pRT)
		c.mem(opI32Load, 2, abi.OffRTCurStackFrame)
		c.mem(opI32Store, 2, abi.OffStackFramePrevFrame)

		c.localGet(lSF)
		c.localGet(pFuncObj)
		c.mem(opI64Store, 3, abi.OffStackFrameCurFunc)

		c.localGet(pBCBuf)
		c.ifOpen(tVoid)
		c.localGet(lSF)
		c.localGet(pBCBuf)
		c.localGet(pPCOff)
		c.op(opI32Add)
		c.mem(opI32Store, 2, abi.OffStackFrameCurPC)
		c.end()

		c.localGet(pStrict)
		c.ifOpen(tVoid)
		c.localGet(lSF)
		c.i32Const(int32(abi.MaskStackFrameIsStrict))
		c.mem(opI32Store8, 0, abi.OffStackFrameIsStrictByte)
		c.end()
	}

	// Link rt->current_stack_frame = sf
	c.localGet(pRT)
	c.localGet(lSF)
	c.mem(opI32Store, 2, abi.OffRTCurStackFrame)

	c.localGet(lSF)

	return wasmFunc{
		sig: FuncSig{
			Params:  []ValType{I32, I64, I32, I32, I32, I32},
			Results: []ValType{I32},
		},
		locals: []byte{tI32},
		body:   c,
	}
}

func (fc *funcCompiler) emitEagerFastFrameInit() {
	fc.mod.needMemory = true
	fc.c.localGet(fc.lazyBaseSP)
	fc.c.localSet(fc.fnStackFrame)

	if fc.abi.hasPackedStackFrameLayout() {
		emitPackedStackFrame(fc.c, fc.abi, fc.fnStackFrame, packedSFSource{
			pushPrevFrame: func() {
				fc.c.localGet(fc.fnRT)
				fc.c.mem(opI32Load, 2, fc.abi.OffRTCurStackFrame)
				fc.c.op(opI64ExtendI32U)
			},
			pushCurFunc: func() {
				fc.c.localGet(paramFuncObj)
			},
			pushCurPC: func() {
				fc.c.localGet(fc.fnBCBuf)
				fc.c.i32Const(1)
				fc.c.op(opI32Add)
				fc.c.i32Const(0)
				fc.c.localGet(fc.fnBCBuf)
				fc.c.op(opSelect)
				fc.c.op(opI64ExtendI32U)
			},
			pushStrict: func() {
				if fc.fn.Strict {
					fc.c.i64Const(int64(fc.abi.MaskStackFrameIsStrict))
				} else {
					fc.c.i64Const(0)
				}
			},
		})
	} else {
		var off uint32
		for ; off+8 <= fc.abi.SizeofStackFrame; off += 8 {
			if off == fc.abi.OffStackFrameCurFunc {
				continue
			}

			fc.c.localGet(fc.fnStackFrame)
			fc.c.i64Const(0)
			fc.c.mem(opI64Store, 3, off)
		}

		if off+4 <= fc.abi.SizeofStackFrame {
			fc.c.localGet(fc.fnStackFrame)
			fc.c.i32Const(0)
			fc.c.mem(opI32Store, 2, off)
		}

		fc.c.localGet(fc.fnStackFrame)
		fc.c.localGet(fc.fnRT)
		fc.c.mem(opI32Load, 2, fc.abi.OffRTCurStackFrame)
		fc.c.mem(opI32Store, 2, fc.abi.OffStackFramePrevFrame)

		fc.c.localGet(fc.fnStackFrame)
		fc.c.localGet(paramFuncObj)
		fc.c.mem(opI64Store, 3, fc.abi.OffStackFrameCurFunc)

		fc.c.localGet(fc.fnBCBuf)
		fc.c.ifOpen(tVoid)
		fc.c.localGet(fc.fnStackFrame)
		fc.c.localGet(fc.fnBCBuf)
		fc.c.i32Const(1)
		fc.c.op(opI32Add)
		fc.c.mem(opI32Store, 2, fc.abi.OffStackFrameCurPC)
		fc.c.end()

		if fc.fn.Strict {
			fc.c.localGet(fc.fnStackFrame)
			fc.c.i32Const(int32(fc.abi.MaskStackFrameIsStrict))
			fc.c.mem(opI32Store8, 0, fc.abi.OffStackFrameIsStrictByte)
		}
	}

	// Link rt->current_stack_frame = sf.
	fc.c.localGet(fc.fnRT)
	fc.c.localGet(fc.fnStackFrame)
	fc.c.mem(opI32Store, 2, fc.abi.OffRTCurStackFrame)
}

// emitFastABIPrologue emits the lightweight prologue for a fast-ABI internal
// entrypoint: no arg_buf memory loads, no eager JSStackFrame setup, constant
// CalleeBC propagation, and single-check recursion stack reservation only for
// non-leaf functions.
func (fc *funcCompiler) emitFastABIPrologue() {
	spec := fc.fastABI

	if fc.needRT {
		fc.mod.needMemory = true
		fc.c.localGet(paramCtx)
		fc.c.mem(opI32Load, 2, fc.abi.OffCtxRuntime)
		fc.c.localSet(fc.fnRT)
	}

	if !spec.isLeaf && !fc.opt.DisableInterrupts {
		fc.emitFastABINonLeafInterruptCheck()
	}

	if !fc.opt.DisableStackCheck && !spec.isLeaf {
		fc.emitFastABINonLeafStackGuard()
	}

	fc.emitFastABIProloguePtrs()

	if fc.needIntCountdown {
		fc.c.i32Const(interruptCoarsenStride)
		fc.c.localSet(fc.intCountdown)
	}

	if fc.eagerFastFrame {
		fc.emitEagerFastFrameInit()
	}

	// Non-captured locals of boxed representation start as JS_UNDEFINED.
	for i := range fc.fn.VarCount {
		if _, isCap := fc.locVarRef[i]; !isCap {
			if rep := fc.varRepOf(i); rep == repAny || rep == repNonRC {
				fc.c.u64Const(JSUndefined)
				fc.c.localSet(fc.varLocal[i])
			}
		}
	}

	// Read-only formal args borrow the Wasm parameter directly (zero dup, zero
	// free). Mutable formal args dup RC values in place on their Wasm parameter.
	for i := range fc.fn.ArgCount {
		if !fc.argReadOnly[i] {
			fc.emitDupIfRC(fc.argLocal[i])
		}
	}
}

func (fc *funcCompiler) emitFastABIProloguePtrs() {
	spec := fc.fastABI
	loadBCBuf := fc.needBCBuf && (!fc.lazyFrame || fc.needBCBufForAtoms)
	loadIC := spec.usesIC && !spec.icInParam5

	if spec.bcPtr != 0 {
		fc.emitFastABIPrologueConstBC(spec.bcPtr, loadBCBuf, loadIC)
	} else {
		fc.emitFastABIPrologueDynamicBC(loadBCBuf, loadIC)
	}

	if fc.needOuterVRs {
		fc.mod.needMemory = true
		fc.c.localGet(paramFuncObj)
		fc.c.op(opI32WrapI64)
		fc.c.mem(opI32Load, 2, fc.abi.OffObjFuncVarRefs)
		fc.c.localSet(fc.outerVarRefs)
	}
}

func (fc *funcCompiler) emitFastABIPrologueConstBC(bcPtr uint32, loadBCBuf, loadIC bool) {
	if fc.needBytecode {
		fc.c.i32Const(int32(bcPtr))
		fc.c.localSet(fc.fnBytecode)
	}

	if fc.needCPool {
		fc.mod.needMemory = true
		fc.c.i32Const(int32(bcPtr))
		fc.c.mem(opI32Load, 2, fc.abi.OffFuncBCCPool)
		fc.c.localSet(fc.fnCPool)
	}

	if loadBCBuf {
		fc.mod.needMemory = true
		fc.c.i32Const(int32(bcPtr))
		fc.c.mem(opI32Load, 2, fc.abi.OffFuncBCByteCodeBuf)
		fc.c.localSet(fc.fnBCBuf)
	}

	if loadIC {
		fc.mod.needMemory = true
		fc.c.i32Const(int32(bcPtr))
		fc.c.mem(opI32Load, 2, fc.abi.OffFuncBCAOTIC)
		fc.c.localSet(paramICData)
	}
}

func (fc *funcCompiler) emitFastABIPrologueDynamicBC(loadBCBuf, loadIC bool) {
	if fc.needBytecode || loadIC {
		fc.mod.needMemory = true
		fc.c.localGet(paramFuncObj)
		fc.c.op(opI32WrapI64)
		fc.c.mem(opI32Load, 2, fc.abi.OffObjFuncBytecode)
		fc.c.localSet(fc.fnBytecode)
	}

	if fc.needCPool {
		fc.mod.needMemory = true
		fc.c.localGet(fc.fnBytecode)
		fc.c.mem(opI32Load, 2, fc.abi.OffFuncBCCPool)
		fc.c.localSet(fc.fnCPool)
	}

	if loadBCBuf {
		fc.mod.needMemory = true
		fc.c.localGet(fc.fnBytecode)
		fc.c.mem(opI32Load, 2, fc.abi.OffFuncBCByteCodeBuf)
		fc.c.localSet(fc.fnBCBuf)
	}

	if loadIC {
		fc.mod.needMemory = true
		fc.c.localGet(fc.fnBytecode)
		fc.c.mem(opI32Load, 2, fc.abi.OffFuncBCAOTIC)
		fc.c.localSet(paramICData)
	}
}

func (fc *funcCompiler) emitFastABINonLeafInterruptCheck() {
	fc.mod.needMemory = true
	fc.mod.useRT(rtPollInterrupt)

	fc.c.localGet(paramCtx)
	fc.c.localGet(paramCtx)
	fc.c.mem(opI32Load, 2, fc.abi.OffCtxInterruptCounter)
	fc.c.i32Const(1)
	fc.c.op(opI32Sub)
	fc.c.localTee(fc.tmpI0)
	fc.c.mem(opI32Store, 2, fc.abi.OffCtxInterruptCounter)

	fc.c.localGet(fc.tmpI0)
	fc.c.i32Const(0)
	fc.c.op(opI32LeS)
	fc.c.ifOpen(tVoid)
	fc.c.localGet(paramCtx)
	fc.c.callRT(rtPollInterrupt)
	fc.c.ifOpen(tVoid)
	fc.c.u64Const(JSException)
	fc.c.op(opReturn)
	fc.c.end()
	fc.c.end()
}

func (fc *funcCompiler) emitFastABINonLeafStackGuard() {
	fc.mod.useRT(rtCheckStack)

	if !fc.lazyReserveSP {
		fc.c.localGet(paramCtx)
		fc.c.callRT(rtCheckStack)
		fc.c.ifOpen(tVoid)
		fc.c.u64Const(JSException)
		fc.c.op(opReturn)
		fc.c.end()

		return
	}

	fc.mod.needSP = true
	fc.mod.needMemory = true

	step := fastABIStackStepSize(fc.abi)

	// savedSP = global 0; newSP = savedSP - step.
	fc.c.globalGet(0)
	fc.c.localTee(fc.lazyBaseSP) // temporarily holds savedSP
	fc.c.i32Const(int32(step))
	fc.c.op(opI32Sub)
	fc.c.localTee(fc.tmpI0) // newSP
	fc.c.localGet(fc.fnRT)
	fc.c.mem(opI32Load, 2, fc.abi.OffRTStackLimit)
	fc.c.op(opI32LtU)
	fc.c.localGet(fc.tmpI0)
	fc.c.localGet(fc.lazyBaseSP)
	fc.c.op(opI32GeU)
	fc.c.op(opI32Or)
	fc.c.ifOpen(tVoid)

	// Cold overflow path: lower SP to newSP (if no unsigned underflow) so
	// qjs_rt_check_stack observes the limit breach and throws RangeError.
	fc.c.localGet(fc.tmpI0)
	fc.c.localGet(fc.lazyBaseSP)
	fc.c.op(opI32LtU)
	fc.c.ifOpen(tVoid)
	fc.c.localGet(fc.tmpI0)
	fc.c.globalSet(0)
	fc.c.end()

	fc.c.localGet(paramCtx)
	fc.c.callRT(rtCheckStack)
	fc.c.ifOpen(tVoid)
	fc.c.localGet(fc.lazyBaseSP)
	fc.c.globalSet(0)
	fc.c.u64Const(JSException)
	fc.c.op(opReturn)
	fc.c.end()
	fc.c.end()

	// Commit newSP to __stack_pointer and store newSP in lazyBaseSP.
	fc.c.localGet(fc.tmpI0)
	fc.c.localTee(fc.lazyBaseSP)
	fc.c.globalSet(0)
}

// emitLazyUpdateCurPC lazily materializes the JSStackFrame on the first slow
// path or call inside a fast-ABI function, and updates sf->cur_pc on subsequent
// slow paths. Clobbers zero scratch locals (fc.tmp*).
func (fc *funcCompiler) emitLazyUpdateCurPC() {
	helperIdx := fc.getOrCreateLazyFrameHelper()
	fc.mod.needMemory = true

	fc.c.localGet(fc.fnStackFrame)
	fc.c.op(opI32Eqz)
	fc.c.ifOpen(tVoid)

	// Load fnBCBuf lazily on the cold first-materialization path if it was not
	// already loaded in the prologue for file-local atoms.
	if !fc.needBCBufForAtoms {
		if fc.fastABI.bcPtr != 0 {
			fc.c.i32Const(int32(fc.fastABI.bcPtr))
			fc.c.mem(opI32Load, 2, fc.abi.OffFuncBCByteCodeBuf)
			fc.c.localSet(fc.fnBCBuf)
		} else {
			fc.c.localGet(paramFuncObj)
			fc.c.op(opI32WrapI64)
			fc.c.mem(opI32Load, 2, fc.abi.OffObjFuncBytecode)
			fc.c.mem(opI32Load, 2, fc.abi.OffFuncBCByteCodeBuf)
			fc.c.localSet(fc.fnBCBuf)
		}
	}

	fc.c.localGet(fc.fnRT)
	fc.c.localGet(paramFuncObj)
	fc.c.localGet(fc.fnBCBuf)
	fc.c.i32Const(int32(fc.curPC + 1))

	if fc.fn.Strict {
		fc.c.i32Const(1)
	} else {
		fc.c.i32Const(0)
	}

	if fc.lazyReserveSP {
		fc.c.localGet(fc.lazyBaseSP)
	} else {
		fc.c.i32Const(0)
	}

	fc.c.callExtraHelper(helperIdx)
	fc.c.localSet(fc.fnStackFrame)

	fc.c.elseOp()

	fc.c.localGet(fc.fnStackFrame)
	fc.c.localGet(fc.fnBCBuf)
	fc.c.i32Const(int32(fc.curPC + 1))
	fc.c.op(opI32Add)
	fc.c.mem(opI32Store, 2, fc.abi.OffStackFrameCurPC)

	fc.c.end()
}

// emitLazyFrameEpilogue unlinks any lazily materialized JSStackFrame and
// restores __stack_pointer before returning from a fast-ABI function.
func (fc *funcCompiler) emitLazyFrameEpilogue(isException bool) {
	if fc.fastABI == nil {
		return
	}

	if fc.eagerFastFrame {
		fc.mod.needMemory = true
		fc.mod.needSP = true

		if isException {
			fc.mod.useRT(rtOnCallException)
			fc.c.localGet(paramCtx)
			fc.c.callRT(rtOnCallException)
		}

		// rt->current_stack_frame = sf->prev_frame
		fc.c.localGet(fc.fnRT)
		fc.c.localGet(fc.fnStackFrame)
		fc.c.mem(opI32Load, 2, fc.abi.OffStackFramePrevFrame)
		fc.c.mem(opI32Store, 2, fc.abi.OffRTCurStackFrame)

		// Restore __stack_pointer = lazyBaseSP + stackStep.
		fc.c.localGet(fc.lazyBaseSP)
		fc.c.i32Const(int32(fastABIStackStepSize(fc.abi)))
		fc.c.op(opI32Add)
		fc.c.globalSet(0)

		return
	}

	if fc.lazyFrame {
		fc.mod.needMemory = true
		fc.c.localGet(fc.fnStackFrame)
		fc.c.ifOpen(tVoid)

		if isException {
			fc.mod.useRT(rtOnCallException)
			fc.c.localGet(paramCtx)
			fc.c.callRT(rtOnCallException)
		}

		// rt->current_stack_frame = sf->prev_frame
		fc.c.localGet(fc.fnRT)
		fc.c.localGet(fc.fnStackFrame)
		fc.c.mem(opI32Load, 2, fc.abi.OffStackFramePrevFrame)
		fc.c.mem(opI32Store, 2, fc.abi.OffRTCurStackFrame)

		if !fc.lazyReserveSP {
			fc.mod.needSP = true
			fc.c.localGet(fc.fnStackFrame)
			fc.c.i32Const(int32(fastABILeafFrameSize(fc.abi)))
			fc.c.op(opI32Add)
			fc.c.globalSet(0)
		}

		fc.c.end()
	}

	if fc.lazyReserveSP {
		fc.mod.needSP = true
		fc.c.localGet(fc.lazyBaseSP)
		fc.c.i32Const(int32(fastABIStackStepSize(fc.abi)))
		fc.c.op(opI32Add)
		fc.c.globalSet(0)
	}
}

type resolvedFastArm struct {
	spec   fastABISpec
	dc     resolvedBatchDirectCall
	isSelf bool
}

// fastDirectCallTargets resolves whether the current call site can bypass
// JSStackFrame + arg_buf via an inline 1..4-way guarded direct Wasm `call`
// to fast-ABI internal entrypoints in the same module.
func (fc *funcCompiler) fastDirectCallTargets() ([]resolvedFastArm, bool) {
	// 1. Tier 1.5 intra-batch direct call target(s) (1..4 arms, including self-recursion).
	if arms, ok := fc.batchDirectCalls[fc.curInstIdx]; ok && fc.batchCtx != nil {
		out := make([]resolvedFastArm, 0, len(arms))
		for _, dc := range arms {
			if spec, ok := fc.batchCtx.bcToFastABI[dc.target.CalleeBC]; ok && spec.eligible {
				isSelf := fc.curBC != 0 && dc.target.CalleeBC == fc.curBC
				out = append(out, resolvedFastArm{spec: spec, dc: dc, isSelf: isSelf})
			}
		}

		if len(out) > 0 {
			return out, true
		}
	}

	// 2. Tier 1 self-recursion fast-ABI target (only when speculation is off or
	//    icCount == 0 so Tier 1.5 warmup is never bypassed).
	if fc.tier1SelfFast != nil && fc.tier1SelfFast.eligible {
		return []resolvedFastArm{{spec: *fc.tier1SelfFast, isSelf: true}}, true
	}

	return nil, false
}

func polyDirectSharedEpoch(arms []resolvedFastArm) (uint32, bool) {
	if len(arms) < 2 {
		return 0, false
	}

	ep := arms[0].dc.target.ProtoEpoch
	for _, arm := range arms {
		if arm.isSelf || arm.dc.target.ProtoEpoch != ep {
			return 0, false
		}
	}

	return ep, true
}

// emitCallFastDirect emits an inline 1..4-way guarded direct Wasm `call`
// straight to each arm's fast-ABI entrypoint with borrowed Wasm parameters
// (zero arg_buf traffic, zero caller JSStackFrame setup, zero intermediate
// wrapper hop), falling back to the generic direct-call helper ($callK) on
// guard miss and qjs_rt_call* on JS_UNINITIALIZED.
func (fc *funcCompiler) emitCallFastDirect(
	arms []resolvedFastArm,
	funcSlot, thisSlot uint32,
	hasThis bool,
	argc, argStackBase int,
	argSlots []uint32,
	unwindDepth int,
	catches []catchFrame,
) {
	info := fc.activeCallBorrow
	hid := directCallHelperID(argc)

	if argc <= 3 {
		fc.mod.useHelper(hid, func() wasmFunc { return fc.buildDirectCallFixedHelper(argc) })
	} else {
		fc.mod.useHelper(hid, fc.buildDirectCallVarHelper)
	}

	fc.mod.needMemory = true

	// Materialize/update caller's cur_pc before calling if any arm can throw
	// or call JS; for provably no-throw leaf callees, defer cur_pc updates to
	// the cold guard-miss and slow-fallback paths.
	updatedPCOnFast := false

	for _, arm := range arms {
		if arm.spec.canThrow {
			updatedPCOnFast = true

			break
		}
	}

	if updatedPCOnFast {
		fc.emitUpdateCurPC()
	}

	pushFunc := func() {
		if info.hasFunc {
			fc.c.localGet(info.funcReg)
		} else {
			fc.c.localGet(funcSlot)
		}
	}

	fc.c.block(tI64) // $fast_done (returns call JSValue)
	fc.pushFrame(ctrlBlock, -1)

	fc.c.block(tVoid) // $guard_miss (label 0)
	fc.pushFrame(ctrlBlock, -1)

	if len(arms) == 1 {
		arm := arms[0]
		fc.emitFastDirectCallGuards(arm.spec, arm.dc, arm.isSelf, pushFunc)
		fc.emitPushFastABIInvokeArgs(arm.spec, arm.dc, arm.isSelf, pushFunc, thisSlot, hasThis, argc, argSlots, &info)
		fc.c.callExtraHelper(arm.spec.extraIdx)
		fc.c.br(1) // -> $fast_done
	} else {
		fc.emitPolyFastDirectDispatch(arms, pushFunc, thisSlot, hasThis, argc, argSlots, &info)
	}

	fc.popFrame()
	fc.c.end() // $guard_miss

	// Cold guard miss: ensure caller's JSStackFrame & cur_pc are up to date,
	// then delegate to the generic direct AOT->AOT helper ($callK).
	if !updatedPCOnFast {
		fc.emitUpdateCurPC()
	}

	fc.emitCallDirectInvoke(func() { fc.c.callHelper(hid) }, funcSlot, thisSlot, hasThis, argc, argSlots, &info)

	fc.popFrame()
	fc.c.end() // $fast_done
	fc.c.localTee(fc.tmpRes)

	// Check if direct call declined or callee deopted (JSUninitialized -> qjs_rt_call*).
	fc.c.u64Const(JSUninitialized)
	fc.c.op(opI64Eq)
	fc.c.ifOpen(tVoid)
	fc.pushFrame(ctrlIf, -1)

	if !updatedPCOnFast {
		fc.emitUpdateCurPC()
	}

	fc.emitCallDirectSlowFallback(funcSlot, thisSlot, hasThis, argc, argSlots, &info)

	fc.c.elseOp()

	fc.emitCallDirectFastCleanup(funcSlot, thisSlot, hasThis, argc, argStackBase, argSlots, &info)

	fc.popFrame()
	fc.c.end()

	fc.emitCheckException(fc.tmpRes, unwindDepth, catches)
}

func (fc *funcCompiler) emitPolyFastDirectDispatch(
	arms []resolvedFastArm,
	pushFunc func(),
	thisSlot uint32,
	hasThis bool,
	argc int,
	argSlots []uint32,
	info *borrowedCallInfo,
) {
	sharedEpoch, hasSharedEpoch := polyDirectSharedEpoch(arms)
	if hasSharedEpoch {
		fc.c.localGet(fc.fnRT)
		fc.c.mem(opI32Load, 2, fc.abi.OffRTProtoEpoch)
		fc.c.i32Const(int32(sharedEpoch))
		fc.c.op(opI32Ne)
		fc.c.brIf(0) // -> $guard_miss
	}

	for _, arm := range arms {
		pushFunc()

		if arm.isSelf {
			fc.c.localGet(paramFuncObj)
		} else {
			fc.c.u64Const(arm.dc.target.ExpectedFunc)
		}

		fc.c.op(opI64Eq)
		fc.c.ifOpen(tVoid)
		fc.pushFrame(ctrlIf, -1)

		// Inside `if`: depth 1 = $guard_miss, depth 2 = $fast_done (result i64).
		fc.emitFastDirectArmBodyGuards(arm, hasSharedEpoch, 1)
		fc.emitPushFastABIInvokeArgs(arm.spec, arm.dc, arm.isSelf, pushFunc, thisSlot, hasThis, argc, argSlots, info)
		fc.c.callExtraHelper(arm.spec.extraIdx)
		fc.c.br(2) // -> $fast_done

		fc.popFrame()
		fc.c.end()
	}
}

func (fc *funcCompiler) emitFastDirectArmBodyGuards(
	arm resolvedFastArm,
	epochAlreadyChecked bool,
	missDepth uint32,
) {
	if arm.isSelf {
		if arm.spec.bcPtr != 0 && arm.dc.tier1Slot != 0 {
			fc.emitFastDirectSlotGuard(arm.spec.bcPtr, arm.dc.tier1Slot, false, missDepth)
		}

		return
	}

	if !epochAlreadyChecked {
		fc.c.localGet(fc.fnRT)
		fc.c.mem(opI32Load, 2, fc.abi.OffRTProtoEpoch)
		fc.c.i32Const(int32(arm.dc.target.ProtoEpoch))
		fc.c.op(opI32Ne)
		fc.c.brIf(missDepth)
	}

	fc.emitFastDirectSlotGuard(arm.dc.target.CalleeBC, arm.dc.tier1Slot, arm.dc.isCompanion, missDepth)

	// CalleeBC->realm == ctx
	fc.c.i32Const(int32(arm.dc.target.CalleeBC))
	fc.c.mem(opI32Load, 2, fc.abi.OffFuncBCRealm)
	fc.c.localGet(paramCtx)
	fc.c.op(opI32Ne)
	fc.c.brIf(missDepth)
}

func (fc *funcCompiler) emitFastDirectSlotGuard(calleeBC, tier1Slot uint32, isCompanion bool, missDepth uint32) {
	fc.c.i32Const(int32(calleeBC))
	fc.c.mem(opI32Load, 2, fc.abi.OffFuncBCAOTSlot)

	if isCompanion {
		// Companion helpers never trigger rtDeopt and all their nested CalleeBCs
		// are verified and marked aot_inlined=1 by the caller, so any active
		// non-zero AOT binding (Tier 1 or Tier 1.5) is valid.
		fc.c.op(opI32Eqz)
		fc.c.brIf(missDepth)

		return
	}

	fc.c.localTee(fc.tmpI0)
	fc.c.op(opI32Eqz)
	fc.c.localGet(fc.tmpI0)
	fc.c.i32Const(int32(tier1Slot))
	fc.c.op(opI32Eq)
	fc.c.op(opI32Or)
	fc.c.brIf(missDepth)
}

func (fc *funcCompiler) emitFastDirectCallGuards(
	targetSpec fastABISpec,
	dc resolvedBatchDirectCall,
	isSelf bool,
	pushFunc func(),
) {
	if isSelf {
		// 1. fn == paramFuncObj (1 i64 compare; proves object tag, class_id,
		//    bytecode identity, var_ref_count == 0, and same realm).
		pushFunc()
		fc.c.localGet(paramFuncObj)
		fc.c.op(opI64Ne)
		fc.c.brIf(0)

		// 2. For Tier 1.5 self-calls, verify our Tier 1.5 slot is still active
		//    (handles deopt back to Tier 1 or unbind cleanly).
		if targetSpec.bcPtr != 0 && dc.tier1Slot != 0 {
			fc.emitFastDirectSlotGuard(targetSpec.bcPtr, dc.tier1Slot, false, 0)
		}

		return
	}

	// Non-self intra-batch direct call guards:
	// 1. fn == ExpectedFunc
	pushFunc()
	fc.c.u64Const(dc.target.ExpectedFunc)
	fc.c.op(opI64Ne)
	fc.c.brIf(0)

	// 2. rt->proto_epoch == ProtoEpoch (GC/ABA guard via aot_inlined = 1)
	fc.c.localGet(fc.fnRT)
	fc.c.mem(opI32Load, 2, fc.abi.OffRTProtoEpoch)
	fc.c.i32Const(int32(dc.target.ProtoEpoch))
	fc.c.op(opI32Ne)
	fc.c.brIf(0)

	// 3. CalleeBC->aot_slot active check
	fc.emitFastDirectSlotGuard(dc.target.CalleeBC, dc.tier1Slot, dc.isCompanion, 0)

	// 4. CalleeBC->realm == ctx
	fc.c.i32Const(int32(dc.target.CalleeBC))
	fc.c.mem(opI32Load, 2, fc.abi.OffFuncBCRealm)
	fc.c.localGet(paramCtx)
	fc.c.op(opI32Ne)
	fc.c.brIf(0)
}

func (fc *funcCompiler) emitPushFastABIInvokeArgs(
	targetSpec fastABISpec,
	dc resolvedBatchDirectCall,
	isSelf bool,
	pushFunc func(),
	thisSlot uint32,
	hasThis bool,
	argc int,
	argSlots []uint32,
	info *borrowedCallInfo,
) {
	pushArg := func(i int) {
		if i >= argc {
			fc.c.u64Const(JSUndefined)

			return
		}

		if i < maxBorrowedCallArgs && info.argValid[i] {
			fc.c.localGet(info.argSrc[i].localReg)
		} else {
			fc.c.localGet(argSlots[i])
		}
	}

	fc.c.localGet(paramCtx)
	pushFunc()
	fc.emitPushThisBorrowed(thisSlot, hasThis, info)

	if !targetSpec.icInParam5 {
		for i := range targetSpec.argCount {
			pushArg(i)
		}

		return
	}

	// Layout with icData in param 5: arg0, arg1, icData, arg2..arg{N-1}.
	pushArg(0)
	pushArg(1)

	if isSelf {
		fc.c.localGet(paramICData)
	} else {
		fc.c.i32Const(int32(dc.target.CalleeBC))
		fc.c.mem(opI32Load, 2, fc.abi.OffFuncBCAOTIC)
	}

	for i := 2; i < targetSpec.argCount; i++ {
		pushArg(i)
	}
}

// compileFuncFastABI compiles a lightweight direct-ABI internal entrypoint for
// cfg using the precomputed fastABISpec.
func compileFuncFastABI(
	mod *wasmModule,
	cfg *funcCFG,
	abi *ABI,
	opt Options,
	spec *SpecFeedback,
	batchCtx *batchCompileCtx,
	fastSpec fastABISpec,
	lazyCache *lazyFrameHelperCache,
	disableSpecDeopt bool,
) (wasmFunc, error) {
	fc := &funcCompiler{
		mod:        mod,
		cfg:        cfg,
		fn:         cfg.fn,
		abi:        abi,
		opt:        opt,
		c:          &wasmCode{},
		paramCount: fastSpec.paramCount,
	}
	fc.argVarRef = make(map[int]int)
	fc.locVarRef = make(map[int]int)
	fc.curBC = fastSpec.bcPtr
	fc.fastABI = &fastSpec
	fc.lazyFrameHelper = lazyCache
	fc.spec = spec
	fc.batchCtx = batchCtx

	if batchCtx == nil && fastSpec.bcPtr == 0 {
		// Tier 1 self-recursion fast-ABI entrypoint can call itself recursively.
		fc.tier1SelfFast = &fastSpec
	}

	if spec != nil {
		if !disableSpecDeopt {
			pureBefore := analyzePurePrefix(cfg)
			specFields, unboxed := computeSpecFieldTypes(cfg, pureBefore, spec)
			fc.specFieldType = specFields
			fc.hasSpecDeopt = unboxed > 0
		}

		fc.specInlines, fc.skipInlineLookup = prepareSpecInlinesWithABI(cfg, spec, abi)
		fc.specIntrinsics = prepareSpecIntrinsics(cfg, spec, abi, fc.specInlines, &fc.skipInlineLookup)
		inlinedBCs := collectInlinedBCs(fc.specInlines)
		fc.prepareBatchDirectCalls(inlinedBCs)
	}

	stressSnap := mod.stressReport.snapshot()

	fc.analyzePrologueNeeds()
	fc.assignLocals()

	if len(fc.locals)+int(fc.paramCount) > maxBaselineLocals {
		mod.stressReport.restore(stressSnap)

		return wasmFunc{}, fmt.Errorf(
			"%w: allocated %d locals exceeding %d", errFuncTooLarge, len(fc.locals)+int(fc.paramCount), maxBaselineLocals,
		)
	}

	fc.emitFastABIPrologue()
	fc.emitBodyAndEpilogue()

	if err := fc.checkSSACost(); err != nil {
		mod.stressReport.restore(stressSnap)

		return wasmFunc{}, err
	}

	return wasmFunc{
		sig:    fastSpec.wasmSig(),
		locals: fc.locals,
		body:   fc.c,
	}, nil
}
