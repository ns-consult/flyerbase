#!/usr/bin/env bash
# The ruleset of hack/region-drill.sh: that of the flyer demo, and owners may
# delete their files. Prints the directory it made.
set -euo pipefail
FROM=$(cd "$(dirname "$0")/../../examples/flyer-triage/rules" && pwd)
OUT=$(mktemp -d)
cp "$FROM"/*.cedar "$OUT/"
sed 's/^action readObject, writeObject applies/action readObject, writeObject, deleteObject applies/' "$FROM/schema.cedarschema" >"$OUT/schema.cedarschema"
grep -q deleteObject "$OUT/schema.cedarschema" || { echo "the demo's schema has changed" >&2; exit 1; }
cat >"$OUT/99-owner-deletes.cedar" <<'EOF'
@id("flyer-delete-own")
permit (
  principal is User,
  action == Action::"deleteObject",
  resource in Folder::"flyers"
)
when { resource has owner && resource.owner == principal };
EOF
echo "$OUT"
