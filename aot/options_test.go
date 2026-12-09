package aot_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type hitCounterCache struct {
	inner qngg.Cache
	hits  atomic.Int64
	puts  atomic.Int64
}

func (c *hitCounterCache) Get(key qngg.CacheKey) ([]byte, bool) {
	b, ok := c.inner.Get(key)
	if ok {
		c.hits.Add(1)
	}

	return b, ok
}

func (c *hitCounterCache) Put(key qngg.CacheKey, artifact []byte) {
	c.puts.Add(1)
	c.inner.Put(key, artifact)
}

func TestWithAOTOptionAndPoolSnapshotReset(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	cache := &hitCounterCache{inner: qngg.NewMemoryCache()}

	const hotScript = `
		function compute(n) {
			let s = 0;
			for (let i = 0; i < n; i++) s += (i * 3) ^ (i >> 1);
			return s;
		}
		let total = 0;
		for (let r = 0; r < 25; r++) total += compute(100);
		total;
	`

	// First runtime compiles hot function and populates shared cache; rt.Close cleans up AOT automatically.
	rt1, err := qngg.New(
		qngg.WithCache(cache),
		qngg.WithLeakCheck(),
		aot.WithAOT(aot.WithThreshold(5), aot.WithSyncSpeculate()),
	)
	require.NoError(t, err)

	want, err := rt1.EvalAs[int64](ctx, hotScript)
	require.NoError(t, err)
	assert.Positive(t, cache.puts.Load(), "WithAOT should compile and cache hot function")
	require.NoError(t, rt1.Close())

	// Second runtime with the same WithCache hits cached AOT native code automatically.
	hitsBefore := cache.hits.Load()

	rt2, err := qngg.New(
		qngg.WithCache(cache),
		qngg.WithLeakCheck(),
		aot.WithAOT(aot.WithThreshold(5)),
	)
	require.NoError(t, err)

	got, err := rt2.EvalAs[int64](ctx, hotScript)
	require.NoError(t, err)
	assert.Equal(t, want, got)
	assert.Greater(t, cache.hits.Load(), hitsBefore, "second runtime should hit shared AOT cache")
	require.NoError(t, rt2.Close())

	// Pool + WithSnapshotReset + WithAOT works concurrently and recovers after interruption!
	base, err := qngg.New()
	require.NoError(t, err)
	v, err := base.Eval(ctx, `globalThis.scale = 2;`)
	require.NoError(t, err)
	v.Free()
	snap, err := base.Snapshot()
	require.NoError(t, err)
	require.NoError(t, base.Close())

	pool, err := qngg.NewPool(4,
		qngg.WithRuntimeOptions(
			qngg.WithSnapshot(snap),
			qngg.WithCache(cache),
			qngg.WithLeakCheck(),
			aot.WithAOT(
				aot.WithThreshold(4),
				aot.WithDisableRegExpJIT(),
				aot.WithDisableSpeculate(),
			),
		),
		qngg.WithSnapshotReset(),
		qngg.WithMaxActive(4),
	)
	require.NoError(t, err)
	defer func() { assert.NoError(t, pool.Close()) }()

	// Trigger an interruption on one worker to ensure Restore cleanly re-attaches AOT.
	tctx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	err = pool.Do(tctx, func(c context.Context, rt *qngg.Runtime) error {
		_, evalErr := rt.Eval(c, `for (;;) {}`)

		return evalErr
	})
	require.ErrorIs(t, err, qngg.ErrInterrupted)

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			res, doErr := pool.DoAs[int64](ctx, func(c context.Context, rt *qngg.Runtime) (int64, error) {
				return rt.EvalAs[int64](c, `
					function mul(x) { return x * scale; }
					let s = 0;
					for (let i = 1; i <= 20; i++) s += mul(i);
					s;
				`)
			})
			require.NoError(t, doErr)
			assert.Equal(t, int64(420), res)
		})
	}
	wg.Wait()
}

func TestWithFastMathOption(t *testing.T) {
	t.Parallel()

	var cfg aot.TieredConfig
	aot.WithFastMath()(&cfg)
	assert.True(t, cfg.FastMath)

	rt, err := qngg.New(
		qngg.WithLeakCheck(),
		aot.WithAOT(aot.WithThreshold(5), aot.WithFastMath()),
	)
	require.NoError(t, err)
	defer func() { assert.NoError(t, rt.Close()) }()

	got, err := rt.EvalAs[float64](context.Background(), `
		function f(x) { return Math.sin(x) + Math.cos(x); }
		let s = 0;
		for (let i = 0; i < 10; i++) s += f(i * 0.1);
		s;
	`)
	require.NoError(t, err)
	assert.Greater(t, got, 10.0)
}
