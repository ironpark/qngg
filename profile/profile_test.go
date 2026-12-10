package profile_test

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/profile"
)

func TestParseSymbols(t *testing.T) {
	syms, err := profile.LoadSymbols("testdata/qjs.symbols")
	require.NoError(t, err)
	require.Equal(t, map[uint32]string{
		0: "_start",
		1: "JS_CallInternal.llvm.123",
		2: "qjs_rt_get_field",
		3: "dlmalloc",
		4: "JS_GetPropertyInternal.llvm.9",
	}, syms)

	for _, bad := range []string{"x:foo\n", "12\n", "3:\n"} {
		_, err := profile.ParseSymbols(strings.NewReader(bad))
		require.Error(t, err, bad)
	}

	require.Equal(t, "JS_CallInternal", profile.CleanName("JS_CallInternal.llvm.123"))
	require.Equal(t, "js_free", profile.CleanName("js_free"))
}

func fixture(t *testing.T) ([]byte, []qngg.ProfileModule, profile.Options) {
	t.Helper()

	data, err := os.ReadFile("testdata/fixture.json")
	require.NoError(t, err)

	syms, err := profile.LoadSymbols("testdata/qjs.symbols")
	require.NoError(t, err)

	mods := []qngg.ProfileModule{
		{Name: "qjs", Kind: "qjs"},
		{Name: "aot#1", Kind: "aot", Funcs: map[uint32]string{0: "run richards.js:10"}},
	}

	return data, mods, profile.Options{QJSSymbols: syms}
}

func TestAnalyze(t *testing.T) {
	data, mods, opts := fixture(t)

	rep, err := profile.Analyze(data, mods, opts)
	require.NoError(t, err)
	require.Equal(t, 8, rep.Samples)
	require.Equal(t, 1, rep.Empty)

	self := map[string]int{}
	total := map[string]int{}

	for _, f := range rep.Funcs {
		self[f.Module+" "+f.Name] = f.Self
		total[f.Module+" "+f.Name] = f.Total
	}

	require.Equal(t, map[string]int{
		"qjs JS_CallInternal":      0,
		"aot#1 run richards.js:10": 2,
		"qjs qjs_rt_get_field":     1,
		"qjs dlmalloc":             2,
		"qjs <wasm function 7>":    1,
		"aot#1 <wasm function 4>":  1,
	}, self)
	require.Equal(t, 7, total["qjs JS_CallInternal"])
	require.Equal(t, 6, total["aot#1 run richards.js:10"])
	require.Equal(t, "aot#1 run richards.js:10", rep.Funcs[0].Module+" "+rep.Funcs[0].Name, "ties sort by total")

	cats := map[string][2]int{}
	for _, c := range rep.Categories {
		cats[c.Category] = [2]int{c.Self, c.Total}
	}

	require.Equal(t, map[string][2]int{
		profile.CatAOTTier1:     {3, 7},
		profile.CatAOTRuntime:   {1, 3},
		profile.CatAllocator:    {2, 2},
		profile.CatUnsymbolized: {1, 1},
		profile.CatInterpreter:  {0, 7},
	}, cats)

	js := map[string]int{}
	for _, f := range rep.JSFuncs {
		js[f.Name] = f.Self
	}

	require.Equal(t, map[string]int{
		"run richards.js:10": 6,
		"<wasm function 4>":  1,
		"(no AOT frame)":     1,
	}, js)

	var buf bytes.Buffer
	require.NoError(t, rep.WriteText(&buf, 3))
	require.Contains(t, buf.String(), "run richards.js:10")
	require.Contains(t, buf.String(), profile.CatAllocator)
}

func TestAnalyzeUnknownModule(t *testing.T) {
	data, _, _ := fixture(t)

	// Without module descriptions or symbols nothing is named, and frames of
	// modules the report does not know are categorized as unknown.
	rep, err := profile.Analyze(data, []qngg.ProfileModule{{Name: "qjs", Kind: "qjs"}}, profile.Options{})
	require.NoError(t, err)

	cats := map[string]int{}
	for _, c := range rep.Categories {
		cats[c.Category] = c.Self
	}

	require.Equal(t, map[string]int{profile.CatUnknown: 3, profile.CatUnsymbolized: 4}, cats)
}

func TestSymbolize(t *testing.T) {
	data, mods, opts := fixture(t)

	out, err := profile.Symbolize(data, mods, opts)
	require.NoError(t, err)

	var prof struct {
		Meta    map[string]any `json:"meta"`
		Threads []struct {
			StringArray []string `json:"stringArray"`
			FuncTable   struct {
				Name []int  `json:"name"`
				IsJS []bool `json:"isJS"`
			} `json:"funcTable"`
		} `json:"threads"`
	}
	require.NoError(t, json.Unmarshal(out, &prof))
	require.Equal(t, "qngg", prof.Meta["product"])

	th := prof.Threads[0]
	names := make([]string, len(th.FuncTable.Name))

	for i, idx := range th.FuncTable.Name {
		names[i] = th.StringArray[idx]
	}

	require.Equal(t, []string{
		"JS_CallInternal", "run richards.js:10", "qjs_rt_get_field", "dlmalloc",
		"<wasm function 7>", "<wasm function 4>",
	}, names)
	require.Equal(t, []bool{false, true, false, false, false, true}, th.FuncTable.IsJS)

	// A symbolized profile analyzes the same.
	before, err := profile.Analyze(data, mods, opts)
	require.NoError(t, err)
	after, err := profile.Analyze(out, mods, opts)
	require.NoError(t, err)
	require.Equal(t, before, after)
}
