package aot

import (
	"strings"
	"testing"

	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/mir/mirtest"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/rtmod"
	"github.com/ironpark/qngg/aot/internal/wasmmod"
	"github.com/ironpark/qngg/internal/wasmengine"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
	"github.com/stretchr/testify/require"
)

func TestMIRO0Corpus(t *testing.T) {
	if testing.Short() {
		t.Skip("full Tier 1 and O0 corpus compilation")
	}

	abi := rtabi.DefaultABI()
	opt := rtmod.Options{EnableArrayFastPath: true, EnableICFastPath: true, EnableSpeculate: true}
	corpus := mirtest.LoadCorpus(t) // also initializes Wasmtime
	engine := wasmengine.NewEngine()
	defer engine.Close()

	// Isolate this run and read the reason immediately after each rejection.
	old := mirCounters
	defer func() { mirCounters = old }()
	mirCounters = &mirStats{Rejects: map[string]int{}}
	mirTrace = func(_ string, f *mir.Func) { require.NoError(t, mir.Verify(f)) }
	defer func() { mirTrace = nil }()

	opt.EmitO0 = o0Emitter(&abi, opt)
	total := 0
	for _, cf := range corpus {
		out, err := rtmod.Compile(cf.File, abi, opt)
		require.NoError(t, err, cf.Name)
		require.Equal(t, len(cf.File.Funcs()), len(out.Funcs)+len(out.Skipped))
		if len(out.Wasm) > 0 {
			require.NoError(t, wasmtime.ModuleValidate(engine, out.Wasm), cf.Name)
		}
		total += len(out.Funcs)
	}
	require.Positive(t, total)
	require.Equal(t, total, mirCounters.MIRFuncs)
	require.Empty(t, mirCounters.Errors)
	for reason, n := range mirCounters.Rejects {
		require.Equal(t, "codegen: too-large", reason)
		t.Logf("%s %d", reason, n)
	}
	t.Logf("compiled %d/%d offered", total, mirCounters.Funcs)
}

func baselineSkipClass(reason string) string {
	switch {
	case strings.HasPrefix(reason, "non-normal function kind"):
		return "func-kind"
	case strings.Contains(reason, "bytecode instructions exceed limit"):
		return "too-large (bytecode)"
	case strings.HasPrefix(reason, "function too large:"):
		return "too-large (Wasm)"
	case strings.HasSuffix(reason, "iterator_close without matching iterator catch marker"):
		return "cfg (iterator_close)"
	default:
		return reason
	}
}

// TestMIRO0HelperOpcodes checks lowering for canonical instructions that
// QuickJS normally emits only in functions excluded by the prefilter
// (with, generators, async). Feed the decoded ops to MIR in a
// normal function and validate the module without executing synthetic code.
func TestMIRO0HelperOpcodes(t *testing.T) {
	file := mirtest.CompileSource(t, "1")
	fn := file.Funcs()[0]
	fn.StackSize = 5
	fn.Insts = nil
	for pc, op := range []qjsbc.Op{
		qjsbc.OpMakeVarRef, qjsbc.OpGetRefValue, qjsbc.OpPutRefValue,
		qjsbc.OpObject, qjsbc.OpForOfStart, qjsbc.OpUndefined,
		qjsbc.OpIteratorNext, qjsbc.OpIteratorGetValueDone, qjsbc.OpDrop,
		qjsbc.OpIteratorCall, qjsbc.OpDrop, qjsbc.OpDrop,
		qjsbc.OpIteratorClose, qjsbc.OpReturnUndef,
	} {
		fn.Insts = append(fn.Insts, qjsbc.Inst{PC: pc, Op: op, Target: -1})
	}

	abi := rtabi.DefaultABI()
	opt := rtmod.Options{}
	before := mirCounters.MIRFuncs
	opt.EmitO0 = o0Emitter(&abi, opt)
	out, err := rtmod.Compile(file, abi, opt)
	require.NoError(t, err)
	require.Equal(t, before+1, mirCounters.MIRFuncs)

	engine := wasmengine.NewEngine()
	defer engine.Close()
	require.NoError(t, wasmtime.ModuleValidate(engine, out.Wasm))
}

// TestMIRO0Parallel compares all module metadata as well as the binary.
// Mix a skipped child, a generator, a forced rejection and fixed helpers
// whose discovery order can vary between workers.
func TestMIRO0Parallel(t *testing.T) {
	file := mirtest.CompileSource(t, "function* gen(){} function fallback(x){return x+1}"+
		strings.Repeat("(function(a,i,f){a[i]=f(a.length);return a[i]}) ;", 96))
	abi := rtabi.DefaultABI()
	opt := rtmod.Options{EnableArrayFastPath: true, EnableICFastPath: true, EnableSpeculate: true, SkipPreorder: map[int]bool{5: true}}
	alt := o0Emitter(&abi, opt)
	opt.EmitO0 = func(m *wasmmod.Module, file *qjsbc.File, fn *qjsbc.Func, exportName, name string) (wasmmod.Func, uint32, string) {
		if name == "fallback" {
			return wasmmod.Func{}, 0, "forced rejection"
		}
		return alt(m, file, fn, exportName, name)
	}
	serial, err := rtmod.Compile(file, abi, opt)
	require.NoError(t, err)
	require.Greater(t, len(serial.Funcs), 64)
	require.Len(t, serial.Skipped, 2)
	opt.Parallel = true
	parallel, err := rtmod.Compile(file, abi, opt)
	require.NoError(t, err)
	require.Equal(t, serial, parallel)
}
