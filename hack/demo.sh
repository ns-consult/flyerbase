#!/usr/bin/env bash
# The flyer triage demo (#39), end to end on the local kind cluster.
#
# Two people sign in. Alice uploads two event flyers. The extractor agent
# reads each one and writes an event document for her; the checker agent
# compares it with the calendar; the publisher function (TypeScript) posts
# what passed. The second flyer clashes with the first, so the checker
# flags it and a Cedar rule holds it until Carol, an approver, grants it.
# Each flyer's path, from upload to publish, is one trace in Jaeger.
#
# The model is an offline stub (hack/demo/models/vision.yaml) unless
# DEMO_MODEL=live, which uses examples/flyer-triage/models/vision.yaml and
# provider credentials from the Secret named by DEMO_MODEL_SECRET.
#
# Usage: make dev-up && make demo     (runs make e2e first if needed)
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
export KUBECONFIG=${KUBECONFIG:-$ROOT/.dev/kubeconfig}
export PATH=$ROOT/.dev/bin:$PATH
CLUSTER=${CLUSTER:-flyerbase}
NS=fb-demo-dev
OUT=$ROOT/.dev/demo
DEMO=$ROOT/hack/demo
FLYERS=$ROOT/examples/flyer-triage/golden/flyers
mkdir -p "$OUT"
say() { printf '\n\033[1m== %s\033[0m\n' "$*"; }
fail() { printf 'FAIL: %s\n' "$*" >&2; diagnose; exit 1; }
diagnose() {
  set +e
  for d in flyerbase-dispatcher flyerbase-data flyerbase-storage flyerbase-auth flyerbase-modelgw; do
    echo "--- $d"; kubectl -n $NS logs deploy/$d --tail=40 2>/dev/null
  done
  for fn in flyer-extractor flyer-checker publisher publisher-approvals; do
    echo "--- $fn"; kubectl -n $NS logs -l serving.knative.dev/service=$fn -c function --tail=40 2>/dev/null
  done
  kubectl -n $NS get functions 2>/dev/null
  set -e
}

if ! kubectl -n $NS get deploy/flyerbase-data >/dev/null 2>&1 || ! kubectl -n $NS get function/publisher >/dev/null 2>&1; then
  say "platform not installed yet: running make e2e first"
  "$ROOT/hack/e2e.sh"
fi

say "build the model gateway and the agents"
(cd "$ROOT" && CGO_ENABLED=0 GOOS=linux go build -trimpath -o "$OUT/flyerbase-modelgw" ./cmd/flyerbase-modelgw)
docker build -q --build-arg CMD=flyerbase-modelgw -t flyerbase-e2e/flyerbase-modelgw:e2e -f "$ROOT/hack/e2e/Dockerfile" "$OUT" >/dev/null
CTX=$OUT/agents-image
rm -rf "$CTX" && mkdir -p "$CTX"
(cd "$ROOT" && CGO_ENABLED=0 GOOS=linux go build -trimpath -o "$CTX/flyerbase-agent" ./cmd/flyerbase-agent)
(cd "$ROOT" && CGO_ENABLED=0 GOOS=linux go build -trimpath -o "$CTX/flyer-checker" ./examples/flyer-triage/cmd/flyer-checker)
cp -r "$ROOT/examples/flyer-triage/agents" "$CTX/agents"
# dev.local: Knative runs it as tagged, without asking a registry for a digest.
docker build -q -t dev.local/flyer-triage:demo -f "$DEMO/Dockerfile" "$CTX" >/dev/null
kind load docker-image --name "$CLUSTER" flyerbase-e2e/flyerbase-modelgw:e2e dev.local/flyer-triage:demo >/dev/null

say "register the agents with the Auth API"
EXTRACTOR_REV=$("$CTX/flyerbase-agent" revision "$CTX/agents/extractor/agent.yaml")
CHECKER_REV=$("$CTX/flyer-checker" revision "$CTX/agents/checker/agent.yaml")
# Workloads prove who they are with projected service account tokens from
# this cluster's issuer; the Auth API reads its keys from the API server.
SA_ISSUER=$(kubectl get --raw /.well-known/openid-configuration | jq -r .issuer)
SA=system:serviceaccount:$NS
jq -n --arg iss "$SA_ISSUER" --arg sa "$SA" --arg ext "$EXTRACTOR_REV" --arg chk "$CHECKER_REV" '{
  upstreams: [{
    issuer: $iss, audience: "flyerbase-auth", kind: "workload",
    jwksUrl: "https://kubernetes.default.svc/openid/v1/jwks",
    caFile: "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt",
    tokenFile: "/var/run/secrets/kubernetes.io/serviceaccount/token"
  }],
  agents: [
    {name: "flyer-extractor", revision: $ext, workload: "\($sa):flyer-extractor",
     scopes: ["flyers:read", "events:write"], triggers: ["dev.flyerbase.object.v1.finalized"]},
    {name: "flyer-checker", revision: $chk, workload: "\($sa):flyer-checker",
     scopes: ["events:read", "events:check"]}
  ],
  workloads: [
    {name: "publisher", workload: "\($sa):publisher", roles: ["publisher"]},
    {name: "demo-admin", workload: "\($sa):demo-admin", roles: ["admin"]}
  ],
  eventStreams: ["FB_DEMO_DEV_STORAGE"]
}' >"$OUT/auth-config.json"
echo "extractor $EXTRACTOR_REV, checker $CHECKER_REV, issuer $SA_ISSUER"

MODEL=$DEMO/models/vision.yaml
EXTRA=()
if [ "${DEMO_MODEL:-stub}" = live ]; then
  MODEL=$ROOT/examples/flyer-triage/models/vision.yaml
  EXTRA=(--set "modelgw.credentialsSecret=${DEMO_MODEL_SECRET:?set DEMO_MODEL_SECRET to a Secret with provider keys}")
fi

say "install the demo on top of the e2e release"
kubectl -n $NS create serviceaccount demo-admin --dry-run=client -o yaml | kubectl apply -f - >/dev/null
"$ROOT/hack/operator-ready.sh" $NS
# The e2e run leaves hibernation on, so flyerbase-hibernate may own the
# Cluster's cnpg.io/hibernation annotation; turning it off takes it back.
helm upgrade --install demo-dev "$ROOT/deploy/charts/flyerbase-env" -n $NS --force-conflicts \
  -f "$ROOT/hack/e2e/values.yaml" -f "$DEMO/values.yaml" \
  --set-file auth.config="$OUT/auth-config.json" \
  --set-file 'modelgw.models.vision\.yaml'="$MODEL" "${EXTRA[@]}" --wait --timeout 10m >/dev/null
# Config maps changed under running pods.
kubectl -n $NS rollout restart deploy/flyerbase-auth deploy/flyerbase-storage >/dev/null
kubectl -n $NS rollout status deploy/flyerbase-auth --timeout=3m >/dev/null
kubectl -n $NS rollout status deploy/flyerbase-storage --timeout=3m >/dev/null
PUBLISHER_IMAGE=$(kubectl -n $NS get function publisher -o jsonpath='{.status.image}')
[ -n "$PUBLISHER_IMAGE" ] || fail "the publisher has no built image; run make e2e"
sed "s|PUBLISHER_IMAGE|$PUBLISHER_IMAGE|" "$DEMO/publisher.yaml" | kubectl apply -f - >/dev/null

for fn in flyer-extractor flyer-checker publisher publisher-approvals; do
  if ! kubectl -n $NS wait function/$fn --for=condition=Ready --timeout=6m >/dev/null; then
    kubectl -n $NS get function $fn -o yaml
    fail "function $fn not ready"
  fi
done
kubectl -n $NS get functions

PIDS=()
trap 'kill "${PIDS[@]}" 2>/dev/null || true' EXIT
forward() { kubectl -n "$1" port-forward "svc/$2" "$3:$4" >/dev/null & PIDS+=($!); }
forward $NS flyerbase-auth 18180 8080
forward $NS flyerbase-data 18181 8080
forward $NS flyerbase-storage 18183 8080
forward observability jaeger 18786 16686
sleep 3
AUTH=http://127.0.0.1:18180 DATA=http://127.0.0.1:18181 STORAGE=http://127.0.0.1:18183 JAEGER=http://127.0.0.1:18786

claims() {
  local p; p=$(cut -d. -f2 <<<"$1" | tr '_-' '/+')
  while [ $((${#p} % 4)) -ne 0 ]; do p+="="; done
  base64 -d <<<"$p"
}
sub() { claims "$1" | jq -r .sub; }

say "Alice and Carol sign in"
ALICE_TOKEN=$(curl -fsS -X POST $AUTH/v1/accounts:signInAnonymously | jq -r .access_token)
CAROL=$(curl -fsS -X POST $AUTH/v1/accounts:signInAnonymously)
CAROL_TOKEN=$(jq -r .access_token <<<"$CAROL")
ALICE=$(sub "$ALICE_TOKEN") CAROL_UID=$(sub "$CAROL_TOKEN")
echo "alice is $ALICE, carol is $CAROL_UID"

say "an admin makes Carol an approver"
# The admin is a workload: a service account token, exchanged at the Auth
# API, like Firebase's Admin SDK.
ADMIN_SA=$(kubectl -n $NS create token demo-admin --audience flyerbase-auth)
ADMIN_TOKEN=$(curl -fsS $AUTH/v1/token -d grant_type=urn:ietf:params:oauth:grant-type:token-exchange \
  -d subject_token_type=urn:ietf:params:oauth:token-type:jwt --data-urlencode subject_token="$ADMIN_SA" | jq -r .access_token)
curl -fsS $AUTH/v1/accounts:setClaims -H "Authorization: Bearer $ADMIN_TOKEN" \
  -d "{\"uid\": \"$CAROL_UID\", \"roles\": [\"approver\"]}"; echo
CAROL_TOKEN=$(curl -fsS $AUTH/v1/token -d grant_type=refresh_token \
  --data-urlencode refresh_token="$(jq -r .refresh_token <<<"$CAROL")" | jq -r .access_token)
echo "carol's token now carries roles $(claims "$CAROL_TOKEN" | jq -c .roles)"

# upload FLYER TRACEPARENT: Alice uploads a flyer as part of a new trace.
upload() {
  curl -fsS -X PUT "$STORAGE/v1/buckets/uploads/objects/flyers/$ALICE/$1.png" \
    -H "Authorization: Bearer $ALICE_TOKEN" -H 'Content-Type: image/png' -H "traceparent: $2" \
    --data-binary "@$FLYERS/$1.png" >/dev/null
}

# event FLYER: Alice's event document read off that flyer, once it exists.
event() {
  curl -fsS -X POST $DATA/v1/query -H "Authorization: Bearer $ALICE_TOKEN" -H 'Content-Type: application/json' \
    -d "{\"collection\": \"events\", \"where\": [{\"field\": \"owner\", \"op\": \"==\", \"value\": \"$ALICE\"}], \"limit\": 50}" |
    jq -c --arg src "uploads/flyers/$ALICE/$1.png" '[.documents[] | select(.data.source == $src)][0] // empty'
}

# wait_for FLYER JQ WHAT: poll Alice's event until JQ holds.
wait_for() {
  local doc
  for _ in $(seq 1 90); do
    doc=$(event "$1" || true)
    if [ -n "$doc" ] && jq -e "$2" <<<"$doc" >/dev/null; then echo "$doc"; return; fi
    sleep 2
  done
  echo "last seen: ${doc:-nothing}" >&2
  fail "$3"
}

newtrace() { printf '00-%s-%s-01' "$(openssl rand -hex 16)" "$(openssl rand -hex 8)"; }
show() { jq -r '"  \(.path): \(.data.title) at \(.data.venue // "?"), \(.data.start // "no date") -> status \(.data.status)\(if (.data.flags // []) != [] then " \(.data.flags | map(.kind) | join(","))" else "" end)\(if .data.published then ", published \(.data.publishedAt)" else "" end)"' <<<"$1"; }

say "Alice uploads the Jazz Night flyer"
TP1=$(newtrace)
upload 01-jazz-night "$TP1"
DOC=$(wait_for 01-jazz-night '.data.title' "the extractor never wrote an event for 01-jazz-night")
echo "extracted:"; show "$DOC"
DOC=$(wait_for 01-jazz-night '.data.status == "ok"' "the checker never passed 01-jazz-night")
echo "checked:"; show "$DOC"
DOC=$(wait_for 01-jazz-night '.data.published == true' "the publisher never published 01-jazz-night")
echo "published:"; show "$DOC"
JAZZ=$(jq -r .path <<<"$DOC")

say "Alice uploads a Poetry Slam flyer: same venue, same night"
TP2=$(newtrace)
upload 08-overlap-same-venue "$TP2"
DOC=$(wait_for 08-overlap-same-venue '.data.status == "flagged"' "the checker never flagged 08-overlap-same-venue")
echo "flagged:"; show "$DOC"
jq -r '.data.flags[] | "  \(.kind): \(.reason)"' <<<"$DOC"
jq -e --arg with "$JAZZ" '.data.flags | any(.with == $with)' <<<"$DOC" >/dev/null || fail "the flag does not name $JAZZ"
SLAM=$(jq -r .path <<<"$DOC")
SLAM_ID=${SLAM#events/}
sleep 5
[ "$(event 08-overlap-same-venue | jq -r '.data.published // false')" = false ] || fail "a flagged event was published without approval"
echo "  held: flagged events need an approval (rule publish-flagged-needs-approval)"

say "Alice can't approve it herself; Carol can"
APPROVAL=demo-$(date +%s)
CODE=$(curl -sS -o /dev/null -w '%{http_code}' -X POST "$DATA/v1/documents/approvals/$APPROVAL-self" \
  -H "Authorization: Bearer $ALICE_TOKEN" -H 'Content-Type: application/json' \
  -d "{\"event\": \"$SLAM_ID\", \"decision\": \"granted\", \"approver\": \"$ALICE\"}")
[ "$CODE" = 403 ] || fail "Alice approving her own event got $CODE, want 403"
echo "  alice: $CODE"
# Carol's approval continues the flyer's trace, so the publish joins it.
BODY="{\"event\": \"$SLAM_ID\", \"decision\": \"granted\", \"approver\": \"$CAROL_UID\"}"
CODE=$(curl -sS -o "$OUT/approval.json" -w '%{http_code}' -X POST "$DATA/v1/documents/approvals/$APPROVAL" -H "traceparent: $TP2" \
  -H "Authorization: Bearer $CAROL_TOKEN" -H 'Content-Type: application/json' -d "$BODY")
if [ "$CODE" != 201 ]; then
  echo "approval: $BODY"; echo "carol: $(claims "$CAROL_TOKEN")"; cat "$OUT/approval.json"; echo
  curl -sS "$DATA/v1/documents/$SLAM" -H "Authorization: Bearer $CAROL_TOKEN"; echo
  fail "Carol's approval got $CODE, want 201"
fi
echo "  carol: $CODE, granted approvals/$APPROVAL"
DOC=$(wait_for 08-overlap-same-venue '.data.published == true' "the publisher never published the approved event")
echo "published:"; show "$DOC"

say "one trace from upload to publish"
# trace_services TRACEPARENT: the services with spans in that trace.
trace_services() {
  local id; id=$(cut -d- -f2 <<<"$1")
  { curl -fsS "$JAEGER/api/v3/traces/$id" 2>/dev/null |
      jq -r '.. | objects | select(.key? == "service.name") | .value.stringValue' 2>/dev/null ||
    curl -fsS "$JAEGER/api/traces/$id" 2>/dev/null | jq -r '.data[].processes[].serviceName' 2>/dev/null; } | sort -u
}
WANT="flyerbase-storage flyerbase-dispatcher flyerbase-agent-flyer-extractor flyerbase-modelgw flyerbase-data flyerbase-agent-flyer-checker"
for tp in "$TP1" "$TP2"; do
  for _ in $(seq 1 30); do
    GOT=$(trace_services "$tp" | tr '\n' ' ')
    MISSING=""
    for s in $WANT; do grep -qw "$s" <<<"$GOT" || MISSING+=" $s"; done
    [ -z "$MISSING" ] && break
    sleep 2
  done
  [ -z "$MISSING" ] || fail "trace $(cut -d- -f2 <<<"$tp") lacks:$MISSING (has: $GOT)"
  echo "trace $(cut -d- -f2 <<<"$tp"): $GOT"
done
# The publish is the third write in the clean flyer's trace: create, check, publish.
echo "open http://localhost:18786/trace/$(cut -d- -f2 <<<"$TP1") while this runs, or port-forward svc/jaeger in observability"

say "PASS"
