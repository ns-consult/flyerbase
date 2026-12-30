#!/usr/bin/env bash
# Drill for the identity provider's database (docs/operations.md): make a
# realm and a user in Keycloak, back the database up, delete it with its
# volume, restore, and sign the same user in again.
#
# On top of `make dev-up` and `make upgrade`, which brings the bucket it uses.
#
# Usage: make identity-drill
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
export KUBECONFIG=${KUBECONFIG:-$ROOT/.dev/kubeconfig}
export PATH=$ROOT/.dev/bin:$PATH
NS=identity
DIR=$ROOT/deploy/identity
IMAGE=$(sed -n 's/^ *image: \(quay.io\/keycloak\/keycloak:.*\)$/\1/p' "$DIR/keycloak.yaml")
DBURL=$(sed -n 's/^ *value: \(jdbc:.*\)$/\1/p' "$DIR/keycloak.yaml")
PGPOD=(-l cnpg.io/cluster=keycloak-db)
log() { printf '\n== %s\n' "$*"; }
fail() {
  printf 'FAIL: %s\n' "$*" >&2
  kubectl -n $NS get pods,jobs,cluster.postgresql.cnpg.io -o wide >&2 || true
  kubectl -n $NS logs -l app.kubernetes.io/name=keycloak-backup --all-containers --tail=30 >&2 || true
  kubectl -n $NS logs -l app.kubernetes.io/name=keycloak-restore --all-containers --tail=30 >&2 || true
  kubectl -n $NS logs deploy/keycloak --tail=40 >&2 || true
  exit 1
}
FORWARD=
cleanup() { [ -z "$FORWARD" ] || kill "$FORWARD" 2>/dev/null || true; }
trap cleanup EXIT

database() {
  "$ROOT/hack/operator-ready.sh" $NS
  kubectl -n $NS apply -f "$DIR/keycloak-db.yaml" >/dev/null
  kubectl -n $NS wait --for=condition=Ready cluster.postgresql.cnpg.io/keycloak-db --timeout=5m >/dev/null || fail "the database isn't ready"
}
# keycloak N: run N of it, and reach it at 18095.
keycloak() {
  cleanup
  FORWARD=
  kubectl -n $NS scale deploy/keycloak --replicas="$1" >/dev/null
  if [ "$1" = 0 ]; then
    kubectl -n $NS wait --for=delete pod -l app=keycloak --timeout=3m >/dev/null || fail "Keycloak didn't stop"
    return
  fi
  kubectl -n $NS rollout status deploy/keycloak --timeout=8m >/dev/null || fail "Keycloak didn't start"
  kubectl -n $NS port-forward deploy/keycloak 18095:8080 >/dev/null 2>&1 & FORWARD=$!
  for _ in $(seq 1 30); do curl -s -o /dev/null http://127.0.0.1:18095/ && return; sleep 1; done
  fail "Keycloak can't be reached"
}
# sign_in PASSWORD: the HTTP status, then the user's id at the provider.
sign_in() {
  local out code
  out=$(curl -sS -m 20 -w '\n%{http_code}' http://127.0.0.1:18095/realms/drill/protocol/openid-connect/token \
    -d grant_type=password -d client_id=admin-cli -d scope=openid -d username=ann --data-urlencode "password=$1") || true
  code=${out##*$'\n'}
  echo "$code $(jq -r '.id_token // empty | split(".")[1] | gsub("-"; "+") | gsub("_"; "/") | . + ("=" * ((4 - length % 4) % 4)) | @base64d | fromjson.sub' <<<"${out%$'\n'*}" 2>/dev/null || true)"
}
# signing_keys: the realm's public keys, which tokens from before are checked with.
signing_keys() { curl -fsS -m 20 http://127.0.0.1:18095/realms/drill/protocol/openid-connect/certs | jq -Sc '[.keys[].kid] | sort'; }

log "Keycloak with a realm and a user"
kubectl create namespace $NS --dry-run=client -o yaml | kubectl apply -f - >/dev/null
database
kubectl -n $NS apply -f - >/dev/null <<EOF
apiVersion: apps/v1
kind: Deployment
metadata: {name: keycloak}
spec:
  replicas: 0
  strategy: {type: Recreate}
  selector: {matchLabels: {app: keycloak}}
  template:
    metadata: {labels: {app: keycloak}}
    spec:
      containers:
        - name: keycloak
          image: $IMAGE
          args: [start-dev]
          env:
            - {name: KC_DB, value: postgres}
            - {name: KC_DB_URL, value: "$DBURL"}
            - {name: KC_DB_USERNAME, valueFrom: {secretKeyRef: {name: keycloak-db-app, key: username}}}
            - {name: KC_DB_PASSWORD, valueFrom: {secretKeyRef: {name: keycloak-db-app, key: password}}}
            - {name: KC_BOOTSTRAP_ADMIN_USERNAME, value: admin}
            - {name: KC_BOOTSTRAP_ADMIN_PASSWORD, value: drill}
          readinessProbe: {httpGet: {path: /realms/master, port: 8080}, periodSeconds: 3, failureThreshold: 100}
          resources: {requests: {cpu: 100m, memory: 512Mi}, limits: {memory: 1536Mi}}
          volumeMounts: [{name: db-ca, mountPath: /etc/keycloak-db-ca, readOnly: true}]
      volumes: [{name: db-ca, secret: {secretName: keycloak-db-ca, items: [{key: ca.crt, path: ca.crt}]}}]
EOF
keycloak 1
PASSWORD="drill-$RANDOM$RANDOM"
# The user comes in as from flyerbase users import -realm (docs/auth-api.md):
# the realm has to keep the id, or people get a new uid after a migration.
ID=6f1c7a52-3f0e-5d0b-9a8e-$(printf '%012x' $((RANDOM * RANDOM)))
# Over the admin API, so that the database is the only place it is in.
kubectl -n $NS exec -i deploy/keycloak -- sh -eu >/dev/null <<EOF || fail "the realm or the user wasn't made"
export PATH=\$PATH:/opt/keycloak/bin
c="--config /tmp/kcadm"
kcadm.sh config credentials \$c --server http://localhost:8080 --realm master --user admin --password drill
kcadm.sh create realms \$c -s realm=drill -s enabled=true -s sslRequired=NONE
kcadm.sh create partialImport \$c -r drill -f - <<'JSON'
{"ifResourceExists": "SKIP", "users": [{"id": "$ID", "username": "ann", "email": "ann@example.com", "emailVerified": true,
  "firstName": "Ann", "lastName": "Drill", "enabled": true}]}
JSON
kcadm.sh set-password \$c -r drill --username ann --new-password $PASSWORD
EOF
# Its connections are encrypted: the database says so itself.
PLAIN=$(kubectl -n $NS exec keycloak-db-1 -c postgres -- psql -tAc \
  "SELECT count(*) FILTER (WHERE NOT ssl) || ' of ' || count(*) FROM pg_stat_ssl JOIN pg_stat_activity USING (pid) WHERE usename = 'keycloak'")
case $PLAIN in 0\ of\ [1-9]*) echo "not encrypted: $PLAIN of Keycloak's connections to its database" ;; *) fail "Keycloak's connections without TLS: $PLAIN" ;; esac
read -r code SUB < <(sign_in "$PASSWORD")
[ "$code" = 200 ] && [ -n "$SUB" ] || fail "sign-in before the loss: HTTP $code"
[ "$SUB" = "$ID" ] || fail "the realm gave an imported user the id $SUB, not $ID"
KEYS=$(signing_keys)

log "back up, and lose the database"
kubectl -n $NS create secret generic keycloak-backup --dry-run=client -o yaml \
  --from-literal=S3_ENDPOINT=http://seaweedfs-s3.storage.svc:8333 --from-literal=S3_REGION=us-east-1 --from-literal=S3_BUCKET=e2e \
  --from-literal=S3_ACCESS_KEY_ID=fbtest --from-literal=S3_SECRET_ACCESS_KEY=fbtestsecret | kubectl apply -f - >/dev/null
kubectl apply -k "$DIR/backup" >/dev/null
kubectl -n $NS delete job drill-backup keycloak-restore --ignore-not-found >/dev/null
kubectl -n $NS create job drill-backup --from=cronjob/keycloak-backup >/dev/null
kubectl -n $NS wait --for=condition=Complete job/drill-backup --timeout=5m >/dev/null || fail "the backup didn't finish"
DONE=$(kubectl -n $NS logs job/drill-backup -c put)
echo "$DONE"
DUMP=$(sed -n 's/^wrote identity\///p' <<<"$DONE")
[ -n "$DUMP" ] || fail "the backup doesn't say what it wrote"
SECONDS=0
keycloak 0
kubectl -n $NS delete cluster.postgresql.cnpg.io keycloak-db --wait=true --timeout=3m >/dev/null
kubectl -n $NS wait --for=delete pod "${PGPOD[@]}" --timeout=3m >/dev/null 2>&1 || true
kubectl -n $NS wait --for=delete pvc "${PGPOD[@]}" --timeout=3m >/dev/null 2>&1 || true
[ -z "$(kubectl -n $NS get pvc "${PGPOD[@]}" -o name)" ] || fail "the database's volume is still there"
echo "the database and its volume are gone"

log "restore, and sign in"
database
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
keycloak 1
read -r code NOW < <(sign_in "$PASSWORD")
[ "$code" = 200 ] || fail "sign-in after the restore: HTTP $code"
[ "$NOW" = "$SUB" ] || fail "the user has another id at the provider: $NOW, was $SUB"
[ "$(signing_keys)" = "$KEYS" ] || fail "the realm signs with other keys than before"
# Keycloak says so with 400 or 401, depending on its version.
WRONG=$(curl -sS -m 20 http://127.0.0.1:18095/realms/drill/protocol/openid-connect/token \
  -d grant_type=password -d client_id=admin-cli -d scope=openid -d username=ann -d password=wrong) || true
[ "$(jq -r .error <<<"$WRONG")" = invalid_grant ] || fail "a wrong password got: $WRONG"
echo "back after ${SECONDS}s"
kubectl delete namespace $NS --wait=false >/dev/null

echo "PASS: the same person signs in, with the same id, after the identity provider's database was lost and restored"
