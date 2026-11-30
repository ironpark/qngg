// Package typescript runs TypeScript in QNGG runtimes. Set Transform as
// Config.Transform, and the runtime compiles TypeScript to JavaScript as it
// loads it:
//
//	rt, err := qngg.New(qngg.Config{CWD: dir, Transform: typescript.Transform})
//	...
//	result, err := rt.EvalFile(ctx, "main.ts", qngg.AsModule())
//
// The compiler is the one of TypeScript 7, through
// github.com/ironpark/exits. Like tsc with isolatedModules, it compiles each
// file on its own and only removes types, without checking them: a type
// error does not stop the code from running, but a syntax error does. Run
// tsc to check types.
//
// Error locations refer to the compiled JavaScript, whose lines can differ
// from those of the TypeScript code.
package typescript

import (
	"context"
	"fmt"
	"strings"

	"github.com/ironpark/exits"
	"github.com/ironpark/exits/ts/core"
	"github.com/ironpark/exits/ts/diagnostics"

	"github.com/ironpark/qngg"
)

// Transform compiles code whose name ends in .ts or .mts with Transpile,
// and returns other code unchanged. It is meant for Config.Transform.
func Transform(name, src string) (string, error) {
	if !IsTypeScript(name) {
		return src, nil
	}

	return Transpile(name, src)
}

// IsTypeScript reports whether name is the name of TypeScript code that
// Transform compiles: whether it ends in .ts or .mts. Declaration files,
// .tsx files and CommonJS .cts files are not.
func IsTypeScript(name string) bool {
	return (strings.HasSuffix(name, ".ts") || strings.HasSuffix(name, ".mts")) &&
		!strings.HasSuffix(name, ".d.ts") && !strings.HasSuffix(name, ".d.mts")
}

// Transpile compiles the TypeScript code src to JavaScript for QuickJS-NG.
// The code keeps its modules and needs no helpers beyond those emitted
// inline; syntax that QuickJS-NG lacks, such as decorators, is lowered to
// ES2023. name names the code in errors and decides, as for tsc, whether it
// is a module: .mts code always is, and .ts code when it imports or exports.
// Syntax errors are returned as an *qngg.Error named "SyntaxError".
func Transpile(name, src string) (string, error) {
	out, err := exits.Transpile(context.Background(), src,
		exits.WithTranspileFileName(name),
		exits.WithTranspileDiagnostics(true),
		exits.WithTranspileCompilerOptions(&core.CompilerOptions{
			Target: core.ScriptTargetES2023,
			Module: core.ModuleKindESNext,
		}))
	if err != nil {
		return "", fmt.Errorf("typescript: %s: %w", name, err)
	}

	var errs []string

	for _, d := range out.Diagnostics {
		if d.Category() != diagnostics.CategoryError {
			continue
		}

		diag := exits.FormatDiagnostic(d)
		if diag.Line > 0 {
			errs = append(errs, fmt.Sprintf("%s:%d:%d: %s (TS%d)", name, diag.Line, diag.Column, diag.Message, diag.Code))
		} else {
			errs = append(errs, fmt.Sprintf("%s: %s (TS%d)", name, diag.Message, diag.Code))
		}
	}

	if len(errs) > 0 {
		return "", &qngg.Error{Name: "SyntaxError", Message: strings.Join(errs, "\n")}
	}

	return out.OutputText, nil
}
