package baseline

import (
	"fmt"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmmod"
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
	extraIdx    uint32                 // index in wasmModule.ExtraHelpers for fn_fast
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
func analyzeFastABI(cfg *funcCFG, abi *rtabi.ABI, bcPtr uint32) fastABISpec {
	if cfg == nil || cfg.fn == nil || abi == nil || !abi.HasDirectCall() {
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
		return argA != rtabi.SpecialObjectThisFunc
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

func (s *fastABISpec) wasmSig() rtabi.FuncSig {
	params := make([]rtabi.ValType, 0, s.paramCount)
	params = append(params, rtabi.I32, rtabi.I64, rtabi.I64) // ctx, funcObj, thisVal

	if s.icInParam5 {
		params = append(params, rtabi.I64, rtabi.I64, rtabi.I32) // arg0, arg1, icData
		for i := 2; i < s.argCount; i++ {
			params = append(params, rtabi.I64)
		}
	} else {
		for range s.argCount {
			params = append(params, rtabi.I64)
		}
	}

	return rtabi.FuncSig{Params: params, Results: []rtabi.ValType{rtabi.I64}}
}

func fastABIStackStepSize(abi *rtabi.ABI) uint32 {
	return max((abi.SizeofStackFrame+15)&^15, fastABIStackStep)
}

func fastABILeafFrameSize(abi *rtabi.ABI) uint32 {
	return max((abi.SizeofStackFrame+15)&^15, fastABILeafFrameBytes)
}

func (fc *funcCompiler) getOrCreateLazyFrameHelper() uint32 {
	helper := func() wasmmod.Func {
		wf := buildLazyFrameEnterHelper(fc.mod, fc.abi)
		wf.Debug = "$lazy_frame_enter"

		return wf
	}

	cache := fc.lazyFrameHelper
	if cache == nil {
		// Defensive fallback if no shared cache was attached.
		return fc.mod.AddExtraHelper(helper())
	}

	if !cache.created {
		cache.extraIdx = fc.mod.AddExtraHelper(helper())
		cache.created = true
	}

	return cache.extraIdx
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
func emitPackedStackFrame(c *wasmmod.Code, abi *rtabi.ABI, baseLocal uint32, src packedSFSource) {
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
		c.LocalGet(baseLocal)

		if off == abi.OffStackFrameCurFunc && src.pushCurFunc != nil {
			src.pushCurFunc()
			c.Mem(opI64Store, 3, off)

			continue
		}

		pushed := false

		for _, f := range fields {
			if f.push == nil || f.off < off || f.off >= off+8 {
				continue
			}

			f.push()

			if shift := (f.off - off) * 8; shift != 0 {
				c.I64Const(int64(shift))
				c.Op(opI64Shl)
			}

			if pushed {
				c.Op(opI64Or)
			}

			pushed = true
		}

		if !pushed {
			c.I64Const(0)
		}

		c.Mem(opI64Store, 3, off)
	}
}

// buildLazyFrameEnterHelper emits the shared per-module helper invoked once on
// the first slow path or JS call inside a fast-ABI function to lazily allocate
// (for leaf functions) and link a JSStackFrame into rt->current_stack_frame:
//
//	(rt i32, funcObj i64, bcBuf i32, pcOff i32, strict i32, preallocSF i32) -> (sf i32)
func buildLazyFrameEnterHelper(mod *wasmModule, abi *rtabi.ABI) wasmmod.Func {
	mod.NeedMemory = true
	mod.NeedSP = true

	const (
		pRT         uint32 = 0
		pFuncObj    uint32 = 1
		pBCBuf      uint32 = 2
		pPCOff      uint32 = 3
		pStrict     uint32 = 4
		pPreallocSF uint32 = 5

		lSF uint32 = 6
	)

	c := &wasmmod.Code{}
	leafBytes := fastABILeafFrameSize(abi)

	// If preallocSF == 0 (leaf fast-ABI), reserve leafBytes on __stack_pointer;
	// otherwise use the stack slot already reserved by the non-leaf prologue.
	c.LocalGet(pPreallocSF)
	c.If(tI32)
	c.LocalGet(pPreallocSF)
	c.Else()
	c.GlobalGet(0)
	c.I32Const(int32(leafBytes))
	c.Op(opI32Sub)
	c.LocalTee(lSF)
	c.GlobalSet(0)
	c.LocalGet(lSF)
	c.End()
	c.LocalSet(lSF)

	if abi.HasPackedStackFrameLayout() {
		emitPackedStackFrame(c, abi, lSF, packedSFSource{
			pushPrevFrame: func() {
				c.LocalGet(pRT)
				c.Mem(opI32Load, 2, abi.OffRTCurStackFrame)
				c.Op(opI64ExtendI32U)
			},
			pushCurFunc: func() {
				c.LocalGet(pFuncObj)
			},
			pushCurPC: func() {
				// select(bcBuf + pcOff, 0, bcBuf)
				c.LocalGet(pBCBuf)
				c.LocalGet(pPCOff)
				c.Op(opI32Add)
				c.I32Const(0)
				c.LocalGet(pBCBuf)
				c.Op(opSelect)
				c.Op(opI64ExtendI32U)
			},
			pushStrict: func() {
				// select(MaskStackFrameIsStrict, 0, strict)
				c.I64Const(int64(abi.MaskStackFrameIsStrict))
				c.I64Const(0)
				c.LocalGet(pStrict)
				c.Op(opSelect)
			},
		})
	} else {
		var off uint32
		for ; off+8 <= abi.SizeofStackFrame; off += 8 {
			if off == abi.OffStackFrameCurFunc {
				continue
			}

			c.LocalGet(lSF)
			c.I64Const(0)
			c.Mem(opI64Store, 3, off)
		}

		if off+4 <= abi.SizeofStackFrame {
			c.LocalGet(lSF)
			c.I32Const(0)
			c.Mem(opI32Store, 2, off)
		}

		c.LocalGet(lSF)
		c.LocalGet(pRT)
		c.Mem(opI32Load, 2, abi.OffRTCurStackFrame)
		c.Mem(opI32Store, 2, abi.OffStackFramePrevFrame)

		c.LocalGet(lSF)
		c.LocalGet(pFuncObj)
		c.Mem(opI64Store, 3, abi.OffStackFrameCurFunc)

		c.LocalGet(pBCBuf)
		c.If(tVoid)
		c.LocalGet(lSF)
		c.LocalGet(pBCBuf)
		c.LocalGet(pPCOff)
		c.Op(opI32Add)
		c.Mem(opI32Store, 2, abi.OffStackFrameCurPC)
		c.End()

		c.LocalGet(pStrict)
		c.If(tVoid)
		c.LocalGet(lSF)
		c.I32Const(int32(abi.MaskStackFrameIsStrict))
		c.Mem(opI32Store8, 0, abi.OffStackFrameIsStrictByte)
		c.End()
	}

	// Link rt->current_stack_frame = sf
	c.LocalGet(pRT)
	c.LocalGet(lSF)
	c.Mem(opI32Store, 2, abi.OffRTCurStackFrame)

	c.LocalGet(lSF)

	return wasmmod.Func{
		Sig: rtabi.FuncSig{
			Params:  []rtabi.ValType{rtabi.I32, rtabi.I64, rtabi.I32, rtabi.I32, rtabi.I32, rtabi.I32},
			Results: []rtabi.ValType{rtabi.I32},
		},
		Locals: []byte{tI32},
		Body:   c,
	}
}

func (fc *funcCompiler) emitEagerFastFrameInit() {
	fc.mod.NeedMemory = true
	fc.c.LocalGet(fc.lazyBaseSP)
	fc.c.LocalSet(fc.fnStackFrame)

	if fc.abi.HasPackedStackFrameLayout() {
		emitPackedStackFrame(fc.c, fc.abi, fc.fnStackFrame, packedSFSource{
			pushPrevFrame: func() {
				fc.c.LocalGet(fc.fnRT)
				fc.c.Mem(opI32Load, 2, fc.abi.OffRTCurStackFrame)
				fc.c.Op(opI64ExtendI32U)
			},
			pushCurFunc: func() {
				fc.c.LocalGet(paramFuncObj)
			},
			pushCurPC: func() {
				fc.c.LocalGet(fc.fnBCBuf)
				fc.c.I32Const(1)
				fc.c.Op(opI32Add)
				fc.c.I32Const(0)
				fc.c.LocalGet(fc.fnBCBuf)
				fc.c.Op(opSelect)
				fc.c.Op(opI64ExtendI32U)
			},
			pushStrict: func() {
				if fc.fn.Strict {
					fc.c.I64Const(int64(fc.abi.MaskStackFrameIsStrict))
				} else {
					fc.c.I64Const(0)
				}
			},
		})
	} else {
		var off uint32
		for ; off+8 <= fc.abi.SizeofStackFrame; off += 8 {
			if off == fc.abi.OffStackFrameCurFunc {
				continue
			}

			fc.c.LocalGet(fc.fnStackFrame)
			fc.c.I64Const(0)
			fc.c.Mem(opI64Store, 3, off)
		}

		if off+4 <= fc.abi.SizeofStackFrame {
			fc.c.LocalGet(fc.fnStackFrame)
			fc.c.I32Const(0)
			fc.c.Mem(opI32Store, 2, off)
		}

		fc.c.LocalGet(fc.fnStackFrame)
		fc.c.LocalGet(fc.fnRT)
		fc.c.Mem(opI32Load, 2, fc.abi.OffRTCurStackFrame)
		fc.c.Mem(opI32Store, 2, fc.abi.OffStackFramePrevFrame)

		fc.c.LocalGet(fc.fnStackFrame)
		fc.c.LocalGet(paramFuncObj)
		fc.c.Mem(opI64Store, 3, fc.abi.OffStackFrameCurFunc)

		fc.c.LocalGet(fc.fnBCBuf)
		fc.c.If(tVoid)
		fc.c.LocalGet(fc.fnStackFrame)
		fc.c.LocalGet(fc.fnBCBuf)
		fc.c.I32Const(1)
		fc.c.Op(opI32Add)
		fc.c.Mem(opI32Store, 2, fc.abi.OffStackFrameCurPC)
		fc.c.End()

		if fc.fn.Strict {
			fc.c.LocalGet(fc.fnStackFrame)
			fc.c.I32Const(int32(fc.abi.MaskStackFrameIsStrict))
			fc.c.Mem(opI32Store8, 0, fc.abi.OffStackFrameIsStrictByte)
		}
	}

	// Link rt->current_stack_frame = sf.
	fc.c.LocalGet(fc.fnRT)
	fc.c.LocalGet(fc.fnStackFrame)
	fc.c.Mem(opI32Store, 2, fc.abi.OffRTCurStackFrame)
}

// emitFastABIPrologue emits the lightweight prologue for a fast-ABI internal
// entrypoint: no arg_buf memory loads, no eager JSStackFrame setup, constant
// CalleeBC propagation, and single-check recursion stack reservation only for
// non-leaf functions.
func (fc *funcCompiler) emitFastABIPrologue() {
	spec := fc.fastABI

	if fc.needRT {
		fc.mod.NeedMemory = true
		fc.c.LocalGet(paramCtx)
		fc.c.Mem(opI32Load, 2, fc.abi.OffCtxRuntime)
		fc.c.LocalSet(fc.fnRT)
	}

	if !spec.isLeaf && !fc.opt.DisableInterrupts {
		fc.emitFastABINonLeafInterruptCheck()
	}

	if !fc.opt.DisableStackCheck && !spec.isLeaf {
		fc.emitFastABINonLeafStackGuard()
	}

	fc.emitFastABIProloguePtrs()

	if fc.needIntCountdown {
		fc.c.I32Const(interruptCoarsenStride)
		fc.c.LocalSet(fc.intCountdown)
	}

	if fc.eagerFastFrame {
		fc.emitEagerFastFrameInit()
	}

	// Non-captured locals of boxed representation start as JS_UNDEFINED.
	for i := range fc.fn.VarCount {
		if _, isCap := fc.locVarRef[i]; !isCap {
			if rep := fc.varRepOf(i); rep == repAny || rep == repNonRC {
				fc.c.U64Const(rtabi.JSUndefined)
				fc.c.LocalSet(fc.varLocal[i])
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
		fc.mod.NeedMemory = true
		fc.c.LocalGet(paramFuncObj)
		fc.c.Op(opI32WrapI64)
		fc.c.Mem(opI32Load, 2, fc.abi.OffObjFuncVarRefs)
		fc.c.LocalSet(fc.outerVarRefs)
	}
}

func (fc *funcCompiler) emitFastABIPrologueConstBC(bcPtr uint32, loadBCBuf, loadIC bool) {
	if fc.needBytecode {
		fc.c.I32Const(int32(bcPtr))
		fc.c.LocalSet(fc.fnBytecode)
	}

	if fc.needCPool {
		fc.mod.NeedMemory = true
		fc.c.I32Const(int32(bcPtr))
		fc.c.Mem(opI32Load, 2, fc.abi.OffFuncBCCPool)
		fc.c.LocalSet(fc.fnCPool)
	}

	if loadBCBuf {
		fc.mod.NeedMemory = true
		fc.c.I32Const(int32(bcPtr))
		fc.c.Mem(opI32Load, 2, fc.abi.OffFuncBCByteCodeBuf)
		fc.c.LocalSet(fc.fnBCBuf)
	}

	if loadIC {
		fc.mod.NeedMemory = true
		fc.c.I32Const(int32(bcPtr))
		fc.c.Mem(opI32Load, 2, fc.abi.OffFuncBCAOTIC)
		fc.c.LocalSet(paramICData)
	}
}

func (fc *funcCompiler) emitFastABIPrologueDynamicBC(loadBCBuf, loadIC bool) {
	if fc.needBytecode || loadIC {
		fc.mod.NeedMemory = true
		fc.c.LocalGet(paramFuncObj)
		fc.c.Op(opI32WrapI64)
		fc.c.Mem(opI32Load, 2, fc.abi.OffObjFuncBytecode)
		fc.c.LocalSet(fc.fnBytecode)
	}

	if fc.needCPool {
		fc.mod.NeedMemory = true
		fc.c.LocalGet(fc.fnBytecode)
		fc.c.Mem(opI32Load, 2, fc.abi.OffFuncBCCPool)
		fc.c.LocalSet(fc.fnCPool)
	}

	if loadBCBuf {
		fc.mod.NeedMemory = true
		fc.c.LocalGet(fc.fnBytecode)
		fc.c.Mem(opI32Load, 2, fc.abi.OffFuncBCByteCodeBuf)
		fc.c.LocalSet(fc.fnBCBuf)
	}

	if loadIC {
		fc.mod.NeedMemory = true
		fc.c.LocalGet(fc.fnBytecode)
		fc.c.Mem(opI32Load, 2, fc.abi.OffFuncBCAOTIC)
		fc.c.LocalSet(paramICData)
	}
}

func (fc *funcCompiler) emitFastABINonLeafInterruptCheck() {
	fc.mod.NeedMemory = true
	fc.mod.UseRT(rtabi.PollInterrupt)

	fc.c.LocalGet(paramCtx)
	fc.c.LocalGet(paramCtx)
	fc.c.Mem(opI32Load, 2, fc.abi.OffCtxInterruptCounter)
	fc.c.I32Const(1)
	fc.c.Op(opI32Sub)
	fc.c.LocalTee(fc.tmpI0)
	fc.c.Mem(opI32Store, 2, fc.abi.OffCtxInterruptCounter)

	fc.c.LocalGet(fc.tmpI0)
	fc.c.I32Const(0)
	fc.c.Op(opI32LeS)
	fc.c.If(tVoid)
	fc.c.LocalGet(paramCtx)
	fc.c.CallRT(rtabi.PollInterrupt)
	fc.c.If(tVoid)
	fc.c.U64Const(rtabi.JSException)
	fc.c.Op(opReturn)
	fc.c.End()
	fc.c.End()
}

func (fc *funcCompiler) emitFastABINonLeafStackGuard() {
	fc.mod.UseRT(rtabi.CheckStack)

	if !fc.lazyReserveSP {
		fc.c.LocalGet(paramCtx)
		fc.c.CallRT(rtabi.CheckStack)
		fc.c.If(tVoid)
		fc.c.U64Const(rtabi.JSException)
		fc.c.Op(opReturn)
		fc.c.End()

		return
	}

	fc.mod.NeedSP = true
	fc.mod.NeedMemory = true

	step := fastABIStackStepSize(fc.abi)

	// savedSP = global 0; newSP = savedSP - step.
	fc.c.GlobalGet(0)
	fc.c.LocalTee(fc.lazyBaseSP) // temporarily holds savedSP
	fc.c.I32Const(int32(step))
	fc.c.Op(opI32Sub)
	fc.c.LocalTee(fc.tmpI0) // newSP
	fc.c.LocalGet(fc.fnRT)
	fc.c.Mem(opI32Load, 2, fc.abi.OffRTStackLimit)
	fc.c.Op(opI32LtU)
	fc.c.LocalGet(fc.tmpI0)
	fc.c.LocalGet(fc.lazyBaseSP)
	fc.c.Op(opI32GeU)
	fc.c.Op(opI32Or)
	fc.c.If(tVoid)

	// Cold overflow path: lower SP to newSP (if no unsigned underflow) so
	// qjs_rt_check_stack observes the limit breach and throws RangeError.
	fc.c.LocalGet(fc.tmpI0)
	fc.c.LocalGet(fc.lazyBaseSP)
	fc.c.Op(opI32LtU)
	fc.c.If(tVoid)
	fc.c.LocalGet(fc.tmpI0)
	fc.c.GlobalSet(0)
	fc.c.End()

	fc.c.LocalGet(paramCtx)
	fc.c.CallRT(rtabi.CheckStack)
	fc.c.If(tVoid)
	fc.c.LocalGet(fc.lazyBaseSP)
	fc.c.GlobalSet(0)
	fc.c.U64Const(rtabi.JSException)
	fc.c.Op(opReturn)
	fc.c.End()
	fc.c.End()

	// Commit newSP to __stack_pointer and store newSP in lazyBaseSP.
	fc.c.LocalGet(fc.tmpI0)
	fc.c.LocalTee(fc.lazyBaseSP)
	fc.c.GlobalSet(0)
}

// emitLazyUpdateCurPC lazily materializes the JSStackFrame on the first slow
// path or call inside a fast-ABI function, and updates sf->cur_pc on subsequent
// slow paths. Clobbers zero scratch locals (fc.tmp*).
func (fc *funcCompiler) emitLazyUpdateCurPC() {
	helperIdx := fc.getOrCreateLazyFrameHelper()
	fc.mod.NeedMemory = true

	fc.c.LocalGet(fc.fnStackFrame)
	fc.c.Op(opI32Eqz)
	fc.c.If(tVoid)

	// Load fnBCBuf lazily on the cold first-materialization path if it was not
	// already loaded in the prologue for file-local atoms.
	if !fc.needBCBufForAtoms {
		if fc.fastABI.bcPtr != 0 {
			fc.c.I32Const(int32(fc.fastABI.bcPtr))
			fc.c.Mem(opI32Load, 2, fc.abi.OffFuncBCByteCodeBuf)
			fc.c.LocalSet(fc.fnBCBuf)
		} else {
			fc.c.LocalGet(paramFuncObj)
			fc.c.Op(opI32WrapI64)
			fc.c.Mem(opI32Load, 2, fc.abi.OffObjFuncBytecode)
			fc.c.Mem(opI32Load, 2, fc.abi.OffFuncBCByteCodeBuf)
			fc.c.LocalSet(fc.fnBCBuf)
		}
	}

	fc.c.LocalGet(fc.fnRT)
	fc.c.LocalGet(paramFuncObj)
	fc.c.LocalGet(fc.fnBCBuf)
	fc.c.I32Const(int32(fc.curPC + 1))

	if fc.fn.Strict {
		fc.c.I32Const(1)
	} else {
		fc.c.I32Const(0)
	}

	if fc.lazyReserveSP {
		fc.c.LocalGet(fc.lazyBaseSP)
	} else {
		fc.c.I32Const(0)
	}

	fc.c.CallExtraHelper(helperIdx)
	fc.c.LocalSet(fc.fnStackFrame)

	fc.c.Else()

	fc.c.LocalGet(fc.fnStackFrame)
	fc.c.LocalGet(fc.fnBCBuf)
	fc.c.I32Const(int32(fc.curPC + 1))
	fc.c.Op(opI32Add)
	fc.c.Mem(opI32Store, 2, fc.abi.OffStackFrameCurPC)

	fc.c.End()
}

// emitLazyFrameEpilogue unlinks any lazily materialized JSStackFrame and
// restores __stack_pointer before returning from a fast-ABI function.
func (fc *funcCompiler) emitLazyFrameEpilogue(isException bool) {
	if fc.fastABI == nil {
		return
	}

	if fc.eagerFastFrame {
		fc.mod.NeedMemory = true
		fc.mod.NeedSP = true

		if isException {
			fc.mod.UseRT(rtabi.OnCallException)
			fc.c.LocalGet(paramCtx)
			fc.c.CallRT(rtabi.OnCallException)
		}

		// rt->current_stack_frame = sf->prev_frame
		fc.c.LocalGet(fc.fnRT)
		fc.c.LocalGet(fc.fnStackFrame)
		fc.c.Mem(opI32Load, 2, fc.abi.OffStackFramePrevFrame)
		fc.c.Mem(opI32Store, 2, fc.abi.OffRTCurStackFrame)

		// Restore __stack_pointer = lazyBaseSP + stackStep.
		fc.c.LocalGet(fc.lazyBaseSP)
		fc.c.I32Const(int32(fastABIStackStepSize(fc.abi)))
		fc.c.Op(opI32Add)
		fc.c.GlobalSet(0)

		return
	}

	if fc.lazyFrame {
		fc.mod.NeedMemory = true
		fc.c.LocalGet(fc.fnStackFrame)
		fc.c.If(tVoid)

		if isException {
			fc.mod.UseRT(rtabi.OnCallException)
			fc.c.LocalGet(paramCtx)
			fc.c.CallRT(rtabi.OnCallException)
		}

		// rt->current_stack_frame = sf->prev_frame
		fc.c.LocalGet(fc.fnRT)
		fc.c.LocalGet(fc.fnStackFrame)
		fc.c.Mem(opI32Load, 2, fc.abi.OffStackFramePrevFrame)
		fc.c.Mem(opI32Store, 2, fc.abi.OffRTCurStackFrame)

		if !fc.lazyReserveSP {
			fc.mod.NeedSP = true
			fc.c.LocalGet(fc.fnStackFrame)
			fc.c.I32Const(int32(fastABILeafFrameSize(fc.abi)))
			fc.c.Op(opI32Add)
			fc.c.GlobalSet(0)
		}

		fc.c.End()
	}

	if fc.lazyReserveSP {
		fc.mod.NeedSP = true
		fc.c.LocalGet(fc.lazyBaseSP)
		fc.c.I32Const(int32(fastABIStackStepSize(fc.abi)))
		fc.c.Op(opI32Add)
		fc.c.GlobalSet(0)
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
		fc.mod.UseHelper(hid, func() wasmmod.Func { return fc.buildDirectCallFixedHelper(argc) })
	} else {
		fc.mod.UseHelper(hid, fc.buildDirectCallVarHelper)
	}

	fc.mod.NeedMemory = true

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
			fc.c.LocalGet(info.funcReg)
		} else {
			fc.c.LocalGet(funcSlot)
		}
	}

	fc.c.Block(tI64) // $fast_done (returns call JSValue)
	fc.pushFrame(ctrlBlock, -1)

	fc.c.Block(tVoid) // $guard_miss (label 0)
	fc.pushFrame(ctrlBlock, -1)

	if len(arms) == 1 {
		arm := arms[0]
		fc.emitFastDirectCallGuards(arm.spec, arm.dc, arm.isSelf, pushFunc)
		fc.emitPushFastABIInvokeArgs(arm.spec, arm.dc, arm.isSelf, pushFunc, thisSlot, hasThis, argc, argSlots, &info)
		fc.c.CallExtraHelper(arm.spec.extraIdx)
		fc.c.Br(1) // -> $fast_done
	} else {
		fc.emitPolyFastDirectDispatch(arms, pushFunc, thisSlot, hasThis, argc, argSlots, &info)
	}

	fc.popFrame()
	fc.c.End() // $guard_miss

	// Cold guard miss: ensure caller's JSStackFrame & cur_pc are up to date,
	// then delegate to the generic direct AOT->AOT helper ($callK).
	if !updatedPCOnFast {
		fc.emitUpdateCurPC()
	}

	fc.emitCallDirectInvoke(func() { fc.c.CallHelper(hid) }, funcSlot, thisSlot, hasThis, argc, argSlots, &info)

	fc.popFrame()
	fc.c.End() // $fast_done
	fc.c.LocalTee(fc.tmpRes)

	// Check if direct call declined or callee deopted (JSUninitialized -> qjs_rt_call*).
	fc.c.U64Const(rtabi.JSUninitialized)
	fc.c.Op(opI64Eq)
	fc.c.If(tVoid)
	fc.pushFrame(ctrlIf, -1)

	if !updatedPCOnFast {
		fc.emitUpdateCurPC()
	}

	fc.emitCallDirectSlowFallback(funcSlot, thisSlot, hasThis, argc, argSlots, &info)

	fc.c.Else()

	fc.emitCallDirectFastCleanup(funcSlot, thisSlot, hasThis, argc, argStackBase, argSlots, &info)

	fc.popFrame()
	fc.c.End()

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
		fc.c.LocalGet(fc.fnRT)
		fc.c.Mem(opI32Load, 2, fc.abi.OffRTProtoEpoch)
		fc.c.I32Const(int32(sharedEpoch))
		fc.c.Op(opI32Ne)
		fc.c.BrIf(0) // -> $guard_miss
	}

	for _, arm := range arms {
		pushFunc()

		if arm.isSelf {
			fc.c.LocalGet(paramFuncObj)
		} else {
			fc.c.U64Const(arm.dc.target.ExpectedFunc)
		}

		fc.c.Op(opI64Eq)
		fc.c.If(tVoid)
		fc.pushFrame(ctrlIf, -1)

		// Inside `if`: depth 1 = $guard_miss, depth 2 = $fast_done (result i64).
		fc.emitFastDirectArmBodyGuards(arm, hasSharedEpoch, 1)
		fc.emitPushFastABIInvokeArgs(arm.spec, arm.dc, arm.isSelf, pushFunc, thisSlot, hasThis, argc, argSlots, info)
		fc.c.CallExtraHelper(arm.spec.extraIdx)
		fc.c.Br(2) // -> $fast_done

		fc.popFrame()
		fc.c.End()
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
		fc.c.LocalGet(fc.fnRT)
		fc.c.Mem(opI32Load, 2, fc.abi.OffRTProtoEpoch)
		fc.c.I32Const(int32(arm.dc.target.ProtoEpoch))
		fc.c.Op(opI32Ne)
		fc.c.BrIf(missDepth)
	}

	fc.emitFastDirectSlotGuard(arm.dc.target.CalleeBC, arm.dc.tier1Slot, arm.dc.isCompanion, missDepth)

	// CalleeBC->realm == ctx
	fc.c.I32Const(int32(arm.dc.target.CalleeBC))
	fc.c.Mem(opI32Load, 2, fc.abi.OffFuncBCRealm)
	fc.c.LocalGet(paramCtx)
	fc.c.Op(opI32Ne)
	fc.c.BrIf(missDepth)
}

func (fc *funcCompiler) emitFastDirectSlotGuard(calleeBC, tier1Slot uint32, isCompanion bool, missDepth uint32) {
	fc.c.I32Const(int32(calleeBC))
	fc.c.Mem(opI32Load, 2, fc.abi.OffFuncBCAOTSlot)

	if isCompanion {
		// Companion helpers never trigger rtDeopt and all their nested CalleeBCs
		// are verified and marked aot_inlined=1 by the caller, so any active
		// non-zero AOT binding (Tier 1 or Tier 1.5) is valid.
		fc.c.Op(opI32Eqz)
		fc.c.BrIf(missDepth)

		return
	}

	fc.c.LocalTee(fc.tmpI0)
	fc.c.Op(opI32Eqz)
	fc.c.LocalGet(fc.tmpI0)
	fc.c.I32Const(int32(tier1Slot))
	fc.c.Op(opI32Eq)
	fc.c.Op(opI32Or)
	fc.c.BrIf(missDepth)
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
		fc.c.LocalGet(paramFuncObj)
		fc.c.Op(opI64Ne)
		fc.c.BrIf(0)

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
	fc.c.U64Const(dc.target.ExpectedFunc)
	fc.c.Op(opI64Ne)
	fc.c.BrIf(0)

	// 2. rt->proto_epoch == ProtoEpoch (GC/ABA guard via aot_inlined = 1)
	fc.c.LocalGet(fc.fnRT)
	fc.c.Mem(opI32Load, 2, fc.abi.OffRTProtoEpoch)
	fc.c.I32Const(int32(dc.target.ProtoEpoch))
	fc.c.Op(opI32Ne)
	fc.c.BrIf(0)

	// 3. CalleeBC->aot_slot active check
	fc.emitFastDirectSlotGuard(dc.target.CalleeBC, dc.tier1Slot, dc.isCompanion, 0)

	// 4. CalleeBC->realm == ctx
	fc.c.I32Const(int32(dc.target.CalleeBC))
	fc.c.Mem(opI32Load, 2, fc.abi.OffFuncBCRealm)
	fc.c.LocalGet(paramCtx)
	fc.c.Op(opI32Ne)
	fc.c.BrIf(0)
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
			fc.c.U64Const(rtabi.JSUndefined)

			return
		}

		if i < maxBorrowedCallArgs && info.argValid[i] {
			fc.c.LocalGet(info.argSrc[i].localReg)
		} else {
			fc.c.LocalGet(argSlots[i])
		}
	}

	fc.c.LocalGet(paramCtx)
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
		fc.c.LocalGet(paramICData)
	} else {
		fc.c.I32Const(int32(dc.target.CalleeBC))
		fc.c.Mem(opI32Load, 2, fc.abi.OffFuncBCAOTIC)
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
	abi *rtabi.ABI,
	opt Options,
	spec *SpecFeedback,
	batchCtx *batchCompileCtx,
	fastSpec fastABISpec,
	lazyCache *lazyFrameHelperCache,
	disableSpecDeopt bool,
) (wasmmod.Func, error) {
	fc := &funcCompiler{
		mod:        mod,
		cfg:        cfg,
		fn:         cfg.fn,
		abi:        abi,
		opt:        opt,
		c:          &wasmmod.Code{},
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

		return wasmmod.Func{}, fmt.Errorf(
			"%w: allocated %d locals exceeding %d", errFuncTooLarge, len(fc.locals)+int(fc.paramCount), maxBaselineLocals,
		)
	}

	fc.emitFastABIPrologue()
	fc.emitBodyAndEpilogue()

	if err := fc.checkSSACost(); err != nil {
		mod.stressReport.restore(stressSnap)

		return wasmmod.Func{}, err
	}

	return wasmmod.Func{
		Sig:    fastSpec.wasmSig(),
		Locals: fc.locals,
		Body:   fc.c,
	}, nil
}
