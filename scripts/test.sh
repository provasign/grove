#!/usr/bin/env bash
# test.sh [-p i/n] [go test flags]: every test of the module, in less time.
#
# Go runs the tests of one package one after another, so a few large packages
# keep one core busy for minutes. Here each of them is split into shares that
# run side by side. The tests are listed from the code each time: a new one is
# always in some share.
#
# Go's own result cache works as usual: shares whose code did not change are
# answered from it. Add -count=1 to run them all the same.
#
# -p i/n runs one of n parts, for n machines. TEST_JOBS sets how many shares run
# at once (half the cores when unset:
# the disk is the limit, and more gained nothing).
set -euo pipefail

# run FILE: one share. Line 1 its name, line 2 its packages, line 3 its tests.
if [ "${1-}" = "--share" ]; then
  file=$2; shift 2
  { read -r name; read -r packages; read -r tests || true; } < "$file"
  start=$SECONDS
  # shellcheck disable=SC2086 # a list of packages
  if go test $packages ${tests:+-run "$tests"} "$@" > "$file.log" 2>&1; then
    cached=; [ "$(grep -c '^ok' "$file.log")" != "$(grep -c '^ok.*(cached)' "$file.log")" ] || cached=' cached'
    echo "ok    $name $((SECONDS - start))s$cached"
  else
    echo "FAIL  $name $((SECONDS - start))s"
    grep -vE '^ok|no test files' "$file.log" | tail -80
    exit 1
  fi
  exit
fi

cd "$(dirname "$0")/.."
export GOWORK=${GOWORK-off} # as in the Makefile: the pinned modules
# Packages worth splitting, with the number of shares.
split=$(cat scripts/test-shares)
part=1 parts=1
if [ "${1-}" = "-p" ]; then part=${2%/*} parts=${2#*/}; shift 2; fi
jobs=${TEST_JOBS:-$(( ($(getconf _NPROCESSORS_ONLN 2>/dev/null || echo "${NUMBER_OF_PROCESSORS:-4}") + 1) / 2 ))}
dir=$(mktemp -d); trap 'rm -rf "$dir"' EXIT

# Flags that change the build are needed to list the tests as well.
build=(); for f in "$@"; do case "$f" in -race | -tags=*) build+=("$f") ;; esac; done
pids=()
while read -r package n; do
  [ -n "$package" ] || continue
  go test ${build[@]+"${build[@]}"} -list '^(Test|Example|Fuzz)' "./$package" > "$dir/list-${package//\//-}" &
  pids+=($!)
done <<< "$split"
for p in "${pids[@]}"; do wait "$p" || { grep -hvE '^(Test|Example|Fuzz|ok )' "$dir"/list-* || true; echo "FAILED: tests do not build"; exit 1; }; done

shares=0
share() { # name, packages, tests
  shares=$((shares + 1))
  [ $((shares % parts)) -ne $((part % parts)) ] || printf '%s\n' "$@" > "$dir/$(printf 'share-%03d' $shares)"
}
skip=$(awk 'NF {printf "%s/%s$", sep, $1; sep="|"}' <<< "$split")
share "other packages" "$(go list ./... | grep -vE "$skip" | paste -sd ' ' -)"
while read -r package n; do
  [ -n "$package" ] || continue
  tests=$(grep -E '^(Test|Example|Fuzz)' "$dir/list-${package//\//-}") || { echo "no tests in $package"; exit 1; }
  for ((i = 0; i < n; i++)); do
    mine=$(awk -v n="$n" -v i="$i" 'NR % n == i' <<< "$tests" | paste -sd '|' -)
    [ -z "$mine" ] || share "$package $((i + 1))/$n" "./$package" "^($mine)\$"
  done
done <<< "$split"

start=$SECONDS
status=0
find "$dir" -name 'share-*' | sort | xargs -P "$jobs" -I{} bash scripts/test.sh --share {} "$@" || status=1
echo "$([ $status = 0 ] && echo passed || echo FAILED) in $((SECONDS - start))s, $jobs shares at a time"
exit $status
