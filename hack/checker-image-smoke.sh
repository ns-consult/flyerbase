#!/usr/bin/env bash
# Builds the checker image (deploy/checker/Dockerfile), starts its check
# executor the way a sandbox pod runs it, with a read-only root, /work as
# its only writable place and no capabilities, and checks real hand-ins in
# it (TestCheckerImage): the gates and the hidden tests must come out as
# the local runner's do, this repository must build, one that takes ever more
# memory must fail and leave the executor alone, and the checks must use
# what the image has compiled already. Used by CI; needs docker, curl and go.
# RUNTIME=runsc runs it under gVisor, as the cluster does (docker needs a
# runsc runtime configured). IMAGE=name skips the build and uses that image.
set -euo pipefail
image=${IMAGE:-}
if [ -z "$image" ]; then
  image=flyerbase-checker:smoke
  docker build -f deploy/checker/Dockerfile -t "$image" .
fi
name=fb-checker-smoke
docker rm -f "$name" >/dev/null 2>&1 || true
trap 'docker rm -f "$name" >/dev/null 2>&1 || true' EXIT
# A tmpfs is noexec unless asked, and go test runs the binaries it builds.
docker run -d --name "$name" --runtime "${RUNTIME:-runc}" --read-only \
  --tmpfs /work:exec,uid=65532,gid=65532,size=2g --cap-drop ALL \
  --security-opt no-new-privileges -e FLYERBASE_CHECK_MEMORY=$((4 << 30)) \
  -p 127.0.0.1:18889:8888 "$image" >/dev/null
for _ in $(seq 30); do curl -fsS http://127.0.0.1:18889/healthz >/dev/null 2>&1 && break; sleep 1; done
curl -fsS http://127.0.0.1:18889/healthz >/dev/null
if [ "$(docker exec "$name" id -u)" != 65532 ]; then
  echo "FAIL: the executor doesn't run as uid 65532" >&2
  exit 1
fi
# The Node check runs all of the Firebase bridge's tests three times, which takes a slow
# runner more than the ten minutes that go test gives by itself.
FLYERBASE_CHECK_EXEC_URL=http://127.0.0.1:18889 go test -count=1 -timeout 20m -run '^TestCheckerImage' -v ./internal/checker
# Go's library alone makes about 400 of them, and the modules many more.
compiled=$(docker exec "$name" find /work/.cache/go-build -type f -name '*-d' | wc -l)
linked=$(docker exec "$name" find /work/.cache/go-build -type l | wc -l)
echo "build cache: $linked entries from the image, $compiled compiled by the checks"
if [ "$linked" -lt 5000 ] || [ "$compiled" -gt 300 ]; then
  echo "FAIL: the checks don't build with the image's cache (/opt/go-build)" >&2
  exit 1
fi
