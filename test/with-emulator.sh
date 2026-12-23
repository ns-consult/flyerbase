#!/usr/bin/env bash
# with-emulator.sh COMMAND...: runs a command with flyerbase-emulator serving
# the Firestore endpoint for project "demo" on FIRESTORE_EMULATOR_HOST, open
# to anyone (test/firestore-conformance/rules). The emulator runs its own
# Postgres unless FLYERBASE_EMULATOR_PG names one.
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd)
log=/tmp/firebase-mobile-emulator.log
export FIRESTORE_EMULATOR_HOST=127.0.0.1:8091
(cd "$root" && go build -o bin/flyerbase-emulator ./cmd/flyerbase-emulator)
"$root/bin/flyerbase-emulator" -rules "$root/test/firestore-conformance/rules" -types '*=Doc' -project demo \
  -firestore "$FIRESTORE_EMULATOR_HOST" -firestore-http 127.0.0.1:8092 >"$log" 2>&1 &
pid=$!
trap 'kill $pid 2>/dev/null; wait $pid 2>/dev/null || true' EXIT
# The first run downloads Postgres.
for _ in $(seq 120); do
  nc -z 127.0.0.1 8091 2>/dev/null && break
  kill -0 $pid 2>/dev/null || { cat "$log"; exit 1; }
  sleep 1
done
"$@"
