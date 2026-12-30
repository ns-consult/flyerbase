#!/usr/bin/env bash
# Operations drills (docs/operations.md): run the runbooks against a live
# install and check that no acknowledged write is lost.
#
#   1. A lost NATS node: delete each NATS pod in turn while writing.
#   2. A lost app pod: delete the Data API pod.
#   3. Postgres lost: delete the database cluster and its volume, let Helm
#      re-create it, and check the projection is rebuilt from the commit log.
#   4. A failed upgrade: upgrade to an image that doesn't exist, then roll
#      back with helm rollback.
#   5. Every NATS volume lost: delete all NATS pods and volumes, write the
#      commit log back from its archive, and check that every write is there
#      at its version. Write the other streams back from their copies, and
#      check an account with a role, a disabled account, flags, a hosting
#      release, a schedule and tasks.
#   6. Postgres restored from its backup: take a real base backup, lose the
#      database, and start it again from the backup, its WAL and the log.
#
# On top of `make dev-up` and `make upgrade`, which leaves the demo-dev env
# installed in fb-demo-dev with three NATS replicas and the archive on.
#
# Usage: make dev-up && make upgrade && make drills
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
export KUBECONFIG=${KUBECONFIG:-$ROOT/.dev/kubeconfig}
export PATH=$ROOT/.dev/bin:$PATH
NS=${NS:-fb-demo-dev}
RELEASE=${RELEASE:-demo-dev}
PG=$RELEASE-pg
log() { printf '\n== %s\n' "$*"; }
fail() {
  printf 'FAIL: %s\n' "$*" >&2
  kubectl -n $NS get pods,cluster.postgresql.cnpg.io -o wide >&2 || true
  kubectl -n nats get pods -o wide >&2 || true
  exit 1
}

PIDS=()
forwards() {
  kubectl -n $NS port-forward svc/flyerbase-auth 18090:8080 >/dev/null 2>&1 & PIDS+=($!)
  kubectl -n $NS port-forward svc/flyerbase-data 18091:8080 >/dev/null 2>&1 & PIDS+=($!)
  for p in 18090 18091; do
    for _ in $(seq 1 30); do curl -s -o /dev/null "http://127.0.0.1:$p/healthz" && break; sleep 1; done
  done
}
# restore_forwards: what flyerbase log restore and state restore need.
restore_forwards() {
  kubectl -n nats port-forward svc/nats 14222:4222 >/dev/null 2>&1 & PIDS+=($!)
  kubectl -n storage port-forward svc/seaweedfs-s3 18333:8333 >/dev/null 2>&1 & PIDS+=($!)
  for p in 14222 18333; do
    for _ in $(seq 1 30); do (exec 3<>"/dev/tcp/127.0.0.1/$p") 2>/dev/null && break; sleep 1; done
  done
}
unforward() { [ ${#PIDS[@]} -eq 0 ] || kill "${PIDS[@]}" 2>/dev/null || true; PIDS=(); sleep 1; }
reforward() { unforward; forwards; }
trap unforward EXIT
AUTH=http://127.0.0.1:18090
DATA=http://127.0.0.1:18091

# write ID: one write; prints its version, or nothing if it wasn't acknowledged.
# With -f, as the body of a 409 names a version too.
write() {
  curl -fsS -m 20 -X POST "$DATA/v1/documents/events/drill-$1" -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
    -d "{\"owner\": \"$UID_\", \"status\": \"pending\", \"title\": \"$1\", \"venue\": \"Drill hall\", \"description\": \"Drill\"}" 2>/dev/null |
    jq -r '.version // empty' 2>/dev/null || true
}
ACKED=()  # id=version of every acknowledged write
ack() { local v; v=$(write "$1"); if [ -n "$v" ]; then ACKED+=("$1=$v"); return 0; fi; return 1; }
# check_acked: every acknowledged write reads back at its version or later.
check_acked() {
  local missing=0 id v got
  for kv in "${ACKED[@]}"; do
    id=${kv%%=*} v=${kv#*=}
    got=""
    for _ in $(seq 1 30); do
      got=$(curl -sS -m 10 "$DATA/v1/documents/events/drill-$id?minVersion=$v" -H "Authorization: Bearer $TOKEN" 2>/dev/null | jq -r '.data.title // empty' 2>/dev/null || true)
      [ "$got" = "$id" ] && break
      sleep 1
    done
    [ "$got" = "$id" ] || { echo "lost: events/drill-$id (version $v)" >&2; missing=$((missing + 1)); }
  done
  [ $missing -eq 0 ] || fail "$missing of ${#ACKED[@]} acknowledged writes are gone"
  echo "all ${#ACKED[@]} acknowledged writes read back"
}
# count: this user's events the query sees (the projection, not the log).
count() {
  curl -sS -m 10 -X POST "$DATA/v1/query" -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
    -d "{\"collection\": \"events\", \"where\": [{\"field\": \"owner\", \"op\": \"==\", \"value\": \"$UID_\"}], \"limit\": 500}" 2>/dev/null |
    jq -r '.documents | length' 2>/dev/null || echo 0
}
# wait_ready waits for every rollout to finish, not only for the deployments to
# be Available: they are that from the start of a restart, on the old pods, and
# a port-forward opened then dies with its old pod.
wait_ready() {
  local d
  for d in $(kubectl -n $NS get deploy -o name); do
    kubectl -n $NS rollout status "$d" --timeout=5m >/dev/null
  done
  kubectl -n $NS wait --for=condition=Ready cluster.postgresql.cnpg.io/$PG --timeout=5m >/dev/null
}

kubectl -n $NS get deploy flyerbase-data >/dev/null 2>&1 || fail "no $RELEASE install in $NS: run make upgrade first"
forwards
SIGNIN=$(curl -fsS -X POST $AUTH/v1/accounts:signInAnonymously)
TOKEN=$(jq -r .access_token <<<"$SIGNIN")
UID_=$(jq -r .uid <<<"$SIGNIN")
[ -n "$TOKEN" ] && [ "$TOKEN" != null ] || fail "no token: $SIGNIN"
# A new anonymous user, so their events are exactly the drill's writes.
if ! ack warmup; then fail "the first write failed; is the env healthy?"; fi

# nats_uid N: the uid of pod nats-N, or nothing while there is none.
nats_uid() { kubectl -n nats get pod "nats-$1" -o jsonpath='{.metadata.uid}' 2>/dev/null || true; }

log "1. a lost NATS node"
for i in 0 1 2; do
  old=$(nats_uid "$i")
  kubectl -n nats delete pod "nats-$i" --wait=false >/dev/null
  failed=0
  for j in $(seq 1 15); do ack "nats$i-$j" || failed=$((failed + 1)); sleep 1; done
  echo "nats-$i deleted: $failed of 15 writes during the restart were not acknowledged"
  # The old pod can still be stopping, or be gone with no new one yet, which
  # kubectl wait takes for an error.
  for _ in $(seq 1 150); do
    new=$(nats_uid "$i")
    [ -n "$new" ] && [ "$new" != "$old" ] && break
    sleep 2
  done
  [ -n "$new" ] && [ "$new" != "$old" ] || fail "nats-$i was not replaced within 5 minutes"
  kubectl -n nats wait --for=condition=Ready "pod/nats-$i" --timeout=5m >/dev/null
done
ack after-nats || fail "writes fail with every NATS pod back"
check_acked

log "2. a lost app pod"
kubectl -n $NS delete pod -l app.kubernetes.io/name=flyerbase-data --wait=false >/dev/null
sleep 2
wait_ready
reforward
ack after-data-pod || fail "writes fail after the Data API pod came back"
check_acked

log "3. Postgres lost"
BEFORE=$(count)
echo "the projection has $BEFORE drill documents"
kubectl -n $NS delete cluster.postgresql.cnpg.io/$PG --wait=true >/dev/null
kubectl -n $NS delete pvc -l cnpg.io/cluster=$PG --wait=true >/dev/null 2>&1 || true
# Helm re-creates what it owns; the services restart to pick up the new
# database's credentials and rebuild the projection from the log.
helm upgrade $RELEASE "$ROOT/deploy/charts/flyerbase-env" -n $NS --reuse-values --wait --timeout 10m >/dev/null
kubectl -n $NS rollout restart deploy >/dev/null
wait_ready
reforward
AFTER=0
for _ in $(seq 1 120); do AFTER=$(count); [ "$AFTER" -ge "$BEFORE" ] && break; sleep 2; done
[ "$AFTER" -ge "$BEFORE" ] || fail "the rebuilt projection has $AFTER drill documents, want $BEFORE"
echo "the rebuilt projection has all $AFTER"
ack after-pg || fail "writes fail on the new database"
check_acked

log "4. a failed upgrade, rolled back"
GOOD=$(helm -n $NS history $RELEASE -o json | jq -r 'last.revision')
if helm upgrade $RELEASE "$ROOT/deploy/charts/flyerbase-env" -n $NS --reuse-values \
  --set images.tag=does-not-exist --wait --timeout 90s >/dev/null 2>&1; then
  fail "an upgrade to a missing image reported success"
fi
echo "the upgrade failed as it should; serving continues on the old pods"
ack during-failed-upgrade || fail "writes stopped while the bad upgrade was pending"
helm rollback $RELEASE "$GOOD" -n $NS --wait --timeout 5m >/dev/null
wait_ready
reforward
ack after-rollback || fail "writes fail after the rollback"
check_acked

log "5. every NATS volume lost"
CLI=$ROOT/.dev/bin/flyerbase
STATE=("$ROOT/.dev/bin/drillstate" -nats nats://127.0.0.1:14222 -project demo -env dev -replicas 3)
(cd "$ROOT" && go build -trimpath -o "$CLI" ./cmd/flyerbase && go build -trimpath -o "${STATE[0]}" ./hack/drillstate)
# A short wait for the copy, and a compacted log.
helm upgrade $RELEASE "$ROOT/deploy/charts/flyerbase-env" -n $NS --reuse-values --set archive.maxAge=5s --set archive.state.every=5s \
  --set archive.compaction.enabled=true --set archive.compaction.keep=10s --set archive.compaction.interval=5s --wait --timeout 5m >/dev/null
wait_ready
reforward
# patch ID TITLE VERSION: an update with If-Match; prints the HTTP status, then the version.
patch() {
  curl -sS -m 20 -w '\n%{http_code}' -X PATCH "$DATA/v1/documents/events/drill-$1?updateMask=venue" -H "Authorization: Bearer $TOKEN" \
    -H 'Content-Type: application/json' -H "If-Match: $3" -d "{\"venue\": \"$2\"}" | jq -rs '"\(.[1]) \(.[0].version // "")"'
}
ack updated || fail "writes fail before the loss"
V=${ACKED[-1]#*=}
for i in $(seq 1 20); do
  read -r code V < <(patch updated "Hall $i" "$V")
  [ "$code" = 200 ] || fail "update $i before the loss: HTTP $code"
done
ACKED[-1]="updated=$V"
export S3_ACCESS_KEY_ID=fbtest S3_SECRET_ACCESS_KEY=fbtestsecret
RESTORE=("$CLI" log restore -json -nats nats://127.0.0.1:14222 -project demo -env dev -replicas 3 -keep 1h
  -s3-endpoint http://127.0.0.1:18333 -s3-bucket e2e)
S3=(-s3-endpoint http://127.0.0.1:18333 -s3-bucket e2e)
export FLYERBASE_NATS_URL=nats://127.0.0.1:14222
restore_forwards

# What isn't a document: an account with a role, a disabled one, flags, a
# hosting release, a schedule and tasks.
EDITOR_=$(curl -fsS -X POST $AUTH/v1/accounts:signInAnonymously | jq -r .uid)
SIGNIN=$(curl -fsS -X POST $AUTH/v1/accounts:signInAnonymously)
BLOCKED=$(jq -r .uid <<<"$SIGNIN")
BLOCKED_TOKEN=$(jq -r .access_token <<<"$SIGNIN")
# blocked_read: the HTTP status of a read by the account that is to be disabled.
blocked_read() { curl -sS -m 10 -o /dev/null -w '%{http_code}' "$DATA/v1/documents/events/drill-warmup" -H "Authorization: Bearer $BLOCKED_TOKEN" || true; }
# refused_soon: it is refused as signed out within a minute.
refused_soon() {
  for _ in $(seq 1 30); do [ "$(blocked_read)" = 401 ] && return 0; sleep 2; done
  return 1
}
[ "$(blocked_read)" != 401 ] || fail "a new account's token is refused"
"$CLI" users roles "$EDITOR_" drill-editor >/dev/null
"$CLI" users disable "$BLOCKED" >/dev/null
refused_soon || fail "a disabled account's token still works after a minute"
echo '{"flags": {"drill": {"state": "ENABLED", "variants": {"on": true, "off": false}, "defaultVariant": "on"}}}' |
  "$CLI" config -replicas 3 publish drill - >/dev/null
SITE=$(mktemp -d)
echo "before the loss" >"$SITE/index.html"
"$CLI" hosting -replicas 3 "${S3[@]}" -channel drill deploy drill "$SITE" >/dev/null
"${STATE[@]}" put
# state_of: all of it, as the commands show it.
state_of() {
  "$CLI" users show "$EDITOR_" && "$CLI" users show "$BLOCKED" && "$CLI" config get drill && "$CLI" hosting channels drill
}
WAS=$(state_of) || fail "looking at accounts, flags and releases failed before the loss"
grep -q drill-editor <<<"$WAS" || fail "the role isn't there before the loss: $WAS"

# Wait until the archiver has copied all of it by itself.
LAST=$("${STATE[@]}" last)
for i in $(seq 1 60); do
  "$CLI" state list -json "${S3[@]}" 2>/dev/null | jq -e --argjson last "$LAST" \
    '(map({(.stream): .seen.last}) | add) as $have | $last | to_entries | all($have[.key] != null and $have[.key] >= .value)' >/dev/null && break
  [ "$i" -lt 60 ] || fail "the archiver didn't copy what is at $LAST: $("$CLI" state list "${S3[@]}" 2>&1)"
  sleep 2
done

COPIED=0
for _ in $(seq 1 60); do
  # Nothing is archived yet right after the archiver's first start.
  COPIED=$("${RESTORE[@]}" -dry-run 2>/dev/null | jq -r .lastArchived || true)
  COPIED=${COPIED:-0}
  [ "$COPIED" -ge "$V" ] && break
  sleep 2
done
[ "$COPIED" -ge "$V" ] || fail "the archive ends at $COPIED, want $V"
sleep 15 # a compaction
unforward

SECONDS=0
REPLICAS=$(kubectl -n $NS get deploy -o json | jq -r '.items[] | "\(.metadata.name) \(.spec.replicas)"')
kubectl -n $NS scale deploy --all --replicas=0 >/dev/null
kubectl -n $NS wait --for=delete pod -l app.kubernetes.io/name=flyerbase-data --timeout=3m >/dev/null 2>&1 || true
kubectl -n nats scale statefulset nats --replicas=0 >/dev/null
kubectl -n nats wait --for=delete pod/nats-0 pod/nats-1 pod/nats-2 --timeout=3m >/dev/null 2>&1 || true
kubectl -n nats delete pvc --all --wait=true --timeout=3m >/dev/null
kubectl -n nats scale statefulset nats --replicas=3 >/dev/null
kubectl -n nats rollout status statefulset nats --timeout=5m >/dev/null
echo "every NATS volume is gone and NATS is back, empty, after ${SECONDS}s"
restore_forwards
for try in $(seq 1 10); do
  DONE=$("${RESTORE[@]}") && break
  [ "$try" -lt 10 ] || fail "the restore failed"
  sleep 5 # JetStream may still be electing its leader
done
"$CLI" state restore -replicas 3 "${S3[@]}" || fail "the other streams were not restored"
echo "restored after ${SECONDS}s: $DONE"
# Before a service runs: the dispatcher takes out schedules it doesn't know.
"${STATE[@]}" check || fail "the schedule or the tasks are not back"
NOW=$(state_of) || fail "looking at accounts, flags and releases failed after the restore"
[ "$NOW" = "$WAS" ] || fail "accounts, flags or releases are not as they were: $(diff <(echo "$WAS") <(echo "$NOW"))"
while read -r d n; do kubectl -n $NS scale "deploy/$d" --replicas="$n" >/dev/null; done <<<"$REPLICAS"
wait_ready
PGURL=$(kubectl -n $NS get secret "$PG-app" -o json | jq -r '.data | "postgres://\(.username|@base64d):\(.password|@base64d|@uri)@127.0.0.1:15432/\(.dbname|@base64d)?sslmode=disable"')
# A port-forward doesn't outlive a connection that Postgres resets, so each
# try gets its own.
REBUILT=
for try in 1 2 3 4 5; do
  kubectl -n $NS port-forward "svc/$PG-rw" 15432:5432 >"$ROOT/.dev/pg-forward.log" 2>&1 & PGPID=$!
  for _ in $(seq 1 30); do grep -q 'Forwarding from' "$ROOT/.dev/pg-forward.log" && break; sleep 1; done
  "$CLI" projection -nats nats://127.0.0.1:14222 -pg "$PGURL" -project demo -env dev -timeout 2m rebuild -force && REBUILT=1
  kill $PGPID 2>/dev/null || true
  wait $PGPID 2>/dev/null || true
  [ -z "$REBUILT" ] || break
  echo "rebuild, try $try, failed; the port-forward said:"
  cat "$ROOT/.dev/pg-forward.log"
  sleep 5
done
[ -n "$REBUILT" ] || fail "the projection was not rebuilt"
forwards
check_acked
echo "every write is back after ${SECONDS}s"
refused_soon || fail "an account disabled before the loss can read after it"
echo "accounts, roles, flags, a hosting release, a schedule and tasks are back, and a disabled account is still refused"
read -r code NEW < <(patch updated "After the loss" "$V")
[ "$code" = 200 ] || fail "an update with If-Match on the restored version $V: HTTP $code"
[ "$NEW" -ge "$(jq -r .next <<<"$DONE")" ] || fail "the first new version is $NEW: $DONE"
code=$(curl -sS -m 20 -o /dev/null -w '%{http_code}' -X POST "$DATA/v1/documents/events/drill-updated" -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' -d "{\"owner\": \"$UID_\", \"status\": \"pending\", \"title\": \"updated\"}")
[ "$code" = 409 ] || fail "a create over a restored document: HTTP $code, want 409"
ack after-restore || fail "writes fail after the restore"
check_acked

log "6. Postgres restored from its backup"
# shellcheck source=../deploy/dev/versions.env
source "$ROOT/deploy/dev/versions.env"
# The plugin that makes the backups; its certificates come from cert-manager.
helm upgrade --install barman-cloud plugin-barman-cloud --repo https://cloudnative-pg.github.io/charts \
  --version "$BARMAN_CLOUD_CHART_VERSION" -n cnpg-system --wait --timeout 5m >/dev/null
sql() { kubectl -n $NS exec $PG-1 -c postgres -- psql -qtAX -v ON_ERROR_STOP=1 flyerbase -c "$1"; }
backups() { kubectl -n $NS get backups.postgresql.cnpg.io "$@"; }
# backed_up: waits until a backup of the database has finished.
backed_up() {
  local i
  for i in $(seq 1 150); do
    backups -o json | jq -e --arg after "$1" '[.items[]|select(.status.phase=="completed" and .metadata.creationTimestamp>=$after)]|length>0' >/dev/null && return
    # As the runbook says: one that failed isn't tried again, so ask for another.
    if [ $((i % 30)) = 0 ] && backups -o json | jq -e --arg after "$1" '[.items[]|select(.metadata.creationTimestamp>=$after and .status.phase!="failed")]|length==0' >/dev/null; then
      echo "no backup is running; asking for one"
      take_backup
    fi
    sleep 2
  done
  backups -o yaml | tail -80 >&2
  kubectl -n $NS logs $PG-1 -c plugin-barman-cloud --tail=40 >&2 || true
  fail "no base backup finished within 5 minutes"
}
take_backup() {
  kubectl -n $NS create -f - >/dev/null <<EOF
apiVersion: postgresql.cnpg.io/v1
kind: Backup
metadata: {generateName: $PG-now-}
spec: {cluster: {name: $PG}, method: plugin, pluginConfiguration: {name: barman-cloud.cloudnative-pg.io}}
EOF
}
# pg_metric NAME: a metric of the database pod, as Prometheus reads it. awk reads
# to the end: kubectl would die of a closed pipe, and the drill with it.
pg_metric() { kubectl get --raw "/api/v1/namespaces/$NS/pods/$PG-1:9187/proxy/metrics" | awk -v n="$1" '!seen && ($1==n || index($1, n "{")==1) {printf "%.0f\n", $2; seen=1}'; }
FROM=$(date -u +%Y-%m-%dT%H:%M:%SZ)
helm upgrade $RELEASE "$ROOT/deploy/charts/flyerbase-env" -n $NS --reuse-values --set postgres.backup.enabled=true \
  --set postgres.backup.destinationPath=s3://e2e/postgres --set postgres.backup.s3.endpoint=http://seaweedfs-s3.storage.svc:8333 \
  --set postgres.backup.s3.region=us-east-1 --set postgres.backup.credentialsSecret=e2e-s3 --wait --timeout 10m >/dev/null
# The database restarts to take in the plugin.
for _ in $(seq 1 150); do
  kubectl -n $NS get pod $PG-1 -o json 2>/dev/null | jq -e '[.spec.initContainers[]?,.spec.containers[]|.name]|index("plugin-barman-cloud")' >/dev/null && break
  sleep 2
done
wait_ready
reforward
ack before-backup || fail "writes fail with backups on"
# Only in Postgres, so that a projection that was built again from the log can't pass for a restored one.
sql "CREATE TABLE drill_marker (at text); INSERT INTO drill_marker VALUES ('before the base backup')"
backed_up "$FROM"
sql "INSERT INTO drill_marker VALUES ('after the base backup')"
for i in $(seq 1 5); do ack "after-backup-$i" || fail "writes fail after the backup"; done
WAL=$(sql "SELECT pg_walfile_name(pg_switch_wal())")
for _ in $(seq 1 60); do
  LAST=$(sql "SELECT coalesce(last_archived_wal, '') FROM pg_stat_archiver")
  [[ ! "${LAST%%.*}" < "$WAL" ]] && break
  sleep 2
done
[[ ! "${LAST%%.*}" < "$WAL" ]] || fail "the WAL segment $WAL was not archived; the last one is $LAST"
# What the alerts look at (deploy/observability/prometheus/alerts.yml).
for m in barman_cloud_cloudnative_pg_io_last_available_backup_timestamp cnpg_pg_stat_archiver_last_archived_time; do
  for _ in $(seq 1 60); do V=$(pg_metric $m); [ "${V:-0}" -gt 0 ] && break; sleep 2; done
  [ "${V:-0}" -gt 0 ] || fail "the metric $m is ${V:-missing} after a backup"
done
[ -n "$(pg_metric barman_cloud_cloudnative_pg_io_last_failed_backup_timestamp)" ] && [ -n "$(pg_metric cnpg_pg_stat_archiver_last_failed_time)" ] ||
  fail "a metric of failed backups is missing"
BEFORE=$(count)
SECONDS=0
kubectl -n $NS delete cluster.postgresql.cnpg.io/$PG --wait=true >/dev/null
kubectl -n $NS delete pvc -l cnpg.io/cluster=$PG --wait=true >/dev/null 2>&1 || true
# Acknowledged with no database there: these come from the log.
ack no-database || fail "writes fail while Postgres is gone"
FROM=$(date -u +%Y-%m-%dT%H:%M:%SZ)
helm upgrade $RELEASE "$ROOT/deploy/charts/flyerbase-env" -n $NS --reuse-values \
  --set postgres.recovery.serverName=$PG --set postgres.backup.serverName=$PG-2 --wait --timeout 10m >/dev/null
kubectl -n $NS wait --for=condition=Ready cluster.postgresql.cnpg.io/$PG --timeout=10m >/dev/null || fail "the database didn't come back from its backup"
kubectl -n $NS rollout restart deploy >/dev/null
wait_ready
reforward
[ "$(sql "SELECT count(*) FROM drill_marker")" = 2 ] || fail "the restored database lacks a row: $(sql "SELECT at FROM drill_marker" | paste -sd,)"
for _ in $(seq 1 120); do AFTER=$(count); [ "$AFTER" -gt "$BEFORE" ] && break; sleep 2; done
[ "$AFTER" -gt "$BEFORE" ] || fail "the restored projection has $AFTER drill documents, want more than $BEFORE"
check_acked
echo "Postgres is back from its backup, with every write, after ${SECONDS}s"
take_backup
backed_up "$FROM"
echo "the restored database has a backup of its own"

echo "PASS: drills kept all ${#ACKED[@]} acknowledged writes through a lost NATS node, a lost pod, a lost database, a failed upgrade, the loss of every NATS volume and a restore of Postgres from its backup"
