package rtmod

import (
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/ironpark/qngg/aot/internal/wasmmod"
)

// Options configures MIR compilation.
type Options struct {
	// DisableInterrupts omits loop-backedge interrupt_counter checks.
	DisableInterrupts bool
	// DisableStackCheck omits the prologue qjs_rt_check_stack call.
	DisableStackCheck bool
	// EnableArrayFastPath enables Phase 2 inline fast-array and TypedArray codegen.
	EnableArrayFastPath bool
	// EnableICFastPath enables Phase 3 inline property IC guards.
	EnableICFastPath bool
	// EnableSpeculate emits the Tier 1 prologue budget countdown that triggers
	// automatic MIR O2 speculative recompilation once IC feedback warms up.
	EnableSpeculate bool
	// SkipPreorder, if non-nil, omits the listed preorder function indices from
	// compilation (used by automatic tier-up to skip already-bound children).
	SkipPreorder map[int]bool
	// DeoptStress compiles a deopt stress site at each instruction boundary
	// (deopt_stress.go). Test only; it turns EnableSpeculate off.
	DeoptStress bool
	// DisableFastABI keeps speculative batches from giving direct call
	// targets a fast-ABI entry (measurements: their callers make
	// standard-ABI direct calls).
	DisableFastABI bool
	// Parallel allows concurrent EmitO0 calls with worker-local modules
	// and an empty export name. Only fixed helpers and imports may be
	// requested. Compile assigns final names in preorder after compilation.
	Parallel bool
	// EmitO0 compiles one function with MIR O0. Declines stay on the interpreter.
	EmitO0 func(
		m *wasmmod.Module, file *qjsbc.File, fn *qjsbc.Func, exportName, name string,
	) (wf wasmmod.Func, icCount uint32, reason string)
}

// CompiledFunc describes one function compiled into the output Wasm module.
type CompiledFunc struct {
	PreorderIndex int    // index into qjsbc.File.Funcs()
	ExportName    string // Wasm export name ("f0", "f1", ...)
	Name          string // debug name from atom table
	ICCount       uint32 // number of QJSAOTPropIC slots needed in b->aot_ic
	Reducible     bool   // true if emitted via structured CFG, false if br_table fallback
}

// SkippedFunc records one function left on the QuickJS interpreter.
type SkippedFunc struct {
	PreorderIndex int
	Name          string
	PC            int
	Reason        string
}

// Output is the compiled single-module result for a whole script or ES module.
type Output struct {
	Wasm    []byte
	Funcs   []CompiledFunc
	Skipped []SkippedFunc
	Imports []string // ordered qjs_rt_* export names imported from "qjs"
	// FuncNames names the functions the module defines, by defined function
	// index (imports excluded), for profilers: exported functions by export
	// name, the fast-ABI body of export fN as "fN.fast" ("itemN.fast" for
	// item N of a speculative batch), and internal helpers as "$name".
	FuncNames        []string
	NeedMemory       bool
	NeedStackPointer bool
	NeedTable        bool
}

// Compile translates all supported functions of file into a single Core
// WebAssembly module linked against "qjs". Unsupported functions (generators,
// async, direct eval, with, using, etc.) are reported in Output.Skipped and
// stay on QuickJS's bytecode interpreter.
func Compile(file *qjsbc.File, abi rtabi.ABI, opt Options) (*Output, error) {
	if file == nil {
		return nil, errors.New("baseline: nil bytecode file")
	}

	if err := abi.Validate(); err != nil {
		return nil, err //nolint:wrapcheck // rtabi errors already carry the "baseline:" prefix
	}

	if opt.EmitO0 == nil {
		return nil, errors.New("rtmod: missing O0 emitter")
	}

	mod := &wasmmod.Module{}
	out := &Output{}

	if opt.DeoptStress {
		opt.EnableSpeculate = false
	}

	funcs := file.Funcs()

	prepared := opt.compileParallel(mod, file, funcs)
	for preIdx, fn := range funcs {
		if opt.SkipPreorder[preIdx] {
			continue
		}

		var r functionResult
		if prepared != nil {
			r = prepared[preIdx]
		}

		if !r.done {
			r = opt.compileOne(mod, file, fn, preIdx)
		}

		name := r.name
		if r.reason != "" {
			out.Skipped = append(out.Skipped, SkippedFunc{PreorderIndex: preIdx, Name: name, PC: r.pc, Reason: r.reason})

			continue
		}

		r.wf.Name = fmt.Sprintf("f%d", len(mod.Funcs))
		mod.Funcs = append(mod.Funcs, r.wf)
		out.Funcs = append(out.Funcs, CompiledFunc{
			PreorderIndex: preIdx, ExportName: r.wf.Name, Name: name, ICCount: r.ic, Reducible: true,
		})
	}

	if len(mod.Funcs) > 0 {
		out.Wasm, out.Imports, out.FuncNames = mod.Encode()
		out.NeedMemory = mod.NeedMemory
		out.NeedStackPointer = mod.NeedSP
		out.NeedTable = mod.NeedTable
	}

	return out, nil
}

type functionResult struct {
	name   string
	wf     wasmmod.Func
	ic     uint32
	done   bool
	reason string
	pc     int
}

func (opt Options) compileOne(m *wasmmod.Module, file *qjsbc.File, fn *qjsbc.Func, i int) functionResult {
	r := functionResult{name: funcDebugName(file, fn, i), done: true}

	r.reason, r.pc = UnsupportedReason(fn)
	if r.reason == "" {
		exportName := ""
		if !opt.Parallel {
			exportName = fmt.Sprintf("f%d", len(m.Funcs))
		}

		r.pc = -1
		r.wf, r.ic, r.reason = opt.EmitO0(m, file, fn, exportName, r.name)
	}

	return r
}

// compileParallel keeps small modules serial and caps concurrent compiler
// scratch space. Leave large functions on the serial path too, since
// their liveness and frame storage can grow quadratically.
func (opt Options) compileParallel(m *wasmmod.Module, file *qjsbc.File, funcs []*qjsbc.Func) []functionResult {
	if !opt.Parallel || len(funcs) < 64 {
		return nil
	}

	n := min(runtime.GOMAXPROCS(0), 8)
	if n < 2 {
		return nil
	}

	results := make([]functionResult, len(funcs))
	modules := make([]wasmmod.Module, n)

	var (
		next atomic.Uint64
		wg   sync.WaitGroup
	)
	for w := range modules {
		wg.Go(func() {
			for {
				i := int(next.Add(1)) - 1
				if i >= len(funcs) {
					return
				}

				fn := funcs[i]
				if opt.SkipPreorder[i] || len(fn.Insts) > 2048 || fn.ArgCount+fn.VarCount+fn.StackSize > 512 {
					continue
				}

				results[i] = opt.compileOne(&modules[w], file, fn, i)
			}
		})
	}

	wg.Wait()

	for i := range modules {
		m.MergeRequirements(&modules[i])
	}

	return results
}

func funcDebugName(file *qjsbc.File, fn *qjsbc.Func, idx int) string {
	if fn.Name != qjsbc.AtomNull {
		if s := file.AtomString(fn.Name); s != "" {
			return s
		}
	}

	if idx == 0 {
		return "<root>"
	}

	return fmt.Sprintf("<anon#%d>", idx)
}
