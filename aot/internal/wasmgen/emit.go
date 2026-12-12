package wasmgen

import (
	"errors"
	"fmt"

	"github.com/ironpark/qngg/aot/internal/ir"
	"github.com/ironpark/qngg/aot/internal/mir/kernel"
)

// EmitOptions configures EmitWithOptions.
type EmitOptions struct {
	// FastMath emits pure-Wasm fast approximations (<= ~2-4 ULP, handling
	// ECMAScript NaN/±0/±Inf edge cases) for transcendental Math functions
	// (sin, cos, tan, exp, log, pow) instead of exact 0-ULP libm.wasm calls.
	FastMath bool
}

// EmitWithOptions lowers mod to a Wasm binary with the given options.
func EmitWithOptions(mod *ir.Module, opt EmitOptions) (*Output, error) {
	return emitWithOptions(mod, opt)
}

// moduleEmitter holds what lowering one function needs to know about the
// rest of the module, and records which module-level helpers the lowered
// code uses.
type moduleEmitter struct {
	kernels map[int]*kernel.Graph // automatic array kernels, by lowered function index
	mod     *ir.Module
	allocs  []bool // allocs[i]: Funcs[i] may allocate, directly or through calls

	hostUsed     []bool // by Hosts index
	allocUsed    bool
	fastMath     bool
	fastMathUsed [numFastMath]bool

	// Shared-memory Tier 2 mode (EmitShared only; all zero for standard Emit).
	shared            bool
	disableInterrupts bool
	disableStackCheck bool
	recursive         []bool // Funcs[i] participates in a non-self-tail recursion cycle
	funcCanBail       []bool // Funcs[i] may set $bail != 0 (deopt or interrupt)
	needRecDepth      bool
	needPollInt       bool
}

func emit(mod *ir.Module) (*Output, error) { return emitWithOptions(mod, EmitOptions{}) }

func emitWithOptions(mod *ir.Module, opt EmitOptions) (*Output, error) {
	if mod == nil {
		return nil, errors.New("wasmgen: nil module")
	}

	for i, f := range mod.Funcs {
		if f == nil {
			return nil, fmt.Errorf("wasmgen: Module.Funcs[%d] is nil", i)
		}

		if f.Index != i {
			return nil, fmt.Errorf("wasmgen: Module.Funcs[%d] has Index %d", i, f.Index)
		}

		if err := ir.Verify(f, mod); err != nil {
			return nil, fmt.Errorf("wasmgen: %w", err)
		}
	}

	m := &moduleEmitter{
		mod:      mod,
		allocs:   allocatingFuncs(mod),
		hostUsed: make([]bool, len(Hosts)),
		fastMath: opt.FastMath,
	}

	w := &moduleWriter{}

	for _, f := range mod.Funcs {
		mf, err := lowerFunc(m, f)
		if err != nil {
			return nil, fmt.Errorf("wasmgen: f%d (%s): %w", f.Index, f.Name, err)
		}

		w.funcs = append(w.funcs, mf)
		w.exports = append(w.exports, FuncExport{Name: FuncExportName(f.Index), Index: f.Index, Sig: mf.sig})
	}

	if m.allocUsed {
		w.funcs = append(w.funcs, allocFunc())
	}

	var fastMathLocalIdx [numFastMath]uint32
	for k := range numFastMath {
		if m.fastMathUsed[k] {
			fastMathLocalIdx[k] = uint32(len(w.funcs))
			w.funcs = append(w.funcs, buildFastMathFunc(m, k))
		}
	}

	// $enter is always the last defined function.
	w.funcs = append(w.funcs, enterFunc())

	// Imports in Hosts order, so the import list depends only on which
	// hosts the code uses.
	hostIndex := make([]uint32, len(Hosts))

	for h, used := range m.hostUsed {
		if used {
			hostIndex[h] = uint32(len(w.imports))
			w.imports = append(w.imports, Import{Name: Hosts[h].Name, Sig: Hosts[h].Sig})
		}
	}

	nImports := uint32(len(w.imports))
	index := func(r funcRef) uint32 {
		switch r.kind {
		case refHost:
			return hostIndex[r.index]
		case refFunc:
			return nImports + uint32(r.index)
		case refFastMath:
			return nImports + fastMathLocalIdx[r.index]
		default: // refAlloc
			return nImports + uint32(len(mod.Funcs))
		}
	}

	wasm := w.bytes(index, func(ex FuncExport) uint32 { return nImports + uint32(ex.Index) },
		nImports+uint32(len(w.funcs)-1))

	return &Output{
		Wasm:     wasm,
		Manifest: Manifest{Imports: w.imports, Funcs: w.exports},
	}, nil
}

// enterFunc builds $enter(heap i32): $heap = heap; $bail = 0.
func enterFunc() moduleFunc {
	c := &code{}
	c.localGet(0)
	c.globalSet(globalHeap)
	c.i32Const(0)
	c.globalSet(globalBail)

	return moduleFunc{sig: EnterSig(), body: c}
}

// Hosts indices of the imports the lowering refers to by name, and of the
// transcendental MathFns (whose Hosts carry the MathFns name). They are
// resolved once from the frozen Hosts table; TestHostTable checks that
// they all exist.
var (
	hostPow        = hostIndex("pow")
	hostToInt32    = hostIndex("to_int32_slow")
	mathHostByFunc = mathHosts()
)

func hostIndex(name string) int {
	for i, h := range Hosts {
		if h.Name == name {
			return i
		}
	}

	return -1
}

func mathHosts() [ir.NumMathFns]int {
	var out [ir.NumMathFns]int

	for fn, info := range ir.MathFns {
		out[fn] = -1
		if info.Transcendental {
			out[fn] = hostIndex(info.Name)
		}
	}

	return out
}

// useHost returns the reference to Hosts[h], recording the import.
func (m *moduleEmitter) useHost(h int) funcRef {
	m.hostUsed[h] = true

	return funcRef{kind: refHost, index: h}
}

// allocatingFuncs reports, per function, whether calling it may allocate
// arena memory: it contains OpNewArray or calls (or tail-calls) a function
// that may.
func allocatingFuncs(mod *ir.Module) []bool {
	n := len(mod.Funcs)
	allocs := make([]bool, n)
	callers := make([][]int, n) // callers[g]: functions calling g

	var work []int

	for i, f := range mod.Funcs {
		for _, b := range f.Blocks {
			for _, v := range b.Insts {
				switch v.Op {
				case ir.OpNewArray:
					if !allocs[i] {
						allocs[i] = true
						work = append(work, i)
					}
				case ir.OpCall:
					callers[v.Aux] = append(callers[v.Aux], i)
				}
			}

			if b.Term.Kind == ir.TermTailCall {
				callers[b.Term.Callee] = append(callers[b.Term.Callee], i)
			}
		}
	}

	for len(work) > 0 {
		g := work[len(work)-1]
		work = work[:len(work)-1]

		for _, c := range callers[g] {
			if !allocs[c] {
				allocs[c] = true
				work = append(work, c)
			}
		}
	}

	return allocs
}

// funcSig is the Wasm signature of f under the function ABI.
func funcSig(f *ir.Func) FuncSig {
	var sig FuncSig

	for _, p := range f.Params {
		switch p.Kind {
		case ir.KindNumber:
			sig.Params = append(sig.Params, F64)
		case ir.KindArray:
			sig.Params = append(sig.Params, I32, I32)
		}
	}

	switch f.Result.Kind {
	case ir.KindNumber:
		sig.Results = []ValType{F64}
	case ir.KindBool:
		sig.Results = []ValType{I32}
	}

	return sig
}
