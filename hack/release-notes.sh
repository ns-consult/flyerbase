#!/usr/bin/env bash
# Prints the notes of a release: its section of CHANGELOG.md. Fails if there is
# none, or if it doesn't say what breaks and what an operator must do by hand.
#
#   hack/release-notes.sh v0.1.0
#
# A prerelease, v0.1.0-rc.1, has the notes of 0.1.0. Links to files of the
# repository lead to the files of that version.
set -euo pipefail

version=${1:?a version, v0.1.0}
changelog=${CHANGELOG:-$(dirname "$0")/../CHANGELOG.md}
number=${version#v}
number=${number%%-*}

notes=$(awk -v want="## $number" '/^## /{on = ($0 == want); next} on' "$changelog")
for part in Breaking "Steps by hand"; do
  grep -qx "### $part" <<<"$notes" ||
    { echo "CHANGELOG.md has no section \"## $number\" with \"### $part\"" >&2; exit 1; }
done
base=https://github.com/ns-consult/flyerbase/blob/$version
sed -E "s|\]\(([^):]+)\)|](${base}/\1)|g" <<<"$notes"
