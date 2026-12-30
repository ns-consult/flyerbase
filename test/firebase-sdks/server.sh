#!/usr/bin/env bash
# Runs the SDK suites as an app runs in production: against
# flyerbase-firestore without -emulator, over TLS, with tokens that the Auth
# API issues and the Data API verifies, a workload's for the Admin SDK and a
# signed-in user's for the client SDKs. The commit log is on three NATS
# servers. server.test.mjs has tokens that expire while calls, a transaction
# and a listener go on, and tokens.test.mjs none, or bad ones.
#
#   test/firebase-sdks/server.sh <postgres URL>
#
# Needs the npm packages (npm ci), openssl and nc. LOGS (default
# /tmp/fs-server) gets every process's log. SUITES picks test files, and
# LAG=1 makes the projection lag behind the log (lag.sql, needs psql).
set -euo pipefail
pg=${1:?postgres URL}
root=$(cd "$(dirname "$0")/../.." && pwd)
bin=$root/bin
logs=${LOGS:-/tmp/fs-server}
work=$(mktemp -d)
mkdir -p "$bin" "$logs"
cd "$root"
for c in auth data firestore rules; do go build -o "$bin/flyerbase-$c" "./cmd/flyerbase-$c"; done
go build -o "$bin/nats-server" github.com/nats-io/nats-server/v2

pids=()
trap 'kill "${pids[@]}" 2>/dev/null || true' EXIT
wait_port() { for _ in $(seq 60); do nc -z 127.0.0.1 "$1" && return; sleep 1; done; echo "no port $1"; tail -n 50 "$logs"/*.log; exit 1; }
start() { "$@" & pids+=($!); }

# A certificate for localhost, a stand-in for the cluster that issues service
# account tokens, and TLS in front of the Auth API and the endpoint.
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 1 -subj /CN=localhost \
  -addext subjectAltName=DNS:localhost -keyout "$work/tls.key" -out "$work/tls.crt" 2>/dev/null
export SUBJECT_TOKEN=$work/token TOKEN_ISSUER=https://localhost:8443/auth
CLUSTER_PORT=8461 TLS_PORT=8443 TLS_DIR=$work AUTH_PORT=8452 GRPC_PORT=8455 HTTP_PORT=8456 \
  start node test/firebase-sdks/server-front.mjs > "$logs/front.log" 2>&1
wait_port 8443

cat > "$work/auth.json" <<JSON
{"upstreams": [{"issuer": "http://127.0.0.1:8461", "audience": "flyerbase-auth", "jwksUrl": "http://127.0.0.1:8461/jwks", "kind": "workload"}],
 "workloads": [{"name": "app-server", "workload": "system:serviceaccount:shop:server"}]}
JSON
# Three servers, so every write waits until two of them have it.
routes=nats://127.0.0.1:4522,nats://127.0.0.1:4523,nats://127.0.0.1:4524
nats=nats://127.0.0.1:4422,nats://127.0.0.1:4423,nats://127.0.0.1:4424
for i in 2 3 4; do
  start "$bin/nats-server" -js -n "nats-$i" -a 127.0.0.1 -p "442$i" -sd "$work/nats-$i" -m "843$i" \
    -cluster_name sdks -cluster "nats://127.0.0.1:452$i" -routes "$routes" > "$logs/nats-$i.log" 2>&1
done
# Streams can be made once the three have a leader.
for _ in $(seq 60); do
  jsz=$(curl -sf 127.0.0.1:8432/jsz || true)
  [[ $jsz == *'"leader"'* ]] && break
  sleep 1
done
export TOKEN_SECONDS=4
start "$bin/flyerbase-auth" -addr 127.0.0.1:8452 -nats "$nats" -issuer "$TOKEN_ISSUER" -config "$work/auth.json" \
  -ttl "${TOKEN_SECONDS}s" > "$logs/auth.log" 2>&1
start "$bin/flyerbase-rules" -addr 127.0.0.1:8453 -rules test/firebase-sdks/server-rules > "$logs/rules.log" 2>&1
wait_port 8452
wait_port 8453
start "$bin/flyerbase-data" -addr 127.0.0.1:8454 -nats "$nats" -replicas 3 -pg "$pg" -rules http://127.0.0.1:8453 -realtime -indexes test/firebase-sdks/indexes.json \
  -types notes=Doc,cities=Doc,counters=Doc,rooms=Doc -issuer "$TOKEN_ISSUER" -jwks http://127.0.0.1:8452/.well-known/jwks.json > "$logs/data.log" 2>&1
wait_port 8454
start "$bin/flyerbase-firestore" -flyerbase http://127.0.0.1:8454 -grpc 127.0.0.1:8455 -http 127.0.0.1:8456 > "$logs/firestore.log" 2>&1
wait_port 8455
if [ -n "${LAG:-}" ]; then psql -q "$pg" -f test/firebase-sdks/lag.sql; fi

# The file that docs/firestore-api.md shows, for this host.
cat > "$work/flyerbase.json" <<JSON
{
  "type": "external_account",
  "audience": "fb-demo-dev",
  "subject_token_type": "urn:ietf:params:oauth:token-type:jwt",
  "token_url": "https://localhost:8443/auth/v1/token",
  "credential_source": {"file": "$SUBJECT_TOKEN"}
}
JSON
unset FIRESTORE_EMULATOR_HOST
export GOOGLE_APPLICATION_CREDENTIALS=$work/flyerbase.json FLYERBASE_HOST=localhost:8443
export NODE_EXTRA_CA_CERTS=$work/tls.crt GRPC_DEFAULT_SSL_ROOTS_FILE_PATH=$work/tls.crt
cd test/firebase-sdks
read -ra suites <<<"${SUITES:-admin.test.mjs contention.test.mjs server.test.mjs client.test.mjs lite.test.mjs browser.test.mjs tokens.test.mjs}"
node --test --test-timeout=300000 --test-concurrency=1 "${suites[@]}"
