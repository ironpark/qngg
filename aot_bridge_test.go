package qngg_test

import (
	"context"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/internal/aotbridge"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAOTBridgeABIOffsets(t *testing.T) {
	t.Parallel()

	rt1, err := qngg.New()
	require.NoError(t, err)
	defer rt1.Close()

	host1, err := aotbridge.HostFor(rt1)
	require.NoError(t, err)

	abi1, err := host1.ABIOffsets()
	require.NoError(t, err)

	assert.Equal(t, uint32(aotbridge.ABIVersion), abi1.Version)
	assert.Equal(t, uint32(len(abi1.Raw)), abi1.FieldCount)
	assert.GreaterOrEqual(t, abi1.FieldCount, uint32(99))
	assert.NotZero(t, abi1.BytecodeAOTSpecBudget)
	assert.NotZero(t, abi1.Hash)
	assert.Equal(t, aotbridge.ComputeABIHash(abi1.Raw), abi1.Hash)
	assert.NotZero(t, abi1.RuntimeCurStackFrame)
	assert.NotZero(t, abi1.StackFrameCurPC)
	assert.NotZero(t, abi1.StackFrameIsCtorMask)
	assert.NotZero(t, abi1.ArrayBufferMaxByteLen)
	assert.NotZero(t, abi1.ObjIsPrototypeMask)
	assert.NotZero(t, abi1.CtxGlobalVarObj)
	assert.NotZero(t, abi1.RuntimeStackLimit)
	assert.NotZero(t, abi1.RuntimeAOTNewTarget)
	assert.NotZero(t, abi1.BytecodeRealm)
	assert.NotZero(t, abi1.BytecodeVarRefCount)
	assert.NotZero(t, abi1.BytecodeIsStrictMask)
	assert.NotZero(t, abi1.StackFrameSize)
	assert.NotZero(t, abi1.StackFrameCurFunc)
	assert.NotZero(t, abi1.StackFrameArgBuf)
	assert.NotZero(t, abi1.StackFrameArgCount)
	assert.NotZero(t, abi1.StackFrameIsStrictMask)

	assert.Equal(t, uint32(8), abi1.JSValueSize)
	assert.Equal(t, int32(-9), abi1.TagFirst)
	assert.Equal(t, int32(-8), abi1.TagSymbol)
	assert.Equal(t, int32(-7), abi1.TagString)
	assert.Equal(t, int32(-6), abi1.TagStringRope)
	assert.Equal(t, int32(-1), abi1.TagObject)
	assert.Equal(t, int32(0), abi1.TagInt)
	assert.Equal(t, int32(1), abi1.TagBool)
	assert.Equal(t, int32(2), abi1.TagNull)
	assert.Equal(t, int32(3), abi1.TagUndefined)
	assert.Equal(t, int32(4), abi1.TagUninitialized)
	assert.Equal(t, int32(5), abi1.TagCatchOffset)
	assert.Equal(t, int32(6), abi1.TagException)
	assert.Equal(t, int32(7), abi1.TagShortBigInt)
	assert.Equal(t, int32(8), abi1.TagFloat64)
	assert.NotZero(t, abi1.Float64TagAddend)

	assert.Equal(t, uint32(8), abi1.PropertySize)
	assert.Equal(t, uint32(64), abi1.PropICSize)
	assert.NotZero(t, abi1.ShapeID)
	assert.NotZero(t, abi1.RuntimeProtoEpoch)
	assert.NotZero(t, abi1.ObjFastArrayMask)
	assert.NotZero(t, abi1.ObjExtensibleMask)
	assert.NotZero(t, abi1.ObjIsExoticMask)
	assert.NotZero(t, abi1.BytecodeAOTSlot)
	assert.NotZero(t, abi1.BytecodeAOTIC)
	assert.NotZero(t, abi1.BytecodeBuf)
	assert.NotZero(t, abi1.BytecodeCPool)
	assert.Greater(t, abi1.ClassArray, abi1.ClassObject)
	assert.Greater(t, abi1.ClassFloat64Array, abi1.ClassUint8CArray)

	// Cached lookup returns identical layout and hash.
	abi1Again, err := host1.ABIOffsets()
	require.NoError(t, err)
	assert.Equal(t, abi1.Hash, abi1Again.Hash)

	// Independent runtime produces the exact same deterministic ABI hash.
	rt2, err := qngg.New()
	require.NoError(t, err)
	defer rt2.Close()

	host2, err := aotbridge.HostFor(rt2)
	require.NoError(t, err)

	abi2, err := host2.ABIOffsets()
	require.NoError(t, err)
	assert.Equal(t, abi1.Hash, abi2.Hash)
	assert.Equal(t, abi1.Raw, abi2.Raw)
}

func TestAOTBridgeCallIndirectPoC(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	rt, err := qngg.New()
	require.NoError(t, err)
	defer rt.Close()

	// Sentinel +1_000_000 in the JS body proves call_indirect ran the compiled
	// Wasm function rather than the QuickJS interpreter.
	v, err := rt.Eval(ctx, `
		function add(a, b) { return a + b + 1000000; }
		function nop() { return 999; }
	`, qngg.WithFilename("poc.js"),
	)
	require.NoError(t, err)
	v.Free()

	host, err := aotbridge.HostFor(rt)
	require.NoError(t, err)

	mod, err := host.CompileModule(buildPhase0PoCModule())
	require.NoError(t, err)
	defer mod.Close()

	inst, err := host.Instantiate(mod)
	require.NoError(t, err)

	addWasm := inst.GetFunc(host.Store(), "add")
	nopWasm := inst.GetFunc(host.Store(), "nop")
	require.NotNil(t, addWasm)
	require.NotNil(t, nopWasm)

	slots, gen, err := host.Table().InstallFuncs([]*wasmtime.Func{addWasm, nopWasm})
	require.NoError(t, err)
	require.Len(t, slots, 2)

	base, err := host.Table().Base()
	require.NoError(t, err)
	assert.GreaterOrEqual(t, slots[0], base)
	assert.Equal(t, slots[0]+1, slots[1])
	assert.Equal(t, 2, host.Table().Allocated())

	addJS, err := rt.Get("add")
	require.NoError(t, err)
	defer addJS.Free()

	nopJS, err := rt.Get("nop")
	require.NoError(t, err)
	defer nopJS.Free()

	require.NoError(t, host.Binder().BindValue(addJS, slots[0], 0))
	require.NoError(t, host.Binder().BindValue(nopJS, slots[1], 0))

	active, err := host.Binder().ActiveCount()
	require.NoError(t, err)
	assert.Equal(t, 2, active)

	// Inline int32 fast path (positive, negative, zero).
	got, err := rt.EvalAs[int64](ctx, `add(20, 22)`, qngg.WithFilename("fast.js"))
	require.NoError(t, err)
	assert.Equal(t, int64(42), got)

	gotNeg, err := rt.EvalAs[int64](ctx, `add(-100, 37)`, qngg.WithFilename("neg.js"))
	require.NoError(t, err)
	assert.Equal(t, int64(-63), gotNeg)

	// Int32 overflow falls back to imported qjs.qjs_rt_add slow path.
	gotOverflow, err := rt.EvalAs[float64](ctx, `add(2147483647, 1)`, qngg.WithFilename("overflow.js"))
	require.NoError(t, err)
	assert.Equal(t, float64(2147483648), gotOverflow)

	// String concatenation exercises refcounted borrowed args + qjs_rt_dup_value + qjs_rt_add.
	gotStr, err := rt.EvalAs[string](ctx, `add("hello, ", "aot")`, qngg.WithFilename("str.js"))
	require.NoError(t, err)
	assert.Equal(t, "hello, aot", gotStr)

	// Missing argument (argc < 2) exercises JS_UNDEFINED slow path.
	gotMissing, err := rt.EvalAs[string](ctx, `add("x")`, qngg.WithFilename("missing.js"))
	require.NoError(t, err)
	assert.Equal(t, "xundefined", gotMissing)

	// 1,000,000 calls from JS through JS_CallInternal -> call_indirect.
	sum, err := rt.EvalAs[int64](ctx, `
		let s = 0;
		for (let i = 0; i < 1000000; i++) {
			s = add(s, 1);
		}
		s;
	`, qngg.WithFilename("million.js"),
	)
	require.NoError(t, err)
	assert.Equal(t, int64(1_000_000), sum)

	// Nop function returns 0 instead of JS sentinel 999.
	nopRes, err := rt.EvalAs[int64](ctx, `nop()`, qngg.WithFilename("nop.js"))
	require.NoError(t, err)
	assert.Equal(t, int64(0), nopRes)

	// Forced GC after refcounted slow-path calls stays healthy.
	rt.GC()

	gotAfterGC, err := rt.EvalAs[string](ctx, `add("gc", "-ok")`, qngg.WithFilename("after_gc.js"))
	require.NoError(t, err)
	assert.Equal(t, "gc-ok", gotAfterGC)

	// Re-binding with IC entries succeeds without leaking, and unbinding
	// restores interpreter execution.
	require.NoError(t, host.Binder().BindValue(addJS, slots[0], 4))
	require.NoError(t, host.Binder().UnbindValue(addJS))
	require.NoError(t, host.Binder().UnbindValue(nopJS))
	host.Table().FreeSlots(slots, gen)

	active, err = host.Binder().ActiveCount()
	require.NoError(t, err)
	assert.Equal(t, 0, active)
	assert.Equal(t, 0, host.Table().Allocated())

	gotInterp, err := rt.EvalAs[int64](ctx, `add(20, 22)`, qngg.WithFilename("interp.js"))
	require.NoError(t, err)
	assert.Equal(t, int64(1_000_042), gotInterp)

	// Non-bytecode targets are cleanly rejected.
	numVal := rt.NewInt32(7)
	defer numVal.Free()
	assert.ErrorIs(t, host.Binder().BindValue(numVal, base, 0), aotbridge.ErrInvalidTarget)

	mathSin, err := rt.Eval(ctx, `Math.sin`, qngg.WithFilename("native.js"))
	require.NoError(t, err)
	defer mathSin.Free()
	assert.ErrorIs(t, host.Binder().BindValue(mathSin, base, 0), aotbridge.ErrInvalidTarget)
}

func TestAOTBridgeBytecodeTreeAndMemory(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	rt, err := qngg.New()
	require.NoError(t, err)
	defer rt.Close()

	v, err := rt.Eval(ctx, `
		function outer(x) {
			function inner(a, b) { return a + b + 500; }
			return inner(x, 10);
		}
	`, qngg.WithFilename("tree.js"),
	)
	require.NoError(t, err)
	v.Free()

	host, err := aotbridge.HostFor(rt)
	require.NoError(t, err)

	// Shared linear memory Malloc / Write / Read / Free round-trip.
	ptr, err := host.Memory().Malloc(16)
	require.NoError(t, err)
	require.NotZero(t, ptr)
	defer host.Memory().Free(ptr)

	wantBytes := []byte("aot-shared-mem!!")
	require.NoError(t, host.Memory().Write(ptr, wantBytes))

	gotBytes, err := host.Memory().Read(ptr, uint32(len(wantBytes)))
	require.NoError(t, err)
	assert.Equal(t, wantBytes, gotBytes)

	// Walk outer -> cpool -> inner bytecode pointer and bind inner via BindBytecodePtr.
	outerJS, err := rt.Get("outer")
	require.NoError(t, err)
	defer outerJS.Free()

	outerBC, err := host.Binder().FunctionBytecodePtr(outerJS)
	require.NoError(t, err)
	require.NotZero(t, outerBC)

	cpoolCount, err := host.Binder().BytecodeCpoolCount(outerBC)
	require.NoError(t, err)
	require.Positive(t, cpoolCount)

	var innerBC uint32
	for i := range cpoolCount {
		entry, err := host.Binder().BytecodeCpool(outerBC, i)
		require.NoError(t, err)

		childBC, err := host.Binder().RawBytecodePtr(entry)
		require.NoError(t, err)
		if childBC != 0 {
			innerBC = childBC
			break
		}
	}
	require.NotZero(t, innerBC, "expected nested inner JSFunctionBytecode in outer's cpool")

	mod, err := host.CompileModule(buildPhase0PoCModule())
	require.NoError(t, err)
	defer mod.Close()

	inst, err := host.Instantiate(mod)
	require.NoError(t, err)

	addWasm := inst.GetFunc(host.Store(), "add")
	require.NotNil(t, addWasm)

	slots, gen, err := host.Table().InstallFuncs([]*wasmtime.Func{addWasm})
	require.NoError(t, err)
	defer host.Table().FreeSlots(slots, gen)

	require.NoError(t, host.Binder().BindBytecodePtr(innerBC, slots[0], 1))

	// Calling outer(32) invokes nested inner(32, 10) via AOT slot -> 42 (not 542).
	got, err := rt.EvalAs[int64](ctx, `outer(32)`, qngg.WithFilename("call_outer.js"))
	require.NoError(t, err)
	assert.Equal(t, int64(42), got)

	unbound, err := host.Binder().UnbindAll()
	require.NoError(t, err)
	assert.Equal(t, 1, unbound)

	gotInterp, err := rt.EvalAs[int64](ctx, `outer(32)`, qngg.WithFilename("call_outer_interp.js"))
	require.NoError(t, err)
	assert.Equal(t, int64(542), gotInterp)
}

func TestAOTBridgeLoader(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	t.Run("SloppyScriptAndPreEvalBind", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New()
		require.NoError(t, err)
		defer rt.Close()

		host, err := aotbridge.HostFor(rt)
		require.NoError(t, err)

		// Implicit global assignment works only in non-strict (sloppy) mode.
		src := `
			function add(a, b) { return a + b + 1000; }
			implicitGlobal = add(10, 32);
			implicitGlobal;
		`
		loaded, err := host.Loader().CompileAndLoad(ctx, "sloppy.js", src, 0)
		require.NoError(t, err)
		defer loaded.Free()

		bcBytes, err := loaded.Bytecode()
		require.NoError(t, err)
		require.NotEmpty(t, bcBytes)

		rootBC, err := loaded.RootBytecodePtr()
		require.NoError(t, err)
		require.NotZero(t, rootBC)

		// Find nested `add` in root's cpool and bind our PoC Wasm `add` BEFORE Eval.
		cpoolCount, err := host.Binder().BytecodeCpoolCount(rootBC)
		require.NoError(t, err)

		var addBC uint32
		for i := range cpoolCount {
			entry, err := host.Binder().BytecodeCpool(rootBC, i)
			require.NoError(t, err)

			childBC, err := host.Binder().RawBytecodePtr(entry)
			require.NoError(t, err)
			if childBC != 0 {
				addBC = childBC
				break
			}
		}
		require.NotZero(t, addBC)

		mod, err := host.CompileModule(buildPhase0PoCModule())
		require.NoError(t, err)
		defer mod.Close()

		inst, err := host.Instantiate(mod)
		require.NoError(t, err)

		addWasm := inst.GetFunc(host.Store(), "add")
		require.NotNil(t, addWasm)

		slots, gen, err := host.Table().InstallFuncs([]*wasmtime.Func{addWasm})
		require.NoError(t, err)
		defer host.Table().FreeSlots(slots, gen)

		require.NoError(t, host.Binder().BindBytecodePtr(addBC, slots[0], 0))

		resAny, err := loaded.Eval(ctx)
		require.NoError(t, err)

		res := resAny.(*qngg.Value)
		defer res.Free()
		assert.Equal(t, int64(42), res.Int64(), "nested add should run AOT during top-level eval")

		// Reloading serialized bytecode works too.
		reloaded, err := host.Loader().LoadBytecode(ctx, bcBytes)
		require.NoError(t, err)
		defer reloaded.Free()

		res2Any, err := reloaded.Eval(ctx)
		require.NoError(t, err)

		res2 := res2Any.(*qngg.Value)
		defer res2.Free()
		assert.Equal(t, int64(1042), res2.Int64())
	})

	t.Run("ModuleAndFreeWithoutEval", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New()
		require.NoError(t, err)
		defer rt.Close()

		host, err := aotbridge.HostFor(rt)
		require.NoError(t, err)

		loaded, err := host.Loader().CompileAndLoad(ctx, "mod.js", `export default 7 * 6;`, aotbridge.ScriptModule)
		require.NoError(t, err)
		defer loaded.Free()

		rootBC, err := loaded.RootBytecodePtr()
		require.NoError(t, err)
		require.NotZero(t, rootBC)

		resAny, err := loaded.Eval(ctx)
		require.NoError(t, err)

		res := resAny.(*qngg.Value)
		defer res.Free()
		assert.Equal(t, int64(42), res.Int64())

		// Unused handle frees cleanly without leaking.
		unused, err := host.Loader().CompileAndLoad(ctx, "unused.js", `1 + 2`, aotbridge.ScriptStrict)
		require.NoError(t, err)
		unused.Free()
		unused.Free() // idempotent
	})

	t.Run("UnbindSlotsSelectiveAndGCRootSafe", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New()
		require.NoError(t, err)
		defer rt.Close()

		v, err := rt.Eval(ctx, `
			function f1(a, b) { return a + b + 100; }
			function f2(a, b) { return a + b + 200; }
			var ephemeral = function(a, b) { return a + b + 300; };
		`, qngg.WithFilename("fns.js"),
		)
		require.NoError(t, err)
		v.Free()

		host, err := aotbridge.HostFor(rt)
		require.NoError(t, err)

		mod, err := host.CompileModule(buildPhase0PoCModule())
		require.NoError(t, err)
		defer mod.Close()

		inst, err := host.Instantiate(mod)
		require.NoError(t, err)

		addWasm := inst.GetFunc(host.Store(), "add")
		require.NotNil(t, addWasm)

		slots, gen, err := host.Table().InstallFuncs([]*wasmtime.Func{addWasm, addWasm, addWasm})
		require.NoError(t, err)
		defer host.Table().FreeSlots(slots, gen)

		for i, name := range []string{"f1", "f2", "ephemeral"} {
			fn, err := rt.Get(name)
			require.NoError(t, err)
			require.NoError(t, host.Binder().BindValue(fn, slots[i], 1))
			fn.Free()
		}

		// Drop ephemeral and collect it before UnbindSlots runs.
		dropV, err := rt.Eval(ctx, `ephemeral = null;`, qngg.WithFilename("drop.js"))
		require.NoError(t, err)
		dropV.Free()
		rt.GC()

		// Unbind f1 + ephemeral's slots; f2 must remain bound!
		unbound, err := host.Binder().UnbindSlots([]uint32{slots[0], slots[2]})
		require.NoError(t, err)
		assert.Equal(t, 1, unbound, "only live f1 should be unbound; collected ephemeral skipped safely")

		got1, err := rt.EvalAs[int64](ctx, `f1(1, 2)`, qngg.WithFilename("check1.js"))
		require.NoError(t, err)
		assert.Equal(t, int64(103), got1)

		got2, err := rt.EvalAs[int64](ctx, `f2(1, 2)`, qngg.WithFilename("check2.js"))
		require.NoError(t, err)
		assert.Equal(t, int64(3), got2, "f2 must remain AOT-bound")
	})
}

func TestAOTBridgeTableCap(t *testing.T) {
	t.Parallel()

	_, err := qngg.New(qngg.WithMaxAOTTableSlots(-1))
	require.Error(t, err)

	rt, err := qngg.New(qngg.WithMaxAOTTableSlots(3))
	require.NoError(t, err)
	defer rt.Close()

	host, err := aotbridge.HostFor(rt)
	require.NoError(t, err)

	assert.Equal(t, 3, host.Table().Cap())
	assert.Equal(t, 0, host.Table().Allocated())
	assert.Equal(t, 3, host.Table().Available())

	mod, err := host.CompileModule(buildPhase0PoCModule())
	require.NoError(t, err)
	defer mod.Close()

	inst, err := host.Instantiate(mod)
	require.NoError(t, err)

	nop := inst.GetFunc(host.Store(), "nop")
	require.NotNil(t, nop)

	s1, gen, err := host.Table().InstallFuncs([]*wasmtime.Func{nop, nop})
	require.NoError(t, err)
	assert.Equal(t, 2, host.Table().Allocated())
	assert.Equal(t, 1, host.Table().Available())

	// Atomic cap rejection: requesting 2 when only 1 remains leaves state intact.
	_, _, err = host.Table().InstallFuncs([]*wasmtime.Func{nop, nop})
	require.ErrorIs(t, err, aotbridge.ErrTableCapReached)
	assert.Equal(t, 2, host.Table().Allocated())
	assert.Equal(t, 1, host.Table().Available())

	s2, _, err := host.Table().InstallFuncs([]*wasmtime.Func{nop})
	require.NoError(t, err)
	assert.Equal(t, 3, host.Table().Allocated())
	assert.Equal(t, 0, host.Table().Available())

	_, _, err = host.Table().InstallFuncs([]*wasmtime.Func{nop})
	require.ErrorIs(t, err, aotbridge.ErrTableCapReached)

	// SetCap below currently allocated count fails; raising succeeds.
	require.Error(t, host.Table().SetCap(2))
	require.Error(t, host.Table().SetCap(0))

	// FreeSlots is idempotent and recycles the freed slot.
	host.Table().FreeSlots(s1[:1], gen)
	host.Table().FreeSlots(s1[:1], gen)
	assert.Equal(t, 2, host.Table().Allocated())
	assert.Equal(t, 1, host.Table().Available())

	s3, _, err := host.Table().InstallFuncs([]*wasmtime.Func{nop})
	require.NoError(t, err)
	assert.Equal(t, s1[0], s3[0], "freed slot should be recycled before growing table")

	require.NoError(t, host.Table().SetCap(5))
	assert.Equal(t, 5, host.Table().Cap())
	assert.Equal(t, 2, host.Table().Available())

	host.Table().FreeSlots(append(s1[1:], append(s2, s3...)...), gen)
	assert.Equal(t, 0, host.Table().Allocated())
}

func TestAOTBridgeSnapshotRestoreSafety(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	base, err := qngg.New(qngg.WithMaxAOTTableSlots(4))
	require.NoError(t, err)
	defer base.Close()

	v, err := base.Eval(ctx, `function add(a, b) { return a + b + 1000; }`, qngg.WithFilename("init.js"))
	require.NoError(t, err)
	v.Free()

	baseHost, err := aotbridge.HostFor(base)
	require.NoError(t, err)

	mod, err := baseHost.CompileModule(buildPhase0PoCModule())
	require.NoError(t, err)
	defer mod.Close()

	bindAdd := func(rt *qngg.Runtime) ([]uint32, uint64) {
		t.Helper()

		h, err := aotbridge.HostFor(rt)
		require.NoError(t, err)

		inst, err := h.Instantiate(mod)
		require.NoError(t, err)

		addFn := inst.GetFunc(h.Store(), "add")
		require.NotNil(t, addFn)

		slots, gen, err := h.Table().InstallFuncs([]*wasmtime.Func{addFn})
		require.NoError(t, err)

		jsFn, err := rt.Get("add")
		require.NoError(t, err)
		defer jsFn.Free()

		require.NoError(t, h.Binder().BindValue(jsFn, slots[0], 2))

		return slots, gen
	}

	// Bind on base before Snapshot and verify AOT path runs.
	oldSlots, oldGen := bindAdd(base)
	got, err := base.EvalAs[int64](ctx, `add(2, 3)`, qngg.WithFilename("pre_snap.js"))
	require.NoError(t, err)
	assert.Equal(t, int64(5), got)

	// Snapshot must clear all aot_slot/aot_ic in C and reset Go table slots.
	snap, err := base.Snapshot()
	require.NoError(t, err)

	active, err := baseHost.Binder().ActiveCount()
	require.NoError(t, err)
	assert.Equal(t, 0, active)
	assert.Equal(t, 0, baseHost.Table().Allocated())
	assert.Greater(t, baseHost.Table().Generation(), oldGen)

	// Stale FreeSlots from pre-snapshot generation is a safe no-op.
	baseHost.Table().FreeSlots(oldSlots, oldGen)

	// Original runtime remains usable on interpreter after Snapshot.
	got, err = base.EvalAs[int64](ctx, `add(2, 3)`, qngg.WithFilename("post_snap.js"))
	require.NoError(t, err)
	assert.Equal(t, int64(1005), got)

	// Fresh runtime restored from snapshot has no dangling table slots and
	// runs cleanly on the interpreter, then accepts fresh AOT bindings.
	restored, err := snap.New(qngg.WithMaxAOTTableSlots(2))
	require.NoError(t, err)
	defer restored.Close()

	restoredHost, err := aotbridge.HostFor(restored)
	require.NoError(t, err)

	active, err = restoredHost.Binder().ActiveCount()
	require.NoError(t, err)
	assert.Equal(t, 0, active)

	got, err = restored.EvalAs[int64](ctx, `add(2, 3)`, qngg.WithFilename("restored_interp.js"))
	require.NoError(t, err)
	assert.Equal(t, int64(1005), got)

	// Repeated in-place Restore cycles with a tight slot cap (2) prove Restore
	// nulls old table slots and reuses capacity without leaking or trapping.
	for range 10 {
		h := restoredHost
		inst, err := h.Instantiate(mod)
		require.NoError(t, err)

		addFn := inst.GetFunc(h.Store(), "add")
		nopFn := inst.GetFunc(h.Store(), "nop")
		require.NotNil(t, addFn)
		require.NotNil(t, nopFn)

		slots, genBefore, err := h.Table().InstallFuncs([]*wasmtime.Func{addFn, nopFn})
		require.NoError(t, err)
		assert.Equal(t, 2, h.Table().Allocated())

		jsFn, err := restored.Get("add")
		require.NoError(t, err)
		require.NoError(t, h.Binder().BindValue(jsFn, slots[0], 2))
		jsFn.Free()

		got, err := restored.EvalAs[int64](ctx, `add(4, 5)`, qngg.WithFilename("loop_aot.js"))
		require.NoError(t, err)
		assert.Equal(t, int64(9), got)

		require.NoError(t, restored.Restore(snap))
		assert.Equal(t, 0, h.Table().Allocated())
		assert.Greater(t, h.Table().Generation(), genBefore)

		active, err := h.Binder().ActiveCount()
		require.NoError(t, err)
		assert.Equal(t, 0, active)

		got, err = restored.EvalAs[int64](ctx, `add(4, 5)`, qngg.WithFilename("loop_interp.js"))
		require.NoError(t, err)
		assert.Equal(t, int64(1009), got)
	}
}

func BenchmarkAOTCallIndirect(b *testing.B) {
	ctx := context.Background()

	const callsPerOp = 1_000_000

	b.Run("DirectCallIndirect_1M", func(b *testing.B) {
		rt, err := qngg.New(qngg.WithInterruption(qngg.InterruptDisabled))
		require.NoError(b, err)
		defer rt.Close()

		host, err := aotbridge.HostFor(rt)
		require.NoError(b, err)

		pocMod, err := host.CompileModule(buildPhase0PoCModule())
		require.NoError(b, err)
		defer pocMod.Close()

		pocInst, err := host.Instantiate(pocMod)
		require.NoError(b, err)

		nopWasm := pocInst.GetFunc(host.Store(), "nop")
		require.NotNil(b, nopWasm)

		slots, _, err := host.Table().InstallFuncs([]*wasmtime.Func{nopWasm})
		require.NoError(b, err)

		driverMod, err := host.CompileModule(buildPhase0IndirectDriverModule())
		require.NoError(b, err)
		defer driverMod.Close()

		driverInst, err := host.Instantiate(driverMod)
		require.NoError(b, err)

		runBench := driverInst.GetFunc(host.Store(), "bench_indirect")
		require.NotNil(b, runBench)

		vals := make([]wasmtime.ValRaw, 2)

		b.ResetTimer()
		for b.Loop() {
			vals[0] = wasmtime.ValRawI32(int32(slots[0]))
			vals[1] = wasmtime.ValRawI32(callsPerOp)
			if err := runBench.CallUnchecked(host.Store(), vals); err != nil {
				b.Fatal(err)
			}
		}
		b.StopTimer()

		nsPerCall := float64(b.Elapsed().Nanoseconds()) / (float64(b.N) * callsPerOp)
		b.ReportMetric(nsPerCall, "ns/call")
	})

	b.Run("JSCallAOTAdd_1M", func(b *testing.B) {
		rt, err := qngg.New(qngg.WithInterruption(qngg.InterruptDisabled))
		require.NoError(b, err)
		defer rt.Close()

		v, err := rt.Eval(ctx, `
			function add(a, b) { return a + b; }
			function run() {
				let s = 0;
				for (let i = 0; i < 1000000; i++) {
					s = add(s, 1);
				}
				return s;
			}
		`, qngg.WithFilename("bench.js"),
		)
		require.NoError(b, err)
		v.Free()

		host, err := aotbridge.HostFor(rt)
		require.NoError(b, err)

		pocMod, err := host.CompileModule(buildPhase0PoCModule())
		require.NoError(b, err)
		defer pocMod.Close()

		pocInst, err := host.Instantiate(pocMod)
		require.NoError(b, err)

		addWasm := pocInst.GetFunc(host.Store(), "add")
		require.NotNil(b, addWasm)

		slots, _, err := host.Table().InstallFuncs([]*wasmtime.Func{addWasm})
		require.NoError(b, err)

		addJS, err := rt.Get("add")
		require.NoError(b, err)
		defer addJS.Free()
		require.NoError(b, host.Binder().BindValue(addJS, slots[0], 0))

		runJS, err := rt.Get("run")
		require.NoError(b, err)
		defer runJS.Free()

		b.ResetTimer()
		for b.Loop() {
			res, err := runJS.Call(ctx, nil)
			if err != nil {
				b.Fatal(err)
			}
			if res.Int64() != callsPerOp {
				b.Fatalf("got %d, want %d", res.Int64(), callsPerOp)
			}
			res.Free()
		}
		b.StopTimer()

		nsPerCall := float64(b.Elapsed().Nanoseconds()) / (float64(b.N) * callsPerOp)
		b.ReportMetric(nsPerCall, "ns/call")
	})

	b.Run("JSCallInterpAdd_1M", func(b *testing.B) {
		rt, err := qngg.New(qngg.WithInterruption(qngg.InterruptDisabled))
		require.NoError(b, err)
		defer rt.Close()

		v, err := rt.Eval(ctx, `
			function add(a, b) { return a + b; }
			function run() {
				let s = 0;
				for (let i = 0; i < 1000000; i++) {
					s = add(s, 1);
				}
				return s;
			}
		`, qngg.WithFilename("bench.js"),
		)
		require.NoError(b, err)
		v.Free()

		runJS, err := rt.Get("run")
		require.NoError(b, err)
		defer runJS.Free()

		b.ResetTimer()
		for b.Loop() {
			res, err := runJS.Call(ctx, nil)
			if err != nil {
				b.Fatal(err)
			}
			if res.Int64() != callsPerOp {
				b.Fatalf("got %d, want %d", res.Int64(), callsPerOp)
			}
			res.Free()
		}
		b.StopTimer()

		nsPerCall := float64(b.Elapsed().Nanoseconds()) / (float64(b.N) * callsPerOp)
		b.ReportMetric(nsPerCall, "ns/call")
	})
}

// buildPhase0PoCModule emits a minimal Core Wasm module importing qjs.memory,
// qjs.qjs_rt_dup_value, and qjs.qjs_rt_add, and exporting two JSAOTFunc
// functions ("add" and "nop") with signature (i32 i64 i64 i32 i32 i32) -> i64.
func buildPhase0PoCModule() []byte {
	const (
		tI32  byte = 0x7f
		tI64  byte = 0x7e
		tVoid byte = 0x40
	)

	// Type section:
	// 0: (i64) -> ()                     [qjs_rt_dup_value]
	// 1: (i32 i64 i64) -> (i64)          [qjs_rt_add]
	// 2: (i32 i64 i64 i32 i32 i32)->i64  [JSAOTFunc]
	typeSec := wasmVec(
		[]byte{0x60, 1, tI64, 0},
		[]byte{0x60, 3, tI32, tI64, tI64, 1, tI64},
		[]byte{0x60, 6, tI32, tI64, tI64, tI32, tI32, tI32, 1, tI64},
	)

	// Import section:
	// - "qjs" "memory" (mem min=1)
	// - "qjs" "qjs_rt_dup_value" (func type 0 -> func index 0)
	// - "qjs" "qjs_rt_add" (func type 1 -> func index 1)
	var imp0, imp1, imp2 []byte
	imp0 = append(wasmName("qjs"), wasmName("memory")...)
	imp0 = append(imp0, 0x02, 0x00, 0x01) // extern memory, limits {min: 1}
	imp1 = append(wasmName("qjs"), wasmName("qjs_rt_dup_value")...)
	imp1 = append(imp1, 0x00, 0x00) // extern func, type 0
	imp2 = append(wasmName("qjs"), wasmName("qjs_rt_add")...)
	imp2 = append(imp2, 0x00, 0x01) // extern func, type 1
	importSec := wasmVec(imp0, imp1, imp2)

	// Function section: 2 defined functions ("add"=func 2, "nop"=func 3), both type 2.
	funcSec := []byte{2, 2, 2}

	// Export section: "add" -> func 2, "nop" -> func 3.
	expAdd := append(wasmName("add"), 0x00, 0x02)
	expNop := append(wasmName("nop"), 0x00, 0x03)
	exportSec := wasmVec(expAdd, expNop)

	// Body of "add": 3 local i64s (6=a, 7=b, 8=sum).
	const jsUndefined = int64(3) << 32

	var addCode []byte
	addCode = append(addCode, 1, 3, tI64) // 1 local decl run: 3 × i64
	// if (argc >= 2)
	addCode = append(addCode,
		0x20, 3, // local.get argc
		0x41, 2, // i32.const 2
		0x4e,        // i32.ge_s
		0x04, tVoid, // if
		0x20, 4, // local.get argv
		0x29, 0x03, 0x00, // i64.load align=3 offset=0
		0x22, 6, // local.tee a
		0x20, 4, // local.get argv
		0x29, 0x03, 0x08, // i64.load align=3 offset=8
		0x22, 7, // local.tee b
		0x84,     // i64.or
		0x42, 32, // i64.const 32
		0x88,        // i64.shr_u
		0x50,        // i64.eqz (both JS_TAG_INT == 0)
		0x04, tVoid, // if
		0x20, 6, // local.get a
		0xa7,    // i32.wrap_i64
		0xac,    // i64.extend_i32_s
		0x20, 7, // local.get b
		0xa7,    // i32.wrap_i64
		0xac,    // i64.extend_i32_s
		0x7c,    // i64.add
		0x22, 8, // local.tee sum
		0x20, 8, // local.get sum
		0xa7,        // i32.wrap_i64
		0xac,        // i64.extend_i32_s
		0x51,        // i64.eq (fits in int32)
		0x04, tVoid, // if
		0x20, 8, // local.get sum
		0xa7, // i32.wrap_i64
		0xad, // i64.extend_i32_u (JS_TAG_INT == 0)
		0x0f, // return
		0x0b, // end if fits
		0x0b, // end if both int
		// slow path: dup borrowed a & b, call qjs_rt_add(ctx, a, b)
		0x20, 6, 0x10, 0, // call qjs_rt_dup_value(a)
		0x20, 7, 0x10, 0, // call qjs_rt_dup_value(b)
		0x20, 0, // local.get ctx
		0x20, 6, // local.get a
		0x20, 7, // local.get b
		0x10, 1, // call qjs_rt_add
		0x0f, // return
		0x0b, // end if argc >= 2
	)
	// argc < 2: a = (argc >= 1) ? dup(argv[0]) : JS_UNDEFINED
	addCode = append(addCode,
		0x20, 3, // local.get argc
		0x41, 1, // i32.const 1
		0x4e,       // i32.ge_s
		0x04, tI64, // if (result i64)
		0x20, 4, // local.get argv
		0x29, 0x03, 0x00, // i64.load align=3 offset=0
		0x22, 6, // local.tee a
		0x10, 0, // call qjs_rt_dup_value(a)
		0x20, 6, // local.get a
		0x05, // else
	)
	addCode = append(addCode, 0x42)
	addCode = appendSLEB64(addCode, jsUndefined)
	addCode = append(addCode,
		0x0b,    // end if
		0x21, 6, // local.set a
		0x20, 0, // local.get ctx
		0x20, 6, // local.get a
		0x42, // i64.const JS_UNDEFINED
	)
	addCode = appendSLEB64(addCode, jsUndefined)
	addCode = append(addCode,
		0x10, 1, // call qjs_rt_add
		0x0b, // end func
	)

	// Body of "nop": return JS_MKVAL(JS_TAG_INT, 0).
	nopCode := []byte{
		0,       // 0 local decls
		0x42, 0, // i64.const 0
		0x0b, // end func
	}

	codeSec := wasmVec(wasmSized(addCode), wasmSized(nopCode))

	var out []byte
	out = append(out, 0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00)
	out = wasmSection(out, 1, typeSec)
	out = wasmSection(out, 2, importSec)
	out = wasmSection(out, 3, funcSec)
	out = wasmSection(out, 7, exportSec)
	out = wasmSection(out, 10, codeSec)

	return out
}

// buildPhase0IndirectDriverModule emits a tiny benchmark driver module that
// imports qjs.__indirect_function_table and executes a tight loop of
// call_indirect (type JSAOTFunc) calls against the installed table slot.
func buildPhase0IndirectDriverModule() []byte {
	const (
		tI32  byte = 0x7f
		tI64  byte = 0x7e
		tVoid byte = 0x40
	)

	// Type 0: JSAOTFunc = (i32 i64 i64 i32 i32 i32) -> i64
	// Type 1: bench_indirect = (i32 i32) -> i64
	typeSec := wasmVec(
		[]byte{0x60, 6, tI32, tI64, tI64, tI32, tI32, tI32, 1, tI64},
		[]byte{0x60, 2, tI32, tI32, 1, tI64},
	)

	// Import "qjs" "__indirect_function_table" (table funcref min=1, no max).
	imp := append(wasmName("qjs"), wasmName(aotbridge.IndirectTableExport)...)
	imp = append(imp, 0x01, 0x70, 0x00, 0x01)
	importSec := wasmVec(imp)

	// 1 defined func (func 0) of type 1.
	funcSec := []byte{1, 1}
	exportSec := wasmVec(append(wasmName("bench_indirect"), 0x00, 0x00))

	// Params: 0=slot (i32), 1=iters (i32). Local: 2=acc (i64).
	body := []byte{
		1, 1, tI64, // 1 local i64 (acc = 0)
		0x02, tVoid, // block $done
		0x03, tVoid, // loop $L
		0x20, 1, // local.get iters
		0x45,    // i32.eqz
		0x0d, 1, // br_if $done
		// acc += call_indirect[type 0, table 0](0, 0, 0, 0, 0, 0, slot)
		0x20, 2, // local.get acc
		0x41, 0, // ctx=0
		0x42, 0, // func_obj=0
		0x42, 0, // this_val=0
		0x41, 0, // argc=0
		0x41, 0, // argv=0
		0x41, 0, // ic_data=0
		0x20, 0, // slot
		0x11, 0, 0, // call_indirect type=0 table=0
		0x7c,    // i64.add
		0x21, 2, // local.set acc
		// iters--
		0x20, 1,
		0x41, 1,
		0x6b,    // i32.sub
		0x21, 1, // local.set iters
		0x0c, 0, // br $L
		0x0b,    // end loop
		0x0b,    // end block
		0x20, 2, // local.get acc
		0x0b, // end func
	}

	codeSec := wasmVec(wasmSized(body))

	var out []byte
	out = append(out, 0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00)
	out = wasmSection(out, 1, typeSec)
	out = wasmSection(out, 2, importSec)
	out = wasmSection(out, 3, funcSec)
	out = wasmSection(out, 7, exportSec)
	out = wasmSection(out, 10, codeSec)

	return out
}

func TestAOTBridgePhase4TierUpDeclineAndEnsureModule(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	rt, err := qngg.New()
	require.NoError(t, err)
	defer rt.Close()

	host, err := aotbridge.HostFor(rt)
	require.NoError(t, err)

	// Default threshold is 0 (disabled).
	thr, err := host.Loader().TierUpThreshold()
	require.NoError(t, err)
	assert.Equal(t, uint16(0), thr)

	// Threshold 0xFFFF is clamped to 0xFFFE in C.
	noopHandler := func(_ []byte, existing []uint32) ([]uint32, []uint32) {
		return make([]uint32, len(existing)), make([]uint32, len(existing))
	}
	require.NoError(t, host.Loader().SetTierUp(0xFFFF, noopHandler))

	thr, err = host.Loader().TierUpThreshold()
	require.NoError(t, err)
	assert.Equal(t, uint16(0xFFFE), thr)

	// Define add with sentinel +1000000 in JS body: calls 1..4 run interpreted,
	// call 5 triggers env.jsHostTierUp, installs buildPhase0PoCModule().add
	// synchronously inside the host callback, and dispatches it immediately.
	v, err := rt.Eval(ctx, `
		function add(a, b) { return a + b + 1000000; }
		function declined(x) { return x * 3 + 1; }
	`, qngg.WithFilename("tierup.js"),
	)
	require.NoError(t, err)
	v.Free()

	var (
		tierUpCalls int
		tierUpMod   *wasmtime.Module
		tierUpSlots []uint32
		tierUpGen   uint64
	)

	defer func() {
		if tierUpMod != nil {
			tierUpMod.Close()
		}
	}()

	require.NoError(t, host.Loader().SetTierUp(5, func(bc []byte, existing []uint32) ([]uint32, []uint32) {
		tierUpCalls++
		if len(bc) == 0 || len(existing) == 0 {
			return nil, nil
		}

		mod, cerr := host.CompileModule(buildPhase0PoCModule())
		if cerr != nil {
			return nil, nil
		}

		inst, ierr := host.Instantiate(mod)
		if ierr != nil {
			mod.Close()

			return nil, nil
		}

		fn := inst.GetFunc(host.Store(), "add")
		if fn == nil {
			mod.Close()

			return nil, nil
		}

		slots, gen, serr := host.Table().InstallFuncs([]*wasmtime.Func{fn})
		if serr != nil {
			mod.Close()

			return nil, nil
		}

		tierUpMod = mod
		tierUpSlots = slots
		tierUpGen = gen

		out := make([]uint32, len(existing))
		out[0] = slots[0]

		return out, make([]uint32, len(existing))
	}))

	// Calls 1..4 stay on QuickJS interpreter (+1000000 sentinel).
	for i := 1; i <= 4; i++ {
		got, err := rt.EvalAs[int64](ctx, `add(20, 22)`, qngg.WithFilename("cold.js"))
		require.NoError(t, err)
		assert.Equal(t, int64(1_000_042), got, "call %d should remain interpreted", i)
		assert.Equal(t, 0, tierUpCalls)
	}

	// Call 5 hits threshold=5, compiles synchronously inside jsHostTierUp, and
	// runs compiled Wasm add immediately (returning 42 instead of 1000042).
	got5, err := rt.EvalAs[int64](ctx, `add(20, 22)`, qngg.WithFilename("hot5.js"))
	require.NoError(t, err)
	assert.Equal(t, int64(42), got5)
	assert.Equal(t, 1, tierUpCalls)
	require.Len(t, tierUpSlots, 1)

	active, err := host.Binder().ActiveCount()
	require.NoError(t, err)
	assert.Equal(t, 1, active)

	// Subsequent calls stay compiled without re-invoking jsHostTierUp.
	got6, err := rt.EvalAs[int64](ctx, `add(10, 5)`, qngg.WithFilename("hot6.js"))
	require.NoError(t, err)
	assert.Equal(t, int64(15), got6)
	assert.Equal(t, 1, tierUpCalls)

	// Test JS_UNINITIALIZED fallthrough: bind a Wasm JSAOTFunc returning
	// JS_UNINITIALIZED (0x00000004_00000000) to `declined` and verify QuickJS
	// seamlessly falls through to the interpreter.
	declineMod, err := host.CompileModule(buildPhase4DeclineModule())
	require.NoError(t, err)
	defer declineMod.Close()

	declineInst, err := host.Instantiate(declineMod)
	require.NoError(t, err)

	declineFn := declineInst.GetFunc(host.Store(), "decline")
	require.NotNil(t, declineFn)

	dSlots, dGen, err := host.Table().InstallFuncs([]*wasmtime.Func{declineFn})
	require.NoError(t, err)
	defer host.Table().FreeSlots(dSlots, dGen)

	declinedJS, err := rt.Get("declined")
	require.NoError(t, err)
	defer declinedJS.Free()

	require.NoError(t, host.Binder().BindValue(declinedJS, dSlots[0], 0))

	gotDeclined, err := rt.EvalAs[int64](ctx, `declined(7)`, qngg.WithFilename("decline.js"))
	require.NoError(t, err)
	assert.Equal(t, int64(22), gotDeclined)

	// Test EnsureModule companion linking (idempotent registration + cross-module call).
	compMod, err := host.CompileModule(buildCompanionModule())
	require.NoError(t, err)
	defer compMod.Close()

	require.NoError(t, host.Loader().EnsureModule("companion", compMod))
	require.NoError(t, host.Loader().EnsureModule("companion", compMod))

	callerMod, err := host.CompileModule(buildCompanionCallerModule())
	require.NoError(t, err)
	defer callerMod.Close()

	callerInst, err := host.Instantiate(callerMod)
	require.NoError(t, err)

	callFn := callerInst.GetFunc(host.Store(), "call_companion")
	require.NotNil(t, callFn)

	res, err := callFn.Call(host.Store(), int32(21))
	require.NoError(t, err)
	assert.Equal(t, int32(42), res)

	// Snapshot clears AOT slots and zeroes aot_tierup_threshold.
	snap, err := rt.Snapshot()
	require.NoError(t, err)
	require.NotNil(t, snap)

	thr, err = host.Loader().TierUpThreshold()
	require.NoError(t, err)
	assert.Equal(t, uint16(0), thr)

	active, err = host.Binder().ActiveCount()
	require.NoError(t, err)
	assert.Equal(t, 0, active)

	// After snapshot, add runs interpreted again.
	gotAfterSnap, err := rt.EvalAs[int64](ctx, `add(1, 2)`, qngg.WithFilename("after_snap.js"))
	require.NoError(t, err)
	assert.Equal(t, int64(1_000_003), gotAfterSnap)

	// FreeSlots with stale generation is a safe no-op.
	host.Table().FreeSlots(tierUpSlots, tierUpGen)
}

// buildPhase4DeclineModule emits a JSAOTFunc returning JS_UNINITIALIZED
// (tag 4 << 32) so JS_CallInternal falls through to the interpreter.
func buildPhase4DeclineModule() []byte {
	const (
		tI32 byte = 0x7f
		tI64 byte = 0x7e
	)

	typeSec := wasmVec([]byte{0x60, 6, tI32, tI64, tI64, tI32, tI32, tI32, 1, tI64})
	funcSec := []byte{1, 0}
	exportSec := wasmVec(append(wasmName("decline"), 0x00, 0x00))

	body := []byte{0, 0x42}
	body = appendSLEB64(body, int64(4)<<32)
	body = append(body, 0x0b)

	codeSec := wasmVec(wasmSized(body))

	var out []byte
	out = append(out, 0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00)
	out = wasmSection(out, 1, typeSec)
	out = wasmSection(out, 3, funcSec)
	out = wasmSection(out, 7, exportSec)
	out = wasmSection(out, 10, codeSec)

	return out
}

// buildCompanionModule exports "double": (i32) -> (i32).
func buildCompanionModule() []byte {
	const tI32 byte = 0x7f

	typeSec := wasmVec([]byte{0x60, 1, tI32, 1, tI32})
	funcSec := []byte{1, 0}
	exportSec := wasmVec(append(wasmName("double"), 0x00, 0x00))
	body := []byte{0, 0x20, 0, 0x20, 0, 0x6a, 0x0b} // local.get 0; local.get 0; i32.add
	codeSec := wasmVec(wasmSized(body))

	var out []byte
	out = append(out, 0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00)
	out = wasmSection(out, 1, typeSec)
	out = wasmSection(out, 3, funcSec)
	out = wasmSection(out, 7, exportSec)
	out = wasmSection(out, 10, codeSec)

	return out
}

// buildCompanionCallerModule imports "companion"."double" and exports "call_companion".
func buildCompanionCallerModule() []byte {
	const tI32 byte = 0x7f

	typeSec := wasmVec([]byte{0x60, 1, tI32, 1, tI32})
	imp := append(wasmName("companion"), wasmName("double")...)
	imp = append(imp, 0x00, 0x00)
	importSec := wasmVec(imp)
	funcSec := []byte{1, 0}
	exportSec := wasmVec(append(wasmName("call_companion"), 0x00, 0x01))
	body := []byte{0, 0x20, 0, 0x10, 0, 0x0b} // local.get 0; call 0
	codeSec := wasmVec(wasmSized(body))

	var out []byte
	out = append(out, 0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00)
	out = wasmSection(out, 1, typeSec)
	out = wasmSection(out, 2, importSec)
	out = wasmSection(out, 3, funcSec)
	out = wasmSection(out, 7, exportSec)
	out = wasmSection(out, 10, codeSec)

	return out
}

func wasmSection(dst []byte, id byte, payload []byte) []byte {
	dst = append(dst, id)
	dst = appendULEB(dst, uint64(len(payload)))

	return append(dst, payload...)
}

func wasmVec(items ...[]byte) []byte {
	out := appendULEB(nil, uint64(len(items)))
	for _, it := range items {
		out = append(out, it...)
	}

	return out
}

func wasmSized(b []byte) []byte {
	out := appendULEB(nil, uint64(len(b)))

	return append(out, b...)
}

func wasmName(s string) []byte {
	out := appendULEB(nil, uint64(len(s)))

	return append(out, s...)
}

func appendULEB(dst []byte, v uint64) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if v == 0 {
			return append(dst, b)
		}
		dst = append(dst, b|0x80)
	}
}

func appendSLEB64(dst []byte, v int64) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if (v == 0 && b&0x40 == 0) || (v == -1 && b&0x40 != 0) {
			return append(dst, b)
		}
		dst = append(dst, b|0x80)
	}
}
