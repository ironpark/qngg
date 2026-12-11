package baseline

import (
	"sync"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/internal/wasmengine"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	initWasmtimeOnce sync.Once
	initWasmtimeErr  error
)

func validateWasmModule(t *testing.T, wasmBytes []byte) {
	t.Helper()
	require.NotEmpty(t, wasmBytes)

	initWasmtimeOnce.Do(func() {
		rt, err := qngg.New()
		if err != nil {
			initWasmtimeErr = err

			return
		}

		rt.Close()
	})
	require.NoError(t, initWasmtimeErr)

	engine := wasmengine.NewEngine()
	defer engine.Close()

	mod, err := wasmtime.NewModule(engine, wasmBytes)
	require.NoError(t, err, "generated Wasm must pass Wasmtime/Cranelift validation")
	mod.Close()
}

func TestAnalyzeFastABIEligibility(t *testing.T) {
	t.Parallel()

	abi := rtabi.DefaultABI()

	t.Run("eligible leaf no-throw", func(t *testing.T) {
		t.Parallel()

		fn := &qjsbc.Func{
			Kind:     qjsbc.FuncNormal,
			ArgCount: 2,
			Strict:   true,
			Insts: []qjsbc.Inst{
				{Op: qjsbc.OpGetArg, A: 0, PC: 0},
				{Op: qjsbc.OpReturn, PC: 2},
			},
		}
		cfg, err := buildCFG(fn)
		require.NoError(t, err)

		spec := analyzeFastABI(cfg, &abi, 0x2000)
		assert.True(t, spec.eligible)
		assert.Equal(t, 2, spec.argCount)
		assert.True(t, spec.isLeaf)
		assert.False(t, spec.canThrow)
		assert.False(t, spec.usesIC)
		assert.Equal(t, uint32(5), spec.paramCount)
	})

	t.Run("eligible leaf with IC and throwable op", func(t *testing.T) {
		t.Parallel()

		fn := &qjsbc.Func{
			Kind:     qjsbc.FuncNormal,
			ArgCount: 1,
			Strict:   true,
			Insts: []qjsbc.Inst{
				{Op: qjsbc.OpPushThis, PC: 0},
				{Op: qjsbc.OpGetField, Atom: 50, PC: 1},
				{Op: qjsbc.OpGetArg, A: 0, PC: 6},
				{Op: qjsbc.OpAdd, PC: 8},
				{Op: qjsbc.OpReturn, PC: 9},
			},
		}
		cfg, err := buildCFG(fn)
		require.NoError(t, err)

		spec := analyzeFastABI(cfg, &abi, 0x2000)
		assert.True(t, spec.eligible)
		assert.True(t, spec.isLeaf)
		assert.True(t, spec.canThrow)
		assert.True(t, spec.usesIC)
		assert.False(t, spec.icInParam5)
		assert.Equal(t, uint32(4), spec.paramCount)
	})

	t.Run("eligible with ThisFunc and ClosureVars", func(t *testing.T) {
		t.Parallel()

		fn := &qjsbc.Func{
			Kind:        qjsbc.FuncNormal,
			ArgCount:    1,
			Strict:      true,
			ClosureVars: []qjsbc.ClosureVar{{Name: 50}},
			Insts: []qjsbc.Inst{
				{Op: qjsbc.OpSpecialObject, A: rtabi.SpecialObjectThisFunc, PC: 0},
				{Op: qjsbc.OpGetArg, A: 0, PC: 2},
				{Op: qjsbc.OpCall, A: 1, PC: 4},
				{Op: qjsbc.OpReturn, PC: 7},
			},
		}
		cfg, err := buildCFG(fn)
		require.NoError(t, err)

		spec := analyzeFastABI(cfg, &abi, 0)
		assert.True(t, spec.eligible)
		assert.False(t, spec.isLeaf)
		assert.True(t, spec.canThrow)
	})

	t.Run("ineligible cases", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name string
			fn   *qjsbc.Func
		}{
			{
				name: "too_many_args",
				fn: &qjsbc.Func{
					Kind:     qjsbc.FuncNormal,
					ArgCount: maxFastABIArgs + 1,
					Insts:    []qjsbc.Inst{{Op: qjsbc.OpReturnUndef, PC: 0}},
				},
			},
			{
				name: "captured_var_refs",
				fn: &qjsbc.Func{
					Kind:        qjsbc.FuncNormal,
					ArgCount:    1,
					VarRefCount: 1,
					Insts:       []qjsbc.Inst{{Op: qjsbc.OpReturnUndef, PC: 0}},
				},
			},
			{
				name: "rest_param",
				fn: &qjsbc.Func{
					Kind:     qjsbc.FuncNormal,
					ArgCount: 1,
					Insts: []qjsbc.Inst{
						{Op: qjsbc.OpRest, A: 0, PC: 0},
						{Op: qjsbc.OpReturn, PC: 3},
					},
				},
			},
			{
				name: "arguments_object",
				fn: &qjsbc.Func{
					Kind:     qjsbc.FuncNormal,
					ArgCount: 1,
					Insts: []qjsbc.Inst{
						{Op: qjsbc.OpSpecialObject, A: rtabi.SpecialObjectArguments, PC: 0},
						{Op: qjsbc.OpReturn, PC: 2},
					},
				},
			},
			{
				name: "new_target_special_object",
				fn: &qjsbc.Func{
					Kind:     qjsbc.FuncNormal,
					ArgCount: 0,
					Insts: []qjsbc.Inst{
						{Op: qjsbc.OpSpecialObject, A: rtabi.SpecialObjectNewTarget, PC: 0},
						{Op: qjsbc.OpReturn, PC: 2},
					},
				},
			},
			{
				name: "check_ctor",
				fn: &qjsbc.Func{
					Kind:     qjsbc.FuncNormal,
					ArgCount: 0,
					Insts: []qjsbc.Inst{
						{Op: qjsbc.OpCheckCtor, PC: 0},
						{Op: qjsbc.OpReturnUndef, PC: 1},
					},
				},
			},
			{
				name: "fclosure",
				fn: &qjsbc.Func{
					Kind:     qjsbc.FuncNormal,
					ArgCount: 0,
					CPool:    []qjsbc.Const{{Kind: qjsbc.ConstFunc}},
					Insts: []qjsbc.Inst{
						{Op: qjsbc.OpFclosure, A: 0, PC: 0},
						{Op: qjsbc.OpReturn, PC: 5},
					},
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				cfg, err := buildCFG(tc.fn)
				require.NoError(t, err)

				spec := analyzeFastABI(cfg, &abi, 0x2000)
				assert.False(t, spec.eligible)
			})
		}
	})
}

func TestFastABIParamLayoutAndWasmValidation(t *testing.T) {
	t.Parallel()

	abi := rtabi.DefaultABI()
	opt := Options{
		EnableArrayFastPath: true,
		EnableICFastPath:    true,
	}

	for argCount := 0; argCount <= maxFastABIArgs; argCount++ {
		for _, withIC := range []bool{false, true} {
			// Build a callee with `argCount` params, optional IC site, and a
			// loop so it is not inlined and lowers via intra-batch fast ABI.
			insts := []qjsbc.Inst{
				{Op: qjsbc.OpPushI32, A: 0, PC: 0},
				{Op: qjsbc.OpPutLoc, A: 0, PC: 5},
			}
			pc := 7

			if withIC {
				insts = append(insts,
					qjsbc.Inst{Op: qjsbc.OpPushThis, PC: pc},
					qjsbc.Inst{Op: qjsbc.OpGetField, Atom: 50, PC: pc + 1},
					qjsbc.Inst{Op: qjsbc.OpDrop, PC: pc + 6},
				)
				pc += 7
			}

			for a := range argCount {
				insts = append(insts,
					qjsbc.Inst{Op: qjsbc.OpGetLoc, A: 0, PC: pc},
					qjsbc.Inst{Op: qjsbc.OpGetArg, A: int32(a), PC: pc + 2},
					qjsbc.Inst{Op: qjsbc.OpAdd, PC: pc + 4},
					qjsbc.Inst{Op: qjsbc.OpPutLoc, A: 0, PC: pc + 5},
				)
				pc += 7
			}

			// Loop backedge so callee is non-inlineable.
			loopHead := len(insts)
			insts = append(insts,
				qjsbc.Inst{Op: qjsbc.OpGetLoc, A: 0, PC: pc},
				qjsbc.Inst{Op: qjsbc.OpPushI32, A: 0, PC: pc + 2},
				qjsbc.Inst{Op: qjsbc.OpLt, PC: pc + 7},
				qjsbc.Inst{Op: qjsbc.OpIfFalse, Target: loopHead + 6, PC: pc + 8},
				qjsbc.Inst{Op: qjsbc.OpIncLoc, A: 0, PC: pc + 13},
				qjsbc.Inst{Op: qjsbc.OpGoto, Target: loopHead, PC: pc + 16},
				qjsbc.Inst{Op: qjsbc.OpGetLoc, A: 0, PC: pc + 21},
				qjsbc.Inst{Op: qjsbc.OpReturn, PC: pc + 23},
			)

			callee := &qjsbc.Func{
				Kind:     qjsbc.FuncNormal,
				ArgCount: argCount,
				VarCount: 1,
				Strict:   true,
				Insts:    insts,
			}

			// Test exact, missing (if argCount > 0), and extra argument call sites.
			callArities := []int{argCount, argCount + 2}
			if argCount > 0 {
				callArities = append(callArities, argCount-1)
			}

			for _, callArgc := range callArities {
				callerInsts := []qjsbc.Inst{
					{Op: qjsbc.OpGetVar, Atom: 40, PC: 0},
				}
				cpc := 5
				for j := range callArgc {
					callerInsts = append(callerInsts, qjsbc.Inst{Op: qjsbc.OpPushI32, A: int32(j + 1), PC: cpc})
					cpc += 5
				}

				callInstIdx := len(callerInsts)
				callerInsts = append(callerInsts,
					qjsbc.Inst{Op: qjsbc.OpCall, A: int32(callArgc), PC: cpc},
					qjsbc.Inst{Op: qjsbc.OpReturn, PC: cpc + 3},
				)

				caller := &qjsbc.Func{
					Kind:     qjsbc.FuncNormal,
					ArgCount: 0,
					Strict:   true,
					Insts:    callerInsts,
				}

				out, err := CompileSpeculativeBatch([]SpecBatchItem{
					{
						BC:        0x1000,
						Tier1Slot: 101,
						Func:      caller,
						Opt:       opt,
						Feedback: &SpecFeedback{
							ProtoEpoch: 3,
							DirectCalls: map[int]SpecDirectCallTarget{
								callInstIdx: {
									CallInstIdx:  callInstIdx,
									ExpectedFunc: rtabi.ObjectTagThreshold | 0x4000,
									CalleeBC:     0x2000,
									Tier1Slot:    102,
									ProtoEpoch:   3,
								},
							},
						},
					},
					{
						BC:        0x2000,
						Tier1Slot: 102,
						Func:      callee,
						Opt:       opt,
					},
				}, abi)
				require.NoError(t, err, "argCount=%d withIC=%v callArgc=%d", argCount, withIC, callArgc)
				require.Len(t, out.Items, 2)
				assert.Equal(t, 1, out.Items[0].DirectBatchCalls)
				validateWasmModule(t, out.Wasm)
			}
		}
	}
}

func TestCompileTier1SelfRecursionFastABIValidation(t *testing.T) {
	t.Parallel()

	abi := rtabi.DefaultABI()

	// Named function expression self-recursion with icCount == 0.
	nfeSelf := &qjsbc.Func{
		Kind:     qjsbc.FuncNormal,
		ArgCount: 1,
		Strict:   true,
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpGetArg, A: 0, PC: 0},
			{Op: qjsbc.OpPushI32, A: 1, PC: 2},
			{Op: qjsbc.OpLte, PC: 7},
			{Op: qjsbc.OpIfFalse, Target: 6, PC: 8},
			{Op: qjsbc.OpGetArg, A: 0, PC: 13},
			{Op: qjsbc.OpReturn, PC: 15},
			{Op: qjsbc.OpSpecialObject, A: rtabi.SpecialObjectThisFunc, PC: 16},
			{Op: qjsbc.OpGetArg, A: 0, PC: 18},
			{Op: qjsbc.OpPushI32, A: 1, PC: 20},
			{Op: qjsbc.OpSub, PC: 25},
			{Op: qjsbc.OpCall, A: 1, PC: 26},
			{Op: qjsbc.OpReturn, PC: 29},
		},
	}

	file := &qjsbc.File{}
	// Compile directly via compileFuncTier1 to exercise Tier 1 fast-ABI self-call.
	cfg, err := buildCFG(nfeSelf)
	require.NoError(t, err)
	require.Equal(t, 0, cfg.icCount)

	for _, enableSpec := range []bool{false, true} {
		mod := &wasmModule{}
		lazyCache := &lazyFrameHelperCache{}
		opt := Options{
			EnableArrayFastPath: true,
			EnableICFastPath:    true,
			EnableSpeculate:     enableSpec,
		}

		wf, err := compileFuncTier1(mod, cfg, &abi, opt, "f0", lazyCache)
		require.NoError(t, err)
		mod.Funcs = append(mod.Funcs, wf)

		// Both modes should emit the Tier 1 fast-ABI self-recursion helper when icCount == 0.
		assert.NotEmpty(t, mod.ExtraHelpers)

		wasmBytes, _, _ := mod.Encode()
		validateWasmModule(t, wasmBytes)
	}

	_ = file
}

func TestPackedStackFrameLayoutCheck(t *testing.T) {
	t.Parallel()

	abi := rtabi.DefaultABI()
	assert.True(t, abi.HasPackedStackFrameLayout())

	// Overlapping or misaligned offsets must cleanly decline packed layout.
	badSize := abi
	badSize.SizeofStackFrame = 44
	assert.False(t, badSize.HasPackedStackFrameLayout())

	badOverlap := abi
	badOverlap.OffStackFrameArgBuf = badOverlap.OffStackFramePrevFrame
	assert.False(t, badOverlap.HasPackedStackFrameLayout())

	// Non-packed fallback must still produce valid Wasm.
	fn := &qjsbc.Func{
		Kind:     qjsbc.FuncNormal,
		ArgCount: 1,
		Strict:   true,
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpGetVar, Atom: 40, PC: 0},
			{Op: qjsbc.OpGetArg, A: 0, PC: 5},
			{Op: qjsbc.OpCall, A: 1, PC: 7},
			{Op: qjsbc.OpReturn, PC: 10},
		},
	}
	cfg, err := buildCFG(fn)
	require.NoError(t, err)

	mod := &wasmModule{}
	badLayout := abi
	badLayout.OffStackFrameCurFunc = 4 // misaligned -> forces fallback loop
	wf, err := compileFuncTier1(mod, cfg, &badLayout, Options{EnableICFastPath: true}, "f0", &lazyFrameHelperCache{})
	require.NoError(t, err)
	mod.Funcs = append(mod.Funcs, wf)
	wasmBytes, _, _ := mod.Encode()
	validateWasmModule(t, wasmBytes)
}
