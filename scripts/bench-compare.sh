#!/usr/bin/env bash
# Compares the benchmarks of a base commit with those of the working tree on
# this machine and prints benchstat's comparison. The runs of the two
# alternate, so that a change in the machine's load affects both alike. The
# result is a report, not a gate: shared CI runners vary by more than the
# differences worth noticing.
#
# usage: scripts/bench-compare.sh <base commit> [count]
set -euo pipefail

base=$1
count=${2:-6}
root_bench=${ROOT_BENCH:-'EvalFactorial|GoFunctionCall|ValueProperties$|CallFromGo|SnapshotRestore|RuntimeNew'}
aot_bench=${AOT_BENCH:-'AOTVsInterpreter'}

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

mkdir "$work/base"
git archive "$base" | tar -x -C "$work/base"

build() { # side dir
	(cd "$2" && go test -c -o "$work/root.$1" . && go test -c -o "$work/aot.$1" ./aot)
}
build base "$work/base"
build head .

dir_base=$work/base
dir_head=$PWD

for _ in $(seq "$count"); do
	for side in base head; do
		dir=dir_$side
		(cd "${!dir}" && "$work/root.$side" -test.run '^$' -test.bench "$root_bench" -test.benchtime 200ms) >>"$work/$side.txt"
		(cd "${!dir}/aot" && "$work/aot.$side" -test.run '^$' -test.bench "$aot_bench" -test.benchtime 200ms) >>"$work/$side.txt"
	done
done

go run golang.org/x/perf/cmd/benchstat@latest "base=$work/base.txt" "head=$work/head.txt"
