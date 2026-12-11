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

	pure := analyzePurePrefix(cfg, fb)
	require.Len(t, pure, len(cfg.insts))
	assert.True(t, pure[1], "first GetField is in pure prefix")
	assert.True(t, pure[3], "second GetField is in pure prefix")
	assert.True(t, pure[4], "the add of two unboxed fields is in pure prefix")
	assert.False(t, pure[7], "GetField after PutVar must not be in pure prefix")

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

// TestAnalyzePurePrefixRestartable checks which instructions
// analyzePurePrefix lets run before an unboxed field load: f(o, w) runs
// ops, then loads o.a (ic of the last get_field), which must be unboxed
// only when ops are restartable.
func TestAnalyzePurePrefixRestartable(t *testing.T) {
	t.Parallel()

	arg := func(n int32) qjsbc.Inst { return qjsbc.Inst{Op: qjsbc.OpGetArg, A: n} }
	op := func(o qjsbc.Op) qjsbc.Inst { return qjsbc.Inst{Op: o} }
	i32 := func(n int32) qjsbc.Inst { return qjsbc.Inst{Op: qjsbc.OpPushI32, A: n} }
	field := qjsbc.Inst{Op: qjsbc.OpGetField, Atom: 10}

	cases := []struct {
		name string
		ops  []qjsbc.Inst // net stack effect 0
		pure bool
	}{
		{"none", nil, true},
		{"int-arith", []qjsbc.Inst{i32(1), i32(2), op(qjsbc.OpAdd), i32(3), op(qjsbc.OpLt), op(qjsbc.OpDrop)}, true},
		{"unboxed-field-arith", []qjsbc.Inst{arg(0), field, i32(1), op(qjsbc.OpMul), op(qjsbc.OpDrop)}, true},
		{"string-concat", []qjsbc.Inst{{Op: qjsbc.OpPushAtomValue, Atom: 1}, i32(1), op(qjsbc.OpAdd), op(qjsbc.OpDrop)}, true},
		{"arg-strict-eq-typeof", []qjsbc.Inst{arg(1), i32(1), op(qjsbc.OpStrictEq), arg(1), op(qjsbc.OpTypeof), op(qjsbc.OpDrop), op(qjsbc.OpDrop)}, true},
		{"put-arg-prim", []qjsbc.Inst{i32(1), {Op: qjsbc.OpPutArg, A: 1}, arg(1), i32(1), op(qjsbc.OpAdd), op(qjsbc.OpDrop)}, true},
		{"arg-add", []qjsbc.Inst{arg(1), i32(1), op(qjsbc.OpAdd), op(qjsbc.OpDrop)}, false},
		{"arg-loose-eq", []qjsbc.Inst{arg(1), i32(1), op(qjsbc.OpEq), op(qjsbc.OpDrop)}, false},
		{"arg-neg", []qjsbc.Inst{arg(1), op(qjsbc.OpNeg), op(qjsbc.OpDrop)}, false},
		{"arg-inc", []qjsbc.Inst{arg(1), op(qjsbc.OpInc), op(qjsbc.OpDrop)}, false},
		{"this-lt", []qjsbc.Inst{op(qjsbc.OpPushThis), i32(1), op(qjsbc.OpLt), op(qjsbc.OpDrop)}, false},
		{"boxed-field", []qjsbc.Inst{arg(1), {Op: qjsbc.OpGetField, Atom: 11}, op(qjsbc.OpDrop)}, false},
		{"get-length", []qjsbc.Inst{arg(1), op(qjsbc.OpGetLength), op(qjsbc.OpDrop)}, false},
		{"get-array-el", []qjsbc.Inst{arg(1), i32(0), op(qjsbc.OpGetArrayEl), op(qjsbc.OpDrop)}, false},
		{"get-var", []qjsbc.Inst{{Op: qjsbc.OpGetVar, Atom: 12}, op(qjsbc.OpDrop)}, false},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			insts := append(append([]qjsbc.Inst{}, c.ops...), arg(0), field, op(qjsbc.OpReturn))
			for k := range insts {
				insts[k].PC = 8 * k
			}

			fn := &qjsbc.Func{Kind: qjsbc.FuncNormal, ArgCount: 2, Insts: insts}

			cfg, err := buildCFG(fn)
			require.NoError(t, err)

			fb := &SpecFeedback{Fields: map[int]SpecFieldFeedback{}}
			last := len(insts) - 2

			for k := range cfg.insts {
				// Every field load but o.b's has monomorphic numeric feedback.
				if ic := cfg.insts[k].icIndex; ic >= 0 && cfg.insts[k].inst.Atom != 11 {
					fb.Fields[ic] = SpecFieldFeedback{ShapeID: 100, ValHint: rtabi.ValHintInt}
				}
			}

			pure := analyzePurePrefix(cfg, fb)
			assert.Equal(t, c.pure, pure[last])

			types, _ := computeSpecFieldTypes(cfg, pure, fb)
			if c.pure {
				assert.Equal(t, vtInt32, types[last])
			} else if types != nil {
				assert.Equal(t, vtBot, types[last])
			}
		})
	}
}
