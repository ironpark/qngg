//go:build unix

package benchmarks

import "github.com/ironpark/qngg"

// dirCacheOpts are the options every qngg.NewDirCache needs on this platform:
// none on unix, where the cache directory's permissions protect it.
func dirCacheOpts() []qngg.DirCacheOption { return nil }
