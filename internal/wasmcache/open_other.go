//go:build !unix

package wasmcache

import (
	"fmt"
	"io/fs"
	"os"
	"time"
)

// RequireHMAC reports whether a cache on this platform should require an
// HMAC key because file ownership cannot be checked portably.
const RequireHMAC = true

// maxSharingRetryDelay bounds the backoff of openCacheFile while another
// handle holds the file in a mode the open cannot share: about 60 ms in all.
const maxSharingRetryDelay = 32 * time.Millisecond

// openCacheFile opens path read-only after checking that it is a regular
// file and not a symbolic link. Without O_NOFOLLOW this check is racy; the
// mandatory HMAC is what makes the loaded bytes trustworthy.
//
// On Windows, a Put renaming a new file over path holds it for an instant
// in a mode that os.Open (which does not share delete access) cannot
// share, so the open fails with a sharing violation; it is retried
// briefly. Files are content-addressed, so either version is valid.
func openCacheFile(path string) (*os.File, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("open cache file: %w", err)
	}

	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s is not a regular file (%v)", ErrFileUnsafe, path, fi.Mode().Type())
	}

	for delay := time.Millisecond; ; delay *= 2 {
		f, err := os.Open(path)
		if err == nil {
			return f, nil
		}

		if !isSharingViolation(err) || delay > maxSharingRetryDelay {
			return nil, fmt.Errorf("open cache file: %w", err)
		}

		time.Sleep(delay)
	}
}

// checkCachePrivate has nothing it can check portably.
func checkCachePrivate(fs.FileInfo) error { return nil }
