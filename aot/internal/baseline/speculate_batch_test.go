package baseline

import (
	"testing"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmmod"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCompileSpeculativeBatchMultiFuncAndDirectCall(t *testing.T) {
	t.Parallel()

	// Callee has a loop (cyclic CFG -> not inline-eligible), so caller must
	// lower the monomorphic call to an intra-batch direct Wasm `call`.
	callee := &qjsbc.Func{
		Kind:     qjsbc.FuncNormal,
		ArgCount: 1,
		VarCount: 1,
		Strict:   true,
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpPushI32, A: 0, PC: 0},
			{Op: qjsbc.OpPutLoc, A: 0, PC: 5},
			{Op: qjsbc.OpGetLoc, A: 0, PC: 7},
			{Op: qjsbc.OpGetArg, A: 0, PC: 9},
			{Op: qjsbc.OpLt, PC: 11},
			{Op: qjsbc.OpIfFalse, Target: 8, PC: 12},
			{Op: qjsbc.OpIncLoc, A: 0, PC: 17},
			{Op: qjsbc.OpGoto, Target: 2, PC: 20},
			{Op: qjsbc.OpGetLoc, A: 0, PC: 25},
			{Op: qjsbc.OpReturn, PC: 27},
		},
	}

	// Caller invokes global `callee(arg0)` and returns the result.
	caller := &qjsbc.Func{
		Kind:     qjsbc.FuncNormal,
		ArgCount: 1,
		VarCount: 0,
		Strict:   true,
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpGetVar, Atom: 40, PC: 0},
			{Op: qjsbc.OpGetArg, A: 0, PC: 5},
			{Op: qjsbc.OpCall, A: 1, PC: 7},
			{Op: qjsbc.OpReturn, PC: 10},
		},
	}

	// Self-recursive function: `if (arg0 <= 0) return 0; return self(arg0 - 1);`
	selfRec := &qjsbc.Func{
		Kind:     qjsbc.FuncNormal,
		ArgCount: 1,
		VarCount: 0,
		Strict:   true,
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpGetArg, A: 0, PC: 0},
			{Op: qjsbc.OpPushI32, A: 0, PC: 2},
			{Op: qjsbc.OpLte, PC: 7},
			{Op: qjsbc.OpIfFalse, Target: 6, PC: 8},
			{Op: qjsbc.OpPushI32, A: 0, PC: 13},
			{Op: qjsbc.OpReturn, PC: 17},
			{Op: qjsbc.OpGetVar, Atom: 41, PC: 18},
			{Op: qjsbc.OpGetArg, A: 0, PC: 23},
			{Op: qjsbc.OpPushI32, A: 1, PC: 25},
			{Op: qjsbc.OpSub, PC: 30},
			{Op: qjsbc.OpCall, A: 1, PC: 31},
			{Op: qjsbc.OpReturn, PC: 34},
		},
	}

	const (
		callerBC  uint32 = 0x1000
		calleeBC  uint32 = 0x2000
		selfRecBC uint32 = 0x3000
	)

	callerSM, err := InspectFuncSites(caller)
	require.NoError(t, err)
	require.Len(t, callerSM.Sites, 1)

	selfSM, err := InspectFuncSites(selfRec)
	require.NoError(t, err)
	require.Len(t, selfSM.Sites, 1)

	opt := Options{
		EnableArrayFastPath: true,
		EnableICFastPath:    true,
	}

	out, err := CompileSpeculativeBatch([]SpecBatchItem{
		{
			BC:        callerBC,
			Tier1Slot: 101,
			Func:      caller,
			Opt:       opt,
			Feedback: &SpecFeedback{
				ProtoEpoch: 5,
				DirectCalls: map[int]SpecDirectCallTarget{
					callerSM.Sites[0].CallInstIdx: {
						CallInstIdx:  callerSM.Sites[0].CallInstIdx,
						ExpectedFunc: rtabi.ObjectTagThreshold | 0x4000,
						CalleeBC:     calleeBC,
						Tier1Slot:    102,
						ProtoEpoch:   5,
					},
				},
			},
		},
		{
			BC:        calleeBC,
			Tier1Slot: 102,
			Func:      callee,
			Opt:       opt,
		},
		{
			BC:        selfRecBC,
			Tier1Slot: 103,
			Func:      selfRec,
			Opt:       opt,
			Feedback: &SpecFeedback{
				ProtoEpoch: 5,
				DirectCalls: map[int]SpecDirectCallTarget{
					selfSM.Sites[0].CallInstIdx: {
						CallInstIdx:  selfSM.Sites[0].CallInstIdx,
						ExpectedFunc: rtabi.ObjectTagThreshold | 0x5000,
						CalleeBC:     selfRecBC,
						Tier1Slot:    103,
						ProtoEpoch:   5,
					},
				},
			},
		},
	}, rtabi.DefaultABI())
	require.NoError(t, err)
	require.NotNil(t, out)
	require.Len(t, out.Items, 3)
	require.Len(t, out.Funcs, 3)
	assert.NotEmpty(t, out.Wasm)

	assert.Equal(t, "f0", out.Items[0].ExportName)
	assert.Equal(t, 1, out.Items[0].DirectBatchCalls)
	assert.Equal(t, []uint32{calleeBC}, out.Items[0].InlinedCalleeBCs)

	assert.Equal(t, "f1", out.Items[1].ExportName)
	assert.Equal(t, 0, out.Items[1].DirectBatchCalls)

	assert.Equal(t, "f2", out.Items[2].ExportName)
	assert.Equal(t, 1, out.Items[2].DirectBatchCalls)
	assert.Equal(t, []uint32{selfRecBC}, out.Items[2].InlinedCalleeBCs)
}

func TestCompileSpeculativeBatchSkipsUnsupportedAndEmpty(t *testing.T) {
	t.Parallel()

	emptyOut, err := CompileSpeculativeBatch(nil, rtabi.DefaultABI())
	require.NoError(t, err)
	assert.Empty(t, emptyOut.Wasm)
	assert.Empty(t, emptyOut.Items)

	validFn := &qjsbc.Func{
		Kind: qjsbc.FuncNormal,
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpPushI32, A: 42, PC: 0},
			{Op: qjsbc.OpReturn, PC: 5},
		},
	}
	unsupportedFn := &qjsbc.Func{
		Kind: qjsbc.FuncGenerator,
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpReturnUndef, PC: 0},
		},
	}

	out, err := CompileSpeculativeBatch([]SpecBatchItem{
		{BC: 0x100, Tier1Slot: 10, Func: nil},
		{BC: 0x200, Tier1Slot: 11, Func: unsupportedFn},
		// A late emission failure must drop the O2 member and rebuild
		// indices, even though baseline could compile the same function.
		{BC: 0x400, Tier1Slot: 13, Func: validFn, AltOnly: true,
			Alt: func(*wasmmod.Module, string, *BatchCalls) (wasmmod.Func, bool) {
				return wasmmod.Func{}, false
			}},
		{BC: 0x300, Tier1Slot: 12, Func: validFn},
	}, rtabi.DefaultABI())
	require.NoError(t, err)
	require.Len(t, out.Items, 1)
	assert.Equal(t, 3, out.Items[0].ItemIndex)
	assert.Equal(t, "f0", out.Items[0].ExportName)
	assert.NotEmpty(t, out.Wasm)
}
