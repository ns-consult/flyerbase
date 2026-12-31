#!/usr/bin/env bash
# The ruleset of hack/region-drill.sh: that of the flyer demo, and owners may
# delete their files. Prints the directory it made.
set -euo pipefail
HERE=$(cd "$(dirname "$0")" && pwd)
OUT=$(mktemp -d)
cp "$HERE"/../../examples/flyer-triage/rules/*.cedar "$HERE/owner-deletes.cedar" "$OUT/"
sed 's/^action readObject, writeObject applies/action readObject, writeObject, deleteObject applies/' \
  "$HERE/../../examples/flyer-triage/rules/schema.cedarschema" >"$OUT/schema.cedarschema"
grep -q deleteObject "$OUT/schema.cedarschema" || { echo "the demo's schema has changed" >&2; exit 1; }
echo "$OUT"
