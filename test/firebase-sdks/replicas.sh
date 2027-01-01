#!/usr/bin/env bash
# Runs the SDK suites against three flyerbase-firestore replicas behind
# Envoy, set up as the gateway routes them (envoy.yaml), on 127.0.0.1:8091
# (gRPC) and :8092 (REST, WebChannel), and kills one replica while they run
# (CI job firebase-sdks-replicas).
#
#   test/firebase-sdks/replicas.sh <postgres URL>
#
# The replicas share open transactions through NATS and forward WebChannel
# requests for each other's sessions, found through the hosts name
# fs-replicas, as in a cluster with a headless Service. Adds that name to
# /etc/hosts (with sudo if needed) and needs the npm packages (npm ci).
# ENVOY names an envoy binary; without it Envoy runs from its container
# image. LOGS (default /tmp/fs-replicas) gets every process's log.
set -euo pipefail
pg=${1:?postgres URL}
root=$(cd "$(dirname "$0")/../.." && pwd)
bin=$root/bin
logs=${LOGS:-/tmp/fs-replicas}
# When to kill a replica, in seconds after the suites start; random by
# default, so runs over time hit each suite. The log says which it was.
ENVOY_IMAGE_TAG=${ENVOY_IMAGE_TAG:-v1.37.0}
kill_after=${KILL_AFTER:-$((3 + RANDOM % 18))}
mkdir -p "$bin" "$logs"
cd "$root"
go build -o "$bin/flyerbase-emulator" ./cmd/flyerbase-emulator
go build -o "$bin/flyerbase-firestore" ./cmd/flyerbase-firestore
go build -o "$bin/nats-server" github.com/nats-io/nats-server/v2

if ! grep -q fs-replicas /etc/hosts; then
  sudo=; [ -w /etc/hosts ] || sudo=sudo
  printf '127.0.0.2 fs-replicas\n127.0.0.3 fs-replicas\n127.0.0.4 fs-replicas\n' | $sudo tee -a /etc/hosts > /dev/null
fi

pids=()
trap 'kill "${pids[@]}" 2>/dev/null || true' EXIT
wait_port() { for _ in $(seq 60); do nc -z "$1" "$2" && return; sleep 1; done; echo "no $1:$2"; tail -50 "$logs"/*.log; exit 1; }

"$bin/nats-server" -js -a 127.0.0.1 -p 4322 -sd "$(mktemp -d)" > "$logs/nats.log" 2>&1 & pids+=($!)
"$bin/flyerbase-emulator" -pg "$pg" -rules internal/firestoreapi/testdata/ruleset \
  -types notes=Doc,cities=Doc,counters=Doc,rooms=Doc > "$logs/emulator.log" 2>&1 & pids+=($!)
wait_port 127.0.0.1 4322
wait_port 127.0.0.1 8090
replica=()
for ip in 127.0.0.2 127.0.0.3 127.0.0.4; do
  "$bin/flyerbase-firestore" -emulator -flyerbase http://127.0.0.1:8090 -nats nats://127.0.0.1:4322 \
    -grpc "$ip:8091" -http "$ip:8092" -self "$ip:8092" -peers fs-replicas > "$logs/firestore-$ip.log" 2>&1 &
  pids+=($!); replica+=($!)
done
for ip in 127.0.0.2 127.0.0.3 127.0.0.4; do wait_port "$ip" 8091; wait_port "$ip" 8092; done
if [ -n "${ENVOY:-}" ]; then
  "$ENVOY" -c test/firebase-sdks/envoy.yaml --log-level warn > "$logs/envoy.log" 2>&1 & pids+=($!)
else
  docker run -d --rm --name fs-replicas-envoy --network host -v "$PWD/test/firebase-sdks/envoy.yaml:/envoy.yaml:ro" \
    "envoyproxy/envoy:$ENVOY_IMAGE_TAG" -c /envoy.yaml --log-level warn > /dev/null
  trap 'kill "${pids[@]}" 2>/dev/null || true; docker logs fs-replicas-envoy > "$logs/envoy.log" 2>&1; docker rm -f fs-replicas-envoy > /dev/null' EXIT
fi
wait_port 127.0.0.1 8091
wait_port 127.0.0.1 8092
wait_port 127.0.0.1 8093
sleep 2 # first health checks

cd test/firebase-sdks
node --test --test-timeout=120000 dead.test.mjs

# Kill the second replica mid-run, without warning: its open streams and
# WebChannel sessions break, and the SDKs have to carry on through the others.
# The time goes to $KILLED first, for the tests (repeats.mjs).
export KILLED=$logs/killed-at
rm -f "$KILLED"
( sleep "$kill_after"; node -p 'Date.now()' > "$KILLED"; kill -9 "${replica[1]}"; echo "killed replica 127.0.0.3 after ${kill_after}s" ) &
npm test
