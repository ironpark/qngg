// Package unit is the compiler middle end: it resolves the top-level bindings
// of a decoded bytecode file, builds and verifies typed SSA for every
// candidate function, infers parameter kinds, return kinds, array-mutation
// effects and dynamic dependencies across the call graph, and reports every
// function it cannot compile with a precise SkipCode.
//
// CONTRACT FILE: the exported declarations in this file are consumed by the
// aot package and are frozen. The implementation lives in other files.
package unit

import (
	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

// Options configures Compile.
type Options struct {
	// StrictTranscendentals skips every function that (transitively) uses a
	// MathFn with Transcendental set, or OpPow with an exponent other than a
	// constant 0, 1 or 2.
	StrictTranscendentals bool

	// CaptureReads compiles functions that read (but never write) variables
	// captured from an enclosing function. Every such closure variable that
	// is not a statically resolved module binding becomes an extra trailing
	// number parameter of the ir.Func (see FuncMeta.Captures); the caller
	// must load it from the closure's var_refs on every entry and decline
	// when it is not a number. A compiled caller of a function with captures
	// passes them as extra trailing arguments (see StaticClosures).
	CaptureReads bool

	// StaticClosures, under CaptureReads, lists closure variables that are
	// known to hold one fixed function for the whole life of every closure
	// that can read them: StaticClosures[fn][idx] is the function held by
	// closure variable idx of fn. When that function is a candidate, a call
	// through the variable is a direct call; the caller then also passes
	// the callee's captures, reading each from its own closure variable of
	// the same variable (CaptureKeys) or else through the callee closure's
	// var_refs (FuncMeta.CapturePaths).
	StaticClosures map[*qjsbc.Func]map[int]*qjsbc.Func

	// CaptureKeys identifies the variables behind closure variables:
	// CaptureKeys[fn][idx] != 0 is the identity of the variable closure
	// variable idx of fn refers to. Two closure variables with the same
	// non-zero key are the same variable.
	CaptureKeys map[*qjsbc.Func][]uint64
}

// SkipCode says why a function was not compiled. The values equal the
// public aot.SkipCode values one to one.
type SkipCode uint8

const (
	SkipUnsupportedOpcode    SkipCode = iota + 1
	SkipNotNormalFunc                 // async, generator, async generator, derived class constructor
	SkipNonSimpleParams               // destructuring, rest or default parameters
	SkipClosureCapture                // captures variables of an enclosing function
	SkipDynamicBinding                // depends on a reassignable global, or the file uses eval/with
	SkipTypeConflict                  // a slot or merge would need two types; uninitialized var merges
	SkipMixedReturn                   // returns values of different kinds on different paths
	SkipCalleeSkipped                 // calls a function that is not compiled
	SkipIrreducibleCFG                // irreducible control flow
	SkipTranscendentalStrict          // uses a transcendental under Options.StrictTranscendentals
	SkipTooLarge                      // exceeds a per-function engine limit (Wasm parameters or locals)
)

// Skip records one function that was not compiled.
type Skip struct {
	Name   string // public binding name, or a diagnostic name for internal functions
	Code   SkipCode
	PC     int // bytecode PC of the offending instruction, -1 for whole-function reasons
	Detail string
}

// ParamKind is the inferred kind of a parameter (equals aot.ParamKind).
type ParamKind uint8

const (
	ParamNumber       ParamKind = iota // ir.Number
	ParamFloat64Array                  // ir.ArrayOf(ir.ElemFloat64)
	ParamIgnored                       // ir.Ignored
)

// ParamInfo is the inferred contract of one parameter.
type ParamInfo struct {
	Kind ParamKind
	// Mutated reports that the function, directly or through any callee or
	// local alias, may store into the elements of this array parameter.
	Mutated bool
}

// BindingKind says how a compiled function is reachable from JavaScript.
type BindingKind uint8

const (
	// BindInternal: compiled only as a callee of other compiled functions
	// (for example a non-exported module-level function). Not public.
	BindInternal BindingKind = iota
	// BindGlobalFunc: a script-level function declaration, i.e. a
	// configurable, writable data property of globalThis.
	BindGlobalFunc
	// BindGlobalLexical: a script-level `const name = function/arrow`. A
	// global lexical binding: callable directly, but Bind cannot replace it.
	BindGlobalLexical
	// BindModuleExport: an ES module export (Name is the export name).
	BindModuleExport
)

// ConstDep is a global constant a function was compiled against.
type ConstDep struct {
	Name  string
	Value float64
}

// Deps lists, transitively over the call graph, the mutable JavaScript
// bindings a compiled function's correctness depends on. The Bind guard
// checks them on entry unless bindings are declared trusted.
type Deps struct {
	// Funcs are the public names of BindGlobalFunc functions that this
	// function calls directly or transitively (itself included when
	// recursive), in sorted order.
	Funcs []string
	// Globals are the other global names read: any of "Math", "Number" and
	// TypedArray constructor names such as "Float64Array", sorted.
	Globals []string
	// MathProps / NumberProps are the properties read from Math / Number
	// (functions and constants such as "sqrt" or "PI"), sorted.
	MathProps   []string
	NumberProps []string
	// Consts are the global const bindings folded into the code, sorted by name.
	Consts []ConstDep
}

// FuncMeta describes one compiled function.
type FuncMeta struct {
	Name            string // public name ("" for BindInternal)
	DebugName       string // name for diagnostics, never empty
	Index           int    // ir.Func.Index
	Binding         BindingKind
	DefinedArgCount int // Function.prototype.length of the JS function
	Params          []ParamInfo
	Result          ir.Kind // ir.KindNumber, ir.KindBool or ir.KindUndef
	// UsesMemory reports that the function or a callee touches linear
	// memory (array parameters or allocations).
	UsesMemory bool
	Deps       Deps
	// Captures lists, only under Options.CaptureReads, the closure-variable
	// (var_refs) indexes the function reads: Module.Funcs[Index].Params has
	// len(Params)+len(Captures) entries, and parameter len(Params)+k is the
	// number held by var_refs[Captures[k]] (ir.KindNumber).
	Captures []int
	// CapturePaths has one entry per capture: the chain of var_refs indexes
	// leading to the variable. A one-element path is Captures[k] itself. A
	// longer path [f, j...] first reads closure variable f (a static
	// closure, see Options.StaticClosures) and continues from the var_refs
	// of the function object it holds; Captures[k] is then f.
	CapturePaths [][]int
}

// Result is the output of Compile.
type Result struct {
	Module *ir.Module // every Func passes ir.Verify
	Funcs  []FuncMeta // Funcs[i] describes Module.Funcs[i]
	// Skipped lists every top-level candidate that was not compiled, in
	// source order. Functions that are not candidates at all (nested
	// closures, class bodies, ...) are not listed.
	Skipped []Skip
}

// Compile runs the middle end on a decoded file. Unsupported functions are
// reported in Result.Skipped; a non-nil error means a compiler invariant was
// broken (an IR verification failure or an internal inconsistency) and is
// always a bug. Compile never panics.
func Compile(f *qjsbc.File, opts Options) (*Result, error) { return compile(f, opts) }
