#!/bin/sh
# Writes Keycloak's database to /work/keycloak.dump. PG* names the database.
set -eu
pg_dump --format=custom --no-owner --no-privileges --file=/work/keycloak.dump
# A dump that can't be read isn't one, nor is one of a database that Keycloak
# hasn't set up.
pg_restore --list /work/keycloak.dump | grep -q ' TABLE DATA public user_entity ' || {
  echo "the dump has no users table: is this Keycloak's database?" >&2
  exit 1
}
ls -l /work/keycloak.dump
