package rtmod

import (
	"sync"
	"testing"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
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
	assert.Equal(t, rtabi.BoxFloat64(0.0), tmplColor.Fields[0].ConstVal)
	assert.Equal(t, CtorFieldConst, tmplColor.Fields[1].SrcKind)
	assert.Equal(t, rtabi.BoxInt32(0), tmplColor.Fields[1].ConstVal)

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
	assert.Equal(t, rtabi.BoxInt32(7), tmplTer.Fields[1].ConstVal)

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
