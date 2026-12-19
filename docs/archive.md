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

A segment is cut every 10,000 events or 5 minutes, whichever comes first. The
gauge `flyerbase.archive.archived_sequence` is the highest archived sequence;
alert when it falls behind the stream's last sequence.

**Retention.** Set the stream's retention so that it always holds more than the
archiver's lag. If the stream drops events before they are archived, the archiver
logs an error and continues from the stream's first event, and the archive has a
gap.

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

The files are a stable, append-only Parquet dataset, so an Iceberg table can
adopt them without copying. With PyIceberg, create a table with the schema above
and register each new segment with `table.add_files([...])`. Engines that read
Hive-partitioned directories (DuckDB, Trino, Spark) can also query the prefix
directly. Analytics never touches the serving path.

## Replay

When the projection supervisor starts a new generation and the stream no longer
holds the log's first events, it replays them from the archive, then reads the
stream from the next sequence ([projections](projections.md)). Atomic batches are
never split during replay. If the archive ends before the stream begins, the
generation does not start and the error says where the gap is.

`flyerbase replay -from-archive` reads the archive too, to check a function
candidate against events the stream no longer holds
([rollouts](rollouts.md#replaying-recorded-events)).
