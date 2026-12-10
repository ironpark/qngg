package regexpjit

import "github.com/ironpark/qngg/aot/internal/wasmenc"

// Exports of the module built by PendingModule.
const (
	// PendingExport is the stand-in installed in a pattern's table slot while
	// its real code compiles in the background. It returns the JIT fallback
	// code so QuickJS runs lre_exec, and calls the poll import every
	// PendingPollInterval executions so the host can install finished code.
	PendingExport = "pending"
	// FallbackExport always returns the JIT fallback code. It replaces
	// PendingExport for patterns whose background compilation was declined.
	FallbackExport = "fallback"

	// PendingPollInterval is how many executions of PendingExport (summed
	// over all pending patterns of an instance) separate two poll calls.
	PendingPollInterval = 32

	// ExecFallback is the exec result that makes QuickJS's
	// qjs_lre_exec_jit fall back to lre_exec (QJS_REGEXP_JIT_FALLBACK).
	ExecFallback = -100
)

// PendingModule returns a Core Wasm module exporting PendingExport and
// FallbackExport, both with the exec signature of compiled patterns:
//
//	(ctx, capture, cbuf, cindex, clen, cbuf_type, bt_stack, bt_cap) -> i32
//
// It imports pollModule.pollName as a () -> () function.
func PendingModule(pollModule, pollName string) []byte {
	execParams := []byte{valI32, valI32, valI32, valI32, valI32, valI32, valI32, valI32}

	types := wasmenc.AppendULEB(nil, 2)
	types = wasmenc.AppendFuncType(types, nil, nil)                   // 0: poll
	types = wasmenc.AppendFuncType(types, execParams, []byte{valI32}) // 1: exec

	imports := wasmenc.AppendULEB(nil, 1)
	imports = wasmenc.AppendName(imports, pollModule)
	imports = wasmenc.AppendName(imports, pollName)
	imports = append(imports, wasmenc.ExternFunc)
	imports = wasmenc.AppendULEB(imports, 0)

	funcs := wasmenc.AppendFuncTypeIndices(nil, []uint32{1, 1})

	// One mutable i32 execution counter, initialized to 0.
	globals := wasmenc.AppendULEB(nil, 1)
	globals = append(globals, valI32, 0x01, wasmenc.OpI32Const)
	globals = wasmenc.AppendSLEB(globals, 0)
	globals = append(globals, wasmenc.OpEnd)

	exports := wasmenc.AppendULEB(nil, 2)
	exports = wasmenc.AppendName(exports, PendingExport)
	exports = append(exports, wasmenc.ExternFunc)
	exports = wasmenc.AppendULEB(exports, 1) // func 0 is the import
	exports = wasmenc.AppendName(exports, FallbackExport)
	exports = append(exports, wasmenc.ExternFunc)
	exports = wasmenc.AppendULEB(exports, 2)

	// pending: n = n + 1; if (n & (interval-1)) == 0 { poll() }; return fallback
	pending := []byte{wasmenc.OpGlobalGet, 0, wasmenc.OpI32Const}
	pending = wasmenc.AppendSLEB(pending, 1)
	pending = append(pending, wasmenc.OpI32Add, wasmenc.OpGlobalSet, 0)
	pending = append(pending, wasmenc.OpGlobalGet, 0, wasmenc.OpI32Const)
	pending = wasmenc.AppendSLEB(pending, PendingPollInterval-1)
	pending = append(pending, wasmenc.OpI32And, wasmenc.OpI32Eqz)
	pending = append(pending, wasmenc.OpIf, wasmenc.TypeVoid, wasmenc.OpCall, 0, wasmenc.OpEnd)
	pending = append(pending, wasmenc.OpI32Const)
	pending = wasmenc.AppendSLEB(pending, ExecFallback)

	fallback := wasmenc.AppendSLEB([]byte{wasmenc.OpI32Const}, ExecFallback)

	code := wasmenc.AppendULEB(nil, 2)
	code = wasmenc.AppendFuncBody(code, nil, pending)
	code = wasmenc.AppendFuncBody(code, nil, fallback)

	out := wasmenc.AppendHeader(nil)
	out = wasmenc.AppendSection(out, wasmenc.SecType, types)
	out = wasmenc.AppendSection(out, wasmenc.SecImport, imports)
	out = wasmenc.AppendSection(out, wasmenc.SecFunction, funcs)
	out = wasmenc.AppendSection(out, wasmenc.SecGlobal, globals)
	out = wasmenc.AppendSection(out, wasmenc.SecExport, exports)

	return wasmenc.AppendSection(out, wasmenc.SecCode, code)
}
