package baseline

import (
	"testing"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func validateBaselineWasm(t *testing.T, wasm []byte) {
	t.Helper()

	require.NoError(t, wasmtime.LoadError())

	eng := wasmtime.NewEngine()
	defer eng.Close()

	mod, err := wasmtime.NewModule(eng, wasm)
	require.NoError(t, err, "emitted baseline Wasm must validate under Wasmtime")
	mod.Close()
}

func TestUnifiedInlineGetLengthValidatesWithAndWithoutStrLenABI(t *testing.T) {
	t.Parallel()

	// Callee: function lenOf(x) { return x.length; }
	callee := &qjsbc.Func{
		Kind:     qjsbc.FuncNormal,
		ArgCount: 1,
		VarCount: 0,
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpGetArg, A: 0, PC: 0},
			{Op: qjsbc.OpGetLength, PC: 1},
			{Op: qjsbc.OpReturn, PC: 2},
		},
	}

	// Caller: function run(x) { return lenOf(x); }
	caller := &qjsbc.Func{
		Kind:     qjsbc.FuncNormal,
		ArgCount: 1,
		VarCount: 0,
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpGetVar, Atom: 10, PC: 0},
			{Op: qjsbc.OpGetArg, A: 0, PC: 5},
			{Op: qjsbc.OpCall, A: 1, PC: 6},
			{Op: qjsbc.OpReturn, PC: 9},
		},
	}

	spec := &SpecFeedback{
		Inlines: map[int][]SpecInlineTarget{
			2: {{
				Kind:          InlineGlobalFunc,
				CallInstIdx:   2,
				LookupInstIdx: 0,
				ShapeID:       55,
				SlotOffset:    16,
				ProtoEpoch:    3,
				ExpectedFunc:  ObjectTagThreshold | 0x4000,
				CalleeBC:      0x5000,
				Callee:        callee,
			}},
		},
		ProtoEpoch: 3,
	}

	t.Run("with primitive string length ABI", func(t *testing.T) {
		t.Parallel()

		abi := DefaultABI()
		require.NotZero(t, abi.StrLenMask)

		out, err := CompileSpeculative(caller, abi, Options{
			EnableArrayFastPath: true,
			EnableICFastPath:    true,
		}, spec)
		require.NoError(t, err)
		assert.Equal(t, 1, out.InlinedSites)
		validateBaselineWasm(t, out.Wasm)
	})

	t.Run("without primitive string length ABI", func(t *testing.T) {
		t.Parallel()

		abi := DefaultABI()
		abi.StrLenMask = 0

		out, err := CompileSpeculative(caller, abi, Options{
			EnableArrayFastPath: true,
			EnableICFastPath:    true,
		}, spec)
		require.NoError(t, err)
		assert.Equal(t, 1, out.InlinedSites)
		validateBaselineWasm(t, out.Wasm)
	})
}

func TestUnifiedInlineInstanceofAndEqCmpValidate(t *testing.T) {
	t.Parallel()

	// Callee: function check(x, ctor, a, b) { return (x instanceof ctor) ? (a === b) : (a != b); }
	callee := &qjsbc.Func{
		Kind:     qjsbc.FuncNormal,
		ArgCount: 4,
		VarCount: 0,
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpGetArg, A: 0, PC: 0},
			{Op: qjsbc.OpGetArg, A: 1, PC: 1},
			{Op: qjsbc.OpInstanceof, PC: 2},
			{Op: qjsbc.OpIfFalse, Target: 8, PC: 3},
			{Op: qjsbc.OpGetArg, A: 2, PC: 8},
			{Op: qjsbc.OpGetArg, A: 3, PC: 9},
			{Op: qjsbc.OpStrictEq, PC: 10},
			{Op: qjsbc.OpReturn, PC: 11},
			{Op: qjsbc.OpGetArg, A: 2, PC: 12},
			{Op: qjsbc.OpGetArg, A: 3, PC: 13},
			{Op: qjsbc.OpNeq, PC: 14},
			{Op: qjsbc.OpReturn, PC: 15},
		},
	}

	caller := &qjsbc.Func{
		Kind:     qjsbc.FuncNormal,
		ArgCount: 4,
		VarCount: 0,
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpGetVar, Atom: 12, PC: 0},
			{Op: qjsbc.OpGetArg, A: 0, PC: 5},
			{Op: qjsbc.OpGetArg, A: 1, PC: 6},
			{Op: qjsbc.OpGetArg, A: 2, PC: 7},
			{Op: qjsbc.OpGetArg, A: 3, PC: 8},
			{Op: qjsbc.OpCall, A: 4, PC: 9},
			{Op: qjsbc.OpReturn, PC: 12},
		},
	}

	spec := &SpecFeedback{
		Inlines: map[int][]SpecInlineTarget{
			5: {{
				Kind:          InlineGlobalFunc,
				CallInstIdx:   5,
				LookupInstIdx: 0,
				ShapeID:       77,
				SlotOffset:    32,
				ProtoEpoch:    4,
				ExpectedFunc:  ObjectTagThreshold | 0x4100,
				CalleeBC:      0x5100,
				Callee:        callee,
				CalleeFeedback: &SpecFeedback{
					Fields: map[int]SpecFieldFeedback{
						0: {ShapeID: 88, SlotOffset: 16, ProtoEpoch: 4},
					},
					ProtoEpoch: 4,
				},
			}},
		},
		ProtoEpoch: 4,
	}

	out, err := CompileSpeculative(caller, DefaultABI(), Options{
		EnableArrayFastPath: true,
		EnableICFastPath:    true,
	}, spec)
	require.NoError(t, err)
	assert.Equal(t, 1, out.InlinedSites)
	validateBaselineWasm(t, out.Wasm)
}

func TestUnifiedInlineRelCmpValidate(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		op   qjsbc.Op
	}{
		{"lt", qjsbc.OpLt},
		{"lte", qjsbc.OpLte},
		{"gt", qjsbc.OpGt},
		{"gte", qjsbc.OpGte},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			callee := &qjsbc.Func{
				Kind:     qjsbc.FuncNormal,
				ArgCount: 2,
				VarCount: 0,
				Insts: []qjsbc.Inst{
					{Op: qjsbc.OpGetArg, A: 0, PC: 0},
					{Op: qjsbc.OpGetArg, A: 1, PC: 1},
					{Op: tc.op, PC: 2},
					{Op: qjsbc.OpReturn, PC: 3},
				},
			}

			caller := &qjsbc.Func{
				Kind:     qjsbc.FuncNormal,
				ArgCount: 2,
				VarCount: 0,
				Insts: []qjsbc.Inst{
					{Op: qjsbc.OpGetVar, Atom: 15, PC: 0},
					{Op: qjsbc.OpGetArg, A: 0, PC: 5},
					{Op: qjsbc.OpGetArg, A: 1, PC: 6},
					{Op: qjsbc.OpCall, A: 2, PC: 7},
					{Op: qjsbc.OpReturn, PC: 10},
				},
			}

			out, err := CompileSpeculative(caller, DefaultABI(), Options{
				EnableArrayFastPath: true,
				EnableICFastPath:    true,
			}, &SpecFeedback{
				Inlines: map[int][]SpecInlineTarget{
					3: {{
						Kind:          InlineGlobalFunc,
						CallInstIdx:   3,
						LookupInstIdx: 0,
						ShapeID:       91,
						SlotOffset:    0,
						ProtoEpoch:    2,
						ExpectedFunc:  ObjectTagThreshold | 0x4200,
						CalleeBC:      0x5200,
						Callee:        callee,
					}},
				},
				ProtoEpoch: 2,
			})
			require.NoError(t, err)
			assert.Equal(t, 1, out.InlinedSites)
			validateBaselineWasm(t, out.Wasm)
		})
	}
}
