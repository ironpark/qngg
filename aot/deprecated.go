package aot

import (
	"context"

	"github.com/ironpark/qngg"
)

// The names below date from the baseline compiler, which v0.12.0 removed.
// They remain as aliases so existing callers keep compiling.

// EvalBaseline is Eval.
//
// Deprecated: Use Eval.
func EvalBaseline(
	ctx context.Context, rt *qngg.Runtime, src string, cfg ...EvalConfig,
) (*qngg.Value, *EvalBinding, error) {
	return Eval(ctx, rt, src, cfg...)
}

// EvalBaselineFile is EvalFile.
//
// Deprecated: Use EvalFile.
func EvalBaselineFile(
	ctx context.Context, rt *qngg.Runtime, path string, cfg ...EvalConfig,
) (*qngg.Value, *EvalBinding, error) {
	return EvalFile(ctx, rt, path, cfg...)
}

// EvalBaselineBytecode is EvalBytecode.
//
// Deprecated: Use EvalBytecode.
func EvalBaselineBytecode(
	ctx context.Context, rt *qngg.Runtime, bytecode []byte, cfg ...EvalConfig,
) (*qngg.Value, *EvalBinding, error) {
	return EvalBytecode(ctx, rt, bytecode, cfg...)
}

// EvalBaselineProgram is EvalProgram.
//
// Deprecated: Use EvalProgram.
func EvalBaselineProgram(
	ctx context.Context, rt *qngg.Runtime, prog *qngg.Program, cfg ...EvalConfig,
) (*qngg.Value, *EvalBinding, error) {
	return EvalProgram(ctx, rt, prog, cfg...)
}

// BaselineConfig is EvalConfig.
//
// Deprecated: Use EvalConfig.
type BaselineConfig = EvalConfig

// BaselineBinding is EvalBinding.
//
// Deprecated: Use EvalBinding.
type BaselineBinding = EvalBinding

// BaselineStats is EvalStats.
//
// Deprecated: Use EvalStats.
type BaselineStats = EvalStats

// BaselineSkip is EvalSkip.
//
// Deprecated: Use EvalSkip.
type BaselineSkip = EvalSkip
