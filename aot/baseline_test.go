package aot_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	"github.com/ironpark/qngg/internal/aotbridge"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func quickjsTestsDir(t *testing.T) string {
	t.Helper()

	if dir := os.Getenv("QNGG_QUICKJS_TESTS_DIR"); dir != "" {
		if _, err := os.Stat(filepath.Join(dir, "test_language.js")); err == nil {
			return dir
		}
	}

	rel := filepath.Join("..", "internal", "qjswasm", "quickjs", "tests")
	if _, err := os.Stat(filepath.Join(rel, "test_language.js")); err == nil {
		abs, err := filepath.Abs(rel)
		require.NoError(t, err)

		return abs
	}

	t.Skip("quickjs submodule tests not present; initialize submodule or set QNGG_QUICKJS_TESTS_DIR")

	return ""
}

func TestBaselineQuickJSSuites(t *testing.T) {
	t.Parallel()

	testsDir := quickjsTestsDir(t)
	ctx := context.Background()

	cases := []struct {
		file      string
		cfg       aot.BaselineConfig
		minFuncs  int
		maxStack  int
		useCWD    bool
		useSource bool
	}{
		{
			file:      "test_language.js",
			cfg:       aot.BaselineConfig{NonStrict: true},
			minFuncs:  50,
			maxStack:  224 * 1024,
			useSource: true,
		},
		{
			file:     "test_builtin.js",
			cfg:      aot.BaselineConfig{AsModule: true},
			minFuncs: 80,
			maxStack: 224 * 1024,
			useCWD:   true,
		},
		{
			file:      "test_closure.js",
			cfg:       aot.BaselineConfig{NonStrict: true},
			minFuncs:  15,
			maxStack:  224 * 1024,
			useSource: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.file, func(t *testing.T) {
			t.Parallel()

			var rtOpts []qngg.Option
			if tc.maxStack > 0 {
				rtOpts = append(rtOpts, qngg.WithMaxStackSize(tc.maxStack))
			}

			if tc.useCWD {
				rtOpts = append(rtOpts, qngg.WithDir(testsDir))
			}

			rt, err := qngg.New(rtOpts...)
			require.NoError(t, err)
			defer rt.Close()

			if tc.file == "test_builtin.js" {
				// QuickJS CLI exposes a debug global `qjs.getStringKind` used on lines 417-419.
				stub, err := rt.Eval(ctx, `globalThis.qjs = { getStringKind(s) { return s.length > 64 ? 1 : 0; } };`, qngg.WithFilename("qjs_stub.js"))
				require.NoError(t, err)
				stub.Free()
			}

			var (
				val *qngg.Value
				b   *aot.BaselineBinding
			)

			if tc.useSource {
				data, err := os.ReadFile(filepath.Join(testsDir, tc.file))
				require.NoError(t, err)

				val, b, err = aot.EvalBaseline(ctx, rt, string(data), tc.cfg)
				require.NoError(t, err)
			} else {
				val, b, err = aot.EvalBaselineFile(ctx, rt, tc.file, tc.cfg)
				require.NoError(t, err)
			}

			defer val.Free()
			defer b.Close()

			stats := b.Stats()
			t.Logf("%s: compiled=%d skipped=%d", tc.file, stats.CompiledFunctions, stats.SkippedFunctions)
			assert.GreaterOrEqual(t, stats.CompiledFunctions, tc.minFuncs)

			rt.GC()
			require.NoError(t, b.Close())

			host, err := aotbridge.HostFor(rt)
			require.NoError(t, err)
			assert.Equal(t, 0, host.Table().Allocated())
		})
	}
}

func TestBaselineTestdataParity(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	repoRoot, err := filepath.Abs("..")
	require.NoError(t, err)

	globalFiles, err := filepath.Glob(filepath.Join(repoRoot, "tests", "testdata", "01_global", "*.js"))
	require.NoError(t, err)
	require.NotEmpty(t, globalFiles)

	for _, fullPath := range globalFiles {
		relPath, err := filepath.Rel(repoRoot, fullPath)
		require.NoError(t, err)

		relSlash := filepath.ToSlash(relPath)

		t.Run("global/"+filepath.Base(fullPath), func(t *testing.T) {
			t.Parallel()

			rtInterp, err := qngg.New(qngg.WithDir(repoRoot))
			require.NoError(t, err)
			defer rtInterp.Close()

			vInterp, errInterp := rtInterp.EvalFile(ctx, relSlash)
			defer vInterp.Free()

			rtAOT, err := qngg.New(qngg.WithDir(repoRoot))
			require.NoError(t, err)
			defer rtAOT.Close()

			vAOT, b, errAOT := aot.EvalBaselineFile(ctx, rtAOT, relSlash, aot.BaselineConfig{})
			defer vAOT.Free()
			defer b.Close()

			assertParity(t, vInterp, errInterp, vAOT, errAOT)
		})
	}

	moduleIndices, err := filepath.Glob(filepath.Join(repoRoot, "tests", "testdata", "02_module", "*", "999_index.js"))
	require.NoError(t, err)
	require.NotEmpty(t, moduleIndices)

	for _, fullPath := range moduleIndices {
		relPath, err := filepath.Rel(repoRoot, fullPath)
		require.NoError(t, err)

		relSlash := filepath.ToSlash(relPath)
		dirName := filepath.Base(filepath.Dir(fullPath))

		t.Run("module/"+dirName, func(t *testing.T) {
			t.Parallel()

			rtInterp, err := qngg.New(qngg.WithDir(repoRoot))
			require.NoError(t, err)
			defer rtInterp.Close()

			vInterp, errInterp := rtInterp.EvalFile(ctx, relSlash, qngg.WithModule())
			defer vInterp.Free()

			rtAOT, err := qngg.New(qngg.WithDir(repoRoot))
			require.NoError(t, err)
			defer rtAOT.Close()

			vAOT, b, errAOT := aot.EvalBaselineFile(ctx, rtAOT, relSlash, aot.BaselineConfig{AsModule: true})
			defer vAOT.Free()
			defer b.Close()

			assertParity(t, vInterp, errInterp, vAOT, errAOT)
		})
	}
}

func assertParity(t *testing.T, vInterp *qngg.Value, errInterp error, vAOT *qngg.Value, errAOT error) {
	t.Helper()

	if errInterp != nil {
		require.Error(t, errAOT)

		return
	}

	require.NoError(t, errAOT)
	assert.Equal(t, vInterp.Type(), vAOT.Type())

	if vInterp.IsUndefined() || vInterp.IsNull() || vInterp.IsFunction() {
		return
	}

	jInterp, err1 := vInterp.MarshalJSON()
	jAOT, err2 := vAOT.MarshalJSON()
	require.NoError(t, err1)
	require.NoError(t, err2)
	assert.Equal(t, string(jInterp), string(jAOT))
}

func TestBaselineOctaneParityAndGCLeak(t *testing.T) {
	ctx := context.Background()
	octaneDir := filepath.Join("..", "benchmarks", "octane")

	baseBytes, err := os.ReadFile(filepath.Join(octaneDir, "base.js"))
	require.NoError(t, err)

	const driverJS = `
const __suite = BenchmarkSuite.suites[BenchmarkSuite.suites.length - 1];
BenchmarkSuite.ResetRNG();
for (let i = 0; i < __suite.benchmarks.length; i++) {
	__suite.benchmarks[i].Setup();
}
function run() {
	for (let i = 0; i < __suite.benchmarks.length; i++) {
		__suite.benchmarks[i].run();
	}
}
function tearDown() {
	for (let i = 0; i < __suite.benchmarks.length; i++) {
		__suite.benchmarks[i].TearDown();
	}
}
`

	suites := []struct {
		name       string
		file       string
		iters      int
		maxSkipped int
	}{
		{name: "Richards", file: "richards.js", iters: 4},
		{name: "DeltaBlue", file: "deltablue.js", iters: 4},
		{name: "Crypto", file: "crypto.js", iters: 3},
		{name: "RayTrace", file: "raytrace.js", iters: 3},
		{name: "EarleyBoyer", file: "earley-boyer.js", iters: 3, maxSkipped: 1}, // sc_jsNew uses `with`
		{name: "RegExp", file: "regexp.js", iters: 3},
		{name: "Splay", file: "splay.js", iters: 4},
		{name: "NavierStokes", file: "navier-stokes.js", iters: 3},
	}

	for _, suite := range suites {
		t.Run(suite.name, func(t *testing.T) {
			suiteBytes, err := os.ReadFile(filepath.Join(octaneDir, suite.file))
			require.NoError(t, err)

			src := string(baseBytes) + "\n" + string(suiteBytes) + "\n" + driverJS

			var opts []qngg.Option
			if _, _, stress := aot.ActiveDeoptStress(); stress && suite.name == "EarleyBoyer" {
				// Resuming in the interpreter takes more stack than a compiled
				// call. EarleyBoyer's recursion under forced deopts exceeds the
				// 48 KiB QuickJS default on 2 MiB threads (including Windows).
				// Give it the same 96 KiB as on hosts with larger stacks.
				opts = append(opts, qngg.WithMaxStackSize(96<<10))
			}

			rt, err := qngg.New(opts...)
			require.NoError(t, err)
			defer rt.Close()

			v, binding, err := aot.EvalBaseline(ctx, rt, src, aot.BaselineConfig{Filename: suite.file, NonStrict: true})
			require.NoError(t, err)
			v.Free()
			defer binding.Close()

			stats := binding.Stats()
			t.Logf("%s: compiled=%d skipped=%d", suite.name, stats.CompiledFunctions, stats.SkippedFunctions)
			assert.Positive(t, stats.CompiledFunctions)
			// A mapped arguments object cannot be reconstructed on a forced deopt.
			skipped := stats.SkippedFunctions
			for _, s := range binding.Skipped() {
				if s.Reason == "mapped-arguments" {
					_, _, stress := aot.ActiveDeoptStress()
					assert.True(t, stress)
					skipped--
				}
			}
			assert.LessOrEqual(t, skipped, suite.maxSkipped, "skipped: %+v", binding.Skipped())

			runFn, err := rt.Get("run")
			require.NoError(t, err)
			defer runFn.Free()

			tearDownFn, err := rt.Get("tearDown")
			require.NoError(t, err)
			defer tearDownFn.Free()

			// Warm up 2 iterations to stabilize any lazily initialized JS state
			// (such as Splay's steady-state tree size or caches).
			for range 2 {
				r, err := runFn.Call(ctx, nil)
				require.NoError(t, err)
				r.Free()
			}

			rt.GC()
			before := rt.MemoryUsage()

			for range suite.iters {
				r, err := runFn.Call(ctx, nil)
				require.NoError(t, err)
				r.Free()
			}

			rt.GC()
			after := rt.MemoryUsage()

			// Assert zero refcount leak growth across steady-state iterations.
			// Allow tiny noise on Splay/EarleyBoyer due to PRNG tree shape variation.
			var objSlack, strSlack int64 = 16, 16
			if suite.name == "Splay" || suite.name == "EarleyBoyer" {
				objSlack, strSlack = 256, 256
			}

			assert.LessOrEqual(t, after.ObjectCount-before.ObjectCount, objSlack,
				"object leak: before=%d after=%d", before.ObjectCount, after.ObjectCount)
			assert.LessOrEqual(t, after.StringCount-before.StringCount, strSlack,
				"string leak: before=%d after=%d", before.StringCount, after.StringCount)

			// Verify Octane's own TearDown invariants.
			td, err := tearDownFn.Call(ctx, nil)
			require.NoError(t, err)
			td.Free()

			require.NoError(t, binding.Close())

			host, err := aotbridge.HostFor(rt)
			require.NoError(t, err)
			assert.Equal(t, 0, host.Table().Allocated())
		})
	}
}

func TestBaselineFeaturesAndLifecycle(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	t.Run("BytecodeEvalAndCloseFallback", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New()
		require.NoError(t, err)
		defer rt.Close()

		src := `
			function makeAdder(x) {
				return function(y) { return x + y; };
			}
			const add10 = makeAdder(10);
			globalThis.run = () => add10(32);
			run();
		`
		prog, err := rt.Compile(src, qngg.WithFilename("closure.js"))
		require.NoError(t, err)

		v, b, err := aot.EvalBaselineProgram(ctx, rt, prog)
		require.NoError(t, err)
		assert.Equal(t, int64(42), v.Int64())
		v.Free()
		assert.GreaterOrEqual(t, b.Stats().CompiledFunctions, 3)

		// Unbind via Close; closures continue working seamlessly on interpreter.
		require.NoError(t, b.Close())
		require.NoError(t, b.Close()) // idempotent

		got, err := rt.EvalAs[int64](ctx, `run()`, qngg.WithFilename("after_close.js"))
		require.NoError(t, err)
		assert.Equal(t, int64(42), got)
	})

	t.Run("InterruptionDefaultAndStrict", func(t *testing.T) {
		t.Parallel()

		for _, strict := range []bool{false, true} {
			name := "fast"
			if strict {
				name = "strict"
			}

			t.Run(name, func(t *testing.T) {
				t.Parallel()

				mode := qngg.InterruptDefault
				if strict {
					mode = qngg.InterruptStrict
				}

				rt, err := qngg.New(qngg.WithInterruption(mode))
				require.NoError(t, err)
				defer rt.Close()

				callCtx, cancel := context.WithCancel(ctx)
				defer cancel()

				var timer *time.Timer
				defer func() {
					if timer != nil {
						timer.Stop()
					}
				}()

				require.NoError(t, rt.Set("armCancel", func() {
					timer = time.AfterFunc(25*time.Millisecond, cancel)
				}))

				v, b, err := aot.EvalBaseline(callCtx, rt, `
					function spin() { let x = 0; while (true) { x++; } }
					armCancel();
					spin();
				`, aot.BaselineConfig{Filename: "spin.js"})
				assert.Nil(t, v)
				assert.Nil(t, b)
				require.ErrorIs(t, err, qngg.ErrInterrupted)
			})
		}
	})

	t.Run("StackOverflowCatchableRangeError", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New()
		require.NoError(t, err)
		defer rt.Close()

		v, b, err := aot.EvalBaseline(ctx, rt, `
			function recurse(n) { return recurse(n + 1); }
			let caught = "";
			try {
				recurse(0);
			} catch (e) {
				caught = e.name;
			}
			caught;
		`, aot.BaselineConfig{Filename: "rec.js"})
		require.NoError(t, err)
		defer v.Free()
		defer b.Close()

		assert.Equal(t, "RangeError", v.String())
	})

	t.Run("TableSlotCapGracefulFallback", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New(qngg.WithMaxAOTTableSlots(2))
		require.NoError(t, err)
		defer rt.Close()

		v, b, err := aot.EvalBaseline(ctx, rt, `
			function f1(x) { return x + 1; }
			function f2(x) { return f1(x) + 2; }
			function f3(x) { return f2(x) + 3; }
			function f4(x) { return f3(x) + 4; }
			f4(32);
		`, aot.BaselineConfig{Filename: "capped.js"})
		require.NoError(t, err)
		defer v.Free()
		defer b.Close()

		assert.Equal(t, int64(42), v.Int64())
		assert.Equal(t, 2, b.Stats().CompiledFunctions)
		assert.Equal(t, 3, b.Stats().SkippedFunctions)

		// Second script when 0 slots remain still evaluates cleanly on interpreter.
		v2, b2, err := aot.EvalBaseline(ctx, rt, `function g(x) { return x * 2; } g(21);`, aot.BaselineConfig{Filename: "capped2.js"})
		require.NoError(t, err)
		defer v2.Free()
		defer b2.Close()

		assert.Equal(t, int64(42), v2.Int64())
		assert.Equal(t, 0, b2.Stats().CompiledFunctions)
		assert.Positive(t, b2.Stats().SkippedFunctions)
	})

	t.Run("SnapshotRestoreSafety", func(t *testing.T) {
		t.Parallel()

		base, err := qngg.New()
		require.NoError(t, err)
		defer base.Close()

		v, b, err := aot.EvalBaseline(ctx, base, `
			function fib(n) { return n <= 1 ? n : fib(n - 1) + fib(n - 2); }
			globalThis.fib = fib;
			fib(10);
		`, aot.BaselineConfig{Filename: "snap.js"})
		require.NoError(t, err)
		assert.Equal(t, int64(55), v.Int64())
		v.Free()

		snap, err := base.Snapshot()
		require.NoError(t, err)

		// Closing stale binding after Snapshot must be a safe no-op.
		require.NoError(t, b.Close())

		// Base and restored runtimes both work cleanly after Snapshot.
		gotBase, err := base.EvalAs[int64](ctx, `fib(10)`, qngg.WithFilename("base.js"))
		require.NoError(t, err)
		assert.Equal(t, int64(55), gotBase)

		restored, err := snap.New()
		require.NoError(t, err)
		defer restored.Close()

		gotRestored, err := restored.EvalAs[int64](ctx, `fib(10)`, qngg.WithFilename("restored.js"))
		require.NoError(t, err)
		assert.Equal(t, int64(55), gotRestored)
	})

	t.Run("ErrorCleansUpTableSlots", func(t *testing.T) {
		t.Parallel()

		rt, err := qngg.New()
		require.NoError(t, err)
		defer rt.Close()

		host, err := aotbridge.HostFor(rt)
		require.NoError(t, err)

		v, b, err := aot.EvalBaseline(ctx, rt, `
			function helper() { throw new TypeError("boom"); }
			helper();
		`, aot.BaselineConfig{Filename: "boom.js"})
		assert.Nil(t, v)
		assert.Nil(t, b)
		require.Error(t, err)
		assert.True(t, strings.Contains(err.Error(), "boom"))
		assert.Equal(t, 0, host.Table().Allocated())
	})
}
