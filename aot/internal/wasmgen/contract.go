// Package wasmgen lowers an ir.Module to a Core WebAssembly binary.
//
// CONTRACT FILE: every exported declaration in this file is shared with the
// aot runtime (instance creation, ABI verification of cached artifacts) and
// is frozen. The code generator lives in other files of this package.
//
// Generated module layout:
//
//   - Imports: only functions from module "env", each one of Hosts, and only
//     those the code uses. Their order is the order of Manifest.Imports.
//   - Memory: exactly one, exported as ExportMemory, limits
//     {min: 1, max: MaxPages} (flags 0x01).
//   - Globals: ExportHeap (mut i32, initial HeapBase) — the arena bump
//     pointer; ExportBail (mut i32, initial 0) — the ir.BailCode stored right
//     before a deliberate trap.
//   - Functions: one per ir.Func, exported as FuncExportName(f.Index), plus
//     internal helpers (such as the arena allocator) that are not exported.
//   - ExportEnter: a function (param i32) with no result that sets
//     ExportHeap to its argument and ExportBail to 0. The runtime resets
//     the arena (argument HeapBase) and commits staged arguments (argument:
//     the first free byte) through it. It is the last defined function,
//     always present, even in a module without any ir.Func, and, like the
//     memory and the globals, not listed in Manifest.Funcs.
//   - Required engine features: bulk memory (memory.fill), non-trapping
//     float-to-int, tail calls (return_call), multi-value is not used.
//
// Function ABI: parameter i of an ir.Func maps to Wasm parameters as
// KindNumber → one f64, KindArray → two i32 (ptr, len), KindIgnored → none.
// Result: Number → f64, Bool → i32 (0/1), Undef → no result.
package wasmgen

import (
	"math"
	"strconv"

	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/jsmath"
)

// Internal export names. User function names never appear in the binary.
const (
	ExportMemory = "$mem"
	ExportHeap   = "$heap"
	ExportBail   = "$bail"
	ExportEnter  = "$enter"
	ImportModule = "env"

	// HeapBase is the initial and reset value of the $heap global: the
	// arena starts here (address 0 is never a valid array pointer).
	HeapBase = 16
	// MaxPages is the declared maximum of the memory (2 GiB).
	MaxPages = 32768
	// PageBytes is the Wasm page size.
	PageBytes = 1 << 16
)

// FuncExportName returns the export name of the ir.Func with the given index.
func FuncExportName(index int) string { return "f" + strconv.Itoa(index) }

// ValType is a Wasm value type in a signature.
type ValType uint8

const (
	I32 ValType = iota + 1
	I64
	F32
	F64
)

// FuncSig is a Wasm function signature.
type FuncSig struct {
	Params  []ValType
	Results []ValType
}

// Import is one function import (module ImportModule).
type Import struct {
	Name string
	Sig  FuncSig
}

// FuncExport is one exported compiled function.
type FuncExport struct {
	Name  string // FuncExportName(Index)
	Index int    // ir.Func.Index
	Sig   FuncSig
}

// Manifest is the complete ABI of a generated module: every import and
// export it declares. The runtime compares a deserialized cached module's
// imports and exports against the Manifest one to one before using it.
type Manifest struct {
	Imports []Import     // in import index order
	Funcs   []FuncExport // in ir.Func.Index order
	// The memory (ExportMemory, {1, MaxPages}), the two mutable i32
	// globals (ExportHeap, ExportBail) and the function ExportEnter
	// (EnterSig) are always present.
}

// EnterSig is the signature of the ExportEnter function.
func EnterSig() FuncSig { return FuncSig{Params: []ValType{I32}} }

// Output is the result of Emit.
type Output struct {
	Wasm     []byte
	Manifest Manifest
}

// Host is a function generated code may import. The runtime provides them
// from libm.wasm (package libm), compiled from the libc QuickJS-NG runs;
// Emit imports only those it needs.
type Host struct {
	Name string
	Sig  FuncSig
	// Exactly one of the following is set, matching Sig.
	F1 func(float64) float64          // (f64) -> f64
	F2 func(float64, float64) float64 // (f64, f64) -> f64
	I1 func(float64) int32            // (f64) -> i32
}

var (
	sigF1 = FuncSig{Params: []ValType{F64}, Results: []ValType{F64}}
	sigF2 = FuncSig{Params: []ValType{F64, F64}, Results: []ValType{F64}}
	sigI1 = FuncSig{Params: []ValType{F64}, Results: []ValType{I32}}
)

// Hosts lists every function generated code may import, by import name,
// with a Go implementation bit-identical to QuickJS-NG's Math functions and
// % (see package jsmath): the reference libm.wasm is tested against, and
// what the package's own tests link. Generated code computes % inline (an
// exact port of the same fmod); "fmod" stays in the table so that the
// import ABI, and modules cached against it, do not change.
var Hosts = []Host{
	{Name: "fmod", Sig: sigF2, F2: jsmath.Mod},
	{Name: "pow", Sig: sigF2, F2: JSPow},
	{Name: "to_int32_slow", Sig: sigI1, I1: ToInt32},
	{Name: "sin", Sig: sigF1, F1: jsmath.Sin},
	{Name: "cos", Sig: sigF1, F1: jsmath.Cos},
	{Name: "tan", Sig: sigF1, F1: jsmath.Tan},
	{Name: "asin", Sig: sigF1, F1: jsmath.Asin},
	{Name: "acos", Sig: sigF1, F1: jsmath.Acos},
	{Name: "atan", Sig: sigF1, F1: jsmath.Atan},
	{Name: "atan2", Sig: sigF2, F2: jsmath.Atan2},
	{Name: "exp", Sig: sigF1, F1: jsmath.Exp},
	{Name: "log", Sig: sigF1, F1: jsmath.Log},
	{Name: "log2", Sig: sigF1, F1: jsmath.Log2},
	{Name: "log10", Sig: sigF1, F1: jsmath.Log10},
	{Name: "cbrt", Sig: sigF1, F1: jsmath.Cbrt},
	{Name: "hypot", Sig: sigF2, F2: jsmath.Hypot},
}

// HostByName returns the Host with the given import name.
func HostByName(name string) (Host, bool) {
	for _, h := range Hosts {
		if h.Name == name {
			return h, true
		}
	}

	return Host{}, false
}

// JSPow implements ECMAScript Number::exponentiate (a ** b, Math.pow),
// bit-identical to QuickJS-NG.
func JSPow(a, b float64) float64 { return jsmath.Pow(a, b) }

// ToInt32 implements ECMAScript ToInt32 for any float64. Generated code
// inlines the |x| < 2^63 case and imports this only for the rest.
func ToInt32(x float64) int32 {
	if math.IsNaN(x) || math.IsInf(x, 0) {
		return 0
	}

	m := math.Mod(math.Trunc(x), 1<<32)
	if m < 0 {
		m += 1 << 32
	}

	return int32(uint32(m))
}

// Per-function engine limits (Wasmtime's validator). Emit fails for a
// function beyond them; a middle end skips such functions beforehand by
// checking WasmParams and LocalBound.
const (
	MaxParams = 1000   // Wasm parameters of one function
	MaxLocals = 50_000 // Wasm locals of one function, parameters included
)

// WasmParams returns the number of Wasm parameters f has under the function
// ABI (a Number is one, an array two, an ignored parameter none).
func WasmParams(f *ir.Func) int {
	n := 0

	for _, p := range f.Params {
		switch p.Kind {
		case ir.KindNumber:
			n++
		case ir.KindArray:
			n += 2
		}
	}

	return n
}

// LocalBound returns an upper bound of the Wasm locals, parameters
// included, that Emit uses for f: at most two per parameter and per value,
// one arena save local per block, and the scratch locals.
func LocalBound(f *ir.Func) int {
	return 2*len(f.Params) + 2*f.NumValues + len(f.Blocks) + 11
}

// Emit lowers mod to a Wasm binary. Every ir.Func must already pass
// ir.Verify. Emit returns an error (it never panics) when it meets IR it
// cannot lower; the caller treats that as an internal compiler error.
func Emit(mod *ir.Module) (*Output, error) { return emit(mod) }
