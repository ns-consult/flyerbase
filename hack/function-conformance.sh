#!/usr/bin/env bash
# Runs `flyerbase functions conformance` against the function templates.
# Each template's dependencies must be installed (pip install, npm ci, as
# the CI job does). Usage: hack/function-conformance.sh [go|python|typescript]...
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd)
bin=$(mktemp -d)
trap 'kill $(jobs -p) 2>/dev/null || true; rm -rf "$bin"' EXIT
(cd "$root" && go build -o "$bin/flyerbase" ./cmd/flyerbase)
(cd "$root/templates/functions/go" && go build -o "$bin/fn-go" .)

start() { # name port
  local dir="$root/templates/functions/$1"
  case $1 in
    go) (cd "$dir" && PORT=$2 exec "$bin/fn-go") ;;
    python) (cd "$dir" && PORT=$2 exec python3 main.py) ;;
    typescript) (cd "$dir" && PORT=$2 exec node dist/index.js) ;;
    *) echo "unknown template $1" >&2; return 1 ;;
  esac
}

port=18190
status=0
for t in "${@:-go python typescript}"; do
  for name in $t; do
    port=$((port + 1))
    start "$name" "$port" >"$bin/$name.log" 2>&1 &
    for _ in $(seq 50); do
      curl -s -o /dev/null "http://127.0.0.1:$port/" && break
      sleep 0.2
    done
    echo "== $name template"
    if ! "$bin/flyerbase" functions conformance "http://127.0.0.1:$port/"; then
      status=1
      echo "-- $name log:"; cat "$bin/$name.log"
    fi
    kill %% 2>/dev/null || true
  done
done
exit $status
