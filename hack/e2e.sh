#!/usr/bin/env bash
# End-to-end test of the walking skeleton on the local kind cluster (#20).
#
# On top of `make dev-up` it builds the platform images, installs the
# Function controller and the flyerbase-env Helm chart, then checks that a
# person can sign in, write a document and read it back, that a function's
# trigger fires for the write, and that the write left a trace.
#
# Usage: make dev-up && hack/e2e.sh
# SKIP_BUILD=1 uses the images that hack/e2e-images.sh has built already.
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
export KUBECONFIG=${KUBECONFIG:-$ROOT/.dev/kubeconfig}
export PATH=$ROOT/.dev/bin:$PATH
CLUSTER=${CLUSTER:-flyerbase}
NS=fb-demo-dev
log() { printf '\n== %s\n' "$*"; }
fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }

log "images"
OUT=$ROOT/.dev/e2e
[ "${SKIP_BUILD:-}" = 1 ] || "$ROOT/hack/e2e-images.sh" platform
# shellcheck disable=SC2046 # each line is an image
kind load docker-image --name "$CLUSTER" $(cat "$OUT/images") >/dev/null

log "jaeger"
kubectl apply -f "$ROOT/hack/e2e/jaeger.yaml" >/dev/null
# Jaeger plays the backend outside the cluster.
kubectl -n observability create secret generic otel-backend --from-literal=BACKEND_ENDPOINT=http://jaeger:4318 \
  --from-literal=BACKEND_AUTHORIZATION=none --dry-run=client -o yaml | kubectl apply -f - >/dev/null
kubectl apply -k "$ROOT/deploy/observability/collector" >/dev/null
kubectl apply -k "$ROOT/deploy/observability/prometheus" >/dev/null
# Alerts go to the push service that hack/e2e/pushsink plays.
kubectl -n observability create secret generic alert-receiver --from-literal=url=http://pushsink.$NS.svc:8080/alerts \
  --dry-run=client -o yaml | kubectl apply -f - >/dev/null
kubectl apply -k "$ROOT/deploy/observability/alertmanager" >/dev/null
kubectl apply -k "$ROOT/deploy/observability/kube-state-metrics" >/dev/null
kubectl apply -k "$ROOT/deploy/observability/logs" >/dev/null

log "function controller"
kubectl apply --server-side -k "$ROOT/deploy/functions" >/dev/null
# Builds from source go to the local registry that make dev-up runs.
kubectl -n flyerbase-system patch deploy/flyerbase-functions --type=json -p '[
  {"op": "replace", "path": "/spec/template/spec/containers/0/image", "value": "flyerbase-e2e/flyerbase-functions:e2e"},
  {"op": "replace", "path": "/spec/template/spec/containers/0/args",
   "value": ["-leader-elect", "-registry=kind-registry:5000/functions", "-insecure-registry"]}]' >/dev/null

log "project env $NS"
kubectl create namespace $NS --dry-run=client -o yaml | kubectl apply -f - >/dev/null
kubectl label namespace $NS flyerbase.dev/project=demo flyerbase.dev/env=dev --overwrite >/dev/null
# The flyer example's rules, who may do what with a job (docs/jobs.md), a task queue and a topic.
RULES=$OUT/rules
rm -rf "$RULES" && cp -R "$ROOT/examples/flyer-triage/rules" "$RULES"
cat >>"$RULES/schema.cedarschema" <<'CEDAR'
entity BatchJob;
action startRun, readRun, cancelRun appliesTo {
  principal: [User, Workload],
  resource: [BatchJob],
  context: RequestContext,
};
entity TaskQueue;
action enqueue appliesTo {
  principal: [User, Workload],
  resource: [TaskQueue],
  context: RequestContext,
};
entity EventTopic;
action publish appliesTo {
  principal: [User, Workload],
  resource: [EventTopic],
  context: RequestContext,
};
CEDAR
cat >"$RULES/91-tasks.cedar" <<'CEDAR'
@id("people-have-photos-resized")
permit (principal is User, action == Action::"enqueue", resource == TaskQueue::"resize-photo");
CEDAR
cat >"$RULES/92-topics.cedar" <<'CEDAR'
@id("people-say-who-signed-up")
permit (principal is User, action == Action::"publish", resource == EventTopic::"user-signed-up");
CEDAR
cat >"$RULES/90-jobs.cedar" <<'CEDAR'
@id("admins-run-export")
permit (principal is User, action in [Action::"startRun", Action::"readRun", Action::"cancelRun"], resource == BatchJob::"export")
when { principal.roles.contains("admin") };

@id("a-run-reads-its-job")
permit (principal == Workload::"exporter", action == Action::"readRun", resource == BatchJob::"export");
CEDAR
kubectl -n $NS create configmap e2e-rules --from-file="$RULES" \
  --dry-run=client -o yaml | kubectl apply -f - >/dev/null
kubectl -n $NS create configmap e2e-indexes --from-literal=indexes.json='{"indexes": []}' \
  --dry-run=client -o yaml | kubectl apply -f - >/dev/null
kubectl -n $NS create secret generic e2e-s3 \
  --from-literal=S3_ACCESS_KEY_ID=fbtest --from-literal=S3_SECRET_ACCESS_KEY=fbtestsecret \
  --dry-run=client -o yaml | kubectl apply -f - >/dev/null
[ -f "$OUT/vapid.pem" ] || openssl ecparam -name prime256v1 -genkey -noout -out "$OUT/vapid.pem"
kubectl -n $NS create secret generic e2e-vapid --from-file=vapid-key="$OUT/vapid.pem" \
  --dry-run=client -o yaml | kubectl apply -f - >/dev/null
kubectl apply -f "$ROOT/hack/e2e/pushsink.yaml" >/dev/null
# With NATS_TLS=1, as for make dev-up, the env gets the CA and connects over TLS.
TLS_VALUES=()
if [ "${NATS_TLS:-}" = 1 ]; then
  kubectl -n nats get secret nats-tls -o jsonpath='{.data.ca\.crt}' | base64 -d >"$OUT/nats-ca.crt"
  kubectl -n $NS create configmap nats-ca --from-file=ca.crt="$OUT/nats-ca.crt" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
  TLS_VALUES=(--set nats.tls.caConfigMap=nats-ca)
  export FLYERBASE_NATS_CA_FILE=$OUT/nats-ca.crt
fi
"$ROOT/hack/operator-ready.sh" $NS
# A service account stands in for a CI job that may deploy previews of the site www, and
# another one's token for the ID token of somebody who signs in with their provider. A
# third is the identity of a job's runs. The hook is a function of the step "a Firebase
# codebase", so nobody signs in with their provider before that.
jq -n --arg iss "$(kubectl get --raw /.well-known/openid-configuration | jq -r .issuer)" --arg ns "$NS" --arg sub "system:serviceaccount:$NS:ci" '{
  upstreams: ([{
    issuer: $iss, audience: "fb-demo-dev", kind: "deployer",
    jwksUrl: "https://kubernetes.default.svc/openid/v1/jwks",
    caFile: "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt",
    tokenFile: "/var/run/secrets/kubernetes.io/serviceaccount/token"
  }] | . + [.[0] | .audience = "e2e-people" | .kind = "user"] + [.[0] | .audience = "flyerbase-auth" | .kind = "workload"]),
  hooks: {beforeUserSignedIn: "http://vet-sign-in.\($ns).svc.cluster.local"},
  workloads: [{name: "exporter", workload: ($sub | sub(":ci$"; ":exporter")), roles: []}],
  deployers: [{name: "www-previews", issuer: $iss, subject: $sub, allow: ["hosting:www/ci-*", "config:ci-*"]}]
}' >"$OUT/e2e-auth-config.json"
helm upgrade --install demo-dev "$ROOT/deploy/charts/flyerbase-env" -n $NS \
  --set-file auth.config="$OUT/e2e-auth-config.json" \
  -f "$ROOT/hack/e2e/values.yaml" ${TLS_VALUES[@]+"${TLS_VALUES[@]}"} --wait --timeout 10m
kubectl -n flyerbase-system rollout status deploy/flyerbase-functions --timeout=5m
kubectl -n observability rollout status deploy/jaeger --timeout=5m
kubectl -n observability rollout status deploy/otel-collector --timeout=5m
kubectl -n observability rollout status deploy/prometheus --timeout=5m
kubectl -n observability rollout status deploy/alertmanager --timeout=5m
kubectl -n observability rollout status deploy/kube-state-metrics --timeout=5m
kubectl -n observability rollout status statefulset/victoria-logs --timeout=5m
kubectl -n observability rollout status daemonset/log-collector --timeout=5m
kubectl -n $NS rollout status deploy/pushsink --timeout=5m

log "functions from source"
# Serve the sources as archives, as an upload would be.
SRC=$(mktemp -d)
tar -czf "$SRC/go.tar.gz" -C "$ROOT/templates/functions/go" .
tar -czf "$SRC/publisher.tar.gz" --exclude=node_modules --exclude=dist -C "$ROOT/examples/flyer-triage/functions/publisher" .
kubectl -n $NS create configmap e2e-source --from-file="$SRC" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
kubectl apply -f "$ROOT/hack/e2e/source-server.yaml" >/dev/null
kubectl -n $NS rollout status deploy/source --timeout=5m
kubectl apply -f "$ROOT/hack/e2e/function.yaml" >/dev/null
START=$(date +%s)
for fn in echo publisher publisher-again; do
  for _ in $(seq 1 240); do
    ready=$(kubectl -n $NS get function $fn -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}')
    built=$(kubectl -n $NS get function $fn -o jsonpath='{.status.conditions[?(@.type=="Built")].reason}')
    [ "$ready" = True ] && break
    # Keep the latest pod logs: Knative scales a failing revision away.
    kubectl -n $NS logs -l serving.knative.dev/service=$fn --all-containers --tail=40 >"$SRC/$fn.log" 2>/dev/null || true
    if [ "$built" = BuildFailed ]; then
      kubectl -n $NS get function $fn -o yaml || true
      kubectl -n $NS logs -l flyerbase.dev/build-of=$fn --all-containers --tail=100 || true
      fail "function $fn: build failed"
    fi
    sleep 5
  done
  if [ "$ready" != True ]; then
    kubectl -n $NS get function $fn -o yaml || true
    kubectl -n $NS describe pods -l serving.knative.dev/service=$fn | tail -40 || true
    kubectl -n $NS logs -l serving.knative.dev/service=$fn --all-containers --tail=60 || true
    kubectl -n $NS logs -l serving.knative.dev/service=$fn -c function --previous --tail=60 || true
    echo "--- last pod logs seen"; cat "$SRC/$fn.log" || true
    kubectl -n $NS get revisions -l serving.knative.dev/service=$fn -o jsonpath='{range .items[*].status.conditions[*]}{.type}={.status} {.reason}: {.message}{"\n"}{end}' || true
    kubectl -n $NS get events --sort-by=.lastTimestamp | grep "$fn-" | tail -30 || true
    fail "function $fn not ready"
  fi
done
BUILDS=$(kubectl -n $NS get jobs -l flyerbase.dev/build-codebase=triage -o name | wc -l)
IMAGES=$(kubectl -n $NS get function publisher publisher-again -o jsonpath='{range .items[*]}{.status.image}{"\n"}{end}' | sort -u)
[ "$BUILDS" -eq 1 ] && [ "$(wc -l <<<"$IMAGES")" -eq 1 ] || fail "$BUILDS builds for one codebase, with the images $IMAGES"
echo "all built and ready in $(( $(date +%s) - START ))s"
kubectl -n $NS get jobs -l flyerbase.dev/build-of \
  -o custom-columns=JOB:.metadata.name,START:.status.startTime,DONE:.status.completionTime
kubectl -n $NS get function -o custom-columns=NAME:.metadata.name,IMAGE:.status.image

PIDS=()
trap 'kill "${PIDS[@]}" 2>/dev/null || true' EXIT
forward() { kubectl -n "$1" port-forward "svc/$2" "$3:$4" >/dev/null & PIDS+=($!); }
forward $NS flyerbase-auth 18080 8080
forward $NS flyerbase-data 18081 8080
forward $NS flyerbase-realtime 18082 8080
forward $NS flyerbase-config 18084 8080
forward $NS flyerbase-hosting 18085 8080
forward $NS flyerbase-hosting 18095 8081
forward $NS flyerbase-config 18099 8081
forward $NS flyerbase-messaging 18086 8080
forward $NS pushsink 18087 8080
forward storage seaweedfs-s3 18333 8333
forward nats nats 14222 4222
forward observability jaeger 18686 16686
forward observability prometheus 19090 9090
sleep 3

# claims prints what the token on its input says.
claims() { jq -R 'split(".")[1] | gsub("-"; "+") | gsub("_"; "/") | @base64d | fromjson'; }
# sign_in signs a service account in as a person with a provider, and prints the answer.
sign_in() {
  curl -sS http://127.0.0.1:18080/v1/token -d grant_type=urn:ietf:params:oauth:grant-type:token-exchange \
    -d subject_token_type=urn:ietf:params:oauth:token-type:id_token \
    --data-urlencode "subject_token=$(kubectl -n $NS create token "$1" --audience e2e-people)"
}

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

log "a document of the largest size"
# 1 MiB, as Firestore counts it, is created, changed to as much again, and
# deleted. The change's event has both, which NATS only takes since its
# max_payload is above the default. The listener and the function get it.
BIG=$OUT/big.json
big() { # letter, characters
  jq -cn --arg owner "$UID_" --arg c "$1" --argjson n "$2" '{owner: $owner, status: "pending", title: ($c * $n)}' >"$BIG"
}
doc() { # method, what to do with the answer...
  local method=$1; shift
  curl -sS -X "$method" "http://127.0.0.1:18081/v1/documents/events/$ID-big" -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' "$@"
}
big a 1048000
doc POST -f -d @"$BIG" >/dev/null || fail "a document of 1 MiB wasn't created"
curl -fsSN "http://127.0.0.1:18082/v1/listen?doc=events/$ID-big" -H "Authorization: Bearer $TOKEN" >"$LISTEN.big" 2>&1 &
PIDS+=($!)
for _ in $(seq 1 30); do grep -c '^event: snapshot' "$LISTEN.big" >/dev/null && break; sleep 1; done
big b 1048000
VERSION=$(doc PUT -f -d @"$BIG" | jq -r .version) || fail "a document of 1 MiB wasn't changed"
curl -fsS "http://127.0.0.1:18081/v1/documents/events/$ID-big?minVersion=$VERSION" -H "Authorization: Bearer $TOKEN" |
  jq -e '.data.title | length == 1048000 and startswith("b")' >/dev/null || fail "the changed document isn't what was written"
for _ in $(seq 1 30); do grep -c 'bbbbbbbb' "$LISTEN.big" >/dev/null && break; sleep 1; done
grep -c 'bbbbbbbb' "$LISTEN.big" >/dev/null || fail "the listener never got the changed document"
FIRED=
for _ in $(seq 1 60); do
  # Not grep -q, which would end kubectl early and so fail the pipe.
  if kubectl -n $NS logs -l serving.knative.dev/service=echo -c function --tail=-1 2>/dev/null | cut -c1-1000 | grep -c "document.v1.updated.*events/$ID-big" >/dev/null; then
    FIRED=1; break
  fi
  sleep 2
done
[ "$FIRED" = 1 ] || { kubectl -n $NS logs deploy/flyerbase-dispatcher --tail=50 | cut -c1-500 || true; fail "the function never got the changed document"; }
big c 1049000
CODE=$(doc PUT -o "$OUT/big-answer.json" -w '%{http_code}' -d @"$BIG")
if [ "$CODE" != 400 ] || ! grep -c 'maximum allowed size of 1048576 bytes' "$OUT/big-answer.json" >/dev/null; then
  fail "above 1 MiB: $CODE $(head -c 500 "$OUT/big-answer.json")"
fi
doc DELETE -f >/dev/null || fail "a document of 1 MiB wasn't deleted"
echo "created, changed, delivered and deleted"

log "feature flags"
# Publish a flag set targeted at this user, then evaluate it over OFREP: the
# signed-in caller gets "on"; a guest claiming the same uid gets "off".
cat >"$OUT/flags.json" <<JSON
{"flags": {"e2e-banner": {"state": "ENABLED", "variants": {"on": true, "off": false}, "defaultVariant": "off",
  "targeting": {"if": [{"==": [{"var": "flyerbase.uid"}, "$UID_"]}, "on", "off"]}}}}
JSON
"$OUT/flyerbase-cli" config publish web "$OUT/flags.json" -nats nats://localhost:14222 -project demo -env dev
evalflag() {
  curl -fsS -X POST http://127.0.0.1:18084/ofrep/v1/evaluate/flags/e2e-banner -H 'Content-Type: application/json' "$@" 2>/dev/null || true
}
for _ in $(seq 1 60); do
  FLAG=$(evalflag -H "Authorization: Bearer $TOKEN" -d '{"context": {}}')
  [ "$(jq -r .value <<<"${FLAG:-null}" 2>/dev/null)" = true ] && break
  sleep 1
done
echo "signed in: $FLAG"
[ "$(jq -r .value <<<"$FLAG")" = true ] || { kubectl -n $NS logs deploy/flyerbase-config --all-containers --tail=40 || true; fail "flag not on for the targeted user"; }
GUEST=$(evalflag -d "{\"context\": {\"targetingKey\": \"$UID_\", \"flyerbase\": {\"uid\": \"$UID_\"}}}")
echo "guest: $GUEST"
[ "$(jq -r .value <<<"$GUEST")" = false ] || fail "a guest claiming the uid got the flag: $GUEST"

log "hosting"
# Deploy a site from this host, serve it, preview a second release on its own
# channel while live keeps serving, then promote and roll back.
SITE=$OUT/site
mkdir -p "$SITE"
echo '<h1>e2e one</h1>' >"$SITE/index.html"
echo '{"hosting": {"public": "site", "rewrites": [{"source": "/api/**", "function": "echo"},
  {"source": "/app/**", "destination": "/index.html"}]}}' >"$OUT/firebase.json"
hosting() {
  S3_ACCESS_KEY_ID=fbtest S3_SECRET_ACCESS_KEY=fbtestsecret "$OUT/flyerbase-cli" hosting "$@" \
    -nats nats://localhost:14222 -project demo -env dev -s3-endpoint http://127.0.0.1:18333 -s3-bucket e2e
}
site() { curl -sS -o /dev/null -w '%{http_code} %header{x-flyerbase-release}' -H "Host: $1" "http://127.0.0.1:18085$2" 2>/dev/null || true; }
body() { curl -fsS -H "Host: $1" "http://127.0.0.1:18085$2" 2>/dev/null || true; }
R1=$(hosting deploy www "$SITE" -config "$OUT/firebase.json" -json | jq -r .release)
echo "<h1>e2e two</h1>" >"$SITE/index.html"
R2=$(hosting deploy www "$SITE" -config "$OUT/firebase.json" -channel pr-1 -json | jq -r .release)
LIVE=www.demo-dev.flyerbase.localhost
PREVIEW=www--pr-1.sites.demo-dev.flyerbase.localhost
for _ in $(seq 1 30); do [ "$(site $LIVE /)" = "200 $R1" ] && [ "$(site $PREVIEW /)" = "200 $R2" ] && break; sleep 1; done
[ "$(site $LIVE /)" = "200 $R1" ] || { kubectl -n $NS logs deploy/flyerbase-hosting --tail=40 || true; fail "live: $(site $LIVE /), want 200 $R1"; }
[ "$(site $PREVIEW /)" = "200 $R2" ] || fail "preview: $(site $PREVIEW /), want 200 $R2"
grep -q 'e2e one' <<<"$(body $LIVE /app/settings)" || fail "SPA rewrite: $(body $LIVE /app/settings)"
# The function rewrite reaches the echo Function: anything but the proxy's 502.
FN=$(site $LIVE /api/ping)
echo "function rewrite: $FN"
[ "${FN%% *}" != 502 ] && [ "${FN%% *}" != 000 ] || fail "function rewrite failed: $FN"
hosting release www live "$R2"
for _ in $(seq 1 30); do [ "$(site $LIVE /)" = "200 $R2" ] && break; sleep 1; done
[ "$(site $LIVE /)" = "200 $R2" ] || fail "promote: $(site $LIVE /)"
hosting rollback www live
for _ in $(seq 1 30); do [ "$(site $LIVE /)" = "200 $R1" ] && break; sleep 1; done
[ "$(site $LIVE /)" = "200 $R1" ] || fail "rollback: $(site $LIVE /)"
hosting history www live
# The same over the deploy API, as a CI job that has neither NATS nor the bucket's keys.
kubectl -n $NS create serviceaccount ci --dry-run=client -o yaml | kubectl apply -f - >/dev/null
from_ci() {
  local port=$1; shift
  FLYERBASE_JOB_TOKEN=$(kubectl -n $NS create token ci --audience fb-demo-dev) "$OUT/flyerbase-cli" "$@" \
    -url "http://127.0.0.1:$port" -auth-url http://127.0.0.1:18080
}
echo '<h1>e2e from CI</h1>' >"$SITE/index.html"
R3=$(from_ci 18095 hosting deploy www "$SITE" -config "$OUT/firebase.json" -channel ci-1 -json | jq -r .release)
FROM_CI=www--ci-1.sites.demo-dev.flyerbase.localhost
for _ in $(seq 1 30); do [ "$(site $FROM_CI /)" = "200 $R3" ] && break; sleep 1; done
grep -q 'e2e from CI' <<<"$(body $FROM_CI /)" || fail "deployed from CI: $(site $FROM_CI /), want 200 $R3"
if from_ci 18095 hosting release www live "$R3"; then fail "a credential for previews moved live"; fi
[ "$(site $LIVE /)" = "200 $R1" ] || fail "live after CI's try: $(site $LIVE /)"

log "an app with one command"
# Rules, a composite index, two functions and a site, from outside the cluster.
APP=$OUT/app
rm -rf "$APP" && mkdir -p "$APP"
cp -R "$ROOT/hack/e2e/app/." "$APP"
cp -R "$RULES" "$APP/rules"
echo "// deployed by flyerbase deploy" >>"$APP/rules/01-users.cedar"
sed -i.bak "s#ECHO_IMAGE#$(kubectl -n $NS get function echo -o jsonpath='{.status.image}')#" "$APP/functions.yaml"
deploy() { from_ci 18095 deploy "$APP/flyerbase.yaml" -project demo -env dev -namespace $NS -channel ci-app -timeout 5m -json; }
states() { jq -r '[.live] + [.parts[] | "\(.kind) \(.name // "")=\(.state)"] | join(", ")'; }
RAN=$(deploy | states) || { kubectl -n $NS get functions,pods || true; fail "flyerbase deploy: $RAN"; }
echo "$RAN"
[ "$RAN" = "true, indexes =changed, rules =changed, function app-nightly=changed, function app-on-note=changed, site www=changed" ] || fail "the first deploy: $RAN"
RAN=$(deploy | states)
[ "$RAN" = "true, indexes =unchanged, rules =unchanged, function app-nightly=unchanged, function app-on-note=unchanged, site www=unchanged" ] || fail "the second deploy: $RAN"
curl -fsS http://127.0.0.1:18081/indexes | jq -e '.indexes[] | select(.state == "ready" and (.index | startswith("events")))' >/dev/null ||
  fail "the index: $(curl -sS http://127.0.0.1:18081/indexes)"
for _ in $(seq 1 30); do grep -q 'e2e app' <<<"$(body www--ci-app.sites.demo-dev.flyerbase.localhost /)" && break; sleep 1; done
grep -q 'e2e app' <<<"$(body www--ci-app.sites.demo-dev.flyerbase.localhost /)" || fail "the app's site doesn't answer"
# A function that can't start fails, and the site after it stays as it is.
sed -i.bak "s#image: .*#image: kind-registry:5000/functions/none:none#" "$APP/functions.yaml"
echo '<h1>e2e app, later</h1>' >"$APP/dist/index.html"
if RAN=$(from_ci 18095 deploy "$APP/flyerbase.yaml" -project demo -env dev -namespace $NS -channel ci-app -timeout 20s -json); then fail "a deploy with a broken function: $RAN"; fi
RAN=$(states <<<"$RAN")
[ "$RAN" = "false, indexes =unchanged, rules =unchanged, function app-nightly=failed, function app-on-note=failed, site www=not started" ] || fail "the broken deploy: $RAN"
kubectl -n $NS delete function app-nightly app-on-note >/dev/null

from_ci 18099 config publish ci-flags "$OUT/flags.json"
[ "$(from_ci 18099 config history ci-flags | awk 'END{print $4}')" = www-previews ] || fail "a flag set published from CI: $(from_ci 18099 config history ci-flags)"
if from_ci 18099 config publish web "$OUT/flags.json"; then fail "a credential for ci-* published web"; fi
kubectl -n $NS get configmap demo-dev-auth -o jsonpath='{.data.auth-config\.json}' | "$OUT/flyerbase-cli" deployers - | grep 'www-previews .*hosting:www/ci-\*' || fail "flyerbase deployers"

log "messaging"
# Register the fake push service's subscription as this user's browser, send
# the user a message and check it arrives decrypted; another person can't
# message this user.
MSG=http://127.0.0.1:18086/v1/messaging
curl -fsS "$MSG/webpush/key" | jq -e '.applicationServerKey | length > 80' >/dev/null || fail "no VAPID key"
SUB=$(curl -fsS http://127.0.0.1:18087/subscription)
DEV=$(jq -n --arg t "$SUB" '{provider: "webpush", token: $t}' |
  curl -fsS -X POST "$MSG/devices" -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' -d @-)
echo "device: $DEV"
[ "$(jq -r .uid <<<"$DEV")" = "$UID_" ] || fail "device not registered to $UID_: $DEV"
SENT=$(curl -fsS -X POST "$MSG/messages" -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d "{\"uid\": \"$UID_\", \"notification\": {\"title\": \"e2e\", \"body\": \"Jazz night is on\"}}")
MSGID=$(jq -r .id <<<"$SENT")
[ -n "$MSGID" ] && [ "$MSGID" != null ] || fail "send: $SENT"
for _ in $(seq 1 30); do
  GOT=$(curl -fsS http://127.0.0.1:18087/messages | jq -c --arg id "$MSGID" '.[] | select(.messageId == $id)')
  [ -n "$GOT" ] && break
  sleep 1
done
echo "push service got: $GOT"
[ "$(jq -r .notification.body <<<"${GOT:-null}")" = "Jazz night is on" ] ||
  { kubectl -n $NS logs deploy/flyerbase-messaging --tail=40 || true; kubectl -n $NS logs deploy/pushsink --tail=20 || true; fail "message $MSGID not delivered"; }
OTHER=$(curl -fsS -X POST http://127.0.0.1:18080/v1/accounts:signInAnonymously | jq -r .access_token)
CODE=$(curl -sS -o /dev/null -w '%{http_code}' -X POST "$MSG/messages" -H "Authorization: Bearer $OTHER" \
  -H 'Content-Type: application/json' -d "{\"uid\": \"$UID_\", \"notification\": {\"title\": \"spam\"}}")
[ "$CODE" = 403 ] || fail "another user messaged $UID_: $CODE"

log "metrics in prometheus"
# The env's services are scraped through their pod annotations, and the
# dispatcher's delivery counter, what a function rollout check reads, has
# counted the trigger above.
promq() { curl -fsS http://127.0.0.1:19090/api/v1/query --data-urlencode "query=$1" 2>/dev/null | jq -r '.data.result[0].value[1] // empty' || true; }
for _ in $(seq 1 45); do
  UP=$(promq "count(up{namespace=\"$NS\", service=~\"flyerbase-.*\"} == 1)")
  DELIVERED=$(promq "sum(flyerbase_dispatch_deliveries_total{namespace=\"$NS\"})")
  DOWN=$(curl -fsS http://127.0.0.1:19090/api/v1/query --data-urlencode "query=up{namespace=\"$NS\", service=~\"flyerbase-.*\"} == 0" | jq -r '.data.result[].metric.service' || true)
  [ "${UP:-0}" -ge 8 ] && [ "${DELIVERED:-0}" != 0 ] && [ -n "$DELIVERED" ] && [ -z "$DOWN" ] && break
  sleep 2
done
echo "targets up: ${UP:-0}, deliveries: ${DELIVERED:-none}"
curl -fsS http://127.0.0.1:19090/api/v1/query --data-urlencode "query=up{namespace=\"$NS\"}" |
  jq -r '.data.result[] | "  \(.metric.service) \(.value[1])"' || true
[ -z "$DOWN" ] || fail "Prometheus gets no answer from $DOWN, so FlyerbaseServiceDown would fire"
[ "${UP:-0}" -ge 8 ] || fail "only ${UP:-0} flyerbase targets up in Prometheus"
[ -n "$DELIVERED" ] && [ "$DELIVERED" != 0 ] || fail "no dispatcher deliveries in Prometheus"

log "trace present"
# Jaeger v2's query API (api_v3); a trace search needs a time window.
SINCE=$(date -u -d '-30 min' +%Y-%m-%dT%H:%M:%SZ)
UNTIL=$(date -u -d '+5 min' +%Y-%m-%dT%H:%M:%SZ)
# Services send to the collector, and it sends on to Jaeger.
for _ in $(seq 1 45); do
  TRACES=$(curl -fsS "http://127.0.0.1:18686/api/v3/traces?query.service_name=flyerbase-data&query.operation_name=dataapi.write&query.start_time_min=$SINCE&query.start_time_max=$UNTIL" 2>/dev/null || true)
  TRACED=$(jq -rs -f "$ROOT/hack/e2e/write-trace.jq" <<<"$TRACES" 2>/dev/null | sed -n 1p || true)
  [ -z "$TRACED" ] || break
  sleep 2
done
if [ -z "${TRACED:-}" ]; then
  kubectl -n observability logs deploy/otel-collector --tail=20 >&2 || true
  jq -c '[.result.resourceSpans[]? | {from: [.resource.attributes[]? | "\(.key)=\(.value.stringValue)"], spans: [.scopeSpans[].spans[].name]}] | .[:5]' <<<"$TRACES" >&2 || true
  fail "no trace in Jaeger shows a write with the rules' answer and the projection below it"
fi
echo "trace $TRACED goes from the write to the rules and the projection"

log "console"
# The console lists this env's services from the Kubernetes API with its
# own read-only Role, and reads the agents stream and commit log.
forward $NS flyerbase-console 18092 8080
sleep 2
OV=$(curl -fsS http://127.0.0.1:18092/api/overview) || fail "console overview"
echo "console sees $(jq '.services | length' <<<"$OV") services: $(jq -c '[.services[] | "\(.name)=\(.state)"]' <<<"$OV")"
[ "$(jq '.errors // [] | length' <<<"$OV")" = 0 ] || fail "console could not read everything: $(jq -c .errors <<<"$OV")"
[ "$(jq -r '.services[] | select(.name=="flyerbase-data") | .state' <<<"$OV")" = ready ] || fail "console: flyerbase-data not ready"
curl -fsS -o /dev/null http://127.0.0.1:18092/ || fail "console page"

if [ "${NATS_TLS:-}" = 1 ]; then
  log "NATS over TLS"
  # NATS takes neither clients nor servers without TLS, and new certificates
  # reach every server under load without losing an acknowledged write.
  if PLAIN=$(FLYERBASE_NATS_CA_FILE='' "$OUT/flyerbase-cli" config publish web "$OUT/flags.json" \
    -nats nats://localhost:14222 -project demo -env dev 2>&1); then fail "NATS took a client that doesn't know the CA"; fi
  echo "without the CA: $PLAIN"
  varz() { kubectl -n nats exec deploy/nats-box -- wget -qO- "http://nats-$1.nats-headless:8222/varz"; }
  BEFORE=()
  for i in 0 1 2; do
    V=$(varz $i)
    [ "$(jq '.tls_required and .cluster.tls_required and .cluster.tls_verify' <<<"$V")" = true ] ||
      fail "nats-$i takes connections without TLS: $(jq -c '{tls_required, cluster}' <<<"$V")"
    BEFORE+=("$(jq -r .tls_cert_not_after <<<"$V")")
  done
  kubectl -n nats delete secret nats-tls >/dev/null # cert-manager makes a new one
  ACKED=() REFUSED=0
  for n in $(seq 1 180); do
    if curl -fsS -m 10 -o /dev/null -X POST "http://127.0.0.1:18081/v1/documents/events/$ID-tls-$n" \
      -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
      -d "{\"owner\": \"$UID_\", \"status\": \"pending\", \"title\": \"rotation $n\"}" 2>/dev/null
    then ACKED+=("$n"); else REFUSED=$((REFUSED + 1)); fi
    if [ $((n % 10)) = 0 ]; then
      NEW=0
      for i in 0 1 2; do
        NOW=$(varz $i | jq -r .tls_cert_not_after || true)
        if [ -n "$NOW" ] && [ "$NOW" != "${BEFORE[$i]}" ]; then NEW=$((NEW + 1)); fi
      done
      [ $NEW != 3 ] || break
    fi
    sleep 1
  done
  [ "$NEW" = 3 ] || fail "only $NEW of 3 NATS servers took the new certificate"
  for n in "${ACKED[@]}"; do
    GOT=$(curl -fsS "http://127.0.0.1:18081/v1/documents/events/$ID-tls-$n?consistency=strong" -H "Authorization: Bearer $TOKEN" | jq -r .data.title)
    [ "$GOT" = "rotation $n" ] || fail "acknowledged write $n is gone: $GOT"
  done
  echo "3 servers took new certificates after $n s; ${#ACKED[@]} writes acknowledged and there, $REFUSED refused"
fi

log "sandbox"
# Agent-written code (ADR-0012): a probe the broker admits runs a program
# that must find itself under gVisor with no network and no token; a pod
# that is not the tool proxy must be refused; and through the tool proxy a
# call is a rules decision, which these rules do not grant.
kubectl -n $NS wait sandboxwarmpool/demo-dev-sandbox --for=jsonpath='{.status.readyReplicas}'=1 --timeout=5m >/dev/null ||
  { kubectl -n $NS get sandboxwarmpool,sandbox,pods -o wide || true; kubectl -n $NS describe pods -l app.kubernetes.io/name=flyerbase-sandbox-runtime | tail -30 || true; fail "no warm sandbox"; }
kubectl -n $NS create configmap e2e-sandbox-probe --from-file="$ROOT/hack/e2e/sandbox-probe.py" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
probe() { # name mode labels
  kubectl -n $NS delete pod "$1" --ignore-not-found >/dev/null
  kubectl -n $NS run "$1" --restart=Never --image=flyerbase-e2e/flyerbase-sandbox-runtime:e2e --image-pull-policy=Never \
    --labels="$3" --overrides="{\"spec\":{\"volumes\":[{\"name\":\"p\",\"configMap\":{\"name\":\"e2e-sandbox-probe\"}}],
      \"containers\":[{\"name\":\"p\",\"image\":\"flyerbase-e2e/flyerbase-sandbox-runtime:e2e\",\"imagePullPolicy\":\"Never\",
      \"command\":[\"python3\",\"/p/sandbox-probe.py\",\"$2\"],\"volumeMounts\":[{\"name\":\"p\",\"mountPath\":\"/p\"}]}]}}" >/dev/null
}
probe sandbox-probe allowed flyerbase.dev/e2e-sandbox-probe=true
probe sandbox-intruder refused app=intruder
for p in sandbox-probe sandbox-intruder; do
  kubectl -n $NS wait pod/$p --for=jsonpath='{.status.phase}'=Succeeded --timeout=4m >/dev/null ||
    { kubectl -n $NS logs $p || true; kubectl -n $NS logs deploy/flyerbase-sandbox --tail=30 || true; fail "$p"; }
  kubectl -n $NS logs $p | tail -2
done
forward $NS flyerbase-tools 18088 8080
sleep 2
DENIED=$(curl -sS -w ' %{http_code}' -X POST http://127.0.0.1:18088/v1/tools/call -H "Authorization: Bearer $TOKEN" \
  -d '{"server": "http://flyerbase-sandbox:8080/mcp", "tool": "run_code", "arguments": {"language": "bash", "code": "echo hi"}}')
echo "through the tool proxy without a rule: $DENIED"
{ [ "${DENIED##* }" = 403 ] && grep -qF '"error":"permission denied"' <<<"$DENIED"; } || fail "tool proxy: want a rules denial, got $DENIED"

log "a public function"
# The edge of the example env, with the issuer that this env has.
kubectl apply -k "$ROOT/deploy/gateway/env" >/dev/null
kubectl -n $NS patch securitypolicy/api-jwt --type=json -p '[
  {"op": "replace", "path": "/spec/jwt/providers/0/issuer", "value": "http://flyerbase-auth.fb-demo-dev.svc:8080"}]' >/dev/null
kubectl apply -f - >/dev/null <<YAML
apiVersion: flyerbase.dev/v1alpha1
kind: Function
metadata:
  name: publicfn
  namespace: $NS
spec:
  image: dev.local/publicfn:e2e
  timeout: 2m
  http:
    public: true
YAML
if ! kubectl -n $NS wait function/publicfn --for=condition=Public --timeout=4m; then
  kubectl -n $NS get function/publicfn httproute/function-publicfn backendtrafficpolicy/function-publicfn -o yaml || true
  fail "publicfn never became public"
fi
EDGE_SVC=$(kubectl -n envoy-gateway-system get svc -l gateway.envoyproxy.io/owning-gateway-name=edge -o name)
forward envoy-gateway-system "${EDGE_SVC#*/}" 18089 80
edge() { curl -sS -H 'Host: demo-dev.flyerbase.localhost' "$@"; }
for _ in $(seq 1 30); do
  [ "$(edge -o /dev/null -w '%{http_code}' http://127.0.0.1:18089/functions/publicfn 2>/dev/null || true)" = 200 ] && break
  sleep 2
done
# A browser app's query goes this way too.
FOUND=$(edge -w ' %{http_code}' -X POST http://127.0.0.1:18089/v1/query -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d "{\"collection\": \"events\", \"where\": [{\"field\": \"owner\", \"op\": \"==\", \"value\": \"$UID_\"}], \"limit\": 5}")
{ [ "${FOUND##* }" = 200 ] && grep -qF "$UID_" <<<"$FOUND"; } || fail "a query at the edge: $(head -c 400 <<<"$FOUND")"
# Longer than the minute that an edge route or a proxy often gives, beside the rest.
( START=$(date +%s); edge -o /dev/null -w '%{http_code} ' "http://127.0.0.1:18089/functions/publicfn?wait=65s"; echo $(( $(date +%s) - START )) ) >"$OUT/slow.txt" &
SLOW=$!
head -c 30000000 /dev/urandom >"$OUT/upload.bin"
SAW=$(edge -X PUT --data-binary @"$OUT/upload.bin" -H "Authorization: Bearer $TOKEN" 'http://127.0.0.1:18089/functions/publicfn/a%20b?c=d%2Fe')
jq -c 'del(.authorization)' <<<"$SAW"
jq -e --arg sum "$(sha256sum "$OUT/upload.bin" | cut -d' ' -f1)" --arg auth "Bearer $TOKEN" '.method == "PUT" and .uri == "/a%20b?c=d%2Fe"
  and .bytes == 30000000 and .sha256 == $sum and .authorization == $auth and .host == "demo-dev.flyerbase.localhost"' <<<"$SAW" >/dev/null ||
  fail "the function didn't get the request as it was sent"
CODE=$(edge -o /dev/null -w '%{http_code}' -H 'Authorization: Bearer not.a.token' http://127.0.0.1:18089/functions/publicfn)
[ "$CODE" = 401 ] || fail "a bad token at a public function got $CODE, want 401"
CODE=$(edge -o /dev/null -w '%{http_code}' http://127.0.0.1:18089/functions/echo)
[ "$CODE" = 404 ] || fail "a function that isn't public got $CODE at the edge, want 404"
# Knative's own way in from the outside doesn't lead to it.
forward kourier-system kourier 18097 80
sleep 2
CODE=$(curl -sS -o /dev/null -w '%{http_code}' -H "Host: publicfn.$NS.svc.cluster.local" http://127.0.0.1:18097/)
[ "$CODE" = 404 ] || fail "publicfn answers $CODE around the edge, want 404"
wait $SLOW
read -r CODE TOOK <"$OUT/slow.txt"
[ "$CODE" = 200 ] && [ "$TOOK" -ge 65 ] || fail "a request of 65 s got $CODE after $TOOK s"
echo "a request of $TOOK s was answered"
# Closed again, it is gone from the edge.
kubectl -n $NS patch function/publicfn --type merge -p '{"spec":{"http":{"public":false}}}' >/dev/null
for _ in $(seq 1 30); do
  CODE=$(edge -o /dev/null -w '%{http_code}' http://127.0.0.1:18089/functions/publicfn)
  [ "$CODE" = 404 ] && break
  sleep 2
done
[ "$CODE" = 404 ] || fail "a function that is closed again still answers $CODE"

log "a Firebase codebase"
# One function of each of eight kinds (hack/e2e/codebase), deployed by one command and
# reached the way that a Firebase app reaches them.
whole() { "$OUT/flyerbase-cli" functions deploy -namespace $NS -codebase whole "$@" "$OUT/codebase.yaml"; }
# welcome reads a secret, so without it nothing is deployed.
greeting() { printf '%s\n' "$1" | "$OUT/flyerbase-cli" functions:secrets:set GREETING -namespace $NS -codebase five; }
! whole -wait 0s >"$OUT/unset.txt" 2>&1 && grep -qF 'functions secrets set GREETING' "$OUT/unset.txt" || fail "a deploy without the secret said $(cat "$OUT/unset.txt")"
greeting hello || fail "the secret wasn't set"
whole -wait 6m || { kubectl -n $NS get functions,pods || true; fail "the codebase wasn't deployed"; }
[ "$(whole | grep -c ': unchanged$')" = 8 ] || fail "the second deploy of the codebase changed something"
saw() { # Function, what its log has to say
  local said
  for _ in $(seq 1 60); do
    said=$(kubectl -n $NS logs -l "serving.knative.dev/service=$1" -c function --tail=-1 2>/dev/null || true)
    if grep -F "$2" <<<"$said"; then return; fi
    sleep 2
  done
  kubectl -n $NS logs deploy/flyerbase-dispatcher --tail=30 || true
  fail "the function $1 never said '$2': $(tail -5 <<<"$said")"
}
# Callers go on using the names that the code exports.
kubectl -n $NS wait function/place-order function/webhook-on-paid --for=condition=Public --timeout=2m || fail "a function of the codebase isn't public"
[ "$(kubectl -n $NS get function place-order -o jsonpath='{.status.publicURL}')" = http://demo-dev.flyerbase.localhost/functions/placeOrder ] ||
  fail "the address of placeOrder is $(kubectl -n $NS get function place-order -o jsonpath='{.status.publicURL}')"
call() { edge -X POST http://127.0.0.1:18089/functions/placeOrder -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' -d '{"data": {"item": "coffee"}}'; }
for _ in $(seq 1 30); do
  SAID=$(call || true)
  jq -e --arg uid "$UID_" '.result == {item: "coffee", uid: $uid}' <<<"$SAID" >/dev/null 2>&1 && break
  sleep 2
done
jq -ce --arg uid "$UID_" 'select(.result == {item: "coffee", uid: $uid})' <<<"$SAID" || fail "placeOrder answered $SAID"
for NAME in webhook-onPaid webhook-on-paid; do
  # Public says that the gateway took the route. Its proxies answer 503 "no healthy
  # upstream" for a moment after that, until they have looked up the address behind it.
  for _ in $(seq 1 30); do
    SAID=$(edge "http://127.0.0.1:18089/functions/$NAME/stripe?id=7" || true)
    [ "$SAID" = "no healthy upstream" ] || break
    sleep 1
  done
  jq -ce --arg prefix "/functions/$NAME" 'select(. == {url: "/stripe?id=7", prefix: $prefix})' <<<"$SAID" || fail "$NAME answered $SAID"
done
# A site's firebase.json names a function as Firebase does.
echo '{"hosting": {"rewrites": [{"source": "/pay/**", "function": {"functionId": "webhook-onPaid", "region": "us-central1"}}]}}' >"$OUT/rewrite.json"
hosting deploy www "$SITE" -config "$OUT/rewrite.json" -channel names >/dev/null
for _ in $(seq 1 30); do
  SAID=$(body www--names.sites.demo-dev.flyerbase.localhost '/pay/stripe?id=7')
  jq -e '.url == "/pay/stripe?id=7"' <<<"$SAID" >/dev/null 2>&1 && break
  sleep 1
done
jq -ce 'select(.url == "/pay/stripe?id=7")' <<<"$SAID" || fail "the site's rewrite to webhook-onPaid answered $SAID"
ORDER=order-$(date +%s)
curl -fsS -o /dev/null -X POST "http://127.0.0.1:18081/v1/documents/events/$ORDER" -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' -d "{\"owner\": \"$UID_\", \"status\": \"pending\", \"title\": \"Two coffees\"}"
saw on-order "onOrder saw $ORDER: Two coffees"
curl -fsS -o /dev/null -X POST http://127.0.0.1:18081/v1/queues/resize-photo/tasks -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' -d "{\"data\": {\"photo\": \"$ORDER.jpg\"}}" || fail "the task wasn't taken"
saw resize-photo "resizePhoto got $ORDER.jpg"
saw every-minute "everyMinute ran"
curl -fsS -o /dev/null -X POST http://127.0.0.1:18081/v1/topics/user-signed-up/messages -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' -d "{\"json\": {\"uid\": \"$ORDER\"}, \"attributes\": {\"plan\": \"free\"}}" || fail "the message wasn't taken"
saw welcome "welcome got $ORDER free hello"
# Somebody new, here without an account. Until the dispatcher has the trigger it misses people.
for _ in $(seq 1 15); do
  NEW=$(curl -fsS -X POST http://127.0.0.1:18080/v1/accounts:signInAnonymously | jq -r .access_token | claims | jq -r .sub)
  sleep 4
  kubectl -n $NS logs -l serving.knative.dev/service=greet-user -c function --tail=-1 2>/dev/null | grep -F "greetUser saw $NEW" && break
done
saw greet-user "greetUser saw $NEW"
# The Auth API asks vetSignIn about everybody who signs in with their provider.
for NAME in ben mallory; do kubectl -n $NS create serviceaccount $NAME --dry-run=client -o yaml | kubectl apply -f - >/dev/null; done
for _ in $(seq 1 15); do
  SAID=$(sign_in ben)
  jq -e .access_token <<<"$SAID" >/dev/null 2>&1 && break
  sleep 2
done
VETTED=$(jq -r .access_token <<<"$SAID" | claims | jq -r .claims.vetted) || true
[ "$VETTED" = "system:serviceaccount:$NS:ben" ] || fail "vetSignIn let ben in with '$VETTED': $(jq -c 'del(.access_token, .refresh_token)' <<<"$SAID")"
SAID=$(sign_in mallory)
jq -ce 'select((has("access_token") | not) and (.error_description | contains("mallory isn\u0027t welcome")))' <<<"$SAID" || fail "mallory signed in, or for another reason not: $(jq -c 'del(.access_token, .refresh_token)' <<<"$SAID")"
# A new value reaches it without a deploy. The old revision may still take a message or two.
greeting goodbye | grep -F 'starting again with it: welcome' || fail "a new value of the secret didn't start welcome again"
for _ in $(seq 1 30); do
  curl -fsS -o /dev/null -X POST http://127.0.0.1:18081/v1/topics/user-signed-up/messages -H "Authorization: Bearer $TOKEN" \
    -H 'Content-Type: application/json' -d '{"json": {"uid": "again"}, "attributes": {"plan": "free"}}'
  sleep 4
  kubectl -n $NS logs -l serving.knative.dev/service=welcome -c function --tail=-1 2>/dev/null | grep -F "welcome got again free goodbye" && break
done
saw welcome "welcome got again free goodbye"

# For "function logs" below: it gets the events that the next step writes.
kubectl apply -f - >/dev/null <<YAML
apiVersion: flyerbase.dev/v1alpha1
kind: Function
metadata:
  name: comes-and-goes
  namespace: $NS
spec:
  image: $(kubectl -n $NS get function echo -o jsonpath='{.status.image}')
  trigger:
    document:
      path: events/{id}
      events: [created]
YAML
kubectl -n $NS wait function/comes-and-goes --for=condition=Ready --timeout=4m || fail "the function comes-and-goes never became ready"

log "an alert arrives"
# A function that rejects its events: the dispatcher gives up on one, Prometheus
# fires FlyerbaseEventsDeadLettered, and Alertmanager posts it to the webhook. Reading
# the metrics, the rules and the wait for more of its group take up to a minute and a half.
kubectl apply -f - >/dev/null <<YAML
apiVersion: flyerbase.dev/v1alpha1
kind: Function
metadata:
  name: rejects
  namespace: $NS
spec:
  image: dev.local/publicfn:e2e
  env:
    - name: REJECT_EVENTS
      value: "1"
  trigger:
    document:
      path: events/{id}
      events: [created]
YAML
kubectl -n $NS wait function/rejects --for=condition=Ready --timeout=4m || { kubectl -n $NS get function/rejects -o yaml; fail "the function rejects never became ready"; }
ALERT=""
for i in $(seq 1 90); do
  # The dispatcher may see the trigger a moment later, so more than one event.
  [ $(( i % 10 )) -ne 1 ] || curl -fsS -o /dev/null -X POST "http://127.0.0.1:18081/v1/documents/events/$ID-reject-$i" \
    -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' -d "{\"owner\": \"$UID_\", \"status\": \"pending\", \"title\": \"Rejected\"}"
  ALERT=$(curl -fsS http://127.0.0.1:18087/alerts |
    jq -c --arg ns $NS '[.[].alerts[] | select(.labels.alertname == "FlyerbaseEventsDeadLettered" and .labels.trigger == "fn-rejects" and .labels.namespace == $ns)][0] // empty')
  [ -n "$ALERT" ] && break
  sleep 3
done
echo "the webhook got: $ALERT"
[ "$(jq -r '.annotations.runbook_url | split("#")[1]' <<<"${ALERT:-null}" 2>/dev/null)" = events-or-tasks-dont-get-to-their-function ] || {
  curl -fsS http://127.0.0.1:19090/api/v1/alertmanagers || true
  curl -fsS http://127.0.0.1:19090/api/v1/alerts | jq -c '.data.alerts[]' || true
  "$OUT/flyerbase-cli" functions failed -project demo -env dev -nats nats://localhost:14222 || true
  kubectl -n observability logs deploy/alertmanager --tail=20 || true
  fail "no alert arrived about the event that was given up on"
}
kubectl -n $NS delete function/rejects --wait=false >/dev/null
# Not before: until the dispatcher learns that a function is gone it gives up on what it
# sends there, and that alert, of the same namespace, would hold back the one above for five
# minutes. It learns so within seconds, and not when the kubelet next looks by itself.
LEFT=$(kubectl -n $NS get configmap flyerbase-triggers -o jsonpath='{.data.triggers\.json}' | jq '[.triggers[].name | select(IN("fn-on-order", "fn-resize-photo", "fn-every-minute", "fn-welcome", "fn-greet-user", "fn-rejects") | not)] | length')
# vet-sign-in stays: without it nobody signs in with their provider.
kubectl -n $NS delete function -l flyerbase.dev/codebase=whole --field-selector metadata.name!=vet-sign-in >/dev/null
for i in $(seq 1 30); do
  APPLIED=$(kubectl -n $NS logs deploy/flyerbase-dispatcher --tail=-1 | jq -R 'fromjson? | select(.message == "triggers applied") | .count' | tail -1)
  [ "$APPLIED" = "$LEFT" ] && break
  sleep 1
done
[ "$APPLIED" = "$LEFT" ] || fail "after 30 seconds the dispatcher still had $APPLIED triggers, not $LEFT"
echo "the dispatcher knew after about $i seconds that the functions are gone"
# What Kubernetes knows about pods, and each query of the dashboard on this env.
[ -n "$(promq "count(kube_pod_container_status_restarts_total{namespace=\"$NS\", container!=\"\"})")" ] || fail "nothing from kube-state-metrics"
while IFS=$'\t' read -r TITLE QUERY; do
  if [ -n "$(promq "$QUERY")" ]; then echo "  $TITLE: has data"; else
    echo "  $TITLE: empty"
    case $TITLE in *lerts*|*rrors*|*queue|Late*|"Events given up"*) ;; *) fail "the dashboard's panel '$TITLE' is empty: $QUERY" ;; esac
  fi
done < <(jq -r --arg ns $NS '.panels[] | [.title, (.targets[0].expr | gsub("\\$__rate_interval"; "15m") | gsub("\\$namespace"; $ns))] | join("\t")' \
  "$ROOT/deploy/observability/dashboards/flyerbase.json")

log "function logs"
# What a function wrote for an event is still there once it has scaled to zero, by its
# name, its revision and the fields of its JSON lines, and so is what a build wrote.
logs() { "$OUT/flyerbase-cli" functions logs -project demo -env dev "$@"; }
for _ in $(seq 1 60); do
  [ -z "$(kubectl -n $NS get pods -l flyerbase.dev/function=comes-and-goes -o name)" ] && break
  sleep 5
done
[ -z "$(kubectl -n $NS get pods -l flyerbase.dev/function=comes-and-goes -o name)" ] || fail "comes-and-goes never went"
LINE=$(logs comes-and-goes -text event -n 1 -json) || fail "flyerbase functions logs"
echo "$LINE"
jq -e --arg id "$ID-reject-" '.project == "demo" and .env == "dev" and .function == "comes-and-goes" and .revision == "comes-and-goes-00001"
  and .type == "dev.flyerbase.document.v1.created" and (.subject | contains($id)) and .severity == "INFO"' <<<"$LINE" >/dev/null || {
  kubectl -n observability logs daemonset/log-collector --tail=40 || true
  fail "the line of comes-and-goes: $LINE"
}
SUBJECT=$(jq -r .subject <<<"$LINE")
grep -qF "$SUBJECT" <<<"$(logs comes-and-goes -revision comes-and-goes-00001 -field "subject=$SUBJECT")" || fail "no line with the subject $SUBJECT"
[ -z "$(logs echo -field function=comes-and-goes)" ] || fail "the logs of echo have lines of another function"
[ -n "$(logs echo -builds -n 5)" ] || fail "nothing of what echo's build wrote"
# An admin reads them with their own sign-in, without the cluster.
kubectl -n $NS create serviceaccount ana --dry-run=client -o yaml | kubectl apply -f - >/dev/null
ANA=$(sign_in ana | jq -re .access_token) || fail "ana can't sign in: $(sign_in ana | jq -c .error_description)"
as_ana() { FLYERBASE_TOKEN=$ANA "$OUT/flyerbase-cli" functions logs comes-and-goes -url http://127.0.0.1:18081 "$@"; }
if SAID=$(as_ana 2>&1); then fail "somebody without the role read logs: $SAID"; fi
grep -q 403 <<<"$SAID" || fail "without the role: $SAID"
"$OUT/flyerbase-cli" users roles "$(claims <<<"$ANA" | jq -r .sub)" admin \
  -project demo -env dev -nats nats://localhost:14222
for _ in $(seq 1 15); do SAID=$(as_ana -field "subject=$SUBJECT" 2>&1) && break; sleep 1; done
grep -qF "$SUBJECT" <<<"$SAID" || fail "ana, who is an admin, got: $SAID"
CODE=$(curl -sS -o /dev/null -w '%{http_code}' http://127.0.0.1:18081/v1/functions/comes-and-goes/logs -H "Authorization: Bearer $TOKEN")
[ "$CODE" = 403 ] || fail "an anonymous user got $CODE for logs, want 403"

log "diagnostic tools"
# The same admin's agent asks how far the write got. What is in the document isn't in the answer.
diagnose() { # diagnose TOKEN TOOL ARGUMENTS
  curl -sS -w '\n%{http_code}' http://127.0.0.1:18081/v1/diagnose -H "Authorization: Bearer $1" -H 'Content-Type: application/json' \
    -H 'Accept: application/json, text/event-stream' \
    -d "$(jq -nc --arg tool "$2" --argjson args "$3" '{jsonrpc: "2.0", id: 1, method: "tools/call", params: {name: $tool, arguments: $args}}')"
}
SAID=$(diagnose "$ANA" trace_operation "$(jq -nc --arg p "${SUBJECT#documents/}" '{path: $p}')")
jq -se --arg p "${SUBJECT#documents/}" '.[1] == 200 and (.[0].result.structuredContent.changes[0] | .path == $p and .projection == "applied"
  and any(.functions[]; .name == "fn-comes-and-goes" and .state == "finished"))' \
  <<<"$SAID" >/dev/null || fail "trace_operation said: $SAID"
case $SAID in *Rejected*) fail "trace_operation gives what is in the document: $SAID" ;; esac
SAID=$(diagnose "$ANA" list_consumers '{}')
jq -se '.[1] == 200 and any(.[0].result.structuredContent.functions[]; .name == "fn-comes-and-goes" and .dispatcher and (.stalled | not))' <<<"$SAID" >/dev/null || fail "list_consumers said: $SAID"
SAID=$(diagnose "$TOKEN" list_consumers '{}')
[ "$(tail -n 1 <<<"$SAID")" = 403 ] || fail "an anonymous user got from the diagnostic tools: $SAID"
AUDIT=$(kubectl -n $NS logs deployment/flyerbase-data --tail=2000)
grep -q '"diagnostic tool".*refused: no permission' <<<"$AUDIT" || fail "the refused call isn't in the data service's log"
kubectl -n $NS delete function/comes-and-goes --wait=false >/dev/null

log "a job that runs to its end"
kubectl -n $NS create serviceaccount exporter --dry-run=client -o yaml | kubectl apply -f - >/dev/null
kubectl apply -f - >/dev/null <<YAML
apiVersion: flyerbase.dev/v1alpha1
kind: BatchJob
metadata:
  name: export
  namespace: $NS
spec:
  image: flyerbase-e2e/batch:e2e
  serviceAccountName: exporter
  timeout: 45s
  env:
    - name: AUTH_URL
      value: http://flyerbase-auth.$NS.svc:8080
    - name: DATA_URL
      value: http://flyerbase-data.$NS.svc:8080
---
apiVersion: flyerbase.dev/v1alpha1
kind: Function
metadata:
  name: after-export
  namespace: $NS
spec:
  image: $(kubectl -n $NS get function echo -o jsonpath='{.status.image}')
  scaling:
    minScale: 1
  trigger:
    job:
      name: export
YAML
kubectl -n $NS wait function/after-export --for=condition=Ready --timeout=4m || fail "the function after-export never became ready"
runs() { # runs PATH [BODY]: a call to the runs of export as ana; the answer, then the status
  curl -sS -w '\n%{http_code}' "http://127.0.0.1:18081/v1/jobs/export/runs$1" -H "Authorization: Bearer $ANA" "${@:2}"
}
ended() { # ended RUN STATE: waits for a run's end
  for _ in $(seq 1 60); do
    RUN=$(runs "/$1" | head -n 1)
    case $(jq -r .state <<<"$RUN") in pending | running) sleep 2 ;; *) break ;; esac
  done
  echo "$RUN"
  [ "$(jq -r .state <<<"$RUN")" = "$2" ] || {
    kubectl -n $NS get batchruns,jobs,pods -l flyerbase.dev/job=export -o wide || true
    kubectl -n $NS get batchruns -o yaml | tail -40 || true
    kubectl -n $NS logs -l flyerbase.dev/job=export --tail=20 --prefix || true
    kubectl -n $NS logs deploy/flyerbase-dispatcher --tail=20 || true
    kubectl -n flyerbase-system logs deploy/flyerbase-functions --tail=20 || true
    fail "run $1: want $2"
  }
}
CODE=$(curl -sS -o /dev/null -w '%{http_code}' -X POST http://127.0.0.1:18081/v1/jobs/export/runs -H "Authorization: Bearer $TOKEN")
[ "$CODE" = 403 ] || fail "an anonymous user got $CODE for a run, want 403"
SAID=$(runs "" -d '{"id": "'"$ID"'", "data": {"month": 12}}')
[ "$(tail -n 1 <<<"$SAID")" = 201 ] || fail "starting a run: $SAID"
SAID=$(runs "" -d '{"id": "'"$ID"'", "data": {"month": 12}}')
[ "$(tail -n 1 <<<"$SAID")" = 200 ] || fail "starting it again: $SAID"
runs "" -d '{"id": "'"$ID"'-broken", "data": {"exit": 3}}' >/dev/null
runs "" -d '{"id": "'"$ID"'-slow", "data": {"sleep": "1h"}}' >/dev/null
runs "" -d '{"id": "'"$ID"'-unwanted", "data": {"sleep": "1h"}}' >/dev/null
ended "$ID" succeeded
SAID=$(kubectl -n $NS logs -l flyerbase.dev/job=export --tail=-1)
[ "$(grep -c "run $ID is running with {\"month\":12}" <<<"$SAID")" = 1 ] || fail "the runs said: $SAID"
ended "$ID-broken" failed
grep -q 'status 3' <<<"$RUN" || fail "a run that failed doesn't say how: $RUN"
for _ in $(seq 1 30); do [ "$(runs "/$ID-unwanted" | head -n 1 | jq -r .state)" = running ] && break; sleep 1; done
SAID=$(runs "/$ID-unwanted/cancel" -X POST)
[ "$(tail -n 1 <<<"$SAID")" = 200 ] || fail "canceling a run: $SAID"
ended "$ID-unwanted" canceled
ended "$ID-slow" timedOut
# Both that were stopped have no container left.
[ -z "$(kubectl -n $NS get pods -l flyerbase.dev/job=export --field-selector=status.phase=Running -o name)" ] || fail "a run that was stopped goes on"
for _ in $(seq 1 30); do
  SAID=$(kubectl -n $NS logs -l flyerbase.dev/function=after-export -c function --tail=-1)
  [ "$(grep -c "jobs/export/runs/$ID" <<<"$SAID")" -ge 4 ] && break
  sleep 1
done
[ "$(grep -c "jobs/export/runs/$ID" <<<"$SAID")" -ge 4 ] || fail "the function got of the ends of four runs: $SAID"
kubectl -n $NS delete function/after-export --wait=false >/dev/null

log "a site over HTTPS on its own host"
# The chart's own edge in the place of the example's: a certificate for each host, also a
# wildcard one for previews, from a certificate authority of the test's own. The Firebase
# SDKs' suite calls the APIs this way (test/firebase-sdks/cluster.sh).
kubectl apply -f "$ROOT/test/firebase-sdks/issuer.yaml" >/dev/null
kubectl -n cert-manager wait certificate/test-ca --for=condition=Ready --timeout=2m >/dev/null
kubectl -n cert-manager get secret test-ca -o jsonpath='{.data.ca\.crt}' | base64 -d >"$OUT/edge-ca.crt"
API=api.demo-dev.flyerbase.localhost
helm template demo-dev "$ROOT/deploy/charts/flyerbase-env" -n $NS -f "$ROOT/hack/e2e/values.yaml" --show-only templates/edge.yaml \
  --set edge.enabled=true --set edge.apiHost=$API --set auth.issuer=https://$API/auth \
  --set edge.tls.issuer.name=test-ca --set edge.tls.wildcardIssuer.name=test-ca >"$OUT/edge.yaml"
kubectl -n $NS apply -f "$OUT/edge.yaml" >/dev/null
kubectl -n $NS wait certificate --all --for=condition=Ready --timeout=3m
for _ in $(seq 1 60); do
  [ -z "$(kubectl -n envoy-gateway-system get "$EDGE_SVC" -o jsonpath='{.spec.ports[?(@.port==443)].port}')" ] || break
  sleep 2
done
forward envoy-gateway-system "${EDGE_SVC#*/}" 18443 443
secure() { # host, path: the status and the release, by a host name that the certificate has to cover
  curl -sS -o /dev/null -w '%{http_code} %header{x-flyerbase-release}' --cacert "$OUT/edge-ca.crt" --resolve "$1:18443:127.0.0.1" "https://$1:18443$2" 2>&1 || true
}
WANT=$(site $LIVE /)
[ "${WANT%% *}" = 200 ] || fail "the site itself: $WANT"
for _ in $(seq 1 45); do [ "$(secure $LIVE /)" = "$WANT" ] && break; sleep 2; done
[ "$(secure $LIVE /)" = "$WANT" ] || { kubectl -n $NS get listenerset,certificate,httproute || true; fail "the site over HTTPS: $(secure $LIVE /), want $WANT"; }
[ "$(secure $PREVIEW /)" = "200 $R2" ] || fail "a preview over HTTPS: $(secure $PREVIEW /), want 200 $R2"
GOT=$(secure $API /auth/.well-known/jwks.json)
[ "${GOT%% *}" = 200 ] || fail "the API's host over HTTPS: $GOT"
TO=$(curl -sS -o /dev/null -w '%{http_code} %{redirect_url}' -H "Host: $LIVE" 'http://127.0.0.1:18089/app/settings?a=b')
[ "$TO" = "301 https://$LIVE/app/settings?a=b" ] || fail "plain HTTP leads to: $TO"
echo "$LIVE, $PREVIEW and $API answer over HTTPS"

log "hibernation"
# Turn hibernation on with a short idle time: the projection database stops,
# a write still lands in the log while it sleeps, and the read that follows
# wakes it and sees the write.
helm upgrade demo-dev "$ROOT/deploy/charts/flyerbase-env" -n $NS -f "$ROOT/hack/e2e/values.yaml" \
  --set-file auth.config="$OUT/e2e-auth-config.json" \
  ${TLS_VALUES[@]+"${TLS_VALUES[@]}"} --set postgres.hibernate.enabled=true --set postgres.hibernate.idle=1m --wait --timeout 5m >/dev/null
kubectl -n $NS rollout status deploy/flyerbase-hibernate --timeout=3m
forward $NS flyerbase-data 18091 8080
sleep 3
hibernated() { kubectl -n $NS get cluster.postgresql.cnpg.io demo-dev-pg -o jsonpath='{.status.conditions[?(@.type=="cnpg.io/hibernation")].status}' 2>/dev/null || true; }
for _ in $(seq 1 60); do
  [ "$(hibernated)" = True ] && [ -z "$(kubectl -n $NS get pods -l cnpg.io/cluster=demo-dev-pg -o name 2>/dev/null)" ] && break
  sleep 5
done
[ "$(hibernated)" = True ] || { kubectl -n $NS logs deploy/flyerbase-hibernate --tail=30 || true; kubectl -n $NS get cluster.postgresql.cnpg.io demo-dev-pg -o yaml | tail -40 || true; fail "database never hibernated"; }
echo "hibernated after $(kubectl -n $NS logs deploy/flyerbase-hibernate | grep -c hibernating) request(s): $(kubectl -n $NS get pods -l cnpg.io/cluster=demo-dev-pg -o name | wc -l) postgres pods"
SLEPT=$ID-asleep
WRITE=$(curl -sS -w '\n%{http_code}' -X POST "http://127.0.0.1:18091/v1/documents/events/$SLEPT" \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d "{\"owner\": \"$UID_\", \"status\": \"pending\", \"title\": \"Written while asleep\"}")
echo "write while asleep: $WRITE"
[ "$(tail -1 <<<"$WRITE")" -lt 300 ] || fail "write while the database slept: $WRITE"
VERSION=$(head -1 <<<"$WRITE" | jq -r .version)
FIRST=$(curl -sS -o /dev/null -w '%{http_code} %header{retry-after}' "http://127.0.0.1:18091/v1/documents/events/$SLEPT" -H "Authorization: Bearer $TOKEN")
echo "first read: $FIRST"
START=$(date +%s)
for _ in $(seq 1 60); do
  READ=$(curl -fsS "http://127.0.0.1:18091/v1/documents/events/$SLEPT?minVersion=$VERSION" -H "Authorization: Bearer $TOKEN" 2>/dev/null || true)
  [ "$(jq -r .data.title <<<"${READ:-null}" 2>/dev/null)" = "Written while asleep" ] && break
  sleep 5
done
[ "$(jq -r .data.title <<<"${READ:-null}")" = "Written while asleep" ] ||
  { kubectl -n $NS logs deploy/flyerbase-hibernate --tail=30 || true; kubectl -n $NS logs deploy/flyerbase-data --tail=40 || true; fail "database never woke: ${READ:-no reply}"; }
echo "woke and read the write in $(( $(date +%s) - START ))s"
[ "$(hibernated)" != True ] || fail "still reported hibernated after the read"

log "PASS"
