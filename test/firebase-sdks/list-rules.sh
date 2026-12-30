#!/usr/bin/env bash
# Imports list-rules/firestore.rules, starts flyerbase-emulator with it and runs
# list-rules.test.mjs and hidden.test.mjs.
#
#   test/firebase-sdks/list-rules.sh <postgres URL>
#
# Needs the npm packages (npm ci) and nc. The emulator's log is in
# /tmp/list-rules.log.
set -euo pipefail
pg=${1:?postgres URL}
cd "$(dirname "$0")/../.."
work=$(mktemp -d)
go build -o bin/ ./cmd/flyerbase ./cmd/flyerbase-emulator
bin/flyerbase rules import -min-coverage 100 -out "$work" test/firebase-sdks/list-rules/firestore.rules
bin/flyerbase-emulator -addr 127.0.0.1:8096 -pg "$pg" -firestore-ruleset "$work" -firestore 127.0.0.1:8095 > /tmp/list-rules.log 2>&1 &
trap 'kill $! 2>/dev/null || true' EXIT
for _ in $(seq 60); do nc -z 127.0.0.1 8095 && break; sleep 1; done
cd test/firebase-sdks
for t in list-rules hidden; do
  FIRESTORE_EMULATOR_HOST=127.0.0.1:8095 node --test --test-timeout=120000 $t.test.mjs || { tail -n 100 /tmp/list-rules.log; exit 1; }
done
