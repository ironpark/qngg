package qngg

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type evalTest struct {
	name        string
	file        string
	code        string
	options     []EvalOption
	prepare     func(*Runtime)
	useByteCode bool
	wantError   bool
	expectErr   func(*testing.T, error)
	expectValue func(*testing.T, *Value, error)
}

func testGlobalModeEvaluation(t *testing.T) {
	t.Run("Basic_Scripts", func(t *testing.T) {
		tests := []evalTest{
			{name: "no_result_statement", file: "global_no_result.js", code: "const a = 55555", expectValue: func(t *testing.T, val *Value, err error) { assert.True(t, val.IsUndefined()) }},
			{name: "expression_result", file: "global_has_result.js", code: "55555", expectValue: func(t *testing.T, val *Value, err error) { assert.Equal(t, int32(55555), val.Int32()) }},
			{name: "syntax_error", file: "syntax_error.js", code: "const a = (", expectErr: func(t *testing.T, err error) { assert.Error(t, err); assert.Contains(t, err.Error(), "SyntaxError") }},
			{name: "runtime_error", file: "throw_error.js", code: "throw new Error('test error')", expectErr: func(t *testing.T, err error) { assert.Error(t, err); assert.Contains(t, err.Error(), "test error") }},
		}
		runEvalTests(t, tests, "")
	})

	t.Run("Top_Level_Await", func(t *testing.T) {
		tests := []evalTest{
			{name: "top_level_await_error_without_flag", file: "global_top_level_await_error.js", code: "await Promise.resolve(42)", expectErr: func(t *testing.T, err error) { assert.Error(t, err); assert.Contains(t, err.Error(), "SyntaxError") }},
			{name: "top_level_await_works_with_flag", file: "global_top_level_await_works.js", code: "await Promise.resolve(42)", options: []EvalOption{WithTopLevelAwait()}, expectValue: func(t *testing.T, val *Value, err error) { assert.Equal(t, int32(42), val.Int32()) }},
		}
		runEvalTests(t, tests, "")
	})

	t.Run("From_Test_Files", func(t *testing.T) {
		globalTests := genModeGlobalTests(t)
		runModeGlobalTests(t, globalTests, false) // File mode
		runModeGlobalTests(t, globalTests, true)  // Script mode
	})
}

func testModuleModeEvaluation(t *testing.T) {
	t.Run("Basic_Modules", func(t *testing.T) {
		tests := []evalTest{
			{name: "no_result_statement", file: "module_no_result.js", code: "const a = 55555", options: []EvalOption{WithModule()}, expectValue: func(t *testing.T, val *Value, err error) { assert.True(t, val.IsUndefined()) }},
			{name: "no_default_export", file: "module_no_default_export.js", code: "export const a = 55555", options: []EvalOption{WithModule()}, expectValue: func(t *testing.T, val *Value, err error) { assert.True(t, val.IsUndefined()) }},
			{name: "has_default_export", file: "module_has_result.js", code: "export default 55555", options: []EvalOption{WithModule()}, expectValue: func(t *testing.T, val *Value, err error) { assert.Equal(t, int32(55555), val.Int32()) }},
		}
		runEvalTests(t, tests, "")
	})

	t.Run("Top_Level_Await", func(t *testing.T) {
		tests := []evalTest{
			{name: "module_top_level_await", file: "module_top_level_await.js", code: `async function main() { const res = await Promise.resolve(42); return res; } export default await main();`, options: []EvalOption{WithModule()}, expectValue: func(t *testing.T, val *Value, err error) { assert.Equal(t, int32(42), val.Int32()) }},
		}
		runEvalTests(t, tests, "")
	})

	t.Run("From_Test_Files", func(t *testing.T) {
		moduleTests := genModeModuleTests(t)
		runModeModuleTests(t, moduleTests, false) // File mode
		runModeModuleTests(t, moduleTests, true)  // Script mode
	})
}

func testLoadOperations(t *testing.T) {
	tests := []evalTest{
		{
			name:      "empty_filename_error",
			file:      "",
			wantError: true,
			expectErr: func(t *testing.T, err error) {
				assert.Equal(t, ErrInvalidFileName, err)
			},
		},
		{
			name: "load_module_code",
			file: "01_load_module_code.js",
			code: "export const moduleExported = 55555",
			expectValue: func(t *testing.T, val *Value, err error) {
				assert.Equal(t, int32(55555), val.Int32())
			},
		},
		{
			name: "load_module_file",
			file: "02_load_module_file.js",
			expectValue: func(t *testing.T, val *Value, err error) {
				assert.Equal(t, "exported from module file", val.String())
			},
		},
		{
			name:        "load_module_bytecode",
			file:        "03_load_module_bytecode.js",
			code:        "export const moduleExported = 55555",
			useByteCode: true,
			expectValue: func(t *testing.T, val *Value, err error) {
				assert.Equal(t, int32(55555), val.Int32())
			},
		},
		{
			name: "mixed_loading_scenario",
			file: "03_mixed_load.js",
			prepare: func(rt *Runtime) {
				noErr(rt.LoadModule(context.Background(), "mod_a.js", "export const getA = () => 'A';"))
				noErr(rt.LoadModuleFile(context.Background(), "./tests/testdata/04_load/03_mixed/mod_b"))
				noErr(rt.LoadModuleFile(context.Background(), "./tests/testdata/04_load/03_mixed/mod_c"))
				bytesD := must(rt.Compile("export const getD = () => 'D';", WithFilename("mod_d.js"), WithModule()))
				noErr(rt.LoadModuleProgram(context.Background(), bytesD))
				bytesE := must(rt.CompileFile("./tests/testdata/04_load/03_mixed/mod_e", WithModule()))
				noErr(rt.LoadModuleProgram(context.Background(), bytesE))
			},
			code: `import { getA } from 'mod_a.js'; import { getB } from './03_mixed/mod_b'; import { getC } from './03_mixed/mod_c'; import { getD } from 'mod_d.js'; import { getE } from './03_mixed/mod_e'; export const moduleExported = getA() + getB() + getC() + getD() + getE();`,
			expectValue: func(t *testing.T, val *Value, err error) {
				assert.Equal(t, "ABCDE", val.String())
			},
		},
	}

	runLoadTests(t, tests, "./tests/testdata/04_load")
}

func runEvalTests(t *testing.T, tests []evalTest, basePath string) {
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rt := must(New(WithDir(".")))
			defer rt.Close()

			if test.prepare != nil {
				test.prepare(rt)
			}

			testFile := test.file
			if basePath != "" && testFile != "" {
				testFile = path.Join(basePath, test.file)
			}

			var (
				val *Value
				err error
			)

			evalOpts := append([]EvalOption{WithFilename(testFile)}, test.options...)

			switch {
			case test.code != "" && test.useByteCode:
				prog := must(rt.Compile(test.code, evalOpts...))
				val, err = rt.Run(context.Background(), prog, test.options...)
			case test.code != "":
				val, err = rt.Eval(context.Background(), test.code, evalOpts...)
			default:
				val, err = rt.EvalFile(context.Background(), testFile, test.options...)
			}

			if val != nil {
				defer val.Free()
			}

			if test.wantError {
				assert.Error(t, err)
				if test.expectErr != nil {
					test.expectErr(t, err)
				}
				return
			}

			if test.expectErr != nil {
				test.expectErr(t, err)
				return
			}

			assert.NoError(t, err)
			if test.expectValue != nil {
				test.expectValue(t, val, err)
			}
		})
	}
}

func runCompileTests(t *testing.T, tests []evalTest, basePath string) {
	t.Run("compile_error", func(t *testing.T) {
		rt := must(New(WithDir(".")))
		defer rt.Close()

		_, err := rt.Compile("const a = (", WithFilename("compile_error.js"))
		assert.Error(t, err)
	})

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rt := must(New(WithDir(".")))
			defer rt.Close()

			testFile := path.Join(basePath, test.file)

			// Compile phase
			var (
				prog *Program
				err  error
			)
			if test.code != "" {
				evalOpts := append([]EvalOption{WithFilename(testFile)}, test.options...)
				prog, err = rt.Compile(test.code, evalOpts...)
			} else {
				prog, err = rt.CompileFile(testFile, test.options...)
			}
			assert.NoError(t, err)
			assert.NotNil(t, prog)
			assert.NotEmpty(t, prog.Bytes())

			// Execute phase
			val, err := rt.Run(context.Background(), prog, test.options...)
			defer val.Free()
			assert.NoError(t, err)
			if test.expectValue != nil {
				test.expectValue(t, val, err)
			}
		})
	}
}

func runLoadTests(t *testing.T, tests []evalTest, basePath string) {
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rt := must(New(WithDir(".")))
			defer rt.Close()

			if test.prepare != nil {
				test.prepare(rt)
			}

			testFile := test.file
			if testFile != "" {
				testFile = path.Join(basePath, test.file)
			}

			var err error

			switch {
			case test.code != "" && test.useByteCode:
				bytecode := must(rt.Compile(test.code, WithFilename(testFile), WithModule()))
				err = rt.LoadModuleProgram(context.Background(), bytecode)
			case test.code != "":
				err = rt.LoadModule(context.Background(), testFile, test.code)
			default:
				err = rt.LoadModuleFile(context.Background(), testFile)
			}

			if test.expectErr != nil {
				test.expectErr(t, err)
				return
			}

			if test.wantError {
				assert.Error(t, err)
				return
			}

			// Test by importing the loaded module
			val, err := rt.Eval(context.Background(), `import { moduleExported } from '`+testFile+`'; export default moduleExported`, WithFilename("import_"+test.name), WithModule())
			defer val.Free()
			assert.NoError(t, err)
			if test.expectValue != nil {
				test.expectValue(t, val, err)
			}
		})
	}
}

func TestEval(t *testing.T) {
	t.Run("Invalid_Inputs", func(t *testing.T) {
		tests := []evalTest{
			{
				name:      "empty_filename",
				file:      "",
				wantError: true,
				expectErr: func(t *testing.T, err error) {
					assert.Equal(t, ErrInvalidFileName, err)
				},
			},
			{
				name:      "empty_filename",
				file:      "",
				wantError: true,
				expectErr: func(t *testing.T, err error) {
					assert.Equal(t, ErrInvalidFileName, err)
				},
			},
		}
		runEvalTests(t, tests, "")
	})

	t.Run("Invalid_Inputs", func(t *testing.T) {
		tests := []evalTest{
			{name: "empty_filename", file: "", wantError: true, expectErr: func(t *testing.T, err error) { assert.Equal(t, ErrInvalidFileName, err) }},
		}
		runEvalTests(t, tests, "")
	})

	t.Run("Load_Operations", func(t *testing.T) {
		testLoadOperations(t)
	})

	t.Run("Error_Normalization", func(t *testing.T) {
		tests := []evalTest{
			{name: "throw_error_normalization", file: "error_test.js", code: `throw new Error("ThrowError test")`, expectErr: func(t *testing.T, err error) {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), "ThrowError test")
			}},
			{name: "error_objects_are_values", file: "error_test.js", code: `new Error("IsError test")`, expectValue: func(t *testing.T, val *Value, err error) {
				assert.True(t, val.IsError())
				assert.Equal(t, "Error: IsError test", val.String())
			}},
		}
		runEvalTests(t, tests, "")
	})
}

// Module Loading Tests
func TestModuleLoading(t *testing.T) {
	t.Run("File_Resolution", func(t *testing.T) {
		tests := []evalTest{
			{
				name:    "file_not_found",
				file:    "not_found.js",
				options: []EvalOption{WithModule()},
				expectErr: func(t *testing.T, err error) {
					assert.Error(t, err)
					assert.Contains(t, err.Error(), "No such file or directory: tests/testdata/00_loader/not_found.js")
				},
			},
			{
				name:    "real_filename",
				file:    "01_realname/file.js",
				options: []EvalOption{WithModule()},
				expectValue: func(t *testing.T, val *Value, err error) {
					assert.Equal(t, "Hello, World!", val.String())
				},
			},
		}
		runEvalTests(t, tests, "./tests/testdata/00_loader")
	})

	t.Run("Auto_Extensions", func(t *testing.T) {
		tests := []evalTest{
			{
				name:    "auto_index_js",
				file:    "02_autoindexjs",
				options: []EvalOption{WithModule()},
				expectValue: func(t *testing.T, val *Value, err error) {
					assert.Equal(t, "autoindexjs", val.String())
				},
			},
			{
				name:    "auto_index_mjs",
				file:    "03_autoindexmjs",
				options: []EvalOption{WithModule()},
				expectValue: func(t *testing.T, val *Value, err error) {
					assert.Equal(t, "autoindexmjs", val.String())
				},
			},
			{
				name:    "auto_ext_js",
				file:    "04_autoextjs/file",
				options: []EvalOption{WithModule()},
				expectValue: func(t *testing.T, val *Value, err error) {
					assert.Equal(t, "file.js", val.String())
				},
			},
			{
				name:    "auto_ext_mjs",
				file:    "05_autoextmjs/file",
				options: []EvalOption{WithModule()},
				expectValue: func(t *testing.T, val *Value, err error) {
					assert.Equal(t, "file.mjs", val.String())
				},
			},
		}
		runEvalTests(t, tests, "./tests/testdata/00_loader")
	})
}

// Compilation Tests
func TestCompilation(t *testing.T) {
	t.Run("Bytecode_Generation", func(t *testing.T) {
		tests := []evalTest{
			{name: "compile_global_code", file: "compile_global_code.js", code: "55555", expectValue: func(t *testing.T, val *Value, err error) { assert.Equal(t, int32(55555), val.Int32()) }},
			{name: "compile_global_file", file: "01_global/index.js", expectValue: func(t *testing.T, val *Value, err error) { assert.Equal(t, "Hello, World!", val.String()) }},
			{name: "compile_module_code", file: "compile_module_code.js", code: "export default 55555", options: []EvalOption{WithModule()}, expectValue: func(t *testing.T, val *Value, err error) { assert.Equal(t, int32(55555), val.Int32()) }},
			{name: "compile_module_file", file: "02_module/index.js", options: []EvalOption{WithModule()}, expectValue: func(t *testing.T, val *Value, err error) { assert.Equal(t, "Hello from lib_a", val.String()) }},
		}

		runCompileTests(t, tests, "./tests/testdata/03_compile")
	})
}

// Script Evaluation Tests
func TestScriptEvaluation(t *testing.T) {
	t.Run("Global_Mode", func(t *testing.T) {
		testGlobalModeEvaluation(t)
	})

	t.Run("Module_Mode", func(t *testing.T) {
		testModuleModeEvaluation(t)
	})
}

// evalWithin runs f, failing the test instead of hanging if it does not
// return within a few seconds. The runtime f uses is then left open, since
// closing it while f still runs would crash the test binary.
func evalWithin(t *testing.T, what string, f func() (*Value, error)) (*Value, error) {
	t.Helper()

	type result struct {
		val *Value
		err error
	}

	done := make(chan result, 1)
	go func() {
		val, err := f()
		done <- result{val, err}
	}()

	select {
	case r := <-done:
		return r.val, r.err
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not return", what)

		return nil, nil
	}
}

// TestEvalBytecodeMatchesEval checks that EvalBytecode of the bytecode Compile
// produces returns the same value or error as Eval of the source with the
// same options, and leaves the runtime usable.
func TestEvalBytecodeMatchesEval(t *testing.T) {
	tla := []EvalOption{WithTopLevelAwait()}
	mod := []EvalOption{WithModule()}

	tests := []struct {
		name string
		src  string
		opts []EvalOption
	}{
		{"script_value", "40 + 2", nil},
		{"script_throw", `throw new RangeError("stop");`, nil},
		{"script_throw_string", `throw "stop";`, nil},
		{"script_throw_in_function", `function f() { null.x; } f();`, nil},
		{"script_rejected_promise", `Promise.reject(new TypeError("no"))`, nil},
		{"module_default", "export default 42", mod},
		{"module_throw", `throw new RangeError("stop");`, mod},
		{"module_await", "export default await Promise.resolve(42)", mod},
		{"module_await_throw", `await 1; throw new RangeError("stop");`, mod},
		{"tla_value", "await 1; 42", tla},
		{"tla_const", "const x = await Promise.resolve(5); x * 2", tla},
		{"tla_without_await", "42", tla},
		{"tla_object", "await null; ({a: 1, b: [2]})", tla},
		{"tla_throw", `throw new RangeError("stop");`, tla},
		{"tla_await_throw", `await 1; throw new RangeError("stop");`, tla},
		{"tla_await_rejected", `await Promise.reject(new TypeError("no"));`, tla},
	}

	describe := func(val *Value, err error) string {
		if err != nil {
			return "error: " + err.Error()
		}
		defer val.Free()

		json, jsonErr := val.jsonStringify()
		if jsonErr != nil {
			json = "<" + jsonErr.Error() + ">"
		}

		return val.String() + " " + json
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()

			evalOpts := append([]EvalOption{WithFilename("t.js")}, test.opts...)

			evalRT := must(New())
			defer evalRT.Close()
			want := describe(evalRT.Eval(ctx, test.src, evalOpts...))
			wantAgain := describe(evalRT.Eval(ctx, test.src, evalOpts...))

			compileRT := must(New())
			bytecode, err := compileRT.Compile(test.src, evalOpts...)
			assert.NoError(t, err)

			// In the runtime that compiled it, then in another one. They are
			// closed only if EvalBytecode returns (see evalWithin).
			for _, rt := range []*Runtime{compileRT, must(New())} {
				got := describe(evalWithin(t, "EvalBytecode", func() (*Value, error) {
					return rt.Run(ctx, bytecode, test.opts...)
				}))
				assert.Equal(t, want, got)

				// The runtime still works, the bytecode included.
				again := describe(evalWithin(t, "EvalBytecode again", func() (*Value, error) {
					return rt.Run(ctx, bytecode, test.opts...)
				}))
				assert.Equal(t, wantAgain, again)
				assert.Equal(t, int32(2), must(rt.EvalAs[int32](ctx, "1 + 1", WithFilename("after.js"))))
				rt.Close()
			}
		})
	}
}

// TestEvalBytecodeInterrupted checks that cancelling script bytecode stops it
// with ErrInterrupted, like Eval.
func TestEvalBytecodeInterrupted(t *testing.T) {
	rt := must(New())
	bytecode := must(rt.Compile("for (;;) {}", WithFilename("loop.js")))

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	_, err := evalWithin(t, "EvalBytecode", func() (*Value, error) {
		return rt.Run(ctx, bytecode)
	})
	assert.ErrorIs(t, err, ErrInterrupted)
	rt.Close()
}

// EvalBytecode evaluates bytecode the way it was compiled, whatever the
// options say: the bytecode records whether it is a module or a script with
// top-level await.
func TestEvalBytecodeIgnoresKindOptions(t *testing.T) {
	kinds := map[string][]EvalOption{
		"script": nil,
		"module": {WithModule()},
		"tla":    {WithTopLevelAwait()},
	}
	sources := map[string]string{
		"script": "40 + 2",
		"module": "export default await Promise.resolve(42)",
		"tla":    "(await Promise.resolve(21)) * 2",
	}

	ctx := context.Background()

	rt := must(New())
	defer rt.Close()

	for compiled, compileOpts := range kinds {
		opts := append([]EvalOption{WithFilename("t.js")}, compileOpts...)
		bytecode, err := rt.Compile(sources[compiled], opts...)
		assert.NoError(t, err)

		for given, evalOpts := range kinds {
			t.Run(compiled+"_given_"+given, func(t *testing.T) {
				v, err := evalWithin(t, "EvalBytecode", func() (*Value, error) {
					return rt.Run(ctx, bytecode, evalOpts...)
				})
				if !assert.NoError(t, err) {
					return
				}
				defer v.Free()

				assert.Equal(t, int32(42), v.Int32())
			})
		}
	}
}

// Errors from bytecode, thrown or rejected, are those of the source, whatever
// the options EvalBytecode is given.
func TestEvalBytecodeErrorsIgnoreKindOptions(t *testing.T) {
	kinds := map[string][]EvalOption{
		"script": nil,
		"module": {WithModule()},
		"tla":    {WithTopLevelAwait()},
	}
	failing := []struct {
		kind, src string
	}{
		{"script", `throw new Error("boom")`},
		{"script", `Promise.reject(new Error("boom"))`},
		{"module", `throw new Error("boom"); export default 1`},
		{"module", `await Promise.reject(new Error("boom")); export default 1`},
		{"tla", `await Promise.reject(new Error("boom"))`},
		{"tla", `await 1; throw new Error("boom")`},
	}

	ctx := context.Background()

	for i, f := range failing {
		for given, evalOpts := range kinds {
			t.Run(fmt.Sprintf("%d_%s_given_%s", i, f.kind, given), func(t *testing.T) {
				rt := must(New())
				defer rt.Close()

				opts := append([]EvalOption{WithFilename("t.js")}, kinds[f.kind]...)

				_, want := rt.Eval(ctx, f.src, opts...)
				if !assert.Error(t, want) {
					return
				}

				bytecode, err := rt.Compile(f.src, opts...)
				if !assert.NoError(t, err) {
					return
				}

				_, got := evalWithin(t, "EvalBytecode", func() (*Value, error) {
					return rt.Run(ctx, bytecode, evalOpts...)
				})
				if assert.Error(t, got) {
					assert.Equal(t, want.Error(), got.Error())
				}
			})
		}
	}
}

func TestEvalLookaheadRegexpClearsException(t *testing.T) {
	t.Parallel()

	// QuickJS's js_parse_skip_parens_token lookahead can speculatively invoke
	// js_parse_regexp and fail before rewinding; it must clear the pending
	// exception so subsequent evaluation does not fail with a stale SyntaxError.
	const src = `function f_top0(fv1, fv2) {` +
		`lbl: while (({a: fv1, "b-c": fv1, [fv1]: 1, m() { return ((-(fv1)) & (fv1)); }})) {` +
		` if (fv1(fv1([fv1(null), ({a: null, "b-c": null, [null]: 1, m() { return null; }})]))) continue lbl; break lbl; }` +
		`if (fv1) {lbl: while ((function (fv3, fv4) {try {void 0;} catch (fv5) {void 0;} finally { }/é(?:x|y)*/u;}))` +
		` { if (0) continue lbl; break lbl; }} else {var fv6 = 0;}}`

	ctx := context.Background()

	rt := must(New())
	defer rt.Close()

	bc, err := rt.Compile(src, WithFilename("gen.js"))
	if !assert.NoError(t, err) {
		return
	}

	v, err := rt.Run(ctx, bc)
	if !assert.NoError(t, err) {
		return
	}
	v.Free()

	v2, err := rt.Eval(ctx, src, WithFilename("gen.js"))
	if !assert.NoError(t, err) {
		return
	}
	v2.Free()
}

// upperTransform turns `NUMBER` into 42 in code whose name ends in .up, and
// records the names it is called with.
type upperTransform struct {
	names []string
}

func (u *upperTransform) transform(name, src string) (string, error) {
	u.names = append(u.names, name)
	if !strings.HasSuffix(name, ".up") {
		return src, nil
	}

	if strings.Contains(src, "FAIL") {
		return "", &Error{Name: "SyntaxError", Message: "FAIL in " + name}
	}

	if strings.Contains(src, "PANIC") {
		panic("transform panicked")
	}

	return strings.ReplaceAll(src, "NUMBER", "42"), nil
}

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()

	for name, content := range files {
		path := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}
}

func TestTransform(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"main.up":      "import { n } from './lib.up'; export default n + NUMBER",
		"lib.up":       "export const n = NUMBER",
		"plain.js":     "export default 'NUMBER'",
		"data.json":    `{"v": "NUMBER"}`,
		"text.up":      "NUMBER",
		"fail.up":      "FAIL",
		"panic.up":     "PANIC",
		"bad-dep.up":   "import './fail.up'",
		"script.up":    "NUMBER + 1",
		"importer.mjs": "import data from './data.json'; import text from './text.up' with { type: 'text' }; export default data.v + text",
	})

	newRuntime := func(t *testing.T) (*Runtime, *upperTransform) {
		u := &upperTransform{}
		rt := must(New(WithTransform(u.transform), WithDir(dir)))
		t.Cleanup(func() { _ = rt.Close() })

		return rt, u
	}

	ctx := context.Background()

	t.Run("eval_file_and_imports", func(t *testing.T) {
		rt, u := newRuntime(t)

		v := must(rt.EvalFile(ctx, "main.up", WithModule()))
		defer v.Free()
		assert.Equal(t, int64(84), v.Int64())
		assert.Equal(t, []string{"main.up", "lib.up"}, u.names)
	})

	t.Run("eval_source", func(t *testing.T) {
		rt, _ := newRuntime(t)

		v := must(rt.Eval(ctx, "NUMBER * 2", WithFilename("inline.up")))
		defer v.Free()
		assert.Equal(t, int64(84), v.Int64())

		v2 := must(rt.EvalFile(ctx, "script.up"))
		defer v2.Free()
		assert.Equal(t, int64(43), v2.Int64())
	})

	t.Run("compile", func(t *testing.T) {
		rt, _ := newRuntime(t)

		bytecode := must(rt.Compile("NUMBER", WithFilename("compiled.up")))
		other := must(New())
		defer other.Close()

		v := must(other.Run(ctx, bytecode))
		defer v.Free()
		assert.Equal(t, int64(42), v.Int64())
	})

	t.Run("unchanged_code", func(t *testing.T) {
		rt, _ := newRuntime(t)

		v := must(rt.EvalFile(ctx, "plain.js", WithModule()))
		defer v.Free()
		assert.Equal(t, "NUMBER", v.String())
	})

	t.Run("json_and_typed_imports_are_not_transformed", func(t *testing.T) {
		rt, u := newRuntime(t)

		v := must(rt.EvalFile(ctx, "importer.mjs", WithModule()))
		defer v.Free()
		assert.Equal(t, "NUMBERNUMBER", v.String())
		assert.Equal(t, []string{"importer.mjs"}, u.names)
	})

	t.Run("errors_are_thrown", func(t *testing.T) {
		rt, _ := newRuntime(t)

		_, err := rt.EvalFile(ctx, "fail.up", WithModule())
		var jsErr *Error
		require.ErrorAs(t, err, &jsErr)
		assert.Equal(t, "SyntaxError", jsErr.Name)
		assert.Equal(t, "FAIL in fail.up", jsErr.Message)

		_, err = rt.EvalFile(ctx, "bad-dep.up", WithModule())
		require.ErrorAs(t, err, &jsErr)
		assert.Equal(t, "FAIL in fail.up", jsErr.Message)

		v := must(rt.Eval(ctx, "import('./fail.up').then(() => 'loaded', e => e.name + ': ' + e.message)", WithFilename("dyn.js")))
		defer v.Free()
		assert.Equal(t, "SyntaxError: FAIL in fail.up", v.String())
	})

	t.Run("panics_are_thrown", func(t *testing.T) {
		rt, _ := newRuntime(t)

		_, err := rt.EvalFile(ctx, "panic.up", WithModule())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "panic in Config.Transform: transform panicked")

		// The runtime is still usable.
		v := must(rt.Eval(ctx, "1 + 1", WithFilename("after.js")))
		defer v.Free()
		assert.Equal(t, int64(2), v.Int64())
	})
}

func TestTypeScriptResolution(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"main.mjs":     "import a from './a.js'; import b from './b'; import c from './c.mjs'; import d from './dir'; export default [a, b, c, d].join()",
		"a.ts":         "export default 'a'",
		"b.ts":         "export default 'b'",
		"c.mts":        "export default 'c'",
		"dir/index.ts": "export default 'd'",
		"js-first.mjs": "import x from './x.js'; export default x",
		"x.js":         "export default 'js'",
		"x.ts":         "export default 'ts'",
		"missing.mjs":  "import './none.js'",
	})

	rt := must(New(WithDir(dir)))
	defer rt.Close()

	ctx := context.Background()

	v := must(rt.EvalFile(ctx, "main.mjs", WithModule()))
	defer v.Free()
	assert.Equal(t, "a,b,c,d", v.String())

	x := must(rt.EvalFile(ctx, "js-first.mjs", WithModule()))
	defer x.Free()
	assert.Equal(t, "js", x.String())

	_, err := rt.EvalFile(ctx, "missing.mjs", WithModule())
	var jsErr *Error
	require.True(t, errors.As(err, &jsErr), "%v", err)
	assert.Contains(t, jsErr.Message, "none.js")
}

func TestNewJsStringifyErr(t *testing.T) {
	t.Run("basic error wrapping", func(t *testing.T) {
		originalErr := errors.New("stringify failed")
		result := newJsStringifyErr("test", originalErr)

		assert.Error(t, result)
		assert.Contains(t, result.Error(), "js test:")
		assert.Contains(t, result.Error(), "stringify failed")
		assert.True(t, errors.Is(result, originalErr))
	})

	t.Run("different kinds", func(t *testing.T) {
		originalErr := errors.New("conversion error")

		result1 := newJsStringifyErr("array", originalErr)
		assert.Contains(t, result1.Error(), "js array:")

		result2 := newJsStringifyErr("object", originalErr)
		assert.Contains(t, result2.Error(), "js object:")
	})
}

func TestNewProxyErr(t *testing.T) {
	result := newProxyErr("boom")
	assert.Contains(t, result.Error(), "panic in Go function: boom")
	assert.Contains(t, result.Error(), "TestNewProxyErr", "the stack is included")
}

func TestNewJsToGoErr_JSONStringifyFailure(t *testing.T) {
	// This test requires a runtime to create a Value that fails JSONStringify
	rt, err := New()
	require.NoError(t, err)
	defer rt.Close()

	// Create a Value that will fail JSONStringify (circular reference)
	result, err := rt.Eval(context.Background(), `
		const obj = {};
		obj.self = obj; // circular reference
		obj
	`, WithFilename("test.js"),
	)
	require.NoError(t, err)
	defer result.Free()

	// This should trigger the JSONStringify failure path
	jsErr := newJsToGoErr(result, errors.New("conversion failed"), "test details")

	assert.Error(t, jsErr)
	assert.Contains(t, jsErr.Error(), "conversion failed")
	assert.Contains(t, jsErr.Error(), "test details")
	// Should contain fallback string representation
	assert.Contains(t, jsErr.Error(), "[object Object]")
}

func TestNewJsToGoErr_EmptyErrorConditions(t *testing.T) {
	rt, err := New()
	require.NoError(t, err)
	defer rt.Close()

	ctx := rt

	t.Run("with nil error", func(t *testing.T) {
		value := ctx.NewString("test")
		defer value.Free()

		result := newJsToGoErr(value, nil, "detail")
		assert.Error(t, result)
		assert.Contains(t, result.Error(), "cannot convert JS detail")
		assert.NotContains(t, result.Error(), ":")
	})

	t.Run("with undefined value", func(t *testing.T) {
		value := ctx.NewUndefined()
		defer value.Free()

		result := newJsToGoErr(value, errors.New("test"), "detail")
		assert.Error(t, result)
		assert.Contains(t, result.Error(), "Undefined")
	})

	t.Run("with null value", func(t *testing.T) {
		value := ctx.NewNull()
		defer value.Free()

		result := newJsToGoErr(value, errors.New("test"), "detail")
		assert.Error(t, result)
		assert.Contains(t, result.Error(), "Null")
	})
}

func createCircularValue(ctx *Runtime) *Value {
	result, err := ctx.Eval(context.Background(), `
		const obj = {};
		obj.self = obj;
		obj
	`, WithFilename("test.js"),
	)
	if err != nil {
		panic(err)
	}
	return result
}

func TestNewJsToGoErr(t *testing.T) {
	rt, err := New()
	require.NoError(t, err)
	defer rt.Close()

	ctx := rt

	t.Run("JSONStringifyFailure", func(t *testing.T) {
		// Create a value that will cause JSONStringify to fail
		circularValue := createCircularValue(ctx)
		defer circularValue.Free()

		// This should hit the JSONStringify error path and use fallback
		result := newJsToGoErr(circularValue, errors.New("test error"))
		assert.Error(t, result)
		assert.Contains(t, result.Error(), "test error")
		// Should use String() as fallback when JSONStringify fails
		assert.Contains(t, result.Error(), "[object Object]")
	})

	t.Run("JSONStringifySuccess", func(t *testing.T) {
		value := ctx.NewString("hello")
		defer value.Free()

		result := newJsToGoErr(value, errors.New("test error"))
		assert.Error(t, result)
		assert.Contains(t, result.Error(), `"hello"`)
		assert.Contains(t, result.Error(), "test error")
	})
}

func TestNewInvalidJsInputErr_JSONStringifyFailure(t *testing.T) {
	rt, err := New()
	require.NoError(t, err)
	defer rt.Close()

	// Create a Value that will fail JSONStringify (circular reference)
	circularValue, err := rt.Eval(context.Background(), `
		const obj = {};
		obj.self = obj; // circular reference
		obj
	`, WithFilename("test.js"),
	)
	require.NoError(t, err)
	defer circularValue.Free()

	// This should trigger the JSONStringify failure path in newInvalidJsInputErr
	result := newInvalidJsInputErr("array", circularValue)

	assert.Error(t, result)
	assert.Contains(t, result.Error(), "expected JS array")
	assert.Contains(t, result.Error(), "JSONStringify failed:")
	assert.Contains(t, result.Error(), "[object Object]") // Fallback String() representation
}

func TestNewInvalidJsInputErr_SuccessfulJSONStringify(t *testing.T) {
	rt, err := New()
	require.NoError(t, err)
	defer rt.Close()

	ctx := rt

	// Create a simple value that JSONStringify will work on
	value := ctx.NewString("test string")
	defer value.Free()

	result := newInvalidJsInputErr("number", value)

	assert.Error(t, result)
	assert.Contains(t, result.Error(), "expected JS number")
	assert.Contains(t, result.Error(), `"test string"`) // Successful JSONStringify
	assert.NotContains(t, result.Error(), "JSONStringify failed")
}

// Exceeding the maximum string length is a RangeError that try/catch can
// catch, as in other engines; QuickJS-NG 0.18 threw an uncatchable
// InternalError when the string was a rope (internal/qjswasm/patches/quickjs.patch).
func TestStringTooLongIsCatchable(t *testing.T) {
	rt, _ := setupRuntime(t)

	got := must(rt.EvalAs[string](context.Background(), `
		function f(x, n) { let s = x; for (let i = 0; i < 40; i++) s += s; return s + n; }
		let r;
		try { r = f("ab", 1) } catch (e) { r = "caught " + e.name + ": " + e.message }
		r`, WithFilename("long.js"),
	))
	assert.Equal(t, "caught RangeError: invalid string length", got)
}

// Running out of MemoryLimit throws InternalError "out of memory", which
// QuickJS-NG does not let try/catch catch. The runtime stays usable.
func TestOutOfMemoryEscapesTryCatch(t *testing.T) {
	rt := must(New(WithMemoryLimit(32 << 20)))
	defer rt.Close()

	_, err := rt.Eval(context.Background(), `
		let r;
		try { let s = "ab"; for (let i = 0; i < 40; i++) { s += s; s.charCodeAt(0) } }
		catch (e) { r = "caught" }
		r`, WithFilename("oom.js"),
	)

	var jsErr *Error
	require.ErrorAs(t, err, &jsErr)
	assert.Equal(t, "InternalError", jsErr.Name)
	assert.Equal(t, "out of memory", jsErr.Message)
	assert.Equal(t, int32(2), evalInt(t, rt, "1 + 1"))
}

// An uncatchable exception in a promise job, as when the job runs out of
// memory, ends the Eval awaiting the promise with that exception, instead
// of leaving the promise pending forever.
func TestUncatchableJobErrorEndsAwait(t *testing.T) {
	for name, src := range map[string]string{
		"reaction": `Promise.resolve().then(() => { let s = "ab"; for (;;) { s += s; s.charCodeAt(0) } })
			.catch(() => "caught")`,
		"async function": `(async () => {
			try { await null; let s = "ab"; for (;;) { s += s; s.charCodeAt(0) } } catch { return "caught" }
		})()`,
	} {
		t.Run(name, func(t *testing.T) {
			rt := must(New(WithMemoryLimit(32 << 20)))
			defer rt.Close()

			_, err := rt.Eval(context.Background(), src, WithFilename("job.js"))

			var jsErr *Error
			require.ErrorAs(t, err, &jsErr)
			assert.Equal(t, "InternalError: out of memory", jsErr.Name+": "+jsErr.Message)
			assert.Equal(t, int32(2), evalInt(t, rt, "1 + 1"))
		})
	}
}

// asyncCtx bounds a test that would otherwise hang if the event loop did
// not wait for, or did not settle, async Go calls.
func asyncCtx(t *testing.T) context.Context {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)

	return ctx
}

func evalAsync(t *testing.T, rt *Runtime, code string) *Value {
	t.Helper()

	v, err := rt.Eval(asyncCtx(t), code, WithFilename("async.js"), WithTopLevelAwait())
	require.NoError(t, err)
	t.Cleanup(v.Free)

	return v
}

func TestAsync(t *testing.T) {
	t.Run("ReturnsPromise", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		noErr(rt.Set("double", Async(func(n int) int { return n * 2 })))

		assert.True(t, evalAsync(t, rt, `double(21) instanceof Promise`).Bool())
		assert.Equal(t, int32(42), evalAsync(t, rt, `await double(21)`).Int32())
	})

	t.Run("CallsRunConcurrently", func(t *testing.T) {
		rt, _ := setupRuntime(t)

		// Each call waits for the other to start: run one after the other,
		// they would never finish.
		const calls = 3
		var started sync.WaitGroup
		started.Add(calls)
		noErr(rt.Set("meet", Async(func(ctx context.Context, i int) (int, error) {
			started.Done()

			met := make(chan struct{})
			go func() { started.Wait(); close(met) }()

			select {
			case <-met:
				return i, nil
			case <-ctx.Done():
				return 0, ctx.Err()
			}
		})))

		v := evalAsync(t, rt, `(await Promise.all([meet(1), meet(2), meet(3)])).join()`)
		assert.Equal(t, "1,2,3", v.String())
	})

	t.Run("TimersRunWhileWaiting", func(t *testing.T) {
		rt, _ := setupRuntime(t)

		release := make(chan struct{})
		noErr(rt.Set("release", func() { close(release) }))
		noErr(rt.Set("wait", Async(func(ctx context.Context) (string, error) {
			select {
			case <-release:
				return "released", nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		})))

		v := evalAsync(t, rt, `
			let ticks = 0;
			const id = setInterval(() => {
				if (++ticks === 3) {
					clearInterval(id);
					release();
				}
			}, 1);
			const result = await wait();
			result + ' after ' + ticks;
		`)
		assert.Equal(t, "released after 3", v.String())
	})

	t.Run("Results", func(t *testing.T) {
		rt, _ := setupRuntime(t)

		type point struct {
			X int `json:"x"`
			Y int `json:"y"`
		}

		noErr(rt.Set("point", Async(func(x, y int) point { return point{x, y} })))
		noErr(rt.Set("pair", Async(func() (string, int, error) { return "a", 1, nil })))
		noErr(rt.Set("nothing", Async(func() {})))

		assert.Equal(t, `{"x":1,"y":2}`, evalAsync(t, rt, `JSON.stringify(await point(1, 2))`).String())
		assert.Equal(t, `["a",1]`, evalAsync(t, rt, `JSON.stringify(await pair())`).String())
		assert.True(t, evalAsync(t, rt, `await nothing()`).IsUndefined())
	})

	t.Run("ErrorRejects", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		noErr(rt.Set("fail", Async(func() (int, error) { return 0, errors.New("boom") })))

		v := evalAsync(t, rt, `
			try { await fail(); 'resolved' } catch (e) { (e instanceof Error) + ' ' + e.message }
		`)
		assert.Equal(t, "true boom", v.String())

		_, err := rt.Eval(asyncCtx(t), `await fail()`, WithFilename("async.js"), WithTopLevelAwait())
		assert.ErrorContains(t, err, "boom")
	})

	t.Run("PanicRejects", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		noErr(rt.Set("explode", Async(func() int { panic("kaboom") })))

		v := evalAsync(t, rt, `try { await explode() } catch (e) { e.message }`)
		assert.Contains(t, v.String(), "kaboom")
	})

	t.Run("BadArgumentsReject", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		noErr(rt.Set("square", Async(func(n int) int { return n * n })))

		v := evalAsync(t, rt, `
			let p;
			try { p = square('not a number') } catch { 'threw' }
			p instanceof Promise ? await p.then(() => 'resolved', () => 'rejected') : p;
		`)
		assert.Equal(t, "rejected", v.String())
	})

	t.Run("ReceivesCallContext", func(t *testing.T) {
		rt, _ := setupRuntime(t)

		type key struct{}
		noErr(rt.Set("fromContext", Async(func(ctx context.Context) any { return ctx.Value(key{}) })))

		ctx := context.WithValue(asyncCtx(t), key{}, "value")
		v, err := rt.Eval(ctx, `await fromContext()`, WithFilename("async.js"), WithTopLevelAwait())
		require.NoError(t, err)
		defer v.Free()
		assert.Equal(t, "value", v.String())
	})

	t.Run("EvalWaitsForUnawaitedCalls", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		noErr(rt.Set("slow", Async(func() string {
			time.Sleep(20 * time.Millisecond)

			return "done"
		})))

		evalAsync(t, rt, `globalThis.result = 'pending'; slow().then(v => { result = v })`)
		assert.Equal(t, "done", evalAsync(t, rt, `result`).String())
	})

	t.Run("Await", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		noErr(rt.Set("later", Async(func(s string) string {
			time.Sleep(5 * time.Millisecond)

			return s + "!"
		})))

		fn := evalAsync(t, rt, `(s) => later(s).then(v => v + '?')`)
		p := must(fn.Call(asyncCtx(t), nil, "hi"))
		defer p.Free()

		v := must(p.Await(asyncCtx(t)))
		defer v.Free()
		assert.Equal(t, "hi!?", v.String())
	})

	t.Run("CancelInterrupts", func(t *testing.T) {
		rt, _ := setupRuntime(t)

		stopped := make(chan error, 1)
		noErr(rt.Set("forever", Async(func(ctx context.Context) error {
			<-ctx.Done()
			stopped <- ctx.Err()

			return ctx.Err()
		})))

		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()

		_, err := rt.Eval(ctx, `await forever()`, WithFilename("async.js"), WithTopLevelAwait())
		require.ErrorIs(t, err, ErrInterrupted)
		assert.ErrorIs(t, <-stopped, context.DeadlineExceeded)

		_, err = rt.Eval(context.Background(), `1`, WithFilename("next.js"))
		assert.ErrorIs(t, err, ErrInterrupted)
	})

	t.Run("InvalidParameters", func(t *testing.T) {
		rt, _ := setupRuntime(t)

		assert.ErrorContains(t, rt.Set("f", Async(func(*Value) {})), "runtime's goroutine")
		assert.ErrorContains(t, rt.Set("f", Async(func(func()) {})), "runtime's goroutine")
		assert.Error(t, rt.Set("f", Async(42)))

		var nilFunc func()
		v := must(rt.ToValue(Async(nilFunc)))
		defer v.Free()
		assert.True(t, v.IsNull())
	})

	t.Run("InStructs", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		noErr(rt.Set("api", map[string]any{
			"upper": Async(func(s string) string { return s + s }),
		}))

		assert.Equal(t, "abab", evalAsync(t, rt, `await api.upper('ab')`).String())
	})
}

func TestNewPromise(t *testing.T) {
	t.Run("ResolveFromGoroutine", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		noErr(rt.SetFunc("fetch", func(call *FunctionCall) (*Value, error) {
			name := call.Arg(0).String()
			p, res := call.Runtime().NewPromise()

			go func() {
				time.Sleep(5 * time.Millisecond)
				res.Resolve(map[string]any{"name": name, "size": 3})
			}()

			return p, nil
		}))

		v := evalAsync(t, rt, `const r = await fetch('a.txt'); r.name + ':' + r.size`)
		assert.Equal(t, "a.txt:3", v.String())
	})

	t.Run("Reject", func(t *testing.T) {
		rt, _ := setupRuntime(t)

		p, res := rt.NewPromise()
		defer p.Free()
		go res.Reject(&Error{Name: "RangeError", Message: "out of range"})

		_, err := p.Await(asyncCtx(t))

		var jsErr *Error
		require.ErrorAs(t, err, &jsErr)
		assert.Equal(t, "RangeError", jsErr.Name)
		assert.Equal(t, "out of range", jsErr.Message)
	})

	t.Run("RejectNil", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		noErr(rt.SetFunc("rejectNil", func(call *FunctionCall) (*Value, error) {
			p, res := call.Runtime().NewPromise()
			go res.Reject(nil)

			return p, nil
		}))

		v := evalAsync(t, rt, `await rejectNil().then(() => 'resolved', e => typeof e)`)
		assert.Equal(t, "undefined", v.String())
	})

	t.Run("FirstSettlementWins", func(t *testing.T) {
		rt, _ := setupRuntime(t)

		p, res := rt.NewPromise()
		defer p.Free()
		res.Resolve("first")
		res.Resolve("second")
		res.Reject(errors.New("third"))

		v := must(p.Await(asyncCtx(t)))
		defer v.Free()
		assert.Equal(t, "first", v.String())
	})

	t.Run("UnconvertibleValueRejects", func(t *testing.T) {
		rt, _ := setupRuntime(t)

		type node struct{ Next *node }
		cycle := &node{}
		cycle.Next = cycle

		p, res := rt.NewPromise()
		defer p.Free()
		res.Resolve(cycle)

		_, err := p.Await(asyncCtx(t))
		assert.Error(t, err)
	})

	t.Run("CollectedResolverRejects", func(t *testing.T) {
		rt, _ := setupRuntime(t)

		p, _ := rt.NewPromise()
		defer p.Free()
		runtime.GC()

		_, err := p.Await(asyncCtx(t))
		assert.ErrorContains(t, err, "garbage collected")
	})

	t.Run("AfterClose", func(t *testing.T) {
		rt := must(New())

		p, res := rt.NewPromise()
		p.Free()
		noErr(rt.Close())

		assert.NotPanics(t, func() { res.Resolve(1) })
	})
}

func TestEventLoop(t *testing.T) {
	t.Run("UnsettleablePromiseFails", func(t *testing.T) {
		rt, _ := setupRuntime(t)

		start := time.Now()
		_, err := rt.Eval(asyncCtx(t), `await new Promise(() => {})`, WithFilename("never.js"), WithTopLevelAwait())
		assert.ErrorContains(t, err, "can never settle")
		assert.Less(t, time.Since(start), time.Second)

		// The runtime is still usable.
		assert.Equal(t, int32(2), evalInt(t, rt, `1 + 1`))
	})

	t.Run("CancelEndsTimerWait", func(t *testing.T) {
		rt, _ := setupRuntime(t)

		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()

		start := time.Now()
		_, err := rt.Eval(ctx, `await new Promise(r => setTimeout(r, 60000))`, WithFilename("timer.js"), WithTopLevelAwait())
		require.ErrorIs(t, err, ErrInterrupted)
		assert.Less(t, time.Since(start), 5*time.Second)
	})

	t.Run("JobsRunBeforeTimers", func(t *testing.T) {
		rt, _ := setupRuntime(t)

		// A pending timer must not delay the jobs of the awaited promise.
		start := time.Now()
		v := evalAsync(t, rt, `
			const id = setTimeout(() => {}, 2000);
			let n = 0;
			for (let i = 0; i < 100; i++) await null, n++;
			clearTimeout(id);
			n;
		`)
		assert.Equal(t, int32(100), v.Int32())
		assert.Less(t, time.Since(start), time.Second)
	})

	t.Run("ThrowingTimerFailsEval", func(t *testing.T) {
		rt, _ := setupRuntime(t)

		_, err := rt.Eval(asyncCtx(t), `setTimeout(() => { throw new Error('in timer') }, 1)`, WithFilename("timer.js"))
		assert.ErrorContains(t, err, "in timer")
	})
}

func TestEvalCallInvokeAs(t *testing.T) {
	rt, err := New(WithLeakCheck())
	require.NoError(t, err)

	ctx := context.Background()

	type item struct {
		Name  string `json:"name"`
		Count int    `json:"count"`
	}

	got, err := rt.EvalAs[item](ctx, `({ name: "widget", count: 7 })`, WithFilename("item.js"))
	require.NoError(t, err)
	assert.Equal(t, item{Name: "widget", Count: 7}, got)

	_, err = rt.EvalAs[int](ctx, `throw new RangeError("bad")`, WithFilename("err.js"))
	var jsErr *Error
	require.ErrorAs(t, err, &jsErr)
	assert.Equal(t, "RangeError", jsErr.Name)
	assert.Equal(t, "bad", jsErr.Message)

	fn, err := rt.Eval(ctx, `(a, b) => a + b`, WithFilename("fn.js"))
	require.NoError(t, err)
	sum, err := fn.CallAs[int](ctx, nil, 19, 23)
	require.NoError(t, err)
	assert.Equal(t, 42, sum)
	fn.Free()

	obj, err := rt.Eval(ctx, `({ greet(who) { return "hi " + who } })`, WithFilename("obj.js"))
	require.NoError(t, err)
	msg, err := obj.InvokeAs[string](ctx, "greet", "alice")
	require.NoError(t, err)
	assert.Equal(t, "hi alice", msg)
	obj.Free()

	// LeakCheck ensures EvalAs/CallAs/InvokeAs free all intermediate values.
	assert.NoError(t, rt.Close())
}

func TestJsFuncToGoContextAndStructReturn(t *testing.T) {
	t.Run("StructAndSliceReturn", func(t *testing.T) {
		rt, err := New(WithLeakCheck())
		require.NoError(t, err)

		type User struct {
			ID   int      `json:"id"`
			Name string   `json:"name"`
			Tags []string `json:"tags"`
		}

		fnVal, err := rt.Eval(context.Background(), `
			(id, name) => ({ id, name: name.toUpperCase(), tags: ["a", "b"] })
		`, WithFilename("user.js"),
		)
		require.NoError(t, err)
		defer fnVal.Free()

		makeUser, err := fnVal.As[func(context.Context, int, string) (User, error)]()
		require.NoError(t, err)

		u, err := makeUser(context.Background(), 42, "alice")
		require.NoError(t, err)
		assert.Equal(t, User{ID: 42, Name: "ALICE", Tags: []string{"a", "b"}}, u)

		fnVal.Free()
		// Close without leak error (the bound JS fn clone is freed by GC/Close).
		_ = rt.Close()
	})

	t.Run("ContextCancellation", func(t *testing.T) {
		rt, err := New()
		require.NoError(t, err)
		defer rt.Close()

		fnVal, err := rt.Eval(context.Background(), `() => { for (;;) {} }`, WithFilename("spin.js"))
		require.NoError(t, err)
		defer fnVal.Free()

		spin, err := fnVal.As[func(context.Context) error]()
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()

		err = spin(ctx)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrInterrupted)
		assert.ErrorIs(t, err, context.DeadlineExceeded)
	})
}

func TestPoolOptionsAndDoAs(t *testing.T) {
	t.Run("ErrPoolClosed", func(t *testing.T) {
		pool, err := NewPool(2, WithMaxActive(2))
		require.NoError(t, err)
		require.NoError(t, pool.Close())
		require.NoError(t, pool.Close()) // idempotent

		err = pool.Do(context.Background(), func(context.Context, *Runtime) error { return nil })
		assert.ErrorIs(t, err, ErrPoolClosed)
	})

	t.Run("WithMaxActiveAndDoAs", func(t *testing.T) {
		const maxActive = 2
		pool, err := NewPool(maxActive, WithMaxActive(maxActive))
		require.NoError(t, err)
		defer pool.Close()

		var active, peak atomic.Int32
		var wg sync.WaitGroup

		for i := range 8 {
			wg.Add(1)
			go func(n int) {
				defer wg.Done()

				got, err := pool.DoAs[int](context.Background(), func(ctx context.Context, rt *Runtime) (int, error) {
					cur := active.Add(1)
					for {
						prev := peak.Load()
						if cur <= prev || peak.CompareAndSwap(prev, cur) {
							break
						}
					}
					time.Sleep(15 * time.Millisecond)
					defer active.Add(-1)

					return rt.EvalAs[int](ctx, `1 + 1`, WithFilename("n.js"))
				})
				assert.NoError(t, err)
				assert.Equal(t, 2, got)
			}(i)
		}

		wg.Wait()
		assert.LessOrEqual(t, peak.Load(), int32(maxActive))
	})

	t.Run("WithMaxActiveWaitCanceled", func(t *testing.T) {
		pool, err := NewPool(1, WithMaxActive(1))
		require.NoError(t, err)
		defer pool.Close()

		entered := make(chan struct{})
		release := make(chan struct{})
		done := make(chan error, 1)

		go func() {
			done <- pool.Do(context.Background(), func(context.Context, *Runtime) error {
				close(entered)
				<-release

				return nil
			})
		}()

		<-entered

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()

		err = pool.Do(ctx, func(context.Context, *Runtime) error { return nil })
		require.Error(t, err)
		assert.ErrorIs(t, err, context.DeadlineExceeded)

		close(release)
		assert.NoError(t, <-done)
	})
}

func TestRuntimeGCAndMemoryUsage(t *testing.T) {
	rt, err := New(WithLeakCheck())
	require.NoError(t, err)

	before := rt.MemoryUsage()
	assert.Greater(t, before.MallocSize, int64(0))
	assert.Greater(t, before.ObjectCount, int64(0))

	_, err = rt.EvalAs[int](context.Background(), `
		(() => {
			let a = [];
			for (let i = 0; i < 2000; i++) a.push({ i, s: "item-" + i });
			return a.length;
		})()
	`, WithFilename("alloc.js"),
	)
	require.NoError(t, err)

	rt.GC()
	after := rt.MemoryUsage()
	assert.Greater(t, after.MallocSize, int64(0))

	require.NoError(t, rt.Close())

	// Safe no-ops after Close.
	assert.NotPanics(t, rt.GC)
	assert.Equal(t, MemoryUsage{}, rt.MemoryUsage())
}

func TestNewErrorNil(t *testing.T) {
	rt, err := New(WithLeakCheck())
	require.NoError(t, err)

	v := rt.NewError(nil)
	assert.True(t, v.IsError())
	v.Free()

	assert.NoError(t, rt.Close())
}

func TestConfigModuleLoader(t *testing.T) {
	t.Run("CustomModulesAndTransform", func(t *testing.T) {
		modules := map[string]string{
			"virtual:math":  `export const double = (x) => x * 2;`,
			"virtual:entry": `import { double } from "virtual:math"; export default double(21);`,
		}

		type ctxKey struct{}
		var sawCtxVal string

		rt, err := New(WithLeakCheck(), WithModuleLoader(func(ctx context.Context, name string) (string, error) {
			if v, ok := ctx.Value(ctxKey{}).(string); ok {
				sawCtxVal = v
			}
			src, ok := modules[name]
			if !ok {
				return "", fs.ErrNotExist
			}

			return src, nil
		}), WithTransform(func(name, src string) (string, error) {
			return strings.ReplaceAll(src, "21", "22"), nil
		}),
		)
		require.NoError(t, err)

		ctx := context.WithValue(context.Background(), ctxKey{}, "req-1")
		got, err := rt.EvalAs[int](ctx, `
			import answer from "virtual:entry";
			export default answer;
		`, WithFilename("main.js"), WithModule())
		require.NoError(t, err)
		assert.Equal(t, 44, got)
		assert.Equal(t, "req-1", sawCtxVal)

		assert.NoError(t, rt.Close())
	})

	t.Run("FallbackToCWD", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "disk.js"), []byte(`export const fromDisk = 99;`), 0o644))

		rt, err := New(WithLeakCheck(), WithModuleLoader(func(_ context.Context, name string) (string, error) {
			if name == "mem:val" {
				return `export const fromMem = 1;`, nil
			}

			return "", fs.ErrNotExist
		}), WithDir(dir),
		)
		require.NoError(t, err)

		got, err := rt.EvalAs[int](context.Background(), `
			import { fromMem } from "mem:val";
			import { fromDisk } from "./disk.js";
			export default fromMem + fromDisk;
		`, WithFilename("main.js"), WithModule())
		require.NoError(t, err)
		assert.Equal(t, 100, got)
		assert.NoError(t, rt.Close())
	})

	t.Run("ErrorAndPanic", func(t *testing.T) {
		rt, err := New(WithLeakCheck(), WithModuleLoader(func(_ context.Context, name string) (string, error) {
			if name == "boom" {
				panic("loader panic")
			}

			return "", errors.New("denied: " + name)
		}),
		)
		require.NoError(t, err)

		_, err = rt.Eval(context.Background(), `import "secret";`, WithFilename("main.js"), WithModule())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "denied: secret")

		_, err = rt.Eval(context.Background(), `import "boom";`, WithFilename("main2.js"), WithModule())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "loader panic")

		assert.NoError(t, rt.Close())
	})
}

func TestBulkRopesKeysAndDeepTracker(t *testing.T) {
	rt, err := New(WithLeakCheck())
	require.NoError(t, err)
	ctx := context.Background()

	// String ropes created by concatenation must convert cleanly in bulk.
	got, err := rt.EvalAs[map[string]string](ctx, `
		(() => {
			const a = "hello-".repeat(20);
			const b = "world-".repeat(20);
			return { joined: a + b, empty: "", unicode: "안녕" + "🚀" };
		})()
	`, WithFilename("rope.js"),
	)
	require.NoError(t, err)
	assert.Equal(t, strings.Repeat("hello-", 20)+strings.Repeat("world-", 20), got["joined"])
	assert.Equal(t, "", got["empty"])
	assert.Equal(t, "안녕🚀", got["unicode"])

	// Value.Keys single-call bulk path including UTF-8 keys.
	obj, err := rt.Eval(ctx, `({ a: 1, "한글": 2, "🚀": 3 })`, WithFilename("keys.js"))
	require.NoError(t, err)
	keys, err := obj.Keys()
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "한글", "🚀"}, keys)
	obj.Free()

	// convTracker promotion beyond inline depth 8, plus cycle detection at depth > 8.
	type node struct {
		Val  int   `json:"val"`
		Next *node `json:"next"`
	}
	head := &node{Val: 0}
	cur := head
	for i := 1; i <= 12; i++ {
		cur.Next = &node{Val: i}
		cur = cur.Next
	}
	v, err := rt.ToValue(head)
	require.NoError(t, err)
	v.Free()

	// Cycle at depth 12 must still be detected after map promotion.
	cur.Next = head
	_, err = rt.ToValue(head)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "recursive pointer")

	assert.NoError(t, rt.Close())
}

func TestFastFuncToJSPaths(t *testing.T) {
	rt, err := New(WithLeakCheck())
	require.NoError(t, err)
	ctx := context.Background()

	require.NoError(t, rt.Set("addInt", func(a, b int) int { return a + b }))
	require.NoError(t, rt.Set("addIntErr", func(a, b int) (int, error) {
		if b == 0 {
			return 0, errors.New("zero")
		}

		return a / b, nil
	}))
	require.NoError(t, rt.Set("echo", func(s string) string { return s + "!" }))
	require.NoError(t, rt.Set("ctxEcho", func(c context.Context, s string) (string, error) {
		if c == nil {
			return "", errors.New("nil ctx")
		}

		return "ok:" + s, nil
	}))
	var nilFn func(int, int) int
	require.NoError(t, rt.Set("nilFn", nilFn))

	n, err := rt.EvalAs[int](ctx, `addInt(20, 22) + addInt(5)`, WithFilename("f1.js")) // missing 2nd arg -> 0
	require.NoError(t, err)
	assert.Equal(t, 47, n)

	_, err = rt.Eval(ctx, `addInt("not-a-number", 1)`, WithFilename("f2.js"))
	require.Error(t, err)

	_, err = rt.Eval(ctx, `addIntErr(10, 0)`, WithFilename("f3.js"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "zero")

	s, err := rt.EvalAs[string](ctx, `echo("hi") + " " + ctxEcho("go")`, WithFilename("f4.js"))
	require.NoError(t, err)
	assert.Equal(t, "hi! ok:go", s)

	isNull, err := rt.EvalAs[bool](ctx, `nilFn === null`, WithFilename("f5.js"))
	require.NoError(t, err)
	assert.True(t, isNull)

	assert.NoError(t, rt.Close())
}
