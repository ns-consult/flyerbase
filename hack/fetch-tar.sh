#!/usr/bin/env bash
# Downloads a tool's archive and unpacks it, for CI:
#
#   hack/fetch-tar.sh <url> <directory> [<member>...]
#
# It downloads to a file first: an error page never reaches tar, and a retry
# after a broken download starts over.
set -euo pipefail

url=$1 dir=$2
shift 2
file=$(mktemp)
trap 'rm -f "$file"' EXIT
curl -fsSL --retry 5 --retry-all-errors --max-time 300 -o "$file" "$url"
mkdir -p "$dir"
tar -xf "$file" -C "$dir" "$@"
