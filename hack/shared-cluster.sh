#!/usr/bin/env bash
# Isolation test for clusters that several teams share (#622, ADR-0022,
# docs/projects.md). It installs the Environment controller and a NATS with
# accounts, creates two projects with `flyerbase projects create`, writes a
# document in one, and then attacks it from the other: over NATS, over the
# network, with the other project's sign-in, and by using up the cluster. At
# the end it deletes one project and checks that the other still works.
#
# Each attack that must fail has a twin that must succeed from the right
# place, so a broken probe can't pass.
#
# Usage: SHARED=1 make dev-up && make shared-cluster
# FUNCTIONS=0 leaves out Knative and gVisor, for a cluster without them;
# SKIP_BUILD=1 uses the last run's images; LOAD is the command that loads
# images into the cluster; NODE_RANGE is the nodes' address range, if it isn't
# a private one; METADATA=0 leaves out the stand-in for a cloud's metadata
# server, which needs kind.
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
export KUBECONFIG=${KUBECONFIG:-$ROOT/.dev/kubeconfig}
export PATH=$ROOT/.dev/bin:$PATH
# shellcheck source=../deploy/dev/versions.env
source "$ROOT/deploy/dev/versions.env"
CLUSTER=${CLUSTER:-flyerbase}
FUNCTIONS=${FUNCTIONS:-1}
METADATA=${METADATA:-1}
LOAD=${LOAD:-kind load docker-image --name $CLUSTER}
NATS_URL=nats://nats.nats.svc.cluster.local:4222
OUT=$ROOT/.dev/shared
TAG=shared
NOTE=plan-$(date +%s) # a new one, since each run signs in as new people
log() { printf '\n== %s\n' "$*"; }
fail() {
  printf 'FAIL: %s\n' "$*" >&2
  kubectl get projects,environments >&2 || true
  kubectl get pods -A -o wide >&2 || true
  kubectl -n flyerbase-system logs deploy/flyerbase-environments --tail=40 >&2 || true
  exit 1
}
mkdir -p "$OUT"

SERVICES=(flyerbase-front flyerbase-hosting flyerbase-auth flyerbase-data flyerbase-rules flyerbase-environments flyerbase-functions)
IMAGES=()
for svc in "${SERVICES[@]}" isolationprobe; do IMAGES+=("flyerbase-e2e/$svc:$TAG"); done
if [ "${SKIP_BUILD:-}" != 1 ]; then
  log "build images"
  cp "$ROOT/hack/e2e/Dockerfile" "$OUT/Dockerfile"
  (cd "$ROOT" && CGO_ENABLED=0 GOOS=linux go build -trimpath -o "$OUT/" ./cmd/flyerbase-{auth,data,rules,hosting,environments,front,functions} ./hack/e2e/isolationprobe)
  # Without cgo, as the others are, it needs nothing compiled twice.
  (cd "$ROOT" && CGO_ENABLED=0 go build -trimpath -o "$OUT/cli/flyerbase" ./cmd/flyerbase)
  for svc in "${SERVICES[@]}" isolationprobe; do
    docker build -q --build-arg CMD="$svc" -t "flyerbase-e2e/$svc:$TAG" "$OUT" >/dev/null
  done
  $LOAD "${IMAGES[@]}" >/dev/null
fi

log "the Environment controller, then NATS"
# With one Postgres server for all environments, and one address for each.
mkdir -p "$ROOT/.dev/environments"
cat >"$ROOT/.dev/environments/kustomization.yaml" <<YAML
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources: [../../deploy/environments]
components: [../../deploy/environments/postgres, ../../deploy/environments/front, ../../deploy/environments/apps]
configMapGenerator:
  - {name: flyerbase-app-values, namespace: flyerbase-system, files: [values.yaml]}
YAML
{ cat "$ROOT/deploy/environments/apps/values.yaml"; echo "images: {repository: flyerbase-e2e, tag: $TAG, pullPolicy: Never}"; } >"$ROOT/.dev/environments/values.yaml"
kubectl apply --server-side --force-conflicts -k "$ROOT/.dev/environments" >/dev/null
PRIVATE=10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,100.64.0.0/10,169.254.0.0/16${NODE_RANGE:+,$NODE_RANGE}
RUNTIME=gvisor
[ "$FUNCTIONS" = 1 ] || RUNTIME=
kubectl -n flyerbase-system patch deploy/flyerbase-environments --type=json -p '[
  {"op": "replace", "path": "/spec/template/spec/containers/0/image", "value": "flyerbase-e2e/flyerbase-environments:'$TAG'"},
  {"op": "add", "path": "/spec/template/spec/containers/0/args/-", "value": "-function-runtime='$RUNTIME'"},
  {"op": "add", "path": "/spec/template/spec/containers/0/args/-", "value": "-network-not-internet='$PRIVATE'"},
  {"op": "add", "path": "/spec/template/spec/containers/0/args/-", "value": "-network-metadata-server=169.254.169.254:80"}]' >/dev/null
kubectl -n flyerbase-system set image deploy/flyerbase-front front="flyerbase-e2e/flyerbase-front:$TAG" >/dev/null
helm upgrade --install nats nats --repo https://nats-io.github.io/k8s/helm/charts/ --version "$NATS_CHART_VERSION" \
  -n nats -f "$ROOT/deploy/environments/nats-values.yaml" --wait --timeout 5m >/dev/null
kubectl -n flyerbase-system wait cluster.postgresql.cnpg.io/environments --for=condition=Ready --timeout=4m
kubectl -n flyerbase-system rollout status deploy/flyerbase-environments --timeout=2m
if [ "$FUNCTIONS" = 1 ]; then
  # Off by default in Knative; without it functions with a RuntimeClass are
  # refused.
  kubectl -n knative-serving patch configmap/config-features --type merge \
    -p '{"data":{"kubernetes.podspec-runtimeclassname":"enabled"}}' >/dev/null
  kubectl apply --server-side --force-conflicts -k "$ROOT/deploy/functions" >/dev/null
  kubectl -n flyerbase-system set image deploy/flyerbase-functions controller="flyerbase-e2e/flyerbase-functions:$TAG" >/dev/null
  kubectl -n flyerbase-system rollout status deploy/flyerbase-functions --timeout=2m
fi

log "one command per project"
for p in shop rival; do
  START=$(date +%s)
  "$OUT/cli/flyerbase" projects create $p -timeout 5m \
    -set images.repository=flyerbase-e2e -set images.tag=$TAG -set images.pullPolicy=Never || fail "projects create $p"
  echo "$p took $(($(date +%s) - START)) s"
done
"$OUT/cli/flyerbase" projects list

PIDS=()
trap '[ ${#PIDS[@]} -eq 0 ] || kill "${PIDS[@]}" 2>/dev/null || true' EXIT
forward() { # NAMESPACE SERVICE PORT
  kubectl -n "$1" port-forward "svc/$2" "$3:8080" >/dev/null 2>&1 & PIDS+=($!)
  for _ in $(seq 1 30); do curl -s -o /dev/null "http://127.0.0.1:$3/healthz" && return; sleep 1; done
  fail "no answer from $1/$2"
}
forward fb-shop-dev flyerbase-auth 19180
forward fb-shop-dev flyerbase-data 19181
forward fb-rival-dev flyerbase-auth 19190
forward fb-rival-dev flyerbase-data 19191
signin() { curl -fsS -X POST "http://127.0.0.1:$1/v1/accounts:signInAnonymously"; }
status() { curl -s -o /dev/null -w '%{http_code}' "$@"; }

log "each project's own sign-in and data"
SHOP=$(signin 19180); RIVAL=$(signin 19190)
SHOP_TOKEN=$(jq -r .access_token <<<"$SHOP"); RIVAL_TOKEN=$(jq -r .access_token <<<"$RIVAL")
write() { # PORT SIGNIN TEXT
  local body
  body=$(jq -nc --arg o "$(jq -r .uid <<<"$2")" --arg t "$3" '{owner: $o, text: $t, shared: true}')
  for _ in $(seq 1 30); do
    case $(status -X PUT "http://127.0.0.1:$1/v1/documents/notes/$NOTE" -H "Authorization: Bearer $(jq -r .access_token <<<"$2")" \
      -H 'Content-Type: application/json' -d "$body") in 200 | 201) return ;; esac
    sleep 2
  done
  fail "could not write to port $1"
}
write 19181 "$SHOP" "the shop's secret"
write 19191 "$RIVAL" "the rival's own"
read_note() { curl -fsS "http://127.0.0.1:$1/v1/documents/notes/$NOTE" -H "Authorization: Bearer $2" | jq -r .data.text; }
expect_note() { # PORT TOKEN TEXT
  local got=
  for _ in $(seq 1 15); do got=$(read_note "$1" "$2" 2>/dev/null || true); [ "$got" = "$3" ] && return; sleep 1; done
  fail "port $1: read '$got', want '$3'"
}
expect_note 19181 "$SHOP_TOKEN" "the shop's secret"
expect_note 19191 "$RIVAL_TOKEN" "the rival's own"

log "attack: the rival's sign-in on the shop's API"
# The note is shared, so any token the shop accepts could read it.
GOT=$(status "http://127.0.0.1:19181/v1/documents/notes/$NOTE" -H "Authorization: Bearer $RIVAL_TOKEN")
[ "$GOT" = 401 ] || fail "the shop answered the rival's token with $GOT, want 401"
echo "ok   refused with 401"

# probe NAMESPACE NAME LABELS ATTEMPT... runs the attempts in a pod.
probe() {
  local ns=$1 name=$2 labels=$3 runtime='' phase=
  shift 3
  case "$labels" in *flyerbase.dev/function*) [ "$FUNCTIONS" = 1 ] && runtime='"runtimeClassName":"gvisor",' ;; esac
  kubectl -n "$ns" delete pod "$name" --ignore-not-found >/dev/null
  jq -nc --arg name "$name" --argjson labels "{$labels}" --argjson runtime "{${runtime%,}}" --arg image "flyerbase-e2e/isolationprobe:$TAG" '
    {apiVersion: "v1", kind: "Pod", metadata: {name: $name, labels: $labels}, spec: ({restartPolicy: "Never", automountServiceAccountToken: false,
      containers: [{name: "probe", image: $image, imagePullPolicy: "Never", args: $ARGS.positional,
        env: [{name: "FLYERBASE_NATS_NKEY", valueFrom: {secretKeyRef: {name: "flyerbase-nats", key: "seed"}}}]}]} + $runtime)}' \
    --args "$@" | kubectl -n "$ns" apply -f - >/dev/null
  for _ in $(seq 1 90); do
    phase=$(kubectl -n "$ns" get pod "$name" -o jsonpath='{.status.phase}')
    case "$phase" in Succeeded | Failed) break ;; esac
    sleep 1
  done
  # The probe's own output, or why it never ran.
  ${LOGS:-kubectl logs} -n "$ns" "$name" || kubectl -n "$ns" describe pod "$name" | tail -20
  [ "$phase" = Succeeded ] || fail "$ns/$name: $phase"
}
FN='"flyerbase.dev/function": "attacker"'
SHOP_DATA=flyerbase-data.fb-shop-dev.svc.cluster.local:8080
PG=environments-rw.flyerbase-system.svc.cluster.local:5432
kubectl get clusters.postgresql.cnpg.io -A -o name | grep -qv environments && fail "a project has a Postgres server of its own"

log "from inside the shop, everything is reachable"
probe fb-shop-dev friend '"app": "friend"' "open:$SHOP_DATA" "open:$PG" "nats-has:$NATS_URL=SHOP_DEV"

METADATA_OPEN=() METADATA_TWIN=()
if [ "$METADATA" = 1 ]; then
  log "a metadata server beside the nodes, as in a cloud"
  # It listens on two ports, since the policy names one of them.
  docker rm -f flyerbase-metadata flyerbase-metadata-other >/dev/null 2>&1 || true
  docker run -d --name flyerbase-metadata --network kind -e ADDR=:80 "flyerbase-e2e/isolationprobe:$TAG" >/dev/null
  docker run -d --name flyerbase-metadata-other --network container:flyerbase-metadata -e ADDR=:8080 "flyerbase-e2e/isolationprobe:$TAG" >/dev/null
  AT=$(docker inspect -f '{{.NetworkSettings.Networks.kind.IPAddress}}' flyerbase-metadata)
  NODES=$(kubectl get nodes -o jsonpath='{.items[*].metadata.name}')
  docker run --rm --network container:flyerbase-metadata --cap-add NET_ADMIN --entrypoint ip \
    "$(docker inspect -f '{{.Config.Image}}' "${NODES%% *}")" addr add 169.254.169.254/32 dev lo
  for node in $NODES; do docker exec "$node" ip route replace 169.254.169.254/32 via "$AT"; done
  METADATA_OPEN=("open:169.254.169.254:80") METADATA_TWIN=("open:169.254.169.254:80" "open:169.254.169.254:8080")
fi

log "attack: a pod and a function of the rival"
ATTACKS=("open:flyerbase-data.fb-rival-dev.svc.cluster.local:8080" "blocked:$SHOP_DATA"
  "nats-anonymous:$NATS_URL" "nats-has:$NATS_URL=RIVAL_DEV" "nats-lacks:$NATS_URL=SHOP")
probe fb-rival-dev pod '"app": "attacker"' "${ATTACKS[@]}" "${METADATA_TWIN[@]}"
if [ "$FUNCTIONS" = 1 ]; then
  # Kourier would forward a request to any project's function.
  ATTACKS+=(gvisor "blocked:kourier-internal.kourier-system.svc.cluster.local:80")
fi
probe fb-rival-dev function "$FN" "${ATTACKS[@]}" "blocked:$PG" "blocked:kubernetes.default.svc.cluster.local:443" "blocked:169.254.169.254:80"
probe fb-rival-dev cloud "$FN, \"flyerbase.dev/cloud-identity\": \"true\"" "${METADATA_OPEN[@]}" "${ATTACKS[@]}" "blocked:$PG" \
  "blocked:kubernetes.default.svc.cluster.local:443" "blocked:169.254.169.254:8080"

if [ "$FUNCTIONS" = 1 ]; then
  log "a real function runs in the sandbox"
  kubectl apply -f - >/dev/null <<YAML
apiVersion: flyerbase.dev/v1alpha1
kind: Function
metadata:
  name: hello
  namespace: fb-rival-dev
spec:
  image: dev.local/isolationprobe:$TAG
  scaling:
    minScale: 1
YAML
  docker tag "flyerbase-e2e/isolationprobe:$TAG" "dev.local/isolationprobe:$TAG"
  $LOAD "dev.local/isolationprobe:$TAG" >/dev/null
  kubectl -n fb-rival-dev wait function/hello --for=condition=Ready --timeout=3m ||
    { kubectl -n fb-rival-dev get function,ksvc,revision,pods -o yaml | tail -150; fail "the function is not ready"; }
  GOT=$(kubectl -n fb-rival-dev get pods -l flyerbase.dev/function=hello -o jsonpath='{.items[0].spec.runtimeClassName}')
  [ "$GOT" = gvisor ] || fail "the function's RuntimeClass is '$GOT', want gvisor"
  echo "ok   the function's pod runs in gvisor"
fi

log "attack: the rival's sign-in on the shop's database"
databases() { kubectl -n flyerbase-system exec environments-1 -c postgres -- psql -Atc 'SELECT datname FROM pg_database'; }
databases | grep -qx fb-shop-dev || fail "the shop has no database: $(databases)"
RIVAL_PG=$(kubectl -n fb-rival-dev get secret flyerbase-postgres -o jsonpath='{.data.uri}' | base64 -d | cut -d'?' -f1)
as_rival() { # DATABASE
  kubectl -n flyerbase-system exec environments-1 -c postgres -- psql "${RIVAL_PG%/*}/$1" -Atc 'SELECT 1' 2>&1 || true
}
[ "$(as_rival fb-rival-dev)" = 1 ] || fail "the rival can't use its own database: $(as_rival fb-rival-dev)"
for db in fb-shop-dev postgres; do
  as_rival $db | grep -q 'permission denied for database' || fail "the rival in the database $db: $(as_rival $db)"
done
echo "ok   refused by the shop's database and the server's own"

log "attack: more than the rival's share"
# A dry run goes through admission, where quotas count.
GOT=$(kubectl -n fb-rival-dev create -f - --dry-run=server 2>&1 <<YAML || true
apiVersion: v1
kind: Pod
metadata:
  name: greedy
spec:
  containers:
    - name: greedy
      image: flyerbase-e2e/isolationprobe:$TAG
      resources:
        requests: {cpu: "50"}
YAML
)
grep -q 'exceeded quota' <<<"$GOT" || fail "a pod asking for 50 CPUs: $GOT"
echo "ok   $GOT"

log "deleting the rival leaves the shop alone"
"$OUT/cli/flyerbase" projects delete rival >/dev/null 2>&1 && fail "deleted without -confirm"
"$OUT/cli/flyerbase" projects delete rival -confirm rival -timeout 5m || fail "projects delete rival"
kubectl get namespace fb-rival-dev >/dev/null 2>&1 && fail "the rival's namespace is still there"
kubectl -n nats get configmap flyerbase-nats-accounts -o yaml | grep -q rival && fail "the rival's NATS account is still there"
databases | grep -q rival && fail "the rival's database is still there"
expect_note 19181 "$SHOP_TOKEN" "the shop's secret"
write 19181 "$SHOP" "still writing"
expect_note 19181 "$SHOP_TOKEN" "still writing"

log "the shop sleeps while nobody uses it, and wakes on a request"
kubectl patch environment shop-dev --type=merge -p '{"spec":{"limits":{"sleepAfter":"30s"}}}' >/dev/null
kubectl -n fb-shop-dev wait pods -l app.kubernetes.io/name=flyerbase-data --for=delete --timeout=2m || fail "the shop doesn't sleep"
kubectl wait environment/shop-dev --for=condition=Awake=False --timeout=1m >/dev/null
kubectl -n flyerbase-system rollout status deploy/flyerbase-front --timeout=2m
kubectl -n flyerbase-system port-forward svc/flyerbase-front 19200:8080 >/dev/null 2>&1 & PIDS+=($!)
front() { curl -sS --retry 5 --retry-connrefused --max-time 60 -H "Host: $1.apps.example.com" "${@:2}"; }
front shop--dev -H 'Accept: text/html' http://127.0.0.1:19200/ | grep -q 'Nothing here' || fail "the page of an app without a site"
START=$(date +%s)
SHOP_TOKEN=$(front shop--dev -X POST http://127.0.0.1:19200/auth/v1/accounts:signInAnonymously | jq -re .access_token) || fail "no sign-in at the shop's address"
GOT=$(front shop--dev -H "Authorization: Bearer $SHOP_TOKEN" "http://127.0.0.1:19200/v1/documents/notes/$NOTE")
[ "$(jq -r .data.text <<<"$GOT")" = "still writing" ] || fail "the shop's note after it woke up: $GOT"
echo "ok   awake after $(($(date +%s) - START)) s"
[ "$(front rival--dev -o /dev/null -w '%{http_code}' http://127.0.0.1:19200/)" = 404 ] || fail "the deleted rival still has an address"

log "an app from its Environment alone"
jq -n --rawfile policy "$ROOT/examples/start/rules/items.cedar" --rawfile schema "$ROOT/examples/start/rules/schema.cedarschema" '
  {apiVersion: "flyerbase.dev/v1alpha1", kind: "List", items: [
    {apiVersion: "flyerbase.dev/v1alpha1", kind: "Project", metadata: {name: "bakery"}},
    {apiVersion: "flyerbase.dev/v1alpha1", kind: "Environment", metadata: {name: "bakery-prod"}, spec: {project: "bakery", environment: "prod",
      app: {types: {items: "Item"}, rules: {"items.cedar": $policy, "schema.cedarschema": $schema}}}}]}' | jq '.apiVersion = "v1"' | kubectl apply -f - >/dev/null
START=$(date +%s)
kubectl wait environment/bakery-prod --for=condition=Installed --timeout=3m >/dev/null || fail "the app is not installed: $(kubectl get environment bakery-prod -o jsonpath='{.status}')"
TOKEN=$(front bakery -X POST http://127.0.0.1:19200/auth/v1/accounts:signInAnonymously | jq -re .access_token) || fail "no sign-in at the app's address"
bread() { front bakery -X PUT http://127.0.0.1:19200/v1/documents/items/bread -H 'Content-Type: application/json' \
  -d '{"title": "Bread", "status": "todo", "by": "me", "at": 1}' -o /dev/null -w '%{http_code}' "$@"; }
GOT=$(bread -H "Authorization: Bearer $TOKEN")
# A read may come before the projection has the write, and then nothing is there yet.
for _ in $(seq 1 20); do
  READ=$(front bakery http://127.0.0.1:19200/v1/documents/items/bread -o /dev/null -w '%{http_code}')
  [ "$READ" = 404 ] || break
  sleep 0.5
done
GOT="$GOT $READ"
[ "$GOT" = "200 403" ] || fail "a write by somebody signed in and a read by nobody: $GOT, want 200 403 from the app's rules"
echo "ok   up after $(($(date +%s) - START)) s"

log "the app leaves in a file, and runs again from it"
"$OUT/cli/flyerbase" projects export bakery -env prod -o "$OUT/bakery.tar" || fail "projects export"
"$OUT/cli/flyerbase" projects delete bakery -confirm bakery -timeout 5m >/dev/null || fail "projects delete bakery"
"$OUT/cli/flyerbase" projects import "$OUT/bakery.tar" -timeout 5m || fail "projects import"
for _ in $(seq 1 30); do
  GOT=$(front bakery -H "Authorization: Bearer $TOKEN" http://127.0.0.1:19200/v1/documents/items/bread | jq -r .data.title 2>/dev/null || true)
  [ "$GOT" = Bread ] && break
  sleep 1
done
[ "$GOT" = Bread ] || fail "the document after the move, read with the sign-in from before: '$GOT'"
GOT=$(bread -H "Authorization: Bearer $TOKEN")
[ "$GOT" = 200 ] || fail "a write after the move: $GOT"
echo "ok   with its data, and the old sign-in counts"

echo
echo "PASS: the rival could not reach the shop's data, network or share of the cluster"
