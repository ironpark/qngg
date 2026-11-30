#!/usr/bin/env bash
# Installs the toolchain qjs.wasm is built with, wasi-sdk 34 and binaryen 133,
# into a directory, after checking each archive against its pinned SHA-256
# digest, the digest GitHub publishes for the release asset.
#
# usage: scripts/install-wasm-toolchain.sh <dir>
#
# Then build with:
#   make build WASI_SDK=<dir>/wasi-sdk WASM_OPT=<dir>/binaryen/bin/wasm-opt
set -euo pipefail

dest=${1:?usage: $0 <dir>}

wasi_version=34
binaryen_version=133

case "$(uname -s)-$(uname -m)" in
Linux-x86_64)
	wasi_platform=x86_64-linux binaryen_platform=x86_64-linux
	wasi_sha256=b761e3a0721dbae9c09a0059e5fdb2bf917d1b4a8a7b430fb3b5aafb0984b2c4
	binaryen_sha256=2dc9c7813f5375db93d96ead4b78222fcc3e2677bbb832297af4797782a37489
	;;
Linux-aarch64 | Linux-arm64)
	wasi_platform=arm64-linux binaryen_platform=aarch64-linux
	wasi_sha256=f7e243dff54d60bcc576e94d6166b69f410f2500ae4a9ceef34315be10e77971
	binaryen_sha256=89c07ea56faf38d0fbecf36ca8ec0721756716185f265b568e133d427f299bf8
	;;
Darwin-x86_64)
	wasi_platform=x86_64-macos binaryen_platform=x86_64-macos
	wasi_sha256=87d27fa8adc68dee59bfbf2e22a6d34ef717c34d6bf1d8af2a56fc929d9ce0eb
	binaryen_sha256=13a9b90be775c6389ce3d1f879cb8627bea56708ba8c122983941d53a8199b95
	;;
Darwin-arm64)
	wasi_platform=arm64-macos binaryen_platform=arm64-macos
	wasi_sha256=9c59398106b417f8f14913380fdf0097a8cc0ff4af9eb3ce0065a859e88d49e9
	binaryen_sha256=ad66da82ac13f163e424b1643f16c6dfcccc98b5966296b43e52d3cab04f84a8
	;;
*)
	echo "unsupported platform $(uname -s)-$(uname -m)" >&2
	exit 1
	;;
esac

# fetch downloads url to the file out and checks its SHA-256 digest.
fetch() {
	local url=$1 out=$2 want=$3 got
	curl -sSfL -o "$out" "$url"
	if command -v sha256sum >/dev/null; then
		got=$(sha256sum "$out" | cut -d' ' -f1)
	else
		got=$(shasum -a 256 "$out" | cut -d' ' -f1)
	fi
	if [ "$got" != "$want" ]; then
		echo "$url: SHA-256 is $got, want $want" >&2
		exit 1
	fi
}

mkdir -p "$dest"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

wasi_name=wasi-sdk-$wasi_version.0-$wasi_platform
fetch "https://github.com/WebAssembly/wasi-sdk/releases/download/wasi-sdk-$wasi_version/$wasi_name.tar.gz" \
	"$tmp/wasi-sdk.tar.gz" "$wasi_sha256"

binaryen_name=binaryen-version_$binaryen_version
fetch "https://github.com/WebAssembly/binaryen/releases/download/version_$binaryen_version/$binaryen_name-$binaryen_platform.tar.gz" \
	"$tmp/binaryen.tar.gz" "$binaryen_sha256"

rm -rf "$dest/wasi-sdk" "$dest/binaryen"
tar -xzf "$tmp/wasi-sdk.tar.gz" -C "$tmp"
mv "$tmp/$wasi_name" "$dest/wasi-sdk"
tar -xzf "$tmp/binaryen.tar.gz" -C "$tmp"
mv "$tmp/$binaryen_name" "$dest/binaryen"

echo "installed wasi-sdk $wasi_version and binaryen $binaryen_version in $dest"
