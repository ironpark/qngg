//go:build unix

package hoststack

import "syscall"

// ThreadStackSize returns the stack size of the OS threads that run wasm.
// cgo, and purego without it, create them with the default pthread stack
// size, which glibc takes from RLIMIT_STACK (2 MiB when it is unlimited); on
// macOS they get the stack size of the main thread, which also follows
// RLIMIT_STACK.
func ThreadStackSize() int {
	var limit syscall.Rlimit
	// RLIM_INFINITY differs between systems; any huge value means unlimited.
	if err := syscall.Getrlimit(syscall.RLIMIT_STACK, &limit); err != nil || limit.Cur == 0 || limit.Cur > 1<<40 {
		return 2 << 20
	}

	return int(limit.Cur)
}
