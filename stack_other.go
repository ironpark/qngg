//go:build !unix

package qngg

// threadStackSize returns the stack size of the OS threads that run wasm:
// on Windows, the 2 MiB that the Go linker reserves in the executable for
// every thread.
func threadStackSize() int {
	return 2 << 20
}
