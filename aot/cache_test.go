package aot

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/ironpark/qngg/aot/internal/wasmgen"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
	"github.com/stretchr/testify/require"
)

// cacheTestRecorder collects the errors a DirCache reports.
type cacheTestRecorder struct {
	mu   sync.Mutex
	errs []error
}

func (r *cacheTestRecorder) handle(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.errs = append(r.errs, err)
}

// take returns and clears the recorded errors.
func (r *cacheTestRecorder) take() []error {
	r.mu.Lock()
	defer r.mu.Unlock()

	errs := r.errs
	r.errs = nil

	return errs
}

// requireReported asserts that the recorded errors (which it clears) contain
// one matching every target.
func (r *cacheTestRecorder) requireReported(t testing.TB, targets ...error) {
	t.Helper()

	errs := r.take()
	for _, target := range targets {
		found := false

		for _, err := range errs {
			if errors.Is(err, target) {
				found = true

				break
			}
		}

		require.True(t, found, "no reported error matches %v; got %v", target, errs)
	}
}

var cacheTestHMACKey = bytes.Repeat([]byte{0x5a}, 32)

// cacheTestBaseOpts returns the options every DirCache needs on this
// platform: an HMAC key where one is mandatory, nothing otherwise.
func cacheTestBaseOpts() []DirCacheOption {
	if requireCacheHMAC {
		return []DirCacheOption{WithHMACKey(cacheTestHMACKey)}
	}

	return nil
}

// newCacheTestCache creates a DirCache in a fresh, not yet existing
// directory under t.TempDir. Later options override cacheTestBaseOpts.
func newCacheTestCache(t testing.TB, opts ...DirCacheOption) (*cacheTestRecorder, *dirCache) {
	t.Helper()

	rec := &cacheTestRecorder{}
	opts = append(append(cacheTestBaseOpts(), opts...), WithCacheErrorHandler(rec.handle))

	c, err := NewDirCache(filepath.Join(t.TempDir(), "cache"), opts...)
	require.NoError(t, err)

	return rec, c.(*dirCache)
}

// cacheTestLoad runs loadModule, checks it succeeded, closes the module and returns
// whether it was a cache hit.
func cacheTestLoad(t testing.TB, cache Cache, w cacheTestWAT, m *wasmgen.Manifest) bool {
	t.Helper()

	mod, hit, err := loadModule(cacheTestEngine(t), cache, cacheTestProfile, w.wasm(t), m)
	require.NoError(t, err)
	require.NotNil(t, mod)
	require.NoError(t, checkModuleABI(mod, m))
	mod.Close()

	return hit
}

// cacheTestWarm loads w twice and checks that the second load is a hit.
func cacheTestWarm(t testing.TB, rec *cacheTestRecorder, cache Cache, w cacheTestWAT, m *wasmgen.Manifest) {
	t.Helper()

	cacheTestLoad(t, cache, w, m)
	require.True(t, cacheTestLoad(t, cache, w, m), "second load must be a cache hit")
	require.Empty(t, rec.take())
}

func cacheTestKeyA(t testing.TB) CacheKey {
	t.Helper()

	return cacheKeyFor(cacheTestModuleA().wasm(t), cacheTestProfile, cacheTestManifestA())
}

func TestCacheNewDirCacheOptions(t *testing.T) {
	base := cacheTestBaseOpts()
	dir := filepath.Join(t.TempDir(), "a", "b", "cache")

	c, err := NewDirCache(dir, base...)
	require.NoError(t, err)

	fi, err := os.Stat(dir)
	require.NoError(t, err)
	require.True(t, fi.IsDir())
	require.Equal(t, dir, c.(*dirCache).dir)

	_, err = NewDirCache("", base...)
	require.Error(t, err)

	// A key that is set must be long enough; nil is not "no key".
	_, err = NewDirCache(dir, WithHMACKey(nil))
	require.Error(t, err)
	_, err = NewDirCache(dir, WithHMACKey(make([]byte, 31)))
	require.Error(t, err)
	_, err = NewDirCache(dir, WithHMACKey(make([]byte, 32)))
	require.NoError(t, err)

	// Without a key only platforms that can check file ownership work.
	_, err = NewDirCache(dir)
	if requireCacheHMAC {
		require.Error(t, err)
	} else {
		require.NoError(t, err)
	}

	// A nil option or handler is harmless.
	c, err = NewDirCache(dir, append(base, nil, WithCacheErrorHandler(nil))...)
	require.NoError(t, err)
	c.Put(CacheKey{}, nil) // fails (empty artifact) without a handler to report to
	_, ok := c.Get(CacheKey{1})
	require.False(t, ok)
}

func TestCacheUnusableDirIsReported(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))

	for name, dir := range map[string]string{
		"dir is a file":    file,
		"dir under a file": filepath.Join(file, "cache"),
	} {
		t.Run(name, func(t *testing.T) {
			rec := &cacheTestRecorder{}

			// Construction succeeds; the problem goes to the handler.
			c, err := NewDirCache(dir, append(cacheTestBaseOpts(), WithCacheErrorHandler(rec.handle))...)
			require.NoError(t, err)
			require.NotEmpty(t, rec.take())

			// Compilation is unaffected; the failed Put is reported.
			require.False(t, cacheTestLoad(t, c, cacheTestModuleA(), cacheTestManifestA()))
			require.NotEmpty(t, rec.take())
			require.False(t, cacheTestLoad(t, c, cacheTestModuleA(), cacheTestManifestA()))
		})
	}
}

func TestCacheWithHMACKeyCopiesKey(t *testing.T) {
	key := bytes.Clone(cacheTestHMACKey)
	rec, c := newCacheTestCache(t, WithHMACKey(key))

	c.Put(CacheKey{1}, []byte("artifact"))
	key[0] ^= 0xff // must not affect the cache

	got, ok := c.Get(CacheKey{1})
	require.True(t, ok)
	require.Equal(t, []byte("artifact"), got)
	require.Empty(t, rec.take())
}

func TestCacheEnvelopeRoundTrip(t *testing.T) {
	for _, withKey := range []bool{false, true} {
		t.Run(map[bool]string{false: "plain", true: "hmac"}[withKey], func(t *testing.T) {
			if !withKey && requireCacheHMAC {
				t.Skip("keyless caches are not available on this platform")
			}

			var opts []DirCacheOption
			if withKey {
				opts = append(opts, WithHMACKey(cacheTestHMACKey))
			}

			rec, c := newCacheTestCache(t, opts...)
			key := CacheKey{0xab, 0xcd}
			artifact := []byte("native code artifact")

			c.Put(key, artifact)

			path := filepath.Join(c.dir, hex.EncodeToString(key[:])+".qaot")
			raw, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, "QAOT1", string(raw[:5]))
			require.Equal(t, key[:], raw[6:38])
			require.Equal(t, artifact, raw[70:])

			if withKey {
				require.Equal(t, byte(1), raw[5])
				require.Equal(t, c.mac(key, artifact), raw[38:70])
			} else {
				require.Equal(t, byte(0), raw[5])
				require.Equal(t, make([]byte, 32), raw[38:70])
			}

			got, ok := c.Get(key)
			require.True(t, ok)
			require.Equal(t, artifact, got)

			// A missing file is an ordinary miss and is not reported.
			_, ok = c.Get(CacheKey{1})
			require.False(t, ok)
			require.Empty(t, rec.take())

			// Empty artifacts are refused.
			c.Put(CacheKey{2}, nil)
			require.Len(t, rec.take(), 1)
		})
	}
}

func TestCacheLoadModuleHit(t *testing.T) {
	eng := cacheTestEngine(t)
	rec, cache := newCacheTestCache(t)
	wasm := cacheTestModuleA().wasm(t)

	mod, hit, err := loadModule(eng, cache, cacheTestProfile, wasm, cacheTestManifestA())
	require.NoError(t, err)
	require.False(t, hit)
	mod.Close()

	mod, hit, err = loadModule(eng, cache, cacheTestProfile, wasm, cacheTestManifestA())
	require.NoError(t, err)
	require.True(t, hit)

	defer mod.Close()

	require.Empty(t, rec.take())

	// The deserialized module is runnable.
	store := wasmtime.NewStore(eng)
	defer store.Close()

	linker := wasmtime.NewLinker(eng)
	defer linker.Close()

	// Stand-ins for the two hosts the module imports.
	sub := wasmgen.Host{Name: "fmod", Sig: cacheTestManifestA().Imports[0].Sig, F2: func(a, b float64) float64 { return a - b }}
	zero := wasmgen.Host{Name: "to_int32_slow", Sig: cacheTestManifestA().Imports[1].Sig, I1: func(float64) int32 { return 0 }}
	require.NoError(t, defineHost(linker, &sub))
	require.NoError(t, defineHost(linker, &zero))

	store.SetEpochDeadline(1 << 40)

	inst, err := linker.Instantiate(store, mod)
	require.NoError(t, err)

	res, err := inst.GetFunc(store, "f0").Call(store, 1.5, 2.0)
	require.NoError(t, err)
	require.Equal(t, 3.5, res) //nolint:testifylint // exact: 1.5 + 2.0 has no rounding

	// A different profile is a different key.
	mod2, hit, err := loadModule(eng, cache, cacheTestProfile+"x", wasm, cacheTestManifestA())
	require.NoError(t, err)
	require.False(t, hit)
	mod2.Close()
}

func TestCacheLoadModuleWithoutCache(t *testing.T) {
	mod, hit, err := loadModule(cacheTestEngine(t), nil, cacheTestProfile, cacheTestModuleA().wasm(t), cacheTestManifestA())
	require.NoError(t, err)
	require.False(t, hit)
	mod.Close()
}

func TestCacheCopiedArtifactIsMiss(t *testing.T) {
	rec, cache := newCacheTestCache(t)
	cacheTestWarm(t, rec, cache, cacheTestModuleA(), cacheTestManifestA())
	cacheTestWarm(t, rec, cache, cacheTestModuleB(), cacheTestManifestB())

	// Replace A's file by a byte-for-byte copy of B's.
	keyB := cacheKeyFor(cacheTestModuleB().wasm(t), cacheTestProfile, cacheTestManifestB())
	b, err := os.ReadFile(cache.path(keyB))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(cache.path(cacheTestKeyA(t)), b, 0o600))

	require.False(t, cacheTestLoad(t, cache, cacheTestModuleA(), cacheTestManifestA()))
	rec.requireReported(t, errCacheEnvelope)

	// The recompiled artifact replaced the foreign one.
	require.True(t, cacheTestLoad(t, cache, cacheTestModuleA(), cacheTestManifestA()))
	require.Empty(t, rec.take())
}

func TestCacheABIMismatchedArtifactIsMiss(t *testing.T) {
	eng := cacheTestEngine(t)

	variants := cacheTestABIVariants()
	variants["module B"] = cacheTestModuleB()

	for name, w := range variants {
		t.Run(name, func(t *testing.T) {
			rec, cache := newCacheTestCache(t)
			cacheTestWarm(t, rec, cache, cacheTestModuleA(), cacheTestManifestA())

			// A correctly enveloped artifact under A's key that deserializes
			// fine but has a different ABI.
			foreign := cacheTestCompile(t, eng, w.wasm(t))
			artifact, err := foreign.Serialize()
			require.NoError(t, err)
			cache.Put(cacheTestKeyA(t), artifact)
			require.Empty(t, rec.take())

			require.False(t, cacheTestLoad(t, cache, cacheTestModuleA(), cacheTestManifestA()))
			rec.requireReported(t, errCacheArtifact, errABIMismatch)

			require.True(t, cacheTestLoad(t, cache, cacheTestModuleA(), cacheTestManifestA()))
			require.Empty(t, rec.take())
		})
	}
}

func TestCacheNonArtifactPayloadIsMiss(t *testing.T) {
	rec, cache := newCacheTestCache(t)

	// Raw Wasm instead of a serialized artifact: Wasmtime must refuse it.
	cache.Put(cacheTestKeyA(t), cacheTestModuleA().wasm(t))
	require.False(t, cacheTestLoad(t, cache, cacheTestModuleA(), cacheTestManifestA()))
	rec.requireReported(t, errCacheArtifact)

	require.True(t, cacheTestLoad(t, cache, cacheTestModuleA(), cacheTestManifestA()))
}

// cacheTestMutateFile rewrites path with f applied to its contents, keeping its mode.
func cacheTestMutateFile(t testing.TB, path string, f func([]byte) []byte) {
	t.Helper()

	b, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, f(bytes.Clone(b)), 0o600))
}

func TestCacheEnvelopeTamperingIsMiss(t *testing.T) {
	cases := map[string]struct {
		hmac   bool
		mutate func([]byte) []byte
		want   error
	}{
		"key field": {mutate: func(b []byte) []byte { b[6] ^= 1; return b }, want: errCacheEnvelope},
		"key field last byte": {
			mutate: func(b []byte) []byte { b[37] ^= 0x80; return b }, want: errCacheEnvelope,
		},
		"magic":            {mutate: func(b []byte) []byte { b[4] = '2'; return b }, want: errCacheEnvelope},
		"unknown flag":     {mutate: func(b []byte) []byte { b[5] |= 2; return b }, want: errCacheEnvelope},
		"tag without flag": {mutate: func(b []byte) []byte { b[40] = 1; return b }, want: errCacheEnvelope},
		"empty file":       {mutate: func([]byte) []byte { return nil }, want: errCacheEnvelope},
		"garbage": {
			mutate: func(b []byte) []byte { return bytes.Repeat([]byte{0xa5}, len(b)) }, want: errCacheEnvelope,
		},
		"truncated in header": {mutate: func(b []byte) []byte { return b[:30] }, want: errCacheEnvelope},
		"header only":         {mutate: func(b []byte) []byte { return b[:70] }, want: errCacheEnvelope},

		"hmac: flipped payload byte": {
			hmac: true, mutate: func(b []byte) []byte { b[len(b)/2] ^= 1; return b }, want: errCacheAuth,
		},
		"hmac: flipped last payload byte": {
			hmac: true, mutate: func(b []byte) []byte { b[len(b)-1] ^= 1; return b }, want: errCacheAuth,
		},
		"hmac: truncated payload": {
			hmac: true, mutate: func(b []byte) []byte { return b[:len(b)-100] }, want: errCacheAuth,
		},
		"hmac: appended byte": {
			hmac: true, mutate: func(b []byte) []byte { return append(b, 0) }, want: errCacheAuth,
		},
		"hmac: tag mismatch": {
			hmac: true, mutate: func(b []byte) []byte { b[69] ^= 1; return b }, want: errCacheAuth,
		},
		"hmac: tag stripped": {
			hmac: true, mutate: func(b []byte) []byte {
				b[5] = 0
				clear(b[38:70])

				return b
			}, want: errCacheAuth,
		},
		"hmac: key field": {
			hmac: true, mutate: func(b []byte) []byte { b[6] ^= 1; return b }, want: errCacheEnvelope,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if !tc.hmac && requireCacheHMAC {
				t.Skip("keyless caches are not available on this platform")
			}

			var opts []DirCacheOption
			if tc.hmac {
				opts = append(opts, WithHMACKey(cacheTestHMACKey))
			}

			rec, cache := newCacheTestCache(t, opts...)
			cacheTestWarm(t, rec, cache, cacheTestModuleA(), cacheTestManifestA())

			cacheTestMutateFile(t, cache.path(cacheTestKeyA(t)), tc.mutate)

			// Rejected by the cache itself: the bytes never reach Wasmtime.
			_, ok := cache.Get(cacheTestKeyA(t))
			require.False(t, ok)
			rec.requireReported(t, tc.want)

			require.False(t, cacheTestLoad(t, cache, cacheTestModuleA(), cacheTestManifestA()))
			rec.requireReported(t, tc.want)

			require.True(t, cacheTestLoad(t, cache, cacheTestModuleA(), cacheTestManifestA()), "recompiled artifact must be a hit")
			require.Empty(t, rec.take())
		})
	}
}

func TestCacheHMACKeyMismatch(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cache")

	newCache := func(opts ...DirCacheOption) (*cacheTestRecorder, Cache) {
		rec := &cacheTestRecorder{}

		c, err := NewDirCache(dir, append(opts, WithCacheErrorHandler(rec.handle))...)
		require.NoError(t, err)

		return rec, c
	}

	authRec, auth := newCache(WithHMACKey(cacheTestHMACKey))
	cacheTestWarm(t, authRec, auth, cacheTestModuleA(), cacheTestManifestA())

	// A cache with a different key refuses the artifact, and the one it
	// writes instead is refused by the first.
	otherRec, other := newCache(WithHMACKey(bytes.Repeat([]byte{1}, 64)))
	require.False(t, cacheTestLoad(t, other, cacheTestModuleA(), cacheTestManifestA()))
	otherRec.requireReported(t, errCacheAuth)
	require.False(t, cacheTestLoad(t, auth, cacheTestModuleA(), cacheTestManifestA()))
	authRec.requireReported(t, errCacheAuth)

	if requireCacheHMAC {
		return // keyless caches are not available on this platform
	}

	// A keyless cache relies on file ownership and accepts tagged files.
	plainRec, plain := newCache()
	require.True(t, cacheTestLoad(t, plain, cacheTestModuleA(), cacheTestManifestA()))
	require.Empty(t, plainRec.take())

	// An authenticating cache refuses the untagged artifact a keyless one writes.
	require.NoError(t, os.Remove(plain.(*dirCache).path(cacheTestKeyA(t))))
	require.False(t, cacheTestLoad(t, plain, cacheTestModuleA(), cacheTestManifestA()))
	require.Empty(t, plainRec.take())
	require.False(t, cacheTestLoad(t, auth, cacheTestModuleA(), cacheTestManifestA()))
	authRec.requireReported(t, errCacheAuth)
	require.True(t, cacheTestLoad(t, auth, cacheTestModuleA(), cacheTestManifestA()))
}

func TestCacheKeyForSeparatesInputs(t *testing.T) {
	wasm := cacheTestModuleA().wasm(t)
	base := cacheKeyFor(wasm, cacheTestProfile, cacheTestManifestA())
	require.Equal(t, base, cacheKeyFor(bytes.Clone(wasm), cacheTestProfile, cacheTestManifestA()), "deterministic")

	distinct := map[string]CacheKey{"base": base}
	add := func(name string, k CacheKey) {
		t.Helper()

		for other, ok := range distinct {
			require.NotEqual(t, ok, k, "%s collides with %s", name, other)
		}

		distinct[name] = k
	}

	add("profile", cacheKeyFor(wasm, cacheTestProfile+" ", cacheTestManifestA()))
	add("empty profile", cacheKeyFor(wasm, "", cacheTestManifestA()))
	add("wasm", cacheKeyFor(append(bytes.Clone(wasm), 0), cacheTestProfile, cacheTestManifestA()))

	m := cacheTestManifestA()
	m.Funcs[1].Index = 7
	add("func index", cacheKeyFor(wasm, cacheTestProfile, m))

	m = cacheTestManifestA()
	m.Funcs[0].Sig.Results = cacheTestVals(wasmgen.I32)
	add("func result", cacheKeyFor(wasm, cacheTestProfile, m))

	m = cacheTestManifestA()
	m.Funcs[0].Sig.Params = cacheTestVals(wasmgen.F64)
	m.Funcs[0].Sig.Results = cacheTestVals(wasmgen.F64, wasmgen.F64)
	add("param moved to result", cacheKeyFor(wasm, cacheTestProfile, m))

	m = cacheTestManifestA()
	m.Imports = m.Imports[:1]
	add("import dropped", cacheKeyFor(wasm, cacheTestProfile, m))

	m = cacheTestManifestA()
	m.Funcs = m.Funcs[:2]
	add("func dropped", cacheKeyFor(wasm, cacheTestProfile, m))

	// Shifting bytes across a field boundary changes the key.
	add("shift profile|wasm a", cacheKeyFor([]byte("bc"), "a", cacheTestManifestA()))
	add("shift profile|wasm b", cacheKeyFor([]byte("c"), "ab", cacheTestManifestA()))

	shift := func(a, b string) *wasmgen.Manifest {
		m := cacheTestManifestA()
		m.Imports[0].Name, m.Imports[1].Name = a, b

		return m
	}
	add("shift import names a", cacheKeyFor(wasm, cacheTestProfile, shift("ab", "c")))
	add("shift import names b", cacheKeyFor(wasm, cacheTestProfile, shift("a", "bc")))

	// Manual recomputation of the documented construction.
	mh := manifestHash(cacheTestManifestA())
	h := sha256.New()
	h.Write([]byte("qngg-aot-cache-v1"))

	for _, f := range [][]byte{
		[]byte(wasmtime.Version), []byte(runtime.GOOS), []byte(runtime.GOARCH), []byte(cacheTestProfile), mh[:], wasm,
	} {
		hashField(h, f)
	}

	require.Equal(t, base[:], h.Sum(nil))
}

func TestCacheConcurrentLoad(t *testing.T) {
	rec, cache := newCacheTestCache(t, WithHMACKey(cacheTestHMACKey))
	eng := cacheTestEngine(t)
	wasm := cacheTestModuleA().wasm(t)

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 3 {
				mod, _, err := loadModule(eng, cache, cacheTestProfile, wasm, cacheTestManifestA())
				if err != nil {
					t.Error(err)

					return
				}

				mod.Close()
			}
		})
	}

	wg.Wait()
	require.Empty(t, rec.take())
	require.True(t, cacheTestLoad(t, cache, cacheTestModuleA(), cacheTestManifestA()))
}

// cacheTestMapCache is a Cache that does not implement cacheErrorReporter.
type cacheTestMapCache struct {
	mu sync.Mutex
	m  map[CacheKey][]byte
}

func (c *cacheTestMapCache) Get(key CacheKey) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	b, ok := c.m[key]

	return b, ok
}

func (c *cacheTestMapCache) Put(key CacheKey, artifact []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.m[key] = artifact
}

func TestCacheCustomImplementation(t *testing.T) {
	c := &cacheTestMapCache{m: map[CacheKey][]byte{}}
	require.False(t, cacheTestLoad(t, c, cacheTestModuleA(), cacheTestManifestA()))
	require.True(t, cacheTestLoad(t, c, cacheTestModuleA(), cacheTestManifestA()))

	// A bad artifact from a custom cache is still a silent miss.
	c.m[cacheTestKeyA(t)] = []byte("not an artifact")
	require.False(t, cacheTestLoad(t, c, cacheTestModuleA(), cacheTestManifestA()))
	require.True(t, cacheTestLoad(t, c, cacheTestModuleA(), cacheTestManifestA()))
}

// defineHost defines a Go stand-in for a function generated code imports.
func defineHost(linker *wasmtime.Linker, h *wasmgen.Host) error {
	var fn func(*wasmtime.Caller, []wasmtime.ValRaw) *wasmtime.Trap

	switch {
	case h.F1 != nil:
		f := h.F1
		fn = func(_ *wasmtime.Caller, v []wasmtime.ValRaw) *wasmtime.Trap {
			v[0] = rawF64(f(rawToF64(v[0])))

			return nil
		}
	case h.F2 != nil:
		f := h.F2
		fn = func(_ *wasmtime.Caller, v []wasmtime.ValRaw) *wasmtime.Trap {
			v[0] = rawF64(f(rawToF64(v[0]), rawToF64(v[1])))

			return nil
		}
	case h.I1 != nil:
		f := h.I1
		fn = func(_ *wasmtime.Caller, v []wasmtime.ValRaw) *wasmtime.Trap {
			v[0] = wasmtime.ValRawI32(f(rawToF64(v[0])))

			return nil
		}
	default:
		return errors.New("host function has no implementation")
	}

	ty, err := hostFuncType(h.Sig)
	if err != nil {
		return err
	}

	if err := linker.FuncNewUnchecked(wasmgen.ImportModule, h.Name, ty, fn); err != nil {
		return fmt.Errorf("define host function: %w", err)
	}

	return nil
}

func hostFuncType(sig wasmgen.FuncSig) (*wasmtime.FuncType, error) {
	conv := func(ts []wasmgen.ValType) ([]*wasmtime.ValType, error) {
		out := make([]*wasmtime.ValType, len(ts))

		for i, t := range ts {
			k, ok := wasmValKind(t)
			if !ok {
				return nil, fmt.Errorf("unknown value type %d", t)
			}

			out[i] = wasmtime.NewValType(k)
		}

		return out, nil
	}

	params, err := conv(sig.Params)
	if err != nil {
		return nil, err
	}

	results, err := conv(sig.Results)
	if err != nil {
		return nil, err
	}

	return wasmtime.NewFuncType(params, results), nil
}
