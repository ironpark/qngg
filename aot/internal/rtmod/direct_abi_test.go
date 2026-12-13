package rtmod

import (
	"testing"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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
}
