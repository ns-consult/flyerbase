#!/usr/bin/env bash
# Fails unless anyone can pull a release's images and chart: GitHub makes each new
# package private, and only a person can change that (docs/releasing.md).
#
#   hack/release-public.sh v0.1.0 '[{"name":"flyerbase-data","digest":"sha256:..."}]'
set -euo pipefail
version=${1:?a version} list=${2:?the images as JSON}
private=()
check() { # check REPOSITORY TAG
  local token
  token=$(curl -fsS "https://ghcr.io/token?service=ghcr.io&scope=repository:$1:pull" | jq -r .token) || token=
  curl -fsS -o /dev/null -H "Authorization: Bearer $token" \
    -H 'Accept: application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json' \
    "https://ghcr.io/v2/$1/manifests/$2" 2>/dev/null || private+=("$1")
}
while read -r name; do check "ns-consult/flyerbase/$name" "$version"; done < <(jq -r '.[].name' <<< "$list")
check ns-consult/charts/flyerbase-env "${version#v}"
check ns-consult/charts/flyerbase-identity "${version#v}"
if [ "${#private[@]}" -gt 0 ]; then
  echo "Not public yet. Set each to public under https://github.com/orgs/ns-consult/packages, and run this job again:"
  printf '  %s\n' "${private[@]}"
  exit 1
fi
echo "All of $version can be pulled without credentials."
