#!/usr/bin/env bash
# Profiles benchmark workloads running under AOT and writes one Markdown
# report, with the raw artifacts next to it: native samples (macOS sample or
# Linux perf, resolved through Wasmtime's perf map), guest profiles and the
# overhead of profiling. docs/profiling.md tells how to read it.
#
# usage: scripts/profile-report.sh [flags] [workload-regexp]
#
#   scripts/profile-report.sh                      # all Octane suites
#   scripts/profile-report.sh '^(Richards|Splay)$'
#   scripts/profile-report.sh -no-native -guest-duration 10s DeltaBlue
#
# Flags go before the regexp; -h lists them. The report is written to
# profile-reports/<date>-<time>/report.md unless -out says otherwise.
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
bin=$(mktemp -d)
trap 'rm -rf "$bin"' EXIT

go -C "$root/benchmarks" build -o "$bin/profile-report" ./cmd/profile-report

cd "$root"
"$bin/profile-report" "$@"
