package aot

import (
	"strings"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/stretchr/testify/require"
)

func TestRegExpJITPersistentCacheAcrossProcesses(t *testing.T) {
	const patterns = 5

	src := regexpSharedScript("persist_"+t.Name(), patterns)
	want := regexpInterpreterResult(t, src)
	dir := t.TempDir()

	var cacheErrs []error

	openCache := func(dir string) Cache {
		c, err := NewDirCache(dir, WithCacheErrorHandler(func(err error) { cacheErrs = append(cacheErrs, err) }))
		require.NoError(t, err)

		return c
	}

	// "Process" 1 compiles and stores the modules.
	sharedRegExpModules.reset()

	rt1, ctrl1 := newRegExpTestRuntime(t, RegExpConfig{Threshold: 1, Cache: openCache(dir)})
	evalRegExpScript(t, rt1, src)
	require.Equal(t, want, evalString(t, rt1, "run()"))

	st1 := ctrl1.Stats()
	require.Equal(t, patterns, st1.NativeCompiles, "stats %+v", st1)
	require.Zero(t, st1.PersistentCacheHits, "stats %+v", st1)
	closeRegExpTestRuntime(t, rt1, ctrl1)

	// "Process" 2: empty process-wide cache and a fresh cache object over the
	// same directory, inherited from qngg.WithCache.
	sharedRegExpModules.reset()

	rt2, ctrl2 := newRegExpTestRuntime(t, RegExpConfig{Threshold: 1}, qngg.WithCache(openCache(dir)))
	evalRegExpScript(t, rt2, src)
	require.Equal(t, want, evalString(t, rt2, "run()"))

	st2 := ctrl2.Stats()
	require.Zero(t, st2.NativeCompiles, "stats %+v", st2)
	require.Equal(t, patterns, st2.PersistentCacheHits, "stats %+v", st2)
	closeRegExpTestRuntime(t, rt2, ctrl2)

	// A process-wide hit stores the module in a cache that lacks it.
	dir2 := t.TempDir()

	rt3, ctrl3 := newRegExpTestRuntime(t, RegExpConfig{Threshold: 1, Cache: openCache(dir2)})
	evalRegExpScript(t, rt3, src)
	require.Equal(t, want, evalString(t, rt3, "run()"))
	require.Equal(t, patterns, ctrl3.Stats().SharedModuleHits)
	closeRegExpTestRuntime(t, rt3, ctrl3)

	sharedRegExpModules.reset()

	rt4, ctrl4 := newRegExpTestRuntime(t, RegExpConfig{Threshold: 1, Cache: openCache(dir2)})
	evalRegExpScript(t, rt4, src)
	require.Equal(t, want, evalString(t, rt4, "run()"))
	require.Equal(t, patterns, ctrl4.Stats().PersistentCacheHits)
	closeRegExpTestRuntime(t, rt4, ctrl4)

	require.Empty(t, cacheErrs)
}

func TestRegExpJITPersistentCacheRejectsBadArtifacts(t *testing.T) {
	const patterns = 3

	src := regexpSharedScript("badart_"+t.Name(), patterns)
	want := regexpInterpreterResult(t, src)
	cache := NewMemoryCache()

	sharedRegExpModules.reset()

	rt1, ctrl1 := newRegExpTestRuntime(t, RegExpConfig{Threshold: 1, Cache: cache})
	evalRegExpScript(t, rt1, src)
	require.Equal(t, want, evalString(t, rt1, "run()"))
	closeRegExpTestRuntime(t, rt1, ctrl1)

	// Damage every stored RegExp artifact: the next "process" must compile
	// again and still produce identical results.
	corrupt := &corruptingCache{Cache: cache}

	sharedRegExpModules.reset()

	rt2, ctrl2 := newRegExpTestRuntime(t, RegExpConfig{Threshold: 1, Cache: corrupt})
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
