package baseline

import (
	"slices"
	"sync"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testAtomX   qjsbc.AtomID = 101
	testAtomY   qjsbc.AtomID = 102
	testAtomZ   qjsbc.AtomID = 103
	testAtomVec qjsbc.AtomID = 201
	testAtomAdd qjsbc.AtomID = 202
	testAtomSub qjsbc.AtomID = 203
	testAtomDot qjsbc.AtomID = 204
	testAtomLim qjsbc.AtomID = 205
	testAtomOut qjsbc.AtomID = 206
)

var escapeInitWasmtimeOnce sync.Once

func validateSpecWasm(t *testing.T, wasm []byte) {
	t.Helper()

	require.NotEmpty(t, wasm)

	escapeInitWasmtimeOnce.Do(func() {
		rt, err := qngg.New()
		if err == nil {
			rt.Close()
		}
	})

	eng := wasmtime.NewEngine()
	defer eng.Close()

	mod, err := wasmtime.NewModule(eng, wasm)
	require.NoError(t, err, "generated Wasm must pass full Wasmtime validation")
	mod.Close()
}

func makeVec3CtorFn() *qjsbc.Func {
	return &qjsbc.Func{
		Kind:     qjsbc.FuncNormal,
		ArgCount: 3,
		VarCount: 1,
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpPushThis, PC: 0},
			{Op: qjsbc.OpPutLoc, A: 0, PC: 1},
			{Op: qjsbc.OpGetLoc, A: 0, PC: 2},
			{Op: qjsbc.OpGetArg, A: 0, PC: 3},
			{Op: qjsbc.OpPutField, Atom: testAtomX, PC: 4},
			{Op: qjsbc.OpGetLoc, A: 0, PC: 9},
			{Op: qjsbc.OpGetArg, A: 1, PC: 10},
			{Op: qjsbc.OpPutField, Atom: testAtomY, PC: 11},
			{Op: qjsbc.OpGetLoc, A: 0, PC: 16},
			{Op: qjsbc.OpGetArg, A: 2, PC: 17},
			{Op: qjsbc.OpPutField, Atom: testAtomZ, PC: 18},
			{Op: qjsbc.OpReturnUndef, PC: 23},
		},
	}
}

func makeVec3AddMethodCallee() *qjsbc.Func {
	// function add(w) { return new Vec(this.x + w.x, this.y + w.y, this.z + w.z); }
	return &qjsbc.Func{
		Kind:     qjsbc.FuncNormal,
		ArgCount: 1,
		VarCount: 1,
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpPushThis, PC: 0},
			{Op: qjsbc.OpPutLoc, A: 0, PC: 1},
			{Op: qjsbc.OpGetVar, Atom: testAtomVec, PC: 2}, // ic 0
			{Op: qjsbc.OpDup, PC: 7},
			{Op: qjsbc.OpGetLoc, A: 0, PC: 8},
			{Op: qjsbc.OpGetField, Atom: testAtomX, PC: 9}, // ic 1
			{Op: qjsbc.OpGetArg, A: 0, PC: 14},
			{Op: qjsbc.OpGetField, Atom: testAtomX, PC: 15}, // ic 2
			{Op: qjsbc.OpAdd, PC: 20},
			{Op: qjsbc.OpGetLoc, A: 0, PC: 21},
			{Op: qjsbc.OpGetField, Atom: testAtomY, PC: 22}, // ic 3
			{Op: qjsbc.OpGetArg, A: 0, PC: 27},
			{Op: qjsbc.OpGetField, Atom: testAtomY, PC: 28}, // ic 4
			{Op: qjsbc.OpAdd, PC: 33},
			{Op: qjsbc.OpGetLoc, A: 0, PC: 34},
			{Op: qjsbc.OpGetField, Atom: testAtomZ, PC: 35}, // ic 5
			{Op: qjsbc.OpGetArg, A: 0, PC: 40},
			{Op: qjsbc.OpGetField, Atom: testAtomZ, PC: 41}, // ic 6
			{Op: qjsbc.OpAdd, PC: 46},
			{Op: qjsbc.OpCallConstructor, A: 3, PC: 47}, // inst 19
			{Op: qjsbc.OpReturn, PC: 50},
		},
	}
}

func makeVec3SubWithGuardCallee() *qjsbc.Func {
	// function subtract(v, w) {
	//   if (!w || !v) throw 1;
	//   return new Vec(v.x - w.x, v.y - w.y, v.z - w.z);
	// }
	return &qjsbc.Func{
		Kind:     qjsbc.FuncNormal,
		ArgCount: 2,
		VarCount: 0,
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpGetArg, A: 1, PC: 0},               // 0
			{Op: qjsbc.OpIfFalse, Target: 4, PC: 1},         // 1
			{Op: qjsbc.OpGetArg, A: 0, PC: 3},               // 2
			{Op: qjsbc.OpIfTrue, Target: 6, PC: 4},          // 3
			{Op: qjsbc.OpPushI32, A: 1, PC: 6},              // 4 (cold throw)
			{Op: qjsbc.OpThrow, PC: 7},                      // 5
			{Op: qjsbc.OpGetVar, Atom: testAtomVec, PC: 8},  // 6 (ic 0)
			{Op: qjsbc.OpDup, PC: 13},                       // 7
			{Op: qjsbc.OpGetArg, A: 0, PC: 14},              // 8
			{Op: qjsbc.OpGetField, Atom: testAtomX, PC: 15}, // 9 (ic 1)
			{Op: qjsbc.OpGetArg, A: 1, PC: 20},              // 10
			{Op: qjsbc.OpGetField, Atom: testAtomX, PC: 21}, // 11 (ic 2)
			{Op: qjsbc.OpSub, PC: 26},                       // 12
			{Op: qjsbc.OpGetArg, A: 0, PC: 27},              // 13
			{Op: qjsbc.OpGetField, Atom: testAtomY, PC: 28}, // 14 (ic 3)
			{Op: qjsbc.OpGetArg, A: 1, PC: 33},              // 15
			{Op: qjsbc.OpGetField, Atom: testAtomY, PC: 34}, // 16 (ic 4)
			{Op: qjsbc.OpSub, PC: 39},                       // 17
			{Op: qjsbc.OpGetArg, A: 0, PC: 40},              // 18
			{Op: qjsbc.OpGetField, Atom: testAtomZ, PC: 41}, // 19 (ic 5)
			{Op: qjsbc.OpGetArg, A: 1, PC: 46},              // 20
			{Op: qjsbc.OpGetField, Atom: testAtomZ, PC: 47}, // 21 (ic 6)
			{Op: qjsbc.OpSub, PC: 52},                       // 22
			{Op: qjsbc.OpCallConstructor, A: 3, PC: 53},     // 23
			{Op: qjsbc.OpReturn, PC: 56},                    // 24
		},
	}
}

func makeVec3DotMethodCallee() *qjsbc.Func {
	// function dot(w) { return this.x * w.x + this.y * w.y + this.z * w.z; }
	return &qjsbc.Func{
		Kind:     qjsbc.FuncNormal,
		ArgCount: 1,
		VarCount: 1,
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpPushThis, PC: 0},
			{Op: qjsbc.OpPutLoc, A: 0, PC: 1},
			{Op: qjsbc.OpGetLoc, A: 0, PC: 2},
			{Op: qjsbc.OpGetField, Atom: testAtomX, PC: 3}, // ic 0
			{Op: qjsbc.OpGetArg, A: 0, PC: 8},
			{Op: qjsbc.OpGetField, Atom: testAtomX, PC: 9}, // ic 1
			{Op: qjsbc.OpMul, PC: 14},
			{Op: qjsbc.OpGetLoc, A: 0, PC: 15},
			{Op: qjsbc.OpGetField, Atom: testAtomY, PC: 16}, // ic 2
			{Op: qjsbc.OpGetArg, A: 0, PC: 21},
			{Op: qjsbc.OpGetField, Atom: testAtomY, PC: 22}, // ic 3
			{Op: qjsbc.OpMul, PC: 27},
			{Op: qjsbc.OpAdd, PC: 28},
			{Op: qjsbc.OpGetLoc, A: 0, PC: 29},
			{Op: qjsbc.OpGetField, Atom: testAtomZ, PC: 30}, // ic 4
			{Op: qjsbc.OpGetArg, A: 0, PC: 35},
			{Op: qjsbc.OpGetField, Atom: testAtomZ, PC: 36}, // ic 5
			{Op: qjsbc.OpMul, PC: 41},
			{Op: qjsbc.OpAdd, PC: 42},
			{Op: qjsbc.OpReturn, PC: 43},
		},
	}
}

func makeVec3AddFeedback(vecShape uint32, ctorFn *qjsbc.Func) *SpecFeedback {
	return &SpecFeedback{
		Fields: map[int]SpecFieldFeedback{
			0: {ShapeID: 1, SlotOffset: 0, ProtoEpoch: 2, HolderPtr: 0},
			1: {ShapeID: vecShape, SlotOffset: 0, ValHint: ValHintFloat64},
			2: {ShapeID: vecShape, SlotOffset: 0, ValHint: ValHintFloat64},
			3: {ShapeID: vecShape, SlotOffset: 8, ValHint: ValHintFloat64},
			4: {ShapeID: vecShape, SlotOffset: 8, ValHint: ValHintFloat64},
			5: {ShapeID: vecShape, SlotOffset: 16, ValHint: ValHintFloat64},
			6: {ShapeID: vecShape, SlotOffset: 16, ValHint: ValHintFloat64},
		},
		Ctors: map[int]SpecCtorTarget{
			19: {
				ExpectedCtor:    ObjectTagThreshold | 0x6000,
				ProtoEpoch:      7,
				CtorBC:          0x7000,
				CtorFn:          ctorFn,
				ResultShapeID:   vecShape,
				CtorShapeID:     90,
				ProtoSlotOffset: 16,
				ExpectedProto:   ObjectTagThreshold | 0x1000,
			},
		},
		ProtoEpoch: 7,
	}
}

func makeVec3DotFeedback(vecShape uint32) *SpecFeedback {
	return &SpecFeedback{
		Fields: map[int]SpecFieldFeedback{
			0: {ShapeID: vecShape, SlotOffset: 0, ValHint: ValHintFloat64},
			1: {ShapeID: vecShape, SlotOffset: 0, ValHint: ValHintFloat64},
			2: {ShapeID: vecShape, SlotOffset: 8, ValHint: ValHintFloat64},
			3: {ShapeID: vecShape, SlotOffset: 8, ValHint: ValHintFloat64},
			4: {ShapeID: vecShape, SlotOffset: 16, ValHint: ValHintFloat64},
			5: {ShapeID: vecShape, SlotOffset: 16, ValHint: ValHintFloat64},
		},
		ProtoEpoch: 7,
	}
}

func TestAnalyzeCtorTemplate(t *testing.T) {
	t.Parallel()

	// 1. Direct constructor: function Vec(x, y, z) { this.x = x; this.y = y; this.z = z; }
	tmpl, ok := AnalyzeCtorTemplate(makeVec3CtorFn())
	require.True(t, ok)
	require.Len(t, tmpl.Fields, 3)
	assert.Equal(t, CtorFieldSpec{Atom: testAtomX, SrcKind: CtorFieldArg, ArgIdx: 0}, tmpl.Fields[0])
	assert.Equal(t, CtorFieldSpec{Atom: testAtomY, SrcKind: CtorFieldArg, ArgIdx: 1}, tmpl.Fields[1])
	assert.Equal(t, CtorFieldSpec{Atom: testAtomZ, SrcKind: CtorFieldArg, ArgIdx: 2}, tmpl.Fields[2])

	// 2. Prefix default-arg constructor (Color.initialize pattern):
	//    if (!r) r = 0.0; this.x = r; this.y = 0;
	colorInit := &qjsbc.Func{
		Kind:     qjsbc.FuncNormal,
		ArgCount: 2,
		VarCount: 1,
		CPool:    []qjsbc.Const{{Kind: qjsbc.ConstFloat64, Num: 0.0}},
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpPushThis, PC: 0},
			{Op: qjsbc.OpPutLoc, A: 0, PC: 1},
			{Op: qjsbc.OpGetArg, A: 0, PC: 2},
			{Op: qjsbc.OpIfTrue, Target: 6, PC: 3},
			{Op: qjsbc.OpPushConst, A: 0, PC: 5},
			{Op: qjsbc.OpPutArg, A: 0, PC: 6},
			{Op: qjsbc.OpGetLoc, A: 0, PC: 7},
			{Op: qjsbc.OpGetArg, A: 0, PC: 8},
			{Op: qjsbc.OpPutField, Atom: testAtomX, PC: 9},
			{Op: qjsbc.OpGetLoc, A: 0, PC: 14},
			{Op: qjsbc.OpPushI32, A: 0, PC: 15},
			{Op: qjsbc.OpPutField, Atom: testAtomY, PC: 16},
			{Op: qjsbc.OpReturnUndef, PC: 21},
		},
	}

	tmplColor, ok := AnalyzeCtorTemplate(colorInit)
	require.True(t, ok)
	require.Len(t, tmplColor.Fields, 2)
	assert.Equal(t, CtorFieldArgOrConst, tmplColor.Fields[0].SrcKind)
	assert.Equal(t, BoxFloat64(0.0), tmplColor.Fields[0].ConstVal)
	assert.Equal(t, CtorFieldConst, tmplColor.Fields[1].SrcKind)
	assert.Equal(t, BoxInt32(0), tmplColor.Fields[1].ConstVal)

	// 3. Ternary default + logical-OR default (`this.x = x ? x : 0; this.y = y || 7;`).
	ternaryAndOr := &qjsbc.Func{
		Kind:     qjsbc.FuncNormal,
		ArgCount: 2,
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpPushThis, PC: 0},
			{Op: qjsbc.OpGetArg, A: 0, PC: 1},
			{Op: qjsbc.OpIfFalse, Target: 5, PC: 2},
			{Op: qjsbc.OpGetArg, A: 0, PC: 4},
			{Op: qjsbc.OpGoto, Target: 6, PC: 5},
			{Op: qjsbc.OpPushI32, A: 0, PC: 7},
			{Op: qjsbc.OpPutField, Atom: testAtomX, PC: 8},
			{Op: qjsbc.OpPushThis, PC: 13},
			{Op: qjsbc.OpGetArg, A: 1, PC: 14},
			{Op: qjsbc.OpDup, PC: 15},
			{Op: qjsbc.OpIfTrue, Target: 12, PC: 16},
			{Op: qjsbc.OpDrop, PC: 18},
			{Op: qjsbc.OpPushI32, A: 7, PC: 19},
			{Op: qjsbc.OpPutField, Atom: testAtomY, PC: 20},
			{Op: qjsbc.OpPushThis, PC: 25},
			{Op: qjsbc.OpReturn, PC: 26},
		},
	}

	// Fix target for OpIfTrue at index 10 -> index 13 (OpPutField).
	ternaryAndOr.Insts[10].Target = 13

	tmplTer, ok := AnalyzeCtorTemplate(ternaryAndOr)
	require.True(t, ok)
	require.Len(t, tmplTer.Fields, 2)
	assert.Equal(t, CtorFieldArgOrConst, tmplTer.Fields[0].SrcKind)
	assert.Equal(t, CtorFieldArgOrConst, tmplTer.Fields[1].SrcKind)
	assert.Equal(t, BoxInt32(7), tmplTer.Fields[1].ConstVal)

	// 4. Reject duplicate property atoms.
	dupAtom := &qjsbc.Func{
		Kind:     qjsbc.FuncNormal,
		ArgCount: 2,
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpPushThis, PC: 0},
			{Op: qjsbc.OpGetArg, A: 0, PC: 1},
			{Op: qjsbc.OpPutField, Atom: testAtomX, PC: 2},
			{Op: qjsbc.OpPushThis, PC: 7},
			{Op: qjsbc.OpGetArg, A: 1, PC: 8},
			{Op: qjsbc.OpPutField, Atom: testAtomX, PC: 9},
			{Op: qjsbc.OpReturnUndef, PC: 14},
		},
	}
	_, ok = AnalyzeCtorTemplate(dupAtom)
	assert.False(t, ok, "duplicate property atoms must be rejected")

	// 5. Reject closures / VarRefCount > 0.
	closureCtor := makeVec3CtorFn()
	closureCtor.VarRefCount = 1
	_, ok = AnalyzeCtorTemplate(closureCtor)
	assert.False(t, ok, "constructors with captured var_refs must be rejected")
}

func TestEscapeChainedAddDotEliminatesCtorAlloc(t *testing.T) {
	t.Parallel()

	const vecShape uint32 = 42

	// Caller: function f(a, b, c) { return a.add(b).dot(c); }
	caller := &qjsbc.Func{
		Kind:     qjsbc.FuncNormal,
		ArgCount: 3,
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpGetArg, A: 0, PC: 0},                  // 0: a
			{Op: qjsbc.OpGetField2, Atom: testAtomAdd, PC: 1},  // 1: a.add
			{Op: qjsbc.OpGetArg, A: 1, PC: 6},                  // 2: b
			{Op: qjsbc.OpCallMethod, A: 1, PC: 7},              // 3: a.add(b)
			{Op: qjsbc.OpGetField2, Atom: testAtomDot, PC: 10}, // 4: .dot
			{Op: qjsbc.OpGetArg, A: 2, PC: 15},                 // 5: c
			{Op: qjsbc.OpCallMethod, A: 1, PC: 16},             // 6: .dot(c)
			{Op: qjsbc.OpReturn, PC: 19},                       // 7
		},
	}

	fb := &SpecFeedback{
		Inlines: map[int][]SpecInlineTarget{
			3: {{
				Kind:           InlineProtoMethod,
				CallInstIdx:    3,
				LookupInstIdx:  1,
				ShapeID:        vecShape,
				SlotOffset:     0,
				ProtoEpoch:     7,
				HolderPtr:      0x1000,
				ExpectedFunc:   ObjectTagThreshold | 0x2000,
				CalleeBC:       0x3000,
				Callee:         makeVec3AddMethodCallee(),
				CalleeFeedback: makeVec3AddFeedback(vecShape, makeVec3CtorFn()),
			}},
			6: {{
				Kind:           InlineProtoMethod,
				CallInstIdx:    6,
				LookupInstIdx:  4,
				ShapeID:        vecShape,
				SlotOffset:     8,
				ProtoEpoch:     7,
				HolderPtr:      0x1000,
				ExpectedFunc:   ObjectTagThreshold | 0x2010,
				CalleeBC:       0x3010,
				Callee:         makeVec3DotMethodCallee(),
				CalleeFeedback: makeVec3DotFeedback(vecShape),
			}},
		},
		ProtoEpoch: 7,
	}

	cfg, err := buildCFG(caller)
	require.NoError(t, err)

	byCall, _ := prepareSpecInlines(cfg, fb)
	require.Len(t, byCall, 2)
	require.NotNil(t, byCall[3].vobjOut, "a.add(b) must be scalar-replaced into a virtual object")
	require.NotNil(t, byCall[6].vobjCons, "dot(c) must consume the virtual object directly")
	require.NotNil(t, byCall[6].vobjCons.thisBind)
	assert.True(t, byCall[6].vobjCons.thisBind.isLastUse)

	out, err := CompileSpeculative(caller, DefaultABI(), Options{
		EnableArrayFastPath: true,
		EnableICFastPath:    true,
	}, fb)
	require.NoError(t, err)
	assert.Equal(t, 2, out.InlinedSites)
	validateSpecWasm(t, out.Wasm)
}

func TestEscapeFusedReturnTailAndImmediateGetAndDeadDropZeroCtorImport(t *testing.T) {
	t.Parallel()

	const vecShape uint32 = 42

	makeAddTarget := func(callIdx, lkIdx int) SpecInlineTarget {
		return SpecInlineTarget{
			Kind:           InlineProtoMethod,
			CallInstIdx:    callIdx,
			LookupInstIdx:  lkIdx,
			ShapeID:        vecShape,
			SlotOffset:     0,
			ProtoEpoch:     7,
			HolderPtr:      0x1000,
			ExpectedFunc:   ObjectTagThreshold | 0x2000,
			CalleeBC:       0x3000,
			Callee:         makeVec3AddMethodCallee(),
			CalleeFeedback: makeVec3AddFeedback(vecShape, makeVec3CtorFn()),
		}
	}

	// 1. Fused scalar return tail:
	//    var d = v1.add(v2); return d.x * d.x + d.y * d.y + d.z * d.z;
	t.Run("FusedReturnTail", func(t *testing.T) {
		t.Parallel()

		caller := &qjsbc.Func{
			Kind:     qjsbc.FuncNormal,
			ArgCount: 2,
			VarCount: 1,
			Insts: []qjsbc.Inst{
				{Op: qjsbc.OpGetArg, A: 0, PC: 0},                 // 0
				{Op: qjsbc.OpGetField2, Atom: testAtomAdd, PC: 1}, // 1
				{Op: qjsbc.OpGetArg, A: 1, PC: 6},                 // 2
				{Op: qjsbc.OpCallMethod, A: 1, PC: 7},             // 3
				{Op: qjsbc.OpPutLoc, A: 0, PC: 10},                // 4: d = ...
				{Op: qjsbc.OpGetLoc, A: 0, PC: 11},                // 5
				{Op: qjsbc.OpGetField, Atom: testAtomX, PC: 12},   // 6: d.x
				{Op: qjsbc.OpGetLoc, A: 0, PC: 17},                // 7
				{Op: qjsbc.OpGetField, Atom: testAtomX, PC: 18},   // 8: d.x
				{Op: qjsbc.OpMul, PC: 23},                         // 9
				{Op: qjsbc.OpGetLoc, A: 0, PC: 24},                // 10
				{Op: qjsbc.OpGetField, Atom: testAtomY, PC: 25},   // 11: d.y
				{Op: qjsbc.OpGetLoc, A: 0, PC: 30},                // 12
				{Op: qjsbc.OpGetField, Atom: testAtomY, PC: 31},   // 13: d.y
				{Op: qjsbc.OpMul, PC: 36},                         // 14
				{Op: qjsbc.OpAdd, PC: 37},                         // 15
				{Op: qjsbc.OpGetLoc, A: 0, PC: 38},                // 16
				{Op: qjsbc.OpGetField, Atom: testAtomZ, PC: 39},   // 17: d.z
				{Op: qjsbc.OpGetLoc, A: 0, PC: 44},                // 18
				{Op: qjsbc.OpGetField, Atom: testAtomZ, PC: 45},   // 19: d.z
				{Op: qjsbc.OpMul, PC: 50},                         // 20
				{Op: qjsbc.OpAdd, PC: 51},                         // 21
				{Op: qjsbc.OpReturn, PC: 52},                      // 22
			},
		}

		fb := &SpecFeedback{
			Inlines:    map[int][]SpecInlineTarget{3: {makeAddTarget(3, 1)}},
			ProtoEpoch: 7,
		}

		cfg, err := buildCFG(caller)
		require.NoError(t, err)

		byCall, _ := prepareSpecInlines(cfg, fb)
		require.NotNil(t, byCall[3].vobjOut)
		require.NotNil(t, byCall[3].vobjOut.fusedRet)

		out, err := CompileSpeculative(caller, DefaultABI(), Options{
			EnableArrayFastPath: true,
			EnableICFastPath:    true,
		}, fb)
		require.NoError(t, err)
		assert.False(t, slices.Contains(out.Imports, "qjs_rt_call_ctor"),
			"non-escaping fused return tail must emit ZERO qjs_rt_call_ctor calls")
		validateSpecWasm(t, out.Wasm)
	})

	// 2. Immediate GetField: `return v1.add(v2).x;`
	t.Run("ImmediateGetField", func(t *testing.T) {
		t.Parallel()

		caller := &qjsbc.Func{
			Kind:     qjsbc.FuncNormal,
			ArgCount: 2,
			Insts: []qjsbc.Inst{
				{Op: qjsbc.OpGetArg, A: 0, PC: 0},
				{Op: qjsbc.OpGetField2, Atom: testAtomAdd, PC: 1},
				{Op: qjsbc.OpGetArg, A: 1, PC: 6},
				{Op: qjsbc.OpCallMethod, A: 1, PC: 7},
				{Op: qjsbc.OpGetField, Atom: testAtomX, PC: 10},
				{Op: qjsbc.OpReturn, PC: 15},
			},
		}

		fb := &SpecFeedback{
			Inlines:    map[int][]SpecInlineTarget{3: {makeAddTarget(3, 1)}},
			ProtoEpoch: 7,
		}

		out, err := CompileSpeculative(caller, DefaultABI(), Options{
			EnableICFastPath: true,
		}, fb)
		require.NoError(t, err)
		assert.False(t, slices.Contains(out.Imports, "qjs_rt_call_ctor"),
			"non-escaping v1.add(v2).x must emit ZERO qjs_rt_call_ctor calls")
		validateSpecWasm(t, out.Wasm)
	})

	// 3. Dead allocation drop: `v1.add(v2); return 1;`
	t.Run("DeadDrop", func(t *testing.T) {
		t.Parallel()

		caller := &qjsbc.Func{
			Kind:     qjsbc.FuncNormal,
			ArgCount: 2,
			Insts: []qjsbc.Inst{
				{Op: qjsbc.OpGetArg, A: 0, PC: 0},
				{Op: qjsbc.OpGetField2, Atom: testAtomAdd, PC: 1},
				{Op: qjsbc.OpGetArg, A: 1, PC: 6},
				{Op: qjsbc.OpCallMethod, A: 1, PC: 7},
				{Op: qjsbc.OpDrop, PC: 10},
				{Op: qjsbc.OpPushI32, A: 1, PC: 11},
				{Op: qjsbc.OpReturn, PC: 12},
			},
		}

		fb := &SpecFeedback{
			Inlines:    map[int][]SpecInlineTarget{3: {makeAddTarget(3, 1)}},
			ProtoEpoch: 7,
		}

		out, err := CompileSpeculative(caller, DefaultABI(), Options{
			EnableICFastPath: true,
		}, fb)
		require.NoError(t, err)
		assert.False(t, slices.Contains(out.Imports, "qjs_rt_call_ctor"),
			"dead-dropped v1.add(v2) must emit ZERO qjs_rt_call_ctor calls")
		validateSpecWasm(t, out.Wasm)
	})

	// 4. Virtual mutation in fused return tail: `var d = v1.add(v2); d.x = d.x + 1; return d.x + d.y;`
	t.Run("FusedReturnTailWithPutField", func(t *testing.T) {
		t.Parallel()

		caller := &qjsbc.Func{
			Kind:     qjsbc.FuncNormal,
			ArgCount: 2,
			VarCount: 1,
			Insts: []qjsbc.Inst{
				{Op: qjsbc.OpGetArg, A: 0, PC: 0},
				{Op: qjsbc.OpGetField2, Atom: testAtomAdd, PC: 1},
				{Op: qjsbc.OpGetArg, A: 1, PC: 6},
				{Op: qjsbc.OpCallMethod, A: 1, PC: 7},
				{Op: qjsbc.OpPutLoc, A: 0, PC: 10},
				{Op: qjsbc.OpGetLoc, A: 0, PC: 11},
				{Op: qjsbc.OpGetLoc, A: 0, PC: 12},
				{Op: qjsbc.OpGetField, Atom: testAtomX, PC: 13},
				{Op: qjsbc.OpPushI32, A: 1, PC: 18},
				{Op: qjsbc.OpAdd, PC: 19},
				{Op: qjsbc.OpPutField, Atom: testAtomX, PC: 20},
				{Op: qjsbc.OpGetLoc, A: 0, PC: 25},
				{Op: qjsbc.OpGetField, Atom: testAtomX, PC: 26},
				{Op: qjsbc.OpGetLoc, A: 0, PC: 31},
				{Op: qjsbc.OpGetField, Atom: testAtomY, PC: 32},
				{Op: qjsbc.OpAdd, PC: 37},
				{Op: qjsbc.OpReturn, PC: 38},
			},
		}

		fb := &SpecFeedback{
			Inlines:    map[int][]SpecInlineTarget{3: {makeAddTarget(3, 1)}},
			ProtoEpoch: 7,
		}

		out, err := CompileSpeculative(caller, DefaultABI(), Options{
			EnableICFastPath: true,
		}, fb)
		require.NoError(t, err)
		assert.False(t, slices.Contains(out.Imports, "qjs_rt_call_ctor"),
			"non-escaping virtual object with PutField must emit ZERO qjs_rt_call_ctor calls")
		validateSpecWasm(t, out.Wasm)
	})
}

func TestEscapeLocalMultiUseSelfAliasAndSubtractTruthy(t *testing.T) {
	t.Parallel()

	const vecShape uint32 = 42

	// Sphere.intersect pattern:
	//   var dst = Vec.subtract(a, b);
	//   var B = dst.dot(dir);
	//   var C = dst.dot(dst);
	//   return B + C;
	caller := &qjsbc.Func{
		Kind:     qjsbc.FuncNormal,
		ArgCount: 4, // 0=proto, 1=a, 2=b, 3=dir
		VarCount: 3, // 0=dst, 1=B, 2=C
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpGetArg, A: 0, PC: 0},                  // 0: proto
			{Op: qjsbc.OpGetField2, Atom: testAtomSub, PC: 1},  // 1: .subtract
			{Op: qjsbc.OpGetArg, A: 1, PC: 6},                  // 2: a
			{Op: qjsbc.OpGetArg, A: 2, PC: 7},                  // 3: b
			{Op: qjsbc.OpCallMethod, A: 2, PC: 8},              // 4: subtract(a, b)
			{Op: qjsbc.OpPutLoc, A: 0, PC: 11},                 // 5: dst = ...
			{Op: qjsbc.OpGetLoc, A: 0, PC: 12},                 // 6: dst
			{Op: qjsbc.OpGetField2, Atom: testAtomDot, PC: 13}, // 7: .dot
			{Op: qjsbc.OpGetArg, A: 3, PC: 18},                 // 8: dir
			{Op: qjsbc.OpCallMethod, A: 1, PC: 19},             // 9: dst.dot(dir)
			{Op: qjsbc.OpPutLoc, A: 1, PC: 22},                 // 10: B = ...
			{Op: qjsbc.OpGetLoc, A: 0, PC: 23},                 // 11: dst
			{Op: qjsbc.OpGetField2, Atom: testAtomDot, PC: 24}, // 12: .dot
			{Op: qjsbc.OpGetLoc, A: 0, PC: 29},                 // 13: dst
			{Op: qjsbc.OpCallMethod, A: 1, PC: 30},             // 14: dst.dot(dst)
			{Op: qjsbc.OpPutLoc, A: 2, PC: 33},                 // 15: C = ...
			{Op: qjsbc.OpGetLoc, A: 1, PC: 34},                 // 16: B
			{Op: qjsbc.OpGetLoc, A: 2, PC: 35},                 // 17: C
			{Op: qjsbc.OpAdd, PC: 36},                          // 18
			{Op: qjsbc.OpReturn, PC: 37},                       // 19
		},
	}

	subFB := &SpecFeedback{
		Fields: map[int]SpecFieldFeedback{
			0: {ShapeID: 1, SlotOffset: 0, ProtoEpoch: 2, HolderPtr: 0},
			1: {ShapeID: vecShape, SlotOffset: 0, ValHint: ValHintFloat64},
			2: {ShapeID: vecShape, SlotOffset: 0, ValHint: ValHintFloat64},
			3: {ShapeID: vecShape, SlotOffset: 8, ValHint: ValHintFloat64},
			4: {ShapeID: vecShape, SlotOffset: 8, ValHint: ValHintFloat64},
			5: {ShapeID: vecShape, SlotOffset: 16, ValHint: ValHintFloat64},
			6: {ShapeID: vecShape, SlotOffset: 16, ValHint: ValHintFloat64},
		},
		Ctors: map[int]SpecCtorTarget{
			23: {
				ExpectedCtor:    ObjectTagThreshold | 0x6000,
				ProtoEpoch:      7,
				CtorBC:          0x7000,
				CtorFn:          makeVec3CtorFn(),
				ResultShapeID:   vecShape,
				CtorShapeID:     90,
				ProtoSlotOffset: 16,
				ExpectedProto:   ObjectTagThreshold | 0x1000,
			},
		},
		ProtoEpoch: 7,
	}

	fb := &SpecFeedback{
		Inlines: map[int][]SpecInlineTarget{
			4: {{
				Kind:           InlineOwnMethod,
				CallInstIdx:    4,
				LookupInstIdx:  1,
				ShapeID:        77,
				SlotOffset:     0,
				ProtoEpoch:     7,
				ExpectedFunc:   ObjectTagThreshold | 0x2000,
				CalleeBC:       0x3000,
				Callee:         makeVec3SubWithGuardCallee(),
				CalleeFeedback: subFB,
			}},
			9: {{
				Kind:           InlineProtoMethod,
				CallInstIdx:    9,
				LookupInstIdx:  7,
				ShapeID:        vecShape,
				SlotOffset:     8,
				ProtoEpoch:     7,
				HolderPtr:      0x1000,
				ExpectedFunc:   ObjectTagThreshold | 0x2010,
				CalleeBC:       0x3010,
				Callee:         makeVec3DotMethodCallee(),
				CalleeFeedback: makeVec3DotFeedback(vecShape),
			}},
			14: {{
				Kind:           InlineProtoMethod,
				CallInstIdx:    14,
				LookupInstIdx:  12,
				ShapeID:        vecShape,
				SlotOffset:     8,
				ProtoEpoch:     7,
				HolderPtr:      0x1000,
				ExpectedFunc:   ObjectTagThreshold | 0x2010,
				CalleeBC:       0x3010,
				Callee:         makeVec3DotMethodCallee(),
				CalleeFeedback: makeVec3DotFeedback(vecShape),
			}},
		},
		ProtoEpoch: 7,
	}

	cfg, err := buildCFG(caller)
	require.NoError(t, err)

	byCall, _ := prepareSpecInlines(cfg, fb)
	require.NotNil(t, byCall[4].vobjOut, "local dst must be scalar-replaced")
	assert.Equal(t, 0, byCall[4].vobjOut.localIdx)
	require.NotNil(t, byCall[9].vobjCons)
	assert.False(t, byCall[9].vobjCons.thisBind.isLastUse)
	require.NotNil(t, byCall[14].vobjCons)
	require.NotNil(t, byCall[14].vobjCons.thisBind)
	require.NotNil(t, byCall[14].vobjCons.argBinds[0], "dst.dot(dst) must bind BOTH this and arg0 to virtual dst")
	assert.True(t, byCall[14].vobjCons.thisBind.isLastUse)
	assert.True(t, byCall[14].vobjCons.argBinds[0].isLastUse)

	out, err := CompileSpeculative(caller, DefaultABI(), Options{
		EnableArrayFastPath: true,
		EnableICFastPath:    true,
	}, fb)
	require.NoError(t, err)
	assert.Equal(t, 3, out.InlinedSites)
	validateSpecWasm(t, out.Wasm)
}

func TestEscapeDeclinedWhenObjectEscapes(t *testing.T) {
	t.Parallel()

	const vecShape uint32 = 42

	makeAddTarget := func(callIdx, lkIdx int) SpecInlineTarget {
		return SpecInlineTarget{
			Kind:           InlineProtoMethod,
			CallInstIdx:    callIdx,
			LookupInstIdx:  lkIdx,
			ShapeID:        vecShape,
			SlotOffset:     0,
			ProtoEpoch:     7,
			HolderPtr:      0x1000,
			ExpectedFunc:   ObjectTagThreshold | 0x2000,
			CalleeBC:       0x3000,
			Callee:         makeVec3AddMethodCallee(),
			CalleeFeedback: makeVec3AddFeedback(vecShape, makeVec3CtorFn()),
		}
	}

	// 1. Escapes via return: `return a.add(b);`
	t.Run("EscapesViaReturn", func(t *testing.T) {
		t.Parallel()

		caller := &qjsbc.Func{
			Kind:     qjsbc.FuncNormal,
			ArgCount: 2,
			Insts: []qjsbc.Inst{
				{Op: qjsbc.OpGetArg, A: 0, PC: 0},
				{Op: qjsbc.OpGetField2, Atom: testAtomAdd, PC: 1},
				{Op: qjsbc.OpGetArg, A: 1, PC: 6},
				{Op: qjsbc.OpCallMethod, A: 1, PC: 7},
				{Op: qjsbc.OpReturn, PC: 10},
			},
		}
		fb := &SpecFeedback{
			Inlines:    map[int][]SpecInlineTarget{3: {makeAddTarget(3, 1)}},
			ProtoEpoch: 7,
		}

		cfg, err := buildCFG(caller)
		require.NoError(t, err)

		byCall, _ := prepareSpecInlines(cfg, fb)
		assert.Nil(t, byCall[3].vobjOut, "returned object escapes and must NOT be scalar-replaced")

		out, err := CompileSpeculative(caller, DefaultABI(), Options{EnableICFastPath: true}, fb)
		require.NoError(t, err)
		assert.True(t, slices.Contains(out.Imports, "qjs_rt_call_ctor"))
		validateSpecWasm(t, out.Wasm)
	})

	// 2. Escapes via heap store: `out.pos = a.add(b); return 1;`
	t.Run("EscapesViaPutField", func(t *testing.T) {
		t.Parallel()

		caller := &qjsbc.Func{
			Kind:     qjsbc.FuncNormal,
			ArgCount: 3,
			Insts: []qjsbc.Inst{
				{Op: qjsbc.OpGetArg, A: 2, PC: 0},
				{Op: qjsbc.OpGetArg, A: 0, PC: 1},
				{Op: qjsbc.OpGetField2, Atom: testAtomAdd, PC: 2},
				{Op: qjsbc.OpGetArg, A: 1, PC: 7},
				{Op: qjsbc.OpCallMethod, A: 1, PC: 8},
				{Op: qjsbc.OpPutField, Atom: testAtomOut, PC: 11},
				{Op: qjsbc.OpPushI32, A: 1, PC: 16},
				{Op: qjsbc.OpReturn, PC: 17},
			},
		}
		fb := &SpecFeedback{
			Inlines:    map[int][]SpecInlineTarget{4: {makeAddTarget(4, 2)}},
			ProtoEpoch: 7,
		}

		cfg, err := buildCFG(caller)
		require.NoError(t, err)

		byCall, _ := prepareSpecInlines(cfg, fb)
		assert.Nil(t, byCall[4].vobjOut, "object stored into heap property escapes and must NOT be scalar-replaced")
	})

	// 3. Escapes via non-inlined call: `sink(a.add(b));`
	t.Run("EscapesViaUnknownCall", func(t *testing.T) {
		t.Parallel()

		caller := &qjsbc.Func{
			Kind:     qjsbc.FuncNormal,
			ArgCount: 3, // 0=a, 1=b, 2=sink
			Insts: []qjsbc.Inst{
				{Op: qjsbc.OpGetArg, A: 2, PC: 0},
				{Op: qjsbc.OpGetArg, A: 0, PC: 1},
				{Op: qjsbc.OpGetField2, Atom: testAtomAdd, PC: 2},
				{Op: qjsbc.OpGetArg, A: 1, PC: 7},
				{Op: qjsbc.OpCallMethod, A: 1, PC: 8},
				{Op: qjsbc.OpCall, A: 1, PC: 11},
				{Op: qjsbc.OpReturn, PC: 14},
			},
		}
		fb := &SpecFeedback{
			Inlines:    map[int][]SpecInlineTarget{4: {makeAddTarget(4, 2)}},
			ProtoEpoch: 7,
		}

		cfg, err := buildCFG(caller)
		require.NoError(t, err)

		byCall, _ := prepareSpecInlines(cfg, fb)
		assert.Nil(t, byCall[4].vobjOut, "object passed to non-inlined call escapes and must NOT be scalar-replaced")
	})
}

func TestEscapeFreshObjColorAddAndPostMutLimitAndNestedAddScalar(t *testing.T) {
	t.Parallel()

	const colorShape uint32 = 88

	// Color.prototype.limit():
	//   this.x = (this.x > 0.0) ? ((this.x > 1.0) ? 1.0 : this.x) : 0.0;
	//   this.y = (this.y > 0.0) ? ((this.y > 1.0) ? 1.0 : this.y) : 0.0;
	limitCallee := &qjsbc.Func{
		Kind:     qjsbc.FuncNormal,
		ArgCount: 0,
		VarCount: 1,
		CPool: []qjsbc.Const{
			{Kind: qjsbc.ConstFloat64, Num: 0.0},
			{Kind: qjsbc.ConstFloat64, Num: 1.0},
		},
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpPushThis, PC: 0},                   // 0
			{Op: qjsbc.OpPutLoc, A: 0, PC: 1},               // 1
			{Op: qjsbc.OpGetLoc, A: 0, PC: 2},               // 2: receiver for put x
			{Op: qjsbc.OpGetLoc, A: 0, PC: 3},               // 3
			{Op: qjsbc.OpGetField, Atom: testAtomX, PC: 4},  // 4 (ic 0)
			{Op: qjsbc.OpPushConst, A: 0, PC: 9},            // 5: 0.0
			{Op: qjsbc.OpGt, PC: 14},                        // 6
			{Op: qjsbc.OpIfFalse, Target: 16, PC: 15},       // 7
			{Op: qjsbc.OpGetLoc, A: 0, PC: 17},              // 8
			{Op: qjsbc.OpGetField, Atom: testAtomX, PC: 18}, // 9 (ic 1)
			{Op: qjsbc.OpPushConst, A: 1, PC: 23},           // 10: 1.0
			{Op: qjsbc.OpGt, PC: 28},                        // 11
			{Op: qjsbc.OpIfFalse, Target: 14, PC: 29},       // 12
			{Op: qjsbc.OpPushConst, A: 1, PC: 31},           // 13
			{Op: qjsbc.OpGoto, Target: 17, PC: 36},          // 14 -> wait fix targets below!
			{Op: qjsbc.OpGetLoc, A: 0, PC: 38},              // 15
			{Op: qjsbc.OpGetField, Atom: testAtomX, PC: 39}, // 16 (ic 2)
			{Op: qjsbc.OpGoto, Target: 19, PC: 44},          // 17
			{Op: qjsbc.OpPushConst, A: 0, PC: 46},           // 18
			{Op: qjsbc.OpPutField, Atom: testAtomX, PC: 51}, // 19 (ic 3)
			{Op: qjsbc.OpGetLoc, A: 0, PC: 56},              // 20: receiver for put y
			{Op: qjsbc.OpGetLoc, A: 0, PC: 57},              // 21
			{Op: qjsbc.OpGetField, Atom: testAtomY, PC: 58}, // 22 (ic 4)
			{Op: qjsbc.OpPushConst, A: 0, PC: 63},           // 23
			{Op: qjsbc.OpGt, PC: 68},                        // 24
			{Op: qjsbc.OpIfFalse, Target: 28, PC: 69},       // 25
			{Op: qjsbc.OpGetLoc, A: 0, PC: 71},              // 26
			{Op: qjsbc.OpGetField, Atom: testAtomY, PC: 72}, // 27 (ic 5)
			{Op: qjsbc.OpGoto, Target: 29, PC: 77},          // 28
			{Op: qjsbc.OpPushConst, A: 0, PC: 79},           // 29
			{Op: qjsbc.OpPutField, Atom: testAtomY, PC: 84}, // 30 (ic 6)
			{Op: qjsbc.OpReturnUndef, PC: 89},               // 31
		},
	}

	// Fix exact branch targets for the ternary blocks above:
	limitCallee.Insts[7].Target = 18  // false -> push 0.0 (inst 18)
	limitCallee.Insts[12].Target = 15 // false -> get_loc 0; get_field x (inst 15)
	limitCallee.Insts[14].Target = 19 // goto -> put_field x (inst 19)
	limitCallee.Insts[17].Target = 19 // goto -> put_field x (inst 19)
	limitCallee.Insts[25].Target = 29 // false -> push 0.0 (inst 29)
	limitCallee.Insts[28].Target = 30 // goto -> put_field y (inst 30)

	limitFB := &SpecFeedback{
		Fields: map[int]SpecFieldFeedback{
			0: {ShapeID: colorShape, SlotOffset: 0, ValHint: ValHintFloat64},
			1: {ShapeID: colorShape, SlotOffset: 0, ValHint: ValHintFloat64},
			2: {ShapeID: colorShape, SlotOffset: 0, ValHint: ValHintFloat64},
			3: {ShapeID: colorShape, SlotOffset: 0},
			4: {ShapeID: colorShape, SlotOffset: 8, ValHint: ValHintFloat64},
			5: {ShapeID: colorShape, SlotOffset: 8, ValHint: ValHintFloat64},
			6: {ShapeID: colorShape, SlotOffset: 8},
		},
		ProtoEpoch: 7,
	}

	prepLim, ok := validateInlineTarget(&SpecInlineTarget{
		Kind:           InlineProtoMethod,
		ShapeID:        colorShape,
		SlotOffset:     0,
		ProtoEpoch:     7,
		HolderPtr:      0x1100,
		ExpectedFunc:   ObjectTagThreshold | 0x2200,
		CalleeBC:       0x3200,
		Callee:         limitCallee,
		CalleeFeedback: limitFB,
	}, 0, defaultMaxInlineDepth)
	require.True(t, ok, "Color.limit post-mutation numeric method must be inline-eligible")
	assert.Equal(t, []uint32{0, 8}, prepLim.preGuardThisNumSlots)
	assert.True(t, prepLim.mutatesOnlyThis)

	// Color.prototype.addScalar(c1, s):
	//   var r = new Color(0, 0);
	//   r.x = c1.x + s;
	//   r.y = c1.y + s;
	//   r.limit();
	//   return r;
	addScalarCallee := &qjsbc.Func{
		Kind:     qjsbc.FuncNormal,
		ArgCount: 2,
		VarCount: 1,
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpGetVar, Atom: testAtomVec, PC: 0},     // 0 (ic 0)
			{Op: qjsbc.OpDup, PC: 5},                           // 1
			{Op: qjsbc.OpPushI32, A: 0, PC: 6},                 // 2
			{Op: qjsbc.OpPushI32, A: 0, PC: 7},                 // 3
			{Op: qjsbc.OpCallConstructor, A: 2, PC: 8},         // 4
			{Op: qjsbc.OpPutLoc, A: 0, PC: 11},                 // 5: r = new Color(0, 0)
			{Op: qjsbc.OpGetLoc, A: 0, PC: 12},                 // 6
			{Op: qjsbc.OpGetArg, A: 0, PC: 13},                 // 7
			{Op: qjsbc.OpGetField, Atom: testAtomX, PC: 14},    // 8 (ic 1)
			{Op: qjsbc.OpGetArg, A: 1, PC: 19},                 // 9
			{Op: qjsbc.OpAdd, PC: 20},                          // 10
			{Op: qjsbc.OpPutField, Atom: testAtomX, PC: 21},    // 11 (ic 2)
			{Op: qjsbc.OpGetLoc, A: 0, PC: 26},                 // 12
			{Op: qjsbc.OpGetArg, A: 0, PC: 27},                 // 13
			{Op: qjsbc.OpGetField, Atom: testAtomY, PC: 28},    // 14 (ic 3)
			{Op: qjsbc.OpGetArg, A: 1, PC: 33},                 // 15
			{Op: qjsbc.OpAdd, PC: 34},                          // 16
			{Op: qjsbc.OpPutField, Atom: testAtomY, PC: 35},    // 17 (ic 4)
			{Op: qjsbc.OpGetLoc, A: 0, PC: 40},                 // 18
			{Op: qjsbc.OpGetField2, Atom: testAtomLim, PC: 41}, // 19 (ic 5)
			{Op: qjsbc.OpCallMethod, A: 0, PC: 46},             // 20: r.limit()
			{Op: qjsbc.OpDrop, PC: 49},                         // 21
			{Op: qjsbc.OpGetLoc, A: 0, PC: 50},                 // 22
			{Op: qjsbc.OpReturn, PC: 51},                       // 23
		},
	}

	addScalarFB := &SpecFeedback{
		Fields: map[int]SpecFieldFeedback{
			0: {ShapeID: 1, SlotOffset: 0, ProtoEpoch: 2, HolderPtr: 0},
			1: {ShapeID: colorShape, SlotOffset: 0, ValHint: ValHintFloat64},
			2: {ShapeID: colorShape, SlotOffset: 0},
			3: {ShapeID: colorShape, SlotOffset: 8, ValHint: ValHintFloat64},
			4: {ShapeID: colorShape, SlotOffset: 8},
			5: {ShapeID: colorShape, SlotOffset: 16, ProtoEpoch: 7, HolderPtr: 0x1100},
		},
		Ctors: map[int]SpecCtorTarget{
			4: {
				ExpectedCtor: ObjectTagThreshold | 0x6100,
				ProtoEpoch:   7,
				CtorBC:       0x7100,
			},
		},
		Inlines: map[int][]SpecInlineTarget{
			20: {{
				Kind:           InlineProtoMethod,
				CallInstIdx:    20,
				LookupInstIdx:  19,
				ShapeID:        colorShape,
				SlotOffset:     16,
				ProtoEpoch:     7,
				HolderPtr:      0x1100,
				ExpectedFunc:   ObjectTagThreshold | 0x2200,
				CalleeBC:       0x3200,
				Callee:         limitCallee,
				CalleeFeedback: limitFB,
			}},
		},
		ProtoEpoch: 7,
	}

	caller := &qjsbc.Func{
		Kind:     qjsbc.FuncNormal,
		ArgCount: 3, // 0=proto, 1=c1, 2=s
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpGetArg, A: 0, PC: 0},
			{Op: qjsbc.OpGetField2, Atom: testAtomAdd, PC: 1},
			{Op: qjsbc.OpGetArg, A: 1, PC: 6},
			{Op: qjsbc.OpGetArg, A: 2, PC: 7},
			{Op: qjsbc.OpCallMethod, A: 2, PC: 8},
			{Op: qjsbc.OpReturn, PC: 11},
		},
	}

	callerFB := &SpecFeedback{
		Inlines: map[int][]SpecInlineTarget{
			4: {{
				Kind:           InlineOwnMethod,
				CallInstIdx:    4,
				LookupInstIdx:  1,
				ShapeID:        79,
				SlotOffset:     0,
				ProtoEpoch:     7,
				ExpectedFunc:   ObjectTagThreshold | 0x2300,
				CalleeBC:       0x3300,
				Callee:         addScalarCallee,
				CalleeFeedback: addScalarFB,
			}},
		},
		ProtoEpoch: 7,
	}

	cfg, err := buildCFG(caller)
	require.NoError(t, err)

	byCall, _ := prepareSpecInlines(cfg, callerFB)
	require.Contains(t, byCall, 4, "Color.addScalar with freshObj + nested limit() must inline")
	require.NotNil(t, byCall[4].freshObj)
	assert.Equal(t, colorShape, byCall[4].freshObj.shapeID)
	assert.True(t, byCall[4].freshObj.nestedCalls[20])
	assert.Equal(t, colorShape, byCall[4].preGuardArg[0], "block-0 read-only arg c1 must be pre-guarded once")

	out, err := CompileSpeculative(caller, DefaultABI(), Options{
		EnableArrayFastPath: true,
		EnableICFastPath:    true,
	}, callerFB)
	require.NoError(t, err)
	assert.Equal(t, 1, out.InlinedSites)
	validateSpecWasm(t, out.Wasm)
}

func TestEscapeRefcountedFieldsAndDelegatedGuardsWasmValid(t *testing.T) {
	t.Parallel()

	const pairShape uint32 = 55

	pairCtor := &qjsbc.Func{
		Kind:     qjsbc.FuncNormal,
		ArgCount: 2,
		VarCount: 1,
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpPushThis, PC: 0},
			{Op: qjsbc.OpPutLoc, A: 0, PC: 1},
			{Op: qjsbc.OpGetLoc, A: 0, PC: 2},
			{Op: qjsbc.OpGetArg, A: 0, PC: 3},
			{Op: qjsbc.OpPutField, Atom: testAtomX, PC: 4},
			{Op: qjsbc.OpGetLoc, A: 0, PC: 9},
			{Op: qjsbc.OpGetArg, A: 1, PC: 10},
			{Op: qjsbc.OpPutField, Atom: testAtomY, PC: 11},
			{Op: qjsbc.OpReturnUndef, PC: 16},
		},
	}

	// makePair(a, b) { return new Pair(a, b); } — args may be refcounted strings/objects!
	makePairCallee := &qjsbc.Func{
		Kind:     qjsbc.FuncNormal,
		ArgCount: 2,
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpGetVar, Atom: testAtomVec, PC: 0},
			{Op: qjsbc.OpDup, PC: 5},
			{Op: qjsbc.OpGetArg, A: 0, PC: 6},
			{Op: qjsbc.OpGetArg, A: 1, PC: 7},
			{Op: qjsbc.OpCallConstructor, A: 2, PC: 8},
			{Op: qjsbc.OpReturn, PC: 11},
		},
	}

	// Caller: var p = makePair(a, b); return p.x; (p.y is refcounted and must be freed!)
	caller := &qjsbc.Func{
		Kind:     qjsbc.FuncNormal,
		ArgCount: 2,
		VarCount: 1,
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpGetVar, Atom: testAtomAdd, PC: 0},
			{Op: qjsbc.OpGetArg, A: 0, PC: 5},
			{Op: qjsbc.OpGetArg, A: 1, PC: 6},
			{Op: qjsbc.OpCall, A: 2, PC: 7},
			{Op: qjsbc.OpPutLoc, A: 0, PC: 10},
			{Op: qjsbc.OpGetLoc, A: 0, PC: 11},
			{Op: qjsbc.OpGetField, Atom: testAtomX, PC: 12},
			{Op: qjsbc.OpReturn, PC: 17},
		},
	}

	fb := &SpecFeedback{
		Inlines: map[int][]SpecInlineTarget{
			3: {{
				Kind:           InlineGlobalFunc,
				CallInstIdx:    3,
				LookupInstIdx:  0,
				ShapeID:        1,
				GlobalObjShape: 2,
				SlotOffset:     0,
				ProtoEpoch:     5,
				ExpectedFunc:   ObjectTagThreshold | 0x2400,
				CalleeBC:       0x3400,
				Callee:         makePairCallee,
				CalleeFeedback: &SpecFeedback{
					Fields: map[int]SpecFieldFeedback{
						0: {ShapeID: 1, SlotOffset: 0, ProtoEpoch: 2, HolderPtr: 0},
					},
					Ctors: map[int]SpecCtorTarget{
						4: {
							ExpectedCtor:    ObjectTagThreshold | 0x6200,
							ProtoEpoch:      5,
							CtorBC:          0x7200,
							CtorFn:          pairCtor,
							ResultShapeID:   pairShape,
							CtorShapeID:     91,
							ProtoSlotOffset: 16,
							ExpectedProto:   ObjectTagThreshold | 0x1200,
							Delegated:       true,
							InitHolder:      0x1200,
							InitSlotOffset:  24,
							ExpectedInit:    ObjectTagThreshold | 0x6300,
							InitShapeID:     92,
							FnProto:         0x1300,
							ApplySlotOffset: 32,
							ExpectedApply:   ObjectTagThreshold | 0x6400,
						},
					},
					ProtoEpoch: 5,
				},
			}},
		},
		ProtoEpoch: 5,
	}

	cfg, err := buildCFG(caller)
	require.NoError(t, err)

	byCall, _ := prepareSpecInlines(cfg, fb)
	require.NotNil(t, byCall[3].vobjOut)
	assert.False(t, byCall[3].vobjOut.prod.allFieldsNum, "arbitrary arg fields must be treated as possibly-RC")
	require.NotNil(t, byCall[3].vobjOut.fusedRet)

	out, err := CompileSpeculative(caller, DefaultABI(), Options{
		EnableICFastPath: true,
	}, fb)
	require.NoError(t, err)
	assert.False(t, slices.Contains(out.Imports, "qjs_rt_call_ctor"),
		"non-escaping refcounted Pair in fused return tail must emit ZERO qjs_rt_call_ctor calls")
	validateSpecWasm(t, out.Wasm)
}
