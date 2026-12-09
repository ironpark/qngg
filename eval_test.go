package qngg

import (
	"context"
	"fmt"
	"path"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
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
