#!/usr/bin/env bash
# Replays each changed ruleset's recorded requests against the base branch
# version and prints one Markdown report (issue #90).
#
#   hack/rules-diff.sh <base-ref> > report.md
#
# A ruleset is a directory with a .cedarschema file. It takes part when it
# has replay/requests.jsonl (and optionally replay/entities.json). Exit code
# is 0; the report says whether decisions change. With FAIL_ON_CHANGE=1 it
# exits 3 when any decision changes.
set -euo pipefail

base=${1:?usage: hack/rules-diff.sh <base-ref>}
bin=$(mktemp -d)
trap 'rm -rf "$bin"' EXIT
go build -o "$bin/" ./cmd/flyerbase-rules

changed=$(git diff --name-only "$base"...HEAD -- '*.cedar' '*.cedarschema' '*/replay/*' || true)
# The ruleset of a changed file is the nearest directory at or above it with
# a .cedarschema (policies may sit in subfolders, as cedar-check allows).
dirs=$(for f in $changed; do
  d=$(dirname "$f")
  while [[ $d != . && $d != / ]]; do
    if ls "$d"/*.cedarschema >/dev/null 2>&1; then echo "$d"; break; fi
    d=$(dirname "$d")
  done
done | sort -u)

echo "<!-- flyerbase-rules-diff -->"
echo "## Ruleset replay"
echo
if [[ -z $dirs ]]; then
  echo "No ruleset changed."
  exit 0
fi
flips=0
for d in $dirs; do
  echo "#### \`$d\`"
  echo
  if [[ ! -f $d/replay/requests.jsonl ]]; then
    echo "No recorded requests. Add \`$d/replay/requests.jsonl\` to replay this ruleset."
    echo
    continue
  fi
  old="$bin/base/$d"
  mkdir -p "$old"
  if ! git archive "$base" "$d" 2>/dev/null | tar -x -C "$bin/base"; then
    echo "New ruleset, nothing to compare against."
    echo
    continue
  fi
  args=(-live "$old" -candidate "$d" -requests "$d/replay/requests.jsonl" -now 2026-12-17T12:00:00Z -max 30)
  [[ -f $d/replay/entities.json ]] && args+=(-entities "$d/replay/entities.json")
  set +e
  "$bin/flyerbase-rules" diff "${args[@]}" -fail-on-change
  rc=$?
  set -e
  [[ $rc -ne 0 ]] && flips=1
  echo
done
if [[ ${FAIL_ON_CHANGE:-0} == 1 && $flips == 1 ]]; then
  exit 3
fi
