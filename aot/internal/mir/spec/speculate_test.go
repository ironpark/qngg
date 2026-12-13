package spec

import (
	"slices"
	"testing"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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

	calleeFB := &Feedback{
		Fields: map[int]FieldFeedback{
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

	callerFB := &Feedback{
		Fields: map[int]FieldFeedback{
			0: {ShapeID: 42, SlotOffset: 8, ProtoEpoch: 7, HolderPtr: 0x1000},
		},
		Inlines: map[int][]InlineTarget{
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

	out, err := inlineSitesForTest(caller, callerFB)
	require.NoError(t, err)
	assert.Equal(t, 1, out.InlinedSites)
	assert.Equal(t, []uint32{0x3000}, out.InlinedCalleeBCs)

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

	_, ok := validateInlineTarget(&InlineTarget{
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

	_, ok = validateInlineTarget(&InlineTarget{
		Kind:         InlineProtoMethod,
		ShapeID:      10,
		ExpectedFunc: rtabi.ObjectTagThreshold | 0x1000,
		Callee:       postMutAdd,
		CalleeFeedback: &Feedback{
			Fields: map[int]FieldFeedback{
				0: {ShapeID: 10, SlotOffset: 0},
			},
		},
	}, 0, defaultMaxInlineDepth)
	assert.False(t, ok, "post-mutation throwable op must be rejected")
}

type inlineSummary struct {
	InlinedSites     int
	InlinedCalleeBCs []uint32
}

func inlineSitesForTest(fn *qjsbc.Func, fb *Feedback) (inlineSummary, error) {
	cfg, err := buildCFG(fn)
	if err != nil {
		return inlineSummary{}, err
	}
	abi := rtabi.DefaultABI()
	sites, _ := prepareSpecInlinesWithABI(cfg, fb, &abi)
	return inlineSummary{len(sites), collectInlinedBCs(sites)}, nil
}

func validateInlineTarget(target *InlineTarget, depth, maxDepth int) (*preparedInline, bool) {
	return validateInlineTargetWithABI(target, depth, maxDepth, nil)
}

// collectInlinedBCs gathers all unique CalleeBC pointers referenced by prep
// (including nested depth-2 callees) for C aot_inlined marking.
func collectInlinedBCs(inlines map[int]*preparedInline) []uint32 {
	seen := make(map[uint32]bool)

	var out []uint32

	var walk func(p *preparedInline)

	walk = func(p *preparedInline) {
		if len(p.polyArms) > 0 {
			for _, arm := range p.polyArms {
				walk(arm)
			}

			return
		}

		if p.target.CalleeBC != 0 && !seen[p.target.CalleeBC] {
			seen[p.target.CalleeBC] = true
			out = append(out, p.target.CalleeBC)
		}

		for _, bc := range p.ctorBCs {
			if bc != 0 && !seen[bc] {
				seen[bc] = true
				out = append(out, bc)
			}
		}

		for _, n := range p.nestedInlines {
			walk(n)
		}
	}

	for _, p := range inlines {
		walk(p)
	}

	slices.Sort(out)

	return out
}
