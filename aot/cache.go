package aot

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"runtime"

	"github.com/ironpark/qngg/internal/wasmcache"
)

// CacheKey identifies one compiled artifact. It is a SHA-256 digest over the
// Wasm binary, its ABI manifest and everything about the host and engine that
// affects the native code.
type CacheKey [sha256.Size]byte

// Cache stores and retrieves serialized Wasmtime native code artifacts.
//
// Security contract: the bytes Get returns are deserialized by Wasmtime into
// host machine code and executed without further verification of the code
// itself (the runtime only checks that the module's imports and exports match
// the expected ABI). A Cache therefore is a trust boundary equivalent to
// loading a shared library: an implementation must only ever return bytes
// that a trusted principal with the same privileges previously passed to Put
// for the same key. Never back a Cache with storage that less trusted parties
// can write to unless every artifact is authenticated (see WithHMACKey).
//
// Implementations must be safe for concurrent use. Get must not modify the
// returned slice afterwards; Put must not modify artifact. Caching is best
// effort: Get reports a miss and Put silently drops the artifact on any
// failure, and neither may panic.
type Cache interface {
	Get(key CacheKey) ([]byte, bool)
	Put(key CacheKey, artifact []byte)
}

// DirCacheOption configures NewDirCache.
type DirCacheOption func(*dirCacheConfig)

type dirCacheConfig struct {
	hmacKey    []byte
	hmacKeySet bool
	onError    func(error)
}

// WithHMACKey authenticates every artifact with HMAC-SHA256 under key, which
// must be at least 32 bytes of secret random data. Artifacts without a valid
// tag are treated as misses. It is required on platforms where file
// ownership cannot be checked (everything but Unix) and recommended whenever
// the directory may be writable by anyone but the current user (for example
// shared or network storage). The key is copied.
func WithHMACKey(key []byte) DirCacheOption {
	key = bytes.Clone(key)

	return func(c *dirCacheConfig) {
		c.hmacKey = key
		c.hmacKeySet = true
	}
}

// WithCacheErrorHandler sets a function that receives every error the cache
// encounters: I/O failures, rejected (insecure, corrupt, forged or
// mismatched) artifacts and failed writes. Such errors never fail
// compilation; by default they are ignored. A file that does not exist is a
// normal miss and is not reported. fn may be called concurrently.
func WithCacheErrorHandler(fn func(error)) DirCacheOption {
	return func(c *dirCacheConfig) { c.onError = fn }
}

// NewDirCache returns a Cache that stores artifacts as files in dir, creating
// dir with mode 0o700 if it does not exist.
//
// The directory must be private to the current user: on Unix it must be a
// real directory (not a symbolic link) owned by the effective user ID and not
// writable by group or others. This is checked before every read and write.
// Every file is opened without following symbolic links, must be a regular
// file with the same ownership and permission requirements, and is fully
// validated in memory (embedded key and, with WithHMACKey, the authentication
// tag) before its bytes are handed to Wasmtime.
//
// NewDirCache only fails for invalid arguments: an empty dir, a key passed to
// WithHMACKey that is too short, or a missing WithHMACKey on platforms other
// than Unix. A directory that cannot be created or is not private is reported
// to the error handler, and the returned cache then misses on every Get and
// drops every Put until the directory is fixed.
func NewDirCache(dir string, opts ...DirCacheOption) (Cache, error) {
	if dir == "" {
		return nil, errors.New("aot: cache directory is empty")
	}

	var cfg dirCacheConfig

	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	if cfg.hmacKeySet && len(cfg.hmacKey) < wasmcache.MinHMACKeyBytes {
		return nil, fmt.Errorf("aot: cache HMAC key is %d bytes, need at least %d",
			len(cfg.hmacKey), wasmcache.MinHMACKeyBytes)
	}

	if requireCacheHMAC && !cfg.hmacKeySet {
		return nil, fmt.Errorf("aot: NewDirCache requires WithHMACKey on %s", runtime.GOOS)
	}

	onError := cfg.onError
	if onError == nil {
		onError = func(error) {}
	}

	store, err := wasmcache.NewDir(wasmcache.Config{
		Dir:       dir,
		Ext:       ".qaot",
		Magic:     "QAOT1",
		MACDomain: "QAOT1-mac",
		HMACKey:   cfg.hmacKey,
	})
	if err != nil {
		return nil, fmt.Errorf("aot: %w", err)
	}

	c := &dirCache{dir: store.DirPath(), store: store, onError: onError}
	if err := store.EnsureDir(); err != nil {
		onError(fmt.Errorf("aot: %w", err))
	}

	return c, nil
}

const requireCacheHMAC = wasmcache.RequireHMAC

// Reasons a DirCache rejects an artifact. Errors passed to the error handler
// wrap one of these, an fs error, or errCacheArtifact.
var (
	errCacheDirUnsafe  = wasmcache.ErrDirUnsafe
	errCacheFileUnsafe = wasmcache.ErrFileUnsafe
	errCacheEnvelope   = wasmcache.ErrEnvelope
	errCacheAuth       = wasmcache.ErrAuth
	errCacheArtifact   = errors.New("aot: cached artifact rejected")
)

// cacheErrorReporter is implemented by caches that want to hear about
// artifacts the runtime rejected after Get returned them (deserialization or
// ABI failures) and about artifacts it could not produce for Put.
type cacheErrorReporter interface {
	reportCacheError(err error)
}

type dirCache struct {
	dir     string
	store   *wasmcache.Dir
	onError func(error)
}

// Get returns the validated payload of key's file. The returned slice is a
// sub-slice of the single in-memory copy of the file that was validated.
func (c *dirCache) Get(key CacheKey) ([]byte, bool) {
	payload, err := c.store.Get(wasmcache.Key(key))
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			c.onError(fmt.Errorf("aot: cache: %w", err))
		}

		return nil, false
	}

	return payload, true
}

// Put writes artifact under key atomically. Failures go to the error handler.
func (c *dirCache) Put(key CacheKey, artifact []byte) {
	if err := c.store.Put(wasmcache.Key(key), artifact); err != nil {
		c.onError(fmt.Errorf("aot: cache: %w", err))
	}
}

func (c *dirCache) reportCacheError(err error) { c.onError(err) }

func (c *dirCache) path(key CacheKey) string { return c.store.Path(wasmcache.Key(key)) }

func (c *dirCache) mac(key CacheKey, payload []byte) []byte {
	return c.store.MAC(wasmcache.Key(key), payload)
}
