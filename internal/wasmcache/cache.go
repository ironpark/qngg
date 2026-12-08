// Package wasmcache stores serialized Wasmtime native code artifacts in a
// private directory using a self-verifying envelope and TOCTOU-free reads.
//
// Artifacts are opened once without following symlinks (on Unix), validated
// against ownership, permissions, size, embedded cache key, and optional
// HMAC-SHA256 tag in memory, and returned as a single in-memory byte slice
// suitable for wasmtime.NewModuleDeserialize.
package wasmcache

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

	"github.com/ironpark/qngg/internal/atomicfile"
)

// Key is a SHA-256 cache key identifying one compiled artifact.
type Key [sha256.Size]byte

// Envelope header layout: magic[5] | flags u8 | key[32] | tag[32] | payload.
const (
	MagicLen          = 5
	envelopeFlagHMAC  = 1 << 0
	envelopeKeyOff    = MagicLen + 1
	envelopeTagOff    = envelopeKeyOff + sha256.Size
	envelopeHeaderLen = envelopeTagOff + sha256.Size

	// MinHMACKeyBytes is the minimum length of an HMAC authentication key.
	MinHMACKeyBytes = 32

	// DefaultMaxArtifactBytes caps one cached payload at 256 MiB.
	DefaultMaxArtifactBytes = 256 << 20
)

// Sentinel errors returned when a directory, file, envelope, or MAC fails
// validation.
var (
	ErrDirUnsafe  = errors.New("wasmcache: cache directory is not private")
	ErrFileUnsafe = errors.New("wasmcache: cache file is not private")
	ErrEnvelope   = errors.New("wasmcache: malformed cache envelope")
	ErrAuth       = errors.New("wasmcache: cache artifact failed authentication")
)

// Config configures a Dir cache.
type Config struct {
	Dir              string
	Ext              string // file extension including leading dot (e.g. ".qaot")
	Magic            string // exactly MagicLen (5) ASCII bytes (e.g. "QAOT1")
	MACDomain        string // domain string mixed into HMAC-SHA256 (e.g. "QAOT1-mac")
	HMACKey          []byte // optional; when non-nil, every artifact is authenticated
	MaxArtifactBytes int    // 0 selects DefaultMaxArtifactBytes
}

// Dir stores sealed artifacts as individual files in one private directory.
type Dir struct {
	dir              string
	ext              string
	magic            string
	macDomain        string
	hmacKey          []byte
	maxArtifactBytes int
	maxFileBytes     int
}

// NewDir constructs a Dir without touching the filesystem. Call EnsureDir to
// create and verify the directory eagerly.
func NewDir(cfg Config) (*Dir, error) {
	if cfg.Dir == "" {
		return nil, errors.New("wasmcache: cache directory is empty")
	}

	if len(cfg.Magic) != MagicLen {
		return nil, fmt.Errorf("wasmcache: magic %q must be %d bytes", cfg.Magic, MagicLen)
	}

	maxArtifact := cfg.MaxArtifactBytes
	if maxArtifact <= 0 {
		maxArtifact = DefaultMaxArtifactBytes
	}

	abs, err := filepath.Abs(cfg.Dir)
	if err != nil {
		abs = filepath.Clean(cfg.Dir)
	}

	return &Dir{
		dir:              abs,
		ext:              cfg.Ext,
		magic:            cfg.Magic,
		macDomain:        cfg.MACDomain,
		hmacKey:          bytes.Clone(cfg.HMACKey),
		maxArtifactBytes: maxArtifact,
		maxFileBytes:     envelopeHeaderLen + maxArtifact,
	}, nil
}

// DirPath returns the cleaned absolute path of the cache directory.
func (d *Dir) DirPath() string { return d.dir }

// Path returns the full path of the cache file for key.
func (d *Dir) Path(key Key) string {
	return filepath.Join(d.dir, hex.EncodeToString(key[:])+d.ext)
}

// EnsureDir creates the cache directory with mode 0o700 if missing and
// verifies that it is a real, private directory.
func (d *Dir) EnsureDir() error {
	if _, err := os.Lstat(d.dir); errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll(d.dir, 0o700); err != nil {
			return fmt.Errorf("cache directory: %w", err)
		}
	}

	return checkCacheDir(d.dir)
}

// Get validates the directory, reads key's file into memory without
// following symlinks, checks the envelope (and HMAC if configured), and
// returns the payload sub-slice. Missing files return an error wrapping
// fs.ErrNotExist.
func (d *Dir) Get(key Key) ([]byte, error) {
	if err := checkCacheDir(d.dir); err != nil {
		return nil, err
	}

	path := d.Path(key)

	f, err := openCacheFile(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	data, err := d.readFile(f, path)
	if err != nil {
		return nil, err
	}

	payload, err := d.unseal(key, data)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", err, path)
	}

	return payload, nil
}

// Put seals artifact under key and writes it atomically with mode 0o600.
func (d *Dir) Put(key Key, artifact []byte) error {
	if len(artifact) == 0 || len(artifact) > d.maxArtifactBytes {
		return fmt.Errorf("artifact of %d bytes not stored (limit %d)", len(artifact), d.maxArtifactBytes)
	}

	if err := d.EnsureDir(); err != nil {
		return err
	}

	header := d.seal(key, artifact)

	err := atomicfile.Write(d.Path(key), 0o600, func(w io.Writer) error {
		if _, err := w.Write(header); err != nil {
			return err //nolint:wrapcheck // wrapped below
		}

		_, err := w.Write(artifact)

		return err //nolint:wrapcheck // wrapped below
	})
	if err != nil {
		return fmt.Errorf("write %s: %w", d.Path(key), err)
	}

	return nil
}

// MAC computes HMAC-SHA256(hmacKey, macDomain || key || u64le(len(payload)) || payload).
func (d *Dir) MAC(key Key, payload []byte) []byte {
	var n [8]byte
	binary.LittleEndian.PutUint64(n[:], uint64(len(payload)))

	m := hmac.New(sha256.New, d.hmacKey)
	m.Write([]byte(d.macDomain))
	m.Write(key[:])
	m.Write(n[:])
	m.Write(payload)

	return m.Sum(nil)
}

// readFile validates the open file f and reads its full contents into memory.
func (d *Dir) readFile(f *os.File, path string) ([]byte, error) {
	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat cache file: %w", err)
	}

	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s is not a regular file (%v)", ErrFileUnsafe, path, fi.Mode().Type())
	}

	if err := checkCachePrivate(fi); err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrFileUnsafe, path, err)
	}

	size := fi.Size()
	if size > int64(d.maxFileBytes) {
		return nil, fmt.Errorf("%w: %s is %d bytes, limit %d", ErrFileUnsafe, path, size, d.maxFileBytes)
	}

	if size <= int64(envelopeHeaderLen) {
		return nil, fmt.Errorf("%w: %s is %d bytes", ErrEnvelope, path, size)
	}

	// Read one byte more than the size Stat reported to detect concurrent
	// writes; either way only what was read is ever used.
	buf := make([]byte, size+1)

	n, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("read cache file: %w", err)
	}

	if int64(n) != size {
		return nil, fmt.Errorf("%w: %s changed size while being read", ErrFileUnsafe, path)
	}

	return buf[:n], nil
}

// unseal verifies the envelope header of data against key (and HMAC, if set)
// and returns the payload sub-slice aliasing data.
func (d *Dir) unseal(key Key, data []byte) ([]byte, error) {
	if len(data) <= envelopeHeaderLen || string(data[:MagicLen]) != d.magic {
		return nil, fmt.Errorf("%w: bad header", ErrEnvelope)
	}

	flags := data[MagicLen]
	if flags&^envelopeFlagHMAC != 0 {
		return nil, fmt.Errorf("%w: unknown flags %#02x", ErrEnvelope, flags)
	}

	if !bytes.Equal(data[envelopeKeyOff:envelopeTagOff], key[:]) {
		return nil, fmt.Errorf("%w: artifact belongs to a different key", ErrEnvelope)
	}

	tag := data[envelopeTagOff:envelopeHeaderLen]
	payload := data[envelopeHeaderLen:]

	if flags&envelopeFlagHMAC == 0 && !isZeroTag(tag) {
		return nil, fmt.Errorf("%w: tag present without flag", ErrEnvelope)
	}

	if d.hmacKey != nil {
		if flags&envelopeFlagHMAC == 0 {
			return nil, fmt.Errorf("%w: artifact has no authentication tag", ErrAuth)
		}

		if !hmac.Equal(tag, d.MAC(key, payload)) {
			return nil, fmt.Errorf("%w: authentication tag mismatch", ErrAuth)
		}
	}

	return payload, nil
}

// seal returns the envelope header for artifact under key.
func (d *Dir) seal(key Key, artifact []byte) []byte {
	header := make([]byte, envelopeHeaderLen)
	copy(header, d.magic)
	copy(header[envelopeKeyOff:], key[:])

	if d.hmacKey != nil {
		header[MagicLen] = envelopeFlagHMAC
		copy(header[envelopeTagOff:], d.MAC(key, artifact))
	}

	return header
}

// checkCacheDir checks that dir itself (not following a final symlink) is a
// real directory private to the current user.
func checkCacheDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("cache directory: %w", err)
	}

	if fi.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("%w: %s is a symbolic link", ErrDirUnsafe, dir)
	}

	if !fi.IsDir() {
		return fmt.Errorf("%w: %s is not a directory", ErrDirUnsafe, dir)
	}

	if err := checkCachePrivate(fi); err != nil {
		return fmt.Errorf("%w: %s: %w", ErrDirUnsafe, dir, err)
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
