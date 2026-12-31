#!/usr/bin/env bash
# Raise what an environment stands on while it is in use (docs/versions.md): NATS by a
# minor release, Postgres by a major one, and then a new database password. A program
# in the cluster writes, reads and queries all the while (hack/rollprobe -raise). It
# says for how long clients got no answer, and reads every acknowledged write back.
#
# On top of a cluster and an env with the versions before ours:
# Usage: OLD_COMPONENTS=1 make dev-up && OLD_COMPONENTS=1 make upgrade && make raise
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
export KUBECONFIG=${KUBECONFIG:-$ROOT/.dev/kubeconfig}
export PATH=$ROOT/.dev/bin:$PATH
NS=${NS:-fb-demo-dev}
RELEASE=${RELEASE:-demo-dev}
PG=$RELEASE-pg
# How long, at most, clients may get no answer, in seconds. Reads and queries need the
# database, which is down while a major version is raised. Writes need only NATS.
SHORT=${SHORT:-30}
DATABASE=${DATABASE:-240}
# shellcheck source=../deploy/dev/versions.env
source "$ROOT/deploy/dev/versions.env"
log() { printf '\n== %s\n' "$*"; }
PIDS=()
trap '[ ${#PIDS[@]} -eq 0 ] || kill "${PIDS[@]}" 2>/dev/null || true' EXIT
fail() {
  printf 'FAIL: %s\n' "$*" >&2
  kubectl -n $NS get pods,cluster.postgresql.cnpg.io -o wide >&2 || true
  kubectl -n nats get pods -o wide >&2 || true
  kubectl -n $NS logs -l cnpg.io/cluster=$PG -c postgres --tail=15 --prefix >&2 || true
  kubectl -n $NS logs -l app.kubernetes.io/name=flyerbase-data --tail=40 --prefix >&2 || true
  exit 1
}

# start PART: a program in the cluster begins to write, as a new user.
start() {
  local signin
  PROBE=raise-$1 OUT=$ROOT/.dev/upgrade/raise-$1.log
  signin=$(curl -fsS -X POST http://127.0.0.1:18090/v1/accounts:signInAnonymously) || fail "no sign-in"
  kubectl -n $NS delete pod "$PROBE" --ignore-not-found >/dev/null
  kubectl -n $NS run "$PROBE" --restart=Never --image=flyerbase-e2e/rollprobe:to --image-pull-policy=Never \
    --env=TOKEN="$(jq -r .access_token <<<"$signin")" -- -raise -uid="$(jq -r .uid <<<"$signin")" >/dev/null
  kubectl -n $NS wait --for=condition=Ready "pod/$PROBE" --timeout=2m >/dev/null
  kubectl -n $NS logs -f "$PROBE" >"$OUT" & PIDS+=($!)
  for _ in $(seq 1 60); do grep -q '^started' "$OUT" && break; sleep 1; done
  grep -q '^started' "$OUT" || { cat "$OUT"; fail "the program that writes didn't start"; }
  sleep 5
  SECONDS=0
}
# finish READS: it stops, and reads back what it wrote. READS is the limit for reads and queries.
finish() {
  local limit loop gap
  echo "took ${SECONDS}s"
  sleep 10
  # It is told to stop, and has the time to read everything back.
  kubectl -n $NS delete pod "$PROBE" --grace-period=240 >/dev/null
  for _ in $(seq 1 20); do grep -q '^result:' "$OUT" && break; sleep 1; done
  cat "$OUT"
  grep -q '^result: 0 lost of [1-9]' "$OUT" || fail "acknowledged writes are lost, or there were none (above)"
  for loop in write read query; do
    limit=$1
    [ $loop != write ] || limit=$SHORT
    gap=$(sed -nE "s/^$loop: .*longest without an answer ([0-9a-z.]+).*/\1/p" "$OUT")
    # Go writes 1m2.5s and 320ms.
    awk -v g="$gap" -v l="$limit" 'BEGIN {
      if (g ~ /ms$/) exit 0
      m = 0; if (split(g, p, "m") == 2) { m = p[1]; g = p[2] }
      sub(/s$/, "", g); exit !(g != "" && m * 60 + g <= l) }' || fail "$loop had no answer for $gap, more than ${limit}s"
  done
}
sql() { kubectl -n $NS exec "$(kubectl -n $NS get cluster.postgresql.cnpg.io/$PG -o jsonpath='{.status.currentPrimary}')" -c postgres -- psql -qtAX -v ON_ERROR_STOP=1 flyerbase -c "$1"; }

kubectl -n $NS port-forward svc/flyerbase-auth 18090:8080 >/dev/null 2>&1 & PIDS+=($!)
for _ in $(seq 1 30); do curl -s -o /dev/null http://127.0.0.1:18090/healthz && break; sleep 1; done

nats_image() { kubectl -n nats get statefulset nats -o jsonpath='{.spec.template.spec.containers[?(@.name=="nats")].image}'; }
log "NATS $(nats_image) to $NATS_CHART_VERSION"
[[ $(nats_image) == *:$NATS_CHART_VERSION_BEFORE-* ]] || fail "NATS isn't $NATS_CHART_VERSION_BEFORE: run make dev-up with OLD_COMPONENTS=1 on a new cluster"
start nats
# With --reuse-values, helm would also keep the old chart's own default for the image.
helm upgrade nats nats --repo https://nats-io.github.io/k8s/helm/charts/ --version "$NATS_CHART_VERSION" \
  -n nats --reset-then-reuse-values --wait --timeout 10m >/dev/null
kubectl -n nats rollout status statefulset nats --timeout=10m >/dev/null
[[ $(nats_image) == *:$NATS_CHART_VERSION-* ]] || fail "NATS is $(nats_image)"
finish "$SHORT"

MAJOR=${POSTGRES_IMAGE##*:} MAJOR=${MAJOR%%.*}
log "Postgres $(sql 'SHOW server_version') to $MAJOR"
[[ $(sql 'SHOW server_version') != "$MAJOR"* ]] || fail "Postgres is $MAJOR already: run make upgrade with OLD_COMPONENTS=1"
start postgres
"$ROOT/hack/operator-ready.sh" $NS
helm upgrade $RELEASE "$ROOT/deploy/charts/flyerbase-env" -n $NS --reuse-values --set "postgres.imageName=$POSTGRES_IMAGE" \
  --wait --timeout 10m >/dev/null
for _ in $(seq 1 180); do
  [[ $(sql 'SHOW server_version' 2>/dev/null) == "$MAJOR"* ]] && break
  sleep 2
done
[[ $(sql 'SHOW server_version') == "$MAJOR"* ]] || fail "Postgres isn't $MAJOR after 6 minutes"
kubectl -n $NS wait --for=condition=Ready cluster.postgresql.cnpg.io/$PG --timeout=5m >/dev/null
sql ANALYZE
finish "$DATABASE"

log "a new database password"
password() { kubectl -n $NS get secret $PG-app -o jsonpath='{.data.password}' 2>/dev/null; }
OLD=$(password)
start password
kubectl -n $NS delete secret $PG-app >/dev/null
for _ in $(seq 1 60); do [ -n "$(password)" ] && break; sleep 1; done
[ -n "$(password)" ] && [ "$(password)" != "$OLD" ] || fail "the operator made no new password"
kubectl -n $NS rollout restart deploy >/dev/null
for d in $(kubectl -n $NS get deploy -o name); do kubectl -n $NS rollout status "$d" --timeout=5m >/dev/null; done
# login PASSWORD: whether Postgres takes it, over the network as the services do.
login() {
  kubectl -n $NS exec "$(kubectl -n $NS get cluster.postgresql.cnpg.io/$PG -o jsonpath='{.status.currentPrimary}')" -c postgres -- \
    env PGPASSWORD="$(base64 -d <<<"$1")" psql -qtAX -h $PG-rw -U flyerbase flyerbase -c 'SELECT 1' >/dev/null 2>&1
}
login "$(password)" || fail "Postgres doesn't take the new password"
if login "$OLD"; then fail "Postgres still takes the old password"; fi
finish "$SHORT"

echo "PASS: NATS and Postgres raised and the password changed, and no acknowledged write lost"
