#!/usr/bin/env bash
# Minimal profile test: install a project env with
# deploy/charts/flyerbase-env/values-minimal.yaml (core data, auth and
# realtime, one replica each, every optional component off) and check that
# it runs only those, and that a user can sign in, write, read back and
# listen.
#
# On top of `make dev-up`. Builds the four services it runs as
# flyerbase-e2e/<svc>:$TAG unless SKIP_BUILD=1 (the upgrade job has built
# them as :to already).
#
# Usage: make dev-up && make minimal
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
export KUBECONFIG=${KUBECONFIG:-$ROOT/.dev/kubeconfig}
export PATH=$ROOT/.dev/bin:$PATH
CLUSTER=${CLUSTER:-flyerbase}
TAG=${TAG:-minimal}
NS=fb-mini-dev
RELEASE=mini-dev
OUT=$ROOT/.dev/minimal
# flyerbase-data serves realtime listeners too (realtime.embedded).
SERVICES=(flyerbase-auth flyerbase-data flyerbase-rules)
log() { printf '\n== %s\n' "$*"; }
fail() { printf 'FAIL: %s\n' "$*" >&2; kubectl -n $NS get pods,cluster.postgresql.cnpg.io -o wide >&2 || true; exit 1; }
mkdir -p "$OUT"

if [ "${SKIP_BUILD:-}" != 1 ]; then
  log "build ${SERVICES[*]}"
  cp "$ROOT/hack/e2e/Dockerfile" "$OUT/Dockerfile"
  imgs=()
  for svc in "${SERVICES[@]}"; do
    (cd "$ROOT" && CGO_ENABLED=0 GOOS=linux go build -trimpath -o "$OUT/$svc" "./cmd/$svc")
    docker build -q --build-arg CMD="$svc" -t "flyerbase-e2e/$svc:$TAG" "$OUT" >/dev/null
    imgs+=("flyerbase-e2e/$svc:$TAG")
  done
  kind load docker-image --name "$CLUSTER" "${imgs[@]}" >/dev/null
fi

log "install the minimal profile"
kubectl create namespace $NS --dry-run=client -o yaml | kubectl apply -f - >/dev/null
kubectl label namespace $NS flyerbase.dev/project=mini flyerbase.dev/env=dev --overwrite >/dev/null
[ -f "$OUT/signing.pem" ] || openssl ecparam -name prime256v1 -genkey -noout -out "$OUT/signing.pem"
kubectl -n $NS create secret generic auth-keys --from-file=key.pem="$OUT/signing.pem" \
  --dry-run=client -o yaml | kubectl apply -f - >/dev/null
kubectl -n $NS create configmap rules --from-file="$ROOT/examples/flyer-triage/rules" \
  --dry-run=client -o yaml | kubectl apply -f - >/dev/null
"$ROOT/hack/operator-ready.sh" $NS
START=$(date +%s)
helm upgrade --install $RELEASE "$ROOT/deploy/charts/flyerbase-env" -n $NS \
  -f "$ROOT/deploy/charts/flyerbase-env/values-minimal.yaml" \
  --set project=mini --set env=dev \
  --set images.repository=flyerbase-e2e --set images.tag="$TAG" --set images.pullPolicy=Never \
  --set auth.keysSecret=auth-keys --set rules.existingConfigMap=rules --set data.types.events=Event \
  --wait --timeout 10m
echo "ready in $(($(date +%s) - START)) s"

log "only the core runs"
DEPLOYS=$(kubectl -n $NS get deploy -o jsonpath='{range .items[*]}{.metadata.name}={.spec.replicas}{"\n"}{end}' | sort | paste -sd' ')
echo "deployments: $DEPLOYS"
[ "$DEPLOYS" = "flyerbase-auth=1 flyerbase-data=1 flyerbase-rules=1" ] ||
  fail "want auth, data (with realtime) and rules with one replica each, got: $DEPLOYS"
PG=$(kubectl -n $NS get cluster.postgresql.cnpg.io -o jsonpath='{.items[*].spec.instances}')
[ "$PG" = 1 ] || fail "want one Postgres instance, got: $PG"
PODS=$(kubectl -n $NS get pods --field-selector=status.phase=Running --no-headers | wc -l | tr -d ' ')
echo "running pods: $PODS"
kubectl -n $NS get pods -o custom-columns='NAME:.metadata.name,CPU:.spec.containers[*].resources.requests.cpu,MEMORY:.spec.containers[*].resources.requests.memory'

PIDS=()
forward() { kubectl -n $NS port-forward "svc/$1" "$2:8080" >/dev/null & PIDS+=($!); }
trap '[ ${#PIDS[@]} -eq 0 ] || kill "${PIDS[@]}" 2>/dev/null || true' EXIT
forward flyerbase-auth 19080
forward flyerbase-data 19081
forward flyerbase-realtime 19082
for p in 19080 19081 19082; do
  for _ in $(seq 1 30); do curl -s -o /dev/null "http://127.0.0.1:$p/healthz" && break; sleep 1; done
done

log "sign in, write, read, listen"
SIGNIN=$(curl -fsS -X POST http://127.0.0.1:19080/v1/accounts:signInAnonymously)
TOKEN=$(jq -r .access_token <<<"$SIGNIN")
[ -n "$TOKEN" ] && [ "$TOKEN" != null ] || fail "no token: $SIGNIN"
UID_=$(jq -r .uid <<<"$SIGNIN")
ID=mini-$(date +%s)
LISTEN=$OUT/listen.txt
curl -fsSN "http://127.0.0.1:19082/v1/listen?doc=events/$ID" -H "Authorization: Bearer $TOKEN" >"$LISTEN" 2>&1 &
PIDS+=($!)
for _ in $(seq 1 30); do grep -q '^event: snapshot' "$LISTEN" && break; sleep 1; done
grep -q '^event: snapshot' "$LISTEN" || fail "no snapshot from realtime: $(cat "$LISTEN")"
WRITE=""
for _ in $(seq 1 30); do
  WRITE=$(curl -fsS -X POST "http://127.0.0.1:19081/v1/documents/events/$ID" -H "Authorization: Bearer $TOKEN" \
    -H 'Content-Type: application/json' -d "{\"owner\": \"$UID_\", \"status\": \"pending\", \"title\": \"Minimal\"}") && break
  sleep 2
done
VERSION=$(jq -r .version <<<"$WRITE")
[ -n "$VERSION" ] && [ "$VERSION" != null ] || fail "write failed: $WRITE"
READ=$(curl -fsS "http://127.0.0.1:19081/v1/documents/events/$ID?minVersion=$VERSION" -H "Authorization: Bearer $TOKEN")
[ "$(jq -r .data.title <<<"$READ")" = Minimal ] || fail "read back $READ"
for _ in $(seq 1 30); do grep -q '"Minimal"' "$LISTEN" && break; sleep 1; done
grep -A1 '^event: change' "$LISTEN" | grep -q '"Minimal"' || fail "the listener never saw the write: $(cat "$LISTEN")"
echo "PASS: minimal profile serves sign-in, writes, reads and listeners with $PODS pods"
