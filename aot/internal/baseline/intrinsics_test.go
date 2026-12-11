package baseline

import (
	"slices"
	"testing"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckInlineColdICUncommonTrapRules(t *testing.T) {
	// `function output() { return this.d === 1 ? this.v2 : this.v1; }`
	// IC 0 = this.d, IC 1 = this.v2 (warm), IC 2 = this.v1 (cold -> absent from Fields).
	callee := &qjsbc.Func{
		Kind:     qjsbc.FuncNormal,
		ArgCount: 0,
		VarCount: 0,
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpPushThis, PC: 0},
			{Op: qjsbc.OpGetField, PC: 1, Atom: 100},
			{Op: qjsbc.OpPushI32, PC: 6, A: 1},
			{Op: qjsbc.OpStrictEq, PC: 7},
			{Op: qjsbc.OpIfFalse, PC: 8, Target: 8},
			{Op: qjsbc.OpPushThis, PC: 13},
			{Op: qjsbc.OpGetField, PC: 14, Atom: 101},
			{Op: qjsbc.OpReturn, PC: 19},
			{Op: qjsbc.OpPushThis, PC: 20},
			{Op: qjsbc.OpGetField, PC: 21, Atom: 102},
			{Op: qjsbc.OpReturn, PC: 26},
		},
	}

	target := &SpecInlineTarget{
		Kind:         InlineProtoMethod,
		ShapeID:      42,
		SlotOffset:   0,
		ProtoEpoch:   1,
		HolderPtr:    0x2000,
		ExpectedFunc: rtabi.ObjectTagThreshold | 0x3000,
		CalleeBC:     0x4000,
		Callee:       callee,
		CalleeFeedback: &SpecFeedback{
			Fields: map[int]SpecFieldFeedback{
				0: {ShapeID: 42, SlotOffset: 0},
				1: {ShapeID: 42, SlotOffset: 8},
				// IC 2 intentionally omitted (cold branch).
			},
		},
	}

	prep, ok := validateInlineTarget(target, 0, 2)
	require.True(t, ok, "cold GetField before any mutation should be accepted as uncommon trap")
	require.NotNil(t, prep)

	// Megamorphic (0xFFFFFFFF) must still be rejected.
	target.CalleeFeedback.Fields[2] = SpecFieldFeedback{ShapeID: 0xFFFFFFFF}
	_, ok = validateInlineTarget(target, 0, 2)
	assert.False(t, ok, "megamorphic GetField must not be treated as a cold uncommon trap")
}

func TestCheckInlineColdICRejectedAfterMutation(t *testing.T) {
	// `function bad() { this.x = 1; return this.cold; }`
	// IC 0 = this.x (warm PutField), IC 1 = this.cold (cold GetField AFTER mutation).
	callee := &qjsbc.Func{
		Kind:     qjsbc.FuncNormal,
		ArgCount: 0,
		VarCount: 0,
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpPushThis, PC: 0},
			{Op: qjsbc.OpPushI32, PC: 1, A: 1},
			{Op: qjsbc.OpPutField, PC: 2, Atom: 100},
			{Op: qjsbc.OpPushThis, PC: 7},
			{Op: qjsbc.OpGetField, PC: 8, Atom: 101},
			{Op: qjsbc.OpReturn, PC: 13},
		},
	}

	target := &SpecInlineTarget{
		Kind:         InlineProtoMethod,
		ShapeID:      42,
		SlotOffset:   0,
		ProtoEpoch:   1,
		HolderPtr:    0x2000,
		ExpectedFunc: rtabi.ObjectTagThreshold | 0x3000,
		CalleeBC:     0x4000,
		Callee:       callee,
		CalleeFeedback: &SpecFeedback{
			Fields: map[int]SpecFieldFeedback{
				0: {ShapeID: 42, SlotOffset: 0},
			},
		},
	}

	_, ok := validateInlineTarget(target, 0, 2)
	assert.False(t, ok, "cold GetField after a PutField mutation must be rejected (No-Throw-After-Mutation)")
}

func TestInspectFuncSitesIncludesInstanceof(t *testing.T) {
	fn := &qjsbc.Func{
		Kind:     qjsbc.FuncNormal,
		ArgCount: 1,
		VarCount: 0,
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpGetArg, PC: 0, A: 0},
			{Op: qjsbc.OpGetVar, PC: 1, Atom: 200},
			{Op: qjsbc.OpInstanceof, PC: 6},
			{Op: qjsbc.OpReturn, PC: 7},
		},
	}

	sm, err := InspectFuncSites(fn)
	require.NoError(t, err)
	require.Equal(t, 2, sm.ICCount)
	require.Len(t, sm.Sites, 2)
	assert.Equal(t, rtabi.SiteGetVar, sm.Sites[0].Kind)
	assert.Equal(t, rtabi.SiteInstanceof, sm.Sites[1].Kind)
}

func TestCheckInlineArrayPushEnforcesNoThrowAfterMutation(t *testing.T) {
	// `function badPush(x) { this.elms.push(x); return this.other; }` where `this.other` is cold.
	callee := &qjsbc.Func{
		Kind:     qjsbc.FuncNormal,
		ArgCount: 1,
		VarCount: 0,
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpPushThis, PC: 0},
			{Op: qjsbc.OpGetField, PC: 1, Atom: 100},
			{Op: qjsbc.OpGetField2, PC: 6, Atom: 101},
			{Op: qjsbc.OpGetArg, PC: 11, A: 0},
			{Op: qjsbc.OpCallMethod, PC: 12, A: 1},
			{Op: qjsbc.OpDrop, PC: 14},
			{Op: qjsbc.OpPushThis, PC: 15},
			{Op: qjsbc.OpGetField, PC: 16, Atom: 102},
			{Op: qjsbc.OpReturn, PC: 21},
		},
	}

	target := &SpecInlineTarget{
		Kind:         InlineProtoMethod,
		ShapeID:      42,
		SlotOffset:   0,
		ProtoEpoch:   1,
		HolderPtr:    0x2000,
		ExpectedFunc: rtabi.ObjectTagThreshold | 0x3000,
		CalleeBC:     0x4000,
		Callee:       callee,
		CalleeFeedback: &SpecFeedback{
			Fields: map[int]SpecFieldFeedback{
				0: {ShapeID: 42, SlotOffset: 0},
				1: {ShapeID: 77, SlotOffset: 8, ProtoEpoch: 1, HolderPtr: 0x5000},
			},
			Intrinsics: map[int]SpecIntrinsicTarget{
				4: {
					Kind:          IntrinsicArrayPush,
					CallInstIdx:   4,
					LookupInstIdx: 2,
					LookupKind:    InlineProtoMethod,
					ShapeID:       77,
					SlotOffset:    8,
					ProtoEpoch:    1,
					HolderPtr:     0x5000,
					ExpectedFunc:  rtabi.ObjectTagThreshold | 0x6000,
					ExpectedCFunc: 0x1122334455667788,
				},
			},
		},
	}

	// IC 2 (`this.other`) is cold AFTER Array.push -> must be rejected!
	_, ok := validateInlineTarget(target, 0, 2)
	assert.False(t, ok, "cold GetField after Array.push intrinsic must be rejected")

	// When IC 2 is warm on already-guarded `this` (ShapeID 42), it IS safe!
	target.CalleeFeedback.Fields[2] = SpecFieldFeedback{ShapeID: 42, SlotOffset: 16}
	prep, ok := validateInlineTarget(target, 0, 2)
	require.True(t, ok)
	assert.True(t, prep.hasMutation)
	assert.True(t, prep.hasArrayMutIntr)
	assert.False(t, prep.mutatesOnlyThis)
}

func TestCheckInlinePutArrayElFirstMutationOnly(t *testing.T) {
	// `Store.prototype.set = function(i, v) { this.arr[i] = v; }`
	setInsts := []qjsbc.Inst{
		{Op: qjsbc.OpPushThis, PC: 0},
		{Op: qjsbc.OpGetField, PC: 1, Atom: 100},
		{Op: qjsbc.OpGetArg, PC: 6, A: 0},
		{Op: qjsbc.OpGetArg, PC: 7, A: 1},
		{Op: qjsbc.OpPutArrayEl, PC: 8},
		{Op: qjsbc.OpReturnUndef, PC: 9},
	}

	newTarget := func(insts []qjsbc.Inst) *SpecInlineTarget {
		return &SpecInlineTarget{
			Kind:         InlineProtoMethod,
			ShapeID:      42,
			ProtoEpoch:   1,
			HolderPtr:    0x2000,
			ExpectedFunc: rtabi.ObjectTagThreshold | 0x3000,
			CalleeBC:     0x4000,
			Callee:       &qjsbc.Func{Kind: qjsbc.FuncNormal, ArgCount: 2, Insts: insts},
			CalleeFeedback: &SpecFeedback{
				Fields: map[int]SpecFieldFeedback{
					0: {ShapeID: 42, SlotOffset: 0},
					1: {ShapeID: 42, SlotOffset: 8},
				},
			},
		}
	}

	prep, ok := validateInlineTarget(newTarget(setInsts), 0, 2)
	require.True(t, ok, "a single indexed store should inline")
	assert.True(t, prep.hasMutation)
	assert.False(t, prep.mutatesOnlyThis, "an indexed store mutates the array, not only `this`")

	abi := rtabi.DefaultABI()
	_, ok = validateInlineTargetWithABI(newTarget(setInsts), 0, 2, &abi)
	assert.True(t, ok)

	abi.OffObjArrayValues = 0
	_, ok = validateInlineTargetWithABI(newTarget(setInsts), 0, 2, &abi)
	assert.False(t, ok, "no inlining without the fast-array ABI")

	// `function(i, v) { this.n = v; this.arr[i] = v; }`: the store would be a
	// second mutation whose guards could abort after the PutField.
	afterPut := []qjsbc.Inst{
		{Op: qjsbc.OpPushThis, PC: 0},
		{Op: qjsbc.OpGetArg, PC: 1, A: 1},
		{Op: qjsbc.OpPutField, PC: 2, Atom: 101},
		{Op: qjsbc.OpPushThis, PC: 7},
		{Op: qjsbc.OpGetField, PC: 8, Atom: 100},
		{Op: qjsbc.OpGetArg, PC: 13, A: 0},
		{Op: qjsbc.OpGetArg, PC: 14, A: 1},
		{Op: qjsbc.OpPutArrayEl, PC: 15},
		{Op: qjsbc.OpReturnUndef, PC: 16},
	}
	_, ok = validateInlineTarget(newTarget(afterPut), 0, 2)
	assert.False(t, ok, "PutArrayEl after another mutation must be rejected")

	// `function(i, v) { this.arr[i] = v; this.n = v; }`: a PutField after the
	// store on the already-guarded receiver cannot abort and stays allowed.
	beforePut := append(slices.Clone(setInsts[:5]),
		qjsbc.Inst{Op: qjsbc.OpPushThis, PC: 9},
		qjsbc.Inst{Op: qjsbc.OpGetArg, PC: 10, A: 1},
		qjsbc.Inst{Op: qjsbc.OpPutField, PC: 11, Atom: 101},
		qjsbc.Inst{Op: qjsbc.OpReturnUndef, PC: 16},
	)
	prep, ok = validateInlineTarget(newTarget(beforePut), 0, 2)
	require.True(t, ok)
	assert.False(t, prep.mutatesOnlyThis)
}
