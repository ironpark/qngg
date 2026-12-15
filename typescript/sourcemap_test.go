package typescript_test

import (
	"context"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/require"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	"github.com/ironpark/qngg/registry"
	"github.com/ironpark/qngg/typescript"
	"github.com/ironpark/qngg/webassembly"
)

const throwingFunction = `type T = number;

function fail(): void {
  throw new Error("boom");
}
`

func errorStack(t *testing.T, err error) string {
	t.Helper()
	var e *qngg.Error
	require.ErrorAs(t, err, &e)
	return e.Stack
}

func TestSourceMap(t *testing.T) {
	for _, tc := range []struct {
		name    string
		options []qngg.Option
		want    string
	}{
		{"default", nil, "fail.ts:4:13"},
		{"disabled", []qngg.Option{qngg.WithSourceMaps(false)}, "fail.ts:3:15"},
		{"aot", []qngg.Option{aot.WithAOT(aot.WithThreshold(1))}, "fail.ts:4:13"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt, err := qngg.New(append(tc.options, qngg.WithTransform(webassembly.ChainTransform(typescript.Transform)))...)
			require.NoError(t, err)
			defer rt.Close()
			name := qngg.WithFilename("fail.ts")
			_, err = rt.Eval(t.Context(), throwingFunction+"fail()", name)
			require.Contains(t, errorStack(t, err), tc.want)
			stack, err := rt.EvalAs[string](t.Context(), `try {fail()} catch (e) {e.stack}`)
			require.NoError(t, err)
			require.Contains(t, stack, tc.want)
		})
	}
}

func TestSourceMapCompileError(t *testing.T) {
	rt := newRuntime(t, nil)
	_, err := rt.Compile("type T = number;\n\nwith ({}) {}", qngg.WithFilename("bad.ts"))
	require.Contains(t, errorStack(t, err), "bad.ts:3:1")
}

func TestSourceMapModules(t *testing.T) {
	rt := newRuntime(t, map[string]string{
		"lib.mts": "type T = number;\n\nexport function fail(): void {\n  throw new Error('boom');\n}",
		"mid.ts":  "import {fail} from './lib.mts';\ninterface T {}\n\nexport function call(){\n  fail();\n}",
		"main.js": "import {call} from './mid.ts';\ncall();",
	})
	_, err := rt.EvalFile(t.Context(), "main.js", qngg.WithModule())
	stack := errorStack(t, err)
	for _, frame := range []string{"lib.mts:4:13", "mid.ts:5:3", "main.js:2:1"} {
		require.Contains(t, stack, frame)
	}
}

func TestSourceMapAsync(t *testing.T) {
	rt := newRuntime(t, nil)
	_, err := rt.Eval(t.Context(), `interface T {}

async function fail(): Promise<void> {
  await 1;
  throw new Error("boom");
}
fail()`, qngg.WithFilename("async.ts"))
	require.Contains(t, errorStack(t, err), "async.ts:5:13")
}

func TestSourceMapRegistry(t *testing.T) {
	rt, err := qngg.New()
	require.NoError(t, err)
	defer rt.Close()
	ms, err := registry.New(
		registry.WithTransformer(typescript.Transform),
		registry.WithFS(fstest.MapFS{"require.ts": {Data: []byte(throwingFunction + "fail()")}}),
	).Enable(rt)
	require.NoError(t, err)
	_, err = ms.EvalModule(t.Context(), throwingFunction+"fail()", "reg.ts")
	require.Contains(t, errorStack(t, err), "reg.ts:4:13")
	_, err = ms.Require(t.Context(), "./require.ts")
	require.Contains(t, errorStack(t, err), "require.ts:4:13")
}

func TestSourceMapProgram(t *testing.T) {
	js, err := typescript.Transform("prog.ts", throwingFunction+"fail()")
	require.NoError(t, err)
	prog, err := qngg.Compile(js, qngg.WithFilename("prog.ts"))
	require.NoError(t, err)
	require.NotContains(t, string(prog.Bytes()), "sourceMappingURL")
	copyProg, err := qngg.ProgramFromBytes(prog.Bytes())
	require.NoError(t, err)
	rt, err := qngg.New()
	require.NoError(t, err)
	defer rt.Close()
	_, err = rt.Run(t.Context(), copyProg)
	require.Contains(t, errorStack(t, err), "prog.ts:4:13")
	_, err = rt.Eval(t.Context(), "throw new Error('plain')", qngg.WithFilename("prog.ts"))
	require.Contains(t, errorStack(t, err), "prog.ts:1:")
}

func TestSourceMapPool(t *testing.T) {
	rt := newRuntime(t, nil)
	v, err := rt.Eval(t.Context(), throwingFunction, qngg.WithFilename("same.ts"))
	require.NoError(t, err)
	v.Free()
	snap, err := rt.Snapshot()
	require.NoError(t, err)
	pool, err := qngg.NewPool(1, qngg.WithRuntimeOptions(qngg.WithSnapshot(snap), qngg.WithTransform(typescript.Transform)), qngg.WithSnapshotReset())
	require.NoError(t, err)
	defer pool.Close()
	for range 2 {
		err = pool.Do(t.Context(), func(ctx context.Context, r *qngg.Runtime) error {
			_, e := r.Eval(ctx, "fail()")
			require.Contains(t, errorStack(t, e), "same.ts:4:13")
			_, e = r.Eval(ctx, "\n\n"+throwingFunction+"fail()", qngg.WithFilename("same.ts"))
			require.Contains(t, errorStack(t, e), "same.ts:6:13")
			return nil
		})
		require.NoError(t, err)
	}
}

func TestSourceMapCallSite(t *testing.T) {
	rt := newRuntime(t, nil)
	stack, err := rt.EvalAs[string](t.Context(), throwingFunction+`
 Error.prepareStackTrace = (_, frames) => frames[0].getLineNumber() + ":" + frames[0].getColumnNumber();
 try {fail()} catch (e) {e.stack}
 `, qngg.WithFilename("trace.ts"))
	require.NoError(t, err)
	require.Equal(t, "4:13", stack)
}

func TestSourceMapAOTCache(t *testing.T) {
	rt := newRuntime(t, nil)
	cfg := aot.Config{Cache: aot.NewMemoryCache()}
	const src = "type T = number;\n\nfunction square(n: T) { return n*n; }"
	for _, wantHit := range []bool{false, true} {
		m, err := aot.Compile(rt, "square.ts", src, cfg)
		require.NoError(t, err)
		hit := m.CacheHit()
		m.Close()
		require.Equal(t, wantHit, hit)
	}
}
