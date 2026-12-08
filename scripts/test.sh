#!/usr/bin/env bash
set -euo pipefail

scriptDir="$(cd -- "$(dirname "$0")" >/dev/null 2>&1 && pwd -P)"
repoRoot="$(cd -- "$scriptDir/.." >/dev/null 2>&1 && pwd -P)"
cd "$repoRoot"

mkdir -p "$repoRoot/coverage"
coverageFile="$repoRoot/coverage/coverage"
gotestsum -f testname \
  --debug \
  -- \
  ./... \
  -v \
  -failfast \
  -race \
  -count=1 \
  -coverprofile="$coverageFile.out" \
  -covermode=atomic
go tool cover -html="$coverageFile.out" -o "$coverageFile.html"
