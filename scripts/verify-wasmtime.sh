#!/usr/bin/env bash
# Checks that the Wasmtime shared libraries embedded by wasmtime-pure-go,
# in the version go.mod requires, are byte for byte those of the official
# Wasmtime release archives. The archives are checked against the SHA-256
# digests GitHub publishes for the release assets, read with the gh CLI.
#
# usage: scripts/verify-wasmtime.sh [work dir]
set -euo pipefail

mod=$(go list -m -f '{{.Dir}}' github.com/ironpark/wasmtime-pure-go)
if [ $# -gt 0 ]; then
	work=$1 # keeps the downloads for later runs
else
	work=$(mktemp -d)
	trap 'rm -rf "$work"' EXIT
fi
version=$(sed -n 's/^const Version = "\(.*\)"/\1/p' "$mod/embedded/embedded.go")
mkdir -p "$work"

sha256() {
	if command -v sha256sum >/dev/null; then
		sha256sum | cut -d' ' -f1
	else
		shasum -a 256 | cut -d' ' -f1
	fi
}

digests=$(gh api "repos/bytecodealliance/wasmtime/releases/tags/$version" \
	--jq '.assets[] | "\(.name) \(.digest)"')

echo "wasmtime-pure-go: $mod (Wasmtime $version)"

# Go platform, Wasmtime release target, archive extension, library file name.
platforms="
darwin_amd64 x86_64-macos tar.xz libwasmtime.dylib
darwin_arm64 aarch64-macos tar.xz libwasmtime.dylib
linux_amd64 x86_64-linux tar.xz libwasmtime.so
linux_arm64 aarch64-linux tar.xz libwasmtime.so
windows_amd64 x86_64-windows zip wasmtime.dll
windows_arm64 aarch64-windows zip wasmtime.dll
"

status=0
while read -r goplat target ext lib; do
	[ -z "$goplat" ] && continue
	base="wasmtime-$version-$target-c-api"
	archive="$work/$base.$ext"
	want=$(awk -v n="$base.$ext" '$1 == n { sub("sha256:", "", $2); print $2 }' <<<"$digests")

	[ -f "$archive" ] || curl -sSfL -o "$archive" \
		"https://github.com/bytecodealliance/wasmtime/releases/download/$version/$base.$ext"
	got=$(sha256 <"$archive")
	if [ "$got" != "$want" ]; then
		echo "FAIL $goplat: archive digest $got, release says $want"
		status=1
		continue
	fi

	dir="$work/$goplat"
	rm -rf "$dir" && mkdir -p "$dir"
	if [ "$ext" = zip ]; then
		unzip -q -o "$archive" "$base/lib/$lib" -d "$dir"
	else
		tar -xJf "$archive" -C "$dir" "$base/lib/$lib"
	fi
	upstream=$(sha256 <"$dir/$base/lib/$lib")
	embedded=$(zstd -dc --long=27 "$mod/embedded/$goplat/$lib.zst" | sha256)

	if [ "$upstream" = "$embedded" ]; then
		echo "OK   $goplat $lib sha256:$embedded"
	else
		echo "FAIL $goplat: embedded $embedded, upstream $upstream"
		status=1
	fi
done <<<"$platforms"

# A platform added to wasmtime-pure-go must be added above too.
for dir in "$mod"/embedded/*_*/; do
	goplat=$(basename "$dir")
	if ! grep -q "^$goplat " <<<"$platforms"; then
		echo "FAIL $goplat: embedded but not checked by this script"
		status=1
	fi
done

exit $status
