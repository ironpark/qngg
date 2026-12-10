#!/usr/bin/env bash
# Builds the V8 Web Tooling Benchmark (https://github.com/v8/web-tooling-benchmark)
# workloads used by BenchmarkWebTooling into benchmarks/webtooling/dist/:
# one standalone script per workload (~80 MB in total, so not committed),
# plus the license files of every bundled npm package in dist/licenses/.
#
# Steps (pinned and reproducible): download the pinned upstream commit,
# check its SHA-256, `npm ci --ignore-scripts` from its package-lock.json,
# run the two upstream postinstall bundling steps (terser, uglify-js)
# explicitly, then webpack with benchmarks/webtooling/build/webpack.config.js
# instead of the upstream Benchmark.js CLI entry. Finally every bundle is run
# once under Node.js and its result summary is checked against
# benchmarks/webtooling/expected.json.
#
# Requires curl, Node.js (tested with 22) and npm. Building happens in a
# temporary directory; set KEEP_WORK=1 to keep it.
#
# usage: scripts/fetch-web-tooling.sh
set -euo pipefail

commit=4a12828c6a1eed02a70c011bd080445dd319a05f # v0.5.3 + "Update dependencies (#64)"
sha256=6e5e074a033b218379f8e43a355ed72e0c835c8644af8d4ee84f4bed1cace7a7
url=https://codeload.github.com/v8/web-tooling-benchmark/tar.gz/$commit

root=$(cd "$(dirname "$0")/.." && pwd)
pkg=$root/benchmarks/webtooling
dist=$pkg/dist

for tool in curl node npm; do
	command -v "$tool" >/dev/null || {
		echo "fetch-web-tooling: $tool is required" >&2
		exit 1
	}
done

work=$(mktemp -d)
if [[ ${KEEP_WORK:-} == 1 ]]; then
	echo "fetch-web-tooling: working directory $work"
else
	trap 'rm -rf "$work"' EXIT
fi

echo "fetch-web-tooling: downloading web-tooling-benchmark@$commit"
curl -fsSL -o "$work/src.tar.gz" "$url"
got=$( (command -v sha256sum >/dev/null && sha256sum "$work/src.tar.gz" || shasum -a 256 "$work/src.tar.gz") | cut -d' ' -f1)
if [[ $got != "$sha256" ]]; then
	echo "fetch-web-tooling: SHA-256 mismatch for $url: got $got, want $sha256" >&2
	exit 1
fi
mkdir "$work/src"
tar -xzf "$work/src.tar.gz" -C "$work/src" --strip-components 1
cd "$work/src"

echo "fetch-web-tooling: npm ci"
npm ci --ignore-scripts --no-audit --no-fund --loglevel=error

# The upstream postinstall steps, minus `npm run build` (the webpack run below
# replaces it).
mkdir -p build
node node_modules/terser/bin/uglifyjs -b "preamble='const Terser = module.exports = {};'" --self >build/terser-bundled.js
node node_modules/uglify-js/bin/uglifyjs -b "preamble='const UglifyJS = module.exports = {};'" --self >build/uglify-js-bundled.js

echo "fetch-web-tooling: webpack"
cp "$pkg/build/webpack.config.js" qngg-webpack.config.js
# webpack 3 hashes with md4, which OpenSSL 3 (Node.js 17+) only offers
# through the legacy provider.
legacy=
if node --openssl-legacy-provider -e '' 2>/dev/null; then
	legacy=--openssl-legacy-provider
fi
NODE_OPTIONS=$legacy node node_modules/webpack/bin/webpack.js \
	--config qngg-webpack.config.js --json >stats.json

echo "fetch-web-tooling: verifying the bundles under Node.js"
node "$pkg/build/summaries.js" dist "$pkg/driver.js" >summaries.json
node -e '
	const [got, want] = process.argv.slice(1).map(f => require(f));
	let bad = 0;
	for (const k of new Set([...Object.keys(got), ...Object.keys(want)])) {
		if (got[k] !== want[k]) {
			console.error(`${k}: got ${got[k]}, want ${want[k]}`);
			bad++;
		}
	}
	if (bad) process.exit(1);
' "$PWD/summaries.json" "$pkg/expected.json"

rm -rf "$dist"
mkdir -p "$dist/licenses"
cp dist/*.js "$dist/"
cp LICENSE "$dist/LICENSE.web-tooling-benchmark"
node "$pkg/build/licenses.js" "$PWD" stats.json "$dist" >"$dist/licenses/PACKAGES.md"
echo "$commit" >"$dist/VERSION"

du -sh "$dist"
echo "fetch-web-tooling: built $(ls "$dist"/*.js | wc -l | tr -d ' ') workloads in $dist"
