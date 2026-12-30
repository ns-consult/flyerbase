# Projections: rebuild, compare and switch

The commit log is the source of truth ([ADR-0002](adr/0002-log-first-persistence.md)).
The Postgres projection that serves reads and queries
([ADR-0009](adr/0009-projection-store-postgres-jsonb.md)) can be rebuilt from it
at any time. Each rebuild is a new **generation**: its own table, `docs_gN`, fed
by its own durable JetStream consumer, `projection-gN`. The view `documents`
points at the live generation, so switching is one transaction and readers never
see a half-built projection. This is blue-green deployment for data.

Composite indexes need none: they [follow the index file](data-api.md#queries). Use a new
generation to recover from a projection bug, or
check that the projection still matches the log.

## Who does what

- **`flyerbase-data -materialize`** runs a supervisor that keeps one materializer
  per active or scratch generation, builds the declared indexes on each, and
  removes generations marked for dropping. It notices changes within two seconds.
  Every `flyerbase-data` pod runs one, but only one pod applies a generation
  (or shard) at a time: it holds a Postgres advisory lock on the connection it
  applies with, and the others wait for it. See [consistency](consistency.md).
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
   when the old generation is the broken one. `rebuild -force` does both,
   and is the only way with `-shards` above 1.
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

## A copy of an earlier time

After a bad deploy or a mistaken bulk write, build a copy of the database as it was
before, look at what is different, and copy documents back:

```sh
flyerbase projection copy -at 2026-12-30T09:00:00Z -from-archive
# generation 3 is the copy: 9120 documents out of 48211 events, in 2.6s
#   the last event in it is 48211, of 2026-12-30T08:59:58.120Z; the next one is 48212, of 2026-12-30T09:00:03.4Z

flyerbase projection diff 3 posts            # changed, gone or new since then
flyerbase projection copy-back 3 posts -dry-run
FLYERBASE_TOKEN=$TOKEN flyerbase projection copy-back 3 posts -url https://data.example.com
flyerbase projection drop 3
```

**What a copy is.** A generation of its own beside the live one, in the table
`docs_g3`. The command builds it from the [archive](archive.md) and the log.
Nothing about the live database, its projection or its consumers changes, except that
Postgres has the work and needs the room for one more table. The copy doesn't follow the
log and can never go live. For questions that `diff` doesn't answer, query the table with
SQL (`WHERE NOT deleted`).

**Where it is cut.** Before the first event in the log that is younger than the time. Events
have the clocks of the pods that wrote them, so around the time itself a few
milliseconds can go either way. The command prints the two events beside the cut. If it has to be exact,
give the sequence of the last event instead, with `-at-seq` (on a database with one
shard). An atomic batch that began in time is in the copy as a whole. On a sharded
database (`-shards N`) each shard is cut by itself.

**Copying back.** Paths are collections (`posts`), documents (`posts/p1`), and with
`-below` all that is under them. Each document that is different is written through the
Data API with your token. So the rules have to let you, triggers and listeners see ordinary
writes, and `flyerbase data history` shows who did it. A document that somebody changes
between the comparison and the write stays as it is and is reported, and the command
ends with an error. What is new since the copy stays, unless you add `-delete-new`. Documents are written
one by one: copying back isn't one atomic change.

**How far back.**

- With the archive on, to the first event that it holds. Nothing in Flyerbase deletes
  archived events but an erasure. Without `-from-archive`, a log that was
  [compacted](archive.md#compaction) is refused, since old versions are missing.
- Without an archive, to the first event of the log. If documents were
  erased, the log has gaps. The command stops there until you confirm with `-erased-ok`
  that this is the reason.
- What was [erased](erasure.md) is in no copy. An erasure also takes the documents out of
  the copies that there are.
- A database that lives only in a Postgres backup can be
  [restored to a time](operations.md#restore-postgres-from-a-backup), too. That gives a
  second Postgres cluster to query with SQL. Don't point the environment at it to go
  back in time: the projection then catches up to the present state.

**How long it takes.** Every event up to the time is read once. On a machine with 4 cores,
300,000 events of 50,000 documents with about 500 bytes each took 15 seconds, from the
log as well as from an archive in memory, and the table took 225 MB. A real archive adds the time to download it.

## Hibernation

An idle env doesn't need its projection database running. With
`postgres.hibernate.enabled` in the env chart, `flyerbase-hibernate` stops
the database pods once there have been no Data API or realtime requests for
`postgres.hibernate.idle` (30 minutes by default). It starts them again on
the next request ([#184](https://github.com/ns-consult/flyerbase/issues/184)).
It uses CloudNativePG's declarative hibernation: the `cnpg.io/hibernation`
annotation on the Cluster removes the pods and keeps the volumes.

- **Activity.** The data and realtime services, run with `-hibernate`, stamp
  the `activity` key of the `FB_{PROJECT}_{ENV}_HIBERNATE` bucket at most
  every 15 s. Health checks, metrics and the materializer don't count.
- **While it sleeps.** Writes still succeed, because they are checked
  against the commit log and appended to it. Reads and queries answer `503`
  with `Retry-After: 15`, and the request that got that answer wakes the
  database. A pod that starts while the database sleeps serves at once and
  migrates and starts its materializers when the database is back.
- **Waking.** Postgres takes about as long as a pod start (tens of seconds
  on kind). The materializer then catches up from the log, so a read with
  `minVersion` sees every write made while the database slept.
- **The controller** keeps no state of its own: a restart gives a running
  env a full idle period and never wakes a sleeping one. Its Role can only
  get and patch the release's own Cluster.
- **Turning it off.** With `postgres.hibernate.enabled` false the chart sets
  `cnpg.io/hibernation: "off"` on the Cluster, so a database that was asleep
  when hibernation was turned off starts again. The annotation is then owned
  by `flyerbase-hibernate` (its field manager), so a `helm upgrade` that turns
  hibernation off while the database sleeps needs `--force-conflicts` to
  take it back.

The e2e test (`hack/e2e.sh`, step "hibernation") turns this on with a
one-minute idle time. It waits for the database to stop, writes while it
sleeps, then reads the write back after waking it.
