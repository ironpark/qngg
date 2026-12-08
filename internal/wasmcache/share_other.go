//go:build !unix && !windows

package wasmcache

// isSharingViolation is false where opening a file never conflicts with
// other handles to it.
func isSharingViolation(error) bool { return false }
