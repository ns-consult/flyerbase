# Scaling

Every append to a database goes through the leader of that database's one
JetStream stream (spec, "Writing"). That keeps transactions simple and
correct, and it caps write throughput per database. Sharding a database
across streams is the scale-out path in phase 6 (epic #27). This page is
how to measure the ceiling before and after any change to it.

## Measure write throughput

`flyerbase bench writes` creates documents over the Data API with a number
of concurrent writers, then reads the last one with `minVersion` to time how
far the projection trails the last acknowledged write.

```sh
flyerbase bench writes \
  -url https://data.dev.example.com -token "$TOKEN" \
  -collection bench -doc '{"owner":"bench-user"}' \
  -n 5000 -c 64 -json
```

- `-token` must belong to a caller the collection's rules let create.
  `-doc` gives the fields every document starts from, so the writes pass
  those rules. Use a collection kept for benchmarks: the documents stay.
- `-c` is the number of writers. Run it at 1, 16 and 64: throughput that
  stops rising while latency climbs is the ceiling.
- The report gives writes per second, latency p50, p95, p99 and max,
  errors by HTTP status, and the projection catch-up time. A `429` or `503`
  count means a limit or overload was hit before the log was.

Against the emulator (`flyerbase-emulator -rules ... -types posts=Post`,
token = base64url of `{"sub":"alice"}`) the command is the same with
`-url http://127.0.0.1:8090`.

## First numbers

The emulator on a 4 core cloud container, 2,000 documents of about 200
bytes, Postgres 16 on the same machine:

| Writers | Writes/s | p50 ms | p99 ms | Projection catch-up |
|---|---|---|---|---|
| 1 | 1,201 | 0.8 | 1.6 | 2 ms |
| 16 | 6,086 | 2.4 | 6.3 | 1 ms |
| 64 | 8,899 | 6.4 | 16.2 | 3 ms |

These are not the numbers of a real environment. The emulator runs one
JetStream server in process, so no publish waits for two other replicas to
acknowledge, and no request crosses a network or the gateway. Expect a
three replica stream to be slower for single writes, and much faster for
[transactions](#transactions-need-three-nats-servers). Run the bench against a
preview environment for numbers you can plan with, and record them here.

`flyerbase-emulator -shards 4` runs a sharded database the same way,
including realtime listeners over SSE. On one in-process server sharding buys
nothing: in one run on the same container, 16 writers did 3,717 writes/s with
one shard and 2,622 with four, and 64 writers did 4,859 and 4,153. Shards pay
off when each stream's leader sits on a different server and waits on its own
replicas, so measure them on a three server cluster.

## Transactions need three NATS servers

With one NATS server a database takes about 400 transactions a second, however many
documents they are on. With three it took 17,000 on the same machine:

| Commits a second | Writers | One server | Three servers |
|---|---|---|---|
| A single write | 4 | 29,000 | 12,000 |
| | 64 | 61,000 | 36,000 |
| A transaction or batch of two writes | 4 | 395 | 6,500 |
| | 64 | 430 | 17,000 |

This is the commit log alone, without the data service and without a network between the
servers, on one 4 core cloud container. Measure yours with
`go test ./internal/commitlog -run '^$' -bench Commits -benchtime 3000x -cpu 4`.

The reason is in NATS (2.15.4). It sets the messages of a transaction aside until the commit.
A stream with one replica has nobody else who could remember them, so the server makes a
directory for each transaction, flushes it to disk and removes it, one transaction after
another: about 2.5 ms each here. A replicated stream keeps them in memory, since the other
servers have the commit.

So the [minimal install](install-minimal.md) and the emulator have this limit. Writes to
one document each, without a transaction, don't. Shards on the same server each have a
stream of their own; whether that raises the limit isn't measured.

## Transactions on one document

Nothing is locked: of two transactions that read and change the same document,
the later commit loses and its function runs again. So a document that many
transactions change at once costs attempts and time.

With the Firebase Admin SDK for Node and its default options (5 attempts),
through the Firestore endpoint, on a commit log with three replicas. The three
NATS servers, Postgres and the test ran on one 4 core cloud container, five
runs ([`contention.test.mjs`](../test/firebase-sdks/contention.test.mjs), on
every pull request):

| Transactions started at once | Attempts, p50 | Attempts, max | p50 s | p99 s |
|---|---|---|---|---|
| 50, each reads and changes the one document | 2 | 3 to 4 | 1.2 to 1.5 | 3.5 to 6.1 |
| 20, each also reads 100 documents with a query | 2 | 3 to 4 | 1.0 to 1.6 | 2.7 to 5.8 |
| 100, as the first (one run) | 3 | 4 | 2.3 | 5.8 |

All of them committed. With 200 at once (one run) not all did: at least one ran
five times and failed. Most of the time is the SDK's own wait before it runs a
function again, a second or more. A network between the servers makes each
commit take longer, so expect more attempts there.

`flyerbase bench transactions` measures an environment of your own over the
Data API, with the Go SDK's transactions. `-reads` is how many more documents
each one reads, and `-attempts` how often it may run:

```sh
flyerbase bench transactions \
  -url https://data.dev.example.com -token "$TOKEN" \
  -collection bench -doc '{"owner":"bench-user"}' -n 200 -c 16
```

The emulator on the same container, 200 transactions that all change one
document, where each worker starts the next as soon as one is done:

| At a time | Attempts allowed | Committed | Attempts, p50 | Attempts, max | p50 ms | p99 ms |
|---|---|---|---|---|---|---|
| 1 | 5 | 200 | 1 | 1 | 6 | 17 |
| 16 | 5 | 192 | 1 | 5 | 7 | 954 |
| 64 | 5 | 166 | 3 | 5 | 437 | 1,926 |
| 64 | 10 | 200 | 3 | 8 | 385 | 2,688 |

A constant stream of transactions on one document is harder than a burst: a new
one gets in while those that lost wait. Allow more attempts for such a
document. If it is only a sum or a count, use `increment`, which needs no
transaction and never loses, or keep the count in several documents.

## Turn on sharding

Set the shard count when the database is created, and never change it
afterwards (resharding is a replay into a new database, ADR-0013):

```yaml
data:
  shards: 4   # a power of two; flyerbase-data -shards=4
```

What works today with more than one shard:

- Every write goes to the stream of its top-level document's shard,
  `FB_{P}_{E}_DB_{D}_S{k}`, so writes to different top-level documents
  no longer queue on one leader.
- Versions stay numbers: `seq * shards + shard`. With one shard that is the
  plain sequence, so clients do not change.
- A batch or transaction must stay inside one top-level document and its
  subcollections; one that spans shards is a 400.
- Each projection generation runs one materializer per shard, and a read
  with `minVersion` waits on the shard its version names.
- The log archive runs one archiver per shard. Segments are keyed by the
  shard's stream, `{prefix}/FB_{P}_{E}_DB_{D}_S{k}/...`, and a new
  generation replays each shard from its own segments.
- Vector indexes run one indexer per shard into the same index, so
  `POST /v1/search` finds documents of every shard.
- The dispatcher runs each document trigger (Functions and agents) as one
  consumer per shard, `{trigger}_s{k}`. The function's `concurrency`,
  `maxAckPending` and `rateLimit` are split between the shards, and an
  `ordered` trigger is ordered per top-level document tree.
- Realtime: a document listener follows its document's shard; a query
  listener follows every shard and resumes from one position per shard, over
  SSE and the WebSocket ([realtime](realtime.md#sharded-databases)).
- The Iceberg table over the archive takes every shard's segments
  ([archive](archive.md#sharded-databases)).

`flyerbase replay -shards N` replays a document trigger from every shard,
sharing `-limit` between them; start the slice with `-from-time`, since each
shard has its own sequence. A query's `minVersion` waits on
one shard only; a session that writes to several shards and then queries
should pass the version of the write it needs to see, or ask with
`consistency=strong`. The next page of a query takes the `positions` of the
one before it as `minPositions` ([Queries](data-api.md#queries)).

## What sharding would change

The proposal is [ADR-0013](adr/0013-commit-log-sharding.md).

- A database would map to several streams by document path hash, each
  with its own leader, so writes to different shards no longer queue on
  one leader.
- Single document writes and batches inside one shard keep today's
  guarantees. A batch or transaction across shards needs a coordinator,
  which is the main design question.
- Projections and realtime would read several streams and merge them, so a
  version would become a vector of per shard sequences, or the read path
  would wait on each shard it touched.

This bench is how the design will be judged: the 64 writer number should
rise with the shard count while the 1 writer latency stays where it is.
