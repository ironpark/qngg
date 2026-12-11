package aot

import (
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ironpark/qngg/aot/internal/baseline"
	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/mir/build"
	"github.com/ironpark/qngg/aot/internal/mir/codegen"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmmod"
)

// MIR O0 (docs/mir-plan.md, M2): an opt-in replacement of baseline's Tier 1
// code generator. With
//
//	QNGG_AOT_MIR=o0
//
// every function the MIR builder accepts is compiled by mir/codegen, in
// the same module as the functions baseline compiles (the rest). Tier 1.5
// speculation keeps working on top: MIR code counts down the speculation
// budget and records IC feedback in b->aot_ic as baseline does, and Tier
// 1.5 recompiles from bytecode with baseline. The deopt stress mode turns
// MIR off (it instruments baseline code). Modules compiled with MIR have
// their own cache keys (codegen.Version).

// mirEnv names the environment variable that turns MIR O0 on.
const mirEnv = "QNGG_AOT_MIR"

var (
	mirEnvOnce sync.Once
	mirEnvOn   bool
	// mirOverride, if nonzero, overrides the environment (tests): 1 on,
	// -1 off.
	mirOverride atomic.Int32
)

// mirO0Enabled reports whether MIR O0 compiles Tier 1 code.
func mirO0Enabled() bool {
	switch mirOverride.Load() {
	case 1:
		return mirRCPass != nil
	case -1:
		return false
	}

	mirEnvOnce.Do(func() {
		mirEnvOn = strings.EqualFold(strings.TrimSpace(os.Getenv(mirEnv)), "o0")
	})

	return mirEnvOn && mirRCPass != nil
}

// mirRCPass inserts the Dup and Free ops of the ownership contract (the RC
// pass of mir/rc). MIR O0 is off while it is nil.
var mirRCPass func(f *mir.Func) error

// mirTrace, if set (tests), sees each function MIR compiles after its
// passes.
var mirTrace func(name string, f *mir.Func)

// mirCompiled, if set (tests), is told the profile label (jsFuncLabel) of
// each function MIR compiled.
var mirCompiled func(label string)

// mirStats counts what MIR O0 compiled, for tests and reports.
type mirStats struct {
	mu sync.Mutex
	// Funcs and Insts count the functions offered to MIR and their
	// bytecode instructions; MIRFuncs and MIRInsts those MIR compiled.
	Funcs, Insts, MIRFuncs, MIRInsts int
	// Rejects counts the functions left to baseline, by reason.
	Rejects map[string]int
	// Build, Passes and Codegen sum the time MIR spent.
	Build, Passes, Codegen time.Duration
	// Errors lists unexpected codegen errors (not size or support
	// rejections).
	Errors []string
}

var mirCounters = &mirStats{Rejects: map[string]int{}}

func (s *mirStats) reject(fn *qjsbc.Func, key string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.Funcs++
	s.Insts += len(fn.Insts)
	s.Rejects[key]++
}

// mirAlt returns the baseline.Options.Alt hook compiling with MIR O0.
func mirAlt(
	abi *rtabi.ABI, opt baseline.Options,
) func(*wasmmod.Module, *qjsbc.File, *qjsbc.Func, string, string) (wasmmod.Func, uint32, bool) {
	cgOpt := codegen.Options{
		DisableInterrupts: opt.DisableInterrupts,
		DisableStackCheck: opt.DisableStackCheck,
		EnableICFastPath:  opt.EnableICFastPath,
		EnableSpeculate:   opt.EnableSpeculate,
	}
	rc := mirRCPass

	return func(
		m *wasmmod.Module, file *qjsbc.File, fn *qjsbc.Func, exportName, name string,
	) (wasmmod.Func, uint32, bool) {
		t0 := time.Now()

		f, rej := build.Build(fn, build.Options{})
		if rej != nil {
			mirCounters.reject(fn, "build: "+rej.Key())

			return wasmmod.Func{}, 0, false
		}

		t1 := time.Now()

		if err := mir.NewPipeline(mir.DCEPass, mir.Pass{Name: "rc", Run: rc}).Run(f); err != nil {
			mirCounters.reject(fn, "passes")
			mirCounters.mu.Lock()
			mirCounters.Errors = append(mirCounters.Errors, err.Error())
			mirCounters.mu.Unlock()

			return wasmmod.Func{}, 0, false
		}

		t2 := time.Now()

		if mirTrace != nil {
			mirTrace(exportName, f)
		}

		wf, err := codegen.Compile(codegen.Input{
			Module: m, ABI: abi, Fn: fn, F: f, Options: cgOpt, Name: exportName,
		})

		t3 := time.Now()

		s := mirCounters
		s.mu.Lock()
		defer s.mu.Unlock()

		s.Build += t1.Sub(t0)
		s.Passes += t2.Sub(t1)
		s.Codegen += t3.Sub(t2)
		s.Funcs++
		s.Insts += len(fn.Insts)

		if err != nil {
			switch {
			case errors.Is(err, codegen.ErrTooLarge):
				s.Rejects["codegen: too-large"]++
			case errors.Is(err, codegen.ErrUnsupported):
				s.Rejects["codegen: unsupported"]++
			default:
				s.Rejects["codegen: error"]++
				s.Errors = append(s.Errors, err.Error())
			}

			return wasmmod.Func{}, 0, false
		}

		s.MIRFuncs++
		s.MIRInsts += len(fn.Insts)

		if mirCompiled != nil {
			mirCompiled(jsFuncLabel(file, fn, name))
		}

		return wf, uint32(f.ICCount), true
	}
}
