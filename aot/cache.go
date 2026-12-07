package aot

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"

	"github.com/ironpark/qngg/internal/atomicfile"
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

	if cfg.hmacKeySet && len(cfg.hmacKey) < minHMACKeyBytes {
		return nil, fmt.Errorf("aot: cache HMAC key is %d bytes, need at least %d", len(cfg.hmacKey), minHMACKeyBytes)
	}

	if requireCacheHMAC && !cfg.hmacKeySet {
		return nil, fmt.Errorf("aot: NewDirCache requires WithHMACKey on %s", runtime.GOOS)
	}

	onError := cfg.onError
	if onError == nil {
		onError = func(error) {}
	}

	abs, err := filepath.Abs(dir)
	if err != nil {
		onError(fmt.Errorf("aot: cache directory: %w", err))

		abs = filepath.Clean(dir)
	}

	c := &dirCache{dir: abs, hmacKey: cfg.hmacKey, onError: onError}
	if err := c.ensureDir(); err != nil {
		onError(err)
	}

	return c, nil
}

const (
	cacheFileExt = ".qaot"

	// Envelope: magic | flags u8 | key[32] | tag[32] | payload.
	envelopeMagic     = "QAOT1"
	envelopeFlagHMAC  = 1 << 0
	envelopeKeyOff    = len(envelopeMagic) + 1
	envelopeTagOff    = envelopeKeyOff + sha256.Size
	envelopeHeaderLen = envelopeTagOff + sha256.Size

	envelopeMACDomain = "QAOT1-mac"

	minHMACKeyBytes = 32

	// maxCacheArtifactBytes bounds the payload of one cache file (and so the
	// memory one Get may allocate).
	maxCacheArtifactBytes = 256 << 20
	maxCacheFileBytes     = envelopeHeaderLen + maxCacheArtifactBytes
)

// Reasons a DirCache rejects an artifact. Errors passed to the error handler
// wrap one of these, an fs error, or errCacheArtifact.
var (
	errCacheDirUnsafe  = errors.New("aot: cache directory is not private")
	errCacheFileUnsafe = errors.New("aot: cache file is not private")
	errCacheEnvelope   = errors.New("aot: malformed cache envelope")
	errCacheAuth       = errors.New("aot: cache artifact failed authentication")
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
	hmacKey []byte // nil when not authenticating
	onError func(error)
}

// Get returns the validated payload of key's file. The returned slice is a
// sub-slice of the single in-memory copy of the file that was validated.
func (c *dirCache) Get(key CacheKey) ([]byte, bool) {
	payload, err := c.get(key)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			c.onError(err)
		}

		return nil, false
	}

	return payload, true
}

// Put writes artifact under key atomically. Failures go to the error handler.
func (c *dirCache) Put(key CacheKey, artifact []byte) {
	if err := c.put(key, artifact); err != nil {
		c.onError(err)
	}
}

func (c *dirCache) reportCacheError(err error) { c.onError(err) }

func (c *dirCache) path(key CacheKey) string {
	return filepath.Join(c.dir, hex.EncodeToString(key[:])+cacheFileExt)
}

func (c *dirCache) get(key CacheKey) ([]byte, error) {
	if err := checkCacheDir(c.dir); err != nil {
		return nil, err
	}

	path := c.path(key)

	f, err := openCacheFile(path)
	if err != nil {
		return nil, fmt.Errorf("aot: cache: %w", err)
	}
	defer f.Close()

	data, err := readCacheFile(f, path)
	if err != nil {
		return nil, err
	}

	payload, err := c.unseal(key, data)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", err, path)
	}

	return payload, nil
}

// readCacheFile validates the open file f and reads all of it.
func readCacheFile(f *os.File, path string) ([]byte, error) {
	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("aot: cache: %w", err)
	}

	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s is not a regular file (%v)", errCacheFileUnsafe, path, fi.Mode().Type())
	}

	if err := checkCachePrivate(fi); err != nil {
		return nil, fmt.Errorf("%w: %s: %w", errCacheFileUnsafe, path, err)
	}

	size := fi.Size()
	if size > int64(maxCacheFileBytes) {
		return nil, fmt.Errorf("%w: %s is %d bytes, limit %d", errCacheFileUnsafe, path, size, maxCacheFileBytes)
	}

	if size <= int64(envelopeHeaderLen) {
		return nil, fmt.Errorf("%w: %s is %d bytes", errCacheEnvelope, path, size)
	}

	// Read one byte more than the size Stat reported to notice a file that
	// changes under us; either way only what was read is ever used.
	buf := make([]byte, size+1)

	n, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("aot: cache: %w", err)
	}

	if int64(n) != size {
		return nil, fmt.Errorf("%w: %s changed size while being read", errCacheFileUnsafe, path)
	}

	return buf[:n], nil
}

// unseal checks the envelope of data against key (and the HMAC key, if any)
// and returns the payload, which aliases data.
func (c *dirCache) unseal(key CacheKey, data []byte) ([]byte, error) {
	if len(data) <= envelopeHeaderLen || string(data[:len(envelopeMagic)]) != envelopeMagic {
		return nil, fmt.Errorf("%w: bad header", errCacheEnvelope)
	}

	flags := data[len(envelopeMagic)]
	if flags&^envelopeFlagHMAC != 0 {
		return nil, fmt.Errorf("%w: unknown flags %#02x", errCacheEnvelope, flags)
	}

	if !bytes.Equal(data[envelopeKeyOff:envelopeTagOff], key[:]) {
		return nil, fmt.Errorf("%w: artifact belongs to a different key", errCacheEnvelope)
	}

	tag := data[envelopeTagOff:envelopeHeaderLen]
	payload := data[envelopeHeaderLen:]

	if flags&envelopeFlagHMAC == 0 && !isZeroTag(tag) {
		return nil, fmt.Errorf("%w: tag present without flag", errCacheEnvelope)
	}

	if c.hmacKey != nil {
		if flags&envelopeFlagHMAC == 0 {
			return nil, fmt.Errorf("%w: artifact has no authentication tag", errCacheAuth)
		}

		if !hmac.Equal(tag, c.mac(key, payload)) {
			return nil, fmt.Errorf("%w: authentication tag mismatch", errCacheAuth)
		}
	}

	return payload, nil
}

// seal returns the envelope header for artifact under key.
func (c *dirCache) seal(key CacheKey, artifact []byte) []byte {
	header := make([]byte, envelopeHeaderLen)
	copy(header, envelopeMagic)
	copy(header[envelopeKeyOff:], key[:])

	if c.hmacKey != nil {
		header[len(envelopeMagic)] = envelopeFlagHMAC
		copy(header[envelopeTagOff:], c.mac(key, artifact))
	}

	return header
}

// mac computes HMAC-SHA256(hmacKey, "QAOT1-mac" || key || u64le(len(payload)) || payload).
func (c *dirCache) mac(key CacheKey, payload []byte) []byte {
	var n [8]byte
	binary.LittleEndian.PutUint64(n[:], uint64(len(payload)))

	m := hmac.New(sha256.New, c.hmacKey)
	m.Write([]byte(envelopeMACDomain))
	m.Write(key[:])
	m.Write(n[:])
	m.Write(payload)

	return m.Sum(nil)
}

func (c *dirCache) put(key CacheKey, artifact []byte) error {
	if len(artifact) == 0 || len(artifact) > maxCacheArtifactBytes {
		return fmt.Errorf("aot: cache: artifact of %d bytes not stored (limit %d)", len(artifact), maxCacheArtifactBytes)
	}

	if err := c.ensureDir(); err != nil {
		return err
	}

	header := c.seal(key, artifact)

	err := atomicfile.Write(c.path(key), 0o600, func(w io.Writer) error {
		if _, err := w.Write(header); err != nil {
			return err //nolint:wrapcheck // wrapped below
		}

		_, err := w.Write(artifact)

		return err //nolint:wrapcheck // wrapped below
	})
	if err != nil {
		return fmt.Errorf("aot: cache: write %s: %w", c.path(key), err)
	}

	return nil
}

// ensureDir recreates the cache directory if it was removed and checks it.
func (c *dirCache) ensureDir() error {
	if _, err := os.Lstat(c.dir); errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll(c.dir, 0o700); err != nil {
			return fmt.Errorf("aot: cache directory: %w", err)
		}
	}

	return checkCacheDir(c.dir)
}

// checkCacheDir checks that dir itself (not following a final symbolic link)
// is a directory private to the current user.
func checkCacheDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("aot: cache directory: %w", err)
	}

	if fi.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("%w: %s is a symbolic link", errCacheDirUnsafe, dir)
	}

	if !fi.IsDir() {
		return fmt.Errorf("%w: %s is not a directory", errCacheDirUnsafe, dir)
	}

	if err := checkCachePrivate(fi); err != nil {
		return fmt.Errorf("%w: %s: %w", errCacheDirUnsafe, dir, err)
	}

	return nil
}

func isZeroTag(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}

	return true
}
