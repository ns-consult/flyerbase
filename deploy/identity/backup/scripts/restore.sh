#!/bin/sh
# Writes /work/keycloak.dump into the database, all of it or nothing. Keycloak
# must not run.
set -eu
others=$(psql -XAtc "select count(*) from pg_stat_activity where datname = current_database() and usename = current_user and pid <> pg_backend_pid()")
[ "$others" = 0 ] || {
  echo "$others connections to the database are open: stop Keycloak first" >&2
  exit 1
}
pg_restore --clean --if-exists --no-owner --no-privileges --single-transaction --exit-on-error \
  --dbname="$PGDATABASE" /work/keycloak.dump
echo "restored: $(psql -XAtc 'select count(*) from realm') realms, $(psql -XAtc 'select count(*) from user_entity') users"
