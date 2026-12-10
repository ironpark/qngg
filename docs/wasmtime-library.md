# Using Wasmtime Without the Embedded Library

[한국어](wasmtime-library.ko.md)

QNGG runs QuickJS-NG on [Wasmtime](https://wasmtime.dev/) via [wasmtime-pure-go](https://github.com/ironpark/wasmtime-pure-go) (`CGO_ENABLED=0`, no C toolchain required). By default, the Wasmtime C API shared library is embedded in your binary so `go build` works out of the box. You can also omit the embedded library and load an external `libwasmtime` from disk.

## Default: Embedded Library

By default, `wasmtime-pure-go` embeds a zstd-compressed Wasmtime C API shared library for the target platform only (~6–7 MB added to the binary):

| OS | `amd64` | `arm64` |
| --- | :---: | :---: |
| `darwin` | ✓ | ✓ |
| `linux` (glibc) | ✓ | ✓ |
| `windows` | ✓ | ✓ |

On first use, the library is extracted atomically to `<os.UserCacheDir()>/wasmtime-pure-go/<version>-<digest>/` (falling back to `os.TempDir()` if the cache directory is not writable) and reused across subsequent runs.

## Without the Embedded Library

Use an external Wasmtime shared library when you want to:

- **Reduce binary size** by ~6–7 MB (e.g., shipping multiple Go tools that share one `libwasmtime`).
- **Run on musl Linux (such as Alpine)**, where the embedded glibc library does not load. `wasmtime-pure-go` (v0.51.2+) builds only for darwin, linux and windows on amd64 and arm64, with or without the embedded library.
- **Use a system-installed or self-audited/self-built Wasmtime library.**

When the `WASMTIME_PURE_GO_LIB` environment variable is set, the embedded library is bypassed completely.

### 1. Obtain the matching Wasmtime C API library

Download the C API archive matching the pinned Wasmtime binding version (currently **Wasmtime `v51.0.0`**) from the [Wasmtime v51.0.0 release](https://github.com/bytecodealliance/wasmtime/releases/tag/v51.0.0):

- Linux (glibc): `wasmtime-v51.0.0-x86_64-linux-c-api.tar.xz` / `wasmtime-v51.0.0-aarch64-linux-c-api.tar.xz`
- Linux (musl / Alpine): `wasmtime-v51.0.0-x86_64-musl-c-api.tar.xz` / `wasmtime-v51.0.0-aarch64-musl-c-api.tar.xz`
- macOS: `wasmtime-v51.0.0-aarch64-macos-c-api.tar.xz` / `wasmtime-v51.0.0-x86_64-macos-c-api.tar.xz`
- Windows: `wasmtime-v51.0.0-x86_64-windows-c-api.zip` / `wasmtime-v51.0.0-aarch64-windows-c-api.zip`

The shared library is inside the archive's `lib/` directory: `libwasmtime.so` (Linux), `libwasmtime.dylib` (macOS), or `wasmtime.dll` (Windows).

> [!IMPORTANT]
> The Wasmtime release version **must match** the binding version (`v51.0.0`, matching `github.com/ironpark/wasmtime-pure-go v0.51.0` in `go.mod`). Loading a library from a different Wasmtime major version will fail to load or misbehave due to C API ABI differences.

### 2. Build with `-tags wasmtime_noembed`

Omit the embedded shared library from your Go binary with the `wasmtime_noembed` build tag:

```bash
go build -tags wasmtime_noembed ./...
```

### 3. Point QNGG at the library on disk

Set `WASMTIME_PURE_GO_LIB` before any `qngg` call initializes Wasmtime (`qngg.New`, `qngg.Compile`, `qngg.NewPool`, etc.).

**Via environment variable:**

```bash
WASMTIME_PURE_GO_LIB=/opt/wasmtime/lib/libwasmtime.so ./myapp
```

**Programmatically before calling `qngg`:**

```go
package main

import (
	"context"
	"fmt"
	"log"
	"os"

	"github.com/ironpark/qngg"
)

func main() {
	if err := os.Setenv("WASMTIME_PURE_GO_LIB", "/opt/wasmtime/lib/libwasmtime.so"); err != nil {
		log.Fatal(err)
	}

	rt, err := qngg.New()
	if err != nil {
		log.Fatal(err)
	}
	defer rt.Close()

	n, err := rt.EvalAs[int](context.Background(), `1 + 2`)
	fmt.Println(n, err) // 3 <nil>
}
```

## Example: Alpine Linux (musl) Dockerfile

Because the embedded Linux library targets glibc, Alpine containers should build with `-tags wasmtime_noembed` and ship the official musl C API shared library:

```dockerfile
FROM golang:1.27-alpine AS builder
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 go build -tags wasmtime_noembed -o /out/app ./cmd/app

FROM alpine:3.21
ARG WASMTIME_VERSION=v51.0.0
ARG TARGETARCH
RUN apk add --no-cache curl xz && \
    ARCH=$([ "$TARGETARCH" = "arm64" ] && echo "aarch64" || echo "x86_64") && \
    curl -fsSL "https://github.com/bytecodealliance/wasmtime/releases/download/${WASMTIME_VERSION}/wasmtime-${WASMTIME_VERSION}-${ARCH}-musl-c-api.tar.xz" \
      | tar -xJ -C /opt && \
    mv /opt/wasmtime-${WASMTIME_VERSION}-${ARCH}-musl-c-api /opt/wasmtime && \
    apk del curl xz

ENV WASMTIME_PURE_GO_LIB=/opt/wasmtime/lib/libwasmtime.so
COPY --from=builder /out/app /usr/local/bin/app
ENTRYPOINT ["/usr/local/bin/app"]
```

## Verifying the Embedded Libraries

If you use the default embedded libraries and want to verify they match upstream Bytecode Alliance releases byte for byte, see [building.md](building.md#official-wasmtime-libraries) and `scripts/verify-wasmtime.sh`.
