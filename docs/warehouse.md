# Feeding a data warehouse

A data warehouse can hold every change of the collections you choose, a few minutes after
it was made. It reads the [commit log's archive](archive.md) on object storage. It has no
connection to Postgres or NATS, so a heavy report slows down no app, and there is no
function to write for each collection.

[`deploy/warehouse/duckdb.sql`](../deploy/warehouse/duckdb.sql) does it with
[DuckDB](https://duckdb.org). A [test](../internal/archive/lakehouse/warehouse_test.go) runs
the script in CI, on an S3 store that the archiver wrote to.

## Setting it up

1. Turn the archive on: `archive.enabled` in the environment's values
   ([archive](archive.md#running-it)).
2. Make a key that can only read and list `log/` in the archive's bucket. The rest of the
   bucket has accounts ([everything else in NATS](archive.md#everything-else-in-nats)), so
   give the key no more than that.
3. Load, and load again as often as you need the rows:

   ```sql
   INSTALL httpfs; LOAD httpfs;
   CREATE OR REPLACE SECRET (TYPE s3, KEY_ID '...', SECRET '...',
     ENDPOINT 's3.example.com', URL_STYLE 'path', REGION 'us-east-1');
   SET VARIABLE flyerbase_archive = 's3://fb-acme-prod-log/log/FB_ACME_PROD_DB_DEFAULT';
   SET VARIABLE flyerbase_collections = ['posts', 'comments'];
   .read deploy/warehouse/duckdb.sql
   ```

   ```sh
   duckdb warehouse.db < load.sql   # every five minutes, from cron
   ```

For Cloud Storage, DuckDB has `TYPE gcs` with an HMAC key, and paths that begin with
`gs://`. Our test runs on SeaweedFS, not there.

A collection is named by its last part: `comments` stands for the comments of every post.
One that joins the list later comes with its whole history. On a database with more than one
shard, end the archive's path with `FB_ACME_PROD_DB_DEFAULT_S*`.

A run adds what is new, in one transaction. One that fails adds nothing, and the next one
adds it all.

## What is in it

`flyerbase_changes` has a row for each change, and `flyerbase_documents` the documents as they
are now.

| Column | What |
|---|---|
| `path`, `collection`, `collection_group`, `document_id` | Which document |
| `operation` | `create`, `update`, `delete`, or `erase` |
| `stream`, `seq`, `time` | When. `seq` is the order of the commits in a stream, and there is one stream for each shard |
| `before`, `after` | All fields before and after, as JSON |
| `before_types`, `after_types` | The type of each value that JSON can't tell, by field, such as `{"due": "timestamp"}`: `timestamp`, `bytes`, `reference`, `geopoint` or `double` |
| `changed_by_type`, `changed_by` | Who made the change, such as `user` and a uid |
| `transaction_id` | The same for all changes of one batch or transaction |
| `correlation_id`, `event_id` | What caused it, and the event that functions get |

A table for each collection is a view:

```sql
CREATE VIEW posts AS
  SELECT document_id, data->>'$.title' AS title, (data->>'$.due')::TIMESTAMPTZ AS due
  FROM flyerbase_documents WHERE collection = 'posts';
```

For another warehouse, DuckDB can write what was loaded as Parquet, and most can read that:

```sql
COPY (SELECT * FROM flyerbase_changes WHERE collection_group = 'posts') TO 's3://.../posts.parquet';
```

An engine that reads the archive's files by itself, BigQuery with an external table for
example, has to do what the script does: take only the last revision of a segment (`.r1` after
the range in its name), and a `seq` that is in two segments once. We haven't tested any but
DuckDB.

## How late the rows are

**A change is in the archive at most `archive.maxAge` after its commit**, 5 minutes by
default, and the moment that it takes to write the file. The next load has it. So with a load
every five minutes, a row is there within about ten. The test holds the archiver to this: with
4 seconds, a new document could be read after 4.1 to 4.2 seconds, a load of 0.2 seconds
included.

For rows within a minute, set `archive.maxAge` to `30s` and load every 20 seconds. A shard that
is written to all day then gets about 2,880 files a day, and not 288. For rows within
seconds, use a [Function](functions.md) with a document trigger that writes to the
warehouse, with the event's ID as the key so that a repeated delivery adds nothing.

**When it falls behind.** `flyerbase_archive_age_seconds` is how long the oldest change that
isn't in the archive has waited. The archiver tries again every 5 seconds until it can write,
and skips no change. The alert `FlyerbaseArchiveStale` fires after 30 minutes. To hear of it
sooner, lower `flyerbase:archive_age_limit:seconds` in
[`alerts.yml`](../deploy/observability/prometheus/alerts.yml), to 600 for example. The alert
knows nothing of your loads. Check them where they run, or ask the warehouse how old its newest
change is:

```sql
SELECT max(time) FROM flyerbase_log;
```

## Erased documents

When a document is [erased](erasure.md), its earlier changes go from the archive. The next load
has a row with the operation `erase` and no values, and deletes the document's earlier rows
from `flyerbase_log`. So keep loading after a report is no longer read, or delete the
warehouse.

What you made from the rows is yours to clean: tables and files of your own, and backups of
the warehouse. `SELECT path FROM flyerbase_changes WHERE operation = 'erase'` lists the
documents.
