#!/bin/sh
# Uploads /work/keycloak.dump as identity/keycloak-Mon.dump and so on: seven
# files, each replaced a week later, so that no copy outlives an erasure.
set -eu
key="identity/keycloak-$(LC_ALL=C date -u +%a).dump"
# The keys come through a file descriptor, so that they are in no argument.
printf 'user = "%s:%s"\n' "$S3_ACCESS_KEY_ID" "$S3_SECRET_ACCESS_KEY" |
  curl -K - --aws-sigv4 "aws:amz:$S3_REGION:s3" --fail-with-body -sS --retry 5 --retry-connrefused \
    -T /work/keycloak.dump "$S3_ENDPOINT/$S3_BUCKET/$key"
echo "wrote $key"
