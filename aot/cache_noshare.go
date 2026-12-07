//go:build !unix && !windows

package aot

// isSharingViolation is false where opening a file never conflicts with
// other handles to it.
func isSharingViolation(error) bool { return false }
