# ADR-0002: The event log is the source of truth

| | |
|---|---|
| Status | Accepted |
| Date | 2026-12-17 |
| Deciders | Nick Stoddart |
| Issue | #6, validated by #8 |

## Context

Flyerbase leans on events: triggers, realtime listeners, indexes, audit and
replication all consume state changes. It also separates storage from compute, so
that serving components are stateless or rebuildable
([spec section 7](../architecture/spec.md#7-data-model-and-persistence)). Either
the log or a database has to be the authority for what was committed.

## Decision

**Log-first.** A write is committed when it is durably appended to the event log
with optimistic concurrency on the document's subject. Query stores, including
PostgreSQL, are projections built from the log and can be rebuilt from it.

## Alternatives considered

- **Store-first with an outbox.** Commit to Postgres and derive events from its
  write-ahead log. Simpler transactions and queries, but weaker replay and
  tighter coupling between storage and every consumer.

## Consequences

- Replay, new projections, audit and point-in-time rebuilds come for free.
- Reads that must see a just-committed write need read-your-writes handling
  (waiting on the projection's position, or reading from the log).
- Multi-document transactions are harder than in a database and need their own
  design in phase 2.
- The commit path's latency is the platform's write latency, so it must be
  measured early.

## Reopen condition

Reopen if p99 latency from commit to readable exceeds roughly 50 ms on modest
hardware, or committer failover loses or duplicates commits. The commit-path spike
(#8) measures commit latency, read-your-writes latency and failover behaviour.
