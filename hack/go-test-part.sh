#!/usr/bin/env bash
# Runs one of several parts of these packages' tests with -race, so that jobs can share them.
#
#   hack/go-test-part.sh <i>/<n> <package>...
#
# Every test is in exactly one of the n parts: the names in the packages' test files are
# sorted, and part i has each nth of them. So a new test needs no change here, and the parts
# take about the same time, since tests with similar names mostly do.
set -euo pipefail

part=${1%/*} of=${1#*/}
shift
if ! [[ $part/$of =~ ^[1-9][0-9]*/[1-9][0-9]*$ ]] || [ "$part" -gt "$of" ] || [ $# -eq 0 ]; then
  echo "usage: hack/go-test-part.sh <i>/<n> <package>..." >&2
  exit 2
fi
# Go ends a package after ten minutes. On a slow runner internal/dataapi takes nearly that.
limit=20m
[ "$of" -gt 1 ] || exec go test -race -timeout "$limit" "$@"
files='{{$dir := .Dir}}{{range .TestGoFiles}}{{$dir}}/{{.}}{{"\n"}}{{end}}{{range .XTestGoFiles}}{{$dir}}/{{.}}{{"\n"}}{{end}}'
names=$(go list -f "$files" "$@" | sed '/^$/d' | xargs -d '\n' grep -hoE '^func (Test|Example|Fuzz)[^(]*' |
  cut -d' ' -f2 | LC_ALL=C sort -u | awk -v i="$part" -v n="$of" 'NR % n == i % n' | paste -sd'|')
if [ -z "$names" ]; then
  echo "none of the tests is in part $part of $of"
  exit 0
fi
exec go test -race -timeout "$limit" -run "^($names)\$" "$@"
