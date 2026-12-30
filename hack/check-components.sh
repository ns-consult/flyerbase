#!/usr/bin/env bash
# Look at the programs of others that an install runs (deploy/components.yaml)
# and write to REPORT what needs a look: no support, a newer patch, or critical
# vulnerabilities that a newer version fixes. The report is empty if nothing does.
#
# Usage: hack/check-components.sh REPORT
# Needs Go, grype (GRYPE) and the internet.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
REPORT=$(realpath -m "${1:?usage: hack/check-components.sh REPORT}")
GRYPE=${GRYPE:-grype}
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT
cd "$ROOT"

go build -o "$WORK/components" ./hack/components
"$WORK/components" support > "$WORK/support"
"$WORK/components" images > "$WORK/images"
"$GRYPE" db update >/dev/null

# An image that can't be read is an error, not one without a finding.
while IFS=$'\t' read -r name image; do
  echo "$name: $image" >&2
  "$GRYPE" "registry:$image" --only-fixed -o json --file "$WORK/scan.json" </dev/null >/dev/null 2>"$WORK/log" ||
    { cat "$WORK/log" >&2; exit 1; }
  jq -r --arg name "$name" --arg image "${image%@sha256:*}" '
    [.matches[] | select(.vulnerability.severity == "Critical") | {id: .vulnerability.id, pkg: "\(.artifact.name) \(.artifact.version)"}] | unique
    | select(length > 0)
    | "- **\($name)** `\($image)`: " + (map("\(.id) in \(.pkg)") | join(", "))' "$WORK/scan.json" >> "$WORK/found"
done < "$WORK/images"

{
  if [ -s "$WORK/support" ]; then printf 'Support and patches:\n\n'; cat "$WORK/support"; echo; fi
  if [ -s "$WORK/found" ]; then printf 'Critical vulnerabilities that a newer version of the part fixes. Whether the component uses that part this way is for a person to see:\n\n'; cat "$WORK/found"; fi
} > "$REPORT"
