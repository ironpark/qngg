package rtmod

import (
	"fmt"

	"github.com/ironpark/qngg/aot/internal/qjsbc"
)

// Limits on MIR compilation of a single function. Functions exceeding
// these fall back cleanly to the QuickJS interpreter.
const (
	maxBaselineLocals = 45_000

	// maxBaselineInsts caps the QuickJS bytecode instructions of a function.
	// Wasmtime compiles each function in one piece, and Cranelift's time and
	// memory grow faster than linearly with function size: a 39,416-instruction
	// webpack module factory in prettier took 57 s to compile (mostly in
	// register allocation), coffeescript's 38,404-instruction Jison parser
	// tables 40 s, and an 88,166-instruction function over 37 GB. Such
	// functions are module factories and generated tables that run once, so
	// the interpreter loses nothing on them.
	maxBaselineInsts = 32_768

	// Keep the estimate in sync with the var-ref spill threshold in mir/codegen.
	maxVarRefLocals = 16
)

// UnsupportedReason reports why fn cannot be compiled by MIR, or "" if
// all opcodes and function flags are supported.
func UnsupportedReason(fn *qjsbc.Func) (string, int) {
	if fn.Kind != qjsbc.FuncNormal {
		return fmt.Sprintf("non-normal function kind %d", fn.Kind), -1
	}

	if len(fn.Insts) == 0 {
		return "empty bytecode", -1
	}

	if fn.VarRefCount > 0 && len(fn.VarDefs) != fn.ArgCount+fn.VarCount {
		return "captured var_refs without vardefs metadata", -1
	}

	// Reserve headroom for params (6), internal pointers, and scratch locals.
	estLocals := fn.ArgCount + fn.VarCount + fn.StackSize + 32
	if fn.VarRefCount <= maxVarRefLocals {
		estLocals += fn.VarRefCount
	}

	if estLocals > maxBaselineLocals {
		return fmt.Sprintf("local count %d exceeds limit %d", estLocals, maxBaselineLocals), -1
	}

	if len(fn.Insts) > maxBaselineInsts {
		return fmt.Sprintf("%d bytecode instructions exceed limit %d", len(fn.Insts), maxBaselineInsts), -1
	}

	for _, in := range fn.Insts {
		if !isSupportedOp(in.Op) {
			return fmt.Sprintf("unsupported opcode %s", in.Op), in.PC
		}
	}

	return "", -1
}

// isSupportedOp reports whether op is lowered by the MIR compiler.
func isSupportedOp(op qjsbc.Op) bool {
	switch op {
	case qjsbc.OpInvalid,
		qjsbc.OpEval, qjsbc.OpApplyEval,
		qjsbc.OpImport,
		qjsbc.OpWithGetVar, qjsbc.OpWithPutVar, qjsbc.OpWithDeleteVar,
		qjsbc.OpWithMakeRef, qjsbc.OpWithGetRef, qjsbc.OpWithGetRefUndef,
		qjsbc.OpForAwaitOfStart,
		qjsbc.OpInitialYield, qjsbc.OpYield, qjsbc.OpYieldStar, qjsbc.OpAsyncYieldStar,
		qjsbc.OpAwait, qjsbc.OpReturnAsync,
		qjsbc.OpUsingDisposeInit, qjsbc.OpUsingDispose, qjsbc.OpUsingDisposeAsync,
		qjsbc.OpUsingDisposeMerge, qjsbc.OpUsingDisposeEnd, qjsbc.OpUsingCheck:
		return false
	default:
		return true
	}
}
