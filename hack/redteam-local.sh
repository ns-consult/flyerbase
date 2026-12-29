#!/usr/bin/env bash
# Fresh throwaway installs for flyerbase-redteam as local processes, when
# no dev cluster is at hand (docs/redteam.md). Same services and flags as
# the chart's minimal profile renders (Auth API, Data API, rules, realtime),
# each install with its own NATS JetStream server, Postgres database and
# signing key, all on loopback.
#
#   hack/redteam-local.sh up NAME     start it, print {"urls": {...}} last
#   hack/redteam-local.sh down NAME   stop it and drop its database
#
# Needs a local Postgres you may create databases in: REDTEAM_PG (default
# postgres://postgres:postgres@localhost:5432/postgres?sslmode=disable).
# hack/redteam-target.sh does the same on the kind dev cluster, closer to a
# real install.
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
PG=${REDTEAM_PG:-postgres://postgres:postgres@localhost:5432/postgres?sslmode=disable}
BIN=$ROOT/.dev/redteam/bin
verb=${1:-}
name=${2:-}
[[ $name =~ ^[a-z0-9][a-z0-9-]{0,30}$ ]] || { echo "usage: $0 up|down NAME (lowercase, digits, dashes)" >&2; exit 2; }
project=rt$(tr -d - <<<"$name")
db=fb_redteam_$(tr - _ <<<"$name")
STATE=$ROOT/.dev/redteam/local-$name
dburl() { python3 -c 'import sys,urllib.parse as u; p=u.urlsplit(sys.argv[1]); print(u.urlunsplit(p._replace(path="/"+sys.argv[2])))' "$PG" "$db"; }

down() {
  if [ -f "$STATE/pids" ]; then
    while read -r pid; do kill "$pid" 2>/dev/null || true; done <"$STATE/pids"
    sleep 1
  fi
  psql -q "$PG" -c "DROP DATABASE IF EXISTS $db WITH (FORCE)" >/dev/null 2>&1 || true
  rm -rf "$STATE"
}

# setsid detaches the process so the caller's pipes close; macOS has none.
detach() { if command -v setsid >/dev/null; then setsid "$@"; else nohup "$@"; fi; }

# free_ports prints that many different free ports. They are from below the
# range the kernel gives outgoing connections (from 32768 on Linux, 49152 on
# macOS): a service listens on its port only seconds later, and until then a
# connection could take one from that range.
free_ports() {
  python3 - "$1" <<'PY'
import random, socket, sys
want, held = int(sys.argv[1]), []
for port in random.sample(range(20000, 32000), 12000):
    s = socket.socket()
    try:
        s.bind(("127.0.0.1", port))
    except OSError:
        s.close()
        continue
    held.append(s)
    if len(held) == want:
        break
else:
    sys.exit("no free ports")
print(*(s.getsockname()[1] for s in held))
PY
}

start() { # name, then the command
  local svc=$1; shift
  detach "$@" >"$STATE/$svc.log" 2>&1 </dev/null &
  echo $! >>"$STATE/pids"
}

healthy() { # name, port
  for _ in $(seq 1 60); do curl -fs -o /dev/null "http://127.0.0.1:$2/healthz" && return 0; sleep 0.5; done
  echo "$1 not healthy:" >&2; tail -20 "$STATE/$1.log" >&2; exit 1
}

up() {
  down
  mkdir -p "$STATE/keys" "$STATE/js" "$BIN"
  chmod 700 "$STATE"
  if [ "${REBUILD:-}" = 1 ] || [ ! -x "$BIN/flyerbase-realtime" ]; then
    (cd "$ROOT" && go build -o "$BIN/" github.com/nats-io/nats-server/v2 ./cmd/flyerbase-auth ./cmd/flyerbase-data \
      ./cmd/flyerbase-rules ./cmd/flyerbase-realtime) >&2
  fi
  openssl ecparam -name prime256v1 -genkey -noout -out "$STATE/keys/key.pem" 2>/dev/null
  psql -q "$PG" -c "CREATE DATABASE $db" >/dev/null
  local pg nats auth data realtime rules
  pg=$(dburl)
  local ports
  ports=$(free_ports 5)
  read -r nats auth data realtime rules <<<"$ports"
  start nats "$BIN/nats-server" -a 127.0.0.1 -p "$nats" -js -sd "$STATE/js"
  for _ in $(seq 1 40); do (exec 3<>"/dev/tcp/127.0.0.1/$nats") 2>/dev/null && break; sleep 0.25; done
  local n=nats://127.0.0.1:$nats iss=http://127.0.0.1:$auth
  start rules "$BIN/flyerbase-rules" -addr "127.0.0.1:$rules" -rules "$ROOT/examples/flyer-triage/rules" -nats "$n" \
    -decision-subject fb.system.dev.decisions -ruleset-name default -project "$project" -env dev -entities Event=events
  start auth "$BIN/flyerbase-auth" -addr "127.0.0.1:$auth" -project "$project" -env dev -nats "$n" -replicas 1 \
    -issuer "$iss" -keys "$STATE/keys"
  healthy rules "$rules"
  healthy auth "$auth"
  start data "$BIN/flyerbase-data" -addr "127.0.0.1:$data" -project "$project" -env dev -database default -nats "$n" \
    -replicas 1 -rules "http://127.0.0.1:$rules" -pg "$pg" -types events=Event -issuer "$iss" -jwks "$iss/.well-known/jwks.json"
  start realtime "$BIN/flyerbase-realtime" -addr "127.0.0.1:$realtime" -project "$project" -env dev -database default \
    -nats "$n" -rules "http://127.0.0.1:$rules" -pg "$pg" -replicas 1 -types events=Event -issuer "$iss" \
    -jwks "$iss/.well-known/jwks.json"
  healthy data "$data"
  healthy realtime "$realtime"
  printf '{"urls":{"auth":"http://127.0.0.1:%s","data":"http://127.0.0.1:%s","realtime":"http://127.0.0.1:%s"}}\n' \
    "$auth" "$data" "$realtime"
}

case "$verb" in
  up) up ;;
  down) down ;;
  *) echo "usage: $0 up|down NAME" >&2; exit 2 ;;
esac
