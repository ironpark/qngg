package profile_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	"github.com/ironpark/qngg/profile"
)

const loopJS = `
function step(o, i) { o.sum = (o.sum + i * 7) % 1000003; return o; }
function work(n) {
	const o = { sum: 0 };
	const parts = [];
	for (let i = 0; i < n; i++) {
		step(o, i);
		if ((i & 1023) === 0) parts.push(String(i));
	}
	return o.sum + parts.join(",").length;
}
`

func TestProfileEvalBaseline(t *testing.T) {
	ctx := context.Background()

	rt, err := qngg.New(qngg.WithProfiling())
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })

	v, binding, err := aot.EvalBaseline(ctx, rt, loopJS, aot.BaselineConfig{Filename: "loop.js"})
	require.NoError(t, err)
	v.Free()
	t.Cleanup(func() { _ = binding.Close() })

	work, err := rt.Get("work")
	require.NoError(t, err)
	t.Cleanup(work.Free)

	call := func() {
		r, err := work.Call(ctx, nil, 200_000)
		require.NoError(t, err)
		r.Free()
	}

	call() // warm up
	require.GreaterOrEqual(t, rt.ProfileModuleCount(), 2)

	p, err := rt.StartProfile(time.Millisecond)
	require.NoError(t, err)

	_, err = rt.StartProfile(time.Millisecond)
	require.Error(t, err, "one profile at a time")

	for deadline := time.Now().Add(10 * time.Second); p.Samples() < 50 && time.Now().Before(deadline); {
		call()
	}

	data, err := p.Stop()
	require.NoError(t, err)
	require.GreaterOrEqual(t, p.Samples(), 50)

	_, err = p.Stop()
	require.Error(t, err)

	mods := p.Modules()
	require.Equal(t, "qjs", mods[0].Name)

	var labels []string

	for _, m := range mods[1:] {
		require.NotEqual(t, "qjs", m.Kind)

		for _, l := range m.Funcs {
			labels = append(labels, l)
		}
	}

	require.Contains(t, labels, "work loop.js:3")
	require.Contains(t, labels, "step loop.js:2")

	opts := profile.Options{}
	if syms, err := profile.LoadSymbols("../internal/qjswasm/qjs.symbols"); err == nil {
		opts.QJSSymbols = syms
	} else if !errors.Is(err, os.ErrNotExist) {
		require.NoError(t, err)
	}

	rep, err := profile.Analyze(data, mods, opts)
	require.NoError(t, err)
	require.Equal(t, p.Samples(), rep.Samples)

	kinds := map[string]int{}
	for _, f := range rep.Funcs {
		kinds[f.Kind] += f.Total
	}

	require.Positive(t, kinds["qjs"], "qjs frames")
	require.Positive(t, kinds["aot"]+kinds["spec"], "AOT frames")

	var aotNamed bool

	for _, f := range rep.JSFuncs {
		if strings.HasPrefix(f.Name, "work loop.js:") || strings.HasPrefix(f.Name, "step loop.js:") {
			aotNamed = true
		}
	}

	require.True(t, aotNamed, "samples attributed to named AOT functions: %+v", rep.JSFuncs)

	if opts.QJSSymbols != nil {
		for _, c := range rep.Categories {
			require.NotEqual(t, profile.CatUnsymbolized, c.Category, "every qjs frame has a symbol")
		}
	}

	out, err := profile.Symbolize(data, mods, opts)
	require.NoError(t, err)
	require.Contains(t, string(out), "work loop.js:3")
}

func TestPerfMapEvalBaseline(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("perf maps are written on Unix only")
	}

	path := fmt.Sprintf("/tmp/perf-%d.map", os.Getpid())
	t.Cleanup(func() { _ = os.Remove(path) })

	ctx := context.Background()

	rt, err := qngg.New(qngg.WithPerfMap())
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })

	v, binding, err := aot.EvalBaseline(ctx, rt, loopJS, aot.BaselineConfig{Filename: "loop.js"})
	require.NoError(t, err)
	v.Free()
	t.Cleanup(func() { _ = binding.Close() })

	work, err := rt.Get("work")
	require.NoError(t, err)
	t.Cleanup(work.Free)

	for range 3 {
		r, err := work.Call(ctx, nil, 200_000)
		require.NoError(t, err)
		r.Free()
	}

	mods := rt.ProfileModules()
	require.GreaterOrEqual(t, len(mods), 2)

	f, err := os.Open(path)
	require.NoError(t, err)

	defer f.Close()

	pm, err := profile.ParsePerfMap(f)
	require.NoError(t, err)
	// Modules compiled in the background and not instantiated yet are not
	// the store's: they stay unbound.
	pm.Bind(mods)

	bound := map[string]bool{}

	for _, s := range pm.Segments {
		if s.Module != "" {
			bound[s.Module] = true
		}
	}

	for _, m := range mods {
		require.True(t, bound[m.Name], "module %s (%d imports, %d functions) in the perf map", m.Name, m.FuncImports, m.NumFuncs)
	}

	// Resolve the first function of an AOT module by address.
	for _, s := range pm.Segments {
		if s.Kind == "aot" || s.Kind == "spec" {
			sym, ok := pm.Lookup(s.Start)
			require.True(t, ok)
			require.Equal(t, s.Module, sym.Module)
			require.Equal(t, 0, sym.Func)
		}
	}
}

func TestStartProfileDisabled(t *testing.T) {
	rt, err := qngg.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })

	_, err = rt.StartProfile(time.Millisecond)
	require.ErrorIs(t, err, qngg.ErrProfilingDisabled)
	require.Zero(t, rt.ProfileModuleCount())
}

func TestProfileClosedRuntime(t *testing.T) {
	rt, err := qngg.New(qngg.WithProfiling(), qngg.WithInterruption(qngg.InterruptStrict))
	require.NoError(t, err)

	p, err := rt.StartProfile(0)
	require.NoError(t, err)

	// Closing the runtime ends the profile.
	require.NoError(t, rt.Close())

	_, err = p.Stop()
	require.Error(t, err)
}

func TestProfileStrictInterrupt(t *testing.T) {
	rt, err := qngg.New(qngg.WithProfiling(), qngg.WithInterruption(qngg.InterruptStrict))
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })

	p, err := rt.StartProfile(time.Millisecond)
	require.NoError(t, err)

	// Profile ticks do not interrupt; cancellation still does.
	v, err := rt.Eval(context.Background(), "let s = 0; for (let i = 0; i < 3e6; i++) s += i; s")
	require.NoError(t, err)
	v.Free()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	_, err = rt.Eval(ctx, "for (;;) {}")
	require.ErrorIs(t, err, qngg.ErrInterrupted)

	_, err = p.Stop()
	require.NoError(t, err)
	require.Positive(t, p.Samples())
}
