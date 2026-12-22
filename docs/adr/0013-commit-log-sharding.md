# ADR-0013: Shard a database's commit log by top-level document

| | |
|---|---|
| Status | Proposed |
| Date | 2026-12-22 |
| Deciders | Nick (cross-shard transactions), backlog routine (draft) |
| Issue | #257 |

## Context

Every append to a database goes through the leader of its one JetStream
stream ([spec, writing](../architecture/spec.md)). A document's version is
its commit sequence in that stream, the projection records one applied
sequence, `minVersion` waits on that one number, and realtime reads one
stream. Batches and transactions are JetStream atomic batches, with read
checks for transaction reads ([ADR-0002](0002-log-first-persistence.md),
issue #107).

`flyerbase bench writes` ([scaling](../scaling.md)) measures the ceiling.
Phase 6 (epic #27) needs a way past it that keeps today's guarantees for
the common case. The hard constraint: a JetStream atomic batch commits to one
stream only. I found no NATS release that commits across streams.

## Decision

A database gets a fixed shard count `S` (a power of two, default 1) chosen
when it is created. Shard `k` is its own stream,
`FB_{P}_{E}_DB_{D}_S{k}`, with `S = 1` keeping today's stream name and
subjects, so nothing changes for existing databases.

- **Shard key: the top-level document.** A path's shard is
  `hash(collection/id) mod S` of its first two segments, so a document and
  all its subcollections share a shard. Single document writes, and any
  batch or transaction inside one top-level document's tree, keep today's
  atomic batch path unchanged.
- **Versions carry their shard.** The API keeps one number per version:
  `seq * S + shard`, which is the plain sequence when `S = 1`, so
  `If-Match`, `minVersion`, the web SDK and the OpenAPI document keep
  numeric versions. A document's versions still only grow, and a version
  of another shard never matches. A query's `minVersion` waits on the shard
  its version names; a vector token, one sequence per shard the session
  wrote to, is the follow-up for sessions that write to several shards.
  (First drafted as a `{shard}.{seq}` string; numbers avoid changing every
  client.)
- **Projection and realtime** run one materializer and one log reader per
  shard. A projection is caught up to a token when every shard named in it
  is. Changes from different shards have no total order, which Firestore
  does not promise across documents either.
- **Cross-shard batches and transactions: decision for Nick, see below.**
  Until it is made, `S > 1` rejects them with 400.
- **Resharding** is a projection-style blue-green: create a database
  generation with the new `S`, replay the log into it, compare, cut writes
  over. No online split.

### Cross-shard batches and transactions (open)

1. **Reject (recommended to start).** Atomicity only inside one top-level
   document tree. Apps that need more keep `S = 1`. Simple, honest, and
   the data layout guidance becomes "put what changes together under one
   document".
2. **Two-phase commit through a coordinator stream.** The Data API writes an
   intent to `FB_{P}_{E}_DB_{D}_TX`, appends a prepared message with read
   checks to each shard, then a commit or abort record. Readers hide
   prepared writes until the commit record lands, and a recovery job
   finishes or aborts stuck intents. Full Firestore semantics, at the cost
   of a second write path, slower cross-shard writes, and a recovery
   process that must be right.
3. **Single shard per transaction by routing.** Let apps declare a shard
   key per collection (for example `orders` by `customerId`) so related
   documents co-locate. Fewer cross-shard cases, but still needs 1 or 2 for
   the rest.

### Realtime on a sharded database (designed 2026-12-22)

Realtime is the last consumer that assumes one sequence: a snapshot is
consistent with one `readAt`, every event id is a log sequence and is the
resume token, and each gateway replica runs one shared log reader (the hub).
With `S > 1` the position becomes a vector, one sequence per shard. Nothing
changes for `S = 1`.

- **Document listeners need no protocol change.** A document lives in one
  shard `k`, so the listener reads only that shard. `readAt`, `position`
  and event ids are that shard's API versions, `seq * S + k`, the same
  numbers as the document's `version`. A resume token is decoded the same
  way. A token of another shard cannot come from this listener, so it is
  refused with 400.
- **Query listeners carry a vector.** The position is `P[0..S-1]`.
  - The resume token is the sequences joined by dots, such as `12.0.7.30`.
    SSE ids are opaque strings, so `Last-Event-ID` carries it unchanged, and
    the WebSocket `resumeAfter` takes a string as well as a number.
  - `snapshot` and `sync` add `positions: [P0, ..., P(S-1)]`. `readAt` and
    `position` stay numbers for old clients and hold the conservative
    `min(P) * S`: every write at or below it is in the view. A client that
    knows `positions` treats version `v` as included when
    `floor(v / S) <= positions[v mod S]`, which is exact. The web SDK's
    pending-write overlay switches to that test.
  - Changes from different shards arrive in the order the gateway reads
    them. Each change's `version` names its shard, and the gateway moves
    only that shard's entry. There is no total order across shards, as
    ADR-0013 already says for the projection.
  - A resume needs no snapshot when no shard has a message on the
    listener's subjects after its `P[k]` (one `GetMsg` per shard, as today
    for the one stream). If any shard's stream has dropped what the client
    missed, a new snapshot replaces the view.
- **The snapshot** reads each shard's applied sequence before the query,
  so `P[k]` is a floor for shard `k`. The view keeps one floor per shard and
  skips changes at or below it, which is today's rule applied per shard.
- **One hub per shard stream** on each replica: `S` ordered consumers per
  replica instead of one, still independent of the number of listeners. A
  query listener waits on every hub, and a document listener waits on one.

Rejected: a single merged stream fed by JetStream sources from every shard.
It would give one total order and keep the protocol, but it doubles storage
and puts every write back through one leader, which is what sharding
removes.

Build order: document listeners; per-shard hubs and vector positions for
query listeners; the web SDK's `positions` test; then the chart stops
refusing `realtime.enabled` with `data.shards > 1`.

## Alternatives considered

- **Shard by collection.** Hot collections stay on one leader, which is the
  usual hot spot, so it does not raise the ceiling where it matters.
- **Shard by full document path.** A document and its subcollections would
  split, making the most common multi-document transaction cross-shard.
- **Wait for object-native or diskless logs.** No released option
  (spec, "Honest limit"), and it would not remove the single leader.

## Consequences

- Easier: write throughput scales with `S` for apps whose writes spread
  over many top-level documents. `S = 1` is exactly today.
- Harder: versions encode their shard, queries need a vector token,
  and the archiver, Iceberg table, dispatcher triggers, replay and rollout
  replays read `S` streams. Every consumer that assumes one sequence needs
  a pass.
- Follow-up issues after the decision: shard map and stream names in
  `internal/subject`; sharded append and versions in `internal/commitlog`
  and the Data API; per-shard materializers and vector tokens; realtime per
  shard; archiver and dispatcher; bench and e2e at `S = 4`.

## Reopen condition

Revisit if `flyerbase bench writes` at 64 writers does not rise by at least
half of `S` times the `S = 1` number on a preview environment, or if NATS
ships atomic publish across streams, which would make option 2 cheap.
