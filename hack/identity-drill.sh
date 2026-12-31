#!/usr/bin/env bash
# Drill for the identity provider (docs/operations.md), as the chart
# deploy/charts/flyerbase-identity installs it: two Keycloaks with a realm from a
# file. A person signs in through it to a Flyerbase token, one pod goes in the middle
# of a sign-in, the realm changes while it runs, and the database is backed up, lost
# with its volume and restored.
#
# On top of `make dev-up` and `make upgrade`, which brings the bucket it uses, the
# images, and the environment whose Auth API takes the sign-ins.
#
# Usage: make identity-drill
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
export KUBECONFIG=${KUBECONFIG:-$ROOT/.dev/kubeconfig}
export PATH=$ROOT/.dev/bin:$PATH
NS=identity
ENV_NS=${ENV_NS:-fb-demo-dev}
ENV_RELEASE=${ENV_RELEASE:-demo-dev}
TAG=${TAG:-to} # what hack/upgrade.sh built from this checkout
DIR=$ROOT/deploy/identity
WORK=$ROOT/.dev/identity-drill
PGPOD=(-l cnpg.io/cluster=keycloak-db)
POD=(-l app.kubernetes.io/name=keycloak)
# shellcheck source=hack/identity/sign-in.sh
source "$ROOT/hack/identity/sign-in.sh"
ID_URL=http://keycloak.$NS.svc:8080 # the Auth API reaches it there too
ID_AT=127.0.0.1:18095
AUTH=http://127.0.0.1:18096
log() { printf '\n== %s\n' "$*"; }
fail() {
  printf 'FAIL: %s\n' "$*" >&2
  kubectl -n $NS get pods,jobs,cluster.postgresql.cnpg.io -o wide >&2 || true
  for app in keycloak-backup keycloak-restore keycloak-realm keycloak; do
    echo "--- $app" >&2
    kubectl -n $NS logs -l app.kubernetes.io/name=$app --all-containers --prefix --tail=30 >&2 || true
  done
  kubectl -n "$ENV_NS" logs deploy/flyerbase-auth --tail=20 >&2 || true
  exit 1
}
FORWARD='' AUTHFORWARD=''
unforward() { [ -z "$FORWARD" ] || kill "$FORWARD" 2>/dev/null || true; FORWARD=; }
trap 'unforward; [ -z "$AUTHFORWARD" ] || kill "$AUTHFORWARD" 2>/dev/null || true' EXIT

# identity: install or change the release. REALM is the realm's file.
identity() {
  "$ROOT/hack/operator-ready.sh" $NS
  helm upgrade --install identity "$ROOT/deploy/charts/flyerbase-identity" -n $NS \
    --set "url=$ID_URL" --set images.repository=flyerbase-e2e --set "images.tag=$TAG" \
    --set-file "realms.drill.file=$REALM" --set 'realms.drill.secrets={drill-secrets}' \
    --set backup.enabled=true --set database.size=1Gi \
    --set resources.requests.cpu=100m --set resources.requests.memory=512Mi \
    --wait --timeout 12m >/dev/null 2>"$WORK/helm.err" || { cat "$WORK/helm.err" >&2; fail "the chart wasn't installed"; }
}
pods() { kubectl -n $NS get pods "${POD[@]}" --field-selector=status.phase=Running -o json |
  jq -r '.items[] | select(.metadata.deletionTimestamp == null) | .metadata.name' | sort; }
# reach POD: that one answers from now on.
reach() {
  unforward
  kubectl -n $NS port-forward "pod/$1" "${ID_AT#*:}:8080" >/dev/null 2>&1 & FORWARD=$!
  for _ in $(seq 1 30); do curl -s -o /dev/null "http://$ID_AT/" && return; sleep 1; done
  fail "Keycloak can't be reached"
}
# sign_in REALM-PASSWORD: the token answer.
sign_in() { open_sign_in drill "$WORK/browser" && finish_sign_in drill "$WORK/browser" ann "$1"; }
# uid ID-TOKEN: who that is in Flyerbase.
uid() {
  curl -fsS -m 20 "$AUTH/v1/token" -d grant_type=urn:ietf:params:oauth:grant-type:token-exchange \
    -d subject_token_type=urn:ietf:params:oauth:token-type:id_token --data-urlencode "subject_token=$1" | jq -r .access_token | claim sub
}
# signing_keys: the realm's public keys, which tokens from before are checked with.
signing_keys() { id_curl -f "$ID_URL/realms/drill/protocol/openid-connect/certs" | jq -Sc '[.keys[].kid] | sort'; }

rm -rf "$WORK" && mkdir -p "$WORK"
log "install it, with its realm"
kubectl create namespace $NS --dry-run=client -o yaml | kubectl apply -f - >/dev/null
kubectl -n $NS create secret generic keycloak-admin --from-literal=username=admin --from-literal=password=drill --dry-run=client -o yaml | kubectl apply -f - >/dev/null
kubectl -n $NS create secret generic drill-secrets --from-literal=OPS_SECRET=drill-ops --dry-run=client -o yaml | kubectl apply -f - >/dev/null
kubectl -n $NS create secret generic keycloak-backup --dry-run=client -o yaml \
  --from-literal=S3_ENDPOINT=http://seaweedfs-s3.storage.svc:8333 --from-literal=S3_REGION=us-east-1 --from-literal=S3_BUCKET=e2e \
  --from-literal=S3_ACCESS_KEY_ID=fbtest --from-literal=S3_SECRET_ACCESS_KEY=fbtestsecret | kubectl apply -f - >/dev/null
SECONDS=0
REALM=$ROOT/hack/identity/realm.json identity
echo "installed in ${SECONDS}s"
kubectl -n $NS logs job/keycloak-realm-drill
mapfile -t PODS < <(pods)
[ "${#PODS[@]}" = 2 ] || fail "want two Keycloaks, got: ${PODS[*]}"
reach "${PODS[0]}"

PASSWORD="drill-$RANDOM$RANDOM"
# The user comes in as from flyerbase users import -realm (docs/auth-api.md):
# the realm has to keep the id, or people get a new uid after a migration.
ID=6f1c7a52-3f0e-5d0b-9a8e-$(printf '%012x' $((RANDOM * RANDOM)))
# Over the admin API, so that the database is the only place it is in.
kubectl -n $NS exec -i "${PODS[0]}" -- sh -eu >/dev/null <<EOF || fail "the user wasn't made"
export PATH=\$PATH:/opt/keycloak/bin
c="--config /tmp/kcadm"
kcadm.sh config credentials \$c --server http://localhost:8080 --realm master --user admin --password drill
kcadm.sh create partialImport \$c -r drill -f - <<'JSON'
{"ifResourceExists": "SKIP", "users": [{"id": "$ID", "username": "ann", "email": "ann@example.com", "emailVerified": true,
  "firstName": "Ann", "lastName": "Drill", "enabled": true}]}
JSON
kcadm.sh set-password \$c -r drill --username ann --new-password $PASSWORD
EOF
# Its connections are encrypted: the database says so itself.
PRIMARY=$(kubectl -n $NS get cluster.postgresql.cnpg.io keycloak-db -o jsonpath='{.status.currentPrimary}')
PLAIN=$(kubectl -n $NS exec "$PRIMARY" -c postgres -- psql -tAc \
  "SELECT count(*) FILTER (WHERE NOT ssl) || ' of ' || count(*) FROM pg_stat_ssl JOIN pg_stat_activity USING (pid) WHERE usename = 'keycloak'")
case $PLAIN in 0\ of\ [1-9]*) echo "not encrypted: $PLAIN of Keycloak's connections to its database" ;; *) fail "Keycloak's connections without TLS: $PLAIN" ;; esac

log "sign in through it to a Flyerbase token"
jq -n --arg iss "$ID_URL/realms/drill" '{upstreams: [{issuer: $iss, audience: "flyerbase-web", kind: "user"}]}' >"$WORK/auth.json"
helm upgrade "$ENV_RELEASE" "$ROOT/deploy/charts/flyerbase-env" -n "$ENV_NS" --reuse-values --set-file "auth.config=$WORK/auth.json" --wait --timeout 10m >/dev/null
kubectl -n "$ENV_NS" port-forward svc/flyerbase-auth "${AUTH##*:}:8080" >/dev/null 2>&1 & AUTHFORWARD=$!
for _ in $(seq 1 30); do curl -fs -o /dev/null $AUTH/healthz && break; sleep 1; done
FIRST=$(sign_in "$PASSWORD") || fail "sign-in"
TOKEN=$(jq -r '.id_token // empty' <<<"$FIRST")
[ "$(claim sub <<<"$TOKEN")" = "$ID" ] || fail "the realm didn't sign the imported user in with their id: $(jq -c 'del(.id_token, .access_token, .refresh_token)' <<<"$FIRST")"
WHO=$(uid "$TOKEN") || fail "the Auth API didn't take the realm's token"
[ -n "$WHO" ] || fail "no uid"
echo "signed in as $WHO"
if finish=$(sign_in wrong 2>/dev/null); then fail "a wrong password got: $finish"; fi

log "one Keycloak goes in the middle of a sign-in"
open_sign_in drill "$WORK/other" || fail "no sign-in page"
# At once, as when a node is lost: it can't hand anything over.
kubectl -n $NS delete pod "${PODS[0]}" --grace-period=0 --force >/dev/null 2>&1
reach "${PODS[1]}"
AGAIN=$(finish_sign_in drill "$WORK/other" ann "$PASSWORD") || fail "the sign-in that was going on was lost with the pod"
[ "$(jq -r .id_token <<<"$AGAIN" | claim sub)" = "$ID" ] || fail "the sign-in went on as somebody else"
[ "$(refresh_sign_in drill "$(jq -r .refresh_token <<<"$FIRST")" | jq -r .id_token | claim sub)" = "$ID" ] || fail "who was signed in at the lost pod is signed out"
echo "the sign-in went on at the other one, and nobody was signed out"
kubectl -n $NS rollout status deploy/keycloak --timeout=8m >/dev/null || fail "the lost Keycloak didn't come back"

log "change the realm while it runs"
BEFORE=$(pods)
jq '.displayName = "Changed" | .clients[0].redirectUris += ["http://localhost/other"]' "$ROOT/hack/identity/realm.json" >"$WORK/realm.json"
REALM=$WORK/realm.json identity
CHANGES=$(kubectl -n $NS logs job/keycloak-realm-drill)
echo "$CHANGES"
for want in 'updated client flyerbase-web: redirectUris' 'updated realm: displayName'; do
  grep -qF "$want" <<<"$CHANGES" || fail "the realm didn't change: no \"$want\""
done
[ "$(pods)" = "$BEFORE" ] || fail "changing the realm restarted Keycloak"
[ "$(refresh_sign_in drill "$(jq -r .refresh_token <<<"$AGAIN")" | jq -r .id_token | claim sub)" = "$ID" ] || fail "the change signed somebody out"
KEYS=$(signing_keys)

log "back up, and lose the database"
kubectl -n $NS delete job drill-backup keycloak-restore --ignore-not-found >/dev/null
kubectl -n $NS create job drill-backup --from=cronjob/keycloak-backup >/dev/null
kubectl -n $NS wait --for=condition=Complete job/drill-backup --timeout=5m >/dev/null || fail "the backup didn't finish"
DONE=$(kubectl -n $NS logs job/drill-backup -c put)
echo "$DONE"
DUMP=$(sed -n 's/^wrote identity\///p' <<<"$DONE")
[ -n "$DUMP" ] || fail "the backup doesn't say what it wrote"
SECONDS=0
unforward
kubectl -n $NS scale deploy/keycloak --replicas=0 >/dev/null
kubectl -n $NS wait --for=delete pod "${POD[@]}" --timeout=3m >/dev/null || fail "Keycloak didn't stop"
kubectl -n $NS delete cluster.postgresql.cnpg.io keycloak-db --wait=true --timeout=3m >/dev/null
kubectl -n $NS wait --for=delete pod "${PGPOD[@]}" --timeout=3m >/dev/null 2>&1 || true
kubectl -n $NS wait --for=delete pvc "${PGPOD[@]}" --timeout=3m >/dev/null 2>&1 || true
[ -z "$(kubectl -n $NS get pvc "${PGPOD[@]}" -o name)" ] || fail "the database's volume is still there"
echo "the database and its volume are gone"

log "restore, and sign in"
# The database alone, still without a Keycloak that would fill it.
helm get manifest identity -n $NS | awk '/^# Source: /{p=/templates\/database.yaml/} p' | kubectl -n $NS apply -f - >/dev/null
kubectl -n $NS wait --for=condition=Ready cluster.postgresql.cnpg.io/keycloak-db --timeout=6m >/dev/null || fail "the database isn't ready"
sed "s/keycloak-Mon.dump/$DUMP/" "$DIR/backup/restore.yaml" | kubectl apply -f - >/dev/null
RESTORED=
for _ in $(seq 1 150); do
  case $(kubectl -n $NS get job keycloak-restore -o jsonpath='{.status.conditions[?(@.status=="True")].type}') in
    *Failed*) fail "the restore failed" ;;
    *Complete*) RESTORED=1; break ;;
  esac
  sleep 2
done
[ -n "$RESTORED" ] || fail "the restore didn't finish"
kubectl -n $NS logs job/keycloak-restore -c restore | tail -1
kubectl -n $NS scale deploy/keycloak --replicas=2 >/dev/null
kubectl -n $NS rollout status deploy/keycloak --timeout=8m >/dev/null || fail "Keycloak didn't start"
reach "$(pods | head -1)"
LAST=$(sign_in "$PASSWORD") || fail "sign-in after the restore"
TOKEN=$(jq -r .id_token <<<"$LAST")
[ "$(claim sub <<<"$TOKEN")" = "$ID" ] || fail "the user has another id at the provider"
[ "$(uid "$TOKEN")" = "$WHO" ] || fail "the user has another uid, was $WHO"
[ "$(signing_keys)" = "$KEYS" ] || fail "the realm signs with other keys than before"
echo "back after ${SECONDS}s"
helm upgrade "$ENV_RELEASE" "$ROOT/deploy/charts/flyerbase-env" -n "$ENV_NS" --reuse-values --set auth.config= --wait --timeout 10m >/dev/null
kubectl delete namespace $NS --wait=false >/dev/null

echo "PASS: a sign-in goes on when a Keycloak is lost, its realm changes while it runs, and the same person has the same uid after its database was lost and restored"
