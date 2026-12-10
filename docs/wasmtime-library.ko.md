# 내장 라이브러리 없이 Wasmtime 사용하기 (`wasmtime_noembed`)

[English](wasmtime-library.md)

QNGG는 [wasmtime-pure-go](https://github.com/ironpark/wasmtime-pure-go)를 통해 `CGO_ENABLED=0` 환경에서 C 툴체인 없이 [Wasmtime](https://wasmtime.dev/) 위에서 QuickJS-NG를 실행합니다. 기본적으로는 Wasmtime C API 공유 라이브러리가 바이너리에 내장되어 별도 설정 없이 바로 동작하지만, 내장 라이브러리를 제외하고 디스크의 외부 `libwasmtime`을 직접 로드할 수도 있습니다.

## 기본 동작: 내장 라이브러리

기본 빌드에서는 대상 플랫폼의 zstd 압축된 Wasmtime C API 공유 라이브러리만 바이너리에 내장됩니다(플랫폼당 약 6~7 MB 증가):

| OS | `amd64` | `arm64` |
| --- | :---: | :---: |
| `darwin` | ✓ | ✓ |
| `linux` (glibc) | ✓ | ✓ |
| `windows` | ✓ | ✓ |

최초 실행 시 `<os.UserCacheDir()>/wasmtime-pure-go/<version>-<digest>/` 경로(쓰기 불가 시 `os.TempDir()`)에 원자적으로 압축 해제되며 이후 실행에서는 재사용됩니다.

## 내장 라이브러리 없이 사용하기

다음과 같은 경우 외부 Wasmtime 공유 라이브러리를 사용할 수 있습니다:

- **바이너리 크기 축소** (~6~7 MB 절감, 여러 Go 바이너리가 하나의 `libwasmtime`을 공유할 때)
- 내장 glibc 라이브러리가 로드되지 않는 **musl Linux(Alpine 등)**에서 실행할 때. `wasmtime-pure-go`(v0.51.2+)는 내장 라이브러리 사용 여부와 관계없이 darwin·linux·windows의 amd64·arm64에서만 빌드됩니다.
- **시스템 설치 또는 직접 빌드·감사한 Wasmtime 라이브러리**를 사용해야 할 때

`WASMTIME_PURE_GO_LIB` 환경 변수가 설정되어 있으면 내장 라이브러리는 사용되지 않습니다.

### 1. 호환되는 Wasmtime C API 라이브러리 받기

현재 QNGG가 사용하는 바인딩 버전(**Wasmtime `v51.0.0`**)과 일치하는 C API 아카이브를 [Wasmtime v51.0.0 릴리즈](https://github.com/bytecodealliance/wasmtime/releases/tag/v51.0.0)에서 다운로드합니다:

- Linux (glibc): `wasmtime-v51.0.0-x86_64-linux-c-api.tar.xz` / `wasmtime-v51.0.0-aarch64-linux-c-api.tar.xz`
- Linux (musl / Alpine): `wasmtime-v51.0.0-x86_64-musl-c-api.tar.xz` / `wasmtime-v51.0.0-aarch64-musl-c-api.tar.xz`
- macOS: `wasmtime-v51.0.0-aarch64-macos-c-api.tar.xz` / `wasmtime-v51.0.0-x86_64-macos-c-api.tar.xz`
- Windows: `wasmtime-v51.0.0-x86_64-windows-c-api.zip` / `wasmtime-v51.0.0-aarch64-windows-c-api.zip`

아카이브 내 `lib/` 디렉터리에 공유 라이브러리(`libwasmtime.so`, `libwasmtime.dylib`, `wasmtime.dll`)가 들어 있습니다.

> [!IMPORTANT]
> Wasmtime 버전은 반드시 `go.mod`의 `wasmtime-pure-go` 바인딩 버전(`v0.51.0` → **Wasmtime `v51.0.0`**)과 일치해야 합니다. 다른 메이저 버전의 라이브러리를 지정하면 C API ABI 차이로 로드에 실패하거나 오동작할 수 있습니다.

### 2. `-tags wasmtime_noembed`로 빌드하기

`wasmtime_noembed` 빌드 태그를 지정하면 내장 공유 라이브러리가 바이너리에서 제외됩니다:

```bash
go build -tags wasmtime_noembed ./...
```

### 3. 디스크의 라이브러리 경로 지정하기

`qngg.New`, `qngg.Compile`, `qngg.NewPool` 등 `qngg`가 Wasmtime을 초기화하기 전에 `WASMTIME_PURE_GO_LIB` 환경 변수를 설정합니다.

**환경 변수로 실행:**

```bash
WASMTIME_PURE_GO_LIB=/opt/wasmtime/lib/libwasmtime.so ./myapp
```

**Go 코드에서 초기화 전에 설정:**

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

## 예시: Alpine Linux (musl) Dockerfile

내장 Linux 라이브러리는 glibc용이므로, Alpine 컨테이너에서는 `-tags wasmtime_noembed`로 빌드하고 공식 musl C API 공유 라이브러리를 함께 배치하면 됩니다:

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

## 내장 라이브러리 무결성 검증

기본 내장 라이브러리가 공식 Bytecode Alliance 릴리즈와 바이트 단위로 일치하는지 검증하려면 [building.md](building.md#official-wasmtime-libraries)와 `scripts/verify-wasmtime.sh`를 참고하세요.
