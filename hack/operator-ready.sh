#!/usr/bin/env bash
# operator-ready.sh NAMESPACE waits until the CloudNativePG webhook answers.
# Loading images into every node can keep the API server busy for long enough
# that the operators lose their leader leases and restart, and helm fails at
# once when the webhook refuses its connection. A server-side dry run goes
# through the webhook and changes nothing.
set -euo pipefail
for _ in $(seq 1 60); do
  err=$(kubectl -n "$1" create --dry-run=server -f - 2>&1 >/dev/null <<'YAML'
apiVersion: postgresql.cnpg.io/v1
kind: Cluster
metadata:
  generateName: webhook-probe-
spec:
  instances: 1
  storage:
    size: 1Gi
YAML
  ) && exit
  sleep 2
done
echo "the CloudNativePG webhook did not answer within 2 minutes: $err" >&2
exit 1
