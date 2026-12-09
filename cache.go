package qngg

import (
	"bytes"
	"container/list"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"runtime"
	"sync"

	"github.com/ironpark/qngg/internal/wasmcache"
)

// DefaultMemoryCacheEntries is the default entry cap used by NewMemoryCache
// when no limit is specified.
const DefaultMemoryCacheEntries = 256

// CacheKey identifies a compiled WebAssembly native-code artifact (either the
// embedded QuickJS module or an AOT-compiled script/function module).
type CacheKey [sha256.Size]byte

// Cache stores and retrieves serialized Wasmtime native-code artifacts across
// runtimes, Pool workers, or process restarts. The same Cache instance can be
// passed to qngg.WithCache (covering both qjs.wasm and any aot compilation on
// that runtime) as well as directly to aot.Config / aot.BaselineConfig /
// aot.TieredConfig.
//
// Security contract: the bytes Get returns are deserialized by Wasmtime into
// host machine code and executed without further verification of the code
// itself. A Cache is therefore a trust boundary equivalent to loading a shared
// library: only return bytes previously passed to Put by a trusted principal
// for the same key (or authenticate every artifact with WithHMACKey).
//
// Implementations must be safe for concurrent use. Get must not modify the
// returned slice afterwards; Put must not modify artifact. Caching is best
// effort: Get reports a miss and Put silently drops the artifact on failure,
// and neither may panic.
type Cache interface {
	Get(key CacheKey) ([]byte, bool)
	Put(key CacheKey, artifact []byte)
}

// NewMemoryCache returns a concurrency-safe in-memory LRU Cache suitable for
// sharing compiled modules across runtimes or Pool workers without touching
// disk. Pass an optional maxEntries cap (default DefaultMemoryCacheEntries;
// a negative value disables eviction).
func NewMemoryCache(maxEntries ...int) Cache {
	limit := DefaultMemoryCacheEntries
	if len(maxEntries) > 0 {
		limit = maxEntries[0]
	}

	return &memoryCache{
		maxEntries: limit,
		entries:    make(map[CacheKey]*list.Element),
		lru:        list.New(),
	}
}

type memoryCacheEntry struct {
	key  CacheKey
	data []byte
}

type memoryCache struct {
	mu         sync.Mutex
	maxEntries int
	entries    map[CacheKey]*list.Element
	lru        *list.List
}

func (c *memoryCache) Get(key CacheKey) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	elem, ok := c.entries[key]
	if !ok {
		return nil, false
	}

	c.lru.MoveToFront(elem)
	entry := elem.Value.(*memoryCacheEntry) //nolint:forcetypeassert // only *memoryCacheEntry is stored

	return entry.data, true
}

func (c *memoryCache) Put(key CacheKey, artifact []byte) {
	if len(artifact) == 0 {
		return
	}

	// Copy once on Put so the stored slice is immutable and safe to return
	// directly from Get without per-read copying.
	cloned := bytes.Clone(artifact)

	c.mu.Lock()
	defer c.mu.Unlock()

	if elem, ok := c.entries[key]; ok {
		c.lru.MoveToFront(elem)
		elem.Value.(*memoryCacheEntry).data = cloned //nolint:forcetypeassert // only *memoryCacheEntry is stored

		return
	}

	if c.maxEntries == 0 {
		return
	}

	elem := c.lru.PushFront(&memoryCacheEntry{key: key, data: cloned})
	c.entries[key] = elem

	if c.maxEntries > 0 {
		for c.lru.Len() > c.maxEntries {
			oldest := c.lru.Back()
			if oldest == nil {
				break
			}

			c.lru.Remove(oldest)
			delete(c.entries, oldest.Value.(*memoryCacheEntry).key) //nolint:forcetypeassert // only *memoryCacheEntry is stored
		}
	}
}

// DirCacheOption configures NewDirCache.
type DirCacheOption func(*dirCacheConfig)

type dirCacheConfig struct {
	hmacKey    []byte
	hmacKeySet bool
	onError    func(error)
}

// WithHMACKey authenticates every on-disk artifact with HMAC-SHA256 under key,
// which must be at least 32 bytes of secret random data. Required on platforms
// without POSIX file ownership checks (Windows) and recommended on shared
// storage. The key is copied.
func WithHMACKey(key []byte) DirCacheOption {
	key = bytes.Clone(key)

	return func(c *dirCacheConfig) {
		c.hmacKey = key
		c.hmacKeySet = true
	}
}

// WithCacheErrorHandler sets a callback that receives every error encountered
// by a DirCache (I/O failures, corrupt/forged artifacts, unsafe permissions).
// Missing entries are normal misses and are not reported. fn may be called
// concurrently.
func WithCacheErrorHandler(fn func(error)) DirCacheOption {
	return func(c *dirCacheConfig) { c.onError = fn }
}

// NewDirCache returns a Cache that stores compiled artifacts as files in dir,
// creating dir with mode 0o700 if it does not exist. The returned Cache can be
// passed to WithCache (sharing one directory for both qjs.wasm and AOT modules)
// or directly to aot configs.
func NewDirCache(dir string, opts ...DirCacheOption) (Cache, error) {
	if dir == "" {
		return nil, errors.New("qngg: cache directory is empty")
	}

	var cfg dirCacheConfig

	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	if cfg.hmacKeySet && len(cfg.hmacKey) < wasmcache.MinHMACKeyBytes {
		return nil, fmt.Errorf("qngg: cache HMAC key is %d bytes, need at least %d",
			len(cfg.hmacKey), wasmcache.MinHMACKeyBytes)
	}

	if wasmcache.RequireHMAC && !cfg.hmacKeySet {
		return nil, fmt.Errorf("qngg: NewDirCache requires WithHMACKey on %s", runtime.GOOS)
	}

	onError := cfg.onError
	if onError == nil {
		onError = func(error) {}
	}

	store, err := wasmcache.NewDir(wasmcache.Config{
		Dir:       dir,
		Ext:       ".qcache",
		Magic:     "QNGG1",
		MACDomain: "QNGG1-mac",
		HMACKey:   cfg.hmacKey,
	})
	if err != nil {
		return nil, fmt.Errorf("qngg: %w", err)
	}

	c := &dirCache{store: store, onError: onError}
	if err := store.EnsureDir(); err != nil {
		onError(fmt.Errorf("qngg: %w", err))
	}

	return c, nil
}

type dirCache struct {
	store   *wasmcache.Dir
	onError func(error)
}

func (c *dirCache) Get(key CacheKey) ([]byte, bool) {
	payload, err := c.store.Get(wasmcache.Key(key))
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			c.onError(fmt.Errorf("qngg: cache: %w", err))
		}

		return nil, false
	}

	return payload, true
}

func (c *dirCache) Put(key CacheKey, artifact []byte) {
	if err := c.store.Put(wasmcache.Key(key), artifact); err != nil {
		c.onError(fmt.Errorf("qngg: cache: %w", err))
	}
}
