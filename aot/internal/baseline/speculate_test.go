package baseline

import (
	"testing"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAnalyzePurePrefixAndSpecFieldTypes(t *testing.T) {
	t.Parallel()

	// Pure prefix: get_arg 0, get_field (ic 0), get_arg 0, get_field (ic 1), add, return.
	// Post-side-effect: put_var followed by get_arg 0, get_field (ic 2) must NOT be speculatively unboxed.
	fn := &qjsbc.Func{
		Kind:     qjsbc.FuncNormal,
		ArgCount: 1,
		VarCount: 0,
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpGetArg, A: 0, PC: 0},
			{Op: qjsbc.OpGetField, Atom: 10, PC: 2},
			{Op: qjsbc.OpGetArg, A: 0, PC: 7},
			{Op: qjsbc.OpGetField, Atom: 11, PC: 9},
			{Op: qjsbc.OpAdd, PC: 14},
			{Op: qjsbc.OpPutVar, Atom: 12, PC: 15},
			{Op: qjsbc.OpGetArg, A: 0, PC: 20},
			{Op: qjsbc.OpGetField, Atom: 13, PC: 22},
			{Op: qjsbc.OpReturn, PC: 27},
		},
	}

	cfg, err := buildCFG(fn)
	require.NoError(t, err)

	pure := analyzePurePrefix(cfg)
	require.Len(t, pure, len(cfg.insts))
	assert.True(t, pure[1], "first GetField is in pure prefix")
	assert.True(t, pure[3], "second GetField is in pure prefix")
	assert.False(t, pure[7], "GetField after PutVar must not be in pure prefix")

	ic0 := cfg.insts[1].icIndex
	ic1 := cfg.insts[3].icIndex
	ic2 := cfg.insts[7].icIndex
	require.GreaterOrEqual(t, ic0, 0)
	require.GreaterOrEqual(t, ic1, 0)
	require.GreaterOrEqual(t, ic2, 0)

	fb := &SpecFeedback{
		Fields: map[int]SpecFieldFeedback{
			ic0: {ShapeID: 100, SlotOffset: 0, ValHint: rtabi.ValHintInt},
			ic1: {ShapeID: 100, SlotOffset: 8, ValHint: rtabi.ValHintFloat64},
			ic2: {ShapeID: 100, SlotOffset: 16, ValHint: rtabi.ValHintInt},
		},
	}

	types, count := computeSpecFieldTypes(cfg, pure, fb)
	assert.Equal(t, 2, count)
	assert.Equal(t, vtInt32, types[1])
	assert.Equal(t, vtNum, types[3])
	assert.Equal(t, vtBot, types[7])
}

func TestInspectFuncSitesAndSpecInlineValidation(t *testing.T) {
	t.Parallel()

	// Sloppy-mode callee: `this.x = this.x | 4;` -> push_this, put_loc 0, get_loc 0, get_loc 0, get_field, push_i32 4, or, put_field, return_undef.
	callee := &qjsbc.Func{
		Kind:     qjsbc.FuncNormal,
		ArgCount: 0,
		VarCount: 1,
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpPushThis, PC: 0},
			{Op: qjsbc.OpPutLoc, A: 0, PC: 1},
			{Op: qjsbc.OpGetLoc, A: 0, PC: 3},
			{Op: qjsbc.OpGetLoc, A: 0, PC: 5},
			{Op: qjsbc.OpGetField, Atom: 20, PC: 7},
			{Op: qjsbc.OpPushI32, A: 4, PC: 12},
			{Op: qjsbc.OpOr, PC: 17},
			{Op: qjsbc.OpPutField, Atom: 20, PC: 18},
			{Op: qjsbc.OpReturnUndef, PC: 23},
		},
	}

	calleeSM, err := InspectFuncSites(callee)
	require.NoError(t, err)
	require.Equal(t, 2, calleeSM.ICCount)

	calleeFB := &SpecFeedback{
		Fields: map[int]SpecFieldFeedback{
			0: {ShapeID: 42, SlotOffset: 0, ValHint: rtabi.ValHintInt},
			1: {ShapeID: 42, SlotOffset: 0},
		},
		ProtoEpoch: 7,
	}

	// Caller: `arg0.mark(); return arg0;`
	caller := &qjsbc.Func{
		Kind:     qjsbc.FuncNormal,
		ArgCount: 1,
		VarCount: 0,
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpGetArg, A: 0, PC: 0},
			{Op: qjsbc.OpGetField2, Atom: 21, PC: 2},
			{Op: qjsbc.OpCallMethod, A: 0, PC: 7},
			{Op: qjsbc.OpDrop, PC: 10},
			{Op: qjsbc.OpGetArg, A: 0, PC: 11},
			{Op: qjsbc.OpReturn, PC: 13},
		},
	}

	callerSM, err := InspectFuncSites(caller)
	require.NoError(t, err)
	require.Len(t, callerSM.Sites, 1)
	assert.Equal(t, rtabi.SiteGetField2, callerSM.Sites[0].Kind)
	assert.Equal(t, 2, callerSM.Sites[0].CallInstIdx)

	callerFB := &SpecFeedback{
		Fields: map[int]SpecFieldFeedback{
			0: {ShapeID: 42, SlotOffset: 8, ProtoEpoch: 7, HolderPtr: 0x1000},
		},
		Inlines: map[int][]SpecInlineTarget{
			2: {{
				Kind:           InlineProtoMethod,
				CallInstIdx:    2,
				LookupInstIdx:  1,
				ShapeID:        42,
				SlotOffset:     8,
				ProtoEpoch:     7,
				HolderPtr:      0x1000,
				ExpectedFunc:   rtabi.ObjectTagThreshold | 0x2000,
				CalleeBC:       0x3000,
				Callee:         callee,
				CalleeFeedback: calleeFB,
			}},
		},
		ProtoEpoch: 7,
	}

	out, err := CompileSpeculative(caller, rtabi.DefaultABI(), Options{
		EnableArrayFastPath: true,
		EnableICFastPath:    true,
	}, callerFB)
	require.NoError(t, err)
	assert.Equal(t, 1, out.InlinedSites)
	assert.Equal(t, []uint32{0x3000}, out.InlinedCalleeBCs)
	assert.NotEmpty(t, out.Wasm)
}

func TestSpecInlineRejectsCyclicAndPostMutationThrow(t *testing.T) {
	t.Parallel()

	// Cyclic callee (contains backward goto): must be rejected.
	cyclic := &qjsbc.Func{
		Kind: qjsbc.FuncNormal,
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpGoto, Target: 0, PC: 0},
			{Op: qjsbc.OpReturnUndef, PC: 5},
		},
	}

	_, ok := validateInlineTarget(&SpecInlineTarget{
		Kind:         InlineGlobalFunc,
		ExpectedFunc: rtabi.ObjectTagThreshold | 0x1000,
		Callee:       cyclic,
	}, 0, defaultMaxInlineDepth)
	assert.False(t, ok, "cyclic callee must be rejected")

	// Callee that mutates this.x then performs OpAdd (which can bail out on BigInt/object):
	// must be rejected by No-Throw-After-Mutation rule.
	postMutAdd := &qjsbc.Func{
		Kind:     qjsbc.FuncNormal,
		ArgCount: 1,
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpPushThis, PC: 0},
			{Op: qjsbc.OpPushI32, A: 1, PC: 1},
			{Op: qjsbc.OpPutField, Atom: 20, PC: 6},
			{Op: qjsbc.OpGetArg, A: 0, PC: 11},
			{Op: qjsbc.OpPushI32, A: 2, PC: 13},
			{Op: qjsbc.OpAdd, PC: 18},
			{Op: qjsbc.OpReturn, PC: 19},
		},
	}

	_, ok = validateInlineTarget(&SpecInlineTarget{
		Kind:         InlineProtoMethod,
		ShapeID:      10,
		ExpectedFunc: rtabi.ObjectTagThreshold | 0x1000,
		Callee:       postMutAdd,
		CalleeFeedback: &SpecFeedback{
			Fields: map[int]SpecFieldFeedback{
				0: {ShapeID: 10, SlotOffset: 0},
			},
		},
	}, 0, defaultMaxInlineDepth)
	assert.False(t, ok, "post-mutation throwable op must be rejected")
}
