#!/usr/bin/env bash
# Pulls an image, for CI:
#
#   hack/docker-pull.sh <image>
#
# It tries five times, a little later each time: a registry's short failure
# would otherwise fail the whole run.
set -euo pipefail

for wait in 5 10 20 40 0; do
  docker pull -q "$1" && exit 0
  echo "docker-pull: no $1 yet" >&2
  sleep "$wait"
done
exit 1
