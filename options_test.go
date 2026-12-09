package qngg

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEvalOptions(t *testing.T) {
	t.Run("DefaultOptions", func(t *testing.T) {
		runtime := must(New())
		defer runtime.Close()

		// Use Eval to test the default options (should be global with strict mode)
		val, err := runtime.Eval(context.Background(), "'use strict'; 'test'", WithFilename("test.js"))
		assert.NoError(t, err)
		assert.Equal(t, "test", val.String())
		val.Free()
	})

	t.Run("CWDOption", func(t *testing.T) {
		readFile := `(() => {
			const f = std.open("/hello.txt", "r");
			if (!f) return "no access";
			const s = f.readAsString(); f.close(); return s;
		})()`
		writeFile := `(() => {
			const f = std.open("/new.txt", "w");
			if (!f) return "no access";
			f.puts("written"); f.close(); return "ok";
		})()`

		eval := func(t *testing.T, code string, opts ...Option) string {
			t.Helper()
			rt := must(New(opts...))
			defer rt.Close()
			val, err := rt.Eval(context.Background(), code, WithFilename("test.js"))
			require.NoError(t, err)
			defer val.Free()
			return val.String()
		}

		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hello"), 0o644))

		t.Run("no_filesystem_by_default", func(t *testing.T) {
			assert.Equal(t, "no access", eval(t, readFile))
		})

		t.Run("read_only_by_default", func(t *testing.T) {
			assert.Equal(t, "hello", eval(t, readFile, WithDir(dir)))
			assert.Equal(t, "no access", eval(t, writeFile, WithDir(dir)))
			assert.NoFileExists(t, filepath.Join(dir, "new.txt"))
		})

		t.Run("writable", func(t *testing.T) {
			assert.Equal(t, "ok", eval(t, writeFile, WithWritableDir(dir)))
			assert.FileExists(t, filepath.Join(dir, "new.txt"))
		})

		t.Run("missing_directory", func(t *testing.T) {
			_, err := New(WithDir(filepath.Join(dir, "missing")))
			assert.Error(t, err)
		})
	})

	t.Run("StdoutOption", func(t *testing.T) {
		var out bytes.Buffer
		rt := must(New(WithStdout(&out)))
		defer rt.Close()
		val := must(rt.Eval(context.Background(), `console.log("hi")`, WithFilename("test.js")))
		val.Free()
		assert.Equal(t, "hi\n", out.String())

		// Without a writer, output is discarded rather than inherited.
		quiet := must(New())
		defer quiet.Close()
		val = must(quiet.Eval(context.Background(), `console.log("hi"); 1`, WithFilename("test.js")))
		val.Free()
	})

	t.Run("CodeOption", func(t *testing.T) {
		runtime := must(New())
		defer runtime.Close()

		val, err := runtime.Eval(context.Background(), "42", WithFilename("test.js"))
		assert.NoError(t, err)
		assert.Equal(t, int32(42), val.Int32())
		val.Free()
	})

	t.Run("TypeModuleOption", func(t *testing.T) {
		runtime := must(New())
		defer runtime.Close()

		val, err := runtime.Eval(context.Background(), "export default 'module'", WithFilename("test.js"), WithModule())
		assert.NoError(t, err)
		assert.Equal(t, "module", val.String())
		val.Free()
	})

	t.Run("BytecodeCompileAndEval", func(t *testing.T) {
		runtime := must(New())
		defer runtime.Close()

		bytecode, err := runtime.Compile("123 + 456", WithFilename("test.js"))
		assert.NoError(t, err)
		assert.NotEmpty(t, bytecode)

		val, err := runtime.Run(context.Background(), bytecode)
		assert.NoError(t, err)
		assert.Equal(t, int32(579), val.Int32())
		val.Free()
	})

	t.Run("ModuleBytecodeCompileAndEval", func(t *testing.T) {
		runtime := must(New())
		defer runtime.Close()

		bytecode, err := runtime.Compile("export default 'module bytecode'", WithFilename("test.js"), WithModule())
		assert.NoError(t, err)
		assert.NotEmpty(t, bytecode)

		val, err := runtime.Run(context.Background(), bytecode, WithModule())
		assert.NoError(t, err)
		assert.Equal(t, "module bytecode", val.String())
		val.Free()
	})

	t.Run("FlagAsyncOption", func(t *testing.T) {
		runtime := must(New())
		defer runtime.Close()

		// Test async flag with top-level await
		val, err := runtime.Eval(context.Background(), "await Promise.resolve(100)", WithFilename("test.js"), WithTopLevelAwait())
		assert.NoError(t, err)
		assert.Equal(t, int32(100), val.Int32())
		val.Free()
	})

	t.Run("FlagStrictOption", func(t *testing.T) {
		runtime := must(New())
		defer runtime.Close()

		// In strict mode, using undeclared variables throws an error
		_, err := runtime.Eval(context.Background(), "undeclaredVar = 10", WithFilename("test.js"))
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "ReferenceError")
	})

	t.Run("FlagBacktraceBarrierOption", func(t *testing.T) {
		runtime := must(New())
		defer runtime.Close()

		_, err := runtime.Eval(context.Background(), `
            function outer() {
                throw new Error("test error");
            }
        `, WithFilename("outer.js"),
		)
		assert.NoError(t, err)

		_, err = runtime.Eval(context.Background(), `outer()`, WithFilename("without-barrier.js"))
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "outer.js")

		_, err = runtime.Eval(context.Background(), `outer()`, WithFilename("with-barrier.js"))
		assert.Error(t, err)
	})

	t.Run("MultipleOptions", func(t *testing.T) {
		runtime := must(New())
		defer runtime.Close()

		val, err := runtime.Eval(context.Background(), "export default await Promise.resolve('async module')", WithFilename("test.js"), WithModule())
		assert.NoError(t, err)
		assert.Equal(t, "async module", val.String())
		val.Free()
	})

	t.Run("ExplicitTypeGlobal", func(t *testing.T) {
		runtime := must(New())
		defer runtime.Close()

		val, err := runtime.Eval(context.Background(), "var x = 100; x;", WithFilename("test.js"))
		assert.NoError(t, err)
		assert.Equal(t, int32(100), val.Int32())
		val.Free()
	})

	t.Run("BytecodeWithModuleAndAsync", func(t *testing.T) {
		runtime := must(New())
		defer runtime.Close()

		bytecode, err := runtime.Compile("export default await Promise.resolve(42)", WithFilename("test.js"), WithModule())
		assert.NoError(t, err)
		assert.NotEmpty(t, bytecode)

		val, err := runtime.Run(context.Background(), bytecode, WithModule())
		assert.NoError(t, err)
		assert.Equal(t, int32(42), val.Int32())
		val.Free()
	})

	t.Run("ModuleWithStrictMode", func(t *testing.T) {
		runtime := must(New())
		defer runtime.Close()

		val, err := runtime.Eval(context.Background(), "export default 'strict module'", WithFilename("test.js"), WithModule())
		assert.NoError(t, err)
		assert.Equal(t, "strict module", val.String())
		val.Free()

		_, err = runtime.Eval(context.Background(), "export default (function() { with({}) { return 'test'; } })()", WithFilename("test.js"), WithModule())
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "SyntaxError")
	})
}
