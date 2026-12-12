package aot

import (
	"strings"
	"testing"

	"github.com/ironpark/qngg/aot/internal/baseline"
	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/mir/mirtest"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmmod"
	"github.com/ironpark/qngg/internal/wasmengine"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
	"github.com/stretchr/testify/require"
)

// TestMIRO0Corpus compares actual Tier 1 output by function. The Alt hook
// runs before baseline's CFG and Wasm size checks, so counting every Alt
// rejection as a fallback would include functions left to the interpreter.
func TestMIRO0Corpus(t *testing.T) {
	if testing.Short() {
		t.Skip("full Tier 1 and O0 corpus compilation")
	}

	abi := rtabi.DefaultABI()
	opt := baseline.Options{EnableArrayFastPath: true, EnableICFastPath: true, EnableSpeculate: true}
	corpus := mirtest.LoadCorpus(t) // also initializes Wasmtime
	engine := wasmengine.NewEngine()
	defer engine.Close()

	// Isolate this run and read the reason immediately after each rejection.
	old := mirCounters
	defer func() { mirCounters = old }()
	mirCounters = &mirStats{Rejects: map[string]int{}}
	mirTrace = func(_ string, f *mir.Func) { require.NoError(t, mir.Verify(f)) }
	defer func() { mirTrace = nil }()

	skipped, shared, gaps := map[string]int{}, map[string]int{}, map[string]int{}
	var total, compiled, covered, insts, coveredInsts int

	for _, cf := range corpus {
		base, err := baseline.Compile(cf.File, abi, opt)
		require.NoError(t, err, cf.Name)
		funcs := cf.File.Funcs()
		total += len(funcs)
		compiled += len(base.Funcs)
		for _, s := range base.Skipped {
			skipped[baselineSkipClass(s.Reason)]++
		}

		rejected := map[*qjsbc.Func]string{}
		accepted := map[*qjsbc.Func]uint32{}
		alt := mirAlt(&abi, opt)
		o0 := opt
		o0.Alt = func(m *wasmmod.Module, file *qjsbc.File, fn *qjsbc.Func, exportName, name string) (wasmmod.Func, uint32, bool) {
			wf, ic, ok := alt(m, file, fn, exportName, name)
			if ok {
				accepted[fn] = ic
			} else {
				require.Len(t, mirCounters.Rejects, 1)
				for reason := range mirCounters.Rejects {
					rejected[fn] = reason
				}
				clear(mirCounters.Rejects)
			}
			return wf, ic, ok
		}
		out, err := baseline.Compile(cf.File, abi, o0)
		require.NoError(t, err, cf.Name)
		if len(out.Wasm) != 0 {
			require.NoError(t, wasmtime.ModuleValidate(engine, out.Wasm), cf.Name)
		}
		for _, b := range base.Funcs {
			fn := funcs[b.PreorderIndex]
			insts += len(fn.Insts)
			ic, ok := accepted[fn]
			if !ok {
				reason := rejected[fn]
				if reason == "" {
					reason = "missing Alt call"
				}
				gaps[reason]++
				t.Errorf("%s func %d (%s): Tier 1 fallback: %s", cf.Name, b.PreorderIndex, b.Name, reason)
				delete(rejected, fn)
				continue
			}
			if ic != b.ICCount {
				t.Errorf("%s func %d: %d IC sites, Tier 1 has %d", cf.Name, b.PreorderIndex, ic, b.ICCount)
			}
			covered++
			coveredInsts += len(fn.Insts)
		}
		for _, reason := range rejected {
			shared[reason]++
		}
	}
	t.Logf("Tier 1 %d/%d, interpreter %v", compiled, total, skipped)
	t.Logf("O0 vs Tier 1 %d/%d functions, %d/%d instructions, fallbacks %v", covered, compiled, coveredInsts, insts, gaps)
	t.Logf("O0 %d/%d offered, rejected by both after prefilter %v", mirCounters.MIRFuncs, mirCounters.Funcs, shared)
	require.Positive(t, compiled)
	require.Empty(t, mirCounters.Errors)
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
// (with, generators, async). Feed the decoded ops to both compilers in a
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
	opt := baseline.Options{}
	base, err := baseline.Compile(file, abi, opt)
	require.NoError(t, err)
	require.Len(t, base.Funcs, 1)
	before := mirCounters.MIRFuncs
	opt.Alt = mirAlt(&abi, opt)
	out, err := baseline.Compile(file, abi, opt)
	require.NoError(t, err)
	require.Equal(t, before+1, mirCounters.MIRFuncs)

	engine := wasmengine.NewEngine()
	defer engine.Close()
	require.NoError(t, wasmtime.ModuleValidate(engine, out.Wasm))
}

// TestMIRO0Parallel compares all module metadata as well as the binary.
// Mix a skipped child, a generator, a baseline fallback and fixed helpers
// whose discovery order can vary between workers.
func TestMIRO0Parallel(t *testing.T) {
	file := mirtest.CompileSource(t, "function* gen(){} function fallback(x){return x+1}"+
		strings.Repeat("(function(a,i,f){a[i]=f(a.length);return a[i]}) ;", 96))
	abi := rtabi.DefaultABI()
	opt := baseline.Options{EnableArrayFastPath: true, EnableICFastPath: true, EnableSpeculate: true, SkipPreorder: map[int]bool{5: true}}
	alt := mirAlt(&abi, opt)
	opt.Alt = func(m *wasmmod.Module, file *qjsbc.File, fn *qjsbc.Func, exportName, name string) (wasmmod.Func, uint32, bool) {
		if name == "fallback" {
			return wasmmod.Func{}, 0, false
		}
		return alt(m, file, fn, exportName, name)
	}
	serial, err := baseline.Compile(file, abi, opt)
	require.NoError(t, err)
	require.Greater(t, len(serial.Funcs), 64)
	require.Len(t, serial.Skipped, 1)
	opt.ParallelAlt = true
	parallel, err := baseline.Compile(file, abi, opt)
	require.NoError(t, err)
	require.Equal(t, serial, parallel)
}
