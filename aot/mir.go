package aot

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ironpark/qngg/aot/internal/baseline"
	"github.com/ironpark/qngg/aot/internal/mir"
	"github.com/ironpark/qngg/aot/internal/mir/build"
	"github.com/ironpark/qngg/aot/internal/mir/codegen"
	"github.com/ironpark/qngg/aot/internal/mir/opt"
	"github.com/ironpark/qngg/aot/internal/mir/rc"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmmod"
)

// MIR O0 and policy-guided O2 are the default. The single-tier modes
// retain their experimental meaning for comparisons with baseline.
const mirEnv = "QNGG_AOT_MIR"

const (
	mirOff     int32 = 0
	mirO0      int32 = 1
	mirO2      int32 = 2
	mirDefault       = mirO0 | mirO2
)

var (
	mirEnvMode = sync.OnceValue(func() int32 { return parseMIRMode(os.Getenv(mirEnv)) })
	// mirOverride, if nonzero, overrides the environment (tests): 1 o0,
	// 2 o2, 3 both, -1 off.
	mirOverride atomic.Int32
	// mirNoTier2 suppresses automatic Tier 2 on both sides of TestMIRMeasure.
	mirNoTier2 atomic.Bool
)

// mirMode returns the MIR mode.
func mirMode() int32 {
	switch o := mirOverride.Load(); o {
	case mirO0, mirO2, mirDefault:
		return o
	case -1:
		return mirOff
	}

	return mirEnvMode()
}

func parseMIRMode(value string) int32 {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "off", "baseline":
		return mirOff
	case "o0":
		return mirO0
	case "o2":
		return mirO2
	default:
		return mirDefault
	}
}

// mirO0Enabled reports whether MIR O0 compiles Tier 1 code.
func mirO0Enabled() bool { return mirMode()&mirO0 != 0 }

// mirO2Enabled reports whether MIR O2 replaces Tier 1.5.
func mirO2Enabled() bool { return mirMode()&mirO2 != 0 }

// mirVerifyOwnership runs rc.VerifyOwnership on each function (tests, and
// QNGG_MIR_VERIFY=all).
var mirVerifyOwnership = mir.VerifyAllFromEnv()

// mirGuards, if set (tests, measurements), replaces the deopt stress
// guards and puts guards in the code with or without the stress mode.
var mirGuards atomic.Pointer[mir.DeoptStressOptions]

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
	// Stress counts the frame states of the deopt stress mode's guards.
	Stress mir.DeoptStressStats
}

var mirCounters *mirStats // installed by TestMain

func (s *mirStats) reject(fn *qjsbc.Func, key string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.Funcs++
	s.Insts += len(fn.Insts)
	s.Rejects[key]++
}

func enableMIRO0(abi *rtabi.ABI, opt *baseline.Options) {
	opt.Alt = mirAlt(abi, *opt)
	// Test hooks observe export names and compilation order.
	opt.ParallelAlt = mirTrace == nil && mirCompiled == nil && !opt.DeoptStress && mirGuards.Load() == nil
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

		EnableArrayFastPath: opt.EnableArrayFastPath,
	}

	return func(
		m *wasmmod.Module, file *qjsbc.File, fn *qjsbc.Func, exportName, name string,
	) (wasmmod.Func, uint32, bool) {
		s := mirCounters

		var t0, t1, t2 time.Time
		if s != nil {
			t0 = time.Now()
		}

		// Code with deopt exits cannot resume in a frame with a mapped
		// arguments object (build.Options.MappedArguments).
		guards := opt.DeoptStress || mirGuards.Load() != nil

		f, rej := build.Build(fn, build.Options{MappedArguments: !guards, O0: !guards})
		if rej != nil {
			if s != nil {
				s.reject(fn, "build: "+rej.Key())
			}

			return wasmmod.Func{}, 0, false
		}

		if s != nil {
			t1 = time.Now()
		}

		res, err := mirPasses(f, fn, opt.DeoptStress, opt.EnableArrayFastPath)
		if err != nil {
			if s != nil {
				s.reject(fn, "passes")
				s.mu.Lock()
				s.Errors = append(s.Errors, fmt.Sprintf("%s: %v", jsFuncLabel(file, fn, name), err))
				s.mu.Unlock()
			}

			return wasmmod.Func{}, 0, false
		}

		if s != nil {
			t2 = time.Now()
		}

		if mirTrace != nil {
			mirTrace(exportName, f)
		}

		wf, err := codegen.Compile(codegen.Input{
			Module: m, ABI: abi, Fn: fn, F: f, Unwind: res, Options: cgOpt, Name: exportName,
		})

		if s == nil {
			return wf, uint32(f.ICCount), err == nil
		}

		t3 := time.Now()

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
				s.Errors = append(s.Errors, fmt.Sprintf("%s: %v", jsFuncLabel(file, fn, name), err))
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

// mirPasses runs DCE and type propagation, versions restartable loops
// and inserts RC operations. Stress builds retain full states and use
// their guards in place of loop versioning.
func mirPasses(f *mir.Func, fn *qjsbc.Func, stress, arrays bool) (*rc.Result, error) {
	var (
		stats mir.DeoptStressStats
		so    mir.DeoptStressOptions
	)

	if g := mirGuards.Load(); g != nil {
		so, stress = *g, true
	}

	types := mir.Pass{Name: "types", Run: func(f *mir.Func) error {
		opt.InferTypes(f, fn)

		return nil
	}}

	passes := []mir.Pass{mir.DCEPass, types}

	if !stress && arrays && o0LoopCandidate(f) {
		var stats opt.LoopStats

		passes = append(passes, mir.Pass{Name: "loops", Run: func(f *mir.Func) error {
			return opt.Loops(f, opt.LoopOptions{RestartOnMiss: true, Stats: &stats})
		}}, mir.Pass{Name: "loop-gvn", Run: func(f *mir.Func) error {
			if stats.Versioned == 0 {
				return nil
			}

			return opt.GVN(f, opt.GVNOptions{})
		}}, types)
	}

	if stress {
		so.Stats = &stats
		passes = append(passes, mir.DeoptStressPass(so))
	}

	if err := mir.NewPipeline(passes...).Run(f); err != nil {
		return nil, err //nolint:wrapcheck // names the pass
	}

	if stress && mirCounters != nil {
		mirCounters.mu.Lock()
		mirCounters.Stress.Add(stats)
		mirCounters.mu.Unlock()
	}

	insert := rc.Insert
	if !stress && !mirVerifyOwnership {
		insert = rc.InsertO0
	}

	res, err := insert(f)
	if err != nil {
		return nil, fmt.Errorf("rc: %w", err)
	}

	if mirVerifyOwnership {
		if err := rc.VerifyOwnership(f, res); err != nil {
			return nil, fmt.Errorf("rc verify: %w", err)
		}
	}

	return res, nil
}

// o0LoopCandidate skips straight-line code and bounds the cost of
// rediscovering the loop forest after each rewrite in large functions.
func o0LoopCandidate(f *mir.Func) bool {
	if f.NumValues > 1000 {
		return false
	}

	for _, b := range f.Blocks {
		for _, s := range b.Succs {
			if s.ID <= b.ID {
				return true
			}
		}
	}

	return false
}
