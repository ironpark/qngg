package baseline

import "github.com/ironpark/qngg/aot/internal/qjsbc"

// maxVarRefLocals is the most captured variables (var refs the function
// creates for its own args and locals that inner closures capture) whose
// JSVarRef pointers a function keeps in Wasm locals, one each. A function
// with more keeps them in an array on QuickJS's linear-memory C stack and
// loads the pointer at each use instead.
//
// Cranelift turns Wasm locals into SSA values while translating: a local
// read after many control-flow joins gets a block parameter at each one, so
// one local per captured variable made translation cost grow with captured
// variables x joins. Minified module factories capture thousands of
// variables (3,224 in one of prettier's, which then took 6.4 GB to
// compile). The extra load per use costs little next to the JSVarRef value
// access it precedes (a loop updating two captured variables of its own
// function ran about 3% slower with it), so functions with few captured
// variables, which include all the hot ones in Octane, keep their locals.
const maxVarRefLocals = 16

// spillVarRefs reports whether fn keeps its JSVarRef pointers in a
// linear-memory array instead of Wasm locals (see maxVarRefLocals).
func spillVarRefs(fn *qjsbc.Func) bool {
	return fn.VarRefCount > maxVarRefLocals
}

// varRefSpillBytes is the size of the JSVarRef pointer array of a function
// that spills them, rounded up to the C stack's 16-byte alignment.
func (fc *funcCompiler) varRefSpillBytes() int32 {
	return int32((fc.fn.VarRefCount*4 + 15) &^ 15)
}

// emitReserveVarRefSpill reserves the JSVarRef pointer array on
// __stack_pointer and stores its base in fc.vrBase. Each slot is written
// (by emitInitCapturedVR) before any read. Every return after this point
// must call emitReleaseVarRefSpill.
func (fc *funcCompiler) emitReserveVarRefSpill() {
	if !fc.vrSpill {
		return
	}

	fc.c.globalGet(0) // imported __stack_pointer is global 0
	fc.c.i32Const(fc.varRefSpillBytes())
	fc.c.op(opI32Sub)
	fc.c.localTee(fc.vrBase)
	fc.c.globalSet(0)
}

// emitReleaseVarRefSpill restores __stack_pointer reserved by
// emitReserveVarRefSpill. It must come after every call of the epilogue,
// since callees may use the stack below the restored pointer. (Functions
// with var refs are only entered through qjs_aot_dispatch, which restores
// the stack pointer when it returns anyway, so a missed release would not
// leak the stack; the function releases what it reserved all the same.)
func (fc *funcCompiler) emitReleaseVarRefSpill() {
	if !fc.vrSpill {
		return
	}

	fc.c.localGet(fc.vrBase)
	fc.c.i32Const(fc.varRefSpillBytes())
	fc.c.op(opI32Add)
	fc.c.globalSet(0)
}

// emitVarRefPtr pushes the JSVarRef pointer of var ref vrIdx (an i32).
//
// The pointer changes only at qjs_rt_new_var_ref and qjs_rt_close_loc, whose
// results this function stores itself, so reading it from the array at each
// use sees the same value the per-variable local would hold.
func (fc *funcCompiler) emitVarRefPtr(vrIdx int) {
	if !fc.vrSpill {
		fc.c.localGet(fc.capVR[vrIdx])

		return
	}

	fc.mod.needMemory = true
	fc.c.localGet(fc.vrBase)
	fc.c.mem(opI32Load, 2, uint32(vrIdx)*4)
}

// emitTeeVarRefPtr records the new JSVarRef pointer of var ref vrIdx on top
// of the Wasm stack, leaving it there for a null check. With spilled var
// refs it only saves it in fc.tmpI0: the caller then calls
// emitStoreVarRefPtr after the null check, on the success path, so that a
// failed qjs_rt_close_loc leaves the previous (still valid) pointer.
func (fc *funcCompiler) emitTeeVarRefPtr(vrIdx int) {
	if !fc.vrSpill {
		fc.c.localTee(fc.capVR[vrIdx])

		return
	}

	fc.c.localTee(fc.tmpI0)
}

// emitStoreVarRefPtr completes emitTeeVarRefPtr for spilled var refs.
func (fc *funcCompiler) emitStoreVarRefPtr(vrIdx int) {
	if !fc.vrSpill {
		return
	}

	fc.mod.needMemory = true
	fc.c.localGet(fc.vrBase)
	fc.c.localGet(fc.tmpI0)
	fc.c.mem(opI32Store, 2, uint32(vrIdx)*4)
}
