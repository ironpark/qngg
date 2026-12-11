package aot

import (
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/ironpark/qngg/aot/internal/wasmgen"
	"github.com/ironpark/qngg/internal/wasmengine"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
	"github.com/stretchr/testify/require"
)

var (
	cacheTestEngineOnce sync.Once
	cacheTestEngineVal  *wasmtime.Engine
)

// cacheTestEngine returns an engine configured like the runtime's.
func cacheTestEngine(t testing.TB) *wasmtime.Engine {
	t.Helper()
	require.NoError(t, wasmtime.LoadError())

	cacheTestEngineOnce.Do(func() {
		cfg := wasmengine.NewConfig()
		cfg.SetEpochInterruption(true)
		cfg.SetWasmBulkMemory(true)
		cfg.SetWasmTailCall(true)
		cacheTestEngineVal = wasmtime.NewEngineWithConfig(cfg)
	})

	return cacheTestEngineVal
}

const cacheTestProfile = "test-profile epoch=1 bulk=1 tail=1"

// cacheTestWAT renders a module in the layout wasmgen generates. Tests change
// single fields to produce modules whose ABI deviates in one way.
type cacheTestWAT struct {
	imports []string
	memory  string
	heap    string
	bail    string
	enter   string
	funcs   []string
}

func (w cacheTestWAT) String() string {
	parts := []string{"(module"}
	parts = append(parts, w.imports...)
	parts = append(parts, w.memory, w.heap, w.bail, w.enter)
	parts = append(parts, w.funcs...)

	return strings.Join(parts, "\n  ") + ")"
}

func (w cacheTestWAT) wasm(t testing.TB) []byte {
	t.Helper()

	b, err := wasmtime.Wat2Wasm(w.String())
	require.NoError(t, err, "WAT:\n%s", w)

	return b
}

// cacheTestModuleA is the default fixture; cacheTestManifestA is its ABI.
func cacheTestModuleA() cacheTestWAT {
	return cacheTestWAT{
		imports: []string{
			`(import "env" "fmod" (func (param f64 f64) (result f64)))`,
			`(import "env" "to_int32_slow" (func (param f64) (result i32)))`,
		},
		memory: `(memory (export "$mem") 1 32768)`,
		heap:   `(global (export "$heap") (mut i32) (i32.const 16))`,
		bail:   `(global (export "$bail") (mut i32) (i32.const 0))`,
		// The ABI check sees types only, so the fixture's body is empty; that
		// keeps the variants below valid modules.
		enter: `(func (export "$enter") (param i32))`,
		funcs: []string{
			`(func (export "f0") (param f64 f64) (result f64) local.get 0 local.get 1 f64.add)`,
			`(func (export "f1") (param i32 i32 f64) (result i32) local.get 1)`,
			`(func (export "f2"))`,
		},
	}
}

func cacheTestSig(params []wasmgen.ValType, results ...wasmgen.ValType) wasmgen.FuncSig {
	return wasmgen.FuncSig{Params: params, Results: results}
}

func cacheTestVals(ts ...wasmgen.ValType) []wasmgen.ValType { return ts }

func cacheTestManifestA() *wasmgen.Manifest {
	return &wasmgen.Manifest{
		Imports: []wasmgen.Import{
			{Name: "fmod", Sig: cacheTestSig(cacheTestVals(wasmgen.F64, wasmgen.F64), wasmgen.F64)},
			{Name: "to_int32_slow", Sig: cacheTestSig(cacheTestVals(wasmgen.F64), wasmgen.I32)},
		},
		Funcs: []wasmgen.FuncExport{
			{Name: "f0", Index: 0, Sig: cacheTestSig(cacheTestVals(wasmgen.F64, wasmgen.F64), wasmgen.F64)},
			{Name: "f1", Index: 1, Sig: cacheTestSig(cacheTestVals(wasmgen.I32, wasmgen.I32, wasmgen.F64), wasmgen.I32)},
			{Name: "f2", Index: 2, Sig: cacheTestSig(nil)},
		},
	}
}

// cacheTestModuleB is a different, valid module with its own manifest.
func cacheTestModuleB() cacheTestWAT {
	w := cacheTestModuleA()
	w.imports = nil
	w.funcs = []string{`(func (export "f0") (param f64) (result f64) local.get 0)`}

	return w
}

func cacheTestManifestB() *wasmgen.Manifest {
	return &wasmgen.Manifest{
		Funcs: []wasmgen.FuncExport{{Name: "f0", Index: 0, Sig: cacheTestSig(cacheTestVals(wasmgen.F64), wasmgen.F64)}},
	}
}

func cacheTestCompile(t testing.TB, eng *wasmtime.Engine, wasm []byte) *wasmtime.Module {
	t.Helper()

	mod, err := wasmtime.NewModule(eng, wasm)
	require.NoError(t, err)
	t.Cleanup(mod.Close)

	return mod
}

// cacheTestABIVariants are modules that differ from cacheTestModuleA in exactly one ABI
// aspect, so each must fail checkModuleABI against cacheTestManifestA.
func cacheTestABIVariants() map[string]cacheTestWAT {
	v := map[string]func(w *cacheTestWAT){
		"extra function export": func(w *cacheTestWAT) {
			w.funcs = append(w.funcs, `(func (export "f3"))`)
		},
		"missing function export": func(w *cacheTestWAT) { w.funcs = w.funcs[:2] },
		"renamed function export": func(w *cacheTestWAT) {
			w.funcs[2] = `(func (export "g2"))`
		},
		"param type differs": func(w *cacheTestWAT) {
			w.funcs[0] = `(func (export "f0") (param f64 f32) (result f64) local.get 0)`
		},
		"param count differs": func(w *cacheTestWAT) {
			w.funcs[0] = `(func (export "f0") (param f64) (result f64) local.get 0)`
		},
		"result type differs": func(w *cacheTestWAT) {
			w.funcs[0] = `(func (export "f0") (param f64 f64) (result i32) i32.const 0)`
		},
		"result missing": func(w *cacheTestWAT) {
			w.funcs[1] = `(func (export "f1") (param i32 i32 f64))`
		},
		"extra result": func(w *cacheTestWAT) {
			w.funcs[2] = `(func (export "f2") (result i32) i32.const 0)`
		},
		"memory max differs": func(w *cacheTestWAT) { w.memory = `(memory (export "$mem") 1 16384)` },
		"memory min differs": func(w *cacheTestWAT) { w.memory = `(memory (export "$mem") 2 32768)` },
		"memory unbounded":   func(w *cacheTestWAT) { w.memory = `(memory (export "$mem") 1)` },
		"memory renamed":     func(w *cacheTestWAT) { w.memory = `(memory (export "memory") 1 32768)` },
		"memory not exported": func(w *cacheTestWAT) {
			w.memory = `(memory 1 32768)`
		},
		"heap immutable": func(w *cacheTestWAT) { w.heap = `(global (export "$heap") i32 (i32.const 16))` },
		"bail is i64":    func(w *cacheTestWAT) { w.bail = `(global (export "$bail") (mut i64) (i64.const 0))` },
		"bail is a function": func(w *cacheTestWAT) {
			w.bail = `(func (export "$bail"))`
		},
		"enter missing":         func(w *cacheTestWAT) { w.enter = `` },
		"enter renamed":         func(w *cacheTestWAT) { w.enter = `(func (export "enter") (param i32))` },
		"enter takes no param":  func(w *cacheTestWAT) { w.enter = `(func (export "$enter"))` },
		"enter takes an f64":    func(w *cacheTestWAT) { w.enter = `(func (export "$enter") (param f64))` },
		"enter takes two i32":   func(w *cacheTestWAT) { w.enter = `(func (export "$enter") (param i32 i32))` },
		"enter returns a value": func(w *cacheTestWAT) { w.enter = `(func (export "$enter") (param i32) (result i32) local.get 0)` },
		"enter is a global":     func(w *cacheTestWAT) { w.enter = `(global (export "$enter") (mut i32) (i32.const 0))` },
		"function is a global": func(w *cacheTestWAT) {
			w.funcs[2] = `(global (export "f2") (mut i32) (i32.const 0))`
		},
		"extra table export": func(w *cacheTestWAT) {
			w.funcs = append(w.funcs, `(table (export "t") 1 funcref)`)
		},
		"extra global export": func(w *cacheTestWAT) {
			w.funcs = append(w.funcs, `(global (export "$extra") (mut i32) (i32.const 0))`)
		},
		"function exported twice": func(w *cacheTestWAT) {
			w.funcs[2] = `(func (export "f2") (export "f3"))`
		},
		"imports reordered": func(w *cacheTestWAT) {
			w.imports[0], w.imports[1] = w.imports[1], w.imports[0]
		},
		"import missing": func(w *cacheTestWAT) { w.imports = w.imports[:1] },
		"extra import": func(w *cacheTestWAT) {
			w.imports = append(w.imports, `(import "env" "sin" (func (param f64) (result f64)))`)
		},
		"import from other module": func(w *cacheTestWAT) {
			w.imports[0] = `(import "wasi" "fmod" (func (param f64 f64) (result f64)))`
		},
		"import renamed": func(w *cacheTestWAT) {
			w.imports[0] = `(import "env" "pow" (func (param f64 f64) (result f64)))`
		},
		"import signature differs": func(w *cacheTestWAT) {
			w.imports[1] = `(import "env" "to_int32_slow" (func (param f64) (result f64)))`
		},
		"import is a global": func(w *cacheTestWAT) {
			w.imports[1] = `(import "env" "to_int32_slow" (global i32))`
		},
	}

	out := make(map[string]cacheTestWAT, len(v))
	for name, mutate := range v {
		w := cacheTestModuleA()
		w.imports = append([]string(nil), w.imports...)
		w.funcs = append([]string(nil), w.funcs...)
		mutate(&w)
		out[name] = w
	}

	return out
}

func TestABIMatchesGeneratedLayout(t *testing.T) {
	eng := cacheTestEngine(t)

	require.NoError(t, checkModuleABI(cacheTestCompile(t, eng, cacheTestModuleA().wasm(t)), cacheTestManifestA()))
	require.NoError(t, checkModuleABI(cacheTestCompile(t, eng, cacheTestModuleB().wasm(t)), cacheTestManifestB()))

	// Export order is irrelevant; exports are matched by name.
	w := cacheTestModuleA()
	w.funcs[0], w.funcs[2] = w.funcs[2], w.funcs[0]
	require.NoError(t, checkModuleABI(cacheTestCompile(t, eng, w.wasm(t)), cacheTestManifestA()))
}

func TestABIRejectsEveryDeviation(t *testing.T) {
	eng := cacheTestEngine(t)

	for name, w := range cacheTestABIVariants() {
		t.Run(name, func(t *testing.T) {
			err := checkModuleABI(cacheTestCompile(t, eng, w.wasm(t)), cacheTestManifestA())
			require.ErrorIs(t, err, errABIMismatch)
		})
	}

	t.Run("module B against manifest A", func(t *testing.T) {
		require.ErrorIs(t, checkModuleABI(cacheTestCompile(t, eng, cacheTestModuleB().wasm(t)), cacheTestManifestA()), errABIMismatch)
	})
}

func TestABIRejectsUnsupportedMemory(t *testing.T) {
	eng := cacheTestEngine(t)

	for name, mem := range map[string]string{
		"64-bit": `(memory (export "$mem") i64 1 32768)`,
		"shared": `(memory (export "$mem") 1 32768 shared)`,
	} {
		t.Run(name, func(t *testing.T) {
			w := cacheTestModuleA()
			w.memory = mem

			wasm, err := wasmtime.Wat2Wasm(w.String())
			require.NoError(t, err)

			mod, err := wasmtime.NewModule(eng, wasm)
			if err != nil {
				t.Skipf("engine rejects %s memory: %v", name, err)
			}
			defer mod.Close()

			require.ErrorIs(t, checkModuleABI(mod, cacheTestManifestA()), errABIMismatch)
		})
	}
}

func TestABIRejectsInvalidManifest(t *testing.T) {
	eng := cacheTestEngine(t)
	mod := cacheTestCompile(t, eng, cacheTestModuleA().wasm(t))

	dup := cacheTestManifestA()
	dup.Funcs[2].Name = "f1"
	require.ErrorIs(t, checkModuleABI(mod, dup), errABIMismatch)

	reserved := cacheTestManifestA()
	reserved.Funcs[2].Name = wasmgen.ExportMemory
	require.ErrorIs(t, checkModuleABI(mod, reserved), errABIMismatch)

	reservedEnter := cacheTestManifestA()
	reservedEnter.Funcs[2].Name = wasmgen.ExportEnter
	require.ErrorIs(t, checkModuleABI(mod, reservedEnter), errABIMismatch)

	// A value type outside the contract is a mismatch, never a panic.
	unknown := cacheTestManifestA()
	unknown.Funcs[0].Sig.Params = cacheTestVals(wasmgen.F64, wasmgen.ValType(99))
	err := checkModuleABI(mod, unknown)
	require.ErrorIs(t, err, errABIMismatch)
	require.Contains(t, err.Error(), "valtype(99)")

	unknownImport := cacheTestManifestA()
	unknownImport.Imports[0].Sig.Results = cacheTestVals(0)
	require.ErrorIs(t, checkModuleABI(mod, unknownImport), errABIMismatch)
}

func TestABIFreshCompileMismatchIsInternalError(t *testing.T) {
	eng := cacheTestEngine(t)
	rec, cache := newCacheTestCache(t)

	// The compiler's own output disagreeing with its manifest is a bug.
	mod, hit, err := loadModule(eng, cache, cacheTestProfile, cacheTestModuleB().wasm(t), cacheTestManifestA())
	require.Nil(t, mod)
	require.False(t, hit)

	var ie *InternalError
	require.ErrorAs(t, err, &ie)
	require.Equal(t, "abi", ie.Stage)
	require.ErrorIs(t, err, errABIMismatch)

	// Nothing was cached for the bad module.
	_, ok := cache.Get(cacheKeyFor(cacheTestModuleB().wasm(t), cacheTestProfile, cacheTestManifestA()))
	require.False(t, ok)
	require.Empty(t, rec.take())

	// Invalid Wasm is an internal error too (the compiler emitted it).
	_, _, err = loadModule(eng, cache, cacheTestProfile, []byte("\x00asm\x01\x00\x00\x00\xff"), cacheTestManifestA())
	require.ErrorAs(t, err, &ie)
	require.Equal(t, "wasmtime", ie.Stage)
	require.NotNil(t, errors.Unwrap(err))
}
