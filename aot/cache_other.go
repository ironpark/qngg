//go:build !unix

package aot

import (
	"fmt"
	"io/fs"
	"os"
)

// requireCacheHMAC reports whether NewDirCache insists on WithHMACKey. File
// ownership cannot be checked portably here, so every artifact must be
// authenticated.
const requireCacheHMAC = true

// openCacheFile opens path read-only after checking that it is a regular
// file and not a symbolic link. Without O_NOFOLLOW this check is racy; the
// mandatory HMAC is what makes the loaded bytes trustworthy.
func openCacheFile(path string) (*os.File, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("open cache file: %w", err)
	}

	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s is not a regular file (%v)", errCacheFileUnsafe, path, fi.Mode().Type())
	}

	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open cache file: %w", err)
	}

	return f, nil
}

// checkCachePrivate has nothing it can check portably.
func checkCachePrivate(fs.FileInfo) error { return nil }
