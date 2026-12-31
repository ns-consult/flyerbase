#!/usr/bin/env bash
# Builds what hack/e2e.sh and hack/demo.sh run: the images, and the commands
# that they call on this host. Neither needs the cluster, so it can go on
# beside make dev-up:
#
#   make -j2 dev-up e2e-images && SKIP_BUILD=1 make e2e && SKIP_BUILD=1 make demo
#
# Usage: hack/e2e-images.sh [platform] [demo]   (both, if it names none)
#        hack/e2e-images.sh firebase            (for test/firebase-sdks/cluster.sh)
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
E2E=$ROOT/.dev/e2e
DEMO=$ROOT/.dev/demo
export DOCKERFILE=$ROOT/hack/e2e/Dockerfile
[ $# -gt 0 ] || set -- platform demo

# build puts the Linux programs of these packages into a directory, all in
# one go, which links them side by side.
build() { mkdir -p "$1" && (cd "$ROOT" && CGO_ENABLED=0 GOOS=linux go build -trimpath -o "$1/" "${@:2}"); }

# pack makes an image of a program: pack DIRECTORY PROGRAM.
pack() { docker build -q --build-arg CMD="$2" -t "flyerbase-e2e/$2:e2e" -f "$DOCKERFILE" "$1" >/dev/null; }
export -f pack

platform() {
  local programs=(flyerbase-auth flyerbase-data flyerbase-realtime flyerbase-rules flyerbase-storage
    flyerbase-dispatcher flyerbase-functions flyerbase-config flyerbase-hosting flyerbase-messaging
    flyerbase-hibernate flyerbase-tools flyerbase-sandbox flyerbase-console)
  rm -f "$E2E/images"
  # pushsink is a fake Web Push service for flyerbase-messaging to deliver to.
  build "$E2E" "${programs[@]/#/./cmd/}" ./hack/e2e/pushsink ./hack/e2e/publicfn ./hack/e2e/batch
  # The CLI runs on this host, to publish flag sets and deploy a site.
  (cd "$ROOT" && CGO_ENABLED=0 go build -trimpath -o "$E2E/flyerbase-cli" ./cmd/flyerbase)
  programs+=(pushsink publicfn batch)
  # The sandbox runtime: the executor plus python3, node and bash (ADR-0012).
  # The executor is built here, in place of the Dockerfile's first stage, which
  # would download every module again.
  build "$E2E/sandbox/out" ./cmd/flyerbase-sandbox-exec
  docker build -q -f "$ROOT/deploy/sandbox/Dockerfile" --build-context "build=$E2E/sandbox" \
    -t flyerbase-e2e/flyerbase-sandbox-runtime:e2e "$ROOT" >/dev/null &
  local sandbox=$!
  # A Firebase codebase on the bridge kit, and its functions as the kit writes them.
  docker build -q -f "$ROOT/hack/e2e/codebase/Dockerfile" -t dev.local/codebase:e2e "$ROOT" >/dev/null &
  local codebase=$!
  printf '%s\n' "${programs[@]}" | xargs -P 4 -I{} bash -c 'pack "$0" "$1"' "$E2E" {}
  wait $sandbox
  wait $codebase
  docker run --rm dev.local/codebase:e2e dist/src/codebase-main.js /app --codebase five --image dev.local/codebase:e2e > "$E2E/codebase.yaml"
  printf 'flyerbase-e2e/%s:e2e\n' "${programs[@]}" flyerbase-sandbox-runtime > "$E2E/images"
  # dev.local, as for the demo's agents below: publicfn runs on Knative.
  docker tag flyerbase-e2e/publicfn:e2e dev.local/publicfn:e2e
  printf '%s\n' dev.local/publicfn:e2e dev.local/codebase:e2e >> "$E2E/images"
}

demo() {
  local agents=$DEMO/agents-image
  rm -rf "$DEMO/images" "$agents"
  build "$DEMO" ./cmd/flyerbase-modelgw
  build "$agents" ./cmd/flyerbase-agent ./examples/flyer-triage/cmd/flyer-checker
  cp -r "$ROOT/examples/flyer-triage/agents" "$agents/agents"
  pack "$DEMO" flyerbase-modelgw
  # dev.local: Knative runs it as tagged, without asking a registry for a digest.
  docker build -q -t dev.local/flyer-triage:demo -f "$ROOT/hack/demo/Dockerfile" "$agents" >/dev/null
  printf '%s\n' flyerbase-e2e/flyerbase-modelgw:e2e dev.local/flyer-triage:demo > "$DEMO/images"
}

firebase() {
  local out=$ROOT/.dev/firebase programs=(flyerbase-auth flyerbase-data flyerbase-realtime flyerbase-rules flyerbase-firestore)
  build "$out" "${programs[@]/#/./cmd/}"
  printf '%s\n' "${programs[@]}" | xargs -P 4 -I{} bash -c 'pack "$0" "$1"' "$out" {}
  printf 'flyerbase-e2e/%s:e2e\n' "${programs[@]}" > "$out/images"
}

for part; do "$part"; done
echo "built the images: $*"
