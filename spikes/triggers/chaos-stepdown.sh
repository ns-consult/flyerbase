#!/bin/sh
# Force a leader election on both streams and on every consumer.
nats() { kubectl -n nats-io exec deploy/nats-box -- nats "$@"; }
for s in FB_ACME_PROD_DB_DEFAULT KN_BROKER_SPIKE__COMMITS; do
  nats stream cluster step-down "$s" >/dev/null 2>&1
  for c in $(nats consumer ls "$s" -n); do nats consumer cluster step-down "$s" "$c" >/dev/null 2>&1; done
done
echo "stepped down streams and consumers"
