#!/usr/bin/env bash
# Start or stop a local 3-node NATS JetStream cluster for the commit-path spike.
#   ./cluster.sh start [sync]   # "sync" sets sync_interval: always (fsync every write)
#   ./cluster.sh stop
#   ./cluster.sh kill N | restart N
set -euo pipefail
DIR=${NATS_SPIKE_DIR:-/tmp/fb-nats}
cmd=${1:-start}

conf() {
  local i=$1 sync=$2
  cat <<CONF
server_name: n$i
listen: 127.0.0.1:$((4221 + i))
http: 127.0.0.1:$((8221 + i))
jetstream {
  store_dir: "$DIR/n$i"
  $( [ "$sync" = sync ] && echo 'sync_interval: always' )
}
cluster {
  name: fb
  listen: 127.0.0.1:$((6221 + i))
  routes: [nats://127.0.0.1:6222, nats://127.0.0.1:6223, nats://127.0.0.1:6224]
}
CONF
}

start_one() {
  local i=$1
  nats-server -c "$DIR/n$i.conf" -P "$DIR/n$i.pid" -l "$DIR/n$i.log" &
}

case $cmd in
  start)
    mkdir -p "$DIR"
    for i in 1 2 3; do conf $i "${2:-}" > "$DIR/n$i.conf"; start_one $i; done
    sleep 2; echo "cluster up: nats://127.0.0.1:4222,nats://127.0.0.1:4223,nats://127.0.0.1:4224" ;;
  stop)
    for i in 1 2 3; do [ -f "$DIR/n$i.pid" ] && kill "$(cat "$DIR/n$i.pid")" 2>/dev/null || true; done
    sleep 1; rm -rf "$DIR" ;;
  kill)    kill -9 "$(cat "$DIR/n$2.pid")" ;;
  restart) start_one "$2" ;;
esac
