package qngg_test

import (
	"context"
	"crypto/sha256"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type countingCache struct {
	inner qngg.Cache
	gets  atomic.Int64
	hits  atomic.Int64
	puts  atomic.Int64
}

func (c *countingCache) Get(key qngg.CacheKey) ([]byte, bool) {
	c.gets.Add(1)

	b, ok := c.inner.Get(key)
	if ok {
		c.hits.Add(1)
	}

	return b, ok
}

func (c *countingCache) Put(key qngg.CacheKey, artifact []byte) {
	c.puts.Add(1)
	c.inner.Put(key, artifact)
}

func TestMemoryCache(t *testing.T) {
	t.Parallel()

	k1 := sha256.Sum256([]byte("k1"))
	k2 := sha256.Sum256([]byte("k2"))
	k3 := sha256.Sum256([]byte("k3"))

	c := qngg.NewMemoryCache(2)
	_, ok := c.Get(k1)
	assert.False(t, ok)

	src := []byte("alpha")
	c.Put(k1, src)
	src[0] = 'X' // Put must copy defensively

	got, ok := c.Get(k1)
	require.True(t, ok)
	assert.Equal(t, []byte("alpha"), got)

	c.Put(k2, []byte("beta"))
	// Touch k1 so k2 becomes the LRU entry.
	_, ok = c.Get(k1)
	require.True(t, ok)

	c.Put(k3, []byte("gamma"))

	_, ok = c.Get(k2)
	assert.False(t, ok, "k2 should have been evicted")

	got1, ok := c.Get(k1)
	require.True(t, ok)
	assert.Equal(t, []byte("alpha"), got1)

	got3, ok := c.Get(k3)
	require.True(t, ok)
	assert.Equal(t, []byte("gamma"), got3)

	// Concurrency safety under -race.
	concurrent := qngg.NewMemoryCache(16)

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for j := range 50 {
				k := sha256.Sum256([]byte{byte(i), byte(j % 20)})
				concurrent.Put(k, []byte("payload"))
				_, _ = concurrent.Get(k)
			}
		})
	}
	wg.Wait()
}

func TestWithCacheForRuntime(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	t.Run("MemoryCache", func(t *testing.T) {
		cc := &countingCache{inner: qngg.NewMemoryCache()}

		rt1, err := qngg.New(qngg.WithCache(cc), qngg.WithDisableBuildCache(), qngg.WithLeakCheck())
		require.NoError(t, err)
		got1, err := rt1.EvalAs[int](ctx, `20 + 22`)
		require.NoError(t, err)
		assert.Equal(t, 42, got1)
		require.NoError(t, rt1.Close())

		assert.Equal(t, int64(1), cc.puts.Load())
		assert.Equal(t, int64(0), cc.hits.Load())

		rt2, err := qngg.New(qngg.WithCache(cc), qngg.WithDisableBuildCache(), qngg.WithLeakCheck())
		require.NoError(t, err)
		got2, err := rt2.EvalAs[int](ctx, `21 * 2`)
		require.NoError(t, err)
		assert.Equal(t, 42, got2)
		require.NoError(t, rt2.Close())

		assert.Equal(t, int64(1), cc.hits.Load(), "second runtime should deserialize qjs.wasm from MemoryCache")
	})

	t.Run("DirCache", func(t *testing.T) {
		var opts []qngg.DirCacheOption
		if runtime.GOOS == "windows" {
			key := make([]byte, 32)
			for i := range key {
				key[i] = byte(i + 1)
			}

			opts = append(opts, qngg.WithHMACKey(key))
		}

		dc, err := qngg.NewDirCache(t.TempDir(), opts...)
		require.NoError(t, err)

		cc := &countingCache{inner: dc}

		rt1, err := qngg.New(qngg.WithCache(cc), qngg.WithDisableBuildCache(), qngg.WithLeakCheck())
		require.NoError(t, err)
		require.NoError(t, rt1.Close())
		assert.Equal(t, int64(1), cc.puts.Load())

		rt2, err := qngg.New(qngg.WithCache(cc), qngg.WithDisableBuildCache(), qngg.WithLeakCheck())
		require.NoError(t, err)
		got, err := rt2.EvalAs[int](ctx, `1 + 2`)
		require.NoError(t, err)
		assert.Equal(t, 3, got)
		require.NoError(t, rt2.Close())
		assert.Equal(t, int64(1), cc.hits.Load(), "second runtime should hit DirCache")
	})
}
