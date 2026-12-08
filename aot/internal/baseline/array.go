package baseline

import "github.com/ironpark/qngg/aot/internal/qjsbc"

// Phase 2 array and TypedArray fast-path hooks. In Phase 1 these delegate to
// qjs_rt_get_array_el / qjs_rt_put_array_el; Phase 2 will emit inline Wasm
// guards for dense JS_CLASS_ARRAY (fast_array == 1) and TypedArrays before
// falling back to the C helpers.

func (fc *funcCompiler) emitGetArrayEl(ci *cfgInst, keepObj bool) {
	objSlot := fc.stackSlot[ci.depth-2]
	keySlot := fc.stackSlot[ci.depth-1]

	// qjs_rt_get_array_el(ctx, obj, key) borrows obj and consumes key.
	// On exception, obj remains owned at stack[depth-2], so unwindDepth = depth-1.
	fc.emitUpdateCurPC()
	fc.mod.useRT(rtGetArrayEl)
	fc.c.localGet(paramCtx)
	fc.c.localGet(objSlot)
	fc.c.localGet(keySlot)
	fc.c.callRT(rtGetArrayEl)
	fc.c.localSet(fc.tmpRes)
	fc.emitCheckException(fc.tmpRes, ci.depth-1, ci.catches)

	if keepObj {
		fc.c.localGet(fc.tmpRes)
		fc.c.localSet(keySlot)

		return
	}

	fc.emitReplaceLocal(objSlot, fc.tmpRes)
}

func (fc *funcCompiler) emitPutArrayEl(ci *cfgInst) {
	objSlot := fc.stackSlot[ci.depth-3]
	keySlot := fc.stackSlot[ci.depth-2]
	valSlot := fc.stackSlot[ci.depth-1]

	// qjs_rt_put_array_el(ctx, obj, key, val) consumes obj, key, and val.
	fc.emitUpdateCurPC()
	fc.mod.useRT(rtPutArrayEl)
	fc.c.localGet(paramCtx)
	fc.c.localGet(objSlot)
	fc.c.localGet(keySlot)
	fc.c.localGet(valSlot)
	fc.c.callRT(rtPutArrayEl)
	fc.emitCheckStatus(ci.depth-3, ci.catches)
}

// Keep qjsbc imported cleanly for Phase 2 extension.
var _ = qjsbc.OpGetArrayEl
