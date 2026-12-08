//go:build unix

package wasmcache

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

// RequireHMAC reports whether a cache on this platform should require an
// HMAC key because file ownership cannot be checked portably. Unix verifies
// effective-UID ownership and mode bits, so HMAC is optional here.
const RequireHMAC = false

// openCacheFile opens path read-only without following a symbolic link in
// the final component (the open fails instead) and without blocking on a
// FIFO or device; the caller validates the open file with Stat.
func openCacheFile(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("open cache file: %w", err)
	}

	return f, nil
}

// checkCachePrivate checks that fi (from Lstat, or Stat of an open file) is
// owned by the effective user and not writable by group or others.
func checkCachePrivate(fi fs.FileInfo) error {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("ownership unavailable")
	}

	if euid := os.Geteuid(); int64(st.Uid) != int64(euid) {
		return fmt.Errorf("owned by uid %d, not %d", st.Uid, euid)
	}

	if perm := fi.Mode().Perm(); perm&0o022 != 0 {
		return fmt.Errorf("mode %v is writable by group or others", perm)
	}

	return nil
}
