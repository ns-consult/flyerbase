#!/usr/bin/env bash
# Lose a zone while writing (docs/operations.md#a-lost-zone). The local cluster's
# three workers stand for three zones. The drill installs the profile for zones, kills
# the worker that has Postgres' primary, and one NATS server with it, and checks that
#   - writes work again within WRITES seconds and reads within READS, with nobody doing
#     anything;
#   - every write that was acknowledged reads back, before and after the zone returns;
#   - NATS and Postgres are whole again once it has.
#
# Usage: make dev-up && make upgrade && make drills && make zone-drill
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
export KUBECONFIG=${KUBECONFIG:-$ROOT/.dev/kubeconfig}
export PATH=$ROOT/.dev/bin:$PATH
NS=${NS:-fb-demo-dev}
RELEASE=${RELEASE:-demo-dev}
PG=$RELEASE-pg
WRITES=${WRITES:-120}
READS=${READS:-240}
# shellcheck source=../deploy/dev/versions.env
source "$ROOT/deploy/dev/versions.env"
VICTIM=
log() { printf '\n== %s\n' "$*"; }
fail() {
  printf 'FAIL: %s\n' "$*" >&2
  kubectl get nodes -L topology.kubernetes.io/zone >&2 || true
  kubectl -n $NS get pods,cluster.postgresql.cnpg.io -o wide >&2 || true
  kubectl -n nats get pods -o wide >&2 || true
  kubectl -n cnpg-system get pods -o wide >&2 || true
  kubectl -n $NS logs -l app.kubernetes.io/name=flyerbase-data --tail=40 --prefix >&2 || true
  exit 1
}
FORWARDS=()
cleanup() {
  [ ${#FORWARDS[@]} -eq 0 ] || kill "${FORWARDS[@]}" 2>/dev/null || true
  [ -z "$VICTIM" ] || docker start "$VICTIM" >/dev/null 2>&1 || true
}
trap cleanup EXIT

# pods NAMESPACE SELECTOR: name and node of each pod that is ready.
pods() {
  kubectl -n "$1" get pods -l "$2" -o json |
    jq -r '.items[]|select(any(.status.conditions[]?;.type=="Ready" and .status=="True"))|"\(.metadata.name) \(.spec.nodeName)"'
}
# whole: NATS and Postgres have all of their servers.
whole() {
  for _ in $(seq 1 180); do
    [ "$(pods nats app.kubernetes.io/component=nats | wc -l)" = 3 ] &&
      [ "$(kubectl -n $NS get cluster.postgresql.cnpg.io/$PG -o jsonpath='{.status.readyInstances}')" = 2 ] && return
    sleep 2
  done
  fail "NATS or Postgres isn't whole after 6 minutes"
}

log "the profile for three zones"
[ "$(kubectl get nodes -l topology.kubernetes.io/zone -o json | jq '[.items[].metadata.labels["topology.kubernetes.io/zone"]]|unique|length')" -ge 3 ] ||
  fail "the nodes have no three zones: make dev-up labels those of a new cluster"
helm upgrade cnpg cloudnative-pg --repo https://cloudnative-pg.github.io/charts --version "$CNPG_CHART_VERSION" \
  -n cnpg-system --reuse-values -f "$ROOT/deploy/zones/cnpg-values.yaml" --wait --timeout 5m >/dev/null
helm upgrade barman-cloud plugin-barman-cloud --repo https://cloudnative-pg.github.io/charts --version "$BARMAN_CLOUD_CHART_VERSION" \
  -n cnpg-system --reuse-values -f "$ROOT/deploy/zones/barman-values.yaml" --wait --timeout 5m >/dev/null
"$ROOT/hack/operator-ready.sh" $NS
helm upgrade $RELEASE "$ROOT/deploy/charts/flyerbase-env" -n $NS --reuse-values \
  -f "$ROOT/deploy/charts/flyerbase-env/values-zones.yaml" --wait --timeout 10m >/dev/null
for d in $(kubectl -n $NS get deploy -o name); do kubectl -n $NS rollout status "$d" --timeout=5m >/dev/null; done
whole
# Pods of the old revision may still be stopping.
apart() { # apart NAMESPACE SELECTOR COUNT
  local got
  for _ in $(seq 1 60); do
    got=$(pods "$1" "$2")
    [ "$(wc -l <<<"$got")" = "$3" ] && break
    sleep 2
  done
  [ "$(wc -l <<<"$got")" = "$3" ] && [ "$(awk '{print $2}' <<<"$got" | sort -u | wc -l)" = "$3" ] || fail "$2 isn't in $3 zones: $got"
}
apart nats app.kubernetes.io/component=nats 3
apart $NS "cnpg.io/cluster=$PG" 2
apart cnpg-system app.kubernetes.io/name=cloudnative-pg 2
for s in auth data rules realtime dispatcher config storage; do apart $NS "app.kubernetes.io/name=flyerbase-$s" 2; done
echo "no two copies are in one zone"

log "a zone lost"
PRIMARY=$(kubectl -n $NS get cluster.postgresql.cnpg.io/$PG -o jsonpath='{.status.currentPrimary}')
VICTIM_NODE=$(kubectl -n $NS get pod "$PRIMARY" -o jsonpath='{.spec.nodeName}')
# Requests come in at a pod that stays. What it needs is looked up in the cluster, as ever.
forward() { # forward SERVICE PORT
  local pod
  pod=$(pods $NS "app.kubernetes.io/name=flyerbase-$1" | awk -v v="$VICTIM_NODE" '$2 != v {print $1; exit}')
  [ -n "$pod" ] || fail "no copy of $1 outside of $VICTIM_NODE"
  kubectl -n $NS port-forward "pod/$pod" "$2:8080" >/dev/null 2>&1 &
  FORWARDS+=($!)
  for _ in $(seq 1 30); do curl -s -o /dev/null "http://127.0.0.1:$2/healthz" && return; sleep 1; done
  fail "$1 doesn't answer"
}
forward auth 18190
forward data 18191
DATA=http://127.0.0.1:18191
SIGNIN=$(curl -fsS -X POST http://127.0.0.1:18190/v1/accounts:signInAnonymously)
TOKEN=$(jq -r .access_token <<<"$SIGNIN")
UID_=$(jq -r .uid <<<"$SIGNIN")
ACKED=() # id=version of every acknowledged write
ack() {
  local v
  v=$(curl -fsS -m 5 -X POST "$DATA/v1/documents/events/zone-$1" -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
    -d "{\"owner\": \"$UID_\", \"status\": \"pending\", \"title\": \"$1\", \"venue\": \"Drill hall\", \"description\": \"Drill\"}" 2>/dev/null |
    jq -r '.version // empty' 2>/dev/null) || return 1
  [ -n "$v" ] && ACKED+=("$1=$v")
}
# read_back: every acknowledged write is there at its version or later.
read_back() {
  local missing=0 kv id got
  for kv in "${ACKED[@]}"; do
    id=${kv%%=*} got=
    for _ in $(seq 1 30); do
      got=$(curl -sS -m 10 "$DATA/v1/documents/events/zone-$id?minVersion=${kv#*=}" -H "Authorization: Bearer $TOKEN" 2>/dev/null | jq -r '.data.title // empty' 2>/dev/null || true)
      [ "$got" = "$id" ] && break
      sleep 1
    done
    [ "$got" = "$id" ] || { echo "lost: events/zone-$id (version ${kv#*=})" >&2; missing=$((missing + 1)); }
  done
  [ $missing = 0 ] || fail "$missing of ${#ACKED[@]} acknowledged writes are gone"
  echo "all ${#ACKED[@]} acknowledged writes read back"
}
# The plugin for backups has a single copy, which the operator asks about each database
# that uses it. The worst case is that it is lost as well.
OTHERS=$(kubectl get nodes -o name | grep -v "/$VICTIM_NODE\$")
# shellcheck disable=SC2086 # one word for each node
kubectl cordon $OTHERS >/dev/null
kubectl -n cnpg-system delete pod -l app.kubernetes.io/name=plugin-barman-cloud --wait=true >/dev/null
kubectl -n cnpg-system wait --for=condition=Available deploy -l app.kubernetes.io/name=plugin-barman-cloud --timeout=3m >/dev/null || fail "the backup plugin didn't start on $VICTIM_NODE"
# shellcheck disable=SC2086
kubectl uncordon $OTHERS >/dev/null
for i in $(seq 1 10); do ack "before-$i" || fail "writes fail before anything is lost"; done
echo "killing $VICTIM_NODE, with $PRIMARY and $(pods nats app.kubernetes.io/component=nats | awk -v v="$VICTIM_NODE" '$2 == v {print $1}')"
VICTIM=$VICTIM_NODE
docker kill "$VICTIM" >/dev/null
SECONDS=0
n=0 failed=0 row=0 since=0 last=0
# Until 15 in a row are acknowledged. A pod that still waits for something that is gone
# fails now and then, so one that works says little.
while [ $row -lt 15 ] && [ $SECONDS -lt 400 ]; do
  n=$((n + 1))
  if ack "during-$n"; then
    [ $row -gt 0 ] || since=$SECONDS
    row=$((row + 1))
  else
    failed=$((failed + 1)) row=0 last=$SECONDS
    echo "  ${last}s: write $n was not acknowledged"
  fi
  sleep 1
done
[ $row -ge 15 ] || fail "no 15 writes in a row within 400 seconds of the loss"
echo "$failed of $n writes were not acknowledged. Since second $since all were"
[ "$since" -le "$WRITES" ] || fail "writes took $since seconds to come back, and the docs say $WRITES"
# Reads wait for Postgres' new primary, and then for what was written meanwhile.
LATEST=${ACKED[-1]}
until [ "$(kubectl -n $NS get cluster.postgresql.cnpg.io/$PG -o jsonpath='{.status.currentPrimary}')" != "$PRIMARY" ]; do
  [ $SECONDS -lt 400 ] || fail "$PRIMARY is still the primary after 400 seconds"
  sleep 1
done
echo "the standby is the primary after $SECONDS seconds"
until curl -fsS -o /dev/null -m 5 "$DATA/v1/documents/events/zone-${LATEST%%=*}?minVersion=${LATEST#*=}" -H "Authorization: Bearer $TOKEN" 2>/dev/null; do
  [ $SECONDS -lt 400 ] || fail "the latest write can't be read 400 seconds after the loss"
  sleep 1
done
reads=$SECONDS
echo "the latest write reads back after $reads seconds"
[ "$reads" -le "$READS" ] || fail "reads took $reads seconds to come back, and the docs say $READS"
read_back

log "the zone is back"
docker start "$VICTIM" >/dev/null
VICTIM=
kubectl wait --for=condition=Ready "node/$VICTIM_NODE" --timeout=5m >/dev/null || fail "the node didn't come back"
whole
ack after || fail "writes fail with the zone back"
read_back
echo "PASS: with a zone gone, writes were back after $since seconds, reads after $reads, and all ${#ACKED[@]} acknowledged ones are kept"
