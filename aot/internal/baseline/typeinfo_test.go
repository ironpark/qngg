package baseline

import (
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func analyzeNamedFunc(t *testing.T, rt *qngg.Runtime, src, funcName string) (*qjsbc.File, *qjsbc.Func, *funcTypeInfo) {
	t.Helper()

	bc, err := rt.Compile(src, qngg.WithFilename("typeinfo.js"))
	require.NoError(t, err)

	file, err := qjsbc.Decode(bc.Bytes(), qjsbc.Limits{})
	require.NoError(t, err)

	for _, fn := range file.Funcs() {
		if file.AtomString(fn.Name) != funcName {
			continue
		}

		cfg, err := buildCFG(fn)
		require.NoError(t, err)
		require.NoError(t, VerifyRefcount(cfg))

		locVarRef := make(map[int]int)
		if len(fn.VarDefs) == fn.ArgCount+fn.VarCount && fn.VarRefCount > 0 {
			for i := range fn.VarCount {
				if vd := fn.VarDefs[fn.ArgCount+i]; vd.IsCaptured {
					locVarRef[i] = vd.VarRefIdx
				}
			}
		}

		return file, fn, analyzeFuncTypes(cfg, locVarRef, nil)
	}

	t.Fatalf("function %q not found in bytecode", funcName)

	return nil, nil, nil
}

func varRepByName(t *testing.T, file *qjsbc.File, fn *qjsbc.Func, info *funcTypeInfo, name string) localRep {
	t.Helper()

	for i := range fn.VarCount {
		vd := fn.VarDefs[fn.ArgCount+i]
		if file.AtomString(vd.Name) == name {
			return info.varRep[i]
		}
	}

	t.Fatalf("local %q not found in %q", name, file.AtomString(fn.Name))

	return repAny
}

func TestTypeInferenceLocalPromotion(t *testing.T) {
	t.Parallel()

	src := `
		function bitwiseAndFloat(x, n) {
			var xl = x & 0x3fff;
			var xh = x >> 14;
			var sum = 0.0;
			for (var i = 0; i < n; i++) {
				sum = sum + (xl * xh) * 0.5;
			}
			return sum;
		}

		function arrayIndexAndCondInit(arr, flag) {
			var idx = 0;
			var maybe;
			if (flag) {
				maybe = 42;
			}
			var s = 0;
			for (; idx < arr.length; idx++) {
				s = s + (arr[idx] | 0);
			}
			return [s, maybe];
		}

		function capturedAndBigInt(a, b) {
			var cap = 1;
			var diff = a - b;
			var nonRC = a === b;
			function inner() { return cap; }
			return [inner(), diff, nonRC];
		}
	`

	rt, err := qngg.New()
	require.NoError(t, err)
	defer rt.Close()

	file, fn, info := analyzeNamedFunc(t, rt, src, "bitwiseAndFloat")
	assert.Equal(t, repI32, varRepByName(t, file, fn, info, "xl"))
	assert.Equal(t, repI32, varRepByName(t, file, fn, info, "xh"))
	assert.Equal(t, repF64, varRepByName(t, file, fn, info, "sum"))
	assert.Equal(t, repF64, varRepByName(t, file, fn, info, "i"))

	file, fn, info = analyzeNamedFunc(t, rt, src, "arrayIndexAndCondInit")
	assert.Equal(t, repNonRC, varRepByName(t, file, fn, info, "idx"))
	assert.Equal(t, repNonRC, varRepByName(t, file, fn, info, "maybe"))
	assert.Equal(t, repF64, varRepByName(t, file, fn, info, "s"))

	file, fn, info = analyzeNamedFunc(t, rt, src, "capturedAndBigInt")
	assert.Equal(t, repAny, varRepByName(t, file, fn, info, "cap"))
	assert.Equal(t, repAny, varRepByName(t, file, fn, info, "diff"))
	assert.Equal(t, repNonRC, varRepByName(t, file, fn, info, "nonRC"))
}

// TestTypeInferenceStoreMatchesLocalRep checks that every OpPutLoc/OpSetLoc
// into an unboxed repI32/repF64 local stores a value whose final stack type
// lives in the matching unboxed slot (emitPutOrSetLocTyped reads stackI32 or
// stackF64 unconditionally), including when the stored value comes from a
// local whose own representation makes it read less precisely than the
// representation-agnostic first pass assumed.
func TestTypeInferenceStoreMatchesLocalRep(t *testing.T) {
	t.Parallel()

	src := `
		function arrayKeyCopy(args, holders) {
			var argsIndex = -1, holdersIndex = -1, result = [];
			while (++argsIndex < 1) {}
			var offset = argsIndex;
			while (++holdersIndex < holders.length) {
				result[offset + holders[holdersIndex]] = args[argsIndex++];
			}
			return result;
		}

		function widenedCopy(n, c) {
			var i = 3;
			if (c) n = n + 1;
			var j = i;
			i = i + 0.5;
			return j + i + n;
		}

		function addAssignArrayKey(a, c) {
			var k = 0;
			while (++k < 1) {}
			var s = 0.5;
			if (c) s += k;
			return [s + a[k]];
		}
	`

	rt, err := qngg.New()
	require.NoError(t, err)
	defer rt.Close()

	check := func(name string) (*qjsbc.File, *qjsbc.Func, *funcTypeInfo) {
		file, fn, info := analyzeNamedFunc(t, rt, src, name)
		cfg, err := buildCFG(fn)
		require.NoError(t, err)

		for i, ci := range cfg.insts {
			op := ci.inst.Op
			if (op != qjsbc.OpPutLoc && op != qjsbc.OpSetLoc && op != qjsbc.OpAddLoc) || info.instIn[i] == nil {
				continue
			}

			// For OpAddLoc this is the right-hand side, which emitAddLoc's
			// repF64 fast path reads from stackF64.
			valT := info.instIn[i][ci.depth-1]

			switch info.varRep[ci.inst.A] {
			case repI32:
				assert.Equal(t, vtInt32, valT, "%s: inst %d %v stores %v into repI32 local %d", name, i, op, valT, ci.inst.A)
				assert.NotEqual(t, qjsbc.OpAddLoc, op, "%s: inst %d adds into repI32 local %d", name, i, ci.inst.A)
			case repF64:
				assert.True(t, valT.isNum(), "%s: inst %d %v stores %v into repF64 local %d", name, i, op, valT, ci.inst.A)
			}
		}

		return file, fn, info
	}

	// argsIndex stays boxed (array index), so its copy offset must too.
	file, fn, info := check("arrayKeyCopy")
	assert.Equal(t, repNonRC, varRepByName(t, file, fn, info, "argsIndex"))
	assert.Equal(t, repNonRC, varRepByName(t, file, fn, info, "offset"))

	// i is widened to repF64, so its int32 copy j becomes repF64 too.
	file, fn, info = check("widenedCopy")
	assert.Equal(t, repF64, varRepByName(t, file, fn, info, "i"))
	assert.Equal(t, repF64, varRepByName(t, file, fn, info, "j"))

	// s += k adds the boxed array-index local k, so s must stay boxed.
	file, fn, info = check("addAssignArrayKey")
	assert.Equal(t, repNonRC, varRepByName(t, file, fn, info, "k"))
	assert.Equal(t, repNonRC, varRepByName(t, file, fn, info, "s"))
}

// TestTypeInferenceLocalRepFitsWrites checks that every value stored into an
// unboxed local has a stack type that fits the local's representation, even
// when the stored value is read from a local whose own representation lost
// the flow-sensitive type pass 1 chose the representation from: a repNonRC
// array index (recast's guessTabWidth) or a repF64 local holding an int32.
// Codegen reads stackI32/stackF64 for such stores, which an ill-typed value
// never wrote.
func TestTypeInferenceLocalRepFitsWrites(t *testing.T) {
	t.Parallel()

	src := `
		function guessTabWidth(diffs) {
			var counts = [];
			for (var i = 0; i < diffs.length; ++i) counts[diffs[i]] = ~~counts[diffs[i]] + 1;
			var maxCount = -1, result = 2;
			for (var w = 1; w < counts.length; w += 1) {
				if (counts[w] > maxCount) { maxCount = counts[w]; result = w; }
			}
			return result;
		}

		function floatToInt(c) {
			var x = 7;
			var z = c | 0;
			var y = x;
			x = 0.5;
			return [y, x, z];
		}

		function chained(a) {
			var i = 0, j = 0, k = 0;
			for (; i < a.length; i++) a[i];
			j = i;
			k = j;
			return k + 1;
		}
	`

	rt, err := qngg.New()
	require.NoError(t, err)
	defer rt.Close()

	for _, name := range []string{"guessTabWidth", "floatToInt", "chained"} {
		file, fn, info := analyzeNamedFunc(t, rt, src, name)
		cfg, err := buildCFG(fn)
		require.NoError(t, err)

		for i, ci := range cfg.insts {
			if ci.inst.Op != qjsbc.OpPutLoc && ci.inst.Op != qjsbc.OpSetLoc {
				continue
			}

			idx := int(ci.inst.A)
			in := info.instIn[i]
			require.NotEmpty(t, in)
			valT := in[len(in)-1]
			local := file.AtomString(fn.VarDefs[fn.ArgCount+idx].Name)

			switch info.varRep[idx] {
			case repI32:
				assert.Equal(t, vtInt32, valT, "%s: store into repI32 local %q at inst %d", name, local, i)
			case repF64:
				assert.True(t, valT.isNum(), "%s: store of type %d into repF64 local %q at inst %d", name, valT, local, i)
			default:
			}
		}
	}

	file, fn, info := analyzeNamedFunc(t, rt, src, "guessTabWidth")
	assert.Equal(t, repNonRC, varRepByName(t, file, fn, info, "result"))

	file, fn, info = analyzeNamedFunc(t, rt, src, "floatToInt")
	assert.Equal(t, repF64, varRepByName(t, file, fn, info, "x"))
	assert.Equal(t, repF64, varRepByName(t, file, fn, info, "y"))
	assert.Equal(t, repI32, varRepByName(t, file, fn, info, "z"))
}
