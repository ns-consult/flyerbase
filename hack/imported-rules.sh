#!/usr/bin/env bash
# Imported Firestore rules in an installed env (docs/rules-firestore.md):
# import hack/imported/firestore.rules, give the ruleset to the minimal
# profile's release with rules.imported, and check that a signed-in user
# reads, writes, queries and listens as those rules say. Then the same with
# the realtime gateway on its own instead of inside flyerbase-data.
#
# On top of `make minimal`, whose release, images and TAG it uses; with
# SKIP_BUILD=1 the flyerbase-realtime image is there already too.
#
# Usage: make dev-up && make minimal && make imported-rules
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
export KUBECONFIG=${KUBECONFIG:-$ROOT/.dev/kubeconfig}
export PATH=$ROOT/.dev/bin:$PATH
CLUSTER=${CLUSTER:-flyerbase}
TAG=${TAG:-minimal}
NS=fb-mini-dev
RELEASE=mini-dev
OUT=$ROOT/.dev/imported-rules
log() { printf '\n== %s\n' "$*"; }
fail() {
  printf 'FAIL: %s\n' "$*" >&2
  kubectl -n $NS get pods -o wide >&2 || true
  for d in flyerbase-rules flyerbase-data flyerbase-realtime; do kubectl -n $NS logs "deploy/$d" --tail=30 >&2 || true; done
  exit 1
}
mkdir -p "$OUT"

if [ "${SKIP_BUILD:-}" != 1 ]; then
  log "build flyerbase-realtime"
  cp "$ROOT/hack/e2e/Dockerfile" "$OUT/Dockerfile"
  (cd "$ROOT" && CGO_ENABLED=0 GOOS=linux go build -trimpath -o "$OUT/flyerbase-realtime" ./cmd/flyerbase-realtime)
  docker build -q --build-arg CMD=flyerbase-realtime -t "flyerbase-e2e/flyerbase-realtime:$TAG" "$OUT" >/dev/null
  kind load docker-image --name "$CLUSTER" "flyerbase-e2e/flyerbase-realtime:$TAG" >/dev/null
fi

log "import the rules"
(cd "$ROOT" && go run ./cmd/flyerbase rules import -min-coverage 100 -out "$OUT/ruleset" hack/imported/firestore.rules)

PIDS=()
stop() { [ ${#PIDS[@]} -eq 0 ] || kill "${PIDS[@]}" 2>/dev/null || true; PIDS=(); }
trap stop EXIT
forward() {
  kubectl -n $NS port-forward "svc/$1" "$2:8080" >/dev/null & PIDS+=($!)
  for _ in $(seq 1 30); do curl -s -o /dev/null "http://127.0.0.1:$2/healthz" && return; sleep 1; done
  fail "$1 does not answer"
}

# call WANT METHOD PATH [BODY]: the answer of the Data API in $BODY, as the
# user of $TOKEN. 503 is asked again: the engine or the log is starting.
call() {
  local want=$1 method=$2 path=$3 code
  for _ in $(seq 1 30); do
    code=$(curl -s -o "$OUT/body" -w '%{http_code}' -X "$method" "http://127.0.0.1:19081/v1/$path" \
      -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' ${4:+-d "$4"}) || true
    [ "$code" = 503 ] || [ "$code" = 000 ] || break
    sleep 2
  done
  BODY=$(cat "$OUT/body")
  [ "$code" = "$want" ] || fail "$method $path: $code, want $want: $BODY"
}
# listen NAME PARAM VALUE starts a listener that writes to $OUT/NAME.
listen() {
  curl -sNG "http://127.0.0.1:19082/v1/listen" --data-urlencode "$2=$3" -H "Authorization: Bearer $TOKEN" >"$OUT/$1" 2>&1 & PIDS+=($!)
}
hears() {
  for _ in $(seq 1 30); do grep -qF -- "$2" "$OUT/$1" && return; sleep 1; done
  fail "listener $1 never had $2: $(cat "$OUT/$1")"
}
refused() {
  local code
  code=$(curl -s -m 20 -o "$OUT/body" -w '%{http_code}' -G "http://127.0.0.1:19082/v1/listen" --data-urlencode "$1=$2" -H "Authorization: Bearer $TOKEN") || true
  [ "$code" = 403 ] || fail "listening to $2: $code, want 403: $(head -c 400 "$OUT/body")"
}

check() {
  local org note signin me
  org=o$1$(date +%s) note=n$1$(date +%s)
  forward flyerbase-auth 19080
  forward flyerbase-data 19081
  forward flyerbase-realtime 19082
  signin=$(curl -fsS -X POST http://127.0.0.1:19080/v1/accounts:signInAnonymously)
  TOKEN=$(jq -r .access_token <<<"$signin")
  me=$(jq -r .uid <<<"$signin")

  # A nested path: one's own notes, and nobody else's.
  call 201 POST "documents/users/$me/notes/$note" '{"text": "first"}'
  call 403 POST "documents/users/someone/notes/$note" '{"text": "first"}'
  call 200 GET "documents/users/$me/notes/$note?consistency=strong"
  # get() and exists(): a file is for members, whom the org's owner names.
  call 201 POST "documents/orgs/$org" "{\"owner\": \"$me\"}"
  call 403 POST "documents/orgs/$org/files/plan" '{"name": "early"}'
  call 201 POST "documents/orgs/$org/members/$me" '{"role": "editor"}'
  call 201 POST "documents/orgs/$org/files/plan" '{"name": "plan-one"}'
  call 200 GET "documents/orgs/$org/files/plan?consistency=strong"
  # Queries, once the projection has the note.
  for _ in $(seq 1 30); do
    call 200 POST query "{\"collection\": \"users/$me/notes\", \"limit\": 10}"
    grep -q '"first"' <<<"$BODY" && break
    sleep 1
  done
  grep -q '"first"' <<<"$BODY" || fail "the query misses the note: $BODY"
  call 403 POST query '{"collection": "users/someone/notes", "limit": 10}'
  # A path that no match covers.
  call 403 POST documents/other/x '{"a": 1}'
  call 403 POST query '{"collection": "other", "limit": 10}'

  listen file doc "orgs/$org/files/plan"
  listen notes query "{\"collection\": \"users/$me/notes\", \"limit\": 10}"
  hears file plan-one
  hears notes '"first"'
  call 201 POST "documents/users/$me/notes/${note}b" '{"text": "second"}'
  hears notes '"second"'
  refused query '{"collection": "users/someone/notes", "limit": 10}'
  refused query '{"collection": "other", "limit": 10}'
  stop
}

install() {
  helm upgrade $RELEASE "$ROOT/deploy/charts/flyerbase-env" -n $NS \
    -f "$ROOT/deploy/charts/flyerbase-env/values-minimal.yaml" \
    --set project=mini --set env=dev \
    --set images.repository=flyerbase-e2e --set images.tag="$TAG" --set images.pullPolicy=Never \
    --set auth.keysSecret=auth-keys --set rules.imported=true \
    --set-file "rules.files.schema\\.cedarschema=$OUT/ruleset/schema.cedarschema" \
    --set-file "rules.files.policies\\.cedar=$OUT/ruleset/policies.cedar" \
    --set-file "rules.files.paths\\.json=$OUT/ruleset/paths.json" \
    "$@" --wait --timeout 10m >/dev/null
  for d in $(kubectl -n $NS get deploy -o name); do kubectl -n $NS rollout status "$d" --timeout=5m >/dev/null; done
}

log "listeners served by flyerbase-data"
install
check a
log "the realtime gateway on its own"
install --set realtime.embedded=false --set realtime.replicas=1
kubectl -n $NS get deploy flyerbase-realtime >/dev/null || fail "no flyerbase-realtime"
check b
echo "PASS: an imported ruleset decides reads, writes, queries and listeners, with the gateway inside flyerbase-data and on its own"
