#!/usr/bin/env bash
# Checks Prometheus' configuration and alerting rules, and runs the rules'
# tests (deploy/observability/prometheus). Uses promtool if it is installed,
# and otherwise the one in the image that the deployment names.
set -euo pipefail
cd "$(dirname "$0")/../deploy/observability/prometheus"
promtool=(promtool)
if ! command -v promtool >/dev/null; then
  image=$(sed -n 's/^ *image: *\(quay.io\/prometheus\/prometheus:.*\)$/\1/p' prometheus.yaml)
  promtool=(docker run --rm -v "$PWD:/etc/prometheus:ro" -w /etc/prometheus --entrypoint promtool "$image")
fi
# Not the files the configuration names: they are only there in the pod.
"${promtool[@]}" check config --syntax-only prometheus.yml
"${promtool[@]}" check rules alerts.yml
"${promtool[@]}" test rules alerts_test.yml
