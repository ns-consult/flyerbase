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
three replica stream to be slower per write. Run the bench against a
preview environment for numbers you can plan with, and record them here.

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
