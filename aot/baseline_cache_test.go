package aot

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot/internal/baseline"
	"github.com/ironpark/qngg/aot/internal/qjsbc"
	"github.com/ironpark/qngg/aot/internal/rtabi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type memBaselineCache struct {
	mu   sync.RWMutex
	m    map[CacheKey][]byte
	errs []error
}

func newMemBaselineCache() *memBaselineCache {
	return &memBaselineCache{m: make(map[CacheKey][]byte)}
}

func (c *memBaselineCache) Get(key CacheKey) ([]byte, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	v, ok := c.m[key]

	return v, ok
}

func (c *memBaselineCache) Put(key CacheKey, artifact []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()

	cp := make([]byte, len(artifact))
	copy(cp, artifact)
	c.m[key] = cp
}

func (c *memBaselineCache) reportCacheError(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.errs = append(c.errs, err)
}

func (c *memBaselineCache) takeErrors() []error {
	c.mu.Lock()
	defer c.mu.Unlock()

	out := c.errs
	c.errs = nil

	return out
}

func (c *memBaselineCache) len() int {
	c.mu.RLock()
	defer c.mu.RUnlock()

	return len(c.m)
}

func TestBaselineCacheHitMissAndParity(t *testing.T) {
	ctx := context.Background()

	const script = `
		function makeObj(x) { return { a: x, b: x * 2 }; }
		function work(n) {
			let s = 0;
			const arr = new Float64Array(8);
			for (let i = 0; i < n; i++) {
				const o = makeObj(i);
				arr[i & 7] = o.a + o.b;
				s += arr[i & 7];
			}
			return s;
		}
		function* gen() { yield 1; }
		work(100) + gen().next().value;
	`

	rec, dirCache := newCacheTestCache(t, WithHMACKey(cacheTestHMACKey))

	// First run: cache miss -> compiles, verifies ABI, writes authenticated artifact.
	rt1, err := qngg.New()
	require.NoError(t, err)
	defer rt1.Close()

	v1, b1, err := EvalBaseline(ctx, rt1, script, BaselineConfig{Filename: "cache.js", Cache: dirCache})
	require.NoError(t, err)
	defer b1.Close()

	want := v1.Int64()
	v1.Free()

	st1 := b1.Stats()
	assert.False(t, st1.CacheHit)
	assert.GreaterOrEqual(t, st1.CompiledFunctions, 3)
	assert.Equal(t, 1, st1.SkippedFunctions)
	assert.Positive(t, st1.ICSites)
	assert.Empty(t, rec.take())

	// Second run in a fresh runtime: cache hit -> skips decode, baseline.Compile, and Cranelift!
	rt2, err := qngg.New()
	require.NoError(t, err)
	defer rt2.Close()

	v2, b2, err := EvalBaseline(ctx, rt2, script, BaselineConfig{Filename: "cache.js", Cache: dirCache})
	require.NoError(t, err)
	defer b2.Close()

	got2 := v2.Int64()
	v2.Free()

	assert.Equal(t, want, got2)
	assert.Equal(t, st1.CompiledFunctions, b2.Stats().CompiledFunctions)
	assert.Equal(t, st1.SkippedFunctions, b2.Stats().SkippedFunctions)
	assert.Equal(t, st1.ICSites, b2.Stats().ICSites)
	assert.Equal(t, b1.Skipped(), b2.Skipped())
	assert.True(t, b2.Stats().CacheHit)
	assert.Empty(t, rec.take())

	// Verify CacheDir convenience field on Unix platforms.
	if !requireCacheHMAC {
		cacheDir := filepath.Join(t.TempDir(), "baseline-dir")

		rt3, err := qngg.New()
		require.NoError(t, err)
		defer rt3.Close()

		v3, b3, err := EvalBaseline(ctx, rt3, script, BaselineConfig{Filename: "cache.js", CacheDir: cacheDir})
		require.NoError(t, err)
		defer b3.Close()
		assert.Equal(t, want, v3.Int64())
		v3.Free()
		assert.False(t, b3.Stats().CacheHit)

		rt4, err := qngg.New()
		require.NoError(t, err)
		defer rt4.Close()

		v4, b4, err := EvalBaseline(ctx, rt4, script, BaselineConfig{Filename: "cache.js", CacheDir: cacheDir})
		require.NoError(t, err)
		defer b4.Close()
		assert.Equal(t, want, v4.Int64())
		v4.Free()
		assert.True(t, b4.Stats().CacheHit)
	}
}

func TestTieredCacheHitAcrossRuntimes(t *testing.T) {
	ctx := context.Background()

	const script = `
		function f1(x) { return x * 3 + 1; }
		function f2(n) {
			let s = 0;
			for (let i = 0; i < n; i++) s += f1(i);
			return s;
		}
		let total = 0;
		for (let k = 0; k < 12; k++) total += f2(12);
		total;
	`

	rec, dirCache := newCacheTestCache(t)

	// Runtime 1: cold miss -> tiers up and populates cache.
	rt1, err := qngg.New()
	require.NoError(t, err)
	defer rt1.Close()

	ctrl1, err := EnableTierUp(rt1, TieredConfig{Threshold: 5, Cache: dirCache})
	require.NoError(t, err)
	defer ctrl1.Close()

	want, err := rt1.EvalAs[int64](ctx, script, qngg.WithFilename("tiered_cache.js"))
	require.NoError(t, err)

	st1 := ctrl1.Stats()
	assert.GreaterOrEqual(t, st1.CompiledFunctions, 2)
	assert.Equal(t, 0, st1.CacheHits)
	assert.Empty(t, rec.take())

	// Runtime 2: same script -> hot tier-ups are served from cache!
	rt2, err := qngg.New()
	require.NoError(t, err)
	defer rt2.Close()

	ctrl2, err := EnableTierUp(rt2, TieredConfig{Threshold: 5, Cache: dirCache})
	require.NoError(t, err)
	defer ctrl2.Close()

	got, err := rt2.EvalAs[int64](ctx, script, qngg.WithFilename("tiered_cache.js"))
	require.NoError(t, err)
	assert.Equal(t, want, got)

	st2 := ctrl2.Stats()
	assert.Equal(t, st1.CompiledFunctions, st2.CompiledFunctions)
	assert.Equal(t, st1.TierUpEvents, st2.CacheHits)
	assert.Empty(t, rec.take())
}

func TestBaselineCacheKeyInvalidationDimensions(t *testing.T) {
	base := baselineKeyParams{
		abiVersion:    1,
		abiFieldCount: 82,
		abiHash:       0x123456789abcdef0,
		engineProfile: "qngg-epoch=false;mem_move=false;stack=2097152;bulk-memory;tail-call",
		compilerVer:   baseline.CompilerVersion,
		manifestHash:  baseline.RuntimeManifestHash(),
		detached:      false,
		opt: baseline.Options{
			EnableArrayFastPath: true,
			EnableICFastPath:    true,
		},
		limits:  CompileLimits{},
		bcBytes: []byte{1, 2, 3, 4},
	}

	baseKey := baselineCacheKey(&base)

	// Identical params produce identical keys.
	assert.Equal(t, baseKey, baselineCacheKey(&base))

	mutate := func(name string, fn func(p *baselineKeyParams)) {
		t.Run(name, func(t *testing.T) {
			cp := base
			fn(&cp)
			assert.NotEqual(t, baseKey, baselineCacheKey(&cp), "dimension %s must invalidate cache key", name)
		})
	}

	mutate("abiVersion", func(p *baselineKeyParams) { p.abiVersion++ })
	mutate("abiFieldCount", func(p *baselineKeyParams) { p.abiFieldCount++ })
	mutate("abiHash", func(p *baselineKeyParams) { p.abiHash ^= 1 })
	mutate("engineProfile", func(p *baselineKeyParams) {
		p.engineProfile = "qngg-epoch=true;mem_move=false;stack=2097152;bulk-memory;tail-call"
	})
	mutate("compilerVer", func(p *baselineKeyParams) { p.compilerVer += "-next" })
	mutate("manifestHash", func(p *baselineKeyParams) { p.manifestHash[0] ^= 0xff })
	mutate("detached", func(p *baselineKeyParams) { p.detached = true })
	mutate("DisableInterrupts", func(p *baselineKeyParams) { p.opt.DisableInterrupts = true })
	mutate("DisableStackCheck", func(p *baselineKeyParams) { p.opt.DisableStackCheck = true })
	mutate("EnableArrayFastPath", func(p *baselineKeyParams) { p.opt.EnableArrayFastPath = false })
	mutate("EnableICFastPath", func(p *baselineKeyParams) { p.opt.EnableICFastPath = false })
	mutate("EnableSpeculate", func(p *baselineKeyParams) { p.opt.EnableSpeculate = true })
	mutate("SkipPreorder", func(p *baselineKeyParams) { p.opt.SkipPreorder = map[int]bool{1: true} })
	mutate("limits", func(p *baselineKeyParams) { p.limits.MaxFunctions = 10 })
	mutate("bcBytes", func(p *baselineKeyParams) { p.bcBytes = []byte{1, 2, 3, 5} })

	// SkipPreorder map containing false entries hashes identically to empty map.
	withFalse := base
	withFalse.opt.SkipPreorder = map[int]bool{2: false}
	assert.Equal(t, baseKey, baselineCacheKey(&withFalse))

	// End-to-end invalidation across engine StrictInterruption and BaselineConfig flags.
	ctx := context.Background()
	cache := newMemBaselineCache()

	const src = `function sq(x) { return x * x; } sq(9);`

	run := func(strictInt bool, cfg BaselineConfig) bool {
		mode := qngg.InterruptDefault
		if strictInt {
			mode = qngg.InterruptStrict
		}

		rt, err := qngg.New(qngg.WithInterruption(mode))
		require.NoError(t, err)
		defer rt.Close()

		cfg.Cache = cache

		v, b, err := EvalBaseline(ctx, rt, src, cfg)
		require.NoError(t, err)
		defer b.Close()
		assert.Equal(t, int64(81), v.Int64())
		v.Free()

		return b.Stats().CacheHit
	}

	assert.False(t, run(false, BaselineConfig{}))
	assert.True(t, run(false, BaselineConfig{}))
	assert.False(t, run(true, BaselineConfig{}), "StrictInterruption=true uses different Wasmtime engine")
	assert.True(t, run(true, BaselineConfig{}))
	assert.False(t, run(false, BaselineConfig{DisableInterrupts: true}))
	assert.True(t, run(false, BaselineConfig{DisableInterrupts: true}))
	assert.False(t, run(false, BaselineConfig{DisableStackCheck: true}))
	assert.True(t, run(false, BaselineConfig{DisableStackCheck: true}))
	assert.Equal(t, 4, cache.len())
}

func TestBaselineCacheCorruptionAndABIMismatchRecovery(t *testing.T) {
	ctx := context.Background()

	const src = `function add(a, b) { return a + b; } add(19, 23);`

	// 1. Seed a memory cache to discover the exact cache key for src.
	cache := newMemBaselineCache()

	rt, err := qngg.New()
	require.NoError(t, err)
	defer rt.Close()

	v, b, err := EvalBaseline(ctx, rt, src, BaselineConfig{Filename: "corrupt.js", Cache: cache})
	require.NoError(t, err)
	assert.Equal(t, int64(42), v.Int64())
	v.Free()
	require.NoError(t, b.Close())
	require.Equal(t, 1, cache.len())

	var key CacheKey
	for k := range cache.m {
		key = k
	}

	goodArtifact := append([]byte(nil), cache.m[key]...)

	// Build a tampered artifact with valid magic + metadata but wrong export name
	// so post-deserialization checkBaselineModuleABI rejects it.
	goodMeta, goodNative, err := decodeBaselineArtifact(goodArtifact)
	require.NoError(t, err)

	wrongExportMeta := goodMeta
	wrongExportMeta.Funcs = append([]baseline.CompiledFunc(nil), goodMeta.Funcs...)
	wrongExportMeta.Funcs[0].ExportName = "wrong_export_name"

	badCases := map[string][]byte{
		"bad_magic":        []byte("NOPE12345"),
		"truncated_header": []byte(baselineArtifactMagic),
		"unknown_flags":    []byte("QBL1\x80\x00\x00\x00\x00"),
		"corrupt_native":   encodeBaselineArtifact(&goodMeta, []byte("not-valid-wasmtime-cwasm")),
		"abi_mismatch":     encodeBaselineArtifact(&wrongExportMeta, goodNative),
	}

	for name, badBytes := range badCases {
		t.Run(name, func(t *testing.T) {
			cache.Put(key, badBytes)
			_ = cache.takeErrors()

			v2, b2, err := EvalBaseline(ctx, rt, src, BaselineConfig{Filename: "corrupt.js", Cache: cache})
			require.NoError(t, err)
			defer b2.Close()

			assert.Equal(t, int64(42), v2.Int64())
			v2.Free()

			// Corrupt entry must fall back to fresh compile, report errCacheArtifact,
			// and heal the cache entry for subsequent runs.
			assert.False(t, b2.Stats().CacheHit)
			errs := cache.takeErrors()
			require.NotEmpty(t, errs)
			assert.ErrorIs(t, errs[0], errCacheArtifact)

			v3, b3, err := EvalBaseline(ctx, rt, src, BaselineConfig{Filename: "corrupt.js", Cache: cache})
			require.NoError(t, err)
			defer b3.Close()
			assert.Equal(t, int64(42), v3.Int64())
			v3.Free()
			assert.True(t, b3.Stats().CacheHit)
			assert.Empty(t, cache.takeErrors())
		})
	}
}

func TestBaselineCacheConcurrency(t *testing.T) {
	ctx := context.Background()

	const script = `
		function fib(n) { return n < 2 ? n : fib(n - 1) + fib(n - 2); }
		fib(15);
	`

	rec, dirCache := newCacheTestCache(t, WithHMACKey(cacheTestHMACKey))

	const workers = 6

	var wg sync.WaitGroup

	errs := make(chan error, workers)

	for range workers {
		wg.Go(func() {
			rt, err := qngg.New()
			if err != nil {
				errs <- err

				return
			}
			defer rt.Close()

			for range 2 {
				v, b, err := EvalBaseline(ctx, rt, script, BaselineConfig{Filename: "conc.js", Cache: dirCache})
				if err != nil {
					errs <- err

					return
				}

				got := v.Int64()
				v.Free()
				_ = b.Close()

				if got != 610 {
					errs <- assert.AnError

					return
				}
			}
		})
	}

	wg.Wait()
	close(errs)

	for err := range errs {
		require.NoError(t, err)
	}

	assert.Empty(t, rec.take())
}

// BenchmarkBaselineCacheHitVsCold compares full Baseline AOT compilation +
// evaluation of Octane richards.js against deserializing the cached native
// artifact from DirCache.
func BenchmarkBaselineCacheHitVsCold(b *testing.B) {
	baseBytes, err := os.ReadFile(filepath.Join("..", "benchmarks", "octane", "base.js"))
	if err != nil {
		b.Fatal(err)
	}

	richardsBytes, err := os.ReadFile(filepath.Join("..", "benchmarks", "octane", "richards.js"))
	if err != nil {
		b.Fatal(err)
	}

	src := string(baseBytes) + "\n" + string(richardsBytes)
	ctx := context.Background()

	b.Run("ColdCompile", func(b *testing.B) {
		for range b.N {
			rt, err := qngg.New()
			if err != nil {
				b.Fatal(err)
			}

			v, binding, err := EvalBaseline(ctx, rt, src, BaselineConfig{Filename: "richards.js", NonStrict: true})
			if err != nil {
				rt.Close()
				b.Fatal(err)
			}

			v.Free()
			_ = binding.Close()
			_ = rt.Close()
		}
	})

	b.Run("WarmDirCache", func(b *testing.B) {
		cache, err := NewDirCache(filepath.Join(b.TempDir(), "cache"), cacheTestBaseOpts()...)
		if err != nil {
			b.Fatal(err)
		}

		// Prime the cache once before timing.
		rtWarm, err := qngg.New()
		if err != nil {
			b.Fatal(err)
		}

		v, binding, err := EvalBaseline(ctx, rtWarm, src, BaselineConfig{Filename: "richards.js", NonStrict: true,
			Cache: cache,
		})
		if err != nil {
			rtWarm.Close()
			b.Fatal(err)
		}

		v.Free()
		_ = binding.Close()
		_ = rtWarm.Close()

		b.ResetTimer()

		for range b.N {
			rt, err := qngg.New()
			if err != nil {
				b.Fatal(err)
			}

			v, binding, err := EvalBaseline(ctx, rt, src, BaselineConfig{Filename: "richards.js", NonStrict: true,
				Cache: cache,
			})
			if err != nil {
				rt.Close()
				b.Fatal(err)
			}

			if !binding.Stats().CacheHit {
				b.Fatal("expected cache hit")
			}

			v.Free()
			_ = binding.Close()
			_ = rt.Close()
		}
	})
}

func TestRuntimeWithCacheInheritedByAOT(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	sharedCache := qngg.NewMemoryCache()

	// 1. EvalBaseline automatically inherits qngg.WithCache(sharedCache).
	const baseSrc = `function fib(n) { return n <= 1 ? n : fib(n - 1) + fib(n - 2); } fib(12);`

	rt1, err := qngg.New(qngg.WithCache(sharedCache), qngg.WithLeakCheck())
	require.NoError(t, err)
	v1, b1, err := EvalBaseline(ctx, rt1, baseSrc)
	require.NoError(t, err)
	assert.Equal(t, int64(144), v1.Int64())
	assert.False(t, b1.Stats().CacheHit)
	v1.Free()
	require.NoError(t, b1.Close())
	require.NoError(t, rt1.Close())

	rt2, err := qngg.New(qngg.WithCache(sharedCache), qngg.WithLeakCheck())
	require.NoError(t, err)
	v2, b2, err := EvalBaseline(ctx, rt2, baseSrc)
	require.NoError(t, err)
	assert.Equal(t, int64(144), v2.Int64())
	assert.True(t, b2.Stats().CacheHit, "EvalBaseline should inherit runtime's WithCache")
	v2.Free()
	require.NoError(t, b2.Close())
	require.NoError(t, rt2.Close())

	// 2. EnableTierUp automatically inherits qngg.WithCache(sharedCache).
	const tierSrc = `function hotAdd(a, b) { return a + b; } let s = 0; for (let i = 0; i < 40; i++) s += hotAdd(i, 1); s;`

	rt3, err := qngg.New(qngg.WithCache(sharedCache), qngg.WithLeakCheck())
	require.NoError(t, err)
	ctrl3, err := EnableTierUp(rt3, TieredConfig{Threshold: 5})
	require.NoError(t, err)
	got3, err := rt3.EvalAs[int64](ctx, tierSrc)
	require.NoError(t, err)
	assert.Equal(t, int64(820), got3)
	assert.GreaterOrEqual(t, ctrl3.Stats().CompiledFunctions, 1)
	require.NoError(t, ctrl3.Close())
	require.NoError(t, rt3.Close())

	rt4, err := qngg.New(qngg.WithCache(sharedCache), qngg.WithLeakCheck())
	require.NoError(t, err)
	ctrl4, err := EnableTierUp(rt4, TieredConfig{Threshold: 5})
	require.NoError(t, err)
	got4, err := rt4.EvalAs[int64](ctx, tierSrc)
	require.NoError(t, err)
	assert.Equal(t, int64(820), got4)
	assert.GreaterOrEqual(t, ctrl4.Stats().CacheHits, 1, "EnableTierUp should inherit runtime's WithCache")
	require.NoError(t, ctrl4.Close())
	require.NoError(t, rt4.Close())

	// 3. Tier 2 Compile/Load automatically inherits qngg.WithCache(sharedCache).
	const t2Src = `function mulAdd(a, b, c) { return a * b + c; }`

	rt5, err := qngg.New(qngg.WithCache(sharedCache), qngg.WithLeakCheck())
	require.NoError(t, err)
	mod5, err := Compile(rt5, "m.js", t2Src, Config{})
	require.NoError(t, err)
	assert.False(t, mod5.CacheHit())
	require.NoError(t, mod5.Close())
	require.NoError(t, rt5.Close())

	rt6, err := qngg.New(qngg.WithCache(sharedCache), qngg.WithLeakCheck())
	require.NoError(t, err)
	mod6, err := Compile(rt6, "m.js", t2Src, Config{})
	require.NoError(t, err)
	assert.True(t, mod6.CacheHit(), "Tier 2 Compile should inherit runtime's WithCache")
	require.NoError(t, mod6.Close())
	require.NoError(t, rt6.Close())
}

// TestCompilerVersionMatchesCodegenFingerprint guards persistent native-code
// caches against silent staleness: if baseline Wasm emission changes across
// representative kernels (loopver/specI32, arrays, IC, instanceof, literals,
// typeof/string-eq, closures), this test fails until baseline.CompilerVersion
// is bumped alongside the recorded digest.
func TestCompilerVersionMatchesCodegenFingerprint(t *testing.T) {
	t.Parallel()

	const corpus = `
function Pair(a, b) { this.a = a; this.b = b; }
function kernelArithAndLoop(arr, w, n) {
	let acc = 0;
	for (let i = 0; i < n; i++) {
		const xl = arr[i] & 0x3fff;
		const wl = w[i] & 0x3fff;
		acc = (acc + xl * wl) | 0;
	}
	return acc;
}
function kernelObjectsAndChecks(x, s) {
	const lit = { left: x, right: s.length };
	const isP = x instanceof Pair;
	const isStr = typeof s === "string" && s === "ok";
	return (isP ? lit.left.a : lit.right) + (isStr ? 1 : 0);
}
function kernelClosure(base) {
	return function(v) { return base + v; };
}
function kernelManyCaptured(a) {
	let c0 = a + 0, c1 = a + 1, c2 = a + 2, c3 = a + 3, c4 = a + 4, c5 = a + 5, c6 = a + 6, c7 = a + 7, c8 = a + 8,
		c9 = a + 9, c10 = a + 10, c11 = a + 11, c12 = a + 12, c13 = a + 13, c14 = a + 14, c15 = a + 15, c16 = a + 16;
	c0++;
	return function() { return c0 + c1 + c2 + c3 + c4 + c5 + c6 + c7 + c8 + c9 + c10 + c11 + c12 + c13 + c14 + c15 + c16; };
}
`

	rt, err := qngg.New()
	require.NoError(t, err)
	defer func() { _ = rt.Close() }()

	prog, err := rt.Compile(corpus, qngg.WithFilename("fingerprint.js"))
	require.NoError(t, err)

	file, err := qjsbc.Decode(prog.Bytes(), qjsbc.Limits{})
	require.NoError(t, err)

	out, err := baseline.Compile(file, rtabi.DefaultABI(), baseline.Options{
		EnableArrayFastPath: true,
		EnableICFastPath:    true,
		EnableSpeculate:     true,
	})
	require.NoError(t, err)
	require.NotEmpty(t, out.Wasm)

	sum := sha256.Sum256(out.Wasm)
	gotDigest := hex.EncodeToString(sum[:])

	// Pair baseline.CompilerVersion with the deterministic SHA-256 of emitted Wasm.
	const (
		wantVersion = "baseline-v2.16"
		wantDigest  = "23ca1341ea31bcac7a6fd3a9f61e8b5c22348280ceb1c2a96a52010670afdad6"
	)

	assert.Equal(t, wantVersion, baseline.CompilerVersion,
		"baseline.CompilerVersion changed; update wantVersion and wantDigest together")
	assert.Equal(t, wantDigest, gotDigest,
		"baseline Wasm codegen changed without bumping baseline.CompilerVersion (%s); bump CompilerVersion and update wantDigest to %s",
		baseline.CompilerVersion, gotDigest)
}
