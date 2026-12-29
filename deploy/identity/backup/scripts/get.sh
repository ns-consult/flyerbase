#!/bin/sh
# Downloads the file $DUMP to /work/keycloak.dump.
set -eu
printf 'user = "%s:%s"\n' "$S3_ACCESS_KEY_ID" "$S3_SECRET_ACCESS_KEY" |
  curl -K - --aws-sigv4 "aws:amz:$S3_REGION:s3" --fail-with-body -sS --retry 5 --retry-connrefused \
    -o /work/keycloak.dump -D /work/headers "$S3_ENDPOINT/$S3_BUCKET/identity/$DUMP"
echo "$DUMP is from:"
grep -i '^last-modified' /work/headers
