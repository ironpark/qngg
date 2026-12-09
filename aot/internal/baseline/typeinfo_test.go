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
