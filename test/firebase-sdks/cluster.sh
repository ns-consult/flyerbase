#!/usr/bin/env bash
# Runs the SDK suites against an env in a cluster, as an app in production
# meets it: installed from the chart, through the gateway's routes and token
# check over TLS, with three replicas of the endpoint, a replicated commit
# log and tokens that the Auth API issues. No process has -emulator.
#
#   1. The four suites, while one replica of the endpoint is deleted.
#   2. cluster.test.mjs: a transaction that has to commit on another replica
#      than it read on, and acknowledged writes while a replica goes away.
#   3. The four suites again, with a projection that lags behind the log.
#
#   WITHOUT="knative seaweedfs gvisor agent_sandbox registry" make dev-up
#   hack/e2e-images.sh firebase
#   test/firebase-sdks/cluster.sh
#
# Needs the npm packages (npm ci), openssl, and Linux, where kind's nodes can
# be reached from the host. Adds the env's host to /etc/hosts (with sudo if
# needed). KILL_AFTER is when to delete the replica, in seconds after the
# suites start; random by default.
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/../.." && pwd)
export KUBECONFIG=${KUBECONFIG:-$ROOT/.dev/kubeconfig}
export PATH=$ROOT/.dev/bin:$PATH
CLUSTER=${CLUSTER:-flyerbase}
OUT=$ROOT/.dev/firebase
export NS=fb-demo-dev
HOST=demo-dev.flyerbase.test
kill_after=${KILL_AFTER:-$((3 + RANDOM % 18))}
log() { printf '\n== %s\n' "$*"; }
fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }
cd "$ROOT"

log "images"
# shellcheck disable=SC2046 # each line is an image
kind load docker-image --name "$CLUSTER" $(cat "$OUT/images") >/dev/null

log "a certificate issuer, and the edge on a port of the nodes"
kubectl apply -f test/firebase-sdks/issuer.yaml >/dev/null
kubectl -n cert-manager wait certificate/test-ca --for=condition=Ready --timeout=2m
kubectl -n cert-manager get secret test-ca -o jsonpath='{.data.ca\.crt}' | base64 -d > "$OUT/ca.crt"
# A port on the nodes, since a port-forward is one more thing that can break.
kubectl -n envoy-gateway-system patch envoyproxy/dev --type merge -p '{"spec":{"provider":{"kubernetes":{"envoyService":{
  "type":"NodePort","externalTrafficPolicy":"Cluster"}}}}}' >/dev/null
kubectl create namespace $NS --dry-run=client -o yaml | kubectl apply -f - >/dev/null
kubectl label namespace $NS flyerbase.dev/edge=enabled flyerbase.dev/project=demo flyerbase.dev/env=dev --overwrite >/dev/null

log "project env $NS"
[ -f "$OUT/signing.pem" ] || openssl ecparam -name prime256v1 -genkey -noout -out "$OUT/signing.pem"
kubectl -n $NS create secret generic auth-keys --from-file=key.pem="$OUT/signing.pem" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
kubectl -n $NS create configmap rules --from-file=test/firebase-sdks/server-rules --dry-run=client -o yaml | kubectl apply -f - >/dev/null
# The app's server is a workload of the cluster, known by its service account.
kubectl create namespace shop --dry-run=client -o yaml | kubectl apply -f - >/dev/null
kubectl -n shop create serviceaccount server --dry-run=client -o yaml | kubectl apply -f - >/dev/null
jq -n --arg iss "$(kubectl get --raw /.well-known/openid-configuration | jq -r .issuer)" '{
  upstreams: [{issuer: $iss, audience: "flyerbase-auth", kind: "workload",
    jwksUrl: "https://kubernetes.default.svc/openid/v1/jwks",
    caFile: "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt",
    tokenFile: "/var/run/secrets/kubernetes.io/serviceaccount/token"}],
  workloads: [{name: "app-server", workload: "system:serviceaccount:shop:server"}]}' > "$OUT/auth.json"
hack/operator-ready.sh $NS
helm upgrade --install demo-dev deploy/charts/flyerbase-env -n $NS -f test/firebase-sdks/cluster-values.yaml \
  --set edge.apiHost=$HOST --set auth.issuer="https://$HOST/auth" --set-file auth.config="$OUT/auth.json" --set-file data.indexes=test/firebase-sdks/indexes.json \
  --wait --timeout 10m >/dev/null
kubectl -n $NS get pods -o wide
! kubectl -n $NS get deploy -o json | grep -e '"-emulator' || fail "something runs with -emulator"

SVC=$(kubectl -n envoy-gateway-system get svc -l gateway.envoyproxy.io/owning-gateway-name=edge -o name)
PORT=""
for _ in $(seq 60); do
  PORT=$(kubectl -n envoy-gateway-system get "$SVC" -o jsonpath='{.spec.ports[?(@.port==443)].nodePort}')
  [ -z "$PORT" ] || break
  sleep 1
done
[ -n "$PORT" ] || fail "the edge has no port for TLS"
NODE=$(kubectl get nodes -o jsonpath='{.items[0].status.addresses[?(@.type=="InternalIP")].address}')
if ! grep -q "^$NODE $HOST\$" /etc/hosts; then
  sudo=; [ -w /etc/hosts ] || sudo=sudo
  echo "$NODE $HOST" | $sudo tee -a /etc/hosts >/dev/null
fi
export FLYERBASE_HOST=$HOST:$PORT NODE_EXTRA_CA_CERTS=$OUT/ca.crt GRPC_DEFAULT_SSL_ROOTS_FILE_PATH=$OUT/ca.crt
for _ in $(seq 60); do
  CODE=$(curl -s -o /dev/null -w '%{http_code}' --cacert "$OUT/ca.crt" "https://$FLYERBASE_HOST/auth/.well-known/jwks.json" || true)
  [ "$CODE" != 200 ] || break
  sleep 2
done
[ "$CODE" = 200 ] || fail "https://$FLYERBASE_HOST/auth answers $CODE"
HTTP=$(kubectl -n envoy-gateway-system get "$SVC" -o jsonpath='{.spec.ports[?(@.port==80)].nodePort}')
TO=$(curl -s -o /dev/null -w '%{http_code} %{redirect_url}' -H "Host: $HOST" "http://$HOST:$HTTP/v1/documents/a/b?c=d")
[ "$TO" = "301 https://$HOST/v1/documents/a/b?c=d" ] || fail "plain HTTP leads to: $TO"

# What docs/firestore-api.md gives a server that uses the Admin SDK.
kubectl -n shop create token server --audience flyerbase-auth --duration 1h > "$OUT/token"
jq -n --arg url "https://$FLYERBASE_HOST/auth/v1/token" --arg file "$OUT/token" '{
  type: "external_account", audience: "fb-demo-dev", subject_token_type: "urn:ietf:params:oauth:token-type:jwt",
  token_url: $url, credential_source: {file: $file}}' > "$OUT/flyerbase.json"
export GOOGLE_APPLICATION_CREDENTIALS=$OUT/flyerbase.json
unset FIRESTORE_EMULATOR_HOST

cd test/firebase-sdks
log "the suites, while a replica is deleted"
export KILLED=$OUT/killed-at
rm -f "$KILLED"
(
  sleep "$kill_after"
  pod=$(kubectl -n $NS get pods -l app.kubernetes.io/name=flyerbase-firestore -o name | shuf -n1)
  node -p 'Date.now()' > "$KILLED"
  kubectl -n $NS delete "$pod" --wait=false
  echo "deleted $pod after ${kill_after}s"
) &
npm test
wait $!
node --test tokens.test.mjs
kubectl -n $NS rollout status deploy/flyerbase-firestore --timeout=2m

log "transactions and writes while replicas go away"
node --test cluster.test.mjs

log "the suites, with a projection that lags behind"
unset KILLED
PG=$(kubectl -n $NS get pods -l cnpg.io/cluster=demo-dev-pg,cnpg.io/instanceRole=primary -o name)
psql() { kubectl -n $NS exec -i "$PG" -c postgres -- psql -U postgres -d flyerbase -v ON_ERROR_STOP=1 -qtA "$@"; }
psql < lag.sql
npm test
LAGGED=$(psql -c 'SELECT last_value FROM lagged')
[ "$LAGGED" -gt 10 ] || fail "the projection hardly lagged: $LAGGED batches"
echo "PASS: the projection lagged for $LAGGED batches"
