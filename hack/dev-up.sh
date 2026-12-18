#!/usr/bin/env bash
# Bring up the local Flyerbase dev cluster: kind, cert-manager, Knative Serving
# (with Kourier) and Eventing, NATS with JetStream, and the CloudNativePG operator.
# Safe to re-run: every step is an apply or an upgrade.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=../deploy/dev/versions.env
source "$ROOT/deploy/dev/versions.env"

CLUSTER="${CLUSTER:-flyerbase}"
DEV="$ROOT/.dev"
BIN="$DEV/bin"
export KUBECONFIG="$DEV/kubeconfig"
export PATH="$BIN:$PATH"
TIMEOUT="${TIMEOUT:-600s}"

log() { printf '\n==> %s\n' "$*"; }
die() { printf 'error: %s\n' "$*" >&2; exit 1; }

os="$(uname -s | tr '[:upper:]' '[:lower:]')"
case "$(uname -m)" in
  x86_64 | amd64) arch=amd64 ;;
  arm64 | aarch64) arch=arm64 ;;
  *) die "unsupported CPU $(uname -m)" ;;
esac
[[ "$os" == linux || "$os" == darwin ]] || die "unsupported OS $os"

command -v docker >/dev/null || die "docker not found. Install Docker Desktop, colima or Docker Engine."
docker info >/dev/null 2>&1 || die "docker is not running"

fetch() { curl -fsSL --retry 3 "$@"; }

install_tools() {
  mkdir -p "$BIN"
  if [[ "$(cat "$BIN/.kind" 2>/dev/null)" != "$KIND_VERSION" ]]; then
    log "kind $KIND_VERSION"
    fetch -o "$BIN/kind" "https://kind.sigs.k8s.io/dl/$KIND_VERSION/kind-$os-$arch"
    chmod +x "$BIN/kind" && echo "$KIND_VERSION" >"$BIN/.kind"
  fi
  if [[ "$(cat "$BIN/.kubectl" 2>/dev/null)" != "$KUBECTL_VERSION" ]]; then
    log "kubectl $KUBECTL_VERSION"
    fetch -o "$BIN/kubectl" "https://dl.k8s.io/release/$KUBECTL_VERSION/bin/$os/$arch/kubectl"
    chmod +x "$BIN/kubectl" && echo "$KUBECTL_VERSION" >"$BIN/.kubectl"
  fi
  if [[ "$(cat "$BIN/.helm" 2>/dev/null)" != "$HELM_VERSION" ]]; then
    log "helm $HELM_VERSION"
    fetch "https://get.helm.sh/helm-$HELM_VERSION-$os-$arch.tar.gz" | tar -xzO "$os-$arch/helm" >"$BIN/helm"
    chmod +x "$BIN/helm" && echo "$HELM_VERSION" >"$BIN/.helm"
  fi
}

create_cluster() {
  if kind get clusters 2>/dev/null | grep -qx "$CLUSTER"; then
    log "kind cluster $CLUSTER exists, reusing it"
  else
    log "creating kind cluster $CLUSTER ($KIND_NODE_IMAGE)"
    kind create cluster --name "$CLUSTER" --image "$KIND_NODE_IMAGE" \
      --config "$ROOT/deploy/kind/cluster.yaml" --kubeconfig "$KUBECONFIG" --wait 120s
  fi
  kind export kubeconfig --name "$CLUSTER" --kubeconfig "$KUBECONFIG" >/dev/null
}

wait_deployments() { kubectl -n "$1" wait deployment --all --for=condition=Available --timeout="$TIMEOUT"; }

apply_url() { kubectl apply --server-side --force-conflicts -f "$1" >/dev/null; }

install_cert_manager() {
  log "cert-manager $CERT_MANAGER_VERSION"
  apply_url "https://github.com/cert-manager/cert-manager/releases/download/$CERT_MANAGER_VERSION/cert-manager.yaml"
  wait_deployments cert-manager
}

install_knative() {
  local s="https://github.com/knative/serving/releases/download/$KNATIVE_SERVING_VERSION"
  local e="https://github.com/knative/eventing/releases/download/$KNATIVE_EVENTING_VERSION"
  local k="https://github.com/knative-extensions/net-kourier/releases/download/$KOURIER_VERSION"

  log "Knative Serving $KNATIVE_SERVING_VERSION with Kourier $KOURIER_VERSION"
  apply_url "$s/serving-crds.yaml"
  kubectl wait --for=condition=Established crd --all --timeout=60s >/dev/null
  apply_url "$s/serving-core.yaml"
  apply_url "$k/kourier.yaml"
  kubectl patch configmap/config-network -n knative-serving --type merge \
    -p '{"data":{"ingress-class":"kourier.ingress.networking.knative.dev"}}'
  # Services answer on http://<name>.<namespace>.127.0.0.1.sslip.io:8080
  kubectl patch configmap/config-domain -n knative-serving --type merge \
    -p '{"data":{"127.0.0.1.sslip.io":""}}'
  kubectl patch service/kourier -n kourier-system --type merge -p '{"spec":{"type":"NodePort","ports":[
    {"name":"http2","port":80,"protocol":"TCP","targetPort":8080,"nodePort":30080},
    {"name":"https","port":443,"protocol":"TCP","targetPort":8443,"nodePort":30443}]}}'
  # The control-plane node owns the host port mappings, so Kourier runs there.
  kubectl patch deployment/3scale-kourier-gateway -n kourier-system --type merge -p '{"spec":{"template":{"spec":{
    "nodeSelector":{"node-role.kubernetes.io/control-plane":""},
    "tolerations":[{"key":"node-role.kubernetes.io/control-plane","operator":"Exists","effect":"NoSchedule"}]}}}}'
  wait_deployments knative-serving
  wait_deployments kourier-system

  log "Knative Eventing $KNATIVE_EVENTING_VERSION"
  apply_url "$e/eventing-crds.yaml"
  kubectl wait --for=condition=Established crd --all --timeout=60s >/dev/null
  apply_url "$e/eventing-core.yaml"
  wait_deployments knative-eventing
}

install_nats() {
  log "NATS chart $NATS_CHART_VERSION (JetStream on)"
  helm upgrade --install nats nats --repo https://nats-io.github.io/k8s/helm/charts/ \
    --version "$NATS_CHART_VERSION" --namespace nats --create-namespace \
    -f "$ROOT/deploy/dev/nats-values.yaml" --wait --timeout "$TIMEOUT"
}

install_cnpg() {
  log "CloudNativePG chart $CNPG_CHART_VERSION"
  helm upgrade --install cnpg cloudnative-pg --repo https://cloudnative-pg.github.io/charts \
    --version "$CNPG_CHART_VERSION" --namespace cnpg-system --create-namespace \
    -f "$ROOT/deploy/dev/cnpg-values.yaml" --wait --timeout "$TIMEOUT"
}

install_seaweedfs() {
  log "SeaweedFS $SEAWEEDFS_VERSION (S3 API for the Storage API)"
  sed "s/\${SEAWEEDFS_VERSION}/$SEAWEEDFS_VERSION/" "$ROOT/deploy/dev/seaweedfs.yaml" | kubectl apply -f - >/dev/null
  wait_deployments storage
}

install_envoy_gateway() {
  log "Envoy Gateway $ENVOY_GATEWAY_VERSION (Gateway API CRDs included)"
  helm upgrade --install eg oci://docker.io/envoyproxy/gateway-helm \
    --version "$ENVOY_GATEWAY_VERSION" --namespace envoy-gateway-system --create-namespace \
    --wait --timeout "$TIMEOUT"
  kubectl apply -k "$ROOT/deploy/gateway" >/dev/null
  # Locally the edge is a ClusterIP service reached by port-forward.
  kubectl apply -f "$ROOT/deploy/dev/envoyproxy.yaml" >/dev/null
  kubectl patch gatewayclass/flyerbase --type merge -p '{"spec":{"parametersRef":{
    "group":"gateway.envoyproxy.io","kind":"EnvoyProxy","name":"dev","namespace":"envoy-gateway-system"}}}'
  kubectl -n flyerbase-edge wait gateway/edge --for=condition=Programmed --timeout="$TIMEOUT"
}

# A local registry for images built in the cluster (functions from source,
# ADR-0008). Nodes pull kind-registry:5000/... over plain HTTP; pods resolve
# the same name through a CoreDNS hosts entry; the host pushes to
# localhost:5001.
install_registry() {
  log "local registry kind-registry:5000"
  if [ "$(docker inspect -f '{{.State.Running}}' kind-registry 2>/dev/null || true)" != true ]; then
    docker rm -f kind-registry >/dev/null 2>&1 || true
    docker run -d --restart=always -p 127.0.0.1:5001:5000 --network bridge --name kind-registry "$REGISTRY_IMAGE" >/dev/null
  fi
  if [ "$(docker inspect -f '{{json .NetworkSettings.Networks.kind}}' kind-registry)" = null ]; then
    docker network connect kind kind-registry
  fi
  for node in $(kind get nodes --name "$CLUSTER"); do
    docker exec "$node" mkdir -p /etc/containerd/certs.d/kind-registry:5000
    printf '[host."http://kind-registry:5000"]\n' |
      docker exec -i "$node" cp /dev/stdin /etc/containerd/certs.d/kind-registry:5000/hosts.toml
  done
  local ip
  ip=$(docker inspect -f '{{.NetworkSettings.Networks.kind.IPAddress}}' kind-registry)
  kubectl -n kube-system get configmap coredns -o jsonpath='{.data.Corefile}' |
    awk -v ip="$ip" '
      /^ *hosts \{ # kind-registry/ { skip = 1; next }
      skip && /^ *\}/ { skip = 0; next }
      skip { next }
      { print }
      /^ *ready$/ { printf "    hosts { # kind-registry\n       %s kind-registry\n       fallthrough\n    }\n", ip }
    ' >"$ROOT/.dev/Corefile"
  kubectl -n kube-system create configmap coredns --from-file=Corefile="$ROOT/.dev/Corefile" \
    --dry-run=client -o yaml | kubectl apply -f - >/dev/null
  kubectl -n kube-system rollout restart deployment coredns >/dev/null
  kubectl -n kube-system rollout status deployment coredns --timeout="$TIMEOUT" >/dev/null
  # KEP-1755: where tools find the local registry.
  kubectl apply -f - >/dev/null <<YAML
apiVersion: v1
kind: ConfigMap
metadata:
  name: local-registry-hosting
  namespace: kube-public
data:
  localRegistryHosting.v1: |
    host: "localhost:5001"
    hostFromClusterNetwork: "kind-registry:5000"
    help: "https://kind.sigs.k8s.io/docs/user/local-registry/"
YAML
}

install_tools
create_cluster
install_registry
install_cert_manager
install_knative
install_nats
install_cnpg
install_seaweedfs
install_envoy_gateway

log "ready"
cat <<MSG
  export KUBECONFIG=$KUBECONFIG
  export PATH=$BIN:\$PATH
  kubectl get pods -A
Knative services answer on http://<name>.<namespace>.127.0.0.1.sslip.io:8080
Edge: kubectl -n envoy-gateway-system port-forward \
        svc/\$(kubectl -n envoy-gateway-system get svc -l gateway.envoyproxy.io/owning-gateway-name=edge -o name | cut -d/ -f2) 8000:80
      then curl -H 'Host: demo-dev.flyerbase.localhost' localhost:8000/v1/documents/...
Registry: push to localhost:5001, pull and push in cluster as kind-registry:5000
S3 (SeaweedFS): http://seaweedfs-s3.storage.svc:8333, keys fbtest / fbtestsecret
NATS: kubectl -n nats exec -it deploy/nats-box -- nats stream ls
MSG
