//go:build windows

package wasmcache

import (
	"errors"
	"syscall"
)

// errSharingViolation is ERROR_SHARING_VIOLATION: another handle has the
// file open in a mode that does not allow the requested access.
const errSharingViolation syscall.Errno = 32

func isSharingViolation(err error) bool { return errors.Is(err, errSharingViolation) }
