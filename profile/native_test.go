package profile_test

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/profile"
)

// nativeMods are the modules of the runtime that wrote testdata/native/perf.map.
var nativeMods = []qngg.ProfileModule{
	{Name: "qjs", Kind: "qjs", FuncImports: 2, NumFuncs: 3},
	{Name: "aot#1", Kind: "aot", FuncImports: 1, NumFuncs: 2,
		Funcs: map[uint32]string{0: "work loop.js:3", 1: "$helper"}},
	{Name: "spec#1", Kind: "spec", FuncImports: 1, NumFuncs: 1, Funcs: map[uint32]string{0: "step loop.js:2"}},
	{Name: "libm", Kind: "companion", FuncImports: 2, NumFuncs: 2, Funcs: map[uint32]string{0: "sin", 1: "cos"}},
	{Name: "spec#2", Kind: "spec", FuncImports: 1, NumFuncs: 1, Funcs: map[uint32]string{0: "other x.js:1"}},
}

func loadPerfMap(t *testing.T) *profile.PerfMap {
	t.Helper()

	f, err := os.Open("testdata/native/perf.map")
	require.NoError(t, err)

	defer f.Close()

	pm, err := profile.ParsePerfMap(f)
	require.NoError(t, err)

	return pm
}

func TestParsePerfMap(t *testing.T) {
	pm := loadPerfMap(t)

	type seg struct {
		funcs, first int
		stale        bool
	}

	var got []seg
	for _, s := range pm.Segments {
		got = append(got, seg{s.Funcs, s.FirstIndex, s.Stale})
	}

	require.Equal(t, []seg{
		{3, 2, false}, // qjs
		{2, 1, false}, // aot#1
		{1, 1, true},  // spec#1, freed: spec#2 took its addresses
		{2, 2, false}, // libm, whose first function is named
		{1, 1, false}, // spec#2
		{1, 7, false}, // a module the runtime does not list
	}, got)

	require.Equal(t, 1, pm.Bind(nativeMods), "one unbound segment")

	var names []string
	for _, s := range pm.Segments {
		names = append(names, s.Module)
	}

	require.Equal(t, []string{"qjs", "aot#1", "spec#1", "libm", "spec#2", ""}, names)

	for _, tc := range []struct {
		addr   uint64
		module string
		name   string
		fn     int
	}{
		{0x1045, "qjs", "wasm[0]::function[3]", 1},
		{0x1100, "qjs", "wasmtime_builtin_memory_copy", -1},
		{0x20035, "aot#1", "wasm[0]::function[2]", 1},
		{0x30005, "spec#2", "wasm[0]::function[1]", 0},
		{0x40005, "libm", "sin", 0},
		{0x40025, "libm", "wasm[0]::function[3]", 1},
		{0x50005, "", "wasm[0]::function[7]", 0},
	} {
		sym, ok := pm.Lookup(tc.addr)
		require.True(t, ok, "%#x", tc.addr)
		require.Equal(t, profile.PerfSymbol{Module: tc.module, Kind: sym.Kind, Name: tc.name, Func: tc.fn}, sym, "%#x", tc.addr)
	}

	for _, addr := range []uint64{0, 0xfff, 0x1160, 0x2005f + 0x100, 0x60000} {
		_, ok := pm.Lookup(addr)
		require.False(t, ok, "%#x", addr)
	}

	_, err := profile.ParsePerfMap(strings.NewReader("0x1000 zz name\n"))
	require.Error(t, err)
}

func loadNative(t *testing.T, path string, parse func(*os.File) ([]profile.NativeStack, error)) *profile.NativeReport {
	t.Helper()

	f, err := os.Open(path)
	require.NoError(t, err)

	defer f.Close()

	stacks, err := parse(f)
	require.NoError(t, err)

	pm := loadPerfMap(t)
	pm.Bind(nativeMods)

	syms, err := profile.LoadSymbols("testdata/qjs.symbols")
	require.NoError(t, err)

	return profile.AnalyzeNative(stacks, pm, nativeMods, profile.Options{QJSSymbols: syms})
}

func selfOf(stats []profile.FuncStat) map[string]int {
	m := map[string]int{}
	for _, f := range stats {
		m[f.Module+" "+f.Name] = f.Self
	}

	return m
}

func catSelf(stats []profile.CategoryStat) map[string]int {
	m := map[string]int{}
	for _, c := range stats {
		m[c.Category] = c.Self
	}

	return m
}

func TestAnalyzeMacSample(t *testing.T) {
	rep := loadNative(t, "testdata/native/mac.sample", func(f *os.File) ([]profile.NativeStack, error) {
		return profile.ParseMacSample(f)
	})

	require.Equal(t, 18, rep.Total)
	require.Equal(t, 4, rep.Idle)
	require.Equal(t, 8, rep.Samples)

	require.Equal(t, map[string]int{
		"aot#1 $helper":                     3,
		"aot#1 work loop.js:3":              0,
		"host wasmtime_builtin_memory_copy": 2,
		"spec#2 other x.js:1":               1,
		"qjs JS_CallInternal":               1,
		"qjs _start":                        1,
	}, selfOf(rep.Funcs))

	require.Equal(t, map[string]int{
		"aot#1 work loop.js:3": 3,
		"spec#2 other x.js:1":  4,
		" (no AOT frame)":      1,
	}, selfOf(rep.JSFuncs))

	cats := catSelf(rep.Categories)
	require.Equal(t, 3, cats[profile.CatAOTTier1])
	require.Equal(t, 1, cats[profile.CatAOTSpec])
	require.Equal(t, 2, cats[profile.CatHost])
	require.Equal(t, 1, cats[profile.CatInterpreter])

	require.Equal(t, map[string]int{profile.BackgroundCompile: 3, profile.BackgroundGoGC: 3}, catSelf(rep.Background))
	require.Equal(t, map[string]int{
		"host cranelift_codegen::compile": 3,
		"host runtime.scanobject":         3,
	}, selfOf(rep.BackgroundFuncs))

	var sb strings.Builder
	require.NoError(t, rep.WriteText(&sb, 5))
	require.Contains(t, sb.String(), "wasmtime_builtin_memory_copy")
}

func TestAnalyzePerfScript(t *testing.T) {
	rep := loadNative(t, "testdata/native/perf.script", func(f *os.File) ([]profile.NativeStack, error) {
		return profile.ParsePerfScript(f)
	})

	require.Equal(t, 5, rep.Total)
	require.Equal(t, 0, rep.Idle)
	require.Equal(t, 3, rep.Samples)

	require.Equal(t, map[string]int{
		"aot#1 $helper":                     1,
		"aot#1 work loop.js:3":              0,
		"host wasmtime_builtin_memory_copy": 1,
		"host (unknown)":                    1,
		"spec#2 other x.js:1":               0,
		"qjs JS_CallInternal":               0,
		"qjs _start":                        0,
	}, selfOf(rep.Funcs))

	require.Equal(t, map[string]int{
		"aot#1 work loop.js:3": 1,
		"spec#2 other x.js:1":  1,
		" (no AOT frame)":      1,
	}, selfOf(rep.JSFuncs))

	require.Equal(t, map[string]int{profile.BackgroundCompile: 1, profile.BackgroundGoGC: 1}, catSelf(rep.Background))
	require.Equal(t, map[string]int{
		"host cranelift_codegen::machinst::compile::compile": 1,
		"host runtime.scanobject":                            1,
	}, selfOf(rep.BackgroundFuncs))
}

func TestParseNativeErrors(t *testing.T) {
	_, err := profile.ParseMacSample(strings.NewReader("no call graph here\n"))
	require.Error(t, err)

	_, err = profile.ParsePerfScript(strings.NewReader(""))
	require.Error(t, err)
}

func TestRustPath(t *testing.T) {
	for in, want := range map[string]string{
		"_RNvMs8_NtCs2zXiwTEqucU_10rayon_core8registryNtB5_12WorkerThread15wait_until_cold": "rayon_core::registry::WorkerThread::wait_until_cold",
		"runtime.mallocgc": "runtime.mallocgc",
		"_R":               "_R",
	} {
		require.Equal(t, want, profile.RustPath(in), in)
	}
}
