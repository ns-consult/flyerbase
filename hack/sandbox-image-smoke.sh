#!/usr/bin/env bash
# Builds the sandbox runtime image (deploy/sandbox/Dockerfile) and runs one
# program per language through its executor, the way flyerbase-sandbox
# calls it, with the same read-only root and tmpfs work directory as the
# SandboxTemplate. Used by CI; needs docker and curl. RUNTIME=runsc runs it
# under gVisor, as the cluster does (docker needs a runsc runtime configured).
set -euo pipefail
image=${IMAGE:-flyerbase-sandbox-runtime:smoke}
docker build -f deploy/sandbox/Dockerfile -t "$image" .
name=fb-sandbox-smoke
docker rm -f "$name" >/dev/null 2>&1 || true
trap 'docker rm -f "$name" >/dev/null 2>&1 || true' EXIT
docker run -d --name "$name" --runtime "${RUNTIME:-runc}" --read-only --tmpfs /work:uid=65532,gid=65532 --cap-drop ALL \
  --security-opt no-new-privileges -p 127.0.0.1:18888:8888 "$image" >/dev/null
for _ in $(seq 30); do curl -fsS http://127.0.0.1:18888/healthz >/dev/null 2>&1 && break; sleep 1; done

run() { # language code want
  out=$(curl -fsS -X POST http://127.0.0.1:18888/v1/run \
    -d "{\"language\":\"$1\",\"code\":$(printf '%s' "$2" | python3 -c 'import json,sys;print(json.dumps(sys.stdin.read()))'),\"timeoutNanos\":10000000000,\"maxOutput\":4096}")
  if ! grep -q "$3" <<<"$out"; then
    echo "FAIL $1: want $3, got $out" >&2
    exit 1
  fi
  echo "ok   $1: $out"
}
run python 'import json; print(json.dumps({"sum": sum(range(10))}))' '\\"sum\\": 45'
run javascript 'console.log([1,2,3].map(x => x * 2).join(","))' '2,4,6'
run bash 'id -u; touch /etc/x 2>/dev/null || echo read-only' '65532\\nread-only'
