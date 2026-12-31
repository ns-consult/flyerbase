#!/usr/bin/env bash
# Runs the collectors of deploy/observability/collector and collector-google-cloud, as
# the programs in the images that they name, between a service and a stand-in for the
# backend. FLYERBASE_TEST_COLLECTOR and FLYERBASE_TEST_COLLECTOR_GOOGLE name the programs
# if they are there already.
set -euo pipefail
cd "$(dirname "$0")/.."
DIR=deploy/observability
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT
program() { # image, name
  local id
  id=$(docker create "$1")
  docker cp -q "$id:/$2" "$WORK/$2"
  docker rm "$id" >/dev/null
}
if [ -z "${FLYERBASE_TEST_COLLECTOR:-}" ]; then
  program "$(sed -n 's/^ *image: *//p' $DIR/collector/collector.yaml)" otelcol-k8s
  export FLYERBASE_TEST_COLLECTOR=$WORK/otelcol-k8s
fi
if [ -z "${FLYERBASE_TEST_COLLECTOR_GOOGLE:-}" ]; then
  program "$(sed -n 's/^ *newName: *//p' $DIR/collector-google-cloud/kustomization.yaml):$(sed -n 's/^ *newTag: *//p' $DIR/collector-google-cloud/kustomization.yaml)" otelcol-contrib
  export FLYERBASE_TEST_COLLECTOR_GOOGLE=$WORK/otelcol-contrib
fi
# The whole files, with what the test leaves out since it needs a cluster.
BACKEND_ENDPOINT=https://backend.example BACKEND_AUTHORIZATION=none "$FLYERBASE_TEST_COLLECTOR" validate \
  --config=$DIR/collector/collector.yml --config=$DIR/collector/backend.yml
GOOGLE_CLOUD_PROJECT=my-project "$FLYERBASE_TEST_COLLECTOR_GOOGLE" validate \
  --config=$DIR/collector/collector.yml --config=$DIR/collector-google-cloud/backend.yml
go test -count=1 -run '^TestCollector$' -v ./internal/telemetry
