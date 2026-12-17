#!/usr/bin/env bash
# Delete the local Flyerbase dev cluster. Downloaded tools in .dev/bin are kept.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
CLUSTER="${CLUSTER:-flyerbase}"
KIND="$ROOT/.dev/bin/kind"
command -v "$KIND" >/dev/null || KIND=kind
"$KIND" delete cluster --name "$CLUSTER"
rm -f "$ROOT/.dev/kubeconfig"
