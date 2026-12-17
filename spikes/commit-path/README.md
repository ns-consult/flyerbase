# Spike: commit path on NATS JetStream

Issue: #8. Validates decisions 2 (log-first) and 3 (NATS JetStream) in
[the spec](../../docs/architecture/spec.md#16-decisions).

## Verdict

**Keep both decisions.** At 2,000 writes/s, the p99 from client write to
"readable in Postgres" is **4.1 ms** (5.8 ms with fsync on every write). That is
well under the 50 ms reopen threshold. Optimistic concurrency per document works:
in 1,000 two-writer races, exactly one writer won every time. Killing the stream
leader with `kill -9` lost no writes and duplicated none, but **stalled writes for
about 4.8 s**. That stall is the main cost to design around.

## What was built

`main.go` is a single Go program, with `cluster.sh` for a local 3-node JetStream cluster.

- **Commit.** Each write is a CloudEvent published to
  `fb.acme.dev.db.default.doc.{collection}.{id}` with
  `Nats-Expected-Last-Subject-Sequence` set to the version the writer last saw and
  `Nats-Msg-Id` set to the event id. The ack's stream sequence is the new document
  version. A stale version is rejected with error 10164.
- **Retries.** Retries reuse the message id, so a publish that committed but lost
  its ack is de-duplicated instead of written twice.
- **Materializer.** A durable pull consumer feeds a loop that takes whatever is
  queued, up to 2,000 events, and applies it in one Postgres transaction. That
  transaction does one multi-row `INSERT ... ON CONFLICT ... WHERE seq < excluded.seq`
  and records the applied sequence. The loop acks only after commit, so replays are
  no-ops.
- **Checks after every run.** Stream message count equals acked unique events, and
  every row in Postgres sits at its subject's last sequence.

## Results

Hardware: 4 vCPU cloud VM, local SSD. All three NATS nodes and Postgres 16 run on
the same VM, so this is pessimistic for CPU and optimistic for network.
NATS server 2.15.4, nats.go 1.56.0, pgx 5.13, stream R3.

| Run | Throughput | Commit p50 / p99 | Commit to readable p50 / p99 / max | Checks |
|---|---|---|---|---|
| 16 writers, 2,000/s | 2,000/s | 0.71 / 1.49 ms | 2.05 / **4.14** / 53 ms | ok |
| 16 writers, flat out | 13,021/s | 1.07 / 4.63 ms | 2.54 / 12.9 / 77 ms | ok |
| 64 writers, flat out | 24,540/s | 2.16 / 9.37 ms | 5.52 / 34.7 / 94 ms | ok |
| 16 writers, 2,000/s, fsync always | 2,000/s | 1.29 / 2.97 ms | 2.81 / **5.81** / 95 ms | ok |
| 16 writers flat out, fsync always | 7,375/s | 1.95 / 6.32 ms | not recorded | ok |
| Failover, 2,000/s target, 30 s | 1,683/s | 0.89 / 2.10 ms, max **4.76 s** | 2.15 / 1,789 / 4,769 ms | ok |
| Conflict, 1,000 two-writer races | | | | exactly one winner each |
| Rebuild 132,546 events into a new table | 92,108 events/s (1.4 s) | | | identical to generation 1 |

Failover run: at 10 s the stream leader was killed with `kill -9`. At 15 s the
materializer was stopped and restarted 2 s later. At 20 s the old leader came back.
80 publishes were retried; every one resolved. No events were lost or
duplicated, and the projection matched the log at the end.

## Findings

1. **The latency target holds with room to spare.** The materializer is the long
   pole, not JetStream. A first version that fetched with a 100 ms wait had a
   commit-to-readable p99 of 179 ms. Draining whatever is already queued, plus one
   multi-row upsert, brought it to 13 ms at the same load. Phase 1's materializer
   (#13) should keep this shape.
2. **Leader failover is a write outage of several seconds.** After `kill -9`, the
   stream's Raft group needed about 4.8 s to elect a new leader, and every write to
   that database waited. Reads from Postgres were unaffected. Mitigations, in order:
   - Use graceful leader stepdown during rolling upgrades, so planned restarts
     don't wait for an election timeout. This needs its own measurement.
   - Set client publish timeouts and retries so that a stall shows up as latency,
     not as errors. The spike already does this.
   - Use more, smaller streams, one per database as the spec says and later
     sharded, so that one failover hits fewer tenants.
3. **Durability setting.** By default JetStream acks once a quorum has the write in
   memory or the OS page cache, and fsyncs on an interval. With
   `sync_interval: always`, write latency at 2,000/s is about 1.5x higher and flat-out
   throughput is roughly halved (13k/s to 7.4k/s). Recommendation: R3 with the default
   interval for dev; make `always` a per-environment setting and measure it on real
   disks before production.
4. **Per-document history needs no extra work.** With `MaxMsgsPerSubject: -1`, the
   stream holds every version of every document, and `GetLastMsgForSubject` answers
   "current version" without touching Postgres. Retention and archiving to object
   storage are still open (the archiver, phase 2 or 3).
5. **Rebuilds are cheap at this size.** Replaying 132k events into a fresh table
   took 1.4 s, which supports projection generations (phase 3).
6. **Error codes.** The per-subject check returns error code 10164, not the
   stream-wide 10071 that nats.go exports as a constant. The Data API should match
   on both.

## Not covered

- Multi-document transactions. JetStream has atomic batch publish in recent
  releases. Check it in #12 or phase 2.
- Separate machines and real network latency between NATS nodes.
- Leader stepdown timing during planned restarts.
- Reads at a minimum sequence (read-your-writes through the Data API). The
  measured "commit to readable" is the wait such a read would have.

## Run it

Needs Go, `nats-server` 2.15+ on the PATH, and a Postgres you can connect to.

```sh
cd spikes/commit-path
./cluster.sh start            # or: ./cluster.sh start sync
go run . -mode conflict
go run . -mode bench -writers 16 -rate 2000 -duration 15s
go run . -mode failover -writers 16 -rate 2000 -duration 30s
go run . -mode rebuild
./cluster.sh stop
```

Use `-pg` to point at Postgres. The default is `postgres://postgres:pg@localhost/fb`.
