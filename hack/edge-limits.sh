#!/usr/bin/env bash
# Send requests through a real Envoy with the configuration that Envoy Gateway
# makes of deploy/gateway, and check the request limits: one client over its
# limit gets 429 while others are served (test/edge-limits). Needs Go, network
# access to github.com, and the translation from hack/check-edge.sh.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
# shellcheck source=/dev/null
source "$ROOT/deploy/dev/versions.env"
WORK="${EDGE_CHECK_DIR:-$ROOT/.dev/edge-check}"
[ -f "$WORK/xds.yaml" ] || { echo "run hack/check-edge.sh first" >&2; exit 1; }

# The Envoy that this Envoy Gateway release runs, by its own default.
version="$(grep -aoE 'envoyproxy/envoy:distroless-v[0-9]+\.[0-9]+\.[0-9]+' "$WORK/egctl-$ENVOY_GATEWAY_VERSION" | head -1 | sed 's/.*-v//')" || true
[ -n "$version" ] || { echo "can't tell which Envoy $ENVOY_GATEWAY_VERSION runs" >&2; exit 1; }
envoy="$WORK/envoy-$version"
if [ ! -x "$envoy" ]; then
  curl -fsSL --retry 3 -o "$envoy.tmp" "https://github.com/envoyproxy/envoy/releases/download/v$version/envoy-$version-linux-x86_64"
  chmod +x "$envoy.tmp" && mv "$envoy.tmp" "$envoy"
fi
cd "$ROOT"
ENVOY="$envoy" EDGE_XDS="$WORK/xds.yaml" go test -count=1 -v ./test/edge-limits
