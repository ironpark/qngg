//go:build !unix

package benchmarks

import (
	"bytes"

	"github.com/ironpark/qngg"
)

// dirCacheOpts are the options every qngg.NewDirCache needs on this platform:
// an HMAC key, which qngg requires where it cannot check the cache directory's
// permissions.
func dirCacheOpts() []qngg.DirCacheOption {
	return []qngg.DirCacheOption{qngg.WithHMACKey(bytes.Repeat([]byte{0x5a}, 32))}
}
