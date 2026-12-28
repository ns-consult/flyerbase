#!/usr/bin/env bash
# Says whether what is checked out changes any of these paths since it left the main
# branch: "changed" or "same". What main gained after that is no change of its own: beta
# is built on an older commit of main, and so are the changes that agents make for it.
#
#   hack/changed-since-main.sh <path>...
#
# A commit of main itself counts as a change, and so does what it can't find out.
set -uo pipefail

changed() { echo "$1" >&2; echo changed; exit 0; }

# A job's checkout has only the newest commit. Of all others this fetches no files.
how=(--quiet --no-tags)
[ "$(git rev-parse --is-shallow-repository)" != true ] || how+=(--unshallow --filter=tree:0)
git fetch "${how[@]}" origin main || changed "can't fetch main"
base=$(git merge-base FETCH_HEAD HEAD) || changed "can't tell where it left main"
[ "$base" != "$(git rev-parse HEAD)" ] || changed "$base is on main"
diff=$(git diff --name-only "$base" HEAD -- "$@") || changed "can't compare with $base"
[ -z "$diff" ] || changed "since $base: $(echo "$diff" | head -5 | tr '\n' ' ')"
echo "none of them changed since $base" >&2
echo same
