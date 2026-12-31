# Commit log archive

The commit log is the record of every change. JetStream keeps it on replicated
volumes, which are fast but have no object storage tier (spec section 7, "Where
state lives"). The archiver copies each database's log to object storage, so the
hot stream can be bounded and projections can still be rebuilt from the first
event. Code lives in [`internal/archive`](../internal/archive).

## Running it

`flyerbase-data -materialize -archive` runs the archiver next to the projection
supervisor. Run it in one replica. It reads S3 credentials from
`S3_ACCESS_KEY_ID` and `S3_SECRET_ACCESS_KEY`. The
[`flyerbase-env` chart](../deploy/charts/flyerbase-env/README.md) runs it as the
single-pod `flyerbase-archiver` Deployment when `archive.enabled` is set.

| Flag | Default | Meaning |
|---|---|---|
| `-s3-endpoint` | `http://seaweedfs-s3:8333` | Any S3-compatible store: SeaweedFS locally, Cloud Storage on GKE ([ADR-0007](adr/0007-object-store.md)). |
| `-s3-bucket` | `fb-{project}-{env}-log` | The archive bucket. Keep it apart from user files. |
| `-archive-prefix` | `log` | Key prefix inside the bucket. |
| `-archive-max-age` | `5m` | The longest an event waits for its copy (chart `archive.maxAge`). |
| `-iceberg` | off | Also register each segment in an Iceberg table (below). |

A segment is cut every 10,000 events or 5 minutes, whichever comes first. What
hasn't been copied is what a loss of every NATS volume takes with it. The
gauge `flyerbase.archive.archived_sequence` is the highest archived sequence;
alert when it falls behind the stream's last sequence.

**Retention.** Bound the stream with [compaction](#compaction), not with
JetStream's age or size limits. Writes read a document's current state and
version from the log, so a limit that drops a document's last event makes an
update return 404, turns a set into a create and lets a create through over a
live document. If the stream drops events before they are archived, the archiver
logs an error and continues from the stream's first event, and the archive has a
gap.

**Restoring.** `flyerbase log restore` writes the log back from the archive,
each event at its old sequence ([runbook](operations.md#all-nats-volumes-lost)).
For it the archiver also keeps `consumers.json` beside the segments: where
each function trigger stood, saved at most every minute. An archiver whose
stream ends before its archive does stops with an error, so a new, empty
stream never mixes with the old one's events.

## Everything else in NATS

With `archive.state.enabled` (on by default with the archive) the archiver
also copies the environment's other streams to the same bucket, under
`state/`: accounts, flags, hosting releases, schedules, tasks and the rest of
the table below. It looks every 5 minutes (`archive.state.every`) and copies
each stream that has changed, whole, as JetStream's own snapshot. A stream
over 64 MiB is copied at most every hour. Older copies are thinned out: every
one of the last hour stays, then one an hour, and after a day one a day for
seven days (`archive.state.keep`). `flyerbase state list` shows the newest of
each stream, and `flyerbase state restore` writes them back
([runbook](operations.md#all-nats-volumes-lost)).

A copy also has each function trigger's place in the stream. With several NATS
servers that place can be a moment behind the events, so after a restore a
trigger may get the last few a second time, with the same event ID.

The bucket then holds account data: emails, names, roles, and tasks'
payloads. Give it no more readers than NATS has.

The gauge `flyerbase.state_backup.age` says for each `stream` how many
seconds ago its copy last had all there was. An
[alert](observability.md#alerts) fires when it passes two hours. A stream that suddenly ends before its copy does
is not copied, and an error in the log says so: that is what a loss looks
like, and the copy is what brings it back.

**What is copied, and what isn't:**

| Where | What | After a loss of every NATS volume |
|---|---|---|
| `DB_*` streams | Documents: the commit logs | Backed up by the archive: `flyerbase log restore` |
| `AUTH` | Accounts, linked identities, roles, disabled accounts, sign-outs | Backed up |
| `CONFIG` | Flag sets and their history | Backed up |
| `HOSTING` | Which release each channel shows. The files are in the storage bucket | Backed up |
| `STORAGE` | Files' metadata and history. The files are in the storage bucket | Backed up |
| `SCHEDULES` | Schedules and what they fired | Backed up; the dispatcher also makes schedules again from its configuration |
| `TASKS`, `TASKIDS` | Tasks waiting and planned, and the IDs taken | Backed up; a task finished since the copy runs again |
| `TOPICS` | Messages published to topics (7 days) | Backed up |
| `MESSAGING`, `MESSAGES` | Devices, topics, push messages and receipts | Backed up |
| `ERASURE` | Requests for erasure | Backed up |
| `AGENTS` | Agents' sessions and model usage (30 days) | Backed up |
| Any other stream of the environment | Such as approvals, deployments and relationships | Backed up |
| `ROLLOUTS`, `SWARMRUNS`, `RUNS` buckets | Rollouts, swarm runs and [runs of jobs](jobs.md) | Backed up |
| `DLQ` | Failed deliveries (14 days) | Lost. Look at them, and send them again, before you replace NATS if you still can |
| `budgets`, `HIBERNATE` and Firestore transaction buckets | Token budgets' counters, the database's last use, transactions in progress | Disposable: they start again from zero |
| Postgres | Projections: documents, indexes, vectors | Rebuilt from the commit log, or [restored](operations.md#restore-postgres-from-a-backup) |
| Object storage | Users' files, hosted files, this archive | Not copied by Flyerbase: use your provider's replication or versioning ([erasure](erasure.md) limits how long old versions may stay) |
| Keycloak's database | People's passwords and links to Google and others, the realm and its signing keys | Not in NATS, so not touched. Its own [daily backup](operations.md#the-identity-providers-database-lost) has to be switched on |

## Compaction

With `-compact` (chart `archive.compaction.enabled`), the archiver pod also
compacts each commit log stream every `-compact-interval` (default 10 minutes).
Below a floor, it removes every event of a document except the document's
latest, and every transaction read check. The latest event stays even when it
is a delete (or an erasure), as a tombstone. The floor is the lowest of:

- one past the archive's highest archived sequence, so every removed event is
  in the archive;
- the oldest event a durable consumer (projection generations, function
  triggers, vector indexes) has not acknowledged, so none of them misses an
  event. A stuck or abandoned durable consumer holds compaction back; the
  compactor logs it as `pinnedBy`, and the `FlyerbaseCompactionStalled` alert
  fires;
- the first event younger than `-compact-keep` (default `168h`), so the stream
  keeps full history for that long for realtime catch-up and replays of recent
  traffic.

| Flag | Chart value | Default |
|---|---|---|
| `-compact` | `archive.compaction.enabled` | off |
| `-compact-keep` | `archive.compaction.keep` | `168h` |
| `-compact-interval` | `archive.compaction.interval` | `10m` |
| `-jetstream-storage` | `nats.storage` | the account limit (chart: `10Gi`) |

A compacted stream holds every document's latest event plus the last
`-compact-keep` of full history, so it grows with the number of live documents,
not with time. Writes behave exactly as before: `Log.Current` and the
per-document version check read each document's latest event, which compaction
never removes. JetStream reclaims the space: in a test, 20,000 events (50 MB) on
three documents left 1.6 MB on disk after one pass.

What it costs:

- **One subject per document in memory.** JetStream keeps an index entry per
  subject, so a stream with millions of live documents needs memory for each.
  [Sharding](scaling.md) (ADR-0013) spreads the documents, and that memory,
  across streams and servers.
- **Work per pass.** A pass reads the headers of the events since the last
  floor and makes two requests per document it saw. After a restart the first
  pass reads the whole stream once.
- **History lives in the archive.** The stream no longer holds old versions. A
  new projection generation replays everything up to the archive's high water
  from the archive, then reads the stream (below); `flyerbase replay
  -from-archive` reads old events from there too. A consumer that reads a
  compacted stream from its start, with no archive, sees each document's
  latest event, which is that document's whole state, and an atomic batch whose
  other members were later overwritten may arrive in part.

**Disk alert.** Every `flyerbase-data` pod reports
`flyerbase_jetstream_storage_used_bytes` (the size of all the account's file
streams, the most one server holds when every stream has a replica on every
server) and `flyerbase_jetstream_storage_limit_bytes` (`-jetstream-storage`, or
the account's limit). `deploy/observability/prometheus/alerts.yml` warns at 75%
and pages at 90%, before JetStream refuses writes at 100%. Keep `nats.storage`
equal to the NATS volume (`deploy/argocd/nats.yaml`, 10Gi).

## Layout

```text
log/FB_ACME_DEV_DB_DEFAULT/date=2026-12-17/00000000000000000001-00000000000000010000.parquet
log/FB_ACME_DEV_DB_DEFAULT/date=2026-12-17/00000000000000010001-00000000000000020000.parquet
```

One directory per stream, partitioned by the day of each segment's first event.
The key carries the segment's sequence range, so the object listing is the
manifest. The archiver resumes after the highest archived sequence, and writing
a range again writes the same key, so it is safe to restart at any time.

Every segment is Parquet, compressed with zstd, with one row per event:

| Column | Type | Meaning |
|---|---|---|
| `seq` | int64 | Log sequence; for document events, the document's version |
| `subject` | string | NATS subject |
| `time` | timestamp (ms) | Event time |
| `type`, `id` | string | CloudEvents type and id |
| `path` | string | Document path, for document events |
| `auth_type`, `auth_id` | string | Who caused the event |
| `correlation_id`, `transaction_id` | string | Causality and atomic batch |
| `event` | JSON | The whole CloudEvent, as stored in the log |

## Analytics with Apache Iceberg

With `-iceberg` (chart `archive.iceberg.enabled`), the archiver registers every
segment it writes in an [Apache Iceberg](https://iceberg.apache.org/) table,
and at start every archived segment the table does not hold yet, so turning it
on later adopts the whole history. Analytics never touches the serving path.

- **Catalog:** Iceberg's SQL catalog in the projection's own Postgres (tables
  `iceberg_tables` and `iceberg_namespace_properties`, created on first use),
  so there is no catalog service to run and the catalog is backed up with the
  database. Table metadata goes under `s3://{bucket}/iceberg`.
- **Table:** `{project}_{env}.log_{database}`, for example `demo_dev.log_default`,
  with the columns of the schema above. Segments are added in place, with no
  copy, through [iceberg-go](https://github.com/apache/iceberg-go)'s
  `AddDataFilesByPath`. One segment is one commit, so the table gets a snapshot
  every few minutes at most, not one per event.
- **Reading it:** any engine that speaks Iceberg's JDBC (SQL) catalog, such as
  Spark or Trino, pointed at the same Postgres and bucket. DuckDB's `iceberg`
  extension can read a table's current metadata file directly with
  `iceberg_scan('s3://{bucket}/iceberg/.../metadata/{n}.metadata.json')`; the
  path is in `iceberg_tables.metadata_location`.

Engines that read Parquet files can also query the archive directly, without the table
and without a connection to Postgres: [a data warehouse](warehouse.md) has a tested
script that loads the changes of chosen collections.

## Replay

When the projection supervisor starts a new generation with the archive
configured, it replays everything up to the archive's high water from the
archive, then reads the stream from the next sequence
([projections](projections.md)). That covers a stream that no longer holds the
log's first events and a compacted one. Atomic batches are
never split during replay. If the archive ends before the stream begins, the
generation does not start and the error says where the gap is.

`flyerbase replay -from-archive` reads the archive too, to check a function
candidate against events the stream no longer holds
([rollouts](rollouts.md#replaying-recorded-events)).

## Sharded databases

A database with more than one shard (ADR-0013, [scaling](scaling.md)) runs
one archiver per shard stream, so each shard's segments live under
`{prefix}/FB_{P}_{E}_DB_{D}_S{k}/`, and each shard's projection materializer
replays its own segments. Every shard's archiver registers its segments in
the database's one Iceberg table; a commit that loses a race with another
shard's is rebuilt from the table as it is now. `seq` is then a shard's own
sequence, so it repeats across shards: the shard is in `subject`
(`...db.{d}.shard.{k}.doc...`), and `seq * shards + k` is the document
version clients see.
