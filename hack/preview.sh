#!/usr/bin/env bash
# Preview of a pull request on the local kind cluster (#92), after
# `make e2e` and `make demo` (the demo leaves recorded events in the log).
#
# It plans a preview copy of each Function the change touches
# (flyerbase preview plan), builds it from the source archive the e2e source
# server serves, waits for it, replays the recorded events of the stable
# Function's trigger against stable and the preview as dry runs
# (flyerbase replay), writes the report to .dev/preview/report.md, and tears
# the preview down.
#
# Usage: BASE=origin/main PR=42 hack/preview.sh
# Without BASE, or when the change touches the preview tooling, every
# function is previewed.
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
export KUBECONFIG=${KUBECONFIG:-$ROOT/.dev/kubeconfig}
export PATH=$ROOT/.dev/bin:$PATH
CLUSTER=${CLUSTER:-flyerbase}
NS=fb-demo-dev
PR=${PR:-1}
REPO=https://github.com/ns-consult/flyerbase
MANIFESTS=("$ROOT/hack/preview/functions.yaml")
# hack/e2e.sh serves {dir}.tar.gz of each function directory, built from this checkout.
ARCHIVE="http://source.$NS.svc.cluster.local/{dir}.tar.gz"
OUT=$ROOT/.dev/preview
REPORT=$OUT/report.md
log() { printf '\n== %s\n' "$*"; }
fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }
mkdir -p "$OUT"
: > "$REPORT"

log "plan"
(cd "$ROOT" && CGO_ENABLED=0 GOOS=linux go build -trimpath -o "$OUT/flyerbase" ./cmd/flyerbase)
SCOPE=(-all)
if [ -n "${BASE:-}" ]; then
  git -C "$ROOT" diff --name-only "$BASE"...HEAD > "$OUT/changed.txt"
  SCOPE=(-changed "$OUT/changed.txt")
  # A change to the preview itself previews every function, to exercise it.
  if grep -qE '^(hack/preview|internal/preview/|internal/dispatch/|cmd/flyerbase/)' "$OUT/changed.txt"; then
    SCOPE=(-all)
  fi
fi
PLAN=(plan -pr "$PR" -sha "$(git -C "$ROOT" rev-parse HEAD)" -repo "$REPO" -archive "$ARCHIVE" "${SCOPE[@]}" "${MANIFESTS[@]}")
"$OUT/flyerbase" preview "${PLAN[@]}" -o json > "$OUT/plan.json"
"$OUT/flyerbase" preview "${PLAN[@]}" > "$OUT/functions.yaml"
SELECTOR=$(jq -r .selector "$OUT/plan.json")
COUNT=$(jq '.previews | length' "$OUT/plan.json")
if [ "$COUNT" = 0 ]; then
  echo "The change touches no function; nothing to preview." | tee "$REPORT"
  exit 0
fi
jq -r '.previews[] | "\(.namespace)/\(.function.metadata.name) previews \(.of)"' "$OUT/plan.json"

teardown() { kubectl delete fn -A -l "$SELECTOR" --ignore-not-found --wait=false >/dev/null || true; }
trap teardown EXIT

log "build the replay image"
cp "$ROOT/hack/e2e/Dockerfile" "$OUT/Dockerfile"
docker build -q --build-arg CMD=flyerbase -t flyerbase-e2e/flyerbase:e2e "$OUT" >/dev/null
kind load docker-image --name "$CLUSTER" flyerbase-e2e/flyerbase:e2e >/dev/null

log "deploy the preview"
kubectl apply -f "$OUT/functions.yaml" >/dev/null
for name in $(jq -r '.previews[].function.metadata.name' "$OUT/plan.json"); do
  START=$(date +%s)
  until [ "$(kubectl -n $NS get function "$name" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}')" = True ]; do
    reason=$(kubectl -n $NS get function "$name" -o jsonpath='{.status.conditions[?(@.type=="Built")].reason}')
    if [ "$reason" = BuildFailed ] || [ $(( $(date +%s) - START )) -gt 900 ]; then
      kubectl -n $NS get function "$name" -o yaml || true
      kubectl -n $NS get jobs,pods -o wide || true
      fail "preview $name not ready"
    fi
    sleep 5
  done
  echo "$name ready"
done

log "replay"
n=0
jq -c '.previews[] | select(.trigger != "")' "$OUT/plan.json" | while read -r p; do
  n=$((n + 1))
  of=$(jq -r .of <<<"$p")
  pod=preview-replay-$PR-$n
  kubectl -n $NS delete pod "$pod" --ignore-not-found >/dev/null
  # The replay runs in the cluster: it reads NATS and calls cluster-local URLs.
  kubectl apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Pod
metadata: {name: $pod, namespace: $NS, labels: {flyerbase.dev/preview: pr-$PR}}
spec:
  restartPolicy: Never
  securityContext: {runAsNonRoot: true, seccompProfile: {type: RuntimeDefault}}
  containers:
    - name: replay
      image: flyerbase-e2e/flyerbase:e2e
      imagePullPolicy: Never
      args: [replay, -nats=nats://nats.nats.svc:4222,
        -triggers=/etc/flyerbase/triggers.json, "-trigger=$(jq -r .trigger <<<"$p")",
        "-stable=$(jq -r .stableUrl <<<"$p")", "-candidate=$(jq -r .previewUrl <<<"$p")",
        -timeout=60s, -markdown, "-title=Preview replay: $of"]
      env: [{name: FLYERBASE_NATS_CA, valueFrom: {configMapKeyRef: {name: nats-ca, key: ca.crt, optional: true}}}]
      securityContext: {allowPrivilegeEscalation: false, capabilities: {drop: [ALL]}}
      volumeMounts: [{name: triggers, mountPath: /etc/flyerbase, readOnly: true}]
  volumes: [{name: triggers, configMap: {name: flyerbase-triggers}}]
EOF
  START=$(date +%s)
  until phase=$(kubectl -n $NS get pod "$pod" -o jsonpath='{.status.phase}') && { [ "$phase" = Succeeded ] || [ "$phase" = Failed ]; }; do
    [ $(( $(date +%s) - START )) -lt 600 ] || { kubectl -n $NS describe pod "$pod" || true; fail "replay of $of timed out"; }
    sleep 3
  done
  kubectl -n $NS logs "$pod" >> "$REPORT"
  echo >> "$REPORT"
  kubectl -n $NS delete pod "$pod" --ignore-not-found --wait=false >/dev/null
  if [ "$phase" != Succeeded ]; then
    cat "$REPORT"
    kubectl -n nats exec deploy/nats-box -- nats server report jetstream || true
    kubectl -n nats exec deploy/nats-box -- nats stream report || true
    kubectl -n nats logs -l app.kubernetes.io/name=nats -c nats --tail=30 --prefix || true
    fail "replay of $of failed"
  fi
done

log "report"
cat "$REPORT"
