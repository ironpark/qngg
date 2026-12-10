package aot

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/qngg"
	"github.com/stretchr/testify/require"
)

func TestRegExpJITPersistentCacheAcrossProcesses(t *testing.T) {
	const patterns = 5

	src := regexpSharedScript("persist_"+t.Name(), patterns)
	want := regexpInterpreterResult(t, src)
	dir := t.TempDir()

	var (
		mu        sync.Mutex
		cacheErrs []error
	)

	openCache := func(dir string) Cache {
		c, err := NewDirCache(dir, append(cacheTestBaseOpts(), WithCacheErrorHandler(func(err error) {
			mu.Lock()
			cacheErrs = append(cacheErrs, err)
			mu.Unlock()
		}))...)
		require.NoError(t, err)

		return c
	}

	// "Process" 1 compiles and stores the modules.
	sharedRegExpModules.reset()

	rt1, ctrl1 := newRegExpTestRuntime(t, RegExpConfig{Threshold: 1, SyncCompile: true, Cache: openCache(dir)})
	evalRegExpScript(t, rt1, src)
	require.Equal(t, want, evalString(t, rt1, "run()"))

	st1 := ctrl1.Stats()
	require.Equal(t, patterns, st1.NativeCompiles, "stats %+v", st1)
	require.Zero(t, st1.PersistentCacheHits, "stats %+v", st1)
	closeRegExpTestRuntime(t, rt1, ctrl1)

	// "Process" 2: empty process-wide cache and a fresh cache object over the
	// same directory, inherited from qngg.WithCache.
	sharedRegExpModules.reset()

	rt2, ctrl2 := newRegExpTestRuntime(t, RegExpConfig{Threshold: 1, SyncCompile: true}, qngg.WithCache(openCache(dir)))
	evalRegExpScript(t, rt2, src)
	require.Equal(t, want, evalString(t, rt2, "run()"))

	st2 := ctrl2.Stats()
	require.Zero(t, st2.NativeCompiles, "stats %+v", st2)
	require.Equal(t, patterns, st2.PersistentCacheHits, "stats %+v", st2)
	closeRegExpTestRuntime(t, rt2, ctrl2)

	// A process-wide hit stores the module in a cache that lacks it.
	dir2 := t.TempDir()

	rt3, ctrl3 := newRegExpTestRuntime(t, RegExpConfig{Threshold: 1, SyncCompile: true, Cache: openCache(dir2)})
	evalRegExpScript(t, rt3, src)
	require.Equal(t, want, evalString(t, rt3, "run()"))
	require.Equal(t, patterns, ctrl3.Stats().SharedModuleHits)
	closeRegExpTestRuntime(t, rt3, ctrl3)

	sharedRegExpModules.reset()

	rt4, ctrl4 := newRegExpTestRuntime(t, RegExpConfig{Threshold: 1, SyncCompile: true, Cache: openCache(dir2)})
	evalRegExpScript(t, rt4, src)
	require.Equal(t, want, evalString(t, rt4, "run()"))
	require.Equal(t, patterns, ctrl4.Stats().PersistentCacheHits)
	closeRegExpTestRuntime(t, rt4, ctrl4)

	mu.Lock()
	require.Empty(t, cacheErrs)
	mu.Unlock()
}

func TestRegExpJITPersistentCacheRejectsBadArtifacts(t *testing.T) {
	const patterns = 3

	src := regexpSharedScript("badart_"+t.Name(), patterns)
	want := regexpInterpreterResult(t, src)
	cache := NewMemoryCache()

	sharedRegExpModules.reset()

	rt1, ctrl1 := newRegExpTestRuntime(t, RegExpConfig{Threshold: 1, SyncCompile: true, Cache: cache})
	evalRegExpScript(t, rt1, src)
	require.Equal(t, want, evalString(t, rt1, "run()"))
	closeRegExpTestRuntime(t, rt1, ctrl1)

	// Damage every stored RegExp artifact: the next "process" must compile
	// again and still produce identical results.
	corrupt := &corruptingCache{Cache: cache}

	sharedRegExpModules.reset()

	rt2, ctrl2 := newRegExpTestRuntime(t, RegExpConfig{Threshold: 1, SyncCompile: true, Cache: corrupt})
	evalRegExpScript(t, rt2, src)
	require.Equal(t, want, evalString(t, rt2, "run()"))

	st := ctrl2.Stats()
	require.Equal(t, patterns, st.NativeCompiles, "stats %+v", st)
	require.Zero(t, st.PersistentCacheHits, "stats %+v", st)
	require.Positive(t, corrupt.served)
	closeRegExpTestRuntime(t, rt2, ctrl2)
}

// corruptingCache serves damaged copies of RegExp artifacts.
type corruptingCache struct {
	Cache

	served int
}

func (c *corruptingCache) Get(key CacheKey) ([]byte, bool) {
	b, ok := c.Cache.Get(key)
	if !ok || !strings.HasPrefix(string(b), regexpArtifactMagic) {
		return b, ok
	}

	c.served++
	b = append([]byte(nil), b...)
	b[len(b)/2] ^= 0xff
	b = b[:len(b)-7]

	return b, true
}

func TestRegExpJITFlushPersistsBackgroundCompiles(t *testing.T) {
	const patterns = 4

	src := regexpSharedScript("flush_"+t.Name(), patterns) + `
var reBack = /(a+)b\1_flush/;
function run2() { return run() + String(reBack.exec("aabaa_flush")) + String(reBack.exec("ab_flush")); }
`

	ref, err := qngg.New()
	require.NoError(t, err)
	evalRegExpScript(t, ref, src)
	want := evalString(t, ref, "run2()")
	require.NoError(t, ref.Close())

	sharedRegExpModules.reset()

	dir := t.TempDir()
	cache1, err := NewDirCache(dir, cacheTestBaseOpts()...)
	require.NoError(t, err)

	// "Process" 1 compiles in the background and flushes before exiting.
	rt1, ctrl1 := newRegExpTestRuntime(t, RegExpConfig{Threshold: 1, Cache: cache1})
	evalRegExpScript(t, rt1, src)
	require.Equal(t, want, evalString(t, rt1, "run2()"))
	closeRegExpTestRuntime(t, rt1, ctrl1)
	require.NoError(t, FlushRegExpJIT(t.Context()))

	// "Process" 2 loads every module and the decline without compiling.
	sharedRegExpModules.reset()

	cache2, err := NewDirCache(dir, cacheTestBaseOpts()...)
	require.NoError(t, err)

	rt2, ctrl2 := newRegExpTestRuntime(t, RegExpConfig{Threshold: 1, Cache: cache2})
	evalRegExpScript(t, rt2, src)

	// Loads also happen off the JS goroutine; wait for them to settle.
	deadline := time.Now().Add(30 * time.Second)
	for st := ctrl2.Stats(); st.CompiledPatterns < patterns || st.PendingCompiles > 0; st = ctrl2.Stats() {
		require.Equal(t, want, evalString(t, rt2, "run2()"))
		require.True(t, time.Now().Before(deadline), "loads did not settle: %+v", st)
		time.Sleep(time.Millisecond)
	}

	require.Equal(t, want, evalString(t, rt2, "run2()"))

	st := ctrl2.Stats()
	require.Equal(t, patterns, st.PersistentCacheHits, "stats %+v", st)
	require.Equal(t, patterns, st.CompiledPatterns, "stats %+v", st)
	require.Equal(t, 1, st.DeclinedPatterns, "stats %+v", st)
	require.Zero(t, st.NativeCompiles+st.PendingCompiles, "stats %+v", st)
	closeRegExpTestRuntime(t, rt2, ctrl2)
}
