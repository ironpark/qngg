# Building from Source & Binary Verification

This document covers QNGG's embedded native/WebAssembly artifacts, how to verify them independently, and how to rebuild `qjs.wasm` and `libm.wasm` from source.

## Wasmtime Native Library

QNGG runs QuickJS-NG on [Wasmtime](https://wasmtime.dev/) via [wasmtime-pure-go](https://github.com/ironpark/wasmtime-pure-go). The zstd-compressed Wasmtime C API shared library for the target platform (macOS, Linux, and Windows on `amd64`/`arm64`) is embedded in the binary and extracted on first use to `os.UserCacheDir()/wasmtime-pure-go` (falling back to the system temp directory).

- **Custom library path**: set `WASMTIME_PURE_GO_LIB` to load an external Wasmtime C API shared library matching the binding version (currently **Wasmtime v51.0.0**).
- **Smaller binaries**: build with `-tags wasmtime_noembed` to omit the embedded library (~6–7 MB per platform) and supply `WASMTIME_PURE_GO_LIB` at runtime.
- **Linux libc**: the embedded Linux library requires glibc. On musl systems (such as Alpine), provide a musl build of Wasmtime via `WASMTIME_PURE_GO_LIB`.

For step-by-step instructions and an Alpine Dockerfile example, see [wasmtime-library.md](wasmtime-library.md).

## Verifying the Binaries

QNGG ships prebuilt artifacts that `go build` does not compile: `internal/qjswasm/qjs.wasm` (QuickJS-NG compiled to WebAssembly), `aot/internal/libm/libm.wasm` (the same `wasi-libc` libm, for the `aot` package), and the Wasmtime shared libraries. CI verifies all of them on every push, and you can verify them locally:

### Reproducible WebAssembly Modules

Rebuilding from source with the pinned toolchain on Linux (`amd64` or `arm64`) reproduces the committed `qjs.wasm` and `libm.wasm` byte for byte:

```bash
git submodule update --init
scripts/install-wasm-toolchain.sh /tmp/toolchain # wasi-sdk 34, binaryen 133 (SHA-256 verified)
make verify-wasm WASI_SDK=/tmp/toolchain/wasi-sdk WASM_OPT=/tmp/toolchain/binaryen/bin/wasm-opt
```

> [!NOTE]
> macOS packages of `wasi-sdk` ship differently built libraries, so native macOS builds differ in bytes; use `make build-linux` (Docker) before committing C changes so the build matches Linux CI byte for byte.

### Function Names for Profiling

`qjs.wasm` has no name section, so profilers show its functions by index. The build also writes `internal/qjswasm/qjs.symbols`, one `<index>:<name>` line per function, with the C name of each function of the committed `qjs.wasm` (from `wasm-opt --symbolmap`, which does not change the module); `make verify-wasm` checks it too. `<index>` counts only the functions the module defines, as Wasmtime's guest profiler does in `<wasm function N>`. Wasmtime trap backtraces count the imported functions as well, so their `N` is `<index>` plus the number of imported functions, which the file's header gives. Functions `wasm-opt` merged as identical go by one of their names.

### Official Wasmtime Libraries

The embedded libraries come from `wasmtime-pure-go` (pinned by `go.sum` and the Go checksum database). Run `scripts/verify-wasmtime.sh` (requires `gh` and `zstd`) to download the official Wasmtime release archives for the version in `go.mod`, verify their GitHub-published SHA-256 digests, and compare the libraries byte for byte against the embedded ones.

If you prefer not to trust the prebuilt Wasmtime library, build with `-tags wasmtime_noembed` and point `WASMTIME_PURE_GO_LIB` at a Wasmtime library you built or audited yourself.

## Building from Source

### Prerequisites

- Go 1.27+
- `wasi-sdk` 34 and `binaryen` 133 (installed via `scripts/install-wasm-toolchain.sh`)
- CMake 3.16+
- Make

### Build and Test

```bash
# Clone with submodules
git clone --recursive https://github.com/ironpark/qngg.git
cd qngg

# Install wasi-sdk 34 and binaryen 133 (verified against pinned SHA-256 digests)
scripts/install-wasm-toolchain.sh "$HOME/.local/qngg-toolchain"

# Build qjs.wasm and libm.wasm. On macOS, use `make build-linux` (Docker)
# before committing C changes so the build matches CI.
make build \
  WASI_SDK="$HOME/.local/qngg-toolchain/wasi-sdk" \
  WASM_OPT="$HOME/.local/qngg-toolchain/binaryen/bin/wasm-opt"

# Run tests
go test -race ./...
CGO_ENABLED=0 go test ./...
go -C tests/afero test -race ./... # Optional afero backend integration tests
```
