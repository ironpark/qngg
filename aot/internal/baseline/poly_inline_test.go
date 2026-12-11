package baseline

import (
	"testing"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func makeFieldGetterCallee(atom qjsbc.AtomID) *qjsbc.Func {
	return &qjsbc.Func{
		Kind:     qjsbc.FuncNormal,
		ArgCount: 0,
		VarCount: 1,
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpPushThis, PC: 0},
			{Op: qjsbc.OpPutLoc, A: 0, PC: 1},
			{Op: qjsbc.OpGetLoc, A: 0, PC: 2},
			{Op: qjsbc.OpGetField, Atom: atom, PC: 3},
			{Op: qjsbc.OpReturn, PC: 8},
		},
	}
}

func makeMethodCaller() *qjsbc.Func {
	return &qjsbc.Func{
		Kind:     qjsbc.FuncNormal,
		ArgCount: 1,
		VarCount: 0,
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpGetArg, A: 0, PC: 0},
			{Op: qjsbc.OpGetField2, Atom: 100, PC: 1},
			{Op: qjsbc.OpCallMethod, A: 0, PC: 6},
			{Op: qjsbc.OpReturn, PC: 9},
		},
	}
}

func TestPolyInline4WayAndPartialArms(t *testing.T) {
	t.Parallel()

	caller := makeMethodCaller()

	armFns := []*qjsbc.Func{
		makeFieldGetterCallee(10),
		makeFieldGetterCallee(11),
		makeFieldGetterCallee(12),
		makeFieldGetterCallee(13),
	}

	// Build a 4-way polymorphic site with distinct shape IDs and CalleeBCs.
	targets := make([]SpecInlineTarget, 4)
	for i := range 4 {
		sid := uint32(100 + i)
		targets[i] = SpecInlineTarget{
			Kind:          InlineProtoMethod,
			CallInstIdx:   2,
			LookupInstIdx: 1,
			ShapeID:       sid,
			SlotOffset:    uint32(i * 16),
			ProtoEpoch:    9,
			HolderPtr:     uint32(0x1000 + i*0x100),
			ExpectedFunc:  rtabi.ObjectTagThreshold | uint64(0x2000+i*0x10),
			CalleeBC:      uint32(0x3000 + i*0x10),
			Callee:        armFns[i],
			CalleeFeedback: &SpecFeedback{
				Fields: map[int]SpecFieldFeedback{
					0: {ShapeID: sid, SlotOffset: uint32(i * 8)},
				},
				ProtoEpoch: 9,
			},
		}
	}

	out, err := CompileSpeculative(caller, rtabi.DefaultABI(), Options{
		EnableArrayFastPath: true,
		EnableICFastPath:    true,
	}, &SpecFeedback{
		Inlines:    map[int][]SpecInlineTarget{2: targets},
		ProtoEpoch: 9,
	})
	require.NoError(t, err)
	assert.Equal(t, 1, out.InlinedSites)
	assert.Equal(t, []uint32{0x3000, 0x3010, 0x3020, 0x3030}, out.InlinedCalleeBCs)
	assert.NotEmpty(t, out.Wasm)

	// Replace arm 2 with a cyclic (ineligible) callee; the remaining 3 arms must still inline.
	targetsWithCyclic := append([]SpecInlineTarget(nil), targets...)
	targetsWithCyclic[2].Callee = &qjsbc.Func{
		Kind: qjsbc.FuncNormal,
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpGoto, Target: 0, PC: 0},
			{Op: qjsbc.OpReturnUndef, PC: 5},
		},
	}

	out3, err := CompileSpeculative(caller, rtabi.DefaultABI(), Options{
		EnableArrayFastPath: true,
		EnableICFastPath:    true,
	}, &SpecFeedback{
		Inlines:    map[int][]SpecInlineTarget{2: targetsWithCyclic},
		ProtoEpoch: 9,
	})
	require.NoError(t, err)
	assert.Equal(t, 1, out3.InlinedSites)
	assert.Equal(t, []uint32{0x3000, 0x3010, 0x3030}, out3.InlinedCalleeBCs)
}

func TestPolyInlineBCCapEnforced(t *testing.T) {
	t.Parallel()

	// Build a caller with 10 sequential polymorphic call sites (4 arms each = 40 unique BCs).
	var insts []qjsbc.Inst

	pc := 0

	inlines := make(map[int][]SpecInlineTarget)
	callee := makeFieldGetterCallee(10)

	for s := range 10 {
		lkIdx := len(insts) + 1
		callIdx := len(insts) + 2

		insts = append(insts,
			qjsbc.Inst{Op: qjsbc.OpGetArg, A: 0, PC: pc},
			qjsbc.Inst{Op: qjsbc.OpGetField2, Atom: qjsbc.AtomID(100 + s), PC: pc + 1},
			qjsbc.Inst{Op: qjsbc.OpCallMethod, A: 0, PC: pc + 6},
			qjsbc.Inst{Op: qjsbc.OpDrop, PC: pc + 9},
		)
		pc += 10

		arms := make([]SpecInlineTarget, 4)
		for w := range 4 {
			sid := uint32(200 + s*4 + w)
			bc := uint32(0x4000 + (s*4+w)*0x10)
			arms[w] = SpecInlineTarget{
				Kind:          InlineProtoMethod,
				CallInstIdx:   callIdx,
				LookupInstIdx: lkIdx,
				ShapeID:       sid,
				SlotOffset:    0,
				ProtoEpoch:    3,
				HolderPtr:     0x1000,
				ExpectedFunc:  rtabi.ObjectTagThreshold | uint64(0x5000+s*4+w),
				CalleeBC:      bc,
				Callee:        callee,
				CalleeFeedback: &SpecFeedback{
					Fields:     map[int]SpecFieldFeedback{0: {ShapeID: sid, SlotOffset: 0}},
					ProtoEpoch: 3,
				},
			}
		}

		inlines[callIdx] = arms
	}

	insts = append(insts, qjsbc.Inst{Op: qjsbc.OpReturnUndef, PC: pc})

	caller := &qjsbc.Func{
		Kind:     qjsbc.FuncNormal,
		ArgCount: 1,
		Insts:    insts,
	}

	out, err := CompileSpeculative(caller, rtabi.DefaultABI(), Options{
		EnableICFastPath: true,
	}, &SpecFeedback{
		Inlines:    inlines,
		ProtoEpoch: 3,
	})
	require.NoError(t, err)
	assert.LessOrEqual(t, len(out.InlinedCalleeBCs), maxInlinedBCsPerCaller,
		"unique CalleeBCs must never exceed C inlined_buf capacity (32)")
	assert.Equal(t, maxInlinedBCsPerCaller, len(out.InlinedCalleeBCs))
}

func TestInlineMutatedArgsPreMutationPutFieldAndColdThrow(t *testing.T) {
	t.Parallel()

	// 1. Mutable formal arg: `if (!a) a = 0; return a + 1;`
	mutArgCallee := &qjsbc.Func{
		Kind:     qjsbc.FuncNormal,
		ArgCount: 1,
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpGetArg, A: 0, PC: 0},
			{Op: qjsbc.OpIfTrue, Target: 4, PC: 1},
			{Op: qjsbc.OpPushI32, A: 0, PC: 3},
			{Op: qjsbc.OpPutArg, A: 0, PC: 4},
			{Op: qjsbc.OpGetArg, A: 0, PC: 5},
			{Op: qjsbc.OpPushI32, A: 1, PC: 6},
			{Op: qjsbc.OpAdd, PC: 7},
			{Op: qjsbc.OpReturn, PC: 8},
		},
	}

	prep, ok := validateInlineTarget(&SpecInlineTarget{
		Kind:         InlineGlobalFunc,
		ExpectedFunc: rtabi.ObjectTagThreshold | 0x2000,
		CalleeBC:     0x3000,
		Callee:       mutArgCallee,
	}, 0, defaultMaxInlineDepth)
	require.True(t, ok, "OpPutArg callee must be inline-eligible")
	require.Len(t, prep.mutatedArgs, 1)
	assert.True(t, prep.mutatedArgs[0])

	// 2. Pre-mutation arbitrary-receiver PutField: `this.v2.value = this.v1.value;`
	arbPutCallee := &qjsbc.Func{
		Kind:     qjsbc.FuncNormal,
		ArgCount: 0,
		VarCount: 1,
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpPushThis, PC: 0},
			{Op: qjsbc.OpPutLoc, A: 0, PC: 1},
			{Op: qjsbc.OpGetLoc, A: 0, PC: 2},
			{Op: qjsbc.OpGetField, Atom: 10, PC: 3}, // this.v2 (ic 0)
			{Op: qjsbc.OpGetLoc, A: 0, PC: 8},
			{Op: qjsbc.OpGetField, Atom: 11, PC: 9},  // this.v1 (ic 1)
			{Op: qjsbc.OpGetField, Atom: 12, PC: 14}, // .value  (ic 2)
			{Op: qjsbc.OpPutField, Atom: 12, PC: 19}, // .value = ... (ic 3)
			{Op: qjsbc.OpReturnUndef, PC: 24},
		},
	}

	prepArb, ok := validateInlineTarget(&SpecInlineTarget{
		Kind:         InlineProtoMethod,
		ShapeID:      50,
		ExpectedFunc: rtabi.ObjectTagThreshold | 0x2000,
		CalleeBC:     0x3000,
		Callee:       arbPutCallee,
		CalleeFeedback: &SpecFeedback{
			Fields: map[int]SpecFieldFeedback{
				0: {ShapeID: 50, SlotOffset: 0},
				1: {ShapeID: 50, SlotOffset: 8},
				2: {ShapeID: 60, SlotOffset: 0},
				3: {ShapeID: 60, SlotOffset: 0},
			},
			ProtoEpoch: 5,
		},
	}, 0, defaultMaxInlineDepth)
	require.True(t, ok, "first PutField on arbitrary receiver must be allowed with inline guard")
	assert.False(t, prepArb.putPreGuarded[7])

	// 3. Cold OpThrow guard clause + guarded OpCallConstructor (Vector.subtract pattern).
	subCallee := &qjsbc.Func{
		Kind:     qjsbc.FuncNormal,
		ArgCount: 2,
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpGetArg, A: 0, PC: 0},
			{Op: qjsbc.OpIfTrue, Target: 4, PC: 1},
			{Op: qjsbc.OpPushI32, A: 99, PC: 3},
			{Op: qjsbc.OpThrow, PC: 4},
			{Op: qjsbc.OpGetVar, Atom: 20, PC: 5},    // ic 0
			{Op: qjsbc.OpGetField, Atom: 21, PC: 10}, // ic 1
			{Op: qjsbc.OpDup, PC: 15},
			{Op: qjsbc.OpGetArg, A: 0, PC: 16},
			{Op: qjsbc.OpGetArg, A: 1, PC: 17},
			{Op: qjsbc.OpCallConstructor, A: 2, PC: 18},
			{Op: qjsbc.OpReturn, PC: 21},
		},
	}

	chains := InspectCtorChains(subCallee)
	require.Equal(t, []int{0, 1}, chains[9])

	prepSub, ok := validateInlineTarget(&SpecInlineTarget{
		Kind:         InlineOwnMethod,
		ShapeID:      70,
		ExpectedFunc: rtabi.ObjectTagThreshold | 0x2000,
		CalleeBC:     0x3000,
		Callee:       subCallee,
		CalleeFeedback: &SpecFeedback{
			Fields: map[int]SpecFieldFeedback{
				0: {ShapeID: 1, SlotOffset: 0, ProtoEpoch: 2, HolderPtr: 0},
				1: {ShapeID: 71, SlotOffset: 8},
			},
			Ctors: map[int]SpecCtorTarget{
				9: {
					ExpectedCtor: rtabi.ObjectTagThreshold | 0x6000,
					ProtoEpoch:   5,
					CtorBC:       0x7000,
				},
			},
			ProtoEpoch: 5,
		},
	}, 0, defaultMaxInlineDepth)
	require.True(t, ok, "cold OpThrow + guarded OpCallConstructor callee must be inline-eligible")
	assert.True(t, prepSub.hasCtorCall)
	assert.Equal(t, []uint32{0x7000}, prepSub.ctorBCs)
	assert.NotEmpty(t, prepSub.coldThrowBlocks)

	// Same OpCallConstructor callee at nested depth 1 must be rejected.
	_, okNested := validateInlineTarget(&SpecInlineTarget{
		Kind:         InlineOwnMethod,
		ShapeID:      70,
		ExpectedFunc: rtabi.ObjectTagThreshold | 0x2000,
		CalleeBC:     0x3000,
		Callee:       subCallee,
		CalleeFeedback: &SpecFeedback{
			Fields: map[int]SpecFieldFeedback{
				0: {ShapeID: 1, SlotOffset: 0, ProtoEpoch: 2, HolderPtr: 0},
				1: {ShapeID: 71, SlotOffset: 8},
			},
			Ctors: map[int]SpecCtorTarget{
				9: {
					ExpectedCtor: rtabi.ObjectTagThreshold | 0x6000,
					ProtoEpoch:   5,
					CtorBC:       0x7000,
				},
			},
			ProtoEpoch: 5,
		},
	}, 1, defaultMaxInlineDepth)
	assert.False(t, okNested, "OpCallConstructor inside nested inline depth > 0 must be rejected")
}
