package qngg

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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
