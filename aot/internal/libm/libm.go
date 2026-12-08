// Package libm embeds libm.wasm, the functions compiled code imports, built
// from internal/qjswasm/libm.c with the wasi-libc of the wasi-sdk that builds
// qjs.wasm.
//
// QuickJS-NG computes Math.sin, Math.pow, % and the rest by calling that
// libc, so libm.wasm runs the same code. WebAssembly floating point is
// deterministic apart from NaN payloads, which JavaScript cannot observe, so
// its results are bit-identical to the interpreter's on every platform.
// Compiled code calls it as another WebAssembly instance in its store, a
// direct call that costs a few nanoseconds, where a call into Go costs
// about 200.
//
// Its exports have the names and signatures of wasmgen.Hosts, whose Go
// implementations (package jsmath) are the reference it is tested against.
// It has one 64 KiB memory, which holds its data and an 8 KiB stack, and
// imports nothing.
//
// Rebuild it with `make build` (on macOS `make build-linux`), which also
// rebuilds qjs.wasm.
package libm

import _ "embed"

// Wasm is libm.wasm.
//
//go:embed libm.wasm
var Wasm []byte
