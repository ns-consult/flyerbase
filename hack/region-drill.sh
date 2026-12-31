#!/usr/bin/env bash
# Lose a whole region, and build the environment again from what was kept
# outside of it (docs/operations.md#a-whole-region-lost).
#
# It writes documents that name files, people with and without a role, a
# disabled account and a waiting task, and keeps its own record of every
# acknowledged write outside of the cluster. A second store, in a namespace of
# its own, stands for the copy in another region. The files are copied to it
# first, the documents and the rest a little later, and then the drill writes
# on: so the copies are of different moments, as they always are, and the last
# writes are in none. Then it deletes the environment's namespace, every NATS
# volume and the store. From the copy, the chart's values, the signing key
# and the ruleset it builds all of it again, and checks that
#   - every write that was copied is there, at its version;
#   - each document that names a file which is lost or older is reported;
#   - people may read what they could before, and no more;
#   - writes go on, and the task that waited is delivered.
# It prints what was lost and how long it took.
#
# Usage: make dev-up && make upgrade && make region-drill
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
export KUBECONFIG=${KUBECONFIG:-$ROOT/.dev/kubeconfig}
export PATH=$ROOT/.dev/bin:$PATH
NS=fb-demo-dev
RELEASE=demo-dev
PG=$RELEASE-pg
CLUSTER=${CLUSTER:-flyerbase}
OUT=$ROOT/.dev/region
# shellcheck source=../deploy/dev/versions.env
source "$ROOT/deploy/dev/versions.env"
log() { printf '\n== %s\n' "$*"; }
fail() {
  printf 'FAIL: %s\n' "$*" >&2
  kubectl -n $NS get pods,cluster.postgresql.cnpg.io -o wide >&2 || true
  kubectl -n nats get pods -o wide >&2 || true
  kubectl -n storage get pods -o wide >&2 || true
  kubectl -n $NS logs -l app.kubernetes.io/name=flyerbase-dispatcher --tail=30 >&2 || true
  exit 1
}
PIDS=()
unforward() { [ ${#PIDS[@]} -eq 0 ] || kill "${PIDS[@]}" 2>/dev/null || true; PIDS=(); sleep 1; }
trap unforward EXIT
# forward NAMESPACE SERVICE PORT TARGET: and wait until it takes connections.
forward() {
  kubectl -n "$1" port-forward "svc/$2" "$3:$4" >/dev/null 2>&1 &
  PIDS+=($!)
  for _ in $(seq 1 30); do (exec 3<>"/dev/tcp/127.0.0.1/$3") 2>/dev/null && return; sleep 1; done
  fail "$2 in $1 can't be reached"
}
stores() { forward nats nats 14222 4222; forward storage seaweedfs-s3 18333 8333; forward offsite seaweedfs-s3 18334 8333; }
services() { forward $NS flyerbase-auth 18090 8080; forward $NS flyerbase-data 18091 8080; forward $NS flyerbase-storage 18092 8080; }
ready() {
  local d
  for d in $(kubectl -n $NS get deploy -o name); do kubectl -n $NS rollout status "$d" --timeout=5m >/dev/null || fail "$d isn't ready"; done
}
# store NAMESPACE: the local store, as make dev-up installs it.
store() {
  sed -e "s/\${SEAWEEDFS_VERSION}/$SEAWEEDFS_VERSION/" -e "s/namespace: storage/namespace: $1/" -e "s/^  name: storage$/  name: $1/" \
    "$ROOT/deploy/dev/seaweedfs.yaml" | kubectl apply -f - >/dev/null
  kubectl -n "$1" rollout status deploy/seaweedfs --timeout=5m >/dev/null || fail "the store in $1 didn't start"
}
S3=(-s3-endpoint http://127.0.0.1:18333 -s3-bucket e2e)
export S3_ACCESS_KEY_ID=fbtest S3_SECRET_ACCESS_KEY=fbtestsecret FLYERBASE_NATS_URL=nats://127.0.0.1:14222
CLI=$ROOT/.dev/bin/flyerbase
# drill ARGS...: hack/regiondrill, which writes and compares.
drill() { "$ROOT/.dev/bin/regiondrill" -cli "$CLI" -ledger "$OUT/ledger.json" -nats "$FLYERBASE_NATS_URL" "$@"; }
to_offsite() { drill -to http://127.0.0.1:18334 copy "$@"; }

kubectl -n $NS get deploy flyerbase-data >/dev/null 2>&1 || fail "no $RELEASE install in $NS: run make upgrade first"
mkdir -p "$OUT/bin"
(cd "$ROOT" && go build -trimpath -o "$CLI" ./cmd/flyerbase && go build -trimpath -o "$ROOT/.dev/bin/regiondrill" ./hack/regiondrill &&
  CGO_ENABLED=0 GOOS=linux go build -trimpath -o "$OUT/bin/regiondrill" ./hack/regiondrill)
cp "$ROOT/hack/e2e/Dockerfile" "$OUT/bin/"
docker build -q --build-arg CMD=regiondrill -t flyerbase-e2e/regiondrill:drill "$OUT/bin" >/dev/null
kind load docker-image --name "$CLUSTER" flyerbase-e2e/regiondrill:drill >/dev/null

# rules: the ruleset, as a deploy brings it from the repository.
RULESET=$("$ROOT/hack/regiondrill/ruleset.sh")
rules() { kubectl -n $NS create configmap e2e-rules --from-file="$RULESET" --dry-run=client -o yaml | kubectl apply -f - >/dev/null; }
# install ARGS...: the chart with the values that were kept.
install() {
  helm upgrade --install $RELEASE "$ROOT/deploy/charts/flyerbase-env" -n $NS -f "$OUT/values.yaml" "$@" --wait --timeout 10m >/dev/null || fail "the chart wasn't installed"
}

log "write, and copy to another region"
store offsite
rules
# What an operator keeps outside of the region: the values, and the secrets.
helm -n $NS get values $RELEASE -o yaml >"$OUT/values.yaml"
kubectl -n $NS get secret upgrade-keys e2e-s3 -o json |
  jq '.items[].metadata |= {name, namespace}' >"$OUT/secrets.json"
chmod 600 "$OUT/secrets.json"
kubectl -n $NS get configmap e2e-indexes -o json | jq '.metadata |= {name, namespace}' >"$OUT/indexes.json"
install --set archive.maxAge=5s --set archive.state.every=5s --set archive.compaction.enabled=false
kubectl -n $NS rollout restart deploy/flyerbase-rules >/dev/null
ready
services
stores
drill seed || fail "the first writes"
to_offsite e2e/ || fail "the files weren't copied"
drill between || fail "the writes after the files were copied"
drill copied || fail "the archiver is behind"
to_offsite log/ state/ || fail "the archive wasn't copied"
drill late || fail "the last writes"
unforward

log "the region is lost"
kubectl delete namespace $NS --wait=true --timeout=5m >/dev/null || fail "the environment's namespace wasn't deleted"
kubectl -n nats scale statefulset nats --replicas=0 >/dev/null
kubectl -n nats wait --for=delete pod/nats-0 pod/nats-1 pod/nats-2 --timeout=3m >/dev/null 2>&1 || true
kubectl -n nats delete pvc --all --wait=true --timeout=3m >/dev/null
kubectl delete namespace storage --wait=true --timeout=5m >/dev/null || fail "the store wasn't deleted"
echo "the environment, every NATS volume and the store are gone"

log "build it again"
SECONDS=0
kubectl -n nats scale statefulset nats --replicas=3 >/dev/null
store storage
kubectl -n nats rollout status statefulset nats --timeout=5m >/dev/null || fail "NATS didn't start"
stores
drill -s3 http://127.0.0.1:18334 -to http://127.0.0.1:18333 copy e2e/ log/ state/ || fail "the copy wasn't brought back"
# Before any service runs: one that finds no log makes an empty one.
for try in $(seq 1 10); do
  "$CLI" log restore -replicas 3 "${S3[@]}" && break
  [ "$try" -lt 10 ] || fail "the documents were not restored"
  sleep 5 # JetStream may still be electing its leader
done
"$CLI" state restore -replicas 3 "${S3[@]}" || fail "the other streams were not restored"
echo "the logs are back after ${SECONDS}s"

kubectl create namespace $NS >/dev/null
kubectl label namespace $NS flyerbase.dev/project=demo flyerbase.dev/env=dev >/dev/null
kubectl apply -f "$OUT/secrets.json" -f "$OUT/indexes.json" >/dev/null
rules
kubectl -n $NS create -f - >/dev/null <<EOF
apiVersion: v1
kind: ConfigMap
metadata: {name: flyerbase-triggers}
data:
  triggers.json: '{"triggers": [{"name": "region", "queue": "region", "url": "http://regiondrill.$NS.svc:8080/"}]}'
---
apiVersion: v1
kind: Pod
metadata: {name: regiondrill, labels: {app: regiondrill}}
spec:
  containers:
    - name: regiondrill
      image: flyerbase-e2e/regiondrill:drill
      imagePullPolicy: Never
      args: [serve]
      readinessProbe: {httpGet: {path: /healthz, port: 8080}}
---
apiVersion: v1
kind: Service
metadata: {name: regiondrill}
spec: {selector: {app: regiondrill}, ports: [{port: 8080}]}
EOF
"$ROOT/hack/operator-ready.sh" $NS
# The projection is built from the restored log. A backup of Postgres could
# hold writes that the log has lost.
install --set postgres.recovery.serverName= --set postgres.backup.serverName=$PG-region
kubectl -n $NS wait --for=condition=Ready "cluster.postgresql.cnpg.io/$PG" --timeout=5m >/dev/null || fail "the database didn't start"
kubectl -n $NS wait --for=condition=Ready pod/regiondrill --timeout=2m >/dev/null || fail "the drill's function didn't start"
ready
services
forward $NS regiondrill 18093 8080
echo "every service is ready after ${SECONDS}s"

log "compare with the record"
"$CLI" storage check "${S3[@]}" && fail "nothing says that the files are of another moment than the documents"
drill -sink http://127.0.0.1:18093 verify || fail "what came back isn't what was copied"
echo "compared, mended and written to after ${SECONDS}s"
kubectl -n $NS delete pod/regiondrill service/regiondrill configmap/flyerbase-triggers >/dev/null
kubectl delete namespace offsite --wait=false >/dev/null

echo "PASS: the environment was built again from its copy in another region in ${SECONDS}s, and what was lost is named"
