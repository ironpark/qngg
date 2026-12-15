package aot

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/regexpjit"
	"github.com/ironpark/qngg/internal/aotbridge"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// regexpSharedScript defines run(), which executes count distinct patterns
// tagged with tag several times each and returns a digest of all results.
func regexpSharedScript(tag string, count int) string {
	return fmt.Sprintf(`
var pats = [];
for (var i = 0; i < %[2]d; i++) {
	pats.push(new RegExp("%[1]s_" + i + "_([a-z]+)(\\d*)", "g"));
}
function run() {
	var out = [];
	for (var round = 0; round < 3; round++) {
		for (var i = 0; i < pats.length; i++) {
			var s = "xx %[1]s_" + i + "_abc" + round + " yy %[1]s_" + i + "_q zz";
			pats[i].lastIndex = 0;
			var m;
			while ((m = pats[i].exec(s)) !== null) out.push(m.index + ":" + m[1] + ":" + m[2]);
			out.push(String(pats[(i + 1) %% pats.length].test(s)));
		}
	}
	return out.join(",");
}
`, tag, count)
}

func newRegExpTestRuntime(t *testing.T, cfg RegExpConfig, opts ...qngg.Option) (*qngg.Runtime, *RegExpController) {
	t.Helper()

	rt, err := qngg.New(append([]qngg.Option{qngg.WithLeakCheck()}, opts...)...)
	require.NoError(t, err)

	ctrl, err := EnableRegExpJIT(rt, cfg)
	require.NoError(t, err)

	return rt, ctrl
}

func closeRegExpTestRuntime(t *testing.T, rt *qngg.Runtime, ctrl *RegExpController) {
	t.Helper()

	require.NoError(t, ctrl.Close())
	require.NoError(t, rt.Close())
}

func evalRegExpScript(t *testing.T, rt *qngg.Runtime, src string) {
	t.Helper()

	v, err := rt.Eval(t.Context(), src, qngg.WithFilename("regexp_shared.js"))
	require.NoError(t, err)
	v.Free()
}

// regexpInterpreterResult runs src's run() on a runtime without the RegExp JIT.
func regexpInterpreterResult(t *testing.T, src string) string {
	t.Helper()

	rt, err := qngg.New()
	require.NoError(t, err)

	defer func() { _ = rt.Close() }()

	evalRegExpScript(t, rt, src)

	return evalString(t, rt, "run()")
}

func TestRegExpJITSharesModulesAcrossRuntimes(t *testing.T) {
	const patterns = 6

	src := regexpSharedScript("share_"+t.Name(), patterns)
	want := regexpInterpreterResult(t, src)

	rt1, ctrl1 := newRegExpTestRuntime(t, RegExpConfig{Threshold: 1, SyncCompile: true})
	evalRegExpScript(t, rt1, src)
	require.Equal(t, want, evalString(t, rt1, "run()"))

	st1 := ctrl1.Stats()
	require.Equal(t, patterns, st1.NativeCompiles, "first runtime stats %+v", st1)
	require.Equal(t, patterns, st1.CompiledPatterns, "first runtime stats %+v", st1)
	require.Zero(t, st1.SharedModuleHits, "first runtime stats %+v", st1)

	rt2, ctrl2 := newRegExpTestRuntime(t, RegExpConfig{Threshold: 1, SyncCompile: true})
	evalRegExpScript(t, rt2, src)
	require.Equal(t, want, evalString(t, rt2, "run()"))

	st2 := ctrl2.Stats()
	require.Zero(t, st2.NativeCompiles, "second runtime must not compile: %+v", st2)
	require.Equal(t, patterns, st2.SharedModuleHits, "second runtime stats %+v", st2)
	require.Equal(t, patterns, st2.CompiledPatterns, "second runtime stats %+v", st2)

	// Closing the runtime that compiled the modules must not break the other
	// one, which still holds references to them.
	closeRegExpTestRuntime(t, rt1, ctrl1)
	require.Equal(t, want, evalString(t, rt2, "run()"))
	closeRegExpTestRuntime(t, rt2, ctrl2)

	// A third runtime still finds them in the process-wide cache.
	rt3, ctrl3 := newRegExpTestRuntime(t, RegExpConfig{Threshold: 1, SyncCompile: true})
	evalRegExpScript(t, rt3, src)
	require.Equal(t, want, evalString(t, rt3, "run()"))
	assert.Zero(t, ctrl3.Stats().NativeCompiles)
	closeRegExpTestRuntime(t, rt3, ctrl3)
}

func TestRegExpJITSharedModulesConcurrentRuntimes(t *testing.T) {
	const (
		workers  = 8
		rounds   = 3
		patterns = 5
	)

	src := regexpSharedScript("conc_"+t.Name(), patterns)
	want := regexpInterpreterResult(t, src)

	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []string
	)

	for w := range workers {
		wg.Go(func() {
			for r := range rounds {
				rt, err := qngg.New(qngg.WithLeakCheck())
				if err != nil {
					mu.Lock()
					errs = append(errs, err.Error())
					mu.Unlock()

					return
				}

				ctrl, err := EnableRegExpJIT(rt, RegExpConfig{Threshold: 1, SyncCompile: true})
				if err == nil {
					var v *qngg.Value
					if v, err = rt.Eval(t.Context(), src, qngg.WithFilename("conc.js")); err == nil {
						v.Free()
					}
				}

				var got string
				if err == nil {
					got, err = rt.EvalAs[string](t.Context(), "run()", qngg.WithFilename("conc.js"))
				}

				if err == nil && got != want {
					err = fmt.Errorf("worker %d round %d: result mismatch", w, r)
				}

				if ctrl != nil {
					_ = ctrl.Close()
				}

				if cerr := rt.Close(); err == nil {
					err = cerr
				}

				if err != nil {
					mu.Lock()
					errs = append(errs, err.Error())
					mu.Unlock()
				}
			}
		})
	}

	wg.Wait()
	require.Empty(t, errs)
}

func TestRegExpJITSharedModuleEviction(t *testing.T) {
	sharedRegExpModules.reset()
	sharedRegExpModules.setLimits(2, defaultSharedRegExpBytes)
	t.Cleanup(func() { sharedRegExpModules.setLimits(defaultSharedRegExpModules, defaultSharedRegExpBytes) })

	const patterns = 6

	src := regexpSharedScript("evict_"+t.Name(), patterns)
	want := regexpInterpreterResult(t, src)

	rt1, ctrl1 := newRegExpTestRuntime(t, RegExpConfig{Threshold: 1, SyncCompile: true})
	evalRegExpScript(t, rt1, src)
	require.Equal(t, want, evalString(t, rt1, "run()"))
	require.Equal(t, patterns, ctrl1.Stats().NativeCompiles)

	entries, _ := sharedRegExpModules.stats()
	require.LessOrEqual(t, entries, 2, "shared cache exceeded its entry bound")

	// Evicted modules are still installed in rt1 and keep working.
	require.Equal(t, want, evalString(t, rt1, "run()"))

	// A second runtime reuses what is still cached and recompiles the rest.
	rt2, ctrl2 := newRegExpTestRuntime(t, RegExpConfig{Threshold: 1, SyncCompile: true})
	evalRegExpScript(t, rt2, src)
	require.Equal(t, want, evalString(t, rt2, "run()"))

	st2 := ctrl2.Stats()
	require.Equal(t, patterns, st2.NativeCompiles+st2.SharedModuleHits, "stats %+v", st2)
	require.Positive(t, st2.NativeCompiles, "stats %+v", st2)

	closeRegExpTestRuntime(t, rt1, ctrl1)
	require.Equal(t, want, evalString(t, rt2, "run()"))
	closeRegExpTestRuntime(t, rt2, ctrl2)

	entries, _ = sharedRegExpModules.stats()
	require.LessOrEqual(t, entries, 2)

	// Byte bound: one module at a time.
	sharedRegExpModules.setLimits(defaultSharedRegExpModules, 1)

	entries, _ = sharedRegExpModules.stats()
	require.LessOrEqual(t, entries, 1)
}

func TestRegExpJITPerRuntimeEvictionReleasesSharedModules(t *testing.T) {
	const patterns = 8

	src := regexpSharedScript("slots_"+t.Name(), patterns)
	want := regexpInterpreterResult(t, src)

	rt, ctrl := newRegExpTestRuntime(t, RegExpConfig{Threshold: 1, MaxSlots: 3, SyncCompile: true})
	evalRegExpScript(t, rt, src)
	require.Equal(t, want, evalString(t, rt, "run()"))
	require.Equal(t, want, evalString(t, rt, "run()"))

	st := ctrl.Stats()
	require.LessOrEqual(t, st.ActiveSlots, 3)
	require.Positive(t, st.EvictedPatterns)
	// Re-installing an evicted pattern reuses the shared module.
	require.Equal(t, patterns, st.NativeCompiles, "stats %+v", st)
	require.Positive(t, st.SharedModuleHits, "stats %+v", st)

	closeRegExpTestRuntime(t, rt, ctrl)
}

// TestRegExpCompilerVersionMatchesCodegenFingerprint pairs
// regexpjit.CompilerVersion with the SHA-256 of the Wasm it emits for a fixed
// corpus of QuickJS RegExp bytecodes, so codegen changes cannot reuse stale
// cached RegExp modules.
func TestRegExpCompilerVersionMatchesCodegenFingerprint(t *testing.T) {
	corpus := []string{
		`/abc/`, `/abc/gi`, `/^\s*(\w+)\s*=\s*(\d+)$/m`, `/[a-z0-9._%+-]+@[a-z0-9.-]+\.[a-z]{2,}/i`,
		`/(a+)+b/`, `/sevraqvq|punaaryvq|tebhcvq/g`, `/\bfoo\b/u`, `/a.b/s`, `/(?:x|y){2,5}z*/`,
		`/[^\n]*\n/`, `/\p{L}+/u`, `/\d{3}-\d{4}/y`,
	}

	rt, err := qngg.New()
	require.NoError(t, err)

	defer func() { _ = rt.Close() }()

	host, err := aotbridge.HostFor(rt)
	require.NoError(t, err)

	reLoader, ok := host.Loader().(aotbridge.RegExpLoader)
	require.True(t, ok)

	var bcs [][]byte

	require.NoError(t, reLoader.SetRegExpJIT(1, func(bc []byte) (uint32, uint32) {
		bcs = append(bcs, bc)

		return 0, 0
	}))

	var src strings.Builder
	for _, re := range corpus {
		fmt.Fprintf(&src, "%s.exec('xabc foo a\\nb 555-1234 aab');\n", re)
	}

	evalRegExpScript(t, rt, src.String())
	require.NoError(t, reLoader.SetRegExpJIT(0, nil))
	require.Len(t, bcs, len(corpus))

	h := sha256.New()
	compiled := 0

	for _, bc := range bcs {
		wasm, err := regexpjit.CompileWithOptions(bc, regexpjit.CompileOptions{OffCtxInterruptCounter: 64})
		if err != nil {
			h.Write([]byte("declined"))

			continue
		}

		compiled++

		h.Write(wasm)
	}

	require.GreaterOrEqual(t, compiled, len(corpus)-2)

	gotDigest := hex.EncodeToString(h.Sum(nil))

	const (
		wantVersion = "regexpjit-v1"
		wantDigest  = "dcacc262c6912f9a8baba464a1c673d441ef935edb96101d5cab00245723cb5a"
	)

	assert.Equal(t, wantVersion, regexpjit.CompilerVersion,
		"regexpjit.CompilerVersion changed; update wantVersion and wantDigest together")
	assert.Equal(t, wantDigest, gotDigest,
		"RegExp Wasm codegen changed without bumping regexpjit.CompilerVersion (%s); bump CompilerVersion and update wantDigest to %s",
		regexpjit.CompilerVersion, gotDigest)
}

// The JIT counts executions by bytecode pointer. Two short-lived objects
// can only reach threshold two if the compile cache kept the bytecode alive.
func TestRegExpCompileCacheSharesJITCount(t *testing.T) {
	rt, ctrl := newRegExpTestRuntime(t, RegExpConfig{Threshold: 2, SyncCompile: true})
	defer closeRegExpTestRuntime(t, rt, ctrl)

	evalRegExpScript(t, rt, `new RegExp("cache_[a-z]+", "gi").test("cache_one")`)
	require.Zero(t, ctrl.Stats().CompiledPatterns)
	rt.GC()
	evalRegExpScript(t, rt, `new RegExp("cache_[a-z]+", "ig").test("cache_two")`)
	require.Equal(t, 1, ctrl.Stats().CompiledPatterns)
}
