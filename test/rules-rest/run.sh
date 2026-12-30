#!/usr/bin/env bash
# Compares the REST answers under imported rules with the Firestore emulator's.
#
#   test/rules-rest/run.sh <postgres URL>
#
# FIRESTORE_EMULATOR_HOST is a running Firestore emulator (needs Java and
# cloud-firestore-emulator's jar, see rules-rest in .github/workflows/ci.yml). Needs Go
# and Node, no packages. Flyerbase's log is in /tmp/rules-rest.log.
set -euo pipefail
pg=${1:?postgres URL}
: "${FIRESTORE_EMULATOR_HOST:?host:port of a Firestore emulator}"
cd "$(dirname "$0")/../.."
work=$(mktemp -d)
go build -o bin/ ./cmd/flyerbase ./cmd/flyerbase-emulator
echo "== import the rules (a statement that is dropped is named here, and fails)"
bin/flyerbase rules import -min-coverage 100 -out "$work" test/rules-rest/firestore.rules
bin/flyerbase-emulator -addr 127.0.0.1:8097 -pg "$pg" -firestore-ruleset "$work" \
  -firestore 127.0.0.1:8098 -firestore-http 127.0.0.1:8099 > /tmp/rules-rest.log 2>&1 &
trap 'kill $! 2>/dev/null || true' EXIT
for _ in $(seq 60); do curl -s -o /dev/null http://127.0.0.1:8099/ && break; sleep 1; done
echo "== compare"
node test/rules-rest/compare.mjs "$FIRESTORE_EMULATOR_HOST" 127.0.0.1:8099 || { tail -n 30 /tmp/rules-rest.log; exit 1; }
