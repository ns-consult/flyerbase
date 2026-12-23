# SlateDB projection spike (#425)

Can the projection live in [SlateDB](https://slatedb.io), an embedded
key-value store that writes straight to object storage, instead of CNPG
Postgres? This spike runs the same workload through a small SlateDB
projection and through the Postgres one, on one 4-core container.

**Recommendation: keep Postgres (ADR-0009 unchanged), and don't build a
SlateDB projection now.** SlateDB writes fast and opens from object storage
in well under a second, which is the scale-to-zero story we want. But it is
a key-value store with one writer. Every query feature the Data API has
today (composite indexes, rules as SQL filters, collection groups,
aggregates, vector search) would have to be rebuilt on top of it, and the
other `flyerbase-data` replicas would read 100 to 280 ms behind the writer.
CNPG hibernation (#184) already takes an idle env's compute to zero. What
SlateDB would add is a faster wake: under a second, where Postgres takes
tens of seconds and answers `503` in the meantime. That is not worth a second
query engine.

## What was built

- `slate.go`: a projection over SlateDB's official Go binding (uniffi, cgo).
  A document is the key `d/{path}`, and its value is the stored row as JSON.
  `m/applied` holds the last applied log sequence. One materializer batch is
  one `WriteBatch`, so the documents and the applied position change together,
  as they do in one Postgres transaction. A query is a prefix scan of the
  collection with the filter applied in Go. There is no other way without
  maintaining index keys ourselves.
- `pg.go`: the Postgres projection as `flyerbase-data` runs it. It uses the
  real `projection.Store` for gets and queries, and the materializer's upsert
  for writes.
- `main.go`: the workload. It has 300 batches of 100 changes to one collection:
  the first 10,000 documents are new, then each batch is half new and half
  updates, ending at 20,000 documents. It then does 2,000 random gets, an
  equality query (`owner == "u7"`, 40 matches, no index), and a reopen from
  object storage. `-s3-delay` puts a proxy in front of SeaweedFS that adds a
  delay to every object store request, to model S3's first-byte latency.

## Results

These were measured on SeaweedFS 4.58 on the same container, with
SlateDB at commit 786e8ee (0.18.x) and default settings: 100 ms WAL flush and
an in-memory block cache.

| | SlateDB, local S3 | SlateDB, S3 + 20 ms per request | Postgres 16 |
| --- | --- | --- | --- |
| Apply, not waiting for storage | 159k changes/s (batch p50 0.6 ms) | 192k changes/s | 43k changes/s (batch p50 2.2 ms) |
| Apply, waiting for each batch to be durable | 988 changes/s (batch p50 101 ms) | 991 changes/s | (each transaction is durable) |
| Get, warm | p50 10 µs, p99 50 µs | p50 10 µs | p50 90 µs, p99 170 µs |
| Open an existing database (wake from zero) | 30 ms | 500 ms | tens of seconds (CNPG pod start, see docs/projections.md) |
| Get, first reads after open | p50 1.2 ms, p99 2.6 ms | p50 23 ms, p99 46 ms | n/a |
| Query over 20,000 documents, no index | first 112 ms, p50 74 ms | first 124 ms, p50 75 ms | first 7 ms, p50 5 ms |
| Second replica sees a write (`DbReader`, 100 ms poll) | p50 100 ms | p50 274 ms | at once (shared database) |

Notes on the numbers:

- **Writes.** A projection doesn't need to wait for durability. The commit
  log is the source of truth, and the applied position is in the same batch
  as the documents, so a crash loses both together and the materializer
  re-applies from the last durable position. Waiting caps each batch at the
  100 ms flush interval.
- **Queries.** Without the block cache and read-ahead
  (`ScanOptions{CacheBlocks, ReadAheadBytes}`), every cold scan fetched each
  block again. The p50 was 1.2 s on local S3 and 16 s with 20 ms per request.
  Postgres answers the same query from a sequential scan more than ten times
  faster, before any index.
- **Replicas.** SlateDB has one writer. Every other `flyerbase-data`
  replica would open a `DbReader`, which sees only what reached object
  storage. Strong reads (#318) and `minVersion` reads would have to go to
  the writer, or wait about one flush plus one poll.

## Cost for an idle-heavy project

- **Postgres with hibernation.** An idle env costs its volume (a few dollars
  a month for 10 Gi of pd-balanced) and no compute. A running env costs the
  CNPG pods.
- **SlateDB.** At rest it costs the objects ($0.02 per GB-month on GCS or S3)
  and nothing else. While a reader runs, though, it polls the manifest and
  WAL. At a 100 ms poll that is 10 GETs a second, about 26 million a month.
  At $0.40 per million on S3, that is about $10 a month for each idle reader.
  At a 1 s poll it is about $1. So SlateDB only saves money if the services
  that hold it also stop when idle, which is the same job hibernation does
  for Postgres today.

## What adopting it would take

- **A projection interface.** There isn't one today. `projection.Store` is
  Postgres, and nine packages use it directly: dataapi through the store,
  erasure, rules entities, the emulator, the CLI, and vectors. The query
  compiler emits SQL.
- **The query engine.** Index keys maintained in each write batch,
  composite indexes, cursors, collection groups, aggregates, and rules
  filters as scans. That is ADR-0009's job done again.
- **Single-writer routing.** The materializer and every read that must
  see the latest write would go to one process, with readers on the other
  replicas.
- **The build.** cgo and a Rust library built from source, because the
  releases carry no prebuilt library for the Go binding. The binding is
  pre-1.0, and its API has changed between minor versions.

Where it could still fit: a small-project tier where one `flyerbase-data`
process embeds the projection, data is small, and queries are mostly gets.
Revisit it together with #119 (many projects sharing a cluster), if
idle cost per project becomes the problem.

## Run it

```bash
eval "$(hack/slatedb-spike/setup.sh)"        # clone SlateDB, build the library
weed server -dir=/tmp/weed -s3 -s3.port=18333 -s3.config=hack/seaweedfs-s3.json -volume.max=100 &
echo "s3.bucket.create -name slatespike" | weed shell -master=localhost:9333
cd hack/slatedb-spike && go build -o /tmp/slatespike .
/tmp/slatespike -pg postgres://postgres@localhost:5432/fb   # local S3, with Postgres
/tmp/slatespike -pg= -s3-delay 20ms                          # model S3 latency
/tmp/slatespike -pg= -durable                                 # wait for each batch
```

The module is separate from the main one (it needs cgo and the SlateDB
library), so `go build ./...` and CI don't build it.
