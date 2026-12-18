#!/usr/bin/env bash
# End-to-end test of the walking skeleton on the local kind cluster (#20).
#
# On top of `make dev-up` it builds the platform images, installs the
# Function controller and the flyerbase-env Helm chart, then checks that a
# person can sign in, write a document and read it back, that a function's
# trigger fires for the write, and that the write left a trace.
#
# Usage: make dev-up && hack/e2e.sh
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
export KUBECONFIG=${KUBECONFIG:-$ROOT/.dev/kubeconfig}
export PATH=$ROOT/.dev/bin:$PATH
CLUSTER=${CLUSTER:-flyerbase}
NS=fb-demo-dev
log() { printf '\n== %s\n' "$*"; }
fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }

log "build images"
SERVICES=(flyerbase-auth flyerbase-data flyerbase-realtime flyerbase-rules flyerbase-storage flyerbase-dispatcher flyerbase-functions)
OUT=$ROOT/.dev/e2e
mkdir -p "$OUT"
cp "$ROOT/hack/e2e/Dockerfile" "$OUT/Dockerfile"
for svc in "${SERVICES[@]}"; do
  (cd "$ROOT" && CGO_ENABLED=0 GOOS=linux go build -trimpath -o "$OUT/$svc" "./cmd/$svc")
  docker build -q --build-arg CMD=$svc -t flyerbase-e2e/$svc:e2e "$OUT" >/dev/null
done
docker build -q -t dev.local/flyerbase-e2e/function-go:e2e "$ROOT/templates/functions/go" >/dev/null
IMAGES=(dev.local/flyerbase-e2e/function-go:e2e)
for svc in "${SERVICES[@]}"; do IMAGES+=("flyerbase-e2e/$svc:e2e"); done
kind load docker-image --name "$CLUSTER" "${IMAGES[@]}" >/dev/null

log "jaeger"
kubectl apply -f "$ROOT/hack/e2e/jaeger.yaml" >/dev/null

log "function controller"
kubectl apply --server-side -k "$ROOT/deploy/functions" >/dev/null
kubectl -n flyerbase-system set image deploy/flyerbase-functions controller=flyerbase-e2e/flyerbase-functions:e2e >/dev/null

log "project env $NS"
kubectl create namespace $NS --dry-run=client -o yaml | kubectl apply -f - >/dev/null
kubectl label namespace $NS flyerbase.dev/project=demo flyerbase.dev/env=dev --overwrite >/dev/null
kubectl -n $NS create configmap e2e-rules --from-file="$ROOT/examples/flyer-triage/rules" \
  --dry-run=client -o yaml | kubectl apply -f - >/dev/null
kubectl -n $NS create secret generic e2e-s3 \
  --from-literal=S3_ACCESS_KEY_ID=fbtest --from-literal=S3_SECRET_ACCESS_KEY=fbtestsecret \
  --dry-run=client -o yaml | kubectl apply -f - >/dev/null
helm upgrade --install demo-dev "$ROOT/deploy/charts/flyerbase-env" -n $NS \
  -f "$ROOT/hack/e2e/values.yaml" --wait --timeout 10m
kubectl -n flyerbase-system rollout status deploy/flyerbase-functions --timeout=5m
kubectl -n observability rollout status deploy/jaeger --timeout=5m

log "function"
kubectl apply -f "$ROOT/hack/e2e/function.yaml" >/dev/null
kubectl -n $NS wait function/echo --for=condition=Ready --timeout=5m

PIDS=()
trap 'kill "${PIDS[@]}" 2>/dev/null || true' EXIT
forward() { kubectl -n "$1" port-forward "svc/$2" "$3:$4" >/dev/null & PIDS+=($!); }
forward $NS flyerbase-auth 18080 8080
forward $NS flyerbase-data 18081 8080
forward $NS flyerbase-realtime 18082 8080
forward observability jaeger 18686 16686
sleep 3

log "sign in"
TOKEN=$(curl -fsS -X POST http://127.0.0.1:18080/v1/accounts:signInAnonymously | jq -r .access_token)
[ -n "$TOKEN" ] && [ "$TOKEN" != null ] || fail "no token"
PAYLOAD=$(cut -d. -f2 <<<"$TOKEN" | tr '_-' '/+')
while [ $((${#PAYLOAD} % 4)) -ne 0 ]; do PAYLOAD+="="; done
UID_=$(base64 -d <<<"$PAYLOAD" | jq -r .sub)
[ -n "$UID_" ] || fail "no sub in token"
echo "signed in as $UID_"

log "listen"
ID=e2e-$(date +%s)
# A document listener over SSE; the write below must reach it as a change.
LISTEN=$OUT/listen.txt
curl -fsSN "http://127.0.0.1:18082/v1/listen?doc=events/$ID" -H "Authorization: Bearer $TOKEN" >"$LISTEN" 2>&1 &
PIDS+=($!)
for _ in $(seq 1 30); do grep -q '^event: snapshot' "$LISTEN" && break; sleep 1; done
grep -q '^event: snapshot' "$LISTEN" || fail "no snapshot from realtime: $(cat "$LISTEN")"

log "write a document"
WRITE=$(curl -fsS -X POST "http://127.0.0.1:18081/v1/documents/events/$ID" \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d "{\"owner\": \"$UID_\", \"status\": \"pending\", \"title\": \"Jazz night\"}")
echo "$WRITE"
VERSION=$(jq -r .version <<<"$WRITE")

log "read it back"
READ=$(curl -fsS "http://127.0.0.1:18081/v1/documents/events/$ID?minVersion=$VERSION" -H "Authorization: Bearer $TOKEN")
echo "$READ"
[ "$(jq -r .data.title <<<"$READ")" = "Jazz night" ] || fail "read back $READ"

log "listener sees the change"
for _ in $(seq 1 30); do grep -q '"Jazz night"' "$LISTEN" && break; sleep 1; done
grep -A1 '^event: change' "$LISTEN" | grep -q '"Jazz night"' || fail "realtime listener never saw the write: $(cat "$LISTEN")"
echo "listener got: $(grep -A1 '^event: change' "$LISTEN" | grep '^data:' | head -1 | cut -c1-160)"

log "archiver running"
kubectl -n $NS rollout status deploy/flyerbase-archiver --timeout=2m
kubectl -n $NS logs deploy/flyerbase-archiver --tail=5

log "trigger fires"
for _ in $(seq 1 60); do
  if kubectl -n $NS logs -l serving.knative.dev/service=echo -c function --tail=-1 2>/dev/null | grep -q "events/$ID"; then
    echo "function saw events/$ID"; FIRED=1; break
  fi
  sleep 2
done
[ "${FIRED:-}" = 1 ] || { kubectl -n $NS logs deploy/flyerbase-dispatcher --tail=50 || true; fail "function never saw events/$ID"; }

log "trace present"
# Jaeger v2's query API (api_v3); a trace search needs a time window.
SINCE=$(date -u -d '-30 min' +%Y-%m-%dT%H:%M:%SZ)
UNTIL=$(date -u -d '+5 min' +%Y-%m-%dT%H:%M:%SZ)
for _ in $(seq 1 30); do
  SERVICES=$(curl -fsS http://127.0.0.1:18686/api/v3/services 2>/dev/null | jq -r '.services[]?' || true)
  [ -n "$SERVICES" ] || SERVICES=$(curl -fsS http://127.0.0.1:18686/api/services 2>/dev/null | jq -r '.data[]?' || true)
  if grep -q flyerbase-data <<<"$SERVICES"; then
    N=$(curl -fsS "http://127.0.0.1:18686/api/v3/traces?query.service_name=flyerbase-data&query.start_time_min=$SINCE&query.start_time_max=$UNTIL" 2>/dev/null |
      jq -s '[.[].result.resourceSpans[]?] | length' || echo 0)
    [ "${N:-0}" -gt 0 ] || N=$(curl -fsS "http://127.0.0.1:18686/api/traces?service=flyerbase-data&limit=20" 2>/dev/null |
      jq '.data | length' || echo 0)
    if [ "${N:-0}" -gt 0 ]; then
      echo "traces from flyerbase-data found (services: $(tr '\n' ' ' <<<"$SERVICES"))"; TRACED=1; break
    fi
  fi
  sleep 2
done
[ "${TRACED:-}" = 1 ] || fail "no flyerbase-data traces in Jaeger (services: ${SERVICES:-none})"

log "PASS"
