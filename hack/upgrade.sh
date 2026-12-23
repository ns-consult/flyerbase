#!/usr/bin/env bash
# Upgrade test (#332): install an older version of a project env, write known
# data through the public APIs, upgrade in place to this checkout, and check
# that every write survived and the env still takes new writes.
#
# On top of `make dev-up`. FROM is any git ref: a release tag, or the pull
# request's base. The chart and images of each side are built from that
# side's own tree, so the test exercises the real `helm upgrade` path.
#
# Usage: make dev-up && FROM=origin/main hack/upgrade.sh
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
export KUBECONFIG=${KUBECONFIG:-$ROOT/.dev/kubeconfig}
export PATH=$ROOT/.dev/bin:$PATH
CLUSTER=${CLUSTER:-flyerbase}
FROM=${FROM:?set FROM to the git ref to upgrade from, such as origin/main or v0.1.0}
NS=fb-demo-dev
RELEASE=demo-dev
OUT=$ROOT/.dev/upgrade
log() { printf '\n== %s\n' "$*"; }
fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }

# The services this env runs. Optional components stay off on both sides:
# the test is about data, and each one would only add build time.
SERVICES=(flyerbase-auth flyerbase-data flyerbase-realtime flyerbase-rules flyerbase-storage flyerbase-dispatcher flyerbase-config flyerbase-hibernate)
OFF=(--set hosting.enabled=false --set messaging.enabled=false --set tools.enabled=false
  --set sandbox.enabled=false --set console.enabled=false --set vectors.enabled=false
  --set modelgw.enabled=false
  # flyers/{uid}/... objects carry resource.owner, as in the flyer demo.
  --set 'storage.ownerFolders={flyers}')

mkdir -p "$OUT"
FROM_SHA=$(git -C "$ROOT" rev-parse --verify "$FROM^{commit}")
TO_SHA=$(git -C "$ROOT" rev-parse HEAD)
echo "upgrade ${FROM} (${FROM_SHA:0:12}) -> ${TO_SHA:0:12}"
[ "$FROM_SHA" != "$TO_SHA" ] || echo "note: FROM is this commit, so this only checks a restart"
FROM_DIR=$OUT/from
git -C "$ROOT" worktree remove --force "$FROM_DIR" 2>/dev/null || rm -rf "$FROM_DIR"
git -C "$ROOT" worktree add --detach "$FROM_DIR" "$FROM_SHA" >/dev/null

# build SRC TAG: the services of the tree at SRC as flyerbase-e2e/<svc>:TAG.
build() {
  local src=$1 tag=$2 bin=$OUT/bin-$2 imgs=()
  mkdir -p "$bin"
  cp "$src/hack/e2e/Dockerfile" "$bin/Dockerfile"
  for svc in "${SERVICES[@]}"; do
    [ -d "$src/cmd/$svc" ] || { echo "skip $svc: not in this tree"; continue; }
    (cd "$src" && CGO_ENABLED=0 GOOS=linux go build -trimpath -o "$bin/$svc" "./cmd/$svc")
    docker build -q --build-arg CMD="$svc" -t "flyerbase-e2e/$svc:$tag" "$bin" >/dev/null
    imgs+=("flyerbase-e2e/$svc:$tag")
  done
  kind load docker-image --name "$CLUSTER" "${imgs[@]}" >/dev/null
}

# install SRC TAG: helm upgrade --install with the chart and e2e values of SRC.
install() {
  local src=$1 tag=$2
  kubectl -n $NS create configmap e2e-rules --from-file="$src/examples/flyer-triage/rules" \
    --dry-run=client -o yaml | kubectl apply -f - >/dev/null
  helm upgrade --install $RELEASE "$src/deploy/charts/flyerbase-env" -n $NS \
    -f "$src/hack/e2e/values.yaml" --set images.tag="$tag" \
    --set auth.keysSecret=upgrade-keys "${OFF[@]}" --wait --timeout 10m
}

# operator_ready waits until the CloudNativePG webhook answers. Loading a
# second set of images into four nodes can keep the API server busy for long
# enough that the operators lose their leader leases and restart, and helm
# fails at once when the webhook refuses its connection. A server-side dry
# run goes through the webhook and changes nothing.
operator_ready() {
  local err
  for _ in $(seq 1 60); do
    err=$(kubectl -n $NS annotate cluster.postgresql.cnpg.io --all --overwrite \
      flyerbase.dev/webhook-probe="$(date +%s)" --dry-run=server 2>&1 >/dev/null) && return
    sleep 2
  done
  fail "the CloudNativePG webhook did not answer within 2 minutes: $err"
}

PIDS=()
forward() { kubectl -n "$1" port-forward "svc/$2" "$3:$4" >/dev/null & PIDS+=($!); }
forwards() {
  forward $NS flyerbase-auth 18080 8080
  forward $NS flyerbase-data 18081 8080
  forward $NS flyerbase-realtime 18082 8080
  forward $NS flyerbase-storage 18083 8080
  forward storage seaweedfs-s3 18333 8333
  for p in 18080 18081 18082 18083; do
    for _ in $(seq 1 30); do curl -s -o /dev/null "http://127.0.0.1:$p/healthz" && break; sleep 1; done
  done
}
unforward() { [ ${#PIDS[@]} -eq 0 ] || kill "${PIDS[@]}" 2>/dev/null || true; PIDS=(); sleep 1; }
trap 'unforward; git -C "$ROOT" worktree remove --force "$FROM_DIR" 2>/dev/null || true' EXIT

AUTH=http://127.0.0.1:18080
DATA=http://127.0.0.1:18081
RT=http://127.0.0.1:18082
STORAGE=http://127.0.0.1:18083
# json ARGS...: curl with a JSON body; on an HTTP error, print the response.
json() {
  local out code
  out=$(curl -sS -w '\n%{http_code}' "$@" -H 'Content-Type: application/json') || return 1
  code=${out##*$'\n'}
  out=${out%$'\n'*}
  if [ "$code" -ge 400 ]; then echo "HTTP $code from ${*: -3}: $out" >&2; return 1; fi
  printf '%s\n' "$out"
}
query() {
  json -X POST $DATA/v1/query -H "Authorization: Bearer $1" \
    -d "{\"collection\": \"events\", \"where\": [{\"field\": \"owner\", \"op\": \"==\", \"value\": \"$2\"}], \"limit\": 100}" |
    jq -S '[.documents[] | {path, version, data}] | sort_by(.path)'
}

log "build $FROM"
build "$FROM_DIR" from

log "install $FROM"
kubectl create namespace $NS --dry-run=client -o yaml | kubectl apply -f - >/dev/null
kubectl label namespace $NS flyerbase.dev/project=demo flyerbase.dev/env=dev --overwrite >/dev/null
kubectl -n $NS create secret generic e2e-s3 \
  --from-literal=S3_ACCESS_KEY_ID=fbtest --from-literal=S3_SECRET_ACCESS_KEY=fbtestsecret \
  --dry-run=client -o yaml | kubectl apply -f - >/dev/null
# A real signing key, as production has: tokens issued before the upgrade
# must still verify after it.
[ -f "$OUT/signing.pem" ] || openssl ecparam -name prime256v1 -genkey -noout -out "$OUT/signing.pem"
kubectl -n $NS create secret generic upgrade-keys --from-file=key.pem="$OUT/signing.pem" \
  --dry-run=client -o yaml | kubectl apply -f - >/dev/null
install "$FROM_DIR" from
forwards

log "write known data on $FROM"
SIGNIN=$(curl -fsS -X POST $AUTH/v1/accounts:signInAnonymously)
TOKEN=$(jq -r .access_token <<<"$SIGNIN")
REFRESH=$(jq -r .refresh_token <<<"$SIGNIN")
[ -n "$TOKEN" ] && [ "$TOKEN" != null ] || fail "no token: $SIGNIN"
PAYLOAD=$(cut -d. -f2 <<<"$TOKEN" | tr '_-' '/+')
while [ $((${#PAYLOAD} % 4)) -ne 0 ]; do PAYLOAD+="="; done
UID_=$(base64 -d <<<"$PAYLOAD" | jq -r .sub)
echo "signed in as $UID_"

# Services may still be settling right after the install: retry the first
# write for a while, then every write must succeed.
event() { printf '{"owner": "%s", "status": "pending", "title": "Upgrade %s", "venue": "Hall %s", "description": "Seats %s"}' "$UID_" "$1" "$1" "$1"; }
for _ in $(seq 1 30); do
  json -X POST "$DATA/v1/documents/events/up-1" -H "Authorization: Bearer $TOKEN" -d "$(event 1)" >/dev/null && break
  sleep 2
done
N=25
for i in $(seq 2 $N); do
  json -X POST "$DATA/v1/documents/events/up-$i" -H "Authorization: Bearer $TOKEN" -d "$(event "$i")" >/dev/null
done
# An update and a delete, so the history is more than inserts.
# The update's own result carries the version it wrote. A read right after
# it may still see the document from before the update.
LAST=$(json -X PATCH "$DATA/v1/documents/events/up-3?updateMask=title" -H "Authorization: Bearer $TOKEN" \
  -d '{"title": "Upgrade 3, renamed"}' | jq -r .version)
[ -n "$LAST" ] && [ "$LAST" != null ] || fail "the update of events/up-3 returned no version"
json -X DELETE "$DATA/v1/documents/events/up-5" -H "Authorization: Bearer $TOKEN" >/dev/null
# Wait until the projection has every write, then take the snapshot.
for _ in $(seq 1 60); do
  BEFORE=$(query "$TOKEN" "$UID_")
  [ "$(jq length <<<"$BEFORE")" = $((N - 1)) ] && jq -e '.[] | select(.path == "events/up-3") | .data.title == "Upgrade 3, renamed"' <<<"$BEFORE" >/dev/null && break
  sleep 1
done
[ "$(jq length <<<"$BEFORE")" = $((N - 1)) ] || fail "before the upgrade the query returned $(jq length <<<"$BEFORE") documents, want $((N - 1))"
echo "$BEFORE" >"$OUT/before.json"

head -c 65536 /dev/urandom >"$OUT/object.png"
SUM=$(sha256sum "$OUT/object.png" | cut -d' ' -f1)
curl -fsS -X PUT "$STORAGE/v1/buckets/e2e/objects/flyers/$UID_/upgrade.png" -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: image/png' --data-binary "@$OUT/object.png" >/dev/null || fail "storage upload refused"
echo "wrote $((N - 1)) documents (one updated, one deleted) and a 64 KiB object"
unforward

log "build this checkout"
build "$ROOT" to

operator_ready
log "upgrade to ${TO_SHA:0:12}"
install "$ROOT" to
# Every deployment must run the new images, not just report ready.
for d in $(kubectl -n $NS get deploy -o name); do kubectl -n $NS rollout status "$d" --timeout=5m >/dev/null; done
# The old pods go on for a while after the new ones are ready, to finish what
# they have begun.
for _ in $(seq 1 60); do
  OLD=$(kubectl -n $NS get pods --field-selector=status.phase=Running \
    -o jsonpath='{range .items[*]}{range .spec.containers[*]}{.image}{"\n"}{end}{end}' | grep -c ':from$' || true)
  [ "$OLD" = 0 ] && break
  sleep 1
done
[ "$OLD" = 0 ] || { kubectl -n $NS get pods -o wide; fail "$OLD containers still run the old images"; }
forwards

log "check the data survived"
# The token minted before the upgrade still works.
for _ in $(seq 1 30); do AFTER=$(query "$TOKEN" "$UID_") && break; sleep 2; done
echo "$AFTER" >"$OUT/after.json"
if ! diff -u "$OUT/before.json" "$OUT/after.json"; then fail "documents changed across the upgrade (diff above)"; fi
echo "all $((N - 1)) documents match"
GONE=$(curl -s -o /dev/null -w '%{http_code}' "$DATA/v1/documents/events/up-5" -H "Authorization: Bearer $TOKEN")
[ "$GONE" = 404 ] || fail "deleted document came back: HTTP $GONE"
V=$(curl -fsS "$DATA/v1/documents/events/up-3?minVersion=$LAST" -H "Authorization: Bearer $TOKEN" | jq -r .version)
[ "$V" = "$LAST" ] || fail "version of events/up-3 went from $LAST to $V"

# Downloads are a redirect to a signed S3 URL for the in-cluster host; keep
# that Host (it is signed) and connect through the port-forward instead.
URL=$(curl -fsS "$STORAGE/v1/buckets/e2e/objects/flyers/$UID_/upgrade.png?alt=url" -H "Authorization: Bearer $TOKEN" | jq -r .url)
HOSTPORT=$(sed -E 's#^https?://([^/]+)/.*#\1#' <<<"$URL")
curl -fsS --connect-to "$HOSTPORT:127.0.0.1:18333" "$URL" -o "$OUT/object-after.png" || fail "download of the stored object failed"
[ "$(sha256sum "$OUT/object-after.png" | cut -d' ' -f1)" = "$SUM" ] || fail "stored object changed across the upgrade"
echo "object matches"

# The refresh token from before the upgrade still mints a token.
NEW=$(curl -fsS $AUTH/v1/token -d grant_type=refresh_token --data-urlencode refresh_token="$REFRESH" | jq -r .access_token)
[ -n "$NEW" ] && [ "$NEW" != null ] || fail "refresh token from before the upgrade was refused"

log "new writes work"
json -X POST "$DATA/v1/documents/events/up-new" -H "Authorization: Bearer $NEW" \
  -d "{\"owner\": \"$UID_\", \"status\": \"pending\", \"title\": \"After the upgrade\"}" >/dev/null
json -X PATCH "$DATA/v1/documents/events/up-1?updateMask=title" -H "Authorization: Bearer $NEW" \
  -d '{"title": "Upgrade 1, after"}' >/dev/null
for _ in $(seq 1 60); do
  [ "$(query "$NEW" "$UID_" | jq length)" = "$N" ] && break
  sleep 1
done
[ "$(query "$NEW" "$UID_" | jq length)" = "$N" ] || fail "new write never showed up in queries"
# A realtime listener gets the current state of an old document.
SNAP=$(timeout 10 curl -sSN "$RT/v1/listen?doc=events/up-2" -H "Authorization: Bearer $NEW" 2>/dev/null | grep -m1 -A1 '^event: snapshot' || true)
grep -q '"Upgrade 2"' <<<"$SNAP" || fail "realtime snapshot of events/up-2 after the upgrade: ${SNAP:-nothing}"
echo "upgrade from ${FROM} kept every write and takes new ones"

# The upgrade above stopped the old version's pods. This stops the new
# version's, all at once, which must finish what they have begun (#587).
log "no request fails while every service restarts"
(cd "$ROOT" && CGO_ENABLED=0 GOOS=linux go build -trimpath -o "$OUT/bin-to/rollprobe" ./hack/rollprobe)
docker build -q --build-arg CMD=rollprobe -t flyerbase-e2e/rollprobe:to "$OUT/bin-to" >/dev/null
kind load docker-image --name "$CLUSTER" flyerbase-e2e/rollprobe:to >/dev/null
kubectl -n $NS delete pod rollprobe --ignore-not-found >/dev/null
kubectl -n $NS run rollprobe --restart=Never --image=flyerbase-e2e/rollprobe:to --image-pull-policy=Never \
  --env=TOKEN="$NEW" -- -uid="$UID_" -doc=events/up-2 -object="e2e/objects/flyers/$UID_/upgrade.png" >/dev/null
kubectl -n $NS wait --for=condition=Ready pod/rollprobe --timeout=2m >/dev/null
kubectl -n $NS logs -f rollprobe >"$OUT/rollprobe.log" & PIDS+=($!)
sleep 5
kubectl -n $NS rollout restart deploy >/dev/null
for d in $(kubectl -n $NS get deploy -o name); do kubectl -n $NS rollout status "$d" --timeout=5m >/dev/null; done
# The old pods go on for a while after the new ones are ready.
sleep 25
kubectl -n $NS delete pod rollprobe >/dev/null # it reports when it is told to stop
for _ in $(seq 1 20); do grep -q '^result:' "$OUT/rollprobe.log" && break; sleep 1; done
cat "$OUT/rollprobe.log"
grep -qx 'result: 0 failed' "$OUT/rollprobe.log" || fail "requests failed while the services restarted (above)"
