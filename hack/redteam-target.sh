#!/usr/bin/env bash
# Fresh throwaway installs for flyerbase-redteam (docs/redteam.md), on the
# local dev cluster (`make dev-up`), never a shared or hosted one.
#
#   hack/redteam-target.sh up NAME     install the minimal profile as its own
#                                      project, print {"urls": {...}} last
#   hack/redteam-target.sh down NAME   remove it
#
# Each install is its own namespace, project (so its own JetStream streams),
# Postgres and signing key: nothing carries over from one to the next. The
# services are reached through kubectl port-forwards on loopback.
#
# Images are built once as flyerbase-e2e/<svc>:redteam from this checkout;
# set REBUILD=1 to build again, or SKIP_BUILD=1 to use what kind has.
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
export KUBECONFIG=${KUBECONFIG:-$ROOT/.dev/kubeconfig}
export PATH=$ROOT/.dev/bin:$PATH
CLUSTER=${CLUSTER:-flyerbase}
TAG=${TAG:-redteam}
SERVICES=(flyerbase-auth flyerbase-data flyerbase-realtime flyerbase-rules)

verb=${1:-}
name=${2:-}
[[ $name =~ ^[a-z0-9][a-z0-9-]{0,30}$ ]] || { echo "usage: $0 up|down NAME (lowercase, digits, dashes)" >&2; exit 2; }
project=rt$(tr -d - <<<"$name")
NS=fb-$project-dev
RELEASE=$project-dev
STATE=$ROOT/.dev/redteam/$name

# The context must be the dev cluster: refuse anything else, so a stray
# KUBECONFIG can never point an attack at a real cluster.
ctx=$(kubectl config current-context 2>/dev/null || true)
case "$ctx" in
  kind-$CLUSTER | default) ;; # kind, or k3s in the cloud sandbox
  *) echo "refusing: kube context is '$ctx', want kind-$CLUSTER (make dev-up)" >&2; exit 1 ;;
esac

down() {
  if [ -f "$STATE/pids" ]; then
    xargs kill 2>/dev/null <"$STATE/pids" || true
  fi
  kubectl delete namespace "$NS" --ignore-not-found --wait=false >/dev/null
  rm -rf "$STATE"
}

# setsid detaches the process so the caller's pipes close; macOS has none.
detach() { if command -v setsid >/dev/null; then setsid "$@"; else nohup "$@"; fi; }

free_port() { python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1])'; }

up() {
  down
  mkdir -p "$STATE"
  chmod 700 "$STATE"
  build=$ROOT/.dev/redteam/build
  if [ "${SKIP_BUILD:-}" != 1 ] && { [ "${REBUILD:-}" = 1 ] || [ ! -f "$build/done" ]; }; then
    mkdir -p "$build"
    cp "$ROOT/hack/e2e/Dockerfile" "$build/Dockerfile"
    imgs=()
    for svc in "${SERVICES[@]}"; do
      (cd "$ROOT" && CGO_ENABLED=0 GOOS=linux go build -trimpath -o "$build/$svc" "./cmd/$svc") >&2
      docker build -q --build-arg CMD="$svc" -t "flyerbase-e2e/$svc:$TAG" "$build" >/dev/null
      imgs+=("flyerbase-e2e/$svc:$TAG")
    done
    if kind get clusters 2>/dev/null | grep -qx "$CLUSTER"; then
      kind load docker-image --name "$CLUSTER" "${imgs[@]}" >/dev/null
    else
      for i in "${imgs[@]}"; do docker save "$i" | sudo k3s ctr images import - >/dev/null; done
    fi
    touch "$build/done"
  fi

  kubectl create namespace "$NS" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
  kubectl label namespace "$NS" flyerbase.dev/project="$project" flyerbase.dev/env=dev flyerbase.dev/redteam=true --overwrite >/dev/null
  openssl ecparam -name prime256v1 -genkey -noout -out "$STATE/signing.pem" 2>/dev/null
  kubectl -n "$NS" create secret generic auth-keys --from-file=key.pem="$STATE/signing.pem" >/dev/null
  kubectl -n "$NS" create configmap rules --from-file="$ROOT/examples/flyer-triage/rules" >/dev/null
  helm upgrade --install "$RELEASE" "$ROOT/deploy/charts/flyerbase-env" -n "$NS" \
    -f "$ROOT/deploy/charts/flyerbase-env/values-minimal.yaml" \
    --set project="$project" --set env=dev \
    --set images.repository=flyerbase-e2e --set images.tag="$TAG" --set images.pullPolicy=Never \
    --set auth.keysSecret=auth-keys --set rules.existingConfigMap=rules --set data.types.events=Event \
    --wait --timeout 10m >&2

  declare -A port
  for svc in auth data realtime; do
    port[$svc]=$(free_port)
    detach kubectl -n "$NS" port-forward "svc/flyerbase-$svc" "${port[$svc]}:8080" >"$STATE/$svc.log" 2>&1 </dev/null &
    echo $! >>"$STATE/pids"
  done
  for svc in auth data realtime; do
    for _ in $(seq 1 60); do curl -fs -o /dev/null "http://127.0.0.1:${port[$svc]}/healthz" && break; sleep 1; done
    curl -fs -o /dev/null "http://127.0.0.1:${port[$svc]}/healthz" || { echo "$svc not healthy" >&2; exit 1; }
  done
  printf '{"urls":{"auth":"http://127.0.0.1:%s","data":"http://127.0.0.1:%s","realtime":"http://127.0.0.1:%s"}}\n' \
    "${port[auth]}" "${port[data]}" "${port[realtime]}"
}

case "$verb" in
  up) up ;;
  down) down ;;
  *) echo "usage: $0 up|down NAME" >&2; exit 2 ;;
esac
