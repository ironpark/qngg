package baseline

import (
	"slices"
	"testing"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/internal/wasmengine"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func validateBaselineWasm(t *testing.T, wasm []byte) {
	t.Helper()

	require.NoError(t, wasmtime.LoadError())

	eng := wasmengine.NewEngine()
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
				ExpectedFunc:  rtabi.ObjectTagThreshold | 0x4000,
				CalleeBC:      0x5000,
				Callee:        callee,
			}},
		},
		ProtoEpoch: 3,
	}

	t.Run("with primitive string length ABI", func(t *testing.T) {
		t.Parallel()

		abi := rtabi.DefaultABI()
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

		abi := rtabi.DefaultABI()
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
				ExpectedFunc:  rtabi.ObjectTagThreshold | 0x4100,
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

	out, err := CompileSpeculative(caller, rtabi.DefaultABI(), Options{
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

			out, err := CompileSpeculative(caller, rtabi.DefaultABI(), Options{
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
						ExpectedFunc:  rtabi.ObjectTagThreshold | 0x4200,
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

// inlineGlobalCallSpec returns feedback inlining callee at the
// `get_var f; <args>; call argc` site callIdx of a caller.
func inlineGlobalCallSpec(callIdx int, callee *qjsbc.Func, calleeFB *SpecFeedback) *SpecFeedback {
	return &SpecFeedback{
		Inlines: map[int][]SpecInlineTarget{
			callIdx: {{
				Kind:           InlineGlobalFunc,
				CallInstIdx:    callIdx,
				LookupInstIdx:  0,
				ShapeID:        93,
				SlotOffset:     8,
				ProtoEpoch:     2,
				ExpectedFunc:   rtabi.ObjectTagThreshold | 0x4300,
				CalleeBC:       0x5300,
				Callee:         callee,
				CalleeFeedback: calleeFB,
			}},
		},
		ProtoEpoch: 2,
	}
}

func TestUnifiedInlinePutArrayElValidates(t *testing.T) {
	t.Parallel()

	// Caller: function run(a, i, v) { return put(a, i, v); }
	caller := &qjsbc.Func{
		Kind:     qjsbc.FuncNormal,
		ArgCount: 3,
		Insts: []qjsbc.Inst{
			{Op: qjsbc.OpGetVar, Atom: 16, PC: 0},
			{Op: qjsbc.OpGetArg, A: 0, PC: 5},
			{Op: qjsbc.OpGetArg, A: 1, PC: 6},
			{Op: qjsbc.OpGetArg, A: 2, PC: 7},
			{Op: qjsbc.OpCall, A: 3, PC: 8},
			{Op: qjsbc.OpReturn, PC: 11},
		},
	}

	// function put(a, i, v) { a[i] = v; }
	storeArgs := []qjsbc.Inst{
		{Op: qjsbc.OpGetArg, A: 0, PC: 0},
		{Op: qjsbc.OpGetArg, A: 1, PC: 1},
		{Op: qjsbc.OpGetArg, A: 2, PC: 2},
		{Op: qjsbc.OpPutArrayEl, PC: 3},
	}

	for _, tc := range []struct {
		name    string
		insts   []qjsbc.Inst
		fields  map[int]SpecFieldFeedback
		noTA    bool
		inlined int
	}{
		{
			name:    "borrowed arg receiver",
			insts:   append(slices.Clone(storeArgs), qjsbc.Inst{Op: qjsbc.OpReturnUndef, PC: 4}),
			inlined: 1,
		},
		{
			name:    "without TypedArray ABI",
			insts:   append(slices.Clone(storeArgs), qjsbc.Inst{Op: qjsbc.OpReturnUndef, PC: 4}),
			noTA:    true,
			inlined: 1,
		},
		{
			// function put(a, i, v) { a.arr[i] = v * 2; return i; }
			// (owned receiver, unboxed f64 value, read of an argument after the store)
			name: "owned field receiver",
			insts: []qjsbc.Inst{
				{Op: qjsbc.OpGetArg, A: 0, PC: 0},
				{Op: qjsbc.OpGetField, Atom: 200, PC: 1},
				{Op: qjsbc.OpGetArg, A: 1, PC: 6},
				{Op: qjsbc.OpGetArg, A: 2, PC: 7},
				{Op: qjsbc.OpPushI32, A: 2, PC: 8},
				{Op: qjsbc.OpMul, PC: 13},
				{Op: qjsbc.OpPutArrayEl, PC: 14},
				{Op: qjsbc.OpGetArg, A: 1, PC: 15},
				{Op: qjsbc.OpReturn, PC: 16},
			},
			fields:  map[int]SpecFieldFeedback{0: {ShapeID: 61, SlotOffset: 0}},
			inlined: 1,
		},
		{
			// function put(a, i, v) { a[i] = v; return a[i]; }: a read that may
			// abort after the store breaks No-Throw-After-Mutation.
			name: "array read after store rejected",
			insts: append(slices.Clone(storeArgs),
				qjsbc.Inst{Op: qjsbc.OpGetArg, A: 0, PC: 4},
				qjsbc.Inst{Op: qjsbc.OpGetArg, A: 1, PC: 5},
				qjsbc.Inst{Op: qjsbc.OpGetArrayEl, PC: 6},
				qjsbc.Inst{Op: qjsbc.OpReturn, PC: 7},
			),
			inlined: 0,
		},
		{
			// function put(a, i, v) { a[i] = v; a[i] = v; }
			name: "second store rejected",
			insts: append(slices.Clone(storeArgs),
				qjsbc.Inst{Op: qjsbc.OpGetArg, A: 0, PC: 4},
				qjsbc.Inst{Op: qjsbc.OpGetArg, A: 1, PC: 5},
				qjsbc.Inst{Op: qjsbc.OpGetArg, A: 2, PC: 6},
				qjsbc.Inst{Op: qjsbc.OpPutArrayEl, PC: 7},
				qjsbc.Inst{Op: qjsbc.OpReturnUndef, PC: 8},
			),
			inlined: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			callee := &qjsbc.Func{Kind: qjsbc.FuncNormal, ArgCount: 3, Insts: tc.insts}

			var calleeFB *SpecFeedback
			if tc.fields != nil {
				calleeFB = &SpecFeedback{Fields: tc.fields, ProtoEpoch: 2}
			}

			abi := rtabi.DefaultABI()
			require.True(t, abi.HasFastArrayIntrinsic())

			if tc.noTA {
				abi.ClassUint8CArray = 0
			}

			out, err := CompileSpeculative(caller, abi, Options{
				EnableArrayFastPath: true,
				EnableICFastPath:    true,
			}, inlineGlobalCallSpec(4, callee, calleeFB))
			require.NoError(t, err)
			assert.Equal(t, tc.inlined, out.InlinedSites)
			validateBaselineWasm(t, out.Wasm)
		})
	}
}

func TestCFuncF64IntrinsicValidates(t *testing.T) {
	t.Parallel()

	const (
		ffSig  = uint64(CProtoFF)<<40 | 1<<32 | 0x0123
		fffSig = uint64(CProtoFFF)<<40 | 2<<32 | 0x0456
	)

	// function run(x, y) { return Math.pow(x, y); } with argc arguments.
	methodCaller := func(argc int) *qjsbc.Func {
		insts := []qjsbc.Inst{
			{Op: qjsbc.OpGetVar, Atom: 17, PC: 0},
			{Op: qjsbc.OpGetField2, Atom: 18, PC: 5},
		}
		for i := range argc {
			insts = append(insts, qjsbc.Inst{Op: qjsbc.OpGetArg, A: int32(i), PC: 10 + i})
		}

		insts = append(insts,
			qjsbc.Inst{Op: qjsbc.OpCallMethod, A: int32(argc), PC: 10 + argc},
			qjsbc.Inst{Op: qjsbc.OpReturn, PC: 13 + argc},
		)

		return &qjsbc.Func{Kind: qjsbc.FuncNormal, ArgCount: 2, Insts: insts}
	}

	intrSpec := func(kind SpecIntrinsicKind, callIdx, lookupIdx int, sig uint64) map[int]SpecIntrinsicTarget {
		return map[int]SpecIntrinsicTarget{
			callIdx: {
				Kind:          kind,
				CallInstIdx:   callIdx,
				LookupInstIdx: lookupIdx,
				LookupKind:    InlineOwnMethod,
				ShapeID:       71,
				SlotOffset:    24,
				ProtoEpoch:    2,
				ExpectedFunc:  rtabi.ObjectTagThreshold | 0x6100,
				ExpectedCFunc: sig,
			},
		}
	}

	for _, tc := range []struct {
		name  string
		kind  SpecIntrinsicKind
		argc  int
		sig   uint64
		sites int
	}{
		{"pow", IntrinsicCFuncFFF, 2, fffSig, 1},
		{"sin", IntrinsicCFuncFF, 1, ffSig, 1},
		{"pow with one argument", IntrinsicCFuncFFF, 1, fffSig, 0},
		{"sin with two arguments", IntrinsicCFuncFF, 2, ffSig, 0},
		{"cproto mismatch", IntrinsicCFuncFFF, 2, ffSig, 0},
		{"generic cproto", IntrinsicCFuncFF, 1, 0x0123, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			out, err := CompileSpeculative(methodCaller(tc.argc), rtabi.DefaultABI(), Options{
				EnableArrayFastPath: true,
				EnableICFastPath:    true,
			}, &SpecFeedback{Intrinsics: intrSpec(tc.kind, 2+tc.argc, 1, tc.sig), ProtoEpoch: 2})
			require.NoError(t, err)
			assert.Equal(t, tc.sites, out.IntrinsicSites)
			validateBaselineWasm(t, out.Wasm)
		})
	}

	t.Run("inside inlined callee", func(t *testing.T) {
		t.Parallel()

		// function shade(x) { return 0.5 * Math.pow(x, 0.5); }
		callee := &qjsbc.Func{
			Kind:     qjsbc.FuncNormal,
			ArgCount: 1,
			Insts: []qjsbc.Inst{
				{Op: qjsbc.OpPushConst, A: 0, PC: 0},
				{Op: qjsbc.OpGetVar, Atom: 17, PC: 5},
				{Op: qjsbc.OpGetField2, Atom: 18, PC: 10},
				{Op: qjsbc.OpGetArg, A: 0, PC: 15},
				{Op: qjsbc.OpPushConst, A: 0, PC: 16},
				{Op: qjsbc.OpCallMethod, A: 2, PC: 21},
				{Op: qjsbc.OpMul, PC: 24},
				{Op: qjsbc.OpReturn, PC: 25},
			},
			CPool: []qjsbc.Const{{Kind: qjsbc.ConstFloat64, Num: 0.5}},
		}

		// function run(x) { return shade(x); }
		caller := &qjsbc.Func{
			Kind:     qjsbc.FuncNormal,
			ArgCount: 1,
			Insts: []qjsbc.Inst{
				{Op: qjsbc.OpGetVar, Atom: 19, PC: 0},
				{Op: qjsbc.OpGetArg, A: 0, PC: 5},
				{Op: qjsbc.OpCall, A: 1, PC: 6},
				{Op: qjsbc.OpReturn, PC: 9},
			},
		}

		calleeFB := &SpecFeedback{
			Fields: map[int]SpecFieldFeedback{
				0: {ShapeID: 81, SlotOffset: 0},
				1: {ShapeID: 71, SlotOffset: 24},
			},
			Intrinsics: intrSpec(IntrinsicCFuncFFF, 5, 2, fffSig),
			ProtoEpoch: 2,
		}

		abi := rtabi.DefaultABI()
		prep, ok := validateInlineTargetWithABI(&inlineGlobalCallSpec(2, callee, calleeFB).Inlines[2][0], 0, 2, &abi)
		require.True(t, ok)
		require.Contains(t, prep.intrinsics, 5)
		assert.False(t, prep.hasMutation)

		out, err := CompileSpeculative(caller, rtabi.DefaultABI(), Options{
			EnableArrayFastPath: true,
			EnableICFastPath:    true,
		}, inlineGlobalCallSpec(2, callee, calleeFB))
		require.NoError(t, err)
		assert.Equal(t, 1, out.InlinedSites)
		validateBaselineWasm(t, out.Wasm)
	})
}
