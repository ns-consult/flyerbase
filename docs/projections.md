# Projections: rebuild, compare and switch

The commit log is the source of truth ([ADR-0002](adr/0002-log-first-persistence.md)).
The Postgres projection that serves reads and queries
([ADR-0009](adr/0009-projection-store-postgres-jsonb.md)) can be rebuilt from it
at any time. Each rebuild is a new **generation**: its own table, `docs_gN`, fed
by its own durable JetStream consumer, `projection-gN`. The view `documents`
points at the live generation, so switching is one transaction and readers never
see a half-built projection. This is blue-green deployment for data.

Use a new generation to change index layouts, recover from a projection bug, or
check that the projection still matches the log.

## Who does what

- **`flyerbase-data -materialize`** runs a supervisor that keeps one materializer
  per active or scratch generation, builds the declared indexes on each, and
  removes generations marked for dropping. It notices changes within two seconds.
- **`flyerbase projection`** changes the generations table and waits. It needs
  the Postgres URL (`-pg` or `FLYERBASE_PG_URL`) and NATS (`-nats` or
  `FLYERBASE_NATS_URL`), plus `-project`, `-env` and `-database`.

## Runbook

```sh
flyerbase projection status
# GEN  LIVE  STATE   APPLIED  LAG  CREATED
# 1    *     active  48211    0    2026-12-17T20:01:12Z

flyerbase projection rebuild
# building generation 2 from the log (live is 1)
# COLLECTION  GEN 1  GEN 2  MATCH
# posts       9120   9120   true
# compared at log sequence 48230: 0 collections differ
# generation 2 is live; generation 1 keeps materializing for rollback

flyerbase projection switch 1     # roll back, if needed
flyerbase projection drop 1       # when generation 2 has proven itself
```

1. `rebuild` creates the next generation and waits until it has applied
   everything the log held when it started.
2. It compares the new generation with the live one: per collection, the row
   count and a checksum of every live document's path, version and data, read in
   one snapshot in which both generations have applied the same log sequence.
   Under steady writes the two line up as soon as writes pause; `-timeout` bounds
   the wait.
3. If every collection matches, it switches. `-no-switch` stops after the
   comparison. `switch <gen> -force` switches without comparing, for example
   when the old generation is the broken one.
4. The previous generation keeps materializing, so `switch` back is instant.
   `drop` stops its materializer, deletes its consumer and its table. The live
   generation cannot be dropped.

## Scratch replays

```sh
flyerbase projection replay -from-seq 48000
flyerbase projection replay -from-time 2026-12-17T19:00:00Z
```

A scratch generation replays only part of the log, so it holds the documents
written from that point on, at their latest version. Query its table directly
to see what changed. It can never go live. Drop it when done. A new active generation replays events the
stream no longer holds from the [log archive](archive.md).
