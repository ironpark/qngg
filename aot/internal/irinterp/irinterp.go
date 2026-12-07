// Package irinterp is a reference interpreter for ir modules. It executes
// every op exactly as the normative comments in aot/internal/ir/ir.go
// describe, with plain Go and without any knowledge of the Wasm lowering,
// so that it can serve as the oracle for differential tests of the SSA
// builder (against QuickJS) and of the code generator (against this
// interpreter).
//
// Run verifies the whole module with ir.Verify before executing anything,
// and never panics. Execution is bounded by Limits: a step budget, a call
// depth and an arena budget, so fuzzed IR always terminates.
//
// Comparing another implementation against the interpreter:
//
//   - Compare numbers with SameValue: two NaNs are equal whatever their bits
//     (ir.go excepts NaN payloads), +0 and -0 differ. Never compare NaN bit
//     patterns; Go's math.NaN() is 0x7ff8000000000001 and arithmetic NaNs
//     differ again.
//   - Bails are exact for BailRangeError, BailOutOfBounds and BailTDZ.
//     BailMemoryLimit is not: the arena budget here counts only OpNewArray
//     bytes, while a Wasm instance's memory limit also covers other data
//     and the back end may reclaim arena space.
//   - ErrStepLimit and ErrDepthLimit are harness limits, not program
//     behavior. Tail calls never add depth here, whereas a back end that
//     lowers some of them to ordinary calls may overflow its stack earlier.
//     Treat a limit on either side as "no verdict".
//   - After any error, array arguments may hold the stores made before it.
package irinterp

import (
	"errors"
	"fmt"
	"strconv"

	"github.com/ironpark/qngg/aot/internal/ir"
)

// Arg is one argument of Run: a number, or a Float64Array as a []float64.
type Arg struct {
	num     float64
	arr     []float64
	isArray bool
}

// Num returns a number argument.
func Num(x float64) Arg { return Arg{num: x} }

// Array returns a Float64Array argument. The interpreter reads and writes
// the caller's slice in place, so stores are visible after Run; passing the
// same slice twice aliases the two parameters, as in JavaScript.
func Array(a []float64) Arg { return Arg{arr: a, isArray: true} }

// Result is the value a function returned.
type Result struct {
	Kind ir.Kind // ir.KindNumber, ir.KindBool or ir.KindUndef
	Num  float64 // KindNumber
	Bool bool    // KindBool
}

func (r Result) String() string {
	switch r.Kind {
	case ir.KindNumber:
		return strconv.FormatFloat(r.Num, 'g', -1, 64)
	case ir.KindBool:
		return strconv.FormatBool(r.Bool)
	default:
		return "undefined"
	}
}

// Limits bounds one Run. A zero or negative field selects its default.
type Limits struct {
	// MaxSteps bounds the number of instructions and terminators executed.
	MaxSteps int64
	// MaxDepth bounds the number of active call frames (the called function
	// is depth 1; tail calls do not add depth).
	MaxDepth int
	// MaxArenaBytes bounds the bytes OpNewArray may allocate during the Run,
	// each array's byte size rounded up to a multiple of 8 (the Wasm arena
	// alignment). Exceeding it bails with ir.BailMemoryLimit. Array
	// arguments do not count. It is capped at MaxArena, the most a Wasm
	// arena can hold. The Wasm back end's memory limit also covers other
	// data, so only compare BailMemoryLimit loosely.
	MaxArenaBytes int64
}

// Defaults for Limits.
const (
	DefaultMaxSteps      = 10_000_000
	DefaultMaxDepth      = 10_000
	DefaultMaxArenaBytes = 64 << 20

	// MaxArena is the largest arena a Wasm instance can have: 2 GiB of
	// linear memory minus the 16 bytes below the arena base.
	MaxArena = 1<<31 - 16
)

func (l Limits) withDefaults() Limits {
	if l.MaxSteps <= 0 {
		l.MaxSteps = DefaultMaxSteps
	}

	if l.MaxDepth <= 0 {
		l.MaxDepth = DefaultMaxDepth
	}

	if l.MaxArenaBytes <= 0 {
		l.MaxArenaBytes = DefaultMaxArenaBytes
	}

	l.MaxArenaBytes = min(l.MaxArenaBytes, MaxArena)

	return l
}

// Errors returned when a limit is hit. They are distinct from *BailError:
// a limit is not a behavior of the program but of the harness.
var (
	ErrStepLimit  = errors.New("irinterp: step limit exceeded")
	ErrDepthLimit = errors.New("irinterp: call depth limit exceeded")
)

// BailError reports that the program bailed: a TermBail, an OpNewArray
// length error or allocation failure, or an OpArrayLoad with OOBBail at an
// invalid index.
type BailError struct {
	Code  ir.BailCode
	Func  int // Module.Funcs index of the bailing function
	Block int // block ID
	PC    int // Value.PC or Term.PC of the bailing op
}

func (e *BailError) Error() string {
	return fmt.Sprintf("irinterp: bail %s in f%d b%d (pc %d)", bailName(e.Code), e.Func, e.Block, e.PC)
}

func bailName(c ir.BailCode) string {
	switch c {
	case ir.BailRangeError:
		return "RangeError"
	case ir.BailMemoryLimit:
		return "MemoryLimit"
	case ir.BailOutOfBounds:
		return "OutOfBounds"
	case ir.BailTDZ:
		return "TDZ"
	default:
		return "code " + strconv.Itoa(int(c))
	}
}

// Run calls mod.Funcs[fn] with args and returns its result. Every function
// of mod must pass ir.Verify; a violation is returned as an error wrapping
// the *ir.VerifyError. Errors: *BailError for a bail, ErrStepLimit or
// ErrDepthLimit for a limit, and other errors for invalid input (a bad
// module, function index or argument list, or an array parameter whose
// element type is not Float64).
func Run(mod *ir.Module, fn int, args []Arg, lim Limits) (Result, error) {
	if mod == nil {
		return Result{}, errors.New("irinterp: nil module")
	}

	if fn < 0 || fn >= len(mod.Funcs) {
		return Result{}, fmt.Errorf("irinterp: function index %d out of range [0, %d)", fn, len(mod.Funcs))
	}

	for i, f := range mod.Funcs {
		if f == nil {
			return Result{}, fmt.Errorf("irinterp: Module.Funcs[%d] is nil", i)
		}

		if err := ir.Verify(f, mod); err != nil {
			return Result{}, fmt.Errorf("irinterp: %w", err)
		}
	}

	f := mod.Funcs[fn]

	params, err := convertArgs(f, args)
	if err != nil {
		return Result{}, err
	}

	m := newMachine(mod, lim.withDefaults())

	ret, err := m.run(fn, params)
	if err != nil {
		return Result{}, err
	}

	switch f.Result.Kind {
	case ir.KindNumber:
		return Result{Kind: ir.KindNumber, Num: ret.num}, nil
	case ir.KindBool:
		return Result{Kind: ir.KindBool, Bool: ret.num != 0}, nil
	default:
		return Result{Kind: ir.KindUndef}, nil
	}
}

func convertArgs(f *ir.Func, args []Arg) ([]slot, error) {
	if len(args) != len(f.Params) {
		return nil, fmt.Errorf("irinterp: %s takes %d arguments, got %d", f.Name, len(f.Params), len(args))
	}

	params := make([]slot, len(args))

	for i, p := range f.Params {
		a := args[i]

		switch p.Kind {
		case ir.KindNumber:
			if a.isArray {
				return nil, fmt.Errorf("irinterp: argument %d: want a number, got an array", i)
			}

			params[i].num = a.num
		case ir.KindArray:
			if p.Elem != ir.ElemFloat64 {
				return nil, fmt.Errorf("irinterp: parameter %d is a %s; only Float64Array parameters are supported",
					i, p.Elem.CtorName())
			}

			if !a.isArray {
				return nil, fmt.Errorf("irinterp: argument %d: want a Float64Array, got a number", i)
			}

			params[i].arr = &array{elem: ir.ElemFloat64, f64: a.arr, n: len(a.arr)}
		}
	}

	return params, nil
}
